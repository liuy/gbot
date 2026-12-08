package router

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
	"github.com/liuy/gbot/pkg/cua"
	gbotmcp "github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/tool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// hostfunc.go is the `cua` global the Repl exposes: the connect() handle
// layer (desktop handle / per-window handle) over the engine MCP server —
// purely an MCP client of it, local through the go-sdk's in-memory
// transports, remote over streamable HTTP.
//
// Concurrency model: the JS-call closures and every promise callback run on
// the VM's event-loop goroutine (goja is single-threaded); the engine call
// runs on a worker goroutine as pure Go and its outcome lands back on the
// loop through a timer the loop runs. The per-window observation state is
// therefore touched only on the loop goroutine — at call time (element
// binding) and at settle time (snapshot/revision binding) — with no lock.

// platformSupportsLocal is the default platform gate: the engine's real
// backend wiring only exists on windows (everywhere else engine.New builds
// the stub, which answers nothing). HostOptions.Supported overrides it. It
// gates only the local binding — a remote connect(url) is a pure MCP client
// dial with no platform dependency.
var platformSupportsLocal = runtime.GOOS == "windows"

// Host is the daemon-lifetime cua host: the shared connection cache plus
// the per-VM object graphs Install builds. A mount that failed to build
// never installs a global, so a zero-host process has no surface at all.
type Host struct {
	r         *Router
	supported bool
}

// HostOptions configures NewHost; zero values are working defaults.
type HostOptions struct {
	LocalEngine    func() (*mcp.Server, func() error, error)
	ConnectTimeout time.Duration
	RequestTimeout time.Duration
	// Dial overrides the transport dial (tests inject fakes).
	Dial func(ctx context.Context, d cua.Desktop) (*mcp.ClientSession, transportCloser, string, error)
	// Supported overrides the platform gate (nil → windows build): on a
	// gated host the global still installs but every call rejects with
	// DESKTOP_UNREACHABLE: local cua unsupported on this platform.
	Supported *bool
}

// NewHost builds the host over a fresh connection cache.
func NewHost(opts HostOptions) *Host {
	supported := platformSupportsLocal
	if opts.Supported != nil {
		supported = *opts.Supported
	}
	return &Host{r: New(Options{
		LocalEngine:    opts.LocalEngine,
		ConnectTimeout: opts.ConnectTimeout,
		RequestTimeout: opts.RequestTimeout,
		Dial:           opts.Dial,
	}), supported: supported}
}

// Close drops every cached connection. The daemon wires this into
// Instance.CuaShutdown ahead of the engine's own release.
func (h *Host) Close() { h.r.Close() }

// loopRunner is the slice of the repl's event loop the host needs: the
// timer-driven settles. *eventloop.EventLoop satisfies it (a settle
// scheduled after Terminate never runs — the same fate an unawaited promise
// earns anyway).
type loopRunner interface {
	SetTimeout(fn func(vm *goja.Runtime), delay time.Duration) *eventloop.Timer
	ClearTimeout(t *eventloop.Timer)
}

// scope is one VM's object graph: the goja handle/window objects belong to
// exactly one runtime, so the memo caches are per scope while the
// connection cache (host) is shared across sessions. Everything below is
// touched only on the loop goroutine.
type scope struct {
	host *Host
	vm   *goja.Runtime
	loop loopRunner
	// ctxFn hands back the current Execute's context (it carries the image
	// sink and the deadline). Called on the loop goroutine at call time.
	ctxFn func() context.Context
	// interruptReport surfaces a VM interrupt that lands in a settle
	// boundary (Execute budget, Close, the terminate action) — RunString
	// answers it as a return error the boundary would otherwise discard,
	// leaving the caller empty output with no error. nil tolerated (tests
	// without an output buffer).
	interruptReport func(reason string)

	handles map[string]*goja.Object
	windows map[string]*goja.Object

	// pending counts in-flight calls. keepAlive is the noop timer holding
	// the repl's Run-based loop open while it is above zero. It is scheduled
	// through the VM's own setTimeout when available so its run-loop count
	// rises synchronously at spawn time — the Go-side loop.SetTimeout
	// defers that to an aux job, and a continuation resumed by a plain JS
	// timer can observe the transient zero and exit the run loop before the
	// aux lands, stranding the in-flight call. Loop-goroutine-only (spawn
	// and settle run there).
	pending   int
	keepAlive *eventloop.Timer
}

// Install registers the `cua` global on vm. Runs on the loop goroutine
// (registerGlobals calls this from loop.Run). interruptReport may be nil.
func (h *Host) Install(vm *goja.Runtime, loop loopRunner, ctxFn func() context.Context, interruptReport func(reason string)) {
	s := &scope{host: h, vm: vm, loop: loop, ctxFn: ctxFn, interruptReport: interruptReport,
		handles: map[string]*goja.Object{}, windows: map[string]*goja.Object{}}
	obj := vm.NewObject()
	_ = obj.Set("connect", func(call goja.FunctionCall) goja.Value {
		// stringArg runs on the loop goroutine; only the dial moves to the
		// worker.
		url := s.stringArg(call, 0)
		ctx := s.ctxFn()
		promise, resolve, reject := s.vm.NewPromise()
		s.spawn(nil, nil, resolve, reject, func() (*callOutcome, error) { return s.connectRun(url, ctx) })
		return s.vm.ToValue(promise)
	})
	_ = vm.Set("cua", obj)
}

// ── connect (the sole entry) ─────────────────────────────────────────────────

// remoteDesktop parses a connect(raw) argument into the Desktop it dials.
// The endpoint keeps the url's scheme and host, and its path when one is
// given (one trailing "/" trimmed — the engine mounts the exact route, and
// a verbatim "/cua/" would 404 into a misleading DESKTOP_UNREACHABLE; else
// the daemon's fixed /cua mount); the name is host:port — the connection
// cache and the handle identity key off it.
func remoteDesktop(raw string) (cua.Desktop, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return cua.Desktop{}, &codedError{fmt.Sprintf(
			"invalid_arguments: connect(url) needs an http(s) URL with a host, got %q", raw)}
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/cua"
	} else {
		u.Path = strings.TrimSuffix(u.Path, "/")
	}
	return cua.Desktop{Name: u.Host, Host: u.Scheme + "://" + u.Host + u.Path}, nil
}

// connectRun dials the binding and reports the desktop it bound. No argument
// binds the machine's own desktop (the in-process engine); a URL binds a
// remote daemon's streamable-HTTP endpoint. The dial is eager and its
// failure is the coded rejection — the caller re-connects, there is no
// auto-reconnect.
func (s *scope) connectRun(url string, ctx context.Context) (*callOutcome, error) {
	d := cua.DefaultDesktops()[0]
	if url != "" {
		remote, err := remoteDesktop(url)
		if err != nil {
			return nil, err
		}
		d = remote
	} else if err := s.platformGate(); err != nil {
		return nil, err
	}
	if _, err := s.host.r.connFor(ctx, d); err != nil {
		return nil, &codedError{translateError(err.Error())}
	}
	// The handle object is built at settle time (finish): goja object
	// construction is loop-goroutine-only, and this runs on the worker.
	return &callOutcome{finish: func() any {
		key := connectionKey(d)
		if obj, ok := s.handles[key]; ok {
			return obj
		}
		obj := s.makeHandle(d.Name, "connected", d.Host)
		s.handles[key] = obj
		return obj
	}}, nil
}

// makeHandle builds the per-desktop JS handle: identity fields, the async
// methods, and the synchronous window() constructor.
func (s *scope) makeHandle(name, status, host string) *goja.Object {
	h := s.vm.NewObject()
	_ = h.Set("name", name)
	_ = h.Set("status", status)
	_ = h.Set("host", host)
	d := cua.Desktop{Name: name, Host: host}
	_ = h.Set("apps", s.async(func(args []any, ctx context.Context) (*callOutcome, error) {
		res, err := drive(ctx, s.host.r, d, "list_apps", nil)
		if err != nil {
			return nil, err
		}
		apps, _ := res.structured["apps"].([]any)
		return &callOutcome{value: append([]any{}, apps...)}, nil
	}))
	_ = h.Set("windows", s.async(func(args []any, ctx context.Context) (*callOutcome, error) {
		res, err := drive(ctx, s.host.r, d, "list_windows", map[string]any{"on_screen_only": false})
		if err != nil {
			return nil, err
		}
		raw, ok := res.structured["windows"].([]any)
		if !ok {
			return nil, errors.New("DRIVER_ERROR: list_windows returned no structured windows")
		}
		rows := make([]any, 0, len(raw))
		for _, w := range raw {
			m, ok := w.(map[string]any)
			if !ok {
				continue
			}
			rows = append(rows, map[string]any{
				"app":       m["app_name"],
				"pid":       m["pid"],
				"title":     m["title"],
				"window_id": m["window_id"],
				"on_screen": m["is_on_screen"],
				"bounds":    m["bounds"],
			})
		}
		return &callOutcome{value: rows}, nil
	}))
	_ = h.Set("start", s.async(func(args []any, ctx context.Context) (*callOutcome, error) {
		return s.launchRun(args, d, ctx)
	}))
	_ = h.Set("vision", s.async(func(args []any, ctx context.Context) (*callOutcome, error) {
		res, err := drive(ctx, s.host.r, d, "get_desktop_state", nil)
		if err != nil {
			return nil, err
		}
		return &callOutcome{sunk: sinkImages(ctx, res.images)}, nil
	}))
	_ = h.Set("cursor", s.async(func(args []any, ctx context.Context) (*callOutcome, error) {
		res, err := drive(ctx, s.host.r, d, "get_cursor_position", nil)
		if err != nil {
			return nil, err
		}
		return &callOutcome{value: res.structured}, nil
	}))
	_ = h.Set("screenSize", s.async(func(args []any, ctx context.Context) (*callOutcome, error) {
		res, err := drive(ctx, s.host.r, d, "get_screen_size", nil)
		if err != nil {
			return nil, err
		}
		return &callOutcome{value: res.structured}, nil
	}))
	_ = h.Set("window", func(call goja.FunctionCall) goja.Value {
		return s.windowObject(d, s.numArg(call.Argument(0)), s.numArg(call.Argument(1)))
	})
	_ = h.Set("stop", s.async(func(args []any, ctx context.Context) (*callOutcome, error) {
		pid, _ := toFloat(args[0])
		engineArgs := map[string]any{"pid": uint32(pid)}
		if len(args) > 1 {
			if mode, ok := args[1].(string); ok && mode != "" {
				engineArgs["mode"] = mode
			}
		}
		res, err := drive(ctx, s.host.r, d, "stop_app", engineArgs)
		if err != nil {
			return nil, err
		}
		return &callOutcome{value: map[string]any{"dispatched": true, "detail": res.text}}, nil
	}))
	return h
}

// launchArgs maps the harness's launch surface onto launch_app's schema:
// exactly one target key, resolved once (a path-shaped target wins over
// opts.path), plus the window-wait controls.
func launchArgs(target string, opts map[string]any) map[string]any {
	args := map[string]any{}
	str := func(key string) string {
		v, _ := opts[key].(string)
		return v
	}
	switch {
	case pathRe.MatchString(target):
		args["path"] = target
	case str("aumid") != "":
		args["aumid"] = str("aumid")
	case str("launchPath") != "":
		args["launch_path"] = str("launchPath")
	case str("path") != "":
		args["path"] = str("path")
	default:
		args["name"] = target
	}
	if str("bundleID") != "" {
		args["bundle_id"] = str("bundleID")
	}
	if extra, ok := opts["args"].([]any); ok && len(extra) > 0 {
		parts := make([]string, 0, len(extra))
		for _, a := range extra {
			parts = append(parts, fmt.Sprint(a))
		}
		args["additional_arguments"] = parts
	}
	if opts["startMinimized"] == true {
		args["start_minimized"] = true
	}
	// Default false: the launch waits for the app's windows, so the verdict
	// carries them. true skips the wait — one immediate real-pid resolution
	// pass still runs, so a windowless launch is an honest ok:false rather
	// than ok:true with empty windows.
	expectWindow := false
	if v, ok := opts["expectWindow"].(bool); ok {
		expectWindow = v
	}
	args["expect_window"] = expectWindow
	if ms, ok := toFloat(opts["resolveTimeoutMs"]); ok && ms > 0 {
		args["resolve_timeout_ms"] = int64(ms)
	}
	return args
}

var pathRe = regexp.MustCompile(`^([A-Za-z]:\\|\\\\)`)

func (s *scope) launchRun(args []any, d cua.Desktop, ctx context.Context) (*callOutcome, error) {
	target, _ := args[0].(string)
	var opts map[string]any
	if len(args) > 1 {
		opts, _ = args[1].(map[string]any)
	}
	if opts == nil {
		opts = map[string]any{}
	}
	res, err := drive(ctx, s.host.r, d, "start_app", launchArgs(target, opts))
	if err != nil {
		return nil, err
	}
	v := res.structured
	windows, ok := v["windows"].([]any)
	if !ok {
		windows = []any{}
	}
	verdict := map[string]any{
		"ok":      v["ok"] == true,
		"pid":     v["pid"],
		"name":    v["name"],
		"windows": windows,
	}
	if reason, ok := v["reason"].(string); ok {
		verdict["reason"] = reason
	}
	// The returned pid is the window owner; a stub handoff (the launch pid
	// did not end up owning the window) is reported so the caller knows the
	// pid it got is not the pid the launch spawned.
	if v["pid_redirected"] == true {
		verdict["pid_redirected"] = true
		if orig, ok := v["original_pid"]; ok {
			verdict["original_pid"] = orig
		}
	}
	return &callOutcome{value: verdict}, nil
}

// ── window handles ───────────────────────────────────────────────────────────

// windowState is one window's observation state: the snapshot id and tree
// revision every element action sends, so a stale index surfaces as a coded
// STALE_ELEMENT instead of a wrong click. pid/windowID are fixed at
// construction; the mutable triple is guarded by mu because the settle
// side writes it on the loop goroutine while a worker's element binding
// reads it.
type windowState struct {
	mu sync.Mutex

	desktop    cua.Desktop
	pid        uint32
	windowID   uint64
	snapshotID string
	revision   uint64
	title      string
}

// obsUpdate is the observation delta a worker produced; the settle callback
// applies it before the promise resolves.
type obsUpdate struct {
	snapshotID string
	revision   float64
	hasRev     bool
	title      string
}

// windowObject memoizes the JS window per (desktop, pid, wid).
func (s *scope) windowObject(d cua.Desktop, pid, wid float64) *goja.Object {
	key := d.Name + "|" + fmt.Sprint(pid) + "|" + fmt.Sprint(wid)
	if obj, ok := s.windows[key]; ok {
		return obj
	}
	st := &windowState{desktop: d, pid: uint32(pid), windowID: uint64(wid)}
	w := s.vm.NewObject()
	_ = w.Set("pid", pid)
	_ = w.Set("window_id", wid)
	_ = w.Set("tree", s.windowAsync(st, w, s.treeRun))
	_ = w.Set("vision", s.windowAsync(st, w, s.windowVisionRun))
	_ = w.Set("click", s.windowAsync(st, w, s.clickRun))
	_ = w.Set("type", s.windowAsync(st, w, s.typeRun))
	_ = w.Set("setValue", s.windowAsync(st, w, s.setValueRun))
	_ = w.Set("key", s.windowAsync(st, w, s.keyRun))
	_ = w.Set("hotkey", s.windowAsync(st, w, s.hotkeyRun))
	_ = w.Set("scroll", s.windowAsync(st, w, s.scrollRun))
	_ = w.Set("zoom", s.windowAsync(st, w, s.zoomRun))
	_ = w.Set("drag", s.windowAsync(st, w, s.dragRun))
	_ = w.Set("toFront", s.windowAsync(st, w, s.toFrontRun))
	s.windows[key] = w
	return w
}

// windowAsync wraps one window method: the closure exports the arguments on
// the loop goroutine, the body runs on a worker, and the settle applies the
// observation delta to st + the JS object before the promise resolves.
func (s *scope) windowAsync(st *windowState, obj *goja.Object,
	run func(args []any, st *windowState, ctx context.Context) (*callOutcome, error)) func(goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		args := s.exportArgs(call)
		ctx := s.ctxFn()
		promise, resolve, reject := s.vm.NewPromise()
		s.spawn(st, obj, resolve, reject, func() (*callOutcome, error) { return run(args, st, ctx) })
		return s.vm.ToValue(promise)
	}
}

// ── the async machinery ──────────────────────────────────────────────────────

// sunkImage is one image block normalized for the repl evidence queue.
type sunkImage struct{ mime, data string }

// callOutcome is what a worker hands back to the loop: the resolved value,
// the images for the evidence queue, and the observation delta to apply.
// finish, when non-nil, produces the resolved value at settle time — it runs
// on the loop goroutine, which is the only place a goja object may be built
// (connect's handle).
type callOutcome struct {
	value  any
	sunk   []sunkImage
	bind   *obsUpdate
	finish func() any
}

// async wraps a desktop-level method: export the JS arguments on the loop
// goroutine, run the body on a worker, settle the promise on the loop.
func (s *scope) async(fn func(args []any, ctx context.Context) (*callOutcome, error)) func(goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		args := s.exportArgs(call)
		ctx := s.ctxFn()
		promise, resolve, reject := s.vm.NewPromise()
		s.spawn(nil, nil, resolve, reject, func() (*callOutcome, error) { return fn(args, ctx) })
		return s.vm.ToValue(promise)
	}
}

// keepAliveTTL bounds the noop timer holding the repl's Run-based loop open
// while a cua call is in flight. It only has to outlive the longest Execute
// (@timeout caps at 10 min) and RunHook dispatch; if bookkeeping ever lost a
// clear, the TTL — not a hang — would be the failure mode.
const keepAliveTTL = 20 * time.Minute

// spawn runs the body on a worker goroutine and settles its promise on the
// loop goroutine. Two mechanics make this work with the repl's Run-based
// event loop (whose run only pumps while a timer is pending):
//   - a noop keep-alive timer holds the loop open from call time until the
//     last settle, so the engine call never strands a suspended `await`;
//   - the settle pumps a top-level boundary after resolving, because goja
//     runs a promise's awaiter only when control next crosses back into the
//     runtime — resolution from Go alone leaves the continuation queued.
func (s *scope) spawn(st *windowState, obj *goja.Object, resolve, reject func(reason any) error, fn func() (*callOutcome, error)) {
	// All bookkeeping below runs on the loop goroutine (this closure, the
	// settle timers, the keep-alive noop) — no lock.
	s.pending++
	if s.keepAlive == nil {
		// Prefer the VM's own setTimeout: the eventloop's JS-side schedule
		// increments its run-loop count synchronously here, so the loop
		// cannot exit on a transient zero between a resumed continuation and
		// the aux job a Go-side SetTimeout would defer the count to.
		if setTimeout, ok := goja.AssertFunction(s.vm.Get("setTimeout")); ok {
			noop := func(goja.FunctionCall) goja.Value { return goja.Undefined() }
			if val, callErr := setTimeout(goja.Undefined(), s.vm.ToValue(noop), s.vm.ToValue(keepAliveTTL.Milliseconds())); callErr == nil && val != nil {
				timer, _ := val.Export().(*eventloop.Timer)
				s.keepAlive = timer
			}
		}
		if s.keepAlive == nil {
			s.keepAlive = s.loop.SetTimeout(func(*goja.Runtime) {}, keepAliveTTL)
		}
	}
	go func() {
		out, err := guarded(fn)
		s.loop.SetTimeout(func(vm *goja.Runtime) {
			s.pending--
			if err != nil {
				_ = reject(vm.NewGoError(err))
			} else {
				_ = resolve(s.settle(out, st, obj))
			}
			// The boundary that runs the awaiter. A pending VM interrupt
			// (Execute budget, Close, the terminate action) surfaces HERE as
			// RunString's return error: the run is over either way, but
			// discarding it left the caller empty output with no error
			// (a flow whose output vanished with no error died exactly this
			// way).
			if _, runErr := vm.RunString("0"); runErr != nil {
				if _, interrupted := runErr.(*goja.InterruptedError); interrupted &&
					s.interruptReport != nil && s.ctxFn().Err() == nil {
					// A budget/cancel interrupt is reported by Session's
					// deadline marker against its own ctx; report only the
					// caller-driven ones (Close, terminate) whose shape the
					// session cannot see.
					s.interruptReport(runErr.Error())
				}
			}
			if s.pending == 0 && s.keepAlive != nil {
				s.loop.ClearTimeout(s.keepAlive)
				s.keepAlive = nil
			}
		}, 0)
	}()
}

// guarded recovers a panicking worker body (a Dial that panics unwinds
// here): the SDK runs engine handlers on async goroutines and the worker is
// bare, so an unrecovered panic would kill the daemon. The panic surfaces
// as the same coded rejection any other failure produces.
func guarded(fn func() (*callOutcome, error)) (out *callOutcome, err error) {
	defer func() {
		if p := recover(); p != nil {
			out, err = nil, &codedError{fmt.Sprintf("DRIVER_ERROR: cua internal error: %v", p)}
		}
	}()
	return fn()
}

// settle drains the outcome into the session: images into the evidence
// queue (nil when this Execute collects none), the observation delta into
// the window state, then the resolved value. Runs on the loop goroutine.
func (s *scope) settle(out *callOutcome, st *windowState, obj *goja.Object) any {
	sink := tool.ImageSinkFrom(s.ctxFn())
	for _, img := range out.sunk {
		sink.AddImage(img.mime, img.data)
	}
	if out.bind != nil && st != nil {
		applyBind(st, out.bind, obj)
	}
	if out.finish != nil {
		return out.finish()
	}
	return out.value
}

// applyBind updates the window's observation state and the JS face's name.
func applyBind(st *windowState, u *obsUpdate, obj *goja.Object) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if u.snapshotID != "" {
		st.snapshotID = u.snapshotID
	}
	if u.hasRev {
		st.revision = uint64(u.revision)
	}
	if u.title != "" && u.title != st.title {
		st.title = u.title
		if obj != nil {
			if cur := obj.Get("name"); cur == nil || cur == goja.Undefined() || cur.String() == "" {
				_ = obj.Set("name", st.title)
			}
		}
	}
}

// exportArgs snapshots the JS call's arguments as plain Go values (safe:
// Export runs on the loop goroutine).
func (s *scope) exportArgs(call goja.FunctionCall) []any {
	args := make([]any, 0, len(call.Arguments))
	for _, a := range call.Arguments {
		args = append(args, a.Export())
	}
	return args
}

func (s *scope) stringArg(call goja.FunctionCall, i int) string {
	if i >= len(call.Arguments) {
		return ""
	}
	v, _ := call.Arguments[i].Export().(string)
	return v
}

// numArg converts a JS number argument.
func (s *scope) numArg(v goja.Value) float64 {
	f, _ := toFloat(v.Export())
	return f
}

// toFloat widens a JS-exported number: goja hands integral values back as
// int and fractions as float64.
func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

// optsArg returns args[i] as an options object (nil when absent).
func optsArg(args []any, i int) map[string]any {
	if i >= len(args) {
		return nil
	}
	m, _ := args[i].(map[string]any)
	return m
}

// ── worker side (pure Go — no goja values cross this line) ──────────────────

// engineResult is one parsed tools/call response.
type engineResult struct {
	text       string
	structured map[string]any
	images     []*mcp.ImageContent
}

// drive runs one tools/call against `d` through the shared connection
// cache. An isError result and a transport failure both become coded
// errors.
func drive(ctx context.Context, r *Router, d cua.Desktop, name string, args map[string]any) (*engineResult, error) {
	res, err := r.call(ctx, d, name, args)
	if err != nil {
		return nil, &codedError{translateError(err.Error())}
	}
	out := &engineResult{}
	var texts []string
	if res != nil {
		for _, content := range res.Content {
			switch b := content.(type) {
			case *mcp.TextContent:
				texts = append(texts, b.Text)
			case *mcp.ImageContent:
				out.images = append(out.images, b)
			}
		}
		if m, ok := res.StructuredContent.(map[string]any); ok {
			out.structured = m
		}
	}
	out.text = strings.Join(texts, "\n")
	if res != nil && res.IsError {
		return nil, &codedError{translateError(out.text)}
	}
	return out, nil
}

// sinkImages normalizes one call's image blocks for the evidence queue:
// the engine puts raw image bytes in Data (the SDK base64-encodes on the
// wire), gbot's own MCP clients carry raw bytes, and both go through the
// shared resize/MIME-sniff path before AddImage.
func sinkImages(ctx context.Context, imgs []*mcp.ImageContent) []sunkImage {
	if len(imgs) == 0 {
		return nil
	}
	sink := tool.ImageSinkFrom(ctx)
	if sink == nil {
		return nil
	}
	out := make([]sunkImage, 0, len(imgs))
	for _, img := range imgs {
		raw, ok := normalizeImageBytes(img.Data)
		if !ok {
			continue
		}
		for _, tr := range gbotmcp.TransformResultContent(
			&mcp.ImageContent{Data: raw, MIMEType: img.MIMEType}, "cua") {
			if tr.Type == gbotmcp.MCPResultImage {
				out = append(out, sunkImage{mime: tr.MIMEType, data: tr.RawData})
			}
		}
	}
	return out
}

// normalizeImageBytes accepts raw image bytes or the base64 text some
// senders put in the block. An all-base64-alphabet block decodes; anything
// else is already raw (an image's magic bytes are never in the alphabet).
func normalizeImageBytes(data []byte) ([]byte, bool) {
	if len(data) == 0 {
		return nil, false
	}
	if !isAllBase64(data) {
		return data, true
	}
	dec, err := base64.StdEncoding.DecodeString(string(data))
	if err != nil {
		return data, true
	}
	return dec, true
}

func isAllBase64(data []byte) bool {
	for _, c := range data {
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' ||
			c == '+' || c == '/' || c == '=' || c == '\n' || c == '\r' {
			continue
		}
		return false
	}
	return true
}

// ── window method bodies (worker side; st is read here only through the
// args the loop-goroutine closure already prepared — see windowAsync) ────────

// boundElement is the element argument prepared from the window's latest
// observation. NO_OBSERVATION before any bind.
func (st *windowState) boundElement(target float64) (map[string]any, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.snapshotID == "" || st.revision == 0 {
		return nil, errors.New("NO_OBSERVATION: no observation state for this window — call tree() or vision() first")
	}
	return map[string]any{
		"element_token":    st.snapshotID + ":" + fmt.Sprint(int64(target)),
		"ui_tree_revision": st.revision,
	}, nil
}

func (s *scope) treeRun(args []any, st *windowState, ctx context.Context) (*callOutcome, error) {
	extra := map[string]any{}
	if opts := optsArg(args, 0); opts != nil {
		if q, ok := opts["query"].(string); ok && q != "" {
			extra["query"] = q
		}
		if n, ok := toFloat(opts["maxElements"]); ok {
			extra["max_elements"] = int64(n)
		}
		if n, ok := toFloat(opts["maxDepth"]); ok {
			extra["max_depth"] = int64(n)
		}
	}
	full := map[string]any{"pid": st.pid, "window_id": st.windowID, "include_screenshot": false}
	maps.Copy(full, extra)
	res, err := drive(ctx, s.host.r, st.desktop, "get_window_state", full)
	if err != nil {
		return nil, err
	}
	bind := bindFrom(res.structured)
	if bind.snapshotID == "" {
		// Header-regex fallback: window_id=H pid=P … snapshot_id=sXXXXXXXX ui_tree_revision=R
		if m := headerRe.FindStringSubmatch(res.text); m != nil {
			bind.snapshotID = m[1]
			bind.revision, bind.hasRev = parseUint(m[2]), true
		}
	}
	if bind.snapshotID == "" {
		return nil, errors.New("DRIVER_ERROR: get_window_state response carries no snapshot_id — cannot bind element actions")
	}
	return &callOutcome{value: res.text, bind: bind}, nil
}

var headerRe = regexp.MustCompile(`snapshot_id=(s[0-9a-f]{8})\s+ui_tree_revision=(\d+)`)

// parseUint reads the header regex's digits-only capture.
func parseUint(s string) float64 {
	var n int64
	for _, c := range s {
		n = n*10 + int64(c-'0')
	}
	return float64(n)
}

// bindFrom extracts the observation delta from a get_window_state payload.
func bindFrom(structured map[string]any) *obsUpdate {
	u := &obsUpdate{}
	if id, ok := structured["snapshot_id"].(string); ok {
		u.snapshotID = id
	}
	if rev, ok := structured["ui_tree_revision"].(float64); ok {
		u.revision, u.hasRev = rev, true
	}
	if title, ok := structured["window_title"].(string); ok {
		u.title = title
	}
	return u
}

func (s *scope) windowVisionRun(_ []any, st *windowState, ctx context.Context) (*callOutcome, error) {
	res, err := drive(ctx, s.host.r, st.desktop, "get_window_state", map[string]any{
		"pid": st.pid, "window_id": st.windowID, "include_accessibility_tree": false,
	})
	if err != nil {
		return nil, err
	}
	return &callOutcome{sunk: sinkImages(ctx, res.images), bind: bindFrom(res.structured)}, nil
}

// clickArgs resolves the click target at call time: a row number bound to
// the latest observation, or screenshot-pixel coordinates from {x, y}.
func clickArgs(st *windowState, target any) (map[string]any, error) {
	args := map[string]any{"pid": st.pid, "window_id": st.windowID}
	switch {
	case isNumber(target):
		el, err := st.boundElement(mustNumber(target))
		if err != nil {
			return nil, err
		}
		maps.Copy(args, el)
	case target == nil:
		return nil, &codedError{"invalid_arguments: click target must be an element index or {x, y}"}
	default:
		if _, ok := target.(map[string]any); !ok {
			return nil, &codedError{"invalid_arguments: click target must be an element index or {x, y}"}
		}
		m := target.(map[string]any)
		args["x"] = m["x"]
		args["y"] = m["y"]
	}
	return args, nil
}

// isNumber reports a JS-exported number (goja hands integral values back as
// int); mustNumber converts one.
func isNumber(v any) bool {
	_, ok := toFloat(v)
	return ok
}

func mustNumber(v any) float64 {
	f, _ := toFloat(v)
	return f
}

func (s *scope) clickRun(args []any, st *windowState, ctx context.Context) (*callOutcome, error) {
	full, err := clickArgs(st, args[0])
	if err != nil {
		return nil, err
	}
	if opts := optsArg(args, 1); opts != nil {
		if v, ok := opts["button"].(string); ok && v != "" {
			full["button"] = v
		}
		if n, ok := toFloat(opts["count"]); ok && n > 0 {
			full["count"] = int64(n)
		}
		if v, ok := opts["action"].(string); ok && v != "" {
			full["action"] = v
		}
	}
	res, err := drive(ctx, s.host.r, st.desktop, "click", full)
	if err != nil {
		return nil, err
	}
	return &callOutcome{value: res.text, bind: bindFrom(res.structured)}, nil
}

func (s *scope) typeRun(args []any, st *windowState, ctx context.Context) (*callOutcome, error) {
	target := args[0]
	text, _ := args[1].(string)
	button := ""
	if opts := optsArg(args, 2); opts != nil {
		button, _ = opts["button"].(string)
	}
	if isNumber(target) {
		// One element binding serves both the focusing click and the type:
		// the click's own response bind cannot add anything the tree read
		// did not already have.
		el, err := st.boundElement(mustNumber(target))
		if err != nil {
			return nil, err
		}
		clickFull := map[string]any{"pid": st.pid, "window_id": st.windowID}
		maps.Copy(clickFull, el)
		if button != "" {
			clickFull["button"] = button
		}
		if _, err := drive(ctx, s.host.r, st.desktop, "click", clickFull); err != nil {
			return nil, err
		}
		full := map[string]any{"pid": st.pid, "window_id": st.windowID, "text": text}
		maps.Copy(full, el)
		res, err := drive(ctx, s.host.r, st.desktop, "type_text", full)
		if err != nil {
			return nil, err
		}
		return &callOutcome{value: res.text, bind: bindFrom(res.structured)}, nil
	}
	res, err := drive(ctx, s.host.r, st.desktop, "type_text", map[string]any{
		"pid": st.pid, "window_id": st.windowID, "text": text,
	})
	if err != nil {
		return nil, err
	}
	return &callOutcome{value: res.text, bind: bindFrom(res.structured)}, nil
}

func (s *scope) setValueRun(args []any, st *windowState, ctx context.Context) (*callOutcome, error) {
	target, _ := toFloat(args[0])
	value, _ := args[1].(string)
	el, err := st.boundElement(target)
	if err != nil {
		return nil, err
	}
	full := map[string]any{"pid": st.pid, "window_id": st.windowID, "value": value}
	maps.Copy(full, el)
	res, err := drive(ctx, s.host.r, st.desktop, "set_value", full)
	if err != nil {
		return nil, err
	}
	return &callOutcome{value: res.text, bind: bindFrom(res.structured)}, nil
}

func (s *scope) keyRun(args []any, st *windowState, ctx context.Context) (*callOutcome, error) {
	key, _ := args[0].(string)
	full := map[string]any{"pid": st.pid, "window_id": st.windowID, "key": key}
	if opts := optsArg(args, 1); opts != nil {
		if mods, ok := opts["modifiers"].([]any); ok && len(mods) > 0 {
			full["modifiers"] = mods
		}
		if el, ok := toFloat(opts["element"]); ok {
			bound, err := st.boundElement(el)
			if err != nil {
				return nil, err
			}
			maps.Copy(full, bound)
		}
	}
	res, err := drive(ctx, s.host.r, st.desktop, "press_key", full)
	if err != nil {
		return nil, err
	}
	return &callOutcome{value: res.text, bind: bindFrom(res.structured)}, nil
}

func (s *scope) hotkeyRun(args []any, st *windowState, ctx context.Context) (*callOutcome, error) {
	keys, _ := args[0].([]any)
	if len(keys) < 2 {
		return nil, errors.New("hotkey needs at least two keys, e.g. await w.hotkey(['ctrl','s'])")
	}
	res, err := drive(ctx, s.host.r, st.desktop, "hotkey", map[string]any{
		"pid": st.pid, "window_id": st.windowID, "keys": keys,
	})
	if err != nil {
		return nil, err
	}
	return &callOutcome{value: res.text, bind: bindFrom(res.structured)}, nil
}

func (s *scope) scrollRun(args []any, st *windowState, ctx context.Context) (*callOutcome, error) {
	direction, _ := args[0].(string)
	amount := 3.0
	if len(args) > 1 {
		if n, ok := toFloat(args[1]); ok && n > 0 {
			amount = n
		}
	}
	full := map[string]any{"pid": st.pid, "window_id": st.windowID, "direction": direction, "amount": int64(amount)}
	if opts := optsArg(args, 2); opts != nil {
		if v, ok := opts["by"].(string); ok && v != "" {
			full["by"] = v
		}
		if el, ok := toFloat(opts["element"]); ok {
			bound, err := st.boundElement(el)
			if err != nil {
				return nil, err
			}
			maps.Copy(full, bound)
		} else if x, ok := toFloat(opts["x"]); ok {
			if y, ok := toFloat(opts["y"]); ok {
				full["x"], full["y"] = x, y
			}
		}
	}
	res, err := drive(ctx, s.host.r, st.desktop, "scroll", full)
	if err != nil {
		return nil, err
	}
	return &callOutcome{value: res.text, bind: bindFrom(res.structured)}, nil
}

func (s *scope) zoomRun(args []any, st *windowState, ctx context.Context) (*callOutcome, error) {
	num := func(i int) float64 {
		if i < len(args) {
			v, _ := toFloat(args[i])
			return v
		}
		return 0
	}
	res, err := drive(ctx, s.host.r, st.desktop, "zoom", map[string]any{
		"pid": st.pid, "window_id": st.windowID,
		"x1": num(0), "y1": num(1), "x2": num(2), "y2": num(3),
	})
	if err != nil {
		return nil, err
	}
	return &callOutcome{value: res.text, sunk: sinkImages(ctx, res.images)}, nil
}

// dragRun maps w.drag(fromX, fromY, toX, toY, opts?) onto the drag tool. The
// coordinates speak the same delivered-screenshot pixels w.click({x, y})
// does — the engine's BitmapToScreen does the window-local→screen mapping,
// the handle forwards them untouched.
func (s *scope) dragRun(args []any, st *windowState, ctx context.Context) (*callOutcome, error) {
	coord := func(i int) (float64, bool) {
		if i < len(args) {
			return toFloat(args[i])
		}
		return 0, false
	}
	fx, ok1 := coord(0)
	fy, ok2 := coord(1)
	tx, ok3 := coord(2)
	ty, ok4 := coord(3)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return nil, &codedError{"invalid_arguments: drag needs fromX, fromY, toX, toY numbers"}
	}
	full := map[string]any{
		"pid": st.pid, "window_id": st.windowID,
		"from_x": fx, "from_y": fy, "to_x": tx, "to_y": ty,
	}
	if opts := optsArg(args, 4); opts != nil {
		if n, ok := toFloat(opts["durationMs"]); ok {
			full["duration_ms"] = int64(n)
		}
		if n, ok := toFloat(opts["steps"]); ok {
			full["steps"] = int64(n)
		}
		if v, ok := opts["button"].(string); ok && v != "" {
			full["button"] = v
		}
		if mods, ok := opts["modifier"].([]any); ok && len(mods) > 0 {
			full["modifier"] = mods
		}
		if v, ok := opts["fromZoom"].(bool); ok {
			full["from_zoom"] = v
		}
	}
	res, err := drive(ctx, s.host.r, st.desktop, "drag", full)
	if err != nil {
		return nil, err
	}
	return &callOutcome{value: res.text, bind: bindFrom(res.structured)}, nil
}

// ── toFront: the one handle method whose tool consumes a raw hwnd ────────────

// staleHwndRe matches the backend's IsWindow refusal — the handle's hwnd died
// between construction and the call.
var staleHwndRe = regexp.MustCompile(`hwnd 0x[0-9a-fA-F]+ is not a valid window`)

// toFrontRun drives bring_to_front with the top-level hwnd for (pid,
// window_id), resolved at call time: window_id IS the hwnd, but the handle can
// hold none (numArg's zero default for a missing/non-numeric argument) and a
// held hwnd can die before the call — both would otherwise drive 0x0/stale
// into a tool that takes the id verbatim. A zero id resolves to the pid's
// first top-level row (bring_to_front's own pid-only rule); a refused hwnd
// re-resolves once from a fresh row lookup — the listing is the engine's
// IsWindow-true set, so no row means the window is gone and the tool's
// refusal stands verbatim. No retries beyond that single re-resolve, no
// substitution of another window.
func (s *scope) toFrontRun(_ []any, st *windowState, ctx context.Context) (*callOutcome, error) {
	hwnd := st.windowID
	if hwnd == 0 {
		id, err := s.resolveWindowID(ctx, st, 0)
		if err != nil {
			return nil, err
		}
		hwnd = id
	}
	res, err := drive(ctx, s.host.r, st.desktop, "bring_to_front", map[string]any{"pid": st.pid, "window_id": hwnd})
	if err != nil && st.windowID != 0 && staleHwndRe.MatchString(err.Error()) {
		if fresh, rerr := s.resolveWindowID(ctx, st, st.windowID); rerr == nil {
			res, err = drive(ctx, s.host.r, st.desktop, "bring_to_front", map[string]any{"pid": st.pid, "window_id": fresh})
		}
	}
	if err != nil {
		return nil, err
	}
	return &callOutcome{value: res.text}, nil
}

// resolveWindowID resolves one top-level hwnd out of a fresh list_windows
// call: the exact window_id row when want is non-zero, else the pid's first
// row (z-order front, the engine's own bring_to_front default). Unresolvable
// answers bring_to_front's own no-window refusal text, translated to its
// stable code — the same typed refusal the tool produces.
func (s *scope) resolveWindowID(ctx context.Context, st *windowState, want uint64) (uint64, error) {
	res, err := drive(ctx, s.host.r, st.desktop, "list_windows", map[string]any{"pid": st.pid, "on_screen_only": false})
	if err != nil {
		return 0, err
	}
	rows, _ := res.structured["windows"].([]any)
	for _, w := range rows {
		m, ok := w.(map[string]any)
		if !ok {
			continue
		}
		idf, ok := toFloat(m["window_id"])
		if !ok {
			continue
		}
		id := uint64(idf)
		if want != 0 && id != want {
			continue
		}
		return id, nil
	}
	return 0, &codedError{translateError(fmt.Sprintf(
		"bring_to_front: no windows found for pid %d. Provide window_id.", st.pid))}
}

// ── platform gate + error mapping ────────────────────────────────────────────

// platformGate is the per-call arm of the platform gating: the global is
// installed whenever the engine mount exists, but only a host whose wiring
// carries the real backend can drive the desktop.
func (s *scope) platformGate() error {
	if s.host.supported {
		return nil
	}
	return &codedError{ErrDesktopUnreachable + ": local cua unsupported on this platform"}
}

// codedError is a stable-code failure; its message is the full coded text
// the JS rejection carries.
type codedError struct{ msg string }

func (e *codedError) Error() string { return e.msg }

// alreadyCodedRe matches a text that already leads with a stable code —
// router codes and engine refusals shaped as CODE: pass through verbatim.
var alreadyCodedRe = regexp.MustCompile(`^[A-Z][A-Z_]{2,}:\s`)

// translateError maps one failure text to the coded error the cua global's
// consumers key off. Router codes pass through byte-identical; the engine's
// refusal texts map to the stable codes; anything else is DRIVER_ERROR.
func translateError(text string) string {
	if uipiRe.MatchString(text) {
		return "UIPI_BLOCKED: " + text
	}
	if alreadyCodedRe.MatchString(text) {
		return text
	}
	for _, p := range codedPatterns {
		if p.re.MatchString(text) {
			return p.code + ": " + text
		}
	}
	return "DRIVER_ERROR: " + text
}

var uipiRe = regexp.MustCompile(`(?i)uipi|higher integrity`)

// codedPatterns maps one engine refusal text family to its stable code,
// order-sensitive: the stale patterns must win over the generic window-gone
// ones, and the window-gone alternatives are anchored on the engine's
// window texts so an unrelated refusal that happens to say "not found" or
// "closed" (a launch miss, a foreign foreground) is not mislabelled.
var codedPatterns = []struct {
	re   *regexp.Regexp
	code string
}{
	{regexp.MustCompile(`stale_element_token|stale_revision|element_token is stale`), "STALE_ELEMENT"},
	{regexp.MustCompile(`window_target_not_found|belongs to pid|No window with window_id|window_id \d+ is closed|is not a valid window`), "WINDOW_GONE"},
	{regexp.MustCompile(`screenshot_context_missing|No screenshot frame`), "NO_SCREENSHOT"},
	{regexp.MustCompile(`foreground_unavailable|foreign window holds the foreground`), "FOREGROUND_UNAVAILABLE"},
}
