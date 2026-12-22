package plugins

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A manifest without console/secrets: the continuity tests only need the
// spawn+health chain, and the binary args must turn on fakesvc's per-request
// lines — the output that has to keep arriving after the spawning daemon is
// gone. -log-requests must stay off the shared fixture manifest: its log
// assertions count on the startup line being the only content.
const logContinuityManifest = `{
  "name":"apps","version":"0.3.0",
  "services":{
    "oc":{
      "binary":{"name":"fake-svc","version":"v1","url":"https://example.invalid/fake-svc","sha256sums":"https://example.invalid/SHA256SUMS","args":["-mode","ok","-log-requests"]},
      "env":{"PORT":"${service.oc.hostPort}","HOST":"127.0.0.1"},
      "health":"/health",
      "keepData":true
    }
  }
}`

// newLogContinuityFixture stages fakesvc and one Manager over the pinned HOME,
// the same shape newServiceFixtureAt builds but with logContinuityManifest.
// statePath is the fake's pid/port file.
func newLogContinuityFixture(t *testing.T) (*Manager, *PluginPieces, string) {
	t.Helper()
	home := t.TempDir()
	setHome(t, home)
	setTimer(t, &serviceHealthPoll, 50*time.Millisecond)
	setTimer(t, &serviceStopGrace, time.Second)
	setTimer(t, &serviceStartTimeout, 30*time.Second)

	binDir := filepath.Join(home, ".gbot", "bin")
	stageFakeSvcAt(t, filepath.Join(binDir, exeName(fixtureAsset, runtime.GOOS)))
	// fakesvc writes its state beside its own binary.
	statePath := filepath.Join(binDir, "state.json")
	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	writePluginFixture(t, pluginsDir, "apps", map[string]string{
		"plugin.json": logContinuityManifest,
	})
	pieces, err := LoadPluginPieces(pluginsDir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 1 || pieces[0].Name != "apps" {
		t.Fatalf("pieces = %v, want exactly [apps]", pieceNames(pieces))
	}
	mgr := NewServiceManager(newFakeRunner(), ManagerOpts{})
	t.Cleanup(mgr.Close)
	return mgr, pieces[0], statePath
}

func serviceLogPath(mgr *Manager) string {
	return filepath.Join(mgr.dataDir("apps"), "service.log")
}

// The restarted proc's output must keep flowing into the same service.log:
// the stop of the old proc and the spawn of the new one must not truncate or
// disconnect the file the card's monitor reads.
func TestServiceLog_ContinuesAcrossRestart(t *testing.T) {
	mgr, piece, statePath := newLogContinuityFixture(t)
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	pid1, port1, _ := helperState(t, statePath)

	if err := mgr.Restart("apps", "oc"); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	waitFor(t, "the restarted service", func() bool {
		st, ok := mgr.State("apps", "oc")
		if !ok || st.State != stateReady {
			return false
		}
		pid, _, _ := helperState(t, statePath)
		return pid != pid1
	})
	pid2, port2, _ := helperState(t, statePath)
	if pid2 == pid1 {
		t.Errorf("Restart left pid %d running, want a new process", pid1)
	}
	if port2 == port1 {
		t.Errorf("restarted proc reused port %d; want the fresh pick to show in the log assertion", port1)
	}
	data := string(readBytes(t, serviceLogPath(mgr)))
	newLine := fmt.Sprintf("fakesvc listening on %d\n", port2)
	oldLine := fmt.Sprintf("fakesvc listening on %d\n", port1)
	if !strings.Contains(data, newLine) {
		t.Errorf("service.log after Restart = %q, want the new proc's startup line %q", data, newLine)
	}
	if !strings.Contains(data, oldLine) {
		t.Errorf("service.log after Restart = %q, want the first proc's line %q kept (append, not truncate)", data, oldLine)
	}
}

// A daemon that dies without cleanup (kill -9: no Close, its fds simply gone)
// leaves a live serve whose stdout/stderr point at the dead daemon. The
// replacement daemon spawns its own serve (managed lifecycle: no registration
// runs), and that serve's startup and probe traffic must land in service.log
// after the orphan's last byte. With the old pipe+copier wiring the probe
// line died with the first daemon and the file froze at its last
// daemon-written byte: the reported production symptom.
func TestServiceLog_ContinuesAfterDaemonDeathWithoutCleanup(t *testing.T) {
	mgrA, piece, statePath := newLogContinuityFixture(t)
	ctx := context.Background()
	if err := mgrA.Reconcile(ctx, piece); err != nil {
		t.Fatalf("first daemon Reconcile: %v", err)
	}
	logPath := serviceLogPath(mgrA)

	// kill -9 lands here: the daemon's fd table is gone while the serve and
	// its row live on (no stop, no Close — the Manager object is abandoned).
	// The row read takes the Manager's mutex: onProcExit clears svc.proc on
	// a goroutine of its own.
	mgrA.mu.Lock()
	procA := mgrA.managed["apps"].services["oc"].proc
	mgrA.mu.Unlock()
	if procA == nil {
		t.Fatalf("row proc after the first Reconcile = nil, want a spawned one")
	}
	if err := procA.log.Close(); err != nil {
		t.Fatalf("close the dying daemon's log writer: %v", err)
	}
	sizeAtDeath := int64(len(readBytes(t, logPath)))

	// The replacement daemon boots over the same roots: the leftover serve
	// is not its child and no registration runs, so it spawns its own and the
	// log keeps growing from where the orphan stopped.
	mgrB := NewServiceManager(newFakeRunner(), mgrA.opts)
	recB := &stateRecorder{}
	mgrB.OnState(recB.onState)
	t.Cleanup(mgrB.Close)
	if err := mgrB.Reconcile(ctx, piece); err != nil {
		t.Fatalf("replacement daemon Reconcile: %v", err)
	}
	requireReady(t, mgrB)
	pid2, _, _ := helperState(t, statePath)
	if pid2 == 0 {
		t.Errorf("replacement daemon spawned nothing, want a fresh serve writing to the same log")
	}

	waitFor(t, "the fresh serve's probe line in service.log", func() bool {
		data := readBytes(t, logPath)
		if int64(len(data)) <= sizeAtDeath {
			return false
		}
		return strings.Contains(string(data[sizeAtDeath:]), "fakesvc health")
	})
}
