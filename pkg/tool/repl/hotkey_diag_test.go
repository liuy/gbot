package repl

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/liuy/gbot/pkg/cua/engine"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The live hotkey chord panics inside the bridge ("index out of range [1]
// with length 1" recovered as DRIVER_ERROR) while the raw-VM router harness
// passes — the Session eventloop is the difference. This test runs the same
// shape through a real Session with the panic-stack flag on so the failure
// carries its stack.
func TestCuaSessionHotkeyDiag(t *testing.T) {
	t.Setenv("GBOT_DEBUG_PANIC_STACK", "1")
	sess, _ := newCuaSession(t, true, map[string]func(args map[string]any) *mcp.CallToolResult{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Found 1 window(s).", map[string]any{"windows": []any{
				map[string]any{"window_id": float64(9), "pid": float64(7), "app_name": "App.exe", "title": "T",
					"bounds": map[string]any{"x": float64(1), "y": float64(2), "width": float64(3), "height": float64(4)},
					"layer":  float64(0), "z_index": float64(0), "is_on_screen": true, "minimized": false},
			}})
		},
		"hotkey": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Pressed ctrl+s via SendInput.", nil)
		},
	})
	out, _, err := sess.Execute(context.Background(), `
		const d = cua.connect();
		const rec = d.windows()[0];
		const w = d.window(rec.pid, rec.window_id);
		console.log(w.hotkey(["ctrl", "s"]));
	`, "", nil, 0, nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if strings.Contains(out, "internal error") || strings.Contains(out, "DRIVER_ERROR") {
		t.Fatalf("hotkey through the Session panicked:\n%s", out)
	}
	if !strings.Contains(out, "Pressed") {
		t.Fatalf("hotkey output = %q, want the verdict", out)
	}
}

// The remaining untested quadrant: Session + REMOTE transport + hotkey. The
// live daemon panics exactly here ("index out of range [1] with length 1",
// recovered by runCua) while the raw-VM remote harness passes.
func TestCuaSessionRemoteHotkeyDiag(t *testing.T) {
	t.Setenv("GBOT_DEBUG_PANIC_STACK", "1")
	sess, _ := newCuaSession(t, true, nil)
	srv := newCuaEngine(map[string]func(args map[string]any) *mcp.CallToolResult{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Found 1 window(s).", map[string]any{"windows": []any{
				map[string]any{"window_id": float64(9), "pid": float64(7), "app_name": "App.exe", "title": "T",
					"bounds": map[string]any{"x": float64(1), "y": float64(2), "width": float64(3), "height": float64(4)},
					"layer":  float64(0), "z_index": float64(0), "is_on_screen": true, "minimized": false},
			}})
		},
		"hotkey": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Pressed ctrl+s via SendInput.", nil)
		},
	})
	mux := http.NewServeMux()
	handler := engine.HTTPHandler(srv.srv)
	mux.Handle("POST /cua", handler)
	mux.Handle("DELETE /cua", handler)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	out, _, err := sess.Execute(context.Background(), fmt.Sprintf(`
		const d = cua.connect(%q);
		const rec = d.windows()[0];
		const w = d.window(rec.pid, rec.window_id);
		console.log(w.hotkey(["ctrl", "s"]));
	`, ts.URL), "", nil, 0, nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if strings.Contains(out, "internal error") || strings.Contains(out, "DRIVER_ERROR") {
		t.Fatalf("hotkey through the Session+remote panicked:\n%s", out)
	}
	if !strings.Contains(out, "Pressed") {
		t.Fatalf("hotkey output = %q, want the verdict", out)
	}
}
