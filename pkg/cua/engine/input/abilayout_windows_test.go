//go:build windows

package input

import (
	"testing"
	"unsafe"
)

// The package's hand-declared syscall structs pinned against the winuser.h
// amd64 layouts (windows crate 0.61.3 + mingw winuser.h agree). Any struct
// x/sys/windows provides (windows.INPUT, windows.Tokenmandatorylabel in
// uipi.go) is exempt — it is not hand-declared.

func TestInputABILayout(t *testing.T) {
	var (
		gui    guiThreadInfo
		mInput mouseInput
		mPay   mousePayload
		kInput keyboardInput
		kPay   keyPayload
		pt     struct{ X, Y int32 }
		rc     rect
	)
	pins := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		// GUITHREADINFO: cbSize, flags, hwndActive, hwndFocus, hwndCapture,
		// hwndMenuOwner, hwndMoveSize, hwndCaret, rcCaret.
		{"guiThreadInfo.sizeof", unsafe.Sizeof(gui), 72},
		{"guiThreadInfo.CBSize", unsafe.Offsetof(gui.CBSize), 0},
		{"guiThreadInfo.Flags", unsafe.Offsetof(gui.Flags), 4},
		{"guiThreadInfo.HwndActive", unsafe.Offsetof(gui.HwndActive), 8},
		{"guiThreadInfo.HwndFocus", unsafe.Offsetof(gui.HwndFocus), 16},
		{"guiThreadInfo.HwndCapture", unsafe.Offsetof(gui.HwndCapture), 24},
		{"guiThreadInfo.HwndMenuOwner", unsafe.Offsetof(gui.HwndMenuOwner), 32},
		{"guiThreadInfo.HwndMoveSize", unsafe.Offsetof(gui.HwndMoveSize), 40},
		{"guiThreadInfo.HwndCaret", unsafe.Offsetof(gui.HwndCaret), 48},
		{"guiThreadInfo.RcCaret", unsafe.Offsetof(gui.RcCaret), 56},

		// INPUT / MOUSEINPUT: SendInput validates cbSize against 40.
		{"mouseInput.sizeof", unsafe.Sizeof(mInput), 40},
		{"mouseInput.Type", unsafe.Offsetof(mInput.Type), 0},
		{"mouseInput.Mouse", unsafe.Offsetof(mInput.Mouse), 8},
		{"mousePayload.sizeof", unsafe.Sizeof(mPay), 32},
		{"mousePayload.DWExtraInfo", unsafe.Offsetof(mPay.DWExtraInfo), 24},

		// INPUT / KEYBDINPUT: the keyboard batch passes a KEYBDINPUT-sized
		// payload inside the full 40-byte INPUT-sized record.
		{"keyboardInput.sizeof", unsafe.Sizeof(kInput), 40},
		{"keyboardInput.Type", unsafe.Offsetof(kInput.Type), 0},
		{"keyboardInput.Key", unsafe.Offsetof(kInput.Key), 8},
		{"keyPayload.sizeof", unsafe.Sizeof(kPay), 24},
		{"keyPayload.WVk", unsafe.Offsetof(kPay.WVk), 0},
		{"keyPayload.WScan", unsafe.Offsetof(kPay.WScan), 2},
		{"keyPayload.DWFlags", unsafe.Offsetof(kPay.DWFlags), 4},
		{"keyPayload.Time", unsafe.Offsetof(kPay.Time), 8},
		{"keyPayload.DWExtraInfo", unsafe.Offsetof(kPay.DWExtraInfo), 16},

		// GetCursorPos writes 8 bytes (POINT).
		{"point.sizeof", unsafe.Sizeof(pt), 8},
		{"rect.sizeof", unsafe.Sizeof(rc), 16},
	}
	for _, p := range pins {
		if p.got != p.want {
			t.Errorf("%s = %d, want %d", p.name, p.got, p.want)
		}
	}
}
