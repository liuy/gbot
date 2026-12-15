import { createElement } from './dom'
import { setPopupBoundary } from './utils'
import type { PluginCard } from './plugin_host'
import type { RemoteDevice } from './vnc'

// Desktop three-column shell. The gate is JS (two matchMedia queries) and the
// result lands as a `desktop-shell` class on the chat root — the stylesheet
// has no media query, so with the class absent the phone styles evaluate
// byte-identically. The pane hosts "view" surfaces (plugin card, VNC console,
// artifact sheet, settings page) by reparenting each module's persistent root
// into the pane body; module internals stay untouched.

export type PaneSurface =
  | { kind: 'plugin'; card: PluginCard }
  | { kind: 'vnc'; device: RemoteDevice }
  | { kind: 'artifact'; name: string }
  | { kind: 'settings' }

// v5 prototype interaction numbers: full nav 288 / rail 52, pane 480 default.
const NAV_W = 288
const RAIL_W = 52
const PANE_MIN = 320
// The smallest chat column. It doubles as the gate width together with the
// nav: a viewport that cannot hold nav + chat is a phone layout, and the
// pane's own floor yields below rather than pushing the gate higher.
const CHAT_MIN = 480
const PANE_DEFAULT = 480
const PANE_WIDTH_KEY = 'gbot-pane-width'
// cap = what the viewport leaves beside nav + chat; the 320 floor yields to
// that cap so a tight viewport shrinks the pane instead of overflowing.
export function clampPaneWidth(w: number, shellW: number, navW: number): number {
  const avail = Math.max(0, shellW - navW - CHAT_MIN)
  return Math.min(avail, Math.max(PANE_MIN, w))
}

// Identity for the re-click toggle: the kind plus the key a caller re-requests
// by (card / device / artifact name). Settings has none — its kind alone is it.
const surfaceKey = (s: PaneSurface): string =>
  s.kind === 'plugin' ? `plugin:${s.card.name}`
  : s.kind === 'vnc' ? `vnc:${s.device.name}`
  : s.kind === 'artifact' ? `artifact:${s.name}`
  : s.kind

export interface DesktopShellOpts {
  chatRoot: HTMLElement
  // The chat column ([data-main]): header popups center on it while the
  // shell is active instead of on the viewport, where they'd hit the pane.
  mainEl: HTMLElement
  // isOpen deliberately absent on all three surfaces: the state machine owns
  // `current` and never consults surface open state — a dead interface member
  // would invite drift between two sources of truth.
  vncSheet: { root: HTMLElement; open: (d: RemoteDevice) => void; close: () => void }
  // hosted on open is the pane mount: the sheet swaps its phone handle for
  // the pane bar. The sheet resets it on close, so teardown needs no flag.
  artifactSheet: {
    root: HTMLElement
    open: (name: string, opts?: { hosted?: boolean }) => void
    close: () => void
  }
  settingsPage: { root: HTMLElement; open: () => void; close: () => void }
  openPlugin: (card: PluginCard, opts: { host: HTMLElement; onClosed: () => void }) => void
  closePlugin: () => void
  onModeChange?: (active: boolean) => void
}

export interface DesktopShellHandles {
  paneRoot: HTMLElement
  active: () => boolean
  openSurface: (s: PaneSurface) => void
  close: () => void
  current: () => PaneSurface | null
  hostedSelfClosed: () => void
  // Re-applies the docked bar after a sidebar list rebuild (the rows are
  // rebuilt bare, so the open surface's bar would vanish otherwise). With
  // nothing open it only strips stale marks; with the gate off there is
  // never a current surface, so it is a no-op there.
  syncRows: () => void
  // Header hamburger on desktop: expanded nav ↔ 52px rail.
  toggleNav: () => void
  destroy: () => void
}

export function createDesktopShell(opts: DesktopShellOpts): DesktopShellHandles {
  const { chatRoot } = opts

  const paneRoot = createElement('div', 'pane')
  paneRoot.setAttribute('data-pane', '')
  const grip = createElement('div', 'pane-grip')
  grip.setAttribute('data-pane-grip', '')
  const paneBody = createElement('div', 'pane-body')
  paneBody.setAttribute('data-pane-body', '')
  paneRoot.append(grip, paneBody)
  chatRoot.appendChild(paneRoot)

  const loadWidth = (): number => {
    const raw = Number(localStorage.getItem(PANE_WIDTH_KEY))
    return Number.isFinite(raw) && raw > 0 ? raw : PANE_DEFAULT
  }
  // paneW is the user's preferred width (stored / dragged). Only the applied
  // value is clamped, against the nav state of the moment: folding or
  // unfolding the nav, a transient narrow window, or a surface switch must
  // not overwrite the number the user chose.
  let paneW = loadWidth()
  let navCollapsed = false
  const navW = () => (navCollapsed ? RAIL_W : NAV_W)
  const appliedWidth = () => clampPaneWidth(paneW, window.innerWidth, navW())
  const applyWidth = () => {
    paneRoot.style.setProperty('--pane-w', `${Math.round(appliedWidth())}px`)
  }
  const setNavCollapsed = (on: boolean) => {
    navCollapsed = on
    chatRoot.classList.toggle('nav-collapsed', on)
  }
  // Mirrors paneRoot's 'open' class onto the chat root: the frameless
  // reservation (--winpad-right on .header-col) only applies while the chat
  // column reaches the window's right edge — with a pane open the trio sits
  // over the pane's corner and the stats right-align normally.
  const setPaneOpen = (on: boolean) => {
    chatRoot.classList.toggle('pane-open', on)
  }
  // Expanded nav + min chat + the smallest pane worth showing: below this the
  // shell folds the nav on its own. The user's toggle can still re-expand it.
  const fitsExpanded = () => window.innerWidth - NAV_W - CHAT_MIN >= PANE_MIN
  // A hand expansion outranks the fallback — otherwise every later open or
  // resize folds the nav straight back. The gate crossing clears the pin
  // because the mobile overlay cannot undo a fold: carried back to the
  // desktop it would be a nav nothing could ever fold.
  let navPinned = false
  const foldIfNoRoom = () => {
    if (navCollapsed || navPinned || fitsExpanded()) return
    setNavCollapsed(true)
  }
  const toggleNav = () => {
    if (!enabled) return
    setNavCollapsed(!navCollapsed)
    navPinned = !navCollapsed
    applyWidth()
  }

  let switching = false
  let closing = false
  let current: PaneSurface | null = null
  let dragging = false
  let dragStartX = 0
  let dragStartW = 0

  // Each surface's own close already runs through teardown; the onClosed /
  // onSelfClose backflow lands on these flags so a dying surface cannot drag
  // the next one (or itself) through close() a second time.
  const teardown = () => {
    if (!current) {
      paneBody.replaceChildren()
      return
    }
    switch (current.kind) {
      case 'plugin':
        // The card removes its own sheet, leaving no residue in the body.
        opts.closePlugin()
        break
      case 'vnc':
        opts.vncSheet.close()
        chatRoot.appendChild(opts.vncSheet.root)
        break
      case 'artifact':
        // close() before the reparent: it drops the inline height to 0 while
        // the CSS pin is still active, so the base rule's height transition
        // never fires on the way out of the pane.
        opts.artifactSheet.close()
        chatRoot.appendChild(opts.artifactSheet.root)
        break
      case 'settings':
        opts.settingsPage.close()
        opts.settingsPage.root.classList.remove('pane-hosted-page')
        chatRoot.appendChild(opts.settingsPage.root)
        break
    }
  }

  const syncRows = () => {
    const c = current
    const marks: Array<[string, string | null]> = [
      ['data-plugin-row', c?.kind === 'plugin' ? c.card.name : null],
      ['data-device-row', c?.kind === 'vnc' ? c.device.name : null],
      ['data-game-row', c?.kind === 'artifact' ? c.name : null],
      ['data-artifact-row', c?.kind === 'artifact' ? c.name : null],
    ]
    // document scope: the rail flyout's rows live on document.body (they
    // escape the collapsed rail's clipping) and must dock like the
    // sidebar's rows. Empty-valued attrs (settings panel rows) never match
    // a non-null key.
    for (const [attr, key] of marks) {
      for (const row of document.querySelectorAll(`[${attr}]`)) {
        row.classList.toggle('docked', key !== null && row.getAttribute(attr) === key)
      }
    }
  }
  // The flyout rebuilds its rows AFTER the pane opens (hover is decoupled
  // from pane lifecycle) — rows re-render, then ask for a re-sync. Sidebar
  // dispatches on document; the flyout is body-level, so a chatRoot-scoped
  // listener would never hear it (events travel target→ancestors only).
  const onDockedSync = () => syncRows()
  document.addEventListener('gb-docked-sync', onDockedSync)

  const close = () => {
    if (closing || !current) return
    closing = true
    try {
      teardown()
      current = null
      paneRoot.classList.remove('open')
      setPaneOpen(false)
      syncRows()
    } finally {
      closing = false
    }
  }

  const hostedSelfClosed = () => {
    if (!switching && !closing && current) close()
  }

  const openSurface = (s: PaneSurface) => {
    // A request riding a close dies here: the teardown in flight still owns
    // the pane, and anything opened now would be orphaned by the rest of
    // close() nulling `current` a moment later — after re-running teardown
    // on the surface it is still tearing down.
    if (!enabled || closing) return
    // Re-requesting the open surface toggles it closed. Every row's click
    // lands here, so this one check makes all four surfaces toggle — a
    // per-caller version would drift. `!switching` mirrors hostedSelfClosed:
    // a request riding a switch is not a user's second click.
    if (!switching && current && surfaceKey(current) === surfaceKey(s)) {
      close()
      return
    }
    switching = true
    try {
      foldIfNoRoom()
      teardown()
      current = s
      if (s.kind === 'plugin') {
        opts.openPlugin(s.card, { host: paneBody, onClosed: hostedSelfClosed })
      } else if (s.kind === 'vnc') {
        paneBody.replaceChildren()
        paneBody.appendChild(opts.vncSheet.root)
        opts.vncSheet.open(s.device)
      } else if (s.kind === 'artifact') {
        paneBody.replaceChildren()
        paneBody.appendChild(opts.artifactSheet.root)
        opts.artifactSheet.open(s.name, { hosted: true })
      } else {
        paneBody.replaceChildren()
        paneBody.appendChild(opts.settingsPage.root)
        opts.settingsPage.root.classList.add('pane-hosted-page')
        opts.settingsPage.open()
      }
      // The stored width may predate the viewport (pane closed across a
      // resize): size the pane before it shows.
      applyWidth()
      paneRoot.classList.add('open')
      setPaneOpen(true)
      syncRows()
    } finally {
      switching = false
    }
  }

  // Gate width = nav + minimal chat, derived so the two cannot drift.
  const wide = window.matchMedia(`(min-width: ${NAV_W + CHAT_MIN}px)`)
  const fine = window.matchMedia('(pointer: fine)')
  let enabled = wide.matches && fine.matches

  const activate = () => {
    chatRoot.classList.add('desktop-shell')
    setPopupBoundary(opts.mainEl)
    applyWidth()
    opts.onModeChange?.(true)
  }

  const onGateChange = () => {
    const next = wide.matches && fine.matches
    if (next === enabled) return
    enabled = next
    if (next) {
      activate()
      return
    }
    closing = true
    try {
      if (current?.kind === 'vnc') {
        // Breakpoint crossing is not user close intent: the VNC session
        // survives as the mobile sheet. Every other surface dies here.
        chatRoot.appendChild(opts.vncSheet.root)
      } else if (current) {
        teardown()
      } else {
        paneBody.replaceChildren()
      }
    } finally {
      closing = false
    }
    chatRoot.classList.remove('desktop-shell')
    setPopupBoundary(null)
    // The mobile overlay has no rail form: re-entry starts expanded and the
    // fold fallback re-decides on the next pane open.
    setNavCollapsed(false)
    navPinned = false
    paneRoot.classList.remove('open')
    setPaneOpen(false)
    // A drag in flight dies with the pane: its release would land on the
    // hidden grip and persist the width clamped against the narrow viewport
    // the crossing implies (down to the dynamic floor).
    dragging = false
    grip.classList.remove('on')
    current = null
    syncRows()
    opts.onModeChange?.(false)
  }
  wide.addEventListener('change', onGateChange)
  fine.addEventListener('change', onGateChange)

  const onResize = () => {
    if (!enabled || !current) return
    foldIfNoRoom()
    applyWidth()
  }
  window.addEventListener('resize', onResize)

  grip.addEventListener('pointerdown', (e) => {
    e.preventDefault()
    // jsdom has no pointer capture — optional chain keeps tests running.
    grip.setPointerCapture?.(e.pointerId)
    grip.classList.add('on')
    dragging = true
    dragStartX = e.clientX
    // Anchor on what is on screen: with the nav re-expanded in a tight
    // viewport the applied width sits under the preferred one, and a drag
    // anchored at the preferred value would not move until it caught up.
    dragStartW = appliedWidth()
  })
  grip.addEventListener('pointermove', (e) => {
    if (!dragging) return
    // Cap at or under the floor: every dx clamps to the same width, so the
    // pane cannot follow. Skipping here rather than only on the release keeps
    // the in-memory preference too — a write guard alone would leave the cap
    // as this session's width and show it once the window grows, no reload
    // needed.
    if (window.innerWidth - navW() - CHAT_MIN <= PANE_MIN) return
    paneW = clampPaneWidth(dragStartW + (dragStartX - e.clientX), window.innerWidth, navW())
    applyWidth()
  })
  grip.addEventListener('pointerup', () => {
    if (!dragging) return
    dragging = false
    grip.classList.remove('on')
    localStorage.setItem(PANE_WIDTH_KEY, String(Math.round(paneW)))
  })

  if (enabled) activate()

  return {
    paneRoot,
    active: () => enabled,
    openSurface,
    close,
    current: () => current,
    hostedSelfClosed,
    syncRows,
    toggleNav,
    destroy: () => {
      wide.removeEventListener('change', onGateChange)
      fine.removeEventListener('change', onGateChange)
      window.removeEventListener('resize', onResize)
      document.removeEventListener('gb-docked-sync', onDockedSync)
      setPopupBoundary(null)
    },
  }
}
