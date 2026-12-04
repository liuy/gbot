//go:build !windows && !darwin

// host.spawn's bare-"bash" resolution, through the goja runner like the rest
// of host_spawn_test.go. Linux-only like it: the fake shell is a #!/bin/sh
// script and the pty case needs a pty the package can open.

package plugins

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// fakeShell writes an executable script that prints "<line> <its own path>":
// which file spawnGo ran is then readable from the child's output.
func fakeShell(t *testing.T, line string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shell")
	script := "#!/bin/sh\nprintf '%s\\n' " + strconv.Quote(line+" $0") + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// A bare "bash" is "the shell gbot runs commands with", not a PATH lookup:
// the terminal plugin's host.spawn({cmd: 'bash'}) must get the Bash tool's
// resolved shell (the per-user Windows install keeps its bash off PATH).
func TestHostSpawnBareBashUsesResolvedShell(t *testing.T) {
	fake := fakeShell(t, "FAKE-SHELL")
	calls := 0
	old := spawnShellCommand
	spawnShellCommand = func() string { calls++; return fake }
	t.Cleanup(func() { spawnShellCommand = old })
	e := loadWith(t, `
var ch = host.channel()
var acc = ''
host.spawn({cmd:'bash',pty:false}).then(function(p) {
  p.onData(function(b) { acc += b.toString('hex'); ch.send(acc) })
})
`)
	e.wantLast(t, hex.EncodeToString([]byte("FAKE-SHELL "+fake+"\n")))
	if calls != 1 {
		t.Fatalf("shell resolver called %d times, want exactly 1", calls)
	}
}

// The terminal plugin's own shape, pty:true, takes the same resolution: a
// rewrite that lived in spawnPipes alone would leave the pipes test green
// while the terminal's pty still ran PATH's bash. A pty turns \n into \r\n.
func TestHostSpawnBareBashPTYUsesResolvedShell(t *testing.T) {
	skipWithoutPTY(t)
	fake := fakeShell(t, "FAKE-SHELL")
	calls := 0
	old := spawnShellCommand
	spawnShellCommand = func() string { calls++; return fake }
	t.Cleanup(func() { spawnShellCommand = old })
	e := loadWith(t, `
var ch = host.channel()
var acc = ''
host.spawn({cmd:'bash',pty:true}).then(function(p) {
  p.onData(function(b) { acc += b.toString('hex'); ch.send(acc) })
})
`)
	e.wantLast(t, hex.EncodeToString([]byte("FAKE-SHELL "+fake+"\r\n")))
	if calls != 1 {
		t.Fatalf("shell resolver called %d times, want exactly 1", calls)
	}
}

// Only the bare name goes through the resolver: a cmd that is already a path
// runs as is, and the resolver is never asked.
func TestHostSpawnPathCommandSkipsShellResolver(t *testing.T) {
	fake := fakeShell(t, "FAKE-SHELL")
	other := fakeShell(t, "OTHER-SHELL")
	calls := 0
	old := spawnShellCommand
	spawnShellCommand = func() string { calls++; return fake }
	t.Cleanup(func() { spawnShellCommand = old })
	e := loadWith(t, `
var ch = host.channel()
var acc = ''
host.spawn({cmd:`+strconv.Quote(other)+`,pty:false}).then(function(p) {
  p.onData(function(b) { acc += b.toString('hex'); ch.send(acc) })
})
`)
	e.wantLast(t, hex.EncodeToString([]byte("OTHER-SHELL "+other+"\n")))
	if calls != 0 {
		t.Fatalf("shell resolver called %d times for a path cmd, want 0", calls)
	}
}
