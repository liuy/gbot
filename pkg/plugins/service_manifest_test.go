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
		Version: "0.2.0",
		Services: map[string]*ServiceSpec{
			"oc": {
				Image:  "ghcr.io/oomol-lab/open-connector:v1.11.0",
				Volume: &ServiceVolume{From: "${GBOT_PLUGIN_DATA}/oc-data", To: "/app/data"},
				Env: map[string]string{
					"OOMOL_CONNECT_ADMIN_TOKEN":   "${secret:adminToken}",
					"OOMOL_CONNECT_RUNTIME_TOKEN": "${secret:runtimeToken}",
					"OOMOL_CONNECT_ORIGIN":        "${service.oc.proxyOrigin}",
				},
				Ports:    []ServicePort{{Container: 3000, HostIP: "127.0.0.1"}},
				Console:  &ServiceConsole{Port: 3000, Token: "adminToken"},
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

func TestManifestValidate_AcceptsD1Shape(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	m := validServiceManifest()
	if err := m.validate(appsRootDir(t)); err != nil {
		t.Fatalf("validate = %v, want nil", err)
	}
	if got, want := m.SecretRefs(), []string{"adminToken", "runtimeToken"}; !reflect.DeepEqual(got, want) {
		t.Errorf("SecretRefs = %v, want %v", got, want)
	}
}

func TestManifestValidate_Rejects(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cases := []struct {
		name   string
		mutate func(m *PluginManifest)
		want   string
	}{
		{"ports[0] on all interfaces", func(m *PluginManifest) {
			m.Services["oc"].Ports[0].HostIP = "0.0.0.0"
		}, "must be 127.0.0.1"},
		{"console port mismatch", func(m *PluginManifest) {
			m.Services["oc"].Console.Port = 3001
		}, "console.port 3001 must equal ports[0].container 3000"},
		{"secret typo in mcp", func(m *PluginManifest) {
			m.McpServers["oc"] = json.RawMessage(`{"type":"http","url":"http://127.0.0.1:1/mcp","headers":{"Authorization":"Bearer ${secret:typo}"}}`)
		}, "${secret:typo}"},
		{"undeclared service in mcp", func(m *PluginManifest) {
			m.McpServers["oc"] = json.RawMessage(`{"type":"http","url":"http://127.0.0.1:${service.oc.hostPort}/mcp","headers":{"X":"${service.nope.proxyPort}"}}`)
		}, "service.nope.proxyPort"},
		{"secret typo after a valid one", func(m *PluginManifest) {
			m.McpServers["oc"] = json.RawMessage(`{"type":"http","url":"http://127.0.0.1:1/mcp","headers":{"A":"${secret:runtimeToken}","B":"${secret:typo}"}}`)
		}, "${secret:typo}"},
		{"quote in env", func(m *PluginManifest) {
			m.Services["oc"].Env["X"] = "a'b"
		}, "env X must be a single line without quotes"},
		{"newline in env", func(m *PluginManifest) {
			m.Services["oc"].Env["X"] = "a\nb"
		}, "env X must be a single line without quotes"},
		{"relative volume.from", func(m *PluginManifest) {
			m.Services["oc"].Volume.From = "oc-data"
		}, "volume.from must be an absolute path"},
		{"relative volume.to", func(m *PluginManifest) {
			m.Services["oc"].Volume.To = "data"
		}, "volume.to must be an absolute path"},
		{"hostPort in env", func(m *PluginManifest) {
			m.Services["oc"].Env["X"] = "${service.oc.hostPort}"
		}, "cannot use ${service.oc.hostPort}"},
		{"hostPort after a valid ref in env", func(m *PluginManifest) {
			m.Services["oc"].Env["X"] = "${service.oc.proxyPort} ${service.oc.hostPort}"
		}, "cannot use ${service.oc.hostPort}"},
		{"other service in env", func(m *PluginManifest) {
			m.Services["oc"].Env["X"] = "${service.other.proxyPort}"
		}, "may only reference its own service, got ${service.other.proxyPort}"},
		{"unknown field in env", func(m *PluginManifest) {
			m.Services["oc"].Env["X"] = "${service.oc.image}"
		}, "unknown placeholder ${service.oc.image}"},
		{"extra port bad ip", func(m *PluginManifest) {
			m.Services["oc"].Ports = append(m.Services["oc"].Ports, ServicePort{Container: 1, HostIP: "notanip"})
		}, `ports[1].hostIp "notanip" is not an IP address`},
		{"extra port v6 ok field range", func(m *PluginManifest) {
			m.Services["oc"].Ports = append(m.Services["oc"].Ports, ServicePort{Container: 70000, HostIP: "::1"})
		}, "ports[1].container 70000 must be 1-65535"},
		{"container port zero", func(m *PluginManifest) {
			m.Services["oc"].Ports[0].Container = 0
		}, "ports[0].container 0 must be 1-65535"},
		{"host port out of range", func(m *PluginManifest) {
			m.Services["oc"].Ports = append(m.Services["oc"].Ports, ServicePort{Container: 80, HostIP: "127.0.0.1", HostPort: 70000})
		}, "ports[1].hostPort 70000 must be 0 or 1-65535"},
		{"image missing", func(m *PluginManifest) {
			m.Services["oc"].Image = ""
		}, "image is required"},
		{"ports missing", func(m *PluginManifest) {
			m.Services["oc"].Ports = nil
		}, "ports[0] is required"},
		{"console token undeclared", func(m *PluginManifest) {
			m.Services["oc"].Console.Token = "nope"
		}, `console.token "nope" is not declared`},
		{"nil service", func(m *PluginManifest) {
			m.Services["oc2"] = nil
		}, "service oc2: empty declaration"},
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

func TestManifestValidate_ExtraPortsAndV6Accepted(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	m := validServiceManifest()
	m.Services["oc"].Ports = append(m.Services["oc"].Ports,
		ServicePort{Container: 3000, HostIP: "100.127.196.67", HostPort: 3000},
		ServicePort{Container: 8080, HostIP: "::1"})
	if err := m.validate(appsRootDir(t)); err != nil {
		t.Fatalf("validate = %v, want nil for extra loopback and IPv6 bindings", err)
	}
}

// Every placeholder in a value counts: the console token may be declared as
// the second secret on a line.
func TestManifestValidate_EveryPlaceholderInAValueCounts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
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

// volume.from must be a strict descendant of the plugin data dir, after
// ${GBOT_PLUGIN_DATA} expansion and lexical cleaning.
func TestManifestValidate_VolumeFromInsideDataDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dataDir := PluginDataDir("apps")

	rejected := []string{"/etc", "${GBOT_PLUGIN_DATA}/../other/x", dataDir, dataDir + "/oc-data/../.."}
	for _, from := range rejected {
		m := validServiceManifest()
		m.Services["oc"].Volume.From = from
		err := m.validate(appsRootDir(t))
		if err == nil {
			t.Errorf("volume.from %q: validate = nil, want error", from)
			continue
		}
		if !strings.Contains(err.Error(), "volume.from must be inside "+dataDir) {
			t.Errorf("volume.from %q: validate = %q, want it to contain the data dir", from, err.Error())
		}
	}

	accepted := []string{"${GBOT_PLUGIN_DATA}/oc-data", filepath.Join(dataDir, "oc-data", "sub", "..", "sub2"), dataDir + "/oc-data/./sub"}
	for _, from := range accepted {
		m := validServiceManifest()
		m.Services["oc"].Volume.From = from
		if err := m.validate(appsRootDir(t)); err != nil {
			t.Errorf("volume.from %q: validate = %v, want nil", from, err)
		}
	}
}

// LoadManifest must run validate: an invalid services block fails the plugin
// like a malformed plugin.json does.
func TestLoadManifest_RejectsInvalidServices(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := filepath.Join(t.TempDir(), "apps")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", root, err)
	}
	bad := `{"name":"apps","version":"0.2.0","services":{"oc":{"image":"img","ports":[{"container":3000,"hostIp":"0.0.0.0"}]}}}`
	if err := os.WriteFile(filepath.Join(root, "plugin.json"), []byte(bad), 0o644); err != nil {
		t.Fatalf("write plugin.json: %v", err)
	}
	m, err := LoadManifest(root)
	if err == nil {
		t.Fatalf("LoadManifest = %+v, want a validation error", m)
	}
	if !strings.HasPrefix(err.Error(), "validate manifest: ") || !strings.Contains(err.Error(), "must be 127.0.0.1") {
		t.Errorf("LoadManifest error = %q, want a wrapped validation error naming ports[0]", err.Error())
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

// Port bounds are inclusive at both ends: 1 and 65535 are valid container
// ports, 0 (docker picks) through 65535 are valid host ports.
func TestManifestValidate_PortBoundaries(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	accepted := []struct {
		name string
		port ServicePort
	}{
		{"container 1", ServicePort{Container: 1, HostIP: "127.0.0.1"}},
		{"container 65535", ServicePort{Container: 65535, HostIP: "127.0.0.1"}},
		{"host 65535", ServicePort{Container: 3000, HostIP: "127.0.0.1", HostPort: 65535}},
	}
	for _, tc := range accepted {
		m := validServiceManifest()
		m.Services["oc"].Ports = []ServicePort{tc.port}
		m.Services["oc"].Console.Port = tc.port.Container
		if err := m.validate(appsRootDir(t)); err != nil {
			t.Errorf("%s: validate = %v, want nil", tc.name, err)
		}
	}
	rejected := []struct {
		name string
		port ServicePort
		want string
	}{
		{"container 65536", ServicePort{Container: 65536, HostIP: "127.0.0.1"}, "ports[0].container 65536 must be 1-65535"},
		{"host -1", ServicePort{Container: 3000, HostIP: "127.0.0.1", HostPort: -1}, "ports[0].hostPort -1 must be 0 or 1-65535"},
		{"host 65536", ServicePort{Container: 3000, HostIP: "127.0.0.1", HostPort: 65536}, "ports[0].hostPort 65536 must be 0 or 1-65535"},
	}
	for _, tc := range rejected {
		m := validServiceManifest()
		m.Services["oc"].Ports = []ServicePort{tc.port}
		err := m.validate(appsRootDir(t))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: validate = %v, want error containing %q", tc.name, err, tc.want)
		}
	}
}
