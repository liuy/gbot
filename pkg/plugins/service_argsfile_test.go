package plugins

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// argsFileFixtureManifest is the speech shape: one binary service whose
// per-user arguments live in the args file (none in the manifest), no console
// proxy, and the injected PORT env — the free-port vocabulary. A --port in
// the args file switches the same manifest to the fixed-port vocabulary.
const argsFileFixtureManifest = `{
  "name":"argsvc","version":"0.1.0",
  "services":{
    "svc":{
      "binary":{"name":"fake-svc","version":"v1"},
      "argsFile":true,
      "env":{"PORT":"${service.svc.hostPort}"},
      "health":"/health",
      "dataDir":"svc-data",
      "keepData":true
    }
  }
}`

// newArgsFileFixture stages the argsFile manifest over the fakesvc binary
// with its data root under the pinned HOME. The args file is left to the
// test: writeSvcArgs is how the config route would put it there.
func newArgsFileFixture(t *testing.T) (*Manager, *stateRecorder, *PluginPieces, string) {
	t.Helper()
	home := t.TempDir()
	setHome(t, home)
	setTimer(t, &serviceHealthPoll, 50*time.Millisecond)
	setTimer(t, &serviceStopGrace, time.Second)
	setTimer(t, &serviceStartTimeout, 30*time.Second)
	binDir := filepath.Join(home, ".gbot", "bin")
	stageFakeSvcAt(t, filepath.Join(binDir, exeName(fixtureAsset, runtime.GOOS)))
	statePath := filepath.Join(binDir, "state.json")
	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	writePluginFixture(t, pluginsDir, "argsvc", map[string]string{
		"plugin.json": argsFileFixtureManifest,
	})
	pieces, err := LoadPluginPieces(pluginsDir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 1 || pieces[0].Name != "argsvc" {
		t.Fatalf("pieces = %v, want exactly [argsvc]", pieceNames(pieces))
	}
	mgr := NewServiceManager(newFakeRunner(), ManagerOpts{DataDir: filepath.Join(home, ".gbot", "plugins", "data")})
	rec := &stateRecorder{}
	mgr.OnState(rec.onState)
	t.Cleanup(mgr.Close)
	return mgr, rec, pieces[0], statePath
}

// writeSvcArgs writes the args file the way the wui config route does: one
// arg per line inside the plugin data dir.
func writeSvcArgs(t *testing.T, mgr *Manager, content string) {
	t.Helper()
	dir := mgr.dataDir("argsvc")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ServiceArgsFileName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// helperArgv reads the fake service's argv out of its state file.
func helperArgv(t *testing.T, statePath string) []string {
	t.Helper()
	helperState(t, statePath)
	var st struct {
		Argv []string `json:"argv"`
	}
	if err := json.Unmarshal(readBytes(t, statePath), &st); err != nil {
		t.Fatalf("parse %s: %v", statePath, err)
	}
	return st.Argv
}

// requireSvcReady is requireReady for the argsFile fixture's service.
func requireSvcReady(t *testing.T, mgr *Manager) ServiceState {
	t.Helper()
	st, ok := mgr.State("argsvc", "svc")
	if !ok || st.State != stateReady {
		t.Fatalf("State = %+v, %v; want ready", st, ok)
	}
	return st
}

func TestArgsFileLines(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"one per line", "serve\n--host\n127.0.0.1\n", []string{"serve", "--host", "127.0.0.1"}},
		{"blank and comment lines skipped", "\n# a comment\n  --port  8123 \n\n\t\nx\n", []string{"--port  8123", "x"}},
		{"comments need the line head", "a#not-a-comment\n", []string{"a#not-a-comment"}},
		{"crlf trimmed", "serve\r\n--port=1\r\n", []string{"serve", "--port=1"}},
		{"empty file", "", nil},
		{"comments only", "# nothing\n# here\n", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := argsFileLines([]byte(tc.in)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("argsFileLines(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestPortFromArgs(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want int
	}{
		{"two-token form", []string{"serve", "--port", "8123"}, 8123},
		{"equals form", []string{"--port=8084"}, 8084},
		{"absent", []string{"serve", "--host", "x"}, 0},
		{"out of range", []string{"--port", "70000"}, 0},
		{"zero means pick-free", []string{"--port", "0"}, 0},
		{"garbage", []string{"--port", "eighty"}, 0},
		{"dangling flag", []string{"--port"}, 0},
		{"first wins", []string{"--port", "1", "--port", "2"}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := portFromArgs(tc.args); got != tc.want {
				t.Errorf("portFromArgs(%q) = %d, want %d", tc.args, got, tc.want)
			}
		})
	}
}

// An argsFile service with no file (or an args-less one) is not wanted: the
// reconcile skips the spawn and says stopped, instead of starting a bare
// binary that would exit on its own and flap as crashed.
func TestArgsFileServiceSkipsSpawnWhenUnwanted(t *testing.T) {
	for _, name := range []string{"missing file", "empty file", "comments only"} {
		t.Run(name, func(t *testing.T) {
			mgr, rec, piece, statePath := newArgsFileFixture(t)
			switch name {
			case "empty file":
				writeSvcArgs(t, mgr, "")
			case "comments only":
				writeSvcArgs(t, mgr, "# not wanted\n")
			}
			if err := mgr.Reconcile(context.Background(), piece); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if got := rec.states(); !reflect.DeepEqual(got, []string{stateStopped}) {
				t.Fatalf("frames = %v, want exactly [stopped]", got)
			}
			if _, err := os.Stat(statePath); !os.IsNotExist(err) {
				t.Errorf("a spawn happened anyway, fakesvc state stat err = %v", err)
			}
			st, ok := mgr.State("argsvc", "svc")
			if !ok || st.State != stateStopped {
				t.Errorf("State = %+v, %v; want stopped", st, ok)
			}
		})
	}
}

// The wanted path end to end: the file's lines append after the manifest's
// static args, a --port in the file becomes the health port and the reported
// HostPort, and the fakesvc state confirms the exact argv the spawn ran.
func TestArgsFileServiceSpawnsWithFileArgs(t *testing.T) {
	mgr, rec, piece, statePath := newArgsFileFixture(t)
	port := reservePort(t)
	writeSvcArgs(t, mgr, "-mode\nok\n--port\n"+strconv.Itoa(port)+"\n")
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	requireSvcReady(t, mgr)
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady}) {
		t.Fatalf("frames = %v, want [starting ready]", got)
	}
	pid, gotPort, env := helperState(t, statePath)
	if gotPort != port {
		t.Errorf("fakesvc bound %d, want the args' fixed port %d", gotPort, port)
	}
	if env["PORT"] != strconv.Itoa(port) {
		t.Errorf("env PORT = %q, want the fixed port too", env["PORT"])
	}
	argv := helperArgv(t, statePath)
	want := exeName(fixtureAsset, runtime.GOOS)
	if len(argv) != 5 || filepath.Base(argv[0]) != want || !reflect.DeepEqual(argv[1:], []string{"-mode", "ok", "--port", strconv.Itoa(port)}) {
		t.Errorf("argv = %q, want [%s -mode ok --port %d]", argv, want, port)
	}
	st, _ := mgr.State("argsvc", "svc")
	if st.HostPort != port {
		t.Errorf("State.HostPort = %d, want %d", st.HostPort, port)
	}
	killTestService(t, pid)
}

// Restart: the running process dies (whole group), the rewritten args file is
// what spawns next, and a second no-op queue still converges on the newest
// content.
func TestArgsFileServiceRestartReadsNewArgs(t *testing.T) {
	mgr, rec, piece, statePath := newArgsFileFixture(t)
	p1, p2 := reservePort(t), reservePort(t)
	writeSvcArgs(t, mgr, "-mode\nok\n--port\n"+strconv.Itoa(p1)+"\n")
	ctx := context.Background()
	if err := mgr.Reconcile(ctx, piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	pid1, _, _ := helperState(t, statePath)

	writeSvcArgs(t, mgr, "-mode\nok\n--port\n"+strconv.Itoa(p2)+"\n")
	if err := mgr.Restart("argsvc", "svc"); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	waitFor(t, "the restarted serve on the new port", func() bool {
		pid2, port2, _ := helperState(t, statePath)
		return pid2 > 0 && pid2 != pid1 && port2 == p2
	})
	waitFor(t, "the ready state after the restart", func() bool {
		st, ok := mgr.State("argsvc", "svc")
		return ok && st.State == stateReady && st.HostPort == p2
	})
	// The old process is gone for real, not just detached.
	waitFor(t, "the old process to die", func() bool { return !pidAlive(pid1) })
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady, stateStarting, stateReady}) {
		t.Fatalf("frames = %v, want two [starting ready] rounds", got)
	}
	if argv := helperArgv(t, statePath); len(argv) != 5 || !reflect.DeepEqual(argv[1:], []string{"-mode", "ok", "--port", strconv.Itoa(p2)}) {
		t.Errorf("argv after restart = %q, want the file's args for port %d", argv, p2)
	}
}

// Restart with nothing running is Start: a crashed row comes back through the
// same queue, and Restart before any reconcile is refused (nothing to
// restart is not yet managed).
func TestArgsFileServiceRestartIdempotentAndRefusals(t *testing.T) {
	mgr, _, piece, statePath := newArgsFileFixture(t)
	if err := mgr.Restart("argsvc", "svc"); err == nil {
		t.Fatal("Restart before any reconcile = nil, want a not-managed error")
	}
	if err := mgr.Restart("nosuch", "svc"); err == nil {
		t.Fatal("Restart of an unknown plugin = nil, want an error")
	}
	port := reservePort(t)
	writeSvcArgs(t, mgr, "-mode\nok\n--port\n"+strconv.Itoa(port)+"\n")
	ctx := context.Background()
	if err := mgr.Reconcile(ctx, piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	pid1, _, _ := helperState(t, statePath)
	killTestService(t, pid1)
	waitFor(t, "the crashed state", func() bool {
		st, _ := mgr.State("argsvc", "svc")
		return st.State == stateCrashed
	})
	if err := mgr.Restart("argsvc", "svc"); err != nil {
		t.Fatalf("Restart after the crash: %v", err)
	}
	waitFor(t, "the fresh spawn", func() bool {
		pid2, port2, _ := helperState(t, statePath)
		return pid2 > 0 && pid2 != pid1 && port2 == port
	})
	// The ready state is emitted at the end of the restart job: waiting for
	// it pins the drain's timer reads before the cleanup restores them (the
	// spawn alone would leave the health-wait loop running past the return).
	waitFor(t, "the ready state after the restart", func() bool {
		st, _ := mgr.State("argsvc", "svc")
		return st.State == stateReady
	})
}

// StopService kills the running serve and a later reconcile leaves it down
// while the args file says nothing is wanted; the data dir survives (this is
// not the uninstall path).
func TestArgsFileServiceStopStaysStopped(t *testing.T) {
	mgr, _, piece, statePath := newArgsFileFixture(t)
	port := reservePort(t)
	writeSvcArgs(t, mgr, "-mode\nok\n--port\n"+strconv.Itoa(port)+"\n")
	ctx := context.Background()
	if err := mgr.Reconcile(ctx, piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	pid1, _, _ := helperState(t, statePath)
	if err := mgr.StopService("argsvc", "svc"); err != nil {
		t.Fatalf("StopService: %v", err)
	}
	waitFor(t, "the stop to land", func() bool { return !pidAlive(pid1) })
	waitFor(t, "the stopped state", func() bool {
		st, ok := mgr.State("argsvc", "svc")
		return ok && st.State == stateStopped
	})
	if _, err := os.Stat(mgr.dataDirPath("argsvc", "svc", piece.Manifest.Services["svc"])); err != nil {
		t.Errorf("the data dir did not survive the stop: %v", err)
	}
	// The next reconcile honors the stop: no respawn while nothing is wanted.
	writeSvcArgs(t, mgr, "")
	if err := mgr.Reconcile(ctx, piece); err != nil {
		t.Fatalf("Reconcile after the stop: %v", err)
	}
	if st, _ := mgr.State("argsvc", "svc"); st.State != stateStopped {
		t.Errorf("state after the follow-up reconcile = %q, want still stopped", st.State)
	}
	if pidAlive(pid1) {
		t.Error("the stopped serve came back")
	}
}

func TestArgsFileServiceStateCarriesWitness(t *testing.T) {
	mgr, _, piece, statePath := newArgsFileFixture(t)
	port := reservePort(t)
	writeSvcArgs(t, mgr, "-mode\nok\n--port\n"+strconv.Itoa(port)+"\n")
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	requireSvcReady(t, mgr)
	stFile, err := readServiceState(mgr.dataDir("argsvc"))
	if err != nil {
		t.Fatalf("readServiceState: %v", err)
	}
	pid, _, _ := helperState(t, statePath)
	if stFile.PID != pid {
		t.Errorf("state.json pid = %d, want the live %d", stFile.PID, pid)
	}
	if stFile.StartedAt <= 0 || stFile.StartedAt > time.Now().Unix() { // REAL-TIME: the unix stamp is only sane against the wall clock
		t.Errorf("state.json startedAt = %d, want a recent unix stamp", stFile.StartedAt)
	}
}

func TestServiceLogTailOffsets(t *testing.T) {
	root := t.TempDir()
	mgr := NewServiceManager(newFakeRunner(), ManagerOpts{DataDir: root})
	pluginDir := filepath.Join(root, "p")
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := "line-one\nline-two\n"
	log := filepath.Join(pluginDir, "service.log")
	if err := os.WriteFile(log, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	data, next, ok := mgr.ServiceLogTail("p", "s", 0)
	if !ok || data != content || next != int64(len(content)) {
		t.Fatalf("offset 0 = (%q, %d, %v), want the whole file and next=size", data, next, ok)
	}
	data, next, ok = mgr.ServiceLogTail("p", "s", 9)
	if !ok || data != "line-two\n" || next != int64(len(content)) {
		t.Fatalf("offset 9 = (%q, %d, %v), want the rest and next=size", data, next, ok)
	}
	// Exactly at size: nothing left, still ok — the poll's steady state.
	data, next, ok = mgr.ServiceLogTail("p", "s", int64(len(content)))
	if !ok || data != "" || next != int64(len(content)) {
		t.Fatalf("offset=size = (%q, %d, %v), want empty ok", data, next, ok)
	}
	// Past the end (rotation, recreation): the bounded tail, next=size.
	data, next, ok = mgr.ServiceLogTail("p", "s", 1<<20)
	if !ok || next != int64(len(content)) || data != content {
		t.Fatalf("offset past end = (%q, %d, %v), want the fallback tail", data, next, ok)
	}
	// Negative offsets clamp to the top.
	data, _, ok = mgr.ServiceLogTail("p", "s", -5)
	if !ok || data != content {
		t.Fatalf("negative offset = (%q, %v), want the whole file", data, ok)
	}
	// No log at all: not ok, empty everything. The log lives in the plugin
	// data dir, so a plugin without one is what the not-ok case exercises.
	if data, next, ok = mgr.ServiceLogTail("q", "s", 0); ok || data != "" || next != 0 {
		t.Fatalf("missing log = (%q, %d, %v), want not-ok", data, next, ok)
	}
	// The fallback is bounded: 10KB of content read from past the end yields
	// exactly the last 8KB.
	big := strings.Repeat("x", 10<<10) + "\n"
	if err := os.WriteFile(log, []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	data, next, ok = mgr.ServiceLogTail("p", "s", 1<<20)
	if !ok || next != int64(len(big)) || len(data) != serviceLogFallbackBytes || !strings.HasSuffix(big, data) {
		t.Fatalf("big fallback = (%d bytes, %d, %v), want the last %d bytes and next=size", len(data), next, ok, serviceLogFallbackBytes)
	}
}
