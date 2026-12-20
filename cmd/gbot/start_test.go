package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/project"
)

func TestSuccessorArgs(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want []string
	}{
		{"bare start", []string{"start"}, []string{"--daemon"}},
		{"flag after", []string{"start", "-p", "9000"}, []string{"--daemon", "-p", "9000"}},
		{"flag before", []string{"-p", "9000", "start"}, []string{"-p", "9000", "--daemon"}},
		{"no token untouched", []string{"-d", "wechat", "login"}, []string{"-d", "wechat", "login"}},
		{"empty untouched", []string{}, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := successorArgs(tc.args)
			if len(got) != len(tc.want) {
				t.Fatalf("successorArgs(%v) = %v, want %v", tc.args, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("successorArgs(%v) = %v, want %v", tc.args, got, tc.want)
				}
			}
		})
	}
}

func TestRunStart_AlreadyRunning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(project.PIDFile(dir), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		t.Fatal(err)
	}

	// IsProcessAlive alone is not "running" (Windows handle-holders fake it) —
	// the daemon must also answer HTTP. Serve the exact endpoint runStart probes.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/admin/restart" {
			t.Errorf("request path = %q, want /api/admin/restart", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runStart([]string{"start"}, srv.URL, &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0 for an already-running daemon", code)
	}
	want := "already running (PID " + strconv.Itoa(os.Getpid()) + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

func TestRunStart_Supervised(t *testing.T) {
	t.Setenv("GBOT_SUPERVISED", "1")
	var buf bytes.Buffer
	if code := runStart([]string{"start"}, "http://127.0.0.1:1", &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1 in supervised mode", code)
	}
	if buf.String() != "daemon lifecycle is managed by the Android app\n" {
		t.Errorf("output = %q, want the managed-lifecycle sentence", buf.String())
	}
}

// Cold start: the hook stub stands in for the detached spawn (records the
// call, writes the PID file like the booting daemon would), a real
// httptest daemon answers the enrichment GET. Pins the full success path:
// spawn args rewritten to --daemon, exit 0, the `started (PID N, ws addr)`
// line.
func TestRunStart_SpawnAndPoll(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	pidPath := project.PIDFile(dir)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/admin/restart" {
			t.Errorf("enrichment GET path = %q, want /api/admin/restart", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"busy":false,"items":[],"pid":1}`))
	}))
	defer srv.Close()

	var gotExe string
	var gotArgs []string
	prevHook := spawnDetachedHook
	spawnDetachedHook = func(exe string, args, env []string) error {
		gotExe = exe
		gotArgs = args
		return os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o644)
	}
	t.Cleanup(func() { spawnDetachedHook = prevHook })

	var buf bytes.Buffer
	if code := runStart([]string{"start", "-p", "9000"}, srv.URL, &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "started (PID " + strconv.Itoa(os.Getpid()) + ", ws " + strings.TrimPrefix(srv.URL, "http://") + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
	if gotExe == "" {
		t.Error("spawn hook got an empty exe, want os.Executable()")
	}
	if len(gotArgs) != 3 || gotArgs[0] != "--daemon" || gotArgs[1] != "-p" || gotArgs[2] != "9000" {
		t.Errorf("spawn hook args = %v, want [\"--daemon\",\"-p\",\"9000\"]", gotArgs)
	}
}

// The spawn happened but the daemon never came up: timeout must point the
// user at the log file, with a deterministic unreachable base URL (an
// already-closed httptest server).
func TestRunStart_TimeoutPointsAtLog(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Close() // immediately dead: deterministic connection-refused loopback

	oldTotal, oldStep := startPollTotal, startPollStep
	startPollTotal, startPollStep = 25*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { startPollTotal, startPollStep = oldTotal, oldStep })

	spawned := 0
	prevHook := spawnDetachedHook
	spawnDetachedHook = func(exe string, args, env []string) error { spawned++; return nil }
	t.Cleanup(func() { spawnDetachedHook = prevHook })

	var buf bytes.Buffer
	begin := time.Now() // REAL-TIME: the failure must honor the window, not return early
	if code := runStart([]string{"start"}, srv.URL, &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1 for a daemon that never got ready", code)
	}
	if elapsed := time.Since(begin); elapsed < startPollTotal { // REAL-TIME: bounded wait for the readiness window
		t.Errorf("runStart failed after %v, want it to wait out the %v window (an early return flips the poll check)", elapsed, startPollTotal)
	}
	out := buf.String()
	if !strings.Contains(out, "start failed: daemon not ready after") {
		t.Errorf("output = %q, want the start-failed sentence", out)
	}
	if !strings.Contains(out, filepath.Join(dir, "gbot.log")) {
		t.Errorf("output = %q, want the log path %q", out, filepath.Join(dir, "gbot.log"))
	}
	if spawned != 1 {
		t.Errorf("spawn hook called %d times, want exactly 1 (idempotent spawn, no respawn on timeout)", spawned)
	}
}

// Pin: the readiness window is a documented product decision (slow boots
// must not false-fail); the defaults must stay pinned.
func TestPinStartPollDefaults(t *testing.T) {
	if startPollTotal != 10*time.Second {
		t.Errorf("startPollTotal = %v, want 10s", startPollTotal)
	}
	if startPollStep != 250*time.Millisecond {
		t.Errorf("startPollStep = %v, want 250ms", startPollStep)
	}
}

func TestRunStart_ProjectDirError(t *testing.T) {
	t.Setenv("HOME", "")
	var buf bytes.Buffer
	if code := runStart([]string{"start"}, "http://127.0.0.1:1", &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1 when the home dir cannot be resolved", code)
	}
	if !strings.HasPrefix(buf.String(), "Error: ") {
		t.Errorf("output = %q, want an Error line", buf.String())
	}
}

func TestRunStart_ExecutableError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	prev := osExecutable
	osExecutable = func() (string, error) { return "", errors.New("no exe") }
	t.Cleanup(func() { osExecutable = prev })

	var buf bytes.Buffer
	if code := runStart([]string{"start"}, "http://127.0.0.1:1", &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1 when the executable cannot be resolved", code)
	}
	if buf.String() != "Error: no exe\n" {
		t.Errorf("output = %q, want the resolution error", buf.String())
	}
}

// The pid file lands before the wui listener opens on slow boots: HTTP
// failure must still report started, just without the ws suffix.
func TestRunStart_SpawnAndPoll_NoWS(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	prevHook := spawnDetachedHook
	spawnDetachedHook = func(exe string, args, env []string) error {
		return os.WriteFile(project.PIDFile(dir), []byte(strconv.Itoa(os.Getpid())), 0o644)
	}
	t.Cleanup(func() { spawnDetachedHook = prevHook })

	var buf bytes.Buffer
	if code := runStart([]string{"start"}, "http://127.0.0.1:1", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "started (PID " + strconv.Itoa(os.Getpid()) + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q (no ws suffix when the API is unreachable)", buf.String(), want)
	}
}

// A failed detached spawn must abort with exit 1 and the failure sentence —
// the daemon is not running, so falling through to the readiness poll would
// only burn the window before reporting the same thing later.
func TestRunStart_SpawnFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	prevHook := spawnDetachedHook
	spawnDetachedHook = func(exe string, args, env []string) error { return errors.New("setsid failed") }
	t.Cleanup(func() { spawnDetachedHook = prevHook })

	var buf bytes.Buffer
	if code := runStart([]string{"start"}, "http://127.0.0.1:1", &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1 for a failed spawn", code)
	}
	if buf.String() != "failed to spawn daemon: setsid failed\n" {
		t.Errorf("output = %q, want the spawn-failure sentence", buf.String())
	}
}

// A pid file naming a DEAD holder must not read as already-running: the
// spawn must happen (a stale file after a crash is the normal respawn case).
func TestRunStart_DeadPidRespawns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	pidPath := project.PIDFile(dir)
	if err := os.WriteFile(pidPath, []byte("999999999"), 0o644); err != nil {
		t.Fatal(err)
	}

	spawned := 0
	prevHook := spawnDetachedHook
	spawnDetachedHook = func(exe string, args, env []string) error {
		spawned++
		return os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o644)
	}
	t.Cleanup(func() { spawnDetachedHook = prevHook })

	var buf bytes.Buffer
	if code := runStart([]string{"start"}, "http://127.0.0.1:1", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	if spawned != 1 {
		t.Errorf("spawn called %d times, want 1 (a dead holder must respawn)", spawned)
	}
	want := "started (PID " + strconv.Itoa(os.Getpid()) + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

// The poll must check LIVENESS, not just file existence: a pid file that
// never names a live process must run out the window into start-failed.
func TestRunStart_DeadPidNeverReady(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(project.PIDFile(dir), []byte("999999999"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTotal, oldStep := startPollTotal, startPollStep
	startPollTotal, startPollStep = 25*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { startPollTotal, startPollStep = oldTotal, oldStep })

	prevHook := spawnDetachedHook
	spawnDetachedHook = func(exe string, args, env []string) error { return nil }
	t.Cleanup(func() { spawnDetachedHook = prevHook })

	var buf bytes.Buffer
	if code := runStart([]string{"start"}, "http://127.0.0.1:1", &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1; output %q", code, buf.String())
	}
	if !strings.Contains(buf.String(), "start failed") {
		t.Errorf("output = %q, want the start-failed sentence (a dead pid file is not readiness)", buf.String())
	}
}

// The readiness loop must keep CHECKING (a late-booting daemon still
// succeeds) and must PACED between polls (the pause seam fires, so the wait
// is a sleep, not a hot spin).
func TestRunStart_LateReadyPollsInSteps(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	pidPath := project.PIDFile(dir)

	oldTotal, oldStep := startPollTotal, startPollStep
	startPollTotal, startPollStep = 2*time.Second, 25*time.Millisecond
	t.Cleanup(func() { startPollTotal, startPollStep = oldTotal, oldStep })

	prevHook := spawnDetachedHook
	spawnDetachedHook = func(exe string, args, env []string) error { return nil }
	t.Cleanup(func() { spawnDetachedHook = prevHook })

	// The daemon writes its pid file 100ms into the window: only a loop
	// that re-checks across pauses observes it.
	go func() {
		time.Sleep(100 * time.Millisecond) // REAL-TIME: the daemon boots some time after the spawn
		_ = os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o644)
	}()

	pauses := 0
	prevPause := startPollPause
	startPollPause = func(d time.Duration) { pauses++ }
	t.Cleanup(func() { startPollPause = prevPause })

	var buf bytes.Buffer
	if code := runStart([]string{"start"}, "http://127.0.0.1:1", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "started (PID " + strconv.Itoa(os.Getpid()) + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
	if pauses < 2 {
		t.Errorf("poll loop paused %d times, want >= 2 (checks must re-run across paced sleeps, not spin or check once)", pauses)
	}
}

func TestPinStartHTTPTimeout(t *testing.T) {
	if startHTTPTimeout != 2*time.Second {
		t.Errorf("startHTTPTimeout = %v, want 2s", startHTTPTimeout)
	}
}

// The already-running gate needs BOTH signals: IsProcessAlive alone lies on
// Windows (handle holders keep a corpse STILL_ACTIVE). A live pid with no
// HTTP answer is a dying holder — it must NOT read as already running; the
// spawn path takes over and its PID-guard/poll reports the honest outcome.
func TestRunStart_AlivePIDWithoutHTTP_SpawnsInstead(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The holder must be a LIVE process (spawnSleeper): a dead pid fails the
	// plain IsProcessAlive check too, so the old no-arbitration logic would
	// also fall through to spawn and this test could not tell the two apart.
	// With a live holder the arbitration is the ONLY thing standing between
	// "already running" (old logic) and "started" (arbitration + spawn; the
	// successor fail-fasts on the live pid and the poll reports the honest
	// outcome against the file).
	child := spawnSleeper(t)
	if err := os.WriteFile(project.PIDFile(dir), []byte(strconv.Itoa(child.Process.Pid)), 0o644); err != nil {
		t.Fatal(err)
	}
	shrinkStartPoll(t, 60*time.Millisecond, 10*time.Millisecond)

	var buf bytes.Buffer
	// Port 1 refuses everything: the gate must not print "already running",
	// the spawn must happen, and the readiness poll reports against the file.
	if code := runStart([]string{"start"}, "http://127.0.0.1:1", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	if !strings.Contains(buf.String(), "started (PID ") {
		t.Errorf("output = %q, want the started line", buf.String())
	}
	if strings.Contains(buf.String(), "already running") {
		t.Errorf("output = %q, must not claim already running without HTTP", buf.String())
	}
}

func shrinkStartPoll(t *testing.T, total, step time.Duration) {
	t.Helper()
	oldTotal, oldStep := startPollTotal, startPollStep
	startPollTotal, startPollStep = total, step
	t.Cleanup(func() { startPollTotal, startPollStep = oldTotal, oldStep })
}

// pinHereCwd isolates HOME, moves the test into a scratch cwd, and returns
// the cwd's project dir — the --here instance's home.
func pinHereCwd(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	cwd := t.TempDir()
	t.Chdir(cwd)
	dir := project.Dir(cwd)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// hereMeta is the JSON payload the booting here-daemon would write via
// acquirePID, with the port swapped for the test's listener.
func hereMeta(t *testing.T, dir string, pid, port int) {
	t.Helper()
	data := fmt.Sprintf(`{"pid":%d,"port":%d,"here":true}`, pid, port)
	if err := os.WriteFile(project.PIDFile(dir), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Cold here-start end to end: the PID file lands in the CWD's project dir,
// the readiness poll reads the metadata PORT (the enrichment GET hits it and
// the ws suffix proves it), and the spawned successor carries --here.
func TestRunStart_HereSpawnAndPoll(t *testing.T) {
	cwdDir := pinHereCwd(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/admin/restart" {
			t.Errorf("enrichment GET path = %q, want /api/admin/restart", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	port := strings.TrimPrefix(srv.URL, "http://127.0.0.1:")

	var gotArgs []string
	prevHook := spawnDetachedHook
	spawnDetachedHook = func(exe string, args, env []string) error {
		gotArgs = args
		hereMeta(t, cwdDir, os.Getpid(), mustPort(t, port))
		return nil
	}
	t.Cleanup(func() { spawnDetachedHook = prevHook })

	var buf bytes.Buffer
	if code := runStart([]string{"start", "--here", "-p", port}, "http://127.0.0.1:1", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "started (PID " + strconv.Itoa(os.Getpid()) + ", ws 127.0.0.1:" + port + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q (the ws suffix must carry the METADATA port, not the CLI baseURL)", buf.String(), want)
	}
	if strings.Join(gotArgs, " ") != "--daemon --here -p "+port {
		t.Errorf("spawn args = %v, want [--daemon --here -p %s]", gotArgs, port)
	}
	daemonDir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(project.PIDFile(daemonDir)); !os.IsNotExist(err) {
		t.Errorf("PID file appeared in the global daemon dir %s — the here flow leaked there", daemonDir)
	}
}

// The here already-running gate arbitrates on the METADATA port: a live pid
// with a live API on that port reads as already running without a spawn.
func TestRunStart_HereAlreadyRunning(t *testing.T) {
	cwdDir := pinHereCwd(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	port := strings.TrimPrefix(srv.URL, "http://127.0.0.1:")
	hereMeta(t, cwdDir, os.Getpid(), mustPort(t, port))

	spawned := false
	prevHook := spawnDetachedHook
	spawnDetachedHook = func(exe string, args, env []string) error { spawned = true; return nil }
	t.Cleanup(func() { spawnDetachedHook = prevHook })

	var buf bytes.Buffer
	if code := runStart([]string{"start", "--here"}, "http://127.0.0.1:1", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "already running (PID " + strconv.Itoa(os.Getpid()) + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
	if spawned {
		t.Error("spawn happened, want none (the gate must arbitrate on the metadata port)")
	}
}

// A live pid whose METADATA-port API is mute is a dying holder: the spawn
// path must take over (the Windows handle-holder lie), same as the global
// path's arbitration.
func TestRunStart_HereAlivePIDDeadPort_SpawnsInstead(t *testing.T) {
	cwdDir := pinHereCwd(t)
	hereMeta(t, cwdDir, os.Getpid(), 1) // port 1: deterministically refused
	shrinkStartPoll(t, 60*time.Millisecond, 10*time.Millisecond)

	prevHook := spawnDetachedHook
	spawnDetachedHook = func(exe string, args, env []string) error {
		hereMeta(t, cwdDir, os.Getpid(), 1)
		return nil
	}
	t.Cleanup(func() { spawnDetachedHook = prevHook })

	var buf bytes.Buffer
	if code := runStart([]string{"start", "--here"}, "http://127.0.0.1:1", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	if !strings.HasPrefix(buf.String(), "started (PID ") {
		t.Errorf("output = %q, want the started line", buf.String())
	}
}

// A here-instance that never boots points the user at the CWD project dir's
// log — the failure line must not name the global daemon dir.
func TestRunStart_HereTimeoutPointsAtCwdLog(t *testing.T) {
	cwdDir := pinHereCwd(t)
	oldTotal, oldStep := startPollTotal, startPollStep
	startPollTotal, startPollStep = 25*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { startPollTotal, startPollStep = oldTotal, oldStep })

	prevHook := spawnDetachedHook
	spawnDetachedHook = func(exe string, args, env []string) error { return nil }
	t.Cleanup(func() { spawnDetachedHook = prevHook })

	var buf bytes.Buffer
	if code := runStart([]string{"start", "--here"}, "http://127.0.0.1:1", &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1; output %q", code, buf.String())
	}
	if !strings.Contains(buf.String(), filepath.Join(cwdDir, "gbot.log")) {
		t.Errorf("output = %q, want the CWD project dir's log path %q", buf.String(), filepath.Join(cwdDir, "gbot.log"))
	}
}

func TestRunStart_AllUnsupported(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	var buf bytes.Buffer
	if code := runStart([]string{"start", "--all"}, "http://127.0.0.1:1", &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if buf.String() != "Error: --all is not supported for start\n" {
		t.Errorf("output = %q, want the --all refusal", buf.String())
	}
}

func TestRunStart_MutuallyExclusiveScope(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	var buf bytes.Buffer
	if code := runStart([]string{"start", "--here", "--all"}, "http://127.0.0.1:1", &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if buf.String() != "Error: --here and --all are mutually exclusive\n" {
		t.Errorf("output = %q, want the mutual-exclusion refusal", buf.String())
	}
}

// mustPort parses a host:port's numeric part for metadata fixtures.
func mustPort(t *testing.T, port string) int {
	t.Helper()
	n, err := strconv.Atoi(port)
	if err != nil || n <= 0 {
		t.Fatalf("port %q is not a positive number", port)
	}
	return n
}

// A legacy bare-int PID file (port unknown) polls ready and reports started
// without a ws suffix — the here flow reads every metadata format.
func TestRunStart_HereLegacyPidFile(t *testing.T) {
	cwdDir := pinHereCwd(t)
	shrinkStartPoll(t, 60*time.Millisecond, 10*time.Millisecond)

	prevHook := spawnDetachedHook
	spawnDetachedHook = func(exe string, args, env []string) error {
		return os.WriteFile(project.PIDFile(cwdDir), []byte(strconv.Itoa(os.Getpid())), 0o644)
	}
	t.Cleanup(func() { spawnDetachedHook = prevHook })

	var buf bytes.Buffer
	if code := runStart([]string{"start", "--here"}, "http://127.0.0.1:1", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "started (PID " + strconv.Itoa(os.Getpid()) + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q (legacy metadata has no port, so no ws suffix)", buf.String(), want)
	}
}
