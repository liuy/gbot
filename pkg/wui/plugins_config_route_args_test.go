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

// The ttsModel rides the same args line order serve expects (STT model, TTS
// model, VAD) and takes the same lower-case normalization as the STT model.
// The card sends the catalog name, so case and whitespace noise is what the
// route must survive; the display id (Qwen3-TTS-12Hz-1.7B-CustomVoice) is
// NOT lower-caseable to the catalog name and is deliberately not mapped
// here (an unknown name is serve's own startup error, same as for STT).
func TestPluginConfigPutWritesTTSModel(t *testing.T) {
	ctrl := &stubControl{}
	srv := setupArgsRouteFixture(t, ctrl)
	status, body := putBody(t, srv, `{"model":"qwen3-asr-0.6b","ttsModel":" Qwen3-TTS-1.7B ","backend":"cuda","device":1,"port":8123,"host":"127.0.0.1"}`)
	if status != http.StatusOK || body != `{"ok":true}` {
		t.Fatalf("PUT = %d %q, want 200 ok", status, body)
	}
	data, err := os.ReadFile(argsPath(t))
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	want := "serve\n--host\n127.0.0.1\n--port\n8123\n--device\nCUDA1\nqwen3-asr-0.6b\nqwen3-tts-1.7b\nsilero-vad\n"
	if string(data) != want {
		t.Fatalf("args file = %q, want %q (tts line between the STT model and silero-vad)", data, want)
	}
}

// An empty (or whitespace-only) ttsModel renders no extra positional arg:
// serve must not see an empty model name between the STT model and the VAD.
func TestPluginConfigPutEmptyTTSModelOmitted(t *testing.T) {
	ctrl := &stubControl{}
	srv := setupArgsRouteFixture(t, ctrl)
	if status, _ := putBody(t, srv, `{"model":"qwen3-asr-0.6b","ttsModel":""}`); status != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200", status)
	}
	data, err := os.ReadFile(argsPath(t))
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	want := "serve\n--host\n127.0.0.1\n--port\n8084\nqwen3-asr-0.6b\nsilero-vad\n"
	if string(data) != want {
		t.Fatalf("args file with empty ttsModel = %q, want %q", data, want)
	}

	if status, _ := putBody(t, srv, `{"model":"qwen3-asr-0.6b","ttsModel":"   "}`); status != http.StatusOK {
		t.Fatalf("whitespace PUT status = %d, want 200", status)
	}
	data, err = os.ReadFile(argsPath(t))
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	if string(data) != want {
		t.Fatalf("args file with whitespace ttsModel = %q, want %q", data, want)
	}
	if calls := ctrl.got(); len(calls) != 2 || calls[0] != "restart speech/speech" || calls[1] != "restart speech/speech" {
		t.Fatalf("control calls = %v, want two restarts", calls)
	}
	// A body with no ttsModel field at all is the switch's off spelling
	// (the card deletes the field, it does not blank it): same args, restart
	// again so the serve unloads the TTS model.
	if status, _ := putBody(t, srv, `{"model":"qwen3-asr-0.6b"}`); status != http.StatusOK {
		t.Fatalf("field-absent PUT status = %d, want 200", status)
	}
	data, err = os.ReadFile(argsPath(t))
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	if string(data) != want {
		t.Fatalf("args file with absent ttsModel = %q, want %q", data, want)
	}
	if calls := ctrl.got(); len(calls) != 3 || calls[2] != "restart speech/speech" {
		t.Fatalf("control calls = %v, want the third restart", calls)
	}
}

// The stop gate keys on the recognition model only: a config with no model
// but a ttsModel set is still not a serve to keep (the args file empties
// and StopService retires it).
func TestPluginConfigPutTTSOnlyConfigStops(t *testing.T) {
	ctrl := &stubControl{}
	srv := setupArgsRouteFixture(t, ctrl)
	if status, _ := putBody(t, srv, `{"ttsModel":"qwen3-tts-1.7b"}`); status != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200", status)
	}
	data, err := os.ReadFile(argsPath(t))
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("args file for a tts-only config = %q, want empty", data)
	}
	if calls := ctrl.got(); len(calls) != 1 || calls[0] != "stop speech/speech" {
		t.Fatalf("control calls = %v, want [stop speech/speech]", calls)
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

// The config-page publish must carry the same catalog shape as the enable
// path: auto plus the trimmed tts model. An auto-only rebuild here would
// strand an enable-published tts.default, since ResolveTTS's match reads the
// catalog entry. The catalog order is pinned across repeated PUTs because a
// map-built Models jitters its JSON bytes between runs, which is exactly the
// regression the ordered Set build exists to prevent.
func TestPluginConfigPutPublishesServeCatalogWithTTSModel(t *testing.T) {
	srv := setupArgsRouteFixture(t, &stubControl{})
	for i := 0; i < 8; i++ {
		status, body := putBody(t, srv, `{"model":"qwen3-asr-0.6b","ttsModel":" qwen3-tts-1.7b "}`)
		if status != http.StatusOK || body != `{"ok":true}` {
			t.Fatalf("PUT = %d %q, want 200 ok", status, body)
		}
		data, err := os.ReadFile(enableAudioSettingsPath(t))
		if err != nil {
			t.Fatalf("read settings.json: %v", err)
		}
		auto := strings.Index(string(data), `"auto": {}`)
		tts := strings.Index(string(data), `"qwen3-tts-1.7b": {}`)
		if auto < 0 || tts < 0 || auto > tts {
			t.Fatalf("PUT %d: catalog entries auto at %d, tts at %d, want auto present and first", i+1, auto, tts)
		}
	}
	doc := readEnableAudioSettings(t)
	pub := enableAudioProvider(t, doc, "speech")
	if pub.URL != "http://127.0.0.1:8084/v1" {
		t.Errorf("speech.url = %q, want the default endpoint", pub.URL)
	}
	requireModels(t, "speech", pub.Models, "auto", "qwen3-tts-1.7b")
	if doc.STT.Default != "speech/auto" {
		t.Errorf("stt.default = %q, want speech/auto", doc.STT.Default)
	}
	// The card mounting a synthesis model takes tts.default back: a first
	// install has none and the voice entry would stay gated off forever.
	if doc.TTS.Default != "speech/qwen3-tts-1.7b" {
		t.Errorf("tts.default = %q, want speech/qwen3-tts-1.7b", doc.TTS.Default)
	}
}
