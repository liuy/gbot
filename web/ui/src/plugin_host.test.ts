import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { openPluginCard, closePluginCard, fetchPluginList, recordedUiHash, refreshPluginCard, pluginUiUpdates } from './plugin_host'
import { renderIcon } from './icons'
import type { Channel } from './transport'

const fakeChannel: Channel = {
  name: 'browser',
  opened: true,
  send: () => {},
  setOnMessage: () => {},
  setOnClose: () => {},
  close: () => {},
}

// jsdom ships neither the Fullscreen API nor navigator.keyboard: a test
// defines what it needs and restores the saved descriptor in its finally,
// so a stub cannot leak into later tests.
function stubProperty(target: object, name: PropertyKey, value: unknown): () => void {
  const saved = Object.getOwnPropertyDescriptor(target, name)
  Object.defineProperty(target, name, { value, configurable: true, writable: true })
  return () => {
    if (saved) Object.defineProperty(target, name, saved)
    else delete (target as Record<PropertyKey, unknown>)[name]
  }
}

describe('plugin host', () => {
  beforeEach(() => {
    closePluginCard()
    document.body.innerHTML = ''
  })
  afterEach(() => {
    closePluginCard()
    vi.unstubAllGlobals()
  })

  it('fetchPluginList decodes the daemon payload', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: true,
        status: 200,
        json: async () => [{ name: 'browser', ui: '/plugins/browser/ui', running: true }],
      })),
    )
    const cards = await fetchPluginList()
    expect(cards).toEqual([{ name: 'browser', ui: '/plugins/browser/ui', running: true }])
  })

  it('fetchPluginList rejects on non-2xx', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({ ok: false, status: 500, json: async () => [] })),
    )
    await expect(fetchPluginList()).rejects.toThrow('plugin list 500')
  })

  it('openPluginCard mounts the UI module with openChannel and close ctx', async () => {
    const mount = vi.fn((_c: HTMLElement, _ctx: unknown) => () => {})
    const card = { name: 'browser', ui: '/plugins/browser/ui', running: true }
    await openPluginCard(card, { loader: async () => ({ mount }) })
    expect(mount).toHaveBeenCalledTimes(1)
    const [container, ctx] = mount.mock.calls[0]
    expect(container.tagName).toBe('DIV')
    expect(typeof ctx.openChannel).toBe('function')
    expect(typeof ctx.close).toBe('function')
    const sheet = document.querySelector('.vnc-sheet')
    expect(sheet).not.toBeNull()
    const body = document.querySelector('.plugin-card-body')
    expect(body).not.toBeNull()
    // The body is bare and transparent (no vnc-screen bezel, no background
    // of its own): the sheet's themed surface shows through.
    expect(body!.className).toBe('flex-1 min-h-0 relative overflow-hidden plugin-card-body')
    expect(body!.className.split(' ').some((c) => c.startsWith('bg-'))).toBe(false)
    expect(document.querySelector('.vnc-screen')).toBeNull()
    // Title row carries the plugin name.
    expect(sheet!.textContent).toContain('browser')
  })

  it('ctx.headerSlot hands one stable element leading the bar', async () => {
    let slotA: HTMLElement | null = null
    let slotB: HTMLElement | null = null
    const card = { name: 'browser', ui: '/x.js', running: true }
    await openPluginCard(card, {
      loader: async () => ({
        mount: (_c, ctx) => {
          slotA = ctx.headerSlot()
          slotB = ctx.headerSlot()
        },
      }),
    })
    expect(slotA).not.toBeNull()
    expect(slotB).toBe(slotA)
    const sheet = document.querySelector('.vnc-sheet') as HTMLElement
    const bar = sheet.querySelector('[data-plugin-bar]') as HTMLElement
    expect(bar).not.toBeNull()
    // Value pin, not just presence: the attribute is the tests' structural
    // anchor for the bar.
    expect(bar.getAttribute('data-plugin-bar')).toBe('')
    // Fixed 44px row (h-11) matching the chat header; no vertical padding.
    expect(bar.className).toBe('flex items-center gap-[7px] px-3.5 h-11 text-[11px] text-t2')
    // Child order exactly back · title · dot · slot; the close is a top-left
    // ‹ (左上=关闭自己), so no ✕ glyph exists anywhere in the bar.
    expect(Array.from(bar.children)).toHaveLength(4)
    const [back, title, dot, slotEl] = Array.from(bar.children) as HTMLElement[]
    expect(back.getAttribute('data-plugin-back')).toBe('')
    expect(back.className).toBe('text-t2 cursor-pointer select-none -ml-1.5 flex items-center')
    // Full-SVG pin: the icon name and its 16px size both matter (a default
    // 24px chevron would blow the 44px bar's optical balance).
    expect(back.querySelector('svg')?.outerHTML).toBe(
      renderIcon('chevron-left', { size: 16 }).outerHTML,
    )
    // The title is the raw plugin id (browser, apps): capitalized in CSS
    // only, so the DOM text stays the identifier.
    expect(title.textContent).toBe('browser')
    expect(title.className).toBe('min-w-0 truncate text-[13px] font-semibold text-t1 capitalize')
    expect(dot.className).toBe('h-[4px] w-[4px] shrink-0 rounded-full bg-t3')
    // The slot fills the bar after the dot (flex-1, min-w-0 so a module may
    // scroll inside it) with a bare flex+items-center default so a plain
    // append lines up with the title; the module may override its interior
    // layout.
    expect(slotEl).toBe(slotA)
    expect(slotA!.className).toBe('flex items-center flex-1 min-w-0')
    expect(bar.textContent).not.toContain('✕')
  })

  it('clicking the top-left back closes the phone card: the veil leaves document.body', async () => {
    await openPluginCard({ name: 'browser', ui: '/x.js', running: true }, {
      loader: async () => ({ mount: () => {} }),
    })
    const veil = document.querySelector('.vnc-veil') as HTMLElement
    expect(veil).not.toBeNull()
    const back = veil.querySelector('[data-plugin-back]') as HTMLElement
    expect(back).not.toBeNull()
    back.click()
    expect(document.querySelector('.vnc-veil')).toBeNull()
  })

  it('ctx.setFullscreen enters the browser fullscreen on the veil with the keyboard locked, and leaves it with the lock released', async () => {
    const requestFullscreen = vi.fn(function (this: Element) {
      Object.defineProperty(document, 'fullscreenElement', { value: this, configurable: true })
      return Promise.resolve()
    })
    const exitFullscreen = vi.fn(function (this: Document) {
      Object.defineProperty(document, 'fullscreenElement', { value: null, configurable: true })
      return Promise.resolve()
    })
    const lock = vi.fn(() => Promise.resolve())
    const unlock = vi.fn()
    const restore = [
      stubProperty(Element.prototype, 'requestFullscreen', requestFullscreen),
      stubProperty(document, 'exitFullscreen', exitFullscreen),
      stubProperty(document, 'fullscreenEnabled', true),
      stubProperty(document, 'fullscreenElement', null),
      stubProperty(navigator, 'keyboard', { lock, unlock }),
    ]
    try {
      let fs: ((on: boolean) => Promise<void>) | null = null
      await openPluginCard({ name: 'terminal', ui: '/x.js', running: true }, {
        loader: async () => ({ mount: (_c, ctx) => { fs = ctx.setFullscreen } }),
      })
      const veil = document.querySelector('.vnc-veil')!
      // openPluginCard starts by closing any previous card, which releases the lock.
      unlock.mockClear()
      await fs!(true)
      expect(requestFullscreen).toHaveBeenCalledTimes(1)
      expect(requestFullscreen.mock.instances[0]).toBe(veil)
      expect(lock).toHaveBeenCalledTimes(1)
      expect(lock).toHaveBeenLastCalledWith()
      expect(document.fullscreenElement).toBe(veil)
      // The event that announces the entry (the veil is the document's
      // fullscreen element) keeps the lock: only the one after an exit releases it.
      veil.dispatchEvent(new Event('fullscreenchange'))
      expect(unlock).toHaveBeenCalledTimes(0)
      // The browser's own exit (Android's back button, Esc) releases the lock.
      Object.defineProperty(document, 'fullscreenElement', { value: null, configurable: true })
      veil.dispatchEvent(new Event('fullscreenchange'))
      expect(unlock).toHaveBeenCalledTimes(1)
      // A toggle out releases the browser fullscreen and the lock.
      await fs!(true)
      await fs!(false)
      expect(exitFullscreen).toHaveBeenCalledTimes(1)
      expect(unlock).toHaveBeenCalledTimes(2)
      expect(document.fullscreenElement).toBeNull()
      // A refused request reaches the caller, and releases the lock taken
      // before it: left held, it would swallow every key of the VNC chip's
      // API fullscreen afterwards.
      Element.prototype.requestFullscreen = vi.fn(() => Promise.reject(new Error('refused')))
      await expect(fs!(true)).rejects.toThrow('refused')
      expect(unlock).toHaveBeenCalledTimes(3)
      // Closing a card releases the lock even when the veil is gone first.
      Element.prototype.requestFullscreen = requestFullscreen
      await fs!(true)
      closePluginCard()
      expect(unlock).toHaveBeenCalledTimes(4)
      expect(exitFullscreen).toHaveBeenCalledTimes(2)
    } finally {
      for (const r of restore.reverse()) r()
    }
  })

  it('a navigator.keyboard without lock counts as no Keyboard Lock API: fullscreen never throws on it', async () => {
    const requestFullscreen = vi.fn(function (this: Element) {
      Object.defineProperty(document, 'fullscreenElement', { value: this, configurable: true })
      return Promise.resolve()
    })
    const unlock = vi.fn()
    const restore = [
      stubProperty(Element.prototype, 'requestFullscreen', requestFullscreen),
      stubProperty(document, 'exitFullscreen', vi.fn(() => Promise.resolve())),
      stubProperty(document, 'fullscreenEnabled', true),
      stubProperty(document, 'fullscreenElement', null),
      stubProperty(navigator, 'keyboard', { unlock }),
    ]
    try {
      let fs: ((on: boolean) => Promise<void>) | null = null
      await openPluginCard({ name: 'terminal', ui: '/x.js', running: true }, {
        loader: async () => ({ mount: (_c, ctx) => { fs = ctx.setFullscreen } }),
      })
      // A sync throw here would escape the module's .catch(), which only
      // sees the returned promise.
      await expect(fs!(true)).resolves.toBeUndefined()
      expect(requestFullscreen).toHaveBeenCalledTimes(1)
      await expect(fs!(false)).resolves.toBeUndefined()
      // Nothing was ever locked, so nothing is unlocked either way.
      expect(unlock).not.toHaveBeenCalled()
      closePluginCard()
      expect(unlock).not.toHaveBeenCalled()
    } finally {
      for (const r of restore.reverse()) r()
    }
  })

  it('where the document is not allowed fullscreen setFullscreen maximizes the sheet in-page: no lock, no request, resolved', async () => {
    // A WebView without custom-view support exposes the API, but
    // requestFullscreen is a silent no-op there.
    const requestFullscreen = vi.fn(() => Promise.resolve())
    const lock = vi.fn(() => Promise.resolve())
    const unlock = vi.fn()
    const restore = [
      stubProperty(Element.prototype, 'requestFullscreen', requestFullscreen),
      stubProperty(document, 'fullscreenEnabled', false),
      stubProperty(document, 'fullscreenElement', null),
      stubProperty(navigator, 'keyboard', { lock, unlock }),
    ]
    try {
      let fs: ((on: boolean) => Promise<void>) | null = null
      await openPluginCard({ name: 'terminal', ui: '/x.js', running: true }, {
        loader: async () => ({ mount: (_c, ctx) => { fs = ctx.setFullscreen } }),
      })
      const sheet = document.querySelector('.vnc-sheet')!
      // openPluginCard's close of any previous card releases the lock once.
      unlock.mockClear()
      expect(sheet.classList.contains('vnc-max')).toBe(false)
      await expect(fs!(true)).resolves.toBeUndefined()
      expect(sheet.classList.contains('vnc-max')).toBe(true)
      expect(requestFullscreen).not.toHaveBeenCalled()
      expect(lock).not.toHaveBeenCalled()
      await expect(fs!(false)).resolves.toBeUndefined()
      expect(sheet.classList.contains('vnc-max')).toBe(false)
      expect(unlock).not.toHaveBeenCalled()
    } finally {
      for (const r of restore.reverse()) r()
    }
  })

  it('where requestFullscreen does not exist at all (iOS Safari) the same in-page maximize applies', async () => {
    const restore = [
      stubProperty(Element.prototype, 'requestFullscreen', undefined),
      stubProperty(document, 'fullscreenEnabled', true),
      stubProperty(document, 'fullscreenElement', null),
    ]
    try {
      let fs: ((on: boolean) => Promise<void>) | null = null
      await openPluginCard({ name: 'terminal', ui: '/x.js', running: true }, {
        loader: async () => ({ mount: (_c, ctx) => { fs = ctx.setFullscreen } }),
      })
      const sheet = document.querySelector('.vnc-sheet')!
      await expect(fs!(true)).resolves.toBeUndefined()
      expect(sheet.classList.contains('vnc-max')).toBe(true)
      await expect(fs!(false)).resolves.toBeUndefined()
      expect(sheet.classList.contains('vnc-max')).toBe(false)
    } finally {
      for (const r of restore.reverse()) r()
    }
  })

  it('closing runs the module cleanup and removes the sheet', async () => {
    const cleanup = vi.fn()
    const card = { name: 'browser', ui: '/x.js', running: true }
    await openPluginCard(card, { loader: async () => ({ mount: () => cleanup }) })
    expect(document.querySelector('.vnc-sheet')).not.toBeNull()
    closePluginCard()
    expect(cleanup).toHaveBeenCalledTimes(1)
    expect(document.querySelector('.vnc-sheet')).toBeNull()
  })

  it('reopen swaps sheets: only one card at a time, old cleanup runs', async () => {
    const cleanup1 = vi.fn()
    const cleanup2 = vi.fn()
    const card = { name: 'browser', ui: '/x.js', running: true }
    await openPluginCard(card, { loader: async () => ({ mount: () => cleanup1 }) })
    await openPluginCard(card, { loader: async () => ({ mount: () => cleanup2 }) })
    expect(cleanup1).toHaveBeenCalledTimes(1)
    expect(cleanup2).not.toHaveBeenCalled()
    expect(document.querySelectorAll('.vnc-sheet')).toHaveLength(1)
    closePluginCard()
    expect(cleanup2).toHaveBeenCalledTimes(1)
  })

  it('module load failure shows the error in the card instead of a blank sheet', async () => {
    const card = { name: 'broken', ui: '/broken.js', running: true }
    await openPluginCard(card, { loader: async () => { throw new Error('404') } })
    const body = document.querySelector('.plugin-card-body')
    expect(body?.textContent).toContain('plugin ui failed')
    expect(body?.textContent).toContain('404')
  })

  it('ctx.openChannel routes through the injected connection', async () => {
    const openChannel = vi.fn(() => fakeChannel)
    const card = { name: 'browser', ui: '/x.js', running: true }
    await openPluginCard(card, {
      loader: async () => ({ mount: (_c, ctx) => { ctx.openChannel('browser') } }),
      getChannel: () => ({ openChannel }),
    })
    expect(openChannel).toHaveBeenCalledWith('browser')
  })
})

// The update flow's host-side contract: the card payload's uiHash is both the
// ?v= on the import and the mount-time baseline the settings page's lazy
// check diffs against; a refresh re-imports with the new hash through the
// same open call. Unique plugin names per test — the record is module state.
describe('plugin ui hash: record, diff, hot refresh', () => {
  beforeEach(() => {
    closePluginCard()
    document.body.innerHTML = ''
  })
  afterEach(() => {
    closePluginCard()
    vi.unstubAllGlobals()
  })

  it('a card with uiHash imports the cache-busted URL and records the mount baseline', async () => {
    const loader = vi.fn(async () => ({ mount: () => {} }))
    await openPluginCard({ name: 'upd-a', ui: '/plugins/upd-a/ui', uiHash: 'abcd1234', running: true }, { loader })
    expect(loader.mock.calls[0][0]).toBe('/plugins/upd-a/ui?v=abcd1234')
    expect(recordedUiHash('upd-a')).toBe('abcd1234')
  })

  it('a card without uiHash imports the bare URL and records no baseline', async () => {
    const loader = vi.fn(async () => ({ mount: () => {} }))
    await openPluginCard({ name: 'upd-b', ui: '/plugins/upd-b/ui', running: true }, { loader })
    expect(loader.mock.calls[0][0]).toBe('/plugins/upd-b/ui')
    expect(recordedUiHash('upd-b')).toBeUndefined()
  })

  it('pluginUiUpdates flags only mounted plugins whose payload hash moved', async () => {
    const loader = vi.fn(async () => ({ mount: () => {} }))
    await openPluginCard({ name: 'upd-c', ui: '/c.js', uiHash: 'h1', running: true }, { loader })
    // In-sync, never-mounted, and hash-less payloads all stay off the list.
    expect([...pluginUiUpdates([{ name: 'upd-c', uiHash: 'h1' }, { name: 'upd-never', uiHash: 'zz' }, { name: 'upd-noui', uiHash: '' }])]).toEqual([])
    expect([...pluginUiUpdates([{ name: 'upd-c', uiHash: 'h2' }])]).toEqual([['upd-c', 'h2']])
  })

  it('refreshing the open card runs its cleanup, re-imports with the new ?v=, and remounts into the same host', async () => {
    const host = document.createElement('div')
    document.body.appendChild(host)
    const onClosed = vi.fn()
    const cleanups = [vi.fn(), vi.fn()]
    let n = 0
    const loader = vi.fn(async () => ({ mount: () => cleanups[n++] }))
    await openPluginCard({ name: 'upd-d', ui: '/plugins/upd-d/ui', uiHash: 'h1', running: true }, { host, onClosed, loader })
    expect(loader).toHaveBeenCalledTimes(1)

    refreshPluginCard('upd-d', 'h2')
    await vi.waitFor(() => { expect(n).toBe(2) })
    expect(cleanups[0]).toHaveBeenCalledTimes(1)
    expect(loader.mock.calls[1][0]).toBe('/plugins/upd-d/ui?v=h2')
    expect(host.querySelectorAll('.vnc-sheet')).toHaveLength(1)
    expect((host.querySelector('.vnc-sheet') as HTMLElement).className).toBe('vnc-sheet pane-hosted')
    expect(recordedUiHash('upd-d')).toBe('h2')
    // A refresh's close is not a user close: the hosted shell's undock hook
    // must not hear it — otherwise the pane closes under the remount.
    expect(onClosed).not.toHaveBeenCalled()
    // The hook is re-armed after the remount: the next real close reports.
    closePluginCard()
    expect(onClosed).toHaveBeenCalledTimes(1)
  })

  it('a refresh for another plugin leaves the open card untouched', async () => {
    const host = document.createElement('div')
    document.body.appendChild(host)
    const cleanup = vi.fn()
    const loader = vi.fn(async () => ({ mount: () => cleanup }))
    await openPluginCard({ name: 'upd-e', ui: '/e.js', uiHash: 'h1', running: true }, { host, loader })
    refreshPluginCard('upd-other', 'h9')
    // openPluginCard reaches its loader synchronously, so a remount would
    // already have fired it (and appended its sheet) by this line.
    expect(loader).toHaveBeenCalledTimes(1)
    expect(cleanup).not.toHaveBeenCalled()
    expect(host.querySelectorAll('.vnc-sheet')).toHaveLength(1)
    expect(recordedUiHash('upd-other')).toBe('h9')
    expect(recordedUiHash('upd-e')).toBe('h1')
  })

  it('a refresh after the card was closed only records — it must not resurrect the card', async () => {
    const loader = vi.fn(async () => ({ mount: () => {} }))
    await openPluginCard({ name: 'upd-f', ui: '/f.js', uiHash: 'h1', running: true }, { loader })
    closePluginCard()
    refreshPluginCard('upd-f', 'h2')
    expect(loader).toHaveBeenCalledTimes(1)
    expect(document.querySelector('.vnc-sheet')).toBeNull()
    expect(recordedUiHash('upd-f')).toBe('h2')
  })
})

describe('hosted pane mode', () => {
  beforeEach(() => {
    closePluginCard()
    document.body.innerHTML = ''
  })
  afterEach(() => {
    closePluginCard()
    vi.unstubAllGlobals()
  })

  function makeHost(): HTMLElement {
    const host = document.createElement('div')
    document.body.appendChild(host)
    return host
  }

  it('hosted mount: sheet lands in the host with the pane-hosted class, no veil', async () => {
    const mount = vi.fn((_c: HTMLElement, _ctx: unknown) => () => {})
    const host = makeHost()
    await openPluginCard({ name: 'browser', ui: '/x.js', running: true }, {
      host,
      loader: async () => ({ mount }),
    })
    const sheet = host.querySelector('.vnc-sheet') as HTMLElement
    expect(sheet).not.toBeNull()
    expect(sheet.className).toBe('vnc-sheet pane-hosted')
    expect(document.querySelector('.vnc-veil')).toBeNull()
    expect(mount).toHaveBeenCalledTimes(1)
  })

  it('hosted close: cleanup once, onClosed once, sheet removed from the host; re-close is a no-op', async () => {
    const cleanup = vi.fn()
    const onClosed = vi.fn()
    const host = makeHost()
    await openPluginCard({ name: 'browser', ui: '/x.js', running: true }, {
      host,
      onClosed,
      loader: async () => ({ mount: () => cleanup }),
    })
    closePluginCard()
    expect(cleanup).toHaveBeenCalledTimes(1)
    expect(onClosed).toHaveBeenCalledTimes(1)
    expect(host.querySelector('.vnc-sheet')).toBeNull()
    closePluginCard()
    expect(onClosed).toHaveBeenCalledTimes(1)
    expect(cleanup).toHaveBeenCalledTimes(1)
  })

  it('hosted back click: onClosed fires exactly once and the sheet is detached from the host', async () => {
    const onClosed = vi.fn()
    const host = makeHost()
    await openPluginCard({ name: 'browser', ui: '/x.js', running: true }, {
      host,
      onClosed,
      loader: async () => ({ mount: () => {} }),
    })
    const back = host.querySelector('[data-plugin-back]') as HTMLElement
    expect(back).not.toBeNull()
    back.click()
    expect(onClosed).toHaveBeenCalledTimes(1)
    expect(host.querySelector('.vnc-sheet')).toBeNull()
  })

  it('hosted reopen swaps: the old card fires onClosed once, exactly one sheet stays in the host', async () => {
    const onClosedA = vi.fn()
    const cleanupA = vi.fn()
    const host = makeHost()
    await openPluginCard({ name: 'terminal', ui: '/a.js', running: true }, {
      host,
      onClosed: onClosedA,
      loader: async () => ({ mount: () => cleanupA }),
    })
    await openPluginCard({ name: 'browser', ui: '/b.js', running: true }, {
      host,
      loader: async () => ({ mount: () => {} }),
    })
    expect(onClosedA).toHaveBeenCalledTimes(1)
    expect(cleanupA).toHaveBeenCalledTimes(1)
    expect(host.querySelectorAll('.vnc-sheet')).toHaveLength(1)
  })

  it('hosted fullscreen requests on the host, and the fullscreenchange listener lives on the host', async () => {
    const requestFullscreen = vi.fn(function (this: Element) {
      Object.defineProperty(document, 'fullscreenElement', { value: this, configurable: true })
      return Promise.resolve()
    })
    const lock = vi.fn(() => Promise.resolve())
    const unlock = vi.fn()
    const restore = [
      stubProperty(Element.prototype, 'requestFullscreen', requestFullscreen),
      stubProperty(document, 'exitFullscreen', vi.fn(() => Promise.resolve())),
      stubProperty(document, 'fullscreenEnabled', true),
      stubProperty(document, 'fullscreenElement', null),
      stubProperty(navigator, 'keyboard', { lock, unlock }),
    ]
    try {
      let fs: ((on: boolean) => Promise<void>) | null = null
      const host = makeHost()
      await openPluginCard({ name: 'terminal', ui: '/x.js', running: true }, {
        host,
        loader: async () => ({ mount: (_c, ctx) => { fs = ctx.setFullscreen } }),
      })
      unlock.mockClear()
      await fs!(true)
      // The fullscreen element is the host the shell supplied, not the sheet
      // (and not the veil — which never enters the DOM in hosted mode).
      expect(requestFullscreen.mock.instances[0]).toBe(host)
      // The browser's own exit releases the keyboard lock only if the
      // listener was registered on the host: on the veil it is a dead listener.
      Object.defineProperty(document, 'fullscreenElement', { value: null, configurable: true })
      host.dispatchEvent(new Event('fullscreenchange'))
      expect(unlock).toHaveBeenCalledTimes(1)
    } finally {
      for (const r of restore.reverse()) r()
    }
  })

  it('hosted close removes the fullscreenchange listener from the host: swaps never accumulate', async () => {
    const host = makeHost()
    const add = vi.spyOn(host, 'addEventListener')
    const remove = vi.spyOn(host, 'removeEventListener')
    const open = (name: string) =>
      openPluginCard({ name, ui: `/${name}.js`, running: true }, {
        host,
        loader: async () => ({ mount: () => {} }),
      })
    await open('terminal')
    closePluginCard()
    await open('browser')
    const added = add.mock.calls.filter((c) => c[0] === 'fullscreenchange')
    const removed = () => remove.mock.calls.filter((c) => c[0] === 'fullscreenchange')
    // The host (the desktop pane body) outlives every card, so each close
    // must retire its own listener: one leaked per swap piles up over a long
    // session, and removeEventListener only works on the very same function.
    expect(added).toHaveLength(2)
    expect(removed()).toHaveLength(1)
    expect(removed()[0][1]).toBe(added[0][1])
    closePluginCard()
    expect(removed()).toHaveLength(2)
    expect(removed()[1][1]).toBe(added[1][1])
  })

  it('hosted close: a fullscreenchange on the host no longer reaches the closed card, and one dispatch after a swap unlocks once', async () => {
    const unlock = vi.fn()
    const restore = [
      stubProperty(document, 'fullscreenElement', null),
      stubProperty(navigator, 'keyboard', { lock: vi.fn(() => Promise.resolve()), unlock }),
    ]
    try {
      const host = makeHost()
      const open = (name: string) =>
        openPluginCard({ name, ui: `/${name}.js`, running: true }, {
          host,
          loader: async () => ({ mount: () => {} }),
        })
      await open('terminal')
      // The close itself releases the lock; only the event is under test.
      unlock.mockClear()
      closePluginCard()
      unlock.mockClear()
      host.dispatchEvent(new Event('fullscreenchange'))
      expect(unlock).not.toHaveBeenCalled()
      await open('browser')
      closePluginCard()
      await open('apps')
      unlock.mockClear()
      // Two closed cards' listeners would answer too: three unlocks.
      host.dispatchEvent(new Event('fullscreenchange'))
      expect(unlock).toHaveBeenCalledTimes(1)
    } finally {
      for (const r of restore.reverse()) r()
    }
  })

  it('hosted where the document is not allowed fullscreen: the sheet maximizes in-page', async () => {
    const restore = [
      stubProperty(Element.prototype, 'requestFullscreen', vi.fn(() => Promise.resolve())),
      stubProperty(document, 'fullscreenEnabled', false),
      stubProperty(document, 'fullscreenElement', null),
    ]
    try {
      let fs: ((on: boolean) => Promise<void>) | null = null
      const host = makeHost()
      await openPluginCard({ name: 'terminal', ui: '/x.js', running: true }, {
        host,
        loader: async () => ({ mount: (_c, ctx) => { fs = ctx.setFullscreen } }),
      })
      const sheet = host.querySelector('.vnc-sheet')!
      await expect(fs!(true)).resolves.toBeUndefined()
      expect(sheet.classList.contains('vnc-max')).toBe(true)
      await expect(fs!(false)).resolves.toBeUndefined()
      expect(sheet.classList.contains('vnc-max')).toBe(false)
    } finally {
      for (const r of restore.reverse()) r()
    }
  })

  it('swap race: an old card whose loader is still in flight never mounts', async () => {
    const host = makeHost()
    const mountA = vi.fn(() => () => {})
    let resolveA: (m: { mount: typeof mountA }) => void = () => {}
    const loaderA = () =>
      new Promise<{ mount: typeof mountA }>((res) => {
        resolveA = res
      })
    const onClosedA = vi.fn()
    const pA = openPluginCard({ name: 'terminal', ui: '/a.js', running: true }, {
      host,
      onClosed: onClosedA,
      loader: loaderA,
    })
    const mountB = vi.fn(() => () => {})
    const pB = openPluginCard({ name: 'browser', ui: '/b.js', running: true }, {
      host,
      loader: async () => ({ mount: mountB }),
    })
    await pB
    resolveA({ mount: mountA })
    await pA
    expect(mountA).not.toHaveBeenCalled()
    expect(mountB).toHaveBeenCalledTimes(1)
    expect(host.querySelectorAll('.vnc-sheet')).toHaveLength(1)
  })

  it('close race: a card closed while its loader is in flight never mounts, onClosed fired at close time', async () => {
    const host = makeHost()
    const mountA = vi.fn(() => () => {})
    let resolveA: (m: { mount: typeof mountA }) => void = () => {}
    const loaderA = () =>
      new Promise<{ mount: typeof mountA }>((res) => {
        resolveA = res
      })
    const onClosedA = vi.fn()
    const pA = openPluginCard({ name: 'terminal', ui: '/a.js', running: true }, {
      host,
      onClosed: onClosedA,
      loader: loaderA,
    })
    closePluginCard()
    expect(onClosedA).toHaveBeenCalledTimes(1)
    resolveA({ mount: mountA })
    await pA
    expect(mountA).not.toHaveBeenCalled()
    expect(onClosedA).toHaveBeenCalledTimes(1)
  })
})
