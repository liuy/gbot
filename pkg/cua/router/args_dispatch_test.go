package router

import (
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Every window method forwards an exact argument map to the engine. The
// composite/field-clear mutation class empties one composite at a time and
// the fake engine answers any shape — so only exact-map equality proves the
// forwarding (pid/window_id/text/key/coords) survived.
func TestCuaWindowMethodArgsDispatch(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })

	got := map[string]map[string]any{}
	var stopCalls []map[string]any
	record := func(tool string) handlerFunc {
		return func(args map[string]any) *mcp.CallToolResult {
			got[tool] = args
			return okResult("✅ ok.", nil)
		}
	}
	ct := newCuaTest(t, map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Found 1 window(s).", map[string]any{"windows": []any{windowRow()}})
		},
		"click":     record("click"),
		"type_text": record("type_text"),
		"set_value": record("set_value"),
		"press_key": record("press_key"),
		"hotkey":    record("hotkey"),
		"scroll":    record("scroll"),
		"drag": func(args map[string]any) *mcp.CallToolResult {
			got["drag"] = args
			// The drag's response carries the post-action observation: the
			// bind the NEXT click's token must ride.
			return okResult("✅ Dragged.", map[string]any{
				"snapshot_id": "s00000002", "ui_tree_revision": float64(9),
			})
		},
		"zoom": record("zoom"),
		"stop_app": func(args map[string]any) *mcp.CallToolResult {
			stopCalls = append(stopCalls, args)
			return okResult(fmt.Sprintf("✅ Closed pid %v (call %d).", args["pid"], len(stopCalls)), map[string]any{
				"snapshot_id": "s00000002", "ui_tree_revision": float64(9),
			})
		},
		"bring_to_front": record("bring_to_front"),
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			// Overwritten per call; the asserts below read the LAST tree —
			// the blank-query edge (a query option that sends no key).
			got["get_window_state"] = args
			return okResult("window_id=9 pid=7 elements=1 snapshot_id=s00000001 ui_tree_revision=5\n\n- [0] Button \"OK\"", map[string]any{
				"snapshot_id": "s00000001", "ui_tree_revision": float64(5),
			})
		},
	})

	out, rej := ct.runBody(`
		const d = cua.connect();
		const rec = d.windows()[0];
		const w = d.window(rec.pid, rec.window_id);
		w.tree();
		w.click(0);
		w.type(0, "hi");
		w.setValue(0, "v");
		w.key("enter");
		w.hotkey(["ctrl", "s"]);
		w.scroll("up", 4);
		w.drag(1, 2, 3, 4);
		w.click(0);
		w.zoom(5, 6, 7, 8);
		w.toFront();
		const s1 = d.stop(rec.pid);
		const s2 = d.stop(rec.pid, "kill");
		const s3 = d.stop(rec.pid, "");
		w.tree({query: ""});
		return {s1, s2, s3};
	`)
	if rej != "" {
		t.Fatalf("args-dispatch flow rejected: %s", rej)
	}

	// The stop calls return their verdict text verbatim (a zero-valued
	// outcome would hand the JS undefined — pinned per call).
	rets := out.(map[string]any)
	for i, key := range []string{"s1", "s2", "s3"} {
		if !strings.Contains(fmt.Sprint(rets[key]), fmt.Sprintf("(call %d)", i+1)) {
			t.Fatalf("%s = %v, want the call-%d verdict text", key, rets[key], i+1)
		}
	}
	// The last click rides the bind the DRAG's response installed (snapshot
	// s2/rev 9) — a cleared bind or a swallowed drag outcome would leave the
	// old s1 token and fail this pin.
	if got["click"]["element_token"] != "s00000002:0" {
		t.Fatalf("post-drag click token = %v, want s00000002:0 (the drag response bind applied)", got["click"])
	}
	// The last tree ran with {query: ""}: no query key reaches the engine.
	if _, has := got["get_window_state"]["query"]; has {
		t.Fatalf("blank query forwarded: %v", got["get_window_state"])
	}
	pidWid := func(extra map[string]any) map[string]any {
		out := map[string]any{"pid": float64(7), "window_id": float64(9)}
		maps.Copy(out, extra)
		return out
	}
	want := map[string]map[string]any{
		"click":          pidWid(map[string]any{"element_token": "s00000002:0", "ui_tree_revision": float64(9)}),
		"type_text":      pidWid(map[string]any{"element_token": "s00000001:0", "ui_tree_revision": float64(5), "text": "hi"}),
		"set_value":      pidWid(map[string]any{"element_token": "s00000001:0", "ui_tree_revision": float64(5), "value": "v"}),
		"press_key":      pidWid(map[string]any{"key": "enter"}),
		"hotkey":         pidWid(map[string]any{"keys": []any{"ctrl", "s"}}),
		"scroll":         pidWid(map[string]any{"direction": "up", "amount": float64(4)}),
		"drag":           pidWid(map[string]any{"from_x": float64(1), "from_y": float64(2), "to_x": float64(3), "to_y": float64(4)}),
		"zoom":           pidWid(map[string]any{"x1": float64(5), "y1": float64(6), "x2": float64(7), "y2": float64(8)}),
		"bring_to_front": pidWid(nil),
	}
	// stop's three shapes in call order: a bare pid sends no mode, "kill"
	// forwards verbatim, a blank mode string sends nothing. The pid arrives
	// as float64 — the in-memory MCP transport JSON-serializes the args.
	wantStops := []map[string]any{
		{"pid": float64(7)},
		{"pid": float64(7), "mode": "kill"},
		{"pid": float64(7)},
	}
	if !reflect.DeepEqual(stopCalls, wantStops) {
		t.Fatalf("stop calls = %v, want %v", stopCalls, wantStops)
	}
	for tool, wantArgs := range want {
		gotArgs, ok := got[tool]
		if !ok {
			t.Fatalf("%s was never dispatched", tool)
		}
		if !reflect.DeepEqual(gotArgs, wantArgs) {
			t.Fatalf("%s args = %v, want %v", tool, gotArgs, wantArgs)
		}
	}
	if strings.Contains(fmt.Sprint(got), "element_token:s00000001:0 ui_tree_revision:5") == false && got["get_window_state"] == nil {
		t.Fatalf("get_window_state never dispatched")
	}
}
