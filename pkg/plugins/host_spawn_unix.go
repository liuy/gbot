//go:build !windows

package plugins

import (
	"log/slog"
	"syscall"

	"github.com/aymanbagabas/go-pty"
)

// killGroup SIGKILLs the process group. Both spawn paths guarantee pid ==
// pgid (go-pty's Setsid, mcp.SetProcessGroup), so -pid is the group and no
// Getpgid is wanted: after Wait reaped the leader it fails with ESRCH and
// would skip exactly the stragglers this exists to kill (the bash package's
// killProcessTree has that gap). ESRCH from the group signal means the group
// is empty — success, as in mcp's signalStdio. Its reach ends at the group:
// what an exited pty leader most often leaves behind is a job-control
// background job in a group of its own (killSession), not a HUP-ignoring
// child in the leader's group.
func killGroup(pid int) {
	if pid <= 0 {
		return // kill(-0) would be our own process group
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
		slog.Warn("plugins: process group kill failed", "pid", pid, "err", err)
	}
}

// closeSlaveAfterStart drops the parent's slave end so the master gets EOF
// once the child (and everything it left holding the tty) is gone.
func closeSlaveAfterStart(p pty.Pty) {
	if up, ok := p.(pty.UnixPty); ok {
		_ = up.Slave().Close()
	}
}
