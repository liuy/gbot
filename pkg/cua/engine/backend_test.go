package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The fake backend the tool layer tests run against: it records the
// calls the tools make and serves scripted data.

type toolBackend struct {
	stubBackend

	calls []string

	windows      []Window
	procs        []Process
	installed    []InstalledApp
	identities   map[uint32]PackageIdentity
	fg           uint64
	appsFolderTK string
	appsFolderKD AppsFolderKind

	tree       *Tree
	treeErr    error
	capture    Image
	captureErr error
	originX    int32
	originY    int32
	originOK   bool
	metricsV   Metrics

	bring     BringResult
	bringErr  error
	killed    []uint32
	killErr   error
	closeSent []uint64
	closeErr  error
	exitNow   bool // WaitForProcessExit's scripted answer

	panicOnKill bool

	procErr    error
	listWinErr error
	installErr error
}

func (b *toolBackend) record(call string) { b.calls = append(b.calls, call) }

func (b *toolBackend) ListProcesses() ([]Process, error) {
	b.record("ListProcesses")
	return b.procs, b.procErr
}

func (b *toolBackend) PackageIdentity(pid uint32) PackageIdentity {
	return b.identities[pid]
}

func (b *toolBackend) ListWindows(pid *uint32) ([]Window, error) {
	b.record(fmt.Sprintf("ListWindows(%v)", ptrStr(pid)))
	if b.listWinErr != nil {
		return nil, b.listWinErr
	}
	var out []Window
	for _, w := range b.windows {
		if pid == nil || w.PID == *pid {
			out = append(out, w)
		}
	}
	return out, nil
}

func (b *toolBackend) WindowOwnerPID(hwnd uint64) (uint32, bool) {
	for _, w := range b.windows {
		if w.Hwnd == hwnd {
			return w.PID, true
		}
	}
	return 0, false
}

func (b *toolBackend) WindowInfoByHandle(hwnd uint64) (Window, bool) {
	b.record(fmt.Sprintf("WindowInfoByHandle(0x%x)", hwnd))
	for _, w := range b.windows {
		if w.Hwnd == hwnd {
			return w, true
		}
	}
	return Window{}, false
}

func (b *toolBackend) Metrics() Metrics { return b.metricsV }

func (b *toolBackend) ListInstalledApps() ([]InstalledApp, error) {
	b.record("ListInstalledApps")
	return b.installed, b.installErr
}

func (b *toolBackend) ResolveAppsFolderTarget(string) (string, AppsFolderKind, error) {
	return b.appsFolderTK, b.appsFolderKD, nil
}

func (b *toolBackend) WindowCaptureOrigin(uint64) (int32, int32, bool) {
	return b.originX, b.originY, b.originOK
}

func (b *toolBackend) CaptureWindow(uint64) (Image, error) {
	b.record("CaptureWindow")
	if b.captureErr != nil {
		return Image{}, b.captureErr
	}
	return b.capture, nil
}

func (b *toolBackend) CaptureScreen() (Image, error) {
	b.record("CaptureScreen")
	if b.captureErr != nil {
		return Image{}, b.captureErr
	}
	return b.capture, nil
}

func (b *toolBackend) WalkTree(hwnd uint64, query string, maxElements, maxDepth int, timeout time.Duration) (*Tree, error) {
	b.record(fmt.Sprintf("WalkTree(0x%x,%q,%d,%d,%v)", hwnd, query, maxElements, maxDepth, timeout))
	if b.treeErr != nil {
		return nil, b.treeErr
	}
	return b.tree, nil
}

func (b *toolBackend) BringToFront(hwnd uint64) (BringResult, error) {
	b.record(fmt.Sprintf("BringToFront(0x%x)", hwnd))
	return b.bring, b.bringErr
}

func (b *toolBackend) ForegroundWindow() uint64 { return b.fg }

func (b *toolBackend) Kill(pid uint32) error {
	b.record(fmt.Sprintf("Kill(%d)", pid))
	if b.panicOnKill {
		panic("boom")
	}
	if b.killErr != nil {
		return b.killErr
	}
	b.killed = append(b.killed, pid)
	return nil
}

func (b *toolBackend) SendClose(hwnd uint64) error {
	b.record(fmt.Sprintf("SendClose(0x%x)", hwnd))
	if b.closeErr != nil {
		return b.closeErr
	}
	b.closeSent = append(b.closeSent, hwnd)
	return nil
}

func (b *toolBackend) WaitForProcessExit(pid uint32, timeout time.Duration) bool {
	b.record(fmt.Sprintf("WaitForProcessExit(%d,%v)", pid, timeout))
	return b.exitNow
}

var _ Backend = (*toolBackend)(nil)

func ptrStr(p *uint32) string {
	if p == nil {
		return "nil"
	}
	return fmt.Sprint(*p)
}

func newCoreForTest(b Backend) *core {
	_, cancel := context.WithCancel(context.Background())
	return &core{backend: b, store: NewStore(), rev: NewRevisionLedger(), cancel: cancel}
}

// resultText returns the first text content block.
func resultText(res *mcp.CallToolResult) string {
	for _, ct := range res.Content {
		if tc, ok := ct.(*mcp.TextContent); ok {
			return tc.Text
		}
	}
	return ""
}

// resultTexts returns every text content block.
func resultTexts(res *mcp.CallToolResult) []string {
	var out []string
	for _, ct := range res.Content {
		if tc, ok := ct.(*mcp.TextContent); ok {
			out = append(out, tc.Text)
		}
	}
	return out
}

// resultImages counts image content blocks.
func resultImages(res *mcp.CallToolResult) int {
	n := 0
	for _, ct := range res.Content {
		if _, ok := ct.(*mcp.ImageContent); ok {
			n++
		}
	}
	return n
}

// resultStructured returns the structured payload as a map.
func resultStructured(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	if res.StructuredContent == nil {
		t.Fatalf("no structured content")
	}
	m, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("structured content is %T, want map", res.StructuredContent)
	}
	return m
}

func wantRefusal(t *testing.T, res *mcp.CallToolResult, code string) map[string]any {
	t.Helper()
	if !res.IsError {
		t.Fatalf("want isError refusal %s, got %+v", code, res)
	}
	structured := resultStructured(t, res)
	if structured["status"] != "refused" {
		t.Fatalf("status = %v", structured["status"])
	}
	ref := structured["refusal"].(map[string]any)
	if ref["code"] != code {
		t.Fatalf("refusal code = %v, want %s", ref["code"], code)
	}
	if structured["code"] != code {
		t.Fatalf("top-level code = %v", structured["code"])
	}
	return structured
}

func wantError(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if !res.IsError {
		t.Fatalf("want isError, got %+v", res)
	}
	return resultText(res)
}

// ── list_windows ─────────────────────────────────────────────────────────────

func discoveryFixture() ([]Window, []Process) {
	own := uint32(os.Getpid())
	windows := []Window{
		{Hwnd: 0x10, PID: 7, Title: "Front", X: 0, Y: 0, W: 800, H: 600, OnScreen: true},
		{Hwnd: 0x20, PID: own, Title: "Engine's own", X: 0, Y: 0, W: 100, H: 100, OnScreen: true},
		{Hwnd: 0x30, PID: 7, Title: "Hidden", X: 0, Y: 0, W: 100, H: 100, OnScreen: false, Minimized: true},
		{Hwnd: 0x40, PID: 8, Title: "Other", X: 0, Y: 0, W: 640, H: 480, OnScreen: false, Minimized: true},
	}
	procs := []Process{{PID: 7, Name: "notepad.exe"}, {PID: 8, Name: "calc.exe"}, {PID: own, Name: "gbot.exe"}}
	return windows, procs
}

func TestListWindows_PreservesOwnAndInvertsZ(t *testing.T) {
	b := &toolBackend{}
	windows, procs := discoveryFixture()
	b.windows, b.procs = windows, procs
	c := newCoreForTest(b)
	res, _, err := c.listWindows(context.Background(), nil, listWindowsIn{})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected error: %s", resultText(res))
	}
	// EnumWindows order is preserved and the engine's own window stays: it is a
	// legitimate driveable target. Upstream dropped own-pid windows only to hide
	// its cursor overlay, a window this engine does not create.
	structured := resultStructured(t, res)
	ws := structured["windows"].([]windowRow)
	if len(ws) != 4 {
		t.Fatalf("windows = %d, want 4 (own kept)", len(ws))
	}
	if ws[0].WindowID != 0x10 || ws[1].WindowID != 0x20 || ws[2].WindowID != 0x30 || ws[3].WindowID != 0x40 {
		t.Fatalf("order = %v", ws)
	}
	// z_index = n-1-i.
	for i, w := range ws {
		if w.ZIndex != len(ws)-1-i {
			t.Fatalf("z_index[%d] = %d, want %d", i, w.ZIndex, len(ws)-1-i)
		}
	}
	if ws[2].Minimized != true || ws[2].IsOnScreen != false {
		t.Fatalf("minimized row = %+v", ws[2])
	}
	if ws[0].AppName != "notepad.exe" || ws[2].AppName != "notepad.exe" {
		t.Fatalf("app names = %q %q", ws[0].AppName, ws[2].AppName)
	}
	if ws[1].AppName != "gbot.exe" {
		t.Fatalf("own window app name = %q, want gbot.exe", ws[1].AppName)
	}
	if structured["current_space_id"] != nil {
		t.Fatalf("current_space_id = %v, want null", structured["current_space_id"])
	}
	legacy := structured["_legacy_windows"].([]legacyWindow)
	if len(legacy) != 4 || legacy[0].WindowID != 0x10 {
		t.Fatalf("legacy = %v", legacy)
	}
	// Text lines.
	text := resultText(res)
	wantHeader := "✅ Found 4 window(s) across 3 app(s); 2 on-screen. (SkyLight Space SPIs unavailable — on_current_space / space_ids omitted.)"
	if !strings.HasPrefix(text, wantHeader+"\n") {
		t.Fatalf("header = %q", text)
	}
	wantRow := `- notepad.exe (pid 7) "Front" [window_id: 16]`
	if !strings.Contains(text, wantRow+"\n") {
		t.Fatalf("row missing in %q", text)
	}
	wantOff := `- notepad.exe (pid 7) "Hidden" [window_id: 48] [off-screen]`
	if !strings.Contains(text, wantOff) {
		t.Fatalf("off-screen row missing in %q", text)
	}
	// The engine's own main window MUST be listed: it is the primary
	// driveable target when an agent drives this gbot's own UI. The old
	// own-pid exclusion (inherited from upstream's cursor-overlay cleanup)
	// hid it and made the daemon invisible to itself.
	wantOwn := `- gbot.exe (pid ` + fmt.Sprint(os.Getpid()) + `) "Engine's own"`
	if !strings.Contains(text, wantOwn) {
		t.Fatalf("own window row missing in %q", text)
	}
}

func TestListWindows_OnScreenOnly(t *testing.T) {
	b := &toolBackend{}
	b.windows, b.procs = discoveryFixture()
	c := newCoreForTest(b)
	onScreen := true
	res, _, _ := c.listWindows(context.Background(), nil, listWindowsIn{OnScreenOnly: onScreen})
	ws := resultStructured(t, res)["windows"].([]windowRow)
	if len(ws) != 2 || ws[0].WindowID != 0x10 || ws[1].WindowID != 0x20 {
		t.Fatalf("on-screen windows = %v, want the front window plus the engine's own", ws)
	}
}

func TestListWindows_AppFilter(t *testing.T) {
	b := &toolBackend{}
	b.windows, b.procs = discoveryFixture()
	c := newCoreForTest(b)
	notepad := "notepad"
	res, _, _ := c.listWindows(context.Background(), nil, listWindowsIn{App: &notepad})
	ws := resultStructured(t, res)["windows"].([]windowRow)
	if len(ws) != 2 {
		t.Fatalf("notepad windows = %v", ws)
	}
	calc := "calc.exe"
	res, _, _ = c.listWindows(context.Background(), nil, listWindowsIn{App: &calc})
	ws = resultStructured(t, res)["windows"].([]windowRow)
	if len(ws) != 1 || ws[0].PID != 8 {
		t.Fatalf("calc windows = %v", ws)
	}
}

func TestListWindows_PidFilterNoResultWarning(t *testing.T) {
	b := &toolBackend{}
	windows, procs := discoveryFixture()
	b.windows, b.procs = windows, procs
	// The foreground window's pid is 8, named calc.exe.
	b.fg = 0x40
	c := newCoreForTest(b)
	pid := uint32(99)
	res, _, _ := c.listWindows(context.Background(), nil, listWindowsIn{PID: &pid})
	text := resultText(res)
	want := `⚠️ No windows found for pid 99. The pid may be wrong or the app may not have created a window yet. The current frontmost app appears to be "calc.exe" (pid 8).`
	if !strings.Contains(text, want) {
		t.Fatalf("warning missing in %q", text)
	}
	// Unknown foreground pid renders "?".
	b.fg = 0xdead
	res, _, _ = c.listWindows(context.Background(), nil, listWindowsIn{PID: &pid})
	if !strings.Contains(resultText(res), `"?" (pid 0).`) {
		t.Fatalf("unknown-foreground warning = %q", resultText(res))
	}
	// No warning when windows match or pid is absent.
	pid7 := uint32(7)
	res, _, _ = c.listWindows(context.Background(), nil, listWindowsIn{PID: &pid7})
	if strings.Contains(resultText(res), "⚠️ No windows found") {
		t.Fatal("matching pid filter must not warn")
	}
	res, _, _ = c.listWindows(context.Background(), nil, listWindowsIn{})
	if strings.Contains(resultText(res), "⚠️ No windows found") {
		t.Fatal("unfiltered call must not warn")
	}
}

// ── list_apps ────────────────────────────────────────────────────────────────

func TestListApps_MergeAndActive(t *testing.T) {
	b := &toolBackend{}
	b.windows = []Window{
		{Hwnd: 0x10, PID: 7, Title: "Doc - Notepad", OnScreen: true},
		{Hwnd: 0x40, PID: 8, Title: "Calc", OnScreen: true},
	}
	b.fg = 0x40 // foreground pid 8 → active
	b.procs = []Process{{PID: 7, Name: "notepad.exe"}, {PID: 8, Name: "CalculatorApp.exe"}}
	b.installed = []InstalledApp{
		{Name: "Notepad", BundleID: "Microsoft.WindowsNotepad_8wekyb3d8bbwe",
			LaunchPath: `shell:appsFolder\Microsoft.WindowsNotepad_8wekyb3d8bbwe!App`, Kind: "uwp"},
		{Name: "Calc", BundleID: "Calc.family", LaunchPath: `shell:appsFolder\Calc.family!App`, Kind: "uwp"},
		{Name: "Editor", LaunchPath: `C:\Program Files\Editor\editor.exe`, Kind: "desktop", LastUsed: "2026-01-02T00:00:00Z"},
	}
	// Win11's packaged apps carry an AUMID identity, which is what merges a
	// running packaged process with its AppsFolder entry.
	b.identities = map[uint32]PackageIdentity{
		7: {FamilyName: "Microsoft.WindowsNotepad_8wekyb3d8bbwe", Aumid: "Microsoft.WindowsNotepad_8wekyb3d8bbwe!App"},
		8: {FamilyName: "Calc.family", Aumid: "Calc.family!App"},
	}
	c := newCoreForTest(b)
	res, _, err := c.listApps(context.Background(), nil, listAppsIn{})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	structured := resultStructured(t, res)
	apps := structured["apps"].([]appRow)
	if len(apps) != 3 {
		t.Fatalf("apps = %+v", apps)
	}
	// pid 7 merged into the Notepad uwp row by exact launch_path AUMID match.
	if apps[0].PID != 7 || apps[0].Kind != "uwp" || apps[0].Name != "Notepad" || !apps[0].Running || apps[0].Active {
		t.Fatalf("notepad row = %+v", apps[0])
	}
	// pid 8 merged by package identity; active (foreground pid).
	if apps[1].PID != 8 || apps[1].Name != "Calc" || !apps[1].Active || apps[1].LaunchPath != `shell:appsFolder\Calc.family!App` {
		t.Fatalf("calc row = %+v", apps[1])
	}
	// Installed-only rows keep pid 0 / running false / active false.
	if apps[2].PID != 0 || apps[2].Running || apps[2].Active || apps[2].Name != "Editor" {
		t.Fatalf("editor row = %+v", apps[2])
	}
	procs := structured["processes"].([]processRow)
	if len(procs) != 2 || procs[0].Name != "Notepad" || procs[1].PID != 8 {
		t.Fatalf("processes = %+v", procs)
	}
	text := resultText(res)
	if !strings.HasPrefix(text, "✅ Found 3 app(s): 2 running, 1 installed-not-running.\n") {
		t.Fatalf("header = %q", text)
	}
	if !strings.Contains(text, "- Notepad (pid 7)\n- Calc (pid 8)") {
		t.Fatalf("running rows missing in %q", text)
	}
}

func TestListApps_BasenameCollisionPicksNewestLauncher(t *testing.T) {
	b := &toolBackend{}
	b.windows = []Window{{Hwnd: 0x10, PID: 7, Title: "Editor", OnScreen: true}}
	b.procs = []Process{{PID: 7, Name: "editor.exe"}}
	b.installed = []InstalledApp{
		{Name: "Editor A", LaunchPath: `C:\A\editor.exe`, Kind: "desktop", LastUsed: "2025-06-01T00:00:00Z"},
		{Name: "Editor B", LaunchPath: `C:\B\editor.exe`, Kind: "desktop", LastUsed: "2026-06-01T00:00:00Z"},
	}
	c := newCoreForTest(b)
	res, _, _ := c.listApps(context.Background(), nil, listAppsIn{})
	apps := resultStructured(t, res)["apps"].([]appRow)
	// The running pid merges with the most recently modified launcher; the
	// losing shortcut survives as installed-not-running.
	if apps[0].PID != 7 || apps[0].Name != "Editor B" {
		t.Fatalf("merged row = %+v", apps[0])
	}
	if len(apps) != 2 || apps[1].Name != "Editor A" || apps[1].Running {
		t.Fatalf("loser row = %+v", apps[1])
	}
}

func TestListApps_PackagedIdentityFamilyFallback(t *testing.T) {
	b := &toolBackend{}
	b.windows = []Window{{Hwnd: 0x10, PID: 7, Title: "Photos", OnScreen: true}}
	b.procs = []Process{{PID: 7, Name: "Photos.exe"}}
	b.installed = []InstalledApp{
		{Name: "Photos", BundleID: "Photos_family", LaunchPath: `shell:appsFolder\Photos_family!App`, Kind: "uwp"},
	}
	// The process has a family but no AUMID: the only family entry matches.
	b.identities = map[uint32]PackageIdentity{7: {FamilyName: "Photos_family"}}
	c := newCoreForTest(b)
	res, _, _ := c.listApps(context.Background(), nil, listAppsIn{})
	apps := resultStructured(t, res)["apps"].([]appRow)
	if apps[0].Name != "Photos" || apps[0].Kind != "uwp" || !apps[0].Running {
		t.Fatalf("family fallback row = %+v", apps[0])
	}
	// Two family entries and no AUMID: no match, plain desktop row.
	b.installed = append(b.installed, InstalledApp{Name: "Photos (secondary)", BundleID: "Photos_family", LaunchPath: `shell:appsFolder\Photos_family!Other`, Kind: "uwp"})
	res, _, _ = c.listApps(context.Background(), nil, listAppsIn{})
	apps = resultStructured(t, res)["apps"].([]appRow)
	if apps[0].Kind != "desktop" || apps[0].Name != "Photos.exe" {
		t.Fatalf("ambiguous family row = %+v", apps[0])
	}
}

func TestListApps_UnknownRunningPID(t *testing.T) {
	b := &toolBackend{}
	b.windows = []Window{{Hwnd: 0x10, PID: 7, Title: "Ghost", OnScreen: true}}
	b.procs = nil
	c := newCoreForTest(b)
	res, _, _ := c.listApps(context.Background(), nil, listAppsIn{})
	apps := resultStructured(t, res)["apps"].([]appRow)
	if apps[0].Name != "<unknown>" || apps[0].Kind != "desktop" {
		t.Fatalf("unknown row = %+v", apps[0])
	}
}

func TestPackagedInstalledMatch_Table(t *testing.T) {
	installed := []InstalledApp{
		{Name: "A", Kind: "desktop", LaunchPath: `C:\a.exe`},
		{Name: "UWP1", Kind: "uwp", BundleID: "fam", LaunchPath: `shell:appsFolder\fam!App`},
	}
	if got := packagedInstalledMatch(&PackageIdentity{Aumid: "fam!App"}, installed); got != 1 {
		t.Fatalf("aumid match = %d", got)
	}
	if got := packagedInstalledMatch(&PackageIdentity{Aumid: "fam!Other"}, installed); got != -1 {
		t.Fatalf("sibling aumid must not borrow: %d", got)
	}
	if got := packagedInstalledMatch(&PackageIdentity{FamilyName: "fam"}, installed); got != 1 {
		t.Fatalf("family match = %d", got)
	}
	if got := packagedInstalledMatch(&PackageIdentity{}, installed); got != -1 {
		t.Fatalf("no identity = %d", got)
	}
}

func TestDisambiguateInstalledMatch(t *testing.T) {
	installed := []InstalledApp{{LastUsed: "2025-01-01"}, {LastUsed: "2026-01-01"}}
	if got := disambiguateInstalledMatch(nil, installed); got != -1 {
		t.Fatalf("empty = %d", got)
	}
	if got := disambiguateInstalledMatch([]int{0}, installed); got != 0 {
		t.Fatalf("single = %d", got)
	}
	if got := disambiguateInstalledMatch([]int{0, 1}, installed); got != 1 {
		t.Fatalf("newest = %d, want 1", got)
	}
	// Blank last_used sorts first; the later candidate wins.
	blank := []InstalledApp{{LastUsed: ""}, {LastUsed: "2026-01-01"}}
	if got := disambiguateInstalledMatch([]int{0, 1}, blank); got != 1 {
		t.Fatalf("blank vs dated = %d", got)
	}
}

// ── get_window_state ─────────────────────────────────────────────────────────

func gwsBackend() (*toolBackend, *core) {
	b := &toolBackend{}
	b.windows = []Window{{Hwnd: 0x10, PID: 7, Title: "Doc", X: 100, Y: 200, W: 800, H: 600, OnScreen: true}}
	b.procs = []Process{{PID: 7, Name: "notepad.exe"}}
	b.metricsV = Metrics{ScreenW: 1920, ScreenH: 1080, VirtX: 0, VirtY: 0, VirtW: 1920, VirtH: 1080}
	b.originX, b.originY, b.originOK = 101, 201, true
	enabled := true
	disabled := false
	b.tree = &Tree{
		Complete: true,
		Markdown: `- [0] Button "OK" [actions=[invoke]]
- Text "Display is 6"
- [1] Edit "typed" [id=edit1 enabled=false]
- [2] Edit "Password" [password]
`,
		Nodes: []Node{
			{Index: 0, ControlType: "Button", Name: "OK", Element: &fakeElem{}, Enabled: &enabled,
				Actions: []string{"invoke"}, CenterX: 150, CenterY: 260, Rect: [4]int32{120, 240, 180, 280}, HasRect: true, ParentIndex: -1},
			{Index: -1, ControlType: "Text", Name: "Display is 6", ParentIndex: 0},
			{Index: 1, ControlType: "Edit", Value: "typed", Element: &fakeElem{}, Enabled: &disabled,
				AutomationID: "edit1", CenterX: 200, CenterY: 300, Rect: [4]int32{160, 290, 240, 310}, HasRect: true, ParentIndex: 0},
			{Index: 2, ControlType: "Edit", Name: "Password", Element: &fakeElem{}, IsPassword: boolPtr(true), ParentIndex: -1},
		},
	}
	return b, newCoreForTest(b)
}

// bgraFill builds a w*h BGRA buffer with a constant byte value.
func bgraFill(w, h int, v byte) []byte {
	buf := make([]byte, w*h*4)
	for i := range buf {
		buf[i] = v
	}
	return buf
}

func TestGetWindowState_HappyPath(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(800, 600, 32), W: 800, H: 600}
	res, _, err := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.IsError {
		t.Fatalf("error result: %s", resultText(res))
	}
	structured := resultStructured(t, res)
	// Header text: window_id/pid/elements/snapshot_id/ui_tree_revision.
	text := resultText(res)
	sid := structured["snapshot_id"].(string)
	rev := structured["ui_tree_revision"].(uint64)
	wantHeader := fmt.Sprintf("window_id=16 pid=7 elements=3 snapshot_id=%s ui_tree_revision=%d\n\n", sid, rev)
	if !strings.HasPrefix(text, wantHeader) {
		t.Fatalf("header = %q, want prefix %q", text, wantHeader)
	}
	if !strings.Contains(text, `- [0] Button "OK" [actions=[invoke]]`) {
		t.Fatalf("button row missing in %q", text)
	}
	if !strings.Contains(text, `- Text "Display is 6"`) {
		t.Fatalf("display-only row missing in %q", text)
	}
	// A plain read (no expect) carries no expect verdict: the reason key and
	// the ⚠️ line belong to expired expectations only.
	if _, has := structured["expect_reason"]; has {
		t.Fatalf("a plain read carries an expect verdict: %v", structured["expect_reason"])
	}
	if strings.Contains(text, "⚠️") {
		t.Fatalf("a plain read carries a warning: %q", text)
	}
	if structured["element_count"] != 3 || structured["elements_complete"] != true {
		t.Fatalf("counts = %v %v", structured["element_count"], structured["elements_complete"])
	}
	if structured["total_element_count"] != 3 || structured["returned_element_count"] != 3 {
		t.Fatalf("returned counts = %v %v", structured["total_element_count"], structured["returned_element_count"])
	}
	if structured["tree_markdown"] == "" || structured["window_title"] != "Doc" {
		t.Fatalf("markdown/title fields: %v", structured["window_title"])
	}
	if structured["window_bounds"].(map[string]any)["x"] != int32(100) {
		t.Fatalf("window_bounds = %v", structured["window_bounds"])
	}
	if structured["app_name"] != "notepad.exe" {
		t.Fatalf("app_name = %v", structured["app_name"])
	}
	if structured["screenshot_width"] != 800 || structured["screenshot_height"] != 600 {
		t.Fatalf("screenshot dims = %v", structured["screenshot_width"])
	}
	if structured["coordinate_frame"] != "window" || structured["screenshot_mime_type"] != "image/png" {
		t.Fatalf("frame fields: %v %v", structured["coordinate_frame"], structured["screenshot_mime_type"])
	}
	// Elements: token shape, label precedence, frame + screenshot_frame.
	elements := structured["elements"].([]elementEntry)
	if len(elements) != 3 {
		t.Fatalf("elements = %d", len(elements))
	}
	e := elements[0]
	if e.ElementToken != fmt.Sprintf("%s:0", sid) || e.Role != "Button" || e.Label != "OK" {
		t.Fatalf("element 0 = %+v", e)
	}
	if e.Actions == nil || e.Actions[0] != "invoke" {
		t.Fatalf("element 0 actions = %v", e.Actions)
	}
	if e.Frame == nil || e.Frame.X != 120 || e.Frame.W != 60 {
		t.Fatalf("element 0 frame = %+v", e.Frame)
	}
	// screenshot_frame: origin (101,201), scale delivered/native = 1 → (19, 39).
	if e.ScreenshotFrame == nil || e.ScreenshotFrame.X != 19 || e.ScreenshotFrame.Y != 39 {
		t.Fatalf("element 0 screenshot_frame = %+v", e.ScreenshotFrame)
	}
	// Display-only rows are not in elements.
	for _, el := range elements {
		if el.Role == "Text" {
			t.Fatalf("display-only row leaked: %+v", el)
		}
	}
	// label precedence name→value: edit's label is its value ("typed").
	if elements[1].Label != "typed" || elements[1].Value != "typed" || elements[1].Enabled == nil || *elements[1].Enabled {
		t.Fatalf("element 1 = %+v", elements[1])
	}
	if elements[1].ParentIndex == nil || *elements[1].ParentIndex != 0 {
		t.Fatalf("element 1 parent = %+v", elements[1].ParentIndex)
	}
	// Password rows carry is_password and redact the value.
	if elements[2].IsPassword == nil || !*elements[2].IsPassword || elements[2].Label != "Password" {
		t.Fatalf("element 2 = %+v", elements[2])
	}
	// The published snapshot carries ReadWhileMinimized=false and is resolvable.
	snap, ok := c.store.SnapshotFor(7, 0x10)
	if !ok || len(snap.Elements) != 3 {
		t.Fatalf("snapshot = %+v", snap)
	}
	// ui_tree_revision recorded.
	if _, ok := c.rev.CurrentRevision(7, 0x10); !ok {
		t.Fatal("revision must be recorded")
	}
	// One image content block rides along.
	if images := resultImages(res); images != 1 {
		t.Fatalf("image blocks = %d", images)
	}
}

func TestGetWindowState_WindowValidation(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: make([]byte, 100), W: 10, H: 10}
	// exact probe hit → the full listing is not consulted.
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	if res.IsError {
		t.Fatalf("exact hit errored: %s", resultText(res))
	}
	if strings.Contains(strings.Join(b.calls, ","), "ListWindows(nil)") {
		t.Fatalf("exact hit must not run the full listing: %v", b.calls)
	}
	// mismatched pid
	res, _, _ = c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 8, WindowID: 0x10})
	want := "window_id 16 belongs to pid 7, not pid 8. Call `list_windows({\"pid\": 8})` to get this pid's own windows."
	if got := wantError(t, res); got != want {
		t.Fatalf("mismatch = %q, want %q", got, want)
	}
	// missing window
	res, _, _ = c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x99})
	want = "No window with window_id 153 exists. Call `list_windows({\"pid\": 7})` for candidates."
	if got := wantError(t, res); got != want {
		t.Fatalf("missing = %q, want %q", got, want)
	}
}

func TestGetWindowState_BothFalseError(t *testing.T) {
	_, c := gwsBackend()
	no := false
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10, IncludeScreenshot: &no, IncludeAccessibilityTree: &no})
	if got := wantError(t, res); !strings.Contains(got, "Nothing to return") {
		t.Fatalf("both-false = %q", got)
	}
}

func TestGetWindowState_CaptureFailure(t *testing.T) {
	b, c := gwsBackend()
	b.captureErr = &Refusal{Code: "window_minimized", Message: "cannot capture minimized window 0x10: it has no rendered content. Call bring_to_front with this window_id to restore it first."}
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	if res.IsError {
		t.Fatalf("capture failure must ride the tree: %s", resultText(res))
	}
	structured := resultStructured(t, res)
	foundUnavailable := false
	for _, txt := range resultTexts(res) {
		if strings.Contains(txt, "screenshot unavailable: cannot capture minimized window") {
			foundUnavailable = true
		}
	}
	if !foundUnavailable {
		t.Fatalf("screenshot-unavailable text missing in %q", resultTexts(res))
	}
	if !strings.Contains(structured["screenshot_error"].(string), "bring_to_front") {
		t.Fatalf("screenshot_error = %v", structured["screenshot_error"])
	}
}

func TestGetWindowState_TruncatedTree(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(800, 600, 0), W: 800, H: 600}
	out := WalkOutcome{TimeoutMs: 1000, Stop: StopTimeout, NodesVisited: 40, NodesPending: 7, ElapsedMs: 1004}
	b.tree = &Tree{
		Complete: false,
		Markdown: "- [0] Button \"OK\"\n",
		Nodes: []Node{
			{Index: 0, ControlType: "Button", Name: "OK", Element: &fakeElem{}},
		},
		WalkNote: TruncationNote("timeout", 1000, 40, 7),
		Outcome:  out,
	}
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	structured := resultStructured(t, res)
	text := resultText(res)
	if structured["truncated"] != true || structured["truncation_reason"] != "timeout" {
		t.Fatalf("walk fields = %v %v", structured["truncated"], structured["truncation_reason"])
	}
	if structured["nodes_visited"] != 40 || structured["nodes_pending"] != 7 || structured["walk_elapsed_ms"] != uint64(1004) || structured["timeout_ms"] != uint64(1000) {
		t.Fatalf("walk outcome fields = %v", structured)
	}
	if structured["elements_complete"] != false {
		t.Fatalf("elements_complete = %v", structured["elements_complete"])
	}
	if !strings.HasPrefix(text, "window_id=16 pid=7 elements=1 snapshot_id=") {
		t.Fatalf("header = %q", text)
	}
	if !strings.Contains(text, "⚠️ PARTIAL TREE: the 1000 ms timeout_ms budget ran out after 40 node(s) (7 discovered but not visited).") {
		t.Fatalf("partial-tree note missing in %q", text)
	}
	// count == 0 + a walk note → degraded_reason is that note.
	b.tree.Nodes = nil
	b.tree.Markdown = ""
	res, _, _ = c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	structured = resultStructured(t, res)
	if structured["degraded"] != true || !strings.Contains(structured["degraded_reason"].(string), "PARTIAL TREE") {
		t.Fatalf("degraded = %v %v", structured["degraded"], structured["degraded_reason"])
	}
	if _, has := structured["escalation"]; has {
		t.Fatal("a walk-note degradation must not carry the ax_tree_empty escalation")
	}
}

func TestGetWindowState_DegradedEmptyTree(t *testing.T) {
	b, c := gwsBackend()
	b.tree = &Tree{Complete: true, Markdown: "(empty)"}
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	structured := resultStructured(t, res)
	if structured["degraded"] != true {
		t.Fatalf("degraded = %v", structured["degraded"])
	}
	reason := structured["degraded_reason"].(string)
	if !strings.HasPrefix(reason, "ax_tree_empty:") {
		t.Fatalf("degraded_reason = %q", reason)
	}
	esc := structured["escalation"].(map[string]any)
	if esc["recommended"] != "px" || !strings.Contains(esc["reason"].(string), "act by pixel") {
		t.Fatalf("escalation = %v", esc)
	}
}

func TestGetWindowState_ReadWhileMinimizedPublished(t *testing.T) {
	b, c := gwsBackend()
	b.tree.ReadWhileMinimized = true
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	if res.IsError {
		t.Fatalf("error: %s", resultText(res))
	}
	snap, ok := c.store.SnapshotFor(7, 0x10)
	if !ok || !snap.ReadWhileMinimized {
		t.Fatalf("snapshot ReadWhileMinimized = %+v", snap)
	}
}

func TestGetWindowState_ScreenshotOnlyRefresh(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(800, 600, 1), W: 800, H: 600}
	// First: a full read mints the snapshot.
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	sid := resultStructured(t, res)["snapshot_id"].(string)
	// Second: screenshot-only read keeps the id and refreshes the frame.
	no := false
	res, _, _ = c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10, IncludeAccessibilityTree: &no})
	structured := resultStructured(t, res)
	if structured["snapshot_id"] != sid {
		t.Fatalf("screenshot-only read minted %v, want %v", structured["snapshot_id"], sid)
	}
	if structured["screenshot_refreshed_snapshot"] != true {
		t.Fatalf("refresh flag = %v", structured["screenshot_refreshed_snapshot"])
	}
	if !strings.Contains(resultText(res), "Screenshot only: snapshot "+sid+" keeps its rows") {
		t.Fatalf("refresh text = %q", resultText(res))
	}
	if _, ok := structured["elements"]; ok {
		t.Fatal("screenshot-only read must not carry elements")
	}
	snap, _ := c.store.SnapshotFor(7, 0x10)
	if snap.Frame.Scale != 1.0 || snap.Frame.W != 800 {
		t.Fatalf("refreshed frame = %+v", snap.Frame)
	}
	// Third: a screenshot-only read with no snapshot yet publishes an empty one.
	c2 := newCoreForTest(b)
	res, _, _ = c2.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10, IncludeAccessibilityTree: &no})
	structured = resultStructured(t, res)
	if structured["snapshot_id"] == nil || structured["screenshot_refreshed_snapshot"] != nil {
		t.Fatalf("first screenshot-only read = %v", structured)
	}
	if _, ok := structured["invalidated_snapshot_ids"]; ok {
		t.Fatal("no earlier snapshot to invalidate")
	}
}

func TestGetWindowState_QueryProjection(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(800, 600, 0), W: 800, H: 600}
	// The backend's WalkTree returns the FILTERED markdown for a query read
	// (upstream filter_query_rows); the fake mirrors that contract.
	b.tree.Markdown = `- [0] Button "OK" [actions=[invoke]]
`
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10, Query: "OK"})
	structured := resultStructured(t, res)
	elements := structured["elements"].([]elementEntry)
	// Only the OK button's row survives the projection; the ancestor-less
	// edit and the display-only text row do not match.
	if len(elements) != 1 || elements[0].ElementIndex != 0 {
		t.Fatalf("projected elements = %+v", elements)
	}
	if structured["total_element_count"] != 3 || structured["returned_element_count"] != 1 {
		t.Fatalf("counts = %v %v", structured["total_element_count"], structured["returned_element_count"])
	}
	if !strings.Contains(resultText(res), `[0] Button "OK"`) {
		t.Fatalf("projected markdown = %q", resultText(res))
	}
}

func TestGetWindowState_TimeoutDefaults(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(800, 600, 0), W: 800, H: 600}
	_, _, _ = c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	last := b.calls[len(b.calls)-2] // WalkTree runs before CaptureWindow
	if !strings.Contains(last, "WalkTree(0x10,\"\",250,25,1s)") {
		t.Fatalf("WalkTree call = %q (calls %v)", last, b.calls)
	}
	// Explicit values pass through, clamped.
	tooBig := 999999
	_, _, _ = c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10, TimeoutMs: &tooBig})
	last = b.calls[len(b.calls)-2]
	if !strings.Contains(last, "2m0s") {
		t.Fatalf("clamped timeout = %q", last)
	}
}

// ── zoom ─────────────────────────────────────────────────────────────────────

func zoomSetup(t *testing.T) (*toolBackend, *core) {
	t.Helper()
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(800, 600, 64), W: 800, H: 600}
	if _, _, err := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10}); err != nil {
		t.Fatalf("prime read: %v", err)
	}
	return b, c
}

func TestZoom_HappyPath(t *testing.T) {
	_, c := zoomSetup(t)
	// The caller's coordinates are delivered-image pixels (scale 1 here).
	res, _, err := c.zoom(context.Background(), nil, zoomIn{PID: 7, WindowID: 0x10, X1: 10, Y1: 10, X2: 110, Y2: 60})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.IsError {
		t.Fatalf("zoom refused: %s", resultText(res))
	}
	structured := resultStructured(t, res)
	// Region (10,10)-(110,60) with 20% padding: (max(10-20,0), …)-(110+20, 60+20) → 130x70.
	if structured["width"] != 130 || structured["height"] != 70 {
		t.Fatalf("crop dims = %v %v (20%% padding)", structured["width"], structured["height"])
	}
	if structured["format"] != "jpeg" || structured["mime_type"] != "image/jpeg" {
		t.Fatalf("format = %v", structured)
	}
	if !strings.HasPrefix(resultText(res), "✅ Zoomed region captured at native resolution.") {
		t.Fatalf("text = %q", resultText(res))
	}
	if strings.Contains(resultText(res), "from_zoom") {
		t.Fatal("trimmed zoom text must not carry from_zoom advice")
	}
	images := resultImages(res)
	if images != 1 {
		t.Fatalf("image blocks = %d", images)
	}
	// The zoom context rides the snapshot.
	if z := zoomContextOf(t, c); z == nil || z.ScaleInv != 1 {
		t.Fatalf("zoom ctx = %+v, want scale_inv 1", z)
	}
}

// zoomContextOf reads the zoom context recorded on pid 7 / window 0x10's
// current snapshot (nil when none was recorded).
func zoomContextOf(t *testing.T, c *core) *ZoomContext {
	t.Helper()
	snap, ok := c.store.SnapshotFor(7, 0x10)
	if !ok || snap.Frame == nil {
		t.Fatalf("snapshot frame missing: %+v %v", snap, ok)
	}
	return snap.Frame.Zoom
}

func TestZoom_Validation(t *testing.T) {
	_, c := zoomSetup(t)
	res, _, _ := c.zoom(context.Background(), nil, zoomIn{PID: 7, WindowID: 0x10, X1: 50, Y1: 10, X2: 40, Y2: 60})
	if got := wantError(t, res); got != "Invalid region: x2 must be > x1 and y2 must be > y1." {
		t.Fatalf("region = %q", got)
	}
	res, _, _ = c.zoom(context.Background(), nil, zoomIn{PID: 7, WindowID: 0x10, X1: 0, Y1: 0, X2: 501, Y2: 60})
	if got := wantError(t, res); !strings.Contains(got, "Zoom region too wide: 501 px > 500 px max") {
		t.Fatalf("wide = %q", got)
	}
	// Missing screenshot context.
	c2 := newCoreForTest(&toolBackend{})
	res, _, _ = c2.zoom(context.Background(), nil, zoomIn{PID: 7, WindowID: 0x10, X1: 0, Y1: 0, X2: 100, Y2: 100})
	wantRefusal(t, res, "screenshot_context_missing")
}

func TestZoom_ScaleByStoredRatio(t *testing.T) {
	b, c := gwsBackend()
	// Delivered 400 wide of native 800 → scale 0.5 stored.
	b.capture = Image{Pix: bgraFill(800, 600, 64), W: 800, H: 600}
	maxDim := 400
	primed, _, err := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10, MaxImageDimension: &maxDim})
	if err != nil {
		t.Fatalf("prime: %v", err)
	}
	if resultStructured(t, primed)["frame_scale"] != 0.5 {
		t.Fatalf("frame_scale = %v", resultStructured(t, primed)["frame_scale"])
	}
	// Frame.Scale is native/delivered (2.0), and the caller's delivered-image
	// coordinates multiply by it: a (0,0)-(300,150) delivered region is
	// (0,0)-(600,300) native; 20% padding + the 500px cap downscale it.
	res, _, _ := c.zoom(context.Background(), nil, zoomIn{PID: 7, WindowID: 0x10, X1: 0, Y1: 0, X2: 300, Y2: 150})
	if res.IsError {
		t.Fatalf("zoom refused: %s", resultText(res))
	}
	structured := resultStructured(t, res)
	if structured["width"] != 500 || structured["height"] != 250 {
		t.Fatalf("capped crop = %v %v", structured["width"], structured["height"])
	}
	// The padded native crop is 720 px wide, downscaled to the 500 px cap.
	if z := zoomContextOf(t, c); z == nil || z.ScaleInv != 720.0/500.0 {
		t.Fatalf("scale_inv = %+v, want 720/500 after the cap", z)
	}
}

// ── bring_to_front ───────────────────────────────────────────────────────────

func TestBringToFront_Focused(t *testing.T) {
	b := &toolBackend{}
	b.windows = []Window{{Hwnd: 0x10, PID: 7, Title: "Doc"}, {Hwnd: 0x11, PID: 7, Title: "Second"}}
	b.bring = BringResult{PrevFG: 0x99, NowFG: 0x10, Raised: true, Restored: false}
	c := newCoreForTest(b)
	res, _, err := c.bringToFront(context.Background(), nil, bringToFrontIn{PID: 7})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.IsError {
		t.Fatalf("error: %s", resultText(res))
	}
	if !strings.Contains(resultText(res), "✅ bring_to_front: pid 7 hwnd 0x10 is now foreground (was 0x99).") {
		t.Fatalf("text = %q", resultText(res))
	}
	structured := resultStructured(t, res)
	if structured["landed_on_target"] != true || structured["raised"] != true || structured["restored"] != false {
		t.Fatalf("structured = %v", structured)
	}
	if structured["previous_fg_hwnd"] != "0x99" || structured["now_fg_hwnd"] != "0x10" || structured["target_hwnd"] != "0x10" {
		t.Fatalf("hwnd fields = %v", structured)
	}
	// Explicit window_id skips the listing.
	b.bring.NowFG = 0x11
	callsBefore := len(b.calls)
	res, _, _ = c.bringToFront(context.Background(), nil, bringToFrontIn{PID: 7, WindowID: uint64p(0x11)})
	for _, call := range b.calls[callsBefore:] {
		if strings.HasPrefix(call, "ListWindows") {
			t.Fatalf("explicit window_id must not list windows: %v", b.calls[callsBefore:])
		}
	}
	if !strings.Contains(resultText(res), "hwnd 0x11 is now foreground") {
		t.Fatalf("explicit-window text = %q", resultText(res))
	}
}

func TestBringToFront_NotFocused(t *testing.T) {
	b := &toolBackend{}
	b.windows = []Window{{Hwnd: 0x10, PID: 7, Title: "Doc"}}
	// Raised but not focused → the z-order-raise message.
	b.bring = BringResult{PrevFG: 0x99, NowFG: 0x55, Raised: true, Restored: true}
	c := newCoreForTest(b)
	res, _, _ := c.bringToFront(context.Background(), nil, bringToFrontIn{PID: 7})
	wantError(t, res)
	structured := resultStructured(t, res)
	if structured["code"] != "foreground_unavailable" || structured["effect"] != "refused" {
		t.Fatalf("structured = %v", structured)
	}
	if structured["landed_on_target"] != false || structured["actual_foreground_window_id"] != uint64(0x55) {
		t.Fatalf("structured = %v", structured)
	}
	if !strings.Contains(resultText(res), "foreground activation failed") {
		t.Fatalf("raised-but-not-focused text = %q", resultText(res))
	}
	// Neither raised nor focused.
	b.bring = BringResult{PrevFG: 0x99, NowFG: 0x55}
	res, _, _ = c.bringToFront(context.Background(), nil, bringToFrontIn{PID: 7})
	if !strings.Contains(resultText(res), "could neither focus nor raise") {
		t.Fatalf("text = %q", resultText(res))
	}
}
func TestBringToFront_NoWindows(t *testing.T) {
	b := &toolBackend{}
	c := newCoreForTest(b)
	res, _, _ := c.bringToFront(context.Background(), nil, bringToFrontIn{PID: 7})
	if got := wantError(t, res); got != "bring_to_front: no windows found for pid 7. Provide window_id." {
		t.Fatalf("text = %q", got)
	}
	// Backend error surfaces wrapped.
	b.windows = []Window{{Hwnd: 1, PID: 7}}
	b.bringErr = errors.New("hwnd 0x1 is not a valid window")
	res, _, _ = c.bringToFront(context.Background(), nil, bringToFrontIn{PID: 7})
	if got := wantError(t, res); got != "bring_to_front: hwnd 0x1 is not a valid window" {
		t.Fatalf("wrapped = %q", got)
	}
}

// ── stop_app ─────────────────────────────────────────────────────────────────

func TestStopApp(t *testing.T) {
	b := &toolBackend{exitNow: true}
	b.windows = []Window{{Hwnd: 0x11, PID: 7}, {Hwnd: 0x22, PID: 7}}
	c := newCoreForTest(b)
	res, _, err := c.stopApp(context.Background(), nil, stopAppIn{PID: 7})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.IsError || !strings.Contains(resultText(res), "✅ Closed pid 7: 2/2 window(s) got WM_CLOSE") {
		t.Fatalf("result = %v %q", res.IsError, resultText(res))
	}
	structured := resultStructured(t, res)
	if structured["ok"] != true || structured["pid"] != uint32(7) || structured["mode"] != "close" ||
		structured["windows_closed"] != 2 {
		t.Fatalf("structured = %v", structured)
	}
	// Default mode=close dispatch: WM_CLOSE to every top-level window of the
	// pid, never TerminateProcess.
	if len(b.closeSent) != 2 || b.closeSent[0] != 0x11 || b.closeSent[1] != 0x22 {
		t.Fatalf("closeSent = %v", b.closeSent)
	}
	if len(b.killed) != 0 {
		t.Fatalf("close escalated to Kill: %v", b.calls)
	}
	if len(b.calls) != 4 || !strings.Contains(b.calls[3], "WaitForProcessExit(7,5s)") {
		t.Fatalf("wait call = %v", b.calls)
	}
	// mode=kill passes through to TerminateProcess, no windows touched.
	b2 := &toolBackend{}
	c2 := newCoreForTest(b2)
	res, _, _ = c2.stopApp(context.Background(), nil, stopAppIn{PID: 4242, Mode: "kill"})
	if res.IsError || resultText(res) != "✅ Terminated pid 4242." {
		t.Fatalf("kill mode = %v %q", res.IsError, resultText(res))
	}
	if len(b2.killed) != 1 || b2.killed[0] != 4242 || len(b2.closeSent) != 0 || len(b2.calls) != 1 {
		t.Fatalf("kill passthrough = %v", b2.calls)
	}
	// A hung window's failed delivery is not fatal: the count reflects it and
	// the exit wait still decides the verdict.
	b3 := &toolBackend{exitNow: true, closeErr: errors.New("WM_CLOSE to hwnd 0x11 was not delivered within 2000ms")}
	b3.windows = []Window{{Hwnd: 0x11, PID: 7}}
	c3 := newCoreForTest(b3)
	res, _, _ = c3.stopApp(context.Background(), nil, stopAppIn{PID: 7})
	if res.IsError || !strings.Contains(resultText(res), "✅ Closed pid 7: 0/1 window(s) got WM_CLOSE") {
		t.Fatalf("hung-window close = %v %q", res.IsError, resultText(res))
	}
	if len(b3.closeSent) != 0 || len(b3.killed) != 0 {
		t.Fatalf("hung-window dispatch = %v", b3.calls)
	}
	// pid 0 rejected before the backend call.
	res, _, _ = c.stopApp(context.Background(), nil, stopAppIn{})
	if got := wantError(t, res); got != "stop_app: `pid` must be a positive integer" {
		t.Fatalf("pid 0 = %q", got)
	}
	if len(b.calls) != 4 {
		t.Fatalf("pid 0 must not reach the backend: %v", b.calls)
	}
	// An unknown mode is an input error, not a dispatch.
	res, _, _ = c.stopApp(context.Background(), nil, stopAppIn{PID: 7, Mode: "soft"})
	if got := wantError(t, res); got != `stop_app: "mode" must be "close" or "kill"` {
		t.Fatalf("bad mode = %q", got)
	}
	// Backend errors wrap.
	b2.killErr = errors.New("OpenProcess(pid=9) failed")
	res, _, _ = c2.stopApp(context.Background(), nil, stopAppIn{PID: 9, Mode: "kill"})
	if got := wantError(t, res); got != "stop_app: OpenProcess(pid=9) failed" {
		t.Fatalf("wrap = %q", got)
	}
}

func TestStopApp_WindowlessRefusal(t *testing.T) {
	b := &toolBackend{}
	c := newCoreForTest(b)
	res, _, _ := c.stopApp(context.Background(), nil, stopAppIn{PID: 33})
	if !res.IsError {
		t.Fatalf("want refusal, got %q", resultText(res))
	}
	structured := resultStructured(t, res)
	if structured["status"] != "refused" {
		t.Fatalf("status = %v", structured["status"])
	}
	ref := structured["refusal"].(map[string]any)
	if ref["code"] != "no_windows" {
		t.Fatalf("code = %v", ref["code"])
	}
	if ref["message"] != "stop_app: pid 33 has no windows to close; use mode:kill" {
		t.Fatalf("message = %q", ref["message"])
	}
	// The refusal must not touch the process at all.
	if len(b.closeSent) != 0 || len(b.killed) != 0 || len(b.calls) != 1 {
		t.Fatalf("windowless close dispatched: %v", b.calls)
	}
}

func TestStopApp_StillRunningRefusal(t *testing.T) {
	b := &toolBackend{exitNow: false} // the process survives the whole budget
	b.windows = []Window{{Hwnd: 0x33, PID: 44}}
	c := newCoreForTest(b)
	res, _, _ := c.stopApp(context.Background(), nil, stopAppIn{PID: 44})
	if !res.IsError {
		t.Fatalf("want refusal, got %q", resultText(res))
	}
	structured := resultStructured(t, res)
	ref := structured["refusal"].(map[string]any)
	if structured["status"] != "refused" || ref["code"] != "still_running" {
		t.Fatalf("envelope = %v", structured)
	}
	if ref["message"] != "stop_app: pid 44 still running 5s after WM_CLOSE "+
		"(possibly an unsaved-changes dialog on the desktop); use mode:kill to force" {
		t.Fatalf("message = %q", ref["message"])
	}
	// NO escalation: the kill path is never reached from close.
	if len(b.killed) != 0 {
		t.Fatalf("close escalated to Kill: %v", b.calls)
	}
	if len(b.closeSent) != 1 || b.closeSent[0] != 0x33 {
		t.Fatalf("closeSent = %v", b.closeSent)
	}
}

func TestGuardTool_StopPanic(t *testing.T) {
	b := &toolBackend{panicOnKill: true}
	c := newCoreForTest(b)
	// The guard wraps at registration; call the wrapped handler the way the
	// server does.
	h := guardTool("stop_app", c.stopApp)
	res, _, _ := h(context.Background(), nil, stopAppIn{PID: 5, Mode: "kill"})
	if got := wantError(t, res); got != "gbot-cua internal error in stop_app: boom" {
		t.Fatalf("panic result = %q", got)
	}
	// The same core keeps serving: the next call succeeds.
	b.panicOnKill = false
	res, _, _ = h(context.Background(), nil, stopAppIn{PID: 5, Mode: "kill"})
	if res.IsError {
		t.Fatalf("post-panic call failed: %s", resultText(res))
	}
}

// ── get_desktop_state ────────────────────────────────────────────────────────

func TestGetDesktopState(t *testing.T) {
	b := &toolBackend{}
	b.metricsV = Metrics{ScreenW: 1920, ScreenH: 1080}
	b.capture = Image{Pix: bgraFill(1920, 1080, 8), W: 1920, H: 1080, ScaleFactor: 1.5}
	c := newCoreForTest(b)
	res, _, err := c.getDesktopState(context.Background(), nil, getDesktopStateIn{})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.IsError {
		t.Fatalf("error: %s", resultText(res))
	}
	if got := resultText(res); got != "desktop screenshot 1920x1080 px (screen 1920x1080 px)" {
		t.Fatalf("text = %q", got)
	}
	structured := resultStructured(t, res)
	for k, want := range map[string]any{
		"platform": "windows", "display": "primary", "screenshot_width": 1920,
		"screenshot_height": 1080, "screen_width": int32(1920), "screen_height": int32(1080),
		"scale_factor": 1.5, "screenshot_mime_type": "image/png",
	} {
		if structured[k] != want {
			t.Fatalf("%s = %v, want %v", k, structured[k], want)
		}
	}
	// Cap applied: original dims surface alongside.
	maxDim := 960
	res, _, _ = c.getDesktopState(context.Background(), nil, getDesktopStateIn{MaxImageDimension: &maxDim})
	structured = resultStructured(t, res)
	if structured["screenshot_width"] != 960 || structured["screenshot_height"] != 540 {
		t.Fatalf("capped dims = %v %v", structured["screenshot_width"], structured["screenshot_height"])
	}
	if structured["screenshot_original_width"] != 1920 || structured["screenshot_original_height"] != 1080 {
		t.Fatalf("original dims = %v", structured)
	}
	if got := resultText(res); got != "desktop screenshot 960x540 px (screen 1920x1080 px)" {
		t.Fatalf("capped text = %q", got)
	}
	// Capture failure errors.
	b.captureErr = errors.New("GetDC failed")
	res, _, _ = c.getDesktopState(context.Background(), nil, getDesktopStateIn{})
	if got := wantError(t, res); !strings.HasPrefix(got, "Desktop screenshot failed: GetDC failed") {
		t.Fatalf("capture failure = %q", got)
	}
}

// ── TestBackendStub ──────────────────────────────────────────────────────────

func TestBackendStub(t *testing.T) {
	b := NewStubBackend()
	// Init nil; ForegroundWindow 0; RestoreForeground returns at once.
	if err := b.Init(); err != nil {
		t.Fatalf("Init = %v", err)
	}
	if b.ForegroundWindow() != 0 {
		t.Fatal("ForegroundWindow = nonzero")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.RestoreForeground(1, 2)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RestoreForeground blocked")
	}
	if _, ok := b.WindowInfoByHandle(7); ok {
		t.Fatal("WindowInfoByHandle must be false")
	}
	refusals := map[string]func() error{
		"ListProcesses":     func() error { _, err := b.ListProcesses(); return err },
		"ListWindows":       func() error { _, err := b.ListWindows(nil); return err },
		"ListInstalledApps": func() error { _, err := b.ListInstalledApps(); return err },
		"CaptureWindow":     func() error { _, err := b.CaptureWindow(1); return err },
		"CaptureScreen":     func() error { _, err := b.CaptureScreen(); return err },
		"WalkTree":          func() error { _, err := b.WalkTree(1, "", 1, 1, time.Second); return err },
		"BringToFront":      func() error { _, err := b.BringToFront(1); return err },
		"ShowWindow":        func() error { return b.ShowWindow(1, SW_SHOWMINNOACTIVE) },
		"ClickScreen":       func() error { return b.ClickScreen(1, 0, 0, "left", 1) },
		"DragScreen":        func() error { return b.DragScreen(context.Background(), 1, 0, 0, 1, 1, 1, 1, "left", nil) },
		"Wheel":             func() error { return b.Wheel(0, 0, 0, false) },
		"TypeText":          func() error { return b.TypeText(context.Background(), 1, "", nil) },
		"PressKey":          func() error { return b.PressKey(1, "a", nil, nil) },
		"Launch":            func() error { _, err := b.Launch(LaunchSpec{}); return err },
		"Kill":              func() error { return b.Kill(1) },
		"SendClose":         func() error { return b.SendClose(1) },
	}
	for name, fn := range refusals {
		err := fn()
		r, ok := err.(*Refusal)
		if !ok || r.Code != "unsupported_platform" {
			t.Fatalf("%s = %v, want unsupported_platform refusal", name, err)
		}
		if r.Message != "gbot-cua drives Windows desktops only" {
			t.Fatalf("%s message = %q", name, r.Message)
		}
	}
	// Value-shaped members stay empty.
	if id := b.PackageIdentity(1); id != (PackageIdentity{}) {
		t.Fatalf("PackageIdentity = %v", id)
	}
	if b.WaitForProcessExit(1, time.Second) {
		t.Fatal("WaitForProcessExit must be false on the stub")
	}
	if tk, kind, err := b.ResolveAppsFolderTarget("x"); tk != "" || kind != AppsFolderMiss || err != nil {
		t.Fatalf("ResolveAppsFolderTarget = %q %v %v", tk, kind, err)
	}
	if m := b.Metrics(); m != (Metrics{}) {
		t.Fatalf("Metrics = %v", m)
	}

	// New() wires the stub and returns a close func.
	_, closeFn, err := New(Options{Backend: b})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = closeFn() }()
	// The same set registerTools declared.
	c := newCoreForTest(b)
	names := registerTools(mcp.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, nil), c)
	want := []string{"list_apps", "list_windows", "get_window_state", "get_desktop_state",
		"stop_app", "bring_to_front", "zoom",
		"click", "type_text", "press_key", "hotkey", "set_value", "scroll", "drag",
		"get_cursor_position", "get_screen_size", "start_app"}
	if len(names) != len(want) {
		t.Fatalf("registered = %v", names)
	}
	for i, n := range want {
		if names[i] != n {
			t.Fatalf("registered[%d] = %q, want %q", i, names[i], n)
		}
	}
}

// TestSessionIdleTimeout lives in store_test.go's package block sibling; see
// store_test.go.

func uint64p(v uint64) *uint64 { return &v }

func TestBitmapToScreenSeam(t *testing.T) {
	// The capture origin seam: a real origin shifts the bitmap point; a
	// missing origin falls back to (0,0).
	b := &toolBackend{originX: 100, originY: 50, originOK: true}
	x, y := BitmapToScreen(b, 1, 10, 20, 2.0)
	if x != 120 || y != 90 {
		t.Fatalf("bitmap_to_screen = %d %d", x, y)
	}
	b.originOK = false
	x, y = BitmapToScreen(b, 1, 10, 20, 2.0)
	if x != 20 || y != 40 {
		t.Fatalf("fallback bitmap_to_screen = %d %d", x, y)
	}
}
