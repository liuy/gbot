package wui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/liuy/gbot/pkg/plugins"
)

// speechServeManifest is the audio-serve shape: one binary service whose args
// the daemon renders from config.json. The republish gate keys on this
// declaration, never on the plugin's name.
const speechServeManifest = `{"name":"speech","version":"0.1.0","protocol":"./protocol.js","services":{"speech":{"binary":{"name":"speech","version":"0.20.0"},"argsFile":true,"health":"/health"}}}`

// setupEnableAudioFixture is the settings-PUT fixture with one speech-shaped
// plugin: HOME points at a temp dir so settings.json and the plugin data dir
// land where the handler and the config saves resolve them, and discovery
// re-scans that dir per request.
func setupEnableAudioFixture(t *testing.T) *httptest.Server {
	return setupEnableGateFixture(t, speechServeManifest)
}

// setupEnableGateFixture is the discovery fixture with a caller-chosen
// manifest for the speech plugin, so the gate rows can present other shapes.
func setupEnableGateFixture(t *testing.T, manifest string) *httptest.Server {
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
	writeFixturePlugin(t, dir, "speech", map[string]string{"plugin.json": manifest})

	mux := http.NewServeMux()
	RegisterPluginSettingsRoutes(mux, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// writePluginConfig lays config.json into the plugin's data dir, the same file
// the config route PUT persists and the load path reads.
func writePluginConfig(t *testing.T, name, body string) {
	t.Helper()
	dir := plugins.PluginDataDir(name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("data dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
}

// enableAudioSettingsPath is the settings.json the republish writes: config
// dir under the test's HOME, the path config.ConfigDir and seedSettings
// resolve to.
func enableAudioSettingsPath(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home dir: %v", err)
	}
	return filepath.Join(home, ".gbot", "settings.json")
}

// enableAudioProviderWire is one provider entry as the republish writes it.
type enableAudioProviderWire struct {
	Name   string                     `json:"name"`
	URL    string                     `json:"url"`
	Type   string                     `json:"type"`
	Models map[string]json.RawMessage `json:"models"`
}

// enableAudioSettingsDoc is the slice of settings.json the republish owns; the
// rest of the file is asserted through byte comparisons in the no-write tests.
type enableAudioSettingsDoc struct {
	Providers []enableAudioProviderWire `json:"providers"`
	STT       struct {
		Default string `json:"default"`
	} `json:"stt"`
	TTS struct {
		Default string `json:"default"`
		Voice   string `json:"voice"`
	} `json:"tts"`
}

func readEnableAudioSettings(t *testing.T) enableAudioSettingsDoc {
	t.Helper()
	data, err := os.ReadFile(enableAudioSettingsPath(t))
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	var doc enableAudioSettingsDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("decode settings.json %s: %v", data, err)
	}
	return doc
}

// enableAudioProvider picks the named provider out of the doc; a missing
// entry fails the test, the caller cannot forget it exists.
func enableAudioProvider(t *testing.T, doc enableAudioSettingsDoc, name string) enableAudioProviderWire {
	t.Helper()
	for _, p := range doc.Providers {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("settings.json providers %+v, want a %q entry", doc.Providers, name)
	return enableAudioProviderWire{}
}

// requireModels asserts the provider's model set is exactly the given names,
// each serializing as the empty object the serve publish writes.
func requireModels(t *testing.T, providerName string, models map[string]json.RawMessage, want ...string) {
	t.Helper()
	if len(models) != len(want) {
		t.Fatalf("%s models = %v, want exactly %v", providerName, models, want)
	}
	for _, m := range want {
		raw, ok := models[m]
		if !ok {
			t.Fatalf("%s models = %v, want %q present", providerName, models, m)
		}
		if string(raw) != "{}" {
			t.Errorf("%s model %s = %s, want {}", providerName, m, raw)
		}
	}
}

// putEnableSpeech is the enable PUT every republish test starts from.
func putEnableSpeech(t *testing.T, srv *httptest.Server) {
	t.Helper()
	resp, body := putPlugin(t, srv, "/api/settings/plugins/speech", `{"enabled":true}`)
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("enable = %d %s, want 200 {\"ok\":true}", resp.StatusCode, body)
	}
}

// requireSettingsUnchanged fails unless settings.json still holds the seed
// bytes; why names the gate arm the test is pinning.
func requireSettingsUnchanged(t *testing.T, seed, why string) {
	t.Helper()
	data, err := os.ReadFile(enableAudioSettingsPath(t))
	if err != nil {
		t.Fatalf("read settings.json (%s): %v", why, err)
	}
	if string(data) != seed {
		t.Fatalf("settings.json = %s, want the seed byte-identical (%s)", data, why)
	}
}

// requireNoPublishWarns fails when any of the republish's best-effort warns
// fired: on published paths they fire only on save failures, on gated paths
// never at all.
func requireNoPublishWarns(t *testing.T, warns func(string) []map[string]any) {
	t.Helper()
	for _, msg := range []string{
		"wui: enable config read",
		"wui: serve provider publish",
		"wui: stt auto publish",
		"wui: tts auto publish",
		"wui: tts voice read",
	} {
		if got := warns(msg); len(got) != 0 {
			t.Fatalf("unexpected %q warns: %v", msg, got)
		}
	}
}

// Enable is the moment the serve's settings are taken back: a user can delete
// the provider and the stt/tts defaults from the settings page while the
// plugin is disabled, and boot deliberately restores nothing, so enabling
// speech republishes what its config.json serves. The pre-seeded openai
// provider and tts.voice must survive: republish overwrites the defaults, not
// the rest of the file.
func TestPluginSettingsPut_EnableRepublishesAudioSettings(t *testing.T) {
	srv := setupEnableAudioFixture(t)
	writeMarker(t, "speech")
	writePluginConfig(t, "speech", `{"model":"Qwen3-ASR-1.7B","ttsModel":"  qwen3-tts-1.7b  "}`)
	seedSettings(t, `{"providers":[{"name":"openai","url":"https://api.openai.com/v1","type":"openai"}],"tts":{"default":"openai/gpt-4o-mini-tts","voice":"Serena"}}`)

	warns := mbCaptureLogs(t)
	putEnableSpeech(t, srv)

	doc := readEnableAudioSettings(t)
	pub := enableAudioProvider(t, doc, "speech")
	if pub.URL != "http://127.0.0.1:8084/v1" {
		t.Errorf("speech.url = %q, want the config-free default endpoint", pub.URL)
	}
	if pub.Type != "audio" {
		t.Errorf("speech.type = %q, want audio", pub.Type)
	}
	// auto is the stt sentinel; the tts model rides the provider so
	// SaveTTSDefault's membership check and ResolveTTS both accept it.
	requireModels(t, "speech", pub.Models, "auto", "qwen3-tts-1.7b")
	if doc.STT.Default != "speech/auto" {
		t.Errorf("stt.default = %q, want speech/auto", doc.STT.Default)
	}
	if doc.TTS.Default != "speech/qwen3-tts-1.7b" {
		t.Errorf("tts.default = %q, want speech/qwen3-tts-1.7b (trimmed)", doc.TTS.Default)
	}
	if doc.TTS.Voice != "Serena" {
		t.Errorf("tts.voice = %q, want Serena preserved through the default overwrite", doc.TTS.Voice)
	}
	if len(doc.Providers) != 2 {
		t.Fatalf("providers = %+v, want openai kept beside speech", doc.Providers)
	}
	if doc.Providers[0].Name != "openai" || doc.Providers[0].URL != "https://api.openai.com/v1" {
		t.Errorf("openai provider = %+v, want it untouched", doc.Providers[0])
	}
	requireNoPublishWarns(t, warns)
}

// The overwrite is unconditional: stt.default pointing at another audio
// provider is exactly the state enable exists to fix, so the old value must
// be gone, and the endpoint follows the config's host/port rather than the
// defaults. ttsModel is absent, so the foreign tts.default stays.
func TestPluginSettingsPut_EnableOverwritesForeignAudioDefaults(t *testing.T) {
	srv := setupEnableAudioFixture(t)
	writeMarker(t, "speech")
	writePluginConfig(t, "speech", `{"model":"qwen3-asr-1.7b","host":"192.168.1.50","port":9100}`)
	seedSettings(t, `{"providers":[{"name":"audiocpp","url":"http://127.0.0.1:8082/v1","type":"audio","models":{"stt-stream":{},"qwen3-tts-12hz":{}}}],"stt":{"default":"audiocpp/stt-stream"},"tts":{"default":"audiocpp/qwen3-tts-12hz"}}`)

	warns := mbCaptureLogs(t)
	putEnableSpeech(t, srv)

	doc := readEnableAudioSettings(t)
	pub := enableAudioProvider(t, doc, "speech")
	if pub.URL != "http://192.168.1.50:9100/v1" {
		t.Errorf("speech.url = %q, want the config's host/port", pub.URL)
	}
	requireModels(t, "speech", pub.Models, "auto")
	if doc.STT.Default != "speech/auto" {
		t.Errorf("stt.default = %q, want the foreign audiocpp/stt-stream replaced by speech/auto", doc.STT.Default)
	}
	if doc.TTS.Default != "audiocpp/qwen3-tts-12hz" {
		t.Errorf("tts.default = %q, want it untouched without a config ttsModel", doc.TTS.Default)
	}
	if len(doc.Providers) != 2 {
		t.Fatalf("providers = %+v, want audiocpp kept beside speech", doc.Providers)
	}
	// The absent ttsModel must take the early return, not a doomed save: a
	// "tts auto publish" warn here means the guard leaked.
	requireNoPublishWarns(t, warns)
}

// Without a config model there is no serve to publish: the tts-only config
// and the absent config.json (a fresh install's cold state) must both leave
// settings.json byte-identical.
func TestPluginSettingsPut_EnableWithoutModelLeavesSettings(t *testing.T) {
	t.Run("tts-only config", func(t *testing.T) {
		srv := setupEnableAudioFixture(t)
		writePluginConfig(t, "speech", `{"ttsModel":"qwen3-tts-1.7b"}`)
		seed := `{"providers":[{"name":"openai","url":"https://api.openai.com/v1","type":"openai"}],"stt":{"default":"openai/gpt-4o-mini-transcribe"},"tts":{"voice":"Serena"}}`
		seedSettings(t, seed)

		warns := mbCaptureLogs(t)
		putEnableSpeech(t, srv)
		requireSettingsUnchanged(t, seed, "no model, no publish")
		requireNoPublishWarns(t, warns)
	})

	t.Run("absent config.json", func(t *testing.T) {
		srv := setupEnableAudioFixture(t)
		seed := `{"providers":[{"name":"openai","url":"https://api.openai.com/v1","type":"openai"}],"stt":{"default":"openai/gpt-4o-mini-transcribe"}}`
		seedSettings(t, seed)

		warns := mbCaptureLogs(t)
		putEnableSpeech(t, srv)
		requireSettingsUnchanged(t, seed, "no config at all, no publish")
		requireNoPublishWarns(t, warns)
	})
}

// Disable is the marker flip only: no republish in either direction, even
// with a fully configured serve.
func TestPluginSettingsPut_DisableLeavesSettings(t *testing.T) {
	srv := setupEnableAudioFixture(t)
	writePluginConfig(t, "speech", `{"model":"qwen3-asr-1.7b","ttsModel":"qwen3-tts-1.7b"}`)
	seed := `{"providers":[{"name":"openai","url":"https://api.openai.com/v1","type":"openai"}],"stt":{"default":"openai/gpt-4o-mini-transcribe"},"tts":{"voice":"Serena"}}`
	seedSettings(t, seed)

	resp, body := putPlugin(t, srv, "/api/settings/plugins/speech", `{"enabled":false}`)
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("disable = %d %s, want 200 {\"ok\":true}", resp.StatusCode, body)
	}
	if _, err := os.Stat(markerPath(t, "speech")); err != nil {
		t.Fatalf("marker after disable: %v", err)
	}
	data, err := os.ReadFile(enableAudioSettingsPath(t))
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	if string(data) != seed {
		t.Fatalf("settings.json = %s, want the seed byte-identical", data)
	}
}

// Cold start: no settings.json at all. The publish creates it with the full
// serve shape and no voice key (the config carries no voice, so empty passes
// through and the engine default applies). The absent file is the no-voice
// normal state, so the voice read must stay quiet about it.
func TestPluginSettingsPut_EnableAudioColdStartCreatesSettings(t *testing.T) {
	srv := setupEnableAudioFixture(t)
	writeMarker(t, "speech")
	writePluginConfig(t, "speech", `{"model":"qwen3-asr-1.7b","ttsModel":"qwen3-tts-1.7b"}`)

	warns := mbCaptureLogs(t)
	resp, body := putPlugin(t, srv, "/api/settings/plugins/speech", `{"enabled":true}`)
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("enable = %d %s, want 200 {\"ok\":true}", resp.StatusCode, body)
	}
	requireNoPublishWarns(t, warns)

	doc := readEnableAudioSettings(t)
	pub := enableAudioProvider(t, doc, "speech")
	if pub.URL != "http://127.0.0.1:8084/v1" {
		t.Errorf("speech.url = %q, want the default endpoint", pub.URL)
	}
	requireModels(t, "speech", pub.Models, "auto", "qwen3-tts-1.7b")
	if doc.STT.Default != "speech/auto" {
		t.Errorf("stt.default = %q, want speech/auto", doc.STT.Default)
	}
	if doc.TTS.Default != "speech/qwen3-tts-1.7b" {
		t.Errorf("tts.default = %q, want speech/qwen3-tts-1.7b", doc.TTS.Default)
	}
	if doc.TTS.Voice != "" {
		t.Errorf("tts.voice = %q, want empty (no config voice, no seeded voice)", doc.TTS.Voice)
	}
}

// The publish gate keys on the manifest's argsFile-binary shape, never on the
// plugin's name or the presence of a model: every row here carries a model in
// config.json that would publish if the gate leaked, and each must leave
// settings.json byte-identical.
func TestPluginSettingsPut_EnableGateKeysOnManifest(t *testing.T) {
	seed := `{"providers":[{"name":"openai","url":"https://api.openai.com/v1","type":"openai"}],"stt":{"default":"openai/gpt-4o-mini-transcribe"}}`

	t.Run("binary service without argsFile", func(t *testing.T) {
		srv := setupEnableGateFixture(t, `{"name":"speech","version":"0.1.0","services":{"speech":{"binary":{"name":"speech","version":"0.20.0"},"health":"/health"}}}`)
		writePluginConfig(t, "speech", `{"model":"qwen3-asr-1.7b"}`)
		seedSettings(t, seed)

		warns := mbCaptureLogs(t)
		putEnableSpeech(t, srv)
		requireSettingsUnchanged(t, seed, "no argsFile declaration, no publish")
		requireNoPublishWarns(t, warns)
	})

	t.Run("manifest missing", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		stubDiscovery(t, []*plugins.ResolvedPlugin{{Name: "speech"}}, nil)
		writePluginConfig(t, "speech", `{"model":"qwen3-asr-1.7b"}`)
		seedSettings(t, seed)
		mux := http.NewServeMux()
		RegisterPluginSettingsRoutes(mux, nil)
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		warns := mbCaptureLogs(t)
		putEnableSpeech(t, srv)
		requireSettingsUnchanged(t, seed, "nil manifest, no publish")
		requireNoPublishWarns(t, warns)
	})

	t.Run("argsFile without binary", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		stubDiscovery(t, []*plugins.ResolvedPlugin{{
			Name: "speech",
			Manifest: &plugins.PluginManifest{
				Services: map[string]*plugins.ServiceSpec{"speech": {ArgsFile: true}},
			},
		}}, nil)
		writePluginConfig(t, "speech", `{"model":"qwen3-asr-1.7b"}`)
		seedSettings(t, seed)
		mux := http.NewServeMux()
		RegisterPluginSettingsRoutes(mux, nil)
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		warns := mbCaptureLogs(t)
		putEnableSpeech(t, srv)
		requireSettingsUnchanged(t, seed, "argsFile without a binary is not a serve")
		requireNoPublishWarns(t, warns)
	})
}

// The endpoint is the config's host and port under the config route's own
// fallbacks; each row pins one arm of that validation through the URL the
// published provider carries.
func TestPluginSettingsPut_EnableAudioEndpointFallbacks(t *testing.T) {
	cases := []struct {
		name    string
		config  string
		wantURL string
	}{
		{"config-free defaults", `{"model":"qwen3-asr-1.7b"}`, "http://127.0.0.1:8084/v1"},
		{"empty host falls back", `{"model":"qwen3-asr-1.7b","host":""}`, "http://127.0.0.1:8084/v1"},
		{"port floor accepted", `{"model":"qwen3-asr-1.7b","port":1}`, "http://127.0.0.1:1/v1"},
		{"port ceiling accepted", `{"model":"qwen3-asr-1.7b","port":65535}`, "http://127.0.0.1:65535/v1"},
		{"port zero rejected", `{"model":"qwen3-asr-1.7b","port":0}`, "http://127.0.0.1:8084/v1"},
		{"port past ceiling rejected", `{"model":"qwen3-asr-1.7b","port":65536}`, "http://127.0.0.1:8084/v1"},
		{"fractional port rejected", `{"model":"qwen3-asr-1.7b","port":8084.5}`, "http://127.0.0.1:8084/v1"},
		{"string port rejected", `{"model":"qwen3-asr-1.7b","port":"bad"}`, "http://127.0.0.1:8084/v1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := setupEnableAudioFixture(t)
			writePluginConfig(t, "speech", tc.config)

			putEnableSpeech(t, srv)
			doc := readEnableAudioSettings(t)
			pub := enableAudioProvider(t, doc, "speech")
			if pub.URL != tc.wantURL {
				t.Fatalf("speech.url = %q, want %q", pub.URL, tc.wantURL)
			}
			requireModels(t, "speech", pub.Models, "auto")
		})
	}
}

// An unreadable config cannot publish what it mounts, and the enable still
// succeeds: the warn naming the plugin is the only trace.
func TestPluginSettingsPut_EnableConfigReadFailureStillOk(t *testing.T) {
	srv := setupEnableAudioFixture(t)
	writePluginConfig(t, "speech", `not json`)
	seed := `{"providers":[{"name":"openai","url":"https://api.openai.com/v1","type":"openai"}],"stt":{"default":"openai/gpt-4o-mini-transcribe"}}`
	seedSettings(t, seed)

	warns := mbCaptureLogs(t)
	putEnableSpeech(t, srv)
	requireSettingsUnchanged(t, seed, "config unreadable, nothing to publish")

	got := warns("wui: enable config read")
	if len(got) != 1 {
		t.Fatalf("config-read warns = %d (%v), want exactly 1", len(got), got)
	}
	if got[0]["plugin"] != "speech" {
		t.Fatalf("config-read warn attrs = %v, want plugin=speech", got[0])
	}
}

// The republish is best-effort: an unwritable settings.json must not fail the
// enable, whose own business (the marker) succeeded.
func TestPluginSettingsPut_EnablePublishFailureStillOk(t *testing.T) {
	srv := setupEnableAudioFixture(t)
	writeMarker(t, "speech")
	writePluginConfig(t, "speech", `{"model":"qwen3-asr-1.7b","ttsModel":"qwen3-tts-1.7b"}`)
	if err := os.MkdirAll(enableAudioSettingsPath(t), 0o755); err != nil {
		t.Fatalf("block settings.json: %v", err)
	}

	warns := mbCaptureLogs(t)
	putEnableSpeech(t, srv)
	if _, err := os.Stat(markerPath(t, "speech")); !os.IsNotExist(err) {
		t.Errorf("marker stat err = %v, want removed: the enable itself succeeded", err)
	}

	got := warns("wui: serve provider publish")
	if len(got) != 1 {
		t.Fatalf("provider-publish warns = %d (%v), want exactly 1", len(got), got)
	}
	if got[0]["plugin"] != "speech" {
		t.Fatalf("provider-publish warn attrs = %v, want plugin=speech", got[0])
	}
	if _, ok := got[0]["error"]; !ok {
		t.Fatalf("provider-publish warn attrs = %v, want the error carried", got[0])
	}
}

// A broken project-level .gbot/settings.json (the cwd copy config.Load merges)
// must not cost the user file's voice: the passthrough reads the user file
// SaveTTSDefault writes, so the enable still succeeds and Serena survives.
func TestPluginSettingsPut_EnableBrokenProjectSettingsKeepsVoice(t *testing.T) {
	srv := setupEnableAudioFixture(t)
	writeMarker(t, "speech")
	writePluginConfig(t, "speech", `{"model":"qwen3-asr-1.7b","ttsModel":"qwen3-tts-1.7b"}`)
	seed := `{"providers":[{"name":"openai","url":"https://api.openai.com/v1","type":"openai"}],"tts":{"default":"openai/gpt-4o-mini-tts","voice":"Serena"}}`
	seedSettings(t, seed)
	if err := os.MkdirAll(".gbot", 0o755); err != nil {
		t.Fatalf("project settings dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(".gbot", "settings.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatalf("write broken project settings: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(".gbot") })

	warns := mbCaptureLogs(t)
	putEnableSpeech(t, srv)

	doc := readEnableAudioSettings(t)
	if doc.TTS.Voice != "Serena" {
		t.Errorf("tts.voice = %q, want Serena kept despite the unreadable project settings", doc.TTS.Voice)
	}
	if doc.TTS.Default != "speech/qwen3-tts-1.7b" {
		t.Errorf("tts.default = %q, want speech/qwen3-tts-1.7b", doc.TTS.Default)
	}
	requireNoPublishWarns(t, warns)
}

// A user settings.json whose tts value is not an object cannot yield a voice:
// the read degrades loudly (the warn naming the plugin and the parse error)
// and the publish still proceeds, the engine's default voice applying.
func TestPluginSettingsPut_EnableVoiceReadDegradationWarns(t *testing.T) {
	srv := setupEnableAudioFixture(t)
	writeMarker(t, "speech")
	writePluginConfig(t, "speech", `{"model":"qwen3-asr-1.7b","ttsModel":"qwen3-tts-1.7b"}`)
	seedSettings(t, `{"providers":[{"name":"openai","url":"https://api.openai.com/v1","type":"openai"}],"tts":"corrupt"}`)

	warns := mbCaptureLogs(t)
	putEnableSpeech(t, srv)

	got := warns("wui: tts voice read")
	if len(got) != 1 {
		t.Fatalf("voice-read warns = %d (%v), want exactly 1", len(got), got)
	}
	if got[0]["plugin"] != "speech" {
		t.Fatalf("voice-read warn attrs = %v, want plugin=speech", got[0])
	}
	if _, ok := got[0]["error"]; !ok {
		t.Fatalf("voice-read warn attrs = %v, want the error carried", got[0])
	}
	doc := readEnableAudioSettings(t)
	if doc.TTS.Default != "speech/qwen3-tts-1.7b" {
		t.Errorf("tts.default = %q, want the publish to proceed past the degraded voice read", doc.TTS.Default)
	}
}
