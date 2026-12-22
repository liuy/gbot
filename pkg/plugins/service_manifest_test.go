package plugins

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// validServiceManifest is the valid services declaration every validation
// case mutates.
func validServiceManifest() *PluginManifest {
	return &PluginManifest{
		Name:    "apps",
		Version: "0.3.0",
		Services: map[string]*ServiceSpec{
			"oc": {
				Binary: &ServiceBinary{
					Name:       "open-connector",
					Version:    "v1.11.0",
					URL:        "https://github.com/oomol-lab/open-connector/releases/download/v1.11.0/open-connector-${OS}-${ARCH}${EXE}",
					SHA256Sums: "https://github.com/oomol-lab/open-connector/releases/download/v1.11.0/SHA256SUMS",
				},
				Env: map[string]string{
					"PORT":                        "${service.oc.hostPort}",
					"HOST":                        "127.0.0.1",
					"OOMOL_CONNECT_DATA_DIR":      "${service.oc.dataDir}",
					"OOMOL_CONNECT_ADMIN_TOKEN":   "${secret:adminToken}",
					"OOMOL_CONNECT_RUNTIME_TOKEN": "${secret:runtimeToken}",
					"OOMOL_CONNECT_ORIGIN":        "${service.oc.proxyOrigin}",
				},
				Health:   "/health",
				DataDir:  "oc-data",
				Console:  &ServiceConsole{Token: "adminToken"},
				KeepData: true,
			},
		},
		McpServers: map[string]json.RawMessage{
			"oc": json.RawMessage(`{"type":"http","mode":"code","url":"http://127.0.0.1:${service.oc.hostPort}/mcp","headers":{"Authorization":"Bearer ${secret:runtimeToken}"}}`),
		},
	}
}

// appsRootDir gives the validation a plugin root whose base name is "apps",
// which is what validate derives the data dir from (same rule as the loader).
func appsRootDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "apps")
}

// The container shape validates through the same entry point: ports, volume
// and console.port rules are its own, and exactly one of binary/image passes.
func TestManifestValidate_ContainerShapeAndKindExclusivity(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := validComposeManifest().validate(appsRootDir(t)); err != nil {
		t.Fatalf("validate(container) = %v, want nil", err)
	}
	// The port boundaries themselves are valid: container 1 and 65535, host
	// port 0 (docker picks) and 65535, an IPv6 extra binding.
	valid := validComposeManifest()
	valid.Services["oc"].Ports = []ServicePort{
		{Container: 1, HostIP: "127.0.0.1"},
		{Container: 65535, HostIP: "100.127.196.67", HostPort: 65535},
		{Container: 8080, HostIP: "::1"},
	}
	valid.Services["oc"].Console = nil
	if err := valid.validate(appsRootDir(t)); err != nil {
		t.Fatalf("validate(boundary ports) = %v, want nil", err)
	}
	cases := []struct {
		name   string
		mutate func(m *PluginManifest)
		want   string
	}{
		{"binary and image together", func(m *PluginManifest) {
			m.Services["oc"].Binary = &ServiceBinary{Name: "oc", Version: "v1", URL: "https://x/oc", SHA256Sums: "https://x/S"}
		}, "binary and image are mutually exclusive"},
		{"detach on an image", func(m *PluginManifest) {
			m.Services["oc"].Lifecycle = lifecycleDetach
		}, `lifecycle "detach" belongs to the binary shape`},
		{"neither binary nor image", func(m *PluginManifest) {
			m.Services["oc"].Image = ""
		}, "binary or image is required"},
		{"no ports", func(m *PluginManifest) {
			m.Services["oc"].Ports = nil
		}, "ports[0] is required"},
		{"console.port mismatch", func(m *PluginManifest) {
			m.Services["oc"].Console.Port = 3001
		}, "console.port 3001 must equal ports[0].container 3000"},
		{"hostPort in env", func(m *PluginManifest) {
			m.Services["oc"].Env["PORT"] = "${service.oc.hostPort}"
		}, "cannot use ${service.oc.hostPort}"},
		{"volume outside data dir", func(m *PluginManifest) {
			m.Services["oc"].Volume.From = "${GBOT_PLUGIN_DATA}/../elsewhere"
		}, "volume.from must be inside"},
		{"volume.from relative", func(m *PluginManifest) {
			m.Services["oc"].Volume.From = "oc-data"
		}, "volume.from must be an absolute path"},
		{"volume.to relative", func(m *PluginManifest) {
			m.Services["oc"].Volume.To = "app/data"
		}, "volume.to must be an absolute path"},
		{"ports[0] container 0", func(m *PluginManifest) {
			m.Services["oc"].Ports[0].Container = 0
		}, "ports[0].container 0 must be 1-65535"},
		{"ports[0] container 65536", func(m *PluginManifest) {
			m.Services["oc"].Ports[0].Container = 65536
		}, "ports[0].container 65536 must be 1-65535"},
		{"ports[0] hostPort -1", func(m *PluginManifest) {
			m.Services["oc"].Ports[0].HostPort = -1
		}, "ports[0].hostPort -1 must be 0 or 1-65535"},
		{"ports[0] hostPort 65536", func(m *PluginManifest) {
			m.Services["oc"].Ports[0].HostPort = 65536
		}, "ports[0].hostPort 65536 must be 0 or 1-65535"},
		{"ports[0] hostIp not loopback", func(m *PluginManifest) {
			m.Services["oc"].Ports[0].HostIP = "10.0.0.1"
		}, "ports[0].hostIp must be 127.0.0.1 (probed on loopback)"},
		{"ports[0] hostIp not an IP at all", func(m *PluginManifest) {
			m.Services["oc"].Ports[0].HostIP = "bogus"
		}, "ports[0].hostIp must be 127.0.0.1 (probed on loopback)"},
		{"ports[1] hostIp not an IP", func(m *PluginManifest) {
			m.Services["oc"].Ports = append(m.Services["oc"].Ports, ServicePort{Container: 8080, HostIP: "bogus"})
		}, "ports[1].hostIp \"bogus\" is not an IP address"},
		{"unknown placeholder in env", func(m *PluginManifest) {
			m.Services["oc"].Env["X"] = "${service.oc.bogus}"
		}, "unknown placeholder"},
		{"cross-service env reference", func(m *PluginManifest) {
			m.Services["oc"].Env["X"] = "${service.other.proxyPort}"
		}, "may only reference its own service"},
		{"second service invalid", func(m *PluginManifest) {
			m.Services["zz"] = &ServiceSpec{Image: "img"}
		}, "service zz: ports[0] is required"},
		{"env quote", func(m *PluginManifest) {
			m.Services["oc"].Env["X"] = "a'b"
		}, "must be a single line without quotes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := validComposeManifest()
			tc.mutate(m)
			err := m.validate(appsRootDir(t))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("validate = %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestManifestValidate_AcceptsProcessShape(t *testing.T) {
	setHome(t, t.TempDir())
	m := validServiceManifest()
	if err := m.validate(appsRootDir(t)); err != nil {
		t.Fatalf("validate = %v, want nil", err)
	}
	if got, want := m.SecretRefs(), []string{"adminToken", "runtimeToken"}; !reflect.DeepEqual(got, want) {
		t.Errorf("SecretRefs = %v, want %v", got, want)
	}
}

// A locally built binary has no release pair: both url and sha256sums empty
// validate (the daemon only ever looks the binary up in the bin dir), an
// argsFile is binary-shape only, and half a pair is a typo no installer
// should fetch.
func TestManifestValidate_LocalBinaryAndArgsFile(t *testing.T) {
	setHome(t, t.TempDir())
	local := validServiceManifest()
	local.Services["oc"].Binary = &ServiceBinary{Name: "speech", Version: "0.20.0"}
	if err := local.validate(appsRootDir(t)); err != nil {
		t.Fatalf("validate(url-less binary) = %v, want nil", err)
	}
	local.Services["oc"].ArgsFile = true
	if err := local.validate(appsRootDir(t)); err != nil {
		t.Fatalf("validate(argsFile) = %v, want nil", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(m *PluginManifest)
		want   string
	}{
		{"url without sums", func(m *PluginManifest) {
			m.Services["oc"].Binary.URL = "https://x/oc"
		}, "binary.url and binary.sha256sums must be given together"},
		{"sums without url", func(m *PluginManifest) {
			m.Services["oc"].Binary.SHA256Sums = "https://x/S"
		}, "binary.url and binary.sha256sums must be given together"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := validServiceManifest()
			m.Services["oc"].Binary = &ServiceBinary{Name: "speech", Version: "0.20.0"}
			tc.mutate(m)
			err := m.validate(appsRootDir(t))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("validate = %v, want error containing %q", err, tc.want)
			}
		})
	}
	// argsFile beside an image is dead config: rejected at load, like the
	// other image-shape fields on a binary declaration.
	compose := validComposeManifest()
	compose.Services["oc"].ArgsFile = true
	if err := compose.validate(appsRootDir(t)); err == nil || !strings.Contains(err.Error(), "argsFile belongs to the binary shape") {
		t.Errorf("validate(image+argsFile) = %v, want the shape error", err)
	}
}

func TestManifestValidate_Rejects(t *testing.T) {
	setHome(t, t.TempDir())
	cases := []struct {
		name   string
		mutate func(m *PluginManifest)
		want   string
	}{
		{"nil binary", func(m *PluginManifest) {
			m.Services["oc"].Binary = nil
		}, "service oc: binary or image is required"},
		{"binary name with a separator", func(m *PluginManifest) {
			m.Services["oc"].Binary.Name = "open/connector"
		}, `service oc: binary.name must be a file name, got "open/connector"`},
		{"empty binary version", func(m *PluginManifest) {
			m.Services["oc"].Binary.Version = ""
		}, `service oc: binary.version must be a file name, got ""`},
		{"relative binary url", func(m *PluginManifest) {
			m.Services["oc"].Binary.URL = "/releases/download/v1/open-connector"
		}, "service oc: binary.url must be an http(s) URL"},
		{"ftp binary url", func(m *PluginManifest) {
			m.Services["oc"].Binary.URL = "ftp://x/open-connector"
		}, "service oc: binary.url must be an http(s) URL"},
		{"hostless binary url", func(m *PluginManifest) {
			m.Services["oc"].Binary.URL = "https:///open-connector"
		}, "service oc: binary.url must be an http(s) URL"},
		{"relative sums url", func(m *PluginManifest) {
			m.Services["oc"].Binary.SHA256Sums = "SHA256SUMS"
		}, "service oc: binary.sha256sums must be an http(s) URL"},
		{"unknown url token", func(m *PluginManifest) {
			m.Services["oc"].Binary.URL = "https://x/open-connector-${FOO}"
		}, "service oc: binary.url: unknown placeholder ${FOO}"},
		{"unknown token after a known one", func(m *PluginManifest) {
			m.Services["oc"].Binary.URL = "https://x/open-connector-${OS}-${FOO}"
		}, "service oc: binary.url: unknown placeholder ${FOO}"},
		{"health without a slash", func(m *PluginManifest) {
			m.Services["oc"].Health = "health"
		}, `service oc: health must be a path starting with /, got "health"`},
		{"health as a url", func(m *PluginManifest) {
			m.Services["oc"].Health = "http://127.0.0.1:1/health"
		}, `service oc: health must be a path starting with /, got "http://127.0.0.1:1/health"`},
		{"health with a scheme inside the path", func(m *PluginManifest) {
			m.Services["oc"].Health = "/proxy://callback"
		}, `service oc: health must be a path starting with /, got "/proxy://callback"`},
		{"empty env key", func(m *PluginManifest) {
			m.Services["oc"].Env[""] = "x"
		}, "service oc: env key must not be empty"},
		{"dataDir placeholder without a dataDir", func(m *PluginManifest) {
			m.Services["oc"].DataDir = ""
		}, "service oc: env OOMOL_CONNECT_DATA_DIR: ${service.oc.dataDir} needs a dataDir declaration"},
		{"other service in env", func(m *PluginManifest) {
			m.Services["oc"].Env["X"] = "${service.other.proxyPort}"
		}, "may only reference its own service, got ${service.other.proxyPort}"},
		{"unknown field in env", func(m *PluginManifest) {
			m.Services["oc"].Env["X"] = "${service.oc.image}"
		}, "unknown placeholder ${service.oc.image}"},
		{"console token undeclared", func(m *PluginManifest) {
			m.Services["oc"].Console.Token = "nope"
		}, `console.token "nope" is not declared`},
		{"nil service", func(m *PluginManifest) {
			m.Services["oc2"] = nil
		}, "service oc2: empty declaration"},
		{"unknown lifecycle", func(m *PluginManifest) {
			m.Services["oc"].Lifecycle = "zombie"
		}, `service oc: lifecycle must be "managed" or "detach", got "zombie"`},
		{"secret typo in mcp", func(m *PluginManifest) {
			m.McpServers["oc"] = json.RawMessage(`{"type":"http","url":"http://127.0.0.1:1/mcp","headers":{"Authorization":"Bearer ${secret:typo}"}}`)
		}, "${secret:typo}"},
		{"undeclared service in mcp", func(m *PluginManifest) {
			m.McpServers["oc"] = json.RawMessage(`{"type":"http","url":"http://127.0.0.1:${service.oc.hostPort}/mcp","headers":{"X":"${service.nope.proxyPort}"}}`)
		}, "service.nope.proxyPort"},
		{"secret typo after a valid one", func(m *PluginManifest) {
			m.McpServers["oc"] = json.RawMessage(`{"type":"http","url":"http://127.0.0.1:1/mcp","headers":{"A":"${secret:runtimeToken}","B":"${secret:typo}"}}`)
		}, "${secret:typo}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := validServiceManifest()
			tc.mutate(m)
			err := m.validate(appsRootDir(t))
			if err == nil {
				t.Fatalf("validate = nil, want error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("validate = %q, want it to contain %q", err.Error(), tc.want)
			}
		})
	}
}

// The lifecycle field parses from plugin.json and only the three documented
// values pass validation: empty (the default ownership), managed (same,
// spelled out) and detach.
func TestManifestValidate_LifecycleValues(t *testing.T) {
	setHome(t, t.TempDir())
	for _, v := range []string{"", lifecycleManaged, lifecycleDetach} {
		m := validServiceManifest()
		m.Services["oc"].Lifecycle = v
		if err := m.validate(appsRootDir(t)); err != nil {
			t.Errorf("lifecycle %q: validate = %v, want nil", v, err)
		}
	}
	for _, v := range []string{"detached", "MANAGED", " auto ", "0"} {
		m := validServiceManifest()
		m.Services["oc"].Lifecycle = v
		err := m.validate(appsRootDir(t))
		if err == nil || !strings.Contains(err.Error(), `lifecycle must be "managed" or "detach"`) {
			t.Errorf("lifecycle %q: validate = %v, want the allowed-values error", v, err)
		}
	}

	// Through the loader, so the JSON tag itself is pinned: detach round-trips
	// into the spec, an unknown value fails the plugin like any bad manifest.
	root := filepath.Join(t.TempDir(), "apps")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", root, err)
	}
	good := `{"name":"apps","version":"0.3.0","services":{"oc":{"binary":{"name":"speech","version":"0.20.0"},"health":"/health","lifecycle":"detach"}}}`
	if err := os.WriteFile(filepath.Join(root, "plugin.json"), []byte(good), 0o644); err != nil {
		t.Fatalf("write plugin.json: %v", err)
	}
	m, err := LoadManifest(root)
	if err != nil {
		t.Fatalf("LoadManifest = %v, want the detach manifest", err)
	}
	if got := m.Services["oc"].Lifecycle; got != lifecycleDetach {
		t.Errorf("loaded lifecycle = %q, want %q", got, lifecycleDetach)
	}
	bad := `{"name":"apps","version":"0.3.0","services":{"oc":{"binary":{"name":"speech","version":"0.20.0"},"health":"/health","lifecycle":"forever"}}}`
	if err := os.WriteFile(filepath.Join(root, "plugin.json"), []byte(bad), 0o644); err != nil {
		t.Fatalf("write plugin.json: %v", err)
	}
	if _, err := LoadManifest(root); err == nil || !strings.Contains(err.Error(), `lifecycle must be "managed" or "detach"`) {
		t.Errorf("LoadManifest = %v, want the lifecycle validation error", err)
	}
}

// A service without a console validates: the nil check must short-circuit
// before the token lookup, not dereference the missing console.
func TestManifestValidate_ConsoleLessService(t *testing.T) {
	setHome(t, t.TempDir())
	m := validServiceManifest()
	m.Services["oc"].Console = nil
	if err := m.validate(appsRootDir(t)); err != nil {
		t.Fatalf("validate without a console = %v, want nil", err)
	}
}

// http is a first-class scheme for the binary URLs: the packaging script and
// make install fetch over it (the daemon never does).
func TestManifestValidate_HTTPBinaryURLsAccepted(t *testing.T) {
	setHome(t, t.TempDir())
	m := validServiceManifest()
	m.Services["oc"].Binary.URL = "http://mirror.internal/open-connector-${OS}-${ARCH}${EXE}"
	m.Services["oc"].Binary.SHA256Sums = "http://mirror.internal/SHA256SUMS"
	if err := m.validate(appsRootDir(t)); err != nil {
		t.Fatalf("validate with http binary URLs = %v, want nil", err)
	}
}

// A secret with a quote is legal now that values travel through exec env
// and headers; only control characters are refused.
func TestManifestValidate_AcceptsQuotesInEnv(t *testing.T) {
	setHome(t, t.TempDir())
	m := validServiceManifest()
	m.Services["oc"].Env["X"] = "it's fine \"too\""
	if err := m.validate(appsRootDir(t)); err != nil {
		t.Fatalf("validate = %v, want nil for quoted env values", err)
	}
}

func TestManifestValidate_DataDirRules(t *testing.T) {
	setHome(t, t.TempDir())
	// filepath.Join keeps the nested case a clean path on every OS; a name
	// that merely starts with two dots is not a parent reference.
	for _, d := range []string{"oc-data", filepath.Join("oc-data", "nested"), "a.b_c-d", "..hidden"} {
		m := validServiceManifest()
		m.Services["oc"].DataDir = d
		if err := m.validate(appsRootDir(t)); err != nil {
			t.Errorf("dataDir %q: validate = %v, want nil", d, err)
		}
	}
	for _, d := range []string{"../x", "/abs", "a/../b", "a/./b", ".", "..", "${GBOT_PLUGIN_DATA}/x"} {
		m := validServiceManifest()
		m.Services["oc"].DataDir = d
		err := m.validate(appsRootDir(t))
		if err == nil {
			t.Errorf("dataDir %q: validate = nil, want error", d)
			continue
		}
		if !strings.Contains(err.Error(), "dataDir must be a clean relative path") {
			t.Errorf("dataDir %q: validate = %q, want the clean-relative-path rule", d, err.Error())
		}
	}
	// Absent is fine when nothing references it.
	m := validServiceManifest()
	m.Services["oc"].DataDir = ""
	delete(m.Services["oc"].Env, "OOMOL_CONNECT_DATA_DIR")
	if err := m.validate(appsRootDir(t)); err != nil {
		t.Errorf("validate without a dataDir = %v, want nil", err)
	}
}

// Every placeholder in a value counts: the console token may be declared as
// the second secret on a line.
func TestManifestValidate_EveryPlaceholderInAValueCounts(t *testing.T) {
	setHome(t, t.TempDir())
	m := validServiceManifest()
	delete(m.Services["oc"].Env, "OOMOL_CONNECT_ADMIN_TOKEN")
	m.Services["oc"].Env["X"] = "${secret:zzz} ${secret:adminToken}"
	if err := m.validate(appsRootDir(t)); err != nil {
		t.Fatalf("validate = %v, want nil (adminToken is the second ref on the line)", err)
	}
	if got, want := m.SecretRefs(), []string{"adminToken", "runtimeToken", "zzz"}; !reflect.DeepEqual(got, want) {
		t.Errorf("SecretRefs = %v, want %v", got, want)
	}
}

func TestManifestValidate_NoServicesIsNoop(t *testing.T) {
	m := &PluginManifest{Name: "plain", McpServers: map[string]json.RawMessage{
		// A pre-services plugin may still use ${VAR} env expansion; nothing
		// here is a managed placeholder, so nothing is validated.
		"oc": json.RawMessage(`{"type":"http","url":"http://127.0.0.1:${PORT}/mcp"}`),
	}}
	if err := m.validate(appsRootDir(t)); err != nil {
		t.Fatalf("validate = %v, want nil", err)
	}
	if got := m.SecretRefs(); got != nil {
		t.Errorf("SecretRefs = %v, want nil", got)
	}
}

// LoadManifest must run validate: an invalid services block fails the plugin
// like a malformed plugin.json does.
func TestLoadManifest_RejectsInvalidServices(t *testing.T) {
	setHome(t, t.TempDir())
	root := filepath.Join(t.TempDir(), "apps")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", root, err)
	}
	bad := `{"name":"apps","version":"0.3.0","services":{"oc":{"binary":{"name":"oc","version":"v1","url":"https://x/oc","sha256sums":"https://x/SHA256SUMS"},"health":"health"}}}`
	if err := os.WriteFile(filepath.Join(root, "plugin.json"), []byte(bad), 0o644); err != nil {
		t.Fatalf("write plugin.json: %v", err)
	}
	m, err := LoadManifest(root)
	if err == nil {
		t.Fatalf("LoadManifest = %+v, want a validation error", m)
	}
	if !strings.HasPrefix(err.Error(), "validate manifest: ") || !strings.Contains(err.Error(), "health must be a path") {
		t.Errorf("LoadManifest error = %q, want a wrapped validation error naming health", err.Error())
	}
}

// resolveWithin resolves symlinks on both sides before the containment
// check, so a link inside the data dir cannot aim creation outside it.
func TestResolveWithin(t *testing.T) {
	data := t.TempDir()
	out := t.TempDir()
	// Expectations are spelled with the real path: resolveWithin returns
	// evaluated paths, which differ from data where TMPDIR is a symlink.
	real, err := filepath.EvalSymlinks(data)
	if err != nil {
		t.Fatalf("eval %s: %v", data, err)
	}

	t.Run("target missing", func(t *testing.T) {
		resolved, ok := resolveWithin(data, filepath.Join(data, "oc-data"))
		if !ok {
			t.Fatalf("resolveWithin(missing target) ok = false, want true")
		}
		if resolved != filepath.Join(real, "oc-data") {
			t.Errorf("resolved = %q, want %q", resolved, filepath.Join(real, "oc-data"))
		}
	})

	// Every refusal returns an empty path: the Manager must never act on a
	// half-resolved location it then decides not to trust.
	refused := func(name, dir, p string) {
		t.Helper()
		resolved, ok := resolveWithin(dir, p)
		if ok || resolved != "" {
			t.Errorf("%s: resolveWithin(%q) = %q, %v; want \"\", false", name, p, resolved, ok)
		}
	}

	t.Run("symlinked ancestor escapes", func(t *testing.T) {
		if err := os.Symlink(out, filepath.Join(data, "link")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		refused("link out", data, filepath.Join(data, "link", "x"))
		if _, err := os.Lstat(filepath.Join(out, "x")); !os.IsNotExist(err) {
			t.Errorf("resolveWithin must not create anything, stat <out>/x err = %v", err)
		}
	})

	t.Run("dangling symlinked ancestor", func(t *testing.T) {
		if err := os.Symlink(filepath.Join(out, "gone"), filepath.Join(data, "dangle")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		refused("dangling link", data, filepath.Join(data, "dangle", "x"))
	})

	t.Run("interior dot segments", func(t *testing.T) {
		resolved, ok := resolveWithin(data, filepath.Join(data, "sub", "..", "oc-data"))
		if !ok {
			t.Fatalf("resolveWithin(sub/../oc-data) ok = false, want true")
		}
		if resolved != filepath.Join(real, "oc-data") {
			t.Errorf("resolved = %q, want %q", resolved, filepath.Join(real, "oc-data"))
		}
	})

	t.Run("data dir itself is a symlink", func(t *testing.T) {
		home := t.TempDir()
		if err := os.Symlink(data, filepath.Join(home, "data")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		link := filepath.Join(home, "data")
		resolved, ok := resolveWithin(link, filepath.Join(link, "oc-data"))
		if !ok {
			t.Fatalf("resolveWithin(symlinked data dir) ok = false, want true")
		}
		if resolved != filepath.Join(real, "oc-data") {
			t.Errorf("resolved = %q, want %q (both sides evaluated)", resolved, filepath.Join(real, "oc-data"))
		}
	})

	t.Run("target is a symlink out", func(t *testing.T) {
		if err := os.Symlink(out, filepath.Join(data, "oc-data")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		refused("symlink to outside", data, filepath.Join(data, "oc-data"))
	})

	t.Run("data dir missing", func(t *testing.T) {
		refused("missing data dir", filepath.Join(data, "nope"), filepath.Join(data, "nope", "x"))
	})
}

func TestCleanWithin(t *testing.T) {
	dir := filepath.Join(string(filepath.Separator), "home", "u", "data")
	inside := []string{
		filepath.Join(dir, "oc-data"),
		filepath.Join(dir, "a", "..", "b"),
	}
	for _, p := range inside {
		if !cleanWithin(dir, p) {
			t.Errorf("cleanWithin(%q) = false, want true", p)
		}
	}
	outside := []string{dir, dir + "-other/x", filepath.Join(dir, "..", "escape"), "/etc"}
	for _, p := range outside {
		if cleanWithin(dir, p) {
			t.Errorf("cleanWithin(%q) = true, want false", p)
		}
	}
}

func TestSecretRefs(t *testing.T) {
	m := &PluginManifest{
		Services: map[string]*ServiceSpec{
			"a": {Env: map[string]string{"X": "${secret:b} ${secret:a}", "Y": "${service.a.proxyOrigin}"}},
			"b": nil,
		},
		McpServers: map[string]json.RawMessage{"s": json.RawMessage(`{"url":"${secret:c}"}`)},
	}
	want := []string{"a", "b", "c"}
	if got := m.SecretRefs(); !reflect.DeepEqual(got, want) {
		t.Errorf("SecretRefs = %v, want %v", got, want)
	}
	if got := (&PluginManifest{}).SecretRefs(); got != nil {
		t.Errorf("empty manifest SecretRefs = %v, want nil", got)
	}
}

// A binary declaration with image-shape fields is dead config the daemon
// would silently ignore — validation rejects it instead.
func TestManifestValidate_BinaryShapeRejectsImageFields(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	m := &PluginManifest{
		Name: "apps",
		Services: map[string]*ServiceSpec{"oc": {
			Binary: &ServiceBinary{Name: "oc", Version: "v1", URL: "https://x/oc", SHA256Sums: "https://x/S"},
			Volume: &ServiceVolume{From: "/x", To: "/app/data"},
			Ports:  []ServicePort{{Container: 3000, HostIP: "127.0.0.1"}},
			Env:    map[string]string{"PORT": "${service.oc.hostPort}"},
			Health: "/health",
		}},
	}
	err := m.validate(appsRootDir(t))
	if err == nil || !strings.Contains(err.Error(), "volume and ports belong to the image shape") {
		t.Fatalf("validate(binary with volume/ports) = %v, want the image-shape fields error", err)
	}
}
