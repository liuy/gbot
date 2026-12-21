package wui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/liuy/gbot/pkg/plugins"
)

// stubControl records the Restart/StopService calls the config route queues.
// The calls array carries "restart speech/speech" style entries, so a test
// asserts the exact sequence, not just a count.
type stubControl struct {
	mu    sync.Mutex
	calls []string
	err   error // the next Restart/StopService returns this, once
}

func (s *stubControl) Restart(plugin, id string) error {
	return s.record("restart " + plugin + "/" + id)
}

func (s *stubControl) StopService(plugin, id string) error {
	return s.record("stop " + plugin + "/" + id)
}

func (s *stubControl) record(call string) error {
	s.mu.Lock()
	s.calls = append(s.calls, call)
	err := s.err
	s.err = nil
	s.mu.Unlock()
	return err
}

func (s *stubControl) got() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

// argsPath is where the route must write the args file: beside config.json
// in the plugin data dir, the file the Manager's argsFile reader opens.
func argsPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(plugins.PluginDataDir("speech"), plugins.ServiceArgsFileName)
}

// setupArgsRouteFixture is the config route fixture with the speech manifest
// declaring its argsFile service, so the PUT has a service to apply to. The
// parameter is the interface type on purpose: a literal nil must stay an
// untyped nil interface, or the route's `services == nil` guard misses it.
func setupArgsRouteFixture(t *testing.T, ctrl ServiceControl) *httptest.Server {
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
		"plugin.json": `{"name":"speech","version":"0.1.0","protocol":"./protocol.js","services":{"speech":{"binary":{"name":"speech","version":"0.20.0"},"argsFile":true,"health":"/health"}}}`,
	})
	mux := http.NewServeMux()
	RegisterPluginRoutes(mux, nil, ctrl)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func putBody(t *testing.T, srv *httptest.Server, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, srv.URL+"/api/plugins/speech/config", strings.NewReader(body))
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
	return resp.StatusCode, string(got)
}

// The PUT with a model writes the exact args lines and queues the restart:
// the file is what the Manager's next spawn runs, so its content is the
// contract, line for line.
func TestPluginConfigPutWritesArgsAndRestarts(t *testing.T) {
	ctrl := &stubControl{}
	srv := setupArgsRouteFixture(t, ctrl)
	status, body := putBody(t, srv, `{"model":"qwen3-asr-0.6b","backend":"cuda","device":1,"port":8123,"host":"0.0.0.0","noiseRemoval":true}`)
	if status != http.StatusOK || body != `{"ok":true}` {
		t.Fatalf("PUT = %d %q, want 200 ok", status, body)
	}
	data, err := os.ReadFile(argsPath(t))
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	want := "serve\n--host\n0.0.0.0\n--port\n8123\n--device\nCUDA1\nqwen3-asr-0.6b\nsilero-vad\nre-use\n"
	if string(data) != want {
		t.Fatalf("args file = %q, want %q", data, want)
	}
	if calls := ctrl.got(); len(calls) != 1 || calls[0] != "restart speech/speech" {
		t.Fatalf("control calls = %v, want exactly [restart speech/speech]", calls)
	}
}

// The defaults must match the module's normalizeConfig: an empty config
// means the default serve line, not a missing file.
func TestPluginConfigPutArgsDefaults(t *testing.T) {
	ctrl := &stubControl{}
	srv := setupArgsRouteFixture(t, ctrl)
	if status, _ := putBody(t, srv, `{"model":"qwen3-asr-0.6b","skipSilence":false,"port":"bad","device":-2}`); status != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200", status)
	}
	data, err := os.ReadFile(argsPath(t))
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	want := "serve\n--host\n127.0.0.1\n--port\n8084\nqwen3-asr-0.6b\n"
	if string(data) != want {
		t.Fatalf("args file = %q, want %q (defaults: host/port, auto has no --device, both switches off)", data, want)
	}
	if calls := ctrl.got(); len(calls) != 1 || calls[0] != "restart speech/speech" {
		t.Fatalf("control calls = %v, want [restart speech/speech]", calls)
	}
}

// The settings' stt entry carries the display form (Qwen3-ASR-1.7B) while the
// args file must carry the catalog's lower-case name — a display-form line
// aborts the serve at startup (real incident), so the route normalizes it.
func TestPluginConfigPutNormalizesModelCase(t *testing.T) {
	ctrl := &stubControl{}
	srv := setupArgsRouteFixture(t, ctrl)
	status, body := putBody(t, srv, `{"model":" Qwen3-ASR-1.7B ","backend":"cuda","device":1,"port":8123,"host":"127.0.0.1"}`)
	if status != http.StatusOK || body != `{"ok":true}` {
		t.Fatalf("PUT = %d %q, want 200 ok", status, body)
	}
	data, err := os.ReadFile(argsPath(t))
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	want := "serve\n--host\n127.0.0.1\n--port\n8123\n--device\nCUDA1\nqwen3-asr-1.7b\nsilero-vad\n"
	if string(data) != want {
		t.Fatalf("args file = %q, want %q", data, want)
	}
}

// model null is the stop branch: the args file empties (a stale model must
// not survive a later manual restart) and StopService retires the serve.
func TestPluginConfigPutModelNullStops(t *testing.T) {
	ctrl := &stubControl{}
	srv := setupArgsRouteFixture(t, ctrl)
	if status, _ := putBody(t, srv, `{"model":"qwen3-asr-0.6b"}`); status != http.StatusOK {
		t.Fatal("setup PUT failed")
	}
	if status, _ := putBody(t, srv, `{"model":null}`); status != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200", status)
	}
	data, err := os.ReadFile(argsPath(t))
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("args file after model null = %q, want empty", data)
	}
	if calls := ctrl.got(); len(calls) != 2 || calls[0] != "restart speech/speech" || calls[1] != "stop speech/speech" {
		t.Fatalf("control calls = %v, want [restart, stop]", calls)
	}
}

// A control failure is logged, never surfaced: the config is already
// persisted and the response still says ok.
func TestPluginConfigPutControlFailureIsNotFatal(t *testing.T) {
	ctrl := &stubControl{err: os.ErrPermission}
	srv := setupArgsRouteFixture(t, ctrl)
	status, body := putBody(t, srv, `{"model":"qwen3-asr-0.6b"}`)
	if status != http.StatusOK || body != `{"ok":true}` {
		t.Fatalf("PUT = %d %q, want 200 ok despite the control error", status, body)
	}
	if calls := ctrl.got(); len(calls) != 1 {
		t.Fatalf("control calls = %v, want the one attempt", calls)
	}
}

// A plugin whose manifest declares no argsFile service must not touch the
// control or write an args file — the route's apply step keys on the
// declaration, not the plugin name.
func TestPluginConfigPutWithoutArgsFileService(t *testing.T) {
	ctrl := &stubControl{}
	t.Setenv("HOME", t.TempDir())
	dir, err := plugins.PluginsDir()
	if err != nil {
		t.Fatal(err)
	}
	old := discoverPluginsFn
	discoverPluginsFn = func() ([]*plugins.ResolvedPlugin, error) {
		return plugins.DiscoverPluginsFromDir(dir)
	}
	t.Cleanup(func() { discoverPluginsFn = old })
	writeFixturePlugin(t, dir, "speech", map[string]string{
		"plugin.json": `{"name":"speech","version":"0.1.0","protocol":"./protocol.js","services":{"speech":{"binary":{"name":"speech","version":"0.20.0"},"health":"/health"}}}`,
	})
	mux := http.NewServeMux()
	RegisterPluginRoutes(mux, nil, ctrl)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	if status, _ := putBody(t, srv, `{"model":"qwen3-asr-0.6b"}`); status != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200", status)
	}
	if _, err := os.Stat(argsPath(t)); !os.IsNotExist(err) {
		t.Errorf("args file stat err = %v, want not-exist", err)
	}
	if calls := ctrl.got(); len(calls) != 0 {
		t.Errorf("control calls = %v, want none", calls)
	}
}

// A nil control (routes registered without the Manager) writes the args
// file — it is the source of truth for the next daemon's spawn — and applies
// nothing.
func TestPluginConfigPutNilControl(t *testing.T) {
	srv := setupArgsRouteFixture(t, nil)
	if status, _ := putBody(t, srv, `{"model":"qwen3-asr-0.6b"}`); status != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200", status)
	}
	data, err := os.ReadFile(argsPath(t))
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	if string(data) != "serve\n--host\n127.0.0.1\n--port\n8084\nqwen3-asr-0.6b\nsilero-vad\n" {
		t.Fatalf("args file = %q, want the default serve line", data)
	}
}
