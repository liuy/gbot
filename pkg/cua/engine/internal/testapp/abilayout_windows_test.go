//go:build windows

package main

import (
	"testing"
	"unsafe"
)

// The fixture app's hand-declared syscall structs pinned against the
// winuser.h amd64 layouts.

func TestTestappABILayout(t *testing.T) {
	var (
		m msg
		c wndclassexw
		p point
	)
	pins := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		// MSG: GetMessageW writes 48 bytes through &m; a wider struct hides
		// the drift instead of failing loudly.
		{"msg.sizeof", unsafe.Sizeof(m), 48},
		{"msg.hwnd", unsafe.Offsetof(m.hwnd), 0},
		{"msg.message", unsafe.Offsetof(m.message), 8},
		{"msg.wParam", unsafe.Offsetof(m.wParam), 16},
		{"msg.lParam", unsafe.Offsetof(m.lParam), 24},
		{"msg.time", unsafe.Offsetof(m.time), 32},
		{"msg.pt", unsafe.Offsetof(m.pt), 36},

		// WNDCLASSEXW: cbSize must equal 80 or RegisterClassExW refuses.
		{"wndclassexw.sizeof", unsafe.Sizeof(c), 80},
		{"wndclassexw.cbSize", unsafe.Offsetof(c.cbSize), 0},
		{"wndclassexw.style", unsafe.Offsetof(c.style), 4},
		{"wndclassexw.lpfnWndProc", unsafe.Offsetof(c.lpfnWndProc), 8},
		{"wndclassexw.cbClsExtra", unsafe.Offsetof(c.cbClsExtra), 16},
		{"wndclassexw.cbWndExtra", unsafe.Offsetof(c.cbWndExtra), 20},
		{"wndclassexw.hInstance", unsafe.Offsetof(c.hInstance), 24},
		{"wndclassexw.hIcon", unsafe.Offsetof(c.hIcon), 32},
		{"wndclassexw.hCursor", unsafe.Offsetof(c.hCursor), 40},
		{"wndclassexw.hbrBackground", unsafe.Offsetof(c.hbrBackground), 48},
		{"wndclassexw.lpszMenuName", unsafe.Offsetof(c.lpszMenuName), 56},
		{"wndclassexw.lpszClassName", unsafe.Offsetof(c.lpszClassName), 64},
		{"wndclassexw.hIconSm", unsafe.Offsetof(c.hIconSm), 72},

		{"point.sizeof", unsafe.Sizeof(p), 8},
	}
	for _, p := range pins {
		if p.got != p.want {
			t.Errorf("%s = %d, want %d", p.name, p.got, p.want)
		}
	}
}
