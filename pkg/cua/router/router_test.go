package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/cua/engine"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/goleak"
)

// router_test.go runs the client-layer behaviour table over two fakes: a
// real HTTP fake (the SDK server behind NewStreamableHTTPHandler mounted at
// /cua, the daemon's own route shape) for the protocol rows, and the
// in-memory local dispatch driven through Options.LocalEngine. All waits
// are bounded real time — no synctest over sockets (rule: tests must not
// hang).

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m,
		// The SDK's streamable SERVER side leaves its Read goroutine parked
		// after a force-closed HTTP connection (no shutdown API) — same
		// ignore list as pkg/mcp/goleak_test.go.
		goleak.IgnoreTopFunction("github.com/modelcontextprotocol/go-sdk/mcp.(*streamableServerConn).Read"),
		goleak.IgnoreTopFunction("net/http.setRequestCancel.func4"),
	)
}

// fakeEngine is a canned SDK engine with behaviour toggles.
type fakeEngine struct {
	mu         sync.Mutex
	calls      []string
	args       []map[string]any
	initials   int
	clientInfo map[string]any // the initialize's clientInfo (name/version)
	handler    *mcp.StreamableHTTPHandler
	deletes    atomic.Int32
	gets       atomic.Int32 // standalone-SSE GETs (the disabled stream must never open)
	down       atomic.Bool  // initialize POSTs answer 503 (an engine restarting)
}

func newFakeEngine(t *testing.T) *fakeEngine {
	t.Helper()
	f := &fakeEngine{}
	f.rebuild(t)
	return f
}

// rebuild swaps in a fresh StreamableHTTPHandler: the old session ids 404
// (the engine-restart rows).
func (f *fakeEngine) rebuild(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	f.calls, f.args = nil, nil
	f.mu.Unlock()
	srv := mcp.NewServer(&mcp.Implementation{Name: "fake-cua", Version: "9.9.9"}, nil)
	for _, name := range []string{
		"list_apps", "list_windows", "get_window_state", "get_desktop_state",
		"stop_app", "bring_to_front", "zoom", "click", "type_text", "press_key",
		"hotkey", "set_value", "scroll", "start_app",
	} {
		fake := f
		tool := name
		srv.AddTool(&mcp.Tool{Name: tool, InputSchema: json.RawMessage(`{"type":"object"}`)},
			func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				fake.mu.Lock()
				fake.calls = append(fake.calls, tool)
				args := map[string]any{}
				if len(req.Params.Arguments) != 0 {
					_ = json.Unmarshal(req.Params.Arguments, &args)
				}
				fake.args = append(fake.args, args)
				fake.mu.Unlock()
				res := &mcp.CallToolResult{}
				switch tool {
				case "get_window_state":
					res.Content = []mcp.Content{&mcp.TextContent{Text: "tree"}}
					res.StructuredContent = map[string]any{"snapshot_id": "s00000001", "ui_tree_revision": uint64(3)}
				case "list_windows":
					res.StructuredContent = map[string]any{"windows": []map[string]any{
						{"window_id": uint64(9), "pid": 7, "app_name": "App.exe", "title": "T",
							"bounds": map[string]any{"x": 1, "y": 2, "width": 3, "height": 4},
							"layer":  0, "z_index": 0, "is_on_screen": true, "minimized": false},
					}}
				default:
					res.Content = []mcp.Content{&mcp.TextContent{Text: "✅ " + tool}}
				}
				return res, nil
			})
	}
	f.handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{SessionTimeout: engine.SessionIdleTimeout})
}

func (f *fakeEngine) saw(tool string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == tool {
			n++
		}
	}
	return n
}

func (f *fakeEngine) sawInitialize() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.initials
}

// clientNameVersion returns the initialize's clientInfo (name, version) —
// the router's own MCP client identity.
func (f *fakeEngine) clientNameVersion(t *testing.T) (string, string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	name, _ := f.clientInfo["name"].(string)
	version, _ := f.clientInfo["version"].(string)
	return name, version
}

// httpFake mounts the fake engine at /cua (POST/DELETE + bare-path 405,
// the daemon's own route shape) so dialHTTP's endpoint resolution is
// exercised for real.
// The dispatch reads f.handler dynamically so rebuild() really swaps the
// session store, and initialize POSTs are counted.
func httpFake(t *testing.T, f *fakeEngine) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	enginePost := func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if bytes.Contains(body, []byte(`"method":"initialize"`)) {
			f.mu.Lock()
			f.initials++
			var decoded struct {
				Params struct {
					ClientInfo map[string]any `json:"clientInfo"`
				} `json:"params"`
			}
			_ = json.Unmarshal(body, &decoded)
			f.clientInfo = decoded.Params.ClientInfo
			f.mu.Unlock()
			if f.down.Load() {
				http.Error(w, "engine restarting", http.StatusServiceUnavailable)
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		f.handler.ServeHTTP(w, r)
	}
	mux.HandleFunc("POST /cua", enginePost)
	mux.HandleFunc("DELETE /cua", func(w http.ResponseWriter, r *http.Request) {
		f.deletes.Add(1)
		f.handler.ServeHTTP(w, r)
	})
	mux.HandleFunc("/cua", func(w http.ResponseWriter, r *http.Request) {
		f.gets.Add(1)
		w.Header().Set("Allow", "POST, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"error":"method not allowed"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

// resultTextOf digs the first text block out of a call result.
func resultTextOf(res *mcp.CallToolResult) string {
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			return tc.Text
		}
	}
	return ""
}

// callOK is r.call with the isError result turned into an error, so the
// success rows read as plain err checks.
func callOK(t *testing.T, r *Router, ctx context.Context, d Desktop, tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := r.call(ctx, d, tool, args)
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	if res.IsError {
		t.Fatalf("%s isError: %s", tool, resultTextOf(res))
	}
	return res
}

// Zero Options never yields a nil func; the per-call budget map ships its
// three entries (New must not mutate it). The production magnitudes of the
// package-var timers are pinned literally (compared, never waited out — the
// tests shrink the vars where they need short spans).
func TestDefaults(t *testing.T) {
	r := New(Options{})
	if r.opts.ConnectTimeout != defaultConnectTimeout {
		t.Fatalf("ConnectTimeout = %v", r.opts.ConnectTimeout)
	}
	if defaultConnectTimeout != 10*time.Second {
		t.Fatalf("defaultConnectTimeout = %v, want the production 10s", defaultConnectTimeout)
	}
	if staleAfter != 25*time.Minute {
		t.Fatalf("staleAfter = %v, want the production 25m", staleAfter)
	}
	if closeGrace != 2*time.Second {
		t.Fatalf("closeGrace = %v, want the production 2s", closeGrace)
	}
	for _, tool := range []string{"start_app", "get_window_state", "list_windows"} {
		if _, ok := perCallBudgets[tool]; !ok {
			t.Fatalf("perCallBudgets missing %q: %v", tool, perCallBudgets)
		}
	}
	if staleAfter >= engine.SessionIdleTimeout {
		t.Fatalf("staleAfter %v must stay under the engine's idle timeout %v", staleAfter, engine.SessionIdleTimeout)
	}
	// The zero-Options local factory errors rather than nil-panicking.
	if _, _, err := r.opts.LocalEngine(); err == nil || err.Error() != "no local engine in this process" {
		t.Fatalf("LocalEngine default = %v", err)
	}
}

// The per-call budget map: the observation pair at 30s (a deep walk plus the
// engine's expect wait must fit ONE call), start_app at 12s over its 10s
// resolve budget, everything else at the default.
func TestCallBudget_Map(t *testing.T) {
	if d := callBudget("start_app"); d != 12*time.Second {
		t.Fatalf("start_app = %v, want 12s", d)
	}
	if d := callBudget("get_window_state"); d != 30*time.Second {
		t.Fatalf("get_window_state = %v, want 30s", d)
	}
	if d := callBudget("list_windows"); d != 30*time.Second {
		t.Fatalf("list_windows = %v, want 30s", d)
	}
	if d := callBudget("click"); d != 10*time.Second {
		t.Fatalf("click = %v, want the 10s default", d)
	}
	if d := callBudget("no_such_tool"); d != 10*time.Second {
		t.Fatalf("unknown tool = %v, want the 10s default", d)
	}
}

// Routing forwards to the right fake once, args pass through
// verbatim (structured content and isError untouched). The router-only keys
// ("desktop" included) are stripped before the engine sees anything.
func TestRoutingAndPassthrough(t *testing.T) {
	f := newFakeEngine(t)
	srv := httpFake(t, f)
	r := New(Options{})
	t.Cleanup(r.Close)

	d := Desktop{Name: "a", Host: srv.Listener.Addr().String()}
	res := callOK(t, r, context.Background(), d, "list_windows",
		map[string]any{"session": "s", "_session_id": "x", "desktop": "a", "pid": 7, "on_screen_only": false})
	if f.saw("list_windows") != 1 {
		t.Fatalf("fake saw %d list_windows calls", f.saw("list_windows"))
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(string(raw), `"window_id":9`) || !contains(string(raw), `"app_name":"App.exe"`) {
		t.Fatalf("structured = %s", raw)
	}
	f.mu.Lock()
	fwd := f.args[0]
	f.mu.Unlock()
	for _, k := range []string{"session", "_session_id", "desktop"} {
		if _, has := fwd[k]; has {
			t.Fatalf("%s leaked to the engine: %v", k, fwd)
		}
	}
	if fwd["pid"] != float64(7) {
		t.Fatalf("pid = %v", fwd["pid"])
	}
}

// The in-process sentinel dispatches over the in-memory transports with
// zero HTTP traffic; a factory error becomes the coded DESKTOP_UNREACHABLE.
func TestLocalDispatch(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "gbot-cua", Version: "0.1.0"}, nil)
	srv.AddTool(&mcp.Tool{Name: "list_apps", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			res := &mcp.CallToolResult{}
			res.Content = []mcp.Content{&mcp.TextContent{Text: "✅ apps"}}
			res.StructuredContent = map[string]any{"apps": []map[string]any{}}
			return res, nil
		})
	var closes atomic.Int32
	r := New(Options{LocalEngine: func() (*mcp.Server, func() error, error) {
		return srv, func() error { closes.Add(1); return nil }, nil
	}})
	t.Cleanup(r.Close)

	// The production dial path (Options.Dial default → dialInProcess).
	sctx := context.Background()
	res := callOK(t, r, sctx, Desktop{Name: "local", Host: LocalHost}, "list_apps", nil)
	if got := resultTextOf(res); got != "✅ apps" {
		t.Fatalf("local result = %q", got)
	}

	// A nil LocalEngine (zero Options) with an in-process desktop → the same
	// coded error, no panic.
	r2 := New(Options{})
	t.Cleanup(r2.Close)
	_, err := r2.call(sctx, Desktop{Name: "local", Host: LocalHost}, "list_apps", nil)
	if err == nil || !contains(err.Error(), ErrDesktopUnreachable) ||
		!contains(err.Error(), "no local engine in this process") {
		t.Fatalf("nil local engine: err=%v", err)
	}

	// Close releases the local session: the fake's server Run returns once
	// the pipe closes (its session list drains — observed by polling, never
	// a fixed sleep). The factory's close func must NOT run: it is the
	// daemon's engine shutdown (Instance.CuaShutdown), and the shared
	// engine outlives every client connection.
	r.Close()
	waitFor(t, func() bool { return len(slices.Collect(srv.Sessions())) == 0 }, "the local session closed")
	if n := closes.Load(); n != 0 {
		t.Fatalf("the engine factory's close func ran %d time(s) on connection drop", n)
	}
}

// waitFor polls cond every 5ms until it holds, failing the test after 10s.
func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second) // REAL-TIME: bounded poll for goroutine steps
	for !cond() {
		if time.Now().After(deadline) { // REAL-TIME: the deadline itself is wall time
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME: yield between polls
	}
}

// fakeElement is the one retained element the engine-state test's tree
// carries: Invoke succeeds (the click ladder's first rung) and Release
// counts — the store's ReleaseAll is the observable the test pins.
type fakeElement struct{ released atomic.Int32 }

func (e *fakeElement) Center() (int32, int32)                   { return 5, 6 }
func (e *fakeElement) Rect() (int32, int32, int32, int32, bool) { return 0, 0, 0, 0, false }
func (e *fakeElement) IsEnabled() (bool, error)                 { return true, nil }
func (e *fakeElement) HasKeyboardFocus() (bool, error)          { return false, nil }
func (e *fakeElement) IsOffscreen() (bool, error)               { return false, nil }
func (e *fakeElement) SetFocus() error                          { return nil }
func (e *fakeElement) Invoke() error                            { return nil }
func (e *fakeElement) Toggle() error                            { return errors.New("unsupported") }
func (e *fakeElement) Select() error                            { return errors.New("unsupported") }
func (e *fakeElement) Expand() error                            { return errors.New("unsupported") }
func (e *fakeElement) IsComboBox() bool                         { return false }
func (e *fakeElement) SetValueRoute(string) (string, error)     { return "", errors.New("unsupported") }
func (e *fakeElement) ScrollIntoView() (int32, int32, bool)     { return 0, 0, false }
func (e *fakeElement) Scroll(string, int) error                 { return errors.New("unsupported") }
func (e *fakeElement) HasPattern(engine.Pattern) bool           { return false }
func (e *fakeElement) Release()                                 { e.released.Add(1) }

var _ engine.Element = (*fakeElement)(nil)

// engineBackend scripts exactly what get_window_state + click touch; every
// other call keeps the stub's unsupported_platform refusal.
type engineBackend struct {
	engine.Backend
	win  engine.Window
	tree *engine.Tree
}

func (b *engineBackend) WindowInfoByHandle(hwnd uint64) (engine.Window, bool) {
	if hwnd == b.win.Hwnd {
		return b.win, true
	}
	return engine.Window{}, false
}

func (b *engineBackend) WindowOwnerPID(hwnd uint64) (uint32, bool) {
	if hwnd == b.win.Hwnd {
		return b.win.PID, true
	}
	return 0, false
}

func (b *engineBackend) ListProcesses() ([]engine.Process, error) {
	return []engine.Process{{PID: b.win.PID, Name: "App.exe"}}, nil
}

func (b *engineBackend) WalkTree(uint64, string, int, int, time.Duration) (*engine.Tree, error) {
	return b.tree, nil
}

// The engine behind the factory is one shared server whose close func
// releases every snapshot in the store (a released store answers
// stale_element_token). The 25-minute stale refresh and the host's Close
// all drop client connections — none of them may end the engine: the token
// minted before the refresh resolves on the re-dialed session, and only the
// daemon's shutdown func (Instance.CuaShutdown) releases the element.
func TestLocalDispatch_DropKeepsEngineState(t *testing.T) {
	el := &fakeElement{}
	srv, closeFn, err := engine.New(engine.Options{Backend: &engineBackend{
		Backend: engine.NewStubBackend(),
		win:     engine.Window{Hwnd: 9, PID: 7, Title: "T", W: 100, H: 50, OnScreen: true},
		tree: &engine.Tree{Markdown: "- [0] Button B", Complete: true, Nodes: []engine.Node{
			{Index: 0, ControlType: "Button", Name: "B", Element: el, CenterX: 5, CenterY: 6},
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeFn() })
	var closes atomic.Int32
	local := func() (*mcp.Server, func() error, error) {
		return srv, func() error { closes.Add(1); return nil }, nil
	}
	r := New(Options{LocalEngine: local})
	t.Cleanup(r.Close)
	prev := staleAfter
	staleAfter = 60 * time.Millisecond
	t.Cleanup(func() { staleAfter = prev })

	d := Desktop{Name: "local", Host: LocalHost}
	sctx := context.Background()
	res, err := r.call(sctx, d, "get_window_state", map[string]any{
		"pid": 7, "window_id": 9, "include_screenshot": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	structured, _ := res.StructuredContent.(map[string]any)
	snapID, _ := structured["snapshot_id"].(string)
	if snapID == "" {
		t.Fatalf("get_window_state minted no snapshot: %v", res.StructuredContent)
	}
	time.Sleep(90 * time.Millisecond) // REAL-TIME: idle past the shrunk staleness threshold

	// The stale refresh dropped the first session and dialed a second one.
	res, err = r.call(sctx, d, "click", map[string]any{
		"pid": 7, "window_id": 9, "element_token": snapID + ":0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := resultTextOf(res); got != "✅ Performed UIA Invoke on [0] (screen (5,6))." {
		t.Fatalf("click after the refresh = %q, want the token to resolve on the re-dialed session", got)
	}
	if closes.Load() != 0 || el.released.Load() != 0 {
		t.Fatalf("stale refresh touched the engine: closes=%d released=%d", closes.Load(), el.released.Load())
	}

	// The host's Close (the daemon's teardown) drops its session and still
	// is not the engine's shutdown.
	r.Close()
	waitFor(t, func() bool { return len(slices.Collect(srv.Sessions())) == 0 }, "the client session closed")
	if closes.Load() != 0 || el.released.Load() != 0 {
		t.Fatalf("host Close touched the engine: closes=%d released=%d", closes.Load(), el.released.Load())
	}
	// Only the shutdown func releases.
	_ = closeFn()
	if el.released.Load() != 1 {
		t.Fatalf("shutdown released %d element(s), want 1", el.released.Load())
	}
}

// After an engine restart (the session id 404s) EVERY read-only tool is
// replayed once on the fresh session and succeeds, with its arguments intact
// — a dropped argument map would silently change what the engine acts on.
// Each tool gets its own restart: the session-missing error fires only on
// the first call after a restart, so a shared restart would exercise the
// replay path for one tool and the plain path for the rest.
func TestEngineRestart_ReadOnlyReplay(t *testing.T) {
	f := newFakeEngine(t)
	srv := httpFake(t, f)
	r := New(Options{})
	t.Cleanup(r.Close)
	sctx := context.Background()
	d := Desktop{Name: "a", Host: srv.Listener.Addr().String()}

	for i, tool := range []string{"list_windows", "get_window_state", "get_desktop_state", "zoom", "list_apps"} {
		// Establish a session with the tool itself, so the restart's
		// session-missing error names THIS tool and the replay decision
		// consults its own entry.
		if _, err := r.call(sctx, d, tool, nil); err != nil {
			t.Fatal(err)
		}
		// Restart: the old session id no longer exists; the new session has
		// seen no tool calls.
		f.rebuild(t)
		args := map[string]any{"probe": fmt.Sprintf("r%d", i)}
		res, err := r.call(sctx, d, tool, args)
		if err != nil {
			t.Fatalf("%s replay: %v", tool, err)
		}
		if res.IsError {
			t.Fatalf("%s replay isError: %s", tool, resultTextOf(res))
		}
		if got := f.saw(tool); got != 1 {
			t.Fatalf("the new session saw %d %s calls, want exactly 1", got, tool)
		}
		f.mu.Lock()
		replayed := f.args[len(f.args)-1]
		f.mu.Unlock()
		if replayed["probe"] != fmt.Sprintf("r%d", i) {
			t.Fatalf("%s replay lost its args: %#v", tool, replayed)
		}
	}
}

// A mutating tool after an engine restart is ACTION_UNCERTAIN and the
// restarted fake saw the call zero times; the next call needs no new
// initialize beyond the fresh dial.
func TestEngineRestart_MutatingUncertain(t *testing.T) {
	f := newFakeEngine(t)
	srv := httpFake(t, f)
	r := New(Options{})
	t.Cleanup(r.Close)
	sctx := context.Background()
	d := Desktop{Name: "a", Host: srv.Listener.Addr().String()}

	if _, err := r.call(sctx, d, "list_windows", nil); err != nil {
		t.Fatal(err)
	}
	f.rebuild(t)
	_, err := r.call(sctx, d, "click", nil)
	if err == nil || !contains(err.Error(), ErrActionUncertain) || !contains(err.Error(), "a/click") ||
		!contains(err.Error(), "Re-read state (get_window_state or list_windows) before deciding whether to retry.") {
		t.Fatalf("mutating after restart = %v", err)
	}
	const want = 0 // a mutating call must never reach the restarted session
	if got := f.saw("click"); got != want {
		t.Fatalf("restarted fake saw %d click calls, want %d", got, want)
	}
	// The session was re-dialed: a following call succeeds on it.
	if _, err := r.call(sctx, d, "list_apps", nil); err != nil {
		t.Fatalf("post-restart call: %v", err)
	}
}

// The replay's own re-dial can fail: an engine that dropped the session and
// is not yet answering initializes turns the read-only call into the coded
// dial error, with nothing replayed.
func TestEngineRestart_RedialRefused(t *testing.T) {
	f := newFakeEngine(t)
	srv := httpFake(t, f)
	r := New(Options{})
	t.Cleanup(r.Close)
	sctx := context.Background()
	d := Desktop{Name: "a", Host: srv.Listener.Addr().String()}
	if _, err := r.call(sctx, d, "list_windows", nil); err != nil {
		t.Fatal(err)
	}
	f.rebuild(t)
	f.down.Store(true)
	_, err := r.call(sctx, d, "list_windows", nil)
	const want = `DESKTOP_UNREACHABLE: a: calling "initialize": rejected by transport: sending "initialize": Service Unavailable — ` +
		"the desktop's gbot must answer initialize + tools/list on /cua"
	if err == nil || err.Error() != want {
		t.Fatalf("refused redial = %v", err)
	}
	const wantedCalls = 0 // nothing reaches an engine that is restarting
	if got := f.saw("list_windows"); got != wantedCalls {
		t.Fatalf("the restarting fake saw %d list_windows calls, want %d", got, wantedCalls)
	}
}

// Close sends every session's DELETE exactly once, is idempotent, and a
// call on a closed router is a coded error.
func TestClose_Idempotent(t *testing.T) {
	f := newFakeEngine(t)
	srv := httpFake(t, f)
	d := Desktop{Name: "a", Host: srv.Listener.Addr().String()}
	r := New(Options{})
	if _, err := r.call(context.Background(), d, "list_windows", nil); err != nil {
		t.Fatal(err)
	}
	r.Close()
	r.Close()
	if got := f.deletes.Load(); got != 1 {
		t.Fatalf("the fake saw %d DELETEs, want 1", got)
	}
	// The dropped connections are unlinked, not left in the cache.
	r.mu.Lock()
	n := len(r.conns)
	r.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d connection(s) left in the cache after Close", n)
	}
	_, err := r.call(context.Background(), d, "list_windows", nil)
	if err == nil || err.Error() != "DESKTOP_UNREACHABLE: a: router closed" {
		t.Fatalf("call on a closed router = %v", err)
	}
	if got := f.sawInitialize(); got != 1 {
		t.Fatalf("the closed router dialed: %d initializes", got)
	}
}

// A refused dial is coded; a mid-call drop is the same shape and the next
// call reconnects; a failure on one desktop never touches another's
// connection.
func TestUnreachableAndRecovery(t *testing.T) {
	sctx := context.Background()
	const refusedMsg = "DESKTOP_UNREACHABLE: dead: calling \"initialize\": sending \"initialize\": rejected by transport: " +
		"Post \"http://127.0.0.1:1/cua\": dial tcp 127.0.0.1:1: connect: connection refused — " +
		"the desktop's gbot must answer initialize + tools/list on /cua"

	// An unreachable host.
	f := newFakeEngine(t)
	srv := httpFake(t, f)
	live := srv.Listener.Addr().String()
	bad := New(Options{})
	t.Cleanup(bad.Close)
	_, err := bad.call(sctx, Desktop{Name: "dead", Host: "127.0.0.1:1"}, "list_windows", nil)
	if err == nil || err.Error() != refusedMsg {
		t.Fatalf("refused = %v", err)
	}
	if _, err := bad.call(sctx, Desktop{Name: "live", Host: live}, "list_windows", nil); err != nil {
		t.Fatal(err)
	}

	// Mid-call drop: the server closes the raw TCP connection during a
	// tools/call; the client reports DESKTOP_UNREACHABLE mid-call, and the
	// next call reconnects (the hijack is one-shot).
	hijack := newFakeEngine(t)
	hijackHandler := hijack.handler
	var dropCall atomic.Bool
	dropCall.Store(true)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /cua", func(w http.ResponseWriter, req *http.Request) {
		// Initialize goes through the real handler; the first tools/call gets
		// its connection torn down mid-response.
		body, _ := io.ReadAll(io.LimitReader(req.Body, 1<<20))
		req.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte(`"method":"tools/call"`)) && dropCall.CompareAndSwap(true, false) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				hijackHandler.ServeHTTP(w, req)
				return
			}
			conn, _, _ := hj.Hijack()
			_ = conn.Close()
			return
		}
		hijackHandler.ServeHTTP(w, req)
	})
	srv2 := httptest.NewServer(mux)
	t.Cleanup(srv2.Close)
	flaky := Desktop{Name: "flaky", Host: srv2.Listener.Addr().String()}
	// The dial keeps its transport behind a counting closer: the mid-call
	// failure must POISON the connection (drop = closer reached once); a
	// kept connection would ride the same transport after the failure.
	var dialClosers []*countingCloser
	var dialMu sync.Mutex
	r2 := New(Options{Dial: func(ctx context.Context, d Desktop) (*mcp.ClientSession, transportCloser, string, error) {
		s, c, v, err := dialHTTP(ctx, d, defaultConnectTimeout)
		if err != nil {
			return s, c, v, err
		}
		cc := &countingCloser{RoundTripper: c}
		dialMu.Lock()
		dialClosers = append(dialClosers, cc)
		dialMu.Unlock()
		return s, cc, v, nil
	}})
	t.Cleanup(r2.Close)
	_, err = r2.call(sctx, flaky, "list_windows", nil)
	if err == nil || !strings.HasPrefix(err.Error(), ErrDesktopUnreachable+": flaky: connection failed mid-call (") ||
		!strings.HasSuffix(err.Error(), ") — re-read state and retry the whole subtask; never replay a partial action") {
		t.Fatalf("mid-call drop = %v", err)
	}
	res2, err := r2.call(sctx, flaky, "list_windows", nil)
	if err != nil || res2.IsError {
		t.Fatalf("call after the drop: err=%v isError=%v", err, res2.IsError)
	}
	dialMu.Lock()
	closerCount := len(dialClosers)
	var poisonClosed int
	if closerCount > 0 {
		poisonClosed = dialClosers[0].count
	}
	dialMu.Unlock()
	if closerCount != 2 {
		t.Fatalf("dials = %d, want the poisoned one plus the recovery re-dial", closerCount)
	}
	if poisonClosed != 1 {
		t.Fatalf("the poisoned connection's closer was reached %d time(s), want 1: a mid-call failure must drop the connection", poisonClosed)
	}
}

// countingCloser counts CloseIdleConnections calls (the closer seam's
// probe: how many times the router reached a dial's closer).
type countingCloser struct {
	http.RoundTripper
	count int
}

func (c *countingCloser) CloseIdleConnections() { c.count++ }

// memFake is an in-memory engine for the rows that must not touch sockets
// (single-flight, connect deadline, request deadline, dial panic): one SDK
// server over mcp.NewInMemoryTransports, a fresh Run per dial.
// list_windows blocks on `block` while one is set (the deadline row).
type memFake struct {
	srv      *mcp.Server
	mu       sync.Mutex
	calls    []string
	block    chan struct{}
	closers  []*countingCloser
	runsDone atomic.Int32
}

func newMemFake(t *testing.T) *memFake {
	t.Helper()
	f := &memFake{}
	f.srv = mcp.NewServer(&mcp.Implementation{Name: "fake-cua", Version: "9.9.9"}, nil)
	f.srv.AddTool(&mcp.Tool{Name: "list_windows", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			f.mu.Lock()
			f.calls = append(f.calls, "list_windows")
			block := f.block
			f.mu.Unlock()
			if block != nil {
				<-block
			}
			res := &mcp.CallToolResult{}
			res.Content = []mcp.Content{&mcp.TextContent{Text: "✅ list_windows"}}
			return res, nil
		})
	return f
}

func (f *memFake) saw(tool string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == tool {
			n++
		}
	}
	return n
}

func (f *memFake) setBlock() chan struct{} {
	ch := make(chan struct{})
	f.mu.Lock()
	f.block = ch
	f.mu.Unlock()
	return ch
}

// dial is the Options.Dial seam's body: a fresh pipe pair, the server Run
// (counted when it returns — the pipe-close observation), the client
// session with a countingCloser.
func (f *memFake) dial(ctx context.Context) (*mcp.ClientSession, *countingCloser, string, error) {
	c1, c2 := mcp.NewInMemoryTransports()
	runCtx, cancel := context.WithCancel(context.Background())
	go func() {
		defer cancel()
		_ = f.srv.Run(runCtx, c2)
		f.runsDone.Add(1)
	}()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx, c1, nil)
	if err != nil {
		cancel()
		return nil, nil, "", err
	}
	cc := &countingCloser{}
	f.mu.Lock()
	f.closers = append(f.closers, cc)
	f.mu.Unlock()
	return session, cc, "9.9.9", nil
}

// closerCount is how many times the n-th dial's closer was reached.
func (f *memFake) closerCount(n int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closers[n].count
}

// Two concurrent first calls on one desktop share a single dial — the dial
// runs under r.mu, so the follower finds the connection the leader stored —
// and both reach the engine.
func TestSingleFlight(t *testing.T) {
	f := newMemFake(t)
	var dials atomic.Int32
	entered, release := make(chan struct{}, 4), make(chan struct{})
	r := New(Options{
		Dial: func(ctx context.Context, _ Desktop) (*mcp.ClientSession, transportCloser, string, error) {
			dials.Add(1)
			entered <- struct{}{}
			<-release
			s, c, v, err := f.dial(ctx)
			return s, c, v, err
		}})
	t.Cleanup(r.Close)
	d := Desktop{Name: "a", Host: "h:1"}
	const callers = 2
	var started sync.WaitGroup
	started.Add(callers)
	errs := make(chan error, callers)
	for range callers {
		go func() {
			started.Done()
			res, err := r.call(context.Background(), d, "list_windows", nil)
			if err == nil && res.IsError {
				err = fmt.Errorf("isError: %s", resultTextOf(res))
			}
			errs <- err
		}()
	}
	started.Wait()
	<-entered
	close(release)
	for range callers {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("%d concurrent first calls dialed %d times, want 1", callers, got)
	}
	if got := f.saw("list_windows"); got != callers {
		t.Fatalf("the fake saw %d list_windows calls, want %d", got, callers)
	}
}

// A dial that outruns ConnectTimeout is DESKTOP_UNREACHABLE and the Dial's
// ctx carried the bound (a caller that forgot it would hang this row); the
// next call dials again.
func TestConnectDeadline(t *testing.T) {
	f := newMemFake(t)
	var dials atomic.Int32
	var dialBound time.Duration
	r := New(Options{
		ConnectTimeout: 150 * time.Millisecond,
		Dial: func(ctx context.Context, _ Desktop) (*mcp.ClientSession, transportCloser, string, error) {
			if dials.Add(1) > 1 {
				s, c, v, err := f.dial(ctx)
				return s, c, v, err
			}
			dl, ok := ctx.Deadline()
			if !ok {
				t.Error("the dial ctx carried no deadline")
			} else {
				dialBound = time.Until(dl)
			}
			<-ctx.Done()
			return nil, nil, "", ctx.Err()
		},
	})
	t.Cleanup(r.Close)
	d := Desktop{Name: "a", Host: "h:1"}
	start := time.Now() // REAL-TIME: the dial's wait is wall time (the row pins the ConnectTimeout itself)
	_, err := r.call(context.Background(), d, "list_windows", nil)
	elapsed := time.Since(start)
	if err == nil || !strings.HasPrefix(err.Error(), ErrDesktopUnreachable+": a: context deadline exceeded — ") {
		t.Fatalf("connect deadline = %v", err)
	}
	if elapsed < 150*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("the dial waited %v, want the 150ms ConnectTimeout", elapsed)
	}
	if dialBound <= 0 || dialBound > 150*time.Millisecond {
		t.Fatalf("the dial ctx deadline was %v away, want within the 150ms ConnectTimeout", dialBound)
	}
	res, err := r.call(context.Background(), d, "list_windows", nil)
	if err != nil || res.IsError {
		t.Fatalf("next call: err=%v isError=%v", err, res.IsError)
	}
	if dials.Load() != 2 {
		t.Fatalf("dials = %d, want a second dial after the deadline", dials.Load())
	}
}

// A call that outruns its per-call budget is DRIVER_TIMEOUT and drops the
// session — the fake's server Run returned on the pipe close and the closer
// was reached once — and the next call succeeds on the re-dialed session.
func TestRequestTimeout(t *testing.T) {
	prev, had := perCallBudgets["list_windows"]
	perCallBudgets["list_windows"] = 150 * time.Millisecond
	t.Cleanup(func() {
		if had {
			perCallBudgets["list_windows"] = prev
		} else {
			delete(perCallBudgets, "list_windows")
		}
	})
	f := newMemFake(t)
	r := New(Options{
		Dial: func(ctx context.Context, _ Desktop) (*mcp.ClientSession, transportCloser, string, error) {
			s, c, v, err := f.dial(ctx)
			return s, c, v, err
		}})
	t.Cleanup(r.Close)
	d := Desktop{Name: "a", Host: "h:1"}
	block := f.setBlock()
	_, err := r.call(context.Background(), d, "list_windows", nil)
	if err == nil || err.Error() != ErrDriverTimeout+": a/list_windows did not finish in 150ms — the engine may be wedged; "+
		"retry once, then restart the gbot daemon on that machine" {
		t.Fatalf("request deadline = %v", err)
	}
	close(block)
	f.mu.Lock()
	f.block = nil
	f.mu.Unlock()
	waitFor(t, func() bool { return f.runsDone.Load() == 1 }, "the fake's Run returned on the session drop")
	if got := f.closerCount(0); got != 1 {
		t.Fatalf("countingCloser count = %d, want 1 after the drop", got)
	}
	res, err := r.call(context.Background(), d, "list_windows", nil)
	if err != nil || res.IsError {
		t.Fatalf("next call: err=%v isError=%v", err, res.IsError)
	}
	if got := f.saw("list_windows"); got != 2 {
		t.Fatalf("the fake saw %d list_windows calls, want 2", got)
	}
}

// A call abandoned by its CALLER (an interrupt, or the caller's own
// deadline) is not an engine failure: it answers ACTION_UNCERTAIN naming the
// caller's context, the session stays up (no drop) and the next call rides
// the same session.
func TestCallerContextEndedKeepsConnection(t *testing.T) {
	f := newMemFake(t)
	var dials atomic.Int32
	r := New(Options{
		Dial: func(ctx context.Context, _ Desktop) (*mcp.ClientSession, transportCloser, string, error) {
			dials.Add(1)
			s, c, v, err := f.dial(ctx)
			return s, c, v, err
		},
	})
	t.Cleanup(r.Close)
	d := Desktop{Name: "a", Host: "h:1"}
	if res, err := r.call(context.Background(), d, "list_windows", nil); err != nil || res.IsError {
		t.Fatalf("first call: err=%v isError=%v", err, res.IsError)
	}
	block := f.setBlock()

	// An interrupt: the caller's context is canceled while the call waits.
	ctx, cancel := context.WithCancel(context.Background())
	callDone := make(chan error, 1)
	go func() {
		_, err := r.call(ctx, d, "list_windows", nil)
		callDone <- err
	}()
	waitFor(t, func() bool { return f.saw("list_windows") == 2 }, "the canceled call reached the engine")
	cancel()
	err := <-callDone
	want := ErrActionUncertain + ": a/list_windows: the caller's context ended before the call returned (context canceled) — " +
		"the action may or may not have been applied. Re-read state (get_window_state or list_windows) before deciding whether to retry."
	if err == nil || err.Error() != want {
		t.Fatalf("canceled call = %v, want %q", err, want)
	}

	// The caller's own deadline is the same verdict — never the router's
	// DRIVER_TIMEOUT, which would blame and drop a healthy engine.
	dctx, dcancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	_, err = r.call(dctx, d, "list_windows", nil)
	dcancel()
	if err == nil || !strings.HasPrefix(err.Error(), ErrActionUncertain+": a/list_windows: the caller's context ended before the call returned (context deadline exceeded) — ") {
		t.Fatalf("caller-deadline call = %v, want the caller-ended ACTION_UNCERTAIN", err)
	}
	if got := f.closerCount(0); got != 0 {
		t.Fatalf("countingCloser count = %d, want 0: a caller-ended call must not drop the session", got)
	}

	close(block)
	f.mu.Lock()
	f.block = nil
	f.mu.Unlock()
	if res, err := r.call(context.Background(), d, "list_windows", nil); err != nil || res.IsError {
		t.Fatalf("call after the caller-ended ones: err=%v isError=%v", err, res.IsError)
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("dials = %d, want 1 (the session survived the abandoned calls)", got)
	}
}

// A panic inside the injected Dial unwinds through connFor with r.mu
// released, so the next non-panicking call succeeds on the same router.
func TestDialPanic_UnlocksAndRecovers(t *testing.T) {
	f := newMemFake(t)
	var panics atomic.Int32
	r := New(Options{
		Dial: func(ctx context.Context, _ Desktop) (*mcp.ClientSession, transportCloser, string, error) {
			if panics.Add(1) == 1 {
				panic("boom")
			}
			s, c, v, err := f.dial(ctx)
			return s, c, v, err
		}})
	t.Cleanup(r.Close)
	d := Desktop{Name: "a", Host: "h:1"}
	func() {
		defer func() {
			if p := recover(); p == nil {
				t.Fatal("the Dial panic must reach a bare r.call caller (the hostfunc worker recovers it)")
			}
		}()
		_, _ = r.call(context.Background(), d, "list_windows", nil)
	}()
	res, err := r.call(context.Background(), d, "list_windows", nil)
	if err != nil || res.IsError {
		t.Fatalf("the call after the panic: err=%v isError=%v", err, res.IsError)
	}
	if got := panics.Load(); got != 2 {
		t.Fatalf("Dial ran %d times, want 2 (the panic stored no connection)", got)
	}
	if got := f.saw("list_windows"); got != 1 {
		t.Fatalf("the fake saw %d list_windows calls, want 1", got)
	}
}

// conn.close is best-effort under closeGrace and never runs under r.mu:
// against an engine that hangs every DELETE, the stale refresh of one
// desktop and the router's Close both return after the grace, while another
// desktop's call does not wait on the hung DELETE.
func TestCloseBoundedAndUnlocked(t *testing.T) {
	prevGrace, prevStale := closeGrace, staleAfter
	closeGrace = 700 * time.Millisecond
	t.Cleanup(func() { closeGrace, staleAfter = prevGrace, prevStale })

	wedge := newFakeEngine(t)
	release := make(chan struct{})
	deleteHits := make(chan struct{}, 8)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /cua", wedge.handler.ServeHTTP)
	mux.HandleFunc("DELETE /cua", func(w http.ResponseWriter, _ *http.Request) {
		deleteHits <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	})
	wedged := httptest.NewServer(mux)
	t.Cleanup(wedged.Close)
	t.Cleanup(func() { close(release) }) // before wedged.Close: the hung DELETEs must finish first
	healthy := newFakeEngine(t)
	ok := httpFake(t, healthy)
	a := Desktop{Name: "a", Host: wedged.Listener.Addr().String()}
	b := Desktop{Name: "b", Host: ok.Listener.Addr().String()}
	r := New(Options{})
	t.Cleanup(r.Close)
	sctx := context.Background()
	for _, d := range []Desktop{a, b} {
		if _, err := r.call(sctx, d, "list_windows", nil); err != nil {
			t.Fatal(err)
		}
	}

	// Stale refresh: a's next call dials the fresh session under the lock
	// and closes the stale one only after the unlock — into the hung
	// DELETE. b's call meanwhile must not wait on r.mu.
	staleAfter = 0
	aDone := make(chan error, 1)
	aStart := time.Now() // REAL-TIME: the grace is wall time
	go func() {
		_, err := r.call(sctx, a, "list_windows", nil)
		aDone <- err
	}()
	<-deleteHits
	bStart := time.Now() // REAL-TIME: b's call must finish well inside the grace
	if _, err := r.call(sctx, b, "list_windows", nil); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(bStart); elapsed >= closeGrace/2 {
		t.Fatalf("b's call took %v: it waited on a's hung session close", elapsed)
	}
	select {
	case <-aDone:
		t.Fatal("a's call returned while its DELETE still hangs")
	default:
	}
	select {
	case err := <-aDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second): // REAL-TIME: bounded wait for the grace to elapse
		t.Fatal("a's call did not return: the session close is not bounded")
	}
	if elapsed := time.Since(aStart); elapsed < closeGrace || elapsed > 3*closeGrace {
		t.Fatalf("a's stale refresh took %v, want the dial plus the %v grace", elapsed, closeGrace)
	}
	staleAfter = prevStale

	// Close: every connection at once — it must not return before the hung
	// DELETEs drained (the in-flight-call invariant), and it must return
	// once they do.
	closeDone := make(chan struct{})
	go func() {
		r.Close()
		close(closeDone)
	}()
	<-deleteHits
	select {
	case <-closeDone:
		t.Fatal("Close returned while a DELETE still hangs")
	default:
	}
	select {
	case <-closeDone:
	case <-time.After(3 * time.Second): // REAL-TIME: bounded wait for the grace to elapse
		t.Fatal("Close did not return: the session close is not bounded")
	}
}

// A connection idle longer than staleAfter is re-dialed before the call is
// sent; an idle under it is reused. Real clock, shrunk threshold.
func TestStaleAfterRefresh(t *testing.T) {
	f := newFakeEngine(t)
	srv := httpFake(t, f)
	prev := staleAfter
	staleAfter = 80 * time.Millisecond
	t.Cleanup(func() { staleAfter = prev })

	r := New(Options{})
	t.Cleanup(r.Close)

	sctx := context.Background()
	d := Desktop{Name: "a", Host: srv.Listener.Addr().String()}
	if _, err := r.call(sctx, d, "list_windows", nil); err != nil {
		t.Fatal(err)
	}
	first := f.sawInitialize()
	if first == 0 {
		t.Fatal("the first call dials")
	}
	// The staleness clock is wall time; these waits exercise both sides of
	// the shrunk 80 ms threshold.
	time.Sleep(30 * time.Millisecond) // REAL-TIME: idle under the staleness threshold
	if _, err := r.call(sctx, d, "list_windows", nil); err != nil {
		t.Fatal(err)
	}
	if got := f.sawInitialize(); got != first {
		t.Fatalf("an idle under staleAfter re-dialed: %d -> %d", first, got)
	}
	// CONTINUOUS use across a span longer than staleAfter (each gap under it)
	// never refreshes: every reuse re-arms the staleness clock.
	for range 5 {
		time.Sleep(30 * time.Millisecond) // REAL-TIME: each gap well under the threshold
		if _, err := r.call(sctx, d, "list_windows", nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.sawInitialize(); got != first {
		t.Fatalf("continuously-used connection re-dialed mid-use: %d -> %d (reuse must re-arm the staleness clock)", first, got)
	}
	// The final idle past the threshold refreshes, and the refresh CLOSES the
	// stale session (one DELETE for the superseded session — a leaked stale
	// session would hold the engine's session open).
	time.Sleep(120 * time.Millisecond) // REAL-TIME: idle past the staleness threshold
	if _, err := r.call(sctx, d, "list_windows", nil); err != nil {
		t.Fatal(err)
	}
	if got := f.sawInitialize(); got != first+1 {
		t.Fatalf("an idle past staleAfter did not re-dial before sending: %d -> %d", first, got)
	}
	if got := f.deletes.Load(); got != 1 {
		t.Fatalf("the stale refresh sent %d DELETE(s), want exactly the superseded session's", got)
	}
}

// The pinned transport settings.
func TestTransportSettings(t *testing.T) {
	f := newFakeEngine(t)
	srv := httpFake(t, f)
	host := srv.Listener.Addr().String()
	// The dialer carries ConnectTimeout as its connect bound and the TCP
	// keepalive cadence (a dead peer surfaces at seconds-level instead of
	// riding a call budget to its deadline).
	dl := dialerFor(5 * time.Second)
	// The keepalive cadence is the literal 15s, compared literally: a
	// self-referential tcpKeepAlive comparison would survive any retune.
	if dl.Timeout != 5*time.Second || dl.KeepAlive != 15*time.Second {
		t.Fatalf("dialerFor = %+v, want Timeout 5s KeepAlive 15s", dl)
	}
	session, closer, version, err := dialHTTP(context.Background(), Desktop{Host: host}, defaultConnectTimeout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close(); closer.CloseIdleConnections() })

	// The dialer's own timeout is ConnectTimeout threaded through
	// dialDesktop: a one-nanosecond bound fails the connect against an
	// otherwise healthy fake.
	if _, _, _, err := dialHTTP(context.Background(), Desktop{Host: host}, time.Nanosecond); err == nil ||
		!contains(err.Error(), "i/o timeout") {
		t.Fatalf("1ns connect timeout = %v, want the dialer's i/o timeout", err)
	}

	tr, ok := closer.(*http.Transport)
	if !ok {
		t.Fatalf("closer = %T, want the *http.Transport itself", closer)
	}
	if tr.ResponseHeaderTimeout != 0 {
		t.Fatalf("ResponseHeaderTimeout = %v, want 0: the SDK flushes POST headers late", tr.ResponseHeaderTimeout)
	}
	if tr.MaxIdleConnsPerHost != 1 {
		t.Fatalf("MaxIdleConnsPerHost = %d, want 1", tr.MaxIdleConnsPerHost)
	}
	if tr.IdleConnTimeout != 90*time.Second {
		t.Fatalf("IdleConnTimeout = %v, want the production 90s", tr.IdleConnTimeout)
	}
	if tr.Proxy != nil {
		t.Fatal("Proxy must be nil")
	}
	if version != "9.9.9" {
		t.Fatalf("initialize version = %q", version)
	}
	// The client identity the initialize carried: the daemon's own cua
	// client, versioned with the embedded engine.
	if name, cv := f.clientNameVersion(t); name != "gbot-cua-router" || cv != engine.Version {
		t.Fatalf("initialize clientInfo = %q/%q, want gbot-cua-router/%s", name, cv, engine.Version)
	}
	// The standalone SSE stream stays DISABLED: a GET to the endpoint would
	// 405-reconnect in a loop (the fake answers 405 on bare /cua). A disabled
	// stream opens zero GETs.
	deadline := time.Now().Add(300 * time.Millisecond) // REAL-TIME: bounded wait for a would-be SSE GET
	for time.Now().Before(deadline) {
		if f.gets.Load() != 0 {
			t.Fatalf("the transport opened %d standalone-SSE GET(s): DisableStandaloneSSE is not set", f.gets.Load())
		}
		time.Sleep(10 * time.Millisecond) // REAL-TIME: yield between probes
	}

	// The in-process closer is a no-op, safe twice.
	c := noopCloser{}
	c.CloseIdleConnections()
	c.CloseIdleConnections()

	// The counting closer is the tests' seam probe.
	cc := &countingCloser{}
	cc.CloseIdleConnections()
	if cc.count != 1 {
		t.Fatalf("countingCloser count = %d", cc.count)
	}
}

// The dial ctx canceled before the in-memory handshake: no session, no
// leftover server Run (goleak).
func TestDialInProcess_CanceledContext(t *testing.T) {
	srv3 := mcp.NewServer(&mcp.Implementation{Name: "gbot-cua", Version: "0.1.0"}, nil)
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, closer, version, err := dialInProcess(cctx, func() (*mcp.Server, func() error, error) {
		return srv3, func() error { return nil }, nil
	})
	if err == nil || err.Error() != "context canceled" || closer != nil || version != "" {
		t.Fatalf("canceled in-process connect = session err %v closer %v version %q", err, closer, version)
	}
}

// Close() while a call is still in flight must drain before dropping the
// transports: an in-flight call holds the SDK connection its response writes
// into, and dropping that under it is the teardown race the go-sdk's
// jsonrpc2 answers with a process-killing invariant panic (seen live as a
// daemon rc=2 with readIncoming parked in the SDK transport).
func TestCloseDrainsInFlightCall(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	srv := mcp.NewServer(&mcp.Implementation{Name: "blk", Version: "0"}, nil)
	srv.AddTool(&mcp.Tool{Name: "list_apps", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			close(entered)
			<-release
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "✅ list_apps"}}}, nil
		})
	mem1, mem2 := mcp.NewInMemoryTransports()
	runCtx, cancelRun := context.WithCancel(context.Background())
	t.Cleanup(cancelRun)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = srv.Run(runCtx, mem2)
	}()
	t.Cleanup(func() { <-runDone })
	client, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(context.Background(), mem1, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := New(Options{
		Dial: func(ctx context.Context, d Desktop) (*mcp.ClientSession, transportCloser, string, error) {
			return client, noopCloser{}, "0.0.0", nil
		},
	})
	var (
		callRes *mcp.CallToolResult
		callErr error
	)
	callDone := make(chan struct{})
	go func() {
		defer close(callDone)
		callRes, callErr = r.call(context.Background(),
			Desktop{Name: "local", Host: LocalHost}, "list_apps", nil)
	}()
	<-entered
	closedCh := make(chan struct{})
	go func() {
		r.Close()
		close(closedCh)
	}()
	// Close must not come back while the call can still write its response.
	select {
	case <-closedCh:
		t.Fatal("Close returned while the call was still in flight — the transport dropped under it")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-callDone
	if callErr != nil {
		t.Fatalf("the in-flight call failed across the Close: %v", callErr)
	}
	if callRes == nil || callRes.IsError || resultTextOf(callRes) != "✅ list_apps" {
		t.Fatalf("in-flight call result = %+v, want the full response", callRes)
	}
	select {
	case <-closedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after the call drained")
	}
}
