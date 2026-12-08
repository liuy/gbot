//go:build windows

package backend

import (
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

var (
	user32                  = windows.NewLazySystemDLL("user32.dll")
	procOpenInputDesktop    = user32.NewProc("OpenInputDesktop")
	procCloseDesktop        = user32.NewProc("CloseDesktop")
	procGetForegroundWindow = user32.NewProc("GetForegroundWindow")
	procGetSystemMetrics    = user32.NewProc("GetSystemMetrics")
)

const desktopSwitchDesktop = 0x0100

// TestDesktopIsInteractive is the plan's first windows test (0.3). Desktop
// tests skip only when the desktop is not interactive — under the logon
// runner task that must never happen, and the script counts skips as
// failures from G1.
func TestDesktopIsInteractive(t *testing.T) {
	desktop, _, err := procOpenInputDesktop.Call(0, 0, uintptr(desktopSwitchDesktop))
	if desktop == 0 {
		t.Skipf("desktop not interactive: OpenInputDesktop failed (%v)", err)
	}
	if _, _, err := procCloseDesktop.Call(desktop); err != syscall.Errno(0) {
		t.Logf("CloseDesktop: %v", err)
	}
	fg, _, _ := procGetForegroundWindow.Call()
	sw, _, _ := procGetSystemMetrics.Call(0)
	sh, _, _ := procGetSystemMetrics.Call(1)
	t.Logf("GetForegroundWindow=0x%x screen=%dx%d", fg, int32(sw), int32(sh))
	if fg == 0 {
		t.Skipf("desktop not interactive: GetForegroundWindow()==0 (screen=%dx%d)", int32(sw), int32(sh))
	}
	if sw <= 0 || sh <= 0 {
		t.Fatalf("GetSystemMetrics = %dx%d, want a positive screen size", int32(sw), int32(sh))
	}
}
