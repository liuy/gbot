package wui

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/liuy/gbot/pkg/config"
)

// The settings page shows the configured STT choice: an "auto" default must
// reach the payload as provider "speech" and model "auto", not as the empty
// model ResolveSTT hands to the rolling client (whose omission is a wire
// convention, not what the user configured).
func TestSettingsPayloadSttAutoDefault(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir, err := config.ConfigDir()
	if err != nil {
		t.Fatalf("ConfigDir: %v", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	cfg := `{"providers":[{"name":"speech","type":"audio","models":{"auto":{}}}],"stt":{"default":"speech/auto"}}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(cfg), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
	w := httptest.NewRecorder()
	handleGetProviders(w, httptest.NewRequest("GET", "/api/settings/providers", nil))
	if w.Code != 200 {
		t.Fatalf("GET status = %d, want 200", w.Code)
	}
	var payload struct {
		Stt *struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
		} `json:"stt"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if payload.Stt == nil {
		t.Fatal("payload.stt = nil, want the configured default")
	}
	if payload.Stt.Provider != "speech" || payload.Stt.Model != "auto" {
		t.Errorf("payload.stt = %s/%s, want speech/auto", payload.Stt.Provider, payload.Stt.Model)
	}
}

// The TTS side of the same contract: "speech/auto" must reach the settings
// payload as provider "speech" and model "auto", not as the empty model
// ResolveTTS hands to the TTS client.
func TestSettingsPayloadTtsAutoDefault(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir, err := config.ConfigDir()
	if err != nil {
		t.Fatalf("ConfigDir: %v", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	cfg := `{"providers":[{"name":"speech","type":"audio","models":{"auto":{}}}],"tts":{"default":"speech/auto","voice":"serena"}}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(cfg), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
	w := httptest.NewRecorder()
	handleGetProviders(w, httptest.NewRequest("GET", "/api/settings/providers", nil))
	if w.Code != 200 {
		t.Fatalf("GET status = %d, want 200", w.Code)
	}
	var payload struct {
		Tts *struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
			Voice    string `json:"voice"`
		} `json:"tts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if payload.Tts == nil {
		t.Fatal("payload.tts = nil, want the configured default")
	}
	if payload.Tts.Provider != "speech" || payload.Tts.Model != "auto" || payload.Tts.Voice != "serena" {
		t.Errorf("payload.tts = %s/%s voice %q, want speech/auto voice serena", payload.Tts.Provider, payload.Tts.Model, payload.Tts.Voice)
	}
}
