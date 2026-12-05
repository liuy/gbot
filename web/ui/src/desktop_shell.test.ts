import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { createDesktopShell, clampPaneWidth } from './desktop_shell'
import { setPopupBoundary, placePopupInBoundary, createPopupPanel } from './utils'
import { openPluginCard, closePluginCard } from './plugin_host'
import type { PluginCard } from './plugin_host'
import type { RemoteDevice } from './vnc'

const CARD_A: PluginCard = { name: 'terminal', ui: '/plugins/terminal/ui', running: true }
const CARD_B: PluginCard = { name: 'browser', ui: '/plugins/browser/ui', running: true }
const DEVICE: RemoteDevice = { name: 'e5', addr: 'ws://127.0.0.1:8006', pass: '' }
const DEVICE_B: RemoteDevice = { name: 'win11', addr: 'ws://127.0.0.1:8007', pass: '' }
// Gate = pointer:fine AND width ≥ 768 (NAV_W + CHAT_MIN: nav + minimal chat).
const WIDE = '(min-width: 768px)'
const FINE = '(pointer: fine)'
const paneW = (h: { paneRoot: HTMLElement }) =>
  Number(h.paneRoot.style.getPropertyValue('--pane-w').replace('px', ''))
const navFolded = (h: { chatRoot: HTMLElement }) => h.chatRoot.classList.contains('nav-collapsed')
// Popup-boundary probe: a centered panel placed now lands on the registered
// column's center — or on nothing (class-only) when no boundary is active.
// jsdom has no layout, so the main column's rect is stubbed (nav 288 +
// chat 480 at 1200).
function placedLeft(mainEl: HTMLElement): string {
  mainEl.getBoundingClientRect = () =>
    ({ left: 288, top: 0, right: 768, bottom: 800, width: 480, height: 800, x: 288, y: 0, toJSON: () => ({}) }) as DOMRect
  const panel = createPopupPanel()
  placePopupInBoundary(panel)
  return panel.style.left
}

// matchMedia stub with a per-query state map and a listener registry, so a
// test can flip one query and drive the captured change callbacks — the
// module's gate MQLs are what register here.
function stubMatchMedia(initial: Record<string, boolean>) {
  const state = new Map<string, boolean>(Object.entries(initial))
  const listeners = new Map<string, Set<(e: MediaQueryListEvent) => void>>()
  const mql = (query: string): MediaQueryList =>
    ({
      get matches() {
        return state.get(query) ?? false
      },
      media: query,
      onchange: null,
      addEventListener: (type: string, cb: (e: MediaQueryListEvent) => void) => {
        // Real MQLs fire only 'change'; a stub that ignored the type would
        // make event-name regressions in the module invisible to mutation.
        if (type !== 'change') return
        if (!listeners.has(query)) listeners.set(query, new Set())
        listeners.get(query)!.add(cb)
      },
      removeEventListener: (type: string, cb: (e: MediaQueryListEvent) => void) => {
        if (type !== 'change') return
        listeners.get(query)?.delete(cb)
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
      for (const cb of listeners.get(query) ?? []) cb(e)
    },
  }
}

function stubInnerWidth(w: number): () => void {
  const saved = Object.getOwnPropertyDescriptor(window, 'innerWidth')
  Object.defineProperty(window, 'innerWidth', { value: w, configurable: true, writable: true })
  return () => {
    if (saved) Object.defineProperty(window, 'innerWidth', saved)
  }
}

// The fakes mirror how chat.ts wires the real modules: each surface's close
// funnels back into the shell's hostedSelfClosed (that is what the
// re-entrancy guards have to survive), and closePluginCard fires the host's
// onClosed exactly once after removing its own sheet.
function makeShell(gates: Record<string, boolean> = { [WIDE]: true, [FINE]: true }) {
  const mm = stubMatchMedia(gates)
  const chatRoot = document.createElement('div')
  document.body.appendChild(chatRoot)
  const mainEl = document.createElement('div')
  mainEl.setAttribute('data-main', '')
  chatRoot.appendChild(mainEl)

  const vncRoot = document.createElement('div')
  chatRoot.appendChild(vncRoot)
  const artRoot = document.createElement('div')
  chatRoot.appendChild(artRoot)
  const setRoot = document.createElement('div')
  chatRoot.appendChild(setRoot)

  // Recorded at close-call time: teardown must close while the sheet is
  // still inside the pane body (the close→reparent order pin).
  const closeParents: (HTMLElement | null)[] = []
  let hosted: () => void = () => {}
  let pluginOnClosed: (() => void) | null = null
  const probes: HTMLElement[] = []

  const vncSheet = { root: vncRoot, open: vi.fn(), close: vi.fn(() => hosted()) }
  const artifactSheet = {
    root: artRoot,
    open: vi.fn(),
    close: vi.fn(() => {
      closeParents.push(artRoot.parentElement)
      hosted()
    }),
  }
  const settingsPage = { root: setRoot, open: vi.fn(), close: vi.fn(() => hosted()) }
  const openPlugin = vi.fn(
    (card: PluginCard, o: { host: HTMLElement; onClosed: () => void }) => {
      pluginOnClosed = o.onClosed
      const p = document.createElement('div')
      p.className = 'plugin-probe'
      p.textContent = card.name
      probes.push(p)
      o.host.appendChild(p)
    },
  )
  const closePlugin = vi.fn(() => {
    for (const p of probes) p.remove()
    probes.length = 0
    const cb = pluginOnClosed
    pluginOnClosed = null
    cb?.()
  })
  const onModeChange = vi.fn()

  const shell = createDesktopShell({
    chatRoot,
    mainEl,
    vncSheet,
    artifactSheet,
    settingsPage,
    openPlugin,
    closePlugin,
    onModeChange,
  })
  hosted = () => shell.hostedSelfClosed()

  return {
    mm,
    chatRoot,
    mainEl,
    shell,
    vncSheet,
    artifactSheet,
    settingsPage,
    openPlugin,
    closePlugin,
    onModeChange,
    closeParents,
    paneRoot: shell.paneRoot,
    paneBody: shell.paneRoot.querySelector('[data-pane-body]') as HTMLElement,
  }
}

describe('desktop_shell', () => {
  let restoreW: (() => void) | null = null

  beforeEach(() => {
    localStorage.removeItem('gbot-pane-width')
  })
  afterEach(() => {
    restoreW?.()
    restoreW = null
    vi.unstubAllGlobals()
    localStorage.removeItem('gbot-pane-width')
    document.body.innerHTML = ''
    // The popup boundary is module state in utils; an active shell that the
    // test never deactivated would leak it into the next test.
    setPopupBoundary(null)
  })

  describe('gate', () => {
    it('wide and fine both true: chatRoot gains desktop-shell, onModeChange fires once', () => {
      const h = makeShell()
      expect(h.chatRoot.classList.contains('desktop-shell')).toBe(true)
      expect(h.shell.active()).toBe(true)
      expect(h.onModeChange).toHaveBeenCalledTimes(1)
      expect(h.onModeChange).toHaveBeenCalledWith(true)
    })

    it('wide false: no class, no onModeChange', () => {
      const h = makeShell({ [WIDE]: false, [FINE]: true })
      expect(h.chatRoot.classList.contains('desktop-shell')).toBe(false)
      expect(h.shell.active()).toBe(false)
      expect(h.onModeChange).not.toHaveBeenCalled()
    })

    it('fine false: no class', () => {
      const h = makeShell({ [WIDE]: true, [FINE]: false })
      expect(h.chatRoot.classList.contains('desktop-shell')).toBe(false)
    })

    it('one query flip transitions once; same-value flips are idempotent', () => {
      const h = makeShell()
      h.mm.set(WIDE, true)
      expect(h.onModeChange).toHaveBeenCalledTimes(1)
      h.mm.set(WIDE, false)
      expect(h.onModeChange).toHaveBeenCalledTimes(2)
      expect(h.onModeChange).toHaveBeenLastCalledWith(false)
      expect(h.chatRoot.classList.contains('desktop-shell')).toBe(false)
      h.mm.set(WIDE, false)
      expect(h.onModeChange).toHaveBeenCalledTimes(2)
      h.mm.set(WIDE, true)
      expect(h.onModeChange).toHaveBeenCalledTimes(3)
      expect(h.onModeChange).toHaveBeenLastCalledWith(true)
      expect(h.chatRoot.classList.contains('desktop-shell')).toBe(true)
      // Either query alone can drop the gate — the pointer query too.
      h.mm.set(FINE, false)
      expect(h.chatRoot.classList.contains('desktop-shell')).toBe(false)
      h.mm.set(FINE, true)
      expect(h.chatRoot.classList.contains('desktop-shell')).toBe(true)
    })

    it('activation registers the main column as the popup boundary; the gate dropping clears it', () => {
      const h = makeShell()
      expect(placedLeft(h.mainEl)).toBe('528px')
      h.mm.set(WIDE, false)
      expect(placedLeft(h.mainEl)).toBe('')
      h.mm.set(WIDE, true)
      expect(placedLeft(h.mainEl)).toBe('528px')
    })

    it('wide false: no popup boundary', () => {
      const h = makeShell({ [WIDE]: false, [FINE]: true })
      expect(placedLeft(h.mainEl)).toBe('')
    })
  })

  describe('clampPaneWidth', () => {
    it('cap = shellW - navW - 480, so the three columns never exceed the viewport', () => {
      // 1200 - 288 - 480 = 432 with the nav expanded; 1200 - 52 - 480 = 668 on the rail.
      expect(clampPaneWidth(9999, 1200, 288)).toBe(432)
      expect(clampPaneWidth(9999, 1200, 52)).toBe(668)
      expect(clampPaneWidth(9999, 1024, 52)).toBe(492)
    })
    it('floors at 320 and passes an in-range width through untouched', () => {
      expect(clampPaneWidth(100, 1200, 52)).toBe(320)
      expect(clampPaneWidth(400, 1200, 288)).toBe(400)
    })
    it('the floor yields to the cap: a tight viewport shrinks the pane instead of overflowing', () => {
      // 800 - 52 - 480 = 268 and 768 - 52 - 480 = 236 are both under 320.
      expect(clampPaneWidth(9999, 800, 52)).toBe(268)
      expect(clampPaneWidth(100, 800, 52)).toBe(268)
      expect(clampPaneWidth(480, 768, 52)).toBe(236)
    })
    it('a viewport with no room left pins the pane at 0, never negative', () => {
      expect(clampPaneWidth(480, 700, 288)).toBe(0)
    })
  })

  describe('cold start', () => {
    it('no stored width: --pane-w is the 480px default', () => {
      restoreW = stubInnerWidth(2000)
      const h = makeShell()
      expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe('480px')
    })

    it('a stored 600px survives activation', () => {
      localStorage.setItem('gbot-pane-width', '600')
      restoreW = stubInnerWidth(2000)
      const h = makeShell()
      expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe('600px')
    })

    it('a stored 99999 clamps at activation against the expanded nav', () => {
      localStorage.setItem('gbot-pane-width', '99999')
      restoreW = stubInnerWidth(1200)
      const h = makeShell()
      expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe('432px')
    })
  })

  describe('structure', () => {
    it('pane root lives in the chat root and holds grip + body', () => {
      const h = makeShell()
      expect(h.paneRoot.parentElement).toBe(h.chatRoot)
      expect(h.paneRoot.className).toBe('pane')
      expect(h.paneBody.parentElement).toBe(h.paneRoot)
      const grip = h.paneRoot.querySelector('[data-pane-grip]') as HTMLElement
      expect(grip).not.toBeNull()
      // Class pins: the pane CSS (cursor, fill column) keys on these classes.
      expect(grip.className).toBe('pane-grip')
      expect(h.paneBody.className).toBe('pane-body')
    })
  })

  describe('hot path: dock and switch', () => {
    it('openSurface is a no-op while the gate is off', () => {
      const h = makeShell({ [WIDE]: false, [FINE]: true })
      h.shell.openSurface({ kind: 'settings' })
      expect(h.settingsPage.open).not.toHaveBeenCalled()
      expect(h.paneRoot.classList.contains('open')).toBe(false)
      expect(navFolded(h)).toBe(false)
    })

    it('dock plugin: openPlugin gets the pane body as host, onClosed undocks', () => {
      restoreW = stubInnerWidth(1200)
      const h = makeShell()
      expect(h.chatRoot.classList.contains('pane-open')).toBe(false)
      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      expect(h.openPlugin).toHaveBeenCalledTimes(1)
      const [card, o] = h.openPlugin.mock.calls[0]
      expect(card).toBe(CARD_A)
      expect(o.host).toBe(h.paneBody)
      expect(h.paneRoot.classList.contains('open')).toBe(true)
      expect(h.chatRoot.classList.contains('pane-open')).toBe(true)
      expect(h.paneBody.querySelector('.plugin-probe')).not.toBeNull()
      o.onClosed()
      expect(h.paneRoot.classList.contains('open')).toBe(false)
      expect(h.chatRoot.classList.contains('pane-open')).toBe(false)
    })

    it('switch plugin → vnc: old card dies, vnc root lands in the pane body', () => {
      restoreW = stubInnerWidth(1200)
      const h = makeShell()
      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      h.shell.openSurface({ kind: 'vnc', device: DEVICE })
      expect(h.closePlugin).toHaveBeenCalledTimes(1)
      expect(h.paneBody.querySelector('.plugin-probe')).toBeNull()
      expect(h.vncSheet.root.parentElement).toBe(h.paneBody)
      expect(h.vncSheet.open).toHaveBeenCalledWith(DEVICE)
    })

    it('switch vnc → artifact: vnc closes and reparents home; glTF name goes straight to the pane as a hosted open', () => {
      restoreW = stubInnerWidth(1200)
      const h = makeShell()
      h.shell.openSurface({ kind: 'vnc', device: DEVICE })
      h.shell.openSurface({ kind: 'artifact', name: 'model.glb' })
      expect(h.vncSheet.close).toHaveBeenCalledTimes(1)
      expect(h.vncSheet.root.parentElement).toBe(h.chatRoot)
      // hosted: the sheet swaps its phone handle for the pane bar itself.
      expect(h.artifactSheet.open).toHaveBeenCalledWith('model.glb', { hosted: true })
      expect(h.artifactSheet.root.parentElement).toBe(h.paneBody)
    })

    it('switch artifact → settings → plugin: hosted class toggles, roots reparent home', () => {
      restoreW = stubInnerWidth(1200)
      const h = makeShell()
      h.shell.openSurface({ kind: 'artifact', name: 'a.html' })
      h.shell.openSurface({ kind: 'settings' })
      expect(h.artifactSheet.close).toHaveBeenCalledTimes(1)
      expect(h.artifactSheet.root.parentElement).toBe(h.chatRoot)
      expect(h.settingsPage.root.parentElement).toBe(h.paneBody)
      expect(h.settingsPage.root.classList.contains('pane-hosted-page')).toBe(true)
      expect(h.settingsPage.open).toHaveBeenCalledTimes(1)
      h.shell.openSurface({ kind: 'plugin', card: CARD_B })
      expect(h.settingsPage.close).toHaveBeenCalledTimes(1)
      expect(h.settingsPage.root.classList.contains('pane-hosted-page')).toBe(false)
      expect(h.settingsPage.root.parentElement).toBe(h.chatRoot)
    })
  })

  describe('nav fold: user-driven, with a geometric fallback', () => {
    it('with room (1200) an open pane leaves the nav alone and the pane caps at 432', () => {
      restoreW = stubInnerWidth(1200)
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      expect(navFolded(h)).toBe(false)
      expect(paneW(h)).toBe(432)
      // A user fold sticks across surface switches.
      h.shell.toggleNav()
      expect(navFolded(h)).toBe(true)
      expect(paneW(h)).toBe(480)
      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      expect(navFolded(h)).toBe(true)
      expect(paneW(h)).toBe(480)
    })

    it('without room (1024: 1024-288-480 = 256 < 320) opening the pane folds the nav to the rail', () => {
      restoreW = stubInnerWidth(1024)
      const h = makeShell()
      expect(navFolded(h)).toBe(false)
      h.shell.openSurface({ kind: 'settings' })
      expect(navFolded(h)).toBe(true)
      // Rail cap 1024-52-480 = 492: the 480 default fits untouched.
      expect(paneW(h)).toBe(480)
    })

    it('after the auto fold a stored 600 caps at the rail room (492)', () => {
      localStorage.setItem('gbot-pane-width', '600')
      restoreW = stubInnerWidth(1024)
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      expect(navFolded(h)).toBe(true)
      expect(paneW(h)).toBe(492)
    })

    it('the fold boundary is 1088 = nav + chat + 320: fits there, folds one pixel below', () => {
      restoreW = stubInnerWidth(1088)
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      expect(navFolded(h)).toBe(false)
      expect(paneW(h)).toBe(320)
      // Same shell, one pixel narrower: the resize path must fold it.
      Object.defineProperty(window, 'innerWidth', { value: 1087, configurable: true, writable: true })
      window.dispatchEvent(new Event('resize'))
      expect(navFolded(h)).toBe(true)
      expect(paneW(h)).toBe(480)
    })

    it('closing the pane never touches the nav: user fold, a pinned expand and plain expanded all stay as they are', () => {
      restoreW = stubInnerWidth(1200)
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      h.shell.close()
      expect(navFolded(h)).toBe(false)
      h.shell.toggleNav()
      h.shell.openSurface({ kind: 'settings' })
      h.shell.close()
      expect(navFolded(h)).toBe(true)
      Object.defineProperty(window, 'innerWidth', { value: 1024, configurable: true, writable: true })
      h.shell.toggleNav()
      h.shell.openSurface({ kind: 'settings' })
      // Expanded by hand at a width that cannot hold it, so the fallback
      // stands down and close() starts from the expanded state.
      expect(navFolded(h)).toBe(false)
      h.shell.close()
      expect(navFolded(h)).toBe(false)
    })

    it('toggleNav: expanded → rail → expanded; the preferred width survives the round trip', () => {
      restoreW = stubInnerWidth(1200)
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      expect(paneW(h)).toBe(432)
      h.shell.toggleNav()
      expect(navFolded(h)).toBe(true)
      expect(paneW(h)).toBe(480)
      h.shell.toggleNav()
      expect(navFolded(h)).toBe(false)
      expect(paneW(h)).toBe(432)
      // The toggle is independent of the pane: it works while closed too.
      h.shell.close()
      h.shell.toggleNav()
      expect(navFolded(h)).toBe(true)
    })

    it('toggleNav is a no-op while the gate is off: no fold class, no width write', () => {
      const h = makeShell({ [WIDE]: false, [FINE]: true })
      h.shell.toggleNav()
      expect(navFolded(h)).toBe(false)
      expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe('')
    })

    it('a manual re-expand in a tight viewport is allowed: the pane clamps to the room left', () => {
      // (viewport, expected pane) with the nav expanded: 1024 → 256, 800 → 32,
      // 768 → 0. Each case also pins the invariant nav + pane + 480 ≤ viewport.
      const cases: Array<[number, number]> = [
        [1024, 256],
        [800, 32],
        [768, 0],
      ]
      for (const [vw, expected] of cases) {
        document.body.innerHTML = ''
        restoreW = stubInnerWidth(vw)
        const h = makeShell()
        h.shell.openSurface({ kind: 'settings' })
        expect(navFolded(h)).toBe(true)
        h.shell.toggleNav()
        expect(navFolded(h)).toBe(false)
        expect(paneW(h)).toBe(expected)
        expect(288 + paneW(h) + 480).toBeLessThanOrEqual(vw)
        // Folding back restores the rail room, and the preferred width with it.
        h.shell.toggleNav()
        expect(paneW(h)).toBe(Math.min(480, vw - 52 - 480))
      }
    })

    it('resize folds an expanded nav once it stops fitting and re-clamps the pane', () => {
      restoreW = stubInnerWidth(2000)
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      expect(navFolded(h)).toBe(false)
      expect(paneW(h)).toBe(480)
      Object.defineProperty(window, 'innerWidth', { value: 1200, configurable: true, writable: true })
      window.dispatchEvent(new Event('resize'))
      // 1200 still fits an expanded nav: only the pane re-clamps (cap 432).
      expect(navFolded(h)).toBe(false)
      expect(paneW(h)).toBe(432)
      Object.defineProperty(window, 'innerWidth', { value: 1024, configurable: true, writable: true })
      window.dispatchEvent(new Event('resize'))
      expect(navFolded(h)).toBe(true)
      expect(paneW(h)).toBe(480)
      // A manual re-expand after that fold outranks the fallback from here on.
      h.shell.toggleNav()
      expect(navFolded(h)).toBe(false)
      expect(paneW(h)).toBe(256)
      // So a later resize re-clamps the pane (1000 - 288 - 480 = 232) and
      // leaves the nav alone.
      Object.defineProperty(window, 'innerWidth', { value: 1000, configurable: true, writable: true })
      window.dispatchEvent(new Event('resize'))
      expect(navFolded(h)).toBe(false)
      expect(paneW(h)).toBe(232)
    })

    it('a manual expand outlasts a pane close and reopen: the fallback stands down', () => {
      restoreW = stubInnerWidth(1024)
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      expect(navFolded(h)).toBe(true)
      h.shell.toggleNav()
      expect(navFolded(h)).toBe(false)
      h.shell.close()
      h.shell.openSurface({ kind: 'settings' })
      expect(navFolded(h)).toBe(false)
      expect(paneW(h)).toBe(256)
    })

    it('a breakpoint round trip resets the fold and the pin: the mobile overlay has no rail form', () => {
      restoreW = stubInnerWidth(1200)
      const h = makeShell()
      h.shell.toggleNav()
      expect(navFolded(h)).toBe(true)
      h.mm.set(WIDE, false)
      expect(navFolded(h)).toBe(false)
      h.mm.set(WIDE, true)
      expect(navFolded(h)).toBe(false)
      // The pin goes with it: a hand expansion at a width that cannot hold
      // the nav would otherwise ride back onto the desktop as a nav the
      // fallback can never fold again.
      Object.defineProperty(window, 'innerWidth', { value: 1024, configurable: true, writable: true })
      h.shell.openSurface({ kind: 'settings' })
      expect(navFolded(h)).toBe(true)
      h.shell.toggleNav()
      expect(navFolded(h)).toBe(false)
      h.mm.set(WIDE, false)
      h.mm.set(WIDE, true)
      h.shell.openSurface({ kind: 'settings' })
      expect(navFolded(h)).toBe(true)
    })
  })

  describe('teardown order', () => {
    it('artifact close runs while the sheet is still inside the pane body', () => {
      const h = makeShell()
      h.shell.openSurface({ kind: 'artifact', name: 'a.html' })
      h.shell.close()
      expect(h.closeParents).toEqual([h.paneBody])
    })
  })

  describe('re-entrancy guards', () => {
    it('the dying card onClosed during a switch does not close the pane', () => {
      const h = makeShell()
      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      // Mirrors openPluginCard's first-line closePluginCard: the swap fires
      // the previous card's onClosed mid-switch, before B mounts.
      h.openPlugin.mockImplementation(
        (card: PluginCard, o: { host: HTMLElement; onClosed: () => void }) => {
          o.onClosed()
          const p = document.createElement('div')
          p.className = 'plugin-probe'
          o.host.appendChild(p)
        },
      )
      h.shell.openSurface({ kind: 'plugin', card: CARD_B })
      expect(h.paneRoot.classList.contains('open')).toBe(true)
      expect(h.shell.current()).toEqual({ kind: 'plugin', card: CARD_B })
      expect(h.closePlugin).toHaveBeenCalledTimes(1)
    })

    it('hostedSelfClosed on a plugin face closes the pane; a second close() is inert', () => {
      const h = makeShell()
      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      h.shell.hostedSelfClosed()
      expect(h.paneRoot.classList.contains('open')).toBe(false)
      expect(h.shell.current()).toBeNull()
      expect(h.closePlugin).toHaveBeenCalledTimes(1)
      h.shell.close()
      expect(h.closePlugin).toHaveBeenCalledTimes(1)
    })

    it('hostedSelfClosed on a settings face: close once, class off, root home', () => {
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      h.shell.hostedSelfClosed()
      expect(h.paneRoot.classList.contains('open')).toBe(false)
      expect(h.settingsPage.close).toHaveBeenCalledTimes(1)
      expect(h.settingsPage.root.classList.contains('pane-hosted-page')).toBe(false)
      expect(h.settingsPage.root.parentElement).toBe(h.chatRoot)
    })

    it('self-close re-arms after a close: a second surface self-closes too', () => {
      // The close() finally must reset `closing` — a stuck flag would block
      // every later self-close while leaving openSurface (own flag) intact.
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      h.shell.hostedSelfClosed()
      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      h.shell.hostedSelfClosed()
      expect(h.paneRoot.classList.contains('open')).toBe(false)
      expect(h.closePlugin).toHaveBeenCalledTimes(1)
    })
  })

  describe('toggle: re-requesting the open surface closes the pane', () => {
    const paneClosed = (h: ReturnType<typeof makeShell>) => {
      expect(h.paneRoot.classList.contains('open')).toBe(false)
      expect(h.chatRoot.classList.contains('pane-open')).toBe(false)
      expect(h.shell.current()).toBeNull()
    }
    const paneOpen = (h: ReturnType<typeof makeShell>) => {
      expect(h.paneRoot.classList.contains('open')).toBe(true)
      expect(h.chatRoot.classList.contains('pane-open')).toBe(true)
    }

    it('plugin: re-requesting the docked card closes the pane through closePlugin exactly once', () => {
      const h = makeShell()
      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      paneClosed(h)
      expect(h.closePlugin).toHaveBeenCalledTimes(1)
      expect(h.paneBody.querySelector('.plugin-probe')).toBeNull()
    })

    it('plugin: a different card while one is docked switches, it does not toggle', () => {
      const h = makeShell()
      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      h.shell.openSurface({ kind: 'plugin', card: CARD_B })
      paneOpen(h)
      expect(h.shell.current()).toEqual({ kind: 'plugin', card: CARD_B })
      expect(h.closePlugin).toHaveBeenCalledTimes(1)
      expect(h.openPlugin).toHaveBeenCalledTimes(2)
      expect(h.paneBody.querySelector('.plugin-probe')?.textContent).toBe('browser')
    })

    it('vnc: the same device toggles closed (root home, closed once); another device switches', () => {
      const h = makeShell()
      h.shell.openSurface({ kind: 'vnc', device: DEVICE })
      h.shell.openSurface({ kind: 'vnc', device: DEVICE })
      paneClosed(h)
      expect(h.vncSheet.close).toHaveBeenCalledTimes(1)
      expect(h.vncSheet.root.parentElement).toBe(h.chatRoot)

      h.shell.openSurface({ kind: 'vnc', device: DEVICE })
      h.shell.openSurface({ kind: 'vnc', device: DEVICE_B })
      paneOpen(h)
      expect(h.shell.current()).toEqual({ kind: 'vnc', device: DEVICE_B })
      expect(h.vncSheet.open).toHaveBeenLastCalledWith(DEVICE_B)
      expect(h.vncSheet.root.parentElement).toBe(h.paneBody)
      expect(h.vncSheet.close).toHaveBeenCalledTimes(2)
    })

    it('artifact: the same name toggles closed (root home, closed once); another name switches', () => {
      const h = makeShell()
      h.shell.openSurface({ kind: 'artifact', name: 'report.pdf' })
      h.shell.openSurface({ kind: 'artifact', name: 'report.pdf' })
      paneClosed(h)
      expect(h.artifactSheet.close).toHaveBeenCalledTimes(1)
      expect(h.artifactSheet.root.parentElement).toBe(h.chatRoot)

      h.shell.openSurface({ kind: 'artifact', name: 'report.pdf' })
      h.shell.openSurface({ kind: 'artifact', name: 'a.html' })
      paneOpen(h)
      expect(h.shell.current()).toEqual({ kind: 'artifact', name: 'a.html' })
      expect(h.artifactSheet.open).toHaveBeenLastCalledWith('a.html', { hosted: true })
      expect(h.artifactSheet.close).toHaveBeenCalledTimes(2)
    })

    it('settings: the gear on an open settings pane closes it (kind alone is the identity)', () => {
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      h.shell.openSurface({ kind: 'settings' })
      paneClosed(h)
      expect(h.settingsPage.close).toHaveBeenCalledTimes(1)
      expect(h.settingsPage.open).toHaveBeenCalledTimes(1)
      expect(h.settingsPage.root.classList.contains('pane-hosted-page')).toBe(false)
      expect(h.settingsPage.root.parentElement).toBe(h.chatRoot)
    })

    it('a toggle-close leaves no stuck flag: reopen, self-close, reopen, close all work after it', () => {
      const h = makeShell()
      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      paneClosed(h)

      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      paneOpen(h)
      expect(h.openPlugin).toHaveBeenCalledTimes(2)
      h.shell.hostedSelfClosed()
      paneClosed(h)
      expect(h.closePlugin).toHaveBeenCalledTimes(2)

      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      h.shell.close()
      paneClosed(h)
      expect(h.closePlugin).toHaveBeenCalledTimes(3)
    })

    it('a same-surface request from inside the switch is not a toggle (the switching guard)', () => {
      const h = makeShell()
      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      // By the time the module's open runs, `current` already IS the new card;
      // a nested request for it from inside openPlugin must fall through to
      // the open, not close the pane out from under the switch.
      let nested = false
      h.openPlugin.mockImplementation(
        (card: PluginCard, o: { host: HTMLElement; onClosed: () => void }) => {
          if (!nested) {
            nested = true
            h.shell.openSurface({ kind: 'plugin', card })
          }
          o.host.appendChild(document.createElement('div'))
        },
      )
      h.shell.openSurface({ kind: 'plugin', card: CARD_B })
      paneOpen(h)
      expect(h.shell.current()).toEqual({ kind: 'plugin', card: CARD_B })
    })

    it('a same-surface request from inside the close is inert (the closing guard): no re-open, one teardown', () => {
      const h = makeShell()
      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      // closePlugin runs the card's onClosed mid-teardown; a re-request for
      // the same card from that moment rides the close — it must die there,
      // or it would re-open a card the rest of close() is about to orphan
      // (current nulled, pane class dropped).
      const realClose = h.closePlugin.getMockImplementation()!
      let nested = false
      h.closePlugin.mockImplementation(() => {
        realClose()
        if (!nested) {
          nested = true
          h.shell.openSurface({ kind: 'plugin', card: CARD_A })
        }
      })
      h.shell.close()
      paneClosed(h)
      expect(h.closePlugin).toHaveBeenCalledTimes(1)
      expect(h.openPlugin).toHaveBeenCalledTimes(1)
      expect(h.paneBody.querySelector('.plugin-probe')).toBeNull()
    })
  })

  describe('docked row highlight', () => {
    it('rows gain docked per current and clear on close or mismatch', () => {
      const h = makeShell()
      const pluginRow = document.createElement('div')
      pluginRow.setAttribute('data-plugin-row', 'terminal')
      const otherPluginRow = document.createElement('div')
      otherPluginRow.setAttribute('data-plugin-row', 'browser')
      const deviceRow = document.createElement('div')
      deviceRow.setAttribute('data-device-row', 'e5')
      const gameRow = document.createElement('div')
      gameRow.setAttribute('data-game-row', 'chess')
      h.chatRoot.append(pluginRow, otherPluginRow, deviceRow, gameRow)

      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      expect(pluginRow.classList.contains('docked')).toBe(true)
      // Same-kind rows that do not match the current card stay plain.
      expect(otherPluginRow.classList.contains('docked')).toBe(false)
      expect(deviceRow.classList.contains('docked')).toBe(false)

      h.shell.openSurface({ kind: 'vnc', device: DEVICE })
      expect(pluginRow.classList.contains('docked')).toBe(false)
      expect(deviceRow.classList.contains('docked')).toBe(true)

      h.shell.openSurface({ kind: 'artifact', name: 'chess' })
      expect(deviceRow.classList.contains('docked')).toBe(false)
      expect(gameRow.classList.contains('docked')).toBe(true)

      h.shell.openSurface({ kind: 'settings' })
      expect(gameRow.classList.contains('docked')).toBe(false)

      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      expect(pluginRow.classList.contains('docked')).toBe(true)
      h.shell.close()
      expect(pluginRow.classList.contains('docked')).toBe(false)
    })

    it('artifact rows dock on their own name and undock on a sibling, another kind, or close', () => {
      const h = makeShell()
      const artifactRow = document.createElement('div')
      artifactRow.setAttribute('data-artifact-row', 'report.pdf')
      const otherArtifactRow = document.createElement('div')
      otherArtifactRow.setAttribute('data-artifact-row', 'a.html')
      const pluginRow = document.createElement('div')
      pluginRow.setAttribute('data-plugin-row', 'terminal')
      h.chatRoot.append(artifactRow, otherArtifactRow, pluginRow)

      h.shell.openSurface({ kind: 'artifact', name: 'report.pdf' })
      expect(artifactRow.classList.contains('docked')).toBe(true)
      expect(otherArtifactRow.classList.contains('docked')).toBe(false)
      expect(pluginRow.classList.contains('docked')).toBe(false)

      h.shell.openSurface({ kind: 'artifact', name: 'a.html' })
      expect(artifactRow.classList.contains('docked')).toBe(false)
      expect(otherArtifactRow.classList.contains('docked')).toBe(true)

      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      expect(otherArtifactRow.classList.contains('docked')).toBe(false)
      expect(pluginRow.classList.contains('docked')).toBe(true)

      h.shell.openSurface({ kind: 'artifact', name: 'report.pdf' })
      expect(artifactRow.classList.contains('docked')).toBe(true)
      h.shell.close()
      expect(artifactRow.classList.contains('docked')).toBe(false)
    })

    it('gate off: openSurface, self-close, close and syncRows all leave every row plain', () => {
      const h = makeShell({ [WIDE]: false, [FINE]: true })
      const artifactRow = document.createElement('div')
      artifactRow.setAttribute('data-artifact-row', 'report.pdf')
      const gameRow = document.createElement('div')
      gameRow.setAttribute('data-game-row', 'chess')
      h.chatRoot.append(artifactRow, gameRow)
      h.shell.openSurface({ kind: 'artifact', name: 'report.pdf' })
      h.shell.hostedSelfClosed()
      h.shell.close()
      h.shell.syncRows()
      expect(artifactRow.classList.contains('docked')).toBe(false)
      expect(gameRow.classList.contains('docked')).toBe(false)
      expect(h.shell.current()).toBeNull()
    })

    it('syncRows re-marks a rebuilt row for the open surface and strips a stale mark with no surface', () => {
      const h = makeShell()
      const pluginRow = document.createElement('div')
      pluginRow.setAttribute('data-plugin-row', 'terminal')
      const otherPluginRow = document.createElement('div')
      otherPluginRow.setAttribute('data-plugin-row', 'browser')
      h.chatRoot.append(pluginRow, otherPluginRow)
      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      expect(pluginRow.classList.contains('docked')).toBe(true)
      // A list rebuild swaps the row element for a fresh one with no bar.
      const rebuilt = document.createElement('div')
      rebuilt.setAttribute('data-plugin-row', 'terminal')
      pluginRow.replaceWith(rebuilt)
      expect(rebuilt.classList.contains('docked')).toBe(false)
      h.shell.syncRows()
      expect(rebuilt.classList.contains('docked')).toBe(true)
      expect(otherPluginRow.classList.contains('docked')).toBe(false)

      // Another rebuild landing after the pane closed carries no bar to
      // strip — but a stale one (rebuilt while open, pane closed since)
      // must go.
      h.shell.close()
      const stale = document.createElement('div')
      stale.setAttribute('data-plugin-row', 'browser')
      stale.classList.add('docked')
      otherPluginRow.replaceWith(stale)
      h.shell.syncRows()
      expect(stale.classList.contains('docked')).toBe(false)
      expect(rebuilt.classList.contains('docked')).toBe(false)
    })
  })

  describe('breakpoint migration (recovery)', () => {
    it('vnc face: reparent home, session survives, classes all dropped; re-entry restores desktop', () => {
      const h = makeShell()
      h.shell.openSurface({ kind: 'vnc', device: DEVICE })
      h.mm.set(WIDE, false)
      expect(h.chatRoot.classList.contains('desktop-shell')).toBe(false)
      expect(h.chatRoot.classList.contains('pane-open')).toBe(false)
      expect(h.paneRoot.classList.contains('open')).toBe(false)
      expect(h.vncSheet.root.parentElement).toBe(h.chatRoot)
      expect(h.vncSheet.close).not.toHaveBeenCalled()
      h.mm.set(WIDE, true)
      expect(h.onModeChange).toHaveBeenCalledTimes(3)
      expect(h.onModeChange).toHaveBeenLastCalledWith(true)
      expect(h.paneRoot.classList.contains('open')).toBe(false)
      expect(h.vncSheet.root.parentElement).toBe(h.chatRoot)
      // The deactivate finally must reset `closing` — a stuck flag would
      // block every self-close after a breakpoint round-trip.
      h.shell.openSurface({ kind: 'settings' })
      h.shell.hostedSelfClosed()
      expect(h.paneRoot.classList.contains('open')).toBe(false)
    })

    it('plugin face: closePlugin exactly once, probe gone, row highlight cleared', () => {
      const h = makeShell()
      const row = document.createElement('div')
      row.setAttribute('data-plugin-row', 'terminal')
      h.chatRoot.appendChild(row)
      h.shell.openSurface({ kind: 'plugin', card: CARD_A })
      expect(row.classList.contains('docked')).toBe(true)
      h.mm.set(WIDE, false)
      expect(h.closePlugin).toHaveBeenCalledTimes(1)
      expect(h.paneBody.querySelector('.plugin-probe')).toBeNull()
      expect(row.classList.contains('docked')).toBe(false)
    })

    it('artifact face: close exactly once, root home', () => {
      const h = makeShell()
      h.shell.openSurface({ kind: 'artifact', name: 'a.html' })
      h.mm.set(WIDE, false)
      expect(h.artifactSheet.close).toHaveBeenCalledTimes(1)
      expect(h.artifactSheet.root.parentElement).toBe(h.chatRoot)
    })

    it('settings face: close exactly once, hosted class off, root home', () => {
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      h.mm.set(WIDE, false)
      expect(h.settingsPage.close).toHaveBeenCalledTimes(1)
      expect(h.settingsPage.root.classList.contains('pane-hosted-page')).toBe(false)
      expect(h.settingsPage.root.parentElement).toBe(h.chatRoot)
    })
  })

  describe('grip drag', () => {
    it('width follows the pointer and persists only on release', () => {
      restoreW = stubInnerWidth(2000)
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      const grip = h.paneRoot.querySelector('[data-pane-grip]') as HTMLElement
      const down = new PointerEvent('pointerdown', { clientX: 800, bubbles: true, cancelable: true })
      grip.dispatchEvent(down)
      // pointerdown is default-prevented: without it a drag selects text.
      expect(down.defaultPrevented).toBe(true)
      grip.dispatchEvent(new PointerEvent('pointermove', { clientX: 600, bubbles: true, cancelable: true }))
      expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe('680px')
      expect(localStorage.getItem('gbot-pane-width')).toBeNull()
      grip.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, cancelable: true }))
      expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe('680px')
      expect(localStorage.getItem('gbot-pane-width')).toBe('680')
      // The release must retire the drag state: a stray move afterwards
      // cannot keep dragging from the stale anchor.
      grip.dispatchEvent(new PointerEvent('pointermove', { clientX: 400, bubbles: true, cancelable: true }))
      expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe('680px')
      expect(localStorage.getItem('gbot-pane-width')).toBe('680')
    })

    it('stray moves and ups without a pointerdown never touch width or storage', () => {
      restoreW = stubInnerWidth(2000)
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      const grip = h.paneRoot.querySelector('[data-pane-grip]') as HTMLElement
      grip.dispatchEvent(new PointerEvent('pointermove', { clientX: 600, bubbles: true, cancelable: true }))
      grip.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, cancelable: true }))
      // A second stray move also stays inert (the up must have left the
      // drag state off, not just skipped the persist).
      grip.dispatchEvent(new PointerEvent('pointermove', { clientX: 100, bubbles: true, cancelable: true }))
      expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe('480px')
      expect(localStorage.getItem('gbot-pane-width')).toBeNull()
    })

    it('a drag cut by the gate closing ends there: the late pointerup persists nothing and the grip class drops', () => {
      restoreW = stubInnerWidth(2000)
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      const grip = h.paneRoot.querySelector('[data-pane-grip]') as HTMLElement
      grip.dispatchEvent(new PointerEvent('pointerdown', { clientX: 800, bubbles: true, cancelable: true }))
      grip.dispatchEvent(new PointerEvent('pointermove', { clientX: 600, bubbles: true, cancelable: true }))
      expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe('680px')
      // The window narrows past the breakpoint mid-drag: the resize path
      // folds the nav (800 - 288 - 480 = 32 < 320) and re-clamps the live
      // width against the rail room (800 - 52 - 480 = 268, under the 320
      // floor — the floor yields), then the gate hides the pane. The pointer
      // is still down, so the release arrives on a pane that no longer exists.
      Object.defineProperty(window, 'innerWidth', { value: 800, configurable: true, writable: true })
      window.dispatchEvent(new Event('resize'))
      expect(navFolded(h)).toBe(true)
      expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe('268px')
      h.mm.set(WIDE, false)
      expect(grip.classList.contains('on')).toBe(false)
      grip.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, cancelable: true }))
      expect(localStorage.getItem('gbot-pane-width')).toBeNull()
    })

    it('a drag with no room past the floor moves nothing: the preferred width survives in memory and storage', () => {
      // (viewport, pane) on the rail: 800 → 268, and 852 → 320 where the cap
      // and the floor coincide. In both every dx clamps to the same number,
      // so the pane cannot follow the pointer at all.
      for (const [vw, shown] of [
        [800, 268],
        [852, 320],
      ] as Array<[number, number]>) {
        document.body.innerHTML = ''
        localStorage.setItem('gbot-pane-width', '600')
        restoreW = stubInnerWidth(vw)
        const h = makeShell()
        h.shell.openSurface({ kind: 'settings' })
        expect(navFolded(h)).toBe(true)
        expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe(`${shown}px`)
        const grip = h.paneRoot.querySelector('[data-pane-grip]') as HTMLElement
        grip.dispatchEvent(new PointerEvent('pointerdown', { clientX: 800, bubbles: true, cancelable: true }))
        grip.dispatchEvent(new PointerEvent('pointermove', { clientX: 400, bubbles: true, cancelable: true }))
        grip.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, cancelable: true }))
        expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe(`${shown}px`)
        expect(localStorage.getItem('gbot-pane-width')).toBe('600')
        // Room comes back: the preferred width shows, not the cap the drag
        // scraped against.
        Object.defineProperty(window, 'innerWidth', { value: 2000, configurable: true, writable: true })
        window.dispatchEvent(new Event('resize'))
        expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe('600px')
      }
    })
  })

  describe('resize clamp', () => {
    it('an open pane re-clamps on window resize without persisting', () => {
      restoreW = stubInnerWidth(2000)
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      const grip = h.paneRoot.querySelector('[data-pane-grip]') as HTMLElement
      grip.dispatchEvent(new PointerEvent('pointerdown', { clientX: 800, bubbles: true, cancelable: true }))
      grip.dispatchEvent(new PointerEvent('pointermove', { clientX: 600, bubbles: true, cancelable: true }))
      grip.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, cancelable: true }))
      expect(localStorage.getItem('gbot-pane-width')).toBe('680')
      Object.defineProperty(window, 'innerWidth', {
        value: 1200,
        configurable: true,
        writable: true,
      })
      window.dispatchEvent(new Event('resize'))
      // Expanded nav still fits at 1200: the pane caps at 1200 - 288 - 480.
      expect(navFolded(h)).toBe(false)
      expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe('432px')
      expect(localStorage.getItem('gbot-pane-width')).toBe('680')
    })

    it('a closed pane does not re-clamp on resize (guard: enabled AND current)', () => {
      restoreW = stubInnerWidth(2000)
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      const grip = h.paneRoot.querySelector('[data-pane-grip]') as HTMLElement
      grip.dispatchEvent(new PointerEvent('pointerdown', { clientX: 800, bubbles: true, cancelable: true }))
      grip.dispatchEvent(new PointerEvent('pointermove', { clientX: 600, bubbles: true, cancelable: true }))
      grip.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, cancelable: true }))
      h.shell.close()
      Object.defineProperty(window, 'innerWidth', {
        value: 1200,
        configurable: true,
        writable: true,
      })
      window.dispatchEvent(new Event('resize'))
      // Pane closed → no re-clamp: the stored width survives to the next open.
      expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe('680px')
    })
  })

  describe('destroy', () => {
    it('gate flips and resize no longer act after destroy', () => {
      restoreW = stubInnerWidth(2000)
      const h = makeShell()
      h.shell.openSurface({ kind: 'settings' })
      const grip = h.paneRoot.querySelector('[data-pane-grip]') as HTMLElement
      grip.dispatchEvent(new PointerEvent('pointerdown', { clientX: 800, bubbles: true, cancelable: true }))
      grip.dispatchEvent(new PointerEvent('pointermove', { clientX: 600, bubbles: true, cancelable: true }))
      grip.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, cancelable: true }))
      h.shell.destroy()
      h.mm.set(WIDE, false)
      expect(h.chatRoot.classList.contains('desktop-shell')).toBe(true)
      h.mm.set(FINE, false)
      expect(h.chatRoot.classList.contains('desktop-shell')).toBe(true)
      Object.defineProperty(window, 'innerWidth', {
        value: 1200,
        configurable: true,
        writable: true,
      })
      window.dispatchEvent(new Event('resize'))
      expect(h.paneRoot.style.getPropertyValue('--pane-w')).toBe('680px')
    })

    it('an active shell drops the popup boundary on destroy', () => {
      const h = makeShell()
      expect(placedLeft(h.mainEl)).toBe('528px')
      h.shell.destroy()
      expect(placedLeft(h.mainEl)).toBe('')
    })
  })
})

// Full undock chain with the real card host: shell → openPluginCard → the
// sheet's DOM → the card's own top-left ‹ → onClosed → hostedSelfClosed.
// The fakes above stub openPluginCard; this path is where that stub could
// hide a broken card-shell contract.
describe('desktop_shell hosts a real plugin card', () => {
  let restoreW: (() => void) | null = null

  beforeEach(() => {
    localStorage.removeItem('gbot-pane-width')
    closePluginCard()
  })
  afterEach(() => {
    closePluginCard()
    restoreW?.()
    restoreW = null
    vi.unstubAllGlobals()
    localStorage.removeItem('gbot-pane-width')
    document.body.innerHTML = ''
    setPopupBoundary(null)
  })

  it('docking a plugin docks its row, and the card\u2019s top-left ‹ undocks the pane', async () => {
    stubMatchMedia({ [WIDE]: true, [FINE]: true })
    restoreW = stubInnerWidth(2000)
    const chatRoot = document.createElement('div')
    document.body.appendChild(chatRoot)
    const mainEl = document.createElement('div')
    mainEl.setAttribute('data-main', '')
    chatRoot.appendChild(mainEl)
    const row = document.createElement('div')
    row.setAttribute('data-plugin-row', CARD_A.name)
    chatRoot.appendChild(row)

    const shell = createDesktopShell({
      chatRoot,
      mainEl,
      vncSheet: { root: document.createElement('div'), open: () => {}, close: () => {} },
      artifactSheet: { root: document.createElement('div'), open: () => {}, close: () => {} },
      settingsPage: { root: document.createElement('div'), open: () => {}, close: () => {} },
      openPlugin: (card, o) => {
        void openPluginCard(card, { ...o, loader: async () => ({ mount: () => undefined }) })
      },
      closePlugin: closePluginCard,
    })
    shell.openSurface({ kind: 'plugin', card: CARD_A })
    await Promise.resolve()
    const paneBody = shell.paneRoot.querySelector('[data-pane-body]') as HTMLElement
    expect(shell.paneRoot.classList.contains('open')).toBe(true)
    expect(row.classList.contains('docked')).toBe(true)
    const sheet = paneBody.querySelector('.vnc-sheet') as HTMLElement
    expect(sheet).not.toBeNull()

    ;(sheet.querySelector('[data-plugin-back]') as HTMLElement).click()
    expect(shell.paneRoot.classList.contains('open')).toBe(false)
    expect(row.classList.contains('docked')).toBe(false)
    expect(paneBody.querySelector('.vnc-sheet')).toBeNull()
  })
})
