package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/liuy/gbot/pkg/hooks"
	"github.com/liuy/gbot/pkg/markdown"
	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/skills"
	"github.com/liuy/gbot/pkg/types"
)

// ---------------------------------------------------------------------------
// LoadedPlugins — aggregate result from all plugins
// ---------------------------------------------------------------------------

// LoadedPlugins holds everything loaded from all discovered plugins.
type LoadedPlugins struct {
	McpServers  map[string]mcp.ScopedMcpServerConfig
	Hooks       hooks.HooksConfig
	Skills      []types.SkillCommand
	Agents      []types.AgentDefinition
	ReplScripts []ReplScript
	EnvVars     []string
	Protocols   []ProtocolModule
}

// ---------------------------------------------------------------------------
// LoadAndInitialize — top-level orchestrator
//
// Source: mcpPluginIntegration.ts — loadAndInitializePlugins
// Discovers all plugins, loads their MCP servers, hooks, skills, agents.
// ---------------------------------------------------------------------------

// LoadAndInitialize discovers and loads all enabled plugins.
// Returns nil (not error) if no plugins found — caller should treat as no-op.
//
// A disabled plugin (see IsDisabled: a marker file beside the plugins) is
// skipped entirely — no MCP servers, hooks, skills, or agents loaded.
func LoadAndInitialize(ctx context.Context, cwd string) (*LoadedPlugins, error) {
	pluginList, err := DiscoverPlugins()
	if err != nil {
		return nil, fmt.Errorf("plugins: discover: %w", err)
	}
	if len(pluginList) == 0 {
		return nil, nil
	}

	result := &LoadedPlugins{
		McpServers: make(map[string]mcp.ScopedMcpServerConfig),
	}

	for _, plugin := range pluginList {
		if skipDisabled(plugin) {
			continue
		}
		slog.Info("plugins: loading", "name", plugin.Name, "version", plugin.Manifest.Version)

		// Collect env vars for all plugins
		result.EnvVars = append(result.EnvVars, pluginEnvVars(plugin.RootPath, plugin.Name)...)

		// Load MCP servers
		maps.Copy(result.McpServers, loadMcpServers(plugin))

		// Load hooks
		result.Hooks = MergeHooks(result.Hooks, loadHooks(plugin))

		// Load skills
		result.Skills = append(result.Skills, loadSkills(plugin)...)

		// Load REPL harness scripts
		result.ReplScripts = append(result.ReplScripts, loadReplScripts(plugin)...)

		// Load agents
		result.Agents = append(result.Agents, loadAgents(plugin)...)

		// Collect declared protocol modules (loaded by the transport wiring)
		if pm := bootProtocolModule(plugin); pm != nil {
			result.Protocols = append(result.Protocols, *pm)
		}
	}

	return result, nil
}

// ---------------------------------------------------------------------------
// loadMcpServers — read the manifest's MCP block, substitute vars, wrap as
// ScopedMcpServerConfig
//
// Source: mcpPluginIntegration.ts:281-350 — resolveMcpServerConfig
// ---------------------------------------------------------------------------

// loadMcpServers is LoadAndInitialize's entry point.
func loadMcpServers(plugin *ResolvedPlugin) map[string]mcp.ScopedMcpServerConfig {
	return loadMcpServersFor(plugin.Name, plugin.RootPath, plugin.Manifest)
}

// loadMcpServersFor is the warn-and-skip parse both loading paths share; the
// strict reload path calls parseMcpServers directly for its FileError form.
func loadMcpServersFor(pluginName, pluginRoot string, m *PluginManifest) map[string]mcp.ScopedMcpServerConfig {
	servers, _ := parseMcpServers(pluginName, pluginRoot, m, false)
	return servers
}

// parseMcpServers reads mcpServers, expands plugin vars, resolves
// ${secret:*}/${service.*} from disk and unmarshals each server. A server
// with unresolved placeholders is omitted with a warning: "service not up
// yet" is a timing state, not a configuration error (typos are caught by
// manifest validation). Only a server that resolves but fails
// UnmarshalServerConfig is an error, and only when strict.
func parseMcpServers(pluginName, pluginRoot string, m *PluginManifest, strict bool) (map[string]mcp.ScopedMcpServerConfig, error) {
	result := make(map[string]mcp.ScopedMcpServerConfig)
	if m == nil {
		return result, nil
	}

	pluginData := PluginDataDir(pluginName)
	manifestPath := filepath.Join(pluginRoot, "plugin.json")

	for serverName, rawMsg := range m.McpServers {
		// Substitute ${GBOT_PLUGIN_ROOT} in the raw JSON before parsing —
		// the values live in the manifest now, but the var-substitution
		// contract from the old .mcp.json file form carries over unchanged.
		// The values are spliced into JSON text, so a Windows home's
		// backslashes (C:\Users → \U) must be escaped or the server config
		// is dropped as an invalid escape sequence.
		raw, err := json.Marshal(rawMsg)
		if err != nil {
			if strict {
				return nil, &FileError{Path: manifestPath, Err: fmt.Errorf("re-marshal server %q: %w", serverName, err)}
			}
			slog.Warn("plugins: re-marshal server config", "plugin", pluginName, "server", serverName, "error", err)
			continue
		}
		expanded := substitutePluginVars(string(raw), jsonLiteral(pluginRoot), jsonLiteral(pluginData), jsonLiteral(CacheDir()), jsonLiteral(WebProxy()))
		resolved, unresolved := resolveManifestVars(expanded, pluginData)
		if len(unresolved) > 0 {
			slog.Warn("plugins: mcp server waits for service/secret", "plugin", pluginName, "server", serverName, "placeholders", unresolved)
			continue
		}

		srvCfg, err := mcp.UnmarshalServerConfig(json.RawMessage(resolved))
		if err != nil {
			if strict {
				return nil, &FileError{Path: manifestPath, Err: fmt.Errorf("invalid server %q: %w", serverName, err)}
			}
			slog.Warn("plugins: invalid server config", "plugin", pluginName, "server", serverName, "error", err)
			continue
		}
		dropEmptyHeaders(srvCfg)

		// Inject GBOT_PLUGIN_ROOT into server env
		injectPluginEnv(srvCfg, pluginRoot, pluginData)

		// Scoped name: plugin:{pluginName}:{serverName}
		scopedName := fmt.Sprintf("plugin:%s:%s", pluginName, serverName)

		result[scopedName] = mcp.ScopedMcpServerConfig{
			Config:       srvCfg,
			Scope:        mcp.ScopeDynamic,
			PluginSource: scopedName,
		}
	}

	return result, nil
}

// dropEmptyHeaders removes header keys whose value is "": a manifest that
// declares an empty Authorization must send no header at all rather than an
// empty bearer, which a gateway reads as a refused request, not an anonymous one.
func dropEmptyHeaders(cfg mcp.McpServerConfig) {
	var headers map[string]string
	switch c := cfg.(type) {
	case *mcp.HTTPConfig:
		headers = c.Headers
	case *mcp.SSEConfig:
		headers = c.Headers
	case *mcp.WSConfig:
		headers = c.Headers
	}
	for k, v := range headers {
		if v == "" {
			delete(headers, k)
		}
	}
}

var manifestVarRe = regexp.MustCompile(`\$\{(secret:([A-Za-z0-9_-]+)|service\.([A-Za-z0-9_-]+)\.(hostPort|proxyPort|proxyOrigin|dataDir))\}`)

// jsonLiteral escapes a value for splicing into JSON string-literal text.
// json.Marshal is the escaper: strconv.Quote emits \xNN, which JSON rejects.
// Marshaling a string never fails, so the error is not surfaced.
func jsonLiteral(s string) string {
	b, _ := json.Marshal(s)
	return string(b[1 : len(b)-1])
}

// resolveManifestVars fills ${secret:*} and ${service.*} reading disk only
// (secret files, state.json); loading never generates anything. A ${service.*}
// whose service is not up yet stays unresolved and the server is skipped.
// Anything else that looks like ${VAR} is left for mcp.ExpandConfigEnv, which
// only settings.json servers pass through — a plugin var must be one of the
// four substitutePluginVars handles.
func resolveManifestVars(raw, dataDir string) (string, []string) {
	var unresolved []string
	out := manifestVarRe.ReplaceAllStringFunc(raw, func(ph string) string {
		m := manifestVarRe.FindStringSubmatch(ph)
		var value string
		var ok bool
		if m[2] != "" {
			value, ok = readSecret(dataDir, m[2])
		} else {
			value, ok = serviceVar(dataDir, m[4])
		}
		if ok {
			// Spliced into JSON text like the ${GBOT_*} values above; a
			// user-authored secret may carry quotes or backslashes.
			return jsonLiteral(value)
		}
		if !slices.Contains(unresolved, ph) {
			unresolved = append(unresolved, ph)
		}
		return ph
	})
	return out, unresolved
}

// serviceVar reads one field of the service's persisted state. A missing or
// unreadable state.json yields the zero value, which no field accepts (ports
// are positive, dataDir non-empty), so the read error needs no separate branch.
// The state file lives in the plugin data dir, so the placeholder's service id
// plays no part in the lookup.
func serviceVar(dataDir, field string) (string, bool) {
	st, _ := readServiceState(dataDir)
	switch field {
	case "hostPort":
		if st.HostPort > 0 {
			return strconv.Itoa(st.HostPort), true
		}
	case "proxyPort":
		if st.ProxyPort > 0 {
			return strconv.Itoa(st.ProxyPort), true
		}
	case "proxyOrigin":
		if st.ProxyPort > 0 {
			return "http://127.0.0.1:" + strconv.Itoa(st.ProxyPort), true
		}
	case "dataDir":
		if st.DataDir != "" {
			return st.DataDir, true
		}
	}
	return "", false
}

// injectPluginEnv adds GBOT_PLUGIN_ROOT/DATA/PROXY to the MCP server's environment.
func injectPluginEnv(cfg mcp.McpServerConfig, pluginRoot, pluginData string) {
	switch c := cfg.(type) {
	case *mcp.StdioConfig:
		if c.Env == nil {
			c.Env = make(map[string]string)
		}
		c.Env[EnvVarPluginRoot] = pluginRoot
		c.Env[EnvVarPluginData] = pluginData
		c.Env[EnvVarProxy] = WebProxy()
	}
}

// ---------------------------------------------------------------------------
// loadHooks — read hooks/hooks.json, unwrap, attach plugin context
//
// Source: mcpPluginIntegration.ts:351-430 — resolveHooksFromPlugin
// TS PluginHooksSchema wraps hooks in {"description":"...","hooks":{...}}
// ---------------------------------------------------------------------------

// pluginHookFile matches the TS PluginHooksSchema wrapper format.
type pluginHookFile struct {
	Description string            `json:"description"`
	Hooks       hooks.HooksConfig `json:"hooks"`
}

func loadHooks(plugin *ResolvedPlugin) hooks.HooksConfig {
	hooksPath := filepath.Join(plugin.RootPath, "hooks", "hooks.json")

	data, err := os.ReadFile(hooksPath)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("plugins: read hooks", "plugin", plugin.Name, "error", err)
		}
		return nil
	}

	// Try wrapper format first: {"description":"...","hooks":{...}}
	var wrapper pluginHookFile
	if err := json.Unmarshal(data, &wrapper); err == nil && wrapper.Hooks != nil {
		return attachPluginContext(wrapper.Hooks, plugin.RootPath)
	}

	// Fallback: bare hooks config
	var bare hooks.HooksConfig
	if err := json.Unmarshal(data, &bare); err != nil {
		slog.Warn("plugins: invalid hooks.json", "plugin", plugin.Name, "error", err)
		return nil
	}

	return attachPluginContext(bare, plugin.RootPath)
}

// attachPluginContext sets PluginRoot on every HookMatcher for env injection at runtime.
func attachPluginContext(hc hooks.HooksConfig, pluginRoot string) hooks.HooksConfig {
	for _, matchers := range hc {
		for i := range matchers {
			matchers[i].PluginRoot = pluginRoot
		}
	}
	return hc
}

// mergeHooks appends plugin hooks into base config.
// Same event from plugin → append matchers (same as multi-scope settings merge).
func MergeHooks(base, pluginHooks hooks.HooksConfig) hooks.HooksConfig {
	if base == nil {
		base = make(hooks.HooksConfig)
	}
	for event, matchers := range pluginHooks {
		base[event] = append(base[event], matchers...)
	}
	return base
}

// ---------------------------------------------------------------------------
// loadSkills — scan skills/*/SKILL.md, prefix name, register
//
// Source: mcpPluginIntegration.ts:220-280 — resolveSkillCommandsFromPlugin
// ---------------------------------------------------------------------------

func loadSkills(plugin *ResolvedPlugin) []types.SkillCommand {
	var result []types.SkillCommand

	if plugin.Manifest == nil || plugin.Manifest.Skills == "" {
		return result
	}

	skillsDir := resolvePluginPath(plugin.RootPath, plugin.Manifest.Skills)

	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("plugins: read skills dir", "plugin", plugin.Name, "error", err)
		}
		return result
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		skillDir := filepath.Join(skillsDir, entry.Name())
		skillFile := filepath.Join(skillDir, "SKILL.md")

		content, err := os.ReadFile(skillFile)
		if err != nil {
			continue // skip missing SKILL.md
		}

		// Prefix skill name: "autopilot" → "oh-my-claudecode:autopilot"
		prefixedName := plugin.Name + ":" + entry.Name()

		skill := skills.ParseSkill(prefixedName, skillFile, string(content), types.SkillSourcePlugin)
		if skill == nil {
			continue
		}

		// Set plugin metadata
		skill.SkillRoot = plugin.RootPath
		skill.PluginInfo = &types.PluginSkillInfo{
			PluginName: plugin.Name,
		}

		result = append(result, *skill)
	}

	return result
}

// loadReplScripts — scan repl/*.js (flat, sorted for deterministic order),
// return raw sources for REPL preloading. Missing dir = no scripts (not an
// error, same tolerance as skills).
func loadReplScripts(plugin *ResolvedPlugin) []ReplScript {
	var result []ReplScript
	if plugin.Manifest == nil || plugin.Manifest.Repls == "" {
		return result
	}
	replDir := resolvePluginPath(plugin.RootPath, plugin.Manifest.Repls)
	entries, err := os.ReadDir(replDir)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("plugins: read repl dir", "plugin", plugin.Name, "error", err)
		}
		return result
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".js") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(replDir, name))
		if err != nil {
			slog.Warn("plugins: read repl script", "plugin", plugin.Name, "file", name, "error", err)
			continue
		}
		result = append(result, ReplScript{Plugin: plugin.Name, Name: name, Source: string(data)})
	}
	return result
}

// ---------------------------------------------------------------------------
// loadAgents — scan agents/*.md, parse frontmatter, prefix agentType
//
// Source: mcpPluginIntegration.ts:180-219 — resolveAgentDefinitionsFromPlugin
// ---------------------------------------------------------------------------

func loadAgents(plugin *ResolvedPlugin) []types.AgentDefinition {
	var result []types.AgentDefinition

	agentsDir := filepath.Join(plugin.RootPath, "agents")
	entries, err := os.ReadDir(agentsDir)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("plugins: read agents dir", "plugin", plugin.Name, "error", err)
		}
		return result
	}

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}

		filePath := filepath.Join(agentsDir, entry.Name())
		data, err := os.ReadFile(filePath)
		if err != nil {
			continue
		}

		parsed := markdown.ParseFrontmatter(string(data), filePath)
		fm := parsed.Frontmatter
		if fm == nil {
			continue
		}

		// Validate required fields
		agentType, _ := fm["name"].(string)
		if agentType == "" {
			continue
		}

		description, _ := fm["description"].(string)
		if description == "" {
			continue
		}

		// Prefix agentType: "executor" → "oh-my-claudecode:executor"
		prefixedType := plugin.Name + ":" + agentType
		content := strings.TrimSpace(parsed.Content)
		filename := strings.TrimSuffix(entry.Name(), ".md")

		def := &types.AgentDefinition{
			AgentType:    prefixedType,
			WhenToUse:    strings.ReplaceAll(description, "\\n", "\n"),
			SystemPrompt: func() string { return content },
			Source:       types.AgentSourcePlugin,
			Filename:     filename,
			BaseDir:      agentsDir,
		}

		// Parse optional fields
		if model, ok := fm["model"].(string); ok && model != "" {
			def.Model = model
		}
		if tools, ok := fm["tools"]; ok {
			def.Tools = parseStringOrArrayField(tools)
		}
		if disallowed, ok := fm["disallowedTools"]; ok {
			def.DisallowedTools = parseStringOrArrayField(disallowed)
		}
		if maxTurns, ok := fm["maxTurns"]; ok {
			if n, ok := maxTurns.(int); ok && n > 0 {
				def.MaxTurns = n
			}
		}

		result = append(result, *def)
	}

	return result
}

// parseStringOrArrayField parses a frontmatter field that can be string or []any.
func parseStringOrArrayField(v any) []string {
	if v == nil {
		return nil
	}
	switch val := v.(type) {
	case string:
		if val == "" {
			return nil
		}
		return []string{val}
	case []any:
		result := make([]string, 0, len(val))
		for _, item := range val {
			if s, ok := item.(string); ok && s != "" {
				result = append(result, s)
			}
		}
		return result
	default:
		return nil
	}
}

// ProtocolModule names one plugin's protocol script plus its coordinates —
// the transport wiring loads each into the daemon's embedded JS host.
type ProtocolModule struct {
	Plugin   string
	RootPath string
	Path     string // absolute path of the .js file
	// Config is the plugin's private config (data-dir config.json), filled
	// by the pieces loader; the host injects it as host.config, nil as JS
	// null.
	Config map[string]any
}

// declaresProtocol is the single declaration check: protocolModule refuses
// undeclared plugins and bootProtocolModule skips their config read.
func declaresProtocol(plugin *ResolvedPlugin) bool {
	return plugin.Manifest != nil && plugin.Manifest.Protocol != ""
}

// protocolModule resolves the manifest's protocol declaration into a module
// carrying the already-read plugin config; nil when the plugin declares no
// protocol. Pure assembler — no I/O, both loading paths read config once
// and pass it in.
func protocolModule(plugin *ResolvedPlugin, cfg map[string]any) *ProtocolModule {
	if !declaresProtocol(plugin) {
		return nil
	}
	return &ProtocolModule{
		Plugin:   plugin.Name,
		RootPath: plugin.RootPath,
		Path:     resolvePluginPath(plugin.RootPath, plugin.Manifest.Protocol),
		Config:   cfg,
	}
}

// bootProtocolModule is the daemon-start twin of the pieces path's config
// handling: a broken config.json degrades to "unconfigured" with a warning
// (the boot path is warn-and-continue — the daemon must start), where the
// reload path surfaces the same error as a FileError row. LoadPluginConfig
// returns a nil cfg alongside its error, so the warning IS the degradation.
// The declaration guard also keeps protocol-less plugins from paying a
// config read on the boot path.
func bootProtocolModule(plugin *ResolvedPlugin) *ProtocolModule {
	if !declaresProtocol(plugin) {
		return nil
	}
	cfg, err := LoadPluginConfig(plugin.Name)
	if err != nil {
		slog.Warn("plugins: config unreadable, protocol runs unconfigured", "plugin", plugin.Name, "error", err)
	}
	return protocolModule(plugin, cfg)
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// resolvePluginPath resolves a relative path from the manifest against plugin root.
func resolvePluginPath(pluginRoot, relPath string) string {
	if filepath.IsAbs(relPath) {
		return relPath
	}
	return filepath.Join(pluginRoot, relPath)
}
