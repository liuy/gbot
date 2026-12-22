// Package plugins implements plugin discovery and loading for gbot.
//
// Source reference:
//   - src/services/mcp/mcpPluginIntegration.ts — TS plugin integration
//   - src/schemas/plugins.ts — Plugin manifest schemas
//
// Plugin directory: ~/.gbot/plugins/{name}/plugin.json
// Discovery: simple directory scan, no installed_plugins.json.
package plugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// ---------------------------------------------------------------------------
// Types — plugin manifest and resolved plugin
// ---------------------------------------------------------------------------

// PluginManifest is the plugin definition read from plugin.json at the plugin
// root, with the manifest's `platforms` override for the running GOOS (a
// partial manifest, deep-merged over the base) already folded in. Source:
// schemas/plugins.ts — PluginSchema.
type PluginManifest struct {
	Name        string                     `json:"name"`
	Version     string                     `json:"version"`
	Description string                     `json:"description,omitempty"` // shown verbatim by the settings plugin list; never translated
	Skills      string                     `json:"skills,omitempty"`      // relative path, e.g. "./skills/"
	McpServers  map[string]json.RawMessage `json:"mcpServers,omitempty"`  // inline server definitions (old path form removed)
	Repls       string                     `json:"repls,omitempty"`       // relative dir of .js files preloaded into the REPL, e.g. "./repl/"
	UI          string                     `json:"ui,omitempty"`          // relative path of the wui card entry module, e.g. "./ui.js"
	Protocol    string                     `json:"protocol,omitempty"`    // relative path of the JS module the daemon host runs, e.g. "./protocol.js"

	// Services declares local services gbot manages: a binary runs as a
	// managed process, an image runs under docker compose. Empty means the
	// plugin has nothing to manage.
	Services map[string]*ServiceSpec `json:"services,omitempty"`
}

// ServiceSpec is one managed local service declaration in plugin.json: either
// a binary run as a process (Binary) or an image run under docker compose
// (Image) — validation enforces exactly one of the two.
type ServiceSpec struct {
	Binary   *ServiceBinary    `json:"binary"`
	Image    string            `json:"image"`
	Volume   *ServiceVolume    `json:"volume,omitempty"`
	Ports    []ServicePort     `json:"ports,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Health   string            `json:"health"`
	DataDir  string            `json:"dataDir,omitempty"` // relative to the plugin data dir (binary shape)
	Console  *ServiceConsole   `json:"console,omitempty"`
	KeepData bool              `json:"keepData,omitempty"` // false: disable/uninstall deletes dataDir/volume.from
	// ArgsFile (binary shape) points the spawn at <plugin data dir>/args:
	// one arg per line, blank lines and #-comments skipped, appended after
	// the static Args. The file is how a config route (the speech card's
	// PUT) feeds per-user arguments to a manifest it cannot edit; a missing
	// or args-less file means the service is not wanted right now, so the
	// Manager skips the spawn instead of starting a headless process.
	ArgsFile bool `json:"argsFile,omitempty"`
	// Lifecycle "detach" takes the service out of the daemon's ownership: a
	// still-serving process survives daemon exit and the next boot registers
	// it off the health probe instead of spawning a second one against the
	// taken port. This exists for the speech serve, whose GPU memory the
	// driver reclaims too slowly for a kill-then-respawn across a daemon
	// restart: the replacement allocates before the old process is gone and
	// dies of CUDA OOM. Empty or "managed" is the default kill-and-respawn.
	Lifecycle string `json:"lifecycle,omitempty"`
}

// ServiceArgsFileName is the args file an ArgsFile service reads at spawn,
// inside the plugin data dir (the file the wui config route writes).
const ServiceArgsFileName = "args"

// ServiceBinary is the release artifact installed once into the bin dir
// (~/.gbot/bin) and then runs. A binary with url/sha256sums is fetched by the
// Windows installer, make install or the runtime installer, which are the
// only fetchers; with both empty it is a locally built one the user placed
// in the bin dir themselves (the daemon only ever looks it up there). url
// carries ${OS}/${ARCH}/${EXE} for those installers.
type ServiceBinary struct {
	Name       string `json:"name"`
	Version    string `json:"version"`
	URL        string `json:"url"`
	SHA256Sums string `json:"sha256sums"`
	// Args are passed to the binary at spawn. Test fixtures drive their fake
	// server's behavior flags through this; production manifests usually
	// configure services via env instead.
	Args []string `json:"args,omitempty"`
}

// ServiceVolume is a bind mount; From must stay inside the plugin data dir
// (validate enforces it: a manifest must not mount arbitrary host paths).
type ServiceVolume struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// ServicePort publishes one container port. Ports[0] is the managed endpoint
// (health probe, MCP, console proxy all hit that loopback binding).
type ServicePort struct {
	Container int    `json:"container"`
	HostIP    string `json:"hostIp"`
	HostPort  int    `json:"hostPort,omitempty"` // 0 = let docker pick
}

// ServiceConsole asks gbot to run a login-free reverse proxy for the service.
// Token names the secret whose file content the proxy injects as Bearer. Port
// is the container shape's console endpoint and must equal ports[0].container;
// the binary shape proxies the process's own port, so it declares only Token.
type ServiceConsole struct {
	Port  int    `json:"port,omitempty"`
	Token string `json:"token"`
}

// ReplScript is one plugin-supplied JS file evaluated into the REPL globals
// after tools/ALL_TOOLS/image are registered, so scripts can build harness
// helpers over tools.* (e.g. a browser.* namespace wrapping playwright tools).
type ReplScript struct {
	Plugin string // owning plugin name, e.g. "browser-use"
	Name   string // file base name, e.g. "harness.js"
	Source string // file content
}

// ResolvedPlugin is a fully discovered plugin with loaded manifest.
type ResolvedPlugin struct {
	Name     string          // directory name, e.g. "oh-my-claudecode"
	RootPath string          // absolute path, e.g. ~/.gbot/plugins/oh-my-claudecode/
	Manifest *PluginManifest // loaded manifest (nil if missing)
}

// ---------------------------------------------------------------------------
// Variable substitution — ${GBOT_PLUGIN_ROOT}, ${GBOT_PLUGIN_DATA},
// ${GBOT_CACHE_DIR}, ${GBOT_PROXY}
//
// Two-phase strategy:
//   - Phase 1: substitutePluginVars() replaces ${GBOT_PLUGIN_ROOT}/${GBOT_PLUGIN_DATA}/
//     ${GBOT_CACHE_DIR}/${GBOT_PROXY} in MCP config values (JSON strings) at load time.
//   - Phase 2: mcp.ExpandConfigEnv() handles remaining ${VAR} references via os.ExpandEnv —
//     for settings.json servers only. Plugin servers get no Phase 2, so a plugin var
//     must be one of the four.
//
// Hook commands use $GBOT_PLUGIN_ROOT (no braces) — expanded by bash at runtime
// via env injection, not string replacement.
// ---------------------------------------------------------------------------

const (
	// EnvVarPluginRoot is the environment variable for the plugin install directory.
	// Source: TS CLAUDE_PLUGIN_ROOT → GBOT_PLUGIN_ROOT for gbot.
	EnvVarPluginRoot = "GBOT_PLUGIN_ROOT"

	// EnvVarPluginData is the environment variable for the plugin data directory.
	EnvVarPluginData = "GBOT_PLUGIN_DATA"

	// EnvVarCacheDir is the environment variable for the gbot cache directory
	// (same root as pkg/media, so plugin-written artifacts join the 30-day sweep).
	EnvVarCacheDir = "GBOT_CACHE_DIR"

	// EnvVarProxy carries the user's proxy URL (settings web.proxy, the value
	// the web tool already uses) to plugin processes; manifests reference it
	// as ${GBOT_PROXY}. The browser plugin hands it to playwright-mcp as
	// PLAYWRIGHT_MCP_PROXY_SERVER. Empty = no proxy.
	EnvVarProxy = "GBOT_PROXY"
)

// webProxy is the published settings value. Atomic: the reload goroutine
// stores it while the Manager's drain goroutine re-parses manifests; a
// never-stored value loads as "" (no proxy).
var webProxy atomic.Value // string

// SetWebProxy publishes settings web.proxy ("" = none) — called at the two
// points a config comes into existence, boot and reload Phase 0, always
// before any manifest is parsed.
func SetWebProxy(url string) { webProxy.Store(url) }

// WebProxy is the published proxy URL, "" when none is configured.
func WebProxy() string {
	s, _ := webProxy.Load().(string)
	return s
}

// substitutePluginVars replaces ${GBOT_PLUGIN_ROOT}, ${GBOT_PLUGIN_DATA},
// ${GBOT_CACHE_DIR} and ${GBOT_PROXY} in a string.
func substitutePluginVars(s, pluginRoot, pluginData, cacheDir, proxy string) string {
	s = strings.ReplaceAll(s, "${GBOT_PLUGIN_ROOT}", pluginRoot)
	s = strings.ReplaceAll(s, "${GBOT_PLUGIN_DATA}", pluginData)
	s = strings.ReplaceAll(s, "${GBOT_CACHE_DIR}", cacheDir)
	s = strings.ReplaceAll(s, "${GBOT_PROXY}", proxy)
	return s
}

// pluginEnvVars returns environment variable entries for a plugin. It reads
// HOME at call time on purpose: it only runs on the synchronous boot/reload
// path, whose lifetime is bounded by the call — unlike the Manager's drain
// goroutine, which can run after the launching HOME is gone.
func pluginEnvVars(pluginRoot, pluginName string) []string {
	dataDir := PluginDataDir(pluginName)
	return []string{
		EnvVarPluginRoot + "=" + pluginRoot,
		EnvVarPluginData + "=" + dataDir,
		EnvVarCacheDir + "=" + CacheDir(),
		EnvVarProxy + "=" + WebProxy(),
	}
}

// ---------------------------------------------------------------------------
// Path helpers
// ---------------------------------------------------------------------------

// pluginsDirOverride allows tests to override the plugins directory.
// When non-empty, PluginsDir() returns this value instead of computing from home.
var pluginsDirOverride string

// PluginsDir returns the plugin installation directory (~/.gbot/plugins/).
func PluginsDir() (string, error) {
	if pluginsDirOverride != "" {
		return pluginsDirOverride, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("plugins: home dir: %w", err)
	}
	return filepath.Join(home, ".gbot", "plugins"), nil
}

// PluginDataDir returns the plugin data directory (~/.gbot/plugins/data/{name}/).
// It resolves HOME on every call, so only caller-bounded synchronous paths may
// use it (plugin env, manifest validation, MCP loading). The Manager's drain
// goroutine outlives the HOME it was built under and must go through the root
// captured in NewServiceManager (Manager.dataDir) instead — which is why the
// root itself is a separate lookup.
func PluginDataDir(pluginName string) string {
	return filepath.Join(pluginDataRoot(), pluginName)
}

func pluginDataRoot() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".gbot", "plugins", pluginDataDirName)
}

// pluginDataDirName reserves one entry beside the plugins: the plugin data
// root. Discovery must never treat it as a plugin candidate.
const pluginDataDirName = "data"

// CacheDir returns the gbot cache directory (~/.gbot/cache/), same root as
// pkg/media's Store so plugin artifacts share the 30-day LRU sweep. Same HOME
// caveat as PluginDataDir: synchronous paths only.
func CacheDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".gbot", "cache")
}

// ---------------------------------------------------------------------------
// Discovery — directory scan of ~/.gbot/plugins/
// ---------------------------------------------------------------------------

// DiscoverPlugins scans the plugin directory for valid plugins.
// A valid plugin has a plugin.json file at its root.
func DiscoverPlugins() ([]*ResolvedPlugin, error) {
	dir, err := PluginsDir()
	if err != nil {
		return nil, err
	}
	return DiscoverPluginsFromDir(dir)
}

// DiscoverPluginsFromDir is DiscoverPlugins against an explicit directory
// (used by the wui plugin routes' test seam).
func DiscoverPluginsFromDir(dir string) ([]*ResolvedPlugin, error) {
	return discoverPluginsFromDir(dir)
}

// discoverPluginsFromDir scans a directory for valid plugins.
func discoverPluginsFromDir(dir string) ([]*ResolvedPlugin, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil // no plugins directory → empty list
		}
		return nil, fmt.Errorf("plugins: read dir %s: %w", dir, err)
	}

	var plugins []*ResolvedPlugin
	for _, entry := range entries {
		// Dotted entries are state (.disabled/ markers); the data root is
		// reserved — neither is ever a plugin candidate.
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || entry.Name() == pluginDataDirName {
			continue
		}
		pluginRoot := filepath.Join(dir, entry.Name())

		plugin, err := LoadPlugin(pluginRoot)
		if err != nil {
			// No manifest = not a plugin (a directory someone left there);
			// only a manifest that exists but fails is a real problem, and
			// it belongs in the daemon log, never on the user's terminal.
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			slog.Warn("plugins: skip", "name", entry.Name(), "error", err)
			continue
		}
		plugins = append(plugins, plugin)
	}
	return plugins, nil
}

// ---------------------------------------------------------------------------
// Loading — manifest parsing
// ---------------------------------------------------------------------------

// LoadPlugin loads a single plugin from its root directory.
func LoadPlugin(rootPath string) (*ResolvedPlugin, error) {
	name := filepath.Base(rootPath)
	manifest, err := LoadManifest(rootPath)
	if err != nil {
		return nil, fmt.Errorf("load plugin %s: %w", name, err)
	}
	return &ResolvedPlugin{
		Name:     name,
		RootPath: rootPath,
		Manifest: manifest,
	}, nil
}

// LoadManifest reads and parses the plugin manifest.
func LoadManifest(pluginRoot string) (*PluginManifest, error) {
	path := filepath.Join(pluginRoot, "plugin.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	data, err = applyPlatformOverride(data, platformKey)
	if err != nil {
		if errors.Is(err, errParseManifest) {
			return nil, err
		}
		return nil, fmt.Errorf("platform override: %w", err)
	}
	var manifest PluginManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	if err := manifest.validate(pluginRoot); err != nil {
		return nil, fmt.Errorf("validate manifest: %w", err)
	}
	return &manifest, nil
}
