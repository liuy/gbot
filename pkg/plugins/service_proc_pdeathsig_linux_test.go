//go:build linux

package plugins

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Regression pin for e440ddb4: the orphanKill gate must kill managed spawns
// with the daemon and leave detach spawns parent-death-survivable, while both
// stay in their own process group.
func TestStartServiceProc_OrphanKillGate(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "gate-svc")
	// The shebang is required: the kernel needs the interpreter line to exec it.
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	log1, err := openCappedLog(filepath.Join(dir, "service1.log"))
	if err != nil {
		t.Fatal(err)
	}
	log2, err := openCappedLog(filepath.Join(dir, "service2.log"))
	if err != nil {
		t.Fatal(err)
	}

	p1, err := startServiceProc(script, nil, nil, dir, log1, true)
	if err != nil {
		t.Fatalf("startServiceProc(orphanKill=true): %v", err)
	}
	p2, err := startServiceProc(script, nil, nil, dir, log2, false)
	if err != nil {
		t.Fatalf("startServiceProc(orphanKill=false): %v", err)
	}
	t.Cleanup(func() {
		stopProc(p1, serviceStopGrace)
		stopProc(p2, serviceStopGrace)
	})

	if p1.cmd.SysProcAttr == nil || p1.cmd.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Fatalf("managed spawn Pdeathsig = %v, want SIGKILL", p1.cmd.SysProcAttr)
	}
	if p1.cmd.SysProcAttr.Setpgid != true {
		t.Fatal("managed spawn must keep Setpgid")
	}
	// The detach half of the gate: Pdeathsig here would kill a detach serve
	// on the daemon's graceful restart.
	if p2.cmd.SysProcAttr == nil || p2.cmd.SysProcAttr.Pdeathsig != 0 {
		t.Fatalf("detach spawn Pdeathsig = %v, want 0: detach must survive parent death (e440ddb4)", p2.cmd.SysProcAttr)
	}
	if p2.cmd.SysProcAttr.Setpgid != true {
		t.Fatal("detach spawn must keep Setpgid: the gate must not disturb grouping")
	}
}
