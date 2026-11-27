package plugins

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func TestHostFetchTruncatesLargeBody(t *testing.T) {
	big := strings.Repeat("a", (1<<20)+100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, big)
	}))
	defer srv.Close()
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) {
  host.fetch(m).then(function(r) { ch.send(String(r.body.length)) })
})
`)
	e.send(srv.URL + "/big")
	e.want(t, "1048576")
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
