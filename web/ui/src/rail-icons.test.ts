import { describe, it, expect, beforeEach, afterEach } from 'vitest'
import fs from 'fs'
import path from 'path'
import { createSidebar, type SidebarHandles } from './sidebar'
import { initLocale } from './i18n'
import type { RemoteDevice } from './vnc'

// Same mount discipline as sidebar_i18n.test.ts: sidebar chrome is app-wide,
// so the rail panel's state machine runs against a body-mounted root.
function mountSidebar(): SidebarHandles {
  const mainContent = document.createElement('div')
  document.body.appendChild(mainContent)
  const sidebar = createSidebar({ mainContent })
  document.body.appendChild(sidebar.root)
  return sidebar
}

const railBtnOf = (sidebar: SidebarHandles, sec: string): HTMLButtonElement =>
  sidebar.root.querySelector(`[data-rail-sec="${sec}"]`) as HTMLButtonElement
const panelOf = (sidebar: SidebarHandles): HTMLElement =>
  sidebar.root.querySelector('[data-rail-panel]') as HTMLElement
const panelBodyOf = (sidebar: SidebarHandles): HTMLElement =>
  sidebar.root.querySelector('[data-rail-panel-body]') as HTMLElement
const listContainerOf = (sidebar: SidebarHandles): HTMLElement =>
  sidebar.root.querySelector('.sidebar-list-height') as HTMLElement
const sectionOf = (sidebar: SidebarHandles, cls: string): HTMLElement =>
  sidebar.root.querySelector(`.${cls}`) as HTMLElement

// First sidebar-* class per list child: sessions-list divs carry none (''),
// so the snapshot pins both presence and order of the four sections.
const listOrder = (sidebar: SidebarHandles): string[] =>
  Array.from(listContainerOf(sidebar).children).map(
    (el) => el.getAttribute('class')?.split(' ').find((c) => c.startsWith('sidebar-')) ?? '',
  )
const HOME_ORDER = ['', 'sidebar-games', 'sidebar-devices', 'sidebar-plugins', 'sidebar-artifacts']

describe('rail icon shortcuts + push panel', () => {
  beforeEach(() => {
    localStorage.removeItem('gbot-language')
    document.body.innerHTML = ''
  })
  afterEach(() => {
    localStorage.removeItem('gbot-language')
    initLocale()
    document.body.innerHTML = ''
  })

  it('the rail gains four shortcut buttons above the gear in demo order', () => {
    const sidebar = mountSidebar()
    const rail = sidebar.root.querySelector('[data-sidebar-mini]') as HTMLElement
    const btns = rail.querySelectorAll('[data-rail-sec]')
    expect(btns.length).toBe(4)
    expect(Array.from(btns).map((b) => b.getAttribute('data-rail-sec'))).toEqual([
      'games',
      'desktop',
      'plugins',
      'artifacts',
    ])
    expect(btns[0].getAttribute('aria-label')).toBe('Games')
    expect(btns[1].getAttribute('aria-label')).toBe('Desktops')
    expect(btns[2].getAttribute('aria-label')).toBe('Plugins')
    expect(btns[3].getAttribute('aria-label')).toBe('Artifacts')
    // Demo glyphs, one distinctive path pinned per button.
    expect(btns[0].querySelector('svg path')?.getAttribute('d')).toContain('M6 12h4M8 10v4')
    expect(btns[1].querySelector('svg rect')?.getAttribute('x')).toBe('3')
    expect(btns[2].querySelector('svg path')?.getAttribute('d')).toContain('M10 3v3M14 3v3')
    expect(btns[3].querySelector('svg path')?.getAttribute('d')).toContain('m12 3 8.5 4.5L12 12')
    // Hairline separator between the shortcuts and the gear; the first
    // shortcut clears the top band (mt-11) so the header hamburger keeps it.
    const kids = Array.from(rail.children)
    const separator = rail.querySelector('[data-rail-separator]') as HTMLElement
    const gear = rail.querySelector('button[aria-label="Settings"]') as HTMLElement
    expect(kids.indexOf(btns[3])).toBeLessThan(kids.indexOf(separator))
    expect(kids.indexOf(separator)).toBeLessThan(kids.indexOf(gear))
    expect(btns[0].classList.contains('mt-11')).toBe(true)
    expect(btns[1].classList.contains('mt-11')).toBe(false)
  })

  it('the push panel exists hidden by default; CSS gate and width hooks live in index.css', () => {
    const sidebar = mountSidebar()
    expect(panelOf(sidebar).classList.contains('open')).toBe(false)
    expect(sidebar.root.classList.contains('rail-panel-open')).toBe(false)
    expect(sidebar.root.querySelectorAll('[data-rail-sec].docked').length).toBe(0)
    const css = fs.readFileSync(path.resolve(__dirname, 'index.css'), 'utf-8')
    expect(css).toContain('[data-sidebar] [data-rail-panel] { display: none; }')
    expect(css).toContain(
      '.desktop-shell.nav-collapsed [data-sidebar] [data-rail-panel].open { display: flex; }',
    )
    expect(css).toContain('.desktop-shell.nav-collapsed > [data-sidebar].rail-panel-open { width: 372px; }')
    // The push rides the root's width transition (rail 52 + panel 320).
    expect(sidebar.root.className).toContain('transition-[transform,width]')
  })

  it('clicking a shortcut opens the push panel hosting that section, button docked', () => {
    const sidebar = mountSidebar()
    railBtnOf(sidebar, 'games').click()
    expect(panelOf(sidebar).classList.contains('open')).toBe(true)
    expect(sidebar.root.classList.contains('rail-panel-open')).toBe(true)
    expect(railBtnOf(sidebar, 'games').classList.contains('docked')).toBe(true)
    expect(railBtnOf(sidebar, 'desktop').classList.contains('docked')).toBe(false)
    const games = sectionOf(sidebar, 'sidebar-games')
    expect(panelBodyOf(sidebar).contains(games)).toBe(true)
    expect(listContainerOf(sidebar).contains(games)).toBe(false)
    expect(games.querySelector('[data-games-header]')).not.toBeNull()
    expect(panelOf(sidebar).querySelector('[data-rail-panel-close]')).not.toBeNull()
  })

  it('clicking another shortcut swaps the hosted section in place', () => {
    const sidebar = mountSidebar()
    railBtnOf(sidebar, 'games').click()
    railBtnOf(sidebar, 'plugins').click()
    expect(panelOf(sidebar).classList.contains('open')).toBe(true)
    expect(panelBodyOf(sidebar).contains(sectionOf(sidebar, 'sidebar-plugins'))).toBe(true)
    expect(panelBodyOf(sidebar).contains(sectionOf(sidebar, 'sidebar-games'))).toBe(false)
    expect(listContainerOf(sidebar).contains(sectionOf(sidebar, 'sidebar-games'))).toBe(true)
    expect(railBtnOf(sidebar, 'plugins').classList.contains('docked')).toBe(true)
    expect(railBtnOf(sidebar, 'games').classList.contains('docked')).toBe(false)
  })

  it('re-clicking the open shortcut closes and restores the original list order', () => {
    const sidebar = mountSidebar()
    railBtnOf(sidebar, 'games').click()
    railBtnOf(sidebar, 'games').click()
    expect(panelOf(sidebar).classList.contains('open')).toBe(false)
    expect(sidebar.root.classList.contains('rail-panel-open')).toBe(false)
    expect(sidebar.root.querySelectorAll('[data-rail-sec].docked').length).toBe(0)
    expect(listOrder(sidebar)).toEqual(HOME_ORDER)
  })

  it('the panel ✕ closes and returns the hosted section', () => {
    const sidebar = mountSidebar()
    railBtnOf(sidebar, 'artifacts').click()
    ;(panelOf(sidebar).querySelector('[data-rail-panel-close]') as HTMLElement).click()
    expect(panelOf(sidebar).classList.contains('open')).toBe(false)
    expect(listContainerOf(sidebar).contains(sectionOf(sidebar, 'sidebar-artifacts'))).toBe(true)
    expect(listOrder(sidebar)).toEqual(HOME_ORDER)
  })

  it('Escape closes the open panel', () => {
    const sidebar = mountSidebar()
    railBtnOf(sidebar, 'artifacts').click()
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    expect(panelOf(sidebar).classList.contains('open')).toBe(false)
    expect(listOrder(sidebar)).toEqual(HOME_ORDER)
  })

  it('a click outside the sidebar leaves the panel open — B closes only via icon/✕/Escape', () => {
    const sidebar = mountSidebar()
    railBtnOf(sidebar, 'games').click()
    document.body.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    expect(panelOf(sidebar).classList.contains('open')).toBe(true)
    expect(listOrder(sidebar)).not.toEqual(HOME_ORDER)
  })

  it('a hidden-empty section still hosts with its header, and hides again on return', () => {
    const sidebar = mountSidebar()
    sidebar.setRemoteDevices([])
    const devices = sectionOf(sidebar, 'sidebar-devices')
    expect(devices.classList.contains('hidden')).toBe(true)
    railBtnOf(sidebar, 'desktop').click()
    expect(devices.classList.contains('hidden')).toBe(false)
    expect(panelBodyOf(sidebar).contains(devices)).toBe(true)
    expect(devices.querySelector('[data-devices-header]')).not.toBeNull()
    railBtnOf(sidebar, 'desktop').click()
    expect(devices.classList.contains('hidden')).toBe(true)
    expect(listContainerOf(sidebar).contains(devices)).toBe(true)
  })

  it('plugins mirrors the devices empty-host behaviour', () => {
    const sidebar = mountSidebar()
    sidebar.setPlugins([])
    const plugins = sectionOf(sidebar, 'sidebar-plugins')
    expect(plugins.classList.contains('hidden')).toBe(true)
    railBtnOf(sidebar, 'plugins').click()
    expect(plugins.classList.contains('hidden')).toBe(false)
    expect(plugins.querySelector('[data-plugins-header]')).not.toBeNull()
    railBtnOf(sidebar, 'plugins').click()
    expect(plugins.classList.contains('hidden')).toBe(true)
  })

  it('a refresh landing mid-host cannot hide the hosted section', () => {
    const sidebar = mountSidebar()
    const box: RemoteDevice = { name: 'box', addr: 'h:1', pass: '' }
    const sec = sectionOf(sidebar, 'sidebar-devices')
    sidebar.setRemoteDevices([box])
    railBtnOf(sidebar, 'desktop').click()
    sidebar.setRemoteDevices([])
    expect(sec.classList.contains('hidden')).toBe(false)
    railBtnOf(sidebar, 'desktop').click()
    expect(sec.classList.contains('hidden')).toBe(true)
    // Reverse: emptied into the panel, refilled before return — unhosting
    // re-applies the fresh non-empty flag.
    sidebar.setRemoteDevices([])
    railBtnOf(sidebar, 'desktop').click()
    sidebar.setRemoteDevices([box])
    expect(sec.classList.contains('hidden')).toBe(false)
    railBtnOf(sidebar, 'desktop').click()
    expect(sec.classList.contains('hidden')).toBe(false)
  })

  it('leaving the desktop gate closes the panel and restores the sections', () => {
    const sidebar = mountSidebar()
    railBtnOf(sidebar, 'games').click()
    sidebar.setDesktop(false)
    expect(panelOf(sidebar).classList.contains('open')).toBe(false)
    expect(listOrder(sidebar)).toEqual(HOME_ORDER)
  })

  it('closeRailPanel is the nav-expansion hook: closes once, idempotent after', () => {
    const sidebar = mountSidebar()
    railBtnOf(sidebar, 'games').click()
    sidebar.closeRailPanel()
    expect(panelOf(sidebar).classList.contains('open')).toBe(false)
    expect(listOrder(sidebar)).toEqual(HOME_ORDER)
    sidebar.closeRailPanel()
    expect(listOrder(sidebar)).toEqual(HOME_ORDER)
  })

  it('rail labels resolve per pinned locale; the close button carries its own key', () => {
    localStorage.setItem('gbot-language', 'zh')
    initLocale()
    const sidebar = mountSidebar()
    expect(railBtnOf(sidebar, 'games').getAttribute('aria-label')).toBe('游戏')
    expect(railBtnOf(sidebar, 'desktop').getAttribute('aria-label')).toBe('桌面')
    expect(railBtnOf(sidebar, 'plugins').getAttribute('aria-label')).toBe('插件')
    expect(railBtnOf(sidebar, 'artifacts').getAttribute('aria-label')).toBe('Artifacts')
    expect(
      sidebar.root.querySelector('[data-rail-panel-close]')?.getAttribute('aria-label'),
    ).toBe('收起面板')
  })
})
