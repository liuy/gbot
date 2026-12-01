//go:build windows

package plugins

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"github.com/aymanbagabas/go-pty"
	"github.com/liuy/gbot/pkg/utils/proc"
)

// killGroupCommand builds the tree-kill for pid with its console hidden:
// taskkill is a console binary, and spawned from the windowsgui parent
// without CREATE_NO_WINDOW it allocates a visible console — a flash on
// every tree kill.
func killGroupCommand(pid int) *exec.Cmd {
	cmd := exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F")
	proc.HideWindow(cmd)
	return cmd
}

// killGroup is taskkill /T /F over the tree rooted at pid — Windows has no
// process groups — falling back to TerminateProcess on the root. Best effort
// and never failing, like the bash package's killProcessTree.
func killGroup(pid int) {
	if pid <= 0 {
		return
	}
	if err := killGroupCommand(pid).Run(); err != nil {
		if proc, e := os.FindProcess(pid); e == nil {
			_ = proc.Signal(syscall.SIGKILL)
		}
	}
}

// killSession is a no-op: Windows has no process sessions to sweep, and the
// tree kill in killGroup already reaches what a pty leader left behind.
func killSession(*hostProc) {}

// closeSlaveAfterStart is a no-op: ConPTY is a pair of pipes, there is no
// slave end for the parent to drop.
func closeSlaveAfterStart(_ pty.Pty) {}
