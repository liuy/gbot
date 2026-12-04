package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/plugins"
)

// testDocker stands in for the docker CLI for the whole package. Only the
// Manager's read-only listings succeed, with empty output; anything else
// fails, so no test can bring a compose project up or remove a container, and
// a path that reaches a mutating command surfaces as a service state error
// instead of passing by accident.
type testDocker struct {
	mu    sync.Mutex
	calls []string
}

var testDockerCLI = &testDocker{}

func (d *testDocker) Run(_ context.Context, name string, args ...string) (string, string, error) {
	sig := name + " " + strings.Join(args, " ")
	d.mu.Lock()
	d.calls = append(d.calls, sig)
	d.mu.Unlock()
	if isDockerListing(name, args) {
		return "", "", nil
	}
	return "", "", errors.New("test docker: refusing " + sig)
}

// isDockerListing matches the three read-only listings issued before anything
// is removed: the orphan scan (`ps -a`), the container id lookup (`ps -aq`)
// and the network id lookup (`network ls`). The -a prefix admits only the
// sweep's own ps forms; compose status is `docker compose ... ps`, refused by
// the args[0] check, as is the `container ls` alias.
func isDockerListing(name string, args []string) bool {
	if name != "docker" || len(args) < 2 {
		return false
	}
	return (args[0] == "ps" && strings.HasPrefix(args[1], "-a")) ||
		(args[0] == "network" && args[1] == "ls")
}

func (d *testDocker) count(sub string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, c := range d.calls {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

// TestMain keeps the package off the real docker socket, with no env opt-out:
// Start wires the service Manager with the production runner, and every
// Start-shaped test then runs the orphan scan against whatever daemon
// DOCKER_HOST points at: a managed container whose plugin is missing from the
// test's temp HOME reads as an orphan and is removed. A real-docker test, if
// one is ever needed, gates itself in its own package.
func TestMain(m *testing.M) {
	serviceRunner = func() plugins.CommandRunner { return testDockerCLI }
	os.Exit(m.Run())
}

// The fake's whole value is the refusal: every command that is not a
// read-only listing must fail, compose and rm included.
func TestTestDocker_RefusesNonListings(t *testing.T) {
	for _, args := range [][]string{
		{"info", "--format", "{{.ServerVersion}}"},
		{"compose", "version", "--short"},
		{"compose", "-p", "p", "up", "-d"},
		{"ps", "--all", "--format", "json"},
		{"rm", "-f", "abc"},
		{"network", "rm", "net"},
	} {
		if _, _, err := testDockerCLI.Run(context.Background(), "docker", args...); err == nil || !strings.Contains(err.Error(), "refusing docker "+args[0]) {
			t.Errorf("Run(docker %s) = %v, want a refusal naming the command", args[0], err)
		}
	}
}

// TestIsDockerListing pins the allow-list straight: the fake's scan is always
// empty, so no Start-shaped test ever finds an orphan and reaches the network
// lookup through Run.
func TestIsDockerListing(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		want bool
	}{
		{"docker ps -a --filter label=gbot.plugin", true},
		{"docker ps -aq --filter label=com.docker.compose.project=p", true},
		{"docker network ls -q --filter label=com.docker.compose.project=p", true},
		{"docker ps", false},
		{"docker ps -q", false},
		{"docker network rm net", false},
		{"docker compose -p p ps --all --format json", false},
		{"docker container ls", false},
		{"podman ps -a", false},
	} {
		f := strings.Fields(tc.cmd)
		if got := isDockerListing(f[0], f[1:]); got != tc.want {
			t.Errorf("isDockerListing(%s) = %v, want %v", tc.cmd, got, tc.want)
		}
	}
}

// The GOCACHE snapshot runs at package init, before any test pins HOME to a
// scratch dir: go build under the pinned HOME would rebuild the world in a
// cache that dies with the test.
var goBuildCache = func() string {
	out, err := exec.Command("go", "env", "GOCACHE").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}()

// buildFakeSvc compiles the fakesvc test double (pkg/plugins/testdata/fakesvc)
// once per process and returns its path.
func buildFakeSvc(t *testing.T) string {
	t.Helper()
	fakeSvcOnce.Do(func() {
		dir, err := os.MkdirTemp("", "fakesvc-build-*")
		if err != nil {
			fakeSvcErr = err
			return
		}
		src := filepath.Join(dir, "fakesvc")
		cmd := exec.Command("go", "build", "-o", src, "github.com/liuy/gbot/pkg/plugins/testdata/fakesvc")
		cmd.Env = os.Environ()
		if goBuildCache != "" {
			cmd.Env = append(cmd.Env, "GOCACHE="+goBuildCache)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			fakeSvcErr = fmt.Errorf("go build fakesvc: %v\n%s", err, out)
			_ = os.RemoveAll(dir)
			return
		}
		fakeSvcPath = src
	})
	if fakeSvcErr != nil {
		t.Fatalf("build fakesvc: %v", fakeSvcErr)
	}
	return fakeSvcPath
}

var (
	fakeSvcOnce sync.Once
	fakeSvcPath string
	fakeSvcErr  error
)

// installFakeBinary stages the fakesvc test double where the daemon resolves it
// (binDir, ~/.gbot/bin under the pinned HOME): hard link, byte copy when the link
// fails. One binary per name — the runtime never downloads.
func installFakeBinary(t *testing.T, binDir, name string) {
	t.Helper()
	exe := name
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	dst := filepath.Join(binDir, exe)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(dst), err)
	}
	src := buildFakeSvc(t)
	if err := os.Link(src, dst); err == nil {
		return
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read the fakesvc binary %s: %v", src, err)
	}
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatalf("copy fakesvc to %s: %v", dst, err)
	}
}

// TestStart_ServicesWiringReachesDockerRunner pins the three places Start
// hands the same Manager out, each observed as a command on the runner: the
// startup scan (its own goroutine), the orchestrator's Deps.Services (every
// reload re-scans) and the Instance (Cleanup closes it, after which the
// Manager refuses further work).
func TestStart_ServicesWiringReachesDockerRunner(t *testing.T) {
	// Dream off: Cleanup joins DreamDone for dreamJoinTimeout, and only the
	// signal-exit path cancels the dream context — a test would wait the
	// whole bound for nothing.
	t.Setenv("HOME", homeWithSettings(t, `,"dream":{"disabled":true}`))
	t.Setenv("GBOT_PPROF_ADDR", "off")
	t.Setenv("GBOT_WS_ADDR", "127.0.0.1:0")
	startInTempProject(t)
	const scan = "ps -a --filter label=gbot.plugin"
	scans := testDockerCLI.count(scan)
	inst, err := Start(Options{NoTUI: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	var cleaned bool
	t.Cleanup(func() {
		if !cleaned {
			inst.Cleanup()
		}
	})
	if inst.Services == nil {
		t.Fatal("Instance.Services = nil, want the Manager Start wired")
	}
	awaitScan(t, scan, scans)
	scans = testDockerCLI.count(scan)
	if rep := inst.Reloader.Reload(context.Background()); rep == nil || !rep.Applied {
		t.Fatalf("reload must apply, got %+v", rep)
	}
	awaitScan(t, scan, scans)
	// Idle first so the refusal below can only come from Close, not from the
	// reload's drain still holding the sync slot.
	awaitIdle(t, inst.Services)
	inst.Cleanup()
	cleaned = true
	if err := inst.Services.Reconcile(context.Background(), nil); !errors.Is(err, plugins.ErrReconcileInFlight) {
		t.Errorf("Reconcile after Cleanup = %v, want ErrReconcileInFlight", err)
	}
}

// awaitScan blocks until the runner has seen one scan more than want; the
// drain goroutine issues it and has no completion signal of its own.
func awaitScan(t *testing.T, scan string, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second) // REAL-TIME: the drain has no completion signal
	for {                                       // REAL-TIME: polling deadline
		if got := testDockerCLI.count(scan); got > want {
			return
		}
		if time.Now().After(deadline) { // REAL-TIME
			t.Fatalf("scan count = %d, want more than %d", testDockerCLI.count(scan), want)
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
}

// TestStart_ServicesWiringReachesManager pins the three places Start hands the
// same Manager out: the startup reconcile (its own goroutine, observed once
// the drain idles), the orchestrator's Deps.Services (every reload re-runs it)
// and the Instance (Cleanup closes it, after which the Manager refuses
// further work).
func TestStart_ServicesWiringReachesManager(t *testing.T) {
	// Dream off: Cleanup joins DreamDone for dreamJoinTimeout, and only the
	// signal-exit path cancels the dream context — a test would wait the
	// whole bound for nothing.
	t.Setenv("HOME", homeWithSettings(t, `,"dream":{"disabled":true},"web":{"proxy":"http://127.0.0.1:2"}`))
	t.Setenv("GBOT_PPROF_ADDR", "off")
	t.Setenv("GBOT_WS_ADDR", "127.0.0.1:0")
	startInTempProject(t)
	t.Cleanup(func() { plugins.SetWebProxy("") })

	inst, err := Start(Options{NoTUI: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got := plugins.WebProxy(); got != "http://127.0.0.1:2" {
		t.Fatalf("WebProxy() after Start = %q, want the settings value published before LoadAndInitialize", got)
	}
	var cleaned bool
	t.Cleanup(func() {
		if !cleaned {
			inst.Cleanup()
		}
	})
	if inst.Services == nil {
		t.Fatal("Instance.Services = nil, want the Manager Start wired")
	}
	awaitIdle(t, inst.Services)

	if rep := inst.Reloader.Reload(context.Background()); rep == nil || !rep.Applied {
		t.Fatalf("reload must apply, got %+v", rep)
	}
	awaitIdle(t, inst.Services)

	inst.Cleanup()
	cleaned = true
	if err := inst.Services.Reconcile(context.Background(), nil); !errors.Is(err, plugins.ErrReconcileInFlight) {
		t.Errorf("Reconcile after Cleanup = %v, want ErrReconcileInFlight", err)
	}
}

// awaitIdle reconciles a nil piece, a no-op that still takes the sync slot,
// until the Manager accepts it; it refuses while the drain runs.
func awaitIdle(t *testing.T, mgr *plugins.Manager) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second) // REAL-TIME: the drain has no completion signal
	for {                                       // REAL-TIME: polling deadline
		err := mgr.Reconcile(context.Background(), nil)
		if err == nil {
			return
		}
		if !errors.Is(err, plugins.ErrReconcileInFlight) {
			t.Fatalf("Reconcile(nil) = %v, want nil or ErrReconcileInFlight", err)
		}
		if time.Now().After(deadline) { // REAL-TIME
			t.Fatal("drain still holds the Manager after 3s")
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
}
