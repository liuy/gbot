import { describe, it, expect } from 'vitest'
import { renderIcon, SVG_NS } from './icons'
import type { IconName } from './icons'

describe('renderIcon — basic SVG element', () => {
  it('returns an SVGElement with the SVG namespace', () => {
    const el = renderIcon('plus')
    expect(el.namespaceURI).toBe(SVG_NS)
    expect(el.tagName).toBe('svg')
  })

  it('serializes xmlns attribute on the root svg', () => {
    const el = renderIcon('plus')
    expect(el.getAttribute('xmlns')).toBe(SVG_NS)
  })

  it('defaults width/height to 24 with viewBox 0 0 24 24', () => {
    const el = renderIcon('plus')
    expect(el.getAttribute('width')).toBe('24')
    expect(el.getAttribute('height')).toBe('24')
    expect(el.getAttribute('viewBox')).toBe('0 0 24 24')
  })

  it('honours a custom size', () => {
    const el = renderIcon('plus', { size: 18 })
    expect(el.getAttribute('width')).toBe('18')
    expect(el.getAttribute('height')).toBe('18')
  })

  it('sets aria-hidden so screen readers skip decorative icons', () => {
    expect(renderIcon('plus').getAttribute('aria-hidden')).toBe('true')
  })

  it('forwards className to the svg class attribute', () => {
    expect(renderIcon('plus', { className: 'spin' }).getAttribute('class')).toBe('spin')
  })

  it('omits class attribute entirely when no className is given', () => {
    expect(renderIcon('plus').getAttribute('class')).toBe(null)
  })

  it('treats empty-string className like no className', () => {
    expect(renderIcon('plus', { className: '' }).getAttribute('class')).toBe(null)
  })
})

describe('renderIcon — one-to-one ratio badge', () => {
  it('renders the ratio as text, not as stroked paths', () => {
    const el = renderIcon('one-to-one')
    const text = el.querySelector('text')
    expect(text?.textContent).toBe('1:1')
    // The outline variant strokes the svg; the glyphs must opt out or they
    // render as hollow outlines at chip size.
    expect(text?.getAttribute('stroke')).toBe('none')
    expect(text?.getAttribute('fill')).toBe('currentColor')
    expect(el.querySelector('rect')).not.toBeNull()
  })
})

describe('renderIcon — outline variant', () => {
  it('plus sets outline defaults with strokeWidth 2.5', () => {
    const el = renderIcon('plus')
    expect(el.getAttribute('fill')).toBe('none')
    expect(el.getAttribute('stroke')).toBe('currentColor')
    expect(el.getAttribute('stroke-width')).toBe('2.5')
    expect(el.getAttribute('stroke-linecap')).toBe('round')
    expect(el.getAttribute('stroke-linejoin')).toBe('round')
  })

  it('caller strokeWidth overrides defaultStrokeWidth', () => {
    expect(renderIcon('plus', { strokeWidth: 3 }).getAttribute('stroke-width')).toBe('3')
  })

  it('plus strokeWidth defaults to 2.5', () => {
    expect(renderIcon('plus').getAttribute('stroke-width')).toBe('2.5')
  })

  it('minus mirrors plus: one horizontal path at strokeWidth 2.5', () => {
    const el = renderIcon('minus')
    expect(el.children.length).toBe(1)
    expect(el.children[0].tagName).toBe('path')
    expect(el.getAttribute('stroke-width')).toBe('2.5')
    expect(el.getAttribute('fill')).toBe('none')
  })

  it('camera strokeWidth defaults to 2', () => {
    expect(renderIcon('camera').getAttribute('stroke-width')).toBe('2')
  })

  it('image strokeWidth defaults to 2', () => {
    expect(renderIcon('image').getAttribute('stroke-width')).toBe('2')
  })

  it('file strokeWidth defaults to 2', () => {
    expect(renderIcon('file').getAttribute('stroke-width')).toBe('2')
  })

  it('film strokeWidth defaults to 2', () => {
    expect(renderIcon('film').getAttribute('stroke-width')).toBe('2')
  })

  it('eye strokeWidth defaults to 2', () => {
    expect(renderIcon('eye').getAttribute('stroke-width')).toBe('2')
  })

  it('pointer strokeWidth defaults to 2', () => {
    expect(renderIcon('pointer').getAttribute('stroke-width')).toBe('2')
  })

  it('maximize strokeWidth defaults to 2', () => {
    expect(renderIcon('maximize').getAttribute('stroke-width')).toBe('2')
  })

  it('globe strokeWidth defaults to 2', () => {
    expect(renderIcon('globe').getAttribute('stroke-width')).toBe('2')
  })

  it('box strokeWidth defaults to 2', () => {
    expect(renderIcon('box').getAttribute('stroke-width')).toBe('2')
  })

  it('folder strokeWidth defaults to 2', () => {
    expect(renderIcon('folder').getAttribute('stroke-width')).toBe('2')
  })

  it('folder-open carries its two subpaths verbatim (the artifacts expand state)', () => {
    const el = renderIcon('folder-open')
    expect(el.getAttribute('stroke-width')).toBe('2')
    const ds = [...el.querySelectorAll('path')].map((p) => p.getAttribute('d'))
    expect(ds).toEqual([
      'M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2v9z',
      'M2 10h20',
    ])
  })

  it('refresh strokeWidth defaults to 2.5', () => {
    expect(renderIcon('refresh').getAttribute('stroke-width')).toBe('2.5')
  })

  it('moon strokeWidth defaults to 2', () => {
    expect(renderIcon('moon').getAttribute('stroke-width')).toBe('2')
  })

  it('sun strokeWidth defaults to 2', () => {
    expect(renderIcon('sun').getAttribute('stroke-width')).toBe('2')
  })

  it('user strokeWidth defaults to 2', () => {
    expect(renderIcon('user').getAttribute('stroke-width')).toBe('2')
  })

  it('chevron-right strokeWidth defaults to 1.5', () => {
    expect(renderIcon('chevron-right').getAttribute('stroke-width')).toBe('1.5')
  })

  it('imageUp strokeWidth defaults to 2', () => {
    const el = renderIcon('imageUp')
    expect(el.getAttribute('fill')).toBe('none')
    expect(el.getAttribute('stroke')).toBe('currentColor')
    expect(el.getAttribute('stroke-width')).toBe('2')
    expect(el.getAttribute('stroke-linecap')).toBe('round')
    expect(el.getAttribute('stroke-linejoin')).toBe('round')
  })

  it('imageUp packs three paths then circle in source order', () => {
    const el = renderIcon('imageUp')
    expect(el.children.length).toBe(4)
    expect(el.children[0].tagName).toBe('path')
    expect(el.children[1].tagName).toBe('path')
    expect(el.children[2].tagName).toBe('path')
    expect(el.children[3].tagName).toBe('circle')
    expect(el.children[0].getAttribute('d')).toBe(
      'M10.3 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2v10l-3.1-3.1a2 2 0 0 0-2.814.014L6 21',
    )
    expect(el.children[1].getAttribute('d')).toBe('m14 19.5 3-3 3 3')
    expect(el.children[2].getAttribute('d')).toBe('M17 22v-5.5')
    expect(el.children[3].getAttribute('cx')).toBe('9')
    expect(el.children[3].getAttribute('cy')).toBe('9')
    expect(el.children[3].getAttribute('r')).toBe('2')
  })

  it('markdownUp strokeWidth defaults to 1.25', () => {
    expect(renderIcon('markdownUp').getAttribute('stroke-width')).toBe('1.25')
  })

  it('outline children are parsed into the SVG namespace', () => {
    const el = renderIcon('plus')
    expect(el.children.length).toBe(1)
    expect(el.children[0].namespaceURI).toBe(SVG_NS)
    expect(el.children[0].tagName).toBe('path')
  })

  it('refresh is the canonical task_panel arc only (no arrow path)', () => {
    const el = renderIcon('refresh')
    expect(el.children.length).toBe(1)
    expect(el.children[0].tagName).toBe('path')
    expect(el.children[0].getAttribute('d')).toBe('M21 12a9 9 0 11-6.219-8.56')
  })

  it('image packs rect + circle + path in source order', () => {
    const el = renderIcon('image')
    expect(el.children.length).toBe(3)
    expect(el.children[0].tagName).toBe('rect')
    expect(el.children[1].tagName).toBe('circle')
    expect(el.children[2].tagName).toBe('path')
  })

  it('camera packs path + circle in source order', () => {
    const el = renderIcon('camera')
    expect(el.children.length).toBe(2)
    expect(el.children[0].tagName).toBe('path')
    expect(el.children[1].tagName).toBe('circle')
  })

  it('file packs path + polyline in source order', () => {
    const el = renderIcon('file')
    expect(el.children.length).toBe(2)
    expect(el.children[0].tagName).toBe('path')
    expect(el.children[1].tagName).toBe('polyline')
  })
})

describe('renderIcon — markdownUp narrowed viewport', () => {
  it('markdownUp renders the narrowed viewBox 4.5 4.5 15 15', () => {
    expect(renderIcon('markdownUp').getAttribute('viewBox')).toBe('4.5 4.5 15 15')
    // Default viewBox must not regress for full-frame icons.
    expect(renderIcon('plus').getAttribute('viewBox')).toBe('0 0 24 24')
  })

  it('markdownUp pins the flipped up-arrow path', () => {
    const el = renderIcon('markdownUp')
    expect(el.children.length).toBe(3)
    expect(el.children[0].tagName).toBe('path')
    expect(el.children[1].tagName).toBe('path')
    expect(el.children[2].tagName).toBe('path')
    expect(el.children[0].getAttribute('d')).toBe(
      'M3 7a2 2 0 0 1 2 -2h14a2 2 0 0 1 2 2v10a2 2 0 0 1 -2 2h-14a2 2 0 0 1 -2 -2v-10',
    )
    expect(el.children[1].getAttribute('d')).toBe('M7 15v-6l2 2l2 -2v6')
    expect(el.children[2].getAttribute('d')).toBe('M14 11l2 -2l2 2m-2 -2v6')
  })
})

describe('renderIcon — solid variant', () => {
  it('send uses fill=currentColor and sets no stroke', () => {
    const el = renderIcon('send')
    expect(el.getAttribute('fill')).toBe('currentColor')
    expect(el.getAttribute('stroke')).toBe(null)
  })

  it('send path is the redrawn 24vb arrow (strict equality)', () => {
    const el = renderIcon('send')
    const path = el.querySelector('path')
    expect(path?.getAttribute('d')).toBe('M4 12l16-8-8 16-2-6-6-2z')
  })
})

describe('renderIcon — mixed variant', () => {
  it('tai-chi leaves svg-level fill/stroke unset', () => {
    const el = renderIcon('tai-chi')
    expect(el.getAttribute('fill')).toBe(null)
    expect(el.getAttribute('stroke')).toBe(null)
  })

  it('tai-chi preserves path/circle source order including the CSS-var fill', () => {
    const el = renderIcon('tai-chi')
    expect(el.children.length).toBe(3)
    expect(el.children[0].tagName).toBe('path')
    expect(el.children[0].getAttribute('fill')).toBe('currentColor')
    expect(el.children[1].tagName).toBe('circle')
    expect(el.children[1].getAttribute('fill')).toBe('currentColor')
    expect(el.children[2].tagName).toBe('circle')
    expect(el.children[2].getAttribute('fill')).toBe('var(--color-ink2, white)')
  })

  it('menu renders two rects with their own fill/stroke', () => {
    const el = renderIcon('menu')
    expect(el.children.length).toBe(2)
    expect(el.children[0].tagName).toBe('rect')
    expect(el.children[1].tagName).toBe('rect')
    expect(el.children[0].getAttribute('fill')).toBe('currentColor')
    expect(el.children[0].getAttribute('stroke')).toBe('none')
  })

  it('menu preserves the longer-top / shorter-bottom hamburger geometry', () => {
    const el = renderIcon('menu')
    const top = el.children[0]
    const bottom = el.children[1]
    expect(parseFloat(top.getAttribute('width')!)).toBeGreaterThan(
      parseFloat(bottom.getAttribute('width')!),
    )
  })
})

describe('renderIcon — future icons are registered', () => {
  const future: IconName[] = ['x', 'upload', 'chevron-right', 'scroll-to-bottom']
  for (const name of future) {
    it(`${name} renders at least one child element`, () => {
      const el = renderIcon(name)
      expect(el.children.length).toBeGreaterThanOrEqual(1)
      expect(el.children[0].namespaceURI).toBe(SVG_NS)
    })
  }
})

describe('renderIcon — DOM integration', () => {
  it('mounts inside a div via appendChild', () => {
    const div = document.createElement('div')
    div.appendChild(renderIcon('plus'))
    expect(div.querySelector('svg')).not.toBeNull()
    expect(div.querySelector('svg path')).not.toBeNull()
  })

  it('two consecutive calls return distinct svg instances with distinct children', () => {
    const a = renderIcon('plus')
    const b = renderIcon('plus')
    expect(a).not.toBe(b)
    expect(a.children[0]).not.toBe(b.children[0])
  })

  it('replaceChildren on a button yields a single svg child', () => {
    const btn = document.createElement('button')
    btn.replaceChildren(renderIcon('plus', { className: 'h-6 w-6' }))
    expect(btn.children.length).toBe(1)
    expect(btn.children[0].tagName).toBe('svg')
    expect(btn.children[0].getAttribute('class')).toBe('h-6 w-6')
  })

  it('outerHTML round-trip retains xmlns so the svg stays well-formed', () => {
    const html = renderIcon('plus').outerHTML
    expect(html).toContain('xmlns="http://www.w3.org/2000/svg"')
    expect(html).toContain('viewBox="0 0 24 24"')
    expect(html).toContain('d="M12 5v14M5 12h14"')
  })
})
