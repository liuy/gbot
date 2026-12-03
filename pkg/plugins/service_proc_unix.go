//go:build !windows

package plugins

import (
	"log/slog"
	"os"
	"syscall"
)

// terminateProc sends SIGTERM to the process's group (pid == pgid: the spawn
// went through mcp.SetProcessGroup), so the children the service forked get
// the graceful signal too — the same group killGroup below assumes. ESRCH
// means the group is already empty, which is success. Returns nothing:
// stopProc and its callers are void, and the SIGKILL after the grace period
// is the fallback.
func terminateProc(p *os.Process) {
	if p.Pid <= 0 {
		return // kill(-0) would be our own process group
	}
	if err := syscall.Kill(-p.Pid, syscall.SIGTERM); err != nil && err != syscall.ESRCH {
		slog.Warn("plugins: process group terminate failed", "pid", p.Pid, "err", err)
	}
}
