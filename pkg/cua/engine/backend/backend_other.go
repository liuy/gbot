//go:build !windows

// Package backend is the engine.Backend implementation (D3). Non-Windows
// builds get the cross-platform stub: every method refuses with
// unsupported_platform, except the value-shaped members.
package backend

import "github.com/liuy/gbot/pkg/cua/engine"

// New builds the stub backend (the same shape the windows build wires).
func New() engine.Backend {
	return engine.NewStubBackend()
}

func init() {
	engine.SetDefaultBackend(New)
}
