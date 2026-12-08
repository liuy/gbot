//go:build windows

package launch

import (
	"errors"
	"sync/atomic"
	"testing"
)

func TestDoSTA_RetriesChangedModeOnFreshThreads(t *testing.T) {
	withFastSTARetry(t)
	prev := coInitExSTA
	var calls atomic.Int32
	coInitExSTA = func(uint32) uintptr {
		// Two CHANGED_MODE misses, then a hit: fn must run exactly once,
		// on the thread whose init succeeded.
		if c := calls.Add(1); c <= 2 {
			return rpcEChangedMode
		}
		return 0
	}
	t.Cleanup(func() { coInitExSTA = prev })

	ran := make(chan struct{}, 1)
	err := DoSTA(func() error {
		ran <- struct{}{}
		return nil
	})
	if err != nil {
		t.Fatalf("DoSTA = %v, want nil after the retries", err)
	}
	select {
	case <-ran:
	default:
		t.Fatal("fn never ran although the third init succeeded")
	}
	if c := calls.Load(); c != 3 {
		t.Fatalf("CoInitializeEx calls = %d, want 3", c)
	}
}

func TestDoSTA_ChangedModeExhaustionIsTypedError(t *testing.T) {
	withFastSTARetry(t)
	prev := coInitExSTA
	var calls atomic.Int32
	coInitExSTA = func(uint32) uintptr {
		calls.Add(1)
		return rpcEChangedMode
	}
	t.Cleanup(func() { coInitExSTA = prev })

	err := DoSTA(func() error {
		t.Error("fn ran on a thread that never initialized STA")
		return nil
	})
	if err == nil {
		t.Fatal("DoSTA = nil, want the typed exhaustion error")
	}
	var cme *staChangedModeError
	if !errors.As(err, &cme) {
		t.Fatalf("err %T is not *staChangedModeError: %v", err, err)
	}
	if got, want := err.Error(), "COM STA init failed: hr=0x80010106"; got != want {
		t.Fatalf("err = %q, want %q", got, want)
	}
	if c := calls.Load(); c != 8 {
		t.Fatalf("CoInitializeEx calls = %d, want 8 (the exhaustion bound, pinned literally)", c)
	}
}

func TestDoSTA_OtherHrFailsWithoutRetry(t *testing.T) {
	prev := coInitExSTA
	var calls atomic.Int32
	coInitExSTA = func(uint32) uintptr {
		calls.Add(1)
		return 0x80070005
	}
	t.Cleanup(func() { coInitExSTA = prev })

	err := DoSTA(func() error { return nil })
	if err == nil || err.Error() != "COM STA init failed: hr=0x80070005" {
		t.Fatalf("err = %v, want exact terminal init error", err)
	}
	if c := calls.Load(); c != 1 {
		t.Fatalf("CoInitializeEx calls = %d, want 1 (terminal, no retry)", c)
	}
}
