package plugins

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/liuy/gbot/pkg/hooks"
	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/types"
)

// PluginPieces holds one plugin's parsed four-piece content (plus repls),
// for reload reporting at per-plugin granularity.
type PluginPieces struct {
	Name     string
	RootPath string
	// Manifest is kept (alongside the parsed pieces) so report rows can
	// tell "surface declared but empty" from "surface not declared".
	Manifest    *PluginManifest
	McpServers  map[string]mcp.ScopedMcpServerConfig
	Hooks       hooks.HooksConfig
	Skills      []types.SkillCommand
	Agents      []types.AgentDefinition
	ReplScripts []ReplScript
	EnvVars     []string
	// Config is the plugin's private config parsed from its data dir
	// (PluginDataDir/config.json). Reading it here — at plugin load, not in
	// the protocol host — makes the reload rescan the single refresh point;
	// the protocol host is its only consumer for now.
	Config   map[string]any
	Protocol *ProtocolModule
}

// FileError names the plugin file a strict parse failed on; the reload
// report uses its Path for the failed row.
type FileError struct {
	Path string
	Err  error
}

func (e *FileError) Error() string { return fmt.Sprintf("%s: %v", e.Path, e.Err) }
func (e *FileError) Unwrap() error { return e.Err }

// LoadPluginPieces discovers plugins (pluginsDir "" = default ~/.gbot/plugins)
// and parses each strictly: unlike LoadAndInitialize, an unreadable or
// JSON-invalid mcp.json / hooks.json / config.json is an ERROR naming the
// file — the manual reload's two-phase contract requires failures, not
// warn-and-skip. Skills, agents and repls keep their tolerant per-item skip
// semantics (same as startup). A disabled plugin (see IsDisabled) is dropped
// before any of its files are read, exactly like LoadAndInitialize.
func LoadPluginPieces(pluginsDir string) ([]*PluginPieces, error) {
	pluginList, err := discoverPieces(pluginsDir)
	if err != nil {
		return nil, err
	}

	var pieces []*PluginPieces
	for _, plugin := range pluginList {
		if skipDisabled(plugin) {
			continue
		}
		p, err := loadPiecesOne(plugin, true)
		if err != nil {
			return nil, err
		}
		pieces = append(pieces, p)
	}
	return pieces, nil
}

// LoadPluginPiecesTolerant is the pieces source for the service Manager:
// a plugin whose config.json or hooks.json is broken must still appear here,
// or the Manager would mistake it for uninstalled and stop its process (the
// boot path runs such a plugin with nil config/hooks). A plugin that fails
// for another reason is skipped with a warning. Discovery failures are
// returned: an empty list read as "no plugins" would make every tracked
// plugin look gone. A disabled plugin is dropped like in LoadPluginPieces,
// which is what stops its process on the next reconcile.
func LoadPluginPiecesTolerant(pluginsDir string) ([]*PluginPieces, error) {
	pluginList, err := discoverPieces(pluginsDir)
	if err != nil {
		return nil, err
	}

	var pieces []*PluginPieces
	for _, plugin := range pluginList {
		if skipDisabled(plugin) {
			continue
		}
		p, err := loadPiecesOne(plugin, false)
		if err != nil {
			slog.Warn("plugins: skip plugin", "name", plugin.Name, "error", err)
			continue
		}
		pieces = append(pieces, p)
	}
	return pieces, nil
}

func discoverPieces(pluginsDir string) ([]*ResolvedPlugin, error) {
	var pluginList []*ResolvedPlugin
	var err error
	if pluginsDir == "" {
		pluginList, err = DiscoverPlugins()
	} else {
		pluginList, err = discoverPluginsFromDir(pluginsDir)
	}
	if err != nil {
		return nil, fmt.Errorf("plugins: discover: %w", err)
	}
	return pluginList, nil
}

func loadPiecesOne(plugin *ResolvedPlugin, strict bool) (*PluginPieces, error) {
	// Strict config.json: content that cannot produce a parse fails the load
	// naming the file (same contract as the manifest — a bad config must be
	// visible, not silently treated as "unconfigured"); a missing or blank
	// file is the normal no-config state. Read once here and shared by the
	// pieces and the protocol module — the reload path never re-reads.
	// The tolerant path degrades to nil config with a warning (the boot
	// path's rule): the plugin must stay in the list, unconfigured.
	cfg, err := LoadPluginConfig(plugin.Name)
	if err != nil {
		if strict {
			return nil, err
		}
		slog.Warn("plugins: config unreadable, services continue unconfigured", "plugin", plugin.Name, "error", err)
	}
	p := &PluginPieces{
		Name:        plugin.Name,
		RootPath:    plugin.RootPath,
		Manifest:    plugin.Manifest,
		McpServers:  make(map[string]mcp.ScopedMcpServerConfig),
		EnvVars:     pluginEnvVars(plugin.RootPath, plugin.Name),
		Skills:      loadSkills(plugin),
		Agents:      loadAgents(plugin),
		ReplScripts: loadReplScripts(plugin),
		Config:      cfg,
		Protocol:    protocolModule(plugin, cfg),
	}

	// Strict inline mcpServers: the tolerant path (loadMcpServers) warns and
	// skips; the reload contract requires a hard error naming the manifest.
	servers, err := parseMcpServers(plugin.Name, plugin.RootPath, plugin.Manifest, strict)
	if err != nil {
		return nil, err
	}
	p.McpServers = servers

	// Strict hooks.json: unreadable-but-present or unparseable content is an
	// error (the tolerant path warns and returns nil). A missing file is the
	// normal no-hooks state, not an error. The tolerant path warns and keeps
	// the plugin without hooks, mirroring loadHooks at boot.
	hooksPath := filepath.Join(plugin.RootPath, "hooks", "hooks.json")
	if data, err := os.ReadFile(hooksPath); err == nil {
		var wrapper pluginHookFile
		if jsonErr := json.Unmarshal(data, &wrapper); jsonErr == nil && wrapper.Hooks != nil {
			p.Hooks = attachPluginContext(wrapper.Hooks, plugin.RootPath)
		} else {
			var bare hooks.HooksConfig
			if bareErr := json.Unmarshal(data, &bare); bareErr == nil {
				p.Hooks = attachPluginContext(bare, plugin.RootPath)
			} else if strict {
				return nil, &FileError{Path: hooksPath, Err: fmt.Errorf("invalid hooks.json: %w", bareErr)}
			} else {
				slog.Warn("plugins: hooks unreadable, services continue without hooks", "plugin", plugin.Name, "path", hooksPath, "error", bareErr)
			}
		}
	} else if !os.IsNotExist(err) {
		if strict {
			return nil, &FileError{Path: hooksPath, Err: fmt.Errorf("read hooks.json: %w", err)}
		}
		slog.Warn("plugins: hooks unreadable, services continue without hooks", "plugin", plugin.Name, "path", hooksPath, "error", err)
	}

	return p, nil
}

// ResolveMcpServers re-reads the plugin's MCP block against the secrets and
// state.json on disk right now. The Manager calls it when a service reaches
// ready: the load-time parse omitted servers whose placeholders could not
// resolve yet.
func (p *PluginPieces) ResolveMcpServers() map[string]mcp.ScopedMcpServerConfig {
	return loadMcpServersFor(p.Name, p.RootPath, p.Manifest)
}

// maxPluginConfigBytes bounds config.json. The protocol host has no file
// access by design and this file is the plugin's only private-data channel,
// so its content is handed to the daemon's JS host wholesale — a runaway
// file must be stopped at the system boundary, not inside the VM.
const maxPluginConfigBytes = 1 << 20

// MaxPluginConfigBytes is the write-side name of the same ceiling: the wui's
// config PUT must bound the body by the byte count the load path enforces,
// and two literals would drift.
const MaxPluginConfigBytes = maxPluginConfigBytes

// LoadPluginConfig reads the plugin's private config from
// PluginDataDir(name)/config.json. A missing or blank file means "no
// config" (nil) — most plugins have none. A present file that cannot be
// parsed is a *FileError: the strict loader's contract requires naming the
// file instead of warn-and-skip, so a bad config is visible to the user.
// Exported because the wui enable route re-reads the config to republish the
// serve settings, and it must go through this one reader (size ceiling,
// blank-is-nil, FileError contract) so the two paths cannot drift.
func LoadPluginConfig(pluginName string) (map[string]any, error) {
	path := filepath.Join(PluginDataDir(pluginName), "config.json")
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, &FileError{Path: path, Err: fmt.Errorf("read config.json: %w", err)}
	}
	if info.Size() > maxPluginConfigBytes {
		return nil, &FileError{Path: path, Err: fmt.Errorf("config.json is %d bytes, exceeds the %d-byte limit", info.Size(), maxPluginConfigBytes)}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, &FileError{Path: path, Err: fmt.Errorf("read config.json: %w", err)}
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var cfg map[string]any
	if err := json.Unmarshal(trimmed, &cfg); err != nil {
		return nil, &FileError{Path: path, Err: fmt.Errorf("invalid config.json: %w", err)}
	}
	return cfg, nil
}
