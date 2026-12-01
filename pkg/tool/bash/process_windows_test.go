//go:build windows

package bash

import (
	"os/exec"
	"reflect"
	"syscall"
	"testing"
)

// Windows kill path tests are deferred — they require taskkill.exe and a
// real Windows process tree to be meaningful. The cross-compile gate
// (make build-windows) ensures the path compiles. Runtime coverage is
// listed in the plan under "What's testable only on Windows (deferred)".
//
// The console-hiding tests below are in the same position: they only build
// under GOOS=windows (syscall.SysProcAttr.HideWindow has no Unix
// counterpart), so on a Linux host they are type-checked by
// `GOOS=windows go test -c ./pkg/tool/bash/` but never executed.
//
// The non-PTY spawn sites (executeNonPTYSync, executeNonPTYAutoBg and the
// background job's non-PTY goroutine in bash.go) each call proc.HideWindow
// right after setSysProcAttrForGroup; they run a real shell, so their flag
// is not asserted here — the no-op tests below pin that the hook itself
// carries nothing, which is what keeps the sites honest.

const createNoWindow = 0x08000000

func TestKillProcessTree_InvalidPID(t *testing.T) {
	// PID 999999 is essentially guaranteed to not exist.
	// killProcessTree should swallow the taskkill error and return nil.
	if err := killProcessTree(999999); err != nil {
		t.Errorf("killProcessTree(999999) error = %v, want nil", err)
	}
}

// Console hiding is not setSysProcAttrForGroup's business: the name is the
// process group and Windows has none, so the hook must stay a true no-op.
func TestSetSysProcAttrForGroupIsNoOp(t *testing.T) {
	cmd := exec.Command("bash")
	setSysProcAttrForGroup(cmd)
	if cmd.SysProcAttr != nil {
		t.Errorf("SysProcAttr = %+v, want nil: no group and no console flags on Windows", cmd.SysProcAttr)
	}
}

func TestSetSysProcAttrForGroupLeavesExistingAttrsUntouched(t *testing.T) {
	cmd := exec.Command("bash")
	existing := &syscall.SysProcAttr{CreationFlags: 0x00000200}
	cmd.SysProcAttr = existing
	setSysProcAttrForGroup(cmd)
	if cmd.SysProcAttr != existing {
		t.Errorf("SysProcAttr replaced (%+v), want existing attrs left alone", cmd.SysProcAttr)
	}
	if cmd.SysProcAttr.CreationFlags != 0x00000200 {
		t.Errorf("CreationFlags = %#x, want %#x (no CREATE_NO_WINDOW added)", cmd.SysProcAttr.CreationFlags, 0x00000200)
	}
}

func TestTaskkillCommandHidesConsole(t *testing.T) {
	cmd := taskkillCommand(4242)
	wantArgs := []string{"taskkill", "/PID", "4242", "/T", "/F"}
	if !reflect.DeepEqual(cmd.Args, wantArgs) {
		t.Errorf("Args = %q, want %q", cmd.Args, wantArgs)
	}
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr = nil, want console-hiding attrs")
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Error("HideWindow = false, want true")
	}
	if cmd.SysProcAttr.CreationFlags&createNoWindow == 0 {
		t.Errorf("CreationFlags = %#x, want CREATE_NO_WINDOW bit set", cmd.SysProcAttr.CreationFlags)
	}
}
