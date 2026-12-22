//go:build !windows

package plugins

import (
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// terminateProc sends SIGTERM to the process's group (pid == pgid: the spawn
// went through mcp.SetProcessGroup), so the children the service forked get
// the graceful signal too; the same group killGroup below assumes. ESRCH
// means the group is already empty, which is success. Returns nothing:
// stopProc and its callers are void, and the SIGKILL after the grace period
// is the fallback.
func terminateProc(p *os.Process) {
	if p.Pid <= 0 {
		return // kill(-0) would be our own process group
	}
	terminatePIDGroup(p.Pid)
}

// terminatePIDGroup is terminateProc for a bare pid. Group scope because the
// service is its own group leader (SetProcessGroup at its spawn).
func terminatePIDGroup(pid int) {
	if pid <= 0 {
		return
	}
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil && err != syscall.ESRCH {
		slog.Warn("plugins: process group terminate failed", "pid", pid, "err", err)
	}
}

// pidAlive answers whether pid still exists (signal 0). A recycled pid reads
// as alive, which is why registration verifies the executable identity before
// it trusts this.
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

// recordAlive answers whether a row's process record still names a live
// process. A spawned record trusts its own Wait; a signal-0 probe could read
// a recycled pid as alive; a registered record has no Wait and falls back to
// the signal-0 probe the registration checked the executable identity of.
func recordAlive(p *serviceProc) bool {
	if p.cmd != nil {
		return p.alive()
	}
	return pidAlive(p.pid)
}

// pidRunsBinary answers whether pid's executable is binPath, via the /proc
// link the kernel keeps. A binary removed after the process started reads
// ".../name (deleted)", which still counts: the process is ours even though
// its file is gone.
func pidRunsBinary(pid int, binPath string) bool {
	exe, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
	if err != nil {
		return false
	}
	exe = strings.TrimSuffix(exe, " (deleted)")
	// binPath often arrives as a symlinked wrapper (a test or install tree
	// pointing at the real build); the kernel link is always the resolved
	// path, so both sides get resolved before comparing.
	if resolved, err := filepath.EvalSymlinks(binPath); err == nil {
		binPath = resolved
	}
	return exe == binPath
}
