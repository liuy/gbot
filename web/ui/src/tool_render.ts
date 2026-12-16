import hljs from 'highlight.js'
import DOMPurify from 'dompurify'
import { stripAnsi } from './utils'
import { renderMarkdown, renderMarkdownNoHighlight } from './markdown'

// Diff vs markdown is routed by tool NAME (Write/Edit only) and never sniffed
// from the body: Repl/Bash emit "N +expr" lines that the old shape heuristic
// shredded into diff rows, mangling identifiers mid-token (user-visible).
export function renderToolOutput(output: string, skipHighlight = false, toolName = ''): string {
  if (!output) return ''
  const clean = stripAnsi(output)
  if (toolName === 'Write' || toolName === 'Edit') {
    return renderDiff(clean, skipHighlight)
  }
  return skipHighlight ? renderMarkdownNoHighlight(clean) : renderMarkdown(clean)
}

function renderDiff(output: string, skipHighlight = false): string {
  // Row-level +/- classifier for COLORING only — routing to the diff renderer
  // already happened by tool name, so this cannot resurrect shape sniffing.
  const ROW_RE = /^\s*\d+\s([+-])/
  const lines = output.split('\n')
  const html = lines.map((line) => {
    const m = line.match(ROW_RE)
    const cls = m
      ? m[1] === '+'
        ? 'diff-add text-green/90'
        : 'diff-del text-red/90'
      : 'text-t2'
    const content = skipHighlight ? escapeHtml(line) : highlightLine(line)
    // whitespace-pre (not pre-wrap/break-all): a long diff line scrolls the
    // block horizontally instead of shredding identifiers at every wrap.
    // w-max makes the row box track its content — a block-level row defaults
    // to 100% width, and the tint background would stop at that box while the
    // overflow text keeps painting bare past it (the scroll-right bare-text bug).
    return `<div class="${cls} whitespace-pre w-max font-mono text-[11px] leading-relaxed">${content}</div>`
  })
  // Wrap in a container so diff rows are grandchildren of .md-body, not direct
  // children — .md-body > * + * adds margin-top:0.4em between siblings, which
  // would gap diff lines apart. The wrapper absorbs that single margin and
  // carries the horizontal scroll (no .diff-block rule in index.css, so the
  // Tailwind class here is the single source of the overflow behavior).
  return `<div class="diff-block overflow-x-auto">${DOMPurify.sanitize(html.join(''), { USE_PROFILES: { html: true } })}</div>`
}

function highlightLine(line: string): string {
  try {
    return hljs.highlightAuto(line).value
  } catch {
    return escapeHtml(line)
  }
}

function escapeHtml(s: string): string {
  return s
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;')
}
