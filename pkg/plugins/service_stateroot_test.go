package plugins

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// newRootedManager builds a Manager whose data root is root (its cache root a
// cache/ under it): the shape the production wiring gets from resolving the
// roots once at construction. HOME stays the fixture's scratch dir, which is
// not root.
func newRootedManager(t *testing.T, root string) (*Manager, *stateRecorder, *PluginPieces) {
	t.Helper()
	mgr, rec, _, piece, _ := newServiceFixtureAt(t, "", ManagerOpts{DataDir: root})
	return mgr, rec, piece
}

func countStateFiles(t *testing.T, root string) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// The fixture stages the fake service under <HOME>/.gbot/bin — the
		// real install layout — and the fake writes its own state file beside
		// itself. Not a Manager write; any other state.json under bin would be.
		if p == filepath.Join(root, ".gbot", "bin", "state.json") {
			return nil
		}
		if d.Name() == "state.json" {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return n
}

// TestManagerDataRootPinnedAcrossHomeChanges is the regression for the
// production pollution: a reconcile's writes landed under a test's TempDir.
// The drain goroutine outlives the caller, so a per-call HOME lookup lands a
// reconcile's writes in whatever HOME is current when it runs — a t.Setenv
// cleanup restoring the real HOME included. With the root captured at
// construction, both reconciles must write under that root and no state.json
// may appear under either transient HOME.
func TestManagerDataRootPinnedAcrossHomeChanges(t *testing.T) {
	rootA := t.TempDir() // the data root captured at construction
	homeC := t.TempDir() // HOME during the second reconcile
	mgr, _, piece := newRootedManager(t, rootA)
	homeB, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home: %v", err)
	}

	dataA := filepath.Join(rootA, "apps")
	stateA := filepath.Join(dataA, "services", "oc", "state.json")

	mgr.ReconcileAllAsync([]*PluginPieces{piece})
	waitFor(t, "the first state.json under rootA", func() bool {
		st, err := readServiceStateFile(stateA)
		return err == nil && st.HostPort > 0
	})
	first, err := readServiceStateFile(stateA)
	if err != nil {
		t.Fatalf("read %s: %v", stateA, err)
	}
	if want := filepath.Join(dataA, "oc-data"); first.DataDir != want {
		t.Errorf("rootA dataDir = %q, want %q", first.DataDir, want)
	}

	// The hot path dedupes (a live healthy process re-enters finishReady with
	// the same fields and writeServiceState leaves the file byte-identical), so
	// the removed file is what gives the second pass a write to get wrong:
	// writeServiceState rewrites whenever the previous file cannot be read.
	if err := os.Remove(stateA); err != nil {
		t.Fatalf("remove %s: %v", stateA, err)
	}
	// Both names move together, or the plain Manager's construction-time HOME
	// lookup answers the real profile on Windows.
	for _, name := range []string{"HOME", "USERPROFILE"} {
		if err := os.Setenv(name, homeC); err != nil {
			t.Fatalf("setenv %s: %v", name, err)
		}
	}
	// A Manager built with empty roots takes HOME at construction: built under
	// homeC, it answers homeC.
	plain := NewServiceManager(newFakeRunner(), ManagerOpts{})
	t.Cleanup(plain.Close)
	if got, want := plain.dataDir("apps"), filepath.Join(homeC, ".gbot", "plugins", "data", "apps"); got != want {
		t.Errorf("dataDir with empty roots = %q, want the construction-time HOME %q", got, want)
	}
	if got, want := mgr.dataDir("apps"), dataA; got != want {
		t.Errorf("dataDir = %q, want the captured root %q", got, want)
	}
	mgr.ReconcileAllAsync([]*PluginPieces{piece})
	stateC := filepath.Join(homeC, ".gbot", "plugins", "data", "apps", "services", "oc", "state.json")
	waitFor(t, "stateA to reappear (or, broken, stateC to appear)", func() bool {
		if _, err := os.Stat(stateC); err == nil {
			return true
		}
		_, err := os.Stat(stateA)
		return err == nil
	})

	second, err := readServiceStateFile(stateA)
	if err != nil {
		t.Fatalf("read %s: %v", stateA, err)
	}
	if second.HostPort != first.HostPort || second.DataDir != first.DataDir {
		t.Errorf("second pass wrote %+v, want the first pass's hostPort %d and dataDir %q", second, first.HostPort, first.DataDir)
	}
	if n := countStateFiles(t, rootA); n != 1 {
		t.Errorf("state.json files under rootA = %d, want exactly 1", n)
	}
	for _, home := range []string{homeB, homeC} {
		if n := countStateFiles(t, home); n != 0 {
			t.Errorf("state.json leaked under the transient HOME %s: %d file(s)", home, n)
		}
	}
}
