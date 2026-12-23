package wui

import (
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/liuy/gbot/pkg/config"
	"github.com/liuy/gbot/pkg/plugins"
	"github.com/liuy/gbot/pkg/utils"
)

// ServiceControl is the Manager subset the config route needs, passed as an
// interface so the route holds no Manager and tests record the calls. nil is
// allowed: a PUT then only writes the files and never touches a running
// service.
type ServiceControl interface {
	Restart(plugin, id string) error
	StopService(plugin, id string) error
}

// servePluginConfigPut writes the plugin's private config.json
// (PluginDataDir(name)/config.json), the file LoadPluginConfig reads at
// load. The protocol host has no file-write API by design, so this route is
// a plugin config's only write channel; applying it to a running module is
// the card's business — it sends a config frame after a successful PUT,
// because only the plugin's own protocol understands its config's meaning.
// A generic push from here would apply a config to a module that never
// asked for one.
//
// A plugin that declares an argsFile service gets one more step: the config
// is rendered into that service's args file and the Manager is handed the
// Restart/StopService, so the daemon-owned process follows the config the
// way the module itself used to. The restart failure never fails the PUT —
// the config is already persisted, and the Manager's own state channel is
// where a failed spawn reports.
//
// Unlike handlePluginEnabledPut's one-boolean body this one carries
// user-sized data, so the body is bounded by MaxBytesReader at the load
// path's own ceiling instead of being buffered whole.
func servePluginConfigPut(services ServiceControl) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		plugin, ok := findPluginByName(name)
		if !ok {
			errorJSON(w, http.StatusNotFound, "unknown plugin")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, plugins.MaxPluginConfigBytes)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			errorJSON(w, http.StatusRequestEntityTooLarge, "config exceeds the 1 MiB limit")
			return
		}
		var obj map[string]any
		if err := json.Unmarshal(data, &obj); err != nil || obj == nil {
			errorJSON(w, http.StatusBadRequest, "invalid body: JSON object required")
			return
		}
		dir := plugins.PluginDataDir(name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			errorJSON(w, http.StatusInternalServerError, "data dir: "+err.Error())
			return
		}
		// 0o600 like any private plugin data: the config may hold tokens, and
		// the load path reads it as the same user either way. The body is
		// stored byte-for-byte as validated: re-marshaling a decoded object
		// cannot fail, and the user's own formatting survives the round trip.
		path := filepath.Join(dir, "config.json")
		if err := utils.AtomicWriteFile(path, data, 0o600); err != nil {
			errorJSON(w, http.StatusInternalServerError, "write config: "+err.Error())
			return
		}
		applyServiceArgs(plugin, obj, services)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// applyServiceArgs carries a written config to every argsFile service the
// plugin declares: render the args lines, write them beside the config, and
// queue the Restart (a model set) or the StopService (model unset — a serve
// without a recognition model is not one to keep, a ttsModel alone does not
// gate it). Best-effort by contract: the config
// is already persisted, so a failure here costs a log line and the service
// keeps its previous shape until the next PUT; the queueing itself never
// blocks the response.
func applyServiceArgs(p *plugins.ResolvedPlugin, obj map[string]any, services ServiceControl) {
	if p.Manifest == nil {
		return
	}
	model, _ := obj["model"].(string)
	var fileData []byte
	if model != "" {
		fileData = []byte(strings.Join(serviceArgsFromConfig(obj), "\n") + "\n")
	}
	for _, id := range slices.Sorted(maps.Keys(p.Manifest.Services)) {
		spec := p.Manifest.Services[id]
		if spec == nil || !spec.ArgsFile || spec.Binary == nil {
			continue
		}
		file := filepath.Join(plugins.PluginDataDir(p.Name), plugins.ServiceArgsFileName)
		if err := utils.AtomicWriteFile(file, fileData, 0o600); err != nil {
			slog.Warn("wui: service args write", "plugin", p.Name, "service", id, "error", err)
			continue
		}
		// Publish the serve into settings as <plugin>/auto: the stt default
		// then means "follow the mounted model" and can never disagree with
		// the card's pick — the two-place config that mis-fired this morning.
		// The catalog carries the tts model too: an enable-published
		// tts.default would strand on an auto-only catalog, since ResolveTTS's
		// match reads the entry.
		if model != "" {
			publish := serveAudioProvider(p.Name, obj)
			if err := config.UpsertAudioProvider(publish); err != nil {
				slog.Warn("wui: serve provider publish", "plugin", p.Name, "error", err)
			} else if err := config.SaveSTTDefault(p.Name, "auto"); err != nil {
				slog.Warn("wui: stt auto publish", "plugin", p.Name, "error", err)
			}
			// A freshly mounted synthesis model takes tts.default back: a
			// first install has no tts default at all, and without this the
			// voice entry stays gated off no matter what the card mounts.
			if ttsModel, _ := obj["ttsModel"].(string); strings.TrimSpace(ttsModel) != "" {
				if err := config.SaveTTSDefault(p.Name, strings.TrimSpace(ttsModel), userSettingsVoice(p.Name)); err != nil {
					slog.Warn("wui: tts auto publish", "plugin", p.Name, "error", err)
				}
			}
		}
		if services == nil {
			continue
		}
		var err error
		if model == "" {
			err = services.StopService(p.Name, id)
		} else {
			err = services.Restart(p.Name, id)
		}
		if err != nil {
			slog.Warn("wui: service apply", "plugin", p.Name, "service", id, "error", err)
		}
	}
}

// serviceArgsFromConfig renders the args file lines for one config, in the
// speech serve vocabulary: serve --host H --port P [--device D] [MODEL]
// [TTS] [silero-vad] [re-use]. The fallbacks are the protocol module's
// normalizeConfig ones (host, port, backend, device, the two switches), so
// what the module shows as its config and what the daemon runs can never
// disagree. The model catalog is deliberately not checked here: an unknown
// model is the module's log-worthy surprise, but a spawn is still wanted and
// serve's own startup error is the surface for a name it cannot load.
func serviceArgsFromConfig(obj map[string]any) []string {
	host := "127.0.0.1"
	if s, ok := obj["host"].(string); ok && s != "" {
		host = s
	}
	port := 8084
	if f, ok := obj["port"].(float64); ok && f >= 1 && f <= 65535 && f == math.Trunc(f) {
		port = int(f)
	}
	backend := ""
	switch obj["backend"] {
	case "cpu", "cuda", "vulkan":
		backend = obj["backend"].(string)
	}
	device := -1
	if f, ok := obj["device"].(float64); ok && f >= 0 && f == math.Trunc(f) && f <= math.MaxInt32 {
		device = int(f)
	}
	skipSilence, noiseRemoval := true, false
	if b, ok := obj["skipSilence"].(bool); ok {
		skipSilence = b
	}
	if b, ok := obj["noiseRemoval"].(bool); ok {
		noiseRemoval = b
	}
	model, _ := obj["model"].(string)

	args := []string{"serve", "--host", host, "--port", strconv.Itoa(port)}
	switch backend {
	case "cpu":
		args = append(args, "--device", "CPU")
	case "cuda":
		if device < 0 {
			device = 0
		}
		args = append(args, "--device", "CUDA"+strconv.Itoa(device))
	case "vulkan":
		if device < 0 {
			device = 0
		}
		args = append(args, "--device", "Vulkan"+strconv.Itoa(device))
	}
	if model != "" {
		// serve's positional model is the catalog's lower-case name, while the
		// API-facing id (and settings' stt entry) is the display form
		// (Qwen3-ASR-1.7B) — passing that here aborts the serve at startup.
		args = append(args, strings.ToLower(strings.TrimSpace(model)))
	}
	if tts, ok := obj["ttsModel"].(string); ok {
		// Unlike STT, lower-casing does not turn a display id into a catalog
		// name (Qwen3-TTS-12Hz-1.7B-CustomVoice lower-cases to something serve
		// rejects); the card stores the catalog name and the trim-and-lower
		// only guards case noise on it. Trimmed before the empty check: a
		// whitespace-only value must not become an empty positional arg.
		if tts = strings.ToLower(strings.TrimSpace(tts)); tts != "" {
			args = append(args, tts)
		}
	}
	if skipSilence {
		args = append(args, "silero-vad")
	}
	if noiseRemoval {
		args = append(args, "re-use")
	}
	return args
}
