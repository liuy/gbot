package wui

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The icon mirror behind GET /plugins/icon?src=…: a cold miss pulls the
// upstream once and lands the bytes on disk, later opens read the disk, a
// stale entry is answered with the old bytes while one background refresh
// per URL runs, the three upstream contracts (http(s) src, image/* type,
// 256KB cap) are enforced before anything is cached, and ETag/304 save the
// body on a revalidation — the tag keyed to the bytes, so a refreshed icon
// is never 304'd away behind an old copy. Every answer is sandboxed: the
// origin has no authentication, and an SVG opened top-level is a document.
// Every upstream is an httptest server; nothing sleeps, the refresh
// goroutine is parked on a gate and joined on its done channel.

// iconSVG stands in for a catalog icon: the mirror never decodes pixels, so
// the upstream's declared type is all that matters.
var iconSVG = []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"/>`)

const iconCacheControl = "public, max-age=86400, stale-while-revalidate=604800"

// The icon route speaks for an unauthenticated origin, so every answer
// carries the headers that make a top-level open of the URL inert. Spelled
// out like the other contract values, so a drifted one fails.
const specIconCSP = "default-src 'none'; style-src 'unsafe-inline'; sandbox"

// The route contract's numbers, spelled out here rather than read from the
// production constants so a drifted value fails instead of following along.
const (
	specIconCap = 256 << 10
	// Either side of the seven-day max age, with hours of slack for the
	// time between seeding and the request.
	iconFreshAge = 165 * time.Hour
	iconStaleAge = 172 * time.Hour
)

// iconUpstream is the httptest stand-in for the icon CDN; hits counts the
// requests that reached the handler.
type iconUpstream struct {
	srv  *httptest.Server
	hits atomic.Int64
}

// iconGate holds every upstream request until the test lets it go, one hold
// at a time: a refresh goroutine parks inside its fetch while the test
// inspects the stale answer, and the test decides when the new bytes land.
// done is the cleanup escape: a test failing between park and letGo must not
// leave a handler parked under httptest.Server.Close, which waits for it.
type iconGate struct {
	mu      sync.Mutex
	release chan struct{}
	done    chan struct{}
	hit     chan struct{}
}

func newIconGate() *iconGate {
	return &iconGate{release: make(chan struct{}), done: make(chan struct{}), hit: make(chan struct{})}
}

func (g *iconGate) handler(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		release := g.release
		g.mu.Unlock()
		// Unbuffered: the test's receive is what marks the goroutine at the
		// gate, release already in hand, so letGo can never run ahead of it.
		select {
		case g.hit <- struct{}{}:
		case <-g.done:
		}
		select {
		case <-release:
		case <-g.done:
		}
		next(w, r)
	}
}

// letGo closes the current hold and arms the next one.
func (g *iconGate) letGo() {
	g.mu.Lock()
	defer g.mu.Unlock()
	close(g.release)
	g.release = make(chan struct{})
}

// open lets every parked and future request through.
func (g *iconGate) open() { close(g.done) }

// setupGatedMirror is setupIconMirror behind a gate, with the gate's open
// registered after the servers so it runs before their Close.
func setupGatedMirror(t *testing.T, next http.HandlerFunc) (*httptest.Server, *iconUpstream, *iconGate) {
	t.Helper()
	gate := newIconGate()
	mirror, up := setupIconMirror(t, gate.handler(next))
	t.Cleanup(gate.open)
	return mirror, up, gate
}

// setupIconMirror mounts the plugin routes over an isolated HOME in front
// of an upstream running handler.
func setupIconMirror(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *iconUpstream) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	up := &iconUpstream{}
	up.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.hits.Add(1)
		handler(w, r)
	}))
	t.Cleanup(up.srv.Close)
	mux := http.NewServeMux()
	RegisterPluginRoutes(mux, nil, nil)
	mirror := httptest.NewServer(mux)
	t.Cleanup(mirror.Close)
	return mirror, up
}

// upstreamIcon is an upstream answering body with contentType.
func upstreamIcon(body []byte, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(body)
	}
}

// getIcon fetches src through the mirror with the extra headers and returns
// the response and its whole body.
func getIcon(t *testing.T, mirror *httptest.Server, src string, header map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, mirror.URL+"/plugins/icon?src="+url.QueryEscape(src), nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

// iconCacheFile names the cache files for src the way the route must: the
// hash is sha256 of the raw URL, the content type sits beside it as .ct.
func iconCacheFile(t *testing.T, src string) (hash, dataPath, ctPath string) {
	t.Helper()
	sum := sha256.Sum256([]byte(src))
	hash = hex.EncodeToString(sum[:])
	return hash, filepath.Join(iconCacheDirPath(t), hash), filepath.Join(iconCacheDirPath(t), hash+".ct")
}

func iconCacheDirPath(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(home, ".gbot", "cache", "icons")
}

// iconETagOf is the validator the route must send for data: sha256 of the
// bytes served, quoted, with no tie to the URL they came from.
func iconETagOf(data string) string {
	sum := sha256.Sum256([]byte(data))
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// seedIconAged writes a cache entry dated age in the past with the given
// bytes and returns that date.
func seedIconAged(t *testing.T, dataPath, ctPath, data, ct string, age time.Duration) time.Time {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dataPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dataPath, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ctPath, []byte(ct), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-age) // REAL-TIME
	if err := os.Chtimes(dataPath, old, old); err != nil {
		t.Fatal(err)
	}
	return old
}

// inflightIconRefresh returns the refresh registered for hash. The request
// that started it has answered, so the registration happened, and the gate
// keeps it from finishing before the test looks.
func inflightIconRefresh(t *testing.T, hash string) *iconRefresh {
	t.Helper()
	v, ok := iconRefreshes.Load(hash)
	if !ok {
		t.Fatalf("no refresh in flight for %s", hash)
	}
	return v.(*iconRefresh)
}

func awaitDone(t *testing.T, call *iconRefresh) {
	t.Helper()
	select {
	case <-call.done:
	case <-time.After(5 * time.Second):
		t.Fatal("icon refresh did not finish")
	}
}

func awaitHit(t *testing.T, gate *iconGate) {
	t.Helper()
	select {
	case <-gate.hit:
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream was never asked")
	}
}

// wantPlain asserts an http.Error answer: the status and the exact text.
func wantPlain(t *testing.T, resp *http.Response, body []byte, status int, msg string) {
	t.Helper()
	if resp.StatusCode != status {
		t.Fatalf("status = %d, want %d (body %q)", resp.StatusCode, status, body)
	}
	if want := msg + "\n"; string(body) != want {
		t.Fatalf("body = %q, want %q", body, want)
	}
}

// wantHits asserts the exact number of requests that reached the upstream.
func wantHits(t *testing.T, up *iconUpstream, want int64) {
	t.Helper()
	if got := up.hits.Load(); got != want {
		t.Fatalf("upstream hits = %d, want %d", got, want)
	}
}

// wantAbsent fails when path exists.
func wantAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s: stat err = %v, want absent", path, err)
	}
}

// wantCached asserts the two cache files byte-exactly, world-readable as
// the daemon writes them whatever the umask.
func wantCached(t *testing.T, dataPath, ctPath, data, ct string) {
	t.Helper()
	for path, want := range map[string]string{dataPath: data, ctPath: ct} {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatalf("cache file %s: %v", path, err)
		}
		if st.Mode().Perm() != 0o644 {
			t.Fatalf("cache file %s mode = %o, want 644", path, st.Mode().Perm())
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("cache file %s: %v", path, err)
		}
		if string(got) != want {
			t.Fatalf("cache file %s = %q, want %q", path, got, want)
		}
	}
}

// wantIcon asserts a 200 icon answer: bytes, media type, cache headers, the
// hardening headers, and an ETag derived from the bytes themselves.
func wantIcon(t *testing.T, resp *http.Response, body []byte, data, contentType string) {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", resp.StatusCode, body)
	}
	if string(body) != data {
		t.Fatalf("body = %q, want %q", body, data)
	}
	if got := resp.Header.Get("Content-Type"); got != contentType {
		t.Fatalf("Content-Type = %q, want %q", got, contentType)
	}
	if got := resp.Header.Get("Cache-Control"); got != iconCacheControl {
		t.Fatalf("Cache-Control = %q, want %q", got, iconCacheControl)
	}
	if got, want := resp.Header.Get("ETag"), iconETagOf(data); got != want {
		t.Fatalf("ETag = %q, want %q", got, want)
	}
	wantIconHardening(t, resp)
}

// wantIconHardening asserts the two headers on any icon answer a browser may
// act on, 304 included: a top-level open of the URL must stay inert whether
// or not the document is refetched.
func wantIconHardening(t *testing.T, resp *http.Response) {
	t.Helper()
	if got := resp.Header.Get("Content-Security-Policy"); got != specIconCSP {
		t.Fatalf("Content-Security-Policy = %q, want %q", got, specIconCSP)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want %q", got, "nosniff")
	}
}

func TestIconMirrorMissFetchesAndCaches(t *testing.T) {
	mirror, up := setupIconMirror(t, upstreamIcon(iconSVG, "image/svg+xml; charset=utf-8"))
	src := up.srv.URL + "/github.svg"
	hash, dataPath, ctPath := iconCacheFile(t, src)

	resp, body := getIcon(t, mirror, src, nil)
	// Parameters dropped: the file and the header carry the bare media type.
	wantIcon(t, resp, body, string(iconSVG), "image/svg+xml")
	wantCached(t, dataPath, ctPath, string(iconSVG), "image/svg+xml")
	wantHits(t, up, 1)

	// The second open reads the disk: same answer, no upstream.
	resp, body = getIcon(t, mirror, src, nil)
	wantIcon(t, resp, body, string(iconSVG), "image/svg+xml")
	wantHits(t, up, 1)
	if _, busy := iconRefreshes.Load(hash); busy {
		t.Fatal("a fresh icon started a refresh")
	}
}

func TestIconMirrorStaleServesOldThenRefreshesInBackground(t *testing.T) {
	mirror, up, gate := setupGatedMirror(t, upstreamIcon([]byte("new"), "image/svg+xml"))
	src := up.srv.URL + "/github.svg"
	hash, dataPath, ctPath := iconCacheFile(t, src)
	old := seedIconAged(t, dataPath, ctPath, "old", "image/png", iconStaleAge)

	// Stale: the old bytes and their type go out at once.
	resp, body := getIcon(t, mirror, src, nil)
	wantIcon(t, resp, body, "old", "image/png")
	call := inflightIconRefresh(t, hash)
	awaitHit(t, gate)
	// Held at the gate, the refresh has not touched the file yet.
	wantCached(t, dataPath, ctPath, "old", "image/png")

	gate.letGo()
	awaitDone(t, call)
	// Landed: new bytes, new type, and the file is young again.
	wantCached(t, dataPath, ctPath, "new", "image/svg+xml")
	st, err := os.Stat(dataPath)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().After(old) {
		t.Fatalf("cache mtime = %v, want a rewrite after %v", st.ModTime(), old)
	}
	wantHits(t, up, 1)

	// A fresh file answers from disk and starts nothing.
	resp, body = getIcon(t, mirror, src, nil)
	wantIcon(t, resp, body, "new", "image/svg+xml")
	if _, busy := iconRefreshes.Load(hash); busy {
		t.Fatal("a fresh icon started a refresh")
	}
	wantHits(t, up, 1)
}

func TestIconMirrorStaleRefreshIsSingleFlight(t *testing.T) {
	mirror, up, gate := setupGatedMirror(t, upstreamIcon([]byte("new"), "image/svg+xml"))
	src := up.srv.URL + "/github.svg"
	hash, dataPath, ctPath := iconCacheFile(t, src)
	seedIconAged(t, dataPath, ctPath, "old", "image/png", iconStaleAge)

	// Two stale opens while one refresh is parked: both answer the old
	// bytes, and the pair shares one refresh.
	for range 2 {
		resp, body := getIcon(t, mirror, src, nil)
		wantIcon(t, resp, body, "old", "image/png")
	}
	call := inflightIconRefresh(t, hash)
	awaitHit(t, gate)
	gate.letGo()
	awaitDone(t, call)
	wantCached(t, dataPath, ctPath, "new", "image/svg+xml")
	wantHits(t, up, 1)

	// The finished flight is deregistered: aged again, the next open starts
	// a new refresh instead of finding the old one busy.
	seedIconAged(t, dataPath, ctPath, "new", "image/svg+xml", iconStaleAge)
	resp, body := getIcon(t, mirror, src, nil)
	wantIcon(t, resp, body, "new", "image/svg+xml")
	call = inflightIconRefresh(t, hash)
	awaitHit(t, gate)
	gate.letGo()
	awaitDone(t, call)
	wantHits(t, up, 2)
	wantCached(t, dataPath, ctPath, "new", "image/svg+xml")
}

func TestIconMirrorStaleRefreshFailureKeepsOldFileAndWarns(t *testing.T) {
	load, restore := swapWarnHandler(t)
	defer restore()
	mirror, up, gate := setupGatedMirror(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	})
	src := up.srv.URL + "/github.svg"
	hash, dataPath, ctPath := iconCacheFile(t, src)
	old := seedIconAged(t, dataPath, ctPath, "old", "image/png", iconStaleAge)

	resp, body := getIcon(t, mirror, src, nil)
	wantIcon(t, resp, body, "old", "image/png")
	call := inflightIconRefresh(t, hash)
	awaitHit(t, gate)
	gate.letGo()
	awaitDone(t, call)

	// The old entry is untouched, age included: a CDN hiccup must not blank
	// an icon that rendered a minute ago, nor reset its clock.
	wantCached(t, dataPath, ctPath, "old", "image/png")
	st, err := os.Stat(dataPath)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(old) {
		t.Fatalf("cache mtime = %v, want the seeded %v", st.ModTime(), old)
	}
	if got := load(); got != 1 {
		t.Fatalf("warn count = %d, want 1 for the failed refresh", got)
	}
}

func TestIconMirrorRejectsNonHTTPSrc(t *testing.T) {
	mirror, up := setupIconMirror(t, upstreamIcon(iconSVG, "image/svg+xml"))
	for _, src := range []string{
		"ftp://cdn.example/github.svg",
		"file:///etc/passwd",
		"data:image/png;base64,AAAA",
		"://no-scheme",
		"http:///no-host.svg",
		"",
	} {
		_, dataPath, ctPath := iconCacheFile(t, src)
		resp, body := getIcon(t, mirror, src, nil)
		wantPlain(t, resp, body, http.StatusBadRequest, "src must be an http(s) URL")
		wantAbsent(t, dataPath)
		wantAbsent(t, ctPath)
	}
	wantHits(t, up, 0)
}

func TestIconMirrorRejectsNonImageUpstream(t *testing.T) {
	cases := []struct {
		name string
		ct   string
	}{
		{"html", "text/html"},
		{"binary", "application/octet-stream"},
		{"none", ""},
		// ParseMediaType still names the type next to its error: only the
		// error check keeps a broken image/* declaration out of the cache.
		{"broken parameter", "image/png; charset"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mirror, up := setupIconMirror(t, upstreamIcon([]byte("<html>not an icon</html>"), tc.ct))
			src := up.srv.URL + "/github.svg"
			_, dataPath, ctPath := iconCacheFile(t, src)
			resp, body := getIcon(t, mirror, src, nil)
			wantPlain(t, resp, body, http.StatusBadGateway, "icon upstream failed")
			// Neither half of the pair lands.
			wantAbsent(t, dataPath)
			wantAbsent(t, ctPath)
			wantHits(t, up, 1)
		})
	}
}

func TestIconMirrorRejectsOversizedUpstream(t *testing.T) {
	exact := bytes.Repeat([]byte{'x'}, specIconCap)
	tooBig := append(bytes.Repeat([]byte{'x'}, specIconCap), 'y')
	bodies := map[string][]byte{"/exact.png": exact, "/big.png": tooBig}
	mirror, up := setupIconMirror(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(bodies[r.URL.Path])
	})

	// One byte over the cap is refused and never cached.
	src := up.srv.URL + "/big.png"
	_, dataPath, ctPath := iconCacheFile(t, src)
	resp, body := getIcon(t, mirror, src, nil)
	wantPlain(t, resp, body, http.StatusBadGateway, "icon upstream failed")
	wantAbsent(t, dataPath)
	wantAbsent(t, ctPath)

	// Exactly the cap is an icon: whole, not truncated, and cached.
	src = up.srv.URL + "/exact.png"
	_, dataPath, ctPath = iconCacheFile(t, src)
	resp, body = getIcon(t, mirror, src, nil)
	wantIcon(t, resp, body, string(exact), "image/png")
	wantCached(t, dataPath, ctPath, string(exact), "image/png")
}

func TestIconMirrorETagAndNotModified(t *testing.T) {
	mirror, up := setupIconMirror(t, upstreamIcon(iconSVG, "image/svg+xml"))
	src := up.srv.URL + "/github.svg"
	etag := iconETagOf(string(iconSVG))

	resp, body := getIcon(t, mirror, src, nil)
	wantIcon(t, resp, body, string(iconSVG), "image/svg+xml")

	// The validators a client may send back: the tag alone, inside a list,
	// weak-prefixed (If-None-Match compares weakly, RFC 9110 §13.1.2), or
	// the wildcard. Each saves the body and keeps the validators and the
	// hardening headers.
	for _, header := range []string{etag, `"other", ` + etag, `W/` + etag, `*`} {
		resp, body = getIcon(t, mirror, src, map[string]string{"If-None-Match": header})
		if resp.StatusCode != http.StatusNotModified {
			t.Fatalf("If-None-Match %q: status = %d, want 304 (body %q)", header, resp.StatusCode, body)
		}
		if len(body) != 0 {
			t.Fatalf("If-None-Match %q: 304 body = %q, want empty", header, body)
		}
		if got := resp.Header.Get("ETag"); got != etag {
			t.Fatalf("If-None-Match %q: ETag = %q, want %q", header, got, etag)
		}
		if got := resp.Header.Get("Cache-Control"); got != iconCacheControl {
			t.Fatalf("If-None-Match %q: Cache-Control = %q, want %q", header, got, iconCacheControl)
		}
		wantIconHardening(t, resp)
	}

	// A tag that does not cover the icon is a full answer.
	resp, body = getIcon(t, mirror, src, map[string]string{"If-None-Match": `"nope"`})
	wantIcon(t, resp, body, string(iconSVG), "image/svg+xml")
	// Validators come from the bytes on disk: none of this reached the upstream.
	wantHits(t, up, 1)
}

func TestIconMirrorETagFollowsTheBytesAcrossARefresh(t *testing.T) {
	mirror, up, gate := setupGatedMirror(t, upstreamIcon([]byte("new"), "image/svg+xml"))
	src := up.srv.URL + "/github.svg"
	hash, dataPath, ctPath := iconCacheFile(t, src)
	seedIconAged(t, dataPath, ctPath, "old", "image/png", iconStaleAge)

	// Stale: the old bytes go out under the old bytes' tag.
	resp, body := getIcon(t, mirror, src, nil)
	wantIcon(t, resp, body, "old", "image/png")
	oldETag := resp.Header.Get("ETag")
	call := inflightIconRefresh(t, hash)
	awaitHit(t, gate)
	gate.letGo()
	awaitDone(t, call)

	// Landed new bytes: a client that kept the old tag is answered in full,
	// under a tag of its own, not told its outdated copy is still current.
	resp, body = getIcon(t, mirror, src, map[string]string{"If-None-Match": oldETag})
	wantIcon(t, resp, body, "new", "image/svg+xml")
	newETag := resp.Header.Get("ETag")
	if newETag == oldETag {
		t.Fatalf("ETag after the refresh = %q, want a new tag for the new bytes", newETag)
	}

	// The new tag is the one honoured from here on.
	resp, body = getIcon(t, mirror, src, map[string]string{"If-None-Match": newETag})
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("If-None-Match %q: status = %d, want 304 (body %q)", newETag, resp.StatusCode, body)
	}
	wantHits(t, up, 1)
}

func TestIconMirrorUpstreamFailureWithoutCacheIs502(t *testing.T) {
	// Every failing upstream: 502 with the same text, nothing cached, and
	// one warn naming the cause, since the client never sees it.
	cases := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"status", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusBadGateway)
		}},
		{"short body", func(w http.ResponseWriter, r *http.Request) {
			// Declares 100 bytes, sends 10: the read itself fails.
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("ten bytes"))
		}},
		{"non-200 with an image type", func(w http.ResponseWriter, r *http.Request) {
			// A 404 body that happens to be a valid image is still not the
			// icon: the status is checked before a byte is trusted.
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write(iconSVG)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			load, restore := swapWarnHandler(t)
			defer restore()
			mirror, up := setupIconMirror(t, tc.handler)
			src := up.srv.URL + "/github.svg"
			_, dataPath, ctPath := iconCacheFile(t, src)
			resp, body := getIcon(t, mirror, src, nil)
			wantPlain(t, resp, body, http.StatusBadGateway, "icon upstream failed")
			wantAbsent(t, dataPath)
			wantAbsent(t, ctPath)
			wantHits(t, up, 1)
			if got := load(); got != 1 {
				t.Fatalf("warn count = %d, want 1 for the failed fetch", got)
			}
		})
	}

	t.Run("unreachable", func(t *testing.T) {
		load, restore := swapWarnHandler(t)
		defer restore()
		mirror, up := setupIconMirror(t, upstreamIcon(iconSVG, "image/svg+xml"))
		src := up.srv.URL + "/github.svg"
		_, dataPath, ctPath := iconCacheFile(t, src)
		up.srv.Close()
		resp, body := getIcon(t, mirror, src, nil)
		wantPlain(t, resp, body, http.StatusBadGateway, "icon upstream failed")
		wantAbsent(t, dataPath)
		wantAbsent(t, ctPath)
		wantHits(t, up, 0)
		if got := load(); got != 1 {
			t.Fatalf("warn count = %d, want 1 for the refused connection", got)
		}
	})

	// https is as good a scheme as http: it clears the src check and fails
	// at the upstream like any other, with 502 rather than 400.
	t.Run("https src", func(t *testing.T) {
		mirror, up := setupIconMirror(t, upstreamIcon(iconSVG, "image/svg+xml"))
		src := "https://127.0.0.1:1/github.svg"
		_, dataPath, ctPath := iconCacheFile(t, src)
		resp, body := getIcon(t, mirror, src, nil)
		wantPlain(t, resp, body, http.StatusBadGateway, "icon upstream failed")
		wantAbsent(t, dataPath)
		wantAbsent(t, ctPath)
		wantHits(t, up, 0)
	})
}

func TestIconMirrorCacheWithoutContentTypeIsAMiss(t *testing.T) {
	mirror, up := setupIconMirror(t, upstreamIcon([]byte("fresh"), "image/png"))
	src := up.srv.URL + "/github.svg"
	_, dataPath, ctPath := iconCacheFile(t, src)
	seedIconAged(t, dataPath, ctPath, "old", "image/png", iconStaleAge)
	if err := os.Remove(ctPath); err != nil {
		t.Fatal(err)
	}

	// An orphaned data file is not a usable entry: the upstream is asked
	// and the pair is rewritten whole.
	resp, body := getIcon(t, mirror, src, nil)
	wantIcon(t, resp, body, "fresh", "image/png")
	wantCached(t, dataPath, ctPath, "fresh", "image/png")
	wantHits(t, up, 1)
}

func TestIconMirrorUnwritableCacheStillServesAndWarns(t *testing.T) {
	load, restore := swapWarnHandler(t)
	defer restore()
	mirror, up := setupIconMirror(t, upstreamIcon(iconSVG, "image/svg+xml"))
	// A file squatting on the cache dir path makes the mkdir fail.
	squatter := iconCacheDirPath(t)
	if err := os.MkdirAll(filepath.Dir(squatter), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(squatter, []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The icon still goes out; only the caching is lost, and that is said.
	src := up.srv.URL + "/github.svg"
	resp, body := getIcon(t, mirror, src, nil)
	wantIcon(t, resp, body, string(iconSVG), "image/svg+xml")
	if got := load(); got != 1 {
		t.Fatalf("warn count = %d, want 1 for the failed cache write", got)
	}
}

func TestIconMirrorRenameFailureLeavesNoTempFile(t *testing.T) {
	load, restore := swapWarnHandler(t)
	defer restore()
	mirror, up := setupIconMirror(t, upstreamIcon(iconSVG, "image/svg+xml"))
	src := up.srv.URL + "/github.svg"
	hash, dataPath, _ := iconCacheFile(t, src)
	// A directory where the data file goes: the read is a miss, the .ct
	// lands, and the rename over the directory is the one refusal left.
	if err := os.MkdirAll(dataPath, 0o755); err != nil {
		t.Fatal(err)
	}

	// The icon still goes out; only the caching is lost, and that is said.
	resp, body := getIcon(t, mirror, src, nil)
	wantIcon(t, resp, body, string(iconSVG), "image/svg+xml")
	if got := load(); got != 1 {
		t.Fatalf("warn count = %d, want 1 for the failed cache write", got)
	}
	// The directory and the .ct stay; the temp file the rename left does not.
	entries, err := os.ReadDir(iconCacheDirPath(t))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{hash, hash + ".ct"}; !slices.Equal(names, want) {
		t.Fatalf("cache dir entries = %q, want %q", names, want)
	}
}

func TestIconMirrorCacheDirUnavailableIs500(t *testing.T) {
	mirror, up := setupIconMirror(t, upstreamIcon(iconSVG, "image/svg+xml"))
	// No HOME, no cache root: nothing to key the files by.
	t.Setenv("HOME", "")
	resp, body := getIcon(t, mirror, up.srv.URL+"/github.svg", nil)
	wantPlain(t, resp, body, http.StatusInternalServerError, "cache dir unavailable")
	wantHits(t, up, 0)
}

func TestIconMirrorWithinMaxAgeIsNotRefreshed(t *testing.T) {
	mirror, up, _ := setupGatedMirror(t, upstreamIcon([]byte("new"), "image/svg+xml"))
	src := up.srv.URL + "/github.svg"
	hash, dataPath, ctPath := iconCacheFile(t, src)
	seedIconAged(t, dataPath, ctPath, "cached", "image/png", iconFreshAge)

	// Under the max age the entry is fresh: no flight, no upstream, and the
	// file is left exactly as it was.
	resp, body := getIcon(t, mirror, src, nil)
	wantIcon(t, resp, body, "cached", "image/png")
	if _, busy := iconRefreshes.Load(hash); busy {
		t.Fatal("an icon under the max age started a refresh")
	}
	wantHits(t, up, 0)
	wantCached(t, dataPath, ctPath, "cached", "image/png")
}

// failingWriter is a ResponseWriter whose Write fails: the one way to reach
// the handler's own write-error branch, a client gone before the body. Like
// the real one, the first Write is an implicit 200.
type failingWriter struct {
	header http.Header
	status int
}

func (w *failingWriter) Header() http.Header { return w.header }

func (w *failingWriter) WriteHeader(status int) { w.status = status }

func (w *failingWriter) Write([]byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return 0, errors.New("client gone")
}

func TestIconMirrorWriteFailureWarns(t *testing.T) {
	load, restore := swapWarnHandler(t)
	defer restore()
	_, up := setupIconMirror(t, upstreamIcon(iconSVG, "image/svg+xml"))
	src := up.srv.URL + "/github.svg"
	_, dataPath, ctPath := iconCacheFile(t, src)
	seedIconAged(t, dataPath, ctPath, string(iconSVG), "image/svg+xml", iconFreshAge)

	w := &failingWriter{header: http.Header{}}
	serveIcon(w, httptest.NewRequest(http.MethodGet, "/plugins/icon?src="+url.QueryEscape(src), nil))
	// The headers were set before the body failed; the failure is said once.
	if w.status != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.status)
	}
	if got, want := w.header.Get("ETag"), iconETagOf(string(iconSVG)); got != want {
		t.Fatalf("ETag = %q, want %q", got, want)
	}
	if got := w.header.Get("Cache-Control"); got != iconCacheControl {
		t.Fatalf("Cache-Control = %q, want %q", got, iconCacheControl)
	}
	if got := load(); got != 1 {
		t.Fatalf("warn count = %d, want 1 for the failed write", got)
	}
	wantHits(t, up, 0)
}

// A read-only cache directory costs the caching and nothing else: the icon
// still goes out, and each refused write is said once. Root writes through
// directory permissions, so the test cannot run there.
func readOnlyIconDir(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes through read-only directories")
	}
	dir := iconCacheDirPath(t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
}

func TestIconMirrorReadOnlyCacheDirMissServesAndWarns(t *testing.T) {
	load, restore := swapWarnHandler(t)
	defer restore()
	mirror, up := setupIconMirror(t, upstreamIcon(iconSVG, "image/svg+xml"))
	src := up.srv.URL + "/github.svg"
	_, dataPath, ctPath := iconCacheFile(t, src)
	readOnlyIconDir(t)

	resp, body := getIcon(t, mirror, src, nil)
	wantIcon(t, resp, body, string(iconSVG), "image/svg+xml")
	wantAbsent(t, dataPath)
	wantAbsent(t, ctPath)
	if got := load(); got != 1 {
		t.Fatalf("warn count = %d, want 1 for the refused cache write", got)
	}
}

func TestIconMirrorReadOnlyCacheDirRefreshKeepsOldAndWarns(t *testing.T) {
	load, restore := swapWarnHandler(t)
	defer restore()
	mirror, up, gate := setupGatedMirror(t, upstreamIcon([]byte("new"), "image/svg+xml"))
	src := up.srv.URL + "/github.svg"
	hash, dataPath, ctPath := iconCacheFile(t, src)
	seedIconAged(t, dataPath, ctPath, "old", "image/png", iconStaleAge)
	readOnlyIconDir(t)

	resp, body := getIcon(t, mirror, src, nil)
	wantIcon(t, resp, body, "old", "image/png")
	call := inflightIconRefresh(t, hash)
	awaitHit(t, gate)
	gate.letGo()
	awaitDone(t, call)
	// The fetch succeeded and the landing was refused: the old entry stays.
	wantCached(t, dataPath, ctPath, "old", "image/png")
	wantHits(t, up, 1)
	if got := load(); got != 1 {
		t.Fatalf("warn count = %d, want 1 for the refused refresh write", got)
	}
}

func TestIconMirrorClientTimeoutIsTenSeconds(t *testing.T) {
	if got := iconClient.Timeout; got != 10*time.Second {
		t.Fatalf("icon client timeout = %v, want 10s", got)
	}
}
