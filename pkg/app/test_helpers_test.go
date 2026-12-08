package app

import (
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// Helpers shared by unix-tagged suites (upgrade_unix_test.go etc.) and
// untagged test files: the GOOS=windows vet type-checks the latter without
// the former.

// fakeUpgrader records Upgrade() calls without touching tableflip — the
// one-upgrader-per-process constraint forbids a second tableflip.New here.
type fakeUpgrader struct {
	upgradeCalls atomic.Int32
	err          error  // returned by Upgrade when non-nil
	during       func() // invoked inside Upgrade — mid-call sampling
}

func (f *fakeUpgrader) Listen(network, addr string) (net.Listener, error) { return nil, nil }
func (f *fakeUpgrader) Ready() error                                      { return nil }
func (f *fakeUpgrader) Exit() <-chan struct{}                             { return nil }
func (f *fakeUpgrader) HasParent() bool                                   { return false }
func (f *fakeUpgrader) Stop()                                             {}
func (f *fakeUpgrader) Upgrade() error {
	f.upgradeCalls.Add(1)
	if f.during != nil {
		f.during()
	}
	return f.err
}

// waitForAppLogCount blocks until n records with msg have landed, so a
// signal-driven handler (which logs from its own goroutine) can be counted.
func waitForAppLogCount(t *testing.T, h *appLogHandler, msg string, n int) []appLogRec {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second) // REAL-TIME — signal handler goroutine
	for time.Now().Before(deadline) {
		if recs := h.find(msg); len(recs) >= n {
			return recs
		}
		time.Sleep(10 * time.Millisecond) // REAL-TIME
	}
	return h.find(msg)
}
