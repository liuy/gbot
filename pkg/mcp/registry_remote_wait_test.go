package mcp

import (
	"testing"
	"time"
)

// waitRemoteForTest blocks until the detached remote batch from the latest
// ConnectAll finishes, or fails the test at a hard deadline — a test must
// never hang on a background goroutine. Boot must never do this wait; not
// waiting is the fix.
func (r *Registry) waitRemoteForTest(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		r.remoteWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second): // REAL-TIME: hang guard for the background batch
		t.Fatal("remote background batch did not finish within 15s")
	}
}
