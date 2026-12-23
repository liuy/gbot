//go:build linux

// Package testproc starts test child processes that cannot outlive the test
// binary: Pdeathsig makes the kernel SIGKILL the child when the thread that
// forked it exits, i.e. on timeout-kill, panic, or Ctrl-C of the test run.
package testproc

import (
	"os/exec"
	"runtime"
	"syscall"
)

// Start runs cmd.Start with Pdeathsig=SIGKILL merged into any existing
// SysProcAttr (Setpgid/Setsid call sites keep their fields). The thread is
// locked around the fork only: released after Start returns, because a
// parked scheduler M is never destroyed mid-process, while holding the lock
// per spawn would leak one OS thread per call.
func Start(cmd *exec.Cmd) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	return cmd.Start()
}
