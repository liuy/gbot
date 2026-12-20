//go:build windows

package main

import (
	"errors"
	"os/exec"
	"strconv"
)

// platformSignalDaemon never runs on Windows — runStop's goos branch keeps
// the ladder unix-only — but the symbol must exist for the neutral wiring
// to compile.
func platformSignalDaemon(pid int, force bool) error {
	return errors.New("signals unsupported")
}

// platformTaskkillDaemon is the windows hard stop: /F only, no /T — the
// daemon is a single detached process, and the pid is the metadata file's
// authoritative holder.
func platformTaskkillDaemon(pid int) error {
	return exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/F").Run()
}
