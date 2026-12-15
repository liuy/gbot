import { describe, it, expect, vi, afterEach, beforeEach } from 'vitest'
import {
  collectArtifactWrites,
  artifactURL,
  confirmArtifactDownload,
  downloadArtifact,
  formatArtifactSize,
  createArtifactCard,
  createArtifactSheet,
  fetchArtifactList,
  isDownloadableArtifact,
  isGLTFArtifactName,
  isWalkToggleEnabled,
} from './artifact'
import { t } from './i18n'
import { renderIcon } from './icons'
import { __record } from './model_viewer_loader'
import type { Block } from './model'

// The component bundle import is the sheet's external dependency seam —
// stubbed with a recording factory. __record is the single mechanism tests
// read; the real module loads Google's <model-viewer> bundle from the
// daemon, which jsdom must never do (no WebGL). failNext flips the next
// loadModelViewer() call to rejection so the sheet's catch path runs.
vi.mock('./model_viewer_loader', () => {
  const loads: string[] = []
  const record = { loads, failNext: false }
  return {
    __record: record,
    MODEL_VIEWER_URL: '/assets/model-viewer.esm.js',
    loadModelViewer: () => {
      if (record.failNext) {
        record.failNext = false
        return Promise.reject(new Error('bundle offline'))
      }
      loads.push('load')
      return Promise.resolve()
    },
  }
})

function toolBlock(
  name: string,
  summary: string,
  state: 'running' | 'done' | 'error',
  children: Block[] = [],
): Block {
  return {
    kind: 'tool',
    id: name + '-' + summary + '-' + state + '-' + Math.random().toString(36).slice(2),
    name,
    summary,
    state,
    timingNs: 0,
    displayOutput: '',
    startedAt: 0,
    children,
  }
}

describe('collectArtifactWrites', () => {
  it('Write done with absolute artifacts path produces one card', () => {
    const blocks = [toolBlock('Write', '/home/u/.gbot/projects/abc/artifacts/game.html', 'done')]
    expect(collectArtifactWrites(blocks)).toEqual([
      { name: 'game.html', updated: false },
    ])
  })

  it('legacy relative artifacts/ prefix still produces a card (old transcripts)', () => {
    const blocks = [toolBlock('Write', 'artifacts/game.html', 'done')]
    expect(collectArtifactWrites(blocks)).toEqual([
      { name: 'game.html', updated: false },
    ])
  })

  it('absolute and legacy forms of the same file dedupe to one card', () => {
    const blocks = [
      toolBlock('Write', 'artifacts/game.html', 'done'),
      toolBlock('Edit', '/home/u/.gbot/projects/abc/artifacts/game.html', 'done'),
    ]
    expect(collectArtifactWrites(blocks)).toEqual([
      { name: 'game.html', updated: true },
    ])
  })

  it('Edit done marks updated', () => {
    const blocks = [toolBlock('Edit', '/pd/artifacts/game.html', 'done')]
    expect(collectArtifactWrites(blocks)).toEqual([
      { name: 'game.html', updated: true },
    ])
  })

  it('same-name Write then Edit dedupes to one card, updated from the LAST write', () => {
    const blocks = [
      toolBlock('Write', '/pd/artifacts/game.html', 'done'),
      toolBlock('Edit', '/pd/artifacts/game.html', 'done'),
    ]
    expect(collectArtifactWrites(blocks)).toEqual([
      { name: 'game.html', updated: true },
    ])
  })

  it('same-name Edit then Write dedupes to one card, updated from the LAST write', () => {
    const blocks = [
      toolBlock('Edit', '/pd/artifacts/game.html', 'done'),
      toolBlock('Write', '/pd/artifacts/game.html', 'done'),
    ]
    expect(collectArtifactWrites(blocks)).toEqual([
      { name: 'game.html', updated: false },
    ])
  })

  it('running and error tool states produce no card', () => {
    const blocks = [
      toolBlock('Write', '/pd/artifacts/running.html', 'running'),
      toolBlock('Write', '/pd/artifacts/failed.html', 'error'),
      toolBlock('Edit', '/pd/artifacts/failed-edit.html', 'error'),
    ]
    expect(collectArtifactWrites(blocks)).toEqual([])
  })

  it('non-artifact paths and Read tool produce no card', () => {
    const blocks = [
      toolBlock('Write', 'src/main.go', 'done'),
      toolBlock('Write', '/abs/src/main.go', 'done'),
      toolBlock('Write', '/home/u/game.html', 'done'),
      // "myartifacts" must not match the /artifacts/ segment.
      toolBlock('Write', '/x/myartifacts/foo.html', 'done'),
      toolBlock('Read', '/pd/artifacts/game.html', 'done'),
    ]
    expect(collectArtifactWrites(blocks)).toEqual([])
  })

  it('Write nested in tool children (sub-agent) produces a card', () => {
    const blocks = [
      toolBlock('Agent', 'explore', 'done', [
        toolBlock('Write', '/pd/artifacts/game.html', 'done'),
      ]),
    ]
    expect(collectArtifactWrites(blocks)).toEqual([
      { name: 'game.html', updated: false },
    ])
  })

  it('nested path keeps directory prefix in name', () => {
    const blocks = [toolBlock('Write', '/pd/artifacts/sub/game.html', 'done')]
    expect(collectArtifactWrites(blocks)).toEqual([
      { name: 'sub/game.html', updated: false },
    ])
  })
})

describe('artifactURL', () => {
  it('simple name maps to /artifacts/<name>', () => {
    expect(artifactURL('game.html')).toBe('/artifacts/game.html')
  })

  it('each segment is URI-encoded', () => {
    expect(artifactURL('a b/c.html')).toBe('/artifacts/a%20b/c.html')
  })
})

describe('formatArtifactSize', () => {
  it.each([
    [0, '0 B'],
    [999, '999 B'],
    [14541, '14.2 KB'],
    [5 * 1024 * 1024, '5.0 MB'],
  ])('%d bytes formats to %s', (bytes, expected) => {
    expect(formatArtifactSize(bytes)).toBe(expected)
  })
})

function stubFetchWithLength(len: string) {
  vi.stubGlobal(
    'fetch',
    vi.fn(async () => ({
      ok: true,
      headers: new Headers({ 'content-length': len }),
    })),
  )
}

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('createArtifactCard', () => {
  it('renders preview iframe, title, and size from HEAD content-length', async () => {
    stubFetchWithLength('14541')
    const card = createArtifactCard({ name: 'game.html', updated: false }, () => {})

    const iframe = card.querySelector('.card-preview iframe') as HTMLIFrameElement
    // jsdom absolutizes the .src IDL property — the attribute keeps the literal.
    expect(iframe.getAttribute('src')).toBe('/artifacts/game.html')
    expect(iframe.getAttribute('loading')).toBe('lazy')
    // No-scripts sandbox: a thumbnail iframe page would otherwise run its
    // JS/WebGL forever (offscreen iframes are not throttled), one live page
    // per card in the chat.
    expect(iframe.getAttribute('sandbox')).toBe('')
    expect(iframe.getAttribute('tabindex')).toBe('-1')
    expect((card.querySelector('.card-title') as HTMLElement).textContent).toBe('game.html')
    await vi.waitFor(() => {
      expect(card.querySelector('.card-meta-inline')?.textContent).toContain('14.2 KB')
    })
  })

  it('fetch HEAD url is the artifact url', () => {
    const fetchMock = vi.fn(async () => ({
      ok: false,
      headers: new Headers(),
    }))
    vi.stubGlobal('fetch', fetchMock)
    createArtifactCard({ name: 'game.html', updated: false }, () => {})
    expect(fetchMock).toHaveBeenCalledWith(
      '/artifacts/game.html',
      expect.objectContaining({ method: 'HEAD' }),
    )
  })

  it('updated card shows stale class, fresh dot, and Updated text; plain card shows none', async () => {
    stubFetchWithLength('1')
    const stale = createArtifactCard({ name: 'a.html', updated: true }, () => {})
    const fresh = createArtifactCard({ name: 'b.html', updated: false }, () => {})

    expect(stale.classList.contains('stale')).toBe(true)
    expect(stale.querySelector('.card-fresh-dot')).toBeTruthy()
    expect(stale.querySelector('.card-updated')?.textContent).toBe('Updated')
    expect(fresh.classList.contains('stale')).toBe(false)
    expect(fresh.querySelector('.card-fresh-dot')).toBeNull()
    expect(fresh.querySelector('.card-updated')).toBeNull()
  })

  it('nested name shows basename title but full-path iframe src', async () => {
    stubFetchWithLength('10')
    const card = createArtifactCard({ name: 'sub/game.html', updated: false }, () => {})
    expect((card.querySelector('.card-title') as HTMLElement).textContent).toBe('game.html')
    expect((card.querySelector('.card-preview iframe') as HTMLIFrameElement).getAttribute('src')).toBe(
      '/artifacts/sub/game.html',
    )
  })

  it('failed HEAD shows em-dash placeholder', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => {
        throw new Error('network down')
      }),
    )
    const card = createArtifactCard({ name: 'game.html', updated: false }, () => {})
    await vi.waitFor(() => {
      expect(card.querySelector('.card-meta-inline')?.textContent).toContain('—')
    })
  })

  it('click fires onOpen with the artifact name and consumes the stale marker', () => {
    stubFetchWithLength('1')
    const opened: string[] = []
    const card = createArtifactCard({ name: 'game.html', updated: true }, (name) => {
      opened.push(name)
    })
    ;(card as HTMLElement).click()
    expect(opened).toEqual(['game.html'])
    expect(card.classList.contains('stale')).toBe(false)
  })
  it('downloadable name leaves .card-preview empty (an iframe would auto-download on scroll)', () => {
    stubFetchWithLength('68000000')
    const card = createArtifactCard({ name: 'app.apk', updated: false }, () => {})
    expect(card.querySelector('.card-preview')).toBeTruthy()
    expect(card.querySelectorAll('iframe')).toHaveLength(0)
    expect((card.querySelector('.card-preview') as HTMLElement).innerHTML).toBe('')
    // The card itself stays clickable — the confirm path hangs off it.
    const opened: string[] = []
    const clickable = createArtifactCard({ name: 'app.apk', updated: false }, (name) => {
      opened.push(name)
    })
    clickable.click()
    expect(opened).toEqual(['app.apk'])
  })

  it('image card keeps the iframe thumbnail (browsers render images natively)', () => {
    stubFetchWithLength('20480')
    const card = createArtifactCard({ name: 'pic.png', updated: false }, () => {})
    const iframe = card.querySelector('.card-preview iframe') as HTMLIFrameElement | null
    expect(iframe).not.toBeNull()
    expect(iframe!.getAttribute('src')).toBe('/artifacts/pic.png')
  })
})

// jsdom's default innerHeight is not pinned by any in-repo test — stub it so
// the drag-math expectations below are exact.
function stubViewportHeight(px: number) {
  vi.stubGlobal('innerHeight', px)
}

// Re-assigning the same src does not change the attribute, so attribute
// before/after comparison cannot observe a reload. Spying on the property
// setter is the only reliable signal.
function spyFrameSrcSetter(
  frame: HTMLIFrameElement,
): { calls: unknown[]; restore: () => void } {
  const desc = Object.getOwnPropertyDescriptor(HTMLIFrameElement.prototype, 'src')!
  const calls: unknown[] = []
  Object.defineProperty(frame, 'src', {
    configurable: true,
    get: desc.get,
    set: (v: unknown) => {
      calls.push(v)
      desc.set!.call(frame, v)
    },
  })
  return {
    calls,
    restore: () => {
      delete (frame as Partial<HTMLIFrameElement> & { src?: unknown }).src
    },
  }
}

describe('createArtifactSheet', () => {
  beforeEach(() => {
    __record.loads.length = 0
  })

  function makeSheet() {
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    const handle = sheet.root.querySelector('.sheet-handle') as HTMLElement
    const frame = sheet.root.querySelector('iframe') as HTMLIFrameElement
    const pointer = (el: HTMLElement, type: string, clientY: number) => {
      el.dispatchEvent(new PointerEvent(type, { clientY, bubbles: true, cancelable: true }))
    }
    return { sheet, handle, frame, pointer }
  }

  it('starts collapsed at 0px and closed', () => {
    stubViewportHeight(768)
    const { sheet } = makeSheet()
    expect(sheet.root.style.height).toBe('0px')
    expect(sheet.isOpen()).toBe(false)
  })

  it('open sets 70% height and iframe src, no sandbox attribute', () => {
    stubViewportHeight(768)
    const { sheet, frame } = makeSheet()
    sheet.open('game.html')
    expect(sheet.root.style.height).toBe('70%')
    expect(sheet.isOpen()).toBe(true)
    expect(frame.getAttribute('src')).toBe('/artifacts/game.html')
    // Sandbox lives on the response CSP header (allow-scripts
    // allow-same-origin). An attribute without allow-same-origin would
    // re-opaque the origin and kill localStorage.
    expect(frame.getAttribute('sandbox')).toBeNull()
  })

  it('open on a .glb swaps to the 3D host and blanks the iframe', () => {
    stubViewportHeight(768)
    const { sheet, frame } = makeSheet()
    sheet.open('model.glb')
    expect(frame.getAttribute('src')).toBe('about:blank')
    expect(frame.style.display).toBe('none')
    expect((sheet.root.querySelector('.gltf-host') as HTMLElement).style.display).toBe('')
    expect(__record.loads).toEqual(['load'])
  })

  it('MODEL.GLB and scene.gltf take the same branch (case-insensitive extensions)', () => {
    stubViewportHeight(768)
    const { sheet, frame } = makeSheet()
    sheet.open('MODEL.GLB')
    expect(frame.getAttribute('src')).toBe('about:blank')
    sheet.open('scene.gltf')
    expect(frame.getAttribute('src')).toBe('about:blank')
    expect(__record.loads).toEqual(['load', 'load'])
  })

  it('open on a non-glTF artifact keeps the iframe branch, viewer never opens', () => {
    stubViewportHeight(768)
    const { sheet, frame } = makeSheet()
    sheet.open('pic.png')
    expect(frame.getAttribute('src')).toBe('/artifacts/pic.png')
    expect(frame.style.display).toBe('')
    expect((sheet.root.querySelector('.gltf-host') as HTMLElement).style.display).toBe('none')
    expect(__record.loads).toEqual([])
  })

  it('the download chip is permanent bar chrome, ghost-styled, and labeled', () => {
    stubViewportHeight(768)
    const { sheet } = makeSheet()
    const btn = sheet.root.querySelector('[data-artifact-download]') as HTMLElement
    expect(btn).not.toBeNull()
    // No per-type .hidden toggling exists anymore — the chip rides the bar
    // visibly even on a never-opened sheet.
    expect(btn.classList.contains('hidden')).toBe(false)
    expect(btn.className).toBe('flex items-center justify-center transition-colors btn-press text-t2 hover:text-t1 cursor-pointer select-none p-2')
    expect((btn as HTMLButtonElement).type).toBe('button')
    expect(btn.getAttribute('aria-label')).toBe(t('artifactDownload'))
    expect(btn.getAttribute('data-i18n-aria')).toBe('artifactDownload')
  })

  it('every FILE open keeps the download button visible', () => {
    stubViewportHeight(768)
    const { sheet } = makeSheet()
    const btn = () => sheet.root.querySelector('[data-artifact-download]') as HTMLElement
    for (const name of ['pic.png', 'game.html', 'model.glb']) {
      sheet.open(name)
      expect(btn().classList.contains('hidden')).toBe(false)
    }
  })

  it('download button click downloads the artifact actually open, retargeted per open', () => {
    stubViewportHeight(768)
    const clicked: HTMLAnchorElement[] = []
    const clickSpy = vi
      .spyOn(HTMLAnchorElement.prototype, 'click')
      .mockImplementation(function (this: HTMLAnchorElement) {
        clicked.push(this)
      })
    try {
      const { sheet } = makeSheet()
      sheet.open('sub/pic.png')
      ;(sheet.root.querySelector('[data-artifact-download]') as HTMLElement).click()
      // A later open retargets the chip — clicking again downloads the new
      // open artifact, not the previous one.
      sheet.open('game.html')
      ;(sheet.root.querySelector('[data-artifact-download]') as HTMLElement).click()
    } finally {
      clickSpy.mockRestore()
    }
    expect(clicked).toHaveLength(2)
    expect(clicked[0].getAttribute('href')).toBe('/artifacts/sub/pic.png')
    expect(clicked[0].getAttribute('download')).toBe('sub/pic.png')
    expect(clicked[1].getAttribute('href')).toBe('/artifacts/game.html')
    expect(clicked[1].getAttribute('download')).toBe('game.html')
  })

  it('glTF → HTML switch tears the model-viewer down and restores the iframe', async () => {
    stubViewportHeight(768)
    const { sheet, frame } = makeSheet()
    sheet.open('model.glb')
    await vi.waitFor(() => expect(sheet.root.querySelector('model-viewer')).not.toBeNull())
    sheet.open('game.html')
    expect(sheet.root.querySelector('model-viewer')).toBeNull()
    expect(frame.getAttribute('src')).toBe('/artifacts/game.html')
    expect(frame.style.display).toBe('')
    expect((sheet.root.querySelector('.gltf-host') as HTMLElement).style.display).toBe('none')
  })

  it('close() during a pending bundle import keeps the collapsed sheet empty', async () => {
    stubViewportHeight(768)
    const { sheet } = makeSheet()
    sheet.open('model.glb')
    // Collapse before the import continuation runs: the !opened guard must
    // suppress the late mount into the collapsed sheet.
    sheet.close()
    // Deterministic microtask drain: the import continuation is microtask
    // work, so draining beats a timeout wait (weak scanner bans those).
    for (let i = 0; i < 5; i++) await Promise.resolve()
    expect(sheet.root.querySelector('model-viewer')).toBeNull()
    expect(sheet.root.style.height).toBe('0px')
  })

  it('reload with a glTF current remounts it with the same URL', async () => {
    stubViewportHeight(768)
    const { sheet, frame } = makeSheet()
    sheet.open('model.glb')
    const spy = spyFrameSrcSetter(frame)
    sheet.reload()
    // Viewer reload is a remount, not a frame src touch.
    expect(spy.calls).toHaveLength(0)
    // The component module is already registered in the page — the remount
    // does not re-import it.
    expect(__record.loads).toEqual(['load'])
    spy.restore()
  })

  it('reload on a collapsed sheet is a no-op (no GPU resurrection at 0px)', async () => {
    stubViewportHeight(768)
    const { sheet, frame } = makeSheet()
    sheet.open('model.glb')
    sheet.close()
    sheet.reload()
    // Deterministic microtask drain: the pending bundle import continuation
    // must not mount either (close-during-import guard).
    for (let i = 0; i < 5; i++) await Promise.resolve()
    expect(sheet.root.querySelector('model-viewer')).toBeNull()
    expect(sheet.root.style.height).toBe('0px')
    // The HTML branch self-assign is suppressed too.
    sheet.open('game.html')
    sheet.close()
    const htmlSpy = spyFrameSrcSetter(frame)
    sheet.reload()
    expect(htmlSpy.calls).toEqual([])
    htmlSpy.restore()
  })

  it('single click on handle (no movement) collapses the sheet', () => {
    stubViewportHeight(768)
    const { sheet, handle, pointer, frame } = makeSheet()
    sheet.open('game.html')
    pointer(handle, 'pointerdown', 100)
    pointer(handle, 'pointerup', 100)
    expect(sheet.root.style.height).toBe('0px')
    expect(sheet.isOpen()).toBe(false)
    // Collapse unloads the embedded page: a collapsed sheet keeps its iframe
    // alive, and the page's JS/WebGL would keep running at zero height.
    expect(frame.getAttribute('src')).toBe('about:blank')
  })

  it('onSelfClose fires once per close: handle tap, then a second tap re-closes', () => {
    stubViewportHeight(768)
    const onSelfClose = vi.fn()
    const sheet = createArtifactSheet({ onSelfClose })
    document.body.appendChild(sheet.root)
    const handle = sheet.root.querySelector('.sheet-handle') as HTMLElement
    sheet.open('a.html')
    handle.dispatchEvent(new PointerEvent('pointerdown', { clientY: 100, bubbles: true, cancelable: true }))
    handle.dispatchEvent(new PointerEvent('pointerup', { clientY: 100, bubbles: true, cancelable: true }))
    expect(sheet.root.style.height).toBe('0px')
    expect(onSelfClose).toHaveBeenCalledTimes(1)
    // maybeDrag reset by the first endDrag: a second tap walks the same slop
    // close path. Each close fires once; the shell's guard digests repeats.
    handle.dispatchEvent(new PointerEvent('pointerdown', { clientY: 100, bubbles: true, cancelable: true }))
    handle.dispatchEvent(new PointerEvent('pointerup', { clientY: 100, bubbles: true, cancelable: true }))
    expect(onSelfClose).toHaveBeenCalledTimes(2)
  })

  it('mobile byte pin: no opts constructor keeps the sheet class, height, parent, and hosted classes absent', () => {
    stubViewportHeight(768)
    const parent = document.createElement('div')
    const sheet = createArtifactSheet()
    parent.appendChild(sheet.root)
    expect(sheet.root.className).toBe('artifact-sheet')
    sheet.open('a.html')
    expect(sheet.root.style.height).toBe('70%')
    expect(sheet.root.parentElement).toBe(parent)
    expect(sheet.root.classList.contains('pane-hosted')).toBe(false)
    expect(sheet.root.classList.contains('pane-hosted-page')).toBe(false)
  })

  it('a builtin game opens with its localized display name as the title (L22)', () => {
    stubViewportHeight(768)
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    sheet.open('chess')
    const name = sheet.root.querySelector('[data-artifact-name]') as HTMLElement
    expect(name.textContent).toBe(t('sidebarGameChess'))
    // Game titles carry the i18n anchor so a locale switch rewrites the
    // open sheet's title in place.
    expect(name.getAttribute('data-i18n')).toBe('sidebarGameChess')
    // A game panel: the bar carries the game's own glyph and the download
    // affordance hides (a built-in game is not a downloadable product).
    const icon = sheet.root.querySelector('[data-artifact-bar-icon]') as HTMLElement
    expect(icon.innerHTML).toContain('<svg')
    expect(icon.innerHTML).toContain('帅')
    // Exact attr value: the anchor doubles as a stable query key.
    expect(icon.getAttribute('data-artifact-bar-icon')).toBe('')
    const dl = sheet.root.querySelector('[data-artifact-download]') as HTMLElement
    expect(dl.classList.contains('hidden')).toBe(true)
    // A plain file name has no anchor (retranslate must not clobber it).
    sheet.open('notes.txt')
    expect(name.getAttribute('data-i18n')).toBeNull()
    expect(name.textContent).toBe('notes.txt')
    // File branch of the panel-state swap: file icon back, download back.
    expect(icon.innerHTML).not.toContain('帅')
    expect(dl.classList.contains('hidden')).toBe(false)
    sheet.open('chess')
    // And back to the game panel: glyph + hidden download again.
    expect(icon.innerHTML).toContain('帅')
    expect(dl.classList.contains('hidden')).toBe(true)
    // Only the title derives a display name: the id stays the artifact key
    // for the URL, downloads and docked-row highlighting.
    expect(sheet.current()).toBe('chess')
    expect(sheet.root.querySelector('iframe')!.getAttribute('src')).toBe('/artifacts/chess')
  })

  it('phone open mounts the bar: ‹ back first, file icon, name, meta, actions; handle stays last', () => {
    stubViewportHeight(768)
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    sheet.open('sub/game.html')
    expect(sheet.root.classList.contains('pane-hosted')).toBe(false)
    const bar = sheet.root.querySelector('[data-artifact-bar]') as HTMLElement
    expect(sheet.root.firstElementChild).toBe(bar)
    expect(bar.className).toBe('flex items-center gap-[7px] px-3.5 h-11 text-[11px] text-t2')
    const [back, icon, name, meta, actions] = Array.from(bar.children) as HTMLElement[]
    expect(back.tagName).toBe('SPAN')
    expect(back.getAttribute('data-artifact-back')).toBe('')
    expect(back.className).toBe('text-t2 cursor-pointer select-none -ml-1.5 flex items-center')
    expect(back.querySelector('svg')?.outerHTML).toBe(
      renderIcon('chevron-left', { size: 16 }).outerHTML,
    )
    expect(icon.className).toBe('flex shrink-0 items-center text-t3')
    expect(icon.querySelector('svg')?.outerHTML).toBe(renderIcon('file', { size: 15 }).outerHTML)
    expect(name.textContent).toBe('sub/game.html')
    expect(name.getAttribute('data-artifact-name')).toBe('')
    expect(Array.from(meta.children).map((c) => c.classList[0])).toEqual([
      'walk-loading',
      'walk-hint',
    ])
    const [dlChip, walkChip] = Array.from(actions.children) as HTMLElement[]
    expect(dlChip.getAttribute('data-artifact-download')).toBe('')
    expect(walkChip.classList.contains('walk-toggle')).toBe(true)
    // The overlay stack is gone: the bar is the controls' only home.
    expect(sheet.root.querySelector('.sheet-ui')).toBeNull()
    // The phone handle stays the last child — primary dismissal; the
    // pane-hosted rule hides it only in the desktop pane.
    expect(sheet.root.lastElementChild).toBe(sheet.root.querySelector('.sheet-handle'))
    expect(Array.from(sheet.root.children).map((c) => c.className)).toEqual([
      'flex items-center gap-[7px] px-3.5 h-11 text-[11px] text-t2',
      '',
      'gltf-host',
      'sheet-handle',
    ])
  })

  it('the phone bar ‹ runs close(): onSelfClose fires once and the sheet collapses', () => {
    stubViewportHeight(768)
    const onSelfClose = vi.fn()
    const sheet = createArtifactSheet({ onSelfClose })
    document.body.appendChild(sheet.root)
    sheet.open('game.html')
    ;(sheet.root.querySelector('[data-artifact-back]') as HTMLElement).click()
    expect(sheet.isOpen()).toBe(false)
    expect(sheet.root.style.height).toBe('0px')
    expect(onSelfClose).toHaveBeenCalledTimes(1)
    expect(sheet.root.classList.contains('pane-hosted')).toBe(false)
    expect(sheet.root.querySelector('[data-artifact-bar]')).not.toBeNull()
  })

  it('dragging down grows height continuously and stays open on release', () => {
    stubViewportHeight(768)
    const { sheet, handle, pointer } = makeSheet()
    sheet.open('game.html')
    pointer(handle, 'pointerdown', 500)
    pointer(handle, 'pointermove', 600)
    // 70 + 100/768*100 = 83.02 → rounded before writing.
    expect(sheet.root.style.height).toBe('83%')
    pointer(handle, 'pointerup', 600)
    expect(sheet.isOpen()).toBe(true)
    expect(sheet.root.style.height).toBe('83%')
  })

  it('release below 15% collapses the sheet', () => {
    stubViewportHeight(768)
    const { sheet, handle, pointer } = makeSheet()
    sheet.open('game.html')
    pointer(handle, 'pointerdown', 500)
    // 70 - 450/768*100 = 11.4% — above the drag floor, below the close line.
    pointer(handle, 'pointermove', 50)
    expect(sheet.root.style.height).toBe('11%')
    pointer(handle, 'pointerup', 50)
    expect(sheet.root.style.height).toBe('0px')
    expect(sheet.isOpen()).toBe(false)
  })

  it('drag clamps at 92% upward and 10% during drag (release decides close)', () => {
    stubViewportHeight(768)
    const { sheet, handle, pointer } = makeSheet()
    sheet.open('game.html')
    pointer(handle, 'pointerdown', 100)
    pointer(handle, 'pointermove', 600)
    expect(sheet.root.style.height).toBe('92%')

    sheet.open('game.html')
    pointer(handle, 'pointerdown', 700)
    pointer(handle, 'pointermove', 100)
    expect(sheet.root.style.height).toBe('10%')
    // Floor only bounds the drag; release still applies the 15% close rule.
    pointer(handle, 'pointerup', 100)
    expect(sheet.root.style.height).toBe('0px')
  })

  it('reopen after a drag resets to 70% (no height memory)', () => {
    stubViewportHeight(768)
    const { sheet, handle, pointer } = makeSheet()
    sheet.open('game.html')
    pointer(handle, 'pointerdown', 100)
    pointer(handle, 'pointermove', 400)
    expect(sheet.root.style.height).toBe('92%')
    sheet.open('game.html')
    expect(sheet.root.style.height).toBe('70%')
  })

  it('reload re-assigns the iframe src exactly once', () => {
    stubViewportHeight(768)
    const { sheet, frame } = makeSheet()
    sheet.open('game.html')
    const spy = spyFrameSrcSetter(frame)
    sheet.reload()
    expect(spy.calls).toHaveLength(1)
    expect(spy.calls[0]).toBe(frame.src)
    spy.restore()
  })

  it('pointercancel during a drag is treated as release', () => {
    stubViewportHeight(768)
    const { sheet, handle, pointer } = makeSheet()
    sheet.open('game.html')
    pointer(handle, 'pointerdown', 500)
    pointer(handle, 'pointermove', 600)
    pointer(handle, 'pointercancel', 600)
    expect(sheet.root.style.height).toBe('83%')
    expect(sheet.isOpen()).toBe(true)

    sheet.open('game.html')
    pointer(handle, 'pointerdown', 500)
    pointer(handle, 'pointermove', 50)
    pointer(handle, 'pointercancel', 50)
    expect(sheet.root.style.height).toBe('0px')
  })
})

describe('createArtifactSheet hosted in the desktop pane', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  function makeHosted(onSelfClose?: () => void) {
    const sheet = createArtifactSheet(onSelfClose ? { onSelfClose } : {})
    document.body.appendChild(sheet.root)
    return sheet
  }
  const barOf = (sheet: ReturnType<typeof createArtifactSheet>) =>
    sheet.root.querySelector('[data-artifact-bar]') as HTMLElement

  it('hosted open marks the root pane-hosted and prepends a 44px bar: ‹ back · file icon · name · meta · actions', () => {
    stubViewportHeight(768)
    const sheet = makeHosted()
    sheet.open('sub/game.html', { hosted: true })
    expect(sheet.root.classList.contains('pane-hosted')).toBe(true)
    const bar = barOf(sheet)
    expect(sheet.root.firstElementChild).toBe(bar)
    expect(bar.className).toBe('flex items-center gap-[7px] px-3.5 h-11 text-[11px] text-t2')
    expect(bar.getAttribute('data-artifact-bar')).toBe('')
    const [back, icon, name, meta, actions] = Array.from(bar.children) as HTMLElement[]
    expect(back.tagName).toBe('SPAN')
    expect(back.getAttribute('data-artifact-back')).toBe('')
    expect(back.className).toBe('text-t2 cursor-pointer select-none -ml-1.5 flex items-center')
    expect(back.querySelector('svg')?.outerHTML).toBe(
      renderIcon('chevron-left', { size: 16 }).outerHTML,
    )
    expect(icon.className).toBe('flex shrink-0 items-center text-t3')
    expect(icon.querySelector('svg')?.outerHTML).toBe(renderIcon('file', { size: 15 }).outerHTML)
    expect(name.textContent).toBe('sub/game.html')
    expect(name.className).toBe('min-w-0 truncate text-[13px] font-semibold text-t1')
    expect(name.getAttribute('data-artifact-name')).toBe('')
    expect(meta.getAttribute('data-artifact-meta')).toBe('')
    expect(meta.className).toBe('flex min-w-0 flex-1 items-center gap-2 overflow-hidden')
    expect(actions.getAttribute('data-artifact-actions')).toBe('')
    expect(actions.className).toBe('flex shrink-0 items-center gap-1')
    // The ✕ close button is gone: no BUTTON among the bar's direct children
    // (the walk/download buttons live inside the actions span), the old
    // close affordance's label appears nowhere, and no ✕ glyph remains.
    expect(Array.from(bar.children).some((c) => c.tagName === 'BUTTON')).toBe(false)
    expect(bar.querySelector(`[aria-label="${t('artifactClose')}"]`)).toBeNull()
    expect(bar.textContent).not.toContain('✕')
    // Sheet state is the phone path's otherwise.
    expect(sheet.root.style.height).toBe('70%')
    expect((sheet.root.querySelector('iframe') as HTMLIFrameElement).getAttribute('src')).toBe(
      '/artifacts/sub/game.html',
    )
  })

  it('hosted open shows download + walk in the bar and no overlay stack', () => {
    stubViewportHeight(768)
    const sheet = makeHosted()
    sheet.open('pic.png', { hosted: true })
    const bar = barOf(sheet)
    const actions = bar.querySelector('[data-artifact-actions]') as HTMLElement
    const [dlChip, walkChip] = Array.from(actions.children) as HTMLElement[]
    expect(dlChip.getAttribute('data-artifact-download')).toBe('')
    expect(dlChip.classList.contains('hidden')).toBe(false)
    expect(walkChip.classList.contains('walk-toggle')).toBe(true)
    const meta = bar.querySelector('[data-artifact-meta]') as HTMLElement
    expect(Array.from(meta.children).map((c) => c.classList[0])).toEqual(['walk-loading', 'walk-hint'])
    expect(sheet.root.querySelector('.sheet-ui')).toBeNull()
    // The phone handle stays the last child; the pane-hosted CSS rule hides it.
    expect(sheet.root.lastElementChild).toBe(sheet.root.querySelector('.sheet-handle'))
  })

  it('‹ runs close(): onSelfClose fires exactly once and the sheet returns to the phone shape', () => {
    stubViewportHeight(768)
    const onSelfClose = vi.fn()
    const sheet = makeHosted(onSelfClose)
    sheet.open('game.html', { hosted: true })
    ;(barOf(sheet).querySelector('[data-artifact-back]') as HTMLElement).click()
    expect(sheet.isOpen()).toBe(false)
    expect(sheet.root.style.height).toBe('0px')
    expect(onSelfClose).toHaveBeenCalledTimes(1)
    expect(sheet.root.classList.contains('pane-hosted')).toBe(false)
    // The bar is permanent chrome — hosted or phone, it rides along.
    expect(sheet.root.querySelector('[data-artifact-bar]')).not.toBeNull()
    expect(Array.from(sheet.root.children).map((c) => c.className)).toEqual([
      'flex items-center gap-[7px] px-3.5 h-11 text-[11px] text-t2',
      '',
      'gltf-host',
      'sheet-handle',
    ])
  })

  it('a phone open after a hosted one keeps the bar; the DOM is byte-identical to a never-hosted sheet', () => {
    stubViewportHeight(768)
    const sheet = makeHosted()
    sheet.open('game.html', { hosted: true })
    sheet.open('game.html')
    const fresh = createArtifactSheet()
    fresh.open('game.html')
    expect(sheet.root.className).toBe('artifact-sheet')
    expect(sheet.root.querySelector('[data-artifact-bar]')).not.toBeNull()
    expect(sheet.root.innerHTML).toBe(fresh.root.innerHTML)
  })

  it('hosted glTF: the walk toggle works from the bar, spinner and hint land in the meta slot', async () => {
    stubViewportHeight(768)
    const sheet = makeHosted()
    sheet.open('model.glb', { hosted: true })
    await vi.waitFor(() => expect(sheet.root.querySelector('model-viewer')).not.toBeNull())
    const bar = barOf(sheet)
    const toggle = bar.querySelector('.walk-toggle') as HTMLButtonElement
    expect(toggle.style.display).toBe('')
    toggle.click()
    expect(sheet.root.dataset.walk).toBe('entering')
    const meta = bar.querySelector('[data-artifact-meta]') as HTMLElement
    expect(meta.querySelector('.walk-loading')?.textContent).toBe(t('walkIndexing'))
    expect(meta.querySelector('.walk-hint.visible')).not.toBeNull()
    // Every type downloads from the bar — glTF included.
    expect((bar.querySelector('[data-artifact-download]') as HTMLElement).classList.contains('hidden')).toBe(false)
  })
})

describe('isWalkToggleEnabled', () => {
  it.each([
    ['', true],
    ['?walk-off', false],
    ['?a=1&walk-off=1', false],
    ['?walk-offx=1', true],
    ['?other=walk-off', true],
  ])('%s gates to %s', (search, want) => {
    expect(isWalkToggleEnabled(search)).toBe(want)
  })
})

describe('createArtifactSheet walk mode', () => {
  // Sheets stay attached across a test's assertions (two sheets live at once
  // in the ?walk-off case), so cleanup is deferred to afterEach.
  const sheetRoots: HTMLElement[] = []
  const matchMediaRestores: (() => void)[] = []
  beforeEach(() => {
    __record.loads.length = 0
  })
  afterEach(() => {
    window.history.replaceState(null, '', '/')
    for (const root of sheetRoots) root.remove()
    sheetRoots.length = 0
    for (const restore of matchMediaRestores) restore()
    matchMediaRestores.length = 0
    // jsdom has no maxTouchPoints of its own — restore 0, not a delete
    // (undefined would defeat the `<= 0` desktop guard).
    Object.defineProperty(navigator, 'maxTouchPoints', {
      configurable: true,
      value: 0,
    })
    delete (document as { pointerLockElement?: unknown }).pointerLockElement
  })

  // jsdom defaults: maxTouchPoints 0 (desktop), no pointer lock API. The
  // overrides shadow the properties with configurable own ones so the
  // afterEach delete restores the defaults.
  const setTouchDevice = (points: number) => {
    Object.defineProperty(navigator, 'maxTouchPoints', {
      configurable: true,
      value: points,
    })
    // setWalkHint tests coarse-pointer first; jsdom's matchMedia never
    // matches, so pin it to the fixture's intent.
    const orig = window.matchMedia
    window.matchMedia = ((q: string) =>
      ({ matches: points > 0, media: q, onchange: null, addEventListener: () => {}, removeEventListener: () => {}, addListener: () => {}, dispatchEvent: () => false })) as unknown as typeof matchMedia
    matchMediaRestores.push(() => { window.matchMedia = orig })
  }

  function makeWalkSheet() {
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    sheetRoots.push(sheet.root)
    const toggle = sheet.root.querySelector('.walk-toggle') as HTMLButtonElement
    const spinner = sheet.root.querySelector('.walk-loading') as HTMLElement
    const hint = sheet.root.querySelector('.walk-hint') as HTMLElement
    const openGlb = async (name = 'model.glb') => {
      sheet.open(name)
      await vi.waitFor(() =>
        expect(sheet.root.querySelector('model-viewer')).not.toBeNull(),
      )
      return sheet.root.querySelector('model-viewer') as HTMLElement
    }
    return { sheet, toggle, spinner, hint, openGlb }
  }

  it('renders the walk toggle for a GLB unless ?walk-off', async () => {
    const shown = makeWalkSheet()
    await shown.openGlb()
    expect(shown.toggle.style.display).toBe('')
    shown.sheet.open('game.html')
    expect(shown.toggle.style.display).toBe('none')

    window.history.replaceState(null, '', '/?walk-off')
    const hidden = makeWalkSheet()
    await hidden.openGlb()
    expect(hidden.toggle.style.display).toBe('none')
    window.history.replaceState(null, '', '/')
  })
  it('the walk toggle recovers from none after html-then-glb and close-then-glb', async () => {
    // syncWalkToggle must write '' (not just any truthy value): a garbage
    // write is dropped by the CSSOM, so the display would stay 'none' from
    // the previous hidden state and the toggle would never come back.
    const w = makeWalkSheet()
    w.sheet.open('game.html')
    expect(w.toggle.style.display).toBe('none')
    w.sheet.open('model.glb')
    await vi.waitFor(() =>
      expect(w.sheet.root.querySelector('model-viewer')).not.toBeNull(),
    )
    expect(w.toggle.style.display).toBe('')
    w.sheet.close()
    w.sheet.open('model.glb')
    await vi.waitFor(() =>
      expect(w.sheet.root.querySelector('model-viewer')).not.toBeNull(),
    )
    expect(w.toggle.style.display).toBe('')
  })

  it('toggle click enters walk: attribute set, dataset entering, spinner indexing, toggle becomes door icon', async () => {
    const { sheet, toggle, spinner, openGlb } = makeWalkSheet()
    const el = await openGlb()
    toggle.click()
    expect(el.getAttribute('walk')).toBe('')
    expect(sheet.root.dataset.walk).toBe('entering')
    expect(spinner.style.display).toBe('')
    expect(spinner.classList.contains('failed')).toBe(false)
    expect(spinner.textContent).toBe(t('walkIndexing'))
    // Walk state is icon-only: no text, the door glyph, an a11y label.
    expect(toggle.classList.contains('icon-only')).toBe(true)
    expect(toggle.textContent).toBe('')
    expect(toggle.querySelector('svg')).not.toBeNull()
    expect(toggle.getAttribute('aria-label')).toBe(t('walkExit'))
  })

  it('walk-indexed moves entering to active and hides the spinner', async () => {
    const { sheet, toggle, spinner, openGlb } = makeWalkSheet()
    const el = await openGlb()
    toggle.click()
    el.dispatchEvent(new CustomEvent('walk-indexed'))
    expect(sheet.root.dataset.walk).toBe('active')
    expect(spinner.style.display).toBe('none')
  })

  it('walk-error while entering exits to orbit and shows walkFailed until the next toggle', async () => {
    const { sheet, toggle, spinner, openGlb } = makeWalkSheet()
    const el = await openGlb()
    toggle.click()
    el.dispatchEvent(new CustomEvent('walk-error', { detail: { message: 'x' } }))
    expect(el.getAttribute('walk')).toBeNull()
    expect(sheet.root.dataset.walk).toBe('')
    expect(spinner.style.display).toBe('')
    expect(spinner.classList.contains('failed')).toBe(true)
    expect(spinner.textContent).toBe(t('walkFailed'))
    expect(toggle.textContent).toBe(t('walkEnter'))

    toggle.click()
    expect(el.getAttribute('walk')).toBe('')
    expect(sheet.root.dataset.walk).toBe('entering')
    expect(spinner.classList.contains('failed')).toBe(false)
    expect(spinner.textContent).toBe(t('walkIndexing'))
  })

  it('no-walkable-floor refusal exits, hides the toggle, and names the model', async () => {
    const { sheet, toggle, spinner, openGlb } = makeWalkSheet()
    const el = await openGlb()
    toggle.click()
    expect(sheet.root.dataset.walk).toBe('entering')
    el.dispatchEvent(new CustomEvent('walk-error', { detail: { message: 'no-walkable-floor' } }))
    expect(el.getAttribute('walk')).toBeNull()
    expect(sheet.root.dataset.walk).toBe('')
    expect(spinner.style.display).toBe('')
    expect(spinner.textContent).toBe(t('walkNoFloor'))
    // Not a malfunction — the spinner must not wear the failed look or spin.
    expect(spinner.classList.contains('failed')).toBe(false)
    expect(spinner.classList.contains('notice')).toBe(true)
    // The toggle hides for this mount: clicking again could only repeat the answer.
    expect(toggle.style.display).toBe('none')
  })

  it('no-walkable-floor notice auto-dismisses after 3s', async () => {
    const { toggle, spinner, openGlb } = makeWalkSheet()
    const el = await openGlb()
    toggle.click()
    // Fake clock first: the dismissal timer must be scheduled on it.
    vi.useFakeTimers()
    try {
      el.dispatchEvent(new CustomEvent('walk-error', { detail: { message: 'no-walkable-floor' } }))
      expect(spinner.textContent).toBe(t('walkNoFloor'))
      vi.advanceTimersByTime(2999)
      expect(spinner.textContent).toBe(t('walkNoFloor'))
      vi.advanceTimersByTime(1)
      expect(spinner.style.display).toBe('none')
    } finally {
      vi.useRealTimers()
    }
  })

  it('toggle while active exits: attribute removed, dataset orbit, label reset, late walk-indexed ignored', async () => {
    const { sheet, toggle, spinner, openGlb } = makeWalkSheet()
    const el = await openGlb()
    toggle.click()
    el.dispatchEvent(new CustomEvent('walk-indexed'))
    toggle.click()
    expect(el.getAttribute('walk')).toBeNull()
    expect(sheet.root.dataset.walk).toBe('')
    expect(spinner.style.display).toBe('none')
    expect(toggle.textContent).toBe(t('walkEnter'))
    // Exit also clears the icon-only mode's accessibility label.
    expect(toggle.getAttribute('aria-label')).toBeNull()
    // A late indexed event after exit must not resurrect walk state.
    el.dispatchEvent(new CustomEvent('walk-indexed'))
    expect(sheet.root.dataset.walk).toBe('')
  })

  it('close() while walk empties the host and clears the overlay', async () => {
    const { sheet, toggle, spinner, openGlb } = makeWalkSheet()
    await openGlb()
    toggle.click()
    sheet.close()
    expect(sheet.root.querySelector('model-viewer')).toBeNull()
    expect(sheet.root.dataset.walk).toBe('')
    expect(spinner.style.display).toBe('none')
    expect(toggle.style.display).toBe('none')
  })

  it('reload() while entering remounts without walk and resets the overlay', async () => {
    const { sheet, toggle, spinner, openGlb } = makeWalkSheet()
    const el = await openGlb()
    toggle.click()
    sheet.reload()
    const fresh = sheet.root.querySelector('model-viewer') as HTMLElement
    expect(fresh).not.toBe(el)
    expect(fresh.getAttribute('walk')).toBeNull()
    expect(sheet.root.dataset.walk).toBe('')
    expect(spinner.style.display).toBe('none')
    expect(toggle.textContent).toBe(t('walkEnter'))
  })

  it('webglcontextlost while entering walk exits to orbit and shows walkFailed', async () => {
    const { sheet, toggle, spinner, openGlb } = makeWalkSheet()
    const el = await openGlb()
    toggle.click()
    el.dispatchEvent(new CustomEvent('error', { detail: { type: 'webglcontextlost' } }))
    expect(el.getAttribute('walk')).toBeNull()
    expect(sheet.root.dataset.walk).toBe('')
    expect(spinner.style.display).toBe('')
    expect(spinner.classList.contains('failed')).toBe(true)
    expect(spinner.textContent).toBe(t('walkFailed'))
    expect(toggle.textContent).toBe(t('walkEnter'))
  })

  it('load failure while entering walk exits to orbit and shows walkFailed', async () => {
    const { sheet, toggle, spinner, openGlb } = makeWalkSheet()
    const el = await openGlb()
    toggle.click()
    el.dispatchEvent(new CustomEvent('error', { detail: { type: 'loadfailure' } }))
    expect(el.getAttribute('walk')).toBeNull()
    expect(sheet.root.dataset.walk).toBe('')
    expect(spinner.style.display).toBe('')
    expect(spinner.classList.contains('failed')).toBe(true)
    expect(spinner.textContent).toBe(t('walkFailed'))
    expect(toggle.textContent).toBe(t('walkEnter'))
  })

  it('webglcontextlost outside walk changes nothing (orbit-only recovery)', async () => {
    const { sheet, spinner, openGlb } = makeWalkSheet()
    const el = await openGlb()
    el.dispatchEvent(new CustomEvent('error', { detail: { type: 'webglcontextlost' } }))
    expect(sheet.root.dataset.walk).toBe('')
    expect(spinner.style.display).toBe('none')
  })

  it('exit during entering clears the spinner; a late walk-indexed changes nothing', async () => {
    const { sheet, toggle, spinner, openGlb } = makeWalkSheet()
    const el = await openGlb()
    toggle.click()
    toggle.click()
    expect(el.getAttribute('walk')).toBeNull()
    expect(sheet.root.dataset.walk).toBe('')
    expect(spinner.style.display).toBe('none')
    // The disposed controller suppresses its callback: the race is pinned at
    // the seam the sheet can observe.
    el.dispatchEvent(new CustomEvent('walk-indexed'))
    expect(sheet.root.dataset.walk).toBe('')
    expect(spinner.style.display).toBe('none')
  })

  it('three enter/exit cycles set and remove the walk attribute exactly 3 times each', async () => {
    const { toggle, openGlb } = makeWalkSheet()
    const el = await openGlb()
    const setSpy = vi.spyOn(el, 'setAttribute')
    const removeSpy = vi.spyOn(el, 'removeAttribute')
    for (let i = 0; i < 3; i++) {
      toggle.click()
      expect(el.getAttribute('walk')).toBe('')
      toggle.click()
      expect(el.getAttribute('walk')).toBeNull()
    }
    expect(setSpy.mock.calls.filter((call) => call[0] === 'walk')).toHaveLength(3)
    expect(removeSpy.mock.calls.filter((call) => call[0] === 'walk')).toHaveLength(3)
  })

  it('opening another GLB while walking mounts a fresh element without walk', async () => {
    const { sheet, toggle, openGlb } = makeWalkSheet()
    const first = await openGlb('a.glb')
    toggle.click()
    const second = await openGlb('b.glb')
    expect(second).not.toBe(first)
    expect(second.getAttribute('walk')).toBeNull()
    expect(sheet.root.dataset.walk).toBe('')
  })

  it('entering walk shows the hint with the touch copy and keeps it up (no auto-hide)', async () => {
    setTouchDevice(1)
    const { sheet, toggle, hint, openGlb } = makeWalkSheet()
    await openGlb()
    toggle.click()
    expect(hint.textContent).toBe(t('walkHintTouch'))
    expect(hint.classList.contains('visible')).toBe(true)
    // The hint stays until the first real input — nothing else retires it.
    expect(sheet.root.dataset.walk).toBe('entering')
  })

  it('entering walk renders desktop keycap chips when the device has no touch points', async () => {
    const { toggle, hint, openGlb } = makeWalkSheet()
    await openGlb()
    toggle.click()
    expect(hint.querySelectorAll('kbd')).toHaveLength(4)
    expect(hint.textContent).toBe('WASD' + t('walkHintMove') + '·' + t('walkHintLook'))
    expect(hint.classList.contains('visible')).toBe(true)
  })

  it('the first touch pointerdown hides the hint — joystick (left) or look (right) half', async () => {
    setTouchDevice(1)
    const { toggle, hint, openGlb } = makeWalkSheet()
    const el = await openGlb()
    vi.spyOn(el, 'getBoundingClientRect').mockReturnValue({
      left: 0,
      width: 100,
    } as DOMRect)
    toggle.click()
    el.dispatchEvent(new PointerEvent('pointerdown', { clientX: 30, bubbles: true }))
    expect(hint.classList.contains('visible')).toBe(false)
    // Re-entry re-arms the hint; the first look-drag (right half) dismisses it too.
    toggle.click()
    toggle.click()
    expect(hint.classList.contains('visible')).toBe(true)
    el.dispatchEvent(new PointerEvent('pointerdown', { clientX: 70, bubbles: true }))
    expect(hint.classList.contains('visible')).toBe(false)
  })

  it('desktop: the first pointerdown (look drag) retires the hint', async () => {
    const { toggle, hint, openGlb } = makeWalkSheet()
    const el = await openGlb()
    toggle.click()
    expect(hint.classList.contains('visible')).toBe(true)
    el.dispatchEvent(new PointerEvent('pointerdown', { clientX: 30, bubbles: true }))
    expect(hint.classList.contains('visible')).toBe(false)
  })

  it('exit and close clear the hint; re-enter shows it again', async () => {
    setTouchDevice(1)
    const { sheet, toggle, hint, openGlb } = makeWalkSheet()
    await openGlb()
    toggle.click()
    expect(hint.classList.contains('visible')).toBe(true)
    toggle.click()
    expect(hint.classList.contains('visible')).toBe(false)
    toggle.click()
    expect(hint.classList.contains('visible')).toBe(true)
    sheet.close()
    expect(hint.classList.contains('visible')).toBe(false)
  })
})

describe('isGLTFArtifactName', () => {
  it.each([
    ['a/b.glb', true],
    ['x.GLTf', true],
    ['game.html', false],
    ['pic.png', false],
    ['glb.txt', false],
    ['model.glb2', false],
  ])('%s dispatches to %s', (name, want) => {
    expect(isGLTFArtifactName(name)).toBe(want)
  })
})

describe('fetchArtifactList', () => {
  it('GETs /api/artifacts and returns the parsed items', async () => {
    const items = [
      { name: 'game.html', size: 29, mtime: 1700000100000 },
      { name: 'old.html', size: 3, mtime: 1700000000000 },
    ]
    const fetchMock = vi.fn(async () => ({
      ok: true,
      json: async () => items,
    }))
    vi.stubGlobal('fetch', fetchMock)

    const got = await fetchArtifactList()

    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(fetchMock).toHaveBeenCalledWith('/api/artifacts')
    expect(got).toEqual(items)
  })
  it('rejects on a non-ok response', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({ ok: false, status: 500 })),
    )
    await expect(fetchArtifactList()).rejects.toThrow('500')
  })
})
describe('isDownloadableArtifact', () => {
  it.each([
    ['x.apk', true],
    ['X.APK', true],
    ['archive.tar.gz', true],
    ['disk.tar', true],
    ['data.csv', true],
    ['sheet.xlsx', true],
    ['doc.docx', true],
    ['deck.pptx', true],
    ['firmware.bin', true],
    ['tool.deb', true],
    ['tool.rpm', true],
    ['dmg.dmg', true],
    ['run.exe', true],
    ['pack.zip', true],
    ['pack.tgz', true],
    ['pack.xz', true],
    ['report.doc', true],
    ['sheet.xls', true],
    ['deck.ppt', true],
    ['pack.7z', true],
    ['pack.rar', true],
    ['lib.jar', true],
    ['disk.iso', true],
    ['pic.png', true],
    ['photo.jpg', true],
    ['photo.jpeg', true],
    ['shot.webp', true],
    ['anim.gif', true],
    ['icon.svg', true],
    ['PIC.PNG', true],
    ['model.glb', false],
    ['model.gltf', false],
    ['notes.txt', false],
    ['page.html', false],
    ['noext', false],
    ['apk', false],
    ['apk.txt', false],
    ['archive.zipx', false],
  ])('%s is downloadable=%s', (name, want) => {
    expect(isDownloadableArtifact(name)).toBe(want)
  })
})
describe('downloadArtifact', () => {
  it('clicks an attached anchor with the encoded href and the raw download name, then detaches it', () => {
    const clicked: HTMLAnchorElement[] = []
    const clickSpy = vi
      .spyOn(HTMLAnchorElement.prototype, 'click')
      .mockImplementation(function (this: HTMLAnchorElement) {
        clicked.push(this)
        // jsdom only honours the download attribute while the anchor is in
        // the document — the click has to happen before the removal.
        expect(this.isConnected).toBe(true)
      })
    try {
      downloadArtifact('sub/a b.zip')
    } finally {
      clickSpy.mockRestore()
    }
    expect(clicked).toHaveLength(1)
    const anchor = clicked[0]
    expect(anchor.getAttribute('href')).toBe('/artifacts/sub/a%20b.zip')
    expect(anchor.getAttribute('download')).toBe('sub/a b.zip')
    expect(anchor.isConnected).toBe(false)
    expect(document.querySelectorAll('a[download]')).toHaveLength(0)
  })
})
describe('confirmArtifactDownload', () => {
  afterEach(() => {
    document.body.innerHTML = ''
  })
  const query = (selector: string) => document.querySelector(selector) as HTMLElement | null
  const clickFirst = (selector: string) => {
    const el = query(selector)
    if (!el) throw new Error(`no element for ${selector}`)
    el.click()
  }

  it('renders the name as text — markup never becomes an element', async () => {
    const pending = confirmArtifactDownload('<img onerror=1>')
    try {
      expect(query('.share-dl-name')?.textContent).toBe('<img onerror=1>')
      expect(document.querySelectorAll('.share-dl img')).toHaveLength(0)
    } finally {
      clickFirst('.share-dl-btn')
      await pending
    }
  })

  it('ok click resolves true and removes both surfaces', async () => {
    const pending = confirmArtifactDownload('app.apk')
    expect(document.querySelectorAll('.share-dl-scrim')).toHaveLength(1)
    expect(document.querySelectorAll('.share-dl')).toHaveLength(1)
    clickFirst('.share-dl-ok')
    expect(await pending).toBe(true)
    expect(document.querySelectorAll('.share-dl-scrim, .share-dl')).toHaveLength(0)
  })

  it.each([
    ['cancel button', () => clickFirst('.share-dl-btn')],
    ['scrim click', () => clickFirst('.share-dl-scrim')],
    ['Escape', () => document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))],
  ])('%s resolves false and removes both surfaces', async (_label, dismiss) => {
    const pending = confirmArtifactDownload('app.apk')
    dismiss()
    expect(await pending).toBe(false)
    expect(document.querySelectorAll('.share-dl-scrim')).toHaveLength(0)
    expect(document.querySelectorAll('.share-dl')).toHaveLength(0)
  })

  it.each([
    ['ok click', () => clickFirst('.share-dl-ok')],
    ['cancel click', () => clickFirst('.share-dl-btn')],
    ['scrim click', () => clickFirst('.share-dl-scrim')],
    ['Escape', () => document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))],
  ])('keydown is detached on the %s path', async (_label, dismiss) => {
    // Spy the ADD side too: detaching a different function than the one added
    // leaves the handler live, so the reference itself is what must match.
    // The listener lives on window (capture phase beats the document-level
    // layered-close chain for both real and synthetic presses).
    const addSpy = vi.spyOn(window, 'addEventListener')
    const removeSpy = vi.spyOn(window, 'removeEventListener')
    try {
      const pending = confirmArtifactDownload('app.apk')
      const added = addSpy.mock.calls.filter(([type]) => type === 'keydown')
      expect(added).toHaveLength(1)
      dismiss()
      await pending
      const removed = removeSpy.mock.calls.filter(([type]) => type === 'keydown')
      expect(removed).toHaveLength(1)
      expect(removed[0][1]).toBe(added[0][1])
    } finally {
      addSpy.mockRestore()
      removeSpy.mockRestore()
      document.body.innerHTML = ''
    }
  })

  it('Escape after a click-resolve is inert', async () => {
    const pending = confirmArtifactDownload('app.apk')
    clickFirst('.share-dl-ok')
    expect(await pending).toBe(true)
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    expect(document.querySelectorAll('.share-dl-scrim, .share-dl')).toHaveLength(0)
  })

  it('a second confirm supersedes the open one instead of stacking scrims', async () => {
    const first = confirmArtifactDownload('a.apk')
    const second = confirmArtifactDownload('b.apk')
    expect(document.querySelectorAll('.share-dl-scrim')).toHaveLength(1)
    expect(document.querySelectorAll('.share-dl')).toHaveLength(1)
    expect(query('.share-dl-name')?.textContent).toBe('b.apk')
    expect(await first).toBe(false)
    clickFirst('.share-dl-ok')
    expect(await second).toBe(true)
    expect(document.querySelectorAll('.share-dl-scrim, .share-dl')).toHaveLength(0)
  })

  // 确认卡不抢焦点：键盘焦点可留在背后的 composer，组合拼音按 Esc 只是
  // 取消候选词，不该连带关掉下载确认。
  it('Escape during IME composition does not dismiss the confirm; plain Escape does', async () => {
    let resolved: boolean | null = null
    const pending = confirmArtifactDownload('app.apk').then((r) => {
      resolved = r
      return r
    })
    document.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Escape', isComposing: true, bubbles: true }),
    )
    await Promise.resolve()
    expect(resolved).toBeNull()
    expect(document.querySelectorAll('.share-dl-scrim, .share-dl')).toHaveLength(2)
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
    expect(await pending).toBe(false)
    expect(document.querySelectorAll('.share-dl-scrim, .share-dl')).toHaveLength(0)
  })
})

describe('collectArtifactWrites name derivation', () => {
  it('legacy prefix with a nested /artifacts/ segment derives below the FIRST artifacts dir', () => {
    const blocks = [toolBlock('Write', 'artifacts/backup/artifacts/old.html', 'done')]
    expect(collectArtifactWrites(blocks)).toEqual([
      { name: 'backup/artifacts/old.html', updated: false },
    ])
  })

  it('a bare /artifacts/ directory path produces no card', () => {
    const blocks = [toolBlock('Write', '/pd/artifacts/', 'done')]
    expect(collectArtifactWrites(blocks)).toEqual([])
  })
})

describe('formatArtifactSize boundaries', () => {
  it.each([
    [1024, '1.0 KB'],
    [1024 * 1024, '1.0 MB'],
  ])('%d bytes formats to %s', (bytes, expected) => {
    expect(formatArtifactSize(bytes)).toBe(expected)
  })
})

describe('createArtifactCard structure', () => {
  it('builds card-body and card-title-row containers', () => {
    stubFetchWithLength('10')
    const card = createArtifactCard({ name: 'game.html', updated: false }, () => {})
    expect(card.querySelector('.card-body')).not.toBeNull()
    expect(card.querySelector('.card-title-row')).not.toBeNull()
  })

  it('updated card meta joins size and Updated with a middle dot', async () => {
    stubFetchWithLength('1')
    const card = createArtifactCard({ name: 'a.html', updated: true }, () => {})
    for (let i = 0; i < 5; i++) await Promise.resolve()
    expect(card.querySelector('.card-meta-inline')?.textContent).toBe('1 B·Updated')
  })

  it('missing content-length header keeps the em-dash, never NaN', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({ ok: true, headers: new Headers({}) })),
    )
    const card = createArtifactCard({ name: 'game.html', updated: false }, () => {})
    for (let i = 0; i < 5; i++) await Promise.resolve()
    expect(card.querySelector('.card-meta-inline')?.textContent).toBe('—')
  })
})

describe('createArtifactSheet mutation kills', () => {
  beforeEach(() => {
    __record.loads.length = 0
  })
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  function anchorClicks() {
    const clicked: HTMLAnchorElement[] = []
    const spy = vi
      .spyOn(HTMLAnchorElement.prototype, 'click')
      .mockImplementation(function (this: HTMLAnchorElement) {
        clicked.push(this)
      })
    return { clicked, restore: () => spy.mockRestore() }
  }

  it('walkToggle click with no mounted viewer changes nothing and raises no window error', async () => {
    const errors: string[] = []
    const onErr = (e: Event) => errors.push((e as ErrorEvent).message)
    window.addEventListener('error', onErr)
    try {
      const sheet = createArtifactSheet()
      document.body.appendChild(sheet.root)
      ;(sheet.root.querySelector('.walk-toggle') as HTMLElement).click()
      expect(sheet.root.dataset.walk ?? '').toBe('')
      // A null walkElement takes the silent no-op path — not exitWalk, which
      // would hide the spinner's block display.
      expect((sheet.root.querySelector('.walk-loading') as HTMLElement).style.display).toBe('')
      expect(errors).toEqual([])
      sheet.root.remove()
    } finally {
      window.removeEventListener('error', onErr)
    }
  })

  it('model-viewer mounts with the viewer attributes pinned', async () => {
    stubViewportHeight(768)
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    sheet.open('model.glb')
    await vi.waitFor(() => expect(sheet.root.querySelector('model-viewer')).not.toBeNull())
    const el = sheet.root.querySelector('model-viewer') as HTMLElement
    expect(el.className).toBe('w-full h-full')
    expect(el.getAttribute('src')).toBe('/artifacts/model.glb')
    expect(el.getAttribute('camera-controls')).toBe('')
    expect(el.getAttribute('tone-mapping')).toBe('neutral')
    expect(el.getAttribute('shadow-intensity')).toBe('1')
    expect(el.getAttribute('touch-action')).toBe('pan-y')
    sheet.root.remove()
  })

  it('walk-error without detail still lands on the failed copy', async () => {
    stubViewportHeight(768)
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    sheet.open('model.glb')
    const el = await vi.waitFor(() => {
      const v = sheet.root.querySelector('model-viewer')
      expect(v).not.toBeNull()
      return v as HTMLElement
    })
    ;(sheet.root.querySelector('.walk-toggle') as HTMLElement).click()
    el.dispatchEvent(new CustomEvent('walk-error'))
    expect((sheet.root.querySelector('.walk-loading') as HTMLElement).textContent).toBe(t('walkFailed'))
    sheet.root.remove()
  })

  it('error event without detail raises no window error and keeps the walk entering', async () => {
    stubViewportHeight(768)
    const errors: string[] = []
    const onErr = (e: Event) => errors.push((e as ErrorEvent).message)
    window.addEventListener('error', onErr)
    try {
      const sheet = createArtifactSheet()
      document.body.appendChild(sheet.root)
      sheet.open('model.glb')
      const el = await vi.waitFor(() => {
        const v = sheet.root.querySelector('model-viewer')
        expect(v).not.toBeNull()
        return v as HTMLElement
      })
      ;(sheet.root.querySelector('.walk-toggle') as HTMLElement).click()
      el.dispatchEvent(new CustomEvent('error'))
      expect(errors).toEqual([])
      expect(sheet.root.dataset.walk).toBe('entering')
      sheet.root.remove()
    } finally {
      window.removeEventListener('error', onErr)
    }
  })

  it('unrelated error type during walk exits nothing', async () => {
    stubViewportHeight(768)
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    sheet.open('model.glb')
    const el = await vi.waitFor(() => {
      const v = sheet.root.querySelector('model-viewer')
      expect(v).not.toBeNull()
      return v as HTMLElement
    })
    ;(sheet.root.querySelector('.walk-toggle') as HTMLElement).click()
    el.dispatchEvent(new CustomEvent('error', { detail: { type: 'unrelated' } }))
    expect(el.getAttribute('walk')).toBe('')
    expect(sheet.root.dataset.walk).toBe('entering')
    expect((sheet.root.querySelector('.walk-loading') as HTMLElement).textContent).toBe(t('walkIndexing'))
    sheet.root.remove()
  })

  it('glTF open arms the download button — clicking downloads the glb', async () => {
    stubViewportHeight(768)
    const { clicked, restore } = anchorClicks()
    try {
      const sheet = createArtifactSheet()
      document.body.appendChild(sheet.root)
      sheet.open('model.glb')
      ;(sheet.root.querySelector('[data-artifact-download]') as HTMLElement).click()
      expect(clicked).toHaveLength(1)
      expect(clicked[0].getAttribute('href')).toBe('/artifacts/model.glb')
      expect(clicked[0].getAttribute('download')).toBe('model.glb')
      sheet.root.remove()
    } finally {
      restore()
    }
  })

  it('close disarms the download button against a stale click', () => {
    stubViewportHeight(768)
    const { clicked, restore } = anchorClicks()
    try {
      const sheet = createArtifactSheet()
      document.body.appendChild(sheet.root)
      sheet.open('pic.png')
      sheet.close()
      ;(sheet.root.querySelector('[data-artifact-download]') as HTMLElement).click()
      expect(clicked).toHaveLength(0)
      sheet.root.remove()
    } finally {
      restore()
    }
  })

  it('superseding glTF open suppresses the first import continuation mount', async () => {
    stubViewportHeight(768)
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    const modelHost = sheet.root.querySelector('.gltf-host') as HTMLElement
    const mounts: string[] = []
    const spy = vi
      .spyOn(modelHost, 'replaceChildren')
      .mockImplementation(function (this: HTMLElement, ...nodes: (Node & { getAttribute?: (a: string) => string | null })[]) {
        mounts.push(nodes.map((n) => n.getAttribute?.('src') ?? '?').join(','))
        return Element.prototype.replaceChildren.apply(this, nodes as Node[])
      })
    try {
      sheet.open('a.glb')
      sheet.open('b.glb')
      for (let i = 0; i < 5; i++) await Promise.resolve()
      // a's continuation early-returned on the currentName move to b — the
      // host saw exactly one mount, b's.
      expect(mounts).toEqual(['/artifacts/b.glb'])
    } finally {
      spy.mockRestore()
      sheet.root.remove()
    }
  })

  it('bundle load failure logs the pinned console.error line', async () => {
    stubViewportHeight(768)
    __record.failNext = true
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    try {
      const sheet = createArtifactSheet()
      document.body.appendChild(sheet.root)
      sheet.open('model.glb')
      for (let i = 0; i < 5; i++) await Promise.resolve()
      expect(errSpy).toHaveBeenCalledTimes(1)
      expect(errSpy.mock.calls[0][0]).toBe('glTF: model-viewer bundle failed to load')
      sheet.root.remove()
    } finally {
      errSpy.mockRestore()
    }
  })

  it('bundle load failure on a collapsed sheet logs nothing', async () => {
    stubViewportHeight(768)
    __record.failNext = true
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    try {
      const sheet = createArtifactSheet()
      document.body.appendChild(sheet.root)
      sheet.open('model.glb')
      sheet.close()
      for (let i = 0; i < 5; i++) await Promise.resolve()
      expect(errSpy).not.toHaveBeenCalled()
      sheet.root.remove()
    } finally {
      errSpy.mockRestore()
    }
  })

  it('a superseded open rejects quietly in the catch arm too', async () => {
    stubViewportHeight(768)
    __record.failNext = true
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    try {
      const sheet = createArtifactSheet()
      document.body.appendChild(sheet.root)
      // a's import fails, but currentName has moved to b — the catch guard
      // must suppress the log for the superseded name.
      sheet.open('a.glb')
      sheet.open('b.glb')
      for (let i = 0; i < 5; i++) await Promise.resolve()
      expect(errSpy).not.toHaveBeenCalled()
      sheet.root.remove()
    } finally {
      errSpy.mockRestore()
    }
  })

  it('opening HTML after a walk session resets the walk overlay', async () => {
    stubViewportHeight(768)
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    sheet.open('model.glb')
    await vi.waitFor(() => expect(sheet.root.querySelector('model-viewer')).not.toBeNull())
    ;(sheet.root.querySelector('.walk-toggle') as HTMLElement).click()
    expect(sheet.root.dataset.walk).toBe('entering')
    sheet.open('game.html')
    expect(sheet.root.dataset.walk).toBe('')
    expect((sheet.root.querySelector('.walk-hint') as HTMLElement).classList.contains('visible')).toBe(false)
    sheet.root.remove()
  })

  it('pointerdown on the handle prevents the default gesture', () => {
    stubViewportHeight(768)
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    sheet.open('game.html')
    const handle = sheet.root.querySelector('.sheet-handle') as HTMLElement
    const ev = new PointerEvent('pointerdown', { clientY: 100, bubbles: true, cancelable: true })
    handle.dispatchEvent(ev)
    expect(ev.defaultPrevented).toBe(true)
    sheet.root.remove()
  })

  it('stray pointermove without pointerdown neither drags nor resizes', () => {
    stubViewportHeight(768)
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    sheet.open('game.html')
    const handle = sheet.root.querySelector('.sheet-handle') as HTMLElement
    handle.dispatchEvent(new PointerEvent('pointermove', { clientY: 600, bubbles: true }))
    expect(sheet.root.style.height).toBe('70%')
    expect(sheet.root.classList.contains('dragging')).toBe(false)
    sheet.root.remove()
  })

  it('movement under the drag slop does not start a drag (4px and exactly 5px)', () => {
    stubViewportHeight(768)
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    const handle = sheet.root.querySelector('.sheet-handle') as HTMLElement
    const pointer = (el: HTMLElement, type: string, clientY: number) =>
      el.dispatchEvent(new PointerEvent(type, { clientY, bubbles: true, cancelable: true }))
    sheet.open('game.html')
    pointer(handle, 'pointerdown', 500)
    pointer(handle, 'pointermove', 504)
    expect(sheet.root.style.height).toBe('70%')
    expect(sheet.root.classList.contains('dragging')).toBe(false)
    sheet.open('game.html')
    pointer(handle, 'pointerdown', 500)
    pointer(handle, 'pointermove', 505)
    expect(sheet.root.style.height).toBe('70%')
    expect(sheet.root.classList.contains('dragging')).toBe(false)
    sheet.root.remove()
  })

  it('stray pointerup without pointerdown leaves the sheet open', () => {
    stubViewportHeight(768)
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    sheet.open('game.html')
    const handle = sheet.root.querySelector('.sheet-handle') as HTMLElement
    handle.dispatchEvent(new PointerEvent('pointerup', { clientY: 100, bubbles: true }))
    expect(sheet.isOpen()).toBe(true)
    expect(sheet.root.style.height).toBe('70%')
    sheet.root.remove()
  })

  it('pointermove after a finished tap-cycle neither drags nor resizes', () => {
    stubViewportHeight(768)
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    const handle = sheet.root.querySelector('.sheet-handle') as HTMLElement
    const pointer = (el: HTMLElement, type: string, clientY: number) =>
      el.dispatchEvent(new PointerEvent(type, { clientY, bubbles: true, cancelable: true }))
    sheet.open('game.html')
    pointer(handle, 'pointerdown', 500)
    pointer(handle, 'pointerup', 500)
    sheet.open('game.html')
    handle.dispatchEvent(new PointerEvent('pointermove', { clientY: 600, bubbles: true }))
    expect(sheet.root.style.height).toBe('70%')
    expect(sheet.root.classList.contains('dragging')).toBe(false)
    sheet.root.remove()
  })

  it('release at exactly 15% keeps the sheet open', () => {
    stubViewportHeight(768)
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    const handle = sheet.root.querySelector('.sheet-handle') as HTMLElement
    const pointer = (el: HTMLElement, type: string, clientY: number) =>
      el.dispatchEvent(new PointerEvent(type, { clientY, bubbles: true, cancelable: true }))
    sheet.open('game.html')
    // Two drags land heightPct on EXACTLY 15.0 in IEEE doubles: 70-25 (dy
    // -192 → 45) then -30 (dy -230.4 → 15). Float-only single drags always
    // land epsilon off the boundary.
    pointer(handle, 'pointerdown', 500)
    pointer(handle, 'pointermove', 308)
    pointer(handle, 'pointerup', 308)
    expect(sheet.root.style.height).toBe('45%')
    pointer(handle, 'pointerdown', 500)
    pointer(handle, 'pointermove', 269.6)
    expect(sheet.root.style.height).toBe('15%')
    pointer(handle, 'pointerup', 269.6)
    expect(sheet.root.style.height).toBe('15%')
    expect(sheet.isOpen()).toBe(true)
    sheet.root.remove()
  })
})

describe('createArtifactSheet walk-mode mutation kills', () => {
  const sheetRoots: HTMLElement[] = []
  const restores: (() => void)[] = []
  beforeEach(() => {
    __record.loads.length = 0
  })
  afterEach(() => {
    for (const r of sheetRoots) r.remove()
    sheetRoots.length = 0
    for (const r of restores) r()
    restores.length = 0
    Object.defineProperty(navigator, 'maxTouchPoints', { configurable: true, value: 0 })
    const mm = (window as unknown as { __mm?: unknown }).__mm
    if (mm) {
      window.matchMedia = mm as typeof matchMedia
      delete (window as unknown as { __mm?: unknown }).__mm
    }
    vi.useRealTimers()
  })

  const stubMatchMedia = (coarse: boolean) => {
    if (!(window as unknown as { __mm?: unknown }).__mm) {
      ;(window as unknown as { __mm: unknown }).__mm = window.matchMedia
    }
    window.matchMedia = ((q: string) =>
      ({ matches: coarse, media: q, onchange: null, addEventListener: () => {}, removeEventListener: () => {}, addListener: () => {}, dispatchEvent: () => false })) as unknown as typeof matchMedia
  }

  function makeSheet() {
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    sheetRoots.push(sheet.root)
    const toggle = sheet.root.querySelector('.walk-toggle') as HTMLButtonElement
    const spinner = sheet.root.querySelector('.walk-loading') as HTMLElement
    const hint = sheet.root.querySelector('.walk-hint') as HTMLElement
    const openGlb = async (name = 'model.glb') => {
      sheet.open(name)
      await vi.waitFor(() => expect(sheet.root.querySelector('model-viewer')).not.toBeNull())
      return sheet.root.querySelector('model-viewer') as HTMLElement
    }
    return { sheet, toggle, spinner, hint, openGlb }
  }

  it('walk-failure spinner wears neither the failed-only notice class', async () => {
    const { toggle, spinner, openGlb } = makeSheet()
    const el = await openGlb()
    toggle.click()
    el.dispatchEvent(new CustomEvent('walk-error', { detail: { message: 'x' } }))
    expect(spinner.classList.contains('failed')).toBe(true)
    expect(spinner.classList.contains('notice')).toBe(false)
  })

  it('indexing spinner wears neither failed nor notice', async () => {
    const { toggle, spinner, openGlb } = makeSheet()
    await openGlb()
    toggle.click()
    expect(spinner.classList.contains('failed')).toBe(false)
    expect(spinner.classList.contains('notice')).toBe(false)
    expect(spinner.textContent).toBe(t('walkIndexing'))
  })

  it('exit icon is the door glyph at size 14', async () => {
    const { renderIcon: ri } = await import('./icons')
    const { toggle, openGlb } = makeSheet()
    await openGlb()
    toggle.click()
    expect(toggle.querySelector('svg')?.outerHTML).toBe(ri('door-exit', { size: 14 }).outerHTML)
  })

  it('re-entering walk re-renders the hint (no stale touch copy)', async () => {
    Object.defineProperty(navigator, 'maxTouchPoints', { configurable: true, value: 1 })
    stubMatchMedia(true)
    const { toggle, hint, openGlb } = makeSheet()
    await openGlb()
    toggle.click()
    expect(hint.textContent).toBe(t('walkHintTouch'))
    toggle.click()
    Object.defineProperty(navigator, 'maxTouchPoints', { configurable: true, value: 0 })
    stubMatchMedia(false)
    toggle.click()
    expect(hint.textContent).toBe('WASD' + t('walkHintMove') + '·' + t('walkHintLook'))
  })

  it('coarse matchMedia wins over zero touch points; fine matchMedia wins over touch points', async () => {
    Object.defineProperty(navigator, 'maxTouchPoints', { configurable: true, value: 0 })
    stubMatchMedia(true)
    {
      const { toggle, hint, openGlb } = makeSheet()
      await openGlb()
      toggle.click()
      expect(hint.textContent).toBe(t('walkHintTouch'))
    }
    Object.defineProperty(navigator, 'maxTouchPoints', { configurable: true, value: 5 })
    stubMatchMedia(false)
    {
      const { toggle, hint, openGlb } = makeSheet()
      await openGlb()
      toggle.click()
      expect(hint.textContent).toBe('WASD' + t('walkHintMove') + '·' + t('walkHintLook'))
    }
  })

  it('the coarse query string is what matchMedia answers about', async () => {
    if (!(window as unknown as { __mm?: unknown }).__mm) {
      ;(window as unknown as { __mm: unknown }).__mm = window.matchMedia
    }
    window.matchMedia = ((q: string) =>
      ({ matches: q === '(pointer: coarse)', media: q, onchange: null, addEventListener: () => {}, removeEventListener: () => {}, addListener: () => {}, dispatchEvent: () => false })) as unknown as typeof matchMedia
    const { toggle, hint, openGlb } = makeSheet()
    await openGlb()
    toggle.click()
    expect(hint.textContent).toBe(t('walkHintTouch'))
  })

  it('without matchMedia the touch-point count decides both ways', async () => {
    if (!(window as unknown as { __mm?: unknown }).__mm) {
      ;(window as unknown as { __mm: unknown }).__mm = window.matchMedia
    }
    const saved = window.matchMedia
    ;(window as unknown as { matchMedia: unknown }).matchMedia = undefined
    Object.defineProperty(navigator, 'maxTouchPoints', { configurable: true, value: 5 })
    {
      const { toggle, hint, openGlb } = makeSheet()
      await openGlb()
      toggle.click()
      expect(hint.textContent).toBe(t('walkHintTouch'))
    }
    Object.defineProperty(navigator, 'maxTouchPoints', { configurable: true, value: 0 })
    {
      const { toggle, hint, openGlb } = makeSheet()
      await openGlb()
      toggle.click()
      expect(hint.textContent).toBe('WASD' + t('walkHintMove') + '·' + t('walkHintLook'))
    }
    window.matchMedia = saved
  })

  it('back-to-back no-floor refusals keep the notice until the newest timer', async () => {
    vi.useFakeTimers()
    try {
      const { sheet, toggle, spinner, openGlb } = makeSheet()
      await openGlb()
      toggle.click()
      sheet.root.querySelector('model-viewer')!.dispatchEvent(
        new CustomEvent('walk-error', { detail: { message: 'no-walkable-floor' } }),
      )
      vi.advanceTimersByTime(1000)
      toggle.click()
      sheet.root.querySelector('model-viewer')!.dispatchEvent(
        new CustomEvent('walk-error', { detail: { message: 'no-walkable-floor' } }),
      )
      // The FIRST refusal's 3s timer must have been cleared by the second:
      // at t=3000 (the first timer's original deadline; the second runs at
      // t=4000) the notice is still up.
      vi.advanceTimersByTime(2000)
      expect(spinner.style.display).toBe('')
      expect(spinner.textContent).toBe(t('walkNoFloor'))
      vi.advanceTimersByTime(1000)
      expect(spinner.style.display).toBe('none')
    } finally {
      vi.useRealTimers()
    }
  })

  it('a refusal timer never dismisses a newer transition copy', async () => {
    vi.useFakeTimers()
    try {
      const { sheet, toggle, spinner, openGlb } = makeSheet()
      await openGlb()
      toggle.click()
      sheet.root.querySelector('model-viewer')!.dispatchEvent(
        new CustomEvent('walk-error', { detail: { message: 'no-walkable-floor' } }),
      )
      // Re-enter walk within the window: the pending timer must spare the
      // indexing copy.
      toggle.click()
      expect(spinner.textContent).toBe(t('walkIndexing'))
      vi.advanceTimersByTime(3000)
      expect(spinner.style.display).toBe('')
      expect(spinner.textContent).toBe(t('walkIndexing'))
    } finally {
      vi.useRealTimers()
    }
  })
})

describe('confirmArtifactDownload mutation kills', () => {
  afterEach(() => {
    document.body.innerHTML = ''
  })
  const query = (selector: string) => document.querySelector(selector) as HTMLElement | null

  it('non-Escape keys do not dismiss; the actions row is structured', async () => {
    const pending = confirmArtifactDownload('app.apk')
    try {
      expect(query('.share-dl-actions')).not.toBeNull()
      document.dispatchEvent(new KeyboardEvent('keydown', { key: 'a' }))
      expect(document.querySelectorAll('.share-dl-scrim, .share-dl')).toHaveLength(2)
    } finally {
      ;(query('.share-dl-ok') as HTMLElement).click()
      await pending
    }
  })
})

describe('createArtifactSheet construction pins', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('a fresh sheet hides the 3D host, mounts the top bar, and starts orbit-labeled', () => {
    stubViewportHeight(768)
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    expect(sheet.root.className).toBe('artifact-sheet')
    expect((sheet.root.querySelector('.gltf-host') as HTMLElement).style.display).toBe('none')
    expect(sheet.root.querySelector('[data-artifact-bar]')).not.toBeNull()
    const toggle = sheet.root.querySelector('.walk-toggle') as HTMLElement
    expect(toggle.textContent).toBe(t('walkEnter'))
    expect(toggle.classList.contains('icon-only')).toBe(false)
    expect(toggle.getAttribute('aria-label')).toBeNull()
    expect(sheet.current()).toBe('')
    sheet.root.remove()
  })

  it('the download chip icon is the size-16 download glyph', () => {
    stubViewportHeight(768)
    const sheet = createArtifactSheet()
    document.body.appendChild(sheet.root)
    const btn = sheet.root.querySelector('[data-artifact-download]') as HTMLElement
    expect(btn.querySelector('svg')?.outerHTML).toBe(renderIcon('download', { size: 16 }).outerHTML)
    sheet.root.remove()
  })

  it('the download chip on a never-opened sheet fires nothing', () => {
    stubViewportHeight(768)
    const clicked: HTMLAnchorElement[] = []
    const clickSpy = vi
      .spyOn(HTMLAnchorElement.prototype, 'click')
      .mockImplementation(function (this: HTMLAnchorElement) {
        clicked.push(this)
      })
    try {
      const sheet = createArtifactSheet()
      document.body.appendChild(sheet.root)
      ;(sheet.root.querySelector('[data-artifact-download]') as HTMLElement).click()
      expect(clicked).toHaveLength(0)
      sheet.root.remove()
    } finally {
      clickSpy.mockRestore()
    }
  })
})
