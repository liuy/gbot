package plugins

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// upstream recorder
// ---------------------------------------------------------------------------

type seenRequest struct {
	path   string
	host   string
	auth   string
	cookie string
}

type recorder struct {
	mu    sync.Mutex
	seen  []seenRequest
	write func(http.ResponseWriter, *http.Request)
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.seen = append(r.seen, seenRequest{
		path:   req.URL.Path,
		host:   req.Host,
		auth:   req.Header.Get("Authorization"),
		cookie: req.Header.Get("Cookie"),
	})
	r.mu.Unlock()
	if r.write != nil {
		r.write(w, req)
		return
	}
	_, _ = io.WriteString(w, "ok")
}

func (r *recorder) requests() []seenRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]seenRequest(nil), r.seen...)
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.seen)
}

func newUpstream(t *testing.T, write func(http.ResponseWriter, *http.Request)) (*httptest.Server, *recorder) {
	t.Helper()
	rec := &recorder{write: write}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	return srv, rec
}

// newProxy listens and serves on a background goroutine, closing on cleanup.
func newProxy(t *testing.T, target string, token string) *ConsoleProxy {
	t.Helper()
	p, err := ListenConsoleProxy(0)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	if target != "" {
		if err := p.SetTarget(target); err != nil {
			t.Fatalf("SetTarget: %v", err)
		}
	}
	p.SetToken(token)
	go func() { _ = p.Serve() }()
	return p
}

func proxyGet(t *testing.T, port int, path string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	url := "http://127.0.0.1:" + strconv.Itoa(port) + path
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req) // REAL-TIME: real HTTP round trip
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	body, err := io.ReadAll(resp.Body)
	if closeErr := resp.Body.Close(); closeErr != nil {
		t.Errorf("close body: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp, string(body)
}

// ---------------------------------------------------------------------------
// request rewriting
// ---------------------------------------------------------------------------

func TestConsoleProxy_InjectsBearerAndDropsClientAuth(t *testing.T) {
	up, seen := newUpstream(t, nil)
	p := newProxy(t, up.URL, "tok")
	resp, body := proxyGet(t, p.Port, "/api/connections", map[string]string{
		"Cookie":        "a=b",
		"Authorization": "Bearer evil",
	})
	if resp.StatusCode != http.StatusOK || body != "ok" {
		t.Fatalf("response = %d %q, want 200 ok", resp.StatusCode, body)
	}
	got := seen.requests()
	if len(got) != 1 {
		t.Fatalf("upstream saw %d requests, want 1", len(got))
	}
	if got[0].auth != "Bearer tok" {
		t.Errorf("upstream Authorization = %q, want the admin token", got[0].auth)
	}
	if got[0].cookie != "" {
		t.Errorf("upstream Cookie = %q, want it removed", got[0].cookie)
	}
	if got[0].path != "/api/connections" {
		t.Errorf("upstream path = %q", got[0].path)
	}
}

// A console token that cannot be read leaves Token unset, yet the proxy
// still serves; the browser's own Authorization must not become the
// upstream's credential in that state.
func TestConsoleProxy_NoTokenDropsClientAuth(t *testing.T) {
	up, seen := newUpstream(t, nil)
	p, err := ListenConsoleProxy(0)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	if err := p.SetTarget(up.URL); err != nil {
		t.Fatalf("SetTarget: %v", err)
	}
	go func() { _ = p.Serve() }()
	resp, body := proxyGet(t, p.Port, "/api/connections", map[string]string{"Authorization": "Bearer evil"})
	if resp.StatusCode != http.StatusOK || body != "ok" {
		t.Fatalf("response = %d %q, want 200 ok", resp.StatusCode, body)
	}
	got := seen.requests()
	if len(got) != 1 {
		t.Fatalf("upstream saw %d requests, want 1", len(got))
	}
	if got[0].auth != "" {
		t.Errorf("upstream Authorization = %q, want the client's header dropped", got[0].auth)
	}
}

func TestConsoleProxy_StripsSetCookieKeepsOtherHeaders(t *testing.T) {
	up, _ := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Set-Cookie", "x=1")
		w.Header().Add("Set-Cookie", "y=2; Path=/")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	p := newProxy(t, up.URL, "tok")
	resp, body := proxyGet(t, p.Port, "/api/x", nil)
	if cookies := resp.Header.Values("Set-Cookie"); len(cookies) != 0 {
		t.Errorf("client got Set-Cookie %v, want none", cookies)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want it preserved", got)
	}
	if body != `{"ok":true}` {
		t.Errorf("body = %q", body)
	}
}

// Every path is the console's: the proxy forwards the SPA shell, its assets and
// its API alike, and the visible Host must reach the container because the
// console SPA is same-origin behind the proxy. /v1/x and /health were on a
// former deny list: they go through like the rest, so a path gate cannot
// come back unnoticed.
func TestConsoleProxy_ForwardsPathAndHost(t *testing.T) {
	up, seen := newUpstream(t, nil)
	p := newProxy(t, up.URL, "tok")

	paths := []string{"/", "/providers", "/assets/a.js", "/api/connections", "/v1/x", "/health"}
	for i, path := range paths {
		resp, _ := proxyGet(t, p.Port, path, nil)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, resp.StatusCode)
		}
		got := seen.requests()
		if len(got) != i+1 {
			t.Fatalf("upstream saw %d requests after %s, want %d", len(got), path, i+1)
		}
		if got[i].path != path {
			t.Errorf("upstream path = %q, want %q", got[i].path, path)
		}
		if want := "127.0.0.1:" + strconv.Itoa(p.Port); got[i].host != want {
			t.Errorf("upstream Host = %q, want the client's %q", got[i].host, want)
		}
	}
}

func TestConsoleProxy_UpstreamGoneIsFiveOhTwo(t *testing.T) {
	up, _ := newUpstream(t, nil)
	p := newProxy(t, up.URL, "tok")
	up.Close()
	resp, body := proxyGet(t, p.Port, "/api/x", nil)
	if resp.StatusCode != http.StatusBadGateway || strings.TrimSpace(body) != "service not reachable" {
		t.Errorf("response = %d %q, want 502 service not reachable", resp.StatusCode, body)
	}
}

func TestConsoleProxy_NoTargetIsFiveOhTwo(t *testing.T) {
	p := newProxy(t, "", "tok")
	resp, body := proxyGet(t, p.Port, "/api/x", nil)
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, "service not reachable") {
		t.Errorf("response = %d %q, want 502 with the unreachable text", resp.StatusCode, body)
	}
}

func TestConsoleProxy_SetTargetFollowsTheContainer(t *testing.T) {
	a, seenA := newUpstream(t, nil)
	b, seenB := newUpstream(t, nil)
	p := newProxy(t, a.URL, "tok")
	if _, body := proxyGet(t, p.Port, "/", nil); body != "ok" {
		t.Fatalf("first body = %q", body)
	}
	if err := p.SetTarget(b.URL); err != nil {
		t.Fatalf("SetTarget: %v", err)
	}
	if _, body := proxyGet(t, p.Port, "/", nil); body != "ok" {
		t.Fatalf("second body = %q", body)
	}
	if seenA.count() != 1 || seenB.count() != 1 {
		t.Errorf("upstream counts = %d/%d, want one each on the same listener", seenA.count(), seenB.count())
	}
	// A second Serve on a proxy that is already serving is a no-op.
	if err := p.Serve(); err != nil {
		t.Errorf("second Serve = %v, want nil", err)
	}
}

// ---------------------------------------------------------------------------
// listener lifecycle
// ---------------------------------------------------------------------------

func TestConsoleProxy_PortFallbackAndClose(t *testing.T) {
	occupied, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	want := occupied.Addr().(*net.TCPAddr).Port
	p, err := ListenConsoleProxy(want)
	if err != nil {
		t.Fatalf("ListenConsoleProxy: %v", err)
	}
	if p.Port == want || p.Port <= 0 {
		t.Errorf("Port = %d, want a fallback other than the taken %d", p.Port, want)
	}
	if err := p.Close(); err != nil {
		t.Errorf("first Close = %v, want nil", err)
	}
	if err := p.Close(); err != nil {
		t.Errorf("second Close = %v, want nil (idempotent)", err)
	}
	ln, err := net.Listen("tcp", ":"+strconv.Itoa(p.Port))
	if err != nil {
		t.Fatalf("port %d must be free after Close: %v", p.Port, err)
	}
	_ = ln.Close()
	_ = occupied.Close()

	// A proxy that never served closes cleanly.
	never, err := ListenConsoleProxy(0)
	if err != nil {
		t.Fatalf("ListenConsoleProxy: %v", err)
	}
	if err := never.Close(); err != nil {
		t.Errorf("Close of an unstarted proxy = %v, want nil", err)
	}
}

func TestConsoleProxy_ServeAfterCloseIsServerClosed(t *testing.T) {
	p, err := ListenConsoleProxy(0)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := p.Serve(); !errors.Is(err, http.ErrServerClosed) {
		t.Errorf("Serve after Close = %v, want http.ErrServerClosed", err)
	}
}

// Once Serve handed the listener to the server, Server.Close closes it; the
// proxy's own Close must not report that as a failure (Manager.Close and
// stopPlugin run it on every exit path).
func TestConsoleProxy_CloseWhileServingReturnsNil(t *testing.T) {
	up, _ := newUpstream(t, nil)
	p := newProxy(t, up.URL, "tok")
	if resp, body := proxyGet(t, p.Port, "/", nil); resp.StatusCode != http.StatusOK || body != "ok" {
		t.Fatalf("GET / = %d %q, want the serving proxy to answer 200 ok", resp.StatusCode, body)
	}
	if err := p.Close(); err != nil {
		t.Errorf("Close of a serving proxy = %v, want nil", err)
	}
	waitPortFree(t, p.Port)
	if err := p.Close(); err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}
}

// waitPortFree fails the test unless the port can be bound within 2s.
func waitPortFree(t *testing.T, port int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second) // REAL-TIME: Close releases the listener asynchronously
	for {
		ln, err := net.Listen("tcp", ":"+strconv.Itoa(port))
		if err == nil {
			_ = ln.Close()
			return
		}
		if time.Now().After(deadline) { // REAL-TIME: polling deadline
			t.Fatalf("port %d stayed bound after Close: %v", port, err)
		}
		time.Sleep(10 * time.Millisecond) // REAL-TIME
	}
}

// ---------------------------------------------------------------------------
// Manager level: Close stops a serving proxy without a Warn
// ---------------------------------------------------------------------------

// The Manager wires the ready container into the proxy: the host port read
// from `compose ps` becomes the target and the console token secret becomes
// the Bearer, which replaces whatever the browser sent.
func TestServiceProxyWiring_TargetAndToken(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, lis := newManager(t, fake)
	up, seen := newUpstream(t, nil)
	upPort := up.Listener.Addr().(*net.TCPAddr).Port
	fake.reply("ps --all --format json", strings.Replace(psReadyLine, `"PublishedPort":34567`, `"PublishedPort":`+strconv.Itoa(upPort), 1)+"\n", nil)
	writeSecret(t, "apps", "adminToken", "admin-from-file\n")
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	ready := requireReady(t, mgr)
	if ready.HostPort != upPort || ready.ProxyPort != lis.lastPort() {
		t.Fatalf("ready = %+v, want host port %d and the listener's port", ready, upPort)
	}
	resp, body := proxyGet(t, ready.ProxyPort, "/api/connections", map[string]string{"Authorization": "Bearer evil"})
	if resp.StatusCode != http.StatusOK || body != "ok" {
		t.Fatalf("GET via the proxy = %d %q, want the upstream's 200 ok", resp.StatusCode, body)
	}
	got := seen.requests()
	if len(got) != 1 {
		t.Fatalf("upstream saw %d requests, want 1", len(got))
	}
	admin := strings.TrimSpace(string(readBytes(t, secretPath(PluginDataDir("apps"), "adminToken"))))
	if admin != "admin-from-file" {
		t.Fatalf("adminToken = %q, want the value written above", admin)
	}
	if got[0].auth != "Bearer "+admin {
		t.Errorf("upstream Authorization = %q, want %q replacing the client's", got[0].auth, "Bearer "+admin)
	}
}

func TestServiceCloseStopsServingProxyQuietly(t *testing.T) {
	fake := newFakeRunner()
	mgr, _, _ := newManager(t, fake)
	if err := mgr.Reconcile(context.Background(), pieceFromManifest(t, "apps", "", nil)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	ready := requireReady(t, mgr)

	// The listener is live: the container behind it is not, so the proxy answers.
	resp, body := proxyGet(t, ready.ProxyPort, "/", nil)
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, "service not reachable") {
		t.Fatalf("GET / = %d %q, want the live proxy's 502", resp.StatusCode, body)
	}

	buf := captureSlog(t)
	mgr.Close()
	waitPortFree(t, ready.ProxyPort)

	// The Serve goroutine reports ErrServerClosed only after Close returned,
	// so the log is checked for a full window rather than once.
	for range 10 {
		if strings.Contains(buf.String(), "console proxy serve") {
			t.Fatalf("Close warned about the proxy it closed: %s", buf.String())
		}
		time.Sleep(10 * time.Millisecond) // REAL-TIME
	}
}
