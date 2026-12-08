package cua

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The renderer output is the security boundary: `%` and `'` in the
// profile path must round-trip verbatim inside balanced single-quoted
// literals, and the task action is the daemon exe with args -d.
func TestRenderTaskCommand_ExactText(t *testing.T) {
	exe := `C:\Users\100%'s\.gbot\bin\gbot.exe`
	want := "Register-ScheduledTask -TaskName 'gbot-daemon'" +
		" -Action (New-ScheduledTaskAction -Execute 'C:\\Users\\100%''s\\.gbot\\bin\\gbot.exe' -Argument '-d')" +
		" -Trigger (New-ScheduledTaskTrigger -AtLogOn" +
		" -User ([System.Security.Principal.WindowsIdentity]::GetCurrent().Name))" +
		" -Settings (New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries" +
		" -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero)" +
		" -MultipleInstances IgnoreNew) -RunLevel Limited -Force"
	if got := RenderTaskCommand(exe); got != want {
		t.Fatalf("RenderTaskCommand =\n%q\nwant\n%q", got, want)
	}
	// The plain path carries no doubling and the same action shape.
	plain := RenderTaskCommand(`C:\Users\u\.gbot\bin\gbot.exe`)
	if !strings.Contains(plain, "-Execute 'C:\\Users\\u\\.gbot\\bin\\gbot.exe' -Argument '-d'") {
		t.Fatalf("plain render = %q, want the quoted exe with args -d", plain)
	}
}

func TestRenderStartupFallback(t *testing.T) {
	got := RenderStartupFallback(`C:\u%1's\gbot.exe`)
	if !strings.Contains(got, `'C:\u%1''s\gbot.exe'`) {
		t.Fatalf("startup target = %q, want the doubled-quote literal verbatim", got)
	}
	if !strings.Contains(got, "$sc.Arguments = '-d'") {
		t.Fatalf("startup args = %q, want -d", got)
	}
	if !strings.Contains(got, "GetFolderPath('Startup')") {
		t.Fatalf("startup folder = %q, want the Startup folder", got)
	}
}

// orderedSuffixes checks the log carried exactly these line suffixes, in
// order (the real lines carry [HH:MM:SS] prefixes).
func orderedSuffixes(t *testing.T, log string, want []string) {
	t.Helper()
	var got []string
	for line := range strings.SplitSeq(strings.TrimRight(log, "\n"), "\n") {
		for _, w := range want {
			if strings.HasSuffix(line, w) {
				got = append(got, w)
				break
			}
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("log lines = %v, want %v\nlog:\n%s", got, want, log)
	}
}

func fakeDeps(probeErr string) (*InstallDeps, *[]string) {
	var calls []string
	return &InstallDeps{
		Cleanup: func() []string {
			calls = append(calls, "cleanup")
			return []string{"cleanup: taskkill cua-bridge: ok", "cleanup: old driver bin: ok"}
		},
		RegisterTask: func() error {
			calls = append(calls, "register")
			return nil
		},
		StartupShortcut: func() error {
			calls = append(calls, "shortcut")
			return nil
		},
		RunTask: func() error {
			calls = append(calls, "run")
			return nil
		},
		StartDetached: func() error {
			calls = append(calls, "detached")
			return nil
		},
		Probe: func(ctx context.Context) ProbeResult {
			calls = append(calls, "probe")
			if probeErr != "" {
				return ProbeResult{Err: probeErr}
			}
			return ProbeResult{OK: true, ServerVersion: "0.1.0", ToolCount: 14}
		},
	}, &calls
}

func TestRunInstall_Success(t *testing.T) {
	deps, calls := fakeDeps("")
	var out, log bytes.Buffer
	code := runInstall(&out, &log, deps)
	if code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	want := []string{
		"cleanup: taskkill cua-bridge: ok",
		"cleanup: old driver bin: ok",
		"task register: ok",
		"task run: ok",
		"MCP probe ok (gbot-cua 0.1.0, 14 tools)",
		"install: ok",
	}
	orderedSuffixes(t, log.String(), want)
	if last := lastLine(log.String()); !strings.HasSuffix(last, "install: ok") {
		t.Fatalf("last log line = %q, want install: ok", last)
	}
	if fmt.Sprint(*calls) != "[cleanup register run probe]" {
		t.Fatalf("step calls = %v, want the exact sequence", *calls)
	}
	if !strings.Contains(out.String(), "cua install ok") {
		t.Fatalf("out = %q, want the ok summary", out.String())
	}
}

func TestRunInstall_RegisterFallsBackToShortcut(t *testing.T) {
	deps, calls := fakeDeps("")
	deps.RegisterTask = func() error { *calls = append(*calls, "register-failed"); return errors.New("access denied") }
	var out, log bytes.Buffer
	code := runInstall(&out, &log, deps)
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (the shortcut fallback keeps the install alive)", code)
	}
	want := []string{
		"task register: failed: access denied — falling back to the Startup shortcut",
		"startup shortcut: ok — the daemon starts at the next logon via the shortcut",
		"task run: ok",
		"MCP probe ok (gbot-cua 0.1.0, 14 tools)",
		"install: ok",
	}
	orderedSuffixes(t, log.String(), want)
}

func TestRunInstall_RegisterAndShortcutFail(t *testing.T) {
	deps, _ := fakeDeps("")
	deps.RegisterTask = func() error { return errors.New("access denied") }
	deps.StartupShortcut = func() error { return errors.New("disk full") }
	var out, log bytes.Buffer
	code := runInstall(&out, &log, deps)
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if last := lastLine(log.String()); !strings.HasSuffix(last, "install: failed: task register: access denied (startup shortcut: disk full)") {
		t.Fatalf("last line = %q, want the failed status", last)
	}
	if strings.Contains(log.String(), "task run") {
		t.Fatalf("a failed register must stop before the task run:\n%s", log.String())
	}
}

func TestRunInstall_RunFallsBackToDetached(t *testing.T) {
	deps, calls := fakeDeps("")
	deps.RunTask = func() error { *calls = append(*calls, "run-failed"); return errors.New("task not found") }
	var out, log bytes.Buffer
	code := runInstall(&out, &log, deps)
	if code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	want := []string{
		"task register: ok",
		"task run: failed: task not found — starting the daemon detached",
		"detached start: ok",
		"MCP probe ok (gbot-cua 0.1.0, 14 tools)",
		"install: ok",
	}
	orderedSuffixes(t, log.String(), want)
}

func TestRunInstall_RunAndDetachedFail(t *testing.T) {
	deps, _ := fakeDeps("")
	deps.RunTask = func() error { return errors.New("task not found") }
	deps.StartDetached = func() error { return errors.New("exe missing") }
	var out, log bytes.Buffer
	if code := runInstall(&out, &log, deps); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if last := lastLine(log.String()); !strings.HasSuffix(last, "install: failed: task run: task not found (detached start: exe missing)") {
		t.Fatalf("last line = %q, want the failed status", last)
	}
}

func TestRunInstall_ProbeFail(t *testing.T) {
	deps, _ := fakeDeps("dial tcp 127.0.0.1:8765: connect refused")
	var out, log bytes.Buffer
	code := runInstall(&out, &log, deps)
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	want := []string{
		"task register: ok",
		"task run: ok",
		// The dial was refused at once: the line carries the elapsed time
		// next to the budget, never the budget alone.
		"(budget 30s): dial tcp 127.0.0.1:8765: connect refused",
		"install: failed: probe",
	}
	orderedSuffixes(t, log.String(), want)
	if line := probeFailLine(t, log.String()); !strings.HasPrefix(line, "MCP probe failed after ") ||
		strings.Contains(line, "failed after 30s") {
		t.Fatalf("probe line = %q, want the elapsed-time form", line)
	}
	if !strings.Contains(out.String(), "cua install failed") {
		t.Fatalf("out = %q, want the failure summary", out.String())
	}
}

// probeFailLine returns the log's "MCP probe failed" line.
func probeFailLine(t *testing.T, log string) string {
	t.Helper()
	for line := range strings.SplitSeq(log, "\n") {
		if body := line[strings.Index(line, "]")+2:]; strings.HasPrefix(body, "MCP probe failed") {
			return body
		}
	}
	t.Fatalf("no probe line in log:\n%s", log)
	return ""
}

func lastLine(s string) string {
	trimmed := strings.TrimRight(s, "\n")
	return trimmed[strings.LastIndex(trimmed, "\n")+1:]
}

func TestRunInstall_NonWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows host runs the real deps")
	}
	var out, log bytes.Buffer
	if code := RunInstall(&out, &log); code != 2 {
		t.Fatalf("exit = %d, want 2 on linux", code)
	}
	if out.String() != "cua install is Windows-only\n" {
		t.Fatalf("out = %q, want the Windows-only line", out.String())
	}
	if log.String() != "" {
		t.Fatalf("log = %q, want untouched", log.String())
	}
}

// RunInstall's deps seam: an injected deps table runs the full production
// entry (not just runInstall) and produces the same log contract.
func TestRunInstall_DepsSeam(t *testing.T) {
	deps, _ := fakeDeps("")
	prev := platformDepsFn
	platformDepsFn = func() *InstallDeps { return deps }
	t.Cleanup(func() { platformDepsFn = prev })
	var out, log bytes.Buffer
	if code := RunInstall(&out, &log); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if last := lastLine(log.String()); !strings.HasSuffix(last, "install: ok") {
		t.Fatalf("last log line = %q, want install: ok", last)
	}
	// A nil deps restore is the NonWindows behaviour, proving the seam swap.
	platformDepsFn = func() *InstallDeps { return nil }
	var out2, log2 bytes.Buffer
	if code := RunInstall(&out2, &log2); code != 2 || out2.String() != "cua install is Windows-only\n" {
		t.Fatalf("nil deps = %d %q, want 2 + the Windows-only line", code, out2.String())
	}
}

// TestProbeHost pins the probe address: the default loopback port, every
// wildcard LISTEN form of GBOT_WS_ADDR dialed at loopback, and a concrete
// host:port (or a value that is not host:port at all) passed through.
func TestProbeHost(t *testing.T) {
	for _, tc := range []struct{ env, want string }{
		{"", "127.0.0.1:8765"},
		{":8765", "127.0.0.1:8765"},
		{":9000", "127.0.0.1:9000"},
		{"0.0.0.0:8765", "127.0.0.1:8765"},
		{"[::]:8765", "127.0.0.1:8765"},
		{"127.0.0.1:9000", "127.0.0.1:9000"},
		{"192.168.1.5:8765", "192.168.1.5:8765"},
		{"localhost:8765", "localhost:8765"},
		{"127.0.0.1", "127.0.0.1"},
	} {
		t.Setenv("GBOT_WS_ADDR", tc.env)
		if got := probeHost(); got != tc.want {
			t.Fatalf("probeHost(GBOT_WS_ADDR=%q) = %q, want %q", tc.env, got, tc.want)
		}
	}
}

func TestOpenInstallLog(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	path := InstallLogPath()
	if path == "" {
		t.Fatal("InstallLogPath resolved empty under a set HOME")
	}
	if !strings.Contains(path, filepath.Join(".gbot", "plugins", "data", "cua", "install.log")) {
		t.Fatalf("path = %q, want the plugin data cua dir", path)
	}
	w, err := OpenInstallLog()
	if err != nil {
		t.Fatalf("OpenInstallLog: %v", err)
	}
	if _, err := io.WriteString(w, "one\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// Append, not truncate: a second run's lines land after the first's.
	w2, err := OpenInstallLog()
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if _, err := io.WriteString(w2, "two\n"); err != nil {
		t.Fatalf("write2: %v", err)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("close2: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "one\ntwo\n" {
		t.Fatalf("log = %q, want appended one\\ntwo\\n", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600 on create", info.Mode().Perm())
	}
	// Unwritable: a regular file where the config dir should be makes
	// MkdirAll fail — the caller falls back to io.Discard. A fresh HOME
	// (the one above already holds the created .gbot directory).
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	home, _ := os.UserHomeDir()
	if err := os.WriteFile(home+"/.gbot", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenInstallLog(); err == nil {
		t.Fatal("OpenInstallLog over a file-blocking .gbot must fail")
	}

	// No home at all: the same never-fatal degradation, with the reason.
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	if _, err := OpenInstallLog(); err == nil || err.Error() != "cannot resolve the user home directory" {
		t.Fatalf("OpenInstallLog without a home = %v, want the resolution error", err)
	}
}
