package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// tools_launch_mutants_test.go pins start_app's resolution ladder, launch
// spec mapping, poll-loop iteration counts, tier-match state machine and the
// verdict/miss payload shapes over the same fixtures as
// tools_actions_test.go. The spy/lagging/revealing backends below exist so a
// single-resolution-pass mutation is observable without real-time waits: the
// pass structure (which backend call happens in which order) is the
// behavior, not the wall clock.

// launchSpyBackend counts the per-pid enumerations and UWP host probes the
// ladder makes, so "polled once" vs "polled N times" is assertable under
// expect_window's zero budget (every retry loop degrades to its first
// attempt, so a loop that fails to break shows up as N calls).
type launchSpyBackend struct {
	*actionBackend
	uwpCalls int
	pidCalls map[uint32]int
}

func newLaunchSpyBackend() *launchSpyBackend {
	b := &launchSpyBackend{actionBackend: actionBackendForTest(), pidCalls: map[uint32]int{}}
	return b
}

func (b *launchSpyBackend) ListWindows(pid *uint32) ([]Window, error) {
	if pid != nil {
		b.pidCalls[*pid]++
	}
	return b.toolBackend.ListWindows(pid)
}

func (b *launchSpyBackend) ResolveUWPHostWindow(appPID uint32) (Window, bool) {
	b.uwpCalls++
	return b.actionBackend.ResolveUWPHostWindow(appPID)
}

// launchResolveErrBackend fails the shell:AppsFolder lookup (the transient
// shell-sickness path the name branch must refuse on).
type launchResolveErrBackend struct {
	*actionBackend
	resolveErr error
}

func (b *launchResolveErrBackend) ResolveAppsFolderTarget(string) (string, AppsFolderKind, error) {
	return "", AppsFolderMiss, b.resolveErr
}

// launchLagPidBackend drops every per-pid enumeration while the full listing
// still answers (a shell where EnumWindows-by-pid lags the global walk): the
// tier-2 owner resolves by diff but its own listing is empty, so the
// single-window fallback row is the only verdict payload.
type launchLagPidBackend struct {
	*actionBackend
}

func (b *launchLagPidBackend) ListWindows(pid *uint32) ([]Window, error) {
	if pid != nil {
		return nil, nil
	}
	return b.toolBackend.ListWindows(nil)
}

// launchLateRevealBackend materializes pending windows only at the Nth full
// enumeration: the pre-launch snapshot and the first resolve pass see the
// pre-launch desktop, a later pass sees the spawn.
type launchLateRevealBackend struct {
	*actionBackend
	pending  []Window
	revealAt int
	nilCalls int
}

func (b *launchLateRevealBackend) ListWindows(pid *uint32) ([]Window, error) {
	if pid == nil {
		b.nilCalls++
		if b.nilCalls == b.revealAt && !b.revealed() {
			b.windows = append(b.windows, b.pending...)
		}
	}
	return b.toolBackend.ListWindows(pid)
}

func (b *launchLateRevealBackend) revealed() bool {
	for _, w := range b.pending {
		for _, have := range b.windows {
			if have.Hwnd == w.Hwnd {
				return true
			}
		}
	}
	return false
}

// shrinkResolveBudget pins assertions against the miss reason while keeping
// the real wait at 50 ms (the production default would cost 10 s per row).
func shrinkResolveBudget(t *testing.T) {
	t.Helper()
	prev := defaultResolveBudget
	defaultResolveBudget = 50 * time.Millisecond
	t.Cleanup(func() { defaultResolveBudget = prev })
}

// ── stop_app close verdict ───────────────────────────────────────────────────

// The close verdict carries the measured exit wait: the structured payload
// must include elapsed_ms (a non-negative millisecond count), not just the
// text line.
func TestStopApp_CloseVerdictElapsed(t *testing.T) {
	b := &toolBackend{exitNow: true}
	b.windows = []Window{{Hwnd: 0x11, PID: 7}}
	c := newCoreForTest(b)
	res, _, _ := c.stopApp(context.Background(), nil, stopAppIn{PID: 7})
	if res.IsError {
		t.Fatalf("close refused: %s", resultText(res))
	}
	structured := resultStructured(t, res)
	elapsed, ok := structured["elapsed_ms"].(int64)
	if !ok || elapsed < 0 {
		t.Fatalf("elapsed_ms = %v (%T), want a non-negative int64", structured["elapsed_ms"], structured["elapsed_ms"])
	}
	if structured["windows_closed"] != 1 {
		t.Fatalf("windows_closed = %v", structured["windows_closed"])
	}
}

// ── the resolution ladder ────────────────────────────────────────────────────

// startApp resolves exactly one target: path/launch_path outrank the name
// lookup (the name branch must not even run), a non-AUMID bundle_id must not
// hijack the ladder, a shell hit names the launch file, and each refusal
// carries its own wording.
func TestStartApp_ResolutionLadderPins(t *testing.T) {
	t.Run("path outranks the name lookup", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchErr = errors.New("boom")
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\x\app.exe`, Name: "ghost"})
		if got := wantError(t, res); got != "Failed to launch: boom" {
			t.Fatalf("text = %q", got)
		}
	})
	t.Run("launch_path outranks the name lookup", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchErr = errors.New("boom")
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{LaunchPath: `"C:\p\app.exe" --flag`, Name: "ghost"})
		if got := wantError(t, res); got != "Failed to launch: boom" {
			t.Fatalf("text = %q", got)
		}
	})
	t.Run("non-aumid bundle_id does not hijack the ladder", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 7
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{BundleID: "com.example.app", Name: "notepad", ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		if b.launchSpec.File != "notepad" || b.launchSpec.Aumid != "" {
			t.Fatalf("spec = %+v, want the name route (File notepad, no AUMID)", b.launchSpec)
		}
	})
	t.Run("shell hit launches the resolved target", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 7
		b.appsFolderTK = `C:\Windows\System32\notepad.exe`
		b.appsFolderKD = AppsFolderShell
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Name: "notepad", ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		if b.launchSpec.File != `C:\Windows\System32\notepad.exe` || b.launchSpec.Aumid != "" {
			t.Fatalf("spec = %+v, want the shell target as the launch file", b.launchSpec)
		}
	})
	t.Run("sick shell lookup refuses without launching", func(t *testing.T) {
		b := &launchResolveErrBackend{actionBackend: actionBackendForTest(), resolveErr: errors.New("appsfolder boom")}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Name: "notepad", ResolveTimeoutMs: uptr(100)})
		want := "App name lookup for \"notepad\" is temporarily unavailable: appsfolder boom. " +
			"No app was launched; retry after the shell recovers, or pass an explicit path or aumid."
		if got := wantError(t, res); got != want {
			t.Fatalf("text = %q, want %q", got, want)
		}
		if (b.launchSpec != LaunchSpec{}) {
			t.Fatalf("spec = %+v, no app may be launched on a sick lookup", b.launchSpec)
		}
	})
	t.Run("name miss surfaces in the launch failure", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchErr = errors.New("boom")
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Name: "ghost"})
		want := `App "ghost" was not found in shell:AppsFolder or by Windows PATH/association lookup: boom`
		if got := wantError(t, res); got != want {
			t.Fatalf("text = %q, want %q", got, want)
		}
	})
	t.Run("launch_path precedence over path", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 7
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{LaunchPath: `"C:\p\a.exe" --flag`, Path: `C:\other\b.exe`, ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		if b.launchSpec.File != `C:\p\a.exe` || b.launchSpec.Args != "--flag" {
			t.Fatalf("spec = %+v, want the launch_path token to win the ladder", b.launchSpec)
		}
	})
	t.Run("whitespace-only launch target refuses before the backend", func(t *testing.T) {
		b := actionBackendForTest()
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{LaunchPath: "   "})
		if got := wantError(t, res); got != "Failed to launch: no launchable target." {
			t.Fatalf("text = %q", got)
		}
		if (b.launchSpec != LaunchSpec{}) {
			t.Fatalf("spec = %+v, an unlaunchable target must not reach Launch", b.launchSpec)
		}
	})
}

// ── the launch spec mapping ──────────────────────────────────────────────────

// The UWP path joins additional_arguments into the activation args; the
// launch_path path merges the shortcut's own tail with additional_arguments
// on both sides; start_minimized rides the spec, not a post-spawn guess.
func TestStartApp_LaunchSpecPins(t *testing.T) {
	t.Run("uwp activation args", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 30
		b.uwpHost = &Window{Hwnd: 77, PID: 99, Title: "frame", W: 400, H: 300, OnScreen: true}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Aumid: "A!B", AdditionalArgs: []string{"--a", "--b"}, ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		if b.launchSpec.Aumid != "A!B" || b.launchSpec.Args != "--a --b" {
			t.Fatalf("spec = %+v, want the joined activation args", b.launchSpec)
		}
	})
	t.Run("start_minimized rides the spec", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 7
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Name: "app", StartMinimized: true, ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		if !b.launchSpec.Minimized {
			t.Fatalf("spec = %+v, want Minimized", b.launchSpec)
		}
	})
	t.Run("bare launch_path gains the extra args", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 7
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{LaunchPath: `"C:\p\app.exe"`, AdditionalArgs: []string{"--x"}, ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		if b.launchSpec.File != `C:\p\app.exe` || b.launchSpec.Args != "--x" {
			t.Fatalf("spec = %+v, want the extras as the arg tail", b.launchSpec)
		}
	})
	t.Run("launch_path tail and extras concatenate", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 7
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{LaunchPath: `"C:\p\app.exe" --flag`, AdditionalArgs: []string{"--x"}, ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		if b.launchSpec.Args != "--flag --x" {
			t.Fatalf("args = %q, want \"--flag --x\"", b.launchSpec.Args)
		}
	})
}

// ── the chromium anti-throttling gate ────────────────────────────────────────

// The injection is keyed on which identifier named the launch, not merely on
// the target looking like a browser: a launch_path-only or name-only edge
// must inject just like the path form.
func TestStartApp_ChromiumGatePerShape(t *testing.T) {
	rows := []struct {
		name string
		in   startAppIn
	}{
		{"launch_path", startAppIn{LaunchPath: `"C:\x\msedge.exe"`, ResolveTimeoutMs: uptr(100)}},
		{"name", startAppIn{Name: "msedge", ResolveTimeoutMs: uptr(100)}},
	}
	for _, r := range rows {
		b := actionBackendForTest()
		b.launchPID = 42
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, r.in)
		if res.IsError {
			t.Fatalf("%s refused: %s", r.name, resultText(res))
		}
		joined := b.launchSpec.Args
		if !strings.Contains(joined, "--disable-features=CalculateNativeWinOcclusion") ||
			!strings.Contains(joined, "--disable-backgrounding-occluded-windows") {
			t.Fatalf("%s args = %q, want the injected anti-throttling flags", r.name, joined)
		}
	}
}

// ── the foreground restore ───────────────────────────────────────────────────

// An app-identifying desktop launch restores the previous foreground; the
// UWP activation path restores synchronously instead, so no extra restore
// call may fire there. Every shape field must independently reach the
// decision.
func TestStartApp_ForegroundRestorePins(t *testing.T) {
	restoreCalled := func(b *actionBackend) bool {
		for _, call := range b.calls {
			if strings.HasPrefix(call, "RestoreForeground") {
				return true
			}
		}
		return false
	}
	t.Run("uwp activation restores synchronously", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 30
		b.uwpHost = &Window{Hwnd: 77, PID: 99, Title: "frame", W: 400, H: 300, OnScreen: true}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Aumid: "A!B", ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		if restoreCalled(b) {
			t.Fatalf("calls = %v, the UWP path must not restore again", b.calls)
		}
	})
	rows := []struct {
		name string
		in   startAppIn
	}{
		{"name", startAppIn{Name: "app", ResolveTimeoutMs: uptr(100)}},
		{"path", startAppIn{Path: `C:\x\app.exe`, ResolveTimeoutMs: uptr(100)}},
		{"launch_path", startAppIn{LaunchPath: `"C:\p\app.exe"`, ResolveTimeoutMs: uptr(100)}},
		{"bundle_id", startAppIn{BundleID: "com.example.app", ResolveTimeoutMs: uptr(100)}},
	}
	for _, r := range rows {
		t.Run("restore after "+r.name+" launch", func(t *testing.T) {
			b := actionBackendForTest()
			b.launchPID = 7
			c := newCoreForTest(b)
			res := callAction(t, c.startApp, r.in)
			if res.IsError {
				t.Fatalf("refused: %s", resultText(res))
			}
			if !restoreCalled(b) {
				t.Fatalf("calls = %v, want the previous foreground restored", b.calls)
			}
		})
	}
}

// ── the resolve budget ───────────────────────────────────────────────────────

// resolve_timeout_ms=0 keeps the default budget (only a POSITIVE override
// takes effect), and the override is honored verbatim at its smallest value.
func TestStartApp_ResolveTimeoutBoundaries(t *testing.T) {
	shrinkResolveBudget(t)
	t.Run("zero override keeps the default", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 42
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Name: "ghost", ResolveTimeoutMs: uptr(0)})
		if res.IsError {
			t.Fatalf("isError: %s", resultText(res))
		}
		if reason, _ := resultStructured(t, res)["reason"].(string); !strings.Contains(reason, "within 50 ms") {
			t.Fatalf("reason = %q, want the default budget spent", reason)
		}
	})
	t.Run("smallest override is honored", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 42
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Name: "ghost", ResolveTimeoutMs: uptr(1)})
		if res.IsError {
			t.Fatalf("isError: %s", resultText(res))
		}
		if reason, _ := resultStructured(t, res)["reason"].(string); !strings.Contains(reason, "within 1 ms") {
			t.Fatalf("reason = %q, want the 1 ms budget spent", reason)
		}
	})
}

// ── poll-loop iteration counts ───────────────────────────────────────────────

// Under expect_window's zero budget every retry loop runs exactly one
// attempt: one UWP host probe, one per-pid enumeration per tier, and the
// launched pid itself is skipped — not re-polled — by the stub-descendant
// scan. A loop that fails to break after its gate shows up as N calls.
func TestStartApp_PollLoopIterationCounts(t *testing.T) {
	t.Run("uwp host probed once", func(t *testing.T) {
		b := newLaunchSpyBackend()
		b.launchPID = 42
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Aumid: "A!B", ExpectWindow: true})
		if res.IsError {
			t.Fatalf("isError: %s", resultText(res))
		}
		if b.uwpCalls != 1 {
			t.Fatalf("uwp probes = %d, want exactly 1 under expect_window", b.uwpCalls)
		}
	})
	t.Run("launched pid enumerated once", func(t *testing.T) {
		b := newLaunchSpyBackend()
		b.launchPID = 42
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\x\app.exe`, ExpectWindow: true})
		if res.IsError {
			t.Fatalf("isError: %s", resultText(res))
		}
		if b.pidCalls[42] != 1 {
			t.Fatalf("pid 42 enumerations = %d, want exactly 1", b.pidCalls[42])
		}
	})
	t.Run("stub descendant enumerated once", func(t *testing.T) {
		b := newLaunchSpyBackend()
		b.launchPID = 42
		b.related = []uint32{43}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\x\swriter.exe`, ExpectWindow: true})
		if res.IsError {
			t.Fatalf("isError: %s", resultText(res))
		}
		if b.pidCalls[43] != 1 {
			t.Fatalf("pid 43 enumerations = %d, want exactly 1", b.pidCalls[43])
		}
	})
	t.Run("launched pid skipped by the descendant scan", func(t *testing.T) {
		b := newLaunchSpyBackend()
		b.launchPID = 42
		b.related = []uint32{42}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\x\swriter.exe`, ExpectWindow: true})
		if res.IsError {
			t.Fatalf("isError: %s", resultText(res))
		}
		if b.pidCalls[42] != 1 {
			t.Fatalf("pid 42 enumerations = %d, want only tier 1's single poll", b.pidCalls[42])
		}
	})
	t.Run("first candidate wins the descendant scan", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 42
		b.related = []uint32{42, 43}
		b.procs = []Process{{PID: 43, Name: "Winword.exe"}}
		b.spawnWindows = []Window{{Hwnd: 600, PID: 43, Title: "whatever", OnScreen: true}}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\x\swriter.exe`, ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		structured := resultStructured(t, res)
		if structured["pid"] != uint32(43) {
			t.Fatalf("pid = %v, want the first windowed candidate 43", structured["pid"])
		}
	})
}

// ── the tier-match state machine ─────────────────────────────────────────────

// Each tier must hand over exactly its own evidence: tier 1's early return
// shields the launched pid from the tier-2 diff, tier 2 reports the owner's
// FULL window set (or the matched row when its own listing lags), the
// process-name identity feeds the tier-2 match even when the title does not,
// and tier 2b's early return shields its winner from the tier-3 handoff.
func TestStartApp_TierMatchPins(t *testing.T) {
	t.Run("tier 1 shields the verdict from tier 2", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 7
		b.procs = []Process{{PID: 200, Name: "Notepad.exe"}}
		b.spawnWindows = []Window{{Hwnd: 300, PID: 200, Title: "Bla", OnScreen: true}}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\Windows\System32\notepad.exe`, ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		structured := resultStructured(t, res)
		if structured["pid"] != uint32(7) || structured["pid_redirected"] != false {
			t.Fatalf("verdict = %v, want the launched pid 7 unredirected", structured)
		}
	})
	t.Run("tier 2 reports the owner's full window set", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 42
		b.procs = []Process{{PID: 100, Name: "Notepad.exe"}}
		b.spawnWindows = []Window{
			{Hwnd: 200, PID: 100, Title: "Untitled - Notepad", OnScreen: true},
			{Hwnd: 201, PID: 100, Title: "Second - Notepad", OnScreen: true},
		}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\Windows\System32\notepad.exe`, ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		rows, _ := resultStructured(t, res)["windows"].([]map[string]any)
		if len(rows) != 2 || rows[0]["window_id"] != uint64(200) || rows[1]["window_id"] != uint64(201) {
			t.Fatalf("windows = %v, want both pid-100 windows", rows)
		}
	})
	t.Run("tier 2 falls back to the matched row when the owner listing lags", func(t *testing.T) {
		b := &launchLagPidBackend{actionBackend: actionBackendForTest()}
		b.launchPID = 42
		b.procs = []Process{{PID: 100, Name: "Notepad.exe"}}
		b.spawnWindows = []Window{{Hwnd: 200, PID: 100, Title: "Untitled - Notepad", OnScreen: true}}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\Windows\System32\notepad.exe`, ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		structured := resultStructured(t, res)
		if structured["ok"] != true || structured["pid"] != uint32(100) {
			t.Fatalf("verdict = %v, want the tier-2 owner 100 via the matched row", structured)
		}
		rows, _ := structured["windows"].([]map[string]any)
		if len(rows) != 1 || rows[0]["window_id"] != uint64(200) {
			t.Fatalf("windows = %v, want exactly the matched window 200", rows)
		}
	})
	t.Run("process name resolves the tier-2 match", func(t *testing.T) {
		b := actionBackendForTest()
		b.windows = nil
		b.launchPID = 42
		b.procs = []Process{{PID: 200, Name: "Notepad.exe"}}
		b.spawnWindows = []Window{{Hwnd: 300, PID: 200, Title: "Bla", OnScreen: true}}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\Windows\System32\notepad.exe`, ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		structured := resultStructured(t, res)
		if structured["ok"] != true || structured["pid"] != uint32(200) {
			t.Fatalf("verdict = %v, want the name-matched owner 200", structured)
		}
	})
	t.Run("empty scan rows skip the process listing", func(t *testing.T) {
		b := newLaunchSpyBackend()
		b.windows = nil
		b.launchPID = 42
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\x\app.exe`, ExpectWindow: true})
		if res.IsError {
			t.Fatalf("isError: %s", resultText(res))
		}
		for _, call := range b.calls {
			if call == "ListProcesses" {
				t.Fatalf("calls = %v, an empty scan must not consult the process list", b.calls)
			}
		}
	})
	t.Run("windowless candidate does not stop the scan", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 42
		b.related = []uint32{43, 44}
		b.spawnWindows = []Window{{Hwnd: 601, PID: 44, Title: "w44", OnScreen: true}}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\x\qqq.exe`, ExpectWindow: true})
		if res.IsError {
			t.Fatalf("isError: %s", resultText(res))
		}
		if got := resultStructured(t, res)["pid"]; got != uint32(44) {
			t.Fatalf("pid = %v, want the windowed candidate 44", got)
		}
	})
	t.Run("a windowless last candidate is not adopted as the verdict pid", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 42
		b.related = []uint32{43}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\x\qqq.exe`, ExpectWindow: true})
		if res.IsError {
			t.Fatalf("isError: %s", resultText(res))
		}
		if got := resultStructured(t, res)["pid"]; got != uint32(42) {
			t.Fatalf("pid = %v, want the launch pid 42 — an empty candidate listing must not be adopted", got)
		}
	})
	t.Run("first windowed candidate stops the scan", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 42
		b.related = []uint32{43, 44}
		b.spawnWindows = []Window{
			{Hwnd: 600, PID: 43, Title: "w43", OnScreen: true},
			{Hwnd: 601, PID: 44, Title: "w44", OnScreen: true},
		}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\x\qqq.exe`, ExpectWindow: true})
		if res.IsError {
			t.Fatalf("isError: %s", resultText(res))
		}
		if got := resultStructured(t, res)["pid"]; got != uint32(43) {
			t.Fatalf("pid = %v, want the first candidate 43", got)
		}
	})
	t.Run("tier 2b shields its winner from the tier-3 handoff", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 42
		b.windows = append(b.windows, Window{Hwnd: 500, PID: 10912, Title: "old", OnScreen: true})
		b.procs = []Process{{PID: 10912, Name: "Notepad.exe"}, {PID: 43, Name: "Winword.exe"}}
		b.related = []uint32{43}
		b.spawnWindows = []Window{
			{Hwnd: 600, PID: 43, Title: "Doc", OnScreen: true},
			{Hwnd: 501, PID: 10912, Title: "*Untitled - Notepad", OnScreen: true},
		}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\x\swriter.exe`, ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		structured := resultStructured(t, res)
		if structured["pid"] != uint32(43) {
			t.Fatalf("pid = %v, want the descendant winner 43, not the tier-3 owner", structured)
		}
	})
	t.Run("tier 2b winner is shielded even when the handoff window matches", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 42
		b.windows = append(b.windows, Window{Hwnd: 500, PID: 10912, Title: "old", OnScreen: true})
		b.procs = []Process{{PID: 10912, Name: "Notepad.exe"}, {PID: 43, Name: "Winword.exe"}}
		b.related = []uint32{43}
		b.spawnWindows = []Window{
			{Hwnd: 600, PID: 43, Title: "Doc", OnScreen: true},
			{Hwnd: 501, PID: 10912, Title: "*Untitled - Notepad", OnScreen: true},
		}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\Windows\System32\notepad.exe`, ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		structured := resultStructured(t, res)
		if structured["pid"] != uint32(43) {
			t.Fatalf("pid = %v, want the descendant winner 43 even though a matching handoff window exists", structured)
		}
		rows, _ := structured["windows"].([]map[string]any)
		if len(rows) != 1 || rows[0]["window_id"] != uint64(600) {
			t.Fatalf("windows = %v, want exactly the descendant's window 600", rows)
		}
	})
}

// ── the outer resolve loop ───────────────────────────────────────────────────

// A window that only materializes at a LATER full enumeration is still
// resolved: once tier 1 exhausts its own five polls (5×200ms, well under the
// budget) the ladder repeats and the second pass's listing sees the spawn.
func TestStartApp_OuterResolveLoopRepeats(t *testing.T) {
	b := &launchLateRevealBackend{actionBackend: actionBackendForTest(),
		pending: []Window{{Hwnd: 300, PID: 100, Title: "Untitled - Notepad", OnScreen: true}}, revealAt: 3}
	b.launchPID = 42
	b.procs = []Process{{PID: 100, Name: "Notepad.exe"}}
	c := newCoreForTest(b)
	res := callAction(t, c.startApp, startAppIn{Path: `C:\Windows\System32\notepad.exe`, ResolveTimeoutMs: uptr(1200)})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	structured := resultStructured(t, res)
	if structured["ok"] != true || structured["pid"] != uint32(100) {
		t.Fatalf("verdict = %v, want the late spawn resolved by a repeat pass", structured)
	}
}

// A launch that never resolves within its budget reports the miss even
// though a longer-budget caller would eventually see the window: the budget,
// not the eventual state, decides the verdict. (The remove-a-conjunct
// mutation keeps resolving past the deadline — the very budget this pins.)
func TestStartApp_OuterResolveLoopBudgetBound(t *testing.T) {
	b := &launchLateRevealBackend{actionBackend: actionBackendForTest(),
		pending: []Window{{Hwnd: 300, PID: 100, Title: "Untitled - Notepad", OnScreen: true}}, revealAt: 20}
	b.launchPID = 42
	b.procs = []Process{{PID: 100, Name: "Notepad.exe"}}
	c := newCoreForTest(b)
	res := callAction(t, c.startApp, startAppIn{Path: `C:\Windows\System32\notepad.exe`, ResolveTimeoutMs: uptr(50)})
	if res.IsError {
		t.Fatalf("isError: %s", resultText(res))
	}
	structured := resultStructured(t, res)
	if structured["ok"] != false {
		t.Fatalf("verdict = %v, want the honest budget-bound miss", structured)
	}
	if reason, _ := structured["reason"].(string); !strings.Contains(reason, "no window within 50 ms") {
		t.Fatalf("reason = %q, want the spent budget named", reason)
	}
}

// ── the pidWindows guards ────────────────────────────────────────────────────

// A pid-1 launch resolves normally (only pid 0 short-circuits), and a pid-0
// launch stays windowless: the zero-pid guard must not leak pid-0-owned
// windows into the tier-1 verdict.
func TestStartApp_PidWindowsZeroPidGuard(t *testing.T) {
	t.Run("pid 1 resolves through tier 1", func(t *testing.T) {
		b := actionBackendForTest()
		b.windows = []Window{{Hwnd: 9, PID: 1, Title: "t", OnScreen: true}}
		b.launchPID = 1
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Name: "app", ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		structured := resultStructured(t, res)
		if structured["ok"] != true || structured["pid"] != uint32(1) {
			t.Fatalf("verdict = %v, want pid 1 resolved via tier 1", structured)
		}
	})
	t.Run("pid 0 stays windowless", func(t *testing.T) {
		b := actionBackendForTest()
		b.windows = []Window{{Hwnd: 777, PID: 0, Title: "zombie", OnScreen: true}}
		b.launchPID = 0
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Name: "app", ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("isError: %s", resultText(res))
		}
		structured := resultStructured(t, res)
		if structured["ok"] != false || structured["pid"] != uint32(0) {
			t.Fatalf("verdict = %v, want the honest pid-0 miss", structured)
		}
	})
}

// ── the verdict payload shapes ───────────────────────────────────────────────

// The verdict rows carry the list_windows row shape: every field must be
// present with the window's own values (bounds included), not just the text
// rendering.
func TestStartApp_VerdictRowFields(t *testing.T) {
	b := actionBackendForTest()
	b.launchPID = 7
	b.procs = []Process{{PID: 7, Name: "app.exe"}}
	c := newCoreForTest(b)
	res := callAction(t, c.startApp, startAppIn{Name: "app", ResolveTimeoutMs: uptr(100)})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	rows, _ := resultStructured(t, res)["windows"].([]map[string]any)
	if len(rows) != 1 {
		t.Fatalf("rows = %v", rows)
	}
	row := rows[0]
	if row["window_id"] != uint64(9) || row["pid"] != uint32(7) || row["app_name"] != "app.exe" || row["title"] != "t" {
		t.Fatalf("row identity fields = %v", row)
	}
	bounds, ok := row["bounds"].(map[string]any)
	if !ok || bounds["x"] != int32(100) || bounds["y"] != int32(200) || bounds["width"] != int32(800) || bounds["height"] != int32(600) {
		t.Fatalf("bounds = %v", row["bounds"])
	}
	if row["layer"] != 0 || row["z_index"] != 0 || row["is_on_screen"] != true {
		t.Fatalf("row layout fields = %v", row)
	}
}

// The handoff verdict keeps the success prefix ahead of the redirect note,
// and an untitled window renders "(no title)" — the success payload names
// the display, the bundle and the resolution cost.
func TestStartApp_VerdictTextAndFields(t *testing.T) {
	t.Run("redirect note keeps the launch prefix", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 42
		b.procs = []Process{{PID: 100, Name: "Notepad.exe"}}
		b.spawnWindows = []Window{{Hwnd: 200, PID: 100, Title: "Untitled - Notepad", OnScreen: true}}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Path: `C:\Windows\System32\notepad.exe`, ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		text := resultText(res)
		if !strings.HasPrefix(text, "✅ Launched ") {
			t.Fatalf("text = %q, want the launch prefix ahead of the redirect note", text)
		}
		if !strings.Contains(text, "pid redirected: launch pid 42 handed the window to pid 100") {
			t.Fatalf("text = %q, want the redirect note", text)
		}
	})
	t.Run("untitled window renders a placeholder", func(t *testing.T) {
		b := actionBackendForTest()
		b.windows = []Window{{Hwnd: 9, PID: 7, Title: "", OnScreen: true}}
		b.launchPID = 7
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Name: "app", ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		if got := resultText(res); !strings.Contains(got, "- (no title) [window_id: 9]") {
			t.Fatalf("text = %q, want the untitled placeholder", got)
		}
	})
	t.Run("success payload names bundle, display and resolution cost", func(t *testing.T) {
		b := actionBackendForTest()
		b.launchPID = 30
		b.uwpHost = &Window{Hwnd: 77, PID: 99, Title: "frame", W: 400, H: 300, OnScreen: true}
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, startAppIn{Aumid: "A!B", ResolveTimeoutMs: uptr(100)})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		structured := resultStructured(t, res)
		if structured["bundle_id"] != "A!B" {
			t.Fatalf("bundle_id = %v, want the activation AUMID", structured["bundle_id"])
		}
		if structured["name"] != "A!B" {
			t.Fatalf("name = %v, want the display name", structured["name"])
		}
		if _, ok := structured["resolved_ms"].(int64); !ok {
			t.Fatalf("resolved_ms = %v (%T), want an int64", structured["resolved_ms"], structured["resolved_ms"])
		}
	})
}

// The miss verdict's payload is the structured contract: display name,
// still-running flag, an EMPTY (present) window list, the honest reason and
// the spent budget.
func TestStartApp_MissVerdictFields(t *testing.T) {
	b := actionBackendForTest()
	b.launchPID = 42
	c := newCoreForTest(b)
	res := callAction(t, c.startApp, startAppIn{Name: "ghost", ResolveTimeoutMs: uptr(100)})
	if res.IsError {
		t.Fatalf("isError: %s", resultText(res))
	}
	structured := resultStructured(t, res)
	if structured["ok"] != false || structured["name"] != "ghost" || structured["running"] != true {
		t.Fatalf("verdict = %v", structured)
	}
	windows, has := structured["windows"]
	if !has {
		t.Fatalf("windows key missing: %v", structured)
	}
	rows, ok := windows.([]map[string]any)
	if !ok || len(rows) != 0 {
		t.Fatalf("windows = %v, want an empty list", windows)
	}
	if _, ok := structured["resolved_ms"].(int64); !ok {
		t.Fatalf("resolved_ms = %v (%T), want an int64", structured["resolved_ms"], structured["resolved_ms"])
	}
	if reason, _ := structured["reason"].(string); !strings.Contains(reason, "no window within 100 ms") {
		t.Fatalf("reason = %q", reason)
	}
}
