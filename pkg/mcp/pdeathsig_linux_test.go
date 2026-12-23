//go:build linux

package mcp

import (
	"os/exec"
	"syscall"
	"testing"
)

// The field assertions here need syscall.SysProcAttr.Pdeathsig, which only
// exists where Go's linux fork path defines it; on darwin the struct lacks
// the field, so these pins cannot compile there.

func TestSetPdeathsigSetsKillLeavingGroupAlone(t *testing.T) {
	// Fresh cmd: the nil-guard installs the struct.
	cmd := exec.Command("true")
	SetPdeathsig(cmd)
	if cmd.SysProcAttr == nil {
		t.Fatal("SetPdeathsig must install SysProcAttr when missing")
	}
	if cmd.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Fatalf("Pdeathsig = %v, want SIGKILL", cmd.SysProcAttr.Pdeathsig)
	}
	if cmd.SysProcAttr.Setpgid {
		t.Fatal("SetPdeathsig must not group the process; grouping is SetProcessGroup's job")
	}

	// Merge branch: a pre-set struct keeps its fields.
	grouped := exec.Command("true")
	grouped.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	SetPdeathsig(grouped)
	if grouped.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Fatalf("Pdeathsig = %v, want SIGKILL merged into pre-set attrs", grouped.SysProcAttr.Pdeathsig)
	}
	if !grouped.SysProcAttr.Setpgid {
		t.Fatal("pre-existing Setpgid was clobbered by SetPdeathsig")
	}
}

// Folding Pdeathsig into SetProcessGroup would SIGKILL every detach serve on
// every graceful restart (e440ddb4): this pin fails the moment the two seams
// are merged again.
func TestSetProcessGroupStaysGroupOnly(t *testing.T) {
	cmd := exec.Command("true")
	SetProcessGroup(cmd)
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatal("SetProcessGroup must set Setpgid")
	}
	if cmd.SysProcAttr.Pdeathsig != 0 {
		t.Fatalf("Pdeathsig = %v, want 0: SetProcessGroup must stay group-only, the service spawn gates the kill", cmd.SysProcAttr.Pdeathsig)
	}
}

func TestNewStdioTransportAddsPdeathsig(t *testing.T) {
	tr, err := newStdioTransport("srv", &StdioConfig{Command: "true"}, ScopeUser, true)
	if err != nil {
		t.Fatalf("newStdioTransport: %v", err)
	}
	st, ok := tr.(*stdioProcTransport)
	if !ok {
		t.Fatalf("transport type = %T, want *stdioProcTransport", tr)
	}
	if st.cmd.SysProcAttr == nil {
		t.Fatal("transport must install SysProcAttr")
	}
	if !st.cmd.SysProcAttr.Setpgid {
		t.Fatal("transport cmd must start its own process group (Setpgid)")
	}
	if st.cmd.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Fatalf("transport cmd Pdeathsig = %v, want SIGKILL", st.cmd.SysProcAttr.Pdeathsig)
	}
}
