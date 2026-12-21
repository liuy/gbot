// Plugin protocol host: each plugin's protocol.js runs in the daemon inside
// its own goja event loop (same assembly as pkg/tool/repl's sessions). The
// host exposes a small API — dial, channel, log — and bridges everything
// between the JS module and the transport hub. Timers (setTimeout and
// friends) come from the event loop, not from this package.
//
// Threading rule: the goja runtime is single-threaded. Every callback that
// originates on a Go goroutine (websocket reads, hub frames) must enter the
// loop via loop.RunOnLoop — calling the runtime directly races the VM.
package plugins

import (
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
	_ "github.com/dop251/goja_nodejs/buffer"
	"github.com/dop251/goja_nodejs/eventloop"
	_ "github.com/dop251/goja_nodejs/process"
	"github.com/dop251/goja_nodejs/require"
	_ "github.com/dop251/goja_nodejs/url"
	_ "github.com/dop251/goja_nodejs/util"
	"github.com/gorilla/websocket"

	"github.com/liuy/gbot/pkg/transport"
)

// ProtocolRunner is one loaded protocol module: its event loop, its hub
// registration and every connection it dialed (tracked for shutdown).
type ProtocolRunner struct {
	Plugin string
	loop   *eventloop.EventLoop
	vm     *goja.Runtime
	hub    *transport.Hub
	handle *transport.InprocHandle

	// frameCB is the module's channel inbound callback. Written from inside
	// the loop (channel().onMessage), invoked from the hub's onFrame via
	// RunOnLoop — loop-serialized on both ends.
	frameCB func(string)

	// closeCB is the module's "client gone" callback. Like frameCB it is
	// written on the loop; the hub's clientGone (hub goroutine, hub lock
	// held) only enqueues a loop job that reads it.
	closeCB func()

	// serviceStateFn backs host.serviceState. Set after load by the app
	// wiring (it needs the runners first) and read on the loop, hence under mu.
	serviceStateFn func(plugin, id string) (ServiceState, bool)

	// serviceLogTailFn backs host.serviceLogTail, wired like serviceStateFn.
	serviceLogTailFn func(plugin, id string, offset int64) (string, int64, bool)

	mu    sync.Mutex
	conns map[*hostConn]struct{}
	procs map[*hostProc]struct{}
	dead  bool
}

// LoadProtocol reads and runs one protocol module against the hub. The
// module's top-level code executes immediately (it registers channel
// callbacks, may dial). A module error fails the load; the caller skips the
// plugin and the daemon runs on.
func LoadProtocol(mod ProtocolModule, hub *transport.Hub) (*ProtocolRunner, error) {
	src, err := readFileOrEmpty(mod.Path)
	if err != nil {
		return nil, fmt.Errorf("protocol %s: %w", mod.Plugin, err)
	}
	r := &ProtocolRunner{Plugin: mod.Plugin, hub: hub, conns: make(map[*hostConn]struct{}), procs: make(map[*hostProc]struct{})}
	r.loop = eventloop.NewEventLoop(eventloop.EnableConsole(false))
	// The hub handle exists before any module code runs: the callbacks of
	// promises the top level settles synchronously run inside the load, and
	// a frame they send must take the ordinary no-client drop rather than
	// hit a nil handle. A frame arriving before the module has its handler
	// is dropped by the loop the same way (RunOnLoop on a not-yet-run loop).
	r.handle = hub.RegisterInproc(mod.Plugin, func(payload []byte) {
		r.Notify(string(payload))
	}, func() {
		// Replaced or hub-closed: stop timers and conns so the loop can
		// wind down. StopNoWait because this fires on hub goroutines that
		// may hold the hub mutex — a blocking Stop could deadlock against
		// a queued job calling back into the hub. Procs go first: they are
		// killed outside the loop, and once the loop stops their exit
		// callbacks could never run anyway.
		r.closeProcs()
		r.loop.StopNoWait()
		r.closeConns()
	})
	// Fires on the hub goroutine under the hub lock: only a loop job may
	// touch the VM, and RunOnLoop never blocks.
	r.handle.SetOnClientGone(func() {
		r.loop.RunOnLoop(func(*goja.Runtime) {
			if r.closeCB != nil {
				r.closeCB()
			}
		})
	})
	var loadErr error
	// Run() executes the callback, drains immediate jobs, then STOPS the
	// loop — globals setup AND module evaluation both belong inside it
	// (RunOnLoop on a stopped loop silently drops the job).
	r.loop.Run(func(vm *goja.Runtime) {
		r.vm = vm
		require.NewRegistry().Enable(vm)
		loadErr = r.registerGlobals(vm, mod.Config)
		if loadErr == nil {
			_, loadErr = vm.RunString(src)
		}
	})
	if loadErr != nil {
		// No provider outlives the runner it was registered for.
		r.handle.Close()
		return nil, fmt.Errorf("protocol %s: %w", mod.Plugin, loadErr)
	}

	// Start() re-launches the loop in the background, running until Stop —
	// the module's callbacks and timers live here for the daemon's lifetime.
	r.loop.Start()
	slog.Info("plugins: protocol module loaded", "plugin", mod.Plugin)
	return r, nil
}

func readFileOrEmpty(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// Close tears the runner down: hub registration first (clients see the pipe
// drop), then connections and processes, then the loop and its timers.
func (r *ProtocolRunner) Close() {
	r.mu.Lock()
	r.dead = true
	r.mu.Unlock()
	if r.handle != nil {
		r.handle.Close()
	}
	r.closeConns()
	r.closeProcs()
	r.loop.Terminate()
}

func (r *ProtocolRunner) closeConns() {
	r.mu.Lock()
	set := r.conns
	r.conns = make(map[*hostConn]struct{})
	r.mu.Unlock()
	for c := range set {
		c.close()
	}
}

// fetchClient bounds host.fetch: a discovery endpoint that accepts the
// connection but never answers must reject the module's promise instead of
// pinning the goroutine forever. Package-level and never mutated — http.Client
// is safe for concurrent use.
var fetchClient = &http.Client{Timeout: 10 * time.Second}

// jsTypeOf names a value's JS type for fetch error messages — this goja
// version exports no TypeOf of its own, and a type name beats a Go
// %T in a message the module author reads from JS. It is also the single
// classification source for header-value validation: Symbol must land here
// before the Export() switch, because a Symbol's Export() is its description
// string and would otherwise pass for a JS string primitive.
func jsTypeOf(v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	if _, ok := v.(*goja.Symbol); ok {
		return "symbol"
	}
	if _, ok := v.(*goja.Object); ok {
		if _, callable := goja.AssertFunction(v); callable {
			return "function"
		}
		return "object"
	}
	switch v.Export().(type) {
	case string:
		return "string"
	case int64, float64:
		return "number"
	case bool:
		return "boolean"
	default:
		return "value"
	}
}

// fetchHeaders pulls opts.headers into a Go map. Other opts fields are
// ignored (unknown keys must not break modules). Non-string values reject
// instead of coercing — a plugin passing 123 for a header has a bug its
// author should see, and silent coercion would send a wrong header.
func fetchHeaders(v goja.Value) (map[string]string, error) {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil, nil
	}
	opts, ok := v.(*goja.Object)
	if !ok {
		return nil, fmt.Errorf("fetch: opts must be an object, got %s", jsTypeOf(v))
	}
	hv := opts.Get("headers")
	if hv == nil || goja.IsUndefined(hv) || goja.IsNull(hv) {
		return nil, nil
	}
	headers, ok := hv.(*goja.Object)
	if !ok {
		return nil, fmt.Errorf("fetch: opts.headers must be an object, got %s", jsTypeOf(hv))
	}
	out := make(map[string]string)
	for _, k := range headers.Keys() {
		val := headers.Get(k)
		// jsTypeOf is the gate, not Export().(string): Symbol and String
		// objects both fail the primitive-string classification here even
		// though their Export() shapes could be mistaken for one.
		if t := jsTypeOf(val); t != "string" {
			return nil, fmt.Errorf("fetch: header %q value must be a string, got %s", k, t)
		}
		out[k] = val.Export().(string)
	}
	return out, nil
}

// fetchWith is the fetch body with the client injected so tests can exercise
// their own timeout without touching the package-level default.
func fetchWith(c *http.Client, url string, headers map[string]string) (int, string, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0, "", err
	}
	// Set, not Add: one value per key — the JS object model cannot carry
	// duplicates, so the map mirrors it exactly.
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	// 32MiB is a ceiling, not a cost: the apps plugin's largest fetch is the
	// public icon catalog (~1.6MB measured at connector.oomol.com/public/v1/
	// apps) and /api/connections answers ~8KB. Bounded so a runaway endpoint
	// cannot pin unbounded memory.
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<25))
	if err != nil {
		return 0, "", err
	}
	return resp.StatusCode, string(b), nil
}

// registerGlobals builds the host API on the VM.
func (r *ProtocolRunner) registerGlobals(vm *goja.Runtime, config map[string]any) error {
	hostObj := vm.NewObject()

	// log(...args)
	if err := hostObj.Set("log", func(call goja.FunctionCall) goja.Value {
		parts := make([]string, len(call.Arguments))
		for i, a := range call.Arguments {
			parts[i] = a.String()
		}
		slog.Info("protocol: "+strings.Join(parts, " "), "plugin", r.Plugin)
		return goja.Undefined()
	}); err != nil {
		return err
	}

	// dial(url) → Promise<Conn>. ws:// wss:// dial a WebSocket; tcp:// dials
	// raw TCP (frames are newline-delimited JSON strings).
	if err := hostObj.Set("dial", func(call goja.FunctionCall) goja.Value {
		url := call.Argument(0).String()
		promise, resolve, reject := vm.NewPromise()
		go func() {
			conn, err := r.dialGo(url)
			r.loop.RunOnLoop(func(vm *goja.Runtime) {
				if err != nil {
					_ = reject(vm.NewTypeError(err.Error()))
					return
				}
				_ = resolve(r.connObject(conn))
			})
		}()
		return vm.ToValue(promise)
	}); err != nil {
		return err
	}

	// fetch(url, opts?) → Promise<{status, body}>. Plain GET — protocol modules
	// need it for endpoint discovery (e.g. CDP's /json/version before the WS
	// URL is known). opts.headers sets request headers for admin APIs behind
	// Bearer auth; any other opts field is ignored.
	if err := hostObj.Set("fetch", func(call goja.FunctionCall) goja.Value {
		url := call.Argument(0).String()
		promise, resolve, reject := vm.NewPromise()
		// Already on the loop here, so rejecting directly is safe — and a
		// malformed opts must fail before any network attempt starts.
		headers, herr := fetchHeaders(call.Argument(1))
		if herr != nil {
			_ = reject(vm.NewTypeError(herr.Error()))
			return vm.ToValue(promise)
		}
		go func() {
			status, body, err := fetchWith(fetchClient, url, headers)
			if err != nil {
				r.loop.RunOnLoop(func(vm *goja.Runtime) {
					_ = reject(vm.NewTypeError(err.Error()))
				})
				return
			}
			r.loop.RunOnLoop(func(vm *goja.Runtime) {
				obj := vm.NewObject()
				_ = obj.Set("status", status)
				_ = obj.Set("body", body)
				_ = resolve(obj)
			})
		}()
		return vm.ToValue(promise)
	}); err != nil {
		return err
	}

	// spawn(opts) → Promise<Proc> (Node child_process.spawn shape). A Promise
	// for the same reason as dial: fork/exec runs off the loop so a slow
	// exec never stalls the module, and a bad opts rejects like fetch.
	if err := hostObj.Set("spawn", r.spawnFunc(vm)); err != nil {
		return err
	}

	// channel(name?) → pipe object. The channel IS the plugin's single pipe
	// (name is a label only — the client opens it as openChannel('<plugin>'),
	// which must equal the plugin's manifest name).
	if err := hostObj.Set("channel", func(call goja.FunctionCall) goja.Value {
		name := r.Plugin
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Argument(0)) {
			name = call.Argument(0).String()
		}
		obj := vm.NewObject()
		_ = obj.Set("name", name)
		_ = obj.Set("send", func(call goja.FunctionCall) goja.Value {
			payload := call.Argument(0).String()
			r.handle.Deliver([]byte(payload))
			return goja.Undefined()
		})
		_ = obj.Set("onMessage", func(call goja.FunctionCall) goja.Value {
			if fn, ok := goja.AssertFunction(call.Argument(0)); ok {
				r.frameCB = func(s string) { _, _ = fn(goja.Undefined(), r.vm.ToValue(s)) }
			}
			return goja.Undefined()
		})
		// onClose(cb): the bound client went away (card closed, WS dropped or
		// taken over). Only the bound→unbound transition is reported; the
		// channel outlives clients, so there is nothing to replay for a late
		// registration. A non-function argument leaves any existing callback
		// in place.
		_ = obj.Set("onClose", func(call goja.FunctionCall) goja.Value {
			if fn, ok := goja.AssertFunction(call.Argument(0)); ok {
				r.closeCB = func() { _, _ = fn(goja.Undefined()) }
			}
			return goja.Undefined()
		})
		return obj
	}); err != nil {
		return err
	}

	// config: the plugin's private config. goja's ToValue maps a nil
	// map[string]any to JS null (its map case tests i == nil before
	// wrapping), so an absent config reads as host.config === null — never
	// undefined. Set cannot fail here (fresh object, wrapping a map never
	// panics), hence the discard like the channel/conn setters above.
	_ = hostObj.Set("config", vm.ToValue(config))

	// dataDir: the plugin's private data directory. A string snapshot taken
	// at load, not a function — PluginDataDir resolves HOME synchronously,
	// which the load path may do (the reload re-runs it on every plugin
	// change, so the value never goes stale past a reload).
	_ = hostObj.Set("dataDir", PluginDataDir(r.Plugin))

	// bin(name) → path|null: where a managed binary lives (~/.gbot/bin),
	// without launching it — a module must be able to say "not installed"
	// before it promises anything. See host_paths.go.
	_ = hostObj.Set("bin", r.hostBin)

	// procRSS(pid) → bytes|null: the resident set of a pid, read on demand
	// (never polled from here). See host_paths.go.
	_ = hostObj.Set("procRSS", r.hostProcRSS)

	// setenv(name, value): sets the daemon's own process environment, so
	// every later child spawn (the Manager's included — its env is
	// mergeEnv(os.Environ(), manifest)) inherits the value. This is how a
	// plugin's load-time probe (the speech card's HF mirror race) reaches
	// processes it does not spawn itself: the serve fetches models inside
	// its own process, and honor HF_ENDPOINT only if it is in the
	// environment. Value must be a string; empty deletes the variable.
	_ = hostObj.Set("setenv", func(call goja.FunctionCall) goja.Value {
		if goja.IsUndefined(call.Argument(0)) || goja.IsUndefined(call.Argument(1)) {
			panic(r.vm.NewTypeError("setenv: (name, value) are both required"))
		}
		name := call.Argument(0).String()
		value := call.Argument(1).String()
		if name == "" {
			panic(r.vm.NewTypeError("setenv: name must be non-empty"))
		}
		var err error
		if value == "" {
			err = os.Unsetenv(name)
		} else {
			err = os.Setenv(name, value)
		}
		if err != nil {
			panic(r.vm.NewTypeError("setenv: " + err.Error()))
		}
		return goja.Undefined()
	})

	// serviceState(id) → the managed service's last reported state as a
	// plain object (json tag names), or null when unwired or unknown. The
	// module re-reads it on every status instead of a load-time snapshot:
	// the port and token only exist once the process is up. Set cannot
	// fail on the fresh host object (same as config above).
	_ = hostObj.Set("serviceState", func(call goja.FunctionCall) goja.Value {
		return r.serviceState(call.Argument(0).String())
	})

	// serviceLogTail(id, offset) → {data, nextOffset}|null: the managed
	// service's log content from offset — the Monitor's data source, read
	// incrementally so a poll never re-parses lines it already saw. A bad
	// offset type throws like procRSS: a module passing it has a bug its
	// author should see.
	_ = hostObj.Set("serviceLogTail", func(call goja.FunctionCall) goja.Value {
		id := call.Argument(0).String()
		offV := call.Argument(1)
		if t := jsTypeOf(offV); t != "number" {
			panic(r.vm.NewTypeError("serviceLogTail: offset must be a non-negative integer, got " + t))
		}
		f := offV.ToFloat()
		if f != math.Trunc(f) || f < 0 || f > math.MaxInt64 {
			panic(r.vm.NewTypeError("serviceLogTail: offset must be a non-negative integer, got " + fmt.Sprintf("%g", f)))
		}
		return r.serviceLogTail(id, int64(f))
	})

	if err := vm.Set("host", hostObj); err != nil {
		return err
	}
	return nil
}

// dialGo performs the network dial off-loop.
func (r *ProtocolRunner) dialGo(url string) (*hostConn, error) {
	switch {
	case strings.HasPrefix(url, "ws://"), strings.HasPrefix(url, "wss://"):
		d := &websocket.Dialer{HandshakeTimeout: 10 * time.Second}
		ws, resp, err := d.Dial(url, nil)
		if err != nil {
			if resp != nil {
				return nil, fmt.Errorf("dial: %w (status %s)", err, resp.Status)
			}
			return nil, fmt.Errorf("dial: %w", err)
		}
		c := &hostConn{runner: r, ws: ws}
		r.trackConn(c)
		go c.pumpWS()
		return c, nil
	case strings.HasPrefix(url, "tcp://"):
		addr := strings.TrimPrefix(url, "tcp://")
		nc, err := net.DialTimeout("tcp", addr, 10*time.Second)
		if err != nil {
			return nil, fmt.Errorf("dial: %w", err)
		}
		c := &hostConn{runner: r, tcp: nc}
		r.trackConn(c)
		go c.pumpTCP()
		return c, nil
	default:
		return nil, fmt.Errorf("dial: unsupported scheme in %q", url)
	}
}

func (r *ProtocolRunner) trackConn(c *hostConn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dead {
		// Runner closed between dial start and now — drop it right away.
		go c.close()
		return
	}
	r.conns[c] = struct{}{}
}

func (r *ProtocolRunner) untrackConn(c *hostConn) {
	r.mu.Lock()
	delete(r.conns, c)
	r.mu.Unlock()
}

// connObject builds the JS-side Conn: {send(text), close(), onMessage(cb), onClose(cb)}.
func (r *ProtocolRunner) connObject(c *hostConn) *goja.Object {
	obj := r.vm.NewObject()
	_ = obj.Set("send", func(call goja.FunctionCall) goja.Value {
		text := call.Argument(0).String()
		if err := c.sendText(text); err != nil {
			panic(r.vm.NewTypeError(err.Error()))
		}
		return goja.Undefined()
	})
	_ = obj.Set("close", func(call goja.FunctionCall) goja.Value {
		c.close()
		return goja.Undefined()
	})
	_ = obj.Set("onMessage", func(call goja.FunctionCall) goja.Value {
		if fn, ok := goja.AssertFunction(call.Argument(0)); ok {
			c.mu.Lock()
			c.onMessage = fn
			c.mu.Unlock()
		}
		return goja.Undefined()
	})
	_ = obj.Set("onClose", func(call goja.FunctionCall) goja.Value {
		if fn, ok := goja.AssertFunction(call.Argument(0)); ok {
			c.mu.Lock()
			alreadyClosed := c.closed
			if !alreadyClosed {
				c.onClose = fn
			}
			c.mu.Unlock()
			// The connection may have died between dial resolve and this
			// call (server drops right after handshake) — deliver the
			// event the module would have missed. We are on the loop, so
			// calling directly is safe.
			if alreadyClosed {
				_, _ = fn(goja.Undefined())
			}
		}
		return goja.Undefined()
	})
	return obj
}

// hostConn is one dialed connection. Frames from the network enter the loop
// via RunOnLoop; sends serialize under wmu.
type hostConn struct {
	runner *ProtocolRunner
	ws     *websocket.Conn
	tcp    net.Conn

	wmu  sync.Mutex
	once sync.Once

	// mu guards the JS callbacks: setters run on the loop, pumps read on
	// network goroutines.
	mu        sync.Mutex
	closed    bool
	onMessage goja.Callable
	onClose   goja.Callable
}

func (c *hostConn) sendText(text string) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.ws != nil {
		return c.ws.WriteMessage(websocket.TextMessage, []byte(text))
	}
	if c.tcp != nil {
		_, err := io.WriteString(c.tcp, text+"\n")
		return err
	}
	return fmt.Errorf("connection closed")
}

func (c *hostConn) close() {
	c.once.Do(func() {
		if c.ws != nil {
			_ = c.ws.Close()
		}
		if c.tcp != nil {
			_ = c.tcp.Close()
		}
		c.runner.untrackConn(c)
		c.mu.Lock()
		c.closed = true
		cb := c.onClose
		c.mu.Unlock()
		lo := c.runner.loop
		if lo != nil && cb != nil {
			lo.RunOnLoop(func(vm *goja.Runtime) { _, _ = cb(goja.Undefined()) })
		}
	})
}

// pumpWS reads websocket text frames into the loop. Binary frames are not
// spoken by any supported protocol (and CDP explicitly needs text) — they
// close the connection with an error.
func (c *hostConn) pumpWS() {
	for {
		mt, data, err := c.ws.ReadMessage()
		if err != nil {
			c.close()
			return
		}
		if mt != websocket.TextMessage {
			c.close()
			return
		}
		payload := string(data)
		c.mu.Lock()
		cb := c.onMessage
		c.mu.Unlock()
		c.runner.loop.RunOnLoop(func(vm *goja.Runtime) {
			if cb != nil {
				_, _ = cb(goja.Undefined(), vm.ToValue(payload))
			}
		})
	}
}

// pumpTCP reads newline-delimited lines.
func (c *hostConn) pumpTCP() {
	buf := make([]byte, 0, 4096)
	chunk := make([]byte, 2048)
	for {
		n, err := c.tcp.Read(chunk)
		if n > 0 {
			buf = append(buf, chunk[:n]...)
			for {
				idx := indexOfByte(buf, '\n')
				if idx < 0 {
					break
				}
				line := string(buf[:idx])
				buf = buf[idx+1:]
				c.mu.Lock()
				cb := c.onMessage
				c.mu.Unlock()
				c.runner.loop.RunOnLoop(func(vm *goja.Runtime) {
					if cb != nil {
						_, _ = cb(goja.Undefined(), vm.ToValue(line))
					}
				})
			}
		}
		if err != nil {
			c.close()
			return
		}
	}
}

func indexOfByte(b []byte, v byte) int {
	for i, x := range b {
		if x == v {
			return i
		}
	}
	return -1
}

// frameCB lives on the runner (single field — one channel per plugin in v1).
// It is written from inside the loop (channel().onMessage) and read from the
// hub's onFrame goroutine via RunOnLoop, so plain access is loop-serialized.
