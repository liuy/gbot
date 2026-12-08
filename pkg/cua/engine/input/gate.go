package input

import "time"

// gate.go carries the activation-gate decision the text/key delivery path
// applies after its initial queue-settle poll times out (keyboard.go feeds
// the live observations in). It holds no Win32 calls so the decision is
// testable off-guest. GetForegroundWindow can already name the target while
// its thread's GUITHREADINFO active/focus are still 0 — the window has not
// joined the foreground input queue, and a gate that only refuses there
// fails a healthy delivery (the click ladder's AttachThreadInput-assisted
// rung already resolves the same state).

// activationAssistChecks bounds the post-assist re-check rounds (2 extra).
const activationAssistChecks = 2

// activationAssistCheckTimeout is one re-check round's poll budget.
const activationAssistCheckTimeout = 250 * time.Millisecond

// gateDecision is the activation gate's verdict on one observation.
type gateDecision int

const (
	// gateSettled: the gate window's thread joined the foreground input
	// queue — delivery may proceed.
	gateSettled gateDecision = iota
	// gateAssist: the window still holds the foreground but its queue never
	// became active — apply the AttachThreadInput focus assist, re-check.
	gateAssist
	// gateRefuse: the foreground moved away, or the queue is unreadable
	// (window gone) — the honest refusal, no input sent.
	gateRefuse
)

// gateDecisionFor reads one observation: `foreground` is the current
// GetForegroundWindow, `gateWindow` the window the gate waits on, `active`
// its thread's queue-active HWND as GUITHREADINFO recorded it, `queueReadable`
// whether GUITHREADINFO answered at all. The queue has joined when its
// active HWND is the gate window itself (the same settle condition as
// threadActivationProcessed).
func gateDecisionFor(foreground, gateWindow, active uint64, queueReadable bool) gateDecision {
	if gateWindow == 0 || !queueReadable {
		return gateRefuse
	}
	if active == gateWindow {
		return gateSettled
	}
	if foreground == gateWindow {
		return gateAssist
	}
	return gateRefuse
}
