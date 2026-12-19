import { describe, it, expect, afterEach, vi } from 'vitest'
import { readFileSync, existsSync } from 'fs'
import { resolve } from 'path'
import {
  parseDurationFromOutput,
  timeDividerLabel,
  isCollapsibleToolName,
  isCollapsibleBlock,
  pluralize,
  summarize,
  bindLongPress,
  createPopupHost,
  unwrapQueuedReminder,
  unwrapEnvelopeDisplay,
  isInjectedReminderEnvelope,
  isJobNotificationEnvelope,
  isLegacyJobReminderEnvelope,
  classifyReminderMessage,
  countStreamBlocks,
  streamTextChars,
  VOICE_MSG_MARKER,
  stripVoiceMarker,
  formatDuration,
  formatDurationNs,
  formatTokenCount,
  animateTokenValue,
  positionAnchoredPopup,
  placePopupAtTrigger,
  createPopupPanel,
  createAnchoredPopup,
  setPopupBoundary,
  clearPopupPlacement,
  stripAnsi,
  createOutsideClick,
  isImeKeyEvent,
  extractAgentBrief,
  agentToolDisplayName,
  twoStepConfirm,
} from './utils'
import type { Block } from './model'

describe('parseDurationFromOutput', () => {
	it('parses JSON-encoded string with prefix', () => {
		// Engine produces: json.Marshal("[Tool spent 1.2s]" + body)
		const wire = JSON.stringify('[Tool spent 1.2s]{"output":"done"}')
		expect(parseDurationFromOutput(wire)).toBe(1.2 * 1e9)
	})

	it('parses integer-second prefix', () => {
		const wire = JSON.stringify('[Tool spent 3s]ok')
		expect(parseDurationFromOutput(wire)).toBe(3 * 1e9)
	})

	it('parses already-decoded string (no JSON wrapping)', () => {
		expect(parseDurationFromOutput('[Tool spent 0.5s]result')).toBe(0.5 * 1e9)
	})

	it('returns 0 when no prefix present', () => {
		const wire = JSON.stringify('plain output')
		expect(parseDurationFromOutput(wire)).toBe(0)
	})

	it('returns 0 for non-string input (objects from ToolWithWireFormat tools)', () => {
		expect(parseDurationFromOutput({ output: 'x' })).toBe(0)
		expect(parseDurationFromOutput(undefined)).toBe(0)
		expect(parseDurationFromOutput(null)).toBe(0)
	})

	it('returns 0 for malformed seconds value', () => {
		const wire = JSON.stringify('[Tool spent ABCs]result')
		expect(parseDurationFromOutput(wire)).toBe(0)
	})

	it('returns 0 when close bracket missing', () => {
		const wire = JSON.stringify('[Tool spent 1.2s result without bracket')
		expect(parseDurationFromOutput(wire)).toBe(0)
	})

	it('parses array-form content with text block carrying the prefix', () => {
		// Engine emits: json.Marshal([{type:"text",text:"[Tool spent Xs]..."}])
		const wire = JSON.stringify([{ type: 'text', text: '[Tool spent 1.5s]result' }])
		expect(parseDurationFromOutput(wire)).toBe(1.5 * 1e9)
	})

	it('returns 0 for array-form content with no duration prefix', () => {
		const wire = JSON.stringify([{ type: 'text', text: 'no duration prefix' }])
		expect(parseDurationFromOutput(wire)).toBe(0)
	})
})

describe('timeDividerLabel', () => {
	afterEach(() => {
		vi.useRealTimers()
	})

	it('returns null for same-day sub-30-min gap', () => {
		vi.useFakeTimers()
		const now = new Date(2026, 6, 18, 12, 0).getTime()
		vi.setSystemTime(now)
		const prev = new Date(2026, 6, 18, 11, 55).getTime() // 5 min before
		expect(timeDividerLabel(prev, now)).toBe(null)
	})

	it('returns date+time label for exactly 15 min gap (inclusive boundary)', () => {
		vi.useFakeTimers()
		const now = new Date(2026, 6, 18, 12, 30).getTime()
		vi.setSystemTime(now)
		const prev = now - 15 * 60 * 1000 // exactly 15 min
		const label = timeDividerLabel(prev, now, 'en-US')
		expect(label).not.toBe(null)
		expect(label).toMatch(/^Today\b/)
		expect(label).toMatch(/\d{1,2}:\d{2}/)
	})

	it('returns date+time label for 2-hour same-day gap in en-US', () => {
		vi.useFakeTimers()
		const now = new Date(2026, 6, 18, 14, 30).getTime()
		vi.setSystemTime(now)
		const prev = now - 2 * 3600 * 1000
		const label = timeDividerLabel(prev, now, 'en-US')
		expect(label).toMatch(/^Today\b/)
		expect(label).toMatch(/\d{1,2}:\d{2}/)
	})

	it('returns "Today <time>" for cross-day gap to today', () => {
		vi.useFakeTimers()
		const now = new Date(2026, 6, 18, 10, 0).getTime()
		vi.setSystemTime(now)
		const prev = new Date(2026, 6, 17, 10, 0).getTime() // yesterday
		const label = timeDividerLabel(prev, now, 'en-US')
		expect(label).toMatch(/^Today\b/)
		expect(label).toMatch(/\d{1,2}:\d{2}/)
	})

	it('returns "Yesterday <time>" when curr is yesterday', () => {
		vi.useFakeTimers()
		vi.setSystemTime(new Date(2026, 6, 18, 10, 0).getTime())
		const curr = new Date(2026, 6, 17, 10, 0).getTime() // yesterday
		const prev = new Date(2026, 6, 16, 10, 0).getTime() // 2 days ago (prev < curr)
		const label = timeDividerLabel(prev, curr, 'en-US')
		expect(label).toMatch(/^Yesterday\b/)
		expect(label).toMatch(/\d{1,2}:\d{2}/)
	})

	it('returns weekday + time when curr is 3 days ago', () => {
		vi.useFakeTimers()
		vi.setSystemTime(new Date(2026, 6, 18, 10, 0).getTime())
		const curr = new Date(2026, 6, 15, 10, 0).getTime() // 3 days before today
		const prev = curr - 24 * 3600 * 1000 // 4 days ago
		const label = timeDividerLabel(prev, curr, 'en-US')
		const expected = new Intl.DateTimeFormat('en-US', { weekday: 'long' }).format(curr)
		expect(label.startsWith(expected)).toBe(true)
		expect(label).toMatch(/^(Saturday|Sunday|Monday|Tuesday|Wednesday|Thursday|Friday)\b/)
		expect(label).toMatch(/\d{1,2}:\d{2}/)
	})

	it('returns month-day + time when curr is 10 days ago', () => {
		vi.useFakeTimers()
		vi.setSystemTime(new Date(2026, 6, 18, 10, 0).getTime())
		const curr = new Date(2026, 6, 8, 10, 0).getTime() // 10 days before today
		const prev = curr - 24 * 3600 * 1000
		const label = timeDividerLabel(prev, curr, 'en-US')
		expect(label).toMatch(/^[A-Z][a-z]{2} \d{1,2}\b/)
		expect(label).toMatch(/\d{1,2}:\d{2}/)
	})

	it('includes year when curr is in a prior calendar year', () => {
		vi.useFakeTimers()
		vi.setSystemTime(new Date(2026, 0, 5, 10, 0).getTime()) // Jan 5, 2026
		const curr = new Date(2025, 11, 25, 10, 0).getTime() // Dec 25, 2025
		const prev = curr - 24 * 3600 * 1000
		const label = timeDividerLabel(prev, curr, 'en-US')
		// Must contain the year token — same-year would only show month+day.
		expect(label).toMatch(/2025/)
		expect(label).toMatch(/\d{1,2}:\d{2}/)
	})

	it('returns date+time label when prev=null and curr is today (first-message anchor)', () => {
		vi.useFakeTimers()
		const now = new Date(2026, 6, 18, 10, 0).getTime()
		vi.setSystemTime(now)
		const label = timeDividerLabel(null, now, 'en-US')
		expect(label).toMatch(/^Today\b/)
		expect(label).toMatch(/\d{1,2}:\d{2}/)
	})

	it('returns weekday+time when prev=null and curr is 5 days ago', () => {
		vi.useFakeTimers()
		const now = new Date(2026, 6, 18, 10, 0).getTime()
		vi.setSystemTime(now)
		const curr = now - 5 * 24 * 3600 * 1000
		const label = timeDividerLabel(null, curr, 'en-US')
		expect(label).toMatch(/^(Saturday|Sunday|Monday|Tuesday|Wednesday|Thursday|Friday)\b/)
		expect(label).toMatch(/\d{1,2}:\d{2}/)
	})

	it('localizes labels to zh-CN', () => {
		vi.useFakeTimers()
		const curr = new Date(2026, 6, 18, 14, 30).getTime()
		vi.setSystemTime(curr)
		const prev2h = curr - 2 * 3600 * 1000
		// Time label: minute part always 30, tolerates both "14:30" and "下午2:30".
		expect(timeDividerLabel(prev2h, curr, 'zh-CN')).toMatch(/30/)
		// Weekday (3-day-old): contains CJK weekday char.
		const weekdayLabel = timeDividerLabel(null, curr - 3 * 24 * 3600 * 1000, 'zh-CN')
		expect(weekdayLabel).toMatch(/[星期周天]/)
		// Month-day (10-day-old): contains digit + 月 + 日.
		const monthDayLabel = timeDividerLabel(null, curr - 10 * 24 * 3600 * 1000, 'zh-CN')
		expect(monthDayLabel).toMatch(/\d/)
		expect(monthDayLabel).toMatch(/月/)
		expect(monthDayLabel).toMatch(/日/)
		// Today / Yesterday in zh-CN (now includes time suffix).
		expect(timeDividerLabel(null, curr, 'zh-CN')).toMatch(/^今天/)
		// curr=yesterday → label "昨天 <time>".
		expect(timeDividerLabel(curr - 48 * 3600 * 1000, curr - 24 * 3600 * 1000, 'zh-CN')).toMatch(/^昨天/)
	})

	it('returns date label (not time label) across midnight boundary', () => {
		// prev=23:59, curr=00:01 next day. dayDiff=1 → date label, not time label.
		const prev = new Date(2026, 6, 18, 23, 59).getTime()
		const curr = new Date(2026, 6, 19, 0, 1).getTime()
		vi.useFakeTimers()
		vi.setSystemTime(curr)
		const label = timeDividerLabel(prev, curr, 'en-US')
		expect(label).not.toBe(null)
		// Must NOT be a time-only label.
		expect(label).not.toMatch(/^\d{1,2}:\d{2}\s*(AM|PM)?$/)
	})

	it('returns label when curr is OLDER than prev (loadHistory backward walk)', () => {
		// loadHistory prepends older pages. The caller may pass prev=newer
		// (lastDivAt from a forward walk) and curr=older (page-internal
		// message). The gap rule must be direction-agnostic: any wall-clock
		// delta >= 15min fires a divider.
		vi.useFakeTimers()
		vi.setSystemTime(new Date(2026, 6, 19, 12, 0).getTime())
		const newer = new Date(2026, 6, 19, 11, 50).getTime()
		const older = newer - 20 * 60 * 1000 // 20min before newer
		const label = timeDividerLabel(newer, older, 'en-US')
		expect(label).not.toBe(null)
	})
})

describe('isCollapsibleToolName', () => {
	it('returns true for Bash — consecutive commands read as one batch', () => {
		expect(isCollapsibleToolName('Bash')).toBe(true)
	})

	it('returns true for Read, Grep, Glob, Lsp, Web, Task, Repl', () => {
		expect(isCollapsibleToolName('Read')).toBe(true)
		expect(isCollapsibleToolName('Grep')).toBe(true)
		expect(isCollapsibleToolName('Glob')).toBe(true)
		expect(isCollapsibleToolName('Lsp')).toBe(true)
		expect(isCollapsibleToolName('Web')).toBe(true)
		expect(isCollapsibleToolName('Task')).toBe(true)
		expect(isCollapsibleToolName('Repl')).toBe(true)
	})

	// Edit/Write join the fold: many-file sessions opened every diff at once
	// and the highlight pass stalled the page; diffs now render on demand.
	it('returns true for Edit and Write — diffs render on demand inside groups', () => {
		expect(isCollapsibleToolName('Edit')).toBe(true)
		expect(isCollapsibleToolName('Write')).toBe(true)
	})

	it('unknown tool names stay non-collapsible', () => {
		expect(isCollapsibleToolName('SomeCustomTool')).toBe(false)
	})
})

describe('isCollapsibleBlock', () => {
	it('returns false for non-tool blocks', () => {
		expect(isCollapsibleBlock({ kind: 'text', id: '', text: 'hi' } as Block)).toBe(false)
	})

	it('returns false for tool with unclassified name', () => {
		const b: Block = {
			kind: 'tool',
			id: '',
			name: 'SomeCustomTool',
			summary: '',
			state: 'done',
			timingNs: 0,
			displayOutput: '',
			startedAt: 0,
			children: [],
		}
		expect(isCollapsibleBlock(b)).toBe(false)
	})

	it('returns true for Read block by name', () => {
		const b: Block = {
			kind: 'tool',
			id: '',
			name: 'Read',
			summary: '',
			state: 'done',
			timingNs: 0,
			displayOutput: '',
			startedAt: 0,
			children: [],
		}
		expect(isCollapsibleBlock(b)).toBe(true)
	})

	it('returns true for Task block by name', () => {
		const b: Block = {
			kind: 'tool',
			id: '',
			name: 'Task',
			summary: '',
			state: 'done',
			timingNs: 0,
			displayOutput: '',
			startedAt: 0,
			children: [],
		}
		expect(isCollapsibleBlock(b)).toBe(true)
	})

	it('returns true for Repl block by name', () => {
		const b: Block = {
			kind: 'tool',
			id: '',
			name: 'Repl',
			summary: '',
			state: 'done',
			timingNs: 0,
			displayOutput: '',
			startedAt: 0,
			children: [],
		}
		expect(isCollapsibleBlock(b)).toBe(true)
	})

	it('returns true for Bash block by name', () => {
		const b: Block = {
			kind: 'tool',
			id: '',
			name: 'Bash',
			summary: '',
			state: 'done',
			timingNs: 0,
			displayOutput: '',
			startedAt: 0,
			children: [],
		}
		expect(isCollapsibleBlock(b)).toBe(true)
	})
})

describe('summarize', () => {
	it('summarizes task-only group', () => {
		expect(summarize(['Task', 'Task', 'Task'])).toBe('3 Tasks')
	})

	it('summarizes mixed Grep + Task group', () => {
		expect(summarize(['Grep', 'Task', 'Task', 'Task'])).toBe('1 Grep, 3 Tasks')
	})

	it('summarizes mixed Read + Repl group in first-seen order', () => {
		expect(summarize(['Read', 'Repl', 'Read'])).toBe('2 Reads, 1 Repl')
	})

	it('summarizes mixed Bash + Read group with plurals', () => {
		expect(summarize(['Bash', 'Bash', 'Bash', 'Bash', 'Read'])).toBe('4 Bashes, 1 Read')
	})

	it('keeps singular for single-count names', () => {
		expect(summarize(['Web'])).toBe('1 Web')
	})
	it('pluralizes ch and sh endings with es (pluralize unit)', () => {
		expect(pluralize('Patch', 2)).toBe('2 Patches')
		expect(pluralize('Bash', 4)).toBe('4 Bashes')
	})
	it('pluralizes bare s endings with es (pluralize unit)', () => {
		expect(pluralize('Grep', 2)).toBe('2 Greps')
		// An s-prefix alone must not take es — the rule is suffix-only.
		// lowercase noun: real tool names are capitalized, but the rule must
		// not silently widen into startsWith.
		expect(pluralize('script', 2)).toBe('2 scripts')
	})
	it('returns empty string for an empty group', () => {
		expect(summarize([])).toBe('')
	})
})

describe('bindLongPress', () => {
	afterEach(() => {
		vi.useRealTimers()
	})

	it('fires onTrigger once after default 500ms touchstart hold', () => {
		vi.useFakeTimers()
		const el = document.createElement('div')
		const onTrigger = vi.fn()
		bindLongPress(el, onTrigger)
		el.dispatchEvent(new TouchEvent('touchstart', { bubbles: true }))
		vi.advanceTimersByTime(499)
		expect(onTrigger).not.toHaveBeenCalled()
		vi.advanceTimersByTime(1)
		expect(onTrigger).toHaveBeenCalledTimes(1)
	})

	it('cancel via touchend prevents onTrigger from firing', () => {
		vi.useFakeTimers()
		const el = document.createElement('div')
		const onTrigger = vi.fn()
		bindLongPress(el, onTrigger)
		el.dispatchEvent(new TouchEvent('touchstart', { bubbles: true }))
		vi.advanceTimersByTime(300)
		el.dispatchEvent(new TouchEvent('touchend', { bubbles: true }))
		vi.advanceTimersByTime(500)
		expect(onTrigger).not.toHaveBeenCalled()
	})

	it('cancel via touchmove prevents onTrigger from firing', () => {
		vi.useFakeTimers()
		const el = document.createElement('div')
		const onTrigger = vi.fn()
		bindLongPress(el, onTrigger)
		el.dispatchEvent(new TouchEvent('touchstart', { bubbles: true }))
		vi.advanceTimersByTime(200)
		el.dispatchEvent(new TouchEvent('touchmove', { bubbles: true }))
		vi.advanceTimersByTime(500)
		expect(onTrigger).not.toHaveBeenCalled()
	})

	it('cancel via pointercancel prevents onTrigger from firing (defensive)', () => {
		vi.useFakeTimers()
		const el = document.createElement('div')
		const onTrigger = vi.fn()
		bindLongPress(el, onTrigger)
		el.dispatchEvent(new TouchEvent('touchstart', { bubbles: true }))
		vi.advanceTimersByTime(200)
		el.dispatchEvent(new Event('pointercancel', { bubbles: true }))
		vi.advanceTimersByTime(500)
		expect(onTrigger).not.toHaveBeenCalled()
	})

	it('useMouse binds mousedown path; default useMouse=false does not', () => {
		vi.useFakeTimers()
		const elMouse = document.createElement('div')
		const onTriggerMouse = vi.fn()
		bindLongPress(elMouse, onTriggerMouse, { useMouse: true })
		elMouse.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
		vi.advanceTimersByTime(500)
		expect(onTriggerMouse).toHaveBeenCalledTimes(1)

		const elTouch = document.createElement('div')
		const onTriggerTouch = vi.fn()
		bindLongPress(elTouch, onTriggerTouch)
		elTouch.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
		vi.advanceTimersByTime(500)
		expect(onTriggerTouch).not.toHaveBeenCalled()
	})

	it('mouseup cancels mouse-path timer before 500ms', () => {
		vi.useFakeTimers()
		const el = document.createElement('div')
		const onTrigger = vi.fn()
		bindLongPress(el, onTrigger, { useMouse: true })
		el.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
		vi.advanceTimersByTime(300)
		el.dispatchEvent(new MouseEvent('mouseup', { bubbles: true }))
		vi.advanceTimersByTime(500)
		expect(onTrigger).not.toHaveBeenCalled()
	})

	it('touchstart+mousedown dedup: onTrigger fires exactly once', () => {
		vi.useFakeTimers()
		const el = document.createElement('div')
		const onTrigger = vi.fn()
		bindLongPress(el, onTrigger, { useMouse: true })
		// Browser synthesizes mousedown after touchstart on touch devices.
		el.dispatchEvent(new TouchEvent('touchstart', { bubbles: true }))
		el.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
		vi.advanceTimersByTime(500)
		expect(onTrigger).toHaveBeenCalledTimes(1)
	})

	it('consumeTrigger returns true once after fire, then false until next fire', () => {
		vi.useFakeTimers()
		const el = document.createElement('div')
		const onTrigger = vi.fn()
		const lp = bindLongPress(el, onTrigger)
		el.dispatchEvent(new TouchEvent('touchstart', { bubbles: true }))
		vi.advanceTimersByTime(500)
		expect(lp.consumeTrigger()).toBe(true)
		// Second read without a new fire returns false.
		expect(lp.consumeTrigger()).toBe(false)
		// Subsequent clicks can call consumeTrigger — still false.
		expect(lp.consumeTrigger()).toBe(false)
	})

	it('second long-press fires after the first one ends', () => {
		// Trigger flag must not latch across gestures.
		vi.useFakeTimers()
		const el = document.createElement('div')
		const onTrigger = vi.fn()
		bindLongPress(el, onTrigger)
		el.dispatchEvent(new TouchEvent('touchstart', { bubbles: true }))
		vi.advanceTimersByTime(500)
		expect(onTrigger).toHaveBeenCalledTimes(1)
		el.dispatchEvent(new TouchEvent('touchend', { bubbles: true }))
		// Second long-press on a fresh gesture must fire again.
		el.dispatchEvent(new TouchEvent('touchstart', { bubbles: true }))
		vi.advanceTimersByTime(500)
		expect(onTrigger).toHaveBeenCalledTimes(2)
	})

	it('cancel() clears the pending timer', () => {
		vi.useFakeTimers()
		const el = document.createElement('div')
		const onTrigger = vi.fn()
		const lp = bindLongPress(el, onTrigger)
		el.dispatchEvent(new TouchEvent('touchstart', { bubbles: true }))
		vi.advanceTimersByTime(200)
		lp.cancel()
		vi.advanceTimersByTime(500)
		expect(onTrigger).not.toHaveBeenCalled()
	})
})

describe('createPopupHost', () => {
	function setup() {
		document.body.innerHTML = ''
		const trigger = document.createElement('button')
		const panel = document.createElement('div')
		panel.classList.add('hidden')
		document.body.appendChild(trigger)
		return { trigger, panel }
	}

	it('open lazily appends panel and removes hidden; isOpen reflects state', () => {
		const { trigger, panel } = setup()
		const host = createPopupHost({ trigger, panel })
		expect(host.isOpen()).toBe(false)
		host.open()
		expect(host.isOpen()).toBe(true)
		expect(panel.classList.contains('hidden')).toBe(false)
		expect(panel.parentElement).toBe(document.body)
	})

	it('open is idempotent (no duplicate append)', () => {
		const { trigger, panel } = setup()
		const host = createPopupHost({ trigger, panel })
		host.open()
		host.open()
		expect(document.body.querySelectorAll('div').length).toBeGreaterThanOrEqual(1)
		// panel is still a single direct child of body.
		let count = 0
		for (const child of document.body.children) {
			if (child === panel) count++
		}
		expect(count).toBe(1)
	})

	it('close re-adds hidden and reports closed; does NOT remove from DOM', () => {
		const { trigger, panel } = setup()
		const host = createPopupHost({ trigger, panel })
		host.open()
		host.close()
		expect(host.isOpen()).toBe(false)
		expect(panel.classList.contains('hidden')).toBe(true)
		// Critical contract: close keeps the panel parented so reopen is cheap.
		expect(panel.parentElement).toBe(document.body)
	})

	it('close is idempotent', () => {
		const { trigger, panel } = setup()
		const host = createPopupHost({ trigger, panel })
		host.open()
		host.close()
		host.close()
		expect(host.isOpen()).toBe(false)
	})

	it('toggle cycles open→close→open', () => {
		const { trigger, panel } = setup()
		const host = createPopupHost({ trigger, panel })
		expect(host.isOpen()).toBe(false)
		host.toggle()
		expect(host.isOpen()).toBe(true)
		host.toggle()
		expect(host.isOpen()).toBe(false)
		host.toggle()
		expect(host.isOpen()).toBe(true)
	})

	it('outside-click closes after open', () => {
		const { trigger, panel } = setup()
		const onClose = vi.fn()
		const host = createPopupHost({ trigger, panel, onClose })
		host.open()
		document.body.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
		expect(host.isOpen()).toBe(false)
		expect(onClose).toHaveBeenCalledTimes(1)
	})

	it('outside-click is removed after close (no double onClose)', () => {
		const { trigger, panel } = setup()
		const onClose = vi.fn()
		const host = createPopupHost({ trigger, panel, onClose })
		host.open()
		host.close()
		// host.close() already fired onClose once.
		expect(onClose).toHaveBeenCalledTimes(1)
		document.body.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
		// The mousedown after close must NOT fire onClose again.
		expect(onClose).toHaveBeenCalledTimes(1)
	})

	it('mousedown on trigger does NOT close (trigger excluded)', () => {
		const { trigger, panel } = setup()
		const host = createPopupHost({ trigger, panel })
		host.open()
		trigger.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
		expect(host.isOpen()).toBe(true)
	})

	it('mousedown inside panel does NOT close', () => {
		const { trigger, panel } = setup()
		const host = createPopupHost({ trigger, panel })
		host.open()
		panel.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
		expect(host.isOpen()).toBe(true)
	})

	it('onOpen fires after panel shown but before outside-click armed', () => {
		const { trigger, panel } = setup()
		// If outside-click were armed BEFORE onOpen returns, dispatching
		// mousedown inside onOpen would close the panel and onClose would
		// fire. We assert neither happens.
		let openOrder = ''
		const onOpen = vi.fn(() => {
			openOrder += 'onOpen'
			document.body.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
		})
		const onClose = vi.fn(() => {
			openOrder += 'onClose'
		})
		const host = createPopupHost({ trigger, panel, onOpen, onClose })
		host.open()
		expect(onOpen).toHaveBeenCalledTimes(1)
		// onOpen ran first; the mousedown it dispatched must NOT close.
		expect(host.isOpen()).toBe(true)
		expect(openOrder).toBe('onOpen')
	})
})

describe('unwrapQueuedReminder', () => {
  const raw = 'wait, also run the tests'
  const envelope =
    '<system-reminder>\nThe user sent a new message while you were working:\n' + raw +
    '\n\nIMPORTANT: After completing your current task, you MUST address the user\'s message above. Do not ignore it.\n</system-reminder>'

  it('unwraps the queued-message envelope', () => {
    expect(unwrapQueuedReminder(envelope)).toBe(raw)
  })

  it('rejects non-envelope text', () => {
    expect(unwrapQueuedReminder('')).toBeNull()
    expect(unwrapQueuedReminder('plain text')).toBeNull()
    expect(unwrapQueuedReminder(
      '<system-reminder>\nA background agent completed a job:\ndone\n</system-reminder>',
    )).toBeNull()
    expect(unwrapQueuedReminder(
      '[2026-10-05 11:00:00 CST] ' + envelope,
    )).toBeNull()
  })
})

// T4 — the TS half of the one-sniff-spec contract: the case lists here mirror
// pkg/utils/queued_message_test.go (T1) and envelope_display_test.go (T2)
// case-for-case, so a divergence between the Go and TS predicates fails in
// whichever implementation drifted. Envelope literals mirror real producer
// output (bash escapeXML named entities; agent xml.Escape numeric entities).
const BASH_DONE_XML =
  '<job-notification>\n<job-id>bg-1</job-id>\n<tool-use-id>toolu_9</tool-use-id>\n' +
  '<output-file>/tmp/bg-1.out</output-file>\n<status>completed</status>\n' +
  '<summary>Background command &quot;make check&quot; completed (exit code 0)</summary>\n</job-notification>'

const BASH_STALL_XML =
  '<job-notification>\n<job-id>bg-2</job-id>\n' +
  '<summary>Background command &quot;read -p&quot; appears stalled</summary>\n</job-notification>' +
  '\nLast output:\nProceed? [y/n] <system-reminder>\n\nThe command is likely blocked on an interactive prompt. Kill this job and re-run with piped input (e.g., `echo y | command`) or a non-interactive flag if one exists.'

const AGENT_XML =
  '<job-notification>\n<job-id>agent-1</job-id>\n<tool-use-id>toolu_1</tool-use-id>\n' +
  '<status>completed</status>\n<agent-type>fork</agent-type>\n<duration-ms>1200</duration-ms>\n' +
  '<tokens>42</tokens>\n<tool-uses>1</tool-uses>\n<summary>Background agent "refactor auth" completed</summary>\n' +
  '<result>\nall green &#34;ok&#34;&#xA;second line\n</result>\n</job-notification>'

const BASH_JOB_ENVELOPE =
  '<system-reminder>\nA background command completed:\n' +
  '<job-notification>\n<job-id>bg-1</job-id>\n<status>completed</status>\n' +
  '<summary>Background command &quot;make check&quot; completed (exit code 0)</summary>\n</job-notification>' +
  '\n</system-reminder>'

const AGENT_JOB_ENVELOPE =
  '<system-reminder>\nA background agent completed a job:\n' + AGENT_XML + '\n</system-reminder>'

const CHAHUA_ENVELOPE =
  '<system-reminder>\nThe user sent a new message while you were working:\nhi' +
  '\n\nIMPORTANT: After completing your current task, you MUST address the user\'s message above. Do not ignore it.\n</system-reminder>'

// Unknown reminder-shaped envelopes must classify as null (render as a
// bubble) — the voice-face markers are retired, nothing else matches a bare
// system-reminder wrap.
describe('classifyReminderMessage: unknown envelopes stay null', () => {
  it('a user message that merely mentions retired phrases, or an unmatched envelope, must not classify', () => {
    expect(classifyReminderMessage('The user has switched to the voice interface, said nobody')).toBe(null)
    expect(classifyReminderMessage('<system-reminder>\nplant talk\n</system-reminder>')).toBe(null)
  })
})

describe('isInjectedReminderEnvelope', () => {
  it.each<[string, string, boolean]>([
    ['bash job envelope', BASH_JOB_ENVELOPE, true],
    ['agent job envelope', AGENT_JOB_ENVELOPE, true],
    ['bare bash job notification', BASH_DONE_XML, true],
    ['bare bash stall notification', BASH_STALL_XML, true],
    ['bare agent job notification', AGENT_XML, true],
    ['timestamped assembled form must not match', '[2026-10-13 13:43:05 CST] ' + BASH_JOB_ENVELOPE, false],
    ['job envelope missing suffix', '<system-reminder>\nA background command completed:\n<job-notification>\n</job-notification>', false],
    ['user queued envelope is not a job reminder', CHAHUA_ENVELOPE, false],
    ['message delivery is not a reminder envelope', '<message from="main">\nhi\n</message>', false],
    ['empty text', '', false],
  ])('%s', (_name, text, want) => {
    expect(isInjectedReminderEnvelope(text)).toBe(want)
  })
})

describe('isJobNotificationEnvelope', () => {
  it.each<[string, string, boolean]>([
    ['bash completion', BASH_DONE_XML, true],
    ['bash stall with joint and reminder-bearing tail', BASH_STALL_XML, true],
    ['agent shape', AGENT_XML, true],
    ['stall joint immediately after the head', '<job-notification>\n</job-notification>\nLast output: still waiting', true],
    ['timestamped prefix violates the index-0 rule', '[2026-10-14 09:00:00 CST] ' + BASH_DONE_XML, false],
    ['missing head newline', '<job-notification><job-id>bg-1</job-id>\n</job-notification>', false],
    ['missing terminator', '<job-notification>\n<job-id>bg-1</job-id>', false],
    ['unescaped system-reminder inside the field segment', '<job-notification>\n<summary>s</summary>\n<system-reminder>x</system-reminder>\n</job-notification>', false],
    ['system-reminder inside fields before a stall joint', '<job-notification>\n<system-reminder>x</system-reminder></job-notification>\nLast output: tail', false],
    ['prose before head', 'job done — ' + BASH_DONE_XML, false],
    ['插话 envelope', CHAHUA_ENVELOPE, false],
    ['message envelope', '<message from="main">\nhi\n</message>', false],
    ['legacy wrapped envelope', BASH_JOB_ENVELOPE, false],
    ['empty text', '', false],
  ])('%s', (_name, text, want) => {
    expect(isJobNotificationEnvelope(text)).toBe(want)
  })
})

describe('isLegacyJobReminderEnvelope', () => {
  it.each<[string, string, boolean]>([
    ['bash job envelope', BASH_JOB_ENVELOPE, true],
    ['agent job envelope', AGENT_JOB_ENVELOPE, true],
    ['bare bash form', BASH_DONE_XML, false],
    ['bare agent form', AGENT_XML, false],
    ['bare stall', BASH_STALL_XML, false],
    ['timestamped assembled form', '[2026-10-13 13:43:05 CST] ' + BASH_JOB_ENVELOPE, false],
    ['插话 envelope', CHAHUA_ENVELOPE, false],
    ['message envelope', '<message from="main">\nhi\n</message>', false],
    ['empty text', '', false],
  ])('%s', (_name, text, want) => {
    expect(isLegacyJobReminderEnvelope(text)).toBe(want)
  })
})

describe('unwrapEnvelopeDisplay', () => {
  it.each<[string, string, string | null]>([
    // Arm 1 — message delivery: decoded body only, no from line.
    [
      'message delivery with full escape alphabet and CJK',
      '<message from="e2">\nq&#34;q a&#39;l l&lt;t g&gt;t 配置 tab[&#x9;] nl[&#xA;] cr[&#xD;] amp &amp;\n</message>',
      'q"q a\'l l<t g>t 配置 tab[\t] nl[\n] cr[\r] amp &',
    ],
    [
      'literal entity text single-decodes',
      '<message from="main">\nsay &amp;quot;hi&amp;quot;\n</message>',
      'say &quot;hi&quot;',
    ],
    // Arm 2 — bare job notification: summary + result, machine fields hidden.
    ['agent notification with escaped result', AGENT_XML, 'Background agent "refactor auth" completed\n\nall green "ok"\nsecond line'],
    [
      'agent notification with empty result keeps summary only',
      '<job-notification>\n<job-id>agent-2</job-id>\n<status>completed</status>\n<agent-type>fork</agent-type>\n<summary>Background agent "cleanup" completed</summary>\n<result>\n\n</result>\n</job-notification>',
      'Background agent "cleanup" completed',
    ],
    ['bash completion is summary line only', BASH_DONE_XML, 'Background command "make check" completed (exit code 0)'],
    [
      'bash stall renders joint tail with boilerplate',
      '<job-notification>\n<job-id>bg-2</job-id>\n<summary>Background command &quot;read -p&quot; appears stalled</summary>\n</job-notification>\nLast output:\nProceed? [y/n]\n\nThe command is likely blocked on an interactive prompt. Kill this job and re-run with piped input (e.g., `echo y | command`) or a non-interactive flag if one exists.',
      'Background command "read -p" appears stalled\n\nProceed? [y/n]\n\nThe command is likely blocked on an interactive prompt. Kill this job and re-run with piped input (e.g., `echo y | command`) or a non-interactive flag if one exists.',
    ],
    [
      'bash stall tail stays verbatim, summary decodes',
      '<job-notification>\n<job-id>bg-3</job-id>\n<summary>Background command &quot;can\'t wait&quot; appears stalled</summary>\n</job-notification>\nLast output:\ngot &amp; input\n\nThe command is likely blocked on an interactive prompt. Kill this job and re-run with piped input (e.g., `echo y | command`) or a non-interactive flag if one exists.',
      'Background command "can\'t wait" appears stalled\n\ngot &amp; input\n\nThe command is likely blocked on an interactive prompt. Kill this job and re-run with piped input (e.g., `echo y | command`) or a non-interactive flag if one exists.',
    ],
    ['bare notification without a summary tag falls back to inner segment', '<job-notification>\n<job-id>bg-9</job-id>\n</job-notification>', '<job-id>bg-9</job-id>'],
    ['unclosed summary tag falls back to inner segment', '<job-notification>\n<summary>partial\n</job-notification>', '<summary>partial'],
    // Arm 3 — single-layer system-reminder: body only.
    ['generic system-reminder body', '<system-reminder>\njust a note\n</system-reminder>', 'just a note'],
    ['插话 envelope matches arm 3 with boilerplate body', CHAHUA_ENVELOPE, 'The user sent a new message while you were working:\nhi\n\nIMPORTANT: After completing your current task, you MUST address the user\'s message above. Do not ignore it.'],
    // Negatives.
    ['legacy wrapped job envelope', BASH_JOB_ENVELOPE, null],
    ['plain text', 'hello world', null],
    ['bare job-notification without head newline', '<job-notification><job-id>bg-1</job-id>\n</job-notification>', null],
    ['system-reminder head without tail', '<system-reminder>\njust a note', null],
    ['system-reminder without head newline', '<system-reminder>just a note</system-reminder>', null],
  ])('%s', (_name, text, want) => {
    expect(unwrapEnvelopeDisplay(text)).toBe(want)
  })
})

describe('countStreamBlocks', () => {
  it('counts an empty array as 0', () => {
    expect(countStreamBlocks([])).toBe(0)
  })
  it('counts top-level blocks of every kind', () => {
    const blocks: Block[] = [
      { kind: 'text', id: '', text: 'a' },
      { kind: 'user', id: '', text: 'b' },
      { kind: 'image', id: '', src: 'data:image/png;base64,xxx' },
      {
        kind: 'thinking', id: '', text: 'c', durationNs: 0, active: false, startedAt: 0,
      },
    ]
    expect(countStreamBlocks(blocks)).toBe(4)
  })
  it('counts nested tool children recursively', () => {
    const blocks: Block[] = [
      { kind: 'text', id: '', text: 'a' },
      {
        kind: 'tool', id: 't1', name: 'Agent', summary: '',
        state: 'running', timingNs: 0, displayOutput: '', startedAt: 0,
        children: [
          { kind: 'text', id: '', text: 'sub' },
          {
            kind: 'tool', id: 't2', name: 'Read', summary: '',
            state: 'done', timingNs: 0, displayOutput: 'out', startedAt: 0,
            children: [
              { kind: 'text', id: '', text: 'deep' },
            ],
          },
        ],
      },
    ]
    expect(countStreamBlocks(blocks)).toBe(5)
  })
})

describe('streamTextChars', () => {
  it('counts an empty array as 0', () => {
    expect(streamTextChars([])).toBe(0)
  })
  it('sums text/user/thinking text and tool displayOutput, images contribute 0', () => {
    const blocks: Block[] = [
      { kind: 'text', id: '', text: 'abc' },
      { kind: 'user', id: '', text: 'de' },
      { kind: 'image', id: '', src: 'data:image/png;base64,xxxxxx' },
      { kind: 'document', id: '', name: 'f.pdf', size: 10 },
      { kind: 'thinking', id: '', text: 'ghi', durationNs: 0, active: false, startedAt: 0 },
      {
        kind: 'tool', id: 't1', name: 'Bash', summary: '',
        state: 'done', timingNs: 0, displayOutput: 'jkl', startedAt: 0,
        children: [
          { kind: 'thinking', id: '', text: 'mn', durationNs: 0, active: false, startedAt: 0 },
          {
            kind: 'tool', id: 't2', name: 'Read', summary: '',
            state: 'done', timingNs: 0, displayOutput: 'opq', startedAt: 0, children: [],
          },
        ],
      },
    ]
    expect(streamTextChars(blocks)).toBe(3 + 2 + 3 + 3 + 2 + 3)
  })
  it('treats omitted wire fields (JSON omitempty) as empty, never throws', () => {
    const sparse = [
      { kind: 'thinking', id: '', durationNs: 0, active: false, startedAt: 0 },
      { kind: 'tool', id: 't1', name: 'Agent', state: 'running', children: undefined },
    ] as unknown as Block[]
    expect(streamTextChars(sparse)).toBe(0)
    expect(countStreamBlocks(sparse)).toBe(2)
  })
})

// The marker prefix lives in the Go connector (the server is what stores it);
// the TS mirror only renders and strips it. If the two literals drift, live
// rows and their replayed rows disagree and abort-rewind's text match misses.
describe('VOICE_MSG_MARKER mirror', () => {
  it('equals the Go const VoiceMsgMarker literal', () => {
    // Stryker sandboxes copy only web/ui into .stryker-tmp/sandbox-N/, so a
    // sandbox src dir sits two levels deeper than the real one. Both candidate
    // roots are probed and a miss everywhere still fails the test.
    const goPath = [
      resolve(__dirname, '../../../pkg/context/voice_prompt.go'),
      resolve(__dirname, '../../../../../pkg/context/voice_prompt.go'),
    ].find((p) => existsSync(p))
    if (!goPath) throw new Error('pkg/context/voice_prompt.go not found')
    const goSrc = readFileSync(goPath, 'utf-8')
    const m = goSrc.match(/^const VoiceMsgMarker = "((?:[^"\\]|\\.)*)"/m)
    if (!m) throw new Error('const VoiceMsgMarker not found in pkg/context/voice_prompt.go')
    // Go source literals are already JS-escapable for this constant.
    expect(JSON.parse(`"${m[1]}"`)).toBe(VOICE_MSG_MARKER)
  })
})

describe('stripVoiceMarker', () => {
  it('strips a leading marker', () => {
    expect(stripVoiceMarker('[voice] 你好。')).toBe('你好。')
  })
  it('leaves marker-less text untouched', () => {
    expect(stripVoiceMarker('你好')).toBe('你好')
  })
  it('strips the leading marker only', () => {
    expect(stripVoiceMarker('[voice] mid [voice] tail')).toBe('mid [voice] tail')
  })
  it('marker alone empties the text', () => {
    expect(stripVoiceMarker('[voice] ')).toBe('')
  })
  it('empty string stays empty', () => {
    expect(stripVoiceMarker('')).toBe('')
  })
})

describe('formatDuration', () => {
  it.each([
    [0.34, '0.3s'],
    [5, '5s'],
    [59, '59s'],
    [75, '1m 15s'],
    [3600, '1h 0m 0s'],
    [3661, '1h 1m 1s'],
  ])('%fs formats to %s', (seconds, want) => {
    expect(formatDuration(seconds)).toBe(want)
  })
})

describe('formatDurationNs', () => {
  it.each([
    [0, '0s'],
    [-5e9, '0s'],
    [0.3e9, '0.3s'],
    [1.2e9, '1s'],
    [90e9, '1m 30s'],
  ])('%sns formats to %s', (nanos, want) => {
    expect(formatDurationNs(nanos)).toBe(want)
  })
})

describe('formatTokenCount', () => {
  it.each([
    [0, '0'],
    [999, '999'],
    [1000, '1.0k'],
    [1024 * 1024, '1.0M'],
    [1024 * 1024 * 1024, '1.0G'],
    [1.5 * 1024 * 1024 * 1024, '1.5G'],
  ])('%d formats to %s', (n, want) => {
    expect(formatTokenCount(n)).toBe(want)
  })
})

describe('parseDurationFromOutput mutation kills', () => {
  it('JSON number payload decodes to a non-string and yields 0', () => {
    // decoded=42 is not a string and has no prefix: both arms must return 0
    // without the string-only guard crashing on startsWith.
    expect(parseDurationFromOutput('42')).toBe(0)
  })

  it('no-prefix string with a later bracket still yields 0', () => {
    expect(parseDurationFromOutput('aaaaaaaaaaaa 7]')).toBe(0)
  })

  it('inner "s" before the end (no trailing s) yields 0', () => {
    expect(parseDurationFromOutput('[Tool spent s1]')).toBe(0)
  })
})

describe('positionAnchoredPopup', () => {
  it('anchors left to the trigger and bottoms gap-above its top', () => {
    vi.stubGlobal('innerHeight', 800)
    try {
      const trigger = document.createElement('button')
      trigger.getBoundingClientRect = () =>
        ({ left: 50, top: 100, right: 150, bottom: 140, width: 100, height: 40, x: 50, y: 100, toJSON: () => ({}) }) as DOMRect
      const popup = document.createElement('div')
      positionAnchoredPopup(popup, trigger)
      expect(popup.style.left).toBe('50px')
      expect(popup.style.bottom).toBe('706px')
    } finally {
      vi.unstubAllGlobals()
    }
  })
})

describe('bindLongPress mouseleave', () => {
  it('mouseleave cancels the mouse-path timer before 500ms', () => {
    vi.useFakeTimers()
    try {
      const el = document.createElement('div')
      const onTrigger = vi.fn()
      bindLongPress(el, onTrigger, { useMouse: true })
      el.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
      vi.advanceTimersByTime(300)
      el.dispatchEvent(new MouseEvent('mouseleave', { bubbles: true }))
      vi.advanceTimersByTime(500)
      expect(onTrigger).not.toHaveBeenCalled()
    } finally {
      vi.useRealTimers()
    }
  })
})

describe('createPopupHost lazy append guard', () => {
  it('reopen does not move the panel behind elements appended after it', () => {
    document.body.innerHTML = ''
    const trigger = document.createElement('button')
    const panel = document.createElement('div')
    document.body.append(trigger, panel)
    const host = createPopupHost({ trigger, panel })
    host.open()
    const marker = document.createElement('div')
    document.body.appendChild(marker)
    host.close()
    host.open()
    const kids = [...document.body.children]
    expect(kids.indexOf(panel)).toBeLessThan(kids.indexOf(marker))
  })

  it('a second open() on an open host does not re-fire onOpen', () => {
    document.body.innerHTML = ''
    const trigger = document.createElement('button')
    const panel = document.createElement('div')
    const onOpen = vi.fn()
    const host = createPopupHost({ trigger, panel, onOpen })
    host.open()
    host.open()
    expect(onOpen).toHaveBeenCalledTimes(1)
  })

  it('a second close() on a closed host does not re-fire onClose', () => {
    document.body.innerHTML = ''
    const trigger = document.createElement('button')
    const panel = document.createElement('div')
    const onClose = vi.fn()
    const host = createPopupHost({ trigger, panel, onClose })
    host.open()
    host.close()
    host.close()
    expect(onClose).toHaveBeenCalledTimes(1)
  })
})

// The desktop shell registers the chat column as the popup boundary so a
// viewport-centered popup (which would land on the pane) centers on the
// column instead. Phone layout has no boundary and must stay class-only.
describe('popup boundary (desktop shell)', () => {
  const rect = (r: Partial<DOMRect>): DOMRect =>
    ({ left: 0, top: 0, right: 0, bottom: 0, width: 0, height: 0, x: 0, y: 0, toJSON: () => ({}), ...r }) as DOMRect

  function setup(boundary: Partial<DOMRect> | null) {
    document.body.innerHTML = ''
    if (boundary) {
      const main = document.createElement('div')
      main.getBoundingClientRect = () => rect(boundary)
      setPopupBoundary(main)
    } else {
      setPopupBoundary(null)
    }
    const trigger = document.createElement('button')
    document.body.appendChild(trigger)
    return { trigger }
  }

  afterEach(() => {
    setPopupBoundary(null)
    vi.restoreAllMocks()
  })

  // jsdom loads no Tailwind stylesheet, so a class-capped panel reports
  // max-width "none"; this feeds the real-browser computed value in.
  function stubMaxWidth(value: string) {
    const real = window.getComputedStyle.bind(window)
    vi.spyOn(window, 'getComputedStyle').mockImplementation(
      ((el: Element) => {
        const cs = real(el)
        Object.defineProperty(cs, 'maxWidth', { value, configurable: true })
        return cs
      }) as typeof window.getComputedStyle,
    )
  }

  it('centered panel: left = boundary center, maxWidth = the panel cap, no inline top', () => {
    stubMaxWidth('384px')
    const { trigger } = setup({ left: 288, top: 0, width: 480, right: 768 })
    const panel = createPopupPanel()
    createPopupHost({ trigger, panel }).open()
    expect(panel.style.left).toBe('528px')
    // The class top (env(safe-area-inset-top) + 3rem) is viewport-relative
    // already; an inline top would drop the safe-area term.
    expect(panel.style.top).toBe('')
    expect(panel.style.maxWidth).toBe('384px')
    // The class transform still owns the centering shift.
    expect(panel.className).toContain('-translate-x-1/2')
    expect(panel.style.transform).toBe('')
  })

  it('a panel with a wider cap (context popover max-w-md) keeps it over the base 384', () => {
    stubMaxWidth('448px')
    const { trigger } = setup({ left: 288, top: 0, width: 480, right: 768 })
    const panel = createPopupPanel({ className: 'max-w-md' })
    createPopupHost({ trigger, panel }).open()
    expect(panel.style.maxWidth).toBe('448px')
  })

  it('narrow column: the column bound wins over the cap, width - 16', () => {
    stubMaxWidth('448px')
    const { trigger } = setup({ left: 288, top: 0, width: 300, right: 588 })
    const panel = createPopupPanel({ className: 'max-w-md' })
    createPopupHost({ trigger, panel }).open()
    expect(panel.style.left).toBe('438px')
    expect(panel.style.maxWidth).toBe('284px')
  })

  it('no computed cap (max-width none): the column bound alone', () => {
    const { trigger } = setup({ left: 288, top: 0, width: 480, right: 768 })
    const panel = document.createElement('div')
    panel.className = 'left-1/2'
    createPopupHost({ trigger, panel }).open()
    expect(panel.style.maxWidth).toBe('464px')
  })

  it('a boundary offset from the viewport top leaves top to the class rule', () => {
    const { trigger } = setup({ left: 288, top: 40, width: 480, right: 768 })
    const panel = createPopupPanel()
    createPopupHost({ trigger, panel }).open()
    expect(panel.style.left).toBe('528px')
    expect(panel.style.top).toBe('')
  })

  it('close clears the inline placement so a later phone open falls back to the classes', () => {
    const { trigger } = setup({ left: 288, top: 0, width: 480, right: 768 })
    const panel = createPopupPanel()
    const host = createPopupHost({ trigger, panel })
    host.open()
    expect(panel.style.left).toBe('528px')
    host.close()
    expect(panel.style.left).toBe('')
    expect(panel.style.maxWidth).toBe('')
  })

  it('no boundary: open leaves the class-only rule untouched', () => {
    const { trigger } = setup(null)
    const panel = createPopupPanel()
    createPopupHost({ trigger, panel }).open()
    expect(panel.classList.contains('hidden')).toBe(false)
    expect(panel.style.left).toBe('')
    expect(panel.style.maxWidth).toBe('')
  })

  it('bottom variant: centered horizontally like the top variant', () => {
    stubMaxWidth('384px')
    const { trigger } = setup({ left: 288, top: 0, width: 480, right: 768 })
    const panel = createPopupPanel({ bottom: true })
    createPopupHost({ trigger, panel }).open()
    expect(panel.className).toContain('bottom-20')
    expect(panel.style.left).toBe('528px')
    expect(panel.style.maxWidth).toBe('384px')
  })

  describe('right-anchored panel (task popover: right-5 left-auto)', () => {
    const openTaskPopover = (boundary: Partial<DOMRect> | null) => {
      vi.stubGlobal('innerWidth', 1200)
      const { trigger } = setup(boundary)
      const panel = createPopupPanel({ bottom: true, className: 'right-5 left-auto translate-x-0' })
      const host = createPopupHost({ trigger, panel })
      host.open()
      return { panel, host }
    }

    it('right = viewport width - column right + the right-5 gap; left/maxWidth/bottom stay with the classes', () => {
      const { panel } = openTaskPopover({ left: 288, top: 0, width: 480, right: 768 })
      expect(panel.style.right).toBe('452px')
      expect(panel.style.left).toBe('')
      expect(panel.style.maxWidth).toBe('')
      // The column bottom is the viewport bottom, so bottom-20 needs no
      // inline twin.
      expect(panel.style.bottom).toBe('')
      expect(panel.className).toContain('bottom-20')
    })

    it('close clears the inline right: the popover element is reused across opens', () => {
      const { panel, host } = openTaskPopover({ left: 288, top: 0, width: 480, right: 768 })
      expect(panel.style.right).toBe('452px')
      host.close()
      expect(panel.style.right).toBe('')
    })

    it('no boundary: open leaves the class-only right-5 rule untouched', () => {
      const { panel } = openTaskPopover(null)
      expect(panel.classList.contains('hidden')).toBe(false)
      expect(panel.style.right).toBe('')
    })

    it('a panel that is not right-anchored (one marker or none) gets no placement and keeps a caller-owned inline right through close', () => {
      vi.stubGlobal('innerWidth', 1200)
      const { trigger } = setup({ left: 288, top: 0, width: 480, right: 768 })
      for (const classes of ['right-5', 'left-auto', 'fixed']) {
        const panel = document.createElement('div')
        panel.className = classes
        panel.style.right = '7px'
        const host = createPopupHost({ trigger, panel })
        host.open()
        expect(panel.style.right).toBe('7px')
        host.close()
        expect(panel.style.right).toBe('7px')
      }
    })
  })

    it('close only strips the boundary placement: an anchored popup keeps its own inline left', () => {
      const { trigger } = setup({ left: 288, top: 0, width: 480, right: 768 })
      const card = document.createElement('button')
      card.getBoundingClientRect = () => rect({ left: 400, top: 700 })
      const panel = createAnchoredPopup()
      const host = createPopupHost({ trigger, panel, onOpen: () => positionAnchoredPopup(panel, card) })
      host.open()
      expect(panel.style.left).toBe('400px')
      host.close()
      expect(panel.style.left).toBe('400px')
    })

  describe('positionAnchoredPopup', () => {
    function anchored(triggerRect: Partial<DOMRect>, popupWidth: number) {
      const trigger = document.createElement('button')
      trigger.getBoundingClientRect = () => rect(triggerRect)
      const popup = document.createElement('div')
      Object.defineProperty(popup, 'offsetWidth', { value: popupWidth })
      return { trigger, popup }
    }

    it('trigger edge crossing the boundary right inset shifts the popup left', () => {
      vi.stubGlobal('innerHeight', 800)
      try {
        setup({ left: 288, top: 0, width: 480, right: 768 })
        const { trigger, popup } = anchored({ left: 700, top: 100 }, 200)
        positionAnchoredPopup(popup, trigger)
        expect(popup.style.left).toBe('560px')
        expect(popup.style.bottom).toBe('706px')
      } finally {
        vi.unstubAllGlobals()
      }
    })

    it('trigger edge inside the boundary keeps the trigger left', () => {
      setup({ left: 288, top: 0, width: 480, right: 768 })
      const { trigger, popup } = anchored({ left: 300, top: 100 }, 200)
      positionAnchoredPopup(popup, trigger)
      expect(popup.style.left).toBe('300px')
    })

    it('the shift never lands left of boundary.left + 8', () => {
      setup({ left: 288, top: 0, width: 480, right: 768 })
      const { trigger, popup } = anchored({ left: 100, top: 100 }, 600)
      positionAnchoredPopup(popup, trigger)
      expect(popup.style.left).toBe('296px')
    })

    it('no boundary: trigger left, no clamping', () => {
      setup(null)
      const { trigger, popup } = anchored({ left: 700, top: 100 }, 200)
      positionAnchoredPopup(popup, trigger)
      expect(popup.style.left).toBe('700px')
    })
  })
})

describe('timeDividerLabel boundary kills', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  it('exactly 6 days ago is still a weekday label', () => {
    vi.useFakeTimers()
    const now = new Date(2026, 6, 18, 10, 0).getTime()
    vi.setSystemTime(now)
    const curr = now - 6 * 24 * 3600 * 1000
    const weekday = new Intl.DateTimeFormat('en-US', { weekday: 'long' }).format(curr)
    const label = timeDividerLabel(null, curr, 'en-US')
    expect(label.startsWith(weekday + ' ')).toBe(true)
  })

  it('same-year 10-day label omits the year; prior-year includes it (exact)', () => {
    vi.useFakeTimers()
    const now = new Date(2026, 6, 18, 10, 0).getTime()
    vi.setSystemTime(now)
    const sameYear = now - 10 * 24 * 3600 * 1000
    expect(timeDividerLabel(null, sameYear, 'en-US')).toBe(
      new Intl.DateTimeFormat('en-US', { month: 'short', day: 'numeric' }).format(sameYear) +
        ' ' +
        new Intl.DateTimeFormat('en-US', { hour: 'numeric', minute: '2-digit' }).format(sameYear),
    )
    vi.setSystemTime(new Date(2026, 0, 5, 10, 0).getTime())
    const priorYear = new Date(2025, 11, 25, 10, 0).getTime()
    expect(timeDividerLabel(null, priorYear, 'en-US')).toBe(
      new Intl.DateTimeFormat('en-US', { month: 'short', day: 'numeric', year: 'numeric' }).format(priorYear) +
        ' ' +
        new Intl.DateTimeFormat('en-US', { hour: 'numeric', minute: '2-digit' }).format(priorYear),
    )
  })

  it('omitted locale falls back to navigator.language', () => {
    vi.useFakeTimers()
    const now = new Date(2026, 6, 18, 10, 0).getTime()
    vi.setSystemTime(now)
    expect(timeDividerLabel(null, now)).toMatch(/Today|今天/)
  })

  it('with navigator absent the en-US fallback still formats', () => {
    vi.useFakeTimers()
    vi.stubGlobal('navigator', undefined)
    try {
      const now = new Date(2026, 6, 18, 10, 0).getTime()
      vi.setSystemTime(now)
      expect(timeDividerLabel(null, now)).toMatch(/^Today\b/)
    } finally {
      vi.unstubAllGlobals()
      vi.useRealTimers()
    }
  })
})

describe('unwrapQueuedReminder partial envelope', () => {
  it('prefix without suffix yields null', () => {
    expect(
      unwrapQueuedReminder(
        '<system-reminder>\nThe user sent a new message while you were working:\nhi',
      ),
    ).toBeNull()
  })
})

describe('message-delivery envelope negatives', () => {
  it('no head but an id-shaped span and suffix is not a delivery', () => {
    expect(unwrapEnvelopeDisplay('xxxxxxxxxxxxxxxxxxmain" tail </message>')).toBeNull()
  })

  it('head with no closing quote and no suffix is not a delivery', () => {
    expect(unwrapEnvelopeDisplay('<message from="abc')).toBeNull()
  })
})

describe('classifyReminderMessage command rows', () => {
  const wrap = (xml: string) =>
    '<system-reminder>\nA background command completed:\n' + xml + '\n</system-reminder>'

  it('no summary falls back to job-id in the summary text', () => {
    const row = classifyReminderMessage(
      wrap('<job-notification>\n<job-id>bg-7</job-id>\n</job-notification>'),
    )
    expect(row).toEqual({ name: 'Reminder', summary: 'command bg-7', body: wrap('<job-notification>\n<job-id>bg-7</job-id>\n</job-notification>') })
  })

  it('no quoted span and no job-id renders the bare "command" summary', () => {
    const row = classifyReminderMessage(
      wrap('<job-notification>\n<summary>stalled</summary>\n</job-notification>'),
    )
    expect(row?.name).toBe('Reminder')
    expect(row?.summary).toBe('command')
  })

  it('status without an exit code renders desc · status', () => {
    const row = classifyReminderMessage(
      wrap(
        '<job-notification>\n<job-id>bg-4</job-id>\n<status>running</status>\n' +
          '<summary>Background command &quot;read -p&quot; appears stalled</summary>\n</job-notification>',
      ),
    )
    expect(row?.name).toBe('Reminder')
    expect(row?.summary).toBe('command read -p · running')
  })

  it('multi-digit exit codes keep every digit', () => {
    const row = classifyReminderMessage(
      wrap(
        '<job-notification>\n<job-id>bg-8</job-id>\n' +
          '<summary>Background command &quot;big&quot; completed (exit code 10)</summary>\n</job-notification>',
      ),
    )
    expect(row?.summary).toBe('command big · exit 10')
  })
})

describe('classifyReminderMessage agent rows', () => {
  const wrapAgent = (xml: string) =>
    '<system-reminder>\nA background agent completed a job:\n' + xml + '\n</system-reminder>'

  it('agent-type plus status renders "agent <type> · <status>"', () => {
    const row = classifyReminderMessage(
      wrapAgent(
        '<job-notification>\n<job-id>agent-1</job-id>\n<status>completed</status>\n' +
          '<agent-type>fork</agent-type>\n<summary>Background agent &quot;r&quot; completed</summary>\n</job-notification>',
      ),
    )
    expect(row?.name).toBe('Reminder')
    expect(row?.summary).toBe('agent fork · completed')
  })

  it('missing agent-type falls back to the job-id noun', () => {
    const row = classifyReminderMessage(
      wrapAgent('<job-notification>\n<job-id>e1</job-id>\n</job-notification>'),
    )
    expect(row?.name).toBe('Reminder')
    expect(row?.summary).toBe('agent e1')
  })

  it('neither agent-type nor job-id renders the bare "agent" summary', () => {
    const row = classifyReminderMessage(
      wrapAgent('<job-notification>\n<summary>s</summary>\n</job-notification>'),
    )
    expect(row?.name).toBe('Reminder')
    expect(row?.summary).toBe('agent')
  })

  it('agent-type without a status omits the status half', () => {
    const row = classifyReminderMessage(
      wrapAgent(
        '<job-notification>\n<job-id>agent-2</job-id>\n<agent-type>fork</agent-type>\n</job-notification>',
      ),
    )
    expect(row?.summary).toBe('agent fork')
  })
})

describe('messageDeliveryDisplay newline trims', () => {
  it('unpadded body stays total; trailing-only newline is dropped', () => {
    expect(unwrapEnvelopeDisplay('<message from="m">ab</message>')).toBe('ab')
    expect(unwrapEnvelopeDisplay('<message from="m">ab\n</message>')).toBe('ab')
  })
})

describe('jobNotificationDisplay result padding', () => {
  const notif = (result: string) =>
    `<job-notification>\n<job-id>bg-9</job-id>\n<summary>S</summary>\n${result}\n</job-notification>`

  it('result without padding newlines keeps every character', () => {
    expect(unwrapEnvelopeDisplay(notif('<result>ab</result>'))).toBe('S\n\nab')
  })

  it('leading-only newline is trimmed once', () => {
    expect(unwrapEnvelopeDisplay(notif('<result>\nab</result>'))).toBe('S\n\nab')
  })

  it('whitespace-only result appends nothing', () => {
    expect(unwrapEnvelopeDisplay(notif('<result>\n  \n</result>'))).toBe('S')
  })
})

describe('unwrapEnvelopeDisplay arm-3 head', () => {
  it('prose before the bare suffix is not an arm-3 body', () => {
    expect(unwrapEnvelopeDisplay('blah\n</system-reminder>')).toBeNull()
  })
})

describe('streamTextChars empty text', () => {
  it('empty-string text contributes zero characters', () => {
    expect(streamTextChars([{ kind: 'text', id: '', text: '' }])).toBe(0)
  })
})

describe('formatDuration minute boundary', () => {
  it('exactly 60s formats as a minute pair', () => {
    expect(formatDuration(60)).toBe('1m 0s')
  })
})

describe('stripAnsi', () => {
  it('strips multi-parameter CSI sequences whole', () => {
    expect(stripAnsi('\x1b[31;42mdone\x1b[0m')).toBe('done')
  })
})

describe('createOutsideClick unit', () => {
  it('remove() disarms the handler so later outside mousedowns do nothing', () => {
    document.body.innerHTML = ''
    const trigger = document.createElement('button')
    const panel = document.createElement('div')
    document.body.append(trigger, panel)
    const onClose = vi.fn()
    const oc = createOutsideClick(trigger, panel, onClose)
    oc.add()
    oc.remove()
    document.body.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
    expect(onClose).not.toHaveBeenCalled()
  })
})

describe('isImeKeyEvent', () => {
  it('isComposing=true is an IME key (modern browsers)', () => {
    expect(isImeKeyEvent(new KeyboardEvent('keydown', { isComposing: true }))).toBe(true)
  })

  it('keyCode 229 alone is an IME key (old Safari / some IMEs never set isComposing)', () => {
    expect(isImeKeyEvent(new KeyboardEvent('keydown', { keyCode: 229 }))).toBe(true)
  })

  it('both signals together are an IME key', () => {
    expect(isImeKeyEvent(new KeyboardEvent('keydown', { isComposing: true, keyCode: 229 }))).toBe(
      true,
    )
  })

  it('a plain Enter keydown is not an IME key', () => {
    expect(isImeKeyEvent(new KeyboardEvent('keydown', { key: 'Enter' }))).toBe(false)
  })
})

describe('extractAgentBrief', () => {
  it('Agent input with a prompt returns it verbatim (CJK preserved)', () => {
    const input = { description: 'd', prompt: '全文任务书\n第二行', subagent_type: 'Executor' }
    expect(extractAgentBrief('Agent', input)).toBe('全文任务书\n第二行')
  })

  it('non-Agent tool names never yield a brief', () => {
    expect(extractAgentBrief('Bash', { prompt: 'x' })).toBe('')
    expect(extractAgentBrief('', { prompt: 'x' })).toBe('')
  })

  it('null / primitive / promptless / non-string prompt inputs yield empty', () => {
    expect(extractAgentBrief('Agent', null)).toBe('')
    expect(extractAgentBrief('Agent', undefined)).toBe('')
    expect(extractAgentBrief('Agent', 'just a string')).toBe('')
    expect(extractAgentBrief('Agent', 42)).toBe('')
    expect(extractAgentBrief('Agent', {})).toBe('')
    expect(extractAgentBrief('Agent', { prompt: 42 })).toBe('')
    expect(extractAgentBrief('Agent', { prompt: '' })).toBe('')
  })

  it('a prompt over 16384 chars truncates to 16384 chars + "..." suffix', () => {
    const long = 'a'.repeat(16385)
    const got = extractAgentBrief('Agent', { prompt: long })
    expect(got.length).toBe(16387)
    expect(got.endsWith('...')).toBe(true)
    expect(got.startsWith('a'.repeat(100))).toBe(true)
    expect(got).not.toBe(long)
  })

  it('a prompt of exactly 16384 chars passes through untruncated', () => {
    const exact = 'a'.repeat(16384)
    expect(extractAgentBrief('Agent', { prompt: exact })).toBe(exact)
  })

  it('a surrogate-pair prompt over 16384 UTF-16 units but within 16384 runes is not split', () => {
    // 9000 emoji = 18000 UTF-16 units — the naive length check treats it as
    // over-cap, but the rune spread sees 9000 runes ≤ 16384 and passes it
    // through unsplit. (8000 would be 16000 units and exit at the fast path.)
    const emojiPrompt = '🦊'.repeat(9000)
    expect(extractAgentBrief('Agent', { prompt: emojiPrompt })).toBe(emojiPrompt)
  })

  it('a prompt of exactly 16384 astral code points (32768 UTF-16 units) passes through untruncated', () => {
    // 32768 units clears the fast path; 16384 runes sits exactly on the
    // rune-count cap — a `<` there would wrongly append "...".
    const exact = '🦊'.repeat(16384)
    expect(extractAgentBrief('Agent', { prompt: exact })).toBe(exact)
  })

  it('a surrogate pair straddling the cap truncates at the rune boundary without a lone surrogate', () => {
    // 16383 ASCII + 3 emoji = 16386 runes (16389 UTF-16 units): truncation
    // must cut at 16384 RUNES — ending mid-emoji-pair is the bug this pins.
    const emojiPrompt = 'a'.repeat(16383) + '🦊'.repeat(3)
    const got = extractAgentBrief('Agent', { prompt: emojiPrompt })
    expect(got.endsWith('...')).toBe(true)
    const body = [...got.slice(0, -3)]
    expect(body.length).toBe(16384)
    expect(body.every((ch) => ch === 'a' || ch === '🦊')).toBe(true)
    expect(body[body.length - 1]).toBe('🦊')
    expect(got.length).toBe(16383 + 2 + 3)  // 16383 BMP units + 1 astral pair + "..."
  })
})

describe('agentToolDisplayName', () => {
  it('Agent with a real subagent_type is named after it', () => {
    expect(agentToolDisplayName('Agent', { subagent_type: 'Executor' })).toBe('Agent Executor')
  })
  it('non-Agent tool names pass through untouched even with a subagent_type', () => {
    expect(agentToolDisplayName('Bash', { subagent_type: 'Executor' })).toBe('Bash')
    expect(agentToolDisplayName('', { subagent_type: 'Executor' })).toBe('')
  })
  it('null / non-object / typeless inputs keep the plain name (server parity)', () => {
    // Mirrors connector.go historyAgentToolName: undecodable input and an
    // absent type must render exactly what the replayed block renders.
    expect(agentToolDisplayName('Agent', null)).toBe('Agent')
    expect(agentToolDisplayName('Agent', undefined)).toBe('Agent')
    expect(agentToolDisplayName('Agent', 'just a string')).toBe('Agent')
    expect(agentToolDisplayName('Agent', 42)).toBe('Agent')
    expect(agentToolDisplayName('Agent', {})).toBe('Agent')
    expect(agentToolDisplayName('Agent', { prompt: 'x' })).toBe('Agent')
  })
  it('empty, non-string and fork types keep the plain name', () => {
    // "fork" is the runtime type fork spawns resolve to, not a display type.
    expect(agentToolDisplayName('Agent', { subagent_type: '' })).toBe('Agent')
    expect(agentToolDisplayName('Agent', { subagent_type: 7 })).toBe('Agent')
    expect(agentToolDisplayName('Agent', { subagent_type: 'fork' })).toBe('Agent')
  })
})

describe('animateTokenValue', () => {
  it('moves a tenth of the gap per frame with a floor step of 1', () => {
    expect(animateTokenValue(0, 5)).toBe(1)
    expect(animateTokenValue(1000, 1500)).toBe(1050)
    expect(animateTokenValue(1400, 1500)).toBe(1410)
  })
  it('converges in ~1s regardless of magnitude', () => {
    // 4001-gap burst: step 401, straight past the 1000 mark
    expect(animateTokenValue(999, 5000)).toBe(1400)
  })
  it('clamps exactly on the target and never regresses', () => {
    expect(animateTokenValue(500, 500)).toBe(500)
    expect(animateTokenValue(600, 500)).toBe(500)
    expect(animateTokenValue(1400, 1402)).toBe(1401)
  })
})

describe('twoStepConfirm', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  function setup(timeoutMs?: number) {
    const el = document.createElement('button')
    const arm = vi.fn()
    const disarm = vi.fn()
    const confirm = vi.fn()
    twoStepConfirm(
      el,
      timeoutMs === undefined ? { arm, disarm, confirm } : { arm, disarm, confirm, timeoutMs },
    )
    return { el, arm, disarm, confirm }
  }

  it('first click arms without confirming', () => {
    const { el, arm, disarm, confirm } = setup()
    el.click()
    expect(arm).toHaveBeenCalledTimes(1)
    expect(disarm).not.toHaveBeenCalled()
    expect(confirm).not.toHaveBeenCalled()
  })

  it('second click disarms then confirms, each exactly once', () => {
    const { el, arm, disarm, confirm } = setup()
    el.click()
    el.click()
    expect(arm).toHaveBeenCalledTimes(1)
    expect(disarm).toHaveBeenCalledTimes(1)
    expect(confirm).toHaveBeenCalledTimes(1)
  })

  it('a third click re-arms after the confirm instead of confirming again', () => {
    const { el, arm, disarm, confirm } = setup()
    el.click()
    el.click()
    el.click()
    expect(arm).toHaveBeenCalledTimes(2)
    expect(disarm).toHaveBeenCalledTimes(1)
    expect(confirm).toHaveBeenCalledTimes(1)
    // The re-armed cycle confirms on its own second click.
    el.click()
    expect(confirm).toHaveBeenCalledTimes(2)
  })

  it('timeout after the default 5000ms disarms without confirming', () => {
    vi.useFakeTimers()
    const { el, arm, disarm, confirm } = setup()
    el.click()
    vi.advanceTimersByTime(4999)
    expect(disarm).not.toHaveBeenCalled()
    vi.advanceTimersByTime(1)
    expect(disarm).toHaveBeenCalledTimes(1)
    expect(arm).toHaveBeenCalledTimes(1)
    expect(confirm).not.toHaveBeenCalled()
  })

  it('after a timeout the next click re-arms', () => {
    vi.useFakeTimers()
    const { el, arm, disarm, confirm } = setup()
    el.click()
    vi.advanceTimersByTime(5000)
    expect(disarm).toHaveBeenCalledTimes(1)
    el.click()
    expect(arm).toHaveBeenCalledTimes(2)
    expect(confirm).not.toHaveBeenCalled()
    // The re-armed cycle still confirms on the next click.
    el.click()
    expect(disarm).toHaveBeenCalledTimes(2)
    expect(confirm).toHaveBeenCalledTimes(1)
  })

  it('timeoutMs overrides the default window', () => {
    vi.useFakeTimers()
    const { el, disarm, confirm } = setup(1200)
    el.click()
    vi.advanceTimersByTime(1199)
    expect(disarm).not.toHaveBeenCalled()
    vi.advanceTimersByTime(1)
    expect(disarm).toHaveBeenCalledTimes(1)
    expect(confirm).not.toHaveBeenCalled()
  })
})

// Trigger-anchored placement (M9): the header popovers open under their own
// trigger (right edges aligned, 6px gap) instead of viewport-centered.
describe('placePopupAtTrigger', () => {
  const rect = (r: Partial<DOMRect>): DOMRect =>
    ({ left: 0, top: 0, right: 0, bottom: 0, width: 0, height: 0, x: 0, y: 0, toJSON: () => ({}), ...r }) as DOMRect

  function anchored(triggerRect: Partial<DOMRect>, panelW: number, panelH: number) {
    const trigger = document.createElement('button')
    trigger.getBoundingClientRect = () => rect(triggerRect)
    const panel = document.createElement('div')
    // The centered popupPanel marker classes: placement pre-compensates for
    // the class-owned -50% shift, exactly like placePopupInBoundary.
    panel.className = 'left-1/2 -translate-x-1/2'
    Object.defineProperty(panel, 'offsetWidth', { value: panelW })
    Object.defineProperty(panel, 'offsetHeight', { value: panelH })
    return { trigger, panel }
  }

  it('right edge aligns to the trigger right; top is trigger bottom + 6px', () => {
    vi.stubGlobal('innerWidth', 1200)
    vi.stubGlobal('innerHeight', 800)
    try {
      const { trigger, panel } = anchored({ left: 700, right: 760, bottom: 40 }, 200, 300)
      placePopupAtTrigger(panel, trigger)
      // Unshifted left = 760 - 200/2 = 660; the trigger-left clamp
      // (700 + 200/2 = 800) wins — visual left = 800 - 100 = 700 = the
      // trigger's left edge: the panel opens rightward from the click point.
      expect(panel.style.left).toBe('800px')
      expect(panel.style.top).toBe('46px')
    } finally {
      vi.unstubAllGlobals()
    }
  })

  it('a trigger near the right viewport edge clamps the popover inside', () => {
    vi.stubGlobal('innerWidth', 800)
    vi.stubGlobal('innerHeight', 800)
    try {
      // Near the right edge BOTH candidates clamp to the same viewport
      // inset (right: min(645, 640) = 640; left: min(750, 640) = 640) —
      // the panel hugs the inset, never overflowing right.
      const { trigger, panel } = anchored({ left: 600, right: 795, bottom: 40 }, 300, 300)
      placePopupAtTrigger(panel, trigger)
      expect(panel.style.left).toBe('640px')
    } finally {
      vi.unstubAllGlobals()
    }
  })

  it('top clamps above the viewport bottom and floors at 10px', () => {
    vi.stubGlobal('innerWidth', 1200)
    vi.stubGlobal('innerHeight', 500)
    try {
      // maxTop = 500 - 300 - 12 = 188 < trigger bottom + 6.
      const low = anchored({ right: 760, bottom: 490 }, 200, 300)
      placePopupAtTrigger(low.panel, low.trigger)
      expect(low.panel.style.top).toBe('188px')
      // A trigger above the viewport edge floors the top at 10px.
      const high = anchored({ right: 760, bottom: -4 }, 200, 300)
      placePopupAtTrigger(high.panel, high.trigger)
      expect(high.panel.style.top).toBe('10px')
    } finally {
      vi.unstubAllGlobals()
    }
  })

  it('a panel whose anchored spot falls below the inset floor pins the pre-compensated center', () => {
    vi.stubGlobal('innerWidth', 400)
    vi.stubGlobal('innerHeight', 800)
    try {
      // min(right - w/2 = 50, viewport clamp 240) = 50; the trigger-left
      // floor (0 + 150 = 150) wins over that — visual left = 150 - 150 = 0,
      // flush with the trigger's left edge, fully inside the viewport.
      const { trigger, panel } = anchored({ left: 0, right: 200, bottom: 40 }, 300, 300)
      placePopupAtTrigger(panel, trigger)
      expect(panel.style.left).toBe('150px')
      expect(panel.style.top).toBe('46px')
    } finally {
      vi.unstubAllGlobals()
    }
  })

  it('clearPopupPlacement strips the inline left/top of a centered panel', () => {
    const panel = document.createElement('div')
    panel.className = 'left-1/2 -translate-x-1/2'
    panel.style.left = '660px'
    panel.style.top = '46px'
    panel.style.maxWidth = '384px'
    clearPopupPlacement(panel)
    expect(panel.style.left).toBe('')
    expect(panel.style.top).toBe('')
    expect(panel.style.maxWidth).toBe('')
  })

  it('createPopupHost with anchorTrigger places against the trigger and close clears it', () => {
    vi.stubGlobal('innerWidth', 1200)
    vi.stubGlobal('innerHeight', 800)
    try {
      document.body.innerHTML = ''
      const trigger = document.createElement('button')
      trigger.getBoundingClientRect = () => rect({ left: 700, right: 760, bottom: 40 })
      document.body.appendChild(trigger)
      const panel = document.createElement('div')
      panel.className = 'left-1/2 -translate-x-1/2 hidden'
      Object.defineProperty(panel, 'offsetWidth', { value: 200 })
      Object.defineProperty(panel, 'offsetHeight', { value: 300 })
      const host = createPopupHost({ trigger, panel, anchorTrigger: true })
      host.open()
      expect(panel.style.left).toBe('800px')
      expect(panel.style.top).toBe('46px')
      host.close()
      expect(panel.style.left).toBe('')
      expect(panel.style.top).toBe('')
    } finally {
      vi.unstubAllGlobals()
    }
  })

  it('createPopupHost without anchorTrigger keeps the boundary/centered path', () => {
    document.body.innerHTML = ''
    setPopupBoundary(null)
    const trigger = document.createElement('button')
    document.body.appendChild(trigger)
    const panel = createPopupPanel()
    const host = createPopupHost({ trigger, panel })
    host.open()
    expect(panel.style.left).toBe('')
    expect(panel.style.top).toBe('')
    host.close()
  })
})
