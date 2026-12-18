import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { probeDesktopBridge, decodeFrame } from './desktop_stt'
import { floatTo16Le } from './stt'
import type { SttDeps, SttNativeCaptureHandle } from './stt'

// Controllable WebSocket fake (the chat.test.ts MockSttWS pattern): the
// constructor records the instance; handlers are assigned by the code under
// test. No auto-open — the desktop wrapper never dials a bridge socket, and
// the /ws/stt socket's open is stt.ts's business.
class MockWS {
  static instances: MockWS[] = []
  static OPEN = 1
  binaryType = ''
  readyState = 0
  closed = false
  onopen: (() => void) | null = null
  onclose: (() => void) | null = null
  onerror: (() => void) | null = null
  onmessage: ((ev: { data: unknown }) => void) | null = null
  sent: string[] = []
  constructor() {
    MockWS.instances.push(this)
  }
  send(data: string): void {
    this.sent.push(data)
  }
  close(): void {
    if (this.closed) return
    this.closed = true
    this.readyState = 3
    this.onclose?.()
  }
}

const lastWS = (): MockWS => MockWS.instances[MockWS.instances.length - 1]

// The WebView2 bridge the detection probe keys on: postMessage records the
// control strings the adapter signals (control JSON and the runtime-ready
// self-report ride the same channel).
let posted: string[] = []

const stubDesktop = (): void => {
  vi.stubGlobal('chrome', {
    webview: {
      postMessage: (msg: string) => {
        posted.push(msg)
      },
    },
  })
}

const probeDeps = (): SttDeps => {
  stubDesktop()
  const deps = probeDesktopBridge()
  if (!deps?.openNativeCapture) throw new Error('probe returned no native deps')
  return deps
}

// freshDeps is the module as a page that has never dialed: the pre-dial error
// buffer only exists in that state, and the shared instance imported above has
// already recorded a socket in the tests before it.
const freshDeps = async (): Promise<SttDeps> => {
  vi.resetModules()
  stubDesktop()
  const mod = await import('./desktop_stt')
  const deps = mod.probeDesktopBridge()
  if (!deps?.openNativeCapture || !deps.connectSocket) {
    throw new Error('probe returned no desktop deps')
  }
  return deps
}

// The error replay connectSocket schedules is a microtask (queueMicrotask), so
// one await yields past it — stt.ts assigns onmessage in the statement right
// after connectSocket returns, which is the ordering being pinned here.
const flush = (): Promise<void> => Promise.resolve()

// sendVoiceText drives the ExecJS entry Go uses for capture errors.
const sendVoiceText = (msg: { type?: string; message?: string } | null): void => {
  const w = window as unknown as {
    __voiceText: (msg: { type?: string; message?: string } | null) => void
  }
  w.__voiceText(msg)
}

// toB64 turns s16le bytes into the base64 payload Go's pump puts on
// window.__voiceFrame.
const toB64 = (bytes: Uint8Array): string => {
  let s = ''
  for (const b of bytes) s += String.fromCharCode(b)
  return btoa(s)
}

describe('desktop dictation adapter', () => {
  beforeEach(() => {
    MockWS.instances = []
    posted = []
    const w = window as unknown as Record<string, unknown>
    delete w.__voiceFrame
    delete w.__voiceLevel
    delete w.__voiceText
    vi.stubGlobal('WebSocket', MockWS)
  })
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('probe: no WebView2 bridge → no deps, no receivers (browser path untouched)', () => {
    expect(window.chrome).toBeUndefined()
    expect(probeDesktopBridge()).toBeUndefined()
    const w = window as unknown as Record<string, unknown>
    expect(w.__voiceFrame).toBeUndefined()
    expect(w.__voiceLevel).toBeUndefined()
    expect(w.__voiceText).toBeUndefined()
  })

  it('probe: WebView2 bridge → native deps only, all three receivers installed', () => {
    const deps = probeDeps()
    expect(deps.openNativeCapture).toBeTypeOf('function')
    expect(deps.connectSocket).toBeTypeOf('function')
    // Native branch only: no browser capture seams on the deps.
    expect(deps.getUserMedia).toBeUndefined()
    expect(deps.createAudioContext).toBeUndefined()
    const w = window as unknown as Record<string, unknown>
    expect(w.__voiceFrame).toBeTypeOf('function')
    expect(w.__voiceLevel).toBeTypeOf('function')
    expect(w.__voiceText).toBeTypeOf('function')
    // A URL window never receives the injected Wails runtime, so nothing
    // else posts the ready message that unlocks the framework's ExecJS
    // queue (frame/level/error callbacks would stay queued forever) — the
    // probe announces it, exactly once even across re-probes.
    expect(posted).toEqual(['wails:runtime:ready'])
    probeDesktopBridge()
    expect(posted).toEqual(['wails:runtime:ready'])
  })

  it('probe: APK shape (GBotVoice alongside chrome.webview) → no desktop deps', () => {
    // The APK's GBotVoicePort WebMessageListener injects window.chrome.webview
    // as a side effect; GBotVoice itself is the APK-only control object that
    // must veto the desktop shell, or the APK would take the desktop branch
    // (its capture lives on GBotVoice) and go mute.
    stubDesktop()
    vi.stubGlobal('GBotVoice', {})
    expect(probeDesktopBridge()).toBeUndefined()
    const w = window as unknown as Record<string, unknown>
    expect(w.__voiceFrame).toBeUndefined()
    expect(w.__voiceLevel).toBeUndefined()
    expect(w.__voiceText).toBeUndefined()
    expect(posted).toEqual([])
  })

  it('session: start/stop post bare JSON control (no wails: prefix, host raw handler)', async () => {
    const deps = probeDeps()
    const handle: SttNativeCaptureHandle = await deps.openNativeCapture!(() => {})
    handle.stop()
    // The runtime-ready self-report may or may not precede these (module
    // flag from an earlier probe) — the control JSON itself is what pins
    // the protocol: plain JSON, no wails: prefix.
    expect(posted.filter((m) => m !== 'wails:runtime:ready')).toEqual([
      '{"type":"voice-start"}',
      '{"type":"voice-stop"}',
    ])
    // The control channel carries no socket traffic: the page dials its own
    // /ws/stt through connectSocket, not through the WebView2 bridge.
    expect(MockWS.instances).toHaveLength(0)
  })

  it('__voiceFrame decodes s16le base64 into the session sink (exact codec parity)', async () => {
    const deps = probeDeps()
    const sink: Float32Array[] = []
    const handle = await deps.openNativeCapture!((f) => sink.push(f))
    // n/32767 floats encode to exact int16 n and decode back exactly —
    // the same byte-for-byte parity the browser worklet path guarantees.
    const want = Float32Array.from([0, 16384 / 32767, -8192 / 32767, 1, -1])
    const frame = floatTo16Le(want)
    ;(window as unknown as { __voiceFrame: (b64: string) => void }).__voiceFrame(toB64(frame))
    expect(sink).toHaveLength(1)
    expect(sink[0]).toEqual(want)
    // In order, frame after frame. The decode quantizes to the int16 grid
    // (±0.5/32767), the same tolerance the APK frame path carries.
    const second = floatTo16Le(Float32Array.from([0.25, -0.5]))
    ;(window as unknown as { __voiceFrame: (b64: string) => void }).__voiceFrame(toB64(second))
    expect(sink).toHaveLength(2)
    expect(sink[1][0]).toBeCloseTo(0.25, 4)
    expect(sink[1][1]).toBeCloseTo(-0.5, 4)
    // Release semantics (the drain): the sink stays live after stop() until
    // Go's tail marker — the frames still queued in the ExecJS pipeline ARE
    // the utterance tail and must reach the sink. Only the marker (or the
    // timeout) closes it; a later frame is dropped, not delivered into a
    // torn-down utterance.
    handle.stop()
    ;(window as unknown as { __voiceFrame: (b64: string) => void }).__voiceFrame(toB64(frame))
    expect(sink).toHaveLength(3)
    ;(window as unknown as { __voiceTail: () => void }).__voiceTail()
    ;(window as unknown as { __voiceFrame: (b64: string) => void }).__voiceFrame(toB64(frame))
    expect(sink).toHaveLength(3)
  })

  it('__voiceFrame ignores non-strings, empty and garbled payloads', async () => {
    const deps = probeDeps()
    const sink: Float32Array[] = []
    await deps.openNativeCapture!((f) => sink.push(f))
    const voiceFrame = (window as unknown as { __voiceFrame: (b64: string) => void }).__voiceFrame
    expect(() => voiceFrame(undefined as unknown as string)).not.toThrow()
    expect(() => voiceFrame('')).not.toThrow()
    // A truncated/garbled base64 payload throws in atob: the frame is dropped,
    // it must never surface as an uncaught page error mid-utterance.
    expect(() => voiceFrame('!!!not base64!!!')).not.toThrow()
    expect(() => voiceFrame('YWJjZA==x')).not.toThrow()
    expect(sink).toHaveLength(0)
  })

  it('latest opener wins the frame sink; the superseded drain never clears the new sink', async () => {
    vi.useFakeTimers()
    const deps = probeDeps()
    const sink1: Float32Array[] = []
    const sink2: Float32Array[] = []
    await deps.openNativeCapture!((f) => sink1.push(f))
    const h2 = await deps.openNativeCapture!((f) => sink2.push(f))
    const frame = floatTo16Le(Float32Array.from([0.5]))
    ;(window as unknown as { __voiceFrame: (b64: string) => void }).__voiceFrame(toB64(frame))
    expect(sink1).toHaveLength(0)
    expect(sink2).toHaveLength(1)
    // The APK semantics verbatim: the shared slot clears on ANY handle's
    // stop — sessions are UI-mutually-exclusive, so overlap is defensive
    // only, and a cleared sink is the safe side (frames dropped, not
    // delivered into a dead utterance).
    h2.stop()
    ;(window as unknown as { __voiceFrame: (b64: string) => void }).__voiceFrame(toB64(frame))
    // Drain semantics: the stop holds the sink open for the queued tail.
    expect(sink2).toHaveLength(2)
    // The quick-press trap: a NEW session opening inside the previous
    // release's drain window, then the stale drain firing (marker or its
    // 400ms timeout) — the fresh sink must survive both.
    const h3 = await deps.openNativeCapture!((f) => sink2.push(f))
    ;(window as unknown as { __voiceFrame: (b64: string) => void }).__voiceFrame(toB64(frame))
    expect(sink2).toHaveLength(3) // lands in the new session's sink
    ;(window as unknown as { __voiceTail: () => void }).__voiceTail()
    vi.advanceTimersByTime(400) // the stale drain's timeout fires
    ;(window as unknown as { __voiceFrame: (b64: string) => void }).__voiceFrame(toB64(frame))
    expect(sink2).toHaveLength(4) // the fresh sink is still live
    void h3
    vi.useRealTimers()
  })

  // The desktop release race the APK never has (Kotlin joins its capture
  // thread, so its frames precede the stop frame by construction): here the
  // pump's frames and the page's own stop frame share one main thread with
  // no ordering guarantee, so a stop frame that outruns the queued frames
  // truncates the utterance tail at the daemon. stop() must therefore
  // resolve only after Go's tail marker — pushed as the LAST ExecJS, FIFO
  // after every frame script — has run.
  it('release: stop() resolves only after the tail marker lands behind all frames', async () => {
    const deps = probeDeps()
    const sink: Float32Array[] = []
    const handle = await deps.openNativeCapture!((f) => sink.push(f))
    const w = window as unknown as {
      __voiceFrame?: (b64: string) => void
      __voiceTail?: () => void
    }
    // Release: voice-stop is posted, but two frames are still queued.
    const release = handle.stop()
    w.__voiceFrame!(toB64(floatTo16Le(Float32Array.from([0.1]))))
    w.__voiceFrame!(toB64(floatTo16Le(Float32Array.from([0.2]))))
    expect(sink).toHaveLength(2)
    let drained = false
    void Promise.resolve(release).then(() => {
      drained = true
    })
    await flush()
    // No tail marker yet: the drain holds — a ws stop frame sent now would
    // race the frames still in flight.
    expect(drained).toBe(false)
    // Go's tail marker (the last script it pushes) lands: drain completes.
    w.__voiceTail!()
    await flush()
    expect(drained).toBe(true)
  })

  it('levels ride __voiceLevel into micLevel; non-numbers ignored', async () => {
    const deps = probeDeps()
    const handle: SttNativeCaptureHandle = await deps.openNativeCapture!(() => {})
    expect(handle.micLevel?.()).toBe(0)
    ;(window as unknown as { __voiceLevel: (v: number) => void }).__voiceLevel(0.5)
    expect(handle.micLevel?.()).toBe(0.5)
    ;(window as unknown as { __voiceLevel: (v: number) => void }).__voiceLevel('x' as unknown as number)
    expect(handle.micLevel?.()).toBe(0.5)
  })

  it('connectSocket records the live socket with arraybuffer frames', () => {
    const deps = probeDeps()
    const sock = deps.connectSocket!()
    expect(lastWS().binaryType).toBe('arraybuffer')
    expect(sock).toBe(lastWS())
  })

  it('__voiceText error injects into the live socket fail path', async () => {
    const deps = probeDeps()
    deps.connectSocket!()
    const seen: unknown[] = []
    lastWS().onmessage = (ev) => seen.push(ev.data)
    ;(
      window as unknown as { __voiceText: (msg: { type?: string; message?: string }) => void }
    ).__voiceText({ type: 'error', message: 'device lost' })
    expect(seen).toEqual([JSON.stringify({ type: 'error', message: 'device lost' })])
  })

  it('__voiceText non-error types never reach the socket', async () => {
    const deps = probeDeps()
    deps.connectSocket!()
    let calls = 0
    lastWS().onmessage = () => {
      calls++
    }
    sendVoiceText({ type: 'level', message: 'x' })
    sendVoiceText(null)
    expect(calls).toBe(0)
  })

  it('capture error before the dial is buffered and replayed onto the socket', async () => {
    const deps = await freshDeps()
    const err = { type: 'error', message: 'capture failed' }
    // Go's error signal lands in the window between voice-start (the capture
    // open) and the session's /ws/stt dial — on a machine with no microphone
    // it is the first thing back.
    sendVoiceText({ type: 'level', message: 'x' })
    sendVoiceText(err)
    // stt.ts's order: connectSocket, then onmessage on the next statement.
    const sock = deps.connectSocket!()
    const seen: unknown[] = []
    sock.onmessage = (ev) => seen.push(ev.data)
    await flush()
    // The error reaches the session's fail path verbatim — the same payload a
    // real upstream /ws/stt error carries.
    expect(seen).toEqual([JSON.stringify(err)])
    // One-shot: a later dial of the same page never re-fires the old error.
    const sock2 = deps.connectSocket!()
    const seen2: unknown[] = []
    sock2.onmessage = (ev) => seen2.push(ev.data)
    await flush()
    expect(seen2).toEqual([])
  })

  it('a new press drops the error buffered by the attempt before it', async () => {
    const deps = await freshDeps()
    sendVoiceText({ type: 'error', message: 'capture failed' })
    // The buffered error's session never dialed (an immediate stop); the next
    // press must not inherit its failure.
    await deps.openNativeCapture!(() => {})
    const sock = deps.connectSocket!()
    let calls = 0
    sock.onmessage = () => {
      calls++
    }
    await flush()
    expect(calls).toBe(0)
  })

  it('decodeFrame: empty base64 is an empty frame; codec mirrors stt_native.ts', () => {
    expect(decodeFrame('')).toHaveLength(0)
    // -32768 byte pattern: the decode lands within float32 rounding of
    // -32768/32767 (the 1-LSB clamp asymmetry stt_native.ts documents for
    // the APK path).
    const bytes = new Uint8Array([0x00, 0x80]) // little-endian -32768
    expect(decodeFrame(toB64(bytes))[0]).toBeCloseTo(-32768 / 32767, 6)
  })
})
