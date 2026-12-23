package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/project"
	"github.com/liuy/gbot/pkg/testproc"
)

func TestRunStop_NotRunning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("missing pid file", func(t *testing.T) {
		var buf bytes.Buffer
		if code := runStop(nil, "http://127.0.0.1:1", &buf, runtime.GOOS); code != 0 {
			t.Fatalf("exit code = %d, want 0 for a stopped daemon", code)
		}
		if buf.String() != "not running\n" {
			t.Errorf("output = %q, want \"not running\"", buf.String())
		}
	})
	t.Run("dead pid in file", func(t *testing.T) {
		if err := os.WriteFile(project.PIDFile(dir), []byte("999999999"), 0o644); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if code := runStop(nil, "http://127.0.0.1:1", &buf, runtime.GOOS); code != 0 {
			t.Fatalf("exit code = %d, want 0 for a stale pid file", code)
		}
		if buf.String() != "not running\n" {
			t.Errorf("output = %q, want \"not running\"", buf.String())
		}
	})
}

// The happy HTTP path: the daemon answers 202 and removes its own PID file
// (pidCleanup) — the release poll observes exactly what the real daemon does.
func TestRunStop_HTTPPath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	child := spawnSleeper(t)
	pidPath := project.PIDFile(dir)
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(child.Process.Pid)), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/admin/shutdown" {
			t.Errorf("request path = %q, want /api/admin/shutdown", r.URL.Path)
		}
		// pidCleanup (file gone) and the exit (process dead), in the real
		// daemon's order. The Wait matters: an unreaped killed child is a
		// zombie and kill(pid, 0) still succeeds, while a real daemon is
		// re-parented to init, which reaps it — the Wait plays init here.
		if err := os.Remove(pidPath); err != nil {
			t.Errorf("handler pidCleanup: %v", err)
		}
		_ = child.Process.Kill()
		_, _ = child.Process.Wait()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runStop(nil, srv.URL, &buf, runtime.GOOS); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "stopped (was PID " + strconv.Itoa(child.Process.Pid) + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

// spawnTrapChild starts a real sh that ignores TERM (trap installed before
// anything else) and blocks in wait; its inner `sleep 30` inherits the
// ignored TERM, so the ladder's TERM is a no-op for the whole tree and only
// the KILL lands. The sh pid is returned only AFTER the trap is provably
// installed (the sleep published its pid), so an early-TERM flake cannot
// fake the test green. Cleanup kills the sh AND the orphaned inner sleep
// (the KILL hits only the sh pid).
func spawnTrapChild(t *testing.T) int {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skipf("real TERM/KILL ladder semantics are unix-only, host is %s", runtime.GOOS)
	}
	sleepPidPath := filepath.Join(t.TempDir(), "sleep.pid")
	cmd := exec.Command("sh", "-c", fmt.Sprintf(`trap "" TERM; sleep 30 & echo $! > %s; wait`, sleepPidPath))
	if err := testproc.Start(cmd); err != nil {
		t.Skipf("cannot spawn sh: %v", err)
	}
	done := make(chan struct{})
	// Reap concurrently: an unreaped zombie still counts alive for
	// IsProcessAlive and would defeat the release poll.
	go func() { _, _ = cmd.Process.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
		if data, err := os.ReadFile(sleepPidPath); err == nil {
			if sp, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				if p, err := os.FindProcess(sp); err == nil {
					_ = p.Kill()
				}
			}
		}
	})

	deadline := time.Now().Add(2 * time.Second) // REAL-TIME: bounded wait for the trap install
	for {                                       // REAL-TIME: bounded poll
		if _, err := os.Stat(sleepPidPath); err == nil {
			break
		}
		if time.Now().After(deadline) { // REAL-TIME
			t.Fatal("trap child never installed its handler")
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
	return cmd.Process.Pid
}

// spawnSleeper starts a real child the test can kill. The release poll now
// completes on "process is dead", so the simulated daemon must be ALIVE when
// runStop reads the PID file and DEAD when it polls — the exact sequence of
// a real shutdown (pidCleanup, then exit). The deadPID self-reexec trick
// cannot express that: a pid that is dead at file-read time is rejected by
// runStop's not-running gate before any poll happens.
func spawnSleeper(t *testing.T) *exec.Cmd {
	t.Helper()
	c := exec.Command("sleep", "30")
	if runtime.GOOS == "windows" {
		c = exec.Command("cmd", "/c", "ping", "-n", "30", "127.0.0.1", ">nul")
	}
	if err := testproc.Start(c); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = c.Process.Kill()
		_, _ = c.Process.Wait()
	})
	return c
}

func pinStopDir(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func shrinkStopPoll(t *testing.T, total, step time.Duration) {
	t.Helper()
	oldTotal, oldStep := stopPollTotal, stopPollStep
	stopPollTotal, stopPollStep = total, step
	t.Cleanup(func() { stopPollTotal, stopPollStep = oldTotal, oldStep })
}

// Acked but wedged, unix: the 202 answers but the lock never releases, so
// the ladder must run for real — TERM bounces off the trap, KILL lands, and
// the daemon reports stopped.
func TestRunStop_AckedButWedged_UnixLadder(t *testing.T) {
	dir := pinStopDir(t)
	childPID := spawnTrapChild(t)
	if err := os.WriteFile(project.PIDFile(dir), []byte(strconv.Itoa(childPID)), 0o644); err != nil {
		t.Fatal(err)
	}
	shrinkStopPoll(t, 300*time.Millisecond, 20*time.Millisecond)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted) // acks but removes nothing: wedged
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runStop(nil, srv.URL, &buf, "linux"); code != 0 {
		t.Fatalf("exit code = %d, want 0 after the ladder killed the wedged daemon; output %q", code, buf.String())
	}
	want := "stopped (was PID " + strconv.Itoa(childPID) + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

// Same wedged state, but the signal seam is a no-op: neither TERM nor KILL
// can land, so both ladder stages time out and the failure line names the
// surviving pid.
func TestRunStop_AckedButWedged_LadderIneffective(t *testing.T) {
	dir := pinStopDir(t)
	childPID := spawnTrapChild(t)
	if err := os.WriteFile(project.PIDFile(dir), []byte(strconv.Itoa(childPID)), 0o644); err != nil {
		t.Fatal(err)
	}
	shrinkStopPoll(t, 150*time.Millisecond, 20*time.Millisecond)

	prevSignal := signalDaemon
	signalDaemon = func(pid int, force bool) error { return nil }
	t.Cleanup(func() { signalDaemon = prevSignal })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runStop(nil, srv.URL, &buf, "linux"); code != 1 {
		t.Fatalf("exit code = %d, want 1 when neither stop stage can release the lock; output %q", code, buf.String())
	}
	want := "failed to stop daemon (PID " + strconv.Itoa(childPID) + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

// stubTaskkillFails pins the taskkill seam to a failed rescue: the windows
// fallback would otherwise really exec taskkill (on a windows host: against
// the test's own pid), and a failed rescue is exactly the state whose error
// lines these tests pin.
func stubTaskkillFails(t *testing.T) {
	t.Helper()
	prev := taskkillDaemon
	taskkillDaemon = func(int) error { return errors.New("taskkill unavailable") }
	t.Cleanup(func() { taskkillDaemon = prev })
}

// Windows is HTTP-only: an unreachable daemon is a hard failure, no ladder.
func TestRunStop_WindowsUnreachable(t *testing.T) {
	dir := pinStopDir(t)
	if err := os.WriteFile(project.PIDFile(dir), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		t.Fatal(err)
	}
	shrinkStopPoll(t, 20*time.Millisecond, 5*time.Millisecond)
	stubTaskkillFails(t)

	var buf bytes.Buffer
	if code := runStop(nil, "http://127.0.0.1:1", &buf, "windows"); code != 1 {
		t.Fatalf("exit code = %d, want 1 for an unreachable daemon on windows", code)
	}
	if !strings.HasPrefix(buf.String(), "cannot reach daemon (PID "+strconv.Itoa(os.Getpid())+"): ") {
		t.Errorf("output = %q, want the cannot-reach line with the pid", buf.String())
	}
}

func TestRunStop_Supervised(t *testing.T) {
	// HOME is pinned so a gate-disabling mutant cannot fall through to the
	// REAL daemon's pid file and signal it — the gate must be the only
	// thing standing between supervised mode and the stop machinery.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "1")
	var buf bytes.Buffer
	if code := runStop(nil, "http://127.0.0.1:1", &buf, runtime.GOOS); code != 1 {
		t.Fatalf("exit code = %d, want 1 in supervised mode", code)
	}
	if buf.String() != "daemon lifecycle is managed by the Android app\n" {
		t.Errorf("output = %q, want the managed-lifecycle sentence", buf.String())
	}
}

func TestPinStopPollDefaults(t *testing.T) {
	if stopPollTotal != 10*time.Second {
		t.Errorf("stopPollTotal = %v, want 10s", stopPollTotal)
	}
	if stopPollStep != 250*time.Millisecond {
		t.Errorf("stopPollStep = %v, want 250ms", stopPollStep)
	}
}

func TestRunStop_ProjectDirError(t *testing.T) {
	t.Setenv("HOME", "")
	var buf bytes.Buffer
	if code := runStop(nil, "http://127.0.0.1:1", &buf, runtime.GOOS); code != 1 {
		t.Fatalf("exit code = %d, want 1 when the home dir cannot be resolved", code)
	}
	if !strings.HasPrefix(buf.String(), "Error: ") {
		t.Errorf("output = %q, want an Error line", buf.String())
	}
}

// Windows is HTTP-only in every path, including an acknowledged 202 whose
// daemon never releases: no ladder exists to fall back on.
func TestRunStop_WindowsTimeout(t *testing.T) {
	dir := pinStopDir(t)
	if err := os.WriteFile(project.PIDFile(dir), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		t.Fatal(err)
	}
	shrinkStopPoll(t, 150*time.Millisecond, 20*time.Millisecond)
	stubTaskkillFails(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted) // acks but never releases
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runStop(nil, srv.URL, &buf, "windows"); code != 1 {
		t.Fatalf("exit code = %d, want 1 for a wedged daemon on windows", code)
	}
	want := "stop timed out: daemon (PID " + strconv.Itoa(os.Getpid()) + ") still running\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

// A pre-shutdown-endpoint daemon answers 404: the transport-level "no
// trigger" reading sends the unix ladder, whose TERM releases a graceful
// daemon (file removed simulates the graceful exit's pidCleanup). The
// signal seam is a no-op — a real TERM here would hit the sleeper child we spawned.
func TestRunStop_OldDaemon404_LadderReleases(t *testing.T) {
	dir := pinStopDir(t)
	child := spawnSleeper(t)
	pidPath := project.PIDFile(dir)
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(child.Process.Pid)), 0o644); err != nil {
		t.Fatal(err)
	}
	shrinkStopPoll(t, 300*time.Millisecond, 20*time.Millisecond)

	prevSignal := signalDaemon
	signalDaemon = func(pid int, force bool) error { return nil }
	t.Cleanup(func() { signalDaemon = prevSignal })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r) // an old daemon has no shutdown endpoint
		// pidCleanup then exit, in the real order — with the Wait so the
		// killed child is reaped (zombies keep kill(pid, 0) succeeding).
		if err := os.Remove(pidPath); err != nil {
			t.Errorf("release: %v", err)
		}
		_ = child.Process.Kill()
		_, _ = child.Process.Wait()
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runStop(nil, srv.URL, &buf, "linux"); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "stopped (was PID " + strconv.Itoa(child.Process.Pid) + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

func TestPinStopHTTPTimeout(t *testing.T) {
	if stopHTTPTimeout != 10*time.Second {
		t.Errorf("stopHTTPTimeout = %v, want 10s", stopHTTPTimeout)
	}
}

// A non-202 from the endpoint (an old daemon's 404) is "unreachable", not
// "acknowledged": windows must report cannot-reach, never fall into the
// release poll that would misreport a stop timed out.
func TestRunStop_WindowsOldDaemon404(t *testing.T) {
	dir := pinStopDir(t)
	if err := os.WriteFile(project.PIDFile(dir), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		t.Fatal(err)
	}
	shrinkStopPoll(t, 150*time.Millisecond, 20*time.Millisecond)
	stubTaskkillFails(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runStop(nil, srv.URL, &buf, "windows"); code != 1 {
		t.Fatalf("exit code = %d, want 1; output %q", code, buf.String())
	}
	if !strings.HasPrefix(buf.String(), "cannot reach daemon (PID "+strconv.Itoa(os.Getpid())+"): ") {
		t.Errorf("output = %q, want the cannot-reach line (a non-202 is unreachable, not an ack)", buf.String())
	}
}

// The process-death completion semantics must be falsifiable: a handler that
// removes the PID file but leaves the process ALIVE must NOT read as
// "stopped" — the old file-gone logic passed exactly this shape, and the
// win11 guest chain died for it (stop returned, start misread the corpse as
// already running, nothing spawned).
func TestRunStop_FileGoneButProcessAlive_TimesOut(t *testing.T) {
	dir := pinStopDir(t)
	child := spawnSleeper(t)
	if err := os.WriteFile(project.PIDFile(dir), []byte(strconv.Itoa(child.Process.Pid)), 0o644); err != nil {
		t.Fatal(err)
	}
	shrinkStopPoll(t, 150*time.Millisecond, 20*time.Millisecond)
	stubTaskkillFails(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := os.Remove(project.PIDFile(dir)); err != nil {
			t.Errorf("handler pidCleanup: %v", err)
		}
		// No kill: the daemon stays alive after removing its lock — the
		// exact post-pidCleanup/pre-exit window the semantics pin.
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runStop(nil, srv.URL, &buf, "windows"); code != 1 {
		t.Fatalf("exit code = %d, want 1; output %q", code, buf.String())
	}
	if !strings.Contains(buf.String(), "still running") {
		t.Errorf("output = %q, want the still-running timeout line", buf.String())
	}
}

// mkScanInstance plants an instance metadata file under the scan root and
// returns its slug — the --all fixtures.
func mkScanInstance(t *testing.T, slug string, content string) string {
	t.Helper()
	home := os.Getenv("HOME")
	dir := filepath.Join(home, ".gbot", "projects", slug)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(project.PIDFile(dir), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return slug
}

// stop --here must POST the shutdown to the INSTANCE's metadata port, never
// to the CLI's baseURL (that would stop the wrong instance). The baseURL is
// a deliberately dead address, the signal seam is a no-op — only a correctly
// targeted shutdown POST (whose handler releases the process) can reach
// "stopped".
func TestRunStop_HereTargetsInstancePort(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("the no-op signal seam assertion is unix-only, host is %s", runtime.GOOS)
	}
	dir := pinHereCwd(t)
	child := spawnSleeper(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/admin/shutdown" {
			t.Errorf("shutdown path = %q, want /api/admin/shutdown (the POST must target the instance port)", r.URL.Path)
		}
		if err := os.Remove(project.PIDFile(dir)); err != nil {
			t.Errorf("handler pidCleanup: %v", err)
		}
		_ = child.Process.Kill()
		_, _ = child.Process.Wait()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	hereMeta(t, dir, child.Process.Pid, mustPort(t, port))
	shrinkStopPoll(t, 300*time.Millisecond, 20*time.Millisecond)

	prevSignal := signalDaemon
	signalDaemon = func(pid int, force bool) error { return nil }
	t.Cleanup(func() { signalDaemon = prevSignal })

	var buf bytes.Buffer
	// runStop args carry the here scope; baseURL points at a dead address.
	if code := runStop([]string{"stop", "--here"}, "http://127.0.0.1:1", &buf, "linux"); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "stopped (was PID " + strconv.Itoa(child.Process.Pid) + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

// A here instance with legacy bare-int metadata has no port: the CLI must go
// straight to the platform fallback and NEVER probe the global baseURL —
// a POST there would stop the global daemon instead.
func TestRunStop_HereLegacyNoPort_NeverTouchesBaseURL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("the no-op signal seam assertion is unix-only, host is %s", runtime.GOOS)
	}
	dir := pinHereCwd(t)
	child := spawnSleeper(t)
	if err := os.WriteFile(project.PIDFile(dir), []byte(strconv.Itoa(child.Process.Pid)), 0o644); err != nil {
		t.Fatal(err)
	}
	shrinkStopPoll(t, 150*time.Millisecond, 20*time.Millisecond)

	prevSignal := signalDaemon
	signalDaemon = func(pid int, force bool) error { return nil }
	t.Cleanup(func() { signalDaemon = prevSignal })

	provoked := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provoked = true
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runStop([]string{"stop", "--here"}, srv.URL, &buf, "linux"); code != 1 {
		t.Fatalf("exit code = %d, want 1 (the no-op ladder cannot release); output %q", code, buf.String())
	}
	if provoked {
		t.Error("baseURL was probed — a legacy here instance must go straight to the fallback, not POST to the global daemon")
	}
	want := "failed to stop daemon (PID " + strconv.Itoa(child.Process.Pid) + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

// stop --all: two live instances both release, one line each, exit 0.
func TestRunStop_All_TwoLiveInstances(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("the unix ladder is the release mechanism here, host is %s", runtime.GOOS)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	a, b := spawnSleeper(t), spawnSleeper(t)
	mkScanInstance(t, "inst-a", fmt.Sprintf(`{"pid":%d,"port":0,"here":true}`, a.Process.Pid))
	mkScanInstance(t, "inst-b", fmt.Sprintf(`{"pid":%d,"port":0,"here":false}`, b.Process.Pid))
	shrinkStopPoll(t, 300*time.Millisecond, 20*time.Millisecond)

	// The signal seam kills AND reaps: an unreaped killed child is a zombie,
	// and zombies still count alive for the release poll.
	kills := map[int]*exec.Cmd{a.Process.Pid: a, b.Process.Pid: b}
	prevSignal := signalDaemon
	signalDaemon = func(pid int, force bool) error {
		c, ok := kills[pid]
		if !ok {
			t.Errorf("signal to unexpected pid %d, want one of the instance pids", pid)
			return nil
		}
		_ = c.Process.Kill()
		_, _ = c.Process.Wait()
		return nil
	}
	t.Cleanup(func() { signalDaemon = prevSignal })

	var buf bytes.Buffer
	if code := runStop([]string{"stop", "--all"}, "http://127.0.0.1:1", &buf, "linux"); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "stopped (was PID " + strconv.Itoa(a.Process.Pid) + ") [inst-a]\n" +
		"stopped (was PID " + strconv.Itoa(b.Process.Pid) + ") [inst-b]\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q (sorted by slug, one line per instance)", buf.String(), want)
	}
}

// stop --all with one wedged instance: its line says failed, and the exit
// code is 1 — "all stopped" must mean ALL.
func TestRunStop_All_WedgedExitsOne(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("the unix ladder is the release mechanism here, host is %s", runtime.GOOS)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	wedged := spawnTrapChild(t)
	mkScanInstance(t, "inst-wedged", strconv.Itoa(wedged))
	shrinkStopPoll(t, 150*time.Millisecond, 20*time.Millisecond)

	prevSignal := signalDaemon
	signalDaemon = func(pid int, force bool) error { return nil }
	t.Cleanup(func() { signalDaemon = prevSignal })

	var buf bytes.Buffer
	if code := runStop([]string{"stop", "--all"}, "http://127.0.0.1:1", &buf, "linux"); code != 1 {
		t.Fatalf("exit code = %d, want 1; output %q", code, buf.String())
	}
	want := "failed: daemon (PID " + strconv.Itoa(wedged) + ") still running [inst-wedged]\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

func TestRunStop_All_NoneRunning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	var buf bytes.Buffer
	if code := runStop([]string{"stop", "--all"}, "http://127.0.0.1:1", &buf, runtime.GOOS); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if buf.String() != "no running instances\n" {
		t.Errorf("output = %q, want \"no running instances\"", buf.String())
	}
}

// On the windows path the --all chain's fallback is the taskkill rescue: the
// endpoint acks but never releases, the seam-killed process releases, and
// the row reports stopped. Seam-driven so linux runs it.
func TestRunStop_All_TaskkillRescueOnWindowsPath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	child := spawnSleeper(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted) // acks but never releases
	}))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	mkScanInstance(t, "inst-wk", fmt.Sprintf(`{"pid":%d,"port":%d,"here":true}`, child.Process.Pid, mustPort(t, port)))
	shrinkStopPoll(t, 100*time.Millisecond, 20*time.Millisecond)

	prevTaskkill := taskkillDaemon
	taskkillDaemon = func(pid int) error {
		if pid != child.Process.Pid {
			t.Errorf("taskkill pid = %d, want the instance pid %d", pid, child.Process.Pid)
		}
		_ = child.Process.Kill()
		_, _ = child.Process.Wait()
		return nil
	}
	t.Cleanup(func() { taskkillDaemon = prevTaskkill })

	var buf bytes.Buffer
	if code := runStop([]string{"stop", "--all"}, "http://127.0.0.1:1", &buf, "windows"); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "stopped (was PID " + strconv.Itoa(child.Process.Pid) + ") [inst-wk]\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

// taskkillRelease is seam-driven on linux: a landing kill releases (true), a
// taskkill error is a failed rescue (false without a window), and a surviving
// process burns the window into false.
func TestTaskkillRelease_SeamDriven(t *testing.T) {
	t.Run("landing kill releases", func(t *testing.T) {
		child := spawnSleeper(t)
		prev := taskkillDaemon
		taskkillDaemon = func(int) error {
			_ = child.Process.Kill()
			_, _ = child.Process.Wait()
			return nil
		}
		t.Cleanup(func() { taskkillDaemon = prev })
		if !taskkillRelease(child.Process.Pid) {
			t.Error("taskkillRelease = false after a landing kill, want true")
		}
	})
	t.Run("taskkill error is a failed rescue", func(t *testing.T) {
		prev := taskkillDaemon
		taskkillDaemon = func(int) error { return errors.New("access denied") }
		t.Cleanup(func() { taskkillDaemon = prev })
		if taskkillRelease(os.Getpid()) {
			t.Error("taskkillRelease = true with the seam erroring, want false")
		}
	})
	t.Run("surviving process burns the window", func(t *testing.T) {
		shrinkStopPoll(t, 30*time.Millisecond, 5*time.Millisecond)
		prev := taskkillDaemon
		taskkillDaemon = func(int) error { return nil }
		t.Cleanup(func() { taskkillDaemon = prev })
		if taskkillRelease(os.Getpid()) {
			t.Error("taskkillRelease = true for a live own pid, want false")
		}
	})
}
