package engine

import (
	"context"
	"errors"
	"time"
)

// SW_SHOWMINNOACTIVE is winuser.h's ShowWindow command for "show without
// activating, minimized" — the only ShowWindow command the port issues
// (launch_app's start_minimized post-pass).
const SW_SHOWMINNOACTIVE uint32 = 7

// SessionIdleTimeout bounds an HTTP engine session's idleness; the router
// refreshes its session at 25 min so the close only follows an engine restart.
const SessionIdleTimeout = 30 * time.Minute

// ErrIconic wraps the refusal to capture a minimized window.
var ErrIconic = errors.New("cannot capture minimized window")

// Refusal is a typed tool refusal: the tool layer turns it into an
// isError:true result with the structured {status:"refused", refusal} envelope.
type Refusal struct {
	Code    string
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// UnsupportedPlatform is the stub backend's refusal on every call.
func UnsupportedPlatform() *Refusal {
	return &Refusal{Code: "unsupported_platform", Message: "gbot-cua drives Windows desktops only"}
}

// Window is one enumerated top-level window (win32.WindowInfo).
type Window struct {
	Hwnd      uint64
	PID       uint32
	Title     string
	X, Y      int32
	W, H      int32
	OnScreen  bool
	Minimized bool
}

// Process is one row of the process table (win32 apps.rs ProcessInfo).
type Process struct {
	PID       uint32
	ParentPID uint32
	Name      string
}

// InstalledApp is one Start Menu / AppsFolder entry (win32 installed_apps.rs).
// Kind is "desktop" or "uwp"; BundleID is "" for desktop entries.
type InstalledApp struct {
	Name       string
	BundleID   string
	LaunchPath string
	Kind       string
	LastUsed   string
}

// PackageIdentity is the identity Windows attests for a running process;
// both fields are "" for an unpackaged process.
type PackageIdentity struct {
	FamilyName string
	Aumid      string
}

// Metrics is the physical-pixel screen geometry the coordinate tools need.
type Metrics struct {
	ScreenW, ScreenH int32
	VirtX, VirtY     int32
	VirtW, VirtH     int32
}

// Image is one captured frame; Pix is BGRA, top-down.
type Image struct {
	Pix         []byte
	W, H        int
	ScaleFactor float64
}

// Tree is one UIA walk result. ReadWhileMinimized records that the window was
// iconic before or after the walk, so the onscreen resolver distrusts the
// geometry (upstream `with_read_while_minimized`). WalkNote is the budget
// note (upstream WalkOutcome::note, the ⚠️ PARTIAL TREE text) and Outcome the
// shared walk fields the tool applies; an abandoned walk carries the
// did-not-answer text as Markdown with a fabricated empty node list.
type Tree struct {
	Markdown           string
	Nodes              []Node
	Complete           bool
	WalkNote           string
	Outcome            WalkOutcome
	ReadWhileMinimized bool
}

// Node is one walked element (or a display-only row when Element is nil).
type Node struct {
	Index        int // -1 = display-only row
	ControlType  string
	Name         string
	Value        string
	AutomationID string
	HelpText     string
	Actions      []string
	Enabled      *bool
	Selected     *bool
	IsPassword   *bool
	Element      Element // nil for display-only rows
	CenterX      int32
	CenterY      int32
	Rect         [4]int32
	HasRect      bool
	Depth        int
	ParentIndex  int // -1 when none
	InWebContent bool
}

// Pattern names a UIA pattern the element ladder can fetch.
type Pattern int

const (
	PatternInvoke Pattern = iota
	PatternToggle
	PatternSelectionItem
	PatternExpandCollapse
	PatternValue
	PatternRangeValue
	PatternText
	PatternScroll
)

// Element is a retained UIA element (COM ref held until Release). Center,
// Rect and HasPattern read values cached at walk time and never enter a
// thread hop; every other method is one uia.Do round trip.
type Element interface {
	Center() (x, y int32)
	Rect() (l, t, r, b int32, ok bool)
	IsEnabled() (bool, error)
	HasKeyboardFocus() (bool, error)
	// IsOffscreen returns the live UIA property; err = property unreadable
	// (upstream Option::None → callers fail open).
	IsOffscreen() (offscreen bool, err error)
	SetFocus() error
	Invoke() error
	Toggle() error
	Select() error
	Expand() error
	// IsComboBox reads the live ControlType and reports the UIA combo-box
	// type — set_value's wording gate (upstream CurrentControlType read).
	IsComboBox() bool
	// SetValueRoute writes the value through ValuePattern (falling through
	// to RangeValuePattern for numeric ranges) and names the route that
	// accepted it; err carries the tool-level refusal when neither did.
	SetValueRoute(v string) (route string, err error)
	// ScrollIntoView asks the element to reveal itself and returns its fresh
	// center; ok=false when the pattern is unavailable or the call failed.
	ScrollIntoView() (x, y int32, ok bool)
	Scroll(direction string, amount int) error
	HasPattern(p Pattern) bool
	// Release is idempotent.
	Release()
}

// AppsFolderKind names what ResolveAppsFolderTarget found for a name.
type AppsFolderKind int

const (
	AppsFolderMiss AppsFolderKind = iota
	AppsFolderPackaged
	AppsFolderShell
)

// LaunchSpec is one resolved launch_app target.
type LaunchSpec struct {
	File      string
	Args      string
	Aumid     string
	Minimized bool
}

// BringResult is one bring_to_front outcome.
type BringResult struct {
	PrevFG   uint64
	NowFG    uint64
	Raised   bool
	Restored bool
}

// Backend is the seam between the cross-platform tool layer and every
// Win32/COM/UIA call. Non-Windows builds get a stub whose every method
// refuses with unsupported_platform.
type Backend interface {
	// Init prepares DPI awareness, the proc table and the MTA anchor; a
	// no-op off Windows.
	Init() error
	ListProcesses() ([]Process, error)
	PackageIdentity(pid uint32) PackageIdentity
	// ListWindows merges EnumWindows with the FindWindowExW walk in z-order.
	ListWindows(pid *uint32) ([]Window, error)
	// WindowOwnerPID resolves the owning pid of one exact HWND; false when
	// the handle is null, invalid or unowned.
	WindowOwnerPID(hwnd uint64) (uint32, bool)
	// WindowInfoByHandle is upstream window_info_by_handle: a visible window
	// with a non-empty title, else false.
	WindowInfoByHandle(hwnd uint64) (Window, bool)
	ClassName(hwnd uint64) string
	IsIconic(hwnd uint64) bool
	Metrics() Metrics
	ResolveUWPHostWindow(appPID uint32) (Window, bool)
	// RelatedProcesses is the launch receipt root and its transitive
	// descendants, root first (the launcher-stub fallback's candidates).
	RelatedProcesses(rootPID uint32) []uint32
	// ListInstalledApps scans the Start Menu .lnk files and shell:AppsFolder.
	ListInstalledApps() ([]InstalledApp, error)
	ResolveAppsFolderTarget(name string) (target string, kind AppsFolderKind, err error)
	WindowCaptureOrigin(hwnd uint64) (x, y int32, ok bool)
	// CaptureWindow refuses iconic windows with a wrapped ErrIconic.
	CaptureWindow(hwnd uint64) (Image, error)
	CaptureScreen() (Image, error)
	// WalkTree walks the window's UIA tree under the caller's caps and
	// returns the partial tree collected so far when the budget expires.
	WalkTree(hwnd uint64, query string, maxElements, maxDepth int, timeout time.Duration) (*Tree, error)
	BringToFront(hwnd uint64) (BringResult, error)
	// ForegroundWindow is GetForegroundWindow(); 0 when none — list_apps
	// `active`, the list_windows missing-pid warning, and the prevFG capture
	// before a click.
	ForegroundWindow() uint64
	// RestoreForeground is NON-blocking: spawns upstream's
	// restore_foreground_polling_best_effort; prev==0 or pid==0 → returns
	// without spawning.
	RestoreForeground(prev uint64, pid uint32)
	// ShowWindow is the start_minimized post-pass; the port only ever
	// passes SW_SHOWMINNOACTIVE.
	ShowWindow(hwnd uint64, cmd uint32) error
	// ClickScreen is the self-contained foreground click (upstream
	// send_click_synthesized_active_mods): UIPI check → force_foreground →
	// cursor move → count× [down,up] → foreground post-check.
	ClickScreen(hwnd uint64, x, y int32, button string, count int) error
	// DragScreen is the foreground SendInput drag (upstream
	// send_drag_synthesized_active): press at (sxFrom, syFrom), steps
	// interpolated moves along the straight line, release at (sxTo, syTo),
	// modifiers held from press to release. The ctx bounds the step loop: a
	// canceled budget aborts the path with the partial progress named (the
	// held button is always released first).
	DragScreen(ctx context.Context, hwnd uint64, sxFrom, syFrom, sxTo, syTo int32, durationMs, steps int, button string, modifiers []string) error
	// CursorPosition is GetCursorPos (get_cursor_position).
	CursorPosition() (int32, int32)
	// ScreenSize is the primary display's physical pixel size plus the
	// system-DPI scale factor (get_screen_size).
	ScreenSize() (int32, int32, float64)
	// Wheel scrolls under the cursor; no foreground swap.
	Wheel(x, y int32, ticks int32, horizontal bool) error
	// TypeText delivers text inside with_confirmed_foreground; focus is the
	// caller's element-focus closure. The ctx bounds the chunk loop: a
	// canceled budget aborts the remaining chunks with the typed-so-far
	// progress named.
	TypeText(ctx context.Context, hwnd uint64, text string, focus func() error) error
	PressKey(hwnd uint64, key string, mods []string, focus func() error) error
	// Launch runs one resolved target, bounded at 15s inside.
	Launch(spec LaunchSpec) (pid uint32, err error)
	Kill(pid uint32) error
	// SendClose delivers WM_CLOSE to one top-level window (stop_app
	// mode:close) via SendMessageTimeoutW SMTO_ABORTIFHUNG with a 2s
	// per-window budget — a hung window errors instead of wedging the call.
	SendClose(hwnd uint64) error
	// WaitForProcessExit reports whether pid's process object is gone within
	// timeout (OpenProcess(PROCESS_SYNCHRONIZE) + WaitForSingleObject).
	WaitForProcessExit(pid uint32, timeout time.Duration) bool
}
