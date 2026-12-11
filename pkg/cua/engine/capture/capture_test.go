//go:build windows

package capture

import (
	"bytes"
	"image/png"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/liuy/gbot/pkg/cua/engine"
)

// TestCapture_PrintWindow (Test Design): dims = the cropped DWM rect, BGRA
// non-black; TestCapture_Iconic: minimize → the typed ErrIconic error;
// TestCapture_Screen: dims = GetSystemMetrics.

func ensureNotepad(t *testing.T) (uint64, func()) {
	t.Helper()
	launch := exec.Command("cmd", "/c", "start", "", "notepad")
	if err := launch.Run(); err != nil {
		t.Skipf("notepad not launchable: %v", err)
	}
	deadline := time.Now().Add(8 * time.Second) // REAL-TIME: bounded notepad launch wait
	for time.Now().Before(deadline) {           // REAL-TIME: bounded poll for the notepad window
		if hwnd := findWindowByMarker("notepad", "记事本"); hwnd != 0 {
			return hwnd, func() { _ = exec.Command("taskkill", "/IM", "notepad.exe", "/F").Run() }
		}
		time.Sleep(200 * time.Millisecond) // REAL-TIME: poll interval
	}
	t.Fatal("notepad window did not appear within 8s")
	return 0, func() {}
}

func newWindowCallback(fn func(uintptr, uintptr) uintptr) uintptr {
	return syscall.NewCallback(fn)
}

func windowBufPtr(buf []uint16) unsafe.Pointer {
	return unsafe.Pointer(&buf[0])
}

func utf16Str(buf []uint16) string {
	for i, c := range buf {
		if c == 0 {
			return windows.UTF16ToString(buf[:i])
		}
	}
	return windows.UTF16ToString(buf)
}

var (
	procEnumWindowsC  = user32.NewProc("EnumWindows")
	procIsWindowVisC  = user32.NewProc("IsWindowVisible")
	procGetWindowText = user32.NewProc("GetWindowTextW")
)

func findWindowByMarker(markers ...string) uint64 {
	found := uint64(0)
	cb := func() uintptr {
		return newWindowCallback(func(hwnd, _ uintptr) uintptr {
			if found != 0 {
				return 1
			}
			if vis, _, _ := procIsWindowVisC.Call(hwnd); vis == 0 {
				return 1
			}
			buf := make([]uint16, 256)
			n, _, _ := procGetWindowText.Call(hwnd, uintptr(windowBufPtr(buf)), uintptr(len(buf)))
			title := strings.ToLower(utf16Str(buf[:n]))
			for _, m := range markers {
				if strings.Contains(title, m) {
					found = uint64(hwnd)
					break
				}
			}
			return 1
		})
	}
	procEnumWindowsC.Call(cb(), 0)
	return found
}

func TestCapture_PrintWindow(t *testing.T) {
	hwnd, kill := ensureNotepad(t)
	defer kill()

	geometry, dwm, err := windowGeometry(hwnd)
	if err != nil {
		t.Fatalf("windowGeometry: %v", err)
	}
	expected := geometry.cropped(dwm)

	pix, w, h, got, occluded, err := CaptureWindow(hwnd)
	if err != nil {
		t.Fatalf("CaptureWindow: %v", err)
	}
	if occluded {
		t.Fatal("a freshly launched foreground notepad cannot be occluded")
	}
	if got != expected {
		t.Fatalf("geometry = %+v, want the DWM-cropped %+v", got, expected)
	}
	if w != got.Width || h != got.Height {
		t.Fatalf("dims = %dx%d, want %dx%d", w, h, got.Width, got.Height)
	}
	if len(pix) != int(w*h)*4 {
		t.Fatalf("bgra len = %d, want %d", len(pix), int(w*h)*4)
	}
	if isMostlyBlackBGRA(pix) {
		t.Fatal("notepad (a plain Win32 window) captured mostly-black")
	}
	// The BGRA buffer encodes to a PNG of the same dims.
	encoded, err := engine.EncodeBGRAToPNG(pix, int(w), int(h))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(encoded))
	if err != nil {
		t.Fatalf("png: %v", err)
	}
	if cfg.Width != int(w) || cfg.Height != int(h) {
		t.Fatalf("png %dx%d != capture %dx%d", cfg.Width, cfg.Height, w, h)
	}
	// window_capture_origin agrees with the frame.
	ox, oy, ok := WindowCaptureOrigin(hwnd)
	if !ok || ox != got.Left || oy != got.Top {
		t.Fatalf("origin = %d %d %v, want %d %d true", ox, oy, ok, got.Left, got.Top)
	}
}

func TestCapture_Iconic(t *testing.T) {
	hwnd, kill := ensureNotepad(t)
	defer kill()
	// Minimize, then wait for the iconic sentinel.
	showWindowMinimize(hwnd)
	deadline := time.Now().Add(3 * time.Second) // REAL-TIME: bounded minimize wait
	for time.Now().Before(deadline) {           // REAL-TIME: bounded poll for the iconic sentinel
		if iconic(hwnd) {
			break
		}
		time.Sleep(100 * time.Millisecond) // REAL-TIME: poll interval
	}
	if !iconic(hwnd) {
		t.Fatal("the window did not minimize")
	}
	_, _, _, _, _, err := CaptureWindow(hwnd)
	if err == nil {
		t.Fatal("iconic capture must refuse")
	}
	if !errorsIs(err, engine.ErrIconic) {
		t.Fatalf("err = %v, want a wrapped ErrIconic", err)
	}
	if !strings.Contains(err.Error(), "bring_to_front") {
		t.Fatalf("recovery text missing in %q", err.Error())
	}
}

func errorsIs(err, target error) bool {
	for err != nil {
		if err == target {
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

var (
	procShowWindowC   = user32.NewProc("ShowWindow")
	procSetWindowPosC = user32.NewProc("SetWindowPos")
)

func showWindowMinimize(hwnd uint64) {
	procShowWindowC.Call(uintptr(hwnd), 6) // SW_MINIMIZE
}

func TestCapture_Screen(t *testing.T) {
	pix, w, h, scale, err := CaptureScreen()
	if err != nil {
		t.Fatalf("CaptureScreen: %v", err)
	}
	wm, _, _ := procGetSystemMetrics.Call(0)
	hm, _, _ := procGetSystemMetrics.Call(1)
	if w != int32(wm) || h != int32(hm) {
		t.Fatalf("capture = %dx%d, want GetSystemMetrics %dx%d", w, h, int32(wm), int32(hm))
	}
	if len(pix) != int(w)*int(h)*4 {
		t.Fatalf("bgra len = %d", len(pix))
	}
	if scale <= 0 {
		t.Fatalf("scale factor = %v", scale)
	}
}

// monitorBounds is the screen-region fallback's monitor walk — the only
// EnumDisplayMonitors caller, so it is the test that pins the proc's DLL
// (a gdi32 mis-binding panicked the LazyProc lookup and killed the daemon
// on the first DirectComposition capture, 2026-12-11).
func TestCapture_MonitorBounds(t *testing.T) {
	ms := monitorBounds()
	if len(ms) == 0 {
		t.Fatal("monitorBounds returned no monitors: EnumDisplayMonitors unusable on this session")
	}
	for i, b := range ms {
		if b[2] <= b[0] || b[3] <= b[1] {
			t.Fatalf("monitor %d has empty bounds %v", i, b)
		}
	}
}
