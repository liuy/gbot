package launch

import (
	"errors"
	"testing"
	"time"
)

// comretry_test.go pins the STA retry loop off-guest: the loop's decisions
// (which HRESULT retries, which is terminal, where exhaustion lands) are
// pure logic driven here by injected hr classifications.

// staRetryProbe counts the loop's observable outputs: attempts and the
// inter-attempt sleeps (the pacing seam replaces real sleeps).
type staRetryProbe struct {
	calls  int
	sleeps int
}

func withFastSTARetry(t *testing.T) *staRetryProbe {
	t.Helper()
	prevSleep, prevFn := staRetrySleep, staRetrySleepFn
	staRetrySleep = 0
	p := &staRetryProbe{}
	staRetrySleepFn = func(time.Duration) { p.sleeps++ }
	t.Cleanup(func() { staRetrySleep, staRetrySleepFn = prevSleep, prevFn })
	return p
}

// fakeSTAAttempt replays a fixed classification sequence; each entry maps to
// the error com.go would wire for it (typed for CHANGED_MODE, plain text for
// the terminal failure).
func fakeSTAAttempt(seq []staInitResult, calls *int) func() (staInitResult, error) {
	return func() (staInitResult, error) {
		if *calls >= len(seq) {
			panic("fakeSTAAttempt ran past its sequence")
		}
		res := seq[*calls]
		*calls++
		switch res {
		case staInitChangedMode:
			return res, &staChangedModeError{hr: rpcEChangedMode}
		case staInitFailed:
			return res, errors.New("COM STA init failed: hr=0x8000ffff")
		}
		return res, nil
	}
}

func TestSTARetry_LandsOnCleanThreadAfterChangedModes(t *testing.T) {
	p := withFastSTARetry(t)
	seq := []staInitResult{staInitChangedMode, staInitChangedMode, staInitOK}
	if err := staRetry(fakeSTAAttempt(seq, &p.calls)); err != nil {
		t.Fatalf("staRetry = %v, want nil after two CHANGED_MODE misses", err)
	}
	// Literal bounds: 3 attempts and exactly the 2 sleeps between them —
	// never a sleep before the first attempt.
	if p.calls != 3 || p.sleeps != 2 {
		t.Fatalf("calls=%d sleeps=%d, want 3 attempts and 2 inter-attempt sleeps", p.calls, p.sleeps)
	}
}

func TestSTARetry_ChangedModeExhaustionReturnsTypedError(t *testing.T) {
	p := withFastSTARetry(t)
	// The bound is 8 by design (8 attempts over ~140ms); the test pins the
	// literal, not the constant, so a mutated bound cannot pass itself.
	seq := make([]staInitResult, 8)
	for i := range seq {
		seq[i] = staInitChangedMode
	}
	err := staRetry(fakeSTAAttempt(seq, &p.calls))
	if err == nil {
		t.Fatal("staRetry = nil, want the typed exhaustion error")
	}
	var cme *staChangedModeError
	if !errors.As(err, &cme) {
		t.Fatalf("err %T is not *staChangedModeError: %v", err, err)
	}
	if cme.hr != rpcEChangedMode {
		t.Fatalf("hr = 0x%08x, want 0x80010106", cme.hr)
	}
	if got, want := err.Error(), "COM STA init failed: hr=0x80010106"; got != want {
		t.Fatalf("err = %q, want %q", got, want)
	}
	if p.calls != 8 || p.sleeps != 7 {
		t.Fatalf("calls=%d sleeps=%d, want 8 attempts and 7 sleeps", p.calls, p.sleeps)
	}
}

func TestSTARetry_OtherFailureIsTerminal(t *testing.T) {
	p := withFastSTARetry(t)
	// A CHANGED_MODE miss retries once, then the non-CHANGED failure must
	// stop the loop — a wrong hr is not a clean-thread problem.
	seq := []staInitResult{staInitChangedMode, staInitFailed}
	err := staRetry(fakeSTAAttempt(seq, &p.calls))
	if err == nil {
		t.Fatal("staRetry = nil, want the terminal init error")
	}
	if got, want := err.Error(), "COM STA init failed: hr=0x8000ffff"; got != want {
		t.Fatalf("err = %q, want %q", got, want)
	}
	if p.calls != 2 || p.sleeps != 1 {
		t.Fatalf("calls=%d sleeps=%d, want 2 attempts (retry once, then stop) and 1 sleep", p.calls, p.sleeps)
	}

	p = withFastSTARetry(t)
	err = staRetry(fakeSTAAttempt([]staInitResult{staInitFailed}, &p.calls))
	if err == nil || p.calls != 1 || p.sleeps != 0 {
		t.Fatalf("calls=%d sleeps=%d err=%v, want 1 attempt, no sleep, and the error", p.calls, p.sleeps, err)
	}
}

func TestSTARetry_FirstAttemptSuccessRunsOnce(t *testing.T) {
	p := withFastSTARetry(t)
	if err := staRetry(fakeSTAAttempt([]staInitResult{staInitOK}, &p.calls)); err != nil {
		t.Fatalf("staRetry = %v, want nil", err)
	}
	if p.calls != 1 || p.sleeps != 0 {
		t.Fatalf("calls=%d sleeps=%d, want 1 attempt and no sleep", p.calls, p.sleeps)
	}
}

func TestSTARetry_FnErrorSurvivesTheSuccessfulInit(t *testing.T) {
	// DoSTA wraps fn inside the settled attempt: a settled init must hand
	// fn's own error back, not swallow it as success.
	p := withFastSTARetry(t)
	want := errors.New("fn failed inside the STA")
	seq := []staInitResult{staInitChangedMode, staInitOK}
	err := staRetry(func() (staInitResult, error) {
		res := seq[p.calls]
		p.calls++
		if res == staInitChangedMode {
			return res, &staChangedModeError{hr: rpcEChangedMode}
		}
		return res, want
	})
	if !errors.Is(err, want) {
		t.Fatalf("staRetry = %v, want fn's own error", err)
	}
	if p.calls != 2 {
		t.Fatalf("attempts = %d, want 2", p.calls)
	}
}

func TestSTARetryDefaultPacing(t *testing.T) {
	// Reads the unrestored default: the withFastSTARetry-based tests put it
	// back via t.Cleanup, so this holds wherever it runs (tests are
	// sequential). The value is behavior — 8 attempts over ~140ms.
	if staRetrySleep != 20*time.Millisecond {
		t.Fatalf("staRetrySleep = %v, want 20ms", staRetrySleep)
	}
}

func TestSTAInitClassify(t *testing.T) {
	for _, r := range []struct {
		hr   uintptr
		want staInitResult
	}{
		{0, staInitOK}, // S_OK
		{1, staInitOK}, // S_FALSE — already STA here, still usable
		{0x80010106, staInitChangedMode},
		{0x8000FFFF, staInitFailed},
		{0x80070005, staInitFailed}, // E_ACCESSDENIED
		{0xFFFFFFFF, staInitFailed}, // int32 -1: still a failing HRESULT
	} {
		if got := staInitClassify(r.hr); got != r.want {
			t.Fatalf("staInitClassify(0x%08x) = %v, want %v", r.hr, got, r.want)
		}
	}
}
