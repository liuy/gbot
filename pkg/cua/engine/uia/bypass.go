//go:build windows

package uia

import (
	"syscall"
	"time"
	"unsafe"

	"github.com/liuy/gbot/pkg/cua/engine"
)

// bypass.go ports uia/fg_bypass.rs: the foreground-steal shield for UWP /
// XAML / WinUI / Chromium UIA activation calls. XAML hosts self-foreground
// during UIA pattern handling; wrapping the call in
// EnableWindow(host, FALSE) / call / EnableWindow(host, TRUE) silently
// suppresses the self-activation while the pattern call still lands (it is
// delivered over the kernel accessibility channel, not the input queue
// EnableWindow gates). Gate: is_xaml_host_hwnd || is_chromium_target_window;
// a no-op for classic Win32 hosts (0/45 baseline z-drops upstream).

var (
	procEnableWindow = user32Mod.NewProc("EnableWindow")
	procGetAncestor  = user32Mod.NewProc("GetAncestor")
)

const gaRoot = 2

// RunWithUWPBypass wraps an activation closure (Invoke / Expand / Toggle /
// Select / ScrollIntoView) in the foreground-steal bypass. hostHwnd is the
// top-level HWND containing the target element; 0 disables the shield. The
// guard restores the previous enabled state even when action panics (defer).
func RunWithUWPBypass(hostHwnd uint64, action func() bool) bool {
	guard := makeGuard(hostHwnd)
	defer guard.restore()
	return action()
}

// disabledHwndGuard mirrors upstream's DisabledHwndGuard.
type disabledHwndGuard struct {
	hwnd       uintptr
	wasEnabled bool
	armed      bool
}

func (g *disabledHwndGuard) restore() {
	if g.armed {
		procEnableWindow.Call(g.hwnd, boolUint(g.wasEnabled))
	}
}

func boolUint(v bool) uintptr {
	if v {
		return 1
	}
	return 0
}

// makeGuard decides whether the shield arms, mirroring upstream make_guard:
// the host must identify as a XAML host or a Chromium target window, and the
// disable walks up to the root in case the caller handed us a child HWND.
func makeGuard(hostHwnd uint64) *disabledHwndGuard {
	if hostHwnd == 0 {
		return &disabledHwndGuard{}
	}
	if !IsXAMLHostHwnd(hostHwnd) && !IsChromiumTargetWindow(hostHwnd) {
		return &disabledHwndGuard{}
	}
	h := uintptr(hostHwnd)
	root, _, _ := procGetAncestor.Call(h, uintptr(gaRoot))
	target := h
	if root != 0 {
		target = root
	}
	// EnableWindow returns nonzero iff the window was *previously disabled* —
	// invert for the state to restore.
	wasDisabled, _, _ := procEnableWindow.Call(target, 0)
	return &disabledHwndGuard{
		hwnd:       target,
		wasEnabled: wasDisabled == 0,
		armed:      true,
	}
}

// xamlChildScan is one hasXAMLDescendantWindow pass; the callback receives
// its address as EnumChildWindows' lParam (the thunk itself is package-level:
// syscall.NewCallback thunks are never reclaimed).
type xamlChildScan struct {
	found bool
}

var xamlChildCB = syscall.NewCallback(func(child uintptr, lparam unsafe.Pointer) uintptr {
	st := (*xamlChildScan)(lparam)
	if cls := classNameOf(uint64(child)); cls != "" && engine.IsXAMLHostClass(cls) {
		st.found = true
		return 0 // stop the walk: one hit is enough
	}
	return 1
})

// hasXAMLDescendantWindow ports has_xaml_descendant_window: a XAML host
// class below the window (WinUI3 desktop apps keep a plain Win32 top-level
// frame).
func hasXAMLDescendantWindow(hwnd uint64) bool {
	if hwnd == 0 {
		return false
	}
	st := &xamlChildScan{}
	procEnumChildWindows.Call(uintptr(hwnd), xamlChildCB, uintptr(unsafe.Pointer(st)))
	return st.found
}

// owningExePath is the full image path of the process owning hwnd ("" when
// the process cannot be queried — protected process, dead window).
func owningExePath(hwnd uint64) string {
	var pid uint32
	tid, _, _ := procGetWindowThreadPID.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&pid)))
	if tid == 0 || pid == 0 {
		return ""
	}
	h, _, _ := procOpenProcess.Call(processQueryLimitedInformation, 0, uintptr(pid))
	if h == 0 {
		return ""
	}
	defer procCloseHandle.Call(h)
	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	// BOOL-returning: failure = r1 == 0. On a too-small buffer the call also
	// writes the REQUIRED size, so size alone cannot signal failure.
	r1, _, _ := procQueryFullProcessImageNameW.Call(h, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r1 == 0 || size == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:size])
}

// IsXAMLHostHwnd ports input/keyboard.rs is_xaml_host_hwnd: the top-level
// class first, then (for ambiguous basenames) the owning process's image
// path corroborated by a XAML host class below the window. The class / exe
// tables and the routing rule live in engine (the Linux-tested source).
func IsXAMLHostHwnd(hwnd uint64) bool {
	if hwnd == 0 {
		return false
	}
	if cls := classNameOf(hwnd); cls != "" && engine.IsXAMLHostClass(cls) {
		return true
	}
	path := owningExePath(hwnd)
	if path == "" {
		return false
	}
	return engine.ExePathRoutesAsXAML(path, func() bool { return hasXAMLDescendantWindow(hwnd) })
}

// IsChromiumTargetWindow ports input/mouse.rs is_chromium_target_window:
// one GetClassNameW against the known Chromium-family prefixes
// (Chrome_WidgetWin_0/1; Electron sometimes uses CefBrowserWindow).
func IsChromiumTargetWindow(hwnd uint64) bool {
	if hwnd == 0 {
		return false
	}
	cls := classNameOf(hwnd)
	if cls == "" {
		return false
	}
	return stringsHasPrefix(cls, "Chrome_WidgetWin_") || stringsHasPrefix(cls, "CefBrowser")
}

func stringsHasPrefix(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

// scrollSleep is the ancestor-scroll pacing (scroll.rs 15ms).
func scrollSleep() { time.Sleep(15 * time.Millisecond) }

// newUIAOnThisThread creates one IUIAutomation instance on the calling
// (Do-locked) thread — what scroll_ancestors_into_view does before walking
// parents. The caller releases it.
func newUIAOnThisThread() *uiAutomation {
	ptr, err := createUIA()
	if err != nil {
		return nil
	}
	return &uiAutomation{ptr: ptr}
}
