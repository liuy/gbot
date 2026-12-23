import { describe, it, expect } from 'vitest'
import { morphHtml } from './morph'
import { renderMarkdown } from './markdown'
import { textBlock, thinkingText } from './styles/recipes'
import MarkdownIt from 'markdown-it'

const md = new MarkdownIt({ linkify: true, breaks: true })

// Guards the 2026-10-11 wui incident: during streaming, an unclosed `**`
// renders as literal text; when the closing delimiter arrives the span must
// become <strong>, and the finished DOM must contain both strongs with no
// literal `**` left over. The multi-delta history on the element is what
// breaks naive morphing — a single-shot control is not enough.
//
// The strong-drop was fixed by the 0.7.4→0.8.0 idiomorph bump (verified
// empirically: stock 0.8.0 passes all five tests below). The gbot
// flatten-self-root patch that used to dissolve same-tag roots was dead
// weight and was removed 2026-12-23 along with the vendored copy; stock
// semantics (npm idiomorph 0.8.0) nest same-tag roots — the same shape
// innerHTML produces, pinned by test 3.
describe('morphHtml CJK strong emphasis across streaming deltas', () => {
  const cjkDeltas = [
    '一个反直觉的点：全 4-bit 化后单流反而从 46 涨到 **124 t/s**——因为"草稿变便宜"比"接受率掉一点"划算（每步 32ms→24ms 但带更多 draft）。这套调优的本质就是',
    '一个反直觉的点：全 4-bit 化后单流反而从 46 涨到 **124 t/s**——因为"草稿变便宜"比"接受率掉一点"划算（每步 32ms→24ms 但带更多 draft）。这套调优的本质就是**',
    '一个反直觉的点：全 4-bit 化后单流反而从 46 涨到 **124 t/s**——因为"草稿变便宜"比"接受率掉一点"划算（每步 32ms→24ms 但带更多 draft）。这套调优的本质就是**在 4-bit 的预算内，把每字节的接受率最大化',
    '一个反直觉的点：全 4-bit 化后单流反而从 46 涨到 **124 t/s**——因为"草稿变便宜"比"接受率掉一点"划算（每步 32ms→24ms 但带更多 draft）。这套调优的本质就是**在 4-bit 的预算内，把每字节的接受率最大化**。',
  ]
  const latinDeltas = [
    'A counterintuitive point: the single stream went from 46 up to **124 t/s** — because "cheaper drafts" beat "slightly lower acceptance" (32ms→24ms per step with more drafts). The essence of this tuning is',
    'A counterintuitive point: the single stream went from 46 up to **124 t/s** — because "cheaper drafts" beat "slightly lower acceptance" (32ms→24ms per step with more drafts). The essence of this tuning is**',
    'A counterintuitive point: the single stream went from 46 up to **124 t/s** — because "cheaper drafts" beat "slightly lower acceptance" (32ms→24ms per step with more drafts). The essence of this tuning is**within the 4-bit budget, maximize acceptance per byte',
    'A counterintuitive point: the single stream went from 46 up to **124 t/s** — because "cheaper drafts" beat "slightly lower acceptance" (32ms→24ms per step with more drafts). The essence of this tuning is**within the 4-bit budget, maximize acceptance per byte**.',
  ]

  it('turns literal ** text into <strong> when the closer arrives (CJK)', () => {
    const el = document.createElement('div')
    for (const d of cjkDeltas) morphHtml(el, md.render(d))
    expect([...el.querySelectorAll('strong')].map((s) => s.textContent)).toEqual([
      '124 t/s',
      '在 4-bit 的预算内，把每字节的接受率最大化',
    ])
    expect(el.textContent).not.toContain('**')
  })

  it('latin full-paragraph delta sequence (control: not CJK-specific)', () => {
    const el = document.createElement('div')
    for (const d of latinDeltas) morphHtml(el, md.render(d))
    expect([...el.querySelectorAll('strong')].map((s) => s.textContent)).toEqual([
      '124 t/s',
      'within the 4-bit budget, maximize acceptance per byte',
    ])
    expect(el.textContent).not.toContain('**')
  })

  // A <p> target morphed with `<p>…</p>` markdown: stock idiomorph nests the
  // same-tag root inside the target (the flatten-self-root patch that
  // dissolved it was removed 2026-12-23; the strong-drop fix was the
  // 0.7.4→0.8.0 bump, verified empirically). The nesting is the same shape
  // innerHTML produces, which writeThinkingText's freeze gate
  // (children > 0) relies on. The target carries the app's thinking-block
  // classes, which morphing must never clobber.
  it('morphs a <p> target with a <p> root: root nests, classes and strongs intact', () => {
    const p = document.createElement('p')
    p.className = thinkingText()
    for (const d of latinDeltas) morphHtml(p, md.render(d))
    expect(p.className).toBe('md-body md-text ml-6 text-t2 text-sm break-words')
    expect(p.querySelectorAll('p')).toHaveLength(1)
    expect([...p.querySelectorAll('strong')].map((s) => s.textContent)).toEqual([
      '124 t/s',
      'within the 4-bit budget, maximize acceptance per byte',
    ])
    expect(p.textContent).not.toContain('**')
  })

  it('latin bold across the same delta shape (control)', () => {
    const el = document.createElement('div')
    morphHtml(el, md.render('the essence is **the budget, maximize it**.'))
    expect(el.querySelector('strong')).not.toBeNull()
  })

  // Code-block-first messages render a single classed wrapper div that has
  // no soft-match partner in the empty streaming target (chat.ts morphs
  // textBlock()-classed divs), so stock idiomorph inserts it as a child.
  // It must never merge its attributes onto the app-owned target classes,
  // and later deltas must keep morphing that one wrapper in place instead
  // of clone-nesting duplicates — existing tests all start with paragraphs,
  // which is why this escaped review.
  it('code-block-first streaming keeps the target classes and one wrapper', () => {
    const el = document.createElement('div')
    el.className = textBlock()
    const codeDeltas = [
      '```go\nfunc main() {',
      '```go\nfunc main() {\n\tfmt.Println("hi")',
      '```go\nfunc main() {\n\tfmt.Println("hi")\n}',
      '```go\nfunc main() {\n\tfmt.Println("hi")\n}\n```',
      '```go\nfunc main() {\n\tfmt.Println("hi")\n}\n```\n\nDone.',
    ]
    for (const d of codeDeltas) morphHtml(el, renderMarkdown(d))
    expect(el.className).toBe('md-body md-text text-t1 text-[15px] break-words')
    const wrappers = el.querySelectorAll('.code-block-wrapper')
    expect(wrappers).toHaveLength(1)
    expect(wrappers[0].getAttribute('data-lang')).toBe('go')
    expect(wrappers[0].querySelector('pre')?.textContent).toContain('fmt.Println("hi")')
    expect(el.textContent).toContain('Done.')
  })
})
