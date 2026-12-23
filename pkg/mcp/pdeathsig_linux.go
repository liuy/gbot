//go:build linux

package mcp

import (
	"os/exec"
	"syscall"
)

// SetPdeathsig asks the kernel to SIGKILL cmd's child when the process that
// forked it dies, by any cause: crash, timeout kill, or graceful restart.
// It is a sibling of SetProcessGroup and must not be folded into it: the
// service spawn gates this call on the lifecycle so a detach serve can
// outlive its daemon across a graceful restart (e440ddb4), which bare
// Pdeathsig would defeat. Linux-only seam: Pdeathsig exists only in Go's
// linux fork path, so the !windows SetProcessGroup cannot set it directly
// (darwin would not compile).
func SetPdeathsig(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = new(syscall.SysProcAttr)
	}
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
}
