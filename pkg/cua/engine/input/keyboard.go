//go:build windows

package input

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unsafe"

	"github.com/liuy/gbot/pkg/cua/engine"
	"github.com/liuy/gbot/pkg/cua/engine/win32"
	"golang.org/x/sys/windows"
)

// keyboard.go ports input/keyboard.rs's foreground rungs:
// send_key_synthesized_after_focus, send_text_synthesized_paced_after_focus
// (the attached/batch branch minus the drain sentinel — the port settles a
// fixed 40ms instead) and with_confirmed_foreground (minus
// InputQueueAttachment). The PostMessage paths and TypingTurn bookkeeping
// are not ported. The listed deviations from upstream live in the engine
// package doc.

var (
	user32                 = windows.NewLazySystemDLL("user32.dll")
	procMapVirtualKeyW     = user32.NewProc("MapVirtualKeyW")
	procMapVirtualKeyExW   = user32.NewProc("MapVirtualKeyExW")
	procVkKeyScanW         = user32.NewProc("VkKeyScanW")
	procVkKeyScanExW       = user32.NewProc("VkKeyScanExW")
	procGetKeyboardLayout  = user32.NewProc("GetKeyboardLayout")
	procGetGUIThreadInfo   = user32.NewProc("GetGUIThreadInfo")
	procGetWindowThreadPID = user32.NewProc("GetWindowThreadProcessId")
	procGetWindowTextW     = user32.NewProc("GetWindowTextW")
)

// Virtual-key codes (winuser.h) the port names by key string.
const (
	vkCancel   = 0x03
	vkBack     = 0x08
	vkTab      = 0x09
	vkReturn   = 0x0D
	vkShift    = 0x10
	vkControl  = 0x11
	vkMenu     = 0x12
	vkCapital  = 0x14
	vkEscape   = 0x1B
	vkSpace    = 0x20
	vkPrior    = 0x21
	vkNext     = 0x22
	vkEnd      = 0x23
	vkHome     = 0x24
	vkLeft     = 0x25
	vkUp       = 0x26
	vkRight    = 0x27
	vkDown     = 0x28
	vkInsert   = 0x2D
	vkDelete   = 0x2E
	vkLWin     = 0x5B
	vkRWin     = 0x5C
	vkNumlock  = 0x90
	vkSnapshot = 0x2C
	vkF1       = 0x70
)

const (
	keyeventfExtendedkey = 0x1
	keyeventfUnicode     = 0x4
	keyeventfScancode    = 0x8

	mapvkVKToVSC = 0
)

// guiThreadInfo mirrors GUITHREADINFO (winuser.h, amd64 = 72 bytes: cbSize +
// flags + 6 HWNDs + rcCaret). rcCaret is never read but must be declared:
// GetGUIThreadInfo validates cbSize against the kernel's struct, and a
// 56-byte copy (rcCaret missing) made every call fail, so the activation
// gate's queue readout (hwndActive/hwndFocus) stayed 0 and every transaction
// fell through to the WM_NULL / assist rungs (guest 2026-12-08).
type guiThreadInfo struct {
	CBSize        uint32
	Flags         uint32
	HwndActive    uintptr
	HwndFocus     uintptr
	HwndCapture   uintptr
	HwndMenuOwner uintptr
	HwndMoveSize  uintptr
	HwndCaret     uintptr
	RcCaret       rect
}

// rect is the Win32 RECT as GUITHREADINFO embeds it.
type rect struct{ Left, Top, Right, Bottom int32 }

func sendKeyboard(events []*keyboardInput) bool {
	if len(events) == 0 {
		return true
	}
	n, _ := sendKeyboardBatch(events)
	return n == len(events)
}

// sendKeyboardBatch is sendMouseBatch's keyboard twin: []*T's base address
// points at the pointer slots, not the records, so the batch is repacked
// into the contiguous value array the syscall expects (see sendMouseBatch).
func sendKeyboardBatch(events []*keyboardInput) (int, error) {
	buf := make([]keyboardInput, len(events))
	for i, e := range events {
		buf[i] = *e
	}
	return sendInputFn(unsafe.Pointer(&buf[0]), len(buf), unsafe.Sizeof(keyboardInput{}))
}

// The partial-insert remedy's grant and foreground re-confirm are seams
// (sendInputFn's pattern): pinned by TestInput_TypeTextPartialInsertResend
// without injecting input into the desktop.
var (
	grantInputToken = win32.GrantInputToken
	fgTailMatch     = win32.ForegroundMatchesTargetOrOwnedWindow
)

// unicodeKeyInput builds one KEYEVENTF_UNICODE record for one UTF-16 code
// unit (wVk=0, wScan=code unit) so every codepoint lands regardless of
// keyboard layout.
func unicodeKeyInput(unit uint16, up bool) *keyboardInput {
	flags := uint32(keyeventfUnicode)
	if up {
		flags |= keyeventfKeyUp
	}
	return &keyboardInput{Type: inputKeyboard, Key: keyPayload{WScan: unit, DWFlags: flags}}
}

// keyInput builds one keyboard record for vk with its scancode (and the
// EXTENDEDKEY flag where applicable) so the target sees a hardware-like
// keystroke.
func keyInput(vk uint16, up bool) *keyboardInput {
	scan, _, _ := procMapVirtualKeyW.Call(uintptr(vk), mapvkVKToVSC)
	return scannedKeyInput(vk, uint32(scan), up)
}

func scannedKeyInput(vk uint16, scan uint32, up bool) *keyboardInput {
	var flags uint32
	// Scancode is more reliable than VK for some apps. EXTENDEDKEY makes
	// arrow / nav / right-side modifier keys work correctly.
	if scan != 0 {
		flags |= keyeventfScancode
	}
	if isExtended(vk) {
		flags |= keyeventfExtendedkey
	}
	if up {
		flags |= keyeventfKeyUp
	}
	wvk := vk
	if scan != 0 {
		wvk = 0
	}
	return &keyboardInput{Type: inputKeyboard, Key: keyPayload{
		WVk: wvk, WScan: uint16(scan), DWFlags: flags,
	}}
}

// modifierVK maps a modifier name to its virtual key; unknown names return 0.
func modifierVK(name string) uint16 {
	switch strings.ToLower(name) {
	case "ctrl", "control":
		return vkControl
	case "shift":
		return vkShift
	case "alt", "menu", "option":
		return vkMenu
	case "win", "meta", "windows", "cmd", "command":
		return vkLWin
	}
	return 0
}

func isExtended(vk uint16) bool {
	switch vk {
	case vkDelete, vkInsert, vkHome, vkEnd, vkPrior, vkNext,
		vkUp, vkDown, vkLeft, vkRight, 0xA3 /*VK_RCONTROL*/, 0xA5, /*VK_RMENU*/
		vkLWin, vkRWin, vkNumlock, vkSnapshot:
		return true
	}
	return false
}

// modifierHoldInputs ports keyboard.rs modifier_hold_inputs: one down
// record per named modifier in order, the releases the mirror image
// (reversed), so a chord comes off the keys in the opposite order it went
// on. Unknown names drop out of both lists.
func modifierHoldInputs(mods []string) (downs, ups []*keyboardInput) {
	var vks []uint16
	for _, m := range mods {
		if vk := modifierVK(m); vk != 0 {
			vks = append(vks, vk)
		}
	}
	for _, vk := range vks {
		downs = append(downs, keyInput(vk, false))
	}
	for i := len(vks) - 1; i >= 0; i-- {
		ups = append(ups, keyInput(vks[i], true))
	}
	return downs, ups
}

// keyNameToVK ports key_name_to_vk: Windows reserves the ASCII values as the
// virtual-key codes for A-Z and 0-9, so the alphanumeric vocabulary resolves
// directly (no dependence on the calling thread's layout); everything else
// is the documented name table, falling through to VkKeyScanW for a single
// printable character.
func keyNameToVK(key string) (uint16, error) {
	if vk := engine.AsciiAlphanumericVirtualKeyCode(key); vk != 0 {
		return vk, nil
	}
	switch strings.ToLower(key) {
	case "enter", "return":
		return vkReturn, nil
	case "tab":
		return vkTab, nil
	case "escape", "esc":
		return vkEscape, nil
	case "space", " ":
		return vkSpace, nil
	case "backspace":
		return vkBack, nil
	case "delete", "del":
		return vkDelete, nil
	case "insert", "ins":
		return vkInsert, nil
	case "home":
		return vkHome, nil
	case "end":
		return vkEnd, nil
	case "pageup", "pgup":
		return vkPrior, nil
	case "pagedown", "pgdn":
		return vkNext, nil
	case "up":
		return vkUp, nil
	case "down":
		return vkDown, nil
	case "left":
		return vkLeft, nil
	case "right":
		return vkRight, nil
	case "f1":
		return vkF1, nil
	case "f2":
		return vkF1 + 1, nil
	case "f3":
		return vkF1 + 2, nil
	case "f4":
		return vkF1 + 3, nil
	case "f5":
		return vkF1 + 4, nil
	case "f6":
		return vkF1 + 5, nil
	case "f7":
		return vkF1 + 6, nil
	case "f8":
		return vkF1 + 7, nil
	case "f9":
		return vkF1 + 8, nil
	case "f10":
		return vkF1 + 9, nil
	case "f11":
		return vkF1 + 10, nil
	case "f12":
		return vkF1 + 11, nil
	case "ctrl", "control":
		return vkControl, nil
	case "shift":
		return vkShift, nil
	case "alt":
		return vkMenu, nil
	case "win", "windows", "meta", "command", "cmd":
		return vkLWin, nil
	case "capslock":
		return vkCapital, nil
	case "numlock":
		return vkNumlock, nil
	}
	// Single printable character: VkKeyScanW returns the VK in its low byte.
	for _, ch := range key {
		vkScan, _, _ := procVkKeyScanW.Call(uintptr(uint16(ch)))
		if int16(vkScan) == -1 {
			return 0, fmt.Errorf("Unknown key: %s", key)
		}
		return uint16(vkScan & 0xFF), nil
	}
	return 0, fmt.Errorf("Empty key name")
}

// press is one key press resolved for one target window.
type press struct {
	vk, scan uint32
	// text is set when the target's layout cannot type the character with
	// one unshifted key; it goes through the Unicode text path instead.
	text   rune
	isText bool
}

// resolvePress ports resolve_press: a single printable character with no
// modifiers must type that character, so it resolves on the target thread's
// keyboard layout (on Thai Kedmanee VK_3 types '-', on AZERTY '3' needs
// Shift). Named keys and chords stay on their virtual keys. Letter names
// are case-insensitive: "A" types what "a" types and adds no Shift.
func resolvePress(target uint64, key string, mods []string) (press, error) {
	runes := []rune(key)
	if len(runes) == 1 && len(mods) == 0 && !isControl(runes[0]) {
		ch := []rune(strings.ToLower(string(runes[0])))[0]
		var pid uint32
		tid, _, _ := procGetWindowThreadPID.Call(uintptr(target), uintptr(unsafe.Pointer(&pid)))
		hkl, _, _ := procGetKeyboardLayout.Call(tid)
		vkScan, _, _ := procVkKeyScanExW.Call(uintptr(uint16(ch)), hkl)
		if vk, ok := engine.UnshiftedLayoutKey(int16(vkScan)); ok {
			scan, _, _ := procMapVirtualKeyExW.Call(uintptr(vk), mapvkVKToVSC, hkl)
			return press{vk: uint32(vk), scan: uint32(scan)}, nil
		}
		return press{text: ch, isText: true}, nil
	}
	vk, err := keyNameToVK(key)
	if err != nil {
		return press{}, err
	}
	scan, _, _ := procMapVirtualKeyW.Call(uintptr(vk), mapvkVKToVSC)
	return press{vk: uint32(vk), scan: uint32(scan)}, nil
}

func isControl(r rune) bool {
	return r < 0x20 || r == 0x7F
}

// ── foreground-confirmed transactions ────────────────────────────────────────

// waitForExactForeground polls until `target` is the foreground window.
func waitForExactForeground(target uint64, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if win32.ForegroundWindow() == target {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// guiThreadActiveAndFocus reads the active and focus HWNDs of `hwnd`'s GUI
// thread, as that thread's own input queue records them.
func guiThreadActiveAndFocus(hwnd uint64) (active, focus uint64, ok bool) {
	tid, _, _ := procGetWindowThreadPID.Call(uintptr(hwnd))
	if tid == 0 {
		return 0, 0, false
	}
	var info guiThreadInfo
	info.CBSize = uint32(unsafe.Sizeof(info))
	if r, _, _ := procGetGUIThreadInfo.Call(tid, uintptr(unsafe.Pointer(&info))); r == 0 {
		return 0, 0, false
	}
	return uint64(info.HwndActive), uint64(info.HwndFocus), true
}

// threadActivationProcessed reports whether `foreground`'s thread has
// processed its own activation. GetForegroundWindow changes the moment
// SetForegroundWindow succeeds, but the target thread only becomes active
// when it reads the activation event Windows queued for it; attaching before
// that hands the pending activation, and every key routed by it, to the
// attached driver thread (upstream cua#8543).
func threadActivationProcessed(foreground uint64) bool {
	active, _, ok := guiThreadActiveAndFocus(foreground)
	return ok && active == foreground
}

func waitForThreadActivation(foreground uint64, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if threadActivationProcessed(foreground) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitForForegroundActivation polls `budget` for `gateWindow`'s thread to
// join the foreground input queue; on a timeout it applies the click
// ladder's AttachThreadInput focus assist while the window still holds the
// foreground (GetForegroundWindow can name the target while its queue's
// active/focus are still 0) and re-checks bounded (activationAssistChecks ×
// activationAssistCheckTimeout). False = still unsettled: the caller
// refuses and no input is sent.
func waitForForegroundActivation(gateWindow uint64, budget time.Duration) bool {
	if waitForThreadActivation(gateWindow, budget) {
		return true
	}
	for i := 0; i < activationAssistChecks; i++ {
		active, _, readable := guiThreadActiveAndFocus(gateWindow)
		switch gateDecisionFor(win32.ForegroundWindow(), gateWindow, active, readable) {
		case gateSettled:
			return true
		case gateRefuse:
			return false
		}
		// The queue readout can stay 0 forever while the thread is healthy:
		// an answered WM_NULL proves the activation nudge drained (the
		// canonical readiness signal — Raymond Chen, oldnewthing 20161118)
		// and delivery is safe to proceed.
		if win32.ThreadPumpsPending(gateWindow, 200) {
			return true
		}
		if !win32.AssistThreadFocus(gateWindow) {
			return false
		}
		if waitForThreadActivation(gateWindow, activationAssistCheckTimeout) {
			return true
		}
	}
	return false
}

func activationNotProcessedError(target, foreground uint64, operation string) error {
	active, focus, _ := guiThreadActiveAndFocus(foreground)
	return fmt.Errorf(
		"foreground_unavailable: HWND 0x%x is foreground for %s but its thread did "+
			"not process the activation within 500 ms (its queue's active HWND 0x%x, focus HWND "+
			"0x%x); no input was sent. Target HWND 0x%x.",
		foreground, operation, active, focus, target)
}

func foreignForegroundError(actual uint64, detail string) error {
	return fmt.Errorf(
		"foreign window holds the foreground: %s; %s Nothing was retried; the "+
			"foreground owner must be closed or dismissed before the rest can be sent.",
		windowLabel(actual), detail)
}

// windowLabel names a window as `<title> (<process>)` so a refusal says
// which foreign window, such as a system modal, holds the foreground.
func windowLabel(hwnd uint64) string {
	if hwnd == 0 {
		return "no foreground window"
	}
	const bufLen = 256
	buf := make([]uint16, bufLen)
	var pid uint32
	tid, _, _ := procGetWindowThreadPID.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&pid)))
	n, _, _ := procGetWindowTextW.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&buf[0])), bufLen)
	title := windows.UTF16ToString(buf[:n])
	exe := "unknown process"
	if tid != 0 && pid != 0 {
		if path := win32.OwningExePath(pid); path != "" {
			exe = engine.ExeBasenameOf(path)
		}
	}
	return fmt.Sprintf("%s (%s)", title, exe)
}

// withConfirmedForeground ports with_confirmed_foreground: run one
// system-queue input transaction while `target` (or a live visible
// same-process window whose owner chain reaches it) is foreground, with the
// caller's focus step between exact activation and the input. The body's
// error propagates without restoring (upstream keeps the foreground on a
// failed turn); the early refusals below restore the previous foreground.
// The InputQueueAttachment drain confirmation is not ported — a fixed 40ms
// settle after the body replaces it.
func withConfirmedForeground(target uint64, operation string, focus func() error, body func(ft *win32.ForegroundTarget) error) error {
	previous := win32.ForegroundWindow()
	restore := func() {
		if previous != 0 && previous != target {
			win32.SetForegroundWindow(previous)
		}
	}
	_ = win32.ForceForegroundAssisted(target)
	if !waitForExactForeground(target, 500*time.Millisecond) {
		actual := win32.ForegroundWindow()
		restore()
		return fmt.Errorf(
			"foreground_unavailable: Windows did not confirm exact target HWND 0x%x for %s "+
				"within 500 ms (actual foreground HWND 0x%x). Windows refused the foreground "+
				"change, usually because another window holds the foreground lock; no input "+
				"was sent. Retry, or use background delivery where the target accepts it.",
			target, operation, actual)
	}
	// Focus needs the target's queue settled: SetFocus before the pending
	// activation lands hands the keys to the attached driver thread
	// (upstream cua#8543). An unsettled queue still delivers —
	// SetForegroundWindow sets the foreground queue synchronously, so
	// SendInput routes to the target — and the caller's effect verification
	// judges the result; on a VNC session the queue readout can stay 0
	// forever while the window IS foreground, and refusing there would
	// fail every keystroke (listed in the engine doc's deviations).
	focusApplied := true
	if !waitForForegroundActivation(target, 500*time.Millisecond) {
		focusApplied = false
	}
	ft, ok := win32.CaptureForegroundTarget(target)
	if !ok {
		restore()
		return fmt.Errorf(
			"foreground_unavailable: exact target HWND 0x%x disappeared before %s; "+
				"no input was sent", target, operation)
	}
	if focusApplied {
		if err := focus(); err != nil {
			return err
		}
	}
	// The focus step may front an owned window; the 250ms loop accepts the
	// exact target or a verified same-process owned window.
	var actual uint64
	deadline := time.Now().Add(250 * time.Millisecond)
	for {
		actual = win32.ForegroundWindow()
		if win32.ForegroundMatchesTargetOrOwnedWindow(ft, actual) {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !win32.ForegroundMatchesTargetOrOwnedWindow(ft, actual) {
		return fmt.Errorf(
			"foreground_unavailable: exact target HWND 0x%x or a verified same-process "+
				"owned window was not foreground while preparing %s "+
				"(actual foreground HWND 0x%x); no input was sent",
			target, operation, actual)
	}
	// The focus step may have moved the foreground to an owned window; that
	// window's thread must also have processed its activation before the
	// queue is shared (same assist-and-recheck as the first gate). With the
	// focus step skipped (unsettled queue) there is no attached driver
	// thread to mis-route, so SendInput goes straight to the foreground
	// queue.
	if focusApplied {
		if !waitForForegroundActivation(actual, 500*time.Millisecond) {
			return activationNotProcessedError(target, actual, operation)
		}
	}
	if err := body(ft); err != nil {
		return err
	}
	// The drain-confirmed settle: give the target time to read the inserted
	// events before the restore hands the queue back.
	time.Sleep(40 * time.Millisecond)
	restore()
	return nil
}

// runTransaction sends one foreground-confirmed transaction through Do: the
// AttachThreadInput attach/detach pairs inside it must stay on one locked
// thread that never pumps, and the goroutine must not migrate between an
// attach and its detach.
func runTransaction(target uint64, operation string, focus func() error, body func(ft *win32.ForegroundTarget) error) error {
	return Do(func() error {
		return withConfirmedForeground(target, operation, focus, body)
	})
}

// SendKeySynthesizedAfterFocus ports send_key_synthesized_after_focus:
// modifier-down, key down, key up, modifier-up (reverse order), each with
// scancode + EXTENDEDKEY so apps that read scancodes work too. No input is
// inserted when either foreground or child-focus confirmation fails.
func SendKeySynthesizedAfterFocus(hwnd uint64, key string, mods []string, focus func() error) error {
	target := hwnd
	if target == 0 {
		return fmt.Errorf("invalid target hwnd")
	}
	if msg := PostMessageBlockedByUIPI(hwnd); msg != "" {
		return fmt.Errorf("%s", msg)
	}
	pr, err := resolvePress(target, key, mods)
	if err != nil {
		return err
	}
	if pr.isText {
		// A single-character press resolves to one text unit — one chunk, so
		// the paced path's budget exit can never fire; no ctx to thread.
		return SendTextSynthesizedAfterFocus(context.Background(), hwnd, string(pr.text), focus)
	}
	var modVKs []uint16
	for _, m := range mods {
		if vk := modifierVK(m); vk != 0 {
			modVKs = append(modVKs, vk)
		}
	}
	events := make([]*keyboardInput, 0, len(modVKs)*2+2)
	for _, mvk := range modVKs {
		events = append(events, keyInput(mvk, false))
	}
	events = append(events, scannedKeyInput(uint16(pr.vk), pr.scan, false))
	events = append(events, scannedKeyInput(uint16(pr.vk), pr.scan, true))
	for i := len(modVKs) - 1; i >= 0; i-- {
		events = append(events, keyInput(modVKs[i], true))
	}
	return runTransaction(target, "key delivery", focus, func(ft *win32.ForegroundTarget) error {
		sent, errno := sendKeyboardBatch(events)
		if sent != len(events) {
			return fmt.Errorf(
				"SendInput inserted only %d of %d events (GetLastError=%v). Windows blocked the "+
					"rest: the target runs at a higher integrity level than the "+
					"Driver (UIPI), or the input desktop is locked or showing a "+
					"secure prompt. To drive an elevated app, run the Driver "+
					"elevated (the default autostart daemon is).", sent, len(events), errno)
		}
		return nil
	})
}

// SendTextSynthesizedAfterFocus is foreground Unicode delivery with child
// focus established after exact top-level activation. The ctx bounds the
// chunk loop: a canceled budget abandons the remaining chunks with the
// typed-so-far progress named.
func SendTextSynthesizedAfterFocus(ctx context.Context, hwnd uint64, text string, focus func() error) error {
	return SendTextSynthesizedPacedAfterFocus(ctx, hwnd, text, focus)
}

// SendTextSynthesizedPacedAfterFocus ports the batched branch of
// send_text_synthesized_paced_after_focus (delay_ms is not ported — always
// the batched branch): one SendInput per engine.PlanChunks range, the
// foreground re-checked before each, the drain sentinel dropped (the
// transaction settles 40ms instead).
func SendTextSynthesizedPacedAfterFocus(ctx context.Context, hwnd uint64, text string, focus func() error) error {
	target := hwnd
	if target == 0 {
		return fmt.Errorf("invalid target hwnd")
	}
	if msg := PostMessageBlockedByUIPI(hwnd); msg != "" {
		return fmt.Errorf("%s", msg)
	}
	// Printable codepoints go through as Unicode packets; line breaks are
	// real VK_RETURN keystrokes (terminals and rich editors honour an Enter
	// key event, not a raw \r/\n Unicode packet); \r\n collapses to one
	// Return (the \r emits the Enter; the following \n is silent).
	units := engine.TextUnits(text)
	if len(units) == 0 {
		return nil
	}
	n := len(units)
	ranges := engine.PlanChunks(engine.UnitKinds(units), engine.BatchUnits)
	return runTransaction(target, "text delivery", focus, func(ft *win32.ForegroundTarget) error {
		for _, rng := range ranges {
			// The caller's budget can expire mid-text: refuse with what landed
			// instead of streaming chunks into a dead call. Nothing was blocked
			// or misrouted here, so the partial-insert resend ladder below has
			// no rung for this — the abort is a check, not a SendInput failure.
			if err := ctx.Err(); err != nil {
				return fmt.Errorf(
					"typed %d of %d text units before the budget expired", rng[0], n)
			}
			k := rng[0]
			batch := units[rng[0]:rng[1]]
			actual := win32.ForegroundWindow()
			if !win32.ForegroundMatchesTargetOrOwnedWindow(ft, actual) {
				return foreignForegroundError(actual, fmt.Sprintf(
					"%d of %d text units were read and the remaining %d were not sent.",
					k, n, n-k))
			}
			events := batchEvents(batch)
			sent, errno := sendKeyboardBatch(events)
			// A partial insert with a clean API status is the contended-drop
			// class ("inserted only 27 of 28" with GetLastError=
			// ERROR_SUCCESS: the system rejected the batch tail, nothing was
			// misrouted). The remedy: re-confirm the foreground relation,
			// re-grant the input token with the reserved no-name key (inject.rs
			// force_foreground_assisted's VK_NONAME grant — the same rung
			// mouse.rs's bounded release resend composes with), then resend
			// ONLY the rejected tail; rejected events never landed, so the
			// resend cannot duplicate. Two grant+resend attempts bound the
			// ladder before the typed refusal (listed in the engine doc's
			// deviations: upstream refuses on a partial insert).
			for attempt := 0; sent != len(events) && attempt < 2; attempt++ {
				if !fgTailMatch(ft, win32.ForegroundWindow()) {
					// The foreground moved away: resending now would land the
					// tail in the foreign window — refuse with what landed.
					break
				}
				grantInputToken()
				sent2, _ := sendKeyboardBatch(events[sent:])
				sent += sent2
			}
			if sent != len(events) {
				first := k + 1
				last := rng[1]
				return fmt.Errorf(
					"SendInput inserted only %d of %d key events (GetLastError=%v) for text units "+
						"%d..%d of %d (%d earlier units were read). Windows blocked "+
						"the rest: the target runs at a higher integrity level than the "+
						"Driver (UIPI), or the input desktop is locked or showing a "+
						"secure prompt. To drive an elevated app, run the Driver "+
						"elevated (the default autostart daemon is).", sent, len(events), errno, first, last, n, k)
			}
		}
		return nil
	})
}

// batchEvents is one batch's key events (two per unit: down, up — the
// sentinel pair is dropped) for a single SendInput.
func batchEvents(units []engine.TextUnit) []*keyboardInput {
	events := make([]*keyboardInput, 0, len(units)*2)
	for _, u := range units {
		if u.Key == engine.KeyReturn {
			events = append(events, keyInput(vkReturn, false), keyInput(vkReturn, true))
		} else if u.Key == engine.KeyTab {
			events = append(events, keyInput(vkTab, false), keyInput(vkTab, true))
		} else {
			events = append(events, unicodeKeyInput(u.Packet, false), unicodeKeyInput(u.Packet, true))
		}
	}
	return events
}
