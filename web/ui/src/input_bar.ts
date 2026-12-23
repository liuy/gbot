import { t } from './i18n'
import { formatArtifactSize } from './artifact'
import { createPopupPanel, createAnchoredPopup, positionAnchoredPopup, createPopupHost, isImeKeyEvent } from './utils'
import { createElement, createNode, cx } from './dom'
import { renderIcon } from './icons'
import { createIconButton, type IconButtonOptions } from './buttons'
import { joinSttText } from './stt'

// AttachmentRef is the in-memory representation of a file the user has added
// to the chip strip but not yet sent. Image refs carry a blob URL for the
// thumbnail preview; document refs only carry metadata. uploadProgress
// (0..1) is set during the XHR upload (xhr.upload.onprogress) so renderChips
// can paint a thin blue progress bar; undefined when no upload is in flight.
//
// uploadedID is the server-side content-addressed id the /api/upload route
// returned for this ref's bytes (set after a successful upload, kept across
// retries). Undefined means the upload has not yet completed or has failed;
// onSend uses this to skip re-uploading refs whose bytes are already staged
// server-side.
export type AttachmentRef =
  | { kind: 'image'; file: File; previewURL: string; remotePath?: string; mime?: string; failed?: boolean; uploadProgress?: number; uploadedID?: string; restoredSize?: number }
  | { kind: 'document'; file: File; remotePath?: string; failed?: boolean; uploadProgress?: number; uploadedID?: string; restoredSize?: number }
  // paste refs carry failed?/uploadProgress? purely for union compat —
  // markAttachmentFailures and setAttachmentProgress write to the
  // unconstrained AttachmentRef type. Paste never enters the upload loop
  // (filtered in chat.ts onSend), so these stay undefined at runtime and
  // renderChips' guards skip them.
  | { kind: 'paste'; text: string; lineCount: number; seq: number; failed?: boolean; uploadProgress?: number }

// QueuedMsg mirrors the metadata wire entry for a message waiting in the
// server-side attachment queue while a query is streaming. Attachments are
// metadata-only — the backend never sends image bytes in the snapshot, and
// image entries carry no name (filenames don't survive into the queue's
// content blocks), so the chip label falls back to the mime.
export type QueuedMsg = {
  uuid: string
  text: string
  // previewURL keeps image blob URLs alive across the queue lifetime so a
  // cancel-restore can rebuild the chip thumbnail locally (the blobs are
  // never revoked — removeAttachments only drops refs).
  attachments?: { name?: string; mime: string; size?: number; previewURL?: string }[]
}

// INTENTIONAL DIVERGENCE from the TUI (pkg/tui/app.go newlineCount at lines
// 1736-1744), which does `\r`→`\n` then counts `\n` — that double-counts
// `\r\n` (a Windows paste of N CRLFs yields newlineCount === 2N). This
// implementation counts `\r\n` as ONE line break (skipping the trailing
// `\n`), matching what a user sees in an editor. Bare `\r` and bare `\n`
// each count as 1.
function countNewlines(text: string): number {
  let count = 0
  for (let i = 0; i < text.length; i++) {
    const ch = text.charCodeAt(i)
    if (ch === 0x0d) { count++; i++; continue }
    if (ch === 0x0a) { count++ }
  }
  return count
}

// PASTED_EXT maps clipboard mimes to filename extensions for pasted blobs
// that arrive without a usable name. Everything unmapped (including empty
// and octet-stream) becomes .bin; the server sniffs magic bytes anyway
// (pkg/wui/attachment.go classifyAttachment), so this only
// affects display.
const PASTED_EXT: Record<string, string> = {
  'image/png': 'png',
  'image/jpeg': 'jpg',
  'image/gif': 'gif',
  'image/webp': 'webp',
  'image/bmp': 'bmp',
  'image/tiff': 'tiff',
  'image/svg+xml': 'svg',
}

// SYNTHESIZED_NAME matches the generic name every engine invents for bitmap
// clipboard data (screenshots, "copy image"): Chromium has minted
// "image.png" since 2017 "as Firefox does", and WebKit does the same. The
// OS clipboard carries no filename, so these get the pasted- stamp rather
// than piling up as identical image.png chips.
const SYNTHESIZED_NAME = /^image\.(png|jpe?g|gif|webp|bmp|tiff?)$/i

export interface InputBarHandles {
  root: HTMLElement
  bubbles: HTMLElement
  textarea: HTMLTextAreaElement
  setStreaming: (s: boolean) => void
  setUploading: (u: boolean) => void      // distinct from setStreaming — disables + and textarea
  // The hold-to-talk direct-send gates on this: while an upload is in
  // flight the dictation release must NOT fire onSend (it would re-upload
  // the in-flight ref) — it degrades to edit-into-bar instead.
  isUploading(): boolean
  setQueuedMsgs: (q: QueuedMsg[]) => void
  setInputText: (text: string) => void
  appendQueuedText: (text: string) => void
  addRestoredAttachment: (meta: { id: string; name?: string; mime: string; size?: number; previewURL?: string }) => void
  setConnected: (c: boolean) => void
  getAttachments: () => AttachmentRef[]
  markAttachmentFailures: (refs: AttachmentRef[]) => void
  setAttachmentProgress: (ref: AttachmentRef, frac: number) => void
  // removeAttachments drops the listed refs from the chip strip without
  // revoking their blob URLs. Used after a successful send: the rendered
  // user-message <img> still holds a reference to previewURL, so revoking
  // here would blank the image. Failed refs NOT in the list stay in the
  // strip so the user can hit the retry button.
  removeAttachments: (refs: AttachmentRef[]) => void
  clearAttachments: (opts?: { keepSentBlobURLs?: boolean }) => void
  onAttachmentsChange: (cb: () => void) => void
  // onRetryAttachment registers the callback fired when the user taps a
  // failed chip's retry button. The callback performs the upload and
  // returns true on success (caller clears failed state) or false on
  // failure (chip stays red).
  onRetryAttachment: (cb: (ref: AttachmentRef) => Promise<boolean>) => void
  onSend: (cb: (text: string) => void) => void
  onStop: (cb: () => void) => void
  onCancelQueued: (cb: () => void) => void
  // setThinking syncs the pill to a server-resolved effort (config /
  // model_switched / metadata frames). The server is the single source of
  // truth — local clicks only emit onThinkingSelect and wait for the echo.
  setThinking: (effort: string) => void
  onThinkingSelect: (cb: (effort: string) => void) => void
  onHistoryUp: (cb: (current: string) => string | null) => void
  onHistoryDown: (cb: () => string | null) => void
  onHistoryReset: (cb: () => void) => void
  onHistoryPicker: (cb: () => string[]) => void
  // STT rendering: progressive append + commit-replace. joinSttText runs
  // here and only here — this module owns the textarea value.
  // stt-off rules the hold hint EMPTY (no fallback copy, no i18n key) and
  // disarms the 300ms press; the flag re-reads the keyboard mode on return.
  setSttAvailable: (a: boolean) => void
  setSttListening: (on: boolean) => void
  beginSttUtterance: () => void
  appendSttDelta: (text: string) => void
  replaceSttSpan: (text: string) => void
  commitSttUtterance: (finalText: string) => void
  endSttUtterance: () => void
  setSttStatus: (msg: string | null) => void
  // onHoldTalk fires when a press on the input wrap holds ≥300ms without
  // moving >12px. The origin (pointerdown point + pointer id) is the hold
  // controller's slide-arm math base; move/up handling passes to it here —
  // the mic tap toggle this once shared dictation with is retired.
  onHoldTalk: (cb: (origin: { x: number; y: number; pointerId: number }) => void) => void
  // setHoldHintKeyboard swaps the hold hint to the keyboard dictation
  // wording (the desktop bridge exists): placeholder + the
  // data-i18n-placeholder key both move so a language switch retranlates
  // through the swapped key, not the original.
  setHoldHintKeyboard: (on: boolean) => void
  // Pointer id of the press physically down on the wrap (null = none): the
  // async stt start (chat.ts) must not mount the hold overlay for a finger
  // that already lifted during the start latency, and must not mount it for
  // a DIFFERENT finger — Chrome assigns fresh ids per contact, so a stale
  // boolean passes for finger2 while the overlay is bound to finger1 (a
  // stranded overlay no live pointer can settle).
  holdPointerDownId(): number | null
}

export function createInputBar(initial: {
  connected: boolean
}): InputBarHandles {
  let connected = initial.connected
  let streaming = false
  let uploading = false
  let attachments: AttachmentRef[] = []
  let attachmentsChangeCb: (() => void) | null = null
  let retryCb: ((ref: AttachmentRef) => Promise<boolean>) | null = null
  let queuedMsgs: QueuedMsg[] = []
  let sendCb: ((text: string) => void) | null = null
  let stopCb: (() => void) | null = null
  let cancelCb: (() => void) | null = null
  let historyUpCb: ((current: string) => string | null) | null = null
  let historyDownCb: (() => string | null) | null = null
  let historyResetCb: (() => void) | null = null
  let nextPasteID = 1
  let holdTalkCb: ((origin: { x: number; y: number; pointerId: number }) => void) | null = null
  let holdArmed = false
  let holdPointerDownId: number | null = null
  // Availability and the desktop keyboard mode both drive the hold hint;
  // availability outranks the wording: stt-off means NO text (the user ruled
  // out fallback copy and new i18n keys), so the key drops too or a
  // retranslate pass would resurrect the hint.
  let sttAvailable = true
  let holdHintKeyboard = false
  // STT span markers: pendingStart anchors this utterance's span; appended
  // is the span content as last rendered by STT (delta appends + partial
  // replaces). commit compares against appended — user edits diverge and
  // suppress the final replace.
  let pendingStart = -1
  let appended = ''
  // Value assignment leaves the caret wherever the browser parks it —
  // dictation must read like typing, so the caret rides the end.
  const caretToEnd = () => {
    const end = textarea.value.length
    textarea.setSelectionRange(end, end)
  }

  const histItemClass =
    'w-full px-3 py-2 rounded-lg text-left text-[13px] text-t2 cursor-pointer leading-[1.4] truncate'

  const root = createElement('div', 'sticky bottom-0 z-10 px-5 pb-3 pt-1')

  const bubbles = createElement('div', 'sticky bottom-16 z-10 px-5')

  const form = createElement('form')
  const card = createElement('div', 'card-bg rounded-xl border border-hairline glow-blue vh-host-card')
  const chipRow = createElement('div', 'flex flex-wrap gap-2 px-4 pt-2 empty:hidden')
  const row = createElement('div', 'flex items-end gap-2 px-4 py-2.5')

  // Three specialized inputs surfaced through the attach popup. cameraInput
  // uses setAttribute for `capture` because the IDL property is non-standard
  // and not in TS's lib.dom.d.ts.
  // makeFileInput factory: shared change handler resets value='' after
  // dispatching so the same file can be re-picked.
  const makeFileInput = (accept: string, opts: { capture?: string; multiple?: boolean } = {}) => {
    const input = createNode('input', {
      props: { type: 'file', accept },
      attrs: opts.capture ? { capture: opts.capture } : undefined,
      style: { display: 'none' },
    })
    if (opts.multiple) input.multiple = true
    input.addEventListener('change', () => {
      for (const f of Array.from(input.files ?? [])) addAttachment(f)
      input.value = ''
    })
    return input
  }

  const cameraInput = makeFileInput('image/*', { capture: 'environment' })
  const imageInput = makeFileInput('image/*', { multiple: true })
  // Extension-only accept: works on desktop browsers; Android WebView ignores
  // extensions and MIME types alike for the doc set, so it falls back to
  // "any file" — acceptable since we still validate on the backend.
  const docInput = makeFileInput(
    '.pdf,.doc,.docx,.ppt,.pptx,.xls,.xlsx,.epub,.csv,.zip,.ipynb,.txt,.md,.json,.xml,.html',
    { multiple: true },
  )

  // Textarea wrap.
  // self-center: the wrap takes its content height and centers on the
  // buttons' line — items-end pins the buttons bottom, and a stretched wrap
  // put the single-line placeholder visually off the button midline.
  const taWrap = createElement('div', 'flex-1 flex self-center justify-center min-h-[20px] cursor-text')
  const textarea = createNode('textarea', {
    className:
      'bg-transparent text-[15px] text-t1 placeholder-t3 resize-none outline-none text-center disabled:opacity-40 w-fit max-w-full max-h-[120px] overflow-hidden',
    props: { rows: 1, disabled: !connected },
    style: { wordBreak: 'break-all' },
  })
  // fieldSizing is non-standard TS lib type; cast via setProperty.
  ;(textarea.style as unknown as Record<string, string>).fieldSizing = 'content'
  // One funnel for the hint: setSttAvailable and setHoldHintKeyboard both
  // write through it so re-enabling STT restores whichever wording the
  // keyboard mode last picked.
  const applyPlaceholder = (): void => {
    if (!sttAvailable) {
      textarea.placeholder = ''
      textarea.removeAttribute('data-i18n-placeholder')
      return
    }
    const key = holdHintKeyboard ? 'sttHoldHintKeyboard' : 'sttHoldHint'
    textarea.placeholder = t(key)
    textarea.setAttribute('data-i18n-placeholder', key)
  }
  applyPlaceholder()
  taWrap.appendChild(textarea)
  taWrap.addEventListener('click', () => textarea.focus())
  // Hold-to-talk binding (voice-hold demo): press the input wrap ≥300ms
  // without a >12px drift and the hold controller takes over from the origin
  // point. Touch preventDefault kills the synthetic mouse chain (and long
  // text selection on the wrap — accepted demo trade); the quick-release
  // focus below restores plain tap-to-focus for touch, while mouse taps keep
  // the click listener. Primary button only: a right-press parked >300ms
  // (macOS contextmenu delay) must not enter hold — same ruling as the mic.
  let holdTalkTimer: ReturnType<typeof setTimeout> | null = null
  const holdTalkCancel = (): void => {
    if (holdTalkTimer !== null) {
      clearTimeout(holdTalkTimer)
      holdTalkTimer = null
    }
  }
  // Scroll-takeover guard: the touchmove blocker must attach AT TOUCH
  // START — touch-action is snapshotted from the touched chain then, so a
  // class flipped at arm time cannot affect the ongoing touch. Tap has no
  // touchmove, so native tap-to-position-caret passes untouched.
  const blockTouchScroll = (e: TouchEvent): void => {
    // Armed-gate: pre-arm touches keep full native behavior (tap caret,
    // drag-select, scroll) — the blocker only serves the hold slide.
    if (!holdArmed) return
    e.preventDefault()
  }
  const disarmHoldHost = (): void => {
    holdArmed = false
    taWrap.classList.remove('vh-holding')
    taWrap.removeEventListener('touchmove', blockTouchScroll)
  }
  // IME gate signal: viewport height vs the tallest height seen at this
  // width. Android keeps the textarea focused after the IME closes, so focus
  // cannot be the signal; height shrink >100px is. Width change (rotation/
  // split-screen) resets the baseline; keyboard open/close only changes
  // height, so max() rides it out. (A page mounted with the keyboard already
  // up captures the shrunk height once — the first close rebases it.)
  let imeLastW = window.innerWidth
  let imeRestH = window.visualViewport?.height ?? window.innerHeight
  const imeRebase = (): void => {
    const h = window.visualViewport?.height ?? window.innerHeight
    const w = window.innerWidth
    if (w !== imeLastW) {
      imeLastW = w
      imeRestH = h
    } else {
      imeRestH = Math.max(imeRestH, h)
    }
  }
  window.visualViewport?.addEventListener('resize', imeRebase)
  window.addEventListener('resize', imeRebase)
  const keyboardUp = (): boolean =>
    (window.visualViewport?.height ?? window.innerHeight) < imeRestH - 100
  taWrap.addEventListener('pointerdown', (e) => {
    if (e.button !== 0) return
    // Armed-hold already live: a second finger's press must not reset the
    // timer or rebind the listeners (its onUp would disarm finger #1's
    // slide mid-gesture).
    if (holdArmed) return
    // Config gate, same rule as the IME gate below: an stt-off press mounts
    // nothing, so it must not stamp holdPointerDownId (the chat-side
    // liveness gate reads it) nor start the arm timer.
    if (!sttAvailable) return
    if (e.pointerType === 'touch' && keyboardUp()) return
    const origin = { x: e.clientX, y: e.clientY, pointerId: e.pointerId }
    // Stamped after the IME gate: a gated press mounts nothing, so its id
    // must not satisfy the chat-side gate either.
    holdPointerDownId = e.pointerId
    holdTalkCancel()
    taWrap.addEventListener('touchmove', blockTouchScroll, { passive: false })
    taWrap.classList.add('vh-holding')
    holdTalkTimer = setTimeout(() => {
      holdTalkTimer = null
      holdArmed = true
      holdTalkCb?.(origin)
    }, 300)
    const onMove = (ev: PointerEvent): void => {
      // Pre-arm drift only: once armed, movement IS the slide gesture and
      // belongs to voice_hold — disarming here tears the hold down mid-slide
      // (the browser retakes the pointer the moment the guard drops).
      if (holdTalkTimer === null) return
      if (Math.abs(ev.clientX - origin.x) > 12 || Math.abs(ev.clientY - origin.y) > 12) {
        holdTalkCancel()
        disarmHoldHost()
        window.removeEventListener('pointermove', onMove)
      }
    }
    window.addEventListener('pointermove', onMove)
    // Pointer-id filtered: window-level up/cancel fires for ANY finger —
    // a second finger's release must not tear down the first hold's host
    // guards mid-slide (the R4 pointerdown gate alone left this side open).
    const onInterrupt = (ev: PointerEvent): void => {
      if (ev.pointerId === origin.pointerId) onUp()
    }
    const onUp = (ev?: PointerEvent): void => {
      if (ev && ev.pointerId !== origin.pointerId) return
      holdPointerDownId = null
      holdTalkCancel()
      disarmHoldHost()
      window.removeEventListener('pointermove', onMove)
      window.removeEventListener('pointerup', onUp)
      window.removeEventListener('pointercancel', onInterrupt)
    }
    window.addEventListener('pointerup', onUp)
    // System-interrupt cancel must clear the timer too, else hold fires
    // spuriously later (voice_page/pointerup precedent, same as the mic).
    // Named: an anonymous here leaked one listener per press for the
    // session.
    window.addEventListener('pointercancel', onInterrupt)
  })

  // + button — toggles the attach popup panel (camera/image/doc). Initial
  // state: enabled when connected, disabled when not.
  // Caller-side attach-popup-toggle state machine (plusBtn.addEventListener
  // below) drives open/close via attachHost; the factory stays out of the
  // click path (no onClick), so disabled gating and panel coordination stay
  // at the call site exactly as before.
  const plusBtn = createIconButton({
    icon: 'plus',
    label: t('attachFile'),
    labelKey: 'attachFile',
    variant: 'default',
    // sm 28px box + 21px glyph = the mic twin. M19's padding-based hit
    // compensation sat the ＋ 4px below the mic/send boxes in the flex row
    // (user-visible) — one uniform 28px row wins over the bigger target.
    size: 'sm',
    iconSize: 21,
    className: 'flex-shrink-0 disabled:opacity-40 disabled:cursor-not-allowed',
  })
  plusBtn.disabled = !connected

  // Attach popup — three picker entries (camera/image/doc), each an
  // icon-over-label cell opening its own file picker. The visible label uses
  // the same i18n key as the icon's aria-label, anchored via data-i18n so a
  // mid-session locale switch rewrites it (i18n/index.ts rescan).
  const attachPanel = createAnchoredPopup('flex items-center gap-4 px-5 py-3')
  attachPanel.setAttribute('data-attach-panel', '')

  const attachCell = (icon: IconButtonOptions['icon'], labelKey: NonNullable<IconButtonOptions['labelKey']>, onPick: () => void): HTMLElement => {
    const cell = createElement('div', 'flex flex-col items-center gap-1')
    const btn = createIconButton({
      icon,
      label: t(labelKey),
      labelKey,
      variant: 'subtle',
      size: 'lg',
      iconSize: 24,
      // SVG stroke width is in viewBox units: at 24px the default 2 draws
      // ~2px lines vs ~1.67px at the old 20px — the visible bold. Scale it
      // back so the enlarged glyph keeps the same optical weight.
      strokeWidth: 5 / 3,
      className: 'flex-shrink-0',
      onClick: () => {
        if (plusBtn.disabled) return
        closeAttachPanel()
        onPick()
      },
    })
    const text = createNode('span', {
      className: 'text-[10px] text-t2 leading-none select-none',
      text: t(labelKey),
      attrs: { 'data-i18n': labelKey },
    })
    cell.append(btn, text)
    return cell
  }

  const cameraBtn = attachCell('camera', 'camera', () => cameraInput.click())

  const imageBtn = attachCell('image', 'image', () => imageInput.click())

  const docBtn = attachCell('file', 'file', () => docInput.click())

  attachPanel.appendChild(cameraBtn)
  attachPanel.appendChild(imageBtn)
  attachPanel.appendChild(docBtn)

  // Built once at construct time so the open/close handlers can reference
  // its textarea in their closures. Lazily appended to body on first open
  // (avoids the chipRow's empty:hidden rule). No Save/Cancel buttons —
  // edits are auto-saved to editingRef on every input event; close popup
  // by clicking outside or pressing Esc.
  let editPopupOpen = false
  let editingRef: Extract<AttachmentRef, { kind: 'paste' }> | null = null
  const editPopup = createPopupPanel({ bottom: true, className: 'p-0 w-[90vw] max-w-sm overflow-hidden' })
  // editPopup comes from createPopupPanel (no attrs channel on that helper);
  // setAttribute keeps data-* routing consistent with the pasteChip element
  // built via createNode({ attrs: { 'data-paste-chip': '' } }).
  editPopup.setAttribute('data-edit-popup', '')
  const editTextarea = createNode('textarea', {
    className: 'w-full bg-transparent text-t1 text-[13px] resize-none outline-none p-3 font-mono',
    props: { rows: 8 },
  })
  editPopup.appendChild(editTextarea)

  const attachHost = createPopupHost({
    trigger: plusBtn,
    panel: attachPanel,
    onOpen: () => positionAnchoredPopup(attachPanel, card),
  })
  const openAttachPanel = () => attachHost.open()
  const closeAttachPanel = () => attachHost.close()

  plusBtn.addEventListener('click', () => {
    if (plusBtn.disabled) return
    if (attachHost.isOpen()) closeAttachPanel()
    else openAttachPanel()
  })

  // Send/Stop button — toggles between send and stop based on streaming state.
  // Caller-side STOP/send/history-picker state machine (sendBtn.addEventListener
  // below) drives behavior; factory supplies the initial Send icon and stays
  // out of the click path. Runtime icon swap (replaceChildren(renderSendIcon())
  // / innerHTML = stopIcon) replaces the factory-installed svg directly.
  const sendBtn = createIconButton({
    icon: 'send',
    label: t('send'),
    labelKey: 'send',
    variant: 'default',
    // sm = fixed w-7 h-7 (28px box): the STOP square needs a stable box to
    // center its text in, and M19's p-2.5/-m-2.5 hit-area compensation is
    // wrong here — the square paints bg-blue/12, which balloons with the
    // padding (user-visible 28→44px). Fixed box wins; hit area yields.
    size: 'sm',
    iconSize: 24,
    className: 'flex-shrink-0 disabled:opacity-30',
  })
  const renderSendIcon = (): SVGElement => renderIcon('send', { className: 'h-6 w-6' })
  let pressTimer: ReturnType<typeof setTimeout> | null = null
  let swallowClick = false
  sendBtn.addEventListener('pointerdown', () => {
    // A stale swallow from a leaked long-press (finger slid off before the
    // release could consume it) must not eat the next tap.
    swallowClick = false
    pressTimer = setTimeout(() => {
      swallowClick = true
      openStrip()
    }, 500)
  })
  const cancelPress = () => {
    if (pressTimer) clearTimeout(pressTimer)
    pressTimer = null
  }
  sendBtn.addEventListener('pointerup', cancelPress)
  sendBtn.addEventListener('pointerleave', cancelPress)
  sendBtn.addEventListener('pointercancel', cancelPress)
  sendBtn.addEventListener('click', (ev) => {
    if (swallowClick) {
      swallowClick = false
      ev.stopPropagation()
      ev.preventDefault()
    }
  }, true)
  // Built at call time (not a construct-time const) so a mid-session locale
  // switch lands with the next state flip.
  const stopIcon = () =>
    `<span class="text-[10px] mono font-bold tracking-wide">${t('stop')}</span>`

  // Thinking-effort pill. Local state exists only for immediate visual
  // feedback on click; authority lives server-side and arrives via
  // setThinking, which is also the only path that should restyle to the
  // non-default color.
  const EFFORTS = ['auto', 'none', 'low', 'medium', 'high', 'max'] as const
  let thinking = 'auto'
  let thinkingCb: ((effort: string) => void) | null = null
  // Effort selector: the send arrow doubles as the control (long-press to
  // summon) and its state caption lives right under it — control and state
  // stay paired, and the input row itself is never touched.
  const effortCaption = createElement('button',
    'text-[10px] leading-none text-t3/60 hover:text-t3 cursor-pointer select-none')
  effortCaption.textContent = thinking
  // Absolute badge in the row's py-2.5 dead band under the arrow: layout
  // never changes; all six effort words are descender-free so 10px fits the
  // band without clipping. invisible (not hidden) keeps the click target.
  const syncCaption = () => {
    if (thinking === 'auto') {
      effortCaption.classList.add('invisible')
    } else {
      effortCaption.classList.remove('invisible')
      effortCaption.textContent = thinking
    }
  }
  effortCaption.classList.add('invisible')
  effortCaption.addEventListener('click', () => openStrip())
  const sendAnchor = createElement('div', 'relative flex-shrink-0')
  sendAnchor.appendChild(sendBtn)
  sendAnchor.appendChild(effortCaption)
  effortCaption.classList.add('absolute', 'left-1/2', '-translate-x-1/2', 'top-full', '-mt-0.5')

  const effortRow = createElement('div', 'hidden flex items-center justify-end gap-1 px-4 pt-2')
  effortRow.dataset.effortStrip = ''
  const renderStrip = () => {
    effortRow.innerHTML = ''
    for (const e of EFFORTS) {
      const b = createElement('button', cx(
        'text-[13px] px-1 rounded cursor-pointer transition-colors hover:bg-ink3/50',
        e === thinking ? 'text-t2 underline underline-offset-4 decoration-t2/60' : 'text-t3',
      ))
      b.textContent = e
      b.addEventListener('click', () => {
        thinking = e
        syncCaption()
        closeStrip()
        thinkingCb?.(e)
      })
      effortRow.appendChild(b)
    }
  }
  const openStrip = () => {
    renderStrip()
    effortRow.classList.remove('hidden')
    effortRow.querySelector('button')?.focus()
  }
  const closeStrip = () => effortRow.classList.add('hidden')
  // Focus leaving the strip (no re-focus within it) collapses without
  // choosing — a plain blur would eat the first textarea click.
  effortRow.addEventListener('focusout', (ev) => {
    if (!effortRow.contains(ev.relatedTarget as Node)) closeStrip()
  })

  row.appendChild(plusBtn)
  row.appendChild(taWrap)
  row.appendChild(sendAnchor)
  card.appendChild(effortRow)
  card.appendChild(chipRow)
  card.appendChild(row)
  form.appendChild(card)
  root.appendChild(form)
  root.appendChild(cameraInput)
  root.appendChild(imageInput)
  root.appendChild(docInput)

  // History picker panel — shown when user taps send on empty input.
  let historyPickerCb: (() => string[]) | null = null
  const histPanel = createPopupPanel({ bottom: true, className: 'flex flex-col h-[300px]' })

  const histSearchWrap = createElement('div', 'flex items-center gap-2 mx-3 my-2 px-3 py-2 rounded-lg bg-ink3/40 shrink-0')
  histSearchWrap.appendChild(renderIcon('search', { size: 14, className: 'text-t3 shrink-0' }))
  // Built once inside createInputBar, so the placeholder needs the
  // attribute anchor to follow language switches.
  const histSearch = createNode('textarea', {
    className:
      'flex-1 bg-transparent text-[13px] text-t1 placeholder-t3 outline-none resize-none',
    props: { rows: 1, spellcheck: false },
    attrs: { autocapitalize: 'off', autocorrect: 'off' },
    style: { fontFamily: 'inherit' },
  })
  histSearchWrap.appendChild(histSearch)
  histSearch.placeholder = t('histSearch')
  histSearch.setAttribute('data-i18n-placeholder', 'histSearch')
  histPanel.appendChild(histSearchWrap)

  const histList = createElement('div', 'flex-1 overflow-y-auto p-1 min-h-0')
  histPanel.appendChild(histList)

  // onClose clears the search box so a subsequent open starts fresh; onOpen
  // re-renders the list from the current historyPickerCb snapshot. The
  // openHistPanel wrapper still does the empty-items early return so an empty
  // history doesn't arm the outside-click listener.
  const histHost = createPopupHost({
    trigger: sendBtn,
    panel: histPanel,
    onOpen: () => {
      histSearch.value = ''
      renderHistList(historyPickerCb?.() ?? [])
    },
    onClose: () => { histSearch.value = '' },
  })
  const closeHistPanel = () => histHost.close()

  const renderHistList = (items: string[]) => {
    histList.innerHTML = ''
    const query = histSearch.value.trim().toLowerCase()
    const filtered = query
      ? items.filter((s) => s.toLowerCase().includes(query))
      : items
    if (filtered.length === 0) {
      const empty = createElement('div', 'px-3 py-4 text-center text-[13px] text-t3')
      empty.textContent = 'No history'
      histList.appendChild(empty)
      return
    }
    for (const item of filtered) {
      const el = createNode('div', {
        className: histItemClass,
        attrs: { role: 'button' },
        props: { tabIndex: 0 },
        text: item,
      })
      el.addEventListener('click', () => {
        textarea.value = item
        textarea.focus()
        textarea.setSelectionRange(item.length, item.length)
        recomputeCanSend()
        closeHistPanel()
      })
      histList.appendChild(el)
    }
  }

  const openHistPanel = () => {
    const items = historyPickerCb?.() ?? []
    if (items.length === 0) return
    histHost.open()
  }

  histSearch.addEventListener('input', () => {
    const items = historyPickerCb?.() ?? []
    renderHistList(items)
  })

  sendBtn.addEventListener('click', (e) => {
    if (streaming && textarea.value.trim() === '' && attachments.length === 0) {
      e.preventDefault()
      stopCb?.()
      return
    }
    const hasInput = textarea.value.trim() !== '' || attachments.length > 0
    if (!hasInput) {
      e.preventDefault()
      if (histHost.isOpen()) {
        closeHistPanel()
      } else {
        openHistPanel()
      }
    } else {
      onSubmit(e)
    }
  })

  // addAttachment pushes a new AttachmentRef into the chip strip. Image files
  // produce a blob URL for the thumbnail preview; documents only carry metadata.
  const addAttachment = (file: File) => {
    if (file.type.startsWith('image/')) {
      const ref: AttachmentRef = {
        kind: 'image',
        file,
        previewURL: URL.createObjectURL(file),
        mime: file.type,
      }
      attachments.push(ref)
    } else {
      const ref: AttachmentRef = { kind: 'document', file }
      attachments.push(ref)
    }
    renderChips()
    attachmentsChangeCb?.()
    recomputeCanSend()
  }

  // addPasteAttachment captures large/multi-line pastes as a chip instead of
  // inserting them into the textarea. Threshold check happens in the paste
  // listener. seq is stable: removing paste #1 does NOT renumber paste #2.
  const addPasteAttachment = (text: string) => {
    const lineCount = countNewlines(text)
    const ref: AttachmentRef = { kind: 'paste', text, lineCount, seq: nextPasteID }
    nextPasteID++
    attachments.push(ref)
    renderChips()
    attachmentsChangeCb?.()
    recomputeCanSend()
  }

  // addClipboardFiles feeds pasted/dropped Files through addAttachment,
  // applying the naming rule: real filenames are kept, missing or
  // engine-synthesized (image.png) names get pasted-HHMMSS.ext, and names
  // colliding within one batch get -2/-3 suffixes before the extension.
  const addClipboardFiles = (files: File[]) => {
    const now = new Date()
    const stamp = [now.getHours(), now.getMinutes(), now.getSeconds()]
      .map((n) => String(n).padStart(2, '0')).join('')
    const used = new Set<string>()
    for (const f of files) {
      let name = f.name
      if (!name || SYNTHESIZED_NAME.test(name)) {
        name = `pasted-${stamp}.${PASTED_EXT[f.type] ?? 'bin'}`
      }
      if (used.has(name)) {
        const dot = name.lastIndexOf('.')
        const base = dot > 0 ? name.slice(0, dot) : name
        const ext = dot > 0 ? name.slice(dot) : ''
        let n = 2
        while (used.has(`${base}-${n}${ext}`)) n++
        name = `${base}-${n}${ext}`
      }
      used.add(name)
      addAttachment(
        name === f.name
          ? f
          : new File([f], name, { type: f.type, lastModified: f.lastModified }),
      )
    }
  }

  // Desktop clipboard file paste. items is the canonical route (kind is
  // visible before materializing the File); files is the fallback for
  // engines that only populate it. Text-only pastes return before
  // preventDefault so the browser default insertion — and the beforeinput
  // threshold logic above — stay authoritative. preventDefault after files
  // were consumed also suppresses the file path text that file-manager
  // copies often carry alongside the file items.
  const handleFilePaste = (e: ClipboardEvent) => {
    const dt = e.clipboardData
    if (!dt) return
    const files: File[] = []
    if (dt.items && dt.items.length > 0) {
      for (const item of Array.from(dt.items)) {
        if (item.kind !== 'file') continue
        // getAsFile must run synchronously: the item list is neutered
        // once the listener returns.
        const f = item.getAsFile()
        if (f) files.push(f)
      }
    } else if (dt.files && dt.files.length > 0) {
      files.push(...Array.from(dt.files))
    }
    if (files.length === 0) return
    e.preventDefault()
    addClipboardFiles(files)
  }

  // removeAttachment splices a ref out of the array and revokes its blob URL
  // (image only). Used by the chip × button.
  const removeAttachment = (ref: AttachmentRef) => {
    const i = attachments.indexOf(ref)
    if (i < 0) return
    if (ref.kind === 'image') {
      URL.revokeObjectURL(ref.previewURL)
    }
    attachments.splice(i, 1)
    if (!attachments.some(r => r.kind === 'paste')) nextPasteID = 1
    renderChips()
    attachmentsChangeCb?.()
    recomputeCanSend()
  }

  // renderChips rebuilds the chip strip DOM from the attachments array.
  // Each chip is a thumbnail (image) or a [filename] label (document) with a
  // × button top-right. Failed uploads get a red border and a retry button
  // next to × — the retry button re-fires uploadOne for that ref via
  // onRetryAttachment; on success the failed flag is cleared and the chip
  // returns to its normal appearance.
  const renderChips = () => {
    chipRow.replaceChildren()
    for (const ref of attachments) {
      const wrap = createElement('div', 'relative')
      if (ref.kind === 'image') {
        const img = createElement('img', 'w-12 h-12 object-cover rounded-lg')
        img.src = ref.previewURL
        img.alt = ref.file.name
        if (ref.failed) {
          img.classList.add('border-2', 'border-danger')
        }
        wrap.appendChild(img)
      } else if (ref.kind === 'document') {
        const span = createElement('span', 'font-mono text-[12px] bg-ink2 text-t2 rounded-md px-2 py-1')
        span.textContent = `[${ref.file.name} ${formatArtifactSize(ref.file.size)}]`
        if (ref.failed) {
          span.classList.add('border-2', 'border-danger')
        }
        wrap.appendChild(span)
      } else {
        // Paste chip: clipboard icon + #N [+L lines] label + ~20-char
        // preview. data-paste-chip marker is read by the edit popup's
        // outside-click handler to keep the popup open when switching chips.
        const click = createNode('div', {
          className: 'flex items-center gap-1.5 bg-ink2 text-t2 rounded-md pl-2 pr-3 py-1 cursor-pointer hover:bg-ink2/80',
          attrs: { 'data-paste-chip': '', role: 'button' },
          props: { tabIndex: 0 },
        })
        // 'clipboard' is not in IconName; kept inline as a multi-string concat.
        click.innerHTML =
          '<svg class="h-3 w-3 shrink-0 text-blue" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">' +
          '<rect x="8" y="2" width="8" height="4" rx="1"/>' +
          '<path d="M16 4h2a2 2 0 0 1 2 2v14a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2h2"/>' +
          '</svg>'
        const labelSpan = createElement('span', 'font-mono text-[11px] leading-tight whitespace-nowrap')
        // Display as visual line count (newline count + 1). A single-line
        // 800+ char paste shows "+1 lines"; a 4-line paste shows "+4 lines".
        labelSpan.textContent = `#${ref.seq} +${ref.lineCount + 1} lines`
        const preview = createElement('span', 'text-[10px] text-t3 truncate max-w-[140px] leading-tight')
        preview.textContent = ref.text.slice(0, 20).replace(/\n/g, ' ')
        const stack = createElement('div', 'flex flex-col min-w-0')
        stack.append(labelSpan, preview)
        click.append(stack)
        click.addEventListener('click', () => {
          // Toggle: if popup is already showing this ref, close it.
          if (editPopupOpen && editingRef === ref) {
            closeEditPopup()
            return
          }
          openEditPopup(ref)
        })
        click.addEventListener('keydown', (e: KeyboardEvent) => {
          if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); openEditPopup(ref) }
        })
        wrap.appendChild(click)
      }
      if (ref.failed) {
        // Retry button: circular-arrow icon. Sibling to × so the user can
        // either retry or dismiss. disabled during an in-flight retry to
        // prevent duplicate uploads (retryCb is async).
        // Caller-side disabled-state management (retry.disabled = true/false
        // in the async handler) replaces the factory's onClick — we don't
        // pass onClick because the in-flight guard needs to read/set
        // retry.disabled, which requires the button reference.
        const retry = createIconButton({
          icon: 'refresh',
          label: t('retryUpload'),
          labelKey: 'retryUpload',
          variant: 'solid',
          size: 'xs',
          iconSize: 9,
          strokeWidth: 2.5,
          className: 'absolute -top-1 -left-1 disabled:opacity-40',
        })
        retry.addEventListener('click', async () => {
          if (retry.disabled) return
          retry.disabled = true
          try {
            const ok = retryCb ? await retryCb(ref) : false
            if (ok) {
              ref.failed = false
              renderChips()
              attachmentsChangeCb?.()
              recomputeCanSend()
            }
          } finally {
            retry.disabled = false
          }
        })
        wrap.appendChild(retry)
      }
      const x = createIconButton({
        icon: 'x',
        label: t('removeAttachment'),
        labelKey: 'removeAttachment',
        variant: 'ghost',
        size: 'xs',
        iconSize: 10,
        className: 'absolute -top-1 -right-1 bg-ink2 text-t3 hover:text-red',
        onClick: () => removeAttachment(ref),
      })
      wrap.appendChild(x)
      // Thin blue progress bar at the chip's bottom edge during upload.
      // Hidden once uploadProgress reaches 1 (caller then removes the chip
      // via removeAttachments so the rendered user message takes over).
      if (ref.uploadProgress !== undefined && ref.uploadProgress < 1) {
        const bar = createElement('div', 'absolute bottom-0 left-0 right-0 h-0.5 bg-blue/20 rounded-b-lg overflow-hidden')
        const fill = createElement('div', 'h-full bg-blue transition-[width] duration-120')
        fill.style.width = `${Math.min(Math.max(ref.uploadProgress, 0), 1) * 100}%`
        bar.appendChild(fill)
        wrap.appendChild(bar)
      }
      chipRow.appendChild(wrap)
    }
  }

  // Lazily appends to body on first open so it never appears in the input
  // bar DOM subtree (avoids the chipRow's empty:hidden rule and lets the
  // popup float freely).
  const openEditPopup = (ref: Extract<AttachmentRef, { kind: 'paste' }>) => {
    if (!editPopup.parentElement) document.body.appendChild(editPopup)
    editingRef = ref
    editTextarea.value = ref.text
    editPopup.classList.remove('hidden')
    editPopupOpen = true
    editTextarea.focus()
  }
  const closeEditPopup = () => {
    editPopup.classList.add('hidden')
    editPopupOpen = false
    editingRef = null
  }
  // Auto-save on every input — no Save button. Edits go directly to
  // editingRef.text/lineCount and the chip re-renders to reflect new preview.
  editTextarea.addEventListener('input', () => {
    if (!editingRef) return
    editingRef.text = editTextarea.value
    editingRef.lineCount = countNewlines(editingRef.text)
    renderChips()
    attachmentsChangeCb?.()
  })
  // Esc closes the popup.
  editTextarea.addEventListener('keydown', (e: KeyboardEvent) => {
    if (isImeKeyEvent(e)) return
    if (e.key === 'Escape') closeEditPopup()
  })
  // Outside-click dismiss — but clicks on another paste chip are exempt: the
  // chip's own click handler then calls openEditPopup, repopulating rather
  // than flicker-closing. Order of dispatch: the chip's click is a 'click'
  // event that fires AFTER mousedown, so the chip mousedown would close the
  // popup before its click repopulates. Exempting [data-paste-chip] mousedowns
  // keeps the popup open through the click.
  document.addEventListener('mousedown', (e: MouseEvent) => {
    if (!editPopupOpen) return
    const target = e.target as HTMLElement
    if (editPopup.contains(target)) return
    if (target.closest('[data-paste-chip]')) return
    closeEditPopup()
  })

  const recomputeCanSend = () => {
    const hasText = textarea.value.trim().length > 0
    const hasAttachments = attachments.length > 0
    // Button is enabled whenever connected & not uploading — even with no
    // text, because the user may want to click STOP during streaming or
    // open the history picker. The actual behavior (STOP / picker / send)
    // is decided in the click handler based on state.
    sendBtn.disabled = uploading || !connected
    // The STOP affordance is a rounded square — the shape change itself
    // broadcasts the state swap; every Send rendering (idle or mid-stream
    // with typed text) is round.
    const stopShape = streaming && !hasText && !hasAttachments
    sendBtn.classList.toggle('rounded-full', !stopShape)
    sendBtn.classList.toggle('rounded-lg', stopShape)
    if (!hasText && !hasAttachments && !streaming) {
      sendBtn.classList.add('opacity-50')
    } else {
      sendBtn.classList.remove('opacity-50')
    }
    // During streaming, button shows Stop only when input is empty.
    // Once the user types, it flips to Send so they can append a message
    // without interrupting the current query.
    if (streaming) {
      if (hasText || hasAttachments) {
        sendBtn.replaceChildren(renderSendIcon())
        sendBtn.classList.remove('pulse-blue', 'bg-blue/12')
        sendBtn.setAttribute('aria-label', t('send'))
      } else {
        sendBtn.innerHTML = stopIcon()
        sendBtn.classList.add('pulse-blue', 'bg-blue/12')
        sendBtn.setAttribute('aria-label', t('stop'))
      }
    }
  }

  const onSubmit = (e: Event) => {
    e.preventDefault()
    const text = textarea.value.trim()
    if (!connected) return
    if (!text && attachments.length === 0) return
    sendCb?.(text)
    textarea.value = ''
    recomputeCanSend()
  }
  form.addEventListener('submit', onSubmit)

  textarea.addEventListener('input', () => {
    recomputeCanSend()
    historyResetCb?.()
  })

  // Paste compression: large or multi-line pastes become a paste chip
  // rather than inserted into the textarea. Threshold matches the TUI
  // (pkg/tui/app.go:1742): >800 chars OR >2 newlines. Small pastes fall
  // through to the browser default (insert-text) action.
  //
  // Uses beforeinput + inputType === 'insertFromPaste' instead of the
  // 'paste' event: Android WebView's IME paste (especially Samsung Keyboard
  // clipboard history) often bypasses the paste event entirely. beforeinput
  // is the spec-compliant way to intercept text insertion and works across
  // desktop Chrome, Firefox, Safari, and Android WebView.
  textarea.addEventListener('beforeinput', (e: InputEvent) => {
    // Android IME (Sogou/Baidu etc.) sometimes dispatches insertText
    // instead of insertFromPaste for clipboard operations. Accept both —
    // the threshold check (>800 chars or >2 newlines) filters out normal
    // typing, which never produces that much text in a single event.
    if (e.inputType !== 'insertFromPaste' && e.inputType !== 'insertText') return
    const text = e.dataTransfer?.getData('text/plain') ?? e.data ?? ''
    if (!text) return
    const lineCount = countNewlines(text)
    if (text.length > 800 || lineCount > 2) {
      e.preventDefault()
      addPasteAttachment(text)
    }
  })

  textarea.addEventListener('paste', handleFilePaste)

  // Drag-and-drop onto the composer card. dragover MUST be prevented for
  // the browser to allow drop; dragenter/dragleave fire on every child
  // boundary so a depth counter, not a boolean, tracks "still over the
  // card". ring-2/ring-blue compose with the card's existing border
  // utilities without a new CSS rule.
  let dragDepth = 0
  const clearDropHighlight = () => {
    dragDepth = 0
    card.classList.remove('ring-2', 'ring-blue')
  }
  card.addEventListener('dragenter', (e) => {
    e.preventDefault()
    dragDepth++
    card.classList.add('ring-2', 'ring-blue')
  })
  card.addEventListener('dragover', (e) => e.preventDefault())
  card.addEventListener('dragleave', () => {
    dragDepth = Math.max(0, dragDepth - 1)
    if (dragDepth === 0) card.classList.remove('ring-2', 'ring-blue')
  })
  card.addEventListener('drop', (e) => {
    const files = Array.from(e.dataTransfer?.files ?? [])
    if (files.length > 0) {
      // preventDefault only for file drops: unconditional would also
      // swallow the browser-default text-drag insertion
      e.preventDefault()
      addClipboardFiles(files)
    }
    clearDropHighlight()
  })

  textarea.addEventListener('keydown', (e: KeyboardEvent) => {
    if (isImeKeyEvent(e)) return
    // Mobile: Enter inserts newline (browser default). Send via button only.
    // Desktop: Enter sends, Shift+Enter for newline.
    // (pointer: coarse) detects true touch devices; maxTouchPoints misreports
    // on Windows laptops with precision touchpads.
    const isTouch = window.matchMedia('(pointer: coarse)').matches
    if (isTouch) return
    // Enter — send (Shift+Enter for newline, handled by browser default)
    if (e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault()
      onSubmit(new Event('submit'))
      return
    }

    // Esc — stop streaming / cancel queued messages
    if (e.key === 'Escape') {
      if (streaming) {
        e.preventDefault()
        stopCb?.()
      }
      return
    }

    // Up: streaming → cancel queued (existing behavior); idle → history
    if (e.key === 'ArrowUp') {
      if (streaming && queuedMsgs.length > 0) {
        e.preventDefault()
        cancelCb?.()
        return
      }
      const atFirstLine =
        textarea.selectionStart === 0 ||
        textarea.value.lastIndexOf('\n', textarea.selectionStart - 1) === -1
      if (atFirstLine) {
        e.preventDefault()
        const newText = historyUpCb?.(textarea.value) ?? null
        if (newText !== null) {
          textarea.value = newText
          textarea.setSelectionRange(0, 0)
          recomputeCanSend()
        }
      }
      return
    }
    if (e.key === 'ArrowDown') {
      const atLastLine =
        textarea.selectionStart >= textarea.value.length ||
        textarea.value.indexOf('\n', textarea.selectionStart) === -1
      if (atLastLine) {
        e.preventDefault()
        const newText = historyDownCb?.() ?? null
        if (newText !== null) {
          textarea.value = newText
          const len = newText.length
          textarea.setSelectionRange(len, len)
          recomputeCanSend()
        }
      }
      return
    }

    const mod = e.metaKey || e.ctrlKey
    if (!mod) return

    // Browser defaults kept: Ctrl+A (select all), Ctrl+C/X/V (clipboard),
    // Ctrl+Z/Y (undo/redo), Ctrl+W (close tab), Ctrl+K (address bar),
    // Ctrl+U (view source), Ctrl+F (page search), Alt+←/→ (browser nav).
    // No custom shortcuts — textarea already provides all needed editing.
  })

  // renderedBubbleKeys tracks which queue bubbles already played their enter
  // animation. renderBubbles rebuilds the strip wholesale (replaceChildren);
  // without this, every setQueuedMsgs — including the uuid stamp that
  // follows each enqueue — replays modal-enter on ALL bubbles, which reads
  // as a full-strip flash right after queuing an attachment message.
  // Keyed by position+content, NOT uuid: the stamp mutates uuid in place
  // and must not re-trigger the animation.
  const renderedBubbleKeys = new Set<string>()
  const bubbleKey = (m: QueuedMsg, i: number) => `${i} | ${m.text} | ${(m.attachments ?? []).map((a) => a.name ?? a.mime).join(' ')}`

  const renderBubbles = () => {
    bubbles.replaceChildren()
    if (!streaming) {
      renderedBubbleKeys.clear()
      return
    }
    queuedMsgs.forEach((m, i) => {
      const key = bubbleKey(m, i)
      const isNew = !renderedBubbleKeys.has(key)
      renderedBubbleKeys.add(key)
      const bub = createElement(
        'div',
        isNew
          ? 'queued-bubble mb-2 mx-auto bg-ink2/75 backdrop-blur-[20px] backdrop-saturate-[1.5] border border-hairline rounded-xl px-4 py-2 flex items-center gap-2 w-fit modal-enter cursor-pointer'
          : 'queued-bubble mb-2 mx-auto bg-ink2/75 backdrop-blur-[20px] backdrop-saturate-[1.5] border border-hairline rounded-xl px-4 py-2 flex items-center gap-2 w-fit cursor-pointer',
      )
      bub.replaceChildren()
      const label = createElement('span', 'text-[10px] text-t2 font-light italic truncate max-w-[240px]')
      label.textContent = m.text
      bub.appendChild(label)
      for (const a of m.attachments ?? []) {
        // Same chip classes as user-message document attachments
        // (renderUserMessage in chat.ts) so a queued bubble reads the same
        // as the committed message it becomes.
        const chip = createNode('span', {
          className: 'font-mono text-[12px] bg-ink2 text-t2 rounded-md px-2 py-1 mr-1',
          text: `[${a.name || a.mime}]`,
        })
        bub.appendChild(chip)
      }
      if (i === 0 && queuedMsgs.length > 1) {
        const more = createElement('span', 'text-[10px] text-t3 mono ml-1')
        more.textContent = `+${queuedMsgs.length - 1} more`
        bub.appendChild(more)
      }
      const cancelLabel = createElement('span', 'text-[10px] text-t3 mono ml-1')
      cancelLabel.textContent =
        queuedMsgs.length > 1 ? 'Tap to CANCEL all' : 'Tap to CANCEL'
      bub.appendChild(cancelLabel)
      bub.addEventListener('click', () => cancelCb?.())
      bubbles.appendChild(bub)
    })
  }

  recomputeCanSend()

  return {
    root,
    bubbles,
    textarea,
    setStreaming: (s: boolean) => {
      streaming = s
      if (s) {
        // Respect current input state: empty → Stop, non-empty → Send
        // (recomputeCanSend handles the icon/aria-label/shape flip).
        recomputeCanSend()
      } else {
        sendBtn.replaceChildren(renderSendIcon())
        sendBtn.classList.remove('pulse-blue', 'bg-blue/12')
        sendBtn.setAttribute('aria-label', t('send'))
        queuedMsgs = []
        // Re-evaluate opacity-50: query end with empty input should dim.
        recomputeCanSend()
      }
      renderBubbles()
    },
    // setUploading disables the textarea, + button, AND send button for the
    // duration of an upload. It does NOT toggle the STOP icon — STOP aborts
    // the engine, and we are uploading, not streaming. Distinct from
    // setStreaming to avoid conflating the two states.
    isUploading: () => uploading,
    setUploading: (u: boolean) => {
      uploading = u
      textarea.disabled = u || !connected
      plusBtn.disabled = u || !connected
      if (u && attachHost.isOpen()) closeAttachPanel()
      recomputeCanSend()
    },
    setQueuedMsgs: (q) => {
      queuedMsgs = q
      renderBubbles()
    },
    setInputText: (text: string) => {
      textarea.value = text
      textarea.focus()
      recomputeCanSend()
    },
    appendQueuedText: (text: string) => {
      if (!text) return
      const existing = textarea.value
      textarea.value = existing === '' ? text : text + '\n' + existing
      textarea.focus()
      recomputeCanSend()
    },
    // addRestoredAttachment rebuilds a chip for an attachment that already
    // lives server-side (cancel-queued restore): the ref carries the fresh
    // upload id so a re-send skips the byte upload entirely. The stub File
    // only supplies name/mime for display; the real size rides the ref.
    // previewURL (kept by the queued bubble's blob) restores the local
    // thumbnail without any server round-trip.
    addRestoredAttachment: (meta: {
      id: string
      name?: string
      mime: string
      size?: number
      previewURL?: string
    }) => {
      const kind: AttachmentRef['kind'] = meta.mime.startsWith('image/') ? 'image' : 'document'
      const name = meta.name || (kind === 'image' ? `image.${meta.mime.split('/')[1] || 'png'}` : 'document')
      const ref: AttachmentRef =
        kind === 'image'
          ? { kind: 'image', file: new File([], name, { type: meta.mime }), previewURL: meta.previewURL || '', mime: meta.mime, uploadedID: meta.id, restoredSize: meta.size }
          : { kind: 'document', file: new File([], name, { type: meta.mime }), uploadedID: meta.id, restoredSize: meta.size }
      attachments.push(ref)
      renderChips()
      attachmentsChangeCb?.()
      recomputeCanSend()
    },
    getAttachments: () => attachments,
    markAttachmentFailures: (refs: AttachmentRef[]) => {
      // Mutate the failed flag on each ref and re-render. Refs are compared
      // by reference (they live in the attachments array), so the matching
      // chip gets the red border applied by renderChips.
      for (const ref of refs) {
        ref.failed = true
      }
      renderChips()
    },
    setAttachmentProgress: (ref: AttachmentRef, frac: number) => {
      ref.uploadProgress = frac
      renderChips()
    },
    removeAttachments: (refs: AttachmentRef[]) => {
      // Drop the given refs from the chip strip without revoking blob URLs.
      // Used after a successful send: each ref's previewURL is still
      // referenced by the rendered user-message <img>, so revoking here
      // would blank the image. Failed refs not in the list stay in the
      // strip so the user can hit retry.
      const removeSet = new Set(refs)
      attachments = attachments.filter((r) => !removeSet.has(r))
      if (!attachments.some(r => r.kind === 'paste')) nextPasteID = 1
      renderChips()
      attachmentsChangeCb?.()
      recomputeCanSend()
    },
    clearAttachments: (opts?: { keepSentBlobURLs?: boolean }) => {
      // When keepSentBlobURLs is true (post-send), do NOT revoke blob URLs —
      // they are still referenced by the just-rendered <img> in the user
      // message. The browser GCs them on page unload. Otherwise (× button on
      // a not-yet-sent chip, or session switch) revoke them.
      if (!opts?.keepSentBlobURLs) {
        for (const ref of attachments) {
          if (ref.kind === 'image') {
            URL.revokeObjectURL(ref.previewURL)
          }
        }
      }
      attachments = []
      nextPasteID = 1
      if (editPopupOpen) closeEditPopup()
      renderChips()
      attachmentsChangeCb?.()
      recomputeCanSend()
    },
    onAttachmentsChange: (cb: () => void) => {
      attachmentsChangeCb = cb
    },
    onRetryAttachment: (cb: (ref: AttachmentRef) => Promise<boolean>) => {
      retryCb = cb
    },
    onSend: (cb) => {
      sendCb = cb
    },
    onStop: (cb) => {
      stopCb = cb
    },
    setThinking: (effort) => {
      thinking = effort
      syncCaption()
      closeStrip()
    },
    onThinkingSelect: (cb) => {
      thinkingCb = cb
    },
    onCancelQueued: (cb) => {
      cancelCb = cb
    },
    onHistoryUp: (cb) => {
      historyUpCb = cb
    },
    onHistoryDown: (cb) => {
      historyDownCb = cb
    },
    onHistoryReset: (cb) => {
      historyResetCb = cb
    },
    onHistoryPicker: (cb) => {
      historyPickerCb = cb
    },
    setSttAvailable: (a) => {
      sttAvailable = a
      applyPlaceholder()
    },
    setSttListening: () => {},
    beginSttUtterance: () => {
      pendingStart = textarea.value.length
      appended = ''
    },
    appendSttDelta: (text) => {
      if (pendingStart < 0 || !text) return
      const joined = joinSttText(textarea.value, text)
      appended += joined.slice(textarea.value.length)
      textarea.value = joined
      caretToEnd()
      recomputeCanSend()
    },
    replaceSttSpan: (text) => {
      if (pendingStart < 0) return
      const prefix = textarea.value.slice(0, pendingStart)
      const joined = joinSttText(prefix, text)
      textarea.value = joined
      // partial is STT rendering, not a user edit — the span baseline
      // moves with it or every later commit reads as "edited".
      appended = textarea.value.slice(pendingStart)
      caretToEnd()
      recomputeCanSend()
    },
    commitSttUtterance: (finalText) => {
      if (pendingStart < 0) return
      if (textarea.value.slice(pendingStart) !== appended) return // user edited
      const prefix = textarea.value.slice(0, pendingStart)
      textarea.value = joinSttText(prefix, finalText)
      caretToEnd()
      recomputeCanSend()
    },
    endSttUtterance: () => {
      pendingStart = -1
      appended = ''
    },
    setSttStatus: (msg) => {
      if (msg) console.log(`[stt] ${msg}`)
    },
    onHoldTalk: (cb) => {
      holdTalkCb = cb
    },
    setHoldHintKeyboard: (on) => {
      holdHintKeyboard = on
      applyPlaceholder()
    },
    holdPointerDownId: () => holdPointerDownId,
    setConnected: (c: boolean) => {
      connected = c
      textarea.disabled = !c
      plusBtn.disabled = !c
      if (!c && attachHost.isOpen()) closeAttachPanel()
      recomputeCanSend()
    },
  }
}
