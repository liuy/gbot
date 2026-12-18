package plugins

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/liuy/gbot/pkg/utils"
)

// RuntimePhase labels the installer's two progress phases: connector is the
// download (real byte progress), configure the brief local install that
// follows it.
type RuntimePhase string

const (
	PhaseConnector RuntimePhase = "connector"
	PhaseConfigure RuntimePhase = "configure"
)

// RuntimeItem is one connector's disk state as the settings wire reports it.
type RuntimeItem struct {
	Installed bool   `json:"installed"`
	Version   string `json:"version"`
}

// RuntimeInstallState is the installer's live progress snapshot.
type RuntimeInstallState struct {
	Running  bool         `json:"running"`
	Phase    RuntimePhase `json:"phase"`
	Progress float64      `json:"progress"`
	Error    string       `json:"error"`
}

// RuntimeSnapshot is the GET /api/plugins/apps/runtimes payload.
type RuntimeSnapshot struct {
	Connector RuntimeItem         `json:"connector"`
	Install   RuntimeInstallState `json:"install"`
}

// RuntimeDirs holds where the installer puts things; production passes
// binDir() and filepath.Join(CacheDir(), "package") — the packaging cache dir.
type RuntimeDirs struct {
	Bin   string
	Cache string
}

var (
	ErrInstallRunning     = errors.New("plugins: runtime install already running")
	ErrConnectorInstalled = errors.New("plugins: connector already installed")
)

// InstallSpec describes what to install: the manifest-declared Open Connector
// binary expanded for one target platform.
type InstallSpec struct {
	Goos, Goarch string
	OC           *ServiceBinary
}

// RuntimeInstaller installs the connector into RuntimeDirs.Bin. Progress is
// daemon-owned state: the settings page polls Status() through a page reload
// and the flow keeps running — a 251 MB download must not die with the tab
// that started it, so the goroutine runs on context.Background().
type RuntimeInstaller struct {
	spec   InstallSpec
	dirs   RuntimeDirs
	client *http.Client

	mu    sync.Mutex
	state RuntimeInstallState
}

// NewRuntimeInstaller builds an installer for one manifest binary.
func NewRuntimeInstaller(spec InstallSpec, dirs RuntimeDirs) *RuntimeInstaller {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = downloadHeaderTimeout
	tr.DialContext = newConnectorDialer().DialContext
	tr.TLSHandshakeTimeout = downloadHeaderTimeout
	return &RuntimeInstaller{
		spec:   spec,
		dirs:   dirs,
		client: &http.Client{Transport: tr},
	}
}

// newConnectorDialer bounds the dial/TLS phase: ResponseHeaderTimeout does
// not cover it, and an unreachable host would hang the flow at "downloading"
// forever.
func newConnectorDialer() *net.Dialer {
	return &net.Dialer{Timeout: downloadHeaderTimeout, KeepAlive: 30 * time.Second}
}

// downloadHeaderTimeout bounds only the response-header wait — no overall
// deadline, because 251 MB on a slow link takes however long it takes.
const downloadHeaderTimeout = 30 * time.Second

// Start launches the install goroutine. It refuses re-entry while one is in
// flight and refuses to re-install when the binary already exists.
func (in *RuntimeInstaller) Start() error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.state.Running {
		return ErrInstallRunning
	}
	if in.spec.OC == nil {
		return errors.New("plugins: runtime install: no connector declared in the apps manifest")
	}
	if item := in.diskItem(); item.Installed {
		return ErrConnectorInstalled
	}
	in.state = RuntimeInstallState{Running: true, Phase: PhaseConnector}
	slog.Info("plugins: connector install started", "name", in.spec.OC.Name, "version", in.spec.OC.Version)
	go in.run()
	return nil
}

// Status is the live snapshot: the installer's last recorded state plus the
// connector's disk-derived state, so a page that (re)opens mid-install sees
// the running bar and one that opens after success sees the toggle state.
func (in *RuntimeInstaller) Status() RuntimeSnapshot {
	in.mu.Lock()
	st := in.state
	in.mu.Unlock()
	return RuntimeSnapshot{Connector: in.diskItem(), Install: st}
}

// SnapshotFromDisk is Status without the installer state — the never-started
// answer: everything derives from what is on disk right now.
func (in *RuntimeInstaller) SnapshotFromDisk() RuntimeSnapshot {
	return RuntimeSnapshot{Connector: in.diskItem()}
}

// diskItem collapses "installed" to the connector only: the binary exists,
// period. No version markers — a single-user, single-release deployment
// needs presence, and existence is the one fact that cannot lie. While a
// flow is running the caller uses the live snapshot, so this never races
// the installer's staging.
func (in *RuntimeInstaller) diskItem() RuntimeItem {
	if in.spec.OC == nil {
		return RuntimeItem{}
	}
	if _, err := os.Stat(in.exePath()); err != nil {
		return RuntimeItem{}
	}
	return RuntimeItem{Installed: true, Version: in.spec.OC.Version}
}

func (in *RuntimeInstaller) exePath() string {
	return filepath.Join(in.dirs.Bin, exeName(in.spec.OC.Name, in.spec.Goos))
}

// exeCachePath reuses the packaging script's cache name (<name>-<goos>-<arch>
// under the package cache), so a connector already fetched for packaging is
// not downloaded again.
func (in *RuntimeInstaller) exeCachePath() string {
	return filepath.Join(in.dirs.Cache,
		fmt.Sprintf("%s-%s-%s%s", in.spec.OC.Name, in.spec.Goos, assetArch(in.spec.Goarch), exeSuffix(in.spec.Goos)))
}

func (in *RuntimeInstaller) sumsCachePath() string {
	return filepath.Join(in.dirs.Cache, in.spec.OC.Name+"-SHA256SUMS")
}

func (in *RuntimeInstaller) run() {
	err := in.install()
	in.mu.Lock()
	in.state.Running = false
	if err != nil {
		in.state.Error = err.Error()
	} else {
		in.state.Progress = 1
	}
	in.mu.Unlock()
	in.removeParts()
	if err != nil {
		slog.Warn("plugins: connector install failed", "error", err)
		return
	}
	slog.Info("plugins: connector install finished", "version", in.spec.OC.Version)
}

// install runs the whole flow: sweep crash leftovers → download (cache-aware)
// → verify against SHA256SUMS → stage into Bin.
func (in *RuntimeInstaller) install() error {
	for _, dir := range []string{in.dirs.Bin, in.dirs.Cache} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("plugins: runtime install: mkdir %s: %w", dir, err)
		}
	}
	in.sweepParts()
	asset := expandAssetURL(in.spec.OC.URL, in.spec.Goos, in.spec.Goarch)
	sum, err := in.fetchVerified(asset)
	if err != nil {
		return err
	}
	if err := in.configure(); err != nil {
		return err
	}
	slog.Debug("plugins: connector verified", "sha256", sum)
	return nil
}

// fetchVerified fetches the asset into the cache (skipped on a cache hit) and
// the sums file, then matches the asset's line in sha256sum format — the Go
// port of make install-plugin's awk selector. A checksum failure removes the
// cached bytes and a sums file without the asset's entry removes itself: they
// are unusable and a retry must refetch, or the cache hit would fail
// verification again forever.
func (in *RuntimeInstaller) fetchVerified(asset string) (string, error) {
	sum, err := in.fetchExe(asset)
	if err != nil {
		return "", err
	}
	if err := in.fetchSums(in.spec.OC.SHA256Sums); err != nil {
		return "", err
	}
	want, err := sumsLineFor(in.sumsCachePath(), filepath.Base(asset))
	if err != nil {
		// A cached sums file without this asset's entry fails every retry
		// the same way; drop it so the retry refetches the sums (the verified
		// bytes stay cached, so the retry still skips the 251 MB download).
		_ = os.Remove(in.sumsCachePath())
		return "", err
	}
	if sum != want {
		_ = os.Remove(in.exeCachePath())
		return "", fmt.Errorf("connector checksum mismatch for %s: want %s, got %s", filepath.Base(asset), want, sum)
	}
	return sum, nil
}

// fetchExe streams the asset into <cache>.part, hashing and reporting byte
// progress as it goes, then renames it onto the cache file. A cache hit
// hashes the cached bytes instead — the checksum still gates the install.
func (in *RuntimeInstaller) fetchExe(asset string) (string, error) {
	cachePath := in.exeCachePath()
	if info, err := os.Stat(cachePath); err == nil && info.Mode().IsRegular() {
		return sha256File(cachePath)
	}
	part := cachePath + ".part"
	f, err := os.Create(part)
	if err != nil {
		return "", fmt.Errorf("plugins: runtime install: create %s: %w", part, err)
	}
	defer f.Close()
	resp, err := in.client.Get(asset)
	if err != nil {
		return "", fmt.Errorf("fetch %s: %w", asset, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch %s: %s", asset, resp.Status)
	}
	hasher := sha256.New()
	counted := &progressBody{r: resp.Body, total: resp.ContentLength, on: in.setProgress}
	buf := make([]byte, 64<<10)
	if _, err := io.CopyBuffer(f, io.TeeReader(counted, hasher), buf); err != nil {
		return "", fmt.Errorf("download %s: %w", asset, err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("plugins: runtime install: write %s: %w", part, err)
	}
	if err := os.Rename(part, cachePath); err != nil {
		return "", fmt.Errorf("plugins: runtime install: cache %s: %w", cachePath, err)
	}
	in.setProgress(1)
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// progressBody counts streamed bytes and reports received/total — real byte
// progress from the response header, not a staged ramp.
type progressBody struct {
	r        io.Reader
	total    int64
	on       func(float64)
	received int64
}

func (p *progressBody) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.received += int64(n)
	if p.on != nil && p.total > 0 {
		p.on(float64(p.received) / float64(p.total))
	}
	return n, err
}

// fetchSums fills the sums cache once; the file covers every platform of the
// pinned release, so the cache name needs no goos/arch.
func (in *RuntimeInstaller) fetchSums(sumsURL string) error {
	if info, err := os.Stat(in.sumsCachePath()); err == nil && info.Mode().IsRegular() {
		return nil
	}
	resp, err := in.client.Get(sumsURL)
	if err != nil {
		return fmt.Errorf("fetch %s: %w", sumsURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch %s: %s", sumsURL, resp.Status)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("download %s: %w", sumsURL, err)
	}
	if err := utils.AtomicWriteFile(in.sumsCachePath(), data, 0o644); err != nil {
		return fmt.Errorf("plugins: runtime install: cache sums: %w", err)
	}
	return nil
}

// sumsLineFor returns the hash of the line naming asset, or an error when the
// sums file has no entry for it — an empty match must not install unverified.
func sumsLineFor(sumsPath, asset string) (string, error) {
	f, err := os.Open(sumsPath)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", sumsPath, err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == asset {
			return fields[0], nil
		}
	}
	return "", fmt.Errorf("no sha256 entry for %s in %s", asset, sumsPath)
}

// sha256File hashes a file streaming — the cache-hit verification path.
func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, make([]byte, 64<<10)); err != nil {
		return "", fmt.Errorf("hash %s: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// configure stages the verified bytes into Bin: copy → chmod → rename → stat
// sanity. The rename is atomic, so a crash mid-flow leaves either the old
// binary or the complete new one — a retry starts over either way.
func (in *RuntimeInstaller) configure() error {
	in.mu.Lock()
	in.state.Phase = PhaseConfigure
	in.mu.Unlock()
	exe := in.exePath()
	part := exe + ".part"
	cachePath := in.exeCachePath()
	// A running connector locks the binary on Windows: the rename below
	// fails with Access denied. Kill best-effort before staging; the
	// daemon's service reconcile starts the new binary when Apps is
	// enabled. POSIX has no such lock — windows-only.
	if in.spec.Goos == "windows" {
		killConnectorProcesses(in)
	}
	if err := copyFile(cachePath, part); err != nil {
		return fmt.Errorf("stage %s: %w", part, err)
	}
	in.setProgress(0.25)
	if err := os.Chmod(part, 0o755); err != nil {
		return fmt.Errorf("chmod %s: %w", part, err)
	}
	in.setProgress(0.5)
	if err := os.Rename(part, exe); err != nil {
		return fmt.Errorf("install %s: %w", exe, err)
	}
	in.setProgress(0.75)
	info, err := os.Stat(exe)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("verify %s: %v", exe, err)
	}
	in.setProgress(1)
	return nil
}

func copyFile(src, dst string) error {
	inF, err := os.Open(src)
	if err != nil {
		return err
	}
	defer inF.Close()
	outF, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, err = io.CopyBuffer(outF, inF, make([]byte, 64<<10))
	if err != nil {
		_ = outF.Close()
		return err
	}
	return outF.Close()
}

// sweepParts clears .part files a killed daemon left in Bin and Cache, so the
// first retry starts clean; removeParts is the failure-path counterpart.
func (in *RuntimeInstaller) sweepParts() {
	for _, dir := range []string{in.dirs.Bin, in.dirs.Cache} {
		leftovers, _ := filepath.Glob(filepath.Join(dir, "*.part"))
		for _, p := range leftovers {
			_ = os.Remove(p)
		}
	}
}

// killConnectorProcesses terminates a running connector so the Windows
// rename can replace its locked binary. POSIX has no such lock; the guard
// keeps unix installs free of a pointless taskkill. Seam variable so tests
// can record the call without spawning real processes.
var killConnectorProcesses = func(in *RuntimeInstaller) {
	if err := exec.Command("taskkill", "/F", "/IM", exeName(in.spec.OC.Name, in.spec.Goos)).Run(); err != nil {
		// Nothing to kill, or the kill lost a race with an exit — both fine:
		// the rename retry is the real gate.
		slog.Debug("runtime install: taskkill connector", "error", err)
	}
	killHandleReleaseWait()
}

// killHandleReleaseWait lets Windows release the dead process's file
// handles before the rename. A seam so tests pin the constant without
// sleeping through it.
const killHandleRelease = 300 * time.Millisecond

var killHandleReleaseWait = func() { time.Sleep(killHandleRelease) }

func (in *RuntimeInstaller) removeParts() {
	if in.spec.OC == nil {
		return
	}
	_ = os.Remove(in.exePath() + ".part")
	_ = os.Remove(in.exeCachePath() + ".part")
}

func (in *RuntimeInstaller) setProgress(p float64) {
	in.mu.Lock()
	in.state.Progress = p
	in.mu.Unlock()
}
