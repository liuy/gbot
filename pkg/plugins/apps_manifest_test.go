package plugins

import (
	"encoding/json"
	"reflect"
	"testing"
)

// The shipped apps manifest declares a managed service: LoadManifest runs the
// full validation on it, so a typo here would silently drop the plugin at load.
func TestAppsManifestDeclaresManagedService(t *testing.T) {
	m, err := LoadManifest("../../plugins/apps")
	if err != nil {
		t.Fatalf("LoadManifest(plugins/apps): %v", err)
	}
	if m.Name != "apps" || m.Version != "0.2.0" {
		t.Errorf("name/version = %s/%s, want apps/0.2.0", m.Name, m.Version)
	}
	want := map[string]*ServiceSpec{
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
	}
	if !reflect.DeepEqual(m.Services, want) {
		t.Errorf("services = %+v\nwant %+v", m.Services, want)
	}
	if refs := m.SecretRefs(); !reflect.DeepEqual(refs, []string{"adminToken", "runtimeToken"}) {
		t.Errorf("SecretRefs = %q, want [adminToken runtimeToken]", refs)
	}

	// RawMessage keeps the file's whitespace and key order, so compare the
	// compacted JSON the encoder produces.
	if got := mustJSON(t, m.McpServers); got != `{"oc":{"type":"http","mode":"code","url":"http://127.0.0.1:${service.oc.hostPort}/mcp","headers":{"Authorization":"Bearer ${secret:runtimeToken}"}}}` {
		t.Errorf("mcpServers = %s", got)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
