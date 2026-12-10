package wui

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"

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
	if _, ok := findPluginByName(name); !ok {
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
	} else if err := writeDisabledMarker(marker); err != nil {
		errorJSON(w, http.StatusInternalServerError, "disable: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// writeDisabledMarker creates <root>/.disabled/ on the first disable and
// writes an empty marker; the content is irrelevant, only its presence is.
func writeDisabledMarker(marker string) error {
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return err
	}
	return os.WriteFile(marker, nil, 0o644)
}
