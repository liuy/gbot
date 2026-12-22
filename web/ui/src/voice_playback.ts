// Voice playback graph: a main-thread jitter buffer (JitterBufferCore)
// feeding one-shot AudioBufferSourceNodes → AnalyserNode → destination, on a
// dedicated 24kHz context. The context is NOT created at construction —
// autoplay policy ties it to a user gesture (D8); controller.open() rides the
// mount click, so ensureAudio() is the creation point and is idempotent.
//
// The queue/floor/trim semantics are a port of the hf-realtime-voice
// AudioPlaybackProcessor (PR #13, a production fork port): playback waits for
// a 500ms jitter floor before starting — no time-based flush. The reference's
// max-wait existed for cloud streams that could stall without an end signal;
// here EOS is explicit, so a thin forced start would only buy cold-start
// underruns, and a short tail plays whole at end(). The queue is capped as a
// runaway safety net (15min, not the reference's 30s: a local engine at
// RTF 0.5 legitimately outpaces playback).
//
// The reference ran its processor inside an AudioWorklet; that transport was
// removed because our engine emits finished PCM blocks against a 500ms floor
// — audio-thread residency buys nothing here, and one engine is simpler to
// maintain. The worklet's per-quantum tick loop went with it; its behaviors
// survive at the burst level: the scheduler re-arms the floor after a gap and
// fades a burst head in. Engine PCM is s16le mono 24kHz on a 24kHz context,
// so playback is sample-exact with no resampling.
import { rmsOf } from './voice_aura'

export class JitterBufferCore {
  _queue: Float32Array[]
  _readIdx: number
  /** Explicit end-of-stream flag: the bounded data finished, nothing more
   *  will arrive. Only this (or interrupt) may retire the stream. */
  _ended: boolean
  _prebufferTarget: number
  _maxQueueSamples: number
  _emit: (event: string, dropped?: number) => void

  constructor(sampleRate: number, emit: (event: string, dropped?: number) => void) {
    this._queue = []
    this._readIdx = 0
    this._ended = false
    this._prebufferTarget = Math.ceil((500 / 1000) * sampleRate)
    // 15min: a local engine (RTF 0.5) legitimately outpaces playback, so the
    // queue holds half a long run's audio — 30s trimmed it into audible
    // skips. Memory at the ceiling: ~58MB Float32.
    this._maxQueueSamples = Math.ceil((900000 / 1000) * sampleRate)
    this._emit = emit
  }

  write(samples: Float32Array): void {
    if (samples.length === 0) return
    this._queue.push(samples)
    this._trimQueue()
  }

  /** Explicit end-of-stream (the fetch settled): everything written plays
   *  out on the scheduled line, then the stream retires. */
  end(): void {
    this._ended = true
  }

  /** Bulk pull for the scheduler: whole chunks at schedule time, not the
   *  reference worklet's 128-frame render quanta. A pure queue read (the
   *  floor gate lives in pump), and a fully consumed head is shifted so the
   *  queue invariant (the head always holds an unread sample) keeps holding. */
  drain(maxSamples: number): Float32Array {
    const n = Math.min(maxSamples, this._queuedSamples())
    const out = new Float32Array(n)
    let written = 0
    while (written < n && this._queue.length > 0) {
      const head = this._queue[0]
      const take = Math.min(head.length - this._readIdx, n - written)
      out.set(head.subarray(this._readIdx, this._readIdx + take), written)
      this._readIdx += take
      written += take
      if (this._readIdx >= head.length) {
        this._queue.shift()
        this._readIdx = 0
      }
    }
    return out
  }

  _queuedSamples(): number {
    let total = -this._readIdx
    for (const buf of this._queue) total += buf.length
    return Math.max(0, total)
  }

  /**
   * Runaway safety net: drop oldest samples only past the 15min ceiling. Must
   * stay high enough that a normal TTS reply never hits this path —
   * discarding next-to-play (oldest unread) audio mid-phrase causes an
   * audible forward skip (~0.1s phrase swap), which is worse than the memory
   * it saves.
   */
  _trimQueue(): void {
    const maxSamples = this._maxQueueSamples
    let dropped = 0
    while (this._queuedSamples() > maxSamples && this._queue.length > 0) {
      if (this._queue.length === 1) {
        // Last buffer: keep at least one unread sample so trimming can never
        // empty the queue out from under a live read.
        const head = this._queue[0]
        const unread = head.length - this._readIdx
        const drop = Math.min(unread - 1, this._queuedSamples() - maxSamples)
        if (drop <= 0) break
        this._readIdx += drop
        dropped += drop
        // drop <= unread-1 keeps the index inside this head: no shift here.
        break
      }
      const head = this._queue[0]
      if (this._readIdx >= head.length) {
        this._readIdx -= head.length
        this._queue.shift()
      } else {
        const drop = Math.min(head.length - this._readIdx, this._queuedSamples() - maxSamples)
        this._readIdx += drop
        dropped += drop
        if (this._readIdx >= head.length) {
          this._readIdx -= head.length
          this._queue.shift()
        }
      }
    }
    if (dropped > 0) this._emit('trim', dropped)
  }
}

// Minimal structural types: jsdom has none of these, so the deps injection
// fakes satisfy exactly what the module touches.
export interface PlaybackAnalyser {
  connect(target: unknown): unknown
  getByteTimeDomainData(arr: Uint8Array): void
}

export interface PlaybackContext {
  readonly sampleRate: number
  readonly destination: unknown
  // The time line the AudioBufferSourceNode scheduler anchors bursts on.
  readonly currentTime: number
  resume(): Promise<void>
  close(): Promise<void>
  createAnalyser(): PlaybackAnalyser
  // The scheduler outlet: one-shot buffer sources on the context clock.
  createBuffer(channels: number, length: number, sampleRate: number): PlaybackBuffer
  createBufferSource(): PlaybackSource
}

export interface PlaybackBuffer {
  readonly length: number
  getChannelData(channel: number): Float32Array
}

export interface PlaybackSource {
  buffer: PlaybackBuffer | null
  connect(target: unknown): unknown
  start(when?: number): void
  stop(): void
  onended: (() => void) | null
}

export interface PlaybackDeps {
  createContext?: () => PlaybackContext
}

export interface Playback {
  // Creates the 24kHz context + analyser chain. Idempotent; the ONLY
  // creation point (the controller calls it from open(), inside the mount
  // click's user activation).
  ensureAudio(): Promise<void>
  write(pcm: Uint8Array): void
  interrupt(): void
  // Explicit end-of-stream (the fetch settled): the scheduled line plays out
  // its queue, then drained fires. Silence-gap guessing is gone; this is the
  // only drain trigger (interrupt cuts without draining).
  end(): void
  onDrained(cb: () => void): void
  // One synchronous read: time-domain RMS gain-compensated to [0,1] (the
  // aura visualizer's volume input). Called from the page's rAF draw loop.
  rms(): number
  teardown(): Promise<void>
}

// ~30s of 24kHz s16le mono: ceiling for PCM queued while no graph exists —
// write() must never drop bytes, but the queue also can't grow unbounded if
// the graph never primes.
const PENDING_MAX_BYTES = 24000 * 2 * 30

// One scheduled buffer holds at most 1s: bounds the allocation when a
// runaway-sized queue drains (source nodes are cheap, one huge buffer is
// not), and matches realtime consumption closely enough that
// interrupt/underrun granularity stays audible-identical.
const SCHED_MAX_SAMPLES = 24000

export function createPlayback(deps: PlaybackDeps = {}): Playback {
  let ctx: PlaybackContext | null = null
  let analyser: PlaybackAnalyser | null = null
  let td: Uint8Array | null = null
  let ensurePromise: Promise<void> | null = null
  let carry = new Uint8Array(0)
  let drainedCb: (() => void) | null = null
  let pending: Uint8Array[] = []
  // end() that fired while no stream existed: without it the flushed stream
  // never retires and the controller wedges in speak.
  let pendingEnd = false
  // ready marks a primed graph (ctx + analyser exist); core is the current
  // stream's queue, one core per stream; sources is the active list
  // interrupt/teardown must stop; scheduledUntil is the time line's end; eos
  // latches the explicit EOS.
  let ready = false
  let core: JitterBufferCore | null = null
  let sources: PlaybackSource[] = []
  let scheduledUntil = 0
  let freshBurst = false
  let eos = false

  // s16le little-endian with odd-tail carry (voice-demo player semantics):
  // a split sample must never be dropped or misaligned. Returns the
  // whole-sample prefix; the odd tail (≤1 byte) stays in carry.
  const framed = (pcm: Uint8Array): Uint8Array => {
    const m = new Uint8Array(carry.length + pcm.length)
    m.set(carry)
    m.set(pcm, carry.length)
    const n = m.length - (m.length % 2)
    carry = m.slice(n)
    return m.subarray(0, n)
  }

  // s16le byte pairing; f32FromInt16 then scales it to float on the main
  // thread (the reference worklet did this in its message handler).
  const toInt16 = (bytes: Uint8Array): Int16Array => {
    const i16 = new Int16Array(bytes.length >> 1)
    for (let i = 0, j = 0; i < bytes.length; i += 2, j++) i16[j] = (bytes[i] | (bytes[i + 1] << 8)) as number
    return i16
  }

  const f32FromInt16 = (i16: Int16Array): Float32Array => {
    const f = new Float32Array(i16.length)
    for (let i = 0; i < i16.length; i++) f[i] = i16[i] / 0x8000
    return f
  }

  const deliver = (pcm: Uint8Array): void => {
    core!.write(f32FromInt16(toInt16(framed(pcm))))
    pump()
  }

  // Queued buffers are framed (even-length), so a prefix cut always lands on
  // a sample boundary — an odd cut would mispair every kept sample. All
  // entries and the cap are even, so excess is provably even.
  const pushPending = (pcm: Uint8Array): void => {
    if (pcm.length === 0) return
    pending.push(pcm)
    let excess = -PENDING_MAX_BYTES
    for (const b of pending) excess += b.length
    while (excess > 0 && pending.length > 0) {
      const head = pending[0]
      const drop = Math.min(head.length, excess)
      excess -= drop
      if (drop === head.length) pending.shift()
      else pending[0] = head.subarray(drop)
    }
  }

  // The last source ended after EOS: the stream is retired, and the next
  // write reattaches from scratch (a fresh core).
  const retireDrained = (): void => {
    core = null
    eos = false
    scheduledUntil = 0
    drainedCb?.()
  }

  // Explicit EOS: the tail bypasses the floor (bounded data will never cross
  // it). With nothing left on the line there is no source whose onended
  // could deliver the drain, so it completes now instead.
  const endStream = (): void => {
    core!.end()
    eos = true
    pump()
    if (sources.length === 0) retireDrained()
  }

  // The scheduler. Armed from write/end: data arrival is the only moment the
  // floor decision can change, playback progression is the ctx clock's job,
  // and completion is onended, so no timers are involved. While the line is
  // at or behind now (cold start or an underrun gap) the 500ms floor gates
  // the burst exactly as the reference's prebuffer did, and EOS bypasses it
  // for the tail; ahead of now, data extends the line mid-burst.
  const pump = (): void => {
    if (!core) return
    const c = ctx
    if (!c) return
    const now = c.currentTime
    if (scheduledUntil <= now) {
      if (!core._ended && core._queuedSamples() < core._prebufferTarget) return
      // Anchor the burst at now: MDN documents a `when` before currentTime
      // as "begins to play at once", which would drop the line continuity.
      scheduledUntil = now
      freshBurst = true
    }
    for (;;) {
      const chunk = core.drain(SCHED_MAX_SAMPLES)
      if (chunk.length === 0) break
      scheduleChunk(c, chunk, freshBurst)
      freshBurst = false
    }
  }

  // A burst anchored after a gap starts from a discontinuity: the reference
  // ramps ~4ms in at every boundary, and a full-amplitude first sample here
  // reads as a click. Only the burst head fades; mid-burst chunks are
  // sample-continuous by construction. A tail ramp-out cannot be scheduled
  // (the pump cannot know the queue is dry until it is), so a truncated tail
  // ends at full amplitude: the stated limitation of this engine.
  const BURST_FADE_FRAMES = 96
  const scheduleChunk = (c: PlaybackContext, samples: Float32Array, fadeHead: boolean): void => {
    const buf = c.createBuffer(1, samples.length, c.sampleRate)
    buf.getChannelData(0).set(samples)
    if (fadeHead) {
      const data = buf.getChannelData(0)
      for (let i = 0; i < BURST_FADE_FRAMES && i < data.length; i++) data[i] *= i / BURST_FADE_FRAMES
    }
    const src = c.createBufferSource()
    src.buffer = buf
    src.onended = () => {
      const i = sources.indexOf(src)
      if (i >= 0) sources.splice(i, 1)
      // Only the EOS tail's last source drains; a mid-stream source ending
      // is an underrun gap, not a stream end.
      if (eos && sources.length === 0) retireDrained()
    }
    src.connect(analyser!)
    src.start(scheduledUntil)
    scheduledUntil += samples.length / c.sampleRate
    sources.push(src)
  }

  // MDN: the ended event fires when a stop time is reached, so stop() fires
  // it too. Nulling the handler first keeps an interrupted or torn-down
  // source from reaching the drain path.
  const stopSources = (): void => {
    for (const s of sources) {
      s.onended = null
      s.stop()
    }
    sources = []
  }

  // The attach point: one core per stream, the single flush point for the
  // cold-start pending queue (pending is empty whenever a stream is already
  // attached), and the deferred EOS follows the data. A retired stream
  // reattaches lazily from the next write.
  const attachStream = (): void => {
    if (core || !ready) return
    const c = ctx!
    // The emit stays a no-op: the pump drains the queue on every write, so
    // the trim ceiling is structurally out of reach from the scheduler (the
    // JitterBufferCore unit tests exercise it directly).
    core = new JitterBufferCore(c.sampleRate, () => {})
    // Pending buffers were framed at push (even-length) and must go out
    // verbatim — running them through framed() again would prepend the
    // leftover carry to the queue's FRONT, mispairing every sample.
    while (pending.length > 0) core.write(f32FromInt16(toInt16(pending.shift()!)))
    pump()
    if (pendingEnd) {
      pendingEnd = false
      endStream()
    }
  }

  const ensureAudio = (): Promise<void> => {
    if (ensurePromise) return ensurePromise
    ensurePromise = (async () => {
      const create =
        deps.createContext ??
        (() => new AudioContext({ sampleRate: 24000 }) as unknown as PlaybackContext)
      // Hold the context in a local: teardown() nulls the closure's ctx at
      // any await, and dereferencing it here would turn a clean close into
      // an unhandled TypeError.
      const c = create()
      ctx = c
      await c.resume().catch(() => {})
      // Torn down mid-prime (teardown nulls the closure's ctx): this
      // context is closed, and building the graph on it would resurrect a
      // dead session's audio.
      if (ctx !== c) return
      ready = true
      // Aura RMS tap (readVol spec): 1024 time-domain frames, 0.55 smoothing.
      // Structural fakes carry the props as plain assignments.
      analyser = c.createAnalyser()
      const sized = analyser as PlaybackAnalyser & { fftSize?: number; smoothingTimeConstant?: number }
      sized.fftSize = 1024
      sized.smoothingTimeConstant = 0.55
      analyser.connect(c.destination)
      td = new Uint8Array(1024)
      attachStream()
    })()
    return ensurePromise
  }

  return {
    ensureAudio,
    write(pcm: Uint8Array): void {
      if (ready) {
        attachStream()
        deliver(pcm)
        return
      }
      pushPending(framed(pcm))
    },
    interrupt(): void {
      carry = new Uint8Array(0)
      // The cut stream's undelivered PCM must not suddenly play on the next
      // attach — the next stream starts from a clean queue.
      pending = []
      pendingEnd = false
      // A cut round owes no drain (only EOS drains): stop the line with the
      // onended guard so no late ended can fire it, and reset the stream
      // state so the next write reattaches from scratch.
      stopSources()
      core = null
      eos = false
      scheduledUntil = 0
    },
    end(): void {
      if (core) {
        endStream()
        return
      }
      // Deferred EOS: the queued stream still owes its retire when it
      // attaches. An empty queue owes nothing — recording it would end the
      // NEXT stream's data ahead of it and skip its jitter floor.
      pendingEnd = pending.length > 0
    },
    onDrained(cb: () => void): void {
      drainedCb = cb
    },
    rms(): number {
      if (!analyser || !td) return 0
      analyser.getByteTimeDomainData(td)
      return rmsOf(td)
    },
    async teardown(): Promise<void> {
      // The sources are stopped here, not at close(), so audio cannot keep
      // playing while the close settles; guarded, so no ended can drain a
      // torn-down session.
      stopSources()
      core = null
      ready = false
      eos = false
      scheduledUntil = 0
      analyser = null
      td = null
      ensurePromise = null
      carry = new Uint8Array(0)
      // ensureAudio can run again after teardown — a torn-down session's
      // queued PCM must not leak into the next one.
      pending = []
      pendingEnd = false
      const c = ctx
      ctx = null
      await c?.close().catch(() => {})
    },
  }
}
