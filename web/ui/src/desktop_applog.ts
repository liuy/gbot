// Desktop (Wails WebView2) app-log adapter — mirrors the Android shell's
// AppLogsBridge (app/android/.../AppLogsBridge.kt): the page only tails and
// clears the host's log ring. The APK gets a synchronous JavascriptInterface;
// here the ring lives in the Go host (cmd/gbot/applog.go) and the pull rides
// the same bare postMessage channel the dictation adapter uses: the page
// posts {"type":"app-logs-tail","id","n"} and the host answers with one
// ExecJS, window.__appLogs(id, text). The id lets a stale answer resolve
// nothing (desktop_stt.ts owns the channel itself).
import { isDesktopShell } from './stt'
import { webviewPost } from './desktop_stt'

export interface DesktopAppLogs {
  pull: (n: number) => Promise<string>
  clear: () => void
}

let seq = 0
const pending = new Map<number, (text: string) => void>()

// install wires window.__appLogs once per page. A window without the
// resolver is a new page: the id sequence restarts with it, and no resolver
// left from the old page can be kept waiting.
function install(): void {
  const w = window as unknown as { __appLogs?: (id: number, text: string) => void }
  if (w.__appLogs) return
  seq = 0
  pending.clear()
  w.__appLogs = (id, text) => {
    const cb = pending.get(id)
    if (!cb) return
    pending.delete(id)
    cb(typeof text === 'string' ? text : '')
  }
}

export function desktopAppLogs(): DesktopAppLogs | undefined {
  if (!isDesktopShell()) return undefined
  install()
  return {
    pull: (n) =>
      new Promise((resolve) => {
        const id = ++seq
        pending.set(id, resolve)
        webviewPost(JSON.stringify({ type: 'app-logs-tail', id, n }))
      }),
    clear: () => webviewPost(JSON.stringify({ type: 'app-logs-clear' })),
  }
}
