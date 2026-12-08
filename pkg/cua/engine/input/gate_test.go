package input

import (
	"testing"
	"time"
)

// gate_test.go pins the activation-gate decision table off-guest: which
// observation assists, which settles, which refuses honestly.

func TestGateDecisionFor(t *testing.T) {
	const gate = uint64(0xc205be)
	for _, r := range []struct {
		name               string
		foreground, active uint64
		queueReadable      bool
		want               gateDecision
	}{
		// Foreground already names the target, its queue has not joined
		// (active/focus 0) — assist.
		{"foreground held, queue not joined", gate, 0, true, gateAssist},
		// Same queue shows another window active — still not joined.
		{"foreground held, other window active", gate, 0xdead, true, gateAssist},
		// Queue joined: the target's thread processed its activation.
		{"queue active on the gate window", gate, gate, true, gateSettled},
		// Foreground moved away: assisting cannot help, refuse.
		{"foreground lost to none", 0, 0, true, gateRefuse},
		{"foreground lost to a foreign window", 0x99, 0, true, gateRefuse},
		// GUITHREADINFO failed (window gone): nothing to assist.
		{"queue unreadable", gate, 0, false, gateRefuse},
		// Degenerate gate: no window to wait on.
		{"zero gate window", 0, 0, true, gateRefuse},
	} {
		if got := gateDecisionFor(r.foreground, gate, r.active, r.queueReadable); got != r.want {
			t.Fatalf("%s: gateDecisionFor(fg=0x%x, gate=0x%x, active=0x%x, readable=%v) = %v, want %v",
				r.name, r.foreground, gate, r.active, r.queueReadable, got, r.want)
		}
	}
}

func TestGateDecisionFor_ZeroGateWindowRefuses(t *testing.T) {
	// A zero gate window must refuse even when it "matches" the foreground
	// (GetForegroundWindow returns 0 when no window is foreground).
	if got := gateDecisionFor(0, 0, 0, true); got != gateRefuse {
		t.Fatalf("gateDecisionFor(0, 0, 0, true) = %v, want gateRefuse", got)
	}
}

func TestGateAssistBounds(t *testing.T) {
	// The re-check budget is bounded: two extra rounds of 250ms after the
	// 500ms gate budget.
	if activationAssistChecks != 2 {
		t.Fatalf("activationAssistChecks = %d, want 2", activationAssistChecks)
	}
	if activationAssistCheckTimeout != 250*time.Millisecond {
		t.Fatalf("activationAssistCheckTimeout = %v, want 250ms", activationAssistCheckTimeout)
	}
}
