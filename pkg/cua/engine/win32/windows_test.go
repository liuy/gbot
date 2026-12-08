//go:build windows

package win32

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// TestDesktopIsInteractive — kept in this package so every allowlisted
// binary asserts it. Skips only when the desktop is not interactive, which
// the Windows test script counts as failures.
func TestDesktopIsInteractive(t *testing.T) {
	desktop, _, err := procOpenInputDesktop.Call(0, 0, uintptr(desktopSwitchDesktop))
	if desktop == 0 {
		t.Skipf("desktop not interactive: OpenInputDesktop failed (%v)", err)
	}
	procCloseDesktop.Call(desktop)
}

var (
	procOpenInputDesktop = windows.NewLazySystemDLL("user32.dll").NewProc("OpenInputDesktop")
	procCloseDesktop     = windows.NewLazySystemDLL("user32.dll").NewProc("CloseDesktop")
)

const desktopSwitchDesktop = 0x0100

// ensureTestapp launches the staged testapp and returns (hwnd, cleanup).
func ensureTestapp(t *testing.T) (uint64, func()) {
	t.Helper()
	_ = exec.Command("powershell", "-NoProfile", "-Command",
		`Get-Process -Name 'testapp*' -ErrorAction SilentlyContinue | Stop-Process -Force`).Run()
	time.Sleep(500 * time.Millisecond) // REAL-TIME: let the killed leftovers die before relaunching the same-name exe
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	entries, rerr := os.ReadDir(filepath.Dir(exe))
	if rerr != nil {
		t.Fatalf("readdir: %v", rerr)
	}
	src := ""
	for _, e := range entries {
		name := strings.ToLower(e.Name())
		if strings.HasPrefix(name, "testapp-") && strings.HasSuffix(name, ".exe") {
			src = filepath.Join(filepath.Dir(exe), e.Name())
			break
		}
	}
	if src == "" {
		t.Fatalf("no testapp-*.exe staged in %s", filepath.Dir(exe))
	}
	dst := filepath.Join(os.TempDir(), "testapp-win32-run.exe")
	_ = exec.Command("cmd", "/c", "copy", "/y", src, dst).Run()
	cmd := exec.Command(dst)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start testapp: %v", err)
	}
	hwnd := uint64(0)
	deadline := time.Now().Add(10 * time.Second)   // REAL-TIME: bounded launch wait
	for time.Now().Before(deadline) && hwnd == 0 { // REAL-TIME: bounded poll for the testapp window
		hwnd = findWindowTitle("gbot-cua test app")
		if hwnd == 0 {
			time.Sleep(200 * time.Millisecond) // REAL-TIME: poll interval
		}
	}
	if hwnd == 0 {
		_ = cmd.Process.Kill()
		t.Fatal("testapp window did not appear within 10s")
	}
	return hwnd, func() {
		_ = exec.Command("taskkill", "/IM", "testapp-win32-run.exe", "/F").Run()
		_ = cmd.Process.Kill()
	}
}

var (
	procEnumWindowsW  = windows.NewLazySystemDLL("user32.dll").NewProc("EnumWindows")
	procIsWindowVisW  = windows.NewLazySystemDLL("user32.dll").NewProc("IsWindowVisible")
	procGetWindowText = windows.NewLazySystemDLL("user32.dll").NewProc("GetWindowTextW")
)

func findWindowTitle(marker string) uint64 {
	found := uint64(0)
	lower := strings.ToLower(marker)
	cb := syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		if found != 0 {
			return 1
		}
		vis, _, _ := procIsWindowVisW.Call(hwnd)
		if vis == 0 {
			return 1
		}
		buf := make([]uint16, 256)
		n, _, _ := procGetWindowText.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		title := strings.ToLower(windows.UTF16ToString(buf[:n]))
		if strings.Contains(title, lower) {
			found = uint64(hwnd)
		}
		return 1
	})
	procEnumWindowsW.Call(cb, 0)
	return found
}

func TestWindowInfoByHandle(t *testing.T) {
	hwnd, kill := ensureTestapp(t)
	defer kill()
	w := WindowInfoByHandle(hwnd)
	if w == nil {
		t.Fatal("WindowInfoByHandle returned nil for the test app's visible titled window")
	}
	if w.PID == 0 {
		t.Fatal("pid missing")
	}
	if w.Title != "gbot-cua test app" {
		t.Fatalf("title = %q", w.Title)
	}
	if w.W <= 0 || w.H <= 0 {
		t.Fatalf("bounds = %dx%d", w.W, w.H)
	}
	if !w.OnScreen || w.Minimized {
		t.Fatalf("state = onScreen %v minimized %v", w.OnScreen, w.Minimized)
	}
	// A hidden/untitled window → false.
	if WindowInfoByHandle(0xdeadbeef) != nil {
		t.Fatal("WindowInfoByHandle must miss a bogus hwnd")
	}
}

func TestListWindows_TestApp(t *testing.T) {
	hwnd, kill := ensureTestapp(t)
	defer kill()
	pid, ok := WindowOwnerPID(hwnd)
	if !ok {
		t.Fatal("WindowOwnerPID missed the test app")
	}
	windows := ListWindows(&pid)
	found := false
	for i := range windows {
		if windows[i].Hwnd == hwnd {
			found = true
			if windows[i].Title != "gbot-cua test app" {
				t.Fatalf("title = %q", windows[i].Title)
			}
		}
	}
	if !found {
		t.Fatalf("the test app's window missing from ListWindows(pid=%d)", pid)
	}
	// An unfiltered call lists every window, including the test app's, and
	// the filtered list is exactly its pid's rows in the same relative order.
	all := ListWindows(nil)
	pos := -1
	for i := range all {
		if all[i].Hwnd == hwnd {
			pos = i
		}
	}
	if pos < 0 {
		t.Fatalf("the test app's window missing from ListWindows(nil): %d windows", len(all))
	}
	kept := 0
	for i := range all {
		if all[i].PID == pid {
			if kept >= len(windows) || windows[kept] != all[i] {
				t.Fatalf("filtered row %d = %+v, want the unfiltered row %+v", kept, windows[kept], all[i])
			}
			kept++
		}
	}
	if kept != len(windows) {
		t.Fatalf("filtered rows = %d, want %d", len(windows), kept)
	}
	// The in-bounds probe: the window's own top-left is inside its rect, a
	// point far right of it is not, and a null hwnd fails open.
	info := WindowInfoByHandle(hwnd)
	if info == nil {
		t.Fatal("WindowInfoByHandle returned nil")
	}
	if !PointInWindowBounds(hwnd, info.X, info.Y) || PointInWindowBounds(hwnd, info.X+info.W+10000, info.Y) || !PointInWindowBounds(0, -1, -1) {
		t.Fatalf("PointInWindowBounds disagrees with the window rect %+v", info)
	}
}

func TestForegroundRelation(t *testing.T) {
	// The pure table is Linux-tested; here: the live probes assemble into it.
	fg := ForegroundWindow()
	if fg != 0 {
		target, ok := CaptureForegroundTarget(fg)
		if !ok {
			t.Fatal("CaptureForegroundTarget missed the live foreground window")
		}
		if !ForegroundMatchesTargetOrOwnedWindow(target, fg) {
			t.Fatal("the exact live foreground must match itself")
		}
		// A foreign hwnd must not match.
		if ForegroundMatchesTargetOrOwnedWindow(target, fg^0xF) {
			t.Fatal("a foreign hwnd must not match the target")
		}
	} else {
		t.Skip("no foreground window right now")
	}
}

func TestForegroundWindowNonZeroOnInteractiveDesktop(t *testing.T) {
	hwnd, kill := ensureTestapp(t)
	defer kill()
	if !ForceForegroundAttached(hwnd) {
		t.Skip("the test app could not take the foreground (runner desktop state)")
	}
	if ForegroundWindow() != hwnd {
		t.Fatalf("ForegroundWindow = 0x%x, want 0x%x", ForegroundWindow(), hwnd)
	}
}
