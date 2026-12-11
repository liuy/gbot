// Package router is the daemon-side cua client layer: one lazily dialed,
// stale-rejecting connection per desktop over a uniform transport (the
// machine's own desktop in-process through the go-sdk's in-memory
// transports, everything else streamable HTTP at http://<host>/cua). The
// cua host functions (hostfunc.go) run every call through it.
//
// Ported behaviour mirrors pkg/mcp's connectBounded/adoptIfCurrent patterns,
// simplified because the go-sdk serves both ends.
package router

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Coded error prefixes the cua global's consumers key off.
const (
	ErrDesktopUnreachable = "DESKTOP_UNREACHABLE"
	ErrDriverTimeout      = "DRIVER_TIMEOUT"
	ErrActionUncertain    = "ACTION_UNCERTAIN"
)

// staleAfter refreshes a connection idle longer than this BEFORE the call is
// sent, so the engine's 30-minute idle sweep never hits a live call.
// Must stay < engine.SessionIdleTimeout — pinned by the router tests, which
// import the engine for the comparison. A var so tests can shrink it; New
// leaves it at the production value.
var staleAfter = 25 * time.Minute

// closeGrace bounds the best-effort session Close in conn.close: the
// SDK's streamable Close is a synchronous DELETE on a context detached from
// every caller, under an http.Client with Timeout 0 — a wedged engine would
// hold the closer forever. A var so tests can shrink it.
var closeGrace = 2 * time.Second

// defaultConnectTimeout is New's zero-Options dial bound; Probe dials under
// it too (it takes no Options). Fail-fast: a dead desktop answers nothing —
// five seconds covers the TCP dial plus the MCP handshake on a healthy
// LAN peer, and anything slower is a refusal the caller retries from
// fresh state anyway.
const defaultConnectTimeout = 5 * time.Second

// Options configures New. The app passes Options{} — every zero field gets
// a working default, so zero Options never nil-panics.
type Options struct {
	// LocalEngine returns the in-process engine server for the machine's own
	// desktop plus its shutdown func. nil → a factory whose error becomes
	// DESKTOP_UNREACHABLE: no local engine in this process.
	LocalEngine func() (*mcp.Server, func() error, error)
	// ConnectTimeout bounds a fresh dial; each call is bounded by its
	// perCallBudgets entry (conn.go).
	ConnectTimeout time.Duration
	// Dial opens a desktop connection; tests inject fakes (the fake returns
	// the engine's serverInfo version from the initialize it saw).
	Dial func(ctx context.Context, d Desktop) (*mcp.ClientSession, transportCloser, string, error)
}

// Router is the per-desktop connection cache the host functions call
// through: stale-after refresh, bounded closes and the coded call failures.
type Router struct {
	opts Options

	mu     sync.Mutex
	conns  map[string]*conn
	closed bool
}

// readOnlyTools may replay once after an engine restart: a read-only
// call that died mid-flight can be re-sent without double-executing;
// mutating tools get ACTION_UNCERTAIN instead.
var readOnlyTools = map[string]bool{
	"list_apps": true, "list_windows": true, "get_window_state": true,
	"get_desktop_state": true, "zoom": true,
}

// New builds the client layer. Every zero Options field is defaulted.
func New(opts Options) *Router {
	if opts.LocalEngine == nil {
		opts.LocalEngine = func() (*mcp.Server, func() error, error) {
			return nil, nil, errors.New("no local engine in this process")
		}
	}
	if opts.ConnectTimeout == 0 {
		opts.ConnectTimeout = defaultConnectTimeout
	}
	if opts.Dial == nil {
		localEngine, connectTimeout := opts.LocalEngine, opts.ConnectTimeout
		opts.Dial = func(ctx context.Context, d Desktop) (*mcp.ClientSession, transportCloser, string, error) {
			return dialDesktop(ctx, d, localEngine, connectTimeout)
		}
	}
	return &Router{opts: opts, conns: map[string]*conn{}}
}

// conn is one desktop connection with its stale-after bookkeeping. Every
// field, `used` included, is guarded by Router.mu.
type conn struct {
	session *mcp.ClientSession
	closer  transportCloser
	used    time.Time
}

// close releases the connection: best-effort session Close under closeGrace
// (the DELETE releases the engine session), then the closer drops idle
// sockets (goleak). Callers hold no lock while it runs — a wedged engine
// can hold the DELETE for the whole grace.
func (c *conn) close() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.session.Close()
	}()
	select {
	case <-done:
	case <-time.After(closeGrace):
	}
	c.closer.CloseIdleConnections()
}

// Close drops every desktop connection. Idempotent. The connections are
// unlinked under the lock and closed after it — conn.close may sit out
// closeGrace per desktop, and every desktop's call path takes r.mu.
func (r *Router) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	conns := r.conns
	r.conns = map[string]*conn{}
	r.mu.Unlock()
	for _, c := range conns {
		c.close()
	}
}

// connectionKey identifies a connection by name|host: an edited host is a
// different desktop.
func connectionKey(d Desktop) string { return d.Name + "|" + d.Host }

// connFor returns a live connection for `d`, dialing (single-flight under
// the mutex) when none exists or the idle one is stale.
func (r *Router) connFor(ctx context.Context, d Desktop) (*conn, error) {
	key := connectionKey(d)
	r.mu.Lock()
	var stale *conn
	// defer, not an inline unlock: a Dial that panics unwinds through
	// here and must leave the mutex released for the next caller.
	defer func() {
		r.mu.Unlock()
		if stale != nil {
			stale.close()
		}
	}()
	if r.closed {
		return nil, fmt.Errorf("%s: %s: router closed", ErrDesktopUnreachable, d.Name)
	}
	c := r.conns[key]
	if c != nil && time.Since(c.used) < staleAfter {
		c.used = time.Now()
		return c, nil
	}
	if c != nil {
		// Stale: unlink it before dialing fresh — the engine's 30-minute idle
		// sweep would close it mid-call otherwise.
		delete(r.conns, key)
		stale = c
	}
	return r.dialLocked(ctx, d)
}

// dialLocked dials with r.mu held, so concurrent first calls for one key
// queue here and the followers find the connection the leader stored.
// Callers hold r.mu across the dial I/O (bounded by ConnectTimeout), so
// calls on ALL desktops block for that window — acceptable at current
// scale, revisit if desktop counts grow.
func (r *Router) dialLocked(ctx context.Context, d Desktop) (*conn, error) {
	key := connectionKey(d)
	dialCtx, cancel := context.WithTimeout(ctx, r.opts.ConnectTimeout)
	defer cancel()
	session, closer, _, dialErr := r.opts.Dial(dialCtx, d)
	if dialErr != nil {
		return nil, fmt.Errorf("%s: %s: %v — the desktop's gbot must answer initialize + tools/list on /cua",
			ErrDesktopUnreachable, d.Name, dialErr)
	}
	nc := &conn{session: session, closer: closer, used: time.Now()}
	r.conns[key] = nc
	return nc, nil
}

// drop removes and closes one connection (a mid-call failure poisons it).
func (r *Router) drop(key string) {
	r.mu.Lock()
	c := r.conns[key]
	delete(r.conns, key)
	r.mu.Unlock()
	if c != nil {
		c.close()
	}
}
