//go:build windows

package mcp

import (
	"os/exec"
	"syscall"
	"testing"
)

// Windows-only: SysProcAttr.HideWindow has no Unix counterpart, so on a Linux
// host these are type-checked by `GOOS=windows go test -c ./pkg/mcp/` but
// never executed.

const createNoWindow = 0x08000000

// Console hiding is not SetProcessGroup's business: the name is the process
// group and Windows has none, so the hook must stay a true no-op. The spawn
// sites that need a hidden console say so themselves (newStdioTransport below;
// plugins spawnPipes has its own test).
func TestSetProcessGroupIsNoOp(t *testing.T) {
	cmd := exec.Command("npx")
	SetProcessGroup(cmd)
	if cmd.SysProcAttr != nil {
		t.Errorf("SysProcAttr = %+v, want nil: no group and no console flags on Windows", cmd.SysProcAttr)
	}
}

func TestSetProcessGroupLeavesExistingAttrsUntouched(t *testing.T) {
	cmd := exec.Command("npx")
	existing := &syscall.SysProcAttr{CreationFlags: 0x00000200}
	cmd.SysProcAttr = existing
	SetProcessGroup(cmd)
	if cmd.SysProcAttr != existing {
		t.Errorf("SysProcAttr replaced (%+v), want existing attrs left alone", cmd.SysProcAttr)
	}
	if cmd.SysProcAttr.CreationFlags != 0x00000200 {
		t.Errorf("CreationFlags = %#x, want %#x (no CREATE_NO_WINDOW added)", cmd.SysProcAttr.CreationFlags, 0x00000200)
	}
}

// The stdio spawn is the one that flashes: under the windowsgui parent a
// pipes-only server without CREATE_NO_WINDOW allocates its own console on
// every connect.
func TestNewStdioTransportHidesConsole(t *testing.T) {
	tr, err := newStdioTransport("srv", &StdioConfig{Command: "npx", Args: nil}, ScopeUser, true)
	if err != nil {
		t.Fatalf("newStdioTransport: %v", err)
	}
	st, ok := tr.(*stdioProcTransport)
	if !ok {
		t.Fatalf("transport type = %T, want *stdioProcTransport", tr)
	}
	if st.cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr = nil, want console-hiding attrs")
	}
	if !st.cmd.SysProcAttr.HideWindow {
		t.Error("HideWindow = false, want true")
	}
	if st.cmd.SysProcAttr.CreationFlags&createNoWindow == 0 {
		t.Errorf("CreationFlags = %#x, want CREATE_NO_WINDOW bit set", st.cmd.SysProcAttr.CreationFlags)
	}
}

func TestProcessGroupAppliedStaysFalse(t *testing.T) {
	// signalStdio must keep targeting the direct child: there is no group.
	if processGroupApplied() {
		t.Error("processGroupApplied() = true, want false")
	}
}
