package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stop_app and launch_app. stop_app's kill mode ports
// platform-windows/src/tools/kill_app.rs verbatim (minus the protected-
// resource fingerprint, which is not ported); the close mode and the mode
// split are the user-approved extension — see the deviations table in doc.go.

const stopAppDescription = "Stop a process by pid. mode=close (default) is the user-clicks-X " +
	"path: WM_CLOSE to every top-level window, then up to 5s for exit. A save-changes or other " +
	"modal dialog keeps the process alive — the call reports that instead of forcing; escalate " +
	"with mode:kill, which force-terminates the process (taskkill /F /PID <pid> equivalent) — " +
	"unsaved state is lost. Use kill only when close left the process running or the app has no " +
	"window at all (UWP/WinUI3 apps can route WM_CLOSE into a suspended-but-resident state; " +
	"prefer the click-the-X path first)."

const stopAppSchema = `{"type":"object","required":["pid"],"properties":{
	"pid":{"type":"integer","description":"PID of the process to stop."},
	"mode":{"type":"string","enum":["close","kill"],"description":"close (default) delivers WM_CLOSE to every top-level window and waits up to 5s for exit; kill force-terminates the process — unsaved state is lost."}
},"additionalProperties":false}`

type stopAppIn struct {
	PID  uint32 `json:"pid"`
	Mode string `json:"mode,omitempty"`
}

// stopWaitBudget bounds the exit wait after WM_CLOSE: long enough for a
// well-behaved app to tear down, short enough that a modal on the desktop
// reads as a fast, honest refusal.
const stopWaitBudget = 5 * time.Second

func (c *core) stopApp(ctx context.Context, req *mcp.CallToolRequest, in stopAppIn) (*mcp.CallToolResult, any, error) {
	if in.PID == 0 {
		return errorResult(fmt.Errorf("stop_app: `pid` must be a positive integer")), nil, nil
	}
	switch in.Mode {
	case "", "close":
		return c.stopAppClose(in.PID), nil, nil
	case "kill":
		if err := c.backend.Kill(in.PID); err != nil {
			return errorResult(fmt.Errorf("stop_app: %w", err)), nil, nil
		}
		return textStructured(fmt.Sprintf("✅ Terminated pid %d.", in.PID), nil), nil, nil
	default:
		return errorResult(fmt.Errorf(`stop_app: "mode" must be "close" or "kill"`)), nil, nil
	}
}

// stopAppClose is the polite path: WM_CLOSE to every top-level window, then
// a bounded exit wait. No escalation — a process still alive at the budget
// (typically an unsaved-changes modal) is refused back to the caller, which
// decides whether mode:kill is justified.
func (c *core) stopAppClose(pid uint32) *mcp.CallToolResult {
	wins := c.pidWindows(pid)
	if len(wins) == 0 {
		return refuse(&Refusal{
			Code:    "no_windows",
			Message: fmt.Sprintf("stop_app: pid %d has no windows to close; use mode:kill", pid),
		})
	}
	delivered := 0
	for _, w := range wins {
		if err := c.backend.SendClose(w.Hwnd); err == nil {
			delivered++
		}
	}
	start := time.Now()
	exited := c.backend.WaitForProcessExit(pid, stopWaitBudget)
	elapsedMs := time.Since(start).Milliseconds()
	if !exited {
		return refuse(&Refusal{
			Code: "still_running",
			Message: fmt.Sprintf("stop_app: pid %d still running %s after WM_CLOSE "+
				"(possibly an unsaved-changes dialog on the desktop); use mode:kill to force",
				pid, stopWaitBudget),
		})
	}
	text := fmt.Sprintf("✅ Closed pid %d: %d/%d window(s) got WM_CLOSE, exited in %d ms.",
		pid, delivered, len(wins), elapsedMs)
	return textStructured(text, map[string]any{
		"ok":             true,
		"pid":            pid,
		"mode":           "close",
		"windows_closed": delivered,
		"elapsed_ms":     elapsedMs,
	})
}

const startAppDescription = "Launch an app by `name`, `path`, `aumid`, `bundle_id`, or " +
	"`launch_path` and get a verdict: the real window-owner pid plus the windows it created (or a " +
	"stated reason when none appeared within `resolve_timeout_ms`). The launch never steals " +
	"focus (`start_minimized` drops the windows to the taskbar); the previous foreground is " +
	"restored. Resolution order: launch_path > path > aumid > name (Start Menu / " +
	"shell:AppsFolder lookup) > bundle_id (an `{family}!{app}` value routes as an AUMID).\n\n" +
	"The returned `pid` is the WINDOW OWNER's pid, not necessarily the process the launch " +
	"spawned: on Windows the launched exe is often a stub that hands off (System32\\notepad.exe " +
	"activates the packaged, single-instance Notepad), so after the launch the tool resolves the " +
	"visible window back to its owner — the spawned pid when it acquired a window, else a new " +
	"same-app pid (pre-launch snapshot diff), else an already-running same-app instance " +
	"(single-instance handoff). A handoff is reported honestly as `pid_redirected:true` + " +
	"`original_pid` (the pid the launch spawned); `stop_app` and every window call take the " +
	"returned pid. `expect_window:true` skips the wait but still runs this resolution once — a " +
	"launch that owns no window at that instant fails honestly (ok:false + reason); it never " +
	"reports ok:true with empty windows."

const startAppSchema = `{"type":"object","properties":{
	"name":{"type":"string","description":"App display name; resolved through the Start Menu and shell:AppsFolder."},
	"path":{"type":"string","description":"Executable path to launch."},
	"aumid":{"type":"string","description":"Packaged app AUMID ({PackageFamilyName}!AppId) to activate."},
	"bundle_id":{"type":"string","description":"Bundle id; on Windows an {family}!{app} value routes as an AUMID, anything else falls back to the name lookup."},
	"launch_path":{"type":"string","description":"A launch path round-tripped from list_apps (may carry shortcut arguments)."},
	"additional_arguments":{"type":"array","items":{"type":"string"},"description":"Arguments appended to the launch."},
	"start_minimized":{"type":"boolean","description":"Start without activation, windows dropped to the taskbar. Default false."},
	"expect_window":{"type":"boolean","description":"Set true to skip the window wait — one immediate resolution pass still runs, so the verdict is honest either way: the real window-owner pid with its windows, or ok:false + reason (never ok:true with empty windows). Default false (polls up to resolve_timeout_ms)."},
	"resolve_timeout_ms":{"type":"integer","minimum":1,"description":"How long to poll for the app's windows before reporting the no-window verdict. Default 10000."}
},"additionalProperties":false}`

type startAppIn struct {
	Name             string   `json:"name"`
	Path             string   `json:"path"`
	Aumid            string   `json:"aumid"`
	BundleID         string   `json:"bundle_id"`
	LaunchPath       string   `json:"launch_path"`
	AdditionalArgs   []string `json:"additional_arguments"`
	StartMinimized   bool     `json:"start_minimized"`
	ExpectWindow     bool     `json:"expect_window"`
	ResolveTimeoutMs *uint64  `json:"resolve_timeout_ms"`
}

// defaultResolveBudget bounds the window-wait after a launch (10000 ms).
var defaultResolveBudget = 10000 * time.Millisecond

func (c *core) startApp(ctx context.Context, req *mcp.CallToolRequest, in startAppIn) (*mcp.CallToolResult, any, error) {
	b := c.backend
	// ── resolution ladder: launch_path > path > aumid > name > bundle_id ────
	aumidForUWP := ""
	shellTargetFromName := ""
	nameLookupMissed := false
	if in.LaunchPath == "" && in.Path == "" {
		switch {
		case in.Aumid != "":
			aumidForUWP = in.Aumid
		case in.BundleID != "" && IsAUMID(in.BundleID):
			aumidForUWP = in.BundleID
		case in.Name != "":
			target, kind, err := b.ResolveAppsFolderTarget(in.Name)
			switch {
			case err != nil:
				return errorResult(fmt.Errorf(
					"App name lookup for %q is temporarily unavailable: %v. No app was launched; retry after the shell recovers, or pass an explicit path or aumid.", in.Name, err)), nil, nil
			case kind == AppsFolderPackaged:
				aumidForUWP = target
			case kind == AppsFolderShell:
				shellTargetFromName = target
			default:
				nameLookupMissed = true
			}
		}
	}
	resolvedTarget := shellTargetFromName
	if resolvedTarget == "" {
		for _, v := range []string{in.LaunchPath, in.Path, in.Aumid, in.Name, in.BundleID} {
			if v != "" {
				resolvedTarget = v
				break
			}
		}
	}
	if resolvedTarget == "" && aumidForUWP == "" {
		return errorResult(fmt.Errorf(
			"Provide one of: bundle_id, name, aumid, path, or launch_path to identify the app to launch.")), nil, nil
	}
	display := aumidForUWP
	if display == "" {
		display = resolvedTarget
	}
	// Chromium anti-throttling flags for a hidden-launched browser renderer
	// (launch_app.rs inject_chromium_anti_throttling_flags).
	extra := in.AdditionalArgs
	if in.LaunchPath != "" || in.Path != "" || in.Name != "" {
		if IsChromiumBrowserTarget(resolvedTarget) {
			extra = InjectChromiumAntiThrottlingFlags(extra)
		}
	}

	// Foreground bookkeeping: an app-identifying desktop launch restores the
	// previous foreground after the spawn (the UWP path restores
	// synchronously inside the activation).
	prevFG := b.ForegroundWindow()
	// Pre-launch window snapshot (launch_app.rs pre_launch_pids, over
	// visible windows — see preLaunchWindowSnapshot): taken before the
	// spawn so the tier-2 diff can name the windows this launch created and
	// the tier-3 handoff diff can require a NEW HWND.
	preOwners, preHwnds := preLaunchWindowSnapshot(b)

	// ── launch ──────────────────────────────────────────────────────────────
	spec := LaunchSpec{Minimized: in.StartMinimized}
	if aumidForUWP != "" {
		spec.Aumid = aumidForUWP
		spec.Args = strings.Join(extra, " ")
	} else {
		file, argsTail := resolvedTarget, strings.Join(extra, " ")
		if in.LaunchPath != "" {
			file, argsTail = SplitLaunchableTarget(resolvedTarget)
			if argsTail == "" {
				argsTail = strings.Join(extra, " ")
			} else if tail := strings.Join(extra, " "); tail != "" {
				argsTail = argsTail + " " + tail
			}
		}
		if file == "" {
			return errorResult(fmt.Errorf("Failed to launch: no launchable target.")), nil, nil
		}
		spec.File, spec.Args = file, argsTail
	}
	pid, err := b.Launch(spec)
	if err != nil {
		if nameLookupMissed {
			return errorResult(fmt.Errorf(
				"App %q was not found in shell:AppsFolder or by Windows PATH/association lookup: %v",
				in.Name, err)), nil, nil
		}
		if aumidForUWP != "" {
			return errorResult(fmt.Errorf("Failed to activate packaged app %q: %v", aumidForUWP, err)), nil, nil
		}
		return errorResult(fmt.Errorf("Failed to launch: %v", err)), nil, nil
	}
	if aumidForUWP == "" && ShouldRestoreForegroundAfterLaunch(LaunchTargetShape{
		HasAumid: in.Aumid != "", HasBundleID: in.BundleID != "", HasName: in.Name != "",
		HasPath: in.Path != "", HasLaunchPath: in.LaunchPath != "",
	}) {
		b.RestoreForeground(prevFG, pid)
	}
	launchPID := pid
	needles := LaunchIdentityNeedles(resolvedTarget, aumidForUWP)

	// ── real-pid resolution (the verdict) ───────────────────────────────────
	// Tier ladder over the settle budget (upstream's retry counts at a
	// 200 ms cadence; the ladder repeats until a window shows or the budget
	// is spent). expect_window:true sets the budget to zero: one immediate
	// pass, every retry loop below degrading to its first attempt.
	//
	//   Tier 1  the launched pid itself acquires a visible window (the
	//           common path; UWP activations resolve to the AFH host frame).
	//   Tier 2  pre-launch snapshot diff: a post-launch visible window whose
	//           owner pid is new and whose process name or title matches the
	//           launch identity — the Win11 stub handoff (System32
	//           \notepad.exe → packaged Notepad).
	//   Tier 2b upstream's #1615 launcher-stub fallback: the launched pid's
	//           descendants, name-independent (swriter.exe → soffice.bin).
	//   Tier 3  single-instance handoff: an already-running same-app
	//           instance's visible window (Win11 packaged Notepad hands the
	//           window to the existing process on re-activation).
	//
	// Every pid swap away from the launched pid shows up in the verdict as
	// pid_redirected + original_pid; the returned pid is always the window
	// owner stop_app and the window calls must target.
	// defaultResolveBudget is a package var so the budget test can shrink
	// it (the real default costs the full windowless-launch wait per run).
	budget := defaultResolveBudget
	if in.ResolveTimeoutMs != nil && *in.ResolveTimeoutMs > 0 {
		budget = time.Duration(*in.ResolveTimeoutMs) * time.Millisecond
	}
	if in.ExpectWindow {
		budget = 0
	}
	start := time.Now()
	deadline := start.Add(budget)
	// pause waits one poll interval — never past the deadline — and reports
	// whether budget is left.
	pause := func() bool {
		if remaining := time.Until(deadline); remaining > 0 {
			time.Sleep(min(launchPollInterval, remaining))
		}
		return time.Now().Before(deadline)
	}
	var windows []Window
	resolvePass := func() {
		// UWP host windows first (10×200ms upstream): the packaged app's
		// driveable HWND belongs to ApplicationFrameHost, so
		// list_windows(app pid) would stay empty.
		if aumidForUWP != "" {
			for i := 0; i < 10 && len(windows) == 0; i++ {
				if w, ok := b.ResolveUWPHostWindow(pid); ok {
					windows = []Window{w}
					// Report the host frame's pid: that's the pid that owns the
					// driveable HWND, so get_window_state(pid, window_id)
					// validates and list_windows(pid) lists it.
					pid = w.PID
					break
				}
				if !pause() {
					break
				}
			}
		}
		// Tier 1: the launched pid's own window. Win32 window registration
		// can lag the launch: retry 5×200ms.
		for i := 0; i < 5 && len(windows) == 0; i++ {
			if wins := c.pidWindows(pid); len(wins) > 0 {
				windows = wins
				break
			}
			if !pause() {
				break
			}
		}
		if len(windows) > 0 {
			return
		}
		// Tiers 2 and 3 share one full listing; the process names feed the
		// identity match (an error degrades to title-only matching).
		rows := c.allWindows()
		var names map[uint32]string
		if len(rows) > 0 {
			names = c.procNames()
		}
		// Tier 2: pre-launch snapshot diff — a window whose owner pid is new
		// vs the snapshot and whose identity matches. First match in z-order.
		if w, ok := newWindowMatch(rows, names, preOwners, needles); ok {
			pid = w.PID
			windows = c.pidWindows(pid)
			if len(windows) == 0 {
				windows = []Window{w}
			}
			return
		}
		// Tier 2b: launcher-stub fallback — a wrapper that re-execs and exits
		// never owns a window; scan the launched pid's descendant processes
		// (3×200ms per candidate upstream, one rescan pass per ladder round).
		for _, cand := range b.RelatedProcesses(pid) {
			if cand == pid {
				continue
			}
			for i := 0; i < 3 && len(windows) == 0; i++ {
				if wins := c.pidWindows(cand); len(wins) > 0 {
					windows, pid = wins, cand
					break
				}
				if !pause() {
					break
				}
			}
			if len(windows) > 0 {
				break
			}
		}
		if len(windows) > 0 {
			return
		}
		// Tier 3: single-instance handoff — a window this launch created
		// (a NEW HWND) under an already-running same-app instance (its
		// owner sat in the pre-launch snapshot). First match in z-order;
		// the verdict reports exactly the handoff window, not the pid's
		// pre-existing siblings.
		if w, ok := existingWindowMatch(rows, names, preOwners, preHwnds, needles, launchPID); ok {
			pid = w.PID
			windows = []Window{w}
		}
	}
	resolvePass()
	for len(windows) == 0 && time.Now().Before(deadline) {
		resolvePass()
	}
	resolvedMs := time.Since(start).Milliseconds()
	if len(windows) == 0 {
		// start_minimized post-pass had nothing to minimize; report honestly.
		reason := fmt.Sprintf("no window within %d ms — the process died young "+
			"or is stuck without a window (launcher stubs: list_windows(pid) later)", budget.Milliseconds())
		if in.ExpectWindow {
			reason = fmt.Sprintf("no window at launch time (expect_window skips the wait) — "+
				"the process died young, was windowless at the launch instant, or is a launcher "+
				"stub (list_windows(pid %d) later)", pid)
		}
		return c.launchVerdictMiss(display, aumidForUWP, pid, reason, resolvedMs), nil, nil
	}
	// start_minimized post-pass: drop every resolved window to the taskbar
	// (UWP activations and apps that ignore the nShow hint come up restored).
	if in.StartMinimized {
		for _, w := range windows {
			_ = b.ShowWindow(w.Hwnd, SW_SHOWMINNOACTIVE)
		}
	}
	return c.launchVerdict(display, aumidForUWP, pid, windows, resolvedMs, pid != launchPID, launchPID), nil, nil
}

// launchPollInterval is the window-resolution cadence (launch_app.rs 200ms).
const launchPollInterval = 200 * time.Millisecond

// pidWindows lists `pid`'s windows (a zero pid lists nothing).
func (c *core) pidWindows(pid uint32) []Window {
	if pid == 0 {
		return nil
	}
	wins, err := c.backend.ListWindows(&pid)
	if err != nil {
		return nil
	}
	return wins
}

// allWindows lists every visible top-level window: the tier-2/3 scan rows.
func (c *core) allWindows() []Window {
	rows, err := c.backend.ListWindows(nil)
	if err != nil {
		return nil
	}
	return rows
}

// procNames maps pid → process name for the tier identity match.
func (c *core) procNames() map[uint32]string {
	out := make(map[uint32]string)
	procs, err := c.backend.ListProcesses()
	if err != nil {
		return out
	}
	for _, p := range procs {
		out[p.PID] = p.Name
	}
	return out
}

// launchWindowRow is one row of launch_app's structured `windows` (the
// list_windows row shape).
func launchWindowRow(total, position int, w Window, appName string) map[string]any {
	return map[string]any{
		"window_id":    w.Hwnd,
		"pid":          w.PID,
		"app_name":     appName,
		"title":        w.Title,
		"bounds":       map[string]any{"x": w.X, "y": w.Y, "width": w.W, "height": w.H},
		"layer":        0,
		"z_index":      ZIndexFromFrontToBack(total, position),
		"is_on_screen": w.OnScreen,
		"minimized":    w.Minimized,
	}
}

func (c *core) launchVerdict(display, aumid string, pid uint32, windows []Window, resolvedMs int64, redirected bool, originalPID uint32) *mcp.CallToolResult {
	// The verdict rows carry app_name like list_windows rows: one process
	// list resolves the names (best-effort — an empty name on failure).
	pidToName := c.procNames()
	rows := make([]map[string]any, len(windows))
	text := fmt.Sprintf("✅ Launched %s (pid %d) in background.", display, pid)
	if redirected {
		text += fmt.Sprintf("\n↪ pid redirected: launch pid %d handed the window to pid %d (pid_redirected).", originalPID, pid)
	}
	if len(windows) > 0 {
		text += "\n\nWindows:"
		for i, w := range windows {
			rows[i] = launchWindowRow(len(windows), i, w, pidToName[w.PID])
			title := w.Title
			if title == "" {
				title = "(no title)"
			} else {
				title = "\"" + title + "\""
			}
			text += fmt.Sprintf("\n- %s [window_id: %d]", title, w.Hwnd)
		}
		text += fmt.Sprintf("\n→ Call get_window_state(pid: %d, window_id) to inspect.", pid)
	}
	var bundle any
	if aumid != "" {
		bundle = aumid
	}
	structured := map[string]any{
		"ok":             true,
		"pid":            pid,
		"pid_redirected": redirected,
		"bundle_id":      bundle,
		"name":           display,
		"running":        true,
		"active":         false, // SW_SHOWNOACTIVATE — the background-launch invariant
		"windows":        rows,
		"resolved_ms":    resolvedMs,
	}
	if redirected {
		structured["original_pid"] = originalPID
	}
	return textStructured(text, structured)
}

func (c *core) launchVerdictMiss(display, aumid string, pid uint32, reason string, resolvedMs int64) *mcp.CallToolResult {
	text := "⚠️ Launched " + display + fmt.Sprintf(" (pid %d) but no window appeared", pid) +
		" " + strings.TrimPrefix(reason, "no window ")
	var bundle any
	if aumid != "" {
		bundle = aumid
	}
	structured := map[string]any{
		"ok":          false,
		"pid":         pid,
		"bundle_id":   bundle,
		"name":        display,
		"running":     true,
		"active":      false,
		"windows":     []map[string]any{},
		"reason":      reason,
		"resolved_ms": resolvedMs,
	}
	return textStructured(text, structured)
}
