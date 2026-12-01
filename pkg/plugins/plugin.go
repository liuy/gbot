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
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ---------------------------------------------------------------------------
// Types — plugin manifest and resolved plugin
// ---------------------------------------------------------------------------

// PluginManifest is the plugin definition read from plugin.json at the plugin
// root. Source: schemas/plugins.ts — PluginSchema.
type PluginManifest struct {
	Name        string                     `json:"name"`
	Version     string                     `json:"version"`
	Description string                     `json:"description,omitempty"` // shown verbatim by the settings plugin list; never translated
	Skills      string                     `json:"skills,omitempty"`      // relative path, e.g. "./skills/"
	McpServers  map[string]json.RawMessage `json:"mcpServers,omitempty"`  // inline server definitions (old path form removed)
	Repls       string                     `json:"repls,omitempty"`       // relative dir of .js files preloaded into the REPL, e.g. "./repl/"
	UI          string                     `json:"ui,omitempty"`          // relative path of the wui card entry module, e.g. "./ui.js"
	Protocol    string                     `json:"protocol,omitempty"`    // relative path of the JS module the daemon host runs, e.g. "./protocol.js"

	// Services declares containers gbot manages with docker compose.
	// Empty means the plugin has nothing to manage.
	Services map[string]*ServiceSpec `json:"services,omitempty"`
}

// ServiceSpec is one managed container declaration in plugin.json.
type ServiceSpec struct {
	Image    string            `json:"image"`
	Volume   *ServiceVolume    `json:"volume,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Ports    []ServicePort     `json:"ports,omitempty"`
	Console  *ServiceConsole   `json:"console,omitempty"`
	KeepData bool              `json:"keepData,omitempty"` // false: disable/uninstall deletes the data dir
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
// Token names the secret whose file content the proxy injects as Bearer.
type ServiceConsole struct {
	Port  int    `json:"port"`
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
// Variable substitution — ${GBOT_PLUGIN_ROOT}, ${GBOT_PLUGIN_DATA}, ${GBOT_CACHE_DIR}
//
// Two-phase strategy:
//   - Phase 1: substitutePluginVars() replaces ${GBOT_PLUGIN_ROOT}/${GBOT_PLUGIN_DATA}/${GBOT_CACHE_DIR}
//     in MCP config values (JSON strings) at load time.
//   - Phase 2: mcp.ExpandConfigEnv() handles remaining ${VAR} references via os.ExpandEnv.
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
)

// substitutePluginVars replaces ${GBOT_PLUGIN_ROOT}, ${GBOT_PLUGIN_DATA} and
// ${GBOT_CACHE_DIR} in a string.
func substitutePluginVars(s, pluginRoot, pluginData, cacheDir string) string {
	s = strings.ReplaceAll(s, "${GBOT_PLUGIN_ROOT}", pluginRoot)
	s = strings.ReplaceAll(s, "${GBOT_PLUGIN_DATA}", pluginData)
	s = strings.ReplaceAll(s, "${GBOT_CACHE_DIR}", cacheDir)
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
	return filepath.Join(home, ".gbot", "plugins", "data")
}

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
		// Dotted entries are state, not plugins (.disabled/ markers); a
		// non-dotted non-plugin dir keeps the warn-and-skip below.
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		pluginRoot := filepath.Join(dir, entry.Name())

		plugin, err := LoadPlugin(pluginRoot)
		if err != nil {
			// Fail open: log and skip broken plugins.
			fmt.Fprintf(os.Stderr, "plugins: skip %s: %v\n", entry.Name(), err)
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
	var manifest PluginManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	if err := manifest.validate(pluginRoot); err != nil {
		return nil, fmt.Errorf("validate manifest: %w", err)
	}
	return &manifest, nil
}
