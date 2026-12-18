import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { attachVoiceKeys } from './voice_keys'

// Keyboard hold-to-talk unit tests: KeyboardEvents on window, synthesized
// pointer events asserted on document (where voice_hold listens). The
// textarea's rect is mocked non-zero so the origin/offset math is exact.

type Requested = { origin: { x: number; y: number; pointerId: number }; stillHeld: () => boolean }

function pressKey(type: 'keydown' | 'keyup', code: string, opts: { repeat?: boolean; ctrlKey?: boolean } = {}): KeyboardEvent {
  const ev = new KeyboardEvent(type, { code, cancelable: true, bubbles: true, repeat: opts.repeat, ctrlKey: opts.ctrlKey })
  vi.spyOn(ev, 'preventDefault')
  window.dispatchEvent(ev)
  return ev
}

interface CapturedPointer {
  type: string
  x: number
  y: number
  id: number
}

describe('voice keys', () => {
  let ta: HTMLTextAreaElement
  let requested: Requested[]
  let holdActive: boolean
  let pointerEvents: CapturedPointer[]
  // One module instance per attach; afterEach detaches them all so a prior
  // test's window listeners never see the next test's keys.
  let attached: { detach(): void }[]
  const recordPointer = (e: Event): void => {
    const ev = e as MouseEvent & { pointerId?: number }
    pointerEvents.push({ type: e.type, x: ev.clientX, y: ev.clientY, id: ev.pointerId ?? -1 })
  }

  beforeEach(() => {
    vi.useFakeTimers()
    document.body.innerHTML = ''
    ta = document.createElement('textarea')
    ta.getBoundingClientRect = () =>
      ({ left: 100, top: 50, width: 40, height: 20, right: 140, bottom: 70, x: 100, y: 50, toJSON: () => ({}) }) as DOMRect
    document.body.appendChild(ta)
    requested = []
    holdActive = false
    pointerEvents = []
    attached = []
    document.addEventListener('pointermove', recordPointer)
    document.addEventListener('pointerup', recordPointer)
    document.addEventListener('pointercancel', recordPointer)
  })
  afterEach(() => {
    for (const h of attached) h.detach()
    document.removeEventListener('pointermove', recordPointer)
    document.removeEventListener('pointerup', recordPointer)
    document.removeEventListener('pointercancel', recordPointer)
    vi.useRealTimers()
  })

  const attach = (canArm: () => boolean = () => true) => {
    const h = attachVoiceKeys({
      textarea: ta,
      canArm,
      requestHold: (origin, stillHeld) => requested.push({ origin, stillHeld }),
      isHoldGesturing: () => holdActive,
    })
    attached.push(h)
    return h
  }

  // The hold's begin origin (textarea rect center) — every offset asserts
  // against it.
  const ORIGIN = { x: 120, y: 60 }

  it('qualified AltRight keydown fires requestHold immediately at the rect center (no arm delay — it would eat the first syllable)', () => {
    attach()
    const ev = pressKey('keydown', 'AltRight')
    expect(ev.preventDefault).toHaveBeenCalled()
    expect(requested).toHaveLength(1)
    expect(requested[0].origin).toEqual({ x: ORIGIN.x, y: ORIGIN.y, pointerId: 27492 })
    expect(requested[0].stillHeld()).toBe(true)
  })

  it('a repeat AltRight keydown never re-arms', () => {
    attach()
    pressKey('keydown', 'AltRight')
    pressKey('keydown', 'AltRight', { repeat: true })
    expect(requested).toHaveLength(1)
  })

  // AltGr IS AltRight with ctrlKey set on German/French/LatAm layouts:
  // typing € or [] in an empty textarea must never arm the hold nor
  // swallow the modifier.
  it('AltGr (AltRight + ctrlKey) never arms and is never swallowed', () => {
    attach()
    const ev = pressKey('keydown', 'AltRight', { ctrlKey: true })
    expect(ev.preventDefault).not.toHaveBeenCalled()
    expect(requested).toHaveLength(0)
  })

  it('every AltRight keydown after the hold starts is swallowed (preventDefault), repeat or not', () => {
    attach()
    pressKey('keydown', 'AltRight') // holding immediately
    const holdEv = pressKey('keydown', 'AltRight')
    expect(holdEv.preventDefault).toHaveBeenCalled()
    const repeatEv = pressKey('keydown', 'AltRight', { repeat: true })
    expect(repeatEv.preventDefault).toHaveBeenCalled()
    // The swallows must not disturb the live hold: still armed, one request.
    expect(requested).toHaveLength(1)
    expect(requested[0].stillHeld()).toBe(true)
  })

  it('Space no longer arms: plain typing key, no preventDefault, no requestHold', () => {
    attach()
    const ev = pressKey('keydown', 'Space')
    expect(ev.preventDefault).not.toHaveBeenCalled()
    expect(requested).toHaveLength(0)
    // Space keyup is equally untouched.
    const up = pressKey('keyup', 'Space')
    expect(up.preventDefault).not.toHaveBeenCalled()
  })

  // No arm delay means a quick tap IS a hold: it opens and releases right
  // away — the empty-utterance discard on the finish path (auraLive+text
  // gate) is what keeps a tap harmless, not the arm window.
  it('a quick tap opens and releases: one requestHold, one pointerup at the origin', () => {
    attach()
    pressKey('keydown', 'AltRight')
    pressKey('keyup', 'AltRight')
    expect(requested).toHaveLength(1)
    expect(requested[0].stillHeld()).toBe(false)
    expect(pointerEvents).toEqual([{ type: 'pointerup', x: ORIGIN.x, y: ORIGIN.y, id: 27492 }])
  })

  it('keyup after the hold started synthesizes pointerup with the same pointer id at the last direction point', () => {
    attach()
    pressKey('keydown', 'AltRight')
    holdActive = true
    pressKey('keydown', 'ArrowRight')
    pressKey('keyup', 'AltRight')
    expect(pointerEvents).toEqual([
      { type: 'pointermove', x: ORIGIN.x + 100, y: ORIGIN.y, id: 27492 },
      { type: 'pointerup', x: ORIGIN.x + 100, y: ORIGIN.y, id: 27492 },
    ])
    // The gesture is over: stillHeld reads false from here on.
    expect(requested[0].stillHeld()).toBe(false)
  })

  it('keyup without any direction releases at the origin', () => {
    attach()
    pressKey('keydown', 'AltRight')
    pressKey('keyup', 'AltRight')
    expect(pointerEvents).toEqual([{ type: 'pointerup', x: ORIGIN.x, y: ORIGIN.y, id: 27492 }])
  })

  // A filled textarea no longer vetoes the hold: dictation with existing
  // text degrades to join-into-bar on direct send (chat.ts sendText), so
  // the key stays unconditional.
  it('a filled textarea still arms; only a disabled one passes through', () => {
    attach()
    ta.value = 'words'
    const ev = pressKey('keydown', 'AltRight')
    expect(ev.preventDefault).toHaveBeenCalled()
    expect(requested).toHaveLength(1)
    pressKey('keyup', 'AltRight')
    ta.disabled = true
    const disabled = pressKey('keydown', 'AltRight')
    expect(disabled.preventDefault).not.toHaveBeenCalled()
    expect(requested).toHaveLength(1)
  })

  // Right Alt is THE dictation key: unconditional while the chat textarea
  // is empty and idle — focus elsewhere (side-panel buttons after a click,
  // another input) must not silently disable it. The old focus gate was
  // inherited design inertia from when the hold key was Space (a typing
  // key with real Alt conflicts); right Alt has none.
  it('arms regardless of focus on another input or button', () => {
    attach()
    const input = document.createElement('input')
    document.body.appendChild(input)
    input.focus()
    pressKey('keydown', 'AltRight')
    expect(requested).toHaveLength(1)
    pressKey('keyup', 'AltRight')
    const button = document.createElement('button')
    document.body.appendChild(button)
    button.focus()
    pressKey('keydown', 'AltRight')
    expect(requested).toHaveLength(2)
  })

  it('focus on the chat textarea itself still arms', () => {
    attach()
    ta.focus()
    pressKey('keydown', 'AltRight')
    expect(requested).toHaveLength(1)
  })

  it('the caller overlay rules (canArm) veto the arm', () => {
    attach(() => false)
    const ev = pressKey('keydown', 'AltRight')
    expect(ev.preventDefault).not.toHaveBeenCalled()
    expect(requested).toHaveLength(0)
  })

  it('a composer torn out of the document never arms (stale-instance guard)', () => {
    attach()
    ta.remove()
    const ev = pressKey('keydown', 'AltRight')
    expect(ev.preventDefault).not.toHaveBeenCalled()
    expect(requested).toHaveLength(0)
  })

  it('direction keys during the hold each synthesize one pointermove at the fixed offsets', () => {
    attach()
    pressKey('keydown', 'AltRight')
    holdActive = true
    const left = pressKey('keydown', 'ArrowLeft')
    const up = pressKey('keydown', 'ArrowUp')
    const right = pressKey('keydown', 'ArrowRight')
    expect(pointerEvents).toEqual([
      { type: 'pointermove', x: ORIGIN.x - 100, y: ORIGIN.y, id: 27492 },
      { type: 'pointermove', x: ORIGIN.x, y: ORIGIN.y - 100, id: 27492 },
      { type: 'pointermove', x: ORIGIN.x + 100, y: ORIGIN.y, id: 27492 },
    ])
    expect(left.preventDefault).toHaveBeenCalled()
    expect(up.preventDefault).toHaveBeenCalled()
    expect(right.preventDefault).toHaveBeenCalled()
  })

  it('direction keys outside a hold are not intercepted and dispatch nothing', () => {
    attach()
    const ev = pressKey('keydown', 'ArrowLeft')
    expect(ev.preventDefault).not.toHaveBeenCalled()
    expect(pointerEvents).toEqual([])
  })

  // The capture-phase exclusive: a hold-live ArrowUp must never reach the
  // page's own keydown handlers — the textarea's history recall used to run
  // first (bubble order) and filled the input while the gesture cancelled.
  it('during a hold, a direction key never reaches a page-level keydown listener', () => {
    attach()
    pressKey('keydown', 'AltRight')
    holdActive = true
    const seen: string[] = []
    const pageHandler = (e: Event): void => {
      if (e instanceof KeyboardEvent && e.code === 'ArrowUp') seen.push(e.code)
    }
    document.body.addEventListener('keydown', pageHandler)
    ta.addEventListener('keydown', pageHandler)
    try {
      // Dispatched AT the textarea so the full capture→target→bubble path
      // runs: only the capture-phase stopPropagation can keep the body and
      // target listeners from firing.
      const ev = new KeyboardEvent('keydown', { code: 'ArrowUp', cancelable: true, bubbles: true })
      vi.spyOn(ev, 'preventDefault')
      ta.dispatchEvent(ev)
      expect(seen).toEqual([]) // stopped before the body/target phase
      expect(ev.preventDefault).toHaveBeenCalled()
    } finally {
      document.body.removeEventListener('keydown', pageHandler)
      ta.removeEventListener('keydown', pageHandler)
    }
  })

  it('outside a hold, keys still reach page-level listeners (no capture hijack)', () => {
    attach()
    const seen: string[] = []
    const pageHandler = (e: Event): void => {
      if (e instanceof KeyboardEvent && e.code === 'ArrowLeft') seen.push(e.code)
    }
    ta.addEventListener('keydown', pageHandler)
    try {
      const ev = new KeyboardEvent('keydown', { code: 'ArrowLeft', cancelable: true, bubbles: true })
      ta.dispatchEvent(ev)
      expect(seen).toEqual(['ArrowLeft'])
    } finally {
      ta.removeEventListener('keydown', pageHandler)
    }
  })

  it('window blur mid-hold synthesizes pointercancel (no stranded overlay)', () => {
    attach()
    pressKey('keydown', 'AltRight')
    window.dispatchEvent(new Event('blur'))
    expect(pointerEvents).toEqual([{ type: 'pointercancel', x: ORIGIN.x, y: ORIGIN.y, id: 27492 }])
    // The release keyup after the blur dispatches nothing further.
    pressKey('keyup', 'AltRight')
    expect(pointerEvents).toHaveLength(1)
  })

  it('blur mid-hold cancels: pointercancel once, the late keyup dispatches nothing (no stranded overlay)', () => {
    attach()
    pressKey('keydown', 'AltRight') // hold starts immediately
    window.dispatchEvent(new Event('blur'))
    expect(pointerEvents).toEqual([{ type: 'pointercancel', x: ORIGIN.x, y: ORIGIN.y, id: 27492 }])
    pressKey('keyup', 'AltRight')
    // The blur reset keyHeld and phase: the late keyup dispatches nothing.
    expect(pointerEvents).toHaveLength(1)
  })

  it('detach removes every listener', () => {
    const keys = attach()
    keys.detach()
    pressKey('keydown', 'AltRight')
    expect(requested).toHaveLength(0)
  })
})
