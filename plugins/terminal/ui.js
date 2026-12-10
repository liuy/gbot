// gbot terminal plugin UI module (plain ESM plus the vendored xterm.js
// bundle beside it). Loaded by the wui card host at /plugins/terminal/ui.
// Contract (web/ui/src/plugin_host.ts):
//   export function mount(container, ctx) -> cleanup
//     ctx.openChannel(plugin) -> Channel   JSON frames to protocol.js
//     ctx.close()                         closes the card
//     ctx.setFullscreen(on)               browser fullscreen + keyboard lock, or
//                                         the CSS maximize where the API is missing
//
// Frames (JSON text):
//   → {type:'open', cols, rows}       spawn bash (pty)
//   → {type:'in', data}               keyboard input (xterm onData text)
//   → {type:'resize', cols, rows}     pty size change
//   → {type:'kill'}                   protocol-level, never sent by the card:
//                                     ends the session; no exit frame follows
//   ← {type:'ready', pty}             spawned; pty:false = degraded to pipes
//   ← {type:'out', data}              pty output, base64 (binary over text)
//   ← {type:'exit', code}             bash ended: the card closes with it
//   ← {type:'error', error}           spawn failed
//
// One card, one bash. The host's ✕ is the other end of a live session: it
// closes the channel, and protocol.js kills what it holds for a closed
// channel. When bash exits the card closes itself, as a terminal window
// does; a spawn failure keeps it open to show the error.
//
// The terminal area is always dark, whatever the wui theme: a terminal in a
// light card reads worse than a dark pane on a light chrome.
//
// Sizing: a ResizeObserver on the wrap fits the terminal. The ready frame
// re-pushes the size: the observer's first frame can fire before
// protocol.js has spawned anything, and a resize before the open frame is
// dropped there — without the re-push the pty would stay at 80x24.
//
// Scrolling: xterm 6 keeps its scroll position in its own scrollable
// element — the .xterm-viewport never overflows, so nothing scrolls
// natively, wheel events are what move the buffer, and its touch hooks feed
// a gesture layer with no subscriber — so on a phone a finger drag moved
// nothing. The wrap turns the drag into scrollLines itself, one row per row
// of travel. The wheel step is doubled: in Chrome, xterm's 50px a notch is
// half of the browser's own (Firefox and macOS trackpads go through its
// deltaY/40 path instead).
import { Terminal, FitAddon, css } from './assets/xterm.js'

const FONT_FAMILY = "ui-monospace,'SF Mono',Menlo,Consolas,monospace"
// GitHub Dark: the palette xterm's own docs use, dim enough to sit under
// the wui's dark ink without matching it exactly.
const THEME = {
  background: '#010409',
  foreground: '#e6edf3',
  cursor: '#e6edf3',
  cursorAccent: '#010409',
  selectionBackground: 'rgba(56,139,253,.4)',
  // A 4px thumb at xterm's default 20% vanishes on a phone screen.
  scrollbarSliderBackground: 'rgba(230,237,243,.45)',
  scrollbarSliderHoverBackground: 'rgba(230,237,243,.6)',
  scrollbarSliderActiveBackground: 'rgba(230,237,243,.7)',
  // The ruler outline is always painted in this colour (a 1px line down the
  // ruler's left edge); transparent keeps the gutter bare.
  overviewRulerBorder: 'rgba(0,0,0,0)',
  black: '#484f58',
  red: '#ff7b72',
  green: '#3fb950',
  yellow: '#d29922',
  blue: '#58a6ff',
  magenta: '#bc8cff',
  cyan: '#39c5cf',
  white: '#b1bac4',
  brightBlack: '#6e7681',
  brightRed: '#ffa198',
  brightGreen: '#56d364',
  brightYellow: '#e3b341',
  brightBlue: '#79c0ff',
  brightMagenta: '#d2a8ff',
  brightCyan: '#56d4dd',
  brightWhite: '#dddddd',
}

function el(tag, className) {
  const e = document.createElement(tag)
  if (className) e.className = className
  return e
}

function b64ToBytes(b64) {
  return Uint8Array.from(atob(b64), (c) => c.charCodeAt(0))
}

// Fullscreen toggle: the host bar's maximize icon and on-state tokens, same
// as the apps switcher and the VNC console's chip.
const MAXIMIZE_SVG =
  '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M8 3H5a2 2 0 0 0-2 2v3"/><path d="M21 8V5a2 2 0 0 0-2-2h-3"/><path d="M3 16v3a2 2 0 0 0 2 2h3"/><path d="M16 21h3a2 2 0 0 0 2-2v-3"/></svg>'
const FS_BASE =
  'terminal-fs flex items-center justify-center w-[34px] h-[34px] rounded-lg cursor-pointer select-none shrink-0'
const FS_ON = FS_BASE + ' text-t1 bg-ink3'
const FS_OFF = FS_BASE + ' text-t3 hover:text-t2'

export function mount(container, ctx) {
  container.innerHTML = ''
  const root = el('div', 'flex flex-col h-full')
  // Hints sit above the terminal: spawn errors and the no-PTY notice.
  const hints = el('div', 'flex flex-col gap-1 px-[10px]')
  hints.hidden = true
  const body = el('div', 'flex-1 min-h-0 px-[10px] pb-[10px]')
  const wrap = el('div', 'terminal-wrap relative h-full rounded-lg overflow-hidden cursor-text')
  wrap.style.background = THEME.background
  root.append(hints, body)
  body.append(wrap)
  container.append(root)

  const style = el('style')
  // Overlay-scrollbar look: a 4px thumb sitting on the box edge. xterm places
  // the thumb by inline style inside the padded content box, so it is shifted
  // into the right padding rather than repositioned.
  style.textContent =
    css +
    '.terminal-session .xterm{padding:10px 4px 10px 12px}' +
    '.terminal-session .xterm .xterm-scrollable-element>.scrollbar.vertical{transform:translateX(4px)}' +
    '.terminal-session .xterm .xterm-scrollable-element>.scrollbar.vertical>.slider{border-radius:2px}' +
    '.terminal-fs svg{width:17px;height:17px;display:block}'
  document.head.append(style)

  function showHint(cls, text) {
    hints.innerHTML = ''
    const row = el('div', 'text-[12px] ' + cls)
    row.textContent = text
    hints.append(row)
    hints.hidden = false
  }

  // ---- the host bar's status dot: title → dot → slot (→ ✕), so the dot is
  // the slot's left sibling, shape-guarded like the apps plugin so an
  // unrelated host refactor cannot have us painting some other element. The
  // slot holds the fullscreen toggle; title and ✕ stay the host's.
  const dotEl = ctx.headerSlot().previousElementSibling
  const dot = dotEl && dotEl.classList.contains('rounded-full') ? dotEl : null
  function paintDot(color, title) {
    if (!dot) return
    dot.style.background = color
    dot.title = title
  }
  paintDot('var(--color-green)', 'Connected')
  const slot = ctx.headerSlot()
  const fsBtn = el('button', FS_OFF)
  fsBtn.type = 'button'
  fsBtn.title = 'Fullscreen'
  fsBtn.setAttribute('aria-label', 'Fullscreen')
  fsBtn.innerHTML = MAXIMIZE_SVG
  let fullscreen = false
  function paintFs(on) {
    fullscreen = on
    fsBtn.className = on ? FS_ON : FS_OFF
    fsBtn.title = on ? 'Exit fullscreen' : 'Fullscreen'
    fsBtn.setAttribute('aria-label', fsBtn.title)
  }
  paintFs(false)
  fsBtn.addEventListener('click', () => {
    const on = !fullscreen
    paintFs(on)
    // A refused browser fullscreen (policy, embedding) must not leave the
    // toggle claiming a state the document is not in.
    // The click leaves the focus on the button — Enter/Space would toggle
    // again and typed keys never reach the pty — so the terminal gets it
    // back once the toggle settles, refused or not.
    ctx.setFullscreen(on).catch(() => paintFs(false)).finally(() => term.focus())
  })
  // The browser can leave fullscreen by itself (Android's back button or
  // gesture, Esc — held down where the keyboard lock is on): the toggle
  // follows the document, not the click. The host releases the keyboard
  // lock on the same event.
  function onFullscreenChange() {
    if (document.fullscreenElement || !fullscreen) return
    paintFs(false)
  }
  document.addEventListener('fullscreenchange', onFullscreenChange)
  slot.append(fsBtn)

  const encoder = new TextEncoder()
  const decoder = new TextDecoder()
  let disposed = false
  const channel = ctx.openChannel('terminal')
  function send(obj) {
    channel.send(encoder.encode(JSON.stringify(obj)))
  }

  const term = new Terminal({
    fontFamily: FONT_FAMILY,
    fontSize: 13,
    lineHeight: 1.35,
    scrollback: 10000,
    scrollSensitivity: 2,
    // xterm 6 has no scrollbar-width option: the thumb takes the overview
    // ruler's width, and the ruler itself stays empty without decorations.
    overviewRuler: { width: 4 },
    cursorBlink: true,
    theme: THEME,
  })
  const fit = new FitAddon()
  term.loadAddon(fit)
  const host = el('div', 'terminal-session h-full')
  term.open(host)
  wrap.append(host)

  // ---- clipboard: smart Ctrl+C / Ctrl+V (Windows Terminal semantics).
  // Ctrl+C with a selection copies it and clears the selection (so a second
  // Ctrl+C is a clean SIGINT, not another copy); without a selection it falls
  // through — xterm sends 0x03 and interrupt keeps working. Ctrl+V pastes via
  // term.paste (keeps bracketed-paste wrapping) where the async clipboard API
  // exists; on insecure http origins (phone / remote LAN) there is no API,
  // and returning false without preventDefault lets the browser's native
  // paste event reach xterm's own paste listener instead — returning false
  // alone does not cancel the keydown's default, verified against the
  // vendored bundle. Ctrl+Shift is left untouched. Mac short-circuits:
  // Cmd+C/V already work through xterm's native copy/paste events, and a Mac
  // Ctrl+C must stay SIGINT even with a stale drag-selection around.
  const isMac = /mac/i.test(navigator.platform || '')
  async function copyText(text) {
    // Secure contexts have the async clipboard API; http:// (phone / remote
    // LAN access) does not — fall back to execCommand inside the key
    // gesture, which still works there. xterm's selection is internal, so
    // execCommand needs the text staged in a throwaway textarea.
    try {
      await navigator.clipboard.writeText(text)
      return
    } catch { /* absent or denied — fall through */ }
    const ta = document.createElement('textarea')
    ta.value = text
    ta.style.position = 'fixed'
    ta.style.opacity = '0'
    document.body.appendChild(ta)
    ta.select()
    try { document.execCommand('copy') } catch { /* best effort */ }
    ta.remove()
  }
  term.attachCustomKeyEventHandler((e) => {
    if (e.type !== 'keydown') return true
    if (isMac) return true
    if (!e.ctrlKey || e.altKey || e.metaKey) return true
    if (e.shiftKey) return true // Ctrl+Shift stays xterm's
    if (e.key === 'c' || e.key === 'C') {
      if (term.hasSelection()) {
        const sel = term.getSelection()
        term.clearSelection()
        copyText(sel)
        return false
      }
      return true // SIGINT
    }
    if (e.key === 'v' || e.key === 'V') {
      if (navigator.clipboard) {
        // Secure origin: own paste through the async API (bracketed-paste via
        // term.paste); preventDefault so the browser's native paste doesn't
        // double-fire alongside ours.
        e.preventDefault()
        navigator.clipboard.readText().then((text) => { if (text) term.paste(text) }).catch(() => {})
        return false
      }
      // Insecure origin (http LAN/remote): no clipboard API — let the browser's
      // native paste event through (xterm's own paste listener handles it).
      return false
    }
    return true
  })

  term.onData((str) => {
    if (!disposed) send({ type: 'in', data: str })
  })

  // ---- touch scrolling, one row per row of travel (see the module header).
  // A gesture that ever has two fingers is left alone for good: pinch is
  // the browser's, and a resumed one-finger drag would jump by whatever the
  // first finger moved meanwhile.
  let touching = false
  let touchY = 0
  let carry = 0
  let rowHeight = 0
  wrap.addEventListener(
    'touchstart',
    (e) => {
      touching = e.touches.length === 1
      if (!touching) return
      touchY = e.touches[0].clientY
      carry = 0
      const screen = wrap.querySelector('.xterm-screen')
      rowHeight = screen ? screen.getBoundingClientRect().height / term.rows : 0
    },
    { passive: true },
  )
  wrap.addEventListener(
    'touchmove',
    (e) => {
      if (!touching) return
      if (e.touches.length !== 1 || !(rowHeight > 0)) {
        touching = false
        return
      }
      // Ours alone: a drag on the terminal must not drag the page behind
      // the card. The carry keeps sub-row travel for the next event, so a
      // slow drag still adds up to whole rows.
      e.preventDefault()
      const y = e.touches[0].clientY
      carry += touchY - y
      touchY = y
      const rows = Math.trunc(carry / rowHeight)
      if (rows) {
        carry -= rows * rowHeight
        term.scrollLines(rows)
      }
    },
    { passive: false },
  )
  const endTouch = () => {
    touching = false
  }
  wrap.addEventListener('touchend', endTouch)
  wrap.addEventListener('touchcancel', endTouch)

  let lastCols = 0
  let lastRows = 0
  function pushSize() {
    fit.fit()
    const cols = term.cols
    const rows = term.rows
    if (cols === lastCols && rows === lastRows) return
    lastCols = cols
    lastRows = rows
    send({ type: 'resize', cols, rows })
  }

  channel.setOnMessage((data) => {
    if (disposed) return
    let msg
    try {
      msg = JSON.parse(decoder.decode(data))
    } catch {
      return
    }
    if (!msg || typeof msg !== 'object') return
    if (msg.type === 'out') {
      term.write(b64ToBytes(msg.data))
      return
    }
    if (msg.type === 'exit') {
      // The host's close runs the cleanup below: bash is gone, so the card
      // goes with it, like a terminal window.
      ctx.close()
      return
    }
    if (msg.type === 'ready') {
      if (msg.pty === false) showHint('text-amber', 'No PTY on this host — bash runs without a prompt')
      lastCols = 0
      lastRows = 0
      pushSize()
      return
    }
    if (msg.type === 'error') {
      showHint('text-red', 'bash: ' + msg.error)
    }
  })
  channel.setOnClose(() => {
    paintDot('var(--color-red)', 'Disconnected')
  })

  const ro = new ResizeObserver(() => {
    if (!disposed) pushSize()
  })
  ro.observe(wrap)
  wrap.addEventListener('click', () => term.focus())
  // Synchronous fit and focus at mount: the card is in the DOM and laid out
  // by now (the host appends the sheet before mount), and the observer's
  // next frame fits again as a backstop.
  fit.fit()
  term.focus()
  send({ type: 'open', cols: 80, rows: 24 })

  return () => {
    disposed = true
    document.removeEventListener('fullscreenchange', onFullscreenChange)
    ro.disconnect()
    term.dispose()
    style.remove()
    channel.close()
  }
}
