package router

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dop251/goja"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// wedged brings/types: the two composed handle methods must stop their whole
// drive chain at the composition budget (ACTION_UNCERTAIN), instead of riding
// each call's own per-call budget — toFront chains up to two 30s listings +
// two 10s brings (~80s worst), type a click + a type_text (~20s worst).

// TestCuaToFrontCompositionBudget wedges bring_to_front behind a shrunk
// toFrontBudget: a live window_id drives one wedged bring, and the call must
// abandon at the budget, not at bring_to_front's own 10s per-call budget.
func TestCuaToFrontCompositionBudget(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	prevBudget := toFrontBudget
	toFrontBudget = 300 * time.Millisecond
	t.Cleanup(func() { toFrontBudget = prevBudget })

	srv := mcp.NewServer(&mcp.Implementation{Name: "wedged-cua", Version: "1"}, nil)
	srv.AddTool(&mcp.Tool{Name: "list_windows", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			row := map[string]any{"window_id": float64(9), "pid": float64(7)}
			return okResult("✅ Found 1 window(s).", map[string]any{"windows": []any{row}}), nil
		})
	brings := atomic.Int32{}
	srv.AddTool(&mcp.Tool{Name: "bring_to_front", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			brings.Add(1)
			select { // the wedged engine: the call never finishes on its own
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(30 * time.Second):
				return okResult("late", nil), nil
			}
		})
	host := NewHost(HostOptions{LocalEngine: func() (*mcp.Server, func() error, error) {
		return srv, func() error { return nil }, nil
	}})
	t.Cleanup(host.Close)
	vm := goja.New()
	host.Install(vm, func() context.Context { return context.Background() }, nil)

	start := time.Now() // REAL-TIME: the assertion is on the composition budget itself
	_, err := vm.RunString(`(function(){ const d = cua.connect(); d.window(7, 9).toFront(); })()`)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a wedged bring_to_front must reject the toFront, not return success")
	}
	if !strings.Contains(err.Error(), "ACTION_UNCERTAIN") {
		t.Fatalf("toFront rejection = %v, want the coded ACTION_UNCERTAIN abandonment", err)
	}
	if elapsed > toFrontBudget+2*time.Second {
		t.Fatalf("toFront returned after %v, want the shrunk 300ms composition budget (+2s margin)", elapsed)
	}
	if brings.Load() != 1 {
		t.Fatalf("bring_to_front dispatches = %d, want 1 (the abandoned call must not re-resolve into a second bring)", brings.Load())
	}
}

// TestCuaTypeCompositionBudget wedges the focusing click behind a shrunk
// typeBudget: the composed click+type must abandon at the budget and the
// aborted click must not stream into a type_text dispatch.
func TestCuaTypeCompositionBudget(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	prevBudget := typeBudget
	typeBudget = 500 * time.Millisecond
	t.Cleanup(func() { typeBudget = prevBudget })

	srv := mcp.NewServer(&mcp.Implementation{Name: "wedged-cua", Version: "1"}, nil)
	srv.AddTool(&mcp.Tool{Name: "get_window_state", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return okResult("window_id=9 pid=7 elements=1 snapshot_id=s00000005 ui_tree_revision=4\n\n- [0] E",
				map[string]any{"snapshot_id": "s00000005", "ui_tree_revision": float64(4)}), nil
		})
	srv.AddTool(&mcp.Tool{Name: "click", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			select { // the wedged engine: the focusing click never returns
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(30 * time.Second):
				return okResult("late click", nil), nil
			}
		})
	types := atomic.Int32{}
	srv.AddTool(&mcp.Tool{Name: "type_text", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			types.Add(1)
			return okResult("✅ Typed.", nil), nil
		})
	host := NewHost(HostOptions{LocalEngine: func() (*mcp.Server, func() error, error) {
		return srv, func() error { return nil }, nil
	}})
	t.Cleanup(host.Close)
	vm := goja.New()
	host.Install(vm, func() context.Context { return context.Background() }, nil)

	start := time.Now() // REAL-TIME: the assertion is on the composition budget itself
	_, err := vm.RunString(`(function(){
		const d = cua.connect();
		const w = d.window(7, 9);
		w.tree();
		w.type(0, "x");
	})()`)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a wedged focusing click must reject the type, not return success")
	}
	if !strings.Contains(err.Error(), "ACTION_UNCERTAIN") {
		t.Fatalf("type rejection = %v, want the coded ACTION_UNCERTAIN abandonment", err)
	}
	if elapsed > typeBudget+2*time.Second {
		t.Fatalf("type returned after %v, want the shrunk 500ms composition budget (+2s margin)", elapsed)
	}
	if types.Load() != 0 {
		t.Fatalf("type_text dispatches = %d, want 0 (the aborted click must abort the type)", types.Load())
	}
}
