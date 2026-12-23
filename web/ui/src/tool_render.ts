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
    return `<div class="${cls} whitespace-pre font-mono text-[11px] leading-relaxed">${content}</div>`
  })
  // Wrap in a container so diff rows are grandchildren of .md-body, not direct
  // children — .md-body > * + * adds margin-top:0.4em between siblings, which
  // would gap diff lines apart. The wrapper absorbs that single margin and
  // carries the horizontal scroll. w-max on the CONTAINER (not the rows):
  // its width becomes the longest row's width, so every plain 100% row's tint
  // spans the full scroll width — no scroll position can expose bare text,
  // and streaming width changes can't leave short rows stranded mid-scroll.
  return `<div class="diff-block overflow-x-auto w-max min-w-full">${DOMPurify.sanitize(html.join(''), { USE_PROFILES: { html: true } })}</div>`
}

function highlightLine(line: string): string {
  try {
    return hljs.highlightAuto(line).value
  } catch {
    return escapeHtml(line)
  }
}

// Exported for setToolSummary: the plain-text branch morphs the summary as
// HTML, so literal <>&'" in a summary must reach the DOM as text.
export function escapeHtml(s: string): string {
  return s
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;')
}
