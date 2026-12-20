//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/app"
)

// Real detached spawn end-to-end: a real /bin/sh child that writes its own
// pid, the real readiness poll observing the file appear with a live PID —
// the exact loop `gbot start` runs against a booting daemon. Also pins the
// two detachment properties: the child sees ONLY the env we handed over,
// and it sits in its own process group (Setsid).
func TestSpawnDetached_DetachedChildOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf("Setsid spawn semantics are linux-specific, host is %s", runtime.GOOS)
	}
	t.Setenv("GBOT_SPAWN_PROBE", "") // the child must get the var from cmd.Env, not the parent env
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "child.pid")
	envPath := filepath.Join(dir, "env.out")
	if err := spawnDetached("/bin/sh",
		[]string{"-c", `echo "$GBOT_SPAWN_PROBE" > ` + envPath + `; echo $$ > ` + pidPath + `; sleep 30`},
		[]string{"GBOT_SPAWN_PROBE=env-only"}); err != nil {
		t.Fatalf("spawnDetached: %v", err)
	}

	var childPID int
	deadline := time.Now().Add(2 * time.Second) // REAL-TIME: bounded wait for the real child boot
	for childPID == 0 {                         // REAL-TIME: bounded poll
		if time.Now().After(deadline) { // REAL-TIME
			t.Fatal("detached child never wrote its pid file")
		}
		data, err := os.ReadFile(pidPath)
		if err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				childPID = pid
				break
			}
		}
		time.Sleep(10 * time.Millisecond) // REAL-TIME
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(childPID); err == nil {
			_ = p.Kill()
		}
	})

	if !app.IsProcessAlive(childPID) {
		t.Fatalf("detached child PID %d is not alive after spawn (Setsid must not kill it)", childPID)
	}

	// cmd.Env handover: the child reads the var from the env we passed, not
	// from the inherited parent environment (where it is empty).
	envDeadline := time.Now().Add(2 * time.Second) // REAL-TIME: bounded wait for the child's env write
	for {
		data, err := os.ReadFile(envPath)
		if err == nil && strings.TrimSpace(string(data)) == "env-only" {
			break
		}
		if time.Now().After(envDeadline) { // REAL-TIME
			t.Fatalf("child env = %q (err %v), want GBOT_SPAWN_PROBE=env-only handed over via cmd.Env", string(data), err)
		}
		time.Sleep(10 * time.Millisecond) // REAL-TIME
	}

	// Setsid: the child leads its own process group, distinct from the
	// launcher's — a terminal close then cannot signal it.
	childPgrp, err := readProcPgrp(childPID)
	if err != nil {
		t.Fatalf("read child pgrp: %v", err)
	}
	if childPgrp == syscall.Getpgrp() {
		t.Errorf("child pgrp = %d = launcher pgrp, want its own session group (Setsid)", childPgrp)
	}
}

// readProcPgrp parses field 5 of /proc/<pid>/stat (the process group).
// The comm field may contain spaces and parens, so the scan starts after
// the LAST closing paren.
func readProcPgrp(pid int) (int, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	s := string(data)
	idx := strings.LastIndex(s, ")")
	if idx < 0 {
		return 0, fmt.Errorf("malformed stat: %q", s)
	}
	fields := strings.Fields(s[idx+1:])
	// After ")", fields are [state ppid pgrp ...] — pgrp is index 2.
	if len(fields) < 3 {
		return 0, fmt.Errorf("stat too short: %q", s)
	}
	return strconv.Atoi(fields[2])
}
