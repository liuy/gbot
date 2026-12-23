import type { ServerMessage, QueryEvent, HistoryChatMsg, EngineListItem } from './types'
import {
  type Block,
  type ChatMessage,
  newAssistantMessage,
  newUserMessage,
} from './model'
import { agentToolDisplayName, extractAgentBrief, isCollapsibleBlock, isImeKeyEvent, timeDividerLabel, unwrapQueuedReminder, unwrapEnvelopeDisplay, classifyReminderMessage, cronReminderEnvelope, formatTokenCount, animateTokenValue, VOICE_MSG_MARKER, stripVoiceMarker, type ReminderRow } from './utils'
import { initShareMenu, type ShareSource } from './share_menu'
import { renderMarkdown } from './markdown'
import { morphHtml } from './morph'
import {
  renderStreamBlock,
  wireCopyButtons,
  showImageLightbox,
  createAttachmentImage,
  buildDocumentChip,
  appendUserAttachment,
  appendReminderRow,
  type LiveStreamSink,
} from './components/stream_blocks'
import { createStreamHydration } from './components/stream_hydration'
import {
  type ToolDomHandles,
  type ProgressDomHandles,
  createUserTextSpan,
  createQueuedMessageTextSpan,
  appendTextBlock,
  appendThinkingBlock,
  appendUserBlock,
  appendQueuedMessageBlock,
  appendToolBlock,
  appendToolChildrenContainer,
  appendProgressBar,
  setToolName,
  setToolSummary,
  setToolOutput,
  setProgressBarUsage,
  refreshProgressBar,
  finalizeProgressBar,
  refreshToolDuration,
  refreshThinkingLabel,
  writeThinkingText,
  writeThinkingStream,
  stashThinkingText,
  finishThinking,
  finishTool,
  expandToolChildrenForRunning,
  collapseToolChildrenOnDone,
  appendToolBrief,
} from './components/stream_dom'
import { writeSweepChars, stopStatusSweep } from './components/status_sweep'
import { avatarGStyle, initAvatars, renderAvatarInto } from './avatar'
import { createHeader } from './header'
import { createTakeoverBar } from './takeover_bar'
import { createSidebar } from './sidebar'
import { fetchPluginList, openPluginCard, closePluginCard, refreshPluginCard, pluginUiUpdates } from './plugin_host'
import { createInputBar, type InputBarHandles, type AttachmentRef, type QueuedMsg } from './input_bar'
import { createTaskPanel } from './task_panel'
import type { JobsStoreHandle } from './jobs_store'
import { createAsk } from './ask'
import { createFloatButton } from './buttons'
import { collectArtifactWrites, confirmArtifactDownload, createArtifactCard, createArtifactSheet, downloadArtifact, fetchArtifactList, isDownloadableArtifact, isImageArtifact } from './artifact'
import { fetchRemoteDevices } from './vnc'
import { createVNCSheet } from './vnc_console'
import { createSettingsPage } from './settings'
import { createDesktopShell, type DesktopShellHandles } from './desktop_shell'
import { t } from './i18n'
import { SttSession, joinSttText, type SttDeps } from './stt'
import { createVoiceHold } from './voice_hold'
import { attachVoiceKeys } from './voice_keys'
import { nativeSttDeps } from './stt_native'
import { createVoiceController } from './voice_controller'
import { createVoicePage, type VoiceState } from './voice_page'
import { createEventBlockStore } from './components/event_blocks'
import { getConnection } from './ws'
import { createUpgradeCapsule, setStreamFreeze } from './upgrade_mode'
import { notifyCapsule } from './capsule'
import { TokenRate } from './token_rate'
import { History } from './history'
import { initTheme } from './theme'
import { uploadAttachment, attachmentMeta, pooled, type AttachmentMeta } from './upload'
import {
  errorBox,
  compactDividerContainer,
  dividerHairline,
  dividerLabel,
  timeDividerContainer,
  contentArea,
  shellOuter,
  shellGrid,
  shellCenter,
  avatarBase,
  avatarG,
  avatarU,
  disconnectBannerClass,
  disconnectText,
  degradedBannerClass,
  degradedBannerText,
  degradedReasonText,
} from './styles/recipes'
import { createElement, createNode, createFragment } from './dom'

// Mirrors uploadMaxConcurrent in pkg/wui/upload.go: a client pool at or below
// the server's upload sem means a send batch can never receive the 503
// "upload busy" pacing refusal (the server refuses rather than queues).
const uploadConcurrency = 2

type ToolBlock = Extract<Block, { kind: 'tool' }>

interface ToolEntry {
  handles: ToolDomHandles
  startedAt: number
  parentID: string | null
  pendingBlock: ToolBlock
}

interface ThinkingEntry {
  p: HTMLParagraphElement
  labelEl: HTMLSpanElement
  startedAt: number
  pendingBlock: Extract<Block, { kind: 'thinking' }>
}

interface MessageState {
  id: string
  role: 'user' | 'assistant'
  blocks: Block[]
  usage: {
    inputTokens: number
    outputTokens: number
    cacheRead: number
    cacheCreation: number
  }
  error: string
  status: 'streaming' | 'done'
  startedAt: number
  // Client-only: when the last activity on this message happened. For user
  // messages this equals startedAt (send time). For assistant messages it
  // starts at initStreaming and is updated to Date.now() on each completion
  // (query_end / appendError first-branch) so the next user-send gap is
  // measured from when the assistant finished, not when it started.
  lastActivityAt: number
  domRoot: HTMLElement
  contentDiv: HTMLDivElement
}

export interface ChatHandles {
  root: HTMLElement
  scrollEl: HTMLElement
  inputBar: InputBarHandles
  // Exposed for integration tests (Phase 2 asserts job feed state at the
  // store layer before the Phase 3 expansion UI renders it).
  jobsStore: JobsStoreHandle
  // Exposed for integration tests: message usage has no DOM render, so the
  // sub-agent usage-ownership regression test reads the state directly.
  lastMessageUsage: () => { inputTokens: number; outputTokens: number; cacheRead: number; cacheCreation: number } | undefined
  cleanup: () => void
}

export function mapHistoryToChatMessages(histMsgs: HistoryChatMsg[]): ChatMessage[] {
  const merged: HistoryChatMsg[] = []
  for (const h of histMsgs) {
    // Textless user messages drop only when they carry no renderable blocks:
    // an attachment-only send (image/document, no caption) has empty text but
    // the attachments ARE the message.
    if (
      h.role === 'user' &&
      (!h.text || h.text.trim() === '') &&
      !(h.blocks ?? []).some((b) => b.kind === 'image' || b.kind === 'document')
    ) continue
    if (h.role === 'system') continue  // markers intercepted in loadHistory; defense-in-depth
    const last = merged[merged.length - 1]
    if (last && last.role === 'assistant' && h.role === 'assistant') {
      last.text += h.text ?? ''
      last.blocks = [...(last.blocks ?? []), ...(h.blocks ?? [])]
      if (h.error) last.error = h.error
      if (h.usage) {
        last.usage = {
          inputTokens: (last.usage?.inputTokens ?? 0) + h.usage.inputTokens,
          outputTokens: (last.usage?.outputTokens ?? 0) + h.usage.outputTokens,
          cacheRead: (last.usage?.cacheRead ?? 0) + h.usage.cacheRead,
          cacheCreation: (last.usage?.cacheCreation ?? 0) + h.usage.cacheCreation,
        }
      }
    } else {
      merged.push({ ...h })
    }
  }
  const result: ChatMessage[] = []
  for (const h of merged) {
    if (h.role === 'system') continue  // narrows h.role to 'user' | 'assistant' for the assignment below
    const m: ChatMessage = {
      id: h.id || '',
      role: h.role,
      blocks: [],
      usage: {
        inputTokens: h.usage?.inputTokens ?? 0,
        outputTokens: h.usage?.outputTokens ?? 0,
        cacheRead: h.usage?.cacheRead ?? 0,
        cacheCreation: h.usage?.cacheCreation ?? 0,
      },
      error: h.error ?? '',
      status: h.status ?? 'done',
      startedAt: h.startedAt ?? Date.now(),
    }
    if (h.blocks && h.blocks.length > 0) {
      for (const b of h.blocks) {
        if (b.kind === 'text') {
          m.blocks.push({ kind: 'text', id: '', text: b.text })
        } else if (b.kind === 'image') {
          // data URL inlined by backend history replay — no /file endpoint needed.
          m.blocks.push({ kind: 'image', id: '', src: b.src })
        } else if (b.kind === 'document') {
          m.blocks.push({ kind: 'document', id: '', name: b.name, mime: b.mime, size: b.size })
        } else if (b.kind === 'thinking') {
          const th = b.thinking!
          m.blocks.push({
            kind: 'thinking',
            id: '',
            text: th.text,
            durationNs: th.durationNs ?? 0,
            active: false,
            startedAt: 0,
          })
        } else if (b.kind === 'tool') {
          const t = b.tool!
          m.blocks.push({
            kind: 'tool',
            id: t.id,
            name: t.name,
            summary: t.summary ?? '',
            state: (t.isError ? 'error' : t.isRunning ? 'running' : 'done') as 'error' | 'running' | 'done',
            timingNs: t.durationNs ?? 0,
            displayOutput: t.displayOutput ?? '',
            brief: t.brief,
            startedAt: 0,
            children: [],
          })
        }
      }
    } else {
      if (h.text) {
        m.blocks.push({ kind: 'text', id: '', text: h.text })
      }
    }
    result.push(m)
  }
  return result
}

// Shared layout for user and assistant messages. The grid (avatar | content |
// avatar) is identical for both roles — only the avatar position and content
// alignment differ. This ensures both sides stay vertically aligned without
// having to synchronise margin/line-height changes across two code paths.
// Avatar holders only carry size/rounded/gradient styling here; the content
// (default G/user icon vs custom <img>) comes from renderAvatarInto, so a
// custom avatar swap rewrites shells without rebuilding them.
function buildShell(
  role: 'user' | 'assistant',
): { outer: HTMLElement; content: HTMLDivElement } {
  const outer = createElement('div', shellOuter())
  const grid = createElement('div', shellGrid())

  const leftCol = role === 'assistant'
    ? createNode('div', {
        className: `${avatarBase()} ${avatarG()} overflow-hidden`,
        attrs: { style: avatarGStyle },
      })
    : createElement('div')
  const centerCol = createElement('div', shellCenter())
  const rightCol = role === 'user'
    ? createElement('div', `${avatarBase()} ${avatarU()} overflow-hidden`)
    : createElement('div')

  if (role === 'assistant') renderAvatarInto(leftCol, 'agent')
  if (role === 'user') renderAvatarInto(rightCol, 'user')

  const content = createElement('div', contentArea({ role }))

  centerCol.appendChild(content)
  grid.appendChild(leftCol)
  grid.appendChild(centerCol)
  grid.appendChild(rightCol)
  outer.appendChild(grid)
  return { outer, content }
}

// reminderRowOfMessage classifies a history message as an injected reminder
// row. Exactly-one-block, not "first of many": a message that carries an
// image or document block next to the envelope renders as an ordinary
// bubble, so a row can never hide content the user would otherwise see.
function reminderRowOfMessage(m: ChatMessage): ReminderRow | null {
  if (m.role !== 'user' || m.blocks.length !== 1) return null
  const b = m.blocks[0]
  if (b.kind !== 'text' && b.kind !== 'user') return null
  return classifyReminderMessage((b as { text: string }).text)
}

// ── Long-press per-block resolution ─────────────────────────────────────────
// The share menu hands getSource the ORIGINAL press target; these helpers
// resolve it to the block under the finger using the data-block-kind markers
// the stream_dom append factories stamp on every block-level element.

// Nearest block-marked ancestor of the press target, walking up to the
// message row. Only float-capable kinds (text/user/error) are recognized:
// tool rows, thinking wraps, group headers and sub-agent child blocks are
// deliberately NOT identified — their presses resolve to null and the
// gesture goes to the WebView's native selection.
function markedBlockOf(row: HTMLElement, target: HTMLElement): HTMLElement | null {
  let el: HTMLElement | null = target
  while (el && el !== row) {
    const kind = el.dataset.blockKind
    if ((kind === 'text' || kind === 'user' || kind === 'error') && !el.closest('[data-tool-children]')) {
      return el
    }
    el = el.parentElement
  }
  return null
}

// Marker elements of one selector in document order, outermost only: the
// text span inside a user echo div carries its own marker, but the wrapper
// is the block element. Excludes sub-agent children (see markedBlockOf).
function markedSiblings(content: HTMLElement, selector: string): HTMLElement[] {
  return Array.from(content.querySelectorAll<HTMLElement>(selector)).filter(
    (t) => !t.parentElement?.closest('[data-block-kind]') && !t.closest('[data-tool-children]'),
  )
}

// Markdown divs need the SOURCE text (textContent strips syntax); DOM text
// divs and model text blocks pair 1:1 in document order (both render paths
// skip empty text blocks).
function textBlockSourceOf(el: HTMLElement, m: MessageState): string {
  const idx = markedSiblings(m.contentDiv, '[data-block-kind="text"]').indexOf(el)
  const blocks = m.blocks.filter((b): b is Extract<Block, { kind: 'text' }> => b.kind === 'text' && b.text !== '')
  if (idx < 0 || idx >= blocks.length) return el.textContent ?? ''
  return blocks[idx].text
}

// Empty text divs from abandoned text_starts linger in the live DOM while
// their model blocks are dropped at commit (reload never renders them) —
// removing both sides keeps the per-block DOM↔model pairing true.
function removeEmptyTextDivs(content: HTMLElement): void {
  for (const el of Array.from(content.querySelectorAll<HTMLElement>('[data-block-kind="text"]'))) {
    if (!el.closest('[data-tool-children]') && !(el.textContent ?? '').trim()) el.remove()
  }
}

function shareSourceFor(m: MessageState, target: HTMLElement): ShareSource | null {
  // The reply text is still forming while streaming, so the menu stays off
  // until done.
  const done = m.status === 'done'
  const el = markedBlockOf(m.domRoot, target)
  if (!done) return null
  if (el) {
    // Plain-text elements (user spans/echoes) carry their exact display text
    // in textContent; only markdown divs need the model lookup.
    const text = el.dataset.blockKind === 'text' ? textBlockSourceOf(el, m) : el.textContent ?? ''
    if (text.trim()) return { anchor: m.domRoot, role: m.role, startedAt: m.startedAt, text }
  }
  return null
}

// Wire shape of the attachment event's Message payload. QueryEvent.message is
// untyped in types.ts; this narrows it to the fields the attachment handler
// reads. Content blocks mirror Go types.ContentBlock JSON tags: image data is
// base64 (data URL assembled client-side), documents carry reference metadata.
type AttachmentEventMessage = {
  attachment?: { prompt?: string; source_uuid?: string; origin?: { kind?: string } }
  timestamp?: string
  content?: {
    type: string
    text?: string
    source?: { media_type?: string; data?: string }
    name?: string
    mime?: string
    size?: number
  }[]
}

// Build committed message DOM by replaying blocks through streamDom appenders.
// Produces the same visual structure streaming builds, so loadHistory output
// is indistinguishable from a message that just finished streaming.
// appendArtifactCards lets history replay derive artifact cards through the
// exact same helper the live query_end path uses.
function renderCommittedMessageDOM(
  m: ChatMessage,
  appendArtifactCards: (blocks: Block[], content: HTMLElement) => void,
): { outer: HTMLElement; content: HTMLDivElement; runningTools: { id: string; handles: ToolDomHandles; block: ToolBlock }[] } {
  const runningTools: { id: string; handles: ToolDomHandles; block: ToolBlock }[] = []
  if (m.role === 'user') {
    // Injected job/message reminders render as a collapsed Reminder row inside
    // the shared message shell grid — same indent and anatomy as tool rows —
    // decided by content alone; the persisted rows are plain user messages
    // with no flag to branch on.
    const row = reminderRowOfMessage(m)
    if (row) {
      const { outer, content } = buildShell('assistant')
      appendReminderRow(content, row, m.startedAt)
      return { outer, content, runningTools }
    }
    const { outer, content } = buildShell('user')
    // Render blocks in order. Image blocks land as <img>; document reference
    // blocks land as a display-only chip; text blocks are parsed for the
    // [Document: ...] prefix emitted by the LEGACY inline format (messages
    // stored before document blocks existed) — the prefix becomes a
    // [filename.ext] chip and the rest of the text becomes the text span.
    for (const b of m.blocks) {
      if (b.kind === 'image') {
        const img = createElement('img', 'inline-block max-w-[200px] max-h-[200px] rounded-lg my-1 mr-1 align-top cursor-zoom-in')
        img.src = b.src
        img.addEventListener('click', () => showImageLightbox(b.src))
        content.appendChild(img)
      } else if (b.kind === 'document') {
        content.appendChild(buildDocumentChip(b.name, b.size))
      } else if (b.kind === 'text' || b.kind === 'user') {
        const text = (b as { text: string }).text
        const docMatch = text.match(/^\[Document: (.+?) saved at .+?\]\n?/)
        if (docMatch) {
          const chip = createElement('span', 'font-mono text-[12px] bg-ink2 text-t2 rounded-md px-2 py-1 mr-1')
          chip.textContent = `[${docMatch[1]}]`
          content.appendChild(chip)
          const rest = text.slice(docMatch[0].length)
          if (rest) {
            content.appendChild(createUserTextSpan(rest))
          }
        } else if (unwrapQueuedReminder(text) !== null) {
          // Persisted mid-turn queued message: show the original text, gray.
          content.appendChild(createQueuedMessageTextSpan(unwrapQueuedReminder(text)!))
        } else if (unwrapEnvelopeDisplay(text) !== null) {
          // Bare single-layer envelopes the row classifier does not own
          // (cron fires, other system-reminders) replay as the stripped
          // display text, gray — the web mirror of the TUI's
          // EnvelopeDisplayText BlockUser lines.
          content.appendChild(createQueuedMessageTextSpan(unwrapEnvelopeDisplay(text)!))
        } else {
          content.appendChild(createUserTextSpan(text))
        }
      }
    }
    if (m.error) {
      content.appendChild(createNode('div', { className: errorBox(), text: m.error, attrs: { 'data-block-kind': 'error' } }))
    }
    return { outer, content, runningTools }
  }

  const { outer, content } = buildShell('assistant')

  for (const b of m.blocks) {
    if (b.kind === 'thinking') {
      const { p, labelEl } = appendThinkingBlock(content, 0)
      // Render-on-visible: history thinking mounts collapsed — stash the text, the first expand pays the markdown render.
      if (b.text) stashThinkingText(p, b.text)
      finishThinking(p, labelEl, b.durationNs)
    } else if (b.kind === 'tool') {
      const handles = appendToolBlock(content, b.name, undefined, isCollapsibleBlock(b))
      if (b.summary) setToolSummary(handles, b.summary, b.name)
      if (b.brief) appendToolBrief(handles, b.brief)
      if (b.state === 'running') {
        runningTools.push({ id: b.id, handles, block: b })
      } else {
        finishTool(handles, {
          isError: b.state === 'error',
          durationNs: b.timingNs,
          output: b.displayOutput,
        })
      }
    } else if (b.kind === 'text') {
      if (!b.text) continue
      const div = appendTextBlock(content)
      morphHtml(div, renderMarkdown(b.text))
      wireCopyButtons(div)
    } else if (b.kind === 'image') {
      // Assistant image blocks should not occur in normal flow (assistant is
      // text-only), but render defensively in case a future tool emits one.
      const img = createElement('img', 'block max-w-[400px] max-h-[400px] rounded-lg my-1')
      img.src = b.src
      content.appendChild(img)
    } else if (b.kind === 'user') {
      if (!b.text) continue
      appendUserBlock(content, b.text)
    }
  }

  if (m.error) {
    content.appendChild(createNode('div', { className: errorBox(), text: m.error, attrs: { 'data-block-kind': 'error' } }))
  }
  appendArtifactCards(m.blocks, content)
  return { outer, content, runningTools }
}

// buildCompactDivider returns the "compact" rule that visually separates
// pre-compact (older) and post-compact (newer) messages. Container uses
// flex with two flex-1 hairlines and a centered label so it scales to the
// available width. Class names mirror design tokens already used elsewhere
// in chat.ts (border-hairline, text-t3).
function buildCompactDivider(): HTMLElement {
  const container = createElement('div', compactDividerContainer())
  const left = createElement('div', dividerHairline())
  const label = createNode('span', { className: dividerLabel(), text: 'Compact' })
  const right = createElement('div', dividerHairline())
  container.append(left, label, right)
  return container
}

// buildTimeDivider renders a bare centered time label — no hairlines — so
// it stays visually quieter than buildCompactDivider (which marks a major
// session break). The label text is the sole content; tests distinguish
// time dividers from compact dividers by textContent ("Compact" vs not).
function buildTimeDivider(label: string): HTMLElement {
  const container = createElement('div', timeDividerContainer())
  const labelEl = createNode('span', { className: dividerLabel(), text: label })
  container.appendChild(labelEl)
  return container
}

// ── Tail-page cache (v2 unified paging). Keyed by engine/session; a
// metadata frame whose rev matches the cached entry re-applies the page
// without a server round trip. Module level so it survives createChat
// re-invocations in one page session, mirroring persistedMessages.
// No seq: the entry is validated by rev (content), and seq is a
// process-local watermark — caching it would let a restarted daemon (seq
// renumbered from zero) have every frame swallowed by the old process's
// watermark (2026-11-13 incident).
type Page0Entry = {
  rev: string
  messages: HistoryChatMsg[]
  stream?: Block[]
  nextCursor: string
  hasMore: boolean
}

const page0Cache = new Map<string, Page0Entry>()
const PAGE0_CACHE_MAX = 8

// Request nonce: random ≥1 so two clients' in-flight requests can never
// collide (an incrementing counter would alias across takeovers) — a stale
// page frame from the superseded connection fails the echo check and is
// dropped whole.
const nextHistoryNonce = () => Math.floor(Math.random() * Number.MAX_SAFE_INTEGER) + 1

export function createChat(initial: { connected: boolean; nativeStt?: SttDeps }): ChatHandles {
  // ── Module-level state (persists across createChat calls in the same
  // session, mirroring persistedMessages in ChatInterface.tsx).
  const messages: MessageState[] = []
  const inputHistory = new History()
  let nextCursor = ''
  let hasMore = false
  let loadingMore = false

  // ── Streaming refs (cleared on query_end).
  let streamContainer: HTMLDivElement | null = null
  let streamStartedAt = 0
  let committedToolCount = 0  // restored from connect_status, tracks all known tool IDs
  const knownToolIDs = new Set<string>()
  let streaming = false
  const toolEntries = new Map<string, ToolEntry>()
  let currentTextDiv: HTMLDivElement | null = null
  let currentPendingText: { block: { kind: 'text'; id: string; text: string } } | null = null
  let currentThinking: ThinkingEntry | null = null
  let accumulatedThinkingMs = 0  // restored from connect_status, incremented by thinking_end
  let contextTotal = 0
  // One meter per engine ID, mirroring the TUI's per-engine ReplState (each
  // engine's view owns its rate meter). Buckets are defense in depth against a
  // missed reset: with a shared meter, one missed reset made engine B display
  // engine A's rate; with buckets the same miss at worst shows an engine its
  // own stale reading. Engines are only ever added in wui (engine_new /
  // engine_switch both broadcast the full list; EngineManager.Remove has no
  // wui message path), so the map is bounded by the session's engine count —
  // natural accumulation, no pruning needed.
  const tokenRates = new Map<string, TokenRate>()
  let activeEngineID = ''
  // Last engine_list payload (from metadata or a standalone engine_list
  // push). A rejected engine_delete must restore the picker from it — the
  // optimistic collapse already removed the row from the DOM.
  let lastEngines: { engines: EngineListItem[]; activeID: string } | null = null
  const tokenRate = (): TokenRate => {
    let m = tokenRates.get(activeEngineID)
    if (m === undefined) {
      m = new TokenRate()
      tokenRates.set(activeEngineID, m)
    }
    return m
  }
  let progressHandles: ProgressDomHandles | null = null
  let progressUsage = { inputTokens: 0, outputTokens: 0, cacheRead: 0, cacheCreation: 0 }
  // The displayed counters chase the targets proportionally each interval
  // frame (animateTokenValue) instead of jumping on every event — TUI parity
  // for the smooth climb. Snapshot paths (stats/takeover) snap them instead.
  let displayedIn = 0
  let displayedOut = 0
  // The turn's wire estimate of input tokens, shown until its usage event
  // lands. Held outside progressUsage so finalized query stats and takeover
  // baselines stay billed-only.
  let pendingInputEstimate = 0
  // ↑input's target is total-input scale: the ledger's cacheRead is a real
  // per-turn input cost (every turn re-reads the context cache), and the
  // turn_start estimate is the NEXT request's full input — same unit. max()
  // instead of +: the estimate already subsumes the billed past, so adding
  // would double-count and the usage snap would crash the counter down to
  // the bare delta and re-climb (tui: max(TotalInputTokens, inputTokenTarget)).
  const totalInputTarget = () =>
    Math.max(progressUsage.inputTokens + progressUsage.cacheRead + progressUsage.cacheCreation, pendingInputEstimate)
  let refreshInterval: number | null = null
  const pendingBlocks: Block[] = []
  const pendingToolByID = new Map<string, ToolBlock>()
  const currentSubAgentTextDiv = new Map<string, HTMLDivElement>()
  // Keyed by the block OBJECT the snapshot rendered, not by parentID: a
  // replayed delta continuing that same object (the frozen tree is reused,
  // not copied) must morph the snapshot's div instead of appending a twin.
  // Identity keying keeps backfill/prepend registrations inert — only the
  // block object the replay continues can ever be resumed. WeakMap → no
  // pruning: entries die with their blocks on the next renderStreamStateBlocks.
  const snapshotTextDivs = new WeakMap<object, HTMLDivElement>()
  const currentSubAgentThinking = new Map<string, ThinkingEntry>()
  // The shared block renderer reports running tools / active thinking / live
  // text divs so chat's incremental-delta registries stay wired across
  // snapshot renders; job feeds pass their own sink that omits these optional
  // hooks, so the reports are no-ops there.
  const liveSink: LiveStreamSink = {
    onToolRunning: (handles, block, parentID) => {
      toolEntries.set(block.id, { handles, startedAt: block.startedAt || Date.now(), parentID, pendingBlock: block })
    },
    onThinkingActive: (entry, parentID) => {
      if (parentID) currentSubAgentThinking.set(parentID, entry)
      else currentThinking = entry
    },
    onTextActive: (div, block) => {
      snapshotTextDivs.set(block, div)
    },
    onTruncated: (block) => fireSubtreeFetch(block),
  }
  let queuedMsgs: QueuedMsg[] = []
  // AbortControllers for uploads currently moving bytes (onSend + retry).
  // Stop and connection-loss abort them: an upload whose commit socket is
  // dying must not keep streaming — the chip turns red and retry is one tap.
  const inflightUploads = new Set<AbortController>()
  // Local metas for the attachment blocks of the last abort-rewound user
  // message, awaiting the server's restore_result. Holds what only the
  // client knows (blob-URL thumbnails, original document names/sizes); the
  // server payload carries fresh upload ids.
  let rewindAttachments: { name?: string; size?: number; previewURL?: string }[] | null = null

  // ── v2 unified paging state.
  // Cache key of the latest metadata frame (engine/session); the page0
  // cache write on page arrival reuses it.
  let page0CacheKey = ''
  // seq of the last applied page (0 = none): event frames numbered at or
  // below it are already absorbed by that page and get dropped.
  let appliedPageSeq = 0
  // Event frames buffered between metadata and the tail page; replayed (seq
  // sorted) after the page lands.
  let pendingEvents: ServerMessage[] = []
  let pendingPageZero = false
  // Nonce of the in-flight (or last) history_request — pages echoing a
  // different nonce belong to a superseded connection and are dropped.
  // Not cleared in resetAllState: every send overwrites it, and no frame
  // can arrive between the reset and the next send.
  let expectedHistoryNonce = 0
  // In-flight subtree_request reconciliation: nonce → requesting blockID.
  // Entries deliberately hold no block reference — pendingToolByID owns the
  // object, so the anchor-advance write and the next send's read can never
  // drift between two copies. Nonce 0 never appears in a real request
  // (nextHistoryNonce returns ≥1), so the server's `nonce uint64 omitempty`
  // can never strip the echo key of a live entry and strand the block
  // unfetchable.
  const pendingSubtree = new Map<number, { blockID: string }>()

  // Single send gate shared by the render-time first page and the scroll
  // continuation. No separate "done" flag: hasMore:false writes back
  // truncated=0/nextAnchor='' and a stale frame clears the cursor, so both
  // terminals close this gate for good.
  function subtreeInFlight(blockID: string): boolean {
    for (const e of pendingSubtree.values()) if (e.blockID === blockID) return true
    return false
  }
  function fireSubtreeFetch(block: ToolBlock): void {
    if ((block.truncated ?? 0) <= 0 || !block.truncatedCursor) return
    if (subtreeInFlight(block.id)) return
    const nonce = nextHistoryNonce()
    pendingSubtree.set(nonce, { blockID: block.id })
    conn.send({ type: 'subtree_request', blockID: block.id, anchor: block.truncatedCursor, limit: 30, nonce })
  }

  // ── Shell DOM: relative root, sidebar + mainContent, scroll fills viewport.
  const root = createElement('div', 'relative flex flex-col h-dvh')

  const mainContent = createElement(
    'div',
    'relative overflow-hidden transition-transform duration-300 ease-out h-full',
  )
  mainContent.setAttribute('data-main', '')

  const scroll = createElement(
    'div',
    'chat-scroll relative flex-1 min-h-0 overflow-y-auto overflow-x-hidden pb-20 h-full',
  )

  // Theme engine FIRST: page-load side effects (data-theme, hljs, the
  // __gbotApplySystemTheme hook the Android host calls immediately) must
  // be live before anything renders.
  initTheme()
  // Avatar probes race page render: results rewrite whatever holders exist
  // by then (see rewriteAvatarHolders), so ordering here is not load-bearing.
  initAvatars()
  const sidebar = createSidebar({ mainContent })

  // ── Skip link (L14): DOM order is main → sidebar, so keyboard Tab
  // reaches the sidebar last. mainContent's FIRST child is a visually
  // hidden link whose activation hands focus to the sidebar's top section
  // header (tabindex -1, sidebar.ts) — the standard skip-link remedy, no
  // DOM reordering. sr-only until focused; the focus: classes give it a
  // visible pill once it carries focus.
  const skipLink = createNode('button', {
    className:
      'sr-only focus:not-sr-only focus:absolute focus:top-2 focus:left-2 focus:z-[70] ' +
      'focus:rounded-lg focus:bg-ink2 focus:border focus:border-hairline focus:px-3 focus:py-2 ' +
      'focus:text-[12px] focus:text-t1',
    text: t('skipToSidebar'),
    props: { type: 'button' },
    attrs: { 'data-skip-sidebar': '', 'data-i18n': 'skipToSidebar' },
  })
  skipLink.addEventListener('click', () => {
    const target = sidebar.root.querySelector('[data-sessions-header]') as HTMLElement | null
    // display:none (collapsed rail) or a detached sidebar: focus() no-ops.
    target?.focus()
  })
  mainContent.prepend(skipLink)

  // Takeover/session-switch loading bar: 2px fill pinned to the header's
  // bottom edge. start() fires when the switch request leaves, finish()
  // when the session is fully rendered — synchronously with the metadata
  // frame for small sessions, after snapshot hydration completes for
  // large ones.
  const takeoverBar = createTakeoverBar()

  const header = createHeader({
    onModelSelect: (provider, model) => conn.send({ type: 'model_switch', provider, model }),
    onEngineSwitch: (engineID) => {
      // Bucket attribution waits for the server's confirmation (metadata /
      // connect_status) — reader and writer share activeEngineID, so display
      // stays consistent even when the answer is dropped.
      takeoverBar.start()
      conn.send({ type: 'engine_switch', engineID })
    },
    onEngineNew: () => conn.send({ type: 'engine_new' }),
    onEngineRename: (engineID, name) => conn.send({ type: 'engine_rename', engineID, name }),
    onEngineDelete: (engineID) => conn.send({ type: 'engine_delete', engineID }),
    onEngineListRequest: () => conn.send({ type: 'engine_list_request' }),
    onContextRequest: () => conn.send({ type: 'context_request' }),
    onContextCompact: () => {
      header.hideContextBreakdown()
      conn.send({ type: 'compact_request' })
    },
    onRequestQuota: () => conn.send({ type: 'quota_request' }),
  })
  header.setStatus(initial.connected)
  // One button, two navs: the desktop column folds from the header, the
  // mobile one is the overlay sidebar. Only the click handler is desktop-gated
  // (shell exists by the time a click can land); the mobile path is untouched.
  header.onHamburgerClick(() => {
    if (shell.active()) shell.toggleNav()
    else sidebar.toggle()
  })
  header.root.appendChild(takeoverBar.root)
  scroll.appendChild(header.root)

  // ── Disconnect banner: slides in below header when WS is down.
  const disconnectBanner = createElement('div', disconnectBannerClass())

  const dcText = createElement('span', disconnectText())
  disconnectBanner.appendChild(dcText)
  mainContent.appendChild(disconnectBanner)

  // ── Degraded banner: amber sibling of the disconnect banner, shown while
  // the server has no usable provider (tier 2/3). Visibility is driven by
  // the degraded field on every config/metadata frame, so a successful
  // reload clears it on the next replay — no dedicated push channel.
  const degradedBanner = createElement('div', degradedBannerClass())
  degradedBanner.setAttribute('data-degraded-banner', '1')
  const dgTitle = createElement('span', degradedBannerText())
  const dgReason = createElement('span', degradedReasonText())
  degradedBanner.appendChild(dgTitle)
  degradedBanner.appendChild(dgReason)
  mainContent.appendChild(degradedBanner)
  const setDegradedBanner = (reason: string | undefined) => {
    if (reason) {
      dgTitle.textContent = t('degradedBanner')
      dgReason.textContent = reason
      degradedBanner.style.maxHeight = '56px'
      degradedBanner.style.opacity = '1'
      degradedBanner.classList.remove('pointer-events-none')
    } else {
      degradedBanner.style.maxHeight = '0px'
      degradedBanner.style.opacity = '0'
      degradedBanner.classList.add('pointer-events-none')
    }
  }

  // Upgrade capsule (binary hot restart): floats below the header during
  // the handover; owns ALL upgrading visuals so the disconnect banner
  // stays untouched. Mounts on the shell root, NOT mainContent: sidebar
  // toggling parks a translateX(0) on mainContent, and that lingering
  // transform is a stacking context that traps the fixed capsule under
  // the opaque z-60 settings sheet (restart is initiated FROM settings).
  const capsule = createUpgradeCapsule()
  root.appendChild(capsule.root)

  // chat-col is the stable hook the desktop shell CSS widens (index.css);
  // without the shell the max-w-2xl utility is the phone cap.
  const wrapper = createElement('div', 'chat-col mx-auto max-w-2xl py-4')

  const topSentinel = createElement('div', 'h-px')
  const messagesContainer = createElement('div', 'space-y-7')
  ;(messagesContainer.style as unknown as Record<string, string>).overflowAnchor = 'none'

  const bottomSentinel = createElement('div', 'h-px')
  ;(bottomSentinel.style as unknown as Record<string, string>).overflowAnchor = 'auto'

  wrapper.appendChild(topSentinel)
  wrapper.appendChild(messagesContainer)
  wrapper.appendChild(bottomSentinel)
  scroll.appendChild(wrapper)
  // Zero-message empty state: the transparent dual-theme brand mark (the
  // favicon artwork) + one headline, centered over the scroll area. Every
  // render path — session switch, history replay, compact — funnels through
  // messagesContainer childList, so one observer covers them all. The SVG
  // string is a compile-time constant (BUILTIN_GAMES rule): innerHTML is
  // safe for static markup only.
  const emptyState = createElement('div', 'empty-state')
  emptyState.setAttribute('data-empty-state', '')
  emptyState.innerHTML =
    '<svg viewBox="0 0 96 96" fill="none" aria-hidden="true">' +
    '<path d="M 66.4 29.6 A 26 26 0 1 0 74 48" stroke-width="10" stroke-linecap="round"/>' +
    '<circle cx="66" cy="44" r="7"/><circle cx="57" cy="42" r="5" opacity=".45"/>' +
    '<circle cx="48" cy="40" r="3.5" opacity=".22"/></svg>'
  const emptyHeadline = createElement('div', 'empty-headline')
  emptyHeadline.setAttribute('data-i18n', 'emptyHeadline')
  emptyHeadline.textContent = t('emptyHeadline')
  emptyState.appendChild(emptyHeadline)
  const syncEmptyState = () =>
    emptyState.classList.toggle('hidden', messagesContainer.childElementCount > 0)
  new MutationObserver(syncEmptyState).observe(messagesContainer, { childList: true })
  syncEmptyState()
  scroll.appendChild(emptyState)
  mainContent.appendChild(scroll)

  // Long-press share: dead on desktop — initShareMenu probes window.GBotShare
  // (Android shell only) and no-ops to a null handle without it. The armed
  // three-icon capsule is still text/user/error only; every other row's
  // live selection now floats the mini copy capsule instead of staying
  // fully native.
  const shareMenu = initShareMenu({
    host: mainContent,
    container: messagesContainer,
    getSource: (row, target) => {
      const m = messages.find((mm) => mm.domRoot === row)
      if (!m) return null
      return shareSourceFor(m, target)
    },
  })

  const inputBar = createInputBar({ connected: initial.connected })
  // The desktop bridge is live: the hold hint teaches the right Alt key.
  if (initial.nativeStt) inputBar.setHoldHintKeyboard(true)
  // One source of truth for the config frame's stt/tts flags: sttOK feeds
  // the input bar's hint/hold gate AND the keyboard arm rule; ttsOK gates
  // the voice page entry. Both are read late from closures below.
  let sttOK = true
  let ttsOK = true
  // composer-col is the stable hook the desktop shell CSS lifts the cap
  // from (index.css); mx-auto centers under a cap and is inert without one.
  inputBar.root.className = 'composer-col mx-auto px-5 pb-3 pt-1'
  inputBar.onThinkingSelect((effort) => conn.send({ type: 'thinking_switch', effort }))

  // Dictation session: one hold-to-talk press = one utterance over /ws/stt.
  // Text joins happen inside input_bar (it owns the textarea); the session
  // passes raw deltas through. ptt=true — the finger is the endpointer
  // (hold-to-talk); only the manual stop and the 60s cap can close a round.
  const sttSession = new SttSession({
    // Desktop bridge capture when main.ts probed one; else the APK bridges
    // when they exist (undefined on desktop/jsdom → the browser path is
    // untouched).
    deps: initial.nativeStt ?? nativeSttDeps(),
    ptt: true,
    // hold.active splits the routing: while the overlay owns the utterance,
    // deltas/partial/done go to the hold controller (streaming bar → direct
    // send or edit); otherwise the dictation paths write the textarea.
    onText: (txt) => (hold.active ? hold.appendDelta(txt) : inputBar.appendSttDelta(txt)),
    // rolling-batch partials replace the whole reading: into the overlay bar
    // while the hold owns the utterance, else straight into the input bar.
    onPartial: (txt) => {
      if (hold.active) hold.setPartial(txt)
      else inputBar.replaceSttSpan(txt)
    },
    onDone: (txt) => (hold.active ? hold.finishWithText(txt) : inputBar.commitSttUtterance(txt)),
    onListening: (on) => inputBar.setSttListening(on),
    onUtteranceStart: () => inputBar.beginSttUtterance(),
    onStatus: (m) => {
      // An error mid-hold closes the overlay (this also covers the stop()
      // 5s timeout, which reports through onStatus), paints the mic red,
      // and clears the pendingStart anchor — same as the dictation path.
      if (hold.active && m) hold.fail(m)
      inputBar.setSttStatus(m)
      if (m) inputBar.endSttUtterance()
    },
    getPromptTexts: () =>
      messages
        .slice(-10)
        .flatMap((m) =>
          m.blocks.filter((b) => b.kind === 'text').map((b) => (b as { text: string }).text),
        ),
  })
  // Hold-to-talk wiring. begin is gated on sttSession.active because a mic
  // rejection does not reject start() — it only fires onStatus; without the
  // gate a dead overlay would pop up with no capture behind it.
  const hold = createVoiceHold({
    // Direct-send rides the onSend pipeline so pending attachments (and
    // pasted text) travel with the dictation — the old bare sendUserMessage
    // silently dropped them. Upload-in-flight OR an existing draft degrades
    // to edit-into-bar: direct send carries only the dictation text, so both
    // would silently lose what is already there — join instead, and the
    // composer keeps everything for the user to send. Touch, APK and desktop
    // share this one code path.
    sendText: (t) => {
      if (inputBar.isUploading() || inputBar.textarea.value !== '') {
        inputBar.setInputText(joinSttText(inputBar.textarea.value, t))
        return
      }
      void onSend(t)
    },
    editIntoBar: (t) => {
      inputBar.setInputText(joinSttText(inputBar.textarea.value, t))
      inputBar.textarea.focus() // edit lands for review — caret must be there
    },
    endUtterance: () => inputBar.endSttUtterance(),
    openVoicePage: () => mountVoicePage(),
    // Read at arm/release time, not mount time: a config frame can flip tts
    // mid-hold (engine switch) and the overlay must honor it immediately.
    voicePageAvailable: () => ttsOK,
    stop: () => sttSession.stop(),
    teardown: () => sttSession.teardown(),
    status: (m) => inputBar.setSttStatus(m),
    level: () => sttSession.micRMS(),
    // The hold overlay's chips/smoke/bar confine to the chat column: the
    // desktop shell folds side panels at will, so the rect is measured per
    // mount, never cached. The SCROLL container, not the content wrapper —
    // the wrapper's rect is the whole conversation (top goes negative once
    // scrolled), the scroll box is the visible column.
    overlayBounds: () => scroll.getBoundingClientRect(),
  })
  // Shared hold-start race gate for the pointer and keyboard paths: begin is
  // gated on sttSession.active (a mic rejection only fires onStatus — without
  // the gate a dead overlay would pop up with no capture behind it), and the
  // overlay mounts only for the id/press that is still held after the async
  // start latency — a lifted finger or a different contact must not mount a
  // stranded overlay. A rejected start must not surface as an unhandled
  // rejection — log it; the visible failure surface is a follow-up.
  const startHoldSession = (
    origin: { x: number; y: number; pointerId: number },
    stillHeld: () => boolean,
  ): void => {
    if (sttSession.active) return
    void sttSession.start()
      .then(() => {
        if (sttSession.active && stillHeld()) hold.begin(origin)
      })
      .catch((e) => inputBar.setSttStatus(String(e)))
  }
  inputBar.onHoldTalk((origin) => {
    startHoldSession(origin, () => inputBar.holdPointerDownId() === origin.pointerId)
  })
  // Keyboard hold-to-talk: same hold state machine, synthesized pointer
  // events. canArm carries the overlay rules: the voice face (a live
  // conversation and dictation would fight over the mic) and a stt-off
  // config veto; the settings page deliberately does NOT: speaking does not
  // require closing it. The closures read those late-declared consts lazily, same shape as
  // onEscLayered below; keydown fires long after createChat returned.
  // The keyboard listeners live on window (survive DOM teardown), so the
  // instance's cleanup must detach them or a remount stacks handlers.
  const voiceKeys = attachVoiceKeys({
    textarea: inputBar.textarea,
    canArm: () => !voiceFace && sttOK,
    requestHold: (origin, stillHeld) => startHoldSession(origin, stillHeld),
    isHoldGesturing: () => hold.active,
  })

  // ── Voice face (second interaction surface, voice-ui plan) ─────────────
  // Entry: the hold overlay's armed-voice slide (up=cancel / left=this face /
  // right=edit). Pure show/hide, URL untouched — 10-28 ruling. The old mic
  // long-press entry and its stt+tts gate are gone (mic retired); the face
  // opens ungated now — a tts-less config renders the face but speech
  // playback fails.
  // Shared event→Block truth for the voice face: the controller reduces the
  // engine's think/tool events into it, the page renders it through the same
  // feed sink the task panel uses (user ruling: one pipeline, no per-face
  // rendering code).
  const voiceBlockStore = createEventBlockStore()
  const voiceController = createVoiceController({
    // Desktop bridge capture for the voice face's mic leg too (same
    // start-time probe decision as the dictation session above).
    sttDeps: initial.nativeStt,
    // The closure body runs on a mic final, long after sendUserMessage's const
    // initializes below (same TDZ shape as taskPanel's onStopJob).
    sendUtterance: (text: string) => sendUserMessage(text, [], { voice: true }),
    // Server text verbatim, same policy as appendError for a chat-level error.
    onTTSError: (message) => notifyCapsule(message, { durationMs: 6000 }),
    getPromptTexts: () =>
      messages
        .slice(-10)
        .flatMap((m) =>
          m.blocks.filter((b) => b.kind === 'text').map((b) => (b as { text: string }).text),
        ),
    currentSessionID: () => currentSessionID || undefined,
    onTeardown: () => closeVoiceFace(),
    blockStore: voiceBlockStore,
    onState: (s) => voiceFace?.setState(s),
    onPartial: (text) => voiceFace?.setPartial(text),
  })

  interface VoiceFaceHandle {
    setState(s: VoiceState): void
    setPartial(text: string): void
    destroy(): void
  }
  let voiceFace: VoiceFaceHandle | null = null

  const closeVoiceFace = (): void => {
    if (voiceFace) {
      const rootEl = document.getElementById('root')
      if (rootEl) {
        rootEl.removeAttribute('aria-hidden')
        rootEl.style.display = ''
      }
      document.body.style.overflow = ''
      voiceFace.destroy()
    }
    voiceController.teardown()
    voiceFace = null
  }

  // Mounts the page as a body-level sibling of #root and hides #root.
  // The AudioContext is created in controller.open() — the mount click's
  // own gesture (D8), warm before the first hold can produce TTS. The aura
  // canvas owns its draw loop; the page only needs the controller's live
  // RMS level.
  const mountVoicePage = (): void => {
    const page = createVoicePage({
      engineName: voiceEngineName,
      level: () => voiceController.level(),
      blocks: voiceBlockStore,
      onHold: (held) => voiceController.hold(held),
      onClose: () => closeVoiceFace(),
    })
    renderAvatarInto(page.root.querySelector('.voice-avatar') as HTMLElement, 'agent')
    document.body.appendChild(page.root)
    const rootEl = document.getElementById('root')
    if (rootEl) {
      rootEl.setAttribute('aria-hidden', 'true')
      rootEl.style.display = 'none'
    }
    // Fullscreen page owns the viewport: whatever the phone's dvh/inset
    // arithmetic does to the document box, the body itself never scrolls.
    // Phone WebView drag reported 2026-11-01 — desktop repros clean, so the
    // overflow source is device-side; one metrics line pins it when seen.
    document.body.style.overflow = 'hidden'
    console.debug(`[voice] doc metrics scrollH=${document.documentElement.scrollHeight} clientH=${document.documentElement.clientHeight} innerH=${window.innerHeight} vpH=${Math.round(page.root.getBoundingClientRect().height)}`)
    voiceFace = page
    voiceController.open({ autoListen: false })
  }

  const taskPanel = createTaskPanel({
    // conn is assigned below the panel construction; the closures only run
    // on user interaction, long after initialization.
    onStopJob: (jobID) => conn.send({ type: 'job_stop', jobID }),
  })

  const inputWrapper = createElement('div', 'absolute bottom-0 inset-x-0 z-10')
  inputWrapper.appendChild(inputBar.bubbles)
  inputWrapper.appendChild(inputBar.root)
  mainContent.appendChild(inputWrapper)
  mainContent.appendChild(taskPanel.root)

  const setStreaming = (s: boolean) => {
    streaming = s
    header.setStreaming(s)
    inputBar.setStreaming(s)
    sidebar.setStreaming(s)
  }

  root.appendChild(mainContent)

  root.appendChild(sidebar.root)
  root.appendChild(sidebar.overlay)

  // Persistent top sheet: survives resetAllState by design (closing it is a
  // purely manual action via its handle).
  const artifactSheet = createArtifactSheet({ onSelfClose: () => shellRef?.hostedSelfClosed() })
  root.appendChild(artifactSheet.root)

  // VNC console sheet — same persistence rule as the artifact sheet: it is
  // closed only through its own affordances, never by a session reset.
  const vncSheet = createVNCSheet({ onSelfClose: () => shellRef?.hostedSelfClosed() })
  root.appendChild(vncSheet.root)
  sidebar.onDeviceClick((device) => {
    if (shell.active()) shell.openSurface({ kind: 'vnc', device })
    else vncSheet.open(device)
  })

  // Settings page: full-screen overlay above everything (z-60). Closing the
  // sidebar first keeps the gear's tap from leaving both layers open. A
  // language switch swaps the page's text in place (see settings.ts) — no
  // rebuild, so panel state and scroll survive.
  const settingsPage = createSettingsPage({
    onSelfClose: () => shellRef?.hostedSelfClosed(),
    // A plugin flip (once its reload applied) changes the sidebar's live cards.
    onPluginsChanged: () => refreshNavLists(),
    // The settings-open check is one of the two badge sources (the other is
    // refreshNavLists's card-snapshot diff below); both funnel through the
    // same mirror so the sidebar count can never disagree with itself.
    onPluginUpdates: (updates) => {
      syncPluginUpdates(new Map(updates.map((u) => [u.name, u.uiHash])))
    },
    onPluginRefresh: (name, uiHash) => {
      refreshPluginCard(name, uiHash)
      pluginUpdates.delete(name)
      sidebar.setPluginUpdates([...pluginUpdates.keys()])
    },
  })
  root.appendChild(settingsPage.root)
  sidebar.onOpenSettings(() => {
    if (shell.active()) {
      shell.openSurface({ kind: 'settings' })
      return
    }
    sidebar.closeImmediate()
    settingsPage.open()
  })

  // The nav refresh triple, extracted from the sidebar onOpen flow so
  // desktop activation can run the same loads. Declared before the shell
  // block: onModeChange fires synchronously during shell construction (the
  // initial gate pass) and would hit the TDZ otherwise — the syncRows calls
  // inside the callbacks are safe because the fetches resolve later, after
  // `shell` exists. Every setter rebuilds its rows bare, so each rebuild is
  // followed by the shell re-applying the docked bar.
  const pluginUpdates = new Map<string, string>()
  const syncPluginUpdates = (updates: Map<string, string>) => {
    pluginUpdates.clear()
    for (const [name, hash] of updates) pluginUpdates.set(name, hash)
    sidebar.setPluginUpdates([...pluginUpdates.keys()])
  }
  const refreshArtifactsOnly = () => {
    // The promise is surfaced for the sidebar refresh button's spin state.
    return fetchArtifactList()
      .then((items) => {
        sidebar.setArtifacts(items)
        shell.syncRows()
      })
      .catch(() => {})
  }
  const refreshNavLists = () => {
    refreshArtifactsOnly()
    fetchRemoteDevices()
      .then((devices) => {
        sidebar.setRemoteDevices(devices)
        shell.syncRows()
      })
      .catch(() => {})
    fetchPluginList()
      .then((cards) => {
        sidebar.setPlugins(cards)
        // Mount-time snapshot diff: every card fetch is also an update check,
        // so the badge stays truthful without waiting for a Settings open.
        syncPluginUpdates(pluginUiUpdates(cards))
        shell.syncRows()
      })
      .catch(() => {})
  }

  // ── Desktop three-column shell: pane host + gate. Open-callback routing
  // below decides dock-vs-sheet per call; sheets keep their own internals.
  let shellRef: DesktopShellHandles | null = null
  const shell = createDesktopShell({
    chatRoot: root,
    mainEl: mainContent,
    vncSheet: { root: vncSheet.root, open: (d) => vncSheet.open(d), close: () => vncSheet.close() },
    artifactSheet: { root: artifactSheet.root, open: (n, o) => artifactSheet.open(n, o), close: () => artifactSheet.close() },
    settingsPage: { root: settingsPage.root, open: () => settingsPage.open(), close: () => settingsPage.close() },
    openPlugin: (card, o) => {
      void openPluginCard(card, o)
    },
    closePlugin: closePluginCard,
    onModeChange: (on) => {
      sidebar.setDesktop(on)
      if (on) refreshNavLists()
    },
  })
  shellRef = shell

  // ── Esc layered close: ONE document listener closes the topmost open
  // surface, one layer per press. Priority chain topmost-first: header
  // popovers → settings page. The artifact/games sheet is deliberately NOT
  // a layer (user ruling 2026-12-15): Esc inside the pane must not close
  // it — closing is click-only (X / scrim). The rail flyout is owned by
  // the sidebar's own Esc listener, which consumes the press
  // (stopImmediatePropagation) when it closes — the chain never sees a
  // flyout press, so no double-close.
  const onEscLayered = (e: KeyboardEvent) => {
    if (e.key !== 'Escape' || isImeKeyEvent(e)) return
    if (header.closeTopPopover()) return
    if (settingsPage.isOpen()) {
      settingsPage.close()
      return
    }
  }
  document.addEventListener('keydown', onEscLayered)

  // The pre-reload wuiHash check parks a marker in sessionStorage — the
  // only state surviving location.reload(); one marker buys one notice.
  // createUpgradeCapsule above has registered the handle by this point.
  if (sessionStorage.getItem('wuiAutoReloaded')) {
    sessionStorage.removeItem('wuiAutoReloaded')
    notifyCapsule(t('uiRefreshed'), { durationMs: 1000 })
  }

  // One gate for both entry points (message cards and sidebar rows): a
  // download-type name needs an explicit yes before the anchor click,
  // everything else previews in the sheet. Images are downloadable but
  // preview natively — the sheet bar's download chip is their affordance,
  // so they bypass the confirm.
  const openArtifact = async (name: string) => {
    if (isDownloadableArtifact(name) && !isImageArtifact(name)) {
      if (await confirmArtifactDownload(name)) downloadArtifact(name)
      return
    }
    // glTF is NOT forked: the same sheet hosts in the pane (CSS pins the
    // geometry); the phone path keeps the bottom sheet below.
    if (shell.active()) {
      shell.openSurface({ kind: 'artifact', name })
      return
    }
    artifactSheet.open(name)
  }
  // A chat card is "show me this", not a row: with the same artifact already
  // docked that means a reload (an Updated card invites exactly that), never
  // the row toggle. Rows route through openSurface above and keep it.
  const openArtifactFromCard = (name: string) => {
    const c = shell.current()
    if (c?.kind === 'artifact' && c.name === name) {
      artifactSheet.reload()
      return
    }
    void openArtifact(name)
  }

  // Live path and history replay share this derivation — replay has no
  // separate artifact logic.
  const appendArtifactCards = (blocks: Block[], content: HTMLElement) => {
    const writes = collectArtifactWrites(blocks)
    for (const w of writes) {
      content.appendChild(createArtifactCard(w, openArtifactFromCard))
    }
    // A new artifact on a desktop shell is one pane switch away — keep the
    // nav list honest when the directory it reads from just changed.
    if (writes.length > 0 && shell.active()) refreshArtifactsOnly()
  }

  const conn = getConnection()

  let dcDotTimer: ReturnType<typeof setTimeout> | null = null
  const stopDots = () => {
    if (dcDotTimer) { clearTimeout(dcDotTimer); dcDotTimer = null }
  }
  const startDots = () => {
    let dots = 1
    dcText.textContent = t('reconnecting')
    const tick = () => {
      dcDotTimer = null
      dots = (dots + 1) % 4
      dcText.textContent = t('reconnecting') + '.'.repeat(dots)
      dcDotTimer = setTimeout(tick, 1000)
    }
    dcDotTimer = setTimeout(tick, 1000)
  }
  let rollbackTimer: ReturnType<typeof setTimeout> | null = null
  const clearRollbackTimer = () => {
    if (rollbackTimer) { clearTimeout(rollbackTimer); rollbackTimer = null }
  }
  // The upgrade flow and generic notices share one capsule, so capsule
  // .active() cannot tell "upgrading" from "a notice is showing" — a fresh
  // page's first connect with the Refreshed notice up would otherwise be
  // misread as an upgrade recovery. This flag tracks the upgrade flow only.
  let capsuleUpgrading = false
  conn.onStateChange?.((cs) => {
    stopDots()
    if (cs === 'connected') {
      disconnectBanner.style.maxHeight = '0px'
      disconnectBanner.style.opacity = '0'
      disconnectBanner.style.cursor = 'default'
      disconnectBanner.classList.add('pointer-events-none')
      if (capsuleUpgrading) {
        capsuleUpgrading = false
        clearRollbackTimer()
        capsule.recovered()
        document.body.removeAttribute('data-upgrading')
        setStreamFreeze(messagesContainer, false)
      }
    } else if (cs === 'reconnecting') {
      // serveChatWS auto-takes-over on every (re)connect and replays
      // metadata without any client-sent switch, so the reconnect window
      // itself is a takeover window: start here, the replayed metadata
      // frame finishes it. The same holds for the 1012 upgrading branch.
      // The old connection's commit socket is going away: abort in-flight
      // uploads so they stop streaming into a dead endpoint.
      for (const ac of inflightUploads) ac.abort()
      takeoverBar.start()
      disconnectBanner.style.cursor = 'default'
      startDots()
      disconnectBanner.style.maxHeight = '40px'
      disconnectBanner.style.opacity = '1'
      disconnectBanner.classList.remove('pointer-events-none')
    } else if (cs === 'upgrading') {
      takeoverBar.start()
      // Same reasoning as 'reconnecting': the socket under any in-flight
      // upload is about to be replaced mid-restart.
      for (const ac of inflightUploads) ac.abort()
      // Capsule owns the visuals; the banner must not appear for a planned
      // restart. Rollback bail-out: if the socket never actually dropped,
      // the server answered our reconnect with the old process (the
      // upgrade failed) — 20 s of "upgrading" against a live socket means
      // nothing is happening.
      capsuleUpgrading = true
      capsule.enter()
      document.body.setAttribute('data-upgrading', '1')
      if (streaming) setStreamFreeze(messagesContainer, true)
      clearRollbackTimer()
      rollbackTimer = window.setTimeout(() => {
        rollbackTimer = null
        if (conn.connected) {
          capsuleUpgrading = false
          capsule.dismiss()
          document.body.removeAttribute('data-upgrading')
          setStreamFreeze(messagesContainer, false)
        }
      }, 20_000)
    } else {
      // Give-up (the binary never came back within 90 s): retire the
      // upgrading visuals — a frozen capsule reads as a hang — and fall
      // back to the ordinary retry banner.
      for (const ac of inflightUploads) ac.abort()
      if (capsuleUpgrading) {
        capsuleUpgrading = false
        capsule.dismiss()
        document.body.removeAttribute('data-upgrading')
        setStreamFreeze(messagesContainer, false)
      }
      // The reconnect window opened a takeover bar; closing it here beats
      // stranding the fill at the asymptote — the banner owns the failure
      // messaging, and a manual retry reopens the window on 'reconnecting'.
      takeoverBar.finish()
      dcText.textContent = t('reconnectFailed')
      disconnectBanner.style.cursor = 'pointer'
      disconnectBanner.style.maxHeight = '40px'
      disconnectBanner.style.opacity = '1'
      disconnectBanner.classList.remove('pointer-events-none')
    }
  })

  disconnectBanner.addEventListener('click', () => {
    // pointer-events-none already stops real hits on the hidden strip;
    // dispatched clicks bypass hit-testing, so the guard keeps them inert too.
    if (disconnectBanner.style.opacity !== '1') return
    conn.reconnect?.()
  })

  // Copy buttons stay per-wrapper (wireCopyButtons() after each
  // renderMarkdown call), not delegated: they only exist on fresh wrappers.

  let isNearBottom = true
  let lastScrollHeight = 0

  // Scroll-to-bottom floating button — blue glow + circular progress ring.
  const scrollBtnHandle = createFloatButton({
    position: 'center',
    label: t('backToBottom'),
    progressRing: { progressClassName: 'scroll-progress', backgroundClassName: 'scroll-ring' },
    innerIcon: 'scroll-to-bottom',
    onClick: () => {
      isNearBottom = true
      lastScrollHeight = 0
      scroll.scrollTo({ top: scroll.scrollHeight, behavior: 'smooth' })
      updateScrollBtn()
    },
  })
  const scrollBtn = scrollBtnHandle.root
  mainContent.appendChild(scrollBtn)

  const updateScrollBtn = () => {
    const maxScroll = scroll.scrollHeight - scroll.clientHeight
    const distFromBottom = maxScroll - scroll.scrollTop
    const near = distFromBottom < 120
    if (near !== isNearBottom) isNearBottom = near
    scrollBtn.classList.toggle('opacity-0', isNearBottom)
    scrollBtn.classList.toggle('pointer-events-none', isNearBottom)
    // Progress ring: 0 at bottom, full at top
    if (maxScroll > 0) {
      const progress = Math.min(distFromBottom / maxScroll, 1)
      scrollBtnHandle.setProgress(progress)
    }
    maybePrefetchHistory()
    autoFetchSubtrees()
  }

  // Prefetch when fewer than REMAINING_THRESHOLD messages are above the viewport.
  const REMAINING_THRESHOLD = 10
  function maybePrefetchHistory() {
    // Behind the voice face the chat tree is display:none — every layout
    // read is zero, so "how much is above the viewport" would answer 0
    // forever and each loaded page would self-feed the next fetch.
    if (voiceFace) return
    if (!hasMore || loadingMore || !nextCursor) return
    const scrollTop = scroll.scrollTop
    // Count messages above the viewport top. In jsdom offsetTop/offsetHeight
    // are always 0, so aboveCount=0 — which correctly triggers prefetch when
    // there are few messages (scrollTop=0 means at top).
    let aboveCount = 0
    for (const child of messagesContainer.children) {
      const el = child as HTMLElement
      if (el.offsetTop + el.offsetHeight >= scrollTop) break
      aboveCount++
    }
    if (aboveCount < REMAINING_THRESHOLD) {
      loadingMore = true
      expectedHistoryNonce = nextHistoryNonce()
      conn.send({ type: 'history_request', cursor: nextCursor, limit: 30, nonce: expectedHistoryNonce })
    }
  }

  // Auto continuation: a truncated block whose children-container top (the
  // old button seat — same geometry) sits within SUBTREE_AUTO_FETCH_PX of
  // the viewport top (either side) pulls its next page. The upper bound
  // matters as much as the lower: with only "top > -PX" a seam far below
  // the viewport would fire on every scroll. Tool entries are iterated, not
  // the DOM — a truncated block is necessarily running (tool_end clears
  // children before any later freeze), and tool_end's entry delete skips
  // folded blocks for free. The loop only writes pendingSubtree (via the
  // shared send gate), never toolEntries, so the iteration cannot break.
  const SUBTREE_AUTO_FETCH_PX = 300
  function autoFetchSubtrees() {
    for (const entry of toolEntries.values()) {
      const block = entry.pendingBlock
      if ((block.truncated ?? 0) <= 0 || !block.truncatedCursor) continue
      const top = entry.handles.childrenContainer.getBoundingClientRect().top
      if (top > -SUBTREE_AUTO_FETCH_PX && top < SUBTREE_AUTO_FETCH_PX) fireSubtreeFetch(block)
    }
  }

  scroll.addEventListener('scroll', updateScrollBtn, { passive: true })
  const scrollToBottom = () => {
    if (!isNearBottom) return
    const sh = scroll.scrollHeight
    if (sh === lastScrollHeight) return
    lastScrollHeight = sh
    scroll.scrollTop = sh
  }

  // Single observer: any DOM mutation in the messages container triggers
  // autoscroll and scroll-button update (progress ring follows streaming).
  const scrollObserver = new MutationObserver(() => {
    scrollToBottom()
    updateScrollBtn()
  })
  scrollObserver.observe(messagesContainer, { childList: true, subtree: true, characterData: true })

  const progressAnchor = (): Node | null => progressHandles?.root ?? null

  const cleanupStreamingRefs = () => {
    cancelStreamHydration()
    // Covers every non-finalize exit (appendError, resetAllState, next
    // query_start pre-clean); idempotent when finalize already stopped it.
    stopStatusSweep()
    if (refreshInterval !== null) {
      clearInterval(refreshInterval)
      refreshInterval = null
    }
    streamContainer = null
    toolEntries.clear()
    pendingSubtree.clear()
    currentTextDiv = null
    currentThinking = null
    tokenRate().reset()
    progressHandles = null
    pendingBlocks.length = 0
    pendingToolByID.clear()
    currentPendingText = null
    currentSubAgentTextDiv.clear()
    currentSubAgentThinking.clear()
  }

  const resetProgressUsage = () => {
    progressUsage = { inputTokens: 0, outputTokens: 0, cacheRead: 0, cacheCreation: 0 }
    pendingInputEstimate = 0
    committedToolCount = 0
    accumulatedThinkingMs = 0
    streamStartedAt = 0
    displayedIn = 0
    displayedOut = 0
  }

  const resetAllState = () => {
    cleanupStreamingRefs()
    resetProgressUsage()
    setStreaming(false)
    console.debug('[chat] resetAllState')
    queuedMsgs = []
    inputBar.setQueuedMsgs([])
    rewindAttachments = null
    for (const m of messages) m.domRoot.remove()
    messages.length = 0
    // Dividers are not tracked in messages[] (they aren't message roots) —
    // replaceChildren after detaching tracked roots clears any stragglers.
    messagesContainer.replaceChildren()
    lastUserAt = null
    lastDivAt = null
    nextCursor = ''
    hasMore = false
    loadingMore = false
    // The event buffer belongs to the aborted page round trip; the DOM is
    // cleared below, so buffered frames must not survive into the new view.
    // expectedHistoryNonce is deliberately NOT reset (see its declaration).
    pendingEvents = []
    pendingPageZero = false
    // The watermark marks the absorption point of a page served by this
    // process (0 = none); a reset view has no such page, and a leftover
    // value may belong to a pre-restart process — it would silently
    // swallow every frame of a new query.
    appliedPageSeq = 0
    isNearBottom = true
    lastScrollHeight = 0
    inputHistory.load([])
  }

  function finalizeRunningBlocks(blocks: Block[], aborted = false) {
    for (const b of blocks) {
      if (b.kind === 'tool') {
        if (b.state === 'running') {
          b.state = aborted ? 'error' : 'done'
          if (!b.timingNs) b.timingNs = (Date.now() - b.startedAt) * 1e6
          if (aborted && toolEntries.get(b.id)) {
            const entry = toolEntries.get(b.id)!
            finishTool(entry.handles, {
              isError: true,
              durationNs: b.timingNs,
              output: '',
            })
          }
        }
        if (b.children && b.children.length > 0) finalizeRunningBlocks(b.children, aborted)
      }
    }
  }

  function buildToolBlock(tu: {
    id: string
    name: string
    summary?: string
    input?: unknown
  }): ToolBlock {
    const base: ToolBlock = {
      kind: 'tool',
      id: tu.id,
      // Non-streaming providers deliver the full input on tool_start, so the
      // sub-agent type names the block at creation; streaming ones get it at
      // tool_run (see there).
      name: agentToolDisplayName(tu.name, tu.input),
      summary: tu.summary ?? '',
      state: 'running',
      timingNs: 0,
      displayOutput: '',
      startedAt: Date.now(),
      children: [],
    }
    // Non-streaming providers deliver the full input on tool_start; streaming
    // ones fill the brief in at tool_run.
    const brief = extractAgentBrief(tu.name, tu.input)
    if (brief) base.brief = brief
    return base
  }

  function pendingChildrenFor(parentID: string): Block[] | null {
    const parent = pendingToolByID.get(parentID)
    if (!parent) return null
    return parent.children
  }

  function subAgentContainer(parentID: string): HTMLElement | null {
    const entry = toolEntries.get(parentID)
    if (!entry) return null
    return appendToolChildrenContainer(entry.handles)
  }

  function maybeAutoExpandParent(parentID: string) {
    const entry = toolEntries.get(parentID)
    if (!entry) return
    if (entry.pendingBlock.state === 'running') {
      expandToolChildrenForRunning(entry.handles)
    }
  }

  function createThinkingEntry(): ThinkingEntry {
    const startedAt = Date.now()
    const temp = createElement('div')
    const { p, labelEl } = appendThinkingBlock(temp, startedAt)
    const wrap = temp.firstChild as HTMLElement
    temp.removeChild(wrap)
    const pendingBlock: Extract<Block, { kind: 'thinking' }> = {
      kind: 'thinking',
      id: '',
      text: '',
      durationNs: 0,
      active: true,
      startedAt,
    }
    return { p, labelEl, startedAt, pendingBlock }
  }

  function finalizeThinking(entry: ThinkingEntry) {
    if (entry.pendingBlock.text) writeThinkingText(entry.p, entry.pendingBlock.text)
    finishThinking(entry.p, entry.labelEl, entry.pendingBlock.durationNs)
  }

  // Interrupted finalize (query_end/error): what a thinking_end would have
  // done for every entry still active — main agent, sub-agents, and entries
  // registered by a hydration flush moments earlier. Idempotent: the first
  // call clears the registries, so a second call only sees new arrivals.
  function finalizeActiveThinking() {
    const finalize = (entry: ThinkingEntry) => {
      entry.pendingBlock.active = false
      if (!entry.pendingBlock.durationNs) {
        entry.pendingBlock.durationNs = (Date.now() - entry.startedAt) * 1e6
      }
      finalizeThinking(entry)
    }
    if (currentThinking) {
      finalize(currentThinking)
      currentThinking = null
    }
    currentSubAgentThinking.forEach(finalize)
    currentSubAgentThinking.clear()
  }

  function startNewTextBlock() {
    const block = {
      kind: 'text' as const,
      id: '',
      text: '',
    }
    pendingBlocks.push(block)
    currentPendingText = { block }
    // Stale sink guard: a new block must not morph into the previous block's
    // div. Sink mounts lazily from the text_delta path once the accumulated
    // text has real content: whitespace lead-ins ("model emits \n before a
    // tool batch") would otherwise leave an invisible empty div between tool
    // groups and permanently split the fold grouping.
    currentTextDiv = null
  }

  function setupStreaming() {
    if (!streamContainer) return
    // Late text deltas (text_delta before streamContainer mounted) wrote
    // directly into currentPendingText.block.text. Mount the DOM sink and
    // re-derive innerHTML from block.text so nothing is lost.
    if (currentPendingText && !currentTextDiv && currentPendingText.block.text.trim()) {
      // Same trim gate as the text_delta mount: a whitespace-only late-mount
      // would recreate the invisible empty div this design removes; a later
      // real delta self-heals through the mount path.
      currentTextDiv = appendTextBlock(streamContainer, progressAnchor())
      morphHtml(currentTextDiv, renderMarkdown(currentPendingText.block.text))
      wireCopyButtons(currentTextDiv)
    } else if (currentTextDiv && currentPendingText) {
      morphHtml(currentTextDiv, renderMarkdown(currentPendingText.block.text))
      wireCopyButtons(currentTextDiv)
    }
    // Late thinking deltas wrote into currentThinking.pendingBlock.text.
    // thinking_start only attaches the <p> when streamContainer is non-null;
    // if it arrived earlier the entry existed but its <p> was never mounted.
    // Mount it now so the reasoning text is visible.
    if (currentThinking) {
      const anchor = progressAnchor()
      if (anchor) streamContainer.insertBefore(currentThinking.p.parentElement!, anchor)
      else streamContainer.appendChild(currentThinking.p.parentElement!)
      writeThinkingStream(currentThinking.p, currentThinking.pendingBlock.text)
    }
    if (!progressHandles) {
      progressHandles = appendProgressBar(streamContainer)
    }
    // Seed the bar with the current usage; the interval animator owns ↑↓
    // from the first frame on (sync its state so it never re-animates a
    // value already on screen).
    setProgressBarUsage(progressHandles, {
      inputTokens: totalInputTarget(),
      outputTokens: progressUsage.outputTokens + tokenRate().localTokens(),
      cacheRead: 0,
      cacheCreation: 0,
    })
    // Sync the animator with the interval's display formula (ledger + wire
    // tokens for ↓), so it never re-animates or dips from what is on screen.
    displayedIn = totalInputTarget()
    displayedOut = progressUsage.outputTokens + tokenRate().localTokens()
    refreshInterval = window.setInterval(() => {
      // Self-heal orphaned intervals: once the streamed message's DOM left
      // the document (env teardown, session switch), the tick has no surface
      // left — kill the interval instead of drawing into a dead tree.
      if (!streamContainer?.isConnected) {
        if (refreshInterval !== null) {
          clearInterval(refreshInterval)
          refreshInterval = null
        }
        return
      }
      toolEntries.forEach((entry) => {
        if (entry.pendingBlock.state === 'running') {
          refreshToolDuration(entry.handles, entry.startedAt)
        }
      })
      if (currentThinking) {
        refreshThinkingLabel(currentThinking.labelEl, currentThinking.startedAt)
      }
      currentSubAgentThinking.forEach((entry) => {
        if (entry.pendingBlock.active) {
          refreshThinkingLabel(entry.labelEl, entry.startedAt)
        }
      })
      if (progressHandles) {
        const r = tokenRate().rate()
        refreshProgressBar(
          progressHandles,
          streamStartedAt,
          committedToolCount,
          progressUsage.outputTokens,
        )
        // The counters are animator-owned during streaming: each frame the
        // displayed values chase the targets proportionally (smooth climb,
        // TUI parity) instead of jumping on every event.
        const targetIn = totalInputTarget()
        const targetOut = progressUsage.outputTokens + tokenRate().localTokens()
        displayedIn = animateTokenValue(displayedIn, targetIn)
        displayedOut = animateTokenValue(displayedOut, targetOut)
        writeSweepChars(progressHandles.inEl, '↑' + formatTokenCount(displayedIn))
        // Live ↓output: authoritative usage-so-far plus wire tokens since the
        // last usage event, so the counter moves during streaming.
        writeSweepChars(progressHandles.outEl, '↓' + formatTokenCount(displayedOut))
        // null only while paused (tool execution): display 0.0 rather than
        // an em-dash (user preference — the dash reads as a visual glitch).
        writeSweepChars(progressHandles.rateEl, r !== null ? r.toFixed(1) + ' t/s' : '0.0 t/s')
      }
    }, 200)
  }

  function appendError(text: string) {
    const last = messages[messages.length - 1]
    if (last && last.role === 'assistant' && last.status === 'streaming') {
      last.error = text
      last.status = 'done'
      last.lastActivityAt = Date.now()
      last.contentDiv.appendChild(createNode('div', { className: errorBox(), text, attrs: { 'data-block-kind': 'error' } }))
    } else {
      const { outer, content } = buildShell('assistant')
      content.appendChild(createNode('div', { className: errorBox(), text, attrs: { 'data-block-kind': 'error' } }))
      const m: MessageState = {
        id: '',
        role: 'assistant',
        blocks: [],
        usage: { inputTokens: 0, outputTokens: 0, cacheRead: 0, cacheCreation: 0 },
        error: text,
        status: 'done',
        startedAt: Date.now(),
        lastActivityAt: Date.now(),
        domRoot: outer,
        contentDiv: content,
      }
      appendMsgWithDivider(messagesContainer, m.role, m.startedAt, outer)
      messages.push(m)
    }
    setStreaming(false)
    queuedMsgs = []
    inputBar.setQueuedMsgs([])
    cleanupStreamingRefs()
  }

  // Last user message's startedAt — the cursor for deciding whether to
  // insert a time divider before the NEXT user message. Only user turns
  // update this; assistant replies don't, so divider gaps measure
  // user-to-user (burst boundaries) instead of wall-clock adjacency.
  // Reset to null by resetAllState.
  // Two cursors, one timeline:
  //   lastUserAt  — previous user message (for first-message anchor check)
  //   lastDivAt   — previous divider (for the 15min wall-clock guarantee)
  // A divider fires before a user message when EITHER (a) lastUserAt is
  // null (first message anchor) OR (b) the wall-clock gap from lastDivAt
  // crosses 15min. Rule (b) guarantees a divider every 15min even when
  // user queries arrive closer together (e.g., three queries 8min apart
  // over 16min span → two dividers, not one). Assistant replies never
  // touch either cursor — they belong to the same burst.
  let lastUserAt: number | null = null
  let lastDivAt: number | null = null

  // appendMsgWithDivider inserts a time divider before `dom` when role is
  // 'user' AND (lastUserAt is null OR |startedAt - lastDivAt| >= 15min).
  // Absolute value so loadHistory (older) and streaming (newer) share the
  // same cursors. Assistant replies never trigger a divider.
  function appendMsgWithDivider(parent: Node, role: 'user' | 'assistant', startedAt: number, dom: HTMLElement) {
    if (role === 'user') {
      const shouldInsert = lastUserAt === null ||
        (lastDivAt !== null && Math.abs(startedAt - lastDivAt) >= 15 * 60 * 1000)
      if (shouldInsert) {
        // Label uses lastDivAt (not lastUserAt) so the cross-day / time-only
        // decision matches the 15min wall-clock rule that triggered the insert.
        const label = timeDividerLabel(lastDivAt, startedAt)
        if (label) {
          parent.appendChild(buildTimeDivider(label))
          lastDivAt = startedAt
        }
      }
      lastUserAt = startedAt
    }
    parent.appendChild(dom)
  }

  function loadHistory(msg: Extract<ServerMessage, { type: 'history' }>) {
    const prevScrollHeight = scroll.scrollHeight
    const prevScrollTop = scroll.scrollTop
    const before = messagesContainer.firstChild
    const wasEmpty = messages.length === 0
    const frag = createFragment()
    // loadHistory prepends OLDER messages. The single cursor lastUserAt
    // already tracks the previous user message regardless of direction —
    // loadHistory and streaming share it via abs-time-delta rule.

    let batch: HistoryChatMsg[] = []
    // The page's model entries, oldest→newest across ALL batches of this
    // call (compact boundaries flush mid-page). They are inserted as ONE
    // block after the final flush: this function prepends OLDER pages too,
    // so per-item placement at the tail would append old pages after new
    // ones, and per-item unshift would reverse the in-page order.
    const pageStates: MessageState[] = []
    const flushBatch = () => {
      if (batch.length === 0) return
      const chats = mapHistoryToChatMessages(batch)
      for (const chat of chats) {
        const { outer, content, runningTools } = renderCommittedMessageDOM(chat, appendArtifactCards)
        for (const rt of runningTools) {
          toolEntries.set(rt.id, {
            handles: rt.handles,
            startedAt: Date.now(),
            parentID: null,
            pendingBlock: rt.block,
          })
          pendingToolByID.set(rt.id, rt.block)
          knownToolIDs.add(rt.id)
        }
        if (runningTools.length > 0 && !streaming) {
          setStreaming(true)
          streamContainer = content
          if (streamStartedAt === 0) {
            streamStartedAt = Date.now()
          }
          setupStreaming()
          console.debug('[chat] initStreaming reason=loadHistory_runningTool streamContainer=' + !!streamContainer + ' progressHandles=' + !!progressHandles)
        }
        appendMsgWithDivider(frag, chat.role, chat.startedAt, outer)
        const m: MessageState = {
          id: chat.id,
          role: chat.role,
          blocks: chat.blocks,
          usage: chat.usage,
          error: chat.error,
          status: chat.status,
          startedAt: chat.startedAt,
          lastActivityAt: chat.startedAt,
          domRoot: outer,
          contentDiv: content,
        }
        pageStates.push(m)
      }
      batch = []
    }

    for (const h of msg.messages ?? []) {
      if (h.compactBoundary === true) {
        flushBatch()
        frag.appendChild(buildCompactDivider())
        continue
      }
      batch.push(h)
    }
    flushBatch()

    // One block insert keeps the array time-ordered (oldest→newest), the
    // same order as the DOM below — every tail read (slice(-10), streaming
    // shell lookups) then addresses the newest message.
    messages.unshift(...pageStates)
    messagesContainer.insertBefore(frag, before)
    // On first load, lastUserAt was advanced through the page and ended at
    // the newest user message (page is ASC). That's exactly what streaming
    // needs for the next user-send comparison — nothing to restore.
    nextCursor = msg.nextCursor
    hasMore = msg.hasMore
    loadingMore = false
    maybePrefetchHistory()
    if (wasEmpty) {
      scroll.scrollTop = scroll.scrollHeight
      isNearBottom = true
      lastScrollHeight = scroll.scrollHeight
      scrollBtn.classList.add('opacity-0', 'pointer-events-none')
    } else {
      requestAnimationFrame(() => {
        const delta = scroll.scrollHeight - prevScrollHeight
        scroll.scrollTop = prevScrollTop + delta
      })
    }
  }

  function initStreaming(reason: string) {
    const { outer, content } = buildShell('assistant')
    const m: MessageState = {
      ...newAssistantMessage(''),
      lastActivityAt: Date.now(),
      domRoot: outer,
      contentDiv: content,
    }
    appendMsgWithDivider(messagesContainer, m.role, m.startedAt, outer)
    messages.push(m)
    streamContainer = content
    if (streamStartedAt === 0) {
      streamStartedAt = Date.now()
    }
    setStreaming(true)
    setupStreaming()
    console.debug('[chat] initStreaming reason=' + reason + ' streamContainer=' + !!streamContainer + ' progressHandles=' + !!progressHandles)
  }

  function registerBlocksForStreamState(blocks: Block[], _parentID: string | null) {
    for (const b of blocks) {
      if (b.kind === 'tool') {
        pendingToolByID.set(b.id, b)
        knownToolIDs.add(b.id)
        if (b.children && b.children.length > 0) {
          registerBlocksForStreamState(b.children, b.id)
        }
      }
    }
  }

  // Snapshot hydration lives in components/stream_hydration (shared with the
  // jobs feed sink). The handle closes over chat's streaming refs; the scroll
  // hooks deliberately ignore the container param and read chat's own scroll
  // element — in chat the hydration container and the scroll element are
  // different nodes, and compensation must track the one the user scrolls.
  const streamHydration = createStreamHydration({
    container: () => streamContainer,
    anchor: () => progressHandles?.root ?? null,
    sink: liveSink,
    captureScroll: () => ({ top: scroll.scrollTop, height: scroll.scrollHeight }),
    restoreScroll: (prev) => {
      if (!isNearBottom) {
        scroll.scrollTop = prev.top + (scroll.scrollHeight - prev.height)
      }
    },
  })

  // Wrappers keep every historical call site (cleanupStreamingRefs,
  // query_end, engine-switch, streamState) unchanged.
  function cancelStreamHydration() {
    streamHydration.cancel()
  }

  // query_end / error keep the streaming DOM: flush the un-rendered backfill
  // synchronously so the snapshot stays complete, then close the hydration.
  function finishStreamHydration() {
    streamHydration.flush()
  }

  function renderStreamStateBlocks(blocks: Block[], onHydrated?: () => void) {
    if (!streamContainer) return
    pendingBlocks.length = 0
    pendingBlocks.push(...blocks)
    registerBlocksForStreamState(blocks, null)
    streamHydration.renderSnapshot(blocks, onHydrated)
  }

  // applyPage0 lands the unified tail page after metadata: committed rows
  // prepend, the frozen in-flight window hydrates through the snapshot path
  // (or busy alone builds the prefill shell), then buffered events replay
  // with the page's seq as the absorption watermark.
  function applyPage0(msg: Extract<ServerMessage, { type: 'history' }>) {
    loadHistory(msg)
    if (msg.stream && msg.stream.length > 0) {
      // Guard: loadHistory's runningTools path may have self-built a shell
      // from committed rows — a second one here would double-render.
      if (!streamContainer) initStreaming('page')
      renderStreamStateBlocks(msg.stream, () => takeoverBar.finish())
    } else if (msg.busy && !streamContainer) {
      initStreaming('page')
      takeoverBar.finish()
    } else {
      takeoverBar.finish()
    }
    appliedPageSeq = msg.seq ?? 0
    for (const buffered of pendingEvents) {
      if (buffered.type === 'event' && buffered.seq !== undefined && buffered.seq <= appliedPageSeq) {
        continue
      }
      handleServerMessage(buffered)
    }
    pendingEvents = []
  }

  // prependStreamBlocks lands an older page's in-flight window above the
  // live stream content (prefetch into a running turn's middle). A missing
  // container means query_end already folded the turn into committed rows —
  // the window belongs to that dead turn and is dropped.
  function prependStreamBlocks(blocks: Block[]) {
    if (!streamContainer) return
    const prevHeight = scroll.scrollHeight
    const prevTop = scroll.scrollTop
    registerBlocksForStreamState(blocks, null)
    pendingBlocks.unshift(...blocks)
    const frag = createFragment()
    // Cast mirrors stream_hydration's fragment usage: renderStreamBlock
    // only calls appendChild-style APIs on the parent.
    for (const b of blocks) renderStreamBlock(frag as unknown as HTMLElement, b, null, null, liveSink)
    streamContainer.insertBefore(frag, streamContainer.firstChild)
    if (!isNearBottom) {
      scroll.scrollTop = prevTop + (scroll.scrollHeight - prevHeight)
    }
  }

  function handleEvent(e: QueryEvent) {
    // Background-job events are owned by the jobs feed (single delivery):
    // the chat timeline shows only the launch card, whose name was settled
    // from the tool_use input at tool_start/tool_run. The job's tokens bill
    // to its completion notification <tokens>, not the mainline totals — the
    // server-side accumulateStats skips job-tagged usage the same way, so
    // live numbers and the takeover restore match instead of jumping.
    if (e.agent?.job_id) return
    switch (e.type) {
      case 'query_start': {
        if (e.agent) return
        // The cleanup below cancels an in-flight snapshot hydration without
        // firing its onDone — the bar's only completion path — so close the
        // switch window here instead. Idle-guarded: no-op outside a takeover.
        takeoverBar.finish()
        cleanupStreamingRefs()
        initStreaming('query_start')
        return
      }
      case 'turn_start': {
        // Sub-agent turn: the parent Agent block was named from the tool_use
        // input at creation; nothing to enrich here.
        if (e.agent) return
        // ↑input has no streaming phase to animate — the request is fixed
        // before the first token — so the turn's estimate stands in until
        // that turn's usage event replaces the billed sum.
        if (typeof e.input_estimate === 'number' && e.input_estimate > 0) {
          pendingInputEstimate = e.input_estimate
        }
        // The estimate is a target like any other: the interval animator
        // climbs to it (TUI parity — the visible climb is the point), and
        // the usage event snaps to the billed sum when it lands.
        if (streaming) {
          return
        }
        cleanupStreamingRefs()
        initStreaming('turn_start')
        return
      }
      case 'turn_end': {
        // Turn granularity of the tool_run clock-stop (TUI parity): after
        // the turn's last delta nothing flows until the next turn's first
        // delta re-arms, so without this the turn gap ages the sums and
        // dilutes the reading with non-generation wall time. Sub-agent
        // turns are interior to a parent Agent tool run and own no
        // main-meter boundary.
        if (e.agent) return
        tokenRate().pause()
        return
      }
      case 'query_end': {
        if (e.agent) return
        const wasAborted = !!e.aborted
        // The server owns the rewind decision (queue-aware, TS parity): only
        // mirror its rewind when it actually performed one. hasContent covers
        // the same turn into the commit path either way.
        const serverRewound = !!e.rewound
        console.debug('[chat] query_end aborted=' + wasAborted + ' rewound=' + serverRewound + ' rewound_text=' + (e.rewound_text ? 'yes' : 'no'))
        finalizeRunningBlocks(pendingBlocks, wasAborted)
        finalizeActiveThinking()

        if (wasAborted) {
          const last = messages[messages.length - 1]
          const hasContent =
            !!last &&
            last.role === 'assistant' &&
            pendingBlocks.some(
              (b) =>
                (b.kind === 'text' && b.text.trim()) ||
                b.kind === 'tool' ||
                b.kind === 'user',
            )

          if (hasContent || !serverRewound) {
            // COMMIT path: DOM stays. Either the turn produced something, or
            // the server kept the interrupted turn (queue non-empty — TS
            // parity: B runs next, A is not restored into the input).
            if (last && last.role === 'assistant') {
              // Drop empty text blocks: startNewTextBlock creates the div
              // eagerly and a text_start with no delta leaves a blank block
              // that the reload path never renders — keeping it would break
              // the per-block DOM↔model index pairing.
              last.blocks = pendingBlocks.filter((b) => b.kind !== 'text' || b.text.trim() !== '').slice()
              removeEmptyTextDivs(last.contentDiv)
              last.status = 'done'
              last.lastActivityAt = Date.now()
              appendArtifactCards(last.blocks, last.contentDiv)
            }
          } else {
            // REWIND path: no content. Remove the empty assistant shell +
            // restore the user's input text. Matches TUI tryAutoRewind.
            if (last && last.role === 'assistant') {
              last.domRoot.remove()
              messages.pop()
            }
            // Server-authoritative target: rewound_text names the exact
            // prompt the server rewound. Pop only a local user message
            // whose first text block matches — a stale-streaming queue
            // misroute, an observer tab, or a takeover snapshot can leave
            // the rewound prompt absent here, and popping "the last user
            // message" then removes an OLD answered turn. Empty/absent
            // rewound_text keeps the legacy last-user behavior.
            const rewoundText = typeof e.rewound_text === 'string' ? e.rewound_text : ''
            const isTarget = rewoundText !== ''
              ? (m: MessageState) => {
                  if (m.role !== 'user') return false
                  const tb = m.blocks.find((b) => b.kind === 'text') as { text?: string } | undefined
                  return tb?.text === rewoundText
                }
              : (m: MessageState) => m.role === 'user'
            const userMsg = [...messages].reverse().find(isTarget)
            if (userMsg) {
              const textBlock = userMsg.blocks.find(
                (b) => b.kind === 'text',
              ) as { text?: string } | undefined
              // Pop the prompt when there is anything to restore: text OR
              // attachments (an attachments-only prompt must not linger as
              // a ghost bubble).
              const attBlocks = userMsg.blocks.filter(
                (b) => b.kind === 'image' || b.kind === 'document',
              )
              if (rewoundText !== '' || textBlock?.text || attBlocks.length > 0) {
                userMsg.domRoot.remove()
                // Splice at the found index: the target is not necessarily
                // the array tail (pop would drop whatever landed after it).
                messages.splice(messages.indexOf(userMsg), 1)
                // Prefer the server payload (identical on match); the
                // textBlock fallback covers the legacy no-field path.
                const restoreText = rewoundText || textBlock?.text
                if (restoreText) {
                  inputBar.setInputText(stripVoiceMarker(restoreText))
                }
                // The popped prompt's attachments still live server-side
                // (engine history / media cache); ask the connector to
                // re-bind them under fresh upload ids so the chips re-send
                // without re-picking files. Stash the local-only metas
                // (blob-URL thumbnails, document names) for restore_result.
                if (attBlocks.length > 0) {
                  rewindAttachments = attBlocks.map((b) =>
                    b.kind === 'image'
                      ? { previewURL: b.src }
                      : { name: b.name, size: b.size },
                  )
                  conn.send({ type: 'restore_attachments' })
                }
              }
            } else if (rewoundText !== '') {
              // No local copy of the rewound prompt (queue misroute /
              // observer tab / takeover): touch no history — restoring the
              // text only keeps old turns intact and recovers the prompt.
              inputBar.setInputText(stripVoiceMarker(rewoundText))
            }
          }
        } else {
          // Normal completion: DOM stays as-is (markdown already rendered during streaming).
          const last = messages[messages.length - 1]
          if (last && last.role === 'assistant') {
            // Same empty-text filter as the abort COMMIT path — see there.
            last.blocks = pendingBlocks.filter((b) => b.kind !== 'text' || b.text.trim() !== '').slice()
            removeEmptyTextDivs(last.contentDiv)
            last.status = 'done'
            last.lastActivityAt = Date.now()
            appendArtifactCards(last.blocks, last.contentDiv)
          }
        }

        setStreaming(false)
        queuedMsgs = []
        inputBar.setQueuedMsgs([])
        // Finalize progress bar to static stats before cleanup nulls its refs.
        if (progressHandles) {
          const finalUsage = e.usage_event
            ? {
                inputTokens: e.usage_event.input_tokens,
                outputTokens: e.usage_event.output_tokens,
                cacheRead: e.usage_event.cache_read_input_tokens ?? 0,
                cacheCreation: e.usage_event.cache_creation_input_tokens ?? 0,
              }
            : progressUsage
          const streamMs = tokenRate().streamDurationMs()
          finalizeProgressBar(progressHandles, finalUsage,
            streamMs > 0 ? streamMs : (Date.now() - streamStartedAt),
            committedToolCount, accumulatedThinkingMs)
        }
        // Flush any in-flight snapshot hydration before cleanup: the
        // streaming DOM survives query_end (commit and abort-commit paths),
        // so the remaining backfill must land now, synchronously. On the
        // abort-rewind path the container is already detached; the
        // isConnected guard skips the wasted render but onDone still fires.
        finishStreamHydration()
        // The flush above just registered any active thinking from its
        // backfill through the live sink — finalize those too before the
        // refs are cleared, or their label/heartbeat freezes mid-flight.
        finalizeActiveThinking()
        cleanupStreamingRefs()
        resetProgressUsage()
        knownToolIDs.clear()
        if (isNearBottom) {
          scroll.scrollTop = scroll.scrollHeight
        }
        return
      }
      case 'thinking_start': {
        if (e.agent) {
          const parentID = e.agent.parent_tool_use_id
          const container = pendingChildrenFor(parentID)
          if (!container) return
          maybeAutoExpandParent(parentID)
          const domContainer = subAgentContainer(parentID)
          const entry: ThinkingEntry = createThinkingEntry()
          container.push(entry.pendingBlock)
          currentSubAgentThinking.set(parentID, entry)
          if (domContainer) {
            domContainer.appendChild(entry.p.parentElement!)
          }
          return
        }
        const entry = createThinkingEntry()
        pendingBlocks.push(entry.pendingBlock)
        currentThinking = entry
        if (streamContainer) {
          const anchor = progressAnchor()
          if (anchor)
            streamContainer.insertBefore(entry.p.parentElement!, anchor)
          else streamContainer.appendChild(entry.p.parentElement!)
        }
        return
      }
      case 'thinking_delta': {
        if (!e.thinking?.text) return
        if (e.agent) {
          const parentID = e.agent.parent_tool_use_id
          const entry = currentSubAgentThinking.get(parentID)
          if (!entry) {
            const container = pendingChildrenFor(parentID)
            const domContainer = subAgentContainer(parentID)
            if (!container || !domContainer) return
            maybeAutoExpandParent(parentID)
            const newEntry = createThinkingEntry()
            container.push(newEntry.pendingBlock)
            currentSubAgentThinking.set(parentID, newEntry)
            newEntry.pendingBlock.text += e.thinking.text
            tokenRate().add(e.thinking.text, e.tokens ?? 0)
            writeThinkingStream(newEntry.p, newEntry.pendingBlock.text)
            domContainer.appendChild(newEntry.p.parentElement!)
            return
          }
          entry.pendingBlock.text += e.thinking.text
          tokenRate().add(e.thinking.text, e.tokens ?? 0)
          writeThinkingStream(entry.p, entry.pendingBlock.text)
          return
        }
        if (!currentThinking) return
        currentThinking.pendingBlock.text += e.thinking.text
        tokenRate().add(e.thinking.text, e.tokens ?? 0)
        writeThinkingStream(currentThinking.p, currentThinking.pendingBlock.text)
        return
      }
      case 'thinking_end': {
        if (e.agent) {
          const parentID = e.agent.parent_tool_use_id
          const entry = currentSubAgentThinking.get(parentID)
          if (!entry) return
          entry.pendingBlock.active = false
          entry.pendingBlock.durationNs =
            e.thinking?.duration ?? entry.pendingBlock.durationNs
          accumulatedThinkingMs += Math.round(entry.pendingBlock.durationNs / 1e6)
          finalizeThinking(entry)
          currentSubAgentThinking.delete(parentID)
          return
        }
        if (!currentThinking) return
        const entry = currentThinking
        entry.pendingBlock.active = false
        entry.pendingBlock.durationNs =
          e.thinking?.duration ?? entry.pendingBlock.durationNs
        accumulatedThinkingMs += Math.round(entry.pendingBlock.durationNs / 1e6)
        finalizeThinking(entry)
        currentThinking = null
        return
      }
      case 'text_start': {
        if (e.agent) return
        startNewTextBlock()
        return
      }
      case 'text_delta': {
        if (!e.text) return
        if (e.agent) {
          tokenRate().add(e.text, e.tokens ?? 0)
          const parentID = e.agent.parent_tool_use_id
          const container = pendingChildrenFor(parentID)
          if (!container) return
          maybeAutoExpandParent(parentID)
          const domContainer = subAgentContainer(parentID)
          const last = container[container.length - 1]
          if (last && last.kind === 'text') {
            ;(last as { text: string }).text += e.text
          } else {
            const newBlock = {
              kind: 'text' as const,
              id: '',
              text: e.text,
            }
            container.push(newBlock)
            // Stale-sink guard mirrors the main path's currentTextDiv = null:
            // a deferred whitespace lead-in must not inherit the previous
            // block's div, or the next delta morphs over that narration.
            currentSubAgentTextDiv.delete(parentID)
            // Same lazy-sink rule as the main path: whitespace-only lead-ins
            // mount nothing until real content arrives.
            if (domContainer && e.text.trim()) {
              const div = appendTextBlock(domContainer)
              morphHtml(div, renderMarkdown(e.text))
              wireCopyButtons(div)
              currentSubAgentTextDiv.set(parentID, div)
            }
            return
          }
          if (domContainer) {
            let div = currentSubAgentTextDiv.get(parentID) ?? snapshotTextDivs.get(last)
            if (!div && (last as { text: string }).text.trim()) {
              div = appendTextBlock(domContainer)
              currentSubAgentTextDiv.set(parentID, div)
            }
            if (div) {
              morphHtml(div, renderMarkdown((last as { text: string }).text))
              wireCopyButtons(div)
            }
          }
          return
        }
        if (!currentPendingText) {
          const lastPending = pendingBlocks[pendingBlocks.length - 1]
          const resumeDiv = lastPending?.kind === 'text' ? snapshotTextDivs.get(lastPending) : undefined
          if (lastPending?.kind === 'text' && resumeDiv) {
            currentPendingText = { block: lastPending }
            currentTextDiv = resumeDiv
          } else {
            startNewTextBlock()
          }
        }
        if (currentPendingText) {
          currentPendingText.block.text += e.text
          tokenRate().add(e.text, e.tokens ?? 0)
          if (currentTextDiv) {
            morphHtml(currentTextDiv, renderMarkdown(currentPendingText.block.text))
      wireCopyButtons(currentTextDiv)
          } else if (streamContainer && currentPendingText.block.text.trim()) {
            // First mount waits for real content: a whitespace-only prefix
            // renders nothing and its empty div would split tool grouping.
            const anchor = progressHandles?.root ?? null
            currentTextDiv = appendTextBlock(streamContainer, anchor)
            morphHtml(currentTextDiv, renderMarkdown(currentPendingText.block.text))
      wireCopyButtons(currentTextDiv)
          }
        }
        return
      }
      case 'text_end': {
        return
      }
      case 'tool_start': {
        if (!e.tool_use) return
        const tu = e.tool_use
        if (e.agent) {
          const parentID = e.agent.parent_tool_use_id
          const container = pendingChildrenFor(parentID)
          if (!container) return
          maybeAutoExpandParent(parentID)
          committedToolCount++
          const domContainer = subAgentContainer(parentID)
          const block = buildToolBlock(tu)
          container.push(block)
          pendingToolByID.set(tu.id, block)
          if (domContainer) {
            const handles = appendToolBlock(
              domContainer,
              block.name,
              undefined,
              isCollapsibleBlock(block),
            )
            toolEntries.set(tu.id, {
              handles,
              startedAt: block.startedAt,
              parentID,
              pendingBlock: block,
            })
          }
          return
        }
        if (!streaming) {
          initStreaming('tool_start_fallback')
        }
        if (knownToolIDs.has(tu.id)) return
        knownToolIDs.add(tu.id)
        committedToolCount++
        currentPendingText = null
        currentTextDiv = null
        const block = buildToolBlock(tu)
        pendingBlocks.push(block)
        pendingToolByID.set(tu.id, block)
        if (streamContainer) {
          const handles = appendToolBlock(
            streamContainer,
            block.name,
            progressAnchor(),
            isCollapsibleBlock(block),
          )
          if (tu.summary) {
            setToolSummary(handles, tu.summary, block.name)
          }
          toolEntries.set(tu.id, {
            handles,
            startedAt: block.startedAt,
            parentID: null,
            pendingBlock: block,
          })
        }
        return
      }
      case 'tool_param_delta': {
        if (e.partial_input?.delta) tokenRate().add(e.partial_input.delta, e.tokens ?? 0)
        if (!e.partial_input || !e.partial_input.summary) return
        const targetId = e.partial_input.id
        const summary = e.partial_input.summary
        const entry = toolEntries.get(targetId)
        if (entry) setToolSummary(entry.handles, summary, entry.pendingBlock.name)
        const pending = pendingToolByID.get(targetId)
        if (pending) {
          pending.summary = summary
        }
        return
      }
      case 'tool_run': {
        // Execution boundary (omp end): params may still stream between
        // tool_start and here — those are generation tokens. From tool_run
        // until the next delta nothing flows, so the clock stops.
        tokenRate().pause()
        if (!e.tool_use) return
        const ruEntry = toolEntries.get(e.tool_use.id)
        if (!ruEntry) return
        // Streaming providers deliver the input here, at content_block_stop:
        // stamp the store block and patch the box into the DOM. Idempotent,
        // and identical for top-level and nested Agent blocks (both register
        // in toolEntries).
        const brief = extractAgentBrief(e.tool_use.name, e.tool_use.input)
        if (brief) {
          ruEntry.pendingBlock.brief = brief
          appendToolBrief(ruEntry.handles, brief)
        }
        // Same delivery split for the display name: a sub-agent type the
        // tool_start input lacked lands now, while the handle is still live —
        // tool_end (immediate for background spawns) has not retired it yet.
        // Idempotent: an already-named block (non-streaming tool_start) and a
        // non-Agent tool re-stamp the same string.
        ruEntry.pendingBlock.name = agentToolDisplayName(e.tool_use.name, e.tool_use.input)
        setToolName(ruEntry.handles, ruEntry.pendingBlock.name)
        return
      }
      case 'tool_output_delta': {
        if (!e.tool_result) return
        const targetId = e.tool_result.tool_use_id
        const output = e.tool_result.display_output ?? ''
        const entry = toolEntries.get(targetId)
        if (entry) {
          // Running output never expands the body (flicker: streaming output
          // grew and shrank the block mid-run). setToolOutput buffers it into
          // pendingOutput for a render-on-visible flush; Edit/Write expand on
          // finish via finishTool.
          setToolOutput(entry.handles, output)
        }
        const pending = pendingToolByID.get(targetId)
        if (pending) pending.displayOutput = output
        return
      }
      case 'tool_end': {
        if (!e.tool_result) return
        const tr = e.tool_result
        const entry = toolEntries.get(tr.tool_use_id)
        const durationNs = entry ? (Date.now() - entry.startedAt) * 1e6 : 0
        const output = tr.display_output ?? ''
        const pending = pendingToolByID.get(tr.tool_use_id)
        if (entry) {
          finishTool(entry.handles, {
            isError: !!tr.is_error,
            durationNs,
            output,
          })
        }
        if (pending) {
          pending.state = tr.is_error ? 'error' : 'done'
          // entry undefined (unrendered tool_end mid-backfill) → durationNs 0: cosmetic 0s stamp; backfill renders from state.
          pending.timingNs = durationNs
          pending.displayOutput = output
        }
        if (
          entry &&
          ((entry.pendingBlock.children && entry.pendingBlock.children.length > 0) ||
            (entry.pendingBlock.truncated ?? 0) > 0) &&
          entry.pendingBlock.state !== 'running'
        ) {
          collapseToolChildrenOnDone(entry.handles)
        }
        toolEntries.delete(tr.tool_use_id)
        return
      }
      case 'usage': {
        if (!e.usage_event) return
        const u = e.usage_event
        // The estimate stood in for this turn; its own billed usage replaces
        // it. Only main-engine usage may do that: a job/sub-agent usage event
        // bills into the same totals while the main turn is still in flight.
        if (!e.agent) pendingInputEstimate = 0
        progressUsage.inputTokens += u.input_tokens
        progressUsage.outputTokens += u.output_tokens
        progressUsage.cacheRead += u.cache_read_input_tokens ?? 0
        progressUsage.cacheCreation += u.cache_creation_input_tokens ?? 0
        // The ledger above is shared — sub-agent tokens bill the same totals
        // — but the guarded effects describe the main agent's own turn (the
        // progress-bar re-render below stays outside: it reads the shared
        // ledger). A sub-agent usage arriving mid-turn would flip the
        // context badge to its window, zero the main stream's local sum
        // (↓output dip) and stamp its usage onto the streaming main message.
        if (!e.agent) {
          // The billed count now covers the streamed deltas: drop the local
          // running sum so ↓output does not double-count them.
          tokenRate().reconcileLocal()
          // contextUsed = this turn's total tokens in context (not cumulative)
          const ctxUsed = u.input_tokens + (u.cache_read_input_tokens ?? 0) + (u.cache_creation_input_tokens ?? 0) + u.output_tokens
          header.setContext(ctxUsed, contextTotal)
          const last = messages[messages.length - 1]
          if (last && last.role === 'assistant' && last.status === 'streaming') {
            last.usage = {
              inputTokens: u.input_tokens,
              outputTokens: u.output_tokens,
              cacheRead: u.cache_read_input_tokens ?? 0,
              cacheCreation: u.cache_creation_input_tokens ?? 0,
            }
          }
        }
        // Authoritative billed totals: write immediately (the reconcile keeps
        // the animated sum continuous — billed replaces the wire tokens it
        // subsumes) and sync the animator to what is now on screen.
        if (progressHandles) {
          setProgressBarUsage(progressHandles, {
            inputTokens: totalInputTarget(),
            outputTokens: progressUsage.outputTokens + tokenRate().localTokens(),
            cacheRead: 0,
            cacheCreation: 0,
          })
          displayedIn = totalInputTarget()
          displayedOut = progressUsage.outputTokens + tokenRate().localTokens()
        }
        return
      }
      case 'retry_attempt':
        return
      case 'attachment': {
        const msg = (e as { message?: AttachmentEventMessage }).message
        const att = msg?.attachment
        if (!att) return
        const sourceUUID: string = att.source_uuid ?? ''
        // Prefer the full content blocks (current wire): attachments live only
        // there. Prompt is the fallback for servers/events predating content
        // blocks. Grouped rendering (joined text, then images, then documents)
        // matches renderUserMessage's visual convention.
        let text: string = ''
        const imageSrcs: string[] = []
        const docs: { name: string; mime?: string; size?: number }[] = []
        const msgContent = msg?.content
        if (msgContent && msgContent.length > 0) {
          for (const b of msgContent) {
            if (b.type === 'text' && b.text) {
              text += b.text
            } else if (b.type === 'image' && b.source?.media_type && b.source.data) {
              imageSrcs.push(`data:${b.source.media_type};base64,${b.source.data}`)
            } else if (b.type === 'document' && b.name) {
              docs.push({ name: b.name, mime: b.mime, size: b.size })
            }
          }
        } else {
          text = att.prompt ?? ''
        }
        if (!text && imageSrcs.length === 0 && docs.length === 0) return
        // A fired cron prompt is a system-originated scheduled event: origin
        // outranks mode, and the idle fire's event carries the bare prompt
        // with no envelope to sniff — re-wrap so the shared classifier path
        // renders the Reminder row live, streaming, and at commit.
        if (att.origin?.kind === 'cron') {
          text = cronReminderEnvelope(att.prompt ?? text)
        }
        // Drained job/message reminders ride EventAttachment with the
        // persisted envelope as content; render through the shared tool-row
        // path (renderStreamBlock sniffs the envelope into a Reminder row)
        // instead of a user echo. Reminder rows never touch the queued-pills
        // filter below — job/message items are never queued pills — so the
        // branch returns.
        const reminder = classifyReminderMessage(text)
        if (reminder) {
          // Agent-tagged completions surface only in the jobs feed's
          // parent-tool view (TUI parity) — the takeover snapshot nests them
          // under the parent tool, so a main-stream row here would show the
          // same event twice.
          if (e.agent) return
          const ts = msg?.timestamp ? Date.parse(msg.timestamp) : Date.now()
          if (streaming) {
            const block: Block = { kind: 'user', id: '', text, startedAt: ts }
            pendingBlocks.push(block)
            if (streamContainer) {
              renderStreamBlock(streamContainer, block, progressAnchor(), null, liveSink)
            }
          } else {
            const { outer, content } = buildShell('assistant')
            appendReminderRow(content, reminder, ts)
            const m: MessageState = {
              ...newUserMessage('', [{ kind: 'user', id: '', text, startedAt: ts }]),
              lastActivityAt: Date.now(),
              domRoot: outer,
              contentDiv: content,
            }
            appendMsgWithDivider(messagesContainer, m.role, ts, outer)
            messages.push(m)
          }
          return
        }
        // Queued-message events carry the reminder envelope in content; unwrap
        // to the original text and render the echo gray.
        const unwrapped = unwrapQueuedReminder(text)
        const echoText = unwrapped ?? text
        if (streaming) {
          if (echoText) {
            pendingBlocks.push({ kind: 'user', id: '', text: echoText })
            if (streamContainer) {
              appendQueuedMessageBlock(streamContainer, echoText, progressAnchor())
            }
          }
          for (const src of imageSrcs) {
            pendingBlocks.push({ kind: 'image', id: '', src })
            if (streamContainer) {
              appendUserAttachment(streamContainer, createAttachmentImage(src), progressAnchor(), true)
            }
          }
          for (const d of docs) {
            pendingBlocks.push({ kind: 'document', id: '', name: d.name, mime: d.mime, size: d.size })
            if (streamContainer) {
              appendUserAttachment(streamContainer, buildDocumentChip(d.name, d.size), progressAnchor())
            }
          }
        } else {
          const { outer, content } = buildShell('user')
          const blocks: Block[] = []
          if (echoText) {
            content.appendChild(unwrapped !== null ? createQueuedMessageTextSpan(echoText) : createUserTextSpan(echoText))
            blocks.push({ kind: 'text', id: '', text: echoText })
          }
          for (const src of imageSrcs) {
            content.appendChild(createAttachmentImage(src))
            blocks.push({ kind: 'image', id: '', src })
          }
          for (const d of docs) {
            content.appendChild(buildDocumentChip(d.name, d.size))
            blocks.push({ kind: 'document', id: '', name: d.name, mime: d.mime, size: d.size })
          }
          const m: MessageState = {
            ...newUserMessage('', blocks),
            lastActivityAt: Date.now(),
            domRoot: outer,
            contentDiv: content,
          }
          appendMsgWithDivider(messagesContainer, m.role, m.startedAt, outer)
          messages.push(m)
        }
        if (sourceUUID === '') return
        queuedMsgs = queuedMsgs.filter((m) => m.uuid !== sourceUUID)
        inputBar.setQueuedMsgs(queuedMsgs)
        return
      }
      default:
        return
    }
  }

  // renderUserMessage builds a user message DOM node carrying text + any
  // uploaded attachments (image thumbnails via blob URL or document chips)
  // and appends it to the messages container. Mirrors the pre-attachment
  // send path so users see their message immediately, before the WS round-trip.
  // uploaded is narrowed to non-paste kinds: paste refs are filtered out of
  // `files` in onSend and inlined into `text`, so they never reach here.
  const renderUserMessage = (
    text: string,
    uploaded: Exclude<AttachmentRef, { kind: 'paste' }>[],
  ) => {
    const { outer, content } = buildShell('user')
    // Populate the blocks array so abort-rewind / replay can recover the
    // text without parsing DOM. Image refs become image blocks (the DOM
    // <img> src stays the blob URL — same data URL after backend history
    // replay, but for live send we use the blob URL until page unload).
    const blocks: Block[] = []
    if (text) {
      content.appendChild(createUserTextSpan(text))
      blocks.push({ kind: 'text', id: '', text })
    }
    for (const ref of uploaded) {
      if (ref.kind === 'image') {
        // Blob URL is still alive (clearAttachments used keepSentBlobURLs).
        // The rendered DOM owns it now; browser GCs on page unload.
        const img = createElement('img', 'inline-block max-w-[200px] max-h-[200px] rounded-lg my-1 mr-1 align-top cursor-zoom-in')
        img.src = ref.previewURL
        img.alt = ref.file.name
        img.addEventListener('click', () => showImageLightbox(ref.previewURL))
        content.appendChild(img)
        blocks.push({ kind: 'image', id: '', src: ref.previewURL })
      } else {
        const span = createNode('span', {
          className: 'font-mono text-[12px] bg-ink2 text-t2 rounded-md px-2 py-1 mr-1',
          text: `[${ref.file.name}]`,
        })
        content.appendChild(span)
        blocks.push({ kind: 'document', id: '', name: ref.file.name, mime: ref.file.type, size: ref.file.size })
      }
    }
    const m: MessageState = {
      ...newUserMessage('', blocks),
      lastActivityAt: Date.now(),
      domRoot: outer,
      contentDiv: content,
    }
    appendMsgWithDivider(messagesContainer, m.role, m.startedAt, outer)
    messages.push(m)
  }

  // The single commit point for every user message — typed, spoken, or from a
  // future surface. Owns the client-side per-query bookkeeping (input history,
  // optimistic bubble or queued bubble) and the wire frame. Nothing else may
  // put a user message on the wire: a second path skips this state and the
  // timeline / busy flag desync from the engine.
  const sendUserMessage = (
    fullText: string,
    files: Exclude<AttachmentRef, { kind: 'paste' }>[] = [],
    opts?: { voice?: boolean },
  ): void => {
    inputHistory.add(fullText)
    const metas: AttachmentMeta[] = files.map((ref) => attachmentMeta(ref.file, ref.uploadedID!, ref.restoredSize))
    // The client already decided queued vs direct from its own streaming flag;
    // a server-side busy re-guess on a stale flag skips the attachment echo
    // and strands the message (enqueue forces unconditional server enqueue).
    const frame: { type: 'message' | 'enqueue'; text: string; attachments?: AttachmentMeta[]; voice?: boolean } = {
      type: streaming ? 'enqueue' : 'message',
      text: fullText,
    }
    if (metas.length > 0) frame.attachments = metas
    if (opts?.voice) frame.voice = true
    // The marker rides the rendered text so a live row and its replayed row are
    // byte-identical and the rewind matcher (rewound_text) matches for free.
    const shown = opts?.voice ? VOICE_MSG_MARKER + fullText : fullText
    if (streaming) {
      const entry: QueuedMsg = { uuid: '', text: shown }
      if (metas.length > 0) {
        entry.attachments = metas.map((a, i) => {
          const ref = files[i]
          return {
            name: a.name,
            mime: a.mime,
            size: a.size,
            previewURL: ref && ref.kind === 'image' ? ref.previewURL : undefined,
          }
        })
      }
      // The queued push runs BEFORE the wire frame: the 'queued' uuid ack is
      // asynchronous (server marshals + sends it after EnqueueAttachment), so
      // the uuid backfill can only pair with an entry that already exists.
      // removeAttachments (the caller's next step) never revokes blobs, so the
      // bubble's thumbnails stay alive.
      queuedMsgs = [...queuedMsgs, entry]
      inputBar.setQueuedMsgs(queuedMsgs)
      conn.send(frame)
      return
    }
    renderUserMessage(shown, files)
    conn.send(frame)
  }

  const onSend = async (text: string) => {
    const all = inputBar.getAttachments()
    const pastes = all.filter((r): r is Extract<AttachmentRef, { kind: 'paste' }> => r.kind === 'paste')
    const files = all.filter((r) => r.kind !== 'paste')

    // Inline paste text into the message body. Each paste is separated from
    // the preceding content by a blank line so the LLM can tell where the
    // user's typed message ends and the pasted block begins.
    let fullText = text
    for (const p of pastes) {
      fullText = fullText === '' ? p.text : fullText + '\n\n' + p.text
    }

    if (files.length === 0) {
      if (fullText.trim() === '' && pastes.length === 0) return
      sendUserMessage(fullText)
      inputBar.removeAttachments(all)
      return
    }

    // Two-phase commit path — upload files only (paste already inlined).
    // Paste MUST be filtered out before this loop: paste refs have no `file`,
    // so uploadAttachment would crash dereferencing ref.file. Uploads run
    // through a two-slot pool matching the server's upload sem; every file
    // is attempted, and each failure marks only its own chip.
    // The commit needs the socket anyway, so a doomed upload must not move
    // bytes: an offline connection fails every chip up front.
    if (!conn.connected) {
      // Restore on a microtask: onSubmit clears the textarea synchronously
      // right after this handler starts, so the draft restore (and the red
      // chips) must land after that wipe — same timing as the post-upload
      // failure path below.
      await Promise.resolve()
      inputBar.markAttachmentFailures(files)
      inputBar.setUploading(false)
      inputBar.setInputText(text)
      return
    }
    inputBar.setUploading(true)
    let anyFailed = false
    const pending = files.filter((ref) => !ref.uploadedID) // already staged server-side (retry path)
    await pooled(pending, uploadConcurrency, async (ref) => {
      // Same rule as the pre-flight check, applied to files still queued
      // when the socket drops mid-batch: mark them failed, post nothing.
      // (In-flight uploads are aborted separately via inflightUploads.)
      if (!conn.connected) {
        anyFailed = true
        inputBar.markAttachmentFailures([ref])
        return
      }
      const ac = new AbortController()
      inflightUploads.add(ac)
      try {
        const res = await uploadAttachment(ref.file, {
          signal: ac.signal,
          onProgress: (p) => inputBar.setAttachmentProgress(ref, p),
        })
        inputBar.setAttachmentProgress(ref, 1) // clears the bar; upload is done
        ref.uploadedID = res.id
      } catch {
        anyFailed = true
        inputBar.markAttachmentFailures([ref])
      } finally {
        inflightUploads.delete(ac)
      }
    })
    inputBar.setUploading(false)
    if (anyFailed) {
      // Restore the user's TYPED text (not fullText) — paste chips stay in
      // the strip so a retry re-inlines them. Matches existing restore semantics.
      inputBar.setInputText(text)
      return
    }
    // Commit only after every upload succeeded: a failed one must not pollute
    // history with a duplicate entry when the user retries (sendUserMessage
    // owns the inputHistory.add).
    sendUserMessage(fullText, files)
    inputBar.removeAttachments(all)
  }

  const onStop = () => {
    const t0 = performance.now()
    console.debug('[chat] onStop esc pressed at', t0)
    // Stop also kills any in-flight uploads: the user abandoned the turn, so
    // the bytes should stop moving and the chips turn red for retry.
    for (const ac of inflightUploads) ac.abort()
    conn.send({ type: 'stop' })
    console.debug('[chat] onStop stop sent, ws_buffered=' + (performance.now() - t0) + 'ms')
  }

  const onCancelQueued = () => {
    if (queuedMsgs.length === 0) return
    // Always go through the server: uuids may not have arrived yet (the
    // server assigns them asynchronously), and an empty list means pop-all,
    // which also prevents the server-side items from leaking into the next
    // turn. cancel_result carries the restored text AND re-staged
    // attachments.
    conn.send({
      type: 'cancel_queued',
      uuids: queuedMsgs.map((m) => m.uuid).filter((u) => u !== ''),
    })
  }

  inputBar.onSend(onSend)
  inputBar.onStop(onStop)
  inputBar.onCancelQueued(onCancelQueued)
  // onRetryAttachment re-runs uploadAttachment for a failed chip. On success
  // the ref's uploadedID is set so a subsequent onSend skips re-uploading it
  // (only the failed chip needed bytes on the wire).
  // A cancelled-queue restore builds a chip whose `file` is a zero-byte stub
  // (the real bytes live server-side under uploadedID, true length in
  // restoredSize). Re-uploading the stub would POST zero bytes and overwrite
  // a perfectly good id with the id of an empty document — retry's correct
  // answer for such a chip is "success, no request".
  // Paste refs never reach here at runtime: the retry button only renders
  // on `ref.failed === true` chips, and paste is filtered out of the upload
  // loop in onSend before any failure can be marked.
  inputBar.onRetryAttachment(async (ref) => {
    if (ref.kind === 'paste') return false
    if (ref.uploadedID) return true
    const ac = new AbortController()
    inflightUploads.add(ac)
    try {
      const res = await uploadAttachment(ref.file, {
        signal: ac.signal,
        onProgress: (p) => inputBar.setAttachmentProgress(ref, p),
      })
      inputBar.setAttachmentProgress(ref, 1)
      ref.uploadedID = res.id
      return true
    } catch {
      return false
    } finally {
      inflightUploads.delete(ac)
    }
  })
  inputBar.onHistoryUp((current) => {
    const r = inputHistory.up(current)
    return r.cursor === 'none' ? null : r.text
  })
  inputBar.onHistoryDown(() => {
    const r = inputHistory.down()
    return r.cursor === 'none' ? null : r.text
  })
  inputBar.onHistoryReset(() => {
    inputHistory.resetNav()
  })
  inputBar.onHistoryPicker(() => inputHistory.getAll())

  let currentSessionID = ''
  let voiceEngineName = ''

  // Boot snapshot of the served bundle's fingerprint (metadata connect
  // wuiHash). Daemon upgrades via tableflip/REUSEPORT keep the WS session
  // alive across the binary swap, so a changed hash on a later metadata
  // frame is the only signal that this page runs stale JS.
  let wuiHashSnapshot: string | undefined

  sidebar.onSessionClick((id) => {
    takeoverBar.start()
    conn.send({ type: 'session_switch', sessionID: id })
  })
  sidebar.onNewSession(() => {
    conn.send({ type: 'session_new' })
  })
  sidebar.onRename((id, title) => {
    conn.send({ type: 'session_rename', sessionID: id, title })
  })
  sidebar.onArtifactClick(openArtifact)
  // Deletions (per-row ✕ / clear-all) refresh through the same fetch the
  // sidebar-open flow uses, so setArtifacts re-renders from disk truth.
  sidebar.onClearArtifacts(() => {
    fetchArtifactList()
      .then((items) => {
        sidebar.setArtifacts(items)
        shell.syncRows()
      })
      .catch(() => {})
  })
  // Manual refresh: the list only refreshes on sidebar-open otherwise, so a
  // file that lands while the sidebar stays open stays invisible until now.
  sidebar.onRefreshArtifacts(() => {
    sidebar.setArtifactsRefreshing(true)
    refreshArtifactsOnly().finally(() => sidebar.setArtifactsRefreshing(false))
  })
  // The artifacts directory is the source of truth — refresh the list each
  // time the sidebar opens instead of tracking writes as state.
  sidebar.onOpen(refreshNavLists)
  sidebar.onPluginClick((card) => {
    if (shell.active()) shell.openSurface({ kind: 'plugin', card })
    else void openPluginCard(card)
  })
  // The header badge is the one-tap "refresh everything that's stale": one
  // stale plugin refreshes just that card, several refresh all of them.
  sidebar.onPluginUpdatesClick(() => {
    for (const [name, uiHash] of pluginUpdates) refreshPluginCard(name, uiHash)
    pluginUpdates.clear()
    sidebar.setPluginUpdates([])
  })

  let askEls: HTMLElement[] = []

  // Named so the page0 replay path can re-dispatch buffered frames through
  // the identical routing (buffer/drop logic included).
  const handleServerMessage = (msg: ServerMessage) => {
    switch (msg.type) {
      case 'metadata': {
        // The takeover bar is NOT finished here: it completes when the
        // snapshot finishes hydrating (or immediately, below, when there
        // is nothing to hydrate).
        const c = msg.connect
        // Bundle staleness check before state reset: on reload the rest of
        // this handler is wasted work. First frame per page lifetime only
        // records the baseline; an absent hash (older daemon) carries no
        // new information and never triggers a reload.
        if (c.wuiHash !== undefined) {
          if (wuiHashSnapshot === undefined) {
            wuiHashSnapshot = c.wuiHash
          } else if (c.wuiHash !== wuiHashSnapshot) {
            // Must land BEFORE reload(): the reloaded page boots fresh JS
            // with no memory of this decision, so sessionStorage is the
            // only channel to request the "refreshed" toast there.
            sessionStorage.setItem('wuiAutoReloaded', '1')
            location.reload()
            return
          }
        }
        // Flip the bucket pointer BEFORE resetAllState: the reset inside must
        // wipe the incoming engine's bucket (full-clear semantics — its first
        // stream after the switch meters from zero), not the outgoing one.
        activeEngineID = msg.engines.activeID
        sidebar.closeImmediate()
        header.setStatus(c.connected)
        header.setModel(c.model ?? '')
        header.hideContextBreakdown()
        inputBar.setConnected(c.connected)
        if (!c.connected) void sttSession.stop()
        resetAllState()
        if (c.inputHistory) inputHistory.load(c.inputHistory)
        taskPanel.setTasks([])
        // Unconditional clear mirrors setTasks([]) above: a metadata frame
        // for an engine whose jobs field is absent must not leak the
        // previous engine's view (A→B switch residue).
        taskPanel.setJobs([])
        scrollBtn.classList.add('opacity-0', 'pointer-events-none')
        if (c.sessionID) currentSessionID = c.sessionID
        voiceEngineName = c.engineName || c.agent || ''
        page0CacheKey = `${c.engineID ?? ''}/${c.sessionID ?? ''}`
        conn.send({ type: 'session_list_request' })

        header.setModels(msg.config.models, msg.config.current.provider, msg.config.current.model)
        lastEngines = { engines: msg.engines.engines, activeID: msg.engines.activeID }
        header.setEngines(msg.engines.engines, msg.engines.activeID)
        inputBar.setThinking(msg.config.thinking ?? 'auto')
        sttOK = !!msg.config.stt
        ttsOK = !!msg.config.tts
        inputBar.setSttAvailable(sttOK)
        setDegradedBanner(msg.config.degraded)
        if (msg.tasks) taskPanel.setTasks(msg.tasks.tasks)
        if (msg.jobs) {
          const hydrated = new Map<string, { blocks?: Block[]; tail?: string }>()
          const items = msg.jobs.jobs.map((j) => {
            const { blocks, tail, ...item } = j
            hydrated.set(j.id, { blocks, tail })
            return item
          })
          taskPanel.setJobs(items, hydrated)
        }
        // v2: metadata carries rev/busy instead of embedded history/snapshot.
        // Same rev on an idle engine → the cached tail page is still exact —
        // apply it without a round trip. Busy engines never short-circuit
        // (their tail page is stale the moment it is minted) and are never
        // cached. Otherwise request the page; its arrival (case 'history')
        // applies it and replays the buffered event frames.
        const cached = (!msg.busy && msg.rev !== undefined) ? page0Cache.get(page0CacheKey) : undefined
        if (cached && cached.rev === msg.rev) {
          pendingPageZero = false
          applyPage0({
            type: 'history',
            messages: cached.messages,
            stream: cached.stream,
            nextCursor: cached.nextCursor,
            hasMore: cached.hasMore,
          })
        } else {
          pendingPageZero = true
          expectedHistoryNonce = nextHistoryNonce()
          conn.send({ type: 'history_request', cursor: '', limit: 30, nonce: expectedHistoryNonce })
        }

        if (msg.queuedMsgs && msg.queuedMsgs.length > 0) {
          queuedMsgs = msg.queuedMsgs.map((m) => ({
            uuid: m.uuid,
            text: m.text,
            attachments: m.attachments,
          }))
          inputBar.setQueuedMsgs(queuedMsgs)
        }

        const s = msg.stats
        progressUsage = {
          inputTokens: s.usage?.input_tokens ?? s.usage?.InputTokens ?? 0,
          outputTokens: s.usage?.output_tokens ?? s.usage?.OutputTokens ?? 0,
          cacheRead: s.usage?.cache_read_input_tokens ?? s.usage?.CacheReadInputTokens ?? 0,
          cacheCreation: s.usage?.cache_creation_input_tokens ?? s.usage?.CacheCreationInputTokens ?? 0,
        }
        if (s.queryStartMs) streamStartedAt = s.queryStartMs
        committedToolCount = s.toolCount ?? 0
        accumulatedThinkingMs = s.thinkingMs ?? 0
        header.setContext(s.contextUsed ?? 0, s.contextTotal ?? 0)
        contextTotal = s.contextTotal ?? 0
        if (progressHandles) {
          setProgressBarUsage(progressHandles, progressUsage)
          // Snapshot resync snaps the animator (authoritative truth, no
          // re-animation of a number that just arrived).
          displayedIn = totalInputTarget()
          displayedOut = progressUsage.outputTokens + tokenRate().localTokens()
        }
        return
      }
      case 'streamState': {
        if (msg.blocks.length > 0) {
          if (!streamContainer) {
            initStreaming('streamState')
          }
          renderStreamStateBlocks(msg.blocks)
        }
        return
      }
      case 'connect_status':
        // engineID rides connect_status "so the frontend can track which
        // engine is active during a switch" (buildConnectStatus) — set it
        // before the reset below so the wipe lands on the incoming engine's
        // bucket, same ordering as the metadata handler.
        if (msg.engineID) activeEngineID = msg.engineID
        sidebar.closeImmediate()
        header.setStatus(msg.connected)
        header.setModel(msg.model ?? '')
        header.hideContextBreakdown()
        inputBar.setConnected(msg.connected)
        if (!msg.connected) void sttSession.stop()
    resetAllState()
    if (msg.sessionID && msg.sessionID !== currentSessionID) {
      // New session (sidebar new / session_new). resetAllState's reset()
      // above already wiped the meter (queries are metered independently),
      // so this clear() is the same wipe spelled at the session boundary —
      // kept as the explicit marker of that boundary.
      tokenRate().clear()
    }
    if (msg.inputHistory) inputHistory.load(msg.inputHistory)
        taskPanel.setTasks([])
        scrollBtn.classList.add('opacity-0', 'pointer-events-none')
        if (msg.sessionID) currentSessionID = msg.sessionID
        conn.send({ type: 'session_list_request' })
        return
      case 'stats':
        progressUsage = {
          inputTokens: msg.usage?.input_tokens ?? msg.usage?.InputTokens ?? 0,
          outputTokens: msg.usage?.output_tokens ?? msg.usage?.OutputTokens ?? 0,
          cacheRead: msg.usage?.cache_read_input_tokens ?? msg.usage?.CacheReadInputTokens ?? 0,
          cacheCreation: msg.usage?.cache_creation_input_tokens ?? msg.usage?.CacheCreationInputTokens ?? 0,
        }
        if (msg.queryStartMs) {
          streamStartedAt = msg.queryStartMs
        }
        committedToolCount = msg.toolCount ?? 0
        accumulatedThinkingMs = msg.thinkingMs ?? 0
        header.setContext(msg.contextUsed ?? 0, msg.contextTotal ?? 0)
        contextTotal = msg.contextTotal ?? 0
        if (progressHandles) {
          setProgressBarUsage(progressHandles, progressUsage)
          // Snapshot resync snaps the animator (authoritative truth, no
          // re-animation of a number that just arrived).
          displayedIn = totalInputTarget()
          displayedOut = progressUsage.outputTokens + tokenRate().localTokens()
        }
        return
      case 'config':
        header.setModels(msg.models, msg.current.provider, msg.current.model)
        inputBar.setThinking(msg.thinking ?? 'auto')
        sttOK = !!msg.stt
        ttsOK = !!msg.tts
        inputBar.setSttAvailable(sttOK)
        setDegradedBanner(msg.degraded)
        return
      case 'model_switched':
        contextTotal = msg.contextTotal
        header.setContext(msg.contextUsed, msg.contextTotal)
        inputBar.setThinking(msg.thinking ?? 'auto')
        return
      case 'queued': {
        const uuid = msg.uuid
        for (let i = 0; i < queuedMsgs.length; i++) {
          if (queuedMsgs[i].uuid === '') {
            queuedMsgs[i] = { ...queuedMsgs[i], uuid }
            inputBar.setQueuedMsgs(queuedMsgs)
            return
          }
        }
        return
      }
      case 'cancel_result': {
        // Capture local bubble metas BEFORE clearing: the server payload
        // carries fresh ids but image blocks lose filenames server-side,
        // and the blob-URL thumbnails only exist client-side.
        const localByUUID = new Map(queuedMsgs.filter((m) => m.uuid !== '').map((m) => [m.uuid, m]))
        queuedMsgs = []
        inputBar.setQueuedMsgs([])
        const restored = msg.restored as
          | { uuid?: string; text: string; attachments?: { id: string; name?: string; mime: string; size?: number }[] }[]
          | undefined
        if (restored && restored.length > 0) {
          // Per-entry strip: the server's restored text carries the voice
          // marker, and the next send re-prefixes it — joined raw, two
          // restored prompts would re-send as "[voice] [voice] …".
          const joined = restored.map((m) => stripVoiceMarker(m.text)).filter(Boolean).join('\n')
          if (joined) inputBar.appendQueuedText(joined)
          for (const m of restored) {
            const local = m.uuid ? localByUUID.get(m.uuid) : undefined
            for (let i = 0; i < (m.attachments ?? []).length; i++) {
              const att = m.attachments![i]
              const lm = local?.attachments?.[i]
              inputBar.addRestoredAttachment({
                id: att.id,
                mime: att.mime,
                name: att.name || lm?.name,
                size: att.size ?? lm?.size,
                previewURL: lm?.previewURL,
              })
            }
          }
        }
        return
      }
      case 'restore_result': {
        // Server entries align BY INDEX with the rewind stash (both follow
        // the prompt's block order). Image entries carry no filename
        // server-side and the blob-URL thumbnail only exists client-side,
        // so the local metas fill the gaps before staging the chips.
        if (!rewindAttachments) return
        const atts = msg.attachments ?? []
        for (let i = 0; i < atts.length; i++) {
          const local = rewindAttachments[i]
          inputBar.addRestoredAttachment({
            id: atts[i].id,
            mime: atts[i].mime,
            name: atts[i].name || local?.name,
            size: atts[i].size ?? local?.size,
            previewURL: local?.previewURL,
          })
        }
        rewindAttachments = null
        return
      }
      case 'history': {
        // Stale-frame gate: a page echoing a different nonce was minted for
        // a superseded connection's request — drop it whole, keeping this
        // client's pending state for its own in-flight response.
        if (msg.nonce !== undefined && msg.nonce !== expectedHistoryNonce) return
        if (pendingPageZero) {
          pendingPageZero = false
          if (!msg.busy && msg.rev !== undefined) {
            page0Cache.delete(page0CacheKey)
            page0Cache.set(page0CacheKey, {
              rev: msg.rev,
              messages: msg.messages,
              stream: msg.stream,
              nextCursor: msg.nextCursor,
              hasMore: msg.hasMore,
            })
            if (page0Cache.size > PAGE0_CACHE_MAX) {
              page0Cache.delete(page0Cache.keys().next().value as string)
            }
          }
          applyPage0(msg)
        } else {
          loadHistory(msg)
          if (msg.stream && msg.stream.length > 0) prependStreamBlocks(msg.stream)
        }
        return
      }
      case 'subtree_page': {
        // Not buffered through pendingEvents: pendingPageZero implies the
        // DOM is being rebuilt and pendingSubtree was cleared with the
        // streaming refs — a frame from the old view drops at this lookup.
        if (typeof msg.nonce !== 'number') return
        const entry = pendingSubtree.get(msg.nonce)
        if (!entry) return
        pendingSubtree.delete(msg.nonce)
        if (msg.stale) {
          // Generation moved on — the anchor will never match again. Clearing
          // the cursor permanently closes the send gate (truncated stays: the
          // tool_end fold condition still needs it).
          const parent = pendingToolByID.get(msg.blockID)
          if (parent) parent.truncatedCursor = undefined
          return
        }
        const parent = pendingToolByID.get(msg.blockID)
        const container = subAgentContainer(msg.blockID)
        if (!parent || !container) {
          // tool_end/query_end already folded the card: nowhere to prepend.
          return
        }
        const seen = new Set<string>()
        for (const c of parent.children) {
          if (c.kind === 'tool') seen.add(c.id)
        }
        const kept = (msg.children ?? []).filter((b) => !(b.kind === 'tool' && seen.has(b.id)))
        // Text seam fallback: correct anchor math never overlaps, so an
        // identical text block at the seam is a double-apply bug — keep one.
        if (kept.length > 0 && parent.children.length > 0) {
          const lastKept = kept[kept.length - 1]
          const firstExisting = parent.children[0]
          if (lastKept.kind === 'text' && firstExisting.kind === 'text' && lastKept.text === firstExisting.text) {
            kept.pop()
          }
        }
        parent.children.unshift(...kept)
        // Anchor advance writes the same object the send gate reads — the
        // next fetch sends msg.nextAnchor, not the stale cursor.
        parent.truncated = msg.remaining
        parent.truncatedCursor = msg.nextAnchor
        registerBlocksForStreamState(kept, msg.blockID)
        const prevHeight = scroll.scrollHeight
        const prevTop = scroll.scrollTop
        const frag = createFragment()
        for (const b of kept) renderStreamBlock(frag as unknown as HTMLElement, b, null, msg.blockID, liveSink)
        container.insertBefore(frag, container.firstChild)
        if (!isNearBottom) {
          scroll.scrollTop = prevTop + (scroll.scrollHeight - prevHeight)
        }
        // No auto-chain here: refiring on arrival pulled every truncated
        // group to full size at once and takeover on large sessions froze.
        // Continuation stays demand-driven — the scroll hook (±300px seam)
        // fetches the next page only for groups the user is looking at.
        return
      }
      case 'error':
        // Scoped errors belong to a specific handler (engine_delete), not
        // the chat stream: they must not tear down streaming state — only
        // toast the refusal and re-render the picker from the last known
        // list (a rejected delete collapsed its row optimistically).
        if (msg.scope === 'engine_delete') {
          notifyCapsule(t('engineDeleteFailed') + msg.message, { durationMs: 4000 })
          if (lastEngines) header.setEngines(lastEngines.engines, lastEngines.activeID)
          return
        }
        // Rename is not applied optimistically (the row keeps the old name
        // until the receipt's engine_list lands), so a rejection only needs
        // the toast — no picker restore.
        if (msg.scope === 'engine_rename') {
          notifyCapsule(t('engineRenameFailed') + msg.message, { durationMs: 4000 })
          return
        }
        // A failed switch must not strand the bar at the asymptote: the
        // server answers e.g. an unknown engine with an error frame
        // instead of metadata. Idle-guarded, so unrelated errors no-op.
        takeoverBar.finish()
        // Error boxes attach to the surviving streaming message, so an
        // in-flight hydration must flush before the box is appended.
        finishStreamHydration()
        // appendError clears the streaming refs outright — active thinking
        // must finalize first or its label/heartbeat freezes mid-flight.
        finalizeActiveThinking()
        appendError(msg.message)
        return
      case 'ask': {
        const a = createAsk(msg, (payload) => {
          conn.send({ type: 'ask_response', id: msg.id, ...payload })
          a.close()
          askEls = askEls.filter((el) => el !== a.root)
        })
        messagesContainer.appendChild(a.root)
        askEls.push(a.root)
        return
      }
      case 'event':
        // Page0 pending: buffer the whole frame (jobs store included — one
        // page RTT of delay is harmless). The page rebuilds the DOM from a
        // frozen view; applying deltas around it would double or drop text.
        if (pendingPageZero) {
          pendingEvents.push(msg)
          return
        }
        // Live late frame: its effect is already inside the applied page
        // (the freeze numbered below the page's seq). Frames without a seq
        // (test injections, legacy fixtures) always pass.
        if (msg.seq !== undefined && appliedPageSeq !== 0 && msg.seq <= appliedPageSeq) {
          return
        }
        handleEvent(msg.event)
        // Background-agent feeds accumulate in the jobs store in parallel
        // with chat rendering; routing drops events that belong to no job.
        taskPanel.jobsStore.applyEvent(msg.event)
        return
      case 'task_list':
        taskPanel.setTasks(msg.tasks)
        return
      case 'job_list':
        taskPanel.setJobs(msg.jobs)
        return
      case 'job_output':
        taskPanel.jobsStore.applyOutput(msg.jobID, msg.tail)
        return
      case 'engine_list':
        lastEngines = { engines: msg.engines, activeID: msg.activeID }
        header.setEngines(msg.engines, msg.activeID)
        return
      case 'session_list':
        sidebar.setSessions(msg.sessions, currentSessionID)
        return
      case 'context_breakdown':
        if (msg.totalTokens === 0) {
          header.setContextBreakdown(null)
        } else {
          header.setContextBreakdown(msg)
        }
        return
      case 'quota_result':
        for (const entry of msg.entries) {
          header.setQuota(entry.provider, entry.quota)
        }
        return
    }
  }

  const unsubscribe = conn.subscribe(handleServerMessage)

  const cleanup = () => {
    unsubscribe()
    shareMenu?.destroy()
    // The sweep ticker must die with the instance even when no streaming
    // path ever ran cleanupStreamingRefs (a bare mount + query_start race).
    stopStatusSweep()
    if (refreshInterval !== null) clearInterval(refreshInterval)
    document.removeEventListener('keydown', onEscLayered)
    voiceKeys.detach()
  }

  const lastMessageUsage = () => {
    const last = messages[messages.length - 1]
    return last ? last.usage : undefined
  }

  return { root, scrollEl: scroll, inputBar, jobsStore: taskPanel.jobsStore, lastMessageUsage, cleanup }
}
