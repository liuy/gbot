package app

import (
	"errors"
	"testing"
)

// restartGateSpawn takes goos as a parameter precisely so linux tests
// exercise the windows decision without faking the OS.

// Where an upgrader exists the tableflip handover wins: the returned gate
// must trigger upg.Upgrade, never the spawn-and-wait path.
func TestRestartGateSpawn_TableflipPreferred(t *testing.T) {
	// The upgrade path flips the package-level handedOver flag; reset at the
	// top so this test proves THIS call set it, not an earlier one.
	handedOver.Store(false)
	t.Cleanup(func() { handedOver.Store(false) })

	upg := &fakeUpgrader{}
	spawned := 0
	shutdowns := 0
	gate := restartGateSpawn("windows", upg, true, func() { shutdowns++ }, func() error { spawned++; return nil })

	if gate == nil {
		t.Fatal("gate = nil with a non-nil upgrader, want the tableflip trigger")
	}
	if err := gate(); err != nil {
		t.Fatalf("gate: %v", err)
	}
	if upg.upgradeCalls.Load() != 1 {
		t.Errorf("Upgrade calls = %d, want 1", upg.upgradeCalls.Load())
	}
	if spawned != 0 {
		t.Errorf("spawn called %d times, want 0 (tableflip wins)", spawned)
	}
	if shutdowns != 0 {
		t.Errorf("shutdown called %d times, want 0 (the handover exit is tableflip's)", shutdowns)
	}
	if !handedOver.Load() {
		t.Error("handedOver must flip before the fork (the child rewrites the PID file mid-boot)")
	}
}

// The Windows spawn-and-wait gate: spawn the successor first, then trigger
// the shutdown — order matters, an early shutdown would kill the daemon
// with no successor in place.
func TestRestartGateSpawn_WindowsSpawnThenShutdown(t *testing.T) {
	var order []string
	gate := restartGateSpawn("windows", nil, true,
		func() { order = append(order, "shutdown") },
		func() error { order = append(order, "spawn"); return nil })

	if gate == nil {
		t.Fatal("gate = nil for a windows daemon with shutdown wiring, want the spawn-and-wait trigger")
	}
	if err := gate(); err != nil {
		t.Fatalf("gate: %v", err)
	}
	if len(order) != 2 || order[0] != "spawn" || order[1] != "shutdown" {
		t.Errorf("call order = %v, want [spawn shutdown] (the successor must exist before the exit chain fires)", order)
	}
}

// A failed spawn leaves this process serving: no shutdown may fire (the
// daemon would die with no successor), and the error must propagate so the
// GET payload's phase=failed surfaces it.
func TestRestartGateSpawn_SpawnFailureSkipsShutdown(t *testing.T) {
	spawnErr := errors.New("spawn failed")
	shutdowns := 0
	gate := restartGateSpawn("windows", nil, true, func() { shutdowns++ }, func() error { return spawnErr })

	if err := gate(); !errors.Is(err, spawnErr) {
		t.Fatalf("gate error = %v, want the spawn error propagated", err)
	}
	if shutdowns != 0 {
		t.Errorf("shutdown called %d times after a failed spawn, want 0 (keep serving)", shutdowns)
	}
}

// The gap surfaces stay nil — the same 501 as before this feature: unix
// without an upgrader, and any TUI-mode daemon.
func TestRestartGateSpawn_GapsReturnNil(t *testing.T) {
	if gate := restartGateSpawn("linux", nil, true, func() {}, func() error { return nil }); gate != nil {
		t.Error("gate != nil for a unix daemon without an upgrader, want nil (501 surface)")
	}
	if gate := restartGateSpawn("windows", nil, false, func() {}, func() error { return nil }); gate != nil {
		t.Error("gate != nil for TUI mode, want nil (hot-restart is daemon-only)")
	}
	if gate := restartGateSpawn("windows", nil, true, nil, func() error { return nil }); gate != nil {
		t.Error("gate != nil without shutdown wiring, want nil (an exit with no trigger would strand the PID lock)")
	}
}

// The tableflip branch must also stay nil-gated: TUI mode with an upgrader
// keeps upgradeGate's own nil (upgradeGate(upg, false)).
func TestRestartGateSpawn_TableflipTUIStaysNil(t *testing.T) {
	if gate := restartGateSpawn("linux", &fakeUpgrader{}, false, func() {}, func() error { return nil }); gate != nil {
		t.Error("gate != nil for a TUI upgrader, want nil (upgradeGate refuses TUI mode)")
	}
}

// Off windows the spawn stub is never called by the gate, but the neutral
// wiring needs the symbol: calling it directly must yield the documented
// error, not a panic.
func TestSpawnRestartSuccessor_OffWindowsStub(t *testing.T) {
	err := spawnRestartSuccessor()
	if err == nil {
		t.Fatal("spawnRestartSuccessor off windows = nil, want the windows-only error")
	}
	if err.Error() != "restart successor spawn is windows-only" {
		t.Errorf("err = %v, want the exact windows-only sentence", err)
	}
}
