//go:build !windows

package app

import (
	"os"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The signal goroutine must run the ordered exit on SIGINT through the
// osExit seam. Earlier boots in this process hold their own signal
// registrations, so one signal fans out to every live goroutine: the seam
// parks, so no goroutine slips past it onto a real os.Exit.
//
// Own !windows file, sorted before start_test.go: the SIGINT fan-out must
// land while only this test's boots hold listeners — the upgrade suites
// later in the run register their own SIGUSR2 handlers and are
// order-sensitive to stray signal activity (TestNotifyUpgradeSignal_GatedByBusy).
func TestPinStart_SIGINTRunsExitActions(t *testing.T) {
	t.Setenv("HOME", pinHome(t, pinSettings))
	t.Setenv("GBOT_PPROF_ADDR", "off")
	port := freeTCPPort(t)
	t.Setenv("GBOT_WS_ADDR", "127.0.0.1:"+port)
	startInTempProject(t)
	inst, err := Start(Options{NoTUI: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	shutdownInstance(t, inst)

	exited := make(chan struct{})
	var once sync.Once
	onExit(t, func(code int) {
		if code != 0 {
			t.Errorf("signal exit code = %d, want 0", code)
		}
		once.Do(func() { close(exited) })
		select {} // park: the fan-out goroutines must never reach a real exit
	})
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatalf("kill -INT: %v", err)
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second): // REAL-TIME
		t.Fatal("SIGINT did not reach the osExit seam within 5s — the signal goroutine never wired")
	}
}
