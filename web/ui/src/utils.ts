// Mirrors pkg/utils/duration.go:10. Input is SECONDS (caller converts ns).
// <1s: "0.3s", 1-59s: "Xs", 60s-59m: "Xm Ys", >=1h: "Xh Ym Zs".
import { popupPanel, anchoredPopup } from './styles/recipes'
import type { Block } from './model'
import { createElement } from './dom'

// Mirrors pkg/wui connector.go agentBriefFromInput: the brief box shows the
// orchestrator's prompt verbatim, capped at 16384 characters with an "..."
// suffix so live store, server snapshot and history replay stay identical
// (Go truncates by runes; the spread handles surrogate pairs at the seam).
export function extractAgentBrief(name: string, input: unknown): string {
  if (name !== 'Agent' || input === null || typeof input !== 'object') return ''
  const prompt = (input as { prompt?: unknown }).prompt
  if (typeof prompt !== 'string' || prompt === '') return ''
  if (prompt.length <= 16384) return prompt
  const chars = [...prompt]
  if (chars.length <= 16384) return prompt
  return chars.slice(0, 16384).join('') + '...'
}
// Mirrors pkg/wui connector.go agentTypeFromInput for well-formed input: the
// Agent block's display name carries the sub-agent type read from the
// tool_use input, so the live block, the server snapshot and history replay
// agree from creation. The name must never depend on a later child event: a
// background spawn's turn_start lands after the parent's tool_end already
// retired its DOM handle. (Go decodes the whole AgentInput struct, so an
// input with a malformed sibling field stays plain there; here only
// subagent_type is read.)
export function agentToolDisplayName(name: string, input: unknown): string {
  if (name !== 'Agent' || input === null || typeof input !== 'object') return name
  const type = (input as { subagent_type?: unknown }).subagent_type
  if (typeof type !== 'string' || type === '' || type === 'fork') return name
  return name + ' ' + type
}

export function formatDuration(seconds: number): string {
  const s = Math.floor(seconds)
  if (s < 1) {
    return seconds.toFixed(1) + 's'
  }
  if (s < 60) {
    return s + 's'
  }
  if (s < 3600) {
    const m = Math.floor(s / 60)
    const sec = s % 60
    return m + 'm ' + sec + 's'
  }
  const h = Math.floor(s / 3600)
  const m = Math.floor((s % 3600) / 60)
  const sec = s % 60
  return h + 'h ' + m + 'm ' + sec + 's'
}

// Mirrors pkg/utils/token.go FormatTokenCount. Base 1024.
// <1000: raw, >=1k: "1.2k", >=1M: "2.3M", >=1G: "4.5G".
export function formatTokenCount(n: number): string {
  if (n < 1000) {
    return String(n)
  }
  if (n < 1024 * 1024) {
    return (n / 1024).toFixed(1) + 'k'
  }
  if (n < 1024 * 1024 * 1024) {
    return (n / (1024 * 1024)).toFixed(1) + 'M'
  }
  return (n / (1024 * 1024 * 1024)).toFixed(1) + 'G'
}
// Moves displayed toward target by one 200ms frame; the step is a tenth of
// the gap (floor 1), so any burst converges in ~1s instead of jumping or
// crawling at a fixed step. Twin of pkg/tui/format.go animateTokenValue —
// keep the two in sync (TUI parity for the usage counters).
export function animateTokenValue(displayed: number, target: number): number {
  if (displayed >= target) {
    return target
  }
  const step = Math.max(Math.ceil((target - displayed) / 10), 1)
  return Math.min(displayed + step, target)
}

// Formats a duration given a nanosecond value (toolOutput prefix-parse, thinking.duration).
export function formatDurationNs(nanos: number): string {
  if (!nanos || nanos <= 0) return '0s'
  return formatDuration(nanos / 1e9)
}

// Mirrors pkg/tool/render.go StripANSI: removes ANSI escape sequences so the
// web frontend can re-style displayOutput independently of terminal colors.
export function stripAnsi(s: string): string {
  // eslint-disable-next-line no-control-regex
  return s.replace(/\x1b\[[0-9;]*[a-zA-Z]/g, '')
}

// Extracts the [Tool spent Xs] prefix that pkg/engine/runTools.go:prependDuration
// adds to tool_result Output JSON. Returns the duration in nanoseconds, or 0 if
// no prefix is present. Mirrors renderToolOutput in pkg/wui/connector.go.
//
// Handles both string form (legacy: JSON-encoded string) and array form
// (current: [{type:"text",text:"[Tool spent Xs]..."}]). Legacy string-form
// branch stays for any persisted sessions that reach the frontend unchanged.
export function parseDurationFromOutput(output: unknown): number {
	if (typeof output !== 'string') return 0
	let s = output
	try {
		const decoded = JSON.parse(s)
		if (Array.isArray(decoded)) {
			// Array form: find first text block.
			const textBlock = decoded.find(
				(b: { type?: string; text?: string }) => b?.type === 'text' && typeof b.text === 'string'
			) as { text: string } | undefined
			if (!textBlock) return 0
			s = textBlock.text
		} else if (typeof decoded === 'string') {
			s = decoded
		}
	} catch {
		// Not JSON — try the raw string (defensive; should not normally happen).
	}
	const prefix = '[Tool spent '
	if (!s.startsWith(prefix)) return 0
	const closeBracket = s.indexOf(']', prefix.length)
	if (closeBracket < 0) return 0
	const inner = s.slice(prefix.length, closeBracket)
	const numPart = inner.replace(/s$/, '')
	const sec = parseFloat(numPart)
	if (isNaN(sec)) return 0
	return sec * 1e9
}

// The name list is the single source of truth for collapse on both UIs (the
// TUI keeps a hand-synced copy in pkg/tui/components.go); the wire carries no
// collapse signal. Bash is deliberately in: consecutive commands read as one
// batch. Unknown / custom / MCP names stay standalone blocks.
const COLLAPSIBLE_TOOL_NAMES = new Set(['Read', 'Grep', 'Glob', 'Lsp', 'Web', 'Task', 'Repl', 'Bash', 'Edit', 'Write'])

export function isCollapsibleToolName(name: string): boolean {
  return COLLAPSIBLE_TOOL_NAMES.has(name)
}

// Whether a block should group with adjacent collapsible tool blocks.
// Shared by stream_dom.ts (streaming) and chat.ts / stream_blocks.ts (committed).
export function isCollapsibleBlock(b: Block): boolean {
  return b.kind === 'tool' && isCollapsibleToolName(b.name)
}

// ── Popup panels ────────────────────────────────────────────────

// Phone layout: the chat column IS the viewport, so the viewport-centered
// popupPanel classes already center on the column. The desktop shell adds
// side columns and those same classes land the popup on top of the pane;
// while the shell is active it registers the main column here and the open
// paths place the panel on that rect instead. No boundary (phone) means
// the class-only rule, untouched.
let popupBoundary: HTMLElement | null = null

export function setPopupBoundary(el: HTMLElement | null) {
  popupBoundary = el
}

// Inline placement for the viewport-anchored popupPanel variants, re-anchored
// to the column. Centered (the left-1/2 marker): the column's center and a
// width that fits the column; the class transform still does the centering
// shift and the class top stays — it is viewport-relative already
// (safe-area + 3rem), so an inline top would only drop the safe-area term.
// Right-anchored (the task popover: right-5 with left-auto): the same 20px
// gap, measured from the column's right edge; its class bottom stays for the
// same reason as the top (the column bottom is the viewport bottom).
export function placePopupInBoundary(panel: HTMLElement) {
  if (!popupBoundary) return
  const rect = popupBoundary.getBoundingClientRect()
  if (panel.classList.contains('left-1/2')) {
    panel.style.left = `${rect.left + rect.width / 2}px`
    // The panel's own cap (max-w-sm base, max-w-md on the context popover)
    // stays in force; the column only tightens it. "none" or an unparsable
    // value parses to NaN, so `|| Infinity` hands the decision to the column.
    const cap = parseFloat(window.getComputedStyle(panel).maxWidth) || Infinity
    panel.style.maxWidth = `${Math.min(cap, rect.width - 16)}px`
  } else if (panel.classList.contains('right-5') && panel.classList.contains('left-auto')) {
    panel.style.right = `${window.innerWidth - rect.right + 20}px`
  }
}

// Undoes placePopupInBoundary on close, so a later open without a boundary
// (gate dropped, back on the phone layout) falls back to the classes.
export function clearPopupPlacement(panel: HTMLElement) {
  if (panel.classList.contains('left-1/2')) {
    panel.style.left = ''
    panel.style.maxWidth = ''
    // The trigger-anchored variant sets an inline top too; centered panels
    // never do, so this is a no-op for them.
    panel.style.top = ''
  } else if (panel.classList.contains('right-5') && panel.classList.contains('left-auto')) {
    panel.style.right = ''
  }
}

// Trigger-anchored placement for the header popovers (model/engine/context
// pickers, target picker): the popover's RIGHT edge aligns to the trigger's
// right edge and its top sits 6px below the trigger, both clamped into the
// viewport (the rail flyout's clamp pattern). The centered classes still own
// the horizontal shift, so the inline left is the pre-compensated center
// point — same convention as placePopupInBoundary's centered branch. Call
// AFTER removing `hidden` so offsetWidth/offsetHeight measure the laid-out
// panel.
export function placePopupAtTrigger(panel: HTMLElement, trigger: HTMLElement) {
  const r = trigger.getBoundingClientRect()
  const w = panel.offsetWidth
  const h = panel.offsetHeight
  // Two candidates, EACH pre-clamped to the viewport's right inset, then the
  // righter one wins:
  //   right-aligned — panel's right edge on the trigger's right edge;
  //   left-aligned  — panel's left edge on the trigger's left edge (opens
  //                   rightward from the click point).
  // On a left-leaning trigger (zh layout: trigger right ≈310 < the panel
  // width) right-alignment would push the panel against the screen's left
  // wall (M9 regression, user-visible) — left-alignment wins there. On a
  // right-edge trigger (context popover) both candidates clamp to the same
  // viewport inset — nothing regresses. Never past the right inset either
  // way (the old floor r.left + w/2 unclamped would overflow right).
  const rightAligned = Math.min(r.right - w / 2, window.innerWidth - 10 - w / 2)
  const leftAligned = Math.min(r.left + w / 2, window.innerWidth - 10 - w / 2)
  panel.style.left = `${Math.max(rightAligned, leftAligned)}px`
  const maxTop = window.innerHeight - h - 12
  panel.style.top = `${Math.max(10, Math.min(r.bottom + 6, maxTop))}px`
}

export function createPopupPanel(opts?: { bottom?: boolean; className?: string }): HTMLDivElement {
  return createElement('div', popupPanel({ position: opts?.bottom ? 'bottom' : 'top', class: opts?.className }))
}

// createAnchoredPopup creates a popup panel anchored to a trigger element.
// Position is set by positionAnchoredPopup at open time (left-aligned to
// the trigger's left edge, `gap` pixels above). Built separately from
// createPopupPanel to avoid the centering transform and animation keyframes
// that conflict with anchor positioning.
export function createAnchoredPopup(className?: string): HTMLDivElement {
  return createElement('div', anchoredPopup({ class: className }))
}

// positionAnchoredPopup positions a popup above a trigger element.
// Call AFTER removing the `hidden` class so the popup appears already
// anchored (avoids a 1-frame flash of the unpositioned popup jumping
// to its final location).
export function positionAnchoredPopup(popup: HTMLElement, trigger: HTMLElement, gap = 6) {
  const rect = trigger.getBoundingClientRect()
  let left = rect.left
  // Under the desktop shell the trigger can sit at the chat column's right
  // edge: a left-aligned popup would spill over the pane, so it shifts left
  // to stay inside the column (never past the column's own left inset).
  if (popupBoundary) {
    const b = popupBoundary.getBoundingClientRect()
    left = Math.max(b.left + 8, Math.min(left, b.right - 8 - popup.offsetWidth))
  }
  popup.style.left = `${left}px`
  popup.style.bottom = `${window.innerHeight - rect.top + gap}px`
}

// ── Two-step destructive confirm ────────────────────────────────

// Two-tap confirm for destructive rows (engine delete, provider delete —
// the provider one replaced the app's only window.confirm). First click
// arms (the caller paints the armed state), a second click inside the
// window disarms then confirms, the timeout disarms alone. After a confirm
// the cycle re-arms on the next click. The disarm timer may outlive a
// detached element (harmless no-op — established engine idiom), so no
// timer bookkeeping is kept.
export function twoStepConfirm(
  el: HTMLElement,
  opts: { arm: () => void; disarm: () => void; confirm: () => void; timeoutMs?: number },
): void {
  let armed = false
  el.addEventListener('click', () => {
    if (!armed) {
      armed = true
      opts.arm()
      setTimeout(() => {
        armed = false
        opts.disarm()
      }, opts.timeoutMs ?? 5000)
      return
    }
    armed = false
    opts.disarm()
    opts.confirm()
  })
}

// ── Outside-click dismiss ───────────────────────────────────────
export function createOutsideClick(
  trigger: HTMLElement,
  panel: HTMLElement,
  onClose: () => void,
) {
  const handler = (e: Event) => {
    if (!trigger.contains(e.target as Node) && !panel.contains(e.target as Node)) {
      onClose()
    }
  }
  return {
    add() { document.addEventListener('mousedown', handler) },
    remove() { document.removeEventListener('mousedown', handler) },
  }
}

// ── Long-press ─────────────────────────────────────────────────
//
// Touch + optional mouse long-press binding. If both touchstart and a
// synthesized mousedown fire on a touch device, the second start clears
// the first's pending timer so only one fires.
//
// consumeTrigger lets the caller's click handler suppress the click that
// would otherwise follow a long-press (e.g., to avoid cycling theme when
// the user long-pressed to open the hljs popover).
export interface LongPressOptions {
  durationMs?: number
  useMouse?: boolean
}

export interface LongPressController {
  cancel: () => void
  consumeTrigger: () => boolean
}

export function bindLongPress(
  el: HTMLElement,
  onTrigger: () => void,
  opts?: LongPressOptions,
): LongPressController {
  const durationMs = opts?.durationMs ?? 500
  const useMouse = opts?.useMouse ?? false
  let timer: ReturnType<typeof setTimeout> | null = null
  let triggered = false

  const start = () => {
    if (timer) clearTimeout(timer)
    timer = setTimeout(() => {
      triggered = true
      onTrigger()
    }, durationMs)
  }
  const clear = () => {
    if (timer) {
      clearTimeout(timer)
      timer = null
    }
  }

  el.addEventListener('touchstart', start)
  el.addEventListener('touchend', clear)
  el.addEventListener('touchmove', clear)
  el.addEventListener('pointercancel', clear)
  if (useMouse) {
    el.addEventListener('mousedown', start)
    el.addEventListener('mouseup', clear)
    el.addEventListener('mouseleave', clear)
  }

  return {
    cancel: clear,
    consumeTrigger: () => {
      const was = triggered
      triggered = false
      return was
    },
  }
}

// ── PopupHost ──────────────────────────────────────────────────
//
// Standard popup skeleton shared by modelPicker, enginePicker,
// taskPopover, attachPanel, histPanel: caller-built panel + a trigger
// (for outside-click exclusion) + lazy body append + hidden toggle +
// outside-click arm/disarm. Caller still owns the trigger's event
// handler — host exposes open/close/toggle/isOpen so non-standard
// triggers (histPanel's sendBtn triple-duty, taskPopover's toggle)
// stay at the call site. Special cases (contextPopover three-state,
// hljsPopover long-press, editPopup mousedown)
// stay on createOutsideClick directly.
export interface PopupHostOptions {
  trigger: HTMLElement
  panel: HTMLElement
  // Anchor the panel to the trigger's rect (placePopupAtTrigger) instead of
  // the viewport/column-centered popupPanel default. The header pickers set
  // this; the task popover and friends keep the centered classes.
  anchorTrigger?: boolean
  onOpen?: () => void
  onClose?: () => void
}

export interface PopupHost {
  open: () => void
  close: () => void
  toggle: () => void
  isOpen: () => boolean
}

export function createPopupHost(opts: PopupHostOptions): PopupHost {
  let open = false
  const outside = createOutsideClick(opts.trigger, opts.panel, () => closeImpl())

  const openImpl = () => {
    if (open) return
    if (!opts.panel.parentElement) document.body.appendChild(opts.panel)
    opts.panel.classList.remove('hidden')
    if (opts.anchorTrigger) placePopupAtTrigger(opts.panel, opts.trigger)
    else placePopupInBoundary(opts.panel)
    open = true
    opts.onOpen?.()
    outside.add()
  }
  const closeImpl = () => {
    if (!open) return
    opts.panel.classList.add('hidden')
    clearPopupPlacement(opts.panel)
    open = false
    opts.onClose?.()
    outside.remove()
  }
  return {
    open: openImpl,
    close: closeImpl,
    toggle: () => (open ? closeImpl() : openImpl()),
    isOpen: () => open,
  }
}

// Group summary: "4 Bashes, 1 Read" — counted by tool name in first-seen
// order, pluralized. The sh branch exists for Bash itself.
// Shared by stream_dom.ts (streaming).
export function summarize(names: string[]): string {
	const counts = new Map<string, number>()
	for (const name of names) {
		counts.set(name, (counts.get(name) ?? 0) + 1)
	}
	const parts: string[] = []
	for (const [name, count] of counts) {
		parts.push(pluralize(name, count))
	}
	return parts.join(', ')
}

// Pluralize: s/ch/sh endings take "es", others take "s" (Bash→Bashes is why
// sh is here). Case-sensitive: "LSP" ends in "P", so it takes plain "s".
export function pluralize(noun: string, count: number): string {
	if (count <= 1) return `${count} ${noun}`
	if (noun.endsWith('ch') || noun.endsWith('sh') || noun.endsWith('s')) return `${count} ${noun}es`
	return `${count} ${noun}s`
}

// ── Time divider label (iMessage-style) ────────────────────────

// Truncates a timestamp to local-calendar-day midnight. Using
// new Date(y, m, d) rather than UTC math so DST transitions don't
// shift the boundary (the local calendar day is what users perceive).
function localDay(ts: number): Date {
	const d = new Date(ts)
	return new Date(d.getFullYear(), d.getMonth(), d.getDate())
}

// Whole-day difference between two timestamps, accounting for DST drift
// via Math.round on the midnight-aligned diff.
function dayDiff(a: number, b: number): number {
	return Math.round((localDay(b).getTime() - localDay(a).getTime()) / 86400000)
}

// Picks a date label for `curr` based on its distance from today:
// 0=Today, 1=Yesterday, 2..6=weekday, 7+=month-day. Latin-script labels
// are capitalized; CJK labels are returned as-is (capitalize would corrupt them).
// Beyond a week, includes the year when the date is in a different calendar
// year than today — "Dec 25" for same year, "Dec 25, 2025" for prior year.
function dateLabel(curr: number, locale: string): string {
	const diff = dayDiff(curr, Date.now())
	if (diff <= 1) {
		const raw = new Intl.RelativeTimeFormat(locale, { numeric: 'auto' }).format(-diff, 'day')
		return raw.charAt(0).toUpperCase() + raw.slice(1)
	}
	if (diff <= 6) {
		return new Intl.DateTimeFormat(locale, { weekday: 'long' }).format(curr)
	}
	const now = new Date()
	const currDate = new Date(curr)
	if (currDate.getFullYear() !== now.getFullYear()) {
		return new Intl.DateTimeFormat(locale, { month: 'short', day: 'numeric', year: 'numeric' }).format(curr)
	}
	return new Intl.DateTimeFormat(locale, { month: 'short', day: 'numeric' }).format(curr)
}

function timeLabel(curr: number, locale: string): string {
	return new Intl.DateTimeFormat(locale, { hour: 'numeric', minute: '2-digit' }).format(curr)
}

// Date label + time, joined by a space. Used for anchor (first message)
// and cross-day dividers so the user sees the actual time of day, not
// just "Today" / "Yesterday" without context.
function dateTimeLabel(curr: number, locale: string): string {
	return dateLabel(curr, locale) + ' ' + timeLabel(curr, locale)
}

// Returns the label for an iMessage-style time divider between prev and curr,
// or null when no divider should be shown.
//
// - prev=null → date+time label for curr (first-message-of-session anchor).
// - |curr - prev| crosses a day boundary → date+time label for curr.
// - |curr - prev| >= 15 min (same day) → date+time label for curr.
// - Otherwise → null (no divider).
//
// Absolute value: direction-agnostic so the caller doesn't have to think
// about whether prev or curr is older. loadHistory walks backward in time
// (curr older than prev) while streaming walks forward (curr newer); both
// share the same rule.
//
// All dividers carry the date prefix (not just first-of-day) so historical
// times can't be mistaken for today — without this, "21:30" after a
// "Yesterday" divider looks like today's 21:30. Redundant but unambiguous.
//
// Locale follows navigator.language (iMessage behavior); tests use regex
// tolerance because zh-CN time strings vary across Node ICU builds
// ("14:30" vs "下午2:30") and forcing hour12 would lose locale fidelity.
export function timeDividerLabel(
	prev: number | null,
	curr: number,
	locale: string = typeof navigator !== 'undefined' ? navigator.language : 'en-US',
): string | null {
	if (prev === null) return dateTimeLabel(curr, locale)
	// Normalize: earlier timestamp first so dayDiff / subtraction produce
	// positive values. loadHistory (backward walk) passes prev=newer,
	// curr=older; streaming passes prev=older, curr=newer. Same rule.
	const earlier = Math.min(prev, curr)
	const later = Math.max(prev, curr)
	if (dayDiff(earlier, later) >= 1) return dateTimeLabel(curr, locale)
	if (later - earlier >= 15 * 60 * 1000) return dateTimeLabel(curr, locale)
	return null
}

// Queued-message reminder envelope — mirrors pkg/utils/queued_message.go. The
// engine persists mid-turn user queued messages in this exact wire form; the UI
// unwraps it for display and styles the original text gray (the model sees it
// as a special reminder forever, so the UI marks it forever too).
const QUEUED_REMINDER_PREFIX =
  '<system-reminder>\nThe user sent a new message while you were working:\n'
const QUEUED_REMINDER_SUFFIX =
  '\n\nIMPORTANT: After completing your current task, you MUST address the user\'s message above. Do not ignore it.\n</system-reminder>'

// Returns the original user text when text is exactly the queued message
// envelope, null otherwise (other system-reminder content never matches).
export function unwrapQueuedReminder(text: string): string | null {
  if (!text.startsWith(QUEUED_REMINDER_PREFIX)) return null
  if (!text.endsWith(QUEUED_REMINDER_SUFFIX)) return null
  return text.slice(
    QUEUED_REMINDER_PREFIX.length,
    text.length - QUEUED_REMINDER_SUFFIX.length,
  )
}

// Injected job/message reminder envelopes — byte-mirrors of
// pkg/utils/queued_message.go. The Go predicates decide TUI replay and
// rewind-selectability with the same rules, so a divergence renders a row the
// TUI hides (or the reverse) for the same stored message.
const JOB_COMMAND_REMINDER_PREFIX = '<system-reminder>\nA background command completed:\n'
const JOB_AGENT_REMINDER_PREFIX = '<system-reminder>\nA background agent completed a job:\n'
const REMINDER_SUFFIX = '\n</system-reminder>'
const CRON_REMINDER_PREFIX = '<system-reminder>\nA scheduled cron task fired:\n'
const MESSAGE_DELIVERY_PREFIX = '<message from="'
const MESSAGE_DELIVERY_SUFFIX = '</message>'

// Byte-mirror of pkg/utils BuildCronReminderEnvelope — the live origin branch
// in chat.ts re-wraps a bare fired prompt into this shape so the shared
// content sniff renders the Reminder row on every path (live echo, streaming
// block, committed message).
export function cronReminderEnvelope(prompt: string): string {
  return CRON_REMINDER_PREFIX + prompt + REMINDER_SUFFIX
}

// The shared row form for a fired cron prompt — a system-originated scheduled
// event renders in the Reminder row family, not as user input.
function cronReminderRow(prompt: string): ReminderRow {
  return { name: 'Reminder', summary: `scheduled task fired: ${prompt}`, body: prompt }
}

// Bare <job-notification> envelope: what both producers emit once the outer
// system-reminder wrap is gone. Mirrors background.go FormatXML's format
// strings byte-for-byte.
const JOB_NOTIFICATION_HEAD = '<job-notification>\n'
const JOB_NOTIFICATION_SUFFIX = '</job-notification>'
const JOB_STALL_JOINT = '</job-notification>\nLast output:'

// Field segment between the head and the terminator — the final closing-tag
// suffix, or the stall joint when the raw stall tail follows the closing tag.
function jobNotificationSegment(text: string): string | null {
  if (!text.startsWith(JOB_NOTIFICATION_HEAD)) return null
  const inner = text.slice(JOB_NOTIFICATION_HEAD.length)
  if (inner.endsWith(JOB_NOTIFICATION_SUFFIX)) {
    return inner.slice(0, inner.length - JOB_NOTIFICATION_SUFFIX.length)
  }
  const joint = inner.indexOf(JOB_STALL_JOINT)
  if (joint >= 0) return inner.slice(0, joint)
  return null
}

// Bare half of the sniff spec (D2 N1-N3): head newline at index 0, terminator
// at the closing tag or the stall joint, no unescaped system-reminder tag in
// the field segment (the stall tail is command output and may contain
// anything, so it is deliberately outside the check).
export function isJobNotificationEnvelope(text: string): boolean {
  const segment = jobNotificationSegment(text)
  return segment !== null && !segment.includes('<system-reminder>')
}

// Pre-single-layer job predicate: one of the two <system-reminder> job heads
// plus the reminder suffix — the double-wrapped form older sessions carry.
// Its rows keep the raw-body rendering; no single-layer display form exists.
export function isLegacyJobReminderEnvelope(text: string): boolean {
  if (!text.endsWith(REMINDER_SUFFIX)) return false
  return text.startsWith(JOB_COMMAND_REMINDER_PREFIX) || text.startsWith(JOB_AGENT_REMINDER_PREFIX)
}

// Total job predicate: legacy double-wrapped OR bare single-layer.
export function isInjectedReminderEnvelope(text: string): boolean {
  return isLegacyJobReminderEnvelope(text) || isJobNotificationEnvelope(text)
}

// D7 ①-④: the sender must be an id-shaped non-empty string (real senders are
// main / e2 / agent-3 / fork-2 — buildEnvelope XML-escapes from, so real
// senders never carry excluded bytes), the text must end at </message>, and
// it must contain no unescaped system-reminder tag (a real delivery's body is
// escaped).
function isMessageDeliveryEnvelope(text: string): boolean {
  if (!text.startsWith(MESSAGE_DELIVERY_PREFIX)) return false
  const quote = text.indexOf('"', MESSAGE_DELIVERY_PREFIX.length)
  if (quote === -1) return false
  const from = text.slice(MESSAGE_DELIVERY_PREFIX.length, quote)
  if (from === '' || !/^[A-Za-z0-9._-]+$/.test(from)) return false
  if (!text.endsWith(MESSAGE_DELIVERY_SUFFIX)) return false
  return !text.includes('<system-reminder>')
}

// A collapsed job/message row derived from a stored envelope. No fallback for
// a missing/empty from: D7 ② makes that state unreachable (the delivery
// never classifies), and a fallback would be dead code.
// body is the row's expandable content: display text for bare single-layer
// envelopes and deliveries, the raw envelope for legacy wrapped rows (their
// rendering is unchanged).
export type ReminderRow = { name: string; summary: string; body: string }

// The union of both producers' escape alphabets — bash escapeXML emits the
// named five, the agent/message xe (xml.Escape) emits the numeric forms and
// escapes newline/tab/CR. ONE replace pass with &amp; last in the alternation
// so &amp;quot; cannot double-decode (a chained replaceAll would).
const XML_ENTITY_RE = /&#34;|&#39;|&quot;|&apos;|&lt;|&gt;|&#xA;|&#x9;|&#xD;|&amp;/g
const XML_ENTITY_MAP: Record<string, string> = {
  '&#34;': '"',
  '&#39;': "'",
  '&quot;': '"',
  '&apos;': "'",
  '&lt;': '<',
  '&gt;': '>',
  '&#xA;': '\n',
  '&#x9;': '\t',
  '&#xD;': '\r',
  '&amp;': '&',
}

function decodeEntities(s: string): string {
  return s.replace(XML_ENTITY_RE, (entity) => XML_ENTITY_MAP[entity])
}

// Each field gets its OWN tag lookup, never a forward scan from a previously
// matched tag: the bash shape (background.go FormatXML) has no <agent-type>
// and can lack <status> entirely, while the agent shape (fork.go) puts
// <status> BEFORE <agent-type> and <summary> seven tags further down.
function extractTag(text: string, tag: string): string | null {
  const m = text.match(new RegExp(`<${tag}>([\\s\\S]*?)</${tag}>`))
  return m ? m[1] : null
}

function classifyCommandRow(inner: string, body: string): ReminderRow {
  // Field values are XML-escaped by both producers; unescape BEFORE the
  // quoted-span search and the exit-code probe — searching for a literal '"'
  // in escaped text finds nothing and the row degrades to command <job-id>.
  const summaryTag = decodeEntities(extractTag(inner, 'summary') ?? '')
  const jobId = decodeEntities(extractTag(inner, 'job-id') ?? '')
  const status = extractTag(inner, 'status')
  const quoted = summaryTag.match(/"([^"]*)"/)
  const desc = quoted ? quoted[1] : jobId
  if (!desc) return { name: 'Reminder', summary: 'command', body }
  const exit = summaryTag.match(/exit code (\d+)/)
  if (exit) return { name: 'Reminder', summary: `command ${desc} · exit ${exit[1]}`, body }
  if (status) return { name: 'Reminder', summary: `command ${desc} · ${status}`, body }
  return { name: 'Reminder', summary: `command ${desc}`, body }
}

function classifyAgentRow(inner: string, body: string): ReminderRow {
  const agentType = decodeEntities(extractTag(inner, 'agent-type') ?? '')
  const status = extractTag(inner, 'status')
  const jobId = decodeEntities(extractTag(inner, 'job-id') ?? '')
  if (agentType) {
    return { name: 'Reminder', summary: status ? `agent ${agentType} · ${status}` : `agent ${agentType}`, body }
  }
  if (jobId) return { name: 'Reminder', summary: `agent ${jobId}`, body }
  return { name: 'Reminder', summary: 'agent', body }
}

// classifyReminderMessage decides from content alone (no flag, no metadata):
// a history user message whose single text block sniffs as one of the
// injected envelopes renders as a collapsed row instead of a user bubble.
// Legacy wrapped rows keep their head-based inner slice and raw body; bare
// single-layer rows dispatch on the agent-type tag (agent producers always
// emit it, bash never does) with the FULL text as inner — extractTag is
// wrapping-agnostic — and the display text as body.
export function classifyReminderMessage(text: string): ReminderRow | null {
  if (isLegacyJobReminderEnvelope(text)) {
    const isCommand = text.startsWith(JOB_COMMAND_REMINDER_PREFIX)
    const prefixLen = isCommand ? JOB_COMMAND_REMINDER_PREFIX.length : JOB_AGENT_REMINDER_PREFIX.length
    const inner = text.slice(prefixLen, text.length - REMINDER_SUFFIX.length)
    return isCommand ? classifyCommandRow(inner, text) : classifyAgentRow(inner, text)
  }
  if (isJobNotificationEnvelope(text)) {
    const body = unwrapEnvelopeDisplay(text) ?? text
    return extractTag(text, 'agent-type') !== null
      ? classifyAgentRow(text, body)
      : classifyCommandRow(text, body)
  }
  if (isMessageDeliveryEnvelope(text)) {
    const quote = text.indexOf('"', MESSAGE_DELIVERY_PREFIX.length)
    const from = text.slice(MESSAGE_DELIVERY_PREFIX.length, quote)
    return { name: 'Reminder', summary: `got a message from ${from}`, body: unwrapEnvelopeDisplay(text) ?? text }
  }
  if (text.startsWith(CRON_REMINDER_PREFIX) && text.endsWith(REMINDER_SUFFIX)) {
    return cronReminderRow(text.slice(CRON_REMINDER_PREFIX.length, text.length - REMINDER_SUFFIX.length))
  }
  return null
}

// Byte-mirror of pkg/utils EnvelopeDisplayText: message → decoded body only;
// job-notification → summary line + result body (machine fields hidden);
// system-reminder → body only. The legacy double-wrapped job form returns
// null (no recursion by design). Caller order is load-bearing: arm 3 also
// matches the 插话 envelope and returns its full body including the IMPORTANT
// boilerplate — callers wanting the original must try unwrapQueuedReminder
// FIRST.
export function unwrapEnvelopeDisplay(text: string): string | null {
  if (isMessageDeliveryEnvelope(text)) return messageDeliveryDisplay(text)
  if (isJobNotificationEnvelope(text)) return jobNotificationDisplay(text)
  if (!isLegacyJobReminderEnvelope(text)) {
    if (text.startsWith('<system-reminder>\n') && text.endsWith(REMINDER_SUFFIX)) {
      return text.slice('<system-reminder>\n'.length, text.length - REMINDER_SUFFIX.length)
    }
  }
  return null
}

// Decoded delivery body: between the `<message from="X">` head and the
// closing tag with the bounding newlines dropped (the producer always emits
// `\nbody\n`; a single-bound trim keeps the newline-less paste total).
function messageDeliveryDisplay(text: string): string {
  const quote = text.indexOf('"', MESSAGE_DELIVERY_PREFIX.length)
  let body = text.slice(quote + 2, text.length - MESSAGE_DELIVERY_SUFFIX.length)
  if (body.startsWith('\n')) body = body.slice(1)
  if (body.endsWith('\n')) body = body.slice(0, -1)
  return decodeEntities(body)
}

// Summary line + result body; machine fields (job-id, tool-use-id, status,
// agent-type, output-file, duration-ms, tokens, tool-uses) are hidden —
// duration/tokens are dropped, not compacted. The stall tail is interpolated
// raw by the producer, so it is appended verbatim and NEVER decoded: decoding
// would corrupt legitimate entity-shaped output (`echo '&amp;'`).
function jobNotificationDisplay(text: string): string {
  const summaryTag = extractTag(text, 'summary')
  let out =
    summaryTag !== null
      ? decodeEntities(summaryTag)
      : (jobNotificationSegment(text) ?? '').trim()
  const resultTag = extractTag(text, 'result')
  if (resultTag !== null) {
    let body = decodeEntities(resultTag)
    if (body.startsWith('\n')) body = body.slice(1)
    if (body.endsWith('\n')) body = body.slice(0, -1)
    if (body.trim() !== '') out += '\n\n' + body
  }
  const joint = text.indexOf(JOB_STALL_JOINT)
  if (joint >= 0) {
    out += '\n\n' + text.slice(joint + JOB_STALL_JOINT.length).trim()
  }
  return out
}

// Mirror of Go ctxbuild.VoiceMsgMarker (pkg/context/voice_prompt.go). The
// connector prefixes it onto every spoken message before dispatch, so every
// server-side view of a spoken prompt — bubble, queue, echo, rewind,
// cancel-restore — carries it. utils.test.ts pins this literal against the
// Go source.
export const VOICE_MSG_MARKER = '[voice] '

// Strip only a leading marker: prompt text never contains it mid-string, and
// a re-sent prompt gets the prefix again server-side.
export function stripVoiceMarker(text: string): string {
  return text.startsWith(VOICE_MSG_MARKER) ? text.slice(VOICE_MSG_MARKER.length) : text
}

// Snapshot hydration cost estimate: recursive block count and parseable
// character volume. Image src excluded — base64 data URLs are huge but
// never markdown-parsed.
export function countStreamBlocks(blocks: Block[]): number {
  let n = 0
  for (const b of blocks) {
    n++
    if (b.kind === 'tool' && b.children && b.children.length > 0) {
      n += countStreamBlocks(b.children)
    }
  }
  return n
}

// ── IME composition ────────────────────────────────────────────

// IME 组合期的 keydown 归输入法（选词/上屏），不归页面：Enter 不发送、
// Esc 不关弹层、方向键不导航。部分 IME 和老 Safari 组合期 keydown 的
// isComposing 还没置 true、只报 keyCode 229 —— 229 兜底是承重的，不能删。
export function isImeKeyEvent(e: KeyboardEvent): boolean {
  return e.isComposing || e.keyCode === 229
}

export function streamTextChars(blocks: Block[]): number {
  let n = 0
  for (const b of blocks) {
    if (b.kind === 'text' || b.kind === 'user') n += (b.text || '').length
    else if (b.kind === 'thinking') n += (b.text || '').length
    else if (b.kind === 'tool') {
      n += (b.displayOutput || '').length
      if (b.children && b.children.length > 0) n += streamTextChars(b.children)
    }
  }
  return n
}
