// protocol.js unit tests: the speech bridge keeps no process of its own —
// the daemon Manager owns the serve — so the tests pin the mirror, not a
// spawner: serveState mapping from host.serviceState (phases, the unix-sec
// start, rss, the config's model/device), the incremental serviceLogTail
// reads behind the Monitor's request rows (offset advance, partial-line
// buffering, no double-parsing), the service-frame push, the config frame's
// normalization reply, and the still-spawning query paths (devices, models,
// pulls). Every test installs a fresh globalThis.host (serviceState and
// serviceLogTail answer programmatically) and re-imports the module via
// vi.resetModules.
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from 'vitest'

type SpawnOpts = { cmd: string; args?: string[] }

interface FakeProc {
  pid: number
  pty: false
  killed: boolean
  dataCb: ((b: Buffer) => void) | null
  exitCb: ((code: number) => void) | null
  exitedCode: number | null
  onData: (cb: (b: Buffer) => void) => void
  onExit: (cb: (code: number) => void) => void
  kill: () => void
}

// HostStub IS the object installed as globalThis.host; the tests read the
// observation fields (spawnLog, procs, chLog, state, tails) off it.
interface HostStub {
  config: Record<string, unknown> | null
  binPath: string | null
  serviceState: Mock
  logTailRes: { data: string; nextOffset: number } | null
  serviceLogTail: Mock
  lastOffset: number
  spawnLog: SpawnOpts[]
  procs: FakeProc[]
  channelNames: string[]
  log: Mock
  chLog: string[]
  onMessage: ((m: string) => void) | null
  channel: (name: string) => { send: (s: string) => void; onMessage: (cb: (m: string) => void) => void }
  bin: Mock
  procRSS: Mock
  setenv: Mock
  spawn: (opts: SpawnOpts) => Promise<FakeProc>
}

// A Manager-shaped service state, exactly what host.serviceState hands over
// (the JSON tag names, zero fields omitted Go-side).
function svcState(over: Record<string, unknown> = {}): Record<string, unknown> {
  return Object.assign({ id: 'speech', state: 'off' }, over)
}

const BIN = '/fake/home/.gbot/bin/speech'

// The normalized no-config default, exactly as the frames must carry it.
const DEFAULT_CONFIG = {
  host: '127.0.0.1',
  port: 8084,
  backend: 'auto',
  device: null,
  skipSilence: true,
  noiseRemoval: false,
  model: null,
  ttsModel: '',
}

// speech devices --json as the real 0.20.0 binary answers it (one noise
// line ahead, single-line JSON).
const DEVICES_JSON =
  '{"devices":[{"name":"CPU","description":"Intel(R) Xeon(R) CPU E5-2696 v3","kind":"cpu"},' +
  '{"name":"CUDA0","description":"NVIDIA GeForce RTX 4060 Ti","kind":"gpu"},' +
  '{"name":"CUDA1","description":"Tesla P40","kind":"gpu"}]}'

// speech models --json: qwen3-asr-1.7b's Q8_0 file is the SECOND entry (the
// type match must not stop at files[0]); reazonspeech-v2 has no type match
// (the first file is the fallback); haru-4b is outside the display catalog.
const MODELS_JSON =
  '{"version":"0.20.0","models":[' +
  '{"name":"qwen3-asr-0.6b","task":"recognition","type":"Q8_0","files":[{"type":"Q8_0","size":840000000,"fetched":true}]},' +
  '{"name":"qwen3-asr-1.7b","task":"recognition","type":"Q8_0","files":[{"type":"Q4_K_M","size":730000000,"fetched":true},{"type":"Q8_0","size":2180000000,"fetched":false}]},' +
  '{"name":"reazonspeech-v2","task":"recognition","type":"Q8_0","files":[{"type":"F16","size":660000000,"fetched":true}]},' +
  '{"name":"haru-4b","task":"synthesis","type":"Q8_0","files":[{"type":"Q8_0","size":1000000000,"fetched":true}]}]}'

// Request rows as the real serve prints them; the GET row is the noise case.
const REQ_ROW_WITH_REGIONS =
  '17:01:13  POST /v1/audio/transcriptions    200     1.09 s of audio at 16000 Hz: waited 0.000 s, 1 regions, 9 bytes of text in 0.183 s'
const REQ_ROW_PLAIN =
  '18:49:49  POST /v1/audio/transcriptions    200     1.00 s of audio at 16000 Hz: waited 0.001 s, 0 bytes of text in 0.424 s'
const REQ_ROW_TTS =
  '00:25:36  POST /v1/audio/speech            200     voice aiden, seed 7467155683952739: waited 0.000 s, time to first audio 0.046 s, 6.24 s of audio in 2.248 s'
const REQ_ROW_HEALTH = '18:49:15  GET  /health                     200'

function makeProc(pid: number): FakeProc {
  const proc: FakeProc = {
    pid,
    pty: false,
    killed: false,
    dataCb: null,
    exitCb: null,
    exitedCode: null,
    onData: (cb) => {
      proc.dataCb = cb
    },
    onExit: (cb) => {
      // The real host.onExit delivers at once for an already-exited proc;
      // a preset exitedCode makes the registration itself the exit event,
      // with no timers to race the test's flush window.
      if (proc.exitedCode !== null) {
        cb(proc.exitedCode)
        return
      }
      proc.exitCb = cb
    },
    kill: () => {
      proc.killed = true
    },
  }
  return proc
}

function makeHost(
  config: Record<string, unknown> | null,
  opts: { binPath?: string | null; state?: Record<string, unknown> | null; probeOk?: boolean } = {},
): HostStub {
  let pidSeq = 100
  const host: HostStub = {
    config,
    binPath: opts.binPath === undefined ? BIN : opts.binPath,
    serviceState: vi.fn(() => (opts.state === undefined ? svcState() : opts.state)),
    logTailRes: null,
    serviceLogTail: vi.fn(function (id: string, offset: number) {
      if (host.logTailRes === null) return null
      expect(id).toBe('speech')
      expect(offset).toBe(host.lastOffset!)
      host.lastOffset = host.logTailRes.nextOffset
      return host.logTailRes
    }),
    lastOffset: 0,
    spawnLog: [],
    procs: [],
    channelNames: [],
    log: vi.fn(),
    chLog: [],
    onMessage: null,
    channel: (name) => {
      host.channelNames.push(name)
      return {
        send: (s: string) => {
          host.chLog.push(s)
        },
        onMessage: (cb: (m: string) => void) => {
          host.onMessage = cb
        },
      }
    },
    bin: vi.fn((name: string) => (name === 'speech' ? host.binPath : null)),
    dataDir: '/data',
    procRSS: vi.fn(() => 2656 * 1024),
    setenv: vi.fn(),
    spawn: (spawnOpts: SpawnOpts) => {
      // The HF endpoint probe is internal noise: it never enters spawnLog
      // and always fails fast, so business spawn assertions stay clean.
      if (spawnOpts.cmd === 'curl') {
        const probe = makeProc(++pidSeq)
        // probeOk: only the official endpoint answers. With both answering
        // on the same millisecond the tie is ordered by microtask scheduling,
        // which a loaded runner flips - not a race this pin can own.
        const official = ((spawnOpts.args ?? []) as string[])[3]?.includes('huggingface.co') ?? false
        probe.exitedCode = opts.probeOk && official ? 0 : 1
        return Promise.resolve(probe)
      }
      host.spawnLog.push(spawnOpts)
      const proc = makeProc(++pidSeq)
      host.procs.push(proc)
      return Promise.resolve(proc)
    },
  }
  ;(globalThis as Record<string, unknown>).host = host
  return host
}

async function load(
  config: Record<string, unknown> | null,
  opts: { binPath?: string | null; state?: Record<string, unknown> | null } = {},
): Promise<HostStub> {
  const host = makeHost(config, opts)
  vi.resetModules()
  await import('../../plugins-speech/protocol.js')
  if (!host.onMessage) throw new Error('protocol.js never registered ch.onMessage')
  return host
}

// setImmediate hops flush the promise chains (spawn resolve, query parse,
// Promise.all) far enough for their replies to land.
const flush = async (n = 5): Promise<void> => {
  for (let i = 0; i < n; i++) await new Promise<void>((resolve) => setImmediate(resolve))
}

async function sendFrame(host: HostStub, frame: unknown): Promise<void> {
  host.onMessage!(JSON.stringify(frame))
  await flush(3)
}

function replies(host: HostStub): Record<string, unknown>[] {
  return host.chLog.map((s) => JSON.parse(s) as Record<string, unknown>)
}

const repliesOf = (host: HostStub, type: string): Record<string, unknown>[] =>
  replies(host).filter((r) => r.type === type)

// feed lines into a proc's data stream; the line parsers run synchronously.
const feed = (proc: FakeProc, text: string): void => {
  proc.dataCb!(Buffer.from(text))
}

const OFF_SERVE = {
  phase: 'off',
  model: null,
  ttsModel: null,
  device: null,
  loadedDevice: null,
  startedAt: null,
  uptimeSec: null,
  error: null,
}

describe('speech protocol bridge', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })
  afterEach(() => {
    delete (globalThis as Record<string, unknown>).host
  })

  it('a reachable official endpoint is published as the process HF_ENDPOINT', async () => {
    const host = await load({ model: 'qwen3-asr-0.6b' }, { probeOk: true })
    await flush(6)
    expect(host.setenv).toHaveBeenCalledWith('HF_ENDPOINT', 'https://huggingface.co')
  })
  it('a pull with no speech binary reports the loss instead of hanging at 0%', async () => {
    const host = await load({ model: 'qwen3-asr-0.6b' })
    host.bin.mockReturnValueOnce(null) // the binary vanished since boot
    host.onMessage!(JSON.stringify({ type: 'pull', model: 'nemotron-3.5-transcribe' }))
    await flush(4)
    const done = host.chLog.map((s) => JSON.parse(s) as Record<string, unknown>).find((r) => r.type === 'pullDone')
    expect(done).toMatchObject({ model: 'nemotron-3.5-transcribe', ok: false, error: 'the speech binary is missing' })
  })
  it('a probe where nothing answers publishes no endpoint at all', async () => {
    // The default curl mock fails both endpoints: the winner stays unset and
    // the environment stays untouched — the default direct URL stands.
    const host = await load({ model: 'qwen3-asr-0.6b' })
    await flush(6)
    expect(host.setenv).not.toHaveBeenCalled()
  })
  it('opens one channel and never spawns a serve', async () => {
    const host = await load({ model: 'qwen3-asr-0.6b' })
    expect(host.channelNames).toEqual(['speech'])
    expect(host.onMessage).toBeTypeOf('function')
    // The Manager owns the serve: no spawn at load, whatever the config says.
    expect(host.spawnLog).toEqual([])
    expect(host.serviceState).toHaveBeenCalledWith('speech')
  })

  it('a load with the service already ready pushes the ready serveState', async () => {
    const host = await load({ model: 'qwen3-asr-0.6b', backend: 'cpu' }, {
      state: svcState({ state: 'ready', hostPort: 8123, startedAt: 1700000000 }),
    })
    // The load-time refresh must say so without waiting for a card.
    const states = repliesOf(host, 'serveState')
    expect(states).toHaveLength(1)
    const serve = states[0].serve as Record<string, unknown>
    expect(serve.phase).toBe('ready')
    expect(serve.model).toBe('qwen3-asr-0.6b')
    expect(serve.device).toBe('cpu')
    expect(serve.startedAt).toBe(1700000000)
    expect(serve.error).toBeNull()
  })

  describe('serveState mapping', () => {
    // Each Manager state and the card phase it must become.
    it.each([
      ['off', 'off'],
      ['starting', 'starting'],
      ['ready', 'ready'],
      ['crashed', 'exited'],
      ['missing', 'exited'],
      ['stopped', 'off'],
    ])('state %s maps to the card phase', async (state, phase) => {
      const host = await load({ model: 'qwen3-asr-0.6b' }, { state: svcState({ state }) })
      await sendFrame(host, { type: 'status' })
      const serve = repliesOf(host, 'status')[0].serve as Record<string, unknown>
      expect(serve.phase).toBe(phase)
    })

    it('starting/ready carry the config model and device, off does not', async () => {
      const cfg = { model: 'qwen3-asr-0.6b', backend: 'cuda', device: 1 }
      const host = await load(cfg, { state: svcState({ state: 'ready', startedAt: 1700000000 }) })
      await sendFrame(host, { type: 'status' })
      const serve = repliesOf(host, 'status')[0].serve as Record<string, unknown>
      expect(serve.model).toBe('qwen3-asr-0.6b')
      expect(serve.device).toBe('CUDA1')
      expect(serve.uptimeSec).toBeTypeOf('number')
      expect((serve.uptimeSec as number) >= 0).toBe(true)

      const host2 = await load(cfg, { state: svcState({ state: 'stopped', startedAt: 1700000000 }) })
      await sendFrame(host2, { type: 'status' })
      const serve2 = repliesOf(host2, 'status')[0].serve as Record<string, unknown>
      expect(serve2.model).toBeNull()
      expect(serve2.device).toBeNull()
      expect(serve2.startedAt).toBeNull()
    })

    it('a crash carries the Manager error, not a silent off', async () => {
      const host = await load({ model: 'qwen3-asr-0.6b' }, {
        state: svcState({ state: 'crashed', error: 'exited: exit status 1; speech: io: cannot listen' }),
      })
      await sendFrame(host, { type: 'status' })
      const serve = repliesOf(host, 'status')[0].serve as Record<string, unknown>
      expect(serve.phase).toBe('exited')
      expect(serve.error).toContain('cannot listen')
    })

    it('an unwired serviceState leaves the view off and pushes nothing', async () => {
      const host = await load({ model: 'qwen3-asr-0.6b' }, { state: null })
      await sendFrame(host, { type: 'status' })
      const serve = repliesOf(host, 'status')[0].serve as Record<string, unknown>
      expect(serve).toEqual(OFF_SERVE)
      expect(repliesOf(host, 'serveState')).toEqual([])
    })
  })

  describe('service frames', () => {
    it('a service frame updates the view and pushes only on change', async () => {
      const host = await load({ model: 'qwen3-asr-0.6b' }, { state: svcState({ state: 'stopped' }) })
      await sendFrame(host, { type: 'service', service: svcState({ state: 'starting' }) })
      expect(repliesOf(host, 'serveState')).toHaveLength(1)
      expect((repliesOf(host, 'serveState')[0].serve as Record<string, unknown>).phase).toBe('starting')

      // The same state again (a reload re-emits) is no news.
      await sendFrame(host, { type: 'service', service: svcState({ state: 'starting' }) })
      expect(repliesOf(host, 'serveState')).toHaveLength(1)

      // Ready lands, the push follows.
      await sendFrame(host, { type: 'service', service: svcState({ state: 'ready', startedAt: 1700000000 }) })
      expect(repliesOf(host, 'serveState')).toHaveLength(2)
      expect((repliesOf(host, 'serveState')[1].serve as Record<string, unknown>).phase).toBe('ready')
    })

    it('a malformed service frame is dropped', async () => {
      const host = await load(null, { state: svcState({ state: 'stopped' }) })
      await sendFrame(host, { type: 'service', service: 'garbage' })
      expect(repliesOf(host, 'serveState')).toEqual([])
    })
  })

  describe('the log tail monitor', () => {
    it('the model load banner reveals the device that --device auto picked', async () => {
      const host = await load({ model: 'qwen3-asr-0.6b', backend: 'auto' }, { state: svcState({ state: 'ready', startedAt: 1700000000 }) })
      host.logTailRes = {
        data: '  Qwen3-ASR-0.6B                    recognition  CUDA1  1.29 s\n',
        nextOffset: 74,
      }
      await sendFrame(host, { type: 'status' })
      const st = repliesOf(host, 'status')[0]
      expect((st.serve as Record<string, unknown>).loadedDevice).toBe('CUDA1')
    })
    it('the VAD banner does not overwrite the loaded device with the CPU', async () => {
      // Production bug: silero-vad's detection line always follows the
      // recognition line and reports CPU, drowning the real device.
      const host = await load({ model: 'qwen3-asr-0.6b', backend: 'auto' }, { state: svcState({ state: 'ready', startedAt: 1700000000 }) })
      host.logTailRes = {
        data:
          '  Qwen3-ASR-0.6B                    recognition  CUDA1  1.29 s\n' +
          '  silero-vad                        detection    CPU    0.05 s\n',
        nextOffset: 130,
      }
      await sendFrame(host, { type: 'status' })
      const st = repliesOf(host, 'status')[0]
      expect((st.serve as Record<string, unknown>).loadedDevice).toBe('CUDA1')
    })
    const READY_LINES = 'speech.cpp 0.20.0 · serve\n' + REQ_ROW_WITH_REGIONS + '\n' + REQ_ROW_PLAIN + '\n'

    it('request rows become requests; a split line still parses; GET is dropped', async () => {
      const host = await load({ model: 'qwen3-asr-0.6b' }, { state: svcState({ state: 'ready', startedAt: 1700000000 }) })
      host.logTailRes = { data: READY_LINES, nextOffset: READY_LINES.length }
      await sendFrame(host, { type: 'status' })
      const st = repliesOf(host, 'status')[0]
      expect(st.requests).toEqual([
        {
          time: '17:01:13',
          path: '/v1/audio/transcriptions',
          status: 200,
          kind: 'stt',
          audioSec: 1.09,
          tookSec: 0.183,
        },
        {
          time: '18:49:49',
          path: '/v1/audio/transcriptions',
          status: 200,
          kind: 'stt',
          audioSec: 1.0,
          tookSec: 0.424,
        },
      ])
    })

    it('synthesis rows parse with the tts kind', async () => {
      const host = await load({ model: 'qwen3-asr-0.6b' }, { state: svcState({ state: 'ready', startedAt: 1700000000 }) })
      host.logTailRes = { data: REQ_ROW_TTS + '\n', nextOffset: REQ_ROW_TTS.length + 1 }
      await sendFrame(host, { type: 'status' })
      const reqs = repliesOf(host, 'status')[0].requests as Record<string, unknown>[]
      expect(reqs).toEqual([
        {
          time: '00:25:36',
          path: '/v1/audio/speech',
          status: 200,
          kind: 'tts',
          audioSec: 6.24,
          tookSec: 2.248,
        },
      ])
    })

    it('offset advances and later polls parse only the new lines', async () => {
      const host = await load({ model: 'qwen3-asr-0.6b' }, { state: svcState({ state: 'ready' }) })
      host.logTailRes = { data: READY_LINES, nextOffset: READY_LINES.length }
      await sendFrame(host, { type: 'status' })
      expect(host.serviceLogTail).toHaveBeenLastCalledWith('speech', 0)

      // More output landed; the next read starts at the advanced offset and
      // the earlier rows must not reappear.
      host.logTailRes = { data: REQ_ROW_HEALTH + '\n', nextOffset: READY_LINES.length + REQ_ROW_HEALTH.length + 1 }
      await sendFrame(host, { type: 'status' })
      expect(host.serviceLogTail).toHaveBeenLastCalledWith('speech', READY_LINES.length)
      const st = repliesOf(host, 'status').at(-1)!
      expect(st.requests).toHaveLength(2) // the GET row is noise, the old rows are not duplicated
    })

    it('a line split across two polls waits for its rest', async () => {
      const host = await load({ model: 'qwen3-asr-0.6b' }, { state: svcState({ state: 'ready' }) })
      const firstHalf = REQ_ROW_WITH_REGIONS.slice(0, 60)
      host.logTailRes = { data: firstHalf, nextOffset: firstHalf.length }
      await sendFrame(host, { type: 'status' })
      expect(repliesOf(host, 'status')[0].requests).toEqual([])

      host.logTailRes = {
        data: REQ_ROW_WITH_REGIONS.slice(60) + '\n',
        nextOffset: firstHalf.length + REQ_ROW_WITH_REGIONS.slice(60).length + 1,
      }
      await sendFrame(host, { type: 'status' })
      const reqs = repliesOf(host, 'status').at(-1)!.requests as Record<string, unknown>[]
      expect(reqs).toHaveLength(1)
      expect(reqs[0].audioSec).toBe(1.09)
    })

    it('a null tail (no log yet) is silent and does not move the offset', async () => {
      const host = await load({ model: 'qwen3-asr-0.6b' }, { state: svcState({ state: 'starting' }) })
      host.logTailRes = null
      await sendFrame(host, { type: 'status' })
      expect(repliesOf(host, 'status')[0].requests).toEqual([])
      // The offset stays at 0: the first real read must start from the top.
      host.logTailRes = { data: REQ_ROW_PLAIN + '\n', nextOffset: REQ_ROW_PLAIN.length + 1 }
      await sendFrame(host, { type: 'status' })
      expect(host.serviceLogTail).toHaveBeenLastCalledWith('speech', 0)
      expect((repliesOf(host, 'status').at(-1)!.requests as unknown[]).length).toBe(1)
    })

    it('request rows cap at 200', async () => {
      const host = await load({ model: 'qwen3-asr-0.6b' }, { state: svcState({ state: 'ready' }) })
      const many = Array.from({ length: 205 }, (_, i) => `0${i % 60}:${String(10 + (i % 40)).padStart(2, '0')}:00  POST /v1/audio/transcriptions    200     1.0 s of audio at 16000 Hz: waited 0.0 s, 0 bytes of text in 0.${100 + (i % 800)} s`).join('\n') + '\n'
      host.logTailRes = { data: many, nextOffset: many.length }
      await sendFrame(host, { type: 'status' })
      const st = repliesOf(host, 'status')[0]
      expect((st.requests as unknown[]).length).toBe(20) // the status frame carries the newest 20
      // The buffer kept 200: a follow-up empty read keeps the cap.
      host.logTailRes = { data: '', nextOffset: many.length }
      await sendFrame(host, { type: 'status' })
      expect(host.serviceLogTail).toHaveBeenLastCalledWith('speech', many.length)
    })
  })

  describe('state frame', () => {
    it('init runs both queries and merges the catalog with the models JSON', async () => {
      const host = await load(null)
      await sendFrame(host, { type: 'init' })
      expect(host.spawnLog.map((c) => c.args)).toEqual([['devices', '--json'], ['models', '--json']])
      feed(host.procs[0], 'ggml: backend init noise\n' + DEVICES_JSON + '\n')
      host.procs[0].exitCb(0)
      feed(host.procs[1], MODELS_JSON + '\n')
      host.procs[1].exitCb(0)
      await flush()
      const state = repliesOf(host, 'state')
      expect(state).toHaveLength(1)
      const st = state[0]
      expect(st.binMissing).toBe(false)
      expect(st.config).toEqual(DEFAULT_CONFIG)
      expect(st.pulls).toEqual([])
      expect(st.serve).toEqual(OFF_SERVE)
      expect(st.devices).toEqual([
        { name: 'CPU', description: 'Intel(R) Xeon(R) CPU E5-2696 v3', kind: 'cpu' },
        { name: 'CUDA0', description: 'NVIDIA GeForce RTX 4060 Ti', kind: 'gpu' },
        { name: 'CUDA1', description: 'Tesla P40', kind: 'gpu' },
      ])
      const models = st.models as Record<string, unknown>[]
      // 13 + 8 catalog rows, statuses only for the ones the JSON knows.
      expect(models).toHaveLength(21)
      expect(models.map((m) => m.name)).not.toContain('haru-4b')
      expect(models.find((m) => m.name === 'qwen3-asr-0.6b')).toEqual({
        name: 'qwen3-asr-0.6b',
        desc: '30 langs incl. zh · 22 dialects',
        task: 'recognition',
        sizeBytes: 840000000,
        quant: 'Q8_0',
        downloaded: true,
      })
      // The type match picks the second file, not files[0]: size and
      // downloaded come from the Q8_0 entry.
      expect(models.find((m) => m.name === 'qwen3-asr-1.7b')).toEqual({
        name: 'qwen3-asr-1.7b',
        desc: '30 langs incl. zh · 22 dialects',
        task: 'recognition',
        sizeBytes: 2180000000,
        quant: 'Q8_0',
        downloaded: false,
      })
      // No type match: the first file is the fallback.
      expect(models.find((m) => m.name === 'reazonspeech-v2')).toMatchObject({
        sizeBytes: 660000000,
        downloaded: true,
      })
      // A catalog row the JSON does not know stays listed with no facts.
      expect(models.find((m) => m.name === 'drama-3')).toEqual({
        name: 'drama-3',
        desc: '83 langs · Fish Audio',
        task: 'synthesis',
        sizeBytes: null,
        quant: null,
        downloaded: false,
      })
    })

    it('a failed query answers empty (exit != 0 or pure noise), the other still lands', async () => {
      const host = await load(null)
      await sendFrame(host, { type: 'init' })
      feed(host.procs[0], 'ggml: noise only\n')
      host.procs[0].exitCb(1)
      feed(host.procs[1], MODELS_JSON + '\n')
      host.procs[1].exitCb(0)
      await flush()
      expect(repliesOf(host, 'state')).toHaveLength(1)
      const st = repliesOf(host, 'state')[0]
      expect(st.devices).toEqual([])
      expect((st.models as unknown[]).length).toBe(21)
      expect(host.log).toHaveBeenCalled()
    })

    it('noise without JSON on a zero exit is empty too, and binMissing is reported', async () => {
      const host = await load(null, { binPath: null })
      await sendFrame(host, { type: 'init' })
      // No binary: the queries never spawn, the answer is empty and flagged.
      expect(host.spawnLog).toEqual([])
      await flush()
      const st = repliesOf(host, 'state')[0]
      expect(st.binMissing).toBe(true)
      expect(st.devices).toEqual([])
      expect(st.models).toEqual([])
    })
  })

  describe('config frames', () => {
    it('a config frame updates the copy and answers applied, spawning nothing', async () => {
      const host = await load(null)
      await sendFrame(host, { type: 'config', config: { model: 'qwen3-asr-0.6b' } })
      // The Manager owns the serve; the frame's job is the display copy.
      expect(host.spawnLog).toEqual([])
      const applied = repliesOf(host, 'applied').at(-1) as Record<string, unknown>
      expect(applied.config).toEqual({ ...DEFAULT_CONFIG, model: 'qwen3-asr-0.6b' })
      expect(applied.serve).toEqual(OFF_SERVE)
    })

    it('an unknown model is dropped with a warning', async () => {
      const host = await load(null)
      await sendFrame(host, { type: 'config', config: { model: 'haru-4b' } })
      const applied = repliesOf(host, 'applied').at(-1) as Record<string, unknown>
      expect((applied.config as Record<string, unknown>).model).toBeNull()
      expect(JSON.stringify(host.log.mock.calls)).toContain('haru-4b')
    })

    it('ttsModel normalizes to a trimmed string, empty when absent or non-string', async () => {
      const host = await load(null)
      await sendFrame(host, {
        type: 'config',
        config: { model: 'qwen3-asr-0.6b', ttsModel: ' Qwen3-TTS-12Hz-1.7B-CustomVoice ' },
      })
      const applied = repliesOf(host, 'applied').at(-1) as Record<string, unknown>
      expect((applied.config as Record<string, unknown>).ttsModel).toBe('Qwen3-TTS-12Hz-1.7B-CustomVoice')

      const host2 = await load(null)
      await sendFrame(host2, { type: 'config', config: { model: 'qwen3-asr-0.6b' } })
      const applied2 = repliesOf(host2, 'applied').at(-1) as Record<string, unknown>
      expect((applied2.config as Record<string, unknown>).ttsModel).toBe('')

      const host3 = await load(null)
      await sendFrame(host3, { type: 'config', config: { ttsModel: 42 } })
      const applied3 = repliesOf(host3, 'applied').at(-1) as Record<string, unknown>
      expect((applied3.config as Record<string, unknown>).ttsModel).toBe('')
    })

    it('unknown config fields ride along to the applied frame', async () => {
      const host = await load(null)
      await sendFrame(host, { type: 'config', config: { model: 'qwen3-asr-0.6b', extra: 'keep' } })
      const applied = repliesOf(host, 'applied').at(-1) as Record<string, unknown>
      expect((applied.config as Record<string, unknown>).extra).toBe('keep')
    })

    it('a config frame re-reads the service, so the view follows the Manager', async () => {
      const host = await load(null, { state: svcState({ state: 'stopped' }) })
      // The route already restarted the serve; the mock says starting now.
      ;(host.serviceState as Mock).mockReturnValue(svcState({ state: 'starting' }))
      await sendFrame(host, { type: 'config', config: { model: 'qwen3-asr-0.6b', backend: 'cpu' } })
      const applied = repliesOf(host, 'applied').at(-1) as Record<string, unknown>
      expect((applied.serve as Record<string, unknown>).phase).toBe('starting')
      expect((applied.serve as Record<string, unknown>).device).toBe('cpu')
    })
  })

  describe('pulls', () => {
    it('progress lines stream as pullProgress, exit 0 answers pullDone with refreshed models', async () => {
      const host = await load(null)
      await sendFrame(host, { type: 'pull', model: 'qwen3-asr-1.7b' })
      expect(host.spawnLog).toEqual([{ cmd: BIN, args: ['pull', 'qwen3-asr-1.7b'], env: { SPEECH_MODEL_DIR: '/data/models' } }])
      const proc = host.procs[0]
      feed(proc, 'Fetching qwen3-asr-1.7b, qwen3-asr-1.7b-q8_0.gguf (2.18 GB), from https://huggingface.co/Qwen\n')
      feed(proc, '    5 MB of 39 MB, 12%, 1.2 MB/s\n')
      // A Windows CRT in text mode ships every line with a trailing \r; the
      // reader strips it, so the same shape parses on both platforms.
      feed(proc, '   21 MB of 39 MB, 54%, 3.3 MB/s\r\n')
      feed(proc, '   37 MB of 39 MB, 95%, 5.8 MB/s\n')
      expect(repliesOf(host, 'pullProgress')).toEqual([
        { type: 'pullProgress', model: 'qwen3-asr-1.7b', pct: 12, rate: '1.2 MB/s' },
        { type: 'pullProgress', model: 'qwen3-asr-1.7b', pct: 54, rate: '3.3 MB/s' },
        { type: 'pullProgress', model: 'qwen3-asr-1.7b', pct: 95, rate: '5.8 MB/s' },
      ])
      proc.exitCb(0)
      await flush()
      // Success refreshes the models list through a fresh query.
      expect(host.spawnLog.at(-1)?.args).toEqual(['models', '--json'])
      feed(host.procs[1], MODELS_JSON + '\n')
      host.procs[1].exitCb(0)
      await flush()
      const done = repliesOf(host, 'pullDone')
      expect(done).toHaveLength(1)
      expect(done[0]).toMatchObject({ type: 'pullDone', model: 'qwen3-asr-1.7b', ok: true, error: null })
      expect((done[0].models as unknown[]).length).toBe(21)
    })

    it('a failing pull answers pullDone ok=false with the output tail', async () => {
      const host = await load(null)
      await sendFrame(host, { type: 'pull', model: 'qwen3-asr-1.7b' })
      const proc = host.procs[0]
      feed(proc, 'speech: pull failed: model not found\n')
      proc.exitCb(2)
      await flush()
      const done = repliesOf(host, 'pullDone')
      expect(done).toHaveLength(1)
      expect(done[0]).toMatchObject({
        type: 'pullDone',
        model: 'qwen3-asr-1.7b',
        ok: false,
        error: 'speech: pull failed: model not found',
      })
      expect(host.spawnLog).toHaveLength(1) // no models refresh on failure
    })

    it('a second pull for the same model while one runs is ignored', async () => {
      const host = await load(null)
      await sendFrame(host, { type: 'pull', model: 'qwen3-asr-1.7b' })
      await sendFrame(host, { type: 'pull', model: 'qwen3-asr-1.7b' })
      expect(host.spawnLog).toHaveLength(1)
    })
  })
})
