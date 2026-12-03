package plugins

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"sync/atomic"
	"time"
)

// unreachableBody is what the console iframe shows when the process is gone.
const unreachableBody = "service not reachable"

// ConsoleProxy is the login-free reverse proxy in front of one service's
// console. Listening and targeting are separate so the Manager can keep
// one listener across reconciles: the process is configured with an origin
// pointing at the proxy port, so re-listening would change the origin and
// the process would have to be respawned on a new port.
type ConsoleProxy struct {
	ln   net.Listener
	srv  *http.Server
	Port int

	Target atomic.Pointer[url.URL]
	Token  atomic.Pointer[string]

	serving atomic.Bool

	closeOnce sync.Once
	closeErr  error
}

// ListenConsoleProxy binds ":<preferredPort>", falling back to an ephemeral
// port when the preferred one is taken (the origin then changes once and
// the process is respawned on a new port). It listens on every interface, the same
// trust model as the web UI: a remote browser reaches the console through the
// same host it opens the card on.
func ListenConsoleProxy(preferredPort int) (*ConsoleProxy, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", preferredPort))
	if err != nil && preferredPort != 0 {
		ln, err = net.Listen("tcp", ":0")
	}
	if err != nil {
		return nil, fmt.Errorf("plugins: listen console proxy: %w", err)
	}
	p := &ConsoleProxy{ln: ln, Port: ln.Addr().(*net.TCPAddr).Port}
	reverse := &httputil.ReverseProxy{
		Rewrite:        p.rewrite,
		ModifyResponse: stripSetCookie,
		// The console polls rather than streams, but flushing immediately keeps
		// a future SSE endpoint from buffering behind the proxy.
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, unreachableBody, http.StatusBadGateway)
		},
		Transport: consoleTransport(),
	}
	// The server is built here, not in Serve, so Close can reach it without
	// racing the Serve goroutine over the field.
	p.srv = &http.Server{Handler: p.gate(reverse)}
	return p, nil
}

// consoleTransport clones the default one with a dial timeout: a process that
// vanished mid-request must not hang the card's iframe.
func consoleTransport() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	return tr
}

// SetTarget atomically swaps the upstream; every request reads the current
// value, so a running proxy follows the process's new port.
func (p *ConsoleProxy) SetTarget(target string) error {
	u, err := url.Parse(target)
	if err != nil {
		return fmt.Errorf("plugins: console proxy target %q: %w", target, err)
	}
	p.Target.Store(u)
	return nil
}

// SetToken atomically swaps the Bearer token injected on every request.
func (p *ConsoleProxy) SetToken(token string) {
	p.Token.Store(&token)
}

// Serve runs the HTTP server on the listener. Starting twice on the same proxy
// is a no-op; after Close it returns http.ErrServerClosed.
func (p *ConsoleProxy) Serve() error {
	if !p.serving.CompareAndSwap(false, true) {
		return nil
	}
	return p.srv.Serve(p.ln)
}

// Close releases the listener and stops the server. Idempotent: the second
// call returns nil. Safe on a proxy that never served.
func (p *ConsoleProxy) Close() error {
	p.closeOnce.Do(func() {
		// The server goes first so Serve reports ErrServerClosed rather than a
		// dead listener. Once Serve ran, Server.Close already closed that
		// listener, so its second close is the expected ErrClosed, not a failure.
		_ = p.srv.Close()
		p.closeErr = p.ln.Close()
		if errors.Is(p.closeErr, net.ErrClosed) {
			p.closeErr = nil
		}
	})
	return p.closeErr
}

// gate answers 502 while no target is set (before the first ready reconcile)
// rather than hand the reverse proxy a nil URL. Every path goes through: the
// proxy shares the web UI's trust boundary, so what a request may do is the
// console's own decision, made against the Bearer the proxy injected.
func (p *ConsoleProxy) gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.Target.Load() == nil {
			http.Error(w, unreachableBody, http.StatusBadGateway)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// rewrite points the request at the process and makes the console's identity
// the proxy's: the admin Bearer replaces whatever the browser sent, and the
// cookies it set are dropped (the proxy is the only client that authenticates).
// Without a token nothing is forwarded either: a browser-supplied credential
// must never stand in for the unreadable admin token. Proxy headers are not
// added — the console does not trust them and every request arrives from the
// same loopback peer.
func (p *ConsoleProxy) rewrite(r *httputil.ProxyRequest) {
	r.SetURL(p.Target.Load())
	r.Out.Host = r.In.Host
	r.Out.Header.Del("Cookie")
	r.Out.Header.Del("Authorization")
	if token := p.Token.Load(); token != nil {
		r.Out.Header.Set("Authorization", "Bearer "+*token)
	}
}

// stripSetCookie keeps the service's session cookies inside the process:
// the browser must never hold a credential it could replay elsewhere.
func stripSetCookie(resp *http.Response) error {
	resp.Header.Del("Set-Cookie")
	return nil
}
