package engine

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

// Discovery payloads the ported list_apps/list_windows/get_desktop_state
// tests do not pin field-for-field.

// A running pid appears once no matter how many windows it owns, and a
// merged row carries every installed-app field, not just the name.
func TestListApps_DedupsWindowsAndCarriesAllFields(t *testing.T) {
	b := &toolBackend{}
	b.windows = []Window{
		{Hwnd: 0x10, PID: 7, Title: "main", OnScreen: true},
		{Hwnd: 0x11, PID: 7, Title: "about:blank", OnScreen: true},
	}
	b.procs = []Process{{PID: 7, Name: "editor.exe"}}
	b.installed = []InstalledApp{
		{Name: "Editor", BundleID: "com.editor", LaunchPath: `C:\e\editor.exe`,
			Kind: "desktop", LastUsed: "2026-01-02T00:00:00Z"},
		{Name: "Viewer", BundleID: "com.viewer", LaunchPath: `C:\v\viewer.exe`,
			Kind: "desktop", LastUsed: "2026-02-03T00:00:00Z"},
	}
	c := newCoreForTest(b)
	res, _, err := c.listApps(context.Background(), nil, listAppsIn{})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	structured := resultStructured(t, res)
	apps := structured["apps"].([]appRow)
	want := []appRow{
		{PID: 7, Name: "Editor", BundleID: "com.editor", Running: true,
			Kind: "desktop", LaunchPath: `C:\e\editor.exe`, LastUsed: "2026-01-02T00:00:00Z"},
		{Name: "Viewer", BundleID: "com.viewer", Running: false,
			Kind: "desktop", LaunchPath: `C:\v\viewer.exe`, LastUsed: "2026-02-03T00:00:00Z"},
	}
	if !reflect.DeepEqual(apps, want) {
		t.Fatalf("apps = %+v, want %+v", apps, want)
	}
	procs := structured["processes"].([]processRow)
	if !reflect.DeepEqual(procs, []processRow{{PID: 7, Name: "Editor"}}) {
		t.Fatalf("processes = %+v", procs)
	}
	if !strings.HasPrefix(resultText(res), "✅ Found 2 app(s): 1 running, 1 installed-not-running.\n") {
		t.Fatalf("header = %q", resultText(res))
	}
}

// The most recent launcher wins; a strict comparison keeps the first
// candidate when last_used ties.
func TestDisambiguateInstalledMatch_NewestFirstAndTies(t *testing.T) {
	want := 0
	newestFirst := []InstalledApp{{LastUsed: "2026-06-01"}, {LastUsed: "2025-06-01"}}
	if got := disambiguateInstalledMatch([]int{0, 1}, newestFirst); got != want {
		t.Fatalf("newest-first candidates = %d, want 0", got)
	}
	tie := []InstalledApp{{LastUsed: "2026-06-01"}, {LastUsed: "2026-06-01"}}
	if got := disambiguateInstalledMatch([]int{0, 1}, tie); got != want {
		t.Fatalf("tied candidates = %d, want the first candidate", got)
	}
}

// The records carry the window rectangle and the layer field, and the
// legacy alias mirrors every per-window field.
func TestListWindows_RecordFieldsAndLegacyAlias(t *testing.T) {
	b := &toolBackend{}
	b.windows = []Window{
		{Hwnd: 0x10, PID: 7, Title: "Front", X: 100, Y: 200, W: 800, H: 600, OnScreen: true},
		{Hwnd: 0x20, PID: 8, Title: "Hidden", X: -5, Y: -10, W: 320, H: 240},
	}
	b.procs = []Process{{PID: 7, Name: "notepad.exe"}, {PID: 8, Name: "calc.exe"}}
	c := newCoreForTest(b)
	res, _, err := c.listWindows(context.Background(), nil, listWindowsIn{})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	structured := resultStructured(t, res)
	ws := structured["windows"].([]windowRow)
	if len(ws) != 2 {
		t.Fatalf("windows = %d", len(ws))
	}
	if ws[0].Layer != 0 || ws[1].Layer != 0 {
		t.Fatalf("layers = %d %d, want 0 0", ws[0].Layer, ws[1].Layer)
	}
	if !reflect.DeepEqual(ws[0].Bounds, bounds{X: 100, Y: 200, Width: 800, Height: 600}) {
		t.Fatalf("bounds[0] = %+v", ws[0].Bounds)
	}
	if !reflect.DeepEqual(ws[1].Bounds, bounds{X: -5, Y: -10, Width: 320, Height: 240}) {
		t.Fatalf("bounds[1] = %+v", ws[1].Bounds)
	}
	wantLegacy := []legacyWindow{
		{WindowID: 0x10, PID: 7, Title: "Front", X: 100, Y: 200, W: 800, H: 600, IsOnScreen: true},
		{WindowID: 0x20, PID: 8, Title: "Hidden", X: -5, Y: -10, W: 320, H: 240},
	}
	if !reflect.DeepEqual(structured["_legacy_windows"].([]legacyWindow), wantLegacy) {
		t.Fatalf("legacy = %+v", structured["_legacy_windows"])
	}
}

// An unfiltered empty list must not borrow the missing-pid warning.
func TestListWindows_EmptyUnfilteredListDoesNotWarn(t *testing.T) {
	b := &toolBackend{}
	c := newCoreForTest(b)
	res, _, err := c.listWindows(context.Background(), nil, listWindowsIn{})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	text := resultText(res)
	if strings.Contains(text, "⚠️ No windows found") {
		t.Fatalf("unfiltered empty list must not warn: %q", text)
	}
	if !strings.HasPrefix(text, "✅ Found 0 window(s) across 0 app(s); 0 on-screen.") {
		t.Fatalf("header = %q", text)
	}
}

// A zero scale factor from the backend reads as 1.0 in the payload.
func TestGetDesktopState_ZeroScaleFactorReadsAsOne(t *testing.T) {
	b := &toolBackend{}
	b.capture = Image{Pix: bgraFill(64, 32, 0), W: 64, H: 32}
	c := newCoreForTest(b)
	res, _, err := c.getDesktopState(context.Background(), nil, getDesktopStateIn{})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	structured := resultStructured(t, res)
	if structured["scale_factor"] != 1.0 {
		t.Fatalf("scale_factor = %v, want 1.0", structured["scale_factor"])
	}
	if structured["screenshot_width"] != 64 || structured["screenshot_height"] != 32 {
		t.Fatalf("dims = %v %v", structured["screenshot_width"], structured["screenshot_height"])
	}
	if _, has := structured["screenshot_original_width"]; has {
		t.Fatalf("an uncapped capture must not carry original dims: %v", structured)
	}
}

// A cap of 1 still applies: the long edge lands on the cap floor.
func TestGetDesktopState_CapOfOneResizes(t *testing.T) {
	b := &toolBackend{}
	b.capture = Image{Pix: bgraFill(64, 32, 0), W: 64, H: 32}
	c := newCoreForTest(b)
	one := 1
	res, _, err := c.getDesktopState(context.Background(), nil, getDesktopStateIn{MaxImageDimension: &one})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	structured := resultStructured(t, res)
	if structured["screenshot_width"] != 1 || structured["screenshot_height"] != 1 {
		t.Fatalf("dims = %v %v, want 1x1", structured["screenshot_width"], structured["screenshot_height"])
	}
	if structured["screenshot_original_width"] != 64 || structured["screenshot_original_height"] != 32 {
		t.Fatalf("original dims = %v", structured)
	}
}

// A failed encode names the underlying cause, not just the prefix.
func TestGetDesktopState_EncodeErrorNamesCause(t *testing.T) {
	b := &toolBackend{}
	b.capture = Image{Pix: []byte{1, 2, 3}, W: 10, H: 10}
	c := newCoreForTest(b)
	res, _, _ := c.getDesktopState(context.Background(), nil, getDesktopStateIn{})
	if got := wantError(t, res); !strings.HasPrefix(got, "Desktop screenshot failed: bgra buffer is 3 bytes") {
		t.Fatalf("err = %q", got)
	}
}
