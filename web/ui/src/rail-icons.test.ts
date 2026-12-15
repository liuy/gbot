import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import fs from 'fs'
import path from 'path'
import { createSidebar, type SidebarHandles } from './sidebar'
import { renderIcon } from './icons'
import { initLocale } from './i18n'
import type { RemoteDevice } from './vnc'
import type { PluginCard } from './plugin_host'
import type { ArtifactListItem } from './types'

// Same mount discipline as sidebar_i18n.test.ts: sidebar chrome is app-wide,
// so the rail's shortcut/flyout state machine runs against a body-mounted
// root — which also matches production, where the flyout is a body-level
// element escaped from the collapsed root's overflow clipping.
function mountSidebar(): SidebarHandles {
  const mainContent = document.createElement('div')
  document.body.appendChild(mainContent)
  const sidebar = createSidebar({ mainContent })
  document.body.appendChild(sidebar.root)
  return sidebar
}

const railBtnOf = (sidebar: SidebarHandles, sec: string): HTMLButtonElement =>
  sidebar.root.querySelector(`[data-rail-sec="${sec}"]`) as HTMLButtonElement
// The flyout is appended to document.body, never inside the sidebar root.
const flyoutOf = (): HTMLElement => document.querySelector('[data-rail-flyout]') as HTMLElement
const flyoutRows = (): HTMLElement[] => Array.from(document.querySelectorAll('.rail-flyout-item'))
const flyoutOpen = (): boolean => flyoutOf().classList.contains('open')

const device = (name: string): RemoteDevice => ({ name, addr: 'h:1', pass: '' })
const card = (name: string, running: boolean): PluginCard => ({
  name,
  ui: '/plugins/' + name + '/ui',
  running,
})
const artifact = (name: string): ArtifactListItem => ({ name, size: 1, mtime: 1 })

describe('rail icon shortcuts → direct action / hover flyout', () => {
  beforeEach(() => {
    localStorage.removeItem('gbot-language')
    document.body.innerHTML = ''
  })
  afterEach(() => {
    localStorage.removeItem('gbot-language')
    initLocale()
    document.body.innerHTML = ''
  })

  it('the sessions flyout lists sessions for switching; the ＋ sits in the title row', () => {
    const sidebar = mountSidebar()
    sidebar.setSessions(
      [
        { id: 's1', title: '', updatedAt: 0 },
        { id: 's2', title: 'Fix login', updatedAt: 9 },
      ],
      's2',
    )
    const btn = railBtnOf(sidebar, 'sessions')
    btn.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    const flyout = flyoutOf()
    expect(flyout.classList.contains('open')).toBe(true)
    // Title row carries the ＋ (not a list row).
    expect(flyout.querySelector('button[aria-label="New session"]')).not.toBeNull()
    const rows = flyout.querySelectorAll('.rail-flyout-item')
    expect(rows.length).toBe(2)
    expect(rows[0].textContent).toBe('New chat')
    expect(rows[1].textContent).toBe('Fix login')
    expect(rows[1].className).toContain('docked')
    // A session row switches and closes the flyout.
    ;(rows[1] as HTMLButtonElement).click()
    expect(flyout.classList.contains('open')).toBe(false)
    btn.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    expect(flyout.classList.contains('open')).toBe(true)
    expect(flyout.querySelector('.rail-flyout-item.docked')?.textContent).toBe('Fix login')
    // Streaming grays and disables the rows live — rerenderFlyout rebuilds
    // the list, so re-query rather than holding the old nodes.
    sidebar.setStreaming(true)
    const grayed = flyout.querySelectorAll('.rail-flyout-item')
    expect(grayed[1].className).toContain('opacity-40')
    expect((grayed[1] as HTMLButtonElement).disabled).toBe(true)
    sidebar.setStreaming(false)
    const live = flyout.querySelectorAll('.rail-flyout-item')
    expect((live[1] as HTMLButtonElement).disabled).toBe(false)
  })
  it('the rail gains four shortcut buttons above the gear in demo order, never docked', () => {
    const sidebar = mountSidebar()
    const rail = sidebar.root.querySelector('[data-sidebar-mini]') as HTMLElement
    const btns = rail.querySelectorAll('[data-rail-sec]')
    expect(btns.length).toBe(5)
    expect(Array.from(btns).map((b) => b.getAttribute('data-rail-sec'))).toEqual([
      'sessions',
      'games',
      'desktop',
      'plugins',
      'artifacts',
    ])
    expect(btns[0].getAttribute('aria-label')).toBe('Sessions')
    expect(btns[1].getAttribute('aria-label')).toBe('Games')
    expect(btns[2].getAttribute('aria-label')).toBe('Desktops')
    expect(btns[3].getAttribute('aria-label')).toBe('Plugins')
    expect(btns[4].getAttribute('aria-label')).toBe('Artifacts')
    // Demo glyphs, one distinctive path pinned per button.
    expect(btns[0].querySelector('svg path')?.getAttribute('d')).toContain('M19.5 12a7.5 7.5 0 0 1-7.5 7.5')
    expect(btns[1].querySelector('svg path')?.getAttribute('d')).toContain('M6 12h4M8 10v4')
    expect(btns[2].querySelector('svg rect')?.getAttribute('x')).toBe('3')
    expect(btns[3].querySelector('svg path')?.getAttribute('d')).toContain('M10 3v3M14 3v3')
    // Optical-size adjustment (eyeballed vs siblings): partially tightened
    // viewBox magnifies the plug; stroke scales down to keep rendered weight.
    expect(btns[3].querySelector('svg')?.getAttribute('viewBox')).toBe('3 1 18 19.5')
    expect(btns[3].querySelector('svg')?.getAttribute('stroke-width')).toBe(String(1.7 * 19.5 / 24))
    expect(btns[4].querySelector('svg path')?.getAttribute('d')).toContain('m12 3 8.5 4.5L12 12')
    const kids = Array.from(rail.children)
    const separator = rail.querySelector('[data-rail-separator]') as HTMLElement
    const gear = rail.querySelector('button[aria-label="Settings"]') as HTMLElement
    expect(kids.indexOf(btns[3])).toBeLessThan(kids.indexOf(separator))
    expect(kids.indexOf(separator)).toBeLessThan(kids.indexOf(gear))
    // mt-px centers the top slot (new session) on the header band's 22px
    // centerline; the section shortcuts flow below it without the nudge.
    const topSlot = rail.children[0] as HTMLElement
    expect(topSlot.getAttribute('aria-label')).toBe('Sessions')
    expect(topSlot.classList.contains('mt-px')).toBe(true)
    expect(btns[1].classList.contains('mt-px')).toBe(false)
    expect(rail.className).toContain('w-[52px] flex-none')
    // The push panel is gone: the root no longer widens, so its transition
    // is back to transform-only and no rail button ever carries .docked.
    expect(sidebar.root.className).toContain('transition-transform')
    expect(sidebar.root.className).not.toContain('transition-[transform,width]')
    expect(sidebar.root.querySelectorAll('[data-rail-sec].docked').length).toBe(0)
    expect(document.querySelectorAll('[data-rail-panel], [data-rail-panel-close]').length).toBe(0)
  })

  it('the flyout exists hidden by default; CSS keeps it fixed, body-level above content below modals', () => {
    mountSidebar()
    expect(flyoutOpen()).toBe(false)
    expect(document.body.contains(flyoutOf())).toBe(true)
    expect(sidebarlessRootsContainFlyout()).toBe(false)
    const css = fs.readFileSync(path.resolve(__dirname, 'index.css'), 'utf-8')
    expect(css).toContain('.rail-flyout { position: fixed;')
    expect(css).toContain('z-index: 44;')
    expect(css).toContain('.rail-flyout.open { opacity: 1; visibility: visible;')
    expect(css).toContain('.rail-flyout-item { width: 100%; display: block;')
    // Opaque surface: the glass-solid alpha let live chat bleed through the
    // flyout. Both themes must define the opaque token.
    expect(css).toContain('background: var(--color-flyout-solid); border: 1px solid var(--color-hairline); border-radius: var(--radius-popover);')
    expect(css).toMatch(/--color-flyout-solid:\s*#171717/)
    expect(css).toMatch(/--color-flyout-solid:\s*#FAFAFA/)
  })

  it('games click opens the flyout with the single builtin; the row click launches chess', () => {
    const sidebar = mountSidebar()
    const onArtifactClick = vi.fn()
    sidebar.onArtifactClick(onArtifactClick)
    railBtnOf(sidebar, 'games').click()
    expect(onArtifactClick).not.toHaveBeenCalled()
    expect(flyoutOpen()).toBe(true)
    const rows = flyoutRows()
    expect(rows.length).toBe(1)
    // Games carry their piece glyph into the flyout row.
    expect(rows[0].textContent).toBe('帅Chinese Chess')
    expect(rows[0].querySelector('span svg circle')).not.toBeNull()
    rows[0].click()
    expect(onArtifactClick).toHaveBeenCalledTimes(1)
    expect(onArtifactClick).toHaveBeenCalledWith('chess')
    expect(flyoutOpen()).toBe(false)
  })

  it('a single configured device: the desktop click opens the flyout; the row click is the device click', () => {
    const sidebar = mountSidebar()
    const onDeviceClick = vi.fn()
    sidebar.onDeviceClick(onDeviceClick)
    const box = device('box')
    sidebar.setRemoteDevices([box])
    railBtnOf(sidebar, 'desktop').click()
    expect(onDeviceClick).not.toHaveBeenCalled()
    expect(flyoutOpen()).toBe(true)
    const rows = flyoutRows()
    expect(rows.length).toBe(1)
    rows[0].click()
    expect(onDeviceClick).toHaveBeenCalledTimes(1)
    expect(onDeviceClick).toHaveBeenCalledWith(box)
    expect(flyoutOpen()).toBe(false)
  })

  it('two devices: the desktop click opens the body-level flyout; the row click opens that device', () => {
    const sidebar = mountSidebar()
    const onDeviceClick = vi.fn()
    sidebar.onDeviceClick(onDeviceClick)
    const box = device('box')
    const e5 = device('e5')
    sidebar.setRemoteDevices([box, e5])
    railBtnOf(sidebar, 'desktop').click()
    expect(flyoutOpen()).toBe(true)
    expect(railBtnOf(sidebar, 'desktop').classList.contains('open')).toBe(true)
    expect(flyoutOf().querySelector('.rail-flyout-title')?.textContent).toBe('Desktops')
    const rows = flyoutRows()
    expect(rows.length).toBe(2)
    expect(rows.map((r) => r.textContent)).toEqual(['box', 'e5'])
    rows[1].click()
    expect(onDeviceClick).toHaveBeenCalledTimes(1)
    expect(onDeviceClick).toHaveBeenCalledWith(e5)
    expect(flyoutOpen()).toBe(false)
    expect(railBtnOf(sidebar, 'desktop').classList.contains('open')).toBe(false)
  })

  it('a second shortcut click toggles the flyout closed', () => {
    const sidebar = mountSidebar()
    sidebar.setRemoteDevices([device('box'), device('e5')])
    railBtnOf(sidebar, 'desktop').click()
    expect(flyoutOpen()).toBe(true)
    railBtnOf(sidebar, 'desktop').click()
    expect(flyoutOpen()).toBe(false)
  })

  it('two running plugins: the plugins click opens the flyout in nav order; standby never lists', () => {
    const sidebar = mountSidebar()
    const onPluginClick = vi.fn()
    sidebar.onPluginClick(onPluginClick)
    const terminal = card('terminal', true)
    const browser = card('browser', true)
    const idle = card('apps', false)
    sidebar.setPlugins([terminal, browser, idle])
    railBtnOf(sidebar, 'plugins').click()
    expect(flyoutOpen()).toBe(true)
    const rows = flyoutRows()
    expect(rows.length).toBe(2)
    expect(rows.map((r) => r.textContent)).toEqual(['terminal', 'browser'])
    expect(flyoutOf().querySelector('.rail-flyout-title')?.textContent).toBe('Plugins')
    expect(flyoutOf().textContent).not.toContain('apps')
    rows[0].click()
    expect(onPluginClick).toHaveBeenCalledTimes(1)
    expect(onPluginClick).toHaveBeenCalledWith(terminal)
    expect(flyoutOpen()).toBe(false)
  })

  it('a single running plugin: the plugins click opens the flyout; the row click is the plugin click', () => {
    const sidebar = mountSidebar()
    const onPluginClick = vi.fn()
    sidebar.onPluginClick(onPluginClick)
    const terminal = card('terminal', true)
    sidebar.setPlugins([terminal, card('apps', false)])
    railBtnOf(sidebar, 'plugins').click()
    expect(flyoutOpen()).toBe(true)
    const rows = flyoutRows()
    expect(rows.length).toBe(1)
    expect(rows[0].textContent).toBe('terminal')
    rows[0].click()
    expect(onPluginClick).toHaveBeenCalledTimes(1)
    expect(onPluginClick).toHaveBeenCalledWith(terminal)
    expect(flyoutOpen()).toBe(false)
  })

  it('three artifacts: the artifacts click opens the flyout; the row passes the exact name', () => {
    const sidebar = mountSidebar()
    const onArtifactClick = vi.fn()
    sidebar.onArtifactClick(onArtifactClick)
    // Deliberately unsorted input: the shared tree sorts mtime desc at every
    // level, so sub/ (its newest child leads the whole list) renders first —
    // insertion order alone cannot satisfy this expectation.
    const items = [
      { name: 'a.html', size: 1, mtime: 1 },
      { name: 'sub/b.md', size: 1, mtime: 3 },
      { name: 'c.png', size: 1, mtime: 2 },
    ]
    sidebar.setArtifacts(items)
    railBtnOf(sidebar, 'artifacts').click()
    expect(flyoutOpen()).toBe(true)
    expect(flyoutOf().querySelector('.rail-flyout-title')?.textContent).toBe('Artifacts')
    // Tree rows (.artifact-row), not .rail-flyout-item buttons: the dir row
    // with its in-place child, then the two top-level files.
    const rows = flyoutOf().querySelectorAll('.artifact-row')
    expect(rows.length).toBe(4)
    expect(rows[0].getAttribute('data-artifact-dir')).toBe('sub')
    expect(rows[1].getAttribute('data-artifact-row')).toBe('sub/b.md')
    expect(rows[2].getAttribute('data-artifact-row')).toBe('c.png')
    expect(rows[3].getAttribute('data-artifact-row')).toBe('a.html')
    rows[1].click()
    expect(onArtifactClick).toHaveBeenCalledTimes(1)
    expect(onArtifactClick).toHaveBeenCalledWith('sub/b.md')
    expect(flyoutOpen()).toBe(false)
  })

  it('flyout artifacts render the shared tree: dir row anatomy identical to the nav\'s', () => {
    const sidebar = mountSidebar()
    sidebar.setArtifacts([
      { name: 'top.html', size: 1, mtime: 9 },
      { name: 'sub/b.md', size: 1, mtime: 3 },
    ])
    railBtnOf(sidebar, 'artifacts').click()
    expect(flyoutOpen()).toBe(true)
    const dirRow = flyoutOf().querySelector('[data-artifact-dir="sub"]') as HTMLElement
    expect(dirRow).not.toBeNull()
    // Icon → name → time: the exact anatomy pins the sidebar pins, because
    // it is the same rendering — a diverging flyout copy would fail these
    // outerHTML comparisons. The closed folder is followed by its hidden
    // folder-open twin (the "/" suffix names the directory, no chevron).
    expect((dirRow.children[0] as SVGSVGElement).outerHTML).toBe(
      renderIcon('folder', { size: 16, className: 'shrink-0 text-t3' }).outerHTML,
    )
    expect((dirRow.children[1] as SVGSVGElement).outerHTML).toBe(
      renderIcon('folder-open', { size: 16, className: 'shrink-0 text-t3 hidden' }).outerHTML,
    )
    expect((dirRow.children[2] as HTMLElement).textContent).toBe('sub/')
    expect((dirRow.children[2] as HTMLElement).className).toBe('text-[13px] truncate flex-1')
    expect((dirRow.children[3] as HTMLElement).className).toBe('text-[10px] text-t3 shrink-0')
  })

  it('expansion toggles inside the flyout: children unhide, icon pair swaps, no open fires', () => {
    const sidebar = mountSidebar()
    const onArtifactClick = vi.fn()
    sidebar.onArtifactClick(onArtifactClick)
    sidebar.setArtifacts([
      { name: 'sub/b.md', size: 1, mtime: 3 },
      { name: 'sub/deep/c.txt', size: 1, mtime: 2 },
    ])
    railBtnOf(sidebar, 'artifacts').click()
    const dirRow = flyoutOf().querySelector('[data-artifact-dir="sub"]') as HTMLElement
    const children = dirRow.nextElementSibling as HTMLElement
    const svgs = dirRow.querySelectorAll('svg')
    expect(children.classList.contains('hidden')).toBe(true)
    expect(svgs[0].classList.contains('hidden')).toBe(false)
    expect(svgs[1].classList.contains('hidden')).toBe(true)

    dirRow.click()
    expect(children.classList.contains('hidden')).toBe(false)
    expect(svgs[0].classList.contains('hidden')).toBe(true)
    expect(svgs[1].classList.contains('hidden')).toBe(false)
    expect(onArtifactClick).not.toHaveBeenCalled()
    expect(flyoutOpen()).toBe(true)
    dirRow.click()
    expect(children.classList.contains('hidden')).toBe(true)
    expect(svgs[0].classList.contains('hidden')).toBe(false)
    expect(svgs[1].classList.contains('hidden')).toBe(true)
    expect(onArtifactClick).not.toHaveBeenCalled()
  })

  it('a file row inside a flyout dir carries data-artifact-row and opens via onArtifactClick', () => {
    const sidebar = mountSidebar()
    const onArtifactClick = vi.fn()
    sidebar.onArtifactClick(onArtifactClick)
    sidebar.setArtifacts([{ name: 'sub/b.md', size: 1, mtime: 3 }])
    railBtnOf(sidebar, 'artifacts').click()
    const fileRow = flyoutOf().querySelector('[data-artifact-row="sub/b.md"]') as HTMLElement
    expect(fileRow).not.toBeNull()
    // Full path on the row: the shell's document-scope syncRows keys the
    // docked bar on this exact attribute value.
    expect(fileRow.getAttribute('data-artifact-row')).toBe('sub/b.md')
    fileRow.click()
    expect(onArtifactClick).toHaveBeenCalledTimes(1)
    expect(onArtifactClick).toHaveBeenCalledWith('sub/b.md')
    expect(flyoutOpen()).toBe(false)
  })

  it('every flyout row rebuild asks the shell to re-sync the docked bar', () => {
    const sidebar = mountSidebar()
    const synced = vi.fn()
    document.addEventListener('gb-docked-sync', synced)
    try {
      sidebar.setArtifacts([{ name: 'only.html', size: 1, mtime: 1 }])
      railBtnOf(sidebar, 'artifacts').click()
      expect(synced).toHaveBeenCalledTimes(1)
      // The fresh-on-open pull landing re-renders the open flyout — that
      // rebuild must re-sync too, or the fresh rows lose the pane's bar.
      sidebar.setArtifacts([{ name: 'new.html', size: 1, mtime: 2 }])
      expect(synced).toHaveBeenCalledTimes(2)
    } finally {
      document.removeEventListener('gb-docked-sync', synced)
    }
  })

  it('a single artifact: the artifacts click opens the flyout; the row click is the artifact click', () => {
    const sidebar = mountSidebar()
    const onArtifactClick = vi.fn()
    sidebar.onArtifactClick(onArtifactClick)
    sidebar.setArtifacts([artifact('only.html')])
    railBtnOf(sidebar, 'artifacts').click()
    expect(flyoutOpen()).toBe(true)
    const rows = flyoutOf().querySelectorAll('.artifact-row')
    expect(rows.length).toBe(1)
    // Tree rows append the relative time to the name.
    expect(rows[0].textContent).toContain('only.html')
    rows[0].click()
    expect(onArtifactClick).toHaveBeenCalledTimes(1)
    expect(onArtifactClick).toHaveBeenCalledWith('only.html')
    expect(flyoutOpen()).toBe(false)
  })

  it('zero-entry sections resolve to nothing on click', () => {
    const sidebar = mountSidebar()
    const onDeviceClick = vi.fn()
    const onPluginClick = vi.fn()
    const onArtifactClick = vi.fn()
    sidebar.onDeviceClick(onDeviceClick)
    sidebar.onPluginClick(onPluginClick)
    sidebar.onArtifactClick(onArtifactClick)
    sidebar.setRemoteDevices([])
    sidebar.setPlugins([])
    sidebar.setArtifacts([])
    railBtnOf(sidebar, 'desktop').click()
    railBtnOf(sidebar, 'plugins').click()
    railBtnOf(sidebar, 'artifacts').click()
    expect(onDeviceClick).not.toHaveBeenCalled()
    expect(onPluginClick).not.toHaveBeenCalled()
    expect(onArtifactClick).not.toHaveBeenCalled()
    expect(flyoutOpen()).toBe(false)
  })

  describe('hover intent', () => {
    beforeEach(() => {
      vi.useFakeTimers()
    })
    afterEach(() => {
      vi.useRealTimers()
    })

    it('mouseenter opens after 350ms, mouseleave closes after the 200ms grace', () => {
      const sidebar = mountSidebar()
      sidebar.setRemoteDevices([device('box'), device('e5')])
      const btn = railBtnOf(sidebar, 'desktop')
      btn.dispatchEvent(new MouseEvent('mouseenter'))
      expect(flyoutOpen()).toBe(false)
      vi.advanceTimersByTime(349)
      expect(flyoutOpen()).toBe(false)
      vi.advanceTimersByTime(1)
      expect(flyoutOpen()).toBe(true)
      btn.dispatchEvent(new MouseEvent('mouseleave'))
      expect(flyoutOpen()).toBe(true)
      vi.advanceTimersByTime(199)
      expect(flyoutOpen()).toBe(true)
      vi.advanceTimersByTime(1)
      expect(flyoutOpen()).toBe(false)
    })

    it('crossing a single-entry icon while a flyout is open does not strand it', () => {
      const sidebar = mountSidebar()
      sidebar.setRemoteDevices([device('box'), device('e5')])
      railBtnOf(sidebar, 'desktop').dispatchEvent(new MouseEvent('mouseenter'))
      vi.advanceTimersByTime(350)
      expect(flyoutOpen()).toBe(true)
      // Single-entry icon: hover clears nothing, leave restarts the grace.
      railBtnOf(sidebar, 'games').dispatchEvent(new MouseEvent('mouseenter'))
      railBtnOf(sidebar, 'games').dispatchEvent(new MouseEvent('mouseleave'))
      expect(flyoutOpen()).toBe(true)
      vi.advanceTimersByTime(199)
      expect(flyoutOpen()).toBe(true)
      vi.advanceTimersByTime(1)
      expect(flyoutOpen()).toBe(false)
    })
    it('re-entering the icon inside the grace window cancels the close', () => {
      const sidebar = mountSidebar()
      sidebar.setRemoteDevices([device('box'), device('e5')])
      const btn = railBtnOf(sidebar, 'desktop')
      btn.dispatchEvent(new MouseEvent('mouseenter'))
      vi.advanceTimersByTime(350)
      expect(flyoutOpen()).toBe(true)
      btn.dispatchEvent(new MouseEvent('mouseleave'))
      vi.advanceTimersByTime(100)
      // Back onto the icon: the grace timer dies, the flyout stays.
      btn.dispatchEvent(new MouseEvent('mouseenter'))
      vi.advanceTimersByTime(300)
      expect(flyoutOpen()).toBe(true)
    })

    it('stepping onto the open flyout keeps it alive; leaving it starts the grace again', () => {
      const sidebar = mountSidebar()
      sidebar.setRemoteDevices([device('box'), device('e5')])
      const btn = railBtnOf(sidebar, 'desktop')
      btn.dispatchEvent(new MouseEvent('mouseenter'))
      vi.advanceTimersByTime(350)
      expect(flyoutOpen()).toBe(true)
      btn.dispatchEvent(new MouseEvent('mouseleave'))
      vi.advanceTimersByTime(150)
      flyoutOf().dispatchEvent(new MouseEvent('mouseenter'))
      vi.advanceTimersByTime(300)
      expect(flyoutOpen()).toBe(true)
      flyoutOf().dispatchEvent(new MouseEvent('mouseleave'))
      vi.advanceTimersByTime(200)
      expect(flyoutOpen()).toBe(false)
    })

    it('leaving before the intent delay fires never opens', () => {
      const sidebar = mountSidebar()
      sidebar.setRemoteDevices([device('box'), device('e5')])
      const btn = railBtnOf(sidebar, 'desktop')
      btn.dispatchEvent(new MouseEvent('mouseenter'))
      vi.advanceTimersByTime(200)
      btn.dispatchEvent(new MouseEvent('mouseleave'))
      vi.advanceTimersByTime(1000)
      expect(flyoutOpen()).toBe(false)
    })

    it('single-entry sections hover into the same flyout — uniform across sections', () => {
      const sidebar = mountSidebar()
      const onArtifactClick = vi.fn()
      sidebar.onArtifactClick(onArtifactClick)
      railBtnOf(sidebar, 'games').dispatchEvent(new MouseEvent('mouseenter'))
      vi.advanceTimersByTime(1000)
      expect(flyoutOpen()).toBe(true)
      expect(flyoutRows().length).toBe(1)
      expect(onArtifactClick).not.toHaveBeenCalled()
    })
  })

  it('Escape closes the open flyout', () => {
    const sidebar = mountSidebar()
    sidebar.setRemoteDevices([device('box'), device('e5')])
    railBtnOf(sidebar, 'desktop').click()
    expect(flyoutOpen()).toBe(true)
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    expect(flyoutOpen()).toBe(false)
  })

  it('a click outside both the flyout and the shortcuts closes it; shortcut clicks keep it', () => {
    const sidebar = mountSidebar()
    sidebar.setRemoteDevices([device('box'), device('e5')])
    railBtnOf(sidebar, 'desktop').click()
    expect(flyoutOpen()).toBe(true)
    // Another shortcut's click is that button's toggle, not an outside
    // dismissal — the flyout stays up.
    railBtnOf(sidebar, 'plugins').dispatchEvent(new MouseEvent('click', { bubbles: true }))
    expect(flyoutOpen()).toBe(true)
    document.body.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    expect(flyoutOpen()).toBe(false)
  })

  it('the flyout lands beside the trigger: +6px right, top clamped into the viewport', () => {
    const sidebar = mountSidebar()
    sidebar.setRemoteDevices([device('box'), device('e5')])
    railBtnOf(sidebar, 'desktop').click()
    // jsdom rects are all zero, so these pin the arithmetic: left = 0+6, and
    // top clamps from -6 up to the 10px floor.
    expect(flyoutOf().style.left).toBe('6px')
    expect(flyoutOf().style.top).toBe('10px')
  })

  it('rail labels resolve per pinned locale', () => {
    localStorage.setItem('gbot-language', 'zh')
    initLocale()
    const sidebar = mountSidebar()
    expect(railBtnOf(sidebar, 'games').getAttribute('aria-label')).toBe('游戏')
    expect(railBtnOf(sidebar, 'desktop').getAttribute('aria-label')).toBe('桌面')
    expect(railBtnOf(sidebar, 'plugins').getAttribute('aria-label')).toBe('插件')
    expect(railBtnOf(sidebar, 'artifacts').getAttribute('aria-label')).toBe('Artifacts')
    sidebar.setRemoteDevices([device('box'), device('e5')])
    railBtnOf(sidebar, 'desktop').click()
    expect(flyoutOf().querySelector('.rail-flyout-title')?.textContent).toBe('桌面')
  })

  it('no locale carries the railPanelClose key anymore', () => {
    for (const file of ['en.ts', 'zh.ts', 'zh-TW.ts']) {
      const src = fs.readFileSync(path.resolve(__dirname, 'i18n/locales', file), 'utf-8')
      expect(src).not.toContain('railPanelClose')
    }
  })
})

// The flyout must never mount inside a sidebar root: the collapsed root's
// overflow:hidden would clip it (that clipping is why it is body-level).
function sidebarlessRootsContainFlyout(): boolean {
  for (const root of document.querySelectorAll('[data-sidebar]')) {
    if (root.contains(document.querySelector('[data-rail-flyout]'))) return true
  }
  return false
}
