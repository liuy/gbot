// Integration: entry (sidebar rows / gear) → chat routing → desktop shell →
// observable DOM. The mobile-path cases in the same file are the control
// group proving the byte-identical no-shell behavior.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import fs from 'fs'
import path from 'path'
import { createChat } from './chat'
import { setPopupBoundary } from './utils'

class MockIntersectionObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
  takeRecords() {
    return []
  }
}
vi.stubGlobal('IntersectionObserver', MockIntersectionObserver)

type Listener = (msg: unknown) => void
const listeners: Set<Listener> = new Set()
const sent: unknown[] = []

vi.mock('./ws', () => ({
  getConnection: () => ({
    subscribe: (fn: Listener) => {
      listeners.add(fn)
      return () => listeners.delete(fn)
    },
    send: (p: unknown) => sent.push(p),
    connected: true,
  }),
}))

// The plugin host is an external dependency of the shell: the mock records
// the opts the shell hands over (host / onClosed), mounts a probe sheet into
// the host like the real module, and removes it on close. All three exports
// must exist from the first test — chat.ts imports closePluginCard too.
const pluginHost = vi.hoisted(() => {
  const openPluginCalls: Array<{ host?: HTMLElement; onClosed?: () => void }> = []
  const openPluginCard = vi.fn(
    async (
      _card: { name: string; ui: string; running: boolean },
      opts: { host?: HTMLElement; onClosed?: () => void } = {},
    ) => {
      openPluginCalls.push(opts)
      if (opts.host) {
        const sheet = document.createElement('div')
        sheet.className = 'vnc-sheet pane-hosted'
        sheet.setAttribute('data-plugin-sheet', '')
        opts.host.appendChild(sheet)
      }
    },
  )
  const closePluginCard = vi.fn(() => {
    for (const el of document.querySelectorAll('[data-plugin-sheet]')) el.remove()
  })
  return {
    openPluginCalls,
    openPluginCard,
    closePluginCard,
    // chat.ts's card-snapshot diff and refresh path need these from the
    // first test too; the stub keeps every diff empty (never stale).
    refreshPluginCard: vi.fn(),
    pluginUiUpdates: vi.fn(() => new Map<string, string>()),
    fetchPluginList: vi.fn(async () => [
      { name: 'terminal', ui: '/plugins/terminal/ui', running: true },
      { name: 'browser', ui: '/plugins/browser/ui', running: true },
    ]),
  }
})
vi.mock('./plugin_host', () => pluginHost)

// The real model-viewer bundle loads from the daemon — never in jsdom.
vi.mock('./model_viewer_loader', () => ({
  __record: { loads: [] as string[], failNext: false },
  MODEL_VIEWER_URL: '/assets/model-viewer.esm.js',
  loadModelViewer: () => Promise.resolve(),
}))

// The artifact sheet stays real (it is the surface under test); the wrapper
// only captures its handles so a test can spy on reload / close.
const artifactProbe = vi.hoisted(
  () => ({ sheet: null as { reload: () => void; close: () => void } | null }),
)
vi.mock('./artifact', async (importOriginal) => {
  const actual = await importOriginal<typeof import('./artifact')>()
  return {
    ...actual,
    createArtifactSheet: (opts: Parameters<typeof actual.createArtifactSheet>[0]) => {
      const sheet = actual.createArtifactSheet(opts)
      artifactProbe.sheet = sheet
      return sheet
    },
  }
})

// Gate = pointer:fine AND width ≥ 768 (nav 288 + minimal chat 480).
const WIDE = '(min-width: 768px)'
const FINE = '(pointer: fine)'

function stubInnerWidth(w: number): () => void {
  const saved = Object.getOwnPropertyDescriptor(window, 'innerWidth')
  Object.defineProperty(window, 'innerWidth', { value: w, configurable: true, writable: true })
  return () => {
    if (saved) Object.defineProperty(window, 'innerWidth', saved)
  }
}

function stubMatchMedia(queries: Record<string, boolean>) {
  const state = new Map<string, boolean>(Object.entries(queries))
  const mqlListeners = new Map<string, Set<(e: MediaQueryListEvent) => void>>()
  const mql = (query: string): MediaQueryList =>
    ({
      get matches() {
        return state.get(query) ?? false
      },
      media: query,
      onchange: null,
      addEventListener: (type: string, cb: (e: MediaQueryListEvent) => void) => {
        // Real MQLs fire only 'change'; a type-agnostic stub would hide
        // event-name regressions from mutation testing.
        if (type !== 'change') return
        if (!mqlListeners.has(query)) mqlListeners.set(query, new Set())
        mqlListeners.get(query)!.add(cb)
      },
      removeEventListener: (type: string, cb: (e: MediaQueryListEvent) => void) => {
        if (type !== 'change') return
        mqlListeners.get(query)?.delete(cb)
      },
      addListener: () => {},
      removeListener: () => {},
      dispatchEvent: () => true,
    }) as unknown as MediaQueryList
  vi.stubGlobal('matchMedia', mql)
  return {
    set: (query: string, matches: boolean) => {
      state.set(query, matches)
      const e = { matches, media: query } as MediaQueryListEvent
      for (const cb of mqlListeners.get(query) ?? []) cb(e)
    },
  }
}

const ARTIFACTS = [
  { name: 'game.html', size: 100, mtime: Date.now() - 60_000 },
  { name: 'model.glb', size: 2048, mtime: Date.now() - 120_000 },
]

function stubFetch() {
  const counts = new Map<string, number>()
  const bodies: Record<string, unknown> = {
    '/api/artifacts': ARTIFACTS,
    '/api/settings/remotedesktop': {
      devices: [{ name: 'e5', addr: 'ws://127.0.0.1:8006', pass: '' }],
    },
    '/api/settings/providers': { providers: [], default: { provider: '', model: '' } },
  }
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string) => {
      counts.set(url, (counts.get(url) ?? 0) + 1)
      const body = bodies[url]
      if (body === undefined) return { ok: false, status: 404, json: async () => ({}) }
      // A promise body defers json() until a test resolves it, so one list
      // can be made the last of a refresh triple to land.
      return { ok: true, status: 200, json: async () => body }
    }),
  )
  return { count: (url: string) => counts.get(url) ?? 0, bodies }
}

function deferred<T>() {
  let resolve!: (v: T) => void
  const promise = new Promise<T>((r) => {
    resolve = r
  })
  return { promise, resolve }
}

async function flushMicrotasks() {
  for (let i = 0; i < 10; i++) await Promise.resolve()
}

function mountChat(gates: Record<string, boolean>) {
  const mm = stubMatchMedia(gates)
  const fetchInfo = stubFetch()
  document.body.innerHTML = ''
  const chat = createChat({ connected: true })
  document.body.appendChild(chat.root)
  return { chat, mm, fetchInfo }
}

let restoreW: (() => void) | null = null

// 1200 by default: an expanded nav leaves 432 for the pane, so the shell has
// no reason to fold. Tight viewports opt in per test.
async function mountDesktop(vw = 1200) {
  restoreW = stubInnerWidth(vw)
  const h = mountChat({ [WIDE]: true, [FINE]: true })
  await flushMicrotasks()
  return h
}

const paneOf = (chat: { root: HTMLElement }): HTMLElement =>
  chat.root.querySelector('[data-pane]') as HTMLElement
const paneBodyOf = (chat: { root: HTMLElement }): HTMLElement =>
  chat.root.querySelector('[data-pane-body]') as HTMLElement
const navFolded = (chat: { root: HTMLElement }) =>
  chat.root.classList.contains('nav-collapsed')
const paneW = (chat: { root: HTMLElement }) =>
  Number(paneOf(chat).style.getPropertyValue('--pane-w').replace('px', ''))

async function clickArtifactRow(chat: { root: HTMLElement }, name: string) {
  const rows = chat.root.querySelectorAll('.sidebar-artifacts .artifact-row')
  for (const row of rows) {
    if ((row.textContent ?? '').includes(name)) {
      ;(row as HTMLElement).click()
      return
    }
  }
  throw new Error('artifact row not found: ' + name)
}

function dispatchEvents(es: unknown[]) {
  for (const e of es) {
    listeners.forEach((fn) => fn({ type: 'event', event: e }))
  }
}

// A Write tool turn whose result lands in the artifacts directory — the
// appendArtifactCards path (drives the refresh gate at query_end).
function runWriteQuery(id: string, path: string) {
  dispatchEvents([
    { type: 'query_start' },
    { type: 'tool_start', tool_use: { id, name: 'Write', summary: path } },
  ])
  dispatchEvents([
    { type: 'tool_end', tool_result: { tool_use_id: id, display_output: 'wrote file', is_error: false } },
    { type: 'query_end', aborted: false },
  ])
}

function runEmptyQuery() {
  dispatchEvents([{ type: 'query_start' }])
  dispatchEvents([{ type: 'query_end', aborted: false }])
}

beforeEach(() => {
  listeners.clear()
  sent.length = 0
  pluginHost.openPluginCard.mockClear()
  pluginHost.closePluginCard.mockClear()
  pluginHost.fetchPluginList.mockClear()
  pluginHost.openPluginCalls.length = 0
})

afterEach(() => {
  restoreW?.()
  restoreW = null
  vi.unstubAllGlobals()
  // The popup boundary is module state the shell only registers, never
  // clears on teardown: a desktop mount would leak into the next test.
  setPopupBoundary(null)
  localStorage.removeItem('gbot-pane-width')
  document.body.innerHTML = ''
})

describe('chat desktop shell (integration)', () => {
  it('desktop activation: shell class, persistent sidebar form, nav refresh triple', async () => {
    const h = await mountDesktop()
    expect(h.chat.root.classList.contains('desktop-shell')).toBe(true)
    const sidebarRoot = h.chat.root.querySelector('[data-sidebar]') as HTMLElement
    expect(sidebarRoot.style.transform).toBe('')
    expect(h.fetchInfo.count('/api/artifacts')).toBe(1)
    expect(h.fetchInfo.count('/api/settings/remotedesktop')).toBe(1)
    expect(pluginHost.fetchPluginList).toHaveBeenCalledTimes(1)
  })

  it('plugin row click docks the card into the pane body; the nav stays expanded at 1200', async () => {
    const h = await mountDesktop()
    ;(h.chat.root.querySelector('[data-plugin-row="terminal"]') as HTMLElement).click()
    expect(pluginHost.openPluginCard).toHaveBeenCalledTimes(1)
    expect(pluginHost.openPluginCalls[0].host).toBe(paneBodyOf(h.chat))
    expect(paneOf(h.chat).classList.contains('open')).toBe(true)
    expect(navFolded(h.chat)).toBe(false)
    expect(paneW(h.chat)).toBe(432)
  })

  it('plugin row click at 1024 folds the nav to the rail (no room: 256 < 320) and keeps the pane at 480', async () => {
    const h = await mountDesktop(1024)
    ;(h.chat.root.querySelector('[data-plugin-row="terminal"]') as HTMLElement).click()
    expect(navFolded(h.chat)).toBe(true)
    expect(paneW(h.chat)).toBe(480)
  })

  it('device row click docks the VNC console into the pane body', async () => {
    const h = await mountDesktop()
    ;(h.chat.root.querySelector('[data-device-row="e5"]') as HTMLElement).click()
    await flushMicrotasks()
    const veil = h.chat.root.querySelector('.vnc-veil') as HTMLElement
    expect(veil.parentElement).toBe(paneBodyOf(h.chat))
    expect(veil.style.display).not.toBe('none')
    expect(paneOf(h.chat).classList.contains('open')).toBe(true)
    // The shell adapter routed the device into the sheet (title is the
    // device name), not just reparented a hidden root.
    expect((veil.querySelector('[data-vnc-title]') as HTMLElement).textContent).toBe('e5')
  })

  it('artifact file row click previews in the pane sheet', async () => {
    const h = await mountDesktop()
    await clickArtifactRow(h.chat, 'game.html')
    await flushMicrotasks()
    const sheet = h.chat.root.querySelector('.artifact-sheet') as HTMLElement
    expect(sheet.parentElement).toBe(paneBodyOf(h.chat))
    expect(paneOf(h.chat).classList.contains('open')).toBe(true)
    expect((sheet.querySelector('iframe') as HTMLIFrameElement).getAttribute('src')).toBe(
      '/artifacts/game.html',
    )
  })

  it('glTF goes into the pane on the same sheet path (no bottom-sheet fork)', async () => {
    const h = await mountDesktop()
    await clickArtifactRow(h.chat, 'model.glb')
    await flushMicrotasks()
    const sheet = h.chat.root.querySelector('.artifact-sheet') as HTMLElement
    expect(paneOf(h.chat).classList.contains('open')).toBe(true)
    expect(sheet.parentElement).toBe(paneBodyOf(h.chat))
    expect(sheet.querySelector('model-viewer')).not.toBeNull()
  })

  it('artifact sheet self-close (handle tap) closes the whole pane', async () => {
    const h = await mountDesktop()
    await clickArtifactRow(h.chat, 'game.html')
    await flushMicrotasks()
    const sheet = h.chat.root.querySelector('.artifact-sheet') as HTMLElement
    const handle = sheet.querySelector('.sheet-handle') as HTMLElement
    handle.dispatchEvent(new PointerEvent('pointerdown', { clientY: 100, bubbles: true, cancelable: true }))
    handle.dispatchEvent(new PointerEvent('pointerup', { clientY: 100, bubbles: true, cancelable: true }))
    expect(paneOf(h.chat).classList.contains('open')).toBe(false)
    expect(sheet.parentElement).toBe(h.chat.root)
    expect(sheet.style.height).toBe('0px')
  })

  it('artifact docks with the hosted bar (pane-hosted, no phone chrome visible to the shell) and its ‹ back closes the whole pane', async () => {
    const h = await mountDesktop()
    await clickArtifactRow(h.chat, 'game.html')
    await flushMicrotasks()
    const sheet = h.chat.root.querySelector('.artifact-sheet') as HTMLElement
    expect(sheet.classList.contains('pane-hosted')).toBe(true)
    const bar = sheet.querySelector('[data-artifact-bar]') as HTMLElement
    expect(bar).not.toBeNull()
    expect((bar.querySelector('[data-artifact-name]') as HTMLElement).textContent).toBe('game.html')
    // The hosted bar is the sheet's own close affordance: ‹ → close() →
    // onSelfClose → the shell tears the surface down and the root returns
    // home in its phone shape (no pane-hosted; the bar stays, phone-shaped).
    ;(bar.querySelector('[data-artifact-back]') as HTMLElement).click()
    expect(paneOf(h.chat).classList.contains('open')).toBe(false)
    expect(sheet.parentElement).toBe(h.chat.root)
    expect(sheet.style.height).toBe('0px')
    expect(sheet.classList.contains('pane-hosted')).toBe(false)
    expect(sheet.querySelector('[data-artifact-bar]')).not.toBeNull()
    expect(paneBodyOf(h.chat).children.length).toBe(0)
  })

  it('clicking the docked artifact\u2019s chat card reloads it in place; another card switches, its row still toggles closed', async () => {
    const h = await mountDesktop()
    runWriteQuery('w-1', '/home/u/.gbot/projects/abc/artifacts/game.html')
    await flushMicrotasks()
    // The pane shows a different artifact first: that card must still switch.
    await clickArtifactRow(h.chat, 'model.glb')
    await flushMicrotasks()
    const sheetEl = h.chat.root.querySelector('.artifact-sheet') as HTMLElement
    const barName = () =>
      (sheetEl.querySelector('[data-artifact-name]') as HTMLElement).textContent
    const reload = vi.spyOn(artifactProbe.sheet!, 'reload')
    const close = vi.spyOn(artifactProbe.sheet!, 'close')
    const card = h.chat.root.querySelector('.artifact-card') as HTMLElement
    card.click()
    expect(reload).not.toHaveBeenCalled()
    expect(close).toHaveBeenCalledTimes(1)
    expect(paneOf(h.chat).classList.contains('open')).toBe(true)
    expect(barName()).toBe('game.html')

    // Same artifact as the docked one: a reload, never the row toggle.
    card.click()
    expect(reload).toHaveBeenCalledTimes(1)
    expect(close).toHaveBeenCalledTimes(1)
    expect(paneOf(h.chat).classList.contains('open')).toBe(true)
    expect(sheetEl.parentElement).toBe(paneBodyOf(h.chat))
    expect(sheetEl.style.height).toBe('70%')
    // The row is the toggle: the same artifact re-requested there closes.
    await clickArtifactRow(h.chat, 'game.html')
    expect(paneOf(h.chat).classList.contains('open')).toBe(false)
    expect(sheetEl.parentElement).toBe(h.chat.root)
    expect(sheetEl.style.height).toBe('0px')
    expect(reload).toHaveBeenCalledTimes(1)
    reload.mockRestore()
    close.mockRestore()
  })

  it('VNC self-close (‹ back) closes the whole pane and hides the veil', async () => {
    const h = await mountDesktop()
    ;(h.chat.root.querySelector('[data-device-row="e5"]') as HTMLElement).click()
    await flushMicrotasks()
    const veil = h.chat.root.querySelector('.vnc-veil') as HTMLElement
    ;(veil.querySelector('[data-vnc-back]') as HTMLElement).click()
    expect(paneOf(h.chat).classList.contains('open')).toBe(false)
    expect(veil.parentElement).toBe(h.chat.root)
    expect(veil.style.display).toBe('none')
  })

  it('switching surfaces releases the previous one (vnc → artifact → vnc)', async () => {
    const h = await mountDesktop()
    ;(h.chat.root.querySelector('[data-device-row="e5"]') as HTMLElement).click()
    await flushMicrotasks()
    const veil = h.chat.root.querySelector('.vnc-veil') as HTMLElement
    // vnc → artifact: the console's own close path runs (hidden) and the
    // root returns home.
    await clickArtifactRow(h.chat, 'game.html')
    await flushMicrotasks()
    expect(veil.parentElement).toBe(h.chat.root)
    expect(veil.style.display).toBe('none')
    const sheet = h.chat.root.querySelector('.artifact-sheet') as HTMLElement
    expect(sheet.parentElement).toBe(paneBodyOf(h.chat))
    // artifact → vnc: the sheet's close runs (height collapses) and the
    // root returns home.
    ;(h.chat.root.querySelector('[data-device-row="e5"]') as HTMLElement).click()
    await flushMicrotasks()
    expect(sheet.parentElement).toBe(h.chat.root)
    expect(sheet.style.height).toBe('0px')
    expect(veil.parentElement).toBe(paneBodyOf(h.chat))
  })

  it('settings docks in the pane; home back closes the whole pane (onSelfClose chain)', async () => {
    const h = await mountDesktop()
    ;(h.chat.root.querySelector('[data-settings-btn]') as HTMLElement).click()
    const paneBody = paneBodyOf(h.chat)
    expect(paneOf(h.chat).classList.contains('open')).toBe(true)
    expect(paneBody.children.length).toBe(1)
    const hosted = paneBody.children[0] as HTMLElement
    expect(hosted.classList.contains('pane-hosted-page')).toBe(true)
    expect(hosted.style.display).toBe('')
    expect(hosted.className).toContain('overflow-y-auto')
    await flushMicrotasks()
    const back = hosted.querySelector('[data-back]') as HTMLElement
    expect(back).not.toBeNull()
    back.click()
    expect(paneOf(h.chat).classList.contains('open')).toBe(false)
    expect(hosted.parentElement).toBe(h.chat.root)
    expect(hosted.style.display).toBe('none')
  })

  it('breakpoint exit with a plugin pane: probe leaves the pane, classes drop', async () => {
    const h = await mountDesktop()
    ;(h.chat.root.querySelector('[data-plugin-row="terminal"]') as HTMLElement).click()
    const before = h.fetchInfo.count('/api/artifacts')
    h.mm.set(WIDE, false)
    expect(h.chat.root.classList.contains('desktop-shell')).toBe(false)
    expect(paneOf(h.chat).classList.contains('open')).toBe(false)
    expect(paneBodyOf(h.chat).querySelector('[data-plugin-sheet]')).toBeNull()
    // Deactivation is not an activation: the nav refresh must not re-run.
    expect(h.fetchInfo.count('/api/artifacts')).toBe(before)
  })

  it('breakpoint exit with settings docked: root returns home, closed', async () => {
    const h = await mountDesktop()
    ;(h.chat.root.querySelector('[data-settings-btn]') as HTMLElement).click()
    const hosted = paneBodyOf(h.chat).children[0] as HTMLElement
    h.mm.set(WIDE, false)
    expect(h.chat.root.classList.contains('desktop-shell')).toBe(false)
    expect(hosted.parentElement).toBe(h.chat.root)
    expect(hosted.style.display).toBe('none')
    expect(hosted.classList.contains('pane-hosted-page')).toBe(false)
  })

  it('header hamburger toggles the nav: expanded → rail → expanded, pane untouched', async () => {
    const h = await mountDesktop()
    ;(h.chat.root.querySelector('[data-plugin-row="terminal"]') as HTMLElement).click()
    const hamburger = h.chat.root.querySelector('button[aria-label="Menu"]') as HTMLElement
    hamburger.click()
    expect(navFolded(h.chat)).toBe(true)
    expect(paneOf(h.chat).classList.contains('open')).toBe(true)
    expect(pluginHost.closePluginCard).not.toHaveBeenCalled()
    expect(paneW(h.chat)).toBe(480)
    hamburger.click()
    expect(navFolded(h.chat)).toBe(false)
    expect(paneOf(h.chat).classList.contains('open')).toBe(true)
    expect(paneW(h.chat)).toBe(432)
  })

  it('the rail has the sessions slot, four shortcuts, and the gear; the header hamburger expands a folded nav and the pane clamps to the room left', async () => {
    const h = await mountDesktop(1024)
    ;(h.chat.root.querySelector('[data-plugin-row="terminal"]') as HTMLElement).click()
    expect(navFolded(h.chat)).toBe(true)
    const rail = h.chat.root.querySelector('[data-sidebar-mini]') as HTMLElement
    // New-session slot + four section shortcuts + the gear.
    expect(rail.querySelectorAll('button').length).toBe(6)
    expect(rail.querySelector('[data-rail-expand]')).toBeNull()
    expect(h.chat.root.querySelectorAll('button[aria-label="Menu"]').length).toBe(1)
    ;(h.chat.root.querySelector('button[aria-label="Menu"]') as HTMLElement).click()
    expect(navFolded(h.chat)).toBe(false)
    expect(paneOf(h.chat).classList.contains('open')).toBe(true)
    expect(pluginHost.closePluginCard).not.toHaveBeenCalled()
    // 1024 - 288 - 480 = 256: nav + pane + chat fit the viewport exactly.
    expect(paneW(h.chat)).toBe(256)
    expect(288 + paneW(h.chat) + 480).toBe(1024)
  })
  it('the games rail icon opens its flyout; the chess row launches the game pane', async () => {
    const h = await mountDesktop(1200)
    ;(h.chat.root.querySelector('[data-rail-sec="games"]') as HTMLElement).click()
    const flyout = document.querySelector('[data-rail-flyout]') as HTMLElement
    expect(flyout.classList.contains('open')).toBe(true)
    const row = flyout.querySelector('.rail-flyout-item') as HTMLElement
    // The flyout row carries the piece glyph.
    expect(row.textContent).toBe('帅Chinese Chess')
    row.click()
    await flushMicrotasks()
    // Same launch path as the nav's game row: the shell hosts the artifact
    // sheet for the builtin game id, no intermediate panel involved.
    const sheet = h.chat.root.querySelector('.artifact-sheet') as HTMLElement
    expect(sheet.parentElement).toBe(paneBodyOf(h.chat))
    expect(paneOf(h.chat).classList.contains('open')).toBe(true)
    expect((sheet.querySelector('iframe') as HTMLIFrameElement).getAttribute('src')).toBe(
      '/artifacts/chess',
    )
  })

  it('one device opens straight from the desktop icon; two artifacts go through the flyout', async () => {
    const h = await mountDesktop(1200)
    // Uniform flyout: one device still lists through the flyout, the row
    // click opens the VNC pane.
    ;(h.chat.root.querySelector('[data-rail-sec="desktop"]') as HTMLElement).click()
    const deviceFlyout = document.querySelector('[data-rail-flyout]') as HTMLElement
    expect(deviceFlyout.classList.contains('open')).toBe(true)
    ;(deviceFlyout.querySelector('.rail-flyout-item') as HTMLElement).click()
    await flushMicrotasks()
    const veil = h.chat.root.querySelector('.vnc-veil') as HTMLElement
    expect(veil.parentElement).toBe(paneBodyOf(h.chat))
    expect((veil.querySelector('[data-vnc-title]') as HTMLElement).textContent).toBe('e5')
    const flyout = document.querySelector('[data-rail-flyout]') as HTMLElement
    expect(flyout.classList.contains('open')).toBe(false)
    // Two artifacts on disk → the artifacts icon opens the body-level flyout,
    // and its row opens the pane surface before closing the flyout.
    ;(h.chat.root.querySelector('[data-rail-sec="artifacts"]') as HTMLElement).click()
    expect(flyout.classList.contains('open')).toBe(true)
    // Shared tree rows: name span + relative time (1m / 2m ago).
    const rows = Array.from(flyout.querySelectorAll('.artifact-row')) as HTMLElement[]
    expect(rows.map((r) => r.textContent)).toEqual(['game.html1m', 'model.glb2m'])
    rows[0].click()
    await flushMicrotasks()
    expect(flyout.classList.contains('open')).toBe(false)
    const sheet = h.chat.root.querySelector('.artifact-sheet') as HTMLElement
    expect(paneOf(h.chat).classList.contains('open')).toBe(true)
    expect((sheet.querySelector('iframe') as HTMLIFrameElement).getAttribute('src')).toBe(
      '/artifacts/game.html',
    )
    // The header hamburger is still the nav's single toggle.
    ;(h.chat.root.querySelector('button[aria-label="Menu"]') as HTMLElement).click()
    expect(navFolded(h.chat)).toBe(true)
    ;(h.chat.root.querySelector('button[aria-label="Menu"]') as HTMLElement).click()
    expect(navFolded(h.chat)).toBe(false)
  })
  it('the open pane docks its row inside the artifacts flyout (gb-docked-sync → syncRows)', async () => {
    const h = await mountDesktop(1200)
    await clickArtifactRow(h.chat, 'game.html')
    await flushMicrotasks()
    // The pane is open and the sidebar row is docked; the rail flyout does
    // not exist yet (hover is decoupled from the pane lifecycle).
    ;(h.chat.root.querySelector('[data-rail-sec="artifacts"]') as HTMLElement).click()
    const flyout = document.querySelector('[data-rail-flyout]') as HTMLElement
    expect(flyout.classList.contains('open')).toBe(true)
    const flyoutRow = flyout.querySelector('[data-artifact-row="game.html"]') as HTMLElement
    expect(flyoutRow).not.toBeNull()
    // The pane opened BEFORE these rows were built: the bar can only come
    // from the rebuild dispatching gb-docked-sync and the shell re-marking
    // with its document-scope query.
    expect(flyoutRow.classList.contains('docked')).toBe(true)
  })

  it('an artifact write during a desktop session refreshes the nav list', async () => {
    const h = await mountDesktop()
    runWriteQuery('w-1', '/home/u/.gbot/projects/abc/artifacts/fresh.html')
    await flushMicrotasks()
    expect(h.fetchInfo.count('/api/artifacts')).toBe(2)
  })

  it('a writeless query does not refresh the nav list', async () => {
    const h = await mountDesktop()
    runEmptyQuery()
    await flushMicrotasks()
    expect(h.fetchInfo.count('/api/artifacts')).toBe(1)
  })

  describe('docked row survives a list rebuild', () => {
    const rowOf = (chat: { root: HTMLElement }, attr: string, key: string): HTMLElement =>
      chat.root.querySelector(`[${attr}="${key}"]`) as HTMLElement

    it('artifact row: a write lands while the artifact is docked — the rebuilt row keeps its bar', async () => {
      const h = await mountDesktop()
      await clickArtifactRow(h.chat, 'game.html')
      await flushMicrotasks()
      const before = rowOf(h.chat, 'data-artifact-row', 'game.html')
      expect(before.classList.contains('docked')).toBe(true)
      runWriteQuery('w-1', '/home/u/.gbot/projects/abc/artifacts/fresh.html')
      await flushMicrotasks()
      // setArtifacts rebuilt the tree (the old row is detached): the bar on
      // the new row can only come from the shell re-syncing after it.
      expect(before.isConnected).toBe(false)
      expect(rowOf(h.chat, 'data-artifact-row', 'game.html').classList.contains('docked')).toBe(true)
      expect(h.fetchInfo.count('/api/artifacts')).toBe(2)
    })

    it('artifact row: clear-all rebuilds the list — the rebuilt row keeps its bar', async () => {
      const h = await mountDesktop()
      await clickArtifactRow(h.chat, 'game.html')
      await flushMicrotasks()
      const before = rowOf(h.chat, 'data-artifact-row', 'game.html')
      expect(before.classList.contains('docked')).toBe(true)
      // Two-tap confirm: the first click arms, the second fires DELETE + refetch.
      const trash = h.chat.root.querySelector('[data-clear-artifacts]') as HTMLElement
      trash.click()
      trash.click()
      await flushMicrotasks()
      expect(before.isConnected).toBe(false)
      expect(rowOf(h.chat, 'data-artifact-row', 'game.html').classList.contains('docked')).toBe(true)
      expect(paneOf(h.chat).classList.contains('open')).toBe(true)
    })

    // The plugin and device lists each rebuild through their own promise in
    // refreshNavLists. The list under test is held back so it lands LAST:
    // an earlier landing is masked by the other lists' own syncRows, and
    // would hide a missing re-sync after that list's rebuild.
    it('plugin row: the plugin list lands last — the rebuilt row keeps its bar', async () => {
      const h = await mountDesktop()
      const d = deferred<Array<{ name: string; ui: string; running: boolean }>>()
      pluginHost.fetchPluginList.mockImplementationOnce(() => d.promise)
      // A breakpoint round trip re-runs the nav refresh triple on re-entry;
      // the user docks a surface while it is in flight.
      h.mm.set(WIDE, false)
      h.mm.set(WIDE, true)
      const row = rowOf(h.chat, 'data-plugin-row', 'terminal')
      row.click()
      expect(row.classList.contains('docked')).toBe(true)
      await flushMicrotasks()
      expect(row.isConnected).toBe(true)
      d.resolve([{ name: 'terminal', ui: '/plugins/terminal/ui', running: true }])
      await flushMicrotasks()
      expect(row.isConnected).toBe(false)
      expect(rowOf(h.chat, 'data-plugin-row', 'terminal').classList.contains('docked')).toBe(true)
      expect(paneOf(h.chat).classList.contains('open')).toBe(true)
    })

    it('device row: the device list lands last — the rebuilt row keeps its bar', async () => {
      const h = await mountDesktop()
      const d = deferred<{ devices: Array<{ name: string; addr: string; pass: string }> }>()
      h.fetchInfo.bodies['/api/settings/remotedesktop'] = d.promise
      h.mm.set(WIDE, false)
      h.mm.set(WIDE, true)
      expect(h.fetchInfo.count('/api/settings/remotedesktop')).toBe(2)
      const row = rowOf(h.chat, 'data-device-row', 'e5')
      row.click()
      expect(row.classList.contains('docked')).toBe(true)
      await flushMicrotasks()
      expect(row.isConnected).toBe(true)
      d.resolve({ devices: [{ name: 'e5', addr: 'ws://127.0.0.1:8006', pass: '' }] })
      await flushMicrotasks()
      expect(row.isConnected).toBe(false)
      expect(rowOf(h.chat, 'data-device-row', 'e5').classList.contains('docked')).toBe(true)
      expect(paneOf(h.chat).classList.contains('open')).toBe(true)
    })
  })

  it('the timeline column is a shell descendant with the stable chat-col hook (the shell CSS widens it)', async () => {
    const h = await mountDesktop()
    const col = h.chat.root.querySelector('.chat-col') as HTMLElement
    expect(col.className).toBe('chat-col mx-auto max-w-2xl py-4')
    expect(col.closest('.desktop-shell')).toBe(h.chat.root)
    expect(col.closest('[data-main]')).not.toBeNull()
    expect(h.chat.root.querySelectorAll('.chat-col').length).toBe(1)
  })

  it('the header row carries the header-col hook inside the shell, sharing the chat column scroll container', async () => {
    const h = await mountDesktop()
    const row = h.chat.root.querySelector('.header-col') as HTMLElement
    expect(row.className).toBe('header-col flex items-center gap-2 px-4 h-11 max-w-2xl mx-auto')
    expect(row.tagName).toBe('DIV')
    expect(row.parentElement!.tagName).toBe('HEADER')
    expect(row.closest('.desktop-shell')).toBe(h.chat.root)
    expect(row.closest('[data-main]')).not.toBeNull()
    expect(h.chat.root.querySelectorAll('.header-col').length).toBe(1)
    // One containing block for both columns is what makes the shared cap
    // line their edges up.
    expect(row.parentElement!.parentElement).toBe(h.chat.root.querySelector('.chat-col')!.parentElement)
  })

  it('the scroller carries the chat-scroll hook (the desktop reserve rule keys on it)', async () => {
    const h = await mountDesktop()
    const scroll = h.chat.root.querySelector('.chat-scroll') as HTMLElement
    // A typo in this class silently kills the desktop reserve rule — the
    // layout.test CSS pins can't see the DOM.
    expect(scroll.className).toContain('chat-scroll')
    expect(scroll.className).toContain('pb-20')
    expect(h.chat.root.querySelectorAll('.chat-scroll').length).toBe(1)
  })

  it('the input bar root carries the composer-col hook inside the shell (mx-auto centers it under the cap)', async () => {
    const h = await mountDesktop()
    const composer = h.chat.root.querySelector('.composer-col') as HTMLElement
    expect(composer.className).toBe('composer-col mx-auto px-5 pb-3 pt-1')
    expect(composer.querySelector('textarea')).not.toBeNull()
    expect(composer.closest('.desktop-shell')).toBe(h.chat.root)
    expect(composer.closest('[data-main]')).not.toBeNull()
    expect(h.chat.root.querySelectorAll('.composer-col').length).toBe(1)
  })

  it('the three chat columns fill the desktop column: each hook has a shell-scoped max-width none rule (user ruling)', async () => {
    const css = fs.readFileSync(path.resolve(__dirname, 'index.css'), 'utf-8')
    const h = await mountDesktop()
    for (const hook of ['chat-col', 'header-col', 'composer-col']) {
      const col = h.chat.root.querySelector(`.${hook}`) as HTMLElement
      expect(col.closest('.desktop-shell')).toBe(h.chat.root)
      const m = css.match(new RegExp(`\\.desktop-shell\\s+\\.${hook}\\s*\\{([^}]*)\\}`))
      expect(m).not.toBeNull()
      // chat-col additionally zeroes the wrapper's phone reserve (the
      // scroller rule below owns the desktop-sized reserve).
      expect(m![1].replace(/\s+/g, ' ').trim()).toContain('max-width: none;')
    }
    // The phone control: the utility the shell rule lifts is still on the
    // timeline and header (the composer never carried one).
    expect((h.chat.root.querySelector('.chat-col') as HTMLElement).className).toContain('max-w-2xl')
    expect((h.chat.root.querySelector('.header-col') as HTMLElement).className).toContain('max-w-2xl')
  })

  it('the usage line sits in the chat column and is centered by its recipe — phone and desktop alike', async () => {
    const h = await mountDesktop()
    // query_start is the real producer (initStreaming → setupStreaming →
    // appendProgressBar on the stream container); the recipes.test className
    // pin can't see where the DOM puts it.
    dispatchEvents([{ type: 'query_start' }])
    const statusLine = h.chat.root.querySelector('.status-line') as HTMLElement
    expect(statusLine).not.toBeNull()
    expect(statusLine.closest('.chat-col')).toBe(h.chat.root.querySelector('.chat-col'))
    expect(h.chat.root.querySelectorAll('.status-line').length).toBe(1)
    // Centering is recipe-owned, so no shell CSS is involved and the phone
    // path gets the same three utilities.
    expect(statusLine.classList.contains('w-fit')).toBe(true)
    expect(statusLine.classList.contains('max-w-full')).toBe(true)
    expect(statusLine.classList.contains('mx-auto')).toBe(true)
    // Close the turn so the live line's refresh interval is released.
    dispatchEvents([{ type: 'query_end', aborted: false }])
  })
  it('mobile control group: the usage line carries the same recipe-owned centering with no shell', async () => {
    mountChat({ [WIDE]: false, [FINE]: false })
    expect(document.querySelector('.desktop-shell')).toBeNull()
    dispatchEvents([{ type: 'query_start' }])
    await flushMicrotasks()
    const statusLine = document.querySelector('.status-line') as HTMLElement
    expect(statusLine).not.toBeNull()
    expect(statusLine.closest('.chat-col')).not.toBeNull()
    expect(statusLine.classList.contains('w-fit')).toBe(true)
    expect(statusLine.classList.contains('max-w-full')).toBe(true)
    expect(statusLine.classList.contains('mx-auto')).toBe(true)
    dispatchEvents([{ type: 'query_end', aborted: false }])
  })

  // jsdom has no layout: the main column's rect is stubbed so the inline
  // placement has real numbers to land on (nav 288 + chat 480 at 1200).
  function stubMainRect(chat: { root: HTMLElement }) {
    const main = chat.root.querySelector('[data-main]') as HTMLElement
    main.getBoundingClientRect = () =>
      ({ left: 288, top: 0, right: 768, bottom: 800, width: 480, height: 800, x: 288, y: 0, toJSON: () => ({}) }) as DOMRect
    return main
  }

  describe('header popups anchor to their triggers', () => {
    const visibleModal = (): HTMLElement | null => {
      for (const p of document.body.querySelectorAll<HTMLElement>('.modal-enter')) {
        if (!p.classList.contains('hidden')) return p
      }
      return null
    }
    // breadcrumb order: [enginePicker] [sep] [modelPicker]; the model picker
    // is the last visible 15px text button (same selector as header.test.ts).
    const modelTrigger = (chat: { root: HTMLElement }): HTMLButtonElement => {
      const triggers = chat.root.querySelectorAll<HTMLButtonElement>('button.text-\\[15px\\]:not(.hidden)')
      return triggers[triggers.length - 1]
    }
    const outsideMousedown = () =>
      document.body.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
    // jsdom has no layout: the trigger wrap's rect is stubbed so the inline
    // placement has real numbers to land on. jsdom offsetWidth/Height are 0,
    // so the unshifted left IS the trigger's right edge and the clamps never
    // bite.
    function stubTriggerRect(trigger: HTMLElement) {
      trigger.getBoundingClientRect = () =>
        ({ left: 540, top: 10, right: 700, bottom: 46, width: 160, height: 36, x: 540, y: 10, toJSON: () => ({}) }) as DOMRect
    }
    const modelWrap = (chat: { root: HTMLElement }): HTMLElement =>
      modelTrigger(chat).parentElement as HTMLElement

    it('desktop: the model picker panel anchors to its trigger, inline', async () => {
      const h = await mountDesktop()
      stubTriggerRect(modelWrap(h.chat))
      modelTrigger(h.chat).click()
      const panel = visibleModal()
      expect(panel).not.toBeNull()
      expect(panel!.querySelector('textarea[placeholder="Search..."]')).not.toBeNull()
      // Right edge on the trigger's right (700), top 6px below its bottom.
      expect(panel!.style.left).toBe('700px')
      expect(panel!.style.top).toBe('52px')
      outsideMousedown()
      expect(panel!.classList.contains('hidden')).toBe(true)
      expect(panel!.style.left).toBe('')
      expect(panel!.style.top).toBe('')
    })

    it('desktop: Esc closes the model picker alone over settings', async () => {
      // closeTopPopover's model branch must STOP the chain: one press,
      // popover only — the settings page underneath survives.
      const h = await mountDesktop()
      modelTrigger(h.chat).click()
      const panel = visibleModal()
      expect(panel).not.toBeNull()
      h.chat.root
        .querySelector('[data-settings-btn]')!
        .dispatchEvent(new MouseEvent('click', { bubbles: true }))
      const settingsRoot = h.chat.root.querySelector('.z-\\[60\\]') as HTMLElement
      expect(settingsRoot.style.display).toBe('')
      document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
      expect(panel!.classList.contains('hidden')).toBe(true)
      expect(settingsRoot.style.display).toBe('')
    })
    it('desktop: Esc never closes the artifact pane', async () => {
      const h = await mountDesktop()
      dispatchEvents([
        { type: 'artifacts', items: [{ name: 'game.html', size: 1, mtime: Date.now() }] },
      ])
      clickArtifactRow(h.chat, 'game.html')
      expect(artifactProbe.sheet!.isOpen()).toBe(true)
      document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
      expect(artifactProbe.sheet!.isOpen()).toBe(true)
    })
    it('desktop: the context popover anchors to its trigger on both show paths', async () => {
      const h = await mountDesktop()
      const trigger = h.chat.root.querySelector('[data-testid="context-trigger"]') as HTMLElement
      stubTriggerRect(trigger)
      // No breakdown yet: the loading placeholder shows first.
      trigger.click()
      const panel = visibleModal()
      expect(panel).not.toBeNull()
      expect(panel!.style.left).toBe('700px')
      expect(panel!.style.top).toBe('52px')
      // The outside-click path hides it and must drop the placement with it.
      outsideMousedown()
      expect(panel!.classList.contains('hidden')).toBe(true)
      expect(panel!.style.left).toBe('')
      expect(panel!.style.top).toBe('')
      // With breakdown data the panel renders through the showPanel path.
      // context_breakdown is a top-level ws frame, not an `event` envelope.
      listeners.forEach((fn) =>
        fn({
          type: 'context_breakdown',
          model: 'm', contextWindow: 500000, totalTokens: 5000, percentage: 1, isAutoCompact: false,
          categories: [], mcpToolsLoaded: [], mcpToolsDeferred: [], deferredBuiltinTools: [],
          systemTools: [], agents: [], skills: [],
          messageBreakdown: null,
        }),
      )
      trigger.click()
      expect(panel!.classList.contains('hidden')).toBe(false)
      expect(panel!.querySelector('[data-testid="compact-btn"]')).not.toBeNull()
      expect(panel!.style.left).toBe('700px')
      expect(panel!.style.top).toBe('52px')
      // Click-while-open closes through closePanel: placement dropped there too.
      trigger.click()
      expect(panel!.classList.contains('hidden')).toBe(true)
      expect(panel!.style.left).toBe('')
      expect(panel!.style.top).toBe('')
    })

    it('placement does not depend on the desktop gate — the boundary is out of the path', async () => {
      const h = await mountDesktop()
      stubTriggerRect(modelWrap(h.chat))
      h.mm.set(WIDE, false)
      modelTrigger(h.chat).click()
      const panel = visibleModal()
      expect(panel).not.toBeNull()
      expect(panel!.style.left).toBe('700px')
      expect(panel!.style.top).toBe('52px')
    })

    it('mobile control group: the trigger anchor applies on the phone layout too', () => {
      const h = mountChat({ [WIDE]: false, [FINE]: false })
      stubTriggerRect(modelWrap(h.chat))
      modelTrigger(h.chat).click()
      const panel = visibleModal()
      expect(panel).not.toBeNull()
      expect(panel!.style.left).toBe('700px')
      expect(panel!.style.top).toBe('52px')
    })

    it('desktop: the target picker anchors to the GBot wordmark trigger', async () => {
      const h = await mountDesktop()
      const wordmark = h.chat.root.querySelector('[data-testid="gbot-wordmark"]') as HTMLElement
      // Same rect shape as the model-picker stub: jsdom offsetWidth/Height are
      // 0, so the unshifted left IS the trigger's right edge and the clamps
      // never bite.
      wordmark.getBoundingClientRect = () =>
        ({ left: 850, top: 20, right: 900, bottom: 48, width: 50, height: 28, x: 850, y: 20, toJSON: () => ({}) }) as DOMRect
      wordmark.dispatchEvent(new MouseEvent('click', { bubbles: true }))
      const panel = document.querySelector('[data-testid="target-picker-panel"]') as HTMLElement
      expect(panel).not.toBeNull()
      expect(panel.classList.contains('hidden')).toBe(false)
      // Right edge on the trigger's right (900), top 6px below its bottom.
      expect(panel.style.left).toBe('900px')
      expect(panel.style.top).toBe('54px')
      // Close drops the placement with the panel, same as the other anchors.
      wordmark.dispatchEvent(new MouseEvent('click', { bubbles: true }))
      expect(panel.classList.contains('hidden')).toBe(true)
      expect(panel.style.left).toBe('')
      expect(panel.style.top).toBe('')
    })
  })

  describe('task popover anchors to the chat column right edge', () => {
    // task_list is a top-level ws frame (not an `event` envelope).
    function openTaskPopover() {
      listeners.forEach((fn) =>
        fn({ type: 'task_list', tasks: [{ id: '1', subject: 'Plan', status: 'pending' }] }),
      )
      ;(document.querySelector('.task-label') as SVGTextElement).closest('button')!.click()
      return document.getElementById('task-popover') as HTMLElement
    }

    it('desktop: right = viewport width - column right + the right-5 gap; bottom stays with the class', async () => {
      const h = await mountDesktop()
      stubMainRect(h.chat)
      const popover = openTaskPopover()
      expect(popover.classList.contains('hidden')).toBe(false)
      expect(popover.style.right).toBe('452px')
      expect(popover.style.bottom).toBe('')
      // Toggle shut drops the placement (the popover element outlives the close).
      ;(document.querySelector('.task-label') as SVGTextElement).closest('button')!.click()
      expect(popover.style.right).toBe('')
    })

    it('mobile control group: the same rect stub leaves the popover on the class-only right-5 rule', () => {
      const h = mountChat({ [WIDE]: false, [FINE]: false })
      stubMainRect(h.chat)
      const popover = openTaskPopover()
      expect(popover.classList.contains('hidden')).toBe(false)
      expect(popover.style.right).toBe('')
    })
  })

  describe('mobile control group (no shell)', () => {
    async function mountMobile() {
      const h = mountChat({ [WIDE]: false, [FINE]: false })
      // The mobile nav only loads its lists when the sidebar opens.
      ;(h.chat.root.querySelector('button[aria-label="Menu"]') as HTMLElement).click()
      await flushMicrotasks()
      return h
    }

    it('hamburger keeps the overlay-sidebar semantics: opens, then closes', async () => {
      const h = mountChat({ [WIDE]: false, [FINE]: false })
      const sidebarRoot = h.chat.root.querySelector('[data-sidebar]') as HTMLElement
      const hamburger = h.chat.root.querySelector('button[aria-label="Menu"]') as HTMLElement
      expect(sidebarRoot.style.transform).toBe('translateX(-100%)')
      hamburger.click()
      expect(sidebarRoot.style.transform).toBe('translateX(0px)')
      expect(navFolded(h.chat)).toBe(false)
      hamburger.click()
      expect(sidebarRoot.style.transform).toBe('translateX(-100%)')
    })

    it('no shell: the timeline keeps the phone classes with no desktop-shell ancestor to widen it', () => {
      const h = mountChat({ [WIDE]: false, [FINE]: false })
      const col = h.chat.root.querySelector('.chat-col') as HTMLElement
      expect(col.className).toBe('chat-col mx-auto max-w-2xl py-4')
      expect(col.closest('.desktop-shell')).toBeNull()
    })

    it('no shell: the header row keeps the phone classes with no desktop-shell ancestor to widen it', () => {
      const h = mountChat({ [WIDE]: false, [FINE]: false })
      const row = h.chat.root.querySelector('.header-col') as HTMLElement
      expect(row.className).toBe('header-col flex items-center gap-2 px-4 h-11 max-w-2xl mx-auto')
      expect(row.closest('.desktop-shell')).toBeNull()
    })

    it('no shell: the input bar keeps the phone classes with no desktop-shell ancestor to cap it', () => {
      const h = mountChat({ [WIDE]: false, [FINE]: false })
      const composer = h.chat.root.querySelector('.composer-col') as HTMLElement
      expect(composer.className).toBe('composer-col mx-auto px-5 pb-3 pt-1')
      expect(composer.closest('.desktop-shell')).toBeNull()
    })

    it('plugin row click takes the veil path, no shell class', async () => {
      const h = await mountMobile()
      ;(h.chat.root.querySelector('[data-plugin-row="terminal"]') as HTMLElement).click()
      expect(pluginHost.openPluginCard).toHaveBeenCalledTimes(1)
      expect(pluginHost.openPluginCalls[0].host).toBeUndefined()
      expect(h.chat.root.classList.contains('desktop-shell')).toBe(false)
    })

    it('settings gear keeps the full-screen page path', async () => {
      const h = await mountMobile()
      ;(h.chat.root.querySelector('[data-settings-btn]') as HTMLElement).click()
      await flushMicrotasks()
      const back = h.chat.root.querySelector('[data-back]') as HTMLElement
      expect(back).not.toBeNull()
      // closest walks up past the sticky hdr and frame to the page root —
      // the sidebar overlay also matches .fixed.inset-0 but is never an
      // ancestor of the back button.
      const page = back.closest('.fixed.inset-0') as HTMLElement
      expect(page.parentElement).toBe(h.chat.root)
      expect(page.style.display).toBe('')
      expect(page.classList.contains('pane-hosted-page')).toBe(false)
    })

    it('artifact rows keep the bottom-sheet path with the 70% height', async () => {
      const h = await mountMobile()
      await clickArtifactRow(h.chat, 'game.html')
      await flushMicrotasks()
      const sheet = h.chat.root.querySelector('.artifact-sheet') as HTMLElement
      expect(sheet.parentElement).toBe(h.chat.root)
      expect(sheet.style.height).toBe('70%')
    })

    it('an artifact write on mobile does not refresh the nav list', async () => {
      const h = await mountMobile()
      runWriteQuery('w-1', '/home/u/.gbot/projects/abc/artifacts/fresh.html')
      await flushMicrotasks()
      // Only the sidebar-open fetch ran: the desktop gate is off.
      expect(h.fetchInfo.count('/api/artifacts')).toBe(1)
    })

    it('glTF rows keep the bottom sheet with the model viewer mounted', async () => {
      const h = await mountMobile()
      await clickArtifactRow(h.chat, 'model.glb')
      await flushMicrotasks()
      const sheet = h.chat.root.querySelector('.artifact-sheet') as HTMLElement
      expect(sheet.parentElement).toBe(h.chat.root)
      expect(sheet.querySelector('model-viewer')).not.toBeNull()
    })

    it('artifact rows keep the phone sheet chrome: no pane-hosted class, bar mounted, handle last', async () => {
      const h = await mountMobile()
      await clickArtifactRow(h.chat, 'game.html')
      await flushMicrotasks()
      const sheet = h.chat.root.querySelector('.artifact-sheet') as HTMLElement
      expect(sheet.classList.contains('pane-hosted')).toBe(false)
      const bar = sheet.querySelector('[data-artifact-bar]') as HTMLElement
      expect((bar.querySelector('[data-artifact-name]') as HTMLElement).textContent).toBe('game.html')
      expect(sheet.lastElementChild).toBe(sheet.querySelector('.sheet-handle'))
      expect(sheet.querySelector('.sheet-ui')).toBeNull()
    })
  })
})
