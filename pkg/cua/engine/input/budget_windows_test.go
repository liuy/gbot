//go:build windows

package input

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/liuy/gbot/pkg/cua/engine/win32"
)

// TestInput_TypeTextBudgetCancel pins the chunk loop's budget exit: the
// caller's budget expiring mid-text must abandon the remaining chunks with
// the typed-so-far progress named, instead of streaming every batch into a
// call whose budget already died.
func TestInput_TypeTextBudgetCancel(t *testing.T) {
	target, _, _ := procGetForegroundWindowInput.Call()
	if target == 0 {
		t.Skip("no foreground window to type into")
	}
	prevSend := sendInputFn
	t.Cleanup(func() { sendInputFn = prevSend })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var sends atomic.Int32
	sendInputFn = func(_ unsafe.Pointer, count int, _ uintptr) (int, error) {
		if sends.Add(1) == 1 {
			cancel() // the budget expires right after the first chunk lands
		}
		return count, nil
	}
	// 40 text units = 3 chunks of ≤16 (BatchUnits); the budget expires after
	// chunk 1, so chunks 2-3 must never be sent.
	err := SendTextSynthesizedAfterFocus(ctx, uint64(target), strings.Repeat("a", 40), func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "typed 16 of 40 characters before the budget expired") {
		t.Fatalf("budget-expired type = %v, want the typed-16-of-40 progress refusal", err)
	}
	if got := sends.Load(); got != 1 {
		t.Fatalf("SendInput batches = %d, want exactly 1 (chunks 2-3 abandoned)", got)
	}
}

// TestInput_DragBudgetCancel pins the step loop's budget exit: the caller's
// budget expiring mid-path must stop the interpolation with the moved-so-far
// progress named — and still land the button release, since an abort that
// left the button held would wedge the desktop pointer state.
func TestInput_DragBudgetCancel(t *testing.T) {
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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mouseBatches atomic.Int32
	var releaseFlags uint32
	sendInputFn = func(p unsafe.Pointer, count int, _ uintptr) (int, error) {
		if (*mouseInput)(p).Type != inputMouse {
			return count, nil
		}
		n := mouseBatches.Add(1)
		if n == 2 {
			cancel() // the first interpolated move just landed: budget expires now
		}
		if n == 3 {
			releaseFlags = (*mouseInput)(p).Mouse.DWFlags
		}
		return count, nil
	}
	const steps = 8
	err := SendDragSynthesizedActiveMods(ctx, uint64(target), 200, 150, 260, 210, 0, steps, "left", nil)
	if err == nil || !strings.Contains(err.Error(), "moved 1 of 8 drag steps before the budget expired") {
		t.Fatalf("budget-expired drag = %v, want the moved-1-of-8 progress refusal", err)
	}
	// prelude + the one landed move + the release: the abort must still
	// release the held button.
	if got := mouseBatches.Load(); got != 3 {
		t.Fatalf("mouse batches = %d, want 3 (prelude, 1 move, release)", got)
	}
	if releaseFlags != mouseeventfLeftup|mouseeventfAbsolute|mouseeventfVirtualdesk {
		t.Fatalf("release flags = %#x, want LEFTUP|ABSOLUTE|VIRTUALDESK (the button must not stay held)", releaseFlags)
	}
}

// TestInput_TypeTextUnexpiredBudgetCompletes pins the healthy path: a budget
// that never fires must not alter the batched delivery (3 chunks = 3 sends,
// nil error) — the budget exit is an abort path only.
func TestInput_TypeTextUnexpiredBudgetCompletes(t *testing.T) {
	target, _, _ := procGetForegroundWindowInput.Call()
	if target == 0 {
		t.Skip("no foreground window to type into")
	}
	prevSend := sendInputFn
	t.Cleanup(func() { sendInputFn = prevSend })
	var sends atomic.Int32
	sendInputFn = func(_ unsafe.Pointer, count int, _ uintptr) (int, error) {
		sends.Add(1)
		return count, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // REAL-TIME: generous healthy-path budget
	defer cancel()
	if err := SendTextSynthesizedAfterFocus(ctx, uint64(target), strings.Repeat("a", 40), func() error { return nil }); err != nil {
		t.Fatalf("unexpired-budget type = %v, want nil", err)
	}
	if got := sends.Load(); got != 3 {
		t.Fatalf("SendInput batches = %d, want 3 (all chunks delivered)", got)
	}
}
