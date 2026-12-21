package plugins

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/liuy/gbot/pkg/mcp"
)

// appsServiceManifestJSON is the apps manifest as it ships on disk: the managed
// URL and Authorization carry placeholders that only resolve once the
// secrets exist and state.json records the host port.
const appsServiceManifestJSON = `{
  "name":"apps","version":"0.3.0",
  "services":{
    "oc":{
      "binary":{"name":"open-connector","version":"v1.11.0","url":"https://github.com/oomol-lab/open-connector/releases/download/v1.11.0/open-connector-${OS}-${ARCH}${EXE}","sha256sums":"https://github.com/oomol-lab/open-connector/releases/download/v1.11.0/SHA256SUMS"},
      "env":{
        "PORT":"${service.oc.hostPort}",
        "HOST":"127.0.0.1",
        "OOMOL_CONNECT_DATA_DIR":"${service.oc.dataDir}",
        "OOMOL_CONNECT_ADMIN_TOKEN":"${secret:adminToken}",
        "OOMOL_CONNECT_RUNTIME_TOKEN":"${secret:runtimeToken}",
        "OOMOL_CONNECT_ORIGIN":"${service.oc.proxyOrigin}"
      },
      "health":"/health",
      "dataDir":"oc-data",
      "console":{"token":"adminToken"},
      "keepData":true
    }
  },
  "mcpServers":{
    "oc":{"type":"http","mode":"code","url":"http://127.0.0.1:${service.oc.hostPort}/mcp","headers":{"Authorization":"Bearer ${secret:runtimeToken}"}}
  }
}`

func writeSecret(t *testing.T, plugin, name, value string) {
	t.Helper()
	path := secretPath(PluginDataDir(plugin), name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir secrets: %v", err)
	}
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeServiceStateFile(t *testing.T, plugin, body string) string {
	t.Helper()
	path := serviceStatePath(PluginDataDir(plugin))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir service state dir: %v", err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func pieceByName(t *testing.T, pieces []*PluginPieces, name string) *PluginPieces {
	t.Helper()
	for _, p := range pieces {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("plugin %q not in pieces %v", name, pieceNames(pieces))
	return nil
}

func httpServerOf(t *testing.T, servers map[string]mcp.ScopedMcpServerConfig, key string) *mcp.HTTPConfig {
	t.Helper()
	sc, ok := servers[key]
	if !ok {
		t.Fatalf("servers = %v, want key %q", servers, key)
	}
	cfg, ok := sc.Config.(*mcp.HTTPConfig)
	if !ok {
		t.Fatalf("config type = %T, want *mcp.HTTPConfig", sc.Config)
	}
	return cfg
}

func TestPlaceholders_ResolveFromDisk(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	writePluginFixture(t, dir, "apps", map[string]string{"plugin.json": appsServiceManifestJSON})
	writeSecret(t, "apps", "runtimeToken", "R")
	statePath := writeServiceStateFile(t, "apps", `{"hostPort":34567}`)

	pieces, err := LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 1 {
		t.Fatalf("pieces = %d, want 1", len(pieces))
	}
	piece := pieces[0]
	srv := httpServerOf(t, piece.McpServers, "plugin:apps:oc")
	if srv.URL != "http://127.0.0.1:34567/mcp" {
		t.Errorf("URL = %q, want the state.json host port", srv.URL)
	}
	if len(srv.Headers) != 1 || srv.Headers["Authorization"] != "Bearer R" {
		t.Errorf("Headers = %v, want exactly Bearer R from secrets/runtimeToken", srv.Headers)
	}

	// ResolveMcpServers re-reads disk on every call: ready (state.json
	// present) resolves, a removed state.json does not, restoring it does.
	if err := os.Remove(statePath); err != nil {
		t.Fatalf("remove state.json: %v", err)
	}
	if got := piece.ResolveMcpServers(); len(got) != 0 {
		t.Errorf("ResolveMcpServers without state.json = %v, want empty", got)
	}
	writeServiceStateFile(t, "apps", `{"hostPort":34568}`)
	if got := httpServerOf(t, piece.ResolveMcpServers(), "plugin:apps:oc"); got.URL != "http://127.0.0.1:34568/mcp" {
		t.Errorf("ResolveMcpServers URL = %q, want the re-read host port", got.URL)
	}
	if err := os.Remove(statePath); err != nil {
		t.Fatalf("remove state.json: %v", err)
	}

	buf := captureSlog(t)
	pieces, err = LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces without state.json: %v", err)
	}
	if _, ok := pieces[0].McpServers["plugin:apps:oc"]; ok {
		t.Errorf("McpServers = %v, want the server omitted while the service is not up", pieces[0].McpServers)
	}
	logged := buf.String()
	for _, want := range []string{`msg="plugins: mcp server waits for service/secret"`, `plugin=apps`, `server=oc`, `[${service.oc.hostPort}]`} {
		if !strings.Contains(logged, want) {
			t.Errorf("log missing %q; got:\n%s", want, logged)
		}
	}
}

// A header that resolves to "" is dropped on every header-bearing transport,
// so a manifest declaring an empty Authorization sends no header at all
// rather than an empty bearer.
func TestPlaceholders_DropEmptyHeaders(t *testing.T) {
	dir := t.TempDir()
	for _, typ := range []string{"http", "sse", "ws"} {
		writePluginFixture(t, dir, "plug", map[string]string{
			"plugin.json": `{"name":"plug","version":"1.0.0","mcpServers":{"oc":{"type":"` + typ + `","url":"http://127.0.0.1:1/mcp","headers":{"Authorization":"","X-Keep":"v"}}}}`,
		})
		pieces, err := LoadPluginPieces(dir)
		if err != nil {
			t.Fatalf("LoadPluginPieces(%s): %v", typ, err)
		}
		sc := pieces[0].McpServers["plugin:plug:oc"]
		var headers map[string]string
		switch c := sc.Config.(type) {
		case *mcp.HTTPConfig:
			headers = c.Headers
		case *mcp.SSEConfig:
			headers = c.Headers
		case *mcp.WSConfig:
			headers = c.Headers
		default:
			t.Fatalf("%s: config type = %T", typ, sc.Config)
		}
		if len(headers) != 1 || headers["X-Keep"] != "v" {
			t.Errorf("%s: Headers = %v, want exactly X-Keep", typ, headers)
		}
	}
}

func TestResolveManifestVars(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeSecret(t, "apps", "runtimeToken", "R")
	writeServiceStateFile(t, "apps", `{"hostPort":34567,"proxyPort":41001}`)

	cases := []struct {
		name       string
		raw        string
		want       string
		unresolved []string
	}{
		{"resolves all", "h=${service.oc.hostPort} p=${service.oc.proxyPort} o=${service.oc.proxyOrigin} s=${secret:runtimeToken} e=${HOME}",
			"h=34567 p=41001 o=http://127.0.0.1:41001 s=R e=${HOME}", nil},
		// The state file is plugin-level, so an unknown service id no longer
		// blocks resolution; the dedupe case rides the secret placeholder.
		{"same placeholder listed once", "${secret:gone} ${secret:gone}",
			"${secret:gone} ${secret:gone}", []string{"${secret:gone}"}},
		{"missing secret", "${secret:gone}", "${secret:gone}", []string{"${secret:gone}"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, unresolved := resolveManifestVars(tc.raw, PluginDataDir("apps"))
			if got != tc.want {
				t.Errorf("resolved = %q, want %q", got, tc.want)
			}
			if !reflect.DeepEqual(unresolved, tc.unresolved) {
				t.Errorf("unresolved = %v, want %v", unresolved, tc.unresolved)
			}
		})
	}

	// Zero is "unknown": a port that was never assigned must not resolve.
	for _, tc := range []struct{ field, one string }{{"hostPort", "1"}, {"proxyPort", "1"}, {"proxyOrigin", "http://127.0.0.1:1"}} {
		t.Run(tc.field+" zero and one", func(t *testing.T) {
			ph := "${service.oc." + tc.field + "}"
			writeServiceStateFile(t, "apps", `{"hostPort":0,"proxyPort":0}`)
			got, unresolved := resolveManifestVars(ph, PluginDataDir("apps"))
			if got != ph || !reflect.DeepEqual(unresolved, []string{ph}) {
				t.Errorf("zero %s: resolved = %q unresolved = %v; want the placeholder unresolved", tc.field, got, unresolved)
			}
			writeServiceStateFile(t, "apps", `{"hostPort":1,"proxyPort":1}`)
			if got, ok := serviceVar(PluginDataDir("apps"), tc.field); !ok || got != tc.one {
				t.Errorf("serviceVar(%s) = %q, %v; want %q, true", tc.field, got, ok, tc.one)
			}
		})
	}
	if _, ok := serviceVar(PluginDataDir("nosuch-plugin"), "hostPort"); ok {
		t.Errorf("serviceVar without state.json ok = true, want false")
	}
	if _, ok := serviceVar(PluginDataDir("apps"), "image"); ok {
		t.Errorf("serviceVar(unknown field) ok = true, want false")
	}
	// A service placeholder with no state.json behind it (the plugin data dir
	// does not exist) is listed unresolved.
	if _, unresolved := resolveManifestVars("${service.gone.hostPort}", PluginDataDir("nosuch-plugin")); !reflect.DeepEqual(unresolved, []string{"${service.gone.hostPort}"}) {
		t.Errorf("unresolved = %v, want the service-less placeholder listed", unresolved)
	}

	// dataDir goes through the same regex alternation as the port fields: a
	// bare serviceVar unit test cannot see a missing one.
	writeServiceStateFile(t, "apps", `{"hostPort":34567,"proxyPort":41001,"dataDir":"/d/oc-data"}`)
	got, unresolved := resolveManifestVars("${service.oc.dataDir}|${service.oc.hostPort}", PluginDataDir("apps"))
	if got != "/d/oc-data|34567" || unresolved != nil {
		t.Errorf("dataDir: resolved = %q unresolved = %v, want /d/oc-data|34567 and none", got, unresolved)
	}
	writeServiceStateFile(t, "apps", `{"hostPort":34567,"proxyPort":41001}`)
	if got, unresolved := resolveManifestVars("${service.oc.dataDir}", PluginDataDir("apps")); got != "${service.oc.dataDir}" || !reflect.DeepEqual(unresolved, []string{"${service.oc.dataDir}"}) {
		t.Errorf("dataDir absent: resolved = %q unresolved = %v, want the placeholder listed", got, unresolved)
	}
}

// A RawMessage that is not valid JSON cannot be re-marshalled. Only an
// in-memory manifest can carry one (the parser rejects such a file), so the
// strict and tolerant contracts are exercised directly.
func TestParseMcpServers_MarshalFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := filepath.Join(t.TempDir(), "plug")
	m := &PluginManifest{Name: "plug", McpServers: map[string]json.RawMessage{
		"bad":  json.RawMessage(`{`),
		"good": json.RawMessage(`{"type":"http","url":"http://127.0.0.1:1/mcp"}`),
	}}
	_, err := parseMcpServers("plug", root, m, true)
	fe := fileErrorOf(t, err)
	if fe.Path != filepath.Join(root, "plugin.json") || !strings.Contains(fe.Err.Error(), `re-marshal server "bad"`) {
		t.Errorf("strict error = %v (%v), want a FileError on plugin.json naming the server", fe.Path, fe.Err)
	}
	if _, ok := errors.AsType[*json.MarshalerError](err); !ok {
		t.Errorf("error %v must keep the marshal error reachable via errors.As", err)
	}

	buf := captureSlog(t)
	servers := loadMcpServersFor("plug", root, m)
	if _, ok := servers["plugin:plug:good"]; len(servers) != 1 || !ok {
		t.Errorf("servers = %v, want only plugin:plug:good", servers)
	}
	if !strings.Contains(buf.String(), "re-marshal server config") {
		t.Errorf("log missing the re-marshal warning; got:\n%s", buf.String())
	}
}

// The secret value reaches the process through its exec env and the proxy's
// Bearer header: control characters are refused there, quotes are not.
func TestReadSecret(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, ok := readSecret(PluginDataDir("apps"), "missing"); ok {
		t.Errorf("missing secret ok = true, want false")
	}
	for name, content := range map[string]string{
		"newline": "R\nx", "carriage": "R\rx", "tab": "R\tx", "nul": "R\x00x", "blank": "  ",
	} {
		writeSecret(t, "apps", name, content)
		if v, ok := readSecret(PluginDataDir("apps"), name); ok {
			t.Errorf("readSecret(%q) = %q, true; want false", content, v)
		}
	}
	for name, content := range map[string]string{"quote": "R'x", "dquote": `R"x\y`} {
		writeSecret(t, "apps", name, content)
		if v, ok := readSecret(PluginDataDir("apps"), name); !ok || v != content {
			t.Errorf("readSecret(%s) = %q, %v; want %q, true", name, v, ok, content)
		}
	}
	writeSecret(t, "apps", "trailing", "R\n")
	if v, ok := readSecret(PluginDataDir("apps"), "trailing"); !ok || v != "R" {
		t.Errorf("readSecret(trailing newline) = %q, %v; want \"R\", true", v, ok)
	}
}

func TestGenerateSecret(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secrets", "adminToken")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir secrets: %v", err)
	}
	value, err := generateSecret(path)
	if err != nil {
		t.Fatalf("generateSecret: %v", err)
	}
	if len(value) != 44 {
		t.Errorf("value length = %d, want 44 (base64 of 32 bytes)", len(value))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(data) != value {
		t.Errorf("file = %q, want the generated value %q with no trailing newline", data, value)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want 600", info.Mode().Perm())
	}

	// O_EXCL: an existing file is never overwritten; the loser reads it back.
	again, err := generateSecret(path)
	if err != nil || again != value {
		t.Errorf("generateSecret on an existing file = %q, %v; want the existing value %q, nil", again, err, value)
	}

	if _, err := generateSecret(filepath.Join(dir, "missing", "x")); err == nil || !strings.HasPrefix(err.Error(), "plugins: create ") || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("generateSecret without a parent dir = %v, want a wrapped create error (O_EXCL never creates directories)", err)
	}

	// A dangling symlink counts as "exists" for O_EXCL but cannot be read
	// back: the failure must name the read, not the create.
	if err := os.Symlink(filepath.Join(dir, "gone"), filepath.Join(dir, "secrets", "runtimeToken")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	_, err = generateSecret(filepath.Join(dir, "secrets", "runtimeToken"))
	if err == nil || !strings.HasPrefix(err.Error(), "plugins: read ") || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("generateSecret over a dangling symlink = %v, want a wrapped read error", err)
	}
}

// A plugin with a broken hooks.json must survive the tolerant pieces
// path (it boots with nil hooks at startup); dropping it would let the
// Manager treat it as uninstalled and stop its process. The strict path still fails.
func TestLoadPluginPiecesTolerant_KeepsPluginWithBrokenHooks(t *testing.T) {
	dir := t.TempDir()
	writePluginFixture(t, dir, "good", map[string]string{
		"plugin.json":      `{"name":"good","version":"1.0.0"}`,
		"hooks/hooks.json": `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"true"}]}]}}`,
	})
	hooksPath := filepath.Join(dir, "broken", "hooks", "hooks.json")
	writePluginFixture(t, dir, "broken", map[string]string{
		"plugin.json":      `{"name":"broken","version":"1.0.0"}`,
		"hooks/hooks.json": `{"hooks": {`,
	})

	if pieces, err := LoadPluginPieces(dir); err == nil || pieces != nil {
		t.Errorf("strict LoadPluginPieces = %v, %v; want an error and nil pieces", pieces, err)
	}

	buf := captureSlog(t)
	pieces, err := LoadPluginPiecesTolerant(dir)
	if err != nil {
		t.Fatalf("LoadPluginPiecesTolerant: %v", err)
	}
	if len(pieces) != 2 {
		t.Fatalf("pieces = %d (%v), want both plugins", len(pieces), pieceNames(pieces))
	}
	broken := pieceByName(t, pieces, "broken")
	if broken.Hooks != nil || broken.Manifest == nil || broken.Manifest.Name != "broken" {
		t.Errorf("broken piece = Hooks %v, Manifest %+v; want nil hooks and a loaded manifest", broken.Hooks, broken.Manifest)
	}
	if pieceByName(t, pieces, "good").Hooks == nil {
		t.Errorf("good plugin lost its hooks")
	}
	logged := buf.String()
	if !strings.Contains(logged, "hooks unreadable") {
		t.Errorf("log missing the hooks warning; got:\n%s", logged)
	}
	if strings.Contains(logged, "skip plugin") {
		t.Errorf("a broken hooks.json must degrade, not skip the plugin; got:\n%s", logged)
	}

	// Unreadable (a directory where the file should be) degrades the same way.
	if err := os.Remove(hooksPath); err != nil {
		t.Fatalf("remove hooks.json: %v", err)
	}
	if err := os.MkdirAll(hooksPath, 0o755); err != nil {
		t.Fatalf("mkdir hooks.json dir: %v", err)
	}
	buf = captureSlog(t)
	pieces, err = LoadPluginPiecesTolerant(dir)
	if err != nil {
		t.Fatalf("LoadPluginPiecesTolerant: %v", err)
	}
	if len(pieces) != 2 || pieceByName(t, pieces, "broken").Hooks != nil {
		t.Errorf("pieces = %v, want both with the broken one hook-less", pieceNames(pieces))
	}
	if !strings.Contains(buf.String(), "hooks unreadable") {
		t.Errorf("log missing the hooks warning; got:\n%s", buf.String())
	}
}

func TestReadServiceState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_, err := readServiceState(PluginDataDir("apps"))
	if err == nil || !strings.Contains(err.Error(), "plugins: read service state") || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("readServiceState without a file = %v, want a wrapped read error", err)
	}
	writeServiceStateFile(t, "apps", `{"hostPort":`)
	_, err = readServiceState(PluginDataDir("apps"))
	if err == nil || !strings.Contains(err.Error(), "plugins: parse service state") {
		t.Errorf("readServiceState with invalid JSON = %v, want a parse error", err)
	}
	if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
		t.Errorf("error %v must keep the syntax error reachable via errors.As", err)
	}
	writeServiceStateFile(t, "apps", `{"hostPort":34567,"proxyPort":41001,"dataDir":"/d/oc-data","updatedAt":"T"}`)
	st, err := readServiceState(PluginDataDir("apps"))
	if err != nil {
		t.Fatalf("readServiceState: %v", err)
	}
	if want := (serviceStateFile{HostPort: 34567, ProxyPort: 41001, DataDir: "/d/oc-data", UpdatedAt: "T"}); st != want {
		t.Errorf("state = %+v, want %+v", st, want)
	}
}

// A plugin.json that does not parse is still dropped by discovery (fail-open,
// before pieces are built): that plugin never reaches the tolerant path.
func TestLoadPluginPiecesTolerant_DropsUnparseableManifest(t *testing.T) {
	dir := t.TempDir()
	writePluginFixture(t, dir, "good", map[string]string{"plugin.json": `{"name":"good","version":"1.0.0"}`})
	writePluginFixture(t, dir, "bad", map[string]string{"plugin.json": `{"name":`})
	pieces, err := LoadPluginPiecesTolerant(dir)
	if err != nil {
		t.Fatalf("LoadPluginPiecesTolerant: %v", err)
	}
	if len(pieces) != 1 || pieces[0].Name != "good" {
		t.Errorf("pieces = %v, want exactly [good]", pieceNames(pieces))
	}
}

// Broken config.json: strict fails naming the file; tolerant keeps
// the plugin unconfigured with a warning.
func TestLoadPluginPiecesTolerant_ConfigUnreadable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	writePluginFixture(t, dir, "plug", map[string]string{"plugin.json": `{"name":"plug","version":"1.0.0","protocol":"./protocol.js"}`})
	writePluginConfig(t, "plug", `{"adminToken":`)

	if _, err := LoadPluginPieces(dir); err == nil {
		t.Errorf("strict LoadPluginPieces = nil error, want the config FileError")
	}
	buf := captureSlog(t)
	pieces, err := LoadPluginPiecesTolerant(dir)
	if err != nil {
		t.Fatalf("LoadPluginPiecesTolerant: %v", err)
	}
	if len(pieces) != 1 {
		t.Fatalf("pieces = %d (%v), want the plugin kept", len(pieces), pieceNames(pieces))
	}
	if pieces[0].Config != nil || pieces[0].Protocol == nil || pieces[0].Protocol.Config != nil {
		t.Errorf("piece = Config %v, Protocol %+v; want nil config carried into the protocol module", pieces[0].Config, pieces[0].Protocol)
	}
	if !strings.Contains(buf.String(), "config unreadable") {
		t.Errorf("log missing the config warning; got:\n%s", buf.String())
	}
}

// A discovery failure is an error, never an empty list: the caller
// would otherwise stop every tracked plugin as gone.
func TestLoadPluginPiecesTolerant_DiscoverError(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "notadir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("write %s: %v", blocker, err)
	}
	pieces, err := LoadPluginPiecesTolerant(blocker)
	if err == nil {
		t.Fatalf("LoadPluginPiecesTolerant(%q) = %v, want a discovery error", blocker, pieces)
	}
	if !strings.Contains(err.Error(), "plugins: discover: ") {
		t.Errorf("error = %q, want it to contain %q", err.Error(), "plugins: discover: ")
	}
	if pieces != nil {
		t.Errorf("pieces = %+v, want nil on discovery failure", pieces)
	}
}

// The tolerant source applies the same disabled gate: the Manager must not
// see a disabled plugin's pieces, or its process would be kept running.
func TestLoadPluginPiecesTolerant_DefaultDirAndDisabled(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"on", "off"} {
		writePluginFixture(t, dir, name, map[string]string{"plugin.json": `{"name":"` + name + `","version":"1.0.0"}`})
	}
	marker := DisabledMarkerPath(dir, "off")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	pluginsDirOverride = dir
	defer func() { pluginsDirOverride = "" }()
	pieces, err := LoadPluginPiecesTolerant("")
	if err != nil {
		t.Fatalf("LoadPluginPiecesTolerant(\"\"): %v", err)
	}
	if len(pieces) != 1 || pieces[0].Name != "on" {
		t.Errorf("pieces = %v, want exactly [on]", pieceNames(pieces))
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	pieces, err = LoadPluginPiecesTolerant("")
	if err != nil {
		t.Fatalf(`LoadPluginPiecesTolerant(""): %v`, err)
	}
	if got := pieceNames(pieces); len(got) != 2 || got[0] != "off" || got[1] != "on" {
		t.Errorf("pieces = %v, want [off on] once the marker is gone", got)
	}
	// A piece without a manifest yields an empty, non-nil server map.
	if got := (&PluginPieces{Name: "x"}).ResolveMcpServers(); got == nil || len(got) != 0 {
		t.Errorf("ResolveMcpServers without a manifest = %v, want an empty non-nil map", got)
	}
}

// A user-authored secret file may carry a double quote or a backslash —
// validSecret rejects only single quotes and control characters. The value
// is spliced into the raw JSON text, so it must be escaped there or the
// server config is dropped as invalid JSON.
func TestPlaceholders_SecretWithJSONMetaCharsArrivesVerbatim(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	writePluginFixture(t, dir, "apps", map[string]string{"plugin.json": appsServiceManifestJSON})
	const secret = `p"w\x`
	writeSecret(t, "apps", "runtimeToken", secret)
	writeServiceStateFile(t, "apps", `{"hostPort":34567}`)
	pieces, err := LoadPluginPieces(dir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	srv := httpServerOf(t, pieces[0].McpServers, "plugin:apps:oc")
	if want := "Bearer " + secret; srv.Headers["Authorization"] != want {
		t.Errorf("Authorization = %q, want %q", srv.Headers["Authorization"], want)
	}
}
