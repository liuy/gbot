import MarkdownIt from 'markdown-it'
import highlightjs from 'markdown-it-highlightjs'
import DOMPurify from 'dompurify'
import katexMath from '@vscode/markdown-it-katex'
import cjkFriendly from 'markdown-it-cjk-friendly'
// output:'mathml' renders through the browser's native MathML engine with
// system fonts — no KaTeX webfonts bundled, which keeps the single-file
// build ~1MB gz smaller. The top-level katex stays on the plugin's native
// ^0.16 line so its nested require dedupes to one copy with ours.
// html stays false (the default): model/tool output is untrusted content —
// raw HTML in it must render as text. With html:true a scraped page's
// <style>body{width:600px}</style> once passed markdown-it, survived
// DOMPurify's html profile (it keeps <style> elements in real browsers), and
// applied document-wide — blowing every mobile layout.
// CommonMark's flanking rules reject emphasis whose delimiters touch CJK
// punctuation (**"引用"**——) — the pattern LLMs emit constantly in Chinese.
const mdHighlighted: MarkdownIt = MarkdownIt({ linkify: true, breaks: true }).use(cjkFriendly).use(highlightjs).use(katexMath, { throwOnError: false, output: 'mathml' })
const mdPlain: MarkdownIt = MarkdownIt({ linkify: true, breaks: true }).use(cjkFriendly).use(katexMath, { throwOnError: false, output: 'mathml' })

for (const md of [mdHighlighted, mdPlain]) {
  md.renderer.rules.table_open = () => '<div class="table-wrap"><table>'
  md.renderer.rules.table_close = () => '</table></div>'
  openExternalLinksInNewTab(md)
}

// External http(s) anchors opt into a new tab: browsers render one natively,
// the Android shell's shouldOverrideUrlLoading still intercepts target=_blank
// navigations (Custom Tabs), and under the Wails WebView the delegated click
// listener in chat.ts hands the URL to the OS browser instead of navigating
// the app window away — dormant until the wails runtime script is served to
// this page (see chat.ts), so WebView2's bare popup is today's fallback.
// Relative and artifact:// anchors keep the in-app behavior, so only the
// scheme is tested here.
function openExternalLinksInNewTab(md: MarkdownIt) {
  const defaultLinkOpen = md.renderer.rules.link_open?.bind(md.renderer.rules)
  md.renderer.rules.link_open = (tokens, idx, options, env, self) => {
    const href = tokens[idx].attrGet('href') ?? ''
    if (/^https?:/i.test(href)) {
      tokens[idx].attrSet('target', '_blank')
      tokens[idx].attrSet('rel', 'noopener noreferrer')
    }
    return defaultLinkOpen
      ? defaultLinkOpen(tokens, idx, options, env, self)
      : self.renderToken(tokens, idx, options)
  }
}

// escapeHtml avoids pulling in a dep for the 4 chars we need; fence info
// strings are user-controlled and must not leak into HTML unescaped.
function escapeHtml(s: string): string {
  return s.replace(/[<>&"]/g, (c) => (
    c === '<' ? '&lt;' : c === '>' ? '&gt;' : c === '&' ? '&amp;' : '&quot;'
  ))
}

// Wrap fenced code blocks with a header showing the language. The copy
// button is wired by chat.ts post-render via createIconButton — this
// renderer only produces the structural HTML (wrapper > header > code).
function wrapFenceWithHeader(md: MarkdownIt) {
  const defaultFence = md.renderer.rules.fence?.bind(md.renderer.rules)
  md.renderer.rules.fence = (tokens, idx, options, env, self) => {
    const rendered = defaultFence
      ? defaultFence(tokens, idx, options, env, self)
      : self.renderToken(tokens, idx, options)
    const lang = tokens[idx].info.trim().split(/\s+/)[0]
    const langBadge = lang
      ? `<span class="code-lang">${escapeHtml(lang)}</span>`
      : '<span class="code-lang-placeholder"></span>'
    return (
      '<div class="code-block-wrapper" data-lang="' + escapeHtml(lang) + '">' +
      '<div class="code-header">' + langBadge + '</div>' +
      rendered +
      '</div>'
    )
  }
}
wrapFenceWithHeader(mdHighlighted)
wrapFenceWithHeader(mdPlain)

export function ensureTableBlankLine(src: string): string {
  return src.replace(/([^\n|])\n(\|[^\n]+\n\|[-| ]+\|)/g, '$1\n\n$2')
}

// KaTeX emits an embedded <math> accessibility subtree next to its HTML
// output; without the mathMl profile DOMPurify strips it. The key must be
// camelCase `mathMl` — lowercase `mathml` is a silent no-op because
// DOMPurify only recognizes camelCase keys in USE_PROFILES.
function sanitize(html: string): string {
  return DOMPurify.sanitize(html, {
    USE_PROFILES: { html: true, svg: true, mathMl: true },
    // KaTeX wraps the math in <semantics><annotation encoding=...>TeX source
    // </annotation></semantics>; DOMPurify strips the wrapper tags but hoists
    // the annotation text, so screen readers would read each formula twice.
    // Forbidding <annotation> (not <semantics>, whose subtree holds the
    // <mrow> we must keep) deletes the TeX source together with its element.
    // ADD_ATTR merges into the default attribute allowlist: target is not in
    // it (targetx/targety are SVG-only), so without this the link renderer's
    // target=_blank would be silently stripped and every shell would fall
    // back to same-window navigation. Safe to expose: html:false keeps raw
    // HTML as text, so <a> only ever comes from the renderer above, which
    // pairs target with rel="noopener noreferrer" (reverse-tabnabbing guard).
    ADD_ATTR: ['target'],
    // ADD_FORBID_CONTENTS merges into the default list; FORBID_CONTENTS would
    // replace it, dropping script/style content stripping.
    ADD_FORBID_CONTENTS: ['annotation'],
  })
}

export function renderMarkdown(input: string): string {
  return sanitize(mdHighlighted.render(ensureTableBlankLine(input)))
}

export function renderMarkdownNoHighlight(input: string): string {
  return sanitize(mdPlain.render(ensureTableBlankLine(input)))
}
