import { describe, it, expect } from 'vitest'
import { readFileSync } from 'fs'
import { resolve } from 'path'
import { renderMarkdown, renderMarkdownNoHighlight, ensureTableBlankLine } from './markdown'

const css = readFileSync(resolve(__dirname, 'index.css'), 'utf-8')

function container(html: string): HTMLElement {
  const el = document.createElement('div')
  el.innerHTML = html
  return el
}

describe('ensureTableBlankLine', () => {
  it('keeps header and separator adjacent (table at start)', () => {
    const input = '| H1 | H2 |\n|---|---|\n| a | b |'
    const out = ensureTableBlankLine(input)
    expect(out).toContain('| H1 | H2 |\n|---|---|')
  })

  it('inserts blank line before table when preceded by text', () => {
    const input = 'Some text\n| H1 | H2 |\n|---|---|\n| a | b |'
    const out = ensureTableBlankLine(input)
    expect(out).toContain('Some text\n\n| H1 | H2 |')
    expect(out).toContain('| H1 | H2 |\n|---|---|')
  })

  it('does not add extra blank line when one already exists', () => {
    const input = 'Some text\n\n| H1 | H2 |\n|---|---|\n| a | b |'
    const out = ensureTableBlankLine(input)
    expect(out).not.toContain('\n\n\n|')
    expect(out).toContain('| H1 | H2 |\n|---|---|')
  })

  it('does not break code blocks containing pipe characters', () => {
    const input = '```\necho "| a | b |"\n```\nText after.'
    const out = ensureTableBlankLine(input)
    expect(out).toBe(input)
  })
})

describe('renderMarkdown', () => {
  it('renders **bold** as <strong>', () => {
    const el = container(renderMarkdown('**bold**'))
    expect(el.querySelector('strong')?.textContent).toBe('bold')
  })

  it('renders inline code as <code> not inside <pre>', () => {
    const el = container(renderMarkdown('text with `inline` code'))
    const inlineCodes = el.querySelectorAll(':not(pre) > code')
    expect(inlineCodes.length).toBe(1)
    expect(inlineCodes[0].textContent).toBe('inline')
  })

  it('renders unordered list', () => {
    const el = container(renderMarkdown('- item 1\n- item 2'))
    const ul = el.querySelector('ul')
    expect(ul).toBeTruthy()
    expect(ul!.children.length).toBe(2)
  })

  it('renders ordered list', () => {
    const el = container(renderMarkdown('1. first\n2. second'))
    const ol = el.querySelector('ol')
    expect(ol).toBeTruthy()
    expect(ol!.children.length).toBe(2)
  })

  it('renders table with th and td', () => {
    const el = container(renderMarkdown('| H1 | H2 |\n|---|---|\n| a | b |'))
    const table = el.querySelector('table')
    expect(table).toBeTruthy()
    expect(table!.querySelectorAll('th').length).toBe(2)
    expect(table!.querySelectorAll('td').length).toBe(2)
  })

  it('renders code block with hljs class on <code>', () => {
    const el = container(renderMarkdown('```python\nprint("hi")\n```'))
    const pre = el.querySelector('pre')
    expect(pre).toBeTruthy()
    const code = pre!.querySelector('code')
    expect(code?.className).toContain('hljs')
  })

  it('renders rust code block with language label in header', () => {
    const el = container(renderMarkdown('```rust\nfn main() {}\n```'))
    const wrapper = el.querySelector('.code-block-wrapper') as HTMLElement
    expect(wrapper).toBeTruthy()
    expect(wrapper.dataset.lang).toBe('rust')
    const langSpan = wrapper.querySelector('.code-lang')
    expect(langSpan?.textContent).toBe('rust')
    const code = wrapper.querySelector('code')
    expect(code?.className).toContain('hljs')
    expect(code?.className).toContain('language-rust')
  })

  it('renders blockquote', () => {
    const el = container(renderMarkdown('> quoted text'))
    const bq = el.querySelector('blockquote')
    expect(bq).toBeTruthy()
    expect(bq!.textContent).toContain('quoted text')
  })

  it('raw HTML with XSS event handlers renders inert (escaped text, no live element)', () => {
    // html:false: the tag surfaces as escaped text — no live element, no attribute
    const div = document.createElement('div')
    div.innerHTML = renderMarkdown('<img src=x onerror=alert(1)>')
    expect(div.querySelectorAll('img').length).toBe(0)
    expect(div.querySelector('[onerror]')).toBeNull()
  })

  it('empty input yields empty/whitespace-only result', () => {
    const out = renderMarkdown('')
    expect(out.trim()).toBe('')
  })

  it('long input completes without truncation', () => {
    const long = 'word '.repeat(10000)
    const out = renderMarkdown(long)
    expect(out.length).toBeGreaterThan(1000)
  })
})

describe('external link rendering', () => {
  it('adds target=_blank and rel=noopener noreferrer to https links, href untouched', () => {
    const el = container(renderMarkdown('[site](https://example.com/x?a=1#f)'))
    const a = el.querySelector('a')
    expect(a?.getAttribute('href')).toBe('https://example.com/x?a=1#f')
    expect(a?.getAttribute('target')).toBe('_blank')
    expect(a?.getAttribute('rel')).toBe('noopener noreferrer')
  })

  it('adds target/rel to http links too', () => {
    const el = container(renderMarkdown('[site](http://example.com)'))
    const a = el.querySelector('a')
    expect(a?.getAttribute('href')).toBe('http://example.com')
    expect(a?.getAttribute('target')).toBe('_blank')
    expect(a?.getAttribute('rel')).toBe('noopener noreferrer')
  })

  it('linkified bare URLs get target/rel (linkify path uses the same rule)', () => {
    const el = container(renderMarkdown('see https://example.com/docs now'))
    const a = el.querySelector('a')
    expect(a?.getAttribute('href')).toBe('https://example.com/docs')
    expect(a?.getAttribute('target')).toBe('_blank')
    expect(a?.getAttribute('rel')).toBe('noopener noreferrer')
  })

  it('leaves fragment anchors untouched', () => {
    const el = container(renderMarkdown('[jump](#section)'))
    const a = el.querySelector('a')
    expect(a?.getAttribute('href')).toBe('#section')
    expect(a?.getAttribute('target')).toBeNull()
    expect(a?.getAttribute('rel')).toBeNull()
  })

  it('does not flag hrefs that merely contain http(s) — the scheme must lead', () => {
    const el = container(renderMarkdown('[x](see-http://a)'))
    const a = el.querySelector('a')
    expect(a?.getAttribute('target')).toBeNull()
    expect(a?.getAttribute('rel')).toBeNull()
  })

  it('matches uppercase schemes (detection is case-insensitive)', () => {
    const el = container(renderMarkdown('[site](HTTPS://EXAMPLE.COM)'))
    const a = el.querySelector('a')
    expect(a?.getAttribute('target')).toBe('_blank')
    expect(a?.getAttribute('rel')).toBe('noopener noreferrer')
  })

  it('leaves non-http schemes untouched (artifact://, mailto:)', () => {
    // artifact:// href equality is not asserted: DOMPurify's default URI
    // allowlist drops unknown-protocol hrefs entirely (pre-existing policy,
    // unrelated to this rule). The contract here is only "no target/rel".
    const el = container(renderMarkdown('[file](artifact://out.txt) and [mail](mailto:a@b.c)'))
    const links = el.querySelectorAll('a')
    expect(links.length).toBe(2)
    expect(links[0].getAttribute('href')).toBeNull()
    expect(links[0].getAttribute('target')).toBeNull()
    expect(links[0].getAttribute('rel')).toBeNull()
    expect(links[1].getAttribute('href')).toBe('mailto:a@b.c')
    expect(links[1].getAttribute('target')).toBeNull()
    expect(links[1].getAttribute('rel')).toBeNull()
  })

  it('keeps default inner rendering of external links (emphasis inside the anchor)', () => {
    const el = container(renderMarkdown('[**bold label**](https://example.com)'))
    const a = el.querySelector('a')
    expect(a?.getAttribute('target')).toBe('_blank')
    expect(a?.querySelector('strong')?.textContent).toBe('bold label')
  })

  it('no-highlight variant applies the same external-link rule', () => {
    const el = container(renderMarkdownNoHighlight('[site](https://example.com)'))
    const a = el.querySelector('a')
    expect(a?.getAttribute('target')).toBe('_blank')
    expect(a?.getAttribute('rel')).toBe('noopener noreferrer')
  })
})

describe('KaTeX math rendering', () => {
  it('renders inline $...$ as a single katex span with native MathML glyphs', () => {
    const el = container(renderMarkdown('$a \\cdot b = \\sum a_i b_i$'))
    expect(el.querySelectorAll('.katex').length).toBe(1)
    const math = el.querySelector('.katex > math')
    expect(math?.textContent).toContain('∑')
    expect(math?.textContent).toContain('⋅')
    // output:'mathml' must stay font-free — katex-html would drag ~1MB of
    // webfonts back into the single-file build.
    expect(el.querySelector('.katex-html')).toBeNull()
  })

  it('renders $$...$$ as a block-level <math display="block">', () => {
    const el = container(renderMarkdown('$$\nx = y\n$$'))
    const math = el.querySelector('math')
    expect(math?.getAttribute('display')).toBe('block')
    expect(math?.textContent).toContain('x=y')
  })

  it('does not typeset currency amounts ($20,000 and $30,000)', () => {
    const el = container(renderMarkdown('cost $20,000 and $30,000 total'))
    expect(el.textContent).toContain('$20,000 and $30,000 total')
    expect(el.querySelectorAll('.katex').length).toBe(0)
  })

  it('leaves unclosed $x + y as literal text (streaming safety)', () => {
    const el = container(renderMarkdown('pending $x + y more'))
    expect(el.textContent).toContain('$x + y')
    expect(el.querySelectorAll('.katex').length).toBe(0)
  })

  it('sanitizer keeps the <math> accessibility subtree after render', () => {
    const out = renderMarkdown('$a + b$')
    expect(out).toContain('<math')
    expect(out).toContain('<mi>a</mi>')
    expect(out).toContain('<mo>+</mo>')
    const el = container(out)
    const math = el.querySelector('math')
    expect(math?.namespaceURI).toBe('http://www.w3.org/1998/Math/MathML')
  })

  it('renderMarkdownNoHighlight typesets math through the plain instance', () => {
    const el = container(renderMarkdownNoHighlight('$a \\cdot b$'))
    expect(el.querySelectorAll('.katex').length).toBe(1)
    expect(el.querySelector('.katex > math')?.textContent).toContain('⋅')
  })

  it('renders invalid TeX as katex-error instead of throwing', () => {
    let out = ''
    expect(() => { out = renderMarkdown('$\\frac{$') }).not.toThrow()
    const err = container(out).querySelector('.katex-error')
    expect(err).toBeTruthy()
    expect(err?.getAttribute('title')).toContain('ParseError')
  })

  it('sanitizer drops annotation TeX source, keeping MathML element text', () => {
    const out = renderMarkdown('$x+y$')
    const math = container(out).querySelector('math')
    expect(math).toBeTruthy()
    // Hoisted annotation residue would be a bare text child of <math>;
    // legit reading text lives inside <mi>/<mo>/<mn> elements.
    const stray = Array.from(math!.childNodes).filter(
      (n) => n.nodeType === 3 && (n.textContent ?? '').trim() !== ''
    )
    expect(stray).toHaveLength(0)
    expect(math!.querySelector('mi')?.textContent).toBe('x')
    expect(math!.querySelector('mo')?.textContent).toBe('+')
  })
})

describe('Markdown CSS rules', () => {
  it('has .md-body table border-collapse rule', () => {
    expect(css).toContain('.md-body table')
    expect(css).toContain('border-collapse')
  })

  it('has .md-body ul list-style-type disc', () => {
    expect(css).toContain('.md-body ul')
    expect(css).toContain('list-style-type: disc')
  })

  it('has .md-body ol list-style-type decimal', () => {
    expect(css).toContain('.md-body ol')
    expect(css).toContain('list-style-type: decimal')
  })

  it('has .md-body inline code style (:not(pre) > code)', () => {
    expect(css).toContain(':not(pre) > code')
  })

  it('has .md-body blockquote border-left', () => {
    expect(css).toContain('.md-body blockquote')
    expect(css).toContain('border-left')
  })

  it('has .md-body pre overflow-x auto', () => {
    expect(css).toContain('.md-body pre')
    expect(css).toContain('overflow-x: auto')
    expect(css).toContain('max-width: 100%')
  })

  it('has .md-body td white-space nowrap for horizontal scroll', () => {
    expect(css).toContain('white-space: nowrap')
  })

  it('table does not have width 100% (should shrink to content)', () => {
    const tableIdx = css.indexOf('.md-body table')
    expect(tableIdx).toBeGreaterThanOrEqual(0)
    const tableRule = css.slice(tableIdx, tableIdx + 200)
    expect(tableRule).not.toContain('width: 100%')
  })

  it('heading ladder styles h4 (and h5/h6) beside h1-h3 (L20)', () => {
    expect(css).toContain('.md-body h1, .md-body h2, .md-body h3, .md-body h4, .md-body h5, .md-body h6')
    expect(css).toContain('.md-body h4 { font-size: 1em; }')
  })

  it('caps .md-body img so oversized screenshots cannot burst bubbles (L20)', () => {
    const imgIdx = css.indexOf('.md-body img')
    expect(imgIdx).toBeGreaterThanOrEqual(0)
    const imgRule = css.slice(imgIdx, imgIdx + 120)
    expect(imgRule).toContain('max-width: 100%')
    expect(imgRule).toContain('height: auto')
  })
})

describe('CJK emphasis (CommonMark #650)', () => {
  it('renders bold wrapping a quoted phrase followed by an em dash', () => {
    const out = renderMarkdown('还是**"继续等这个档位，还是切到便宜档位"的路由信号**——服务端说 5 分钟后再来')
    expect(out).toContain('<strong>"继续等这个档位，还是切到便宜档位"的路由信号</strong>')
    expect(out).not.toContain('**')
  })
  it('renders bold closing quote followed by a space', () => {
    const out = renderMarkdown('还是**"路由信号"** 后面空格')
    expect(out).toContain('<strong>"路由信号"</strong>')
    expect(out).not.toContain('**')
  })
  it('renders bold closing quote followed by CJK text', () => {
    const out = renderMarkdown('**"引用"**尾巴汉字')
    expect(out).toContain('<strong>"引用"</strong>')
  })
  it('leaves genuinely unclosed emphasis raw', () => {
    const out = renderMarkdown('not ** closed')
    expect(out).not.toContain('<strong>')
  })
  it('does not touch emphasis inside code spans', () => {
    const out = renderMarkdown('`**"不渲染"**` in code')
    expect(out).toContain('<code>**"不渲染"**</code>')
  })
  it('keeps plain CJK and ASCII emphasis unchanged', () => {
    expect(renderMarkdown('中文**粗体**中文')).toContain('<strong>粗体</strong>')
    expect(renderMarkdown('a **b** c')).toContain('<strong>b</strong>')
  })
  it('no-highlight variant honors CJK emphasis too', () => {
    const out = renderMarkdownNoHighlight('还是**"路由信号"**——尾巴')
    expect(out).toContain('<strong>"路由信号"</strong>')
  })
})
