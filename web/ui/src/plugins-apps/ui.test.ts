// ui.js unit tests: card DOM skeleton, the mount-time status request, the
// flat divided list (connected apps on top without a label, an empty-state
// row when there are none) and error rendering, the collapsible no-login
// group (folded by default, header toggle, chevron, per-device fold state in
// localStorage), theme-token-only styling, the header status dot (colour =
// last status answer), the apps page's input-free hint rows, the managed
// connector's service states (hint rows, the console page's stand-in, the
// iframe behind the console proxy), the header view switcher (four-grid =
// Apps, monitor = Console) and the console loading placeholder.
// Everything drives mount() with a stubbed channel.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import fs from 'fs'
import path from 'path'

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
  slot: HTMLDivElement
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

function makeCtx(channel: ChannelStub): CtxStub {
  const slot = document.createElement('span')
  slot.className = 'flex items-center flex-1 min-w-0'
  // Twin of the host bar (plugin_host.ts): title + status dot + slot (the
  // flex-1 region) + ✕. The module fills the slot and drives the dot from
  // each status answer, so the twin must sit in the document.
  const bar = document.createElement('div')
  const title = document.createElement('span')
  title.textContent = 'apps'
  const dot = document.createElement('span')
  dot.className = 'h-[4px] w-[4px] shrink-0 rounded-full bg-t3'
  const close = document.createElement('span')
  close.textContent = '✕'
  bar.append(title, dot, slot, close)
  document.body.append(bar)
  return {
    openChannel: vi.fn(() => channel),
    close: vi.fn(),
    headerSlot: vi.fn(() => slot),
    slot,
    dot,
  }
}

interface Mounted {
  container: HTMLDivElement
  root: HTMLDivElement
  swApps: HTMLButtonElement
  swConsole: HTMLButtonElement
  pgApps: HTMLDivElement
  appsBody: HTMLDivElement
  pgConsole: HTMLDivElement
  frameWrap: HTMLDivElement
  iframe: HTMLIFrameElement
  ph: HTMLDivElement
  phSpin: HTMLSpanElement
  phText: HTMLSpanElement
  channel: ChannelStub
  ctx: CtxStub
  cleanup: () => void
}

const mounted: Mounted[] = []

async function mountCard(): Promise<Mounted> {
  vi.resetModules()
  const channel = makeChannel()
  const ctx = makeCtx(channel)
  const container = document.createElement('div')
  document.body.append(container)
  const mod = await import('../../plugins-apps/ui.js')
  const cleanup = mod.mount(container, ctx)
  const root = container.children[0] as HTMLDivElement
  const pgApps = root.children[0] as HTMLDivElement
  const pgConsole = root.children[1] as HTMLDivElement
  const frameWrap = pgConsole.children[0] as HTMLDivElement
  const ph = frameWrap.children[1] as HTMLDivElement
  const m: Mounted = {
    container,
    root,
    swApps: ctx.slot.children[0] as HTMLButtonElement,
    swConsole: ctx.slot.children[1] as HTMLButtonElement,
    pgApps,
    appsBody: pgApps.children[0] as HTMLDivElement,
    pgConsole,
    frameWrap,
    iframe: frameWrap.children[0] as HTMLIFrameElement,
    ph,
    phSpin: ph.children[0] as HTMLSpanElement,
    phText: ph.children[1] as HTMLSpanElement,
    channel,
    ctx,
    cleanup,
  }
  mounted.push(m)
  return m
}

const tick = (): Promise<void> => new Promise<void>((resolve) => setImmediate(resolve))

async function feed(m: Mounted, frame: object | string): Promise<void> {
  if (!m.channel.message) throw new Error('channel.onMessage never registered')
  m.channel.message(encoder.encode(typeof frame === 'string' ? frame : JSON.stringify(frame)))
  await tick()
}

// The apps page after a status answer: [connected list, no-login group], or
// [empty-state row, no-login group] when nothing is connected. The group is
// [header, rows] — no rows container for an empty catalog — and the rows
// stay in the DOM, hidden, while the group is folded. A trouble state is the
// one hint row instead.
const kids = (m: Mounted): HTMLElement[] => Array.from(m.appsBody.children) as HTMLElement[]
const connectedList = (m: Mounted): HTMLElement => m.appsBody.children[0] as HTMLElement
const noauthGroup = (m: Mounted): HTMLElement => m.appsBody.children[1] as HTMLElement
const noauthHead = (m: Mounted): HTMLButtonElement => noauthGroup(m).children[0] as HTMLButtonElement
const noauthList = (m: Mounted): HTMLElement => noauthGroup(m).children[1] as HTMLElement
const rows = (list: HTMLElement): HTMLElement[] => Array.from(list.children) as HTMLElement[]
// The header line: label, count, chevron.
const noauthCount = (m: Mounted): string | null => noauthHead(m).children[1].textContent
const chevron = (m: Mounted): Element => noauthHead(m).children[2]
const isFolded = (m: Mounted): boolean => noauthList(m).classList.contains('hidden')

// Status frames as protocol.js sends them: the managed service in the given
// state, with the per-state fields on top.
const READY = { id: 'oc', state: 'ready', hostPort: 34567, proxyPort: 41001 }
const CONSOLE = 'http://127.0.0.1:41001/'
const mng = (service: Record<string, unknown>, frame: Record<string, unknown> = {}): Record<string, unknown> => ({
  type: 'status',
  service,
  ...frame,
})

const CONNECTED = [
  { service: 'github', name: 'GitHub', state: 'ok' },
  { service: 'gmail', name: 'Gmail', state: 'reauth' },
]
const NOAUTH = [{ service: 'hackernews', name: 'Hacker News' }]

const READY_STATUS = mng(READY, { connected: CONNECTED, noauth: NOAUTH })
const UNREACHABLE = mng(READY, { error: 'gateway_unreachable' })
const MISSING = mng({ id: 'oc', state: 'missing' }, { error: 'service_missing' })
const PULLING = mng({ id: 'oc', state: 'pulling' }, { error: 'service_pending' })
const NO_DOCKER = mng({ id: 'oc', state: 'no-docker' }, { error: 'service_unavailable' })
const CRASHED = mng({ id: 'oc', state: 'crashed', error: 'exit 1' }, { error: 'service_unavailable' })

const GH_ICON = 'https://static.oomol.com/logo/third-party/github.svg'
const HN_ICON = 'https://static.oomol.com/logo/third-party/hackernews.svg'
// The icon src the card must build: the same-origin mirror, upstream URL
// percent-encoded in the src query.
const GH_ICON_SRC = '/plugins/icon?src=https%3A%2F%2Fstatic.oomol.com%2Flogo%2Fthird-party%2Fgithub.svg'
const HN_ICON_SRC = '/plugins/icon?src=https%3A%2F%2Fstatic.oomol.com%2Flogo%2Fthird-party%2Fhackernews.svg'

// Every state the apps page can render, one frame each.
const HINT_STATES = [UNREACHABLE, MISSING, PULLING, NO_DOCKER, READY_STATUS]

// jsdom's location.hostname is localhost: the card maps that to the
// loopback literal. A remote page is simulated with vi.stubGlobal (undone by
// the afterEach's unstubAllGlobals), the pattern the settings tests use.
const remotePage = () => vi.stubGlobal('location', { hostname: '100.1.2.3', protocol: 'http:' })

describe('apps card ui', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    localStorage.clear()
  })
  afterEach(() => {
    while (mounted.length) mounted.pop()?.cleanup()
    document.body.innerHTML = ''
    localStorage.clear()
    vi.unstubAllGlobals()
  })

  describe('DOM skeleton', () => {
    it('mounts the header switcher (four-grid=Apps first) plus the two pages and opens the apps channel', async () => {
      const m = await mountCard()
      expect(m.ctx.openChannel).toHaveBeenCalledTimes(1)
      expect(m.ctx.openChannel).toHaveBeenCalledWith('apps')
      expect(m.root.className).toBe('flex flex-col h-full')
      // Pure icon buttons in the host header slot, next to the title cluster.
      expect(m.swApps.getAttribute('aria-label')).toBe('Apps')
      expect(m.swConsole.getAttribute('aria-label')).toBe('Console')
      expect(m.swApps.title).toBe('Apps')
      expect(m.swConsole.title).toBe('Console')
      expect(m.swApps.textContent).toBe('')
      expect(m.swConsole.textContent).toBe('')
      // The four-square grid is the apps view, the monitor the console view
      // (the monitor is the standard lucide geometry the speech card settled
      // on: screen rect at x=2 with the stand as two lines below it).
      expect(m.swApps.querySelectorAll('svg rect')).toHaveLength(4)
      expect(m.swConsole.querySelector('svg rect')?.getAttribute('x')).toBe('2')
      // Apps is the landing view: visible, console hidden.
      expect(m.pgApps.classList.contains('hidden')).toBe(false)
      expect(m.pgConsole.classList.contains('hidden')).toBe(true)
      // Active = bright text on the raised block; inactive = dark text with
      // a slight hover lift.
      expect(m.swApps.className).toContain('text-t1')
      expect(m.swApps.className).toContain('bg-ink3')
      expect(m.swConsole.className).toContain('text-t3')
      expect(m.swConsole.className).toContain('hover:text-t2')
      // The list runs edge to edge: the body has no inset of its own, the
      // rows' px-3 is the only one.
      expect(m.appsBody.className).toBe('pb-2')
      // The header slot holds exactly the two switches.
      expect(m.ctx.slot.children).toHaveLength(2)
      // The console page is the frame and its loading layer, nothing else.
      expect(m.pgConsole.children).toHaveLength(1)
      expect(m.pgConsole.children[0]).toBe(m.frameWrap)
      expect(Array.from(m.frameWrap.children)).toEqual([m.iframe, m.ph])
    })

    // The dot is the host's grey until the first status answer lands: no
    // static "healthy" paint at mount, and between answers it keeps the
    // colour of the last one rather than resetting to grey.
    it('the header dot stays untouched at mount and keeps the last answer until the next one', async () => {
      const m = await mountCard()
      expect(m.ctx.dot.style.background).toBe('')
      expect(m.ctx.dot.title).toBe('')
      await feed(m, UNREACHABLE)
      expect(m.ctx.dot.style.background).toBe('var(--color-red)')
      // Only the mount asked for status: a trouble row is not a control.
      expect(m.channel.sendLog).toHaveLength(1)
      expect(m.ctx.dot.style.background).toBe('var(--color-red)')
      expect(m.ctx.dot.title).toBe('Gateway unreachable')
    })

    it('the dot colour follows the last status answer', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      expect(m.ctx.dot.style.background).toBe('var(--color-green)')
      expect(m.ctx.dot.title).toBe('Gateway reachable')
      await feed(m, UNREACHABLE)
      expect(m.ctx.dot.style.background).toBe('var(--color-red)')
      expect(m.ctx.dot.title).toBe('Gateway unreachable')
      await feed(m, MISSING)
      expect(m.ctx.dot.style.background).toBe('var(--color-amber)')
      expect(m.ctx.dot.title).toBe('Connector binary missing')
      await feed(m, PULLING)
      expect(m.ctx.dot.style.background).toBe('var(--color-amber)')
      expect(m.ctx.dot.title).toBe('Starting connector service')
      await feed(m, NO_DOCKER)
      expect(m.ctx.dot.style.background).toBe('var(--color-red)')
      expect(m.ctx.dot.title).toBe('Connector service unavailable')
      await feed(m, CRASHED)
      expect(m.ctx.dot.style.background).toBe('var(--color-red)')
      expect(m.ctx.dot.title).toBe('Connector service unavailable')
      await feed(m, mng(READY, { connected: [], noauth: [] }))
      expect(m.ctx.dot.style.background).toBe('var(--color-green)')
      m.channel.closeCb!()
      expect(m.ctx.dot.style.background).toBe('')
      expect(m.ctx.dot.title).toBe('Disconnected')
    })
    it('an unrecognised frame never paints the dot green', async () => {
      const m = await mountCard()
      await feed(m, MISSING)
      expect(m.ctx.dot.style.background).toBe('var(--color-amber)')
      await feed(m, PULLING)
      expect(m.ctx.dot.title).toBe('Starting connector service')
      await feed(m, mng(READY))
      expect(m.ctx.dot.style.background).toBe('var(--color-amber)')
      expect(m.ctx.dot.title).toBe('Starting connector service')
    })

    it('mount sends exactly one status request over the channel', async () => {
      const m = await mountCard()
      expect(m.channel.sendLog).toHaveLength(1)
      expect(JSON.parse(decoder.decode(m.channel.sendLog[0]))).toEqual({ type: 'status' })
    })

    it('the header switcher toggles the pages and the active block', async () => {
      const m = await mountCard()
      m.swConsole.click()
      expect(m.pgConsole.classList.contains('hidden')).toBe(false)
      expect(m.pgApps.classList.contains('hidden')).toBe(true)
      expect(m.swConsole.className).toContain('text-t1')
      expect(m.swConsole.className).toContain('bg-ink3')
      expect(m.swApps.className).toContain('text-t3')
      m.swApps.click()
      expect(m.pgApps.classList.contains('hidden')).toBe(false)
      expect(m.pgConsole.classList.contains('hidden')).toBe(true)
      expect(m.swApps.className).toContain('text-t1')
      expect(m.swApps.className).toContain('bg-ink3')
      expect(m.swConsole.className).toContain('text-t3')
    })
  })

  // Theme tokens only: the module names no raw colour, so the card follows
  // the wui's light and dark theme like every other surface, and paints no
  // panel of its own — the host card body shows through.
  describe('theme tokens only', () => {
    const RAW_COLOUR = /#[0-9a-fA-F]{3,8}|bg-white|bg-black|bg-gray|text-gray|border-gray/

    it('the module source carries no raw colour value and no non-token grey/white/black class', () => {
      const source = fs.readFileSync(path.resolve(__dirname, '../../plugins-apps/ui.js'), 'utf-8')
      expect(source).not.toMatch(RAW_COLOUR)
    })

    it('every element of the card, both pages and the header switches alike, paints only token backgrounds and no raw colour', async () => {
      const m = await mountCard()
      // Four connected services: the letter tints cover the whole palette.
      await feed(m,
        mng(READY, {
          connected: [
            { service: 'github', name: 'GitHub', state: 'ok' },
            { service: 'gmail', name: 'Gmail', state: 'reauth' },
            { service: 'slack', name: 'Slack', state: 'ok' },
            { service: 'notion', name: 'Notion', state: 'ok' },
          ],
          noauth: NOAUTH,
        }),
      )
      m.swConsole.click()
      const classes = [m.root, ...m.root.querySelectorAll('*'), m.swApps, m.swConsole].flatMap((c) => (c.getAttribute('class') ?? '').split(/\s+/))
      for (const cls of classes) expect(cls).not.toMatch(RAW_COLOUR)
      // The complete set of backgrounds the card paints with the list and
      // the console on screen: ink surfaces, the header hover and the three
      // letter tints — all tokens.
      const backgrounds = classes.filter((cls) => /(^|:)bg-/.test(cls))
      expect([...new Set(backgrounds)].sort()).toEqual(
        ['bg-amber/15', 'bg-blue/15', 'bg-green/15', 'bg-ink3', 'bg-violet/15', 'hover:bg-ink3/30'].sort(),
      )
    })

    it('the iframe and its loading layer use the same tokens, and the iframe paints no colour of its own', async () => {
      const m = await mountCard()
      expect(m.frameWrap.className).toBe('relative flex flex-1 min-h-0 flex flex-col')
      expect(m.iframe.className).toBe('flex-1 w-full')
      expect(m.ph.className).toBe('absolute inset-0 flex items-center justify-center gap-2 bg-ink3 text-[12px] text-t2')
      expect(m.phSpin.className).toBe('apps-spin shrink-0')
    })
  })

  describe('status rendering', () => {
    it('the connected apps sit first in the list with no label above them: state words, letter blocks, no state on the no-login rows', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      // appsBody children: the connected list (2 rows), the no-login group.
      const k = kids(m)
      expect(k).toHaveLength(2)
      expect(k[0]).toBe(connectedList(m))
      expect(k[0].className).toBe('divide-y divide-hairline')
      const [gh, gm] = rows(connectedList(m))
      expect(gh.children[0].textContent).toBe('G')
      expect(gh.children[1].textContent).toBe('GitHub')
      expect(gh.children[2].textContent).toBe('Active')
      expect(gh.children[2].className).toBe('ml-auto text-[12px] text-t2')
      expect(gm.children[2].textContent).toBe('Login expired')
      expect(gm.children[2].className).toBe('ml-auto text-[12px] text-red')
      const [hn] = rows(noauthList(m))
      expect(hn.children[0].textContent).toBe('H')
      expect(hn.children[1].textContent).toBe('Hacker News')
      expect(hn.children).toHaveLength(2)
      expect(gh.children[1].className).toBe('flex-1 min-w-0 truncate text-[14px] text-t1')
    })

    // Modern flat list: the rows of a group sit in ONE container whose
    // divide-y draws the hairlines; a row is no box of its own (no border,
    // no background, no radius, no margin between rows). The no-login group
    // replaces the old caption with one full-width header line: label, the
    // count pushed right in tabular digits, then the chevron.
    it('rows of a group share one divide-y container and carry no box; the no-login header is one full-width button line', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      expect(connectedList(m).className).toBe('divide-y divide-hairline')
      // Folded by default: the rows container is there, hidden.
      expect(noauthList(m).className).toBe('divide-y divide-hairline border-t border-hairline hidden')
      for (const row of [...rows(connectedList(m)), ...rows(noauthList(m))]) {
        expect(row.className).toBe('flex items-center gap-3 px-3 py-2.5')
      }
      // A hairline above the header sets the group off the connected list.
      expect(noauthGroup(m).className).toBe('mt-1.5 border-t border-hairline')
      expect(Array.from(noauthGroup(m).children).map((c) => c.tagName)).toEqual(['BUTTON', 'DIV'])
      expect(noauthHead(m).type).toBe('button')
      expect(noauthHead(m).className).toBe('flex items-center gap-1.5 w-full px-3 py-2.5 text-t2 text-[12px] cursor-pointer select-none hover:bg-ink3/30')
      expect(Array.from(noauthHead(m).children).map((c) => c.tagName)).toEqual(['SPAN', 'SPAN', 'svg'])
      expect(noauthHead(m).children[0].textContent).toBe('No login needed')
      expect(noauthCount(m)).toBe('1')
      expect(noauthHead(m).children[1].className).toBe('ml-auto text-t3 tabular-nums')
    })

    it('no connected apps render one empty-state row in the hint style, ahead of the no-login group', async () => {
      const m = await mountCard()
      await feed(m, mng(READY, { connected: [], noauth: NOAUTH }))
      const k = kids(m)
      expect(k).toHaveLength(2)
      expect(k[0].textContent).toBe('No apps connected yet')
      expect(k[0].className).toBe('flex items-center gap-3 px-3 py-2.5 text-[12px] text-t2')
      expect(k[0].children).toHaveLength(0)
      expect(k[1]).toBe(noauthGroup(m))
      expect(noauthCount(m)).toBe('1')
    })

    it('an empty catalog renders no no-login group at all: no header that opens onto nothing', async () => {
      const m = await mountCard()
      await feed(m, mng(READY, { connected: [], noauth: [] }))
      expect(kids(m)).toHaveLength(1)
      expect(kids(m)[0].textContent).toBe('No apps connected yet')
      expect(m.appsBody.querySelector('button[aria-expanded]')).toBeNull()
    })

    it('gateway_unreachable shows a plain red Gateway unreachable row with no retry affordance', async () => {
      const m = await mountCard()
      await feed(m, UNREACHABLE)
      const k = kids(m)
      expect(k).toHaveLength(1)
      expect(k[0].textContent).toBe('Gateway unreachable')
      expect(k[0].className).toBe('flex items-center gap-3 px-3 py-2.5 text-[12px] text-red')
      expect(k[0].children).toHaveLength(0)
      const before = m.channel.sendLog.length
      k[0].dispatchEvent(new MouseEvent('click', { bubbles: true }))
      expect(m.channel.sendLog).toHaveLength(before)
    })

    // The managed connector's states: pending ones are amber and say what
    // the daemon is doing; unavailable ones are red and say what is wrong
    // or what to do instead. One row, no list, in every case.
    it.each([
      [mng({ id: 'oc', state: 'missing' }, { error: 'service_missing' }), 'Connector binary missing — install it from Settings → Plugins', 'text-amber'],
      [mng({ id: 'oc', state: 'pulling' }, { error: 'service_pending' }), 'Pulling connector image…', 'text-amber'],
      [mng({ id: 'oc', state: 'starting' }, { error: 'service_pending' }), 'Starting connector service…', 'text-amber'],
      [mng({ id: 'oc', state: 'stopped' }, { error: 'service_pending' }), 'Starting connector service…', 'text-amber'],
      [mng({ id: 'oc', state: 'no-docker' }, { error: 'service_unavailable' }), 'Docker not found — install Docker and restart gbot', 'text-red'],
      [mng({ id: 'oc', state: 'no-compose' }, { error: 'service_unavailable' }), 'Docker Compose v2 not found', 'text-red'],
      [
        mng({ id: 'oc', state: 'crashed', error: 'exit 137: Exited (137) 2 minutes ago' }, { error: 'service_unavailable' }),
        'Connector service failed: exit 137: Exited (137) 2 minutes ago',
        'text-red',
      ],
    ])('%j renders exactly one service hint row', async (frame, text, cls) => {
      const m = await mountCard()
      await feed(m, frame)
      const k = kids(m)
      expect(k).toHaveLength(1)
      expect(k[0].textContent).toBe(text)
      expect(k[0].className).toBe('flex items-center gap-3 px-3 py-2.5 text-[12px] ' + cls)
      expect(k[0].children).toHaveLength(0)
      expect(k[0].className).not.toContain('cursor-pointer')
    })

    it('a crashed service without an error text still reads as a sentence', async () => {
      const m = await mountCard()
      await feed(m, mng({ id: 'oc', state: 'crashed' }, { error: 'service_unavailable' }))
      expect(kids(m)[0].textContent).toBe('Connector service failed: unknown error')
    })

    // The tools arrived after the live engines were built: the ready
    // list says so, once, above the apps; a frame without the fact shows
    // no such line.
    it('toolsNewEnginesOnly adds one muted line above the ready list; without it the line is absent', async () => {
      const m = await mountCard()
      await feed(m, { ...READY_STATUS, toolsNewEnginesOnly: true })
      const k = kids(m)
      expect(k).toHaveLength(3)
      expect(k[0].textContent).toBe('Connector tools load in engines created from now on (use /engine new or restart gbot)')
      expect(k[0].className).toBe('flex items-center gap-3 px-3 py-2.5 text-[12px] text-t3')
      expect(k[0].children).toHaveLength(0)
      // Then the list as usual: the connected rows, the no-login group.
      expect(k[1].className).toBe('divide-y divide-hairline')
      expect(rows(k[1]).map((r) => r.children[1].textContent)).toEqual(['GitHub', 'Gmail'])
      expect(k[2].className).toBe('mt-1.5 border-t border-hairline')
      expect(k[2].children[0].children[1].textContent).toBe('1')
      // The same ready frame without the fact: the list alone.
      await feed(m, READY_STATUS)
      expect(kids(m)).toHaveLength(2)
      expect(m.appsBody.textContent).not.toContain('engines created from now on')
      // The fact on a non-ready frame is not the ready list's to show.
      await feed(m, mng({ id: 'oc', state: 'crashed', error: 'exit 1' }, { error: 'service_unavailable', toolsNewEnginesOnly: true }))
      expect(kids(m)).toHaveLength(1)
      expect(m.appsBody.textContent).not.toContain('engines created from now on')
    })

    it('no apps-page state ever renders an input or a form', async () => {
      const m = await mountCard()
      for (const frame of HINT_STATES) {
        await feed(m, frame)
        expect(m.pgApps.querySelectorAll('input')).toHaveLength(0)
        expect(m.pgApps.querySelectorAll('form')).toHaveLength(0)
        expect(m.pgApps.querySelectorAll('textarea, select')).toHaveLength(0)
      }
    })

    it('a channel close replaces the list with the Disconnected row', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      m.channel.closeCb!()
      expect(kids(m)).toHaveLength(1)
      expect(m.appsBody.children[0].textContent).toBe('Disconnected')
      expect(m.appsBody.children[0].className).toBe('flex items-center gap-3 px-3 py-2.5 text-[12px] text-t2')
    })

    // Only a status frame renders; a frame of another type (or the old
    // typeless shape) leaves the list untouched, whatever it carries.
    it('non-JSON, non-object and non-status frames leave the list untouched', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      const before = m.appsBody.children.length
      await feed(m, 'not json at all')
      await feed(m, 'null')
      await feed(m, '42')
      await feed(m, { error: 'gateway_unreachable' })
      await feed(m, { connected: [], noauth: [] })
      await feed(m, { type: 'service', service: { id: 'oc', state: 'crashed' } })
      expect(m.appsBody.children.length).toBe(before)
      expect(rows(connectedList(m))).toHaveLength(2)
    })

    // The letter block is a small tinted chip: one of four theme-token
    // tint/text pairs, picked by a service hash (so stable across renders
    // and remounts) and never a raw colour.
    const CHIP = 'w-5 h-5 rounded flex items-center justify-center text-[10px] font-semibold shrink-0 '

    it('letter tints are deterministic per service across renders and come from the token palette', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      const first = rows(connectedList(m))[0].children[0] as HTMLElement
      expect(first.className).toBe(CHIP + 'bg-amber/15 text-amber')
      expect(first.style.background).toBe('')
      expect(rows(connectedList(m))[1].children[0].className).toBe(CHIP + 'bg-green/15 text-green')
      expect(rows(noauthList(m))[0].children[0].className).toBe(CHIP + 'bg-violet/15 text-violet')
      await feed(m, READY_STATUS)
      expect(rows(connectedList(m))[0].children[0].className).toBe(CHIP + 'bg-amber/15 text-amber')
    })

    it('every letter tint pairs a 15% background with the same token text colour', async () => {
      const m = await mountCard()
      await feed(m,
        mng(READY, {
          connected: [
            { service: 'github', name: 'GitHub', state: 'ok' },
            { service: 'gmail', name: 'Gmail', state: 'reauth' },
            { service: 'slack', name: 'Slack', state: 'ok' },
            { service: 'notion', name: 'Notion', state: 'ok' },
          ],
          noauth: [],
        }),
      )
      const tints = rows(connectedList(m)).map((r) => r.children[0].className.slice(CHIP.length))
      expect(tints.length).toBe(4)
      for (const t of tints) {
        const match = /^bg-(blue|violet|green|amber)\/15 text-(blue|violet|green|amber)$/.exec(t)
        expect(match).not.toBeNull()
        expect(match![1]).toBe(match![2])
      }
    })

    // Rows carry an optional iconUrl from the public catalog: a bare <img>
    // replaces the letter block, in both groups, its src going through the
    // daemon's same-origin mirror (the upstream URL percent-encoded in the
    // src query) so the icons arrive with the rows and stay cached; no
    // iconUrl (or a dead image) means the letter block.
    it('iconUrl renders a bare <img> through the /plugins/icon mirror before the name in both groups; no iconUrl keeps the letter block', async () => {
      const m = await mountCard()
      await feed(m,
        mng(READY, {
          connected: [{ service: 'github', name: 'GitHub', state: 'reauth', iconUrl: GH_ICON }],
          noauth: [
            { service: 'hackernews', name: 'Hacker News', iconUrl: HN_ICON },
            { service: 'appledb', name: 'AppleDB' },
          ],
        }),
      )
      // appsBody children: the connected list (1 row), the no-login group
      // (2 rows).
      expect(kids(m)).toHaveLength(2)
      const [gh] = rows(connectedList(m))
      const img = gh.children[0] as HTMLImageElement
      expect(img.tagName).toBe('IMG')
      expect(img.getAttribute('src')).toBe(GH_ICON_SRC)
      expect(img.getAttribute('alt')).toBe('')
      expect(img.loading).toBe('lazy')
      // Bare: no box, no background, no padding container around it.
      expect(img.className).toBe('w-5 h-5 rounded')
      expect(gh.children[1].textContent).toBe('GitHub')
      expect(gh.children[2].textContent).toBe('Login expired')
      const [hn, ad] = rows(noauthList(m))
      expect((hn.children[0] as HTMLElement).tagName).toBe('IMG')
      expect((hn.children[0] as HTMLImageElement).getAttribute('src')).toBe(HN_ICON_SRC)
      expect(hn.children).toHaveLength(2)
      const letter = ad.children[0] as HTMLElement
      expect(letter.tagName).toBe('SPAN')
      expect(letter.textContent).toBe('A')
      // The fallback chip fills the image's 20px slot.
      expect(letter.className).toBe(CHIP + 'bg-blue/15 text-blue')
      expect(letter.style.background).toBe('')
      expect(ad.querySelector('img')).toBeNull()
    })

    it('an <img> that fails to load is replaced in place by the letter block', async () => {
      const m = await mountCard()
      await feed(m, mng(READY, { connected: [{ service: 'github', name: 'GitHub', state: 'ok', iconUrl: GH_ICON }], noauth: [] }))
      const row = rows(connectedList(m))[0]
      const img = row.children[0] as HTMLImageElement
      expect(img.tagName).toBe('IMG')
      img.dispatchEvent(new Event('error'))
      const fallback = row.children[0] as HTMLElement
      expect(fallback.tagName).toBe('SPAN')
      expect(fallback.textContent).toBe('G')
      expect(fallback.className).toBe(CHIP + 'bg-amber/15 text-amber')
      expect(fallback.style.background).toBe('')
      expect(row.querySelector('img')).toBeNull()
      expect(Array.from(row.children).map((c) => c.textContent)).toEqual(['G', 'GitHub', 'Active'])
      // The fallback is the very chip a row without iconUrl renders.
      await feed(m, mng(READY, { connected: [{ service: 'github', name: 'GitHub', state: 'ok' }], noauth: [] }))
      const plain = rows(connectedList(m))[0].children[0] as HTMLElement
      expect(plain.tagName).toBe('SPAN')
      expect(plain.className).toBe(fallback.className)
    })

    it('a load event on the icon leaves the <img> in place', async () => {
      const m = await mountCard()
      await feed(m, mng(READY, { connected: [{ service: 'github', name: 'GitHub', state: 'ok', iconUrl: GH_ICON }], noauth: [] }))
      const row = rows(connectedList(m))[0]
      const img = row.children[0] as HTMLImageElement
      img.dispatchEvent(new Event('load'))
      expect(Array.from(row.children)).toEqual([img, row.children[1], row.children[2]])
      expect(Array.from(row.children).map((c) => c.textContent)).toEqual(['', 'GitHub', 'Active'])
      expect(row.querySelectorAll('img')).toHaveLength(1)
      // No letter chip appeared next to or around it.
      expect(row.querySelectorAll('span.w-5')).toHaveLength(0)
    })
  })

  // The no-login group is folded by default: the catalog is dozens of rows
  // that would bury the connected apps. The whole header line toggles it;
  // open means the rows show, the chevron has turned 90° and a hairline sits
  // under the header. The fold state is the device's — read from
  // localStorage at mount, written on every toggle — and survives the body
  // rebuild each status answer performs.
  describe('no-login group fold', () => {
    it('is folded by default: rows in the DOM but hidden, chevron unrotated, nothing persisted', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      expect(noauthList(m).className).toBe('divide-y divide-hairline border-t border-hairline hidden')
      expect(isFolded(m)).toBe(true)
      expect(noauthHead(m).getAttribute('aria-expanded')).toBe('false')
      expect(chevron(m).classList.contains('rotate-90')).toBe(false)
      // Hidden, not absent: the rows are there for the toggle to reveal.
      expect(rows(noauthList(m)).map((r) => r.children[1].textContent)).toEqual(['Hacker News'])
      expect(localStorage.getItem('connector_noauth_open')).toBe(null)
    })

    // Copied from the wui (icons.ts chevron-right at the sidebar's 14px and
    // classes), so it turns with the same transition everywhere.
    it('the chevron is the wui chevron-right with the sidebar classes', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      const c = chevron(m)
      expect(c.tagName).toBe('svg')
      expect(c.getAttribute('class')).toBe('shrink-0 text-t3 transition-transform duration-200')
      expect(c.getAttribute('aria-hidden')).toBe('true')
      expect(c.getAttribute('width')).toBe('14')
      expect(c.getAttribute('height')).toBe('14')
      expect(c.getAttribute('viewBox')).toBe('0 0 24 24')
      expect(c.getAttribute('fill')).toBe('none')
      expect(c.getAttribute('stroke')).toBe('currentColor')
      expect(c.getAttribute('stroke-width')).toBe('1.5')
      expect(c.getAttribute('stroke-linecap')).toBe('round')
      expect(c.getAttribute('stroke-linejoin')).toBe('round')
      expect(c.childElementCount).toBe(1)
      expect(c.querySelector('path')?.getAttribute('d')).toBe('M9 6L15 12L9 18')
    })

    it('a click on the header opens the group: rows shown, chevron rotated, hairline under the header, open state persisted', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      noauthHead(m).click()
      expect(isFolded(m)).toBe(false)
      expect(noauthCount(m)).toBe('1')
      expect(noauthHead(m).getAttribute('aria-expanded')).toBe('true')
      expect(chevron(m).classList.contains('rotate-90')).toBe(true)
      expect(noauthList(m).className).toBe('divide-y divide-hairline border-t border-hairline')
      expect(rows(noauthList(m)).map((r) => r.children[1].textContent)).toEqual(['Hacker News'])
      expect(localStorage.getItem('connector_noauth_open')).toBe('1')
      // The toggle is local: nothing goes over the channel.
      expect(m.channel.sendLog).toHaveLength(1)
    })

    it('a second click folds it again and persists the closed state', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      noauthHead(m).click()
      noauthHead(m).click()
      expect(isFolded(m)).toBe(true)
      expect(noauthCount(m)).toBe('1')
      expect(noauthHead(m).getAttribute('aria-expanded')).toBe('false')
      expect(chevron(m).classList.contains('rotate-90')).toBe(false)
      expect(localStorage.getItem('connector_noauth_open')).toBe('0')
    })

    it('the count is the number of no-login rows', async () => {
      const m = await mountCard()
      await feed(m,
        mng(READY, {
          connected: [],
          noauth: [
            { service: 'a', name: 'A' },
            { service: 'b', name: 'B' },
            { service: 'c', name: 'C' },
          ],
        }),
      )
      expect(noauthCount(m)).toBe('3')
      await feed(m, mng(READY, { connected: [], noauth: [] }))
      expect(m.appsBody.querySelector('button[aria-expanded]')).toBeNull()
    })

    it('an open group stays open across status re-renders', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      noauthHead(m).click()
      await feed(m, mng(READY, { connected: [], noauth: [{ service: 'a', name: 'A' }] }))
      expect(isFolded(m)).toBe(false)
      expect(noauthCount(m)).toBe('1')
      expect(noauthHead(m).getAttribute('aria-expanded')).toBe('true')
      expect(chevron(m).classList.contains('rotate-90')).toBe(true)
      expect(noauthList(m).className).toBe('divide-y divide-hairline border-t border-hairline')
    })

    it('a remount reads the stored open state', async () => {
      localStorage.setItem('connector_noauth_open', '1')
      const m = await mountCard()
      await feed(m, READY_STATUS)
      expect(isFolded(m)).toBe(false)
      expect(noauthHead(m).getAttribute('aria-expanded')).toBe('true')
      expect(chevron(m).classList.contains('rotate-90')).toBe(true)
    })

    it('a stored closed state stays folded', async () => {
      localStorage.setItem('connector_noauth_open', '0')
      const m = await mountCard()
      await feed(m, READY_STATUS)
      expect(isFolded(m)).toBe(true)
      expect(chevron(m).classList.contains('rotate-90')).toBe(false)
    })

    it('any other stored value folds the group rather than throwing it open', async () => {
      localStorage.setItem('connector_noauth_open', 'true')
      const m = await mountCard()
      await feed(m, READY_STATUS)
      expect(isFolded(m)).toBe(true)
    })

    it('the fold survives a remount end to end', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      noauthHead(m).click()
      m.cleanup()
      const m2 = await mountCard()
      await feed(m2, READY_STATUS)
      expect(isFolded(m2)).toBe(false)
      expect(chevron(m2).classList.contains('rotate-90')).toBe(true)
      expect(rows(noauthList(m2)).map((r) => r.children[1].textContent)).toEqual(['Hacker News'])
    })
  })

  // No row is a control: a click anywhere in the list sends no frame (the
  // no-login header folds/unfolds, nothing more); the daemon updates the
  // service states by itself.
  describe('clicks', () => {
    it('no state answers a click with a frame', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      for (const c of Array.from(m.pgApps.querySelectorAll('*'))) {
        if (c instanceof HTMLElement) c.click()
      }
      expect(m.channel.sendLog).toHaveLength(1)
      for (const frame of [MISSING, PULLING, mng({ id: 'oc', state: 'crashed', error: 'exit 1' }, { error: 'service_unavailable' }), READY_STATUS]) {
        await feed(m, frame)
        for (const row of Array.from(m.appsBody.children) as HTMLElement[]) {
          expect(row.className).not.toContain('cursor-pointer')
          row.click()
        }
      }
      m.channel.closeCb!()
      ;(m.appsBody.children[0] as HTMLElement).click()
      await tick()
      expect(m.channel.sendLog).toHaveLength(1)
    })
  })

  // The console page follows the status frame: the iframe goes to the
  // console proxy at the page's own host (the proxy listens on every
  // interface like the wui; a locally opened page names the loopback
  // literal), and while the service is not ready the page shows its state
  // in place of a frame.
  describe('console page', () => {
    it('before the first status answer the frame is empty behind the loading layer', async () => {
      const m = await mountCard()
      expect(m.iframe.getAttribute('src')).toBe(null)
      expect(m.frameWrap.children).toHaveLength(2)
      expect(m.phText.textContent).toBe('')
      expect(m.phSpin.classList.contains('hidden')).toBe(false)
    })

    it('managed ready: the iframe goes to the proxy on the loopback literal (jsdom opens the page as localhost)', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      expect(m.iframe.getAttribute('src')).toBe(CONSOLE)
      expect(m.pgConsole.querySelector('span')).toBe(m.phSpin)
      expect(m.ph.textContent).toBe('Loading ' + CONSOLE)
    })

    it('managed ready on a remote page: the proxy address follows the page host', async () => {
      remotePage()
      const m = await mountCard()
      await feed(m, READY_STATUS)
      expect(m.iframe.getAttribute('src')).toBe('http://100.1.2.3:41001/')
    })

    // The daemon no longer puts a consoleUrl on the wire: the card derives
    // the address from proxyPort alone. The fixture carries one anyway —
    // even a frame that names a console URL is not read, so a ready frame
    // without a proxy has no console to open and the frame stays empty.
    it('managed ready without a proxy: the frame stays empty even when the frame names a consoleUrl', async () => {
      const m = await mountCard()
      await feed(m, mng({ id: 'oc', state: 'ready', hostPort: 34567 }, { consoleUrl: 'http://127.0.0.1:34567/', connected: [], noauth: [] }))
      expect(m.iframe.getAttribute('src')).toBe(null)
    })

    it('an unreachable gateway keeps the console address', async () => {
      const m = await mountCard()
      await feed(m, UNREACHABLE)
      expect(m.iframe.getAttribute('src')).toBe(CONSOLE)
    })

    it('while the managed service is pending the console page shows its state in place of a frame', async () => {
      const m = await mountCard()
      await feed(m, MISSING)
      expect(m.iframe.getAttribute('src')).toBe(null)
      expect(m.frameWrap.children).toHaveLength(2)
      expect(m.frameWrap.children[1]).toBe(m.ph)
      expect(m.phText.textContent).toBe('Connector binary missing — install it from Settings → Plugins')
      // Missing is not progress: no spinner, the same as unavailable.
      expect(m.phSpin.classList.contains('hidden')).toBe(true)
      await feed(m, PULLING)
      expect(m.phText.textContent).toBe('Pulling connector image…')
      expect(m.phSpin.classList.contains('hidden')).toBe(false)
      await feed(m, mng({ id: 'oc', state: 'starting' }, { error: 'service_pending' }))
      expect(m.phText.textContent).toBe('Starting connector service…')
      expect(m.phSpin.classList.contains('hidden')).toBe(false)
    })

    it('an unavailable managed service shows the failure without a spinner', async () => {
      const m = await mountCard()
      await feed(m, mng({ id: 'oc', state: 'crashed', error: 'exit 137' }, { error: 'service_unavailable' }))
      expect(m.iframe.getAttribute('src')).toBe(null)
      expect(m.phText.textContent).toBe('Connector service failed: exit 137')
      expect(m.phSpin.classList.contains('hidden')).toBe(true)
    })

    // The frame is only re-addressed when the address changes: a status
    // re-render must not reload the console and drop its in-page state.
    it('a same-address status does not reassign the iframe src; a changed one does', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      m.iframe.dispatchEvent(new Event('load'))
      expect(m.frameWrap.children).toHaveLength(1)
      const setSpy = vi.spyOn(m.iframe, 'setAttribute')
      await feed(m, READY_STATUS)
      expect(setSpy.mock.calls.filter((c) => c[0] === 'src')).toHaveLength(0)
      expect(m.frameWrap.children).toHaveLength(1)
      // Service crashed after ready: the src goes away and the state shows.
      await feed(m, mng({ id: 'oc', state: 'crashed', error: 'exit 1' }, { error: 'service_unavailable' }))
      expect(m.iframe.getAttribute('src')).toBe(null)
      expect(m.frameWrap.children).toHaveLength(2)
      expect(m.phText.textContent).toBe('Connector service failed: exit 1')
      // Back on its feet: addressed again, the loading layer with it.
      await feed(m, mng({ ...READY, proxyPort: 41002 }, { connected: [], noauth: [] }))
      expect(m.iframe.getAttribute('src')).toBe('http://127.0.0.1:41002/')
      expect(m.ph.textContent).toBe('Loading http://127.0.0.1:41002/')
    })

    it('a channel close leaves the console frame on its last address', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      m.channel.closeCb!()
      expect(m.iframe.getAttribute('src')).toBe(CONSOLE)
    })

    it('the console URL is never persisted: a stale connector_console_url is ignored and nothing is written', async () => {
      localStorage.setItem('connector_console_url', 'http://stale:1')
      const m = await mountCard()
      await feed(m, READY_STATUS)
      expect(m.iframe.getAttribute('src')).toBe(CONSOLE)
      expect(localStorage.getItem('connector_console_url')).toBe('http://stale:1')
      expect(JSON.stringify(localStorage)).not.toContain('41001')
    })
  })

  describe('console loading placeholder', () => {
    it('the console view carries the loading layer with the address until the iframe load event', async () => {
      const m = await mountCard()
      m.swConsole.click()
      expect(m.pgConsole.classList.contains('hidden')).toBe(false)
      await feed(m, READY_STATUS)
      expect(m.frameWrap.children).toHaveLength(2)
      expect(m.frameWrap.children[1]).toBe(m.ph)
      expect(m.ph.children[0].className).toContain('apps-spin')
      expect(m.ph.textContent).toBe('Loading ' + CONSOLE)
      m.iframe.dispatchEvent(new Event('load'))
      expect(m.frameWrap.children).toHaveLength(1)
      expect(m.frameWrap.children[0]).toBe(m.iframe)
    })

    it('a changed address brings the loading layer back until the reload lands', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      m.iframe.dispatchEvent(new Event('load'))
      expect(m.frameWrap.children).toHaveLength(1)
      m.swConsole.click()
      await feed(m, mng({ ...READY, proxyPort: 41002 }, { connected: CONNECTED, noauth: NOAUTH }))
      expect(m.frameWrap.children).toHaveLength(2)
      expect(m.ph.textContent).toBe('Loading http://127.0.0.1:41002/')
    })

    it('a same-address status does not bring the loading layer back (no reload)', async () => {
      const m = await mountCard()
      await feed(m, READY_STATUS)
      m.iframe.dispatchEvent(new Event('load'))
      expect(m.frameWrap.children).toHaveLength(1)
      m.swConsole.click()
      await feed(m, READY_STATUS)
      expect(m.frameWrap.children).toHaveLength(1)
    })
  })

  describe('lifecycle', () => {
    it('cleanup closes the channel exactly once', async () => {
      const m = await mountCard()
      m.cleanup()
      expect(m.channel.close).toHaveBeenCalledTimes(1)
    })

    it('feeding after cleanup renders nothing', async () => {
      const m = await mountCard()
      m.cleanup()
      await feed(m, READY_STATUS)
      expect(m.appsBody.children).toHaveLength(0)
    })
  })
})
