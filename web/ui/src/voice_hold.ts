import { t } from './i18n'
import { createElement, createNode } from './dom'
import { renderIcon } from './icons'
import { createAuraVisual, type AuraVisual } from './voice_aura'
import { VOICE_AURA_SIZE } from './voice_page'

// Hold-to-talk overlay state machine, ported from the approved demo
// (voice-hold-demo.html). The gesture binding (300ms press on the input
// wrap) lives in input_bar; this module owns everything after hold.begin.
// Phases (12-16 ruling): the aura smoke is the waiting visual; the first
// words SWAP it out for the streaming text on a borderless soft base; a
// slide toward a chip upgrades the bar to the full frame with its armed
// color (up=cancel red / left=voice green / right=edit blue); a slide back
// to neutral retracts to the soft base. Release settles: armed-cancel /
// armed-voice / never-any-text → deps.teardown(); everything else →
// deps.stop(); the done frame arrives via finishWithText (send or edit per
// the armed side at release), a stop timeout surfaces as onStatus → fail.
export interface VoiceHoldDeps {
  sendText(text: string): void // direct-send pipeline (sendUserMessage)
  editIntoBar(text: string): void // joinSttText-prepend into the input bar
  openVoicePage(): void // slide-armed voice face (mountVoicePage in chat.ts)
  // Read late, every arm/release: a tts-off config kills the voice entry
  // (the face has no speech to play) while dictation stays fully usable.
  voicePageAvailable(): boolean
  endUtterance(): void // inputBar.endSttUtterance: clear the pendingStart anchor
  stop(): Promise<void> // sttSession.stop: stop frame + done wait (5s fallback)
  teardown(): void // sttSession.teardown: hard abort, no stop frame, no onDone
  status(msg: string | null): void // error bubble (setSttStatus)
  level(): number // micRMS injection point
  // Measured fresh on every mount (the desktop side panels fold and dock at
  // will, so the chat column's rect is never cached): chips, smoke and bar
  // are confined to the column. Phone: the column spans the viewport, the
  // confine step stands down, and the stylesheet's viewport-anchored
  // positions rule untouched — byte-identical phone behavior.
  overlayBounds?(): DOMRect | null
}

export interface VoiceHoldHandle {
  // pointerdown origin + id: the slide arm's math base; up/cancel filter on
  // the id so a second finger can never settle the hold.
  begin(origin: { x: number; y: number; pointerId: number }): void
  appendDelta(text: string): void // streaming bar text (the first delta swaps the smoke out)
  // Rolling-batch partial: the whole utterance reading so far — replaces the
  // bar text outright (no accumulation; the daemon owns the joined text).
  setPartial(text: string): void
  finishWithText(text: string): void // done frame: endUtterance once, then send/edit, fade out
  fail(msg: string): void // error path: close the overlay + status
  cancel(): void // hard discard (armed-cancel / no text / pointercancel → teardown)
  readonly active: boolean
  readonly armed: 'cancel' | 'voice' | 'edit' | null
}

// Exact values from the demo — these are choreography, not interaction
// feedback, so they stay out of the --dur-* tier system (same ruling as the
// engine-row collapse). The 12px arming-move cancel and the 300ms hold
// threshold live in input_bar, where the arming gesture is.
const SLIDE_RADIUS_PX = 60
const SLIDE_ARM_AXIS_PX = 35
// Magnetic cancel circle: full reveal at this distance from the circle, and
// the ramp width from there down to zero effect.
const CIRCLE_NEAR_DIST = 46
const CIRCLE_RAMP_DIST = 110
// RMS above this counts as sound: any audio swaps the stage (the server's
// VAD owns the voice/noise discrimination).
const BALL_ACTIVE_RMS = 0.02
// A slide under this distance is a jitter, not a targeting gesture: the bar
// does not materialize for it.
const SLIDE_SHOW_BAR_PX = 14

// Where each slide gesture arms, per the 12-16 ruling: up = cancel, left =
// voice face, right = edit into the bar.
type ArmSide = 'cancel' | 'voice' | 'edit'

export function createVoiceHold(deps: VoiceHoldDeps): VoiceHoldHandle {
  // Session-liveness vs gesture-liveness are distinct: the gesture ends at
  // pointerup, but `active` must stay true while stop() waits for done —
  // deltas keep streaming into the frozen bar until completed lands.
  let isActive = false
  let origin: { x: number; y: number; pointerId: number } | null = null
  let armed: ArmSide | null = null
  let text = ''
  // Bar phases (12-16 ruling, reverted same day): the dictation bar is the
  // full glass card from the start — the translucent soft base was unreadable
  // on the device. Slides only add the armed tint on top of it.
  let barMode: 'off' | 'on' = 'off'
  // DOM (freshly mounted per hold, removed at settle — body-level fixed
  // container, mirroring the voice_page body-sibling precedent).
  let rootEl: HTMLElement | null = null
  let auraEl: HTMLCanvasElement | null = null
  let aura: AuraVisual | null = null
  // false until the RMS two-frame confirm — drives the aura's idle→listen
  // state (the smoke swirls up with the mic level).
  let auraLive = false
  let lastAuraFrame = 0
  let barEl: HTMLElement | null = null
  let barTextEl: HTMLElement | null = null
  // The input card currently wearing the receipt glow (send path only):
  // extinguishGlow() needs it when done/fail arrives — the light must not
  // outlive the utterance.
  let glowHost: HTMLElement | null = null
  let chipCancel: HTMLElement | null = null
  let chipVoice: HTMLElement | null = null
  let chipEdit: HTMLElement | null = null
  // Magnet centers measured once per mount (chips never move after that):
  // the proximity math must not force a layout read at pointer rate.
  const centers = new Map<HTMLElement, { x: number; y: number }>()
  let rafID = 0

  const removeListeners = (): void => {
    document.removeEventListener('pointermove', onMove)
    document.removeEventListener('pointerup', onUp)
    document.removeEventListener('pointercancel', onCancel)
  }

  const stopRaf = (): void => {
    if (rafID) {
      window.cancelAnimationFrame(rafID)
      rafID = 0
    }
  }

  // The smoke dies on the first sign of intent — any targeting slide or the
  // first words (the only rule, 12-16 ruling). Destroy the GL context: the
  // aura owns webgl resources, one leaked per hold adds up (the resident-
  // canvas experiment was rolled back — lifecycle clarity won).
  const killSmoke = (): void => {
    stopRaf()
    aura?.destroy()
    aura = null
    auraEl?.remove()
    auraEl = null
  }

  // Bar phases: the dictation bar IS the full glass card (the translucent
  // soft base was unreadable on the device); slides only add the armed tint.
  // First materialization paints at ball geometry once so the grow
  // transition runs from it.
  const setBar = (mode: 'off' | 'on'): void => {
    if (barMode === mode || !barEl) return
    barMode = mode
    if (mode === 'off') {
      barEl.classList.remove('vh-on', 'vh-grown')
      return
    }
    barEl.classList.add('vh-on')
    barEl.classList.remove('vh-grown')
    requestAnimationFrame(() =>
      requestAnimationFrame(() => {
        if (barMode !== 'off') barEl?.classList.add('vh-grown')
      }),
    )
  }

  // Light out = words home: called from removeRoot (every exit passes it),
  // the same frame done lands or the hold fails. 200ms fade so the
  // extinguish reads as a deliberate answer, not a flicker.
  const extinguishGlow = (): void => {
    const host = glowHost
    glowHost = null
    if (!host) return
    host.classList.remove('vh-card-glow', 'vh-card-breathe')
    host.classList.add('vh-card-glow-off')
    const drop = (): void => host.classList.remove('vh-card-glow-off')
    host.addEventListener('animationend', drop, { once: true })
    setTimeout(drop, 260)
  }

  const removeRoot = (): void => {
    rootEl?.remove()
    rootEl = null
    barEl = null
    barTextEl = null
    chipCancel = null
    chipVoice = null
    chipEdit = null
    centers.clear()
    extinguishGlow()
    document.body.classList.remove('vh-hold-live')
  }

  // Teardown-class dismissal: instant (demo parity). The fade is reserved
  // for the done path, where the frozen text must stay readable while the
  // send/edit happens underneath.
  const dismissNow = (): void => {
    killSmoke()
    removeListeners()
    removeRoot()
  }

  // Visual-only dismissal: the stage goes now, but the hold stays active —
  // the done frame still lands on finishWithText. The edit release uses it:
  // the text's destination (the input box) is right below the finger, so
  // keeping the armed chips frozen mid-air during the stop wait reads as a
  // pop (2026-12-16 device report).
  const dismissStage = (): void => {
    killSmoke()
    removeRoot()
  }

  // One loop: the smoke (throttled ~30fps, voice brightens the swirl) —
  // it lives only until the first sign of intent (killSmoke stops it).
  const tick = (): void => {
    if (!isActive) return
    const rms = deps.level()
    // Any audio event swaps the stage immediately (12-16 ruling): the
    // voice/noise discrimination belongs to the server's VAD — no client
    // confirmation gate, the lowest possible swap latency.
    if (rms > BALL_ACTIVE_RMS) {
      if (!auraLive) {
        auraLive = true
        auraEl?.setAttribute('data-state', 'listen')
      }
      killSmoke()
      setBar('on')
    }
    if (aura && auraEl) {
      const now = performance.now()
      if (now - lastAuraFrame >= 33) {
        lastAuraFrame = now
        // Always the listening params: at this canvas size the idle state's
        // scale-0.2 field is a barely visible speck (2026-12-16 device
        // report); listening's brightness pulse reads as "waiting".
        aura.frame(now, 'listen', rms)
      }
    }
    // The smoke is detached once intent fired: the loop has nothing left to
    // drive — end it instead of drawing into a detached canvas forever.
    if (!auraEl?.isConnected) return
    rafID = requestAnimationFrame(tick)
  }

  const doCancel = (): void => {
    if (!isActive) return
    isActive = false
    armed = null
    text = ''
    deps.teardown()
    dismissNow()
  }

  const settleRelease = (): void => {
    // Gesture is over regardless of the outcome.
    origin = null
    removeListeners()
    // Empty means NO sound was ever heard — a hold on true silence. Sound
    // heard (auraLive) with no words decoded yet is a fast-speech release:
    // the buffered audio is still on the server, and the stop frame
    // triggers the final decode that lands it with done. The silence
    // discard applies to an UNARMED release only: an armed-voice slide is
    // explicit intent — no words and no sound must still open the face
    // (the old `||` short-circuit swallowed it into the discard).
    if (armed === 'cancel') {
      doCancel()
      return
    }
    if (armed === null && !auraLive && text === '') {
      doCancel()
      return
    }
    // Backstop for a mid-hold config flip: a tts-off release must not strand
    // the hold on a face that cannot speak; it settles as plain dictation.
    if (armed === 'voice' && deps.voicePageAvailable()) {
      doCancel()
      deps.openVoicePage()
      return
    }
    if (armed === 'edit') dismissStage()
    else {
      if (rootEl) rootEl.classList.add('vh-sending')
      // Waiting-for-done dots: three bouncing points on the input card —
      // the final pass is still generating. They mount at the release
      // frame (CSS-only, no WAAPI) and leave with the card's glow when
      // done lands: dots out, light out, bubble in — one frame.
      const host = document.querySelector('.vh-host-card')
      if (host instanceof HTMLElement) {
        glowHost = host
        // Receipt glow (CSS-only): bloom once, hold (forwards), hand off to
        // the low-amplitude breathe that stays lit until done extinguishes.
        host.classList.add('vh-card-glow')
        const toBreathe = (): void => {
          if (glowHost !== host) return
          host.classList.remove('vh-card-glow')
          host.classList.add('vh-card-breathe')
        }
        host.addEventListener('animationend', toBreathe, { once: true })
        // environments without a CSS animation engine never fire
        // animationend — swap regardless when the bloom is over.
        setTimeout(() => toBreathe(), 1600)
}
      // Minimize choreography (the decode burst gets 1-2s to finish): the
      // text fades early, the shell drops and shrinks toward the input box
      // (window-minimize). transform/opacity only + will-change — the
      // compositor keeps animating through the CPU burst untouched.
      if (barEl && typeof barEl.animate === 'function') {
        const bar = barEl
        // The input card comes back FIRST — the text is returning home, and
        // the receipt glow needs a visible card to play on (it was opacity-0
        // hidden during the hold).
        document.body.classList.remove('vh-hold-live')
        bar.style.willChange = 'transform, opacity'
        const inner = bar.querySelector('.vh-inner') as HTMLElement | null
        inner?.animate([{ opacity: 1 }, { opacity: 0 }], { duration: 260, fill: 'forwards' })
        // Fall, flatten, and dissolve INTO the hidden input card (land on
        // its center — it stays in layout at opacity 0, measurable); the
        // card answers with a single brightness glow as the receipt. Zero
        // new elements on the stage.
        const hr = host?.getBoundingClientRect()
        const landY = hr && hr.height > 0 ? hr.top + hr.height / 2 : window.innerHeight - 50
        const barH = bar.offsetHeight
        const ty = landY - window.innerHeight / 2 - barH / 2
        const drop = bar.animate(
          [
            { transform: 'translate(-50%, -50%) scale(1)', opacity: 1 },
            { transform: `translate(-50%, ${ty.toFixed(1)}px) scale(0.92, 0.06)`, opacity: 0.9, offset: 0.75 },
            { transform: `translate(-50%, ${ty.toFixed(1)}px) scale(0.5, 0.02)`, opacity: 0 },
          ],
          { duration: 640, easing: 'cubic-bezier(0.55, 0, 0.8, 0.5)', fill: 'forwards' },
        )
        if (drop) drop.onfinish = () => bar.remove()
      }
    }
    void deps.stop()
  }

  function onMove(e: PointerEvent): void {
    if (!origin || e.pointerId !== origin.pointerId) return
    const dx = e.clientX - origin.x
    const dy = e.clientY - origin.y
    // Progress rides the total displacement (a diagonal drag toward an icon
    // accumulates too); the dominant axis picks the target — up cancels,
    // horizontal left/right voice/edit. Ties go horizontal: a leftward slide
    // with slight upward drift must reach the phone chip, not be eaten by
    // up=cancel.
    const p = Math.min(1, Math.hypot(dx, dy) / SLIDE_RADIUS_PX)
    const vertical = Math.abs(dy) > Math.abs(dx)
    const side: ArmSide | null = vertical
      ? dy < 0
        ? 'cancel'
        : null
      : dx < 0
        ? 'voice'
        : 'edit'
    // Armed latch: once a target armed, holding or small retractions keep it
    // — a trembling finger must not flip the settlement mid-gesture (the
    // release position decides, and disarm only means well back toward the
    // origin). Without this, a sub-threshold wobble at release silently
    // converts an armed voice-slide into a plain send.
    if (armed !== null && side === armed && p >= 0.5) return
    for (const chip of [chipCancel, chipVoice, chipEdit]) {
      if (chip) {
        chip.style.opacity = ''
        chip.style.transform = ''
        chip.classList.remove('vh-chip-active')
      }
    }
    barEl?.classList.remove('vh-armed-cancel', 'vh-armed-voice', 'vh-armed-edit')
    armed = null
    const chip =
      side === 'cancel' ? chipCancel : side === 'voice' ? chipVoice : side === 'edit' ? chipEdit : null
    const sliding = Math.hypot(dx, dy) > SLIDE_SHOW_BAR_PX
    // The smoke dies on the first sign of intent: any targeting slide.
    if (chip && sliding) killSmoke()
    // Slide targeting drives the center stage: up hides the transcript card
    // (the circle takes its spot); voice/edit keep the card; neutral restores
    // it when words exist.
    // Once voice confirmed, the bar IS the dictation stage: jitter must not
    // toggle it off (that left smoke-gone + bar-gone = a blank screen).
    if (auraLive || text !== '' || sliding) setBar('on')
    else setBar('off')
    // Sub-threshold jitter (touch noise under a still finger) must not
    // reveal anything: the magnet visuals and arming only run on a real
    // slide.
    if (!chip || !sliding) return
    // Magnetic visuals for every target (Telegram drag-to): scale and
    // opacity ride the finger's distance to that circle. Centers are
    // measured once at mount — a per-move getBoundingClientRect would force
    // a synchronous layout read at pointer rate. Arming itself stays on the
    // deterministic slide progress.
    const c = centers.get(chip)
    const dist = Math.hypot(e.clientX - (c?.x ?? 0), e.clientY - (c?.y ?? 0))
    const near = Math.max(0, Math.min(1, 1 - (dist - CIRCLE_NEAR_DIST) / CIRCLE_RAMP_DIST))
    chip.style.opacity = (0.2 + near * 0.8).toFixed(2)
    chip.style.transform = `scale(${(1 + near * 0.5).toFixed(2)})`
    // The voice arm is config-gated: tts-off means the face cannot speak, so
    // the left slide reveals its chip but never latches; the hold stays a
    // fully usable dictation (cancel/edit arms untouched).
    if (
      p >= 1 &&
      (vertical ? Math.abs(dy) : Math.abs(dx)) >= SLIDE_ARM_AXIS_PX &&
      (side !== 'voice' || deps.voicePageAvailable())
    ) {
      chip.classList.add('vh-chip-active')
      chip.style.opacity = '1'
      barEl?.classList.add(
        side === 'cancel' ? 'vh-armed-cancel' : side === 'voice' ? 'vh-armed-voice' : 'vh-armed-edit',
      )
      armed = side
    }
  }

  function onUp(e: PointerEvent): void {
    if (!origin || e.pointerId !== origin.pointerId) return
    settleRelease()
  }

  function onCancel(e: PointerEvent): void {
    if (!origin || e.pointerId !== origin.pointerId) return
    doCancel()
  }

  return {
    begin(pt) {
      if (isActive) return
      isActive = true
      origin = pt
      armed = null
      text = ''
      barMode = 'off'
      auraLive = false
      lastAuraFrame = 0
      // One fixed container carries everything so dismissal is a single
      // remove(); z-index 40 sits under the settings page (z-60) and above
      // content — the same layer the body-level popups use.
      rootEl = createElement('div', 'vh-root')
      rootEl.setAttribute('aria-live', 'polite')
      const overlay = createElement('div', 'vh-overlay')
      // The waiting visual is the voice-page smoke: same WebGL field, 512
      // backing store scaled by CSS, theme read fresh per hold.
      auraEl = document.createElement('canvas')
      auraEl.className = 'vh-aura'
      auraEl.width = VOICE_AURA_SIZE
      auraEl.height = VOICE_AURA_SIZE
      aura = createAuraVisual(auraEl)
      auraEl.setAttribute('data-state', 'idle')
      barEl = createElement('div', 'vh-bar')
      const inner = createElement('span', 'vh-inner')
      barTextEl = createElement('span', 'vh-text')
      const caret = createElement('span', 'vh-caret')
      inner.append(barTextEl, caret)
      barEl.appendChild(inner)
      // The three magnetic targets: invisible at rest, revealed by the
      // finger's approach (cancel ✕ rides just above the side pair).
      chipCancel = createNode('div', {
        className: 'vh-chip vh-chip-cancel',
        attrs: { role: 'button', 'aria-label': t('sttHoldCancel') },
      })
      chipCancel.appendChild(renderIcon('x'))
      chipEdit = createNode('div', {
        className: 'vh-chip vh-chip-edit',
        attrs: { role: 'button', 'aria-label': t('sttHoldEdit') },
      })
      chipEdit.appendChild(renderIcon('pencil'))
      chipVoice = createNode('div', {
        className: 'vh-chip vh-chip-voice',
        attrs: { role: 'button', 'aria-label': t('sttHoldVoice') },
      })
      chipVoice.appendChild(renderIcon('phone'))
      rootEl.append(overlay, auraEl, barEl, chipCancel, chipVoice, chipEdit)
      document.body.appendChild(rootEl)
      // Desktop multi-column confinement: the stylesheet anchors the chips,
      // smoke and bar to the viewport (phone's whole UI IS the chat screen),
      // but a desktop chat column sits between foldable side panels. Measure
      // the column NOW — not cached, the panels move between holds — and pin
      // inline positions inside it. The -1 tolerates a fractional-px scrollbar
      // rounding; scrollbars are globally hidden, so phone measures exactly
      // innerWidth. Stands down when the column spans the viewport (phone) or
      // measures zero (jsdom rects): stylesheet rules.
      const b = deps.overlayBounds?.() ?? null
      if (b && b.width > 0 && b.width < window.innerWidth - 1) {
        auraEl.style.left = `${b.left + b.width / 2}px`
        auraEl.style.top = `${b.top + b.height / 2}px`
        barEl.style.left = `${b.left + b.width / 2}px`
        barEl.style.top = `${b.top + b.height / 2}px`
        chipVoice.style.left = `${b.left + 46}px`
        chipEdit.style.right = `${window.innerWidth - b.right + 46}px`
        chipCancel.style.left = `${b.left + b.width / 2 - 29}px`
      }
      // Magnet centers, measured once post-mount: the chips never move, and
      // a per-move getBoundingClientRect would force layout reads at
      // pointer rate (jsdom's zero rects measure far → dim, matching the
      // pre-fix behavior).
      for (const chip of [chipCancel, chipVoice, chipEdit]) {
        if (chip) {
          const r = chip.getBoundingClientRect()
          centers.set(chip, { x: r.left + r.width / 2, y: r.top + r.height / 2 })
        }
      }
      // Hide the input card for the whole overlay lifetime: the chips replace
      // it at the bottom — the dimmed leftover underneath is duplicate chrome.
      document.body.classList.add('vh-hold-live')
      // The magnetic targets rest fully invisible; the slide reveals them.
      document.addEventListener('pointermove', onMove)
      document.addEventListener('pointerup', onUp)
      document.addEventListener('pointercancel', onCancel)
      rafID = requestAnimationFrame(tick)
    },
    appendDelta(delta) {
      if (!isActive) return
      killSmoke()
      setBar('on')
      text += delta
      if (barTextEl) barTextEl.textContent = text
      // Auto-scroll rides the bottom as text streams in.
      if (barEl) barEl.scrollTop = barEl.scrollHeight
    },
    setPartial(partial) {
      if (!isActive) return
      killSmoke()
      setBar('on')
      text = partial
      if (barTextEl) barTextEl.textContent = text
      // Auto-scroll rides the bottom as text streams in.
      if (barEl) barEl.scrollTop = barEl.scrollHeight
    },
    finishWithText(finalText) {
      if (!isActive) return
      isActive = false
      removeListeners()
      // Exactly once, before the send/edit: clears the dictation
      // pendingStart anchor the error path also clears (chat.ts).
      deps.endUtterance()
      if (armed === 'edit') {
        if (finalText) deps.editIntoBar(finalText)
      } else if (finalText) {
        deps.sendText(finalText)
      }
      // Empty finalText: the held audio was all noise — VAD filtered it and
      // done carried no words. Silence, nothing lands anywhere.
      armed = null
      text = ''
      // Zero-animation send (12-16 ruling, parity with cancel/edit): the
      // stage — already bare (vh-sending) — leaves in one frame. The decode
      // burst behind the stop frame made any fade read as jank.
      killSmoke()
      removeRoot()
    },
    fail(msg) {
      if (!isActive) return
      isActive = false
      armed = null
      text = ''
      deps.status(msg)
      dismissNow()
    },
    cancel() {
      doCancel()
    },
    get active(): boolean {
      return isActive
    },
    get armed(): ArmSide | null {
      return armed
    },
  }
}
