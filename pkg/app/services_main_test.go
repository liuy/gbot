package app

import (
	"context"
	"errors"
	"os"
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
