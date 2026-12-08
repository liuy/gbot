//go:build windows

// Package win32 is the plain Win32 layer: window enumeration in
// z-order, the two-step pid/window validation, process + package identity,
// DPI awareness, class names, and the foreground helpers. None of the
// enumeration sends a message to a window in another process, so a hung app
// cannot stall it (upstream win32/windows.rs module docs).
package win32

import (
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32                           = windows.NewLazySystemDLL("user32.dll")
	kernel32                         = windows.NewLazySystemDLL("kernel32.dll")
	procEnumWindows                  = user32.NewProc("EnumWindows")
	procEnumChildWindows             = user32.NewProc("EnumChildWindows")
	procFindWindowExW                = user32.NewProc("FindWindowExW")
	procGetClassNameW                = user32.NewProc("GetClassNameW")
	procGetWindowLongPtrW            = user32.NewProc("GetWindowLongPtrW")
	procGetWindowRect                = user32.NewProc("GetWindowRect")
	procGetWindowTextLengthW         = user32.NewProc("GetWindowTextLengthW")
	procGetWindowTextW               = user32.NewProc("GetWindowTextW")
	procGetWindowThreadPID           = user32.NewProc("GetWindowThreadProcessId")
	procIsIconic                     = user32.NewProc("IsIconic")
	procGetAncestor                  = user32.NewProc("GetAncestor")
	procIsWindow                     = user32.NewProc("IsWindow")
	procIsWindowVisible              = user32.NewProc("IsWindowVisible")
	procGetWindow                    = user32.NewProc("GetWindow")
	procGetSystemMetrics             = user32.NewProc("GetSystemMetrics")
	procWindowFromPoint              = user32.NewProc("WindowFromPoint")
	procGetForegroundWindow          = user32.NewProc("GetForegroundWindow")
	procSetForegroundWindow          = user32.NewProc("SetForegroundWindow")
	procSendMessageTimeoutW          = user32.NewProc("SendMessageTimeoutW")
	procShowWindow                   = user32.NewProc("ShowWindow")
	procSetProcessDPIAwareness       = user32.NewProc("SetProcessDpiAwarenessContext")
	procGetThreadDpiAwarenessContext = user32.NewProc("GetThreadDpiAwarenessContext")
	procAreDpiAwarenessContextsEqual = user32.NewProc("AreDpiAwarenessContextsEqual")
	procGetCursorPos                 = user32.NewProc("GetCursorPos")
	procGetDpiForSystem              = user32.NewProc("GetDpiForSystem")

	procCreateToolhelp32Snapshot = kernel32.NewProc("CreateToolhelp32Snapshot")
	procProcess32FirstW          = kernel32.NewProc("Process32FirstW")
	procProcess32NextW           = kernel32.NewProc("Process32NextW")
	procCloseHandle              = kernel32.NewProc("CloseHandle")
	procOpenProcess              = kernel32.NewProc("OpenProcess")
	procTerminateProcess         = kernel32.NewProc("TerminateProcess")
	procWaitForSingleObject      = kernel32.NewProc("WaitForSingleObject")
	// WaitForInputIdle is a user32 export (WinUser.h declares it WINUSERAPI;
	// the SDK doc pins req.dll: User32.dll) despite the Threading-API
	// branding — a kernel32 lookup fails with ERROR_PROC_NOTFOUND and the
	// LazyProc panics on first use, which took the daemon down on every
	// successful foreground restore.
	procWaitForInputIdle           = user32.NewProc("WaitForInputIdle")
	procQueryFullProcessImageNameW = kernel32.NewProc("QueryFullProcessImageNameW")

	procDwmGetWindowAttribute     = windows.NewLazySystemDLL("dwmapi.dll").NewProc("DwmGetWindowAttribute")
	procGetPackageFamilyName      = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetPackageFamilyName")
	procGetApplicationUserModelId = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetApplicationUserModelId")
)

const (
	th32csSnapProcess              = 0x2
	processTerminate               = 0x0001
	processSynchronize             = 0x00100000
	processQueryLimitedInformation = 0x1000
	waitObject0                    = 0
	dwmwaExtendedFrameBounds       = 9
	dwmwaCloaked                   = 14
	gwOwner                        = 4
)

// Window mirrors upstream WindowInfo; the backend package converts it to
// engine.Window (this leaf package must not import engine).
type Window struct {
	Hwnd      uint64
	PID       uint32
	Title     string
	X, Y      int32
	W, H      int32
	OnScreen  bool
	Minimized bool
}

// ── enumeration ──────────────────────────────────────────────────────────────

// ListWindows ports list_windows: EnumWindows' z-order first, then the
// immersive shell windows EnumWindows skips (an open Start menu or Search
// flyout) via the FindWindowExW walk. Both sources require a visible window
// with a non-empty title; minimized EnumWindows windows stay addressable and
// report off-screen. Immersive windows are kept only while actually shown:
// visible, titled, not minimized and not cloaked.
func ListWindows(filterPID *uint32) []Window {
	windows_ := mergeTopLevelWindows(enumerateViaEnumWindows(), topLevelHandles(), immersiveWindowInfo)
	if filterPID != nil {
		kept := windows_[:0]
		for _, w := range windows_ {
			if w.PID == *filterPID {
				kept = append(kept, w)
			}
		}
		windows_ = kept
	}
	return windows_
}

// ListWindowsViaWin32 is list_windows_via_win32: EnumWindows only (the
// list_apps running-set source).
func ListWindowsViaWin32(filterPID *uint32) []Window {
	windows_ := enumerateViaEnumWindows()
	if filterPID != nil {
		kept := windows_[:0]
		for _, w := range windows_ {
			if w.PID == *filterPID {
				kept = append(kept, w)
			}
		}
		windows_ = kept
	}
	return windows_
}

// mergeTopLevelWindows ports merge_top_level_windows: keep EnumWindows
// order, append the handles it skipped that the probe accepts.
func mergeTopLevelWindows(enumWindows []Window, handles []uint64, probe func(uint64) *Window) []Window {
	seen := map[uint64]bool{}
	for i := range enumWindows {
		seen[enumWindows[i].Hwnd] = true
	}
	merged := enumWindows
	for _, hwnd := range handles {
		if seen[hwnd] {
			continue
		}
		if w := probe(hwnd); w != nil {
			merged = append(merged, *w)
		}
	}
	return merged
}

// topLevelHandles ports top_level_handles: every top-level HWND on this
// desktop, including the immersive windows EnumWindows leaves out.
func topLevelHandles() []uint64 {
	var handles []uint64
	after := uintptr(0)
	for {
		next, _, _ := procFindWindowExW.Call(0, after, 0, 0)
		if next == 0 {
			break
		}
		handles = append(handles, uint64(next))
		after = next
	}
	return handles
}

// immersiveWindowInfo ports immersive_window_info: a window EnumWindows
// skipped, kept only while it is actually shown (visible, titled, not
// minimized, not cloaked).
func immersiveWindowInfo(hwnd uint64) *Window {
	if IsIconic(hwnd) || windowIsCloaked(hwnd) {
		return nil
	}
	return WindowInfoByHandle(hwnd)
}

func windowIsCloaked(hwnd uint64) bool {
	var cloaked uint32
	hr, _, _ := procDwmGetWindowAttribute.Call(
		uintptr(hwnd), uintptr(dwmwaCloaked),
		uintptr(unsafe.Pointer(&cloaked)), unsafe.Sizeof(cloaked))
	// An errored DWM call reads as cloaked (upstream is_err || cloaked != 0).
	return int32(hr) < 0 || cloaked != 0
}

// WindowInfoByHandle ports window_info_by_handle: a visible window with a
// non-empty title, else nil.
func WindowInfoByHandle(hwnd uint64) *Window {
	pid, ok := WindowOwnerPID(hwnd)
	if !ok || !visible(hwnd) {
		return nil
	}
	titleLen, _, _ := procGetWindowTextLengthW.Call(uintptr(hwnd))
	if titleLen == 0 {
		return nil
	}
	buf := make([]uint16, titleLen+1)
	n, _, _ := procGetWindowTextW.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	title := windows.UTF16ToString(buf[:n])
	if strings.TrimSpace(title) == "" {
		return nil
	}
	minimized := IsIconic(hwnd)
	x, y, w, h := windowBounds(hwnd)
	return &Window{
		Hwnd:  hwnd,
		PID:   pid,
		Title: title,
		X:     x, Y: y, W: w, H: h,
		OnScreen:  !minimized,
		Minimized: minimized,
	}
}

func visible(hwnd uint64) bool {
	v, _, _ := procIsWindowVisible.Call(uintptr(hwnd))
	return v != 0
}

// IsIconic wraps the raw call.
func IsIconic(hwnd uint64) bool {
	v, _, _ := procIsIconic.Call(uintptr(hwnd))
	return v != 0
}

// RootWindow returns hwnd's top-level ancestor: WindowFromPoint answers child
// windows, and a WebView2 host's Chrome_RenderWidgetHostHWND lives in the
// renderer process, so reachability must be judged on the root (upstream
// click.rs GA_ROOT). ok=false keeps the probe hwnd when the OS call fails.
func RootWindow(hwnd uint64) (uint64, bool) {
	r, _, _ := procGetAncestor.Call(uintptr(hwnd), 2 /* GA_ROOT */)
	if r == 0 {
		return hwnd, false
	}
	return uint64(r), true
}

// windowEnum is one enumeration's accumulator. EnumWindows runs its callback
// synchronously on the calling thread, so the state needs no lock.
type windowEnum struct {
	out []Window
}

// enumWindowsCB is the package-level thunk: syscall.NewCallback thunks are
// never reclaimed, so a thunk per enumeration (launch polling runs one every
// 200 ms) would leak one callback slot each.
var enumWindowsCB = syscall.NewCallback(func(hwnd uintptr, lparam unsafe.Pointer) uintptr {
	st := (*windowEnum)(lparam)
	// Invisible helper windows are not user-addressable. Iconic windows
	// are: retain them with explicit state so callers can restore them.
	if !visible(uint64(hwnd)) {
		return 1
	}
	minimized := IsIconic(uint64(hwnd))
	var pid uint32
	procGetWindowThreadPID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	titleLen, _, _ := procGetWindowTextLengthW.Call(hwnd)
	if titleLen == 0 {
		return 1
	}
	buf := make([]uint16, titleLen+1)
	n, _, _ := procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	title := windows.UTF16ToString(buf[:n])
	if strings.TrimSpace(title) == "" {
		return 1
	}
	// Bounds: prefer DWM extended frame bounds (excludes drop shadow on
	// Win11), fallback to GetWindowRect.
	x, y, w, h := windowBounds(uint64(hwnd))
	st.out = append(st.out, Window{
		Hwnd:  uint64(hwnd),
		PID:   pid,
		Title: title,
		X:     x, Y: y, W: w, H: h,
		OnScreen:  !minimized,
		Minimized: minimized,
	})
	return 1
})

// enumerateViaEnumWindows ports enumerate_via_enum_windows + enum_windows_cb.
func enumerateViaEnumWindows() []Window {
	st := &windowEnum{}
	procEnumWindows.Call(enumWindowsCB, uintptr(unsafe.Pointer(st)))
	return st.out
}

// windowBounds ports get_window_bounds: DWM extended frame bounds first
// (accurate on Win11 — no shadow), GetWindowRect when the DWM call fails.
func windowBounds(hwnd uint64) (int32, int32, int32, int32) {
	var r rect
	hr, _, _ := procDwmGetWindowAttribute.Call(
		uintptr(hwnd), uintptr(dwmwaExtendedFrameBounds),
		uintptr(unsafe.Pointer(&r)), unsafe.Sizeof(r))
	if int32(hr) < 0 {
		hr2, _, _ := procGetWindowRect.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&r)))
		_ = hr2
	}
	return r.Left, r.Top, r.Right - r.Left, r.Bottom - r.Top
}

type rect struct{ Left, Top, Right, Bottom int32 }

// windowClassName ports window_class_name.
func WindowClassName(hwnd uint64) string {
	var buf [256]uint16
	n, _, _ := procGetClassNameW.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n <= 0 {
		return ""
	}
	return windows.UTF16ToString(buf[:n])
}

// ── exact-window validation ──────────────────────────────────────────────────

// FindWindowByPIDAndHandle ports find_window_by_pid_and_handle.
func FindWindowByPIDAndHandle(pid uint32, hwnd uint64) *Window {
	w := WindowInfoByHandle(hwnd)
	if w == nil {
		return nil
	}
	// exact_window_from_probe filters on pid AND hwnd.
	if w.PID == pid && w.Hwnd == hwnd {
		return w
	}
	return nil
}

// WindowOwnerPID ports window_owner_pid: the native owner of one exact HWND
// without enumerating.
func WindowOwnerPID(hwnd uint64) (uint32, bool) {
	if hwnd == 0 {
		return 0, false
	}
	isWin, _, _ := procIsWindow.Call(uintptr(hwnd))
	if isWin == 0 {
		return 0, false
	}
	var pid uint32
	tid, _, _ := procGetWindowThreadPID.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&pid)))
	if tid == 0 || pid == 0 {
		return 0, false
	}
	return pid, true
}

// ── UWP host frames ──────────────────────────────────────────────────────────

// uwpHostScan is one ResolveUWPHostWindow pass; the frame and child
// callbacks share it through lParam (both thunks are package-level, see
// enumWindowsCB).
type uwpHostScan struct {
	appPID  uint32
	hit     bool // the current frame's child scan saw the app pid
	matched uintptr
}

var uwpHostChildCB = syscall.NewCallback(func(child uintptr, lparam unsafe.Pointer) uintptr {
	st := (*uwpHostScan)(lparam)
	var childPID uint32
	procGetWindowThreadPID.Call(child, uintptr(unsafe.Pointer(&childPID)))
	if childPID == st.appPID {
		st.hit = true
		return 0 // stop enumerating children
	}
	return 1
})

var uwpHostFrameCB = syscall.NewCallback(func(hwnd uintptr, lparam unsafe.Pointer) uintptr {
	st := (*uwpHostScan)(lparam)
	if !visible(uint64(hwnd)) || IsIconic(uint64(hwnd)) {
		return 1
	}
	// Only ApplicationFrameHost frames host UWP CoreWindows; skip the
	// rest cheaply before paying for a child enumeration.
	if WindowClassName(uint64(hwnd)) != "ApplicationFrameWindow" {
		return 1
	}
	st.hit = false
	procEnumChildWindows.Call(hwnd, uwpHostChildCB, uintptr(lparam))
	if st.hit {
		st.matched = hwnd
		return 0 // stop enumerating frames
	}
	return 1
})

// ResolveUWPHostWindow ports resolve_uwp_host_window: a packaged app's
// top-level window is ApplicationFrameHost's ApplicationFrameWindow; the
// hosted CoreWindow child keeps the app process's pid, so the frame is found
// by scanning each visible frame's children for the app pid.
func ResolveUWPHostWindow(appPID uint32) *Window {
	if appPID == 0 {
		return nil
	}
	st := &uwpHostScan{appPID: appPID}
	procEnumWindows.Call(uwpHostFrameCB, uintptr(unsafe.Pointer(st)))
	matched := st.matched
	if matched == 0 {
		return nil
	}
	// Build the Window for the frame itself: its HWND is what the caller
	// drives, and its owning pid is the AFH pid.
	afhPID, _ := WindowOwnerPID(uint64(matched))
	titleLen, _, _ := procGetWindowTextLengthW.Call(matched)
	title := ""
	if titleLen > 0 {
		buf := make([]uint16, titleLen+1)
		n, _, _ := procGetWindowTextW.Call(matched, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		title = windows.UTF16ToString(buf[:n])
	}
	x, y, w, h := windowBounds(uint64(matched))
	return &Window{
		Hwnd:  uint64(matched),
		PID:   afhPID,
		Title: title,
		X:     x, Y: y, W: w, H: h,
		OnScreen:  true,
		Minimized: false,
	}
}

// uwpAppScan is one ResolveUWPAppPID pass's result, carried through lParam.
type uwpAppScan struct {
	hostPID uint32
	appPID  uint32
	found   bool
}

var uwpAppChildCB = syscall.NewCallback(func(child uintptr, lparam unsafe.Pointer) uintptr {
	st := (*uwpAppScan)(lparam)
	var childPID uint32
	procGetWindowThreadPID.Call(child, uintptr(unsafe.Pointer(&childPID)))
	if childPID != 0 && childPID != st.hostPID && WindowClassName(uint64(child)) == "Windows.UI.Core.CoreWindow" {
		st.appPID = childPID
		st.found = true
		return 0
	}
	return 1
})

// ResolveUWPAppPID ports resolve_uwp_app_pid: the real packaged-app process
// hosted by a specific ApplicationFrameWindow (its CoreWindow child).
func ResolveUWPAppPID(hostPID uint32, frameHwnd uint64) (uint32, bool) {
	isWin, _, _ := procIsWindow.Call(uintptr(frameHwnd))
	if isWin == 0 || WindowClassName(frameHwnd) != "ApplicationFrameWindow" {
		return 0, false
	}
	ownerPID, _ := WindowOwnerPID(frameHwnd)
	if ownerPID != hostPID {
		return 0, false
	}
	st := &uwpAppScan{hostPID: hostPID}
	procEnumChildWindows.Call(uintptr(frameHwnd), uwpAppChildCB, uintptr(unsafe.Pointer(st)))
	return st.appPID, st.found
}

// ── metrics ──────────────────────────────────────────────────────────────────

// WindowFromPoint wraps WindowFromPoint for the click-path reachability
// probe: the OS hit-test answers with the topmost hit-testable window at the
// physical point — hidden and cloaked windows are skipped, 0 means none.
// POINT passes BY VALUE: on amd64 the two int32s pack into the single
// uintptr slot an 8-byte struct argument occupies. A pointer here is read as
// x/y coordinates and always answers 0.
func WindowFromPoint(x, y int32) uint64 {
	h, _, _ := procWindowFromPoint.Call(packPoint(x, y))
	return uint64(h)
}

// packPoint packs (x, y) into POINT's 8-byte by-value amd64 slot: x in the
// low dword, y in the high dword.
func packPoint(x, y int32) uintptr {
	return uintptr(uint64(uint32(x)) | uint64(uint32(y))<<32)
}

// PointInWindowBounds ports input/inject.rs point_in_window_bounds: the
// point lies inside the window's GetWindowRect. A null hwnd or a failed
// GetWindowRect fails open (true) — the check only ever rules a point out.
func PointInWindowBounds(hwnd uint64, x, y int32) bool {
	if hwnd == 0 {
		return true
	}
	var r rect
	ok, _, _ := procGetWindowRect.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&r)))
	if ok == 0 {
		return true
	}
	return x >= r.Left && x < r.Right && y >= r.Top && y < r.Bottom
}

// ScreenMetrics is the physical-pixel geometry (engine.Metrics shape).
type ScreenMetrics struct {
	ScreenW, ScreenH int32
	VirtX, VirtY     int32
	VirtW, VirtH     int32
}

// Metrics ports get_desktop_state.rs physical_screen_size + the virtual
// desktop rect the onscreen resolver checks.
func Metrics() ScreenMetrics {
	sm := func(idx int) int32 {
		v, _, _ := procGetSystemMetrics.Call(uintptr(idx))
		return int32(v)
	}
	const (
		smCXScreen  = 0
		smCYScreen  = 1
		smXVirtual  = 76
		smYVirtual  = 77
		smCXVirtual = 78
		smCYVirtual = 79
	)
	return ScreenMetrics{
		ScreenW: sm(smCXScreen), ScreenH: sm(smCYScreen),
		VirtX: sm(smXVirtual), VirtY: sm(smYVirtual),
		VirtW: sm(smCXVirtual), VirtH: sm(smCYVirtual),
	}
}

// CursorPos is get_cursor_position's one syscall: the pointer's current
// screen position in physical pixels. The BOOL is ignored (upstream `let _ =
// GetCursorPos(&mut pt)`): a failed call leaves the zero POINT, which is the
// answer upstream reports.
func CursorPos() (int32, int32) {
	var pt struct{ X, Y int32 }
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	return pt.X, pt.Y
}

// SystemDpi is get_screen_size's GetDpiForSystem read for the scale factor.
// Under the per-monitor-v2 process context Init pins, GetSystemMetrics
// already answers physical pixels, so the DPI read is reference-only.
func SystemDpi() uint32 {
	v, _, _ := procGetDpiForSystem.Call()
	return uint32(v)
}
