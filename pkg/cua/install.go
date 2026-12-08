package cua

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// install.go is the `gbot cua install` core: per-user, admin-free
// install of the daemon autostart — the one-time legacy cleanup, the per-user
// logon task `gbot-daemon` (RunLevel Limited; an AtLogOn trigger runs the
// daemon inside the interactive desktop session — Session 0 would be blind),
// and the connection probe. The engine is daemon-embedded (Decision 1), so
// "desktop available at login" == "daemon started at login"; there is no
// engine binary, no serve-token, no firewall rule, and no --remote flag.
// The exec seams arrive through InstallDeps: install_windows.go builds the
// real ones, install_other.go returns nil (the run prints Windows-only, 2),
// and tests inject fakes.

// TaskName is the per-user logon task the installer registers and NSIS
// uninstall removes.
const TaskName = "gbot-daemon"

// ProbeResult is the connection probe outcome, in the router.Probe shape
// (bare initialize + tools/list). pkg/cua cannot import pkg/cua/router (the
// router imports cua), so the daemon binary wires ProbeDaemon to router.Probe
// at dispatch and the sequence calls it through InstallDeps.Probe.
type ProbeResult struct {
	OK            bool
	ServerVersion string
	ToolCount     int
	Err           string
}

// ProbeDaemon is the host→result probe seam; nil means "not wired", reported
// as a failed probe.
var ProbeDaemon func(ctx context.Context, host string) ProbeResult

// InstallLogPath is <plugin data>/cua/install.log — the run's log and the
// only file the installer writes (no bin\, no serve-token, no engine.log,
// no config bootstrap: the desktops default already contains local).
func InstallLogPath() string {
	path := DesktopsPath()
	if path == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(path), "install.log")
}

// OpenInstallLog opens the log append-mode (0600 when creating). A failure is
// reported to the caller — runInstall continues with io.Discard and a stderr
// line, never fatal.
func OpenInstallLog() (io.WriteCloser, error) {
	path := InstallLogPath()
	if path == "" {
		return nil, fmt.Errorf("cannot resolve the user home directory")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
}

// RenderTaskCommand renders the admin-free task registration as one
// PowerShell command. Every user-derived value is a single-quoted literal
// (`'` doubled inside), and the exe itself is the task action — no
// cmd.exe/.cmd wrapper anywhere — so a `%` in the profile path is inert
// (single-quoted PowerShell literals never expand it). -RunLevel Limited
// keeps the daemon un-elevated (the UIPI model wants that); without
// -ExecutionTimeLimit 0 the default 72h limit would kill the daemon after
// three days. The AtLogOn -User comes from WindowsIdentity inside
// PowerShell, so the renderer needs no user input.
func RenderTaskCommand(exe string) string {
	return "Register-ScheduledTask -TaskName '" + TaskName + "'" +
		" -Action (New-ScheduledTaskAction -Execute " + sq(exe) + " -Argument '-d')" +
		" -Trigger (New-ScheduledTaskTrigger -AtLogOn" +
		" -User ([System.Security.Principal.WindowsIdentity]::GetCurrent().Name))" +
		" -Settings (New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries" +
		" -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero)" +
		" -MultipleInstances IgnoreNew) -RunLevel Limited -Force"
}

// RenderStartupFallback renders the Startup-folder shortcut fallback
// (WScript.Shell.CreateShortcut, target = the daemon exe, args -d).
func RenderStartupFallback(exe string) string {
	return "$ws = New-Object -ComObject WScript.Shell;" +
		" $sc = $ws.CreateShortcut([Environment]::GetFolderPath('Startup') + '\\GBot.lnk');" +
		" $sc.TargetPath = " + sq(exe) + ";" +
		" $sc.Arguments = '-d';" +
		" $sc.Save()"
}

// sq PowerShell-single-quotes one literal: the whole value in '…' with every
// embedded ' doubled.
func sq(v string) string {
	return "'" + strings.ReplaceAll(v, "'", "''") + "'"
}

// probeHost resolves the probe address: the user-environment GBOT_WS_ADDR
// redirects it, else the default wui port on loopback — the engine route
// rides the daemon's listener. GBOT_WS_ADDR is the daemon's LISTEN address,
// which names who may connect, not where the probe dials: every wildcard
// form (":8765", "0.0.0.0:8765", "[::]:8765") means the loopback listener.
func probeHost() string {
	addr := os.Getenv("GBOT_WS_ADDR")
	if addr == "" {
		return "127.0.0.1:8765"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		return "127.0.0.1:" + port
	}
	return addr
}

// probeBudget bounds the connection probe: the daemon must boot, bind and
// mount /cua inside it.
const probeBudget = 30 * time.Second

// InstallDeps is the exec seam of the install sequence. Every func is
// required; a nil InstallDeps (non-Windows platform file) makes RunInstall
// print Windows-only and return 2.
type InstallDeps struct {
	// Cleanup runs the one-time legacy cleanup and returns one log
	// line per action; best-effort — it never fails the install.
	Cleanup func() []string
	// RegisterTask registers the per-user logon task.
	RegisterTask func() error
	// StartupShortcut writes the Startup-folder shortcut (the register
	// fallback).
	StartupShortcut func() error
	// RunTask starts the task now (schtasks /Run).
	RunTask func() error
	// StartDetached starts the daemon detached (the run fallback).
	StartDetached func() error
	// Probe runs under a 30s context: the daemon must boot, bind and mount.
	Probe func(ctx context.Context) ProbeResult
}

// platformDepsFn is the deps seam RunInstall reads; a var so a test can run
// the full entry on a Linux host (the platform files pin the real one).
var platformDepsFn = platformInstallDeps

// RunInstall is the production entry: platform deps + the sequence. log
// receives one timestamped line per step, the last line being
// `install: ok` / `install: failed: <error>`; out is stdout only (visible
// only when redirected — NSIS relies on the exit code + install.log).
func RunInstall(out, log io.Writer) int {
	deps := platformDepsFn()
	if deps == nil {
		_, _ = fmt.Fprintln(out, "cua install is Windows-only")
		return 2
	}
	return runInstall(out, log, deps)
}

// runInstall is the core sequence: cleanup → task register (fallback →
// startup shortcut + warning) → task run (fallback → detached start) →
// probe. Exit 0 ok / 1 failure. Writes to log/out are best-effort (a failed
// log write must not kill the install — the exit code stays the contract).
func runInstall(out, log io.Writer, deps *InstallDeps) int {
	step := func(format string, args ...any) {
		_, _ = fmt.Fprintf(log, "[%s] %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
	}
	fail := func(err error) int {
		step("install: failed: %v", err)
		_, _ = fmt.Fprintf(out, "cua install failed: %v — see %s\n", err, InstallLogPath())
		return 1
	}

	// One-time legacy cleanup, idempotent, never fatal.
	for _, line := range deps.Cleanup() {
		step("%s", line)
	}

	// Per-user logon task; a refusal (policy, task scheduler damage) falls
	// back to the Startup shortcut — a warning, not a failure.
	if err := deps.RegisterTask(); err != nil {
		step("task register: failed: %v — falling back to the Startup shortcut", err)
		if ferr := deps.StartupShortcut(); ferr != nil {
			return fail(fmt.Errorf("task register: %w (startup shortcut: %v)", err, ferr))
		}
		step("startup shortcut: ok — the daemon starts at the next logon via the shortcut")
	} else {
		step("task register: ok")
	}

	// Start the daemon now; a run refusal falls back to a detached start (a
	// daemon already running from the shortcut loses the race to the PID
	// lock, so this is safe).
	if err := deps.RunTask(); err != nil {
		step("task run: failed: %v — starting the daemon detached", err)
		if serr := deps.StartDetached(); serr != nil {
			return fail(fmt.Errorf("task run: %w (detached start: %v)", err, serr))
		}
		step("detached start: ok")
	} else {
		step("task run: ok")
	}

	// The probe: the daemon must boot, bind and mount /cua inside the
	// budget. A refused dial fails long before it, so the line reports the
	// elapsed time, not the budget.
	probeStart := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), probeBudget)
	res := deps.Probe(ctx)
	cancel()
	if !res.OK {
		step("MCP probe failed after %s (budget %s): %s", time.Since(probeStart).Round(time.Millisecond), probeBudget, res.Err)
		return fail(fmt.Errorf("probe"))
	}
	step("MCP probe ok (gbot-cua %s, %d tools)", res.ServerVersion, res.ToolCount)
	step("install: ok")
	_, _ = fmt.Fprintf(out, "cua install ok — see %s\n", InstallLogPath())
	return 0
}
