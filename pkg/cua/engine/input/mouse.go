//go:build windows

package input

import (
	"context"
	"fmt"
	"time"
	"unsafe"

	"github.com/liuy/gbot/pkg/cua/engine"
	"github.com/liuy/gbot/pkg/cua/engine/win32"
)

// mouse.go ports input/mouse.rs's foreground rungs: the
// send_click_synthesized_mods_impl ClickMode::Window branch (the only mode
// the port issues), send_wheel_synthesized, and the active drag
// (send_drag_synthesized with activate=true). The PostMessage paths, the
// z-order-only NonActivating/Desktop modes and the synthetic-pen injection
// are not ported. The listed deviations from upstream live in the engine
// package doc.

var procSendInput = user32.NewProc("SendInput")
var procGetCursorPos = user32.NewProc("GetCursorPos")
var procSetCursorPos = user32.NewProc("SetCursorPos")

const (
	inputMouse    = 0
	inputKeyboard = 1

	keyeventfKeyUp = 0x0002

	mouseeventfMove        = 0x0001
	mouseeventfLeftdown    = 0x0002
	mouseeventfLeftup      = 0x0004
	mouseeventfRightdown   = 0x0008
	mouseeventfRightup     = 0x0010
	mouseeventfMiddledown  = 0x0020
	mouseeventfMiddleup    = 0x0040
	mouseeventfAbsolute    = 0x8000
	mouseeventfWheel       = 0x0800
	mouseeventfHwheel      = 0x1000
	mouseeventfVirtualdesk = 0x4000

	wheelDelta = 120

	// clickDeliveryAttempts bounds the self-heal ladder: one dispatch per
	// attempt, so a recovered transient costs at most three clicks at the
	// point (a landed click appends one char in the e2e fixture, so a double
	// land still satisfies the effect growth assertion).
	clickDeliveryAttempts = 3
)

// mouseInput mirrors MOUSEINPUT (amd64: dx,dy int32; mouseData, time uint32;
// dwExtraInfo uintptr). The INPUT union is keyed by the type field; the
// keyboard path (keyboard.go) reuses the same struct with its own payload.
type mouseInput struct {
	Type  uint32
	_     uint32 // union alignment pad
	Mouse mousePayload
}

type mousePayload struct {
	DX, Dy      int32
	MouseData   uint32
	DWFlags     uint32
	Time        uint32
	DWExtraInfo uintptr
}

// keyboardInput mirrors KEYBDINPUT inside INPUT. The union is sized by its
// largest member (MOUSEINPUT, 32 bytes), so sizeof(INPUT) is 40 regardless
// of the payload — SendInput validates cbSize against it and rejects the
// whole batch with ERROR_INVALID_PARAMETER when the caller passes a
// KEYBDINPUT-sized 32 (the keyboard-only 0-inserted signature).
type keyboardInput struct {
	Type uint32
	_    uint32
	Key  keyPayload
	_    [8]byte
}

type keyPayload struct {
	WVk         uint16
	WScan       uint16
	DWFlags     uint32
	Time        uint32
	DWExtraInfo uintptr
}

// sendInputs calls the SendInput proc and reports the inserted count.
// The seam is a package-level indirection so tests can count batches
// without a live desktop (upstream calls SendInput directly; the seam is
// the port's test hook, pinned by TestInput_TypeTextBatches).
var sendInputFn = func(events unsafe.Pointer, count int, size uintptr) (int, error) {
	n, _, err := procSendInput.Call(uintptr(count), uintptr(events), size)
	return int(n), err
}

// sendMouseBatch is the syscall seam for pointer-built records: the OS reads
// count INPUT-sized records from the array's base address, and a []*T hands
// it the pointer slots themselves — the decoded records are heap addresses,
// which SendInput counts but never delivers (every verdict counted its
// events while the fixture's Edit never grew), so the records are copied
// into the contiguous value array first.
func sendMouseBatch(events []*mouseInput) (int, error) {
	buf := make([]mouseInput, len(events))
	for i, e := range events {
		buf[i] = *e
	}
	return sendInputFn(unsafe.Pointer(&buf[0]), len(buf), unsafe.Sizeof(mouseInput{}))
}

func sendMouse(events []*mouseInput) bool {
	n, _ := sendMouseBatch(events)
	return n == len(events)
}

// wheelMouseData computes the MOUSEINPUT::mouseData value for `ticks`
// detents. Positive ticks = wheel forward/up (vertical) or right
// (horizontal); the signed count is carried as a two's-complement u32.
func wheelMouseData(ticks int32) uint32 {
	return uint32(wheelDelta * ticks)
}

// cursorStillAtInjectedClick is the restore guard: only warp the cursor
// back when the user has not touched it since the injected click.
func cursorStillAtInjectedClick(x, y, clickX, clickY int32) bool {
	return absDiff(x, clickX) <= 2 && absDiff(y, clickY) <= 2
}

// absDiff computes |a-b| in int64: int32 arithmetic wraps at screen
// extremes (i32::MIN - i32::MAX = 4294967295, not 1), while upstream's
// i32::abs_diff (mouse.rs:830) returns the unsigned difference and never
// overflows.
func absDiff(a, b int32) int64 {
	d := int64(a) - int64(b)
	if d < 0 {
		return -d
	}
	return d
}

func cursorPos() (int32, int32, bool) {
	var pt struct{ X, Y int32 }
	r, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	return pt.X, pt.Y, r != 0
}

func setCursorPos(x, y int32) {
	procSetCursorPos.Call(uintptr(x), uintptr(y))
}

// SendClickSynthesizedActiveMods ports send_click_synthesized_active_mods:
// a SendInput click at screen (sx,sy) after an explicit foreground
// activation of `target` (ClickMode::Window — the port's only route).
// UIPI check → force_foreground_assisted (refusal on failure) →
// capture_foreground_target → SetCursorPos → count× [move,down,up] (80ms
// between) → 120ms settle → cursor restore while it still sits at the
// click → foreground_after_click_matches post-check.
func SendClickSynthesizedActiveMods(target uint64, sx, sy int32, count int, button string) error {
	if target == 0 {
		return fmt.Errorf("invalid target hwnd")
	}
	if msg := PostMessageBlockedByUIPI(target); msg != "" {
		return fmt.Errorf("%s", msg)
	}
	var downFlag, upFlag uint32
	switch button {
	case "right":
		downFlag, upFlag = mouseeventfRightdown, mouseeventfRightup
	case "middle":
		downFlag, upFlag = mouseeventfMiddledown, mouseeventfMiddleup
	default:
		downFlag, upFlag = mouseeventfLeftdown, mouseeventfLeftup
	}
	if count < 1 {
		count = 1
	}

	// Screen pixels → normalized absolute coords spanning the virtual
	// desktop (MOUSEEVENTF_ABSOLUTE | MOUSEEVENTF_VIRTUALDESK); the math is
	// engine.ToVirtualdeskAbsolute (unit-tested cross-platform).
	m := win32.Metrics()
	normX, normY := engine.ToVirtualdeskAbsolute(sx, sy, m.VirtX, m.VirtY, max(m.VirtW, 1), max(m.VirtH, 1))
	moveInput := &mouseInput{Type: inputMouse, Mouse: mousePayload{
		DX: normX, Dy: normY,
		DWFlags: mouseeventfMove | mouseeventfAbsolute | mouseeventfVirtualdesk,
	}}
	downInput := &mouseInput{Type: inputMouse, Mouse: mousePayload{DWFlags: downFlag}}
	upInput := &mouseInput{Type: inputMouse, Mouse: mousePayload{DWFlags: upFlag}}

	err := Do(func() error {
		// Self-heal ladder: each attempt re-fronts (force_foreground_assisted,
		// the loop body's first step), re-probes the point with WindowFromPoint
		// (the reach probe) and re-clicks. A single re-front is not enough:
		// the swap can be beaten between the swap and the dispatch (the
		// taskbar, Shell_TrayWnd, holding the foreground at the post-click
		// read after a verified re-front while every atPoint read still names
		// the Button — contention, not park drift). The last attempt's
		// refusal is returned unchanged after the bound (listed in the engine
		// doc's deviations: upstream dispatches once).
		var lastErr error
		for attempt := 0; attempt < clickDeliveryAttempts; attempt++ {
			sentOK := true
			err := func() error {
				// Save the cursor position so we can restore it.
				prevX, prevY, prevCursorValid := cursorPos()

				// Explicit visible foreground transition; the assist grants the
				// most-recent-input token. Refusal here means no input was sent.
				if !win32.ForceForegroundAssisted(target) {
					actual := win32.ForegroundWindow()
					return fmt.Errorf(
						"foreground_unavailable: Windows did not activate exact target HWND 0x%x "+
							"(actual foreground HWND 0x%x); no mouse input was sent", target, actual)
				}
				ft, ok := win32.CaptureForegroundTarget(target)
				if !ok {
					return fmt.Errorf(
						"foreground_unavailable: exact target HWND 0x%x disappeared before mouse "+
							"input could be sent", target)
				}

				// Delivery ground truth before any dispatch: a SendInput press lands
				// on whatever is topmost at the point, so a point whose hit-test does
				// not name the target process is a swallowed click — the cloaked /
				// phantom-park class (GetWindowRect and the foreground checks pass
				// while the press lands nowhere). A typed refusal beats the
				// swallowed click.
				if h := clickReachRead(sx, sy); !clickReachOwnerMatches(ft.PID, h) {
					probePID, probeOK := clickReachOwner(h)
					return fmt.Errorf(
						"click target not reachable at (%d,%d): %s — no mouse input was sent. "+
							"Move or restore the target window onto a hit-testable spot and retry.",
						sx, sy, clickPointOwnerLabel(h, probePID, probeOK))
				}

				// Move the cursor so the OS hover state matches before the click; the
				// MOUSEEVENTF_MOVE record ensures Chromium's input filter sees a
				// coordinated move event.
				setCursorPos(sx, sy)

				for i := 0; i < count; i++ {
					// Only the move record carries absolute coordinates. Button-only
					// records act at the current pointer position; adding ABSOLUTE to
					// them can prevent retained-mode controls from seeing the press.
					if !sendMouse([]*mouseInput{moveInput, downInput, upInput}) {
						sentOK = false
						break
					}
					if i+1 < count {
						time.Sleep(80 * time.Millisecond)
					}
				}

				// Let the target process mouse-up before the cursor restore: retained
				// frameworks establish capture/focus on mouse-down and can lose the
				// click if the cursor warps away while queued messages dispatch.
				time.Sleep(120 * time.Millisecond)

				// Restore our injected movement, but leave a later user/app move alone.
				if prevCursorValid {
					if cx, cy, ok := cursorPos(); ok && cursorStillAtInjectedClick(cx, cy, sx, sy) {
						setCursorPos(prevX, prevY)
					}
				}
				if !sentOK {
					return fmt.Errorf(
						"SendInput inserted fewer modifier or mouse events than expected for the " +
							"foreground click.")
				}
				if !foregroundAfterClickOK(ft) {
					return fmt.Errorf(
						"foreground_unavailable: exact target HWND 0x%x or a verified same-process "+
							"post-action window was not foreground after the click "+
							"(actual foreground HWND 0x%x)", target, win32.ForegroundWindow())
				}
				return nil
			}()
			if err == nil {
				return nil
			}
			lastErr = err
		}
		return lastErr
	})
	return err
}

// The post-click verification reads are seams (sendInputFn's pattern): the
// retry loop is pinned by TestInput_ClickForegroundRetry without a live
// desktop.
var (
	fgAfterClickRead  = win32.ForegroundWindow
	fgAfterClickMatch = win32.ForegroundAfterClickMatches
)

// foregroundAfterClickOK re-reads the foreground relation up to 3 × 300ms
// before refusing: the OS foreground swap can lag the injected mouse-up, and
// a single read turns that lag into a false refusal (the terminal running
// the tests was read as foreground across the swap). A real theft still
// refuses — the re-reads absorb swap latency, they never re-activate.
func foregroundAfterClickOK(ft *win32.ForegroundTarget) bool {
	for i := 0; i < 3; i++ {
		if i > 0 {
			time.Sleep(300 * time.Millisecond) // REAL-TIME: bounded wait between re-reads
		}
		if fgAfterClickMatch(ft, fgAfterClickRead()) {
			return true
		}
	}
	return false
}

// clickReachRead / clickReachOwner are the reachability probe seams
// (fgAfterClickRead's pattern): pinned by TestInput_ClickTargetNotReachableRefused
// without a live desktop.
var (
	clickReachRead  = win32.WindowFromPoint
	clickReachOwner = win32.WindowOwnerPID
	clickReachRoot  = win32.RootWindow
)

// clickReachOwnerMatches accepts only the target's own pid, judged on the
// hit window's top-level ancestor: WindowFromPoint answers child windows and
// a WebView2 host's Chrome_RenderWidgetHostHWND lives in the renderer
// process (msedgewebview2.exe), a different pid from the target app — the
// wails dogfood class (upstream click.rs GA_ROOT).
func clickReachOwnerMatches(targetPID uint32, h uint64) bool {
	if root, ok := clickReachRoot(h); ok {
		h = root
	}
	pid, ok := clickReachOwner(h)
	return ok && pid == targetPID
}

// clickPointOwnerLabel names what the hit-test found instead of the target.
func clickPointOwnerLabel(h uint64, pid uint32, ok bool) string {
	if !ok {
		return "no window is hit-testable there (the target may be cloaked or parked on an unreachable desktop area)"
	}
	return fmt.Sprintf("the topmost window there is hwnd 0x%x (pid %d, class %q)",
		h, pid, win32.WindowClassName(h))
}

// SendDragSynthesizedActiveMods ports send_drag_synthesized_active (mouse.rs
// send_drag_synthesized_impl with activate=true): a coordinate-routed
// SendInput drag — move+press at (sxFrom, syFrom), steps interpolated moves
// along the straight line, release at (sxTo, syTo) — with the click path's
// delivery gates in place of upstream's own: force_foreground_assisted,
// capture_foreground_target, and the WindowFromPoint/GA_ROOT reach probe on
// the start point (upstream polls target_visible_at_point for 150 ms and
// judges its hit on root identity; the pid check answers the common
// occluders but lets a same-process different-root window through, and the
// click port already standardized on the probe seams). A gate refusal happens
// before any input; a failed activation or a foreign-owned start point
// sends nothing. Modifiers are held through the system input queue from
// before the press until after the release (targets that poll GetKeyState
// during their drag handler see a modified drag). Upstream dispatches once
// — no retry ladder is applied. The caller owns any later foreground
// restore.
func SendDragSynthesizedActiveMods(ctx context.Context, target uint64, sxFrom, syFrom, sxTo, syTo int32, durationMs, steps int, button string, modifiers []string) error {
	if target == 0 {
		return fmt.Errorf("invalid target hwnd")
	}
	if msg := PostMessageBlockedByUIPI(target); msg != "" {
		return fmt.Errorf("%s", msg)
	}
	var downFlag, upFlag uint32
	switch button {
	case "right":
		downFlag, upFlag = mouseeventfRightdown, mouseeventfRightup
	case "middle":
		downFlag, upFlag = mouseeventfMiddledown, mouseeventfMiddleup
	default:
		downFlag, upFlag = mouseeventfLeftdown, mouseeventfLeftup
	}
	steps = max(steps, 1)
	// Upstream: step_delay_ms = duration/steps when steps > 1, else 0.
	stepDelay := time.Duration(0)
	if steps > 1 {
		stepDelay = time.Duration(durationMs/steps) * time.Millisecond
	}

	// Same VIRTUALDESK normalization as the click path.
	m := win32.Metrics()
	norm := func(sx, sy int32) (int32, int32) {
		return engine.ToVirtualdeskAbsolute(sx, sy, m.VirtX, m.VirtY, max(m.VirtW, 1), max(m.VirtH, 1))
	}
	makeInput := func(dx, dy int32, flags uint32) *mouseInput {
		return &mouseInput{Type: inputMouse, Mouse: mousePayload{
			DX: dx, Dy: dy,
			DWFlags: flags | mouseeventfAbsolute | mouseeventfVirtualdesk,
		}}
	}
	modDowns, modUps := modifierHoldInputs(modifiers)

	return Do(func() error {
		prevX, prevY, prevCursorValid := cursorPos()

		// Gate 1: explicit visible foreground transition; refusal here means
		// no input was sent.
		if !win32.ForceForegroundAssisted(target) {
			actual := win32.ForegroundWindow()
			return fmt.Errorf(
				"foreground_unavailable: Windows did not activate exact target HWND 0x%x "+
					"(actual foreground HWND 0x%x); no mouse input was sent", target, actual)
		}
		ft, ok := win32.CaptureForegroundTarget(target)
		if !ok {
			return fmt.Errorf(
				"foreground_unavailable: exact target HWND 0x%x disappeared before mouse "+
					"input could be sent", target)
		}
		// Gate 2: the press lands on whatever is topmost at the start point —
		// a point whose hit-test does not name the target process would drag
		// the wrong window (the same delivery ground truth the click probes).
		if h := clickReachRead(sxFrom, syFrom); !clickReachOwnerMatches(ft.PID, h) {
			probePID, probeOK := clickReachOwner(h)
			return fmt.Errorf(
				"drag start not reachable at (%d,%d): %s — no mouse input was sent. "+
					"Move or restore the target window onto a hit-testable spot and retry.",
				sxFrom, syFrom, clickPointOwnerLabel(h, probePID, probeOK))
		}

		// The held modifiers' release retries once like upstream, so a
		// partially inserted release does not leave system key state held.
		releaseModifiers := func() bool {
			if len(modUps) == 0 {
				return true
			}
			if n, _ := sendKeyboardBatch(modUps); n == len(modUps) {
				return true
			}
			n, _ := sendKeyboardBatch(modUps)
			return n == len(modUps)
		}
		// The cursor goes back to where the drag found it — but a cursor
		// whose button may still be held must stay where it is (moving it
		// would continue the drag), hence the released condition.
		restoreCursor := func(released bool) {
			if released && prevCursorValid {
				setCursorPos(prevX, prevY)
			}
		}

		// 0. Hold the modifiers before the press.
		if len(modDowns) > 0 {
			sent, _ := sendKeyboardBatch(modDowns)
			if sent != len(modDowns) {
				releaseModifiers()
				// Upstream restores here too; the cursor has not moved yet, so
				// the restore puts it back where it already is — kept for the
				// line-for-line shape, not for effect.
				restoreCursor(true)
				return fmt.Errorf(
					"SendInput inserted %d/%d modifier key presses; no mouse input was sent",
					sent, len(modDowns))
			}
			time.Sleep(5 * time.Millisecond)
		}

		// 1. Move + press at the start of the drag. Records insert in order,
		// so a short prelude never pressed the button.
		nfx, nfy := norm(sxFrom, syFrom)
		setCursorPos(sxFrom, syFrom)
		prelude := []*mouseInput{
			makeInput(nfx, nfy, mouseeventfMove),
			makeInput(nfx, nfy, downFlag),
		}
		sent, _ := sendMouseBatch(prelude)
		if sent != len(prelude) {
			releaseModifiers()
			restoreCursor(true)
			return fmt.Errorf("SendInput drag-prelude inserted %d/%d events", sent, len(prelude))
		}

		// 2. Interpolate the path: SetCursorPos + MOUSEEVENTF_MOVE in
		// lockstep, so the visible cursor and the system input queue track
		// the same path (WPF's drag handler watches GetKeyState per move).
		// A budget that expires mid-path stops the interpolation but falls
		// through to the release below — an abort that left the button held
		// would wedge the desktop pointer state.
		movesOK := true
		budgetExpired := false
		moved := 0
		cursorAtX, cursorAtY := sxFrom, syFrom
		for i := 1; i <= steps; i++ {
			if ctx.Err() != nil {
				budgetExpired = true
				moved = i - 1
				break
			}
			x, y := engine.DragPathPoint(sxFrom, syFrom, sxTo, syTo, i, steps)
			nx, ny := norm(x, y)
			setCursorPos(x, y)
			cursorAtX, cursorAtY = x, y
			if !sendMouse([]*mouseInput{makeInput(nx, ny, mouseeventfMove)}) {
				movesOK = false
				break
			}
			if stepDelay > 0 {
				time.Sleep(stepDelay) // REAL-TIME: the wall-clock path duration is the contract
			}
		}

		// 3. Release at the end. The button is held here, so always attempt
		// the release; the second attempt is the best-effort recovery.
		ntx, nty := norm(sxTo, syTo)
		release := []*mouseInput{makeInput(ntx, nty, upFlag)}
		releasedN, _ := sendMouseBatch(release)
		released := releasedN == 1
		if !released {
			n, _ := sendMouseBatch(release)
			released = n == 1
		}

		// Brief settle so a target sampling live key state on the release
		// still sees the modifiers held; then release them and put the
		// cursor back.
		time.Sleep(40 * time.Millisecond)
		modsReleased := releaseModifiers()
		restoreCursor(released)

		if !released {
			return fmt.Errorf(
				"SendInput did not insert the drag's button release after a retry; the "+
					"button may still be held at screen (%d,%d), so the cursor was left there.",
				cursorAtX, cursorAtY)
		}
		if !modsReleased {
			return fmt.Errorf(
				"SendInput did not insert the drag's modifier key releases after a retry; " +
					"modifier keys may still be held.")
		}
		if !movesOK {
			return fmt.Errorf(
				"SendInput inserted fewer drag moves than expected; the button was released.")
		}
		if budgetExpired {
			return fmt.Errorf(
				"moved %d of %d drag steps before the budget expired; the held button was released",
				moved, steps)
		}
		return nil
	})
}

// SendWheelSynthesized ports send_wheel_synthesized: one mouse-wheel event
// at screen (sx,sy). The OS routes wheel input to the window under the
// cursor, so SetCursorPos places the wheel on the target first; no
// foreground swap. The cursor is restored afterwards.
func SendWheelSynthesized(sx, sy int32, ticks int32, horizontal bool) error {
	flag := uint32(mouseeventfWheel)
	if horizontal {
		flag = mouseeventfHwheel
	}
	wheelInput := &mouseInput{Type: inputMouse, Mouse: mousePayload{
		MouseData: wheelMouseData(ticks),
		DWFlags:   flag,
	}}
	return Do(func() error {
		prevX, prevY, _ := cursorPos()

		setCursorPos(sx, sy)

		if !sendMouse([]*mouseInput{wheelInput}) {
			setCursorPos(prevX, prevY)
			return fmt.Errorf("SendInput inserted 0/1 wheel events")
		}

		time.Sleep(20 * time.Millisecond)
		setCursorPos(prevX, prevY)
		return nil
	})
}
