//go:build !windows

package app

import "errors"

// spawnRestartSuccessor is never called off Windows — restartGateSpawn only
// builds the spawn-and-wait gate when goos == "windows" — but the symbol
// must exist for the neutral wiring to compile.
func spawnRestartSuccessor() error {
	return errors.New("restart successor spawn is windows-only")
}
