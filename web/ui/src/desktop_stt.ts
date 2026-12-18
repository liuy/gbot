// Desktop (Wails WebView2) dictation adapter — the APK shape mirrored. Go
// owns the capture and pushes every frame INTO this page (ExecJS
// window.__voiceFrame, base64 s16le); the page feeds its own /ws/stt socket
// through the same sink and send code the browser path runs, so whichever
// daemon the page dialed is the one that transcribes — the daemon side has
// zero desktop special cases. Control flows the other way: a postMessage
// WITHOUT the wails: prefix lands in the host's RawMessageHandler
// (voice-start/voice-stop open and close the capture; gui_windows.go).
// Levels (window.__voiceLevel, one per 5 captured frames) and capture
// errors (window.__voiceText, the /ws/stt error-frame shape) ride ExecJS
// into the session's existing surfaces.
import { isDesktopShell, sttWsUrl } from './stt'
import type { SttDeps, SttNativeCaptureHandle, SttSocket } from './stt'

// The page's one live /ws/stt socket, recorded by the wrapped
// connectSocket: the __voiceText error signal rides into the session's
// existing onSocketMessage fail path (mic red, overlay close, teardown) —
// the payload is the /ws/stt error-frame shape, so the injection is
// byte-identical to a real upstream error.
let liveSocket: SttSocket | null = null

// Latest opener wins (the stt_native.ts sink rule): window.__voiceFrame
// lands here — the SttSession's onFrame, i.e. the exact sink the worklet
// path feeds — and dies with the handle's stop so a trailing frame never
// reaches a torn-down utterance.
let frameSink: ((f: Float32Array) => void) | null = null

// Rolling mic level from window.__voiceLevel (ExecJS, one per 5 captured
// frames): micLevel() polls it, the same shape stt_native.ts uses.
let lastLevel = 0

// A capture error that arrived before the session had a socket. stt.ts opens
// the capture (voice-start) and only dials /ws/stt afterwards, so Go's
// __voiceText can land in that window — on a machine with no microphone it is
// the FIRST thing back. Dropping it let the session run with zero frames to a
// silent empty done; the buffered payload is replayed onto the socket that
// follows, so the error bubble appears exactly as an upstream error would.
let pendingError: string | null = null

// The release drain: set by handle.stop(), fired by __voiceTail. stt.ts
// holds its ws stop frame until this resolves, so the daemon never ends the
// utterance while the pump's last frames are still crossing the bridge.
let tailWaiter: (() => void) | null = null

// The drain wait is bounded: a pump that dies without pushing a tail
// (WebView killed mid-hold, ExecJS queue stall) must not hang stt.ts's
// stop — the tail itself is pushed even on the device-lost path.
const TAIL_TIMEOUT_MS = 400

export function webviewPost(msg: string): void {
  const w = window as unknown as {
    chrome?: { webview?: { postMessage(msg: string): void } }
  }
  w.chrome?.webview?.postMessage(msg)
}

// A plain-URL window gets no injected Wails runtime JS, so nothing ever
// posts 'wails:runtime:ready' — the message whose arrival flips the
// framework's runtimeLoaded flag and releases the pendingJS queue every
// ExecJS call waits in. Without it the __voiceFrame/__voiceLevel/__voiceText
// callbacks would queue forever and stay dead. The page self-reports ready
// once.
let runtimeReadySent = false

function announceRuntimeReady(): void {
  if (runtimeReadySent) return
  runtimeReadySent = true
  webviewPost('wails:runtime:ready')
}

// decodeFrame is the exact inverse of floatTo16Le (stt.ts) — Go's capture
// emits s16le 16k mono, the same codec the browser worklet path puts on the
// socket: base64 → bytes → int16 → /32767 floats, byte-identical to the
// decode stt_native.ts runs on the APK's ArrayBuffer frames.
export function decodeFrame(b64: string): Float32Array {
  const bin = atob(b64)
  const bytes = new Uint8Array(bin.length)
  for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i)
  const i16 = new Int16Array(bytes.buffer)
  const f = new Float32Array(i16.length)
  for (let i = 0; i < i16.length; i++) f[i] = i16[i] / 32767
  return f
}

// installReceivers wires the four ExecJS entry points Go calls. Boot runs
// this once; re-install is harmless because the closures write the same
// module state.
function installReceivers(): void {
  const w = window as unknown as {
    __voiceFrame?: (b64: string) => void
    __voiceLevel?: (v: number) => void
    __voiceText?: (msg: { type?: string; message?: string }) => void
    __voiceTail?: () => void
  }
  w.__voiceFrame = (b64) => {
    if (typeof b64 !== 'string' || b64 === '') return
    try {
      const f = decodeFrame(b64)
      if (f.length > 0) frameSink?.(f)
    } catch {
      // ExecJS hands over a literal JS expression; a truncated or garbled
      // base64 payload throws in atob. One bad frame is dropped — an
      // exception here would surface as an uncaught page error mid-utterance.
    }
  }
  w.__voiceLevel = (v) => {
    if (typeof v === 'number') lastLevel = v
  }
  w.__voiceText = (msg) => {
    if (!msg || msg.type !== 'error') return
    const payload = JSON.stringify(msg)
    const sock = liveSocket
    if (!sock) {
      pendingError = payload
      return
    }
    sock.onmessage?.({ data: payload })
  }
  w.__voiceTail = () => {
    // Go pushes this ExecJS AFTER its last frame script (same FIFO queue),
    // so running it means every in-flight frame has crossed into the page.
    // The pending stop drain waits on exactly this — its whole point is to
    // keep the page's own ws stop frame behind those frames. No clearing
    // here: the finish closure owns its own identity guard and cleanup.
    tailWaiter?.()
  }
}

// openNativeCapture signals the host to open the capture and registers the
// frame sink. No handshake to await: the handle resolves immediately and
// frames start flowing once the session is live — same start/stop driving
// shape as the APK, whose capture the page drives the same way.
async function openNativeCapture(
  onFrame: (f: Float32Array) => void,
): Promise<SttNativeCaptureHandle> {
  frameSink = onFrame
  // A fresh press starts clean: an error buffered by an earlier attempt (its
  // dial never came, e.g. an immediate stop) must not fail this one's socket.
  pendingError = null
  // Stringify BEFORE the bridge call: WebView2 delivers postMessage as a
  // string, and the host's raw handler JSON-parses the payload.
  webviewPost(JSON.stringify({ type: 'voice-start' }))
  return {
    // Resolves when Go's tail marker runs (the pump pushed its last frame
    // script). The sink stays live until then: the frames still queued in
    // the ExecJS pipeline ARE the utterance tail, and clearing the slot at
    // voice-stop would truncate them at the page instead of the daemon.
    // Cleanup is ownership-checked twice: only while this finish is still
    // the registered waiter, and only while the slot still holds THIS
    // opener's sink — a fast re-press inside the drain window must never
    // let a stale drain null the new session's sink (the new opener does
    // not unregister the old waiter, so the guard alone would not do).
    // The timeout bounds a pump that dies without a tail (WebView killed,
    // queue stall) so stt.ts's stop still lands its stop frame.
    stop: () => {
      webviewPost(JSON.stringify({ type: 'voice-stop' }))
      const owned = frameSink
      return new Promise<void>((resolve) => {
        let done = false
        const finish = () => {
          if (done) return
          done = true
          if (tailWaiter === finish) {
            tailWaiter = null
            if (frameSink === owned) frameSink = null
          }
          resolve()
        }
        tailWaiter = finish
        setTimeout(finish, TAIL_TIMEOUT_MS)
      })
    },
    micLevel: () => lastLevel,
  }
}

// probeDesktopBridge decides ONCE at boot whether this page runs in the
// desktop shell; pages without it keep the getUserMedia path (chat.ts falls
// back to nativeSttDeps()/browser capture). The deps never carry the
// browser capture trio, so a desktop page can never fall into JS capture by
// accident.
export function probeDesktopBridge(): SttDeps | undefined {
  if (!isDesktopShell()) return undefined
  announceRuntimeReady()
  installReceivers()
  return {
    connectSocket: () => {
      const ws = new WebSocket(sttWsUrl())
      ws.binaryType = 'arraybuffer'
      const sock = ws as unknown as SttSocket
      liveSocket = sock
      if (pendingError) {
        const data = pendingError
        pendingError = null
        // The replay waits for the microtask: stt.ts assigns onmessage in the
        // statement right after connectSocket returns, so delivering here
        // would hit a socket that has no handler yet. The identity check
        // skips a socket a newer dial has already superseded.
        queueMicrotask(() => {
          if (liveSocket !== sock) return
          sock.onmessage?.({ data })
        })
      }
      return sock
    },
    openNativeCapture,
  }
}
