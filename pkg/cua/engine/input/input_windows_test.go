//go:build windows

package input

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/liuy/gbot/pkg/cua/engine"
	"github.com/liuy/gbot/pkg/cua/engine/win32"
)

// input_windows_test.go runs the input delivery tests on the win11 guest.
// TestInput_ForegroundRefused builds its own in-process WS_EX_NOACTIVATE
// target the way upstream keyboard.rs target_thread does; the other tests
// pin the pure helpers and the SendInput batch seam.

var (
	testKernel32         = windows.NewLazySystemDLL("kernel32.dll")
	procRegisterClassExW = user32.NewProc("RegisterClassExW")
	procCreateWindowExW  = user32.NewProc("CreateWindowExW")
	procDestroyWindow    = user32.NewProc("DestroyWindow")
	procDefWindowProcW   = user32.NewProc("DefWindowProcW")
	procPeekMessageW     = user32.NewProc("PeekMessageW")
	procDispatchMessageW = user32.NewProc("DispatchMessageW")
	procSendMessageW     = user32.NewProc("SendMessageW")
	procShowWindow       = user32.NewProc("ShowWindow")
	procGetModuleHandleW = testKernel32.NewProc("GetModuleHandleW")
	procSetWindowPos     = user32.NewProc("SetWindowPos")
	procWindowFromPoint  = user32.NewProc("WindowFromPoint")
)

const (
	wsExNoactivate    = 0x08000000
	wsExToolwindow    = 0x00000080
	wsPopup           = 0x80000000
	swShownoactivateW = 4
	bmGetCheck        = 0x00F2
	bstUnchecked      = 0x0000
	bstChecked        = 0x0001
	wmClose           = 0x0010
	hwndTopmost       = ^uintptr(0) // -1
	swpNoSize         = 0x0001
	swpNoMove         = 0x0002
	swpNoActivate     = 0x0010
)

// windowFromPoint calls WindowFromPoint, whose POINT argument is passed by
// value — two int32s packed into the single uintptr slot an amd64 syscall
// uses for an 8-byte struct argument.
func windowFromPoint(x, y int32) uintptr {
	pt := uintptr(uint64(uint32(x)) | uint64(uint32(y))<<32)
	h, _, _ := procWindowFromPoint.Call(pt)
	return h
}

type wndClassExW struct {
	CBSize        uint32
	Style         uint32
	WndProc       uintptr
	CBClsExtra    int32
	CBWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

// probeHwnd / probeChildHwnd are the probe window and its checkbox; set by
// spawnNoActivateProbe before the channel signals.
var probeHwnd, probeChildHwnd uintptr

// spawnNoActivateProbe registers a class, creates a WS_EX_NOACTIVATE window
// with a checkbox child filling the client area, shows it without
// activation and pumps messages until stop closes. The hwnd arrives over a
// channel (upstream keyboard.rs:2284 target_thread). The class name carries
// a per-spawn counter: RegisterClassExW fails for a name the process already
// registered, and DestroyWindow does not unregister classes — every test
// that spawns its own probe would otherwise skip with "did not come up"
// after the first.
var probeSpawnCounter atomic.Int64

func spawnNoActivateProbe(t *testing.T) (chan struct{}, chan struct{}) {
	t.Helper()
	hwndChan := make(chan uintptr, 1)
	stop := make(chan struct{})
	done := make(chan struct{})
	class := fmt.Sprintf("GbotCuaInputProbe-%d", probeSpawnCounter.Add(1))
	clsName, err := syscall.UTF16PtrFromString(class)
	if err != nil {
		t.Fatal(err)
	}
	title, _ := syscall.UTF16PtrFromString("input probe")
	button, _ := syscall.UTF16PtrFromString("BUTTON")
	child, _ := syscall.UTF16PtrFromString("probe check")
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		hInstance, _, _ := procGetModuleHandleW.Call(0)
		wc := &wndClassExW{
			CBSize:        uint32(unsafe.Sizeof(wndClassExW{})),
			WndProc:       procDefWindowProcW.Addr(),
			HInstance:     hInstance,
			LpszClassName: clsName,
		}
		if r, _, _ := procRegisterClassExW.Call(uintptr(unsafe.Pointer(wc))); r == 0 {
			hwndChan <- 0
			close(done)
			return
		}
		hwnd, _, _ := procCreateWindowExW.Call(
			uintptr(wsExNoactivate|wsExToolwindow),
			uintptr(unsafe.Pointer(clsName)),
			uintptr(unsafe.Pointer(title)),
			uintptr(wsPopup),
			100, 100, 200, 100,
			0, 0, hInstance, 0)
		if hwnd == 0 {
			hwndChan <- 0
			close(done)
			return
		}
		// The checkbox fills the client area, so the click point (200,150) —
		// inside the window (client origin (100,100)) — is covered by it and
		// a real click there would have toggled it.
		childHwnd, _, _ := procCreateWindowExW.Call(0,
			uintptr(unsafe.Pointer(button)),
			uintptr(unsafe.Pointer(child)),
			0x50000000|0x00000003, /* WS_CHILD|WS_VISIBLE|BS_AUTOCHECKBOX */
			0, 0, 200, 100, hwnd, 0, hInstance, 0)
		if childHwnd == 0 {
			hwndChan <- 0
			close(done)
			return
		}
		procShowWindow.Call(hwnd, uintptr(swShownoactivateW))
		probeHwnd, probeChildHwnd = hwnd, childHwnd
		hwndChan <- hwnd
		// MSG at its full 48-byte amd64 size: PeekMessageW writes the whole
		// structure, so a short stand-in would clobber the memory after it.
		type msg struct {
			hwnd           uintptr
			message        uint32
			_              uint32
			wParam, lParam uintptr
			time           uint32
			ptX, ptY       int32
			_              [4]byte
		}
		var m msg
		for {
			select {
			case <-stop:
				procSendMessageW.Call(childHwnd, wmClose, 0, 0)
				procDestroyWindow.Call(hwnd)
				done <- struct{}{}
				return
			default:
			}
			r, _, _ := procPeekMessageW.Call(
				uintptr(unsafe.Pointer(&m)), 0, 0, 0, 0x0001 /* PM_REMOVE */)
			if r != 0 {
				procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
				continue
			}
			// No message: wait on the stop channel (bounded by the test's
			// own lifetime) instead of a bare sleep.
			select {
			case <-stop:
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	h := <-hwndChan
	if h == 0 {
		t.Skip("input probe window did not come up")
	}
	return stop, done
}

func TestInput_ForegroundRefused(t *testing.T) {
	stop, done := spawnNoActivateProbe(t)
	defer func() { close(stop); <-done }()

	// Raise the probe above whatever the desktop has at (200,150): the
	// checkbox fills the client area, so only from the front does the
	// unchecked-box assertion below actually detect a mistakenly sent
	// click (otherwise the click could land on a covering window). The
	// TOPMOST raise with SWP_NOACTIVATE never activates the probe.
	procSetWindowPos.Call(probeHwnd, hwndTopmost, 0, 0, 0, 0,
		uintptr(swpNoActivate|swpNoMove|swpNoSize))
	covered := false
	// REAL-TIME: the OS raises the covering window asynchronously — a Win32 state poll has no channel to select on.
	for deadline := time.Now().Add(1500 * time.Millisecond); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if windowFromPoint(200, 150) == probeChildHwnd {
			covered = true
			break
		}
	}
	if !covered {
		t.Skip("probe checkbox did not cover the click point within the bound")
	}

	// WS_EX_NOACTIVATE suppresses only click activation: SetForegroundWindow
	// still activates such a window programmatically (the MSDN WS_EX_NOACTIVATE
	// remark says exactly this), so clicking the top-level probe would sail
	// through force_foreground_assisted and toggle the checkbox instead of
	// refusing. The click target is therefore the checkbox child: a child hwnd
	// can never satisfy GetForegroundWindow() == target, so the activation
	// rung refuses deterministically before any input is sent.
	err := SendClickSynthesizedActiveMods(uint64(probeChildHwnd), 200, 150, 1, "left")
	if err == nil || !strings.Contains(err.Error(), "foreground_unavailable") {
		t.Fatalf("click on a no-activate target = %v, want foreground_unavailable", err)
	}
	// The refusal must be the pre-dispatch one: the post-click foreground
	// check reports foreground_unavailable too, and matching the code
	// alone would pass a click that was already sent.
	if !strings.Contains(err.Error(), "no mouse input was sent") {
		t.Fatalf("click refusal = %v, want the pre-dispatch refusal", err)
	}
	// And no input was sent: the checkbox is not CHECKED (a real click at
	// (200,150) would have toggled it). A toggled box after a refusal that
	// promised no input is a failure, never a skip. BST_FOCUS may ride along
	// (guest 20261209-133551): force_foreground_assisted's AttachThreadInput
	// on the child target focuses the checkbox as a side effect of the
	// refusal — focus is not a landed click, only a check is.
	r, _, _ := procSendMessageW.Call(probeChildHwnd, bmGetCheck, 0, 0)
	if int32(r)&bstChecked != 0 {
		t.Fatalf("checkbox state = %d after a refusal that promised no mouse input: the click landed anyway", int32(r))
	}
}

// TestInput_ClickTargetNotReachableRefused pins the pre-dispatch hit-test:
// the parked-fixture class, where GetWindowRect and every foreground check
// pass while the SendInput press at the mapped point lands nowhere because
// the window sits where WindowFromPoint answers nothing. A point whose
// topmost window belongs to another pid (or no window at all) must refuse
// before any input is sent; a point the target process owns proceeds to
// exactly one SendInput batch.
func TestInput_ClickTargetNotReachableRefused(t *testing.T) {
	prevReach, prevOwner := clickReachRead, clickReachOwner
	prevRoot := clickReachRoot
	prevRead, prevMatch := fgAfterClickRead, fgAfterClickMatch
	prevSend := sendInputFn
	t.Cleanup(func() {
		clickReachRead, clickReachOwner = prevReach, prevOwner
		clickReachRoot = prevRoot
		fgAfterClickRead, fgAfterClickMatch = prevRead, prevMatch
		sendInputFn = prevSend
	})

	target, _, _ := procGetForegroundWindowInput.Call()
	if target == 0 {
		t.Skip("no foreground window to click at")
	}
	const pointX, pointY = int32(200), int32(150)

	var batches atomic.Int32
	sendInputFn = func(_ unsafe.Pointer, count int, _ uintptr) (int, error) {
		batches.Add(1)
		return count, nil
	}
	// The staged relation reduces the real foreground rule to hwnd equality
	// on the fake hwnds, so the accept branch below never sleeps in the
	// post-click re-read loop.
	fgAfterClickMatch = func(ft *win32.ForegroundTarget, actual uint64) bool {
		return actual == ft.Hwnd
	}
	fgAfterClickRead = func() uint64 { return uint64(target) }

	// Foreign owner at the point: typed refusal naming the point and the
	// actual pid, and zero SendInput batches.
	clickReachRead = func(x, y int32) uint64 { return 0x5150 }
	clickReachOwner = func(hwnd uint64) (uint32, bool) { return 999, true }
	err := SendClickSynthesizedActiveMods(uint64(target), pointX, pointY, 1, "left")
	if err == nil || !strings.Contains(err.Error(), "click target not reachable at (200,150)") {
		t.Fatalf("foreign-owner point = %v, want the typed not-reachable refusal at (200,150)", err)
	}
	if !strings.Contains(err.Error(), "pid 999") {
		t.Fatalf("foreign-owner refusal = %v, want the actual pid 999 named", err)
	}
	if batches.Load() != 0 {
		t.Fatalf("SendInput batches = %d, want 0 (refusal before any dispatch)", batches.Load())
	}

	// No window at the point: same refusal shape with the no-window detail.
	clickReachOwner = func(hwnd uint64) (uint32, bool) { return 0, false }
	err = SendClickSynthesizedActiveMods(uint64(target), pointX, pointY, 1, "left")
	if err == nil || !strings.Contains(err.Error(), "click target not reachable at (200,150)") ||
		!strings.Contains(err.Error(), "no window is hit-testable") {
		t.Fatalf("uncovered point = %v, want the no-window not-reachable refusal", err)
	}
	if batches.Load() != 0 {
		t.Fatalf("SendInput batches = %d, want 0 on the uncovered point", batches.Load())
	}

	// A WebView2-style child at the point: the renderer child window belongs
	// to another process (msedgewebview2.exe), but its root ancestor is the
	// target's own top-level window — the click must proceed (the wails
	// dogfood class; upstream click.rs judges reachability on GA_ROOT).
	clickReachRead = func(x, y int32) uint64 { return 0x6000 }
	clickReachRoot = func(hwnd uint64) (uint64, bool) { return uint64(target), true }
	clickReachOwner = win32.WindowOwnerPID
	batches.Store(0)
	if err := SendClickSynthesizedActiveMods(uint64(target), pointX, pointY, 1, "left"); err != nil {
		t.Fatalf("child-owned point with target root = %v, want the click to proceed", err)
	}
	if got := batches.Load(); got != 1 {
		t.Fatalf("SendInput batches = %d, want exactly 1 for the child-with-target-root point", got)
	}
	// The target process owns the point (the real owner read on the real
	// hwnd): the click proceeds to exactly one SendInput batch and no error.
	clickReachRead = func(x, y int32) uint64 { return uint64(target) }
	clickReachOwner = win32.WindowOwnerPID
	batches.Store(0)
	if err := SendClickSynthesizedActiveMods(uint64(target), pointX, pointY, 1, "left"); err != nil {
		t.Fatalf("target-owned point = %v, want the click to proceed", err)
	}
	if got := batches.Load(); got != 1 {
		t.Fatalf("SendInput batches = %d, want exactly 1 (move+down+up) for count=1", got)
	}
}

// ── pure helper pins (upstream mouse.rs / keyboard.rs test tables) ───────────

func TestWheelMouseData_SignedDeltaPerTick(t *testing.T) {
	for _, r := range []struct {
		ticks int32
		want  uint32
	}{
		{0, 0}, {1, 120}, {3, 360}, {-1, 0xFFFFFF88}, {-3, 0xFFFFFE98},
	} {
		if got := wheelMouseData(r.ticks); got != r.want {
			t.Fatalf("wheelMouseData(%d) = %#x, want %#x", r.ticks, got, r.want)
		}
	}
}

func TestCursorStillAtInjectedClick(t *testing.T) {
	if !cursorStillAtInjectedClick(-100, 200, -100, 200) ||
		!cursorStillAtInjectedClick(-98, 198, -100, 200) {
		t.Fatal("points within 2px must count as still at the click")
	}
	if cursorStillAtInjectedClick(-97, 200, -100, 200) ||
		cursorStillAtInjectedClick(-100, 203, -100, 200) {
		t.Fatal("points beyond 2px must count as moved")
	}
	if cursorStillAtInjectedClick(-2147483648, 0, 2147483647, 0) {
		t.Fatal("extremes must not wrap into still-at")
	}
}

func TestUIPI_LowerIntegrityTargetNotBlocked(t *testing.T) {
	// Our own process at medium integrity must never be reported blocked.
	if msg := PostMessageBlockedByUIPI(probeHwndSelfWindow()); msg != "" {
		t.Fatalf("own-process target reported blocked: %s", msg)
	}
}

// probeHwndSelfWindow finds any window owned by this process (the message
// window of the test binary is enough for the integrity comparison).
func probeHwndSelfWindow() uint64 {
	h := probeHwnd
	if h == 0 {
		// The console/message window: use the foreground window of our own
		// thread as a same-integrity stand-in when no probe window exists.
		fg, _, _ := procGetForegroundWindowInput.Call()
		h = fg
	}
	return uint64(h)
}

var procGetForegroundWindowInput = user32.NewProc("GetForegroundWindow")

// TestInput_TypeTextBatches types 40 units into the probe's checkbox-less
// variant: the assertion is on the SendInput batch count via the seam.
func TestInput_TypeTextBatches(t *testing.T) {
	var calls atomic.Int32
	prev := sendInputFn
	sendInputFn = func(_ unsafe.Pointer, count int, _ uintptr) (int, error) {
		calls.Add(1)
		return count, nil
	}
	t.Cleanup(func() { sendInputFn = prev })

	// 40 text units at BATCH_UNITS=16 → 3 SendInput calls.
	err := SendTextSynthesizedPacedAfterFocus(context.Background(), 0 /* hwnd checked below */, strings.Repeat("a", 40), func() error { return nil })
	// hwnd 0 is refused before any SendInput; drive with a real hwnd instead.
	if err == nil {
		t.Fatal("hwnd 0 must refuse")
	}
	calls.Store(0)
	// The probe window (when present) is foreground-able from our own process.
	stop, done := spawnNoActivateProbe(t)
	defer func() { close(stop); <-done }()
	// WS_EX_NOACTIVATE refuses before sending; drive the foreground of our
	// own thread instead by targeting the foreground window we can claim.
	target, _, _ := procGetForegroundWindowInput.Call()
	if target == 0 {
		t.Skip("no foreground window to type into")
	}
	if err := SendTextSynthesizedPacedAfterFocus(context.Background(), uint64(target), strings.Repeat("a", 40), func() error { return nil }); err != nil {
		t.Fatalf("batched type: %v", err)
	}
	if got := calls.Load(); got < 3 {
		t.Fatalf("SendInput calls = %d, want >= 3 (PlanChunks ranges)", got)
	}
}

var procGetCurrentThreadIdInput = testKernel32.NewProc("GetCurrentThreadId")

// TestInput_TransactionRunsInDo pins the thread discipline of the key/text
// transactions: every in-transaction step runs on one locked OS thread (an
// AttachThreadInput attach/detach pair must never straddle a goroutine
// migration), and a panicking step surfaces as the transaction's error
// instead of taking the daemon down.
func TestInput_TransactionRunsInDo(t *testing.T) {
	target, _, _ := procGetForegroundWindowInput.Call()
	if target == 0 {
		t.Skip("no foreground window to type into")
	}
	prevSend, prevGrant, prevMatch := sendInputFn, grantInputToken, fgTailMatch
	t.Cleanup(func() { sendInputFn, grantInputToken, fgTailMatch = prevSend, prevGrant, prevMatch })

	// A rejected tail on the first batch drives the resend rung, so the
	// transaction offers four steps to read the thread from: the batch
	// send, the foreground re-confirm, the token grant, the tail resend.
	var tids []uint32
	here := func() {
		tid, _, _ := procGetCurrentThreadIdInput.Call()
		tids = append(tids, uint32(tid))
	}
	calls := 0
	sendInputFn = func(_ unsafe.Pointer, count int, _ uintptr) (int, error) {
		here()
		calls++
		if calls == 1 {
			return count - 1, nil
		}
		return count, nil
	}
	grantInputToken = here
	fgTailMatch = func(*win32.ForegroundTarget, uint64) bool { here(); return true }
	if err := SendTextSynthesizedPacedAfterFocus(context.Background(), uint64(target), "ab", func() error { return nil }); err != nil {
		t.Fatalf("text transaction: %v", err)
	}
	if len(tids) != 4 {
		t.Fatalf("in-transaction thread reads = %d, want 4 (send, re-confirm, grant, resend)", len(tids))
	}
	for i, tid := range tids {
		if tid == 0 || tid != tids[0] {
			t.Fatalf("transaction step %d ran on thread %d, step 0 on %d: the transaction is not on one locked thread",
				i, tid, tids[0])
		}
	}

	// A panicking SendInput is the transaction's error, never a crash —
	// for the text and the key transaction alike.
	sendInputFn = func(_ unsafe.Pointer, count int, _ uintptr) (int, error) { panic("boom") }
	noopFocus := func() error { return nil }
	for _, send := range []struct {
		name string
		call func() error
	}{
		{"text", func() error {
			return SendTextSynthesizedPacedAfterFocus(context.Background(), uint64(target), "ab", noopFocus)
		}},
		{"key", func() error { return SendKeySynthesizedAfterFocus(uint64(target), "enter", nil, noopFocus) }},
	} {
		err := send.call()
		if err == nil || !strings.Contains(err.Error(), "input call panicked: boom") {
			t.Fatalf("%s transaction with a panicking SendInput = %v, want the contained error", send.name, err)
		}
	}
}

// TestInput_ClickForegroundRetry pins the post-click re-read loop: one
// lagging foreground read must be retried to a match (not refused), and a
// foreground held by a foreign window through the whole bound must refuse
// after exactly the bounded three reads.
func TestInput_ClickForegroundRetry(t *testing.T) {
	prevRead, prevMatch := fgAfterClickRead, fgAfterClickMatch
	t.Cleanup(func() { fgAfterClickRead, fgAfterClickMatch = prevRead, prevMatch })

	ft := &win32.ForegroundTarget{Hwnd: 0x1234, PID: 7}
	const thief = uint64(0xdead)
	// The staged relation reduces the real foreground rule to hwnd equality
	// on the fake hwnds; the loop under test only sees the seam results.
	fgAfterClickMatch = func(target *win32.ForegroundTarget, actual uint64) bool {
		return actual == target.Hwnd
	}
	// A lagging swap: read 1 reports the thief, read 2 the target.
	reads := 0
	fgAfterClickRead = func() uint64 {
		reads++
		if reads == 1 {
			return thief
		}
		return ft.Hwnd
	}
	if !foregroundAfterClickOK(ft) {
		t.Fatalf("lagging first read must retry to a match (reads=%d)", reads)
	}
	if reads != 2 {
		t.Fatalf("reads = %d, want exactly 2 (one miss, one match)", reads)
	}
	// A real theft: every read misses, and the loop reports it after the
	// bounded three.
	reads = 0
	fgAfterClickRead = func() uint64 {
		reads++
		return thief
	}
	if foregroundAfterClickOK(ft) {
		t.Fatal("a foreground held by a foreign window must not confirm the click")
	}
	if reads != 3 {
		t.Fatalf("reads = %d, want the bounded 3", reads)
	}
}

// TestInput_ClickSelfHealRetry pins the bounded re-front + WindowFromPoint-
// recheck + re-click ladder: the taskbar can hold the foreground at the
// post-click read after a verified re-front, and the earlier dispatches
// can insert without landing while every atPoint read still names the
// Button — contention between the swap and the dispatch, not park drift.
// One dispatch per attempt: a recovered transient costs at most
// clickDeliveryAttempts clicks at the point.
func TestInput_ClickSelfHealRetry(t *testing.T) {
	target, _, _ := procGetForegroundWindowInput.Call()
	if target == 0 {
		t.Skip("no foreground window to click at")
	}
	prevSend := sendInputFn
	prevRead, prevMatch := fgAfterClickRead, fgAfterClickMatch
	prevReach, prevOwner := clickReachRead, clickReachOwner
	prevRoot := clickReachRoot
	t.Cleanup(func() {
		sendInputFn = prevSend
		fgAfterClickRead, fgAfterClickMatch = prevRead, prevMatch
		clickReachRead, clickReachOwner = prevReach, prevOwner
		clickReachRoot = prevRoot
	})

	const thief = uint64(0xdead)
	var batches, probes atomic.Int32
	sendInputFn = func(_ unsafe.Pointer, count int, _ uintptr) (int, error) {
		batches.Add(1)
		return count, nil
	}
	fgAfterClickMatch = func(ft *win32.ForegroundTarget, actual uint64) bool {
		return actual == ft.Hwnd
	}
	fgAfterClickRead = func() uint64 { return uint64(target) }
	clickReachRead = func(x, y int32) uint64 {
		probes.Add(1)
		return uint64(target)
	}
	clickReachOwner = win32.WindowOwnerPID

	// Attempt 1's post-click check sees the thief through the bounded
	// re-reads; attempt 2 re-fronts, re-probes the point and re-dispatches to
	// a match.
	var postReads atomic.Int32
	fgAfterClickRead = func() uint64 {
		if postReads.Add(1) <= 3 {
			return thief
		}
		return uint64(target)
	}
	if err := SendClickSynthesizedActiveMods(uint64(target), 200, 150, 1, "left"); err != nil {
		t.Fatalf("attempt-2 recovery = %v, want nil", err)
	}
	if got := batches.Load(); got != 2 {
		t.Fatalf("SendInput batches = %d, want 2 (first dispatch + one re-click)", got)
	}
	if got := probes.Load(); got != 2 {
		t.Fatalf("WindowFromPoint probes = %d, want 2 (one recheck per attempt)", got)
	}

	// A theft that survives every attempt must surface the last refusal after
	// the bounded 3 dispatches.
	batches.Store(0)
	probes.Store(0)
	postReads.Store(0)
	fgAfterClickRead = func() uint64 { return thief }
	err := SendClickSynthesizedActiveMods(uint64(target), 200, 150, 1, "left")
	if err == nil || !strings.Contains(err.Error(), "foreground_unavailable") {
		t.Fatalf("persistent theft = %v, want the post-click foreground_unavailable refusal", err)
	}
	if got := batches.Load(); got != 3 {
		t.Fatalf("SendInput batches = %d, want the bounded 3", got)
	}
	if got := probes.Load(); got != 3 {
		t.Fatalf("WindowFromPoint probes = %d, want 3 (a recheck before every re-click)", got)
	}

	// The reach recheck re-runs before the re-click: an attempt-1 point whose
	// hit-test names a foreign window refuses without dispatching, and the
	// attempt-2 recheck naming the target lets the re-click through.
	batches.Store(0)
	probes.Store(0)
	fgAfterClickRead = func() uint64 { return uint64(target) }
	clickReachRead = func(x, y int32) uint64 {
		probes.Add(1)
		if probes.Load() == 1 {
			return thief
		}
		return uint64(target)
	}
	clickReachOwner = func(hwnd uint64) (uint32, bool) {
		if hwnd == thief {
			return 999, true
		}
		return win32.WindowOwnerPID(hwnd)
	}
	if err := SendClickSynthesizedActiveMods(uint64(target), 200, 150, 1, "left"); err != nil {
		t.Fatalf("reach recovery on attempt 2 = %v, want nil", err)
	}
	if got := batches.Load(); got != 1 {
		t.Fatalf("SendInput batches = %d, want 1 (attempt-1 point refused, attempt-2 re-click)", got)
	}
	if got := probes.Load(); got != 2 {
		t.Fatalf("WindowFromPoint probes = %d, want 2", got)
	}
}

// TestInput_TypeTextPartialInsertResend pins the partial-insert remedy
// ("inserted only 27 of 28" with GetLastError=ERROR_SUCCESS — a clean API
// status, the contended-drop class): re-confirm the foreground, re-grant
// the input token with the VK_NONAME pair, resend ONLY the rejected tail
// (rejected events never landed, so no duplicates), bounded at 2
// grant+resend attempts before the typed refusal; a lost foreground stops
// the resend entirely.
func TestInput_TypeTextPartialInsertResend(t *testing.T) {
	prevSend := sendInputFn
	prevGrant := grantInputToken
	prevMatch := fgTailMatch
	t.Cleanup(func() { sendInputFn, grantInputToken, fgTailMatch = prevSend, prevGrant, prevMatch })

	var calls, grants atomic.Int32
	sendInputFn = func(_ unsafe.Pointer, count int, _ uintptr) (int, error) {
		if calls.Add(1) == 1 {
			return count - 1, nil // one tail event rejected mid-batch
		}
		return count, nil // the rejected tail resent complete
	}
	grantInputToken = func() { grants.Add(1) }
	fgTailMatch = func(*win32.ForegroundTarget, uint64) bool { return true }

	target, _, _ := procGetForegroundWindowInput.Call()
	if target == 0 {
		t.Skip("no foreground window to type into")
	}
	// "hello-gbot-e2e": 14 units = 28 key events in one batch — the log's
	// 27-of-28 shape.
	if err := SendTextSynthesizedPacedAfterFocus(context.Background(), uint64(target), "hello-gbot-e2e", func() error { return nil }); err != nil {
		t.Fatalf("tail resend = %v, want nil", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("SendInput calls = %d, want 2 (batch + one tail resend)", got)
	}
	if got := grants.Load(); got != 1 {
		t.Fatalf("VK_NONAME grants = %d, want 1 (token re-granted before the resend)", got)
	}

	// A resend the system rejects again gets exactly one more grant+resend
	// (the bounded 2) and then completes.
	calls.Store(0)
	grants.Store(0)
	sendInputFn = func(_ unsafe.Pointer, count int, _ uintptr) (int, error) {
		switch calls.Add(1) {
		case 1:
			return count - 1, nil
		case 2:
			return 0, nil // the tail rejected once
		default:
			return count, nil
		}
	}
	if err := SendTextSynthesizedPacedAfterFocus(context.Background(), uint64(target), "hello-gbot-e2e", func() error { return nil }); err != nil {
		t.Fatalf("bounded resend = %v, want nil after the second grant+resend", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("SendInput calls = %d, want 3 (batch + the bounded 2 resends)", got)
	}
	if got := grants.Load(); got != 2 {
		t.Fatalf("VK_NONAME grants = %d, want the bounded 2", got)
	}

	// A third rejection must error, not loop forever.
	calls.Store(0)
	grants.Store(0)
	sendInputFn = func(_ unsafe.Pointer, count int, _ uintptr) (int, error) {
		if calls.Add(1) > 1 {
			return 0, nil // every resend rejected
		}
		return count - 1, nil
	}
	err := SendTextSynthesizedPacedAfterFocus(context.Background(), uint64(target), "hello-gbot-e2e", func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "SendInput inserted only 27 of 28") {
		t.Fatalf("persistent rejection = %v, want the 27-of-28 typed refusal", err)
	}
	if got := grants.Load(); got != 2 {
		t.Fatalf("VK_NONAME grants = %d, want exactly 2 before the refusal", got)
	}

	// A lost foreground stops the resend: no grant, no re-dispatch into the
	// window now in front, the typed refusal names the partial insert.
	calls.Store(0)
	grants.Store(0)
	fgTailMatch = func(*win32.ForegroundTarget, uint64) bool { return false }
	err = SendTextSynthesizedPacedAfterFocus(context.Background(), uint64(target), "hello-gbot-e2e", func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "SendInput inserted only 27 of 28") {
		t.Fatalf("lost-foreground partial = %v, want the 27-of-28 refusal", err)
	}
	if got := grants.Load(); got != 0 {
		t.Fatalf("VK_NONAME grants = %d, want 0 once the foreground is lost", got)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("SendInput calls = %d, want 1 (no re-dispatch into a foreign window)", got)
	}
}

// TestInput_DragRefusedBeforeDispatch pins the drag's activation gate: a
// child hwnd can never satisfy GetForegroundWindow() == target, so the
// activation rung refuses before any input, and the probe checkbox stays
// unchecked (a press at the point would have toggled it).
func TestInput_DragRefusedBeforeDispatch(t *testing.T) {
	stop, done := spawnNoActivateProbe(t)
	defer func() { close(stop); <-done }()
	procSetWindowPos.Call(probeHwnd, hwndTopmost, 0, 0, 0, 0,
		uintptr(swpNoActivate|swpNoMove|swpNoSize))
	covered := false
	// REAL-TIME: the 3s bound covers the wui window re-raising itself over the point (run 20261209-134842 skipped at 1.5s).
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if windowFromPoint(200, 150) == probeChildHwnd {
			covered = true
			break
		}
	}
	if !covered {
		t.Skip("probe checkbox did not cover the drag start within the bound")
	}

	prevSend := sendInputFn
	t.Cleanup(func() { sendInputFn = prevSend })
	var batches atomic.Int32
	sendInputFn = func(_ unsafe.Pointer, count int, _ uintptr) (int, error) {
		batches.Add(1)
		return count, nil
	}

	err := SendDragSynthesizedActiveMods(context.Background(), uint64(probeChildHwnd), 200, 150, 260, 150, 0, 4, "left", nil)
	if err == nil || !strings.Contains(err.Error(), "foreground_unavailable") ||
		!strings.Contains(err.Error(), "no mouse input was sent") {
		t.Fatalf("drag on a no-activate target = %v, want the pre-dispatch foreground_unavailable refusal", err)
	}
	if batches.Load() != 0 {
		t.Fatalf("SendInput batches = %d, want 0 (refusal before any dispatch)", batches.Load())
	}
	// The checkbox must come out UNCHECKED: the refusal predates the press.
	// BST_FOCUS may ride along (the activation assist's attach focuses the
	// child — see TestInput_ForegroundRefused); only a check means a landed
	// click.
	r, _, _ := procSendMessageW.Call(probeChildHwnd, bmGetCheck, 0, 0)
	if int32(r)&bstChecked != 0 {
		t.Fatalf("checkbox state = %d after a refusal that promised no mouse input: the drag's press landed anyway", int32(r))
	}
}

// TestInput_DragReachGate pins the start-point reach probe: a point whose
// hit-test names another pid (or no window at all) refuses before any
// SendInput batch, a target-owned point proceeds.
func TestInput_DragReachGate(t *testing.T) {
	target, _, _ := procGetForegroundWindowInput.Call()
	if target == 0 {
		t.Skip("no foreground window to drag in")
	}
	prevSend := sendInputFn
	prevReach, prevOwner := clickReachRead, clickReachOwner
	t.Cleanup(func() {
		sendInputFn = prevSend
		clickReachRead, clickReachOwner = prevReach, prevOwner
	})
	var batches atomic.Int32
	sendInputFn = func(_ unsafe.Pointer, count int, _ uintptr) (int, error) {
		batches.Add(1)
		return count, nil
	}

	clickReachRead = func(x, y int32) uint64 { return 0x5150 }
	clickReachOwner = func(hwnd uint64) (uint32, bool) { return 999, true }
	err := SendDragSynthesizedActiveMods(context.Background(), uint64(target), 200, 150, 260, 150, 0, 4, "left", nil)
	if err == nil || !strings.Contains(err.Error(), "drag start not reachable at (200,150)") {
		t.Fatalf("foreign-owner start = %v, want the typed not-reachable refusal at (200,150)", err)
	}
	if !strings.Contains(err.Error(), "pid 999") {
		t.Fatalf("refusal = %v, want the actual pid 999 named", err)
	}
	if batches.Load() != 0 {
		t.Fatalf("SendInput batches = %d, want 0 (refusal before any dispatch)", batches.Load())
	}

	clickReachOwner = func(hwnd uint64) (uint32, bool) { return 0, false }
	err = SendDragSynthesizedActiveMods(context.Background(), uint64(target), 200, 150, 260, 150, 0, 4, "left", nil)
	if err == nil || !strings.Contains(err.Error(), "no window is hit-testable") {
		t.Fatalf("uncovered start = %v, want the no-window not-reachable refusal", err)
	}
	if batches.Load() != 0 {
		t.Fatalf("SendInput batches = %d, want 0 on the uncovered point", batches.Load())
	}

	// The target owns the start point: the drag proceeds (batch counts are
	// TestInput_DragBatchSequence's job; this only pins the gate opens).
	clickReachRead = func(x, y int32) uint64 { return uint64(target) }
	clickReachOwner = win32.WindowOwnerPID
	batches.Store(0)
	if err := SendDragSynthesizedActiveMods(context.Background(), uint64(target), 200, 150, 260, 150, 0, 1, "left", nil); err != nil {
		t.Fatalf("target-owned start = %v, want the drag to proceed", err)
	}
	if got := batches.Load(); got < 3 {
		t.Fatalf("SendInput batches = %d, want at least prelude+moves+release = 3", got)
	}
}

// TestInput_DragBatchSequence decodes every batch the drag inserts: the
// prelude carries move+down at the normalized start, each step one
// MOUSEEVENTF_MOVE record along the interpolated path, the release one
// button-up record at the normalized target, and held modifiers wrap the
// stroke as keyboard batches (downs before, reversed ups after).
func TestInput_DragBatchSequence(t *testing.T) {
	target, _, _ := procGetForegroundWindowInput.Call()
	if target == 0 {
		t.Skip("no foreground window to drag in")
	}
	prevSend := sendInputFn
	prevReach, prevOwner := clickReachRead, clickReachOwner
	t.Cleanup(func() {
		sendInputFn = prevSend
		clickReachRead, clickReachOwner = prevReach, prevOwner
	})
	clickReachRead = func(x, y int32) uint64 { return uint64(target) }
	clickReachOwner = win32.WindowOwnerPID

	const mouseSize = unsafe.Sizeof(mouseInput{})
	type batch struct {
		kind    byte // 'm' or 'k'
		records []mouseInput
		keys    []keyboardInput
	}
	var batches []batch
	// INPUT records are all 40 bytes (mouse and keyboard share the union
	// size), so the cbSize argument cannot classify a batch — the decoded
	// record's Type field does (0 = mouse, 1 = keyboard).
	sendInputFn = func(p unsafe.Pointer, count int, size uintptr) (int, error) {
		b := batch{}
		if size != mouseSize {
			t.Errorf("SendInput cbSize = %d, want the 40-byte INPUT size", size)
			return count, nil
		}
		decoded := append([]mouseInput(nil), (*[1 << 8]mouseInput)(p)[:count]...)
		if len(decoded) == 0 {
			t.Fatal("a batch arrived with 0 records")
			return count, nil
		}
		if decoded[0].Type == inputKeyboard {
			b.kind = 'k'
			keys := append([]keyboardInput(nil), (*[1 << 8]keyboardInput)(p)[:count]...)
			b.keys = keys
		} else {
			b.kind = 'm'
			b.records = decoded
		}
		batches = append(batches, b)
		return count, nil
	}

	m := win32.Metrics()
	norm := func(sx, sy int32) (int32, int32) {
		return engine.ToVirtualdeskAbsolute(sx, sy, m.VirtX, m.VirtY, max(m.VirtW, 1), max(m.VirtH, 1))
	}
	const fromX, fromY, toX, toY = int32(200), int32(150), int32(260), int32(210)
	const steps = 4
	if err := SendDragSynthesizedActiveMods(context.Background(), uint64(target), fromX, fromY, toX, toY, 0, steps, "left", []string{"ctrl"}); err != nil {
		t.Fatalf("modified drag = %v, want nil", err)
	}

	// k(down) m(prelude: move+down) m m m m (steps moves) m(release) k(up).
	var shape []byte
	for _, b := range batches {
		shape = append(shape, b.kind)
	}
	wantShape := "k" + "m" + "mmmm" + "m" + "k"
	if string(shape) != wantShape {
		t.Fatalf("batch shape = %q, want %q", string(shape), wantShape)
	}

	nfx, nfy := norm(fromX, fromY)
	prelude := batches[1].records
	if len(prelude) != 2 {
		t.Fatalf("prelude records = %d, want 2 (move, down)", len(prelude))
	}
	if prelude[0].Mouse.DX != nfx || prelude[0].Mouse.Dy != nfy ||
		prelude[0].Mouse.DWFlags != mouseeventfMove|mouseeventfAbsolute|mouseeventfVirtualdesk {
		t.Fatalf("prelude move = %+v, want the normalized start (%d,%d) with MOVE|ABSOLUTE|VIRTUALDESK", prelude[0], nfx, nfy)
	}
	if prelude[1].Mouse.DWFlags != mouseeventfLeftdown|mouseeventfAbsolute|mouseeventfVirtualdesk {
		t.Fatalf("prelude down flags = %#x, want LEFTDOWN|ABSOLUTE|VIRTUALDESK", prelude[1].Mouse.DWFlags)
	}
	// The i-th move record sits at the i-th interpolated point.
	for i := 1; i <= steps; i++ {
		wantX, wantY := engine.DragPathPoint(fromX, fromY, toX, toY, i, steps)
		nx, ny := norm(wantX, wantY)
		got := batches[1+i].records
		if len(got) != 1 || got[0].Mouse.DX != nx || got[0].Mouse.Dy != ny ||
			got[0].Mouse.DWFlags != mouseeventfMove|mouseeventfAbsolute|mouseeventfVirtualdesk {
			t.Fatalf("move %d = %+v, want the normalized interpolated point (%d,%d)", i, got, nx, ny)
		}
	}
	ntx, nty := norm(toX, toY)
	release := batches[2+steps].records
	if len(release) != 1 || release[0].Mouse.DX != ntx || release[0].Mouse.Dy != nty ||
		release[0].Mouse.DWFlags != mouseeventfLeftup|mouseeventfAbsolute|mouseeventfVirtualdesk {
		t.Fatalf("release = %+v, want the normalized target (%d,%d) with LEFTUP|ABSOLUTE|VIRTUALDESK", release, ntx, nty)
	}
	// The held modifier: one down record, one (reversed) up record, both
	// carrying the VK scancode.
	if len(batches[0].keys) != 1 || len(batches[len(batches)-1].keys) != 1 {
		t.Fatalf("modifier batches = %d/%d records, want 1/1",
			len(batches[0].keys), len(batches[len(batches)-1].keys))
	}
	if batches[0].keys[0].Key.DWFlags&keyeventfKeyUp != 0 ||
		batches[len(batches)-1].keys[0].Key.DWFlags&keyeventfKeyUp == 0 {
		t.Fatalf("modifier records flags = %#x/%#x, want down first, KEYEVENTF_KEYUP last",
			batches[0].keys[0].Key.DWFlags, batches[len(batches)-1].keys[0].Key.DWFlags)
	}
}

// TestInput_DragShortInsertsRefuse pins the partial-insert refusals: a
// rejected modifier batch refuses before any mouse input (the release
// attempt runs), a rejected prelude never pressed the button, and a
// release that fails twice reports the held button instead of restoring
// the cursor over it.
func TestInput_DragShortInsertsRefuse(t *testing.T) {
	target, _, _ := procGetForegroundWindowInput.Call()
	if target == 0 {
		t.Skip("no foreground window to drag in")
	}
	prevSend := sendInputFn
	prevReach, prevOwner := clickReachRead, clickReachOwner
	t.Cleanup(func() {
		sendInputFn = prevSend
		clickReachRead, clickReachOwner = prevReach, prevOwner
	})
	clickReachRead = func(x, y int32) uint64 { return uint64(target) }
	clickReachOwner = win32.WindowOwnerPID

	// A batch classifies by its decoded Type (see DragBatchSequence); the
	// cases below script which batch inserts short. With both knobs unset,
	// the FIRST keyboard batch inserts nothing — the rejected-modifiers
	// case's default.
	const mouseSize = unsafe.Sizeof(mouseInput{})
	mouseBatches, keyBatches := 0, 0
	failFirstMouse := false
	failMouseBatch := 0 // exactly this 1-based mouse batch inserts nothing
	failMouseFrom := 0  // mouse batches from this 1-based index insert nothing
	sendInputFn = func(p unsafe.Pointer, count int, size uintptr) (int, error) {
		if size != mouseSize {
			t.Fatalf("SendInput cbSize = %d, want the 40-byte INPUT size", size)
		}
		kind := (*mouseInput)(p).Type
		if kind == inputKeyboard {
			keyBatches++
			if failFirstMouse {
				return count, nil
			}
			if keyBatches == 1 {
				return 0, nil
			}
			return count, nil
		}
		mouseBatches++
		if failFirstMouse && mouseBatches == 1 {
			return 0, nil
		}
		if failMouseBatch != 0 && mouseBatches == failMouseBatch {
			return 0, nil
		}
		if failMouseFrom != 0 && mouseBatches >= failMouseFrom {
			return 0, nil
		}
		return count, nil
	}

	// A rejected modifier batch: the release attempt runs (2 keyboard
	// batches), no mouse input at all.
	err := SendDragSynthesizedActiveMods(context.Background(), uint64(target), 200, 150, 260, 150, 0, 2, "left", []string{"ctrl"})
	if err == nil || !strings.Contains(err.Error(), "0/1 modifier key presses") ||
		!strings.Contains(err.Error(), "no mouse input was sent") {
		t.Fatalf("rejected modifiers = %v, want the typed refusal", err)
	}
	if keyBatches != 2 || mouseBatches != 0 {
		t.Fatalf("batches = %d keyboard / %d mouse, want 2/0 (down attempt + release, no mouse)", keyBatches, mouseBatches)
	}

	// A rejected prelude: records insert in order, so the button was never
	// pressed; the modifiers are released and the error says so.
	keyBatches, mouseBatches = 0, 0
	failFirstMouse = true
	err = SendDragSynthesizedActiveMods(context.Background(), uint64(target), 200, 150, 260, 150, 0, 2, "left", []string{"ctrl"})
	if err == nil || !strings.Contains(err.Error(), "drag-prelude inserted 0/2 events") {
		t.Fatalf("rejected prelude = %v, want the typed refusal", err)
	}
	if keyBatches != 2 || mouseBatches != 1 {
		t.Fatalf("batches = %d keyboard / %d mouse, want 2/1 (mods down+up, failed prelude)", keyBatches, mouseBatches)
	}
	failFirstMouse = false

	// A release that fails twice: the error names the held button and the
	// last cursor position, and exactly two release attempts ran.
	keyBatches, mouseBatches = 0, 0
	failMouseFrom = 3 // prelude(1), move(2): insert; release(3+): reject
	err = SendDragSynthesizedActiveMods(context.Background(), uint64(target), 200, 150, 260, 150, 0, 2, "left", nil)
	if err == nil || !strings.Contains(err.Error(), "button may still be held") {
		t.Fatalf("failed release = %v, want the held-button refusal", err)
	}
	if keyBatches != 0 || mouseBatches != 5 { // prelude, 2 moves, 2 release attempts
		t.Fatalf("batches = %d keyboard / %d mouse, want 0/5", keyBatches, mouseBatches)
	}

	// Moves that stop inserting (the release still lands): the button comes
	// off, and the error reports the truncated path.
	keyBatches, mouseBatches = 0, 0
	failMouseFrom = 0
	failMouseBatch = 2 // the first interpolated move rejects
	err = SendDragSynthesizedActiveMods(context.Background(), uint64(target), 200, 150, 260, 150, 0, 2, "left", nil)
	if err == nil || !strings.Contains(err.Error(), "fewer drag moves than expected") ||
		!strings.Contains(err.Error(), "button was released") {
		t.Fatalf("rejected move = %v, want the typed refusal", err)
	}
	if mouseBatches != 3 { // prelude, failed move, release — no release retry
		t.Fatalf("mouse batches = %d, want 3", mouseBatches)
	}
}

// TestInput_SendBatchesDecodeAsRecords pins the SendInput packing: the OS
// reads count INPUT-sized records from the base address, and a []*T's base
// address points at the pointer slots themselves — the decoded records are
// heap addresses, which SendInput counts but never delivers (every verdict
// counted its events while the fixture's Edit never grew and the cursor
// stayed at its pre-click spot), so the batch helpers must repack into a
// contiguous value array before the syscall.
func TestInput_SendBatchesDecodeAsRecords(t *testing.T) {
	// INPUT's union is sized by its largest member (MOUSEINPUT), so both
	// records must be exactly 40 bytes on x64 — SendInput validates cbSize
	// per batch and rejects everything otherwise (the keyboard-only
	// 0-inserted failure). A mutant shrinking either struct must not survive:
	// producer and decoder here mutate together.
	if got := unsafe.Sizeof(mouseInput{}); got != 40 {
		t.Fatalf("sizeof(mouseInput) = %d, want 40 (INPUT union size)", got)
	}
	if got := unsafe.Sizeof(keyboardInput{}); got != 40 {
		t.Fatalf("sizeof(keyboardInput) = %d, want 40 (INPUT union size)", got)
	}
	prev := sendInputFn
	t.Cleanup(func() { sendInputFn = prev })
	var decodedMouse []mouseInput
	sendInputFn = func(p unsafe.Pointer, count int, _ uintptr) (int, error) {
		decodedMouse = append([]mouseInput(nil), (*[1 << 8]mouseInput)(p)[:count]...)
		return count, nil
	}
	move := &mouseInput{Type: inputMouse, Mouse: mousePayload{
		DX: 123, Dy: 456, DWFlags: mouseeventfMove | mouseeventfAbsolute | mouseeventfVirtualdesk,
	}}
	down := &mouseInput{Type: inputMouse, Mouse: mousePayload{DWFlags: mouseeventfLeftdown}}
	up := &mouseInput{Type: inputMouse, Mouse: mousePayload{DWFlags: mouseeventfLeftup}}
	if !sendMouse([]*mouseInput{move, down, up}) {
		t.Fatal("sendMouse reported a rejected batch")
	}
	if len(decodedMouse) != 3 {
		t.Fatalf("decoded %d records, want 3", len(decodedMouse))
	}
	if decodedMouse[0].Type != inputMouse || decodedMouse[0].Mouse.DX != 123 ||
		decodedMouse[0].Mouse.Dy != 456 ||
		decodedMouse[0].Mouse.DWFlags != mouseeventfMove|mouseeventfAbsolute|mouseeventfVirtualdesk {
		t.Fatalf("move record decoded as %+v — the batch is not packed as INPUT records", decodedMouse[0])
	}
	if decodedMouse[1].Mouse.DWFlags != mouseeventfLeftdown || decodedMouse[2].Mouse.DWFlags != mouseeventfLeftup {
		t.Fatalf("button records decoded as flags %#x/%#x", decodedMouse[1].Mouse.DWFlags, decodedMouse[2].Mouse.DWFlags)
	}

	var decodedKeyboard []keyboardInput
	sendInputFn = func(p unsafe.Pointer, count int, _ uintptr) (int, error) {
		decodedKeyboard = append([]keyboardInput(nil), (*[1 << 8]keyboardInput)(p)[:count]...)
		return count, nil
	}
	unit := &keyboardInput{Type: inputKeyboard, Key: keyPayload{WVk: 0x41, DWFlags: keyeventfKeyUp}}
	sent, err := sendKeyboardBatch([]*keyboardInput{unit, unit})
	if err != nil || sent != 2 {
		t.Fatalf("sendKeyboardBatch = (%d, %v), want (2, nil)", sent, err)
	}
	if len(decodedKeyboard) != 2 || decodedKeyboard[0].Type != inputKeyboard ||
		decodedKeyboard[0].Key.WVk != 0x41 || decodedKeyboard[0].Key.DWFlags != keyeventfKeyUp {
		t.Fatalf("key records decoded as %+v — the batch is not packed as INPUT records", decodedKeyboard)
	}
}
