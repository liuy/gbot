import { createElement } from './dom'

// The Windows shell's pinned min/max/close trio (frameless titlebar, see
// gui_windows.go): fixed at the window's top-right corner, above every pane
// surface. Plain DOM buttons calling window.wails.Window — never the native
// non-client hit test, so the Win11 snap-layout flyout does not appear;
// maximize still works via ToggleMaximise and the band drag regions.
//
// Everything here is gated on the wails runtime's presence: on the phone and
// in plain browsers window.wails is absent, createWindowControls returns
// null and mountWindowControls mounts nothing — phone/browser DOM and CSS
// stay byte-identical (the win-shell class drives every new CSS rule).

type WailsWindow = NonNullable<NonNullable<Window['wails']>['Window']>

const BTN =
  'w-11 h-11 flex items-center justify-center text-t1 rounded-none hover:bg-blue/10'
const CLOSE_BTN = BTN + ' hover:bg-[var(--color-red)] hover:text-white'

// Geometry pinned from the visual spec (frameless-titlebar-proto.html):
// 16×16 icons, 1.4 stroke — minimize M3 8h10, maximize rect, close X.
function trioSvg(icon: 'minimize' | 'maximize' | 'close'): SVGElement {
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg')
  svg.setAttribute('xmlns', 'http://www.w3.org/2000/svg')
  svg.setAttribute('width', '16')
  svg.setAttribute('height', '16')
  svg.setAttribute('viewBox', '0 0 16 16')
  svg.setAttribute('stroke', 'currentColor')
  svg.setAttribute('stroke-width', '1.4')
  svg.setAttribute('fill', 'none')
  svg.setAttribute('aria-hidden', 'true')
  if (icon === 'maximize') {
    const r = document.createElementNS('http://www.w3.org/2000/svg', 'rect')
    r.setAttribute('x', '4')
    r.setAttribute('y', '4')
    r.setAttribute('width', '8')
    r.setAttribute('height', '8')
    r.setAttribute('rx', '1')
    svg.append(r)
    return svg
  }
  // Split paths on | : the close icon is two strokes in one viewBox.
  const ds = icon === 'minimize' ? ['M3 8h10'] : ['M4 4l8 8', 'M12 4l-8 8']
  for (const d of ds) {
    const p = document.createElementNS('http://www.w3.org/2000/svg', 'path')
    p.setAttribute('d', d)
    svg.append(p)
  }
  return svg
}

export function createWindowControls(): { el: HTMLElement; destroy(): void } | null {
  // Detection is creation-time: no wails runtime (phone, plain browser) →
  // nothing to mount. A teardown test re-checks with the global deleted.
  if (!window.wails?.Window) return null

  const bound: Array<[HTMLElement, () => void]> = []
  const bind = (
    attr: string,
    className: string,
    icon: 'minimize' | 'maximize' | 'close',
    call: (win: WailsWindow) => void,
  ): HTMLElement => {
    const btn = createElement('button', className)
    btn.type = 'button'
    btn.setAttribute('data-win-' + attr, '')
    btn.append(trioSvg(icon))
    const handler = () => {
      // Click-time read (not a captured Window): a shell restart swaps the
      // runtime object, and a stale reference would call into a dead window.
      const win = window.wails?.Window
      if (!win) return
      call(win)
    }
    btn.addEventListener('click', handler)
    bound.push([btn, handler])
    return btn
  }
  // Fire-and-forget: a rejected call must never surface as an unhandled
  // rejection in the wui.
  const el = createElement('div', 'fixed top-0 right-0 z-[80] h-11 flex')
  el.setAttribute('data-win-controls', '')
  el.append(
    bind('minimize', BTN, 'minimize', (win) => void win.Minimise().catch(() => undefined)),
    bind('maximize', BTN, 'maximize', (win) => void win.ToggleMaximise().catch(() => undefined)),
    bind('close', CLOSE_BTN, 'close', (win) => void win.Close().catch(() => undefined)),
  )

  return {
    el,
    destroy: () => {
      for (const [btn, handler] of bound) btn.removeEventListener('click', handler)
      bound.length = 0
      el.remove()
    },
  }
}

// Boot helper: mount the trio and flip the document into win-shell mode, the
// class every frameless CSS rule (drag bands, --winpad-right reservation)
// hangs off. No-op without the wails runtime.
export function mountWindowControls(): void {
  const controls = createWindowControls()
  if (!controls) return
  document.body.append(controls.el)
  document.documentElement.classList.add('win-shell')
}
