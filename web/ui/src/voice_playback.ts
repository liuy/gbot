// Voice playback graph: jitter-buffered StreamProcessor worklet →
// AnalyserNode → destination, on a dedicated 24kHz context. The context is
// NOT created at construction — autoplay policy ties it to a user gesture
// (D8); controller.open() rides the mount click, so ensureAudio() is the
// creation point and is idempotent.
//
// The worklet's buffering is a line-by-line port of the hf-realtime-voice
// AudioPlaybackProcessor (PR #13, a production fork port): playback waits for
// a 500ms jitter floor before starting — no time-based flush. The reference's
// max-wait existed for cloud streams that could stall without an end signal;
// here EOS is explicit, so a thin forced start would only buy cold-start
// underruns, and a short tail plays whole at end(). Ramps ~4ms linear
// de-click fades at every boundary, re-arms the prebuffer after an underrun
// instead of dying, and caps the queue as a runaway safety net. Engine PCM is
// s16le mono 24kHz on a 24kHz context, so the reference's input→context
// upsampler would always step by exactly 1.0 and is dead code here — stated,
// not silently dropped.
//
// Insecure-context WebViews (plain http) have no AudioWorklet (it is a
// secure-context-only API), so ensureAudio probes for it and falls back to
// the same JitterBufferCore running on the main thread, feeding one-shot
// AudioBufferSourceNodes on the context clock instead of a worklet.
import { rmsOf } from './voice_aura'

//
// JitterBufferCore is authored with no TS-only syntax beyond annotations so
// JitterBufferCore.toString() embeds verbatim into the worklet module below:
// the worklet and the headless tests execute the same code.
export class JitterBufferCore {
  _queue: Float32Array[]
  _readIdx: number
  _playing: boolean
  _lastSample: number
  _prebufferActive: boolean
  _fadeIn: number
  /** Frames remaining in a linear ramp-out (0 = not ramping). */
  _underrunRamp: number
  /** Sample value at the start of the current ramp-out. */
  _underrunStartSample: number
  /** Explicit end-of-stream flag: the bounded data finished, nothing more
   *  will arrive. Only this (or interrupt) may retire the processor. */
  _ended: boolean
  _fadeFrames: number
  _prebufferTarget: number
  _maxQueueSamples: number
  _emit: (event: string, dropped?: number) => void

  constructor(sampleRate: number, emit: (event: string) => void) {
    this._queue = []
    this._readIdx = 0
    this._playing = false
    this._lastSample = 0
    this._prebufferActive = false
    this._fadeIn = 0
    this._underrunRamp = 0
    this._underrunStartSample = 0
    this._ended = false
    // ~4ms de-click ramp, scaled from the reference's 192 frames @48kHz —
    // long enough to de-click boundaries, inaudible as a fade.
    this._fadeFrames = 96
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
    this._armPrebuffer()
  }

  /** Explicit end-of-stream (the fetch settled): everything written plays
   *  out, then the processor ramps down and retires. */
  end(): void {
    this._ended = true
  }

  /** Bulk pull for the fallback outlet: tick() serves the worklet's
   *  128-frame render quanta, but the AudioBufferSourceNode scheduler needs
   *  whole chunks at schedule time. A pure queue read (the play/prebuffer
   *  state is left alone: the fallback owns its own floor gate), and a
   *  fully consumed head is shifted so the queue invariant (the head always
   *  holds an unread sample) keeps holding. */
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

  /** Begin waiting for the jitter floor when audio is queued but not playing. */
  _armPrebuffer(): void {
    if (this._playing || this._underrunRamp > 0) return
    if (this._queue.length === 0) return
    this._prebufferActive = true
  }

  /** End a ramp-out: stop playback and re-arm prebuffer for any queued
   *  audio. Reports the underrun upward (the reference posts it; the main
   *  thread's message guard currently ignores it — kept for parity). After
   *  an explicit end the ramp was the stream's de-click tail, not a stutter
   *  — there is nothing left to re-arm or report. */
  _finishRampOut(): void {
    this._playing = false
    this._lastSample = 0
    this._underrunRamp = 0
    if (this._ended) return
    this._emit('underrun')
    this._armPrebuffer()
  }

  /** Flip from prebuffer to playback once the floor is met. An ended stream
   *  flushes its tail immediately — the floor waits for data that will never
   *  arrive. */
  _tryStartPlayback(): boolean {
    if (!this._prebufferActive || this._playing) return false
    const queued = this._queuedSamples()
    const target = this._prebufferTarget
    if (!this._ended && queued < target) return false
    this._prebufferActive = false
    this._playing = true
    this._fadeIn = this._fadeFrames
    this._underrunRamp = 0
    return true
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
        if (this._readIdx >= head.length) {
          this._readIdx = 0
          this._queue.shift()
        }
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

  // The reference reads with linear interpolation because it upsamples
  // (inputRate ≠ context rate). Our engine PCM is 24kHz on a 24kHz context,
  // so its step ratio is exactly 1.0 and the fractional position stays 0 —
  // the interpolator would always return head[idx] unchanged. Dead code.
  _readSample(): number | null {
    if (this._queue.length === 0) return null
    return this._queue[0][this._readIdx]
  }

  _advance(): void {
    this._readIdx += 1
    while (this._queue.length > 0 && this._readIdx >= this._queue[0].length) {
      this._readIdx -= this._queue[0].length
      this._queue.shift()
    }
  }

  /** Linear fade-in at the start of every playback burst: gain 0 → 1, so a
   *  (re)start never steps out of silence at full amplitude. */
  _applyFadeIn(sample: number): number {
    if (this._fadeIn > 0) {
      const gain = 1 - this._fadeIn / this._fadeFrames
      sample *= gain
      this._fadeIn -= 1
    }
    return sample
  }

  // One render quantum: fill `out`, return false only when the stream ended
  // (explicit end, fully played out — see _ended). Port of the reference
  // process() frame loop.
  tick(out: Float32Array): boolean {
    for (let i = 0; i < out.length; i++) {
      let sample = 0

      if (this._prebufferActive && !this._playing) {
        this._tryStartPlayback()
      }

      if (this._playing) {
        if (this._underrunRamp > 0) {
          // Mid ramp-out (underrun): decay the held sample to zero.
          sample = this._underrunStartSample * (this._underrunRamp / this._fadeFrames)
          this._lastSample = sample
          this._underrunRamp -= 1
          if (this._underrunRamp <= 0) this._finishRampOut()
        } else {
          const v = this._readSample()
          if (v === null) {
            // Queue ran dry: begin a linear ramp-out from the last sample so
            // the out→silence boundary de-clicks, then re-prebuffer.
            this._underrunStartSample = this._lastSample
            this._underrunRamp = this._fadeFrames
            sample = this._underrunStartSample
            this._lastSample = sample
            this._underrunRamp -= 1
            if (this._underrunRamp <= 0) this._finishRampOut()
          } else {
            sample = v
            this._lastSample = v
            this._advance()
          }
        }

        sample = this._applyFadeIn(sample)
      } else if (this._ended) {
        // Bounded data fully played out (any ramp-out finished above): retire
        // instead of emitting silence forever waiting for a heuristic.
        return false
      }

      out[i] = sample
    }
    return true
  }
}

export const PLAYBACK_WORKLET_SRC = `
const JitterCore = ${JitterBufferCore.toString()};
class StreamProcessor extends AudioWorkletProcessor {
  constructor() {
    super();
    this.hasInterrupted = false;
    this.core = new JitterCore(sampleRate, (ev, dropped) => this.port.postMessage({ event: ev, dropped }));
    this.port.onmessage = (event) => {
      if (!event.data) return;
      const payload = event.data;
      if (payload.event === 'write') {
        const int16Array = payload.buffer;
        const float32Array = new Float32Array(int16Array.length);
        for (let i = 0; i < int16Array.length; i++) float32Array[i] = int16Array[i] / 0x8000;
        this.writeData(float32Array, payload.trackId);
      } else if (payload.event === 'interrupt') {
        this.hasInterrupted = true;
      } else if (payload.event === 'end') {
        this.core.end();
      }
    };
  }
  // trackId rides the write event (controller protocol) but playback treats
  // every write as one contiguous stream, exactly as before.
  writeData(float32Array, trackId) {
    this.core.write(float32Array);
  }
  process(inputs, outputs) {
    const outputChannelData = outputs[0][0];
    if (this.hasInterrupted || !this.core.tick(outputChannelData)) {
      this.port.postMessage({ event: 'stop' });
      return false;
    }
    return true;
  }
}
registerProcessor('stream_processor', StreamProcessor);
`

// Minimal structural types: jsdom has none of these, so the deps injection
// fakes satisfy exactly what the module touches.
export interface PlaybackAnalyser {
  connect(target: unknown): unknown
  getByteTimeDomainData(arr: Uint8Array): void
}

export interface PlaybackWorkletNode {
  port: { postMessage(data: unknown): void; onmessage: ((e: { data: unknown }) => void) | null }
  connect(target: unknown): unknown
  disconnect(): void
}

export interface PlaybackContext {
  readonly sampleRate: number
  readonly destination: unknown
  resume(): Promise<void>
  close(): Promise<void>
  // Secure-context-only API: insecure WebViews leave it undefined, which is
  // exactly what the fallback probe reads.
  readonly audioWorklet?: { addModule(url: string): Promise<void> }
  createAnalyser(): PlaybackAnalyser
  // Fallback outlet only: one-shot buffer sources on the context clock.
  readonly currentTime?: number
  createBuffer?(channels: number, length: number, sampleRate: number): PlaybackBuffer
  createBufferSource?(): PlaybackSource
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
  makeNode?: () => PlaybackWorkletNode
}

export interface Playback {
  // Creates the 24kHz context + worklet + analyser chain. Idempotent; the
  // ONLY creation point (the controller calls it from open(), inside the
  // mount click's user activation).
  ensureAudio(): Promise<void>
  write(pcm: Uint8Array): void
  interrupt(): void
  // Explicit end-of-stream (the fetch settled): the worklet plays out its
  // queue, ramps down, and retires — drained fires. Silence-gap guessing is
  // gone; this is the only drain trigger besides interrupt.
  end(): void
  onDrained(cb: () => void): void
  // One synchronous read: time-domain RMS gain-compensated to [0,1] (the
  // aura visualizer's volume input). Called from the page's rAF draw loop.
  rms(): number
  teardown(): Promise<void>
}

// ~30s of 24kHz s16le mono: ceiling for PCM queued while no node exists —
// write() must never drop bytes, but the queue also can't grow unbounded if
// the worklet never loads.
const PENDING_MAX_BYTES = 24000 * 2 * 30

// One scheduled buffer holds at most 1s: bounds the allocation when a
// runaway-sized queue drains (source nodes are cheap, one huge buffer is
// not), and matches the worklet's realtime consumption closely enough that
// interrupt/underrun granularity stays audible-identical.
const SCHED_MAX_SAMPLES = 24000

export function createPlayback(deps: PlaybackDeps = {}): Playback {
  let ctx: PlaybackContext | null = null
  let node: PlaybackWorkletNode | null = null
  let analyser: PlaybackAnalyser | null = null
  let td: Uint8Array | null = null
  let ensurePromise: Promise<void> | null = null
  let carry = new Uint8Array(0)
  let drainedCb: (() => void) | null = null
  let makeNode: (() => PlaybackWorkletNode) | null = null
  let pending: Uint8Array[] = []
  // end() that fired while no node existed: without it the flushed stream
  // never retires and the controller wedges in speak.
  let pendingEnd = false
  // Fallback engine (insecure-context WebViews): the core feeds one-shot
  // AudioBufferSourceNodes on the ctx clock. fallbackReady marks a primed
  // fallback graph (ctx + analyser exist); core is the current stream's
  // queue, one core per stream, mirroring the worklet's one-node-per-stream
  // lifecycle; sources is the active list interrupt/teardown must stop;
  // scheduledUntil is the time line's end; eos latches the explicit EOS.
  let fallbackReady = false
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

  // s16le byte pairing shared by both outlets: the worklet receives the
  // Int16Array and scales it to float in its message handler, while the
  // fallback must scale on the main thread because no worklet exists.
  const toInt16 = (bytes: Uint8Array): Int16Array => {
    const i16 = new Int16Array(bytes.length >> 1)
    for (let i = 0, j = 0; i < bytes.length; i += 2, j++) i16[j] = (bytes[i] | (bytes[i + 1] << 8)) as number
    return i16
  }

  // The worklet's message-handler arithmetic (int16 / 0x8000), run on the
  // main thread for the fallback outlet.
  const f32FromInt16 = (i16: Int16Array): Float32Array => {
    const f = new Float32Array(i16.length)
    for (let i = 0; i < i16.length; i++) f[i] = i16[i] / 0x8000
    return f
  }

  const postSamples = (bytes: Uint8Array): void => {
    if (bytes.length < 2) return
    node!.port.postMessage({ event: 'write', buffer: toInt16(bytes), trackId: 'tts' })
  }

  const deliver = (pcm: Uint8Array): void => {
    postSamples(framed(pcm))
  }

  const deliverFallback = (pcm: Uint8Array): void => {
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

  // Pending buffers were framed at push (even-length); they must go out
  // verbatim — running them through framed() again would prepend the
  // leftover carry to the queue's FRONT, mispairing every sample.
  const flushPending = (): void => {
    while (pending.length > 0) postSamples(pending.shift()!)
  }

  // ── fallback engine (no AudioWorklet) ────────────────────────────────────

  // The fallback's "stop" event: the last source ended after EOS, so the
  // stream is retired and the next write reattaches from scratch (a fresh
  // core, the same way the worklet path lazily rebuilds its node).
  const retireDrained = (): void => {
    core = null
    eos = false
    scheduledUntil = 0
    drainedCb?.()
  }

  // Explicit EOS on the fallback: the tail bypasses the floor (bounded data
  // will never cross it). With nothing left on the line there is no source
  // whose onended could deliver the drain, so it completes now instead.
  const endStream = (): void => {
    core!.end()
    eos = true
    pump()
    if (sources.length === 0) retireDrained()
  }

  // The fallback scheduler. Armed from write/end: data arrival is the only
  // moment the floor decision can change, playback progression is the ctx
  // clock's job, and completion is onended, so no timers are involved. While
  // the line is at or behind now (cold start or an underrun gap) the 500ms
  // floor gates the burst exactly as _tryStartPlayback does, and EOS bypasses
  // it for the tail; ahead of now, data extends the line mid-burst.
  const pump = (): void => {
    if (!core) return
    const c = ctx
    if (!c || !c.createBuffer || !c.createBufferSource) return
    const now = c.currentTime ?? 0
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

  // A burst anchored after a gap starts from a discontinuity: the worklet
  // ramps ~4ms in at every boundary, and a full-amplitude first sample here
  // reads as a click. Only the burst head fades; mid-burst chunks are
  // sample-continuous by construction. A tail ramp-out cannot be scheduled
  // (the pump cannot know the queue is dry until it is), so a truncated tail
  // ends at full amplitude: the stated limitation of the fallback.
  const BURST_FADE_FRAMES = 96
  const scheduleChunk = (c: PlaybackContext, samples: Float32Array, fadeHead: boolean): void => {
    const buf = c.createBuffer!(1, samples.length, c.sampleRate)
    buf.getChannelData(0).set(samples)
    if (fadeHead) {
      const data = buf.getChannelData(0)
      for (let i = 0; i < BURST_FADE_FRAMES && i < data.length; i++) data[i] *= i / BURST_FADE_FRAMES
    }
    const src = c.createBufferSource!()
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

  // The fallback's attachNode: one core per stream, the single flush point
  // for the cold-start pending queue (pending is empty whenever a stream is
  // already attached), and the deferred EOS follows the data. A retired
  // stream reattaches lazily from the next write.
  const attachStream = (): void => {
    if (core || !fallbackReady) return
    const c = ctx!
    // The worklet logs trim/underrun loudly; the fallback's emit stays a
    // no-op because the pump drains the queue on every write, leaving the
    // trim ceiling structurally out of reach here.
    core = new JitterBufferCore(c.sampleRate, () => {})
    while (pending.length > 0) core.write(f32FromInt16(toInt16(pending.shift()!)))
    pump()
    if (pendingEnd) {
      pendingEnd = false
      endStream()
    }
  }

  // Node lifecycle (voice-go page.go:142-147 precedent): one node per stream.
  // The worklet's 'stop' event (interrupt or drain — the processor returns
  // false either way) kills the node with disconnect()+null; the next write
  // lazily builds a fresh node on the already-registered module. A dead
  // processor drops every postMessage, so a write after death must land on
  // the rebuild — otherwise the stream falls into the void (silent body
  // after a filler interrupt, silence from round two on, dead waveform).
  const attachNode = (): void => {
    if (node || !analyser || !makeNode) return
    const n = makeNode()
    node = n
    n.port.onmessage = (e) => {
      const ev = (e.data as { event?: string; dropped?: number })?.event
      // worklet→main events: trim/underrun are the loss diagnostics (a
      // silent drop is exactly what hid the 30s-cap skips); stop retires.
      if (ev === 'trim' || ev === 'underrun') {
        console.debug('[tts-playback]', ev, (e.data as { dropped?: number }).dropped != null ? 'dropped=' + (e.data as { dropped?: number }).dropped : '')
        return
      }
      if (ev !== 'stop') return
      n.disconnect()
      // A rebuilt successor already owns the graph — a late stop from this
      // retired node only cleans itself up.
      if (node === n) {
        node = null
        drainedCb?.()
      }
    }
    n.connect(analyser)
    // attach is the only !node → node transition (cold-start attach from
    // ensureAudio, rebuild from write), so it is the single flush point:
    // pending is empty whenever a node already exists.
    flushPending()
    if (pendingEnd) {
      pendingEnd = false
      node.port.postMessage({ event: 'end' })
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
      // AudioWorklet is a secure-context-only API: insecure-context WebViews
      // leave ctx.audioWorklet undefined, and reading it here used to kill
      // the whole graph (every PCM chunk then piled up silently). Probe
      // before addModule and take the fallback outlet instead.
      if (typeof c.audioWorklet === 'undefined') {
        // Torn down mid-prime (teardown nulls the closure's ctx): this
        // context is closed, and building the fallback graph on it would
        // resurrect a dead session's audio.
        if (ctx !== c) return
        fallbackReady = true
        // Same aura tap as the worklet branch (AnalyserNode is not
        // secure-context-gated, so the visualizer stays live on http).
        analyser = c.createAnalyser()
        const sized = analyser as PlaybackAnalyser & { fftSize?: number; smoothingTimeConstant?: number }
        sized.fftSize = 1024
        sized.smoothingTimeConstant = 0.55
        analyser.connect(c.destination)
        td = new Uint8Array(1024)
        attachStream()
        return
      }
      const url = URL.createObjectURL(new Blob([PLAYBACK_WORKLET_SRC], { type: 'text/javascript' }))
      await c.audioWorklet.addModule(url)
      // Torn down mid-prime (teardown nulls the closure's ctx): this
      // context is closed — reviving analyser/node on it would resurrect a
      // dead session's graph.
      if (ctx !== c) return
      makeNode =
        deps.makeNode ??
        (() =>
          new AudioWorkletNode(c as unknown as BaseAudioContext, 'stream_processor', {
            numberOfInputs: 0,
            outputChannelCount: [1],
          }) as unknown as PlaybackWorkletNode)
      analyser = c.createAnalyser()
      // Aura RMS tap (readVol spec): 1024 time-domain frames, 0.55 smoothing.
      // Structural fakes carry the props as plain assignments.
      const sized = analyser as PlaybackAnalyser & { fftSize?: number; smoothingTimeConstant?: number }
      sized.fftSize = 1024
      sized.smoothingTimeConstant = 0.55
      analyser.connect(c.destination)
      td = new Uint8Array(1024)
      attachNode()
    })()
    return ensurePromise
  }

  return {
    ensureAudio,
    write(pcm: Uint8Array): void {
      if (fallbackReady) {
        attachStream()
        deliverFallback(pcm)
        return
      }
      if (!node) attachNode()
      if (!node) {
        pushPending(framed(pcm))
        return
      }
      deliver(pcm)
    },
    interrupt(): void {
      carry = new Uint8Array(0)
      // The cut stream's undelivered PCM must not suddenly play on the next
      // attach — the next stream starts from a clean queue.
      pending = []
      pendingEnd = false
      if (fallbackReady) {
        // Fallback semantics: a cut round owes no drain (only EOS drains),
        // unlike the worklet path below, whose interrupt retires the node and
        // fires drained synchronously. The only production caller nulls the
        // queue first, so the difference is unobservable.
        stopSources()
        core = null
        eos = false
        scheduledUntil = 0
        return
      }
      const n = node
      if (!n) return
      n.port.postMessage({ event: 'interrupt' })
      // The processor only returns false on its next render quantum — retire
      // the node NOW so a same-tick write (the filler→body transition) cannot
      // land on the dying processor. The late 'stop' still arrives on n's
      // port; the identity guard in its handler keeps it a no-op.
      n.disconnect()
      node = null
      drainedCb?.()
    },
    end(): void {
      if (core) {
        endStream()
        return
      }
      if (!node) {
        // Deferred EOS: the queued stream still owes the worklet its retire.
        // An empty queue owes nothing — recording it would post 'end' ahead
        // of the NEXT stream's data and skip its jitter floor.
        pendingEnd = pending.length > 0
        return
      }
      node.port.postMessage({ event: 'end' })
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
      node?.disconnect()
      node = null
      // Fallback line teardown (node?.disconnect() equivalent): the sources
      // are stopped here, not at close(), so audio cannot keep playing while
      // the close settles; guarded, so no ended can drain a torn-down session.
      // A no-op on the worklet path (sources only ever populate in fallback).
      stopSources()
      core = null
      fallbackReady = false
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
