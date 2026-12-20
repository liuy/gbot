package app

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/liuy/gbot/pkg/project"
)

func TestAcquirePID_Success(t *testing.T) {
	projectDir := t.TempDir()
	cleanup, err := acquirePID(projectDir, 9412, true, false)
	if err != nil {
		t.Fatalf("acquirePID failed: %v", err)
	}
	defer cleanup()

	data, err := os.ReadFile(project.PIDFile(projectDir))
	if err != nil {
		t.Fatalf("PID file not created: %v", err)
	}
	meta, ok := parseInstanceMeta(data)
	if !ok {
		t.Fatalf("PID file %q unparseable as instance metadata", string(data))
	}
	if meta.PID != os.Getpid() {
		t.Errorf("PID = %d, want %d", meta.PID, os.Getpid())
	}
	if meta.Port != 9412 {
		t.Errorf("Port = %d, want 9412 (the recorded port is what restart --here reuses)", meta.Port)
	}
	if !meta.Here {
		t.Error("Here = false, want true (the here marker rides the same metadata file)")
	}
}

// The metadata parse must read every format the file can hold: the JSON
// writer's output, the legacy bare-int (staggered upgrades), and refuse
// garbage and pid-less JSON.
func TestParseInstanceMeta(t *testing.T) {
	meta, ok := parseInstanceMeta([]byte("424242\n"))
	if !ok || meta.PID != 424242 || meta.Port != 0 || meta.Here {
		t.Errorf("legacy bare-int = (%+v, %v), want ({424242 0 false}, true)", meta, ok)
	}
	meta, ok = parseInstanceMeta([]byte(`{"pid":7,"port":9000,"here":true}`))
	if !ok || meta.PID != 7 || meta.Port != 9000 || !meta.Here {
		t.Errorf("json = (%+v, %v), want ({7 9000 true}, true)", meta, ok)
	}
	if meta, ok := parseInstanceMeta([]byte("not-a-pid")); ok {
		t.Errorf("garbage = (%+v, true), want absent", meta)
	}
	if meta, ok := parseInstanceMeta([]byte(`{"port":9000}`)); ok || meta.PID != 0 {
		t.Errorf("pid-less json = (%+v, %v), want absent (pid 0 is no lock)", meta, ok)
	}
	if meta, ok := parseInstanceMeta(nil); ok {
		t.Errorf("empty = (%+v, true), want absent", meta)
	}
}

func TestReadInstanceMeta_MissingFile(t *testing.T) {
	if meta, ok := ReadInstanceMeta(filepath.Join(t.TempDir(), "absent.pid")); ok || meta != (InstanceMeta{}) {
		t.Errorf("missing file = (%+v, %v), want (zero, false)", meta, ok)
	}
}

func TestAcquirePID_StalePID(t *testing.T) {
	projectDir := t.TempDir()
	pidPath := project.PIDFile(projectDir)

	// Write a dead PID (999999999 is unlikely to exist)
	if err := os.WriteFile(pidPath, []byte("999999999"), 0644); err != nil {
		t.Fatal(err)
	}

	cleanup, err := acquirePID(projectDir, 0, false, false)
	if err != nil {
		t.Fatalf("acquirePID should succeed for stale PID, got: %v", err)
	}
	defer cleanup()

	// Verify current PID was written (JSON metadata form now)
	data, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("PID file not created: %v", err)
	}
	meta, ok := parseInstanceMeta(data)
	if !ok || meta.PID != os.Getpid() {
		t.Errorf("PID file = %q, want our PID %d in metadata form", string(data), os.Getpid())
	}
}

func TestAcquirePID_ManualStartFailsFastOnLiveHolder(t *testing.T) {
	// A manual ./gbot against a live daemon is not a respawn race: fail
	// immediately instead of waiting out the supervised grace window.
	synctest.Test(t, func(t *testing.T) {
		projectDir := t.TempDir()
		pidPath := project.PIDFile(projectDir)
		oldTotal, oldStep := pidWaitTotal, pidWaitStep
		pidWaitTotal, pidWaitStep = 5*time.Second, 100*time.Millisecond
		defer func() { pidWaitTotal, pidWaitStep = oldTotal, oldStep }()
		if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0644); err != nil {
			t.Fatal(err)
		}
		before := time.Now()
		_, err := acquirePID(projectDir, 0, false, false)
		elapsed := time.Since(before)
		if err == nil || !strings.Contains(err.Error(), "already running") {
			t.Fatalf("expected 'already running' error, got: %v", err)
		}
		// Fake clock: any sleep would advance elapsed (or deadlock the single
		// bubble goroutine) — zero means we never waited.
		if elapsed != 0 {
			t.Errorf("manual start should fail fast without waiting, elapsed %v", elapsed)
		}
	})
}

// The JSON metadata upgrade must not reopen the lock, and the legacy
// bare-int file must keep guarding too (a legacy daemon can still be
// running when a new binary boots over it).
func TestAcquirePID_BothFileFormatsGuardLiveHolder(t *testing.T) {
	oldTotal, oldStep := pidWaitTotal, pidWaitStep
	pidWaitTotal, pidWaitStep = 30*time.Millisecond, 10*time.Millisecond
	defer func() { pidWaitTotal, pidWaitStep = oldTotal, oldStep }()
	for _, content := range []string{
		strconv.Itoa(os.Getpid()),
		fmt.Sprintf(`{"pid":%d,"port":9000,"here":true}`, os.Getpid()),
	} {
		projectDir := t.TempDir()
		if err := os.WriteFile(project.PIDFile(projectDir), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		_, err := acquirePID(projectDir, 0, false, false)
		if err == nil || !strings.Contains(err.Error(), "already running") {
			t.Errorf("content %q: err = %v, want 'already running' (a live holder guards in every format)", content, err)
		}
	}
}
func TestAcquirePID_LivePID(t *testing.T) {
	projectDir := t.TempDir()
	pidPath := project.PIDFile(projectDir)

	// Write our own PID (which is definitely alive). Shrink the grace window
	// so the wait-out doesn't slow the suite.
	oldTotal, oldStep := pidWaitTotal, pidWaitStep
	pidWaitTotal, pidWaitStep = 30*time.Millisecond, 10*time.Millisecond
	defer func() { pidWaitTotal, pidWaitStep = oldTotal, oldStep }()

	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := acquirePID(projectDir, 0, false, false)
	if err == nil {
		t.Fatal("expected error for live PID, got nil")
	}
	if !strings.Contains(err.Error(), "already running") {
		t.Errorf("error should mention 'already running', got: %v", err)
	}
}

// The app stops the old daemon and respawns immediately: the respawn must
// wait out the dying predecessor (which still holds the PID file for a
// moment) instead of failing — that race once left the phone daemon-less
// for minutes. Simulate with a real short-lived child process.
func TestAcquirePID_WaitsOutDyingPredecessor(t *testing.T) {
	// The wait window exists for the Android app's supervised respawn.
	t.Setenv("GBOT_SUPERVISED", "1")
	projectDir := t.TempDir()

	cmd := exec.Command("sleep", "0.4")
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot spawn sleep: %v", err)
	}
	// Reap promptly: an unreaped child is a zombie, and zombies still "exist"
	// for isProcessAlive, which would defeat the dying-predecessor simulation.
	done := make(chan struct{})
	go func() { _, _ = cmd.Process.Wait(); close(done) }()
	defer func() { _ = cmd.Process.Kill(); <-done }()

	if err := os.WriteFile(project.PIDFile(projectDir), []byte(strconv.Itoa(cmd.Process.Pid)), 0644); err != nil {
		t.Fatal(err)
	}

	oldTotal, oldStep := pidWaitTotal, pidWaitStep
	pidWaitTotal, pidWaitStep = 3*time.Second, 50*time.Millisecond
	defer func() { pidWaitTotal, pidWaitStep = oldTotal, oldStep }()

	cleanup, err := acquirePID(projectDir, 0, false, false)
	if err != nil {
		t.Fatalf("acquirePID should wait out the dying predecessor, got: %v", err)
	}
	defer cleanup()

	data, err := os.ReadFile(project.PIDFile(projectDir))
	if err != nil {
		t.Fatalf("PID file not created: %v", err)
	}
	if meta, ok := parseInstanceMeta(data); !ok || meta.PID != os.Getpid() {
		t.Errorf("PID file = %q, want our PID %d", string(data), os.Getpid())
	}
}

func TestAcquirePID_Cleanup(t *testing.T) {
	projectDir := t.TempDir()
	pidPath := project.PIDFile(projectDir)

	cleanup, err := acquirePID(projectDir, 0, false, false)
	if err != nil {
		t.Fatalf("acquirePID failed: %v", err)
	}

	// PID file should exist
	if _, err := os.Stat(pidPath); os.IsNotExist(err) {
		t.Fatal("PID file should exist before cleanup")
	}

	cleanup()

	// PID file should be gone
	if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
		t.Error("PID file should be removed after cleanup")
	}
}

func TestIsProcessAlive_Self(t *testing.T) {
	if !isProcessAlive(os.Getpid()) {
		t.Error("current process should be alive")
	}
}

// A tableflip child boots while its parent still holds the PID file: the
// guard must be skippable (file still overwritten with our PID) while the
// default path keeps refusing.
func TestAcquirePID_SkipsLiveGuard(t *testing.T) {
	projectDir := t.TempDir()
	pidPath := project.PIDFile(projectDir)

	// Occupy with our own PID (always alive).
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0644); err != nil {
		t.Fatalf("write pid file: %v", err)
	}

	cleanup, err := acquirePID(projectDir, 0, false, true)
	if err != nil {
		t.Fatalf("acquirePID(dir, skipLiveGuard) with live holder failed: %v", err)
	}
	defer cleanup()

	data, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("read PID file: %v", err)
	}
	meta, ok := parseInstanceMeta(data)
	if !ok || meta.PID != os.Getpid() {
		t.Fatalf("PID file = %q, want our PID %d (file must be overwritten even when the guard is skipped)", string(data), os.Getpid())
	}

	// Re-occupy (cleanup above removed it only at defer time — rewrite).
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0644); err != nil {
		t.Fatalf("rewrite pid file: %v", err)
	}
	// Shrink the grace window: the default-path refusal now waits out the
	// window before erroring.
	oldTotal, oldStep := pidWaitTotal, pidWaitStep
	pidWaitTotal, pidWaitStep = 30*time.Millisecond, 10*time.Millisecond
	defer func() { pidWaitTotal, pidWaitStep = oldTotal, oldStep }()
	if _, err := acquirePID(projectDir, 0, false, false); err == nil {
		t.Fatal("acquirePID(dir, 0, false, false) with live holder succeeded, want 'already running' error")
	}
}

func TestIsProcessAlive_Nonexistent(t *testing.T) {
	// PID 999999999 is very unlikely to exist
	if isProcessAlive(999999999) {
		t.Error("PID 999999999 should not be alive")
	}
}

func TestAcquirePID_CorruptPIDFile(t *testing.T) {
	projectDir := t.TempDir()
	pidPath := project.PIDFile(projectDir)

	// Write corrupted PID file
	if err := os.WriteFile(pidPath, []byte("not-a-pid"), 0644); err != nil {
		t.Fatal(err)
	}

	cleanup, err := acquirePID(projectDir, 0, false, false)
	if err != nil {
		t.Fatalf("acquirePID should succeed for corrupt PID file, got: %v", err)
	}
	defer cleanup()

	// Should have overwritten with current PID
	data, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("PID file not created: %v", err)
	}
	if meta, ok := parseInstanceMeta(data); !ok || meta.PID != os.Getpid() {
		t.Errorf("PID file = %q, want our PID %d", string(data), os.Getpid())
	}
}

// Pin tests for pid.go mutation sweep; assertions are exact so a single
// changed byte flips the test. Mutant line:mutator pairs are in the sweep
// ledger.

// The grace window is a documented product decision (dying predecessor needs
// a moment to release the PID file); the defaults must stay pinned.
func TestPinPID_GraceWindowDefaults(t *testing.T) {
	if pidWaitTotal != 10*time.Second {
		t.Errorf("pidWaitTotal = %v, want 10s", pidWaitTotal)
	}
	if pidWaitStep != 250*time.Millisecond {
		t.Errorf("pidWaitStep = %v, want 250ms", pidWaitStep)
	}
}

func TestPinPID_MkdirAllFails(t *testing.T) {
	base := t.TempDir()
	blocker := filepath.Join(base, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := acquirePID(filepath.Join(blocker, "sub"), 0, false, false)
	if err == nil {
		t.Fatal("acquirePID under a file path succeeded, want error")
	}
	if !strings.Contains(err.Error(), "create project dir") {
		t.Errorf("err = %v, want 'create project dir' prefix", err)
	}
	if errors.Unwrap(err) == nil {
		t.Errorf("err = %v, want a wrapped chain", err)
	}
}

func TestPinPID_WriteFails(t *testing.T) {
	dir := t.TempDir()
	// A directory at the PID path: ReadFile errors (lock treated as free),
	// WriteFile then fails.
	pidPath := project.PIDFile(dir)
	if err := os.Mkdir(pidPath, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := acquirePID(dir, 0, false, false)
	if err == nil {
		t.Fatal("acquirePID with directory at PID path succeeded, want error")
	}
	if !strings.Contains(err.Error(), "write PID file") {
		t.Errorf("err = %v, want 'write PID file' prefix", err)
	}
	if errors.Unwrap(err) == nil {
		t.Errorf("err = %v, want a wrapped chain", err)
	}
}

func TestPinPID_FileModes(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "proj")
	cleanup, err := acquirePID(dir, 0, false, false)
	if err != nil {
		t.Fatalf("acquirePID: %v", err)
	}
	defer cleanup()
	dfi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := dfi.Mode().Perm(); got != 0o755 {
		t.Errorf("project dir mode = %o, want 755", got)
	}
	pfi, err := os.Stat(project.PIDFile(dir))
	if err != nil {
		t.Fatal(err)
	}
	if got := pfi.Mode().Perm(); got != 0o644 {
		t.Errorf("PID file mode = %o, want 644", got)
	}
}

// The restart-wait window is a documented product decision (a Windows restart
// successor waits out its mid-teardown predecessor); the default must stay
// pinned.
func TestPinPID_RestartWaitDefaults(t *testing.T) {
	if restartWaitTotal != 15*time.Second {
		t.Errorf("restartWaitTotal = %v, want 15s", restartWaitTotal)
	}
}

// A GBOT_RESTART_WAIT successor boots while its predecessor still holds the
// PID file mid-teardown: it must wait out the restartWaitTotal window, not
// the fail-fast pidWaitTotal a manual start gets.
func TestAcquirePID_RestartWaitWaitsOutPredecessor(t *testing.T) {
	t.Setenv(restartWaitEnv, "1")
	synctest.Test(t, func(t *testing.T) {
		projectDir := t.TempDir()
		pidPath := project.PIDFile(projectDir)
		oldTotal, oldStep := pidWaitTotal, pidWaitStep
		oldRestart := restartWaitTotal
		pidWaitTotal, pidWaitStep, restartWaitTotal = 30*time.Millisecond, 50*time.Millisecond, 200*time.Millisecond
		defer func() { pidWaitTotal, pidWaitStep, restartWaitTotal = oldTotal, oldStep, oldRestart }()
		if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0644); err != nil {
			t.Fatal(err)
		}
		before := time.Now()
		_, err := acquirePID(projectDir, 0, false, false)
		elapsed := time.Since(before)
		if err == nil || !strings.Contains(err.Error(), "already running") {
			t.Fatalf("expected 'already running' error, got: %v", err)
		}
		// Exactly the restart window: one loop pass per pidWaitStep from 0 to
		// 200ms (50/100/150/200), erroring the moment the deadline passes.
		if elapsed != 200*time.Millisecond {
			t.Errorf("elapsed = %v, want the restartWaitTotal window 200ms", elapsed)
		}
	})
}

// Same dying-predecessor race as the supervised respawn, but through the
// Windows restart marker: the successor must acquire once the predecessor
// releases.
func TestAcquirePID_RestartWaitDyingPredecessor(t *testing.T) {
	t.Setenv(restartWaitEnv, "1")
	projectDir := t.TempDir()

	cmd := exec.Command("sleep", "0.4")
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot spawn sleep: %v", err)
	}
	done := make(chan struct{})
	go func() { _, _ = cmd.Process.Wait(); close(done) }()
	defer func() { _ = cmd.Process.Kill(); <-done }()

	if err := os.WriteFile(project.PIDFile(projectDir), []byte(strconv.Itoa(cmd.Process.Pid)), 0644); err != nil {
		t.Fatal(err)
	}

	old := restartWaitTotal
	restartWaitTotal = 3 * time.Second
	defer func() { restartWaitTotal = old }()

	cleanup, err := acquirePID(projectDir, 0, false, false)
	if err != nil {
		t.Fatalf("acquirePID should wait out the dying predecessor, got: %v", err)
	}
	defer cleanup()

	data, err := os.ReadFile(project.PIDFile(projectDir))
	if err != nil {
		t.Fatalf("PID file not created: %v", err)
	}
	if meta, ok := parseInstanceMeta(data); !ok || meta.PID != os.Getpid() {
		t.Errorf("PID file = %q, want our PID %d", string(data), os.Getpid())
	}
}

// A restart successor that acquires the lock drops the marker immediately:
// a restart IT later spawns must not wait out a predecessor that no longer
// exists.
func TestAcquirePID_ClearsRestartWaitMarker(t *testing.T) {
	t.Setenv(restartWaitEnv, "1")
	projectDir := t.TempDir()

	cleanup, err := acquirePID(projectDir, 0, false, false)
	if err != nil {
		t.Fatalf("acquirePID failed: %v", err)
	}
	defer cleanup()

	if got := os.Getenv(restartWaitEnv); got != "" {
		t.Errorf("GBOT_RESTART_WAIT = %q after acquire, want it unset", got)
	}
}

// The exported wrapper is cmd/gbot's surface; it must agree with the
// internal check on both a live and a dead pid.
func TestIsProcessAlive_ExportedWrapper(t *testing.T) {
	if !IsProcessAlive(os.Getpid()) {
		t.Error("IsProcessAlive(own pid) = false, want true")
	}
	if IsProcessAlive(999999999) {
		t.Error("IsProcessAlive(999999999) = true, want false")
	}
}

// An unparsable WSPort records port 0 (unknown), never fails the boot:
// Options can be built directly, bypassing parseFlags' digit guard.
func TestWSPortNumber(t *testing.T) {
	if got := wsPortNumber("19412"); got != 19412 {
		t.Errorf("wsPortNumber(19412) = %d, want 19412", got)
	}
	if got := wsPortNumber(""); got != 0 {
		t.Errorf("wsPortNumber(\"\") = %d, want 0", got)
	}
	if got := wsPortNumber(":restart"); got != 0 {
		t.Errorf("wsPortNumber(:restart) = %d, want 0", got)
	}
}
