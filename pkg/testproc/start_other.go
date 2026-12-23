//go:build !linux

// Pdeathsig is only implemented by Go's linux fork path (exec_linux.go);
// other GOOS get a compile-compatible passthrough. Tests run on Linux.
package testproc

import "os/exec"

func Start(cmd *exec.Cmd) error { return cmd.Start() }
