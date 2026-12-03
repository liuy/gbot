package plugins

import (
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/liuy/gbot/pkg/mcp"
)

// The browser plugin's MCP server reads the user's proxy through this value;
// an unset setting must read as "no proxy", never as a stale one.
func TestWebProxy_RoundTrip(t *testing.T) {
	orig := webProxy
	webProxy = atomic.Value{}
	t.Cleanup(func() {
		webProxy = orig
		SetWebProxy("")
	})
	if got := WebProxy(); got != "" {
		t.Errorf("never-stored WebProxy() = %q, want empty", got)
	}
	SetWebProxy("socks5://h:1080")
	if got := WebProxy(); got != "socks5://h:1080" {
		t.Errorf("WebProxy() = %q, want socks5://h:1080", got)
	}
	SetWebProxy("")
	if got := WebProxy(); got != "" {
		t.Errorf("WebProxy() after clearing = %q, want empty", got)
	}
	if EnvVarProxy != "GBOT_PROXY" {
		t.Errorf("EnvVarProxy = %q, want GBOT_PROXY", EnvVarProxy)
	}
}

const proxyManifest = `{"name":"plug","version":"1.0.0","mcpServers":{"srv":{"command":"node","args":["${GBOT_PLUGIN_ROOT}/s.js"],"env":{"PLAYWRIGHT_MCP_PROXY_SERVER":"${GBOT_PROXY}","KEEP":"x"}}}}`

// ${GBOT_PROXY} is substituted into the manifest's JSON text and exported to
// the stdio child. The empty entry stays: the child env is os.Environ() plus
// this map (last wins), so the key pins "settings is the source of truth"
// over an inherited PLAYWRIGHT_MCP_PROXY_SERVER.
func TestParseMcpServers_ProxyVarAndEnv(t *testing.T) {
	dir := t.TempDir()
	writePluginFixture(t, dir, "plug", map[string]string{"plugin.json": proxyManifest})
	t.Cleanup(func() { SetWebProxy("") })

	for _, tc := range []struct {
		name  string
		proxy string
	}{
		{name: "proxy set", proxy: "http://172.17.0.1:10809"},
		{name: "proxy unset", proxy: ""},
		{name: "proxy with JSON metacharacters", proxy: "http://u\"p\\a@h:1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetWebProxy(tc.proxy)
			pieces, err := LoadPluginPieces(dir)
			if err != nil {
				t.Fatalf("LoadPluginPieces: %v", err)
			}
			if len(pieces) != 1 || pieces[0].Name != "plug" {
				t.Fatalf("pieces = %v, want exactly [plug]", pieceNames(pieces))
			}
			cfg, ok := pieces[0].McpServers["plugin:plug:srv"].Config.(*mcp.StdioConfig)
			if !ok {
				t.Fatalf("McpServers = %v, want a stdio plugin:plug:srv", pieces[0].McpServers)
			}
			if got := cfg.Env["PLAYWRIGHT_MCP_PROXY_SERVER"]; got != tc.proxy {
				t.Errorf("PLAYWRIGHT_MCP_PROXY_SERVER = %q, want %q", got, tc.proxy)
			}
			if got := cfg.Env["GBOT_PROXY"]; got != tc.proxy {
				t.Errorf("GBOT_PROXY = %q, want %q", got, tc.proxy)
			}
			if got := cfg.Env["KEEP"]; got != "x" {
				t.Errorf("KEEP = %q, want x", got)
			}
			if got := cfg.Env["GBOT_PLUGIN_ROOT"]; got != filepath.Join(dir, "plug") {
				t.Errorf("GBOT_PLUGIN_ROOT = %q, want %q", got, filepath.Join(dir, "plug"))
			}
			if len(cfg.Args) != 1 || cfg.Args[0] != filepath.Join(dir, "plug", "s.js") {
				t.Errorf("Args = %q, want [%s]", cfg.Args, filepath.Join(dir, "plug", "s.js"))
			}
			if strings.Contains(cfg.Command, "${GBOT_PROXY}") {
				t.Errorf("Command = %q, still carries the placeholder", cfg.Command)
			}
			for _, a := range cfg.Args {
				if strings.Contains(a, "${GBOT_PROXY}") {
					t.Errorf("Args = %q, still carries the placeholder", cfg.Args)
				}
			}
			for key, value := range cfg.Env {
				if strings.Contains(value, "${GBOT_PROXY}") {
					t.Errorf("Env[%s] = %q, still carries the placeholder", key, value)
				}
			}
		})
	}
}
