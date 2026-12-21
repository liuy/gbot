package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// recorders
// ---------------------------------------------------------------------------

type recordedState struct {
	plugin string
	st     ServiceState
	// calls is the runner's command log when the recorder was built with a
	// fake docker (compose tests); nil for the process fixtures.
	calls []string
}

type stateRecorder struct {
	mu     sync.Mutex
	frames []recordedState
	fake   *fakeRunner
}

func (r *stateRecorder) onState(plugin string, st ServiceState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	frame := recordedState{plugin: plugin, st: st}
	if r.fake != nil {
		frame.calls = r.fake.snapshot()
	}
	r.frames = append(r.frames, frame)
}

func (r *stateRecorder) list() []recordedState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedState(nil), r.frames...)
}

func (r *stateRecorder) states() []string {
	var out []string
	for _, fr := range r.list() {
		out = append(out, fr.st.State)
	}
	return out
}

// lastError is the Error of the last recorded frame: the terminal state of a
// failed reconcile, which is what the card shows.
func (r *stateRecorder) lastError(t *testing.T) string {
	t.Helper()
	frames := r.list()
	if len(frames) == 0 {
		t.Fatal("no frame recorded")
	}
	return frames[len(frames)-1].st.Error
}

type listenRecorder struct {
	mu        sync.Mutex
	preferred []int
	ports     []int
}

func (l *listenRecorder) listen(preferred int) (*ConsoleProxy, error) {
	l.mu.Lock()
	l.preferred = append(l.preferred, preferred)
	l.mu.Unlock()
	p, err := ListenConsoleProxy(preferred)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.ports = append(l.ports, p.Port)
	l.mu.Unlock()
	return p, nil
}

func (l *listenRecorder) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.preferred)
}

func (l *listenRecorder) last() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.preferred) == 0 {
		return -1
	}
	return l.preferred[len(l.preferred)-1]
}

// lastPort is the port the most recent listen bound, for port-free checks.
func (l *listenRecorder) lastPort() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.ports) == 0 {
		return -1
	}
	return l.ports[len(l.ports)-1]
}

// ---------------------------------------------------------------------------
// fixture: the test binary as the "downloaded" service
// ---------------------------------------------------------------------------

// setHome pins both names os.UserHomeDir reads: HOME on unix, USERPROFILE on
// Windows. Every expected path in the package derives from the Manager's
// roots, never from this.
func setHome(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}

func setTimer(t *testing.T, dst *time.Duration, v time.Duration) {
	t.Helper()
	orig := *dst
	*dst = v
	t.Cleanup(func() { *dst = orig })
}

const fixtureAsset = "fake-svc"

// appsFixtureManifest is the shipped apps manifest shape: the binary block
// keeps its name/version/url/sha256sums (the packaging script's and make
// install's source of truth), while the daemon itself only resolves the
// binary from ~/.gbot/bin and hands the fake server its switches through
// binary args. The URLs are never fetched by the daemon; they only have to
// validate.
const appsFixtureManifest = `{
  "name":"apps","version":"0.3.0",
  "services":{
    "oc":{
      "binary":{"name":"fake-svc","version":"v1","url":"https://example.invalid/fake-svc","sha256sums":"https://example.invalid/SHA256SUMS","args":["-mode","%s","-gate",%q]},
      "env":{
        "PORT":"${service.oc.hostPort}",
        "HOST":"127.0.0.1",
        "OOMOL_CONNECT_DATA_DIR":"${service.oc.dataDir}",
        "OOMOL_CONNECT_ADMIN_TOKEN":"${secret:adminToken}",
        "OOMOL_CONNECT_RUNTIME_TOKEN":"${secret:runtimeToken}",
        "OOMOL_CONNECT_ORIGIN":"${service.oc.proxyOrigin}"
      },
      "health":"/health",
      "dataDir":"oc-data",
      "console":{"token":"adminToken"},
      "keepData":true
    }
  },
  "mcpServers":{
    "oc":{"type":"http","mode":"code","url":"http://127.0.0.1:${service.oc.hostPort}/mcp","headers":{"Authorization":"Bearer ${secret:runtimeToken}"}}
  }
}`

// newServiceFixtureAt builds a Manager over opts and the loaded apps piece
// whose binary is the test binary itself (D12), staged where the daemon
// resolves it (~/.gbot/bin). mode selects the fake service's behavior; ""
// is the healthy one. HOME is pinned to a scratch dir; empty opts derive the
// data root under it, so the HOME-based PluginDataDir (writeSecret,
// ResolveMcpServers) is the directory the Manager writes to. The returned
// statePath is the helper's state file and the gate file sits beside it.
// Shortened timers are restored at cleanup.
func newServiceFixtureAt(t *testing.T, mode string, opts ManagerOpts) (*Manager, *stateRecorder, *listenRecorder, *PluginPieces, string) {
	t.Helper()
	home := t.TempDir()
	setHome(t, home)
	if opts.DataDir == "" {
		opts.DataDir = filepath.Join(home, ".gbot", "plugins", "data")
	}
	setTimer(t, &serviceHealthPoll, 50*time.Millisecond)
	setTimer(t, &serviceStopGrace, time.Second)
	setTimer(t, &serviceStartTimeout, 30*time.Second)

	binDir := filepath.Join(home, ".gbot", "bin")
	stageFakeSvcAt(t, filepath.Join(binDir, exeName(fixtureAsset, runtime.GOOS)))
	// fakesvc writes its state beside its own binary.
	statePath := filepath.Join(binDir, "state.json")
	gate := filepath.Join(filepath.Dir(statePath), "gate")
	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	writePluginFixture(t, pluginsDir, "apps", map[string]string{
		"plugin.json": fmt.Sprintf(appsFixtureManifest, mode, gate),
	})
	pieces, err := LoadPluginPieces(pluginsDir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 1 || pieces[0].Name != "apps" {
		t.Fatalf("pieces = %v, want exactly [apps]", pieceNames(pieces))
	}

	mgr := NewServiceManager(newFakeRunner(), opts)
	rec := &stateRecorder{}
	lis := &listenRecorder{}
	mgr.OnState(rec.onState)
	mgr.listenFn = lis.listen
	t.Cleanup(mgr.Close)
	return mgr, rec, lis, pieces[0], statePath
}

// newServiceFixture is newServiceFixtureAt over roots under the pinned HOME.
func newServiceFixture(t *testing.T, mode string) (*Manager, *stateRecorder, *listenRecorder, *PluginPieces, string) {
	t.Helper()
	return newServiceFixtureAt(t, mode, ManagerOpts{})
}

// helperState reads the fake service's {"pid","port","env"} file.
func helperState(t *testing.T, statePath string) (pid, port int, env map[string]string) {
	t.Helper()
	var st struct {
		Pid  int               `json:"pid"`
		Port int               `json:"port"`
		Env  map[string]string `json:"env"`
	}
	if err := json.Unmarshal(readBytes(t, statePath), &st); err != nil {
		t.Fatalf("parse %s: %v", statePath, err)
	}
	if st.Pid <= 0 || st.Port <= 0 {
		t.Fatalf("state = %+v, want a live pid and port", st)
	}
	return st.Pid, st.Port, st.Env
}

// gatePath is the fake service's gate file, beside its state file.
func gatePath(statePath string) string {
	return filepath.Join(filepath.Dir(statePath), "gate")
}

// waitForHelper returns once the fake service has written its state file
// (it does so after binding its listener) or exited without one.
func waitForHelper(t *testing.T, statePath string) {
	t.Helper()
	waitFor(t, "the fake service's state file", func() bool {
		_, err := os.Stat(statePath)
		return err == nil
	})
}

// portRefused polls until a loopback connect to port is refused: the
// listener's release is asynchronous to the stop that closed it.
func portRefused(t *testing.T, port int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second) // REAL-TIME: listener teardown has no completion signal
	for {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
		if err != nil {
			return
		}
		_ = c.Close()
		if time.Now().After(deadline) { // REAL-TIME: polling deadline
			t.Fatalf("port %d still accepts connections", port)
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
}

// pieceWithSpec is piece with a private copy of its one service spec, mutated
// in place: the Manager keeps the spec of the piece it was last given.
func pieceWithSpec(piece *PluginPieces, mutate func(*ServiceSpec)) *PluginPieces {
	spec := *piece.Manifest.Services["oc"]
	if mutate != nil {
		mutate(&spec)
	}
	m := *piece.Manifest
	m.Services = map[string]*ServiceSpec{"oc": &spec}
	p := *piece
	p.Manifest = &m
	return &p
}

// ---------------------------------------------------------------------------
// small helpers
// ---------------------------------------------------------------------------

func readBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func filePerm(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Mode().Perm()
}

func requireReady(t *testing.T, mgr *Manager) ServiceState {
	t.Helper()
	st, ok := mgr.State("apps", "oc")
	if !ok || st.State != stateReady {
		t.Fatalf("State = %+v, %v; want ready", st, ok)
	}
	return st
}

// waitFor polls cond; the drain goroutine has no completion signal.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second) // REAL-TIME: async drain has no completion signal
	for !cond() {
		if time.Now().After(deadline) { // REAL-TIME: polling deadline
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
}

func portFree(t *testing.T, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		t.Fatalf("port %d must be free after the proxy closed: %v", port, err)
	}
	_ = ln.Close()
}

// ---------------------------------------------------------------------------
// secrets + directories
// ---------------------------------------------------------------------------

func TestServiceSecrets_FirstRunGenerates(t *testing.T) {
	mgr, _, _, piece, _ := newServiceFixture(t, "")
	dataDir := mgr.dataDir("apps")
	if _, err := os.Stat(filepath.Join(dataDir, "secrets")); !os.IsNotExist(err) {
		t.Fatalf("precondition: secrets dir already exists")
	}
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	adminPath := secretPath(dataDir, "adminToken")
	admin := strings.TrimSpace(string(readBytes(t, adminPath)))
	runtimeToken := strings.TrimSpace(string(readBytes(t, secretPath(dataDir, "runtimeToken"))))
	if len(admin) != 44 || len(runtimeToken) != 44 {
		t.Errorf("secret lengths = %d/%d, want 44 each", len(admin), len(runtimeToken))
	}
	if filePerm(t, adminPath) != 0o600 || filePerm(t, secretPath(dataDir, "runtimeToken")) != 0o600 {
		t.Errorf("secret mode = %o/%o, want 600", filePerm(t, adminPath), filePerm(t, secretPath(dataDir, "runtimeToken")))
	}
	if got := filePerm(t, filepath.Dir(adminPath)); got != 0o700 {
		t.Errorf("secrets dir mode = %o, want 700", got)
	}
	if got := filePerm(t, dataDir); got != 0o700 {
		t.Errorf("data dir mode = %o, want 700", got)
	}
	before := readBytes(t, adminPath)
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if after := readBytes(t, adminPath); string(after) != string(before) {
		t.Errorf("adminToken changed on the second reconcile: %q -> %q", before, after)
	}

	// Same secret name under another plugin is a different file.
	other := *piece
	other.Name = "other"
	if err := mgr.Reconcile(context.Background(), &other); err != nil {
		t.Fatalf("Reconcile(other): %v", err)
	}
	otherToken := strings.TrimSpace(string(readBytes(t, secretPath(mgr.dataDir("other"), "adminToken"))))
	if len(otherToken) != 44 || otherToken == admin {
		t.Errorf("other/adminToken = %q, want a distinct 44-char value", otherToken)
	}
}

func TestServiceSecrets_BadAndBlank(t *testing.T) {
	mgr, rec, _, piece, statePath := newServiceFixture(t, "")
	dataDir := mgr.dataDir("apps")
	adminPath := secretPath(dataDir, "adminToken")
	writeSecret(t, "apps", "adminToken", "bad\x07token")

	err := mgr.Reconcile(context.Background(), piece)
	if err == nil || !strings.Contains(err.Error(), "must be a single line without control characters") {
		t.Fatalf("Reconcile = %v, want the control-character error", err)
	}
	if got := readBytes(t, adminPath); string(got) != "bad\x07token" {
		t.Errorf("adminToken = %q, want the user's file untouched", got)
	}
	st, ok := mgr.State("apps", "oc")
	if !ok || st.State != stateCrashed || st.Error != "plugins: secret adminToken: must be a single line without control characters" {
		t.Errorf("State = %+v, %v; want crashed naming the secret", st, ok)
	}
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateCrashed}) {
		t.Errorf("frames = %v, want exactly [crashed]", got)
	}
	if _, err := os.Stat(secretPath(dataDir, "runtimeToken")); !os.IsNotExist(err) {
		t.Errorf("a later secret must not be generated after the failure: %v", err)
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Errorf("the helper must not start for a local misconfiguration: %v", err)
	}

	writeSecret(t, "apps", "adminToken", "   \n")
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile after blanking: %v", err)
	}
	if got := strings.TrimSpace(string(readBytes(t, adminPath))); len(got) != 44 || got == "bad\x07token" {
		t.Errorf("blank adminToken regenerated as %q, want 44 chars", got)
	}
	if filePerm(t, adminPath) != 0o600 {
		t.Errorf("regenerated mode = %o, want 600", filePerm(t, adminPath))
	}
}

// ---------------------------------------------------------------------------
// proxy reuse
// ---------------------------------------------------------------------------

func TestServiceProxyReuse(t *testing.T) {
	mgr, _, lis, piece, _ := newServiceFixture(t, "")
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	first := requireReady(t, mgr)
	statePath := serviceStatePath(mgr.dataDir("apps"))
	stateBefore := readBytes(t, statePath)
	if lis.count() != 1 {
		t.Fatalf("listen calls = %d, want 1", lis.count())
	}
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	second := requireReady(t, mgr)
	if lis.count() != 1 || second.ProxyPort != first.ProxyPort {
		t.Errorf("listen calls = %d, ProxyPort %d -> %d; want the listener reused", lis.count(), first.ProxyPort, second.ProxyPort)
	}
	if got := readBytes(t, statePath); string(got) != string(stateBefore) {
		t.Errorf("state.json changed on the second reconcile")
	}
}

func TestServiceProxyReuse_ColdStartPreferredTaken(t *testing.T) {
	mgr, _, lis, piece, _ := newServiceFixture(t, "")
	occupied, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = occupied.Close() }()
	P := occupied.Addr().(*net.TCPAddr).Port
	writeServiceStateFile(t, "apps", fmt.Sprintf(`{"hostPort":34567,"proxyPort":%d}`, P))

	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	st := requireReady(t, mgr)
	if lis.last() != P {
		t.Errorf("listen preferred = %d, want the persisted %d", lis.last(), P)
	}
	if st.ProxyPort == P || st.ProxyPort <= 0 {
		t.Errorf("ProxyPort = %d, want a fallback other than %d", st.ProxyPort, P)
	}
	if got := st.Env["OOMOL_CONNECT_ORIGIN"]; got != fmt.Sprintf("http://127.0.0.1:%d", st.ProxyPort) {
		t.Errorf("OOMOL_CONNECT_ORIGIN = %q, want the new origin", got)
	}
}

// ---------------------------------------------------------------------------
// tracked plugin gone
// ---------------------------------------------------------------------------

// A plugin that left the pieces (disabled or deleted) is stopped and
// forgotten on the next all-job, whatever state its manifest is in.
// A tracked binary plugin whose manifest has since broken is unloadable, but
// its process is the daemon's own child: it is stopped and forgotten anyway
// (the sweep's containers-are-not-ours judgment covers containers only).
func TestServiceTrackedPluginBrokenManifestIsStopped(t *testing.T) {
	mgr, _, _, piece, statePath := newServiceFixture(t, "")
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	_, helperPort, _ := helperState(t, statePath)
	pluginsDir := filepath.Dir(piece.RootPath)
	if err := os.WriteFile(filepath.Join(pluginsDir, "apps", "plugin.json"), []byte(`{"name":`), 0o600); err != nil {
		t.Fatalf("break plugin.json: %v", err)
	}
	if err := mgr.ReconcileAll(context.Background(), nil); err != nil {
		t.Fatalf("ReconcileAll: %v", err)
	}
	if _, ok := mgr.Pieces("apps"); ok {
		t.Errorf("Pieces(apps) still tracked after the manifest broke")
	}
	if _, ok := mgr.State("apps", "oc"); ok {
		t.Errorf("State(apps) still answered after untracking")
	}
	portRefused(t, helperPort)
}

func TestServiceTrackedPluginGone(t *testing.T) {
	mgr, _, _, piece, statePath := newServiceFixture(t, "")
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	first := requireReady(t, mgr)
	_, helperPort, _ := helperState(t, statePath)

	if err := os.RemoveAll(filepath.Dir(piece.RootPath)); err != nil {
		t.Fatalf("remove the plugins dir: %v", err)
	}
	if err := mgr.ReconcileAll(context.Background(), nil); err != nil {
		t.Fatalf("ReconcileAll: %v", err)
	}
	if _, ok := mgr.Pieces("apps"); ok {
		t.Errorf("Pieces(apps) still tracked after the plugin left pieces")
	}
	if _, ok := mgr.State("apps", "oc"); ok {
		t.Errorf("State(apps) still answered after untracking")
	}
	portRefused(t, helperPort)
	portFree(t, first.ProxyPort)
}

// A process exit whose row is already forgotten must be dropped quietly: the
// exit goroutine neither dereferences the missing row nor leaves the mutex
// held behind it. killTestService is SIGKILL, so the exit goroutine runs
// after the port goes quiet.
func TestOnProcExit_UntrackedRow(t *testing.T) {
	settleExit := func(t *testing.T, mgr *Manager, plugin, id string) {
		t.Helper()
		answered := make(chan struct{}, 1)
		go func() {
			mgr.State(plugin, id)
			close(answered)
		}()
		select {
		case <-answered:
		case <-time.After(2 * time.Second): // REAL-TIME: the mutex must free up after the exit
			t.Fatalf("State(%s, %s) blocked after the exit: onProcExit left the mutex held", plugin, id)
		}
	}

	t.Run("plugin forgotten", func(t *testing.T) {
		mgr, _, _, piece, statePath := newServiceFixture(t, "")
		if err := mgr.Reconcile(context.Background(), piece); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		pid, port, _ := helperState(t, statePath)
		mgr.mu.Lock()
		delete(mgr.managed, "apps")
		mgr.mu.Unlock()
		killTestService(t, pid)
		portRefused(t, port)
		time.Sleep(300 * time.Millisecond) // REAL-TIME: no signal from onProcExit
		settleExit(t, mgr, "apps", "oc")
	})

	t.Run("service row forgotten", func(t *testing.T) {
		mgr, _, _, piece, statePath := newServiceFixture(t, "")
		if err := mgr.Reconcile(context.Background(), piece); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		pid, port, _ := helperState(t, statePath)
		mgr.mu.Lock()
		delete(mgr.managed["apps"].services, "oc")
		mgr.mu.Unlock()
		killTestService(t, pid)
		portRefused(t, port)
		time.Sleep(300 * time.Millisecond) // REAL-TIME: no signal from onProcExit
		settleExit(t, mgr, "apps", "oc")
	})
}

// ---------------------------------------------------------------------------
// Stop
// ---------------------------------------------------------------------------

// Stop after a ready reconcile stops the process, reports stopped without
// notifying, and is idempotent: a second Stop is silent too.
func TestServiceStopIsIdempotent(t *testing.T) {
	mgr, rec, _, piece, statePath := newServiceFixture(t, "")
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	first := requireReady(t, mgr)
	_, helperPort, _ := helperState(t, statePath)

	if err := mgr.Stop(context.Background(), "apps"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st, ok := mgr.State("apps", "oc")
	if !ok || st.ID != "oc" || st.State != stateStopped || st.HostPort != 0 || st.ProxyPort != 0 || st.Error != "" || st.Env != nil {
		t.Errorf("State = %+v, %v; want {oc stopped}", st, ok)
	}
	// The reconcile's own frames, nothing from Stop.
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady}) {
		t.Errorf("frames = %v, want exactly [starting ready]: Stop must not notify", got)
	}
	portRefused(t, helperPort)
	portFree(t, first.ProxyPort)

	// Stop is idempotent and silent.
	if err := mgr.Stop(context.Background(), "apps"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if st, _ = mgr.State("apps", "oc"); st.State != stateStopped {
		t.Errorf("State after Stop = %+v, want stopped", st)
	}
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady}) {
		t.Errorf("frames after the second Stop = %v, Stop must not notify", got)
	}
}

func TestServiceStopKeepData(t *testing.T) {
	for _, keep := range []bool{true, false} {
		t.Run(fmt.Sprintf("keepData=%v", keep), func(t *testing.T) {
			mgr, _, _, piece, statePath := newServiceFixture(t, "")
			piece = pieceWithSpec(piece, func(s *ServiceSpec) { s.KeepData = keep })
			if err := mgr.Reconcile(context.Background(), piece); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			first := requireReady(t, mgr)
			dir := filepath.Join(mgr.dataDir("apps"), "oc-data")
			if err := mgr.Stop(context.Background(), "apps"); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if st, ok := mgr.State("apps", "oc"); !ok || st.State != stateStopped {
				t.Errorf("State after Stop = %+v, %v; want stopped", st, ok)
			}
			_, port, _ := helperState(t, statePath)
			portRefused(t, port)
			_, err := os.Stat(dir)
			if keep && err != nil {
				t.Errorf("keepData:true data dir removed: %v", err)
			}
			if !keep && !os.IsNotExist(err) {
				t.Errorf("keepData:false data dir still present: %v", err)
			}
			portFree(t, first.ProxyPort)
		})
	}
}

// A re-reconcile with a changed declaration must reach Stop: the row keeps the
// latest spec, not the one from the first pass.
func TestServiceStopUsesLatestSpec(t *testing.T) {
	mgr, _, _, piece, _ := newServiceFixture(t, "")
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := mgr.Reconcile(context.Background(), pieceWithSpec(piece, func(s *ServiceSpec) { s.KeepData = false })); err != nil {
		t.Fatalf("Reconcile(keepData:false): %v", err)
	}
	if err := mgr.Stop(context.Background(), "apps"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mgr.dataDir("apps"), "oc-data")); !os.IsNotExist(err) {
		t.Errorf("the data dir of the current declaration survived: %v", err)
	}
}

func TestServiceStopRefusesOutOfTreeDataDir(t *testing.T) {
	mgr, _, _, piece, _ := newServiceFixture(t, "")
	piece = pieceWithSpec(piece, func(s *ServiceSpec) { s.KeepData = false })
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	// A tampered spec may point the data dir anywhere; the marker inside
	// proves RemoveAll never ran.
	dataDir := mgr.dataDir("apps")
	outside := filepath.Join(filepath.Dir(filepath.Dir(dataDir)), "outside-marker")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	marker := filepath.Join(outside, "keep")
	if err := os.WriteFile(marker, []byte("data"), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	mgr.mu.Lock()
	mgr.managed["apps"].services["oc"].spec.DataDir = filepath.Join("..", "..", "outside-marker")
	mgr.mu.Unlock()
	buf := captureSlog(t)
	if err := mgr.Stop(context.Background(), "apps"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the out-of-tree data dir was touched: %v", err)
	}
	if !strings.Contains(buf.String(), "must be inside") {
		t.Errorf("log missing the refusal; got:\n%s", buf.String())
	}
}

func TestServiceStopRefusesSymlinkedDataDir(t *testing.T) {
	mgr, _, _, piece, _ := newServiceFixture(t, "")
	out := t.TempDir()
	piece = pieceWithSpec(piece, func(s *ServiceSpec) { s.KeepData = false })
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	dir := filepath.Join(mgr.dataDir("apps"), "oc-data")
	if err := os.Remove(dir); err != nil {
		t.Fatalf("remove oc-data: %v", err)
	}
	if err := os.Symlink(out, dir); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	buf := captureSlog(t)
	if err := mgr.Stop(context.Background(), "apps"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := os.Stat(out); err != nil {
		t.Errorf("the symlink target must survive: %v", err)
	}
	if !strings.Contains(buf.String(), "must be inside") {
		t.Errorf("log missing the refusal; got:\n%s", buf.String())
	}
}

// ---------------------------------------------------------------------------
// symlink guards at reconcile time
// ---------------------------------------------------------------------------

func TestServiceDataDirSymlinkGuards(t *testing.T) {
	t.Run("final symlink", func(t *testing.T) {
		mgr, rec, _, piece, statePath := newServiceFixture(t, "")
		dataDir := mgr.dataDir("apps")
		if err := os.MkdirAll(filepath.Join(dataDir, "elsewhere"), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Symlink(filepath.Join(dataDir, "elsewhere"), filepath.Join(dataDir, "oc-data")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		err := mgr.Reconcile(context.Background(), piece)
		if err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("Reconcile = %v, want the symbolic link error", err)
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Errorf("the helper must not start: state file err = %v", err)
		}
		if got := rec.states(); !reflect.DeepEqual(got, []string{stateCrashed}) {
			t.Errorf("frames = %v, want exactly [crashed]", got)
		}
	})

	t.Run("intermediate symlink", func(t *testing.T) {
		mgr, _, _, piece, statePath := newServiceFixture(t, "")
		dataDir := mgr.dataDir("apps")
		out := t.TempDir()
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Symlink(filepath.Join(out, "out"), filepath.Join(dataDir, "link")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		err := mgr.Reconcile(context.Background(), pieceWithSpec(piece, func(s *ServiceSpec) { s.DataDir = "link/x" }))
		if err == nil || !strings.Contains(err.Error(), "must be inside") {
			t.Fatalf("Reconcile = %v, want the containment error", err)
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Errorf("the helper must not start: state file err = %v", err)
		}
		if _, err := os.Stat(filepath.Join(out, "out", "x")); !os.IsNotExist(err) {
			t.Errorf("MkdirAll ran before the containment check: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// queueing (the gate parks the drain in the health wait)
// ---------------------------------------------------------------------------

func TestServiceQueue_SyncRefusedWhileDraining(t *testing.T) {
	mgr, rec, _, piece, statePath := newServiceFixture(t, "gate")
	A := piece
	mgr.ReconcileAllAsync([]*PluginPieces{A})
	waitForHelper(t, statePath)
	n := len(rec.states())
	for name, call := range map[string]func() error{
		"Reconcile":    func() error { return mgr.Reconcile(context.Background(), A) },
		"ReconcileAll": func() error { return mgr.ReconcileAll(context.Background(), []*PluginPieces{A}) },
		"Stop":         func() error { return mgr.Stop(context.Background(), "apps") },
	} {
		if err := call(); !errors.Is(err, ErrReconcileInFlight) {
			t.Errorf("%s while draining = %v, want ErrReconcileInFlight", name, err)
		}
	}
	if len(rec.states()) != n {
		t.Errorf("refused sync calls changed the state: %v", rec.states()[n:])
	}
	done := make(chan struct{})
	go func() { mgr.ReconcileAllAsync([]*PluginPieces{A}); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("ReconcileAllAsync blocked on the drain")
	}
	if err := os.WriteFile(gatePath(statePath), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// The drain releases `running` once its queue is empty.
	waitFor(t, "drain to finish", func() bool { return !errors.Is(mgr.Reconcile(context.Background(), A), ErrReconcileInFlight) })
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady}) {
		t.Errorf("frames = %v, want one cold start (the queued job's hot path re-emits an identical ready)", got)
	}
}

func TestServiceQueue_AllJobRunsInsideDrain(t *testing.T) {
	mgr, _, _, piece, statePath := newServiceFixture(t, "gate")
	A := piece
	mgr.ReconcileAllAsync([]*PluginPieces{A})
	waitForHelper(t, statePath)
	_, helperPort, _ := helperState(t, statePath)
	// A nil snapshot stops every tracked plugin — once its job runs.
	mgr.ReconcileAllAsync(nil)
	if st, _ := mgr.State("apps", "oc"); st.State == stateStopped {
		t.Fatalf("State = stopped while the first job still holds the drain")
	}
	if err := os.WriteFile(gatePath(statePath), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "drain to finish", func() bool { return !errors.Is(mgr.Reconcile(context.Background(), nil), ErrReconcileInFlight) })
	// The nil job stopped the plugin and dropped it from the managed set.
	if _, ok := mgr.State("apps", "oc"); ok {
		t.Errorf("State(apps) still answered after the nil job")
	}
	portRefused(t, helperPort)
}

func TestServiceQueue_AdjacentAllJobsMerge(t *testing.T) {
	mgr, _, _, piece, statePath := newServiceFixture(t, "gate")
	A := piece
	mgr.ReconcileAllAsync([]*PluginPieces{A})
	waitForHelper(t, statePath)
	mgr.ReconcileAllAsync([]*PluginPieces{A})
	mgr.ReconcileAllAsync(nil)
	// Only the last offer sits in the slot: the nil snapshot replaced [A].
	mgr.mu.Lock()
	pending := mgr.pending
	mgr.mu.Unlock()
	if pending == nil || pending.pieces != nil {
		t.Errorf("pending = %+v, want the nil snapshot alone", pending)
	}
	if err := os.WriteFile(gatePath(statePath), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "drain idle", func() bool { return mgr.Reconcile(context.Background(), nil) == nil })
	if _, ok := mgr.State("apps", "oc"); ok {
		t.Errorf("State(apps) still answered: the surviving job must be the nil snapshot")
	}
}

func TestServiceQueue_StateAndPiecesNeverBlock(t *testing.T) {
	mgr, _, _, piece, statePath := newServiceFixture(t, "gate")
	mgr.ReconcileAllAsync([]*PluginPieces{piece})
	waitForHelper(t, statePath)
	stateAns := make(chan ServiceState, 1)
	go func() {
		st, _ := mgr.State("apps", "oc")
		stateAns <- st
	}()
	piecesOK := make(chan bool, 1)
	go func() {
		_, ok := mgr.Pieces("apps")
		piecesOK <- ok
	}()
	select {
	case st := <-stateAns:
		if st.ID != "oc" || st.State != stateStarting {
			t.Errorf("State = %+v, want the starting frame", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("State() blocked behind the health wait")
	}
	select {
	case ok := <-piecesOK:
		if !ok {
			t.Errorf("Pieces ok = false, want the tracked piece")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Pieces() blocked behind the health wait")
	}
	if err := os.WriteFile(gatePath(statePath), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "drain to finish", func() bool { st, _ := mgr.State("apps", "oc"); return st.State == stateReady })
}

func TestServiceClose_CancelsDrain(t *testing.T) {
	mgr, rec, _, piece, statePath := newServiceFixture(t, "gate")
	mgr.ReconcileAllAsync([]*PluginPieces{piece})
	waitForHelper(t, statePath)
	_, helperPort, _ := helperState(t, statePath)
	// A job waiting behind the running one is dropped with it: Close empties
	// the slot, so the drain finds nothing to take once the cancelled wait
	// returns.
	mgr.ReconcileAllAsync(nil)
	buf := captureSlog(t)
	n := len(rec.states())
	mgr.Close()
	// The parked health wait saw ctx and the process is gone, with no frame.
	portRefused(t, helperPort)
	// The cancelled job still logs its failure from the drain goroutine; the
	// buffer is read only once that goroutine is done.
	waitFor(t, "the drain goroutine to finish", func() bool {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		return !mgr.running
	})
	if got := rec.states()[n:]; len(got) != 0 {
		t.Errorf("frames after Close = %v, want none", got)
	}
	if strings.Contains(buf.String(), "console proxy serve") {
		t.Errorf("Close must not warn about the proxy; got:\n%s", buf.String())
	}
	if err := mgr.Reconcile(context.Background(), nil); !errors.Is(err, ErrReconcileInFlight) {
		t.Errorf("Reconcile after Close = %v, want ErrReconcileInFlight", err)
	}
	if err := mgr.Stop(context.Background(), "apps"); !errors.Is(err, ErrReconcileInFlight) {
		t.Errorf("Stop after Close = %v, want ErrReconcileInFlight", err)
	}
	// The job offered after Close was refused, not parked for a later pump.
	mgr.ReconcileAllAsync(nil)
	mgr.mu.Lock()
	pending := mgr.pending
	mgr.mu.Unlock()
	if pending != nil {
		t.Errorf("a job offered after Close sits in the slot: %+v", pending)
	}
	if got := rec.states()[n:]; len(got) != 0 {
		t.Errorf("frames after Close = %v, want none", got)
	}
	mgr.Close() // idempotent
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// Empty roots are not a fallback left for the resolvers: the constructor
// resolves them from HOME right there, so a HOME change afterwards moves
// nothing a Manager built earlier will write.
// Empty roots are not a fallback left for the resolvers: the constructor
// resolves them from HOME right there, so a HOME change afterwards moves
// nothing a Manager built earlier will write.
func TestNewServiceManagerDefaults(t *testing.T) {
	homeA := t.TempDir()
	setHome(t, homeA)
	mgr := NewServiceManager(newFakeRunner(), ManagerOpts{})
	t.Cleanup(mgr.Close)
	if mgr.opts.ProjectPrefix != defaultProjectPrefix {
		t.Errorf("ProjectPrefix = %q, want %q", mgr.opts.ProjectPrefix, defaultProjectPrefix)
	}
	if mgr.opts.UID != os.Getuid() || mgr.opts.GID != os.Getgid() {
		t.Errorf("UID/GID = %d/%d, want the daemon's %d/%d", mgr.opts.UID, mgr.opts.GID, os.Getuid(), os.Getgid())
	}
	setHome(t, t.TempDir())
	if got, want := mgr.dataDir("apps"), filepath.Join(homeA, ".gbot", "plugins", "data", "apps"); got != want {
		t.Errorf("dataDir = %q, want the construction-time HOME %q", got, want)
	}
	if got, want := mgr.cacheDir(), filepath.Join(homeA, ".gbot", "cache"); got != want {
		t.Errorf("cacheDir = %q, want the construction-time HOME %q", got, want)
	}
	if reflect.ValueOf(mgr.listenFn).Pointer() != reflect.ValueOf(ListenConsoleProxy).Pointer() {
		t.Error("listenFn = nil or a wrapper, want the real console-proxy listener")
	}
}

func TestResolveServiceEnv_Unresolvable(t *testing.T) {
	setHome(t, t.TempDir())
	spec := validServiceManifest().Services["oc"]
	if _, err := resolveServiceEnv(PluginDataDir("apps"), "oc", spec, 34567, 41001, "/d/oc-data"); err == nil || !strings.Contains(err.Error(), "is not readable") {
		t.Errorf("resolveServiceEnv without secrets = %v, want the missing secret named", err)
	}
	if err := os.MkdirAll(filepath.Join(PluginDataDir("apps"), "secrets"), 0o700); err != nil {
		t.Fatalf("mkdir secrets: %v", err)
	}
	if err := ensureSecrets(PluginDataDir("apps"), []string{"adminToken", "runtimeToken"}); err != nil {
		t.Fatalf("ensureSecrets: %v", err)
	}
	if _, err := resolveServiceEnv(PluginDataDir("apps"), "oc", spec, 34567, 0, "/d/oc-data"); err == nil || !strings.Contains(err.Error(), "needs a console proxy") {
		t.Errorf("resolveServiceEnv without a proxy = %v, want the proxy error", err)
	}
	// A proxy port of exactly 1 is still a port: the guard is <= 0-bounded,
	// not merely a negative check.
	if env, err := resolveServiceEnv(PluginDataDir("apps"), "oc", spec, 34567, 1, "/d/oc-data"); err != nil {
		t.Errorf("resolveServiceEnv with proxy port 1 = %v, want it to resolve", err)
	} else if env["OOMOL_CONNECT_ORIGIN"] != "http://127.0.0.1:1" {
		t.Errorf("ORIGIN = %q, want http://127.0.0.1:1", env["OOMOL_CONNECT_ORIGIN"])
	}
	// The proxyOrigin placeholder answers for itself, not from a fallthrough.
	originSpec := *spec
	originSpec.Env = map[string]string{"X": "${service.oc.proxyOrigin}"}
	if _, err := resolveServiceEnv(PluginDataDir("apps"), "oc", &originSpec, 34567, 0, "/d/oc-data"); err == nil || !strings.Contains(err.Error(), "${service.oc.proxyOrigin} needs a console proxy") {
		t.Errorf("resolveServiceEnv(proxyOrigin, no proxy) = %v, want the named placeholder error", err)
	}
	originEnv, err := resolveServiceEnv(PluginDataDir("apps"), "oc", &originSpec, 34567, 41001, "/d/oc-data")
	if err != nil {
		t.Fatalf("resolveServiceEnv(proxyOrigin): %v", err)
	}
	if originEnv["X"] != "http://127.0.0.1:41001" {
		t.Errorf("proxyOrigin = %q, want http://127.0.0.1:41001", originEnv["X"])
	}
	// ${GBOT_PLUGIN_DATA} is a straight replace with the plugin data dir —
	// it must not survive unexpanded like the manifest-context placeholders.
	dataSpec := *spec
	dataSpec.Env = map[string]string{"M": "${GBOT_PLUGIN_DATA}/models"}
	dataEnv, err := resolveServiceEnv(PluginDataDir("apps"), "oc", &dataSpec, 34567, 41001, "/d/oc-data")
	if err != nil {
		t.Fatalf("resolveServiceEnv(GBOT_PLUGIN_DATA): %v", err)
	}
	if dataEnv["M"] != PluginDataDir("apps")+"/models" {
		t.Errorf("GBOT_PLUGIN_DATA = %q, want %s/models", dataEnv["M"], PluginDataDir("apps"))
	}
	// The bare proxyPort placeholder under the same no-proxy condition is the
	// case the guard exists for: it fails on zero, not only on negatives.
	portSpec := *spec
	portSpec.Env = map[string]string{"X": "${service.oc.proxyPort}"}
	if _, err := resolveServiceEnv(PluginDataDir("apps"), "oc", &portSpec, 34567, 0, "/d/oc-data"); err == nil || !strings.Contains(err.Error(), "${service.oc.proxyPort} needs a console proxy") {
		t.Errorf("resolveServiceEnv(proxyPort, no proxy) = %v, want the named placeholder error", err)
	}
	env, err := resolveServiceEnv(PluginDataDir("apps"), "oc", spec, 34567, 41001, "/d/oc-data")
	if err != nil {
		t.Fatalf("resolveServiceEnv: %v", err)
	}
	if env["OOMOL_CONNECT_ORIGIN"] != "http://127.0.0.1:41001" {
		t.Errorf("ORIGIN = %q, want the proxy origin", env["OOMOL_CONNECT_ORIGIN"])
	}
	// The two fields the old proxy-origin fallthrough would have mangled.
	if env["PORT"] != "34567" {
		t.Errorf("PORT = %q, want 34567", env["PORT"])
	}
	if env["OOMOL_CONNECT_DATA_DIR"] != "/d/oc-data" {
		t.Errorf("DATA_DIR = %q, want /d/oc-data", env["OOMOL_CONNECT_DATA_DIR"])
	}
	if env["HOST"] != "127.0.0.1" {
		t.Errorf("HOST = %q, want the literal kept", env["HOST"])
	}
	// proxyPort is the bare number, the other service placeholder an env may carry.
	spec.Env["OOMOL_CONNECT_PROXY_PORT"] = "${service.oc.proxyPort}"
	if env, err = resolveServiceEnv(PluginDataDir("apps"), "oc", spec, 34567, 41001, "/d/oc-data"); err != nil {
		t.Fatalf("resolveServiceEnv(proxyPort): %v", err)
	}
	if env["OOMOL_CONNECT_PROXY_PORT"] != "41001" {
		t.Errorf("PROXY_PORT = %q, want 41001", env["OOMOL_CONNECT_PROXY_PORT"])
	}
	// The bare placeholder passes the same <= 0-bounded boundary as the origin
	// one: port 1 is a port here too.
	if env, err = resolveServiceEnv(PluginDataDir("apps"), "oc", spec, 34567, 1, "/d/oc-data"); err != nil {
		t.Fatalf("resolveServiceEnv(bare proxyPort, 1) = %v, want it to resolve", err)
	}
	if env["OOMOL_CONNECT_PROXY_PORT"] != "1" {
		t.Errorf("PROXY_PORT = %q, want 1", env["OOMOL_CONNECT_PROXY_PORT"])
	}
}

// Close is the daemon's exit path: the console port must be released even for
// a service that is up and serving.
func TestServiceCloseReleasesProxyPort(t *testing.T) {
	mgr, _, _, piece, _ := newServiceFixture(t, "")
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	ready := requireReady(t, mgr)
	mgr.Close()
	portFree(t, ready.ProxyPort)
}

// A job that fails is logged and the whole still returns nil.
func TestServiceQueue_JobFailureIsLogged(t *testing.T) {
	mgr, _, _, piece, _ := newServiceFixture(t, "")
	writeSecret(t, "apps", "adminToken", "bad\x07token")
	buf := captureSlog(t)
	if err := mgr.ReconcileAll(context.Background(), []*PluginPieces{piece}); err != nil {
		t.Fatalf("ReconcileAll = %v, want the job failure logged instead", err)
	}
	if !strings.Contains(buf.String(), "service reconcile failed") || !strings.Contains(buf.String(), "must be a single line without control characters") {
		t.Errorf("log = %s, want the failed job named with its cause", buf.String())
	}
}

// ---------------------------------------------------------------------------
// queries
// ---------------------------------------------------------------------------

func TestServiceQueries(t *testing.T) {
	mgr, _, _, piece, statePath := newServiceFixture(t, "")
	if _, ok := mgr.State("apps", "oc"); ok {
		t.Errorf("State(untracked) ok = true")
	}
	if mgr.McpServers("apps") != nil {
		t.Errorf("McpServers(untracked) = %v, want nil", mgr.McpServers("apps"))
	}
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got, ok := mgr.Pieces("apps")
	if !ok || got != piece {
		t.Errorf("Pieces = %p, %v; want the reconciled piece %p", got, ok, piece)
	}
	_, port, _ := helperState(t, statePath)
	servers := mgr.McpServers("apps")
	if srv := httpServerOf(t, servers, "plugin:apps:oc"); srv.URL != fmt.Sprintf("http://127.0.0.1:%d/mcp", port) {
		t.Errorf("McpServers URL = %q, want the persisted host port", srv.URL)
	}
	// Rows exist before the first report: a nil-manifest piece still yields
	// the starting placeholder, never a nil row panic.
	if err := mgr.Reconcile(context.Background(), &PluginPieces{Name: "empty"}); err != nil {
		t.Fatalf("Reconcile(nil manifest): %v", err)
	}
	if _, ok := mgr.State("empty", "oc"); ok {
		t.Errorf("State(empty) ok = true, want untracked")
	}
}
