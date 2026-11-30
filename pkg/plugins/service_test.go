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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// fake docker
// ---------------------------------------------------------------------------

type fakeHandler func(ctx context.Context) (stdout, stderr string, err error)

// fakeRunner answers by substring of the joined command signature, longest
// key first, and records every signature. An unknown command is an error so
// a test that forgot a handler cannot pass by accident.
type fakeRunner struct {
	mu       sync.Mutex
	handlers map[string]fakeHandler
	calls    []string
}

func newFakeRunner() *fakeRunner {
	f := &fakeRunner{handlers: map[string]fakeHandler{}}
	f.reply("docker info", "28.0.4\n", nil)
	f.reply("compose version", "2.34.0\n", nil)
	f.reply("image inspect", "", nil)
	f.reply(" pull", "", nil)
	f.reply(" up ", "", nil)
	f.reply("ps --all --format json", psReadyLine+"\n", nil)
	f.reply("ps -a --filter label=gbot.plugin", "", nil)
	return f
}

func (f *fakeRunner) reply(key, stdout string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[key] = func(context.Context) (string, string, error) { return stdout, "", err }
}

func (f *fakeRunner) replyStderr(key, stderr string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[key] = func(context.Context) (string, string, error) { return "", stderr, err }
}

func (f *fakeRunner) handle(key string, fn fakeHandler) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[key] = fn
}

func (f *fakeRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	sig := name + " " + strings.Join(args, " ")
	f.mu.Lock()
	f.calls = append(f.calls, sig)
	keys := make([]string, 0, len(f.handlers))
	for k := range f.handlers {
		keys = append(keys, k)
	}
	// Longest key first so "ps -a --filter label=gbot.plugin" beats "ps -a".
	slices.SortFunc(keys, func(a, b string) int { return len(b) - len(a) })
	var fn fakeHandler
	found := false
	for _, k := range keys {
		if strings.Contains(sig, k) {
			fn, found = f.handlers[k], true
			break
		}
	}
	f.mu.Unlock()
	if !found {
		return "", "", fmt.Errorf("fake docker: unexpected command %q", sig)
	}
	return fn(ctx)
}

func (f *fakeRunner) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeRunner) count(sub string) int {
	n := 0
	for _, c := range f.snapshot() {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

func (f *fakeRunner) has(sub string) bool { return f.count(sub) > 0 }

// ---------------------------------------------------------------------------
// recorders
// ---------------------------------------------------------------------------

type recordedState struct {
	plugin string
	st     ServiceState
	calls  []string
}

type stateRecorder struct {
	mu     sync.Mutex
	frames []recordedState
	fake   *fakeRunner
}

func (r *stateRecorder) onState(plugin string, st ServiceState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frames = append(r.frames, recordedState{plugin: plugin, st: st, calls: r.fake.snapshot()})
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
// fixtures
// ---------------------------------------------------------------------------

const (
	testProjectPrefix = "gbot-plugin-test-"
	appsImage         = "ghcr.io/oomol-lab/open-connector:v1.11.0"
)

// The exited ps row was captured from the macos project; the Manager tests
// need one that names their own service.
var exitedServiceRow = strings.Replace(psExitedLine, `"Service":"macos"`, `"Service":"oc"`, 1)

func pieceFromManifest(t *testing.T, name, cfgJSON string, mutate func(m *PluginManifest)) *PluginPieces {
	t.Helper()
	var m PluginManifest
	if err := json.Unmarshal([]byte(appsServiceManifestJSON), &m); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	if mutate != nil {
		mutate(&m)
	}
	var cfg map[string]any
	if cfgJSON != "" {
		if err := json.Unmarshal([]byte(cfgJSON), &cfg); err != nil {
			t.Fatalf("unmarshal cfg: %v", err)
		}
	}
	return &PluginPieces{Name: name, RootPath: filepath.Join(t.TempDir(), name), Manifest: &m, Config: cfg}
}

func newManager(t *testing.T, fake *fakeRunner) (*Manager, *stateRecorder, *listenRecorder) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	mgr := NewServiceManager(fake, ManagerOpts{ProjectPrefix: testProjectPrefix, UID: 1000, GID: 1000})
	rec := &stateRecorder{fake: fake}
	lis := &listenRecorder{}
	mgr.OnState(rec.onState)
	mgr.listenFn = lis.listen
	t.Cleanup(mgr.Close)
	return mgr, rec, lis
}

func dataDirOf(plugin string) string { return PluginDataDir(plugin) }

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

// downCommands returns the `compose ... down` calls, ignoring the up/ps of a
// reconcile that ran before the Stop.
func downCommands(fake *fakeRunner) []string {
	var out []string
	for _, c := range fake.snapshot() {
		if strings.HasPrefix(c, "docker compose -p") && strings.Contains(c, " down") {
			out = append(out, c)
		}
	}
	return out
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

// requireCallPrefixes asserts the exact command sequence, comparing each call
// by prefix so the tab-separated --format argument need not be repeated.
func requireCallPrefixes(t *testing.T, fake *fakeRunner, want []string) {
	t.Helper()
	calls := fake.snapshot()
	if len(calls) != len(want) {
		t.Fatalf("calls = %v, want %d commands", calls, len(want))
	}
	for i, sub := range want {
		if !strings.HasPrefix(calls[i], sub) {
			t.Errorf("call %d = %q, want prefix %q", i, calls[i], sub)
		}
	}
}

// ---------------------------------------------------------------------------
// OSCommandRunner
// ---------------------------------------------------------------------------

func TestOSCommandRunner(t *testing.T) {
	r := OSCommandRunner()
	stdout, stderr, err := r.Run(context.Background(), "sh", "-c", "echo out; echo err >&2")
	if err != nil || stdout != "out\n" || stderr != "err\n" {
		t.Errorf("Run = %q, %q, %v; want out/err captured, nil", stdout, stderr, err)
	}
	_, _, err = r.Run(context.Background(), "sh", "-c", "echo boom >&2; exit 3")
	if err == nil || !strings.Contains(err.Error(), "exited 3") || !strings.Contains(err.Error(), "boom") {
		t.Errorf("Run(exit 3) = %v, want exit code and stderr tail in the error", err)
	}
	_, _, err = r.Run(context.Background(), "gbot-no-such-binary")
	if err == nil {
		t.Errorf("Run(missing binary) = nil error")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = r.Run(ctx, "sh", "-c", "sleep 5")
	if err == nil {
		t.Errorf("Run(cancelled ctx) = nil error")
	}
	// A long stderr is reported by its tail only.
	_, _, err = r.Run(context.Background(), "sh", "-c", "printf 'x%.0s' $(seq 500); echo ' END' >&2; exit 1")
	if err == nil || strings.Contains(err.Error(), strings.Repeat("x", 401)) || !strings.Contains(err.Error(), "END") {
		t.Errorf("Run(long stderr) = %.120q..., want only the last %d bytes", err, stderrTailBytes)
	}
}

// ---------------------------------------------------------------------------
// secrets + directories
// ---------------------------------------------------------------------------

func TestServiceSecrets_FirstRunGenerates(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	if _, err := os.Stat(filepath.Join(dataDirOf("apps"), "secrets")); !os.IsNotExist(err) {
		t.Fatalf("precondition: secrets dir already exists")
	}
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	adminPath := secretPath(PluginDataDir("apps"), "adminToken")
	admin := strings.TrimSpace(string(readBytes(t, adminPath)))
	runtimeToken := strings.TrimSpace(string(readBytes(t, secretPath(PluginDataDir("apps"), "runtimeToken"))))
	if len(admin) != 44 || len(runtimeToken) != 44 {
		t.Errorf("secret lengths = %d/%d, want 44 each", len(admin), len(runtimeToken))
	}
	if filePerm(t, adminPath) != 0o600 || filePerm(t, secretPath(PluginDataDir("apps"), "runtimeToken")) != 0o600 {
		t.Errorf("secret mode = %o/%o, want 600", filePerm(t, adminPath), filePerm(t, secretPath(PluginDataDir("apps"), "runtimeToken")))
	}
	if got := filePerm(t, filepath.Dir(adminPath)); got != 0o700 {
		t.Errorf("secrets dir mode = %o, want 700", got)
	}
	if got := filePerm(t, dataDirOf("apps")); got != 0o700 {
		t.Errorf("data dir mode = %o, want 700", got)
	}
	before := readBytes(t, adminPath)
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if after := readBytes(t, adminPath); string(after) != string(before) {
		t.Errorf("adminToken changed on the second reconcile: %q -> %q", before, after)
	}

	// Same secret name under another plugin is a different file.
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "other", "", nil)); err != nil {
		t.Fatalf("Reconcile(other): %v", err)
	}
	other := strings.TrimSpace(string(readBytes(t, secretPath(PluginDataDir("other"), "adminToken"))))
	if len(other) != 44 || other == admin {
		t.Errorf("other/adminToken = %q, want a distinct 44-char value", other)
	}
}

func TestServiceSecrets_BadAndBlank(t *testing.T) {
	fake := newFakeRunner()
	mgr, rec, _ := newManager(t, fake)
	adminPath := secretPath(PluginDataDir("apps"), "adminToken")
	writeSecret(t, "apps", "adminToken", "a'b")

	err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil))
	if err == nil || !strings.Contains(err.Error(), "must be a single line without quotes") {
		t.Fatalf("Reconcile = %v, want the quote error", err)
	}
	if got := readBytes(t, adminPath); string(got) != "a'b" {
		t.Errorf("adminToken = %q, want the user's file untouched", got)
	}
	if fake.has("docker") {
		t.Errorf("commands = %v, want none for a local misconfiguration", fake.snapshot())
	}
	st, ok := mgr.State("apps", "oc")
	if !ok || st.State != stateCrashed || !strings.Contains(st.Error, "must be a single line without quotes") {
		t.Errorf("State = %+v, %v; want crashed naming the secret", st, ok)
	}
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateCrashed}) {
		t.Errorf("frames = %v, want exactly [crashed]", got)
	}
	if _, err := os.Stat(secretPath(PluginDataDir("apps"), "runtimeToken")); !os.IsNotExist(err) {
		t.Errorf("a later secret must not be generated after the failure: %v", err)
	}

	writeSecret(t, "apps", "adminToken", "   \n")
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile after blanking: %v", err)
	}
	if got := strings.TrimSpace(string(readBytes(t, adminPath))); len(got) != 44 || got == "a'b" {
		t.Errorf("blank adminToken regenerated as %q, want 44 chars", got)
	}
	if filePerm(t, adminPath) != 0o600 {
		t.Errorf("regenerated mode = %o, want 600", filePerm(t, adminPath))
	}
}

// ---------------------------------------------------------------------------
// state machine (frame-before-command snapshots)
// ---------------------------------------------------------------------------

func TestServiceStateMachine_NoDockerNoCompose(t *testing.T) {
	fake := newFakeRunner()
	mgr, rec, _ := newManager(t, fake)
	fake.reply("docker info", "", errors.New("cannot connect"))
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	st, ok := mgr.State("apps", "oc")
	if !ok || st.State != stateNoDocker || st.Error != "cannot connect" {
		t.Errorf("State = %+v, %v; want no-docker with the error", st, ok)
	}
	if calls := fake.snapshot(); len(calls) != 1 || !strings.HasPrefix(calls[0], "docker info") {
		t.Errorf("calls = %v, want only docker info", calls)
	}

	fake.reply("docker info", "28.0.4\n", nil)
	fake.reply("compose version", "", errors.New("no compose"))
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if st, _ = mgr.State("apps", "oc"); st.State != stateNoCompose || st.Error != "no compose" {
		t.Errorf("State = %+v, want no-compose", st)
	}
	if calls := fake.snapshot(); len(calls) != 3 || !strings.Contains(calls[2], "compose version") {
		t.Errorf("calls = %v, want info, version", calls)
	}
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateNoDocker, stateNoCompose}) {
		t.Errorf("frames = %v", got)
	}
}

func TestServiceStateMachine_PullPathFrames(t *testing.T) {
	fake := newFakeRunner()
	mgr, rec, _ := newManager(t, fake)
	fake.reply("image inspect", "", errors.New("no such image"))
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	frames := rec.list()
	if got := rec.states(); !reflect.DeepEqual(got, []string{statePulling, stateStarting, stateReady}) {
		t.Fatalf("frames = %v, want exactly [pulling starting ready]", got)
	}
	for i, fr := range frames {
		if fr.st.ID != "oc" {
			t.Errorf("frame %d = %+v, want the oc service", i, fr.st)
		}
	}
	proj := testProjectPrefix + "apps"
	composePath := filepath.Join(dataDirOf("apps"), "services", "oc", "compose.yml")
	want := [][]string{
		{"docker info", "compose version", "image inspect"},
		{"docker info", "compose version", "image inspect", "pull"},
		{"docker info", "compose version", "image inspect", "pull", "up -d --wait --wait-timeout 300", "ps --all --format json"},
	}
	for i, wantSubs := range want {
		calls := frames[i].calls
		if len(calls) != len(wantSubs) {
			t.Errorf("frame %d (%s) saw %d commands %v, want %d", i, frames[i].st.State, len(calls), calls, len(wantSubs))
			continue
		}
		for j, sub := range wantSubs {
			if !strings.Contains(calls[j], sub) {
				t.Errorf("frame %d call %d = %q, want it to contain %q", i, j, calls[j], sub)
			}
		}
	}
	// Full command shapes.
	calls := fake.snapshot()
	if calls[3] != "docker compose -p "+proj+" -f "+composePath+" pull" {
		t.Errorf("pull = %q", calls[3])
	}
	if calls[4] != "docker compose -p "+proj+" -f "+composePath+" up -d --wait --wait-timeout 300" {
		t.Errorf("up = %q", calls[4])
	}
	if calls[5] != "docker compose -p "+proj+" -f "+composePath+" ps --all --format json" {
		t.Errorf("ps = %q", calls[5])
	}
	if calls[0] != "docker info --format {{.ServerVersion}}" || calls[1] != "docker compose version --short" || calls[2] != "docker image inspect "+appsImage {
		t.Errorf("preflight = %q %q %q", calls[0], calls[1], calls[2])
	}
}

func TestServiceStateMachine_ImagePresentAndReadyFrame(t *testing.T) {
	fake := newFakeRunner()
	mgr, rec, _ := newManager(t, fake)
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	frames := rec.list()
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady}) {
		t.Fatalf("frames = %v, want exactly [starting ready]", got)
	}
	if frames[0].st.ID != "oc" || frames[0].plugin != "apps" {
		t.Errorf("starting frame = %+v", frames[0])
	}
	ready := frames[1].st
	admin := strings.TrimSpace(string(readBytes(t, secretPath(PluginDataDir("apps"), "adminToken"))))
	if ready.Env["OOMOL_CONNECT_ADMIN_TOKEN"] != admin || ready.Env["OOMOL_CONNECT_RUNTIME_TOKEN"] == "" {
		t.Errorf("ready Env = %v, want the generated secrets resolved", ready.Env)
	}
	if ready.Env["OOMOL_CONNECT_ORIGIN"] != fmt.Sprintf("http://127.0.0.1:%d", ready.ProxyPort) {
		t.Errorf("ready Env ORIGIN = %q, want the proxy origin", ready.Env["OOMOL_CONNECT_ORIGIN"])
	}
	if ready.HostPort != 34567 || ready.ProxyPort <= 0 || ready.Error != "" {
		t.Errorf("ready frame = %+v", ready)
	}
	if frames[0].st.Env != nil {
		t.Errorf("the %s frame carries Env: %v", frames[0].st.State, frames[0].st.Env)
	}
	if st := requireReady(t, mgr); !reflect.DeepEqual(st, ready) {
		t.Errorf("State() = %+v, want the ready frame %+v", st, ready)
	}

	// state.json is exact and the env file is what compose will read.
	statePath := serviceStatePath(PluginDataDir("apps"), "oc")
	var persisted serviceStateFile
	if err := json.Unmarshal(readBytes(t, statePath), &persisted); err != nil {
		t.Fatalf("state.json: %v", err)
	}
	if persisted.HostPort != 34567 || persisted.ProxyPort != ready.ProxyPort || persisted.Image != appsImage ||
		!persisted.KeepData || persisted.VolumeFrom != filepath.Join(dataDirOf("apps"), "oc-data") || persisted.UpdatedAt == "" {
		t.Errorf("state.json = %+v", persisted)
	}
	if filePerm(t, statePath) != 0o600 {
		t.Errorf("state.json mode = %o, want 600", filePerm(t, statePath))
	}
	envPath := filepath.Join(dataDirOf("apps"), "services", "oc", "compose.env")
	wantEnv := fmt.Sprintf("OOMOL_CONNECT_ADMIN_TOKEN='%s'\nOOMOL_CONNECT_ORIGIN='http://127.0.0.1:%d'\nOOMOL_CONNECT_RUNTIME_TOKEN='%s'\n",
		admin, ready.ProxyPort, strings.TrimSpace(string(readBytes(t, secretPath(PluginDataDir("apps"), "runtimeToken")))))
	if got := string(readBytes(t, envPath)); got != wantEnv {
		t.Errorf("compose.env = %q, want %q", got, wantEnv)
	}
	if filePerm(t, envPath) != 0o600 {
		t.Errorf("compose.env mode = %o, want 600", filePerm(t, envPath))
	}
	composePath := filepath.Join(dataDirOf("apps"), "services", "oc", "compose.yml")
	if filePerm(t, composePath) != 0o600 {
		t.Errorf("compose.yml mode = %o, want 600", filePerm(t, composePath))
	}
	if got := string(readBytes(t, composePath)); !strings.Contains(got, "image: "+appsImage) || !strings.Contains(got, "user: \"1000:1000\"") {
		t.Errorf("compose.yml = %s", got)
	}
	if info, err := os.Stat(filepath.Join(dataDirOf("apps"), "oc-data")); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Errorf("oc-data dir = %v, %v; want a 700 directory", info, err)
	}

	// Second reconcile: same commands, no pull, no scan, [starting ready] again.
	fake.mu.Lock()
	fake.calls = nil
	fake.mu.Unlock()
	rec.mu.Lock()
	rec.frames = nil
	rec.mu.Unlock()
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if calls := fake.snapshot(); len(calls) != 5 || fake.has("label=gbot.plugin") || fake.has(" pull") {
		t.Errorf("second reconcile calls = %v, want exactly info, version, image inspect, up, ps", calls)
	}
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady}) {
		t.Errorf("second reconcile frames = %v, want [starting ready]", got)
	}
}

func TestServiceStateMachine_Failures(t *testing.T) {
	cases := []struct {
		name      string
		arrange   func(fake *fakeRunner)
		wantErr   string
		wantState string
	}{
		{"up fails", func(fake *fakeRunner) {
			fake.replyStderr(" up ", "pull access denied", errors.New("exit 1"))
		}, "pull access denied", stateCrashed},
		{"ps exited", func(fake *fakeRunner) {
			fake.reply("ps --all --format json", exitedServiceRow+"\n", nil)
		}, "exit 137", stateCrashed},
		{"ps unhealthy", func(fake *fakeRunner) {
			fake.reply("ps --all --format json", strings.Replace(psReadyLine, `"Health":"healthy"`, `"Health":"unhealthy"`, 1)+"\n", nil)
		}, "unhealthy", stateCrashed},
		{"ps empty", func(fake *fakeRunner) {
			fake.reply("ps --all --format json", "", nil)
		}, "no container for service oc", stateCrashed},
		{"ps invalid", func(fake *fakeRunner) {
			fake.reply("ps --all --format json", "not json\n", nil)
		}, "parse compose ps line", stateCrashed},
		{"no loopback publisher", func(fake *fakeRunner) {
			fake.reply("ps --all --format json", strings.Replace(psReadyLine, `"URL":"127.0.0.1"`, `"URL":"0.0.0.0"`, 1)+"\n", nil)
		}, "no loopback publisher for port 3000", stateCrashed},
		{"pull fails", func(fake *fakeRunner) {
			fake.reply("image inspect", "", errors.New("no such image"))
			fake.replyStderr(" pull", "registry down", errors.New("exit 1"))
		}, "registry down", stateCrashed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeRunner()
			mgr, rec, lis := newManager(t, fake)
			tc.arrange(fake)
			err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Reconcile = %v, want error containing %q", err, tc.wantErr)
			}
			st, ok := mgr.State("apps", "oc")
			if !ok || st.State != tc.wantState || !strings.Contains(st.Error, tc.wantErr) || st.HostPort != 0 {
				t.Errorf("State = %+v, %v; want %s with %q", st, ok, tc.wantState, tc.wantErr)
			}
			frames := rec.list()
			if got := rec.states(); len(got) != 2 || got[1] != stateCrashed || (got[0] != stateStarting && got[0] != statePulling) {
				t.Errorf("frames = %v, want one pre-crash frame then crashed", got)
			}
			for i, fr := range frames {
				if fr.st.ID != "oc" {
					t.Errorf("frame %d = %+v, want the oc service", i, fr.st)
				}
			}
			if _, err := os.Stat(serviceStatePath(PluginDataDir("apps"), "oc")); !os.IsNotExist(err) {
				t.Errorf("state.json must not be written for a crashed service")
			}
			// A listener created in the failed pass is closed and forgotten,
			// so the next pass listens afresh instead of reusing a dead proxy.
			if lis.count() != 1 {
				t.Fatalf("listen calls = %d, want 1", lis.count())
			}
			portFree(t, lis.lastPort())
			if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("second Reconcile = %v, want the same failure %q", err, tc.wantErr)
			}
			if lis.count() != 2 {
				t.Errorf("listen calls after the second pass = %d, want 2", lis.count())
			}
			portFree(t, lis.lastPort())
		})
	}
}

func TestServiceStateMachine_RunningWithoutHealthStaysStarting(t *testing.T) {
	fake := newFakeRunner()
	mgr, rec, _ := newManager(t, fake)
	fake.reply("ps --all --format json", psNoHealthLine+"\n", nil)
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if st, _ := mgr.State("apps", "oc"); st.State != stateStarting || st.HostPort != 0 {
		t.Errorf("State = %+v, want the defensive starting", st)
	}
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting}) {
		t.Errorf("frames = %v, want exactly [starting]", got)
	}
	// A second pass reaches the same state: emit's dedupe keeps it silent.
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting}) {
		t.Errorf("frames after the second pass = %v, want the unchanged state kept silent", got)
	}
}

func TestServiceStateMachine_MultiLinePicksRunning(t *testing.T) {
	exitedOc := exitedServiceRow
	for _, tc := range []struct {
		name string
		ps   string
	}{
		{"exited first", exitedOc + "\n" + psReadyLine + "\n"},
		{"running first", psReadyLine + "\n" + exitedOc + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeRunner()
			mgr, _, _ := newManager(t, fake)
			fake.reply("ps --all --format json", tc.ps, nil)
			if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if st := requireReady(t, mgr); st.HostPort != 34567 {
				t.Errorf("HostPort = %d, want the running row's 34567", st.HostPort)
			}
		})
	}
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	fake.reply("ps --all --format json", exitedOc+"\n", nil)
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err == nil || !strings.Contains(err.Error(), "exit 137") {
		t.Errorf("Reconcile with only an exited row = %v, want exit 137", err)
	}
}

func TestServiceStateMachine_StringPortsAndNoHealthKey(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	// The no-health fixture is the "defensive starting" shape; add Health so
	// the string-typed ports reach pickHostPort.
	fake.reply("ps --all --format json", strings.Replace(psNoHealthLine, `"State":"running"`, `"State":"running","Health":"healthy"`, 1)+"\n", nil)
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if st := requireReady(t, mgr); st.HostPort != 40001 {
		t.Errorf("HostPort = %d, want 40001 parsed from string ports", st.HostPort)
	}
}

// ---------------------------------------------------------------------------
// proxy reuse
// ---------------------------------------------------------------------------

func TestServiceProxyReuse(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, lis := newManager(t, fake)
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	first := requireReady(t, mgr)
	envPath := filepath.Join(dataDirOf("apps"), "services", "oc", "compose.env")
	statePath := serviceStatePath(PluginDataDir("apps"), "oc")
	envBefore, stateBefore := readBytes(t, envPath), readBytes(t, statePath)
	if lis.count() != 1 {
		t.Fatalf("listen calls = %d, want 1", lis.count())
	}
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	second := requireReady(t, mgr)
	if lis.count() != 1 || second.ProxyPort != first.ProxyPort {
		t.Errorf("listen calls = %d, ProxyPort %d -> %d; want the listener reused", lis.count(), first.ProxyPort, second.ProxyPort)
	}
	if string(readBytes(t, envPath)) != string(envBefore) {
		t.Errorf("compose.env changed on the second reconcile; compose would recreate the container")
	}
	if string(readBytes(t, statePath)) != string(stateBefore) {
		t.Errorf("state.json changed on the second reconcile")
	}
}

func TestServiceProxyReuse_ColdStartPreferredTaken(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, lis := newManager(t, fake)
	occupied, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = occupied.Close() }()
	P := occupied.Addr().(*net.TCPAddr).Port
	writeServiceStateFile(t, "apps", "oc", fmt.Sprintf(`{"hostPort":34567,"proxyPort":%d}`, P))

	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	st := requireReady(t, mgr)
	if lis.last() != P {
		t.Errorf("listen preferred = %d, want the persisted %d", lis.last(), P)
	}
	if st.ProxyPort == P || st.ProxyPort <= 0 {
		t.Errorf("ProxyPort = %d, want a fallback other than %d", st.ProxyPort, P)
	}
	env := string(readBytes(t, filepath.Join(dataDirOf("apps"), "services", "oc", "compose.env")))
	if !strings.Contains(env, fmt.Sprintf("OOMOL_CONNECT_ORIGIN='http://127.0.0.1:%d'", st.ProxyPort)) {
		t.Errorf("compose.env = %q, want the new origin (the container will be recreated once)", env)
	}
}

// ---------------------------------------------------------------------------
// startup scan and unloadable plugins
// ---------------------------------------------------------------------------

func writeStateAndData(t *testing.T, plugin, stateJSON string, withData bool) string {
	t.Helper()
	writeServiceStateFile(t, plugin, "oc", stateJSON)
	vol := filepath.Join(dataDirOf(plugin), "oc-data")
	if withData {
		if err := os.MkdirAll(vol, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", vol, err)
		}
		if err := os.WriteFile(filepath.Join(vol, "db.sqlite"), []byte("data"), 0o600); err != nil {
			t.Fatalf("write data: %v", err)
		}
	}
	return vol
}

func TestServiceOrphanSweep(t *testing.T) {
	t.Run("keeps data without compose file", func(t *testing.T) {
		fake := newFakeRunner()
		mgr, _, _ := newManager(t, fake)
		fake.reply("ps -a --filter label=gbot.plugin", "id1\tapps\toc\tgbot-plugin-test-apps\nid2\told\toc\tgbot-plugin-test-old\n", nil)
		fake.reply("ps -aq --filter label=com.docker.compose.project=gbot-plugin-test-old", "id2\n", nil)
		fake.reply("network ls -q --filter label=com.docker.compose.project=gbot-plugin-test-old", "", nil)
		vol := writeStateAndData(t, "old", fmt.Sprintf(`{"keepData":true,"volumeFrom":%q}`, filepath.Join(dataDirOf("old"), "oc-data")), true)
		buf := captureSlog(t)
		if err := mgr.ReconcileAll(context.Background(), []*PluginPieces{pieceFromManifest(t, "apps", "", nil)}); err != nil {
			t.Fatalf("ReconcileAll: %v", err)
		}
		calls := fake.snapshot()
		want := []string{
			"docker ps -a --filter label=gbot.plugin --format ",
			"docker ps -aq --filter label=com.docker.compose.project=gbot-plugin-test-old",
			"docker rm -f id2",
			"docker network ls -q --filter label=com.docker.compose.project=gbot-plugin-test-old",
			"docker info",
			"docker compose version",
			"docker image inspect",
			"docker compose -p gbot-plugin-test-apps",
			"docker compose -p gbot-plugin-test-apps",
		}
		requireCallPrefixes(t, fake, want)
		if fake.has("network rm") || fake.has(" down") {
			t.Errorf("calls = %v, want no network rm and no down", calls)
		}
		if _, err := os.Stat(filepath.Join(vol, "db.sqlite")); err != nil {
			t.Errorf("keepData:true data removed: %v", err)
		}
		if !strings.Contains(buf.String(), "removed orphan service containers") || !strings.Contains(buf.String(), "plugin=old") {
			t.Errorf("log missing the orphan removal; got:\n%s", buf.String())
		}
	})

	t.Run("removes data with compose file", func(t *testing.T) {
		fake := newFakeRunner()
		mgr, _, _ := newManager(t, fake)
		fake.reply("ps -a --filter label=gbot.plugin", "id2\told\toc\tgbot-plugin-test-old\n", nil)
		fake.reply("ps -aq --filter label=com.docker.compose.project=gbot-plugin-test-old", "", nil)
		vol := writeStateAndData(t, "old", fmt.Sprintf(`{"keepData":false,"volumeFrom":%q}`, filepath.Join(dataDirOf("old"), "oc-data")), true)
		writePluginFixture(t, dataDirOf("old"), "services/oc", map[string]string{"compose.yml": "services: {}\n"})
		if err := mgr.ReconcileAll(context.Background(), nil); err != nil {
			t.Fatalf("ReconcileAll: %v", err)
		}
		want := []string{
			"docker ps -a --filter label=gbot.plugin --format ",
			"docker compose -p gbot-plugin-test-old -f " + filepath.Join(dataDirOf("old"), "services", "oc", "compose.yml") + " down -v",
			"docker ps -aq --filter label=com.docker.compose.project=gbot-plugin-test-old",
			"docker network ls -q --filter label=com.docker.compose.project=gbot-plugin-test-old",
		}
		requireCallPrefixes(t, fake, want)
		if _, err := os.Stat(vol); !os.IsNotExist(err) {
			t.Errorf("keepData:false data still present at %s", vol)
		}
	})

	t.Run("foreign project prefix ignored", func(t *testing.T) {
		fake := newFakeRunner()
		mgr, _, _ := newManager(t, fake)
		fake.reply("ps -a --filter label=gbot.plugin", "id9\tother\toc\tother-proj\n", nil)
		if err := mgr.ReconcileAll(context.Background(), nil); err != nil {
			t.Fatalf("ReconcileAll: %v", err)
		}
		if calls := fake.snapshot(); len(calls) != 1 {
			t.Errorf("calls = %v, want only the scan", calls)
		}
	})

	t.Run("scan failure skips sweep", func(t *testing.T) {
		fake := newFakeRunner()
		mgr, _, _ := newManager(t, fake)
		fake.reply("ps -a --filter label=gbot.plugin", "", errors.New("docker ps failed"))
		buf := captureSlog(t)
		if err := mgr.ReconcileAll(context.Background(), []*PluginPieces{pieceFromManifest(t, "apps", "", nil)}); err != nil {
			t.Fatalf("ReconcileAll: %v", err)
		}
		if fake.has("rm -f") || fake.has(" down") || fake.count("docker info") != 1 {
			t.Errorf("calls = %v, want no removal and one reconcile", fake.snapshot())
		}
		if !strings.Contains(buf.String(), "orphan scan skipped") {
			t.Errorf("log missing the skipped scan; got:\n%s", buf.String())
		}
	})
}

// Each variant gets its own HOME (newManager redirects it) because the
// plugin's data dir — state.json and oc-data — is HOME-based.
func TestServiceOrphanSweep_UnloadablePluginIsNotAnOrphan(t *testing.T) {
	keepDataFalse := func() string {
		return fmt.Sprintf(`{"keepData":false,"volumeFrom":%q}`, filepath.Join(dataDirOf("apps2"), "oc-data"))
	}
	scanRow := "id2\tapps2\toc\tgbot-plugin-test-apps2\n"

	t.Run("broken manifest is not an orphan", func(t *testing.T) {
		fake := newFakeRunner()
		mgr, _, _ := newManager(t, fake)
		pluginsDir := filepath.Join(homeDir(t), ".gbot", "plugins")
		pluginsDirOverride = pluginsDir
		defer func() { pluginsDirOverride = "" }()
		writePluginFixture(t, pluginsDir, "apps2", map[string]string{"plugin.json": `{"name":`})
		vol := writeStateAndData(t, "apps2", keepDataFalse(), true)
		fake.reply("ps -a --filter label=gbot.plugin", scanRow, nil)
		buf := captureSlog(t)
		if err := mgr.ReconcileAll(context.Background(), []*PluginPieces{pieceFromManifest(t, "apps", "", nil)}); err != nil {
			t.Fatalf("ReconcileAll: %v", err)
		}
		if fake.has("rm -f") || fake.has(" down") || fake.has("network rm") {
			t.Errorf("calls = %v, want nothing done to the unloadable plugin", fake.snapshot())
		}
		if _, err := os.Stat(filepath.Join(vol, "db.sqlite")); err != nil {
			t.Errorf("unloadable plugin's data removed: %v", err)
		}
		if !strings.Contains(buf.String(), "unloadable") {
			t.Errorf("log missing the unloadable warning; got:\n%s", buf.String())
		}
	})

	// Valid plugin.json with broken hooks: the tolerant pieces path keeps the
	// plugin, so it is reconciled and never swept.
	t.Run("broken hooks keep the plugin in pieces", func(t *testing.T) {
		fake := newFakeRunner()
		mgr, _, _ := newManager(t, fake)
		pluginsDir := filepath.Join(homeDir(t), ".gbot", "plugins")
		pluginsDirOverride = pluginsDir
		defer func() { pluginsDirOverride = "" }()
		writePluginFixture(t, pluginsDir, "apps2", map[string]string{
			"plugin.json":      appsServiceManifestJSON,
			"hooks/hooks.json": `{"hooks": {`,
		})
		pieces, err := LoadPluginPiecesTolerant(pluginsDir, nil)
		if err != nil {
			t.Fatalf("LoadPluginPiecesTolerant: %v", err)
		}
		if len(pieces) != 1 || pieces[0].Name != "apps2" || pieces[0].Hooks != nil {
			t.Fatalf("pieces = %v, want apps2 alone and hook-less", pieceNames(pieces))
		}
		vol := writeStateAndData(t, "apps2", keepDataFalse(), true)
		fake.reply("ps -a --filter label=gbot.plugin", scanRow, nil)
		buf := captureSlog(t)
		if err := mgr.ReconcileAll(context.Background(), pieces); err != nil {
			t.Fatalf("ReconcileAll: %v", err)
		}
		if fake.has("rm -f") || fake.has(" down") || fake.has("network rm") {
			t.Errorf("calls = %v, want no sweep for a plugin in pieces", fake.snapshot())
		}
		if fake.count("docker info") != 1 {
			t.Errorf("docker info calls = %d, want one for the plugin in pieces", fake.count("docker info"))
		}
		if strings.Contains(buf.String(), "unloadable") {
			t.Errorf("a plugin in pieces must not be judged unloadable; got:\n%s", buf.String())
		}
		if _, err := os.Stat(filepath.Join(vol, "db.sqlite")); err != nil {
			t.Errorf("a plugin in pieces lost its data: %v", err)
		}
	})

	// Loadable but absent from pieces means the plugin was disabled: its
	// containers and (with keepData:false) its data go.
	t.Run("loadable but absent from pieces is an orphan", func(t *testing.T) {
		fake := newFakeRunner()
		mgr, _, _ := newManager(t, fake)
		pluginsDir := filepath.Join(homeDir(t), ".gbot", "plugins")
		pluginsDirOverride = pluginsDir
		defer func() { pluginsDirOverride = "" }()
		writePluginFixture(t, pluginsDir, "apps2", map[string]string{"plugin.json": appsServiceManifestJSON})
		vol := writeStateAndData(t, "apps2", keepDataFalse(), true)
		fake.reply("ps -a --filter label=gbot.plugin", scanRow, nil)
		fake.reply("ps -aq --filter label=com.docker.compose.project=gbot-plugin-test-apps2", "id2\n", nil)
		if err := mgr.ReconcileAll(context.Background(), []*PluginPieces{pieceFromManifest(t, "apps", "", nil)}); err != nil {
			t.Fatalf("ReconcileAll: %v", err)
		}
		if !fake.has("docker rm -f id2") {
			t.Errorf("calls = %v, want the disabled plugin's container removed", fake.snapshot())
		}
		if _, err := os.Stat(vol); !os.IsNotExist(err) {
			t.Errorf("disabled plugin with keepData:false still has data at %s", vol)
		}
	})
}

func TestServiceTrackedPluginGone(t *testing.T) {
	pluginsDir := filepath.Join(homeDir(t), ".gbot", "plugins")
	pluginsDirOverride = pluginsDir
	defer func() { pluginsDirOverride = "" }()
	writePluginFixture(t, pluginsDir, "apps", map[string]string{"plugin.json": appsServiceManifestJSON})

	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	first := requireReady(t, mgr)

	// Broken manifest: keep tracking, leave the container alone.
	writePluginFixture(t, pluginsDir, "apps", map[string]string{"plugin.json": `{"name":`})
	buf := captureSlog(t)
	if err := mgr.ReconcileAll(context.Background(), nil); err != nil {
		t.Fatalf("ReconcileAll: %v", err)
	}
	if fake.has(" down") {
		t.Errorf("calls = %v, want no down for an unloadable tracked plugin", fake.snapshot())
	}
	if st, ok := mgr.State("apps", "oc"); !ok || st.State != stateReady {
		t.Errorf("State = %+v, %v; want still tracked and ready", st, ok)
	}
	if !strings.Contains(buf.String(), "unloadable") {
		t.Errorf("log missing the unloadable warning; got:\n%s", buf.String())
	}

	// Repaired but absent from pieces: disabled, stop and forget.
	writePluginFixture(t, pluginsDir, "apps", map[string]string{"plugin.json": appsServiceManifestJSON})
	if err := mgr.ReconcileAll(context.Background(), nil); err != nil {
		t.Fatalf("ReconcileAll: %v", err)
	}
	downs := downCommands(fake)
	if len(downs) != 1 || strings.Contains(downs[0], "-v") {
		t.Errorf("calls = %v, want exactly one down without -v", fake.snapshot())
	}
	if _, ok := mgr.Pieces("apps"); ok {
		t.Errorf("Pieces(apps) still tracked after the plugin left pieces")
	}
	if _, ok := mgr.State("apps", "oc"); ok {
		t.Errorf("State(apps) still answered after untracking")
	}
	portFree(t, first.ProxyPort)
}

func homeDir(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home: %v", err)
	}
	return home
}

// ---------------------------------------------------------------------------
// Stop
// ---------------------------------------------------------------------------

// Stop after a ready reconcile brings the container down once (only when
// compose.yml exists — a service that never came up has nothing to stop),
// reports stopped without notifying, and is idempotent: a second Stop is
// the same down again and still no frame.
func TestServiceStopIsIdempotent(t *testing.T) {
	for _, withCompose := range []bool{false, true} {
		t.Run(fmt.Sprintf("compose.yml=%v", withCompose), func(t *testing.T) {
			fake := newFakeRunner()
			mgr, rec, _ := newManager(t, fake)
			if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			first := requireReady(t, mgr)
			if !withCompose {
				if err := os.Remove(filepath.Join(dataDirOf("apps"), "services", "oc", "compose.yml")); err != nil {
					t.Fatalf("remove compose.yml: %v", err)
				}
			}
			fake.mu.Lock()
			fake.calls = nil
			fake.mu.Unlock()

			if err := mgr.Stop(context.Background(), "apps"); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			downCalls := fake.count(" down")
			if withCompose && (downCalls != 1 || fake.has("-v")) {
				t.Errorf("calls = %v, want exactly one down without -v", fake.snapshot())
			}
			if !withCompose && len(fake.snapshot()) != 0 {
				t.Errorf("calls = %v, want none without compose.yml", fake.snapshot())
			}
			st, ok := mgr.State("apps", "oc")
			if !ok || st.ID != "oc" || st.State != stateStopped || st.HostPort != 0 || st.ProxyPort != 0 || st.Error != "" || st.Env != nil {
				t.Errorf("State = %+v, %v; want {oc stopped}", st, ok)
			}
			// The reconcile's own frames, nothing from Stop.
			if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady}) {
				t.Errorf("frames = %v, want exactly [starting ready]: Stop must not notify", got)
			}
			portFree(t, first.ProxyPort)

			// Stop is idempotent and silent.
			if err := mgr.Stop(context.Background(), "apps"); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if withCompose && fake.count(" down") != 2 || !withCompose && len(fake.snapshot()) != 0 {
				t.Errorf("calls = %v, want Stop to down once more (or nothing)", fake.snapshot())
			}
			if st, _ = mgr.State("apps", "oc"); st.State != stateStopped {
				t.Errorf("State after Stop = %+v, want stopped", st)
			}
			if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady}) {
				t.Errorf("frames after the second Stop = %v, Stop must not notify", got)
			}
		})
	}
}

func TestServiceStopKeepData(t *testing.T) {
	for _, keep := range []bool{true, false} {
		t.Run(fmt.Sprintf("keepData=%v", keep), func(t *testing.T) {
			fake := newFakeRunner()
			mgr, _, _ := newManager(t, fake)
			piece := pieceFromManifest(t, "apps", "", func(m *PluginManifest) { m.Services["oc"].KeepData = keep })
			if err := mgr.Reconcile(context.Background(), piece); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			first := requireReady(t, mgr)
			vol := filepath.Join(dataDirOf("apps"), "oc-data")
			if err := mgr.Stop(context.Background(), "apps"); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if st, ok := mgr.State("apps", "oc"); !ok || st.State != stateStopped {
				t.Errorf("State after Stop = %+v, %v; want stopped", st, ok)
			}
			downs := downCommands(fake)
			if len(downs) != 1 {
				t.Fatalf("compose calls = %v, want exactly one down", downs)
			}
			if withV := strings.Contains(downs[0], "-v"); withV == keep {
				t.Errorf("down = %q, keepData=%v", downs[0], keep)
			}
			_, err := os.Stat(vol)
			if keep && err != nil {
				t.Errorf("keepData:true volume removed: %v", err)
			}
			if !keep && !os.IsNotExist(err) {
				t.Errorf("keepData:false volume still present: %v", err)
			}
			portFree(t, first.ProxyPort)
		})
	}
}

// A re-reconcile with a changed declaration must reach Stop: the row keeps the
// latest spec, not the one from the first pass.
func TestServiceStopUsesLatestSpec(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	piece := pieceFromManifest(t, "apps", "", func(m *PluginManifest) { m.Services["oc"].KeepData = false })
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile(keepData:false): %v", err)
	}
	if err := mgr.Stop(context.Background(), "apps"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	downs := downCommands(fake)
	if last := downs[len(downs)-1]; !strings.HasSuffix(last, "down -v") {
		t.Errorf("last down = %q, want the -v of the current declaration", last)
	}
	if _, err := os.Stat(filepath.Join(dataDirOf("apps"), "oc-data")); !os.IsNotExist(err) {
		t.Errorf("the volume of the current declaration survived: %v", err)
	}
}

func TestServiceStopRefusesOutOfTreeVolume(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	piece := pieceFromManifest(t, "apps", "", func(m *PluginManifest) { m.Services["oc"].KeepData = false })
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	// A tampered state.json may point the volume anywhere; the marker inside
	// proves RemoveAll never ran.
	outside := t.TempDir()
	marker := filepath.Join(outside, "keep")
	if err := os.WriteFile(marker, []byte("data"), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	// Only state.json knows the volume once pieces are gone.
	mgr.mu.Lock()
	mgr.managed["apps"].pieces = nil
	mgr.mu.Unlock()
	writeServiceStateFile(t, "apps", "oc", fmt.Sprintf(`{"hostPort":34567,"keepData":false,"volumeFrom":%q}`, outside))
	buf := captureSlog(t)
	if err := mgr.Stop(context.Background(), "apps"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the out-of-tree volume was touched: %v", err)
	}
	// The read drops a foreign volumeFrom before teardown; the drop warning is
	// the visible half (removeVolume's own refusal only sees in-root paths).
	if !strings.Contains(buf.String(), "outside the plugin data dir") {
		t.Errorf("log missing the foreign-volumeFrom drop; got:\n%s", buf.String())
	}
}

func TestServiceStopRefusesSymlinkedVolume(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	out := t.TempDir()
	piece := pieceFromManifest(t, "apps", "", func(m *PluginManifest) { m.Services["oc"].KeepData = false })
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

func TestServiceVolumeSymlinkGuards(t *testing.T) {
	t.Run("final symlink", func(t *testing.T) {
		fake := newFakeRunner()
		mgr, _, _ := newManager(t, fake)
		dataDir := dataDirOf("apps")
		if err := os.MkdirAll(filepath.Join(dataDir, "elsewhere"), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dataDir, "oc-data")), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Symlink(filepath.Join(dataDir, "elsewhere"), filepath.Join(dataDir, "oc-data")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil))
		if err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("Reconcile = %v, want the symbolic link error", err)
		}
		if fake.has("docker compose -p") {
			t.Errorf("calls = %v, want no compose command", fake.snapshot())
		}
		if st, _ := mgr.State("apps", "oc"); st.State != stateCrashed {
			t.Errorf("State = %+v, want crashed", st)
		}
	})

	t.Run("intermediate symlink", func(t *testing.T) {
		fake := newFakeRunner()
		mgr, _, _ := newManager(t, fake)
		dataDir := dataDirOf("apps")
		out := t.TempDir()
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Symlink(filepath.Join(out, "out"), filepath.Join(dataDir, "link")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		piece := pieceFromManifest(t, "apps", "", func(m *PluginManifest) { m.Services["oc"].Volume.From = "${GBOT_PLUGIN_DATA}/link/x" })
		err := mgr.Reconcile(context.Background(), piece)
		if err == nil || !strings.Contains(err.Error(), "must be inside") {
			t.Fatalf("Reconcile = %v, want the containment error", err)
		}
		if len(fake.snapshot()) != 0 {
			t.Errorf("calls = %v, want none: the check runs before any docker command", fake.snapshot())
		}
		if _, err := os.Stat(filepath.Join(out, "out", "x")); !os.IsNotExist(err) {
			t.Errorf("MkdirAll ran before the containment check: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// queueing
// ---------------------------------------------------------------------------

func blockInfo(fake *fakeRunner) (entered chan struct{}, release chan struct{}) {
	entered, release = make(chan struct{}, 1), make(chan struct{})
	fake.handle("docker info", func(ctx context.Context) (string, string, error) {
		entered <- struct{}{}
		<-release
		return "28.0.4\n", "", nil
	})
	return entered, release
}

// passGate takes every token the managed rounds after the first leave at
// blockInfo's gate (its buffer holds one), so a third round is not blocked
// on the second's token. The returned func stops the drainer.
func passGate(entered <-chan struct{}) func() {
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-entered:
			case <-done:
				return
			}
		}
	}()
	return func() { close(done) }
}

func TestServiceQueue_SyncRefusedWhileDraining(t *testing.T) {
	fake := newFakeRunner()
	mgr, rec, _ := newManager(t, fake)
	entered, release := blockInfo(fake)
	A := pieceFromManifest(t, "apps", "", nil)
	mgr.ReconcileAllAsync([]*PluginPieces{A})
	<-entered
	defer passGate(entered)()
	n := len(fake.snapshot())
	for name, call := range map[string]func() error{
		"Reconcile":    func() error { return mgr.Reconcile(context.Background(), A) },
		"ReconcileAll": func() error { return mgr.ReconcileAll(context.Background(), []*PluginPieces{A}) },
		"Stop":         func() error { return mgr.Stop(context.Background(), "apps") },
	} {
		if err := call(); !errors.Is(err, ErrReconcileInFlight) {
			t.Errorf("%s while draining = %v, want ErrReconcileInFlight", name, err)
		}
	}
	if len(fake.snapshot()) != n {
		t.Errorf("refused sync calls issued commands: %v", fake.snapshot()[n:])
	}
	done := make(chan struct{})
	go func() { mgr.ReconcileAllAsync([]*PluginPieces{A}); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("ReconcileAllAsync blocked on the drain")
	}
	close(release)
	waitFor(t, "the queued round", func() bool { return len(rec.states()) == 4 })
	calls := fake.snapshot()
	if last := calls[len(calls)-1]; !strings.HasSuffix(last, "ps --all --format json") {
		t.Errorf("last call = %q, want the queued job's ps after A's reconcile", last)
	}
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady, stateStarting, stateReady}) {
		t.Errorf("frames = %v, want two managed rounds", got)
	}
	// The drain releases `running` once its queue is empty: the sync entry is
	// refused no longer (the probe's round passes the gate through passGate).
	waitFor(t, "drain to finish", func() bool { return !errors.Is(mgr.Reconcile(context.Background(), A), ErrReconcileInFlight) })
}

func TestServiceQueue_AllJobRunsInsideDrain(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	entered, release := blockInfo(fake)
	fake.reply("ps -a --filter label=gbot.plugin", "id1\tapps\toc\tgbot-plugin-test-apps\n", nil)
	A := pieceFromManifest(t, "apps", "", nil)
	mgr.ReconcileAllAsync([]*PluginPieces{A})
	<-entered
	if fake.count("label=gbot.plugin") != 1 {
		t.Fatalf("scans while parked = %d, want the running job's alone (calls = %v)", fake.count("label=gbot.plugin"), fake.snapshot())
	}
	mgr.ReconcileAllAsync([]*PluginPieces{A})
	if fake.count("label=gbot.plugin") != 1 {
		t.Fatalf("scan ran outside the drain: %v", fake.snapshot())
	}
	close(release)
	waitFor(t, "second round", func() bool { return fake.count("ps --all --format json") == 2 })
	waitFor(t, "drain to finish", func() bool { st, _ := mgr.State("apps", "oc"); return st.State == stateReady })
	calls := fake.snapshot()
	scan := -1
	for i, c := range calls {
		if strings.Contains(c, "label=gbot.plugin") {
			scan = i
		}
	}
	if scan != 6 {
		t.Fatalf("scan at index %d, want right after A's first round (calls = %v)", scan, calls)
	}
	if len(calls) != 12 || !strings.HasPrefix(calls[7], "docker info") || !strings.Contains(calls[11], "ps --all") {
		t.Errorf("calls = %v, want A's reconcile, scan, A's reconcile again", calls)
	}
}

func TestServiceQueue_AdjacentAllJobsMerge(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	entered, release := blockInfo(fake)
	A := pieceFromManifest(t, "apps", "", nil)
	mgr.ReconcileAllAsync([]*PluginPieces{A})
	<-entered
	mgr.ReconcileAllAsync([]*PluginPieces{A})
	mgr.ReconcileAllAsync(nil)
	close(release)
	// The nil piece takes the sync slot only once the drain is idle, so the
	// counts below are final. The probe adds no command of its own:
	// reconcileOne(nil) returns before the first docker call. The nil
	// snapshot is the one that survives: only the blocker's managed round
	// runs, while every all-job still scans.
	waitFor(t, "drain idle", func() bool { return mgr.Reconcile(context.Background(), nil) == nil })
	if n := fake.count("docker info"); n != 1 {
		t.Errorf("managed rounds = %d, want 1: the nil all-job must replace the [A] one waiting in the slot (calls = %v)", n, fake.snapshot())
	}
	if n := fake.count("label=gbot.plugin"); n != 2 {
		t.Errorf("scans = %d, want one per all-job, 2 in all (calls = %v)", n, fake.snapshot())
	}
}

func TestServiceQueue_StateAndPiecesNeverBlock(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	entered, release := blockInfo(fake)
	mgr.ReconcileAllAsync([]*PluginPieces{pieceFromManifest(t, "apps", "", nil)})
	<-entered
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock() // also runs on a t.Fatalf path, so the drain is never left parked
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
			t.Errorf("State = %+v, want the starting placeholder", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("State() blocked behind the docker call")
	}
	select {
	case ok := <-piecesOK:
		if !ok {
			t.Errorf("Pieces ok = false, want the tracked piece")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Pieces() blocked behind the docker call")
	}
	unblock()
	// Close() only cancels and the fake ignores ctx, so cleanup's TempDir
	// removal would race the drain's writes; ready is its last step.
	waitFor(t, "drain to finish", func() bool { st, _ := mgr.State("apps", "oc"); return st.State == stateReady })
}

func TestServiceClose_CancelsDrain(t *testing.T) {
	fake := newFakeRunner()
	mgr, rec, _ := newManager(t, fake)
	entered := make(chan struct{})
	observed := make(chan error, 1)
	fake.handle("docker info", func(ctx context.Context) (string, string, error) {
		close(entered)
		<-ctx.Done()
		observed <- ctx.Err()
		return "", "", ctx.Err()
	})
	mgr.ReconcileAllAsync([]*PluginPieces{pieceFromManifest(t, "apps", "", nil)})
	<-entered
	// A job waiting behind the running one is dropped with it: Close empties
	// the slot, so the drain finds nothing to take once the cancelled
	// command returns.
	mgr.ReconcileAllAsync(nil)
	buf := captureSlog(t)
	mgr.Close()
	select {
	case err := <-observed:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("in-flight command saw ctx error %v, want Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Close did not cancel the in-flight docker command")
	}
	if len(rec.states()) != 0 {
		t.Errorf("frames = %v, want none after Close", rec.states())
	}
	if strings.Contains(buf.String(), "console proxy serve") {
		t.Errorf("Close must not warn about the proxy; got:\n%s", buf.String())
	}
	n := len(fake.snapshot())
	mgr.ReconcileAllAsync(nil)
	if err := mgr.Reconcile(context.Background(), nil); !errors.Is(err, ErrReconcileInFlight) {
		t.Errorf("Reconcile after Close = %v, want ErrReconcileInFlight", err)
	}
	if err := mgr.Stop(context.Background(), "apps"); !errors.Is(err, ErrReconcileInFlight) {
		t.Errorf("Stop after Close = %v, want ErrReconcileInFlight", err)
	}
	time.Sleep(50 * time.Millisecond) // REAL-TIME: a dropped job would issue a docker call
	if len(fake.snapshot()) != n {
		t.Errorf("calls after Close = %v, want none", fake.snapshot()[n:])
	}
	// Counted over the whole run: the waiting job's scan could land before
	// n was taken, and must not have.
	if got := fake.count("label=gbot.plugin"); got != 1 {
		t.Errorf("scans = %d, want the running job's alone (calls = %v)", got, fake.snapshot())
	}
	// The job offered after Close was refused, not parked for a later pump.
	mgr.mu.Lock()
	pending := mgr.pending
	mgr.mu.Unlock()
	if pending != nil {
		t.Errorf("a job offered after Close sits in the slot: %+v", pending)
	}
	mgr.Close() // idempotent
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// Empty roots are not a fallback left for the resolvers: the constructor
// resolves them from HOME right there, so a HOME change afterwards moves
// nothing a Manager built earlier will write.
func TestNewServiceManagerDefaults(t *testing.T) {
	homeA := t.TempDir()
	t.Setenv("HOME", homeA)
	mgr := NewServiceManager(newFakeRunner(), ManagerOpts{})
	defer mgr.Close()
	if mgr.opts.ProjectPrefix != defaultProjectPrefix {
		t.Errorf("ProjectPrefix = %q, want %q", mgr.opts.ProjectPrefix, defaultProjectPrefix)
	}
	if mgr.opts.UID != os.Getuid() || mgr.opts.GID != os.Getgid() {
		t.Errorf("UID/GID = %d/%d, want the daemon's %d/%d", mgr.opts.UID, mgr.opts.GID, os.Getuid(), os.Getgid())
	}
	t.Setenv("HOME", t.TempDir())
	if got, want := mgr.dataDir("apps"), filepath.Join(homeA, ".gbot", "plugins", "data", "apps"); got != want {
		t.Errorf("dataDir = %q, want the construction-time HOME %q", got, want)
	}
	if got, want := mgr.cacheDir(), filepath.Join(homeA, ".gbot", "cache"); got != want {
		t.Errorf("cacheDir = %q, want the construction-time HOME %q", got, want)
	}
}

func TestCmdFailure(t *testing.T) {
	long := strings.Repeat("x", stderrTailBytes+100) + " boom"
	err := cmdFailure(long, errors.New("exit status 1"))
	if !strings.HasSuffix(err.Error(), " boom") || strings.Contains(err.Error(), strings.Repeat("x", stderrTailBytes+1)) {
		t.Errorf("cmdFailure = %.60q..., want the last %d bytes of stderr", err.Error(), stderrTailBytes)
	}
	if err := cmdFailure("", errors.New("exit status 7")); err.Error() != "exit status 7" {
		t.Errorf("cmdFailure with empty stderr = %q, want the error text", err.Error())
	}
}

func TestResolveServiceEnv_Unresolvable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	spec := validServiceManifest().Services["oc"]
	if _, err := resolveServiceEnv(PluginDataDir("apps"), "oc", spec, 41001); err == nil || !strings.Contains(err.Error(), "is not readable") {
		t.Errorf("resolveServiceEnv without secrets = %v, want the missing secret named", err)
	}
	if err := os.MkdirAll(filepath.Join(PluginDataDir("apps"), "secrets"), 0o700); err != nil {
		t.Fatalf("mkdir secrets: %v", err)
	}
	if err := ensureSecrets(PluginDataDir("apps"), []string{"adminToken", "runtimeToken"}); err != nil {
		t.Fatalf("ensureSecrets: %v", err)
	}
	if _, err := resolveServiceEnv(PluginDataDir("apps"), "oc", spec, 0); err == nil || !strings.Contains(err.Error(), "needs a console proxy") {
		t.Errorf("resolveServiceEnv without a proxy = %v, want the proxy error", err)
	}
	env, err := resolveServiceEnv(PluginDataDir("apps"), "oc", spec, 41001)
	if err != nil {
		t.Fatalf("resolveServiceEnv: %v", err)
	}
	if env["OOMOL_CONNECT_ORIGIN"] != "http://127.0.0.1:41001" {
		t.Errorf("ORIGIN = %q, want the proxy origin", env["OOMOL_CONNECT_ORIGIN"])
	}
	// proxyPort is the bare number, the other service placeholder an env may carry.
	spec.Env["OOMOL_CONNECT_PROXY_PORT"] = "${service.oc.proxyPort}"
	if env, err = resolveServiceEnv(PluginDataDir("apps"), "oc", spec, 41001); err != nil {
		t.Fatalf("resolveServiceEnv(proxyPort): %v", err)
	}
	if env["OOMOL_CONNECT_PROXY_PORT"] != "41001" {
		t.Errorf("PROXY_PORT = %q, want 41001", env["OOMOL_CONNECT_PROXY_PORT"])
	}
}

// Close is the daemon's exit path: the console port must be released even for
// a service that is up and serving.
func TestServiceCloseReleasesProxyPort(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	ready := requireReady(t, mgr)
	mgr.Close()
	portFree(t, ready.ProxyPort)
}

// A job that fails is logged and the whole still returns nil.
func TestServiceQueue_JobFailureIsLogged(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	writeSecret(t, "apps", "adminToken", "a'b")
	buf := captureSlog(t)
	if err := mgr.ReconcileAll(context.Background(), []*PluginPieces{pieceFromManifest(t, "apps", "", nil)}); err != nil {
		t.Fatalf("ReconcileAll = %v, want the job failure logged instead", err)
	}
	if !strings.Contains(buf.String(), "service reconcile failed") || !strings.Contains(buf.String(), "must be a single line without quotes") {
		t.Errorf("log = %s, want the failed job named with its cause", buf.String())
	}
}

// ---------------------------------------------------------------------------
// queries
// ---------------------------------------------------------------------------

func TestServiceQueries(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	if _, ok := mgr.State("apps", "oc"); ok {
		t.Errorf("State(untracked) ok = true")
	}
	if mgr.McpServers("apps") != nil {
		t.Errorf("McpServers(untracked) = %v, want nil", mgr.McpServers("apps"))
	}
	piece := pieceFromManifest(t, "apps", "", nil)
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got, ok := mgr.Pieces("apps")
	if !ok || got != piece {
		t.Errorf("Pieces = %p, %v; want the reconciled piece %p", got, ok, piece)
	}
	servers := mgr.McpServers("apps")
	if srv := httpServerOf(t, servers, "plugin:apps:oc"); srv.URL != "http://127.0.0.1:34567/mcp" {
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
