//go:build windows

package win32

import (
	"os/exec"
	"testing"
	"time"
)

func TestRestoreForegroundPollingProcsResolve(t *testing.T) {
	// Phase 1 exercises the exact proc lookups the live daemon panicked on
	// (WaitForInputIdle was declared against kernel32.dll; the export lives
	// in user32.dll): OpenProcess → WaitForInputIdle → CloseHandle against
	// a real probe process. prev=1 is a dead hwnd, so Phase 2 polls out at
	// its 3s deadline without touching the desktop.
	cmd := exec.Command("cmd", "/c", "ping -n 5 127.0.0.1 >nul")
	if err := cmd.Start(); err != nil {
		t.Fatalf("spawn probe process: %v", err)
	}
	pid := uint32(cmd.Process.Pid)
	done := make(chan struct{})
	var panicked any
	go func() {
		defer close(done)
		defer func() { panicked = recover() }()
		RestoreForegroundPollingBestEffort(1, pid)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("RestoreForegroundPollingBestEffort did not return within 10s")
	}
	if panicked != nil {
		t.Fatalf("restore polling panicked: %v", panicked)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("probe process wait: %v", err)
	}
}
