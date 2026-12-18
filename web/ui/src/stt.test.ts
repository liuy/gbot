import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { t } from './i18n'
import {
  WORKLET_SRC,
  floatTo16Le,
  joinSttText,
  extractPromptTerms,
  sttWsUrl,
  SttSession,
  type SttSessionOpts,
  type SttDeps,
  type SttNativeCaptureHandle,
  STT_FRAME_SAMPLES,
} from './stt'

// Mirrors ws.test.ts's stubGlobal mock, extended for the STT protocol:
// binary sends and a settable bufferedAmount.
class MockWebSocket {
  static instances: MockWebSocket[] = []
  static OPEN = 1
  static CLOSED = 3
  readyState = MockWebSocket.OPEN
  bufferedAmount = 0
  onopen: (() => void) | null = null
  onclose: (() => void) | null = null
  onerror: (() => void) | null = null
  onmessage: ((ev: { data: unknown }) => void) | null = null
  sentText: string[] = []
  sentBinary: ArrayBuffer[] = []
  closed = false

  constructor() {
    MockWebSocket.instances.push(this)
    // Real WebSocket handshakes complete asynchronously — the open event
    // NEVER fires synchronously with construction. Without this, tests
    // would pass against an eagerly-open socket the browser never offers.
    queueMicrotask(() => {
      this.readyState = MockWebSocket.OPEN
      this.onopen?.()
    })
  }
  send(data: string | ArrayBuffer) {
    if (typeof data === 'string') this.sentText.push(data)
    else this.sentBinary.push(data)
  }
  close() {
    this.closed = true
    this.readyState = MockWebSocket.CLOSED
  }
  dispatch(data: unknown) {
    this.onmessage!({ data })
  }
  dispatchClose() {
    this.onclose!()
  }
}

// Fake capture-chain collaborators. Every SttSession test injects all four
// deps; jsdom has no real AudioContext/AudioWorklet/getUserMedia.
type FakeAnalyser = {
  data: Uint8Array
  fftSize?: number
  smoothingTimeConstant?: number
  connectedTo: unknown
  disconnected: boolean
  connect(target: unknown): void
  disconnect(): void
  getByteTimeDomainData(arr: Uint8Array): void
}

function makeDeps(capture: { onFrame?: (f: Float32Array) => void } = {}): {
  deps: SttDeps
  state: {
    ctxClosed: boolean
    tracksStopped: boolean
    workletDisconnected: boolean
    micSourceConnected: boolean
    micSourceDisconnected: boolean
    analyser: FakeAnalyser | null
    frame: (f: Float32Array) => void
  }
} {
  const state = {
    ctxClosed: false,
    tracksStopped: false,
    workletDisconnected: false,
    micSourceConnected: false,
    micSourceDisconnected: false,
    analyser: null as FakeAnalyser | null,
    frame: (f: Float32Array) => capture.onFrame?.(f),
  }
  const deps: SttDeps = {
    createAudioContext: () =>
      ({
        resume: () => Promise.resolve(),
        close: () => {
          state.ctxClosed = true
          return Promise.resolve()
        },
        createMediaStreamSource: (_stream: MediaStream) => ({
          connect: (_t: unknown) => (state.micSourceConnected = true),
          disconnect: () => (state.micSourceDisconnected = true),
        }),
        createAnalyser: () => {
          const analyser: FakeAnalyser = {
            data: new Uint8Array(1024).fill(128),
            connectedTo: null,
            disconnected: false,
            connect(target: unknown) {
              this.connectedTo = target
            },
            disconnect() {
              this.disconnected = true
            },
            getByteTimeDomainData(arr: Uint8Array) {
              arr.set(this.data.subarray(0, arr.length))
            },
          }
          state.analyser = analyser
          return analyser
        },
      }) as unknown as AudioContext,
    getUserMedia: () =>
      Promise.resolve({
        getTracks: () => [{ stop: () => (state.tracksStopped = true) }],
      }) as unknown as MediaStream,
    loadWorklet: (_ctx, _stream, onFrame) => {
      capture.onFrame = onFrame
      return Promise.resolve({
        disconnect: () => (state.workletDisconnected = true),
      })
    },
    connectSocket: () => new MockWebSocket() as unknown as SttSocketShim,
  }
  return { deps, state }
}

// SttSocket is structural: the mock satisfies it directly.
interface SttSocketShim {
  send(data: string | ArrayBuffer): void
  close(): void
  onmessage: ((ev: { data: unknown }) => void) | null
  onclose: (() => void) | null
  bufferedAmount: number
}

// The stop frame now lands one microtask after stop() is called (the
// no-op capture drain await); tests asserting on the wire or dispatching
// done must first let those microtasks run.
const drainTicks = async (): Promise<void> => {
  await Promise.resolve()
  await Promise.resolve()
}

function makeOpts(overrides: Partial<SttSessionOpts> = {}): SttSessionOpts {  return {
    onText: vi.fn(),
    onPartial: vi.fn(),
    onDone: vi.fn(),
    onListening: vi.fn(),
    onStatus: vi.fn(),
    onUtteranceStart: vi.fn(),
    getPromptTexts: () => [],
    ...overrides,
  }
}

// Socket whose handshake never auto-opens: tests drive onopen/onclose by
// hand to park start() inside the open wait.
function manualSock() {
  const sentText: string[] = []
  const sentBinary: ArrayBuffer[] = []
  const sock = {
    bufferedAmount: 0,
    onopen: null as (() => void) | null,
    onerror: null as (() => void) | null,
    onclose: null as (() => void) | null,
    onmessage: null as ((ev: { data: unknown }) => void) | null,
    send(data: string | ArrayBuffer) {
      if (typeof data === 'string') sentText.push(data)
      else sentBinary.push(data)
    },
    close() {},
  }
  return { sock, sentText, sentBinary }
}

beforeEach(() => {
  MockWebSocket.instances = []
})

afterEach(() => {
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

describe('floatTo16Le', () => {
  it('encodes clamp ×32767 round into exact little-endian bytes', () => {
    const bytes = floatTo16Le(new Float32Array([0, 1, -1, 2]))
    // -1 → 0x8001 (=-32767), NOT 0xFFFF: the codec scales by 32767.
    expect(Array.from(bytes)).toEqual([
      0x00, 0x00, // 0
      0xff, 0x7f, // 1 → 32767
      0x01, 0x80, // -1 → -32767 = 0x8001
      0xff, 0x7f, // 2 clamps to 1
    ])
  })
  it('empty input yields empty output', () => {
    expect(floatTo16Le(new Float32Array(0)).length).toBe(0)
  })
  it('clamps values below -1 to -1 (0x8001), not the raw sample', () => {
    // An unclamped -2 would encode as round(-2*32767)+0x10000 = 2 → 02 00.
    expect(Array.from(floatTo16Le(new Float32Array([-2])))).toEqual([0x01, 0x80])
  })
})

describe('joinSttText', () => {
  it('applies exactly the two splice rules', () => {
    expect(joinSttText('hello', 'world')).toBe('hello world')
    expect(joinSttText('你好', ' 是流式')).toBe('你好是流式') // CJK strips leading space
    expect(joinSttText('', '你好')).toBe('你好')
    expect(joinSttText('hi', '世界')).toBe('hi世界') // non-ASCII boundary: no space added
    expect(joinSttText('你好。', 'work')).toBe('你好。work') // neither rule applies
    expect(joinSttText('end', '世界')).toBe('end世界')
  })
  it('empty prev or next never triggers a splice seat', () => {
    // prev[-1]/next[0] coerce to "undefined", which the ASCII regex matches —
    // only the emptiness guards keep the space from appearing.
    expect(joinSttText('', 'x')).toBe('x')
    expect(joinSttText('x', '')).toBe('x')
    expect(joinSttText('', '')).toBe('')
  })
  it('space-led next after ASCII prev keeps the space (rule 1 is CJK-only)', () => {
    expect(joinSttText('hello', ' world')).toBe('hello world')
  })
  it('CJK strip removes every leading space, and only leading ones', () => {
    expect(joinSttText('你好', '  two')).toBe('你好two')
    expect(joinSttText('你好', 'a b')).toBe('你好a b')
  })
})

describe('extractPromptTerms', () => {
  it('collects ASCII words in first-seen order, dedupes case-insensitively', () => {
    expect(extractPromptTerms(['你好 gbot 语音输入 test STT'])).toBe('gbot test STT')
    expect(extractPromptTerms(['GBOT gbot', 'gbot WUI'])).toBe('GBOT WUI')
  })
  it('filters short words; hyphenated words are single words', () => {
    expect(extractPromptTerms(['a ab abc 12 123 gbot-1'])).toBe('abc 123 gbot-1')
  })
  it('caps at maxTerms and at the character budget', () => {
    expect(extractPromptTerms(['one two three four'], 2, 100)).toBe('one two')
    expect(extractPromptTerms(['abcdefghij klmnopqrst uvwxyzabcd'], 12, 25)).toBe('abcdefghij klmnopqrst')
    expect(extractPromptTerms(['你好'])).toBe('')
  })
  it('stops at the first word that does not fit (no skip-and-continue)', () => {
    expect(extractPromptTerms(['abcdefghij klmnopqrst wxy'], 12, 14)).toBe('abcdefghij')
  })
  it('includes a word that lands exactly on the budget', () => {
    expect(extractPromptTerms(['abcdefghij wxy'], 12, 14)).toBe('abcdefghij wxy')
  })
  it('the first word pays no separator seat: exact-budget first word fits', () => {
    expect(extractPromptTerms(['abcdefghij'], 12, 10)).toBe('abcdefghij')
  })
  it('a later word pays the +1 separator seat: exact-budget word stays out', () => {
    // 3 + (1+5) = 9 > 8 — without the seat the second word would sneak in.
    expect(extractPromptTerms(['abc defgh'], 12, 8)).toBe('abc')
  })
})

describe('sttWsUrl', () => {
  it('derives scheme from the page protocol', () => {
    vi.stubGlobal('location', { protocol: 'https:', host: 's.example' })
    expect(sttWsUrl()).toBe('wss://s.example/ws/stt')
    vi.stubGlobal('location', { protocol: 'http:', host: 'h.example' })
    expect(sttWsUrl()).toBe('ws://h.example/ws/stt')
  })
})

describe('WORKLET_SRC contract', () => {
  it('registers the processor, stays self-contained, and resamples', () => {
    expect(WORKLET_SRC).toContain("registerProcessor('stt-capture'")
    expect(WORKLET_SRC).not.toContain('import ')
    expect(WORKLET_SRC).toContain('sampleRate')
    expect(WORKLET_SRC).toContain(String(STT_FRAME_SAMPLES))
  })
})

describe('default loadWorklet wiring', () => {
  it('loads via blob URL, wires port.onmessage to onFrame', async () => {
    const blobs: Blob[] = []
    vi.stubGlobal('URL', {
      createObjectURL: (b: Blob) => {
        blobs.push(b)
        return 'blob:x'
      },
    })
    let nodePortOnmessage: ((e: { data: Float32Array }) => void) | null = null
    let connected = false
    let srcDisconnected = false
    let nodeDisconnected = false
    const nodeCtorArgs: unknown[] = []
    class FakeNode {
      port = {
        get onmessage() {
          return nodePortOnmessage
        },
        set onmessage(f: ((e: { data: Float32Array }) => void) | null) {
          nodePortOnmessage = f
        },
      }
      constructor(_ctx: unknown, _name: unknown, opts: unknown) {
        nodeCtorArgs.push(opts)
      }
      disconnect() {
        nodeDisconnected = true
      }
    }
    class FakeSource {
      connect() {
        connected = true
      }
      disconnect() {
        srcDisconnected = true
      }
    }
    const addedModules: string[] = []
    const fakeCtx = {
      audioWorklet: {
        addModule: async (u: string) => {
          addedModules.push(u)
        },
      },
      createMediaStreamSource: () => new FakeSource(),
    } as unknown as AudioContext
    vi.stubGlobal('AudioWorkletNode', FakeNode)

    const { SttSession: S } = await import('./stt')
    const opts = makeOpts()
    const s = new S(opts)
    // The default wiring is private; exercise it directly on the session.
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const handle = await (s as any).defaultLoadWorklet(
      fakeCtx,
      {} as MediaStream,
      (f) => opts.onText(String(f[0])),
    )
    expect(addedModules).toEqual(['blob:x'])
    expect(connected).toBe(true)
    const blobText = await blobs[0].text()
    expect(blobText).toContain("registerProcessor('stt-capture'")
    nodePortOnmessage!({ data: new Float32Array([7]) })
    expect(opts.onText).toHaveBeenCalledWith('7')
    expect(typeof handle.disconnect).toBe('function')
    // The blob must carry the JS MIME: some engines refuse text/javascript-less
    // blob module loads.
    expect(blobs[0].type).toBe('text/javascript')
    // Zero outputs: a pure sink node — the graph must not reserve a speaker leg.
    expect(nodeCtorArgs).toEqual([{ numberOfOutputs: 0 }])
    handle.disconnect()
    expect(srcDisconnected).toBe(true)
    expect(nodeDisconnected).toBe(true)
  })
})

describe('SttSession', () => {
  async function startedSession(overrides: Partial<SttSessionOpts> = {}) {
    const opts = makeOpts(overrides)
    const { deps, state } = makeDeps()
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws = MockWebSocket.instances[0]
    return { s, opts, ws, state, deps }
  }

  it('stop before any start still announces listening:false (full teardown)', async () => {
    const opts = makeOpts()
    const { deps } = makeDeps()
    const s = new SttSession({ ...opts, deps })
    await s.stop()
    expect(opts.onListening).toHaveBeenCalledWith(false)
  })

  it('default AudioContext is created at 16kHz', async () => {
    const ctorArgs: unknown[] = []
    class FakeAC {
      constructor(arg: unknown) {
        ctorArgs.push(arg)
      }
      resume() {
        return Promise.resolve()
      }
      close() {
        return Promise.resolve()
      }
      createMediaStreamSource() {
        return { connect() {}, disconnect() {} }
      }
      createAnalyser() {
        return { connect() {}, disconnect() {}, getByteTimeDomainData() {} }
      }
    }
    vi.stubGlobal('AudioContext', FakeAC)
    const full = makeDeps().deps
    const deps: SttDeps = {
      getUserMedia: full.getUserMedia,
      loadWorklet: full.loadWorklet,
      connectSocket: full.connectSocket,
    }
    const s = new SttSession({ ...makeOpts(), deps })
    await s.toggle()
    // 16kHz is the model's rate: the worklet's sampleRate===16000 fast path
    // skips the resampler entirely.
    expect(ctorArgs).toEqual([{ sampleRate: 16000 }])
  })

  it('default getUserMedia requests echo-cancelled, noise-suppressed, AGC audio', async () => {
    const calls: unknown[] = []
    const stream = {
      getTracks: () => [{ stop: () => {} }],
    }
    vi.stubGlobal('navigator', {
      mediaDevices: {
        getUserMedia: (constraints: unknown) => {
          calls.push(constraints)
          return Promise.resolve(stream as unknown as MediaStream)
        },
      },
    })
    const full = makeDeps().deps
    const deps: SttDeps = {
      createAudioContext: full.createAudioContext,
      loadWorklet: full.loadWorklet,
      connectSocket: full.connectSocket,
    }
    const opts = makeOpts()
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    expect(calls).toEqual([
      { audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: true } },
    ])
    expect(opts.onListening).toHaveBeenCalledWith(true)
  })

  // Real WebSocket: send() while CONNECTING throws InvalidStateError. The
  // start message must wait for the handshake, or the utterance dies before
  // onListening(true) — mic never turns green.
  it('CONNECTING socket: start waits for open before sending', async () => {
    const opts = makeOpts()
    const { deps } = makeDeps()
    let opened = false
    const sentText: string[] = []
    const sock = {
      readyState: 0, // CONNECTING
      bufferedAmount: 0,
      onopen: null as (() => void) | null,
      onerror: null as (() => void) | null,
      onclose: null as (() => void) | null,
      onmessage: null as ((ev: { data: unknown }) => void) | null,
      send(data: string | ArrayBuffer) {
        if (!opened) throw new DOMException('Still in CONNECTING state.', 'InvalidStateError')
        if (typeof data === 'string') sentText.push(data)
      },
      close() {},
    }
    const s = new SttSession({
      ...opts,
      deps: { ...deps, connectSocket: () => sock as unknown as SttSocket },
    })
    const pending = s.toggle() // handshake in flight — not awaited yet
    await vi.waitFor(() => expect(sock.onopen).toBeTruthy())
    opened = true
    sock.onopen!()
    await pending
    expect(sentText.some((d) => d.includes('"type":"start"'))).toBe(true)
    expect(opts.onListening).toHaveBeenCalledWith(true)
    expect(opts.onUtteranceStart).toHaveBeenCalled()
  })

  // Handshake death: onerror resolves the open wait without onopen, so the
  // recheck after the await must report the failure and release the mic —
  // previously the start frame went out on a dead socket and the mic stayed
  // hot with no feedback.
  it('socket dies mid-handshake: status + cleanup, start frame never sent', async () => {
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {})
    const opts = makeOpts()
    const { deps, state } = makeDeps()
    const sent: (string | ArrayBuffer)[] = []
    const sock = {
      bufferedAmount: 0,
      onopen: null as (() => void) | null,
      onerror: null as (() => void) | null,
      onclose: null as (() => void) | null,
      onmessage: null as ((ev: { data: unknown }) => void) | null,
      send(data: string | ArrayBuffer) {
        sent.push(data)
      },
      close() {},
    }
    const s = new SttSession({
      ...opts,
      deps: { ...deps, connectSocket: () => sock as unknown as SttSocketShim },
    })
    const pending = s.toggle() // handshake in flight — not awaited yet
    await vi.waitFor(() => expect(sock.onerror).toBeTruthy())
    sock.onerror!()
    await pending
    expect(opts.onStatus).toHaveBeenCalledWith(t('sttTranscribeFailed'))
    expect(opts.onListening).not.toHaveBeenCalledWith(true)
    expect(opts.onUtteranceStart).not.toHaveBeenCalled()
    expect(state.workletDisconnected).toBe(true)
    expect(state.tracksStopped).toBe(true)
    expect(state.ctxClosed).toBe(true)
    expect(sent.some((d) => typeof d === 'string' && d.includes('"type":"start"'))).toBe(false)
    expect(s.active).toBe(false)
    expect(logSpy).toHaveBeenCalledWith('[stt] 6 FAIL ws error')
    logSpy.mockRestore()
  })

  // A server that refuses the handshake can die with onclose only (no
  // onerror): the close must wake the open wait or the mic stays hot forever.
  it('socket closes mid-handshake without error: report, release, never announce listening', async () => {
    const opts = makeOpts()
    const { deps, state } = makeDeps()
    const { sock } = manualSock()
    const s = new SttSession({
      ...opts,
      deps: { ...deps, connectSocket: () => sock as unknown as SttSocketShim },
    })
    const pending = s.toggle()
    await vi.waitFor(() => expect(sock.onclose).toBeTruthy())
    sock.onclose!()
    await pending
    expect(opts.onStatus).toHaveBeenCalledWith(t('sttTranscribeFailed'))
    // The utterance never went live: a listening:false here would desync
    // the mic button state machine.
    expect(opts.onListening).not.toHaveBeenCalled()
    expect(state.workletDisconnected).toBe(true)
    expect(state.tracksStopped).toBe(true)
    expect(state.ctxClosed).toBe(true)
    expect(s.active).toBe(false)
  })

  // The voice page can close mid-handshake: teardown releases worklet/mic/
  // ctx before start() resumes, so the resume path must not re-release
  // (null-safe) and must not cry failure after a deliberate stop.
  it('external teardown during ws handshake: start aborts silently, no status, no throw', async () => {
    const opts = makeOpts()
    const { deps } = makeDeps()
    const { sock } = manualSock()
    const s = new SttSession({
      ...opts,
      deps: { ...deps, connectSocket: () => sock as unknown as SttSocketShim },
    })
    const pending = s.toggle()
    await vi.waitFor(() => expect(sock.onopen).toBeTruthy())
    s.teardown()
    sock.onopen!()
    await expect(pending).resolves.toBeUndefined()
    expect(opts.onStatus).not.toHaveBeenCalled()
    expect(s.active).toBe(false)
  })

  it('hot path: start → delta → done auto-teardown', async () => {
    const { s, opts, ws } = await startedSession({ getPromptTexts: () => ['gbot voice'] })
    expect(opts.onListening).toHaveBeenCalledWith(true)
    expect(opts.onUtteranceStart).toHaveBeenCalled()
    const startMsg = JSON.parse(ws.sentText[0])
    expect(startMsg.type).toBe('start')
    expect(startMsg.prompt).toBe('gbot voice')
    expect(s.active).toBe(true)
    // Going live clears whatever status line the failed attempts left.
    expect(opts.onStatus).toHaveBeenCalledWith(null)

    ws.dispatch('{"type":"ready","mode":"batch"}')
    ws.dispatch('{"type":"delta","text":"你好"}')
    expect(opts.onText).toHaveBeenCalledWith('你好') // raw passthrough, no join
    ws.dispatch('{"type":"partial","text":"你好世"}')
    expect(opts.onPartial).toHaveBeenCalledWith('你好世')

    ws.dispatch('{"type":"done","text":"你好 全文"}')
    expect(opts.onDone).toHaveBeenCalledWith('你好 全文')
    expect(opts.onListening).toHaveBeenCalledWith(false)
    expect(s.active).toBe(false)
    expect(ws.closed).toBe(true)
  })

  it('ready breadcrumb names the mode, and ? when the server omits it', async () => {
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {})
    const { ws } = await startedSession()
    ws.dispatch('{"type":"ready","mode":"batch"}')
    expect(logSpy).toHaveBeenCalledWith('[stt] 7 ready (batch) — speak')
    ws.dispatch('{"type":"ready"}')
    expect(logSpy).toHaveBeenCalledWith('[stt] 7 ready (?) — speak')
    logSpy.mockRestore()
  })

  it('textless delta/partial/done callbacks receive empty string, not undefined', async () => {
    const { s, opts, ws } = await startedSession()
    ws.dispatch('{"type":"delta"}')
    expect(opts.onText).toHaveBeenCalledWith('')
    ws.dispatch('{"type":"partial"}')
    expect(opts.onPartial).toHaveBeenCalledWith('')
    ws.dispatch('{"type":"done"}')
    expect(opts.onDone).toHaveBeenCalledWith('')
    expect(s.active).toBe(false)
  })

  // Voice-face mic leg: ptt rides the start frame. The dictation default
  // (no ptt opt) must stay byte-identical — {type,prompt} with no extra key.
  it('ptt start frame carries ptt:true; the default start frame stays bare', async () => {
    const bare = await startedSession({ getPromptTexts: () => ['bias'] })
    expect(JSON.parse(bare.ws.sentText[0])).toEqual({ type: 'start', prompt: 'bias' })

    const pttOpts = makeOpts({ ptt: true, getPromptTexts: () => ['bias'] })
    const { deps } = makeDeps()
    const pttSession = new SttSession({ ...pttOpts, deps })
    await pttSession.toggle()
    const pttWs = MockWebSocket.instances.at(-1)!
    expect(JSON.parse(pttWs.sentText[0])).toEqual({ type: 'start', prompt: 'bias', ptt: true })
    const stop = pttSession.stop()
    // The stop frame lands after the (no-op) capture drain microtask.
    await drainTicks()
    pttWs.dispatch('{"type":"done","text":"ok"}')
    await stop
  })

  // Listen-state aura volume source (⑤): a sink-only analyser taps the same
  // getUserMedia stream the capture worklet reads; micRMS() turns live
  // time-domain energy into the [0,1] the aura field consumes (readVol spec:
  // fftSize 1024, smoothing 0.55, RMS ×3.2 clamp 1). You speak, the field
  // swells; you go quiet, it settles to zero.
  it('mic analyser: sink-only tap, live RMS reads, teardown release', async () => {
    const opts = makeOpts({ ptt: true })
    const { deps, state } = makeDeps()
    const s = new SttSession({ ...opts, deps })
    await s.start()
    // The tap exists and connects ONLY source → analyser: probing the level
    // must never loop back into the uplink or the speakers.
    expect(state.micSourceConnected).toBe(true)
    expect(state.analyser).not.toBe(null)
    expect((state.analyser as unknown as { connectedTo: unknown }).connectedTo).toBe(null)
    // The tap is configured for the aura's readVol, not the raw default.
    expect(state.analyser!.fftSize).toBe(1024)
    expect(state.analyser!.smoothingTimeConstant).toBeCloseTo(0.55, 5)
    // Speech: ±18 around 128 → RMS 0.140625 ×3.2 = 0.45.
    for (let i = 0; i < state.analyser!.data.length; i++) {
      state.analyser!.data[i] = i % 2 === 0 ? 146 : 110
    }
    expect(s.micRMS()).toBeCloseTo(0.45, 5)
    // Louder speech reads clamped 1.
    for (let i = 0; i < state.analyser!.data.length; i++) {
      state.analyser!.data[i] = i % 2 === 0 ? 192 : 64
    }
    expect(s.micRMS()).toBe(1)
    // Silence (all 128) reads zero.
    state.analyser!.data.fill(128)
    expect(s.micRMS()).toBe(0)
    // Teardown releases the branch and the level reads dead.
    s.teardown()
    expect(state.micSourceDisconnected).toBe(true)
    expect(state.analyser!.disconnected).toBe(true)
    expect(s.micRMS()).toBe(0)
  })

  it('sends captured frames as exact floatTo16Le bytes in order', async () => {
    const opts = makeOpts()
    const cap: { onFrame?: (f: Float32Array) => void } = {}
    const { deps } = makeDeps(cap)
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws = MockWebSocket.instances[0]
    ws.dispatch('{"type":"ready","mode":"batch"}')
    cap.onFrame!(new Float32Array([0.25]))
    cap.onFrame!(new Float32Array([-0.25, 0.75]))
    const want = [floatTo16Le(new Float32Array([0.25])), floatTo16Le(new Float32Array([-0.25, 0.75]))]
    expect(ws.sentBinary.length).toBe(2)
    expect(new Uint8Array(ws.sentBinary[0])).toEqual(want[0])
    expect(new Uint8Array(ws.sentBinary[1])).toEqual(want[1])


  })

  it('buffers frames before ready and flushes in order', async () => {
    const opts = makeOpts()
    const cap: { onFrame?: (f: Float32Array) => void } = {}
    const { deps } = makeDeps(cap)
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws = MockWebSocket.instances[0]
    cap.onFrame!(new Float32Array([0.1]))
    cap.onFrame!(new Float32Array([0.2]))
    expect(ws.sentBinary.length).toBe(0) // nothing before ready
    ws.dispatch('{"type":"ready","mode":"batch"}')
    expect(ws.sentBinary.length).toBe(2) // flushed in order

  })

  it('drops frames once pending exceeds 4MB', async () => {
    const opts = makeOpts()
    const cap: { onFrame?: (f: Float32Array) => void } = {}
    const { deps } = makeDeps(cap)
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws = MockWebSocket.instances[0]
    // One 3MB frame fits (≤4MB); a second would push the total past 4MB
    // and is dropped — only the capped prefix ever flushes.
    const big = new Float32Array((3 << 20) / 2)
    cap.onFrame!(big)
    cap.onFrame!(big)
    expect(ws.sentBinary.length).toBe(0)
    ws.dispatch('{"type":"ready","mode":"batch"}')
    expect(ws.sentBinary.length).toBe(1)
    expect(ws.sentBinary[0].byteLength).toBe(3 << 20)

  })

  it('manual stop sends stop and tears down on done', async () => {
    const { s, opts, ws } = await startedSession()
    const p = s.toggle() // close direction
    // The stop frame lands after the (no-op) capture drain microtask.
    await drainTicks()
    expect(ws.sentText.some((m) => m.includes('"stop"'))).toBe(true)
    ws.dispatch('{"type":"done","text":"尾段"}')
    await p
    expect(opts.onDone).toHaveBeenCalledWith('尾段')
    expect(opts.onListening).toHaveBeenCalledWith(false)
    expect(s.active).toBe(false)
  })

  it('manual stop without done times out after 10s and reports', async () => {
    vi.useFakeTimers()
    const { s, opts } = await startedSession()

    const p = s.toggle()
    await vi.advanceTimersByTimeAsync(0) // drain microtask: the stop frame lands
    vi.advanceTimersByTime(10000)
    await p
    const msgs = (opts.onStatus as ReturnType<typeof vi.fn>).mock.calls.map((c) => c[0])
    expect(msgs.some((m: unknown) => typeof m === 'string' && m.length > 0)).toBe(true)
    expect(opts.onListening).toHaveBeenCalledWith(false)
  })

  // A stop wait that outlives its utterance (the user already began the next
  // round, a new socket took over) is a cancellation, not a failure: the old
  // timeout must close only the old socket and never surface "transcription
  // failed" — the user is mid-sentence on the new round.
  it('stop timeout after a new round took over: silent resolve, no failure status', async () => {
    vi.useFakeTimers()
    const { s, opts, ws } = await startedSession()
    const p = s.toggle() // first stop: waiting for done on ws
    await vi.advanceTimersByTimeAsync(0) // the stop frame lands
    // The user starts the next round on the same session: a new socket.
    await s.start()
    vi.advanceTimersByTime(15000)
    await p
    const fails = (opts.onStatus as ReturnType<typeof vi.fn>).mock.calls
      .map((c) => c[0])
      .filter((m: unknown) => typeof m === 'string')
    expect(fails.length).toBe(0)
    expect(ws.closed).toBe(true) // the abandoned socket is closed, not leaked
  })

  // Double-tapping stop arms two timeouts but teardown clears the live one:
  // exactly one failure report, and both stop promises resolve.
  it('double stop while pending: one failure report, both stops resolve', async () => {
    vi.useFakeTimers()
    const { s, opts } = await startedSession()
    const p1 = s.toggle()
    const p2 = s.toggle()
    await vi.advanceTimersByTimeAsync(0) // drain microtasks: both stop frames land
    vi.advanceTimersByTime(10000)
    await p1
    await p2
    const fails = (opts.onStatus as ReturnType<typeof vi.fn>).mock.calls
      .map((c) => c[0])
      .filter((m: unknown) => typeof m === 'string')
    expect(fails.length).toBe(1)
  })

  it('error frame: status message + console.error + teardown', async () => {
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    const { s, opts, ws } = await startedSession()
    ws.dispatch('{"type":"error","message":"upstream boom"}')
    expect(opts.onStatus).toHaveBeenCalled()
    expect(errSpy).toHaveBeenCalledWith('stt:', 'upstream boom')
    expect(opts.onListening).toHaveBeenCalledWith(false)
    expect(ws.closed).toBe(true)
    expect(s.active).toBe(false)
    errSpy.mockRestore()
  })

  it('unexpected socket close mid-utterance: status + teardown', async () => {
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {})
    const { s, opts, ws } = await startedSession()
    ws.dispatchClose()
    expect(opts.onStatus).toHaveBeenCalled()
    expect(opts.onListening).toHaveBeenCalledWith(false)
    expect(s.active).toBe(false)
    expect(logSpy).toHaveBeenCalledWith('[stt] ws closed mid-utterance')
    logSpy.mockRestore()
  })

  it('bufferedAmount over 4MB drops frames until it drains', async () => {
    const opts = makeOpts()
    const cap: { onFrame?: (f: Float32Array) => void } = {}
    const { deps } = makeDeps(cap)
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws = MockWebSocket.instances[0]
    ws.dispatch('{"type":"ready","mode":"batch"}')
    ws.bufferedAmount = (4 << 20) + 1
    cap.onFrame!(new Float32Array([0.5]))
    expect(ws.sentBinary.length).toBe(0)
    ws.bufferedAmount = 0
    cap.onFrame!(new Float32Array([0.5]))
    expect(MockWebSocket.instances[0].sentBinary.length).toBe(1)

  })

  it('bufferedAmount exactly at 4MB still flows — the cap is >, not >=', async () => {
    const opts = makeOpts()
    const cap: { onFrame?: (f: Float32Array) => void } = {}
    const { deps } = makeDeps(cap)
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws = MockWebSocket.instances[0]
    ws.dispatch('{"type":"ready","mode":"batch"}')
    ws.bufferedAmount = 4 << 20
    cap.onFrame!(new Float32Array([0.5]))
    expect(ws.sentBinary.length).toBe(1)
    expect(ws.sentBinary[0].byteLength).toBe(2)
  })

  it('pending exactly at 4MB still buffers both halves — the cap is >, not >=', async () => {
    const opts = makeOpts()
    const cap: { onFrame?: (f: Float32Array) => void } = {}
    const { deps } = makeDeps(cap)
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws = MockWebSocket.instances[0]
    const half = new Float32Array((2 << 20) / 2)
    cap.onFrame!(half)
    cap.onFrame!(half)
    expect(ws.sentBinary.length).toBe(0)
    ws.dispatch('{"type":"ready","mode":"batch"}')
    expect(ws.sentBinary.length).toBe(2)
    expect(ws.sentBinary[0].byteLength).toBe(2 << 20)
    expect(ws.sentBinary[1].byteLength).toBe(2 << 20)
  })

  it('an empty captured frame sends nothing', async () => {
    const opts = makeOpts()
    const cap: { onFrame?: (f: Float32Array) => void } = {}
    const { deps } = makeDeps(cap)
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws = MockWebSocket.instances[0]
    ws.dispatch('{"type":"ready","mode":"batch"}')
    cap.onFrame!(new Float32Array(0))
    expect(ws.sentBinary.length).toBe(0)
  })

  it('frames captured before the utterance goes live are dropped, not buffered', async () => {
    const opts = makeOpts()
    const cap: { onFrame?: (f: Float32Array) => void } = {}
    const { deps } = makeDeps(cap)
    const { sock, sentBinary } = manualSock()
    const s = new SttSession({
      ...opts,
      deps: { ...deps, connectSocket: () => sock as unknown as SttSocketShim },
    })
    const pending = s.toggle()
    await vi.waitFor(() => expect(sock.onopen).toBeTruthy())
    // Mic is already capturing while the handshake is still in flight.
    cap.onFrame!(new Float32Array([0.5]))
    sock.onopen!()
    await pending
    sock.onmessage!({ data: '{"type":"ready","mode":"batch"}' })
    expect(sentBinary.length).toBe(0)
    expect(s.active).toBe(true)
  })

  it('getUserMedia reject: mic-denied status, ctx closed, no socket', async () => {
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {})
    const opts = makeOpts()
    let ctxClosed = false
    const deps: SttDeps = {
      createAudioContext: () =>
        ({
          resume: () => Promise.resolve(),
          close: () => {
            ctxClosed = true
            return Promise.resolve()
          },
        }) as unknown as AudioContext,
      getUserMedia: () => Promise.reject(new DOMException('denied', 'NotAllowedError')),
      connectSocket: () => {
        throw new Error('socket must not be dialed')
      },
    }
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    expect(opts.onStatus).toHaveBeenCalledWith(t('sttMicDenied'))
    expect(ctxClosed).toBe(true)
    expect(MockWebSocket.instances.length).toBe(0)
    expect(s.active).toBe(false)
    // The breadcrumb must name the DOMException, not its string form.
    expect(logSpy).toHaveBeenCalledWith('[stt] 2 FAIL getUserMedia: NotAllowedError')
    logSpy.mockRestore()
  })

  it('NotFoundError (no mic hardware) reports init-failed, not mic-denied', async () => {
    const opts = makeOpts()
    const deps: SttDeps = {
      createAudioContext: () =>
        ({
          resume: () => Promise.resolve(),
          close: () => Promise.resolve(),
        }) as unknown as AudioContext,
      getUserMedia: () => Promise.reject(new DOMException('no device', 'NotFoundError')),
      connectSocket: () => {
        throw new Error('socket must not be dialed')
      },
    }
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    expect(opts.onStatus).toHaveBeenCalledWith(t('sttInitFailed'))
    expect(s.active).toBe(false)
  })

  it('getUserMedia rejecting without a value: init-failed status, no crash', async () => {
    const opts = makeOpts()
    const deps: SttDeps = {
      createAudioContext: () =>
        ({
          resume: () => Promise.resolve(),
          close: () => Promise.resolve(),
        }) as unknown as AudioContext,
      getUserMedia: () => Promise.reject(undefined),
      connectSocket: () => {
        throw new Error('socket must not be dialed')
      },
    }
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    expect(opts.onStatus).toHaveBeenCalledWith(t('sttInitFailed'))
    expect(s.active).toBe(false)
  })

  it('loadWorklet reject: init-failed status, tracks stopped, ctx closed', async () => {
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {})
    const opts = makeOpts()
    let ctxClosed = false
    let tracksStopped = false
    // >80 chars: the breadcrumb must carry the truncated prefix only.
    const boom = new Error('w'.repeat(100))
    const deps: SttDeps = {
      createAudioContext: () =>
        ({
          resume: () => Promise.resolve(),
          close: () => {
            ctxClosed = true
            return Promise.resolve()
          },
        }) as unknown as AudioContext,
      getUserMedia: () =>
        Promise.resolve({
          getTracks: () => [{ stop: () => (tracksStopped = true) }],
        }) as unknown as MediaStream,
      loadWorklet: () => Promise.reject(boom),
      connectSocket: () => {
        throw new Error('socket must not be dialed')
      },
    }
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    expect(opts.onStatus).toHaveBeenCalledWith(t('sttInitFailed'))
    expect(tracksStopped).toBe(true)
    expect(ctxClosed).toBe(true)
    expect(s.active).toBe(false)
    expect(logSpy).toHaveBeenCalledWith('[stt] 4 FAIL worklet: ' + String(boom).slice(0, 80))
    logSpy.mockRestore()
  })

  it('toggle during assembly is a no-op; stop before start is inert', async () => {
    const opts = makeOpts()
    const { deps } = makeDeps()
    const s = new SttSession({ ...opts, deps })
    await expect(s.stop()).resolves.toBeUndefined() // never started: no throw
    const opts2 = makeOpts()
    const slowDeps: SttDeps = {
      ...deps,
      getUserMedia: () => new Promise<MediaStream>(() => {}), // never resolves
    }
    const s2 = new SttSession({ ...opts2, deps: slowDeps })
    void s2.toggle() // never resolves (getUserMedia pending forever)
    await s2.toggle() // assembling → no-op
    expect(s2.active).toBe(false)
  })

  // chat.ts calls stop() directly on connection loss — that races an
  // in-flight start() parked in the getUserMedia prompt. The teardown cannot
  // see the not-yet-assigned stream, so start() itself must refuse to
  // resurrect the session once torn.
  it('external stop() during assembly aborts start: mic released, no socket', async () => {
    const opts = makeOpts()
    let ctxClosed = false
    let tracksStopped = false
    let grantMic: ((s: MediaStream) => void) | null = null
    let parked: (() => void) | null = null
    const parkedAtGum = new Promise<void>((r) => {
      parked = r
    })
    const deps: SttDeps = {
      createAudioContext: () =>
        ({
          resume: () => Promise.resolve(),
          close: () => {
            ctxClosed = true
            return Promise.resolve()
          },
        }) as unknown as AudioContext,
      getUserMedia: () => {
        parked!() // start() has reached this await — signal before parking
        return new Promise<MediaStream>((resolve) => {
          grantMic = resolve
        })
      },
      loadWorklet: () => Promise.resolve({ disconnect: () => {} }),
      connectSocket: () => new MockWebSocket() as unknown as SttSocketShim,
    }
    const s = new SttSession({ ...opts, deps })
    const starting = s.toggle()
    await parkedAtGum // start() is now parked on the getUserMedia await
    await s.stop() // disconnect mid-assembly → fullTeardown, torn=true
    grantMic!({
      getTracks: () => [{ stop: () => (tracksStopped = true) }],
    } as unknown as MediaStream)
    await starting
    expect(tracksStopped).toBe(true)
    expect(ctxClosed).toBe(true)
    expect(MockWebSocket.instances.length).toBe(0)
    expect(opts.onUtteranceStart).not.toHaveBeenCalled()
    expect(s.active).toBe(false)
  })

  it('teardown disconnects worklet, stops tracks, closes ctx and socket', async () => {
    const { s, state, ws } = await startedSession()
    ws.dispatch('{"type":"done","text":""}')
    expect(state.workletDisconnected).toBe(true)
    expect(state.tracksStopped).toBe(true)
    expect(state.ctxClosed).toBe(true)
    expect(ws.closed).toBe(true)
    expect(s.active).toBe(false)
  })

  it('fullTeardown is idempotent: done then explicit teardown stays one listening:false', async () => {
    const { s, opts, ws } = await startedSession()
    ws.dispatch('{"type":"done","text":""}')
    s.teardown()
    const offCalls = (opts.onListening as ReturnType<typeof vi.fn>).mock.calls.filter(
      (c) => c[0] === false,
    )
    expect(offCalls.length).toBe(1)
  })

  // Restart after a finished round: ready must reset, or the new round's
  // cold-model frames bypass the pending buffer and the server drops them.
  it('restart after teardown buffers frames until the fresh ready', async () => {
    const opts = makeOpts()
    const cap: { onFrame?: (f: Float32Array) => void } = {}
    const { deps } = makeDeps(cap)
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws1 = MockWebSocket.instances[0]
    ws1.dispatch('{"type":"ready","mode":"batch"}')
    ws1.dispatch('{"type":"done","text":""}')
    expect(s.active).toBe(false)
    await s.toggle()
    const ws2 = MockWebSocket.instances[1]
    cap.onFrame!(new Float32Array([0.5]))
    expect(ws2.sentBinary.length).toBe(0)
    ws2.dispatch('{"type":"ready","mode":"batch"}')
    expect(ws2.sentBinary.length).toBe(1)
  })

  it('stop timer cleared on teardown: a later restart round survives the stale timeout', async () => {
    vi.useFakeTimers()
    const opts = makeOpts()
    const { deps } = makeDeps()
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws1 = MockWebSocket.instances[0]
    const p = s.toggle()
    await vi.advanceTimersByTimeAsync(0) // drain microtask: the stop frame lands
    ws1.dispatch('{"type":"done","text":"x"}')
    await p
    await s.toggle()
    const ws2 = MockWebSocket.instances[1]
    expect(s.active).toBe(true)
    vi.advanceTimersByTime(10000)
    // The stale timer firing here would report failure and tear down the
    // live restart round.
    expect(opts.onStatus).not.toHaveBeenCalledWith(t('sttTranscribeFailed'))
    expect(s.active).toBe(true)
    expect(ws2.closed).toBe(false)
  })

  // Stale first stop timer after done resolved only the second
  // stop (fullTeardown clears the LATEST stopTimer, not the overwritten
  // earlier handle) — the 313 torn branch is the only resolver for p1, and a
  // mutated branch reports a spurious failure after a successful done.
  it('stale first stop timer after done: p1 resolves, no spurious failure', async () => {
    vi.useFakeTimers()
    const opts = makeOpts()
    const { deps } = makeDeps()
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws1 = MockWebSocket.instances[0]
    const p1 = s.toggle() // arms t1 (fires at 10000)
    await vi.advanceTimersByTimeAsync(0) // drain microtask: the stop frame lands
    vi.advanceTimersByTime(1000)
    const p2 = s.toggle() // arms t2 (fires at 11000); stopTimer handle now t2
    await vi.advanceTimersByTimeAsync(0) // p2's stop frame lands
    ws1.dispatch('{"type":"done","text":"ok"}') // fullTeardown clears t2 only
    await p2
    vi.advanceTimersByTime(10000) // stale t1 fires with torn=true
    await p1
    expect(opts.onStatus).not.toHaveBeenCalledWith(t('sttTranscribeFailed'))
  }, 3000)

  it('diag breadcrumb carries the [stt] prefix', () => {
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {})
    const s = new SttSession(makeOpts())
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    ;(s as any).diag('mic granted')
    expect(logSpy).toHaveBeenCalledWith('[stt] mic granted')
    logSpy.mockRestore()
  })
})

// Native capture branch (APK WebView): openNativeCapture present → the
// browser capture trio must never run; the WS protocol, start frame, and
// teardown semantics are the shared code below the branch and stay
// byte-identical.
describe('SttSession native capture branch', () => {
  // Spy deps: browser-chain members throw AND count, so a single call both
  // fails the test and points at the leaked path. openNativeCapture records
  // the session's frame callback for driven frame tests.
  function nativeDeps(handleSpec: { micLevel?: () => number } = {}) {
    const calls = { stop: 0, ctx: 0, gum: 0, worklet: 0 }
    const handle: SttNativeCaptureHandle = {
      stop: () => {
        calls.stop++
      },
      ...(handleSpec.micLevel !== undefined ? { micLevel: handleSpec.micLevel } : {}),
    }
    let frameCb: ((f: Float32Array) => void) | null = null
    const deps: SttDeps = {
      createAudioContext: () => {
        calls.ctx++
        throw new Error('browser path must not run')
      },
      getUserMedia: () => {
        calls.gum++
        throw new Error('browser path must not run')
      },
      loadWorklet: () => {
        calls.worklet++
        throw new Error('browser path must not run')
      },
      connectSocket: () => new MockWebSocket() as unknown as SttSocketShim,
      openNativeCapture: (f: (fr: Float32Array) => void) => {
        frameCb = f
        return Promise.resolve(handle)
      },
    }
    return { deps, calls, frame: () => frameCb! }
  }

  it('start takes the native branch: browser trio untouched, start frame and listening intact', async () => {
    const opts = makeOpts({ getPromptTexts: () => ['gbot voice'] })
    const { deps, calls } = nativeDeps()
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    expect(calls.ctx).toBe(0)
    expect(calls.gum).toBe(0)
    expect(calls.worklet).toBe(0)
    const ws = MockWebSocket.instances[0]
    expect(JSON.parse(ws.sentText[0])).toEqual({ type: 'start', prompt: 'gbot voice' })
    expect(opts.onListening).toHaveBeenCalledWith(true)
    expect(opts.onUtteranceStart).toHaveBeenCalled()
    expect(s.active).toBe(true)
  })

  it('ptt rides the start frame identically on the native branch', async () => {
    const opts = makeOpts({ ptt: true, getPromptTexts: () => ['bias'] })
    const { deps } = nativeDeps()
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws = MockWebSocket.instances[0]
    expect(JSON.parse(ws.sentText[0])).toEqual({ type: 'start', prompt: 'bias', ptt: true })
  })
  // The daemon has zero desktop special cases: the start frame is byte-
  // identical in every shell (desktop frames ride the same socket after the
  // start, pushed in by the page's __voiceFrame sink).
  it('desktop shell: native branch keeps the plain start frame', async () => {
    vi.stubGlobal('chrome', { webview: {} })
    const opts = makeOpts({ ptt: true, getPromptTexts: () => ['bias'] })
    const { deps } = nativeDeps()
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws = MockWebSocket.instances[0]
    expect(JSON.parse(ws.sentText[0])).toEqual({ type: 'start', prompt: 'bias', ptt: true })
    vi.unstubAllGlobals()
  })
  it('desktop shell: browser branch keeps the plain start frame too', async () => {
    vi.stubGlobal('chrome', { webview: {} })
    const opts = makeOpts()
    const { deps } = makeDeps()
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws = MockWebSocket.instances[0]
    expect(JSON.parse(ws.sentText[0])).toEqual({ type: 'start', prompt: '' })
    vi.unstubAllGlobals()
  })
  it('APK start frame: GBotVoice vetoes the desktop shell even though chrome.webview exists', async () => {
    // The APK's WebMessageListener injects window.chrome.webview as a side
    // effect of GBotVoicePort — with only the WebView2 probe the APK would
    // take the desktop branch (its capture lives on GBotVoice) and go mute.
    // The APK start bytes must stay exactly as they are.
    vi.stubGlobal('chrome', { webview: {} })
    vi.stubGlobal('GBotVoice', {})
    const opts = makeOpts({ ptt: true, getPromptTexts: () => ['bias'] })
    const { deps } = nativeDeps()
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws = MockWebSocket.instances[0]
    expect(JSON.parse(ws.sentText[0])).toEqual({ type: 'start', prompt: 'bias', ptt: true })
    vi.unstubAllGlobals()
  })
  it('native stop: bridge voice-stop first, the ws stop frame only after the drain', async () => {
    const opts = makeOpts()
    let releaseDrain!: () => void
    const drained = new Promise<void>((resolve) => {
      releaseDrain = resolve
    })
    const calls = { stop: 0 }
    let frameCb: ((f: Float32Array) => void) | null = null
    const handle: SttNativeCaptureHandle = {
      stop: () => {
        calls.stop++
        return drained
      },
    }
    const deps: SttDeps = {
      createAudioContext: () => {
        throw new Error('browser path must not run')
      },
      getUserMedia: () => {
        throw new Error('browser path must not run')
      },
      loadWorklet: () => {
        throw new Error('browser path must not run')
      },
      connectSocket: () => new MockWebSocket() as unknown as SttSocketShim,
      openNativeCapture: (f) => {
        frameCb = f
        return Promise.resolve(handle)
      },
    }
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws = MockWebSocket.instances[MockWebSocket.instances.length - 1]!
    // Frames ride the socket only once the model is ready; before that they
    // sit in the pending buffer.
    ws.dispatch('{"type":"ready","mode":"batch"}')
    frameCb!(floatTo16Le(Float32Array.from([0.5])))
    const stopPromise = s.stop()
    // Capture stops first; while the drain is pending the ws stop frame
    // must not leave — the daemon would truncate everything behind it.
    expect(calls.stop).toBe(1)
    expect(ws.sentText.some((m) => m.includes('"stop"'))).toBe(false)
    // In-flight frame released by the pump after voice-stop: it still lands
    // on the socket, ahead of the stop frame.
    frameCb!(floatTo16Le(Float32Array.from([0.6])))
    releaseDrain()
    // Let the drain microtask send the stop frame; only then does the
    // daemon answer done.
    await drainTicks()
    ws.dispatch('{"type":"done","text":"ok"}')
    await stopPromise
    expect(ws.sentText.some((m) => m.includes('"stop"'))).toBe(true)
    // Exactly two frames reached the socket before the stop frame.
    expect(ws.sentBinary).toHaveLength(2)
  })

  // D1.5 round-trip proof, hand-written byte pairs (not re-encoded via
  // floatTo16Le itself): the native int16 → /32767 float path must land on
  // the same wire bytes as the browser worklet path.
  it('codec round-trip: n/32767 encodes to exactly n little-endian for every n', () => {
    const cases: Array<[number, number, number]> = [
      [-32767, 0x01, 0x80],
      [-1, 0xff, 0xff],
      [0, 0x00, 0x00],
      [1, 0x01, 0x00],
      [16384, 0x00, 0x40],
      [32767, 0xff, 0x7f],
    ]
    for (const [n, lo, hi] of cases) {
      expect(Array.from(floatTo16Le(new Float32Array([n / 32767])))).toEqual([lo, hi])
    }
    // Below the codec floor: -32768/32767 clamps to -1 → -32767 (the same
    // 1-LSB semantics an out-of-range browser sample gets).
    expect(Array.from(floatTo16Le(new Float32Array([-32768 / 32767])))).toEqual([0x01, 0x80])
  })

  // Entry (openNativeCapture) → middle (onFrame/pending/ready) → side
  // effect (WS binary send) → output (done + handle stopped).
  it('full chain: 512×0.5 frame → exact 1024-byte s16le on the wire; done stops the handle', async () => {
    const opts = makeOpts()
    const { deps, calls, frame } = nativeDeps()
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const ws = MockWebSocket.instances[0]
    ws.dispatch('{"type":"ready","mode":"batch"}')
    frame()(new Float32Array(512).fill(0.5))
    expect(ws.sentBinary.length).toBe(1)
    expect(ws.sentBinary[0].byteLength).toBe(1024)
    // 0.5×32767 = 16383.5 → Math.round (ties toward +∞) → 16384 = 0x4000.
    const u8 = new Uint8Array(ws.sentBinary[0])
    expect(u8[0]).toBe(0x00)
    expect(u8[1]).toBe(0x40)
    ws.dispatch('{"type":"done","text":"hi"}')
    expect(opts.onDone).toHaveBeenCalledWith('hi')
    expect(calls.stop).toBe(1)
    expect(s.active).toBe(false)
  })

  it('openNativeCapture rejecting NotAllowedError: mic-denied status, no socket dialed', async () => {
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {})
    const opts = makeOpts()
    const deps: SttDeps = {
      connectSocket: () => {
        throw new Error('socket must not be dialed')
      },
      openNativeCapture: () =>
        Promise.reject(
          Object.assign(new Error('mic permission denied'), { name: 'NotAllowedError' }),
        ),
    }
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    expect(opts.onStatus).toHaveBeenCalledWith(t('sttMicDenied'))
    expect(MockWebSocket.instances.length).toBe(0)
    expect(s.active).toBe(false)
    expect(logSpy).toHaveBeenCalledWith('[stt] 2 FAIL native capture: NotAllowedError')
    logSpy.mockRestore()
  })

  // Capture-leak regression anchor: the shared handshake-failure block is
  // the native branch's ONLY unwind point — losing the nativeCapture cleanup
  // here leaves the AudioRecord live (privacy indicator on).
  it('ws closes mid-handshake: report, and the native handle is released exactly once', async () => {
    const opts = makeOpts()
    const { deps, calls } = nativeDeps({ micLevel: () => 0.42 })
    const { sock } = manualSock()
    const s = new SttSession({
      ...opts,
      deps: { ...deps, connectSocket: () => sock as unknown as SttSocketShim },
    })
    const pending = s.toggle()
    await vi.waitFor(() => expect(sock.onclose).toBeTruthy())
    sock.onclose!()
    await pending
    expect(opts.onStatus).toHaveBeenCalledWith(t('sttTranscribeFailed'))
    expect(opts.onListening).not.toHaveBeenCalled()
    expect(calls.stop).toBe(1)
    // micRMS is the observable proxy for nativeCapture=null: a leaked
    // handle would still answer 0.42 here.
    expect(s.micRMS()).toBe(0)
  })

  it('teardown while openNativeCapture is pending: late handle stopped once, no status', async () => {
    const opts = makeOpts()
    let grant: ((h: SttNativeCaptureHandle) => void) | null = null
    let opened = false
    const deps: SttDeps = {
      connectSocket: () => {
        throw new Error('socket must not be dialed')
      },
      openNativeCapture: () =>
        new Promise<SttNativeCaptureHandle>((resolve) => {
          opened = true
          grant = resolve
        }),
    }
    const s = new SttSession({ ...opts, deps })
    const starting = s.toggle()
    expect(opened).toBe(true) // openNativeCapture is invoked synchronously
    s.teardown()
    let stopCalls = 0
    grant!({
      stop: () => {
        stopCalls++
      },
    })
    await starting
    expect(stopCalls).toBe(1)
    expect(opts.onStatus).not.toHaveBeenCalled()
    expect(s.active).toBe(false)
  })

  it('done auto-teardown stops the native capture exactly once; idempotent re-teardown adds nothing', async () => {
    const opts = makeOpts()
    const { deps, calls } = nativeDeps()
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    MockWebSocket.instances[0].dispatch('{"type":"done","text":"ok"}')
    expect(calls.stop).toBe(1)
    s.teardown()
    expect(calls.stop).toBe(1)
  })

  it('manual stop timing out (no done) still stops the native capture', async () => {
    vi.useFakeTimers()
    const opts = makeOpts()
    const { deps, calls } = nativeDeps()
    const s = new SttSession({ ...opts, deps })
    await s.toggle()
    const p = s.toggle() // stop direction
    await vi.advanceTimersByTimeAsync(0) // drain microtask: the stop frame lands
    vi.advanceTimersByTime(10000)
    await p
    expect(calls.stop).toBe(1)
    expect(opts.onListening).toHaveBeenCalledWith(false)
  })

  it('micRMS reads the native handle: micLevel when present, 0 when absent or torn down', async () => {
    const opts = makeOpts({ ptt: true })
    const withLevel = nativeDeps({ micLevel: () => 0.42 })
    const s1 = new SttSession({ ...opts, deps: withLevel.deps })
    expect(s1.micRMS()).toBe(0) // before start: no handle yet
    await s1.start()
    expect(s1.micRMS()).toBe(0.42)
    s1.teardown()
    expect(s1.micRMS()).toBe(0)
    const noLevel = nativeDeps()
    const s2 = new SttSession({ ...opts, deps: noLevel.deps })
    await s2.start()
    expect(s2.micRMS()).toBe(0)
    s2.teardown()
  })
})
