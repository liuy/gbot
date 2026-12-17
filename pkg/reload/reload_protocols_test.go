package reload

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liuy/gbot/pkg/plugins"
	"github.com/liuy/gbot/pkg/transport"
)

// newProtocolEnv extends the reload fixture with the registry the reload must
// reconcile, closing it after the test the way Cleanup would.
func newProtocolEnv(t *testing.T) (*reloadTestEnv, *plugins.ProtocolRegistry, *transport.Hub) {
	t.Helper()
	env := newReloadTestEnv(t, pinSettings)
	hub := transport.New()
	reg := plugins.NewProtocolRegistry(hub)
	t.Cleanup(func() {
		reg.ShutdownAll()
		hub.Close()
	})
	return env, reg, hub
}

// The four stages of one plugin's lifecycle across reloads: booted disabled
// (no runner), enabled (fresh runner), an unrelated reload (same runner — no
// bounce), disabled again (closed). Any missing stage is the production bug:
// a zombie VM after disable or a dead panel after enable.
func TestReload_ReconcilesProtocolRunnerLifecycle(t *testing.T) {
	env, reg, hub := newProtocolEnv(t)
	env.writePlugin(t, "cam", map[string]string{
		"plugin.json": `{"name":"cam","version":"1.0.0","protocol":"./protocol.js"}`,
		"protocol.js": `var ch = host.channel('cam')`,
	})
	marker := plugins.DisabledMarkerPath(env.plugins, "cam")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	o := NewOrchestrator(Deps{WorkingDir: env.work, ProjectDir: env.work, PluginsDir: env.plugins,
		EngineMgr: env.engineMgr, Hooks: env.hookSys, SkillReg: env.skillReg, Env: env.holder,
		Sources: env.sources, Protocols: reg})

	if rep := o.Reload(context.Background()); !rep.Applied {
		t.Fatalf("reload #1 (booted disabled) failed: %+v", rep)
	}
	if n := reg.Len(); n != 0 {
		t.Fatalf("booted disabled: runners = %d, want 0 (skipDisabled dropped the plugin)", n)
	}
	if hub.Connected("cam") {
		t.Fatal("booted disabled: no provider may exist for cam")
	}

	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if rep := o.Reload(context.Background()); !rep.Applied {
		t.Fatalf("reload #2 (enable) failed: %+v", rep)
	}
	runner1, ok := reg.Runner("cam")
	if !ok || reg.Len() != 1 {
		t.Fatalf("enabled: runner ok=%v len=%d, want exactly cam's runner", ok, reg.Len())
	}
	if !hub.Connected("cam") {
		t.Fatal("enabled: cam's provider must be registered")
	}

	if rep := o.Reload(context.Background()); !rep.Applied {
		t.Fatalf("reload #3 (no changes) failed: %+v", rep)
	}
	runner2, ok := reg.Runner("cam")
	if !ok || runner2 != runner1 {
		t.Fatalf("unrelated reload bounced the runner: %p -> %p (ok=%v)", runner1, runner2, ok)
	}
	if !hub.Connected("cam") {
		t.Fatal("cam must stay connected across an unrelated reload")
	}

	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if rep := o.Reload(context.Background()); !rep.Applied {
		t.Fatalf("reload #4 (disable) failed: %+v", rep)
	}
	if n := reg.Len(); n != 0 {
		t.Fatalf("disabled again: runners = %d, want 0", n)
	}
	if hub.Connected("cam") {
		t.Fatal("disabled again: cam's provider must be unregistered (zombie VM)")
	}
}

// A plugin whose module fails to load degrades alone: the reload still
// applies, the other plugin's runner boots, and exactly one warning names the
// broken plugin.
func TestReload_BrokenProtocolModuleDegrades(t *testing.T) {
	env, reg, hub := newProtocolEnv(t)
	env.writePlugin(t, "good", map[string]string{
		"plugin.json": `{"name":"good","version":"1.0.0","protocol":"./protocol.js"}`,
		"protocol.js": `host.log('up')`,
	})
	env.writePlugin(t, "bad", map[string]string{
		"plugin.json": `{"name":"bad","version":"1.0.0","protocol":"./protocol.js"}`,
		"protocol.js": `throw new Error('boom')`,
	})
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	o := NewOrchestrator(Deps{WorkingDir: env.work, ProjectDir: env.work, PluginsDir: env.plugins,
		EngineMgr: env.engineMgr, Hooks: env.hookSys, SkillReg: env.skillReg, Env: env.holder,
		Sources: env.sources, Protocols: reg})
	rep := o.Reload(context.Background())
	if !rep.Applied {
		t.Fatalf("reload failed: %+v", rep)
	}
	if !hub.Connected("good") {
		t.Fatal("the good plugin's runner must boot despite the broken one")
	}
	if hub.Connected("bad") {
		t.Fatal("the broken module must not leave a provider registered")
	}
	if got := reg.Len(); got != 1 {
		t.Fatalf("runners = %d, want 1 (good only)", got)
	}
	const warn = "plugins: protocol module failed on reload, plugin live view disabled"
	if got := strings.Count(buf.String(), warn); got != 1 {
		t.Fatalf("reconcile failure warnings = %d, want exactly 1, log: %s", got, buf.String())
	}
	if !strings.Contains(buf.String(), "plugin=bad") {
		t.Errorf("the warning must name the broken plugin, log: %s", buf.String())
	}
}

// The collector takes exactly the pieces that declare a protocol — pieces
// without one (and the tolerant path's manifest-less piece) must not produce
// modules, or Reconcile would boot runners for plain plugins. The output is
// sorted by plugin name regardless of the input order (deterministic boot).
func TestProtocolModulesCollectsFromPieces(t *testing.T) {
	mod := func(name string) *plugins.ProtocolModule {
		return &plugins.ProtocolModule{Plugin: name, Path: "/tmp/" + name + "/protocol.js"}
	}
	pieces := []*plugins.PluginPieces{
		{Name: "zulu", Manifest: &plugins.PluginManifest{Name: "zulu"}, Protocol: mod("zulu")},
		{Name: "plain", Manifest: &plugins.PluginManifest{Name: "plain"}},
		{Name: "alpha", Manifest: &plugins.PluginManifest{Name: "alpha"}, Protocol: mod("alpha")},
		{Name: "tolerant"},
		{Name: "mike", Manifest: &plugins.PluginManifest{Name: "mike"}, Protocol: mod("mike")},
	}
	got := protocolModules(pieces)
	if len(got) != 3 || got[0].Plugin != "alpha" || got[1].Plugin != "mike" || got[2].Plugin != "zulu" {
		t.Fatalf("protocolModules = %+v, want exactly alpha, mike, zulu in sorted order", got)
	}
	if got[0].Path != "/tmp/alpha/protocol.js" {
		t.Fatalf("module path = %q, want the piece's declaration", got[0].Path)
	}
	if got := protocolModules(nil); len(got) != 0 {
		t.Fatalf("protocolModules(nil) = %+v, want none", got)
	}
}
