package cua

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

// desktops_test.go pins the identity types that survive the config-store
// retirement: the sentinel, the default list and the install log's anchor
// path.

func TestDesktopsPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on windows-style envs
	want := filepath.Join(home, ".gbot", "plugins", "data", "cua", "config.json")
	if got := DesktopsPath(); got != want {
		t.Fatalf("DesktopsPath = %q, want %q", got, want)
	}

	// An unresolvable home dir (both env overrides cleared) yields "" so the
	// install log degrades to a stderr line instead of panicking.
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	if got := DesktopsPath(); got != "" {
		t.Fatalf("DesktopsPath without a home = %q, want \"\"", got)
	}
	if got := InstallLogPath(); got != "" {
		t.Fatalf("InstallLogPath without a home = %q, want \"\"", got)
	}
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if got := InstallLogPath(); got != filepath.Join(home, ".gbot", "plugins", "data", "cua", "install.log") {
		t.Fatalf("InstallLogPath = %q, want the config dir's sibling", got)
	}
}

func TestDefaultDesktops_LocalSentinel(t *testing.T) {
	ds := DefaultDesktops()
	if len(ds) != 1 {
		t.Fatalf("DefaultDesktops = %d rows, want exactly the machine's own desktop", len(ds))
	}
	if ds[0] != (Desktop{Name: "local", Host: LocalHost}) {
		t.Fatalf("DefaultDesktops[0] = %+v, want {local in-process}", ds[0])
	}
	if LocalHost != "in-process" {
		t.Fatalf("LocalHost = %q, want the in-process sentinel", LocalHost)
	}
}

func TestDesktopStructJSONShape(t *testing.T) {
	// The config.json shape stays {name, host} for when the remote store
	// returns; a renamed field would silently orphan every stored desktop.
	raw, err := json.Marshal(Desktop{Name: "x", Host: "h:1"})
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"name":"x","host":"h:1"}` {
		t.Fatalf("Desktop JSON = %s, want the {name, host} wire shape", raw)
	}
}
