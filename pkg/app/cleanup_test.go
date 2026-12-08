package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/config"
	"github.com/liuy/gbot/pkg/engine"
	"github.com/liuy/gbot/pkg/lsp"
	mcp "github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/plugins"
	"github.com/liuy/gbot/pkg/reload"
	"github.com/liuy/gbot/pkg/tool/repl"
	"github.com/liuy/gbot/pkg/transport"
)

func TestCleanup_ClosesAllEngines(t *testing.T) {
	mgr := engine.NewEngineManager()
	var closeCount atomic.Int32
	for i := range 3 {
		eng := engine.New(&engine.Params{})
		eng.SetOnClose(func(sessionID string) {
			closeCount.Add(1)
		})
		mgr.Add(&engine.EngineViewState{
			Engine: eng,
			Model:  "test",
			ID:     fmt.Sprintf("e%d", i),
			Name:   fmt.Sprintf("e%d", i),
		})
	}
	inst := &Instance{EngineMgr: mgr}
	inst.Cleanup()
	if got := closeCount.Load(); got != 3 {
		t.Errorf("closeCount = %d, want 3", got)
	}
}

func TestCleanup_NilSafe(t *testing.T) {
	inst := &Instance{}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Cleanup panicked on zero-value Instance: %v", r)
		}
	}()
	inst.Cleanup()
}

func TestCleanup_EmptyEngineMgr(t *testing.T) {
	mgr := engine.NewEngineManager()
	inst := &Instance{EngineMgr: mgr}
	inst.Cleanup()
}

func TestCleanup_ShutsDownLSPRegistry(t *testing.T) {
	mainDir := t.TempDir()
	wtDir := t.TempDir()
	reg := lsp.NewRegistry(mainDir)
	spec := lsp.ServerSpec{Name: "fakels", Language: "Go", FileExts: []string{".go"}}

	// The server side is drained rather than closed: closing it first would EOF
	// each client's read loop on its own, so the Dead assertions below would
	// pass even if Cleanup never shut the registry down.
	clients := []*lsp.Client{
		drainedClient(t, reg, "fakels", mainDir, spec),
		drainedClient(t, reg, "fakels", wtDir, spec),
	}
	if got := len(reg.LiveServers()); got != 2 {
		t.Fatalf("len(LiveServers) before Cleanup = %d, want 2", got)
	}

	(&Instance{LSPReg: reg}).Cleanup()

	if got := len(reg.LiveServers()); got != 0 {
		t.Errorf("len(LiveServers) after Cleanup = %d, want 0", got)
	}
	for i, c := range clients {
		select {
		case <-c.Dead():
		case <-time.After(8 * time.Second):
			t.Errorf("client %d (%s) was not shut down by Cleanup", i, c.Name())
		}
	}
}

func drainedClient(t *testing.T, reg *lsp.Registry, name, root string, spec lsp.ServerSpec) *lsp.Client {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := serverConn.Read(buf); err != nil {
				return
			}
		}
	}()
	c := lsp.NewTestClient(name, clientConn)
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})
	reg.InjectClientInRoot(name, root, spec, c)
	return c
}

func TestCleanup_ClosesProtocolRunners(t *testing.T) {
	mod := writeProtocolModule(t, "cam", `var ch = host.channel('cam')`)
	hub, runners := wireTransport(&plugins.LoadedPlugins{Protocols: []plugins.ProtocolModule{mod}})
	defer hub.Close()
	if len(runners) != 1 || !hub.Connected("cam") {
		t.Fatal("setup: runner must be wired")
	}
	// Hub deliberately NOT in the Instance: the only path that can
	// unregister "cam" is the runner's own Close.
	inst := &Instance{ProtocolRunners: runners}
	inst.Cleanup()
	if hub.Connected("cam") {
		t.Fatal("Cleanup must close protocol runners (unregister from the hub)")
	}
}

type cleanupFakeConn struct{}

func (cleanupFakeConn) ConnType() string { return "fake" }

// cleanupWarnCapture records Warn-and-above records so the test can pin the
// happy path to zero warnings — this is what kills the `err != nil` negation
// mutant on the cleanup.go error branch (same pattern as pkg/lsp/mutate_sweep_test.go:48,
// pkg/plugins/host_test.go:429, pkg/hub/hub_internal_test.go:33). Safe to swap the
// default logger: pkg/app has zero t.Parallel() tests.
type cleanupWarnCapture struct{ warned []string }

func (h *cleanupWarnCapture) Enabled(context.Context, slog.Level) bool { return true }
func (h *cleanupWarnCapture) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		h.warned = append(h.warned, r.Message)
	}
	return nil
}
func (h *cleanupWarnCapture) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *cleanupWarnCapture) WithGroup(string) slog.Handler      { return h }

func TestCleanup_ClosesMcpRegistry(t *testing.T) {
	reg := mcp.NewRegistry(nil, mcp.ChangeCallbacks{})
	reg.SetConnectionForTest("srv", cleanupFakeConn{})
	holder := reload.NewEnvHolder(&reload.Env{McpReg: reg})

	prev := slog.Default()
	logs := &cleanupWarnCapture{}
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(prev) })

	(&Instance{EnvHolder: holder}).Cleanup()

	if _, ok := reg.GetConnection("srv"); ok {
		t.Fatal("Cleanup left the MCP registry connection open")
	}
	// Happy path must be silent: DreamDone/Store are nil in this Instance, so
	// the only Warn Cleanup can emit here is the mcp-registry error branch —
	// which must not fire when Close succeeds.
	if len(logs.warned) != 0 {
		t.Fatalf("Cleanup logged warnings on the happy path: %v", logs.warned)
	}
}

// A reload-built env may carry no registry; the close must be nil-guarded.
func TestCleanup_NilMcpRegInEnv(t *testing.T) {
	holder := reload.NewEnvHolder(&reload.Env{})
	(&Instance{EnvHolder: holder}).Cleanup() // must not panic
}

// Cleanup's teardown steps are side effects, not nil checks: the hub's providers
// must actually be closed (onGone fires) and a dream timer still running past the
// join window must be reported rather than silently joined-and-skipped.
func TestCleanup_ClosesTransportHubAndReportsStuckDream(t *testing.T) {
	var gone atomic.Int32
	hub := transport.New()
	hub.RegisterInproc("proto", func([]byte) {}, func() { gone.Add(1) })
	orig := dreamJoinTimeout
	dreamJoinTimeout = 20 * time.Millisecond
	t.Cleanup(func() { dreamJoinTimeout = orig })
	prev := slog.Default()
	logs := &cleanupWarnCapture{}
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(prev) })

	(&Instance{TransportHub: hub, DreamDone: make(chan struct{})}).Cleanup()

	if got := gone.Load(); got != 1 {
		t.Errorf("transport provider onGone fired %d times, want 1 (Cleanup must close the hub)", got)
	}
	want := "cleanup: dream timer still running; closing store under it"
	if len(logs.warned) != 1 || logs.warned[0] != want {
		t.Errorf("warnings = %v, want exactly [%q]", logs.warned, want)
	}
}

func TestCleanup_ClosesREPLSessions(t *testing.T) {
	// cleanup.go:48 — REPL.Close deletes JS sessions. Without it, a
	// session's globalThis state survives Cleanup and leaks into the
	// next process's first REPL call under the same session_id.
	replTool := repl.New()
	inst := &Instance{MainRefs: &engine.ToolRefs{REPL: replTool}}
	set, err := json.Marshal(map[string]string{"code": "globalThis.marker = 41", "session_id": "pin-cleanup"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replTool.Call(context.Background(), set, nil); err != nil {
		t.Fatalf("set: %v", err)
	}
	inst.Cleanup()
	// The reset action reports session existence: Close deleted the
	// session → "(new)"; a surviving session resets in place.
	probe, err := json.Marshal(map[string]any{"reset": true, "session_id": "pin-cleanup"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := replTool.Call(context.Background(), probe, nil)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if got := fmt.Sprintf("%v", res.Data); !strings.Contains(got, "reset (new)") {
		t.Errorf("session state survived Cleanup: %s", got)
	}
}

// Cleanup closes the service Manager first: its console listener is released,
// the drain refuses further work and the process is stopped.
func TestCleanup_ClosesServices(t *testing.T) {
	e := newServicesEnv(t, &reload.Env{Cfg: &config.Config{}}, "")
	e.reconcile(t)
	e.serviceFrames(t, 2)
	st, ok := e.mgr.State("apps", "oc")
	if !ok || st.State != "ready" || st.ProxyPort == 0 {
		t.Fatalf("State = %+v, %v; want ready with a proxy port", st, ok)
	}
	probe, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", st.ProxyPort), time.Second)
	if err != nil {
		t.Fatalf("console proxy must be listening before Cleanup: %v", err)
	}
	_ = probe.Close()

	(&Instance{Services: e.mgr}).Cleanup()

	if ln, err := net.Listen("tcp", fmt.Sprintf(":%d", st.ProxyPort)); err != nil {
		t.Fatalf("proxy port %d must be free after Cleanup: %v", st.ProxyPort, err)
	} else {
		_ = ln.Close()
	}
	// Close returns only once the process is reaped, so its listener is
	// already gone: a connect must be refused, not time out.
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", st.HostPort), time.Second); err == nil {
		_ = c.Close()
		t.Errorf("the service still listens on %d after Cleanup", st.HostPort)
	}
	if err := e.mgr.Reconcile(context.Background(), e.pieces(t)); !errors.Is(err, plugins.ErrReconcileInFlight) {
		t.Errorf("Reconcile after Cleanup = %v, want ErrReconcileInFlight", err)
	}
}

// CuaShutdown is nil in every other test Instance, so this is the only path
// that runs it. Its place is the contract: the REPL sessions and the engines
// — the cua global's callers — are closed first, so in-flight calls unwind
// before the engine is released under them.
func TestCleanup_CuaShutdownRunsAfterItsCallers(t *testing.T) {
	var order []string
	eng := engine.New(&engine.Params{})
	eng.SetOnClose(func(string) { order = append(order, "engine") })
	mgr := engine.NewEngineManager()
	mgr.Add(&engine.EngineViewState{Engine: eng, Model: "test", ID: "e0", Name: "e0"})
	replTool := repl.New()
	set, err := json.Marshal(map[string]string{"code": "globalThis.marker = 41", "session_id": "cua-order"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replTool.Call(context.Background(), set, nil); err != nil {
		t.Fatalf("set: %v", err)
	}

	var sessionOpenAtShutdown bool
	inst := &Instance{
		EngineMgr: mgr,
		MainRefs:  &engine.ToolRefs{REPL: replTool},
		CuaShutdown: func() {
			order = append(order, "cua")
			// A closed session reports "(new)" on reset; a surviving one
			// resets in place (the probe TestCleanup_ClosesREPLSessions uses).
			probe, err := json.Marshal(map[string]any{"reset": true, "session_id": "cua-order"})
			if err != nil {
				t.Errorf("probe args: %v", err)
				return
			}
			res, err := replTool.Call(context.Background(), probe, nil)
			if err != nil {
				t.Errorf("probe: %v", err)
				return
			}
			sessionOpenAtShutdown = !strings.Contains(fmt.Sprintf("%v", res.Data), "reset (new)")
		},
	}
	inst.Cleanup()

	if len(order) != 2 || order[0] != "engine" || order[1] != "cua" {
		t.Fatalf("close order = %v, want [engine cua]", order)
	}
	if sessionOpenAtShutdown {
		t.Error("the REPL session was still open when CuaShutdown ran")
	}
}
