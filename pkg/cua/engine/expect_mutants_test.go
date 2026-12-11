package engine

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// expect_mutants_test.go pins waitExpect's clock arithmetic. The wall-clock
// brackets in expect_test.go absorb a ±1 comparison or a swapped clamp at
// their boundaries, so the waits here run in a synctest bubble where every
// sleep is exact and the waited duration asserts an exact value.

// A ctx that is already canceled still pays the observation function's cost
// before the immediate return: the waited duration reports it.
func TestWaitExpect_CanceledWaitedTracksObservationCost(t *testing.T) {
	shrinkExpect(t, 80*time.Millisecond, 20*time.Millisecond)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		matched, waited := waitExpect(ctx, "x", func() string {
			time.Sleep(5 * time.Millisecond)
			return "no"
		})
		if matched {
			t.Fatal("a canceled ctx must not report a match")
		}
		if waited != 5*time.Millisecond {
			t.Fatalf("waited = %v, want the observation's 5ms", waited)
		}
	})
}

// The poll cadence sleeps the interval, never the remaining budget: a match
// on the second observation lands one poll in.
func TestWaitExpect_SecondObservationWaitsOnePoll(t *testing.T) {
	shrinkExpect(t, 80*time.Millisecond, 20*time.Millisecond)
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		matched, waited := waitExpect(context.Background(), "yes", func() string {
			calls++
			if calls >= 2 {
				return "yes"
			}
			return "no"
		})
		if !matched || waited != 20*time.Millisecond {
			t.Fatalf("matched = %v waited = %v, want a match after one 20ms poll", matched, waited)
		}
	})
}

// A never-matching observation expires exactly at the budget: the final
// sleep is the truncated remainder, so 50ms/20ms waits land on 50, not on
// the 60 a full final poll would cost.
func TestWaitExpect_ExpiryWaitedIsExactlyTheBudget(t *testing.T) {
	shrinkExpect(t, 50*time.Millisecond, 20*time.Millisecond)
	synctest.Test(t, func(t *testing.T) {
		matched, waited := waitExpect(context.Background(), "x", func() string { return "no" })
		if matched {
			t.Fatal("an expired budget must not report a match")
		}
		if waited != 50*time.Millisecond {
			t.Fatalf("waited = %v, want exactly the 50ms budget", waited)
		}
	})
}

// A ctx canceled mid-sleep returns the moment the cancel fires, not at the
// poll boundary.
func TestWaitExpect_MidWaitCancelReturnsAtOnce(t *testing.T) {
	shrinkExpect(t, 200*time.Millisecond, 50*time.Millisecond)
	var matched bool
	var waited time.Duration
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		time.AfterFunc(30*time.Millisecond, cancel)
		done := make(chan struct{})
		go func() {
			defer close(done)
			matched, waited = waitExpect(ctx, "x", func() string { return "no" })
		}()
		<-done
	})
	if matched {
		t.Fatal("a canceled wait must not report a match")
	}
	if waited != 30*time.Millisecond {
		t.Fatalf("waited = %v, want the 30ms until the cancel", waited)
	}
}
