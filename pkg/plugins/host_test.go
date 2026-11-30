package plugins

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/liuy/gbot/pkg/config"
	"github.com/liuy/gbot/pkg/transport"
)

type testSink struct {
	mu     sync.Mutex
	frames []string
	jsons  []string
}

func (s *testSink) SendBinary(frame []byte) {
	s.mu.Lock()
	s.frames = append(s.frames, string(frame))
	s.mu.Unlock()
}

func (s *testSink) SendJSON(payload []byte) {
	s.mu.Lock()
	s.jsons = append(s.jsons, string(payload))
	s.mu.Unlock()
}

func (s *testSink) waitFrames(n int, d time.Duration) []string {
	deadline := time.Now().Add(d)     // REAL-TIME: cross-goroutine goja/hub delivery
	for time.Now().Before(deadline) { // REAL-TIME
		s.mu.Lock()
		got := append([]string(nil), s.frames...)
		s.mu.Unlock()
		if len(got) >= n {
			return got
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.frames...)
}

func writeMod(t *testing.T, body string) ProtocolModule {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "protocol.js")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return ProtocolModule{Plugin: "plug", RootPath: dir, Path: path}
}

type hostEnv struct {
	runner *ProtocolRunner
	hub    *transport.Hub
	sink   *testSink
	id     uint8
}

// loadWith runs the module against a fresh hub and opens one client channel.
func loadWith(t *testing.T, body string) *hostEnv {
	t.Helper()
	return loadMod(t, writeMod(t, body))
}

// loadMod is loadWith for an already-built module (tests that populate
// ProtocolModule fields beyond the script path).
func loadMod(t *testing.T, mod ProtocolModule) *hostEnv {
	t.Helper()
	hub := transport.New()
	runner, err := LoadProtocol(mod, hub)
	if err != nil {
		hub.Close()
		t.Fatal(err)
	}
	sink := &testSink{}
	id, err := hub.OpenChannel(sink, mod.Plugin)
	if err != nil {
		runner.Close()
		hub.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		runner.Close()
		hub.Close()
	})
	return &hostEnv{runner: runner, hub: hub, sink: sink, id: id}
}

func (e *hostEnv) send(payload string) {
	e.hub.ChannelSend(e.id, []byte(payload))
}

func (e *hostEnv) want(t *testing.T, want string) {
	t.Helper()
	frames := e.sink.waitFrames(1, 3*time.Second)
	if len(frames) != 1 {
		t.Fatalf("frames = %q, want exactly 1", frames)
	}
	f := frames[0]
	if len(f) < 1 || f[0] != e.id {
		t.Fatalf("frame %q must carry channel id %d", f, e.id)
	}
	if got := f[1:]; got != want {
		t.Fatalf("payload = %q, want %q", got, want)
	}
}

// wantNth asserts the n-th (1-based) reply of a chain that produces several
// — want() is single-shot because it counts every accumulated frame.
func (e *hostEnv) wantNth(t *testing.T, n int, want string) {
	t.Helper()
	frames := e.sink.waitFrames(n, 3*time.Second)
	if len(frames) != n {
		t.Fatalf("frames = %q, want exactly %d", frames, n)
	}
	f := frames[n-1]
	if len(f) < 1 || f[0] != e.id {
		t.Fatalf("frame %q must carry channel id %d", f, e.id)
	}
	if got := f[1:]; got != want {
		t.Fatalf("reply %d = %q, want %q", n, got, want)
	}
}

func TestHostChannelRoundTrip(t *testing.T) {
	e := loadWith(t, `
var ch = host.channel()
ch.onMessage(function(m) { ch.send('back:' + m) })
`)
	e.send("ping")
	e.want(t, "back:ping")
}

// The config global exists even for a plugin with no config: modules must be
// able to branch on host.config === null without also guarding undefined.
func TestHostConfigIsNullWhenAbsent(t *testing.T) {
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) { ch.send(String(host.config === null) + '|' + String(host.config === undefined)) })
`)
	e.send("x")
	e.want(t, "true|false")
}

// Config fields must be directly reachable (host.config.adminToken) with
// their JSON types intact: strings stay strings, nested objects stay
// traversable objects, numbers and booleans keep their typeof.
func TestHostConfigFieldsReachable(t *testing.T) {
	mod := writeMod(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  ch.send(typeof host.config + '|' + host.config.adminToken + '|' +
          host.config.nested.port + '|' + host.config.nested.host + '|' +
          host.config.enabled)
})
`)
	mod.Config = map[string]any{
		"adminToken": "tok-9",
		"nested":     map[string]any{"port": 8443, "host": "127.0.0.1"},
		"enabled":    true,
	}
	e := loadMod(t, mod)
	e.send("go")
	e.want(t, "object|tok-9|8443|127.0.0.1|true")
}

// The full load path: LoadPluginPieces reads the data-dir config.json,
// carries it on the ProtocolModule, and the host serves it as host.config —
// the same route a reload rescan takes.
func TestHostConfigFromPiecesChain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home) // config.json lives under PluginDataDir, which is HOME-based
	dir := t.TempDir()
	writePluginFixture(t, dir, "cfgplug", map[string]string{
		"plugin.json": `{"name":"cfgplug","version":"1.0.0","protocol":"./protocol.js"}`,
		"protocol.js": `
var ch = host.channel('cfgplug')
ch.onMessage(function(m) { ch.send(host.config.adminToken) })
`,
	})
	writePluginConfig(t, "cfgplug", `{"adminToken":"secret-1"}`)

	pieces, err := LoadPluginPieces(dir, &config.Config{})
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 1 || pieces[0].Protocol == nil {
		t.Fatalf("pieces = %+v, want one cfgplug carrying a protocol module", pieces)
	}
	e := loadMod(t, *pieces[0].Protocol)
	e.send("go")
	e.want(t, "secret-1")
}

func TestHostFetchResolvesStatusAndBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/info" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"ws":"ws://x"}`))
	}))
	defer srv.Close()
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.fetch(m).then(function(r) { ch.send(r.status + '|' + r.body) },
                     function(e) { ch.send('reject:' + e) })
})
`)
	e.send(srv.URL + "/info")
	e.want(t, `200|{"ws":"ws://x"}`)
}

func TestHostFetchTimesOutOnHangingServer(t *testing.T) {
	// The handler accepts the request then never answers — a hung discovery
	// endpoint. The fetch must reject, not pin the goroutine forever. The
	// test drives fetchWith with its own tight client; the shared production
	// default (10s) would make this the slowest test in the suite.
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release) // LIFO: release the handler before srv.Close waits on it

	client := &http.Client{Timeout: 250 * time.Millisecond}
	status, body, err := fetchWith(client, srv.URL+"/hang", nil)
	if err == nil {
		t.Fatal("hanging server fetch must time out")
	}
	if !strings.Contains(err.Error(), "Client.Timeout") {
		t.Fatalf("error = %v, want the client timeout error", err)
	}
	if status != 0 || body != "" {
		t.Fatalf("error return = (%d, %q), want zero values", status, body)
	}
}

// A body read failure after a successful Get (server promises more bytes
// than it writes) must surface as an error, never a truncated 200.
func TestHostFetchBodyReadErrorReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("short")) // 5 of 100 promised bytes
	}))
	defer srv.Close()

	status, body, err := fetchWith(&http.Client{}, srv.URL+"/short", nil)
	if err == nil {
		t.Fatal("short body must fail the read, not resolve truncated")
	}
	if !strings.Contains(err.Error(), "unexpected EOF") {
		t.Fatalf("error = %v, want the unexpected EOF from the short body", err)
	}
	if status != 0 || body != "" {
		t.Fatalf("error return = (%d, %q), want zero values", status, body)
	}
}

// The default bound is part of the contract: dial paths use 10s, fetch must
// not silently regress to unbounded (or a knee-jerk 0s).
func TestFetchClientDefaultTimeoutIsTenSeconds(t *testing.T) {
	if got := fetchClient.Timeout; got != 10*time.Second {
		t.Fatalf("default fetch timeout = %v, want 10s", got)
	}
}

func TestHostFetchNon200Resolves(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("nope"))
	}))
	defer srv.Close()
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.fetch(m).then(function(r) { ch.send(r.status + '|' + r.body) },
                     function(e) { ch.send('reject:' + e) })
})
`)
	e.send(srv.URL + "/missing")
	e.want(t, "404|nope")
}

func TestHostFetchRejectsOnRefused(t *testing.T) {
	dead, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + dead.Addr().String()
	_ = dead.Close()
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.fetch(m).then(function(r) { ch.send(r.status) },
                     function(e) { ch.send('rejected') })
})
`)
	e.send(url)
	e.want(t, "rejected")
}

func TestHostFetchSendsHeaders(t *testing.T) {
	// Bearer-style admin endpoints need headers on host.fetch; the mutex is
	// for the race detector (handler runs on the server's goroutine).
	var mu sync.Mutex
	auth, ver := "", ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth = r.Header.Get("Authorization")
		ver = r.Header.Get("X-Api-Version")
		mu.Unlock()
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.fetch(m, { headers: { "Authorization": "Bearer test-token", "X-Api-Version": "2" } })
    .then(function(r) { ch.send(r.status + '|' + r.body) },
         function(err) { ch.send('reject:' + err) })
})
`)
	e.send(srv.URL + "/info")
	e.want(t, "200|ok")
	mu.Lock()
	defer mu.Unlock()
	if auth != "Bearer test-token" {
		t.Fatalf("Authorization header = %q, want %q", auth, "Bearer test-token")
	}
	if ver != "2" {
		t.Fatalf("X-Api-Version header = %q, want 2", ver)
	}
}

func TestHostFetchWithoutOptsSendsNoHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusTeapot)
			_, _ = w.Write([]byte("unexpected-header"))
			return
		}
		_, _ = w.Write([]byte("anon"))
	}))
	defer srv.Close()
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.fetch(m).then(function(r) { ch.send(r.status + '|' + r.body) },
                        function(e) { ch.send('reject:' + e) })
})
`)
	e.send(srv.URL + "/info")
	e.want(t, "200|anon")
}

func TestHostFetchOptsWithoutHeadersIgnoresOpts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusTeapot)
			_, _ = w.Write([]byte("unexpected-header"))
			return
		}
		_, _ = w.Write([]byte("plain"))
	}))
	defer srv.Close()
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.fetch(m, { method: 'GET' }).then(function(r) { ch.send(r.status + '|' + r.body) },
                                        function(e) { ch.send('reject:' + e) })
})
`)
	e.send(srv.URL + "/info")
	e.want(t, "200|plain")
}

// The server is live on purpose: silent coercion of the bad value would
// resolve the promise and show up as the wrong prefix here.
func TestHostFetchRejectsNonStringHeaderValue(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("coerced"))
	}))
	defer srv.Close()
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.fetch(m, { headers: { "Authorization": 123 } })
    .then(function(r) { ch.send('resolved:' + r.status) },
         function(err) { ch.send('rejected:' + err) })
})
`)
	e.send(srv.URL + "/info")
	e.want(t, `rejected:TypeError: fetch: header "Authorization" value must be a string, got number`)
}

// A Symbol is a primitive whose Export() yields its description string, so
// the value check must classify it before that coercion can slip through.
// The server counts hits: a rejected call must never leave the VM.
func TestHostFetchRejectsSymbolHeaderValue(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("coerced"))
	}))
	defer srv.Close()
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.fetch(m, { headers: { "Authorization": Symbol("Bearer x") } })
    .then(function(r) { ch.send('resolved:' + r.status) },
         function(err) { ch.send('rejected:' + err) })
})
`)
	e.send(srv.URL + "/info")
	e.want(t, `rejected:TypeError: fetch: header "Authorization" value must be a string, got symbol`)
	if hits.Load() != 0 {
		t.Fatalf("rejected call reached the server %d times, want 0", hits.Load())
	}
}

func TestHostFetchRejectsNonObjectHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("coerced"))
	}))
	defer srv.Close()
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.fetch(m, { headers: "Authorization: Bearer x" })
    .then(function(r) { ch.send('resolved:' + r.status) },
         function(err) { ch.send('rejected:' + err) })
})
`)
	e.send(srv.URL + "/info")
	e.want(t, "rejected:TypeError: fetch: opts.headers must be an object, got string")
}

func TestHostFetchRejectsNonObjectOpts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("coerced"))
	}))
	defer srv.Close()
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.fetch(m, "GET")
    .then(function(r) { ch.send('resolved:' + r.status) },
         function(err) { ch.send('rejected:' + err) })
})
`)
	e.send(srv.URL + "/info")
	e.want(t, "rejected:TypeError: fetch: opts must be an object, got string")
}

// Nullish opts follow WHATWG fetch semantics: null init or null/undefined
// headers mean "none" — same wire behavior as a one-arg call.
func TestHostFetchNullishOptsResolve(t *testing.T) {
	variants := []string{`null`, `{ headers: null }`, `{ headers: undefined }`}
	for _, v := range variants {
		t.Run(v, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" {
					w.WriteHeader(http.StatusTeapot)
					_, _ = w.Write([]byte("unexpected-header"))
					return
				}
				_, _ = w.Write([]byte("plain"))
			}))
			defer srv.Close()
			e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.fetch(m, `+v+`).then(function(r) { ch.send(r.status + '|' + r.body) },
                              function(err) { ch.send('reject:' + err) })
})
`)
			e.send(srv.URL + "/info")
			e.want(t, "200|plain")
		})
	}
}

// The reject message must name the value's JS type — each row pins one arm
// of jsTypeOf. The server is live: silent coercion would resolve instead.
func TestHostFetchHeaderValueTypeNames(t *testing.T) {
	cases := []struct{ name, value, typeName string }{
		{"undefined", `undefined`, "undefined"},
		{"null", `null`, "null"},
		{"object", `{x: 1}`, "object"},
		{"boolean", `true`, "boolean"},
		{"bigint", `10n`, "value"}, // exotics fall back to a generic name
		{"function", `function(){}`, "function"},
		{"symbol", `Symbol("x")`, "symbol"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("coerced"))
			}))
			defer srv.Close()
			e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.fetch(m, { headers: { a: `+tc.value+` } })
    .then(function(r) { ch.send('resolved:' + r.status) },
         function(err) { ch.send('rejected:' + err) })
})
`)
			e.send(srv.URL + "/info")
			e.want(t, `rejected:TypeError: fetch: header "a" value must be a string, got `+tc.typeName)
		})
	}
}

// A NewRequest failure (url.Parse rejects control characters) must return
// the same zero status/body shape as every other fetch error.
func TestHostFetchBadURLReturnsZeroValues(t *testing.T) {
	status, body, err := fetchWith(&http.Client{}, "http://127.0.0.1:1/\x7f", nil)
	if err == nil {
		t.Fatal("control-char URL must fail the request build")
	}
	if !strings.Contains(err.Error(), "invalid control character") {
		t.Fatalf("error = %v, want the url.Parse control-character error", err)
	}
	if status != 0 || body != "" {
		t.Fatalf("error return = (%d, %q), want zero values", status, body)
	}
}

// Go-nil means "absent" for both helpers — goja's Object.Get returns nil for
// a missing key, so the callers' contract is nil tolerance, not panic.
func TestFetchHeadersNilValues(t *testing.T) {
	h, err := fetchHeaders(nil)
	if h != nil || err != nil {
		t.Fatalf("fetchHeaders(nil) = (%v, %v), want (nil, nil)", h, err)
	}
	if got := jsTypeOf(nil); got != "undefined" {
		t.Fatalf("jsTypeOf(nil) = %q, want undefined", got)
	}
}

func TestHostDialWSPump(t *testing.T) {
	up := websocket.Upgrader{}
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		for {
			mt, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			_ = c.WriteMessage(mt, []byte("ws:"+string(data)))
		}
	}))
	defer wsSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")

	e := loadWith(t, `
var ch = host.channel('plug')
var conn = null
ch.onMessage(function(m) {
  if (conn) { conn.send(m); return }
  host.dial('`+wsURL+`').then(function(c) {
    conn = c
    c.onMessage(function(f) { ch.send(f) })
    c.send(m)
  }, function(e) { ch.send('dial-fail') })
})
`)
	e.send("hi")
	e.want(t, "ws:hi")
}

func TestHostDialTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		line, _ := bufio.NewReader(c).ReadString('\n')
		_, _ = c.Write([]byte("tcp:" + strings.TrimSuffix(line, "\n") + "\n"))
	}()
	e := loadWith(t, `
var ch = host.channel('plug')
var conn = null
ch.onMessage(function(m) {
  if (conn) { conn.send(m); return }
  host.dial('tcp://`+ln.Addr().String()+`').then(function(c) {
    conn = c
    c.onMessage(function(f) { ch.send(f) })
    c.send(m)
  }, function(e) { ch.send('dial-fail') })
})
`)
	e.send("hi")
	e.want(t, "tcp:hi")
}

func TestHostDialRejectsBadScheme(t *testing.T) {
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.dial(m).then(function(c) { ch.send('ok') }, function(e) { ch.send('bad-scheme') })
})
`)
	e.send("ftp://127.0.0.1:1")
	e.want(t, "bad-scheme")
}

func TestHostDialRejectsRefused(t *testing.T) {
	dead, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := dead.Addr().String()
	_ = dead.Close()
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.dial(m).then(function(c) { ch.send('ok') }, function(e) { ch.send('refused') })
})
`)
	e.send("tcp://" + addr)
	e.want(t, "refused")
}

func TestHostConnCloseCallback(t *testing.T) {
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = c.Close() // drop immediately after handshake
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.dial('`+wsURL+`').then(function(c) {
    c.onClose(function() { ch.send('closed') })
  }, function(e) { ch.send('dial-fail') })
})
`)
	e.send("go")
	e.want(t, "closed")
}

func TestHostOnCloseAfterConnCloseReplays(t *testing.T) {
	// onClose registered on an already-closed conn must fire immediately
	// (the replay branch), not silently drop the event.
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.dial('`+wsURL+`').then(function(c) {
    c.close()
    c.onClose(function() { ch.send('replayed') })
  })
})
`)
	e.send("go")
	e.want(t, "replayed")
}

func TestHostDialWSUpgradeFailureCarriesStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no such endpoint", http.StatusNotFound)
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.dial(m).then(function(c) { ch.send('ok') },
                    function(e) { ch.send(String(e)) })
})
`)
	e.send(wsURL)
	frames := e.sink.waitFrames(1, 3*time.Second)
	if len(frames) != 1 {
		t.Fatalf("frames = %q, want exactly 1", frames)
	}
	if msg := frames[0][1:]; !strings.Contains(msg, "status 404") {
		t.Fatalf("upgrade-failure reject %q must carry the HTTP status", msg)
	}
}

func TestHostConnSendAfterCloseThrows(t *testing.T) {
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.dial('`+wsURL+`').then(function(c) {
    c.close()
    try { c.send('x'); ch.send('no-throw') }
    catch (err) { ch.send('threw:' + (err instanceof TypeError)) }
  })
})
`)
	e.send("go")
	e.want(t, "threw:true")
}

func TestProtocolModuleSyntaxErrorFailsLoad(t *testing.T) {
	mod := writeMod(t, `var ch = host.channel('plug'`) // unclosed paren
	hub := transport.New()
	defer hub.Close()
	if _, err := LoadProtocol(mod, hub); err == nil {
		t.Fatal("syntax error must fail the load")
	} else if !strings.Contains(err.Error(), "protocol plug") {
		t.Fatalf("error = %v, want it to name the plugin", err)
	}
	if hub.Connected("plug") {
		t.Fatal("failed load must not leave a provider registered")
	}
}

func TestProtocolCloseUnwiresHub(t *testing.T) {
	e := loadWith(t, `var ch = host.channel('plug')`)
	if !e.hub.Connected("plug") {
		t.Fatal("provider must be connected after load")
	}
	e.runner.Close()
	if e.hub.Connected("plug") {
		t.Fatal("Close must unregister the provider")
	}
}

func TestProtocolMissingFileFailsLoad(t *testing.T) {
	dir := t.TempDir()
	mod := ProtocolModule{Plugin: "ghost", RootPath: dir, Path: filepath.Join(dir, "nope.js")}
	hub := transport.New()
	defer hub.Close()
	_, err := LoadProtocol(mod, hub)
	if err == nil {
		t.Fatal("missing module file must fail the load")
	}
	if !strings.Contains(err.Error(), "protocol ghost:") {
		t.Fatalf("error %q must name the plugin with the protocol prefix", err)
	}
}

type captureHandler struct {
	mu   sync.Mutex
	msgs []string
}

func (c *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (c *captureHandler) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	c.msgs = append(c.msgs, r.Message)
	c.mu.Unlock()
	return nil
}
func (c *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *captureHandler) WithGroup(string) slog.Handler      { return c }

// count snapshots how many captured messages equal want exactly.
func (c *captureHandler) count(want string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, m := range c.msgs {
		if m == want {
			n++
		}
	}
	return n
}

// messages snapshots every captured message.
func (c *captureHandler) messages() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.msgs...)
}

// waitReal polls cond on REAL time until it holds or d elapses. The plugin
// host bridges hub events onto its event loop from other goroutines, so there
// is no channel to select on — a bounded poll is the only honest wait.
func waitReal(t *testing.T, d time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(d)     // REAL-TIME
	for time.Now().Before(deadline) { // REAL-TIME
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestHostLogJoinsArgs(t *testing.T) {
	capH := &captureHandler{}
	old := slog.Default()
	slog.SetDefault(slog.New(capH))
	defer slog.SetDefault(old)
	e := loadWith(t, `
var ch = host.channel('plug')
host.log('hello', 42, true)
ch.onMessage(function(m) { ch.send(m) })
`)
	e.send("x")
	e.want(t, "x")
	capH.mu.Lock()
	defer capH.mu.Unlock()
	var found bool
	for _, m := range capH.msgs {
		if m == "protocol: hello 42 true" {
			found = true
		}
	}
	if !found {
		t.Fatalf("log output not joined as expected: %q", capH.msgs)
	}
}

// captureLogs swaps the default logger for a message capturer for the rest
// of the test.
func captureLogs(t *testing.T) *captureHandler {
	t.Helper()
	capH := &captureHandler{}
	old := slog.Default()
	slog.SetDefault(slog.New(capH))
	t.Cleanup(func() { slog.SetDefault(old) })
	return capH
}

// The channel's onClose is the module's only signal that its client is gone
// (card closed, WS dropped): it must fire once per bound→unbound transition
// and never for a binding that already dropped.
func TestHostChannelOnCloseFiresOnClientClose(t *testing.T) {
	capH := captureLogs(t)
	e := loadWith(t, `
var ch = host.channel()
ch.onClose(function() { host.log('client-gone') })
`)
	e.hub.CloseChannel(e.id)
	waitReal(t, 3*time.Second, func() bool { return capH.count("protocol: client-gone") == 1 }, "one onClose log")
	if n := capH.count("protocol: client-gone"); n != 1 {
		t.Fatalf("onClose fired %d times, want exactly 1", n)
	}
	e.hub.CloseChannel(e.id)
	time.Sleep(200 * time.Millisecond) // REAL-TIME: settle window for "no second onClose"
	if n := capH.count("protocol: client-gone"); n != 1 {
		t.Fatalf("closing a dropped binding must not fire onClose again, got %d", n)
	}
}

func TestHostChannelOnCloseFiresOnUnbindClient(t *testing.T) {
	capH := captureLogs(t)
	e := loadWith(t, `
var ch = host.channel()
ch.onClose(function() { host.log('client-gone') })
`)
	e.hub.UnbindClient(e.sink, "test")
	waitReal(t, 3*time.Second, func() bool { return capH.count("protocol: client-gone") == 1 }, "one onClose log")
	if n := capH.count("protocol: client-gone"); n != 1 {
		t.Fatalf("onClose fired %d times, want exactly 1", n)
	}
}

// A non-function argument is a module bug that must neither panic nor clear
// a callback registered afterwards.
func TestHostChannelOnCloseIgnoresNonFunction(t *testing.T) {
	capH := captureLogs(t)
	e := loadWith(t, `
var ch = host.channel()
ch.onClose(42)
ch.onClose(function() { host.log('real-cb') })
`)
	e.hub.CloseChannel(e.id)
	waitReal(t, 3*time.Second, func() bool { return capH.count("protocol: real-cb") == 1 }, "onClose log")
	if n := capH.count("protocol: real-cb"); n != 1 {
		t.Fatalf("onClose fired %d times, want exactly 1", n)
	}
}

// A module's top-level code runs before any client can exist, but so do the
// callbacks of promises it settles synchronously — and a frame sent from
// there used to hit a nil hub handle and take the daemon down. The handle
// now exists for the runner's whole life: such frames take the ordinary
// no-client drop and the module loads.
func TestHostChannelSendAtTopLevelIsSafe(t *testing.T) {
	e := loadWith(t, `
var ch = host.channel()
ch.send('top')
Promise.resolve().then(function () { ch.send('then') })
host.fetch('http://127.0.0.1:1/x', 42).then(null, function () { ch.send('rej') })
ch.onMessage(function (m) { ch.send('echo:' + m) })
`)
	if got := e.sink.waitFrames(1, 200*time.Millisecond); len(got) != 0 {
		t.Fatalf("frames from the load = %q, want none (no client was bound)", got)
	}
	e.send("hi")
	e.want(t, "echo:hi")
}

// A module that fails to load takes its hub registration with it: no
// provider outlives the runner it was registered for.
func TestLoadProtocolFailureLeavesNoHubRegistration(t *testing.T) {
	hub := transport.New()
	defer hub.Close()
	_, err := LoadProtocol(writeMod(t, `throw new Error('boom')`), hub)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("LoadProtocol err = %v, want the module error", err)
	}
	_, err = hub.OpenChannel(&testSink{}, "plug")
	if err == nil || !strings.Contains(err.Error(), "no provider") {
		t.Fatalf("OpenChannel after a failed load = %v, want no provider", err)
	}
}

// Without onClose the client-gone path must still be a clean no-op and the
// pipe must reopen for the next client.
func TestHostChannelWithoutOnCloseReopensCleanly(t *testing.T) {
	e := loadWith(t, `
var ch = host.channel()
ch.onMessage(function(m) { ch.send('back:' + m) })
`)
	e.hub.CloseChannel(e.id)
	newID, err := e.hub.OpenChannel(e.sink, "plug")
	if err != nil {
		t.Fatalf("reopen after close: %v", err)
	}
	e.id = newID
	e.send("again")
	e.want(t, "back:again")
}

func TestHostFetchTruncatesLargeBody(t *testing.T) {
	big := strings.Repeat("a", (1<<25)+100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, big)
	}))
	defer srv.Close()
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.fetch(m).then(function(r) { ch.send(String(r.body.length)) },
                     function(err) { ch.send('reject:' + err) })
})
`)
	e.send(srv.URL + "/big")
	// The 32MiB transfer can outrun want()'s 3s REAL-TIME window when the
	// race detector and the rest of the suite run in parallel; 15s still
	// bounds the dead path (fetchClient's own timeout is 10s).
	frames := e.sink.waitFrames(1, 15*time.Second)
	if len(frames) != 1 {
		t.Fatalf("frames = %q, want exactly 1", frames)
	}
	f := frames[0]
	if len(f) < 1 || f[0] != e.id {
		t.Fatalf("frame %q must carry channel id %d", f, e.id)
	}
	if got := f[1:]; got != "33554432" {
		t.Fatalf("payload = %q, want %q", got, "33554432")
	}
}

func TestHostChannelNameDefaultAndExplicit(t *testing.T) {
	e := loadWith(t, `
var a = host.channel()
var b = host.channel('custom')
a.onMessage(function(m) { a.send(a.name + '|' + b.name) })
`)
	e.send("names")
	e.want(t, "plug|custom")
}

func TestHostLogRuns(t *testing.T) {
	// log() must not throw inside the loop; the echo proves the module kept
	// running after the log call.
	e := loadWith(t, `
var ch = host.channel('plug')
host.log('hello', 42)
ch.onMessage(function(m) { ch.send(m) })
`)
	e.send("still-alive")
	e.want(t, "still-alive")
}

func TestProtocolCloseDropsDialedConns(t *testing.T) {
	up := websocket.Upgrader{}
	accepted := make(chan struct{})
	closed := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		close(accepted)
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				once.Do(func() { close(closed) })
				return
			}
		}
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.dial('`+wsURL+`').then(function(c) { c.send('hi'); ch.send('dialed') })
})
`)
	e.send("go")
	e.want(t, "dialed")
	<-accepted
	e.runner.Close()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("runner.Close must close dialed connections")
	}
}

func TestHubCloseDropsDialedConns(t *testing.T) {
	up := websocket.Upgrader{}
	accepted := make(chan struct{})
	closed := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		close(accepted)
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				once.Do(func() { close(closed) })
				return
			}
		}
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.dial('`+wsURL+`').then(function(c) { c.send('hi'); ch.send('dialed') })
})
`)
	e.send("go")
	e.want(t, "dialed")
	<-accepted
	e.hub.Close() // onGone path: stop loop + close conns
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("hub close must drop dialed conns (onGone)")
	}
}

func TestHostWSBinaryFrameCloses(t *testing.T) {
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = c.WriteMessage(websocket.BinaryMessage, []byte{1, 2, 3})
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.dial('`+wsURL+`').then(function(c) {
    c.onMessage(function(f) { ch.send('text:' + f) })
    c.onClose(function() { ch.send('binary-killed') })
  })
})
`)
	e.send("go")
	e.want(t, "binary-killed")
}

func TestHostTCPSplitLines(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		_, _ = c.Write([]byte("ab"))      // split across writes
		time.Sleep(50 * time.Millisecond) // REAL-TIME: force two Read hits mid-line
		_, _ = c.Write([]byte("c\nd\n"))
	}()
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.dial('tcp://`+ln.Addr().String()+`').then(function(c) {
    c.onMessage(function(f) { ch.send('line:' + f) })
  })
})
`)
	e.send("go")
	frames := e.sink.waitFrames(2, 3*time.Second)
	if len(frames) != 2 {
		t.Fatalf("frames = %q, want [abc, d]", frames)
	}
	if frames[0][1:] != "line:abc" || frames[1][1:] != "line:d" {
		t.Fatalf("split-line reassembly wrong: %q", frames)
	}
}

// ---------------------------------------------------------------------------
// apps plugin protocol: the REAL plugins/apps/protocol.js through the full
// host chain (channel frame → goja module → host.fetch → gateway → reply
// frame), against a fake Open Connector admin API.

// appsGateway doubles the admin endpoint plus the public icon catalog:
// bearer-checked on the admin route, with per-path counters so the
// per-status connections read and the daemon-lifetime icon cache are
// assertable. The catalog route is bearer-less like the real one and reports
// a leaked token as a failure. Any other admin path is a 404, so a stray
// fetch of the retired providers catalog fails the status loudly.
func appsGateway(t *testing.T) (url string, connectionsHits *atomic.Int32) {
	t.Helper()
	var conn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/public/v1/apps" {
			if r.Header.Get("Authorization") != "" {
				t.Errorf("catalog request carried an Authorization header")
			}
			_, _ = w.Write([]byte(appsCatalogBody))
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok-9" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/connections":
			conn.Add(1)
			_, _ = w.Write([]byte(`[
{"id":"github:d","service":"github","authType":"oauth2","configured":true,"status":"active","virtual":false,"profile":{"accountId":"o","displayName":"octo","grantedScopes":[]}},
{"id":"gmail:d","service":"gmail","authType":"oauth2","configured":true,"status":"reauth_required","virtual":false,"profile":{"accountId":"g","displayName":"gm","grantedScopes":[]}},
{"id":"arxiv:d","service":"arxiv","authType":"no_auth","configured":true,"virtual":true,"profile":{"accountId":"a:public","displayName":"arXiv Public","grantedScopes":[]}},
{"id":"wikipedia:d","service":"wikipedia","authType":"no_auth","configured":true,"virtual":true}
]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &conn
}

// appsCatalogBody is the fake public catalog: an icon for github and arxiv
// (one connected, one no-login row), none for gmail or the profile-less
// wikipedia row, plus the malformed entries the real catalog has (no
// iconUrl, non-string iconUrl, no service).
const appsCatalogBody = `{"data":[
	{"service":"github","iconUrl":"https://static.oomol.com/logo/third-party/github.svg"},
	{"service":"gmail"},
	{"service":"arxiv","iconUrl":"https://static.oomol.com/logo/third-party/arxiv.svg"},
	{"service":"hackernews","iconUrl":42},
	{"iconUrl":"https://static.oomol.com/logo/third-party/orphan.svg"}
]}`

const (
	appsGitHubIcon = `,"iconUrl":"https://static.oomol.com/logo/third-party/github.svg"`
	appsArxivIcon  = `,"iconUrl":"https://static.oomol.com/logo/third-party/arxiv.svg"`
)

func loadApps(t *testing.T, cfg map[string]any) *hostEnv {
	t.Helper()
	root := filepath.Join("..", "..", "plugins", "apps")
	mod := ProtocolModule{Plugin: "apps", RootPath: root, Path: filepath.Join(root, "protocol.js"), Config: cfg}
	return loadMod(t, mod)
}

// appsConfig is cfg plus the catalog override pointing at url's catalog
// route: every test must pin catalogUrl to its fake, never the real host.
func appsConfig(url string, cfg map[string]any) map[string]any {
	out := map[string]any{"catalogUrl": url + "/public/v1/apps"}
	maps.Copy(out, cfg)
	return out
}

// appsPort is the fake gateway's port as the service's published port: the
// module builds the admin address from it.
func appsPort(t *testing.T, url string) (portStr string, port int) {
	t.Helper()
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	port, err = strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return portStr, port
}

// appsReady loads the real module managed and wires host.serviceState to a
// ready oc: the given published port, the console proxy on 41001 and the
// bearer the fake gateway wants in its env. host.config is the catalog pin
// alone — the address and token are the service's, never config's.
func appsReady(t *testing.T, url string, hostPort int) *hostEnv {
	t.Helper()
	e := loadApps(t, appsConfig(url, nil))
	e.runner.SetServiceStateFn(func(plugin, id string) (ServiceState, bool) {
		if plugin != "apps" || id != "oc" {
			t.Errorf("serviceState(%q, %q), want (apps, oc)", plugin, id)
		}
		return ServiceState{ID: "oc", State: "ready", HostPort: hostPort, ProxyPort: 41001, Env: map[string]string{"OOMOL_CONNECT_ADMIN_TOKEN": "tok-9"}}, true
	})
	return e
}

// appsStatusHead is the placing fields every ready status opens with: the
// service as the card may see it (env stripped). No character of the token
// appears anywhere in a frame.
func appsStatusHead(port string) string {
	return `{"type":"status","service":{"id":"oc","state":"ready","hostPort":` + port + `,"proxyPort":41001}`
}

// The happy path pins the full normalization: the one connections list split
// on the virtual flag (credential rows connected, "reauth" on
// reauth_required; virtual rows the no-login group, in list order), names
// from profile.displayName with the service id as the fallback, and iconUrl
// carried exactly on the rows the public catalog has an icon for. The list
// is read once per status frame; the icon catalog once per daemon lifetime.
func TestAppsProtocolStatusChain(t *testing.T) {
	url, connHits := appsGateway(t)
	port, portNum := appsPort(t, url)
	e := appsReady(t, url, portNum)
	wantReply := appsStatusHead(port) + `,"connected":[{"service":"github","name":"octo","state":"ok"` + appsGitHubIcon + `},{"service":"gmail","name":"gm","state":"reauth"}],"noauth":[{"service":"arxiv","name":"arXiv"` + appsArxivIcon + `},{"service":"wikipedia","name":"wikipedia"}]}`
	e.send(`{"type":"status"}`)
	e.want(t, wantReply)
	e.send(`{"type":"status"}`)
	frames := e.sink.waitFrames(2, 3*time.Second)
	if len(frames) != 2 {
		t.Fatalf("frames = %q, want two status replies", frames)
	}
	if got := frames[1][1:]; got != wantReply {
		t.Fatalf("second reply = %q, want %q", got, wantReply)
	}
	if got := connHits.Load(); got != 2 {
		t.Fatalf("connections hits = %d, want 2 (one per status)", got)
	}
}

// A dead published port surfaces as the honest gateway_unreachable frame,
// with the placing fields kept so the card keeps its console.
func TestAppsProtocolGatewayUnreachable(t *testing.T) {
	url, connHits := appsGateway(t)
	dead, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadPort := dead.Addr().(*net.TCPAddr).Port
	_ = dead.Close()
	e := appsReady(t, url, deadPort)
	e.send(`{"type":"status"}`)
	e.want(t, appsStatusHead(strconv.Itoa(deadPort))+`,"error":"gateway_unreachable"}`)
	if connHits.Load() != 0 {
		t.Fatalf("live gateway hits = %d, want 0: the module must address the service's port", connHits.Load())
	}
}

// Non-status frames (and unparseable ones) get no reply — the module's
// onMessage filter, not just the status path, is part of the contract.
func TestAppsProtocolIgnoresNonStatusFrames(t *testing.T) {
	url, connHits := appsGateway(t)
	_, portNum := appsPort(t, url)
	e := appsReady(t, url, portNum)
	e.send("not json at all")
	e.send(`{"type":"refresh"}`)
	// waitFrames' REAL-TIME window doubles as the no-reply observation: a
	// wrongly sent reply would land on the event loop within it.
	if frames := e.sink.waitFrames(1, 150*time.Millisecond); len(frames) != 0 {
		t.Fatalf("frames = %q, want none", frames)
	}
	if connHits.Load() != 0 {
		t.Fatalf("gateway hits = %d, want 0", connHits.Load())
	}
}

// appsRefusalGateway answers the admin route with a valid body except on
// path, which answers a bare status. The list is the only admin call, so a
// refusal there is the only failure to exercise.
func appsRefusalGateway(t *testing.T, path string, code int) (url string, hits *atomic.Int32) {
	t.Helper()
	var hit atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == path {
			hit.Add(1)
			w.WriteHeader(code)
			return
		}
		switch r.URL.Path {
		case "/api/connections":
			_, _ = w.Write([]byte(`[{"id":"github:d","service":"github","authType":"oauth2","configured":true,"status":"active","virtual":false,"profile":{"accountId":"o","displayName":"octo","grantedScopes":[]}}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &hit
}

// A refused admin call is an outage like any other code: the answer is
// gateway_unreachable with the placing fields kept, and since the list is
// read on every status nothing is cached — the next status retries it.
func TestAppsProtocolRefusedCallChain(t *testing.T) {
	cases := []struct {
		name, path string
		code       int
	}{
		{"connections 401", "/api/connections", http.StatusUnauthorized},
		{"connections 403", "/api/connections", http.StatusForbidden},
		{"connections 503", "/api/connections", http.StatusServiceUnavailable},
		{"connections 500", "/api/connections", http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url, hits := appsRefusalGateway(t, tc.path, tc.code)
			port, portNum := appsPort(t, url)
			e := appsReady(t, url, portNum)
			want := appsStatusHead(port) + `,"error":"gateway_unreachable"}`
			e.send(`{"type":"status"}`)
			e.want(t, want)
			e.send(`{"type":"status"}`)
			e.wantNth(t, 2, want)
			if got := hits.Load(); got != 2 {
				t.Fatalf("%s hits = %d, want 2 (refusal never cached, retried each status)", tc.path, got)
			}
		})
	}
}

// The service lifecycle through the real module and the real
// host.serviceState: the module reads the service from the host on every
// status, takes the bearer from its env and the gateway address from its
// published port, and never puts env on the wire. A daemon push (Notify) for
// a pending state answers service_pending at once; one saying ready is
// answered like a status request, with the sticky tools flag the push carried.
func TestAppsProtocolManagedChain(t *testing.T) {
	url, connHits := appsGateway(t)
	portStr, port := appsPort(t, url)
	// The catalog pin is the whole config: nothing names a mode or an address.
	e := loadApps(t, appsConfig(url, nil))
	state := ServiceState{ID: "oc", State: "pulling"}
	e.runner.SetServiceStateFn(func(plugin, id string) (ServiceState, bool) {
		if plugin != "apps" || id != "oc" {
			t.Errorf("serviceState(%q, %q), want (apps, oc)", plugin, id)
		}
		return state, true
	})
	const pending = `{"type":"status","service":{"id":"oc","state":"pulling"},"error":"service_pending"}`
	e.runner.Notify(`{"type":"service","service":{"id":"oc","state":"pulling"}}`)
	e.want(t, pending)
	e.send(`{"type":"status"}`)
	e.wantNth(t, 2, pending)
	if got := connHits.Load(); got != 0 {
		t.Fatalf("gateway hits while pending = %d, want 0", got)
	}
	state = ServiceState{ID: "oc", State: "ready", HostPort: port, ProxyPort: 41001, Env: map[string]string{"OOMOL_CONNECT_ADMIN_TOKEN": "tok-9"}}
	e.runner.Notify(`{"type":"service","service":{"id":"oc","state":"ready"},"toolsNewEnginesOnly":true}`)
	e.wantNth(t, 3, appsStatusHead(portStr)+`,"connected":[{"service":"github","name":"octo","state":"ok"`+appsGitHubIcon+`},{"service":"gmail","name":"gm","state":"reauth"}],"noauth":[{"service":"arxiv","name":"arXiv"`+appsArxivIcon+`},{"service":"wikipedia","name":"wikipedia"}],"toolsNewEnginesOnly":true}`)
	if got := connHits.Load(); got != 1 {
		t.Fatalf("connections hits = %d, want 1 (the ready push fetched the gateway on the service port)", got)
	}
	// A push without the flag, for a crash: still echoed, and the error
	// verbatim.
	state = ServiceState{ID: "oc", State: "crashed", Error: "exit 137"}
	e.runner.Notify(`{"type":"service","service":{"id":"oc","state":"crashed","error":"exit 137"}}`)
	e.wantNth(t, 4, `{"type":"status","service":{"id":"oc","state":"crashed","error":"exit 137"},"error":"service_unavailable","toolsNewEnginesOnly":true}`)
	for _, f := range e.sink.waitFrames(4, time.Second) {
		if strings.Contains(f, "tok-9") || strings.Contains(f, "env") {
			t.Fatalf("frame leaks the managed token: %q", f)
		}
	}
}

// appsCatalogGateway serves the admin route like appsGateway (minus the
// bearer check) and hands the catalog route to the test with its 1-based
// hit number: the catalog failure/retry tests need per-call control of
// that one route.
func appsCatalogGateway(t *testing.T, catalog func(w http.ResponseWriter, r *http.Request, hit int)) (url string, catalogHits *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/connections":
			_, _ = w.Write([]byte(`[{"id":"github:d","service":"github","authType":"oauth2","configured":true,"status":"active","virtual":false,"profile":{"accountId":"o","displayName":"octo","grantedScopes":[]}}]`))
		case "/public/v1/apps":
			catalog(w, r, int(hits.Add(1)))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &hits
}

// The one-row status bodies (the catalog gateways serve a single github
// connection), with and without its icon.
func appsStatusGitHub(port string) string {
	return appsStatusHead(port) + `,"connected":[{"service":"github","name":"octo","state":"ok"` + appsGitHubIcon + `}],"noauth":[]}`
}

func appsStatusNoIcons(port string) string {
	return appsStatusHead(port) + `,"connected":[{"service":"github","name":"octo","state":"ok"}],"noauth":[]}`
}

// The public catalog is a second fetch on the first status, cached for the
// daemon lifetime, and never sees the bearer.
func TestAppsProtocolIconCatalogChain(t *testing.T) {
	url, hits := appsCatalogGateway(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("catalog request carried an Authorization header")
		}
		_, _ = w.Write([]byte(appsCatalogBody))
	})
	port, portNum := appsPort(t, url)
	e := appsReady(t, url, portNum)
	for i := 1; i <= 2; i++ {
		e.send(`{"type":"status"}`)
		e.wantNth(t, i, appsStatusGitHub(port))
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("catalog hits = %d, want 1 (daemon-lifetime cache)", got)
	}
}

// A failed catalog fetch is decoration failing, not the status: the reply
// still lands (rows without iconUrl) and the cache stays empty, so the
// next status retries and heals.
func TestAppsProtocolIconCatalogFailureChain(t *testing.T) {
	cases := []struct {
		name   string
		answer func(w http.ResponseWriter)
	}{
		{"non-200", func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) }},
		{"unparseable", func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"trunc`)) }},
		{"wrong shape", func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"data":"nope"}`)) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url, hits := appsCatalogGateway(t, func(w http.ResponseWriter, _ *http.Request, hit int) {
				if hit == 1 {
					tc.answer(w)
					return
				}
				_, _ = w.Write([]byte(appsCatalogBody))
			})
			port, portNum := appsPort(t, url)
			e := appsReady(t, url, portNum)
			e.send(`{"type":"status"}`)
			e.wantNth(t, 1, appsStatusNoIcons(port))
			if got := hits.Load(); got != 1 {
				t.Fatalf("catalog hits after the first status = %d, want 1", got)
			}
			e.send(`{"type":"status"}`)
			e.wantNth(t, 2, appsStatusGitHub(port))
			if got := hits.Load(); got != 2 {
				t.Fatalf("catalog hits after the second status = %d, want 2 (failure not cached)", got)
			}
			// The second request itself consumed the landing: no push on top.
			if frames := e.sink.waitFrames(3, 150*time.Millisecond); len(frames) != 2 {
				t.Fatalf("frames = %d, want exactly 2 (the healing status consumed the catalog, no push)", len(frames))
			}
		})
	}
}

// A slow catalog must not hold the status: the first reply goes out without
// icons, and when the catalog lands the module pushes one status with them
// — exactly one, verified in the real goja runtime (the vitest suite fakes
// the timers).
func TestAppsProtocolIconLatePushChain(t *testing.T) {
	release := make(chan struct{})
	url, hits := appsCatalogGateway(t, func(w http.ResponseWriter, _ *http.Request, hit int) {
		if hit == 1 {
			<-release
		}
		_, _ = w.Write([]byte(appsCatalogBody))
	})
	port, portNum := appsPort(t, url)
	e := loadApps(t, appsConfig(url, map[string]any{"iconWaitMs": 20}))
	e.runner.SetServiceStateFn(func(plugin, id string) (ServiceState, bool) {
		return ServiceState{ID: "oc", State: "ready", HostPort: portNum, ProxyPort: 41001, Env: map[string]string{"OOMOL_CONNECT_ADMIN_TOKEN": "tok-9"}}, true
	})
	e.send(`{"type":"status"}`)
	e.wantNth(t, 1, appsStatusNoIcons(port))
	close(release)
	e.wantNth(t, 2, appsStatusGitHub(port))
	if got := hits.Load(); got != 1 {
		t.Fatalf("catalog hits = %d, want 1 (the push read the cache)", got)
	}
	if frames := e.sink.waitFrames(3, 150*time.Millisecond); len(frames) != 2 {
		t.Fatalf("frames after the push = %d, want exactly 2 (one push per landing)", len(frames))
	}
}

// An empty but well-formed catalog is a success: cached, not refetched.
func TestAppsProtocolIconCatalogEmptyChain(t *testing.T) {
	url, hits := appsCatalogGateway(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	})
	port, portNum := appsPort(t, url)
	e := appsReady(t, url, portNum)
	e.send(`{"type":"status"}`)
	e.wantNth(t, 1, appsStatusNoIcons(port))
	e.send(`{"type":"status"}`)
	e.wantNth(t, 2, appsStatusNoIcons(port))
	if got := hits.Load(); got != 1 {
		t.Fatalf("catalog hits = %d, want 1 (empty catalog cached)", got)
	}
}
