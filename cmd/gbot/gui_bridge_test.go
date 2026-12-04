package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestBridgeTargetURL(t *testing.T) {
	if got, want := bridgeTargetURL("1234"), "http://127.0.0.1:1234"; got != want {
		t.Fatalf("bridgeTargetURL = %q, want %q", got, want)
	}
}

func TestInjectRuntimeBootstrap(t *testing.T) {
	script := `<script type="module">import * as wails from "/wails/runtime.js";window.wails=wails;</script>`
	html := []byte("<!doctype html><html><head><meta charset=\"utf-8\"><title>t</title></head><body></body></html>")
	want := "<!doctype html><html><head>" + script + "<meta charset=\"utf-8\"><title>t</title></head><body></body></html>"
	if got := string(injectRuntimeBootstrap(html)); got != want {
		t.Fatalf("injected = %q, want %q", got, want)
	}
}

// The single-file bundle embeds "</head>"-shaped markup in JS strings; the
// injection must not touch it and must survive an anchor-less document.
func TestInjectRuntimeBootstrapSkipsHeadCloseInJS(t *testing.T) {
	script := `<script type="module">import * as wails from "/wails/runtime.js";window.wails=wails;</script>`
	html := []byte("<html><head><script>var s='<html><head>x</head>';</script></head><body>hi</body></html>")
	got := string(injectRuntimeBootstrap(html))
	want := "<html><head>" + script + "<script>var s='<html><head>x</head>';</script></head><body>hi</body></html>"
	if got != want {
		t.Fatalf("injected = %q, want %q", got, want)
	}

	noHead := []byte("<html><body>no head element</body></html>")
	if got := injectRuntimeBootstrap(noHead); !bytes.Equal(got, noHead) {
		t.Fatalf("anchor-less document changed: got %q, want %q", got, noHead)
	}
}

// Anchor boundaries: <head> at offset zero (tag=0, gt=0) must still inject,
// and a <head> with no closing > must come back byte-identical — not empty,
// not shifted, not injected-before-the-tag.
func TestInjectRuntimeBootstrapAnchorBoundaries(t *testing.T) {
	script := `<script type="module">import * as wails from "/wails/runtime.js";window.wails=wails;</script>`
	headAtZero := []byte("<head><title>t</title></head>")
	want := "<head>" + script + "<title>t</title></head>"
	if got := string(injectRuntimeBootstrap(headAtZero)); got != want {
		t.Fatalf("injected = %q, want %q", got, want)
	}

	unclosed := []byte("<html><head")
	if got := injectRuntimeBootstrap(unclosed); !bytes.Equal(got, unclosed) {
		t.Fatalf("unclosed <head> changed: got %q, want %q", got, unclosed)
	}
}

// The Content-Type gate and the length bookkeeping: only text/html bodies
// are rewritten; HTML responses come back with the body, the struct
// ContentLength and the Content-Length header all in agreement; read and
// close failures surface as errors instead of a truncated page.
func TestInjectRuntimeBootstrapResponse(t *testing.T) {
	script := `<script type="module">import * as wails from "/wails/runtime.js";window.wails=wails;</script>`
	original := []byte("<html><head><title>t</title></head><body>b</body></html>")

	htmlResp := &http.Response{
		Header:        http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
		Body:          io.NopCloser(bytes.NewReader(original)),
		ContentLength: int64(len(original)),
	}
	if err := injectRuntimeBootstrapResponse(htmlResp); err != nil {
		t.Fatalf("inject: %v", err)
	}
	body, err := io.ReadAll(htmlResp.Body)
	if err != nil {
		t.Fatalf("read injected body: %v", err)
	}
	want := "<html><head>" + script + "<title>t</title></head><body>b</body></html>"
	if got := string(body); got != want {
		t.Fatalf("injected = %q, want %q", got, want)
	}
	if htmlResp.ContentLength != int64(len(body)) {
		t.Fatalf("ContentLength = %d, want %d", htmlResp.ContentLength, len(body))
	}
	if got, want := htmlResp.Header.Get("Content-Length"), strconv.Itoa(len(body)); got != want {
		t.Fatalf("Content-Length header = %q, want %q", got, want)
	}

	// A JS asset embedding '<head>' must pass through byte-identical: the
	// gate is the Content-Type, not the body shape.
	js := []byte("var h = '<head> marker';")
	jsResp := &http.Response{
		Header: http.Header{"Content-Type": []string{"text/javascript; charset=utf-8"}},
		Body:   io.NopCloser(bytes.NewReader(js)),
	}
	if err := injectRuntimeBootstrapResponse(jsResp); err != nil {
		t.Fatalf("js passthrough: %v", err)
	}
	jsBody, err := io.ReadAll(jsResp.Body)
	if err != nil {
		t.Fatalf("read js body: %v", err)
	}
	if !bytes.Equal(jsBody, js) {
		t.Fatalf("non-HTML body rewritten: got %q, want %q", jsBody, js)
	}

	readErrResp := &http.Response{
		Header: http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
		Body:   io.NopCloser(&errReader{}),
	}
	if err := injectRuntimeBootstrapResponse(readErrResp); err != errBoom {
		t.Fatalf("read error = %v, want %v", err, errBoom)
	}

	closeErrResp := &http.Response{
		Header: http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
		Body:   &errCloseBody{Reader: bytes.NewReader(original)},
	}
	if err := injectRuntimeBootstrapResponse(closeErrResp); err != errCloseBoom {
		t.Fatalf("close error = %v, want %v", err, errCloseBoom)
	}
}

var (
	errBoom      = errors.New("read boom")
	errCloseBoom = errors.New("close boom")
)

type errReader struct{}

func (*errReader) Read([]byte) (int, error) { return 0, errBoom }

type errCloseBody struct{ *bytes.Reader }

func (b *errCloseBody) Close() error { return errCloseBoom }

// Full chain: client → bridgeHandler → loopback daemon. The daemon serves
// index.html gzip-compressed, so the handler must hand back a plain,
// bootstrap-carrying page; non-HTML assets must pass through untouched.
func TestBridgeHandlerProxiesAndInjects(t *testing.T) {
	page := "<html><head><meta charset=\"utf-8\"></head><body>ok</body></html>"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			var buf bytes.Buffer
			zw := gzip.NewWriter(&buf)
			if _, err := zw.Write([]byte(page)); err != nil {
				t.Errorf("gzip write: %v", err)
				return
			}
			if err := zw.Close(); err != nil {
				t.Errorf("gzip close: %v", err)
				return
			}
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(buf.Bytes())
		case "/assets/app.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write([]byte("console.log('plain');"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()

	port := strconv.Itoa(backend.Listener.Addr().(*net.TCPAddr).Port)
	wui := httptest.NewServer(bridgeHandler(port))
	defer wui.Close()

	resp, err := http.Get(wui.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("Content-Encoding = %q, want stripped by transparent decode", resp.Header.Get("Content-Encoding"))
	}
	script := `<script type="module">import * as wails from "/wails/runtime.js";window.wails=wails;</script>`
	want := "<html><head>" + script + "<meta charset=\"utf-8\"></head><body>ok</body></html>"
	if got := string(body); got != want {
		t.Fatalf("proxied page = %q, want %q", got, want)
	}

	resp2, err := http.Get(wui.URL + "/assets/app.js")
	if err != nil {
		t.Fatalf("GET /assets/app.js: %v", err)
	}
	defer resp2.Body.Close()
	js, err := io.ReadAll(resp2.Body)
	if err != nil {
		t.Fatalf("read js: %v", err)
	}
	if got, want := string(js), "console.log('plain');"; got != want {
		t.Fatalf("non-HTML body = %q, want %q", got, want)
	}
}

// A wsPort that cannot parse must be loud and closed off: every request
// answered with 500 + marker, and the misconfig logged for the operator —
// not a silently dead proxy.
type recordingHandler struct {
	records []slog.Record
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordingHandler) Handle(_ context.Context, r slog.Record) error {
	h.records = append(h.records, r.Clone())
	return nil
}
func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler      { return h }

func TestBridgeHandlerBadPortFallsBack(t *testing.T) {
	rec := &recordingHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(rec))
	t.Cleanup(func() { slog.SetDefault(prev) })

	wui := httptest.NewServer(bridgeHandler("%"))
	defer wui.Close()

	resp, err := http.Get(wui.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if got, want := string(body), "bad proxy target\n"; got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}

	if len(rec.records) != 1 {
		t.Fatalf("log records = %d, want exactly 1", len(rec.records))
	}
	r := rec.records[0]
	if got, want := r.Message, "wails: bad wsPort for asset proxy"; got != want {
		t.Fatalf("log message = %q, want %q", got, want)
	}
	attrs := map[string]string{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	if got, want := attrs["wsPort"], "%"; got != want {
		t.Fatalf("log wsPort = %q, want %q", got, want)
	}
	if !strings.Contains(attrs["error"], `invalid port ":%" after host`) {
		t.Fatalf("log error = %q, want bad-port cause", attrs["error"])
	}
}
