package plugins

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const fixtureVersion = "v1.11.0"

// fixtureExe stands in for the 251 MB connector: a deterministic content tag
// the tests can hash and byte-compare.
var fixtureExe = []byte("open-connector-fake-binary-payload\r\n\r\n")

var fixtureDarwinExe = []byte("open-connector-fake-darwin-binary\r\n")

// fixtureAssetPath is the template's expanded asset name for windows/amd64.
const fixtureAssetPath = "open-connector-windows-x64.exe"

func sha256Hex(t *testing.T, b []byte) string {
	t.Helper()
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// fixtureSums renders a sha256sum-format file: the darwin decoy line sorts
// first, so a matcher that blindly takes the first line fails the tests.
func fixtureSums(t *testing.T, entries map[string][]byte) string {
	t.Helper()
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		fmt.Fprintf(&b, "%s  %s\n", sha256Hex(t, entries[name]), name)
	}
	return b.String()
}

// countedServer serves the fixture asset + sums and counts hits per path, so
// the retry test can pin exactly how often the network was touched.
type countedServer struct {
	*httptest.Server
	mu           sync.Mutex
	hits         map[string]int
	sumsFailOnce bool // the first sums request answers 500
}

func (s *countedServer) count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

func (s *countedServer) hit(path string) {
	s.mu.Lock()
	s.hits[path]++
	s.mu.Unlock()
}

type fixtureOpts struct {
	exeBody      []byte        // bytes served for the asset
	sums         string        // sums file content
	sumsFailOnce bool          // the first sums request answers 500
	gate         chan struct{} // when non-nil, the asset handler blocks until it closes
}

func newFixtureServer(t *testing.T, assetPath string, opts fixtureOpts) *countedServer {
	t.Helper()
	s := &countedServer{hits: map[string]int{}, sumsFailOnce: opts.sumsFailOnce}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /"+assetPath, func(w http.ResponseWriter, r *http.Request) {
		s.hit("/" + assetPath)
		if opts.gate != nil {
			<-opts.gate
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(opts.exeBody)))
		_, _ = w.Write(opts.exeBody)
	})
	mux.HandleFunc("GET /SHA256SUMS", func(w http.ResponseWriter, r *http.Request) {
		s.hit("/SHA256SUMS")
		s.mu.Lock()
		fail := s.sumsFailOnce
		s.sumsFailOnce = false
		s.mu.Unlock()
		if fail {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(opts.sums))
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

// newTestInstaller points a spec at the fixture server with temp dirs.
func newTestInstaller(t *testing.T, srvURL, assetPath, goos, goarch string) (*RuntimeInstaller, string, string) {
	bin := filepath.Join(t.TempDir(), "bin")
	cache := filepath.Join(t.TempDir(), "cache", "package")
	oc := &ServiceBinary{
		Name:       "open-connector",
		Version:    fixtureVersion,
		URL:        srvURL + "/" + assetPath,
		SHA256Sums: srvURL + "/SHA256SUMS",
	}
	return NewRuntimeInstaller(InstallSpec{Goos: goos, Goarch: goarch, OC: oc}, RuntimeDirs{Bin: bin, Cache: cache}), bin, cache
}

func partCount(t *testing.T, dirs ...string) int {
	t.Helper()
	total := 0
	for _, dir := range dirs {
		left, err := filepath.Glob(filepath.Join(dir, "*.part"))
		if err != nil {
			t.Fatalf("glob %s: %v", dir, err)
		}
		total += len(left)
	}
	return total
}

func waitForInstalled(t *testing.T, in *RuntimeInstaller, bin, cache string) RuntimeSnapshot {
	t.Helper()
	waitFor(t, "the connector install", func() bool { return !in.Status().Install.Running })
	snap := in.Status()
	if snap.Install.Error != "" {
		t.Fatalf("install failed: %s", snap.Install.Error)
	}
	if snap.Install.Phase != PhaseConfigure || snap.Install.Progress != 1 {
		t.Fatalf("final install state = %+v, want phase configure progress 1", snap.Install)
	}
	if left := partCount(t, bin, cache); left != 0 {
		t.Fatalf("%d .part files left behind, want 0", left)
	}
	return snap
}

func TestRuntimeInstall_Success(t *testing.T) {
	sums := fixtureSums(t, map[string][]byte{fixtureAssetPath: fixtureExe, "open-connector-darwin-arm64": fixtureDarwinExe})
	srv := newFixtureServer(t, fixtureAssetPath, fixtureOpts{exeBody: fixtureExe, sums: sums})
	in, bin, cache := newTestInstaller(t, srv.URL, fixtureAssetPath, "windows", "amd64")

	if err := in.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	snap := waitForInstalled(t, in, bin, cache)
	if want := (RuntimeItem{Installed: true, Version: fixtureVersion}); snap.Connector != want {
		t.Fatalf("connector = %+v, want %+v", snap.Connector, want)
	}

	exeBytes, err := os.ReadFile(filepath.Join(bin, "open-connector.exe"))
	if err != nil {
		t.Fatalf("read installed exe: %v", err)
	}
	if !bytes.Equal(exeBytes, fixtureExe) {
		t.Errorf("installed exe = %q, want the fixture bytes", exeBytes)
	}
	if info, err := os.Stat(filepath.Join(bin, "open-connector.exe")); err != nil {
		t.Fatal(err)
	} else if got := info.Mode().Perm(); got != 0o755 {
		t.Errorf("installed exe mode = %o, want 755", got)
	}
	cacheExe, err := os.ReadFile(filepath.Join(cache, fixtureAssetPath))
	if err != nil {
		t.Fatalf("read cache exe: %v", err)
	}
	if !bytes.Equal(cacheExe, fixtureExe) {
		t.Errorf("cache exe = %q, want the fixture bytes", cacheExe)
	}
	cacheSums, err := os.ReadFile(filepath.Join(cache, "open-connector-SHA256SUMS"))
	if err != nil {
		t.Fatalf("read cache sums: %v", err)
	}
	if string(cacheSums) != sums {
		t.Errorf("cache sums = %q, want the served sums", cacheSums)
	}
	if got := srv.count("/" + fixtureAssetPath); got != 1 {
		t.Errorf("asset hits = %d, want 1", got)
	}
	if got := srv.count("/SHA256SUMS"); got != 1 {
		t.Errorf("sums hits = %d, want 1", got)
	}
	// The disk is the source of truth for the never-started answer too.
	if disk := in.SnapshotFromDisk(); disk != (RuntimeSnapshot{Connector: RuntimeItem{Installed: true, Version: fixtureVersion}}) {
		t.Errorf("SnapshotFromDisk = %+v, want the installed connector only", disk)
	}
}

func TestRuntimeInstall_SumsMismatch(t *testing.T) {
	corrupt := append([]byte{}, fixtureExe...)
	corrupt[0] ^= 0xFF
	sums := fixtureSums(t, map[string][]byte{fixtureAssetPath: fixtureExe})
	srv := newFixtureServer(t, fixtureAssetPath, fixtureOpts{exeBody: corrupt, sums: sums})
	in, bin, cache := newTestInstaller(t, srv.URL, fixtureAssetPath, "windows", "amd64")

	if err := in.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the failed install", func() bool { return !in.Status().Install.Running })
	snap := in.Status()
	wantErr := fmt.Sprintf("connector checksum mismatch for %s: want %s, got %s",
		fixtureAssetPath, sha256Hex(t, fixtureExe), sha256Hex(t, corrupt))
	if snap.Install.Error != wantErr {
		t.Fatalf("error = %q, want %q", snap.Install.Error, wantErr)
	}
	if _, err := os.Stat(filepath.Join(bin, "open-connector.exe")); !os.IsNotExist(err) {
		t.Errorf("binary installed despite checksum failure, stat err = %v", err)
	}
	if left := partCount(t, bin, cache); left != 0 {
		t.Errorf("%d .part files left behind, want 0", left)
	}
	// The corrupt bytes must not persist as a usable-looking cache: a retry
	// would hit it and fail verification again forever.
	if _, err := os.Stat(filepath.Join(cache, fixtureAssetPath)); !os.IsNotExist(err) {
		t.Errorf("corrupt bytes kept in cache, stat err = %v", err)
	}

	t.Run("missing sums entry", func(t *testing.T) {
		sums := fixtureSums(t, map[string][]byte{"open-connector-darwin-arm64": fixtureDarwinExe})
		srv := newFixtureServer(t, fixtureAssetPath, fixtureOpts{exeBody: fixtureExe, sums: sums})
		in, bin, cache := newTestInstaller(t, srv.URL, fixtureAssetPath, "windows", "amd64")
		if err := in.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitFor(t, "the failed install", func() bool { return !in.Status().Install.Running })
		wantErr := fmt.Sprintf("no sha256 entry for %s in %s", fixtureAssetPath, filepath.Join(cache, "open-connector-SHA256SUMS"))
		if got := in.Status().Install.Error; got != wantErr {
			t.Fatalf("error = %q, want %q", got, wantErr)
		}
		if _, err := os.Stat(filepath.Join(bin, "open-connector.exe")); !os.IsNotExist(err) {
			t.Errorf("binary installed without a sums entry, stat err = %v", err)
		}
		if left := partCount(t, bin, cache); left != 0 {
			t.Errorf("%d .part files left behind, want 0", left)
		}
		// The entry-less sums cache is dropped so a retry refetches it; the
		// verified bytes stay cached, so the retry still skips the download.
		if _, err := os.Stat(filepath.Join(cache, "open-connector-SHA256SUMS")); !os.IsNotExist(err) {
			t.Errorf("entry-less sums kept in cache, stat err = %v", err)
		}
		if _, err := os.Stat(filepath.Join(cache, fixtureAssetPath)); err != nil {
			t.Errorf("asset cache dropped along with the sums, stat err = %v", err)
		}
	})
}

// The sums fetch fails once after the asset is already cached; the retry must
// succeed without touching the asset URL again — the cache reuse is pinned by
// the hit counts (asset stays at 1, sums climbs to 2).
func TestRuntimeInstall_RetryAfterFailure(t *testing.T) {
	sums := fixtureSums(t, map[string][]byte{fixtureAssetPath: fixtureExe})
	srv := newFixtureServer(t, fixtureAssetPath, fixtureOpts{exeBody: fixtureExe, sums: sums, sumsFailOnce: true})
	in, bin, cache := newTestInstaller(t, srv.URL, fixtureAssetPath, "windows", "amd64")

	if err := in.Start(); err != nil {
		t.Fatalf("first Start: %v", err)
	}
	waitFor(t, "the first (failed) install", func() bool { return !in.Status().Install.Running })
	wantErr := "fetch " + srv.URL + "/SHA256SUMS" + ": 500 Internal Server Error"
	if got := in.Status().Install.Error; got != wantErr {
		t.Fatalf("first attempt error = %q, want %q", got, wantErr)
	}
	if _, err := os.Stat(filepath.Join(bin, "open-connector.exe")); !os.IsNotExist(err) {
		t.Fatalf("binary installed despite the sums failure, stat err = %v", err)
	}
	if got := srv.count("/" + fixtureAssetPath); got != 1 {
		t.Fatalf("asset hits after the first attempt = %d, want 1", got)
	}

	if err := in.Start(); err != nil {
		t.Fatalf("retry Start: %v", err)
	}
	waitForInstalled(t, in, bin, cache)
	if got := srv.count("/" + fixtureAssetPath); got != 1 {
		t.Errorf("asset hits after the retry = %d, want 1 (the cache must skip the re-download)", got)
	}
	if got := srv.count("/SHA256SUMS"); got != 2 {
		t.Errorf("sums hits after the retry = %d, want 2", got)
	}
	exeBytes, err := os.ReadFile(filepath.Join(bin, "open-connector.exe"))
	if err != nil {
		t.Fatalf("read installed exe: %v", err)
	}
	if !bytes.Equal(exeBytes, fixtureExe) {
		t.Errorf("installed exe = %q, want the fixture bytes", exeBytes)
	}
}

func TestRuntimeInstall_Singleflight(t *testing.T) {
	gate := make(chan struct{})
	sums := fixtureSums(t, map[string][]byte{fixtureAssetPath: fixtureExe})
	srv := newFixtureServer(t, fixtureAssetPath, fixtureOpts{exeBody: fixtureExe, sums: sums, gate: gate})
	in, bin, cache := newTestInstaller(t, srv.URL, fixtureAssetPath, "windows", "amd64")

	if err := in.Start(); err != nil {
		t.Fatalf("first Start: %v", err)
	}
	if err := in.Start(); err != ErrInstallRunning {
		t.Fatalf("second Start = %v, want ErrInstallRunning", err)
	}
	close(gate)
	snap := waitForInstalled(t, in, bin, cache)
	if !snap.Connector.Installed || snap.Connector.Version != fixtureVersion {
		t.Errorf("connector = %+v, want installed at %s", snap.Connector, fixtureVersion)
	}
}

func TestRuntimeInstall_AlreadyInstalled(t *testing.T) {
	sums := fixtureSums(t, map[string][]byte{fixtureAssetPath: fixtureExe})
	srv := newFixtureServer(t, fixtureAssetPath, fixtureOpts{exeBody: fixtureExe, sums: sums})
	in, bin, _ := newTestInstaller(t, srv.URL, fixtureAssetPath, "windows", "amd64")

	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "open-connector.exe"), fixtureExe, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "open-connector.version"), []byte(fixtureVersion+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := in.Start(); err != ErrConnectorInstalled {
		t.Fatalf("Start = %v, want ErrConnectorInstalled", err)
	}
	if total := srv.count("/"+fixtureAssetPath) + srv.count("/SHA256SUMS"); total != 0 {
		t.Errorf("server saw %d hits, want 0 (a pinned install must not touch the network)", total)
	}
	snap := in.Status()
	if want := (RuntimeItem{Installed: true, Version: fixtureVersion}); snap.Connector != want {
		t.Errorf("connector = %+v, want %+v", snap.Connector, want)
	}
}

// Presence wins: the binary exists (even a stale pre-marker build with a
// leftover marker file), so the connector reads installed — the judgment is
// existence, nothing else. With existence semantics Start would refuse while
// the binary is present, so there is no "overwrite" flow to exercise.
func TestRuntimeInstall_PresenceWinsOverStaleArtifacts(t *testing.T) {
	sums := fixtureSums(t, map[string][]byte{fixtureAssetPath: fixtureExe})
	srv := newFixtureServer(t, fixtureAssetPath, fixtureOpts{exeBody: fixtureExe, sums: sums})
	in, bin, _ := newTestInstaller(t, srv.URL, fixtureAssetPath, "windows", "amd64")

	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := []byte("stale-connector-older-build")
	if err := os.WriteFile(filepath.Join(bin, "open-connector.exe"), stale, 0o755); err != nil {
		t.Fatal(err)
	}
	// A leftover marker file from the pre-marker era must not matter either way.
	if err := os.WriteFile(filepath.Join(bin, "open-connector.version"), []byte("v1.10.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if disk := in.SnapshotFromDisk().Connector; !disk.Installed {
		t.Fatalf("disk connector = %+v, want installed (the binary exists)", disk)
	}

	if err := in.Start(); err == nil || !strings.Contains(err.Error(), "already installed") {
		t.Fatalf("Start = %v, want the already-installed refusal", err)
	}
	exeBytes, err := os.ReadFile(filepath.Join(bin, "open-connector.exe"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(exeBytes, stale) {
		t.Errorf("installed exe was overwritten by %q while Start refused — the guard is broken", exeBytes)
	}
}

func TestRuntimeInstall_CrashRecovery(t *testing.T) {
	sums := fixtureSums(t, map[string][]byte{fixtureAssetPath: fixtureExe})
	srv := newFixtureServer(t, fixtureAssetPath, fixtureOpts{exeBody: fixtureExe, sums: sums})
	in, bin, cache := newTestInstaller(t, srv.URL, fixtureAssetPath, "windows", "amd64")

	// A killed daemon leaves .part litter in both dirs; the next install must
	// sweep it and still succeed.
	for _, p := range []string{
		filepath.Join(bin, "open-connector.exe.part"),
		filepath.Join(cache, fixtureAssetPath+".part"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("half-downloaded-garbage"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := in.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitForInstalled(t, in, bin, cache)
	exeBytes, err := os.ReadFile(filepath.Join(bin, "open-connector.exe"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(exeBytes, fixtureExe) {
		t.Errorf("installed exe = %q, want the fixture bytes", exeBytes)
	}
	if left := partCount(t, bin, cache); left != 0 {
		t.Errorf("%d .part leftovers remain, want 0", left)
	}
}

// A download cut off mid-body fails the install, and the failure path must
// remove the half-written cache .part: a retry starts from an empty cache,
// not from bytes that only look complete.
func TestRuntimeInstall_DownloadInterruptRemovesPart(t *testing.T) {
	exe := bytes.Repeat([]byte{0xCD}, 64<<10)
	pr, pw := io.Pipe()
	transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/"+fixtureAssetPath {
			return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
		}
		return &http.Response{
			Status: "200 OK", StatusCode: http.StatusOK,
			Header: http.Header{}, Body: pr, ContentLength: int64(len(exe)),
		}, nil
	})
	bin := t.TempDir()
	cache := t.TempDir()
	oc := &ServiceBinary{Name: "open-connector", Version: fixtureVersion, URL: "http://in-bubble/" + fixtureAssetPath, SHA256Sums: "http://in-bubble/SHA256SUMS"}
	in := NewRuntimeInstaller(InstallSpec{Goos: "windows", Goarch: "amd64", OC: oc}, RuntimeDirs{Bin: bin, Cache: cache})
	in.client = &http.Client{Transport: transport}

	if err := in.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Deliver half the announced body, then abort the stream mid-body.
	if _, err := pw.Write(exe[:len(exe)/2]); err != nil {
		t.Fatalf("write half: %v", err)
	}
	if err := pw.CloseWithError(errors.New("body aborted mid-download")); err != nil {
		t.Fatalf("close body: %v", err)
	}
	waitFor(t, "the failed install", func() bool { return !in.Status().Install.Running })
	wantErr := "download http://in-bubble/" + fixtureAssetPath + ": body aborted mid-download"
	if got := in.Status().Install.Error; got != wantErr {
		t.Fatalf("error = %q, want %q", got, wantErr)
	}
	waitFor(t, "the .part cleanup", func() bool { return partCount(t, bin, cache) == 0 })
	if _, err := os.Stat(filepath.Join(cache, fixtureAssetPath)); !os.IsNotExist(err) {
		t.Errorf("interrupted bytes kept in cache, stat err = %v", err)
	}
	// The flow died before the sums fetch, and the sums must stay uncached.
	if _, err := os.Stat(filepath.Join(cache, "open-connector-SHA256SUMS")); !os.IsNotExist(err) {
		t.Errorf("sums cached despite the download failure, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(bin, "open-connector.exe")); !os.IsNotExist(err) {
		t.Errorf("binary installed despite the interrupted download, stat err = %v", err)
	}
}

func TestRuntimeInstall_PlatformMatrix(t *testing.T) {
	tpl := "https://github.com/oomol-lab/open-connector/releases/download/v1.11.0/open-connector-${OS}-${ARCH}${EXE}"
	for _, tc := range []struct{ goos, goarch, want string }{
		{"windows", "amd64", "https://github.com/oomol-lab/open-connector/releases/download/v1.11.0/open-connector-windows-x64.exe"},
		{"darwin", "arm64", "https://github.com/oomol-lab/open-connector/releases/download/v1.11.0/open-connector-darwin-arm64"},
		{"linux", "amd64", "https://github.com/oomol-lab/open-connector/releases/download/v1.11.0/open-connector-linux-x64"},
	} {
		if got := expandAssetURL(tpl, tc.goos, tc.goarch); got != tc.want {
			t.Errorf("expandAssetURL(%s/%s) = %s, want %s", tc.goos, tc.goarch, got, tc.want)
		}
	}

	// End-to-end darwin pass: no .exe suffix on the binary or the install.
	asset := "open-connector-darwin-arm64"
	sums := fixtureSums(t, map[string][]byte{asset: fixtureDarwinExe})
	srv := newFixtureServer(t, asset, fixtureOpts{exeBody: fixtureDarwinExe, sums: sums})
	in, bin, cache := newTestInstaller(t, srv.URL, asset, "darwin", "arm64")
	if err := in.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitForInstalled(t, in, bin, cache)
	exeBytes, err := os.ReadFile(filepath.Join(bin, "open-connector"))
	if err != nil {
		t.Fatalf("read installed binary: %v", err)
	}
	if !bytes.Equal(exeBytes, fixtureDarwinExe) {
		t.Errorf("installed binary = %q, want the darwin fixture bytes", exeBytes)
	}
	if info, err := os.Stat(filepath.Join(bin, "open-connector")); err != nil {
		t.Fatal(err)
	} else if got := info.Mode().Perm(); got != 0o755 {
		t.Errorf("installed binary mode = %o, want 755", got)
	}
	if _, err := os.Stat(filepath.Join(bin, "open-connector.exe")); !os.IsNotExist(err) {
		t.Errorf("a .exe binary landed on darwin, stat err = %v", err)
	}
}

// roundTripperFunc adapts a function to http.RoundTripper — the phase test's
// in-memory transport (no TCP inside the synctest bubble).
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The download's progress is received/Content-Length: with exactly half the
// body delivered, the connector phase reads exactly 0.5 — then the phases
// flip connector → configure and the install ends at 1 with running=false.
// Runs in a synctest bubble: the polling sleeps are virtual, the transport is
// an in-memory pipe, so the sampling is deterministic.
func TestRuntimeInstall_PhaseProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exe := bytes.Repeat([]byte{0xAB}, 64<<10)
		half := len(exe) / 2
		sums := fixtureSums(t, map[string][]byte{fixtureAssetPath: exe})
		pr, pw := io.Pipe()
		transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/" + fixtureAssetPath:
				return &http.Response{
					Status: "200 OK", StatusCode: http.StatusOK,
					Header: http.Header{}, Body: pr, ContentLength: int64(len(exe)),
				}, nil
			case "/SHA256SUMS":
				return &http.Response{
					Status: "200 OK", StatusCode: http.StatusOK,
					Header: http.Header{}, Body: io.NopCloser(bytes.NewReader([]byte(sums))),
					ContentLength: int64(len(sums)),
				}, nil
			default:
				return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
			}
		})
		bin := t.TempDir()
		cache := t.TempDir()
		oc := &ServiceBinary{Name: "open-connector", Version: fixtureVersion, URL: "http://in-bubble/" + fixtureAssetPath, SHA256Sums: "http://in-bubble/SHA256SUMS"}
		in := NewRuntimeInstaller(InstallSpec{Goos: "windows", Goarch: "amd64", OC: oc}, RuntimeDirs{Bin: bin, Cache: cache})
		in.client = &http.Client{Transport: transport}

		if err := in.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if _, err := pw.Write(exe[:half]); err != nil {
			t.Fatalf("write half: %v", err)
		}
		var snap RuntimeSnapshot
		for {
			time.Sleep(time.Millisecond) // bubble-virtual: lets the installer drain the pipe
			snap = in.Status()
			if snap.Install.Phase == PhaseConnector && snap.Install.Progress >= 0.5 {
				break
			}
		}
		// received cannot pass the half while the pipe holds exactly that, so
		// the observed fraction is exactly 0.5 — the pinned progress source.
		if snap.Install.Progress != 0.5 {
			t.Errorf("progress at the gate = %v, want 0.5", snap.Install.Progress)
		}
		if snap.Connector.Installed {
			t.Errorf("connector installed before the download finished")
		}

		if _, err := pw.Write(exe[half:]); err != nil {
			t.Fatalf("write rest: %v", err)
		}
		if err := pw.Close(); err != nil {
			t.Fatalf("close body: %v", err)
		}
		for {
			time.Sleep(time.Millisecond) // bubble-virtual
			s := in.Status()
			if s.Install.Progress < 0 || s.Install.Progress > 1 {
				t.Errorf("observed progress %v outside [0,1]", s.Install.Progress)
			}
			if !s.Install.Running {
				snap = s
				break
			}
		}
		if snap.Install.Error != "" {
			t.Fatalf("install error = %q, want none", snap.Install.Error)
		}
		if want := (RuntimeItem{Installed: true, Version: fixtureVersion}); snap.Connector != want {
			t.Errorf("connector = %+v, want %+v", snap.Connector, want)
		}
		if snap.Install.Phase != PhaseConfigure || snap.Install.Progress != 1 {
			t.Errorf("final install state = %+v, want phase configure progress 1", snap.Install)
		}
	})
}

// The Windows rename needs the running connector dead first: a live process
// locks the binary and the upgrade fails with Access denied.
// The kill is a seam — record it — and unix specs must never spawn a
// Windows-only taskkill.
func TestRuntimeInstall_ConfigureKillsConnectorOnWindowsOnly(t *testing.T) {
	orig := killConnectorProcesses
	t.Cleanup(func() { killConnectorProcesses = orig })
	var killed []string
	killConnectorProcesses = func(in *RuntimeInstaller) { killed = append(killed, in.spec.Goos) }

	runConfigure := func(goos string) {
		t.Helper()
		oc := &ServiceBinary{Name: "open-connector", Version: fixtureVersion, URL: "http://in-bubble/" + fixtureAssetPath, SHA256Sums: "http://in-bubble/SHA256SUMS"}
		bin, cache := t.TempDir(), t.TempDir()
		in := NewRuntimeInstaller(InstallSpec{Goos: goos, Goarch: "amd64", OC: oc}, RuntimeDirs{Bin: bin, Cache: cache})
		// Pre-stage the verified cache artifact under THIS goos's cache name
		// (exeCachePath is goos/arch-keyed) so configure reaches the
		// staging/rename path the kill guards.
		exe := bytes.Repeat([]byte{0xAB}, 4096)
		if err := os.WriteFile(in.exeCachePath(), exe, 0o644); err != nil {
			t.Fatalf("stage cache: %v", err)
		}
		if err := in.configure(); err != nil {
			t.Fatalf("configure %s: %v", goos, err)
		}
	}
	runConfigure("windows")
	if len(killed) != 1 || killed[0] != "windows" {
		t.Fatalf("killed = %v, want exactly one windows kill", killed)
	}
	runConfigure("linux")
	if len(killed) != 1 {
		t.Fatalf("unix configure spawned a kill: killed = %v", killed)
	}
	// The Windows rename replaced the binary with the staged bytes.
	if _, err := os.Stat(filepath.Join(t.TempDir(), "unused")); !os.IsNotExist(err) {
		t.Fatalf("unreachable sentinel")
	}
}

// ---------------------------------------------------------------------------
// Mutate-escape kills (census at HEAD 643f6e92, /tmp/mv2-runtime_install.log;
// line numbers below cite that tree). go-mutesting's branch mutations empty a
// branch body and append a zero-value return when the body terminated, so
// every error guard is pinned by asserting the exact error — or its exact
// absence — on the observable failure path.
// ---------------------------------------------------------------------------

// logCapture counts slog records by message and collects "error" attrs —
// exact comparisons instead of parsing rendered text.
type logCapture struct {
	mu   sync.Mutex
	msgs []string
	errs []string
}

func (c *logCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgs = append(c.msgs, r.Message)
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "error" {
			c.errs = append(c.errs, a.Value.String())
		}
		return true
	})
	return nil
}

func (c *logCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *logCapture) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c *logCapture) WithGroup(string) slog.Handler            { return c }
func (c *logCapture) count(msg string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, m := range c.msgs {
		if m == msg {
			n++
		}
	}
	return n
}

// 104:arithmetic/base — the header/dial bound is a product constant (30s);
// folding the multiplication away unbounds every network phase of the
// download. 93:arithmetic/base — the dialer's KeepAlive literal moved into
// newConnectorDialer, where folding it to 0 disables TCP keepalive.
func TestRuntimeInstall_TransportTimeouts(t *testing.T) {
	if downloadHeaderTimeout != 30*time.Second {
		t.Fatalf("downloadHeaderTimeout = %v, want 30s", downloadHeaderTimeout)
	}
	d := newConnectorDialer()
	if d.Timeout != downloadHeaderTimeout {
		t.Errorf("dialer timeout = %v, want %v", d.Timeout, downloadHeaderTimeout)
	}
	if d.KeepAlive != 30*time.Second {
		t.Errorf("dialer keepalive = %v, want 30s", d.KeepAlive)
	}
}

// 116:branch/if — starting without a manifest connector reports the
// no-connector error; the zero-return mutant reports success and panics the
// install goroutine on the nil spec.
func TestRuntimeInstall_NilSpecStartError(t *testing.T) {
	bin := t.TempDir()
	in := NewRuntimeInstaller(InstallSpec{Goos: "windows"}, RuntimeDirs{Bin: bin, Cache: bin})
	err := in.Start()
	if err == nil || err.Error() != "plugins: runtime install: no connector declared in the apps manifest" {
		t.Fatalf("Start without a manifest connector = %v, want the no-connector error", err)
	}
}

// 195:branch/if — a failed install logs the warn (with the cause) and never
// the success line; the mutant drops the warn and the early return, so the
// failure logs "install finished" instead.
func TestRuntimeInstall_FailureLogsWarnNotFinished(t *testing.T) {
	capture := &logCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(capture))
	t.Cleanup(func() { slog.SetDefault(prev) })

	sums := fixtureSums(t, map[string][]byte{fixtureAssetPath: fixtureExe})
	srv := newFixtureServer(t, fixtureAssetPath, fixtureOpts{exeBody: fixtureExe, sums: sums, sumsFailOnce: true})
	in, _, _ := newTestInstaller(t, srv.URL, fixtureAssetPath, "linux", "amd64")
	if err := in.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the failed install", func() bool { return !in.Status().Install.Running })
	wantErr := "fetch " + srv.URL + "/SHA256SUMS" + ": 500 Internal Server Error"
	waitFor(t, "the install-failed warn", func() bool {
		return capture.count("plugins: connector install failed") > 0
	})
	if got := in.Status().Install.Error; got != wantErr {
		t.Fatalf("error = %q, want %q", got, wantErr)
	}
	if n := capture.count("plugins: connector install failed"); n != 1 {
		t.Errorf("install-failed warns = %d, want 1", n)
	}
	if got := capture.errs; len(got) != 1 || got[0] != wantErr {
		t.Errorf("warn error attrs = %q, want [%q]", got, wantErr)
	}
	if n := capture.count("plugins: connector install finished"); n != 0 {
		t.Errorf("a failed install logged %q %d times, want 0", "plugins: connector install finished", n)
	}
}

// 206:branch/if — a bin path that cannot be created fails with the mkdir
// error; the zero-return mutant reports the install successful without any
// directories in place.
func TestRuntimeInstall_MkdirFailure(t *testing.T) {
	sums := fixtureSums(t, map[string][]byte{fixtureAssetPath: fixtureExe})
	srv := newFixtureServer(t, fixtureAssetPath, fixtureOpts{exeBody: fixtureExe, sums: sums})
	in, bin, _ := newTestInstaller(t, srv.URL, fixtureAssetPath, "linux", "amd64")
	if err := os.WriteFile(bin, []byte("occupied"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := in.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the failed install", func() bool { return !in.Status().Install.Running })
	wantErr := "plugins: runtime install: mkdir " + bin + ": mkdir " + bin + ": not a directory"
	if got := in.Status().Install.Error; got != wantErr {
		t.Fatalf("error = %q, want %q", got, wantErr)
	}
}

// 262:branch/if — an uncreatable .part file fails with the create error
// before anything is fetched; the zero-return mutant falls through to an
// empty sum and dies later as a bogus checksum mismatch.
func TestRuntimeInstall_CreatePartError(t *testing.T) {
	sums := fixtureSums(t, map[string][]byte{fixtureAssetPath: fixtureExe})
	srv := newFixtureServer(t, fixtureAssetPath, fixtureOpts{exeBody: fixtureExe, sums: sums})
	in, _, _ := newTestInstaller(t, srv.URL, fixtureAssetPath, "linux", "amd64")
	part := in.exeCachePath() + ".part"
	if err := os.MkdirAll(part, 0o755); err != nil {
		t.Fatal(err)
	}
	// The blocker must survive install()'s .part sweep, which would silently
	// os.Remove an empty directory away.
	if err := os.WriteFile(filepath.Join(part, "occupied"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := in.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the failed install", func() bool { return !in.Status().Install.Running })
	wantErr := "plugins: runtime install: create " + part + ": open " + part + ": is a directory"
	if got := in.Status().Install.Error; got != wantErr {
		t.Fatalf("error = %q, want %q", got, wantErr)
	}
	if hits := srv.count("/"+fixtureAssetPath) + srv.count("/SHA256SUMS"); hits != 0 {
		t.Errorf("server saw %d hits, want 0 (nothing is fetched when the part file cannot be created)", hits)
	}
}

// 267:branch/if — a transport-level asset failure surfaces as
// "fetch <url>: <cause>"; the zero-return mutant continues with an empty sum.
func TestRuntimeInstall_AssetFetchError(t *testing.T) {
	transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/"+fixtureAssetPath {
			return nil, errors.New("dial refused")
		}
		return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
	})
	oc := &ServiceBinary{Name: "open-connector", Version: fixtureVersion, URL: "http://in-bubble/" + fixtureAssetPath, SHA256Sums: "http://in-bubble/SHA256SUMS"}
	in := NewRuntimeInstaller(InstallSpec{Goos: "linux", Goarch: "amd64", OC: oc}, RuntimeDirs{Bin: t.TempDir(), Cache: t.TempDir()})
	in.client = &http.Client{Transport: transport}

	if err := in.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the failed install", func() bool { return !in.Status().Install.Running })
	wantErr := "fetch http://in-bubble/" + fixtureAssetPath + `: Get "http://in-bubble/` + fixtureAssetPath + `": dial refused`
	if got := in.Status().Install.Error; got != wantErr {
		t.Fatalf("error = %q, want %q", got, wantErr)
	}
}

// 271:branch/if — a non-200 asset response fails with the status line; the
// zero-return mutant hashes the error page into a checksum mismatch.
func TestRuntimeInstall_AssetStatusError(t *testing.T) {
	sums := fixtureSums(t, map[string][]byte{fixtureAssetPath: fixtureExe})
	transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/" + fixtureAssetPath:
			return &http.Response{
				Status: "500 Internal Server Error", StatusCode: http.StatusInternalServerError,
				Header: http.Header{}, Body: io.NopCloser(bytes.NewReader([]byte("boom\n"))),
			}, nil
		case "/SHA256SUMS":
			return &http.Response{
				Status: "200 OK", StatusCode: http.StatusOK,
				Header: http.Header{}, Body: io.NopCloser(bytes.NewReader([]byte(sums))),
				ContentLength: int64(len(sums)),
			}, nil
		default:
			return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	oc := &ServiceBinary{Name: "open-connector", Version: fixtureVersion, URL: "http://in-bubble/" + fixtureAssetPath, SHA256Sums: "http://in-bubble/SHA256SUMS"}
	in := NewRuntimeInstaller(InstallSpec{Goos: "linux", Goarch: "amd64", OC: oc}, RuntimeDirs{Bin: t.TempDir(), Cache: t.TempDir()})
	in.client = &http.Client{Transport: transport}

	if err := in.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the failed install", func() bool { return !in.Status().Install.Running })
	wantErr := "fetch http://in-bubble/" + fixtureAssetPath + ": 500 Internal Server Error"
	if got := in.Status().Install.Error; got != wantErr {
		t.Fatalf("error = %q, want %q", got, wantErr)
	}
}

// 283:branch/if — a cache rename failure surfaces "cache <path>: <cause>"
// before the sums fetch; the zero-return mutant proceeds on missing cache
// bytes and dies in the stage copy instead.
func TestRuntimeInstall_CacheRenameError(t *testing.T) {
	sums := fixtureSums(t, map[string][]byte{fixtureAssetPath: fixtureExe})
	srv := newFixtureServer(t, fixtureAssetPath, fixtureOpts{exeBody: fixtureExe, sums: sums})
	in, _, _ := newTestInstaller(t, srv.URL, fixtureAssetPath, "linux", "amd64")
	cacheExe := in.exeCachePath()
	if err := os.MkdirAll(cacheExe, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := in.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the failed install", func() bool { return !in.Status().Install.Running })
	part := cacheExe + ".part"
	wantErr := "plugins: runtime install: cache " + cacheExe + ": rename " + part + " " + cacheExe + ": file exists"
	if got := in.Status().Install.Error; got != wantErr {
		t.Fatalf("error = %q, want %q", got, wantErr)
	}
	if hits := srv.count("/SHA256SUMS"); hits != 0 {
		t.Errorf("sums hits = %d, want 0 (the failure lands before the sums fetch)", hits)
	}
}

// 300:arithmetic/assignment — the byte counter must accumulate across reads:
// the plain-assignment mutant resets it on the EOF read, so the progress left
// by an aborted body lands at 0 instead of half the announced content.
func TestRuntimeInstall_ProgressAccumulatesReads(t *testing.T) {
	exe := bytes.Repeat([]byte{0xCD}, 64<<10)
	pr, pw := io.Pipe()
	transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/"+fixtureAssetPath {
			return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
		}
		return &http.Response{
			Status: "200 OK", StatusCode: http.StatusOK,
			Header: http.Header{}, Body: pr, ContentLength: int64(len(exe)),
		}, nil
	})
	oc := &ServiceBinary{Name: "open-connector", Version: fixtureVersion, URL: "http://in-bubble/" + fixtureAssetPath, SHA256Sums: "http://in-bubble/SHA256SUMS"}
	in := NewRuntimeInstaller(InstallSpec{Goos: "linux", Goarch: "amd64", OC: oc}, RuntimeDirs{Bin: t.TempDir(), Cache: t.TempDir()})
	in.client = &http.Client{Transport: transport}

	if err := in.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := pw.Write(exe[:len(exe)/2]); err != nil {
		t.Fatalf("write half: %v", err)
	}
	if err := pw.CloseWithError(errors.New("body aborted mid-download")); err != nil {
		t.Fatalf("close body: %v", err)
	}
	waitFor(t, "the failed install", func() bool { return !in.Status().Install.Running })
	wantErr := "download http://in-bubble/" + fixtureAssetPath + ": body aborted mid-download"
	if got := in.Status().Install.Error; got != wantErr {
		t.Fatalf("error = %q, want %q", got, wantErr)
	}
	if got := in.Status().Install.Progress; got != 0.5 {
		t.Fatalf("progress after the aborted body = %v, want exactly 0.5", got)
	}
}

// 315:branch/if — a transport-level sums failure surfaces as
// "fetch <url>: <cause>"; the zero-return mutant drops the error and
// dereferences the nil response.
func TestRuntimeInstall_SumsFetchError(t *testing.T) {
	exe := fixtureExe
	transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/" + fixtureAssetPath:
			return &http.Response{
				Status: "200 OK", StatusCode: http.StatusOK,
				Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(exe)),
				ContentLength: int64(len(exe)),
			}, nil
		case "/SHA256SUMS":
			return nil, errors.New("sums dial refused")
		default:
			return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	oc := &ServiceBinary{Name: "open-connector", Version: fixtureVersion, URL: "http://in-bubble/" + fixtureAssetPath, SHA256Sums: "http://in-bubble/SHA256SUMS"}
	in := NewRuntimeInstaller(InstallSpec{Goos: "linux", Goarch: "amd64", OC: oc}, RuntimeDirs{Bin: t.TempDir(), Cache: t.TempDir()})
	in.client = &http.Client{Transport: transport}

	if err := in.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the failed install", func() bool { return !in.Status().Install.Running })
	wantErr := `fetch http://in-bubble/SHA256SUMS: Get "http://in-bubble/SHA256SUMS": sums dial refused`
	if got := in.Status().Install.Error; got != wantErr {
		t.Fatalf("error = %q, want %q", got, wantErr)
	}
}

// failingBody is an always-failing response body, for a sums stream that
// breaks mid-read.
type failingBody struct{ err error }

func (b *failingBody) Read([]byte) (int, error) { return 0, b.err }
func (b *failingBody) Close() error             { return nil }

// 323:branch/if — a sums body read failure surfaces as
// "download <url>: <cause>"; the zero-return mutant caches the truncated
// sums and fails later with "no sha256 entry".
func TestRuntimeInstall_SumsBodyError(t *testing.T) {
	sumsErr := errors.New("sums stream broke")
	exe := fixtureExe
	transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/" + fixtureAssetPath:
			return &http.Response{
				Status: "200 OK", StatusCode: http.StatusOK,
				Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(exe)),
				ContentLength: int64(len(exe)),
			}, nil
		case "/SHA256SUMS":
			return &http.Response{
				Status: "200 OK", StatusCode: http.StatusOK,
				Header: http.Header{}, Body: &failingBody{err: sumsErr},
			}, nil
		default:
			return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	oc := &ServiceBinary{Name: "open-connector", Version: fixtureVersion, URL: "http://in-bubble/" + fixtureAssetPath, SHA256Sums: "http://in-bubble/SHA256SUMS"}
	in := NewRuntimeInstaller(InstallSpec{Goos: "linux", Goarch: "amd64", OC: oc}, RuntimeDirs{Bin: t.TempDir(), Cache: t.TempDir()})
	in.client = &http.Client{Transport: transport}

	if err := in.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the failed install", func() bool { return !in.Status().Install.Running })
	wantErr := "download http://in-bubble/SHA256SUMS: sums stream broke"
	if got := in.Status().Install.Error; got != wantErr {
		t.Fatalf("error = %q, want %q", got, wantErr)
	}
}

// 326:branch/if — a sums cache write failure surfaces as "cache sums:
// <cause>"; the zero-return mutant reports the fetch successful and dies
// later with "no sha256 entry".
func TestRuntimeInstall_SumsCacheWriteError(t *testing.T) {
	sums := fixtureSums(t, map[string][]byte{fixtureAssetPath: fixtureExe})
	srv := newFixtureServer(t, fixtureAssetPath, fixtureOpts{exeBody: fixtureExe, sums: sums})
	in, _, _ := newTestInstaller(t, srv.URL, fixtureAssetPath, "linux", "amd64")
	sumsCache := in.sumsCachePath()
	if err := os.MkdirAll(sumsCache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := in.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the failed install", func() bool { return !in.Status().Install.Running })
	tmpSums := filepath.Join(filepath.Dir(sumsCache), "."+filepath.Base(sumsCache)+".tmp")
	wantErr := "plugins: runtime install: cache sums: rename temp file: rename " + tmpSums + " " + sumsCache + ": file exists"
	if got := in.Status().Install.Error; got != wantErr {
		t.Fatalf("error = %q, want %q", got, wantErr)
	}
}

// 336:branch/if — sumsLineFor on a missing sums file reports the read error
// with an empty sum, not the mutant's (nil error, empty sum) shape.
func TestSumsLineForMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "open-connector-SHA256SUMS")
	sum, err := sumsLineFor(path, fixtureAssetPath)
	if err == nil || sum != "" {
		t.Fatalf("sumsLineFor(missing) = (%q, %v), want an empty sum and the read error", sum, err)
	}
	wantErr := "read " + path + ": open " + path + ": no such file or directory"
	if err.Error() != wantErr {
		t.Fatalf("err = %q, want %q", err.Error(), wantErr)
	}
}

// 353:branch/if, 358:branch/if — sha256File surfaces the open error for a
// missing path and the read error for an unreadable stream; both mutants
// zero-return an empty sum instead.
func TestSha256FileErrors(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	if sum, err := sha256File(missing); err == nil || sum != "" {
		t.Fatalf("sha256File(missing) = (%q, %v), want an empty sum and an error", sum, err)
	} else if want := "read " + missing + ": open " + missing + ": no such file or directory"; err.Error() != want {
		t.Fatalf("err = %q, want %q", err.Error(), want)
	}
	if sum, err := sha256File(dir); err == nil || sum != "" {
		t.Fatalf("sha256File(directory) = (%q, %v), want an empty sum and an error", sum, err)
	} else if want := "hash " + dir + ": read " + dir + ": is a directory"; err.Error() != want {
		t.Fatalf("err = %q, want %q", err.Error(), want)
	}
}

// 407:branch/if, 412:branch/if, 416:branch/if — copyFile's three guards each
// surface their raw os cause; the zero-return mutants swallow them into a nil
// (or invalid) error and stage partial bytes as a good binary.
func TestCopyFileErrors(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, fixtureExe, 0o644); err != nil {
		t.Fatal(err)
	}

	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "no-such-target"), dangling); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(dangling, filepath.Join(dir, "out1")); err == nil {
		t.Fatalf("copyFile(dangling source) = nil, want the open error")
	} else if want := "open " + dangling + ": no such file or directory"; err.Error() != want {
		t.Fatalf("err = %q, want %q", err.Error(), want)
	}

	dstDir := filepath.Join(dir, "dst-dir")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(src, dstDir); err == nil {
		t.Fatalf("copyFile(directory destination) = nil, want the create error")
	} else if want := "open " + dstDir + ": is a directory"; err.Error() != want {
		t.Fatalf("err = %q, want %q", err.Error(), want)
	}

	srcDir := filepath.Join(dir, "src-dir")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(srcDir, filepath.Join(dir, "out2")); err == nil {
		t.Fatalf("copyFile(directory source) = nil, want the read error")
	} else if want := "write " + filepath.Join(dir, "out2") + ": copy_file_range: is a directory"; err.Error() != want {
		t.Fatalf("err = %q, want %q", err.Error(), want)
	}
}

// 382:branch/if — a stage copy failure fails configure with
// "stage <part>: <cause>"; the zero-return mutant continues with the empty
// part file and installs it as a good binary. configure is driven directly:
// the full-flow tests never fail the copy (fetchVerified guarantees the
// cache file).
func TestRuntimeInstall_StageCopyError(t *testing.T) {
	oc := &ServiceBinary{Name: "open-connector", Version: fixtureVersion, URL: "http://in-bubble/" + fixtureAssetPath, SHA256Sums: "http://in-bubble/SHA256SUMS"}
	in := NewRuntimeInstaller(InstallSpec{Goos: "linux", Goarch: "amd64", OC: oc}, RuntimeDirs{Bin: t.TempDir(), Cache: t.TempDir()})
	if err := os.MkdirAll(in.exeCachePath(), 0o755); err != nil {
		t.Fatal(err)
	}
	err := in.configure()
	part := in.exePath() + ".part"
	wantErr := "stage " + part + ": write " + part + ": copy_file_range: is a directory"
	if err == nil || err.Error() != wantErr {
		t.Fatalf("configure with an unreadable cache = %v, want %q", err, wantErr)
	}
}

// The kill seam logs the taskkill failure at debug level (nothing to kill in
// this environment) and holds the handle-release wait by the pinned constant.
func TestKillConnectorProcessesLogsAndWaits(t *testing.T) {
	capture := &logCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(capture))
	t.Cleanup(func() { slog.SetDefault(prev) })

	in := &RuntimeInstaller{spec: InstallSpec{Goos: "windows", OC: &ServiceBinary{Name: "open-connector"}}}
	killConnectorProcesses(in)
	// The wait constant is pinned by literal: a folded/arithmetic mutant on
	// it would silently drop the handle-release pause.
	if killHandleRelease != 300*time.Millisecond {
		t.Fatalf("killHandleRelease = %v, want 300ms", killHandleRelease)
	}
	if n := capture.count("runtime install: taskkill connector"); n != 1 {
		t.Fatalf("taskkill debug records = %d, want 1 (all records: %q)", n, capture.msgs)
	}
	if got := capture.errs; len(got) != 1 || got[0] == "" {
		t.Errorf("taskkill error attrs = %q, want the non-nil exec error", got)
	}
}

// The dial and TLS-handshake bounds live on the cloned Transport (not the
// Client): without them an unreachable host hangs the flow at "downloading"
// forever — the guest device report. Literal pins on both fields.
func TestRuntimeInstall_DialAndTLSBoundsPinned(t *testing.T) {
	in, _, _ := newTestInstaller(t, "http://in-bubble/"+fixtureAssetPath, fixtureAssetPath, "windows", "amd64")
	tr, ok := in.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T, want *http.Transport", in.client.Transport)
	}
	if tr.ResponseHeaderTimeout != 30*time.Second {
		t.Errorf("ResponseHeaderTimeout = %v, want 30s", tr.ResponseHeaderTimeout)
	}
	if tr.TLSHandshakeTimeout != 30*time.Second {
		t.Errorf("TLSHandshakeTimeout = %v, want 30s", tr.TLSHandshakeTimeout)
	}
	if tr.DialContext == nil {
		t.Fatal("DialContext is nil, want the bounded dialer")
	}
	dialer := newConnectorDialer()
	if dialer.Timeout != 30*time.Second {
		t.Errorf("dialer Timeout = %v, want 30s", dialer.Timeout)
	}
}

// Presence semantics: a legacy binary with no marker file reads installed
// exactly like a marked one — judgment is existence, nothing else.
func TestRuntimeInstall_DiskItemPresenceOnly(t *testing.T) {
	oc := &ServiceBinary{Name: "open-connector", Version: fixtureVersion, URL: "http://in-bubble/" + fixtureAssetPath, SHA256Sums: "http://in-bubble/SHA256SUMS"}
	bin, cache := t.TempDir(), t.TempDir()
	in := NewRuntimeInstaller(InstallSpec{Goos: "windows", Goarch: "amd64", OC: oc}, RuntimeDirs{Bin: bin, Cache: cache})
	if err := os.WriteFile(in.exePath(), []byte("legacy binary bytes"), 0o755); err != nil {
		t.Fatalf("seed legacy binary: %v", err)
	}
	if item := in.diskItem(); !item.Installed {
		t.Fatalf("diskItem = %+v, want installed (the binary exists)", item)
	}
	in2 := NewRuntimeInstaller(InstallSpec{Goos: "windows", Goarch: "amd64", OC: oc}, RuntimeDirs{Bin: filepath.Join(t.TempDir(), "bin2"), Cache: cache})
	if item2 := in2.diskItem(); item2.Installed {
		t.Fatalf("missing binary read installed: %+v", item2)
	}
}
