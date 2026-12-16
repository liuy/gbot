import { describe, it, expect } from 'vitest'
import { renderToolOutput } from './tool_render'

// ── A. routing — diff by tool NAME, never by output shape ────────────

describe('renderToolOutput routing', () => {
  it('Write output with diff lines renders as a diff block', () => {
    const html = renderToolOutput(' 1 +foo', false, 'Write')
    expect(html).toContain('diff-block')
    expect(html).toContain('diff-add')
  })

  it('Edit output with diff lines renders as a diff block', () => {
    const html = renderToolOutput(' 2 -old\n 3 +new', false, 'Edit')
    expect(html).toContain('diff-block')
    expect(html).toContain('diff-del')
    expect(html).toContain('diff-add')
  })
  it('diff rows size to their content so the tint scrolls with the text', () => {
    // Rows are block-level and default to 100% width: overflow text from a
    // non-wrapping long line then paints past the tinted box, so scrolling
    // right shows bare un-highlighted text. The CONTAINER carries w-max
    // (its width = longest row), and rows stay plain 100% blocks — every
    // row's tint then spans the full scroll width, so no scroll position
    // ever exposes bare text or a clipped short row.
    const html = renderToolOutput(' 2 +' + 'x'.repeat(200), false, 'Edit')
    expect(html).toContain('diff-block overflow-x-auto w-max min-w-full')
    expect(html).toContain('whitespace-pre font-mono')
  })

  it('Repl output with diff-looking lines does NOT render as a diff block', () => {
    const html = renderToolOutput('10 +xxx', false, 'Repl')
    expect(html).not.toContain('diff-block')
    expect(html).not.toContain('diff-add')
    expect(html).toContain('xxx')
  })

  it('Bash output with diff-looking lines does NOT render as a diff block', () => {
    const html = renderToolOutput('10 +xxx', false, 'Bash')
    expect(html).not.toContain('diff-block')
    expect(html).toContain('xxx')
  })

  it('unknown/absent tool name routes to markdown', () => {
    const html = renderToolOutput(' 1 +foo')
    expect(html).not.toContain('diff-block')
    expect(html).toContain('foo')
  })
})

// ── B. renderToolOutput — full pipeline ───────────────────────────────

describe('renderToolOutput', () => {
  it('returns empty string for empty input', () => {
    expect(renderToolOutput('')).toBe('')
  })

  it('strips ANSI codes from Write diff before rendering', () => {
    const ansiDiff = '\x1b[1m 5 -const x\x1b[0m'
    const html = renderToolOutput(ansiDiff, false, 'Write')
    expect(html).not.toContain('\x1b[')
    expect(html).toContain('diff-del')
  })

  it('renders plain text via markdown', () => {
    const html = renderToolOutput('hello world')
    expect(html).toContain('hello world')
  })

  it('renders web tool markdown with headings and code blocks', () => {
    const webOutput = `## Sources
3 sources
\`\`\`js
const x = 1;
\`\`\`
- [Link](https://example.com)`

    const html = renderToolOutput(webOutput)
    expect(html).toContain('<h2>')
    expect(html).toContain('<code')
    expect(html).toContain('<li>')
  })

  it('renders Bash output as-is', () => {
    const bashOutput = 'file1.txt\nfile2.txt\n3 directories'
    const html = renderToolOutput(bashOutput)
    expect(html).toContain('file1.txt')
    expect(html).toContain('file2.txt')
  })

  it('sanitizes XSS in output', () => {
    const xss = '<script>alert(1)</script>'
    const html = renderToolOutput(xss)
    expect(html).not.toContain('<script>')
  })
})

// ── C. renderDiff — line-level rendering (routed via Write/Edit) ─────

describe('renderDiff output', () => {
  it('applies green background to added lines', () => {
    const html = renderToolOutput(' 5 +const x = 1;', false, 'Write')
    expect(html).toContain('diff-add')
  })

  it('applies red background to removed lines', () => {
    const html = renderToolOutput(' 5 -const x = 1;', false, 'Edit')
    expect(html).toContain('diff-del')
  })

  it('uses text-t2 for context lines (no background)', () => {
    // Context lines only appear in diff when mixed with +/- lines.
    // A standalone context line without +/- is not a diff → goes to markdown.
    const diff = ` 3  import hljs
 5 -old line`
    const html = renderToolOutput(diff, false, 'Edit')
    expect(html).toContain('text-t2')
    expect(html).toContain('diff-del')
  })

  it('classifies mixed diff lines correctly', () => {
    const diff = `Added 1 line, removed 1 line
 3  import hljs
 4  import DOMPurify
 5 -const OLD = 1
 5 +const NEW = 2`
    const html = renderToolOutput(diff, false, 'Write')
    // hljs wraps text in <span> tags, so check for raw text presence via regex
    expect(html).toMatch(/Added/)
    expect(html).toMatch(/removed/)
    // context lines → text-t2 (hljs wraps keywords in <span>)
    expect(html).toMatch(/import/)
    expect(html).toMatch(/DOMPurify/)
    // added line → green
    expect(html).toContain('diff-add')
    // removed line → red
    expect(html).toContain('diff-del')
  })

  it('rows keep whitespace-pre (no break-all shredding) and the block scrolls horizontally', () => {
    const html = renderToolOutput(' 5 -const aVeryLongIdentifierName = computeSomething(x, y);', false, 'Write')
    // Negative lookahead: whitespace-pre-wrap would still match bare
    // 'whitespace-pre', so pin the exact class token.
    expect(html).toMatch(/whitespace-pre(?![\w-])/)
    expect(html).not.toContain('break-all')
    expect(html).not.toContain('whitespace-pre-wrap')
    expect(html).toContain('diff-block overflow-x-auto')
  })
})

// ── D. Call chain integration ─────────────────────────────────────────

describe('renderToolOutput integration', () => {
  it('web markdown renders headings into DOM-ready HTML', () => {
    const webOutput = `## Sources
- [1] Title
  https://example.com`
    const html = renderToolOutput(webOutput)
    // Should produce DOM-ready HTML with proper markdown elements
    expect(html).toContain('<h2')
    expect(html).toContain('<li>')
    expect(html).toContain('https://example.com')
  })

  it('diff renders with line-level background classes', () => {
    const diff = ` 3  import hljs
 5 -old line
 5 +new line`
    const html = renderToolOutput(diff, false, 'Edit')
    // Each line in its own div with correct class
    expect(html).toContain('diff-del')
    expect(html).toContain('diff-add')
    expect(html).toContain('text-t2')
    // Lines are in separate divs (3 content divs + 1 diff-block wrapper)
    const divCount = (html.match(/<div /g) || []).length
    expect(divCount).toBe(4)
  })
})
