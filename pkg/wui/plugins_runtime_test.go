package wui

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/plugins"
)

// fixtureConnector is the fake exe body the fixture download server serves.
var fixtureConnector = []byte("wui-route-integration-fake-connector\r\n")

const fixtureAssetName = "open-connector-windows-x64.exe"

// setupRuntimeFixture layers the plugin routes on the plugin-settings
// fixture's plugin tree (HOME → temp, apps + terminal).
func setupRuntimeFixture(t *testing.T) *httptest.Server {
	t.Helper()
	setupPluginSettingsFixture(t, nil)
	oldInst := appsRuntime
	t.Cleanup(func() { appsRuntime = oldInst })
	appsRuntime = nil
	mux := http.NewServeMux()
	RegisterPluginRoutes(mux, nil, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// swapInstallerSeam points the installer seam at the fixture download server
// (windows/amd64, HOME-relative dirs) and restores both on cleanup.
func swapInstallerSeam(t *testing.T, dlURL string) {
	t.Helper()
	old := newAppsRuntimeInstaller
	t.Cleanup(func() { newAppsRuntimeInstaller = old })
	newAppsRuntimeInstaller = func(bin *plugins.ServiceBinary) (*plugins.RuntimeInstaller, error) {
		spec := *bin
		spec.URL = dlURL + "/open-connector-${OS}-${ARCH}${EXE}"
		spec.SHA256Sums = dlURL + "/SHA256SUMS"
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		return plugins.NewRuntimeInstaller(
			plugins.InstallSpec{Goos: "windows", Goarch: "amd64", OC: &spec},
			plugins.RuntimeDirs{
				Bin:   filepath.Join(home, ".gbot", "bin"),
				Cache: filepath.Join(home, ".gbot", "cache", "package"),
			},
		), nil
	}
}

type downloadServer struct {
	*httptest.Server
	mu   sync.Mutex
	hits map[string]int
	gate chan struct{} // when non-nil, the asset handler blocks until closed
}

func (s *downloadServer) count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

func newDownloadServer(t *testing.T, gate chan struct{}) *downloadServer {
	t.Helper()
	sums := sha256HexOf(fixtureConnector) + "  " + fixtureAssetName + "\n"
	s := &downloadServer{hits: map[string]int{}, gate: gate}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /open-connector-windows-x64.exe", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits["exe"]++
		s.mu.Unlock()
		if s.gate != nil {
			<-s.gate
		}
		_, _ = w.Write(fixtureConnector)
	})
	mux.HandleFunc("GET /SHA256SUMS", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits["sums"]++
		s.mu.Unlock()
		_, _ = w.Write([]byte(sums))
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func sha256HexOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func getRuntimes(t *testing.T, srv *httptest.Server) (int, []byte) {
	t.Helper()
	resp, err := http.Get(srv.URL + "/api/plugins/apps/runtimes")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body
}

func postInstall(t *testing.T, srv *httptest.Server) (int, []byte) {
	t.Helper()
	resp, err := http.Post(srv.URL+"/api/plugins/apps/runtimes/install", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body
}

// getRuntimesFull / postInstallFull hand back the response object so tests can
// pin headers (the no-store Cache-Control) alongside the status and body.
func getRuntimesFull(t *testing.T, srv *httptest.Server) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.Get(srv.URL + "/api/plugins/apps/runtimes")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

func postInstallFull(t *testing.T, srv *httptest.Server) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.Post(srv.URL+"/api/plugins/apps/runtimes/install", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

// The route→installer→disk chain: POST starts the real installer, whose spec
// points at the fixture download server; GET polls until the sidecar commits.
func TestAppsRuntimeRoutes_InstallFlow(t *testing.T) {
	srv := setupRuntimeFixture(t)
	dl := newDownloadServer(t, nil)
	swapInstallerSeam(t, dl.URL)

	code, body := postInstall(t, srv)
	if code != http.StatusAccepted || string(body) != `{"ok":true}` {
		t.Fatalf("POST install = %d %s, want 202 {\"ok\":true}", code, body)
	}

	if ok := waitFor(5*time.Second, func() bool { // REAL-TIME: async install has no completion push
		_, body := getRuntimes(t, srv)
		return bytes.Contains(body, []byte(`"installed":true`))
	}); !ok {
		t.Fatalf("install never completed; last GET through the poll loop")
	}
	code, body = getRuntimes(t, srv)
	if code != http.StatusOK {
		t.Fatalf("GET = %d, want 200", code)
	}
	want := `{"connector":{"installed":true,"version":"v1.11.0"},"install":{"running":false,"phase":"configure","progress":1,"error":""}}`
	if string(body) != want {
		t.Fatalf("GET body = %s, want %s", body, want)
	}
	if got := dl.count("exe"); got != 1 {
		t.Errorf("asset hits = %d, want 1", got)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	exeBytes, err := os.ReadFile(filepath.Join(home, ".gbot", "bin", "open-connector.exe"))
	if err != nil {
		t.Fatalf("read installed exe: %v", err)
	}
	if !bytes.Equal(exeBytes, fixtureConnector) {
		t.Errorf("installed exe = %q, want the fixture bytes", exeBytes)
	}

	// A stale page's second POST learns the connector is already there.
	code, body = postInstall(t, srv)
	if code != http.StatusConflict || string(body) != `{"error":"connector already installed"}` {
		t.Fatalf("second POST = %d %s, want 409 already-installed envelope", code, body)
	}
}

func TestAppsRuntimeRoutes_ConflictRunning(t *testing.T) {
	srv := setupRuntimeFixture(t)
	gate := make(chan struct{})
	dl := newDownloadServer(t, gate)
	swapInstallerSeam(t, dl.URL)

	if code, body := postInstall(t, srv); code != http.StatusAccepted {
		t.Fatalf("first POST = %d %s, want 202", code, body)
	}
	code, body := postInstall(t, srv)
	if code != http.StatusConflict || string(body) != `{"error":"install already running"}` {
		t.Fatalf("second POST = %d %s, want 409 already-running envelope", code, body)
	}
	close(gate)
	if ok := waitFor(5*time.Second, func() bool { // REAL-TIME
		_, body := getRuntimes(t, srv)
		return bytes.Contains(body, []byte(`"installed":true`))
	}); !ok {
		t.Fatalf("gated install never completed")
	}
	if _, body := getRuntimes(t, srv); !bytes.Contains(body, []byte(`"running":false`)) {
		t.Errorf("GET after completion still reports running: %s", body)
	}
}

// No apps plugin in the tree: POST refuses with 404, GET still answers 200
// with the disk-derived (empty) snapshot.
func TestAppsRuntimeRoutes_NotFound(t *testing.T) {
	srv := setupRuntimeFixture(t)
	old := discoverPluginsFn
	discoverPluginsFn = func() ([]*plugins.ResolvedPlugin, error) { return nil, nil }
	t.Cleanup(func() { discoverPluginsFn = old })

	code, body := postInstall(t, srv)
	if code != http.StatusNotFound || string(body) != `{"error":"apps plugin not found"}` {
		t.Fatalf("POST = %d %s, want 404 no-apps envelope", code, body)
	}
	code, body = getRuntimes(t, srv)
	want := `{"connector":{"installed":false,"version":""},"install":{"running":false,"phase":"","progress":0,"error":""}}`
	if code != http.StatusOK || string(body) != want {
		t.Fatalf("GET = %d %s, want 200 %s", code, body, want)
	}
}

// A fresh daemon (no installer ever started) answers GET from disk without
// panicking — the never-started read path.
func TestAppsRuntimeRoutes_GetWithoutInstaller(t *testing.T) {
	srv := setupRuntimeFixture(t)

	code, body := getRuntimes(t, srv)
	want := `{"connector":{"installed":false,"version":""},"install":{"running":false,"phase":"","progress":0,"error":""}}`
	if code != http.StatusOK || string(body) != want {
		t.Fatalf("GET = %d %s, want 200 %s", code, body, want)
	}
}

// stubDiscovery replaces the discovery seam with a fixed list/error pair.
func stubDiscovery(t *testing.T, list []*plugins.ResolvedPlugin, err error) {
	t.Helper()
	old := discoverPluginsFn
	discoverPluginsFn = func() ([]*plugins.ResolvedPlugin, error) { return list, err }
	t.Cleanup(func() { discoverPluginsFn = old })
}

// stubInstallerError points the installer seam at a construction failure —
// both handlers must fail closed on the error, not dereference the nil
// installer the seam hands back.
func stubInstallerError(t *testing.T, err error) {
	t.Helper()
	old := newAppsRuntimeInstaller
	t.Cleanup(func() { newAppsRuntimeInstaller = old })
	newAppsRuntimeInstaller = func(*plugins.ServiceBinary) (*plugins.RuntimeInstaller, error) {
		return nil, err
	}
}

func runtimeAppsList(bin *plugins.ServiceBinary) []*plugins.ResolvedPlugin {
	return []*plugins.ResolvedPlugin{{
		Name:     "apps",
		Manifest: &plugins.PluginManifest{Services: map[string]*plugins.ServiceSpec{"oc": {Binary: bin}}},
	}}
}

// A discovery error poisons the result: the apps connector must read as
// absent even when discovery handed back a partial list alongside it.
func TestAppsRuntimeRoutes_DiscoveryErrorNotFound(t *testing.T) {
	srv := setupRuntimeFixture(t)
	bin := &plugins.ServiceBinary{Name: ocBinary, Version: ocVersion, URL: "https://fixture/open-connector-${OS}-${ARCH}${EXE}"}
	stubDiscovery(t, runtimeAppsList(bin), errors.New("discover failed"))
	stubInstallerError(t, errors.New("boom"))

	code, body := postInstall(t, srv)
	if code != http.StatusNotFound || string(body) != `{"error":"apps plugin not found"}` {
		t.Fatalf("POST = %d %s, want 404 no-apps envelope despite discovery error", code, body)
	}
}

// Only the apps plugin's own oc service may be picked: an impostor service on
// another plugin must lose, and a manifestless entry must be skipped rather
// than dereferenced.
func TestAppsOCBinary_SelectsAppsServiceOnly(t *testing.T) {
	otherBin := &plugins.ServiceBinary{Name: "other-connector", URL: "https://fixture/other"}
	appsBin := &plugins.ServiceBinary{Name: ocBinary, Version: ocVersion, URL: "https://fixture/apps"}
	stubDiscovery(t, append([]*plugins.ResolvedPlugin{
		{Name: "impostor", Manifest: &plugins.PluginManifest{Services: map[string]*plugins.ServiceSpec{"oc": {Binary: otherBin}}}},
		{Name: "bare", Manifest: nil},
	}, runtimeAppsList(appsBin)...), nil)

	if bin := appsOCBinary(); bin != appsBin {
		t.Fatalf("appsOCBinary = %+v, want the apps plugin's oc binary %+v", bin, appsBin)
	}
}

// GET with no live installer and a seam construction failure answers the
// empty snapshot — the never-started read path fails closed.
func TestAppsRuntimeRoutes_GetInstallerErrorEmptySnapshot(t *testing.T) {
	srv := setupRuntimeFixture(t)
	stubInstallerError(t, errors.New("boom"))

	code, body := getRuntimes(t, srv)
	want := `{"connector":{"installed":false,"version":""},"install":{"running":false,"phase":"","progress":0,"error":""}}`
	if code != http.StatusOK || string(body) != want {
		t.Fatalf("GET = %d %s, want 200 %s", code, body, want)
	}
}

// POST with a seam construction failure surfaces the wrapped error as a 500
// envelope instead of starting a nil installer.
func TestAppsRuntimeRoutes_InstallInstallerError(t *testing.T) {
	srv := setupRuntimeFixture(t)
	stubInstallerError(t, errors.New("boom"))

	code, body := postInstall(t, srv)
	if code != http.StatusInternalServerError || string(body) != `{"error":"installer: boom"}` {
		t.Fatalf("POST = %d %s, want 500 installer-error envelope", code, body)
	}
}

// A Start failure that is neither sentinel (here: no connector declared in
// the spec) must surface as 500 with the error text — falling through would
// register a dead installer as the running singleton under a 202.
func TestAppsRuntimeRoutes_InstallGenericStartError(t *testing.T) {
	srv := setupRuntimeFixture(t)
	old := newAppsRuntimeInstaller
	t.Cleanup(func() { newAppsRuntimeInstaller = old })
	newAppsRuntimeInstaller = func(*plugins.ServiceBinary) (*plugins.RuntimeInstaller, error) {
		return plugins.NewRuntimeInstaller(
			plugins.InstallSpec{Goos: "windows", Goarch: "amd64"},
			plugins.RuntimeDirs{Bin: t.TempDir()},
		), nil
	}

	code, body := postInstall(t, srv)
	want := `{"error":"plugins: runtime install: no connector declared in the apps manifest"}`
	if code != http.StatusInternalServerError || string(body) != want {
		t.Fatalf("POST = %d %s, want 500 %s", code, body, want)
	}
}

// Kills plugins_runtime.go:55 (expression/remove: the `p.Manifest == nil`
// conjunct): an apps entry without a manifest must be skipped — the conjunct
// guards the Services read, so a dropped one dereferences the nil manifest
// instead of falling through to the manifest-bearing apps entry after it.
func TestAppsOCBinary_SkipsManifestlessAppsEntry(t *testing.T) {
	appsBin := &plugins.ServiceBinary{Name: ocBinary, Version: ocVersion, URL: "https://fixture/apps"}
	stubDiscovery(t, []*plugins.ResolvedPlugin{
		{Name: "apps", Manifest: nil},
		{Name: "apps", Manifest: &plugins.PluginManifest{Services: map[string]*plugins.ServiceSpec{"oc": {Binary: appsBin}}}},
	}, nil)

	if bin := appsOCBinary(); bin != appsBin {
		t.Fatalf("appsOCBinary = %+v, want the manifest-bearing apps entry's binary %+v", bin, appsBin)
	}
}

// Kills plugins_runtime.go:58 (expression/remove: the `svc.Binary != nil`
// conjunct): an oc service declaring no binary must lose to the entry that
// declares one — without the conjunct the nil binary is returned as the
// connector spec and the install flow proceeds with it.
func TestAppsOCBinary_SkipsAppsServiceWithoutBinary(t *testing.T) {
	appsBin := &plugins.ServiceBinary{Name: ocBinary, Version: ocVersion, URL: "https://fixture/apps"}
	stubDiscovery(t, []*plugins.ResolvedPlugin{
		{Name: "apps", Manifest: &plugins.PluginManifest{Services: map[string]*plugins.ServiceSpec{"oc": {}}}},
		{Name: "apps", Manifest: &plugins.PluginManifest{Services: map[string]*plugins.ServiceSpec{"oc": {Binary: appsBin}}}},
	}, nil)

	if bin := appsOCBinary(); bin != appsBin {
		t.Fatalf("appsOCBinary = %+v, want the binary-bearing apps entry %+v", bin, appsBin)
	}
}

// Kills plugins_runtime.go:58 (expression/logical &&→|| and expression/remove:
// the `svc != nil` conjunct): an apps plugin whose Services map has no oc key
// resolves to a nil service spec — `||` or a dropped nil-check dereferences it
// instead of skipping the entry for the one that declares an oc binary.
func TestAppsOCBinary_SkipsAppsPluginWithoutOCService(t *testing.T) {
	appsBin := &plugins.ServiceBinary{Name: ocBinary, Version: ocVersion, URL: "https://fixture/apps"}
	stubDiscovery(t, []*plugins.ResolvedPlugin{
		{Name: "apps", Manifest: &plugins.PluginManifest{Services: map[string]*plugins.ServiceSpec{"not-oc": {Binary: appsBin}}}},
		{Name: "apps", Manifest: &plugins.PluginManifest{Services: map[string]*plugins.ServiceSpec{"oc": {Binary: appsBin}}}},
	}, nil)

	if bin := appsOCBinary(); bin != appsBin {
		t.Fatalf("appsOCBinary = %+v, want the entry declaring an oc binary %+v", bin, appsBin)
	}
}

// Kills plugins_runtime.go:34 (composite/field-clear: the default seam's
// spec.OC), :39 (dirs.Bin) and :80 (statement/return: the disk snapshot
// replaced by the zero value): with no installer singleton a GET answers
// purely from disk through the un-swapped default seam, so the connector
// files the seam's derived Bin path points at must surface as installed.
// Also pins :84 (Cache-Control on the GET envelope).
func TestAppsRuntimeRoutes_DefaultSeamDiskSnapshot(t *testing.T) {
	srv := setupRuntimeFixture(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(home, ".gbot", "bin")
	exeFile := ocBinary
	if runtime.GOOS == "windows" {
		exeFile += ".exe"
	}
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, exeFile), fixtureConnector, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, ocBinary+".version"), []byte(ocVersion+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resp, body := getRuntimesFull(t, srv)
	want := `{"connector":{"installed":true,"version":"` + ocVersion + `"},"install":{"running":false,"phase":"","progress":0,"error":""}}`
	if resp.StatusCode != http.StatusOK || string(body) != want {
		t.Fatalf("GET = %d %s, want 200 %s", resp.StatusCode, body, want)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("GET Cache-Control = %q, want no-store", got)
	}
}

// Kills plugins_runtime.go:34 (composite/field-clear: the default seam's
// spec.Goos/spec.Goarch), :40 (dirs.Cache) and :117 (Cache-Control on the
// 202): the seam's cache paths derive from the packaging cache dir, so a
// pre-seeded package cache must complete the install offline — a cleared
// cache dir dies at mkdir, and a wrong platform in the spec misses the
// seeded cache file and its sums line.
func TestAppsRuntimeRoutes_DefaultSeamInstallsFromPackageCache(t *testing.T) {
	srv := setupRuntimeFixture(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(home, ".gbot", "cache", "package")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	// The installer's cache names mirror pkg/plugins' unexported assetArch and
	// exeSuffix mappers (<name>-<goos>-<release-arch><exe-suffix>); the sums
	// line must carry the expanded asset URL's base name to verify.
	arch := runtime.GOARCH
	switch arch {
	case "amd64":
		arch = "x64"
	case "386":
		arch = "x86"
	}
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	asset := ocBinary + "-" + runtime.GOOS + "-" + arch + suffix
	if err := os.WriteFile(filepath.Join(cache, asset), fixtureConnector, 0o644); err != nil {
		t.Fatal(err)
	}
	sums := sha256HexOf(fixtureConnector) + "  " + asset + "\n"
	if err := os.WriteFile(filepath.Join(cache, ocBinary+"-SHA256SUMS"), []byte(sums), 0o644); err != nil {
		t.Fatal(err)
	}

	resp, body := postInstallFull(t, srv)
	if resp.StatusCode != http.StatusAccepted || string(body) != `{"ok":true}` {
		t.Fatalf("POST install = %d %s, want 202 {\"ok\":true}", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("POST Cache-Control = %q, want no-store", got)
	}

	if ok := waitFor(5*time.Second, func() bool { // REAL-TIME: async install has no completion push
		_, b := getRuntimes(t, srv)
		return bytes.Contains(b, []byte(`"installed":true`))
	}); !ok {
		t.Fatalf("cached install never completed")
	}
	_, body = getRuntimesFull(t, srv)
	want := `{"connector":{"installed":true,"version":"` + ocVersion + `"},"install":{"running":false,"phase":"configure","progress":1,"error":""}}`
	if string(body) != want {
		t.Fatalf("GET body = %s, want %s", body, want)
	}
	staged, err := os.ReadFile(filepath.Join(home, ".gbot", "bin", ocBinary+suffix))
	if err != nil {
		t.Fatalf("read staged connector: %v", err)
	}
	if !bytes.Equal(staged, fixtureConnector) {
		t.Fatalf("staged connector = %q, want the fixture bytes", staged)
	}
}

// Kills plugins_runtime.go:95 (statement/defer-remove): hoisting the unlock
// releases the mutex before the handler's critical section (installer
// construction under it) runs, and dropping the unlock entirely wedges every
// later snapshot read. TryLock while the handler is parked inside its
// critical section must fail, and after the 202 it must succeed.
func TestAppsRuntimeRoutes_InstallHoldsMutexAcrossStart(t *testing.T) {
	srv := setupRuntimeFixture(t)
	bin := &plugins.ServiceBinary{Name: ocBinary, Version: ocVersion, URL: "https://fixture/open-connector-${OS}-${ARCH}${EXE}"}
	stubDiscovery(t, runtimeAppsList(bin), nil)

	entered := make(chan struct{})
	release := make(chan struct{})
	old := newAppsRuntimeInstaller
	t.Cleanup(func() { newAppsRuntimeInstaller = old })
	newAppsRuntimeInstaller = func(*plugins.ServiceBinary) (*plugins.RuntimeInstaller, error) {
		close(entered)
		<-release
		// An empty Cache makes the started install die at mkdir offline —
		// the flow's outcome below is not what this test asserts.
		return plugins.NewRuntimeInstaller(
			plugins.InstallSpec{Goos: "windows", Goarch: "amd64", OC: bin},
			plugins.RuntimeDirs{Bin: t.TempDir()},
		), nil
	}

	type postResult struct {
		code int
		body string
	}
	result := make(chan postResult, 1)
	go func() {
		resp, err := http.Post(srv.URL+"/api/plugins/apps/runtimes/install", "application/json", nil)
		if err != nil {
			result <- postResult{code: 0}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			result <- postResult{code: resp.StatusCode}
			return
		}
		result <- postResult{code: resp.StatusCode, body: string(body)}
	}()

	<-entered
	if appsRuntimeMu.TryLock() {
		appsRuntimeMu.Unlock()
		t.Error("install handler's critical section ran without appsRuntimeMu held")
	}
	close(release)
	res := <-result
	if res.code != http.StatusAccepted || res.body != `{"ok":true}` {
		t.Fatalf("POST install = %d %s, want 202 {\"ok\":true}", res.code, res.body)
	}
	if !appsRuntimeMu.TryLock() {
		t.Fatal("install handler returned without releasing appsRuntimeMu")
	}
	appsRuntimeMu.Unlock()
}
