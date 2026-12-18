//go:build !linux

package web

import "os/exec"

func setProcAttr(cmd *exec.Cmd) {}
