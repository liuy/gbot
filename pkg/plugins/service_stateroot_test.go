package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newRootedManager builds a Manager whose data root is root (its cache root a
// cache/ under it): the shape the production wiring gets from resolving the
// roots once at construction.
func newRootedManager(t *testing.T, fake *fakeRunner, root string) (*Manager, *stateRecorder) {
	t.Helper()
	mgr := NewServiceManager(fake, ManagerOpts{
		ProjectPrefix: testProjectPrefix, UID: 1000, GID: 1000,
		DataDir: root, CacheDir: filepath.Join(root, "cache"),
	})
	rec := &stateRecorder{fake: fake}
	mgr.OnState(rec.onState)
	mgr.listenFn = (&listenRecorder{}).listen
	t.Cleanup(mgr.Close)
	return mgr, rec
}

// TestManagerDataRootPinnedAcrossHomeChanges is the regression for the
// production pollution: state.json carried a volumeFrom pointing into a test's
// TempDir. The drain goroutine outlives the caller, so a per-call HOME lookup
// lands a reconcile's writes in whatever HOME is current when it runs — a
// t.Setenv cleanup restoring the real HOME included. With the root captured
// at construction, both reconciles must write under that root and no
// state.json may appear under either transient HOME.
func TestManagerDataRootPinnedAcrossHomeChanges(t *testing.T) {
	rootA := t.TempDir() // the data root captured at construction
	homeB := t.TempDir() // HOME during the first reconcile
	homeC := t.TempDir() // HOME during the second reconcile
	fake := newFakeRunner()
	t.Setenv("HOME", homeB)
	mgr, _ := newRootedManager(t, fake, rootA)

	dataA := filepath.Join(rootA, "apps")
	stateA := filepath.Join(dataA, "services", "oc", "state.json")
	piece := pieceFromManifest(t, "apps", "", nil)

	mgr.ReconcileAllAsync([]*PluginPieces{piece})
	waitFor(t, "the first state.json under rootA", func() bool {
		data, err := os.ReadFile(stateA)
		return err == nil && strings.Contains(string(data), `"hostPort":34567`)
	})

	// A changed host port forces a rewrite, so the second pass has a write to
	// get wrong; the loop stops on whichever path the write landed on.
	fake.reply("ps --all --format json", strings.Replace(psReadyLine, `"PublishedPort":34567`, `"PublishedPort":40001`, 1)+"\n", nil)
	stateC := filepath.Join(homeC, ".gbot", "plugins", "data", "apps", "services", "oc", "state.json")
	if err := os.Setenv("HOME", homeC); err != nil {
		t.Fatalf("setenv HOME: %v", err)
	}
	// No manifest field can carry the cache root to an observable output (a
	// volume.from that surfaces it is refused as outside the data dir), so the
	// cache capture is asserted on the resolver itself, now that a runtime
	// lookup would resolve homeC.
	if got, want := mgr.cacheDir(), filepath.Join(rootA, "cache"); got != want {
		t.Errorf("cacheDir = %q, want the captured root %q", got, want)
	}
	if got, want := mgr.dataDir("apps"), dataA; got != want {
		t.Errorf("dataDir = %q, want the captured root %q", got, want)
	}
	// A Manager built with empty roots takes HOME at construction: built under
	// homeC, it answers homeC.
	plain := NewServiceManager(fake, ManagerOpts{ProjectPrefix: testProjectPrefix})
	t.Cleanup(plain.Close)
	if got, want := plain.cacheDir(), filepath.Join(homeC, ".gbot", "cache"); got != want {
		t.Errorf("cacheDir with empty roots = %q, want the construction-time HOME %q", got, want)
	}
	mgr.ReconcileAllAsync([]*PluginPieces{piece})
	waitFor(t, "the rewrite to land (rootA or, broken, homeC)", func() bool {
		if _, err := os.Stat(stateC); err == nil {
			return true
		}
		data, err := os.ReadFile(stateA)
		return err == nil && strings.Contains(string(data), `"hostPort":40001`)
	})

	data, err := os.ReadFile(stateA)
	if err != nil {
		t.Fatalf("read %s: %v", stateA, err)
	}
	var st serviceStateFile
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatalf("parse %s: %v", stateA, err)
	}
	if st.HostPort != 40001 {
		t.Errorf("rootA hostPort = %d, want the second pass's 40001", st.HostPort)
	}
	if want := filepath.Join(dataA, "oc-data"); st.VolumeFrom != want {
		t.Errorf("rootA volumeFrom = %q, want %q", st.VolumeFrom, want)
	}
	states := 0
	err = filepath.WalkDir(rootA, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == "state.json" {
			states++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk rootA: %v", err)
	}
	if states != 1 {
		t.Errorf("state.json files under rootA = %d, want exactly 1", states)
	}
	for _, home := range []string{homeB, homeC} {
		err := filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Name() == "state.json" {
				t.Errorf("state.json leaked under the transient HOME: %s", p)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", home, err)
		}
	}
}

// TestReadHealsForeignVolumeFrom covers the read-time repair for the already
// polluted production file: a volumeFrom that lexically sits outside the
// plugin data dir is dropped on read with a warning, and the next ready
// reconcile writes the field back pointing inside the data dir.
func TestReadHealsForeignVolumeFrom(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	outside := t.TempDir()
	writeServiceStateFile(t, "apps", "oc", fmt.Sprintf(`{"hostPort":34567,"proxyPort":41001,"keepData":false,"volumeFrom":%q}`, outside))
	buf := captureSlog(t)

	st, ok := mgr.healedState("apps", "oc")
	if !ok {
		t.Fatal("healedState = not found, want the planted state read back")
	}
	if st.HostPort != 34567 {
		t.Errorf("HostPort = %d, want 34567 kept", st.HostPort)
	}
	if st.ProxyPort != 41001 {
		t.Errorf("ProxyPort = %d, want 41001 kept", st.ProxyPort)
	}
	if st.VolumeFrom != "" {
		t.Errorf("VolumeFrom = %q, want dropped", st.VolumeFrom)
	}
	if !strings.Contains(buf.String(), "outside the plugin data dir") {
		t.Errorf("log missing the drop warning; got:\n%s", buf.String())
	}

	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	data := readBytes(t, serviceStatePath(dataDirOf("apps"), "oc"))
	var healed serviceStateFile
	if err := json.Unmarshal(data, &healed); err != nil {
		t.Fatalf("parse healed state.json: %v", err)
	}
	if want := filepath.Join(dataDirOf("apps"), "oc-data"); healed.VolumeFrom != want {
		t.Errorf("healed volumeFrom = %q, want %q", healed.VolumeFrom, want)
	}
}

// The orphan sweep heals its reads too: a foreign volumeFrom in a swept
// plugin's state.json is dropped at read (its own warning), never deferred to
// removeVolume's refusal, and the out-of-tree path stays untouched.
func TestOrphanSweepHealsForeignVolumeFrom(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	fake.reply("ps -a --filter label=gbot.plugin", "id2\told\toc\tgbot-plugin-test-old\n", nil)
	fake.reply("ps -aq --filter label=com.docker.compose.project=gbot-plugin-test-old", "", nil)
	outside := t.TempDir()
	writeServiceStateFile(t, "old", "oc", fmt.Sprintf(`{"keepData":false,"volumeFrom":%q}`, outside))
	writePluginFixture(t, dataDirOf("old"), "services/oc", map[string]string{"compose.yml": "services: {}\n"})
	buf := captureSlog(t)
	if err := mgr.ReconcileAll(context.Background(), nil); err != nil {
		t.Fatalf("ReconcileAll: %v", err)
	}
	if !strings.Contains(buf.String(), "outside the plugin data dir") {
		t.Errorf("log missing the foreign-volumeFrom drop during the sweep; got:\n%s", buf.String())
	}
	if strings.Contains(buf.String(), "not removing") {
		t.Errorf("the sweep must drop a foreign volumeFrom at read, not defer to removeVolume; got:\n%s", buf.String())
	}
	if !fake.has(" down -v") {
		t.Errorf("calls = %v, want the keepData:false down -v of the swept plugin", fake.snapshot())
	}
	if _, err := os.Stat(outside); err != nil {
		t.Errorf("the out-of-tree volume was touched: %v", err)
	}
}

// A stop of a service that never reached ready (crashed before finishReady,
// so no state.json exists) must keep keepData's default: healedState reports
// not-found and the compose down runs without -v.
func TestStopWithoutStateKeepsData(t *testing.T) {
	fake := newFakeRunner()
	fake.reply("ps --all --format json", "", errors.New("compose ps failed"))
	mgr, rec, _ := newManager(t, fake)
	piece := pieceFromManifest(t, "apps", "", nil)
	if err := mgr.Reconcile(context.Background(), piece); err == nil || !strings.Contains(err.Error(), "compose ps failed") {
		t.Fatalf("Reconcile = %v, want the compose ps failure", err)
	}
	if states := rec.states(); len(states) == 0 || states[len(states)-1] != stateCrashed {
		t.Fatalf("states = %v, want a terminal crash (nothing may have written state.json)", states)
	}
	if _, err := os.Stat(serviceStatePath(dataDirOf("apps"), "oc")); !os.IsNotExist(err) {
		t.Fatalf("state.json exists before Stop: %v", err)
	}
	mgr.mu.Lock()
	mgr.managed["apps"].pieces = nil
	mgr.mu.Unlock()
	if err := mgr.Stop(context.Background(), "apps"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	downs := downCommands(fake)
	if len(downs) != 1 {
		t.Fatalf("downs = %v, want exactly one", downs)
	}
	if strings.HasSuffix(downs[0], " -v") {
		t.Errorf("down = %q, want no -v: nothing says the data is discardable", downs[0])
	}
}

// A same-root symlink is not a foreign-HOME artifact: the lexical heal must
// keep it so removeVolume's resolve-time guard stays the one to refuse it.
func TestHealKeepsSymlinkedVolumeForRemoveGuard(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	out := t.TempDir()
	piece := pieceFromManifest(t, "apps", "", nil)
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	vol := filepath.Join(dataDirOf("apps"), "oc-data")
	if err := os.Remove(vol); err != nil {
		t.Fatalf("remove oc-data: %v", err)
	}
	if err := os.Symlink(out, vol); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	buf := captureSlog(t)
	st, ok := mgr.healedState("apps", "oc")
	if !ok {
		t.Fatal("healedState = not found, want the reconciled state read back")
	}
	if st.VolumeFrom != vol {
		t.Errorf("VolumeFrom = %q, want %q kept for the resolve-time guard", st.VolumeFrom, vol)
	}
	if strings.Contains(buf.String(), "outside the plugin data dir") {
		t.Errorf("a same-root path must not be dropped as foreign; log:\n%s", buf.String())
	}

	// An empty volumeFrom must not trip the drop warning either: a state.json
	// without the field is the normal shape for a service with no volume.
	writeServiceStateFile(t, "apps", "oc", `{"hostPort":34567}`)
	bufEmpty := captureSlog(t)
	if _, ok := mgr.healedState("apps", "oc"); !ok {
		t.Fatal("healedState = not found, want the plain state read back")
	}
	if strings.Contains(bufEmpty.String(), "outside the plugin data dir") {
		t.Errorf("an empty volumeFrom must not warn; log:\n%s", bufEmpty.String())
	}
}
