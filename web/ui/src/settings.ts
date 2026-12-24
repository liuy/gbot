import { createElement, createNode } from './dom'
import { twoStepConfirm } from './utils'
import { createTextButton } from './buttons'
import { renderIcon } from './icons'
import { getThemePref, setThemePref, getResolvedTheme, type ThemePref } from './theme'
import { HLJS_THEMES, getSavedHljsTheme, saveHljsTheme, applyHljsTheme } from './hljs_themes'
import { getDebugLogs, pushDebugLog } from './log'
import { t, persistedLocale, saveLocale, saveLocaleAuto, retranslate, localeOptions, type Locale, type StaticKey } from './i18n'
import { fetchRemoteDevices, saveRemoteDevices, testRemoteDevice, type RemoteDevice } from './vnc'
import {
  AVATAR_TOO_LARGE,
  avatarGStyle,
  deleteAvatar,
  refreshAvatar,
  renderAvatarInto,
  setAvatarFromBlob,
} from './avatar'
import { openAvatarCropper } from './avatar_crop'
import { refuseUpgrade } from './upgrade_mode'
import { notifyCapsule } from './capsule'
import { markUpgrading, failUpgrade } from './ws'
import { createTargetStore, isLoopbackHost } from './target_store'
import { pluginUiUpdates } from './plugin_host'
import { desktopAppLogs, type DesktopAppLogs } from './desktop_applog'

// Settings page — provider CRUD against /api/settings/*. The page is a
// full-screen overlay (z above sidebar and artifact sheet) opened from the
// sidebar gear. UI ported from the settings prototype (DOM structure,
// interactions, and copy are the source of truth).

// ---------------------------------------------------------------------------
// Wire types + API helpers
// ---------------------------------------------------------------------------

export interface SettingsModelMeta {
  context?: string | number
  max_tokens?: string | number
  input?: string[]
  thinking?: string
}

export interface SettingsProvider {
  name: string
  url: string
  keys: string[]
  models: Record<string, SettingsModelMeta>
  type?: string // '' | 'auto' | 'openai' | 'anthropic' | 'responses'
  free_fetched?: string[] // ids the last free fetch managed — replaced (not merged) on refetch
  extra_params?: Record<string, unknown>
}

export interface SettingsWeb {
  proxy: string
  engines: Record<string, string> // lowercase engine id → API key ("" only in PUT bodies = remove)
}

export interface SettingsPayload {
  providers: SettingsProvider[]
  default: { provider: string; model: string }
  stt?: { provider: string; model: string }
  tts?: { provider: string; model: string; voice?: string }
  web?: SettingsWeb
}

const jsonHeaders = { 'Content-Type': 'application/json' }

export async function fetchSettings(): Promise<SettingsPayload> {
  const res = await fetch('/api/settings/providers')
  if (!res.ok) throw new Error(`settings fetch failed: ${res.status}`)
  return res.json()
}

// Admin restart surface (binary hot restart): live busy state + build
// identity for the SYSTEM card, and the trigger POST.
export interface AdminState {
  busy: boolean
  items: unknown[]
  upgradable: boolean
  build: string
  reason?: string
  // phase: '' no attempt, 'upgrading' in flight, 'failed' with lastError.
  // A failed handover leaves the old daemon serving — no 1012 ever reaches
  // the page — so this record is the only outcome signal.
  phase?: string
  lastError?: string
}

export async function fetchAdminState(): Promise<AdminState> {
  const res = await fetch('/api/admin/restart')
  if (!res.ok) throw new Error(`admin state fetch failed: ${res.status}`)
  return res.json()
}

// Learns a restart attempt's outcome when the handover FAILS: the 202 only
// means the replacement was spawned, and a failed one leaves the old daemon
// serving on the same socket, so no 1012 close ever arrives. The daemon's
// own record decides: 'failed' → leave upgrade mode, show why, and let the
// caller refresh its restart controls; anything else (the replacement
// answering with a fresh record) → the 1012 path owns the rest. 120 polls
// × 1s covers tableflip's own handover deadline. A joined second 202 must
// not start a second poller: the failure notice would fire twice.
let upgradePollInFlight = false
export async function pollUpgradeOutcome(onFailed?: () => void): Promise<void> {
  if (upgradePollInFlight) return
  upgradePollInFlight = true
  try {
    for (let i = 0; i < 120; i++) {
      await new Promise((r) => setTimeout(r, 1000))
      let st: AdminState
      try {
        st = await fetchAdminState()
      } catch {
        continue
      }
      if (st.phase === 'failed') {
        failUpgrade()
        notifyCapsule(t('upgradeFailedPrefix') + (st.lastError ?? ''), { durationMs: 8000 })
        onFailed?.()
        return
      }
      if (st.phase !== 'upgrading') return
    }
  } finally {
    upgradePollInFlight = false
  }
}

// Status plus the 501 envelope on refusal-shaped replies: "reason" is the
// stable code (capsule i18n), "error" the human fallback sentence.
// Android app path: when the GBotNative bridge exposes restartDaemon, the
// app supervises the whole restart (stepdown + REUSEPORT overlap + swap —
// the daemon-side tableflip handover is unsafe under Android's phantom
// process killer). Fire-and-forget: the page learns the outcome from the
// predecessor's 1012 WS close, identical to the POST path's capsule flow.

// Native bridge injected by the desktop/Android shell (absent in browsers).
declare global {
  interface Window {
    GBotNative?: { restartDaemon: () => void }
  }
}

export function nativeRestartAvailable(): boolean {
  // The bridge restarts the DEVICE-LOCAL daemon (the Android WebView's
  // 127.0.0.1:8765). A page pointed at a REMOTE target must restart the
  // remote server via POST — firing the bridge there would silently
  // restart the phone's daemon while the page waits for the remote's
  // 1012 close, stuck in "upgrading" forever.
  if (!isLoopbackHost(location.hostname)) return false
  return typeof window.GBotNative?.restartDaemon === 'function'
}

export async function postRestart(): Promise<{ status: number; error?: string; reason?: string }> {
  if (nativeRestartAvailable()) {
    window.GBotNative!.restartDaemon()
    return { status: 202 }
  }
  const res = await fetch('/api/admin/restart', {
    method: 'POST',
    headers: jsonHeaders,
  })
  if (res.status !== 202) {
    const body = (await res.json().catch(() => ({}))) as { error?: string; reason?: string }
    return { status: res.status, error: body.error, reason: body.reason }
  }
  return { status: res.status }
}

// Manual config reload (daemon-side two-phase reload) — request→report.
export interface ReloadFileEntry {
  path: string
  status: 'reloaded' | 'unchanged' | 'failed'
  note?: string
  noteKey?: string
  errLine?: string
}
export interface ReloadReport {
  applied: boolean
  phase: number
  err?: string
  files: ReloadFileEntry[]
  counts: { reloaded: number; unchanged: number; failed: number }
  promptChanged: boolean
  enginesRefreshed: number
  settingsChanged: boolean
  lastReloadAt: string
}
export async function postReloadConfig(): Promise<ReloadReport> {
  const res = await fetch('/api/settings/reload', { method: 'POST', headers: jsonHeaders })
  if (!res.ok) throw new Error(`reload failed: ${res.status}`)
  return res.json()
}

// Lazy reload status — the daemon stats the config sources against its
// load-time snapshot on demand (settings open / row expand / after a
// reload); nothing watches files in the background.
// '' is the no-scope case: a row that spans both levels (skills) has no word
// for itself in this vocabulary, and the chip is then simply not rendered.
export type ReloadScope = 'global' | 'project' | 'memory' | ''
export type ReloadSourceState = 'synced' | 'stale' | 'builtin' | 'missing'
export interface ReloadSource {
  id: string
  name: string
  scope: ReloadScope
  state: ReloadSourceState
  paths: string[]
}
export interface ReloadStatus {
  sources: ReloadSource[]
  stale: number
}

export interface ReloadSkillChange {
  name: string
  scope: 'global' | 'project'
}

export interface ReloadSkillsDelta {
  changed: ReloadSkillChange[]
  unchanged: number
  total: number
}

export interface ReloadContent {
  id: string
  state: ReloadSourceState
  content: string
  // The skills id's structured section: a skill has no file body to show, so
  // its content view renders this delta instead of `content`. Absent for every
  // other source.
  skills?: ReloadSkillsDelta
}

export async function fetchReloadStatus(): Promise<ReloadStatus> {
  const res = await fetch('/api/reload/status')
  if (!res.ok) throw new Error(`reload status failed: ${res.status}`)
  const body = (await res.json()) as ReloadStatus
  // Boundary check: a reply that is not a status envelope must land as
  // "Unknown" in the row meta, never as a render crash on undefined rows.
  if (!Array.isArray(body.sources) || typeof body.stale !== 'number') {
    throw new Error('malformed reload status')
  }
  return body
}

export async function fetchReloadContent(id: string): Promise<ReloadContent> {
  const res = await fetch(`/api/reload/content?id=${encodeURIComponent(id)}`)
  if (!res.ok) throw new Error(`reload content failed: ${res.status}`)
  return (await res.json()) as ReloadContent
}

export interface PluginItem { name: string; description: string }
export interface PluginService { id: string; binary: string; version: string; image?: string; state: string; hostPort?: number }
export interface SettingsPlugin {
  name: string; displayName: string; version: string; description: string; enabled: boolean
  // The daemon's current ui.js hash — the lazy check diffs it against the
  // hash recorded when a card last mounted the module. Absent on payloads
  // from older daemons (no badge is then possible).
  uiHash?: string
  skills: PluginItem[]; agents: PluginItem[]; hooks: PluginItem[]; replHelpers: string[]; services: PluginService[]
}
export interface SettingsPlugins { plugins: SettingsPlugin[] }
export async function fetchPlugins(): Promise<SettingsPlugins> {
  const res = await fetch('/api/settings/plugins')
  if (!res.ok) throw new Error(`plugin list failed: ${res.status}`)
  const body = (await res.json()) as SettingsPlugins
  // Boundary check: a non-plugin envelope (lenient test mocks, older daemons) must hide the section, never crash the render.
  if (!Array.isArray(body.plugins)) throw new Error('malformed plugin list')
  return body
}

// The apps connector's on-demand install state, fetched alongside the plugin
// list; the apps card derives its install/progress/retry states from it.
export interface RuntimeItem { installed: boolean; version: string }
export interface RuntimeInstallState { running: boolean; phase: '' | 'connector' | 'configure'; progress: number; error: string }
export interface RuntimeSnapshot { connector: RuntimeItem; install: RuntimeInstallState }
export async function fetchAppsRuntime(): Promise<RuntimeSnapshot> {
  const res = await fetch('/api/plugins/apps/runtimes')
  if (!res.ok) throw new Error(`runtime status failed: ${res.status}`)
  const body = (await res.json()) as RuntimeSnapshot
  // Boundary check: a non-snapshot envelope (older daemons, lenient mocks)
  // must keep the previous state — never flip the card into the install flow.
  if (typeof body?.connector?.installed !== 'boolean' || typeof body?.install?.running !== 'boolean') {
    throw new Error('malformed runtime snapshot')
  }
  return body
}
// Starts the connector install. 'started' covers the 202 and the
// singleflight 409 — both mean a flow is (or becomes) runnable and the page
// should poll; 'installed' is the stale-page 409: the connector already
// exists, so the caller refetches and renders the toggle.
export async function postAppsRuntimeInstall(): Promise<'started' | 'installed'> {
  const res = await fetch('/api/plugins/apps/runtimes/install', { method: 'POST', headers: jsonHeaders })
  if (res.status === 202) return 'started'
  const body = (await res.json().catch(() => ({}))) as { error?: string }
  if (res.status === 409 && body.error === 'install already running') return 'started'
  if (res.status === 409 && body.error === 'connector already installed') return 'installed'
  throw new Error(body.error ?? `HTTP ${res.status}`)
}
// Flips the plugin's .disabled marker (the daemon's single representation of
// "disabled"); the engine only picks the flip up through a config reload.
export async function setPluginEnabled(name: string, enabled: boolean): Promise<void> {
  const res = await fetch(`/api/settings/plugins/${encodeURIComponent(name)}`, {
    method: 'PUT', headers: jsonHeaders, body: JSON.stringify({ enabled }),
  })
  if (!res.ok) {
    let msg = `HTTP ${res.status}`
    try { const body = (await res.json()) as { error?: string }; if (body.error) msg = body.error } catch { /* non-JSON failure body */ }
    throw new Error(msg)
  }
}

export async function saveSettings(providers: SettingsProvider[]): Promise<void> {
  const res = await fetch('/api/settings/providers', {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify(providers),
  })
  if (!res.ok) {
    let msg = `HTTP ${res.status}`
    try {
      const body = (await res.json()) as { error?: string }
      if (body.error) msg = body.error
    } catch {
      // non-JSON failure body — keep the status text
    }
    throw new Error(msg)
  }
}

// Web tool config (proxy + engine keys). The server merges engine keys into
// the web map; engines sent with "" are removed, absent ones preserved.
export async function saveWebSettings(web: { proxy: string; engines: Record<string, string> }): Promise<void> {
  const res = await fetch('/api/settings/web', {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify(web),
  })
  if (!res.ok) {
    let msg = `HTTP ${res.status}`
    try {
      const body = (await res.json()) as { error?: string }
      if (body.error) msg = body.error
    } catch {
      // non-JSON failure body — keep the status text
    }
    throw new Error(msg)
  }
}

export interface TestResult {
  ok: boolean
  latencyMs?: number
  error?: string
}

export async function saveDefaultModel(provider: string, model: string): Promise<void> {
  const res = await fetch('/api/settings/default', {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify({ provider, model }),
  })
  if (!res.ok) {
    let msg = `HTTP ${res.status}`
    try {
      const body = (await res.json()) as { error?: string }
      if (body.error) msg = body.error
    } catch {
      // status text is enough
    }
    throw new Error(msg)
  }
}

export async function saveSttDefault(provider: string, model: string): Promise<void> {
  const res = await fetch('/api/settings/stt', {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify({ provider, model }),
  })
  if (!res.ok) {
    let msg = `HTTP ${res.status}`
    try {
      const body = (await res.json()) as { error?: string }
      if (body.error) msg = body.error
    } catch {
      // status text is enough
    }
    throw new Error(msg)
  }
}

// Engine voice catalog (proxied /api/tts/voices), scoped per settings page:
// cached across panel opens within the page, a failure clears it so the next
// open retries. Empty list is normal (backend without a catalog) — the
// picker then offers just the default.
function makeTTSVoicesFetcher(): () => Promise<string[]> {
  let cache: Promise<string[]> | null = null
  return () => {
    if (!cache) {
      cache = fetch('/api/tts/voices')
        .then(async (res) => {
          if (!res.ok) throw new Error(`HTTP ${res.status}`)
          return ((await res.json()) as { voices?: string[] }).voices ?? []
        })
        .catch((err: unknown) => {
          cache = null
          throw err
        })
    }
    return cache
  }
}

export async function saveTTSDefault(provider: string, model: string, voice: string): Promise<void> {
  const res = await fetch('/api/settings/tts', {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify({ provider, model, voice }),
  })
  if (!res.ok) {
    let msg = `HTTP ${res.status}`
    try {
      const body = (await res.json()) as { error?: string }
      if (body.error) msg = body.error
    } catch {
      // status text is enough
    }
    throw new Error(msg)
  }
}

// Language is per-browser state in localStorage (same as theme/hljs), not
// settings.json: "auto" removes the key so the locale follows the system.
function saveLanguage(language: Locale | 'auto'): void {
  if (language === 'auto') saveLocaleAuto()
  else saveLocale(language)
}
export async function testProvider(p: SettingsProvider): Promise<TestResult> {
  const res = await fetch('/api/settings/test', {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(p),
  })
  if (!res.ok) return { ok: false, error: `HTTP ${res.status}` }
  return res.json()
}

export type ModelsResult =
  | { mode: 'fetched'; models: Array<string | { id: string; context?: string; input?: string[]; task?: string }> }
  | { mode: 'manual' }
  | { mode: 'error'; error: string }

export async function fetchProviderModels(
  url: string,
  key: string,
  type: string,
  free = false,
): Promise<ModelsResult> {
  // free stays out of the body unless requested — the wire shape matches
  // the old callers and the backend's omitempty semantics.
  const body: Record<string, unknown> = { url, key, type }
  if (free) body.free = true
  const res = await fetch('/api/settings/models', {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(body),
  })
  if (!res.ok) return { mode: 'error', error: `HTTP ${res.status}` }
  return res.json()
}

// ---------------------------------------------------------------------------
// Page
// ---------------------------------------------------------------------------

export interface SettingsPageHandles {
  root: HTMLElement // fixed inset-0 full-screen overlay, starts hidden (display:none)
  open: () => void // display + fetchSettings + render home
  close: () => void
  isOpen: () => boolean
}

// Settings is a screen drill: home (menu + inline panels) → providers → edit
// (provider form) and home → web (tool config) → webAdd (engine picker). Back
// walks one level up (SCREEN_PARENT).
type ScreenId = 'home' | 'providers' | 'edit' | 'web' | 'webAdd'
type MenuId = 'providers' | 'defaults' | 'remote' | 'desktop' | 'plugins' | 'tools'

// Canonical display/storage order for input modalities — toggle history
// must not decide whether the row reads "text image" or "image text".
const MODALITY_ORDER = ['text', 'image', 'audio', 'video']
const modalityRank = (m: string) => {
  const i = MODALITY_ORDER.indexOf(m)
  return i < 0 ? MODALITY_ORDER.length : i
}

// The full effort axis accepted by pkg/llm (NormalizeThinkingMode).
const THINK_OPTS = ['none', 'auto', 'low', 'medium', 'high', 'max'] as const
const TOAST_MS = 2200

const TYPE_LABELS: Record<string, string> = {
  openai: 'OPENAI',
  responses: 'RESPONSES',
  anthropic: 'ANTHROPIC',
  audio: 'AUDIO',
}
const TYPE_BADGE_CLASS: Record<string, string> = {
  openai: 'text-[#7fd4ff] bg-blue/10',
  responses: 'text-[#c9a3ff] bg-[#9D5CFF]/15',
  anthropic: 'text-[#e8b98a] bg-[#FFB547]/10',
  audio: 'text-[#7fe0ae] bg-[#3DD68C]/10',
}
const AUTO_BADGE_CLASS = 'text-t2 bg-t2/10'

const EYE =
  '<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="1.5"><path d="M1 12s4-7 11-7 11 7 11 7-4 7-11 7S1 12 1 12z"/><circle cx="12" cy="12" r="3"/></svg>'
const EYE_OFF =
  '<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="1.5"><path d="M17.94 17.94A10.07 10.07 0 0 1 12 20c-7 0-11-8-11-8a18.45 18.45 0 0 1 5.06-5.94"/><path d="M9.9 4.24A9.12 9.12 0 0 1 12 4c7 0 11 8 11 8a18.5 18.5 0 0 1-2.16 3.19"/><line x1="1" y1="1" x2="23" y2="23"/></svg>'

interface KVRow {
  k: string
  v: string
}

export function createSettingsPage(
  opts: {
    onSelfClose?: () => void
    onPluginsChanged?: () => void
    // The lazy update check's report, fired after every plugin-list render:
    // the stale plugins as name → disk hash. chat.ts mirrors it onto the
    // sidebar's header badge, so one check result feeds both surfaces.
    onPluginUpdates?: (updates: Array<{ name: string; uiHash: string }>) => void
    // A row badge's tap: the shell hot-refreshes that plugin's card(s).
    onPluginRefresh?: (name: string, uiHash: string) => void
  } = {},
): SettingsPageHandles {
  // ------------------------------------------------------------------ state
  let payload: SettingsPayload = { providers: [], default: { provider: '', model: '' } }
  let opened = false
  // Form session state. form.provider is a deep copy of the source provider
  // so untouched fields (free, numeric context values, unrendered metadata)
  // round-trip verbatim — only touched fields are overwritten on save.
  const form = {
    isNew: true,
    index: 0,
    provider: null as SettingsProvider | null,
    type: '',
    keys: [] as string[],
    models: {} as Record<string, SettingsModelMeta>,
    kv: [] as KVRow[],
  }
  // Session state for the remote/desktop/plugins lists, declared here rather
  // than in their sections because the menu row counts read them at creation
  // time — before those sections are built. A remote port stays a string
  // while typed; the save payload parses it.
  let remotes: { name: string; host: string; port: string }[] = []
  let devicesState: RemoteDevice[] = []
  let pluginsState: SettingsPlugin[] = []
  // Home resumes at this scroll when a pushed screen is left.
  let homeScroll = 0

  // Anchors static copy for retranslate(): a language switch rewrites
  // textContent in place instead of rebuilding the page. Static keys only —
  // interpolation/dynamic copy stays off anchors and self-heals on re-render.
  const L = <K extends StaticKey>(k: K, extra: Record<string, string> = {}) => ({
    text: t(k),
    attrs: { 'data-i18n': k, ...extra },
  })

  // ------------------------------------------------------------------ toast
  // Anchored INSIDE the settings frame (absolute): as a fixed window-bottom
  // pill it landed on the chat input bar; the frame is the positioning
  // context (relative), so the toast now hangs from the frame's top edge.
  const toastEl = createNode('div', {
    className:
      'absolute left-1/2 top-[calc(16px+env(safe-area-inset-top))] -translate-x-1/2 z-[80] bg-ink3 border border-hairline text-t1 text-[12px] px-4 py-2 rounded-full opacity-0 transition-opacity duration-300 pointer-events-none whitespace-nowrap',
    attrs: { 'data-toast': '' },
  })
  let toastTimer: number | undefined
  const toast = (msg: string) => {
    toastEl.textContent = msg
    // 'toast-show' has no CSS rule — it is the test-observable marker for
    // the opacity-0 toggle that actually drives visibility.
    toastEl.classList.remove('opacity-0')
    toastEl.classList.add('toast-show')
    window.clearTimeout(toastTimer)
    toastTimer = window.setTimeout(() => {
      toastEl.classList.add('opacity-0')
      toastEl.classList.remove('toast-show')
    }, TOAST_MS)
  }

  // ------------------------------------------------------------------ frame
  const root = createNode('div', {
    className: 'fixed inset-0 z-[60] overflow-y-auto bg-bg',
    style: { display: 'none' },
  })
  const frame = createElement('div', 'mx-auto min-h-full flex flex-col relative')

  // 44px content row under the status-bar strip, on the element itself
  // rather than a wrapper: border-box height = 44px + the inset, so the
  // header's own padding (and card-bg) still frosts the strip, the back /
  // title row stays flat, and the desktop pane (inset 0) gets the
  // same 44px as the chat header.
  const hdr = createElement(
    'div',
    'sticky top-0 z-10 flex items-center gap-2.5 px-4 pt-[env(safe-area-inset-top,0px)] h-[calc(44px+env(safe-area-inset-top,0px))] card-bg border-b border-hairline',
  )
  const backBtn = createNode('div', {
    className: 'w-8 h-8 -ml-1.5 rounded-lg flex items-center justify-center text-t2 cursor-pointer select-none',
    // home (the initial screen) has no parent, so the arrow's first meaning
    // is close; showScreen keeps the name in sync with the visible screen.
    // role=button: bare divs are generic in UIA and Chromium M128+ forbids
    // name-from-author on generic roles, so the aria-label would be dropped.
    attrs: { 'data-back': '', role: 'button', 'aria-label': t('closeSettings') },
  })
  backBtn.append(renderIcon('chevron-left'))
  const titleEl = createNode('div', { className: 'text-base font-semibold flex-1', ...L('settingsTitle', { 'data-title': '' }) })
  hdr.append(backBtn, titleEl)

  // ------------------------------------------------------------------ home
  const homeScreen = createElement('div', 'pt-3')
  homeScreen.setAttribute('data-screen', 'home')
  // The providers list lost its section label to the 44px header; the 12px
  // inset matches the home menu's.
  const providersScreen = createElement('div', 'pt-3')
  providersScreen.setAttribute('data-screen', 'providers')

  const sectionLabel = (k: StaticKey, extra?: Node) => {
    const wrap = createElement('div', 'text-[11px] text-t3 font-medium px-4 pt-4 pb-1.5')
    // Inner span carries the anchor: retranslate writes textContent, which
    // would wipe the trailing extra node if the anchor sat on the wrap.
    wrap.append(createNode('span', L(k)))
    if (extra) wrap.appendChild(extra)
    return wrap
  }

  const provList = createElement('div', 'px-3')
  const addProviderBtn = createNode('div', {
    className: 'flex items-center gap-1.5 px-3.5 py-2.5 text-[13px] text-blue cursor-pointer select-none mx-3 mb-1',
    attrs: { 'data-add-provider': '' },
  })
  addProviderBtn.append(renderIcon('plus', { size: 16 }), createNode('span', L('addProviderBtn')))

  const divider = () => createElement('div', 'border-t border-hairline')
  // One row shell for every inset card on the page (GENERAL rows, menu rows)
  // and, with a panel-item pad, the default-model rows inside the 默认模型
  // panel — so they stay one idiom. Panel items drop the horizontal pad: the
  // panel's own px-3.5 is what insets their hairlines from the card edge.
  const rowShell = (k: StaticKey, valueEl?: HTMLElement, pad = 'px-3.5 py-3') => {
    // A real <button>, not a bare div: focus and Enter/Space activation come
    // free (audit M7). w-full/text-left restore what a div gets implicitly —
    // buttons are inline-block and center their text — and the hover/focus
    // wash rides the sidebar item idiom (hover:bg-ink3/30, rounded by the
    // card's overflow clipping).
    const row = createElement(
      'button',
      `menu-row w-full flex items-center gap-2 rounded-lg text-left ${pad} cursor-pointer select-none hover:bg-ink3/30 focus-visible:bg-ink3/30 focus:outline-none`,
    )
    row.type = 'button'
    const n = createNode('span', { className: 'text-[13px] font-medium flex-1', ...L(k) })
    const chev = createNode('span', { className: 'text-t3 text-[15px] leading-none transition-transform', text: '›' })
    row.append(n)
    if (valueEl) row.append(valueEl)
    row.append(chev)
    return { row, chev }
  }

  // Default-model rows, one factory for both kinds: LLM lists non-audio
  // providers (chat), STT lists audio providers only — audio never mixes
  // into the chat picker. Each row expands its picker in place like the
  // 配置 row; the unit (row + picker) keeps the data-*-card anchor the
  // picker flows are addressed by.
  // Audio model task metadata: audio.cpp's /v1/models tags each entry with
  // task:"asr"|"tts". Fetched lazily on the first audio panel open, cached
  // per provider for the page session. Per-model ruling (10-28): a known
  // task is used (badge + card split); a missing task — or a failed fetch —
  // leaves the model listed everywhere unbadged. Never blocks the panel.
  const audioTasks = new Map<string, Record<string, string>>() // provider name → model id → task
  const audioTaskFetches = new Map<string, Promise<void>>()
  const fetchTTSVoices = makeTTSVoicesFetcher()
  const fetchAudioTasks = (p: SettingsProvider): Promise<void> => {
    let inflight = audioTaskFetches.get(p.name)
    if (!inflight) {
      // Failures resolve to "no info" silently — the cards keep the config
      // list; the probe/test affordance is where fetch errors surface.
      inflight = fetchProviderModels(p.url, p.keys?.[0] ?? '', p.type ?? 'audio')
        .then((res) => {
          // Non-fetched modes are resolved (not rejected) failures — without
          // the cache drop the first probe during a backend restart would
          // poison the page-scoped map forever and the badges never heal.
          if (res.mode !== 'fetched') {
            audioTaskFetches.delete(p.name)
            return
          }
          const map: Record<string, string> = {}
          for (const entry of res.models) {
            if (typeof entry === 'object' && entry.task) {
              // speech.cpp names its ASR task "recognition" — alias it onto
              // audio.cpp's "asr" so the STT card's task gate accepts both
              // engines' models instead of filtering speechcpp out.
              map[entry.id] = entry.task === 'recognition' ? 'asr' : entry.task
            }
          }
          audioTasks.set(p.name, map)
        })
        .catch(() => {
          audioTaskFetches.delete(p.name)
        })
      audioTaskFetches.set(p.name, inflight)
    }
    return inflight
  }
  const DEFAULT_ROW_KEY = { llm: 'llmRow', stt: 'sttRow', tts: 'ttsRow' } as const
  const createDefaultRow = (kind: 'llm' | 'stt' | 'tts') => {
    // The hairline rides the wrap's border-b (dropped on the last row): a
    // panel shows no separator between its parent row and its first item.
    const unit = createElement('div', 'border-b border-hairline last:border-b-0')
    unit.setAttribute(
      kind === 'llm' ? 'data-default-card' : kind === 'stt' ? 'data-stt-card' : 'data-tts-card', '',
    )
    const valueEl = createElement('span', 'text-[12px] text-t2 font-mono')
    const { row: rowEl, chev } = rowShell(DEFAULT_ROW_KEY[kind], valueEl, 'py-2.5')
    const panel = createElement('div', 'hidden max-h-[260px] overflow-y-auto')
    // Render epoch: async appends (voices catalog) must only land on the
    // panel generation they were started for — rerenderIfOpen mid-flight
    // would otherwise double-append (old cb + new cb both hit replaceChildren's
    // successor). Stale callbacks see a bumped epoch and drop out.
    let panelEpoch = 0
    if (kind === 'llm') panel.setAttribute('data-default-panel', '')
    else if (kind === 'stt') panel.setAttribute('data-stt-panel', '')
    else panel.setAttribute('data-tts-panel', '')
    const current = () =>
      kind === 'llm' ? payload.default : kind === 'stt' ? (payload.stt ?? { provider: '', model: '' }) : (payload.tts ?? { provider: '', model: '' })
    const renderPanel = () => {
      const epoch = ++panelEpoch
      panel.replaceChildren()
      const wantAudio = kind === 'stt' || kind === 'tts'
      // Card's own task gate: stt ↔ asr, tts ↔ tts. A model with a KNOWN
      // other-task stays off the card; a model with no task info is listed
      // (no info, no filter).
      const wantTask = kind === 'stt' ? 'asr' : 'tts'
      for (const p of payload.providers) {
        const isAudio = p.type === 'audio'
        if (isAudio !== wantAudio) continue
        const tasks = audioTasks.get(p.name)
        // Rows are buffered so a provider whose every model is task-gated
        // off this card leaves no orphan group header behind.
        const rows: HTMLElement[] = []
        for (const name of Object.keys(p.models ?? {})) {
          const task = tasks?.[name]
          if (wantAudio && task !== undefined && task !== wantTask) continue
          const cur = current()
          const isSel = p.name === cur.provider && name === cur.model
          const row = createElement('div', 'flex items-center gap-2.5 py-2 cursor-pointer')
          row.setAttribute(
            kind === 'llm' ? 'data-default-model' : kind === 'stt' ? 'data-stt-model' : 'data-tts-model',
            `${p.name}/${name}`,
          )
          const dot = createElement(
            'span',
            'w-[14px] h-[14px] rounded-full border flex items-center justify-center ' +
              (isSel ? 'border-blue' : 'border-t3'),
          )
          if (isSel) dot.appendChild(createElement('span', 'w-[7px] h-[7px] rounded-full bg-blue'))
          const label = createElement('span', 'text-xs font-mono' + (isSel ? ' text-blue' : ''))
          label.textContent = name
          row.append(dot, label)
          row.addEventListener('click', async (e) => {
            e.stopPropagation()
            try {
              if (kind === 'llm') {
                await saveDefaultModel(p.name, name)
                payload.default = { provider: p.name, model: name }
              } else if (kind === 'stt') {
                await saveSttDefault(p.name, name)
                payload.stt = { provider: p.name, model: name }
              } else {
                await saveTTSDefault(p.name, name, payload.tts?.voice ?? '')
                // The server keeps the voice; local state must too, or the
                // re-render drops the radio dot off a configured voice.
                payload.tts = { provider: p.name, model: name, voice: payload.tts?.voice ?? '' }
              }
              valueEl.textContent = `${p.name} / ${name}`
              unit.classList.remove('opacity-55')
              renderPanel()
              toast(t('savedRestart'))
            } catch (err) {
              toast(t('saveFailed')(err instanceof Error ? err.message : 'error'))
            }
          })
          rows.push(row)
        }
        if (rows.length === 0) continue
        const group = createElement('div', 'text-[11px] text-t3 font-medium pt-2.5 pb-1')
        group.textContent = p.name
        panel.appendChild(group)
        panel.append(...rows)
      }
      // TTS only: a voice picker fed by the engine's own catalog
      // (/api/tts/voices). The list is backend knowledge. No "default" row:
      // the OpenAI speech protocol makes voice a required parameter with no
      // default semantics, and the audio.cpp default-preset backend is
      // retired. Radio rows — the model-row idiom — not a native <select>
      // popup (user ruling: align with the other selectors).
      if (kind === 'tts') {
        const cur = current() as { provider: string; model: string; voice?: string }
        const group = createElement('div', 'text-[11px] text-t3 font-medium pt-2.5 pb-1 border-t border-hairline')
        group.textContent = t('ttsVoice')
        panel.appendChild(group)
        const voiceRow = (value: string, label: string) => {
          const row = createElement(
            'div',
            'flex items-center gap-2.5 py-2 ' + (cur.provider ? 'cursor-pointer' : 'cursor-default opacity-55'),
          )
          row.setAttribute('data-tts-voice', value)
          const isSel = (cur.voice ?? '') === value
          const dot = createElement(
            'span',
            'w-[14px] h-[14px] rounded-full border flex items-center justify-center ' + (isSel ? 'border-blue' : 'border-t3'),
          )
          if (isSel) dot.appendChild(createElement('span', 'w-[7px] h-[7px] rounded-full bg-blue'))
          const labelEl = createElement('span', 'text-xs font-mono' + (isSel ? ' text-blue' : ''))
          labelEl.textContent = label
          row.append(dot, labelEl)
          row.addEventListener('click', async () => {
            if (!cur.provider || (cur.voice ?? '') === value) return
            try {
              await saveTTSDefault(cur.provider, cur.model, value)
              payload.tts = { ...cur, voice: value }
              renderPanel()
            } catch (err) {
              toast(t('saveFailed')(err instanceof Error ? err.message : 'error'))
            }
          })
          return row
        }
        fetchTTSVoices()
          .then((voices) => {
            if (epoch !== panelEpoch) return // a newer render owns the panel
            for (const v of voices) panel.appendChild(voiceRow(v, v))
          })
          .catch(() => {
            /* no rows; the backend list is optional knowledge */
          })
      }
    }
    unit.append(rowEl, panel)
    rowEl.addEventListener('click', () => {
      renderPanel()
      if (kind === 'stt' || kind === 'tts') refreshAudioTasks()
      // The docked bar marks selection, not fold state — these carry neither.
      const open = panel.classList.toggle('hidden')
      chev.classList.toggle('rotate-90', !open)
    })
    // Async task knowledge arrives after the first open — re-render only
    // still-open panels so the fetch never disturbs other UI state.
    const rerenderIfOpen = () => {
      if (!panel.classList.contains('hidden')) renderPanel()
    }
    return { unit, valueEl, rerenderIfOpen }
  }
  const llmDefaultRow = createDefaultRow('llm')
  const sttDefaultRow = createDefaultRow('stt')
  const ttsDefaultRow = createDefaultRow('tts')

  // Kick the /v1/models task fetch for every audio provider; once they all
  // settle, refresh whichever audio panels are open with the new knowledge.
  const refreshAudioTasks = () => {
    const inflight: Array<Promise<void>> = []
    for (const p of payload.providers) {
      if (p.type !== 'audio') continue
      inflight.push(fetchAudioTasks(p))
    }
    if (inflight.length === 0) return
    void Promise.all(inflight).then(() => {
      sttDefaultRow.rerenderIfOpen()
      ttsDefaultRow.rerenderIfOpen()
    })
  }

  const segBtnStyle = (b: HTMLElement, selected: boolean) => {
    b.className =
      'flex-1 py-1.5 text-[10px] rounded-lg cursor-pointer border ' +
      (selected ? 'text-blue border-blue/40 bg-blue/10' : 'bg-ink3 text-t2 border-transparent')
  }

  // GENERAL rows close the menu card as its lower half, with divided rows —
  // same shape as the models list. Theme and Highlights expand in place
  // (select applies immediately; nothing to save).
  const generalRow = (k: StaticKey, valueEl?: HTMLElement) => {
    const { row, chev } = rowShell(k, valueEl)
    row.setAttribute('data-general-row', '')
    return { row, chev }
  }
  const SCREEN_PARENT: Record<ScreenId, ScreenId | null> = {
    home: null, providers: 'home', edit: 'providers', web: 'home', webAdd: 'web',
  }
  const SCREEN_TITLE_KEY: Record<Exclude<ScreenId, 'edit' | 'web'>, StaticKey> = {
    home: 'settingsTitle', providers: 'providersSection', webAdd: 'webAddEngine',
  }
  // Menu rows share the GENERAL row shell under their own anchor so the GENERAL
  // rows' index pins (avatar 0 / language 1 / …) keep their meaning.
  // Values are counts and live only where a count exists; 默认模型 and 工具
  // are config entries, not collections — they carry no value element.
  const menuRow = (id: MenuId, k: StaticKey, valueEl?: HTMLElement) => {
    const { row, chev } = rowShell(k, valueEl)
    row.setAttribute('data-menu-row', id)
    return { row, chev }
  }
  // Counts are numbers → mono, mirroring the 默认模型 row's value span
  // (createDefaultRow): the house language for numerals (L15).
  const menuValue = (id: MenuId) =>
    createNode('span', { className: 'text-[12px] text-t2 font-mono', text: '0', attrs: { 'data-menu-value': id } })
  const providersValue = menuValue('providers')
  const remoteValue = menuValue('remote')
  const desktopValue = menuValue('desktop')
  const pluginsValue = menuValue('plugins')
  const providersRow = menuRow('providers', 'providersSection', providersValue)
  const defaultsRow = menuRow('defaults', 'defaultModelSection')
  const remoteRow = menuRow('remote', 'remoteSection', remoteValue)
  const desktopRow = menuRow('desktop', 'remoteDesktopSection', desktopValue)
  const pluginsRow = menuRow('plugins', 'pluginsSection', pluginsValue)
  const toolsRow = menuRow('tools', 'toolsSection')
  // The five non-provider rows are accordions (配置-row mechanism): each panel
  // is its row's next sibling INSIDE the menu card, so it opens directly
  // under the row. The panel carries the 配置 panel's own px-3.5 pb-3 — its
  // items are hairlined by their wraps (border-b, dropped on the last), so
  // those lines inset from the card edge while the panel itself shows no
  // border and no separator against its parent row. `hidden` keeps the DOM
  // so a list/form swap survives a collapse.
  const menuPanel = (id: Exclude<MenuId, 'providers'>) => {
    const panel = createElement('div', 'hidden px-3.5 pb-3')
    panel.setAttribute('data-menu-panel', id)
    return panel
  }
  const defaultsPanel = menuPanel('defaults')
  const remotePanel = menuPanel('remote')
  const desktopPanel = menuPanel('desktop')
  const pluginsPanel = menuPanel('plugins')
  const toolsPanel = menuPanel('tools')
  const menuCard = createElement('div', 'mx-3 bg-ink2 border border-hairline rounded-xl overflow-hidden')
  menuCard.setAttribute('data-menu-card', '')
  menuCard.append(
    providersRow.row, divider(), defaultsRow.row, defaultsPanel, divider(), remoteRow.row, remotePanel,
    divider(), desktopRow.row, desktopPanel, divider(), pluginsRow.row, pluginsPanel, divider(),
    toolsRow.row, toolsPanel,
  )
  const renderMenuValues = () => {
    providersValue.textContent = String(payload.providers.length)
    remoteValue.textContent = String(remotes.length)
    desktopValue.textContent = String(devicesState.length)
    pluginsValue.textContent = String(pluginsState.length)
  }
  renderMenuValues()
  providersRow.row.addEventListener('click', () => showScreen('providers'))
  const accordion = (row: { row: HTMLElement; chev: HTMLElement }, panel: HTMLElement) => {
    row.row.addEventListener('click', () => {
      const open = panel.classList.toggle('hidden')
      row.chev.classList.toggle('rotate-90', !open)
      // No highlight on the expanded row: the rotated chevron and the
      // attached panel already say where you are (iOS Settings idiom).
      if (!open) panel.scrollIntoView({ behavior: 'smooth', block: 'nearest' })
    })
  }
  accordion(defaultsRow, defaultsPanel)
  accordion(remoteRow, remotePanel)
  accordion(desktopRow, desktopPanel)
  accordion(pluginsRow, pluginsPanel)
  accordion(toolsRow, toolsPanel)

  // ── Avatar row: the General card's FIRST row (accepted prototype truth).
  // The row value is two 22px thumbnails; the panel is two 64px round
  // pickers with a remove button each. Content (default vs custom) comes
  // from renderAvatarInto — the data-avatar markers let refreshAvatar
  // rewrite row minis, panel bigs and chat shells in one pass.
  const miniWrap = createElement('span', 'flex')
  const miniAgent = createNode('span', {
    className:
      'w-[22px] h-[22px] rounded-[6px] flex items-center justify-center overflow-hidden border-[1.5px] border-ink2 text-[11px] font-bold avatar-g-bg',
    attrs: { style: avatarGStyle },
  })
  renderAvatarInto(miniAgent, 'agent', 12)
  const miniUser = createNode('span', {
    className:
      '-ml-[5px] w-[22px] h-[22px] rounded-[6px] flex items-center justify-center overflow-hidden border-[1.5px] border-ink2 bg-gradient-to-br from-t2 to-t3 text-[#FFFFFF]',
  })
  renderAvatarInto(miniUser, 'user', 12)
  miniWrap.append(miniAgent, miniUser)
  const avatarRow = generalRow('avatarRow', miniWrap)

  const avatarPanel = createElement('div', 'hidden px-3.5 pb-3')
  avatarPanel.setAttribute('data-avatar-panel', '')
  const avatarCols = createElement('div', 'flex gap-3 justify-center py-2')
  // Hidden file input (input_bar makeFileInput pattern): value resets right
  // after change so picking the same file twice still fires.
  const avatarInput = createNode('input', {
    props: { type: 'file', accept: 'image/png,image/jpeg,image/webp' },
    style: { display: 'none' },
  })
  for (const who of ['agent', 'user'] as const) {
    const col = createElement('div', 'flex flex-col items-center gap-2')
    const big = createNode('div', {
      className:
        'w-16 h-16 rounded-full flex items-center justify-center overflow-hidden border border-hairline cursor-pointer transition-transform active:scale-[.93] ' +
        (who === 'agent'
          ? 'text-[26px] font-bold avatar-g-bg'
          : 'bg-gradient-to-br from-t2 to-t3 text-[#FFFFFF]'),
      attrs: who === 'agent' ? { style: avatarGStyle } : {},
    })
    renderAvatarInto(big, who, 32)
    big.addEventListener('click', (e) => {
      e.stopPropagation()
      avatarInput.dataset.target = who
      avatarInput.click()
    })
    const removeBtn = createTextButton({
      text: t('avatarRemove'),
      labelKey: 'avatarRemove',
      variant: 'danger',
      size: 'sm',
      // rounded-full/border/bg-ink3 carry the pill visual; twMerge drops the
      // danger variant's rounded-lg/bg-red/10 in favor of the carried ones.
      className:
        'text-[11px] px-2.5 py-1 rounded-full border border-hairline bg-ink3 cursor-pointer',
    })
    removeBtn.setAttribute('data-avatar-remove', who)
    removeBtn.setAttribute('data-i18n', 'avatarRemove')
    // Success is silent — the rewrite IS the feedback (every holder with a
    // data-avatar marker flips in place). Only failures toast.
    removeBtn.addEventListener('click', (e) => {
      e.stopPropagation()
      void deleteAvatar(who)
        .then(() => refreshAvatar(who))
        .catch((err: unknown) => {
          toast(t('saveFailed')(err instanceof Error ? err.message : 'error'))
        })
    })
    col.append(big, removeBtn)
    avatarCols.append(col)
  }
  avatarInput.addEventListener('change', () => {
    const file = avatarInput.files?.[0]
    const target = avatarInput.dataset.target as 'agent' | 'user' | undefined
    avatarInput.value = ''
    if (!file || !target) return
    void openAvatarCropper(file)
      .then((blob) => (blob ? setAvatarFromBlob(target, blob) : undefined))
      .catch((err: unknown) => {
        const msg = err instanceof Error ? err.message : 'error'
        toast(msg === AVATAR_TOO_LARGE ? t('avatarTooLarge') : t('saveFailed')(msg))
      })
  })
  avatarPanel.append(avatarCols, avatarInput)
  avatarRow.row.addEventListener('click', () => {
    const open = avatarPanel.classList.toggle('hidden')
    avatarRow.chev.classList.toggle('rotate-90', !open)
    if (!open) avatarPanel.scrollIntoView({ behavior: 'smooth', block: 'nearest' })
  })

  // Locale endonyms are self-named in their own language by convention —
  // never translated through the dictionary. "Auto" (follow the system)
  // likewise stays literal. Recomputed per call: a language switch must
  // re-read the translated "Auto" label in the NEW locale.
  const langNames = (): Record<Locale | 'auto', string> => {
    const names: Record<Locale | 'auto', string> = { auto: t('languageSystem') }
    for (const { locale, endonym } of localeOptions()) names[locale] = endonym
    return names
  }
  // null (nothing stored) IS the auto state — the row and the segment both
  // show the persisted choice, not what navigator detection resolved to.
  const languagePref = (): Locale | 'auto' => persistedLocale() ?? 'auto'

  const languageValue = createNode('span', {
    className: 'text-[12px] text-t2',
    text: langNames()[languagePref()],
    attrs: { 'data-language-value': '' },
  })
  const languageRow = generalRow('languageRow', languageValue)
  const languagePanel = createElement('div', 'hidden px-3.5 pb-3')
  languagePanel.setAttribute('data-language-panel', '')
  const languageSeg = createElement('div', 'flex gap-1')
  // Persisting is the source of truth: no optimistic restyle — on success
  // the page swaps its text in place (retranslate + manual refresh below);
  // a storage failure leaves the old selection untouched.
  // System ("auto") leads; every registered locale follows in registry
  // order — a new locales/<x>.ts grows the segment without touching this
  // file.
  const segLocales: Array<Locale | 'auto'> = ['auto', ...localeOptions().map((o) => o.locale)]
  for (const loc of segLocales) {
    const b = createNode('button', { className: '', text: langNames()[loc], attrs: { type: 'button' } })
    b.setAttribute('data-lang-opt', loc)
    segBtnStyle(b, languagePref() === loc)
    b.addEventListener('click', (e) => {
      e.stopPropagation()
      if (languagePref() === loc) return
      try {
        saveLanguage(loc)
        // Pure text swap — every node stays mounted, so open panels and
        // scroll position survive the switch. The scan spans document.body
        // (not this root) so anchored chrome outside the page — the sidebar
        // — swaps in the same pass; the anchor is the subscription.
        // Endonyms and the row value are not dictionary copy, so the
        // segment and value are rewritten by hand; the selection styling
        // follows the persisted choice.
        retranslate(document.body)
        const names = langNames()
        for (const sib of languageSeg.children) {
          const el = sib as HTMLElement
          const l = el.getAttribute('data-lang-opt') as Locale | 'auto'
          el.textContent = names[l]
          segBtnStyle(el, l === loc)
        }
        languageValue.textContent = names[languagePref()]
        // The 工具 panel's Web entry sub line is composite copy (no anchor),
        // so retranslate() skips it — refresh it by hand in the new locale.
        renderWebSummary()
      } catch (err) {
        toast(t('saveFailed')(err instanceof Error ? err.message : 'error'))
      }
    })
    languageSeg.appendChild(b)
  }
  languagePanel.appendChild(languageSeg)
  languageRow.row.addEventListener('click', () => {
    const open = languagePanel.classList.toggle('hidden')
    languageRow.chev.classList.toggle('rotate-90', !open)
    // toggle('hidden') resolves false when the panel just opened — reveal it.
    if (!open) languagePanel.scrollIntoView({ behavior: 'smooth', block: 'nearest' })
  })

  // The value's anchor tracks the current pref so a locale switch
  // retranslates whichever theme name is showing.
  const themeKey = (p: ThemePref): StaticKey => (p === 'system' ? 'systemTheme' : p === 'light' ? 'lightTheme' : 'darkTheme')
  const prefLabel = (p: ThemePref) => t(themeKey(p))
  const themeValue = createNode('span', { className: 'text-[12px] text-t2', ...L(themeKey(getThemePref())) })
  const themeRow = generalRow('themeRow', themeValue)
  const themePanel = createElement('div', 'hidden px-3.5 pb-3')
  const themeSeg = createElement('div', 'flex gap-1')
  for (const opt of ['system', 'light', 'dark'] as const) {
    const b = createNode('button', { className: '', ...L(themeKey(opt), { type: 'button' }) })
    b.setAttribute('data-theme-opt', opt)
    segBtnStyle(b, getThemePref() === opt)
    b.addEventListener('click', (e) => {
      e.stopPropagation()
      setThemePref(opt)
      themeValue.textContent = prefLabel(opt)
      themeValue.setAttribute('data-i18n', themeKey(opt))
      for (const sib of themeSeg.children) {
        const el = sib as HTMLElement
        segBtnStyle(el, el.getAttribute('data-theme-opt') === opt)
      }
    })
    themeSeg.appendChild(b)
  }
  themePanel.appendChild(themeSeg)
  themeRow.row.addEventListener('click', () => {
    const open = themePanel.classList.toggle('hidden')
    themeRow.chev.classList.toggle('rotate-90', !open)
    // toggle('hidden') resolves false when the panel just opened — reveal it.
    if (!open) themePanel.scrollIntoView({ behavior: 'smooth', block: 'nearest' })
  })

  const hljsLabel = () => HLJS_THEMES.find((t) => t.key === getSavedHljsTheme())?.label ?? getSavedHljsTheme()
  const hljsValue = createNode('span', { className: 'text-[12px] text-t2', text: hljsLabel() })
  const hljsRow = generalRow('highlightsRow', hljsValue)
  const hljsPanel = createElement('div', 'hidden px-3.5 pb-3 grid grid-cols-2 gap-1.5')
  hljsPanel.setAttribute('data-hljs-panel', '')
  for (const t of HLJS_THEMES) {
    const chip = createNode('button', {
      className:
        'py-1.5 text-[11px] rounded-lg cursor-pointer border truncate ' +
        (t.key === getSavedHljsTheme()
          ? 'text-blue border-blue/40 bg-blue/10'
          : 'bg-ink3 text-t2 border-transparent'),
      text: t.label,
      attrs: { type: 'button', 'data-hljs-opt': t.key },
    })
    chip.addEventListener('click', (e) => {
      e.stopPropagation()
      saveHljsTheme(t.key)
      applyHljsTheme(t.key, getResolvedTheme() === 'dark')
      hljsValue.textContent = t.label
      for (const sib of hljsPanel.children) {
        const el = sib as HTMLElement
        el.className =
          'py-1.5 text-[11px] rounded-lg cursor-pointer border truncate ' +
          (el.getAttribute('data-hljs-opt') === t.key
            ? 'text-blue border-blue/40 bg-blue/10'
            : 'bg-ink3 text-t2 border-transparent')
      }
    })
    hljsPanel.appendChild(chip)
  }
  hljsRow.row.addEventListener('click', () => {
    const open = hljsPanel.classList.toggle('hidden')
    hljsRow.chev.classList.toggle('rotate-90', !open)
    // toggle('hidden') resolves false when the panel just opened — reveal it.
    if (!open) hljsPanel.scrollIntoView({ behavior: 'smooth', block: 'nearest' })
  })

  // ------------------------------------------------------ config files row
  // GENERAL's fifth row (prototype: right after Highlights). The panel lists
  // the daemon's config sources with a synced/stale/builtin mark, a row click
  // expands the read-only file in place, and the CTA reuses the full
  // two-phase reload (plugins included) — the per-source rows, re-read after
  // the POST, ARE the report; only failed rows and an abort's err line are
  // spelled out separately.
  const RELOAD_SCOPE_KEY: Record<Exclude<ReloadScope, ''>, StaticKey> = {
    global: 'configScopeGlobal',
    project: 'configScopeProject',
    memory: 'configScopeMemory',
  }
  const RELOAD_STATE_KEY: Record<ReloadSourceState, StaticKey> = {
    synced: 'configStateSynced',
    stale: 'configStateStale',
    builtin: 'configStateBuiltin',
    missing: 'configStateMissing',
  }
  const reloadMeta = createNode('span', {
    className: 'text-[12px] text-t2',
    text: '…',
    attrs: { 'data-reload-meta': '' },
  })
  const reloadRow = generalRow('configFilesRow', reloadMeta)
  reloadRow.row.setAttribute('data-reload-row', '')
  const reloadPanel = createElement('div', 'hidden px-3.5 pb-3')
  reloadPanel.setAttribute('data-reload-panel', '')
  const reloadFileList = createElement('div', '')
  const reloadBtn = createNode('button', {
    // iOS-style action row: full-width centered blue text under the list,
    // hairline on top, no box — the user's pick over sm outline (A–E
    // variants in artifacts/settings-reload-button-variants.html).
    className:
      'block w-full pt-3 pb-1 text-[13px] font-medium text-blue text-center cursor-pointer border-t border-hairline disabled:opacity-50',
    ...L('configReloadBtn', { type: 'button', 'data-config-reload': '' }),
  }) as HTMLButtonElement
  const reloadOutcome = createElement('div', 'hidden mt-2')
  reloadOutcome.setAttribute('data-config-report', '')
  const reloadBanner = createNode('div', {
    className: 'text-xs leading-relaxed',
    attrs: { 'data-config-banner': '' },
  })
  const reloadErrLine = createNode('div', {
    className: 'hidden font-mono text-[11px] text-red mt-1 break-words',
    attrs: { 'data-config-err': '' },
  })
  const reloadFailRows = createElement('div', '')
  reloadOutcome.append(reloadBanner, reloadErrLine, reloadFailRows)
  reloadPanel.append(reloadFileList, reloadBtn, reloadOutcome)

  let reloadStatusSeq = 0
  const reloadContentSeqs = new Map<string, number>()
  let reloadInFlight = false
  let reloadDoneTimer: number | undefined

  const renderReloadMeta = (kind: 'stale' | 'synced' | 'unknown', n = 0) => {
    reloadMeta.className = 'text-[12px] ' + (kind === 'stale' ? 'text-amber' : 'text-t2')
    if (kind === 'stale') {
      reloadMeta.textContent = t('configPendingCount')(n)
      reloadMeta.setAttribute('data-i18n', 'configPendingCount')
      reloadMeta.setAttribute('data-i18n-arg', String(n))
      return
    }
    reloadMeta.removeAttribute('data-i18n-arg')
    const key: StaticKey = kind === 'synced' ? 'configStateSynced' : 'configStateUnknown'
    reloadMeta.textContent = t(key)
    reloadMeta.setAttribute('data-i18n', key)
  }

  const reloadStateEl = (state: ReloadSourceState) => {
    const key = RELOAD_STATE_KEY[state]
    if (state === 'builtin' || state === 'missing') {
      return createNode('span', {
        className: 'ml-auto text-[11px] text-t3 whitespace-nowrap',
        ...L(key, { 'data-reload-state-label': '' }),
      })
    }
    const stale = state === 'stale'
    const el = createElement(
      'span',
      'ml-auto flex items-center gap-1.5 text-[11px] whitespace-nowrap ' + (stale ? 'text-amber' : 'text-t3'),
    )
    el.append(
      createElement('span', 'w-[6px] h-[6px] rounded-full flex-none ' + (stale ? 'bg-amber' : 'bg-green')),
      createNode('span', { ...L(key, { 'data-reload-state-label': '' }) }),
    )
    return el
  }

  // The skills row has no file body: its view is the delta against the loaded
  // baseline — an amber dot + amber name + level chip per skill that moved,
  // one muted count line for everything else. Nothing synced means nothing but
  // that count line.
  const skillsDeltaEl = (d: ReloadSkillsDelta): DocumentFragment => {
    const frag = document.createDocumentFragment()
    for (const s of d.changed) {
      const line = createElement('div', 'flex items-center gap-2 py-1')
      line.setAttribute('data-skill-delta', s.name)
      line.append(
        createElement('span', 'w-[6px] h-[6px] rounded-full flex-none bg-amber'),
        createNode('span', { className: 'text-[12px] text-amber', text: s.name }),
        createNode('span', {
          className:
            'text-[10px] text-t3 bg-ink3 border border-hairline rounded px-1.5 py-px whitespace-nowrap',
          ...L(RELOAD_SCOPE_KEY[s.scope], { 'data-reload-scope': '' }),
        }),
      )
      frag.append(line)
    }
    const summaryLine = (key: 'configSkillsUnchanged' | 'configSkillsSynced', n: number) => {
      const el = createElement('div', 'text-[11px] text-t3 pt-1')
      el.setAttribute('data-skill-summary', '')
      el.setAttribute('data-i18n', key)
      el.setAttribute('data-i18n-arg', String(n))
      el.textContent = t(key)(n)
      return el
    }
    if (d.changed.length > 0) {
      if (d.unchanged > 0) frag.append(summaryLine('configSkillsUnchanged', d.unchanged))
    } else {
      frag.append(summaryLine('configSkillsSynced', d.total))
    }
    return frag
  }

  const loadReloadContent = async (id: string, view: HTMLElement) => {
    const seq = (reloadContentSeqs.get(id) ?? 0) + 1
    reloadContentSeqs.set(id, seq)
    view.textContent = '…'
    try {
      const c = await fetchReloadContent(id)
      if (seq !== reloadContentSeqs.get(id)) return
      if (c.skills) {
        view.replaceChildren(skillsDeltaEl(c.skills))
        return
      }
      // textContent only: file bytes never reach innerHTML.
      view.textContent =
        c.state === 'builtin'
          ? t('configBuiltinHint') + '\n\n' + c.content
          : c.content === ''
            ? t('configContentMissing')
            : c.content
    } catch (err) {
      if (seq !== reloadContentSeqs.get(id)) return
      view.textContent = t('loadFailed')(err instanceof Error ? err.message : String(err))
    }
  }

  const renderReloadStatus = (st: ReloadStatus) => {
    reloadFileList.replaceChildren()
    for (const s of st.sources) {
      const wrap = createElement('div', 'border-b border-hairline last:border-b-0')
      const row = createElement('div', 'flex items-center gap-3 py-2.5 cursor-pointer select-none')
      row.setAttribute('data-reload-file', s.id)
      row.setAttribute('data-reload-state', s.state)
      row.title = s.paths.join('\n')
      const view = createNode('pre', {
        className:
          'hidden mt-0.5 mb-2.5 bg-ink3 border border-hairline rounded-lg px-2.5 py-2 font-mono text-[11px] leading-relaxed text-t2 whitespace-pre-wrap break-words max-h-[200px] overflow-auto',
        attrs: { 'data-reload-view': s.id },
      })
      row.append(createNode('span', { className: 'font-mono text-[12px] text-t1', text: s.name }))
      // A cross-level row (skills) carries no scope: no chip at all, never an
      // empty one — the level rides on the delta entries inside the view.
      if (s.scope) {
        row.append(
          createNode('span', {
            className:
              'text-[10px] text-t3 bg-ink3 border border-hairline rounded px-1.5 py-px whitespace-nowrap',
            ...L(RELOAD_SCOPE_KEY[s.scope], { 'data-reload-scope': '' }),
          }),
        )
      }
      row.append(reloadStateEl(s.state))
      row.addEventListener('click', () => {
        const open = view.classList.toggle('hidden')
        // toggle('hidden') is false when the class was just removed — i.e.
        // the view became visible (same idiom as the hljs row above).
        if (!open) void loadReloadContent(s.id, view)
      })
      wrap.append(row, view)
      reloadFileList.append(wrap)
    }
    renderReloadMeta(st.stale > 0 ? 'stale' : 'synced', st.stale)
  }

  const refreshReloadStatus = async () => {
    const seq = ++reloadStatusSeq
    try {
      const st = await fetchReloadStatus()
      if (seq !== reloadStatusSeq) return
      renderReloadStatus(st)
    } catch {
      if (seq !== reloadStatusSeq) return
      renderReloadMeta('unknown')
    }
  }

  const renderReloadOutcome = (report: ReloadReport) => {
    reloadOutcome.classList.remove('hidden')
    reloadFailRows.replaceChildren()
    reloadErrLine.classList.add('hidden')
    const busy = report.err?.includes('already in progress') ?? false
    if (report.applied) {
      reloadBanner.className = 'text-xs leading-relaxed text-green'
      reloadBanner.textContent = t('configBannerOk')(
        report.counts.reloaded,
        report.counts.unchanged,
        report.counts.failed,
      )
    } else if (busy) {
      reloadBanner.className = 'text-xs leading-relaxed text-t2'
      reloadBanner.textContent = t('configBannerBusy')
    } else {
      reloadBanner.className = 'text-xs leading-relaxed text-red'
      reloadBanner.textContent = t('configBannerErr')(report.counts.failed)
      if (report.err) {
        reloadErrLine.classList.remove('hidden')
        reloadErrLine.textContent = report.err
      }
    }
    for (const f of report.files) {
      if (f.status !== 'failed') continue
      const row = createElement('div', 'flex items-start gap-2 py-1.5')
      row.setAttribute('data-config-file', '')
      row.setAttribute('data-config-file-status', f.status)
      const body = createElement('div', 'flex-1 min-w-0')
      body.append(createNode('div', { className: 'font-mono text-[11px] text-t1 break-all', text: f.path }))
      if (f.errLine) {
        body.append(
          createNode('span', {
            className:
              'bg-red/10 text-red font-mono text-[11px] rounded px-1.5 py-0.5 inline-block mt-1',
            text: f.errLine,
          }),
        )
      }
      row.append(body)
      reloadFailRows.append(row)
    }
  }

  // A plugin flip whose reload aborted must be seen where reload outcomes
  // live: the 配置 row is usually collapsed, so the switch handler opens it.
  const revealReloadOutcome = (report: ReloadReport) => {
    renderReloadOutcome(report)
    reloadPanel.classList.remove('hidden')
    reloadRow.chev.classList.add('rotate-90')
    reloadPanel.scrollIntoView({ behavior: 'smooth', block: 'nearest' })
  }

  const renderReloadError = (msg: string) => {
    reloadOutcome.classList.remove('hidden')
    reloadFailRows.replaceChildren()
    reloadErrLine.classList.add('hidden')
    reloadBanner.className = 'text-xs leading-relaxed text-red'
    reloadBanner.textContent = msg
  }

  reloadRow.row.addEventListener('click', () => {
    const open = reloadPanel.classList.toggle('hidden')
    reloadRow.chev.classList.toggle('rotate-90', !open)
    if (!open) {
      void refreshReloadStatus()
      reloadPanel.scrollIntoView({ behavior: 'smooth', block: 'nearest' })
    }
  })

  reloadBtn.addEventListener('click', () => {
    if (reloadInFlight) return
    reloadInFlight = true
    window.clearTimeout(reloadDoneTimer)
    reloadBtn.disabled = true
    reloadBtn.textContent = t('configReloading')
    reloadOutcome.classList.add('hidden')
    let applied = false
    postReloadConfig()
      .then((report) => {
        applied = report.applied
        renderReloadOutcome(report)
      })
      .catch((err: unknown) => {
        renderReloadError(err instanceof Error ? err.message : String(err))
      })
      .finally(() => {
        reloadBtn.disabled = false
        reloadBtn.textContent = t('configReloadBtn')
        reloadInFlight = false
        // A plugin flip changes what the shell hosts only once the reload
        // applied; an abort leaves the live set as it was.
        if (applied) opts.onPluginsChanged?.()
        void refreshReloadStatus().then(() => {
          if (!applied) return
          reloadBtn.textContent = t('configReloadedBtn')
          reloadDoneTimer = window.setTimeout(() => {
            reloadBtn.textContent = t('configReloadBtn')
          }, 1000)
        })
        // Service dots change with the reload (ReconcileAllAsync); re-read.
        void loadPlugins()
      })
  })

  // Lower half of the one home card: the GENERAL units follow the last menu
  // unit, separated by a divider like every other unit in the card.
  menuCard.append(
    divider(),
    avatarRow.row,
    avatarPanel,
    divider(),
    languageRow.row,
    languagePanel,
    divider(),
    themeRow.row,
    themePanel,
    divider(),
    hljsRow.row,
    hljsPanel,
    divider(),
    reloadRow.row,
    reloadPanel,
  )

  // ------------------------------------------------------------- SYSTEM row
  const buildValue = createNode('span', {
    className: 'truncate text-[12px] text-t2 font-mono',
    attrs: { 'data-system-build': '' },
  })
  // Restart is an inline text action, not a CTA: system-level destructive
  // actions stay quiet until armed. Resting keeps the normal text-t1 color
  // like every other label; the destructive red appears only when armed.
  // Two-tap confirm (sidebar trash precedent): first tap arms into a red
  // "confirm?" chip, disarmed after 5s; second tap fires.
  const RESTART_REST = 'ml-auto shrink-0 bg-transparent border-none px-2 py-1 rounded-lg text-[13px] font-medium text-t1 cursor-pointer'
  const RESTART_ARMED = 'ml-auto shrink-0 bg-red/10 border-none px-2 py-1 rounded-lg text-[13px] font-semibold text-red cursor-pointer'
  const restartBtn = createNode('button', {
    className: RESTART_REST,
    ...L('restartBtn', { type: 'button', 'data-restart-btn': '' }),
  }) as HTMLButtonElement
  restartBtn.disabled = true
  let restartArmed = false
  let restartDisarmTimer: ReturnType<typeof setTimeout> | null = null
  const setRestartArmed = (on: boolean) => {
    restartArmed = on
    if (restartDisarmTimer) { clearTimeout(restartDisarmTimer); restartDisarmTimer = null }
    restartBtn.className = on ? RESTART_ARMED : RESTART_REST
    // The wholesale write above drops the dim class the refresh just added
    // when a busy turn disarms in the same tick — a disabled button must
    // stay visibly disabled, so re-assert the dim from live state.
    restartBtn.classList.toggle('opacity-40', restartBtn.disabled)
    if (on) {
      // Drop the data-i18n anchor while armed: a live locale switch must
      // not rewrite the armed label back to the resting one.
      restartBtn.removeAttribute('data-i18n')
      restartBtn.textContent = t('restartConfirmArm')
      restartDisarmTimer = setTimeout(() => setRestartArmed(false), 5000)
    } else {
      restartBtn.setAttribute('data-i18n', 'restartBtn')
      restartBtn.textContent = t('restartBtn')
    }
  }
  // One row inside the GENERAL card: label + build left, restart right —
  // no standalone system card. Stays mounted even when this platform cannot
  // upgrade: the restart action renders disabled instead of the line
  // vanishing between platforms.
  const systemRow = createElement('div', 'flex items-center gap-2 px-3.5 py-3 select-none')
  systemRow.setAttribute('data-system-row', '')
  systemRow.append(
    createNode('span', { className: 'text-[13px] font-medium', ...L('buildRow') }),
    buildValue,
    restartBtn,
  )
  // Long-press the build value to copy it. The clipboard API is the primary
  // path (https entrances); the execCommand fallback keeps the gesture
  // working inside the Android WebView on http where navigator.clipboard is
  // undefined — a long-press counts as the required user activation.
  const copyBuild = () => {
    const text = buildValue.textContent ?? ''
    if (navigator.clipboard) {
      navigator.clipboard
        .writeText(text)
        .then(() => toast(t('appLogCopied')))
        .catch(() => toast(t('appLogCopyFailed')))
      return
    }
    const scratch = document.createElement('textarea')
    scratch.value = text
    scratch.style.position = 'fixed'
    scratch.style.opacity = '0'
    document.body.appendChild(scratch)
    scratch.select()
    const ok = document.execCommand('copy')
    scratch.remove()
    toast(ok ? t('appLogCopied') : t('appLogCopyFailed'))
  }
  let buildPressTimer: ReturnType<typeof setTimeout> | null = null
  const cancelBuildPress = () => {
    if (buildPressTimer) {
      clearTimeout(buildPressTimer)
      buildPressTimer = null
    }
  }
  buildValue.addEventListener('pointerdown', () => {
    cancelBuildPress()
    buildPressTimer = setTimeout(() => {
      buildPressTimer = null
      copyBuild()
    }, 500)
  })
  buildValue.addEventListener('pointerup', cancelBuildPress)
  buildValue.addEventListener('pointercancel', cancelBuildPress)
  // The WebView's long-press text-selection menu must not fight ours.
  buildValue.addEventListener('contextmenu', (e) => e.preventDefault())

  // Network/parsing errors deliberately leave the last values in place —
  // the daemon is briefly down exactly when this poll matters most (the
  // handover window), and stale version text beats a blank card.
  const refreshSystem = async () => {
    try {
      const body = await fetchAdminState()
      buildValue.textContent = body.build
      // Busy, an attempt already in flight, and platform-unsupported disable
      // silently — the simplest truthful state. A refusal WITH a reason code
      // stays clickable: the click surfaces the localized refusal through the
      // status capsule. Supervised Android daemons report upgradable=false
      // (no tableflip) but restart via the GBotNative bridge — keep the
      // button alive.
      restartBtn.disabled = body.busy || body.phase === 'upgrading' ||
        (!body.upgradable && !body.reason && !nativeRestartAvailable())
      restartBtn.classList.toggle('opacity-40', restartBtn.disabled)
      // A state turn that disables the button also disarms — never show a
      // red "confirm?" label on a button that cannot fire.
      if (restartBtn.disabled && restartArmed) setRestartArmed(false)
    } catch {
      // keep last known values
    }
  }

  restartBtn.addEventListener('click', async () => {
    if (restartBtn.disabled) return
    if (!restartArmed) {
      setRestartArmed(true)
      return
    }
    setRestartArmed(false)
    try {
      const { status, error, reason } = await postRestart()
      if (status === 202) {
        // Arm upgrade mode before the 1012 arrives: capsule + fast
        // reconnect are then already in place when the socket drops.
        markUpgrading()
        void pollUpgradeOutcome(refreshSystem)
      } else if (status === 409) {
        // Race: busy arrived after the GET. The refresh disables the
        // button; no notice — the state itself is the message.
        await refreshSystem()
      } else if (status === 501) {
        refuseUpgrade(reason ?? '', error ?? '')
      } else {
        toast(t('restartFailed'))
      }
    } catch {
      toast(t('restartFailed'))
    }
  })

  // Bottom cancel/save row shared by the remote-endpoint and desktop detail
  // forms below and the web/provider screens further down. A const binding
  // cannot be called before its line runs, so it sits above the first user.
  const btnRow = (a: HTMLElement, b: HTMLElement) => {
    const row = createElement('div', 'flex gap-2 px-3')
    row.append(a, b)
    return row
  }

  // ------------------------------------------------------------ remote endpoints
  // Row list + detail form for the header's target-switch popup. WHERE the
  // list lives is the store's concern — Android prefs through the bridge,
  // this origin's localStorage in a browser — so the daemon
  // API is never involved and the rows render everywhere. Same drill-in
  // idiom as the provider cards: the master list shows one row per
  // endpoint; a row (or the add action) opens a detail form whose save
  // persists the WHOLE list through the store.
  const targetStore = createTargetStore()

  // remoteEditIndex is the remotes[] index behind the open detail form,
  // or -1 for the add flow.
  let remoteEditIndex = -1

  // Master list — one clickable row per endpoint inside the 远程端点 panel
  // (name over the mono address, then ›). The name renders VERBATIM: a
  // blank or host-echoing stored name is never rewritten here — the
  // host:port subtitle always disambiguates.
  const remoteList = createElement('div', '')
  remoteList.setAttribute('data-remote-list', '')
  const renderRemoteList = () => {
    remoteList.replaceChildren()
    remotes.forEach((r, i) => {
      const wrap = createElement('div', 'border-b border-hairline last:border-b-0')
      const entry = createNode('div', {
        className: 'flex items-center gap-2 py-2.5 cursor-pointer select-none',
        attrs: { 'data-remote-entry': '' },
      })
      const titles = createElement('div', 'min-w-0 flex-1')
      titles.append(
        createNode('div', { className: 'text-[13px] font-medium', text: r.name }),
        createNode('div', {
          className: 'text-[11px] text-t3 font-mono mt-px truncate',
          text: `${r.host}:${r.port}`,
        }),
      )
      entry.append(titles, createNode('span', { className: 'text-t3 text-[13px] leading-none transition-transform', text: '›' }))
      entry.addEventListener('click', () => openRemoteForm(i))
      wrap.appendChild(entry)
      remoteList.appendChild(wrap)
    })
    renderMenuValues()
  }

  // Master-style add row: plus icon + blue label, left-aligned flush with the
  // entries — the centered 重载-style action row is a GENERAL-card idiom, not
  // a panel one.
  const remoteAddBtn = createNode('div', {
    className: 'flex items-center gap-1.5 py-2.5 text-[13px] text-blue cursor-pointer select-none',
    attrs: { 'data-remote-add': '' },
  })
  remoteAddBtn.append(renderIcon('plus', { size: 16 }), createNode('span', L('remoteAdd')))

  // Detail form — opens in place of the list, same drill-in idiom as the
  // provider edit screen: a back affordance + title, then the fields.
  const remoteForm = createElement('div', 'hidden')
  remoteForm.setAttribute('data-remote-form', '')
  const remoteBackBtn = createNode('div', {
    className: 'w-8 h-8 -ml-1.5 rounded-lg flex items-center justify-center text-t2 cursor-pointer select-none',
    attrs: { 'data-remote-back': '', role: 'button', 'aria-label': t('settingsBack') },
  })
  remoteBackBtn.append(renderIcon('chevron-left'))
  const remoteFormHead = createElement('div', 'flex items-center gap-1 px-2 pt-1.5')
  remoteFormHead.append(remoteBackBtn, createNode('div', { className: 'text-[13px] font-semibold flex-1', ...L('remoteSection') }))

  const remoteField = (labelKey: StaticKey, attrs: Record<string, string>) => {
    const wrap = createElement('div', 'px-3 pt-2')
    wrap.append(
      createNode('label', { className: 'block text-[11px] text-t2 mb-1.5', ...L(labelKey) }),
      createNode('input', {
        className:
          'w-full px-3 py-2.5 bg-ink3 border border-hairline rounded-xl text-t1 text-[13px] font-mono outline-none focus:border-blue/40',
        props: { type: 'text', spellcheck: false },
        attrs,
      }),
    )
    return { wrap, input: wrap.querySelector('input') as HTMLInputElement }
  }
  const remoteNameField = remoteField('remoteNameLabel', { 'data-remote-name': '' })
  const remoteHostField = remoteField('remoteHostLabel', { 'data-remote-host': '' })
  const remotePortField = remoteField('remotePortLabel', { 'data-remote-port': '' })

  const remoteDeleteBtn = createNode('div', {
    className: 'text-[11px] text-red/85 text-center pt-2.5 cursor-pointer select-none',
    ...L('remoteDelete', { 'data-remote-delete': '' }),
  })

  const remoteCancelBtn = createTextButton({
    text: t('cancelBtn'),
    labelKey: 'cancelBtn',
    variant: 'ghost',
    size: 'sm',
    className: 'flex-1 py-2.5 rounded-xl text-[13px] font-semibold border border-hairline px-0',
  })
  remoteCancelBtn.setAttribute('data-remote-cancel', '')
  remoteCancelBtn.setAttribute('data-i18n', 'cancelBtn')
  const remoteSaveBtn = createTextButton({
    text: t('saveBtn'),
    labelKey: 'saveBtn',
    variant: 'primary',
    size: 'sm',
    className: 'flex-[2] py-2.5 rounded-xl text-[13px] font-semibold border border-blue/35 bg-blue/15 px-0',
  })
  remoteSaveBtn.setAttribute('data-remote-save', '')
  remoteSaveBtn.setAttribute('data-i18n', 'saveBtn')

  const showRemoteForm = (open: boolean) => {
    remoteList.classList.toggle('hidden', open)
    remoteAddBtn.classList.toggle('hidden', open)
    remoteForm.classList.toggle('hidden', !open)
    if (open) root.scrollTop = 0
  }

  const openRemoteForm = (index: number) => {
    remoteEditIndex = index
    const src = index >= 0 ? remotes[index] : { name: '', host: '', port: '' }
    remoteNameField.input.value = src.name
    remoteHostField.input.value = src.host
    remotePortField.input.value = src.port
    remoteDeleteBtn.classList.toggle('hidden', index < 0)
    showRemoteForm(true)
    remoteForm.scrollIntoView({ behavior: 'smooth', block: 'nearest' })
  }
  remoteBackBtn.addEventListener('click', () => showRemoteForm(false))
  remoteCancelBtn.addEventListener('click', () => showRemoteForm(false))
  remoteAddBtn.addEventListener('click', () => openRemoteForm(-1))

  // One save persists the WHOLE list (both backends are whole-list). A save
  // that did not land returns early — a bridge rejection (Kotlin toasted the
  // reason) or a storage failure (toasted here) — so the saved toast and the
  // form close never run.
  const persistRemotes = (next: typeof remotes): void => {
    const payload = next.map((r) => ({
      name: r.name,
      host: r.host,
      port: Number.parseInt(r.port, 10),
    }))
    let ok: boolean
    try {
      ok = targetStore.save(payload)
    } catch {
      toast(t('remoteSaveFailed'))
      return
    }
    if (!ok) return // the bridge toasted its own reason
    remotes = next
    renderRemoteList()
    showRemoteForm(false)
    toast(t('remoteSaved'))
  }

  remoteSaveBtn.addEventListener('click', () => {
    // Per-entry rules first, then cross-entry name uniqueness — the first
    // offender toasts and aborts (Kotlin re-validates as the backstop).
    const name = remoteNameField.input.value.trim()
    const host = remoteHostField.input.value.trim()
    const port = Number.parseInt(remotePortField.input.value.trim(), 10)
    if (!name) {
      toast(t('remoteNameRequired'))
      return
    }
    if (!host) {
      toast(t('remoteHostRequired'))
      return
    }
    // Mirror Kotlin's charset rule so the likeliest paste (a full URL) gets
    // an i18n toast here instead of the hardcoded-Chinese backstop there.
    // Full-origin hosts (http(s)://…) carry their own scheme — the port may
    // live in the string or be merged from the field at navigation time; the
    // colon/slash ban applies to bare hostnames only.
    if (/\s/.test(host) || (!/^https?:\/\//.test(host) && (host.includes('/') || host.includes(':')))) {
      toast(t('remoteHostInvalid'))
      return
    }
    if (!Number.isInteger(port) || port < 1 || port > 65535) {
      toast(t('remotePortInvalid'))
      return
    }
    const next = [...remotes]
    const entry = { name, host, port: String(port) }
    if (remoteEditIndex >= 0) next[remoteEditIndex] = entry
    else next.push(entry)
    if (new Set(next.map((r) => r.name)).size !== next.length) {
      toast(t('remoteNameUnique'))
      return
    }
    persistRemotes(next)
  })

  remoteDeleteBtn.addEventListener('click', () => {
    if (remoteEditIndex < 0) return
    persistRemotes(remotes.filter((_, i) => i !== remoteEditIndex))
  })

  const remoteBtnRow = btnRow(remoteCancelBtn, remoteSaveBtn)
  remoteBtnRow.classList.add('mt-1', 'mb-2.5')
  remoteForm.append(
    remoteFormHead,
    remoteNameField.wrap,
    remoteHostField.wrap,
    remotePortField.wrap,
    remoteDeleteBtn,
    remoteBtnRow,
  )
  remotePanel.append(remoteList, remoteAddBtn, remoteForm)

  // Prefill from the store's raw list (sync, JSON array string, '[]' on both
  // backends when nothing is saved). A malformed payload — unparseable, or
  // valid JSON that is not an array (no .map) — leaves an empty list; the
  // card is still usable via +.
  try {
    const parsed = JSON.parse(targetStore.rawList()) as {
      name?: string
      host?: string
      port?: number
    }[]
    remotes = parsed.map((e) => ({
      name: e.name ?? '',
      host: e.host ?? '',
      port: e.port === undefined ? '' : String(e.port),
    }))
  } catch {
    remotes = []
  }
  renderRemoteList()

  // --------------------------------------------------------- remote desktop
  // Settings-managed VNC device list persisted through the daemon's
  // /api/settings/remotedesktop surface. Same row-list + drill-in idiom as
  // the remote endpoints above, but the daemon is the source of truth, so
  // the section renders everywhere (not Android-bridge-gated).
  let deviceEditIndex = -1

  const rdList = createElement('div', '')
  rdList.setAttribute('data-rd-list', '')
  const renderDeviceList = () => {
    rdList.replaceChildren()
    devicesState.forEach((d, i) => {
      const wrap = createElement('div', 'border-b border-hairline last:border-b-0')
      const entry = createNode('div', {
        className: 'flex items-center gap-2 py-2.5 cursor-pointer select-none',
        attrs: { 'data-rd-entry': '' },
      })
      const titles = createElement('div', 'min-w-0 flex-1')
      titles.append(
        createNode('div', { className: 'text-[13px] font-medium', text: d.name }),
        createNode('div', { className: 'text-[11px] text-t3 font-mono mt-px truncate', text: d.addr }),
      )
      entry.append(titles, createNode('span', { className: 'text-t3 text-[13px] leading-none transition-transform', text: '›' }))
      entry.addEventListener('click', () => openDeviceForm(i))
      wrap.appendChild(entry)
      rdList.appendChild(wrap)
    })
    renderMenuValues()
  }

  // Master-style add row — the remote endpoints panel's, left-aligned.
  const rdAddBtn = createNode('div', {
    className: 'flex items-center gap-1.5 py-2.5 text-[13px] text-blue cursor-pointer select-none',
    attrs: { 'data-rd-add': '' },
  })
  rdAddBtn.append(renderIcon('plus', { size: 16 }), createNode('span', L('rdAdd')))

  // Drill-in form — same shape as the remote-endpoints detail form.
  const rdForm = createElement('div', 'hidden')
  rdForm.setAttribute('data-rd-form', '')
  const rdBackBtn = createNode('div', {
    className: 'w-8 h-8 -ml-1.5 rounded-lg flex items-center justify-center text-t2 cursor-pointer select-none',
    attrs: { 'data-rd-back': '', role: 'button', 'aria-label': t('settingsBack') },
  })
  rdBackBtn.append(renderIcon('chevron-left'))
  const rdFormHead = createElement('div', 'flex items-center gap-1 px-2 pt-1.5')
  rdFormHead.append(rdBackBtn, createNode('div', { className: 'text-[13px] font-semibold flex-1', ...L('rdEditTitle') }))

  const rdField = (labelKey: StaticKey, attrs: Record<string, string>, type = 'text') => {
    const wrap = createElement('div', 'px-3 pt-2')
    wrap.append(
      createNode('label', { className: 'block text-[11px] text-t2 mb-1.5', ...L(labelKey) }),
      createNode('input', {
        className:
          'w-full px-3 py-2.5 bg-ink3 border border-hairline rounded-xl text-t1 text-[13px] font-mono outline-none focus:border-blue/40',
        props: { type, spellcheck: false, autocomplete: type === 'password' ? 'new-password' : 'off' },
        attrs,
      }),
    )
    return { wrap, input: wrap.querySelector('input') as HTMLInputElement }
  }
  const rdNameField = rdField('rdNameLabel', { 'data-rd-name': '' })
  const rdPassField = rdField('rdPassLabel', { 'data-rd-pass': '' }, 'password')

  // The addr label row doubles as the probe result line (provider URL field
  // idiom); the test trigger sits at the input's trailing end.
  const rdTestResult = createNode('span', {
    className: 'text-[11px] text-t3',
    attrs: { 'data-rd-test-result': '' },
  })
  const rdAddrLabelRow = createElement('div', 'flex items-baseline mb-1.5')
  rdAddrLabelRow.append(
    createNode('span', { className: 'flex-1 text-[11px] text-t2', ...L('rdAddrLabel') }),
    rdTestResult,
  )
  const rdAddrInput = createNode('input', {
    className:
      'w-full px-3 py-2.5 bg-ink3 border border-hairline rounded-xl text-t1 text-[13px] font-mono outline-none focus:border-blue/40',
    props: { type: 'text', spellcheck: false },
    attrs: { 'data-rd-addr': '' },
  }) as HTMLInputElement
  const rdTestBtn = createTextButton({
    text: t('testBtn'),
    labelKey: 'testBtn',
    variant: 'link',
    size: 'sm',
    className: 'text-blue text-[13px] font-medium px-1.5 shrink-0 cursor-pointer bg-transparent border-none',
  })
  rdTestBtn.setAttribute('data-rd-test', '')
  rdTestBtn.setAttribute('data-i18n', 'testBtn')
  const rdAddrRow = createElement('div', 'flex items-center gap-1')
  rdAddrRow.append(rdAddrInput, rdTestBtn)
  const rdAddrWrap = createElement('div', 'px-3 pt-2')
  rdAddrWrap.append(rdAddrLabelRow, rdAddrRow)

  const rdDeleteBtn = createNode('div', {
    className: 'text-[11px] text-red/85 text-center pt-2.5 cursor-pointer select-none',
    ...L('remoteDelete', { 'data-rd-delete': '' }),
  })

  const rdCancelBtn = createTextButton({
    text: t('cancelBtn'),
    labelKey: 'cancelBtn',
    variant: 'ghost',
    size: 'sm',
    className: 'flex-1 py-2.5 rounded-xl text-[13px] font-semibold border border-hairline px-0',
  })
  rdCancelBtn.setAttribute('data-rd-cancel', '')
  rdCancelBtn.setAttribute('data-i18n', 'cancelBtn')
  const rdSaveBtn = createTextButton({
    text: t('saveBtn'),
    labelKey: 'saveBtn',
    variant: 'primary',
    size: 'sm',
    className: 'flex-[2] py-2.5 rounded-xl text-[13px] font-semibold border border-blue/35 bg-blue/15 px-0',
  })
  rdSaveBtn.setAttribute('data-rd-save', '')
  rdSaveBtn.setAttribute('data-i18n', 'saveBtn')

  const showDeviceForm = (open: boolean) => {
    rdList.classList.toggle('hidden', open)
    rdAddBtn.classList.toggle('hidden', open)
    rdForm.classList.toggle('hidden', !open)
    if (open) rdForm.scrollIntoView({ behavior: 'smooth', block: 'nearest' })
  }

  const openDeviceForm = (index: number) => {
    deviceEditIndex = index
    const src = index >= 0 ? devicesState[index] : { name: '', addr: '', pass: '' }
    rdNameField.input.value = src.name
    rdAddrInput.value = src.addr
    rdPassField.input.value = src.pass ?? ''
    rdDeleteBtn.classList.toggle('hidden', index < 0)
    rdTestResult.replaceChildren()
    rdTestResult.className = 'text-[11px] text-t3'
    showDeviceForm(true)
  }
  rdBackBtn.addEventListener('click', () => showDeviceForm(false))
  rdCancelBtn.addEventListener('click', () => showDeviceForm(false))
  rdAddBtn.addEventListener('click', () => openDeviceForm(-1))

  // One save persists the WHOLE list — the PUT replaces desktops.
  const persistDevices = async (next: RemoteDevice[]) => {
    try {
      await saveRemoteDevices(next)
      devicesState = next
      renderDeviceList()
      showDeviceForm(false)
      toast(t('remoteSaved'))
    } catch (e) {
      // Form stays open — the user's edits survive for a retry.
      toast(t('saveFailed')((e as Error).message))
    }
  }

  rdSaveBtn.addEventListener('click', () => {
    const name = rdNameField.input.value.trim()
    const addr = rdAddrInput.value.trim()
    if (!name) {
      toast(t('remoteNameRequired'))
      return
    }
    if (!addr) {
      toast(t('rdAddrRequired'))
      return
    }
    const next = [...devicesState]
    const entry = { name, addr, pass: rdPassField.input.value }
    if (deviceEditIndex >= 0) next[deviceEditIndex] = entry
    else next.push(entry)
    if (new Set(next.map((d) => d.name)).size !== next.length) {
      toast(t('remoteNameUnique'))
      return
    }
    void persistDevices(next)
  })

  rdDeleteBtn.addEventListener('click', () => {
    if (deviceEditIndex < 0) return
    void persistDevices(devicesState.filter((_, i) => i !== deviceEditIndex))
  })

  const rdBtnRow = btnRow(rdCancelBtn, rdSaveBtn)
  rdBtnRow.classList.add('mt-1', 'mb-2.5')
  rdForm.append(
    rdFormHead,
    rdNameField.wrap,
    rdAddrWrap,
    rdPassField.wrap,
    rdDeleteBtn,
    rdBtnRow,
  )
  desktopPanel.append(rdList, rdAddBtn, rdForm)

  rdTestBtn.addEventListener('click', () => {
    rdTestResult.replaceChildren()
    rdTestBtn.textContent = '…'
    rdTestResult.textContent = t('rdTesting')
    void (async () => {
      try {
        const res = await testRemoteDevice(rdAddrInput.value.trim(), rdPassField.input.value)
        if (res.ok) {
          rdTestResult.className = 'text-[11px] text-green'
          rdTestResult.textContent = `✓ ${res.latencyMs ?? 0}ms`
        } else {
          rdTestResult.className = 'text-[11px] text-red'
          rdTestResult.textContent = `✗ ${res.error ?? 'failed'}`
        }
      } catch (err) {
        // daemon restarting → connection refused: fetch rejects, no HTTP status
        rdTestResult.className = 'text-[11px] text-red'
        rdTestResult.textContent = `✗ ${err instanceof Error ? err.message : 'network error'}`
      } finally {
        rdTestBtn.textContent = t('testBtn')
      }
    })()
  })

  // --------------------------------------------------------------- app logs
  // Read-only view into the host shell's app-side log buffer. Two shells
  // expose it: the Android APK through a synchronous JavascriptInterface
  // (GBotAppLogs, AppLogsBridge.BRIDGE_NAME), the Windows desktop shell
  // through the postMessage pull channel (desktop_applog.ts). In a plain
  // browser neither exists and the card keeps its daemon-log tabs only.
  const APP_LOGS_BRIDGE = 'GBotAppLogs'
  interface AppLogsBridge {
    tail: (n: number) => string
    clear: () => void
  }
  const appLogsBridge = (): AppLogsBridge | undefined =>
    (window as unknown as Record<string, AppLogsBridge | undefined>)[APP_LOGS_BRIDGE]
  // The APK path wins when both shapes are present: its WebView2 injects
  // window.chrome.webview as a side effect, and isDesktopShell() vetoes the
  // APK through GBotVoice anyway.
  type AppLogSource =
    | { kind: 'android'; bridge: AppLogsBridge }
    | { kind: 'desktop'; logs: DesktopAppLogs }
  const appLogSource = (): AppLogSource | undefined => {
    const bridge = appLogsBridge()
    if (bridge) return { kind: 'android', bridge }
    const logs = desktopAppLogs()
    if (logs) return { kind: 'desktop', logs }
    return undefined
  }

  const appLogHead = createElement(
    'div',
    'menu-row w-full flex items-center gap-2 rounded-lg text-left px-3.5 py-3 cursor-pointer select-none hover:bg-ink3/30',
  )
  appLogHead.setAttribute('data-applog-row', '')
  const appLogChev = createNode('span', { className: 'text-t3 text-[15px] leading-none transition-transform', text: '›' })
  appLogHead.append(
    createNode('span', { className: 'text-[13px] font-medium flex-1', ...L('appLogRow') }),
    appLogChev,
  )
  // Panel content is rebuilt on EVERY open: no i18n anchors inside, so a
  // live language switch is picked up by the next open (and stale DOM never
  // lingers when the buffer changed while collapsed).
  const appLogPanel = createElement('div', 'hidden border-t border-hairline')
  appLogPanel.setAttribute('data-applog-panel', '')
  // Unified logs viewer, 3 tabs sharing one body + copy button:
  //   app  — the host shell's app log: Android bridge (sync) or the desktop
  //          pull channel (async, desktop_applog.ts)
  //   wui  — this WebView's console ring buffer (log.ts)
  //   gbot — daemon gbot.log tail via GET /api/logs (async)
  // Without a host shell there is no app tab and the daemon log is default.
  type AppLogTab = 'app' | 'wui' | 'gbot'
  let activeLogTab: AppLogTab = 'app'
  let gbotFetchSeq = 0
  // The app tab's own stale token: a desktop pull answered after the user
  // switched tabs (or reopened the panel, which pulls afresh) must not
  // overwrite what is on screen.
  let appPullSeq = 0
  // Content of the ACTIVE tab — the copy button always ships this.
  let appLogText = ''

  const renderAppLogPanel = () => {
    appLogPanel.replaceChildren()
    const source = appLogSource()
    // Default tab follows the host: the freshest shell buffer when there is
    // one, the daemon log otherwise.
    activeLogTab = source ? 'app' : 'gbot'
    appLogText = ''

    // Tab row (left) + copy icon (right) share one row; tabs are literal
    // technical labels (app/wui/gbot), so they read the same in every locale.
    const tabsRow = createElement('div', 'flex items-center gap-2.5')
    tabsRow.setAttribute('data-applog-tabs', '')
    const actions = createElement('div', 'flex items-center justify-between px-3.5 pt-2 pb-1.5')
    const copyBtn = createNode('span', {
      className: 'text-t3 hover:text-t1 cursor-pointer select-none p-1 -m-1',
      attrs: { 'data-applog-copy': '', 'aria-label': t('appLogCopy') },
    })
    copyBtn.appendChild(renderIcon('copy', { size: 14 }))

    const body = createElement(
      'div',
      'max-h-[280px] overflow-y-auto px-3.5 py-2 font-mono text-[10px] leading-relaxed text-t2',
    )
    body.setAttribute('data-applog-lines', '')

    const tabKeys: Array<readonly [AppLogTab, StaticKey]> = source
      ? [
          ['app', 'appLogTabApp'],
          ['wui', 'appLogTabWui'],
          ['gbot', 'appLogTabGbot'],
        ]
      : [
          ['wui', 'appLogTabWui'],
          ['gbot', 'appLogTabGbot'],
        ]
    const setActiveTabStyles = () => {
      for (const btn of tabsRow.querySelectorAll('[data-applog-tab]')) {
        const el = btn as HTMLElement
        const active = el.getAttribute('data-applog-tab') === activeLogTab
        el.classList.toggle('text-t1', active)
        el.classList.toggle('font-bold', active)
        el.classList.toggle('text-t3', !active)
      }
    }

    // One line per row, monospaced, auto-scrolled to the newest entry —
    // the tail is what the open/switch is for.
    const fillBody = (text: string) => {
      appLogText = text
      body.replaceChildren()
      // An empty tail is an empty log — ''.split('\n') would render one
      // blank row instead of none.
      for (const line of text ? text.split('\n') : []) {
        body.appendChild(createNode('div', { className: 'whitespace-pre', text: line }))
      }
      body.scrollTop = body.scrollHeight
    }

    const loadActiveTab = () => {
      if (activeLogTab === 'app') {
        // The app tab only exists when a host shell registered a source.
        if (source?.kind === 'android') fillBody(source.bridge.tail(500))
        else if (source?.kind === 'desktop') {
          // The pull is async like the daemon log: empty until it answers,
          // and the seq token drops an answer that outran a tab switch.
          const seq = ++appPullSeq
          fillBody('')
          void source.logs
            .pull(500)
            .then((text) => {
              if (seq !== appPullSeq) return
              if (activeLogTab === 'app' && !appLogPanel.classList.contains('hidden')) {
                fillBody(text)
              }
            })
            .catch(() => {
              // Host never answered — show nothing rather than an error row.
            })
        }
      } else if (activeLogTab === 'wui') {
        fillBody(getDebugLogs().join('\n'))
      } else {
        // Daemon log is async: body may briefly be empty, fills on resolve.
        // The seq token invalidates in-flight responses — gbot→app→gbot leaves
        // two fetches racing, and the older must not overwrite the newer.
        const seq = ++gbotFetchSeq
        fillBody('')
        void fetch('/api/logs?tail=500')
          .then((res) => (res.ok ? res.text() : ''))
          .then((text) => {
            if (seq !== gbotFetchSeq) return
            if (activeLogTab === 'gbot' && !appLogPanel.classList.contains('hidden')) {
              fillBody(text)
            }
          })
          .catch(() => {
            // Daemon unreachable — show nothing rather than an error row.
          })
      }
    }

    for (const [id, key] of tabKeys) {
      const btn = createNode('button', {
        className: 'text-[11px] leading-none cursor-pointer select-none py-1',
        attrs: { 'data-applog-tab': id, 'aria-label': t(key) },
        text: t(key),
      })
      btn.addEventListener('click', () => {
        if (activeLogTab === id) return
        activeLogTab = id
        setActiveTabStyles()
        loadActiveTab()
      })
      tabsRow.appendChild(btn)
    }

    const copyAppLogViaExecCommand = () => {
      const scratch = document.createElement('textarea')
      scratch.value = appLogText
      scratch.style.position = 'fixed'
      scratch.style.opacity = '0'
      document.body.appendChild(scratch)
      scratch.select()
      const ok = document.execCommand('copy')
      scratch.remove()
      if (ok) flashCopySuccess()
      toast(ok ? t('appLogCopied') : t('appLogCopyFailed'))
    }

    let copyFeedbackTimer: number | undefined
    const flashCopySuccess = () => {
      copyBtn.replaceChildren(renderIcon('check', { size: 14 }))
      copyBtn.classList.add('text-t1')
      window.clearTimeout(copyFeedbackTimer)
      copyFeedbackTimer = window.setTimeout(() => {
        copyBtn.replaceChildren(renderIcon('copy', { size: 14 }))
        copyBtn.classList.remove('text-t1')
      }, 1600)
    }
    copyBtn.addEventListener('click', () => {
      // Primary: the clipboard API (https entrances). Fallback: execCommand
      // — the Android WebView on http has no navigator.clipboard at all,
      // and a plain failure toast made app-log copy permanently broken
      // there. jsdom has neither path and still lands on the failure toast.
      const clip = navigator.clipboard
      if (clip) {
        void clip
          .writeText(appLogText)
          .then(() => {
            flashCopySuccess()
            toast(t('appLogCopied'))
          })
          .catch(() => copyAppLogViaExecCommand())
        return
      }
      copyAppLogViaExecCommand()
    })

    actions.append(tabsRow, copyBtn)
    setActiveTabStyles()
    loadActiveTab()
    appLogPanel.append(actions, body)
  }

  appLogHead.addEventListener('click', () => {
    const open = appLogPanel.classList.toggle('hidden')
    appLogChev.classList.toggle('rotate-90', !open)
    // toggle('hidden') resolves false when the panel just opened — rebuild
    // and reveal it, same convention as the GENERAL rows.
    if (!open) {
      renderAppLogPanel()
      appLogPanel.scrollIntoView({ behavior: 'smooth', block: 'nearest' })
    }
  })
  homeScreen.append(menuCard)
  providersScreen.append(provList, addProviderBtn)
  defaultsPanel.append(llmDefaultRow.unit, sttDefaultRow.unit, ttsDefaultRow.unit)
  // GENERAL closes the home menu as the catch-all section (iOS Settings shape):
  // language/theme/hljs, then the log viewer, then version+restart as the
  // very last row. The viewer mounts everywhere: with a host shell (APK or
  // desktop) the app tab leads; in a plain browser there is no app tab and
  // the daemon log is the default.
  menuCard.append(divider(), systemRow)
  const logDivider = divider()
  menuCard.insertBefore(logDivider, systemRow)
  menuCard.insertBefore(appLogHead, logDivider)
  menuCard.insertBefore(appLogPanel, logDivider)

  // ------------------------------------------------------------------ tools
  // Web tool config. Engine ids are the provider ID()s stored lowercase in
  // settings.json; display names are capitalized. DuckDuckGo never appears:
  // the web tool registers it unconditionally, so it has no config surface.
  const WEB_ENGINES: Array<{ id: string; name: string; sub?: StaticKey }> = [
    { id: 'anysearch', name: 'Anysearch' },
    { id: 'tavily', name: 'Tavily' },
    { id: 'jina', name: 'Jina' },
    { id: 'zhipu', name: 'Zhipu', sub: 'webZhipuSub' },
  ]
  const webEngineName = (id: string): string =>
    WEB_ENGINES.find((e) => e.id === id)?.name ?? id.charAt(0).toUpperCase() + id.slice(1)

  const webForm = { proxy: '', engines: [] as Array<{ id: string; key: string }> }
  // ✕ drops the row from webForm.engines, but removals must still ride the
  // PUT as "" — the server merge deletes "" keys and preserves absent ones,
  // so a deletion that simply vanished from the body would be a no-op.
  let webRemoved = new Set<string>()
  let webAddSel: string | null = null

  // The 工具 panel's single entry drills into the Web tool config screen —
  // the only pushed screen reachable from a panel, and the panel row itself
  // never leaves home. The summary interpolates counts and a host string —
  // data-i18n-arg only carries numbers, so the composite line is recomputed
  // on every home render AND by the language-switch handler instead of being
  // anchored.
  const webSubOf = () => {
    const w = payload.web ?? { proxy: '', engines: {} }
    const parts: string[] = []
    const n = Object.keys(w.engines).length
    if (n > 0) parts.push(t('webEnginesCount')(n))
    if (w.proxy) parts.push(t('webProxyPart')(w.proxy.replace(/^(https?|socks5):\/\//, '')))
    return parts.length > 0 ? parts.join(' · ') : t('webCardEmpty')
  }
  const webSub = createNode('div', {
    className: 'text-[11px] text-t3 mt-px truncate',
    attrs: { 'data-web-sub': '' },
  })
  const renderWebSummary = () => {
    webSub.textContent = webSubOf()
  }
  const webWrap = createElement('div', 'border-b border-hairline last:border-b-0')
  const webRow = createNode('div', {
    className: 'flex items-center gap-2 py-2.5 cursor-pointer select-none',
    attrs: { 'data-web-row': '' },
  })
  const webTitles = createElement('div', 'min-w-0 flex-1')
  webTitles.append(createNode('div', { className: 'text-[13px] font-medium', text: 'Web' }), webSub)
  webRow.append(
    webTitles,
    createNode('span', { className: 'text-t3 text-[13px] leading-none transition-transform', text: '›' }),
  )
  webRow.addEventListener('click', () => openWeb())
  webWrap.append(webRow)
  toolsPanel.append(webWrap)

  const webScreen = createElement('div', '')
  webScreen.setAttribute('data-screen', 'web')
  const webProxyInput = createNode('input', {
    className:
      'w-full px-3 py-2.5 bg-ink2 border border-hairline rounded-xl text-t1 text-[13px] font-mono outline-none focus:border-blue/40',
    props: { type: 'text', spellcheck: false, placeholder: 'http://localhost:10809', value: '' },
    attrs: { 'data-web-proxy': '' },
  }) as HTMLInputElement
  webProxyInput.addEventListener('input', () => {
    webForm.proxy = webProxyInput.value
  })
  const webEngineList = createElement('div', 'px-3')
  webEngineList.setAttribute('data-web-engines', '')
  const addWebEngineBtn = createNode('div', {
    className: 'flex items-center gap-1.5 px-3.5 py-2.5 text-[13px] text-blue cursor-pointer select-none mb-1',
    attrs: { 'data-add-web-engine': '' },
  })
  addWebEngineBtn.append(renderIcon('plus', { size: 16 }), createNode('span', L('webAddEngine')))
  addWebEngineBtn.addEventListener('click', () => openWebAdd())
  const webCancelBtn = createTextButton({
    text: t('cancelBtn'),
    labelKey: 'cancelBtn',
    variant: 'ghost',
    size: 'sm',
    className: 'flex-1 py-2.5 rounded-xl text-[13px] font-semibold border border-hairline px-0',
  })
  webCancelBtn.setAttribute('data-web-cancel', '')
  webCancelBtn.setAttribute('data-i18n', 'cancelBtn')
  const webSaveBtn = createTextButton({
    text: t('saveBtn'),
    labelKey: 'saveBtn',
    variant: 'primary',
    size: 'sm',
    className: 'flex-[2] py-2.5 rounded-xl text-[13px] font-semibold border border-blue/35 bg-blue/15 px-0',
  })
  webSaveBtn.setAttribute('data-web-save', '')
  webSaveBtn.setAttribute('data-i18n', 'saveBtn')
  webScreen.append(
    sectionLabel('webProxySection'),
    createNode('div', { className: 'px-3 pb-2.5' }, webProxyInput),
    sectionLabel('webEnginesSection'),
    webEngineList,
    addWebEngineBtn,
    createElement('div', 'h-3.5'),
    btnRow(webCancelBtn, webSaveBtn),
  )

  const renderWebEngines = () => {
    webEngineList.replaceChildren()
    webForm.engines.forEach((e, i) => {
      const wrap = createElement('div', 'mb-3')
      wrap.setAttribute('data-web-engine', e.id)
      const inp = createNode('input', {
        className:
          'flex-1 px-3 py-2.5 bg-ink2 border border-hairline rounded-xl text-t1 text-[13px] font-mono outline-none focus:border-blue/40',
        props: { type: 'password', spellcheck: false, placeholder: t('phApiKey'), value: e.key },
        attrs: { 'data-web-key': '' },
      }) as HTMLInputElement
      inp.addEventListener('input', () => {
        webForm.engines[i].key = inp.value
      })
      const eye = createNode('button', {
        className: 'w-[30px] h-9 bg-transparent border-none text-t3 flex items-center justify-center cursor-pointer shrink-0',
        attrs: { title: t('showHideTitle'), 'aria-label': t('showHideTitle'), type: 'button' },
      })
      eye.innerHTML = EYE
      eye.addEventListener('click', () => {
        const show = inp.type === 'password'
        inp.type = show ? 'text' : 'password'
        eye.innerHTML = show ? EYE_OFF : EYE
      })
      // ✕ removes the row now; the "" deletion encoding is applied in saveWeb.
      const del = createNode('button', {
        className: 'w-9 h-9 -mr-1 flex items-center justify-center text-[13px] text-red/70 active:text-red cursor-pointer select-none shrink-0 transition-colors',
        text: '✕',
        attrs: { type: 'button', 'aria-label': t('deleteEngine') },
      })
      del.addEventListener('click', () => {
        webForm.engines.splice(i, 1)
        webRemoved.add(e.id)
        renderWebEngines()
      })
      const row = createElement('div', 'flex items-center gap-1.5')
      row.append(inp, eye, del)
      wrap.append(createNode('span', { className: 'block text-[11px] text-t2 mb-1.5', text: webEngineName(e.id) }), row)
      webEngineList.appendChild(wrap)
    })
  }

  const openWeb = () => {
    const w = payload.web ?? { proxy: '', engines: {} }
    webForm.proxy = w.proxy
    // Known engines in WEB_ENGINES order, unknown ids after (alphabetical) —
    // hand-added engines stay visible so they round-trip.
    webForm.engines = Object.entries(w.engines)
      .sort(([a], [b]) => {
        const rank = (id: string) => {
          const i = WEB_ENGINES.findIndex((e) => e.id === id)
          return i >= 0 ? i : WEB_ENGINES.length
        }
        const ra = rank(a)
        const rb = rank(b)
        if (ra !== rb) return ra - rb
        return a.localeCompare(b)
      })
      .map(([id, key]) => ({ id, key }))
    webRemoved = new Set()
    webProxyInput.value = webForm.proxy
    renderWebEngines()
    showScreen('web')
  }

  const saveWeb = async () => {
    const engines: Record<string, string> = {}
    for (const e of webForm.engines) engines[e.id] = e.key.trim()
    for (const id of webRemoved) engines[id] = ''
    try {
      await saveWebSettings({ proxy: webForm.proxy.trim(), engines })
      payload = await fetchSettings()
      renderHome()
      showScreen('home')
      toast(t('webSaved'))
    } catch (e) {
      // Stay on the web screen — the form state is untouched.
      toast(t('saveFailed')(e instanceof Error ? e.message : 'error'))
    }
  }
  webSaveBtn.addEventListener('click', () => void saveWeb())
  webCancelBtn.addEventListener('click', () => showScreen('home'))

  // Add-engine screen: tile picker (protoSel layout) + one key field. The
  // engine only lands in webForm here — the actual PUT happens on the Web
  // page's save.
  const webAddScreen = createElement('div', '')
  webAddScreen.setAttribute('data-screen', 'webAdd')
  const webTiles = createElement('div', 'grid grid-cols-2 gap-2 px-3')
  const webAddKeyInput = createNode('input', {
    className:
      'flex-1 px-3 py-2.5 bg-ink2 border border-hairline rounded-xl text-t1 text-[13px] font-mono outline-none focus:border-blue/40',
    props: { type: 'password', spellcheck: false, placeholder: t('phApiKey'), value: '' },
    attrs: { 'data-web-add-key': '' },
  }) as HTMLInputElement
  const webAddKeyEye = createNode('button', {
    className: 'w-[30px] h-9 bg-transparent border-none text-t3 flex items-center justify-center cursor-pointer shrink-0',
    attrs: { title: t('showHideTitle'), 'aria-label': t('showHideTitle'), type: 'button' },
  })
  webAddKeyEye.innerHTML = EYE
  webAddKeyEye.addEventListener('click', () => {
    const show = webAddKeyInput.type === 'password'
    webAddKeyInput.type = show ? 'text' : 'password'
    webAddKeyEye.innerHTML = show ? EYE_OFF : EYE
  })
  const webAddKeyDel = createNode('button', {
    className: 'w-9 h-9 -mr-1 flex items-center justify-center text-[13px] text-red/70 active:text-red cursor-pointer select-none shrink-0 transition-colors',
    text: '✕',
    attrs: { type: 'button', 'aria-label': t('clearKey') },
  })
  webAddKeyDel.addEventListener('click', () => {
    webAddKeyInput.value = ''
  })
  const webAddKeyRow = createElement('div', 'flex items-center gap-1.5')
  webAddKeyRow.append(webAddKeyInput, webAddKeyEye, webAddKeyDel)
  const webAddCancelBtn = createTextButton({
    text: t('cancelBtn'),
    labelKey: 'cancelBtn',
    variant: 'ghost',
    size: 'sm',
    className: 'flex-1 py-2.5 rounded-xl text-[13px] font-semibold border border-hairline px-0',
  })
  webAddCancelBtn.setAttribute('data-web-add-cancel', '')
  webAddCancelBtn.setAttribute('data-i18n', 'cancelBtn')
  const webAddSaveBtn = createTextButton({
    text: t('saveBtn'),
    labelKey: 'saveBtn',
    variant: 'primary',
    size: 'sm',
    className: 'flex-[2] py-2.5 rounded-xl text-[13px] font-semibold border border-blue/35 bg-blue/15 px-0',
  })
  webAddSaveBtn.setAttribute('data-web-add-save', '')
  webAddSaveBtn.setAttribute('data-i18n', 'saveBtn')
  webAddScreen.append(
    sectionLabel('webEnginesSection'),
    webTiles,
    sectionLabel('apiKeySection'),
    createNode('div', { className: 'px-3' }, webAddKeyRow),
    createElement('div', 'h-3.5'),
    btnRow(webAddCancelBtn, webAddSaveBtn),
  )

  const webTileEls: Array<{ el: HTMLElement; id: string }> = []
  const webTilesTint = () => {
    for (const tw of webTileEls) {
      const selected = webAddSel !== null && tw.id === webAddSel
      tw.el.classList.toggle('border-blue/50', selected)
      tw.el.classList.toggle('bg-blue/10', selected)
      tw.el.classList.toggle('border-hairline', !selected)
      tw.el.classList.toggle('bg-ink2', !selected)
    }
  }
  const renderWebTiles = () => {
    webTiles.replaceChildren()
    webTileEls.length = 0
    const added = new Set(webForm.engines.map((e) => e.id))
    for (const engine of WEB_ENGINES) {
      const dim = added.has(engine.id)
      const tile = createNode('div', {
        className:
          'py-2.5 px-2 rounded-xl text-center bg-ink2 border border-hairline' +
          (dim ? ' opacity-35 pointer-events-none' : ''),
        attrs: { 'data-web-tile': engine.id },
      })
      tile.append(
        createNode('div', { className: 'text-xs font-semibold mb-0.5', text: engine.name }),
        createNode('div', {
          className: 'text-[10px] text-t3 font-mono',
          text: dim ? t('webEngineAdded') : engine.sub ? t(engine.sub) : '',
        }),
      )
      tile.addEventListener('click', () => {
        webAddSel = engine.id
        webTilesTint()
      })
      webTiles.appendChild(tile)
      webTileEls.push({ el: tile, id: engine.id })
    }
    webTilesTint()
  }

  const openWebAdd = () => {
    const added = new Set(webForm.engines.map((e) => e.id))
    webAddSel = WEB_ENGINES.find((e) => !added.has(e.id))?.id ?? null
    webAddKeyInput.value = ''
    renderWebTiles()
    showScreen('webAdd')
  }

  webAddSaveBtn.addEventListener('click', () => {
    if (!webAddSel) {
      toast(t('webEngineRequired'))
      return
    }
    const key = webAddKeyInput.value.trim()
    if (!key) {
      toast(t('webKeyRequired'))
      return
    }
    // Rows added this session append at the bottom; reopen re-sorts. A
    // re-added engine replaces its pending "" deletion with the new key.
    webForm.engines.push({ id: webAddSel, key })
    webRemoved.delete(webAddSel)
    renderWebEngines()
    showScreen('web')
  })
  webAddCancelBtn.addEventListener('click', () => showScreen('web'))

  // ------------------------------------------------------ plugins section
  // Static "what the plugin gives the model" inventory + the .disabled marker
  // state. A flip writes the marker, then fires the two-phase reload that
  // applies it; an aborted reload is surfaced on the 配置 row.
  const PLUGIN_SEC = [
    { key: 'pluginSecSkills', id: 'skills' }, { key: 'pluginSecAgents', id: 'agents' }, { key: 'pluginSecHooks', id: 'hooks' },
    { key: 'pluginSecRepl', id: 'repl' }, { key: 'pluginSecServices', id: 'services' },
  ] as const
  type PluginSectionId = (typeof PLUGIN_SEC)[number]['id'] // 'skills' | 'agents' | 'hooks' | 'repl' | 'services'
  const SVC_KEY: Record<string, { key: StaticKey; glyph: string; cls: string }> = {
    ready: { key: 'pluginSvcRunning', glyph: '●', cls: 'text-green' },
    missing: { key: 'pluginSvcMissing', glyph: '○', cls: 'text-t3' },
    pulling: { key: 'pluginSvcStarting', glyph: '○', cls: 'text-t3' },
    starting: { key: 'pluginSvcStarting', glyph: '○', cls: 'text-t3' },
  }
  const SVC_FALLBACK = { key: 'pluginSvcUnavailable' as StaticKey, glyph: '○', cls: 'text-t3' }
  const ITEM_NAME = 'font-mono text-[12px] font-semibold text-t1 opacity-80 break-all'
  const ITEM_DESC = 'text-t3 text-[11px] leading-[1.55]'
  let pluginsSeq = 0
  // The apps connector's runtime snapshot. The default is the legacy shape —
  // an older daemon (or a status GET that failed on first load) ships the
  // connector inside the package, so the card renders the plain toggle until
  // a real snapshot says otherwise.
  let appsRuntime: RuntimeSnapshot = {
    connector: { installed: true, version: '' },
    install: { running: false, phase: '', progress: 0, error: '' },
  }
  // Poller identity by seq, not a boolean: a seq bump while a poll await is
  // in flight (a toggle's list refetch mid-install) must start a fresh
  // poller, and the stale poller's exit must not clear the fresh one — brief
  // overlap is harmless (every apply is seq-guarded), a poller gap is not.
  let installPollSeq = -1
  // The lazy update check's result: stale plugins as name → disk hash,
  // recomputed on every fresh plugin list (the check runs only when Settings
  // opens or a flip/manual reload refetches the list — never on a timer).
  const pluginUpdates = new Map<string, string>()
  const openPlugins = new Set<string>()
  const openSections = new Set<string>()
  const itemEl = (name: string | null, desc: Node | string) => {
    const item = createElement('div', 'pt-1 pb-2')
    if (name !== null) item.append(createNode('div', { className: ITEM_NAME, text: name }))
    item.append(createNode('div', { className: ITEM_DESC }, desc))
    return item
  }
  const sectionCount = (p: SettingsPlugin, id: PluginSectionId): number =>
    id === 'repl' ? p.replHelpers.length : id === 'services' ? p.services.length : p[id].length // prototype: REPL count = helpers (6 / 16), rendered as ONE joined item
  const sectionItems = (p: SettingsPlugin, id: PluginSectionId): Node[] => {
    if (id === 'skills' || id === 'agents' || id === 'hooks') return p[id].map((it) => itemEl(it.name, it.description))
    if (id === 'repl') return p.replHelpers.length ? [itemEl(null, p.replHelpers.join(' · '))] : []
    return p.services.map((s) => {
      const svc = SVC_KEY[s.state] ?? SVC_FALLBACK
      const state = createElement('span', 'inline ' + svc.cls)
      state.append(svc.glyph + ' ', createNode('span', L(svc.key)))
      // A container service names its image ref (with its own :tag); a
      // process service shows binary and version as two slots, separated by
      // a plain space.
      const who = s.image || (s.binary + (s.version ? ' ' + s.version : ''))
      const tail = ' · ' + who + (s.hostPort ? ' · 127.0.0.1:' + s.hostPort : '')
      return itemEl(s.id, createNode('span', {}, state, tail))
    })
  }
  // Rows land directly in the 插件 panel (no nested card chrome), hairlined
  // by their wraps like every other panel's items; an empty list leaves the
  // panel empty.
  const renderPlugins = () => {
    pluginsPanel.replaceChildren()
    for (const p of pluginsState) {
      const prow = createElement('div', 'border-b border-hairline last:border-b-0')
      prow.setAttribute('data-plugin', p.name)
      if (p.enabled) prow.setAttribute('data-plugin-enabled', '')
      const titles = createElement('div', 'min-w-0')
      const nameLine = createElement('div', 'text-[13px] font-semibold text-t1')
      nameLine.append(p.displayName)
      if (p.version) {
        const ver = createNode('span', { className: 'text-t3 text-[11px] font-normal ml-1.5', text: 'v' + p.version })
        ver.setAttribute('data-plugin-version', '')
        nameLine.append(ver)
      }
      // The update badge doubles as the row's refresh button: the tap
      // hot-refreshes that plugin's card(s) and clears this row's badge. The
      // glyph rides outside the anchored span so a language switch rewrites
      // only the label, not the ⟳.
      const updateHash = pluginUpdates.get(p.name)
      if (updateHash) {
        const upd = createNode('button', {
          className: 'text-amber text-[11px] font-normal ml-1.5 cursor-pointer select-none',
          attrs: { type: 'button', 'data-plugin-update': '', 'aria-label': p.displayName + ' ' + t('pluginUiUpdated') },
        })
        upd.append('⟳ ', createNode('span', { ...L('pluginUiUpdated') }))
        upd.addEventListener('click', (e) => {
          e.stopPropagation() // the badge must never toggle the row expansion
          opts.onPluginRefresh?.(p.name, updateHash)
          pluginUpdates.delete(p.name)
          renderPlugins()
        })
        nameLine.append(upd)
      }
      const desc = createNode('div', { className: 'text-t3 text-[11px] leading-[1.5] mt-0.5 truncate', text: p.description, attrs: { 'data-plugin-desc': '' } })
      titles.append(nameLine, desc)
      const sw = createNode('button', { className: 'plugin-switch' + (p.enabled ? ' on' : ''), attrs: { type: 'button', role: 'switch', 'aria-checked': String(p.enabled), 'aria-label': p.displayName, 'data-plugin-switch': '' } }) as HTMLButtonElement
      const chev = createNode('span', { className: 'text-t3 text-[15px] leading-none transition-transform', text: '›' })
      const row = createElement('div', 'grid grid-cols-[1fr_auto_auto] items-center gap-3 py-[11px] cursor-pointer select-none')
      row.setAttribute('data-plugin-row', '')
      // The apps card swaps its switch for the install states until the
      // connector exists on the daemon host; every other plugin keeps the
      // switch row verbatim.
      let control: HTMLElement = sw
      if (p.name === 'apps' && !appsRuntime.connector.installed) {
        const inst = appsRuntime.install
        if (inst.running) control = installProgressEl(inst)
        else if (inst.error) control = installFailedEl()
        else control = installButtonEl()
      }
      row.append(titles, control, chev)
      const panel = createElement('div', 'hidden pb-2.5')
      panel.setAttribute('data-plugin-panel', '')
      for (const sec of PLUGIN_SEC) {
        if (sectionCount(p, sec.id) === 0) continue
        const items = createElement('div', 'hidden pl-3 pb-2')
        items.append(...sectionItems(p, sec.id))
        const head = createElement('div', 'flex items-center gap-1.5 py-[9px] cursor-pointer select-none')
        head.setAttribute('data-plugin-section', p.name + ':' + sec.id)
        const headChev = createNode('span', { className: 'ml-auto text-t3 text-[15px] leading-none transition-transform', text: '›' })
        head.append(createNode('span', { ...L(sec.key), className: 'text-[12px] text-t2' }), createNode('span', { className: 'text-t3 text-[11px]', text: String(sectionCount(p, sec.id)) }), headChev)
        const secEl = createElement('div', 'border-t border-hairline')
        secEl.append(head, items)
        panel.append(secEl)
        const key = p.name + ':' + sec.id
        const applySectionOpen = () => {
          const open = openSections.has(key)
          items.classList.toggle('hidden', !open)
          headChev.classList.toggle('rotate-90', open)
        }
        applySectionOpen()
        head.addEventListener('click', (e) => {
          e.stopPropagation() // a section head lives inside the panel, never inside the row; guard anyway so it can never toggle the row
          if (openSections.has(key)) openSections.delete(key); else openSections.add(key)
          applySectionOpen()
        })
      }
      const applyOpen = () => {
        const open = openPlugins.has(p.name)
        panel.classList.toggle('hidden', !open)
        chev.classList.toggle('rotate-90', open)
        desc.classList.toggle('truncate', !open)
      }
      applyOpen()
      row.addEventListener('click', () => {
        if (openPlugins.has(p.name)) openPlugins.delete(p.name); else openPlugins.add(p.name)
        applyOpen()
        if (openPlugins.has(p.name)) panel.scrollIntoView({ behavior: 'smooth', block: 'nearest' })
      })
      sw.addEventListener('click', (e) => {
        e.stopPropagation() // the switch must never toggle the row expansion
        if (sw.disabled) return
        sw.disabled = true
        const target = !p.enabled
        let saved = false
        setPluginEnabled(p.name, target)
          .then(() => { saved = true; return postReloadConfig() })
          .then((report) => {
            if (!report.applied) revealReloadOutcome(report)
            pluginsState = pluginsState.map((q) => (q.name === p.name ? { ...q, enabled: target } : q))
            renderPlugins()
            void refreshReloadStatus()
            // The marker persisted (hence the flip above), but the shell hosts
            // only what the applied reload left live; an abort keeps the old set.
            if (report.applied) opts.onPluginsChanged?.()
            // The reload may have stopped or started this plugin's containers; re-read the service dots.
            void loadPlugins()
          })
          .catch((err: unknown) => {
            // The catch serves both the PUT and the reload: a marker that never
            // saved is a save failure, a saved one means only the reload failed.
            const msg = err instanceof Error ? err.message : String(err)
            toast(t(saved ? 'pluginReloadFailed' : 'saveFailed')(msg))
            // The marker flipped but nothing was applied: the switch keeps
            // showing the live state, and the 配置 row still re-reads its stamps.
            void refreshReloadStatus()
          })
          .finally(() => { sw.disabled = false })
      })
      prow.append(row, panel)
      pluginsPanel.append(prow)
    }
    renderMenuValues()
  }
  // ------------------------------------------------ apps connector install
  // The card's install→progress→toggle flow around the daemon-owned
  // installer: POST starts it, a 1s GET poll drives the bar (progress is
  // daemon state, so a page reload mid-install re-attaches), and success
  // runs the exact enable chain the switch uses. GET failures never fail the
  // card — only a POST failure or a daemon-reported error reaches retry.
  const INSTALL_POLL_MS = 1000
  const INSTALL_POLL_BACKOFF_MS = 5000
  const INSTALL_POLL_TOLERANCE = 3 // consecutive poll failures kept invisible
  // Per-phase bar mapping: the download phase ends at 80, the brief local
  // install rides 80→95; success flips the card to the toggle.
  const installPct = (phase: string, p: number) =>
    Math.round((phase === 'configure' ? 80 + p * 15 : 5 + p * 75) * 10) / 10

  const installButtonEl = () => {
    const btn = createNode('button', {
      className: 'flex items-center gap-1.5 border border-hairline rounded-lg px-3 py-1.5 text-[12px] text-t2 cursor-pointer select-none bg-transparent',
      attrs: { type: 'button', 'data-plugin-install': '', 'aria-label': t('pluginInstallBtn') },
    }) as HTMLButtonElement
    btn.append(renderIcon('download', { size: 14 }), createNode('span', { ...L('pluginInstallBtn') }))
    btn.addEventListener('click', (e) => {
      e.stopPropagation() // the install button must never toggle the row expansion
      startConnectorInstall(btn)
    })
    return btn
  }

  const installProgressEl = (inst: RuntimeInstallState) => {
    const wrap = createElement('div', 'w-[120px]')
    wrap.setAttribute('data-plugin-progress', '')
    const bar = createElement('div', 'h-1 rounded overflow-hidden bg-ink2')
    const fill = createElement('div', 'h-full bg-blue rounded transition-[width] duration-200')
    fill.style.width = installPct(inst.phase, inst.progress) + '%'
    const label = createNode('div', {
      className: 'text-[11px] text-blue text-center mt-1',
      attrs: { 'data-plugin-label': '' },
      text: t(inst.phase === 'configure' ? 'pluginPhaseConfigure' : 'pluginPhaseConnector'),
    })
    bar.append(fill)
    wrap.append(bar, label)
    return wrap
  }

  const installFailedEl = () => {
    const wrap = createElement('div', 'flex items-center gap-2')
    wrap.append(createNode('span', { className: 'text-[11px] text-red', attrs: { 'data-plugin-label': '' }, text: t('pluginInstallFailed') }))
    const btn = createNode('button', {
      className: 'border border-hairline rounded-lg px-2.5 py-1 text-[12px] text-t2 cursor-pointer select-none bg-transparent',
      attrs: { type: 'button', 'data-plugin-retry': '', 'aria-label': t('pluginInstallRetry') },
    }) as HTMLButtonElement
    btn.append(createNode('span', { ...L('pluginInstallRetry') }))
    btn.addEventListener('click', (e) => {
      e.stopPropagation()
      startConnectorInstall(btn)
    })
    wrap.append(btn)
    return wrap
  }

  const startConnectorInstall = (btn: HTMLButtonElement) => {
    if (btn.disabled) return
    btn.disabled = true
    const seq = pluginsSeq
    postAppsRuntimeInstall()
      .then((outcome) => {
        if (seq !== pluginsSeq) return
        if (outcome === 'installed') {
          void loadPlugins() // stale page: the connector exists, refetch renders the toggle
          return
        }
        appsRuntime = { connector: appsRuntime.connector, install: { running: true, phase: 'connector', progress: 0, error: '' } }
        renderPlugins()
        startInstallPoller(seq)
      })
      .catch(() => {
        if (seq !== pluginsSeq) return
        appsRuntime = { ...appsRuntime, install: { running: false, phase: '', progress: 0, error: 'install failed' } }
        renderPlugins()
      })
  }

  const startInstallPoller = (seq: number) => {
    if (installPollSeq === seq) return
    installPollSeq = seq
    void (async () => {
      let delay = INSTALL_POLL_MS
      let failures = 0
      try {
        while (seq === pluginsSeq) {
          await new Promise((r) => setTimeout(r, delay))
          if (seq !== pluginsSeq) return
          let snap: RuntimeSnapshot
          try {
            snap = await fetchAppsRuntime()
          } catch {
            // Transient GET failures stay invisible: remain on the bar and
            // back off once the tolerance is spent.
            failures++
            if (failures >= INSTALL_POLL_TOLERANCE) delay = INSTALL_POLL_BACKOFF_MS
            continue
          }
          failures = 0
          delay = INSTALL_POLL_MS
          if (seq !== pluginsSeq) return
          appsRuntime = snap
          renderPlugins()
          if (snap.install.running) continue
          if (snap.install.error) return // the retry button owns the next step
          if (snap.connector.installed) {
            await runInstallSuccessChain(seq)
            return
          }
          return // the daemon lost the flow (restart): back to the install button
        }
      } finally {
        if (installPollSeq === seq) installPollSeq = -1
      }
    })()
  }

  // The switch-success chain, verbatim shape: enable → reload → optimistic
  // flip → re-render → status refetch → list refetch. This intentionally
  // force-enables a hand-disabled apps plugin — an install the user started
  // should end with the feature usable.
  const runInstallSuccessChain = async (seq: number) => {
    let saved = false
    try {
      await setPluginEnabled('apps', true)
      saved = true
      const report = await postReloadConfig()
      if (seq !== pluginsSeq) return
      if (!report.applied) revealReloadOutcome(report)
      pluginsState = pluginsState.map((q) => (q.name === 'apps' ? { ...q, enabled: true } : q))
      renderPlugins()
      void refreshReloadStatus()
      if (report.applied) opts.onPluginsChanged?.()
      void loadPlugins()
    } catch (err: unknown) {
      if (seq !== pluginsSeq) return
      const msg = err instanceof Error ? err.message : String(err)
      toast(t(saved ? 'pluginReloadFailed' : 'saveFailed')(msg))
      void refreshReloadStatus()
    }
  }

  const applyRuntimeSnapshot = (snap: RuntimeSnapshot, seq: number) => {
    if (seq !== pluginsSeq) return
    appsRuntime = snap
    renderPlugins()
    // A daemon that was already installing when the list loaded (page reload
    // mid-install) resumes the bar.
    if (snap.install.running && !snap.connector.installed) startInstallPoller(seq)
  }
  const loadPlugins = () => {
    const seq = ++pluginsSeq
    // The runtime snapshot rides along, non-fatal and under the same seq
    // guard: a failure keeps the current snapshot (the legacy default on
    // first load), success re-renders the apps card.
    void fetchAppsRuntime()
      .then((snap) => applyRuntimeSnapshot(snap, seq))
      .catch(() => { /* keep the previous snapshot */ })
    return fetchPlugins()
      .then((body) => {
        if (seq !== pluginsSeq) return
        pluginsState = body.plugins
        pluginUpdates.clear()
        for (const [name, hash] of pluginUiUpdates(pluginsState)) pluginUpdates.set(name, hash)
        renderPlugins()
        opts.onPluginUpdates?.([...pluginUpdates].map(([name, uiHash]) => ({ name, uiHash })))
      })
      .catch((e: Error) => {
        if (seq !== pluginsSeq) return
        pushDebugLog('settings: plugin list failed', e.message)
        pluginsState = []
        renderPlugins()
      })
  }

  addProviderBtn.addEventListener('click', () => loadForm(null, true, payload.providers.length))

  // ------------------------------------------------------------------ edit
  const editScreen = createElement('div', '')
  editScreen.setAttribute('data-screen', 'edit')

  const protoSel = createElement('div', 'grid grid-cols-2 gap-2 px-3')
  const protos: Array<{ el: HTMLElement; p: string }> = []
  for (const p of [
    { id: 'openai', name: 'OpenAI', path: '/chat/completions' },
    { id: 'responses', name: 'Responses', path: '/v1/responses' },
    { id: 'anthropic', name: 'Anthropic', path: '/v1/messages' },
    { id: 'audio', name: 'Audio', path: 'OpenAI Audio API' },
  ]) {
    const tile = createNode('div', {
      className: 'py-2.5 px-2 rounded-xl text-center cursor-pointer bg-ink2 border border-hairline',
      attrs: { 'data-proto': p.id },
    })
    tile.append(
      createNode('div', { className: 'text-xs font-semibold mb-0.5', text: p.name }),
      createNode('div', { className: 'text-[10px] text-t3 font-mono', text: p.path }),
    )
    tile.addEventListener('click', () => selectProto(p.id))
    protoSel.appendChild(tile)
    protos.push({ el: tile, p: p.id })
  }

  const nameInput = createNode('input', {
    className:
      'w-full px-3 py-2.5 bg-ink2 border border-hairline rounded-xl text-t1 text-[13px] font-mono outline-none focus:border-blue/40',
    props: { type: 'text', spellcheck: false, placeholder: t('phProviderName') },
    attrs: { 'data-field': 'name' },
  }) as HTMLInputElement
  const urlInput = createNode('input', {
    className:
      'w-full px-3 py-2.5 bg-ink2 border border-hairline rounded-xl text-t1 text-[13px] font-mono outline-none focus:border-blue/40',
    props: { type: 'text', spellcheck: false, placeholder: 'https://…' },
    attrs: { 'data-field': 'url' },
  }) as HTMLInputElement
  // Trailing test affordance ON the URL row — the probe answers "does
  // THIS url+key work", so its trigger and its result belong at the input.
  const testBtn = createTextButton({
    text: t('testBtn'),
    labelKey: 'testBtn',
    variant: 'link',
    size: 'sm',
    className: 'text-blue text-[13px] font-medium px-1.5 shrink-0 cursor-pointer bg-transparent border-none',
  })
  testBtn.setAttribute('data-test-conn', '')
  testBtn.setAttribute('data-i18n', 'testBtn')
  const testResult = createNode('span', {
    className: 'text-[11px] text-t3',
    attrs: { 'data-test-result': '' },
  })
  const urlRow = createElement('div', 'flex items-center gap-1')
  urlRow.append(urlInput, testBtn)

  const keyList = createElement('div', 'px-3')
  const addKeyBtn = createNode('div', {
    className: 'flex items-center gap-1.5 px-3.5 py-2.5 text-[13px] text-blue cursor-pointer select-none mt-1 px-3',
    attrs: { 'data-add-key': '' },
  })
  addKeyBtn.append(renderIcon('plus', { size: 16 }), createNode('span', L('addKey')))

  const fetchModelsBtn = createNode('span', {
    className: 'text-blue cursor-pointer',
    text: t('fetchFromApi'),
    attrs: { 'data-fetch-models': '' },
  })
  // OpenRouter's full /models list is hundreds of entries — noise in the
  // picker. When the URL points at OpenRouter, fetch the free top 10
  // instead (same filtered query as the free:true startup path). Hoisted
  // above loadForm: the programmatic URL fill calls updateFetchLabel.
  const isFreeFetch = () => urlInput.value.toLowerCase().includes('openrouter')
  const updateFetchLabel = () => {
    const key: StaticKey = isFreeFetch() ? 'fetchFreeTop10' : 'fetchFromApi'
    fetchModelsBtn.textContent = t(key)
    // Re-anchor on every state swap so a language switch retranslates the
    // CURRENT label, not the one the button was built with.
    fetchModelsBtn.setAttribute('data-i18n', key)
  }
  urlInput.addEventListener('input', updateFetchLabel)
  updateFetchLabel()
  const modelList = createElement('div', 'mx-3 bg-ink2 border border-hairline rounded-xl overflow-hidden')
  const addModelBtn = createNode('div', {
    className: 'flex items-center gap-1.5 px-3.5 py-2.5 mb-2 text-[13px] text-blue cursor-pointer select-none',
    attrs: { 'data-add-model': '' },
  })
  addModelBtn.append(renderIcon('plus', { size: 16 }), createNode('span', L('addModel')))

  // Extra params mirror the models section: section label, one card with
  // divided rows, aligned add link — always expanded (two fields per row,
  // a fold buys nothing).
  const kvLabel = sectionLabel('extraParamsLabel')
  const kvBody = createElement('div', 'mx-3 bg-ink2 border border-hairline rounded-xl overflow-hidden')
  const kvAdd = createNode('div', {
    className: 'flex items-center gap-1.5 px-3.5 py-2.5 mb-2 text-[13px] text-blue cursor-pointer select-none',
    attrs: { 'data-add-param': '' },
  })
  kvAdd.append(renderIcon('plus', { size: 16 }), createNode('span', L('addParam')))
  const kvFold = createElement('div', '')
  kvFold.append(kvLabel, kvBody, kvAdd)

  const delZone = createElement('div', '')

  const cancelBtn = createTextButton({
    text: t('cancelBtn'),
    labelKey: 'cancelBtn',
    variant: 'ghost',
    size: 'sm',
    className: 'flex-1 py-2.5 rounded-xl text-[13px] font-semibold border border-hairline px-0',
  })
  cancelBtn.setAttribute('data-cancel', '')
  cancelBtn.setAttribute('data-i18n', 'cancelBtn')
  const saveBtn = createTextButton({
    text: t('saveBtn'),
    labelKey: 'saveBtn',
    variant: 'primary',
    size: 'sm',
    className: 'flex-[2] py-2.5 rounded-xl text-[13px] font-semibold border border-blue/35 bg-blue/15 px-0',
  })
  saveBtn.setAttribute('data-save', '')
  saveBtn.setAttribute('data-i18n', 'saveBtn')

  editScreen.append(
    sectionLabel('protocolSection'),
    protoSel,
    createNode('div', { className: 'px-3 pb-2.5 pt-1.5' }, createNode('label', { className: 'block text-[11px] text-t2 mb-1.5', ...L('nameLabel') }), nameInput),
    createNode(
      'div',
      { className: 'px-3 pb-2.5' },
      (() => {
        const labelRow = createElement('div', 'flex items-baseline mb-1.5')
        const label = createNode('span', { className: 'flex-1 text-[11px] text-t2', ...L('baseUrlLabel') })
        labelRow.append(label, testResult)
        return labelRow
      })(),
      urlRow,
    ),
    sectionLabel('apiKeySection', createNode('span', { className: 'text-t3', ...L('triedInOrder') })),
    keyList,
    addKeyBtn,
    sectionLabel('modelsSection', fetchModelsBtn),
    modelList,
    addModelBtn,
    kvFold,
    createElement('div', 'h-2'),
    delZone,
    createElement('div', 'h-3.5'),
    btnRow(cancelBtn, saveBtn),
  )

  // The toast anchors to the frame (its relative positioning context),
  // not the root — a window-fixed toast overlapped the chat input bar.
  frame.append(hdr, homeScreen, providersScreen, webScreen, webAddScreen, editScreen, toastEl)
  root.append(frame)

  // --------------------------------------------------------------- screens
  const screenEls: Record<ScreenId, HTMLElement> = {
    home: homeScreen,
    providers: providersScreen,
    web: webScreen,
    webAdd: webAddScreen,
    edit: editScreen,
  }
  let curScreen: ScreenId = 'home'
  const showScreen = (which: ScreenId) => {
    // Home resumes where it was left; every pushed screen opens at its top.
    if (curScreen === 'home' && which !== 'home') homeScroll = root.scrollTop
    curScreen = which
    for (const id of Object.keys(screenEls) as ScreenId[]) {
      screenEls[id].classList.toggle('hidden', id !== which)
    }
    // The anchor follows the visible screen so a locale switch retranslates
    // whichever heading is showing — except "Web", a product name that stays
    // untranslated and unanchored.
    if (which === 'edit') {
      const k = form.isNew ? 'addProviderTitle' : 'editProviderTitle'
      titleEl.textContent = t(k)
      titleEl.setAttribute('data-i18n', k)
    } else if (which === 'web') {
      titleEl.textContent = 'Web'
      titleEl.removeAttribute('data-i18n')
    } else {
      const k = SCREEN_TITLE_KEY[which]
      titleEl.textContent = t(k)
      titleEl.setAttribute('data-i18n', k)
    }
    // The arrow's meaning tracks the screen: home's tap leaves Settings,
    // every drill-in level only walks up one. Distinct from the OS titlebar's
    // Close so the UIA tree never shows two interchangeable "close" buttons.
    backBtn.setAttribute('aria-label', SCREEN_PARENT[which] === null ? t('closeSettings') : t('settingsBack'))
    // scrollTop (not scrollTo): jsdom does not implement scrollTo, while the
    // property scrolls in the browser and round-trips in the jsdom tests.
    root.scrollTop = which === 'home' ? homeScroll : 0
  }

  const renderHome = () => {
    provList.replaceChildren()
    for (const p of payload.providers) {
      provList.appendChild(createProviderCard(p))
    }
    llmDefaultRow.valueEl.textContent = `${payload.default.provider} / ${payload.default.model}`
    renderWebSummary()
    // Unconfigured STT/TTS greys the row instead of showing an empty picker.
    if (payload.stt) {
      sttDefaultRow.valueEl.textContent = `${payload.stt.provider} / ${payload.stt.model}`
      sttDefaultRow.unit.classList.remove('opacity-55')
    } else {
      sttDefaultRow.valueEl.textContent = t('sttNotConfigured')
      sttDefaultRow.unit.classList.add('opacity-55')
    }
    if (payload.tts) {
      ttsDefaultRow.valueEl.textContent = `${payload.tts.provider} / ${payload.tts.model}`
      ttsDefaultRow.unit.classList.remove('opacity-55')
    } else {
      ttsDefaultRow.valueEl.textContent = t('ttsNotConfigured')
      ttsDefaultRow.unit.classList.add('opacity-55')
    }
    renderMenuValues()
  }

  const createProviderCard = (p: SettingsProvider): HTMLElement => {
    const card = createNode('div', {
      className: 'mx-0 mb-2.5 px-3.5 py-3 bg-card border border-hairline rounded-2xl cursor-pointer',
      attrs: { 'data-provider-card': '' },
    })
    const r1 = createElement('div', 'flex items-center gap-2')
    r1.append(createNode('div', { className: 'text-sm font-semibold flex-1', text: p.name }))
    r1.appendChild(createNode('span', { className: 'text-t3 text-[13px]', text: '›' }))

    const type = p.type ?? ''
    const label = TYPE_LABELS[type] ?? 'AUTO'
    const badgeClass = TYPE_BADGE_CLASS[type] ?? AUTO_BADGE_CLASS
    const r2 = createElement('div', 'flex items-center gap-2 mt-2')
    r2.append(
      createNode('span', { className: 'text-[10px] font-semibold rounded-md px-1.5 py-0.5 ' + badgeClass, text: label, attrs: { 'data-type-badge': '' } }),
      createNode('span', {
        className: 'text-[11px] text-t2 flex-1',
        text: t('modelsCount')(Object.keys(p.models ?? {}).length),
        attrs: {
          'data-i18n': 'modelsCount',
          'data-i18n-arg': String(Object.keys(p.models ?? {}).length),
        },
      }),
    )
    card.append(
      r1,
      createNode('div', {
        className: 'text-[11px] text-t3 font-mono mt-0.5 truncate',
        text: p.url,
      }),
      r2,
    )
    card.addEventListener('click', () => loadForm(p, false, payload.providers.indexOf(p)))
    return card
  }

  // ------------------------------------------------------------- edit form
  // Tile selection: uniform blue tint for every protocol — the AUDIO badge
  // on the card carries the green identity, the tiles stay one family.
  const protoSelTint = (selectedType: string | null) => {
    for (const t of protos) {
      const selected = selectedType !== null && t.p === selectedType
      t.el.classList.toggle('border-blue/50', selected)
      t.el.classList.toggle('bg-blue/10', selected)
      t.el.classList.toggle('border-hairline', !selected)
      t.el.classList.toggle('bg-ink2', !selected)
    }
  }

  const selectProto = (p: string) => {
    form.type = p
    updateFetchLabel()
    protoSelTint(p)
  }


  const loadForm = (p: SettingsProvider | null, isNew: boolean, index: number) => {
    form.isNew = isNew
    form.index = index
    const source: SettingsProvider = p
      ? (JSON.parse(JSON.stringify(p)) as SettingsProvider)
      : { name: '', url: '', type: 'openai', keys: [], models: {} }
    form.provider = source
    form.type = source.type ?? ''
    form.keys = source.keys && source.keys.length > 0 ? [...source.keys] : ['']
    form.models = source.models ?? {}
    form.kv = Object.entries(source.extra_params ?? {}).map(([k, v]) => ({ k, v: JSON.stringify(v) }))

    nameInput.value = source.name
    urlInput.value = source.url
    updateFetchLabel() // programmatic fill fires no input event — refresh the fetch label here

    const explicit = TYPE_LABELS[form.type] !== undefined
    protoSelTint(explicit ? form.type : null)

    renderKeys()
    renderModels()
    renderKV()
    testResult.replaceChildren()
    testResult.className = 'text-[11px] text-t2'
    delZone.replaceChildren()
    if (!isNew) {
      // Danger pill from the button factory (same conversion as the avatar
      // remove button): variant classes carry the danger token family,
      // className keeps the 11px centered row inside the card (twMerge drops
      // the conflicting variant text-sm/padding). Arming paints via inline
      // style.color — an inline style beats the variant's text-red class, so
      // the two-step arm below reads correctly on the factory button.
      const del = createTextButton({
        text: t('deleteProviderRow'),
        variant: 'danger',
        size: 'sm',
        className: 'text-[11px] text-center pt-2 w-full cursor-pointer',
      })
      del.setAttribute('data-delete-provider', '')
      // Last-provider guard runs OUTSIDE the two-step helper, before any
      // arming: it swallows the click the helper would arm on, so a vetoed
      // tap toasts and leaves the row un-armed.
      del.addEventListener('click', (ev) => {
        if (payload.providers.length > 1) return
        ev.stopImmediatePropagation()
        toast(t('oneProviderRequired'))
      })
      // Two-tap confirm — replaces the app's only window.confirm: first
      // tap arms (red + armed copy; the default-owner variant warns the
      // default will break), a 5s timer disarms, the second tap executes.
      // isDefault is computed at ARM time from the live name field.
      twoStepConfirm(del, {
        arm: () => {
          const isDefault =
            payload.default.provider !== '' && nameInput.value.trim() === payload.default.provider
          del.style.color = 'var(--color-danger)'
          del.textContent = isDefault ? t('deleteArmDefault') : t('deleteArm')
          del.setAttribute('aria-pressed', 'true')
        },
        disarm: () => {
          del.style.color = ''
          del.textContent = t('deleteProviderRow')
          del.setAttribute('aria-pressed', 'false')
        },
        confirm: () => {
          const next = payload.providers.filter((_, i) => i !== form.index)
          void persist(next, t('deletedRestorable'))
        },
      })
      delZone.appendChild(del)
    }
    showScreen('edit')
  }

  // Builds the wire provider from the current form state — the probe and the
  // PUT body both use it, so uncommitted edits are exactly what gets tested.
  const collectFormProvider = (): SettingsProvider => {
    const base = JSON.parse(JSON.stringify(form.provider)) as SettingsProvider
    base.name = nameInput.value.trim()
    base.url = urlInput.value.trim()
    base.type = form.type
    base.keys = form.keys.filter(Boolean)
    // Stable modality order on disk; empty model names (a fresh
    // "+ Add Model" row never filled in) are dropped, not saved.
    const models: Record<string, SettingsModelMeta> = {}
    for (const [n, mm] of Object.entries(form.models)) {
      if (!n.trim() || n.startsWith('__new_')) continue
      // Sort only when input exists — absent stays absent (round-trip
      // fidelity for models configured without modality metadata).
      models[n] = mm.input
        ? { ...mm, input: [...mm.input].sort((a, b) => modalityRank(a) - modalityRank(b)) }
        : mm
    }
    base.models = models
    const extra: Record<string, unknown> = {}
    for (const { k, v } of form.kv) {
      if (!k) continue
      try {
        extra[k] = JSON.parse(v)
      } catch {
        extra[k] = v
      }
    }
    if (Object.keys(extra).length > 0) base.extra_params = extra
    else delete base.extra_params
    return base
  }

  const renderKeys = () => {
    keyList.replaceChildren()
    form.keys.forEach((k, i) => {
      const row = createElement('div', 'flex items-center gap-1.5 mb-1.5')
      const inp = createNode('input', {
        className:
          'flex-1 px-3 py-2.5 bg-ink2 border border-hairline rounded-xl text-t1 text-[13px] font-mono outline-none focus:border-blue/40',
        props: { type: 'password', spellcheck: false, placeholder: t('phApiKey'), value: k },
      }) as HTMLInputElement
      inp.addEventListener('input', () => {
        form.keys[i] = inp.value
      })
      const eye = createNode('button', {
        className: 'w-[30px] h-9 bg-transparent border-none text-t3 flex items-center justify-center cursor-pointer shrink-0',
        attrs: { title: t('showHideTitle'), 'aria-label': t('showHideTitle'), type: 'button' },
      })
      eye.innerHTML = EYE
      eye.addEventListener('click', () => {
        const show = inp.type === 'password'
        inp.type = show ? 'text' : 'password'
        eye.innerHTML = show ? EYE_OFF : EYE
      })
      const del = createNode('button', {
        className: 'w-9 h-9 -mr-1 flex items-center justify-center text-[13px] text-red/70 active:text-red cursor-pointer select-none shrink-0 transition-colors',
        text: '✕',
        attrs: { type: 'button', 'aria-label': t('deleteKey') },
      })
      del.addEventListener('click', () => {
        form.keys.splice(i, 1)
        // Deleting the last row leaves one empty row — the provider must
        // still be editable without a key (probe then reports no key).
        if (form.keys.length === 0) form.keys = ['']
        renderKeys()
      })
      row.append(inp, eye, del)
      keyList.appendChild(row)
    })
  }
  addKeyBtn.addEventListener('click', () => {
    form.keys.push('')
    renderKeys()
  })

  const renderModels = () => {
    modelList.replaceChildren()
    const entries = Object.entries(form.models)
    // No empty-state box: with zero models the container hides and only
    // the manual add link remains.
    modelList.classList.toggle('hidden', entries.length === 0)
    for (const [name, m] of entries) {
      modelList.appendChild(createModelRow(name, m))
    }
  }

  const createModelRow = (name: string, m: SettingsModelMeta): HTMLElement => {
    const card = createNode('div', { className: 'border-b border-hairline last:border-b-0' })
    const mrow = createElement('div', 'flex items-center gap-2 px-3 py-2 cursor-pointer')
    mrow.setAttribute('data-model-row', '')
    // Audio models have no editable detail — the row is the name plus
    // delete, no disclosure chevron, no STT tag, no context counter.
    const isAudio = form.type === 'audio'
    // Leading disclosure chevron (left = expand in place; the provider
    // cards' right chevron means drill-in) and a lone trailing delete —
    // maximum separation, one trailing control per Material 3 lists.
    const chev = createNode('span', { className: 'text-t3 text-[15px] leading-none transition-transform', text: '›' })
    if (!isAudio) mrow.appendChild(chev)
    // The model name is the map key — an inline input (styled as plain
    // text until focused) so renaming and "+ Add Model" share one shape.
    const nameInp = createNode('input', {
      className: 'text-xs font-mono flex-1 min-w-0 truncate bg-transparent border border-transparent rounded-md px-1 -ml-1 py-0.5 text-t1 outline-none focus:border-blue/40',
      // Fresh rows carry a unique __new_N map key so unnamed rows don't
      // collide — but the user sees an empty field, not the key.
      props: { type: 'text', spellcheck: false, placeholder: t('phModelId'), value: name.startsWith('__new_') ? '' : name },
      attrs: { 'data-model-name': '' },
    }) as HTMLInputElement
    let currentKey = name
    // Focus taps must not bubble to mrow's toggle — collapsing the row
    // mid-rename on a phone is a daily-rage bug.
    nameInp.addEventListener('click', (e) => e.stopPropagation())
    nameInp.addEventListener('input', () => {
      const next = nameInp.value
      // Renaming onto an existing id would silently merge two models. The
      // text stays (a name whose PREFIX is an existing id must transit
      // through the collision — snapping mid-typing makes such names
      // untypable) and the field just flags red; the map is never re-keyed
      // while colliding, so it can never hold a duplicate key.
      const colliding = next !== '' && next !== currentKey && form.models[next] !== undefined
      nameInp.classList.toggle('border-red/50', colliding)
      // Both border-color siblings outrank or trail border-red/50 in the
      // cascade (focus: via specificity, transparent via source order), so
      // each must yield while the collision flag is up or red never shows.
      nameInp.classList.toggle('focus:border-blue/40', !colliding)
      nameInp.classList.toggle('border-transparent', !colliding)
      if (colliding || next === currentKey) return
      // re-key preserving position
      const rebuilt: Record<string, SettingsModelMeta> = {}
      for (const [k, v] of Object.entries(form.models)) {
        rebuilt[k === currentKey ? next : k] = v
      }
      form.models = rebuilt
      currentKey = next
    })
    nameInp.addEventListener('blur', () => {
      // Committing a collision would be the merge the input handler
      // refused — snap to the row's valid key; the map was never polluted.
      const v = nameInp.value
      if (v !== '' && v !== currentKey && form.models[v] !== undefined) {
        nameInp.value = currentKey
        nameInp.classList.remove('border-red/50')
        nameInp.classList.add('focus:border-blue/40', 'border-transparent')
      }
    })
    mrow.appendChild(nameInp)
    // Input-modality chips, exactly as configured (text/image/video/…);
    // thinking stays editable in the detail rows but is not surfaced here.
    // The chips render into a container the detail's INPUT toggle can
    // refresh in place — a list-wide re-render would collapse open rows.
    const mods = createElement('span', 'flex items-center gap-1')
    const renderMods = () => {
      mods.replaceChildren()
      const sorted = [...(m.input ?? [])].sort((a, b) => modalityRank(a) - modalityRank(b))
      for (const mod of sorted) {
        mods.appendChild(createNode('span', { className: 'text-[10px] text-[#9D5CFF] bg-ink3 rounded px-1.5 py-0.5', text: mod }))
      }
    }
    if (!isAudio) {
      renderMods()
      mrow.appendChild(mods)
      mrow.appendChild(createNode('span', { className: 'text-[10px] text-t3 bg-ink3 rounded px-1.5 py-0.5', text: `${m.context ?? ''}` }))
    }
    // STT tag when this row IS the configured stt default (audio provider):
    // the one marker that says which voice model the mic actually uses.
    if (
      payload.stt &&
      payload.stt.provider === form.provider?.name &&
      payload.stt.model === currentKey
    ) {
      mrow.appendChild(
        createNode('span', {
          className: 'text-[10px] text-[#7fd4ff] bg-blue/10 rounded-full px-1.5 py-0.5 font-semibold',
          text: 'STT',
          attrs: { 'data-stt-badge': '' },
        }),
      )
    }
    if (
      payload.tts &&
      payload.tts.provider === form.provider?.name &&
      payload.tts.model === currentKey
    ) {
      mrow.appendChild(
        createNode('span', {
          className: 'text-[10px] text-[#7fd4ff] bg-blue/10 rounded-full px-1.5 py-0.5 font-semibold',
          text: 'TTS',
          attrs: { 'data-tts-badge': '' },
        }),
      )
    }
    // 36px hit box around a small glyph — a bare 11px span has a tap
    // target far below thumb accuracy on a phone (Material floor: 48dp).
    const mdel = createNode('span', {
      className: 'w-9 h-9 -mr-2 flex items-center justify-center text-[13px] text-red/70 active:text-red cursor-pointer select-none transition-colors',
      text: '✕',
      attrs: { 'data-model-del': '' },
    })
    mrow.appendChild(mdel)

    const detail = createElement('div', 'hidden border-t border-hairline px-3 pb-3')
    const prow = (label: string, ...kids: Node[]) => {
      const row = createElement('div', 'flex items-center gap-2 mt-2.5')
      row.append(createNode('div', { className: 'text-[11px] text-t2 w-[76px] shrink-0', text: label }), ...kids)
      return row
    }
    const smallInput = (value: string | number | undefined, oninput: (v: string) => void) => {
      const inp = createNode('input', {
        className: 'flex-1 px-2.5 py-1.5 bg-ink2 border border-hairline rounded-xl text-t1 text-xs font-mono outline-none focus:border-blue/40',
        props: { type: 'text', spellcheck: false, value: String(value ?? '') },
      }) as HTMLInputElement
      inp.addEventListener('input', () => oninput(inp.value))
      return inp
    }
    if (form.type === 'audio') {
      // Chat session params (context/max_tokens/modality/thinking) are
      // meaningless for voice models — the note answers the natural
      // "where do I set the context window?" question instead of four
      // dead fields.
      detail.append(createNode('div', { className: 'mt-2.5 text-[11px] text-t3', ...L('sttModelNoParams') }))
    } else {
      detail.append(
        prow(t('contextLabel'), smallInput(m.context, (v) => (m.context = v))),
        prow(t('maxTokensLabel'), smallInput(m.max_tokens, (v) => (m.max_tokens = v))),
      )
    }
    const segRow = (label: string, seg: HTMLElement) => detail.appendChild(prow(label, seg))
    const seg = createElement('div', 'flex gap-1 flex-1')
    for (const kind of ['text', 'image', 'audio', 'video'] as const) {
      const b = createNode('button', {
        className: '',
        text: kind === 'text' ? t('textModality') : kind === 'image' ? t('imageModality') : kind === 'audio' ? t('audioModality') : t('videoModality'),
        attrs: { type: 'button' },
      })
      segBtnStyle(b, (m.input ?? []).includes(kind))
      b.addEventListener('click', (e) => {
        e.stopPropagation()
        const arr = (m.input ??= [])
        const idx = arr.indexOf(kind)
        if (idx >= 0) arr.splice(idx, 1)
        else arr.push(kind)
        // idx is the PRE-mutation state — selected iff it was absent
        // (we just added it). In-place restyle; renderModels() would
        // collapse every open detail row.
        segBtnStyle(b, idx < 0)
        renderMods()
      })
      seg.appendChild(b)
    }
    if (form.type !== 'audio') segRow(t('inputLabel'), seg)
    const tseg = createElement('div', 'flex gap-1 flex-1')
    const current = m.thinking ?? 'auto'
    for (const opt of THINK_OPTS) {
      const b = createNode('button', {
        className: '',
        text: opt,
        attrs: { type: 'button' },
      })
      segBtnStyle(b, opt === current)
      b.addEventListener('click', (e) => {
        e.stopPropagation()
        m.thinking = opt
        for (const sib of tseg.children) segBtnStyle(sib as HTMLElement, sib === b)
      })
      tseg.appendChild(b)
    }
    if (form.type !== 'audio') segRow(t('thinkingLabel'), tseg)

    mrow.addEventListener('click', (e) => {
      if ((e.target as HTMLElement).isSameNode(mdel)) {
        // currentKey, not the render-time `name` — a renamed row's closure
        // key is stale, and the first ✕ click would silently no-op.
        delete form.models[currentKey]
        renderModels()
        return
      }
      if (isAudio) return
      const open = detail.classList.toggle('hidden')
      chev.classList.toggle('rotate-90', !open)
    })
    card.append(mrow, detail)
    return card
  }

  let newModelSeq = 0
  addModelBtn.addEventListener('click', () => {
    // Inline like Add Key / Add Param: an empty model row whose NAME is
    // an editable input (the map key). Placeholder keys must be UNIQUE —
    // a shared '' key made each Add overwrite the previous unnamed row.
    const name = `__new_${++newModelSeq}`
    form.models[name] =
      form.type === 'audio'
        ? {}
        : { context: '200k', max_tokens: '32k', input: ['text'], thinking: 'auto' }
    renderModels()
  })

  const renderKV = () => {
    kvBody.replaceChildren()
    kvBody.classList.toggle('hidden', form.kv.length === 0)
    form.kv.forEach((row0, i) => {
      const row = createElement('div', 'flex gap-2 items-center border-b border-hairline last:border-b-0 pl-3 pr-1.5 py-1')
      const kInp = createNode('input', {
        className: 'flex-[2] min-w-0 px-2 py-1.5 bg-ink3 border border-hairline rounded-xl text-t1 text-[11px] font-mono text-center outline-none focus:border-blue/40',
        props: { type: 'text', spellcheck: false, placeholder: t('phParamName'), value: row0.k },
      }) as HTMLInputElement
      kInp.addEventListener('input', () => (form.kv[i].k = kInp.value))
      const vInp = createNode('input', {
        className: 'flex-[3] min-w-0 px-2 py-1.5 bg-ink3 border border-hairline rounded-xl text-t1 text-[11px] font-mono text-center outline-none focus:border-blue/40',
        props: { type: 'text', spellcheck: false, placeholder: t('phParamValue'), value: row0.v },
      }) as HTMLInputElement
      vInp.addEventListener('input', () => (form.kv[i].v = vInp.value))
      const del = createNode('span', {
        className: 'w-9 h-9 flex items-center justify-center text-[13px] text-red/70 active:text-red cursor-pointer select-none transition-colors',
        text: '✕',
        attrs: { 'data-kv-del': '' },
      })
      del.addEventListener('click', () => {
        form.kv.splice(i, 1)
        renderKV()
      })
      row.append(kInp, vInp, del)
      kvBody.appendChild(row)
    })
  }
  kvAdd.addEventListener('click', () => {
    form.kv.push({ k: '', v: '' })
    renderKV()
  })

  // ------------------------------------------------------------ fetch models
  fetchModelsBtn.addEventListener('click', () => {
    fetchModelsBtn.textContent = t('fetching')
    void (async () => {
      try {
        const res = await fetchProviderModels(urlInput.value.trim(), form.keys.find(Boolean) ?? '', form.type, isFreeFetch())
        if (res.mode === 'fetched') {
          const newIDs = res.models
            .map((entry) => (typeof entry === 'string' ? entry : entry.id))
            .filter(Boolean)
          // Zero results mirrors the Go startup guard: an empty fetch is
          // treated as transient — never wipe the managed set with it.
          if (isFreeFetch() && newIDs.length === 0) {
            updateFetchLabel()
            return
          }
          const managed = isFreeFetch() ? new Set(form.provider?.free_fetched ?? []) : null
          if (managed) {
            // The free fetch OWNS its previous set: ids that dropped out of
            // the current top-10 are removed; hand-added models survive.
            // An id hand-configured and ALSO returned by the fetch joins the
            // managed set — the next refresh overwrites the hand metadata.
            for (const old of managed) {
              if (!newIDs.includes(old)) delete form.models[old]
            }
          }
          let added = 0
          for (const entry of res.models) {
            const id = typeof entry === 'string' ? entry : entry.id
            if (!id) continue
            // Hand-configured entries (present but never fetched) keep
            // their metadata; auto-managed ones refresh in place.
            const isNew = !form.models[id]
            if (!isNew && !managed?.has(id)) continue
            // Audio models take no chat session params — meta stays empty so
            // the detail row renders the voice-specific note instead.
            form.models[id] =
              form.type === 'audio'
                ? {}
                : {
                    context: typeof entry === 'object' && entry.context ? entry.context : '1M',
                    max_tokens: '32k',
                    input: typeof entry === 'object' && entry.input?.length ? entry.input : ['text'],
                    thinking: 'auto',
                  }
            if (isNew) added++
          }
          if (managed) form.provider!.free_fetched = newIDs
          renderModels()
          toast(
            added > 0
              ? t('fetchedModels')(res.models.length, added)
              : t('allModelsConfigured'),
          )
        } else if (res.mode === 'manual') {
          toast(t('anthropicNoModelList'))
        } else {
          toast(res.error)
        }
      } finally {
        updateFetchLabel()
      }
    })()
  })

  // ------------------------------------------------------------ test button
  testBtn.addEventListener('click', () => {
    const first = Object.keys(form.models)[0] ?? 'provider'
    testResult.replaceChildren()
    testBtn.textContent = '…'
    testResult.textContent = t('pinging')(first)
    void (async () => {
      try {
        const res = await testProvider(collectFormProvider())
        if (res.ok) {
          testResult.className = 'text-[11px] text-green'
          testResult.textContent = `✓ ${res.latencyMs ?? 0}ms`
        } else {
          testResult.className = 'text-[11px] text-red'
          testResult.textContent = `✗ ${res.error ?? 'failed'}`
        }
      } catch (err) {
        // daemon restarting → connection refused: fetch rejects, no HTTP status
        testResult.className = 'text-[11px] text-red'
        testResult.textContent = `✗ ${err instanceof Error ? err.message : 'network error'}`
      } finally {
        testBtn.textContent = t('testBtn')
      }
    })()
  })

  // ------------------------------------------------------------- save/delete
  const persist = async (next: SettingsProvider[], successMsg: string) => {
    try {
      await saveSettings(next)
      payload = await fetchSettings()
      // Providers may have been renamed/repointed — the cached task maps are
      // keyed by name and would answer for the wrong shape. Refetch on next
      // panel open.
      audioTasks.clear()
      audioTaskFetches.clear()
      renderHome()
      showScreen('providers')
      toast(successMsg)
    } catch (e) {
      // Stay on the edit screen — the user's form state is untouched.
      toast(t('saveFailed')((e as Error).message))
    }
  }

  saveBtn.addEventListener('click', () => {
    const name = nameInput.value.trim()
    const url = urlInput.value.trim()
    if (!name || !url) {
      toast(t('nameUrlRequired'))
      return
    }
    // Validate the COLLECTED form, not the raw key count: collect drops
    // unnamed (placeholder-key) rows, so a screen showing one unnamed row
    // would otherwise pass here and 400 on the server instead.
    const edited = collectFormProvider()
    if (Object.keys(edited.models).length === 0) {
      toast(t('oneModelRequired'))
      return
    }
    const next = [...payload.providers]
    if (form.isNew) next.push(edited)
    else next[form.index] = edited
    void persist(next, t('savedBackedUp'))
  })

  cancelBtn.addEventListener('click', () => showScreen('providers'))
  backBtn.addEventListener('click', () => {
    // One level per tap; only home has no parent and leaves Settings entirely.
    const parent = SCREEN_PARENT[curScreen]
    if (parent === null) close()
    else showScreen(parent)
  })

  // ------------------------------------------------------------------ open
  let systemPollTimer: ReturnType<typeof setInterval> | null = null
  const open = () => {
    opened = true
    root.style.display = ''
    homeScroll = 0
    if (systemPollTimer) clearInterval(systemPollTimer)
    void refreshSystem()
    systemPollTimer = setInterval(() => { void refreshSystem() }, 5000)
    void fetchSettings()
      .then((p) => {
        payload = p
      })
      .catch((e: Error) => {
        payload = { providers: [], default: { provider: '', model: '' } }
        toast(t('loadFailed')(e.message))
      })
      .finally(() => {
        renderHome()
        showScreen('home')
      })
    // Independent fetches: a status/device failure must not blank the page.
    void refreshReloadStatus()
    void loadPlugins()
    void fetchRemoteDevices()
      .then((list) => {
        devicesState = list
        renderDeviceList()
      })
      .catch(() => {})
  }
  const close = () => {
    opened = false
    root.style.display = 'none'
    if (systemPollTimer) { clearInterval(systemPollTimer); systemPollTimer = null }
    // The shell's undock hook: the home-level back button is the only
    // self-close entry, and it funnels through this close.
    opts.onSelfClose?.()
  }

  return { root, open, close, isOpen: () => opened }
}
