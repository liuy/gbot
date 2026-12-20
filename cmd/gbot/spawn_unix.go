//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// spawnDetached starts a daemon child fully detached: its own session
// (Setsid) so a terminal close cannot signal it, and nil std streams so it
// holds no handle to the launcher's console anywhere (/dev/null).
func spawnDetached(exe string, args, env []string) error {
	cmd := exec.Command(exe, args...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}
