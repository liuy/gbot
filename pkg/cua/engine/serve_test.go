package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestServe: the mount recipe — engine.HTTPHandler(srv) on an
// httptest.Server, exercised with the SDK client.

func serveSetup(t *testing.T) (*toolBackend, *httptest.Server, *mcp.ClientSession) {
	t.Helper()
	b, _ := gwsBackend()
	b.capture = Image{Pix: bgraFill(200, 100, 16), W: 200, H: 100}
	srv, _, err := New(Options{Backend: b})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	handler := HTTPHandler(srv)
	mux := http.NewServeMux()
	// The SPA owns "/" in the daemon; register it here so the precedence
	// rows match production.
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("spa"))
	})
	mux.Handle("POST /cua", handler)
	mux.Handle("DELETE /cua", handler)
	mux.HandleFunc("/cua", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", "POST, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"error":"method not allowed"}`))
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	session, err := client.Connect(ctxBackground(), &mcp.StreamableClientTransport{Endpoint: ts.URL + "/cua"}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return b, ts, session
}

func ctxBackground() context.Context { return context.Background() }

func TestServe_InitializeAndToolList(t *testing.T) {
	_, _, session := serveSetup(t)
	// initialize already happened in Connect; serverInfo rides the session.
	if v := session.InitializeResult().ServerInfo.Version; v != Version {
		t.Fatalf("serverInfo.version = %q, want %q", v, Version)
	}
	if n := session.InitializeResult().ServerInfo.Name; n != ServerName {
		t.Fatalf("serverInfo.name = %q, want %q", n, ServerName)
	}
	tools, err := session.ListTools(ctxBackground(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	want := map[string]bool{
		"list_apps": true, "list_windows": true, "get_window_state": true,
		"get_desktop_state": true, "stop_app": true,
		"bring_to_front": true, "zoom": true,
		"click": true, "type_text": true, "press_key": true, "hotkey": true,
		"set_value": true, "scroll": true, "drag": true,
		"get_cursor_position": true, "get_screen_size": true, "start_app": true,
	}
	if len(tools.Tools) != len(want) {
		t.Fatalf("tools/list = %d tools", len(tools.Tools))
	}
	for _, tool := range tools.Tools {
		if !want[tool.Name] {
			t.Fatalf("unexpected tool %q", tool.Name)
		}
		// The upstream schemas ride through: additionalProperties stays off.
		schemaJSON, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("marshal schema for %s: %v", tool.Name, err)
		}
		if !strings.Contains(string(schemaJSON), `"additionalProperties":false`) {
			t.Fatalf("%s schema lost additionalProperties:false: %s", tool.Name, schemaJSON)
		}
	}
}

func TestServe_CallPassesThrough(t *testing.T) {
	b, _, session := serveSetup(t)
	res, err := session.CallTool(ctxBackground(), &mcp.CallToolParams{
		Name:      "list_windows",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if res.IsError {
		t.Fatalf("call errored: %v", res.Content)
	}
	text := ""
	for _, ct := range res.Content {
		if tc, ok := ct.(*mcp.TextContent); ok {
			text = tc.Text
			break
		}
	}
	if !strings.HasPrefix(text, "✅ Found 1 window(s) across 1 app(s); 1 on-screen.") {
		t.Fatalf("text = %q", text)
	}
	if len(b.calls) == 0 {
		t.Fatal("the call must reach the backend")
	}

	// An image content block round-trips: get_window_state's screenshot.
	res, err = session.CallTool(ctxBackground(), &mcp.CallToolParams{
		Name:      "get_window_state",
		Arguments: map[string]any{"pid": 7, "window_id": 16},
	})
	if err != nil {
		t.Fatalf("gws call: %v", err)
	}
	if res.IsError {
		t.Fatalf("gws errored: %v", res.Content)
	}
	images := 0
	for _, ct := range res.Content {
		if _, ok := ct.(*mcp.ImageContent); ok {
			images++
		}
	}
	if images != 1 {
		t.Fatalf("image blocks = %d", images)
	}

	// A refusal round-trips with the structured envelope: pid 8 has no
	// snapshot in the wire server's store, so zoom's context lookup refuses.
	res, err = session.CallTool(ctxBackground(), &mcp.CallToolParams{
		Name: "zoom",
		Arguments: map[string]any{
			"pid": 8, "window_id": 16, "x1": 0.0, "y1": 0.0, "x2": 10.0, "y2": 10.0,
		},
	})
	if err != nil {
		t.Fatalf("zoom call: %v", err)
	}
	structured, ok := res.StructuredContent.(map[string]any)
	if !ok || !res.IsError {
		t.Fatalf("zoom structured = %v isError %v", res.StructuredContent, res.IsError)
	}
	ref := structured["refusal"].(map[string]any)
	if ref["code"] != "screenshot_context_missing" {
		t.Fatalf("refusal = %v", ref)
	}
	if structured["status"] != "refused" || structured["code"] != "screenshot_context_missing" {
		t.Fatalf("envelope = %v", structured)
	}
}

func TestServe_MethodNotAllowed(t *testing.T) {
	_, ts, _ := serveSetup(t)
	for _, method := range []string{"GET", "PUT", "PATCH"} {
		req, err := http.NewRequest(method, ts.URL+"/cua", nil)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		res, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("%s /cua: %v", method, err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s /cua = %d, want 405", method, res.StatusCode)
		}
		if allow := res.Header.Get("Allow"); allow != "POST, DELETE" {
			t.Fatalf("%s /cua Allow = %q", method, allow)
		}
	}
	// POST reaches the engine (the session's SSE GET is the client's own).
	post, err := http.NewRequest("POST", ts.URL+"/cua", strings.NewReader(`{"jsonrpc":"2.0","id":0,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	post.Header.Set("Content-Type", "application/json")
	post.Header.Set("Accept", "application/json, text/event-stream")
	res, err := ts.Client().Do(post)
	if err != nil {
		t.Fatalf("POST /cua: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusMethodNotAllowed {
		t.Fatal("POST /cua must reach the engine handler")
	}
}

func TestServe_LocalhostProtection(t *testing.T) {
	_, ts, _ := serveSetup(t)
	// The SDK's DNS-rebinding defence: a loopback arrival with a non-loopback
	// Host header is 403.
	req, err := http.NewRequest("POST", ts.URL+"/cua", strings.NewReader(`{"jsonrpc":"2.0","id":0,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "evil.example"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("evil host: %v", err)
	}
	defer res.Body.Close()
	body := make([]byte, 256)
	_, _ = res.Body.Read(body)
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("evil Host = %d, want 403", res.StatusCode)
	}
	if !strings.Contains(string(body), "invalid Host header") {
		t.Fatalf("403 body = %q", string(body))
	}
}

// TestGuardTool through the wire: a panicking backend surfaces as
// isError:true with the guard text, and the server keeps serving.
func TestGuardTool_OverWire(t *testing.T) {
	b, _, session := serveSetup(t)
	b.panicOnKill = true
	res, err := session.CallTool(ctxBackground(), &mcp.CallToolParams{
		Name:      "stop_app",
		Arguments: map[string]any{"pid": 5, "mode": "kill"},
	})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if !res.IsError {
		t.Fatal("panic must surface as isError")
	}
	text := ""
	for _, ct := range res.Content {
		if tc, ok := ct.(*mcp.TextContent); ok {
			text = tc.Text
			break
		}
	}
	if text != "gbot-cua internal error in stop_app: boom" {
		t.Fatalf("guard text = %q", text)
	}
	// The next call on the same server succeeds.
	b.panicOnKill = false
	res, err = session.CallTool(ctxBackground(), &mcp.CallToolParams{
		Name:      "stop_app",
		Arguments: map[string]any{"pid": 5, "mode": "kill"},
	})
	if err != nil || res.IsError {
		t.Fatalf("post-panic call = %v %v", err, res.IsError)
	}
}
