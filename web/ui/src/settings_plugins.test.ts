import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import fs from 'node:fs'
import path from 'node:path'
import { setLocale } from './i18n'
import { refreshPluginCard, recordedUiHash } from './plugin_host'
import {
  createSettingsPage, fetchPlugins, setPluginEnabled,
  type SettingsPlugin, type ReloadStatus, type ReloadReport,
  type RuntimeSnapshot, type RuntimeInstallState,
} from './settings'

vi.mock('./upgrade_mode', () => ({ refuseUpgrade: vi.fn() }))
vi.mock('./ws', () => ({ markUpgrading: vi.fn() }))
vi.mock('./avatar_crop', () => ({ openAvatarCropper: vi.fn() }))
// log.ts's ring buffer is module state with no reset hook; mock it with a
// resettable twin (settings.test.ts:53-82) so every test starts empty.
const logMock = vi.hoisted(() => {
  const buffer: string[] = []
  return {
    buffer,
    getDebugLogs: (): string[] => buffer.slice(),
    pushDebugLog: (...args: unknown[]): void => { buffer.push(args.map((a) => String(a)).join(' ')) },
  }
})
vi.mock('./log', () => ({
  getDebugLogs: logMock.getDebugLogs,
  pushDebugLog: logMock.pushDebugLog,
}))

// The JSON the daemon's GET /api/settings/plugins produces for the shipped
// plugins/ tree — names, versions, descriptions and helper lists verbatim.
const APPS_DESC = 'Open Connector app gateway: search, inspect and run connected SaaS actions'
const BROWSER_DESC = 'Structured browser control: accessibility-first snapshots, ref-based interaction, session persistence, live view'
const TERMINAL_DESC = 'Interactive local bash sessions in the wui (xterm.js over host.spawn)'
const APPS_SKILL_DESC = 'Operate connected SaaS apps (mail, chat, docs, ...) through the local Open Connector gateway via the apps.* harness — list usable apps, search actions, read parameter guides, execute. Use when the user wants something DONE inside an app (send, post, create, look up) rather than browsed.'
const BROWSER_SKILL_DESC = 'Browser structured-operation discipline — AX snapshot first, ref-based targeting, code-orchestrated loops. Attach modes: references/env-setup.md; edge-case rules: references/rules.md'
const PILOT_DESC = 'Browser long-task subagent — for background/parallel browsing, or tasks exceeding ~50 tool calls that need mid-flight judgment. Follows the browser:automation skill discipline; process snapshots never flow back to the main conversation; returns conclusions and key evidence only.'
const HOOK_DESC = 'Close the tabs a task opened on Stop, keep the base tab'
const APPS_HELPERS = ['search', 'guide', 'run', 'list', 'browse', 'connections']
const BROWSER_HELPERS = ['setMode', 'mode', 'snapshot', 'goto', 'find', 'click', 'type', 'select', 'waitText', 'waitGone', 'evaluate', 'shot', 'tabBaseline', 'tabCleanup', 'vshot', 'vclick']
const OC_BINARY = 'open-connector'
const OC_VERSION = 'v1.11.0'

const PLUGINS: SettingsPlugin[] = [
  {
    name: 'apps', displayName: 'Apps', version: '0.2.0', description: APPS_DESC, enabled: true,
    skills: [{ name: 'automation', description: APPS_SKILL_DESC }], agents: [], hooks: [],
    replHelpers: APPS_HELPERS,
    services: [{ id: 'oc', binary: OC_BINARY, version: OC_VERSION, state: 'ready', hostPort: 34567 }],
  },
  {
    name: 'browser', displayName: 'Browser', version: '0.4.0', description: BROWSER_DESC, enabled: true,
    skills: [{ name: 'automation', description: BROWSER_SKILL_DESC }],
    agents: [{ name: 'pilot', description: PILOT_DESC }],
    hooks: [{ name: 'Stop', description: HOOK_DESC }],
    replHelpers: BROWSER_HELPERS, services: [],
  },
  {
    name: 'terminal', displayName: 'Terminal', version: '0.1.0', description: TERMINAL_DESC, enabled: false,
    skills: [], agents: [], hooks: [], replHelpers: [], services: [],
  },
]

const ITEM_NAME = 'font-mono text-[12px] font-semibold text-t1 opacity-80 break-all'
const ITEM_DESC = 'text-t3 text-[11px] leading-[1.55]'

interface PluginsMockOptions {
  plugins?: SettingsPlugin[]
  pluginsGetError?: boolean
  pluginsMalformed?: boolean
  onPutPlugin?: (name: string, enabled: boolean) => void
  pluginPutError?: string
  pluginPutGate?: Promise<void> // resolves the PUT when the test says so (in-flight case)
  reloadGate?: Promise<void> // resolves POST /api/settings/reload when the test says so
  reloadReport?: ReloadReport // the POST's answer; OK_REPORT when omitted
  reloadError?: boolean // POST answers 500, so postReloadConfig rejects
  reloadStatus?: ReloadStatus
  // The apps runtime snapshot: the default is connector-installed (the
  // packaged legacy shape), so only install-flow tests opt out.
  runtimes?: RuntimeSnapshot
  runtimesGetError?: boolean // GET answers 404 — the older-daemon fallback
  // Scripted GET answers, consumed one per call (the first feeds the initial
  // loadPlugins fetch); 'reject' simulates a network failure. Past the end,
  // the default (installed) answers.
  runtimesGetScript?: Array<RuntimeSnapshot | 'reject'>
  installPostGate?: Promise<void> // resolves POST install when the test says so
  installPostReject?: boolean // POST install rejects (network failure)
  installPostStatus?: number // POST install answers this status with installPostError
  installPostError?: string
  onInstallPost?: () => void
}

const PAYLOAD = { providers: [], default: { provider: '', model: '' } }
const SYNCED_STATUS: ReloadStatus = {
  sources: [
    { id: 'settings_json', name: 'settings.json', scope: 'global', state: 'synced', paths: ['~/.gbot/settings.json'] },
    { id: 'memory_md', name: 'MEMORY.md', scope: 'memory', state: 'synced', paths: ['~/.gbot/projects/-tmp-w/memory/MEMORY.md'] },
    { id: 'system_md', name: 'SYSTEM.md', scope: 'global', state: 'builtin', paths: [] },
    { id: 'soul_md', name: 'SOUL.md', scope: 'global', state: 'synced', paths: ['~/.gbot/SOUL.md'] },
  ],
  stale: 0,
}
const OK_REPORT: ReloadReport = { applied: true, phase: 4, files: [], counts: { reloaded: 0, unchanged: 0, failed: 0 }, promptChanged: false, enginesRefreshed: 0, settingsChanged: true, lastReloadAt: '2026-12-02T00:00:00Z' }
// A Phase-1 abort: a broken hooks file inside a plugin fails the strict load
// and nothing is applied (the same shape settings.test.ts's report carries).
const ABORTED_REPORT: ReloadReport = {
  applied: false, phase: 1,
  err: '/home/u/.gbot/plugins/browser/hooks/hooks.json: invalid hooks.json: invalid character',
  files: [{ path: '~/.gbot/plugins/browser/hooks/hooks.json', status: 'failed', errLine: 'invalid hooks.json: invalid character' }],
  counts: { reloaded: 0, unchanged: 0, failed: 1 },
  promptChanged: false, enginesRefreshed: 0, settingsChanged: false, lastReloadAt: '2026-12-02T00:00:01Z',
}

function makeFetchHandler(opts: PluginsMockOptions = {}) {
  let current: SettingsPlugin[] = structuredClone(opts.plugins ?? PLUGINS)
  const runtimeDefault = (): RuntimeSnapshot => opts.runtimes ?? runtime({ installed: true })
  return vi.fn(async (url: string, init?: RequestInit) => {
    const method = init?.method ?? 'GET'
    if (url === '/api/settings/providers') return { ok: true, status: 200, json: async () => structuredClone(PAYLOAD) }
    if (url === '/api/admin/restart') return { ok: true, status: 200, json: async () => ({ busy: false, items: [], upgradable: false, build: 'dev' }) }
    if (url === '/api/settings/remotedesktop') return { ok: true, status: 200, json: async () => ({ devices: [] }) }
    if (url.startsWith('/api/avatar/') && method === 'HEAD') return { ok: false, status: 404, headers: new Headers() }
    if (url === '/api/reload/status') return { ok: true, status: 200, json: async () => opts.reloadStatus ?? SYNCED_STATUS }
    if (url === '/api/settings/reload' && method === 'POST') {
      if (opts.reloadGate) await opts.reloadGate
      if (opts.reloadError) return { ok: false, status: 500, json: async () => ({}) }
      return { ok: true, status: 200, json: async () => structuredClone(opts.reloadReport ?? OK_REPORT) }
    }
    if (url === '/api/plugins/apps/runtimes' && method === 'GET') {
      if (opts.runtimesGetScript) {
        const step = opts.runtimesGetScript.shift()
        if (step === 'reject') throw new Error('runtimes fetch failed: network down')
        if (step) return { ok: true, status: 200, json: async () => structuredClone(step) }
      }
      if (opts.runtimesGetError) return { ok: false, status: 404, json: async () => ({}) }
      return { ok: true, status: 200, json: async () => runtimeDefault() }
    }
    if (url === '/api/plugins/apps/runtimes/install' && method === 'POST') {
      if (opts.installPostReject) throw new Error('install failed: network down')
      if (opts.installPostStatus) return { ok: false, status: opts.installPostStatus, json: async () => ({ error: opts.installPostError }) }
      if (opts.installPostGate) await opts.installPostGate
      opts.onInstallPost?.()
      return { ok: true, status: 202, json: async () => ({ ok: true }) }
    }
    if (url === '/api/settings/plugins') {
      if (opts.pluginsGetError) return { ok: false, status: 500, json: async () => ({}) }
      if (opts.pluginsMalformed) return { ok: true, status: 200, json: async () => ({ providers: [], default: { provider: '', model: '' } }) }
      return { ok: true, status: 200, json: async () => ({ plugins: structuredClone(current) }) }
    }
    if (url.startsWith('/api/settings/plugins/') && method === 'PUT') {
      const name = decodeURIComponent(url.slice('/api/settings/plugins/'.length))
      const body = JSON.parse(String(init?.body)) as { enabled: boolean }
      if (opts.pluginPutGate) await opts.pluginPutGate
      if (opts.pluginPutError) return { ok: false, status: 500, json: async () => ({ error: opts.pluginPutError }) }
      opts.onPutPlugin?.(name, body.enabled)
      current = current.map((p) => (p.name === name ? { ...p, enabled: body.enabled } : p))
      return { ok: true, status: 200, json: async () => ({ ok: true }) }
    }
    throw new Error('unexpected fetch ' + method + ' ' + url)
  })
}

type FetchMock = ReturnType<typeof makeFetchHandler>
type Page = ReturnType<typeof createSettingsPage>

const callsTo = (mock: FetchMock, url: string) => mock.mock.calls.filter((c) => c[0] === url)
const runtimeCalls = (mock: FetchMock) => callsTo(mock, '/api/plugins/apps/runtimes')

// runtime builds a daemon runtime snapshot: the connector version rides only
// when installed; install state fields default to idle.
const runtime = (installed: boolean, install: Partial<RuntimeInstallState> = {}): RuntimeSnapshot => ({
  connector: { installed, version: installed ? OC_VERSION : '' },
  install: { running: false, phase: '', progress: 0, error: '', ...install },
})

function q<T extends HTMLElement = HTMLElement>(root: ParentNode, sel: string): T {
  const el = root.querySelector(sel)
  if (!el) throw new Error('missing ' + sel)
  return el as T
}
const prow = (page: Page, name: string) => q(page.root, `[data-plugin="${name}"]`)
const switchOf = (page: Page, name: string) => q<HTMLButtonElement>(prow(page, name), '[data-plugin-switch]')
const panelOf = (page: Page, name: string) => q(prow(page, name), '[data-plugin-panel]')
const rowChev = (page: Page, name: string) => q(prow(page, name), '[data-plugin-row]').lastElementChild as HTMLElement
const headOf = (page: Page, key: string) => q(page.root, `[data-plugin-section="${key}"]`)
const itemsOf = (page: Page, key: string) => {
  const el = headOf(page, key).nextElementSibling
  if (!el) throw new Error('missing items for ' + key)
  return el as HTMLElement
}
const sectionNames = (page: Page, name: string) =>
  [...prow(page, name).querySelectorAll('[data-plugin-section]')].map((e) => e.getAttribute('data-plugin-section'))
const headCount = (page: Page, key: string) => headOf(page, key).children[1].textContent
const expand = (page: Page, name: string) => q(prow(page, name), '[data-plugin-row]').click()
const openSection = (page: Page, key: string) => headOf(page, key).click()
const pluginsPanel = (page: Page) => q(page.root, '[data-menu-panel="plugins"]')

// Drains the fetch → json → render promise chain (chat.test.ts's idiom) so
// the post-fetch DOM is what gets asserted, even when it is visually identical
// to the pre-fetch state (hidden section).
const flushMicrotasks = async (): Promise<void> => {
  for (let i = 0; i < 12; i++) await Promise.resolve()
}

async function openPage(
  mock: FetchMock,
  expectedRows = 3,
  opts: {
    onPluginsChanged?: () => void
    onPluginUpdates?: (updates: Array<{ name: string; uiHash: string }>) => void
    onPluginRefresh?: (name: string, uiHash: string) => void
  } = {},
) {
  vi.stubGlobal('fetch', mock)
  const page = createSettingsPage(opts)
  document.body.appendChild(page.root)
  const priorGets = callsTo(mock, '/api/settings/plugins').length
  page.open()
  await vi.waitFor(() => { expect(page.root.querySelectorAll('[data-provider-card]').length).toBe(0) })
  await vi.waitFor(() => { expect(callsTo(mock, '/api/settings/plugins').length).toBe(priorGets + 1) })
  await flushMicrotasks()
  expect(page.root.querySelectorAll('[data-plugin]').length).toBe(expectedRows)
  return page
}

beforeEach(() => {
  setLocale('en')
  Element.prototype.scrollIntoView = vi.fn()
  logMock.buffer.length = 0
})

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.removeItem('gbot-language')
  document.body.innerHTML = ''
})

describe('plugins section', () => {
  it('open() GETs /api/settings/plugins once and renders one row per plugin in wire order', async () => {
    const mock = makeFetchHandler()
    const page = await openPage(mock)

    expect([...page.root.querySelectorAll('[data-plugin]')].map((e) => e.getAttribute('data-plugin'))).toEqual(['apps', 'browser', 'terminal'])
    expect(callsTo(mock, '/api/settings/plugins')).toHaveLength(1)
    const apps = prow(page, 'apps')
    expect(apps.className).toBe('border-b border-hairline last:border-b-0')
    const row = q(apps, '[data-plugin-row]')
    expect(row.className).toBe('grid grid-cols-[1fr_auto_auto] items-center gap-3 py-[11px] cursor-pointer select-none')
    const nameLine = q(q(apps, '.min-w-0'), 'div')
    expect(nameLine.textContent).toBe('Appsv0.2.0')
    const ver = q(nameLine, '[data-plugin-version]')
    expect(ver.textContent).toBe('v0.2.0')
    expect(ver.className).toBe('text-t3 text-[11px] font-normal ml-1.5')
    const desc = q(apps, '[data-plugin-desc]')
    expect(desc.textContent).toBe(APPS_DESC)
    expect(desc.className).toBe('text-t3 text-[11px] leading-[1.5] mt-0.5 truncate')
    // Scoped to the menu row: it is the only node carrying the anchor now
    // that the section label is gone.
    const label = q(q(page.root, '[data-menu-row="plugins"]'), '[data-i18n="pluginsSection"]')
    expect(label.textContent).toBe('PLUGINS')
    // Home order: one menu card — the tools panel's Web entry replaces the old
    // 工具 label + card, and the GENERAL rows close the same card with no
    // section label of their own; the plugin rows sit directly in the plugins
    // panel, which lives inside the menu card under its row.
    const home = q(page.root, '[data-screen="home"]')
    expect(home.children.length).toBe(1)
    const menuCard = q(page.root, '[data-menu-card]')
    expect(q(page.root, '[data-general-row]').closest('.mx-3')).toBe(menuCard)
    expect(home.lastElementChild).toBe(menuCard)
    expect(page.root.querySelector('[data-web-card]')).toBeNull()
    expect([...pluginsPanel(page).children]).toEqual([...page.root.querySelectorAll('[data-plugin]')])
    expect(pluginsPanel(page).parentElement).toBe(menuCard)
    expect(q(page.root, '[data-menu-value="plugins"]').textContent).toBe('3')
  })

  it('the switch mirrors enabled: .on + aria-checked, and the prow carries data-plugin-enabled only when enabled', async () => {
    const page = await openPage(makeFetchHandler())
    const on = switchOf(page, 'apps')
    expect(on.className).toBe('plugin-switch on')
    expect(on.getAttribute('aria-checked')).toBe('true')
    expect(on.getAttribute('role')).toBe('switch')
    expect(on.tagName).toBe('BUTTON')
    expect(on.getAttribute('aria-label')).toBe('Apps')
    const off = switchOf(page, 'terminal')
    expect(off.className).toBe('plugin-switch')
    expect(off.getAttribute('aria-checked')).toBe('false')
    expect(prow(page, 'apps').hasAttribute('data-plugin-enabled')).toBe(true)
    expect(prow(page, 'terminal').hasAttribute('data-plugin-enabled')).toBe(false)
  })

  it('a switch click runs PUT → reload → status refetch in that order, flips the switch without toggling the row, and tells the shell once', async () => {
    const onPut = vi.fn()
    const onPluginsChanged = vi.fn()
    const mock = makeFetchHandler({ onPutPlugin: onPut })
    const page = await openPage(mock, 3, { onPluginsChanged })
    expect(callsTo(mock, '/api/reload/status')).toHaveLength(1)

    switchOf(page, 'apps').click()
    await vi.waitFor(() => { expect(switchOf(page, 'apps').getAttribute('aria-checked')).toBe('false') })
    await vi.waitFor(() => { expect(callsTo(mock, '/api/reload/status')).toHaveLength(2) })
    await vi.waitFor(() => { expect(callsTo(mock, '/api/settings/plugins')).toHaveLength(2) })

    const order = mock.mock.calls
      .filter((c) => c[0] === '/api/settings/plugins/apps' || c[0] === '/api/settings/reload' || c[0] === '/api/reload/status')
      .map((c) => (c[1]?.method ?? 'GET') + ' ' + c[0])
    expect(order).toEqual([
      'GET /api/reload/status', // open()
      'PUT /api/settings/plugins/apps',
      'POST /api/settings/reload',
      'GET /api/reload/status',
    ])
    expect(panelOf(page, 'apps').classList.contains('hidden')).toBe(true)
    expect(rowChev(page, 'apps').classList.contains('rotate-90')).toBe(false)
    expect(onPut).toHaveBeenCalledTimes(1)
    expect(onPut).toHaveBeenCalledWith('apps', false)
    const put = callsTo(mock, '/api/settings/plugins/apps')
    expect(put).toHaveLength(1)
    expect(put[0][1]?.method).toBe('PUT')
    expect(put[0][1]?.body).toBe('{"enabled":false}')
    expect(switchOf(page, 'apps').className).toBe('plugin-switch')
    expect(switchOf(page, 'apps').getAttribute('aria-checked')).toBe('false')
    expect(switchOf(page, 'apps').disabled).toBe(false)
    expect(prow(page, 'apps').hasAttribute('data-plugin-enabled')).toBe(false)
    expect(onPluginsChanged).toHaveBeenCalledTimes(1)
    // applied:true has nothing to show: the 配置 row stays as it was.
    expect(q(page.root, '[data-reload-panel]').classList.contains('hidden')).toBe(true)
  })

  it('the switch stays disabled — and unflipped — across the PUT and the reload that applies it', async () => {
    let release!: () => void
    const gate = new Promise<void>((r) => { release = r })
    const mock = makeFetchHandler({ reloadGate: gate })
    const page = await openPage(mock)
    const btn = switchOf(page, 'apps')

    btn.click()
    expect(btn.disabled).toBe(true)
    await vi.waitFor(() => { expect(callsTo(mock, '/api/settings/reload')).toHaveLength(1) })
    expect(btn.disabled).toBe(true) // the PUT answered; the reload is still pending
    expect(btn.getAttribute('aria-checked')).toBe('true')
    release()
    await vi.waitFor(() => { expect(switchOf(page, 'apps').getAttribute('aria-checked')).toBe('false') })
    expect(switchOf(page, 'apps').disabled).toBe(false)
  })

  it('a failed PUT toasts the server error, never fires the reload, and leaves the switch and expansion untouched', async () => {
    const onPluginsChanged = vi.fn()
    const mock = makeFetchHandler({ pluginPutError: 'plugin save failed' })
    const page = await openPage(mock, 3, { onPluginsChanged })

    switchOf(page, 'apps').click()
    await vi.waitFor(() => { expect(q(page.root, '[data-toast]').textContent).toBe('Save failed: plugin save failed') })

    expect(callsTo(mock, '/api/settings/reload')).toHaveLength(0)
    expect(switchOf(page, 'apps').className).toBe('plugin-switch on')
    expect(switchOf(page, 'apps').getAttribute('aria-checked')).toBe('true')
    expect(switchOf(page, 'apps').disabled).toBe(false)
    expect(panelOf(page, 'apps').classList.contains('hidden')).toBe(true)
    expect(onPluginsChanged).not.toHaveBeenCalled()
    // The failure path still re-reads the sources so the 配置 row cannot lag.
    await vi.waitFor(() => { expect(callsTo(mock, '/api/reload/status')).toHaveLength(2) })
    expect(callsTo(mock, '/api/settings/plugins')).toHaveLength(1)
  })

  it('a reload that rejects toasts, keeps the switch on the live state, skips the shell hook, and still refetches the status', async () => {
    const onPluginsChanged = vi.fn()
    const mock = makeFetchHandler({ reloadError: true })
    const page = await openPage(mock, 3, { onPluginsChanged })

    switchOf(page, 'apps').click()
    await vi.waitFor(() => { expect(q(page.root, '[data-toast]').textContent).toBe('Reload failed: reload failed: 500') })

    expect(callsTo(mock, '/api/settings/plugins/apps')).toHaveLength(1) // the marker did flip
    expect(switchOf(page, 'apps').className).toBe('plugin-switch on')
    expect(switchOf(page, 'apps').getAttribute('aria-checked')).toBe('true')
    expect(prow(page, 'apps').hasAttribute('data-plugin-enabled')).toBe(true)
    expect(switchOf(page, 'apps').disabled).toBe(false)
    expect(onPluginsChanged).not.toHaveBeenCalled()
    expect(q(page.root, '[data-reload-panel]').classList.contains('hidden')).toBe(true)
    await vi.waitFor(() => { expect(callsTo(mock, '/api/reload/status')).toHaveLength(2) })
    expect(callsTo(mock, '/api/settings/plugins')).toHaveLength(1)
  })

  it('an aborted reload (applied:false) opens the 配置 row on the failed file, still reflects the persisted flip, and never tells the shell', async () => {
    const onPluginsChanged = vi.fn()
    const mock = makeFetchHandler({ reloadReport: ABORTED_REPORT })
    const page = await openPage(mock, 3, { onPluginsChanged })
    const panel = q(page.root, '[data-reload-panel]')
    const chev = q(page.root, '[data-reload-row]').children[2] as HTMLElement
    const scrollIntoView = vi.fn()
    panel.scrollIntoView = scrollIntoView
    expect(panel.classList.contains('hidden')).toBe(true)

    switchOf(page, 'apps').click()
    await vi.waitFor(() => { expect(callsTo(mock, '/api/settings/plugins')).toHaveLength(2) })

    expect(panel.classList.contains('hidden')).toBe(false)
    expect(chev.classList.contains('rotate-90')).toBe(true)
    expect(scrollIntoView).toHaveBeenCalledTimes(1)
    expect(scrollIntoView).toHaveBeenCalledWith({ behavior: 'smooth', block: 'nearest' })
    const outcome = q(page.root, '[data-config-report]')
    expect(outcome.classList.contains('hidden')).toBe(false)
    expect(q(outcome, '[data-config-banner]').textContent).toBe('Aborted · 1 file parse failure · nothing applied')
    expect(q(outcome, '[data-config-err]').textContent).toBe(ABORTED_REPORT.err)
    const failed = outcome.querySelectorAll('[data-config-file]')
    expect(failed).toHaveLength(1)
    expect(failed[0].getAttribute('data-config-file-status')).toBe('failed')
    expect(failed[0].textContent).toBe('~/.gbot/plugins/browser/hooks/hooks.jsoninvalid hooks.json: invalid character')
    expect(switchOf(page, 'apps').getAttribute('aria-checked')).toBe('false')
    expect(prow(page, 'apps').hasAttribute('data-plugin-enabled')).toBe(false)
    expect(onPluginsChanged).not.toHaveBeenCalled()
  })

  it('row click expands: panel shown, chev rotated, description un-truncated; click again collapses', async () => {
    const page = await openPage(makeFetchHandler())

    // The detail panel rides the row wrap: hidden + its own bottom pad (the
    // wrap's hairline is the separator; no top border of its own).
    expect(panelOf(page, 'apps').className).toBe('hidden pb-2.5')
    expand(page, 'apps')
    expect(panelOf(page, 'apps').className).toBe('pb-2.5')
    expect(rowChev(page, 'apps').classList.contains('rotate-90')).toBe(true)
    expect(q(prow(page, 'apps'), '[data-plugin-desc]').classList.contains('truncate')).toBe(false)

    expand(page, 'apps')
    // classList.toggle re-appends the token, so the order differs from the
    // initial string; the state is what matters.
    expect(panelOf(page, 'apps').className).toBe('pb-2.5 hidden')
    expect(rowChev(page, 'apps').classList.contains('rotate-90')).toBe(false)
    expect(q(prow(page, 'apps'), '[data-plugin-desc]').classList.contains('truncate')).toBe(true)
  })

  it('sections render only when non-empty, with label + count + chevron, items collapsed by default', async () => {
    const page = await openPage(makeFetchHandler())

    expect(sectionNames(page, 'apps')).toEqual(['apps:skills', 'apps:repl', 'apps:services'])
    expect(['apps:skills', 'apps:repl', 'apps:services'].map((k) => headCount(page, k))).toEqual(['1', '6', '1'])
    expect(sectionNames(page, 'browser')).toEqual(['browser:skills', 'browser:agents', 'browser:hooks', 'browser:repl'])
    expect(['browser:skills', 'browser:agents', 'browser:hooks', 'browser:repl'].map((k) => headCount(page, k))).toEqual(['1', '1', '1', '16'])
    expect(panelOf(page, 'terminal').children.length).toBe(0)

    const head = headOf(page, 'apps:skills')
    expect(head.className).toBe('flex items-center gap-1.5 py-[9px] cursor-pointer select-none')
    const label = q(head, '[data-i18n="pluginSecSkills"]')
    expect(label.textContent).toBe('Skills')
    expect(label.className).toBe('text-[12px] text-t2')
    expect(q(head, ':scope > span:nth-child(2)').className).toBe('text-t3 text-[11px]')
    const chev = head.lastElementChild as HTMLElement
    expect(chev.textContent).toBe('›')
    expect(chev.className).toBe('ml-auto text-t3 text-[15px] leading-none transition-transform')
    expect(chev.classList.contains('rotate-90')).toBe(false)
    for (const el of page.root.querySelectorAll('[data-plugin-section]')) {
      expect(itemsOf(page, (el as HTMLElement).getAttribute('data-plugin-section')!).classList.contains('hidden')).toBe(true)
    }
  })

  it('section head click reveals its items and rotates its chevron, without toggling the row', async () => {
    const page = await openPage(makeFetchHandler())
    expand(page, 'browser')

    openSection(page, 'browser:hooks')

    const items = itemsOf(page, 'browser:hooks')
    expect(items.classList.contains('hidden')).toBe(false)
    expect(items.children.length).toBe(1)
    expect((headOf(page, 'browser:hooks').lastElementChild as HTMLElement).classList.contains('rotate-90')).toBe(true)
    for (const k of ['browser:skills', 'browser:agents', 'browser:repl']) {
      expect(itemsOf(page, k).classList.contains('hidden')).toBe(true)
      expect((headOf(page, k).lastElementChild as HTMLElement).classList.contains('rotate-90')).toBe(false)
    }
    expect(panelOf(page, 'browser').classList.contains('hidden')).toBe(false)
  })

  it('skill / agent / hook items are name line + verbatim description', async () => {
    const page = await openPage(makeFetchHandler())
    expand(page, 'browser')
    openSection(page, 'browser:agents')
    openSection(page, 'browser:hooks')

    const agent = itemsOf(page, 'browser:agents').children[0] as HTMLElement
    expect(agent.className).toBe('pt-1 pb-2')
    expect(agent.children.length).toBe(2)
    expect(agent.children[0].textContent).toBe('pilot')
    expect(agent.children[0].className).toBe(ITEM_NAME)
    expect(agent.children[1].textContent).toBe(PILOT_DESC)
    expect(agent.children[1].className).toBe(ITEM_DESC)

    const hook = itemsOf(page, 'browser:hooks').children[0] as HTMLElement
    expect(hook.children[0].textContent).toBe('Stop')
    expect(hook.children[0].className).toBe(ITEM_NAME)
    expect(hook.children[1].textContent).toBe(HOOK_DESC)
    expect(hook.children[1].className).toBe(ITEM_DESC)
  })

  it('the REPL section is one item: helpers joined with " · ", no name line', async () => {
    const page = await openPage(makeFetchHandler())
    expand(page, 'apps')
    openSection(page, 'apps:repl')

    const items = itemsOf(page, 'apps:repl')
    expect(items.children.length).toBe(1)
    const item = items.children[0] as HTMLElement
    expect(item.children.length).toBe(1)
    expect(item.children[0].textContent).toBe('search · guide · run · list · browse · connections')
    expect(item.children[0].className).toBe(ITEM_DESC)
  })

  it('a ready service shows ● Running in green with binary, version and loopback port', async () => {
    const page = await openPage(makeFetchHandler())
    expand(page, 'apps')
    openSection(page, 'apps:services')

    const item = itemsOf(page, 'apps:services').children[0] as HTMLElement
    expect(item.children[0].textContent).toBe('oc')
    const desc = item.children[1] as HTMLElement
    const state = q(desc, '.inline')
    expect(state.className).toBe('inline text-green')
    expect(state.textContent).toBe('● Running')
    expect(q(state, '[data-i18n="pluginSvcRunning"]').textContent).toBe('Running')
    expect(desc.textContent).toBe('● Running · open-connector v1.11.0 · 127.0.0.1:34567')
  })

  it('non-ready services show ○ Missing / ○ Unavailable in t3 without a port', async () => {
    const withService = (svc: Partial<SettingsPlugin['services'][number]>): SettingsPlugin[] =>
      structuredClone(PLUGINS).map((p) => (p.name === 'apps' ? { ...p, services: [{ id: 'oc', binary: OC_BINARY, version: OC_VERSION, state: 'ready', hostPort: 34567, ...svc }] } : p))
    const serviceText = async (plugins: SettingsPlugin[]) => {
      const page = await openPage(makeFetchHandler({ plugins }))
      expand(page, 'apps')
      openSection(page, 'apps:services')
      const item = itemsOf(page, 'apps:services').children[0] as HTMLElement
      const desc = item.children[1] as HTMLElement
      return { state: q(desc, '.inline'), desc }
    }

    const missing = await serviceText(withService({ state: 'missing', hostPort: undefined }))
    expect(missing.state.className).toBe('inline text-t3')
    expect(missing.state.textContent).toBe('○ Missing')
    expect(q(missing.state, '[data-i18n="pluginSvcMissing"]').textContent).toBe('Missing')
    expect(missing.desc.textContent).toBe('○ Missing · open-connector v1.11.0')

    // hostPort is "ready only" on the wire (plugins_settings.go), so the
    // non-ready variants carry none — the tail must stop at the version.
    const crashed = await serviceText(withService({ state: 'crashed', hostPort: undefined }))
    expect(crashed.state.className).toBe('inline text-t3')
    expect(crashed.state.textContent).toBe('○ Unavailable')
    expect(q(crashed.state, '[data-i18n="pluginSvcUnavailable"]').textContent).toBe('Unavailable')
    expect(crashed.desc.textContent).toBe('○ Unavailable · open-connector v1.11.0')

    const untracked = await serviceText(withService({ state: '', hostPort: undefined }))
    expect(untracked.state.textContent).toBe('○ Unavailable')
    expect(untracked.desc.textContent).toBe('○ Unavailable · open-connector v1.11.0')

    const noPort = await serviceText(withService({ hostPort: undefined }))
    expect(noPort.state.textContent).toBe('● Running')
    expect(noPort.desc.textContent).toBe('● Running · open-connector v1.11.0')

    // No version: the tail is the binary alone, no dangling separator.
    const noVersion = await serviceText(withService({ version: '', hostPort: undefined }))
    expect(noVersion.desc.textContent).toBe('● Running · open-connector')
    // A container service names its image ref instead of binary/version, and
    // pulling reads as the same starting state the daemon pushes through.
    const pulling = await serviceText(withService({ state: 'pulling', hostPort: undefined }))
    expect(pulling.state.className).toBe('inline text-t3')
    expect(pulling.state.textContent).toBe('○ Starting')
    expect(q(pulling.state, '[data-i18n="pluginSvcStarting"]').textContent).toBe('Starting')
    expect(pulling.desc.textContent).toBe('○ Starting · open-connector v1.11.0')
  })
  it('an image service shows the image ref in place of binary and version', async () => {
    const OC_IMAGE = 'ghcr.io/oomol-lab/open-connector:v1.11.0'
    const plugins = structuredClone(PLUGINS).map((p) =>
      p.name === 'apps' ? { ...p, services: [{ id: 'oc', binary: '', version: '', image: OC_IMAGE, state: 'ready', hostPort: 34567 }] } : p,
    )
    const page = await openPage(makeFetchHandler({ plugins }))
    expand(page, 'apps')
    openSection(page, 'apps:services')
    const item = itemsOf(page, 'apps:services').children[0] as HTMLElement
    const desc = item.children[1] as HTMLElement
    const state = q(desc, '.inline')
    expect(state.textContent).toBe('● Running')
    expect(desc.textContent).toBe('● Running · ' + OC_IMAGE + ' · 127.0.0.1:34567')
  })

  it('re-render preserves open rows and open sections', async () => {
    const page = await openPage(makeFetchHandler())
    expand(page, 'apps')
    openSection(page, 'apps:skills')
    expect(prow(page, 'apps').hasAttribute('data-plugin-enabled')).toBe(true)

    switchOf(page, 'apps').click()
    await vi.waitFor(() => { expect(prow(page, 'apps').hasAttribute('data-plugin-enabled')).toBe(false) })

    expect(panelOf(page, 'apps').classList.contains('hidden')).toBe(false)
    expect(itemsOf(page, 'apps:skills').classList.contains('hidden')).toBe(false)
    expect((headOf(page, 'apps:skills').lastElementChild as HTMLElement).classList.contains('rotate-90')).toBe(true)
    expect(q(prow(page, 'apps'), '[data-plugin-desc]').classList.contains('truncate')).toBe(false)
  })

  it('an empty list leaves the panel empty; the menu row counts 0', async () => {
    // Pre-fetch: the panel starts collapsed with no children, so nothing can
    // flash before the GET answers.
    vi.stubGlobal('fetch', vi.fn(() => new Promise(() => { /* never resolves */ })))
    const prefetched = createSettingsPage()
    document.body.appendChild(prefetched.root)
    expect(pluginsPanel(prefetched).classList.contains('hidden')).toBe(true)
    expect(pluginsPanel(prefetched).children.length).toBe(0)
    expect(prefetched.root.querySelectorAll('[data-plugin]').length).toBe(0)
    expect(q(prefetched.root, '[data-menu-value="plugins"]').textContent).toBe('0')
    document.body.innerHTML = ''

    const page = await openPage(makeFetchHandler({ plugins: [] }), 0)
    expect(pluginsPanel(page).children.length).toBe(0)
    expect(page.root.querySelectorAll('[data-plugin]').length).toBe(0)
    expect(q(page.root, '[data-menu-value="plugins"]').textContent).toBe('0')
  })

  it('a malformed envelope (no plugins array) leaves the panel empty instead of crashing', async () => {
    const page = await openPage(makeFetchHandler({ pluginsMalformed: true }), 0)
    expect(pluginsPanel(page).children.length).toBe(0)
    expect(q(page.root, '[data-menu-value="plugins"]').textContent).toBe('0')
    expect(logMock.buffer.length).toBe(1)
    expect(logMock.buffer[0]).toBe('settings: plugin list failed malformed plugin list')
  })

  it('a failed GET leaves the panel empty and logs to the debug buffer', async () => {
    const page = await openPage(makeFetchHandler({ pluginsGetError: true }), 0)
    expect(pluginsPanel(page).children.length).toBe(0)
    expect(q(page.root, '[data-menu-value="plugins"]').textContent).toBe('0')
    expect(logMock.buffer.length).toBe(1)
    expect(logMock.buffer[0]).toBe('settings: plugin list failed plugin list failed: 500')
  })

  it('a successful manual reload re-fetches the plugin list and tells the shell once; an aborted one does not', async () => {
    const applied = vi.fn()
    const mock = makeFetchHandler()
    const page = await openPage(mock, 3, { onPluginsChanged: applied })
    expect(callsTo(mock, '/api/settings/plugins')).toHaveLength(1)

    q(page.root, '[data-config-reload]').click()
    await vi.waitFor(() => { expect(callsTo(mock, '/api/settings/plugins').length).toBe(2) })
    expect(callsTo(mock, '/api/settings/reload')).toHaveLength(1)
    expect(applied).toHaveBeenCalledTimes(1)

    const aborted = vi.fn()
    const abortedMock = makeFetchHandler({ reloadReport: ABORTED_REPORT })
    const abortedPage = await openPage(abortedMock, 3, { onPluginsChanged: aborted })
    q(abortedPage.root, '[data-config-reload]').click()
    await vi.waitFor(() => { expect(callsTo(abortedMock, '/api/settings/plugins').length).toBe(2) })
    expect(callsTo(abortedMock, '/api/settings/reload')).toHaveLength(1)
    expect(aborted).not.toHaveBeenCalled()
  })

  it('a fresh page reflects the persisted value (restart)', async () => {
    const onPut = vi.fn()
    const mock = makeFetchHandler({ onPutPlugin: onPut })
    const page1 = await openPage(mock)

    switchOf(page1, 'terminal').click()
    await vi.waitFor(() => { expect(switchOf(page1, 'terminal').getAttribute('aria-checked')).toBe('true') })
    expect(onPut).toHaveBeenCalledWith('terminal', true)

    document.body.innerHTML = ''
    const page2 = await openPage(mock)
    expect(switchOf(page2, 'terminal').className).toBe('plugin-switch on')
    expect(switchOf(page2, 'terminal').getAttribute('aria-checked')).toBe('true')
    // page1 open, page1's post-flip refetch, page2 open.
    expect(callsTo(mock, '/api/settings/plugins')).toHaveLength(3)
  })

  it('zh renders 技能 / 代理 / 钩子 / REPL / 服务 and ● 运行中, and a language switch retranslates anchored labels', async () => {
    setLocale('zh')
    const page = await openPage(makeFetchHandler())
    expand(page, 'browser')
    openSection(page, 'apps:services')

    expect(q(q(page.root, '[data-menu-row="plugins"]'), '[data-i18n="pluginsSection"]').textContent).toBe('插件')
    expect(['browser:skills', 'browser:agents', 'browser:hooks', 'browser:repl'].map((k) => q(headOf(page, k), 'span').textContent)).toEqual(['技能', '代理', '钩子', 'REPL'])
    const skillsLabel = q(headOf(page, 'apps:skills'), 'span')
    const svcLabel = q(page.root, '[data-i18n="pluginSvcRunning"]')
    expect(skillsLabel.textContent).toBe('技能')
    expect(q(headOf(page, 'apps:services'), 'span').textContent).toBe('服务')
    expect(q(itemsOf(page, 'apps:services').children[0] as HTMLElement, '.inline').textContent).toBe('● 运行中')

    q(page.root, '[data-lang-opt="en"]').click()
    expect(skillsLabel.textContent).toBe('Skills')
    expect(q(q(page.root, '[data-menu-row="plugins"]'), '[data-i18n="pluginsSection"]').textContent).toBe('PLUGINS')
    expect(q(itemsOf(page, 'apps:services').children[0] as HTMLElement, '.inline').textContent).toBe('● Running')
    expect(svcLabel.textContent).toBe('Running')
  })

  it('setPluginEnabled surfaces the server error and the HTTP status fallback', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => ({ ok: false, status: 500, json: async () => ({ error: 'unknown plugin' }) })))
    await expect(setPluginEnabled('nope', false)).rejects.toThrow('unknown plugin')

    vi.stubGlobal('fetch', vi.fn(async () => ({ ok: false, status: 502, json: async () => { throw new Error('not json') } })))
    await expect(setPluginEnabled('nope', false)).rejects.toThrow('HTTP 502')

    vi.stubGlobal('fetch', vi.fn(async () => ({ ok: true, status: 200, json: async () => ({ plugins: 'x' }) })))
    await expect(fetchPlugins()).rejects.toThrow('malformed plugin list')
  })
})

// The apps connector install card. The poller's 1s cadence only moves when
// the test advances the fake clock, so these tests open the page with
// flushMicrotasks (no real timers) and drive each poll tick explicitly.
describe('apps connector install card', () => {
  // openPage under fake timers: no vi.waitFor (it advances the fake clock,
  // which could eat a poll tick) — the opener drains microtasks instead and
  // asserts all three rows rendered.
  async function openPluginsPage(mock: FetchMock): Promise<Page> {
    vi.stubGlobal('fetch', mock)
    const page = createSettingsPage()
    document.body.appendChild(page.root)
    page.open()
    await flushMicrotasks()
    expect(page.root.querySelectorAll('[data-plugin]').length).toBe(3)
    return page
  }

  const barFill = (page: Page): HTMLElement => q(prow(page, 'apps'), '[data-plugin-progress] > div > div') as HTMLElement

  function fakeTimersTest(fn: () => Promise<void>): () => Promise<void> {
    return async () => {
      vi.useFakeTimers()
      try {
        await fn()
      } finally {
        vi.useRealTimers()
      }
    }
  }

  it('connector not installed renders the install button, not the switch; other rows keep theirs', async () => {
    const plugins = structuredClone(PLUGINS).map((p) =>
      p.name === 'apps' ? { ...p, services: [{ id: 'oc', binary: OC_BINARY, version: OC_VERSION, state: 'missing' }] } : p,
    )
    const page = await openPage(makeFetchHandler({ plugins, runtimes: runtime(false) }))
    const apps = prow(page, 'apps')
    const btn = q<HTMLButtonElement>(apps, '[data-plugin-install]')
    expect(btn.textContent).toBe('Install')
    expect(btn.getAttribute('aria-label')).toBe('Install')
    expect(apps.querySelector('[data-plugin-switch]')).toBeNull()
    expect(apps.querySelector('[data-plugin-progress]')).toBeNull()
    expect(apps.querySelector('[data-plugin-retry]')).toBeNull()
    expect(switchOf(page, 'browser')).not.toBeNull()
    expect(switchOf(page, 'terminal')).not.toBeNull()
  })

  it('install click posts, polls through phase labels and transient rejects, and lands on the toggle (en)', fakeTimersTest(async () => {
    await runInstallFlow('en')
  }))

  it('the same flow in zh renders the 正在下载/正在安装配置 labels', fakeTimersTest(async () => {
    await runInstallFlow('zh')
  }))

  async function runInstallFlow(locale: 'en' | 'zh'): Promise<void> {
    setLocale(locale)
    const downloading = locale === 'en' ? 'Downloading Open Connector…' : '正在下载 Open Connector…'
    const configuring = locale === 'en' ? 'Installing and configuring…' : '正在安装配置…'
    const mock = makeFetchHandler({
      runtimesGetScript: [
        runtime(false),
        runtime(false, { running: true, phase: 'connector', progress: 0.5 }),
        'reject',
        'reject',
        runtime(false, { running: true, phase: 'configure', progress: 0.9 }),
        runtime(true),
      ],
    })
    const page = await openPluginsPage(mock)
    const label = () => q(prow(page, 'apps'), '[data-plugin-label]').textContent
    const assertDownloading = () => {
      expect(label()).toBe(downloading)
      expect(prow(page, 'apps').querySelector('[data-plugin-retry]')).toBeNull()
      expect(prow(page, 'apps').querySelector('[data-plugin-progress]')).not.toBeNull()
    }

    q(prow(page, 'apps'), '[data-plugin-install]').click()
    await flushMicrotasks()
    expect(callsTo(mock, '/api/plugins/apps/runtimes/install')).toHaveLength(1)
    assertDownloading()

    await vi.advanceTimersByTimeAsync(1000) // poll: running, downloading, 0.5
    await flushMicrotasks()
    assertDownloading()
    expect(label()).toBe(downloading)
    expect(barFill(page).style.width).toBe('42.5%')

    await vi.advanceTimersByTimeAsync(1000) // poll: rejected (tolerated)
    await flushMicrotasks()
    assertDownloading()

    await vi.advanceTimersByTimeAsync(1000) // poll: rejected (tolerated)
    await flushMicrotasks()
    assertDownloading()

    await vi.advanceTimersByTimeAsync(1000) // poll: running, configuring, 0.9
    await flushMicrotasks()
    expect(label()).toBe(configuring)
    expect(barFill(page).style.width).toBe('93.5%')
    expect(prow(page, 'apps').querySelector('[data-plugin-retry]')).toBeNull()

    await vi.advanceTimersByTimeAsync(1000) // poll: installed → enable chain
    await flushMicrotasks()
    expect(prow(page, 'apps').querySelector('[data-plugin-retry]')).toBeNull()
    expect(prow(page, 'apps').querySelector('[data-plugin-progress]')).toBeNull()
    const sw = switchOf(page, 'apps')
    expect(sw.className).toBe('plugin-switch on')
    expect(sw.getAttribute('aria-checked')).toBe('true')

    const put = callsTo(mock, '/api/settings/plugins/apps')
    expect(put).toHaveLength(1)
    expect(put[0][1]?.method).toBe('PUT')
    expect(put[0][1]?.body).toBe('{"enabled":true}')
    expect(callsTo(mock, '/api/settings/reload')).toHaveLength(1)
    // the enable chain's list refetch: open + one refetch
    expect(callsTo(mock, '/api/settings/plugins')).toHaveLength(2)
  }

  it('a daemon-reported error shows 下载失败 + 重试, and the retry restarts to the toggle', fakeTimersTest(async () => {
    const mock = makeFetchHandler({
      runtimesGetScript: [
        runtime(false),
        runtime(false, { running: true, phase: 'connector', progress: 0.5 }),
        runtime(false, { error: 'checksum mismatch' }),
        runtime(true),
      ],
    })
    const page = await openPluginsPage(mock)

    q(prow(page, 'apps'), '[data-plugin-install]').click()
    await flushMicrotasks()
    await vi.advanceTimersByTimeAsync(1000) // running
    await flushMicrotasks()
    await vi.advanceTimersByTimeAsync(1000) // daemon-reported error
    await flushMicrotasks()

    const apps = prow(page, 'apps')
    expect(q(apps, '[data-plugin-retry]').textContent).toBe('Retry')
    expect(q(apps, '[data-plugin-label]').textContent).toBe('Download failed')
    expect(apps.querySelector('[data-plugin-progress]')).toBeNull()
    expect(callsTo(mock, '/api/plugins/apps/runtimes/install')).toHaveLength(1)

    q(apps, '[data-plugin-retry]').click()
    await flushMicrotasks()
    expect(callsTo(mock, '/api/plugins/apps/runtimes/install')).toHaveLength(2)
    // renderPlugins replaced the row: re-derive it before asserting.
    const restarted = prow(page, 'apps')
    expect(restarted.querySelector('[data-plugin-retry]')).toBeNull()
    expect(restarted.querySelector('[data-plugin-progress]')).not.toBeNull()

    await vi.advanceTimersByTimeAsync(1000) // the retried flow installs
    await flushMicrotasks()
    expect(switchOf(page, 'apps').className).toBe('plugin-switch on')
    expect(callsTo(mock, '/api/settings/plugins/apps')).toHaveLength(1)
    expect((callsTo(mock, '/api/settings/plugins/apps')[0][1]?.body)).toBe('{"enabled":true}')
  }))

  it('a failed POST shows the retry state immediately, without any poll loop', fakeTimersTest(async () => {
    const mock = makeFetchHandler({ runtimes: runtime(false), installPostReject: true })
    const page = await openPluginsPage(mock)

    q(prow(page, 'apps'), '[data-plugin-install]').click()
    await flushMicrotasks()

    expect(q(prow(page, 'apps'), '[data-plugin-retry]').textContent).toBe('Retry')
    expect(q(prow(page, 'apps'), '[data-plugin-label]').textContent).toBe('Download failed')
    expect(callsTo(mock, '/api/plugins/apps/runtimes/install')).toHaveLength(1)
    await vi.advanceTimersByTimeAsync(5000)
    await flushMicrotasks()
    // No poller was started: the only runtimes GET is the page-open one.
    expect(runtimeCalls(mock)).toHaveLength(1)
    expect(prow(page, 'apps').querySelector('[data-plugin-progress]')).toBeNull()
  }))

  it('a page opened mid-install resumes the bar, tolerates three rejected polls with backoff, and never fires a POST', fakeTimersTest(async () => {
    const mock = makeFetchHandler({
      runtimesGetScript: [
        runtime(false, { running: true, phase: 'connector', progress: 0.25 }),
        'reject',
        'reject',
        'reject',
        runtime(false, { running: true, phase: 'configure', progress: 0.9 }),
        runtime(true),
      ],
    })
    const page = await openPluginsPage(mock)
    const label = () => q(prow(page, 'apps'), '[data-plugin-label]').textContent

    expect(prow(page, 'apps').querySelector('[data-plugin-progress]')).not.toBeNull()
    expect(prow(page, 'apps').querySelector('[data-plugin-install]')).toBeNull()
    expect(callsTo(mock, '/api/plugins/apps/runtimes/install')).toHaveLength(0)
    expect(label()).toBe('Downloading Open Connector…')

    await vi.advanceTimersByTimeAsync(1000)
    await flushMicrotasks()
    await vi.advanceTimersByTimeAsync(1000)
    await flushMicrotasks()
    await vi.advanceTimersByTimeAsync(1000)
    await flushMicrotasks()
    // Three rejected polls tolerated: still on the bar, no retry, no POST.
    expect(label()).toBe('Downloading Open Connector…')
    expect(prow(page, 'apps').querySelector('[data-plugin-retry]')).toBeNull()
    expect(prow(page, 'apps').querySelector('[data-plugin-progress]')).not.toBeNull()
    expect(callsTo(mock, '/api/plugins/apps/runtimes/install')).toHaveLength(0)
    expect(runtimeCalls(mock)).toHaveLength(4) // open + 3 polls

    await vi.advanceTimersByTimeAsync(1000) // t=4s: the 5s backoff holds the poller
    await flushMicrotasks()
    expect(runtimeCalls(mock)).toHaveLength(4)
    expect(label()).toBe('Downloading Open Connector…')

    await vi.advanceTimersByTimeAsync(4000) // t=8s: the backed-off poll lands
    await flushMicrotasks()
    expect(runtimeCalls(mock)).toHaveLength(5)
    expect(label()).toBe('Installing and configuring…')

    await vi.advanceTimersByTimeAsync(1000) // installed → enable chain
    await flushMicrotasks()
    expect(switchOf(page, 'apps').className).toBe('plugin-switch on')
    expect(callsTo(mock, '/api/plugins/apps/runtimes/install')).toHaveLength(0)
    expect(callsTo(mock, '/api/settings/plugins/apps')).toHaveLength(1)
  }))

  it('double-click fires one install flow and a single poll cadence', fakeTimersTest(async () => {
    let release!: () => void
    const gate = new Promise<void>((r) => { release = r })
    const onInstallPost = vi.fn()
    const mock = makeFetchHandler({
      installPostGate: gate,
      onInstallPost,
      runtimesGetScript: [
        runtime(false),
        runtime(false, { running: true, phase: 'connector', progress: 0.5 }),
        runtime(true),
      ],
    })
    const page = await openPluginsPage(mock)
    const btn = q<HTMLButtonElement>(prow(page, 'apps'), '[data-plugin-install]')

    btn.click()
    await flushMicrotasks()
    expect(btn.disabled).toBe(true)
    // The fetch was called once even though the gate holds its answer (the
    // mock's onInstallPost hook fires only after the gate releases).
    expect(callsTo(mock, '/api/plugins/apps/runtimes/install')).toHaveLength(1)

    btn.click() // the disabled button swallows the second click
    await flushMicrotasks()
    expect(callsTo(mock, '/api/plugins/apps/runtimes/install')).toHaveLength(1)

    release()
    await flushMicrotasks()
    expect(onInstallPost).toHaveBeenCalledTimes(1)
    expect(prow(page, 'apps').querySelector('[data-plugin-progress]')).not.toBeNull()

    const before = runtimeCalls(mock).length
    await vi.advanceTimersByTimeAsync(1000)
    expect(runtimeCalls(mock).length).toBe(before + 1)
    await vi.advanceTimersByTimeAsync(1000)
    await flushMicrotasks()
    // tick 2 installs → the enable chain's list refetch rides on top (+2 total)
    expect(runtimeCalls(mock).length).toBe(before + 3)
    expect(switchOf(page, 'apps').className).toBe('plugin-switch on')
    expect(onInstallPost).toHaveBeenCalledTimes(1)
  }))

  it('a toggle mid-poll bumps the seq and the install poll GETs keep flowing', fakeTimersTest(async () => {
    const mock = makeFetchHandler({
      runtimesGetScript: [
        runtime(false), // open
        runtime(false, { running: true, phase: 'connector', progress: 0.25 }), // poll (gen 1)
        runtime(false, { running: true, phase: 'connector', progress: 0.5 }), // the toggle's runtime refetch
        runtime(false, { running: true, phase: 'connector', progress: 0.75 }), // poll (gen 2): the handoff
        runtime(false, { running: true, phase: 'connector', progress: 0.9 }), // poll (gen 2): cadence continues
      ],
    })
    const page = await openPluginsPage(mock)
    q(prow(page, 'apps'), '[data-plugin-install]').click()
    await flushMicrotasks()
    expect(callsTo(mock, '/api/plugins/apps/runtimes/install')).toHaveLength(1)
    expect(prow(page, 'apps').querySelector('[data-plugin-progress]')).not.toBeNull()

    await vi.advanceTimersByTimeAsync(1000) // gen-1 poll lands: running at 0.25
    await flushMicrotasks()
    expect(barFill(page).style.width).toBe('23.8%')

    // The user toggles a plugin while the gen-1 poller's await is in flight:
    // PUT → reload → the list refetch bumps pluginsSeq, and the refetched
    // runtime snapshot (still running) must re-arm a poller for the new seq.
    switchOf(page, 'terminal').click()
    await flushMicrotasks()
    expect(callsTo(mock, '/api/settings/plugins')).toHaveLength(2) // open + the toggle's refetch
    const afterToggle = runtimeCalls(mock).length // open + poll + the toggle's runtime refetch
    expect(afterToggle).toBe(3)

    // The gen-1 poller wakes on a stale seq and exits; the GETs must continue.
    await vi.advanceTimersByTimeAsync(1000)
    await flushMicrotasks()
    expect(runtimeCalls(mock).length).toBe(afterToggle + 1)
    expect(barFill(page).style.width).toBe('61.3%')
    await vi.advanceTimersByTimeAsync(1000)
    await flushMicrotasks()
    expect(runtimeCalls(mock).length).toBe(afterToggle + 2)
    expect(barFill(page).style.width).toBe('72.5%')
  }))

  it('a 409 running answer joins the flow (S2 + poller); a 409 installed answer refetches to the toggle', fakeTimersTest(async () => {
    // 409 running: the UI joins the daemon's flow and polls.
    const running = makeFetchHandler({
      installPostStatus: 409,
      installPostError: 'install already running',
      runtimesGetScript: [runtime(false), runtime(false, { running: true, phase: 'connector', progress: 0.5 })],
    })
    const page = await openPluginsPage(running)
    q(prow(page, 'apps'), '[data-plugin-install]').click()
    await flushMicrotasks()
    expect(callsTo(running, '/api/plugins/apps/runtimes/install')).toHaveLength(1)
    expect(prow(page, 'apps').querySelector('[data-plugin-progress]')).not.toBeNull()
    expect(prow(page, 'apps').querySelector('[data-plugin-retry]')).toBeNull()
    await vi.advanceTimersByTimeAsync(1000)
    await flushMicrotasks()
    expect(barFill(page).style.width).toBe('42.5%')

    // 409 installed (stale page): refetch and render the plain toggle. The
    // script feeds open (not installed) then the refetch after the 409.
    const installed = makeFetchHandler({
      installPostStatus: 409,
      installPostError: 'connector already installed',
      runtimesGetScript: [runtime(false), runtime(true)],
    })
    const page2 = await openPluginsPage(installed)
    q(prow(page2, 'apps'), '[data-plugin-install]').click()
    await flushMicrotasks()
    expect(callsTo(installed, '/api/plugins/apps/runtimes/install')).toHaveLength(1)
    expect(prow(page2, 'apps').querySelector('[data-plugin-progress]')).toBeNull()
    expect(prow(page2, 'apps').querySelector('[data-plugin-retry]')).toBeNull()
    expect(switchOf(page2, 'apps').className).toBe('plugin-switch on')
  }))

  it('an older daemon (runtimes GET 404) falls back to the toggle', async () => {
    const page = await openPage(makeFetchHandler({ runtimesGetError: true }))
    expect(switchOf(page, 'apps')).not.toBeNull()
    expect(prow(page, 'apps').querySelector('[data-plugin-install]')).toBeNull()
  })

  it('the bar maps connector p to 5+p·75 and configure p to 80+p·15', fakeTimersTest(async () => {
    // One flow, both phases: two polls with p=.5 pin each phase's mapping
    // (a second page would share the stubbed fetch and its pending poller).
    const mock = makeFetchHandler({
      runtimesGetScript: [
        runtime(false),
        runtime(false, { running: true, phase: 'connector', progress: 0.5 }),
        runtime(false, { running: true, phase: 'configure', progress: 0.5 }),
      ],
    })
    const page = await openPluginsPage(mock)
    q(prow(page, 'apps'), '[data-plugin-install]').click()
    await flushMicrotasks()
    await vi.advanceTimersByTimeAsync(1000)
    await flushMicrotasks()
    expect(barFill(page).style.width).toBe('42.5%')
    await vi.advanceTimersByTimeAsync(1000)
    await flushMicrotasks()
    expect(barFill(page).style.width).toBe('87.5%')
  }))
})

// The lazy update check: on every Settings open the status payload's uiHash
// is diffed against the hash recorded when a card last mounted the module.
// The host-side baseline is seeded here with the real refreshPluginCard —
// the same entry the shell's refresh path uses — so the chain across both
// modules is what gets pinned.
describe('plugins section update check', () => {
  const withHash = (hashes: Record<string, string>): SettingsPlugin[] =>
    structuredClone(PLUGINS).map((p) => (hashes[p.name] !== undefined ? { ...p, uiHash: hashes[p.name] } : p))

  it('a hash mismatch against the mount baseline badges that row only, in amber, and reports the stale list', async () => {
    refreshPluginCard('apps', 'disk-old')
    const onUpdates = vi.fn()
    const page = await openPage(makeFetchHandler({ plugins: withHash({ apps: 'disk-new', browser: 'disk-new', terminal: '' }) }), 3, { onPluginUpdates: onUpdates })

    const badge = prow(page, 'apps').querySelector('[data-plugin-update]') as HTMLElement
    expect(badge).not.toBeNull()
    expect(badge.textContent).toBe('⟳ update')
    expect(badge.className).toBe('text-amber text-[11px] font-normal ml-1.5 cursor-pointer select-none')
    expect(badge.querySelector('[data-i18n="pluginUiUpdated"]')!.textContent).toBe('update')
    // browser has a hash but no mount baseline (never opened this session):
    // nothing hosted, nothing stale. terminal has no ui at all.
    expect(prow(page, 'browser').querySelector('[data-plugin-update]')).toBeNull()
    expect(prow(page, 'terminal').querySelector('[data-plugin-update]')).toBeNull()
    expect(onUpdates).toHaveBeenCalledWith([{ name: 'apps', uiHash: 'disk-new' }])
  })

  it('matching hashes show no badge and report an empty update list', async () => {
    refreshPluginCard('apps', 'same')
    const onUpdates = vi.fn()
    const page = await openPage(makeFetchHandler({ plugins: withHash({ apps: 'same' }) }), 3, { onPluginUpdates: onUpdates })
    expect(page.root.querySelector('[data-plugin-update]')).toBeNull()
    expect(onUpdates).toHaveBeenCalledWith([])
  })

  it('a payload without uiHash fields (older daemon) badges nothing', async () => {
    const onUpdates = vi.fn()
    const page = await openPage(makeFetchHandler(), 3, { onPluginUpdates: onUpdates })
    expect(page.root.querySelector('[data-plugin-update]')).toBeNull()
    expect(onUpdates).toHaveBeenCalledWith([])
  })

  it('the badge tap hands (name, hash) to the shell and clears the row badge', async () => {
    refreshPluginCard('apps', 'disk-old')
    const onRefresh = vi.fn()
    const page = await openPage(makeFetchHandler({ plugins: withHash({ apps: 'disk-new' }) }), 3, { onPluginRefresh: onRefresh })
    const badge = prow(page, 'apps').querySelector('[data-plugin-update]') as HTMLElement
    badge.click()
    expect(onRefresh).toHaveBeenCalledTimes(1)
    expect(onRefresh).toHaveBeenCalledWith('apps', 'disk-new')
    expect(prow(page, 'apps').querySelector('[data-plugin-update]')).toBeNull()
  })

  it('a refresh through the shell entry moves the baseline: the next check is in sync', async () => {
    refreshPluginCard('apps', 'disk-old')
    // chat.ts's onPluginRefresh verbatim — the shell's only job is the host
    // call, so the full settings → host chain runs against the real record.
    const page = await openPage(makeFetchHandler({ plugins: withHash({ apps: 'disk-new' }) }), 3, {
      onPluginRefresh: (name, uiHash) => refreshPluginCard(name, uiHash),
    })
    ;(prow(page, 'apps').querySelector('[data-plugin-update]') as HTMLElement).click()
    expect(recordedUiHash('apps')).toBe('disk-new')
    // The next settings open re-checks and finds nothing stale.
    const page2 = await openPage(makeFetchHandler({ plugins: withHash({ apps: 'disk-new' }) }))
    expect(page2.root.querySelector('[data-plugin-update]')).toBeNull()
  })

  it('the badge tap does not toggle the row expansion', async () => {
    refreshPluginCard('apps', 'old')
    const page = await openPage(makeFetchHandler({ plugins: withHash({ apps: 'new' }) }))
    const badge = prow(page, 'apps').querySelector('[data-plugin-update]') as HTMLElement
    badge.click()
    expect(panelOf(page, 'apps').classList.contains('hidden')).toBe(true)
    expect(rowChev(page, 'apps').classList.contains('rotate-90')).toBe(false)
  })
})

describe('plugin switch CSS', () => {
  const css = fs.readFileSync(path.resolve(__dirname, 'index.css'), 'utf8')
  const blockOf = (re: RegExp): string => {
    const m = css.match(re)
    if (!m) throw new Error('css block not found: ' + re.source)
    return m[0]
  }

  it('.plugin-switch is a 32×18 ink3 track with a hairline border', () => {
    const track = blockOf(/\.plugin-switch\s*\{[^}]*\}/)
    expect(track).toMatch(/width:\s*32px/)
    expect(track).toMatch(/height:\s*18px/)
    expect(track).toMatch(/background:\s*var\(--color-ink3\)/)
    expect(track).toMatch(/border:\s*1px solid var\(--color-hairline\)/)
    // The knob must stay the literal white: --color-white is #333 in light theme.
    expect(track).not.toMatch(/var\(--color-white\)/)
  })

  it('.plugin-switch::after is a 12px knob offset 2px on t3', () => {
    const knob = blockOf(/\.plugin-switch::after\s*\{[^}]*\}/)
    expect(knob).toMatch(/width:\s*12px/)
    expect(knob).toMatch(/top:\s*2px/)
    expect(knob).toMatch(/left:\s*2px/)
    expect(knob).toMatch(/background:\s*var\(--color-t3\)/)
  })

  it('.plugin-switch.on turns the track blue', () => {
    const on = blockOf(/\.plugin-switch\.on\s*\{[^}]*\}/)
    expect(on).toMatch(/background:\s*var\(--color-blue\)/)
    expect(on).toMatch(/border-color:\s*var\(--color-blue\)/)
  })

  it('.plugin-switch.on::after slides the knob 14px and turns it white', () => {
    const onKnob = blockOf(/\.plugin-switch\.on::after\s*\{[^}]*\}/)
    expect(onKnob).toMatch(/translateX\(14px\)/)
    expect(onKnob).toMatch(/background:\s*#FFFFFF/)
  })
})
