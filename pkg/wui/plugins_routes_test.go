package wui

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liuy/gbot/pkg/plugins"
	"github.com/liuy/gbot/pkg/transport"
)

// setupPluginFixture swaps route discovery to a temp tree with one live
// plugin (declared service + a live.js UI module) and returns the mux
// serving the plugin routes.
func setupPluginFixture(t *testing.T) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	old := discoverPluginsFn
	discoverPluginsFn = func() ([]*plugins.ResolvedPlugin, error) {
		return plugins.DiscoverPluginsFromDir(dir)
	}
	t.Cleanup(func() { discoverPluginsFn = old })

	plug := filepath.Join(dir, "browser")
	if err := os.MkdirAll(plug, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := `{
	  "name": "browser", "version": "1.0", "ui": "./live.js", "protocol": "./protocol.js"
	}`
	if err := os.WriteFile(filepath.Join(plug, "plugin.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	uiModule := "export function mount(c, ctx) { c.textContent = 'browser ui'; }"
	if err := os.WriteFile(filepath.Join(plug, "live.js"), []byte(uiModule), 0o600); err != nil {
		t.Fatal(err)
	}

	// Vendored assets under assets/ (served by the assets route) and one
	// file outside it that the route must never hand out.
	assets := filepath.Join(plug, "assets")
	if err := os.MkdirAll(filepath.Join(assets, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"assets/xterm.js":  "export const x = 1",
		"assets/style.css": ".xterm{}",
		"assets/data.json": `{"a":1}`,
		"assets/blob.zzz":  "raw",
		"secret.txt":       "plugin private",
	} {
		if err := os.WriteFile(filepath.Join(plug, filepath.FromSlash(name)), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// A plugin without protocol must not appear in the list.
	plain := filepath.Join(dir, "plain")
	if err := os.MkdirAll(plain, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plain, "plugin.json"), []byte(`{"name":"plain","version":"1.0","ui":"./x.js"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A protocol plugin without ui: listed, but its /ui route 404s.
	noUI := filepath.Join(dir, "nohead")
	if err := os.MkdirAll(noUI, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noUI, "plugin.json"), []byte(`{"name":"nohead","version":"1.0","protocol":"./protocol.js"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	RegisterPluginRoutes(mux, nil, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestPluginListOnlyServicePlugins(t *testing.T) {
	srv := setupPluginFixture(t)

	resp, err := http.Get(srv.URL + "/api/plugins")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var cards []pluginCard
	if err := json.NewDecoder(resp.Body).Decode(&cards); err != nil {
		t.Fatal(err)
	}
	if len(cards) != 2 {
		t.Fatalf("cards = %+v, want browser and nohead", cards)
	}
	if cards[0].Name != "browser" || cards[0].UI != "/plugins/browser/ui" || cards[0].Running {
		t.Fatalf("browser card wrong: %+v", cards[0])
	}
	if cards[1].Name != "nohead" || cards[1].UI != "/plugins/nohead/ui" {
		t.Fatalf("nohead card wrong: %+v", cards[1])
	}
	if !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		t.Fatalf("list must not be cached: %q", resp.Header.Get("Cache-Control"))
	}
}

// A disabled plugin has no live card: with browser's marker beside it the
// sidebar list carries only nohead, and both again once the marker is gone.
func TestPluginListSkipsDisabled(t *testing.T) {
	srv := setupPluginFixture(t)
	list, err := discoverPluginsFn()
	if err != nil {
		t.Fatal(err)
	}
	var root string
	for _, p := range list {
		if p.Name == "browser" {
			root = filepath.Dir(p.RootPath)
		}
	}
	if root == "" {
		t.Fatalf("fixture lacks browser: %+v", list)
	}
	marker := plugins.DisabledMarkerPath(root, "browser")
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	names := func() []string {
		resp, err := http.Get(srv.URL + "/api/plugins")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var cards []pluginCard
		if err := json.NewDecoder(resp.Body).Decode(&cards); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range cards {
			got = append(got, c.Name)
		}
		return got
	}
	if got := names(); len(got) != 1 || got[0] != "nohead" {
		t.Errorf("cards = %v, want exactly [nohead] while browser is disabled", got)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if got := names(); len(got) != 2 || got[0] != "browser" || got[1] != "nohead" {
		t.Errorf("cards = %v, want [browser nohead] once the marker is gone", got)
	}
}

// The card payload carries the same uiHash fingerprint as the settings
// payload: the card host records it at mount time (the update check's
// baseline) and builds the cache-busted re-import from it. A plugin without
// a ui declaration ships "" and the fingerprint must move with an edit.
func TestPluginListCarriesUiHash(t *testing.T) {
	srv := setupPluginFixture(t)
	list, err := discoverPluginsFn()
	if err != nil {
		t.Fatal(err)
	}
	var uiPath string
	for _, p := range list {
		if p.Name == "browser" {
			uiPath = filepath.Join(p.RootPath, "live.js")
		}
	}
	if uiPath == "" {
		t.Fatalf("fixture lacks browser: %+v", list)
	}
	v1 := "export function mount(c, ctx) { c.textContent = 'v1' }"
	if err := os.WriteFile(uiPath, []byte(v1), 0o600); err != nil {
		t.Fatal(err)
	}

	cards := func() map[string]pluginCard {
		resp, err := http.Get(srv.URL + "/api/plugins")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var decoded []pluginCard
		if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
			t.Fatal(err)
		}
		byName := map[string]pluginCard{}
		for _, c := range decoded {
			byName[c.Name] = c
		}
		return byName
	}

	got := cards()
	if want := sha256Prefix8(t, v1); got["browser"].UIHash != want {
		t.Errorf("browser.UIHash = %q, want %q", got["browser"].UIHash, want)
	}
	if got["nohead"].UIHash != "" {
		t.Errorf("nohead.UIHash = %q, want \"\" (no ui declaration)", got["nohead"].UIHash)
	}

	v2 := v1 + "\n// live edit"
	if err := os.WriteFile(uiPath, []byte(v2), 0o600); err != nil {
		t.Fatal(err)
	}
	got = cards()
	if want := sha256Prefix8(t, v2); got["browser"].UIHash != want {
		t.Errorf("browser.UIHash after edit = %q, want %q", got["browser"].UIHash, want)
	}
	if got["browser"].UIHash == sha256Prefix8(t, v1) {
		t.Errorf("browser.UIHash did not change after the edit: %q", got["browser"].UIHash)
	}
}

// uiHashOf's guards funnel to "" three ways: a nil manifest (possible only
// through the discovery seam — real discovery drops broken manifests), a ui
// path that resolves to nothing, and a declared file that cannot be read
// (the ui route 404s those too). Each guard must fire: without one, a nil
// deref panics the handler or an unreadable file hashes as the empty input.
func TestUiHashOfGuards(t *testing.T) {
	if got := uiHashOf(&plugins.ResolvedPlugin{Name: "nilmanifest", RootPath: t.TempDir()}); got != "" {
		t.Errorf("uiHashOf(nil manifest) = %q, want \"\"", got)
	}
	if got := uiHashOf(&plugins.ResolvedPlugin{Name: "noui", RootPath: t.TempDir(), Manifest: &plugins.PluginManifest{}}); got != "" {
		t.Errorf("uiHashOf(empty ui) = %q, want \"\"", got)
	}
	if got := uiHashOf(&plugins.ResolvedPlugin{Name: "escape", RootPath: t.TempDir(), Manifest: &plugins.PluginManifest{UI: "../outside.js"}}); got != "" {
		t.Errorf("uiHashOf(escaping ui) = %q, want \"\"", got)
	}
	if os.Geteuid() != 0 {
		root := t.TempDir()
		ui := filepath.Join(root, "ui.js")
		if err := os.WriteFile(ui, []byte("export const x = 1"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(ui, 0o000); err != nil {
			t.Fatal(err)
		}
		got := uiHashOf(&plugins.ResolvedPlugin{Name: "locked", RootPath: root, Manifest: &plugins.PluginManifest{UI: "./ui.js"}})
		if got != "" {
			t.Errorf("uiHashOf(unreadable ui) = %q, want \"\"", got)
		}
	}
}

func TestPluginListRunningFollowsHub(t *testing.T) {
	setupPluginFixture(t)
	oldState := runningState
	runningState = func(hub *transport.Hub, plugin string) bool { return plugin == "browser" }
	t.Cleanup(func() { runningState = oldState })

	cards, err := discoverPluginCards(nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]pluginCard{}
	for _, c := range cards {
		byName[c.Name] = c
	}
	if !byName["browser"].Running {
		t.Fatalf("browser must be running, got %+v", byName["browser"])
	}
	if byName["nohead"].Running {
		t.Fatalf("nohead must not be running, got %+v", byName["nohead"])
	}
}

// TestRunningStateRealHub pins the production runningState against a real
// hub: nil hub and unknown plugin stay false, a registered provider flips
// its plugin true.
func TestRunningStateRealHub(t *testing.T) {
	setupPluginFixture(t)
	if runningState(nil, "browser") {
		t.Fatal("nil hub must report not running")
	}
	hub := transport.New()
	t.Cleanup(hub.Close)
	if runningState(hub, "browser") {
		t.Fatal("no provider yet: must report not running")
	}
	handle := hub.RegisterInproc("browser", func([]byte) {}, nil)
	if handle == nil {
		t.Fatal("RegisterInproc nil handle")
	}
	defer handle.Close()
	if !runningState(hub, "browser") {
		t.Fatal("registered provider must report running")
	}
}

func TestPluginUIServedSameOrigin(t *testing.T) {
	srv := setupPluginFixture(t)

	resp, err := http.Get(srv.URL + "/plugins/browser/ui")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/javascript") {
		t.Fatalf("content-type = %q", ct)
	}
	body := make([]byte, 128)
	n, _ := resp.Body.Read(body)
	if !strings.Contains(string(body[:n]), "export function mount") {
		t.Fatalf("ui body wrong: %q", string(body[:n]))
	}
}

func TestPluginUIRejectsUnknownAndMissingDecl(t *testing.T) {
	srv := setupPluginFixture(t)

	// unknown plugin / traversal / serviceless plugin / ui-less plugin
	for _, path := range []string{
		"/plugins/missing/ui", "/plugins/../browser/ui", "/plugins/plain/ui", "/plugins/nohead/ui",
	} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("path %q: status = %d, want 404", path, resp.StatusCode)
		}
	}
}

func TestResolveUIFileConfinement(t *testing.T) {
	root := "/plugins/browser"
	cases := map[string]string{
		"./live.js":  filepath.Join(root, "live.js"),
		"live.js":    filepath.Join(root, "live.js"),
		"sub/a.js":   filepath.Join(root, "sub", "a.js"),
		"../x.js":    "",
		"../../x.js": "",
		"/abs/x.js":  "",
		".":          "",
		"..":         "",
		"./../ok.js": "",
	}
	for ui, want := range cases {
		if got := resolveUIFile(root, ui); got != want {
			t.Fatalf("resolveUIFile(%q) = %q, want %q", ui, got, want)
		}
	}
}

func TestFindPluginByNameValidation(t *testing.T) {
	setupPluginFixture(t)

	for _, name := range []string{"", "a/b", "../browser", ".", ".."} {
		if _, ok := findPluginByName(name); ok {
			t.Fatalf("name %q must be rejected", name)
		}
	}
	if p, ok := findPluginByName("browser"); !ok || p.Name != "browser" {
		t.Fatalf("browser must resolve, got (%v, %v)", p, ok)
	}
}

func TestPluginListDiscoveryFailure(t *testing.T) {
	old := discoverPluginsFn
	discoverPluginsFn = func() ([]*plugins.ResolvedPlugin, error) {
		return nil, errors.New("scan boom")
	}
	t.Cleanup(func() { discoverPluginsFn = old })

	mux := http.NewServeMux()
	RegisterPluginRoutes(mux, nil, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/api/plugins")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("scan failure = %d, want 500", resp.StatusCode)
	}
	// The ui route degrades to 404 on the same discovery error.
	resp2, err := http.Get(srv.URL + "/plugins/browser/ui")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("ui on scan failure = %d, want 404", resp2.StatusCode)
	}
}

func TestDiscoverPluginCardsSkipsDegenerateEntries(t *testing.T) {
	old := discoverPluginsFn
	discoverPluginsFn = func() ([]*plugins.ResolvedPlugin, error) {
		return []*plugins.ResolvedPlugin{
			{Name: "nil-manifest"}, // Manifest nil → skipped
			{Name: "no-protocol", Manifest: &plugins.PluginManifest{
				UI: "./ui.js",
			}}, // protocol-less plugin → no live card
			{Name: "good", Manifest: &plugins.PluginManifest{
				Protocol: "./protocol.js",
				UI:       "./ui.js",
			}},
		}, nil
	}
	t.Cleanup(func() { discoverPluginsFn = old })

	cards, err := discoverPluginCards(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 1 {
		t.Fatalf("cards = %+v, want only the good plugin", cards)
	}
	if cards[0].Name != "good" || cards[0].UI != "/plugins/good/ui" || cards[0].Running {
		t.Fatalf("good card wrong: %+v", cards[0])
	}
}

// failWriterRecorder fails every Write while still recording headers, so the
// encode/write error branches fire without crashing the handler.
type failWriterRecorder struct {
	*httptest.ResponseRecorder
	wrote bool
}

func (w *failWriterRecorder) Write(b []byte) (int, error) {
	w.wrote = true
	return 0, errors.New("sink broken")
}

func TestPluginRoutesWriteFailureLogsAndSurvives(t *testing.T) {
	setupPluginFixture(t)
	rec := mutCCaptureSlog(t)

	mux := http.NewServeMux()
	RegisterPluginRoutes(mux, nil, nil)

	// servePluginList: Encode fails → warn, no panic.
	w1 := &failWriterRecorder{ResponseRecorder: httptest.NewRecorder()}
	servePluginList(nil)(w1, httptest.NewRequest(http.MethodGet, "/api/plugins", nil))
	if !rec.hasMessage("wui: plugin list encode") {
		t.Fatalf("encode failure must warn, got %v", rec.messages())
	}

	// servePluginUI: body Write fails → warn, no panic. The request
	// must go through the mux so the {name} path variable is populated.
	w2 := &failWriterRecorder{ResponseRecorder: httptest.NewRecorder()}
	mux.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/plugins/browser/ui", nil))
	if !rec.hasMessage("wui: plugin ui write") {
		t.Fatalf("ui write failure must warn, got %v", rec.messages())
	}
	if !w2.wrote {
		t.Fatal("ui body write must have been attempted")
	}
}

func TestPluginListContentType(t *testing.T) {
	srv := setupPluginFixture(t)
	resp, err := http.Get(srv.URL + "/api/plugins")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("list content-type = %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("list cache-control = %q", cc)
	}
}

// getAsset fetches an asset path and returns the closed-over response and
// its full body.
func getAsset(t *testing.T, url string, header map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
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
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

// A plugin's vendored bundle is served same-origin from its assets/ dir:
// the terminal plugin's xterm.js cannot come from a CDN (offline, APK) and
// must not be bundled into the live-editable ui.js.
func TestPluginAssetsServedSameOrigin(t *testing.T) {
	srv := setupPluginFixture(t)
	resp, body := getAsset(t, srv.URL+"/plugins/browser/assets/xterm.js", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/javascript; charset=utf-8" {
		t.Fatalf("content-type = %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("cache-control = %q", cc)
	}
	if body != "export const x = 1" {
		t.Fatalf("body = %q", body)
	}
}

// Large vendored bundles revalidate instead of refetching: a matching
// If-Modified-Since must answer 304 with no body.
func TestPluginAssetsConditionalGet(t *testing.T) {
	srv := setupPluginFixture(t)
	first, _ := getAsset(t, srv.URL+"/plugins/browser/assets/xterm.js", nil)
	lm := first.Header.Get("Last-Modified")
	if lm == "" {
		t.Fatal("asset response must carry Last-Modified")
	}
	second, body := getAsset(t, srv.URL+"/plugins/browser/assets/xterm.js", map[string]string{"If-Modified-Since": lm})
	if second.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional status = %d, want 304", second.StatusCode)
	}
	if body != "" {
		t.Fatalf("304 body = %q, want empty", body)
	}
}

// Content types follow the extension; unknown ones are opaque bytes.
func TestPluginAssetsContentTypes(t *testing.T) {
	srv := setupPluginFixture(t)
	for path, ct := range map[string]string{
		"/plugins/browser/assets/style.css": "text/css; charset=utf-8",
		"/plugins/browser/assets/data.json": "application/json",
		"/plugins/browser/assets/blob.zzz":  "application/octet-stream",
	} {
		resp, body := getAsset(t, srv.URL+path, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status = %d", path, resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Type"); got != ct {
			t.Fatalf("%s: content-type = %q, want %q", path, got, ct)
		}
		if resp.ContentLength != int64(len(body)) || len(body) == 0 {
			t.Fatalf("%s: body %q must be the file's bytes", path, body)
		}
	}
}

// The assets route must never hand out anything outside assets/. The mux
// cleans .. segments itself and redirects, so in this fixture (no SPA
// fallback) the escape ends in a plain 404; in production the redirect
// target may well be the index.html catch-all — what this pins is that no
// file content from outside assets/ is ever served, not the status code.
func TestPluginAssetsRejectsEscape(t *testing.T) {
	srv := setupPluginFixture(t)
	for _, path := range []string{
		"/plugins/browser/assets/..%2Fplugin.json",
		"/plugins/browser/assets/..%2F..%2Fetc%2Fpasswd",
		"/plugins/browser/assets/%2Fetc%2Fpasswd",
		"/plugins/browser/assets/",
	} {
		resp, body := getAsset(t, srv.URL+path, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("path %q: status = %d, want 404", path, resp.StatusCode)
		}
		if strings.Contains(body, "plugin private") || strings.Contains(body, `"name"`) {
			t.Fatalf("path %q served content from outside assets/: %q", path, body)
		}
	}
}

// Big vendored bundles gzip when the client asks: the terminal plugin's
// xterm.js is ~350KB of highly redundant JS, 3x smaller compressed. The
// gzip representation carries a distinct gz- ETag so its conditional
// requests 304 without a body, and a client that never asked for gzip
// keeps getting identity bytes. Below the size floor compression is
// skipped — the shared gzip LRU has three slots and must not spend them
// on kilobyte-scale files.
func TestPluginAssetsGzip(t *testing.T) {
	srv := setupPluginFixture(t)
	plugin, ok := findPluginByName("browser")
	if !ok {
		t.Fatal("browser plugin not discovered")
	}
	contents := strings.Repeat("export const piece = 'αβγ'; // padding padding padding\n", 2000)
	big := filepath.Join(plugin.RootPath, "assets", "big.js")
	if err := os.WriteFile(big, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	// Exactly at the floor: gzipEligible's window is [minSize, max], so
	// 65536 bytes must compress — one byte less must not.
	exact := filepath.Join(plugin.RootPath, "assets", "exact.js")
	if err := os.WriteFile(exact, []byte(strings.Repeat("x", pluginAssetGzipMinSize)), 0o600); err != nil {
		t.Fatal(err)
	}
	under := filepath.Join(plugin.RootPath, "assets", "under.js")
	if err := os.WriteFile(under, []byte(strings.Repeat("x", pluginAssetGzipMinSize-1)), 0o600); err != nil {
		t.Fatal(err)
	}

	resp, body := getAsset(t, srv.URL+"/plugins/browser/assets/big.js", map[string]string{"Accept-Encoding": "gzip"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("gzip status = %d", resp.StatusCode)
	}
	if ce := resp.Header.Get("Content-Encoding"); ce != "gzip" {
		t.Fatalf("content-encoding = %q, want gzip", ce)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/javascript; charset=utf-8" {
		t.Fatalf("gzip content-type = %q, want the preset asset type", ct)
	}
	if resp.Header.Get("Vary") != "Accept-Encoding" {
		t.Fatalf("vary = %q, want Accept-Encoding", resp.Header.Get("Vary"))
	}
	etag := resp.Header.Get("ETag")
	if !strings.HasPrefix(etag, `"gz-`) {
		t.Fatalf("etag = %q, want the gz- representation tag", etag)
	}
	zr, err := gzip.NewReader(strings.NewReader(body))
	if err != nil {
		t.Fatalf("body is not gzip: %v", err)
	}
	gunzipped, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	if string(gunzipped) != contents {
		at := 0
		for at < len(gunzipped) && at < len(contents) && gunzipped[at] == contents[at] {
			at++
		}
		t.Fatalf("gunzipped %d bytes vs file %d bytes, first difference at %d", len(gunzipped), len(contents), at)
	}

	// The floor boundary: exactly at pluginAssetGzipMinSize compresses,
	// one byte under keeps identity.
	for path, wantGzip := range map[string]bool{
		"/plugins/browser/assets/exact.js": true,
		"/plugins/browser/assets/under.js": false,
	} {
		resp, body := getAsset(t, srv.URL+path, map[string]string{"Accept-Encoding": "gzip"})
		if got := resp.Header.Get("Content-Encoding") == "gzip"; got != wantGzip {
			t.Fatalf("%s: content-encoding = %q, wantGzip = %v", path, resp.Header.Get("Content-Encoding"), wantGzip)
		}
		if len(body) == 0 {
			t.Fatalf("%s: empty body", path)
		}
	}

	// The gzip representation's own conditional request: a fresh gz- ETag
	// (or its Last-Modified) must 304 without a body, or every card open
	// would re-transfer the bundle. The 304 keeps Vary (representation
	// selection still depends on Accept-Encoding) and carries no
	// representation headers.
	cond, body2 := getAsset(t, srv.URL+"/plugins/browser/assets/big.js", map[string]string{
		"Accept-Encoding": "gzip",
		"If-None-Match":   etag,
	})
	if cond.StatusCode != http.StatusNotModified || body2 != "" {
		t.Fatalf("conditional gzip = %d %q, want 304 empty", cond.StatusCode, body2)
	}
	if cond.Header.Get("Vary") != "Accept-Encoding" {
		t.Fatalf("304 vary = %q, want Accept-Encoding kept", cond.Header.Get("Vary"))
	}
	for _, h := range []string{"Content-Type", "Content-Encoding"} {
		if cond.Header.Get(h) != "" {
			t.Fatalf("304 carries %s = %q, want deleted", h, cond.Header.Get(h))
		}
	}

	// No Accept-Encoding: identity bytes, no encoding header — a shared
	// cache must not hand gzip bytes to a client that never asked. This
	// client disables transport auto-compression: the default client
	// injects Accept-Encoding: gzip itself and unzips transparently, which
	// would make every assertion here vacuous.
	raw := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	resp, err = raw.Get(srv.URL + "/plugins/browser/assets/big.js")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("identity response carries content-encoding %q", resp.Header.Get("Content-Encoding"))
	}
	if string(bodyBytes) != contents {
		t.Fatalf("identity body is not the file's bytes (%d vs %d)", len(bodyBytes), len(contents))
	}

	// Below the floor the gzip ask is ignored: the fixture's 18-byte
	// xterm.js stub must not take a cache slot to save 10 bytes.
	resp, body = getAsset(t, srv.URL+"/plugins/browser/assets/xterm.js", map[string]string{"Accept-Encoding": "gzip"})
	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("below-floor response carries content-encoding %q", resp.Header.Get("Content-Encoding"))
	}
	if body != "export const x = 1" {
		t.Fatalf("below-floor body = %q", body)
	}
}

func TestPluginAssetsUnknownPluginAndMissing(t *testing.T) {
	srv := setupPluginFixture(t)
	for _, path := range []string{
		"/plugins/nope/assets/xterm.js",
		"/plugins/browser/assets/missing.js",
		"/plugins/plain/assets/xterm.js",
	} {
		resp, _ := getAsset(t, srv.URL+path, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("path %q: status = %d, want 404", path, resp.StatusCode)
		}
	}
}

// Directories are not assets, whatever the name says.
func TestPluginAssetsDirectoryIs404(t *testing.T) {
	srv := setupPluginFixture(t)
	for _, path := range []string{"/plugins/browser/assets/sub", "/plugins/browser/assets/sub/"} {
		resp, _ := getAsset(t, srv.URL+path, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("path %q: status = %d, want 404", path, resp.StatusCode)
		}
	}
}

// A file that stats but cannot be opened (here: unreadable mode) is a 404,
// not a 500. Root reads anything, so the mode trick only holds as a user.
func TestPluginAssetsUnreadableIs404(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file modes")
	}
	srv := setupPluginFixture(t)
	if err := os.Chmod(filepath.Join(discoverRoot(t), "browser", "assets", "xterm.js"), 0o000); err != nil {
		t.Fatal(err)
	}
	resp, _ := getAsset(t, srv.URL+"/plugins/browser/assets/xterm.js", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unreadable asset: status = %d, want 404", resp.StatusCode)
	}
}

// discoverRoot returns the fixture's plugin dir by asking discovery for it.
func discoverRoot(t *testing.T) string {
	t.Helper()
	list, err := discoverPluginsFn()
	if err != nil || len(list) == 0 {
		t.Fatalf("fixture discovery: %v (%d plugins)", err, len(list))
	}
	return filepath.Dir(list[0].RootPath)
}

func TestResolveAssetFileConfinement(t *testing.T) {
	root := "/plugins/browser"
	assets := filepath.Join(root, "assets")
	cases := map[string]string{
		"xterm.js":         filepath.Join(assets, "xterm.js"),
		"sub/a.js":         filepath.Join(assets, "sub", "a.js"),
		"":                 "",
		".":                "",
		"..":               "",
		"../plugin.json":   "",
		"../../etc/passwd": "",
		"/etc/passwd":      "",
		"sub/../../x":      "",
	}
	for rel, want := range cases {
		if got := resolveAssetFile(root, rel); got != want {
			t.Fatalf("resolveAssetFile(%q) = %q, want %q", rel, got, want)
		}
	}
}

// The route's script and stylesheet types must not follow the host's mime
// database, which may name them differently (or without a charset). The
// overrides are non-text on purpose: Go appends charset=utf-8 to any text/*
// type it stores, which would make the override indistinguishable.
func TestAssetContentTypeIgnoresSystemMimeTable(t *testing.T) {
	if err := mime.AddExtensionType(".js", "application/javascript"); err != nil {
		t.Fatal(err)
	}
	if err := mime.AddExtensionType(".mjs", "application/javascript"); err != nil {
		t.Fatal(err)
	}
	if err := mime.AddExtensionType(".css", "application/x-css"); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{
		"x.js":   "text/javascript; charset=utf-8",
		"x.mjs":  "text/javascript; charset=utf-8",
		"x.css":  "text/css; charset=utf-8",
		"x.json": "application/json",
		"x.zzz":  "application/octet-stream",
	} {
		if got := assetContentType(file); got != want {
			t.Fatalf("assetContentType(%q) = %q, want %q", file, got, want)
		}
	}
}
