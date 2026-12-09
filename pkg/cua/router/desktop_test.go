package router

import (
	"encoding/json"
	"testing"
)

// desktop_test.go pins the identity types that survived the config-store
// retirement: the sentinel, the default list and the wire shape.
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
