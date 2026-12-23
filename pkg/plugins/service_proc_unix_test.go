//go:build !windows

package plugins

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// killedStatus and refusedErr are the two tokens the two OSes spell
// differently; every platform-neutral test names them instead of a literal.
const (
	killedStatus = "signal: killed"
	refusedErr   = syscall.ECONNREFUSED
)

// killTestService is the SIGKILL a crashed daemon's child cannot intercept.
func killTestService(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill %d: %v", pid, err)
	}
}

// assertProcessGone fails while pid still has a process-table entry (the
// signal-0 probe): a stopped service must be reaped, not merely signalled.
func assertProcessGone(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, 0); err == nil {
		t.Errorf("process %d still exists", pid)
	} else if !errors.Is(err, syscall.ESRCH) && !errors.Is(err, syscall.EPERM) {
		t.Errorf("signal 0 to %d = %v, want ESRCH", pid, err)
	}
}

func TestStartServiceProc_RunsBinaryWithEnv(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-svc")
	// No shebang-less path: the kernel needs the interpreter line to exec it.
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"pid=$$ port=$PORT\"\necho err >&2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	log, err := openCappedLog(filepath.Join(dir, "service.log"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := startServiceProc(script, nil, []string{"PORT=4242"}, dir, log, true)
	if err != nil {
		t.Fatalf("startServiceProc: %v", err)
	}
	<-p.done
	if got := p.exitStatus(); got != "exit status 0" {
		t.Errorf("exitStatus() = %q, want exit status 0", got)
	}
	content := string(readBytes(t, log.path))
	if !strings.HasPrefix(content, "pid=") {
		t.Errorf("log = %q, want the script's stdout", content)
	}
	if !strings.Contains(content, " port=4242\nerr\n") {
		t.Errorf("log = %q, want the child to see PORT and stderr on the same sink, in order", content)
	}
}

// The graceful stop is a group SIGTERM the helper handles: it prints a line
// and exits 0. A hard kill would read signal: killed and print nothing.
func TestStopProc_Graceful(t *testing.T) {
	p, log, _ := startFakeService(t, "")
	// While alive the status is empty, never a fabricated "exit status 0".
	if got := p.exitStatus(); got != "" {
		t.Errorf("exitStatus() of a live process = %q, want empty", got)
	}
	returned := make(chan struct{})
	go func() {
		stopProc(p, 5*time.Second)
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second): // REAL-TIME: a graceful stop lands in milliseconds, not at the grace deadline
		t.Fatal("stopProc sat out the whole grace period on a process that exited on SIGTERM")
	}
	if got := p.exitStatus(); got != "exit status 0" {
		t.Errorf("exitStatus() = %q, want exit status 0", got)
	}
	if tail := log.Tail(); !strings.HasSuffix(tail, "terminating\n") {
		t.Errorf("Tail() = %q, want it to end with the SIGTERM handler's line", tail)
	}
}

func TestStopProc_HardKill(t *testing.T) {
	p, _, _ := startFakeService(t, "stubborn")
	stopProc(p, 200*time.Millisecond) // REAL-TIME: the grace period is the thing under test
	if got := p.exitStatus(); got != killedStatus {
		t.Errorf("exitStatus() = %q, want %s after the grace period", got, killedStatus)
	}
}

func TestPidRunsBinary_ResolvesSymlinkedBinPath(t *testing.T) {
	// A compiled binary is required: /proc/exe points at the ELF itself, so a
	// shell script would report its interpreter and never match. /bin/sleep is
	// a stable ELF; the copy keeps the temp dir self-contained.
	real := filepath.Join(t.TempDir(), "real-speech")
	if b, err := os.ReadFile("/bin/sleep"); err != nil {
		t.Fatal(err)
	} else if err := os.WriteFile(real, b, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "bin", "speech")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	// /bin/sleep is a real ELF whose /proc/exe is itself; argv is the duration.
	cmd := exec.Command(real, "5")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	// Start() returns after execve, so /proc/<pid>/exe is the real image now.
	// The kernel's /proc exe is the resolved path; a wrapped binPath must match
	// it or every registration on a symlinked install silently degrades to respawn.
	if !pidRunsBinary(cmd.Process.Pid, link) {
		t.Fatalf("pidRunsBinary(pid, %q) = false through a symlink wrapper", link)
	}
	if pidRunsBinary(cmd.Process.Pid, filepath.Join(t.TempDir(), "other")) {
		t.Error("pidRunsBinary matched an unrelated path")
	}
}
