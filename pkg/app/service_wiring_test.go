package app

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/config"
	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/plugins"
	"github.com/liuy/gbot/pkg/reload"
	"github.com/liuy/gbot/pkg/transport"
)

// servicesManifest is the apps plugin.json: the managed URL and Bearer only
// resolve once the secrets and state.json exist.
const servicesManifest = `{
  "name":"apps","version":"0.2.0","protocol":"./protocol.js",
  "services":{
    "oc":{
      "image":"ghcr.io/oomol-lab/open-connector:v1.11.0",
      "volume":{"from":"${GBOT_PLUGIN_DATA}/oc-data","to":"/app/data"},
      "env":{
        "OOMOL_CONNECT_ADMIN_TOKEN":"${secret:adminToken}",
        "OOMOL_CONNECT_RUNTIME_TOKEN":"${secret:runtimeToken}",
        "OOMOL_CONNECT_ORIGIN":"${service.oc.proxyOrigin}"
      },
      "ports":[{"container":3000,"hostIp":"127.0.0.1"}],
      "console":{"port":3000,"token":"adminToken"},
      "keepData":true
    }
  },
  "mcpServers":{
    "oc":{"type":"http","mode":"code","url":"http://127.0.0.1:${service.oc.hostPort}/mcp","headers":{"Authorization":"Bearer ${secret:runtimeToken}"}}
  }
}`

// composePSReady copies the frozen `compose ps` row from pkg/plugins (host
// port 34567).
const composePSReady = `{"Command":"\"docker-entrypoint.sh node scripts/start.js\"","CreatedAt":"2026-11-28 10:00:00 +0800 CST","ExitCode":0,"Health":"healthy","ID":"3f2a9c1b7d4e","Image":"ghcr.io/oomol-lab/open-connector:v1.11.0","Labels":"com.docker.compose.project=gbot-plugin-test-apps,com.docker.compose.service=oc,gbot.plugin=apps,gbot.service=oc","LocalVolumes":"0","Mounts":"/tmp/h/.gbot/plugins/data/apps/oc-data","Name":"gbot-plugin-test-apps-oc","Names":"gbot-plugin-test-apps-oc","Networks":"gbot-plugin-test-apps_default","Ports":"127.0.0.1:34567->3000/tcp","Project":"gbot-plugin-test-apps","Publishers":[{"URL":"127.0.0.1","TargetPort":3000,"PublishedPort":34567,"Protocol":"tcp"}],"RunningFor":"2 minutes ago","Service":"oc","Size":"0B","State":"running","Status":"Up 2 minutes (healthy)"}`

// dockerFake answers by the longest matching substring of the command and
// records every command; an unmatched command is an error so a missing
// handler cannot pass by accident.
type dockerFake struct {
	mu       sync.Mutex
	handlers map[string]func(context.Context) (string, string, error)
	calls    []string
}

func newDockerFake() *dockerFake {
	f := &dockerFake{handlers: map[string]func(context.Context) (string, string, error){}}
	f.reply("docker info", "28.0.4\n", nil)
	f.reply("compose version", "2.34.0\n", nil)
	f.reply("image inspect", "", errors.New("No such image"))
	f.reply(" pull", "", nil)
	f.reply(" up ", "", nil)
	f.reply("ps --all --format json", composePSReady+"\n", nil)
	f.reply(" down", "", nil)
	f.reply("ps -a --filter label=gbot.plugin", "", nil)
	return f
}

func (f *dockerFake) reply(key, stdout string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[key] = func(context.Context) (string, string, error) { return stdout, "", err }
}

func (f *dockerFake) Run(_ context.Context, name string, args ...string) (string, string, error) {
	sig := name + " " + strings.Join(args, " ")
	f.mu.Lock()
	f.calls = append(f.calls, sig)
	keys := slices.Collect(maps.Keys(f.handlers))
	// Longest key first so the scan line beats a shorter "ps" key.
	slices.SortFunc(keys, func(a, b string) int { return len(b) - len(a) })
	var fn func(context.Context) (string, string, error)
	for _, k := range keys {
		if strings.Contains(sig, k) {
			fn = f.handlers[k]
			break
		}
	}
	f.mu.Unlock()
	if fn == nil {
		return "", "", errors.New("fake docker: unexpected command " + sig)
	}
	return fn(context.Background())
}

func (f *dockerFake) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *dockerFake) count(sub string) int {
	n := 0
	for _, c := range f.snapshot() {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

// servicesProtocolBody echoes every daemon frame back to the client and
// answers __probe with host.serviceState.
const servicesProtocolBody = `
var ch = host.channel('apps')
ch.onMessage(function(m) {
  var q = JSON.parse(m)
  if (q.type === '__probe') ch.send(JSON.stringify(host.serviceState('oc')))
  else ch.send(m)
})
`

type servicesEnv struct {
	home   string
	root   string
	wd     string
	hub    *transport.Hub
	runner *plugins.ProtocolRunner
	sink   *wiringSink
	id     uint8
	fake   *dockerFake
	holder *reload.EnvHolder
	mgr    *plugins.Manager
}

func newServicesEnv(t *testing.T, env *reload.Env) *servicesEnv {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".gbot", "plugins", "apps")
	writeServicesFiles(t, root, map[string]string{"plugin.json": servicesManifest, "protocol.js": servicesProtocolBody})
	hub := transport.New()
	runner, err := plugins.LoadProtocol(plugins.ProtocolModule{Plugin: "apps", RootPath: root, Path: filepath.Join(root, "protocol.js")}, hub)
	if err != nil {
		hub.Close()
		t.Fatal(err)
	}
	sink := &wiringSink{}
	id, err := hub.OpenChannel(sink, "apps")
	if err != nil {
		runner.Close()
		hub.Close()
		t.Fatal(err)
	}
	e := &servicesEnv{home: home, root: root, wd: t.TempDir(), hub: hub, runner: runner, sink: sink, id: id,
		fake: newDockerFake(), holder: reload.NewEnvHolder(env)}
	t.Cleanup(func() {
		if e.mgr != nil {
			e.mgr.Close()
		}
		runner.Close()
		hub.Close()
	})
	// The roots pin the Manager's writes to this env's HOME: the drain
	// goroutine can run after the test restored HOME, and the Manager never
	// re-reads HOME. Passing the strings keeps that contract explicit rather
	// than leaning on the constructor's own HOME lookup.
	opts := plugins.ManagerOpts{
		DataDir:  filepath.Join(home, ".gbot", "plugins", "data"),
		CacheDir: filepath.Join(home, ".gbot", "cache"),
	}
	e.mgr = wireServices(e.fake, e.holder, []*plugins.ProtocolRunner{runner}, e.wd, opts)
	return e
}

func writeServicesFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func (e *servicesEnv) pieces(t *testing.T) *plugins.PluginPieces {
	t.Helper()
	pieces, err := plugins.LoadPluginPiecesTolerant("", e.holder.Load().Cfg)
	if err != nil {
		t.Fatalf("LoadPluginPiecesTolerant: %v", err)
	}
	if len(pieces) != 1 || pieces[0].Name != "apps" {
		t.Fatalf("pieces = %+v, want only apps", pieces)
	}
	return pieces[0]
}

func (e *servicesEnv) reconcile(t *testing.T) {
	t.Helper()
	if err := e.mgr.Reconcile(context.Background(), e.pieces(t)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
}

// serviceFrames waits until the sink holds exactly n frames and returns them
// parsed; more or fewer is a failure (a leaked frame is as wrong as a missing
// one).
func (e *servicesEnv) serviceFrames(t *testing.T, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second) // REAL-TIME: goja loop delivery is cross-goroutine
	var frames [][]byte
	for time.Now().Before(deadline) { // REAL-TIME: polling deadline
		if frames = e.sink.snapshot(); len(frames) >= n {
			break
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
	if len(frames) != n {
		t.Fatalf("frames = %s, want exactly %d", describeFrames(frames), n)
	}
	out := make([]map[string]any, n)
	for i, f := range frames {
		if f[0] != e.id {
			t.Fatalf("frame %s must carry channel id %d", describeFrames([][]byte{f}), e.id)
		}
		var m map[string]any
		if err := json.Unmarshal(f[1:], &m); err != nil {
			t.Fatalf("frame %q is not a JSON object: %v", f[1:], err)
		}
		out[i] = m
	}
	return out
}

func describeFrames(frames [][]byte) string {
	parts := make([]string, len(frames))
	for i, f := range frames {
		parts[i] = string(f)
	}
	return "[" + strings.Join(parts, " ") + "]"
}

func serviceOf(t *testing.T, frame map[string]any) map[string]any {
	t.Helper()
	svc, ok := frame["service"].(map[string]any)
	if !ok || frame["type"] != "service" {
		t.Fatalf("frame = %v, want a service frame", frame)
	}
	return svc
}

func requireServerURL(t *testing.T, reg *mcp.Registry, want string) *mcp.HTTPConfig {
	t.Helper()
	sc, ok := reg.GetConfigs()["plugin:apps:oc"]
	if !ok {
		t.Fatalf("registry has no plugin:apps:oc; servers = %v", reg.GetConfigs())
	}
	http, ok := sc.Config.(*mcp.HTTPConfig)
	if !ok {
		t.Fatalf("config type = %T, want *mcp.HTTPConfig", sc.Config)
	}
	if http.URL != want {
		t.Errorf("URL = %q, want %q", http.URL, want)
	}
	return http
}

func requireToolsFlag(t *testing.T, frame map[string]any, want bool) {
	t.Helper()
	if got, has := frame["toolsNewEnginesOnly"]; has != want || (has && got != true) {
		t.Errorf("frame toolsNewEnginesOnly = %v (present %v), want present %v", got, has, want)
	}
}

func newRegistry(t *testing.T) *mcp.Registry {
	t.Helper()
	return mcp.NewRegistry(mcp.NewClientManager(mcp.TransportFactory{}, true, t.TempDir()), mcp.ChangeCallbacks{})
}

// Cold start (no registry at startup): the Manager's ready triggers the late
// registration and every ready frame says only new engines will see the tools.
// Pulling/starting frames carry neither the flag nor env.
func TestWireServices_ColdStartInstallsRegistryLate(t *testing.T) {
	logs := captureAppLogs(t)
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}})
	// A project server the schema rejects is dropped with one warning (the
	// startup rule) and never reaches the fresh registry.
	writeServicesFiles(t, e.wd, map[string]string{".mcp.json": `{"mcpServers":{"nocmd":{"type":"stdio"}}}`})
	e.reconcile(t)
	frames := e.serviceFrames(t, 3)
	if n := len(logs.find("mcp: skipping invalid server config")); n != 1 {
		t.Errorf("invalid project server warnings = %d, want exactly 1", n)
	}
	for i, state := range []string{"pulling", "starting"} {
		svc := serviceOf(t, frames[i])
		if svc["state"] != state {
			t.Errorf("frame %d state = %v, want %s", i, svc["state"], state)
		}
		if len(frames[i]) != 2 || len(svc) != 2 {
			t.Errorf("frame %d = %v, want only type/service with id and state", i, frames[i])
		}
		requireToolsFlag(t, frames[i], false)
	}
	svc := serviceOf(t, frames[2])
	proxyPort, ok := svc["proxyPort"].(float64)
	if svc["state"] != "ready" || !ok || proxyPort <= 0 {
		t.Fatalf("ready service = %v, want ready with a live proxy port", svc)
	}
	want := map[string]any{"type": "service", "toolsNewEnginesOnly": true, "service": map[string]any{
		"id": "oc", "state": "ready", "hostPort": float64(34567), "proxyPort": proxyPort}}
	if !reflect.DeepEqual(frames[2], want) {
		t.Errorf("ready frame = %v, want %v", frames[2], want)
	}
	if st, _ := e.mgr.State("apps", "oc"); st.ProxyPort != int(proxyPort) {
		t.Errorf("State proxy port = %d, want the frame's %d", st.ProxyPort, int(proxyPort))
	}
	for _, f := range e.sink.snapshot() {
		if strings.Contains(string(f), "OOMOL_CONNECT") {
			t.Errorf("frame %s leaks the resolved env", describeFrames([][]byte{f}))
		}
	}
	reg := e.holder.Load().McpReg
	if reg == nil {
		t.Fatal("holder has no registry after a cold-start ready")
	}
	srv := requireServerURL(t, reg, "http://127.0.0.1:34567/mcp")
	if _, has := reg.GetConfigs()["nocmd"]; has {
		t.Error("an invalid project server reached the registry")
	}
	adminToken, runtimeToken := readSecrets(t, e.home)
	if want := "Bearer " + runtimeToken; srv.Headers["Authorization"] != want {
		t.Errorf("Authorization = %q, want the generated runtime token", srv.Headers["Authorization"])
	}
	// The installed registry is live: nothing listens on 34567, so the connect
	// lands as a failed connection the registry adopted rather than refused.
	if conn, ok := reg.GetConnection("plugin:apps:oc"); !ok || conn.ConnType() != "failed" {
		t.Errorf("connection = %v, %v; want an adopted failed connection", conn, ok)
	}

	// host.serviceState serves the Manager's row under the JSON tag names,
	// env included (the module strips it before the card).
	e.hub.ChannelSend(e.id, []byte(`{"type":"__probe"}`))
	probe := e.serviceFrames(t, 4)[3]
	wantProbe := map[string]any{"id": "oc", "state": "ready", "hostPort": float64(34567), "proxyPort": proxyPort, "env": map[string]any{
		"OOMOL_CONNECT_ADMIN_TOKEN": adminToken, "OOMOL_CONNECT_RUNTIME_TOKEN": runtimeToken,
		"OOMOL_CONNECT_ORIGIN": "http://127.0.0.1:" + strconv.Itoa(int(proxyPort)),
	}}
	if !reflect.DeepEqual(probe, wantProbe) {
		t.Errorf("host.serviceState = %v, want %v", probe, wantProbe)
	}
}

func readSecrets(t *testing.T, home string) (adminToken, runtimeToken string) {
	t.Helper()
	dir := filepath.Join(home, ".gbot", "plugins", "data", "apps", "secrets")
	for name, into := range map[string]*string{"adminToken": &adminToken, "runtimeToken": &runtimeToken} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		*into = strings.TrimSpace(string(data))
	}
	return adminToken, runtimeToken
}

// Hot path: the registry the engines already hold is reconciled in place
// (same pointer) and no frame mentions toolsNewEnginesOnly; a port change
// re-registers the same server name with the new URL.
func TestWireServices_ExistingRegistryReconciledInPlace(t *testing.T) {
	reg := newRegistry(t)
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}, McpReg: reg})
	e.reconcile(t)
	frames := e.serviceFrames(t, 3)
	if svc := serviceOf(t, frames[2]); svc["state"] != "ready" {
		t.Fatalf("third frame = %v, want ready", frames[2])
	}
	requireToolsFlag(t, frames[2], false)
	if e.holder.Load().McpReg != reg {
		t.Error("holder must keep the registry the engines were built with")
	}
	requireServerURL(t, reg, "http://127.0.0.1:34567/mcp")

	e.fake.reply("ps --all --format json", strings.Replace(composePSReady, `"PublishedPort":34567`, `"PublishedPort":40001`, 1)+"\n", nil)
	e.reconcile(t)
	frames = e.serviceFrames(t, 6)
	if svc := serviceOf(t, frames[5]); svc["state"] != "ready" || svc["hostPort"] != float64(40001) {
		t.Errorf("sixth frame service = %v, want ready on 40001", svc)
	}
	requireServerURL(t, reg, "http://127.0.0.1:40001/mcp")
	if e.holder.Load().McpReg != reg {
		t.Error("a second ready must not replace the registry")
	}
}

// Only ready/stopped touch MCP: a no-docker terminal state leaves the holder
// alone and reports one frame.
func TestWireServices_NonReadyStateLeavesRegistryAlone(t *testing.T) {
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}})
	e.fake.reply("docker info", "", errors.New("Cannot connect to the Docker daemon"))
	e.reconcile(t)
	frames := e.serviceFrames(t, 1)
	if svc := serviceOf(t, frames[0]); svc["state"] != "no-docker" || svc["error"] != "Cannot connect to the Docker daemon" {
		t.Errorf("frame service = %v, want no-docker with the docker error", svc)
	}
	requireToolsFlag(t, frames[0], false)
	if e.holder.Load().McpReg != nil {
		t.Error("a non-ready state must not build a registry")
	}
}

// A registry whose reload lock is held (reload or file watcher mid-reconcile)
// is retried a bounded number of times and then left for the next transition.
func TestWireServices_BusyRegistryDefersThenRegisters(t *testing.T) {
	logs := captureAppLogs(t)
	prev := mcpSyncRetryDelay
	mcpSyncRetryDelay = 20 * time.Millisecond
	t.Cleanup(func() { mcpSyncRetryDelay = prev })
	reg := newRegistry(t)
	unlock := reg.LockReloadForTest()
	defer unlock()
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}, McpReg: reg})
	started := time.Now() // REAL-TIME: the retry spacing is a lower bound on wall clock
	e.reconcile(t)
	frames := e.serviceFrames(t, 3)
	if svc := serviceOf(t, frames[2]); svc["state"] != "ready" {
		t.Fatalf("third frame = %v, want ready", frames[2])
	}
	if _, has := reg.GetConfigs()["plugin:apps:oc"]; has {
		t.Error("a busy registry must not have received the server")
	}
	if n := len(logs.find("plugins: mcp reconcile busy, MCP registration deferred to next reconcile")); n != 1 {
		t.Errorf("busy warnings = %d, want exactly 1", n)
	}
	if n := len(logs.find("mcp: manual reconcile skipped, another reload in progress")); n != 5 {
		t.Errorf("busy attempts = %d, want exactly 5 before giving up", n)
	}
	// Four gaps between five attempts: the retry does not spin on the lock.
	if elapsed := time.Since(started); elapsed < 4*mcpSyncRetryDelay { // REAL-TIME
		t.Errorf("busy sync took %v, want at least %v", elapsed, 4*mcpSyncRetryDelay)
	}

	unlock()
	e.fake.reply("ps --all --format json", strings.Replace(composePSReady, `"PublishedPort":34567`, `"PublishedPort":40001`, 1)+"\n", nil)
	e.reconcile(t)
	e.serviceFrames(t, 6)
	requireServerURL(t, reg, "http://127.0.0.1:40001/mcp")
}

// A reload landing while the late sync runs keeps its own env fields: the
// install swaps against what the holder holds at install time, not the
// snapshot taken before the reconcile.
func TestWireServices_LateInstallKeepsConcurrentEnv(t *testing.T) {
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}})
	freshCfg := &config.Config{}
	prev := mcpSyncBeforeInstall
	mcpSyncBeforeInstall = func() {
		cur := e.holder.Load()
		next := *cur
		next.Cfg = freshCfg
		e.holder.Store(&next)
	}
	t.Cleanup(func() { mcpSyncBeforeInstall = prev })
	e.reconcile(t)
	frames := e.serviceFrames(t, 3)
	if e.holder.Load().Cfg != freshCfg {
		t.Error("late install overwrote the env a reload landed meanwhile")
	}
	if e.holder.Load().McpReg == nil {
		t.Error("late install left the holder without a registry")
	}
	requireToolsFlag(t, frames[2], true)
}

// When the reload also installed a registry, the holder's wins: our fresh one
// is closed and the servers replay onto the adopted one.
func TestWireServices_LateInstallAdoptsConcurrentRegistry(t *testing.T) {
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}})
	other := newRegistry(t)
	prev := mcpSyncBeforeInstall
	mcpSyncBeforeInstall = func() { e.holder.Store(&reload.Env{Cfg: &config.Config{}, McpReg: other}) }
	t.Cleanup(func() { mcpSyncBeforeInstall = prev })
	e.reconcile(t)
	frames := e.serviceFrames(t, 3)
	if e.holder.Load().McpReg != other {
		t.Error("holder must keep the registry a reload installed, not ours")
	}
	requireServerURL(t, other, "http://127.0.0.1:34567/mcp")
	requireToolsFlag(t, frames[2], true)
}

// The late sync must survive plugin discovery failing since the Manager read
// its pieces (cold start, so the fresh registry runs the startup discovery):
// the failure is logged once, the plugin's own servers — resolved inside the
// Manager — still register, and the registry is installed.
func TestWireServices_LateSyncSurvivesBrokenDiscovery(t *testing.T) {
	logs := captureAppLogs(t)
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}})
	prev := syncPieces
	syncPieces = func(string, *config.Config) ([]*plugins.PluginPieces, error) {
		return nil, errors.New("plugins: discover: read dir: not a directory")
	}
	t.Cleanup(func() { syncPieces = prev })

	e.reconcile(t)
	frames := e.serviceFrames(t, 3)
	if svc := serviceOf(t, frames[2]); svc["state"] != "ready" {
		t.Fatalf("third frame = %v, want ready", frames[2])
	}
	if n := len(logs.find("plugins: plugin mcp servers skipped")); n != 1 {
		t.Errorf("discovery warnings = %d, want exactly 1", n)
	}
	reg := e.holder.Load().McpReg
	if reg == nil {
		t.Fatal("late sync left the holder without a registry")
	}
	requireServerURL(t, reg, "http://127.0.0.1:34567/mcp")
}

// A discovery failure must neither sweep (an empty piece list would make every
// managed container look orphaned) nor enqueue anything.
func TestReconcileAllFromDisk_DiscoverFailureSweepsNothing(t *testing.T) {
	logs := captureAppLogs(t)
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}})
	reconcileAllFromDisk(e.mgr, e.holder)
	waitForState(t, e.mgr, "ready")
	if n := e.fake.count("ps -a --filter label=gbot.plugin"); n != 1 {
		t.Fatalf("scan commands = %d, want exactly 1", n)
	}
	before := len(e.fake.snapshot())

	dir := filepath.Join(e.home, ".gbot", "plugins")
	if err := os.Rename(dir, dir+".off"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	reconcileAllFromDisk(e.mgr, e.holder)
	time.Sleep(200 * time.Millisecond) // REAL-TIME: a queued job would issue docker calls within this window
	if got := len(e.fake.snapshot()); got != before {
		t.Errorf("commands after failed discover = %d, want %d (no sweep, no enqueue): %v", got, before, e.fake.snapshot()[before:])
	}
	if n := len(logs.find("plugins: orphan scan skipped")); n != 1 {
		t.Errorf("skipped warnings = %d, want exactly 1", n)
	}

	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+".off", dir); err != nil {
		t.Fatal(err)
	}
	reconcileAllFromDisk(e.mgr, e.holder)
	deadline := time.Now().Add(3 * time.Second)                            // REAL-TIME: async drain has no completion signal
	for len(e.fake.snapshot()) < before+7 && time.Now().Before(deadline) { // REAL-TIME
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
	calls := e.fake.snapshot()
	if len(calls) != before+7 {
		t.Fatalf("commands = %d, want %d (one scan + one reconcile round)", len(calls), before+7)
	}
	if !strings.HasPrefix(calls[before], "docker ps -a --filter label=gbot.plugin") {
		t.Errorf("call %d = %q, want the orphan scan", before, calls[before])
	}
	compose := "docker compose -p gbot-plugin-apps -f " + filepath.Join(e.home, ".gbot", "plugins", "data", "apps", "services", "oc", "compose.yml")
	for i, prefix := range []string{"docker info --format", "docker compose version --short", "docker image inspect", compose + " pull", compose + " up -d", compose + " ps --all"} {
		if !strings.HasPrefix(calls[before+1+i], prefix) {
			t.Errorf("call %d = %q, want prefix %q", before+1+i, calls[before+1+i], prefix)
		}
	}
	if n := e.fake.count("ps -a --filter label=gbot.plugin"); n != 2 {
		t.Errorf("scan commands = %d, want exactly 2", n)
	}
}

func waitForState(t *testing.T, mgr *plugins.Manager, state string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second) // REAL-TIME: async drain has no completion signal
	for {                                       // REAL-TIME: polling deadline
		if st, ok := mgr.State("apps", "oc"); ok && st.State == state {
			return
		}
		if time.Now().After(deadline) { // REAL-TIME
			t.Fatalf("timed out waiting for state %s", state)
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
}
