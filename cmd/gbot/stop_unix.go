//go:build !windows

package main

import (
	"errors"
	"syscall"
)

// platformSignalDaemon sends the daemon TERM (graceful) or KILL (last
// resort). Real signal edges only exist on unix.
func platformSignalDaemon(pid int, force bool) error {
	sig := syscall.SIGTERM
	if force {
		sig = syscall.SIGKILL
	}
	return syscall.Kill(pid, sig)
}

// platformTaskkillDaemon never runs on unix — the signal ladder is the unix
// fallback — but the symbol must exist for the neutral wiring to compile.
func platformTaskkillDaemon(pid int) error {
	return errors.New("taskkill unsupported")
}
