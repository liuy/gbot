package wui

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/liuy/gbot/pkg/plugins"
)

const (
	ocBinary  = "open-connector"
	ocVersion = "v1.11.0"
	ocService = `"binary":{"name":"` + ocBinary + `","version":"` + ocVersion + `","url":"https://x/open-connector-${OS}-${ARCH}${EXE}","sha256sums":"https://x/SHA256SUMS"},"health":"/health"`
)

// setupPluginSettingsFixture points HOME at a temp dir, lays out `apps`
// (description, one skill, one repl harness, one service) and `terminal`
// (bare manifest with a description) under $HOME/.gbot/plugins — the dir
// both discovery and the PUT's marker root resolve to — and serves the
// plugin settings routes with stateFn.
func setupPluginSettingsFixture(t *testing.T, stateFn ServiceStateFn) *httptest.Server {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	dir, err := plugins.PluginsDir()
	if err != nil {
		t.Fatalf("PluginsDir: %v", err)
	}
	old := discoverPluginsFn
	discoverPluginsFn = func() ([]*plugins.ResolvedPlugin, error) {
		return plugins.DiscoverPluginsFromDir(dir)
	}
	t.Cleanup(func() { discoverPluginsFn = old })

	writeFixturePlugin(t, dir, "apps", map[string]string{
		"plugin.json":                `{"name":"apps","version":"0.3.0","description":"Open Connector app gateway: search, inspect and run connected SaaS actions","skills":"./skills/","repls":"./repls/","services":{"oc":{` + ocService + `}}}`,
		"skills/automation/SKILL.md": "---\nname: automation\ndescription: Operate connected SaaS apps\n---\nbody\n",
		"repls/harness.js":           "globalThis.apps = {\n  search(q) { return q },\n  guide(a) { return a },\n}\n",
	})
	writeFixturePlugin(t, dir, "terminal", map[string]string{
		"plugin.json": `{"name":"terminal","version":"0.1.0","description":"Interactive local bash sessions in the wui (xterm.js over host.spawn)"}`,
	})

	mux := http.NewServeMux()
	RegisterPluginSettingsRoutes(mux, stateFn)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// writeFixturePlugin lays out dir/<name> with the given relPath → content files.
func writeFixturePlugin(t *testing.T, dir, name string, files map[string]string) {
	t.Helper()
	root := filepath.Join(dir, name)
	for rel, content := range files {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
}

// readyOcOnly fakes Manager.State: apps/oc is ready on a published loopback
// port, everything else is untracked.
func readyOcOnly(_, id string) (plugins.ServiceState, bool) {
	if id == "oc" {
		return plugins.ServiceState{ID: "oc", State: "ready", HostPort: 34567}, true
	}
	return plugins.ServiceState{}, false
}

func getPluginSettings(t *testing.T, srv *httptest.Server) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.Get(srv.URL + "/api/settings/plugins")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

func decodePlugins(t *testing.T, body []byte) []pluginSettingsWire {
	t.Helper()
	var env struct {
		Plugins []pluginSettingsWire `json:"plugins"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return env.Plugins
}

func putPlugin(t *testing.T, srv *httptest.Server, path, body string) (*http.Response, []byte) {
	t.Helper()
	// NewRequest keeps the raw escaped path (a%2Fb, %2e%2e) so the mux sees
	// exactly what a client would send.
	req, err := http.NewRequest(http.MethodPut, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, got
}

// markerPath is where the PUT must land the plugin's marker: PluginsDir()
// under the test's HOME, the same root the handler resolves.
func markerPath(t *testing.T, name string) string {
	t.Helper()
	root, err := plugins.PluginsDir()
	if err != nil {
		t.Fatalf("PluginsDir: %v", err)
	}
	return plugins.DisabledMarkerPath(root, name)
}

// writeMarker plants a disabled marker the way a user (or the PUT) would.
func writeMarker(t *testing.T, name string) {
	t.Helper()
	marker := markerPath(t, name)
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPluginSettingsGet_ShapeEnabledAndState(t *testing.T) {
	srv := setupPluginSettingsFixture(t, readyOcOnly)
	writeMarker(t, "terminal")

	resp, body := getPluginSettings(t, srv)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	// Raw shape first: an empty section must serialize as [], never null.
	var raw struct {
		Plugins []map[string]json.RawMessage `json:"plugins"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw.Plugins) != 2 {
		t.Fatalf("plugins = %d, want 2", len(raw.Plugins))
	}
	for _, want := range []string{"skills", "agents", "hooks", "replHelpers", "services"} {
		if got := string(raw.Plugins[1][want]); got != "[]" {
			t.Errorf("terminal.%s = %s, want []", want, got)
		}
	}

	got := decodePlugins(t, body)
	if len(got) != 2 {
		t.Fatalf("plugins = %d, want 2", len(got))
	}
	if got[0].Name != "apps" || got[1].Name != "terminal" {
		t.Errorf("order = %s, %s; want apps, terminal", got[0].Name, got[1].Name)
	}
	apps, term := got[0], got[1]
	if apps.DisplayName != "Apps" || apps.Version != "0.3.0" {
		t.Errorf("apps displayName/version = %q/%q", apps.DisplayName, apps.Version)
	}
	if apps.Description != "Open Connector app gateway: search, inspect and run connected SaaS actions" {
		t.Errorf("apps description = %q", apps.Description)
	}
	if !apps.Enabled {
		t.Error("apps.Enabled = false, want true (no marker)")
	}
	if term.Enabled {
		t.Error("terminal.Enabled = true, want false (marker present)")
	}
	if want := []pluginServiceWire{{ID: "oc", Binary: ocBinary, Version: ocVersion, State: "ready", HostPort: 34567}}; !reflect.DeepEqual(apps.Services, want) {
		t.Errorf("apps.Services = %+v, want %+v", apps.Services, want)
	}
	if want := []string{"search", "guide"}; !reflect.DeepEqual(apps.ReplHelpers, want) {
		t.Errorf("apps.ReplHelpers = %v, want %v", apps.ReplHelpers, want)
	}
	if len(apps.Skills) != 1 || apps.Skills[0].Name != "automation" || apps.Skills[0].Description != "Operate connected SaaS apps" {
		t.Errorf("apps.Skills = %+v", apps.Skills)
	}
	if term.Services == nil || len(term.Services) != 0 {
		t.Errorf("terminal.Services = %v, want empty non-nil", term.Services)
	}
	for i, p := range got {
		if p.Skills == nil || p.Agents == nil || p.Hooks == nil || p.ReplHelpers == nil || p.Services == nil {
			t.Errorf("plugins[%d] has a nil slice: %+v", i, p)
		}
	}
}

// sha256Prefix8 is the exact fingerprint uiHashOf must produce: sha256
// truncated to the first 8 hex chars.
func sha256Prefix8(t *testing.T, s string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

// The settings payload's uiHash is the lazy update check's disk truth: exact
// sha256 prefix of the declared ui file, recomputed per request so an edit
// between two GETs is visible, and "" for a plugin without a ui declaration.
func TestPluginSettingsGet_UiHashTracksFileContent(t *testing.T) {
	srv := setupPluginSettingsFixture(t, nil)
	dir, err := plugins.PluginsDir()
	if err != nil {
		t.Fatalf("PluginsDir: %v", err)
	}
	appsDir := filepath.Join(dir, "apps")
	// The shared fixture's apps manifest declares no ui; this test owns the
	// declaration, so the rewrite cannot disturb the other GET shapes.
	manifest := `{"name":"apps","version":"0.3.0","description":"x","ui":"./ui.js"}`
	if err := os.WriteFile(filepath.Join(appsDir, "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	uiPath := filepath.Join(appsDir, "ui.js")
	v1 := "export function mount(c) { c.textContent = 'v1' }"
	if err := os.WriteFile(uiPath, []byte(v1), 0o644); err != nil {
		t.Fatal(err)
	}

	_, body := getPluginSettings(t, srv)
	pluginsWire := decodePlugins(t, body)
	if len(pluginsWire) != 2 {
		t.Fatalf("plugins = %d, want 2", len(pluginsWire))
	}
	if pluginsWire[0].Name != "apps" || pluginsWire[1].Name != "terminal" {
		t.Fatalf("order = %s, %s; want apps, terminal", pluginsWire[0].Name, pluginsWire[1].Name)
	}
	if got := pluginsWire[0].UIHash; got != sha256Prefix8(t, v1) {
		t.Errorf("apps.UIHash = %q, want the sha256 8-hex prefix of ui.js", got)
	}
	if got := pluginsWire[1].UIHash; got != "" {
		t.Errorf("terminal.UIHash = %q, want \"\" (no ui declaration)", got)
	}

	// The whole point: the hash must move when the file moves — a cached
	// value would freeze the staleness the badge exists to expose.
	v2 := v1 + "\n// live edit"
	if err := os.WriteFile(uiPath, []byte(v2), 0o644); err != nil {
		t.Fatal(err)
	}
	_, body = getPluginSettings(t, srv)
	apps := decodePlugins(t, body)[0]
	if apps.UIHash != sha256Prefix8(t, v2) {
		t.Errorf("apps.UIHash after edit = %q, want %q (per-request recompute)", apps.UIHash, sha256Prefix8(t, v2))
	}
	if apps.UIHash == sha256Prefix8(t, v1) {
		t.Errorf("apps.UIHash did not change after the ui.js edit: %q", apps.UIHash)
	}
}

func TestPluginSettingsGet_NilStateFn(t *testing.T) {
	srv := setupPluginSettingsFixture(t, nil)

	resp, body := getPluginSettings(t, srv)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	apps := decodePlugins(t, body)[0]
	if want := []pluginServiceWire{{ID: "oc", Binary: ocBinary, Version: ocVersion}}; !reflect.DeepEqual(apps.Services, want) {
		t.Errorf("apps.Services = %+v, want %+v", apps.Services, want)
	}
	if strings.Contains(string(body), `"hostPort"`) {
		t.Errorf("body carries hostPort for an untracked service: %s", body)
	}
}

func TestPluginSettingsGet_StartingStatePassesThrough(t *testing.T) {
	srv := setupPluginSettingsFixture(t, func(_, id string) (plugins.ServiceState, bool) {
		return plugins.ServiceState{ID: id, State: "starting"}, true
	})

	_, body := getPluginSettings(t, srv)
	apps := decodePlugins(t, body)[0]
	if want := []pluginServiceWire{{ID: "oc", Binary: ocBinary, Version: ocVersion, State: "starting"}}; !reflect.DeepEqual(apps.Services, want) {
		t.Errorf("apps.Services = %+v, want %+v", apps.Services, want)
	}
	if strings.Contains(string(body), `"hostPort"`) {
		t.Errorf("body carries hostPort without a port: %s", body)
	}
}

// The container shape rides the same wire: an image service reports its image
// (empty binary/version) and the compose-era states pass through verbatim.
func TestPluginSettingsGet_ImageServiceAndComposeStates(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir, err := plugins.PluginsDir()
	if err != nil {
		t.Fatalf("PluginsDir: %v", err)
	}
	writeFixturePlugin(t, dir, "containers", map[string]string{
		"plugin.json": `{"name":"containers","version":"0.1.0","services":{"oc":{"image":"ghcr.io/oomol-lab/open-connector:v1.11.0","volume":{"from":"${GBOT_PLUGIN_DATA}/oc-data","to":"/app/data"},"ports":[{"container":3000,"hostIp":"127.0.0.1"}]}}}`,
	})
	mux := http.NewServeMux()
	RegisterPluginSettingsRoutes(mux, func(_, id string) (plugins.ServiceState, bool) {
		if id != "oc" {
			return plugins.ServiceState{}, false
		}
		return plugins.ServiceState{ID: id, State: "no-docker", Error: "Cannot connect to the Docker daemon"}, true
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, body := getPluginSettings(t, srv)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var containers *pluginSettingsWire
	for _, p := range decodePlugins(t, body) {
		if p.Name == "containers" {
			containers = &p
			break
		}
	}
	if containers == nil {
		t.Fatalf("containers plugin missing from %s", body)
	}
	want := []pluginServiceWire{{ID: "oc", Image: "ghcr.io/oomol-lab/open-connector:v1.11.0", State: "no-docker"}}
	if !reflect.DeepEqual(containers.Services, want) {
		t.Errorf("containers.Services = %+v, want %+v", containers.Services, want)
	}
}

func TestPluginSettingsGet_ScanFailure(t *testing.T) {
	old := discoverPluginsFn
	discoverPluginsFn = func() ([]*plugins.ResolvedPlugin, error) {
		return nil, errors.New("scan boom")
	}
	t.Cleanup(func() { discoverPluginsFn = old })

	mux := http.NewServeMux()
	RegisterPluginSettingsRoutes(mux, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/api/settings/plugins")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	// http.Error's exact header; the SPA catch-all would answer text/html.
	if got := resp.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q, want text/plain; charset=utf-8", got)
	}
	if string(body) != "plugin scan failed\n" {
		t.Errorf("body = %q, want %q", body, "plugin scan failed\n")
	}
}

// The whole state machine is one file: PUT false creates an empty 0644 marker
// (and the 0755 .disabled dir on first use), the GET reads it back as
// enabled=false, PUT true removes it and the GET reads enabled again. The
// second PUT goes through findPluginByName while the plugin is disabled —
// the whitelist is discovery-based, so a disabled plugin stays reachable.
func TestPluginSettingsPut_RoundTrip(t *testing.T) {
	srv := setupPluginSettingsFixture(t, nil)

	resp, body := putPlugin(t, srv, "/api/settings/plugins/apps", `{"enabled":false}`)
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("disable = %d %s, want 200 {\"ok\":true}", resp.StatusCode, body)
	}
	marker := markerPath(t, "apps")
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("marker after disable: %v", err)
	}
	if len(data) != 0 {
		t.Errorf("marker = %q, want empty (only its presence matters)", data)
	}
	if info, err := os.Stat(marker); err != nil {
		t.Fatal(err)
	} else if got := info.Mode().Perm(); got != 0o644 {
		t.Errorf("marker mode = %o, want 644", got)
	}
	if info, err := os.Stat(filepath.Dir(marker)); err != nil {
		t.Fatal(err)
	} else if got := info.Mode().Perm(); got != 0o755 {
		t.Errorf(".disabled mode = %o, want 755", got)
	}
	if _, body := getPluginSettings(t, srv); decodePlugins(t, body)[0].Enabled {
		t.Error("GET still reports apps enabled after PUT false")
	}

	resp, body = putPlugin(t, srv, "/api/settings/plugins/apps", `{"enabled":true}`)
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("enable = %d %s, want 200 {\"ok\":true}", resp.StatusCode, body)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("marker still present after PUT true, stat err = %v", err)
	}
	if _, body := getPluginSettings(t, srv); !decodePlugins(t, body)[0].Enabled {
		t.Error("GET still reports apps disabled after PUT true")
	}
	// The marker is the only representation: settings.json is never touched.
	if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), ".gbot", "settings.json")); !os.IsNotExist(err) {
		t.Errorf("settings.json must not be written by a plugin flip, stat err = %v", err)
	}
}

// PUT true without a marker is the already-enabled state: success, nothing
// created, no .disabled dir.
func TestPluginSettingsPut_EnableWithoutMarkerIsNoop(t *testing.T) {
	srv := setupPluginSettingsFixture(t, nil)

	resp, body := putPlugin(t, srv, "/api/settings/plugins/terminal", `{"enabled":true}`)
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("enable = %d %s, want 200 {\"ok\":true}", resp.StatusCode, body)
	}
	if _, err := os.Stat(filepath.Dir(markerPath(t, "terminal"))); !os.IsNotExist(err) {
		t.Errorf("a no-op enable must not create .disabled, stat err = %v", err)
	}
}

func TestPluginSettingsPut_UnknownOrUnsafeName(t *testing.T) {
	srv := setupPluginSettingsFixture(t, nil)

	for _, path := range []string{"/api/settings/plugins/missing", "/api/settings/plugins/a%2Fb", "/api/settings/plugins/%2e%2e"} {
		resp, body := putPlugin(t, srv, path, `{"enabled":false}`)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("PUT %s = %d, want 404", path, resp.StatusCode)
		}
		if string(body) != `{"error":"unknown plugin"}` {
			t.Errorf("PUT %s body = %q, want the unknown-plugin envelope", path, body)
		}
	}
	if _, err := os.Stat(filepath.Dir(markerPath(t, "apps"))); !os.IsNotExist(err) {
		t.Errorf("a rejected PUT must not create .disabled, stat err = %v", err)
	}
}

func TestFindPluginByName_DotSegments(t *testing.T) {
	setupPluginSettingsFixture(t, nil)
	for _, name := range []string{".", ".."} {
		if _, ok := findPluginByName(name); ok {
			t.Errorf("findPluginByName(%q) accepted, want the not-in-list fallthrough to reject it", name)
		}
	}
}

func TestPluginSettingsPut_BadBody(t *testing.T) {
	srv := setupPluginSettingsFixture(t, nil)
	for _, body := range []string{`{}`, `not json`, `{"enabled":"yes"}`} {
		resp, got := putPlugin(t, srv, "/api/settings/plugins/apps", body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("PUT %s = %d, want 400", body, resp.StatusCode)
		}
		if string(got) != `{"error":"invalid body: enabled (bool) is required"}` {
			t.Errorf("PUT %s body = %q, want the invalid-body envelope", body, got)
		}
	}
	if _, err := os.Stat(filepath.Dir(markerPath(t, "apps"))); !os.IsNotExist(err) {
		t.Errorf("a rejected body must not create .disabled, stat err = %v", err)
	}
}

// A .disabled path that is a regular file makes MkdirAll fail: the disable
// is refused and the error names the step.
func TestPluginSettingsPut_DisableFailure(t *testing.T) {
	srv := setupPluginSettingsFixture(t, nil)
	if err := os.WriteFile(filepath.Dir(markerPath(t, "apps")), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	resp, body := putPlugin(t, srv, "/api/settings/plugins/apps", `{"enabled":false}`)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	var got struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if !strings.HasPrefix(got.Error, "disable: ") {
		t.Errorf("error = %q, want the disable: prefix", got.Error)
	}
	if !strings.Contains(got.Error, "not a directory") {
		t.Errorf("error = %q, want the mkdir failure (ENOTDIR) surfaced", got.Error)
	}
	// MkdirAll's own failure names the mkdir: the marker write must never be
	// reached against a .disabled that is a file.
	if !strings.Contains(got.Error, "mkdir ") {
		t.Errorf("error = %q, want MkdirAll's failure, not the marker write's", got.Error)
	}
}

// A marker that is a non-empty directory cannot be removed: the enable is
// refused and the error names the step.
func TestPluginSettingsPut_EnableFailure(t *testing.T) {
	srv := setupPluginSettingsFixture(t, nil)
	marker := markerPath(t, "apps")
	if err := os.MkdirAll(filepath.Join(marker, "occupied"), 0o755); err != nil {
		t.Fatal(err)
	}

	resp, body := putPlugin(t, srv, "/api/settings/plugins/apps", `{"enabled":true}`)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	var got struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if !strings.HasPrefix(got.Error, "enable: ") {
		t.Errorf("error = %q, want the enable: prefix", got.Error)
	}
	if !strings.Contains(got.Error, "directory not empty") {
		t.Errorf("error = %q, want the remove failure (ENOTEMPTY) surfaced", got.Error)
	}
}

// Without a resolvable HOME there is no plugins root to write beside: the
// PUT refuses before touching anything.
func TestPluginSettingsPut_PluginsDirFailure(t *testing.T) {
	srv := setupPluginSettingsFixture(t, nil)
	t.Setenv("HOME", "")

	resp, body := putPlugin(t, srv, "/api/settings/plugins/apps", `{"enabled":false}`)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	var got struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if !strings.HasPrefix(got.Error, "plugins dir: ") {
		t.Errorf("error = %q, want the plugins dir: prefix", got.Error)
	}
	if !strings.Contains(got.Error, "home dir") {
		t.Errorf("error = %q, want PluginsDir's home-dir failure surfaced", got.Error)
	}
}
