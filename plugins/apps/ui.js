// gbot apps plugin UI module (plain ESM, zero dependencies, live-editable).
// Loaded by the wui card host at /plugins/apps/ui. Contract (see
// web/ui/src/plugin_host.ts):
//   export function mount(container, ctx) -> optional cleanup
//     ctx.openChannel(plugin) -> Channel   one pipe to the protocol bridge
//     ctx.headerSlot() -> HTMLElement      host header bar slot for controls
//     ctx.close()                           closes the card
//
// Every colour here is a wui theme token (text-t1/t2/t3, ink, hairline, the
// semantic blue/violet/green/red/amber): the card follows the light and dark theme
// like the rest of the wui, and the body is transparent so the host card's
// surface shows through.
//
// One card, two views switched from the host header row (no tab row of its
// own): the four-grid icon is Apps, the monitor icon is Console. Apps asks
// the daemon-side protocol.js for Open Connector status and renders flat
// rows separated by hairlines: the connected apps sit at the top with no
// label (or one "No apps connected yet" row when there are none), the
// no-login apps under a collapsible "No login needed" header carrying their
// count — folded by default, remembered per device in localStorage. Each
// row shows the provider's icon, fetched same-origin through the daemon's
// icon mirror, when the module supplies an iconUrl, else a letter block
// (also the fallback when the image fails to load); every trouble state is
// one hint row in the same list style — the managed service ones (missing,
// pulling, starting, no docker, no compose, crashed) say what the daemon is
// doing or what is missing — and the apps page never holds an input.
//
// Console is an iframe to the managed service's console proxy, an address
// the card builds from the proxyPort the status frame names and the page's
// own host (the proxy listens on every interface like the wui and a remote
// browser must reach it through the address it opened); a ready service
// without a proxy has no console to open. While the managed service is not
// ready the console page shows its state instead of an empty frame. A
// spinner placeholder rides on the iframe until its load event takes it down
// (cosmetic only, a cross-origin iframe cannot report a failed load).
//
// The host header's status dot is driven by the latest status answer —
// green reachable, red unreachable or service unavailable, amber service
// still starting — and left alone while a query is in flight, so it never
// claims a state the card does not know.

// The no-login group's fold state is the device's, not the gateway's: '1'
// open, '0' closed, absent closed (a first open shows the connected apps
// only — the no-login catalog is dozens of rows and would bury them).
const NOAUTH_OPEN_KEY = 'connector_noauth_open'

// Letter-block icons need a deterministic tint per service: a fixed set of
// theme-token pairs indexed by a string hash. No icon library.
const TINTS = [
  'bg-blue/15 text-blue',
  'bg-violet/15 text-violet',
  'bg-green/15 text-green',
  'bg-amber/15 text-amber',
]
function iconTint(service) {
  let h = 0
  for (let i = 0; i < service.length; i++) h = (h * 31 + service.charCodeAt(i)) >>> 0
  return TINTS[h % TINTS.length]
}

function el(tag, className) {
  const e = document.createElement(tag)
  if (className) e.className = className
  return e
}

// Header switcher: same on-state tokens as the old tab row (bright text on
// the raised block), square icon-only buttons per connector-card-icons.html.
const SW_BASE = 'apps-sw flex items-center justify-center w-[34px] h-[34px] rounded-lg cursor-pointer select-none shrink-0'
const SW_ON = SW_BASE + ' text-t1 bg-ink3'
const SW_OFF = SW_BASE + ' text-t3 hover:text-t2'

const GRID_SVG = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><rect x="4" y="4" width="6.5" height="6.5" rx="1.5"/><rect x="13.5" y="4" width="6.5" height="6.5" rx="1.5"/><rect x="4" y="13.5" width="6.5" height="6.5" rx="1.5"/><rect x="13.5" y="13.5" width="6.5" height="6.5" rx="1.5"/></svg>'
const MONITOR_SVG = '<svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><rect x="2" y="3" width="20" height="14" rx="2"/><line x1="8" y1="21" x2="16" y2="21"/><line x1="12" y1="17" x2="12" y2="21"/></svg>'

// Flat list: no row box, the group container's divide-y draws the hairlines.
const ROW = 'flex items-center gap-3 px-3 py-2.5'
const LIST = 'divide-y divide-hairline'

// The no-login group's header is one full-width button: the whole line is
// the target, with the ghost buttons' hover token for feedback.
const GROUP_HEAD = 'flex items-center gap-1.5 w-full px-3 py-2.5 text-t2 text-[12px] cursor-pointer select-none hover:bg-ink3/30'
// The wui's own chevron-right (icons.ts) at the sidebar's size and classes:
// the module cannot import renderIcon, so the markup is copied, not redrawn.
const CHEVRON_SVG = '<svg class="shrink-0 text-t3 transition-transform duration-200" aria-hidden="true" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="M9 6L15 12L9 18"/></svg>'

// Letter-block icon (the fallback when the catalog has no iconUrl or the
// image refuses to load): tinted by service, first letter of the name.
function letterBlock(service, name) {
  const ico = el('span', 'w-5 h-5 rounded flex items-center justify-center text-[10px] font-semibold shrink-0 ' + iconTint(service))
  ico.textContent = name.charAt(0).toUpperCase()
  return ico
}

function appRow({ service, name, state, iconUrl }) {
  const row = el('div', ROW)
  let ico
  if (iconUrl) {
    // The bare image sits in the row as is: no box, no padding around it.
    ico = el('img', 'w-5 h-5 rounded')
    ico.alt = ''
    // Lazy: a folded group's rows are display:none, which does not stop an
    // <img> from fetching — the icons load when the group opens.
    ico.loading = 'lazy'
    // Same-origin through the daemon's icon mirror rather than the CDN,
    // whose one-hour max-age made every reopen pop the icons in one by
    // one: the mirror keeps them on disk, the browser for a day.
    ico.src = '/plugins/icon?src=' + encodeURIComponent(iconUrl)
    // The mirror answers an error when the upstream is offline, blocked or
    // 404: that must degrade to the letter block in place, never a
    // broken-image glyph.
    ico.addEventListener('error', () => ico.replaceWith(letterBlock(service, name)))
  } else {
    ico = letterBlock(service, name)
  }
  const label = el('span', 'flex-1 min-w-0 truncate text-[14px] text-t1')
  label.textContent = name
  row.append(ico, label)
  // Two state words: Active / Login expired (reauth) — the no-login group
  // carries no state.
  if (state) {
    const st = el('span', 'ml-auto text-[12px] ' + (state === 'reauth' ? 'text-red' : 'text-t2'))
    st.textContent = state === 'reauth' ? 'Login expired' : 'Active'
    row.append(st)
  }
  return row
}

// The no-login group: a hairline above the header, then the header line
// (label, count pushed right, chevron) and the divided rows below a second
// hairline (the rows container's top border, so it shows only when open).
// Folded by default; the header line is the toggle, and onChange receives
// the new state for the caller to persist.
function noauthGroup(rows, open, onChange) {
  const group = el('div', 'mt-1.5 border-t border-hairline')
  const head = el('button', GROUP_HEAD)
  head.type = 'button'
  const label = el('span')
  label.textContent = 'No login needed'
  const count = el('span', 'ml-auto text-t3 tabular-nums')
  count.textContent = String(rows.length)
  head.append(label, count)
  head.insertAdjacentHTML('beforeend', CHEVRON_SVG)
  const chev = head.lastElementChild
  group.append(head)
  let list = null
  if (rows.length) {
    list = el('div', LIST + ' border-t border-hairline')
    for (const r of rows) list.append(appRow(r))
    group.append(list)
  }
  let isOpen = open
  const sync = () => {
    chev.classList.toggle('rotate-90', isOpen)
    head.setAttribute('aria-expanded', String(isOpen))
    if (list) list.classList.toggle('hidden', !isOpen)
  }
  sync()
  head.addEventListener('click', () => {
    isOpen = !isOpen
    sync()
    onChange(isOpen)
  })
  return group
}

// A trouble state is one row of the same list, text only.
function hintRow(text, cls) {
  const row = el('div', ROW + ' text-[12px] ' + cls)
  row.textContent = text
  return row
}

// The managed connector's states short of ready, one line each. The pending
// ones pass on their own (the daemon pushes the next state); the unavailable
// ones need the user, so they say what is missing or what went wrong.
function serviceHint(msg) {
  const state = msg && msg.service ? msg.service.state : ''
  if (msg && msg.error === 'service_missing') {
    return { cls: 'text-amber', text: 'Connector binary missing — install it from Settings → Plugins' }
  }
  if (msg && msg.error === 'service_pending') {
    return { cls: 'text-amber', text: state === 'pulling' ? 'Pulling connector image…' : 'Starting connector service…' }
  }
  if (msg && msg.error === 'service_unavailable') {
    if (state === 'no-docker') return { cls: 'text-red', text: 'Docker not found — install Docker and restart gbot' }
    if (state === 'no-compose') return { cls: 'text-red', text: 'Docker Compose v2 not found' }
    return { cls: 'text-red', text: 'Connector service failed: ' + ((msg.service && msg.service.error) || 'unknown error') }
  }
  return null
}

// dotState maps a status answer to the header dot's colour and title; null
// means "no answer yet, leave the dot as the host painted it".
function dotState(msg) {
  if (!msg) return null
  if (msg.error === 'gateway_unreachable') return { color: 'red', title: 'Gateway unreachable' }
  if (msg.error === 'service_missing') return { color: 'amber', title: 'Connector binary missing' }
  if (msg.error === 'service_pending') return { color: 'amber', title: 'Starting connector service' }
  if (msg.error === 'service_unavailable') return { color: 'red', title: 'Connector service unavailable' }
  if (msg.error === 'disconnected') return { color: '', title: 'Disconnected' }
  // Only a real answer paints green: an unrecognised frame must not claim
  // the gateway is reachable.
  if (!Array.isArray(msg.connected)) return null
  return { color: 'green', title: 'Gateway reachable' }
}

export function mount(container, ctx) {
  container.innerHTML = ''
  const root = el('div', 'flex flex-col h-full')

  // Plugin-scoped CSS (switcher icon sizing + spinner keyframes) injected
  // from here: the wui core stylesheet carries no plugin-specific rules.
  const style = el('style')
  style.textContent =
    '.apps-sw svg{width:17px;height:17px;display:block}' +
    '.apps-spin{width:14px;height:14px;border-radius:50%;border:2px solid var(--color-t3);border-top-color:var(--color-blue);animation:apps-spin .9s linear infinite}' +
    '@keyframes apps-spin{to{transform:rotate(360deg)}}'
  document.head.append(style)

  // ---- header switcher: fills the host bar's slot, the bar's flex-1 region,
  // so the two icon buttons sit right after the title cluster while ✕ stays
  // alone on the right.
  const slot = ctx.headerSlot()
  const swApps = el('button', SW_ON)
  swApps.type = 'button'
  swApps.title = 'Apps'
  swApps.setAttribute('aria-label', 'Apps')
  swApps.innerHTML = GRID_SVG
  const swConsole = el('button', SW_OFF)
  swConsole.type = 'button'
  swConsole.title = 'Console'
  swConsole.setAttribute('aria-label', 'Console')
  swConsole.innerHTML = MONITOR_SVG
  slot.classList.add('gap-[2px]')
  slot.append(swApps, swConsole)
  // The host bar is title → status dot → slot, so the dot is the slot's left
  // sibling. Shape-guarded: an unrelated host refactor must not have us
  // painting some other element.
  const dotEl = slot.previousElementSibling
  const dot = dotEl && dotEl.classList.contains('rounded-full') ? dotEl : null

  // ---- Apps page: the list runs edge to edge of the card body; the rows'
  // own px-3 is the only inset.
  const pgApps = el('div', 'flex-1 min-h-0 overflow-y-auto')
  const appsBody = el('div', 'pb-2')
  pgApps.append(appsBody)

  // ---- Console page: the iframe behind the loading layer.
  const pgConsole = el('div', 'flex-1 min-h-0 flex flex-col')
  const frameWrap = el('div', 'relative flex flex-1 min-h-0 flex flex-col')
  const iframe = el('iframe', 'flex-1 w-full')
  // The placeholder covers the iframe's exact box until the load event
  // removes it, so a slow console shows a spinner instead of an empty frame;
  // while the managed service is not ready it carries that state instead.
  const ph = el('div', 'absolute inset-0 flex items-center justify-center gap-2 bg-ink3 text-[12px] text-t2')
  const phSpin = el('span', 'apps-spin shrink-0')
  const phText = el('span')
  ph.append(phSpin, phText)
  frameWrap.append(iframe, ph)
  pgConsole.append(frameWrap)

  root.append(pgApps, pgConsole)
  container.append(root)

  // The no-login group's fold state: read once per mount, kept across the
  // body rebuilds, written back on every toggle.
  let noauthOpen = localStorage.getItem(NOAUTH_OPEN_KEY) === '1'
  // The latest status answer: the console URL's only source.
  let status = null

  // consoleSrc: where the iframe goes, or null while the managed service is
  // not ready or has no proxy. The proxy listens on every interface like the
  // wui itself, so the iframe follows the page's own host; a locally opened
  // page names the loopback literal so the console's origin matches the OAuth
  // redirect URI.
  function consoleSrc(msg) {
    if (!msg || msg.error === 'disconnected') return null
    const s = msg.service
    if (!s || s.state !== 'ready') return null
    if (!s.proxyPort) return null
    const host = location.hostname === 'localhost' || location.hostname === '127.0.0.1' ? '127.0.0.1' : location.hostname
    return location.protocol + '//' + host + ':' + s.proxyPort + '/'
  }

  function renderConsole() {
    // Disconnected knows nothing new: the frame keeps the address it had.
    if (status && status.error === 'disconnected') return
    const src = consoleSrc(status)
    if (!src) {
      // Not ready yet (or nothing heard): the service's state in place of
      // an empty frame.
      iframe.removeAttribute('src')
      const hint = serviceHint(status)
      phText.textContent = hint ? hint.text : ''
      // A spinner means progress: pending states and the wait for the first
      // answer get one, an unavailable service does not.
      phSpin.classList.toggle('hidden', !!status && status.error !== 'service_pending')
      frameWrap.append(ph)
      return
    }
    // src is only touched when it changes: reloading the console on every
    // render would drop its in-page state. A new src is a fresh navigation,
    // so the placeholder goes back up over the iframe until the load event
    // takes it down.
    if (iframe.getAttribute('src') !== src) {
      iframe.setAttribute('src', src)
      phText.textContent = 'Loading ' + src
      phSpin.classList.remove('hidden')
      frameWrap.append(ph)
    }
  }

  // Only a load of an addressed frame takes the layer down: with no src (the
  // service is not ready) the layer is the page's content, and jsdom fires
  // load when the attribute goes away.
  iframe.addEventListener('load', () => {
    if (iframe.getAttribute('src')) ph.remove()
  })

  // ---- view switching
  function switchView(name) {
    swApps.className = name === 'apps' ? SW_ON : SW_OFF
    swConsole.className = name === 'console' ? SW_ON : SW_OFF
    pgApps.classList.toggle('hidden', name !== 'apps')
    pgConsole.classList.toggle('hidden', name !== 'console')
  }
  swApps.addEventListener('click', () => switchView('apps'))
  swConsole.addEventListener('click', () => switchView('console'))

  // ---- status wiring
  let disposed = false
  const encoder = new TextEncoder()
  const decoder = new TextDecoder()
  const channel = ctx.openChannel('apps')

  function send(frame) {
    channel.send(encoder.encode(JSON.stringify(frame)))
  }
  const requestStatus = () => send({ type: 'status' })

  function renderStatus(msg) {
    if (disposed) return
    status = msg
    renderConsole()
    appsBody.replaceChildren()
    // Only a real answer moves the dot: it keeps the previous answer's
    // colour until the next one arrives, never resetting in between.
    const state = dotState(msg)
    if (dot && state) {
      dot.style.background = state.color ? 'var(--color-' + state.color + ')' : ''
      dot.title = state.title
    }
    if (!msg) return
    const hint = serviceHint(msg)
    if (hint) {
      appsBody.append(hintRow(hint.text, hint.cls))
      return
    }
    if (msg.error === 'gateway_unreachable') {
      // A plain failure row: the status refreshes on open and on every
      // service push, and a tap that only re-asks changes nothing visible.
      appsBody.append(hintRow('Gateway unreachable', 'text-red'))
      return
    }
    // Channel gone (daemon/ws dropped): the snapshot is stale, say so
    // instead of leaving it looking live.
    if (msg.error === 'disconnected') {
      appsBody.append(hintRow('Disconnected', 'text-t2'))
      return
    }
    // The tools arrived after the live engines were built: only engines
    // created from now on see them, and /clear will not help — say so once
    // the service is up, above the list, where it is not scrolled away.
    if (msg.toolsNewEnginesOnly && msg.service && msg.service.state === 'ready') {
      appsBody.append(hintRow('Connector tools load in engines created from now on (use /engine new or restart gbot)', 'text-t3'))
    }
    const connected = Array.isArray(msg.connected) ? msg.connected : []
    const noauth = Array.isArray(msg.noauth) ? msg.noauth : []
    // The connected apps stand at the top with no label; zero of them is a
    // real state and reads as one row in the list style, not as nothing.
    if (connected.length) {
      const list = el('div', LIST)
      for (const r of connected) list.append(appRow(r))
      appsBody.append(list)
    } else {
      appsBody.append(hintRow('No apps connected yet', 'text-t2'))
    }
    // Each status answer rebuilds the body, so the fold state lives in mount
    // scope across renders and in localStorage across remounts. An empty
    // group renders nothing: a header that opens onto no rows is a dead
    // switch.
    if (noauth.length > 0) {
      appsBody.append(
        noauthGroup(noauth, noauthOpen, (open) => {
          noauthOpen = open
          localStorage.setItem(NOAUTH_OPEN_KEY, open ? '1' : '0')
        }),
      )
    }
  }

  channel.setOnMessage((data) => {
    let msg
    try {
      msg = JSON.parse(decoder.decode(data))
    } catch {
      return
    }
    // JSON but not an object ("null", "42"): no reply shape, nothing to render.
    if (!msg || typeof msg !== 'object') return
    // Only a status frame renders; anything else the daemon sends is not
    // the card's to show.
    if (msg.type !== 'status') return
    renderStatus(msg)
  })
  channel.setOnClose(() => {
    renderStatus({ error: 'disconnected' })
  })
  requestStatus()

  renderConsole()
  switchView('apps')

  return () => {
    disposed = true
    style.remove()
    channel.close()
  }
}
