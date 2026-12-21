package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/config"
	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/plugins"
	"github.com/liuy/gbot/pkg/reload"
	"github.com/liuy/gbot/pkg/transport"
)

// servicesManifestTemplate is the apps plugin.json in its process shape: the
// managed URL and Bearer only resolve once the secrets and state.json exist,
// and the binary points at a download server that is never reached (the
// fixture pre-fills the cache). The %s is the fake service's mode.
const servicesManifestTemplate = `{
  "name":"apps","version":"0.3.0","protocol":"./protocol.js",
  "services":{
    "oc":{
      "binary":{"name":"oc-fake","version":"v1","url":"http://127.0.0.1:1/fake-svc","sha256sums":"http://127.0.0.1:1/SHA256SUMS","args":["-mode","%s"]},
      "env":{
        "OOMOL_CONNECT_ADMIN_TOKEN":"${secret:adminToken}",
        "OOMOL_CONNECT_RUNTIME_TOKEN":"${secret:runtimeToken}",
        "OOMOL_CONNECT_ORIGIN":"${service.oc.proxyOrigin}",
        "PORT":"${service.oc.hostPort}"
      },
      "health":"/health",
      "console":{"token":"adminToken"},
      "keepData":true
    }
  },
  "mcpServers":{
    "oc":{"type":"http","mode":"code","url":"http://127.0.0.1:${service.oc.hostPort}/mcp","headers":{"Authorization":"Bearer ${secret:runtimeToken}"}}
  }
}`

func servicesManifest(mode string) string {
	return fmt.Sprintf(servicesManifestTemplate, mode)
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
	home      string
	root      string
	wd        string
	hub       *transport.Hub
	reg       *plugins.ProtocolRegistry
	runner    *plugins.ProtocolRunner
	sink      *wiringSink
	id        uint8
	holder    *reload.EnvHolder
	mgr       *plugins.Manager
	statePath string
}

// newServicesEnv lays out the apps plugin, pre-fills the cache with the test
// binary as its service binary and wires a Manager over pinned roots. mode
// selects the fake service's behavior ("" is healthy, "exit" dies at once).
// A cold start is therefore two frames — starting, ready — with no
// downloading in between.
func newServicesEnv(t *testing.T, env *reload.Env, mode string) *servicesEnv {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	// os.UserHomeDir reads USERPROFILE on Windows, and the service binary is
	// looked up through it: pin both so every platform resolves the same path.
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, ".gbot", "plugins", "apps")
	writeServicesFiles(t, root, map[string]string{"plugin.json": servicesManifest(mode), "protocol.js": servicesProtocolBody})
	hub := transport.New()
	reg := plugins.NewProtocolRegistry(hub)
	runner, err := reg.Boot(plugins.ProtocolModule{Plugin: "apps", RootPath: root, Path: filepath.Join(root, "protocol.js")})
	if err != nil {
		hub.Close()
		t.Fatal(err)
	}
	sink := &wiringSink{}
	id, err := hub.OpenChannel(sink, "apps")
	if err != nil {
		reg.ShutdownAll()
		hub.Close()
		t.Fatal(err)
	}
	binDir := filepath.Join(home, ".gbot", "bin")
	installFakeBinary(t, binDir, "oc-fake")
	// The fake writes its state beside its own binary.
	statePath := filepath.Join(binDir, "state.json")
	e := &servicesEnv{home: home, root: root, wd: t.TempDir(), hub: hub, reg: reg, runner: runner, sink: sink, id: id,
		holder: reload.NewEnvHolder(env), statePath: statePath}
	t.Cleanup(func() {
		if e.mgr != nil {
			e.mgr.Close()
		}
		reg.ShutdownAll()
		hub.Close()
	})
	// The roots pin the Manager's writes to this env's HOME: the drain
	// goroutine can run after the test restored HOME, and the Manager never
	// re-reads HOME. Passing the strings keeps that contract explicit rather
	// than leaning on the constructor's own HOME lookup.
	opts := plugins.ManagerOpts{
		DataDir: filepath.Join(home, ".gbot", "plugins", "data"),
	}
	e.mgr = wireServices(serviceRunner(), e.holder, reg, e.wd, opts)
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
	pieces, err := plugins.LoadPluginPiecesTolerant("")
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

// helperState reads the fake service's {"pid","port"} file, which it writes
// once its listener is bound — so after a ready frame it is there.
func (e *servicesEnv) helperState(t *testing.T) (pid, port int) {
	t.Helper()
	var st struct {
		Pid  int `json:"pid"`
		Port int `json:"port"`
	}
	data, err := os.ReadFile(e.statePath)
	if err != nil {
		t.Fatalf("read the helper state %s: %v", e.statePath, err)
	}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatalf("parse the helper state %s: %v", e.statePath, err)
	}
	if st.Pid <= 0 || st.Port <= 0 {
		t.Fatalf("helper state = %+v, want a live pid and port", st)
	}
	return st.Pid, st.Port
}

// killHelper is a hard kill through os.Process: SIGKILL on unix,
// TerminateProcess on Windows.
func killHelper(t *testing.T, pid int) {
	t.Helper()
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("find %d: %v", pid, err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("kill %d: %v", pid, err)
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

// requireHelperURL asserts the registry carries the server on the helper's
// port, read after the ready frame that proves the file exists.
func requireHelperURL(t *testing.T, reg *mcp.Registry, e *servicesEnv) int {
	t.Helper()
	_, port := e.helperState(t)
	requireServerURL(t, reg, "http://127.0.0.1:"+strconv.Itoa(port)+"/mcp")
	return port
}

// Cold start (no registry at startup): the Manager's ready triggers the late
// registration and every ready frame says only new engines will see the tools.
// Starting frames carry neither the flag nor env.
func TestWireServices_ColdStartInstallsRegistryLate(t *testing.T) {
	logs := captureAppLogs(t)
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}}, "")
	// A project server the schema rejects is dropped with one warning (the
	// startup rule) and never reaches the fresh registry.
	writeServicesFiles(t, e.wd, map[string]string{".mcp.json": `{"mcpServers":{"nocmd":{"type":"stdio"}}}`})
	e.reconcile(t)
	frames := e.serviceFrames(t, 2)
	if n := len(logs.find("mcp: skipping invalid server config")); n != 1 {
		t.Errorf("invalid project server warnings = %d, want exactly 1", n)
	}
	svc := serviceOf(t, frames[0])
	if svc["state"] != "starting" {
		t.Errorf("frame 0 state = %v, want starting", svc["state"])
	}
	if len(frames[0]) != 2 || len(svc) != 2 {
		t.Errorf("frame 0 = %v, want only type/service with id and state", frames[0])
	}
	requireToolsFlag(t, frames[0], false)
	svc = serviceOf(t, frames[1])
	proxyPort, ok := svc["proxyPort"].(float64)
	if svc["state"] != "ready" || !ok || proxyPort <= 0 {
		t.Fatalf("ready service = %v, want ready with a live proxy port", svc)
	}
	_, port := e.helperState(t)
	want := map[string]any{"type": "service", "toolsNewEnginesOnly": true, "service": map[string]any{
		"id": "oc", "state": "ready", "hostPort": float64(port), "proxyPort": proxyPort}}
	if !reflect.DeepEqual(frames[1], want) {
		t.Errorf("ready frame = %v, want %v", frames[1], want)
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
	srv := requireServerURL(t, reg, "http://127.0.0.1:"+strconv.Itoa(port)+"/mcp")
	if _, has := reg.GetConfigs()["nocmd"]; has {
		t.Error("an invalid project server reached the registry")
	}
	adminToken, runtimeToken := readSecrets(t, e.home)
	if want := "Bearer " + runtimeToken; srv.Headers["Authorization"] != want {
		t.Errorf("Authorization = %q, want the generated runtime token", srv.Headers["Authorization"])
	}
	// The installed registry is live: the helper answers /mcp with 404, so
	// the connect lands as a failed connection the registry adopted rather
	// than refused.
	if conn, ok := reg.GetConnection("plugin:apps:oc"); !ok || conn.ConnType() != "failed" {
		t.Errorf("connection = %v, %v; want an adopted failed connection", conn, ok)
	}

	// host.serviceState serves the Manager's row under the JSON tag names,
	// env included (the module strips it before the card) and the live
	// process facts beside them: a positive resident set and a fresh unix
	// start stamp, the card's uptime anchor.
	e.hub.ChannelSend(e.id, []byte(`{"type":"__probe"}`))
	probe := e.serviceFrames(t, 3)[2]
	rss, _ := probe["rssBytes"].(float64)
	if rss <= 0 {
		t.Errorf("host.serviceState rssBytes = %v, want the live resident set", probe["rssBytes"])
	}
	startedAt, _ := probe["startedAt"].(float64)
	if startedAt <= 0 || startedAt > float64(time.Now().Unix()) { // REAL-TIME: the unix stamp is only sane against the wall clock
		t.Errorf("host.serviceState startedAt = %v, want a fresh unix stamp", probe["startedAt"])
	}
	delete(probe, "rssBytes")
	delete(probe, "startedAt")
	wantProbe := map[string]any{"id": "oc", "state": "ready", "hostPort": float64(port), "proxyPort": proxyPort, "env": map[string]any{
		"OOMOL_CONNECT_ADMIN_TOKEN": adminToken, "OOMOL_CONNECT_RUNTIME_TOKEN": runtimeToken,
		"OOMOL_CONNECT_ORIGIN": "http://127.0.0.1:" + strconv.Itoa(int(proxyPort)),
		"PORT":                 strconv.Itoa(port),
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
// (same pointer) and no frame mentions toolsNewEnginesOnly; a port change —
// forced the only way the Manager offers, a killed helper respawned —
// re-registers the same server name with the new URL.
func TestWireServices_ExistingRegistryReconciledInPlace(t *testing.T) {
	reg := newRegistry(t)
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}, McpReg: reg}, "")
	e.reconcile(t)
	frames := e.serviceFrames(t, 2)
	if svc := serviceOf(t, frames[1]); svc["state"] != "ready" {
		t.Fatalf("second frame = %v, want ready", frames[1])
	}
	requireToolsFlag(t, frames[1], false)
	if e.holder.Load().McpReg != reg {
		t.Error("holder must keep the registry the engines were built with")
	}
	requireHelperURL(t, reg, e)
	pid1, _ := e.helperState(t)

	killHelper(t, pid1)
	waitForState(t, e.mgr, "crashed")
	frames = e.serviceFrames(t, 3)
	if svc := serviceOf(t, frames[2]); svc["state"] != "crashed" {
		t.Fatalf("third frame = %v, want the crashed frame consumed", frames[2])
	}
	e.reconcile(t)
	frames = e.serviceFrames(t, 5)
	pid2, port2 := e.helperState(t)
	svc := serviceOf(t, frames[4])
	if svc["state"] != "ready" || svc["hostPort"] != float64(port2) {
		t.Errorf("fifth frame service = %v, want ready on the helper's %d", svc, port2)
	}
	if pid2 == pid1 {
		t.Errorf("helper pid still %d, want a respawn", pid1)
	}
	requireServerURL(t, reg, "http://127.0.0.1:"+strconv.Itoa(port2)+"/mcp")
	if e.holder.Load().McpReg != reg {
		t.Error("a second ready must not replace the registry")
	}
}

// Only ready/stopped touch MCP: a crashed terminal state leaves the holder
// alone and reports the starting frame before it.
func TestWireServices_NonReadyStateLeavesRegistryAlone(t *testing.T) {
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}}, "exit")
	err := e.mgr.Reconcile(context.Background(), e.pieces(t))
	const wantErr = "exited: exit status 1; boom\n"
	if err == nil || err.Error() != wantErr {
		t.Fatalf("Reconcile = %v, want %q", err, wantErr)
	}
	frames := e.serviceFrames(t, 2)
	if svc := serviceOf(t, frames[0]); svc["state"] != "starting" {
		t.Errorf("first frame service = %v, want starting", svc)
	}
	svc := serviceOf(t, frames[1])
	if svc["state"] != "crashed" || svc["error"] != "exited: exit status 1; boom\n" {
		t.Errorf("second frame service = %v, want crashed with the helper's exit", svc)
	}
	requireToolsFlag(t, frames[1], false)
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
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}, McpReg: reg}, "")
	started := time.Now() // REAL-TIME: the retry spacing is a lower bound on wall clock
	e.reconcile(t)
	frames := e.serviceFrames(t, 2)
	if svc := serviceOf(t, frames[1]); svc["state"] != "ready" {
		t.Fatalf("second frame = %v, want ready", frames[1])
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
	pid1, _ := e.helperState(t)
	killHelper(t, pid1)
	waitForState(t, e.mgr, "crashed")
	e.serviceFrames(t, 3)
	e.reconcile(t)
	frames = e.serviceFrames(t, 5)
	if svc := serviceOf(t, frames[4]); svc["state"] != "ready" {
		t.Fatalf("fifth frame = %v, want ready", frames[4])
	}
	requireHelperURL(t, reg, e)
}

// A reload landing while the late sync runs keeps its own env fields: the
// install swaps against what the holder holds at install time, not the
// snapshot taken before the reconcile.
func TestWireServices_LateInstallKeepsConcurrentEnv(t *testing.T) {
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}}, "")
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
	frames := e.serviceFrames(t, 2)
	if e.holder.Load().Cfg != freshCfg {
		t.Error("late install overwrote the env a reload landed meanwhile")
	}
	if e.holder.Load().McpReg == nil {
		t.Error("late install left the holder without a registry")
	}
	requireToolsFlag(t, frames[1], true)
	requireHelperURL(t, e.holder.Load().McpReg, e)
}

// When the reload also installed a registry, the holder's wins: our fresh one
// is closed and the servers replay onto the adopted one.
func TestWireServices_LateInstallAdoptsConcurrentRegistry(t *testing.T) {
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}}, "")
	other := newRegistry(t)
	prev := mcpSyncBeforeInstall
	mcpSyncBeforeInstall = func() { e.holder.Store(&reload.Env{Cfg: &config.Config{}, McpReg: other}) }
	t.Cleanup(func() { mcpSyncBeforeInstall = prev })
	e.reconcile(t)
	frames := e.serviceFrames(t, 2)
	if e.holder.Load().McpReg != other {
		t.Error("holder must keep the registry a reload installed, not ours")
	}
	requireHelperURL(t, other, e)
	requireToolsFlag(t, frames[1], true)
}

// The late sync must survive plugin discovery failing since the Manager read
// its pieces (cold start, so the fresh registry runs the startup discovery):
// the failure is logged once, the plugin's own servers — resolved inside the
// Manager — still register, and the registry is installed.
func TestWireServices_LateSyncSurvivesBrokenDiscovery(t *testing.T) {
	logs := captureAppLogs(t)
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}}, "")
	prev := syncPieces
	syncPieces = func(string) ([]*plugins.PluginPieces, error) {
		return nil, errors.New("plugins: discover: read dir: not a directory")
	}
	t.Cleanup(func() { syncPieces = prev })

	e.reconcile(t)
	frames := e.serviceFrames(t, 2)
	if svc := serviceOf(t, frames[1]); svc["state"] != "ready" {
		t.Fatalf("second frame = %v, want ready", frames[1])
	}
	if n := len(logs.find("plugins: plugin mcp servers skipped")); n != 1 {
		t.Errorf("discovery warnings = %d, want exactly 1", n)
	}
	reg := e.holder.Load().McpReg
	if reg == nil {
		t.Fatal("late sync left the holder without a registry")
	}
	requireHelperURL(t, reg, e)
}

// A discovery failure must not enqueue anything (an empty piece list would
// make stopTrackedNotIn stop the tracked plugin and the sweep see orphans):
// no frame, the process untouched, one warning, and no docker command beyond
// the one startup scan.
func TestReconcileAllFromDisk_DiscoverFailureEnqueuesNothing(t *testing.T) {
	logs := captureAppLogs(t)
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}}, "")
	const scan = "ps -a --filter label=gbot.plugin"
	// The fake is package-global and earlier Start-shaped tests called it:
	// every assertion here is a delta against the count at entry.
	scans0 := testDockerCLI.count(scan)
	reconcileAllFromDisk(e.mgr)
	waitForState(t, e.mgr, "ready")
	if scans := testDockerCLI.count(scan); scans != scans0+1 {
		t.Fatalf("scan commands = %d, want exactly %d+1", scans, scans0)
	}
	e.serviceFrames(t, 2)
	pid1, port1 := e.helperState(t)

	dir := filepath.Join(e.home, ".gbot", "plugins")
	if err := os.Rename(dir, dir+".off"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := testDockerCLI.count(scan)
	reconcileAllFromDisk(e.mgr)
	time.Sleep(200 * time.Millisecond) // REAL-TIME: a queued job would show as a frame within this window
	if got := len(e.sink.snapshot()); got != 2 {
		t.Errorf("frames after the failed discover = %d, want still 2 (no stopped/crashed): %s", got, describeFrames(e.sink.snapshot()))
	}
	if scans := testDockerCLI.count(scan); scans != before {
		t.Errorf("scan commands after the failed discover = %d, want %d (no sweep, no enqueue)", scans, before)
	}
	if st, ok := e.mgr.State("apps", "oc"); !ok || st.State != "ready" {
		t.Errorf("State = %+v, %v; want still tracked and ready", st, ok)
	}
	resp, err := http.Get("http://127.0.0.1:" + strconv.Itoa(port1) + "/health") // REAL-TIME: real HTTP round trip
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /health = %d, want the helper still serving", resp.StatusCode)
	}
	if n := len(logs.find("plugins: startup reconcile skipped")); n != 1 {
		t.Errorf("skipped warnings = %d, want exactly 1", n)
	}

	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+".off", dir); err != nil {
		t.Fatal(err)
	}
	reconcileAllFromDisk(e.mgr)
	awaitIdle(t, e.mgr)
	if got := len(e.sink.snapshot()); got != 2 {
		t.Errorf("frames after the repaired discover = %d, want still 2 (the hot path re-emits an identical ready): %s", got, describeFrames(e.sink.snapshot()))
	}
	if scans := testDockerCLI.count(scan); scans != before+1 {
		t.Errorf("scan commands after the repaired discover = %d, want %d (one more sweep)", scans, before+1)
	}
	if pid, _ := e.helperState(t); pid != pid1 {
		t.Errorf("helper pid %d -> %d, want the same process", pid1, pid)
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
