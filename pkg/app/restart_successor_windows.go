//go:build windows

package app

import (
	"os"
	"os/exec"
	"syscall"
)

// DETACHED_PROCESS keeps the successor off every console (a daemon must never
// own one, and CREATE_NEW_CONSOLE would flash a window); CREATE_NEW_PROCESS_GROUP
// detaches it from our Ctrl group so a console event aimed at this process
// cannot reach it.
const winRestartCreationFlags = 0x00000008 | 0x00000200 // DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP

// spawnRestartSuccessor starts the Windows spawn-and-wait restart successor:
// the same exe with the daemon's own args verbatim (they carry no subcommand
// token — every boot path, `-d`, bare windowsgui via noConsoleDaemon, a
// `start`-spawned `--daemon`, reproduces itself), plus GBOT_RESTART_WAIT so
// the successor's PID guard and final bind wait out this process's teardown.
func spawnRestartSuccessor() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Env = append(os.Environ(), restartWaitEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: winRestartCreationFlags, HideWindow: true}
	return cmd.Start()
}
