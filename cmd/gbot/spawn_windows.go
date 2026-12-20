//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

// DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP: the daemon gets no console
// (never CREATE_NEW_CONSOLE — no flashing window) and sits outside our Ctrl
// group.
const winSpawnCreationFlags = 0x00000008 | 0x00000200

// spawnDetached starts a daemon child fully detached from the launcher's
// console and process group.
func spawnDetached(exe string, args, env []string) error {
	cmd := exec.Command(exe, args...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: winSpawnCreationFlags, HideWindow: true}
	return cmd.Start()
}
