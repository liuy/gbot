package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Discovery tools, ported from platform-windows/src/tools/{list_apps,
// list_windows,get_desktop_state}.rs.

// ── list_apps ────────────────────────────────────────────────────────────────

const listAppsDescription = "List Windows apps — both currently running and installed-but-not-running — " +
	"with per-app state flags:\n\n" +
	"- running: is a process for this app live? (pid is 0 when false)\n" +
	"- active: is it the system-frontmost app? (implies running)\n" +
	"- kind: `\"desktop\"` for `.exe`-backed apps (resolved from Start-Menu shortcuts) or " +
	"`\"uwp\"` for packaged store apps.\n" +
	"- launch_path: what `launch_app` would consume.\n" +
	"    * desktop: full `.exe` commandline (path + any arguments preserved from the source " +
	"`.lnk`; the exe is quoted when it contains whitespace).\n" +
	"    * uwp: `shell:appsFolder\\{PackageFamilyName}!{AppId}` where `{AppId}` falls back to " +
	"`App` when the package manifest does not expose a specific Application.Id.\n" +
	"- last_used: RFC3339 mtime of the launcher (`.lnk` for desktop, package install location " +
	"for UWP), when readable.\n\n" +
	"Running apps are derived from visible top-level windows + the foreground pid. Installed " +
	"apps are merged from Start-Menu `.lnk` enumeration and the shell AppsFolder — running " +
	"processes whose executable matches a Start-Menu target, and running packaged apps whose " +
	"package identity matches a `uwp` entry, are folded into a single entry with `running: true`.\n\n" +
	"Use this for \"is X installed?\" as well as \"is X running?\". For per-window state — " +
	"on-screen, minimized, window titles — call list_windows instead. For just opening an app " +
	"— running or not — call launch_app({path: ...}) directly; list_apps is not a prerequisite."

const listAppsSchema = `{"type":"object","properties":{},"additionalProperties":false}`

type listAppsIn struct{}

// appRow is one row of the merged list_apps output (upstream builds the same
// shape as JSON).
type appRow struct {
	PID        uint32 `json:"pid"`
	BundleID   string `json:"bundle_id,omitempty"`
	Name       string `json:"name"`
	Running    bool   `json:"running"`
	Active     bool   `json:"active"`
	Kind       string `json:"kind"`
	LaunchPath string `json:"launch_path,omitempty"`
	LastUsed   string `json:"last_used,omitempty"`
}

func (c *core) listApps(ctx context.Context, req *mcp.CallToolRequest, _ listAppsIn) (*mcp.CallToolResult, any, error) {
	b := c.backend
	wins, err := b.ListWindows(nil)
	if err != nil {
		return fail(err), nil, nil
	}
	var runningPIDs []uint32
	seen := map[uint32]bool{}
	for i := range wins {
		if !seen[wins[i].PID] {
			seen[wins[i].PID] = true
			runningPIDs = append(runningPIDs, wins[i].PID)
		}
	}
	fgPID, _ := b.WindowOwnerPID(b.ForegroundWindow())
	procs, err := b.ListProcesses()
	if err != nil {
		return fail(err), nil, nil
	}
	pidToName := map[uint32]string{}
	for _, p := range procs {
		pidToName[p.PID] = p.Name
	}
	installed, err := b.ListInstalledApps()
	if err != nil {
		return fail(err), nil, nil
	}
	// Lowercase-exe-basename → installed-app indices. Running processes are
	// matched by basename rather than full path: the process table's
	// executable name is `notepad.exe` while the Start-Menu shortcut target is
	// `C:\Windows\System32\notepad.exe`. Multiple shortcuts often target the
	// same basename, so bucket and let disambiguateInstalledMatch pick.
	byExe := map[string][]int{}
	for i := range installed {
		if installed[i].Kind == "desktop" {
			basename := ExeBasenameOf(installed[i].LaunchPath)
			// ExeBasenameOf lowercases; strip a trailing ".exe"? No — upstream
			// keeps the full basename including the extension on both sides.
			if basename != "" {
				byExe[basename] = append(byExe[basename], i)
			}
		}
	}
	consumed := map[int]bool{}
	var apps []appRow
	for _, pid := range runningPIDs {
		name := pidToName[pid]
		if name == "" {
			name = "<unknown>"
		}
		// A packaged process (Store / MSIX app) never matches a Start-Menu
		// `.lnk` by basename, so it would otherwise surface with no identity
		// and no bundle_id grant could ever match it.
		package_ := b.PackageIdentity(pid)
		idx := packagedInstalledMatch(&package_, installed)
		if idx < 0 {
			idx = disambiguateInstalledMatch(byExe[strings.ToLower(name)], installed)
		}
		row := appRow{PID: pid, Name: name, Running: true, Active: pid == fgPID, Kind: "desktop"}
		if idx >= 0 {
			consumed[idx] = true
			row.Name = installed[idx].Name
			row.BundleID = installed[idx].BundleID
			row.LaunchPath = installed[idx].LaunchPath
			row.Kind = installed[idx].Kind
			row.LastUsed = installed[idx].LastUsed
		}
		apps = append(apps, row)
	}
	for i := range installed {
		if consumed[i] {
			continue
		}
		apps = append(apps, appRow{
			PID: 0, BundleID: installed[i].BundleID, Name: installed[i].Name,
			Running: false, Active: false, Kind: installed[i].Kind,
			LaunchPath: installed[i].LaunchPath, LastUsed: installed[i].LastUsed,
		})
	}

	runningCount := 0
	for i := range apps {
		if apps[i].Running {
			runningCount++
		}
	}
	installedOnly := len(apps) - runningCount
	var lines []string
	lines = append(lines, fmt.Sprintf("✅ Found %d app(s): %d running, %d installed-not-running.", len(apps), runningCount, installedOnly))
	for i := range apps {
		if apps[i].Running {
			lines = append(lines, fmt.Sprintf("- %s (pid %d)", apps[i].Name, apps[i].PID))
		}
	}
	// `apps` is the unified shape; `processes` retained for any pre-existing
	// callers that consumed the old running-only shape.
	processes := make([]processRow, 0, runningCount)
	for i := range apps {
		if apps[i].Running {
			processes = append(processes, processRow{PID: apps[i].PID, Name: apps[i].Name})
		}
	}
	structured := map[string]any{
		"apps":      apps,
		"processes": processes,
	}
	return textStructured(strings.Join(lines, "\n"), structured), nil, nil
}

// disambiguateInstalledMatch picks which of several Start-Menu-derived
// installed apps best matches a running pid whose exe basename collided
// (list_apps.rs): the most recently modified launcher (RFC3339 last_used
// sorts lexicographically as chronologically), first candidate otherwise.
func disambiguateInstalledMatch(candidates []int, installed []InstalledApp) int {
	if len(candidates) == 0 {
		return -1
	}
	if len(candidates) == 1 {
		return candidates[0]
	}
	best := candidates[0]
	for _, c := range candidates[1:] {
		if installed[c].LastUsed > installed[best].LastUsed {
			best = c
		}
	}
	return best
}

// packagedInstalledMatch picks the installed UWP entry for a running packaged
// process from the identity Windows attests for it (list_apps.rs
// packaged_installed_match): the entry whose launch_path is exactly
// `shell:appsFolder\{AUMID}`, or — when the process has no AUMID — the only
// entry of its package family. Returns -1 when nothing matches.
func packagedInstalledMatch(p *PackageIdentity, installed []InstalledApp) int {
	var uwp []int
	for i := range installed {
		if installed[i].Kind == "uwp" {
			uwp = append(uwp, i)
		}
	}
	if p.Aumid != "" {
		launchPath := `shell:appsFolder\` + p.Aumid
		for _, i := range uwp {
			if strings.EqualFold(installed[i].LaunchPath, launchPath) {
				return i
			}
		}
		return -1
	}
	if p.FamilyName == "" {
		return -1
	}
	var match int
	count := 0
	for _, i := range uwp {
		if strings.EqualFold(installed[i].BundleID, p.FamilyName) {
			match = i
			count++
		}
	}
	if count == 1 {
		return match
	}
	return -1
}

// ── list_windows ─────────────────────────────────────────────────────────────

const listWindowsDescription = "List every top-level window currently known to the window manager. " +
	"Each record self-contains its owning app identity so the caller never has to join back " +
	"against list_apps.\n\n" +
	"Use this — not list_apps — for any window-level reasoning: \"does this app have a visible " +
	"window right now?\", \"which of this pid's windows is the main one?\".\n\n" +
	"Per-record fields: window_id (HWND), pid + app_name, title, bounds {x, y, width, height}, " +
	"layer (always 0), z_index (integer; higher values are closer to the front), is_on_screen, " +
	"minimized. To select a frontmost candidate, take the maximum integer z_index. The " +
	"macOS-specific on_current_space / space_ids fields are omitted on Windows; " +
	"current_space_id is null.\n\n" +
	"Inputs: pid (optional pid filter), app (app-name filter), on_screen_only (bool, default " +
	"false). Filter with app or pid: an unfiltered call lists every window. The driver's own " +
	"windows are omitted."

const listWindowsSchema = `{"type":"object","properties":{
	"pid":{"type":"integer","description":"Optional pid filter. When set, only this pid's windows are returned."},
	"app":{"type":"string","description":"Only windows of apps with a name that contains this text (case-insensitive), or whose bundle id equals it. Prefer this or ` + "`pid`" + ` over an unfiltered call, which returns every window on the host."},
	"on_screen_only":{"type":"boolean","description":"When true, drop windows that aren't currently on-screen. Default false."},
	"expect":{"type":"string","description":"Case-insensitive substring the window list must contain before the call answers (| separates alternatives). The tool re-lists up to its internal budget and reports expect_matched + expect_waited_ms; an expired expectation still returns the last list with a warning."}
},"additionalProperties":false}`

type listWindowsIn struct {
	PID          *uint32 `json:"pid"`
	App          *string `json:"app"`
	OnScreenOnly bool    `json:"on_screen_only"`
	Expect       string  `json:"expect"`
}

// windowRow is one list_windows record.
type windowRow struct {
	WindowID   uint64 `json:"window_id"`
	PID        uint32 `json:"pid"`
	AppName    string `json:"app_name"`
	Title      string `json:"title"`
	Bounds     bounds `json:"bounds"`
	Layer      int    `json:"layer"`
	ZIndex     int    `json:"z_index"`
	IsOnScreen bool   `json:"is_on_screen"`
	Minimized  bool   `json:"minimized"`
}

type bounds struct {
	X      int32 `json:"x"`
	Y      int32 `json:"y"`
	Width  int32 `json:"width"`
	Height int32 `json:"height"`
}

// legacyWindow is the flat pre-existing record shape under _legacy_windows.
type legacyWindow struct {
	WindowID   uint64 `json:"window_id"`
	PID        uint32 `json:"pid"`
	Title      string `json:"title"`
	X          int32  `json:"x"`
	Y          int32  `json:"y"`
	W          int32  `json:"width"`
	H          int32  `json:"height"`
	IsOnScreen bool   `json:"is_on_screen"`
	Minimized  bool   `json:"minimized"`
}

// processRow is one row of the running-only `processes` alias.
type processRow struct {
	PID  uint32 `json:"pid"`
	Name string `json:"name"`
}

func (c *core) listWindows(ctx context.Context, req *mcp.CallToolRequest, in listWindowsIn) (*mcp.CallToolResult, any, error) {
	b := c.backend
	// observe lists + filters one pass; with expect set it re-runs inside
	// waitExpect and the last pass's rows are the response's.
	pidToName := map[uint32]string{}
	observe := func() ([]Window, error) {
		procs, err := b.ListProcesses()
		if err != nil {
			return nil, err
		}
		pidToName = map[uint32]string{}
		for _, p := range procs {
			pidToName[p.PID] = p.Name
		}
		windows, err := b.ListWindows(in.PID)
		if err != nil {
			return nil, err
		}
		if in.OnScreenOnly {
			kept := windows[:0]
			for _, w := range windows {
				if w.OnScreen {
					kept = append(kept, w)
				}
			}
			windows = kept
		}
		if in.App != nil {
			filtered := make([]Window, 0, len(windows))
			for _, w := range windows {
				if AppFilterMatches(*in.App, []string{pidToName[w.PID]}, "") {
					filtered = append(filtered, w)
				}
			}
			windows = filtered
		}
		return windows, nil
	}
	var windows []Window
	var expectMatched bool
	var expectWaited time.Duration
	if in.Expect != "" {
		var walkErr error
		expectMatched, expectWaited = waitExpect(ctx, in.Expect, func() string {
			rows, err := observe()
			if err != nil {
				walkErr = err
				return ""
			}
			walkErr = nil
			windows = rows
			var lines []string
			for _, w := range rows {
				lines = append(lines, pidToName[w.PID]+" "+w.Title)
			}
			return strings.Join(lines, "\n")
		})
		if walkErr != nil {
			return fail(walkErr), nil, nil
		}
	} else {
		var err error
		windows, err = observe()
		if err != nil {
			return fail(err), nil, nil
		}
	}

	// Swift surfaces a warning when a pid filter matches nothing.
	var missingPIDWarning string
	if in.PID != nil && len(windows) == 0 {
		fgPID, _ := b.WindowOwnerPID(b.ForegroundWindow())
		fgName, ok := pidToName[fgPID]
		if !ok {
			fgName = "?"
		}
		missingPIDWarning = fmt.Sprintf(
			"⚠️ No windows found for pid %d. The pid may be wrong or the app may not have "+
				"created a window yet. The current frontmost app appears to be %q (pid %d).",
			*in.PID, fgName, fgPID)
	}

	// list_windows returns EnumWindows' top-to-bottom z-order first, then the
	// immersive shell windows EnumWindows skips, which have no canonical Win32
	// ordering and land at the bottom. Swift convention: higher z_index =
	// closer to front, so invert the index.
	n := len(windows)
	records := make([]windowRow, 0, n)
	for i, w := range windows {
		records = append(records, windowRow{
			WindowID:   w.Hwnd,
			PID:        w.PID,
			AppName:    pidToName[w.PID],
			Title:      w.Title,
			Bounds:     bounds{X: w.X, Y: w.Y, Width: w.W, Height: w.H},
			Layer:      0,
			ZIndex:     ZIndexFromFrontToBack(n, i),
			IsOnScreen: w.OnScreen,
			Minimized:  w.Minimized,
		})
	}

	pidCount := map[uint32]bool{}
	onScreen := 0
	for i := range records {
		pidCount[records[i].PID] = true
		if records[i].IsOnScreen {
			onScreen++
		}
	}
	// Swift text format 1:1 — append the SPI-unavailable note since Windows
	// has no equivalent of macOS Spaces.
	header := fmt.Sprintf("✅ Found %d window(s) across %d app(s); %d on-screen. "+
		"(SkyLight Space SPIs unavailable — on_current_space / space_ids omitted.)",
		len(records), len(pidCount), onScreen)
	lines := []string{header}
	if missingPIDWarning != "" {
		lines = append(lines, missingPIDWarning)
	}
	for i := range records {
		r := &records[i]
		titleDisp := `"(no title)"`
		if r.Title != "" {
			titleDisp = `"` + r.Title + `"`
		}
		tag := ""
		if !r.IsOnScreen {
			tag = " [off-screen]"
		}
		lines = append(lines, fmt.Sprintf("- %s (pid %d) %s [window_id: %d]%s",
			r.AppName, r.PID, titleDisp, r.WindowID, tag))
	}

	// Legacy alias: keep the old flat fields under each record for any
	// pre-existing callers, but they read from the same source.
	legacy := make([]legacyWindow, 0, n)
	for _, w := range windows {
		legacy = append(legacy, legacyWindow{
			WindowID: w.Hwnd, PID: w.PID, Title: w.Title,
			X: w.X, Y: w.Y, W: w.W, H: w.H,
			IsOnScreen: w.OnScreen, Minimized: w.Minimized,
		})
	}
	structured := map[string]any{
		"windows":          records,
		"current_space_id": nil, // Windows has no Spaces
		"_legacy_windows":  legacy,
	}
	if in.Expect != "" {
		structured["expect_matched"] = expectMatched
		structured["expect_waited_ms"] = expectWaited.Milliseconds()
		if !expectMatched {
			reason := fmt.Sprintf("no match for %q within %s", in.Expect, expectWaited.Round(time.Millisecond))
			structured["expect_reason"] = reason
			lines = append(lines, "⚠️ expect not matched: "+reason)
		}
	}
	return textStructured(strings.Join(lines, "\n"), structured), nil, nil
}

// ── get_desktop_state ────────────────────────────────────────────────────────

const getDesktopStateDescription = "Capture the full display in true screen pixels, full size unless " +
	"`max_image_dimension` caps it. Use its PNG as the coordinate source for actions whose " +
	"target is {kind:\"desktop\",display_id:\"primary\"}. Returns the true screen size. " +
	"Vision-only: no UIA tree walk."

const getDesktopStateSchema = `{"type":"object","properties":{
	"max_image_dimension":{"type":"integer","minimum":0,"description":"Optional cap on the returned screenshot's long edge, in pixels (aspect ratio preserved). 0 returns native resolution."}
},"additionalProperties":false}`

type getDesktopStateIn struct {
	MaxImageDimension *int `json:"max_image_dimension"`
}

func (c *core) getDesktopState(ctx context.Context, req *mcp.CallToolRequest, in getDesktopStateIn) (*mcp.CallToolResult, any, error) {
	b := c.backend
	metrics := b.Metrics()
	img, err := b.CaptureScreen()
	if err != nil {
		return errorResult(fmt.Errorf("Desktop screenshot failed: %w", err)), nil, nil
	}
	raw, encErr := EncodeBGRAToPNG(img.Pix, img.W, img.H)
	if encErr != nil {
		return errorResult(fmt.Errorf("Desktop screenshot failed: %w", encErr)), nil, nil
	}
	pngBytes := raw
	w, h := img.W, img.H
	fullW, fullH := w, h
	cap := 0
	if in.MaxImageDimension != nil {
		cap = *in.MaxImageDimension
	}
	if cap > 0 && max(w, h) > cap {
		resized, rerr := ResizePNGIfNeeded(pngBytes, cap)
		if rerr != nil {
			return errorResult(fmt.Errorf("Desktop screenshot failed: %w", rerr)), nil, nil
		}
		pngBytes = resized
		w, h, _ = PNGDimensions(pngBytes)
	}
	scaleFactor := img.ScaleFactor
	if scaleFactor == 0 {
		scaleFactor = 1.0
	}
	summary := fmt.Sprintf("desktop screenshot %dx%d px (screen %dx%d px)", w, h, metrics.ScreenW, metrics.ScreenH)
	structured := map[string]any{
		"platform":             "windows",
		"display":              "primary",
		"screenshot_width":     w,
		"screenshot_height":    h,
		"screen_width":         metrics.ScreenW,
		"screen_height":        metrics.ScreenH,
		"scale_factor":         scaleFactor,
		"screenshot_mime_type": "image/png",
	}
	if fullW != w || fullH != h {
		structured["screenshot_original_width"] = fullW
		structured["screenshot_original_height"] = fullH
	}
	return textStructured(summary, structured, imageContent(pngBytes, "image/png")), nil, nil
}
