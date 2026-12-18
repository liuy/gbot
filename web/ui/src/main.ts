import './index.css'
import { createChat } from './chat'
import { probeDesktopBridge } from './desktop_stt'
import { getConnection } from './ws'

window.addEventListener('error', (e) => {
  console.error('[uncaught]', e.message, e.error?.stack ?? e.error)
})
window.addEventListener('unhandledrejection', (e) => {
  console.error('[unhandled-rejection]', e.reason?.stack ?? e.reason)
})

const rootEl = document.getElementById('root')
if (!rootEl) throw new Error('#root element not found')
// Desktop detection is synchronous (window.chrome.webview probe): the chat
// mounts immediately, with the desktop dictation deps when in the Wails
// shell.
const nativeStt = probeDesktopBridge()
const chat = createChat({ connected: getConnection().connected, nativeStt })
rootEl.appendChild(chat.root)
