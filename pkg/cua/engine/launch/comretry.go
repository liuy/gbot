package launch

import (
	"fmt"
	"time"
)

// comretry.go carries the CoInitializeEx(STA) retry loop shared by DoSTA
// (com.go) and the shell-launch helper (helper_windows.go). It holds no
// Win32 calls so the loop is testable off-guest: the daemon's pooled OS
// threads can carry uia's MTA anchor, so a goroutine that lands on one can
// never init STA — the loop retries on a fresh thread instead of failing
// (or proceeding on the wrong-mode apartment, where ShellExecuteExW fails
// with "Access is denied.", devblogs.microsoft.com/oldnewthing/20101118-00).

const (
	// RPC_E_CHANGED_MODE: the thread already has an apartment of the other
	// mode. uia's own comInitResult tolerates it for its MTA reads; the
	// shell STA path must not — it retries on a clean thread instead.
	rpcEChangedMode = 0x80010106
)

// staMaxAttempts bounds the clean-thread search: Go spawns OS threads on
// demand, so every retry goroutine can land on a never-COM-initialized
// thread; 8 attempts over ~140ms hit a clean one in practice.
const staMaxAttempts = 8

// staRetrySleep paces the retries.
var staRetrySleep = 20 * time.Millisecond

// staRetrySleepFn is the pacing seam (tests count the inter-attempt sleeps
// instead of waiting them out).
var staRetrySleepFn = time.Sleep

// staInitResult classifies one CoInitializeEx(STA) attempt.
type staInitResult int

const (
	// staInitOK: S_OK (fresh apartment) or S_FALSE (already STA here) —
	// either way this thread can run the shell COM call.
	staInitOK staInitResult = iota
	// staInitChangedMode: the thread anchors the other apartment; a second
	// call on the same thread cannot change that, a fresh thread can.
	staInitChangedMode
	// staInitFailed: any other failing HRESULT — terminal, no retry.
	staInitFailed
)

func hrFailed(hr uintptr) bool { return int32(hr) < 0 }

// staInitClassify maps a CoInitializeEx HRESULT to its retry class.
func staInitClassify(hr uintptr) staInitResult {
	if !hrFailed(hr) {
		return staInitOK
	}
	if hr == rpcEChangedMode {
		return staInitChangedMode
	}
	return staInitFailed
}

// staChangedModeError is the exhaustion result when every attempt landed on
// a wrong-mode thread. The text keeps the shape callers wrap ("App name
// lookup ... is temporarily unavailable: COM STA init failed: hr=...").
type staChangedModeError struct{ hr uintptr }

func (e *staChangedModeError) Error() string {
	return fmt.Sprintf("COM STA init failed: hr=0x%08x", e.hr)
}

// staRetry runs attempt up to staMaxAttempts times, retrying only
// staInitChangedMode; any other failure is terminal. attempt must run its
// CoInitializeEx on a fresh OS thread each call — the apartment binds to
// the thread, so a retry is a new thread, never a second call on the same
// one. A settled attempt's error (fn's own failure) is returned as-is; the
// last attempt's error is returned on exhaustion.
func staRetry(attempt func() (staInitResult, error)) error {
	var last error
	for i := range staMaxAttempts {
		if i > 0 {
			staRetrySleepFn(staRetrySleep)
		}
		res, err := attempt()
		if res == staInitOK {
			return err
		}
		last = err
		if res != staInitChangedMode {
			break
		}
	}
	return last
}
