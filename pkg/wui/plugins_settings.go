package wui

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/liuy/gbot/pkg/config"
	"github.com/liuy/gbot/pkg/plugins"
)

// ServiceStateFn is Manager.State's signature, passed as a method value so the
// route holds no Manager and tests fake per-service state. nil is allowed:
// every service then reports the empty state and the wui labels it
// unavailable.
type ServiceStateFn func(plugin, id string) (plugins.ServiceState, bool)

// pluginServiceWire is one managed service on the settings wire. State is the
// Manager's enum passed through verbatim (missing|pulling|starting|ready|
// stopped|crashed|no-docker|no-compose, "" when untracked); the wui owns the
// words. Binary/Version describe a process service, Image a container one.
type pluginServiceWire struct {
	ID       string `json:"id"`
	Binary   string `json:"binary"`
	Version  string `json:"version"`
	Image    string `json:"image"`
	State    string `json:"state"`
	HostPort int    `json:"hostPort,omitempty"` // ready only: the 127.0.0.1 endpoint port
}

// pluginSettingsWire is one plugin on the settings wire; the slice fields are
// never nil (plugins.InventoryOf guarantees []).
type pluginSettingsWire struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Version     string `json:"version"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
	// UIHash is the ui.js content hash the settings page's lazy check diffs
	// against the hash recorded when a card last mounted the module. Always
	// serialized ("" = no ui.js), never omitted: an absent field and "no ui"
	// would be indistinguishable to the diff.
	UIHash      string                  `json:"uiHash"`
	Skills      []plugins.InventoryItem `json:"skills"`
	Agents      []plugins.InventoryItem `json:"agents"`
	Hooks       []plugins.InventoryItem `json:"hooks"`
	ReplHelpers []string                `json:"replHelpers"`
	Services    []pluginServiceWire     `json:"services"`
}

// RegisterPluginSettingsRoutes mounts the settings page's plugin inventory:
//
//	GET /api/settings/plugins        → {"plugins":[{…, enabled, services:[{id, binary, version, image, state, hostPort?}]}]}
//	PUT /api/settings/plugins/{name} → {"ok":true} (body {"enabled": bool})
//
// The GET re-scans the plugin dir per request (same seam as /api/plugins) so a
// manual plugin install needs no daemon restart. The PUT writes or removes the
// plugin's .disabled marker — the one representation of "disabled", which every
// loader reads — and the settings page then runs the two-phase reload that
// applies it.
func RegisterPluginSettingsRoutes(mux *http.ServeMux, stateFn ServiceStateFn) {
	mux.HandleFunc("GET /api/settings/plugins", servePluginSettings(stateFn))
	mux.HandleFunc("PUT /api/settings/plugins/{name}", handlePluginEnabledPut)
}

func servePluginSettings(stateFn ServiceStateFn) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		list, err := discoverPluginsFn()
		if err != nil {
			http.Error(w, "plugin scan failed", http.StatusInternalServerError)
			return
		}
		inv := plugins.InventoryOf(list)
		out := make([]pluginSettingsWire, 0, len(inv))
		for i, p := range inv {
			wire := pluginSettingsWire{
				Name: p.Name, DisplayName: p.DisplayName, Version: p.Version, Description: p.Description,
				Enabled: p.Enabled,
				// InventoryOf maps the discovery list 1:1 in order, so list[i]
				// is the plugin behind inv[i] — the inventory carries no root
				// path, and the hash needs the manifest's ui file.
				UIHash: uiHashOf(list[i]),
				Skills: p.Skills, Agents: p.Agents, Hooks: p.Hooks, ReplHelpers: p.ReplHelpers,
				Services: make([]pluginServiceWire, 0, len(p.Services)),
			}
			for _, s := range p.Services {
				sw := pluginServiceWire{ID: s.ID, Binary: s.Binary, Version: s.Version, Image: s.Image}
				if stateFn != nil {
					if st, ok := stateFn(p.Name, s.ID); ok {
						sw.State, sw.HostPort = st.State, st.HostPort
					}
				}
				wire.Services = append(wire.Services, sw)
			}
			out = append(out, wire)
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, struct {
			Plugins []pluginSettingsWire `json:"plugins"`
		}{out})
	}
}

// handlePluginEnabledPut flips the plugin's .disabled marker: enabled=false
// creates it (an empty file), enabled=true removes it — a missing marker on
// enable is the already-enabled state, not an error. The marker root is
// resolved exactly as DiscoverPlugins does, so the PUT and the loaders always
// agree on where "beside the plugins" is. The body is one boolean, so there
// is no MaxBytesReader (consistent with the other PUT handlers here).
func handlePluginEnabledPut(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	p, ok := findPluginByName(name)
	if !ok {
		errorJSON(w, http.StatusNotFound, "unknown plugin")
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Enabled == nil {
		errorJSON(w, http.StatusBadRequest, "invalid body: enabled (bool) is required")
		return
	}
	root, err := plugins.PluginsDir()
	if err != nil {
		errorJSON(w, http.StatusInternalServerError, "plugins dir: "+err.Error())
		return
	}
	marker := plugins.DisabledMarkerPath(root, name)
	if *req.Enabled {
		if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
			errorJSON(w, http.StatusInternalServerError, "enable: "+err.Error())
			return
		}
		republishAudioSettings(p)
	} else if err := writeDisabledMarker(marker); err != nil {
		errorJSON(w, http.StatusInternalServerError, "disable: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// serveAudioProvider is the provider entry both audio publishes write: the
// serve's endpoint under the config route's own host/port fallbacks, and a
// catalog of auto plus the trimmed tts model. The model rides the catalog
// because both SaveTTSDefault's membership check and ResolveTTS's match read
// it: a default pointing at the serve with no such entry would fail to
// resolve. The entries are ordered Set calls, not a map build, so the
// settings.json bytes cannot jitter between runs.
func serveAudioProvider(name string, obj map[string]any) config.Provider {
	host := "127.0.0.1"
	if s, ok := obj["host"].(string); ok && s != "" {
		host = s
	}
	port := 8084
	if f, ok := obj["port"].(float64); ok && f >= 1 && f <= 65535 && f == math.Trunc(f) {
		port = int(f)
	}
	// The catalog carries the auto sentinel only: the mounted models are the
	// plugin card's business, and a concrete entry here would pin the default
	// against the auto delegation.
	var models config.Models
	models.Set("auto", config.ModelConfig{})
	return config.Provider{
		Name:   name,
		URL:    fmt.Sprintf("http://%s:%d/v1", host, port),
		Models: models,
		Type:   config.ProviderTypeAudio,
	}
}

// userSettingsVoice reads tts.voice out of the user settings file, the one
// file SaveTTSDefault writes, so the passthrough can only fail on the state
// of that file itself: config.Load also merges the project-level settings,
// whose failure would silently degrade a perfectly readable voice. A failed
// read or parse warns and returns "" so the save then drops the key, a logged
// degradation. An absent file is the no-voice normal state and stays quiet.
func userSettingsVoice(plugin string) string {
	dir, err := config.ConfigDir()
	if err != nil {
		slog.Warn("wui: tts voice read", "plugin", plugin, "error", err)
		return ""
	}
	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("wui: tts voice read", "plugin", plugin, "error", err)
		}
		return ""
	}
	var doc struct {
		TTS struct {
			Voice string `json:"voice"`
		} `json:"tts"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		slog.Warn("wui: tts voice read", "plugin", plugin, "error", err)
		return ""
	}
	return doc.TTS.Voice
}

// republishAudioSettings takes the serve's settings back on enable: the
// settings page lets a user delete the audio provider and the stt/tts
// defaults, boot deliberately restores nothing, and the config PUT only
// publishes while the card is being edited, so enabling the plugin is the one
// remaining moment its config.json can restore them. The defaults overwrite
// is unconditional (enabling speech says "this is my audio stack", even over
// defaults pointing at another provider); the rest of settings.json,
// including tts.voice, survives. Best-effort like applyServiceArgs: a failed
// write costs a log line, never the enable response.
func republishAudioSettings(p *plugins.ResolvedPlugin) {
	if !declaresArgsFileService(p) {
		return
	}
	// ResolvedPlugin carries no config, and the marker the enable just removed
	// never touched the data dir anyway, so a re-read through the load path's
	// own reader is the honest source for what this serve mounts.
	obj, err := plugins.LoadPluginConfig(p.Name)
	if err != nil {
		slog.Warn("wui: enable config read", "plugin", p.Name, "error", err)
		return
	}
	model, _ := obj["model"].(string)
	if model == "" {
		return
	}
	if err := config.UpsertAudioProvider(serveAudioProvider(p.Name, obj)); err != nil {
		slog.Warn("wui: serve provider publish", "plugin", p.Name, "error", err)
		return
	}
	if err := config.SaveSTTDefault(p.Name, "auto"); err != nil {
		slog.Warn("wui: stt auto publish", "plugin", p.Name, "error", err)
	}
	ttsModel, _ := obj["ttsModel"].(string)
	ttsModel = strings.TrimSpace(ttsModel)
	if ttsModel == "" {
		return
	}
	// Voice is not the enable's decision: whatever the user picked stays, and
	// only its absence passes empty so the engine default applies.
	voice := userSettingsVoice(p.Name)
	if err := config.SaveTTSDefault(p.Name, "auto", voice); err != nil {
		slog.Warn("wui: tts auto publish", "plugin", p.Name, "error", err)
	}
}

// declaresArgsFileService is the audio-serve shape's declaration: a manifest
// service whose args the daemon renders from config.json, keyed on the
// manifest so no plugin name is hardcoded.
func declaresArgsFileService(p *plugins.ResolvedPlugin) bool {
	if p.Manifest == nil {
		return false
	}
	for _, spec := range p.Manifest.Services {
		if spec != nil && spec.ArgsFile && spec.Binary != nil {
			return true
		}
	}
	return false
}

// writeDisabledMarker creates <root>/.disabled/ on the first disable and
// writes an empty marker; the content is irrelevant, only its presence is.
func writeDisabledMarker(marker string) error {
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return err
	}
	return os.WriteFile(marker, nil, 0o644)
}
