import type { ArtifactListItem, SessionListItem } from './types'
import type { RemoteDevice } from './vnc'
import type { PluginCard } from './plugin_host'
import { bindLongPress, isImeKeyEvent } from './utils'
import { createElement, createNode } from './dom'
import { createIconButton } from './buttons'
import { renderIcon, type IconName } from './icons'
import { t, type StaticKey } from './i18n'

export interface SidebarHandles {
  root: HTMLElement
  overlay: HTMLElement
  open: () => void
  close: () => void
  closeImmediate: () => void
  toggle: () => void
  setStreaming: (s: boolean) => void
  setSessions: (sessions: SessionListItem[], currentID: string) => void
  onSessionClick: (handler: (id: string) => void) => void
  onNewSession: (handler: () => void) => void
  onRename: (handler: (id: string, title: string) => void) => void
  setArtifacts: (items: ArtifactListItem[]) => void
  onArtifactClick: (handler: (name: string) => void) => void
  onClearArtifacts: (handler: () => void) => void
  onRefreshArtifacts: (handler: () => void) => void
  setArtifactsRefreshing: (v: boolean) => void
  setRemoteDevices: (devices: RemoteDevice[]) => void
  onDeviceClick: (handler: (device: RemoteDevice) => void) => void
  setPlugins: (cards: PluginCard[]) => void
  onPluginClick: (handler: (card: PluginCard) => void) => void
  setPluginUpdates: (names: string[]) => void
  onPluginUpdatesClick: (handler: () => void) => void
  onOpenSettings: (handler: () => void) => void
  onOpen: (handler: () => void) => void
  setDesktop: (on: boolean) => void
  // The nav's expansion paths (header hamburger, gate exit) must take the
  // push panel down with them — the panel only exists in the collapsed rail.
  closeRailPanel: () => void
}

function formatRelativeTime(unixMs: number): string {
  const diffMs = Date.now() - unixMs
  if (diffMs < 0) return 'now'
  const sec = Math.floor(diffMs / 1000)
  if (sec < 60) return sec + 's'
  const min = Math.floor(sec / 60)
  if (min < 60) return min + 'm'
  const hr = Math.floor(min / 60)
  if (hr < 24) return hr + 'h'
  const day = Math.floor(hr / 24)
  if (day < 30) return day + 'd'
  const mon = Math.floor(day / 30)
  if (mon < 12) return mon + 'mo'
  return Math.floor(mon / 12) + 'y'
}

// Builtin games render as a persistent group above Artifacts: they launch the
// embedded game pages, so their availability has nothing to do with the
// artifacts directory listing.
// Sidebar icon is the board's red general piece scaled 0.5 (24 viewBox vs
// the 48 cell): same radii, stroke widths and text baseline ratios as the
// piece drawn in games/chess.html renderBoard.
const XHQ_PIECE = `<svg viewBox="0 0 24 24" width="16" height="16" aria-hidden="true"><circle cx="12" cy="12" r="10.5" fill="#D54F4F" stroke="#A03030" stroke-width="0.75"/><circle cx="12" cy="12" r="8.75" fill="none" stroke="#FFFFFF" stroke-width="0.5" opacity="0.3"/><text x="12" y="15.5" text-anchor="middle" font-size="10.5" font-weight="700" fill="#FFF5F2" font-family='"Kaiti SC","STKaiti","KaiTi",serif'>帅</text></svg>`

export const BUILTIN_GAMES = [{ id: 'chess', label: 'Chinese Chess', icon: XHQ_PIECE }] as const

type RailSec = 'games' | 'desktop' | 'plugins' | 'artifacts'

// Rail shortcut glyphs, verbatim from the approved demo
// (wui-rail-expansion-demo.html, mode B). Custom paths stay out of the
// icons.ts union — four single-use glyphs would grow the shared set for one
// caller (XHQ_PIECE precedent). innerHTML on the buttons is safe ONLY
// because these are compile-time constants, same rule as BUILTIN_GAMES: any
// future icon sourced from config/network/plugin input must be sanitized
// first.
const railGlyph = (paths: string): string =>
  `<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${paths}</svg>`
const RAIL_GAMES_ICON = railGlyph(
  '<path d="M6 12h4M8 10v4"/><path d="M15 11h.01M17.5 13h.01"/><path d="M17.3 5H6.7a4.7 4.7 0 0 0-4.65 5.4l.9 5.6A2.9 2.9 0 0 0 7.7 17l1.3-2h6l1.3 2a2.9 2.9 0 0 0 4.75-1l.9-5.6A4.7 4.7 0 0 0 17.3 5Z"/>',
)
const RAIL_DESKTOP_ICON = railGlyph('<rect x="3" y="4" width="18" height="13" rx="2"/><path d="M8 21h8M12 17v4"/>')
const RAIL_PLUGINS_ICON = railGlyph(
  '<path d="M10 3v3M14 3v3"/><path d="M8 6h8a1 1 0 0 1 1 1v3h1a2 2 0 1 1 0 4h-1v4a1 1 0 0 1-1 1h-2v-2a1.5 1.5 0 0 0-3 0v2H9a1 1 0 0 1-1-1v-4H7a2 2 0 1 1 0-4h1V7a1 1 0 0 1 1-1Z"/>',
)
const RAIL_ARTIFACTS_ICON = railGlyph(
  '<path d="m12 3 8.5 4.5L12 12 3.5 7.5 12 3Z"/><path d="m3.5 12.5 8.5 4.5 8.5-4.5"/><path d="m3.5 17 8.5 4.5L20.5 17"/>',
)

// Extension-based file icon for artifact rows and document chips.
export const artifactIconFor = (name: string): IconName => {
  if (/\.(mp4|mov|webm)$/.test(name)) return 'film'
  if (/\.(png|jpe?g|gif|webp)$/.test(name)) return 'image'
  if (/\.(apk|zip|gz)$/.test(name)) return 'box'
  if (/\.html?$/.test(name)) return 'globe'
  return 'file'
}

export function createSidebar(opts: { mainContent: HTMLElement }): SidebarHandles {
  const { mainContent } = opts

  // Same anchor helper as settings.ts: build with t() so the pinned locale
  // is right on first paint, data-i18n so a later switch rewrites in place.
  const L = <K extends StaticKey>(k: K, extra: Record<string, string> = {}) => ({
    text: t(k),
    attrs: { 'data-i18n': k, ...extra },
  })

  const root = createNode('div', {
    className:
      'sidebar-safe-top fixed top-0 left-0 h-full w-72 z-50 glass-solid border-r border-hairline transition-[transform,width] duration-300 ease-out',
    style: { transform: 'translateX(-100%)' },
    attrs: { 'data-sidebar': '' },
  })

  const listContainer = createNode('div', {
    className: 'sidebar-list-height px-2 overflow-y-auto',
  })
  // "Sessions" header row: a pinned 44px band (h-11, one bar standard with
  // the borderless chat header) that the list scrolls under. It used to ride
  // inside the scrolling list with pt-4 — stacked on the list container's own
  // pt-4 that doubled the 16px padding and pushed the ink far below the chat
  // header's centerline (worse on phones, where the safe-area inset stacks on
  // top too). The new-session action lives at its right end — the floating
  // FAB used to sit here and covered list rows on long session lists.
  const sessionsHeader = createNode('div', {
    className: 'flex items-center justify-between pl-3 pr-2 h-11 shrink-0',
  })
  sessionsHeader.setAttribute('data-sessions-header', '')
  const sessionsTitle = createNode('span', {
    className: 'text-[11px] text-t3 font-medium',
    ...L('sidebarSessions'),
  })
  const newSessionBtn = createIconButton({
    icon: 'plus',
    label: t('sidebarNewSession'),
    variant: 'ghost',
    size: 'sm',
    iconSize: 16,
  })
  newSessionBtn.setAttribute('data-new-session', '')
  sessionsHeader.append(sessionsTitle, newSessionBtn)
  root.append(sessionsHeader, listContainer)
  const sessionsList = createElement('div', '')
  listContainer.appendChild(sessionsList)
  const gamesSection = createElement('div', 'sidebar-games')
  const gamesHeader = createNode('div', {
    className: 'text-[11px] text-t3 px-3 pt-4 pb-1 font-medium',
    ...L('sidebarGames', { 'data-games-header': '' }),
  })
  const gamesList = createElement('div', '')
  for (const g of BUILTIN_GAMES) {
    const row = createElement(
      'div',
      'artifact-row flex items-center gap-2 px-3 py-2 rounded-lg cursor-pointer hover:bg-ink3/30 text-t2',
    )
    row.setAttribute('data-game-row', g.id)
    const iconSpan = createElement('span', 'text-[16px] shrink-0 leading-none flex items-center')
    // innerHTML is safe ONLY because BUILTIN_GAMES is a compile-time const —
    // startsWith('<svg') is a format fork, not sanitization. Any future icon
    // sourced from config/network/plugin input must be sanitized first.
    if (g.icon.startsWith('<svg')) iconSpan.innerHTML = g.icon
    else iconSpan.textContent = g.icon
    const nameSpan = createElement('span', 'text-[13px] block truncate')
    nameSpan.textContent = t('sidebarGameChess')
    nameSpan.setAttribute('data-i18n', 'sidebarGameChess')
    row.append(iconSpan, nameSpan)
    row.addEventListener('click', () => {
      handlers.artifactClick(g.id)
      closeImmediate()
    })
    gamesList.appendChild(row)
  }
  gamesSection.append(gamesHeader, gamesList)
  listContainer.appendChild(gamesSection)
  // Remote-desktop rows: one per configured VNC device. No health probing —
  // a dial-and-drop probe aborts the VNC handshake mid-way and TigerVNC
  // counts each one as a security failure, blacklisting the source after
  // five. Connection state belongs to the console sheet, not the list.
  const devicesSection = createElement('div', 'sidebar-devices')
  const devicesHeader = createNode('div', {
    className: 'text-[11px] text-t3 px-3 pt-4 pb-1 font-medium',
    ...L('sidebarRemoteDesktop', { 'data-devices-header': '' }),
  })
  const devicesList = createElement('div', '')
  devicesSection.append(devicesHeader, devicesList)
  listContainer.appendChild(devicesSection)
  // Plugin live cards: one row per plugin that provides transport channels
  // (e.g. the browser live view). Same opt-in rule as Desktops — no
  // channels, no section.
  const pluginsSection = createElement('div', 'sidebar-plugins relative')
  const pluginsHeader = createNode('div', {
    className: 'text-[11px] text-t3 px-3 pt-4 pb-1 font-medium',
    ...L('sidebarPlugins', { 'data-plugins-header': '' }),
  })
  const pluginsList = createElement('div', '')
  // The update badge sits beside the i18n-anchored header, not inside it:
  // retranslate rewrites an anchored node's textContent, which would wipe a
  // child. Absolute positioning keeps the header's pinned classes untouched.
  const pluginUpdatesBadge = createNode('span', {
    className: 'hidden absolute right-3 top-[15px] text-[11px] text-amber cursor-pointer select-none',
    attrs: { 'data-plugin-updates': '', title: t('sidebarPluginUpdates'), 'data-i18n-title': 'sidebarPluginUpdates' },
  })
  pluginUpdatesBadge.addEventListener('click', () => {
    handlers.pluginUpdatesClick()
  })
  pluginsSection.append(pluginUpdatesBadge, pluginsHeader, pluginsList)
  listContainer.appendChild(pluginsSection)
  // Artifacts lists the projectspace artifacts directory. Rows open the
  // artifact; the header trash button clears everything (two-tap confirm —
  // artifacts are regenerable by the agent, so bulk delete is recoverable).
  const artifactsSection = createElement('div', 'sidebar-artifacts')
  // Header row mirrors the Sessions header: title left, action button right.
  const artifactsHeader = createNode('div', {
    className: 'flex items-center justify-between pl-3 pr-2 pt-4 pb-1',
  })
  const artifactsTitle = createElement('span', 'text-[11px] text-t3 font-medium')
  // Product name — literal in every locale (exemption list in
  // i18n/locales/en.ts), so no anchor either: retranslate must never
  // rewrite it.
  artifactsTitle.textContent = 'Artifacts'
  const clearArtifactsBtn = createIconButton({
    icon: 'trash',
    label: t('sidebarClearArtifacts'),
    variant: 'ghost',
    size: 'auto',
    iconSize: 12,
    className: 'p-1.5 -m-1.5',
  })
  clearArtifactsBtn.setAttribute('data-clear-artifacts', '')
  const refreshArtifactsBtn = createIconButton({
    icon: 'refresh',
    label: t('sidebarRefreshArtifacts'),
    variant: 'ghost',
    size: 'auto',
    iconSize: 12,
    className: 'p-1.5 -m-1.5',
  })
  refreshArtifactsBtn.setAttribute('data-refresh-artifacts', '')
  refreshArtifactsBtn.addEventListener('click', () => {
    handlers.refreshArtifacts()
  })
  // Two-tap confirm, no dialog: first tap arms (red) and a 5s timer disarms;
  // a second tap inside the window executes the clear-all.
  let clearArmed = false
  let clearArmTimer: ReturnType<typeof setTimeout> | undefined
  clearArtifactsBtn.addEventListener('click', () => {
    if (!clearArmed) {
      clearArmed = true
      clearArtifactsBtn.setAttribute('aria-pressed', 'true')
      // Inline style, not a utility class: conflicting text-color utilities
      // resolve by stylesheet order (text-t2 would win), inline always wins.
      clearArtifactsBtn.style.color = '#f85149'
      clearArmTimer = setTimeout(() => {
        clearArmed = false
        clearArtifactsBtn.style.color = ''
        clearArtifactsBtn.setAttribute('aria-pressed', 'false')
      }, 5000)
      return
    }
    clearTimeout(clearArmTimer)
    clearArmed = false
    clearArtifactsBtn.style.color = ''
    clearArtifactsBtn.setAttribute('aria-pressed', 'false')
    fetch('/api/artifacts', { method: 'DELETE' })
      .catch(() => {})
      .finally(() => handlers.clearArtifacts())
  })
  // The two action buttons share a right-side group so the title keeps its
  // justify-between slot when a second button joins.
  const artifactsActions = createElement('div', 'flex items-center gap-0.5')
  artifactsActions.dataset.artifactsActions = ''
  artifactsActions.append(refreshArtifactsBtn, clearArtifactsBtn)
  artifactsHeader.append(artifactsTitle, artifactsActions)
  const artifactsList = createElement('div', '')
  artifactsSection.append(artifactsHeader, artifactsList)
  listContainer.appendChild(artifactsSection)


  // Settings gear occupies the sidebar's bottom-left slot (the old theme
  // toggle's home — theming moved into the Settings page). The 22px icon
  // sits centered in the 44px footer band .sidebar-list-height reserves:
  // (44 − 22) / 2 = 11.
  const settingsBtn = createIconButton({
    icon: 'settings',
    label: t('sidebarSettings'),
    variant: 'ghost',
    size: 'auto',
    iconSize: 22,
    className: 'absolute bottom-[11px] left-5',
  })
  settingsBtn.setAttribute('data-settings-btn', '')
  root.appendChild(settingsBtn)
  settingsBtn.addEventListener('click', () => {
    handlers.openSettings()
  })

  // Desktop rail (nav folded): four section shortcuts + the gear. Re-expanding
  // is the header hamburger's job (it is the nav's single toggle on desktop);
  // a second hamburger here put two on screen at once. The shortcuts stay
  // below the top band (mt-11, the sessions-header height) so the header
  // hamburger remains the only control in that band. The rail keeps its
  // positioning-context role — relative + h-full fill the 52px column (the
  // root is a static block on desktop, so flex-1 would not) — and the push
  // panel anchors to that same context.
  const rail = createElement('div', 'sidebar-mini relative h-full flex-col items-center gap-0.5')
  rail.setAttribute('data-sidebar-mini', '')
  // Classes mirror iconButtonRecipe's ghost variant: the glyphs are compile-
  // time constants outside the IconName union, so the factory cannot render
  // them (XHQ_PIECE precedent).
  const railShortcut = (glyph: string, label: string, sec: RailSec): HTMLButtonElement => {
    const btn = createNode('button', {
      className:
        'flex items-center justify-center transition-colors text-t2 hover:text-t1 p-2.5 rounded-lg',
      props: { type: 'button' },
      attrs: { 'aria-label': label, 'data-rail-sec': sec },
    })
    btn.innerHTML = glyph
    return btn
  }
  const railGamesBtn = railShortcut(RAIL_GAMES_ICON, t('sidebarGames'), 'games')
  const railDesktopBtn = railShortcut(RAIL_DESKTOP_ICON, t('sidebarRemoteDesktop'), 'desktop')
  const railPluginsBtn = railShortcut(RAIL_PLUGINS_ICON, t('sidebarPlugins'), 'plugins')
  // Product name — literal in every locale (exemption list in
  // i18n/locales/en.ts), like the expanded nav's artifacts header.
  const railArtifactsBtn = railShortcut(RAIL_ARTIFACTS_ICON, 'Artifacts', 'artifacts')
  railGamesBtn.classList.add('mt-11')
  const railSpacer = createElement('div', 'flex-1')
  // Hairline between the shortcuts and the gear; mb-11 clears the gear's
  // absolute bottom slot (the same 44px footer band as bottom-[11px]).
  const railSeparator = createNode('div', {
    className: 'w-6 h-px bg-hairline mt-2 mb-11 shrink-0',
    attrs: { 'data-rail-separator': '' },
  })
  const railSettings = createIconButton({
    icon: 'settings',
    label: t('sidebarSettings'),
    variant: 'ghost',
    size: 'auto',
    iconSize: 22,
    className: 'p-2 absolute bottom-[11px] left-1/2 -translate-x-1/2',
  })
  railSettings.addEventListener('click', () => {
    handlers.openSettings()
  })
  rail.append(
    railGamesBtn,
    railDesktopBtn,
    railPluginsBtn,
    railArtifactsBtn,
    railSpacer,
    railSeparator,
    railSettings,
  )
  root.appendChild(rail)

  // B-push panel: hosts ONE nav section beside the rail. The panel is a rail
  // child, so the sidebar-mini CSS gate hides it everywhere the rail is
  // hidden; opening only widens the collapsed root (rail-panel-open, 52+320)
  // and the root's overflow:hidden turns the width transition into a push —
  // the panel occupies the widened column, never floats over the chat. No
  // head title: the hosted section carries its own header row (and for
  // artifacts its refresh/clear actions) — a second title would duplicate it.
  const railPanel = createNode('div', {
    className: 'absolute left-[52px] top-0 bottom-0 w-[320px] glass-solid flex-col',
    attrs: { 'data-rail-panel': '' },
  })
  const railPanelHead = createElement('div', 'flex items-center justify-end px-2 pt-2 shrink-0')
  const railPanelCloseBtn = createIconButton({
    icon: 'x',
    label: t('railPanelClose'),
    variant: 'ghost',
    size: 'auto',
    iconSize: 16,
    className: 'p-1.5',
  })
  railPanelCloseBtn.setAttribute('data-rail-panel-close', '')
  const railPanelBody = createNode('div', {
    className: 'flex-1 min-h-0 overflow-y-auto px-2 pb-2',
    attrs: { 'data-rail-panel-body': '' },
  })
  railPanelHead.appendChild(railPanelCloseBtn)
  railPanel.append(railPanelHead, railPanelBody)
  rail.appendChild(railPanel)

  // The section nodes themselves are the panel's content: hosting re-parents
  // them out of listContainer and back, so the set* renderers and their row
  // listeners keep working wherever they live. The nextSibling snapshots pin
  // the original list order — only one section is ever out at a time, so
  // each snapshot's neighbours stay in place for insertBefore.
  const railSectionOf: Record<RailSec, HTMLElement> = {
    games: gamesSection,
    desktop: devicesSection,
    plugins: pluginsSection,
    artifacts: artifactsSection,
  }
  const railBtnOf: Record<RailSec, HTMLButtonElement> = {
    games: railGamesBtn,
    desktop: railDesktopBtn,
    plugins: railPluginsBtn,
    artifacts: railArtifactsBtn,
  }
  const railSectionNext = new Map<HTMLElement, Node | null>(
    Object.values(railSectionOf).map((el) => [el, el.nextSibling]) as Array<[HTMLElement, Node | null]>,
  )
  let railOpen: RailSec | null = null
  // Last-known emptiness drives a section's hidden class on the way home.
  // While hosted, the panel keeps the section visible even when empty (its
  // header is the honest empty state), so the set* toggles stand down — and
  // unhosting re-applies the fresh flag, covering refreshes that landed
  // mid-host.
  let devicesEmpty = false
  let pluginsEmpty = false

  const unhostRailSection = (sec: RailSec) => {
    const el = railSectionOf[sec]
    if (sec === 'desktop') el.classList.toggle('hidden', devicesEmpty)
    else if (sec === 'plugins') el.classList.toggle('hidden', pluginsEmpty)
    listContainer.insertBefore(el, railSectionNext.get(el) ?? null)
  }

  const closeRailPanel = () => {
    if (railOpen === null) return
    unhostRailSection(railOpen)
    railOpen = null
    railPanel.classList.remove('open')
    root.classList.remove('rail-panel-open')
    for (const btn of Object.values(railBtnOf)) btn.classList.remove('docked')
  }

  const openRailPanel = (sec: RailSec) => {
    if (railOpen === sec) {
      closeRailPanel()
      return
    }
    if (railOpen !== null) unhostRailSection(railOpen)
    railOpen = sec
    railSectionOf[sec].classList.remove('hidden')
    railPanelBody.appendChild(railSectionOf[sec])
    railPanel.classList.add('open')
    root.classList.add('rail-panel-open')
    for (const [id, btn] of Object.entries(railBtnOf)) {
      btn.classList.toggle('docked', id === sec)
    }
  }

  for (const [sec, btn] of Object.entries(railBtnOf)) {
    btn.addEventListener('click', () => openRailPanel(sec as RailSec))
  }
  railPanelCloseBtn.addEventListener('click', closeRailPanel)

  // Escape closes the panel; outside clicks don't — B 模式面板是驻留面（见
  // 已批准 demo：外点关闭只属 A/C），浏览中被聊天区点走会打断驻留。The rail
  // only renders under .desktop-shell.nav-collapsed, so this listener is
  // unreachable on mobile — the mobile open/close paths stay untouched.
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape' && railOpen !== null) closeRailPanel()
  })

  const overlay = createNode('div', {
    className: 'fixed inset-0 z-40 bg-black/30 transition-opacity duration-300',
    style: { display: 'none' },
  })

  const handlers = {
    sessionClick: (_id: string) => {},
    newSession: () => {},
    rename: (_id: string, _title: string) => {},
    artifactClick: (_name: string) => {},
    clearArtifacts: () => {},
    refreshArtifacts: () => {},
    deviceClick: (_d: RemoteDevice) => {},
    pluginClick: (_card: PluginCard) => {},
    pluginUpdatesClick: () => {},
    openSettings: () => {},
    open: () => {},
  }

  let desktop = false

  const isOpen = () => root.style.transform === 'translateX(0px)'

  const openFn = () => {
    if (desktop) return
    root.style.transform = 'translateX(0px)'
    mainContent.style.transform = 'translateX(288px)'
    overlay.style.display = ''
    handlers.open()
  }
  const closeFn = () => {
    if (desktop) return
    root.style.transform = 'translateX(-100%)'
    mainContent.style.transform = 'translateX(0px)'
    overlay.style.display = 'none'
  }
  const closeImmediate = () => {
    if (desktop) return
    root.style.transition = 'none'
    mainContent.style.transition = 'none'
    closeFn()
    requestAnimationFrame(() => {
      root.style.transition = ''
      mainContent.style.transition = ''
    })
  }
  const toggleFn = () => {
    if (desktop) return
    if (isOpen()) closeFn()
    else openFn()
  }

  const setDesktop = (on: boolean) => {
    desktop = on
    if (on) {
      // CSS class can't beat inline styles: clear the overlay transforms the
      // mobile open/close path leaves behind.
      root.style.transform = ''
      mainContent.style.transform = ''
      overlay.style.display = 'none'
    } else {
      // Hosted sections must be home before the mobile nav can show the list
      // again — the panel has no mobile form.
      closeRailPanel()
      closeImmediate() // desktop=false already set → real close, restores the mobile closed state
    }
  }

  overlay.addEventListener('click', closeFn)

  // Busy state disables session switching: the backend rejects it anyway
  // (swapping sessions mid-query loses the running query's output), so
  // graying the controls keeps the UI honest about that.
  let busy = false
  const setStreaming = (s: boolean) => {
    busy = s
    newSessionBtn.classList.toggle('opacity-40', s)
    newSessionBtn.classList.toggle('pointer-events-none', s)
    for (const row of sessionsList.querySelectorAll('[data-session-row]')) {
      row.classList.toggle('opacity-40', s)
      row.classList.toggle('pointer-events-none', s)
    }
  }

  newSessionBtn.addEventListener('click', () => {
    if (busy) return
    handlers.newSession()
    closeImmediate()
  })

  const setSessions = (sessions: SessionListItem[], currentID: string) => {
    sessionsList.innerHTML = ''
    for (const s of sessions) {
      const isCurrent = s.id === currentID
      const row = createElement(
        'div',
        'flex items-center gap-2 px-3 py-2 rounded-lg cursor-pointer ' +
          (isCurrent
            ? 'bg-blue/15 border border-blue/20 text-blue font-medium'
            : 'hover:bg-ink3/30 text-t2'),
      )
      row.setAttribute('data-session-row', '')

      const titleSpan = createElement('span', 'text-[13px] truncate flex-1')
      titleSpan.textContent = s.title || t('untitledSession')

      const timeSpan = createElement('span', 'text-[10px] text-t3 shrink-0')
      timeSpan.textContent = formatRelativeTime(s.updatedAt)

      row.appendChild(titleSpan)
      row.appendChild(timeSpan)

      // Long-press rename. Touch-only: session rows have no mouse hover affordance.
      const rowLP = bindLongPress(row, () => startRename(row, titleSpan, s))
      row.addEventListener('click', () => {
        if (rowLP.consumeTrigger()) return
        handlers.sessionClick(s.id)
        closeImmediate()
      })

      sessionsList.appendChild(row)
    }
    // Row rebuild drops the busy classes — reapply so a rename-triggered
    // list refresh mid-query can't re-enable clickable-looking rows.
    if (busy) setStreaming(true)
  }

  const artifactRowClass =
    'artifact-row flex items-center gap-2 px-3 py-2 rounded-lg cursor-pointer hover:bg-ink3/30'

  const artifactFileRow = (a: ArtifactListItem, prefixLen: number, depth: number): HTMLElement => {
    const row = createElement('div', artifactRowClass + ' text-t2')
    // Full path, the name the pane opens by: the shell's docked-row
    // highlight keys on it exactly like data-plugin-row.
    row.setAttribute('data-artifact-row', a.name)
    if (depth > 0) row.style.paddingLeft = 26 + (depth - 1) * 18 + 'px'
    row.appendChild(
      renderIcon(artifactIconFor(a.name), { size: 14, className: 'shrink-0 text-t3' }),
    )
    const nameSpan = createElement('span', 'text-[13px] truncate flex-1')
    nameSpan.textContent = a.name.slice(prefixLen)
    const timeSpan = createElement('span', 'text-[10px] text-t3 shrink-0')
    timeSpan.textContent = formatRelativeTime(a.mtime)
    row.append(nameSpan, timeSpan)
    row.addEventListener('click', () => {
      handlers.artifactClick(a.name)
      closeImmediate()
    })
    return row
  }

  // Groups the flat newest-first listing into an in-place tree. A directory
  // row sits at its newest child's position (groups form at first occurrence,
  // so group[0] is always the group's newest item) and carries that child's
  // mtime. prefixLen skips the already-rendered path segments so items keep
  // their full names — clicks need the full path, display needs the rest.
  const renderArtifactTree = (
    items: ArtifactListItem[],
    prefixLen: number,
    depth: number,
    mount: HTMLElement,
  ) => {
    const groups = new Map<string, ArtifactListItem[]>()
    for (const a of items) {
      const slash = a.name.indexOf('/', prefixLen)
      const key = slash < 0 ? '' : a.name.slice(prefixLen, slash)
      const group = groups.get(key)
      if (group) group.push(a)
      else groups.set(key, [a])
    }
    for (const [dir, group] of groups) {
      if (!dir) {
        for (const a of group) mount.appendChild(artifactFileRow(a, prefixLen, depth))
        continue
      }
      const row = createElement('div', artifactRowClass + ' text-t1')
      row.setAttribute('data-artifact-dir', dir)
      if (depth > 0) row.style.paddingLeft = 26 + (depth - 1) * 18 + 'px'
      const chev = renderIcon('chevron-right', {
        size: 14,
        className: 'shrink-0 text-t3 transition-transform duration-200',
      })
      const nameSpan = createElement('span', 'text-[13px] truncate flex-1')
      nameSpan.textContent = dir + '/'
      const timeSpan = createElement('span', 'text-[10px] text-t3 shrink-0')
      timeSpan.textContent = formatRelativeTime(group[0].mtime)
      row.append(chev, nameSpan, timeSpan)
      // Expansion is DOM-local on purpose: setArtifacts rebuilds the whole
      // tree on every refetch, so persisted open-state would not survive it.
      // Instant toggle (no height animation) — no max-height cap to clip.
      const children = createElement('div', 'hidden')
      renderArtifactTree(group, prefixLen + dir.length + 1, depth + 1, children)
      row.addEventListener('click', () => {
        chev.classList.toggle('rotate-90')
        children.classList.toggle('hidden')
      })
      const wrap = createElement('div', '')
      wrap.append(row, children)
      mount.appendChild(wrap)
    }
  }

  const setArtifacts = (items: ArtifactListItem[]) => {
    artifactsList.innerHTML = ''
    if (items.length === 0) {
      // Anchored although rebuilt per call: the settings switch scans
      // document.body, so the live empty state swaps without a refetch.
      const empty = createNode('div', {
        className: 'px-3 py-2 text-[12px] text-t3',
        ...L('sidebarNoArtifacts'),
      })
      artifactsList.appendChild(empty)
      return
    }
    renderArtifactTree(items, 0, 0, artifactsList)
  }

  const setRemoteDevices = (devices: RemoteDevice[]) => {
    // No configured desktops = no section at all: the entry is opt-in and
    // an empty header above Artifacts would be pure noise. Hosted in the
    // rail panel the section stays visible instead — the panel owns
    // visibility there (see devicesEmpty).
    devicesEmpty = devices.length === 0
    if (railOpen !== 'desktop') devicesSection.classList.toggle('hidden', devicesEmpty)
    devicesList.innerHTML = ''
    for (const d of devices) {
      const row = createElement(
        'div',
        'flex items-center gap-2 px-3 py-2 rounded-lg cursor-pointer hover:bg-ink3/30 text-t2',
      )
      row.setAttribute('data-device-row', d.name)
      const nameSpan = createElement('span', 'text-[13px] truncate flex-1')
      nameSpan.textContent = d.name
      row.append(nameSpan)
      row.addEventListener('click', () => {
        handlers.deviceClick(d)
        closeImmediate()
      })
      devicesList.appendChild(row)
    }
  }

  const setPlugins = (cards: PluginCard[]) => {
    pluginsEmpty = cards.length === 0
    if (railOpen !== 'plugins') pluginsSection.classList.toggle('hidden', pluginsEmpty)
    pluginsList.innerHTML = ''
    for (const card of cards) {
      // Two states: online (service process wired, card opens) vs standby
      // (installed but its process has not registered yet — grayed out).
      const row = createElement(
        'div',
        card.running
          ? 'flex items-center gap-2 px-3 py-2 rounded-lg cursor-pointer hover:bg-ink3/30 text-t2'
          : 'flex items-center gap-2 px-3 py-2 rounded-lg text-t3 opacity-50',
      )
      row.setAttribute('data-plugin-row', card.name)
      if (!card.running) row.setAttribute('data-plugin-standby', '')
      // capitalize is visual only: the id stays the DOM text.
      const nameSpan = createElement('span', 'text-[13px] truncate flex-1 capitalize')
      nameSpan.textContent = card.name
      row.append(nameSpan)
      if (card.running) {
        row.addEventListener('click', () => {
          handlers.pluginClick?.(card)
          closeImmediate()
        })
      }
      pluginsList.appendChild(row)
    }
  }

  // The update count lives on the header row — visible whatever the rows'
  // states, since the card to refresh may be closed (and its row long gone).
  const setPluginUpdates = (names: string[]) => {
    pluginUpdatesBadge.classList.toggle('hidden', names.length === 0)
    pluginUpdatesBadge.textContent = '⟳ ' + names.length
  }

  const startRename = (
    row: HTMLElement,
    titleSpan: HTMLElement,
    session: SessionListItem,
  ) => {
    const originalText = titleSpan.textContent || ''
    const input = createNode('input', {
      className:
        'text-[13px] flex-1 bg-ink2 border border-blue/30 rounded px-1 py-0.5 text-t1 outline-none',
      props: { type: 'text', value: originalText },
    })
    titleSpan.replaceWith(input)
    input.focus()
    input.select()

    const commit = () => {
      const newTitle = input.value.trim()
      if (newTitle && newTitle !== originalText) {
        titleSpan.textContent = newTitle
        handlers.rename(session.id, newTitle)
      } else {
        titleSpan.textContent = originalText
      }
      input.replaceWith(titleSpan)
    }

    input.addEventListener('blur', commit)
    input.addEventListener('keydown', (e) => {
      if (isImeKeyEvent(e)) return
      if (e.key === 'Enter') {
        e.preventDefault()
        commit()
      } else if (e.key === 'Escape') {
        titleSpan.textContent = originalText
        input.replaceWith(titleSpan)
      }
    })
  }

  return {
    root,
    overlay,
    open: openFn,
    close: closeFn,
    closeImmediate,
    toggle: toggleFn,
    setStreaming,
    setSessions,
    setArtifacts,
    setArtifactsRefreshing: (v: boolean) => {
      refreshArtifactsBtn.querySelector('svg')?.classList.toggle('spin', v)
    },
    setRemoteDevices,
    setPlugins,
    setPluginUpdates,
    onSessionClick: (handler) => {
      handlers.sessionClick = handler
    },
    onNewSession: (handler) => {
      handlers.newSession = handler
    },
    onRename: (handler) => {
      handlers.rename = handler
    },
    onArtifactClick: (handler) => {
      handlers.artifactClick = handler
    },
    onClearArtifacts: (handler) => {
      handlers.clearArtifacts = handler
    },
    onRefreshArtifacts: (handler) => {
      handlers.refreshArtifacts = handler
    },
    onDeviceClick: (handler) => {
      handlers.deviceClick = handler
    },
    onPluginClick: (handler) => {
      handlers.pluginClick = handler
    },
    onPluginUpdatesClick: (handler) => {
      handlers.pluginUpdatesClick = handler
    },
    onOpenSettings: (handler) => {
      handlers.openSettings = handler
    },
    onOpen: (handler) => {
      handlers.open = handler
    },
    setDesktop,
    closeRailPanel,
  }
}
