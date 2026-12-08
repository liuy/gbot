package tui

import (
	"github.com/liuy/gbot/pkg/types"
)

// animateTokenValue moves displayed toward target by one frame. The step is
// proportional to the gap (a tenth, floor 1): fixed steps read as "data
// arrived but not updated" — a 300-token burst at 1/tick took 30s to show —
// while the ratio keeps ~1s of smooth catch-up at any magnitude and clamps
// exactly on the target.
func animateTokenValue(displayed, target int) int {
	if displayed >= target {
		return target
	}
	step := max((target-displayed+9)/10, 1)
	displayed += step
	if displayed > target {
		displayed = target
	}
	return displayed
}

// formatRetryError maps a RetryErrorType to a user-friendly message.
// Source: TS formatAPIError() in services/api/errorUtils.ts
func formatRetryError(errorType string) string {
	switch types.RetryErrorType(errorType) {
	case types.RetryErrorStreamInterrupted:
		return "Connection interrupted"
	case types.RetryErrorStreamEnded:
		return "Connection lost"
	default:
		return "Request timed out. Check your internet connection"
	}
}
