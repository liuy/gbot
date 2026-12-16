import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { setLocale, t, type StaticKey } from './i18n'
import { createSettingsPage, type SettingsPayload, type SettingsProvider, type SettingsPlugin } from './settings'
import type { RemoteDevice } from './vnc'

// markUpgrading/refuseUpgrade must be no-op spies: the page arms upgrade mode
// on a restart 202 and the real ones touch module state no WS exists for.
vi.mock('./upgrade_mode', () => ({
  refuseUpgrade: vi.fn(),
}))
vi.mock('./ws', () => ({
  markUpgrading: vi.fn(),
}))

// Two providers with the default on the SECOND one (settings.test.ts's
// PAYLOAD verbatim): the menu counts must come from the wire shape as-is.
const PAYLOAD: SettingsPayload = {
  providers: [
    {
      name: 'xiaomi',
      url: 'https://api.xiaomivivo.com/anthropic',
      keys: ['sk-xiaomi'],
      models: { 'mimo-v2.5': { context: '500k', input: ['text', 'image'] } },
    },
    {
      name: 'zhipu',
      type: 'openai',
      url: 'https://open.bigmodel.cn/api/coding/paas/v4',
      keys: ['zk-1'],
      models: { 'glm-5.3': { context: '1M' } },
      extra_params: { tool_stream: true },
    },
  ],
  default: { provider: 'zhipu', model: 'glm-5.3' },
}

// settings.test.ts's AUDIO_PAYLOAD verbatim: three providers, all three
// defaults resolved.
const AUDIO_PAYLOAD: SettingsPayload = {
  providers: [
    ...PAYLOAD.providers,
    {
      name: 'audiocpp',
      url: 'http://127.0.0.1:8082/v1',
      type: 'audio',
      keys: [],
      models: { 'stt-stream': {}, 'tts-voice': {} },
    },
  ],
  default: PAYLOAD.default,
  stt: { provider: 'audiocpp', model: 'stt-stream' },
  tts: { provider: 'audiocpp', model: 'tts-voice', voice: 'Aiden' },
}

// The server's cold-start / failed-ResolveModel shape: Default is a zero
// struct, Stt/Tts absent (pkg/wui/settings.go handleGetProviders).
const EMPTY: SettingsPayload = { providers: [], default: { provider: '', model: '' } }

// Models to pick from but nothing resolved yet — the 默认模型 row must stay
// value-less even for this payload.
const NO_DEFAULT: SettingsPayload = {
  ...AUDIO_PAYLOAD,
  default: { provider: '', model: '' },
  stt: undefined,
  tts: undefined,
}

const TWO_PLUGINS: SettingsPlugin[] = [
  {
    name: 'apps', displayName: 'Apps', version: '0.2.0', description: 'd', enabled: true,
    skills: [{ name: 'pdf', description: 'read pdf' }], agents: [], hooks: [], replHelpers: [], services: [],
  },
  {
    name: 'browser', displayName: 'Browser', version: '0.4.0', description: 'd', enabled: false,
    skills: [], agents: [], hooks: [], replHelpers: ['bv'], services: [],
  },
]
const TWO_DEVICES: RemoteDevice[] = [
  { name: 'win11', addr: 'ws://127.0.0.1:8006', pass: '' },
  { name: 'servere5', addr: 'http://127.0.0.1:5901', pass: 'pw' },
]
const TWO_REMOTES = [
  { name: 'nas', host: 'nas.box.local', port: 9000 },
  { name: 'box', host: 'b.local', port: 1 },
]

// The synced status envelope settings.test.ts drives the 配置 row with.
const SYNCED_STATUS = {
  sources: [
    { id: 'settings_json', name: 'settings.json', scope: 'global', state: 'synced', paths: ['~/.gbot/settings.json'] },
    { id: 'memory_md', name: 'MEMORY.md', scope: 'memory', state: 'synced', paths: ['~/.gbot/projects/-tmp-w/memory/MEMORY.md'] },
    { id: 'system_md', name: 'SYSTEM.md', scope: 'global', state: 'builtin', paths: [] },
    { id: 'soul_md', name: 'SOUL.md', scope: 'global', state: 'synced', paths: ['~/.gbot/SOUL.md'] },
  ],
  stale: 0,
}

const ACCORDIONS = ['defaults', 'remote', 'desktop', 'plugins', 'tools'] as const
const CHEV_CLOSED = 'text-t3 text-[15px] leading-none transition-transform'
const CHEV_OPEN = CHEV_CLOSED + ' rotate-90'
const ENTRY_CHEV = 'text-t3 text-[13px] leading-none transition-transform'

interface MenuMockOptions {
  payload?: SettingsPayload
  // Runs before the PUT's reply so a test can make the PUT affect the next GET.
  onPut?: (body: SettingsProvider[]) => void
  devices?: RemoteDevice[]
  devicesError?: boolean
  plugins?: SettingsPlugin[]
  pluginsGetError?: boolean
  pluginsGate?: Promise<void> // holds the plugins GET until the test releases it
}

// Strict: only the surface open() and the menu flows touch, anything else
// throws — an unlisted endpoint must fail its test, not pass silently.
function makeFetchHandler(opts: MenuMockOptions = {}) {
  return vi.fn(async (url: string, init?: RequestInit) => {
    const method = init?.method ?? 'GET'
    if (url === '/api/settings/providers') {
      if (method === 'PUT') {
        opts.onPut?.(JSON.parse(String(init?.body)) as SettingsProvider[])
        return { ok: true, status: 200, json: async () => ({ ok: true }) }
      }
      return { ok: true, status: 200, json: async () => structuredClone(opts.payload ?? PAYLOAD) }
    }
    if (url === '/api/settings/default' && method === 'PUT') {
      return { ok: true, status: 200, json: async () => ({ ok: true }) }
    }
    if (url === '/api/admin/restart') {
      return { ok: true, status: 200, json: async () => ({ busy: false, items: [], upgradable: false, build: 'dev' }) }
    }
    if (url === '/api/settings/remotedesktop') {
      if (method === 'PUT') return { ok: true, status: 200, json: async () => ({ ok: true }) }
      if (opts.devicesError) return { ok: false, status: 500, json: async () => ({}) }
      return { ok: true, status: 200, json: async () => ({ devices: opts.devices ?? [] }) }
    }
    if (url.startsWith('/api/avatar/') && method === 'HEAD') {
      return { ok: false, status: 404, headers: new Headers() }
    }
    if (url === '/api/reload/status') {
      return { ok: true, status: 200, json: async () => SYNCED_STATUS }
    }
    if (url === '/api/settings/plugins') {
      if (opts.pluginsGate) await opts.pluginsGate
      if (opts.pluginsGetError) return { ok: false, status: 500, json: async () => ({}) }
      return { ok: true, status: 200, json: async () => ({ plugins: structuredClone(opts.plugins ?? []) }) }
    }
    throw new Error('unexpected fetch ' + method + ' ' + url)
  })
}

type Page = ReturnType<typeof createSettingsPage>

function q<T extends HTMLElement = HTMLElement>(root: ParentNode, sel: string): T {
  const el = root.querySelector(sel)
  if (!el) throw new Error('missing ' + sel)
  return el as T
}
const screenOf = (page: Page, id: string) => q(page.root, `[data-screen="${id}"]`)
const isHidden = (el: HTMLElement) => el.classList.contains('hidden')
const rowOf = (page: Page, id: string) => q(page.root, `[data-menu-row="${id}"]`)
const chevOf = (page: Page, id: string) => q(rowOf(page, id), 'span:last-child')
const valueOf = (page: Page, id: string) => q<HTMLSpanElement>(page.root, `[data-menu-value="${id}"]`)
const panelOf = (page: Page, id: string) => q(page.root, `[data-menu-panel="${id}"]`)
const rowNames = (page: Page) =>
  [...q(page.root, '[data-menu-card]').querySelectorAll('[data-menu-row] > span:first-child')].map(
    (s) => s.textContent,
  )
// Open panels in DOM order, which is row order.
const openPanels = (page: Page) =>
  [...page.root.querySelectorAll('[data-menu-panel]:not(.hidden)')].map((p) => p.getAttribute('data-menu-panel'))
const visibleScreens = (page: Page) =>
  [...page.root.querySelectorAll('[data-screen]:not(.hidden)')].map((s) => s.getAttribute('data-screen'))
const back = (page: Page) => q(page.root, '[data-back]').click()
const title = (page: Page) => q(page.root, '[data-title]')
const toastText = (page: Page) => q(page.root, '[data-toast]').textContent ?? ''
const input = (el: HTMLInputElement, value: string) => {
  el.value = value
  el.dispatchEvent(new Event('input', { bubbles: true }))
}

const flushMicrotasks = async (): Promise<void> => {
  for (let i = 0; i < 12; i++) await Promise.resolve()
}

async function openPage(mock: ReturnType<typeof makeFetchHandler>, expectedProviders: number) {
  vi.stubGlobal('fetch', mock)
  const page = createSettingsPage()
  document.body.appendChild(page.root)
  page.open()
  await vi.waitFor(() => {
    expect(page.root.querySelectorAll('[data-provider-card]').length).toBe(expectedProviders)
  })
  return page
}

beforeEach(() => {
  setLocale('en')
  Element.prototype.scrollIntoView = vi.fn()
  localStorage.removeItem('wui_remotes')
})

afterEach(() => {
  vi.unstubAllGlobals()
  vi.useRealTimers()
  localStorage.removeItem('gbot-language')
  localStorage.removeItem('wui_remotes')
  document.body.innerHTML = ''
})

describe('settings menu', () => {
  it('home is one menu card: six rows and five collapsed panels, then the GENERAL rows with no label, joined by the junction divider', async () => {
    const page = await openPage(makeFetchHandler({ payload: AUDIO_PAYLOAD }), 3)
    const home = screenOf(page, 'home')
    expect(home.className).toBe('pt-3')
    // One card: the menu units on top, the GENERAL rows as the lower half.
    expect(home.children.length).toBe(1)
    const menuCard = home.children[0] as HTMLElement
    expect(menuCard.getAttribute('data-menu-card')).toBe('')
    expect(menuCard.className).toBe('mx-3 bg-ink2 border border-hairline rounded-xl overflow-hidden')
    expect(home.lastElementChild).toBe(menuCard)
    // Six rows with hairline dividers between row+panel units; each accordion
    // panel is its row's next sibling INSIDE the card (row + panel = one
    // unit, exactly the 配置 row). Then the GENERAL half — avatar, language,
    // theme, highlights, reload as the same row + panel + divider units, the
    // app-log unit and the system row — joined by a divider like every other
    // unit.
    expect(menuCard.children.length).toBe(36)
    const kids = [...menuCard.children]
    const shape = kids.map((c, i) => {
      if (c.hasAttribute('data-menu-row')) return 'row:' + c.getAttribute('data-menu-row')
      if (c.hasAttribute('data-menu-panel')) return 'panel:' + c.getAttribute('data-menu-panel')
      if (c.hasAttribute('data-general-row')) return 'general:' + q(c, 'span:first-child').getAttribute('data-i18n')
      if (c.hasAttribute('data-applog-row')) return 'row:applog'
      if (c.hasAttribute('data-applog-panel')) return 'panel:applog'
      if (c.hasAttribute('data-system-row')) return 'row:system'
      const prev = kids[i - 1]
      if (prev?.hasAttribute('data-general-row')) return 'panel:' + q(prev, 'span:first-child').getAttribute('data-i18n')
      return 'divider:' + c.className
    })
    expect(shape).toEqual([
      'row:providers',
      'divider:border-t border-hairline',
      'row:defaults',
      'panel:defaults',
      'divider:border-t border-hairline',
      'row:remote',
      'panel:remote',
      'divider:border-t border-hairline',
      'row:desktop',
      'panel:desktop',
      'divider:border-t border-hairline',
      'row:plugins',
      'panel:plugins',
      'divider:border-t border-hairline',
      'row:tools',
      'panel:tools',
      'divider:border-t border-hairline',
      'general:avatarRow',
      'panel:avatarRow',
      'divider:border-t border-hairline',
      'general:languageRow',
      'panel:languageRow',
      'divider:border-t border-hairline',
      'general:themeRow',
      'panel:themeRow',
      'divider:border-t border-hairline',
      'general:highlightsRow',
      'panel:highlightsRow',
      'divider:border-t border-hairline',
      'general:configFilesRow',
      'panel:configFilesRow',
      'divider:border-t border-hairline',
      'row:applog',
      'panel:applog',
      'divider:border-t border-hairline',
      'row:system',
    ])
    expect([...menuCard.querySelectorAll('[data-menu-row]')].map((r) => r.getAttribute('data-menu-row'))).toEqual([
      'providers',
      'defaults',
      'remote',
      'desktop',
      'plugins',
      'tools',
    ])
    // Menu rows and GENERAL rows keep separate anchors inside the one card —
    // the GENERAL marker is bare because those rows are pinned by position.
    expect([...menuCard.querySelectorAll('[data-menu-row]')].map((r) => r.hasAttribute('data-general-row'))).toEqual([
      false,
      false,
      false,
      false,
      false,
      false,
    ])
    const generalRows = [...menuCard.querySelectorAll('[data-general-row]')] as HTMLElement[]
    expect(generalRows.length).toBe(5)
    expect(generalRows.map((r) => r.getAttribute('data-general-row'))).toEqual(['', '', '', '', ''])
    expect(generalRows.map((r) => r.hasAttribute('data-menu-row'))).toEqual([false, false, false, false, false])
    // One collapsed panel per accordion row, in row order — the 配置 panel's
    // exact shell, whose px-3.5 is what insets the item hairlines.
    for (const id of ACCORDIONS) {
      expect(isHidden(panelOf(page, id))).toBe(true)
      expect(panelOf(page, id).className).toBe('hidden px-3.5 pb-3')
    }
    // Panel bodies: the three default rows, the remote and desktop sections
    // (list + add row + in-place form), the plugins panel starts empty, the
    // tools panel holds the single Web entry.
    const defaultsPanel = panelOf(page, 'defaults')
    expect([...defaultsPanel.children]).toEqual([
      q(page.root, '[data-default-card]'),
      q(page.root, '[data-stt-card]'),
      q(page.root, '[data-tts-card]'),
    ])
    const remotePanel = panelOf(page, 'remote')
    expect([...remotePanel.children]).toEqual([
      q(page.root, '[data-remote-list]'),
      q(page.root, '[data-remote-add]'),
      q(page.root, '[data-remote-form]'),
    ])
    const desktopPanel = panelOf(page, 'desktop')
    expect([...desktopPanel.children]).toEqual([
      q(page.root, '[data-rd-list]'),
      q(page.root, '[data-rd-add]'),
      q(page.root, '[data-rd-form]'),
    ])
    expect(panelOf(page, 'plugins').children.length).toBe(0)
    const toolsPanel = panelOf(page, 'tools')
    expect(toolsPanel.children.length).toBe(1)
    const webWrap = toolsPanel.children[0] as HTMLElement
    expect(webWrap.className).toBe('border-b border-hairline last:border-b-0')
    const webRow = q(page.root, '[data-web-row]')
    expect(webRow.parentElement).toBe(webWrap)
    expect(webRow.getAttribute('data-web-row')).toBe('')
    // The Web entry is a two-line item row: literal name over the summary,
    // then the drill-in chevron.
    expect(webRow.className).toBe('flex items-center gap-2 py-2.5 cursor-pointer select-none')
    expect(webRow.children.length).toBe(2)
    expect(webRow.children[0].className).toBe('min-w-0 flex-1')
    expect(webRow.children[0].children[0].className).toBe('text-[13px] font-medium')
    expect(webRow.children[0].children[0].textContent).toBe('Web')
    expect(webRow.children[0].children[1].getAttribute('data-web-sub')).toBe('')
    expect(webRow.children[0].children[1].className).toBe('text-[11px] text-t3 mt-px truncate')
    expect(webRow.children[0].children[1].textContent).toBe('Not configured')
    expect(webRow.children[1].className).toBe(ENTRY_CHEV)
    expect(webRow.children[1].textContent).toBe('›')
    // The 工具 label and the standalone summary card are gone.
    expect(page.root.querySelector('[data-web-card]')).toBeNull()
    // The GENERAL rows close the same card with no section label — the menu
    // rows above them have none, so a label here would be redundant.
    expect(q(page.root, '[data-general-row]').closest('.mx-3')).toBe(menuCard)
    expect(home.lastElementChild).toBe(menuCard)
    expect([...home.children].filter((c) => c.className.includes('text-t3')).map((c) => c.textContent)).toEqual([])
    // The providers screen is the only section that left home.
    expect(visibleScreens(page)).toEqual(['home'])
    expect([...page.root.querySelectorAll('[data-screen]')].map((s) => s.getAttribute('data-screen'))).toEqual([
      'home',
      'providers',
      'web',
      'webAdd',
      'edit',
    ])
    expect(q(page.root, '[data-provider-card]').closest('[data-screen]')).toBe(screenOf(page, 'providers'))
  })

  it('rows are the generalRow idiom with exact classes; counts only where a count exists', async () => {
    const page = await openPage(makeFetchHandler({}), 2)
    for (const [id, label, key] of [
      ['providers', 'PROVIDERS', 'providersSection'],
      ['defaults', 'DEFAULT MODEL', 'defaultModelSection'],
      ['remote', 'REMOTE ENDPOINT', 'remoteSection'],
      ['desktop', 'DESKTOPS', 'remoteDesktopSection'],
      ['plugins', 'PLUGINS', 'pluginsSection'],
      ['tools', 'TOOLS', 'toolsSection'],
    ] as const) {
      const row = rowOf(page, id)
      expect(row.tagName).toBe('BUTTON')
      expect(row.className).toBe('menu-row w-full flex items-center gap-2 rounded-lg text-left px-3.5 py-3 cursor-pointer select-none hover:bg-ink3/30 focus-visible:bg-ink3/30 focus:outline-none')
      expect(row.hasAttribute('data-general-row')).toBe(false)
      expect(row.children[0].className).toBe('text-[13px] font-medium flex-1')
      expect(row.children[0].textContent).toBe(label)
      expect(row.children[0].getAttribute('data-i18n')).toBe(key)
      expect(row.children[row.children.length - 1].className).toBe(CHEV_CLOSED)
      expect(row.children[row.children.length - 1].textContent).toBe('›')
    }
    // 默认模型 and 工具 are config entries, not collections: name + chevron,
    // no value element at all.
    for (const id of ['defaults', 'tools'] as const) {
      expect(rowOf(page, id).children.length).toBe(2)
      expect(page.root.querySelector(`[data-menu-value="${id}"]`)).toBeNull()
    }
    // The other four rows carry the count value between name and chevron.
    // Counts are numbers → mono, mirroring the 默认模型 row's value span
    // (L15); non-numeric row values (language) stay sans.
    for (const id of ['providers', 'remote', 'desktop', 'plugins'] as const) {
      expect(rowOf(page, id).children.length).toBe(3)
      expect(rowOf(page, id).children[1]).toBe(valueOf(page, id))
      expect(valueOf(page, id).className).toBe('text-[12px] text-t2 font-mono')
    }
  })

  it('values are real data', async () => {
    localStorage.setItem('wui_remotes', JSON.stringify(TWO_REMOTES))
    const page = await openPage(
      makeFetchHandler({ payload: AUDIO_PAYLOAD, devices: TWO_DEVICES, plugins: TWO_PLUGINS }),
      3,
    )
    await vi.waitFor(() => { expect(valueOf(page, 'plugins').textContent).toBe('2') })
    await vi.waitFor(() => { expect(valueOf(page, 'desktop').textContent).toBe('2') })
    expect(valueOf(page, 'providers').textContent).toBe('3')
    expect(valueOf(page, 'remote').textContent).toBe('2')
    expect(valueOf(page, 'desktop').textContent).toBe('2')
    expect(valueOf(page, 'plugins').textContent).toBe('2')
  })

  it('默认模型 and 工具 never grow a value span, whatever the payload carries', async () => {
    for (const payload of [EMPTY, NO_DEFAULT, AUDIO_PAYLOAD]) {
      const page = await openPage(makeFetchHandler({ payload }), payload.providers.length)
      expect(page.root.querySelector('[data-menu-value="defaults"]')).toBeNull()
      expect(page.root.querySelector('[data-menu-value="tools"]')).toBeNull()
      // The four counts still render for the same payload.
      expect(valueOf(page, 'providers').textContent).toBe(String(payload.providers.length))
      expect(page.isOpen()).toBe(true)
    }
  })

  it('default rows are panel-item rows in the 默认模型 panel; unconfigured kinds keep opacity-55', async () => {
    // PAYLOAD resolves only the LLM default, so STT/TTS stay unconfigured.
    const page = await openPage(makeFetchHandler({ payload: PAYLOAD }), 2)
    rowOf(page, 'defaults').click()
    const units = [...panelOf(page, 'defaults').children] as HTMLElement[]
    const anchors = ['data-default-card', 'data-stt-card', 'data-tts-card']
    expect(units.map((u) => u.getAttributeNames().filter((n) => anchors.includes(n))[0])).toEqual(anchors)
    const labels = ['Language model', 'Speech recognition', 'Speech synthesis']
    const keys = ['llmRow', 'sttRow', 'ttsRow']
    const wrap = 'border-b border-hairline last:border-b-0'
    for (const [i, unit] of units.entries()) {
      expect(unit.className).toBe(wrap + (i === 0 ? '' : ' opacity-55'))
      const row = unit.children[0] as HTMLElement
      expect(row.tagName).toBe('BUTTON')
      expect(row.className).toBe('menu-row w-full flex items-center gap-2 rounded-lg text-left py-2.5 cursor-pointer select-none hover:bg-ink3/30 focus-visible:bg-ink3/30 focus:outline-none')
      expect(row.children.length).toBe(3)
      expect(row.children[0].className).toBe('text-[13px] font-medium flex-1')
      expect(row.children[0].textContent).toBe(labels[i])
      expect(row.children[0].getAttribute('data-i18n')).toBe(keys[i])
      expect(row.children[1].className).toBe('text-[12px] text-t2 font-mono')
      expect(row.children[2].className).toBe(CHEV_CLOSED)
    }
    expect(units[0].children[0].children[1].textContent).toBe('zhipu / glm-5.3')
    expect(units[1].children[0].children[1].textContent).toBe('Not configured')
    expect(units[2].children[0].children[1].textContent).toBe('Not configured')
    // The picker opens inside the unit, under its own row.
    ;(units[1].children[0] as HTMLElement).click()
    const sttPanel = q(page.root, '[data-stt-panel]')
    expect(sttPanel.parentElement).toBe(units[1])
    expect(sttPanel.previousElementSibling).toBe(units[1].children[0])
    expect(isHidden(sttPanel)).toBe(false)
    expect(units[1].children[0].children[2].className).toBe(CHEV_OPEN)
  })

  it('remote and desktop entries are two-line rows; the add actions are master-style plus rows', async () => {
    localStorage.setItem('wui_remotes', JSON.stringify(TWO_REMOTES))
    const page = await openPage(makeFetchHandler({ devices: TWO_DEVICES }), 2)
    await vi.waitFor(() => { expect(valueOf(page, 'desktop').textContent).toBe('2') })
    // Master-style add rows: plus icon + anchored blue label, left-aligned
    // flush with the entries — no hairline, nothing centered.
    for (const [sel, anchor, label] of [
      ['[data-remote-add]', 'remoteAdd', 'Add Endpoint'],
      ['[data-rd-add]', 'rdAdd', 'Add Desktop'],
    ] as const) {
      const add = q(page.root, sel)
      expect(add.className).toBe('flex items-center gap-1.5 py-2.5 text-[13px] text-blue cursor-pointer select-none')
      // The bare marker value is what the selectors address — an accidental
      // string payload would break that contract.
      expect(add.getAttribute(sel.slice(1, -1))).toBe('')
      expect(add.children.length).toBe(2)
      expect(add.children[0].tagName).toBe('svg')
      expect(add.children[0].getAttribute('width')).toBe('16')
      const span = q(add, '[data-i18n]')
      expect(span.getAttribute('data-i18n')).toBe(anchor)
      expect(span.textContent).toBe(label)
    }
    // Panel = list, add row, form — in that order, under the menu row.
    expect(panelOf(page, 'remote').children[1]).toBe(q(page.root, '[data-remote-add]'))
    expect(panelOf(page, 'desktop').children[1]).toBe(q(page.root, '[data-rd-add]'))
    // Entries sit in hairline wraps (dropped on the last); the rows themselves
    // are flush two-line titles + chevron.
    const WRAP = 'border-b border-hairline last:border-b-0'
    const ENTRY_CLASSES = 'flex items-center gap-2 py-2.5 cursor-pointer select-none'
    const entry = q(page.root, '[data-remote-entry]')
    expect(entry.parentElement!.className).toBe(WRAP)
    expect(entry.className).toBe(ENTRY_CLASSES)
    expect(entry.children.length).toBe(2)
    expect(entry.children[0].className).toBe('min-w-0 flex-1')
    expect(entry.children[0].children[0].className).toBe('text-[13px] font-medium')
    expect(entry.children[0].children[0].textContent).toBe('nas')
    expect(entry.children[0].children[1].className).toBe('text-[11px] text-t3 font-mono mt-px truncate')
    expect(entry.children[0].children[1].textContent).toBe('nas.box.local:9000')
    expect(entry.children[1].className).toBe(ENTRY_CHEV)
    expect(entry.children[1].textContent).toBe('›')
    const rdEntry = q(page.root, '[data-rd-entry]')
    expect(rdEntry.parentElement!.className).toBe(WRAP)
    expect(rdEntry.className).toBe(ENTRY_CLASSES)
    expect(rdEntry.children[0].children[0].textContent).toBe('win11')
    expect(rdEntry.children[0].children[1].textContent).toBe('ws://127.0.0.1:8006')
    expect(rdEntry.children[1].className).toBe(ENTRY_CHEV)
  })

  it('the five accordion rows toggle their panel in place; the chevron rotates 90°', async () => {
    const page = await openPage(makeFetchHandler({}), 2)
    const spy = Element.prototype.scrollIntoView as ReturnType<typeof vi.fn>
    for (const id of ACCORDIONS) {
      const panel = panelOf(page, id)
      expect(isHidden(panel)).toBe(true)
      expect(chevOf(page, id).className).toBe(CHEV_CLOSED)
      spy.mockClear()
      rowOf(page, id).click()
      expect(isHidden(panel)).toBe(false)
      expect(panel.className).toBe('px-3.5 pb-3')
      expect(chevOf(page, id).className).toBe(CHEV_OPEN)
      // Expanded rows carry no highlight: chevron + panel say it all.
      expect(rowOf(page, id).classList.contains('docked')).toBe(false)
      // Opening reveals the panel like every other 配置 row.
      expect(spy).toHaveBeenCalledTimes(1)
      expect(spy.mock.instances[0]).toBe(panel)
      expect(spy).toHaveBeenCalledWith({ behavior: 'smooth', block: 'nearest' })
      spy.mockClear()
      rowOf(page, id).click()
      // classList.toggle re-appends the token, so the order differs from the
      // initial string; the state is what matters.
      expect(isHidden(panel)).toBe(true)
      expect(panel.className).toBe('px-3.5 pb-3 hidden')
      expect(chevOf(page, id).className).toBe(CHEV_CLOSED)
      expect(rowOf(page, id).classList.contains('docked')).toBe(false)
      expect(spy).not.toHaveBeenCalled()
    }
    // An empty plugins list leaves the open panel empty — no hint copy.
    rowOf(page, 'plugins').click()
    expect(page.root.querySelectorAll('[data-plugin]').length).toBe(0)
    expect(panelOf(page, 'plugins').children.length).toBe(0)
  })

  it('plugins panel content: one row per plugin with a switch; a row click expands its detail', async () => {
    const page = await openPage(makeFetchHandler({ plugins: TWO_PLUGINS }), 2)
    await vi.waitFor(() => { expect(valueOf(page, 'plugins').textContent).toBe('2') })
    const prows = [...page.root.querySelectorAll('[data-plugin]')]
    expect(prows.map((p) => p.getAttribute('data-plugin'))).toEqual(['apps', 'browser'])
    expect(prows[0].hasAttribute('data-plugin-enabled')).toBe(true)
    expect(prows[1].hasAttribute('data-plugin-enabled')).toBe(false)
    expect([...page.root.querySelectorAll('[data-plugin-switch]')].map((s) => s.getAttribute('aria-checked'))).toEqual([
      'true',
      'false',
    ])
    const panel = q(prows[0], '[data-plugin-panel]')
    expect(isHidden(panel)).toBe(true)
    q(prows[0], '[data-plugin-row]').click()
    expect(isHidden(panel)).toBe(false)
    expect(isHidden(q(panel, '[data-plugin-section="apps:skills"]'))).toBe(false)
    expect(q(panel, '[data-plugin-section="apps:skills"]').textContent).toBe('Skills1›')
    // The plugins panel itself is still collapsed — the content lives in the
    // DOM either way, and the rows sit directly in the panel (no nested card).
    expect(isHidden(panelOf(page, 'plugins'))).toBe(true)
    expect([...panelOf(page, 'plugins').children]).toEqual(prows)
  })

  it('panels are independent and never change the visible screen', async () => {
    const page = await openPage(makeFetchHandler({}), 2)
    page.root.scrollTop = 137
    rowOf(page, 'defaults').click()
    rowOf(page, 'remote').click()
    expect(openPanels(page)).toEqual(['defaults', 'remote'])
    rowOf(page, 'defaults').click()
    expect(openPanels(page)).toEqual(['remote'])
    rowOf(page, 'plugins').click()
    rowOf(page, 'desktop').click()
    // DOM order is row order, not click order.
    expect(openPanels(page)).toEqual(['remote', 'desktop', 'plugins'])
    for (const id of ['remote', 'desktop', 'plugins']) rowOf(page, id).click()
    expect(openPanels(page)).toEqual([])
    for (const id of ACCORDIONS) rowOf(page, id).click()
    expect(openPanels(page)).toEqual([...ACCORDIONS])
    rowOf(page, 'desktop').click()
    rowOf(page, 'defaults').click()
    expect(openPanels(page)).toEqual(['remote', 'plugins', 'tools'])
    expect(visibleScreens(page)).toEqual(['home'])
    expect(title(page).textContent).toBe('Settings')
    expect(title(page).getAttribute('data-i18n')).toBe('settingsTitle')
    expect(page.root.scrollTop).toBe(137)
    expect(page.isOpen()).toBe(true)
  })

  it('提供方 pushes its screen; back restores the home scroll and the open panels', async () => {
    const page = await openPage(makeFetchHandler({}), 2)
    rowOf(page, 'defaults').click()
    page.root.scrollTop = 137
    rowOf(page, 'providers').click()
    expect(isHidden(screenOf(page, 'providers'))).toBe(false)
    expect(screenOf(page, 'providers').className).toBe('pt-3')
    expect(visibleScreens(page)).toEqual(['providers'])
    expect(title(page).textContent).toBe('PROVIDERS')
    expect(title(page).getAttribute('data-i18n')).toBe('providersSection')
    expect(page.root.scrollTop).toBe(0)
    // Screen body: the list and the add row, no section label.
    const providersScreen = screenOf(page, 'providers')
    expect(providersScreen.querySelectorAll('[data-provider-card]').length).toBe(2)
    expect(providersScreen.lastElementChild).toBe(q(page.root, '[data-add-provider]'))
    // The add row aligns its plus with the provider cards' TEXT edge (screen
    // mx-3 + own px-3.5 = 26px), the same line the in-panel add rows sit on.
    expect(q(page.root, '[data-add-provider]').className).toBe(
      'flex items-center gap-1.5 px-3.5 py-2.5 text-[13px] text-blue cursor-pointer select-none mx-3 mb-1',
    )
    expect(providersScreen.firstElementChild).toBe(q(page.root, '[data-provider-card]').parentElement)
    expect(providersScreen.textContent).not.toContain('PROVIDERS')
    // The home panels keep their state under the hidden screen.
    expect(isHidden(panelOf(page, 'defaults'))).toBe(false)
    back(page)
    expect(visibleScreens(page)).toEqual(['home'])
    expect(page.root.scrollTop).toBe(137)
    expect(openPanels(page)).toEqual(['defaults'])
    expect(chevOf(page, 'defaults').className).toBe(CHEV_OPEN)
  })

  it('back walks one level for the pushed screens; the Web row opens the web screen', async () => {
    const page = await openPage(makeFetchHandler({}), 2)
    const push = (open: () => void) => {
      page.root.scrollTop = 50
      open()
      expect(page.root.scrollTop).toBe(0)
    }
    // Home left at 50 is what home remembers; a pushed screen's own scroll
    // (77 below) must never become home's position.
    push(() => rowOf(page, 'providers').click())
    page.root.scrollTop = 77
    q(page.root, '[data-provider-card]').click()
    expect(page.root.scrollTop).toBe(0)
    expect(title(page).textContent).toBe('Edit provider')
    back(page)
    expect(visibleScreens(page)).toEqual(['providers'])
    expect(title(page).textContent).toBe('PROVIDERS')
    back(page)
    expect(visibleScreens(page)).toEqual(['home'])
    expect(page.root.scrollTop).toBe(50)

    push(() => rowOf(page, 'providers').click())
    push(() => q(page.root, '[data-add-provider]').click())
    expect(title(page).textContent).toBe('Add provider')
    back(page)
    expect(visibleScreens(page)).toEqual(['providers'])
    back(page)
    expect(visibleScreens(page)).toEqual(['home'])

    push(() => q(page.root, '[data-web-row]').click())
    expect(visibleScreens(page)).toEqual(['web'])
    expect(title(page).textContent).toBe('Web')
    expect(title(page).hasAttribute('data-i18n')).toBe(false)
    push(() => q(page.root, '[data-add-web-engine]').click())
    expect(visibleScreens(page)).toEqual(['webAdd'])
    expect(title(page).textContent).toBe('Add Engine')
    back(page)
    expect(visibleScreens(page)).toEqual(['web'])
    back(page)
    expect(visibleScreens(page)).toEqual(['home'])

    back(page)
    expect(page.isOpen()).toBe(false)
    expect(page.root.style.display).toBe('none')
  })

  it('remote form swaps in place inside the open panel; its own back returns to the list', async () => {
    localStorage.setItem('wui_remotes', JSON.stringify(TWO_REMOTES))
    const page = await openPage(makeFetchHandler({}), 2)
    const panel = panelOf(page, 'remote')
    const form = q(page.root, '[data-remote-form]')
    const list = q(page.root, '[data-remote-list]')
    const add = q(page.root, '[data-remote-add]')
    // The form's own back + title rows lead it (master's in-place shape).
    const head = form.firstElementChild as HTMLElement
    expect(head.className).toBe('flex items-center gap-1 px-2 pt-1.5')
    expect(head.children.length).toBe(2)
    expect(head.children[0].className).toBe(
      'w-8 h-8 -ml-1.5 rounded-lg flex items-center justify-center text-t2 cursor-pointer select-none',
    )
    expect(head.children[0].hasAttribute('data-remote-back')).toBe(true)
    expect(head.children[0].getAttribute('aria-label')).toBe(t('settingsBack'))
    expect(head.children[1].className).toBe('text-[13px] font-semibold flex-1')
    expect((head.children[1] as HTMLElement).textContent).toBe('REMOTE ENDPOINT')
    expect((head.children[1] as HTMLElement).getAttribute('data-i18n')).toBe('remoteSection')

    rowOf(page, 'remote').click()
    expect(valueOf(page, 'remote').textContent).toBe('2')
    expect(isHidden(list)).toBe(false)
    expect(isHidden(add)).toBe(false)
    expect(isHidden(form)).toBe(true)

    page.root.scrollTop = 60
    q(page.root, '[data-remote-entry]').click()
    expect(isHidden(form)).toBe(false)
    expect(isHidden(list)).toBe(true)
    expect(isHidden(add)).toBe(true)
    expect(page.root.scrollTop).toBe(0)
    expect(q<HTMLInputElement>(page.root, '[data-remote-name]').value).toBe('nas')

    q(page.root, '[data-remote-back]').click()
    expect(isHidden(form)).toBe(true)
    expect(isHidden(list)).toBe(false)
    expect(isHidden(add)).toBe(false)
    // Back lands on the list with the panel open — Settings stays on home.
    expect(isHidden(panel)).toBe(false)
    expect(openPanels(page)).toEqual(['remote'])
    expect(visibleScreens(page)).toEqual(['home'])
    expect(page.isOpen()).toBe(true)

    q(page.root, '[data-remote-add]').click()
    input(q<HTMLInputElement>(page.root, '[data-remote-name]'), 'studio')
    input(q<HTMLInputElement>(page.root, '[data-remote-host]'), '192.168.2.7')
    input(q<HTMLInputElement>(page.root, '[data-remote-port]'), '9001')
    q(page.root, '[data-remote-save]').click()
    expect(toastText(page)).toBe(t('remoteSaved'))
    expect(isHidden(form)).toBe(true)
    expect(isHidden(list)).toBe(false)
    expect(isHidden(panel)).toBe(false)
    expect(valueOf(page, 'remote').textContent).toBe('3')

    q(page.root, '[data-remote-entry]').click()
    q(page.root, '[data-remote-delete]').click()
    expect(isHidden(form)).toBe(true)
    expect(isHidden(list)).toBe(false)
    expect(isHidden(panel)).toBe(false)
    expect(valueOf(page, 'remote').textContent).toBe('2')
    expect(visibleScreens(page)).toEqual(['home'])
  })

  it('desktop form swaps in place inside the open panel; its own back returns to the list', async () => {
    const mock = makeFetchHandler({ devices: TWO_DEVICES })
    const page = await openPage(mock, 2)
    await vi.waitFor(() => { expect(valueOf(page, 'desktop').textContent).toBe('2') })
    const devicePuts = () =>
      mock.mock.calls.filter(([u, i]) => u === '/api/settings/remotedesktop' && i?.method === 'PUT').length
    const panel = panelOf(page, 'desktop')
    const form = q(page.root, '[data-rd-form]')
    const list = q(page.root, '[data-rd-list]')
    const add = q(page.root, '[data-rd-add]')
    const head = form.firstElementChild as HTMLElement
    expect(head.className).toBe('flex items-center gap-1 px-2 pt-1.5')
    expect(head.children.length).toBe(2)
    expect(head.children[0].className).toBe(
      'w-8 h-8 -ml-1.5 rounded-lg flex items-center justify-center text-t2 cursor-pointer select-none',
    )
    expect(head.children[0].hasAttribute('data-rd-back')).toBe(true)
    expect(head.children[0].getAttribute('aria-label')).toBe(t('settingsBack'))
    expect(head.children[1].className).toBe('text-[13px] font-semibold flex-1')
    expect((head.children[1] as HTMLElement).textContent).toBe('Edit')
    expect((head.children[1] as HTMLElement).getAttribute('data-i18n')).toBe('rdEditTitle')

    rowOf(page, 'desktop').click()
    // The list greets first; the form only replaces it on an entry/+ click.
    expect(isHidden(form)).toBe(true)
    expect(isHidden(list)).toBe(false)
    expect(isHidden(add)).toBe(false)
    q(page.root, '[data-rd-entry]').click()
    expect(isHidden(form)).toBe(false)
    expect(isHidden(list)).toBe(true)
    expect(isHidden(add)).toBe(true)
    expect(q<HTMLInputElement>(page.root, '[data-rd-name]').value).toBe('win11')

    q(page.root, '[data-rd-back]').click()
    expect(isHidden(form)).toBe(true)
    expect(isHidden(list)).toBe(false)
    expect(isHidden(panel)).toBe(false)
    expect(openPanels(page)).toEqual(['desktop'])
    expect(visibleScreens(page)).toEqual(['home'])

    q(page.root, '[data-rd-add]').click()
    input(q<HTMLInputElement>(page.root, '[data-rd-name]'), 'mac')
    input(q<HTMLInputElement>(page.root, '[data-rd-addr]'), '192.168.1.9:5900')
    q(page.root, '[data-rd-save]').click()
    await vi.waitFor(() => { expect(toastText(page)).toBe(t('remoteSaved')) })
    expect(devicePuts()).toBe(1)
    expect(isHidden(form)).toBe(true)
    expect(isHidden(list)).toBe(false)
    expect(isHidden(panel)).toBe(false)
    expect(valueOf(page, 'desktop').textContent).toBe('3')

    q(page.root, '[data-rd-entry]').click()
    q(page.root, '[data-rd-delete]').click()
    await vi.waitFor(() => { expect(valueOf(page, 'desktop').textContent).toBe('2') })
    await flushMicrotasks()
    expect(devicePuts()).toBe(2)
    expect(isHidden(form)).toBe(true)
    expect(isHidden(list)).toBe(false)
    expect(isHidden(panel)).toBe(false)
    expect(visibleScreens(page)).toEqual(['home'])
  })

  it('a collapsed panel keeps its list/form swap state', async () => {
    localStorage.setItem('wui_remotes', JSON.stringify(TWO_REMOTES))
    const page = await openPage(makeFetchHandler({}), 2)
    rowOf(page, 'remote').click()
    q(page.root, '[data-remote-add]').click()
    const form = q(page.root, '[data-remote-form]')
    expect(isHidden(form)).toBe(false)
    input(q<HTMLInputElement>(page.root, '[data-remote-name]'), 'draft')
    // Collapse and reopen: the form is still the open view with its text.
    rowOf(page, 'remote').click()
    expect(isHidden(panelOf(page, 'remote'))).toBe(true)
    rowOf(page, 'remote').click()
    expect(isHidden(form)).toBe(false)
    expect(isHidden(q(page.root, '[data-remote-list]'))).toBe(true)
    expect(q<HTMLInputElement>(page.root, '[data-remote-name]').value).toBe('draft')
    q(page.root, '[data-remote-back]').click()
    expect(isHidden(form)).toBe(true)
  })

  it('provider save / cancel / delete return to the providers list', async () => {
    // persist PUTs then refetches, so the mock must serve the mutated list.
    const live = structuredClone(PAYLOAD)
    const mock = makeFetchHandler({
      payload: live,
      onPut: (b) => {
        live.providers = b
      },
    })
    const page = await openPage(mock, 2)
    const puts = () =>
      mock.mock.calls.filter(([u, i]) => u === '/api/settings/providers' && i?.method === 'PUT').length

    rowOf(page, 'providers').click()
    q(page.root, '[data-add-provider]').click()
    input(q<HTMLInputElement>(page.root, '[data-field="name"]'), 'newp')
    input(q<HTMLInputElement>(page.root, '[data-field="url"]'), 'https://newp')
    q(page.root, '[data-add-model]').click()
    input(q<HTMLInputElement>(page.root, '[data-model-name]'), 'm1')
    q(page.root, '[data-save]').click()
    await vi.waitFor(() => { expect(toastText(page)).toBe(t('savedBackedUp')) })
    expect(visibleScreens(page)).toEqual(['providers'])
    expect(valueOf(page, 'providers').textContent).toBe('3')

    q(page.root, '[data-provider-card]').click()
    const putsBefore = puts()
    q(page.root, '[data-cancel]').click()
    expect(visibleScreens(page)).toEqual(['providers'])
    expect(puts()).toBe(putsBefore)

    // Two-tap confirm: first tap arms, second executes.
    q(page.root, '[data-provider-card]').click()
    const del = q(page.root, '[data-delete-provider]')
    del.click()
    expect(del.textContent).toBe(t('deleteArm'))
    del.click()
    await vi.waitFor(() => { expect(toastText(page)).toBe(t('deletedRestorable')) })
    expect(visibleScreens(page)).toEqual(['providers'])
    expect(valueOf(page, 'providers').textContent).toBe('2')

    back(page)
    expect(visibleScreens(page)).toEqual(['home'])
    expect(valueOf(page, 'providers').textContent).toBe('2')
  })

  it('picking a default model updates the row value in place without leaving home', async () => {
    const page = await openPage(makeFetchHandler({ payload: NO_DEFAULT }), 3)
    rowOf(page, 'defaults').click()
    const llmCard = q(page.root, '[data-default-card]')
    ;(llmCard.firstElementChild as HTMLElement).click()
    expect(isHidden(q(llmCard, '[data-default-panel]'))).toBe(false)
    q(page.root, '[data-default-model="xiaomi/mimo-v2.5"]').click()
    await vi.waitFor(() => { expect(toastText(page)).toBe(t('savedRestart')) })
    expect(q(llmCard, '.font-mono').textContent).toBe('xiaomi / mimo-v2.5')
    // The 默认模型 row has no count to refresh — the pick edits the panel row.
    expect(page.root.querySelector('[data-menu-value="defaults"]')).toBeNull()
    expect(visibleScreens(page)).toEqual(['home'])
    expect(openPanels(page)).toEqual(['defaults'])
  })

  it('a plugin list that lands after the providers renders its count without navigation', async () => {
    let release!: () => void
    const gate = new Promise<void>((r) => { release = r })
    const page = await openPage(makeFetchHandler({ plugins: TWO_PLUGINS, pluginsGate: gate }), 2)
    expect(valueOf(page, 'plugins').textContent).toBe('0')
    release()
    await vi.waitFor(() => { expect(valueOf(page, 'plugins').textContent).toBe('2') })
    expect(page.root.querySelectorAll('[data-plugin]').length).toBe(2)
    expect(visibleScreens(page)).toEqual(['home'])
  })

  it('toggling panels and returning home fetch nothing new', async () => {
    const mock = makeFetchHandler({ payload: PAYLOAD, devices: TWO_DEVICES, plugins: TWO_PLUGINS })
    const page = await openPage(mock, 2)
    await vi.waitFor(() => { expect(valueOf(page, 'plugins').textContent).toBe('2') })
    await vi.waitFor(() => { expect(valueOf(page, 'desktop').textContent).toBe('2') })
    await flushMicrotasks()
    const before = mock.mock.calls.length

    for (const id of ACCORDIONS) rowOf(page, id).click()
    for (const id of ACCORDIONS) rowOf(page, id).click()
    rowOf(page, 'providers').click()
    back(page)
    expect(valueOf(page, 'plugins').textContent).toBe('2')
    expect(valueOf(page, 'desktop').textContent).toBe('2')
    expect(mock.mock.calls.length).toBe(before)
  })

  it('home menu and GENERAL rows are real buttons with the row hover token', async () => {
    const page = await openPage(makeFetchHandler({ payload: PAYLOAD }), 2)
    await flushMicrotasks()
    const menuRows = page.root.querySelectorAll('[data-menu-row]')
    expect(menuRows.length).toBe(6)
    for (const r of menuRows) {
      expect(r.tagName).toBe('BUTTON')
      expect((r as HTMLButtonElement).type).toBe('button')
      expect(r.className).toContain('hover:bg-ink3/30')
    }
    const generalRows = page.root.querySelectorAll('[data-general-row]')
    expect(generalRows.length).toBe(5)
    for (const r of generalRows) {
      expect(r.tagName).toBe('BUTTON')
      expect((r as HTMLButtonElement).type).toBe('button')
      expect(r.className).toContain('hover:bg-ink3/30')
    }
    // The default-model rows share the row shell — same button idiom.
    const defaultRow = (page.root.querySelector('[data-default-card]') as HTMLElement)
      .firstElementChild as HTMLButtonElement
    expect(defaultRow.tagName).toBe('BUTTON')
    expect(defaultRow.className).toContain('hover:bg-ink3/30')
  })

  it('a language switch retranslates the menu row names and the collapsed panels copy', async () => {
    const page = await openPage(makeFetchHandler({ payload: PAYLOAD, devices: TWO_DEVICES }), 2)
    await vi.waitFor(() => { expect(valueOf(page, 'desktop').textContent).toBe('2') })
    expect(rowNames(page)).toEqual(['PROVIDERS', 'DEFAULT MODEL', 'REMOTE ENDPOINT', 'DESKTOPS', 'PLUGINS', 'TOOLS'])
    const providersName = q(q(page.root, '[data-menu-row="providers"]'), '[data-i18n="providersSection"]')
    // Anchored copy inside the collapsed panels must swap too (配置-row
    // precedent: retranslate scans hidden nodes).
    // The add rows carry their anchor on the label span next to the plus icon.
    const remoteAddText = q(page.root, '[data-remote-add] [data-i18n="remoteAdd"]')
    const rdAddText = q(page.root, '[data-rd-add] [data-i18n="rdAdd"]')
    const remoteFormTitle = q(q(page.root, '[data-remote-form]'), '[data-i18n="remoteSection"]')
    const rdFormTitle = q(q(page.root, '[data-rd-form]'), '[data-i18n="rdEditTitle"]')
    const remoteLabels = [...q(page.root, '[data-remote-form]').querySelectorAll('label')]
    const rdTest = q(page.root, '[data-rd-test]')

    ;(page.root.querySelectorAll('[data-general-row]')[1] as HTMLElement).click()
    q(page.root, '[data-lang-opt="zh"]').click()

    expect(rowNames(page)).toEqual(['提供方', '默认模型', '远程端点', '桌面', '插件', '工具'])
    expect(q(q(page.root, '[data-menu-row="providers"]'), '[data-i18n="providersSection"]')).toBe(providersName)
    expect(remoteAddText.textContent).toBe('添加端点')
    expect(rdAddText.textContent).toBe('添加桌面')
    expect(remoteFormTitle.textContent).toBe('远程端点')
    expect(rdFormTitle.textContent).toBe('编辑')
    expect(remoteLabels.map((l) => l.textContent)).toEqual(['名称', '主机', '端口'])
    expect(rdTest.textContent).toBe('测试')
    expect(openPanels(page)).toEqual([])
    expect(visibleScreens(page)).toEqual(['home'])

    // An open panel survives the switch, and a pushed title still translates.
    rowOf(page, 'remote').click()
    q(page.root, '[data-lang-opt="en"]').click()
    expect(openPanels(page)).toEqual(['remote'])
    expect(remoteAddText.textContent).toBe('Add Endpoint')
    expect(rowNames(page)).toEqual(['PROVIDERS', 'DEFAULT MODEL', 'REMOTE ENDPOINT', 'DESKTOPS', 'PLUGINS', 'TOOLS'])
    rowOf(page, 'providers').click()
    expect(title(page).textContent).toBe('PROVIDERS')
    back(page)
    expect(openPanels(page)).toEqual(['remote'])
  })

  it('the plugins row stays with 0 when the list is empty or fails', async () => {
    const empty = await openPage(makeFetchHandler({ plugins: [] }), 2)
    await flushMicrotasks()
    expect(valueOf(empty, 'plugins').textContent).toBe('0')
    expect(panelOf(empty, 'plugins').children.length).toBe(0)
    expect(empty.isOpen()).toBe(true)

    const failedMock = makeFetchHandler({ pluginsGetError: true })
    const failed = await openPage(failedMock, 2)
    await vi.waitFor(() => {
      expect(failedMock.mock.calls.filter(([u]) => u === '/api/settings/plugins').length).toBe(1)
    })
    await flushMicrotasks()
    expect(valueOf(failed, 'plugins').textContent).toBe('0')
    expect(panelOf(failed, 'plugins').children.length).toBe(0)
    expect(failed.isOpen()).toBe(true)
  })

  it('three locales name the menu rows and screen titles identically', () => {
    const keys: StaticKey[] = [
      'providersSection',
      'defaultModelSection',
      'remoteSection',
      'remoteDesktopSection',
      'pluginsSection',
      'toolsSection',
      'settingsTitle',
      'rdEditTitle',
      'webAddEngine',
    ]
    const table: Array<[string, string[]]> = [
      ['en', ['PROVIDERS', 'DEFAULT MODEL', 'REMOTE ENDPOINT', 'DESKTOPS', 'PLUGINS', 'TOOLS', 'Settings', 'Edit', 'Add Engine']],
      ['zh', ['提供方', '默认模型', '远程端点', '桌面', '插件', '工具', '设置', '编辑', '添加引擎']],
      ['zh-TW', ['提供者', '預設模型', '遠端端點', '桌面', '插件', '工具', '設定', '編輯', '新增引擎']],
    ]
    for (const [locale, expected] of table) {
      setLocale(locale)
      expect(keys.map((k) => t(k))).toEqual(expected)
    }
  })

  it('open() always lands on home at the top', async () => {
    const page = await openPage(makeFetchHandler({}), 2)
    expect(visibleScreens(page)).toEqual(['home'])
    expect(page.root.scrollTop).toBe(0)
    expect(valueOf(page, 'providers').textContent).toBe('2')

    rowOf(page, 'remote').click()
    page.root.scrollTop = 90
    rowOf(page, 'providers').click()
    q(page.root, '[data-provider-card]').click()
    expect(visibleScreens(page)).toEqual(['edit'])
    // The desktop shell's breakpoint path closes from whatever screen shows.
    page.close()
    page.open()
    await vi.waitFor(() => { expect(visibleScreens(page)).toEqual(['home']) })
    expect(page.root.scrollTop).toBe(0)
    expect(visibleScreens(page)).toEqual(['home'])
    // A fresh open resets the scroll but not the panel state.
    expect(openPanels(page)).toEqual(['remote'])

    // Closed while ON home at a scrolled position: the remembered scroll must
    // not survive the reopen either. Home is never hidden here, so the open()
    // chain is drained by microtasks instead of a visibility wait.
    page.root.scrollTop = 90
    page.close()
    page.open()
    await flushMicrotasks()
    expect(visibleScreens(page)).toEqual(['home'])
    expect(page.root.scrollTop).toBe(0)
  })
})
