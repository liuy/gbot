package wui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liuy/gbot/pkg/plugins"
)

// setupConfigRouteFixture points HOME at a temp dir, lays out one "speech"
// plugin under $HOME/.gbot/plugins (the dir both discovery and
// PluginDataDir resolve to) and serves the plugin routes on it.
func setupConfigRouteFixture(t *testing.T) *httptest.Server {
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
	writeFixturePlugin(t, dir, "speech", map[string]string{
		"plugin.json": `{"name":"speech","version":"0.1.0","description":"speech.cpp serve manager","ui":"./ui.js","protocol":"./protocol.js"}`,
	})

	mux := http.NewServeMux()
	RegisterPluginRoutes(mux, nil, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// configPath is where a PUT must land the config: PluginDataDir("speech")
// under the test's HOME, the same root the handler and the load path resolve.
func configPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(plugins.PluginDataDir("speech"), "config.json")
}

func putConfig(t *testing.T, srv *httptest.Server, path, body string) (*http.Response, []byte) {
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

// A round trip must write exactly what was sent — the file is the source the
// next daemon load reads, so a mangled key or a lost byte would resurface as
// a plugin that starts with someone else's config.
func TestPluginConfigPutRoundTrip(t *testing.T) {
	srv := setupConfigRouteFixture(t)
	sent := `{"model":"qwen3-asr-0.6b","port":8123}`
	resp, body := putConfig(t, srv, "/api/plugins/speech/config", sent)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if string(body) != `{"ok":true}` {
		t.Fatalf("body = %q, want ok envelope", body)
	}
	data, err := os.ReadFile(configPath(t))
	if err != nil {
		t.Fatalf("read config.json: %v", err)
	}
	// Stored byte-for-byte: the exact body the client validated is what the
	// next load reads back.
	if string(data) != sent {
		t.Fatalf("written config = %q, want the sent bytes %q", data, sent)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("written config is not JSON: %v (%s)", err, data)
	}
	if len(got) != 2 || got["model"] != "qwen3-asr-0.6b" || got["port"] != float64(8123) {
		t.Fatalf("written config = %v, want %s", got, sent)
	}
	info, err := os.Stat(configPath(t))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("config.json perm = %o, want 600", info.Mode().Perm())
	}
	// The data dir itself is created by the PUT: its mode is the API's
	// contract (the load path and the settings page stat it too).
	dirInfo, err := os.Stat(plugins.PluginDataDir("speech"))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o755 {
		t.Errorf("data dir perm = %o, want 755", dirInfo.Mode().Perm())
	}
	// The atomic write's temp name must not linger: a stale .tmp would tell
	// the next reader a write is still in flight.
	if _, err := os.Stat(filepath.Join(plugins.PluginDataDir("speech"), ".config.json.tmp")); !os.IsNotExist(err) {
		t.Errorf(".config.json.tmp stat err = %v, want not-exist", err)
	}
}

func TestPluginConfigPutUnknownPlugin(t *testing.T) {
	srv := setupConfigRouteFixture(t)
	for _, path := range []string{"/api/plugins/nosuch/config", "/api/plugins/a%2Fb/config", "/api/plugins/%2e%2e/config"} {
		resp, body := putConfig(t, srv, path, `{"port":1}`)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("PUT %s = %d, want 404", path, resp.StatusCode)
		}
		if string(body) != `{"error":"unknown plugin"}` {
			t.Errorf("PUT %s body = %q, want the unknown-plugin envelope", path, body)
		}
	}
	// A rejected PUT must not create the data dir: an unknown plugin has no
	// data dir to write into.
	if _, err := os.Stat(plugins.PluginDataDir("nosuch")); !os.IsNotExist(err) {
		t.Errorf("rejected PUT created a data dir, stat err = %v", err)
	}
}

// An unparseable body, a non-object body, and no body at all are the same
// mistake: nothing is written, the client is told what a config must be.
func TestPluginConfigPutRejectsBadBodies(t *testing.T) {
	srv := setupConfigRouteFixture(t)
	for _, body := range []string{`{"model":`, `[1,2]`, `42`, `null`, ``} {
		resp, got := putConfig(t, srv, "/api/plugins/speech/config", body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("PUT %q = %d, want 400", body, resp.StatusCode)
		}
		if !strings.Contains(string(got), "JSON object required") {
			t.Errorf("PUT %q body = %q, want the object-required message", body, got)
		}
		if _, err := os.Stat(configPath(t)); !os.IsNotExist(err) {
			t.Errorf("PUT %q wrote a config anyway", body)
		}
	}
}

// One byte past the 1 MiB ceiling the load path enforces: the read fails
// before any allocation or write, so the body never lands anywhere.
func TestPluginConfigPutRejectsOversizeBody(t *testing.T) {
	srv := setupConfigRouteFixture(t)
	big := `{"pad":"` + strings.Repeat("x", plugins.MaxPluginConfigBytes) + `"}`
	resp, body := putConfig(t, srv, "/api/plugins/speech/config", big)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
	if !strings.Contains(string(body), "1 MiB") {
		t.Errorf("body = %q, want the limit named", body)
	}
	if _, err := os.Stat(configPath(t)); !os.IsNotExist(err) {
		t.Error("an oversize PUT wrote a config")
	}
}

// An unwritable data dir is a 500 naming the failure, not a 200 that silently
// dropped the user's config on the floor.
func TestPluginConfigPutWriteFailure(t *testing.T) {
	srv := setupConfigRouteFixture(t)
	if _, body := putConfig(t, srv, "/api/plugins/speech/config", `{"port":1}`); string(body) != `{"ok":true}` {
		t.Fatalf("setup PUT body = %q, want ok", body)
	}
	dir := plugins.PluginDataDir("speech")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	resp, body := putConfig(t, srv, "/api/plugins/speech/config", `{"port":2}`)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	if !strings.Contains(string(body), "write config") {
		t.Errorf("body = %q, want the write-config error", body)
	}
	// The failed write must leave the previous config intact — this is the
	// one file whose loss the next daemon load would silently bless.
	data, err := os.ReadFile(configPath(t))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"port":1`) {
		t.Errorf("config after failed write = %s, want the previous one", data)
	}
}

// A data dir path occupied by a file (not a directory) is the MkdirAll
// failure: 500 naming the data dir, and nothing written anywhere.
func TestPluginConfigPutDataDirNotADirectory(t *testing.T) {
	srv := setupConfigRouteFixture(t)
	dir := plugins.PluginDataDir("speech")
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("occupied"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, body := putConfig(t, srv, "/api/plugins/speech/config", `{"port":1}`)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	if !strings.Contains(string(body), "data dir") {
		t.Errorf("body = %q, want the data-dir error", body)
	}
	got, err := os.ReadFile(dir)
	if err != nil || string(got) != "occupied" {
		t.Errorf("the file at the data dir path = %q (%v), want untouched", got, err)
	}
}
