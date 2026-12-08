package app

import (
	"sync/atomic"
	"testing"
)

// The daemon's signal-exit goroutine calls os.Exit(0), which skips the
// deferred Instance.Cleanup — so the MCP registry close must be wired into
// the goroutine itself. These tests pin that wiring.
// osExit is a package-level var and production never calls signal.Stop, so
// every Start() in this package leaves a signal goroutine parked on the
// signal package. Assigning the seam from inside a test therefore races with
// those goroutines reading it. The seam is installed once, before any test
// goroutine exists, and routed through an atomic pointer: tests swap the hook,
// never the var. A nil hook means "exit is a no-op", which is also what keeps
// a stray signal from killing the test binary.
var pinExitHook atomic.Pointer[func(int)]

func init() { osExit = pinRouteExit }

func pinRouteExit(code int) {
	if h := pinExitHook.Load(); h != nil {
		(*h)(code)
	}
}

// onExit installs an exit hook for the duration of t.
func onExit(t *testing.T, hook func(code int)) {
	t.Helper()
	prev := pinExitHook.Swap(&hook)
	t.Cleanup(func() { pinExitHook.Store(prev) })
}
