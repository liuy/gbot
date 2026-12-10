// ui.js unit tests: the single session's frame handling, sizing, touch
// scrolling and cleanup, with the vendored xterm bundle mocked (the real one
// cannot open() in jsdom). The module is re-imported per test so the mock's
// instance lists and the ResizeObserver stub start clean.
import { afterEach, describe, expect, it, vi } from 'vitest'

const { FakeTerminal, FakeFit } = vi.hoisted(() => {
  class FakeTerminal {
    static instances: FakeTerminal[] = []
    static dataCbs: Array<(s: string) => void> = []
    options: Record<string, unknown>
    element: HTMLElement | null = null
    writes: Uint8Array[] = []
    cols = 80
    rows = 23
    disposed = 0
    focused = 0
    addon: unknown = null
    scrollLines = vi.fn()
    paste = vi.fn()
    // Mutable selection for the clipboard-handler tests; '' = no selection.
    selection = ''
    // The single handler attachCustomKeyEventHandler registers; tests drive
    // it directly with synthetic KeyboardEvents.
    customKeyHandler: ((e: KeyboardEvent) => boolean) | null = null
    buffer = { active: { ydisp: 0, ybase: 500 } }
    constructor(options: Record<string, unknown>) {
      this.options = options
      FakeTerminal.instances.push(this)
    }
    loadAddon(a: { activate?(term: FakeTerminal): void }) {
      this.addon = a
      a.activate?.(this)
    }
    open(parent: HTMLElement) {
      this.element = parent
      // xterm's screen element: 23 rows of 20px, for the touch scroll's
      // row-height measure.
      const screen = document.createElement('div')
      screen.className = 'xterm-screen'
      screen.getBoundingClientRect = () => ({ height: 460 }) as DOMRect
      parent.append(screen)
    }
    write(data: Uint8Array) {
      this.writes.push(new Uint8Array(data))
    }
    resize(cols: number, rows: number) {
      this.cols = cols
      this.rows = rows
    }
    dispose() {
      this.disposed++
    }
    focus() {
      this.focused++
    }
    onData(cb: (s: string) => void) {
      FakeTerminal.dataCbs.push(cb)
    }
    attachCustomKeyEventHandler(cb: (e: KeyboardEvent) => boolean) {
      this.customKeyHandler = cb
    }
    hasSelection() {
      return this.selection !== ''
    }
    getSelection() {
      return this.selection
    }
    clearSelection() {
      this.selection = ''
    }
  }
  class FakeFit {
    static instances: FakeFit[] = []
    // Set by a test to stand in for proposeDimensions; null = no measuring.
    static propose: (() => { cols: number; rows: number }) | null = null
    term: FakeTerminal | null = null
    fits = 0
    constructor() {
      FakeFit.instances.push(this)
    }
    activate(term: FakeTerminal) {
      this.term = term
    }
    fit() {
      this.fits++
      if (FakeFit.propose && this.term) {
        const d = FakeFit.propose()
        this.term.resize(d.cols, d.rows)
      }
    }
  }
  return { FakeTerminal, FakeFit }
})

vi.mock('../../plugins-terminal/assets/xterm.js', () => ({
  css: '.xterm{}',
  Terminal: FakeTerminal,
  FitAddon: FakeFit,
}))

class FakeRO {
  static instances: FakeRO[] = []
  cb: () => void
  observed: Element[] = []
  disconnected = 0
  constructor(cb: () => void) {
    this.cb = cb
    FakeRO.instances.push(this)
  }
  observe(el: Element) {
    this.observed.push(el)
  }
  disconnect() {
    this.disconnected++
  }
}

type MockTool = ReturnType<typeof vi.fn>
interface ChannelStub {
  sendLog: Uint8Array[]
  send: (bytes: Uint8Array) => void
  setOnMessage: MockTool
  setOnClose: MockTool
  close: MockTool
  message: ((data: Uint8Array) => void) | null
  closeCb: (() => void) | null
}
interface CtxStub {
  openChannel: MockTool
  close: MockTool
  headerSlot: MockTool
  setFullscreen: MockTool
  slot: HTMLElement
  dot: HTMLElement
}
const encoder = new TextEncoder()
const decoder = new TextDecoder()

function makeChannel(): ChannelStub {
  const channel: ChannelStub = {
    sendLog: [],
    send: (bytes: Uint8Array) => {
      channel.sendLog.push(bytes)
    },
    setOnMessage: vi.fn(),
    setOnClose: vi.fn(),
    close: vi.fn(),
    message: null,
    closeCb: null,
  }
  channel.setOnMessage.mockImplementation((cb: (data: Uint8Array) => void) => {
    channel.message = cb
  })
  channel.setOnClose.mockImplementation((cb: () => void) => {
    channel.closeCb = cb
  })
  return channel
}

// Twin of the host bar (plugin_host.ts): title + status dot + slot (the
// flex-1 region) + ✕, so the module's dot shape guard finds a real sibling.
function makeCtx(channel: ChannelStub): CtxStub {
  const slot = document.createElement('span')
  slot.className = 'flex items-center flex-1 min-w-0'
  const bar = document.createElement('div')
  const title = document.createElement('span')
  title.textContent = 'terminal'
  const dot = document.createElement('span')
  dot.className = 'h-[4px] w-[4px] shrink-0 rounded-full bg-t3'
  const close = document.createElement('span')
  close.textContent = '✕'
  bar.append(title, dot, slot, close)
  document.body.append(bar)
  return { openChannel: vi.fn(() => channel), close: vi.fn(), headerSlot: vi.fn(() => slot), setFullscreen: vi.fn(() => Promise.resolve()), slot, dot }
}

interface Mounted {
  channel: ChannelStub
  ctx: CtxStub
  cleanup: () => void
  wrap: HTMLElement
  hints: HTMLElement
  term: (typeof FakeTerminal)['prototype']
  sent(): Array<Record<string, unknown>>
  feed(obj: unknown): void
  touch(type: string, ys: number[]): Event
}

async function mountCard(): Promise<Mounted> {
  vi.resetModules()
  FakeTerminal.instances = []
  FakeTerminal.dataCbs = []
  FakeFit.instances = []
  FakeFit.propose = null
  FakeRO.instances = []
  const channel = makeChannel()
  const ctx = makeCtx(channel)
  const container = document.createElement('div')
  document.body.append(container)
  const mod = await import('../../plugins-terminal/ui.js')
  const cleanup = mod.mount(container, ctx)
  const wrap = container.querySelector('.terminal-wrap') as HTMLElement
  const hints = container.firstElementChild!.firstElementChild as HTMLElement
  return {
    channel,
    ctx,
    cleanup,
    wrap,
    hints,
    term: FakeTerminal.instances[0],
    sent: () => channel.sendLog.map((b) => JSON.parse(decoder.decode(b)) as Record<string, unknown>),
    feed: (obj: unknown) => {
      if (!channel.message) throw new Error('channel.onMessage never registered')
      channel.message(encoder.encode(typeof obj === 'string' ? obj : JSON.stringify(obj)))
    },
    // A touch event with one touch per y, as the browser reports them.
    touch: (type, ys) => {
      const ev = new Event(type, { cancelable: true })
      Object.defineProperty(ev, 'touches', { value: ys.map((clientY) => ({ clientY })) })
      wrap.dispatchEvent(ev)
      return ev
    },
  }
}

const count = (frames: Array<Record<string, unknown>>, want: Record<string, unknown>): number =>
  frames.filter((f) => JSON.stringify(f) === JSON.stringify(want)).length

// Drive the mounted custom-key handler with a real KeyboardEvent. Returns
// the handler's verdict and a preventDefault spy: an own paste preventDefaults,
// the insecure-origin native-paste passthrough must not.
function pressKey(m: Mounted, init: KeyboardEventInit & { type?: string }): { result: boolean; prevented: MockTool } {
  const { type = 'keydown', ...keys } = init
  const ev = new KeyboardEvent(type, { cancelable: true, ...keys })
  const prevented = vi.spyOn(ev, 'preventDefault')
  if (!m.term.customKeyHandler) throw new Error('attachCustomKeyEventHandler never registered')
  const result = m.term.customKeyHandler(ev)
  return { result, prevented }
}

// A navigator stub standing in for a secure origin's clipboard API; platform
// is carried over so the mount-time Mac check sees the real jsdom value.
function stubClipboard(clipboard: { writeText?: MockTool; readText?: MockTool }): void {
  vi.stubGlobal('navigator', { platform: navigator.platform, clipboard })
}

describe('terminal ui.js', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
    document.head.innerHTML = ''
    document.body.innerHTML = ''
  })

  it('mount opens one session on the terminal channel, puts only the fullscreen toggle in the host slot and pins the terminal', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    expect(m.ctx.openChannel).toHaveBeenCalledTimes(1)
    expect(m.ctx.openChannel).toHaveBeenCalledWith('terminal')
    // The bar is the host's (title • ✕): the slot holds the toggle alone.
    expect(m.ctx.slot.className).toBe('flex items-center flex-1 min-w-0')
    expect(m.ctx.slot.children.length).toBe(1)
    expect(m.sent()).toEqual([{ type: 'open', cols: 80, rows: 24 }])
    expect(FakeTerminal.instances.length).toBe(1)
    const opts = m.term.options
    expect(opts.fontFamily).toBe("ui-monospace,'SF Mono',Menlo,Consolas,monospace")
    expect(opts.fontSize).toBe(13)
    expect(opts.lineHeight).toBe(1.35)
    expect(opts.scrollback).toBe(10000)
    // xterm's default step is half the browser's own; see the module header.
    expect(opts.scrollSensitivity).toBe(2)
    expect(opts.overviewRuler).toEqual({ width: 4 })
    expect(opts.cursorBlink).toBe(true)
    expect(opts.theme).toEqual({
      background: '#010409',
      foreground: '#e6edf3',
      cursor: '#e6edf3',
      cursorAccent: '#010409',
      selectionBackground: 'rgba(56,139,253,.4)',
      scrollbarSliderBackground: 'rgba(230,237,243,.45)',
      scrollbarSliderHoverBackground: 'rgba(230,237,243,.6)',
      scrollbarSliderActiveBackground: 'rgba(230,237,243,.7)',
      overviewRulerBorder: 'rgba(0,0,0,0)',
      black: '#484f58',
      red: '#ff7b72',
      green: '#3fb950',
      yellow: '#d29922',
      blue: '#58a6ff',
      magenta: '#bc8cff',
      cyan: '#39c5cf',
      white: '#b1bac4',
      brightBlack: '#6e7681',
      brightRed: '#ffa198',
      brightGreen: '#56d364',
      brightYellow: '#e3b341',
      brightBlue: '#79c0ff',
      brightMagenta: '#d2a8ff',
      brightCyan: '#56d4dd',
      brightWhite: '#dddddd',
    })
    expect(m.ctx.dot.style.background).toBe('var(--color-green)')
    expect(m.ctx.dot.title).toBe('Connected')
    expect(m.wrap.style.backgroundColor).toBe('rgb(1, 4, 9)')
    expect(m.term.element!.className).toBe('terminal-session h-full')
    expect(m.term.element!.parentElement).toBe(m.wrap)
    expect(m.hints.hidden).toBe(true)
    expect(m.wrap.children.length).toBe(1)
    const style = document.head.querySelector('style')!
    expect(style.textContent).toBe(
      '.xterm{}' +
        '.terminal-session .xterm{padding:10px 4px 10px 12px}' +
        '.terminal-session .xterm .xterm-scrollable-element>.scrollbar.vertical{transform:translateX(4px)}' +
        '.terminal-session .xterm .xterm-scrollable-element>.scrollbar.vertical>.slider{border-radius:2px}' +
        '.terminal-fs svg{width:17px;height:17px;display:block}',
    )
    // One observer, on the stable wrap; fitted and focused at mount.
    expect(FakeRO.instances.length).toBe(1)
    expect(FakeRO.instances[0].observed).toEqual([m.wrap])
    expect(FakeFit.instances[0].fits).toBe(1)
    expect(m.term.focused).toBe(1)
  })

  it('out frames are decoded from base64 and written to the terminal; junk is ignored', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    m.feed({ type: 'out', data: 'aGVsbG8=' })
    m.feed('not json')
    m.feed('null')
    m.feed({ type: 'zzz' })
    m.feed({ type: 'out', data: 'eWVz' })
    expect(m.term.writes).toEqual([new Uint8Array([104, 101, 108, 108, 111]), new Uint8Array([121, 101, 115])])
  })

  it('the exit frame closes the card through the host, which is the cleanup that kills nothing more', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    m.feed({ type: 'exit', code: 0 })
    expect(m.ctx.close).toHaveBeenCalledTimes(1)
    expect(m.ctx.close).toHaveBeenCalledWith()
    expect(m.sent()).toEqual([{ type: 'open', cols: 80, rows: 24 }])
  })

  it('an observer frame before ready still ends with the pty resized — and only once per size', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    FakeFit.propose = () => ({ cols: 100, rows: 30 })
    const resize = { type: 'resize', cols: 100, rows: 30 }
    FakeRO.instances[0].cb()
    expect(count(m.sent(), resize)).toBe(1)
    m.feed({ type: 'ready', pty: true })
    expect(count(m.sent(), resize)).toBe(2)
    FakeRO.instances[0].cb()
    expect(count(m.sent(), resize)).toBe(2)
    expect(m.term.cols).toBe(100)
    expect(m.term.rows).toBe(30)
    expect(m.hints.hidden).toBe(true)
  })

  it('a size that changes after ready is pushed once', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    m.feed({ type: 'ready', pty: true })
    FakeFit.propose = () => ({ cols: 120, rows: 40 })
    FakeRO.instances[0].cb()
    expect(count(m.sent(), { type: 'resize', cols: 120, rows: 40 })).toBe(1)
    FakeRO.instances[0].cb()
    expect(count(m.sent(), { type: 'resize', cols: 120, rows: 40 })).toBe(1)
  })

  it('ready with pty:false shows the amber hint', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    m.feed({ type: 'ready', pty: false })
    expect(m.hints.hidden).toBe(false)
    expect(m.hints.querySelector('.text-amber')!.textContent).toBe('No PTY on this host — bash runs without a prompt')
  })

  it('an error frame shows a red hint and keeps the card open', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    m.feed({ type: 'error', error: 'spawn failed' })
    expect(m.hints.hidden).toBe(false)
    const row = m.hints.querySelector('.text-red')!
    expect(row.textContent).toBe('bash: spawn failed')
    expect(m.ctx.close).not.toHaveBeenCalled()
    expect(m.term.disposed).toBe(0)
  })

  it('keyboard input becomes in frames', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    FakeTerminal.dataCbs[0]('ls\r')
    expect(m.sent()).toEqual([
      { type: 'open', cols: 80, rows: 24 },
      { type: 'in', data: 'ls\r' },
    ])
  })

  it('a finger drag scrolls the buffer one row per row of travel and keeps the gesture from the page', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    // 20px rows (FakeTerminal.open): 30px of travel is one row and a
    // half, the half carries into the next move.
    expect(m.touch('touchstart', [300]).defaultPrevented).toBe(false)
    const first = m.touch('touchmove', [290])
    expect(first.defaultPrevented).toBe(true)
    expect(m.term.scrollLines).not.toHaveBeenCalled()
    m.touch('touchmove', [270])
    expect(m.term.scrollLines.mock.calls).toEqual([[1]])
    // Back down the screen, toward older lines: 30px is the carried 10px
    // plus a row.
    m.touch('touchmove', [300])
    expect(m.term.scrollLines.mock.calls).toEqual([[1], [-1]])
    // 30px again: a row, and a half row still carried when the finger lifts.
    m.touch('touchmove', [330])
    expect(m.term.scrollLines.mock.calls).toEqual([[1], [-1], [-1]])
    // A new gesture starts from zero carry, not that half row: 10px is half
    // a row here too, not the leftover plus this one.
    m.touch('touchend', [])
    m.touch('touchstart', [100])
    m.touch('touchmove', [110])
    expect(m.term.scrollLines.mock.calls).toEqual([[1], [-1], [-1]])
    m.touch('touchmove', [130])
    expect(m.term.scrollLines.mock.calls).toEqual([[1], [-1], [-1], [-1]])
    expect(m.sent().filter((f) => f.type !== 'open')).toEqual([])
  })

  it('a gesture with a second finger is left to the browser for good; so is one without a row measure', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    expect(m.touch('touchstart', [300, 200]).defaultPrevented).toBe(false)
    const two = m.touch('touchmove', [280, 200])
    expect(two.defaultPrevented).toBe(false)
    // One finger left: still nothing — the gesture is over for us.
    const one = m.touch('touchmove', [200])
    expect(one.defaultPrevented).toBe(false)
    expect(m.term.scrollLines).not.toHaveBeenCalled()
    m.touch('touchend', [])
    // touchcancel ends a gesture the same way.
    m.touch('touchstart', [300])
    m.touch('touchcancel', [])
    const after = m.touch('touchmove', [200])
    expect(after.defaultPrevented).toBe(false)
    expect(m.term.scrollLines).not.toHaveBeenCalled()
    // A drag outside a gesture is not ours either.
    const stray = m.touch('touchmove', [100])
    expect(stray.defaultPrevented).toBe(false)
    // No screen to measure: nothing to scroll by, so nothing is claimed.
    m.term.element!.querySelector('.xterm-screen')!.remove()
    m.touch('touchstart', [300])
    const noRows = m.touch('touchmove', [200])
    expect(noRows.defaultPrevented).toBe(false)
    expect(m.term.scrollLines).not.toHaveBeenCalled()
  })

  it('the fullscreen toggle in the slot flips its on-state and drives ctx.setFullscreen', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    const btn = m.ctx.slot.firstElementChild as HTMLButtonElement
    expect(btn.tagName).toBe('BUTTON')
    expect(btn.type).toBe('button')
    expect(btn.title).toBe('Fullscreen')
    expect(btn.className).toBe(
      'terminal-fs flex items-center justify-center w-[34px] h-[34px] rounded-lg cursor-pointer select-none shrink-0 text-t3 hover:text-t2',
    )
    expect(btn.querySelector('svg path')!.getAttribute('d')).toBe('M8 3H5a2 2 0 0 0-2 2v3')
    expect(btn.getAttribute('aria-label')).toBe('Fullscreen')
    expect(m.ctx.setFullscreen).not.toHaveBeenCalled()
    btn.click()
    await Promise.resolve()
    await Promise.resolve()
    expect(m.ctx.setFullscreen).toHaveBeenCalledTimes(1)
    expect(m.ctx.setFullscreen).toHaveBeenLastCalledWith(true)
    expect(btn.className).toBe(
      'terminal-fs flex items-center justify-center w-[34px] h-[34px] rounded-lg cursor-pointer select-none shrink-0 text-t1 bg-ink3',
    )
    expect(btn.title).toBe('Exit fullscreen')
    expect(btn.getAttribute('aria-label')).toBe('Exit fullscreen')
    // The click leaves the focus on the button (Enter/Space would toggle
    // again, and keystrokes never reach the pty): the terminal is refocused
    // once the toggle's promise chain has settled.
    expect(m.term.focused).toBe(2)
    btn.click()
    await Promise.resolve()
    await Promise.resolve()
    expect(m.ctx.setFullscreen).toHaveBeenLastCalledWith(false)
    expect(btn.title).toBe('Fullscreen')
    expect(btn.className).toContain('text-t3 hover:text-t2')
    expect(m.term.focused).toBe(3)
  })

  it('a refused browser fullscreen puts the toggle back', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    const btn = m.ctx.slot.firstElementChild as HTMLButtonElement
    m.ctx.setFullscreen.mockImplementationOnce(() => Promise.reject(new Error('refused')))
    btn.click()
    expect(btn.title).toBe('Exit fullscreen')
    await Promise.resolve()
    await Promise.resolve()
    expect(btn.title).toBe('Fullscreen')
    expect(btn.className).toContain('text-t3 hover:text-t2')
    expect(m.ctx.setFullscreen).toHaveBeenCalledTimes(1)
    // Refused or granted, the focus comes back from the button.
    expect(m.term.focused).toBe(2)
  })

  it('the fullscreenchange that announces the entry keeps the toggle on', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    const btn = m.ctx.slot.firstElementChild as HTMLButtonElement
    btn.click()
    await Promise.resolve()
    expect(btn.title).toBe('Exit fullscreen')
    // The document's fullscreen element is set: the event is the entry's,
    // not an exit's.
    const saved = Object.getOwnPropertyDescriptor(document, 'fullscreenElement')
    Object.defineProperty(document, 'fullscreenElement', { value: document.createElement('div'), configurable: true })
    try {
      document.dispatchEvent(new Event('fullscreenchange'))
      expect(btn.title).toBe('Exit fullscreen')
    } finally {
      if (saved) Object.defineProperty(document, 'fullscreenElement', saved)
      else delete (document as unknown as Record<string, unknown>).fullscreenElement
    }
  })

  it('the browser leaving fullscreen by itself resets the toggle; cleanup drops the listener', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    const btn = m.ctx.slot.firstElementChild as HTMLButtonElement
    btn.click()
    await Promise.resolve()
    expect(btn.title).toBe('Exit fullscreen')
    document.dispatchEvent(new Event('fullscreenchange'))
    expect(btn.title).toBe('Fullscreen')
    expect(m.ctx.setFullscreen).toHaveBeenCalledTimes(1)
    btn.click()
    await Promise.resolve()
    expect(btn.title).toBe('Exit fullscreen')
    // After cleanup the document listener is gone: the toggle keeps its state.
    m.cleanup()
    document.dispatchEvent(new Event('fullscreenchange'))
    expect(btn.title).toBe('Exit fullscreen')
  })

  it('channel close paints the dot red', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    m.channel.closeCb!()
    expect(m.ctx.dot.style.background).toBe('var(--color-red)')
    expect(m.ctx.dot.title).toBe('Disconnected')
  })

  it('cleanup disposes the terminal, the observer, the style and the channel; late frames and input are ignored', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    m.cleanup()
    expect(m.term.disposed).toBe(1)
    expect(m.channel.close).toHaveBeenCalledTimes(1)
    expect(FakeRO.instances[0].disconnected).toBe(1)
    expect(document.head.querySelector('style')).toBeNull()
    m.feed({ type: 'out', data: 'aGVsbG8=' })
    m.feed({ type: 'exit', code: 0 })
    FakeTerminal.dataCbs[0]('late')
    FakeRO.instances[0].cb()
    expect(m.term.writes).toEqual([])
    expect(m.ctx.close).not.toHaveBeenCalled()
    expect(m.channel.sendLog.length).toBe(1)
  })

  it('a dot that is not the slot\'s rounded sibling is not painted', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const channel = makeChannel()
    const ctx = makeCtx(channel)
    ctx.dot.className = 'h-[4px] w-[4px] shrink-0'
    const container = document.createElement('div')
    document.body.append(container)
    const mod = await import('../../plugins-terminal/ui.js')
    mod.mount(container, ctx)
    expect(ctx.dot.style.background).toBe('')
    expect(ctx.dot.title).toBe('')
    channel.closeCb!()
    expect(ctx.dot.style.background).toBe('')
  })

  it('a keyup never reaches the clipboard handler\'s branches', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const writeText = vi.fn()
    stubClipboard({ writeText })
    const m = await mountCard()
    m.term.selection = 'stale drag'
    // A selection plus a broken type guard would copy here.
    const up = pressKey(m, { type: 'keyup', key: 'c', ctrlKey: true })
    expect(up.result).toBe(true)
    expect(writeText).not.toHaveBeenCalled()
  })

  it('Ctrl+C without a selection is SIGINT: xterm keeps the key', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const m = await mountCard()
    expect(m.term.hasSelection()).toBe(false)
    const down = pressKey(m, { key: 'c', ctrlKey: true })
    expect(down.result).toBe(true)
    expect(down.prevented).not.toHaveBeenCalled()
  })

  it('Ctrl+C with a selection copies exactly it, clears the selection and swallows the key', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const writeText = vi.fn().mockResolvedValue(undefined)
    stubClipboard({ writeText })
    const m = await mountCard()
    m.term.selection = 'hello'
    const down = pressKey(m, { key: 'c', ctrlKey: true })
    expect(down.result).toBe(false)
    expect(writeText).toHaveBeenCalledTimes(1)
    expect(writeText).toHaveBeenCalledWith('hello')
    expect(m.term.hasSelection()).toBe(false)
    expect(m.term.getSelection()).toBe('')
  })

  it('CapsLock lands on the same branches: Ctrl+C (C) copies and Ctrl+V (V) pastes', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const writeText = vi.fn().mockResolvedValue(undefined)
    const readText = vi.fn().mockResolvedValue('clip')
    stubClipboard({ writeText, readText })
    const m = await mountCard()
    m.term.selection = 'sel1'
    const c = pressKey(m, { key: 'C', ctrlKey: true })
    expect(c.result).toBe(false)
    expect(writeText).toHaveBeenCalledTimes(1)
    expect(writeText).toHaveBeenCalledWith('sel1')
    const v = pressKey(m, { key: 'V', ctrlKey: true })
    expect(v.result).toBe(false)
    await Promise.resolve()
    await Promise.resolve()
    expect(readText).toHaveBeenCalledTimes(1)
    expect(m.term.paste).toHaveBeenCalledTimes(1)
    expect(m.term.paste).toHaveBeenCalledWith('clip')
  })

  it('Ctrl+Shift+C and Ctrl+Shift+V pass through untouched (no Ctrl+Shift support)', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const writeText = vi.fn().mockResolvedValue(undefined)
    const readText = vi.fn().mockResolvedValue('clip')
    stubClipboard({ writeText, readText })
    const m = await mountCard()
    m.term.selection = 'sel'
    // Shift arrives as the capital keys, as a real browser reports them.
    expect(pressKey(m, { key: 'C', ctrlKey: true, shiftKey: true }).result).toBe(true)
    expect(pressKey(m, { key: 'V', ctrlKey: true, shiftKey: true }).result).toBe(true)
    expect(writeText).not.toHaveBeenCalled()
    expect(readText).not.toHaveBeenCalled()
    expect(m.term.paste).not.toHaveBeenCalled()
    expect(m.term.getSelection()).toBe('sel')
  })

  it('Ctrl+Alt and Meta combos pass through untouched', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const writeText = vi.fn().mockResolvedValue(undefined)
    const readText = vi.fn().mockResolvedValue('clip')
    stubClipboard({ writeText, readText })
    const m = await mountCard()
    m.term.selection = 'sel'
    expect(pressKey(m, { key: 'c', ctrlKey: true, altKey: true }).result).toBe(true)
    expect(pressKey(m, { key: 'v', ctrlKey: true, altKey: true }).result).toBe(true)
    expect(pressKey(m, { key: 'c', metaKey: true }).result).toBe(true)
    expect(pressKey(m, { key: 'v', metaKey: true }).result).toBe(true)
    expect(writeText).not.toHaveBeenCalled()
    expect(readText).not.toHaveBeenCalled()
    expect(m.term.paste).not.toHaveBeenCalled()
    expect(m.term.getSelection()).toBe('sel')
  })

  it('on Mac the handler short-circuits: even Ctrl+C with a selection stays xterm\'s', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const writeText = vi.fn().mockResolvedValue(undefined)
    const readText = vi.fn().mockResolvedValue('clip')
    // Before mount: the Mac check reads navigator.platform once, at mount.
    vi.stubGlobal('navigator', { platform: 'MacIntel', clipboard: { writeText, readText } })
    const m = await mountCard()
    m.term.selection = 'stale drag'
    expect(pressKey(m, { key: 'c', ctrlKey: true }).result).toBe(true)
    expect(pressKey(m, { key: 'v', ctrlKey: true }).result).toBe(true)
    expect(writeText).not.toHaveBeenCalled()
    expect(readText).not.toHaveBeenCalled()
    expect(m.term.paste).not.toHaveBeenCalled()
  })

  it('Ctrl+V on a secure origin preventDefaults and pastes the clipboard through term.paste', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const readText = vi.fn().mockResolvedValue('pwd ')
    stubClipboard({ readText })
    const m = await mountCard()
    const down = pressKey(m, { key: 'v', ctrlKey: true })
    expect(down.result).toBe(false)
    // Our own paste claims the key: the browser's native paste must not
    // double-fire alongside it.
    expect(down.prevented).toHaveBeenCalledTimes(1)
    await Promise.resolve()
    await Promise.resolve()
    expect(readText).toHaveBeenCalledTimes(1)
    expect(m.term.paste).toHaveBeenCalledTimes(1)
    expect(m.term.paste).toHaveBeenCalledWith('pwd ')
  })

  it('an empty clipboard text pastes nothing', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const readText = vi.fn().mockResolvedValue('')
    stubClipboard({ readText })
    const m = await mountCard()
    const down = pressKey(m, { key: 'V', ctrlKey: true })
    expect(down.result).toBe(false)
    expect(down.prevented).toHaveBeenCalledTimes(1)
    await Promise.resolve()
    await Promise.resolve()
    expect(m.term.paste).not.toHaveBeenCalled()
  })

  it('Ctrl+C on an insecure origin stages the selection through a throwaway textarea', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    stubClipboard(undefined) // http origin: no async clipboard API
    const m = await mountCard()
    m.term.selection = 'http copy'
    const seen: string[] = []
    const staged = () =>
      Array.from(document.querySelectorAll('textarea')).filter((t) => t.value === 'http copy').length
    const orig = document.execCommand
    document.execCommand = ((cmd: string) => {
      seen.push(cmd)
      seen.push(`staged=${staged()}`)
      return true
    }) as typeof document.execCommand
    try {
      const down = pressKey(m, { key: 'c', ctrlKey: true })
      expect(down.result).toBe(false)
      // execCommand ran inside the gesture with the selection staged, and the
      // throwaway textarea was removed afterwards.
      expect(seen).toEqual(['copy', 'staged=1'])
      expect(staged()).toBe(0)
    } finally {
      document.execCommand = orig
    }
  })

  it('a clipboard read rejection is swallowed', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    const readText = vi.fn().mockRejectedValue(new Error('denied'))
    stubClipboard({ readText })
    const m = await mountCard()
    const down = pressKey(m, { key: 'v', ctrlKey: true })
    expect(down.result).toBe(false)
    expect(down.prevented).toHaveBeenCalledTimes(1)
    await Promise.resolve()
    await Promise.resolve()
    expect(readText).toHaveBeenCalledTimes(1)
    expect(m.term.paste).not.toHaveBeenCalled()
  })

  it('Ctrl+V on an insecure origin hands the key to the browser\'s native paste: no preventDefault, no own paste', async () => {
    vi.stubGlobal('ResizeObserver', FakeRO)
    // No clipboard API on http LAN/remote access; pinned explicitly so a
    // jsdom that grows one cannot flip the branch under the test.
    stubClipboard(undefined)
    const m = await mountCard()
    const down = pressKey(m, { key: 'v', ctrlKey: true })
    expect(down.result).toBe(false)
    // Returning false alone does not cancel the keydown: the native paste
    // event fires on xterm's textarea and xterm's own listener handles it.
    expect(down.prevented).not.toHaveBeenCalled()
    expect(m.term.paste).not.toHaveBeenCalled()
  })
})
