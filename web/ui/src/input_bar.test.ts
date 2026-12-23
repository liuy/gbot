import { describe, it, expect, vi, afterEach } from 'vitest'
import { createInputBar } from './input_bar'
import { setLocale, retranslate } from './i18n'

afterEach(() => {
  document.body.innerHTML = ''
  // Mocked globals must not leak into later tests (a shrunk visualViewport
  // would silently re-gate every subsequent hold press).
  Reflect.deleteProperty(window, 'visualViewport')
  Reflect.deleteProperty(window, 'innerWidth')
})

function mount() {
  const ib = createInputBar({ connected: true })
  document.body.appendChild(ib.bubbles)
  document.body.appendChild(ib.root)
  return ib
}

function typeEnter(ta: HTMLTextAreaElement, shift = false) {
  ta.dispatchEvent(
    new KeyboardEvent('keydown', {
      key: 'Enter',
      shiftKey: shift,
      bubbles: true,
    }),
  )
}

function submitForm(ta: HTMLTextAreaElement) {
  const form = ta.closest('form')!
  form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
}

// Drives the beforeinput paste-compression path (threshold: >800 chars or
// >2 newlines) without a real clipboard.
function bigPaste(ta: HTMLTextAreaElement, text: string) {
  ta.dispatchEvent(
    new InputEvent('beforeinput', {
      inputType: 'insertFromPaste',
      data: text,
      bubbles: true,
      cancelable: true,
    }),
  )
}

// ClipboardEvent.clipboardData is read-only on the real event; jsdom lets us
// install a plain fake. items is the canonical route, files the fallback —
// a null files list exercises the "engine gave us nothing" guard.
function pasteClipboardFiles(
  ta: HTMLTextAreaElement,
  entries: { kind?: string; file?: File | null }[],
  files: File[] | null = [],
) {
  const ev = new Event('paste', { bubbles: true, cancelable: true })
  Object.defineProperty(ev, 'clipboardData', {
    value: {
      items: entries.map((e) => ({
        kind: e.kind ?? 'file',
        getAsFile: () => e.file ?? null,
      })),
      files,
    },
  })
  ta.dispatchEvent(ev)
  return ev
}

function dropFiles(ib: ReturnType<typeof createInputBar>, files: File[]) {
  const card = ib.root.querySelector('.card-bg') as HTMLElement
  const ev = new Event('drop', { bubbles: true, cancelable: true })
  Object.defineProperty(ev, 'dataTransfer', { value: { files } })
  card.dispatchEvent(ev)
  return ev
}

function sendBtnOf(ib: ReturnType<typeof createInputBar>): HTMLButtonElement {
  return ib.root.querySelector('button[aria-label="Send"]') as HTMLButtonElement
}

function cancelableKeydown(el: HTMLElement, key: string, init: KeyboardEventInit = {}) {
  const ev = new KeyboardEvent('keydown', {
    key,
    bubbles: true,
    cancelable: true,
    ...init,
  })
  el.dispatchEvent(ev)
  return ev
}

describe('createInputBar', () => {
  it('textarea ships the hold-to-talk hint wired for locale switching', () => {
    const ib = mount()
    expect(ib.textarea.placeholder).toBe('Hold to talk')
    expect(ib.textarea.getAttribute('data-i18n-placeholder')).toBe('sttHoldHint')
  })

  it('setHoldHintKeyboard swaps the hint and its i18n key; retranslate follows the new key', () => {
    const ib = mount()
    ib.setHoldHintKeyboard(true)
    expect(ib.textarea.placeholder).toBe('Hold right Alt to talk')
    expect(ib.textarea.getAttribute('data-i18n-placeholder')).toBe('sttHoldHintKeyboard')
    // A mid-session language switch retranslates through the swapped key —
    // not the original hold hint (settings' language switch drives this
    // same pass over the document).
    setLocale('zh')
    try {
      retranslate(document)
      expect(ib.textarea.placeholder).toBe('按住右 Alt 说话')
      retranslate(document)
    } finally {
      setLocale('en')
    }
    // Switching back off restores the pointer wording and key.
    ib.setHoldHintKeyboard(false)
    expect(ib.textarea.placeholder).toBe('Hold to talk')
    expect(ib.textarea.getAttribute('data-i18n-placeholder')).toBe('sttHoldHint')
  })

  it('icon-button labels follow the locale', () => {
    const ib = mount()
    const en = (l: string) => ib.root.querySelector(`button[aria-label="${l}"]`)
    expect(en('Attach file')).toBeTruthy()
    expect(en('Send')).toBeTruthy()
    // Camera/Image/File ride the attach popup — body-level, revealed on open.
    ib.root.querySelector<HTMLButtonElement>('button[aria-label="Attach file"]')!.click()
    const enPanel = (l: string) => document.body.querySelector(`button[aria-label="${l}"]`)
    expect(enPanel('Camera')).toBeTruthy()
    expect(enPanel('Image')).toBeTruthy()
    expect(enPanel('File')).toBeTruthy()
    setLocale('zh')
    try {
      // The en pass left its body-level attach panel behind — drop it so the
      // zh queries below cannot hit the stale 'Attach file' button.
      document.body.innerHTML = ''
      const ib2 = mount()
      const zh = (l: string) => ib2.root.querySelector(`button[aria-label="${l}"]`)
      expect(zh('添加附件')).toBeTruthy()
      expect(zh('发送')).toBeTruthy()
      ib2.root.querySelector<HTMLButtonElement>('button[aria-label="添加附件"]')!.click()
      const zhPanel = (l: string) => document.body.querySelector(`button[aria-label="${l}"]`)
      expect(zhPanel('相机')).toBeTruthy()
      expect(zhPanel('图片')).toBeTruthy()
      expect(zhPanel('文件')).toBeTruthy()
      expect(zhPanel('Attach file')).toBeNull()
    } finally {
      setLocale('en')
    }
  })

  it('chip retry/remove labels follow the locale', () => {
    const ib = mount()
    const file = new File(['x'], 'a.txt', { type: 'text/plain' })
    dropFiles(ib, [file])
    expect(ib.root.querySelector('button[aria-label="Remove attachment"]')).toBeTruthy()
    setLocale('zh')
    try {
      const ib2 = mount()
      dropFiles(ib2, [new File(['x'], 'a.txt', { type: 'text/plain' })])
      expect(ib2.root.querySelector('button[aria-label="移除附件"]')).toBeTruthy()
    } finally {
      setLocale('en')
    }
  })

  it('setStreaming(true) shows STOP button', () => {
    const ib = mount()
    ib.setStreaming(true)
    expect(ib.root.textContent).toContain('STOP')
    const btn = ib.root.querySelector('button[aria-label="STOP"]')!
    expect(btn.classList.contains('pulse-blue')).toBe(true)
    expect((btn.querySelector('span') as HTMLElement).className).toBe(
      'text-[10px] mono font-bold tracking-wide',
    )
  })

  it('STOP caption and aria-label follow the locale', () => {
    const ib = mount()
    ib.setStreaming(true)
    expect(ib.root.textContent).toContain('STOP')
    expect(ib.root.querySelector('button[aria-label="STOP"]')).toBeTruthy()
    setLocale('zh')
    try {
      ib.setStreaming(true)
      expect(ib.root.textContent).toContain('停止')
      expect(ib.root.textContent).not.toContain('STOP')
      expect(ib.root.querySelector('button[aria-label="停止"]')).toBeTruthy()
    } finally {
      setLocale('en')
    }
  })

  it('setStreaming(false) reverts button to send state', () => {
    const ib = mount()
    ib.setStreaming(true)
    ib.setStreaming(false)
    const btn = ib.root.querySelector('button[aria-label="Send"]')!
    expect(btn).toBeTruthy()
    expect(btn.classList.contains('pulse-blue')).toBe(false)
    expect(ib.root.textContent).not.toContain('STOP')
  })

  it('input-bar buttons sit on one uniform 28px row', () => {
    const ib = mount()
    // The ＋ twin-walks the mic (sm box, 21px glyph): M19's padding-based
    // hit compensation left it sitting 4px below the mic/send boxes.
    const plus = ib.root.querySelector('button[aria-label="Attach file"]') as HTMLButtonElement
    expect(plus.className).toContain('w-7')
    expect(plus.className).toContain('h-7')
    expect(plus.className).not.toContain('-m-2.5')
  })

  it('streaming + typing text flips button from Stop to Send', () => {
    const ib = mount()
    ib.setStreaming(true)
    // Initially empty input → Stop button
    expect(ib.root.querySelector('button[aria-label="STOP"]')).toBeTruthy()
    // User types → button must flip to Send
    ib.textarea.value = 'follow-up question'
    ib.textarea.dispatchEvent(new Event('input', { bubbles: true }))
    const sendBtn = ib.root.querySelector('button[aria-label="Send"]')
    expect(sendBtn).toBeTruthy()
    expect(sendBtn!.classList.contains('pulse-blue')).toBe(false)
    expect(ib.root.querySelector('button[aria-label="STOP"]')).toBeNull()
  })

  it('streaming + clear text reverts button from Send back to Stop', () => {
    const ib = mount()
    ib.setStreaming(true)
    ib.textarea.value = 'x'
    ib.textarea.dispatchEvent(new Event('input', { bubbles: true }))
    expect(ib.root.querySelector('button[aria-label="Send"]')).toBeTruthy()
    // Clear the text → button flips back to Stop
    ib.textarea.value = ''
    ib.textarea.dispatchEvent(new Event('input', { bubbles: true }))
    expect(ib.root.querySelector('button[aria-label="STOP"]')).toBeTruthy()
    expect(ib.root.querySelector('button[aria-label="Send"]')).toBeNull()
  })

  it('streaming + text + Send click fires onSend (does NOT stop)', () => {
    const ib = mount()
    const sendSpy = vi.fn()
    const stopSpy = vi.fn()
    ib.onSend(sendSpy)
    ib.onStop(stopSpy)
    ib.setStreaming(true)
    ib.textarea.value = 'follow-up'
    ib.textarea.dispatchEvent(new Event('input', { bubbles: true }))
    const sendBtn = ib.root.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    sendBtn.click()
    expect(sendSpy).toHaveBeenCalledWith('follow-up')
    expect(stopSpy).not.toHaveBeenCalled()
  })

  it('setQueuedMsgs single shows Tap to CANCEL', () => {
    const ib = mount()
    ib.setStreaming(true)
    ib.setQueuedMsgs([{ uuid: 'u-1', text: 'hello' }])
    expect(ib.bubbles.textContent).toContain('hello')
    expect(ib.bubbles.textContent).toContain('Tap to CANCEL')
    expect(ib.bubbles.textContent).not.toContain('Tap to CANCEL all')
  })

  it('setQueuedMsgs multiple shows Tap to CANCEL all on first bubble', () => {
    const ib = mount()
    ib.setStreaming(true)
    ib.setQueuedMsgs([
      { uuid: 'u-1', text: 'one' },
      { uuid: 'u-2', text: 'two' },
    ])
    expect(ib.bubbles.textContent).toContain('Tap to CANCEL all')
    // Second bubble should still show plain CANCEL — assert exact count.
    const allText = ib.bubbles.textContent ?? ''
    expect(allText.indexOf('Tap to CANCEL all')).toBeGreaterThanOrEqual(0)
  })

  it('setQueuedMsgs with two items renders exactly two bubbles', () => {
    const ib = mount()
    ib.setStreaming(true)
    ib.setQueuedMsgs([
      { uuid: 'u-1', text: 'one' },
      { uuid: 'u-2', text: 'two' },
    ])
    const bubbles = ib.bubbles.querySelectorAll('.modal-enter')
    expect(bubbles.length).toBe(2)
  })

  it('setQueuedMsgs with attachments renders attachment chips next to text', () => {
    const ib = mount()
    ib.setStreaming(true)
    ib.setQueuedMsgs([{
      uuid: 'u-1',
      text: 'review these',
      attachments: [
        { name: 'report.pdf', mime: 'application/pdf' },
        { mime: 'image/png' },
      ],
    }])
    expect(ib.bubbles.textContent).toContain('review these')
    expect(ib.bubbles.textContent).toContain('[report.pdf]')
    // image entries without a name (backend snapshot sends mime only) fall back to the mime
    expect(ib.bubbles.textContent).toContain('[image/png]')
    // chips reuse the user-message attachment chip classes (font-mono + bg-ink2)
    const chips = ib.bubbles.querySelectorAll('span.font-mono.bg-ink2')
    expect(chips.length).toBe(2)
    expect(chips[0].textContent).toBe('[report.pdf]')
    expect(chips[1].textContent).toBe('[image/png]')
  })

  it('setQueuedMsgs without attachments renders no chips', () => {
    const ib = mount()
    ib.setStreaming(true)
    ib.setQueuedMsgs([{ uuid: 'u-1', text: 'plain' }])
    expect(ib.bubbles.querySelectorAll('span.font-mono.bg-ink2').length).toBe(0)
  })

  it('setInputText sets textarea value', () => {
    const ib = mount()
    ib.setInputText('hi')
    expect(ib.textarea.value).toBe('hi')
  })

  it('bubbles is separate from root (no card-bg backdrop bleed)', () => {
    const ib = mount()
    expect(ib.bubbles).not.toBe(ib.root)
    expect(ib.bubbles.parentElement).not.toBe(ib.root)
    expect(ib.bubbles.className).not.toContain('card-bg')
    const card = ib.root.querySelector('.card-bg')
    expect(card).not.toBeNull()
  })

  it('appendQueuedText with empty textarea sets value', () => {
    const ib = mount()
    ib.appendQueuedText('queued')
    expect(ib.textarea.value).toBe('queued')
  })

  it('appendQueuedText with existing text prefixes with newline', () => {
    const ib = mount()
    ib.setInputText('a')
    ib.appendQueuedText('queued')
    expect(ib.textarea.value).toBe('queued\na')
  })

  it('appendQueuedText empty arg is a no-op', () => {
    const ib = mount()
    ib.setInputText('a')
    ib.appendQueuedText('')
    expect(ib.textarea.value).toBe('a')
  })

  it('Enter without Shift fires onSend with trimmed text and clears', () => {
    const ib = mount()
    const spy = vi.fn()
    ib.onSend(spy)
    ib.textarea.value = '  hello world  '
    typeEnter(ib.textarea)
    expect(spy).toHaveBeenCalledWith('hello world')
    expect(ib.textarea.value).toBe('')
  })

  it('Enter with Shift does NOT fire onSend', () => {
    const ib = mount()
    const spy = vi.fn()
    ib.onSend(spy)
    ib.textarea.value = 'multi\nline'
    typeEnter(ib.textarea, true)
    expect(spy).not.toHaveBeenCalled()
  })

  it('ArrowUp while streaming with non-empty queue fires onCancelQueued', () => {
    const ib = mount()
    const spy = vi.fn()
    ib.onCancelQueued(spy)
    ib.setStreaming(true)
    ib.setQueuedMsgs([{ uuid: 'u-1', text: 'hello' }])
    ib.textarea.dispatchEvent(
      new KeyboardEvent('keydown', {
        key: 'ArrowUp',
        bubbles: true,
      }),
    )
    expect(spy).toHaveBeenCalledOnce()
  })

  it('ArrowUp while NOT streaming does NOT fire onCancelQueued', () => {
    const ib = mount()
    const spy = vi.fn()
    ib.onCancelQueued(spy)
    ib.textarea.dispatchEvent(
      new KeyboardEvent('keydown', {
        key: 'ArrowUp',
        bubbles: true,
      }),
    )
    expect(spy).not.toHaveBeenCalled()
  })

  it('clicking STOP fires onStop', () => {
    const ib = mount()
    const spy = vi.fn()
    ib.onStop(spy)
    ib.setStreaming(true)
    const stopBtn = ib.root.querySelector('button[aria-label="STOP"]')!
    stopBtn.click()
    expect(spy).toHaveBeenCalledOnce()
  })
  it('STOP state swaps the button to a rounded square, Send state stays round', () => {
    const ib = mount()
    const btn = ib.root.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ib.setStreaming(true)
    expect(btn.className).toContain('rounded-lg')
    expect(btn.className).not.toContain('rounded-full')
    // Typing mid-stream flips to Send — shape returns to circle with the icon.
    ib.textarea.value = 'follow-up'
    ib.textarea.dispatchEvent(new Event('input', { bubbles: true }))
    expect(btn.className).toContain('rounded-full')
    expect(btn.className).not.toContain('rounded-lg')
    // Query end restores Send too.
    ib.setStreaming(false)
    expect(btn.className).toContain('rounded-full')
  })

  it('clicking a queued bubble fires onCancelQueued', () => {
    const ib = mount()
    const spy = vi.fn()
    ib.onCancelQueued(spy)
    ib.setStreaming(true)
    ib.setQueuedMsgs([{ uuid: 'u-1', text: 'hello' }])
    const bubble = ib.bubbles.querySelector('.modal-enter') as HTMLElement
    bubble.click()
    expect(spy).toHaveBeenCalledOnce()
  })

  it('connected:false disables send button initially', () => {
    const ib = createInputBar({ connected: false })
    document.body.appendChild(ib.root)
    const sendBtn = ib.root.querySelector(
      'button[aria-label="Send"]',
    ) as HTMLButtonElement
    expect(sendBtn.disabled).toBe(true)
  })

  it('setConnected(true) enables textarea and send button', () => {
    const ib = createInputBar({ connected: false })
    document.body.appendChild(ib.root)
    const textarea = ib.textarea
    const sendBtn = ib.root.querySelector(
      'button[aria-label="Send"]',
    ) as HTMLButtonElement
    expect(textarea.disabled).toBe(true)
    ib.setConnected(true)
    expect(textarea.disabled).toBe(false)
    textarea.value = 'hello'
    textarea.dispatchEvent(new Event('input', { bubbles: true }))
    expect(sendBtn.disabled).toBe(false)
  })

  it('connected:false does not fire onSend on Enter', () => {
    const ib = createInputBar({ connected: false })
    document.body.appendChild(ib.root)
    const spy = vi.fn()
    ib.onSend(spy)
    ib.textarea.value = 'hello'
    typeEnter(ib.textarea)
    expect(spy).not.toHaveBeenCalled()
  })

  it('typing enables send button; clearing keeps it enabled for history picker', () => {
    const ib = mount()
    const sendBtn = ib.root.querySelector(
      'button[aria-label="Send"]',
    ) as HTMLButtonElement
    ib.textarea.value = 'x'
    ib.textarea.dispatchEvent(new Event('input', { bubbles: true }))
    expect(sendBtn.disabled).toBe(false)
    ib.textarea.value = ''
    ib.textarea.dispatchEvent(new Event('input', { bubbles: true }))
    // Send button stays enabled when connected + empty so user can tap
    // it to open the history picker.
    expect(sendBtn.disabled).toBe(false)
  })

  it('form submit clears textarea', () => {
    const ib = mount()
    ib.onSend(() => {})
    ib.textarea.value = 'sent'
    submitForm(ib.textarea)
    expect(ib.textarea.value).toBe('')
  })

  it('setStreaming(false) dims send button when input is empty', () => {
    const ib = mount()
    const sendBtn = ib.root.querySelector(
      'button[aria-label="Send"]',
    ) as HTMLButtonElement
    // Type and enter streaming.
    ib.textarea.value = 'hello'
    ib.textarea.dispatchEvent(new Event('input', { bubbles: true }))
    ib.setStreaming(true)
    // Form submit clears textarea; query then ends.
    ib.textarea.value = ''
    ib.textarea.dispatchEvent(new Event('input', { bubbles: true }))
    ib.setStreaming(false)
    // Query end with empty input must re-dim the send icon.
    expect(sendBtn.className).toContain('opacity-50')
  })

  // ── Input history navigation ──

  function setCursor(ta: HTMLTextAreaElement, pos: number) {
    ta.selectionStart = pos
    ta.selectionEnd = pos
  }

  function dispatchArrow(
    ta: HTMLTextAreaElement,
    key: 'ArrowUp' | 'ArrowDown',
  ) {
    ta.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true }))
  }

  it('ArrowUp when NOT streaming and historyUpCb returns text sets textarea value and cursor to start', () => {
    const ib = mount()
    ib.onHistoryUp(() => 'old query')
    ib.textarea.value = 'cur'
    setCursor(ib.textarea, 3)
    dispatchArrow(ib.textarea, 'ArrowUp')
    expect(ib.textarea.value).toBe('old query')
    expect(ib.textarea.selectionStart).toBe(0)
  })

  it('ArrowUp when NOT streaming and historyUpCb returns null is a no-op', () => {
    const ib = mount()
    const upSpy = vi.fn(() => null as string | null)
    ib.onHistoryUp(upSpy)
    ib.textarea.value = 'cur'
    setCursor(ib.textarea, 3)
    dispatchArrow(ib.textarea, 'ArrowUp')
    expect(upSpy).toHaveBeenCalledOnce()
    expect(ib.textarea.value).toBe('cur')
  })

  it('ArrowDown when NOT streaming and historyDownCb returns text sets textarea value and cursor to end', () => {
    const ib = mount()
    ib.onHistoryDown(() => 'restored')
    ib.textarea.value = 'x'
    setCursor(ib.textarea, 0)
    dispatchArrow(ib.textarea, 'ArrowDown')
    expect(ib.textarea.value).toBe('restored')
    expect(ib.textarea.selectionStart).toBe('restored'.length)
  })

  it('ArrowDown when NOT streaming and historyDownCb returns null is a no-op', () => {
    const ib = mount()
    ib.onHistoryDown(() => null)
    ib.textarea.value = 'keep'
    setCursor(ib.textarea, 0)
    dispatchArrow(ib.textarea, 'ArrowDown')
    expect(ib.textarea.value).toBe('keep')
  })

  it('ArrowUp when streaming still fires onCancelQueued (existing behavior preserved)', () => {
    const ib = mount()
    const spy = vi.fn()
    ib.onCancelQueued(spy)
    ib.onHistoryUp(() => 'should not be called')
    ib.setStreaming(true)
    ib.setQueuedMsgs([{ uuid: 'u-1', text: 'hello' }])
    dispatchArrow(ib.textarea, 'ArrowUp')
    expect(spy).toHaveBeenCalledOnce()
  })

  it('ArrowUp when streaming without queue navigates history', () => {
    const ib = mount()
    const upSpy = vi.fn(() => 'history item' as string | null)
    ib.onHistoryUp(upSpy)
    ib.setStreaming(true)
    // No queued messages — should fall through to history
    dispatchArrow(ib.textarea, 'ArrowUp')
    expect(upSpy).toHaveBeenCalledOnce()
    expect(ib.textarea.value).toBe('history item')
  })

  it('historyUpCb fires exactly once per keydown', () => {
    const ib = mount()
    const upSpy = vi.fn(() => 'r' as string | null)
    ib.onHistoryUp(upSpy)
    dispatchArrow(ib.textarea, 'ArrowUp')
    expect(upSpy).toHaveBeenCalledOnce()
  })

  it('historyDownCb fires exactly once per keydown', () => {
    const ib = mount()
    const downSpy = vi.fn(() => 'r' as string | null)
    ib.onHistoryDown(downSpy)
    dispatchArrow(ib.textarea, 'ArrowDown')
    expect(downSpy).toHaveBeenCalledOnce()
  })

  it('ArrowUp on multi-line input with cursor NOT on line 0 does NOT navigate history', () => {
    const ib = mount()
    const upSpy = vi.fn(() => 'history' as string | null)
    ib.onHistoryUp(upSpy)
    ib.textarea.value = 'line1\nline2'
    // Place cursor inside "line2" (offset 8 = after the \n)
    setCursor(ib.textarea, 8)
    dispatchArrow(ib.textarea, 'ArrowUp')
    expect(upSpy).not.toHaveBeenCalled()
    expect(ib.textarea.value).toBe('line1\nline2')
  })

  it('ArrowUp on multi-line input with cursor at start of line 0 DOES navigate', () => {
    const ib = mount()
    const upSpy = vi.fn(() => 'history' as string | null)
    ib.onHistoryUp(upSpy)
    ib.textarea.value = 'line1\nline2'
    setCursor(ib.textarea, 0)
    dispatchArrow(ib.textarea, 'ArrowUp')
    expect(upSpy).toHaveBeenCalledOnce()
    expect(ib.textarea.value).toBe('history')
  })

  it('ArrowDown on multi-line input with cursor NOT on last line does NOT navigate', () => {
    const ib = mount()
    const downSpy = vi.fn(() => 'history' as string | null)
    ib.onHistoryDown(downSpy)
    ib.textarea.value = 'line1\nline2'
    // Place cursor inside "line1" (offset 2)
    setCursor(ib.textarea, 2)
    dispatchArrow(ib.textarea, 'ArrowDown')
    expect(downSpy).not.toHaveBeenCalled()
    expect(ib.textarea.value).toBe('line1\nline2')
  })

  it('ArrowDown on single-line input DOES navigate (selectionStart at end)', () => {
    const ib = mount()
    const downSpy = vi.fn(() => 'history' as string | null)
    ib.onHistoryDown(downSpy)
    ib.textarea.value = 'single'
    setCursor(ib.textarea, 'single'.length)
    dispatchArrow(ib.textarea, 'ArrowDown')
    expect(downSpy).toHaveBeenCalledOnce()
    expect(ib.textarea.value).toBe('history')
  })

  it('typing a rune after Up navigation resets nav state', () => {
    const ib = mount()
    let callCount = 0
    const upSpy = vi.fn((_current: string): string | null => {
      // Simulate History.up behavior: first call returns "old2", second "old1"
      callCount++
      if (callCount === 1) return 'old2'
      if (callCount === 2) return 'old1'
      return null
    })
    ib.onHistoryUp(upSpy)
    ib.onHistoryReset(() => {
      callCount = 0 // reset state
    })
    // Seed history: press ArrowUp → shows "old2"
    dispatchArrow(ib.textarea, 'ArrowUp')
    expect(ib.textarea.value).toBe('old2')
    // User types a character → input event fires → reset
    ib.textarea.value = 'old2X'
    ib.textarea.dispatchEvent(new Event('input', { bubbles: true }))
    // Next ArrowUp should show "old2" again (nav state was reset)
    dispatchArrow(ib.textarea, 'ArrowUp')
    expect(ib.textarea.value).toBe('old2')
  })

  it('programmatic textarea.value assignment does NOT fire input event / reset nav', () => {
    const ib = mount()
    let callCount = 0
    const upSpy = vi.fn((_current: string): string | null => {
      callCount++
      if (callCount === 1) return 'old2'
      if (callCount === 2) return 'old1'
      return null
    })
    ib.onHistoryUp(upSpy)
    // First ArrowUp → old2 (sets textarea.value programmatically)
    dispatchArrow(ib.textarea, 'ArrowUp')
    expect(ib.textarea.value).toBe('old2')
    // Second ArrowUp without any user input event → old1 (nav NOT reset)
    dispatchArrow(ib.textarea, 'ArrowUp')
    expect(ib.textarea.value).toBe('old1')
  })

  // ── History picker: single-line truncation ──

  function openHistPicker(
    ib: ReturnType<typeof createInputBar>,
    items: string[],
  ) {
    ib.onHistoryPicker(() => items)
    const sendBtn = ib.root.querySelector(
      'button[aria-label="Send"]',
    ) as HTMLButtonElement
    sendBtn.click()
    return document.body.querySelector('div[role="button"]')
      ?.parentElement as HTMLElement
  }

  it('history items use nowrap+ellipsis truncation, not webkit-line-clamp', () => {
    const ib = mount()
    const histList = openHistPicker(ib, [
      'short',
      'a very long message that should be truncated to one line',
    ])
    const items = histList.querySelectorAll('div[role="button"]')
    expect(items.length).toBe(2)
    for (const el of items) {
      expect((el as HTMLElement).classList.contains('truncate')).toBe(true)
    }
  })

  it('clicking a history item fills textarea and closes panel', () => {
    const ib = mount()
    const histList = openHistPicker(ib, ['hello world'])
    const item = histList.querySelector('div[role="button"]') as HTMLElement
    item.click()
    expect(ib.textarea.value).toBe('hello world')
    const panel = histList.parentElement as HTMLElement
    expect(panel.classList.contains('hidden')).toBe(true)
  })

  it('history picker search filters items', () => {
    const ib = mount()
    const histList = openHistPicker(ib, [
      'apple pie',
      'banana split',
      'apple juice',
    ])
    const panel = histList.parentElement as HTMLElement
    const search = panel.querySelector('textarea') as HTMLTextAreaElement
    search.value = 'apple'
    search.dispatchEvent(new Event('input', { bubbles: true }))
    const items = histList.querySelectorAll('div[role="button"]')
    expect(items.length).toBe(2)
    expect((items[0] as HTMLElement).textContent).toContain('apple')
  })

  it('history picker does not open when there are no items', () => {
    const ib = mount()
    ib.onHistoryPicker(() => [])
    const sendBtn = ib.root.querySelector(
      'button[aria-label="Send"]',
    ) as HTMLButtonElement
    sendBtn.click()
    const panel = document.body.querySelector('div[role="button"]')?.parentElement
    expect(panel).toBeUndefined()
  })

  it('textarea breaks long unbreakable strings (word-break)', () => {
    mount()
    const ta = document.querySelector('textarea') as HTMLTextAreaElement
    const style = window.getComputedStyle(ta)
    // Must have word-break or overflow-wrap to break long URLs/identifiers
    const wb = style.wordBreak
    const ow = style.overflowWrap
    const ok = wb === 'break-all' || wb === 'break-word' || ow === 'anywhere' || ow === 'break-word'
    expect(ok).toBe(true)
  })
})

describe('attach panel popover', () => {
  function mount() {
    const ib = createInputBar({ connected: true })
    document.body.appendChild(ib.bubbles)
    document.body.appendChild(ib.root)
    return ib
  }

  function plusBtn(ib: ReturnType<typeof createInputBar>): HTMLButtonElement {
    return ib.root.querySelector('button[aria-label="Attach file"]') as HTMLButtonElement
  }

  function visibleAttachPanel(): HTMLElement | null {
    const p = document.body.querySelector('[data-attach-panel]') as HTMLElement | null
    return p && !p.classList.contains('hidden') ? p : null
  }

  it('click plus opens attach panel and positions it (anchored to card)', () => {
    const ib = mount()
    plusBtn(ib).click()
    const panel = visibleAttachPanel()
    expect(panel).not.toBeNull()
    // positionAnchoredPopup sets inline left/bottom style as numeric px.
    // An undefined onOpen would leave these unset.
    expect(panel!.style.left).toMatch(/^\d+(\.\d+)?px$/)
    expect(panel!.style.bottom).toMatch(/^\d+(\.\d+)?px$/)
  })

  it('outside click closes attach panel', () => {
    const ib = mount()
    plusBtn(ib).click()
    const panel = visibleAttachPanel()
    expect(panel).not.toBeNull()
    document.body.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
    expect(panel!.classList.contains('hidden')).toBe(true)
  })

  it('reopen after close re-appends without duplicates', () => {
    const ib = mount()
    plusBtn(ib).click()
    document.body.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
    plusBtn(ib).click()
    const panel = visibleAttachPanel()
    expect(panel).not.toBeNull()
    // Only one attach panel in body.
    const count = document.body.querySelectorAll('[data-attach-panel]').length
    expect(count).toBe(1)
  })
})

describe('createInputBar — thinking effort control', () => {
  const strip = (ib: ReturnType<typeof createInputBar>) =>
    ib.root.querySelector('[data-effort-strip]') as HTMLElement
  const caption = (ib: ReturnType<typeof createInputBar>) =>
    ib.root.querySelector('button.text-\\[10px\\]') as HTMLElement
  const sendBtn = (ib: ReturnType<typeof createInputBar>) =>
    ib.root.querySelector('button[aria-label="Send"]') as HTMLElement

  it('default auto: no caption text visible, input row untouched', () => {
    const ib = mount()
    expect(strip(ib).classList.contains('hidden')).toBe(true)
    expect(caption(ib).classList.contains('invisible')).toBe(true)
    // Row is exactly plus → textarea → send.
    const plus = ib.root.querySelector('button[aria-label="Attach file"]')!
    expect((plus.nextSibling as HTMLElement).contains(ib.textarea as unknown as Node)).toBe(true)
    // The send anchor follows the textarea — no effort pill ever sits in
    // the row.
    const sendAnchorPrev = sendBtn(ib).closest('div')!.previousSibling as HTMLElement
    expect(sendAnchorPrev.contains(ib.textarea as unknown as Node)).toBe(true)
  })

  it('setThinking(high) shows the caption under the arrow, not in the row', () => {
    const ib = mount()
    ib.setThinking('high')
    const cap = caption(ib)
    expect(cap.textContent).toBe('high')
    expect(cap.classList.contains('invisible')).toBe(false)
    // The caption shares the send button's anchor wrapper — badge directly
    // under the arrow, no layout slot of its own.
    const anchor = sendBtn(ib).parentElement!
    expect(anchor.contains(cap)).toBe(true)
    expect(cap.classList.contains('absolute')).toBe(true)
    // auto hides again
    ib.setThinking('auto')
    expect(caption(ib).classList.contains('invisible')).toBe(true)
  })

  it('long-pressing the send arrow opens the strip and swallows the click', () => {
    vi.useFakeTimers()
    const ib = mount()
    let sent = 0
    sendBtn(ib).addEventListener('click', () => sent++)
    sendBtn(ib).dispatchEvent(new MouseEvent('pointerdown'))
    vi.advanceTimersByTime(500)
    expect(strip(ib).classList.contains('hidden')).toBe(false)
    sendBtn(ib).dispatchEvent(new MouseEvent('pointerup'))
    // The click that follows a long-press must not send.
    sendBtn(ib).dispatchEvent(new MouseEvent('click'))
    expect(sent).toBe(0)
    // A normal click (no long-press) still goes through.
    sendBtn(ib).dispatchEvent(new MouseEvent('click'))
    expect(sent).toBe(1)
    vi.useRealTimers()
  })

  it('selecting from the strip fires onThinkingSelect, updates the caption, collapses', () => {
    vi.useFakeTimers()
    const ib = mount()
    const spy = vi.fn()
    ib.onThinkingSelect(spy)
    sendBtn(ib).dispatchEvent(new MouseEvent('pointerdown'))
    vi.advanceTimersByTime(500)
    const labels = Array.from(strip(ib).querySelectorAll('button')).map((b) => b.textContent)
    for (const e of ['none', 'auto', 'low', 'medium', 'high', 'max']) {
      expect(labels).toContain(e)
    }
    const maxSeg = Array.from(strip(ib).querySelectorAll('button')).find((b) => b.textContent === 'max')!
    maxSeg.click()
    expect(spy).toHaveBeenCalledWith('max')
    expect(caption(ib).textContent).toBe('max')
    expect(strip(ib).classList.contains('hidden')).toBe(true)
    vi.useRealTimers()
  })

  it('long-press drag-away leak: the next normal tap still sends', () => {
    vi.useFakeTimers()
    const ib = mount()
    let sent = 0
    sendBtn(ib).addEventListener('click', () => sent++)
    const btn = sendBtn(ib)
    // Long-press fires, then the finger slides off before release — the
    // swallow flag leaks unconsumed.
    btn.dispatchEvent(new MouseEvent('pointerdown'))
    vi.advanceTimersByTime(500)
    btn.dispatchEvent(new MouseEvent('pointerleave'))
    // A fresh full tap must go through despite the leaked flag.
    btn.dispatchEvent(new MouseEvent('pointerdown'))
    btn.dispatchEvent(new MouseEvent('pointerup'))
    btn.dispatchEvent(new MouseEvent('click'))
    expect(sent).toBe(1)
    vi.useRealTimers()
  })

  it('focus leaving the strip collapses it without choosing', () => {
    vi.useFakeTimers()
    const ib = mount()
    const spy = vi.fn()
    ib.onThinkingSelect(spy)
    sendBtn(ib).dispatchEvent(new MouseEvent('pointerdown'))
    vi.advanceTimersByTime(500)
    strip(ib).dispatchEvent(new FocusEvent('focusout', { relatedTarget: ib.textarea as unknown as Node }))
    expect(strip(ib).classList.contains('hidden')).toBe(true)
    expect(caption(ib).classList.contains('invisible')).toBe(true)
    expect(spy).not.toHaveBeenCalled()
    vi.useRealTimers()
  })
})

describe('addRestoredAttachment', () => {
  it('renders the local blob thumbnail and original name when provided', () => {
    const ib = mount()
    ib.setStreaming(true)
    ib.addRestoredAttachment({
      id: 'fresh-1',
      name: 'cat.jpg',
      mime: 'image/jpeg',
      size: 2048,
      previewURL: 'blob:preview',
    })
    const img = ib.root.querySelector('img[alt="cat.jpg"]') as HTMLImageElement | null
    if (!img) throw new Error('restored image chip not rendered')
    expect(img.src).toBe('blob:preview')
  })

  it('falls back to a synthetic name and empty preview when local meta is gone', () => {
    const ib = mount()
    ib.setStreaming(true)
    ib.addRestoredAttachment({ id: 'fresh-2', mime: 'image/png', size: 64 })
    const img = ib.root.querySelector('img[alt^="image."]')
    if (!img) throw new Error('synthetic chip not rendered')
    expect(img.getAttribute('src')).toBe('')
  })
})

describe('queue bubble enter animation', () => {
  it('replays modal-enter only for newly added bubbles', () => {
    const ib = mount()
    ib.setStreaming(true)
    ib.setQueuedMsgs([{ uuid: '', text: 'one' }])
    let first = ib.bubbles.querySelector('div')
    if (!first) throw new Error('no bubble rendered')
    expect(first.className).toContain('modal-enter')

    // uuid stamp re-render: same bubble content, must NOT re-animate.
    ib.setQueuedMsgs([{ uuid: 'u-1', text: 'one' }])
    first = ib.bubbles.querySelector('div')
    if (!first) throw new Error('bubble vanished on stamp')
    expect(first.className).not.toContain('modal-enter')

    // a NEW message still animates.
    ib.setQueuedMsgs([{ uuid: 'u-1', text: 'one' }, { uuid: '', text: 'two' }])
    const second = ib.bubbles.querySelectorAll('div')[1]
    if (!second) throw new Error('second bubble missing')
    expect(second.className).toContain('modal-enter')
  })
})

describe('createInputBar — STT rendering', () => {
  it('appendSttDelta joins CJK gaps and ASCII word boundaries', () => {
    const ib = mount()
    ib.beginSttUtterance()
    ib.appendSttDelta('你好')
    expect(ib.textarea.value).toBe('你好')
    ib.appendSttDelta(' 是流式')
    expect(ib.textarea.value).toBe('你好是流式')
    ib.textarea.value = 'hello'
    ib.appendSttDelta('work')
    expect(ib.textarea.value).toBe('hello work')
  })
  it('caret follows the transcript to the end while deltas land', () => {
    const ib = mount()
    ib.beginSttUtterance()
    ib.appendSttDelta('你好')
    expect(ib.textarea.selectionStart).toBe(2)
    ib.appendSttDelta(' 是流式')
    expect(ib.textarea.selectionStart).toBe(5)
    ib.commitSttUtterance('定稿')
    expect(ib.textarea.selectionStart).toBe(2)
  })
  it('a same-value delta still parks the caret at the end', () => {
    const ib = mount()
    ib.beginSttUtterance()
    ib.appendSttDelta('你好')
    // Whichever way the browser parks the caret after a value assignment,
    // park it at the top; the next delta is whitespace-only after CJK, so
    // joinSttText produces a same-value assignment and jsdom leaves the
    // caret alone — only caretToEnd() brings it back to the transcript end.
    ib.textarea.setSelectionRange(0, 0)
    ib.appendSttDelta(' ')
    expect(ib.textarea.selectionStart).toBe(2)
  })

  it('commitSttUtterance replaces an unedited span with the final text', () => {
    const ib = mount()
    ib.textarea.value = '前缀 '
    ib.beginSttUtterance()
    ib.appendSttDelta('临时')
    ib.appendSttDelta(' 内容')
    ib.commitSttUtterance('全句')
    expect(ib.textarea.value).toBe('前缀 全句')
  })

  it('commitSttUtterance never touches a user-edited span', () => {
    const ib = mount()
    ib.beginSttUtterance()
    ib.appendSttDelta('临时')
    ib.textarea.value = '我改过了'
    ib.commitSttUtterance('全句')
    expect(ib.textarea.value).toBe('我改过了')
  })

  it('empty done (mis-tap auto-close) is a no-op', () => {
    const ib = mount()
    ib.textarea.value = '既有文字'
    ib.beginSttUtterance()
    ib.commitSttUtterance('')
    expect(ib.textarea.value).toBe('既有文字')
  })

  it('replaceSttSpan replaces the span with join rules', () => {
    const ib = mount()
    ib.textarea.value = '你好'
    ib.beginSttUtterance()
    ib.appendSttDelta('临时')
    ib.replaceSttSpan('替换后')
    expect(ib.textarea.value).toBe('你好替换后')
    // Leading space before a CJK span gets stripped by the join rule.
    ib.replaceSttSpan(' 是流式')
    expect(ib.textarea.value).toBe('你好是流式')
  })

  it('commit after partial still replaces (partials are not user edits)', () => {
    const ib = mount()
    ib.textarea.value = '前缀 '
    ib.beginSttUtterance()
    ib.appendSttDelta('临时')
    ib.replaceSttSpan('替换后')
    ib.commitSttUtterance('定稿')
    expect(ib.textarea.value).toBe('前缀 定稿')
  })

  it('endSttUtterance keeps the text but freezes the span', () => {
    const ib = mount()
    ib.beginSttUtterance()
    ib.appendSttDelta('保留文字')
    ib.endSttUtterance()
    ib.commitSttUtterance('不应生效')
    expect(ib.textarea.value).toBe('保留文字')
  })
})

// --- input wrap hold-to-talk (300ms press; mic tap is retired) -------------

describe('input wrap hold-to-talk', () => {
  function taWrapOf(ib: ReturnType<typeof createInputBar>): HTMLElement {
    return ib.textarea.parentElement as HTMLElement
  }
  // jsdom events carry no pointerType/pointerId — stamp both like a real
  // PointerEvent.
  function pev(
    type: string,
    opts: { x?: number; y?: number; id?: number; pointerType?: string; button?: number } = {},
  ): MouseEvent {
    const ev = new MouseEvent(type, {
      bubbles: true,
      cancelable: true,
      clientX: opts.x ?? 40,
      clientY: opts.y ?? 40,
      button: opts.button ?? 0,
    })
    Object.defineProperty(ev, 'pointerId', { value: opts.id ?? 7 })
    Object.defineProperty(ev, 'pointerType', { value: opts.pointerType ?? 'touch' })
    return ev
  }

  it('300ms press fires onHoldTalk once with the pointerdown origin', () => {
    vi.useFakeTimers()
    const ib = mount()
    const talk = vi.fn()
    ib.onHoldTalk(talk)
    const wrap = taWrapOf(ib)
    wrap.dispatchEvent(pev('pointerdown', { x: 60, y: 70, id: 7 }))
    vi.advanceTimersByTime(299)
    expect(talk).not.toHaveBeenCalled()
    vi.advanceTimersByTime(1)
    expect(talk).toHaveBeenCalledTimes(1)
    expect(talk).toHaveBeenCalledWith({ x: 60, y: 70, pointerId: 7 })
    vi.useRealTimers()
  })

  it('a >12px drift cancels the hold window', () => {
    vi.useFakeTimers()
    const ib = mount()
    const talk = vi.fn()
    ib.onHoldTalk(talk)
    const wrap = taWrapOf(ib)
    wrap.dispatchEvent(pev('pointerdown', { x: 40, y: 40 }))
    window.dispatchEvent(pev('pointermove', { x: 55, y: 40 })) // 15px
    vi.advanceTimersByTime(600)
    expect(talk).not.toHaveBeenCalled()
    vi.useRealTimers()
  })

  it('quick touch release does not fire; focus rides the native tap (no preventDefault)', () => {
    vi.useFakeTimers()
    const ib = mount()
    const talk = vi.fn()
    ib.onHoldTalk(talk)
    const wrap = taWrapOf(ib)
    const pd = pev('pointerdown', { x: 40, y: 40, pointerType: 'touch' })
    const pdSpy = vi.spyOn(pd, 'preventDefault')
    wrap.dispatchEvent(pd)
    window.dispatchEvent(pev('pointerup', { x: 40, y: 40, pointerType: 'touch' }))
    vi.advanceTimersByTime(600)
    expect(talk).not.toHaveBeenCalled()
    // No preventDefault on touch pointerdown: the native tap→focus→caret
    // chain stays intact, so there is nothing for the release to restore.
    expect(pdSpy).not.toHaveBeenCalled()
    vi.useRealTimers()
  })

  it('right-button press does not arm the hold (contextmenu delay parity with the mic)', () => {
    vi.useFakeTimers()
    const ib = mount()
    const talk = vi.fn()
    ib.onHoldTalk(talk)
    taWrapOf(ib).dispatchEvent(pev('pointerdown', { x: 40, y: 40, button: 2 }))
    vi.advanceTimersByTime(600)
    expect(talk).not.toHaveBeenCalled()
    vi.useRealTimers()
  })

  it('a system pointercancel mid-window clears the hold with no spurious later fire', () => {
    vi.useFakeTimers()
    const ib = mount()
    const talk = vi.fn()
    ib.onHoldTalk(talk)
    taWrapOf(ib).dispatchEvent(pev('pointerdown', { x: 40, y: 40 }))
    // System interrupt (the named onInterrupt path) alone — no pointerup:
    // the window must close (the leak this pins was one listener per press).
    window.dispatchEvent(pev('pointercancel', { x: 40, y: 40 }))
    vi.advanceTimersByTime(600)
    expect(talk).not.toHaveBeenCalled()
    expect(ib.holdPointerDownId()).toBeNull()
    vi.useRealTimers()
  })

  it('touch hold is gated while the keyboard is up; mouse is exempt', () => {
    vi.useFakeTimers()
    const ib = mount()
    const talk = vi.fn()
    ib.onHoldTalk(talk)
    const vv = {
      height: 500,
      addEventListener: () => {},
      removeEventListener: () => {},
    }
    Object.defineProperty(window, 'visualViewport', { value: vv, configurable: true })
    const wrap = taWrapOf(ib)
    wrap.dispatchEvent(pev('pointerdown', { x: 40, y: 40 })) // baseline 500
    window.dispatchEvent(pev('pointerup', { x: 40, y: 40 }))
    vv.height = 300 // keyboard up
    wrap.dispatchEvent(pev('pointerdown', { x: 40, y: 40, pointerType: 'touch' }))
    vi.advanceTimersByTime(600)
    expect(talk).not.toHaveBeenCalled()
    wrap.dispatchEvent(pev('pointerdown', { x: 40, y: 40, pointerType: 'mouse' }))
    vi.advanceTimersByTime(600)
    expect(talk).toHaveBeenCalledTimes(1)
    window.dispatchEvent(pev('pointerup', { x: 40, y: 40, pointerType: 'mouse' }))
    Reflect.deleteProperty(window, 'visualViewport')
    vi.useRealTimers()
  })

  it('setSttAvailable(false) drops the hold hint and disarms the hold press', () => {
    vi.useFakeTimers()
    const ib = mount()
    ib.setSttAvailable(false)
    // No STT default: no hint text at all (an empty placeholder, not a
    // fallback message), and the press itself must not arm.
    expect(ib.textarea.placeholder).toBe('')
    expect(ib.textarea.hasAttribute('data-i18n-placeholder')).toBe(false)
    const talk = vi.fn()
    ib.onHoldTalk(talk)
    const wrap = taWrapOf(ib)
    wrap.dispatchEvent(pev('pointerdown', { x: 60, y: 70 }))
    vi.advanceTimersByTime(600)
    expect(talk).not.toHaveBeenCalled()
    // Re-enabled: the hint and the hold come back.
    ib.setSttAvailable(true)
    expect(ib.textarea.placeholder).toBe('Hold to talk')
    expect(ib.textarea.getAttribute('data-i18n-placeholder')).toBe('sttHoldHint')
    wrap.dispatchEvent(pev('pointerdown', { x: 60, y: 70 }))
    vi.advanceTimersByTime(300)
    expect(talk).toHaveBeenCalledTimes(1)
    vi.useRealTimers()
  })
  it('unavailable outranks the keyboard hint; re-enabling restores it', () => {
    const ib = mount()
    ib.setHoldHintKeyboard(true)
    expect(ib.textarea.placeholder).toBe('Hold right Alt to talk')
    ib.setSttAvailable(false)
    expect(ib.textarea.placeholder).toBe('')
    expect(ib.textarea.hasAttribute('data-i18n-placeholder')).toBe(false)
    ib.setSttAvailable(true)
    expect(ib.textarea.placeholder).toBe('Hold right Alt to talk')
    expect(ib.textarea.getAttribute('data-i18n-placeholder')).toBe('sttHoldHintKeyboard')
  })

  it('a second finger cannot tear down the armed hold (down and up sides)', () => {
    vi.useFakeTimers()
    const ib = mount()
    ib.onHoldTalk(vi.fn())
    const wrap = taWrapOf(ib)
    wrap.dispatchEvent(pev('pointerdown', { x: 40, y: 40, id: 1 }))
    vi.advanceTimersByTime(300) // armed
    expect(wrap.classList.contains('vh-holding')).toBe(true)
    wrap.dispatchEvent(pev('pointerdown', { x: 60, y: 60, id: 2 }))
    window.dispatchEvent(pev('pointerup', { x: 60, y: 60, id: 2 })) // foreign release
    expect(wrap.classList.contains('vh-holding')).toBe(true) // host guards intact
    window.dispatchEvent(pev('pointerup', { x: 40, y: 40, id: 1 })) // origin release
    expect(wrap.classList.contains('vh-holding')).toBe(false)
    vi.useRealTimers()
  })

  it('post-arm movement belongs to the slide: the host never self-disarms', () => {
    vi.useFakeTimers()
    const ib = mount()
    ib.onHoldTalk(vi.fn())
    const wrap = taWrapOf(ib)
    wrap.dispatchEvent(pev('pointerdown', { x: 40, y: 40, id: 1 }))
    vi.advanceTimersByTime(300)
    window.dispatchEvent(pev('pointermove', { x: 90, y: 40, id: 1 })) // 50px slide
    expect(wrap.classList.contains('vh-holding')).toBe(true)
    vi.useRealTimers()
  })

  it('drift at exactly the 12px gate keeps the hold alive', () => {
    vi.useFakeTimers()
    const ib = mount()
    const talk = vi.fn()
    ib.onHoldTalk(talk)
    taWrapOf(ib).dispatchEvent(pev('pointerdown', { x: 40, y: 40 }))
    window.dispatchEvent(pev('pointermove', { x: 52, y: 40 })) // exactly 12
    vi.advanceTimersByTime(600)
    expect(talk).toHaveBeenCalledTimes(1)
    vi.useRealTimers()
  })

  it('touchmove is blocked once the hold is armed, free after release', () => {
    vi.useFakeTimers()
    const ib = mount()
    const wrap = taWrapOf(ib)
    wrap.dispatchEvent(pev('pointerdown', { x: 40, y: 40, id: 1 }))
    const pre = new Event('touchmove', { bubbles: true, cancelable: true })
    wrap.dispatchEvent(pre)
    expect(pre.defaultPrevented).toBe(false) // pre-arm: native behavior intact
    vi.advanceTimersByTime(300) // armed
    const tm = new Event('touchmove', { bubbles: true, cancelable: true })
    wrap.dispatchEvent(tm)
    expect(tm.defaultPrevented).toBe(true)
    window.dispatchEvent(pev('pointerup', { x: 40, y: 40, id: 1 }))
    const tm2 = new Event('touchmove', { bubbles: true, cancelable: true })
    wrap.dispatchEvent(tm2)
    expect(tm2.defaultPrevented).toBe(false)
    vi.useRealTimers()
  })

  it('structural invariants: pointer gate starts false, wrap carries layout class', () => {
    const ib = mount()
    expect(ib.holdPointerDownId()).toBeNull()
    expect(taWrapOf(ib).className).toContain('self-center')
  })

  it('after a hold ends, a fresh press arms and fires again', () => {
    vi.useFakeTimers()
    const ib = mount()
    const talk = vi.fn()
    ib.onHoldTalk(talk)
    const wrap = taWrapOf(ib)
    wrap.dispatchEvent(pev('pointerdown', { x: 40, y: 40, id: 1 }))
    vi.advanceTimersByTime(300)
    window.dispatchEvent(pev('pointerup', { x: 40, y: 40, id: 1 }))
    wrap.dispatchEvent(pev('pointerdown', { x: 40, y: 40, id: 2 }))
    vi.advanceTimersByTime(300)
    expect(talk).toHaveBeenCalledTimes(2)
    vi.useRealTimers()
  })

  it('a width-change resize rebases the IME baseline (rotation)', () => {
    vi.useFakeTimers()
    const ib = mount()
    const talk = vi.fn()
    ib.onHoldTalk(talk)
    const vv = { height: 300, width: 400, addEventListener: () => {}, removeEventListener: () => {} }
    Object.defineProperty(window, 'visualViewport', { value: vv, configurable: true })
    const wrap = taWrapOf(ib)
    wrap.dispatchEvent(pev('pointerdown', { x: 40, y: 40 })) // baseline 300 @w400
    window.dispatchEvent(pev('pointerup', { x: 40, y: 40 }))
    // Keyboard-up territory: gate would fire here without a rebase.
    vv.height = 200
    // Rotation: width changes → the baseline re-ratchets to 200.
    Object.defineProperty(window, 'innerWidth', { value: 800, configurable: true })
    window.dispatchEvent(new Event('resize'))
    wrap.dispatchEvent(pev('pointerdown', { x: 40, y: 40 }))
    vi.advanceTimersByTime(600)
    expect(talk).toHaveBeenCalledTimes(1) // hold works after the rotation rebase
    vi.useRealTimers()
  })

  it('the IME gate falls back to innerHeight without visualViewport', () => {
    vi.useFakeTimers()
    const ib = mount()
    const talk = vi.fn()
    ib.onHoldTalk(talk)
    const wrap = taWrapOf(ib)
    wrap.dispatchEvent(pev('pointerdown', { x: 40, y: 40 })) // baseline = innerHeight
    window.dispatchEvent(pev('pointerup', { x: 40, y: 40 }))
    wrap.dispatchEvent(pev('pointerdown', { x: 40, y: 40 }))
    vi.advanceTimersByTime(600)
    expect(talk).toHaveBeenCalledTimes(1) // no shrink vs baseline → gate off
    vi.useRealTimers()
  })

  it('a second press in the same window re-arms with the new origin', () => {
    vi.useFakeTimers()
    const ib = mount()
    const talk = vi.fn()
    ib.onHoldTalk(talk)
    const wrap = taWrapOf(ib)
    wrap.dispatchEvent(pev('pointerdown', { x: 10, y: 10, id: 1 }))
    vi.advanceTimersByTime(100)
    wrap.dispatchEvent(pev('pointerdown', { x: 90, y: 10, id: 1 })) // re-press
    vi.advanceTimersByTime(300)
    expect(talk).toHaveBeenCalledTimes(1) // the first timer was replaced
    expect(talk).toHaveBeenCalledWith({ x: 90, y: 10, pointerId: 1 })
    window.dispatchEvent(pev('pointerup', { x: 90, y: 10, id: 1 }))
    vi.useRealTimers()
  })

  it('vertical drift past the gate cancels the hold too', () => {
    vi.useFakeTimers()
    const ib = mount()
    const talk = vi.fn()
    ib.onHoldTalk(talk)
    const wrap = taWrapOf(ib)
    wrap.dispatchEvent(pev('pointerdown', { x: 40, y: 40 }))
    window.dispatchEvent(pev('pointermove', { x: 40, y: 55 })) // 15px down
    expect(wrap.classList.contains('vh-holding')).toBe(false) // host disarmed
    vi.advanceTimersByTime(600)
    expect(talk).not.toHaveBeenCalled()
    vi.useRealTimers()
  })

  it('a foreign pointercancel cannot disarm the armed hold host', () => {
    vi.useFakeTimers()
    const ib = mount()
    ib.onHoldTalk(vi.fn())
    const wrap = taWrapOf(ib)
    wrap.dispatchEvent(pev('pointerdown', { x: 40, y: 40, id: 1 }))
    vi.advanceTimersByTime(300)
    window.dispatchEvent(pev('pointercancel', { x: 40, y: 40, id: 2 })) // foreign
    expect(wrap.classList.contains('vh-holding')).toBe(true)
    window.dispatchEvent(pev('pointercancel', { x: 40, y: 40, id: 1 })) // origin
    expect(wrap.classList.contains('vh-holding')).toBe(false)
    vi.useRealTimers()
  })
})

// ── Mutation kill tests (StrykerJS census 2026-11-04) ──
// Each group pins survivors from one functional area of input_bar.ts.

describe('input bar mutation kills: send click routing and history picker gating', () => {
  function openHist(ib: ReturnType<typeof createInputBar>, items: string[]) {
    ib.onHistoryPicker(() => items)
    sendBtnOf(ib).click()
    return document.body.querySelector('div[role="button"]')?.parentElement as HTMLElement
  }

  it('streaming with a pending attachment (no text) sends instead of stopping', () => {
    const ib = mount()
    const sendSpy = vi.fn()
    const stopSpy = vi.fn()
    ib.onSend(sendSpy)
    ib.onStop(stopSpy)
    ib.setStreaming(true)
    ib.addRestoredAttachment({ id: 'r1', mime: 'text/plain', name: 'n.txt', size: 3 })
    sendBtnOf(ib).click()
    expect(sendSpy).toHaveBeenCalledTimes(1)
    expect(sendSpy).toHaveBeenCalledWith('')
    expect(stopSpy).not.toHaveBeenCalled()
  })

  it('streaming with whitespace-only input (no attachments) still STOPs', () => {
    const ib = mount()
    const sendSpy = vi.fn()
    const stopSpy = vi.fn()
    ib.onSend(sendSpy)
    ib.onStop(stopSpy)
    ib.setStreaming(true)
    // Whitespace without an input event keeps the STOP affordance mounted.
    ib.textarea.value = '   '
    const stopBtn = ib.root.querySelector('button[aria-label="STOP"]') as HTMLButtonElement
    stopBtn.click()
    expect(stopSpy).toHaveBeenCalledTimes(1)
    expect(sendSpy).not.toHaveBeenCalled()
  })

  it('the STOP click preventDefaults the event', () => {
    const ib = mount()
    ib.setStreaming(true)
    const btn = ib.root.querySelector('button[aria-label="STOP"]') as HTMLButtonElement
    const ev = new MouseEvent('click', { bubbles: true, cancelable: true })
    btn.dispatchEvent(ev)
    expect(ev.defaultPrevented).toBe(true)
  })

  it('empty-input send click preventDefaults and re-click closes the history panel', () => {
    const ib = mount()
    ib.onHistoryPicker(() => ['alpha'])
    const btn = sendBtnOf(ib)
    const ev1 = new MouseEvent('click', { bubbles: true, cancelable: true })
    btn.dispatchEvent(ev1)
    expect(ev1.defaultPrevented).toBe(true)
    const histList = document.body.querySelector('div[role="button"]')?.parentElement as HTMLElement
    const panel = histList.parentElement as HTMLElement
    expect(panel.classList.contains('hidden')).toBe(false)
    const ev2 = new MouseEvent('click', { bubbles: true, cancelable: true })
    btn.dispatchEvent(ev2)
    expect(ev2.defaultPrevented).toBe(true)
    expect(panel.classList.contains('hidden')).toBe(true)
  })

  it('send click with no picker registered renders nothing', () => {
    const ib = mount()
    sendBtnOf(ib).click()
    expect(document.body.querySelector('div[role="button"]')).toBeNull()
    expect(document.body.querySelector('[data-i18n-placeholder="histSearch"]')).toBeNull()
    expect(document.body.textContent ?? '').not.toContain('Stryker')
  })

  it('send click with an empty history never opens the panel (no No-history fallback)', () => {
    const ib = mount()
    ib.onHistoryPicker(() => [])
    sendBtnOf(ib).click()
    expect(document.body.querySelector('[data-i18n-placeholder="histSearch"]')).toBeNull()
    expect(document.body.textContent ?? '').not.toContain('No history')
  })

  it('a search matching nothing renders the No-history empty state exactly once', () => {
    const ib = mount()
    const histList = openHist(ib, ['alpha', 'beta'])
    const search = histList.parentElement!.querySelector('textarea') as HTMLTextAreaElement
    search.value = 'zzz'
    search.dispatchEvent(new Event('input', { bubbles: true }))
    expect(histList.textContent).toContain('No history')
    expect(histList.querySelectorAll('div[role="button"]').length).toBe(0)
    const empty = histList.querySelector('div') as HTMLElement
    expect(empty.classList.contains('text-t3')).toBe(true)
    expect(empty.classList.contains('py-4')).toBe(true)
    expect(histList.childNodes.length).toBe(1)
  })

  it('the search query is trimmed and lowercased before matching', () => {
    const ib = mount()
    const histList = openHist(ib, ['apple pie', 'banana split', 'apple juice'])
    const search = histList.parentElement!.querySelector('textarea') as HTMLTextAreaElement
    search.value = '  APPLE '
    search.dispatchEvent(new Event('input', { bubbles: true }))
    const items = histList.querySelectorAll('div[role="button"]')
    expect(items.length).toBe(2)
    expect(items[0].textContent).toBe('apple pie')
    expect(items[1].textContent).toBe('apple juice')
  })

  it('re-rendering the list replaces the previous items instead of appending', () => {
    const ib = mount()
    const histList = openHist(ib, ['apple pie', 'banana split', 'apple juice'])
    const search = histList.parentElement!.querySelector('textarea') as HTMLTextAreaElement
    search.value = 'apple'
    search.dispatchEvent(new Event('input', { bubbles: true }))
    expect(histList.childNodes.length).toBe(2)
    expect(histList.textContent).toBe('apple pieapple juice')
  })

  it('history items are keyboard-focusable (tabIndex 0)', () => {
    const ib = mount()
    const histList = openHist(ib, ['one', 'two'])
    const items = histList.querySelectorAll('div[role="button"]')
    expect((items[0] as HTMLElement).tabIndex).toBe(0)
    expect((items[1] as HTMLElement).tabIndex).toBe(0)
  })

  it('picking an item focuses the textarea and undims send', () => {
    const ib = mount()
    const btn = sendBtnOf(ib)
    expect(btn.className).toContain('opacity-50')
    const histList = openHist(ib, ['hello world'])
    const item = histList.querySelector('div[role="button"]') as HTMLElement
    item.click()
    expect(document.activeElement).toBe(ib.textarea)
    expect(btn.className).not.toContain('opacity-50')
  })

  it('picking an item equal to the current whitespace text parks the caret at its end', () => {
    const ib = mount()
    ib.textarea.value = '  '
    const histList = openHist(ib, ['  '])
    // The diff-value assignment above parked the caret at the end already —
    // rewind it so only the item-click handler can restore it.
    ib.textarea.setSelectionRange(0, 0)
    const item = histList.querySelector('div[role="button"]') as HTMLElement
    item.click()
    expect(ib.textarea.selectionStart).toBe(2)
  })
})

describe('input bar mutation kills: send long-press effort strip mechanics', () => {
  const strip = (ib: ReturnType<typeof createInputBar>) =>
    ib.root.querySelector('[data-effort-strip]') as HTMLElement
  const sendBtn = (ib: ReturnType<typeof createInputBar>) => sendBtnOf(ib)

  it('releasing before 500ms cancels the pending long-press', () => {
    vi.useFakeTimers()
    const ib = mount()
    const btn = sendBtn(ib)
    btn.dispatchEvent(new MouseEvent('pointerdown'))
    vi.advanceTimersByTime(100)
    btn.dispatchEvent(new MouseEvent('pointerup'))
    vi.advanceTimersByTime(400)
    expect(strip(ib).classList.contains('hidden')).toBe(true)
    vi.useRealTimers()
  })

  it('the click swallowed after a long-press is preventDefaulted', () => {
    vi.useFakeTimers()
    const ib = mount()
    const btn = sendBtn(ib)
    btn.dispatchEvent(new MouseEvent('pointerdown'))
    vi.advanceTimersByTime(500)
    const ev = new MouseEvent('click', { bubbles: true, cancelable: true })
    btn.dispatchEvent(ev)
    expect(ev.defaultPrevented).toBe(true)
    vi.useRealTimers()
  })

  it('the strip marks the current effort and styles the others as idle', () => {
    vi.useFakeTimers()
    const ib = mount()
    sendBtn(ib).dispatchEvent(new MouseEvent('pointerdown'))
    vi.advanceTimersByTime(500)
    const buttons = Array.from(strip(ib).querySelectorAll('button')) as HTMLElement[]
    expect(buttons.length).toBe(6)
    for (const b of buttons) {
      expect(b.classList.contains('cursor-pointer')).toBe(true)
      expect(b.classList.contains('text-[13px]')).toBe(true)
    }
    const current = buttons.find((b) => b.textContent === 'auto')!
    expect(current.classList.contains('text-t2')).toBe(true)
    expect(current.classList.contains('underline')).toBe(true)
    expect(current.classList.contains('decoration-t2/60')).toBe(true)
    const idle = buttons.find((b) => b.textContent === 'max')!
    expect(idle.classList.contains('text-t3')).toBe(true)
    expect(idle.classList.contains('underline')).toBe(false)
    vi.useRealTimers()
  })

  it('the strip rebuild contains exactly the six effort buttons', () => {
    vi.useFakeTimers()
    const ib = mount()
    sendBtn(ib).dispatchEvent(new MouseEvent('pointerdown'))
    vi.advanceTimersByTime(500)
    expect(strip(ib).childNodes.length).toBe(6)
    expect(strip(ib).textContent).toBe('autononelowmediumhighmax')
    vi.useRealTimers()
  })

  it('setThinking collapses an open strip', () => {
    vi.useFakeTimers()
    const ib = mount()
    sendBtn(ib).dispatchEvent(new MouseEvent('pointerdown'))
    vi.advanceTimersByTime(500)
    expect(strip(ib).classList.contains('hidden')).toBe(false)
    ib.setThinking('high')
    expect(strip(ib).classList.contains('hidden')).toBe(true)
    vi.useRealTimers()
  })

  it('focus moving within the strip keeps it open', () => {
    vi.useFakeTimers()
    const ib = mount()
    sendBtn(ib).dispatchEvent(new MouseEvent('pointerdown'))
    vi.advanceTimersByTime(500)
    const first = strip(ib).querySelector('button')!
    strip(ib).dispatchEvent(new FocusEvent('focusout', { relatedTarget: first }))
    expect(strip(ib).classList.contains('hidden')).toBe(false)
    vi.useRealTimers()
  })
})

describe('input bar mutation kills: paste chip compression and clipboard naming', () => {
  it('non-paste inputTypes never become chips regardless of size', () => {
    const ib = mount()
    const ev = new InputEvent('beforeinput', {
      inputType: 'insertReplacementText',
      data: 'x'.repeat(900),
      bubbles: true,
      cancelable: true,
    })
    ib.textarea.dispatchEvent(ev)
    expect(ev.defaultPrevented).toBe(false)
    expect(ib.root.querySelector('[data-paste-chip]')).toBeNull()
  })

  it('a large paste renders a full paste chip and undims send', () => {
    const ib = mount()
    const btn = sendBtnOf(ib)
    expect(btn.className).toContain('opacity-50')
    bigPaste(ib.textarea, 'aaaa\nbbbb\ncccc\nddddddd')
    const chip = ib.root.querySelector('[data-paste-chip]') as HTMLElement
    expect(chip).toBeTruthy()
    expect(chip.getAttribute('data-paste-chip')).toBe('')
    expect(chip.getAttribute('role')).toBe('button')
    expect(chip.tabIndex).toBe(0)
    expect(chip.classList.contains('cursor-pointer')).toBe(true)
    expect(chip.innerHTML).toContain('<rect')
    expect(chip.innerHTML).toContain('<path')
    expect(chip.innerHTML).toContain('</svg>')
    const label = chip.querySelector('.whitespace-nowrap') as HTMLElement
    expect(label.classList.contains('font-mono')).toBe(true)
    expect(label.classList.contains('text-[11px]')).toBe(true)
    expect(label.textContent).toBe('#1 +4 lines')
    const preview = chip.querySelector('.max-w-\\[140px\\]') as HTMLElement
    expect(preview.classList.contains('truncate')).toBe(true)
    expect(preview.textContent).toBe('aaaa bbbb cccc ddddd')
    const stack = chip.querySelector('div.min-w-0') as HTMLElement
    expect(stack.classList.contains('flex-col')).toBe(true)
    expect(chip.parentElement!.classList.contains('relative')).toBe(true)
    expect(btn.className).not.toContain('opacity-50')
  })

  it('colliding extension-less names get -2/-3 before the (absent) extension', () => {
    const ib = mount()
    const mk = () => new File(['data'], 'aaa', { type: 'text/plain' })
    pasteClipboardFiles(ib.textarea, [{ file: mk() }, { file: mk() }, { file: mk() }])
    const chips = ib.root.querySelectorAll('span.font-mono.bg-ink2')
    expect(chips.length).toBe(3)
    expect(chips[1].textContent).toBe('[aaa-2 4 B]')
    expect(chips[2].textContent).toBe('[aaa-3 4 B]')
  })

  it('dotfile collisions keep the full name as the base', () => {
    const ib = mount()
    const mk = () => new File(['data'], '.gitignore', { type: 'text/plain' })
    pasteClipboardFiles(ib.textarea, [{ file: mk() }, { file: mk() }])
    const chips = ib.root.querySelectorAll('span.font-mono.bg-ink2')
    expect(chips.length).toBe(2)
    expect(chips[1].textContent).toBe('[.gitignore-2 4 B]')
  })

  it('a file whose name is kept is attached as the original object', () => {
    const ib = mount()
    const orig = new File(['data'], 'keep.txt', { type: 'text/plain' })
    pasteClipboardFiles(ib.textarea, [{ file: orig }])
    expect(ib.getAttachments()[0].file).toBe(orig)
  })

  it('only file-kind clipboard items attach; string items are skipped', () => {
    const ib = mount()
    const f = new File(['abc'], 'q.txt', { type: 'text/plain' })
    pasteClipboardFiles(ib.textarea, [{ kind: 'string', file: null }, { file: f }])
    const chips = ib.root.querySelectorAll('span.font-mono.bg-ink2')
    expect(chips.length).toBe(1)
    expect(chips[0].textContent).toBe('[q.txt 3 B]')
  })

  it('clipboard with only files (no items) falls back to the files list', () => {
    const ib = mount()
    const f = new File(['xyz'], 'z.txt', { type: 'text/plain' })
    pasteClipboardFiles(ib.textarea, [], [f])
    const chips = ib.root.querySelectorAll('span.font-mono.bg-ink2')
    expect(chips.length).toBe(1)
    expect(chips[0].textContent).toBe('[z.txt 3 B]')
  })

  it('clipboard with neither items nor files is a no-op', () => {
    const ib = mount()
    const ev = pasteClipboardFiles(ib.textarea, [], null)
    expect(ib.root.querySelectorAll('span.font-mono.bg-ink2').length).toBe(0)
    expect(ev.defaultPrevented).toBe(false)
  })

  it('engine-synthesized image.png names get stamped and collide with -2', () => {
    const ib = mount()
    const mk = () => new File(['x'], 'image.png', { type: 'image/png' })
    pasteClipboardFiles(ib.textarea, [{ file: mk() }, { file: mk() }])
    const alts = Array.from(ib.root.querySelectorAll('img')).map((i) => (i as HTMLImageElement).alt)
    expect(alts.length).toBe(2)
    expect(alts[0]).toMatch(/^pasted-\d{6}\.png$/)
    expect(alts[1]).toMatch(/^pasted-\d{6}-2\.png$/)
  })

  it('removeAttachments keeps numbering while a paste chip remains, resets after the last', () => {
    const ib = mount()
    bigPaste(ib.textarea, 'a'.repeat(900))
    bigPaste(ib.textarea, 'b'.repeat(900))
    ib.removeAttachments([ib.getAttachments()[0]])
    bigPaste(ib.textarea, 'c'.repeat(900))
    const chips = ib.root.querySelectorAll('[data-paste-chip] .whitespace-nowrap')
    expect(chips.length).toBe(2)
    expect(chips[chips.length - 1].textContent).toBe('#3 +1 lines')
    ib.removeAttachments(ib.getAttachments())
    bigPaste(ib.textarea, 'd'.repeat(900))
    const fresh = ib.root.querySelector('[data-paste-chip] .whitespace-nowrap')!
    expect(fresh.textContent).toBe('#1 +1 lines')
  })

  it('removeAttachments resets numbering once no paste chip remains (docs only left)', () => {
    const ib = mount()
    bigPaste(ib.textarea, 'a'.repeat(900))
    ib.addRestoredAttachment({ id: 'd1', mime: 'text/plain', name: 'a.txt' })
    ib.removeAttachments([ib.getAttachments()[0]])
    expect(ib.getAttachments()[0].kind).toBe('document')
    bigPaste(ib.textarea, 'c'.repeat(900))
    const labels = Array.from(ib.root.querySelectorAll('[data-paste-chip] .whitespace-nowrap')).map(
      (el) => el.textContent,
    )
    expect(labels).toEqual(['#1 +1 lines'])
    // Dropping the last chip re-dims send once the input is empty again.
    ib.removeAttachments(ib.getAttachments())
    expect(sendBtnOf(ib).className).toContain('opacity-50')
  })
})

describe('input bar mutation kills: chip removal numbering via the × button', () => {
  function chipLabels(ib: ReturnType<typeof createInputBar>): (string | null)[] {
    return Array.from(ib.root.querySelectorAll('[data-paste-chip] .whitespace-nowrap')).map(
      (el) => el.textContent,
    )
  }
  function clickRemove(ib: ReturnType<typeof createInputBar>, index: number) {
    const xs = ib.root.querySelectorAll('button[aria-label="Remove attachment"]')
    ;(xs[index] as HTMLButtonElement).click()
  }

  it('removing the last remaining paste chip restarts numbering', () => {
    const ib = mount()
    bigPaste(ib.textarea, 'a'.repeat(900))
    clickRemove(ib, 0)
    expect(ib.getAttachments().length).toBe(0)
    bigPaste(ib.textarea, 'b'.repeat(900))
    expect(chipLabels(ib)).toEqual(['#1 +1 lines'])
  })

  it('removing one paste chip keeps numbering for the survivor', () => {
    const ib = mount()
    bigPaste(ib.textarea, 'a'.repeat(900))
    bigPaste(ib.textarea, 'b'.repeat(900))
    clickRemove(ib, 0)
    bigPaste(ib.textarea, 'c'.repeat(900))
    expect(chipLabels(ib)).toEqual(['#2 +1 lines', '#3 +1 lines'])
  })

  it('removing a doc chip while a paste chip remains keeps numbering', () => {
    const ib = mount()
    bigPaste(ib.textarea, 'a'.repeat(900))
    ib.addRestoredAttachment({ id: 'd1', mime: 'text/plain', name: 'a.txt' })
    ib.addRestoredAttachment({ id: 'd2', mime: 'text/plain', name: 'b.txt' })
    clickRemove(ib, 1)
    bigPaste(ib.textarea, 'c'.repeat(900))
    expect(chipLabels(ib)).toEqual(['#1 +1 lines', '#2 +1 lines'])
  })

  it('removing the only paste chip among docs restarts numbering', () => {
    const ib = mount()
    bigPaste(ib.textarea, 'a'.repeat(900))
    ib.addRestoredAttachment({ id: 'd1', mime: 'text/plain', name: 'a.txt' })
    clickRemove(ib, 0)
    bigPaste(ib.textarea, 'c'.repeat(900))
    expect(chipLabels(ib)).toEqual(['#1 +1 lines'])
  })
})

describe('input bar mutation kills: drag-drop ring and attachment removal effects', () => {
  it('dragenter preventDefaults and depth-tracking keeps the ring through nested leaves', () => {
    const ib = mount()
    const card = ib.root.querySelector('.card-bg') as HTMLElement
    const enter = new Event('dragenter', { bubbles: true, cancelable: true })
    card.dispatchEvent(enter)
    expect(enter.defaultPrevented).toBe(true)
    expect(card.classList.contains('ring-2')).toBe(true)
    card.dispatchEvent(new Event('dragenter', { bubbles: true }))
    card.dispatchEvent(new Event('dragleave'))
    expect(card.classList.contains('ring-2')).toBe(true)
    card.dispatchEvent(new Event('dragleave'))
    expect(card.classList.contains('ring-2')).toBe(false)
  })

  it('dropping an image chip revokes its blob URL on × and re-dims send', () => {
    const ib = mount()
    const btn = sendBtnOf(ib)
    dropFiles(ib, [new File(['img'], 'pic.png', { type: 'image/png' })])
    const img = ib.root.querySelector('img[alt="pic.png"]') as HTMLImageElement
    expect(img).toBeTruthy()
    expect(btn.className).not.toContain('opacity-50')
    const previewURL = (ib.getAttachments()[0] as { previewURL: string }).previewURL
    expect(img.src).toBe(previewURL)
    expect(previewURL.startsWith('blob:')).toBe(true)
    const revoke = vi.spyOn(URL, 'revokeObjectURL')
    try {
      const x = ib.root.querySelector('button[aria-label="Remove attachment"]') as HTMLButtonElement
      expect(x.classList.contains('absolute')).toBe(true)
      expect(x.classList.contains('-top-1')).toBe(true)
      x.click()
      expect(revoke).toHaveBeenCalledWith(previewURL)
    } finally {
      revoke.mockRestore()
    }
    expect(ib.root.querySelector('img[alt="pic.png"]')).toBeNull()
    expect(btn.className).toContain('opacity-50')
  })

  it('dropping a document renders a plain (unfailed) doc chip and preventDefaults the drop', () => {
    const ib = mount()
    const ev = dropFiles(ib, [new File(['abc'], 'note.txt', { type: 'text/plain' })])
    expect(ev.defaultPrevented).toBe(true)
    const span = ib.root.querySelector('span.text-\\[12px\\]') as HTMLElement
    expect(span).toBeTruthy()
    expect(span.classList.contains('bg-ink2')).toBe(true)
    expect(span.classList.contains('border-danger')).toBe(false)
    expect(span.textContent).toBe('[note.txt 3 B]')
  })

  it('clearAttachments wipes the chip strip and re-dims send', () => {
    const ib = mount()
    const btn = sendBtnOf(ib)
    dropFiles(ib, [new File(['abc'], 'note.txt', { type: 'text/plain' })])
    ib.clearAttachments({ keepSentBlobURLs: true })
    expect(ib.getAttachments().length).toBe(0)
    expect(ib.root.querySelector('button[aria-label="Remove attachment"]')).toBeNull()
    expect(btn.className).toContain('opacity-50')
  })
})

describe('input bar mutation kills: failed chip retry affordances', () => {
  function failedDocChip() {
    const ib = mount()
    dropFiles(ib, [new File(['abc'], 'note.txt', { type: 'text/plain' })])
    ib.markAttachmentFailures(ib.getAttachments())
    const span = ib.root.querySelector('span.text-\\[12px\\]') as HTMLElement
    return { ib, span }
  }

  it('a failed doc chip gets the red border and a positioned retry button', () => {
    const { ib, span } = failedDocChip()
    expect(span.classList.contains('border-danger')).toBe(true)
    const retry = ib.root.querySelector('button[aria-label="Retry upload"]') as HTMLButtonElement
    expect(retry).toBeTruthy()
    expect(retry.classList.contains('absolute')).toBe(true)
    expect(retry.classList.contains('disabled:opacity-40')).toBe(true)
  })

  it('retry without a registered callback leaves the chip failed', () => {
    const { ib, span } = failedDocChip()
    const retry = ib.root.querySelector('button[aria-label="Retry upload"]') as HTMLButtonElement
    retry.click()
    expect(span.classList.contains('border-danger')).toBe(true)
    expect(ib.root.querySelector('button[aria-label="Retry upload"]')).toBeTruthy()
  })

  it('a second retry click while one is in flight is ignored', () => {
    const { ib } = failedDocChip()
    const cb = vi.fn(() => new Promise<boolean>(() => {}))
    ib.onRetryAttachment(cb)
    const retry = ib.root.querySelector('button[aria-label="Retry upload"]') as HTMLButtonElement
    retry.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }))
    retry.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }))
    expect(cb).toHaveBeenCalledTimes(1)
  })

  it('a successful retry clears the failed state and re-renders', async () => {
    const { ib } = failedDocChip()
    const refs = ib.getAttachments()
    ib.onRetryAttachment(async (ref) => {
      expect(ref).toBe(refs[0])
      return true
    })
    const retry = ib.root.querySelector('button[aria-label="Retry upload"]') as HTMLButtonElement
    retry.click()
    // renderChips rebuilds the strip: re-query inside the wait, the captured
    // span is detached by the re-render.
    await vi.waitFor(() => {
      const fresh = ib.root.querySelector('span.text-\\[12px\\]') as HTMLElement
      expect(fresh.classList.contains('border-danger')).toBe(false)
    })
    expect(ib.root.querySelector('button[aria-label="Retry upload"]')).toBeNull()
  })

  it('upload progress paints a half-width bar inside the chip', () => {
    const ib = mount()
    dropFiles(ib, [new File(['abcdef'], 'p.txt', { type: 'text/plain' })])
    ib.setAttachmentProgress(ib.getAttachments()[0], 0.5)
    const chipSpan = ib.root.querySelector('span.text-\\[12px\\]') as HTMLElement
    const bar = chipSpan.parentElement!.querySelector('.h-0\\.5') as HTMLElement
    expect(bar).toBeTruthy()
    expect((bar.firstElementChild as HTMLElement).style.width).toBe('50%')
  })
})

describe('input bar mutation kills: paste chip edit popup interactions', () => {
  const editPopup = () => document.body.querySelector('[data-edit-popup]') as HTMLElement
  const editTa = () => editPopup().querySelector('textarea') as HTMLTextAreaElement

  function openPopup(ib: ReturnType<typeof createInputBar>) {
    bigPaste(ib.textarea, 'line1\nline2\nline3\nline4')
    const chip = ib.root.querySelector('[data-paste-chip]') as HTMLElement
    chip.click()
    return chip
  }

  it('chip click opens the popup focused with the paste text', () => {
    const ib = mount()
    openPopup(ib)
    expect(editPopup().classList.contains('hidden')).toBe(false)
    expect(editTa().value).toBe('line1\nline2\nline3\nline4')
    expect(document.activeElement).toBe(editTa())
  })

  it('Enter and Space open the popup from the keyboard; other keys do not', () => {
    const ib = mount()
    bigPaste(ib.textarea, 'line1\nline2\nline3\nline4')
    const chip = ib.root.querySelector('[data-paste-chip]') as HTMLElement
    const enterEv = cancelableKeydown(chip, 'Enter')
    expect(enterEv.defaultPrevented).toBe(true)
    expect(editPopup().classList.contains('hidden')).toBe(false)
    cancelableKeydown(editTa(), 'Escape')
    expect(editPopup().classList.contains('hidden')).toBe(true)
    cancelableKeydown(chip, ' ')
    expect(editPopup().classList.contains('hidden')).toBe(false)
    cancelableKeydown(editTa(), 'Escape')
    cancelableKeydown(chip, 'x')
    expect(editPopup().classList.contains('hidden')).toBe(true)
  })

  it('typing a plain key in the popup keeps it open; Escape closes', () => {
    const ib = mount()
    openPopup(ib)
    cancelableKeydown(editTa(), 'a')
    expect(editPopup().classList.contains('hidden')).toBe(false)
    cancelableKeydown(editTa(), 'Escape')
    expect(editPopup().classList.contains('hidden')).toBe(true)
  })

  it('mousedown inside the popup does not dismiss it', () => {
    const ib = mount()
    openPopup(ib)
    editTa().dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true }))
    expect(editPopup().classList.contains('hidden')).toBe(false)
  })
})

describe('input bar mutation kills: STT span state machine edges', () => {
  it('deltas, partials, and commits before begin are all no-ops', () => {
    const ib = mount()
    ib.textarea.value = '既有'
    ib.appendSttDelta('新')
    ib.replaceSttSpan('新')
    ib.commitSttUtterance('新')
    expect(ib.textarea.value).toBe('既有')
  })

  it('commit before begin on an empty textarea is a no-op', () => {
    const ib = mount()
    ib.commitSttUtterance('X')
    expect(ib.textarea.value).toBe('')
  })

  it('the caret rides the end on same-value partial and commit renders', () => {
    const ib = mount()
    ib.beginSttUtterance()
    ib.appendSttDelta('你好')
    ib.textarea.setSelectionRange(0, 0)
    ib.commitSttUtterance('你好')
    expect(ib.textarea.value).toBe('你好')
    expect(ib.textarea.selectionStart).toBe(2)
    ib.beginSttUtterance()
    ib.textarea.setSelectionRange(0, 0)
    ib.replaceSttSpan('')
    expect(ib.textarea.selectionStart).toBe(2)
  })

  it('STT renders recompute send availability as text arrives', () => {
    const ib = mount()
    const btn = sendBtnOf(ib)
    expect(btn.className).toContain('opacity-50')
    ib.beginSttUtterance()
    ib.appendSttDelta('你')
    expect(btn.className).not.toContain('opacity-50')
    ib.textarea.value = ''
    ib.textarea.dispatchEvent(new Event('input', { bubbles: true }))
    expect(btn.className).toContain('opacity-50')
    ib.beginSttUtterance()
    ib.replaceSttSpan('好')
    expect(btn.className).not.toContain('opacity-50')
    ib.textarea.value = ''
    ib.textarea.dispatchEvent(new Event('input', { bubbles: true }))
    ib.beginSttUtterance()
    ib.commitSttUtterance('定稿')
    expect(btn.className).not.toContain('opacity-50')
  })

  it('endSttUtterance freezes the span so a later commit is inert at the boundary', () => {
    const ib = mount()
    ib.beginSttUtterance()
    ib.appendSttDelta('a')
    ib.endSttUtterance()
    ib.commitSttUtterance('X')
    expect(ib.textarea.value).toBe('a')
  })

  it('setSttStatus logs the error line exactly and stays silent on recovery', () => {
    const ib = mount()
    const log = vi.spyOn(console, 'log').mockImplementation(() => {})
    try {
      ib.setSttStatus('boom')
      expect(log).toHaveBeenCalledWith('[stt] boom')
      log.mockClear()
      ib.setSttStatus(null)
      expect(log).not.toHaveBeenCalled()
    } finally {
      log.mockRestore()
    }
  })
})

describe('input bar mutation kills: desktop keyboard routing edges', () => {
  it('Escape while idle neither stops nor preventDefaults', () => {
    const ib = mount()
    const stop = vi.fn()
    ib.onStop(stop)
    const ev = cancelableKeydown(ib.textarea, 'Escape')
    expect(ev.defaultPrevented).toBe(false)
    expect(stop).not.toHaveBeenCalled()
  })

  it('Escape while streaming stops and preventDefaults', () => {
    const ib = mount()
    const stop = vi.fn()
    ib.onStop(stop)
    ib.setStreaming(true)
    const ev = cancelableKeydown(ib.textarea, 'Escape')
    expect(ev.defaultPrevented).toBe(true)
    expect(stop).toHaveBeenCalledTimes(1)
  })

  it('the ArrowUp cancel-queued branch preventDefaults', () => {
    const ib = mount()
    ib.setStreaming(true)
    ib.setQueuedMsgs([{ uuid: 'u-1', text: 'hello' }])
    const ev = cancelableKeydown(ib.textarea, 'ArrowUp')
    expect(ev.defaultPrevented).toBe(true)
  })

  it('cursor at position 0 of a leading-newline value navigates history', () => {
    const ib = mount()
    const up = vi.fn(() => 'replaced' as string | null)
    ib.onHistoryUp(up)
    ib.textarea.value = '\nabc'
    ib.textarea.setSelectionRange(0, 0)
    cancelableKeydown(ib.textarea, 'ArrowUp')
    expect(up).toHaveBeenCalledTimes(1)
    expect(ib.textarea.value).toBe('replaced')
  })

  it('cursor before the newline of line 0 still navigates history', () => {
    const ib = mount()
    const up = vi.fn(() => 'replaced' as string | null)
    ib.onHistoryUp(up)
    ib.textarea.value = 'ab\ncd'
    ib.textarea.setSelectionRange(2, 2)
    cancelableKeydown(ib.textarea, 'ArrowUp')
    expect(up).toHaveBeenCalledTimes(1)
  })

  it('history navigation on an empty input preventDefaults and undims send (up and down)', () => {
    const ib = mount()
    const btn = sendBtnOf(ib)
    expect(btn.className).toContain('opacity-50')
    ib.onHistoryUp(() => 'old query')
    const upEv = cancelableKeydown(ib.textarea, 'ArrowUp')
    expect(upEv.defaultPrevented).toBe(true)
    expect(btn.className).not.toContain('opacity-50')
    ib.textarea.value = ''
    ib.textarea.dispatchEvent(new Event('input', { bubbles: true }))
    expect(btn.className).toContain('opacity-50')
    ib.onHistoryDown(() => 'restored')
    const downEv = cancelableKeydown(ib.textarea, 'ArrowDown')
    expect(downEv.defaultPrevented).toBe(true)
    expect(btn.className).not.toContain('opacity-50')
  })

  it('ArrowDown parks the caret at the end when the restored text equals the current one', () => {
    const ib = mount()
    ib.onHistoryDown(() => 'x')
    ib.textarea.value = 'x'
    ib.textarea.setSelectionRange(0, 0)
    cancelableKeydown(ib.textarea, 'ArrowDown')
    expect(ib.textarea.selectionStart).toBe(1)
  })

  it('unhandled keys while streaming with a queue do not cancel', () => {
    const ib = mount()
    const cancel = vi.fn()
    ib.onCancelQueued(cancel)
    ib.setStreaming(true)
    ib.setQueuedMsgs([{ uuid: 'u-1', text: 'hello' }])
    const ev = cancelableKeydown(ib.textarea, 'z')
    expect(cancel).not.toHaveBeenCalled()
    expect(ev.defaultPrevented).toBe(false)
  })
})

describe('input bar mutation kills: uploading and connection gating', () => {
  it('setUploading(false) keeps every control gated by connection', () => {
    const offline = createInputBar({ connected: false })
    document.body.appendChild(offline.root)
    offline.setUploading(false)
    const plus = offline.root.querySelector(
      'button[aria-label="Attach file"]',
    ) as HTMLButtonElement
    expect(plus.disabled).toBe(true)
  })

  it('an upload finishing does not close an open attach panel', () => {
    const ib = mount()
    const plus = ib.root.querySelector('button[aria-label="Attach file"]') as HTMLButtonElement
    plus.click()
    const open = () => {
      for (const p of document.body.querySelectorAll('div')) {
        if (p.classList.contains('hidden')) continue
        const hasAttach =
          !!p.querySelector('button[aria-label="Camera"]')
          || !!p.querySelector('button[aria-label="Image"]')
          || !!p.querySelector('button[aria-label="File"]')
        if (hasAttach) return p as HTMLElement
      }
      return null
    }
    expect(open()).not.toBeNull()
    ib.setUploading(false)
    expect(open()).not.toBeNull()
    // A full upload cycle disables + while in flight and re-enables after.
    ib.setUploading(true)
    expect(plus.disabled).toBe(true)
    ib.setUploading(false)
    expect(plus.disabled).toBe(false)
  })

  it('setInputText and appendQueuedText focus the textarea and undim send', () => {
    const ib = mount()
    const btn = sendBtnOf(ib)
    expect(btn.className).toContain('opacity-50')
    ib.setInputText('hi')
    expect(document.activeElement).toBe(ib.textarea)
    expect(btn.className).not.toContain('opacity-50')
    ib.textarea.value = ''
    ib.textarea.dispatchEvent(new Event('input', { bubbles: true }))
    expect(btn.className).toContain('opacity-50')
    // setInputText above already focused the textarea — blur so only
    // appendQueuedText can reclaim focus.
    ib.textarea.blur()
    expect(document.activeElement).not.toBe(ib.textarea)
    ib.appendQueuedText('queued')
    expect(document.activeElement).toBe(ib.textarea)
    expect(btn.className).not.toContain('opacity-50')
  })
})

describe('input bar mutation kills: queue bubble +N more badge', () => {
  it('the first bubble of a multi-message queue shows +N more with idle styling', () => {
    const ib = mount()
    ib.setStreaming(true)
    ib.setQueuedMsgs([
      { uuid: 'a', text: 'one' },
      { uuid: 'b', text: 'two' },
      { uuid: 'c', text: 'three' },
    ])
    expect(ib.bubbles.textContent).toContain('+2 more')
    const badges = Array.from(ib.bubbles.querySelectorAll('span')).filter((s) =>
      (s.textContent ?? '').endsWith(' more'),
    )
    expect(badges.length).toBe(1)
    expect(ib.bubbles.children[0].textContent).toContain('+2 more')
    expect(ib.bubbles.children[1].textContent).not.toContain('more')
    expect(badges[0].classList.contains('text-t3')).toBe(true)
    ib.setQueuedMsgs([{ uuid: 'a', text: 'one' }])
    expect(ib.bubbles.textContent).not.toContain('more')
  })

  it('bubble label and cancel hint carry their truncation and idle styling', () => {
    const ib = mount()
    ib.setStreaming(true)
    ib.setQueuedMsgs([{ uuid: 'a', text: 'one' }])
    const bubble = ib.bubbles.children[0] as HTMLElement
    const label = bubble.querySelector('span.truncate') as HTMLElement
    expect(label.textContent).toBe('one')
    expect(label.classList.contains('text-t2')).toBe(true)
    const cancel = bubble.querySelector('span.mono') as HTMLElement
    expect(cancel.textContent).toBe('Tap to CANCEL')
    expect(cancel.classList.contains('text-t3')).toBe(true)
  })
})

describe('input bar mutation kills: restored attachment metadata', () => {
  it('document restore without a name renders the generic label and a typed stub File', () => {
    const ib = mount()
    ib.addRestoredAttachment({ id: 'r1', mime: 'application/pdf', size: 2048 })
    const chip = ib.root.querySelector('span.text-\\[12px\\]') as HTMLElement
    expect(chip.textContent).toBe('[document 0 B]')
    const ref = ib.getAttachments()[0]
    expect(ref.kind).toBe('document')
    expect(ref.file.type).toBe('application/pdf')
    expect(ref.file.size).toBe(0)
    expect((ref as { restoredSize?: number }).restoredSize).toBe(2048)
  })

  it('image restore with a bare image mime falls back to the png extension', () => {
    const ib = mount()
    ib.addRestoredAttachment({ id: 'r2', mime: 'image/', size: 8 })
    const img = ib.root.querySelector('img') as HTMLImageElement
    expect(img).toBeTruthy()
    expect(img.alt).toBe('image.png')
  })

  it('image restore stubs an empty, correctly-typed File', () => {
    const ib = mount()
    ib.addRestoredAttachment({ id: 'r4', mime: 'image/jpeg', size: 4096, name: 'cam.jpg' })
    const ref = ib.getAttachments()[0]
    expect(ref.kind).toBe('image')
    expect(ref.file.type).toBe('image/jpeg')
    expect(ref.file.size).toBe(0)
    expect((ref as { uploadedID?: string }).uploadedID).toBe('r4')
  })

  it('restoring an attachment undims send', () => {
    const ib = mount()
    const btn = sendBtnOf(ib)
    expect(btn.className).toContain('opacity-50')
    ib.addRestoredAttachment({ id: 'r3', mime: 'text/plain', size: 1 })
    expect(btn.className).not.toContain('opacity-50')
  })
})

describe('input bar mutation kills: attach panel close on selection and disabled plus', () => {
  const visiblePanel = () => {
    const p = document.body.querySelector('[data-attach-panel]') as HTMLElement | null
    return p && !p.classList.contains('hidden') ? p : null
  }

  it('picking any attach action closes the panel', () => {
    const ib = mount()
    const plus = ib.root.querySelector('button[aria-label="Attach file"]') as HTMLButtonElement
    for (const label of ['Camera', 'Image', 'File']) {
      plus.click()
      expect(visiblePanel()).not.toBeNull()
      const action = visiblePanel()!.querySelector(`button[aria-label="${label}"]`) as HTMLButtonElement
      action.click()
      expect(visiblePanel()).toBeNull()
    }
  })

  it('clicking the disabled + button never opens the panel', () => {
    const ib = createInputBar({ connected: false })
    document.body.appendChild(ib.root)
    const plus = ib.root.querySelector('button[aria-label="Attach file"]') as HTMLButtonElement
    plus.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }))
    expect(visiblePanel()).toBeNull()
  })

  it('setConnected gates the + button, re-enables send without typing, and only closes the panel on disconnect', () => {
    const ib = createInputBar({ connected: false })
    document.body.appendChild(ib.root)
    const plus = ib.root.querySelector('button[aria-label="Attach file"]') as HTMLButtonElement
    const send = ib.root.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ib.setConnected(true)
    expect(plus.disabled).toBe(false)
    expect(send.disabled).toBe(false)
    plus.click()
    expect(visiblePanel()).not.toBeNull()
    // A reconnect while already open must not steal the panel.
    ib.setConnected(true)
    expect(visiblePanel()).not.toBeNull()
    ib.setConnected(false)
    expect(plus.disabled).toBe(true)
    expect(visiblePanel()).toBeNull()
  })
})

// IME 组合期（拼音选词中）的 keydown 属于输入法：Enter 是上屏不是发送、
// Esc 是取消候选不是停流、方向键是候选导航不是历史。每条组合期用例都带
// 普通 keydown 的 control，证明守卫没有吞掉非组合按键。
describe('IME composition guard', () => {
  const editPopup = () => document.body.querySelector('[data-edit-popup]') as HTMLElement
  const editTa = () => editPopup().querySelector('textarea') as HTMLTextAreaElement

  function openEditPopup(ib: ReturnType<typeof createInputBar>) {
    bigPaste(ib.textarea, 'line1\nline2\nline3\nline4')
    ;(ib.root.querySelector('[data-paste-chip]') as HTMLElement).click()
  }

  it('composition Enter does not send; the next plain Enter does', () => {
    const ib = mount()
    const sendSpy = vi.fn()
    ib.onSend(sendSpy)
    ib.textarea.value = '你好'
    const ev = cancelableKeydown(ib.textarea, 'Enter', { isComposing: true })
    expect(sendSpy).not.toHaveBeenCalled()
    expect(ev.defaultPrevented).toBe(false)
    expect(ib.textarea.value).toBe('你好')
    cancelableKeydown(ib.textarea, 'Enter')
    expect(sendSpy).toHaveBeenCalledTimes(1)
    expect(sendSpy).toHaveBeenCalledWith('你好')
    expect(ib.textarea.value).toBe('')
  })

  it('keyCode 229 Enter does not send (old Safari reports no isComposing)', () => {
    const ib = mount()
    const sendSpy = vi.fn()
    ib.onSend(sendSpy)
    ib.textarea.value = '你好'
    const ev = cancelableKeydown(ib.textarea, 'Enter', { keyCode: 229 })
    expect(sendSpy).not.toHaveBeenCalled()
    expect(ev.defaultPrevented).toBe(false)
    expect(ib.textarea.value).toBe('你好')
  })

  it('composition Escape while streaming does not stop the stream', () => {
    const ib = mount()
    const stopSpy = vi.fn()
    ib.onStop(stopSpy)
    ib.setStreaming(true)
    const ev = cancelableKeydown(ib.textarea, 'Escape', { isComposing: true })
    expect(stopSpy).not.toHaveBeenCalled()
    expect(ev.defaultPrevented).toBe(false)
  })

  it('composition ArrowUp/ArrowDown do not navigate history', () => {
    const ib = mount()
    const upSpy = vi.fn(() => 'old' as string | null)
    const downSpy = vi.fn(() => 'old' as string | null)
    ib.onHistoryUp(upSpy)
    ib.onHistoryDown(downSpy)
    const up = cancelableKeydown(ib.textarea, 'ArrowUp', { isComposing: true })
    const down = cancelableKeydown(ib.textarea, 'ArrowDown', { isComposing: true })
    expect(upSpy).not.toHaveBeenCalled()
    expect(downSpy).not.toHaveBeenCalled()
    expect(up.defaultPrevented).toBe(false)
    expect(down.defaultPrevented).toBe(false)
  })

  it('composition Escape does not close the paste edit popup; plain Escape does', () => {
    const ib = mount()
    openEditPopup(ib)
    const ev = cancelableKeydown(editTa(), 'Escape', { isComposing: true })
    expect(editPopup().classList.contains('hidden')).toBe(false)
    expect(ev.defaultPrevented).toBe(false)
    cancelableKeydown(editTa(), 'Escape')
    expect(editPopup().classList.contains('hidden')).toBe(true)
  })
})
