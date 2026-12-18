// Keyboard hold-to-talk. RightAlt (with an empty textarea) starts the hold
// immediately on keydown — no arm delay: RightAlt is a modifier key nobody
// types with, and any delay directly eats the first syllable of the utterance
// (the pointer path keeps its 300ms press because a tap there is a common
// gesture; a right-Alt tap is not). Direction keys during the hold synthesize
// the pointer events voice_hold already listens for; window blur at ANY point
// prevents a stranded overlay (keyup never arrives after an alt-tab).
// RightAlt, not Space: the hold semantics fight typing on the typing key —
// the OS auto-repeat leaks keydowns around any guard window. The module owns
// the DOM-level arm rules (textarea empty/disabled, focus not parked on
// another interactive control); the caller's canArm adds the overlay rules
// (settings page / voice face) that only chat.ts can see.
export interface VoiceKeysOpts {
  textarea: HTMLTextAreaElement
  // Extra arm rules from the caller: the focus rule below cannot see the
  // settings page or the voice face (focus sits on body while they are up).
  canArm(): boolean
  // The shared hold-start entry (chat.ts startHoldSession): same race gate
  // as the pointer path.
  requestHold(
    origin: { x: number; y: number; pointerId: number },
    stillHeld: () => boolean,
  ): void
  // hold.active — direction keys only intercept while a hold is live.
  isHoldGesturing(): boolean
}

// Synthetic pointer id: browsers assign fresh ids per contact, so a fixed
// five-digit id can never collide with a real pointer.
const KB_POINTER_ID = 27492
// Direction offsets: ← voice, ↑ cancel, → edit. hypot(100)/60 = 1.67 ≥ 1 and
// the axis 100 ≥ 35 — one synthesized move fully arms the side (the magnet
// visuals run as usual on the position).
const OFFSETS: Record<string, { dx: number; dy: number }> = {
  ArrowLeft: { dx: -100, dy: 0 },
  ArrowUp: { dx: 0, dy: -100 },
  ArrowRight: { dx: 100, dy: 0 },
}
// e.code of the hold key: physical right Alt (not event.key, which browsers
// localize and which AltGr layouts alias).
const HOLD_CODE = 'AltRight'

// jsdom has no PointerEvent — MouseEvent plus a stamped pointerId (the
// voice_hold.test.ts technique). Dispatch targets document: voice_hold
// listens there (pointermove/pointerup/pointercancel on document), so a
// window or textarea target would be invisible to it.
function dispatchPointer(
  type: 'pointermove' | 'pointerup' | 'pointercancel',
  pt: { x: number; y: number },
): void {
  let ev: Event
  if (typeof PointerEvent === 'function') {
    ev = new PointerEvent(type, {
      bubbles: true,
      cancelable: true,
      clientX: pt.x,
      clientY: pt.y,
      pointerId: KB_POINTER_ID,
    })
  } else {
    const me = new MouseEvent(type, { bubbles: true, cancelable: true, clientX: pt.x, clientY: pt.y })
    Object.defineProperty(me, 'pointerId', { value: KB_POINTER_ID })
    ev = me
  }
  document.dispatchEvent(ev)
}

export function attachVoiceKeys(opts: VoiceKeysOpts): { detach(): void } {
  // idle → hold (requestHold sent on keydown, release pending) → idle
  // (keyup / blur).
  let phase: 'idle' | 'hold' = 'idle'
  let keyHeld = false
  let holdOrigin: { x: number; y: number } | null = null
  let lastPoint: { x: number; y: number } | null = null

  const centerOf = (el: HTMLElement): { x: number; y: number } => {
    // jsdom zero rects: the center of a 0x0 box is still a valid point.
    const r = el.getBoundingClientRect()
    return { x: r.left + r.width / 2, y: r.top + r.height / 2 }
  }

  // isConnected: an unmounted composer (test teardown, page tear-down)
  // must not arm — DOM-bound listeners die with the DOM, and this check
  // gives the window-bound ones the same lifetime. Focus is deliberately
  // NOT checked, and neither is existing text: right Alt is THE dictation
  // key, unconditional — dictating over a draft degrades to join-into-bar
  // on direct send (sendText), never a silent draft loss, and the pointer
  // long-press path never had these gates.
  const keyArms = (): boolean =>
    opts.textarea.isConnected &&
    !opts.textarea.disabled &&
    opts.canArm()

  const onKeyDown = (e: KeyboardEvent): void => {
    if (e.code === HOLD_CODE) {
      // Once the key is ours, EVERY keydown — OS auto-repeat included — is
      // swallowed AND stopped: capture-phase listeners run before the page's
      // own keydown handlers (the ArrowUp history recall on the textarea
      // taught this the hard way), so a preventDefault alone cannot stop
      // them — the propagation must.
      if (phase !== 'idle' || keyHeld) {
        e.preventDefault()
        e.stopPropagation()
        return
      }
      if (e.repeat || e.isComposing) return
      // AltGr IS AltRight with ctrlKey set (German/French/LatAm layouts —
      // and the shipped locales include zh-TW): typing € or [] in an empty
      // textarea must never arm the hold or swallow the character.
      if (e.ctrlKey) return
      if (!keyArms()) return
      // Qualified: the key is ours — preventDefault kills the page scroll,
      // the menu focus, and the button activation in one stroke.
      // Unqualified presses pass through (normal behavior).
      e.preventDefault()
      e.stopPropagation()
      keyHeld = true
      holdOrigin = centerOf(opts.textarea)
      lastPoint = null
      phase = 'hold'
      opts.requestHold({ x: holdOrigin.x, y: holdOrigin.y, pointerId: KB_POINTER_ID }, () => keyHeld)
      return
    }
    if (OFFSETS[e.code] === undefined) return
    // Direction keys intercept only while a hold is live (either path's —
    // during a pointer hold they must still not move the hidden textarea's
    // cursor or trip the ArrowUp history). While gesturing they are OURS
    // alone: capture-phase stopPropagation keeps the history recall and any
    // other keydown consumer from ever seeing them.
    if (!opts.isHoldGesturing()) return
    e.preventDefault()
    e.stopPropagation()
    // Synthesized moves only for OUR hold: a stale holdOrigin is null after
    // every idle transition, and a pointer hold filters the KB_POINTER_ID
    // move out in voice_hold anyway.
    if (holdOrigin === null) return
    const off = OFFSETS[e.code]
    lastPoint = { x: holdOrigin.x + off.dx, y: holdOrigin.y + off.dy }
    dispatchPointer('pointermove', lastPoint)
  }

  const onKeyUp = (e: KeyboardEvent): void => {
    if (e.code !== HOLD_CODE) return
    const wasOurs = phase !== 'idle' || keyHeld
    keyHeld = false
    if (phase === 'hold') {
      // Keyup activates focused buttons (activation lands on keyup):
      // swallow it while the hold settles — stopPropagation keeps custom
      // keyup consumers off it too, same reasoning as the keydown side.
      e.preventDefault()
      e.stopPropagation()
      const pt = lastPoint ?? holdOrigin
      phase = 'idle'
      holdOrigin = null
      lastPoint = null
      if (pt) dispatchPointer('pointerup', pt)
      return
    }
    // A keyup for a key we never took (or blur already reset it).
    if (wasOurs) e.preventDefault()
  }

  const onBlur = (): void => {
    // Alt-tab eats the keyup: an active hold would strand its overlay
    // forever. Cancel it.
    if (phase === 'hold') {
      phase = 'idle'
      keyHeld = false
      const pt = lastPoint ?? holdOrigin
      holdOrigin = null
      lastPoint = null
      if (pt) dispatchPointer('pointercancel', pt)
    }
    keyHeld = false
  }

  // Capture phase: these listeners must see the key BEFORE the page's own
  // keydown handlers (the textarea's ArrowUp history recall ran first in
  // bubble phase and filled the input mid-gesture — preventDefault there
  // was too late). stopPropagation below only works from this side.
  window.addEventListener('keydown', onKeyDown, true)
  window.addEventListener('keyup', onKeyUp, true)
  window.addEventListener('blur', onBlur)
  return {
    detach() {
      window.removeEventListener('keydown', onKeyDown, true)
      window.removeEventListener('keyup', onKeyUp, true)
      window.removeEventListener('blur', onBlur)
    },
  }
}
