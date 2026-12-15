// APK native-capture SttDeps adapter. The Kotlin side registers TWO bridges
// as a pair: window.GBotVoice (sync control via addJavascriptInterface) and
// window.GBotVoicePort (WebMessageListener — string + ArrayBuffer frames).
// Kotlin gates both on the same WebViewFeature checks, so seeing one without
// the other is impossible; the paired detection below is what makes an old
// WebView APK (bridges absent) silently take the browser path. Desktop and
// jsdom never see either global, so importing this module is side-effect
// free until nativeSttDeps() is called.
import type { SttDeps, SttNativeCaptureHandle } from './stt'

// Control face (ChatFragment.GBotVoiceBridge, JavaBridge thread).
interface VoiceBridge {
  hasMicPermission(): boolean
  requestMicPermission(): void
  start(): boolean
  stop(): void
}

// Frame face (WebMessageListener port). onmessage delivers string control
// JSON or a 1024-byte s16le PCM frame as ArrayBuffer.
interface VoicePort {
  postMessage(data: string | ArrayBuffer): void
  onmessage: ((ev: { data: unknown }) => void) | null
}

const READY_TIMEOUT_MS = 2000

// Module state survives across the two creation points (dictation chat.ts +
// voice page voice_controller.ts) because the Kotlin side owns ONE capture
// and ONE port: the handshake is armed once, and the frame sink is a single
// slot where the latest opener wins (UI keeps the sessions mutually
// exclusive, so overlap is defensive, not a feature path).
let armed = false
// Ack arrival can precede the first awaitReady() call (page load → init →
// ack, mic tapped seconds later) — the boolean remembers it so the wait
// starts already settled instead of burning the 2s fallback.
let ready = false
let readyPromise: Promise<void> | null = null
let readyResolve: (() => void) | null = null
let readyTimer: number | undefined
let frameSink: ((f: Float32Array) => void) | null = null
let lastLevel = 0
let permPromise: Promise<boolean> | null = null
let permResolve: ((granted: boolean) => void) | null = null

function arm(bridge: VoiceBridge, port: VoicePort): void {
  if (armed) return
  armed = true
  port.onmessage = (ev: { data: unknown }) => onPortMessage(ev.data)
  const w = window as unknown as {
    __gbotVoicePermissionResult?: (granted: boolean) => void
  }
  w.__gbotVoicePermissionResult = (granted: boolean) => {
    // Take the resolver out BEFORE nulling: a permission answer racing a
    // second request must not hand the new promise's resolver to the old
    // dialog's answer.
    const r = permResolve
    permResolve = null
    permPromise = null
    r?.(granted)
  }
  port.postMessage('init')
}

function onPortMessage(data: unknown): void {
  if (typeof data === 'string') {
    // Nothing but our own control JSON should ever arrive as a string; a
    // parse failure is ignored rather than thrown so one bad message can
    // never interrupt the frame stream.
    let msg: { type?: string; v?: number }
    try {
      msg = JSON.parse(data)
    } catch {
      return
    }
    if (msg.type === 'ready') {
      ready = true
      window.clearTimeout(readyTimer)
      const r = readyResolve
      readyResolve = null
      r?.()
    } else if (msg.type === 'level' && typeof msg.v === 'number') {
      lastLevel = msg.v
    }
    return
  }
  if (data instanceof ArrayBuffer) {
    // Exact inverse of floatTo16Le (sttepd.go's /32767 codec): the float32
    // store rounds within 2^-24, so Math.round(v*32767) in floatTo16Le
    // recovers the original int16 for every sample but -32768 (clamped to
    // -32767, same 1-LSB semantics as an out-of-range browser sample).
    const i16 = new Int16Array(data)
    const f = new Float32Array(i16.length)
    for (let i = 0; i < i16.length; i++) f[i] = i16[i] / 32767
    frameSink?.(f)
  }
}

function awaitReady(): Promise<void> {
  if (ready) return Promise.resolve()
  if (!readyPromise) {
    readyPromise = new Promise<void>((resolve) => {
      readyResolve = resolve
      // 2s fallback: a late-or-lost ack must not hang dictation — resolving
      // anyway leaves two harmless outcomes (proxy arrives → capture runs;
      // no proxy → Kotlin start() refuses → sttInitFailed).
      readyTimer = window.setTimeout(() => {
        resolve()
      }, READY_TIMEOUT_MS)
    })
  }
  return readyPromise
}

function requestMicPermission(bridge: VoiceBridge): Promise<boolean> {
  // Single flight: while the system dialog is up, a second caller reuses
  // the pending promise instead of re-invoking the bridge (a double-tap on
  // the mic would otherwise pop two dialogs).
  if (permPromise) return permPromise
  permPromise = new Promise<boolean>((resolve) => {
    permResolve = resolve
    bridge.requestMicPermission()
  })
  return permPromise
}

async function openNativeCapture(
  bridge: VoiceBridge,
  onFrame: (f: Float32Array) => void,
): Promise<SttNativeCaptureHandle> {
  // Single slot, latest opener wins — the previous session's onFrame must
  // not keep receiving frames after a new open.
  frameSink = onFrame
  await awaitReady()
  if (!bridge.hasMicPermission()) {
    const granted = await requestMicPermission(bridge)
    if (!granted) {
      // Every exit that does not return a handle must drop the sink, or the
      // dead session's onFrame lingers into the next openNativeCapture.
      // NotAllowedError maps to sttMicDenied exactly like getUserMedia.
      frameSink = null
      throw Object.assign(new Error('mic permission denied'), { name: 'NotAllowedError' })
    }
  }
  if (!bridge.start()) {
    frameSink = null
    throw new Error('native capture start refused')
  }
  return {
    stop: () => {
      bridge.stop()
      frameSink = null
    },
    micLevel: () => lastLevel,
  }
}

export function nativeSttDeps(): SttDeps | undefined {
  const w = window as unknown as { GBotVoice?: VoiceBridge; GBotVoicePort?: VoicePort }
  const bridge = w.GBotVoice
  const port = w.GBotVoicePort
  if (!bridge || !port) return undefined
  arm(bridge, port)
  return {
    openNativeCapture: (onFrame: (f: Float32Array) => void) => openNativeCapture(bridge, onFrame),
  }
}
