package mcp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// A remote endpoint that accepts connections but never answers must not hold
// the boot: ConnectAll returns at once, the batch fails under the tool
// deadline in the background, and the server lands as FailedServer (the
// first-call reconnect path). This is the 2026-12-06 restart-failure shape —
// a wedged remote bridge hung every upgrade child until the parent's
// tableflip timeout.
func TestConnectAll_HungRemoteDoesNotBlockBoot(t *testing.T) {
	t.Setenv("MCP_TIMEOUT", "200") // the connect bound (the SDK ignores it for HTTP handshakes on its own)
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block // REAL-TIME: holds the initialize request open until cleanup
	}))
	// Cleanup is LIFO: unblock the handler BEFORE srv.Close, whose close
	// waits for in-flight requests to finish.
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(block) })

	mgr := NewClientManager(TransportFactory{}, true, "")
	r := NewRegistry(mgr, ChangeCallbacks{})
	defer r.Close()

	start := time.Now() // REAL-TIME: asserting wall-clock non-blocking against a real hung HTTP server
	results := r.ConnectAll(context.Background(), map[string]ScopedMcpServerConfig{
		"wedged": {Config: &HTTPConfig{URL: srv.URL}, Scope: ScopeUser},
	})
	elapsed := time.Since(start)
	if len(results) != 0 {
		t.Fatalf("remote-only ConnectAll returned %d results, want 0 (background)", len(results))
	}
	if elapsed > 150*time.Millisecond { // REAL-TIME: boot-unblocked bound
		t.Fatalf("ConnectAll blocked %v on a hung remote — boot must not wait for environment", elapsed)
	}
	r.waitRemoteForTest(t)
	conn, ok := r.GetConnection("wedged")
	if !ok {
		t.Fatal("wedged remote missing from connections after the background batch")
	}
	failed, ok := conn.(*FailedServer)
	if !ok {
		t.Fatalf("hung remote landed as %T, want *FailedServer (deadline bounded)", conn)
	}
	if !strings.Contains(failed.Error, "exceeded its deadline") {
		t.Errorf("FailedServer.Error = %q, want the connectBounded deadline error (proof the bound caused the failure)", failed.Error)
	}
}

// gatedProvider holds every transport behind a gate, so a connect stays in
// flight across the deadline or a config change; the paired server session's
// exit (serverDone) is the observable for "that session was closed".
type gatedProvider struct {
	*inMemoryProvider
	gate chan struct{}
}

func (p *gatedProvider) NewTransport(name string, cfg McpServerConfig, scope ConfigScope, trusted bool) (mcp.Transport, error) {
	tr, err := p.inMemoryProvider.NewTransport(name, cfg, scope, trusted)
	if err != nil {
		return nil, err
	}
	<-p.gate
	return tr, nil
}

func newGatedServer(t *testing.T, name string) (*gatedProvider, <-chan struct{}) {
	t.Helper()
	t1, t2 := mcp.NewInMemoryTransports()
	server := mcp.NewServer(&mcp.Implementation{Name: name, Version: "1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "tool-" + name, Description: "test"}, noopToolHandler)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		s, err := server.Connect(context.Background(), t1, nil)
		if err != nil {
			return
		}
		_ = s.Wait()
	}()
	p := newInMemoryProvider()
	p.mu.Lock()
	p.transports[name] = t2
	p.mu.Unlock()
	return &gatedProvider{inMemoryProvider: p, gate: make(chan struct{})}, serverDone
}

func awaitServerSessionExit(t *testing.T, serverDone <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-serverDone:
	case <-time.After(2 * time.Second): // REAL-TIME — the abandoned/stale session must be closed promptly
		t.Fatalf("%s was never closed (session leak)", what)
	}
}

// An attempt abandoned at the deadline that still SUCCEEDS afterwards must
// have its session closed: nobody is left to receive it (the single-flight
// entry was evicted), so an open session there is a leak.
func TestConnectBounded_AbandonedSuccessIsClosed(t *testing.T) {
	// The manager's own budget stays far above the outer bound, so only
	// connectBounded's abandon path can be what closes the late session —
	// the SDK's own timeout path would make this a false pass.
	t.Setenv("MCP_TIMEOUT", "5000")
	p, serverDone := newGatedServer(t, "late")
	mgr := NewClientManager(p, true, "")
	cfg := ScopedMcpServerConfig{Config: &SSEConfig{URL: "http://localhost/late"}, Scope: ScopeUser}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond) // REAL-TIME: bound under test
	defer cancel()
	_, err := connectBounded(ctx, mgr, "late", cfg)
	if err == nil || !strings.Contains(err.Error(), "exceeded its deadline") {
		t.Fatalf("err = %v, want the deadline error", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("errors.Is(err, DeadlineExceeded) = false; the deadline cause must stay in the wrap chain: %v", err)
	}
	mgr.mu.Lock()
	_, cached := mgr.cache[GetServerCacheKey("late", cfg)]
	mgr.mu.Unlock()
	if cached {
		t.Fatal("abandoned attempt still parked in the single-flight cache")
	}

	close(p.gate) // the abandoned attempt now completes its transport + handshake
	awaitServerSessionExit(t, serverDone, "the abandoned attempt's late ConnectedServer")
}

// A detached batch can finish long after a manual reload removed the server:
// the stale result must not be adopted and its session is closed.
func TestConnectAll_LateResultNotAdoptedAfterConfigRemoved(t *testing.T) {
	p, serverDone := newGatedServer(t, "gone")
	mgr := NewClientManager(p, true, "")
	r := NewRegistry(mgr, ChangeCallbacks{})
	defer r.Close()

	results := r.ConnectAll(context.Background(), map[string]ScopedMcpServerConfig{
		"gone": {Config: &SSEConfig{URL: "http://localhost/gone"}, Scope: ScopeUser},
	})
	if len(results) != 0 {
		t.Fatalf("remote-only ConnectAll returned %d results, want 0 (background)", len(results))
	}
	// The reload removes the server while its connect is still in flight.
	r.SetConfigsForTest(map[string]ScopedMcpServerConfig{})

	close(p.gate)
	r.waitRemoteForTest(t)
	if conn, ok := r.GetConnection("gone"); ok {
		t.Fatalf("removed server resurrected by the late batch result: %T", conn)
	}
	awaitServerSessionExit(t, serverDone, "the removed server's late ConnectedServer")
}

// The changed-server case of the stale guard: a reload publishes the new
// config before it touches connections, so a result launched for the old
// config is rejected the moment the publish lands — inside the reload's own
// Disconnect→connectSingle window included.
func TestAdoptIfCurrent_RejectsStaleConfig(t *testing.T) {
	r := NewRegistry(NewClientManager(newInMemoryProvider(), true, ""), ChangeCallbacks{})
	defer r.Close()
	oldCfg := ScopedMcpServerConfig{Config: &SSEConfig{URL: "http://localhost/v1"}, Scope: ScopeUser}
	newCfg := ScopedMcpServerConfig{Config: &SSEConfig{URL: "http://localhost/v2"}, Scope: ScopeUser}
	r.SetConfigsForTest(map[string]ScopedMcpServerConfig{"chg": newCfg})

	if r.adoptIfCurrent("chg", oldCfg, &ConnectedServer{Name: "chg"}) {
		t.Fatal("result launched for the replaced config was adopted")
	}
	if _, ok := r.GetConnection("chg"); ok {
		t.Fatal("stale result registered a connection")
	}
	if !r.adoptIfCurrent("chg", newCfg, &ConnectedServer{Name: "chg"}) {
		t.Fatal("result for the current config must be adopted")
	}
	if conn, ok := r.GetConnection("chg"); !ok || conn.ConnType() != "connected" {
		t.Fatalf("current result not registered: ok=%v", ok)
	}
	// A closed registry rejects even a matching result (and closes it).
	_ = r.Close()
	if r.adoptIfCurrent("chg", newCfg, &ConnectedServer{Name: "chg"}) {
		t.Fatal("closed registry adopted a result")
	}
}
