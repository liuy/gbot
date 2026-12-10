package engine

import (
	"context"
	"time"
)

// The expect contract: when a caller passes `expect` to get_window_state or
// list_windows the engine re-observes until the expectation matches, its
// budget expires, or the caller ctx ends. The JS never polls — the engine
// owns every wait. Both knobs are vars so tests can shrink them (the
// staleAfter pattern).

var (
	expectBudget       = 3 * time.Second
	expectPollInterval = 200 * time.Millisecond
)

// expectMatched reports whether obs carries expect: case-insensitive
// substring, "|" splits alternatives. Empty expect always matches.
func expectMatched(obs, expect string) bool {
	return ParseQuery(expect).Matches(obs)
}

// waitExpect re-runs fn until its observation matches expect, the budget is
// spent, or ctx ends. Returns matched + waited.
func waitExpect(ctx context.Context, expect string, fn func() string) (bool, time.Duration) {
	start := time.Now()
	deadline := start.Add(expectBudget)
	for {
		if expectMatched(fn(), expect) {
			return true, time.Since(start)
		}
		if ctx.Err() != nil {
			return false, time.Since(start)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, time.Since(start)
		}
		pause := expectPollInterval
		if remaining < pause {
			pause = remaining
		}
		select {
		case <-ctx.Done():
			return false, time.Since(start)
		case <-time.After(pause):
		}
	}
}
