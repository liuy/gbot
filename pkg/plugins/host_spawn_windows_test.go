//go:build windows

package plugins

import (
	"os/exec"
	"reflect"
	"testing"

	"github.com/liuy/gbot/pkg/transport"
)

// Windows-only: the kill path needs taskkill.exe and SysProcAttr.HideWindow
// has no Unix counterpart, so on a Linux host these are type-checked by
// `GOOS=windows go test -c ./pkg/plugins/` but never executed.

const createNoWindow = 0x08000000

func TestKillGroupCommandHidesConsole(t *testing.T) {
	cmd := killGroupCommand(4242)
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

// spawnPipes is the pipes-only spawn: under the windowsgui parent a child
// without CREATE_NO_WINDOW allocates its own console that stays up for the
// child's lifetime. The flag belongs to the spawn site, not to
// mcp.SetProcessGroup (a true no-op here — no process groups on Windows).
func TestSpawnPipesHidesConsole(t *testing.T) {
	hub := transport.New()
	runner, err := LoadProtocol(writeMod(t, `var ch = host.channel()`), hub)
	if err != nil {
		hub.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		runner.Close()
		hub.Close()
	})
	p, err := runner.spawnPipes(spawnOpts{cmd: "cmd", args: []string{"/c", "exit", "0"}})
	if err != nil {
		t.Fatalf("spawnPipes: %v", err)
	}
	cmd, ok := p.cmd.(*exec.Cmd)
	if !ok {
		t.Fatalf("p.cmd = %T, want *exec.Cmd on the pipes path", p.cmd)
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
