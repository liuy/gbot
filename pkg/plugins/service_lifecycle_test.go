package plugins

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The whole chain on a real process: manifest → downloader (httptest) →
// spawn → health → state.json → console proxy, then the hot path (the same
// process stays, nothing is rewritten) and a crash (the next reconcile
// respawns from the cache).
func TestServiceLifecycle_ColdStart_HotPath_Recovery(t *testing.T) {
	mgr, rec, _, piece, statePath := newServiceFixture(t, "")
	if got := rec.states(); len(got) != 0 {
		t.Fatalf("frames before the first reconcile = %v, want none", got)
	}
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady}) {
		t.Fatalf("frames = %v, want a cold start", got)
	}
	if frame := rec.list()[0]; frame.st.ID != "oc" {
		t.Errorf("downloading frame ID = %q, want oc", frame.st.ID)
	}
	ready := requireReady(t, mgr)
	if ready.ID != "oc" {
		t.Errorf("ready frame ID = %q, want oc", ready.ID)
	}
	if got, want := ready.Env["OOMOL_CONNECT_DATA_DIR"], filepath.Join(mgr.dataDir("apps"), "oc-data"); got != want {
		t.Errorf("ready frame env DATA_DIR = %q, want %q", got, want)
	}
	if mode := filePerm(t, filepath.Join(mgr.dataDir("apps"), "oc-data")); mode != 0o700 {
		t.Errorf("data dir mode = %o, want 700", mode)
	}
	pid, port, env := helperState(t, statePath)
	if port != ready.HostPort {
		t.Errorf("helper port = %d, State().HostPort = %d", port, ready.HostPort)
	}
	if env["PORT"] != strconv.Itoa(port) {
		t.Errorf("env PORT = %q, want the port the daemon picked", env["PORT"])
	}
	if env["HOST"] != "127.0.0.1" {
		t.Errorf("env HOST = %q, want 127.0.0.1", env["HOST"])
	}
	adminToken := strings.TrimSpace(string(readBytes(t, secretPath(mgr.dataDir("apps"), "adminToken"))))
	if env["OOMOL_CONNECT_ADMIN_TOKEN"] != adminToken {
		t.Errorf("env ADMIN_TOKEN = %q, want the generated secret %q", env["OOMOL_CONNECT_ADMIN_TOKEN"], adminToken)
	}
	if want := "http://127.0.0.1:" + strconv.Itoa(ready.ProxyPort); env["OOMOL_CONNECT_ORIGIN"] != want {
		t.Errorf("env ORIGIN = %q, want %q", env["OOMOL_CONNECT_ORIGIN"], want)
	}
	wantData := filepath.Join(mgr.dataDir("apps"), "oc-data")
	if env["OOMOL_CONNECT_DATA_DIR"] != wantData {
		t.Errorf("env DATA_DIR = %q, want %q", env["OOMOL_CONNECT_DATA_DIR"], wantData)
	}
	if fi, err := os.Stat(wantData); err != nil || !fi.IsDir() {
		t.Errorf("data dir %s: %v, %v; want an existing directory", wantData, fi, err)
	}
	st, err := readServiceState(mgr.dataDir("apps"), "oc")
	if err != nil {
		t.Fatalf("readServiceState: %v", err)
	}
	if st.HostPort != port || st.ProxyPort != ready.ProxyPort || st.DataDir != wantData {
		t.Errorf("state.json = %+v, want hostPort %d proxyPort %d dataDir %q", st, port, ready.ProxyPort, wantData)
	}
	stateJSON := serviceStatePath(mgr.dataDir("apps"), "oc")
	if got := string(readBytes(t, stateJSON)); !strings.HasPrefix(got, `{"hostPort":`+strconv.Itoa(port)+`,"proxyPort":`+strconv.Itoa(ready.ProxyPort)+`,"dataDir":`) {
		t.Errorf("state.json = %s, want the three fields in order", got)
	}
	log := string(readBytes(t, filepath.Join(mgr.dataDir("apps"), "services", "oc", "service.log")))
	if !strings.Contains(log, "fakesvc listening on "+strconv.Itoa(port)+"\n") {
		t.Errorf("service.log = %q, want the helper's startup line", log)
	}
	resp, body := proxyGet(t, ready.ProxyPort, "/api/connections", nil)
	if resp.StatusCode != http.StatusOK || body != "[]" {
		t.Errorf("GET /api/connections via the proxy = %d %q, want 200 []", resp.StatusCode, body)
	}
	resp, body = proxyGet(t, ready.ProxyPort, "/echo-auth", map[string]string{"Authorization": "Bearer evil"})
	if resp.StatusCode != http.StatusOK || body != "Bearer "+adminToken {
		t.Errorf("GET /echo-auth via the proxy = %d %q, want the upstream to see Bearer %s", resp.StatusCode, body, adminToken)
	}

	// Hot path: the same process stays, nothing is downloaded or rewritten.
	stateBefore := readBytes(t, stateJSON)
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady}) {
		t.Errorf("frames after the hot path = %v, want unchanged", got)
	}
	if pid2, _, _ := helperState(t, statePath); pid2 != pid {
		t.Errorf("helper pid %d -> %d, want the same process", pid, pid2)
	}
	if got := readBytes(t, stateJSON); string(got) != string(stateBefore) {
		t.Errorf("state.json changed on the hot path")
	}

	// Recovery: the process dies on its own, the card says so, the next
	// reconcile respawns from the cache.
	killTestService(t, pid)
	waitFor(t, "the crashed frame", func() bool {
		frames := rec.list()
		if len(frames) == 0 {
			return false
		}
		return frames[len(frames)-1].st.State == stateCrashed
	})
	if want := "exited: " + killedStatus + "; fakesvc listening on " + strconv.Itoa(port) + "\n"; rec.lastError(t) != want {
		t.Errorf("crashed Error = %q, want %q", rec.lastError(t), want)
	}
	if frame := rec.list()[len(rec.list())-1]; frame.st.ID != "oc" {
		t.Errorf("crashed frame ID = %q, want oc", frame.st.ID)
	}
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile after the crash: %v", err)
	}
	requireReady(t, mgr)
	pid3, _, _ := helperState(t, statePath)
	if pid3 == pid {
		t.Errorf("helper pid still %d, want a respawn", pid)
	}
}

// A new daemon finds the binary and the data dir on disk: no download, the
// same data dir, the secrets untouched.
func TestServiceLifecycle_RestartFromDisk(t *testing.T) {
	mgr, rec, lis, piece, statePath := newServiceFixture(t, "")
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	first := requireReady(t, mgr)
	_, port, _ := helperState(t, statePath)
	adminPath := secretPath(mgr.dataDir("apps"), "adminToken")
	secretsBefore := readBytes(t, adminPath)
	mgr.Close()
	portRefused(t, port)

	m2 := NewServiceManager(OSCommandRunner(), mgr.opts)
	m2.OnState(rec.onState)
	m2.listenFn = lis.listen
	t.Cleanup(m2.Close)
	if err := m2.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile on the new Manager: %v", err)
	}
	ready := requireReady(t, m2)
	if got := rec.states(); len(got) != 4 || !reflect.DeepEqual(got[2:], []string{stateStarting, stateReady}) {
		t.Errorf("frames = %v, want the new Manager's [starting ready] after the first cold start", got)
	}
	st, err := readServiceState(m2.dataDir("apps"), "oc")
	if err != nil {
		t.Fatalf("readServiceState: %v", err)
	}
	if want := filepath.Join(m2.dataDir("apps"), "oc-data"); st.DataDir != want {
		t.Errorf("dataDir = %q, want %q", st.DataDir, want)
	}
	if ready.ProxyPort != first.ProxyPort {
		t.Errorf("ProxyPort = %d, want the persisted %d reused", ready.ProxyPort, first.ProxyPort)
	}
	if got := readBytes(t, adminPath); string(got) != string(secretsBefore) {
		t.Errorf("adminToken changed across the restart")
	}
}

// One subtest per failure cause; every Error is asserted exactly.
func TestServiceLifecycle_Failures(t *testing.T) {
	ctx := context.Background()

	t.Run("exit", func(t *testing.T) {
		mgr, rec, _, piece, statePath := newServiceFixture(t, "exit")
		err := mgr.Reconcile(ctx, piece)
		const want = "exited: exit status 1; boom\n"
		if err == nil || err.Error() != want {
			t.Fatalf("Reconcile = %v, want %q", err, want)
		}
		if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateCrashed}) {
			t.Errorf("frames = %v, want [starting crashed]", got)
		}
		if got := rec.lastError(t); got != want {
			t.Errorf("crashed Error = %q, want %q", got, want)
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Errorf("state file err = %v, want not-exist", err)
		}
	})

	t.Run("hang", func(t *testing.T) {
		mgr, rec, _, piece, statePath := newServiceFixture(t, "hang")
		setTimer(t, &serviceStartTimeout, 300*time.Millisecond) // REAL-TIME: the startup timeout under test
		err := mgr.Reconcile(ctx, piece)
		const want = "not healthy after 300ms: "
		if err == nil || err.Error() != want {
			t.Fatalf("Reconcile = %v, want %q", err, want)
		}
		if got := rec.lastError(t); got != want {
			t.Errorf("crashed Error = %q, want %q", got, want)
		}
		mgr.mu.Lock()
		proc := mgr.managed["apps"].services["oc"].proc
		mgr.mu.Unlock()
		if proc != nil {
			t.Errorf("svc.proc = %+v, want nil: the timed-out process was stopped", proc)
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Errorf("state file err = %v, want not-exist", err)
		}
	})

	t.Run("unhealthy", func(t *testing.T) {
		mgr, rec, _, piece, statePath := newServiceFixture(t, "unhealthy")
		setTimer(t, &serviceStartTimeout, 300*time.Millisecond) // REAL-TIME: the startup timeout under test
		err := mgr.Reconcile(ctx, piece)
		if err == nil {
			t.Fatal("Reconcile = nil, want the timeout")
		}
		_, port, _ := helperState(t, statePath)
		want := "not healthy after 300ms: fakesvc listening on " + strconv.Itoa(port) + "\n"
		if err.Error() != want {
			t.Errorf("Reconcile = %q, want %q", err.Error(), want)
		}
		if got := rec.lastError(t); got != want {
			t.Errorf("crashed Error = %q, want %q", got, want)
		}
	})

	t.Run("slow", func(t *testing.T) {
		mgr, rec, _, piece, _ := newServiceFixture(t, "slow")
		if err := mgr.Reconcile(ctx, piece); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		requireReady(t, mgr)
		if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady}) {
			t.Errorf("frames = %v, want a cold start to ready", got)
		}
	})

	// The daemon never fetches: a binary missing from GBOT_BIN_DIR is a
	// user-actionable row, and no listener is created for it to leak.
	t.Run("binary missing", func(t *testing.T) {
		mgr, rec, _, piece, statePath := newServiceFixture(t, "")
		binPath := piece.Manifest.Services["oc"].Binary.Path(runtime.GOOS)
		if err := os.Remove(binPath); err != nil {
			t.Fatal(err)
		}
		err := mgr.Reconcile(ctx, piece)
		if err == nil || !strings.Contains(err.Error(), "is missing; reinstall gbot (Windows) or run make install") {
			t.Fatalf("Reconcile = %v, want the missing-binary failure naming %s", err, binPath)
		}
		if got := rec.states(); !reflect.DeepEqual(got, []string{stateMissing}) {
			t.Errorf("frames = %v, want exactly [missing]", got)
		}
		if got := rec.lastError(t); !strings.Contains(got, "run make install") {
			t.Errorf("missing Error = %q, want the reinstall instruction", got)
		}
		missing := rec.list()[len(rec.list())-1]
		if missing.st.ID != "oc" {
			t.Errorf("missing frame ID = %q, want oc", missing.st.ID)
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Errorf("state file err = %v, want not-exist: nothing spawned", err)
		}
		// Once the binary is back (the installer ran), the reconcile gets all
		// the way to ready.
		stageFakeSvcAt(t, binPath)
		if err := mgr.Reconcile(ctx, piece); err != nil {
			t.Fatalf("Reconcile after the binary is restored: %v", err)
		}
		requireReady(t, mgr)
	})

	t.Run("secret with a control character", func(t *testing.T) {
		mgr, rec, _, piece, statePath := newServiceFixture(t, "")
		writeSecret(t, "apps", "adminToken", "bad\x07")
		const want = "plugins: secret adminToken: must be a single line without control characters"
		if err := mgr.Reconcile(ctx, piece); err == nil || !strings.HasSuffix(err.Error(), want) {
			t.Fatalf("Reconcile = %v, want it to end with %q", err, want)
		}
		if got := rec.lastError(t); got != want {
			t.Errorf("crashed Error = %q, want %q", got, want)
		}
		if got := rec.states(); !reflect.DeepEqual(got, []string{stateCrashed}) {
			t.Errorf("frames = %v, want exactly [crashed]", got)
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Errorf("the helper must not start: state file err = %v", err)
		}
	})

	// A healthy process whose secret became unreadable reports crashed and
	// leaves the process alone. The rejection lands in preparePlugin — every
	// reconcile validates the secrets before touching the service.
	t.Run("healthy process loses its secret", func(t *testing.T) {
		mgr, rec, _, piece, statePath := newServiceFixture(t, "")
		if err := mgr.Reconcile(ctx, piece); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		requireReady(t, mgr)
		pid, _, _ := helperState(t, statePath)
		adminPath := secretPath(mgr.dataDir("apps"), "adminToken")
		if err := os.Chmod(adminPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(adminPath, 0o600) })
		if err := mgr.Reconcile(ctx, piece); err == nil || !strings.HasSuffix(err.Error(), "permission denied") {
			t.Fatalf("Reconcile = %v, want the unreadable-secret failure", err)
		}
		if got := rec.lastError(t); !strings.HasSuffix(got, "permission denied") {
			t.Errorf("crashed Error = %q, want the unreadable-secret failure", got)
		}
		crashed := rec.list()[len(rec.list())-1]
		if crashed.st.ID != "oc" || crashed.st.State != stateCrashed {
			t.Errorf("crashed frame = %s/%s, want oc/%s", crashed.st.ID, crashed.st.State, stateCrashed)
		}
		pid2, _, _ := helperState(t, statePath)
		if pid2 != pid {
			t.Errorf("helper pid %d -> %d, want the healthy process left alone", pid, pid2)
		}
	})
	t.Run("console proxy listener fails", func(t *testing.T) {
		mgr, rec, _, piece, statePath := newServiceFixture(t, "")
		mgr.listenFn = func(int) (*ConsoleProxy, error) { return nil, fmt.Errorf("console proxy boom: %w", fs.ErrClosed) }
		err := mgr.Reconcile(ctx, piece)
		if err == nil || err.Error() != "service oc: console proxy boom: file already closed" {
			t.Fatalf("Reconcile = %v, want %q", err, "service oc: console proxy boom: file already closed")
		}
		if !errors.Is(err, fs.ErrClosed) {
			t.Errorf("error %v must keep the listener's cause reachable", err)
		}
		if got := rec.lastError(t); got != "service oc: console proxy boom: file already closed" {
			t.Errorf("crashed Error = %q, want the listener error wrapped in the service name", got)
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Errorf("state file err = %v, want not-exist: nothing spawned", err)
		}
	})

	t.Run("proxyPort placeholder without a console", func(t *testing.T) {
		mgr, rec, _, piece, statePath := newServiceFixture(t, "")
		piece = pieceWithSpec(piece, func(s *ServiceSpec) {
			s.Console = nil
			s.Env["X"] = "${service.oc.proxyPort}"
		})
		// The fixture env also carries the origin placeholder; whichever the
		// map order hits first, the crash is the proxy requirement wrapped in
		// the service name.
		if err := mgr.Reconcile(ctx, piece); err == nil || !strings.HasPrefix(err.Error(), "service oc: service oc: env ") || !strings.Contains(err.Error(), "needs a console proxy") {
			t.Fatalf("Reconcile = %v, want the proxy requirement wrapped in the service name", err)
		}
		if got := rec.lastError(t); !strings.HasPrefix(got, "service oc: service oc: env ") {
			t.Errorf("crashed Error = %q, want the wrapped proxy requirement", got)
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Errorf("state file err = %v, want not-exist", err)
		}
	})

	// A cache entry that is not an executable file fails at the spawn.
	t.Run("staged binary is a directory", func(t *testing.T) {
		mgr, rec, _, piece, statePath := newServiceFixture(t, "")
		spec := piece.Manifest.Services["oc"]
		binPath := spec.Binary.Path(runtime.GOOS)
		if err := os.Remove(binPath); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(binPath, 0o755); err != nil {
			t.Fatal(err)
		}
		err := mgr.Reconcile(ctx, piece)
		if err == nil || !strings.HasPrefix(err.Error(), "service oc: start "+binPath+": ") {
			t.Fatalf("Reconcile = %v, want the spawn failure over %s", err, binPath)
		}
		if !errors.Is(err, fs.ErrPermission) {
			t.Errorf("error %v must keep the exec permission cause reachable", err)
		}
		if got := rec.lastError(t); !strings.HasPrefix(got, "service oc: start ") {
			t.Errorf("crashed Error = %q, want the spawn error wrapped in the service name", got)
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Errorf("state file err = %v, want not-exist", err)
		}
		// The crash closed and detached the console listener it had created;
		// once the binary is fixed the fresh reconcile must serve through a
		// newly created proxy.
		if err := os.RemoveAll(binPath); err != nil {
			t.Fatal(err)
		}
		stageFakeSvcAt(t, binPath)
		if err := mgr.Reconcile(ctx, piece); err != nil {
			t.Fatalf("Reconcile after the binary is fixed: %v", err)
		}
		ready := requireReady(t, mgr)
		// The freshly created proxy's Serve goroutine needs a beat after the
		// ready frame: poll instead of assuming the first request lands.
		waitFor(t, "the recovered proxy to serve", func() bool {
			resp, err := http.Get("http://127.0.0.1:" + strconv.Itoa(ready.ProxyPort) + "/api/connections") // REAL-TIME: real HTTP round trip
			if err != nil {
				return false
			}
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			return resp.StatusCode == http.StatusOK && string(b) == "[]"
		})
	})

	t.Run("service log path is a directory", func(t *testing.T) {
		mgr, rec, _, piece, statePath := newServiceFixture(t, "")
		logDir := filepath.Join(mgr.dataDir("apps"), "services", "oc", "service.log")
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := mgr.Reconcile(ctx, piece); err == nil || !strings.HasPrefix(err.Error(), "service oc: plugins: open service log "+logDir+": ") {
			t.Fatalf("Reconcile = %v, want the open-log failure", err)
		}
		if got := rec.lastError(t); !strings.HasPrefix(got, "service oc: plugins: open service log ") {
			t.Errorf("crashed Error = %q, want the open-log error wrapped in the service name", got)
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Errorf("state file err = %v, want not-exist", err)
		}
	})

	t.Run("dataDir path is a file", func(t *testing.T) {
		mgr, rec, _, piece, statePath := newServiceFixture(t, "")
		if err := os.MkdirAll(mgr.dataDir("apps"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mgr.dataDir("apps"), "oc-data"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := mgr.Reconcile(ctx, piece)
		if err == nil || !strings.Contains(err.Error(), "create dataDir") {
			t.Fatalf("Reconcile = %v, want the create-dataDir failure", err)
		}
		if got := rec.lastError(t); !strings.Contains(got, "create dataDir") {
			t.Errorf("crashed Error = %q, want the create-dataDir failure", got)
		}
		if !errors.Is(err, syscall.ENOTDIR) {
			t.Errorf("error %v must keep the ENOTDIR cause reachable", err)
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Errorf("state file err = %v, want not-exist", err)
		}
	})

	// A state.json that cannot be replaced (a directory sits on the path)
	// ends the reconcile in crashed instead of ready.
	t.Run("state.json is a directory", func(t *testing.T) {
		mgr, rec, _, piece, _ := newServiceFixture(t, "")
		stateJSON := serviceStatePath(mgr.dataDir("apps"), "oc")
		if err := os.MkdirAll(stateJSON, 0o755); err != nil {
			t.Fatal(err)
		}
		err := mgr.Reconcile(ctx, piece)
		if err == nil || !strings.Contains(err.Error(), stateJSON) {
			t.Fatalf("Reconcile = %v, want the write failure over %s", err, stateJSON)
		}
		if got := rec.lastError(t); !strings.Contains(got, stateJSON) {
			t.Errorf("crashed Error = %q, want the write failure naming the path", got)
		}
		if st, _ := mgr.State("apps", "oc"); st.State == stateReady {
			t.Error("State = ready, want the write failure to end in crashed")
		}
	})
}

func TestServiceLifecycle_StopAndClose(t *testing.T) {
	ctx := context.Background()

	t.Run("Stop", func(t *testing.T) {
		mgr, _, _, piece, statePath := newServiceFixture(t, "")
		if err := mgr.Reconcile(ctx, piece); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		pid, port, _ := helperState(t, statePath)
		if err := mgr.Stop(ctx, "apps"); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if st, ok := mgr.State("apps", "oc"); !ok || st.State != stateStopped {
			t.Errorf("State = %+v, %v; want stopped", st, ok)
		}
		portRefused(t, port)
		assertProcessGone(t, pid)
	})

	t.Run("Close", func(t *testing.T) {
		mgr, _, _, piece, statePath := newServiceFixture(t, "")
		if err := mgr.Reconcile(ctx, piece); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		ready := requireReady(t, mgr)
		_, port, _ := helperState(t, statePath)
		mgr.Close()
		portRefused(t, port)
		portFree(t, ready.ProxyPort)
	})

	t.Run("Close keeps the row's last state", func(t *testing.T) {
		mgr, _, _, piece, statePath := newServiceFixture(t, "")
		if err := mgr.Reconcile(ctx, piece); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		ready := requireReady(t, mgr)
		_, port, _ := helperState(t, statePath)
		mgr.Close()
		portRefused(t, port)
		// onProcExit has no completion signal: the exit goroutine must observe
		// the emptied row and drop the exit news instead of reporting a crash.
		time.Sleep(300 * time.Millisecond) // REAL-TIME: no signal from onProcExit
		st, ok := mgr.State("apps", "oc")
		if !ok || st.ID != "oc" || st.State != stateReady || st.HostPort != ready.HostPort {
			t.Errorf("State after Close = %+v, %v; want the ready frame kept", st, ok)
		}
	})

	t.Run("keepData=false", func(t *testing.T) {
		mgr, _, _, piece, _ := newServiceFixture(t, "")
		piece = pieceWithSpec(piece, func(s *ServiceSpec) { s.KeepData = false })
		if err := mgr.Reconcile(ctx, piece); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		dir := filepath.Join(mgr.dataDir("apps"), "oc-data")
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			t.Fatalf("data dir %s: %v, want it created", dir, err)
		}
		if err := mgr.Stop(ctx, "apps"); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("data dir survived Stop with keepData=false: %v", err)
		}
	})

	// A spec without a dataDir removes nothing at all: keepData=false must
	// not widen into deleting the plugin data dir that holds the secrets.
	t.Run("keepData=false without a dataDir", func(t *testing.T) {
		mgr, _, _, piece, _ := newServiceFixture(t, "")
		piece = pieceWithSpec(piece, func(s *ServiceSpec) { s.KeepData = false; s.DataDir = "" })
		if err := mgr.Reconcile(ctx, piece); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if err := mgr.Stop(ctx, "apps"); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if _, err := os.Stat(secretPath(mgr.dataDir("apps"), "adminToken")); err != nil {
			t.Errorf("plugin data dir after Stop = %v, want the secrets untouched", err)
		}
	})
}

// A service without a console proxy reports ProxyPort 0 on every ready frame,
// cold start and respawn alike: the zero marker must not drift to ±1.
func TestServiceLifecycle_NoConsoleReportsZeroProxyPort(t *testing.T) {
	mgr, rec, _, piece, statePath := newServiceFixture(t, "")
	piece = pieceWithSpec(piece, func(s *ServiceSpec) {
		s.Console = nil
		delete(s.Env, "OOMOL_CONNECT_ORIGIN")
	})
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	ready := requireReady(t, mgr)
	if ready.ProxyPort != 0 {
		t.Errorf("ready ProxyPort = %d, want 0 without a console", ready.ProxyPort)
	}
	pid, _, _ := helperState(t, statePath)
	killTestService(t, pid)
	waitFor(t, "the crashed frame", func() bool {
		frames := rec.list()
		if len(frames) == 0 {
			return false
		}
		return frames[len(frames)-1].st.State == stateCrashed
	})
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile after the crash: %v", err)
	}
	if ready := requireReady(t, mgr); ready.ProxyPort != 0 {
		t.Errorf("respawn ready ProxyPort = %d, want 0 without a console", ready.ProxyPort)
	}
	// The hot path rewrites the ready frame from the zero too: a dead proxy
	// slot must not let the initialization value drift to ±1.
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("hot Reconcile: %v", err)
	}
	if ready := requireReady(t, mgr); ready.ProxyPort != 0 {
		t.Errorf("hot-path ready ProxyPort = %d, want 0 without a console", ready.ProxyPort)
	}
}

// A spec that drops the console must not carry the abandoned listener's port
// into the next ready frame, and a spec that adds one back must start it
// serving: the serving latch is only true when the proxy that set it exists.
func TestServiceLifecycle_ConsoleSpecChanges(t *testing.T) {
	ctx := context.Background()
	stripConsole := func(piece *PluginPieces) *PluginPieces {
		return pieceWithSpec(piece, func(s *ServiceSpec) {
			s.Console = nil
			delete(s.Env, "OOMOL_CONNECT_ORIGIN")
		})
	}

	t.Run("console dropped between reconciles", func(t *testing.T) {
		mgr, rec, _, piece, statePath := newServiceFixture(t, "")
		if err := mgr.Reconcile(ctx, piece); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		requireReady(t, mgr)
		pid, _, _ := helperState(t, statePath)
		killTestService(t, pid)
		waitFor(t, "the crashed frame", func() bool {
			frames := rec.list()
			return len(frames) == 3 && frames[2].st.State == stateCrashed
		})
		if err := mgr.Reconcile(ctx, stripConsole(piece)); err != nil {
			t.Fatalf("Reconcile without the console: %v", err)
		}
		if ready := requireReady(t, mgr); ready.ProxyPort != 0 {
			t.Errorf("ready ProxyPort = %d, want 0 after the console left the spec", ready.ProxyPort)
		}
	})

	t.Run("console added after a bare start", func(t *testing.T) {
		mgr, rec, _, piece, statePath := newServiceFixture(t, "")
		if err := mgr.Reconcile(ctx, stripConsole(piece)); err != nil {
			t.Fatalf("Reconcile without the console: %v", err)
		}
		if ready := requireReady(t, mgr); ready.ProxyPort != 0 {
			t.Fatalf("bare ready ProxyPort = %d, want 0", ready.ProxyPort)
		}
		pid, _, _ := helperState(t, statePath)
		killTestService(t, pid)
		waitFor(t, "the crashed frame", func() bool {
			frames := rec.list()
			return len(frames) == 3 && frames[2].st.State == stateCrashed
		})
		if err := mgr.Reconcile(ctx, piece); err != nil {
			t.Fatalf("Reconcile with the console restored: %v", err)
		}
		ready := requireReady(t, mgr)
		if ready.ProxyPort <= 0 {
			t.Fatalf("ready ProxyPort = %d, want the new console's listener", ready.ProxyPort)
		}
		resp, body := proxyGet(t, ready.ProxyPort, "/api/connections", nil)
		if resp.StatusCode != http.StatusOK || body != "[]" {
			t.Errorf("GET /api/connections via the restored console = %d %q, want 200 []", resp.StatusCode, body)
		}
	})
}

// A live process whose /health answers non-200 is respawned (the process's
// own verdict); the respawn starts with the flip already latched out.
func TestServiceLifecycle_UnhealthyLiveIsRespawned(t *testing.T) {
	mgr, rec, _, piece, statePath := newServiceFixture(t, "flip")
	if _, err := os.Stat(gatePath(statePath)); !os.IsNotExist(err) {
		t.Fatalf("precondition: the gate must be absent, err = %v", err)
	}
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	requireReady(t, mgr)
	pid1, port1, _ := helperState(t, statePath)

	if err := os.WriteFile(gatePath(statePath), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// Seen, not assumed: the flip is an os.Stat per request.
	resp, err := http.Get("http://127.0.0.1:" + strconv.Itoa(port1) + "/health") // REAL-TIME: real HTTP round trip
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("GET /health = %d, want 500 once the gate exists", resp.StatusCode)
	}

	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady, stateStarting, stateReady}) {
		t.Errorf("frames = %v, want [starting ready] after the first ready and no crashed frame", got)
	}
	pid2, _, _ := helperState(t, statePath)
	if pid2 == pid1 {
		t.Errorf("helper pid still %d, want a respawn", pid1)
	}
	assertProcessGone(t, pid1)
	if st, ok := mgr.State("apps", "oc"); !ok || st.State != stateReady {
		t.Errorf("State = %+v, %v; want ready", st, ok)
	}
}

// The probe client's per-GET deadline is the package var (D11): the wiring
// must carry it, or a busy-but-healthy process has no deadline at all. It
// sits before the tests that swap serviceHealthClient out: the package-init
// client is what this pins.
func TestProbeHealthClientCarriesTheHealthTimeout(t *testing.T) {
	if serviceHealthClient == nil {
		t.Fatal("serviceHealthClient = nil, want a client with the health deadline")
	}
	if serviceHealthClient.Timeout != serviceHealthTimeout {
		t.Errorf("serviceHealthClient.Timeout = %v, want the %v the probe contract names", serviceHealthClient.Timeout, serviceHealthTimeout)
	}
}

// A live process whose /health misses the client's deadline is left alone:
// a timeout is not evidence of breakage.
func TestServiceLifecycle_SlowHealthProbeLeavesProcessAlone(t *testing.T) {
	mgr, rec, _, piece, statePath := newServiceFixture(t, "slow")
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	requireReady(t, mgr)
	pid1, _, _ := helperState(t, statePath)

	origClient := serviceHealthClient
	serviceHealthClient = &http.Client{Timeout: 50 * time.Millisecond}
	t.Cleanup(func() { serviceHealthClient = &http.Client{Timeout: serviceHealthTimeout} })
	buf := captureSlog(t)
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile under a short probe deadline: %v", err)
	}
	if !strings.Contains(buf.String(), "service health probe failed; process left alone") {
		t.Errorf("log = %q, want the leave-alone warning", buf.String())
	}
	if pid2, _, _ := helperState(t, statePath); pid2 != pid1 {
		t.Errorf("helper pid %d -> %d, want the process left alone", pid1, pid2)
	}
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady}) {
		t.Errorf("frames = %v, want unchanged after ready", got)
	}
	if st, _ := mgr.State("apps", "oc"); st.State != stateReady {
		t.Errorf("State = %+v, want still ready", st)
	}

	serviceHealthClient = origClient
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile with the deadline restored: %v", err)
	}
	if pid3, _, _ := helperState(t, statePath); pid3 != pid1 {
		t.Errorf("helper pid %d -> %d, want the process never stopped", pid1, pid3)
	}
}

// The synchronous Reconcile honours the caller's context during the startup
// health wait: a cancel ends the reconcile with the context's own error and
// leaves the process alone (Close is the only canceller on the async path).
func TestServiceLifecycle_SyncReconcileHonoursContext(t *testing.T) {
	mgr, _, _, piece, statePath := newServiceFixture(t, "gate")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reconciled := make(chan error, 1)
	go func() { reconciled <- mgr.Reconcile(ctx, piece) }()
	waitForHelper(t, statePath)
	cancel()
	select {
	case err := <-reconciled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Reconcile = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second): // REAL-TIME: the cancelled wait must return promptly
		t.Fatal("Reconcile ignored the context cancel")
	}
	_, port, _ := helperState(t, statePath)
	resp, err := http.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/health") // REAL-TIME: proves the process is still serving
	if err != nil {
		t.Fatalf("GET /health after the cancel: %v", err)
	}
	_ = resp.Body.Close()
	// The gate mode answers 500 until the gate file appears; any response at
	// all is the proof this test needs: the process was left alone.
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("GET /health after the cancel = %d, want the gate's 500: the process must be left alone", resp.StatusCode)
	}
}
