//go:build windows

package uia

import (
	"testing"
	"unsafe"
)

// The package's hand-declared data structs pinned against the oleauto.h /
// UIAutomationClient.h amd64 layouts (the vtable slot offsets have their own
// pin in vtables_test.go). VARIANT matters twice: GetCachedPropertyValue(Ex)
// write a full 24-byte VARIANT through the out slot — a shorter buffer lets
// the callee overwrite past it — and the union readers reinterpret the
// pointer slot as BSTR/bool/I4, which only works if the union sits at 8.
// windows.GUID is x/sys-provided — exempt.

func TestUIAABILayout(t *testing.T) {
	var (
		v variantLayout
		r uiaRect
	)
	pins := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		// VARIANT: vt + 3 reserved WORDs, the union at offset 8, padded to 24.
		{"variantLayout.sizeof", unsafe.Sizeof(v), 24},
		{"variantLayout.vt", unsafe.Offsetof(v.vt), 0},
		{"variantLayout.p", unsafe.Offsetof(v.p), 8},

		// UIA_RECT: get_Current/CachedBoundingRectangle write 16 raw bytes.
		{"uiaRect.sizeof", unsafe.Sizeof(r), 16},
		{"uiaRect.Left", unsafe.Offsetof(r.Left), 0},
		{"uiaRect.Top", unsafe.Offsetof(r.Top), 4},
		{"uiaRect.Right", unsafe.Offsetof(r.Right), 8},
		{"uiaRect.Bottom", unsafe.Offsetof(r.Bottom), 12},
	}
	for _, p := range pins {
		if p.got != p.want {
			t.Errorf("%s = %d, want %d", p.name, p.got, p.want)
		}
	}
}
