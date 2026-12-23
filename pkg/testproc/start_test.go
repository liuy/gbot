//go:build linux

package testproc

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// childAlive reports whether pid has a live, non-zombie process-table entry.
// kill(pid, 0) alone is not an honest liveness signal here: a SIGKILLed child
// this test process never waited on stays visible as a zombie, which would
// mask the exact misfire these tests exist to catch.
func childAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		// No /proc: fall back to the kill(0) answer (the safe side is dead).
		return false
	}
	// The state char follows "(comm)"; comm can contain parens, so anchor on
	// the last ')'.
	for i := len(b) - 2; i >= 0; i-- {
		if b[i] == ')' {
			return i+2 < len(b) && b[i+2] != 'Z'
		}
	}
	return true
}

func TestStart_SetsPdeathsigAndKeepsAttrs(t *testing.T) {
	// Absolute nonexistent path: deterministic ENOENT, no process starts, but
	// the field assignment happens before cmd.Start so the merge is exercised.
	cmd := exec.Command("/nonexistent-gbot-testproc-probe")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err := Start(cmd)
	if err == nil {
		t.Fatal("Start of a nonexistent binary must fail")
	}
	if !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("err = %v, want a wrapped ENOENT", err)
	}
	if cmd.SysProcAttr == nil {
		t.Fatal("pre-set SysProcAttr was replaced by nil")
	}
	if cmd.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Fatalf("Pdeathsig = %v, want SIGKILL merged into the pre-set attrs", cmd.SysProcAttr.Pdeathsig)
	}
	if !cmd.SysProcAttr.Setpgid {
		t.Fatal("pre-existing Setpgid was clobbered by the merge")
	}
}

func TestStart_InstallsSysProcAttrWhenMissing(t *testing.T) {
	cmd := exec.Command("/nonexistent-gbot-testproc-probe")
	err := Start(cmd)
	if !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("err = %v, want a wrapped ENOENT", err)
	}
	if cmd.SysProcAttr == nil {
		t.Fatal("Start must install SysProcAttr when the cmd has none")
	}
	if cmd.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Fatalf("Pdeathsig = %v, want SIGKILL", cmd.SysProcAttr.Pdeathsig)
	}
}

// The lock is released when Start returns, so the spawning goroutine can exit
// right after without its thread being torn down: if the lock were held past
// Start, the goroutine exit would destroy the M and the kernel would fire the
// child's Pdeathsig while the test binary is perfectly alive.
func TestStart_NoMisfireWhenSpawnerGoroutineExits(t *testing.T) {
	child := exec.Command("sleep", "30")
	started := make(chan error, 1)
	go func() { started <- Start(child) }()
	if err := <-started; err != nil {
		t.Fatalf("Start: %v", err)
	}
	pid := child.Process.Pid
	t.Cleanup(func() {
		if childAlive(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		_ = child.Wait()
	})
	deadline := time.Now().Add(2 * time.Second) // REAL-TIME: liveness window sized so mutate reruns cannot flake it
	for time.Now().Before(deadline) {           // REAL-TIME: liveness window sized so mutate reruns cannot flake it
		if !childAlive(pid) {
			t.Fatalf("child %d died while the test binary stayed alive: its Pdeathsig misfired", pid)
		}
		time.Sleep(50 * time.Millisecond) // REAL-TIME: liveness poll interval
	}
}

// TestPdeathsigE2EInnerChild parks a Pdeathsig child until its parent (this
// same binary re-exec'd by TestStart_KillsChildWhenTestProcessDies) is
// SIGKILLed; only the parent-death semantics of Start are observable there,
// never inside the parent's own lifetime.
func TestPdeathsigE2EInnerChild(t *testing.T) {
	pidfile := os.Getenv("TESTPROC_E2E_PIDFILE")
	if pidfile == "" {
		t.Skip("only runs as the re-exec'd inner binary of TestStart_KillsChildWhenTestProcessDies")
	}
	child := exec.Command("sleep", "30")
	if err := Start(child); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := os.WriteFile(pidfile, []byte(strconv.Itoa(child.Process.Pid)), 0o644); err != nil {
		t.Fatalf("publish child pid: %v", err)
	}
	time.Sleep(60 * time.Second) // REAL-TIME: e2e child parks until the parent SIGKILLs it
}

func TestStart_KillsChildWhenTestProcessDies(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "child.pid")
	var innerLog bytes.Buffer
	inner := exec.Command(os.Args[0], "-test.run=^TestPdeathsigE2EInnerChild$", "-test.timeout=120s")
	inner.Env = append(os.Environ(), "TESTPROC_E2E_PIDFILE="+pidfile)
	inner.Stdout = &innerLog
	inner.Stderr = &innerLog
	// Plain Start: the outer edge must not depend on the mechanism under test.
	if err := inner.Start(); err != nil {
		t.Fatalf("start inner binary: %v", err)
	}
	var childPid int
	t.Cleanup(func() {
		if childAlive(childPid) {
			_ = syscall.Kill(childPid, syscall.SIGKILL)
		}
		if inner.Process != nil {
			_ = inner.Process.Kill()
		}
	})
	deadline := time.Now().Add(10 * time.Second) // REAL-TIME: subprocess spawn timing
	for {
		if data, err := os.ReadFile(pidfile); err == nil {
			if v, cerr := strconv.Atoi(strings.TrimSpace(string(data))); cerr == nil && v > 0 {
				childPid = v
				break
			}
		}
		if time.Now().After(deadline) { // REAL-TIME: readiness poll against wall clock
			t.Fatalf("inner child never published its pid; inner output: %s", innerLog.String())
		}
		time.Sleep(20 * time.Millisecond) // REAL-TIME: pidfile poll interval
	}

	// The abnormal death the mechanism exists for: the test binary vanishes
	// without any cleanup, as under go test's timeout kill.
	if err := inner.Process.Kill(); err != nil {
		t.Fatalf("SIGKILL inner: %v", err)
	}
	// A nil Wait error means the inner exited before the kill: setup failure.
	if err := inner.Wait(); err == nil {
		t.Error("inner exited before the SIGKILL landed: the kill must hit mid-park")
	}
	deadline = time.Now().Add(5 * time.Second) // REAL-TIME: Pdeathsig delivery window
	for time.Now().Before(deadline) {          // REAL-TIME: Pdeathsig delivery window
		if !childAlive(childPid) {
			return
		}
		time.Sleep(20 * time.Millisecond) // REAL-TIME: death poll interval
	}
	t.Fatalf("child %d survived the inner binary's death; inner output: %s", childPid, innerLog.String())
}
