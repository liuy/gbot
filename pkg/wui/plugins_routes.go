package wui

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/liuy/gbot/pkg/plugins"
	"github.com/liuy/gbot/pkg/transport"
)

// pluginCard describes one plugin that provides a live pipe — the payload
// of GET /api/plugins and the wui sidebar's opt-in section. UIHash rides
// along so the card host can record it at mount time (the lazy update check's
// baseline) and build the cache-busted re-import URL.
type pluginCard struct {
	Name    string `json:"name"`
	UI      string `json:"ui"`
	UIHash  string `json:"uiHash"`
	Running bool   `json:"running"`
}

// runningState is the seam route tests use to fake transport presence.
var runningState = func(hub *transport.Hub, plugin string) bool {
	return hub != nil && hub.Connected(plugin)
}

// discoverPluginsFn is the seam route tests use to point discovery at a
// fixture tree without touching the global plugins dir.
var discoverPluginsFn = plugins.DiscoverPlugins

// RegisterPluginRoutes mounts the plugin live-card endpoints:
//
//	GET /api/plugins                       → [{name, ui, running}]
//	GET /plugins/{name}/ui                 → the plugin's declared UI entry module (same-origin)
//	GET /plugins/{name}/assets/{path...}   → files under the plugin's assets/ dir (vendored deps, same-origin)
//	GET /plugins/icon?src=…                → an http(s) icon mirrored same-origin through the disk cache
//	GET  /api/plugins/apps/runtimes        → the apps connector's install state (see plugins_runtime.go)
//	POST /api/plugins/apps/runtimes/install → start the on-demand connector install
//	PUT /api/plugins/{name}/config         → write the plugin's private config.json (see plugins_config_route.go)
//
// Both re-scan the plugin dir per request so a manual plugin reload needs no
// daemon restart. Only plugins declaring service processes are listed; the
// running bit comes from the transport hub (process up AND wired). services
// carries the Manager calls the config PUT uses to apply an argsFile
// service's config (Restart/StopService); nil is allowed and skips them.
func RegisterPluginRoutes(mux *http.ServeMux, hub *transport.Hub, services ServiceControl) {
	mux.HandleFunc("GET /api/plugins", servePluginList(hub))
	mux.HandleFunc("GET /plugins/{name}/ui", servePluginUI)
	mux.HandleFunc("GET /plugins/{name}/assets/{path...}", servePluginAsset)
	mux.HandleFunc("GET /plugins/icon", serveIcon)
	mux.HandleFunc("GET /api/plugins/apps/runtimes", serveAppsRuntime)
	mux.HandleFunc("POST /api/plugins/apps/runtimes/install", serveAppsRuntimeInstall)
	mux.HandleFunc("PUT /api/plugins/{name}/config", servePluginConfigPut(services))
}

func servePluginList(hub *transport.Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cards, err := discoverPluginCards(hub)
		if err != nil {
			http.Error(w, "plugin scan failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if err := json.NewEncoder(w).Encode(cards); err != nil {
			slog.Warn("wui: plugin list encode", "error", err)
		}
	}
}

// uiRoutePath is the stable URL the wui host imports for every plugin; the
// manifest's relative "ui" path never leaks into URLs.
const uiRoutePath = "/ui"

func servePluginUI(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	// {name} is a single path segment by mux pattern, and the resolved
	// plugin must exist — together that closes path traversal on the URL
	// side. The manifest's ui path is additionally confined to the plugin
	// root below.
	plugin, ok := findPluginByName(name)
	if !ok || plugin.Manifest == nil || plugin.Manifest.UI == "" {
		http.NotFound(w, r)
		return
	}
	file := resolveUIFile(plugin.RootPath, plugin.Manifest.UI)
	if file == "" {
		http.NotFound(w, r)
		return
	}
	data, err := os.ReadFile(file)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	if _, err := w.Write(data); err != nil {
		slog.Warn("wui: plugin ui write", "plugin", name, "error", err)
	}
}

// resolveUIFile maps the manifest's declared ui path to a file inside the
// plugin root; anything escaping the root (absolute or ../) is rejected.
func resolveUIFile(root, ui string) string {
	if filepath.IsAbs(ui) {
		return ""
	}
	file := filepath.Clean(filepath.Join(root, ui))
	rel, err := filepath.Rel(root, file)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return ""
	}
	return file
}

// servePluginAsset serves one file from a plugin's assets/ dir — vendored
// dependencies the UI module imports relatively (the terminal plugin's
// xterm.js). Without this route only the manifest's ui file is reachable.
func servePluginAsset(w http.ResponseWriter, r *http.Request) {
	plugin, ok := findPluginByName(r.PathValue("name"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	file := resolveAssetFile(plugin.RootPath, r.PathValue("path"))
	if file == "" {
		http.NotFound(w, r)
		return
	}
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(file)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", assetContentType(file))
	// no-cache rather than the ui route's no-store: the bundle is large, so
	// a 304 saves the bytes, while the per-request revalidation still shows
	// a plugin update at once.
	w.Header().Set("Cache-Control", "no-cache")
	// The representation depends on Accept-Encoding, so Vary goes on both
	// encodings' responses or a shared cache could serve gzip bytes to a
	// client that never asked.
	w.Header().Set("Vary", "Accept-Encoding")
	if gzipEligible(r, f, info, pluginAssetGzipMinSize) {
		serveArtifactGzipped(w, r, f, info)
		return
	}
	http.ServeContent(w, r, filepath.Base(file), info.ModTime(), f)
}

// pluginAssetGzipMinSize is the floor under which an asset keeps the
// identity path. The shared gzip LRU holds three entries, so every
// compressed asset displaces an artifact representation — kilobyte-scale
// ui.js files must not buy 6KB with a cache slot, while the bundles this
// floor targets (xterm.js is 350KB → 110KB at BestSpeed) are the card's
// cold-start cost and repay it.
const pluginAssetGzipMinSize = 64 << 10

// resolveAssetFile maps the request's path under a plugin's assets/ dir;
// anything escaping that dir (absolute or ../) is rejected — as is an empty
// path, which resolves to the dir itself.
func resolveAssetFile(root, rel string) string {
	if filepath.IsAbs(rel) {
		return ""
	}
	file := filepath.Clean(filepath.Join(root, "assets", rel))
	inside, err := filepath.Rel(filepath.Join(root, "assets"), file)
	if err != nil || inside == "." || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
		return ""
	}
	return file
}

// uiHashOf is the ui.js content fingerprint the wui ships with both plugin
// payloads: sha256 truncated to 8 hex chars, "" when the plugin declares no ui
// file (or the declared file is unreadable — the ui route 404s those too, so
// no card could have mounted one). Computed per request on purpose: the value
// exists to notice an on-disk edit, and a cache in front of it would freeze
// exactly the staleness it is here to expose. ui.js files are kilobytes, so
// the per-request stat+read is noise.
func uiHashOf(p *plugins.ResolvedPlugin) string {
	if p.Manifest == nil || p.Manifest.UI == "" {
		return ""
	}
	file := resolveUIFile(p.RootPath, p.Manifest.UI)
	if file == "" {
		return ""
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:4])
}

func assetContentType(file string) string {
	switch filepath.Ext(file) {
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	}
	if ct := mime.TypeByExtension(filepath.Ext(file)); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

func discoverPluginCards(hub *transport.Hub) ([]pluginCard, error) {
	list, err := discoverPluginsFn()
	if err != nil {
		return nil, err
	}
	var cards []pluginCard
	for _, p := range list {
		// A disabled plugin's protocol host never boots, so the sidebar must
		// not offer a card for it (the settings page still lists it, to
		// re-enable). The marker is looked up beside the plugin, like the
		// loaders do.
		if p.Manifest == nil || p.Manifest.Protocol == "" || plugins.IsDisabled(filepath.Dir(p.RootPath), p.Name) {
			continue
		}
		cards = append(cards, pluginCard{
			Name:    p.Name,
			UI:      "/plugins/" + p.Name + uiRoutePath,
			UIHash:  uiHashOf(p),
			Running: runningState(hub, p.Name),
		})
	}
	return cards, nil
}

func findPluginByName(name string) (*plugins.ResolvedPlugin, bool) {
	if name == "" || name != filepath.Base(name) {
		return nil, false
	}
	list, err := discoverPluginsFn()
	if err != nil {
		return nil, false
	}
	for _, p := range list {
		if p.Name == name {
			return p, true
		}
	}
	return nil, false
}
