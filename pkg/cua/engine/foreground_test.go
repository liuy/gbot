package engine

import "testing"

// Ports of win32/windows.rs's post_action_foreground_allowed table.

func relation(exactMatch, samePID, ownershipReaches bool) ForegroundRelation {
	return ForegroundRelation{
		ExactMatch:             exactMatch,
		TargetIdentityLive:     true,
		ActualLive:             true,
		ActualVisible:          true,
		SamePID:                samePID,
		OwnershipReachesTarget: ownershipReaches,
	}
}

func TestForeground_ExactOrOwnedModalAllowed(t *testing.T) {
	if !PostActionForegroundAllowed(relation(true, true, false)) {
		t.Fatal("exact match must be allowed")
	}
	if !PostActionForegroundAllowed(relation(false, true, true)) {
		t.Fatal("owned modal must be allowed")
	}
}

func TestForeground_OwnerChainReachesTarget(t *testing.T) {
	owners := map[uint64]uint64{30: 20, 20: 10}
	if !OwnerChainReachesTarget(10, 30, func(hwnd uint64) (uint64, bool) {
		o, ok := owners[hwnd]
		return o, ok
	}) {
		t.Fatal("30→20→10 must reach 10")
	}
}

func TestForeground_SiblingAndForeignDenied(t *testing.T) {
	if PostActionForegroundAllowed(relation(false, true, false)) {
		t.Fatal("unrelated same-pid sibling must be denied")
	}
	if PostActionForegroundAllowed(relation(false, false, true)) {
		t.Fatal("foreign foreground must be denied")
	}
	if OwnerChainReachesTarget(10, 30, func(hwnd uint64) (uint64, bool) {
		if hwnd == 30 {
			return 40, true
		}
		return 0, false
	}) {
		t.Fatal("chain leaving the target must be denied")
	}
}

func TestForeground_DismissedOwnedModalReturnsToOwnerOnly(t *testing.T) {
	dismissed := relation(false, true, false)
	dismissed.TargetIdentityLive = false
	dismissed.TargetDismissed = true
	dismissed.ActualIsPriorOwner = true
	if !PostActionForegroundAllowed(dismissed) {
		t.Fatal("dismissed owned modal returning to its owner must be allowed")
	}
	dismissed.ActualIsPriorOwner = false
	if PostActionForegroundAllowed(dismissed) {
		t.Fatal("returning elsewhere must be denied")
	}
	dismissed.ActualIsPriorOwner = true
	dismissed.SamePID = false
	if PostActionForegroundAllowed(dismissed) {
		t.Fatal("cross-process owner must be denied")
	}
}

func TestForeground_ClickDismissesUnownedTargetAcceptsAnyForeground(t *testing.T) {
	closed := relation(false, false, false)
	closed.TargetIdentityLive = false
	closed.TargetDismissed = true
	closed.ActualLive = false
	closed.ActualVisible = false
	if PostActionForegroundAllowed(closed) {
		t.Fatal("dismissed unowned target without the click flag must be denied")
	}
	closed.ClickDismissedUnownedTgt = true
	if !PostActionForegroundAllowed(closed) {
		t.Fatal("the click dismissal flag accepts any foreground")
	}
}

func TestForeground_TargetDismissedTable(t *testing.T) {
	p42 := uint32(42)
	p43 := uint32(43)
	if !TargetDismissed(nil, 42, false) {
		t.Fatal("destroyed target counts as dismissed")
	}
	if !TargetDismissed(&p42, 42, true) {
		t.Fatal("same pid hidden counts as dismissed")
	}
	if TargetDismissed(&p42, 42, false) {
		t.Fatal("same pid visible is not dismissed")
	}
	if TargetDismissed(&p43, 42, true) {
		t.Fatal("another pid is not dismissed")
	}
}

func TestForeground_StaleReusedInvisibleOrCyclicDenied(t *testing.T) {
	stale := relation(false, true, true)
	stale.TargetIdentityLive = false
	if PostActionForegroundAllowed(stale) {
		t.Fatal("stale identity must be denied")
	}
	stale.TargetIdentityLive = true
	stale.ActualLive = false
	if PostActionForegroundAllowed(stale) {
		t.Fatal("dead actual must be denied")
	}
	stale.ActualLive = true
	stale.ActualVisible = false
	if PostActionForegroundAllowed(stale) {
		t.Fatal("invisible actual must be denied")
	}
	// A cyclic owner chain never reaches the target.
	if OwnerChainReachesTarget(10, 30, func(uint64) (uint64, bool) { return 30, true }) {
		t.Fatal("cyclic chain must be denied")
	}
}

func TestZIndexFromFrontToBack(t *testing.T) {
	var got []int
	for i := 0; i < 3; i++ {
		got = append(got, ZIndexFromFrontToBack(3, i))
	}
	if got[0] != 2 || got[1] != 1 || got[2] != 0 {
		t.Fatalf("z indices = %v, want [2 1 0]", got)
	}
	if ZIndexFromFrontToBack(0, 0) != 0 {
		t.Fatal("empty list clamps to 0")
	}
	if ZIndexFromFrontToBack(3, 7) != 0 {
		t.Fatal("out-of-range position clamps to 0")
	}
}
