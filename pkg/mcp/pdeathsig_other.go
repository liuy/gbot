//go:build !linux

package mcp

import "os/exec"

// SetPdeathsig is a no-op off Linux: Pdeathsig exists only in Go's linux
// fork path. Mirrors minicdp_proc_other.go; tests run on Linux.
func SetPdeathsig(_ *exec.Cmd) {}
