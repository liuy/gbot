import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { createWindowControls, mountWindowControls } from './win_controls'

// jsdom has no window.wails: each test shapes it explicitly and the cleanup
// deletes it, so the runtime-detection gate stays honest across tests.
type WailsStub = {
  Window: {
    Minimise: ReturnType<typeof vi.fn>
    ToggleMaximise: ReturnType<typeof vi.fn>
    Close: ReturnType<typeof vi.fn>
  }
}
function stubWails(): WailsStub {
  const wails: WailsStub = {
    Window: {
      Minimise: vi.fn(() => Promise.resolve()),
      ToggleMaximise: vi.fn(() => Promise.resolve()),
      Close: vi.fn(() => Promise.resolve()),
    },
  }
  ;(window as unknown as { wails?: unknown }).wails = wails
  return wails
}
function deleteWails() {
  delete (window as unknown as { wails?: unknown }).wails
}

describe('createWindowControls', () => {
  beforeEach(() => {
    deleteWails()
    document.documentElement.classList.remove('win-shell')
    document.body.innerHTML = ''
  })
  afterEach(() => {
    deleteWails()
    document.documentElement.classList.remove('win-shell')
    document.body.querySelector('[data-win-controls]')?.remove()
  })

  it('cold start: no window.wails means no controls', () => {
    expect(createWindowControls()).toBeNull()
  })

  it('window.wails without Window also means no controls', () => {
    ;(window as unknown as { wails?: unknown }).wails = { Browser: {} }
    expect(createWindowControls()).toBeNull()
  })

  it('hot path: the trio is three <button type=button> in min → max → close order', () => {
    stubWails()
    const controls = createWindowControls()
    expect(controls).not.toBeNull()
    const el = controls!.el
    expect(el.getAttribute('data-win-controls')).toBe('')
    expect(el.className).toBe('fixed top-0 right-0 z-[80] h-11 flex')
    const children = Array.from(el.children)
    expect(children).toHaveLength(3)
    const [min, max, close] = children as HTMLButtonElement[]
    // Element type and attribute pins: a div or a missing data attribute
    // must fail here, not hide behind querySelector null-safety.
    expect(min.tagName).toBe('BUTTON')
    expect(max.tagName).toBe('BUTTON')
    expect(close.tagName).toBe('BUTTON')
    expect(min.type).toBe('button')
    expect(max.type).toBe('button')
    expect(close.type).toBe('button')
    expect(min.getAttribute('data-win-minimize')).toBe('')
    expect(max.getAttribute('data-win-maximize')).toBe('')
    expect(close.getAttribute('data-win-close')).toBe('')
    // Buttons carry only the svg: a stray text glyph (✕) would duplicate
    // the icon and show in the bar.
    expect(min.children).toHaveLength(1)
    // Full-SVG pins, per icon: attributes (16×16, 1.4 stroke, currentColor,
    // no fill), the maximize rect, and the exact path data from the visual
    // spec — every attribute and branch of trioSvg is load-bearing geometry.
    const svgPins = (btn: HTMLButtonElement, inner: string) => {
      const svg = btn.querySelector('svg')
      expect(svg).not.toBeNull()
      expect(svg!.getAttribute('xmlns')).toBe('http://www.w3.org/2000/svg')
      expect(svg!.getAttribute('width')).toBe('16')
      expect(svg!.getAttribute('height')).toBe('16')
      expect(svg!.getAttribute('viewBox')).toBe('0 0 16 16')
      expect(svg!.getAttribute('stroke')).toBe('currentColor')
      expect(svg!.getAttribute('stroke-width')).toBe('1.4')
      expect(svg!.getAttribute('fill')).toBe('none')
      expect(svg!.getAttribute('aria-hidden')).toBe('true')
      // Namespace pins: jsdom's innerHTML serializes foreign-namespace
      // children by local name, so only namespaceURI exposes a mutated
      // createElementNS namespace — and SVG only renders as SVG in it.
      expect(svg!.namespaceURI).toBe('http://www.w3.org/2000/svg')
      for (const child of Array.from(svg!.children)) {
        expect(child.namespaceURI).toBe('http://www.w3.org/2000/svg')
      }
      expect(svg!.innerHTML).toBe(inner)
    }
    svgPins(min, '<path d="M3 8h10"></path>')
    svgPins(max, '<rect x="4" y="4" width="8" height="8" rx="1"></rect>')
    svgPins(close, '<path d="M4 4l8 8"></path><path d="M12 4l-8 8"></path>')
    expect(el.textContent).not.toContain('✕')
    // Shared geometry class; the close button adds the red hover on top.
    expect(min.className).toBe('w-11 h-11 flex items-center justify-center text-t1 rounded-none hover:bg-blue/10')
    expect(max.className).toBe('w-11 h-11 flex items-center justify-center text-t1 rounded-none hover:bg-blue/10')
    expect(close.className).toBe(
      'w-11 h-11 flex items-center justify-center text-t1 rounded-none hover:bg-blue/10 hover:bg-[var(--color-red)] hover:text-white',
    )
  })

  it('clicking minimize fires Minimise exactly once and never the other two', () => {
    const wails = stubWails()
    const controls = createWindowControls()!
    ;(controls.el.querySelector('[data-win-minimize]') as HTMLButtonElement).click()
    expect(wails.Window.Minimise).toHaveBeenCalledTimes(1)
    expect(wails.Window.ToggleMaximise).not.toHaveBeenCalled()
    expect(wails.Window.Close).not.toHaveBeenCalled()
  })

  it('clicking maximize fires ToggleMaximise exactly once and never the other two', () => {
    const wails = stubWails()
    const controls = createWindowControls()!
    ;(controls.el.querySelector('[data-win-maximize]') as HTMLButtonElement).click()
    expect(wails.Window.ToggleMaximise).toHaveBeenCalledTimes(1)
    expect(wails.Window.Minimise).not.toHaveBeenCalled()
    expect(wails.Window.Close).not.toHaveBeenCalled()
  })

  it('clicking close fires Close exactly once and never the other two', () => {
    const wails = stubWails()
    const controls = createWindowControls()!
    ;(controls.el.querySelector('[data-win-close]') as HTMLButtonElement).click()
    expect(wails.Window.Close).toHaveBeenCalledTimes(1)
    expect(wails.Window.Minimise).not.toHaveBeenCalled()
    expect(wails.Window.ToggleMaximise).not.toHaveBeenCalled()
  })

  it('a rejected window call stays fire-and-forget: no unhandled rejection', async () => {
    const wails = stubWails()
    wails.Window.Minimise.mockReturnValue(Promise.reject(new Error('gone')))
    const errors: string[] = []
    const onUnhandled = (e: PromiseRejectionEvent) => errors.push(String(e.reason))
    window.addEventListener('unhandledrejection', onUnhandled)
    try {
      const controls = createWindowControls()!
      ;(controls.el.querySelector('[data-win-minimize]') as HTMLButtonElement).click()
      await Promise.resolve()
      await Promise.resolve()
      expect(errors).toEqual([])
    } finally {
      window.removeEventListener('unhandledrejection', onUnhandled)
    }
  })

  it('destroy removes the listeners and the element; a click after destroy reaches nothing', () => {
    const wails = stubWails()
    const controls = createWindowControls()!
    const parent = document.createElement('div')
    parent.appendChild(controls.el)
    const btn = controls.el.querySelector('[data-win-close]') as HTMLButtonElement
    controls.destroy()
    expect(controls.el.parentElement).toBeNull()
    btn.click()
    expect(wails.Window.Close).not.toHaveBeenCalled()
  })

  it('recovery: with window.wails deleted again detection goes back to null', () => {
    stubWails()
    expect(createWindowControls()).not.toBeNull()
    deleteWails()
    expect(createWindowControls()).toBeNull()
  })
})

describe('mountWindowControls', () => {
  beforeEach(() => {
    deleteWails()
    document.documentElement.classList.remove('win-shell')
    document.body.innerHTML = ''
  })
  afterEach(() => {
    deleteWails()
    document.documentElement.classList.remove('win-shell')
    document.body.querySelector('[data-win-controls]')?.remove()
  })

  it('with the wails runtime: the trio lands on body and <html> gains win-shell', () => {
    stubWails()
    mountWindowControls()
    const el = document.body.querySelector('[data-win-controls]')
    expect(el).not.toBeNull()
    expect(el!.parentElement).toBe(document.body)
    expect(document.documentElement.classList.contains('win-shell')).toBe(true)
  })

  it('without the wails runtime: nothing mounts and <html> stays clean', () => {
    mountWindowControls()
    expect(document.body.querySelector('[data-win-controls]')).toBeNull()
    expect(document.documentElement.classList.contains('win-shell')).toBe(false)
  })
})
