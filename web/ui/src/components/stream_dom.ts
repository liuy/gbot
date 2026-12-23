// Pure DOM mutation module for the streaming container. ChatInterface owns
// all writes here during streaming; React never touches the container's
// children until query_end swaps StreamingMessage out for MessageComponent.
//
// Every append function takes an optional `before` anchor so ChatInterface
// can pin the progress bar to the bottom of the streaming container by
// passing `progressHandles.current?.root ?? null` as the anchor.

import { formatDurationNs, formatTokenCount, summarize } from '../utils'
import { renderToolOutput, escapeHtml } from '../tool_render'
import { renderMarkdown } from '../markdown'
import { morphHtml } from '../morph'
import { t } from '../i18n'
import hljs from 'highlight.js'
import {
  toolHeaderBtn,
  toolPrefix,
  toolHeaderContent,
  runningDot,
  chevron,
  thinkingGlyph,
  thinkingLabel,
  textBlock,
  userEchoBlock,
  userTextSpan,
  queuedEchoBlock,
  queuedTextSpan,
  thinkingText,
  toolName,
  toolSummary,
  toolDuration,
  toolBody,
  toolChildren,
  toolBrief,
  toolBriefBar,
  toolBriefQuote,
  groupSummary,
  groupDuration,
  groupToolsContainer,
  progressBar,
} from '../styles/recipes'
import { createElement, createNode } from '../dom'
import { writeSweepChars, startStatusSweep, stopStatusSweep } from './status_sweep'

export function createUserTextSpan(text: string): HTMLSpanElement {
  const span = createNode('span', { className: userTextSpan(), text })
  // data-block-kind: long-press share resolves the block under the finger
  // (chat.ts getSource). Committed user messages append this span directly
  // to the content area with no wrapper, so the span itself is the block
  // element there.
  span.dataset.blockKind = 'user'
  return span
}

// Queued-message echo: same structure as the user echo, muted gray. The text is
// the ALREADY-unwrapped original (unwrapQueuedReminder ran upstream).
export function createQueuedMessageTextSpan(text: string): HTMLSpanElement {
  const span = createNode('span', { className: queuedTextSpan(), text })
  span.dataset.blockKind = 'user'
  return span
}

interface ToolHeaderHandles {
  header: HTMLSpanElement
  dot: HTMLSpanElement
  chevron: HTMLSpanElement
  content: HTMLSpanElement
}

function createToolHeader(): ToolHeaderHandles {
  // No data-tool-header here: this factory also builds tool-GROUP headers
  // (createGroupContainer); the stamp distinguishes per-tool headers.
  // appendToolBlock stamps its own header after this call.
  const header = createNode('span', {
    className: toolHeaderBtn(),
    attrs: { role: 'button' },
    props: { tabIndex: 0 },
  })

  const prefix = createElement('span', toolPrefix())

  // The dot is a color-only state signal (white heartbeat = running, green
  // = done, red = error): role=img + aria-label gives screen readers the
  // text the color encodes (L21). finishTool rewrites the label on settle.
  const dot = createElement('span', runningDot({ color: 'white' }))
  dot.setAttribute('role', 'img')
  dot.setAttribute('aria-label', t('taskRunning'))
  dot.textContent = '●'
  prefix.appendChild(dot)

  const chevronEl = createElement('span')
  chevronEl.innerHTML = `<svg class="${chevron({ expanded: false })}" width="12" height="12" viewBox="0 0 12 12" fill="none" stroke="currentColor" stroke-width="1.5"><path d="M4.5 3L7.5 6L4.5 9"/></svg>`
  prefix.appendChild(chevronEl)
  header.appendChild(prefix)

  const content = createElement('span', toolHeaderContent())
  header.appendChild(content)

  return { header, dot, chevron: chevronEl, content }
}

export interface ToolDomHandles {
  root: HTMLDivElement
  header: HTMLSpanElement
  dot: HTMLSpanElement
  nameEl: HTMLSpanElement
  summaryEl: HTMLSpanElement
  durEl: HTMLSpanElement
  body: HTMLDivElement
  // Agent brief fold bar + quote (orchestrator prompt); null until
  // appendToolBrief first runs — most tool blocks never carry one.
  briefEl: HTMLDivElement | null
  childrenContainer: HTMLDivElement
  // Any manual fold (header/body click) marks user intent — the finish-time
  // settle fold must never override it afterwards.
  userTouched: boolean
  // Latest output while the body is folded (render-on-visible): rendered
  // exactly once when the body next becomes visible, then null.
  pendingOutput: string | null
  pendingSkipHighlight: boolean
  // Tool-output routing input (Write/Edit → diff, everything else →
  // markdown). Kept in lockstep with root.dataset.toolName by setToolName.
  toolName: string
}

export interface ProgressDomHandles {
  root: HTMLDivElement
  elapsedEl: HTMLSpanElement
  inEl: HTMLSpanElement
  outEl: HTMLSpanElement
  rateEl: HTMLSpanElement
  toolCountEl: HTMLSpanElement
  cacheEl: HTMLSpanElement
  thinkingEl: HTMLSpanElement
  tokensSuffix: HTMLSpanElement
}

function insertBefore(parent: HTMLElement, child: Node, before: Node | null) {
  if (before) parent.insertBefore(child, before)
  else parent.appendChild(child)
}

// Group-transparent nodes: thinking wraps AND empty text blocks (whitespace
// lead-in deltas defer their sink, but any source may still leave an
// invisible empty div) never break tool grouping — the walk skips them and
// group creation absorbs them so group children stay contiguous.
function isGroupTransparent(el: HTMLElement): boolean {
  if (el.dataset.thinking) return true
  return el.dataset.blockKind === 'text' && el.textContent.trim() === ''
}

// Walk backward through siblings, skipping group-transparent nodes (thinking
// wraps, empty text blocks). Matches renderGrouped in MessageComponent where
// thinking does NOT break a group of consecutive collapsible tools.
function findPrevToolSibling(before: Node | null, parent: HTMLElement): HTMLElement | null {
  let el: HTMLElement | null = before
    ? ((before as HTMLElement).previousElementSibling as HTMLElement | null)
    : (parent.lastElementChild as HTMLElement | null)
  while (el && isGroupTransparent(el)) {
    el = el.previousElementSibling as HTMLElement | null
  }
  return el
}

// Collects consecutive group-transparent siblings immediately preceding `el`,
// walking backward. Returns oldest-first (document order) so callers can
// appendChild in array order to reproduce the visual sequence inside a group.
// Read-only; does not detach nodes.
function collectLeadingTransparent(el: HTMLElement | null): HTMLElement[] {
  if (!el) return []
  const out: HTMLElement[] = []
  let node = el.previousElementSibling as HTMLElement | null
  while (node && isGroupTransparent(node)) {
    out.push(node)
    node = node.previousElementSibling as HTMLElement | null
  }
  return out.reverse()
}

// Collects consecutive group-transparent siblings immediately following `el`,
// walking forward. Returns oldest-first (document order). Used to absorb
// inter-tool thinking that sits between a group and the next tool.
// The progress bar (when present) is not transparent, so it terminates the
// walk naturally.
function collectTrailingTransparent(el: HTMLElement | null): HTMLElement[] {
  if (!el) return []
  const out: HTMLElement[] = []
  let node = el.nextElementSibling as HTMLElement | null
  while (node && isGroupTransparent(node)) {
    out.push(node)
    node = node.nextElementSibling as HTMLElement | null
  }
  return out
}

export function appendTextBlock(parent: HTMLElement, before?: Node | null): HTMLDivElement {
  const div = createElement('div', textBlock())
  div.dataset.blockKind = 'text'
  insertBefore(parent, div, before ?? null)
  return div
}

export function appendUserBlock(parent: HTMLElement, text: string, before?: Node | null): HTMLDivElement {
  // Streaming echo visual (small italic indented) lives on the div; the wrap
  // classes (whitespace-pre-wrap break-words) live on the inner span via
  // createUserTextSpan so all user-text paths share the same source of truth.
  const div = createElement('div', userEchoBlock())
  div.dataset.blockKind = 'user'
  div.appendChild(createUserTextSpan(text))
  insertBefore(parent, div, before ?? null)
  return div
}

// Streaming queued message echo — user echo shape, gray. All 'user' stream
// blocks are queued messages (persist-in-final-form era); the text is the
// already-unwrapped original.
export function appendQueuedMessageBlock(parent: HTMLElement, text: string, before?: Node | null): HTMLDivElement {
  const div = createElement('div', queuedEchoBlock())
  div.dataset.blockKind = 'user'
  div.appendChild(createQueuedMessageTextSpan(text))
  insertBefore(parent, div, before ?? null)
  return div
}

export function appendThinkingBlock(
  parent: HTMLElement,
  startedAt: number,
  before?: Node | null,
): { p: HTMLParagraphElement; labelEl: HTMLSpanElement } {
  const wrap = createElement('div')
  // data-thinking serves the grouping walkers (findPrevToolSibling etc.).
  wrap.dataset.thinking = '1'

  const header = createNode('span', {
    className: toolHeaderBtn(),
    attrs: { role: 'button' },
    props: { tabIndex: 0 },
  })

  const prefix = createElement('span', toolPrefix())

  const glyph = createElement('span', thinkingGlyph())
  glyph.textContent = '✦'
  prefix.appendChild(glyph)

  const chevronEl = createElement('span')
  chevronEl.innerHTML = `<svg class="${chevron({ expanded: true })}" width="12" height="12" viewBox="0 0 12 12" fill="none" stroke="currentColor" stroke-width="1.5"><path d="M4.5 3L7.5 6L4.5 9"/></svg>`
  prefix.appendChild(chevronEl)
  header.appendChild(prefix)

  const labelEl = createElement('span', thinkingLabel())
  labelEl.textContent = t('thinking')(formatDurationNs(0))
  header.appendChild(labelEl)

  wrap.appendChild(header)

  // <p> always mounted (CSS hidden when collapsed) so the sink stays live
  // for streaming writes even when collapsed.
  const p = createElement('p', thinkingText())
  wrap.appendChild(p)

  insertBefore(parent, wrap, before ?? null)

  // Auto-expand on creation (matches Thinking.tsx active → expanded).
  const toggleThinking = () => {
    // Render-on-visible: a stashed block pays its markdown render at the first expand; later expands unhide only.
    if (p.classList.contains('hidden')) renderThinkingIfStashed(p)
    const collapsed = p.classList.toggle('hidden')
    const svg = chevronEl.querySelector('svg')
    if (svg) svg.setAttribute('class', chevron({ expanded: !collapsed }))
  }
  header.addEventListener('click', toggleThinking)
  p.addEventListener('click', toggleThinking)

  return { p, labelEl }
}

// Detaching the tail (writeThinkingText) and finding it (appendThinkingTail)
// share this selector literal: the two must match character-for-character —
// changing one without the other silently cuts the tail at the wrong spot.
const THINKING_TAIL_SELECTOR = ':scope > span.whitespace-pre-wrap[data-think-tail]'

// Render-on-visible stash for finished thinking (tool pendingOutput parity); WeakMap, not dataset — 16KB strings do not belong in DOM attributes.
const stashedThinking = new WeakMap<HTMLParagraphElement, string>()

export function stashThinkingText(p: HTMLParagraphElement, text: string): void {
  stashedThinking.set(p, text)
}

// First-expand flush: renders the stashed text through the standard write path, single-shot (false when nothing ran).
export function renderThinkingIfStashed(p: HTMLParagraphElement): boolean {
  const text = stashedThinking.get(p)
  if (text === undefined) return false
  stashedThinking.delete(p)
  writeThinkingText(p, text)
  return true
}

export function writeThinkingText(p: HTMLParagraphElement, text: string): void {
  // A direct write supersedes any stash: retired even on the same-length skip so a later expand never renders a stale snapshot.
  stashedThinking.delete(p)
  // Same-length skip: within-threshold thinking_end must not re-render
  // (today's end is render-free), and a sweep right after a hydration flush
  // must not double-render what flush just wrote. A skip can never leave a
  // tail behind: freezing only happens while text.length > thinkLen.
  if (p.dataset.thinkLen === String(text.length)) return
  p.querySelector(THINKING_TAIL_SELECTOR)?.remove()
  const html = renderMarkdown(text)
  p.dataset.thinkLen = String(text.length)
  // Every frame goes through morphHtml: stock idiomorph nests the rendered
  // root inside the empty first-frame target — the same shape the innerHTML
  // write produced — so writeThinkingStream's freeze gate (children > 0)
  // still engages from the second delta on.
  morphHtml(p, html)
}

// Long-thinking freeze threshold: rendering the full accumulated text on
// every delta (renderMarkdown+morph) costs linearly more as the buffer
// grows (65KB ≈ 300-450ms per delta), making the whole stream O(n²). Below
// the limit streaming keeps today's markdown behavior; past it the rendered
// tree freezes and new content appends as plain text, finalized by one full
// render at thinking_end.
export const THINKING_RENDER_LIMIT = 16384

// Streaming write: the threshold branch lives here; finalize paths call
// writeThinkingText directly.
export function writeThinkingStream(p: HTMLParagraphElement, text: string): void {
  if (text.length > THINKING_RENDER_LIMIT && p.children.length > 0) {
    appendThinkingTail(p, text)
    return
  }
  writeThinkingText(p, text)
}

// The tail span carries pre-wrap on itself: white-space is inherited, so a
// container-level class would change how the already-rendered prefix's p/li
// wrap after finalize. The freeze boundary is the last fully rendered length
// (thinkLen), not the threshold — a half-rendered text is never shown.
function appendThinkingTail(p: HTMLParagraphElement, text: string): void {
  let tail = p.querySelector(THINKING_TAIL_SELECTOR) as HTMLSpanElement | null
  if (!tail) {
    tail = createElement('span', 'whitespace-pre-wrap')
    tail.dataset.thinkTail = p.dataset.thinkLen ?? '0'
    p.appendChild(tail)
  }
  // Deliberately NOT morphHtml: this is the freeze spill valve — escape or
  // DOMParser per delta on a 16-24KB slice blows the frozen frame budget
  // (thinking_stream #8 pins < 16ms). textContent is the cheap write here.
  tail.textContent = text.slice(Number(tail.dataset.thinkTail))
}

export function refreshThinkingLabel(labelEl: HTMLSpanElement, startedAt: number): void {
  const seconds = (Date.now() - startedAt) / 1000
  labelEl.textContent = t('thinking')(formatDurationNs(seconds * 1e9))
}

export function finishThinking(
  p: HTMLParagraphElement,
  labelEl: HTMLSpanElement,
  durationNs: number,
): void {
  labelEl.textContent = t('thoughtFor')(formatDurationNs(durationNs))
  // Only the glyph carries the heartbeat in a thinking block; the dot is
  // a separate concern handled by finishTool.
  const glyph = labelEl.parentElement?.querySelector('.heartbeat')
  if (glyph) glyph.classList.remove('heartbeat')
  // Auto-collapse on finish (matches Thinking.tsx active→inactive → setExpanded(false)).
  p.classList.add('hidden')
  // Sync chevron: collapsed = no rotation, expanded = rotate-90.
  const chevronNode = labelEl.parentElement?.querySelector('svg')
  if (chevronNode) chevronNode.setAttribute('class', chevron({ expanded: false }))
}

function createGroupContainer(): HTMLElement {
  const group = createElement('div')
  group.dataset.toolGroup = '1'

  const { header, dot, chevron: chevronEl, content } = createToolHeader()
  header.dataset.groupHeader = '1'
  dot.dataset.groupDot = '1'
  chevronEl.dataset.groupChevron = '1'

  const summary = createElement('span', groupSummary())
  summary.dataset.groupSummary = '1'
  content.appendChild(summary)

  const duration = createElement('span', groupDuration())
  duration.dataset.groupDuration = '1'
  content.appendChild(duration)

  group.appendChild(header)

  const toolsContainer = createElement('div', groupToolsContainer())
  toolsContainer.dataset.groupTools = '1'
  group.appendChild(toolsContainer)

  header.addEventListener('click', () => {
    const visible = !toolsContainer.classList.contains('hidden')
    toolsContainer.classList.toggle('hidden', visible)
    const svg = chevronEl.querySelector('svg')
    if (svg) svg.setAttribute('class', chevron({ expanded: !visible }))
  })

  return group
}

// Requires group created by createGroupContainer() (needs [data-group-tools]).
function updateGroupSummary(group: HTMLElement): void {
  const toolsContainer = group.querySelector('[data-group-tools]')
  if (!toolsContainer) return
  const tools = toolsContainer.querySelectorAll('[data-tool-root]')
  const summary = group.querySelector('[data-group-summary]')
  const durationEl = group.querySelector('[data-group-duration]') as HTMLElement
  const dot = group.querySelector('[data-group-dot]') as HTMLElement
  if (!summary) return

  const names = Array.from(tools).map(t => {
    return (t as HTMLElement).dataset.toolName || ''
  })
  summary.textContent = summarize(names)

  // Dot: white+heartbeat if any tool still running, green when all done
  const runningTools = toolsContainer.querySelectorAll('[data-tool-root] .heartbeat').length
  if (dot) {
    if (runningTools > 0) {
      dot.classList.add('text-white', 'heartbeat')
      dot.classList.remove('text-green')
      dot.setAttribute('aria-label', t('taskRunning'))
    } else {
      dot.classList.remove('text-white', 'heartbeat')
      dot.classList.add('text-green')
      dot.setAttribute('aria-label', t('statusDone'))
    }
  }

  // Duration: only when all done and timing available
  if (durationEl) {
    if (runningTools === 0) {
      const totalNs = Array.from(tools).reduce((sum, t) => {
        return sum + (parseInt((t as HTMLElement).dataset.toolTimingNs || '0', 10) || 0)
      }, 0)
      durationEl.textContent = totalNs > 0 ? ` ${formatDurationNs(totalNs)}` : ''
    } else {
      durationEl.textContent = ''
    }
  }
}

export function appendToolBlock(parent: HTMLElement, name: string, before?: Node | null, collapsible = false): ToolDomHandles {
  const root = createElement('div')
  root.dataset.toolRoot = '1'
  root.dataset.toolName = name
  root.dataset.blockKind = 'tool'
  if (collapsible) root.dataset.collapsible = '1'

  const { header, dot, content } = createToolHeader()
  // Stamp AFTER the factory: group headers come out of the same factory and
  // stay unstamped — tests and walkers use [data-tool-header] as the
  // per-tool header anchor.
  header.dataset.toolHeader = '1'

  const nameEl = createElement('span', toolName())
  nameEl.textContent = name
  content.appendChild(nameEl)

  const summaryEl = createElement('span', toolSummary())
  content.appendChild(summaryEl)

  const durEl = createElement('span', toolDuration({ state: 'running' }))
  durEl.textContent = ' 0s'
  content.appendChild(durEl)

  root.appendChild(header)

  const body = createElement('div', toolBody())
  root.appendChild(body)

  const childrenContainer = createElement('div', toolChildren())
  childrenContainer.dataset.toolChildren = '1'
  root.appendChild(childrenContainer)

  // Collapsible tool grouping: if previous sibling is a group, append.
  // If previous sibling is also a standalone collapsible tool, create group.
  const handles: ToolDomHandles = {
    root,
    header,
    dot,
    nameEl,
    summaryEl,
    durEl,
    body,
    briefEl: null,
    childrenContainer,
    userTouched: false,
    pendingOutput: null,
    pendingSkipHighlight: false,
    toolName: name,
  }
  if (collapsible) {
    const sibling = findPrevToolSibling(before ?? null, parent)
    if (sibling?.dataset.toolGroup) {
      const toolsContainer = sibling.querySelector('[data-group-tools]') as HTMLElement
      // Absorb group-transparent nodes (thinking, empty text) sitting between
      // the group and the new tool. Must run before appendChild(root) so they
      // land above the new tool.
      if (toolsContainer) {
        for (const th of collectTrailingTransparent(sibling as HTMLElement)) {
          toolsContainer.appendChild(th)
        }
        toolsContainer.appendChild(root)
      } else {
        sibling.appendChild(root)
      }
      updateGroupSummary(sibling as HTMLElement)
      header.addEventListener('click', () => toggleToolExpanded(handles))
      body.addEventListener('click', () => toggleToolExpanded(handles))
      return handles
    }
    if (sibling?.dataset.collapsible === '1') {
      // Collect pre-group transparent nodes BEFORE replaceChild detaches
      // sibling; after detach, sibling.previousElementSibling would return
      // null.
      const preTransparent = collectLeadingTransparent(sibling)
      // Also collect inter-tool transparent nodes BEFORE replaceChild — the
      // nodes between sibling and the new tool; after detach, sibling's
      // nextElementSibling is null.
      const postTransparent = collectTrailingTransparent(sibling as HTMLElement)
      const group = createGroupContainer()
      parent.replaceChild(group, sibling)
      const toolsContainer = group.querySelector('[data-group-tools]') as HTMLElement
      for (const th of preTransparent) toolsContainer.appendChild(th)
      toolsContainer.appendChild(sibling)
      for (const th of postTransparent) toolsContainer.appendChild(th)
      toolsContainer.appendChild(root)
      updateGroupSummary(group)
      header.addEventListener('click', () => toggleToolExpanded(handles))
      body.addEventListener('click', () => toggleToolExpanded(handles))
      return handles
    }
  }

  insertBefore(parent, root, before ?? null)

  header.addEventListener('click', () => toggleToolExpanded(handles))
  body.addEventListener('click', () => toggleToolExpanded(handles))

  return handles
}

export function appendToolChildrenContainer(handles: ToolDomHandles): HTMLDivElement {
  return handles.childrenContainer
}

// Renders the Agent brief (orchestrator prompt) between header and body as a
// fold bar ("Prompt" + chevron) plus a quoted prompt body; clicking the bar
// toggles the quote with the same chevron-rotation idiom as the tool header.
// Idempotent — patchTool and repeated tool_run frames call this every delta —
// so an existing node is reused and the quote re-renders markdown only when
// the source prompt actually changed (a 16k-rune brief re-rendered per frame
// would burn the stream loop).
export function appendToolBrief(handles: ToolDomHandles, brief: string): void {
  if (handles.briefEl) {
    // quote was created by this function on first render and never removed.
    const quote = handles.briefEl.querySelector('[data-tool-brief-quote]') as HTMLElement
    if (quote.dataset.briefSrc !== brief) {
      // Stamp the guard only after the render succeeded: a throw from
      // renderMarkdown must leave the guard stale so the next frame retries.
      morphHtml(quote, renderMarkdown(brief))
      quote.dataset.briefSrc = brief
    }
    return
  }
  const el = createElement('div', toolBrief())
  el.dataset.toolBrief = '1'

  const bar = createElement('span', toolBriefBar())
  bar.dataset.toolBriefBar = '1'
  bar.setAttribute('role', 'button')
  bar.tabIndex = 0
  const chevronEl = createElement('span')
  chevronEl.innerHTML = `<svg class="${chevron({ expanded: false })}" width="12" height="12" viewBox="0 0 12 12" fill="none" stroke="currentColor" stroke-width="1.5"><path d="M4.5 3L7.5 6L4.5 9"/></svg>`
  bar.appendChild(chevronEl)
  const label = createElement('span')
  label.textContent = 'Prompt'
  bar.appendChild(label)
  el.appendChild(bar)

  const quote = createElement('div', toolBriefQuote())
  quote.dataset.toolBriefQuote = '1'
  quote.dataset.briefSrc = brief
  morphHtml(quote, renderMarkdown(brief))
  el.appendChild(quote)

  bar.addEventListener('click', () => {
    const collapsed = quote.classList.toggle('hidden')
    const svg = chevronEl.querySelector('svg')
    if (svg) svg.setAttribute('class', chevron({ expanded: !collapsed }))
  })

  handles.root.insertBefore(el, handles.body)
  handles.briefEl = el
}

// Keeps the data attribute, the visible header, and the routing field in
// lockstep: walkers and tests select on [data-tool-name], readers see nameEl,
// setToolOutput routes by handles.toolName.
export function setToolName(handles: ToolDomHandles, name: string): void {
  handles.root.dataset.toolName = name
  handles.nameEl.textContent = name
  handles.toolName = name
}

export function setToolSummary(handles: ToolDomHandles, summary: string, toolName?: string): void {
  if (!summary) {
    morphHtml(handles.summaryEl, '')
    return
  }
  // The plain branch renders the summary as TEXT (textContent semantics), so
  // specials must be escaped before the morph — hljs branches are already HTML.
  if (toolName === 'Bash') {
    const highlighted = hljs.highlight(summary, { language: 'bash' }).value
    morphHtml(handles.summaryEl, ` (${highlighted})`)
  } else if (toolName === 'Repl') {
    const highlighted = hljs.highlight(summary, { language: 'javascript' }).value
    morphHtml(handles.summaryEl, ` (${highlighted})`)
  } else {
    morphHtml(handles.summaryEl, ` (${escapeHtml(summary)})`)
  }
}

export function setToolOutput(handles: ToolDomHandles, output: string, skipHighlight = false): void {
  if (handles.body.classList.contains('hidden')) {
    // Render-on-visible: a folded body skips markdown+morph entirely — the
    // payload is a replace window, so intermediate frames carry no
    // information; the latest string renders once on expand.
    handles.pendingOutput = output
    handles.pendingSkipHighlight = skipHighlight
    return
  }
  handles.pendingOutput = null
  // The name is read at render time, never frozen into the pending snapshot:
  // tool_start may render a bare/empty name before tool_run corrects it
  // (patchTool's setToolName), and the flush must route by the corrected name.
  const html = renderToolOutput(output, skipHighlight, handles.toolName)
  // First frame and re-frames both morph: on a fresh body morphHtml inserts
  // the rendered roots as children (the same DOM an innerHTML write would
  // produce), and re-frames patch the changed nodes instead of destroying
  // the subtree on every delta.
  morphHtml(handles.body, html)
}

export function refreshToolDuration(handles: ToolDomHandles, startedAt: number): void {
  const seconds = (Date.now() - startedAt) / 1000
  handles.durEl.textContent = ' ' + formatDurationNs(seconds * 1e9)
}

// Programmatic fold driver (first-delta expand, finish-time settle): unlike
// toggleToolExpanded it is not a user action — never marks userTouched — but
// like it, keeps the chevron synced with the body.
export function setToolBodyVisible(handles: ToolDomHandles, visible: boolean): void {
  handles.body.classList.toggle('hidden', !visible)
  handles.briefEl?.classList.toggle('hidden', !visible)
  const svg = handles.header.querySelector('svg')
  if (svg) svg.setAttribute('class', chevron({ expanded: visible }))
}

export function finishTool(
  handles: ToolDomHandles,
  opts: { isError: boolean; durationNs: number; output: string; skipHighlight?: boolean },
): void {
  const { isError, durationNs, output, skipHighlight } = opts
  handles.dot.classList.remove('heartbeat', 'text-white')
  handles.dot.classList.add(isError ? 'text-red' : 'text-green')
  handles.dot.setAttribute('aria-label', isError ? t('statusError') : t('statusDone'))
  handles.root.dataset.toolTimingNs = String(durationNs)
  const dur = formatDurationNs(durationNs)
  handles.durEl.textContent = ' ' + (isError ? `FAIL · ${dur}` : dur)
  handles.durEl.className = toolDuration({ state: isError ? 'error' : 'done' })
  if (output) {
    if (!handles.userTouched) {
      // Think-style settle: fold a body the system expanded on the first
      // delta. A user-touched fold (either direction) is intent — leave it.
      setToolBodyVisible(handles, false)
    }
    setToolOutput(handles, output, skipHighlight)
  }
  // If tool is inside a group, update group dot/summary/duration.
  const group = handles.root.closest('[data-tool-group]') as HTMLElement | null
  if (group) updateGroupSummary(group)
}

export function toggleToolExpanded(handles: ToolDomHandles): void {
  // Any manual fold marks intent — finishTool must respect it afterwards.
  handles.userTouched = true
  const collapsed = !handles.body.classList.contains('hidden')
  if (collapsed) {
    handles.body.classList.add('hidden')
    handles.childrenContainer.classList.add('hidden')
    handles.briefEl?.classList.add('hidden')
  } else {
    handles.body.classList.remove('hidden')
    handles.childrenContainer.classList.remove('hidden')
    handles.briefEl?.classList.remove('hidden')
    if (handles.pendingOutput !== null) {
      // Body is visible now, so this renders (render-on-visible flush).
      const pending = handles.pendingOutput
      const skip = handles.pendingSkipHighlight
      handles.pendingOutput = null
      setToolOutput(handles, pending, skip)
    }
  }
  const svg = handles.header.querySelector('svg')
  if (svg) svg.setAttribute('class', chevron({ expanded: !collapsed }))
}

export function expandToolChildrenForRunning(handles: ToolDomHandles): void {
  handles.childrenContainer.classList.remove('hidden')
  handles.briefEl?.classList.remove('hidden')
  const svg = handles.header.querySelector('svg')
  if (svg) svg.setAttribute('class', chevron({ expanded: true }))
}

export function collapseToolChildrenOnDone(handles: ToolDomHandles): void {
  handles.childrenContainer.replaceChildren()
  handles.childrenContainer.classList.add('hidden')
  // Fold the brief with the children but keep its text — the bar must
  // survive to re-expand (unlike children, whose content is transient).
  handles.briefEl?.classList.add('hidden')
  const svg = handles.header.querySelector('svg')
  if (svg) svg.setAttribute('class', chevron({ expanded: false }))
}

export function appendProgressBar(parent: HTMLElement, before?: Node | null): ProgressDomHandles {
  const root = createElement('div', progressBar())

  const inEl = createElement('span')
  writeSweepChars(inEl, '↑' + formatTokenCount(0))
  root.appendChild(inEl)

  const outEl = createElement('span')
  writeSweepChars(outEl, '↓' + formatTokenCount(0))
  root.appendChild(outEl)

  const tokensSuffix = createElement('span', 'hidden')
  tokensSuffix.textContent = ''
  root.appendChild(tokensSuffix)

  const sep1 = createElement('span')
  writeSweepChars(sep1, '·')
  root.appendChild(sep1)

  const rateEl = createElement('span')
  writeSweepChars(rateEl, '0.0 t/s')
  root.appendChild(rateEl)

  const sep2 = createElement('span', 'sep-cache hidden')
  writeSweepChars(sep2, '·')
  root.appendChild(sep2)

  const cacheEl = createElement('span')
  root.appendChild(cacheEl)

  const sep3 = createElement('span', 'sep-tools hidden')
  writeSweepChars(sep3, '·')
  root.appendChild(sep3)

  const toolCountEl = createElement('span')
  writeSweepChars(toolCountEl, '')
  root.appendChild(toolCountEl)

  const sep4 = createElement('span', 'sep-elapsed')
  writeSweepChars(sep4, '·')
  root.appendChild(sep4)

  const elapsedEl = createElement('span')
  writeSweepChars(elapsedEl, '0s')
  root.appendChild(elapsedEl)

  const thinkingEl = createElement('span', 'hidden')
  root.appendChild(thinkingEl)

  insertBefore(parent, root, before ?? null)

  // Only after insertion: the sweep engine self-stops on detached roots.
  startStatusSweep(root)

  return { root, elapsedEl, inEl, outEl, rateEl, toolCountEl, cacheEl, thinkingEl, tokensSuffix }
}

export function setProgressBarUsage(
  h: ProgressDomHandles,
  u: { inputTokens: number; outputTokens: number; cacheRead: number; cacheCreation: number },
): void {
  // Streaming line uses totalInput (matches TUI streaming tokensStr).
  const totalInput = u.inputTokens + u.cacheRead + u.cacheCreation
  writeSweepChars(h.inEl, '↑' + formatTokenCount(totalInput))
  writeSweepChars(h.outEl, '↓' + formatTokenCount(u.outputTokens))
  // Streaming does NOT show cache info — TUI streaming progress line has no
  // cacheStr (only AppendStatsLine does). Keep cacheEl/sep-cache hidden.
  writeSweepChars(h.cacheEl, '')
  const sep = h.root.querySelector('.sep-cache') as HTMLElement | null
  if (sep) sep.classList.add('hidden')
}

export function refreshProgressBar(
  h: ProgressDomHandles,
  startedAt: number,
  toolCount: number,
  outputTokens: number,
): void {
  const elapsedSec = (Date.now() - startedAt) / 1000
  writeSweepChars(h.elapsedEl, formatDurationNs(elapsedSec * 1e9))
  const rate = elapsedSec > 0 ? outputTokens / elapsedSec : 0
  writeSweepChars(h.rateEl, rate.toFixed(1) + ' t/s')
  writeSweepChars(h.toolCountEl, toolCount === 1 ? '1 tool' : toolCount + ' tools')
  const sep = h.root.querySelector('.sep-tools') as HTMLElement | null
  if (sep) sep.classList.toggle('hidden', !(toolCount > 0))
  h.toolCountEl.classList.toggle('hidden', !(toolCount > 0))
}

export function finalizeProgressBar(
  h: ProgressDomHandles,
  usage: { inputTokens: number; outputTokens: number; cacheRead: number; cacheCreation: number },
  elapsedMs: number,
  toolCount: number,
  _thinkingDurationMs?: number,
): void {
  stopStatusSweep()
  h.root.dataset.progress = '1'
  const totalInput = usage.inputTokens + usage.cacheRead + usage.cacheCreation
  writeSweepChars(h.inEl, '↑' + formatTokenCount(totalInput))
  writeSweepChars(h.outEl, '↓' + formatTokenCount(usage.outputTokens))
  const elapsedSec = elapsedMs / 1000
  const rate = elapsedSec > 0 && usage.outputTokens > 0 ? usage.outputTokens / elapsedSec : 0
  writeSweepChars(h.rateEl, rate > 0 ? rate.toFixed(1) + ' t/s' : '')
  writeSweepChars(h.elapsedEl, formatDurationNs(elapsedMs * 1e6))
  writeSweepChars(h.toolCountEl, toolCount === 1 ? '1 tool' : toolCount > 0 ? toolCount + ' tools' : '')
  const sepTools = h.root.querySelector('.sep-tools') as HTMLElement | null
  if (sepTools) sepTools.classList.toggle('hidden', !(toolCount > 0))
  // Cache line matching TUI AppendStatsLine.
  const sepCache = h.root.querySelector('.sep-cache') as HTMLElement | null
  if (sepCache) sepCache.classList.remove('hidden')
  if (usage.cacheRead > 0 || usage.cacheCreation > 0) {
    const total = totalInput
    if (total > 0 && usage.cacheRead > 0) {
      const pct = usage.cacheRead * 100 / total
      // Truncate (not round) so 99.96% shows as 99.9%, not 100.0%.
      writeSweepChars(h.cacheEl, (Math.floor(pct * 10) / 10).toFixed(1) + '% cached')
    } else if (usage.cacheCreation > 0) {
      writeSweepChars(h.cacheEl, formatTokenCount(usage.cacheCreation) + ' warmed')
    }
  } else {
    writeSweepChars(h.cacheEl, 'cache missed')
  }
}
