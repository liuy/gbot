//go:build windows

package win32

import (
	"fmt"
	"time"
	"unsafe"

	"github.com/liuy/gbot/pkg/cua/engine"
)

// foreground.go ports the foreground relation helpers (win32/windows.rs's
// ForegroundTarget half) and impl_.rs restore_foreground_polling_best_effort.
// The relation TABLE itself is engine/foreground.go's pure code, Linux-tested
// with upstream's rows; this file only assembles the live probes.

// ForegroundTarget snapshots the exact target identity and owner before
// global input is sent (upstream capture_foreground_target).
type ForegroundTarget struct {
	Hwnd  uint64
	PID   uint32
	Owner uint64
	// HasOwner distinguishes "no owner" from an owner whose HWND value is 0.
	HasOwner bool
}

// CaptureForegroundTarget ports capture_foreground_target.
func CaptureForegroundTarget(target uint64) (*ForegroundTarget, bool) {
	pid, ok := WindowOwnerPID(target)
	if !ok {
		return nil, false
	}
	owner, _, _ := procGetWindow.Call(uintptr(target), uintptr(gwOwner))
	t := &ForegroundTarget{Hwnd: target, PID: pid}
	if owner != 0 {
		t.Owner = uint64(owner)
		t.HasOwner = true
	}
	return t, true
}

// ForegroundMatchesTargetOrOwnedWindow ports
// foreground_matches_target_or_owned_window: the requested HWND must be
// foreground before input is sent; an owned live visible popup is accepted
// only when its complete GW_OWNER chain reaches the exact target. Unrelated
// same-process siblings and foreign foreground windows fail closed.
func ForegroundMatchesTargetOrOwnedWindow(target *ForegroundTarget, actual uint64) bool {
	return foregroundMatches(target, actual, false)
}

// ForegroundAfterClickMatches ports foreground_after_click_matches: a click
// may also dismiss an owned modal by hiding it; a destroyed-or-hidden
// unowned target leaves no owner for the foreground to return to, so the
// dismissal is the click's observed effect.
func ForegroundAfterClickMatches(target *ForegroundTarget, actual uint64) bool {
	return foregroundMatches(target, actual, true)
}

// WindowClosedOrHidden ports window_closed_or_hidden.
func WindowClosedOrHidden(hwnd uint64) bool {
	isWin, _, _ := procIsWindow.Call(uintptr(hwnd))
	if isWin == 0 {
		return true
	}
	return !visible(hwnd)
}

func ownerOf(hwnd uint64) (uint64, bool) {
	owner, _, _ := procGetWindow.Call(uintptr(hwnd), uintptr(gwOwner))
	if owner == 0 {
		return 0, false
	}
	return uint64(owner), true
}

// foregroundMatches assembles the live probes into the pure relation table
// and evaluates it.
func foregroundMatches(target *ForegroundTarget, actual uint64, afterClick bool) bool {
	currentTargetPID, targetLive := WindowOwnerPID(target.Hwnd)
	actualPID, actualLive := WindowOwnerPID(actual)
	actualVisible := actualLive && visible(actual)
	ownershipReaches := target.Hwnd != actual && engine.OwnerChainReachesTarget(
		target.Hwnd, actual, ownerOf)

	var current *uint32
	if targetLive {
		current = &currentTargetPID
	}
	targetDismissed := engine.TargetDismissed(current, target.PID, afterClick && !visible(target.Hwnd))

	return engine.PostActionForegroundAllowed(engine.ForegroundRelation{
		ExactMatch:               target.Hwnd == actual,
		TargetIdentityLive:       targetLive && currentTargetPID == target.PID,
		TargetDismissed:          targetDismissed,
		ActualLive:               actualLive,
		ActualVisible:            actualVisible,
		SamePID:                  actualLive && actualPID == target.PID,
		OwnershipReachesTarget:   ownershipReaches,
		ActualIsPriorOwner:       target.HasOwner && target.Owner == actual,
		ClickDismissedUnownedTgt: afterClick && targetDismissed && !target.HasOwner,
	})
}

// ── foreground / restore / kill ──────────────────────────────────────────────

var (
	procAttachThreadInput  = user32.NewProc("AttachThreadInput")
	procKeybdEvent         = user32.NewProc("keybd_event")
	procGetCurrentThreadId = kernel32.NewProc("GetCurrentThreadId")
	procSetWindowPos       = user32.NewProc("SetWindowPos")
	procShowWindowAsync    = user32.NewProc("ShowWindowAsync")
	procSetFocus           = user32.NewProc("SetFocus")
)

const (
	vkNonName      = 0xFC // the reserved no-name key that grants the FG token
	keyeventfKeyUp = 0x2
	swpNoActivate  = 0x0010
	swpNoMove      = 0x0002
	swpNoSize      = 0x0001
	hwndTopmost    = ^uintptr(0) // -1
	hwndNotopmost  = ^uintptr(1) // -2
)

// IsWindow wraps the raw call.
func IsWindow(hwnd uint64) bool {
	isWin, _, _ := procIsWindow.Call(uintptr(hwnd))
	return isWin != 0
}

// ForceForegroundAttached ports input/inject.rs force_foreground_attached:
// the AttachThreadInput trick inherits the current foreground thread's
// FG-lock token so the swap is honored even on a foreground-locked session
// without UIAccess. Single attach, no retry loop — bounded. The attach spans
// one Win32 call with no wait, pump or channel receive inside, and a Go
// thread never pumps messages or owns a window — exactly what
// AttachThreadInput requires.
func ForceForegroundAttached(target uint64) bool {
	cur := ForegroundWindow()
	if cur == target {
		return true
	}
	myTID, _, _ := procGetCurrentThreadId.Call()
	var pid uint32
	curTID, _, _ := procGetWindowThreadPID.Call(uintptr(cur), uintptr(unsafe.Pointer(&pid)))
	attached := curTID != 0 && curTID != myTID
	if attached {
		procAttachThreadInput.Call(myTID, curTID, 1)
	}
	SetForegroundWindow(target)
	if attached {
		procAttachThreadInput.Call(myTID, curTID, 0)
	}
	return ForegroundWindow() == target
}

// GrantInputToken grants this process the most-recent-input token with the
// reserved no-name key (inject.rs force_foreground_assisted's keybd_event
// trick): the key has no application meaning, but the injected pair
// legitimizes this process's next privileged input — a foreground swap, and
// a SendInput batch the input pipeline just dropped (a partial insert with a
// clean API status is the contended-drop class; guest 20261208-150000:
// "inserted only 27 of 28" with GetLastError=ERROR_SUCCESS).
func GrantInputToken() {
	procKeybdEvent.Call(uintptr(vkNonName), 0, 0, 0)
	procKeybdEvent.Call(uintptr(vkNonName), 0, uintptr(keyeventfKeyUp), 0)
}

// ForceForegroundAssisted ports force_foreground_assisted: retry an explicit
// visible foreground transition after a reserved no-name key grants this
// process the most-recent-input token. 3×25ms retries keep it bounded.
func ForceForegroundAssisted(target uint64) bool {
	if ForceForegroundAttached(target) {
		return true
	}
	GrantInputToken()
	for i := 0; i < 3; i++ {
		if ForceForegroundAttached(target) {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

// AssistThreadFocus is the text/key activation gate's attach rung (the
// click ladder's assisted sequence with SetFocus in place of the
// SetForegroundWindow swap): the target already holds the foreground but
// its thread has not joined the foreground input queue yet (GUITHREADINFO
// active/focus still 0), so a brief AttachThreadInput lets SetFocus pull
// the queue in. Attach spans the individual Proc.Call sites only; every
// caller runs inside input.Do (a locked OS thread), so an attach and its
// detach cannot straddle a goroutine migration, and no message pump is
// involved.
func AssistThreadFocus(target uint64) bool {
	myTID, _, _ := procGetCurrentThreadId.Call()
	tid, _, _ := procGetWindowThreadPID.Call(uintptr(target))
	attached := tid != 0 && tid != myTID
	if attached {
		procAttachThreadInput.Call(myTID, tid, 1)
	}
	ok, _, _ := procSetFocus.Call(uintptr(target))
	if attached {
		procAttachThreadInput.Call(myTID, tid, 0)
	}
	return ok != 0
}

// smtoAbortIfHung keeps a wedged thread from holding the probe for the
// whole bound.
const smtoAbortIfHung = 0x0002

// ThreadPumpsPending sends one WM_NULL via SendMessageTimeoutW and reports
// whether the window's thread answered within timeoutMs. An answered
// WM_NULL proves the thread drained every message queued before it —
// including the asynchronous "make yourself active" nudge that
// SetForegroundWindow leaves for cross-thread-group windows — so the
// pending activation is done even when GUITHREADINFO fails to reflect it
// (guest evidence 2026-12-08: active/focus read 0 forever while the window
// IS foreground and delivery lands).
func ThreadPumpsPending(hwnd uint64, timeoutMs uint32) bool {
	if hwnd == 0 {
		return false
	}
	var res uintptr
	ok, _, _ := procSendMessageTimeoutW.Call(
		uintptr(hwnd), 0 /* WM_NULL */, 0, 0,
		uintptr(smtoAbortIfHung), uintptr(timeoutMs), uintptr(unsafe.Pointer(&res)))
	return ok != 0
}

// SetWindowPosRaiseNoActivate ports bring_to_front's raise: TOPMOST →
// NOTOPMOST with SWP_NOACTIVATE|SWP_NOMOVE|SWP_NOSIZE — the window reaches
// the visible front even when the foreground-lock denies focus.
func SetWindowPosRaiseNoActivate(hwnd uint64) bool {
	flags := uintptr(swpNoActivate | swpNoMove | swpNoSize)
	a, _, _ := procSetWindowPos.Call(uintptr(hwnd), hwndTopmost, 0, 0, 0, 0, flags)
	b, _, _ := procSetWindowPos.Call(uintptr(hwnd), hwndNotopmost, 0, 0, 0, 0, flags)
	return a != 0 && b != 0
}

// ShowWindowAsync wraps the raw call (bring_to_front's restore path).
func ShowWindowAsync(hwnd uint64, cmd uint32) error {
	isWin, _, _ := procIsWindow.Call(uintptr(hwnd))
	if isWin == 0 {
		return fmt.Errorf("ShowWindowAsync: hwnd 0x%x is not a valid window", hwnd)
	}
	procShowWindowAsync.Call(uintptr(hwnd), uintptr(cmd))
	return nil
}

// ForegroundWindow is GetForegroundWindow(); 0 when none.
func ForegroundWindow() uint64 {
	h, _, _ := procGetForegroundWindow.Call()
	return uint64(h)
}

// SetForegroundWindow wraps the raw call.
func SetForegroundWindow(hwnd uint64) bool {
	ok, _, _ := procSetForegroundWindow.Call(uintptr(hwnd))
	return ok != 0
}

// ShowWindow wraps the raw call (the port's only command is
// SW_SHOWMINNOACTIVE, launch_app's start_minimized post-pass).
func ShowWindow(hwnd uint64, cmd uint32) error {
	isWin, _, _ := procIsWindow.Call(uintptr(hwnd))
	if isWin == 0 {
		return fmt.Errorf("ShowWindow: hwnd 0x%x is not a valid window", hwnd)
	}
	procShowWindow.Call(uintptr(hwnd), uintptr(cmd))
	return nil
}

// RestoreForegroundPollingBestEffort ports impl_.rs:791–915. prev == 0 or
// pid == 0 → return; OpenProcess(PROCESS_SYNCHRONIZE|QUERY_LIMITED) →
// WaitForInputIdle(1s) → CloseHandle; then ≤ 3s at 100ms steps: fg == prev →
// keep polling; the owner of fg ≠ pid → keep polling without touching it
// (the user may have Alt-Tabbed); !IsWindow(prev) → done; else
// SetForegroundWindow(prev), done. Failures are never returned.
func RestoreForegroundPollingBestEffort(prev uint64, spawnedPID uint32) {
	if prev == 0 || spawnedPID == 0 {
		return
	}
	// Phase 1: best-effort wait for the spawned process to finish initial
	// window creation (WaitForInputIdle returns when the process pumps its
	// first message), capped at 1s.
	h, _, _ := procOpenProcess.Call(uintptr(processSynchronize|processQueryLimitedInformation), 0, uintptr(spawnedPID))
	if h != 0 {
		procWaitForInputIdle.Call(h, 1000)
		procCloseHandle.Call(h)
	}

	// Phase 2: poll for "spawned app became foreground", then flip back —
	// only while the spawned pid owns the foreground, so a user Alt-Tab
	// during the window is never yanked.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if time.Now().After(deadline) {
			return
		}
		fg := ForegroundWindow()
		if fg == prev {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		fgPID, _ := WindowOwnerPID(fg)
		if fgPID != spawnedPID {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		isWin, _, _ := procIsWindow.Call(uintptr(prev))
		if isWin == 0 {
			return
		}
		_ = SetForegroundWindow(prev)
		return
	}
}

// KillProcess ports tools/kill_app.rs's syscalls: OpenProcess(TERMINATE|
// SYNCHRONIZE), TerminateProcess(1), WaitForSingleObject 2s (WAIT_TIMEOUT is
// a soft success — the kill request landed).
func KillProcess(pid uint32) error {
	h, _, err := procOpenProcess.Call(uintptr(processTerminate|processSynchronize), 0, uintptr(pid))
	if h == 0 {
		return fmt.Errorf(
			"OpenProcess(pid=%d, PROCESS_TERMINATE|PROCESS_SYNCHRONIZE) failed: %v. The process "+
				"may not exist, or the daemon lacks the right to terminate it. Try listing "+
				"processes first to confirm the pid is correct.", pid, err)
	}
	termOK, _, termErr := procTerminateProcess.Call(h, 1)
	waitStatus, _, _ := procWaitForSingleObject.Call(h, 2000)
	procCloseHandle.Call(h)
	if termOK == 0 {
		return fmt.Errorf(
			"TerminateProcess(pid=%d) failed: %v. The handle was opened successfully but the "+
				"kill itself was rejected; this is unusual for PROCESS_TERMINATE rights and may "+
				"indicate a protected-process target (PPL, e.g. csrss / system services).",
			pid, termErr)
	}
	_ = waitStatus
	return nil
}

// ── polite close (stop_app mode:close, the approved extension) ───────────────

const wmClose = 0x0010

// closeMsgBudgetMs bounds one window's WM_CLOSE: a window whose thread is
// hung must cost the call its own budget, not the whole verdict.
const closeMsgBudgetMs = 2000

// SendCloseMsg delivers WM_CLOSE to one window via SendMessageTimeoutW
// (SMTO_ABORTIFHUNG + closeMsgBudgetMs). A 0 return means the message was
// not delivered — the window's thread was hung past the budget and
// SMTO_ABORTIFHUNG abandoned it (ERROR_TIMEOUT) or the hwnd died first.
func SendCloseMsg(hwnd uint64) error {
	var res uintptr
	ok, _, callErr := procSendMessageTimeoutW.Call(
		uintptr(hwnd), wmClose, 0, 0,
		uintptr(smtoAbortIfHung), uintptr(closeMsgBudgetMs), uintptr(unsafe.Pointer(&res)))
	if ok == 0 {
		return fmt.Errorf(
			"WM_CLOSE to hwnd 0x%x was not delivered within %dms (thread hung or window gone): %v",
			hwnd, closeMsgBudgetMs, callErr)
	}
	return nil
}

// WaitForProcessExit reports whether pid's process object is gone within
// timeout: OpenProcess(PROCESS_SYNCHRONIZE) + WaitForSingleObject. A pid
// that can no longer be opened has already exited — the handle went away
// with the process, so OpenProcess fails and the answer is true.
func WaitForProcessExit(pid uint32, timeout time.Duration) bool {
	h, _, _ := procOpenProcess.Call(uintptr(processSynchronize), 0, uintptr(pid))
	if h == 0 {
		return true
	}
	status, _, _ := procWaitForSingleObject.Call(h, uintptr(timeout.Milliseconds()))
	procCloseHandle.Call(h)
	return status == waitObject0
}

// ── DPI ──────────────────────────────────────────────────────────────────────

// dpiAwarenessContextPerMonitorV2 is DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2.
var dpiAwarenessContextPerMonitorV2 = ^uintptr(3) // -(4)

// Init ports dpi.rs for the embedded host: the daemon exe has no manifest,
// so Backend.Init calls SetProcessDpiAwarenessContext(PER_MONITOR_AWARE_V2)
// once — failure is fatal to the backend (coordinates would be virtualized).
// The call is BOOL-returning (TRUE = set, 0 = refused) and refuses with
// ERROR_ACCESS_DENIED when a manifest or an earlier call already pinned the
// process context, so the refused path checks dpi.rs's
// current_thread_uses_per_monitor_v2 equivalent before failing: an
// already-matching context still carries the physical-pixel contract.
func Init() error {
	r1, _, callErr := procSetProcessDPIAwareness.Call(dpiAwarenessContextPerMonitorV2)
	if r1 != 0 {
		return nil
	}
	if processDpiAwarenessIsPerMonitorV2() {
		return nil
	}
	return fmt.Errorf(
		"SetProcessDpiAwarenessContext(PER_MONITOR_AWARE_V2) failed: %v — capture and input "+
			"coordinates would be virtualized", callErr)
}

// processDpiAwarenessIsPerMonitorV2 ports dpi.rs
// current_thread_uses_per_monitor_v2 (GetThreadDpiAwarenessContext +
// AreDpiAwarenessContextsEqual). user32 exports no Get-process variant
// (WinUser.h 14053-14114 declares only the thread/window forms), so the
// process context is read back through the calling thread's; a thread that
// never pinned its own context reports the process default, so the check
// holds regardless of which OS thread the goroutine lands on.
func processDpiAwarenessIsPerMonitorV2() bool {
	ctx, _, _ := procGetThreadDpiAwarenessContext.Call()
	if ctx == 0 {
		return false
	}
	eq, _, _ := procAreDpiAwarenessContextsEqual.Call(ctx, dpiAwarenessContextPerMonitorV2)
	return eq != 0
}
