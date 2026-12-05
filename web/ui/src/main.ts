import './index.css'
import { createChat } from './chat'
import { mountWindowControls } from './win_controls'
import { getConnection } from './ws'

window.addEventListener('error', (e) => {
  console.error('[uncaught]', e.message, e.error?.stack ?? e.error)
})
window.addEventListener('unhandledrejection', (e) => {
  console.error('[unhandled-rejection]', e.reason?.stack ?? e.reason)
})

const rootEl = document.getElementById('root')
if (!rootEl) throw new Error('#root element not found')
const chat = createChat({ connected: getConnection().connected })
rootEl.appendChild(chat.root)
// The Windows shell's pinned min/max/close trio + the win-shell class that
// turns the top bands into drag regions; a no-op on phone/plain browser.
mountWindowControls()
