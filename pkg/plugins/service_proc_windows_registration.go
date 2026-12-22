//go:build windows

package plugins

// pidAlive is always false on Windows: there is no cheap signal-0 probe for a
// process we did not create, so the liveness of a registered record (which
// keys on it) is a unix behavior. A Windows daemon restart spawns the service
// fresh; a leftover process from a crashed predecessor loses the port race
// and surfaces as the spawn failure the card already shows.
func pidAlive(pid int) bool {
	return false
}

// recordAlive mirrors the unix helper: a spawned record still trusts its own
// Wait. A registered record reads as alive: with no pid probe, the unix
// shape would report every hot reconcile false and respawn a healthy serve;
// the health probe stays the only death signal, and its transport failures
// already mean "left alone".
func recordAlive(p *serviceProc) bool {
	if p.cmd != nil {
		return p.alive()
	}
	return true
}

// pidRunsBinary is always false on Windows: no portable read of another
// process's image path exists here, so registration never trusts a stale pid
// and a Windows daemon restart spawns the service fresh (see pidAlive).
func pidRunsBinary(pid int, binPath string) bool {
	return false
}

// terminatePIDGroup mirrors terminateProc for a bare pid. Windows stops
// processes through the tree-kill (killGroup) only; there is no graceful
// group signal, so this is killGroup directly.
func terminatePIDGroup(pid int) {
	killGroup(pid)
}
