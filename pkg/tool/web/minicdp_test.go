package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/liuy/gbot/pkg/tool/web/scrapers"
)

func TestDisguiseUA(t *testing.T) {
	chromeWinUA := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "chrome headless linux",
			in:   "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/131.0.0.0 Safari/537.36",
			want: chromeWinUA,
		},
		{
			name: "edge headless linux",
			in:   "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessEdg/131.0.0.0 Safari/537.36 Edg/131.0.0.0",
			want: chromeWinUA,
		},
		{
			name: "android keeps platform",
			in:   "Mozilla/5.0 (Linux; Android 13; Pixel 7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36",
			want: "Mozilla/5.0 (Linux; Android 13; Pixel 7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36",
		},
		{
			// Android must suppress the re-platform even when the platform
			// string carries the exact X11 needle.
			name: "android with X11 needle keeps platform",
			in:   "Mozilla/5.0 (X11; Linux x86_64; Android 13) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36",
			want: "Mozilla/5.0 (X11; Linux x86_64; Android 13) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36",
		},
		{
			// Replace counts are 1: only the first token of each brand moves.
			name: "double headless-edg token replaces once",
			in:   "X HeadlessEdg/1.2.3 Y HeadlessEdg/4.5.6 Z",
			want: "X Chrome/1.2.3 Y HeadlessEdg/4.5.6 Z",
		},
		{
			name: "double headless-chrome token replaces once",
			in:   "A HeadlessChrome/1.0 B HeadlessChrome/2.0 C",
			want: "A Chrome/1.0 B HeadlessChrome/2.0 C",
		},
		{
			name: "double X11 needle replaces once",
			in:   "U X11; Linux x86_64 V X11; Linux x86_64 W",
			want: "U Windows NT 10.0; Win64; x64 V X11; Linux x86_64 W",
		},
		{
			name: "already disguised is idempotent",
			in:   chromeWinUA,
			want: chromeWinUA,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := disguiseUA(tc.in)
			if got != tc.want {
				t.Errorf("disguiseUA() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIsExecutableFile_Platforms(t *testing.T) {
	// Windows: Go's FileMode never carries exec bits (types_windows.go only
	// adds 0111 to dirs), so the unix exec-bit test rejects every browser —
	// Edge on its fixed path was judged non-executable on a real win11 guest.
	// The verdict there comes from the PATHEXT-style extension check instead,
	// mirroring exec.LookPath semantics.
	if !isExecutableFileOn("windows", ".exe", 0o444, false) {
		t.Error("windows .exe regular file 0444 should be executable")
	}
	if isExecutableFileOn("windows", ".txt", 0o444, false) {
		t.Error("windows .txt must not pass as executable")
	}
	if isExecutableFileOn("windows", ".exe", 0o444, true) {
		t.Error("directories must never pass, regardless of extension")
	}
	// Unix: exec bit decides, extension is irrelevant.
	if !isExecutableFileOn("linux", "", 0o755, false) {
		t.Error("linux 0755 regular file should be executable")
	}
	if isExecutableFileOn("linux", ".exe", 0o644, false) {
		t.Error("linux 0644 file without exec bits must not pass")
	}
}

func TestChromePathNames(t *testing.T) {
	want := []string{"google-chrome", "google-chrome-stable", "chrome", "chromium", "chromium-browser", "msedge", "edge"}
	for _, goos := range []string{"linux", "windows", "darwin"} {
		got := chromePathNames(goos)
		if !slices.Equal(got, want) {
			t.Errorf("chromePathNames(%q) = %v, want %v", goos, got, want)
		}
	}
}

func TestChromeFixedPaths(t *testing.T) {
	if got := chromeFixedPaths("linux"); got != nil {
		t.Errorf("chromeFixedPaths(linux) = %v, want nil", got)
	}

	dir := t.TempDir()
	t.Setenv("ProgramFiles(x86)", dir)
	wantWin := []string{filepath.Join(dir, "Microsoft", "Edge", "Application", "msedge.exe")}
	if got := chromeFixedPaths("windows"); !slices.Equal(got, wantWin) {
		t.Errorf("chromeFixedPaths(windows) = %v, want %v", got, wantWin)
	}

	wantMac := []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
	}
	if got := chromeFixedPaths("darwin"); !slices.Equal(got, wantMac) {
		t.Errorf("chromeFixedPaths(darwin) = %v, want %v", got, wantMac)
	}
}

func TestIsExecutableFile(t *testing.T) {
	dir := t.TempDir()
	execFile := filepath.Join(dir, "exec-bin")
	if err := os.WriteFile(execFile, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	plainFile := filepath.Join(dir, "plain")
	if err := os.WriteFile(plainFile, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	if !isExecutableFile(execFile) {
		t.Errorf("isExecutableFile(%q) = false for a 0o755 regular file", execFile)
	}
	if isExecutableFile(plainFile) {
		t.Errorf("isExecutableFile(%q) = true for a 0o644 file", plainFile)
	}
	if isExecutableFile(dir) {
		t.Errorf("isExecutableFile(%q) = true for a directory", dir)
	}
}

// ---------------------------------------------------------------------------
// fakeBrowser — a stand-in Chrome: real HTTP control endpoints and a real WS
// upgrade over TCP, so the protocol layer is exercised at the network
// boundary with only Chrome itself faked. Constructing canned response
// structs would bypass the reader goroutine and prove nothing.
// ---------------------------------------------------------------------------

type fakeBrowser struct {
	srv *httptest.Server
	mu  sync.Mutex
	// writeMu serializes ws writes: handleRequest runs per frame so a
	// scripted reply may block, and gorilla panics on concurrent writes.
	writeMu      sync.Mutex
	methods      []string                     // CDP method names in arrival order
	requests     []map[string]any             // decoded request frames in arrival order
	puts         int                          // /json/new hits
	putMethod    string                       // HTTP verb the client used for /json/new
	putQuery     string                       // /json/new query string
	closeHits    int                          // /json/close hits
	putStatus    int                          // status to return from /json/new
	putBody      string                       // verbatim /json/new body override (status stays putStatus)
	closeStatus  int                          // status to return from /json/close
	wsURLWritten string                       // the webSocketDebuggerURL handed to the client
	injectFrames []string                     // frames written before each scripted reply
	evalQueue    []map[string]any             // scripted {rs,n} poll answers; last repeats
	forcedValue  string                       // reply value override for Runtime.evaluate
	replyFn      func(req map[string]any) any // scripted response; nil return = write nothing
	afterWrite   func(req map[string]any)     // runs after a response hits the wire
	methodSeen   chan string                  // signaled per recorded request
	conns        []*websocket.Conn            // live server-side conns for forced closes
	live         int                          // conns whose read loop is still running
}

func newFakeBrowser(t *testing.T) *fakeBrowser {
	t.Helper()
	fb := &fakeBrowser{putStatus: http.StatusOK, closeStatus: http.StatusOK, methodSeen: make(chan string, 256)}
	upgrader := websocket.Upgrader{}
	mux := http.NewServeMux()
	mux.HandleFunc("/json/new", func(w http.ResponseWriter, r *http.Request) {
		fb.mu.Lock()
		fb.puts++
		fb.putMethod = r.Method
		fb.putQuery = r.URL.RawQuery
		status := fb.putStatus
		body := fb.putBody
		fb.mu.Unlock()
		if body != "" {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		wsURL := "ws://" + r.Host + "/devtools/page/T1"
		fb.mu.Lock()
		fb.wsURLWritten = wsURL
		fb.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"T1","type":"page","webSocketDebuggerUrl":%q}`, wsURL)
	})
	mux.HandleFunc("/json/close/", func(w http.ResponseWriter, r *http.Request) {
		fb.mu.Lock()
		fb.closeHits++
		status := fb.closeStatus
		fb.mu.Unlock()
		// A real Chrome kills the tab's WS when the target closes; the fake
		// must do the same or early-teardown mutants stay invisible.
		fb.closeWS()
		w.WriteHeader(status)
		_, _ = w.Write([]byte("Target is closing"))
	})
	mux.HandleFunc("/devtools/page/", func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		fb.mu.Lock()
		fb.conns = append(fb.conns, ws)
		fb.live++
		fb.mu.Unlock()
		defer func() {
			fb.mu.Lock()
			fb.live--
			fb.mu.Unlock()
		}()
		for {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			var req map[string]any
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			go fb.handleRequest(ws, req)
		}
	})
	fb.srv = httptest.NewServer(mux)
	t.Cleanup(fb.srv.Close)
	return fb
}

// handleRequest runs per request frame so one scripted reply may block
// without stalling the read loop (out-of-order reply tests need this).
func (fb *fakeBrowser) handleRequest(ws *websocket.Conn, req map[string]any) {
	fb.mu.Lock()
	if m, ok := req["method"].(string); ok {
		fb.methods = append(fb.methods, m)
		select {
		case fb.methodSeen <- m:
		default:
		}
	}
	fb.requests = append(fb.requests, req)
	inject := append([]string(nil), fb.injectFrames...)
	replyFn := fb.replyFn
	fb.mu.Unlock()
	for _, f := range inject {
		fb.writeMu.Lock()
		_ = ws.WriteMessage(websocket.TextMessage, []byte(f))
		fb.writeMu.Unlock()
	}
	var resp any
	if replyFn != nil {
		resp = replyFn(req)
	} else {
		resp = fb.defaultReply(req)
	}
	if resp == nil {
		return
	}
	b, err := json.Marshal(resp)
	if err != nil {
		return
	}
	fb.writeMu.Lock()
	err = ws.WriteMessage(websocket.TextMessage, b)
	fb.writeMu.Unlock()
	if err != nil {
		return
	}
	fb.mu.Lock()
	after := fb.afterWrite
	fb.mu.Unlock()
	if after != nil {
		after(req)
	}
}

// defaultReply echoes the request id with the scripted evaluate value (or the
// expression itself when no value is scripted), the shape real Chrome uses
// for returnByValue string results.
func (fb *fakeBrowser) defaultReply(req map[string]any) any {
	id, _ := req["id"].(float64)
	params, _ := req["params"].(map[string]any)
	expr, _ := params["expression"].(string)
	method, _ := req["method"].(string)
	fb.mu.Lock()
	defer fb.mu.Unlock()
	var val any
	switch {
	case method == "Runtime.evaluate" && fb.evalQueue != nil:
		val = fb.evalQueue[0]
		if len(fb.evalQueue) > 1 {
			fb.evalQueue = fb.evalQueue[1:]
		}
	case method == "Runtime.evaluate" && fb.forcedValue != "":
		val = fb.forcedValue
	default:
		val = expr
	}
	return map[string]any{
		"id":     id,
		"result": map[string]any{"result": map[string]any{"type": "string", "value": val}},
	}
}

func (fb *fakeBrowser) closeWS() {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	for _, c := range fb.conns {
		_ = c.Close()
	}
}

func (fb *fakeBrowser) snapshotMethods() []string {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return append([]string(nil), fb.methods...)
}

// liveConns reports server-side sockets whose read loop is still running —
// zero means the client side closed the page websocket.
func (fb *fakeBrowser) liveConns() int {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return fb.live
}

// evalResultValue unwraps a call() result the way evalValue does, for tests
// that drive call() directly.
func evalResultValue(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var decoded struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	return decoded.Result.Value
}

func TestCDPCallPairsIDs(t *testing.T) {
	fb := newFakeBrowser(t)
	var mu sync.Mutex
	var firstID any
	secondWritten := make(chan struct{})
	var once sync.Once
	fb.replyFn = func(req map[string]any) any {
		mu.Lock()
		isFirst := firstID == nil
		if isFirst {
			firstID = req["id"]
		}
		mu.Unlock()
		if isFirst {
			// Hold the first reply until the second one is on the wire.
			select {
			case <-secondWritten:
			case <-time.After(5 * time.Second):
				return map[string]any{"id": req["id"], "error": map[string]any{"code": -32000, "message": "pairing test timeout"}}
			}
		}
		return fb.defaultReply(req)
	}
	fb.afterWrite = func(req map[string]any) {
		mu.Lock()
		isFirst := firstID != nil && req["id"] == firstID
		mu.Unlock()
		if !isFirst {
			once.Do(func() { close(secondWritten) })
		}
	}

	ctx := context.Background()
	c, _, err := openTab(ctx, fb.srv.URL)
	if err != nil {
		t.Fatalf("openTab: %v", err)
	}
	defer c.close()

	type outcome struct {
		val string
		err error
	}
	resAlpha := make(chan outcome, 1)
	resBeta := make(chan outcome, 1)
	go func() {
		raw, err := c.call(ctx, "Runtime.evaluate", map[string]any{"expression": "alpha"})
		if err != nil {
			resAlpha <- outcome{err: err}
			return
		}
		resAlpha <- outcome{val: evalResultValue(t, raw)}
	}()
	go func() {
		raw, err := c.call(ctx, "Runtime.evaluate", map[string]any{"expression": "beta"})
		if err != nil {
			resBeta <- outcome{err: err}
			return
		}
		resBeta <- outcome{val: evalResultValue(t, raw)}
	}()

	outA := <-resAlpha
	outB := <-resBeta
	if outA.err != nil || outB.err != nil {
		t.Fatalf("call errors: alpha=%v beta=%v", outA.err, outB.err)
	}
	// Each caller must get its own value even though the other's reply hit
	// the wire first — dispatch by id, not by channel order.
	if outA.val != "alpha" {
		t.Errorf("alpha caller got %q, want alpha", outA.val)
	}
	if outB.val != "beta" {
		t.Errorf("beta caller got %q, want beta", outB.val)
	}
}

func TestCDPCallErrorReply(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.replyFn = func(req map[string]any) any {
		return map[string]any{"id": req["id"], "error": map[string]any{"code": -32000, "message": "browser idle"}}
	}
	ctx := context.Background()
	c, _, err := openTab(ctx, fb.srv.URL)
	if err != nil {
		t.Fatalf("openTab: %v", err)
	}
	defer c.close()

	_, err = c.call(ctx, "Page.navigate", map[string]any{"url": "http://example.com/"})
	if err == nil {
		t.Fatal("expected error from a CDP error reply")
	}
	if !strings.Contains(err.Error(), "browser idle") {
		t.Errorf("error = %v, want to contain 'browser idle'", err)
	}
	if !strings.Contains(err.Error(), "Page.navigate") {
		t.Errorf("error = %v, want to name the method", err)
	}
}

func TestCDPCallConnectionLost(t *testing.T) {
	fb := newFakeBrowser(t)
	// The scripted reply must never be written — a closing server that
	// still answered would make the call succeed legitimately.
	fb.replyFn = func(req map[string]any) any { return nil }
	ctx := context.Background()
	c, _, err := openTab(ctx, fb.srv.URL)
	if err != nil {
		t.Fatalf("openTab: %v", err)
	}
	defer c.close()

	callErr := make(chan error, 1)
	go func() {
		_, err := c.call(ctx, "Runtime.evaluate", map[string]any{"expression": "m"})
		callErr <- err
	}()
	<-fb.methodSeen // request reached the server; pending entry is registered
	fb.closeWS()

	select {
	case err := <-callErr:
		if err == nil {
			t.Fatal("expected error after the connection died")
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want a connection-lost error not a ctx error", err)
		}
		if !strings.Contains(err.Error(), "connection lost") {
			t.Errorf("error = %v, want to contain 'connection lost'", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("call did not return after the server closed the socket")
	}
}

func TestCDPCallCtxDeadline(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.replyFn = func(req map[string]any) any { return nil } // never replies
	c, _, err := openTab(context.Background(), fb.srv.URL)
	if err != nil {
		t.Fatalf("openTab: %v", err)
	}
	defer c.close()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now() // REAL-TIME: bounding a real socket deadline
	_, err = c.call(ctx, "Runtime.evaluate", map[string]any{"expression": "m"})
	if err == nil {
		t.Fatal("expected deadline error from a silent server")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want to wrap context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "Runtime.evaluate") {
		t.Errorf("error = %v, want to name the method", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("call took %v; the 50ms deadline must bound it", elapsed)
	}
	// The deadline path must not leave the conn mutex locked: a follow-up
	// call on the same conn still works (bounded by its own ctx).
	ctx2, cancel2 := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel2()
	done := make(chan error, 1)
	go func() {
		_, err := c.call(ctx2, "Runtime.evaluate", map[string]any{"expression": "m"})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("follow-up call on a silent server must hit its own deadline")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("follow-up call hung; the deadline path leaked the conn mutex")
	}
}

func TestCDPCallEventsIgnored(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.injectFrames = []string{`{"method":"Page.frameStoppedLoading","params":{}}`}
	ctx := context.Background()
	c, _, err := openTab(ctx, fb.srv.URL)
	if err != nil {
		t.Fatalf("openTab: %v", err)
	}
	defer c.close()

	raw, err := c.call(ctx, "Runtime.evaluate", map[string]any{"expression": "m"})
	if err != nil {
		t.Fatalf("call error: %v", err)
	}
	if got := evalResultValue(t, raw); got != "m" {
		t.Errorf("value = %q, want m (event frames must not poison the reply)", got)
	}
}

func TestCDPCallReadLimit(t *testing.T) {
	fb := newFakeBrowser(t)
	saved := cdpMaxFrameBytes
	cdpMaxFrameBytes = 64
	defer func() { cdpMaxFrameBytes = saved }()
	fb.forcedValue = strings.Repeat("x", 1024)

	ctx := context.Background()
	c, _, err := openTab(ctx, fb.srv.URL)
	if err != nil {
		t.Fatalf("openTab: %v", err)
	}
	defer c.close()

	done := make(chan error, 1)
	go func() {
		_, err := c.call(ctx, "Runtime.evaluate", map[string]any{"expression": "m"})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error for an oversized frame")
		}
		if !strings.Contains(err.Error(), "connection lost") {
			t.Errorf("error = %v, want the connection-lost path", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("call hung on an oversized frame; the read limit must abort it")
	}
}

func TestEvalValueExceptionDetails(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.replyFn = func(req map[string]any) any {
		return map[string]any{
			"id": req["id"],
			"result": map[string]any{
				"result":           map[string]any{"type": "object"},
				"exceptionDetails": map[string]any{"text": "SyntaxError: x"},
			},
		}
	}
	ctx := context.Background()
	c, _, err := openTab(ctx, fb.srv.URL)
	if err != nil {
		t.Fatalf("openTab: %v", err)
	}
	defer c.close()

	_, err = evalValue(ctx, c, "1+")
	if err == nil {
		t.Fatal("expected error from exceptionDetails")
	}
	if !strings.Contains(err.Error(), "SyntaxError") {
		t.Errorf("error = %v, want to contain 'SyntaxError'", err)
	}
}

func TestNewTabPutAndParse(t *testing.T) {
	fb := newFakeBrowser(t)
	tabID, wsURL, err := newTab(context.Background(), fb.srv.URL)
	if err != nil {
		t.Fatalf("newTab: %v", err)
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if tabID != "T1" {
		t.Errorf("tabID = %q, want T1", tabID)
	}
	if wsURL != fb.wsURLWritten {
		t.Errorf("wsURL = %q, want verbatim %q", wsURL, fb.wsURLWritten)
	}
	if fb.puts != 1 {
		t.Errorf("puts = %d, want 1", fb.puts)
	}
	if fb.putMethod != http.MethodPut {
		t.Errorf("verb = %q, want PUT (Chrome >=111 rejects GET on /json/new)", fb.putMethod)
	}
	if fb.putQuery != "url=about:blank" {
		t.Errorf("query = %q, want url=about:blank", fb.putQuery)
	}
}

func TestNewTabStatusError(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.putStatus = 500
	_, _, err := newTab(context.Background(), fb.srv.URL)
	if err == nil {
		t.Fatal("expected error from a 500 /json/new")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("error = %v, want to mention the status", err)
	}
}

func TestCloseTabIsSilent(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.closeStatus = http.StatusNotFound
	closeTab(fb.srv.URL, "T1") // must not panic; no return value by design
	// A dead control endpoint must also be survivable (bounded by
	// pageCloseTimeout, errors ignored).
	closeTab("http://127.0.0.1:9", "T2")
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if fb.closeHits != 1 {
		t.Errorf("close hits = %d, want 1", fb.closeHits)
	}
}

func TestWaitForRender(t *testing.T) {
	// Each subtest scripts the poll answers; a fresh fake per subtest keeps
	// the queues independent.
	cases := []struct {
		name    string
		queue   []map[string]any
		wantMin time.Duration
		wantMax time.Duration // 0 = no upper band beyond maxWait
	}{
		{
			name:    "zero children never settles so the full window runs",
			queue:   []map[string]any{{"rs": "complete", "n": 0}, {"rs": "complete", "n": 0}},
			wantMin: 380 * time.Millisecond,
		},
		{
			name:    "stable body settles on the second read",
			queue:   []map[string]any{{"rs": "complete", "n": 1}, {"rs": "complete", "n": 1}},
			wantMax: 2 * 50 * time.Millisecond,
		},
		{
			name:    "late child settles after the count repeats",
			queue:   []map[string]any{{"rs": "complete", "n": 0}, {"rs": "complete", "n": 1}, {"rs": "complete", "n": 1}},
			wantMin: 2 * 50 * time.Millisecond,
			wantMax: 380 * time.Millisecond,
		},
		{
			name:    "loading readyState alone must block settling",
			queue:   []map[string]any{{"rs": "loading", "n": 3}, {"rs": "loading", "n": 3}},
			wantMin: 380 * time.Millisecond,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb := newFakeBrowser(t)
			fb.evalQueue = tc.queue
			ctx := context.Background()
			c, _, err := openTab(ctx, fb.srv.URL)
			if err != nil {
				t.Fatalf("openTab: %v", err)
			}
			defer c.close()

			start := time.Now() // REAL-TIME: pinning the render-settle window
			err = waitForRender(ctx, c, 50*time.Millisecond, 400*time.Millisecond)
			d := time.Since(start)
			if err != nil {
				t.Fatalf("waitForRender error: %v (deadline return must be nil)", err)
			}
			if d < tc.wantMin {
				t.Errorf("returned after %v, want >= %v", d, tc.wantMin)
			}
			if tc.wantMax != 0 && d >= tc.wantMax {
				t.Errorf("returned after %v, want < %v", d, tc.wantMax)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Shared Chrome pool setup — all Chrome tests reuse the same instance.
// ---------------------------------------------------------------------------

var chromeAvailable bool

func init() {
	_, chromeAvailable = findChromeBin()
}

// ---------------------------------------------------------------------------
// findChromeBin — dynamic discovery (a cached miss would hide a browser
// installed after the daemon started; the launch path re-runs the probe per
// start, so caching the miss buys microseconds and costs a restart).
// ---------------------------------------------------------------------------

func TestFindChromeBin_DiscoversAfterInstall(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("CHROME_PATH", "")
	if _, ok := findChromeBin(); ok {
		t.Fatal("expected no browser on an empty PATH")
	}
	bin := filepath.Join(dir, "chromium")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, ok := findChromeBin()
	if !ok || got != bin {
		t.Fatalf("expected %q discovered on the next probe, got %q ok=%v", bin, got, ok)
	}
}

func TestFindChromeBin_EnvOverride(t *testing.T) {
	dir := t.TempDir()
	custom := filepath.Join(dir, "my-chrome")
	if err := os.WriteFile(custom, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("CHROME_PATH", custom)
	got, ok := findChromeBin()
	if !ok || got != custom {
		t.Fatalf("expected CHROME_PATH %q to win, got %q ok=%v", custom, got, ok)
	}
}

func TestFindChromeBin_IgnoresUnusableEnvOverride(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "chromium")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	// A directory and a non-executable file both fail the probe's contract;
	// PATH must still get a say rather than the fetch failing later.
	for _, bad := range []string{dir, filepath.Join(dir, "not-exec")} {
		if bad != dir {
			if err := os.WriteFile(bad, []byte("nope"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("CHROME_PATH", bad)
		got, ok := findChromeBin()
		if !ok || got != bin {
			t.Fatalf("CHROME_PATH=%q: expected fallback to %q, got %q ok=%v", bad, bin, got, ok)
		}
	}
}

// A wedged binary must not hold the startup probe (and with it p.mu) forever.
func TestChromePool_StartupProbeDeadline(t *testing.T) {
	script := filepath.Join(t.TempDir(), "hung-chrome")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHROME_PATH", script)

	saved := chromeStartupTimeout
	chromeStartupTimeout = 500 * time.Millisecond
	t.Cleanup(func() { chromeStartupTimeout = saved })

	pool := &ChromePool{}
	t.Cleanup(pool.reset)

	// REAL-TIME: bounds a real wedged subprocess, wall-clock is the subject.
	start := time.Now()
	_, err := pool.getWithProxy("")
	if err == nil {
		t.Fatal("expected startup error from hung binary")
	}
	if !strings.Contains(err.Error(), "chrome startup") {
		t.Errorf("error = %v, want to contain 'chrome startup'", err)
	}
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Errorf("getWithProxy took %v, want < 5s", elapsed)
	}
}

// ---------------------------------------------------------------------------
// ChromePool — lifecycle
// ---------------------------------------------------------------------------

func TestChromePool_ResetAllowsNewInstance(t *testing.T) {
	pool := &ChromePool{}

	pool.mu.Lock()
	if pool.ready {
		t.Error("pool should start not ready")
	}
	pool.mu.Unlock()

	pool.reset()

	pool.mu.Lock()
	if pool.ready {
		t.Error("pool should still not be ready after reset")
	}
	pool.mu.Unlock()
}

func TestChromePool_GetWithCanceledContext(t *testing.T) {
	// The pool decouples from any request context (a734317d): it must
	// survive per-request cancellation, so no caller ctx exists here —
	// the test name records that historical decoupling.
	pool := &ChromePool{}

	// Without a real Chrome, this will fail with "no Chrome binary found",
	// but the key invariant is that the error is NOT "context canceled".
	_, err := pool.getWithProxy("")
	if err != nil {
		if strings.Contains(err.Error(), "context canceled") {
			t.Fatalf("getWithProxy should not propagate context cancellation, got: %v", err)
		}
		// Other errors (e.g. no Chrome installed) are expected and fine.
	}
	pool.reset()
}

func poolBaseURL() string {
	defaultPool.mu.Lock()
	defer defaultPool.mu.Unlock()
	return defaultPool.baseURL
}

func poolCmd() *exec.Cmd {
	defaultPool.mu.Lock()
	defer defaultPool.mu.Unlock()
	return defaultPool.cmd
}

// ---------------------------------------------------------------------------
// cdpFetch — unit tests (mocked)
// ---------------------------------------------------------------------------

func TestCDPFetch_InvalidURL_Mock(t *testing.T) {
	orig := cdpFetch
	cdpFetch = func(url string, timeout time.Duration, proxyURL string) (string, error) {
		return "", fmt.Errorf("connection refused")
	}
	defer func() { cdpFetch = orig }()

	_, err := cdpFetch("http://127.0.0.1:1", 5*time.Second, "")
	if err == nil {
		t.Fatal("should error for unreachable URL")
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("error should mention connection refused, got: %v", err)
	}
}

func TestCDPFetch_ConcurrentAccess_Mock(t *testing.T) {
	orig := cdpFetch
	var mu sync.Mutex
	seen := map[string]bool{}
	cdpFetch = func(url string, timeout time.Duration, proxyURL string) (string, error) {
		mu.Lock()
		seen[url] = true
		mu.Unlock()
		return "<html><body>" + url + "</body></html>", nil
	}
	defer func() { cdpFetch = orig }()

	const n = 3
	errs := make(chan error, n)
	for i := range n {
		go func(i int) {
			_, err := cdpFetch(fmt.Sprintf("http://example.com/%d", i), 10*time.Second, "")
			errs <- err
		}(i)
	}

	for range n {
		if err := <-errs; err != nil {
			t.Errorf("concurrent fetch failed: %v", err)
		}
	}
	if len(seen) != n {
		t.Errorf("expected %d unique URLs, got %d", n, len(seen))
	}
}

// ---------------------------------------------------------------------------
// fetchWithChrome + executeFetch JS mode — unit tests (mocked)
// ---------------------------------------------------------------------------

func TestFetchWithChrome_Error_Mock(t *testing.T) {
	orig := cdpFetch
	cdpFetch = func(url string, timeout time.Duration, proxyURL string) (string, error) {
		return "", fmt.Errorf("chrome failed")
	}
	defer func() { cdpFetch = orig }()

	_, err := fetchWithChrome(context.Background(), "http://127.0.0.1:1", nil)
	if err == nil {
		t.Fatal("should error when the CDP fetch fails")
	}
	if !strings.Contains(err.Error(), "chrome failed") {
		t.Errorf("error should mention chrome failure, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Mock-based tests — replace cdpFetch to avoid launching Chrome.
// These cover fetchWithChrome and executeFetch JS paths instantly.
// ---------------------------------------------------------------------------

func TestFetchWithChrome_MockSuccess(t *testing.T) {
	orig := cdpFetch
	cdpFetch = func(url string, timeout time.Duration, proxyURL string) (string, error) {
		return "<html><body><h1>Mock Page</h1></body></html>", nil
	}
	defer func() { cdpFetch = orig }()

	result, err := fetchWithChrome(context.Background(), "https://example.com", nil)
	if err != nil {
		t.Fatalf("fetchWithChrome() error = %v", err)
	}
	output := result.Data.(*Output)
	if output.Mode != "fetch" {
		t.Errorf("mode = %q, want %q", output.Mode, "fetch")
	}
	if !strings.Contains(output.Content, "Mock Page") {
		t.Errorf("content should contain mock text, got: %q", output.Content)
	}
}

func TestFetchWithChrome_MockError(t *testing.T) {
	orig := cdpFetch
	cdpFetch = func(url string, timeout time.Duration, proxyURL string) (string, error) {
		return "", fmt.Errorf("mock chrome failure")
	}
	defer func() { cdpFetch = orig }()

	_, err := fetchWithChrome(context.Background(), "https://example.com", nil)
	if err == nil {
		t.Fatal("expected error from mock chrome failure")
	}
	if !strings.Contains(err.Error(), "mock chrome failure") {
		t.Errorf("error = %q, want containing 'mock chrome failure'", err.Error())
	}
}

func TestExecuteFetch_JSMode_Mock(t *testing.T) {
	orig := cdpFetch
	cdpFetch = func(url string, timeout time.Duration, proxyURL string) (string, error) {
		return "<html><body><div>JS Rendered</div></body></html>", nil
	}
	defer func() { cdpFetch = orig }()

	result, err := execute(context.Background(), json.RawMessage(`{"query": "https://example.com", "js": true}`), nil, nil, nil)
	if err != nil {
		t.Fatalf("execute() error = %v", err)
	}
	output := result.Data.(*Output)
	if !strings.Contains(output.Content, "JS Rendered") {
		t.Errorf("mock JS mode should contain rendered text, got: %q", output.Content)
	}
}

func TestExecuteFetch_ScraperJSFetcher_Mock(t *testing.T) {
	jsCalled := false
	orig := cdpFetch
	cdpFetch = func(url string, timeout time.Duration, proxyURL string) (string, error) {
		jsCalled = true
		return "<html><body>JS content</body></html>", nil
	}
	defer func() { cdpFetch = orig }()

	// Register a scraper that calls the JSFetcher.
	reg := scrapers.New()
	reg.Register(func(ctx context.Context, u *neturl.URL, client *http.Client, js scrapers.JSFetcher) (*scrapers.Result, error) {
		if js != nil {
			html, err := js(ctx, "https://example.com/js")
			if err != nil {
				return nil, err
			}
			return &scrapers.Result{Content: html, Method: "js-scraper", ContentType: "text/html"}, nil
		}
		return nil, nil
	})

	result, err := execute(context.Background(), json.RawMessage(`{"query": "https://example.com/page"}`), nil, http.DefaultClient, reg)
	if err != nil {
		t.Fatalf("execute() error = %v", err)
	}
	output := result.Data.(*Output)
	if !strings.Contains(output.Content, "JS content") {
		t.Errorf("expected JS content from scraper, got: %q", output.Content)
	}
	if !jsCalled {
		t.Error("expected JSFetcher to be called")
	}
}

// ---------------------------------------------------------------------------
// Real Chrome integration tests — only run when Chrome is installed.
// These exercise realCDPFetch, waitForRender, and getWithProxy paths
// that require a live Chrome process.
// ---------------------------------------------------------------------------

func TestRealCDPFetch_AboutBlank(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Chrome integration test in short mode")
	}
	if !chromeAvailable {
		t.Skip("Chrome/Chromium not installed")
	}
	// Reset pool for a clean state.
	defaultPool.reset()
	t.Cleanup(func() { defaultPool.reset() })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<html><head><title>Chrome Test</title></head><body><div id="content">Rendered by Chrome</div></body></html>`)
	}))
	defer server.Close()

	html, err := realCDPFetch(server.URL, 30*time.Second, "")
	if err != nil {
		t.Fatalf("realCDPFetch() error = %v", err)
	}
	if !strings.Contains(html, "Rendered by Chrome") {
		t.Errorf("expected rendered content, got: %q", truncate(html, 200))
	}
	if !strings.Contains(html, "<html") {
		t.Errorf("expected <html> tag, got: %q", truncate(html, 200))
	}
}

func TestRealCDPFetch_EmptyContent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Chrome integration test in short mode")
	}
	if !chromeAvailable {
		t.Skip("Chrome/Chromium not installed")
	}
	defaultPool.reset()
	t.Cleanup(func() { defaultPool.reset() })

	// Serve a page with an empty body so OuterHTML returns empty/whitespace.
	// In practice this is hard to achieve — about:blank has <html></html>.
	// Instead test the error path: unreachable URL causes the CDP
	// navigation to fail.
	_, err := realCDPFetch("http://127.0.0.1:1/unreachable", 5*time.Second, "")
	if err == nil {
		t.Fatal("expected error for unreachable URL via Chrome")
	}
	if !strings.Contains(err.Error(), "cdp fetch") {
		t.Errorf("error should mention cdp fetch, got: %v", err)
	}
}

func TestChromePool_GetWithProxy_ReadyReuse(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Chrome integration test in short mode")
	}
	if !chromeAvailable {
		t.Skip("Chrome/Chromium not installed")
	}
	defaultPool.reset()
	t.Cleanup(func() { defaultPool.reset() })

	// First call creates Chrome and marks pool ready.
	if _, err := defaultPool.getWithProxy(""); err != nil {
		t.Fatalf("first getWithProxy() error = %v", err)
	}
	base1 := poolBaseURL()

	// Second call with same proxyURL should reuse the ready pool
	// (the `p.ready && p.proxyURL == proxyURL` branch) — same endpoint,
	// no relaunch.
	if _, err := defaultPool.getWithProxy(""); err != nil {
		t.Fatalf("second getWithProxy() error = %v", err)
	}
	base2 := poolBaseURL()

	if base1 == "" {
		t.Error("baseURL not recorded after first acquire")
	}
	if base1 != base2 {
		t.Errorf("baseURL changed across acquires: %q -> %q (fast path relaunched)", base1, base2)
	}
	if !defaultPool.ready {
		t.Error("pool should remain ready after reuse")
	}
}

func TestChromePool_GetWithProxy_ProxyChangeResets(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Chrome integration test in short mode")
	}
	if !chromeAvailable {
		t.Skip("Chrome/Chromium not installed")
	}
	defaultPool.reset()
	t.Cleanup(func() { defaultPool.reset() })

	// Bootstrap with no proxy.
	if _, err := defaultPool.getWithProxy(""); err != nil {
		t.Fatalf("first getWithProxy() error = %v", err)
	}
	cmd1 := poolCmd()
	if cmd1 == nil {
		t.Fatal("pool must record its process after startup")
	}
	for _, a := range cmd1.Args {
		if strings.HasPrefix(a, "--proxy-server=") {
			t.Errorf("no-proxy launch must not carry a proxy flag, got %q", a)
		}
	}

	// Second call with different proxy should hit the proxy-change branch:
	// kill the old process, re-create Chrome with the new proxy flag. Chrome
	// accepts --proxy-server even for unreachable proxies, so the pool
	// should end up ready with the new proxyURL stored and a new process.
	if _, err := defaultPool.getWithProxy("http://127.0.0.1:9"); err != nil {
		t.Fatalf("second getWithProxy() with new proxy error = %v", err)
	}

	cmd2 := poolCmd()
	if cmd2 == cmd1 {
		t.Error("proxy change must replace the browser process")
	}
	wantFlag := "--proxy-server=http://127.0.0.1:9"
	if !slices.Contains(cmd2.Args, wantFlag) {
		t.Errorf("relaunched argv = %v, want %q present", cmd2.Args, wantFlag)
	}
	defaultPool.mu.Lock()
	ready := defaultPool.ready
	storedProxy := defaultPool.proxyURL
	defaultPool.mu.Unlock()
	if !ready {
		t.Error("pool should be ready after proxy change re-create")
	}
	if storedProxy != "http://127.0.0.1:9" {
		t.Errorf("proxyURL = %q, want %q", storedProxy, "http://127.0.0.1:9")
	}
}

func TestRealCDPFetch_UnstablePage(t *testing.T) {
	// A page that keeps adding children exercises the waitForRender
	// maxWait deadline branch (content never stabilises).
	if testing.Short() {
		t.Skip("skipping Chrome integration test in short mode")
	}
	if !chromeAvailable {
		t.Skip("Chrome/Chromium not installed")
	}
	defaultPool.reset()
	t.Cleanup(func() { defaultPool.reset() })

	// Page adds a new child every 50ms forever.
	page := `<html><body><script>
let n = 0;
setInterval(() => {
	const d = document.createElement("div");
	d.id = "n" + (++n);
	document.body.appendChild(d);
}, 50);
</script></body></html>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, page)
	}))
	defer server.Close()

	// Short timeout so the test doesn't wait the full default maxWait (5s).
	html, err := realCDPFetch(server.URL, 10*time.Second, "")
	if err != nil {
		// Two acceptable outcomes: success with rendered content, or timeout
		// error from the outer context.WithTimeout. Either way the deadline
		// branch in waitForRender was exercised.
		if !strings.Contains(err.Error(), "cdp fetch") {
			t.Fatalf("unexpected error type: %v", err)
		}
		return
	}
	if !strings.Contains(html, "<html") {
		t.Errorf("expected <html> tag in output, got: %q", truncate(html, 200))
	}
}

// ---------------------------------------------------------------------------
// fetchViaTab against the fake browser — the full stealth → UA → navigate →
// render → OuterHTML sequence with no real Chrome.
// ---------------------------------------------------------------------------

// fakePageReply scripts the four-expression fetchViaTab flow: a realistic
// headless UA for the probe, an already-settled body for the render polls,
// and a fixed OuterHTML payload.
func fakePageReply(fb *fakeBrowser, outerHTML string) {
	fb.replyFn = func(req map[string]any) any {
		id := req["id"]
		params, _ := req["params"].(map[string]any)
		expr, _ := params["expression"].(string)
		mk := func(v any) any {
			return map[string]any{"id": id, "result": map[string]any{"result": map[string]any{"type": "string", "value": v}}}
		}
		switch {
		case expr == "navigator.userAgent":
			return mk("Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/131.0.0.0 Safari/537.36")
		case strings.HasPrefix(expr, "({rs:"):
			return mk(map[string]any{"rs": "complete", "n": 1})
		case expr == "document.documentElement.outerHTML":
			return mk(outerHTML)
		default:
			return mk("")
		}
	}
}

func methodIndexes(methods []string, name string) []int {
	var out []int
	for i, m := range methods {
		if m == name {
			out = append(out, i)
		}
	}
	return out
}

func TestCDPFetchViaFakeBrowser(t *testing.T) {
	fb := newFakeBrowser(t)
	fakePageReply(fb, "<html><body>FAKE</body></html>")

	html, err := fetchViaTab(context.Background(), fb.srv.URL, "http://target.example/page")
	if err != nil {
		t.Fatalf("fetchViaTab error: %v", err)
	}
	if !strings.Contains(html, "FAKE") {
		t.Errorf("html = %q, want the scripted FAKE body", html)
	}

	methods := fb.snapshotMethods()
	stealth := methodIndexes(methods, "Page.addScriptToEvaluateOnNewDocument")
	evals := methodIndexes(methods, "Runtime.evaluate")
	override := methodIndexes(methods, "Emulation.setUserAgentOverride")
	nav := methodIndexes(methods, "Page.navigate")

	// Ordered flow: stealth < UA probe < override < navigate < post-navigate
	// evaluates. The UA probe separates stealth from the override, and the
	// navigate is followed by render polls + OuterHTML.
	if len(stealth) != 1 || len(override) != 1 || len(nav) != 1 {
		t.Fatalf("method counts: stealth=%d override=%d navigate=%d, want 1 each; all=%v", len(stealth), len(override), len(nav), methods)
	}
	if len(evals) < 3 {
		t.Fatalf("evaluate count = %d, want >= 3 (UA probe + 2 render polls); all=%v", len(evals), methods)
	}
	if stealth[0] >= evals[0] || evals[0] >= override[0] || override[0] >= nav[0] || nav[0] >= evals[2] {
		t.Errorf("method order broken: stealth@%d evals=%v override@%d navigate@%d", stealth[0], evals, override[0], nav[0])
	}
	// Exactly one evaluate precedes the override — the UA probe, nothing else.
	if evals[1] < override[0] {
		t.Errorf("override@%d must be preceded by exactly one evaluate; evals=%v", override[0], evals)
	}

	// The probe is the navigator.userAgent read.
	fb.mu.Lock()
	probeParams, _ := fb.requests[evals[0]]["params"].(map[string]any)
	fb.mu.Unlock()
	if probeParams["expression"] != "navigator.userAgent" {
		t.Errorf("first evaluate = %v, want the navigator.userAgent probe", probeParams["expression"])
	}

	// Override params carry the disguised UA and the locale/platform pair.
	fb.mu.Lock()
	ovParams, _ := fb.requests[override[0]]["params"].(map[string]any)
	closeHits := fb.closeHits
	fb.mu.Unlock()
	ua, _ := ovParams["userAgent"].(string)
	if !strings.Contains(ua, "Windows NT 10.0") {
		t.Errorf("override UA %q lacks Windows NT 10.0", ua)
	}
	if strings.Contains(ua, "HeadlessChrome") || strings.Contains(ua, "Edg") {
		t.Errorf("override UA %q leaked headless/edge branding", ua)
	}
	if ovParams["acceptLanguage"] != "en-US,en" {
		t.Errorf("acceptLanguage = %v, want en-US,en", ovParams["acceptLanguage"])
	}
	if ovParams["platform"] != "Win32" {
		t.Errorf("platform = %v, want Win32", ovParams["platform"])
	}

	if closeHits != 1 {
		t.Errorf("close hits = %d, want exactly 1 (teardown must happen)", closeHits)
	}
	// The page websocket must be closed with the tab: a fetch that leaves
	// the socket open leaks one fd per fetch.
	deadline := time.Now().Add(500 * time.Millisecond) // REAL-TIME: loopback FIN grace
	for fb.liveConns() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond) // REAL-TIME: loopback FIN grace
	}
	if n := fb.liveConns(); n != 0 {
		t.Errorf("live conns after fetch = %d, want 0 (the tab socket must close)", n)
	}
}

func TestCDPFetchViaFakeBrowser_NavigateError(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.replyFn = func(req map[string]any) any {
		if m, _ := req["method"].(string); m == "Page.navigate" {
			return map[string]any{"id": req["id"], "result": map[string]any{"errorText": "net::ERR_CONNECTION_REFUSED"}}
		}
		// defaultReply takes fb.mu itself; no outer lock here.
		return fb.defaultReply(req)
	}

	_, err := fetchViaTab(context.Background(), fb.srv.URL, "http://refused.example/")
	if err == nil {
		t.Fatal("expected error from a navigate errorText")
	}
	if !strings.Contains(err.Error(), "net::ERR_CONNECTION_REFUSED") {
		t.Errorf("error = %v, want to carry the CDP errorText", err)
	}
}

func TestCDPFetchViaFakeBrowser_TabCreateFail(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.putStatus = 500

	// fetchViaTab never touches the pool — no spurious reset of the
	// production pool from a fake-endpoint failure. Compare before/after:
	// the shared pool's ready state depends on earlier tests.
	defaultPool.mu.Lock()
	before := defaultPool.ready
	defaultPool.mu.Unlock()

	_, err := fetchViaTab(context.Background(), fb.srv.URL, "http://target.example/")
	if err == nil {
		t.Fatal("expected error from a 500 /json/new")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("error = %v, want to mention the status", err)
	}
	defaultPool.mu.Lock()
	after := defaultPool.ready
	defaultPool.mu.Unlock()
	if after != before {
		t.Error("pool must be untouched by a fake-browser tab-create failure")
	}
}

// ---------------------------------------------------------------------------
// Mutation-escape pins: constants, error paths, and protocol edge cases the
// main flow tests cannot reach (census 2026-12-18).
// ---------------------------------------------------------------------------

func TestCDPProductionMagnitudes(t *testing.T) {
	// The plan pins these exact values; a silent drift would change fetch,
	// teardown, and startup envelopes without any functional test noticing.
	if cdpMaxFrameBytes != 32<<20 {
		t.Errorf("cdpMaxFrameBytes = %d, want 32MiB", cdpMaxFrameBytes)
	}
	if wsWriteTimeout != 10*time.Second {
		t.Errorf("wsWriteTimeout = %v, want 10s", wsWriteTimeout)
	}
	if pageCloseTimeout != 5*time.Second {
		t.Errorf("pageCloseTimeout = %v, want 5s", pageCloseTimeout)
	}
	if chromeStartupTimeout != 30*time.Second {
		t.Errorf("chromeStartupTimeout = %v, want 30s", chromeStartupTimeout)
	}
}

func TestNewTabStatusBoundaries(t *testing.T) {
	okBody := `{"id":"T1","type":"page","webSocketDebuggerUrl":"ws://127.0.0.1:9/devtools/page/T1"}`
	cases := []struct {
		status  int
		wantErr bool
	}{
		// 1xx statuses cannot be served as final responses by net/http, so
		// the sub-200 boundary is only observable at 200 itself.
		{200, false},
		{299, false},
		{300, true},
	}
	for _, tc := range cases {
		fb := newFakeBrowser(t)
		fb.putStatus = tc.status
		fb.putBody = okBody
		_, _, err := newTab(context.Background(), fb.srv.URL)
		if tc.wantErr {
			if err == nil || !strings.Contains(err.Error(), fmt.Sprint(tc.status)) {
				t.Errorf("status %d: error = %v, want a tab create status error naming it", tc.status, err)
			}
		} else if err != nil {
			t.Errorf("status %d: error = %v, want success", tc.status, err)
		}
	}
}

func TestNewTabDecodeFailures(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.putBody = "not json"
	_, _, err := newTab(context.Background(), fb.srv.URL)
	if err == nil || !strings.Contains(err.Error(), "tab create decode") {
		t.Fatalf("error = %v, want a tab create decode error", err)
	}
	if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
		t.Errorf("error %v must wrap the json decode error (%%w)", err)
	}

	fb2 := newFakeBrowser(t)
	fb2.putBody = `{"id":"T2","type":"page"}`
	_, _, err = newTab(context.Background(), fb2.srv.URL)
	if err == nil || !strings.Contains(err.Error(), "no webSocketDebuggerURL") {
		t.Errorf("error = %v, want the missing-ws-URL error", err)
	}
}

func TestNewTabDeadEndpoint(t *testing.T) {
	_, _, err := newTab(context.Background(), "http://127.0.0.1:9")
	if err == nil {
		t.Fatal("expected a transport error from a dead control endpoint")
	}
}

func TestCDPOpenTabDialFailure(t *testing.T) {
	fb := newFakeBrowser(t)
	// The control endpoint answers, but the tab's ws URL points nowhere.
	fb.putBody = `{"id":"T1","type":"page","webSocketDebuggerUrl":"ws://127.0.0.1:9/devtools/page/T1"}`
	_, _, err := openTab(context.Background(), fb.srv.URL)
	if err == nil {
		t.Fatal("expected a dial error from an unreachable page socket")
	}
	if fb.closeHits != 1 {
		t.Errorf("close hits = %d, want 1 (a failed dial must tear the tab down)", fb.closeHits)
	}
}

func TestCDPCallMalformedFrameIgnored(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.injectFrames = []string{`this is not json`}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, tabID, err := openTab(ctx, fb.srv.URL)
	if err != nil {
		t.Fatalf("openTab: %v", err)
	}
	defer c.close()
	if tabID != "T1" {
		t.Errorf("tabID = %q, want T1", tabID)
	}
	raw, err := c.call(ctx, "Runtime.evaluate", map[string]any{"expression": "m"})
	if err != nil {
		t.Fatalf("call error: %v (a malformed frame must be skipped, not fatal)", err)
	}
	if got := evalResultValue(t, raw); got != "m" {
		t.Errorf("value = %q, want m", got)
	}
}

func TestCDPCallAfterClose(t *testing.T) {
	fb := newFakeBrowser(t)
	ctx := context.Background()
	c, _, err := openTab(ctx, fb.srv.URL)
	if err != nil {
		t.Fatalf("openTab: %v", err)
	}
	c.close()
	done := make(chan error, 1)
	go func() {
		_, err := c.call(ctx, "Runtime.evaluate", map[string]any{"expression": "m"})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("call on a closed conn must error")
		}
		// The client-side write must fail before any reader verdict: a
		// "connection lost" here means the write error path was skipped.
		if strings.Contains(err.Error(), "connection lost") {
			t.Errorf("error = %v, want the write-error path", err)
		}
		if errors.Unwrap(err) == nil {
			t.Errorf("error %v must wrap the write error (%%w)", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("call on a closed conn did not return")
	}
}

func TestCDPCallAfterConnLost(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.replyFn = func(req map[string]any) any { return nil } // never replies
	ctx := context.Background()
	c, _, err := openTab(ctx, fb.srv.URL)
	if err != nil {
		t.Fatalf("openTab: %v", err)
	}
	defer c.close()
	go func() { _, _ = c.call(ctx, "Runtime.evaluate", map[string]any{"expression": "first"}) }()
	<-fb.methodSeen
	fb.closeWS()
	time.Sleep(20 * time.Millisecond) // REAL-TIME: let the read pump exit

	done := make(chan error, 1)
	go func() {
		_, err := c.call(ctx, "Runtime.evaluate", map[string]any{"expression": "second"})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "connection lost") {
			t.Errorf("error = %v, want a fast connection-lost verdict on a dead conn", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second call on a dead conn did not return; the done case is broken")
	}
}

func TestCDPCallTwoStrandedOnLoss(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.replyFn = func(req map[string]any) any { return nil } // never replies
	ctx := context.Background()
	c, _, err := openTab(ctx, fb.srv.URL)
	if err != nil {
		t.Fatalf("openTab: %v", err)
	}
	defer c.close()
	errs := make(chan error, 2)
	for i := range 2 {
		go func() {
			_, err := c.call(ctx, "Runtime.evaluate", map[string]any{"expression": fmt.Sprint(i)})
			errs <- err
		}()
	}
	<-fb.methodSeen
	<-fb.methodSeen
	fb.closeWS()
	for range 2 {
		select {
		case err := <-errs:
			if err == nil || !strings.Contains(err.Error(), "connection lost") {
				t.Errorf("error = %v, want connection lost for every stranded caller", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a stranded caller was not flushed when the connection died")
		}
	}
}

func TestEvalValueCallError(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.replyFn = func(req map[string]any) any {
		return map[string]any{"id": req["id"], "error": map[string]any{"code": -32000, "message": "browser idle"}}
	}
	ctx := context.Background()
	c, _, err := openTab(ctx, fb.srv.URL)
	if err != nil {
		t.Fatalf("openTab: %v", err)
	}
	defer c.close()
	_, err = evalValue(ctx, c, "navigator.userAgent")
	if err == nil || !strings.Contains(err.Error(), "browser idle") {
		t.Errorf("error = %v, want the CDP error surfaced through evalValue", err)
	}
}

func TestEvalValueDecodeError(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.replyFn = func(req map[string]any) any {
		return map[string]any{"id": req["id"], "result": map[string]any{"result": 12345}}
	}
	ctx := context.Background()
	c, _, err := openTab(ctx, fb.srv.URL)
	if err != nil {
		t.Fatalf("openTab: %v", err)
	}
	defer c.close()
	_, err = evalValue(ctx, c, "navigator.userAgent")
	if err == nil || !strings.Contains(err.Error(), "eval decode") {
		t.Fatalf("error = %v, want an eval decode error", err)
	}
	if _, ok := errors.AsType[*json.UnmarshalTypeError](err); !ok {
		t.Errorf("error %v must wrap the decode error (%%w)", err)
	}
}

func TestWaitForRenderEvalError(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.replyFn = func(req map[string]any) any {
		if m, _ := req["method"].(string); m == "Runtime.evaluate" {
			return map[string]any{"id": req["id"], "error": map[string]any{"code": -32000, "message": "tab crashed"}}
		}
		return fb.defaultReply(req)
	}
	ctx := context.Background()
	c, _, err := openTab(ctx, fb.srv.URL)
	if err != nil {
		t.Fatalf("openTab: %v", err)
	}
	defer c.close()
	err = waitForRender(ctx, c, 50*time.Millisecond, 400*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "tab crashed") {
		t.Errorf("error = %v, want the poll's CDP error surfaced", err)
	}
}

func TestWaitForRenderDecodeError(t *testing.T) {
	fb := newFakeBrowser(t)
	fb.forcedValue = "12345" // a JSON string cannot decode into the {rs,n} object
	ctx := context.Background()
	c, _, err := openTab(ctx, fb.srv.URL)
	if err != nil {
		t.Fatalf("openTab: %v", err)
	}
	defer c.close()
	err = waitForRender(ctx, c, 50*time.Millisecond, 400*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "render poll decode") {
		t.Fatalf("error = %v, want a render poll decode error", err)
	}
	if _, ok := errors.AsType[*json.UnmarshalTypeError](err); !ok {
		t.Errorf("error %v must wrap the decode error (%%w)", err)
	}
}

// captureSlog redirects the default logger into a buffer; restore undoes it.
func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestCDPFetchViaFakeBrowser_StealthSourceAndSilence(t *testing.T) {
	fb := newFakeBrowser(t)
	fakePageReply(fb, "<html><body>FAKE</body></html>")
	buf := captureSlog(t)

	if _, err := fetchViaTab(context.Background(), fb.srv.URL, "http://target.example/"); err != nil {
		t.Fatalf("fetchViaTab error: %v", err)
	}
	methods := fb.snapshotMethods()
	stealth := methodIndexes(methods, "Page.addScriptToEvaluateOnNewDocument")
	if len(stealth) != 1 {
		t.Fatalf("stealth calls = %d, want 1", len(stealth))
	}
	fb.mu.Lock()
	params, _ := fb.requests[stealth[0]]["params"].(map[string]any)
	fb.mu.Unlock()
	if params["source"] != buildStealthInjectionScript() {
		t.Errorf("stealth source = %v, want the full injection script", params["source"])
	}
	if strings.Contains(buf.String(), "stealth injection failed") {
		t.Errorf("a successful stealth registration must not warn: %s", buf.String())
	}
}

func TestCDPFetchViaFakeBrowser_StealthFailureWarns(t *testing.T) {
	fb := newFakeBrowser(t)
	fakePageReply(fb, "<html><body>FAKE</body></html>")
	buf := captureSlog(t)
	orig := fb.replyFn
	fb.replyFn = func(req map[string]any) any {
		if m, _ := req["method"].(string); m == "Page.addScriptToEvaluateOnNewDocument" {
			return map[string]any{"id": req["id"], "error": map[string]any{"code": -32000, "message": "stealth rejected"}}
		}
		return orig(req)
	}

	// A stealth failure warns but must not fail the fetch (old behavior).
	html, err := fetchViaTab(context.Background(), fb.srv.URL, "http://target.example/")
	if err != nil {
		t.Fatalf("fetchViaTab error: %v", err)
	}
	if !strings.Contains(html, "FAKE") {
		t.Errorf("html = %q, want the scripted body", html)
	}
	if !strings.Contains(buf.String(), "stealth injection failed") {
		t.Errorf("a failed stealth registration must warn, got: %s", buf.String())
	}
}

func TestCDPFetchViaFakeBrowser_UAProbeNonString(t *testing.T) {
	fb := newFakeBrowser(t)
	fakePageReply(fb, "<html><body>FAKE</body></html>")
	orig := fb.replyFn
	fb.replyFn = func(req map[string]any) any {
		params, _ := req["params"].(map[string]any)
		expr, _ := params["expression"].(string)
		if expr == "navigator.userAgent" {
			return map[string]any{"id": req["id"], "result": map[string]any{"result": map[string]any{"type": "number", "value": 12345}}}
		}
		return orig(req)
	}

	if _, err := fetchViaTab(context.Background(), fb.srv.URL, "http://target.example/"); err != nil {
		t.Fatalf("fetchViaTab error: %v", err)
	}
	methods := fb.snapshotMethods()
	if len(methodIndexes(methods, "Emulation.setUserAgentOverride")) != 0 {
		t.Errorf("override applied despite a non-string UA probe; methods=%v", methods)
	}

	// An empty-string UA is equally unusable: the override must be skipped.
	fb2 := newFakeBrowser(t)
	fakePageReply(fb2, "<html><body>FAKE</body></html>")
	orig2 := fb2.replyFn
	fb2.replyFn = func(req map[string]any) any {
		params, _ := req["params"].(map[string]any)
		expr, _ := params["expression"].(string)
		if expr == "navigator.userAgent" {
			return map[string]any{"id": req["id"], "result": map[string]any{"result": map[string]any{"type": "string", "value": ""}}}
		}
		return orig2(req)
	}
	if _, err := fetchViaTab(context.Background(), fb2.srv.URL, "http://target.example/"); err != nil {
		t.Fatalf("fetchViaTab error: %v", err)
	}
	if len(methodIndexes(fb2.snapshotMethods(), "Emulation.setUserAgentOverride")) != 0 {
		t.Error("override applied despite an empty UA probe")
	}
}

func TestCDPFetchViaFakeBrowser_OverrideCallError(t *testing.T) {
	fb := newFakeBrowser(t)
	fakePageReply(fb, "<html><body>FAKE</body></html>")
	orig := fb.replyFn
	fb.replyFn = func(req map[string]any) any {
		if m, _ := req["method"].(string); m == "Emulation.setUserAgentOverride" {
			return map[string]any{"id": req["id"], "error": map[string]any{"code": -32000, "message": "override rejected"}}
		}
		return orig(req)
	}
	_, err := fetchViaTab(context.Background(), fb.srv.URL, "http://target.example/")
	if err == nil || !strings.Contains(err.Error(), "override rejected") {
		t.Errorf("error = %v, want the override failure to fail the fetch", err)
	}
}

func TestCDPFetchViaFakeBrowser_NavigateCallError(t *testing.T) {
	fb := newFakeBrowser(t)
	fakePageReply(fb, "<html><body>FAKE</body></html>")
	orig := fb.replyFn
	fb.replyFn = func(req map[string]any) any {
		if m, _ := req["method"].(string); m == "Page.navigate" {
			return map[string]any{"id": req["id"], "error": map[string]any{"code": -32000, "message": "session gone"}}
		}
		return orig(req)
	}
	_, err := fetchViaTab(context.Background(), fb.srv.URL, "http://target.example/")
	if err == nil || !strings.Contains(err.Error(), "session gone") {
		t.Errorf("error = %v, want the navigate call error surfaced", err)
	}
}

func TestCDPFetchViaFakeBrowser_NavigateDecodeError(t *testing.T) {
	fb := newFakeBrowser(t)
	fakePageReply(fb, "<html><body>FAKE</body></html>")
	orig := fb.replyFn
	fb.replyFn = func(req map[string]any) any {
		if m, _ := req["method"].(string); m == "Page.navigate" {
			return map[string]any{"id": req["id"], "result": map[string]any{"errorText": 12345}}
		}
		return orig(req)
	}
	_, err := fetchViaTab(context.Background(), fb.srv.URL, "http://target.example/")
	if err == nil || !strings.Contains(err.Error(), "navigate decode") {
		t.Fatalf("error = %v, want a navigate decode error", err)
	}
	if _, ok := errors.AsType[*json.UnmarshalTypeError](err); !ok {
		t.Errorf("error %v must wrap the decode error (%%w)", err)
	}
}

func TestCDPFetchViaFakeBrowser_OuterHTMLErrors(t *testing.T) {
	// CDP-level error on the final read.
	fb := newFakeBrowser(t)
	fakePageReply(fb, "<html><body>FAKE</body></html>")
	orig := fb.replyFn
	fb.replyFn = func(req map[string]any) any {
		params, _ := req["params"].(map[string]any)
		if expr, _ := params["expression"].(string); expr == "document.documentElement.outerHTML" {
			return map[string]any{"id": req["id"], "error": map[string]any{"code": -32000, "message": "renderer gone"}}
		}
		return orig(req)
	}
	_, err := fetchViaTab(context.Background(), fb.srv.URL, "http://target.example/")
	if err == nil || !strings.Contains(err.Error(), "renderer gone") {
		t.Errorf("error = %v, want the outerHTML read error surfaced", err)
	}

	// Non-string outerHTML payload.
	fb2 := newFakeBrowser(t)
	fakePageReply(fb2, "<html><body>FAKE</body></html>")
	orig2 := fb2.replyFn
	fb2.replyFn = func(req map[string]any) any {
		params, _ := req["params"].(map[string]any)
		if expr, _ := params["expression"].(string); expr == "document.documentElement.outerHTML" {
			return map[string]any{"id": req["id"], "result": map[string]any{"result": map[string]any{"type": "number", "value": 7}}}
		}
		return orig2(req)
	}
	_, err = fetchViaTab(context.Background(), fb2.srv.URL, "http://target.example/")
	if err == nil || !strings.Contains(err.Error(), "outerHTML decode") {
		t.Fatalf("error = %v, want an outerHTML decode error", err)
	}
	if _, ok := errors.AsType[*json.UnmarshalTypeError](err); !ok {
		t.Errorf("error %v must wrap the decode error (%%w)", err)
	}
}

func TestFetchViaTabClosesClientSocket(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("fd accounting via /proc/self/fd is linux-only")
	}
	fb := newFakeBrowser(t)
	fakePageReply(fb, "<html><body>FAKE</body></html>")
	countSockets := func() int {
		t.Helper()
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatalf("read /proc/self/fd: %v", err)
		}
		n := 0
		for _, e := range entries {
			if link, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && strings.HasPrefix(link, "socket:") {
				n++
			}
		}
		return n
	}

	// Six sequential fetches over one fake: keep-alive control sockets
	// stabilize after the first, so any growth beyond noise is a leaked
	// page websocket (CLOSE_WAIT persists until the client closes it).
	base := 0
	for i := range 6 {
		if _, err := fetchViaTab(context.Background(), fb.srv.URL, "http://target.example/"); err != nil {
			t.Fatalf("fetch %d: %v", i, err)
		}
		if i == 0 {
			base = countSockets()
		}
	}
	if got := countSockets(); got > base+1 {
		t.Errorf("socket fds grew from %d to %d across fetches; the client socket must close with the tab", base, got)
	}
}
