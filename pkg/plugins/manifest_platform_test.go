package plugins

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/liuy/gbot/pkg/mcp"
)

// setPlatformKey makes LoadManifest resolve the platforms override for goos,
// so a Linux test can exercise the shipped browser manifest's windows branch.
func setPlatformKey(t *testing.T, goos string) {
	t.Helper()
	orig := platformKey
	platformKey = goos
	t.Cleanup(func() { platformKey = orig })
}

func TestApplyPlatformOverride_MergesObjectsReplacesArrays(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		goos string
		want string
	}{
		{
			name: "objects merge, arrays and scalars replace",
			raw:  `{"a":{"x":1,"y":2},"b":[1,2],"c":"k","platforms":{"t":{"a":{"y":3,"z":4},"b":[9]}}}`,
			goos: "t",
			want: `{"a":{"x":1,"y":3,"z":4},"b":[9],"c":"k"}`,
		},
		{
			// Two object-object pairs: a continue-turned-break in the merge
			// loop would merge only whichever pair map order hits first.
			name: "two object merges both land",
			raw:  `{"a":{"x":1},"p":{"q":2},"platforms":{"t":{"a":{"y":3},"p":{"r":4}}}}`,
			goos: "t",
			want: `{"a":{"x":1,"y":3},"p":{"q":2,"r":4}}`,
		},
		{
			name: "empty override only drops the platforms key",
			raw:  `{"b":1,"platforms":{"t":{}}}`,
			goos: "t",
			want: `{"b":1}`,
		},
		{
			name: "merge descends three levels",
			raw:  `{"a":{"b":{"c":1,"d":2}},"platforms":{"t":{"a":{"b":{"c":9}}}}}`,
			goos: "t",
			want: `{"a":{"b":{"c":9,"d":2}}}`,
		},
		{
			name: "scalar replaces object and object replaces scalar",
			raw:  `{"a":{"x":1},"d":1,"platforms":{"t":{"a":"s","d":{"q":1}}}}`,
			goos: "t",
			want: `{"a":"s","d":{"q":1}}`,
		},
		{
			name: "other platforms' entries do not leak in",
			raw:  `{"c":"k","platforms":{"other":{"c":"o"},"t":{"c":"t"}}}`,
			goos: "t",
			want: `{"c":"t"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := applyPlatformOverride([]byte(tt.raw), tt.goos)
			if err != nil {
				t.Fatalf("applyPlatformOverride: %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
}

// A manifest without an override for this GOOS keeps its own bytes: the
// shipped apps manifest is compared in file key order downstream, and a
// round trip through map[string]any would sort every key.
func TestApplyPlatformOverride_NoEntryReturnsInputBytes(t *testing.T) {
	for name, raw := range map[string]string{
		"no platforms key":  `{"b":[1,2],"a":{"y":2,"x":1},"c":"k"}`,
		"no entry for goos": `{"b":[1,2],"platforms":{"other":{"a":1}}}`,
		"empty platforms":   `{"z":1,"platforms":{}}`,
	} {
		got, err := applyPlatformOverride([]byte(raw), "t")
		if err != nil {
			t.Fatalf("%s: applyPlatformOverride: %v", name, err)
		}
		if string(got) != raw {
			t.Errorf("%s: got %s, want the input bytes %s", name, got, raw)
		}
	}
}

func TestApplyPlatformOverride_RejectsNonObject(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		goos    string
		wantErr string
	}{
		{
			name:    "platforms is an array",
			raw:     `{"platforms":[]}`,
			goos:    "t",
			wantErr: "platforms must be an object",
		},
		{
			name:    "platforms is a scalar",
			raw:     `{"platforms":"windows"}`,
			goos:    "t",
			wantErr: "platforms must be an object",
		},
		{
			name:    "an entry is not an object",
			raw:     `{"platforms":{"windows":1}}`,
			goos:    "t",
			wantErr: "platforms.windows must be an object",
		},
		{
			name:    "a non-object entry is refused even for another goos",
			raw:     `{"platforms":{"t":{"a":1},"other":[]}}`,
			goos:    "t",
			wantErr: "platforms.other must be an object",
		},
		{
			// The entries are checked in sorted order, so the error names the
			// lexicographically first bad key regardless of map order.
			name:    "the first bad entry in sorted order is named",
			raw:     `{"platforms":{"zeta":1,"alpha":2}}`,
			goos:    "t",
			wantErr: "platforms.alpha must be an object",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := applyPlatformOverride([]byte(tt.raw), tt.goos)
			if err == nil {
				t.Fatalf("applyPlatformOverride(%s) succeeded, want an error", tt.raw)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q must contain %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestApplyPlatformOverride_MalformedDocument(t *testing.T) {
	for _, raw := range []string{`{bad`, `[]`, `"x"`} {
		_, err := applyPlatformOverride([]byte(raw), "t")
		if err == nil {
			t.Fatalf("applyPlatformOverride(%s) succeeded, want an error", raw)
		}
		if !strings.Contains(err.Error(), "parse manifest") {
			t.Errorf("error %q must contain %q", err.Error(), "parse manifest")
		}
	}
}

// LoadManifest reports an override error under its own prefix, and a document
// that never parsed at all keeps the plain parse failure it always had.
func TestLoadManifest_PlatformOverrideErrors(t *testing.T) {
	dir := t.TempDir()
	writePluginFixture(t, dir, "bad", map[string]string{
		"plugin.json": `{"name":"bad","version":"1.0.0","platforms":[]}`,
	})
	setPlatformKey(t, "linux")
	if _, err := LoadManifest(filepath.Join(dir, "bad")); err == nil || err.Error() != "platform override: platforms must be an object" {
		t.Errorf("LoadManifest(platforms array) = %v, want the platform-override wrap", err)
	}
	writePluginFixture(t, dir, "broken", map[string]string{
		"plugin.json": `{bad`,
	})
	if _, err := LoadManifest(filepath.Join(dir, "broken")); err == nil || !strings.HasPrefix(err.Error(), "parse manifest: ") {
		t.Errorf("LoadManifest(unparseable) = %v, want the plain parse failure", err)
	}
}

func TestLoadManifest_PlatformOverride(t *testing.T) {
	dir := t.TempDir()
	writePluginFixture(t, dir, "plug", map[string]string{
		"plugin.json": `{"name":"plug","version":"1.0.0","mcpServers":{"srv":{"command":"node","args":["a"],"env":{"A":"base","B":"b"}}},"platforms":{"windows":{"mcpServers":{"srv":{"env":{"A":"win","C":"c"}}}},"darwin":{"mcpServers":{"srv":{"command":"npx"}}}}}`,
	})
	root := filepath.Join(dir, "plug")

	t.Run("windows merges env", func(t *testing.T) {
		setPlatformKey(t, "windows")
		m, err := LoadManifest(root)
		if err != nil {
			t.Fatalf("LoadManifest: %v", err)
		}
		cfg := loadMcpServersFor("plug", root, m)["plugin:plug:srv"].Config.(*mcp.StdioConfig)
		if cfg.Command != "node" {
			t.Errorf("Command = %q, want node (the override does not restate it)", cfg.Command)
		}
		if !reflect.DeepEqual(cfg.Args, []string{"a"}) {
			t.Errorf("Args = %q, want [a]", cfg.Args)
		}
		if cfg.Env["A"] != "win" || cfg.Env["B"] != "b" || cfg.Env["C"] != "c" {
			t.Errorf("Env = %q, want A=win (overridden), B=b (kept), C=c (added)", cfg.Env)
		}
	})

	t.Run("darwin replaces a scalar", func(t *testing.T) {
		setPlatformKey(t, "darwin")
		m, err := LoadManifest(root)
		if err != nil {
			t.Fatalf("LoadManifest: %v", err)
		}
		cfg := loadMcpServersFor("plug", root, m)["plugin:plug:srv"].Config.(*mcp.StdioConfig)
		if cfg.Command != "npx" {
			t.Errorf("Command = %q, want npx", cfg.Command)
		}
		if cfg.Env["A"] != "base" {
			t.Errorf("Env[A] = %q, want base", cfg.Env["A"])
		}
		if _, ok := cfg.Env["C"]; ok {
			t.Errorf("Env carries C = %q, want no C key", cfg.Env["C"])
		}
	})

	t.Run("linux has no entry", func(t *testing.T) {
		setPlatformKey(t, "linux")
		m, err := LoadManifest(root)
		if err != nil {
			t.Fatalf("LoadManifest: %v", err)
		}
		cfg := loadMcpServersFor("plug", root, m)["plugin:plug:srv"].Config.(*mcp.StdioConfig)
		if cfg.Command != "node" {
			t.Errorf("Command = %q, want node", cfg.Command)
		}
		if cfg.Env["A"] != "base" {
			t.Errorf("Env[A] = %q, want base", cfg.Env["A"])
		}
		if _, ok := cfg.Env["C"]; ok {
			t.Errorf("Env carries C = %q, want no C key", cfg.Env["C"])
		}
		if got := string(m.McpServers["srv"]); got != `{"command":"node","args":["a"],"env":{"A":"base","B":"b"}}` {
			t.Errorf("McpServers[srv] = %s, want the fixture's own bytes in file key order", got)
		}
	})
}

// An override error is attributed to the override stage; a file that is not
// JSON keeps the plain parse message (TestLoadManifest_ErrorChain).
func TestLoadManifest_PlatformOverrideError(t *testing.T) {
	dir := t.TempDir()
	writePluginFixture(t, dir, "plug", map[string]string{
		"plugin.json": `{"name":"plug","version":"1.0.0","platforms":[]}`,
	})
	_, err := LoadManifest(filepath.Join(dir, "plug"))
	if err == nil {
		t.Fatal("LoadManifest must fail on a non-object platforms key")
	}
	if err.Error() != "platform override: platforms must be an object" {
		t.Errorf("error = %q, want the platform-override wrap", err.Error())
	}
}

// A top-level scalar override goes through the same merge as a nested one.
func TestLoadManifest_PlatformOverrideTopLevelField(t *testing.T) {
	dir := t.TempDir()
	writePluginFixture(t, dir, "plug", map[string]string{
		"plugin.json": `{"name":"plug","version":"1.0.0","description":"base","platforms":{"t":{"description":"over"}}}`,
	})
	setPlatformKey(t, "t")
	m, err := LoadManifest(filepath.Join(dir, "plug"))
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if m.Description != "over" {
		t.Errorf("Description = %q, want over", m.Description)
	}
	if refs := m.SecretRefs(); len(refs) != 0 {
		t.Errorf("SecretRefs = %q, want none", refs)
	}
}

const browserPluginDir = "../../plugins/browser"

func browserServerConfig(t *testing.T) *mcp.StdioConfig {
	t.Helper()
	m, err := LoadManifest(browserPluginDir)
	if err != nil {
		t.Fatalf("LoadManifest(%s): %v", browserPluginDir, err)
	}
	cfg, ok := loadMcpServersFor("browser", browserPluginDir, m)["plugin:browser:playwright"].Config.(*mcp.StdioConfig)
	if !ok {
		t.Fatal("the shipped browser manifest must declare a stdio plugin:browser:playwright server")
	}
	return cfg
}

func assertNoProxyServerArg(t *testing.T, cfg *mcp.StdioConfig) {
	t.Helper()
	for _, a := range cfg.Args {
		if strings.HasPrefix(a, "--proxy-server") {
			t.Errorf("Args = %q, still carries %q (the proxy comes from settings through the env)", cfg.Args, a)
		}
	}
}

// The shipped browser manifest runs the vendored playwright-mcp on node, and
// its platforms.windows override adds only the Edge channel.
func TestBrowserManifest_PlatformOverride(t *testing.T) {
	t.Run("windows drives Edge", func(t *testing.T) {
		setPlatformKey(t, "windows")
		cfg := browserServerConfig(t)
		if cfg.Command != "node" {
			t.Errorf("Command = %q, want node", cfg.Command)
		}
		if len(cfg.Args) == 0 || cfg.Args[0] != browserPluginDir+"/node_modules/@playwright/mcp/cli.js" {
			t.Errorf("Args = %q, want the vendored cli.js first", cfg.Args)
		}
		if got := cfg.Env["PLAYWRIGHT_MCP_BROWSER"]; got != "msedge" {
			t.Errorf("PLAYWRIGHT_MCP_BROWSER = %q, want msedge", got)
		}
		if got, ok := cfg.Env["PLAYWRIGHT_MCP_PROXY_SERVER"]; !ok || got != "" {
			t.Errorf("PLAYWRIGHT_MCP_PROXY_SERVER = %q, %v, want the key present with an empty value", got, ok)
		}
		if got := cfg.Env["GBOT_PROXY"]; got != "" {
			t.Errorf("GBOT_PROXY = %q, want empty", got)
		}
		assertNoProxyServerArg(t, cfg)
	})

	t.Run("linux keeps the default chromium", func(t *testing.T) {
		setPlatformKey(t, "linux")
		cfg := browserServerConfig(t)
		if cfg.Command != "node" {
			t.Errorf("Command = %q, want node", cfg.Command)
		}
		cache := CacheDir()
		// The manifest splices ${GBOT_CACHE_DIR} into its own "/"-joined text.
		want := []string{
			browserPluginDir + "/node_modules/@playwright/mcp/cli.js",
			"--config",
			browserPluginDir + "/plugin.json",
			"--caps=devtools",
			"--console-level=info",
			"--snapshot-mode",
			"full",
			"--user-data-dir=" + cache + "/ms-playwright-mcp/profile",
			"--headless",
			"--idle-timeout=0",
			"--cdp-timeout=15000",
			"--device",
			"Pixel 8",
			"--output-dir",
			cache + "/traces/browser",
		}
		if !reflect.DeepEqual(cfg.Args, want) {
			t.Errorf("Args = %q\nwant %q", cfg.Args, want)
		}
		if _, ok := cfg.Env["PLAYWRIGHT_MCP_BROWSER"]; ok {
			t.Errorf("Env carries PLAYWRIGHT_MCP_BROWSER = %q, want no such key on linux", cfg.Env["PLAYWRIGHT_MCP_BROWSER"])
		}
		if got, ok := cfg.Env["PLAYWRIGHT_MCP_PROXY_SERVER"]; !ok || got != "" {
			t.Errorf("PLAYWRIGHT_MCP_PROXY_SERVER = %q, %v, want the key present with an empty value", got, ok)
		}
		if got := cfg.Env["GBOT_PROXY"]; got != "" {
			t.Errorf("GBOT_PROXY = %q, want empty", got)
		}
		assertNoProxyServerArg(t, cfg)
	})
}

// The browser's proxy is the user's web.proxy setting on every platform.
func TestBrowserManifest_ProxyFromSettings(t *testing.T) {
	SetWebProxy("http://172.17.0.1:10809")
	t.Cleanup(func() { SetWebProxy("") })

	setPlatformKey(t, "windows")
	cfg := browserServerConfig(t)
	if got := cfg.Env["PLAYWRIGHT_MCP_PROXY_SERVER"]; got != "http://172.17.0.1:10809" {
		t.Errorf("windows PLAYWRIGHT_MCP_PROXY_SERVER = %q, want the setting", got)
	}
	if got := cfg.Env["PLAYWRIGHT_MCP_BROWSER"]; got != "msedge" {
		t.Errorf("windows PLAYWRIGHT_MCP_BROWSER = %q, want msedge", got)
	}

	setPlatformKey(t, "linux")
	cfg = browserServerConfig(t)
	if got, ok := cfg.Env["PLAYWRIGHT_MCP_PROXY_SERVER"]; !ok || got != "http://172.17.0.1:10809" {
		t.Errorf("linux PLAYWRIGHT_MCP_PROXY_SERVER = %q, %v, want the setting", got, ok)
	}
	if _, ok := cfg.Env["PLAYWRIGHT_MCP_BROWSER"]; ok {
		t.Errorf("Env carries PLAYWRIGHT_MCP_BROWSER = %q, want no such key on linux", cfg.Env["PLAYWRIGHT_MCP_BROWSER"])
	}
	assertNoProxyServerArg(t, cfg)
}
