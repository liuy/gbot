import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createVoiceHold, type VoiceHoldDeps } from './voice_hold'

// The aura is mocked so the GL frame throttle (33ms) and the destroy-on-swap
// lifecycle are observable in jsdom (real createAuraVisual returns null
// without a WebGL context).
const auraHandles = vi.hoisted(() => ({ frames: [] as unknown[], destroys: [] as unknown[] }))
vi.mock('./voice_aura', () => ({
  createAuraVisual: () => {
    const frame = vi.fn()
    const destroy = vi.fn()
    auraHandles.frames.push(frame)
    auraHandles.destroys.push(destroy)
    return { frame, lost: vi.fn(), destroy }
  },
}))

// voice_hold state machine tests. Fake timers (including rAF + performance)
// drive the RMS activation loop frame by frame; every dep is a mock and the
// settlement rules are pinned by exact call combinations — a wrong side, a
// missing teardown, or an extra endUtterance all go red.

function makeDeps() {
  const deps: VoiceHoldDeps & {
    sendText: ReturnType<typeof vi.fn>
    editIntoBar: ReturnType<typeof vi.fn>
    endUtterance: ReturnType<typeof vi.fn>
    stop: ReturnType<typeof vi.fn>
    teardown: ReturnType<typeof vi.fn>
    status: ReturnType<typeof vi.fn>
    level: ReturnType<typeof vi.fn>
  } = {
    sendText: vi.fn((_t: string) => {}),
    editIntoBar: vi.fn((_t: string) => {}),
    endUtterance: vi.fn(() => {}),
    stop: vi.fn(async () => {}),
    teardown: vi.fn(() => {}),
    openVoicePage: vi.fn(() => {}),
    voicePageAvailable: () => true,
    status: vi.fn((_m: string | null) => {}),
    level: vi.fn(() => 0),
  }
  return deps
}

type Deps = ReturnType<typeof makeDeps>

// jsdom MouseEvent carries no pointerId — stamp it like a real PointerEvent.
function pointer(type: string, x: number, y: number, id: number): MouseEvent {
  const ev = new MouseEvent(type, { bubbles: true, cancelable: true, clientX: x, clientY: y })
  Object.defineProperty(ev, 'pointerId', { value: id })
  return ev
}

function beginHold(deps: Deps) {
  const h = createVoiceHold(deps)
  h.begin({ x: 100, y: 100, pointerId: 1 })
  return h
}

// Desktop multi-column confinement: chips/smoke/bar pin inside the measured
// chat column. A narrow (non-fullscreen) rect activates the clamp; a
// viewport-wide or zero rect (phone, jsdom) stands it down.
describe('voice hold overlay confinement', () => {
  beforeEach(() => {
    vi.useFakeTimers({
      toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval', 'requestAnimationFrame', 'cancelAnimationFrame', 'performance'],
    })
  })
  afterEach(() => {
    document.querySelectorAll('.vh-root').forEach((el) => el.remove())
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
    vi.useRealTimers()
  })

  it('narrow column: chips, smoke and bar pin inside the measured bounds (fresh each mount)', () => {
    let bounds = { left: 300, top: 0, right: 900, bottom: 800, width: 600, height: 800 }
    const deps = makeDeps()
    const h = createVoiceHold({ ...deps, overlayBounds: () => bounds as DOMRect })
    h.begin({ x: 600, y: 700, pointerId: 1 })
    const root = rootEl()
    const voice = root.querySelector('.vh-chip-voice') as HTMLElement
    const edit = root.querySelector('.vh-chip-edit') as HTMLElement
    const cancel = root.querySelector('.vh-chip-cancel') as HTMLElement
    const aura = root.querySelector('.vh-aura') as HTMLElement
    const bar = root.querySelector('.vh-bar') as HTMLElement
    // Voice rides the column's left edge, edit its right (innerWidth 1024
    // in jsdom), cancel its center.
    expect(voice.style.left).toBe('346px')
    expect(edit.style.right).toBe('170px')
    expect(cancel.style.left).toBe('571px')
    // Smoke and bar ride the column's center.
    expect(aura.style.left).toBe('600px')
    expect(aura.style.top).toBe('400px')
    expect(bar.style.left).toBe('600px')
    expect(bar.style.top).toBe('400px')
    // The panels fold: the NEXT mount measures the new rect, not a cache.
    h.fail('sttTranscribeFailed')
    bounds = { left: 100, top: 0, right: 700, bottom: 800, width: 600, height: 800 }
    const h2 = createVoiceHold({ ...deps, overlayBounds: () => bounds as DOMRect })
    h2.begin({ x: 400, y: 700, pointerId: 2 })
    expect((rootEl().querySelector('.vh-chip-voice') as HTMLElement).style.left).toBe('146px')
    expect((rootEl().querySelector('.vh-chip-edit') as HTMLElement).style.right).toBe('370px')
  })

  it('scrolled conversation: the pinned center follows the measured box, so a content-shaped rect would be visibly wrong', () => {
    // chat.ts must hand the VISIBLE column (the scroll container): a scroll
    // CONTENT rect (negative top, whole-conversation height) would place the
    // pinned center thousands of px off-screen. The formula pins center =
    // top + height/2 — this case documents that a content rect lands at
    // 2000px (off any viewport), the failure the chat.ts wiring prevents.
    const bounds = { left: 300, top: -4000, right: 900, bottom: 8000, width: 600, height: 12000 }
    const deps = makeDeps()
    const h = createVoiceHold({ ...deps, overlayBounds: () => bounds as DOMRect })
    h.begin({ x: 600, y: 700, pointerId: 1 })
    const aura = rootEl().querySelector('.vh-aura') as HTMLElement
    expect(aura.style.top).toBe('2000px')
    expect(aura.style.left).toBe('600px')
  })

  it('viewport-wide column (phone) or zero rect (jsdom): stylesheet rules untouched', () => {
    const deps = makeDeps()
    const phone = createVoiceHold({
      ...deps,
      overlayBounds: () => ({ left: 0, top: 0, right: 400, bottom: 800, width: 400, height: 800 }) as DOMRect,
    })
    vi.spyOn(window, 'innerWidth', 'get').mockReturnValue(400)
    phone.begin({ x: 200, y: 700, pointerId: 1 })
    const voice = rootEl().querySelector('.vh-chip-voice') as HTMLElement
    expect(voice.style.left).toBe('') // stylesheet's 46px rules, no inline pin
    phone.fail('sttTranscribeFailed')
    // jsdom zero rect: bounds provider returns it, the clamp stands down.
    const jsdom = createVoiceHold({
      ...deps,
      overlayBounds: () => ({ left: 0, top: 0, right: 0, bottom: 0, width: 0, height: 0 }) as DOMRect,
    })
    jsdom.begin({ x: 100, y: 100, pointerId: 2 })
    expect((rootEl().querySelector('.vh-chip-voice') as HTMLElement).style.left).toBe('')
  })
})

function rootEl(): HTMLElement {
  const el = document.querySelector('.vh-root')
  if (!el) throw new Error('hold overlay not mounted')
  return el as HTMLElement
}

describe('voice hold state machine', () => {
  beforeEach(() => {
    auraHandles.frames.length = 0
    auraHandles.destroys.length = 0
    vi.useFakeTimers({
      toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval', 'requestAnimationFrame', 'cancelAnimationFrame', 'performance'],
    })
  })
  afterEach(() => {
    document.querySelectorAll('.vh-root').forEach((el) => el.remove())
    vi.restoreAllMocks()
    vi.useRealTimers()
  })

  const frame = (ms = 16) => vi.advanceTimersByTime(ms)

  it('cold begin: overlay + smoke + chips enter, clean state', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    const root = rootEl()
    expect(root.querySelector('.vh-overlay')).toBeTruthy()
    const smoke = root.querySelector('.vh-aura')
    if (!smoke) throw new Error('smoke canvas not mounted')
    expect(smoke.getAttribute('data-state')).toBe('idle')
    frame()
    const hint = root.querySelector('.vh-chip-cancel')
    const chipEdit = root.querySelector('.vh-chip-edit')
    const chipVoice = root.querySelector('.vh-chip-voice')
    if (!hint || !chipEdit || !chipVoice) throw new Error('targets not mounted')
    // The magnetic targets are invisible at rest — the slide reveals them.
    expect(hint.classList.contains('vh-in')).toBe(false)
    expect(chipVoice.classList.contains('vh-in')).toBe(false)
    expect(chipEdit.classList.contains('vh-in')).toBe(false)
    expect(hint.getAttribute('aria-label')).toBeTruthy()
    expect(root.getAttribute('aria-live')).toBe('polite')
    expect(h.active).toBe(true)
    expect(h.armed).toBeNull()
    expect(deps.stop).not.toHaveBeenCalled()
    expect(deps.teardown).not.toHaveBeenCalled()
  })

  it('any loud frame swaps the smoke for the bar at once (server owns voice/noise)', () => {
    const deps = makeDeps()
    deps.level.mockReturnValue(0.06)
    const h = beginHold(deps)
    const smoke = rootEl().querySelector('.vh-aura')!
    frame()
    expect(smoke.getAttribute('data-state')).toBe('listen')
    const bar = rootEl().querySelector('.vh-bar')!
    // One RMS frame = the stage swap: no client confirmation gate — the
    // server's VAD decides voice vs noise, the client only acknowledges.
    expect(bar.classList.contains('vh-on')).toBe(true)
    expect(document.querySelector('.vh-root .vh-aura')).toBeNull()
    // Touch jitter after the swap must not toggle the bar off — smoke-gone
    // plus bar-gone was a blank screen (2026-12-16 device report).
    document.dispatchEvent(pointer('pointermove', 103, 101, 1))
    expect(bar.classList.contains('vh-on')).toBe(true)
    expect(h.active).toBe(true)
  })

  it('first delta swaps the smoke out for the soft bar', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('一')
    expect(document.querySelector('.vh-aura')).toBeNull()
    const bar = rootEl().querySelector('.vh-bar')!
    expect(bar.classList.contains('vh-on')).toBe(true)
    expect(bar.classList.contains('vh-soft')).toBe(false)
    expect(bar.textContent).toContain('一')
    frame(32)
    expect(bar.classList.contains('vh-grown')).toBe(true)
    expect(h.active).toBe(true)
  })

  it('first delta swaps the smoke out and the text node accumulates increments', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('你好')
    frame()
    frame()
    const bar = rootEl().querySelector('.vh-bar')!
    expect(bar.classList.contains('vh-grown')).toBe(true)
    expect(bar.classList.contains('vh-soft')).toBe(false)
    const txt = bar.querySelector('.vh-text')
    if (!txt) throw new Error('bar text node missing')
    expect(txt.textContent).toBe('你好')
    h.appendDelta(' 世界')
    expect(txt.textContent).toBe('你好 世界')
    // The swap stopped the smoke loop: level changes have no surface left.
    expect(deps.teardown).not.toHaveBeenCalled()
  })

  it('words kill the smoke even when a slide already showed the empty card', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    // A horizontal slide is already intent: the smoke dies at the slide,
    // the card preview shows, and words change neither fact.
    document.dispatchEvent(pointer('pointermove', 40, 100, 1))
    expect(document.querySelector('.vh-aura')).toBeNull()
    expect(rootEl().querySelector('.vh-bar')!.classList.contains('vh-on')).toBe(true)
    h.appendDelta('字')
    expect(document.querySelector('.vh-aura')).toBeNull()
    expect(rootEl().querySelector('.vh-bar')!.classList.contains('vh-on')).toBe(true)
  })

  it('an up-slide keeps the card and arms it red toward the top circle', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('要取消的话')
    const bar = rootEl().querySelector('.vh-bar')!
    document.dispatchEvent(pointer('pointermove', 100, 40, 1)) // up-slide
    expect(bar.classList.contains('vh-on')).toBe(true)
    expect(bar.classList.contains('vh-armed-cancel')).toBe(true)
    expect(h.armed).toBe('cancel')
    // A later word mid-slide stays on the card.
    h.appendDelta('补')
    expect(bar.classList.contains('vh-on')).toBe(true)
    // Back to neutral: armed clears, the card stays.
    document.dispatchEvent(pointer('pointermove', 100, 110, 1)) // dy = +10
    expect(h.armed).toBeNull()
    expect(bar.classList.contains('vh-on')).toBe(true)
  })
  it('setPartial replaces the whole reading — a later shorter reading must not keep stale text', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.setPartial('第一段读数')
    frame()
    frame()
    const bar = rootEl().querySelector('.vh-bar')!
    expect(bar.classList.contains('vh-grown')).toBe(true)
    const txt = bar.querySelector('.vh-text')!
    expect(txt.textContent).toBe('第一段读数')
    // Rolling partials are whole-replacement: overwrite, never append.
    h.setPartial('第一段读数第二段')
    expect(txt.textContent).toBe('第一段读数第二段')
    h.setPartial('修 正')
    expect(txt.textContent).toBe('修 正')
    // A reading counts as text: release settles via stop, not teardown.
    document.dispatchEvent(pointer('pointerup', 100, 100, 1))
    expect(deps.stop).toHaveBeenCalledTimes(1)
    expect(deps.teardown).not.toHaveBeenCalled()
    h.finishWithText('修 正定稿')
    expect(deps.sendText).toHaveBeenCalledWith('修 正定稿')
  })
  it('setPartial before any reading keeps the release an empty teardown', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    // The daemon skips empty partials, so silence never produces one — but a
    // hold with no reading at all still hard-discards.
    document.dispatchEvent(pointer('pointerup', 100, 100, 1))
    expect(deps.teardown).toHaveBeenCalledTimes(1)
    expect(deps.stop).not.toHaveBeenCalled()
    expect(h.active).toBe(false)
  })

  it('sliding arms by direction: up=cancel circle, left=voice, right=edit; latch holds; reversal re-arms', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    document.dispatchEvent(pointer('pointermove', 100, 40, 1)) // dy = -60 → up
    const root = rootEl()
    const hint = root.querySelector('.vh-chip-cancel')!
    const chipVoice = root.querySelector('.vh-chip-voice')!
    const chipEdit = root.querySelector('.vh-chip-edit')!
    expect(hint.classList.contains('vh-chip-active')).toBe(true)
    expect(chipVoice.classList.contains('vh-chip-active')).toBe(false)
    expect(root.querySelector('.vh-bar')!.classList.contains('vh-armed-cancel')).toBe(true)
    expect(h.armed).toBe('cancel')
    // Armed latch: a small retraction (p 0.5..1) must not disarm — a trembling
    // finger at release otherwise converts the slide into a plain send.
    document.dispatchEvent(pointer('pointermove', 100, 70, 1)) // dy = -30, p = 0.5
    expect(h.armed).toBe('cancel')
    expect(hint.classList.contains('vh-chip-active')).toBe(true)
    // Well back toward the origin: disarmed, hint copy rolls back.
    document.dispatchEvent(pointer('pointermove', 100, 90, 1)) // dy = -10 → disarmed
    expect(h.armed).toBeNull()
    expect(hint.classList.contains('vh-chip-active')).toBe(false)
    document.dispatchEvent(pointer('pointermove', 40, 100, 1)) // dx = -60 → left
    expect(chipVoice.classList.contains('vh-chip-active')).toBe(true)
    expect(h.armed).toBe('voice')
    expect(root.querySelector('.vh-bar')!.classList.contains('vh-armed-voice')).toBe(true)
    // Then edit on the right.
    document.dispatchEvent(pointer('pointermove', 160, 100, 1)) // dx = +60
    expect(chipEdit.classList.contains('vh-chip-active')).toBe(true)
    expect(h.armed).toBe('edit')
    expect(root.querySelector('.vh-bar')!.classList.contains('vh-armed-edit')).toBe(true)
  })

  it('a downward drag (vertical, dy > 0) never arms any target', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    document.dispatchEvent(pointer('pointermove', 100, 200, 1)) // dy = +100
    expect(h.armed).toBeNull()
    expect(rootEl().querySelector('.vh-chip-cancel')!.classList.contains('vh-chip-active')).toBe(false)
    expect(rootEl().querySelector('.vh-chip-voice')!.classList.contains('vh-chip-active')).toBe(false)
    expect(rootEl().querySelector('.vh-chip-edit')!.classList.contains('vh-chip-active')).toBe(false)
  })

  it('sub-threshold jitter reveals nothing — no magnet, no arm', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    // 5px horizontal micro-move under a still finger: axis-dominant, but
    // under the 14px slide threshold.
    document.dispatchEvent(pointer('pointermove', 105, 100, 1))
    const chipEdit = rootEl().querySelector('.vh-chip-edit')! as HTMLElement
    expect(chipEdit.style.opacity).toBe('')
    expect(chipEdit.classList.contains('vh-chip-active')).toBe(false)
    expect(h.armed).toBeNull()
    expect(rootEl().querySelector('.vh-bar')!.classList.contains('vh-on')).toBe(false)
  })

  it('armed-cancel release → teardown, never stop/send/edit', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('话')
    document.dispatchEvent(pointer('pointermove', 100, 40, 1)) // up-slide
    document.dispatchEvent(pointer('pointerup', 100, 40, 1))
    expect(deps.teardown).toHaveBeenCalledTimes(1)
    expect(deps.stop).not.toHaveBeenCalled()
    expect(deps.sendText).not.toHaveBeenCalled()
    expect(deps.editIntoBar).not.toHaveBeenCalled()
    expect(deps.endUtterance).not.toHaveBeenCalled()
    expect(h.active).toBe(false)
    expect(document.querySelector('.vh-root')).toBeNull()
  })

  it('armed-voice release → teardown + openVoicePage, never stop/send/edit', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('话')
    document.dispatchEvent(pointer('pointermove', 40, 100, 1)) // left-slide
    document.dispatchEvent(pointer('pointerup', 40, 100, 1))
    expect(deps.teardown).toHaveBeenCalledTimes(1)
    expect(deps.openVoicePage).toHaveBeenCalledTimes(1)
    expect(deps.stop).not.toHaveBeenCalled()
    expect(deps.sendText).not.toHaveBeenCalled()
    expect(deps.editIntoBar).not.toHaveBeenCalled()
    expect(deps.endUtterance).not.toHaveBeenCalled()
    expect(h.active).toBe(false)
    expect(document.querySelector('.vh-root')).toBeNull()
  })

  it('tts off: the left slide never arms voice; release settles as plain dictation', () => {
    const deps = makeDeps()
    const h = createVoiceHold({ ...deps, voicePageAvailable: () => false })
    h.begin({ x: 100, y: 100, pointerId: 1 })
    h.appendDelta('话')
    document.dispatchEvent(pointer('pointermove', 40, 100, 1)) // would arm voice
    const root = rootEl()
    expect(h.armed).toBeNull()
    expect(root.querySelector('.vh-chip-voice')!.classList.contains('vh-chip-active')).toBe(false)
    expect(root.querySelector('.vh-bar')!.classList.contains('vh-armed-voice')).toBe(false)
    // Dictation is fully usable: edit on the right still arms.
    document.dispatchEvent(pointer('pointermove', 160, 100, 1))
    expect(h.armed).toBe('edit')
    document.dispatchEvent(pointer('pointermove', 100, 100, 1)) // back to neutral
    expect(h.armed).toBeNull()
    document.dispatchEvent(pointer('pointerup', 100, 100, 1))
    // The plain release path: stop fires, the face never opens.
    expect(deps.openVoicePage).not.toHaveBeenCalled()
    expect(deps.stop).toHaveBeenCalledTimes(1)
    expect(deps.teardown).not.toHaveBeenCalled()
    h.finishWithText('话定稿')
    expect(deps.sendText).toHaveBeenCalledTimes(1)
    expect(deps.sendText).toHaveBeenCalledWith('话定稿')
    expect(deps.editIntoBar).not.toHaveBeenCalled()
  })

  it('tts flips off mid-hold: an armed-voice release degrades to the plain release, not a stranded overlay', () => {
    let tts = true
    const deps = makeDeps()
    const h = createVoiceHold({ ...deps, voicePageAvailable: () => tts })
    h.begin({ x: 100, y: 100, pointerId: 1 })
    h.appendDelta('话')
    document.dispatchEvent(pointer('pointermove', 40, 100, 1)) // arms while tts on
    expect(h.armed).toBe('voice')
    tts = false // the config frame lands mid-hold
    document.dispatchEvent(pointer('pointerup', 40, 100, 1))
    expect(deps.openVoicePage).not.toHaveBeenCalled()
    expect(deps.stop).toHaveBeenCalledTimes(1)
    expect(deps.teardown).not.toHaveBeenCalled()
    expect(document.querySelector('.vh-root')).toBeTruthy() // waiting for done
    h.finishWithText('话定稿')
    expect(deps.sendText).toHaveBeenCalledWith('话定稿')
    expect(document.querySelector('.vh-root')).toBeNull()
  })

  it('plain release with text → stop; finishWithText settles send + endUtterance exactly once', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('内容')
    h.appendDelta(' 更多')
    document.dispatchEvent(pointer('pointerup', 100, 100, 1))
    // Settlement waits for done: stop fired, nothing else yet, overlay stays.
    expect(deps.stop).toHaveBeenCalledTimes(1)
    expect(deps.teardown).not.toHaveBeenCalled()
    expect(deps.endUtterance).not.toHaveBeenCalled()
    expect(document.querySelector('.vh-root')).toBeTruthy()
    // Zero-animation send: at done the bare stage (only the frozen text
    // card) leaves in one frame.
    h.finishWithText('内容 更多定稿')
    expect(deps.endUtterance).toHaveBeenCalledTimes(1)
    expect(deps.sendText).toHaveBeenCalledTimes(1)
    expect(deps.sendText).toHaveBeenCalledWith('内容 更多定稿')
    expect(deps.editIntoBar).not.toHaveBeenCalled()
    expect(h.active).toBe(false)
    expect(document.querySelector('.vh-root')).toBeNull()
  })

  it('sound heard but no words at release → waits for done; empty done discards silently', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    deps.level.mockReturnValue(0.06)
    frame() // sound heard → auraLive
    deps.level.mockReturnValue(0)
    document.dispatchEvent(pointer('pointerup', 100, 100, 1))
    // Not a silent hold: the stop frame must fire — the buffered audio is
    // still on the server and the final decode may produce the words.
    expect(deps.stop).toHaveBeenCalledTimes(1)
    expect(deps.teardown).not.toHaveBeenCalled()
    expect(document.querySelector('.vh-root')).toBeTruthy()
    h.finishWithText('') // done carried no words: all noise, VAD-filtered
    expect(deps.sendText).not.toHaveBeenCalled()
    expect(deps.editIntoBar).not.toHaveBeenCalled()
    expect(document.querySelector('.vh-root')).toBeNull()
  })

  it('armed-edit release → stop then finishWithText → endUtterance once + editIntoBar', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('落栏')
    document.dispatchEvent(pointer('pointermove', 160, 100, 1))
    document.dispatchEvent(pointer('pointerup', 160, 100, 1))
    expect(deps.stop).toHaveBeenCalledTimes(1)
    expect(deps.teardown).not.toHaveBeenCalled()
    // The stage dismisses at release (the input box is right below): no
    // frozen-air chips during the stop wait.
    expect(document.querySelector('.vh-root')).toBeNull()
    h.finishWithText('落栏定稿')
    expect(deps.endUtterance).toHaveBeenCalledTimes(1)
    expect(deps.editIntoBar).toHaveBeenCalledTimes(1)
    expect(deps.editIntoBar).toHaveBeenCalledWith('落栏定稿')
    expect(deps.sendText).not.toHaveBeenCalled()
  })

  it('empty release (never any text) → teardown, no stop/send/edit', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    document.dispatchEvent(pointer('pointerup', 100, 100, 1))
    expect(deps.teardown).toHaveBeenCalledTimes(1)
    expect(deps.stop).not.toHaveBeenCalled()
    expect(deps.sendText).not.toHaveBeenCalled()
    expect(deps.editIntoBar).not.toHaveBeenCalled()
    expect(h.active).toBe(false)
    expect(document.querySelector('.vh-root')).toBeNull()
  })

  it('pointercancel → teardown and instant dismissal', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('字')
    document.dispatchEvent(pointer('pointercancel', 100, 100, 1))
    expect(deps.teardown).toHaveBeenCalledTimes(1)
    expect(deps.stop).not.toHaveBeenCalled()
    expect(h.active).toBe(false)
    expect(document.querySelector('.vh-root')).toBeNull()
  })

  it('a second pointer id cannot settle the hold', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('字')
    document.dispatchEvent(pointer('pointerup', 100, 100, 2))
    expect(deps.stop).not.toHaveBeenCalled()
    expect(deps.teardown).not.toHaveBeenCalled()
    expect(h.active).toBe(true)
    // The real finger still settles it.
    document.dispatchEvent(pointer('pointerup', 100, 100, 1))
    expect(deps.stop).toHaveBeenCalledTimes(1)
  })

  it('fail closes the overlay and bubbles the status message', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('字')
    document.dispatchEvent(pointer('pointerup', 100, 100, 1)) // stop pending
    h.fail('sttTranscribeFailed')
    expect(deps.status).toHaveBeenCalledTimes(1)
    expect(deps.status).toHaveBeenCalledWith('sttTranscribeFailed')
    expect(h.active).toBe(false)
    expect(document.querySelector('.vh-root')).toBeNull()
  })

  it('restart: after a finish, a new begin starts from a clean state', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('第一轮')
    h.finishWithText('第一轮定稿')
    // Zero-animation removal: the old mount is gone the same frame.
    expect(document.querySelector('.vh-root')).toBeNull()
    h.begin({ x: 50, y: 50, pointerId: 3 })
    const root = rootEl()
    expect(document.querySelectorAll('.vh-root').length).toBe(1)
    const txt = root.querySelector('.vh-text')
    expect(txt?.textContent ?? '').toBe('')
    expect(h.armed).toBeNull()
    expect(h.active).toBe(true)
    // The stale mount's removal timer must not kill the new hold.
    frame(400)
    expect(document.querySelector('.vh-root')).toBeTruthy()
  })

  it('a silent hold never swaps to the bar (RMS gate)', () => {
    const deps = makeDeps()
    deps.level.mockReturnValue(0.02) // exactly at the gate: strict > must stay quiet
    const h = beginHold(deps)
    const smoke = rootEl().querySelector('.vh-aura')!
    frame(2000)
    expect(smoke.getAttribute('data-state')).toBe('idle')
    expect(rootEl().querySelector('.vh-bar.vh-on')).toBeNull()
    expect(rootEl().querySelector('.vh-bar.vh-grown')).toBeNull()
    h.cancel()
  })

  it('one frame above the gate swaps immediately and kills the smoke', () => {
    const deps = makeDeps()
    deps.level.mockReturnValue(0.021)
    const h = beginHold(deps)
    const smoke = rootEl().querySelector('.vh-aura')!
    frame()
    expect(smoke.getAttribute('data-state')).toBe('listen')
    expect(rootEl().querySelector('.vh-bar')?.classList.contains('vh-on')).toBe(true)
    expect(document.querySelector('.vh-root .vh-aura')).toBeNull()
    h.cancel()
  })

  it('silent empty release tears down without calling stop', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    document.dispatchEvent(pointer('pointerup', 100, 100, 1))
    expect(deps.stop).not.toHaveBeenCalled()
    expect(deps.teardown).toHaveBeenCalledTimes(1)
    expect(deps.sendText).not.toHaveBeenCalled()
    expect(document.querySelector('.vh-root')).toBeNull()
    void h
  })

  it('text grows the bar (vh-grown)', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('字')
    frame(32)
    expect(rootEl().querySelector('.vh-bar')?.classList.contains('vh-grown')).toBe(true)
    h.cancel()
  })

  it('after teardown the stage ignores further pointer traffic', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.fail('sttTranscribeFailed')
    document.dispatchEvent(pointer('pointermove', 160, 100, 1))
    document.dispatchEvent(pointer('pointerup', 160, 100, 1))
    expect(document.querySelectorAll('.vh-root').length).toBe(0)
    expect(deps.sendText).not.toHaveBeenCalled()
    expect(deps.stop).not.toHaveBeenCalled()
    expect(deps.status).toHaveBeenCalledTimes(1)
    void h
  })

  it('stage APIs are inert after teardown', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.cancel()
    h.appendDelta('x')
    h.setPartial('y')
    h.finishWithText('z')
    h.fail('late')
    expect(document.querySelectorAll('.vh-root').length).toBe(0)
    expect(deps.sendText).not.toHaveBeenCalled()
    expect(deps.editIntoBar).not.toHaveBeenCalled()
    expect(deps.stop).not.toHaveBeenCalled()
    expect(deps.status).not.toHaveBeenCalled()
  })

  it('cancel() tears down with no stop and no send', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('半句')
    h.cancel()
    expect(deps.stop).not.toHaveBeenCalled()
    expect(deps.sendText).not.toHaveBeenCalled()
    expect(deps.teardown).toHaveBeenCalledTimes(1)
    expect(document.querySelector('.vh-root')).toBeNull()
    expect(h.active).toBe(false)
  })

  it('a release from a foreign pointer id cannot settle the hold', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('字')
    document.dispatchEvent(pointer('pointerup', 100, 100, 99)) // not origin id 1
    expect(deps.stop).not.toHaveBeenCalled()
    expect(deps.sendText).not.toHaveBeenCalled()
    expect(h.active).toBe(true)
    h.cancel()
  })

  it('a 45° slide resolves the axis tie to horizontal', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('字')
    document.dispatchEvent(pointer('pointermove', 100 - 80, 100 - 80, 1)) // up-left diagonal
    expect(h.armed).toBe('voice') // horizontal wins the tie
    h.cancel()
  })

  it('returning to center past the latch releases the arm', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('字')
    document.dispatchEvent(pointer('pointermove', 100 + 80, 100, 1)) // arm edit
    expect(h.armed).toBe('edit')
    document.dispatchEvent(pointer('pointermove', 101, 100, 1)) // p < 0.5 → unlatch
    expect(h.armed).toBeNull()
    document.dispatchEvent(pointer('pointerup', 101, 100, 1))
    expect(deps.editIntoBar).not.toHaveBeenCalled()
    h.cancel()
  })

  it('a mid-radius slide does not arm', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('字')
    document.dispatchEvent(pointer('pointermove', 100 + 40, 100, 1)) // p<1 (radius 60)
    expect(h.armed).toBeNull()
    document.dispatchEvent(pointer('pointerup', 100 + 40, 100, 1))
    expect(deps.editIntoBar).not.toHaveBeenCalled()
    expect(deps.stop).toHaveBeenCalledTimes(1) // plain send path (stop → done → send)
    h.cancel()
  })

  it('empty final text on the edit path lands nothing in the bar', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('字')
    document.dispatchEvent(pointer('pointermove', 100 + 80, 100, 1)) // arm edit
    document.dispatchEvent(pointer('pointerup', 100 + 80, 100, 1))
    h.finishWithText('')
    expect(deps.editIntoBar).not.toHaveBeenCalled()
    expect(deps.sendText).not.toHaveBeenCalled()
  })

  it('sliding onto a chip kills the smoke', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    expect(document.querySelector('.vh-aura')).toBeTruthy()
    document.dispatchEvent(pointer('pointermove', 100 + 80, 100, 1))
    expect(document.querySelector('.vh-root .vh-aura')).toBeNull()
    h.cancel()
  })

  it('begin is inert while a hold is live (no double stage)', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.begin({ x: 20, y: 20, pointerId: 2 })
    expect(document.querySelectorAll('.vh-root').length).toBe(1)
    h.cancel()
  })

  it('the stage carries its a11y labels and text nodes', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    const root = rootEl()
    expect(root.getAttribute('aria-live')).toBe('polite')
    expect(root.querySelector('.vh-inner')).toBeTruthy()
    expect(root.querySelector('.vh-caret')).toBeTruthy()
    const labels = [...root.querySelectorAll('[aria-label]')].map((el) => el.getAttribute('aria-label'))
    expect(labels.length).toBe(3)
    expect(labels.every((l) => l && l.trim().length > 0)).toBe(true)
    h.cancel()
  })

  it('a foreign pointercancel cannot tear the hold down', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('字')
    document.dispatchEvent(pointer('pointercancel', 100, 100, 99)) // not origin id 1
    expect(h.active).toBe(true)
    expect(deps.teardown).not.toHaveBeenCalled()
    h.cancel()
  })

  it('jitter at or under the slide threshold reveals nothing and keeps the smoke', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    document.dispatchEvent(pointer('pointermove', 100 + 14, 100, 1)) // exactly at the gate: strict >
    expect(document.querySelector('.vh-root .vh-aura')).toBeTruthy()
    expect(rootEl().querySelector('.vh-bar.vh-on')).toBeNull()
    h.cancel()
  })

  it('a plain send release marks the stage vh-sending', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('字')
    document.dispatchEvent(pointer('pointerup', 100, 100, 1))
    expect(rootEl().classList.contains('vh-sending')).toBe(true)
    expect(deps.stop).toHaveBeenCalledTimes(1)
    h.cancel()
  })

  it('the smoke draws on a 33ms throttle: exact frame cadence', () => {
    // The fake rAF fires on a 16ms grid, so draws land at 48ms (48-0 >= 33),
    // not at 33 — the boundary itself is unsampleable under fake timers.
    const deps = makeDeps()
    beginHold(deps)
    const frameSpy = auraHandles.frames[auraHandles.frames.length - 1] as ReturnType<typeof vi.fn>
    frame(16) // tick@16: 16-0 <33
    expect(frameSpy.mock.calls.length).toBe(0)
    frame(16) // tick@32: 32-0 <33
    expect(frameSpy.mock.calls.length).toBe(0)
    frame(16) // tick@48: 48-0 >=33 → draw
    expect(frameSpy.mock.calls.length).toBe(1)
    frame(16) // tick@64: 64-48=16 <33 → throttled
    expect(frameSpy.mock.calls.length).toBe(1)
  })

  it('the swap destroys the GL context and freezes the frame loop', () => {
    const deps = makeDeps()
    deps.level.mockReturnValue(0)
    beginHold(deps)
    frame(48) // one draw pre-swap
    const frameSpy = auraHandles.frames[auraHandles.frames.length - 1] as ReturnType<typeof vi.fn>
    const destroySpy = auraHandles.destroys[auraHandles.destroys.length - 1] as ReturnType<typeof vi.fn>
    expect(frameSpy.mock.calls.length).toBe(1)
    expect(destroySpy.mock.calls.length).toBe(0)
    deps.level.mockReturnValue(0.06)
    frame(16) // loud tick: swap
    expect(destroySpy.mock.calls.length).toBe(1)
    frame(64) // the loop has nothing left to drive post-swap
    expect(frameSpy.mock.calls.length).toBe(1)
    frame(64)
    expect(frameSpy.mock.calls.length).toBe(1)
  })

  it('cancel and fail paths destroy the GL context too', () => {
    const deps = makeDeps()
    const h = beginHold(deps)
    h.cancel()
    expect((auraHandles.destroys[0] as ReturnType<typeof vi.fn>).mock.calls.length).toBe(1)
    const deps2 = makeDeps()
    const h2 = beginHold(deps2)
    h2.fail('sttTranscribeFailed')
    expect((auraHandles.destroys[1] as ReturnType<typeof vi.fn>).mock.calls.length).toBe(1)
  })

  it('magnet visuals ride the finger distance to the mocked chip center', () => {
    // All elements report a 40x40 rect at (100,200) → chip center (120,220).
    vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockReturnValue({
      left: 100, top: 200, right: 140, bottom: 240, width: 40, height: 40,
      x: 100, y: 200, toJSON: () => {},
    } as DOMRect)
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('字')
    // (140,100): dx=40, p=0.667 — mid-ramp, not armed. dist to center
    // (120,220) = hypot(20,120) ≈ 121.7 → near ≈ 0.31 → opacity 0.45.
    document.dispatchEvent(pointer('pointermove', 140, 100, 1))
    const chipEdit = rootEl().querySelector('.vh-chip-edit') as HTMLElement
    expect(chipEdit.style.opacity).toBe('0.45')
    expect(chipEdit.style.transform).toBe('scale(1.16)')
    expect(h.armed).toBeNull()
    // (160,100): p=1, axis 40 ≥ 35 → armed: full opacity, active class.
    document.dispatchEvent(pointer('pointermove', 160, 100, 1))
    expect(h.armed).toBe('edit')
    expect(chipEdit.style.opacity).toBe('1')
    expect(chipEdit.classList.contains('vh-chip-active')).toBe(true)
    // Sliding away re-clears the departed chip's inline styles.
    document.dispatchEvent(pointer('pointermove', 40, 100, 1))
    expect(chipEdit.style.opacity).toBe('')
    expect(chipEdit.style.transform).toBe('')
    expect(chipEdit.classList.contains('vh-chip-active')).toBe(false)
    h.cancel()
  })

  it('an armed-voice slide with no words and no sound still opens the face', () => {
    // The silence discard must not swallow an explicit armed-voice slide:
    // no delta, level 0 the whole time — release lands on openVoicePage.
    const deps = makeDeps()
    const h = beginHold(deps)
    document.dispatchEvent(pointer('pointermove', 100 - 80, 100, 1))
    document.dispatchEvent(pointer('pointerup', 100 - 80, 100, 1))
    expect(deps.openVoicePage).toHaveBeenCalledTimes(1)
    expect(deps.stop).not.toHaveBeenCalled()
    expect(deps.sendText).not.toHaveBeenCalled()
    expect(deps.teardown).toHaveBeenCalledTimes(1)
    expect(document.querySelector('.vh-root')).toBeNull()
    void h
  })

  it('the receipt glow hands off to breathe and extinguishes at done', () => {
    const card = document.createElement('div')
    card.className = 'vh-host-card'
    document.body.appendChild(card)
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('字')
    document.dispatchEvent(pointer('pointerup', 100, 100, 1)) // send path: bloom
    expect(card.classList.contains('vh-card-glow')).toBe(true)
    frame(1650) // bloom over: the breathe holds the light until done
    expect(card.classList.contains('vh-card-breathe')).toBe(true)
    h.finishWithText('字')
    // done lands: light out (fade class in, lit classes gone), dots out —
    // same frame the words land, nothing outlives the utterance.
    expect(card.classList.contains('vh-card-breathe')).toBe(false)
    expect(card.classList.contains('vh-card-glow-off')).toBe(true)
    frame(300)
    expect(card.classList.contains('vh-card-glow-off')).toBe(false)
    card.remove()
    void h
  })

  it('a failed hold extinguishes the glow too', () => {
    const card = document.createElement('div')
    card.className = 'vh-host-card'
    document.body.appendChild(card)
    const deps = makeDeps()
    const h = beginHold(deps)
    h.appendDelta('字')
    document.dispatchEvent(pointer('pointerup', 100, 100, 1))
    expect(card.classList.contains('vh-card-glow')).toBe(true)
    h.fail('sttTranscribeFailed')
    expect(card.classList.contains('vh-card-glow')).toBe(false)
    expect(card.classList.contains('vh-card-glow-off')).toBe(true)
    card.remove()
    void h
  })
})
