import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { initLocale, retranslate, t } from './i18n'
import { createVNCSheet } from './vnc_console'
import { renderIcon } from './icons'
import type { RemoteDevice } from './vnc'
import { instances } from '@novnc/novnc'
import { loadRFB } from './rfb_loader'

// The real noVNC package never loads in tests — an external dependency is
// mocked, not the system under test. MockRFB (in __mocks__/@novnc/novnc.ts)
// records the constructor wire shape, stores event listeners, and tracks the
// surface the sheet touches. Registration must be a __mocks__ redirect, not
// a vi.mock factory: vitest 4.1.9 resolves the second of two concurrently
// pending dynamic imports of a factory-mocked module to the real package,
// and the seq-guard test opens twice with no await between, so both imports
// are in flight at once.
vi.mock('@novnc/novnc')
vi.mock('./rfb_loader', async () => {
  const mod = await import('@novnc/novnc')
  // vi.fn so individual tests can fail the load (the loader is the seam the
  // TDZ bug lived behind) without mocking the sheet itself.
  return { loadRFB: vi.fn(async () => mod.default) }
})

const WIN11: RemoteDevice = { name: 'win11', addr: 'ws://127.0.0.1:8006', pass: 'pw' }
const NO_PASS: RemoteDevice = { name: 'mac', addr: 'ws://10.0.0.4:5901', pass: '' }
const NAS: RemoteDevice = { name: 'nas', addr: 'ws://10.0.0.8:8006', pass: '' }

// The sheet's only fetch is the latency probe — a flat stub suffices.
function stubTestEndpoint(result: { ok: boolean; latencyMs?: number; error?: string }) {
  vi.stubGlobal('fetch', vi.fn(async () => ({ ok: true, status: 200, json: async () => result })))
}

async function flushMicrotasks() {
  for (let i = 0; i < 10; i++) await Promise.resolve()
}

describe('createVNCSheet', () => {
  beforeEach(() => {
    instances().length = 0
    localStorage.removeItem('gbot-language')
    initLocale()
    stubTestEndpoint({ ok: true, latencyMs: 12 })
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    localStorage.removeItem('gbot-language')
    initLocale()
    document.body.innerHTML = ''
  })

  function mount() {
    const sheet = createVNCSheet()
    document.body.appendChild(sheet.root)
    return sheet
  }
  async function openWin11() {
    const sheet = mount()
    sheet.open(WIN11)
    await vi.waitFor(() => expect(instances()).toHaveLength(1))
    return sheet
  }
  const stateOf = (sheet: { root: HTMLElement }): HTMLElement =>
    sheet.root.querySelector('[data-vnc-state]') as HTMLElement

  it('open shows the veil, titles, and constructs RFB against the proxy URL', async () => {
    const sheet = mount()
    expect(sheet.root.style.display).toBe('none')
    sheet.open(WIN11)
    expect(sheet.root.style.display).toBe('')
    expect(sheet.isOpen()).toBe(true)
    expect((sheet.root.querySelector('[data-vnc-title]') as HTMLElement).textContent).toBe('win11')
    expect(stateOf(sheet).textContent).toBe('Connecting…')
    await vi.waitFor(() => expect(instances()).toHaveLength(1))
    const inst = instances()[0]
    expect(inst.url).toBe(`ws://${location.host}/wui/vnc/win11`)
    expect(inst.options?.credentials?.password).toBe('pw')
    expect(inst.options?.wsProtocols).toEqual(['binary'])
    expect(inst.viewOnly).toBe(false)
    expect(inst.scaleViewport).toBe(true)
  })

  it('connect event hides the state overlay', async () => {
    const sheet = await openWin11()
    instances()[0].fire('connect')
    expect(stateOf(sheet).classList.contains('hidden')).toBe(true)
  })

  const dotOf = (sheet: { root: HTMLElement }): HTMLElement =>
    sheet.root.querySelector('[data-vnc-dot]') as HTMLElement

  it('the header dot starts gray Connecting and turns green Connected on the connect event', async () => {
    const sheet = await openWin11()
    const dot = dotOf(sheet)
    // No inline paint yet — the gray is the bg-t3 class; the tooltip names
    // the in-flight dial, mirroring the state overlay.
    expect(dot.style.background).toBe('')
    expect(dot.title).toBe('Connecting')
    instances()[0].fire('connect')
    expect(dot.style.background).toBe('var(--color-green)')
    expect(dot.title).toBe('Connected')
  })

  it('the disconnect event paints the dot red Disconnected, clean or not', async () => {
    const sheet = await openWin11()
    const dot = dotOf(sheet)
    instances()[0].fire('connect')
    instances()[0].fire('disconnect', { clean: true })
    expect(dot.style.background).toBe('var(--color-red)')
    expect(dot.title).toBe('Disconnected')
    // The overlay copy distinguishes clean/unclean; the dot is one binary —
    // the RFB link is down either way.
    instances()[0].fire('disconnect', { clean: false })
    expect(dot.style.background).toBe('var(--color-red)')
    expect(dot.title).toBe('Disconnected')
  })

  it('a reconnect resets the dot to gray Connecting before the next connect event', async () => {
    const sheet = await openWin11()
    const dot = dotOf(sheet)
    instances()[0].fire('connect')
    expect(dot.style.background).toBe('var(--color-green)')
    instances()[0].fire('disconnect', { clean: true })
    ;(sheet.root.querySelector('[data-vnc-chip="view"]') as HTMLElement).click()
    await vi.waitFor(() => expect(instances()).toHaveLength(2))
    expect(dot.style.background).toBe('')
    expect(dot.title).toBe('Connecting')
    instances()[1].fire('connect')
    expect(dot.style.background).toBe('var(--color-green)')
    expect(dot.title).toBe('Connected')
  })

  it("a superseded session's disconnect leaves the dot on the live session's state", async () => {
    const sheet = await openWin11()
    const dot = dotOf(sheet)
    sheet.open(NAS)
    await vi.waitFor(() => expect(instances()).toHaveLength(2))
    // open(NAS) dialled A down and repainted the dot for B's session.
    expect(dot.title).toBe('Connecting')
    instances()[0].fire('disconnect', { clean: true })
    expect(dot.style.background).toBe('')
    expect(dot.title).toBe('Connecting')
    instances()[1].fire('connect')
    expect(dot.style.background).toBe('var(--color-green)')
    expect(dot.title).toBe('Connected')
  })

  it('a disconnect from a closed session paints nothing', async () => {
    const sheet = await openWin11()
    const dot = dotOf(sheet)
    instances()[0].fire('connect')
    sheet.close()
    // close bumped the seq: the dying session's break must not repaint the
    // dot (a reopen repaints from Connecting anyway).
    instances()[0].fire('disconnect', { clean: true })
    expect(dot.style.background).toBe('var(--color-green)')
    expect(dot.title).toBe('Connected')
  })

  it('the dot tooltip retranslates on a mid-session language switch', async () => {
    const sheet = await openWin11()
    const dot = dotOf(sheet)
    instances()[0].fire('connect')
    localStorage.setItem('gbot-language', 'zh')
    initLocale()
    retranslate(document.body)
    expect(dot.title).toBe('已连接')
  })

  it('control chip flips the live session in place; chips restyle mutually exclusively', async () => {
    const sheet = await openWin11()
    const chip = sheet.root.querySelector('[data-vnc-chip="control"]') as HTMLElement
    expect(instances()[0].viewOnly).toBe(false)

    chip.click()
    // Same session: no rebuild, no dropped connection — viewOnly is a live
    // property in noVNC (its setter grabs/ungrabs the keyboard).
    expect(instances()).toHaveLength(1)
    expect(instances()[0].disconnectCalls).toBe(0)
    expect(instances()[0].viewOnly).toBe(true)
    expect(chip.className).toContain('text-t2')

    chip.click()
    expect(instances()).toHaveLength(1)
    expect(instances()[0].viewOnly).toBe(false)
    expect(chip.className).toContain('text-green')
  })

  it('leaving control releases held buttons before flipping view-only', async () => {
    const sheet = await openWin11()
    const inst = instances()[0]
    const chip = sheet.root.querySelector('[data-vnc-chip="control"]') as HTMLElement
    expect(inst.viewOnly).toBe(false)
    const seen: Array<{ viewOnlyWhenDispatched: boolean }> = []
    inst.canvas.addEventListener('mouseup', () => {
      seen.push({ viewOnlyWhenDispatched: inst.viewOnly })
    })
    chip.click()
    // Released while still in control — the guard would drop it afterwards.
    expect(seen).toEqual([{ viewOnlyWhenDispatched: false }])
    expect(inst.viewOnly).toBe(true)
  })

  it('view chip switches to 1:1 clip+drag in place, and back', async () => {
    const sheet = await openWin11()
    const inst = instances()[0]
    const chip = sheet.root.querySelector('[data-vnc-chip="view"]') as HTMLElement
    expect(chip).not.toBeNull()
    expect(inst.scaleViewport).toBe(true)
    expect(inst.clipViewport).toBe(false)
    expect(inst.dragViewport).toBe(false)

    chip.click()
    // Same session — viewport properties are live in noVNC.
    expect(instances()).toHaveLength(1)
    expect(inst.disconnectCalls).toBe(0)
    expect(inst.scaleViewport).toBe(false)
    expect(inst.clipViewport).toBe(true)
    expect(inst.dragViewport).toBe(true)
    expect(chip.className).toContain('text-green')

    chip.click()
    expect(instances()).toHaveLength(1)
    expect(inst.scaleViewport).toBe(true)
    expect(inst.clipViewport).toBe(false)
    expect(inst.dragViewport).toBe(false)
    expect(chip.className).toContain('text-t2')
  })

  it('view chip rebuilds only a dead session', async () => {
    const sheet = await openWin11()
    instances()[0].fire('disconnect', { clean: false })
    ;(sheet.root.querySelector('[data-vnc-chip="view"]') as HTMLElement).click()
    await vi.waitFor(() => expect(instances()).toHaveLength(2))
    const fresh = instances()[1]
    expect(fresh.scaleViewport).toBe(false)
    expect(fresh.clipViewport).toBe(true)
    expect(fresh.dragViewport).toBe(true)
  })

  it('the IME overlays content while the console is open, and reverts on close', async () => {
    // index.html carries the viewport meta; jsdom's bare document does not,
    // so the test installs the production-shaped tag itself.
    const meta = document.createElement('meta')
    meta.setAttribute('name', 'viewport')
    meta.setAttribute('content', 'width=device-width, initial-scale=1.0, viewport-fit=cover')
    document.head.appendChild(meta)
    try {
      const sheet = await openWin11()
      expect(meta.getAttribute('content')).toContain('interactive-widget=overlays-content')
      sheet.close()
      // Exact restoration, not just key absence — a sloppy remover that
      // leaves a dangling separator must fail.
      expect(meta.getAttribute('content')).toBe(
        'width=device-width, initial-scale=1.0, viewport-fit=cover',
      )
    } finally {
      meta.remove()
    }
  })

  it('chip tooltips retranslate on a mid-session language switch', async () => {
    const sheet = await openWin11()
    const chip = sheet.root.querySelector('[data-vnc-chip="control"]') as HTMLElement
    expect(chip.getAttribute('title')).toBe('Control')
    localStorage.setItem('gbot-language', 'zh')
    initLocale()
    retranslate(document.body)
    expect(chip.getAttribute('title')).toBe('接管')
  })

  it('toolbar row keeps back, title, chips, latency order', () => {
    const sheet = mount()
    const row = sheet.root.querySelector('[data-vnc-bar]') as HTMLElement
    // The keyboard chip predates iconBtn and carries its own attribute, so
    // children are classified by attribute rather than one selector.
    const ids = Array.from(row.children).map((el) => {
      if (el.hasAttribute('data-vnc-back')) return 'back'
      if (el.hasAttribute('data-vnc-title')) return 'title'
      if (el.hasAttribute('data-vnc-dot')) return 'dot'
      if (el.hasAttribute('data-vnc-latency')) return 'latency'
      if (el.hasAttribute('data-vnc-keyboard')) return 'keyboard'
      return el.getAttribute('data-vnc-chip')
    })
    expect(ids).toEqual(['back', 'title', 'dot', 'control', 'view', 'keyboard', 'fullscreen', 'latency'])
  })

  it('back is the bar\u2019s first child ahead of the title, and no ✕ remains in the bar', () => {
    const sheet = mount()
    const bar = sheet.root.querySelector('[data-vnc-bar]') as HTMLElement
    const back = bar.firstElementChild as HTMLElement
    expect(back.getAttribute('data-vnc-back')).toBe('')
    expect(back.className).toBe('text-t2 cursor-pointer select-none -ml-1.5 flex items-center')
    expect(back.nextElementSibling?.hasAttribute('data-vnc-title')).toBe(true)
    // Full-SVG pin: the icon name and its 16px size both matter (a default
    // 24px chevron would blow the 44px bar's optical balance).
    expect(back.querySelector('svg')?.outerHTML).toBe(
      renderIcon('chevron-left', { size: 16 }).outerHTML,
    )
    expect(bar.textContent).not.toContain('✕')
  })

  it('toolbar is a fixed 44px row (h-11), content centered by the row, no vertical padding', () => {
    const sheet = mount()
    const row = sheet.root.querySelector('[data-vnc-bar]') as HTMLElement
    // Same height as the chat header (h-11) on phone and pane alike; the
    // padding-driven height would drift with the chip line-height.
    expect(row.className).toBe('flex items-center gap-[7px] px-3.5 h-11 text-[11px] text-t2')
  })

  it('reopening the console resets the view mode to fit', async () => {
    const sheet = await openWin11()
    const chip = sheet.root.querySelector('[data-vnc-chip="view"]') as HTMLElement
    chip.click()
    expect(instances()[0].clipViewport).toBe(true)
    sheet.close()
    sheet.open(NO_PASS)
    await vi.waitFor(() => expect(instances()).toHaveLength(2))
    expect(instances()[1].scaleViewport).toBe(true)
    expect(instances()[1].clipViewport).toBe(false)
    expect(chip.className).toContain('text-t2')
  })

  it('control chip rebuilds only a dead session', async () => {
    const sheet = await openWin11()
    instances()[0].fire('disconnect', { clean: false })
    ;(sheet.root.querySelector('[data-vnc-chip="control"]') as HTMLElement).click()
    await vi.waitFor(() => expect(instances()).toHaveLength(2))
    expect(instances()[1].viewOnly).toBe(true)
  })

  it('keyboard button focuses the hidden capture; typing forwards keysyms live', async () => {
    const sheet = await openWin11()
    const kbd = sheet.root.querySelector('[data-vnc-kbd-input]') as HTMLTextAreaElement
    const focus = vi.spyOn(kbd, 'focus')
    ;(sheet.root.querySelector('[data-vnc-keyboard]') as HTMLElement).click()
    expect(focus).toHaveBeenCalledTimes(1)
    expect(
      (sheet.root.querySelector('[data-vnc-keyboard]') as HTMLElement).classList.contains(
        'text-green',
      ),
    ).toBe(true)
    kbd.dispatchEvent(new InputEvent('input', { data: 'a你' }))
    expect(instances()[0].sentKeys).toEqual([
      { keysym: 0x61, down: true },
      { keysym: 0x61, down: false },
    ])
    // CJK has no scancode — QEMU's reverse keymap drops it. Nothing is sent
    // (silently forwarding a dead keysym only logs warnings server-side);
    // a toast tells the user to use the guest IME instead.
    expect(sheet.root.querySelector('[data-vnc-toast]')?.textContent).toBe(t('rdKbdNonAscii'))
    // The capture stays empty — it is an event source, not a text field.
    expect(kbd.value).toBe('')
    kbd.dispatchEvent(new KeyboardEvent('keydown', { key: 'Backspace' }))
    expect(instances()[0].sentKeys.slice(-2)).toEqual([
      { keysym: 0xff08, down: true },
      { keysym: 0xff08, down: false },
    ])
    // CapsLock toggle rides keydown too — the mouse-only escape hatch for
    // a guest caps-lock flipped by real-keyboard passthrough.
    kbd.dispatchEvent(new KeyboardEvent('keydown', { key: 'CapsLock' }))
    expect(instances()[0].sentKeys.slice(-2)).toEqual([
      { keysym: 0xffe5, down: true },
      { keysym: 0xffe5, down: false },
    ])
    kbd.dispatchEvent(new Event('blur'))
    expect(
      (sheet.root.querySelector('[data-vnc-keyboard]') as HTMLElement).classList.contains(
        'text-blue',
      ),
    ).toBe(false)
  })

  it('fullscreen chip falls back to in-page maximize when the browser cannot fullscreen', async () => {
    const sheet = await openWin11()
    const sheetEl = sheet.root.querySelector('[data-vnc-sheet]') as HTMLElement
    const chip = sheet.root.querySelector('[data-vnc-chip="fullscreen"]') as HTMLElement
    // jsdom: fullscreenEnabled undefined → the WebView-shaped fallback path
    expect(document.fullscreenEnabled).toBeUndefined()
    const resizes: string[] = []
    window.addEventListener('resize', () => resizes.push('resize'))
    chip.click()
    expect(sheetEl.classList.contains('vnc-max')).toBe(true)
    expect(resizes).toEqual(['resize'])
    chip.click()
    expect(sheetEl.classList.contains('vnc-max')).toBe(false)
    expect(resizes).toEqual(['resize', 'resize'])
  })

  it('fullscreen chip uses the native API when the browser reports it enabled', async () => {
    const sheet = await openWin11()
    const sheetEl = sheet.root.querySelector('[data-vnc-sheet]') as HTMLElement & {
      requestFullscreen?: () => void
    }
    Object.defineProperty(document, 'fullscreenEnabled', { value: true, configurable: true })
    const enter = vi.fn()
    sheetEl.requestFullscreen = enter
    const exit = vi.fn()
    Object.defineProperty(document, 'exitFullscreen', { value: exit, configurable: true })
    try {
      ;(sheet.root.querySelector('[data-vnc-chip="fullscreen"]') as HTMLElement).click()
      expect(enter).toHaveBeenCalledTimes(1)
      Object.defineProperty(document, 'fullscreenElement', { get: () => sheetEl, configurable: true })
      ;(sheet.root.querySelector('[data-vnc-chip="fullscreen"]') as HTMLElement).click()
      expect(exit).toHaveBeenCalledTimes(1)
    } finally {
      Reflect.deleteProperty(document, 'fullscreenElement')
      Reflect.deleteProperty(document, 'exitFullscreen')
      Reflect.deleteProperty(document, 'fullscreenEnabled')
    }
  })

  it('latency label shows Nms on ok and clears on probe failure', async () => {
    const sheet = mount()
    sheet.open(WIN11)
    await vi.waitFor(() => {
      expect((sheet.root.querySelector('[data-vnc-latency]') as HTMLElement).textContent).toBe(
        '12ms',
      )
    })
    stubTestEndpoint({ ok: false, error: 'dial tcp refused' })
    // Reconnect by reopening — the control chip no longer rebuilds the session.
    sheet.close()
    sheet.open(NO_PASS)
    await vi.waitFor(() => {
      expect((sheet.root.querySelector('[data-vnc-latency]') as HTMLElement).textContent).toBe('')
    })
  })

  it('a failed module load shows the failed state and logs the cause', async () => {
    vi.mocked(loadRFB).mockRejectedValueOnce(new Error('boom'))
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    try {
      const sheet = mount()
      sheet.open(WIN11)
      await vi.waitFor(() => expect(stateOf(sheet).textContent).toBe('Connection failed'))
      // The cause stays greppable — the prefix is what identifies the module.
      expect(errSpy).toHaveBeenCalledWith('VNC: failed to load the RFB module', expect.any(Error))
      expect(instances()).toHaveLength(0)
    } finally {
      errSpy.mockRestore()
    }
  })

  it("a superseded session's load failure cannot clobber the newer session", async () => {
    let rejectFirst!: (err: unknown) => void
    vi.mocked(loadRFB).mockImplementationOnce(
      () =>
        new Promise((_, rej) => {
          rejectFirst = rej
        }),
    )
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    try {
      const sheet = mount()
      sheet.open(WIN11)
      sheet.open(NAS)
      await vi.waitFor(() => expect(instances()).toHaveLength(1))
      rejectFirst(new Error('stale load failed'))
      await flushMicrotasks()
      expect(stateOf(sheet).textContent).toBe('Connecting…')
      expect(errSpy).not.toHaveBeenCalled()
      expect(instances()[0].url).toBe(`ws://${location.host}/wui/vnc/nas`)
    } finally {
      errSpy.mockRestore()
    }
  })

  it('back closes; a veil-background tap does not close a live session', async () => {
    const sheet = await openWin11()
    ;(sheet.root.querySelector('[data-vnc-back]') as HTMLElement).click()
    expect(instances()[0].disconnectCalls).toBe(1)
    expect(sheet.root.style.display).toBe('none')
    expect(sheet.isOpen()).toBe(false)

    sheet.open(WIN11)
    await vi.waitFor(() => expect(instances()).toHaveLength(2))
    // The bottom veil strip is thumb territory beside a live console — a
    // stray tap there must not tear the session down.
    sheet.root.click()
    expect(instances()[1].disconnectCalls).toBe(0)
    expect(sheet.root.style.display).toBe('')
    expect(sheet.isOpen()).toBe(true)
  })

  it('onSelfClose fires once per back close and once per close() call', async () => {
    const onSelfClose = vi.fn()
    const sheet = createVNCSheet({ onSelfClose })
    document.body.appendChild(sheet.root)
    sheet.open(WIN11)
    await vi.waitFor(() => expect(instances()).toHaveLength(1))
    ;(sheet.root.querySelector('[data-vnc-back]') as HTMLElement).click()
    expect(sheet.root.style.display).toBe('none')
    expect(onSelfClose).toHaveBeenCalledTimes(1)
    sheet.close()
    expect(onSelfClose).toHaveBeenCalledTimes(2)
  })

  it('disconnect clean shows Disconnected; unclean shows Connection failed', async () => {
    const sheet = await openWin11()
    instances()[0].fire('disconnect', { clean: true })
    expect(stateOf(sheet).textContent).toBe('Disconnected')
    instances()[0].fire('disconnect', { clean: false })
    expect(stateOf(sheet).textContent).toBe('Connection failed')
  })

  it('securityfailure appends the raw server reason when present', async () => {
    const sheet = await openWin11()
    instances()[0].fire('securityfailure', { reason: 'auth failed' })
    expect(stateOf(sheet).textContent).toBe('Connection failed — auth failed')
    instances()[0].fire('securityfailure', {})
    expect(stateOf(sheet).textContent).toBe('Connection failed')
  })

  it('opening a new console leaves no stray document copy listener behind', async () => {
    await openWin11()
    document.dispatchEvent(new Event('copy'))
    await flushMicrotasks()
    expect(instances()[0].sentKeys).toEqual([])
  })

  it('credentialsrequired sends the configured password, or shows the password state', async () => {
    const sheet = await openWin11()
    instances()[0].fire('credentialsrequired', { types: ['password'] })
    expect(instances()[0].sentCredentials).toEqual([{ password: 'pw' }])
    // Credentials were answered automatically — the session is still
    // connecting, so the overlay stays visible on Connecting….
    expect(stateOf(sheet).classList.contains('hidden')).toBe(false)
    expect(stateOf(sheet).textContent).toBe('Connecting…')

    const bare = mount()
    bare.open(NO_PASS)
    await vi.waitFor(() => expect(instances()).toHaveLength(2))
    instances()[1].fire('credentialsrequired', { types: ['password'] })
    expect(instances()[1].sentCredentials).toEqual([])
    expect(stateOf(bare).textContent).toBe('Password required — configure it in Settings')
  })

  it('opening B while A is open disconnects A exactly once and follows B', async () => {
    const sheet = await openWin11()
    sheet.open({ name: 'nas', addr: 'ws://10.0.0.8:8006', pass: '' })
    await vi.waitFor(() => expect(instances()).toHaveLength(2))
    expect(instances()[0].disconnectCalls).toBe(1)
    expect((sheet.root.querySelector('[data-vnc-title]') as HTMLElement).textContent).toBe('nas')
    expect(instances()[1].url).toBe(`ws://${location.host}/wui/vnc/nas`)
  })

  it('immediate second open while the first import is settling keeps only the second session', async () => {
    const probeAddrs: string[] = []
    // Distinct latency per addr: a stale WIN11 probe landing would read
    // 12ms; the live NAS probe reads 34ms.
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_url: string, init: { body: string }) => {
        const addr = JSON.parse(init.body).addr
        probeAddrs.push(addr)
        return {
          ok: true,
          status: 200,
          json: async () => ({ ok: true, latencyMs: addr === WIN11.addr ? 12 : 34 }),
        }
      }),
    )
    const sheet = mount()
    sheet.open(WIN11)
    // Deliberately no await — the first connect's import() is still settling
    // when the second open bumps the seq.
    sheet.open(NAS)
    await vi.waitFor(() => {
      expect((sheet.root.querySelector('[data-vnc-latency]') as HTMLElement).textContent).toBe(
        '34ms',
      )
    })
    expect(instances()).toHaveLength(1)
    expect(instances()[0].url).toBe(`ws://${location.host}/wui/vnc/nas`)
    // The first session's probe is never issued, so its result cannot land.
    expect(probeAddrs).toEqual([NAS.addr])
  })
  it('a late-resolving probe from a superseded session cannot update the latency label', async () => {
    let releaseWin11!: (resp: unknown) => void
    const win11Probe = new Promise<unknown>((r) => {
      releaseWin11 = r
    })
    const fetchMock = vi.fn(async (_url: string, init: { body: string }) => {
      const addr = JSON.parse(init.body).addr
      // WIN11's probe stays in flight until released — unlike the
      // rapid-reopen shape, this session got past the pre-import check
      // and ISSUED its probe before NAS superseded it.
      if (addr === WIN11.addr) return win11Probe
      return { ok: true, status: 200, json: async () => ({ ok: true, latencyMs: 34 }) }
    })
    vi.stubGlobal('fetch', fetchMock)
    const sheet = mount()
    sheet.open(WIN11)
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
    sheet.open(NAS)
    const label = sheet.root.querySelector('[data-vnc-latency]') as HTMLElement
    await vi.waitFor(() => expect(label.textContent).toBe('34ms'))
    releaseWin11({ ok: true, status: 200, json: async () => ({ ok: true, latencyMs: 12 }) })
    await flushMicrotasks()
    expect(label.textContent).toBe('34ms')
  })
  it('a late-rejecting probe from a superseded session cannot clear the latency label', async () => {
    let rejectWin11!: (err: unknown) => void
    const win11Probe = new Promise<never>((_, rej) => {
      rejectWin11 = rej
    })
    const fetchMock = vi.fn(async (_url: string, init: { body: string }) => {
      const addr = JSON.parse(init.body).addr
      if (addr === WIN11.addr) return win11Probe
      return { ok: true, status: 200, json: async () => ({ ok: true, latencyMs: 34 }) }
    })
    vi.stubGlobal('fetch', fetchMock)
    const sheet = mount()
    sheet.open(WIN11)
    // WIN11's probe must be in flight before NAS supersedes it, otherwise
    // the catch-guard is never reachable.
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
    sheet.open(NAS)
    const label = sheet.root.querySelector('[data-vnc-latency]') as HTMLElement
    await vi.waitFor(() => expect(label.textContent).toBe('34ms'))
    rejectWin11(new Error('probe aborted'))
    await flushMicrotasks()
    expect(label.textContent).toBe('34ms')
  })

  // Control is the default on every device (2026-09-23): mobile remote
  // clients default to interactive with view-only as the opt-out.
  it('opens in control mode with the chip lit', async () => {
    const sh = await openWin11()
    expect(instances()[0].viewOnly).toBe(false)
    const control = sh.root.querySelector('[data-vnc-chip="control"]') as HTMLElement
    expect(control.className).toContain('text-green')
  })
  it('reopening after flipping to view restores control mode', async () => {
    const sh = await openWin11()
    const control = sh.root.querySelector('[data-vnc-chip="control"]') as HTMLElement
    control.click()
    expect(instances()[0].viewOnly).toBe(true)
    sh.open(NAS)
    await vi.waitFor(() => expect(instances()).toHaveLength(2))
    expect(instances()[1].viewOnly).toBe(false)
    expect(
      (sh.root.querySelector('[data-vnc-chip="control"]') as HTMLElement).className,
    ).toContain('text-green')
  })
  it('dials wss for the VNC socket on an https page', async () => {
    vi.stubGlobal('location', { protocol: 'https:', host: 'servere5.ts.net' })
    expect(location.protocol).toBe('https:')
    const sheet = mount()
    sheet.open(WIN11)
    await vi.waitFor(() => expect(instances()).toHaveLength(1))
    expect(instances()[0].url).toBe('wss://servere5.ts.net/wui/vnc/win11')
  })
  // QEMU's VNC reverse keymap drops Shift for punctuation (':' arrives as
  // ';'). Shifted ASCII is therefore sent as a composed sequence:
  // Shift down, base key, base up, Shift up.
  it.each<[string, number]>([
    [':', 0x3b],
    ['?', 0x2f],
    ['A', 0x61],
    ['~', 0x60],
    ['@', 0x32],
    ['Z', 0x7a],
  ])('typing %s composes shift + the US-layout base key', async (ch, base) => {
    const sheet = await openWin11()
    const kbd = sheet.root.querySelector('[data-vnc-kbd-input]') as HTMLTextAreaElement
    const inst = instances()[0]
    inst.sentKeys = []
    kbd.dispatchEvent(new InputEvent('input', { data: ch }))
    expect(inst.sentKeys).toEqual([
      { keysym: 0xffe1, down: true },
      { keysym: base, down: true },
      { keysym: base, down: false },
      { keysym: 0xffe1, down: false },
    ])
  })
  it('unshifted ASCII sends a plain pair — no shift composition', async () => {
    const sheet = await openWin11()
    const kbd = sheet.root.querySelector('[data-vnc-kbd-input]') as HTMLTextAreaElement
    const inst = instances()[0]
    inst.sentKeys = []
    kbd.dispatchEvent(new InputEvent('input', { data: '1' }))
    expect(inst.sentKeys).toEqual([
      { keysym: 0x31, down: true },
      { keysym: 0x31, down: false },
    ])
  })

  it('IME overlay: a missing content attribute reads as empty, not as filler', async () => {
    const meta = document.createElement('meta')
    meta.setAttribute('name', 'viewport')
    document.head.appendChild(meta)
    try {
      const sheet = mount()
      sheet.open(WIN11)
      expect(meta.getAttribute('content')).toBe(', interactive-widget=overlays-content')
      await vi.waitFor(() => expect(instances()).toHaveLength(1))
    } finally {
      meta.remove()
    }
  })

  it('IME overlay: a second open neither strips nor duplicates the key', async () => {
    const meta = document.createElement('meta')
    meta.setAttribute('name', 'viewport')
    meta.setAttribute('content', 'width=device-width')
    document.head.appendChild(meta)
    try {
      const sheet = mount()
      sheet.open(WIN11)
      sheet.open(NAS)
      // Opening is not toggling — the key must remain appended exactly once.
      expect(meta.getAttribute('content')).toBe(
        'width=device-width, interactive-widget=overlays-content',
      )
      await vi.waitFor(() => expect(instances()).toHaveLength(1))
    } finally {
      meta.remove()
    }
  })

  it('IME overlay: closing when the key was never added leaves the meta untouched', () => {
    const meta = document.createElement('meta')
    meta.setAttribute('name', 'viewport')
    meta.setAttribute('content', 'width=device-width')
    document.head.appendChild(meta)
    try {
      const sheet = mount()
      sheet.close()
      expect(meta.getAttribute('content')).toBe('width=device-width')
    } finally {
      meta.remove()
    }
  })

  it('chip clicks before the first open cannot start a connect', async () => {
    const sheet = mount()
    ;(sheet.root.querySelector('[data-vnc-chip="view"]') as HTMLElement).click()
    // No device is configured yet — the guard must suppress every connect
    // side effect, including the synchronous latency placeholder.
    expect((sheet.root.querySelector('[data-vnc-latency]') as HTMLElement).textContent).toBe('')
    await flushMicrotasks()
    expect(instances()).toHaveLength(0)
  })

  it('a live probe rejection clears the latency label', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => {
        throw new Error('probe refused')
      }),
    )
    const sheet = mount()
    sheet.open(WIN11)
    const label = sheet.root.querySelector('[data-vnc-latency]') as HTMLElement
    // Stale ms numbers lie — a failed probe must leave no number behind.
    await vi.waitFor(() => expect(label.textContent).toBe(''))
  })

  it('reconnecting drops the previous session canvas before the new one lands', async () => {
    const sheet = await openWin11()
    instances()[0].fire('disconnect', { clean: false })
    ;(sheet.root.querySelector('[data-vnc-chip="view"]') as HTMLElement).click()
    const screenEl = sheet.root.querySelector('[data-vnc-screen]') as HTMLElement
    // Two stacked canvases would double-render remote pixels.
    expect(screenEl.querySelectorAll('canvas')).toHaveLength(0)
    await vi.waitFor(() => expect(instances()).toHaveLength(2))
    expect(screenEl.querySelectorAll('canvas')).toHaveLength(1)
  })

  it('the latency label holds the in-flight placeholder while connecting', async () => {
    const sheet = mount()
    sheet.open(WIN11)
    expect((sheet.root.querySelector('[data-vnc-latency]') as HTMLElement).textContent).toBe('…')
    await vi.waitFor(() => expect(instances()).toHaveLength(1))
  })

  it('a load settling after close-and-reopen constructs exactly one session', async () => {
    let releaseFirst!: (cls: unknown) => void
    vi.mocked(loadRFB).mockImplementationOnce(
      () =>
        new Promise((res) => {
          releaseFirst = res
        }),
    )
    const sheet = mount()
    sheet.open(WIN11)
    sheet.close()
    sheet.open(NAS)
    await vi.waitFor(() => expect(instances()).toHaveLength(1))
    // The close bumped the sequence; the stale load resolving now must hit
    // the seq guard — otherwise one device ends up with two live sessions.
    releaseFirst(await loadRFB())
    await flushMicrotasks()
    expect(instances()).toHaveLength(1)
  })

  it('the release mouseup bubbles up to the screen element', async () => {
    const sheet = await openWin11()
    const seen: number[] = []
    ;(sheet.root.querySelector('[data-vnc-screen]') as HTMLElement).addEventListener(
      'mouseup',
      (e) => seen.push((e as MouseEvent).button),
    )
    ;(sheet.root.querySelector('[data-vnc-chip="control"]') as HTMLElement).click()
    // noVNC's own handlers sit on the screen — a non-bubbling synthetic
    // release would be invisible to them and the drag would stick.
    expect(seen).toEqual([0])
  })

  it('re-entering control dispatches no second release mouseup', async () => {
    const sheet = await openWin11()
    const inst = instances()[0]
    let mouseups = 0
    inst.canvas.addEventListener('mouseup', () => mouseups++)
    const chip = sheet.root.querySelector('[data-vnc-chip="control"]') as HTMLElement
    chip.click()
    chip.click()
    // Only leaving control needs the release: entering control would
    // dispatch behind the viewOnly guard, where noVNC drops it.
    expect(mouseups).toBe(1)
  })

  it('the keyboard button toggles the capture off when it already holds focus', async () => {
    const sheet = await openWin11()
    const kbd = sheet.root.querySelector('[data-vnc-kbd-input]') as HTMLTextAreaElement
    const btn = sheet.root.querySelector('[data-vnc-keyboard]') as HTMLElement
    btn.click()
    expect(document.activeElement).toBe(kbd)
    btn.click()
    expect(document.activeElement).not.toBe(kbd)
    expect(btn.className).toContain('text-t2')
  })

  it('special keydowns are forwarded and default-prevented; ordinary keys are ignored', async () => {
    const sheet = await openWin11()
    const kbd = sheet.root.querySelector('[data-vnc-kbd-input]') as HTMLTextAreaElement
    const inst = instances()[0]
    inst.sentKeys = []
    for (const key of ['Enter', 'Backspace', 'CapsLock'] as const) {
      const ev = new KeyboardEvent('keydown', { key, cancelable: true })
      kbd.dispatchEvent(ev)
      // The capture textarea must never keep a raw copy of a special key —
      // the forwarded keysym is the only one that reaches the guest.
      expect(ev.defaultPrevented).toBe(true)
    }
    expect(inst.sentKeys).toEqual([
      { keysym: 0xff0d, down: true },
      { keysym: 0xff0d, down: false },
      { keysym: 0xff08, down: true },
      { keysym: 0xff08, down: false },
      { keysym: 0xffe5, down: true },
      { keysym: 0xffe5, down: false },
    ])
    const plain = new KeyboardEvent('keydown', { key: 'a', cancelable: true })
    kbd.dispatchEvent(plain)
    // Printables ride the input event — a keydown fallback shaped like the
    // CapsLock branch would flip the guest lock on every keystroke.
    expect(plain.defaultPrevented).toBe(false)
    expect(inst.sentKeys).toHaveLength(6)
  })

  // 组合期的 Backspace/Enter 编辑的是本地拼音串，转发会给远程机器每个
  // 拼音编辑键都注入幽灵按键。
  it('special keydowns during IME composition are not forwarded; plain CapsLock still is', async () => {
    const sheet = await openWin11()
    const kbd = sheet.root.querySelector('[data-vnc-kbd-input]') as HTMLTextAreaElement
    const inst = instances()[0]
    inst.sentKeys = []
    for (const key of ['Enter', 'Backspace', 'CapsLock'] as const) {
      const ev = new KeyboardEvent('keydown', { key, cancelable: true, isComposing: true })
      kbd.dispatchEvent(ev)
      expect(ev.defaultPrevented).toBe(false)
    }
    expect(inst.sentKeys).toEqual([])
    const caps = new KeyboardEvent('keydown', { key: 'CapsLock', cancelable: true })
    kbd.dispatchEvent(caps)
    expect(caps.defaultPrevented).toBe(true)
    expect(inst.sentKeys).toEqual([
      { keysym: 0xffe5, down: true },
      { keysym: 0xffe5, down: false },
    ])
  })

  it('the non-ASCII toast fades back out on its timer', async () => {
    const sheet = await openWin11()
    const kbd = sheet.root.querySelector('[data-vnc-kbd-input]') as HTMLTextAreaElement
    const toast = sheet.root.querySelector('[data-vnc-toast]') as HTMLElement
    vi.useFakeTimers()
    try {
      kbd.dispatchEvent(new InputEvent('input', { data: '你' }))
      expect(toast.classList.contains('opacity-0')).toBe(false)
      vi.advanceTimersByTime(2500)
      // A toast that never fades covers the remote view for good.
      expect(toast.classList.contains('opacity-0')).toBe(true)
    } finally {
      vi.useRealTimers()
    }
  })

  it('printable ASCII — shifted, plain, and DEL — sends keys without the toast', async () => {
    const sheet = await openWin11()
    const kbd = sheet.root.querySelector('[data-vnc-kbd-input]') as HTMLTextAreaElement
    const toast = sheet.root.querySelector('[data-vnc-toast]') as HTMLElement
    const inst = instances()[0]
    inst.sentKeys = []
    for (const ch of [':', '1', '\u007f']) kbd.dispatchEvent(new InputEvent('input', { data: ch }))
    // DEL (U+007F) is the boundary: ASCII, so it is forwardable as-is —
    // treating it as IME text would strand the Delete key.
    expect(inst.sentKeys).toEqual([
      { keysym: 0xffe1, down: true },
      { keysym: 0x3b, down: true },
      { keysym: 0x3b, down: false },
      { keysym: 0xffe1, down: false },
      { keysym: 0x31, down: true },
      { keysym: 0x31, down: false },
      { keysym: 0x7f, down: true },
      { keysym: 0x7f, down: false },
    ])
    expect(toast.classList.contains('opacity-0')).toBe(true)
    expect(toast.textContent).toBe('')
  })

  it('the fallback maximize reflects its state on the chip', async () => {
    const sheet = await openWin11()
    const chip = sheet.root.querySelector('[data-vnc-chip="fullscreen"]') as HTMLElement
    chip.click()
    expect(chip.className).toContain('text-green')
    chip.click()
    expect(chip.className).toContain('text-t2')
  })

  it('document fullscreenchange lights the chip only for this sheet', async () => {
    const sheet = await openWin11()
    const chip = sheet.root.querySelector('[data-vnc-chip="fullscreen"]') as HTMLElement
    const sheetEl = sheet.root.querySelector('[data-vnc-sheet]') as HTMLElement
    const foreign = document.createElement('div')
    const setFS = (el: Element | null) =>
      Object.defineProperty(document, 'fullscreenElement', { get: () => el, configurable: true })
    try {
      expect(chip.className).toContain('text-t2')
      setFS(sheetEl)
      document.dispatchEvent(new Event('fullscreenchange'))
      expect(chip.className).toContain('text-green')
      setFS(null)
      document.dispatchEvent(new Event('fullscreenchange'))
      expect(chip.className).toContain('text-t2')
      // Another element going fullscreen must not light this sheet's chip.
      setFS(foreign)
      document.dispatchEvent(new Event('fullscreenchange'))
      expect(chip.className).toContain('text-t2')
    } finally {
      Reflect.deleteProperty(document, 'fullscreenElement')
    }
  })

  it('closing exits fullscreen only when this sheet is the fullscreen element', async () => {
    const sheet = await openWin11()
    const sheetEl = sheet.root.querySelector('[data-vnc-sheet]') as HTMLElement
    const exit = vi.fn()
    Object.defineProperty(document, 'exitFullscreen', { value: exit, configurable: true })
    const setFS = (el: Element | null) =>
      Object.defineProperty(document, 'fullscreenElement', { get: () => el, configurable: true })
    try {
      setFS(sheetEl)
      sheet.close()
      expect(exit).toHaveBeenCalledTimes(1)
      // A foreign element's fullscreen must survive this sheet closing.
      setFS(document.createElement('div'))
      sheet.open(NAS)
      await vi.waitFor(() => expect(instances()).toHaveLength(2))
      sheet.close()
      expect(exit).toHaveBeenCalledTimes(1)
      setFS(null)
      sheet.open(WIN11)
      await vi.waitFor(() => expect(instances()).toHaveLength(3))
      sheet.close()
      expect(exit).toHaveBeenCalledTimes(1)
    } finally {
      Reflect.deleteProperty(document, 'fullscreenElement')
      Reflect.deleteProperty(document, 'exitFullscreen')
    }
  })

  it('fullscreen calls tolerate absent browser APIs without throwing', async () => {
    const sheet = await openWin11()
    const sheetEl = sheet.root.querySelector('[data-vnc-sheet]') as HTMLElement
    const errors: string[] = []
    const onErr = (e: Event) => errors.push(String((e as ErrorEvent).message))
    window.addEventListener('error', onErr)
    Object.defineProperty(document, 'fullscreenEnabled', { value: true, configurable: true })
    try {
      // Native path on a WebView without fullscreen support: every optional
      // call must silently no-op, never surface an error event.
      ;(sheet.root.querySelector('[data-vnc-chip="fullscreen"]') as HTMLElement).click()
      Object.defineProperty(document, 'fullscreenElement', { get: () => sheetEl, configurable: true })
      ;(sheet.root.querySelector('[data-vnc-chip="fullscreen"]') as HTMLElement).click()
      sheet.close()
      await flushMicrotasks()
      expect(errors).toEqual([])
    } finally {
      window.removeEventListener('error', onErr)
      Reflect.deleteProperty(document, 'fullscreenElement')
      Reflect.deleteProperty(document, 'fullscreenEnabled')
    }
  })

  it('reopening resets keyboard capture focus, value, and both toggled chips', async () => {
    const sheet = await openWin11()
    const kbd = sheet.root.querySelector('[data-vnc-kbd-input]') as HTMLTextAreaElement
    const kbdBtn = sheet.root.querySelector('[data-vnc-keyboard]') as HTMLElement
    const fsChip = sheet.root.querySelector('[data-vnc-chip="fullscreen"]') as HTMLElement
    kbdBtn.click()
    expect(document.activeElement).toBe(kbd)
    // The explicit blur is the only one that fires an event: the re-parenting
    // in connect() resets focus silently, so the count pins the open-path blur.
    let blurs = 0
    kbd.addEventListener('blur', () => blurs++)
    kbd.value = 'stale'
    fsChip.click()
    sheet.open(NAS)
    // A fresh open is a clean slate: no leftover focus, text, maximize, or
    // lit chips leaking in from the previous session.
    expect(blurs).toBe(1)
    expect(document.activeElement).not.toBe(kbd)
    expect(kbd.value).toBe('')
    expect(kbdBtn.className).toContain('text-t2')
    expect(fsChip.className).toContain('text-t2')
    await vi.waitFor(() => expect(instances()).toHaveLength(2))
  })
})

describe('createVNCSheet — close leaves no stale session', () => {
  beforeEach(() => {
    instances().length = 0
    localStorage.removeItem('gbot-language')
    initLocale()
    stubTestEndpoint({ ok: true, latencyMs: 12 })
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    localStorage.removeItem('gbot-language')
    initLocale()
    document.body.innerHTML = ''
  })
  function mount() {
    const sheet = createVNCSheet()
    document.body.appendChild(sheet.root)
    return sheet
  }
  async function openWin11() {
    const sheet = mount()
    sheet.open(WIN11)
    await vi.waitFor(() => expect(instances()).toHaveLength(1))
    return sheet
  }

  it('a chip tap after close cannot silently reconnect the closed session', async () => {
    const sheet = await openWin11()
    sheet.close()
    await flushMicrotasks()
    const chip = sheet.root.querySelector('[data-vnc-chip="control"]') as HTMLElement
    chip.click()
    await flushMicrotasks()
    expect(instances()).toHaveLength(1)
  })

  it('closing with the keyboard open clears the keyboard chip for the next open', async () => {
    const sheet = await openWin11()
    const kbdChip = sheet.root.querySelector('[data-i18n-title="rdChipKeyboard"]') as HTMLElement
    const input = sheet.root.querySelector('[data-vnc-kbd-input]') as HTMLInputElement
    kbdChip.click()
    await vi.waitFor(() => { if (document.activeElement !== input) throw new Error('not focused') })
    sheet.close()
    sheet.open(WIN11)
    expect(kbdChip.className).not.toContain('text-green')
  })
})
