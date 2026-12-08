package engine

// Pure foreground relation logic, port of win32/windows.rs
// post_action_foreground_allowed and its helpers. The windows backend
// assembles the relation from live probes; the table itself is tested on
// Linux with upstream's table.

// ForegroundTarget snapshots the exact target identity and owner before
// global input is sent (upstream capture_foreground_target).
type ForegroundTarget struct {
	Hwnd  uint64
	PID   uint32
	Owner uint64 // 0 = no owner
	// HasOwner distinguishes "no owner" from an owner whose HWND is 0
	// (impossible in practice, but the windows probe returns it as ok=false).
	HasOwner bool
}

// ForegroundRelation is the live probe result the allowed-table consumes
// (upstream PostActionForegroundRelation).
type ForegroundRelation struct {
	ExactMatch               bool
	TargetIdentityLive       bool
	TargetDismissed          bool
	ActualLive               bool
	ActualVisible            bool
	SamePID                  bool
	OwnershipReachesTarget   bool
	ActualIsPriorOwner       bool
	ClickDismissedUnownedTgt bool
}

// PostActionForegroundAllowed ports the table verbatim: the foreground after
// an input action is accepted when the click dismissed an unowned target, or
// the actual window is a live, visible, same-process exact match / owned
// modal, or a dismissed owned modal whose foreground returned to the
// snapshotted same-process owner.
func PostActionForegroundAllowed(r ForegroundRelation) bool {
	return r.ClickDismissedUnownedTgt ||
		(r.ActualLive && r.ActualVisible && r.SamePID &&
			((r.TargetIdentityLive && (r.ExactMatch || r.OwnershipReachesTarget)) ||
				(r.TargetDismissed && r.ActualIsPriorOwner)))
}

// TargetDismissed ports upstream target_dismissed: a dismissed target is
// destroyed (currentPID unknown), or, after a click, is the same window and
// now hidden — a common dialog hides itself on OK or Save and is destroyed
// only later.
func TargetDismissed(currentPID *uint32, snapshotPID uint32, hidden bool) bool {
	if currentPID == nil {
		return true
	}
	return *currentPID == snapshotPID && hidden
}

// OwnerChainReachesTarget walks the GW_OWNER chain from actual toward target
// (≤ 64 hops, cycle-safe), reporting whether the chain reaches it.
func OwnerChainReachesTarget(target, actual uint64, ownerOf func(uint64) (uint64, bool)) bool {
	current := actual
	for i := 0; i < 64; i++ {
		owner, ok := ownerOf(current)
		if !ok {
			return false
		}
		if owner == target {
			return true
		}
		if owner == current || owner == actual {
			return false
		}
		current = owner
	}
	return false
}
