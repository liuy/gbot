package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRestartBaseURL(t *testing.T) {
	t.Setenv("GBOT_WS_ADDR", "")
	if got := restartBaseURL("18765"); got != "http://127.0.0.1:18765" {
		t.Errorf("restartBaseURL(18765) = %q, want http://127.0.0.1:18765", got)
	}
	t.Setenv("GBOT_WS_ADDR", "127.0.0.1:9999")
	if got := restartBaseURL("18765"); got != "http://127.0.0.1:9999" {
		t.Errorf("with GBOT_WS_ADDR = %q, want http://127.0.0.1:9999", got)
	}
	t.Setenv("GBOT_WS_ADDR", "http://10.0.0.5:8765")
	if got := restartBaseURL("18765"); got != "http://10.0.0.5:8765" {
		t.Errorf("with scheme already present = %q, want unchanged", got)
	}
}

// Degenerate GBOT_WS_ADDR values (shorter than a scheme prefix, no port)
// must resolve without panicking — the scheme detection is prefix-based
// today, and this test keeps it that way under any future refactor.
func TestRestartBaseURL_ShortAddrNoPanic(t *testing.T) {
	t.Setenv("GBOT_WS_ADDR", "x.io:80")
	if got := restartBaseURL("18765"); got != "http://x.io:80" {
		t.Errorf("restartBaseURL(18765) = %q, want http://x.io:80", got)
	}
}

func TestRunRestart_202(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/admin/restart" {
			t.Errorf("request = %s %s, want POST /api/admin/restart", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"status":"upgrading"}`))
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runRestart(nil, srv.URL, &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0 for 202", code)
	}
	if !strings.Contains(buf.String(), "Upgrading") {
		t.Errorf("output = %q, want it to contain \"Upgrading\"", buf.String())
	}
}

func TestRunRestart_409Busy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"busy":true,"items":[` +
			`{"kind":"query","engine":"Main","engineId":"main","session":"debugging","detail":"fix the scanner bug"},` +
			`{"kind":"job","engine":"Side","engineId":"side","session":"","detail":"npm run build"}]}`))
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runRestart(nil, srv.URL, &buf); code != 2 {
		t.Fatalf("exit code = %d, want 2 for 409", code)
	}
	out := buf.String()
	if !strings.Contains(out, "Restart deferred — 2 active:") {
		t.Errorf("output = %q, want summary line with count 2", out)
	}
	if !strings.Contains(out, "- [query] Main (debugging): fix the scanner bug") {
		t.Errorf("output = %q, want query line with engine, session, detail", out)
	}
	if !strings.Contains(out, "- [job] Side: npm run build") {
		t.Errorf("output = %q, want job line with engine and command", out)
	}
}

func TestRunRestart_501(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = w.Write([]byte(`{"error":"restart not supported on this platform"}`))
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runRestart(nil, srv.URL, &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1 for 501", code)
	}
	if !strings.Contains(buf.String(), "restart not supported on this platform") {
		t.Errorf("output = %q, want platform message", buf.String())
	}
}

// TestRunRestart_501CodedRefusalMessage pins the CLI half of the refusal
// contract: the 501 body's human message must print, not the generic
// platform default (the wui gets the code for i18n; the CLI gets words).
func TestRunRestart_501CodedRefusalMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = w.Write([]byte(`{"error":"TUI mode cannot hot-restart — exit and start the new binary manually","reason":"tui_mode"}`))
	}))
	defer srv.Close()
	var buf bytes.Buffer
	if code := runRestart(nil, srv.URL, &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1 for 501", code)
	}
	if !strings.Contains(buf.String(), "TUI mode cannot hot-restart") {
		t.Errorf("output = %q, want the server's refusal sentence", buf.String())
	}
	if strings.Contains(buf.String(), "not supported on this platform") {
		t.Errorf("output = %q, generic default must not mask the specific refusal", buf.String())
	}
}

func TestRunRestart_Unreachable(t *testing.T) {
	var buf bytes.Buffer
	if code := runRestart(nil, "http://127.0.0.1:1", &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1 for unreachable daemon", code)
	}
	if !strings.Contains(buf.String(), "cannot reach gbot daemon at http://127.0.0.1:1") {
		t.Errorf("output = %q, want \"cannot reach\" with the URL", buf.String())
	}
}

func TestRunRestart_OtherStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runRestart(nil, srv.URL, &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1 for unexpected status", code)
	}
	if !strings.Contains(buf.String(), "unexpected status 500") {
		t.Errorf("output = %q, want \"unexpected status 500\"", buf.String())
	}
}

// restartHere records the successor spawn via the seam; the fixture pre-seeds
// the cwd metadata and the hook writes the successor's own metadata so the
// readiness poll succeeds.
func stubRestartSpawn(t *testing.T, cwdDir string, successorPort int) *[]string {
	t.Helper()
	var gotArgs []string
	prevHook := spawnDetachedHook
	spawnDetachedHook = func(exe string, args, env []string) error {
		gotArgs = args
		hereMeta(t, cwdDir, os.Getpid(), successorPort)
		return nil
	}
	t.Cleanup(func() { spawnDetachedHook = prevHook })
	return &gotArgs
}

// restart --here without -p REUSES the instance's original port: the live
// instance is stopped first (metadata captured before the dying daemon
// removes the file), and the successor's argv carries the reused port.
func TestRunRestart_HerePortReuse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("the signal seam kill is the release mechanism here, host is %s", runtime.GOOS)
	}
	cwdDir := pinHereCwd(t)
	old := os.Getenv("GBOT_WS_ADDR")
	t.Setenv("GBOT_WS_ADDR", "")
	defer func() { _ = os.Setenv("GBOT_WS_ADDR", old) }()

	child := spawnSleeper(t)
	hereMeta(t, cwdDir, child.Process.Pid, 9412)
	shrinkStopPoll(t, 300*time.Millisecond, 20*time.Millisecond)

	// The ladder's TERM must land (kill + reap) for the stop stage to clear.
	prevSignal := signalDaemon
	signalDaemon = func(pid int, force bool) error {
		if pid != child.Process.Pid {
			t.Errorf("signal pid = %d, want the instance pid %d", pid, child.Process.Pid)
			return nil
		}
		_ = child.Process.Kill()
		_, _ = child.Process.Wait()
		return nil
	}
	t.Cleanup(func() { signalDaemon = prevSignal })

	gotArgs := stubRestartSpawn(t, cwdDir, 9412)

	var buf bytes.Buffer
	if code := runRestart([]string{"restart", "--here"}, "http://127.0.0.1:1", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	if strings.Join(*gotArgs, " ") != "--daemon --here -p 9412" {
		t.Errorf("spawn args = %v, want [--daemon --here -p 9412] (the reused port)", *gotArgs)
	}
	want := "started (PID " + strconv.Itoa(os.Getpid()) + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q (port 9412 is unbound, so no ws suffix)", buf.String(), want)
	}
}

// restart --here -p NEW overrides the stored port.
func TestRunRestart_HerePortOverride(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("the signal seam kill is the release mechanism here, host is %s", runtime.GOOS)
	}
	cwdDir := pinHereCwd(t)
	child := spawnSleeper(t)
	hereMeta(t, cwdDir, child.Process.Pid, 9412)
	shrinkStopPoll(t, 300*time.Millisecond, 20*time.Millisecond)

	prevSignal := signalDaemon
	signalDaemon = func(pid int, force bool) error {
		_ = child.Process.Kill()
		_, _ = child.Process.Wait()
		return nil
	}
	t.Cleanup(func() { signalDaemon = prevSignal })

	gotArgs := stubRestartSpawn(t, cwdDir, 7777)

	var buf bytes.Buffer
	if code := runRestart([]string{"restart", "--here", "-p", "7777"}, "http://127.0.0.1:1", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	if strings.Join(*gotArgs, " ") != "--daemon --here -p 7777" {
		t.Errorf("spawn args = %v, want [--daemon --here -p 7777] (the -p override)", *gotArgs)
	}
}

// A STALE (dead-instance) metadata file still carries the port: restart
// --here without -p reuses it and never needs a stop stage.
func TestRunRestart_HereStaleInstanceReusesPort(t *testing.T) {
	cwdDir := pinHereCwd(t)
	hereMeta(t, cwdDir, 999999999, 9412)
	shrinkStartPoll(t, 60*time.Millisecond, 10*time.Millisecond)

	stopped := false
	prevSignal := signalDaemon
	signalDaemon = func(pid int, force bool) error { stopped = true; return nil }
	t.Cleanup(func() { signalDaemon = prevSignal })

	gotArgs := stubRestartSpawn(t, cwdDir, 9412)

	var buf bytes.Buffer
	if code := runRestart([]string{"restart", "--here"}, "http://127.0.0.1:1", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	if stopped {
		t.Error("a stop stage ran for a dead instance, want none")
	}
	if strings.Join(*gotArgs, " ") != "--daemon --here -p 9412" {
		t.Errorf("spawn args = %v, want [--daemon --here -p 9412] (stale metadata port)", *gotArgs)
	}
}

// No metadata at all: the successor spawns with the here marker only, letting
// parseFlags take the default port.
func TestRunRestart_HereNoMetadataNoPort(t *testing.T) {
	cwdDir := pinHereCwd(t)
	shrinkStartPoll(t, 60*time.Millisecond, 10*time.Millisecond)

	gotArgs := stubRestartSpawn(t, cwdDir, 8765)

	var buf bytes.Buffer
	if code := runRestart([]string{"restart", "--here"}, "http://127.0.0.1:1", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	if strings.Join(*gotArgs, " ") != "--daemon --here" {
		t.Errorf("spawn args = %v, want [--daemon --here] (no -p without a stored port)", *gotArgs)
	}
}

// A wedged instance fails the restart before any spawn: the stop stage must
// clear, or the successor would boot beside the dying predecessor.
func TestRunRestart_HereStopFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("the signal seam assertion is unix-only, host is %s", runtime.GOOS)
	}
	cwdDir := pinHereCwd(t)
	child := spawnSleeper(t)
	hereMeta(t, cwdDir, child.Process.Pid, 9412)
	shrinkStopPoll(t, 150*time.Millisecond, 20*time.Millisecond)

	prevSignal := signalDaemon
	signalDaemon = func(pid int, force bool) error { return nil }
	t.Cleanup(func() { signalDaemon = prevSignal })

	spawned := false
	prevHook := spawnDetachedHook
	spawnDetachedHook = func(exe string, args, env []string) error { spawned = true; return nil }
	t.Cleanup(func() { spawnDetachedHook = prevHook })

	var buf bytes.Buffer
	if code := runRestart([]string{"restart", "--here"}, "http://127.0.0.1:1", &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1; output %q", code, buf.String())
	}
	if spawned {
		t.Error("spawn happened despite the failed stop stage, want none")
	}
	want := "failed to stop daemon (PID " + strconv.Itoa(child.Process.Pid) + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

func TestRunRestart_AllUnsupported(t *testing.T) {
	var buf bytes.Buffer
	if code := runRestart([]string{"restart", "--all"}, "http://127.0.0.1:1", &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if buf.String() != "Error: --all is not supported for restart\n" {
		t.Errorf("output = %q, want the --all refusal", buf.String())
	}
}

func TestRunRestart_MutuallyExclusiveScope(t *testing.T) {
	var buf bytes.Buffer
	if code := runRestart([]string{"restart", "--here", "--all"}, "http://127.0.0.1:1", &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if buf.String() != "Error: --here and --all are mutually exclusive\n" {
		t.Errorf("output = %q, want the mutual-exclusion refusal", buf.String())
	}
}
