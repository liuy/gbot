import { describe, it, expect, vi } from 'vitest'
import { createPlayback, JitterBufferCore, type PlaybackDeps, type PlaybackContext } from './voice_playback'

// Structural fakes — jsdom has no Web Audio. The deps injection fakes
// satisfy exactly what the module touches.
class FakeAnalyser {
  connectedTo: unknown[] = []
  data = new Uint8Array(1024)
  fftSize?: number
  smoothingTimeConstant?: number
  connect(t: unknown) {
    this.connectedTo.push(t)
  }
  getByteTimeDomainData(arr: Uint8Array) {
    arr.set(this.data.subarray(0, arr.length))
  }
}

// Models the AudioBufferSourceNode outlet the scheduler plays on, plus the
// buffer/source bookkeeping the assertions inspect. stop() fires onended
// because the real ended event fires when a stop time is reached (MDN);
// finish() models a natural buffer completion.
class FakeBuffer {
  data: Float32Array
  constructor(
    public channels: number,
    public length: number,
    public sampleRate: number,
  ) {
    this.data = new Float32Array(length)
  }
  getChannelData(channel: number): Float32Array {
    if (channel !== 0) throw new Error('mono outlet, got channel ' + channel)
    return this.data
  }
}

class FakeSource {
  buffer: FakeBuffer | null = null
  connectedTo: unknown[] = []
  startedAt: number | null = null
  stopped = false
  onended: (() => void) | null = null
  connect(t: unknown) {
    this.connectedTo.push(t)
  }
  start(when?: number) {
    this.startedAt = when ?? 0
  }
  stop() {
    this.stopped = true
    this.onended?.()
  }
  finish() {
    this.onended?.()
  }
}

class FakeCtx {
  static created = 0
  sampleRate = 24000
  destination = { name: 'destination' }
  currentTime = 0
  analysers: FakeAnalyser[] = []
  buffers: FakeBuffer[] = []
  sources: FakeSource[] = []
  resumed = false
  closed = false
  createAnalyser() {
    const a = new FakeAnalyser()
    this.analysers.push(a)
    return a
  }
  createBuffer(channels: number, length: number, sampleRate: number) {
    const b = new FakeBuffer(channels, length, sampleRate)
    this.buffers.push(b)
    return b
  }
  createBufferSource() {
    const s = new FakeSource()
    this.sources.push(s)
    return s
  }
  resume() {
    this.resumed = true
    return Promise.resolve()
  }
  close() {
    this.closed = true
    return Promise.resolve()
  }
}

function makeDeps(): { deps: PlaybackDeps; ctx: FakeCtx } {
  const ctx = new FakeCtx()
  const deps: PlaybackDeps = {
    createContext: () => {
      FakeCtx.created++
      return ctx as unknown as never
    },
  }
  return { deps, ctx }
}

// Gates the prime at resume: writes landing in this window hit the pending
// queue, the cold-start path under test.
function gatedDeps(): { deps: PlaybackDeps; ctx: FakeCtx; release: () => void } {
  const { deps, ctx } = makeDeps()
  let release!: () => void
  const gate = new Promise<void>((r) => (release = r))
  ctx.resume = () =>
    gate.then(() => {
      ctx.resumed = true
    })
  return { deps, ctx, release }
}

beforeEach(() => {
  FakeCtx.created = 0
})

describe('JitterBufferCore', () => {
  it('trims one runaway chunk to the 15min ceiling and announces the drop', () => {
    // 1kHz sample rate keeps the allocation small; the ceiling is in ms, so
    // 900000ms = 900000 samples here either way.
    const emitted: Array<[string, number?]> = []
    const core = new JitterBufferCore(1000, (ev, dropped) => emitted.push([ev, dropped]))
    core.write(new Float32Array(900001).fill(0.3)) // 15min + 1 sample in ONE chunk
    expect(core._queuedSamples()).toBe(900000)
    // The drop must be loud — silent loss is what hid the skip from the user.
    expect(emitted).toContainEqual(['trim', 1])
  })

  it('trim drops whole head buffers once the head alone cannot cover the excess', () => {
    const emitted: Array<[string, number?]> = []
    const core = new JitterBufferCore(1000, (ev, dropped) => emitted.push([ev, dropped]))
    core.write(new Float32Array(100).fill(0.1))
    core.write(new Float32Array(901000).fill(0.2))
    expect(core._queuedSamples()).toBe(900000)
    expect(emitted).toEqual([['trim', 1100]])
  })

  it('trim clamps a partial drop to the head buffer’s unread samples', () => {
    const emitted: Array<[string, number?]> = []
    const core = new JitterBufferCore(1000, (ev, dropped) => emitted.push([ev, dropped]))
    core.write(new Float32Array(5000).fill(0.1))
    core.write(new Float32Array(896000).fill(0.2))
    expect(core._queuedSamples()).toBe(900000)
    expect(emitted).toEqual([['trim', 1000]])
  })

  it('trim resumes inside a partially consumed head on later writes', () => {
    const emitted: Array<[string, number?]> = []
    const core = new JitterBufferCore(1000, (ev, dropped) => emitted.push([ev, dropped]))
    core.write(new Float32Array(60).fill(0.1))
    core.write(new Float32Array(30).fill(0.2))
    core.write(new Float32Array(899950).fill(0.3))
    expect(core._queuedSamples()).toBe(900000)
    expect(emitted).toEqual([['trim', 40]])
    core.write(new Float32Array(260).fill(0.4))
    expect(core._queuedSamples()).toBe(900000)
    expect(emitted).toEqual([['trim', 40], ['trim', 260]])
  })

  it('drain pulls whole chunks across queued buffers and empties the queue exactly', () => {
    const core = new JitterBufferCore(24000, () => {})
    core.write(new Float32Array(300).fill(0.1))
    core.write(new Float32Array(200).fill(0.2))
    const a = core.drain(400)
    expect(a.length).toBe(400)
    expect(a[0]).toBeCloseTo(0.1, 6)
    expect(a[299]).toBeCloseTo(0.1, 6)
    expect(a[300]).toBeCloseTo(0.2, 6)
    expect(a[399]).toBeCloseTo(0.2, 6)
    expect(core._queuedSamples()).toBe(100)
    const b = core.drain(400)
    expect(b.length).toBe(100)
    expect(b[0]).toBeCloseTo(0.2, 6)
    expect(core._queuedSamples()).toBe(0)
    expect(core.drain(400).length).toBe(0)
  })

  it('drain resumes inside a partially consumed head and keeps the queue invariant', () => {
    const core = new JitterBufferCore(24000, () => {})
    core.write(new Float32Array(1000).fill(0.3))
    expect(core.drain(400).length).toBe(400)
    const b = core.drain(200)
    expect(b.length).toBe(200)
    expect(b[0]).toBeCloseTo(0.3, 6)
    expect(core._queuedSamples()).toBe(400)
    core.write(new Float32Array(50).fill(0.4))
    const c = core.drain(1000)
    expect(c.length).toBe(450)
    expect(c[399]).toBeCloseTo(0.3, 6)
    expect(c[400]).toBeCloseTo(0.4, 6)
    // A fully consumed head is shifted, never left empty: the invariant the
    // next drain relies on.
    expect(core._queue.length).toBe(0)
    expect(core._readIdx).toBe(0)
  })
})

// s16le PCM helper: `frames` samples of a constant amplitude. amp 0.5 lands
// on the exactly representable 0x4000, so the conversion asserts are exact.
const pcmBytes = (frames: number, amp: number): Uint8Array => {
  const v = Math.round(amp * 0x8000)
  const b = new Uint8Array(frames * 2)
  for (let i = 0; i < b.length; i += 2) {
    b[i] = v & 0xff
    b[i + 1] = (v >> 8) & 0xff
  }
  return b
}

describe('createPlayback', () => {
  it('ensureAudio wires the analyser to the destination, idempotently', async () => {
    const { deps, ctx } = makeDeps()
    const p = createPlayback(deps)
    await p.ensureAudio()
    expect(FakeCtx.created).toBe(1)
    expect(ctx.resumed).toBe(true)
    expect(ctx.analysers).toHaveLength(1)
    expect(ctx.analysers[0].fftSize).toBe(1024)
    expect(ctx.analysers[0].smoothingTimeConstant).toBeCloseTo(0.55, 5)
    expect(ctx.analysers[0].connectedTo[0]).toBe(ctx.destination)
    await p.ensureAudio()
    expect(FakeCtx.created).toBe(1)
    expect(ctx.analysers).toHaveLength(1)
  })

  it('interrupt stops a multi-source line and none of them drains', async () => {
    const ctx = new FakeCtx()
    const p = createPlayback({ createContext: () => ctx as unknown as PlaybackContext })
    await p.ensureAudio()
    p.write(pcmBytes(12000, 0.5))
    p.write(pcmBytes(30000, 0.5))
    expect(ctx.sources).toHaveLength(3)
    const ended = vi.fn()
    p.onDrained(ended)
    p.interrupt()
    expect(ctx.sources.every((s) => s.stopped)).toBe(true)
    expect(ended).not.toHaveBeenCalled()
    expect(ctx.sources.every((s) => s.onended === null)).toBe(true)
    await p.teardown()
  })

  it('a write past the 1s scheduling cap splits into capped buffers', async () => {
    const ctx = new FakeCtx()
    const p = createPlayback({ createContext: () => ctx as unknown as PlaybackContext })
    await p.ensureAudio()
    p.write(pcmBytes(12000, 0.5)) // exactly the floor: schedules at once
    p.write(pcmBytes(30000, 0.5)) // one 1.25s write, line ahead of now
    // The floor write plays as the (fading) burst head; the 1.25s write
    // splits at the cap with no fade: sample-continuation, not a new burst.
    expect(ctx.sources.map((s) => s.buffer!.length)).toEqual([12000, 24000, 6000])
    expect(ctx.sources[0].buffer!.getChannelData(0)[0]).toBeCloseTo(0, 6)
    expect(ctx.sources[1].buffer!.getChannelData(0)[0]).toBeCloseTo(0.5, 6)
    expect(ctx.sources[2].buffer!.getChannelData(0)[0]).toBeCloseTo(0.5, 6)
    await p.teardown()
  })

  it('write holds under the 500ms floor, then schedules sample-exact buffers; the last onended drains once', async () => {
    const { deps, ctx } = makeDeps()
    const p = createPlayback(deps)
    await p.ensureAudio()
    p.write(pcmBytes(2400, 0.5)) // 100ms: under the floor
    expect(ctx.sources).toHaveLength(0)
    p.write(pcmBytes(12000, 0.5)) // +500ms: the floor is met
    expect(ctx.sources).toHaveLength(1)
    p.write(pcmBytes(24000, 0.5)) // 1s: mid-burst append
    p.write(pcmBytes(2400, 0.5)) // 100ms tail
    p.end()
    // 14400 + 24000 + 2400 = 40800 samples: one buffer per pump, the 1s
    // write exactly at the chunk cap.
    expect(ctx.sources.map((s) => s.buffer!.length)).toEqual([14400, 24000, 2400])
    expect(ctx.buffers.reduce((a, b) => a + b.length, 0)).toBe(40800)
    expect(ctx.buffers.every((b) => b.channels === 1 && b.sampleRate === 24000)).toBe(true)
    // Content: the s16le conversion lands on 0.5 exactly, but the burst
    // head fades in over ~4ms (0 at frame 0, back to 0.5 by frame 96).
    expect(ctx.sources[0].buffer!.getChannelData(0)[0]).toBeCloseTo(0, 6)
    expect(ctx.sources[0].buffer!.getChannelData(0)[48]).toBeCloseTo(0.25, 6)
    expect(ctx.sources[0].buffer!.getChannelData(0)[96]).toBeCloseTo(0.5, 6)
    // The time line is contiguous: each source starts where the last ended.
    expect(ctx.sources[0].startedAt).toBe(0)
    expect(ctx.sources[1].startedAt).toBeCloseTo(0.6, 6)
    expect(ctx.sources[2].startedAt).toBeCloseTo(1.6, 6)
    // Sources feed the analyser: the aura stays live.
    expect(ctx.sources[0].connectedTo[0]).toBe(ctx.analysers[0])
    const drained = vi.fn()
    p.onDrained(drained)
    ctx.sources[0].finish()
    ctx.sources[1].finish()
    expect(drained).not.toHaveBeenCalled() // an ended source is not a stream end
    ctx.sources[2].finish()
    expect(drained).toHaveBeenCalledTimes(1)
  })

  it('end() flushes a sub-floor tail at once instead of waiting the floor', async () => {
    const { deps, ctx } = makeDeps()
    const p = createPlayback(deps)
    await p.ensureAudio()
    p.write(pcmBytes(100, 0.5)) // far under the floor
    expect(ctx.sources).toHaveLength(0)
    p.end()
    expect(ctx.sources).toHaveLength(1)
    expect(ctx.sources[0].buffer!.length).toBe(100)
    const drained = vi.fn()
    p.onDrained(drained)
    ctx.sources[0].finish()
    expect(drained).toHaveBeenCalledTimes(1)
  })

  it('end() after the line drained retires the stream at once, scheduling no phantom source', async () => {
    const { deps, ctx } = makeDeps()
    const p = createPlayback(deps)
    await p.ensureAudio()
    p.write(pcmBytes(12000, 0.5)) // the floor exactly: one source
    ctx.currentTime = 1 // the line drained: 0.5s ended in the past
    ctx.sources[0].finish()
    const drained = vi.fn()
    p.onDrained(drained)
    p.end() // EOS with an empty queue and a dead line
    expect(drained).toHaveBeenCalledTimes(1)
    expect(ctx.sources).toHaveLength(1) // no phantom buffer was scheduled
  })

  it('a mid-stream gap re-arms the floor: sub-floor writes stay silent until 500ms re-queues', async () => {
    const { deps, ctx } = makeDeps()
    const p = createPlayback(deps)
    await p.ensureAudio()
    p.write(pcmBytes(12000, 0.5)) // 500ms: the floor exactly
    expect(ctx.sources).toHaveLength(1)
    ctx.currentTime = 2 // the line drained mid-stream (underrun gap)
    ctx.sources[0].finish()
    p.write(pcmBytes(2400, 0.5)) // 100ms after the gap: under the floor
    expect(ctx.sources).toHaveLength(1)
    p.write(pcmBytes(9600, 0.5)) // +400ms: the floor is re-met
    expect(ctx.sources).toHaveLength(2)
    expect(ctx.sources[1].startedAt).toBe(2) // the new burst anchors at now
    expect(ctx.sources[1].buffer!.length).toBe(12000)
  })

  it('interrupt stops the scheduled sources without draining, even with EOS armed', async () => {
    const { deps, ctx } = makeDeps()
    const p = createPlayback(deps)
    await p.ensureAudio()
    p.write(pcmBytes(12000, 0.5))
    p.end() // EOS armed; the tail is still on the line
    const drained = vi.fn()
    p.onDrained(drained)
    p.interrupt()
    expect(ctx.sources[0].stopped).toBe(true)
    expect(ctx.sources[0].onended).toBeNull() // the guard: stop() fires ended
    expect(drained).not.toHaveBeenCalled()
    // A late ended dispatch for the stopped source cannot drain either.
    ctx.sources[0].finish()
    expect(drained).not.toHaveBeenCalled()
  })

  it('interrupt resets the queue, the floor, and the time line', async () => {
    const { deps, ctx } = makeDeps()
    const p = createPlayback(deps)
    await p.ensureAudio()
    p.write(pcmBytes(2400, 0.5)) // 100ms queued, under the floor
    p.interrupt() // the cut stream's queue dies here
    p.write(pcmBytes(9600, 0.5)) // 400ms alone: still under the floor
    expect(ctx.sources).toHaveLength(0)
    p.write(pcmBytes(2400, 0.5)) // +100ms: the floor re-met from scratch
    expect(ctx.sources).toHaveLength(1)
    expect(ctx.sources[0].buffer!.length).toBe(12000)
    expect(ctx.sources[0].startedAt).toBe(0)
    // Second interrupt with a live line: currentTime is still 0, so a stale
    // time line (0.5) would read as playing and let a sub-floor write jump
    // the floor.
    p.interrupt()
    p.write(pcmBytes(2400, 0.5))
    expect(ctx.sources).toHaveLength(1)
  })

  it('writes before the graph primes flush into the stream at attach, in order', async () => {
    const { deps, ctx, release } = gatedDeps()
    const p = createPlayback(deps)
    const ready = p.ensureAudio()
    p.write(pcmBytes(2400, 0.5)) // 100ms: pending during the cold-start window
    p.write(pcmBytes(9600, 0.5)) // +400ms
    expect(ctx.sources).toHaveLength(0)
    release()
    await ready
    // The flush crossed the floor: one source carries the whole queue.
    expect(ctx.sources).toHaveLength(1)
    expect(ctx.sources[0].buffer!.length).toBe(12000)
    // The flush is a fresh burst: the head fades in, full amplitude by 4ms.
    expect(ctx.sources[0].buffer!.getChannelData(0)[0]).toBeCloseTo(0, 6)
    expect(ctx.sources[0].buffer!.getChannelData(0)[96]).toBeCloseTo(0.5, 6)
    p.write(pcmBytes(2400, 0.5)) // live write extends the line
    expect(ctx.sources).toHaveLength(2)
    expect(ctx.sources[1].startedAt).toBeCloseTo(0.5, 6)
  })

  it('a deferred EOS follows the flushed pending queue and retires the stream', async () => {
    const { deps, ctx, release } = gatedDeps()
    const p = createPlayback(deps)
    const ready = p.ensureAudio()
    p.write(pcmBytes(2400, 0.5)) // 100ms pending, sub-floor
    p.end() // deferred EOS: an empty queue would owe nothing
    release()
    await ready
    // Order is load-bearing: the data lands first, then the EOS flushes the
    // tail at once.
    expect(ctx.sources).toHaveLength(1)
    expect(ctx.sources[0].buffer!.length).toBe(2400)
    const drained = vi.fn()
    p.onDrained(drained)
    ctx.sources[0].finish()
    expect(drained).toHaveBeenCalledTimes(1)
  })

  it('an empty pre-attach write arms no deferred EOS', async () => {
    const { deps, ctx, release } = gatedDeps()
    const p = createPlayback(deps)
    const ready = p.ensureAudio()
    p.write(new Uint8Array(0))
    p.end()
    release()
    await ready
    p.write(pcmBytes(12000, 0.5)) // the floor met on a clean stream
    expect(ctx.sources).toHaveLength(1)
    const drained = vi.fn()
    p.onDrained(drained)
    ctx.sources[0].finish()
    expect(drained).not.toHaveBeenCalled() // no stale end rode the attach
  })

  it('teardown stops the playback line, and a reopened session works', async () => {
    const { deps, ctx } = makeDeps()
    const p = createPlayback(deps)
    await p.ensureAudio()
    p.write(pcmBytes(12000, 0.5))
    p.end() // EOS armed while the tail is on the line
    const drained = vi.fn()
    p.onDrained(drained)
    await p.teardown()
    expect(ctx.sources[0].stopped).toBe(true)
    expect(ctx.closed).toBe(true)
    expect(drained).not.toHaveBeenCalled()
    // Dead-window write: no engine exists, so it queues as pending.
    p.write(pcmBytes(2400, 0.5))
    expect(ctx.sources).toHaveLength(1)
    await p.ensureAudio()
    p.write(pcmBytes(9600, 0.5)) // flushed 2400 + 9600 re-meets the floor
    expect(ctx.sources).toHaveLength(2)
    expect(ctx.analysers).toHaveLength(2)
    expect(ctx.sources[1].connectedTo[0]).toBe(ctx.analysers[1])
    expect(ctx.sources[1].startedAt).toBe(0)
    ctx.sources[1].finish()
    expect(drained).not.toHaveBeenCalled() // no stale EOS rides the reopen
  })

  it('teardown during the prime leaves no half-built graph and discards queued PCM', async () => {
    const { deps, ctx, release } = gatedDeps()
    const p = createPlayback(deps)
    const ready = p.ensureAudio()
    p.write(pcmBytes(2400, 0.5)) // pending — a dead session must not play it
    await p.teardown()
    release()
    await ready
    expect(ctx.analysers).toHaveLength(0)
    expect(ctx.sources).toHaveLength(0)
    expect(ctx.closed).toBe(true)
  })

  it('creates zero AudioContexts at construction (D8: creation waits for a user gesture)', () => {
    const { deps } = makeDeps()
    createPlayback(deps)
    expect(FakeCtx.created).toBe(0)
  })

  it('rms() reads time-domain RMS (readVol spec: 1024 frames, 0.55 smoothing, ×3.2 clamp 1)', async () => {
    const { deps, ctx } = makeDeps()
    const p = createPlayback(deps)
    await p.ensureAudio()
    const analyser = ctx.analysers[0]
    expect(analyser.fftSize).toBe(1024)
    expect(analyser.smoothingTimeConstant).toBeCloseTo(0.55, 5)
    // Silence (all 128) → 0.
    analyser.data.fill(128)
    expect(p.rms()).toBe(0)
    // ±18 around 128 → RMS 0.140625 → ×3.2 = 0.45.
    for (let i = 0; i < 1024; i++) analyser.data[i] = i % 2 === 0 ? 146 : 110
    expect(p.rms()).toBeCloseTo(0.45, 5)
    // Loud speech clamps at 1 (±64 → 0.5×3.2 = 1.6).
    for (let i = 0; i < 1024; i++) analyser.data[i] = i % 2 === 0 ? 192 : 64
    expect(p.rms()).toBe(1)
  })

  it('rms() is 0 before ensureAudio', () => {
    const { deps } = makeDeps()
    const p = createPlayback(deps)
    expect(p.rms()).toBe(0)
  })

  it('write() carries an odd trailing byte across calls; the pairs complete whole samples', async () => {
    const { deps, ctx } = makeDeps()
    const p = createPlayback(deps)
    await p.ensureAudio()
    p.write(new Uint8Array([0x01, 0x02, 0x03])) // 1 sample queued, 0x03 carried
    p.write(new Uint8Array([0x04, 0x05, 0x06])) // pairs 03|04, 05|06 → 2 more
    p.end() // EOS bypass: the 3-sample tail schedules at once
    expect(ctx.sources).toHaveLength(1)
    const data = ctx.sources[0].buffer!.getChannelData(0)
    expect(data).toHaveLength(3)
    // Burst-head fade: frame 0 is gain 0, then the exact s16le pairings.
    expect(data[0]).toBe(0)
    expect(data[1]).toBeCloseTo((0x0403 / 0x8000) * (1 / 96), 6)
    expect(data[2]).toBeCloseTo((0x0605 / 0x8000) * (2 / 96), 6)
  })

  it('a write with no whole sample schedules nothing until a pair completes', async () => {
    const { deps, ctx } = makeDeps()
    const p = createPlayback(deps)
    await p.ensureAudio()
    p.write(new Uint8Array(0))
    p.write(new Uint8Array([0x01]))
    p.end() // EOS with an empty queue: nothing to flush, nothing scheduled
    expect(ctx.sources).toHaveLength(0)
    p.write(new Uint8Array([0x02])) // the carried 0x01 pairs now
    p.end()
    expect(ctx.sources).toHaveLength(1)
    expect(ctx.sources[0].buffer!.getChannelData(0)).toHaveLength(1)
  })

  it('an odd tail at flush stays a tail — pending goes out verbatim, carry pairs on the next live write', async () => {
    const { deps, ctx, release } = gatedDeps()
    const p = createPlayback(deps)
    const ready = p.ensureAudio()
    p.write(new Uint8Array([0x01, 0x02, 0x03, 0x04, 0x05])) // odd count: 05 lands in carry
    release()
    await ready
    p.write(new Uint8Array([0x06, 0x07])) // live write: the carried 05 pairs with 06
    p.end()
    expect(ctx.sources).toHaveLength(1)
    const data = ctx.sources[0].buffer!.getChannelData(0)
    expect(data).toHaveLength(3)
    // Samples 0x0201, 0x0403 from the verbatim flush, 0x0605 from the carry
    // pairing; frame 0 is the burst-head fade's zero frame.
    expect(data[0]).toBe(0)
    expect(data[1]).toBeCloseTo((0x0403 / 0x8000) * (1 / 96), 6)
    expect(data[2]).toBeCloseTo((0x0605 / 0x8000) * (2 / 96), 6)
  })

  it('pending caps at ~30s: oldest whole chunk drops, newest survives', async () => {
    const { deps, ctx, release } = gatedDeps()
    const p = createPlayback(deps)
    const ready = p.ensureAudio()
    for (let i = 0; i < 31; i++) p.write(new Uint8Array(48000).fill(i + 1)) // 31 × 1s
    release()
    await ready
    // 31s written, the oldest 1s fell off: the cap survives, 30 sources of
    // the 1s scheduling cap each.
    expect(ctx.sources).toHaveLength(30)
    expect(ctx.buffers.reduce((a, b) => a + b.length, 0)).toBe(720000)
    // Fade done by frame 96: the first surviving sample is marker 2 (chunk 0 gone).
    expect(ctx.sources[0].buffer!.getChannelData(0)[96]).toBeCloseTo(0x0202 / 0x8000, 6)
    const last = ctx.sources.at(-1)!.buffer!.getChannelData(0)
    expect(last[last.length - 1]).toBeCloseTo(0x1f1f / 0x8000, 6) // marker 31: newest kept
  })

  it('pending trim is sample-aligned: a partial cut lands on an even byte offset', async () => {
    const { deps, ctx, release } = gatedDeps()
    const p = createPlayback(deps)
    const ready = p.ensureAudio()
    const head = new Uint8Array(48000)
    for (let k = 0; k < 48000; k++) head[k] = k & 0xff
    p.write(head)
    for (let i = 1; i < 30; i++) p.write(new Uint8Array(48000).fill(i + 1)) // 30s total
    p.write(new Uint8Array(100).fill(0xff)) // 100 bytes over the cap
    release()
    await ready
    expect(ctx.buffers.reduce((a, b) => a + b.length, 0)).toBe(720000)
    // Exactly 50 samples fell off the front at a sample boundary: the first
    // surviving sample is bytes 100|101, and every later frame follows the
    // 2-byte stride — a mispaired half-sample splice would shift them all.
    // Frame 96 clears the burst-head fade (full amplitude, exact value);
    // sample 96 spans head bytes 292|293, sign-extended like toInt16's wrap.
    const s16 = (b0: number, b1: number): number => ((b0 | (b1 << 8)) << 16) >> 16
    expect(ctx.sources[0].buffer!.getChannelData(0)[96]).toBeCloseTo(s16(292, 293) / 0x8000, 6)
  })

  // Uneven blocks make the trim loop drop MORE than one whole head in a
  // single push (slow prime + TTS chunk sizes vary naturally). Each
  // whole-drop must shift the head: keeping it as an empty subarray makes
  // drop=min(0,excess)=0 forever and the loop never terminates.
  it('pending cap with uneven blocks drops several whole heads in one trim', async () => {
    const { deps, ctx, release } = gatedDeps()
    const p = createPlayback(deps)
    const ready = p.ensureAudio()
    for (let i = 0; i < 30; i++) p.write(new Uint8Array(48000).fill(i + 1)) // 30 × 1s = cap
    p.write(new Uint8Array(96000).fill(0x7f)) // one 2s block: excess spans two heads
    release()
    await ready
    expect(ctx.buffers.reduce((a, b) => a + b.length, 0)).toBe(720000) // exactly the cap retained
    expect(ctx.sources).toHaveLength(30)
    // Chunks 1+2 gone whole: marker 3 leads, and the 2s block survives whole.
    expect(ctx.sources[0].buffer!.getChannelData(0)[96]).toBeCloseTo(0x0303 / 0x8000, 6)
    const last = ctx.sources.at(-1)!.buffer!.getChannelData(0)
    expect(last[last.length - 1]).toBeCloseTo(0x7f7f / 0x8000, 6)
  })

  it('interrupt() discards queued PCM — the cut stream never plays on the next attach', async () => {
    const { deps, ctx, release } = gatedDeps()
    const p = createPlayback(deps)
    const ready = p.ensureAudio()
    p.write(pcmBytes(2400, 0.25)) // 100ms of the cut stream, pending
    p.interrupt()
    p.write(pcmBytes(12000, 0.5)) // the next stream's full 500ms
    release()
    await ready
    expect(ctx.sources).toHaveLength(1)
    expect(ctx.sources[0].buffer!.length).toBe(12000)
    // Marker check: the first audible sample belongs to the post-interrupt
    // stream — leaked PCM would both lengthen the buffer and lead it.
    expect(ctx.sources[0].buffer!.getChannelData(0)[96]).toBeCloseTo(0.5, 6)
  })

  it('interrupt() clears a deferred EOS — the next stream starts without a stale end', async () => {
    const { deps, ctx, release } = gatedDeps()
    const p = createPlayback(deps)
    const ready = p.ensureAudio()
    p.write(pcmBytes(2400, 0.5)) // 100ms pending, sub-floor
    p.end() // deferred EOS armed
    p.interrupt() // the round is cut — its EOS is void
    p.write(pcmBytes(9600, 0.5)) // the next stream: 400ms, still priming
    release()
    await ready
    // No stale end: the flushed 400ms stays under the floor instead of
    // playing the tail out at once.
    expect(ctx.sources).toHaveLength(0)
    p.write(pcmBytes(2400, 0.5)) // +100ms: the floor is met
    expect(ctx.sources).toHaveLength(1)
    const drained = vi.fn()
    p.onDrained(drained)
    ctx.sources[0].finish()
    expect(drained).not.toHaveBeenCalled() // the stream never ended — no drain owed
  })

  it('a write after the drain reattaches a fresh stream: floor from scratch, no stale EOS', async () => {
    const { deps, ctx, release } = gatedDeps()
    const p = createPlayback(deps)
    const ready = p.ensureAudio()
    p.write(pcmBytes(2400, 0.5)) // 100ms pending, sub-floor
    p.end() // deferred EOS: the flush plays the tail out at once
    release()
    await ready
    expect(ctx.sources).toHaveLength(1)
    expect(ctx.sources[0].buffer!.length).toBe(2400)
    const drained = vi.fn()
    p.onDrained(drained)
    ctx.sources[0].finish()
    expect(drained).toHaveBeenCalledTimes(1)
    // The retired stream's next write starts over: 100ms alone stays under
    // the floor (a stale core, already ended, would bypass it at once and
    // schedule a second source here).
    p.write(pcmBytes(2400, 0.5))
    expect(ctx.sources).toHaveLength(1) // sub-floor: no new source created
    p.write(pcmBytes(9600, 0.5)) // +400ms: the floor re-met from scratch
    expect(ctx.sources).toHaveLength(2)
    expect(ctx.sources[1].buffer!.length).toBe(12000)
    ctx.sources[1].finish()
    expect(drained).toHaveBeenCalledTimes(1) // no stale end drains the fresh stream
  })
})
