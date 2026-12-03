//go:build windows

package plugins

import "os"

// terminateProc is TerminateProcess at once: CTRL_BREAK needs a console the
// windowsgui parent and the CREATE_NO_WINDOW child do not have. The only
// failure is os.ErrProcessDone (the alive check raced the exit), and done
// closes either way.
func terminateProc(p *os.Process) {
	_ = p.Kill()
}
