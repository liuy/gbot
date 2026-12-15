import type { ArtifactListItem, SessionListItem } from './types'
import type { RemoteDevice } from './vnc'
import type { PluginCard } from './plugin_host'
import { bindLongPress, isImeKeyEvent } from './utils'
import { BUILTIN_GAMES, GAME_TITLE_KEYS } from './games'

// Re-exports keep the old import surface (tests, rail-icons) stable.
export { BUILTIN_GAMES, GAME_TITLE_KEYS } from './games'
import { createElement, createNode } from './dom'
import { createIconButton } from './buttons'
import { renderIcon, type IconName } from './icons'
import { t, currentLocale, type StaticKey } from './i18n'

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
  // Esc layered close (chat.ts): true when a flyout was open and is now
  // closed, false when there was nothing to close.
}

// Compact relative-time unit suffixes per locale family, read at call time
// so callers keep the plain (unixMs) signature. en keeps the historical
// short units; zh/zh-TW use native unit chars. An unknown stem falls back
// to the en row (same rule as t()'s en fallback).
const REL_UNITS: Record<string, Record<string, string>> = {
  en: { now: 'now', s: 's', m: 'm', h: 'h', d: 'd', mo: 'mo', y: 'y' },
  zh: { now: '现在', s: '秒', m: '分', h: '小时', d: '天', mo: '个月', y: '年' },
  'zh-TW': { now: '現在', s: '秒', m: '分', h: '小時', d: '天', mo: '個月', y: '年' },
}

function formatRelativeTime(unixMs: number): string {
  const u = REL_UNITS[currentLocale()] ?? REL_UNITS.en
  const diffMs = Date.now() - unixMs
  if (diffMs < 0) return u.now
  const sec = Math.floor(diffMs / 1000)
  if (sec < 60) return sec + u.s
  const min = Math.floor(sec / 60)
  if (min < 60) return min + u.m
  const hr = Math.floor(min / 60)
  if (hr < 24) return hr + u.h
  const day = Math.floor(hr / 24)
  if (day < 30) return day + u.d
  const mon = Math.floor(day / 30)
  if (mon < 12) return mon + u.mo
  return Math.floor(mon / 12) + u.y
}

// Builtin games render as a persistent group above Artifacts: they launch the
// embedded game pages, so their availability has nothing to do with the
// artifacts directory listing.
// Sidebar icon is the board's red general piece scaled 0.5 (24 viewBox vs
// the 48 cell): same radii, stroke widths and text baseline ratios as the
// piece drawn in games/chess.html renderBoard.

type RailSec = 'sessions' | 'games' | 'desktop' | 'plugins' | 'artifacts'

// Rail shortcut glyphs, verbatim from the approved demo
// (wui-rail-expansion-demo.html, mode B). Custom paths stay out of the
// icons.ts union — four single-use glyphs would grow the shared set for one
// caller (XHQ_PIECE precedent). innerHTML on the buttons is safe ONLY
// because these are compile-time constants, same rule as BUILTIN_GAMES: any
// future icon sourced from config/network/plugin input must be sanitized
// first.
// Glyph paths shared by the rail shortcuts (20px) and the nav section
// headers (12px, sitting beside the title text). Compile-time constants —
// innerHTML is safe ONLY for these (BUILTIN_GAMES rule).
const GAMES_PATHS =
  '<path d="M6 12h4M8 10v4"/><path d="M15 11h.01M17.5 13h.01"/><path d="M17.3 5H6.7a4.7 4.7 0 0 0-4.65 5.4l.9 5.6A2.9 2.9 0 0 0 7.7 17l1.3-2h6l1.3 2a2.9 2.9 0 0 0 4.75-1l.9-5.6A4.7 4.7 0 0 0 17.3 5Z"/>'
const DESKTOP_PATHS = '<rect x="3" y="4" width="18" height="13" rx="2"/><path d="M8 21h8M12 17v4"/>'
const PLUGINS_PATHS =
  '<path d="M10 3v3M14 3v3"/><path d="M8 6h8a1 1 0 0 1 1 1v3h1a2 2 0 1 1 0 4h-1v4a1 1 0 0 1-1 1h-2v-2a1.5 1.5 0 0 0-3 0v2H9a1 1 0 0 1-1-1v-4H7a2 2 0 1 1 0-4h1V7a1 1 0 0 1 1-1Z"/>'
const ARTIFACTS_PATHS =
  '<path d="m12 3 8.5 4.5L12 12 3.5 7.5 12 3Z"/><path d="m3.5 12.5 8.5 4.5 8.5-4.5"/><path d="m3.5 17 8.5 4.5L20.5 17"/>'
const SESSIONS_PATHS = '<path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2Z"/>'
const glyphSvg = (paths: string, size: number, viewBox = '0 0 24 24', sw = 1.7): string =>
  `<svg viewBox="${viewBox}" width="${size}" height="${size}" fill="none" stroke="currentColor" stroke-width="${sw}" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${paths}</svg>`
const railGlyph = (paths: string, viewBox?: string, sw?: number): string =>
  glyphSvg(paths, 22, viewBox, sw)
const headerGlyph = (paths: string, viewBox?: string, sw?: number): string =>
  glyphSvg(paths, 12, viewBox, sw)
const RAIL_GAMES_ICON = railGlyph(GAMES_PATHS)
const RAIL_DESKTOP_ICON = railGlyph(DESKTOP_PATHS)
// The plug glyph's ink only spans ~14×15 of the 24-box (vs ~75%+ for the
// other three), so at the same 22px it reads visibly smaller — a partially
// tightened viewBox (full tighten overshot: "slightly too big") evens out
// the optical weight. The tighter box also magnifies the stroke, so the
// width scales down by the same ratio to keep the rendered weight equal
// (scale 22/19.5 ≈ 1.13, stroke 1.7 × 19.5/24 ≈ 1.38).
const PLUGINS_VIEWBOX = '3 1 18 19.5'
const PLUGINS_STROKE = (1.7 * 19.5) / 24
const RAIL_PLUGINS_ICON = railGlyph(PLUGINS_PATHS, PLUGINS_VIEWBOX, PLUGINS_STROKE)
const RAIL_ARTIFACTS_ICON = railGlyph(ARTIFACTS_PATHS)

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
      'sidebar-safe-top fixed top-0 left-0 h-full w-72 z-50 glass-solid border-r border-hairline transition-transform duration-300 ease-out',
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
  // Programmatic focus target for the chat column's skip link (chat.ts):
  // -1 keeps it off the Tab order (the link, not the header, is the entry).
  sessionsHeader.setAttribute('tabindex', '-1')
  const sessionsTitle = createNode('span', {
    className: 'flex items-center gap-1.5 text-[11px] text-t3 font-medium',
  })
  sessionsTitle.innerHTML = headerGlyph(SESSIONS_PATHS)
  const sessionsTitleText = createNode('span', { ...L('sidebarSessions') })
  sessionsTitle.appendChild(sessionsTitleText)
  const newSessionBtn = createIconButton({
    icon: 'plus',
    label: t('sidebarNewSession'),
    labelKey: 'sidebarNewSession',
    variant: 'ghost',
    size: 'sm',
    // 14px = the one header-scale action icon size (L5): matches the
    // text-[11px] header band and the flyout's ＋.
    iconSize: 14,
  })
  newSessionBtn.setAttribute('data-new-session', '')
  sessionsHeader.append(sessionsTitle, newSessionBtn)
  root.append(sessionsHeader, listContainer)
  const sessionsList = createElement('div', '')
  listContainer.appendChild(sessionsList)
  const gamesSection = createElement('div', 'sidebar-games')
  const gamesHeader = createNode('div', {
    className: 'flex items-center gap-1.5 text-[11px] text-t3 pl-1 pr-3 pt-4 pb-1 font-medium',
  })
  gamesHeader.innerHTML = headerGlyph(GAMES_PATHS)
  gamesHeader.appendChild(
    createNode('span', { ...L('sidebarGames', { 'data-games-header': '' }) }),
  )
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
    // Same map the artifact sheet title derives from — one source of truth
    // per game id (a second entry cannot inherit chess's name).
    nameSpan.textContent = t(GAME_TITLE_KEYS[g.id])
    nameSpan.setAttribute('data-i18n', GAME_TITLE_KEYS[g.id])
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
    className: 'flex items-center gap-1.5 text-[11px] text-t3 pl-1 pr-3 pt-4 pb-1 font-medium',
  })
  devicesHeader.innerHTML = headerGlyph(DESKTOP_PATHS)
  devicesHeader.appendChild(
    createNode('span', { ...L('sidebarRemoteDesktop', { 'data-devices-header': '' }) }),
  )
  const devicesList = createElement('div', '')
  devicesSection.append(devicesHeader, devicesList)
  listContainer.appendChild(devicesSection)
  // Plugin live cards: one row per plugin that provides transport channels
  // (e.g. the browser live view). Same opt-in rule as Desktops — no
  // channels, no section.
  const pluginsSection = createElement('div', 'sidebar-plugins relative')
  const pluginsHeader = createNode('div', {
    className: 'flex items-center gap-1.5 text-[11px] text-t3 pl-1 pr-3 pt-4 pb-1 font-medium',
  })
  pluginsHeader.innerHTML = headerGlyph(PLUGINS_PATHS, PLUGINS_VIEWBOX, PLUGINS_STROKE)
  pluginsHeader.appendChild(
    createNode('span', { ...L('sidebarPlugins', { 'data-plugins-header': '' }) }),
  )
  const pluginsList = createElement('div', '')
  // The update badge sits beside the i18n-anchored header, not inside it:
  // retranslate rewrites an anchored node's textContent, which would wipe a
  // child. Absolute positioning keeps the header's pinned classes untouched.
  // Visuals live in index.css (.plugin-updates-badge, L17): a blue number
  // pill — the class, not inline styles, so the light theme can flip the
  // pill text color off the #333 ink blue.
  const pluginUpdatesBadge = createNode('span', {
    className: 'hidden absolute right-3 top-[15px] plugin-updates-badge cursor-pointer select-none',
    attrs: { 'data-plugin-updates': '', role: 'img', title: t('sidebarPluginUpdates'), 'data-i18n-title': 'sidebarPluginUpdates' },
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
    className: 'flex items-center justify-between pl-1 pr-2 pt-4 pb-1',
  })
  // Product name — literal in every locale (exemption list in
  // i18n/locales/en.ts), so no anchor either: retranslate must never
  // rewrite it.
  const artifactsTitle = createElement('span', 'flex items-center gap-1.5 text-[11px] text-t3 font-medium')
  artifactsTitle.innerHTML = headerGlyph(ARTIFACTS_PATHS)
  const artifactsTitleText = createElement('span', '')
  artifactsTitleText.textContent = 'Artifacts'
  artifactsTitle.appendChild(artifactsTitleText)
  const clearArtifactsBtn = createIconButton({
    icon: 'trash',
    label: t('sidebarClearArtifacts'),
    labelKey: 'sidebarClearArtifacts',
    variant: 'ghost',
    size: 'auto',
    // 14px = the one header-scale action icon size (L5). p-3 -m-3: 14+24=38px
    // hit box (audit M19 floor 36px), footprint stays the glyph.
    iconSize: 14,
    className: 'p-3 -m-3',
  })
  clearArtifactsBtn.setAttribute('data-clear-artifacts', '')
  const refreshArtifactsBtn = createIconButton({
    icon: 'refresh',
    label: t('sidebarRefreshArtifacts'),
    labelKey: 'sidebarRefreshArtifacts',
    variant: 'ghost',
    size: 'auto',
    iconSize: 14,
    className: 'p-3 -m-3',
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
      clearArtifactsBtn.style.color = 'var(--color-danger)'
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
    labelKey: 'sidebarSettings',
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
  // root is a static block on desktop, so flex-1 would not).
  const rail = createElement('div', 'sidebar-mini relative h-full flex-col w-[52px] flex-none items-center gap-0.5')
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
  // Collapsed-rail sessions entry: hover flyout lists the sessions (switch
  // with one click) with a ＋ new-session row on top — the same section
  // paradigm as the other shortcuts, so a stray click never spawns a
  // session. The unified flyout wiring keys off data-rail-sec below.
  const railNewSessionBtn = railShortcut(railGlyph(SESSIONS_PATHS), t('sidebarSessions'), 'sessions')
  // mt-px centers the top slot on the 44px header band's centerline.
  railNewSessionBtn.classList.add('mt-px')
  const railGamesBtn = railShortcut(RAIL_GAMES_ICON, t('sidebarGames'), 'games')
  const railDesktopBtn = railShortcut(RAIL_DESKTOP_ICON, t('sidebarRemoteDesktop'), 'desktop')
  const railPluginsBtn = railShortcut(RAIL_PLUGINS_ICON, t('sidebarPlugins'), 'plugins')
  // Product name — literal in every locale (exemption list in
  // i18n/locales/en.ts), like the expanded nav's artifacts header.
  const railArtifactsBtn = railShortcut(RAIL_ARTIFACTS_ICON, 'Artifacts', 'artifacts')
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
    labelKey: 'sidebarSettings',
    variant: 'ghost',
    size: 'auto',
    iconSize: 22,
    className: 'p-2 absolute bottom-[11px] left-1/2 -translate-x-1/2',
  })
  railSettings.addEventListener('click', () => {
    handlers.openSettings()
  })
  rail.append(
    railNewSessionBtn,
    railGamesBtn,
    railDesktopBtn,
    railPluginsBtn,
    railArtifactsBtn,
    railSpacer,
    railSeparator,
    railSettings,
  )
  root.appendChild(rail)

  const railBtnOf: Record<RailSec, HTMLButtonElement> = {
    sessions: railNewSessionBtn,
    games: railGamesBtn,
    desktop: railDesktopBtn,
    plugins: railPluginsBtn,
    artifacts: railArtifactsBtn,
  }

  // Hover flyout for multi-item sections. Body-level element (appended to
  // document.body, like the overlay): the collapsed root is a 52px
  // overflow-hidden column and would clip the flyout. Geometry is fixed;
  // left/top are set per open against the trigger's rect. Surface styling
  // lives in index.css (.rail-flyout), theme vars only.
  const railFlyout = createNode('div', {
    className: 'rail-flyout',
    attrs: { 'data-rail-flyout': '', role: 'menu' },
  })
  document.body.appendChild(railFlyout)

  // Latest lists resolve the shortcut clicks: set* may have run long before
  // a click lands, and the rail must act on what the nav currently shows.
  let latestDevices: RemoteDevice[] = []
  let latestCards: PluginCard[] = []
  let latestArtifacts: ArtifactListItem[] = []

  const byMtimeDesc = (a: { name: string; mtime: number }, b: { name: string; mtime: number }) =>
    b.mtime - a.mtime || a.name.localeCompare(b.name)

  let latestSessions: SessionListItem[] = []
  let latestCurrentID = ''

  type RailFlyoutItem = { label: string; activate: () => void; cls?: string; disabled?: boolean }
  // Row source per section — the same arrays the nav renders, never
  // re-sorted. Exception: artifacts re-sorts mtime desc (name tie-break), the
  // same order the nav tree now renders — the flyout stays flat (full-path
  // labels, no folder rows). Plugins filters to running cards, matching the
  // nav's clickable rows (standby rows aren't clickable there either).
  const railFlyoutItems = (sec: RailSec): RailFlyoutItem[] => {
    switch (sec) {
      case 'sessions':
        // The ＋ lives in the flyout title row (see openRailFlyout), not as
        // a list row — the list is pure switching. disabled: busy mirrors
        // the nav (rows gray and stop answering while streaming).
        return latestSessions.map((s) => ({
          label: s.title || t('untitledSession'),
          activate: () => handlers.sessionClick(s.id),
          cls: s.id === latestCurrentID ? 'docked' : undefined,
          disabled: busy,
        }))
      case 'games':
        return BUILTIN_GAMES.map((g) => ({
          label: t(GAME_TITLE_KEYS[g.id]),
          activate: () => handlers.artifactClick(g.id),
        }))
      case 'desktop':
        return latestDevices.map((d) => ({ label: d.name, activate: () => handlers.deviceClick(d) }))
      case 'plugins':
        return latestCards
          .filter((c) => c.running)
          .map((c) => ({ label: c.name, activate: () => handlers.pluginClick(c) }))
      case 'artifacts':
        return [...latestArtifacts].sort(byMtimeDesc)
          .map((a) => ({
            label: a.name,
            activate: () => handlers.artifactClick(a.name),
          }))
    }
  }
  const railFlyoutTitle = (sec: RailSec): string => {
    switch (sec) {
      case 'sessions':
        return t('sidebarSessions')
      case 'games':
        return t('sidebarGames')
      case 'desktop':
        return t('sidebarRemoteDesktop')
      case 'plugins':
        return t('sidebarPlugins')
      case 'artifacts':
        return 'Artifacts'
    }
  }
  // Every section with entries uses the flyout — the single-item special
  // case (games) lost to uniformity in user review. Zero entries: the nav
  // hides empty sections, so the icon has nothing to list and stays a no-op.
  const railEntryCount = (sec: RailSec): number =>
    sec === 'games'
      ? BUILTIN_GAMES.length
      : sec === 'sessions'
        ? latestSessions.length + 1 // the title-row ＋ keeps the flyout alive even at zero sessions
        : railFlyoutItems(sec).length

  const HOVER_IN = 350
  const HOVER_OUT = 200
  let flyoutSec: RailSec | null = null
  let flyoutList: HTMLElement | null = null
  let hoverInTimer: ReturnType<typeof setTimeout> | undefined
  let hoverOutTimer: ReturnType<typeof setTimeout> | undefined
  // Live re-render for the open flyout (sessions arrive/update while it
  // sits open); other sections re-render through their own setters.
  const rerenderFlyout = () => {
    if (flyoutSec !== null && flyoutList) renderFlyoutRows(flyoutSec, flyoutList)
  }

  const closeRailFlyout = (): boolean => {
    if (flyoutSec === null) return false
    flyoutSec = null
    railFlyout.classList.remove('open')
    for (const btn of Object.values(railBtnOf)) btn.classList.remove('open')
    return true
  }

  const placeRailFlyout = (btn: HTMLButtonElement) => {
    const r = btn.getBoundingClientRect()
    railFlyout.style.left = r.right + 6 + 'px'
    // Clamp keeps long lists (artifacts) inside the viewport.
    const maxTop = window.innerHeight - railFlyout.offsetHeight - 12
    railFlyout.style.top = Math.max(10, Math.min(r.top - 6, maxTop)) + 'px'
  }

  const openRailFlyout = (sec: RailSec) => {
    // Demo semantics: opening cancels a pending grace close (hover-switching
    // between shortcuts must not inherit the old section's close timer), and
    // re-opening the open section is a no-op (the intent timer fires while
    // the user sits on the icon).
    clearTimeout(hoverOutTimer)
    if (flyoutSec === sec) return
    railFlyout.replaceChildren()
    const title = createElement('div', 'rail-flyout-title')
    title.textContent = railFlyoutTitle(sec)
    // The sessions flyout's ＋ sits in the title row (macOS sidebar idiom):
    // list = pure switching, ＋ = create. busy is guarded at click time.
    if (sec === 'sessions') {
      title.classList.add('flex', 'items-center', 'justify-between')
      const plus = createIconButton({
        icon: 'plus',
        label: t('sidebarNewSession'),
        labelKey: 'sidebarNewSession',
        variant: 'ghost',
        size: 'auto',
        iconSize: 14,
        // -m-1 offsets p-1.5 so the ＋ row reads full-width in the title.
        className: 'p-1.5 -m-1 rounded-lg cursor-pointer',
        onClick: (e) => {
          e.stopPropagation()
          if (busy) return
          closeRailFlyout()
          handlers.newSession()
        },
      })
      title.appendChild(plus)
    }
    const list = createNode('div', {
      className: 'rail-flyout-list',
      attrs: { 'data-rail-flyout-list': '' },
    })
    flyoutList = list
    renderFlyoutRows(sec, list)
    railFlyout.append(title, list)
    flyoutSec = sec
    railFlyout.classList.add('open')
    for (const [id, btn] of Object.entries(railBtnOf)) btn.classList.toggle('open', id === sec)
    placeRailFlyout(railBtnOf[sec])
    // Artifacts pull fresh on open (mirrors the phone drawer): rows render
    // from the cache above — no empty flash — and the fetch swaps them when
    // it lands (setArtifacts re-renders while flyoutSec still matches).
    if (sec === 'artifacts') handlers.refreshArtifacts()
  }

  const renderFlyoutRows = (sec: RailSec, list: HTMLElement) => {
    list.replaceChildren()
    for (const item of railFlyoutItems(sec)) {
      const row = createNode('button', {
        className: 'rail-flyout-item' + (item.cls ? ' ' + item.cls : ''),
        props: { type: 'button' },
        attrs: { role: 'menuitem' },
        text: item.label,
      }) as HTMLButtonElement
      if (item.disabled) {
        row.disabled = true
        row.classList.add('opacity-40', 'pointer-events-none')
      }
      row.addEventListener('click', () => {
        closeRailFlyout()
        item.activate()
      })
      list.appendChild(row)
    }
  }


  for (const [sec, btn] of Object.entries(railBtnOf)) {
    const id = sec as RailSec
    btn.addEventListener('mouseenter', () => {
      // A zero-entry section opens no flyout, so crossing it must NOT cancel
      // a grace timer counting down for a flyout already open — otherwise
      // that flyout strands until Esc/outside.
      if (railEntryCount(id) === 0) return
      clearTimeout(hoverOutTimer)
      clearTimeout(hoverInTimer)
      hoverInTimer = setTimeout(() => openRailFlyout(id), HOVER_IN)
    })
    btn.addEventListener('mouseleave', () => {
      clearTimeout(hoverInTimer)
      if (flyoutSec !== null) hoverOutTimer = setTimeout(closeRailFlyout, HOVER_OUT)
    })
    btn.addEventListener('click', () => {
      if (railEntryCount(id) === 0) return
      if (flyoutSec === id) {
        closeRailFlyout()
        return
      }
      clearTimeout(hoverInTimer)
      openRailFlyout(id)
    })
  }
  // Crossing onto the flyout keeps it open; leaving restarts the grace timer.
  railFlyout.addEventListener('mouseenter', () => clearTimeout(hoverOutTimer))
  railFlyout.addEventListener('mouseleave', () => {
    if (flyoutSec !== null) hoverOutTimer = setTimeout(closeRailFlyout, HOVER_OUT)
  })
  // Outside clicks dismiss; clicks on the shortcut buttons stay (they own
  // the toggle). The rail only renders under .desktop-shell.nav-collapsed,
  // so these document listeners are unreachable on mobile — the mobile
  // open/close paths stay untouched.
  document.addEventListener('click', (e) => {
    if (flyoutSec === null) return
    if (railFlyout.contains(e.target as Node)) return
    if (e.target instanceof Element && e.target.closest('[data-rail-sec]')) return
    closeRailFlyout()
  })
  document.addEventListener('keydown', (e) => {
    // Consume the press when this listener is the one that closed the
    // flyout: chat.ts's layered chain sits on the same node (document) and
    // would otherwise see an already-empty flyout, fall through, and close
    // the settings page in the same press. isConnected: a torn-down sidebar
    // (detached root, leaked listener) must not consume the press meant for
    // the live UI.
    if (e.key === 'Escape' && closeRailFlyout() && railFlyout.isConnected)
      e.stopImmediatePropagation()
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
    // The rail's sessions flyout renders the busy guard at render time —
    // re-render so an open flyout flips to disabled rows live.
    rerenderFlyout()
  }

  newSessionBtn.addEventListener('click', () => {
    if (busy) return
    handlers.newSession()
    closeImmediate()
  })

  const setSessions = (sessions: SessionListItem[], currentID: string) => {
    latestSessions = sessions
    latestCurrentID = currentID
    // An open sessions flyout re-renders live (switch highlight, new rows).
    if (flyoutSec === 'sessions') {
      rerenderFlyout()
      // A growing list can push the open flyout past the viewport bottom.
      placeRailFlyout(railBtnOf.sessions)
    }
    sessionsList.innerHTML = ''
    for (const s of sessions) {
      const isCurrent = s.id === currentID
      const row = createElement(
        'div',
        'flex items-center gap-2 px-3 py-2 rounded-lg cursor-pointer ' +
          (isCurrent
            // Current session rides the same .docked selection language as
            // every other selected row (left 2px blue bar + t1) — R9 ruling.
            ? 'docked'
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
      renderIcon(artifactIconFor(a.name), { size: 16, className: 'shrink-0 text-t3' }),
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

  // Tree order is strictly mtime desc at every level: a normalize pass gives
  // each directory mtime = max of its children, then the whole level (files
  // and folders mixed) sorts by mtime with a name tie-break — a folder row
  // sits at its newest child's time position and its children render in
  // place, sorted the same way recursively. Structure mirrors the approved
  // demo (ui-artifacts-drill-demo.html norm/addRows). prefixLen skips the
  // already-rendered path segments so items keep their full names — clicks
  // need the full path, display needs the rest.
  type ArtifactNode =
    | { file: ArtifactListItem; name: string; mtime: number }
    | { dir: string; name: string; mtime: number; kids: ArtifactNode[] }


  const normalizeLevel = (items: ArtifactListItem[], prefixLen: number): ArtifactNode[] => {
    const nodes: ArtifactNode[] = []
    const dirs = new Map<string, ArtifactListItem[]>()
    for (const a of items) {
      const slash = a.name.indexOf('/', prefixLen)
      if (slash < 0) {
        nodes.push({ file: a, name: a.name.slice(prefixLen), mtime: a.mtime })
      } else {
        const dir = a.name.slice(prefixLen, slash)
        const group = dirs.get(dir)
        if (group) group.push(a)
        else dirs.set(dir, [a])
      }
    }
    for (const [dir, group] of dirs) {
      const kids = normalizeLevel(group, prefixLen + dir.length + 1)
      nodes.push({ dir, name: dir, mtime: Math.max(...kids.map((k) => k.mtime)), kids })
    }
    return nodes.sort(byMtimeDesc)
  }

  const renderArtifactTree = (
    nodes: ArtifactNode[],
    prefixLen: number,
    depth: number,
    mount: HTMLElement,
  ) => {
    for (const node of nodes) {
      if ('file' in node) {
        mount.appendChild(artifactFileRow(node.file, prefixLen, depth))
        continue
      }
      const row = createElement('div', artifactRowClass + ' text-t1')
      row.setAttribute('data-artifact-dir', node.dir)
      if (depth > 0) row.style.paddingLeft = 26 + (depth - 1) * 18 + 'px'
      // Row anatomy: folder icon leads (aligned with file icons), THEN the
      // chevron — icon → chevron → name. The chevron rotates 90° while
      // expanded.
      const folderIcon = renderIcon('folder', { size: 16, className: 'shrink-0 text-t3' })
      const chev = renderIcon('chevron-right', {
        size: 14,
        className: 'shrink-0 text-t3 transition-transform duration-200',
      })
      const nameSpan = createElement('span', 'text-[13px] truncate flex-1')
      nameSpan.textContent = node.dir + '/'
      const timeSpan = createElement('span', 'text-[10px] text-t3 shrink-0')
      timeSpan.textContent = formatRelativeTime(node.mtime)
      row.append(folderIcon, chev, nameSpan, timeSpan)
      // Expansion is DOM-local on purpose: setArtifacts rebuilds the whole
      // tree on every refetch, so persisted open-state would not survive it.
      // Instant toggle (no height animation) — no max-height cap to clip.
      const children = createElement('div', 'hidden')
      renderArtifactTree(node.kids, prefixLen + node.dir.length + 1, depth + 1, children)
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
    latestArtifacts = items
    artifactsList.innerHTML = ''
    if (items.length === 0) {
      // Anchored although rebuilt per call: the settings switch scans
      // document.body, so the live empty state swaps without a refetch.
      const empty = createNode('div', {
        className: 'px-3 py-2 text-[12px] text-t3',
        ...L('sidebarNoArtifacts'),
      })
      artifactsList.appendChild(empty)
    } else {
      renderArtifactTree(normalizeLevel(items, 0), 0, 0, artifactsList)
    }
    // An open rail artifacts flyout swaps rows in place — the fresh-on-open
    // pull lands here; re-place clamps against the new list height.
    if (flyoutSec === 'artifacts') {
      const list = railFlyout.querySelector('[data-rail-flyout-list]') as HTMLElement | null
      if (list) renderFlyoutRows('artifacts', list)
      placeRailFlyout(railBtnOf.artifacts)
    }
  }

  const setRemoteDevices = (devices: RemoteDevice[]) => {
    // No configured desktops = no section at all: the entry is opt-in and
    // an empty header above Artifacts would be pure noise.
    latestDevices = devices
    devicesSection.classList.toggle('hidden', devices.length === 0)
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
    // No channel-providing plugins = no section at all, like Desktops.
    latestCards = cards
    pluginsSection.classList.toggle('hidden', cards.length === 0)
    pluginsList.innerHTML = ''
    for (const card of cards) {
      // Two states: online (service process wired, card opens) vs standby
      // (installed but its process has not registered yet — grayed out).
      // Standby reads from t3 alone: t3 on the sidebar surface is ~4.6:1
      // (AA small-text) yet still visibly dimmer than the t2 online rows;
      // an opacity-50 on top landed near 2:1 — unreadable.
      const row = createElement(
        'div',
        card.running
          ? 'flex items-center gap-2 px-3 py-2 rounded-lg cursor-pointer hover:bg-ink3/30 text-t2'
          : 'flex items-center gap-2 px-3 py-2 rounded-lg text-t3',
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
    pluginUpdatesBadge.textContent = String(names.length)
    // role="img" (set at construction) hides the bare number from the tree;
    // this label is the pill's accessible name.
    pluginUpdatesBadge.setAttribute('aria-label', t('pluginUiUpdated') + ' ' + names.length)
  }

  const startRename = (
    row: HTMLElement,
    titleSpan: HTMLElement,
    session: SessionListItem,
  ) => {
    const originalText = titleSpan.textContent || ''
    const input = createNode('input', {
      className:
        'text-[13px] flex-1 bg-ink2 border border-blue/30 rounded-md px-1 py-0.5 text-t1 outline-none',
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
        // Cancel the rename only — chat.ts's unified Esc layered-close
        // listener sits further up this event's bubble path.
        e.stopPropagation()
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
  }
}
