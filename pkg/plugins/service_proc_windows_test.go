//go:build windows

package plugins

import (
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// killedStatus and refusedErr are the two tokens the two OSes spell
// differently; every platform-neutral test names them instead of a literal.
// WSAECONNREFUSED rather than syscall.ECONNREFUSED: the latter is an invented
// APPLICATION_ERROR-based constant Errno.Is never maps to the 10061 a refused
// connectex returns.
const (
	killedStatus = "exit status 1"
	refusedErr   = windows.WSAECONNREFUSED
)

// killTestService is taskkill /F: TerminateProcess, the one hard kill Windows has.
func killTestService(t *testing.T, pid int) {
	t.Helper()
	if err := killGroupCommand(pid).Run(); err != nil {
		t.Fatalf("taskkill %d: %v", pid, err)
	}
}

// assertProcessGone fails while pid can still be opened: a stopped service
// must be terminated and reaped, not merely asked to go.
func assertProcessGone(t *testing.T, pid int) {
	t.Helper()
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err == nil {
		_ = windows.CloseHandle(h)
		t.Errorf("process %d can still be opened", pid)
	}
}

// Same assertions as TestSpawnPipesHidesConsole: the windowsgui parent plus a
// child without CREATE_NO_WINDOW would allocate a visible console.
func TestStartServiceProc_HidesConsole(t *testing.T) {
	p, _, _ := startFakeService(t, "")
	if p.cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr = nil, want console-hiding attrs")
	}
	if !p.cmd.SysProcAttr.HideWindow {
		t.Error("HideWindow = false, want true")
	}
	if p.cmd.SysProcAttr.CreationFlags&createNoWindow == 0 {
		t.Errorf("CreationFlags = %#x, want CREATE_NO_WINDOW bit set", p.cmd.SysProcAttr.CreationFlags)
	}
}

// The Windows stop is TerminateProcess at once (CTRL_BREAK needs a console
// the windowsgui parent and the CREATE_NO_WINDOW child do not have), whose
// exit code is 1 — never the helper's own 0.
func TestStopProc_WindowsTerminates(t *testing.T) {
	p, _, _ := startFakeService(t, "")
	stopProc(p, 5*time.Second)
	if got := p.exitStatus(); got != killedStatus {
		t.Errorf("exitStatus() = %q, want %s", got, killedStatus)
	}
}
