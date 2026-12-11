//go:build windows

package app

import (
	"log/slog"
	"os"
)

// reexecSelfWithStderrLog spawns this exe with stderr pointing at logPath
// (append). The child inherits GBOT_STDERR_LOGGED=1 via cmd.Env, so it will
// not re-exec again. Exe path comes from os.Executable — os.Args[0] is only
// reliable when the launcher passed a resolvable path.
func reexecSelfWithStderrLog(args []string, logPath string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd := buildReexecCmd(exe, args, os.Environ(), f)
	if err := cmd.Start(); err != nil {
		return err
	}
	// Only after the spawn: the parent's own startup record is already in
	// gbot.log, and the child pid is what lines the two up.
	slog.Info("app: re-exec with stderr appended to gbot.log", "pid", cmd.Process.Pid)
	return nil
}
