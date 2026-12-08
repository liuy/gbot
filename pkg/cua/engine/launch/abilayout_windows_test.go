//go:build windows

package launch

import (
	"testing"
	"unsafe"
)

// The package's hand-declared syscall structs not covered by the existing
// pins (helper_windows_test.go pins shellExecuteInfoW's 16 offsets; launch_
// test.go pins the generated vtable slot offsets) — propertyKey is the
// remaining struct whose memory crosses a boundary: IShellItem2::GetString
// reads it as REFPROPERTYKEY, so a drifted size hands the callee a misaligned
// fmtid/pid pair. windows.GUID (16 bytes) and windows.StartupInfo are
// x/sys-provided — exempt.

func TestLaunchABILayout(t *testing.T) {
	var key propertyKey
	pins := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		// PROPERTYKEY = fmtid (GUID) + pid (DWORD), 4-aligned: 20 bytes.
		{"propertyKey.sizeof", unsafe.Sizeof(key), 20},
		{"propertyKey.fmtid", unsafe.Offsetof(key.fmtid), 0},
		{"propertyKey.pid", unsafe.Offsetof(key.pid), 16},
	}
	for _, p := range pins {
		if p.got != p.want {
			t.Errorf("%s = %d, want %d", p.name, p.got, p.want)
		}
	}
}
