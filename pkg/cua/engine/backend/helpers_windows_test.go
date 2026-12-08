//go:build windows

package backend

import (
	_ "embed"
	"encoding/base64"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func base64Decode(data []byte) ([]byte, error) {
	out := make([]byte, base64.StdEncoding.DecodedLen(len(data)))
	n, err := base64.StdEncoding.Decode(out, data)
	if err != nil {
		return nil, err
	}
	return out[:n], nil
}

var (
	procEnumWindowsBackend     = user32.NewProc("EnumWindows")
	procIsWindowVisibleBackend = user32.NewProc("IsWindowVisible")
	procGetWindowTextWBackend  = user32.NewProc("GetWindowTextW")
)

func windowText(hwnd uintptr) string {
	buf := make([]uint16, 512)
	n, _, _ := procGetWindowTextWBackend.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return syscall.UTF16ToString(buf[:n])
}

// findWindowByTitle polls up to deadline for a visible top-level window
// whose title contains any marker (case-insensitive); 0 when none appeared.
func findWindowByTitle(t *testing.T, deadline time.Time, markers ...string) uintptr {
	t.Helper()
	lower := make([]string, len(markers))
	for i, m := range markers {
		lower[i] = strings.ToLower(m)
	}
	for time.Now().Before(deadline) { // REAL-TIME: bounded poll for a window title
		found := uintptr(0)
		cb := syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
			if found != 0 {
				return 1
			}
			if vis, _, _ := procIsWindowVisibleBackend.Call(hwnd); vis == 0 {
				return 1
			}
			title := strings.ToLower(windowText(hwnd))
			for _, m := range lower {
				if strings.Contains(title, m) {
					found = hwnd
					break
				}
			}
			return 1
		})
		procEnumWindowsBackend.Call(cb, 0)
		if found != 0 {
			return found
		}
		time.Sleep(200 * time.Millisecond) // REAL-TIME: bounded poll for a window title
	}
	return 0
}
