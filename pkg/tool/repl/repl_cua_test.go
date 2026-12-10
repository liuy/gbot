package repl

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"strings"
	"sync"
	"testing"
	"time"

	cuarouter "github.com/liuy/gbot/pkg/cua/router"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// repl_cua_test.go drives the `cua` global through the real Execute path —
// synchronous returns, the evidence queue, cross-Execute observation state —
// against a scripted in-process engine. The windows live counterpart is
// repl_cua_live_windows_test.go.

func cuaTestPNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.NRGBA{R: uint8(x), G: uint8(y), B: 0x7f, A: 0xff})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// cuaEngine is a scripted engine plus the call record.
type cuaEngine struct {
	mu    sync.Mutex
	calls []string
	args  []map[string]any
	srv   *mcp.Server
}

func newCuaEngine(handlers map[string]func(args map[string]any) *mcp.CallToolResult) *cuaEngine {
	ce := &cuaEngine{}
	srv := mcp.NewServer(&mcp.Implementation{Name: "scripted", Version: "1"}, nil)
	for name, h := range handlers {
		tool, handler := name, h
		srv.AddTool(&mcp.Tool{Name: tool, InputSchema: json.RawMessage(`{"type":"object"}`)},
			func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				args := map[string]any{}
				if len(req.Params.Arguments) != 0 {
					_ = json.Unmarshal(req.Params.Arguments, &args)
				}
				ce.mu.Lock()
				ce.calls = append(ce.calls, tool)
				ce.args = append(ce.args, args)
				ce.mu.Unlock()
				return handler(args), nil
			})
	}
	ce.srv = srv
	return ce
}

func (ce *cuaEngine) argsFor(t *testing.T, tool string) map[string]any {
	t.Helper()
	ce.mu.Lock()
	defer ce.mu.Unlock()
	for i, c := range ce.calls {
		if c == tool {
			return ce.args[i]
		}
	}
	t.Fatalf("no %s call; calls = %v", tool, ce.calls)
	return nil
}

func (ce *cuaEngine) saw(tool string) int {
	ce.mu.Lock()
	defer ce.mu.Unlock()
	n := 0
	for _, c := range ce.calls {
		if c == tool {
			n++
		}
	}
	return n
}

func okResult(text string, structured map[string]any, content ...mcp.Content) *mcp.CallToolResult {
	res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
	res.Content = append(res.Content, content...)
	res.StructuredContent = structured
	return res
}

// newCuaSession installs a scripted-engine host and returns a fresh session
// bound to it. supported=false keeps the production Linux gate (calls
// refuse); the ungated rows pass true.
func newCuaSession(t *testing.T, supported bool, handlers map[string]func(args map[string]any) *mcp.CallToolResult) (*Session, *cuaEngine) {
	t.Helper()
	ce := newCuaEngine(handlers)
	gate := supported
	host := cuarouter.NewHost(cuarouter.HostOptions{
		LocalEngine: func() (*mcp.Server, func() error, error) {
			return ce.srv, func() error { return nil }, nil
		},
		Supported: &gate,
	})
	t.Cleanup(host.Close)
	SetCuaHost(host)
	t.Cleanup(func() { SetCuaHost(nil) })
	sess, err := NewSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess, ce
}

func TestCuaGlobal_AbsentWithoutHost(t *testing.T) {
	SetCuaHost(nil)
	sess, err := NewSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	out, _, err := sess.Execute(context.Background(), `console.log(typeof cua);`, "", nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "undefined" {
		t.Fatalf("typeof cua = %q, want undefined without an injected host", out)
	}
}

// The gate arm on the repl surface: a host whose wiring has no real backend
// installs the global but refuses connect with the coded error.
func TestCuaGlobal_PlatformGate(t *testing.T) {
	sess, ce := newCuaSession(t, false, map[string]func(args map[string]any) *mcp.CallToolResult{})
	out, _, err := sess.Execute(context.Background(), `
		const kind = typeof cua;
		try { cua.connect(); console.log("opened"); }
		catch (e) { console.log("ERR:", e.message); }
	`, "", nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "DESKTOP_UNREACHABLE: local cua unsupported on this platform") {
		t.Fatalf("output = %q, want the platform gate refusal", out)
	}
	if ce.saw("list_apps") != 0 {
		t.Fatal("a gated call must not reach the engine")
	}
}

// The connect handle, a vision PNG into the evidence queue, and the coded
// rejection text a caught rejection carries.
func TestCuaGlobal_ConnectVisionRejection(t *testing.T) {
	png := cuaTestPNG(4, 3)
	sess, ce := newCuaSession(t, true, map[string]func(args map[string]any) *mcp.CallToolResult{
		"list_apps": func(args map[string]any) *mcp.CallToolResult {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "boom"}},
				IsError: true,
			}
		},
		"get_desktop_state": func(args map[string]any) *mcp.CallToolResult {
			// The engine's blocks carry base64 text (the MCP wire format).
			return okResult("desktop screenshot 4x3 px", nil,
				&mcp.ImageContent{Data: []byte(base64.StdEncoding.EncodeToString(png)), MIMEType: "image/png"})
		},
	})
	out, evidence, err := sess.Execute(context.Background(), `
		const d = cua.connect();
		console.log("HANDLE " + JSON.stringify({name: d.name, status: d.status, host: d.host}));
		try { d.apps(); }
		catch (e) { console.log("ERR " + e.message); }
		d.vision();
		console.log("VISION ok");
	`, "", nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"name":"local"`) || !strings.Contains(out, `"status":"connected"`) ||
		!strings.Contains(out, `"host":"in-process"`) {
		t.Fatalf("handle = %q", out)
	}
	if !strings.Contains(out, "ERR DRIVER_ERROR: boom") {
		t.Fatalf("the rejection text = %q", out)
	}
	if !strings.Contains(out, "VISION ok") {
		t.Fatalf("vision did not complete: %q", out)
	}
	if len(evidence) != 1 || evidence[0].MIME != "image/png" || evidence[0].Path != "" {
		t.Fatalf("evidence = %+v, want one inline PNG", evidence)
	}
	got, err := base64.StdEncoding.DecodeString(evidence[0].Data)
	if err != nil || !bytes.Equal(got, png) {
		t.Fatalf("evidence bytes differ from the engine's PNG (err %v)", err)
	}
	if ce.saw("get_desktop_state") != 1 {
		t.Fatalf("get_desktop_state saw %d calls", ce.saw("get_desktop_state"))
	}
}

// The observation state persists across Executes on one session: tree() in
// one Execute binds the window; the next Execute's click sends the bound
// token and revision.
func TestCuaGlobal_CrossExecuteBinding(t *testing.T) {
	sess, ce := newCuaSession(t, true, map[string]func(args map[string]any) *mcp.CallToolResult{
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			if args["pid"] != float64(7) || args["window_id"] != float64(9) || args["include_screenshot"] != false {
				return okResult("unexpected args", map[string]any{})
			}
			return okResult("window_id=9 pid=7 elements=2 snapshot_id=s00000001 ui_tree_revision=3\n\n- [0] Edit\n- [1] Button",
				map[string]any{"snapshot_id": "s00000001", "ui_tree_revision": float64(3), "window_title": "T"})
		},
		"click": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ click", nil)
		},
	})
	if _, _, err := sess.Execute(context.Background(), `
		const d = cua.connect();
		const w = d.window(7, 9);
		const text = w.tree();
		console.log("TREE " + text.split("\n")[0]);
		globalThis.w = w;
	`, "", nil, 0, nil); err != nil {
		t.Fatal(err)
	}
	out, _, err := sess.Execute(context.Background(), `
		const res = globalThis.w.click(1);
		console.log("CLICK " + res);
	`, "", nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "CLICK ✅ click") {
		t.Fatalf("click result = %q", out)
	}
	a := ce.argsFor(t, "click")
	if a["element_token"] != "s00000001:1" || a["ui_tree_revision"] != float64(3) ||
		a["pid"] != float64(7) || a["window_id"] != float64(9) {
		t.Fatalf("click args = %#v, want the cross-Execute binding", a)
	}
}

// A plain-JS setTimeout sleep between two cua calls must not strand the
// post-sleep continuation. The surface is fully synchronous now, so the
// worker/settle race that once returned partial output (live 2026-12-08:
// launchTestapp's 5×2s windows() retry returned "PID ...\n" without the WID
// line) is structurally gone — this row keeps pinning the timer-driven
// continuation path itself: an await on a plain promise must still resume
// into more blocking calls and print.
func TestCuaGlobal_ContinuationAfterPlainSleepResumes(t *testing.T) {
	sess, ce := newCuaSession(t, true, map[string]func(args map[string]any) *mcp.CallToolResult{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			return okResult("", map[string]any{"windows": []any{
				map[string]any{"app_name": "t", "pid": 42, "title": "w", "window_id": 7, "is_on_screen": true},
			}})
		},
	})
	out, _, err := sess.Execute(context.Background(), `
		const d = cua.connect();
		const r1 = d.windows();
		if (!Array.isArray(r1) || r1.length !== 1 || r1[0].pid !== 42) {
			throw new Error("first windows: " + JSON.stringify(r1));
		}
		await new Promise(r => setTimeout(r, 50));
		const r2 = d.windows();
		if (!Array.isArray(r2) || r2.length !== 1 || r2[0].pid !== 42) {
			throw new Error("second windows: " + JSON.stringify(r2));
		}
		console.log("RESUMED " + r2.length);
	`, "", nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "RESUMED 1") {
		t.Fatalf("output = %q, want the post-sleep continuation to settle and print", out)
	}
	if n := ce.saw("list_windows"); n != 2 {
		t.Fatalf("list_windows calls = %d, want one before and one after the sleep", n)
	}
}

// Interrupt() while a cua call is parked must surface in the output like any
// other interrupt and leave the session usable. A caller-driven interrupt
// (the terminate shape, no ctx error) landing while the blocking native runs
// is reported by the native's post-call probe AND unwinds the source at the
// next JS step — both land in the output as "[JS Error] interrupted"
// (information-preserving duplication, the same throw-plus-marker shape the
// budget case pins). What must never happen: "[JS fatal]" from a broken
// unwind, or empty output (run 20261208-150000 class).
func TestCuaGlobal_InterruptDuringInFlightCallSettlesCleanly(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	sess, ce := newCuaSession(t, true, map[string]func(args map[string]any) *mcp.CallToolResult{
		"get_desktop_state": func(args map[string]any) *mcp.CallToolResult {
			close(entered)
			<-release
			return okResult("desktop shot", nil)
		},
	})
	done := make(chan string, 1)
	go func() {
		out, _, _ := sess.Execute(context.Background(), `
			const d = cua.connect();
			d.vision();
			console.log("VISION ok");
		`, "", nil, 0, nil)
		done <- out
	}()
	<-entered
	// The interrupt is pending BEFORE the call can possibly return, so the
	// probe sees it deterministically — no scheduling race in the red light.
	sess.Interrupt()
	close(release)
	var out string
	select {
	case out = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Execute did not return after Interrupt + release")
	}
	if !strings.Contains(out, "[JS Error] interrupted") {
		t.Fatalf("output = %q, want the interrupt surfaced as [JS Error]", out)
	}
	if strings.Contains(out, "[JS fatal]") {
		t.Fatalf("the settle boundary exploded into Execute's recover: %q", out)
	}
	alive, _, err := sess.Execute(context.Background(), `console.log("ALIVE");`, "", nil, 0, nil)
	if err != nil {
		t.Fatalf("session unusable after an interrupt during an in-flight call: %v (out %q)", err, out)
	}
	if !strings.Contains(alive, "ALIVE") {
		t.Fatalf("follow-up Execute output = %q, want the session alive", alive)
	}
	if ce.saw("get_desktop_state") != 1 {
		t.Fatalf("get_desktop_state saw %d calls, want exactly the interrupted one", ce.saw("get_desktop_state"))
	}
}

// The Execute budget expiring while a cua call is parked must surface in the
// output. A blocking native holds the loop until its call returns, so
// Execute returns only after the deadline — and the interrupt must leave
// "[JS Error] execution timeout" for the caller (the settle-era second
// report is gone with the keep-alive: the marker stays single).
func TestCuaGlobal_ExecuteTimeoutDuringInFlightCallSurfaces(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	sess, _ := newCuaSession(t, true, map[string]func(args map[string]any) *mcp.CallToolResult{
		"get_desktop_state": func(args map[string]any) *mcp.CallToolResult {
			close(entered)
			<-release
			return okResult("desktop shot", nil)
		},
	})
	out, _, err := sess.Execute(context.Background(), `
		const d = cua.connect();
		d.vision();
		console.log("VISION ok");
	`, "", nil, 80, nil)
	close(release)
	if err != nil {
		t.Fatalf("Execute error = %v, want nil (the timeout reports in the output)", err)
	}
	if !strings.Contains(out, "execution timeout") {
		t.Fatalf("output = %q, want the timeout surfaced", out)
	}
	if strings.Contains(out, "VISION ok") {
		t.Fatalf("output = %q, want no completion verdict past the timeout", out)
	}
	alive, _, err := sess.Execute(context.Background(), `console.log("ALIVE");`, "", nil, 0, nil)
	if err != nil {
		t.Fatalf("session unusable after a surfaced timeout: %v", err)
	}
	if !strings.Contains(alive, "ALIVE") {
		t.Fatalf("follow-up Execute output = %q, want the session alive", alive)
	}
}

// TestCuaSettleBoundaryBudgetMarkers pins the budget-interrupt markers
// through a real cua call blocked in the engine: the Execute budget's
// interrupt lands mid-call, the ctx-cancelled call answers ACTION_UNCERTAIN,
// and Execute must surface the timeout/cancel verdict — never empty output
// (run 20261208-150000: the rest of the flow came back an empty string after
// exactly this). Budget/cancel verdicts stay single-marker (Session's own
// ctx-derived marker; see also the timer-context row for the caller-driven
// shape).
func TestCuaSettleBoundaryBudgetMarkers(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	sess, _ := newCuaSession(t, true, map[string]func(args map[string]any) *mcp.CallToolResult{
		"list_apps": func(args map[string]any) *mcp.CallToolResult {
			close(entered)
			<-release
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "✅ apps"}},
			}
		},
	})
	// Deadline branch: the budget dies while the call is blocked. The
	// ctx-cancelled call answers ACTION_UNCERTAIN, but its coded throw never
	// reaches the output: the pending budget interrupt fires at the next JS
	// step, before the catch body can run — the verdict stays single-marker
	// (Session's own ctx-derived marker), and the buffered output must ride
	// along.
	output, _, err := sess.Execute(context.Background(),
		`console.log("partial"); const d = cua.connect(); d.apps();`,
		"", nil, 300, nil)
	close(release)
	if err != nil {
		t.Fatalf("deadline execute returned error: %v", err)
	}
	// Exact equality: the buffered page plus exactly one marker — the
	// budget interrupt stays single-marker (no second report from the
	// settle probe, which only fires on a caller-driven ctx).
	if want := "partial\n\n[JS Error] execution timeout"; output != want {
		t.Fatalf("deadline output = %q, want exactly %q", output, want)
	}

	// Cancel branch: the caller's ctx dies mid-call (budget far away).
	entered2 := make(chan struct{})
	release2 := make(chan struct{})
	sess2, _ := newCuaSession(t, true, map[string]func(args map[string]any) *mcp.CallToolResult{
		"list_apps": func(args map[string]any) *mcp.CallToolResult {
			close(entered2)
			<-release2
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "✅ apps"}},
			}
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-entered2
		cancel()
	}()
	output, _, err = sess2.Execute(ctx,
		`const d = cua.connect(); d.apps();`,
		"", nil, 10000, nil)
	close(release2)
	if err != nil {
		t.Fatalf("canceled execute returned error: %v", err)
	}
	if !strings.Contains(output, "[JS Error] context canceled") {
		t.Fatalf("canceled output = %q, want the canceled marker", output)
	}
}

// TestCuaGlobal_ExpectVerdict pins the JS-side expect verdict mapping
// end-to-end: an expired expectation throws EXPECT_TIMEOUT carrying the
// engine's reason, a match returns the rows. The engine-side waiting itself
// is pinned by the pkg/cua/engine expect tests — together they cover the
// whole path.
func TestCuaGlobal_ExpectVerdict(t *testing.T) {
	calls := 0
	sess, ce := newCuaSession(t, true, map[string]func(args map[string]any) *mcp.CallToolResult{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			calls++
			if calls == 1 {
				return okResult("", map[string]any{"windows": []any{},
					"expect_matched":   false,
					"expect_reason":    `no match for "w" within 3s`,
					"expect_waited_ms": float64(3000)})
			}
			return okResult("", map[string]any{"windows": []any{
				map[string]any{"app_name": "t", "pid": 42, "title": "w", "window_id": 7, "is_on_screen": true},
			}, "expect_matched": true, "expect_waited_ms": float64(20)})
		},
	})
	out, _, err := sess.Execute(context.Background(), `
		const d = cua.connect();
		let threw = null;
		try { d.windows({expect: "w"}); }
		catch (e) { threw = e.message; }
		if (threw === null) throw new Error("the expired expectation did not throw");
		if (!threw.includes("EXPECT_TIMEOUT") || !threw.includes("no match for")) {
			throw new Error("wrong throw: " + threw);
		}
		const rows = d.windows({expect: "w"});
		if (!Array.isArray(rows) || rows.length !== 1 || rows[0].pid !== 42 || rows[0].title !== "w") {
			throw new Error("matched rows: " + JSON.stringify(rows));
		}
		console.log("VERDICT ok");
	`, "", nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "VERDICT ok") {
		t.Fatalf("output = %q", out)
	}
	if n := ce.saw("list_windows"); n != 2 {
		t.Fatalf("list_windows = %d calls, want the expiry and the match", n)
	}
}

// TestCuaGlobal_TimerContextInterruptSurfaces is the run-20261208-150000
// class end-to-end: a caller-driven interrupt (Session.Interrupt — the
// terminate shape, no ctx error) landing while a TIMER-CALLBACK cua call is
// in flight must surface "[JS Error] interrupted" in the output. The timer
// callback's frames discard the InterruptedError at the eventloop's callback
// boundary (fn's error return is dropped), so the native's post-call
// reportInterrupt probe is the only witness; without it the run returns
// output with no marker and the flow keeps running blindly.
func TestCuaGlobal_TimerContextInterruptSurfaces(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	sess, ce := newCuaSession(t, true, map[string]func(args map[string]any) *mcp.CallToolResult{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			close(entered)
			<-release
			return okResult("", map[string]any{"windows": []any{
				map[string]any{"app_name": "t", "pid": 42, "title": "w", "window_id": 7, "is_on_screen": true},
			}})
		},
	})
	done := make(chan string, 1)
	go func() {
		out, _, _ := sess.Execute(context.Background(), `
			setTimeout(() => {
				const d = cua.connect();
				globalThis.rows = d.windows();
			}, 20);
		`, "", nil, 0, nil)
		done <- out
	}()
	<-entered
	sess.Interrupt()
	close(release)
	select {
	case out := <-done:
		if !strings.Contains(out, "[JS Error]") || !strings.Contains(out, "interrupted") {
			t.Fatalf("output = %q, want the probe's interrupt marker", out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Execute never returned after Interrupt + release")
	}
	alive, _, err := sess.Execute(context.Background(), `console.log("ALIVE");`, "", nil, 0, nil)
	if err != nil || !strings.Contains(alive, "ALIVE") {
		t.Fatalf("session unusable after the timer-context interrupt: %v (%q)", err, alive)
	}
	if n := ce.saw("list_windows"); n != 1 {
		t.Fatalf("list_windows saw %d calls, want exactly the interrupted one", n)
	}
}
