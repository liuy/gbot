package plugins

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liuy/gbot/pkg/mcp"
)

// writePluginFixture lays out a plugin under dir/<name> with the pieces
// requested by files (map relPath → content).
func writePluginFixture(t *testing.T, dir, name string, files map[string]string) {
	t.Helper()
	root := filepath.Join(dir, name)
	for rel, content := range files {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
}

const manifestAll = `{"name":"plug","version":"1.0.0","mcpServers":{"srv":{"command":"echo","args":["${GBOT_PLUGIN_ROOT}/run.sh"]}},"skills":"./skills/","repls":"./repl/"}`

const manifestProtocol = `{"name":"plug","version":"1.0.0","protocol":"./protocol.js"}`

// writePluginConfig writes the plugin's config.json under PluginDataDir
// (HOME-based, not the plugin root) and returns its path; tests point HOME
// at a temp dir first.
func writePluginConfig(t *testing.T, pluginName, content string) string {
	t.Helper()
	path := filepath.Join(PluginDataDir(pluginName), "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func TestLoadPluginPieces_ConfigReadAndCopiedToProtocol(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	writePluginFixture(t, dir, "plug", map[string]string{
		"plugin.json": manifestProtocol,
		"protocol.js": "var ch = host.channel()",
	})
	writePluginConfig(t, "plug", `{"adminToken":"tok-1","nested":{"port":8443}}`)

	pieces, err := LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 1 {
		t.Fatalf("pieces = %d, want 1", len(pieces))
	}
	p := pieces[0]
	if p.Protocol == nil {
		t.Fatal("Protocol must be present for a protocol-declaring plugin")
	}
	if p.Config["adminToken"] != "tok-1" {
		t.Errorf("Config = %#v, want adminToken tok-1", p.Config)
	}
	nested, ok := p.Config["nested"].(map[string]any)
	if !ok || nested["port"] != float64(8443) {
		t.Errorf("Config[nested] = %#v, want {port:8443}", p.Config["nested"])
	}
	if p.Protocol.Config["adminToken"] != "tok-1" {
		t.Errorf("Protocol.Config = %#v, want the pieces config handed over", p.Protocol.Config)
	}
}

// The read is plugin-level, not protocol-gated: a plugin without a protocol
// still carries Config on its pieces (future consumers) and still fails on
// a bad file.
func TestLoadPluginPieces_ConfigWithoutProtocol(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	writePluginFixture(t, dir, "plug", map[string]string{
		"plugin.json": `{"name":"plug","version":"1.0.0"}`,
	})
	writePluginConfig(t, "plug", `{"flag":true}`)

	pieces, err := LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 1 {
		t.Fatalf("pieces = %d, want 1", len(pieces))
	}
	if pieces[0].Protocol != nil {
		t.Fatal("Protocol must be nil without a declaration")
	}
	if pieces[0].Config["flag"] != true {
		t.Errorf("Config = %#v, want flag:true", pieces[0].Config)
	}
}

func TestLoadPluginPieces_ConfigAbsentIsNil(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home) // no data dir under it anywhere
	dir := t.TempDir()
	writePluginFixture(t, dir, "plug", map[string]string{
		"plugin.json": manifestProtocol,
		"protocol.js": "var ch = host.channel()",
	})

	pieces, err := LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 1 {
		t.Fatalf("pieces = %d, want 1", len(pieces))
	}
	p := pieces[0]
	if p.Protocol == nil {
		t.Fatal("Protocol must be present for a protocol-declaring plugin")
	}
	if p.Config != nil {
		t.Errorf("Config = %#v, want nil when config.json is absent", p.Config)
	}
	if p.Protocol.Config != nil {
		t.Errorf("Protocol.Config = %#v, want nil when config.json is absent", p.Protocol.Config)
	}
}

// A 0-byte or whitespace-only config.json is the "created but unset" state,
// not bad config: both parse as no config.
func TestLoadPluginPieces_ConfigBlankFileIsNil(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	for _, name := range []string{"empty", "blank"} {
		writePluginFixture(t, dir, name, map[string]string{
			"plugin.json": `{"name":"` + name + `","version":"1.0.0","protocol":"./protocol.js"}`,
			"protocol.js": "var ch = host.channel()",
		})
	}
	writePluginConfig(t, "empty", "")
	writePluginConfig(t, "blank", " \n\t ")

	pieces, err := LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 2 {
		t.Fatalf("pieces = %d, want 2", len(pieces))
	}
	for _, p := range pieces {
		if p.Protocol == nil {
			t.Fatalf("%s: protocol module missing", p.Name)
		}
		if p.Config != nil {
			t.Errorf("%s: Config = %#v, want nil for a blank file", p.Name, p.Config)
		}
		if p.Protocol.Config != nil {
			t.Errorf("%s: Protocol.Config = %#v, want nil for a blank file", p.Name, p.Protocol.Config)
		}
	}
}

// The read lives in LoadPluginPieces so a reload rescan re-reads the file:
// an edit must show up in freshly loaded pieces without a daemon restart.
func TestLoadPluginPieces_ConfigRescanRefreshes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	writePluginFixture(t, dir, "plug", map[string]string{
		"plugin.json": manifestProtocol,
		"protocol.js": "var ch = host.channel()",
	})
	cfgPath := writePluginConfig(t, "plug", `{"adminToken":"first"}`)

	pieces, err := LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if pieces[0].Protocol.Config["adminToken"] != "first" {
		t.Fatalf("Protocol.Config = %#v, want adminToken first", pieces[0].Protocol.Config)
	}

	if err := os.WriteFile(cfgPath, []byte(`{"adminToken":"second"}`), 0o644); err != nil {
		t.Fatalf("rewrite %s: %v", cfgPath, err)
	}
	pieces, err = LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces(rescan): %v", err)
	}
	if pieces[0].Protocol.Config["adminToken"] != "second" {
		t.Fatalf("Protocol.Config = %#v, want adminToken second after rescan", pieces[0].Protocol.Config)
	}
}

// A broken config on the reload path is a hard FileError; the boot path's
// "runs unconfigured" degradation warning must not leak here — the reload
// outcome is failure, not degradation, and a stray warning misdescribes it.
func TestLoadPluginPieces_BrokenConfigFailsWithoutDegradationWarn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	writePluginFixture(t, dir, "plug", map[string]string{
		"plugin.json": manifestProtocol,
		"protocol.js": "var ch = host.channel()",
	})
	writePluginConfig(t, "plug", `{nope`)
	buf := captureSlog(t)

	_, err := LoadPluginPieces(dir)
	if err == nil {
		t.Fatal("broken config must fail the strict reload path")
	}
	if _, ok := errors.AsType[*FileError](err); !ok {
		t.Fatalf("error %v (%T) must wrap *FileError", err, err)
	}
	if strings.Contains(buf.String(), "runs unconfigured") {
		t.Errorf("reload path must not emit the boot-path degradation warning, log = %q", buf.String())
	}
}

// Top-level shapes beyond objects: null is the explicit no-config state
// (same as a missing file); a scalar is not a config and fails like a
// broken object.
func TestLoadPluginPieces_ConfigValueShapes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	writePluginFixture(t, dir, "plug", map[string]string{
		"plugin.json": manifestProtocol,
		"protocol.js": "var ch = host.channel()",
	})

	writePluginConfig(t, "plug", `null`)
	pieces, err := LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("null config: %v", err)
	}
	if pieces[0].Config != nil || pieces[0].Protocol.Config != nil {
		t.Errorf("null config must read as nil, got %#v / %#v", pieces[0].Config, pieces[0].Protocol.Config)
	}

	writePluginConfig(t, "plug", `5`)
	_, err = LoadPluginPieces(dir)
	if err == nil {
		t.Fatal("scalar config must fail")
	}
	if _, ok := errors.AsType[*FileError](err); !ok {
		t.Fatalf("scalar config error %v (%T) must wrap *FileError", err, err)
	}
}

func TestLoadPluginPieces_StrictMcpJSON(t *testing.T) {
	dir := t.TempDir()

	// An invalid inline server config must be an error naming the plugin and
	// the manifest file path.
	writePluginFixture(t, dir, "broken", map[string]string{
		"plugin.json": `{"name":"broken","version":"1.0.0","mcpServers":{"s":{"url":"not-a-valid-config"}}}`,
	})
	_, err := LoadPluginPieces(dir)
	if err == nil {
		t.Fatal("LoadPluginPieces must fail on an invalid inline server config")
	}
	if !strings.Contains(err.Error(), "broken") {
		t.Errorf("error must name the plugin, got: %v", err)
	}
	if !strings.Contains(err.Error(), filepath.Join("broken", "plugin.json")) {
		t.Errorf("error must name the offending file path, got: %v", err)
	}

	// Valid parse: scoped key present. (Separate dir: the strict loader scans
	// the whole plugins dir, so the broken fixture must not be revisited.)
	validDir := t.TempDir()
	writePluginFixture(t, validDir, "plug", map[string]string{
		"plugin.json": manifestAll,
	})
	pieces, err := LoadPluginPieces(validDir)
	if err != nil {
		t.Fatalf("LoadPluginPieces(valid): %v", err)
	}
	var plug *PluginPieces
	for _, p := range pieces {
		if p.Name == "plug" {
			plug = p
		}
	}
	if plug == nil {
		t.Fatalf("plugin 'plug' missing from pieces: %+v", pieces)
	}
	if _, ok := plug.McpServers["plugin:plug:srv"]; !ok {
		t.Fatalf("McpServers missing scoped key plugin:plug:srv, got %d servers", len(plug.McpServers))
	}
}

// stdioConfigType aliases the concrete server config type for assertions.
type stdioConfigType = *mcp.StdioConfig

// TestLoadPluginPieces_StrictMcpJSON_EnvInjection continues the valid-parse
// assertions that need the concrete StdioConfig type (kept separate so the
// import list of the first test stays minimal).
func TestLoadPluginPieces_StrictMcpJSON_EnvInjection(t *testing.T) {
	dir := t.TempDir()
	writePluginFixture(t, dir, "plug", map[string]string{
		"plugin.json": manifestAll,
	})
	pieces, err := LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces(valid): %v", err)
	}
	var plug *PluginPieces
	for _, p := range pieces {
		if p.Name == "plug" {
			plug = p
		}
	}
	if plug == nil {
		t.Fatal("plugin 'plug' missing from pieces")
	}
	cfg, ok := plug.McpServers["plugin:plug:srv"]
	if !ok {
		t.Fatalf("McpServers missing scoped key plugin:plug:srv (got %d servers)", len(plug.McpServers))
	}
	stdio, ok := cfg.Config.(stdioConfigType)
	if !ok {
		t.Fatalf("server config is %T, want StdioConfig", cfg.Config)
	}
	if stdio.Env["GBOT_PLUGIN_ROOT"] != filepath.Join(dir, "plug") {
		t.Errorf("GBOT_PLUGIN_ROOT = %q, want %q", stdio.Env["GBOT_PLUGIN_ROOT"], filepath.Join(dir, "plug"))
	}
	if strings.Join(stdio.Args, " ") != filepath.Join(dir, "plug")+"/run.sh" {
		t.Errorf("${GBOT_PLUGIN_ROOT} not substituted in args, got %v", stdio.Args)
	}
}

func TestLoadPluginPieces_StrictHooksJSON(t *testing.T) {
	dir := t.TempDir()

	writePluginFixture(t, dir, "badhooks", map[string]string{
		"plugin.json":      `{"name":"badhooks","version":"1.0.0"}`,
		"hooks/hooks.json": `{"hooks": {`,
	})
	_, err := LoadPluginPieces(dir)
	if err == nil {
		t.Fatal("LoadPluginPieces must fail on an unparseable hooks.json")
	}
	if !strings.Contains(err.Error(), filepath.Join("badhooks", "hooks", "hooks.json")) {
		t.Errorf("error must name the hooks file path, got: %v", err)
	}

	// Wrapper format + bare format in a clean dir (the broken fixture must
	// not fail this pass).
	okDir := t.TempDir()
	writePluginFixture(t, okDir, "wrap", map[string]string{
		"plugin.json":      `{"name":"wrap","version":"1.0.0"}`,
		"hooks/hooks.json": `{"description":"d","hooks":{"SessionStart":[{"matcher":"*","hooks":[{"type":"command","command":"echo wrapped"}]}]}}`,
	})
	// Bare format.
	writePluginFixture(t, okDir, "bare", map[string]string{
		"plugin.json":      `{"name":"bare","version":"1.0.0"}`,
		"hooks/hooks.json": `{"SessionStart":[{"matcher":"*","hooks":[{"type":"command","command":"echo bare"}]}]}`,
	})
	pieces, err := LoadPluginPieces(okDir)
	if err != nil {
		t.Fatalf("LoadPluginPieces(wrapper+bare): %v", err)
	}
	byName := map[string]*PluginPieces{}
	for _, p := range pieces {
		byName[p.Name] = p
	}
	if w := byName["wrap"]; w == nil || len(w.Hooks["SessionStart"]) != 1 {
		t.Errorf("wrapper-format hooks not parsed: %+v", byName["wrap"])
	}
	if b := byName["bare"]; b == nil || len(b.Hooks["SessionStart"]) != 1 {
		t.Errorf("bare-format hooks not parsed: %+v", byName["bare"])
	}
}

func TestLoadPluginPieces_TolerantSkillsAgents(t *testing.T) {
	dir := t.TempDir()
	writePluginFixture(t, dir, "plug", map[string]string{
		"plugin.json": `{"name":"plug","version":"1.0.0","skills":"./skills/"}`,
		// A skill dir without SKILL.md → skipped per-item, no error.
		// (ParseSkill itself never rejects frontmatter-less content, so the
		// per-item skip surface is the missing file.)
		"skills/noskill/keep.txt": "not a skill",
		"skills/good/SKILL.md":    "---\nname: skill-a\ndescription: does things\n---\nbody\n",
		// Agent without a name → skipped, no error.
		"agents/nameless.md": "---\ndescription: no name\n---\nbody\n",
		"agents/planner.md":  "---\nname: planner\ndescription: plans\n---\nbody\n",
	})
	pieces, err := LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 1 {
		t.Fatalf("got %d pieces, want 1", len(pieces))
	}
	p := pieces[0]
	if len(p.Skills) != 1 {
		t.Errorf("Skills = %d, want 1 (dir without SKILL.md skipped)", len(p.Skills))
	}
	if p.Skills[0].Name != "plug:good" {
		t.Errorf("skill name = %q, want plug:good", p.Skills[0].Name)
	}
	foundPlanner := false
	for _, a := range p.Agents {
		if strings.HasSuffix(a.AgentType, "planner") {
			foundPlanner = true
		}
	}
	if !foundPlanner {
		t.Errorf("agents = %+v, want planner present", p.Agents)
	}
	if len(p.Agents) != 1 {
		t.Errorf("Agents = %d, want 1 (nameless agent skipped)", len(p.Agents))
	}
}

// A disabled plugin is skipped before any piece is read. The marker lives in
// the directory discovery scanned, beside the plugin — so the same scan flips
// from loading to skipping the moment the marker lands.
func TestLoadPluginPieces_DisabledPluginSkipped(t *testing.T) {
	dir := t.TempDir()
	writePluginFixture(t, dir, "off", map[string]string{
		"plugin.json":       `{"name":"off","version":"1.0.0","skills":"./skills/"}`,
		"skills/s/SKILL.md": "---\nname: s\ndescription: d\n---\nbody\n",
	})
	pieces, err := LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 1 || pieces[0].Name != "off" {
		t.Fatalf("pieces = %v, want [off] while no marker exists", pieceNames(pieces))
	}
	if err := os.MkdirAll(filepath.Join(dir, ".disabled"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(DisabledMarkerPath(dir, "off"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	pieces, err = LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 0 {
		t.Fatalf("got %d pieces for a disabled plugin, want 0", len(pieces))
	}
}

func TestLoadPluginPieces_ExplicitDir(t *testing.T) {
	dir := t.TempDir()
	other := t.TempDir()
	writePluginFixture(t, dir, "here", map[string]string{
		"plugin.json":       `{"name":"here","version":"1.0.0","skills":"./skills/"}`,
		"skills/s/SKILL.md": "---\nname: s\ndescription: d\n---\nbody\n",
	})
	writePluginFixture(t, other, "elsewhere", map[string]string{
		"plugin.json":       `{"name":"elsewhere","version":"1.0.0","skills":"./skills/"}`,
		"skills/s/SKILL.md": "---\nname: s\ndescription: d\n---\nbody\n",
	})
	pieces, err := LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 1 || pieces[0].Name != "here" {
		t.Fatalf("pieces = %+v, want exactly the fixture in the explicit dir", pieces)
	}
}

func TestLoadPluginPieces_ReplScripts(t *testing.T) {
	dir := t.TempDir()
	writePluginFixture(t, dir, "plug", map[string]string{
		"plugin.json":    `{"name":"plug","version":"1.0.0","repls":"./repl/"}`,
		"repl/helper.js": "globalThis.h = 1",
		"repl/b.js":      "globalThis.b = 2",
		"repl/skip.txt":  "not js",
	})
	pieces, err := LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 1 {
		t.Fatalf("got %d pieces, want 1", len(pieces))
	}
	rs := pieces[0].ReplScripts
	if len(rs) != 2 {
		t.Fatalf("ReplScripts = %d, want 2 (only .js, sorted)", len(rs))
	}
	if rs[0].Name != "b.js" || rs[1].Name != "helper.js" {
		t.Errorf("ReplScripts order = [%s %s], want sorted [b.js helper.js]", rs[0].Name, rs[1].Name)
	}
}

// The ${GBOT_*} values are substituted into the raw JSON text before it is
// parsed, so a Windows home (C:\Users\...) puts \U into a JSON string literal
// and the whole server config is dropped as an invalid escape.
func TestLoadPluginPieces_BackslashPathsKeepServerConfigValid(t *testing.T) {
	home := t.TempDir() + `/C:\Users\Docker`
	t.Setenv("HOME", home)
	// The plugin root sits under the same backslash home so the
	// ${GBOT_PLUGIN_ROOT} splice is pinned too, not just the cache dir.
	dir := filepath.Join(home, "plugins")
	writePluginFixture(t, dir, "plug", map[string]string{
		"plugin.json": `{"name":"plug","version":"1.0.0","mcpServers":{"srv":{"command":"echo","args":["${GBOT_PLUGIN_ROOT}/run.sh","${GBOT_CACHE_DIR}/traces/browser"],"env":{"DATA_DIR":"${GBOT_PLUGIN_DATA}"}}}}`,
	})
	pieces, err := LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 1 {
		t.Fatalf("pieces = %d, want 1", len(pieces))
	}
	srv, ok := pieces[0].McpServers["plugin:plug:srv"].Config.(*mcp.StdioConfig)
	if !ok {
		t.Fatalf("McpServers[plugin:plug:srv] = %T, want *mcp.StdioConfig", pieces[0].McpServers["plugin:plug:srv"].Config)
	}
	if want := filepath.Join(dir, "plug") + "/run.sh"; srv.Args[0] != want {
		t.Errorf("Args[0] = %q, want %q", srv.Args[0], want)
	}
	if want := CacheDir() + "/traces/browser"; srv.Args[1] != want {
		t.Errorf("Args[1] = %q, want %q", srv.Args[1], want)
	}
	if want := PluginDataDir("plug"); srv.Env["DATA_DIR"] != want {
		t.Errorf("Env[DATA_DIR] = %q, want %q", srv.Env["DATA_DIR"], want)
	}
	if want := filepath.Join(dir, "plug"); srv.Env["GBOT_PLUGIN_ROOT"] != want {
		t.Errorf("Env[GBOT_PLUGIN_ROOT] = %q, want %q (raw path, not JSON-escaped)", srv.Env["GBOT_PLUGIN_ROOT"], want)
	}
}
