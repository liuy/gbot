//go:build windows

package win32

import (
	"testing"
	"unsafe"
)

// The package's hand-declared syscall structs pinned against the winuser.h /
// tlhelp32.h amd64 layouts (windows crate 0.61.3 + mingw headers agree).
// windows.GUID and anything else x/sys/windows provides is exempt — not
// hand-declared. SendMessageTimeoutW's OUT slot is a plain uintptr, GetCursorPos
// has no struct here: nothing else crosses a boundary.

func TestWin32ABILayout(t *testing.T) {
	var (
		r  rect
		e  processEntry32W
		sm ScreenMetrics
	)
	pins := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		// RECT: every DwmGetWindowAttribute / GetWindowRect out-buffer.
		{"rect.sizeof", unsafe.Sizeof(r), 16},
		{"rect.Left", unsafe.Offsetof(r.Left), 0},
		{"rect.Top", unsafe.Offsetof(r.Top), 4},
		{"rect.Right", unsafe.Offsetof(r.Right), 8},
		{"rect.Bottom", unsafe.Offsetof(r.Bottom), 12},

		// PROCESSENTRY32W: Process32FirstW/NextW read the whole record
		// (dwSize must equal 568; the ULONG_PTR heap-id field forces the
		// 4-byte pad at 12 and the 8-byte tail pad after szExeFile).
		{"processEntry32W.sizeof", unsafe.Sizeof(e), 568},
		{"processEntry32W.Size", unsafe.Offsetof(e.Size), 0},
		{"processEntry32W.Usage", unsafe.Offsetof(e.Usage), 4},
		{"processEntry32W.ProcessID", unsafe.Offsetof(e.ProcessID), 8},
		{"processEntry32W.DefaultHeapID", unsafe.Offsetof(e.DefaultHeapID), 16},
		{"processEntry32W.ModuleID", unsafe.Offsetof(e.ModuleID), 24},
		{"processEntry32W.Threads", unsafe.Offsetof(e.Threads), 28},
		{"processEntry32W.ParentProcessID", unsafe.Offsetof(e.ParentProcessID), 32},
		{"processEntry32W.PriClassBase", unsafe.Offsetof(e.PriClassBase), 36},
		{"processEntry32W.Flags", unsafe.Offsetof(e.Flags), 40},
		{"processEntry32W.ExeFile", unsafe.Offsetof(e.ExeFile), 44},
	}
	for _, p := range pins {
		if p.got != p.want {
			t.Errorf("%s = %d, want %d", p.name, p.got, p.want)
		}
	}

	// WindowFromPoint takes POINT BY VALUE: the single 8-byte integer slot
	// carries x in the low dword, y in the high dword. A pointer here made
	// every hit-test answer 0 (the historical POINT-by-pointer bug).
	if got, want := packPoint(-1, 2), uintptr(0x00000002ffffffff); got != want {
		t.Errorf("packPoint(-1, 2) = %#x, want %#x", got, want)
	}
	if got, want := packPoint(100, 0), uintptr(100); got != want {
		t.Errorf("packPoint(100, 0) = %#x, want %#x", got, want)
	}
	// ScreenMetrics is Go-side only; pinned so the struct's pure-Go shape
	// (six int32s) cannot silently drift into FFI territory.
	if unsafe.Sizeof(sm) != 24 {
		t.Errorf("ScreenMetrics.sizeof = %d, want 24", unsafe.Sizeof(sm))
	}
}
