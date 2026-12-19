package router

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dop251/goja"
	"github.com/liuy/gbot/pkg/cua/engine"
	"github.com/liuy/gbot/pkg/tool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// hostfunc_test.go runs the cua global's behaviour table against a scripted
// in-memory engine (the production dial path: dialInProcess over
// mcp.NewInMemoryTransports). Assertions are about the observable surface:
// the args the engine receives and the values/rejections the model sees.

// engineToolNames is the 17-tool engine surface the host functions address.
var engineToolNames = []string{
	"list_apps", "list_windows", "get_window_state", "get_desktop_state",
	"stop_app", "bring_to_front", "zoom", "click", "type_text", "press_key",
	"hotkey", "set_value", "scroll", "drag",
	"get_cursor_position", "get_screen_size", "start_app",
}

// testPNG returns a small opaque PNG for the vision/zoom rows.
func testPNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.NRGBA{R: 1, G: 2, B: 3, A: 0xff})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// ── result builders ──────────────────────────────────────────────────────────

func okResult(text string, structured map[string]any, content ...mcp.Content) *mcp.CallToolResult {
	res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
	res.Content = append(res.Content, content...)
	res.StructuredContent = structured
	return res
}

func errResult(text string) *mcp.CallToolResult {
	res := &mcp.CallToolResult{}
	res.SetError(errors.New(text))
	return res
}

func imageContent(png []byte) *mcp.ImageContent {
	return &mcp.ImageContent{Data: png, MIMEType: "image/png"}
}

// ── scripted engine ──────────────────────────────────────────────────────────

type handlerFunc func(args map[string]any) *mcp.CallToolResult

// scriptedEngine serves the 14 engine tools over the in-memory transports.
// An unscripted tool answers isError, so a test that drives a tool it did
// not script fails loudly instead of passing on a default.
type scriptedEngine struct {
	mu       sync.Mutex
	calls    []string
	args     []map[string]any
	handlers map[string]handlerFunc
	srv      *mcp.Server
}

func newScriptedEngine(handlers map[string]handlerFunc) *scriptedEngine {
	se := &scriptedEngine{handlers: handlers}
	srv := mcp.NewServer(&mcp.Implementation{Name: "scripted-cua", Version: "7.7.7"}, nil)
	for _, name := range engineToolNames {
		tool := name
		se := se
		srv.AddTool(&mcp.Tool{Name: tool, InputSchema: json.RawMessage(`{"type":"object"}`)},
			func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				args := map[string]any{}
				if len(req.Params.Arguments) != 0 {
					_ = json.Unmarshal(req.Params.Arguments, &args)
				}
				se.mu.Lock()
				se.calls = append(se.calls, tool)
				se.args = append(se.args, args)
				h := se.handlers[tool]
				se.mu.Unlock()
				if h == nil {
					return errResult("unexpected tool " + tool), nil
				}
				return h(args), nil
			})
	}
	se.srv = srv
	return se
}

func (se *scriptedEngine) saw(tool string) int {
	se.mu.Lock()
	defer se.mu.Unlock()
	n := 0
	for _, c := range se.calls {
		if c == tool {
			n++
		}
	}
	return n
}

// argsFor returns the n-th recorded call's args for `tool` (0-based among
// that tool's calls).
func (se *scriptedEngine) argsFor(t *testing.T, tool string, n int) map[string]any {
	t.Helper()
	se.mu.Lock()
	defer se.mu.Unlock()
	k := 0
	for i, c := range se.calls {
		if c == tool {
			if k == n {
				return se.args[i]
			}
			k++
		}
	}
	t.Fatalf("no %s call #%d; calls = %v", tool, n, se.calls)
	return nil
}

// ── the goja harness ─────────────────────────────────────────────────────────

// sunkImageT is one image the fake evidence queue received.
type sunkImageT struct{ mime, data string }

type recordingSink struct {
	mu   sync.Mutex
	sunk []sunkImageT
}

func (s *recordingSink) AddImage(mime, dataB64 string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sunk = append(s.sunk, sunkImageT{mime, dataB64})
}

func (s *recordingSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sunk)
}

// cuaTest is one installed scope over a scripted engine.
type cuaTest struct {
	t      *testing.T
	vm     *goja.Runtime
	sink   *recordingSink
	host   *Host
	engine *scriptedEngine
}

func newCuaTest(t *testing.T, handlers map[string]handlerFunc) *cuaTest {
	t.Helper()
	ct := &cuaTest{t: t, engine: newScriptedEngine(handlers)}
	ct.host = NewHost(HostOptions{LocalEngine: func() (*mcp.Server, func() error, error) {
		return ct.engine.srv, func() error { return nil }, nil
	}})
	t.Cleanup(ct.host.Close)
	ct.vm = goja.New()
	ct.sink = &recordingSink{}
	ctx := tool.WithImageSink(context.Background(), ct.sink)
	ct.host.Install(ct.vm, func() context.Context { return ctx }, nil)
	return ct
}

// runRaw runs statements as a plain (synchronous) JS function and hands back
// the raw goja error — the interrupt test asserts its concrete type.
func (ct *cuaTest) runRaw(body string) (goja.Value, error) {
	return ct.vm.RunString("(function(){ " + body + " })()")
}

// run evaluates `code` (an expression): its value, or the thrown error's
// e.message ("" when nothing threw). The sync surface has no promises — a
// pending promise escaping is a bug and fails the test.
func (ct *cuaTest) run(code string) (any, string) {
	return ct.runBody("return (" + code + ");")
}

func (ct *cuaTest) runBody(body string) (any, string) {
	v, err := ct.runRaw(`try {` + body + `} catch (e) { return {__cua_thrown: true, __cua_message: String(e && e.message !== undefined ? e.message : e)}; }`)
	if err != nil {
		if _, interrupted := err.(*goja.InterruptedError); interrupted {
			ct.t.Fatalf("unexpected VM interrupt in %q: %v", body, err)
		}
		ct.t.Fatalf("js: %v", err)
	}
	if m, ok := v.Export().(map[string]any); ok && m["__cua_thrown"] == true {
		msg, _ := m["__cua_message"].(string)
		return nil, msg
	}
	if _, ok := v.Export().(*goja.Promise); ok {
		ct.t.Fatalf("a pending promise escaped the sync surface: %q", body)
	}
	return v.Export(), ""
}

// mustMap asserts the resolved value is an object and returns it.
func mustMap(t *testing.T, v any, what string) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s = %T (%v), want an object", what, v, v)
	}
	return m
}

// expectRejection fails the test unless the rejection names want.
func expectRejection(t *testing.T, _, rejection, want string) {
	t.Helper()
	if !strings.Contains(rejection, want) {
		t.Fatalf("rejection = %q, want containing %q", rejection, want)
	}
}

// canned handlers shared by several tests.

func treeStructured() map[string]any {
	return map[string]any{
		"snapshot_id": "s00000001", "ui_tree_revision": float64(3), "window_title": "T",
	}
}

func windowRow() map[string]any {
	return map[string]any{
		"window_id": float64(9), "pid": float64(7), "app_name": "App.exe", "title": "T",
		"bounds": map[string]any{"x": 1, "y": 2, "width": 3, "height": 4},
		"layer":  float64(0), "z_index": float64(0), "is_on_screen": true, "minimized": false,
	}
}

// ── connect ──────────────────────────────────────────────────────────────────

// The default gate must track the platform: closed wherever the engine's
// real backend wiring does not exist (pinned against retuning the var
// literal — the tests that need it open override it explicitly).
func TestPlatformGateDefaultTracksGOOS(t *testing.T) {
	if runtime.GOOS == "windows" {
		if !platformSupportsLocal {
			t.Fatal("the default gate must be open on windows")
		}
		return
	}
	if platformSupportsLocal {
		t.Fatalf("the default gate must be closed on %s", runtime.GOOS)
	}
}

// NewHost threads its Options into the router it builds: a custom
// ConnectTimeout must reach the dial path, not be silently defaulted.
func TestNewHostThreadsOptions(t *testing.T) {
	h := NewHost(HostOptions{ConnectTimeout: 3 * time.Second})
	t.Cleanup(h.Close)
	if h.r.opts.ConnectTimeout != 3*time.Second {
		t.Fatalf("NewHost ConnectTimeout = %v, want the configured 3s", h.r.opts.ConnectTimeout)
	}
}

// connect() with no argument binds the machine's own desktop: the dial is
// eager (no tool call rides it), the handle carries the local identity, and
// a second connect hands back the same object.
func TestCuaConnectLocal(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"list_apps": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ apps", map[string]any{"apps": []any{}})
		},
	})

	h, rej := ct.runBody(`
		const a = cua.connect();
		const b = cua.connect();
		return {same: a === b, name: a.name, status: a.status, host: a.host};
	`)
	if rej != "" {
		t.Fatalf("connect rejected: %s", rej)
	}
	m := mustMap(t, h, "handle")
	if m["same"] != true || m["name"] != "local" || m["status"] != "connected" || m["host"] != LocalHost {
		t.Fatalf("handle = %#v, want {same local connected in-process}", m)
	}
	if ct.engine.saw("list_apps") != 0 {
		t.Fatal("connect itself must not call a tool")
	}

	// The handle the dial produced drives tools.
	apps, rej := ct.runBody(`const d = cua.connect(); return d.apps();`)
	if rej != "" {
		t.Fatalf("apps rejected: %s", rej)
	}
	if list, ok := apps.([]any); !ok || len(list) != 0 {
		t.Fatalf("apps = %#v", apps)
	}
}

// On a host without the windows backend the local connect is the coded
// DESKTOP_UNREACHABLE: local cua unsupported on this platform. A remote
// connect(url) is a pure client dial — it is not gated.
func TestCuaPlatformGate(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = false
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{})

	_, rej := ct.run(`cua.connect()`)
	expectRejection(t, "connect", rej, "DESKTOP_UNREACHABLE: local cua unsupported on this platform")

	// The handle surface downstream of a gated connect gates the same way.
	ct2 := newCuaTest(t, map[string]handlerFunc{})
	_, rej = ct2.run(`(function(){ const d = cua.connect(); d.apps(); })()`)
	expectRejection(t, "apps", rej, "DESKTOP_UNREACHABLE: local cua unsupported on this platform")
	if ct2.engine.saw("list_apps") != 0 {
		t.Fatal("a gated call must not reach the engine")
	}

	// The HostOptions.Supported override pins the gate at construction: a
	// host built with Supported=false refuses even where the platform
	// default would allow it...
	off := false
	gated := NewHost(HostOptions{Supported: &off})
	t.Cleanup(gated.Close)
	vm := goja.New()
	gated.Install(vm, func() context.Context { return context.Background() }, nil)
	ct3 := &cuaTest{t: t, vm: vm, host: gated}
	_, rej = ct3.run(`cua.connect()`)
	expectRejection(t, "overridden gate", rej, "DESKTOP_UNREACHABLE: local cua unsupported on this platform")

	// ...and the override also OPENS the gate where the platform default is
	// closed: the field must be read, not just accepted.
	on := true
	open := NewHost(HostOptions{
		Supported: &on,
		LocalEngine: func() (*mcp.Server, func() error, error) {
			return ct.engine.srv, func() error { return nil }, nil
		},
	})
	t.Cleanup(open.Close)
	vm2 := goja.New()
	open.Install(vm2, func() context.Context { return context.Background() }, nil)
	ct4 := &cuaTest{t: t, vm: vm2, host: open}
	out, rej := ct4.run(`cua.connect()`)
	if rej != "" {
		t.Fatalf("Supported-override connect rejected: %s", rej)
	}
	m := mustMap(t, out, "supported-override handle")
	if m["status"] != "connected" {
		t.Fatalf("Supported-override handle = %#v", m)
	}

	// The gate arms only the local binding: a remote connect(url) on the
	// same gated platform succeeds — the remote dial is a pure MCP client
	// with no platform dependency.
	t.Run("remote dial is ungated", func(t *testing.T) {
		handler := engine.HTTPHandler(ct.engine.srv)
		mux := http.NewServeMux()
		mux.Handle("POST /cua", handler)
		mux.Handle("DELETE /cua", handler)
		ts := httptest.NewServer(mux)
		t.Cleanup(ts.Close)
		out, rej := ct.run(fmt.Sprintf(`cua.connect(%q)`, ts.URL))
		if rej != "" {
			t.Fatalf("gated-platform remote connect rejected: %s", rej)
		}
		m := mustMap(t, out, "remote handle")
		if m["status"] != "connected" || m["name"] != ts.Listener.Addr().String() || m["host"] != ts.URL+"/cua" {
			t.Fatalf("remote handle identity = %#v, want status connected name %q host %q",
				m, ts.Listener.Addr().String(), ts.URL+"/cua")
		}
	})
}

// connect's url argument validates before any dial: a non-http(s) or
// hostless argument is the coded invalid_arguments rejection.
func TestCuaConnectURLValidation(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{})

	for _, bad := range []string{"notaurl", "ftp://box:9000", "http://"} {
		_, rej := ct.run(fmt.Sprintf(`cua.connect(%q)`, bad))
		if !strings.Contains(rej, "invalid_arguments: connect(url) needs an http(s) URL with a host") {
			t.Fatalf("connect(%q) rejection = %q, want the invalid_arguments code", bad, rej)
		}
	}
	if ct.engine.saw("list_apps") != 0 {
		t.Fatal("a rejected connect must not reach the engine")
	}
}

// remoteDesktop normalizes the url's path: a trailing "/" on an explicit
// path is trimmed — the engine mounts the exact route, and a verbatim
// "/cua/" would 404 the dial into a misleading DESKTOP_UNREACHABLE — while
// the root still lands on the daemon's fixed /cua mount.
func TestRemoteDesktopPath(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"http://box:9000/cua/", "http://box:9000/cua"},
		{"http://box:9000/cua", "http://box:9000/cua"},
		{"http://box:9000", "http://box:9000/cua"},
		{"http://box:9000/", "http://box:9000/cua"},
		{"https://box:9000/sub/", "https://box:9000/sub"},
	} {
		d, err := remoteDesktop(tc.raw)
		if err != nil {
			t.Fatalf("remoteDesktop(%q): %v", tc.raw, err)
		}
		if d.Name != "box:9000" || d.Host != tc.want {
			t.Fatalf("remoteDesktop(%q) = name %q host %q, want name box:9000 host %q", tc.raw, d.Name, d.Host, tc.want)
		}
	}
}

// connect(url) binds a remote streamable-HTTP endpoint: the url's host
// names the handle, the path defaults to the daemon's /cua mount, and the
// tools run through the real HTTP transport (engine.HTTPHandler, the
// production mount recipe).
func TestCuaConnectRemoteHTTP(t *testing.T) {
	ct := newCuaTest(t, map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Found 1 window(s).", map[string]any{"windows": []any{windowRow()}})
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
		const wins = d.windows();
		return {name: d.name, host: d.host, n: wins.length, first: wins[0]};
	`, ts.URL))
	if rej != "" {
		t.Fatalf("remote connect/windows rejected: %s", rej)
	}
	m := mustMap(t, out, "remote flow")
	if m["name"] != ts.Listener.Addr().String() || m["host"] != ts.URL+"/cua" {
		t.Fatalf("remote handle identity = %#v, want name %q host %q", m, ts.Listener.Addr().String(), ts.URL+"/cua")
	}
	if n, _ := toFloat(m["n"]); n != 1 {
		t.Fatalf("remote windows = %#v", m["n"])
	}
	row := mustMap(t, m["first"], "remote windows[0]")
	if row["app"] != "App.exe" || row["pid"] != float64(7) {
		t.Fatalf("remote window row = %#v", row)
	}
}

// ── discovery ────────────────────────────────────────────────────────────────

func TestCuaApps(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"list_apps": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Found 1 app(s).", map[string]any{
				"apps": []any{map[string]any{"pid": float64(7), "name": "App", "running": true}},
			})
		},
	})
	apps, rej := ct.runBody(`const d = cua.connect(); return d.apps();`)
	if rej != "" {
		t.Fatalf("apps rejected: %s", rej)
	}
	list, ok := apps.([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("apps = %#v", apps)
	}
	if got := mustMap(t, list[0], "apps[0]")["name"]; got != "App" {
		t.Fatalf("apps[0].name = %#v", got)
	}
}

func TestCuaWindows(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	handlers := map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			if args["on_screen_only"] != false {
				return errResult("expected on_screen_only:false")
			}
			// expect_matched:false without a sent expectation is inert data:
			// only a caller-armed expect turns it into the EXPECT_TIMEOUT
			// verdict (TestCuaExpectPassthrough row (c)).
			return okResult("✅ Found 1 window(s).", map[string]any{
				"windows": []any{windowRow()}, "expect_matched": false,
				"expect_reason": "no match", "expect_waited_ms": float64(7),
			})
		},
	}
	ct := newCuaTest(t, handlers)
	wins, rej := ct.runBody(`const d = cua.connect(); return d.windows();`)
	if rej != "" {
		t.Fatalf("windows rejected: %s", rej)
	}
	list, ok := wins.([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("windows = %#v", wins)
	}
	row := mustMap(t, list[0], "windows[0]")
	// The sugar shape: app/pid/title/window_id/on_screen/minimized/z_index/bounds.
	if row["app"] != "App.exe" || row["pid"] != float64(7) || row["title"] != "T" ||
		row["window_id"] != float64(9) || row["on_screen"] != true ||
		row["minimized"] != false || row["z_index"] != float64(0) {
		t.Fatalf("window row = %#v", row)
	}
	bounds, ok := row["bounds"].(map[string]any)
	if !ok || bounds["x"] != float64(1) || bounds["width"] != float64(3) {
		t.Fatalf("window row bounds = %#v", row["bounds"])
	}
	if _, has := row["app_name"]; has {
		t.Fatalf("the raw engine key leaked: %#v", row)
	}

	// A non-map row is skipped, not fatal.
	ct3 := newCuaTest(t, map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅", map[string]any{"windows": []any{"junk", windowRow()}})
		},
	})
	wins2, rej := ct3.runBody(`const d = cua.connect(); return d.windows();`)
	if rej != "" {
		t.Fatalf("windows with a junk row rejected: %s", rej)
	}
	if list, ok := wins2.([]any); !ok || len(list) != 1 {
		t.Fatalf("windows after skipping junk = %#v", wins2)
	}

	// A payload without structured windows is a DRIVER_ERROR.
	ct2 := newCuaTest(t, map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			return okResult("text only", nil)
		},
	})
	_, rej = ct2.runBody(`const d = cua.connect(); return d.windows();`)
	expectRejection(t, "windows no structured", rej, "DRIVER_ERROR: list_windows returned no structured windows")
}

// ── launch ───────────────────────────────────────────────────────────────────

func TestCuaLaunch(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	verdict := map[string]any{
		"ok": true, "pid": float64(42), "name": "notepad", "running": true, "active": false,
		"windows": []any{map[string]any{
			"window_id": float64(9), "pid": float64(42), "app_name": "notepad.exe", "title": "T",
			"is_on_screen": true, "minimized": false, "z_index": float64(1),
			"bounds": map[string]any{"x": float64(0), "y": float64(0), "width": float64(100), "height": float64(50)},
		}},
	}
	ct := newCuaTest(t, map[string]handlerFunc{
		"start_app": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Launched notepad (pid 42) in background.", verdict)
		},
	})

	out, rej := ct.runBody(`
		const d = cua.connect();
		const r = d.start("notepad");
		return {r};
	`)
	if rej != "" {
		t.Fatalf("launch rejected: %s", rej)
	}
	r := mustMap(t, mustMap(t, out, "launch")["r"], "verdict")
	if r["ok"] != true || r["pid"] != float64(42) || r["name"] != "notepad" {
		t.Fatalf("verdict = %#v", r)
	}
	wins, ok := r["windows"].([]any)
	if !ok || len(wins) != 1 || mustMap(t, wins[0], "windows[0]")["window_id"] != float64(9) {
		t.Fatalf("verdict windows = %#v", r["windows"])
	}
	// The verdict rows share the d.windows() sugar projection: the raw
	// is_on_screen/app_name engine fields never leak through.
	row := mustMap(t, wins[0], "windows[0]")
	if row["on_screen"] != true || row["minimized"] != false || row["z_index"] != float64(1) || row["app"] != "notepad.exe" {
		t.Fatalf("verdict row is not the sugar shape: %#v", row)
	}
	if _, has := row["is_on_screen"]; has {
		t.Fatalf("verdict row leaks the raw engine field: %#v", row)
	}
	if _, has := r["reason"]; has {
		t.Fatalf("ok verdict carries no reason: %#v", r)
	}
	// The default launch: name target, and start_app waits for the windows
	// (expect_window false).
	a := ct.engine.argsFor(t, "start_app", 0)
	if a["name"] != "notepad" || a["expect_window"] != false {
		t.Fatalf("default launch args = %#v", a)
	}

	// Target routing: a path-shaped target wins over opts.path, no second
	// target key rides along; aumid/launchPath route by field; the opts ride
	// through. The resolve budget is engine-owned: resolveTimeoutMs is not a
	// knob any more (a stale caller passing it must not forward it), while
	// timeoutMs (not a start_app argument) is dropped instead of rejected by
	// the engine schema.
	_, rej = ct.runBody(`
		const d = cua.connect();
		d.start("C:\\x\\app.exe", {args: ["--flag"], startMinimized: true, expectWindow: false, resolveTimeoutMs: 5000});
		d.start("C:\\x\\app.exe", {path: "C:\\other.exe", aumid: "AUMID", expectWindow: true, timeoutMs: 3000});
		d.start("notepad", {aumid: "A!B"});
		d.start("notepad", {launchPath: "C:\\tools\\np\\notepad.exe --flag"});
		d.start("notepad", {bundleID: "b!x"});
		return 0;
	`)
	if rej != "" {
		t.Fatalf("launch routing rejected: %v", rej)
	}
	launches := 0
	check := func(n int, key string, want any) {
		t.Helper()
		got, has := ct.engine.argsFor(t, "start_app", n)[key]
		if !has || !reflect.DeepEqual(got, want) {
			t.Fatalf("launch %d %s = %#v (%v), want %#v", n, key, got, has, want)
		}
	}
	launches = 1
	check(launches, "path", `C:\x\app.exe`)
	check(launches, "start_minimized", true)
	check(launches, "expect_window", false)
	if _, has := ct.engine.argsFor(t, "start_app", launches)["resolve_timeout_ms"]; has {
		t.Fatalf("launch %d forwards resolve_timeout_ms: the JS knob is retired", launches)
	}
	check(launches, "additional_arguments", []any{"--flag"})
	launches = 2
	check(launches, "path", `C:\x\app.exe`) // the path-shaped target wins over opts.path
	if _, has := ct.engine.argsFor(t, "start_app", launches)["aumid"]; has {
		t.Fatalf("launch %d carries aumid alongside a path target", launches)
	}
	check(launches, "expect_window", true)
	if _, has := ct.engine.argsFor(t, "start_app", launches)["timeout_ms"]; has {
		t.Fatalf("launch %d forwards timeout_ms: start_app's schema has no such argument", launches)
	}
	launches = 3
	check(launches, "aumid", "A!B")
	launches = 4
	check(launches, "launch_path", `C:\tools\np\notepad.exe --flag`)
	launches = 5
	check(launches, "bundle_id", "b!x")
	check(launches, "name", "notepad")

	// A non-path-shaped target with opts.path routes by field.
	_, rej = ct.runBody(`const d = cua.connect(); d.start("notepad", {path: "C:\\p.exe"});`)
	if rej != "" {
		t.Fatalf("opts.path launch rejected: %s", rej)
	}
	a = ct.engine.argsFor(t, "start_app", 6)
	if a["path"] != `C:\p.exe` {
		t.Fatalf("opts.path launch args = %#v", a)
	}

	// An EMPTY args array sends nothing: additional_arguments appears only
	// for a non-empty list (the engine's zero-value semantics differ).
	_, rej = ct.runBody(`const d = cua.connect(); d.start("notepad", {args: []});`)
	if rej != "" {
		t.Fatalf("empty-args launch rejected: %s", rej)
	}
	a = ct.engine.argsFor(t, "start_app", 7)
	if _, has := a["additional_arguments"]; has {
		t.Fatalf("an empty args array forwarded additional_arguments: %#v", a)
	}
	if a["name"] != "notepad" {
		t.Fatalf("empty-args launch lost the name target: %#v", a)
	}

	// A verdict without structured windows normalizes to [].
	ct3 := newCuaTest(t, map[string]handlerFunc{
		"start_app": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅", map[string]any{"ok": true, "pid": float64(1), "name": "x"})
		},
	})
	out3, rej := ct3.runBody(`const d = cua.connect(); return d.start("x");`)
	if rej != "" {
		t.Fatalf("windowless verdict rejected: %s", rej)
	}
	out3m := mustMap(t, out3, "windowless verdict")
	if wins, ok := out3m["windows"].([]any); !ok || len(wins) != 0 {
		t.Fatalf("windowless verdict windows = %#v", out3m["windows"])
	}
	if _, has := out3m["pid_redirected"]; has {
		t.Fatalf("a verdict without a handoff must not carry pid_redirected: %#v", out3m)
	}

	// A stub-handoff verdict surfaces pid_redirected + original_pid: the
	// returned pid is the window owner, not the pid the launch spawned.
	ct4 := newCuaTest(t, map[string]handlerFunc{
		"start_app": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Launched notepad (pid 2860).", map[string]any{
				"ok": true, "pid": float64(2860), "name": "notepad",
				"pid_redirected": true, "original_pid": float64(3640),
				"windows": []any{},
			})
		},
	})
	out4, rej := ct4.runBody(`const d = cua.connect(); return d.start("notepad");`)
	if rej != "" {
		t.Fatalf("handoff verdict rejected: %s", rej)
	}
	r4 := mustMap(t, out4, "handoff verdict")
	if r4["pid_redirected"] != true || r4["original_pid"] != float64(3640) || r4["pid"] != float64(2860) {
		t.Fatalf("handoff verdict = %#v", r4)
	}

	// ok:false verdicts pass the reason through, never throw.
	ct2 := newCuaTest(t, map[string]handlerFunc{
		"start_app": func(args map[string]any) *mcp.CallToolResult {
			return okResult("⚠️ no window", map[string]any{
				"ok": false, "pid": float64(42), "windows": []any{}, "reason": "no window within 20000 ms"})
		},
	})
	out, rej = ct2.runBody(`const d = cua.connect(); return d.start("ghost");`)
	if rej != "" {
		t.Fatalf("miss verdict threw: %s", rej)
	}
	m := mustMap(t, out, "miss verdict")
	if m["ok"] != false || m["reason"] != "no window within 20000 ms" {
		t.Fatalf("miss verdict = %#v", m)
	}
	if wins, ok := m["windows"].([]any); !ok || len(wins) != 0 {
		t.Fatalf("miss verdict windows = %#v", m["windows"])
	}
}

// ── vision / stop ────────────────────────────────────────────────────────────

func TestCuaDesktopVisionSink(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"get_desktop_state": func(args map[string]any) *mcp.CallToolResult {
			return okResult("desktop screenshot 10x10 px", map[string]any{"screenshot_width": float64(10)}, imageContent(testPNG(4, 3)))
		},
	})
	out, rej := ct.runBody(`const d = cua.connect(); return d.vision();`)
	if rej != "" {
		t.Fatalf("vision rejected: %s", rej)
	}
	if out != nil {
		t.Fatalf("vision resolved %#v, want undefined (the image rides the evidence queue)", out)
	}
	if n := ct.sink.count(); n != 1 {
		t.Fatalf("sink received %d images, want the desktop PNG", n)
	}
	img := ct.sink.sunk[0]
	if img.mime != "image/png" {
		t.Fatalf("mime = %q", img.mime)
	}
	// The sunk data is the base64 of a real PNG: an empty payload would
	// enqueue an evidence block that renders as nothing.
	raw, err := base64.StdEncoding.DecodeString(img.data)
	if err != nil || len(raw) == 0 || !bytes.HasPrefix(raw, []byte("\x89PNG")) {
		t.Fatalf("sunk data is not a PNG payload (len %d err %v)", len(raw), err)
	}
}

func TestCuaStop(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"stop_app": func(args map[string]any) *mcp.CallToolResult {
			if args["pid"] != float64(42) {
				return errResult("expected pid 42")
			}
			if _, ok := args["mode"]; ok {
				return errResult(fmt.Sprintf("modeless stop must not carry mode, got %#v", args["mode"]))
			}
			return okResult("✅ Closed pid 42: 1/1 window(s) got WM_CLOSE, exited in 120 ms.", nil)
		},
	})
	out, rej := ct.runBody(`const d = cua.connect(); return d.stop(42);`)
	if rej != "" {
		t.Fatalf("stop rejected: %s", rej)
	}
	if txt, _ := out.(string); txt != "✅ Closed pid 42: 1/1 window(s) got WM_CLOSE, exited in 120 ms." {
		t.Fatalf("stop = %#v, want the verdict text (the action-method convention)", out)
	}
}

func TestCuaStopModePassthrough(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"stop_app": func(args map[string]any) *mcp.CallToolResult {
			if args["pid"] != float64(7) {
				return errResult(fmt.Sprintf("expected pid 7, got %#v", args["pid"]))
			}
			if args["mode"] != "kill" {
				return errResult(fmt.Sprintf("expected mode kill, got %#v", args["mode"]))
			}
			return okResult("✅ Terminated pid 7.", nil)
		},
	})
	out, rej := ct.runBody(`const d = cua.connect(); return d.stop(7, "kill");`)
	if rej != "" {
		t.Fatalf("stop(kill) rejected: %s", rej)
	}
	if txt, _ := out.(string); txt != "✅ Terminated pid 7." {
		t.Fatalf("stop(kill) = %#v, want the verdict text", out)
	}
	if n := ct.engine.saw("stop_app"); n != 1 {
		t.Fatalf("stop_app calls = %d", n)
	}
}

// d.cursor() / d.screenSize() surface the coordinate tools' structured
// payloads verbatim.
func TestCuaDesktopCursorScreenSize(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"get_cursor_position": func(args map[string]any) *mcp.CallToolResult {
			if len(args) != 0 {
				return errResult(fmt.Sprintf("cursor takes no args, got %#v", args))
			}
			return okResult("✅ Cursor at (12, 34)", map[string]any{"x": float64(12), "y": float64(34)})
		},
		"get_screen_size": func(args map[string]any) *mcp.CallToolResult {
			if len(args) != 0 {
				return errResult(fmt.Sprintf("screen_size takes no args, got %#v", args))
			}
			return okResult("✅ Main display: 100x50 pixels @ 1.25x",
				map[string]any{"width": float64(100), "height": float64(50), "scale_factor": 1.25})
		},
	})
	out, rej := ct.runBody(`
		const d = cua.connect();
		return {c: d.cursor(), s: d.screenSize()};
	`)
	if rej != "" {
		t.Fatalf("cursor/screenSize rejected: %s", rej)
	}
	m := mustMap(t, out, "cursor+screenSize")
	c := mustMap(t, m["c"], "cursor")
	if c["x"] != float64(12) || c["y"] != float64(34) {
		t.Fatalf("cursor = %#v", c)
	}
	s := mustMap(t, m["s"], "screenSize")
	if s["width"] != float64(100) || s["height"] != float64(50) || s["scale_factor"] != float64(1.25) {
		t.Fatalf("screenSize = %#v", s)
	}
	if ct.engine.saw("get_cursor_position") != 1 || ct.engine.saw("get_screen_size") != 1 {
		t.Fatalf("cursor=%d screenSize=%d calls",
			ct.engine.saw("get_cursor_position"), ct.engine.saw("get_screen_size"))
	}
}

// ── window handles ───────────────────────────────────────────────────────────

// window memo is keyed (desktop, pid, wid); tree() binds the observation
// state and later actions send element_token + ui_tree_revision.
func TestCuaWindowMemoAndTree(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			if args["pid"] != float64(7) || args["window_id"] != float64(9) || args["include_screenshot"] != false {
				return errResult(fmt.Sprintf("unexpected get_window_state args %#v", args))
			}
			if q, ok := args["query"].(string); ok && q == "Save" {
				return okResult("window_id=9 pid=7 elements=1 snapshot_id=s00000002 ui_tree_revision=9\n\n- [3] Save",
					map[string]any{"snapshot_id": "s00000002", "ui_tree_revision": float64(9)})
			}
			if q, ok := args["query"].(string); ok && q == "Knobs" {
				// The tree read's knobs ride verbatim: a dropped cap silently
				// walks the whole tree instead.
				if args["max_elements"] != float64(100) || args["max_depth"] != float64(5) {
					return errResult(fmt.Sprintf("expected max_elements 100 max_depth 5, got %#v", args))
				}
				return okResult("window_id=9 pid=7 elements=1 snapshot_id=s00000002 ui_tree_revision=9\n\n- [3] Save",
					map[string]any{"snapshot_id": "s00000002", "ui_tree_revision": float64(9)})
			}
			return okResult("window_id=9 pid=7 elements=2 snapshot_id=s00000001 ui_tree_revision=3\n\n- [0] Button B",
				treeStructured())
		},
		"click": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ click", nil)
		},
	})

	out, rej := ct.runBody(`
		const d = cua.connect();
		const w1 = d.window(7, 9);
		const w2 = d.window(7, 9);
		const same = w1 === w2;
		const other = d.window(7, 10);
		const diff = other !== w1;
		if (w1.pid !== 7 || w1.window_id !== 9) throw new Error("window identity fields");
		const text = w1.tree();
		w1.tree({query: "Knobs", maxElements: 100, maxDepth: 5});
		return {same, diff, text};
	`)
	if rej != "" {
		t.Fatalf("window/tree rejected: %s", rej)
	}
	m := mustMap(t, out, "memo/tree")
	if m["same"] != true || m["diff"] != true {
		t.Fatalf("memo = %#v", m)
	}
	if !strings.Contains(m["text"].(string), "- [0] Button B") {
		t.Fatalf("tree text = %#v", m["text"])
	}

	// The latest observation binds: the query read's token/revision ride the
	// next click.
	_, rej = ct.runBody(`
		const d = cua.connect();
		d.window(7, 9).tree({query: "Save"});
		d.window(7, 9).click(3);
		return 0;
	`)
	if rej != "" {
		t.Fatalf("click after bind rejected: %s", rej)
	}
	a := ct.engine.argsFor(t, "click", 0)
	if a["element_token"] != "s00000002:3" || a["ui_tree_revision"] != float64(9) {
		t.Fatalf("click args = %#v, want the bound token + revision", a)
	}

	// NO_OBSERVATION on a window never observed.
	_, rej = ct.runBody(`const d = cua.connect(); d.window(7, 10).click(1);`)
	expectRejection(t, "no observation", rej, "NO_OBSERVATION: no observation state for this window — call tree() or vision() first")
}

// The header-regex fallback binds when the structured payload carries no
// snapshot_id; neither source is a DRIVER_ERROR.
func TestCuaTreeHeaderFallback(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			// A multi-digit revision exercises parseUint's shift-accumulate
			// (a single digit also matches the broken n/10 or n*9/n*11 forms).
			return okResult("window_id=9 pid=7 elements=1 snapshot_id=s00000003 ui_tree_revision=12\n\n- [0] X", nil)
		},
		"click": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ click", nil)
		},
	})
	_, rej := ct.runBody(`
		const d = cua.connect();
		const w = d.window(7, 9);
		w.tree();
		w.click(0);
		return 0;
	`)
	if rej != "" {
		t.Fatalf("header fallback rejected: %s", rej)
	}
	a := ct.engine.argsFor(t, "click", 0)
	if a["element_token"] != "s00000003:0" || a["ui_tree_revision"] != float64(12) {
		t.Fatalf("click after header bind = %#v", a)
	}

	// Neither source → DRIVER_ERROR.
	ct2 := newCuaTest(t, map[string]handlerFunc{
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			return okResult("no header here", nil)
		},
	})
	_, rej = ct2.runBody(`const d = cua.connect(); d.window(7, 9).tree();`)
	expectRejection(t, "no snapshot", rej, "DRIVER_ERROR: get_window_state response carries no snapshot_id")
}

// window.vision() skips the tree, sinks the PNG, binds the snapshot and
// names the window from the payload's title.
func TestCuaWindowVision(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			if args["include_accessibility_tree"] != false {
				return errResult("vision must skip the tree")
			}
			if args["pid"] != float64(7) || args["window_id"] != float64(9) {
				return errResult(fmt.Sprintf("vision lost the window target: %#v", args))
			}
			return okResult("Screenshot only", map[string]any{
				"snapshot_id": "s00000004", "ui_tree_revision": float64(2), "window_title": "Doc.txt",
			}, imageContent(testPNG(4, 3)))
		},
		"click": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ click", nil)
		},
	})
	out, rej := ct.runBody(`
		const d = cua.connect();
		const w = d.window(7, 9);
		const v = w.vision();
		return {v, named: w.name};
	`)
	if rej != "" {
		t.Fatalf("window vision rejected: %s", rej)
	}
	m := mustMap(t, out, "vision")
	if m["v"] != nil {
		t.Fatalf("vision resolved %#v, want undefined", m["v"])
	}
	if m["named"] != "Doc.txt" {
		t.Fatalf("window name = %#v, want the payload title", m["named"])
	}
	if n := ct.sink.count(); n != 1 {
		t.Fatalf("sink received %d images, want the window PNG", n)
	}
	// The vision bind satisfies element actions.
	_, rej = ct.runBody(`const d = cua.connect(); d.window(7, 9).click(2);`)
	if rej != "" {
		t.Fatalf("click after vision rejected: %s", rej)
	}
	a := ct.engine.argsFor(t, "click", 0)
	if a["element_token"] != "s00000004:2" || a["ui_tree_revision"] != float64(2) {
		t.Fatalf("click after vision = %#v", a)
	}
}

// ── actions ──────────────────────────────────────────────────────────────────

func actionHandlers(t *testing.T) map[string]handlerFunc {
	t.Helper()
	return map[string]handlerFunc{
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			return okResult("window_id=9 pid=7 elements=2 snapshot_id=s00000002 ui_tree_revision=8\n\n- [0] B",
				map[string]any{"snapshot_id": "s00000002", "ui_tree_revision": float64(8), "window_title": "T"})
		},
		"click": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ click", map[string]any{"path": "pixel"})
		},
		"type_text": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Typed 2 char(s).", nil)
		},
		"set_value": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Set AXValue on [4].", nil)
		},
		"press_key": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Sent end.", nil)
		},
		"hotkey": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Pressed ctrl+s.", nil)
		},
		"scroll": func(args map[string]any) *mcp.CallToolResult {
			return okResult("Scrolled down 3 ticks via UIA.", map[string]any{"path": "uia"})
		},
		"zoom": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Zoomed region captured.", nil, imageContent(testPNG(4, 3)))
		},
		"bring_to_front": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ bring_to_front.", nil)
		},
	}
}

func TestCuaWindowActions(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, actionHandlers(t))

	out, rej := ct.runBody(`
		const d = cua.connect();
		const w = d.window(7, 9);
		const r = {};
		r.tree = w.tree();
		r.pixel = w.click({x: 5, y: 6});
		r.click = w.click(3, {button: "right", count: 2, action: "expand"});
		r.clickEmptyButton = w.click(3, {button: ""});
		r.clickZeroCount = w.click(3, {count: 0});
		r.clickOneCount = w.click(3, {count: 1});
		r.clickEmptyAction = w.click(3, {action: ""});
		r.type = w.type(3, "hi");
		r.typeBtn = w.type(3, "hi", {button: "right"});
		r.typeNoTarget = w.type(null, "plain");
		r.setValue = w.setValue(4, "v");
		r.key = w.key("end", {modifiers: ["ctrl"], element: 1});
		r.keyEmptyMods = w.key("end", {modifiers: []});
		r.hotkey = w.hotkey(["ctrl", "s"]);
		r.scroll = w.scroll("down", 3, {by: "page"});
		r.scrollEl = w.scroll("left", 2, {element: 4});
		r.scrollXY = w.scroll("up", 2, {x: 1, y: 2});
		r.scrollDefault = w.scroll("right");
		r.scrollFive = w.scroll("up", 5);
		r.scrollOne = w.scroll("down", 1);
		r.scrollZero = w.scroll("left", 0);
		r.scrollEmptyBy = w.scroll("down", 1, {by: ""});
		r.zoom = w.zoom(0, 0, 10, 10);
		r.toFront = w.toFront();
		return r;
	`)
	if rej != "" {
		t.Fatalf("actions rejected: %s", rej)
	}
	r := mustMap(t, out, "results")
	for key, want := range map[string]any{
		"tree":  "window_id=9 pid=7 elements=2 snapshot_id=s00000002 ui_tree_revision=8\n\n- [0] B",
		"pixel": "✅ click", "click": "✅ click", "type": "✅ Typed 2 char(s).",
		"typeBtn":      "✅ Typed 2 char(s).",
		"typeNoTarget": "✅ Typed 2 char(s).", "setValue": "✅ Set AXValue on [4].",
		"key": "✅ Sent end.", "hotkey": "✅ Pressed ctrl+s.",
		"scroll": "Scrolled down 3 ticks via UIA.", "scrollEl": "Scrolled down 3 ticks via UIA.",
		"scrollXY": "Scrolled down 3 ticks via UIA.",
		"zoom":     "✅ Zoomed region captured.", "toFront": "✅ bring_to_front.",
	} {
		if r[key] != want {
			t.Fatalf("%s = %#v, want %q", key, r[key], want)
		}
	}
	if n := ct.sink.count(); n != 1 {
		t.Fatalf("zoom must sink its crop: sink = %d images", n)
	}

	// The engine-side args, per call.
	state0 := ct.engine.argsFor(t, "get_window_state", 0)
	if state0["include_screenshot"] != false {
		t.Fatalf("tree args = %#v", state0)
	}
	pixel := ct.engine.argsFor(t, "click", 0)
	if pixel["x"] != float64(5) || pixel["y"] != float64(6) || pixel["pid"] != float64(7) || pixel["window_id"] != float64(9) {
		t.Fatalf("pixel click args = %#v", pixel)
	}
	if _, has := pixel["element_token"]; has {
		t.Fatalf("a pixel click must not carry an element token: %#v", pixel)
	}
	clickA := ct.engine.argsFor(t, "click", 1)
	if clickA["element_token"] != "s00000002:3" || clickA["ui_tree_revision"] != float64(8) ||
		clickA["button"] != "right" || clickA["count"] != float64(2) || clickA["action"] != "expand" {
		t.Fatalf("element click args = %#v", clickA)
	}
	// The option guards send NOTHING for a blank/zero opt — the engine's
	// zero-value semantics differ (count 0 would click zero times).
	clickEmptyButton := ct.engine.argsFor(t, "click", 2)
	if _, has := clickEmptyButton["button"]; has {
		t.Fatalf("a blank button forwarded: %#v", clickEmptyButton)
	}
	if clickEmptyButton["element_token"] != "s00000002:3" {
		t.Fatalf("blank-button click lost the binding: %#v", clickEmptyButton)
	}
	clickZeroCount := ct.engine.argsFor(t, "click", 3)
	if _, has := clickZeroCount["count"]; has {
		t.Fatalf("a zero count forwarded: %#v", clickZeroCount)
	}
	clickOneCount := ct.engine.argsFor(t, "click", 4)
	if clickOneCount["count"] != float64(1) {
		t.Fatalf("count 1 did not forward as 1: %#v", clickOneCount)
	}
	clickEmptyAction := ct.engine.argsFor(t, "click", 5)
	if _, has := clickEmptyAction["action"]; has {
		t.Fatalf("a blank action forwarded: %#v", clickEmptyAction)
	}
	typeArgs := ct.engine.argsFor(t, "type_text", 2)
	if typeArgs["text"] != "plain" || typeArgs["pid"] != float64(7) || typeArgs["window_id"] != float64(9) {
		t.Fatalf("plain type args = %#v", typeArgs)
	}
	if _, has := typeArgs["element_token"]; has {
		t.Fatalf("a targetless type must not carry a token: %#v", typeArgs)
	}
	// The element-addressed type clicked first (click #6), then typed with
	// the bound token.
	typeA := ct.engine.argsFor(t, "type_text", 0)
	if typeA["element_token"] != "s00000002:3" || typeA["ui_tree_revision"] != float64(8) || typeA["text"] != "hi" {
		t.Fatalf("element type args = %#v", typeA)
	}
	// The typed click carries the requested button (the typeBtn row's own
	// focusing click, dispatch #7).
	typeClick := ct.engine.argsFor(t, "click", 7)
	if typeClick["button"] != "right" || typeClick["element_token"] != "s00000002:3" {
		t.Fatalf("typed click args = %#v", typeClick)
	}
	sv := ct.engine.argsFor(t, "set_value", 0)
	if sv["value"] != "v" || sv["element_token"] != "s00000002:4" || sv["ui_tree_revision"] != float64(8) {
		t.Fatalf("set_value args = %#v", sv)
	}
	keyA := ct.engine.argsFor(t, "press_key", 0)
	if keyA["key"] != "end" || keyA["modifiers"] == nil || keyA["element_token"] != "s00000002:1" || keyA["ui_tree_revision"] != float64(8) {
		t.Fatalf("press_key args = %#v", keyA)
	}
	keyEmptyMods := ct.engine.argsFor(t, "press_key", 1)
	if _, has := keyEmptyMods["modifiers"]; has {
		t.Fatalf("an empty modifiers list forwarded: %#v", keyEmptyMods)
	}
	hk := ct.engine.argsFor(t, "hotkey", 0)
	keys, _ := hk["keys"].([]any)
	if len(keys) != 2 || keys[0] != "ctrl" || keys[1] != "s" {
		t.Fatalf("hotkey args = %#v", hk)
	}
	sc := ct.engine.argsFor(t, "scroll", 0)
	if sc["direction"] != "down" || sc["amount"] != float64(3) || sc["by"] != "page" {
		t.Fatalf("scroll args = %#v", sc)
	}
	if _, has := sc["element_token"]; has {
		// A window-level scroll (no element opt) targets the wheel, not the
		// UIA pattern, so no token rides along.
		t.Fatalf("a plain scroll must not carry a token: %#v", sc)
	}
	// The element-targeted scroll carries no pixel target and vice versa.
	scEl := ct.engine.argsFor(t, "scroll", 1)
	if scEl["element_token"] != "s00000002:4" || scEl["ui_tree_revision"] != float64(8) ||
		scEl["amount"] != float64(2) || scEl["direction"] != "left" {
		t.Fatalf("element scroll args = %#v", scEl)
	}
	if _, has := scEl["by"]; has {
		t.Fatalf("an element scroll with no by must not carry it: %#v", scEl)
	}
	scXY := ct.engine.argsFor(t, "scroll", 2)
	if scXY["x"] != float64(1) || scXY["y"] != float64(2) {
		t.Fatalf("scroll x/y args = %#v", scXY)
	}
	if _, has := scXY["element_token"]; has {
		t.Fatalf("an x/y scroll must not carry a token: %#v", scXY)
	}
	// The amount guards: a missing amount rides the 3-tick default, and
	// explicit amounts forward verbatim (even 1, and even 0 — which keeps
	// the default rather than scrolling zero ticks).
	scDefault := ct.engine.argsFor(t, "scroll", 3)
	if scDefault["direction"] != "right" || scDefault["amount"] != float64(3) {
		t.Fatalf("default-amount scroll = %#v, want right/3", scDefault)
	}
	scFive := ct.engine.argsFor(t, "scroll", 4)
	if scFive["amount"] != float64(5) {
		t.Fatalf("scroll 5 = %#v, want amount 5", scFive)
	}
	scOne := ct.engine.argsFor(t, "scroll", 5)
	if scOne["amount"] != float64(1) {
		t.Fatalf("scroll 1 = %#v, want amount 1", scOne)
	}
	scZero := ct.engine.argsFor(t, "scroll", 6)
	if scZero["amount"] != float64(3) {
		t.Fatalf("scroll 0 = %#v, want the 3-tick default", scZero)
	}
	scEmptyBy := ct.engine.argsFor(t, "scroll", 7)
	if _, has := scEmptyBy["by"]; has {
		t.Fatalf("a blank by forwarded: %#v", scEmptyBy)
	}
	z := ct.engine.argsFor(t, "zoom", 0)
	if z["x1"] != float64(0) || z["x2"] != float64(10) || z["y2"] != float64(10) {
		t.Fatalf("zoom args = %#v", z)
	}
	f := ct.engine.argsFor(t, "bring_to_front", 0)
	if f["pid"] != float64(7) || f["window_id"] != float64(9) {
		t.Fatalf("toFront args = %#v", f)
	}

	// Validation rows.
	_, rej = ct.runBody(`const d = cua.connect(); d.window(7, 9).hotkey(["ctrl"]);`)
	expectRejection(t, "hotkey short", rej, "hotkey needs at least two keys")
	_, rej = ct.runBody(`const d = cua.connect(); d.window(7, 9).click("bogus");`)
	expectRejection(t, "bad click target", rej, "invalid_arguments: click target must be an element index or {x, y}")
	_, rej = ct.runBody(`const d = cua.connect(); d.window(7, 9).click(null);`)
	expectRejection(t, "null click target", rej, "invalid_arguments: click target must be an element index or {x, y}")

	// A zoom call with only two coordinates still builds (missing corners
	// default to 0 and the engine validates the region).
	_, rej = ct.runBody(`const d = cua.connect(); d.window(7, 9).zoom(0, 0);`)
	if rej != "" {
		t.Fatalf("short zoom rejected: %s", rej)
	}
}

// A scroll with no observation and an element target rejects before any
// dispatch; the x/y scroll of the same unobserved window works.
func TestCuaScrollUnobservedElement(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"scroll": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Scrolled.", nil)
		},
	})
	_, rej := ct.runBody(`const d = cua.connect(); d.window(7, 9).scroll("down", 1, {element: 2});`)
	expectRejection(t, "unobserved element scroll", rej, "NO_OBSERVATION")
	if ct.engine.saw("scroll") != 0 {
		t.Fatal("a refused scroll must not dispatch")
	}
	_, rej = ct.runBody(`const d = cua.connect(); d.window(7, 9).scroll("down", 1, {x: 0, y: 0});`)
	if rej != "" {
		t.Fatalf("pixel scroll rejected: %s", rej)
	}
}

// w.drag forwards the four coordinates plus the opts onto the drag tool; the
// coordinates are w.click({x, y}) pixels (no extra mapping — the engine owns
// window-local→screen). Fewer than four numbers is the coded invalid
// rejection before any dispatch.
func TestCuaWindowDrag(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"drag": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Dragged from (10, 20) to (30, 40).", nil)
		},
	})
	out, rej := ct.runBody(`
		const d = cua.connect();
		return d.window(7, 9).drag(10, 20, 30, 40,
			{durationMs: 800, steps: 40, button: "right", modifier: ["ctrl"], fromZoom: true});
	`)
	if rej != "" {
		t.Fatalf("drag rejected: %s", rej)
	}
	if out != "✅ Dragged from (10, 20) to (30, 40)." {
		t.Fatalf("drag = %#v", out)
	}
	a := ct.engine.argsFor(t, "drag", 0)
	for k, want := range map[string]any{
		"pid": float64(7), "window_id": float64(9),
		"from_x": float64(10), "from_y": float64(20), "to_x": float64(30), "to_y": float64(40),
		"duration_ms": float64(800), "steps": float64(40), "button": "right",
		"modifier": []any{"ctrl"}, "from_zoom": true,
	} {
		if !reflect.DeepEqual(a[k], want) {
			t.Fatalf("drag %s = %#v, want %#v", k, a[k], want)
		}
	}

	// The minimal form: coordinates only, no opts keys.
	_, rej = ct.runBody(`const d = cua.connect(); d.window(7, 9).drag(1, 2, 3, 4);`)
	if rej != "" {
		t.Fatalf("bare drag rejected: %s", rej)
	}
	a = ct.engine.argsFor(t, "drag", 1)
	for _, k := range []string{"duration_ms", "steps", "button", "modifier", "from_zoom"} {
		if _, has := a[k]; has {
			t.Fatalf("bare drag carries %s: %#v", k, a)
		}
	}
	if a["from_x"] != float64(1) || a["to_y"] != float64(4) {
		t.Fatalf("bare drag coords = %#v", a)
	}

	// An empty modifier list forwards nothing (an empty chord is not a chord),
	// and neither does a blank button label.
	_, rej = ct.runBody(`const d = cua.connect(); d.window(7, 9).drag(1, 2, 3, 4, {modifier: [], button: ""});`)
	if rej != "" {
		t.Fatalf("empty-opt drag rejected: %s", rej)
	}
	a = ct.engine.argsFor(t, "drag", 2)
	for _, k := range []string{"modifier", "button"} {
		if _, has := a[k]; has {
			t.Fatalf("an empty %s forwarded: %#v", k, a)
		}
	}
	if a["from_x"] != float64(1) || a["to_y"] != float64(4) {
		t.Fatalf("empty-opt drag coords = %#v", a)
	}

	// A non-numeric coordinate is the coded rejection; the engine never sees it.
	_, rej = ct.runBody(`const d = cua.connect(); d.window(7, 9).drag(1, 2, 3);`)
	expectRejection(t, "short drag", rej, "invalid_arguments: drag needs fromX, fromY, toX, toY numbers")
	_, rej = ct.runBody(`const d = cua.connect(); d.window(7, 9).drag("a", 2, 3, 4);`)
	expectRejection(t, "non-numeric drag", rej, "invalid_arguments: drag needs fromX, fromY, toX, toY numbers")
	if ct.engine.saw("drag") != 3 {
		t.Fatalf("drag dispatches = %d, want only the three valid rows", ct.engine.saw("drag"))
	}
}

// toFront drives the hwnd the handle holds verbatim when it names a live
// window — no listing rides the happy path.
func TestCuaToFrontDirectHwnd(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"bring_to_front": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ bring_to_front: pid 7 hwnd 0x9 is now foreground (was 0x1).", nil)
		},
	})
	out, rej := ct.runBody(`const d = cua.connect(); return d.window(7, 9).toFront();`)
	if rej != "" {
		t.Fatalf("toFront rejected: %s", rej)
	}
	if out != "✅ bring_to_front: pid 7 hwnd 0x9 is now foreground (was 0x1)." {
		t.Fatalf("toFront = %#v", out)
	}
	f := ct.engine.argsFor(t, "bring_to_front", 0)
	if f["pid"] != float64(7) || f["window_id"] != float64(9) {
		t.Fatalf("toFront args = %#v", f)
	}
	if ct.engine.saw("list_windows") != 0 {
		t.Fatal("a live window_id must drive bring_to_front without a listing")
	}
}

// A handle built without a usable window_id (d.window(pid) alone) resolves
// the top-level hwnd from a fresh list_windows row at toFront time instead of
// driving window_id 0 into a tool that takes the id verbatim.
func TestCuaToFrontResolvesZeroWindowID(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			row := windowRow()
			row["window_id"] = float64(180)
			// Junk rows ahead of the real one: a non-map row and a row whose
			// window_id is not a number must be SKIPPED, not resolved-as-zero
			// and not end the walk.
			return okResult("✅ Found 3 window(s).", map[string]any{"windows": []any{
				"junk", map[string]any{"pid": float64(7), "window_id": "abc"}, row,
			}})
		},
		"bring_to_front": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ bring_to_front: pid 7 hwnd 0xb4 is now foreground (was 0x1).", nil)
		},
	})
	out, rej := ct.runBody(`const d = cua.connect(); return d.window(7).toFront();`)
	if rej != "" {
		t.Fatalf("toFront rejected: %s", rej)
	}
	if out != "✅ bring_to_front: pid 7 hwnd 0xb4 is now foreground (was 0x1)." {
		t.Fatalf("toFront = %#v", out)
	}
	lw := ct.engine.argsFor(t, "list_windows", 0)
	if lw["pid"] != float64(7) || lw["on_screen_only"] != false {
		t.Fatalf("list_windows args = %#v", lw)
	}
	f := ct.engine.argsFor(t, "bring_to_front", 0)
	if f["pid"] != float64(7) || f["window_id"] != float64(180) {
		t.Fatalf("toFront args = %#v, want the resolved row's hwnd", f)
	}
	if n := ct.engine.saw("list_windows"); n != 1 {
		t.Fatalf("list_windows dispatches = %d, want exactly the one resolve", n)
	}
}

// The zero-id resolve finds nothing: bring_to_front's own no-window refusal
// text, translated to its stable code, and the bring never dispatches.
func TestCuaToFrontZeroWindowIDUnresolvable(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Found 0 window(s).", map[string]any{"windows": []any{}})
		},
		"bring_to_front": func(args map[string]any) *mcp.CallToolResult {
			t.Fatal("an unresolvable handle must not dispatch bring_to_front")
			return nil
		},
	})
	_, rej := ct.runBody(`const d = cua.connect(); d.window(7).toFront();`)
	expectRejection(t, "unresolvable toFront", rej,
		"DRIVER_ERROR: bring_to_front: no windows found for pid 7. Provide window_id.")
	if ct.engine.saw("bring_to_front") != 0 || ct.engine.saw("list_windows") != 1 {
		t.Fatalf("bring=%d list_windows=%d, want one listing and no bring",
			ct.engine.saw("bring_to_front"), ct.engine.saw("list_windows"))
	}
}

// A refused hwnd re-resolves once from a fresh listing — the row for the held
// window_id is the engine's own IsWindow-true set, so finding it means the
// refusal raced a destroy/recreate and the fresh id drives the bring.
func TestCuaToFrontStaleHwndReResolves(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	brings := 0
	ct := newCuaTest(t, map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			mine := windowRow() // window_id 9 = the held hwnd
			other := windowRow()
			other["window_id"] = float64(180)
			// The wanted row sits behind another pid-mate: the walk must skip
			// the non-matching row, not stop at it.
			return okResult("✅ Found 2 window(s).", map[string]any{"windows": []any{other, mine}})
		},
		"bring_to_front": func(args map[string]any) *mcp.CallToolResult {
			brings++
			if brings == 1 {
				return errResult("bring_to_front: hwnd 0x9 is not a valid window")
			}
			return okResult("✅ bring_to_front: pid 7 hwnd 0x9 is now foreground (was 0x1).", nil)
		},
	})
	out, rej := ct.runBody(`const d = cua.connect(); return d.window(7, 9).toFront();`)
	if rej != "" {
		t.Fatalf("toFront rejected after re-resolve: %s", rej)
	}
	if out != "✅ bring_to_front: pid 7 hwnd 0x9 is now foreground (was 0x1)." {
		t.Fatalf("toFront = %#v", out)
	}
	f := ct.engine.argsFor(t, "bring_to_front", 1)
	if f["pid"] != float64(7) || f["window_id"] != float64(9) {
		t.Fatalf("re-resolved bring args = %#v", f)
	}
	if ct.engine.saw("list_windows") != 1 || brings != 2 {
		t.Fatalf("list_windows=%d brings=%d, want exactly one re-resolve and re-drive",
			ct.engine.saw("list_windows"), brings)
	}
}

// A stale hwnd whose fresh listing has no row is gone: the tool's refusal
// stands verbatim under its WINDOW_GONE code — one listing, one bring, no
// magic retry onto another window.
func TestCuaToFrontStaleHwndGone(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			row := windowRow()
			row["window_id"] = float64(180) // another window of the pid, not ours
			return okResult("✅ Found 1 window(s).", map[string]any{"windows": []any{row}})
		},
		"bring_to_front": func(args map[string]any) *mcp.CallToolResult {
			return errResult("bring_to_front: hwnd 0x9 is not a valid window")
		},
	})
	_, rej := ct.runBody(`const d = cua.connect(); d.window(7, 9).toFront();`)
	expectRejection(t, "gone-window toFront", rej,
		"WINDOW_GONE: bring_to_front: hwnd 0x9 is not a valid window")
	if ct.engine.saw("bring_to_front") != 1 || ct.engine.saw("list_windows") != 1 {
		t.Fatalf("bring=%d list_windows=%d, want one bring and one re-resolve listing",
			ct.engine.saw("bring_to_front"), ct.engine.saw("list_windows"))
	}
}

// The stale-hwnd retry arms on the held id being NON-ZERO: window_id 1 is a
// real hwnd and still arms the re-resolve (a >0 boundary would strand it),
// and a NON-stale refusal never re-resolves at all — no listing, no second
// bring, the tool's own verdict stands.
func TestCuaToFrontStaleRetryBoundaries(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })

	// window_id 1: the refusal is stale-shaped, the listing has the row, the
	// re-resolve re-drives and wins.
	ct := newCuaTest(t, map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			row := windowRow()
			row["window_id"] = float64(1)
			return okResult("✅ Found 1 window(s).", map[string]any{"windows": []any{row}})
		},
		"bring_to_front": func(args map[string]any) *mcp.CallToolResult {
			return errResult("bring_to_front: hwnd 0x1 is not a valid window")
		},
	})
	_, rej := ct.runBody(`const d = cua.connect(); d.window(7, 1).toFront();`)
	expectRejection(t, "window-id-1 stale toFront", rej,
		"WINDOW_GONE: bring_to_front: hwnd 0x1 is not a valid window")
	if ct.engine.saw("bring_to_front") != 2 || ct.engine.saw("list_windows") != 1 {
		t.Fatalf("bring=%d list_windows=%d, want the single re-resolve retry",
			ct.engine.saw("bring_to_front"), ct.engine.saw("list_windows"))
	}

	// A non-stale refusal must NOT re-resolve: one bring, no listing.
	ct2 := newCuaTest(t, map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Found 1 window(s).", map[string]any{"windows": []any{windowRow()}})
		},
		"bring_to_front": func(args map[string]any) *mcp.CallToolResult {
			return errResult("refused (window_minimized): element [1]")
		},
	})
	_, rej = ct2.runBody(`const d = cua.connect(); d.window(7, 9).toFront();`)
	expectRejection(t, "non-stale toFront", rej, "DRIVER_ERROR: refused (window_minimized)")
	if ct2.engine.saw("bring_to_front") != 1 || ct2.engine.saw("list_windows") != 0 {
		t.Fatalf("bring=%d list_windows=%d, want one bring and no re-resolve listing",
			ct2.engine.saw("bring_to_front"), ct2.engine.saw("list_windows"))
	}

	// The re-resolve arms only on a HELD id: a zero-id handle's stale refusal
	// stands after its own resolve (the resolve already consulted the
	// engine's IsWindow-true set — one listing, one bring, no retry).
	ct3 := newCuaTest(t, map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Found 1 window(s).", map[string]any{"windows": []any{windowRow()}})
		},
		"bring_to_front": func(args map[string]any) *mcp.CallToolResult {
			return errResult("bring_to_front: hwnd 0x9 is not a valid window")
		},
	})
	_, rej = ct3.runBody(`const d = cua.connect(); d.window(7).toFront();`)
	expectRejection(t, "zero-id stale toFront", rej,
		"WINDOW_GONE: bring_to_front: hwnd 0x9 is not a valid window")
	if ct3.engine.saw("bring_to_front") != 1 || ct3.engine.saw("list_windows") != 1 {
		t.Fatalf("bring=%d list_windows=%d, want the resolve listing and one bring",
			ct3.engine.saw("bring_to_front"), ct3.engine.saw("list_windows"))
	}
}

// ── error mapping ────────────────────────────────────────────────────────────

// The refusal table: each engine isError text rejects with its coded
// message; router-shaped codes pass through byte-identical.
func TestCuaErrorMapping(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	table := []struct{ raw, want string }{
		{"refused (stale_revision): the tree changed; call get_window_state again", "STALE_ELEMENT"},
		{"window_id 9 belongs to pid 7, not pid 8.", "WINDOW_GONE"},
		{"No window with window_id 9 exists.", "WINDOW_GONE"},
		{"window_id 9 is closed, stale, or invalid.", "WINDOW_GONE"},
		// A launch miss says "not found" and a foreign foreground says
		// "closed": neither is a window-gone verdict.
		{`Failed to launch: App "ghost" was not found in shell:AppsFolder or by Windows PATH/association lookup: The system cannot find the file specified.`,
			`DRIVER_ERROR: Failed to launch: App "ghost" was not found`},
		{"foreign window holds the foreground:Untitled (cmd.exe); 3 of 5 text units were read and the remaining 2 were not sent. " +
			"Nothing was retried; the foreground owner must be closed or dismissed before the rest can be sent.", "FOREGROUND_UNAVAILABLE"},
		{"No screenshot frame for this window: call get_window_state first.", "NO_SCREENSHOT"},
		{"foreground_unavailable: Windows did not confirm keyboard focus", "FOREGROUND_UNAVAILABLE"},
		{"UIPI: target hwnd is at High integrity", "UIPI_BLOCKED"},
		{"DESKTOP_UNREACHABLE: local: connection failed mid-call (boom)", "DESKTOP_UNREACHABLE: local: connection failed mid-call (boom)"},
		{"DRIVER_TIMEOUT: local/get_window_state did not finish in 1s", "DRIVER_TIMEOUT: local/get_window_state did not finish in 1s"},
		{"something exploded", "DRIVER_ERROR: something exploded"},
	}
	for i, row := range table {
		handlers := map[string]handlerFunc{
			"list_apps": func(args map[string]any) *mcp.CallToolResult { return errResult(row.raw) },
		}
		ct := newCuaTest(t, handlers)
		_, rej := ct.runBody(`const d = cua.connect(); return d.apps();`)
		if !strings.Contains(rej, row.want) {
			t.Fatalf("row %d (%q) → %q, want containing %q", i, row.raw, rej, row.want)
		}
	}

	// An already-coded text passes through BYTE-IDENTICAL — no DRIVER_ERROR
	// prefix may be layered on (the consumers key off the exact code).
	for _, raw := range []string{
		"DESKTOP_UNREACHABLE: local: connection failed mid-call (boom)",
		"DRIVER_TIMEOUT: local/get_window_state did not finish in 1s",
	} {
		ct := newCuaTest(t, map[string]handlerFunc{
			"list_apps": func(args map[string]any) *mcp.CallToolResult { return errResult(raw) },
		})
		_, rej := ct.runBody(`const d = cua.connect(); return d.apps();`)
		if rej != raw {
			t.Fatalf("already-coded %q rejection = %q, want the verbatim passthrough", raw, rej)
		}
	}

	// A structured payload that is not an object still reaches the caller
	// through the text.
	ct := newCuaTest(t, map[string]handlerFunc{
		"list_apps": func(args map[string]any) *mcp.CallToolResult {
			res := okResult("plain", nil)
			res.StructuredContent = []any{"not", "a map"}
			return res
		},
	})
	out, rej := ct.runBody(`const d = cua.connect(); return d.apps();`)
	if rej != "" || out == nil {
		t.Fatalf("non-map structured: out=%#v rej=%q", out, rej)
	}
}

// A wedged engine (the per-call budget) rejects the blocking call with the
// router's DRIVER_TIMEOUT text and the desktop still works after.
func TestCuaDriverTimeout(t *testing.T) {
	prevBudget, had := perCallBudgets["list_apps"]
	perCallBudgets["list_apps"] = 120 * time.Millisecond
	t.Cleanup(func() {
		if had {
			perCallBudgets["list_apps"] = prevBudget
		} else {
			delete(perCallBudgets, "list_apps")
		}
	})
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	srv := mcp.NewServer(&mcp.Implementation{Name: "slow-cua", Version: "1"}, nil)
	release := make(chan struct{})
	srv.AddTool(&mcp.Tool{Name: "list_apps", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return okResult("✅ apps", map[string]any{"apps": []any{}}), nil
		})
	host := NewHost(HostOptions{
		LocalEngine: func() (*mcp.Server, func() error, error) { return srv, func() error { return nil }, nil },
	})
	t.Cleanup(host.Close)
	vm := goja.New()
	sink := &recordingSink{}
	ctx := tool.WithImageSink(context.Background(), sink)
	host.Install(vm, func() context.Context { return ctx }, nil)
	ct := &cuaTest{t: t, vm: vm, sink: sink, host: host, engine: nil}

	_, rej := ct.runBody(`const d = cua.connect(); return d.apps();`)
	if !strings.Contains(rej, "DRIVER_TIMEOUT") || !strings.Contains(rej, "local/list_apps did not finish in 120ms") {
		t.Fatalf("timeout rejection = %q", rej)
	}
	close(release)
	// After the drop the desktop re-dials and answers.
	out, rej := ct.runBody(`const d = cua.connect(); return d.apps();`)
	if rej != "" {
		t.Fatalf("post-timeout call rejected: %s", rej)
	}
	if out == nil {
		t.Fatal("post-timeout apps resolved nothing")
	}
}

// A panicking Dial is guarded: the call rejects with the coded
// internal error instead of taking the process down, and the next call
// succeeds.
func TestCuaWorkerPanicGuarded(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	srv := mcp.NewServer(&mcp.Implementation{Name: "p", Version: "1"}, nil)
	srv.AddTool(&mcp.Tool{Name: "list_apps", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return okResult("✅ apps", map[string]any{"apps": []any{}}), nil
		})
	var dials int
	host := NewHost(HostOptions{
		LocalEngine: func() (*mcp.Server, func() error, error) { return srv, func() error { return nil }, nil },
		Dial: func(ctx context.Context, d Desktop) (*mcp.ClientSession, transportCloser, string, error) {
			dials++
			if dials == 1 {
				panic("boom")
			}
			return dialInProcess(ctx, func() (*mcp.Server, func() error, error) { return srv, func() error { return nil }, nil })
		},
	})
	t.Cleanup(host.Close)
	vm := goja.New()
	sink := &recordingSink{}
	ctx := tool.WithImageSink(context.Background(), sink)
	host.Install(vm, func() context.Context { return ctx }, nil)
	ct := &cuaTest{t: t, vm: vm, sink: sink, host: host, engine: nil}

	_, rej := ct.runBody(`const d = cua.connect(); return d.apps();`)
	expectRejection(t, "panicking dial", rej, "DRIVER_ERROR: cua internal error: boom")
	out, rej := ct.runBody(`const d = cua.connect(); return d.apps();`)
	if rej != "" || out == nil {
		t.Fatalf("the call after the panic: out=%#v rej=%q", out, rej)
	}
}

// A caller without an image sink still gets its vision result (the images
// are dropped, not fatal).
func TestCuaVisionWithoutSink(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	host := NewHost(HostOptions{LocalEngine: func() (*mcp.Server, func() error, error) {
		srv := mcp.NewServer(&mcp.Implementation{Name: "s", Version: "1"}, nil)
		srv.AddTool(&mcp.Tool{Name: "get_desktop_state", InputSchema: json.RawMessage(`{"type":"object"}`)},
			func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return okResult("shot", nil, imageContent(testPNG(4, 3))), nil
			})
		return srv, func() error { return nil }, nil
	}})
	t.Cleanup(host.Close)
	vm := goja.New()
	host.Install(vm, func() context.Context { return context.Background() }, nil)
	ct := &cuaTest{t: t, vm: vm, sink: &recordingSink{}, host: host, engine: nil}
	out, rej := ct.runBody(`const d = cua.connect(); return d.vision();`)
	if rej != "" || out != nil {
		t.Fatalf("vision without a sink: out=%#v rej=%q", out, rej)
	}
}

// toFloat widens every JS-exported number shape and rejects the rest.
func TestToFloat(t *testing.T) {
	table := []struct {
		in   any
		want float64
		ok   bool
	}{
		{float64(1.5), 1.5, true},
		{int(3), 3, true},
		{int64(9), 9, true},
		{"x", 0, false},
		{nil, 0, false},
		{true, 0, false},
	}
	for _, row := range table {
		got, ok := toFloat(row.in)
		if ok != row.ok || got != row.want {
			t.Fatalf("toFloat(%#v) = %v %v, want %v %v", row.in, got, ok, row.want, row.ok)
		}
	}
}

// ── image normalization ──────────────────────────────────────────────────────

func TestNormalizeImageBytes(t *testing.T) {
	png := testPNG(2, 1)
	// Raw bytes (gbot's own MCP clients) pass through untouched.
	got, ok := normalizeImageBytes(png)
	if !ok || !bytes.Equal(got, png) {
		t.Fatalf("raw passthrough failed: ok=%v len=%d", ok, len(got))
	}
	// Base64 text (the engine's blocks) decodes.
	b64 := []byte("aGVsbG8=")
	got, ok = normalizeImageBytes(b64)
	if !ok || string(got) != "hello" {
		t.Fatalf("base64 decode = %q ok=%v", got, ok)
	}
	// Alphabet-only but invalid base64 stays raw (the resizer reports it).
	got, ok = normalizeImageBytes([]byte("abc"))
	if !ok || string(got) != "abc" {
		t.Fatalf("invalid base64 fallback = %q ok=%v", got, ok)
	}
	// Empty blocks are dropped.
	if _, ok = normalizeImageBytes(nil); ok {
		t.Fatal("an empty block must not normalize")
	}
	// Every base64 character CLASS carries payload: each row decodes to
	// bytes that differ from its own text, so a class dropped from the
	// alphabet (making the text "not base64") surfaces as the raw passthrough.
	for _, row := range []struct{ in, want string }{
		{"AA==", "\x00"},     // upper boundary 'A'
		{"Zg==", "f"},        // upper boundary 'Z'
		{"YQ==", "a"},        // lower boundary 'a'
		{"ezQ=", "{4"},       // lower boundary 'z' in the input text
		{"MA==", "0"},        // digit boundary '0' in the input text
		{"80==", "\xf3"},     // '0' in the input text
		{"9g==", "\xf6"},     // digit boundary '9' in the input text
		{"OQ==", "9"},        // '9' in the input text
		{"+v8=", "\xfa\xff"}, // '+'
		{"/v8=", "\xfe\xff"}, // '/'
		{"QQ\n==", "A"},      // newline tolerated inside the text
		{"QQ\r==", "A"},      // carriage return likewise
	} {
		got, ok := normalizeImageBytes([]byte(row.in))
		if !ok || string(got) != row.want {
			t.Fatalf("normalize(%q) = %q ok=%v, want %q", row.in, got, ok, row.want)
		}
	}
}

// ── error paths per entry point + branch tails ───────────────────────────────

// Every drive call site maps an engine isError to the coded rejection: the
// desktop-level rows and the tree read (phase A), each window method
// (phase B), and the element type's focusing-click-then-type path
// (phase C).
func TestCuaErrorPathsPerEntryPoint(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	boom := func(args map[string]any) *mcp.CallToolResult {
		return errResult("refused (window_minimized): element [1]")
	}
	// Phase A: every tool refuses — the desktop-level rows and the tree read
	// (the element actions are not reached: an unbound window refuses first,
	// which is its own covered row).
	ct := newCuaTest(t, map[string]handlerFunc{
		"list_apps": boom, "list_windows": boom, "get_window_state": boom,
		"start_app": boom, "stop_app": boom, "get_desktop_state": boom,
		"get_cursor_position": boom, "get_screen_size": boom,
	})
	desktopErrBody := `
		const d = cua.connect();
		%s
	`
	for i, body := range []string{
		`d.apps()`,
		`d.windows()`,
		`d.start("notepad")`,
		`d.stop(1)`,
		`d.vision()`,
		`d.cursor()`,
		`d.screenSize()`,
		`d.window(7, 9).tree()`,
	} {
		_, rej := ct.runBody(fmt.Sprintf(desktopErrBody, body))
		if !strings.Contains(rej, "DRIVER_ERROR: refused (window_minimized)") {
			t.Fatalf("row %d (%s) rejection = %q", i, body, rej)
		}
	}

	// Phase B: the tree read binds, every action tool refuses — each window
	// method maps the engine's isError to the coded rejection.
	ct2 := newCuaTest(t, map[string]handlerFunc{
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			if _, ok := args["include_accessibility_tree"]; ok {
				// The vision read is one of the error rows too.
				return boom(args)
			}
			return okResult("window_id=9 pid=7 elements=1 snapshot_id=s00000009 ui_tree_revision=2\n\n- [0] B",
				map[string]any{"snapshot_id": "s00000009", "ui_tree_revision": float64(2)})
		},
		"click": boom, "type_text": boom, "set_value": boom, "press_key": boom,
		"hotkey": boom, "scroll": boom, "zoom": boom, "bring_to_front": boom,
		"drag": boom, "list_windows": boom,
	})
	windowErrBody := `
		const d = cua.connect();
		const w = d.window(7, 9);
		w.tree();
		%s
	`
	for i, body := range []string{
		`w.vision()`,
		`w.click(1)`,
		`w.type(1, "x")`,
		`w.type(null, "x")`,
		`w.setValue(1, "x")`,
		`w.key("end")`,
		`w.hotkey(["ctrl", "s"])`,
		`w.scroll("down")`,
		`w.zoom(0, 0, 9, 9)`,
		`w.drag(0, 0, 1, 1)`,
		`w.toFront()`,
	} {
		_, rej := ct2.runBody(fmt.Sprintf(windowErrBody, body))
		if !strings.Contains(rej, "DRIVER_ERROR: refused (window_minimized)") {
			t.Fatalf("row %d (%s) rejection = %q", i, body, rej)
		}
	}

	// A zero-window-id handle resolves through a fresh listing: a failing
	// listing surfaces the listing's own coded error, not a manufactured
	// verdict — and no bring_to_front dispatch rides a manufactured 0.
	bringsBefore := ct2.engine.saw("bring_to_front")
	if _, rej := ct2.runBody(`const d = cua.connect(); d.window(7).toFront();`); !strings.Contains(rej, "DRIVER_ERROR: refused (window_minimized)") {
		t.Fatalf("zero-id toFront over a failing listing = %q", rej)
	}
	if got := ct2.engine.saw("bring_to_front"); got != bringsBefore {
		t.Fatalf("a failed listing still dispatched bring_to_front (%d -> %d): the resolve error was swallowed",
			bringsBefore, got)
	}

	// Phase C: the focusing click lands but type_text refuses — the element
	// type's own error path.
	ct3 := newCuaTest(t, map[string]handlerFunc{
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			return okResult("window_id=9 pid=7 elements=1 snapshot_id=s0000000a ui_tree_revision=6\n\n- [0] B",
				map[string]any{"snapshot_id": "s0000000a", "ui_tree_revision": float64(6)})
		},
		"click": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ click", nil)
		},
		"type_text": boom,
	})
	_, rej := ct3.runBody(fmt.Sprintf(windowErrBody, `w.type(0, "x")`))
	if !strings.Contains(rej, "DRIVER_ERROR: refused (window_minimized)") {
		t.Fatalf("element type_text rejection = %q", rej)
	}
	if ct3.engine.saw("click") != 1 || ct3.engine.saw("type_text") != 1 {
		t.Fatalf("click=%d type_text=%d, want the click to land before the type",
			ct3.engine.saw("click"), ct3.engine.saw("type_text"))
	}
}

// A remote connect whose dial fails rejects cleanly with the coded
// DESKTOP_UNREACHABLE naming the binding (failure = error; the caller
// re-connects — no auto-reconnect magic).
func TestCuaConnectRemoteDialFailure(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	host := NewHost(HostOptions{Dial: func(ctx context.Context, d Desktop) (*mcp.ClientSession, transportCloser, string, error) {
		return nil, nil, "", errors.New("connection refused")
	}})
	t.Cleanup(host.Close)
	vm := goja.New()
	host.Install(vm, func() context.Context { return context.Background() }, nil)
	ct := &cuaTest{t: t, vm: vm, host: host}

	_, rej := ct.run(`cua.connect("http://box:9000")`)
	if !strings.Contains(rej, "DESKTOP_UNREACHABLE") || !strings.Contains(rej, "box:9000") {
		t.Fatalf("remote dial failure rejection = %q, want the coded unreachable naming the host", rej)
	}
}

// Branch tails the happy-path rows miss: an empty image block, a zoom with
// two coordinates, a non-URL connect argument, a key on an unobserved
// element, and non-numeric/absent argument coercions.
func TestCuaBranchTails(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"get_desktop_state": func(args map[string]any) *mcp.CallToolResult {
			// An unnormalizable block is dropped; a good block after it still
			// sinks (a skipped block must not end the walk), and a
			// non-decodable RAW block keeps its declared MIMEType (the
			// resizer failed, so the input's mime is the only truth left).
			return okResult("shot", nil,
				&mcp.ImageContent{MIMEType: "image/png"},
				imageContent(testPNG(4, 3)),
				&mcp.ImageContent{Data: []byte{0x00, 0x01, 0x02}, MIMEType: "image/png"})
		},
		"stop_app": func(args map[string]any) *mcp.CallToolResult {
			if args["pid"] != float64(0) {
				return errResult(fmt.Sprintf("expected pid 0, got %#v", args["pid"]))
			}
			return okResult("✅ Terminated pid 0.", nil)
		},
		"zoom": func(args map[string]any) *mcp.CallToolResult {
			if args["x1"] != float64(0) || args["y1"] != float64(0) || args["x2"] != float64(0) || args["y2"] != float64(0) {
				return errResult(fmt.Sprintf("expected all-zero corners, got %#v", args))
			}
			return okResult("✅ Zoomed.", nil)
		},
	})
	out, rej := ct.runBody(`const d = cua.connect(); return d.vision();`)
	if rej != "" || out != nil {
		t.Fatalf("vision with an unnormalizable block: out=%#v rej=%q", out, rej)
	}
	if n := ct.sink.count(); n != 2 {
		t.Fatalf("sink received %d images, want the good PNG plus the raw junk block", n)
	}
	for i, img := range ct.sink.sunk {
		if img.mime != "image/png" {
			t.Fatalf("sunk[%d] mime = %q, want the declared image/png", i, img.mime)
		}
	}
	// A non-numeric pid coerces to 0 and still dispatches.
	if _, rej = ct.runBody(`const d = cua.connect(); return d.stop(undefined);`); rej != "" {
		t.Fatalf("stop(undefined) rejected: %s", rej)
	}
	// The missing-corners zoom builds with zeros (the engine validates).
	if _, rej = ct.runBody(`const d = cua.connect(); d.window(7, 9).zoom(0, 0);`); rej != "" {
		t.Fatalf("short zoom rejected: %s", rej)
	}
	// An argument-less connect() is the LOCAL binding (no unknown-name
	// concept any more); the argument tail is the invalid-url coded throw.
	_, rej = ct.run(`cua.connect("nope")`)
	expectRejection(t, "connect(nope)", rej, "invalid_arguments")

	// key with an element target on an unobserved window refuses before any
	// dispatch.
	ct2 := newCuaTest(t, map[string]handlerFunc{
		"press_key": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ end.", nil)
		},
	})
	_, rej = ct2.runBody(`const d = cua.connect(); d.window(7, 9).key("end", {element: 2});`)
	expectRejection(t, "unobserved key element", rej, "NO_OBSERVATION")
	if ct2.engine.saw("press_key") != 0 {
		t.Fatal("a refused key must not dispatch")
	}

	// A type or setValue on an unbound window refuses before any dispatch.
	_, rej = ct2.runBody(`const d = cua.connect(); d.window(7, 10).type(1, "x");`)
	expectRejection(t, "unbound type", rej, "NO_OBSERVATION")
	if ct2.engine.saw("click") != 0 || ct2.engine.saw("type_text") != 0 {
		t.Fatal("a refused type must not dispatch")
	}
	_, rej = ct2.runBody(`const d = cua.connect(); d.window(7, 10).setValue(1, "x");`)
	expectRejection(t, "unbound setValue", rej, "NO_OBSERVATION")
	if ct2.engine.saw("set_value") != 0 {
		t.Fatal("a refused setValue must not dispatch")
	}

	// A targetless type goes straight to the focused element.
	ct3 := newCuaTest(t, map[string]handlerFunc{
		"type_text": func(args map[string]any) *mcp.CallToolResult {
			if _, has := args["element_token"]; has {
				return errResult("a targetless type must not carry a token")
			}
			return okResult("✅ Typed.", nil)
		},
	})
	if _, rej = ct3.runBody(`const d = cua.connect(); d.window(7, 9).type(null, "plain");`); rej != "" {
		t.Fatalf("targetless type rejected: %s", rej)
	}
}

// The element branch of type() shares one binding for the click and the
// type_text, and a failing click aborts before the type.
func TestCuaTypeClickAborts(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			return okResult("window_id=9 pid=7 elements=1 snapshot_id=s00000005 ui_tree_revision=4\n\n- [0] E",
				map[string]any{"snapshot_id": "s00000005", "ui_tree_revision": float64(4)})
		},
		"click": func(args map[string]any) *mcp.CallToolResult { return errResult("refused element_disabled") },
	})
	_, rej := ct.runBody(`
		const d = cua.connect();
		const w = d.window(7, 9);
		w.tree();
		w.type(0, "x");
	`)
	expectRejection(t, "type after refused click", rej, "DRIVER_ERROR: refused element_disabled")
	if ct.engine.saw("type_text") != 0 {
		t.Fatal("a refused focusing click must abort the type")
	}
}

// The windows filters are forwarded verbatim: pid/app/on_screen_only plus
// expect all reach list_windows, and an absent option sends nothing. A
// dropped forward silently returns the unfiltered list.
// The windows filters' EDGE predicates, pinned by the exact forwarded args:
// a blank expect, a non-positive pid, and a blank app send NOTHING (not
// zero-values) — the engine's zero-value semantics differ (a zero pid would
// filter everything out; an empty expect would still arm the wait budget).
func TestCuaWindowsFilterEdges(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	var sent []map[string]any
	ct := newCuaTest(t, map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			sent = append(sent, args)
			return okResult("✅ Found 0 window(s).", map[string]any{"windows": []any{}})
		},
	})
	_, rej := ct.runBody(`
		const d = cua.connect();
		d.windows({expect: "", pid: 0, app: ""});
		d.windows({pid: -5});
		return {};
	`)
	if rej != "" {
		t.Fatalf("filter-edge probes rejected: %s", rej)
	}
	if len(sent) != 2 {
		t.Fatalf("list_windows calls = %d, want 2", len(sent))
	}
	for i, args := range sent {
		if _, has := args["expect"]; has {
			t.Fatalf("call %d forwarded a blank expect: %v", i, args)
		}
		if _, has := args["pid"]; has {
			t.Fatalf("call %d forwarded pid %v (non-positive pids send nothing)", i, args["pid"])
		}
		if _, has := args["app"]; has {
			t.Fatalf("call %d forwarded a blank app: %v", i, args)
		}
		if args["on_screen_only"] != false {
			t.Fatalf("call %d = %v, want the on_screen_only:false base", i, args)
		}
	}
}

func TestCuaWindowsFiltersForward(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	// The pid filter forwards verbatim for EVERY positive pid — pid 1 is a
	// real system process id, not a sentinel (a >1 boundary would drop it).
	pid := 4321
	ct := newCuaTest(t, map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			if p, ok := args["pid"].(float64); !ok || p != float64(pid) {
				return errResult(fmt.Sprintf("pid = %#v, want %d", args["pid"], pid))
			}
			if pid == 4321 {
				if a, _ := args["app"].(string); a != "Notepad" {
					return errResult(fmt.Sprintf("app = %#v, want Notepad", args["app"]))
				}
				if o, _ := args["on_screen_only"].(bool); !o {
					return errResult("on_screen_only = false, want true")
				}
			}
			structured := map[string]any{"windows": []any{windowRow()}}
			return okResult("✅ Found 1 window(s).", structured)
		},
	})
	_, rej := ct.runBody(`const d = cua.connect(); return d.windows({pid: 4321, app: "Notepad", on_screen_only: true});`)
	if rej != "" {
		t.Fatalf("filtered windows rejected: %s", rej)
	}
	if _, has := ct.engine.argsFor(t, "list_windows", 0)["expect"]; has {
		t.Fatal("windows forwarded expect without an expect argument")
	}
	pid = 1
	if _, rej = ct.runBody(`const d = cua.connect(); return d.windows({pid: 1});`); rej != "" {
		t.Fatalf("pid-1 windows rejected: %s", rej)
	}
}

func TestCuaExpectPassthrough(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			structured := map[string]any{"snapshot_id": "s0000000b", "ui_tree_revision": float64(4)}
			text := "window_id=9 pid=7 elements=1 snapshot_id=s0000000b ui_tree_revision=4\n\n- [0] B"
			if q, ok := args["expect"].(string); ok && q != "" {
				if q != "Save" {
					return errResult("unexpected expect " + q)
				}
				structured["expect_matched"] = true
				structured["expect_waited_ms"] = float64(20)
			}
			return okResult(text, structured)
		},
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			structured := map[string]any{"windows": []any{windowRow()}}
			if q, ok := args["expect"].(string); ok && q != "" {
				if q == "X" {
					structured["expect_matched"] = false
					structured["expect_reason"] = `no match for "X" within 3s`
					structured["expect_waited_ms"] = float64(3000)
				} else {
					structured["expect_matched"] = true
					structured["expect_waited_ms"] = float64(20)
				}
			}
			return okResult("✅ Found 1 window(s).", structured)
		},
	})

	// (a) tree({expect}) forwards the expectation into the engine args.
	_, rej := ct.runBody(`const d = cua.connect(); const w = d.window(7, 9); return w.tree({expect: "Save"});`)
	if rej != "" {
		t.Fatalf("tree(expect) rejected: %s", rej)
	}
	a := ct.engine.argsFor(t, "get_window_state", 0)
	if a["expect"] != "Save" {
		t.Fatalf("tree expect arg = %#v, want Save forwarded", a["expect"])
	}

	// (b) tree({}), tree({expect: ""}) and tree() send no expect — a blank
	// expectation is not an armed one (the engine's wait budget would burn).
	_, rej = ct.runBody(`const d = cua.connect(); const w = d.window(7, 9); w.tree({}); w.tree({expect: ""}); return w.tree();`)
	if rej != "" {
		t.Fatalf("plain tree rejected: %s", rej)
	}
	for i := 1; i <= 3; i++ {
		if v, has := ct.engine.argsFor(t, "get_window_state", i)["expect"]; has {
			t.Fatalf("tree without expect forwarded expect = %#v", v)
		}
	}

	// (c) d.windows({expect}) forwards it.
	_, rej = ct.runBody(`const d = cua.connect(); return d.windows({expect: "X"});`)
	if rej == "" || !strings.Contains(rej, "EXPECT_TIMEOUT") {
		t.Fatalf("windows(expect X) rejection = %q, want EXPECT_TIMEOUT", rej)
	}
	if a := ct.engine.argsFor(t, "list_windows", 0)["expect"]; a != "X" {
		t.Fatalf("windows expect arg = %#v, want X forwarded", a)
	}

	// (d) expiry carries the engine's reason through the coded throw.
	_, rej = ct.run(`cua.connect().windows({expect: "X"})`)
	if !strings.Contains(rej, `no match for "X" within 3s`) || !strings.Contains(rej, "3000") {
		t.Fatalf("EXPECT_TIMEOUT throw = %q, want the engine's reason and wait", rej)
	}

	// (e) a matched expectation returns the rows unchanged.
	out, rej := ct.run(`cua.connect().windows({expect: "ok"})`)
	if rej != "" {
		t.Fatalf("matched windows rejected: %s", rej)
	}
	if list, ok := out.([]any); !ok || len(list) != 1 {
		t.Fatalf("matched windows = %#v", out)
	}
}

// The moved interrupt probe, pinned in the main-source shape: a blocking
// native in flight when a caller-driven VM interrupt lands reports through
// interruptReport (the timer-callback shape's only witness — the eventloop's
// timer callback discards the InterruptedError), and the still-pending
// interrupt unwinds the caller's RunString as *goja.InterruptedError. A
// deadline/cancel interrupt (ctx error set) stays unreported here — Session
// owns those markers.
func TestCuaReportInterrupt(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	entered := make(chan struct{})
	release := make(chan struct{})
	srv := mcp.NewServer(&mcp.Implementation{Name: "wedged-cua", Version: "1"}, nil)
	srv.AddTool(&mcp.Tool{Name: "list_windows", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			close(entered)
			<-release
			return okResult("✅ Found 0 window(s).", map[string]any{"windows": []any{}}), nil
		})
	host := NewHost(HostOptions{LocalEngine: func() (*mcp.Server, func() error, error) {
		return srv, func() error { return nil }, nil
	}})
	t.Cleanup(host.Close)
	vm := goja.New()
	reported := make(chan string, 4)
	host.Install(vm, func() context.Context { return context.Background() },
		func(reason string) { reported <- reason })

	done := make(chan error, 1)
	go func() {
		_, err := vm.RunString(`(function(){ const d = cua.connect(); return d.windows(); })()`)
		done <- err
	}()
	<-entered
	vm.Interrupt("closing")
	close(release)
	select {
	case err := <-done:
		if _, ok := err.(*goja.InterruptedError); !ok {
			t.Fatalf("RunString err = %T (%v), want *goja.InterruptedError", err, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunString never returned after the wedge released")
	}
	select {
	case reason := <-reported:
		if !strings.Contains(reason, "closing") {
			t.Fatalf("reporter reason = %q, want one naming the interrupt", reason)
		}
	default:
		t.Fatal("the reporter stayed empty — reportInterrupt is gone: the interrupt produced output with no marker (the silent-output bug class)")
	}
	vm.ClearInterrupt()
	// The negative branch: an un-canceled call ctx means the interrupt was
	// NOT caller-driven, so the probe must stay silent — pinning the
	// ctxFn().Err() == nil conjunct (the coverage TestCuaKeepAliveLadder
	// part (4) carried before the sync conversion).
	cancelCtx, cancel := context.WithCancel(context.Background())
	entered2 := make(chan struct{})
	release2 := make(chan struct{})
	srv2 := mcp.NewServer(&mcp.Implementation{Name: "wedged-cua", Version: "1"}, nil)
	srv2.AddTool(&mcp.Tool{Name: "list_windows", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			close(entered2)
			<-release2
			return okResult("✅ Found 0 window(s).", map[string]any{"windows": []any{}}), nil
		})
	host2 := NewHost(HostOptions{LocalEngine: func() (*mcp.Server, func() error, error) {
		return srv2, func() error { return nil }, nil
	}})
	t.Cleanup(host2.Close)
	vm2 := goja.New()
	reported2 := make(chan string, 4)
	host2.Install(vm2, func() context.Context { return cancelCtx },
		func(reason string) { reported2 <- reason })
	done2 := make(chan error, 1)
	go func() {
		_, err := vm2.RunString(`(function(){ const d = cua.connect(); return d.windows(); })()`)
		done2 <- err
	}()
	<-entered2
	vm2.Interrupt("closing")
	cancel() // the caller canceled: the probe has nothing to report
	close(release2)
	select {
	case err := <-done2:
		if err == nil {
			t.Fatal("RunString returned nil after an interrupt")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunString never returned after the wedge released")
	}
	select {
	case reason := <-reported2:
		t.Fatalf("the probe reported %q on a canceled ctx — the ctxFn().Err() == nil conjunct is broken", reason)
	case <-time.After(300 * time.Millisecond):
	}
}

// The connect native carries the same interrupt probe as the blocking
// methods: a caller-driven interrupt landing while the DIAL itself blocks
// (the streamable-HTTP initialize wedged server-side) is reported through
// interruptReport — without it a close() during connect ends the run with
// output and no marker — and the failed dial still surfaces as the coded
// DESKTOP_UNREACHABLE rejection. The wedge is the raw POST /cua handler
// (no engine: the handler itself blocks the initialize).
func TestCuaConnectInterruptReport(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	mux := http.NewServeMux()
	mux.Handle("POST /cua", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		once.Do(func() { close(entered) })
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	host := NewHost(HostOptions{})
	t.Cleanup(host.Close)
	vm := goja.New()
	reported := make(chan string, 4)
	host.Install(vm, func() context.Context { return context.Background() },
		func(reason string) { reported <- reason })

	done := make(chan error, 1)
	go func() {
		_, err := vm.RunString(fmt.Sprintf(`cua.connect(%q)`, ts.URL+"/cua"))
		done <- err
	}()
	<-entered
	vm.Interrupt("closing")
	close(release)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("RunString returned nil — the wedged dial's failure must surface")
		}
		if rej := err.Error(); !strings.Contains(rej, "DESKTOP_UNREACHABLE") {
			t.Fatalf("connect error = %v, want the coded DESKTOP_UNREACHABLE rejection", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunString never returned after the wedge released")
	}
	select {
	case reason := <-reported:
		if !strings.Contains(reason, "closing") {
			t.Fatalf("reporter reason = %q, want one naming the interrupt", reason)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the reporter stayed empty — the connect native's reportInterrupt is gone: an interrupt during a blocked dial produces no marker")
	}
	vm.ClearInterrupt()
}

// Each method's RESPONSE bind (snapshot/revision from the tool's own
// structured payload) applies to the window state before the value returns:
// the next element action must ride the latest bind, per method. A dropped
// bind silently re-sends a stale token.
func TestCuaResponseBindRides(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	clicks := 0
	click := func(args map[string]any) *mcp.CallToolResult {
		clicks++
		if clicks == 1 { // the bind source for the element-addressed type
			return okResult("✅ click", map[string]any{"snapshot_id": "s00000003", "ui_tree_revision": float64(7)})
		}
		return okResult("✅ click", nil)
	}
	ct := newCuaTest(t, map[string]handlerFunc{
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			return okResult("window_id=9 pid=7 elements=1 snapshot_id=s00000001 ui_tree_revision=5\n\n- [0] B",
				map[string]any{"snapshot_id": "s00000001", "ui_tree_revision": float64(5), "window_title": "T"})
		},
		"click": click,
		"type_text": func(args map[string]any) *mcp.CallToolResult {
			if _, has := args["element_token"]; has {
				return okResult("✅ Typed.", map[string]any{"snapshot_id": "s00000004", "ui_tree_revision": float64(8)})
			}
			return okResult("✅ Typed.", map[string]any{"snapshot_id": "s00000009", "ui_tree_revision": float64(13)})
		},
		"set_value": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Set.", map[string]any{"snapshot_id": "s00000005", "ui_tree_revision": float64(9)})
		},
		"press_key": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Sent.", map[string]any{"snapshot_id": "s00000006", "ui_tree_revision": float64(10)})
		},
		"hotkey": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Pressed.", map[string]any{"snapshot_id": "s00000007", "ui_tree_revision": float64(11)})
		},
		"scroll": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Scrolled.", map[string]any{"snapshot_id": "s00000008", "ui_tree_revision": float64(12)})
		},
	})
	_, rej := ct.runBody(`
		const d = cua.connect();
		const w = d.window(7, 9);
		w.tree();
		w.click(0);
		w.type(0, "x");
		w.click(0);
		w.setValue(0, "v");
		w.click(0);
		w.key("enter");
		w.click(0);
		w.hotkey(["ctrl", "s"]);
		w.click(0);
		w.scroll("down", 1);
		w.click(0);
		w.type(null, "y");
		w.click(0);
		return 0;
	`)
	if rej != "" {
		t.Fatalf("bind-ride flow rejected: %s", rej)
	}
	// click #0 = the plain click after tree (s1), #1 = the type's focusing
	// click (must ride click #0's OWN response bind s3), #2..#7 = the
	// interleaved clicks riding each method's response bind.
	wantClicks := []struct {
		token string
		rev   float64
	}{{"s00000001:0", 5}, {"s00000003:0", 7}, {"s00000004:0", 8}, {"s00000005:0", 9},
		{"s00000006:0", 10}, {"s00000007:0", 11}, {"s00000008:0", 12}, {"s00000009:0", 13}}
	for i, want := range wantClicks {
		a := ct.engine.argsFor(t, "click", i)
		if a["element_token"] != want.token || a["ui_tree_revision"] != want.rev {
			t.Fatalf("click #%d = token %v rev %v, want %s rev %v", i, a["element_token"], a["ui_tree_revision"], want.token, want.rev)
		}
		if a["pid"] != float64(7) || a["window_id"] != float64(9) {
			t.Fatalf("click #%d lost the window target: %#v", i, a)
		}
	}
	// The element-addressed type focused with the s3 binding its click's
	// response produced, then typed with the same binding.
	typeA := ct.engine.argsFor(t, "type_text", 0)
	if typeA["element_token"] != "s00000003:0" || typeA["ui_tree_revision"] != float64(7) || typeA["text"] != "x" {
		t.Fatalf("element type args = %#v", typeA)
	}
	// The targetless type carries only the window target and the text.
	typeB := ct.engine.argsFor(t, "type_text", 1)
	if typeB["text"] != "y" || typeB["pid"] != float64(7) || typeB["window_id"] != float64(9) {
		t.Fatalf("targetless type args = %#v", typeB)
	}
	if _, has := typeB["element_token"]; has {
		t.Fatalf("a targetless type must not carry a token: %#v", typeB)
	}
}

// applyBind renames the JS face only while its name is unset — and "unset"
// covers nil, undefined and "" (a JS-cleared name must not resurrect on a
// same-title rebind), while a real rename never overwrites a set name.
func TestCuaApplyBindNameGuard(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			structured := map[string]any{"snapshot_id": "s00000001", "ui_tree_revision": float64(5), "window_title": "T"}
			if q, _ := args["query"].(string); q == "blank" {
				structured["window_title"] = ""
				structured["snapshot_id"] = "s00000002"
				structured["ui_tree_revision"] = float64(6)
			}
			if q, _ := args["query"].(string); q == "Save" {
				structured["window_title"] = "T2"
				structured["snapshot_id"] = "s00000003"
				structured["ui_tree_revision"] = float64(7)
			}
			return okResult("window_id=9 pid=7 elements=1 snapshot_id="+structured["snapshot_id"].(string)+
				" ui_tree_revision=5\n\n- [0] B", structured)
		},
	})
	out, rej := ct.runBody(`
		const d = cua.connect();
		const w = d.window(7, 9);
		w.tree();
		const first = w.name;
		w.name = "";
		w.tree({query: "blank"});
		const second = w.name;
		w.tree();
		const third = w.name;
		const w2 = d.window(7, 10);
		w2.tree();
		w2.name = undefined;
		w2.tree({query: "Save"});
		const renamed = w2.name;
		const w3 = d.window(7, 11);
		w3.tree();
		w3.tree({query: "Save"});
		const kept = w3.name;
		const w4 = d.window(7, 12);
		w4.tree();
		w4.name = "";
		w4.tree({query: "Save"});
		const refilled = w4.name;
		return {first, second, third, renamed, kept, refilled};
	`)
	if rej != "" {
		t.Fatalf("name-guard flow rejected: %s", rej)
	}
	m := mustMap(t, out, "name guard")
	if m["first"] != "T" {
		t.Fatalf("first name = %#v, want the payload title T", m["first"])
	}
	if m["second"] != "" {
		t.Fatalf("a cleared name resurrected on a title-less rebind: %#v", m["second"])
	}
	if m["third"] != "" {
		t.Fatalf("a cleared name resurrected on a same-title rebind: %#v", m["third"])
	}
	if m["renamed"] != "T2" {
		t.Fatalf("an undefined name was not filled from the payload: %#v, want T2", m["renamed"])
	}
	if m["kept"] != "T" {
		t.Fatalf("a set name was overwritten by a new title: %#v, want T kept", m["kept"])
	}
	if m["refilled"] != "T2" {
		t.Fatalf("an empty name was not refilled from a new title: %#v, want T2", m["refilled"])
	}
}

// The element-action gate arms on BOTH halves of the observation state: a
// snapshot without a revision and a revision without a snapshot each refuse
// (a token or revision of the wrong shape would dispatch a doomed call), and
// revision 1 is a real observation (the gate is the zero value, not <=1).
func TestCuaBoundElementGate(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })

	// Revision 1 binds and rides.
	ct := newCuaTest(t, map[string]handlerFunc{
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			if _, vision := args["include_accessibility_tree"]; vision {
				return errResult("use tree() here")
			}
			return okResult("window_id=9 pid=7 elements=1 snapshot_id=s00000001 ui_tree_revision=1\n\n- [0] B",
				map[string]any{"snapshot_id": "s00000001", "ui_tree_revision": float64(1)})
		},
		"click": func(args map[string]any) *mcp.CallToolResult { return okResult("✅ click", nil) },
	})
	_, rej := ct.runBody(`const d = cua.connect(); d.window(7, 9).tree(); return d.window(7, 9).click(0);`)
	if rej != "" {
		t.Fatalf("revision-1 click rejected: %s", rej)
	}
	a := ct.engine.argsFor(t, "click", 0)
	if a["element_token"] != "s00000001:0" || a["ui_tree_revision"] != float64(1) {
		t.Fatalf("revision-1 click args = %#v", a)
	}

	// A snapshot with NO revision: the vision bind stores the snapshot, the
	// revision stays 0, and element actions refuse without dispatching.
	ct2 := newCuaTest(t, map[string]handlerFunc{
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			if _, vision := args["include_accessibility_tree"]; !vision {
				return errResult("use vision() here")
			}
			return okResult("Screenshot only", map[string]any{"snapshot_id": "s00000002"})
		},
		"click": func(args map[string]any) *mcp.CallToolResult { return okResult("✅ click", nil) },
	})
	_, rej = ct2.runBody(`const d = cua.connect(); d.window(7, 9).vision(); return d.window(7, 9).click(1);`)
	expectRejection(t, "snapshot-only gate", rej, "NO_OBSERVATION")
	if ct2.engine.saw("click") != 0 {
		t.Fatal("a revision-less observation must not dispatch")
	}

	// A revision with NO snapshot: same refusal, no dispatch.
	ct3 := newCuaTest(t, map[string]handlerFunc{
		"get_window_state": func(args map[string]any) *mcp.CallToolResult {
			if _, vision := args["include_accessibility_tree"]; !vision {
				return errResult("use vision() here")
			}
			return okResult("Screenshot only", map[string]any{"ui_tree_revision": float64(8)})
		},
		"click": func(args map[string]any) *mcp.CallToolResult { return okResult("✅ click", nil) },
	})
	_, rej = ct3.runBody(`const d = cua.connect(); d.window(7, 9).vision(); return d.window(7, 9).click(1);`)
	expectRejection(t, "revision-only gate", rej, "NO_OBSERVATION")
	if ct3.engine.saw("click") != 0 {
		t.Fatal("a snapshot-less observation must not dispatch")
	}
}

// The window-method natives carry the same interrupt probe as the desktop
// ones: a caller-driven interrupt landing during a blocking tree() reports
// through interruptReport (a timer-callback frame would otherwise eat the
// InterruptedError and end the run with output and no marker).
func TestCuaWindowSyncInterruptReport(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	entered := make(chan struct{})
	release := make(chan struct{})
	srv := mcp.NewServer(&mcp.Implementation{Name: "wedged-cua", Version: "1"}, nil)
	srv.AddTool(&mcp.Tool{Name: "get_window_state", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			close(entered)
			<-release
			return okResult("✅", map[string]any{"snapshot_id": "s00000001", "ui_tree_revision": float64(1)}), nil
		})
	host := NewHost(HostOptions{LocalEngine: func() (*mcp.Server, func() error, error) {
		return srv, func() error { return nil }, nil
	}})
	t.Cleanup(host.Close)
	vm := goja.New()
	reported := make(chan string, 4)
	host.Install(vm, func() context.Context { return context.Background() },
		func(reason string) { reported <- reason })

	done := make(chan error, 1)
	go func() {
		_, err := vm.RunString(`(function(){ const d = cua.connect(); return d.window(7, 9).tree(); })()`)
		done <- err
	}()
	<-entered
	vm.Interrupt("closing")
	close(release)
	select {
	case err := <-done:
		if _, ok := err.(*goja.InterruptedError); !ok {
			t.Fatalf("RunString err = %T (%v), want *goja.InterruptedError", err, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunString never returned after the wedge released")
	}
	select {
	case reason := <-reported:
		if !strings.Contains(reason, "closing") {
			t.Fatalf("reporter reason = %q, want one naming the interrupt", reason)
		}
	default:
		t.Fatal("the reporter stayed empty — the window-method natives' reportInterrupt is gone")
	}
	vm.ClearInterrupt()
}

// interruptReport is optional (Install tolerates nil): a pending interrupt
// on a nil-reporter scope probes silently instead of calling the nil func.
func TestCuaReportInterruptNilReporterTolerated(t *testing.T) {
	vm := goja.New()
	vm.Interrupt("closing")
	s := &scope{
		vm:              vm,
		ctxFn:           func() context.Context { return context.Background() },
		interruptReport: nil,
	}
	func() {
		defer func() {
			if p := recover(); p != nil {
				t.Fatalf("reportInterrupt with a nil reporter panicked: %v", p)
			}
		}()
		s.reportInterrupt()
	}()
	vm.ClearInterrupt()
}
