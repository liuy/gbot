package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/liuy/gbot/pkg/cua/engine"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The hotkey chord rides the real remote transport: a production-shaped
// streamable-HTTP mount (engine.HTTPHandler) must carry ["ctrl","s"] to the
// engine and bring the verdict back — a recovered panic on this path would
// mean the bridge cannot deliver any chord over a remote engine.
func TestCuaRemoteHotkey(t *testing.T) {
	ct := newCuaTest(t, map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Found 1 window(s).", map[string]any{"windows": []any{windowRow()}})
		},
		"hotkey": func(args map[string]any) *mcp.CallToolResult {
			keys, _ := args["keys"].([]any)
			return okResult(fmt.Sprintf("✅ Pressed %v via SendInput.", keys), nil)
		},
	})
	handler := engine.HTTPHandler(ct.engine.srv)
	mux := http.NewServeMux()
	mux.Handle("POST /cua", handler)
	mux.Handle("DELETE /cua", handler)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	out, rej := ct.runBody(fmt.Sprintf(`
		const d = cua.connect(%q);
		const rec = d.windows()[0];
		const w = d.window(rec.pid, rec.window_id);
		const v = w.hotkey(["ctrl", "s"]);
		return {pressed: v};
	`, ts.URL))
	if rej != "" {
		t.Fatalf("remote hotkey rejected: %s", rej)
	}
	if !strings.Contains(fmt.Sprintf("%v", out), "ctrl") {
		t.Fatalf("remote hotkey verdict = %#v, want the pressed chord echoed", out)
	}
}
