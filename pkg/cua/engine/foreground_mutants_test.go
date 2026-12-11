package engine

import "testing"

// foreground_mutants_test.go pins the owner-chain walk's hop budget and the
// allowed table's dismissed-modal conjunct.

// The hop budget is exactly 64: a chain that reaches its target on hop 64
// resolves, one that would only reach on hop 65 does not.
func TestOwnerChainReachesTarget_HopBudgetIsExactlySixtyFour(t *testing.T) {
	succ := func(hwnd uint64) (uint64, bool) { return hwnd + 1, true }
	if !OwnerChainReachesTarget(65, 1, succ) {
		t.Fatal("a chain reaching on hop 64 must resolve")
	}
	if OwnerChainReachesTarget(66, 1, succ) {
		t.Fatal("a chain that only reaches on hop 65 must not resolve")
	}
}

// An exhausted chain never reports reaching hwnd 0, even though the failed
// probe leaves a zero owner in hand.
func TestOwnerChainReachesTarget_ExhaustedChainNeverReachesZero(t *testing.T) {
	owners := func(hwnd uint64) (uint64, bool) {
		if hwnd == 30 {
			return 40, true
		}
		return 0, false
	}
	if OwnerChainReachesTarget(0, 30, owners) {
		t.Fatal("a chain ending in a failed probe must not resolve")
	}
}

// The dismissed-modal arm needs TargetDismissed itself: a prior-owner
// foreground without a dismissal is not an allowed modal return.
func TestPostActionForegroundAllowed_PriorOwnerWithoutDismissalDenied(t *testing.T) {
	r := relation(false, true, false)
	r.TargetIdentityLive = false
	r.TargetDismissed = false
	r.ActualIsPriorOwner = true
	if PostActionForegroundAllowed(r) {
		t.Fatal("a prior-owner foreground without a dismissed target must be denied")
	}
}
