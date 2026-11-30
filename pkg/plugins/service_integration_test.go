package plugins

// Real docker compose integration test for the service Manager, against the
// actual ghcr.io/oomol-lab/open-connector image the apps plugin pins. Gated
// on DOCKER_TEST=1 (the first pull is ~438MB and the whole run takes
// minutes), so it is skipped — out of make check — unless asked for. Only
// containers of the gbot-plugin-test- compose project are created and
// removed; the labelled sweep is scoped by that prefix, so the user's
// unlabelled open-connector-research container is asserted untouched rather
// than trusted.
//
// One test, ordered subtests, one HOME and one Manager: each subtest starts
// from what the previous one left behind, the daemon's own lifecycle (install,
// restart, uninstall) seen in sequence. t.TempDir/t.Setenv in the parent scope
// the HOME to exactly this test and clean up after the last subtest, which a
// chain of top-level tests could not do.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	itProject = "gbot-plugin-test-apps"
	itImage   = "ghcr.io/oomol-lab/open-connector:v1.11.0"
	// itPullMargin: a pulling frame must land at least this long before
	// Reconcile returns, to prove it went out during the pull. Pulls shorter
	// than twice the margin cannot show it and are not asked to.
	itPullMargin = time.Second
	// itIdempotentBudget bounds a reconcile over an already-healthy service.
	itIdempotentBudget = 5 * time.Second
)

// dockerOut runs the docker CLI and returns trimmed stdout.
func dockerOut(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, ee.Stderr)
		}
		t.Fatalf("docker %s: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out))
}

// dockerQueryOK reports whether docker accepts the query.
func dockerQueryOK(args ...string) bool {
	return exec.Command("docker", args...).Run() == nil
}

// dockerOutQuiet is dockerOut without a test: best-effort stdout for cleanup.
func dockerOutQuiet(args ...string) string {
	out, _ := exec.Command("docker", args...).Output()
	return strings.TrimSpace(string(out))
}

// httpGet returns the body of a GET that must answer wantStatus.
func httpGet(t *testing.T, url string, wantStatus int) string {
	t.Helper()
	_, body := httpGetFull(t, url, wantStatus)
	return body
}

// httpGetFull is httpGet that also returns the response (headers).
func httpGetFull(t *testing.T, url string, wantStatus int) (*http.Response, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("GET %s: read body: %v", url, err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("GET %s = %d, want %d\n%s", url, resp.StatusCode, wantStatus, body)
	}
	return resp, string(body)
}

// httpGetJSON is httpGet for a JSON object body.
func httpGetJSON(t *testing.T, url string, wantStatus int) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(httpGet(t, url, wantStatus)), &out); err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return out
}

type timedState struct {
	at time.Time
	st ServiceState
}

func TestDockerLifecycle(t *testing.T) {
	if os.Getenv("DOCKER_TEST") != "1" {
		t.Skip("set DOCKER_TEST=1 to run the docker compose integration test")
	}
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	// REAL-TIME: docker's wall clock (pull, health wait) cannot be faked.
	now := func() time.Time { return time.Now() }

	root, err := filepath.Abs(filepath.Join("..", "..", "plugins", "apps"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := LoadManifest(root)
	if err != nil {
		t.Fatal(err)
	}
	if oc := manifest.Services["oc"]; oc == nil || oc.Image != itImage || !oc.KeepData {
		t.Fatalf("apps manifest services.oc = %+v, want image %s with keepData", oc, itImage)
	}
	// The plugin is deliberately NOT copied into $HOME/.gbot/plugins: the
	// orphan sweep judges "present but unloadable" by that directory, and the
	// uninstall subtests need the plugin absent.
	pieces := &PluginPieces{Name: "apps", RootPath: root, Manifest: manifest}
	// withoutKeepData is the same plugin declared to drop its data on removal.
	withoutKeepData := func() *PluginPieces {
		spec := *manifest.Services["oc"]
		spec.KeepData = false
		m := *manifest
		m.Services = map[string]*ServiceSpec{"oc": &spec}
		return &PluginPieces{Name: "apps", RootPath: root, Manifest: &m}
	}
	dataDir := PluginDataDir("apps")
	svcDir := filepath.Join(dataDir, "services", "oc")
	composePath := filepath.Join(svcDir, "compose.yml")
	statePath := filepath.Join(svcDir, "state.json")
	envPath := filepath.Join(svcDir, "compose.env")
	volumeDir := filepath.Join(dataDir, "oc-data")

	// compose runs the Manager's own compose file under the test project.
	compose := func(t *testing.T, args ...string) string {
		t.Helper()
		return dockerOut(t, append([]string{"compose", "-p", itProject, "-f", composePath}, args...)...)
	}
	// Both labels: a real daemon's gbot-plugin-apps-oc carries gbot.plugin=apps
	// too, and must not count as this test's container.
	labelled := func(t *testing.T) []string {
		t.Helper()
		out := dockerOut(t, "ps", "-a",
			"--filter", "label="+labelPlugin+"=apps",
			"--filter", "label="+labelProject+"="+itProject,
			"--format", "{{.Names}}")
		if out == "" {
			return nil
		}
		return strings.Split(out, "\n")
	}
	containerID := func(t *testing.T) string {
		t.Helper()
		return dockerOut(t, "inspect", "--format", "{{.Id}}", itProject+"-oc")
	}
	fileBytes := func(t *testing.T, path string) []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return data
	}
	assertGone := func(t *testing.T, what string) {
		t.Helper()
		if _, err := os.Stat(volumeDir); !os.IsNotExist(err) {
			t.Fatalf("oc-data after %s: %v, want removed", what, err)
		}
	}

	// The research container must come through untouched: its id and health
	// are recorded now and re-checked after every step that could touch it.
	researchID := dockerOut(t, "ps", "-q", "--filter", "name=open-connector-research")
	if researchID == "" {
		t.Log("open-connector-research is not running on this host; the untouched check covers the id only")
	}
	researchUntouched := func(t *testing.T) {
		t.Helper()
		if got := dockerOut(t, "ps", "-q", "--filter", "name=open-connector-research"); got != researchID {
			t.Fatalf("open-connector-research id = %q, want %q (untouched)", got, researchID)
		}
		if researchID == "" {
			return
		}
		httpGet(t, "http://127.0.0.1:3000/health", http.StatusOK)
	}

	// Whatever fails midway, nothing of the test project may outlive the run.
	t.Cleanup(func() {
		if ids := dockerOutQuiet("ps", "-aq", "--filter", "label="+labelProject+"="+itProject); ids != "" {
			_ = exec.Command("docker", append([]string{"rm", "-f"}, strings.Fields(ids)...)...).Run()
		}
		if nets := dockerOutQuiet("network", "ls", "-q", "--filter", "label="+labelProject+"="+itProject); nets != "" {
			_ = exec.Command("docker", append([]string{"network", "rm"}, strings.Fields(nets)...)...).Run()
		}
	})

	var mu sync.Mutex
	var states []timedState
	newManager := func() *Manager {
		mgr := NewServiceManager(OSCommandRunner(), ManagerOpts{ProjectPrefix: "gbot-plugin-test-"})
		mgr.OnState(func(plugin string, st ServiceState) {
			mu.Lock()
			defer mu.Unlock()
			states = append(states, timedState{at: now(), st: st})
		})
		return mgr
	}
	// drain returns and clears the recorded states.
	drain := func() []timedState {
		mu.Lock()
		defer mu.Unlock()
		out := states
		states = nil
		return out
	}
	sequence := func(ts []timedState) []string {
		var out []string
		for _, s := range ts {
			out = append(out, s.st.State)
		}
		return out
	}
	// reconcileReady reconciles an installed service whose image is already
	// local: the sequence is exactly starting then ready.
	reconcileReady := func(t *testing.T, mgr *Manager, p *PluginPieces) ServiceState {
		t.Helper()
		drain()
		if err := mgr.Reconcile(ctx, p); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if got, want := sequence(drain()), []string{stateStarting, stateReady}; !reflect.DeepEqual(got, want) {
			t.Fatalf("onState sequence = %v, want %v", got, want)
		}
		st, ok := mgr.State("apps", "oc")
		if !ok || st.State != stateReady || st.HostPort <= 0 || st.ProxyPort <= 0 {
			t.Fatalf("State = %+v, %v; want ready with ports", st, ok)
		}
		return st
	}
	mgr := newManager()

	t.Run("ReconcileReady", func(t *testing.T) {
		imagePresent := dockerQueryOK("image", "inspect", itImage)
		start := now()
		if err := mgr.Reconcile(ctx, pieces); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		done := now()
		got := drain()
		want := []string{stateStarting, stateReady}
		if !imagePresent {
			want = []string{statePulling, stateStarting, stateReady}
		}
		if seq := sequence(got); !reflect.DeepEqual(seq, want) {
			t.Fatalf("onState sequence = %v, want %v (image present beforehand: %v)", seq, want, imagePresent)
		}
		// The pulling frame went out during the pull, not after it.
		if !imagePresent && done.Sub(start) > 2*itPullMargin && !got[0].at.Before(done.Add(-itPullMargin)) {
			t.Fatalf("pulling frame at %v, Reconcile returned at %v: the frame was not sent during the pull", got[0].at, done)
		}
		st, ok := mgr.State("apps", "oc")
		if !ok || st.State != stateReady || st.HostPort <= 0 || st.ProxyPort <= 0 {
			t.Fatalf("State = %+v, %v; want ready with ports", st, ok)
		}
		t.Logf("reconcile took %s (pull included: %v); host port %d, proxy port %d", done.Sub(start).Round(time.Millisecond), !imagePresent, st.HostPort, st.ProxyPort)

		// The container runs as the daemon user (the bind mount must stay
		// ours) and the admin token reached it through compose.env verbatim
		// (the single-quote rule).
		if got := compose(t, "exec", "-T", "oc", "id", "-u"); got != strconv.Itoa(os.Getuid()) {
			t.Fatalf("container uid = %q, want %d", got, os.Getuid())
		}
		token, ok := readSecret(PluginDataDir("apps"), "adminToken")
		if !ok {
			t.Fatalf("secrets/adminToken was not generated")
		}
		if got := compose(t, "exec", "-T", "oc", "printenv", "OOMOL_CONNECT_ADMIN_TOKEN"); got != token {
			t.Fatalf("container OOMOL_CONNECT_ADMIN_TOKEN = %q, want the generated secret", got)
		}

		// Published port: the gateway answers, its session endpoint is
		// anonymous without a bearer. Proxy: a plain path forwards to the same
		// answer, the admin bearer is injected, no cookie set.
		hostBase := "http://127.0.0.1:" + strconv.Itoa(st.HostPort)
		proxyBase := "http://127.0.0.1:" + strconv.Itoa(st.ProxyPort)
		if body := httpGet(t, hostBase+"/health", http.StatusOK); strings.TrimSpace(body) != `{"ok":true}` {
			t.Fatalf("GET /health = %q, want {\"ok\":true}", body)
		}
		if body := httpGet(t, proxyBase+"/health", http.StatusOK); strings.TrimSpace(body) != `{"ok":true}` {
			t.Fatalf("proxy GET /health = %q, want {\"ok\":true}", body)
		}
		if session := httpGetJSON(t, hostBase+"/api/auth/session", http.StatusOK); session["authenticated"] != false {
			t.Fatalf("direct /api/auth/session = %v, want authenticated:false", session)
		}
		resp, body := httpGetFull(t, proxyBase+"/api/auth/session", http.StatusOK)
		var session map[string]any
		if err := json.Unmarshal([]byte(body), &session); err != nil {
			t.Fatalf("proxy /api/auth/session: %v: %s", err, body)
		}
		if session["authenticated"] != true {
			t.Fatalf("proxy /api/auth/session = %v, want authenticated:true (bearer injected)", session)
		}
		if len(resp.Header.Values("Set-Cookie")) != 0 {
			t.Fatalf("proxy /api/auth/session set cookies: %v", resp.Header.Values("Set-Cookie"))
		}

		// Exactly the test project's container carries the plugin label, the
		// research container is as it was.
		if names := labelled(t); !reflect.DeepEqual(names, []string{itProject + "-oc"}) {
			t.Fatalf("labelled containers = %q, want [%s]", names, itProject+"-oc")
		}
		researchUntouched(t)

		// The frozen ps fixtures' field shape has not drifted: the real
		// lines parse with the same keys (Health always present, Publishers
		// as numbers) and the scan line reads back the test project.
		psRaw := compose(t, "ps", "--all", "--format", "json")
		scanRaw := dockerOut(t, "ps", "-a", "--filter", "label="+labelPlugin, "--format",
			"{{.ID}}\t{{.Label \"gbot.plugin\"}}\t{{.Label \"gbot.service\"}}\t{{.Label \"com.docker.compose.project\"}}")
		t.Logf("ps --all --format json:\n%s\nlabel scan:\n%s", psRaw, scanRaw)
		entries, err := parseComposePS(psRaw)
		if err != nil {
			t.Fatalf("parseComposePS: %v", err)
		}
		entry, found := pickServiceEntry(entries, "oc")
		if !found || entry.State != "running" || entry.Health != "healthy" {
			t.Fatalf("parsed ps entry = %+v (found %v), want running/healthy", entry, found)
		}
		port, err := pickHostPort(entry, 3000)
		if err != nil || port != st.HostPort {
			t.Fatalf("pickHostPort = %d, %v; want %d", port, err, st.HostPort)
		}
		if len(entry.Publishers) == 0 || entry.Publishers[0].PublishedPort.String() != strconv.Itoa(st.HostPort) {
			t.Fatalf("Publishers[0].PublishedPort = %+v, want %d", entry.Publishers, st.HostPort)
		}
		var sawOrphan bool
		for _, e := range parseOrphanPS(scanRaw) {
			if e.Plugin == "apps" && e.Service == "oc" && e.Project == itProject && e.ID != "" {
				sawOrphan = true
			}
		}
		if !sawOrphan {
			t.Fatalf("parseOrphanPS found no (apps, oc, %s) row in %q", itProject, scanRaw)
		}
	})

	t.Run("ReconcileIdempotent", func(t *testing.T) {
		idBefore := containerID(t)
		stateBefore := fileBytes(t, statePath)
		envBefore := fileBytes(t, envPath)
		st, ok := mgr.State("apps", "oc")
		if !ok || st.State != stateReady {
			t.Fatalf("precondition: State = %+v, %v; want ready", st, ok)
		}
		start := now()
		after := reconcileReady(t, mgr, pieces)
		if elapsed := now().Sub(start); elapsed > itIdempotentBudget {
			t.Fatalf("second Reconcile took %s, want < %s (no pull, no recreate)", elapsed, itIdempotentBudget)
		}
		// The proxy listener was reused, so the origin did not move and
		// compose had no reason to recreate the container.
		if got := containerID(t); got != idBefore {
			t.Fatalf("container id = %s, want %s (unchanged)", got, idBefore)
		}
		if after.HostPort != st.HostPort || after.ProxyPort != st.ProxyPort {
			t.Fatalf("ports = %d/%d, want %d/%d (unchanged)", after.HostPort, after.ProxyPort, st.HostPort, st.ProxyPort)
		}
		if got := fileBytes(t, statePath); string(got) != string(stateBefore) {
			t.Fatalf("state.json changed:\n%s\nwant\n%s", got, stateBefore)
		}
		if got := fileBytes(t, envPath); string(got) != string(envBefore) {
			t.Fatalf("compose.env changed:\n%s\nwant\n%s", got, envBefore)
		}
		httpGet(t, "http://127.0.0.1:"+strconv.Itoa(st.ProxyPort)+"/api/auth/session", http.StatusOK)
		researchUntouched(t)
	})

	t.Run("StopKeepsData", func(t *testing.T) {
		if err := mgr.Stop(ctx, "apps"); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if names := labelled(t); len(names) != 0 {
			t.Fatalf("labelled containers after Stop = %q, want none", names)
		}
		if st, _ := mgr.State("apps", "oc"); st.State != stateStopped {
			t.Fatalf("State after Stop = %+v, want stopped", st)
		}
		// keepData:true: the bind mount's content is the user's.
		if fi, err := os.Stat(volumeDir); err != nil || !fi.IsDir() {
			t.Fatalf("oc-data after Stop: %v, want the directory kept", err)
		}
		researchUntouched(t)
	})

	t.Run("OrphanSweepKeepsData", func(t *testing.T) {
		reconcileReady(t, mgr, pieces)
		mgr.Close()
		// A fresh Manager is a daemon restart with the plugin gone from disk:
		// the startup scan must reclaim its container and, keepData being
		// true in state.json, keep the data.
		mgr = newManager()
		if err := mgr.ReconcileAll(ctx, nil); err != nil {
			t.Fatalf("ReconcileAll(nil): %v", err)
		}
		if names := labelled(t); len(names) != 0 {
			t.Fatalf("labelled containers after sweep = %q, want none", names)
		}
		if out := dockerOut(t, "network", "ls", "-q", "--filter", "label="+labelProject+"="+itProject); out != "" {
			t.Fatalf("project networks after sweep = %q, want none", out)
		}
		if fi, err := os.Stat(volumeDir); err != nil || !fi.IsDir() {
			t.Fatalf("oc-data after sweep: %v, want kept (state.json keepData:true)", err)
		}
		researchUntouched(t)
	})

	t.Run("StopRemovesData", func(t *testing.T) {
		reconcileReady(t, mgr, withoutKeepData())
		if err := mgr.Stop(ctx, "apps"); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		assertGone(t, "Stop with keepData:false")
		researchUntouched(t)
	})

	t.Run("OrphanSweepRemovesData", func(t *testing.T) {
		reconcileReady(t, mgr, withoutKeepData())
		// A partially survived data dir: compose.yml gone, state.json (with
		// keepData:false and the volume path) still there. The sweep must take
		// the container through the rm -f path and the data through state.json.
		if err := os.Remove(composePath); err != nil {
			t.Fatal(err)
		}
		mgr.Close()
		mgr = newManager()
		if err := mgr.ReconcileAll(ctx, nil); err != nil {
			t.Fatalf("ReconcileAll(nil): %v", err)
		}
		if names := labelled(t); len(names) != 0 {
			t.Fatalf("labelled containers after sweep = %q, want none", names)
		}
		assertGone(t, "sweep with keepData:false")
		researchUntouched(t)
	})
}
