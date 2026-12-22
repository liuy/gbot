package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// withDetach is piece with the detach lifecycle on its one service (the id
// differs per fixture, so the copy covers whatever is declared): the service
// outlives its daemon and the next boot registers it off the probe.
func withDetach(piece *PluginPieces) *PluginPieces {
	m := *piece.Manifest
	for id, spec := range m.Services {
		s := *spec
		s.Lifecycle = lifecycleDetach
		m.Services[id] = &s
	}
	p := *piece
	p.Manifest = &m
	return &p
}

// fixedPortArgs writes the args file with fakesvc bound to port, the way the
// speech config route renders one.
func fixedPortArgs(t *testing.T, mgr *Manager, port int) {
	t.Helper()
	writeSvcArgs(t, mgr, "-mode\nok\n--port\n"+strconv.Itoa(port)+"\n")
}

// reapDetachServe kills whatever the witness names when the test ends: a
// detach serve survives Close by design, so the fixture's manager cleanup
// never stops it, and the latest pid matters when a restart replaced the
// first serve mid-test.
func reapDetachServe(t *testing.T, statePath string) {
	t.Helper()
	t.Cleanup(func() {
		if data, err := os.ReadFile(statePath); err == nil {
			var st struct {
				Pid int `json:"pid"`
			}
			if json.Unmarshal(data, &st) == nil && pidAlive(st.Pid) {
				killTestService(t, st.Pid)
			}
		}
	})
}

// Boot registration: the serve a detach service kept across its daemon's
// Close is taken over by the next daemon (same pid, same port, ready with no
// spawn: a spawn would emit starting first), and the second daemon's Close
// leaves it running too.
func TestServiceDetach_BootRegistersRunningServe(t *testing.T) {
	mgrA, _, piece, statePath := newArgsFileFixture(t)
	piece = withDetach(piece)
	port := reservePort(t)
	fixedPortArgs(t, mgrA, port)
	if err := mgrA.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("first daemon Reconcile: %v", err)
	}
	reapDetachServe(t, statePath)
	if ready := requireSvcReady(t, mgrA); ready.HostPort != port {
		t.Fatalf("ready HostPort = %d, want the args' fixed port %d", ready.HostPort, port)
	}
	pid1, _, _ := helperState(t, statePath)
	stA, _ := mgrA.State("argsvc", "svc")
	if stA.StartedAt <= 0 {
		t.Fatalf("spawned StartedAt = %d, want a unix stamp", stA.StartedAt)
	}

	mgrA.Close()
	if !pidAlive(pid1) {
		t.Fatalf("Close killed the detach serve (pid %d): detach services must outlive their daemon", pid1)
	}
	if result, _ := probeHealth(port, "/health"); result != probeOK {
		t.Fatalf("the serve stopped answering on %d after Close: %v", port, result)
	}

	mgrB := NewServiceManager(OSCommandRunner(), mgrA.opts)
	recB := &stateRecorder{}
	mgrB.OnState(recB.onState)
	t.Cleanup(mgrB.Close)
	if err := mgrB.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("second daemon Reconcile: %v", err)
	}
	if got := recB.states(); !reflect.DeepEqual(got, []string{stateReady}) {
		t.Fatalf("frames = %v, want exactly [ready]: registration must not spawn", got)
	}
	pid2, port2, _ := helperState(t, statePath)
	if pid2 != pid1 || port2 != port {
		t.Fatalf("witness after registration = pid %d port %d, want the registered pid %d port %d", pid2, port2, pid1, port)
	}
	stB, ok := mgrB.State("argsvc", "svc")
	if !ok || stB.State != stateReady || stB.HostPort != port {
		t.Fatalf("State after registration = %+v, %v; want ready on %d", stB, ok, port)
	}
	if stB.StartedAt != stA.StartedAt {
		t.Errorf("registered StartedAt = %d, want the spawn's %d: the card's uptime anchor must survive the takeover", stB.StartedAt, stA.StartedAt)
	}
	if runtime.GOOS == "linux" && stB.RSS == 0 {
		t.Error("registered state carries no rssBytes: State must read the foreign process like a spawned one")
	}
	stFile, err := readServiceState(mgrB.dataDir("argsvc"))
	if err != nil {
		t.Fatalf("readServiceState: %v", err)
	}
	if stFile.PID != pid1 || stFile.StartedAt != stA.StartedAt {
		t.Errorf("state.json witness = pid %d startedAt %d, want pid %d startedAt %d: a third daemon must find the same serve", stFile.PID, stFile.StartedAt, pid1, stA.StartedAt)
	}

	mgrB.Close()
	if !pidAlive(pid1) {
		t.Errorf("the second daemon's Close killed the registered serve")
	}
}

// A detach serve that died while no daemon owned it must not be registered
// from its stale witness: the boot probe misses and the spawn path takes
// over, and rebinding the same fixed port works only because the old process
// is really gone.
func TestServiceDetach_BootSpawnsWhenProbeFails(t *testing.T) {
	mgrA, _, piece, statePath := newArgsFileFixture(t)
	piece = withDetach(piece)
	port := reservePort(t)
	fixedPortArgs(t, mgrA, port)
	if err := mgrA.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("first daemon Reconcile: %v", err)
	}
	reapDetachServe(t, statePath)
	pid1, _, _ := helperState(t, statePath)
	killTestService(t, pid1)
	waitFor(t, "the serve to die", func() bool { return !pidAlive(pid1) })
	mgrA.Close()

	mgrB := NewServiceManager(OSCommandRunner(), mgrA.opts)
	recB := &stateRecorder{}
	mgrB.OnState(recB.onState)
	t.Cleanup(mgrB.Close)
	if err := mgrB.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("second daemon Reconcile: %v", err)
	}
	if got := recB.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady}) {
		t.Fatalf("frames = %v, want [starting ready]: a missed probe must spawn", got)
	}
	pid2, port2, _ := helperState(t, statePath)
	if pid2 == pid1 {
		t.Fatalf("witness still names the dead pid %d, want a fresh spawn", pid1)
	}
	if port2 != port {
		t.Errorf("fresh serve bound %d, want the args' fixed port %d", port2, port)
	}
	if ready := requireSvcReady(t, mgrB); ready.HostPort != port {
		t.Errorf("ready HostPort = %d, want %d", ready.HostPort, port)
	}
}

// A registered serve that dies mid-session has no cmd and no exit goroutine
// to speak for it: the next reconcile's hot pass must notice the gone pid,
// report crashed the way onProcExit would have, and respawn in the same pass.
func TestServiceDetach_RegisteredServeDeathIsReportedAndRespawned(t *testing.T) {
	mgrA, _, piece, statePath := newArgsFileFixture(t)
	piece = withDetach(piece)
	port := reservePort(t)
	fixedPortArgs(t, mgrA, port)
	if err := mgrA.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("first daemon Reconcile: %v", err)
	}
	reapDetachServe(t, statePath)
	pid1, _, _ := helperState(t, statePath)
	mgrA.Close()

	mgrB := NewServiceManager(OSCommandRunner(), mgrA.opts)
	recB := &stateRecorder{}
	mgrB.OnState(recB.onState)
	t.Cleanup(mgrB.Close)
	if err := mgrB.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("second daemon Reconcile: %v", err)
	}
	if got := recB.states(); !reflect.DeepEqual(got, []string{stateReady}) {
		t.Fatalf("precondition: frames = %v, want the registration [ready]", got)
	}

	killTestService(t, pid1)
	waitFor(t, "the registered serve to die", func() bool { return !pidAlive(pid1) })
	if err := mgrB.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile over the dead pid: %v", err)
	}
	if got := recB.states(); !reflect.DeepEqual(got, []string{stateReady, stateCrashed, stateStarting, stateReady}) {
		t.Fatalf("frames = %v, want [ready crashed starting ready]: the death must be reported, then respawned", got)
	}
	// The crashed frame names the dead pid: the card's error line is the only
	// surface that explains why the row flipped from ready to starting.
	for _, fr := range recB.list() {
		if fr.st.State == stateCrashed && !strings.Contains(fr.st.Error, fmt.Sprintf("registered pid %d", pid1)) {
			t.Fatalf("crashed frame error = %q, want it to name the dead pid %d", fr.st.Error, pid1)
		}
	}
	pid2, port2, _ := helperState(t, statePath)
	if pid2 == pid1 {
		t.Fatalf("witness still names the dead pid %d, want a respawn", pid1)
	}
	if port2 != port {
		t.Errorf("replacement serve bound %d, want the args' fixed port %d", port2, port)
	}
	if st, ok := mgrB.State("argsvc", "svc"); !ok || st.State != stateReady || st.HostPort != port {
		t.Errorf("State after the respawn = %+v, %v; want ready on %d", st, ok, port)
	}
}

// Registration verifies the pid's executable before trusting the witness: a
// persisted pid that runs a foreign binary (here the test process itself,
// answering on the persisted port) is refused and the boot spawns instead —
// stopProc would otherwise point its group signals at an innocent process.
func TestServiceDetach_RegistrationRefusesForeignPid(t *testing.T) {
	mgr, rec, piece, statePath := newArgsFileFixture(t)
	piece = withDetach(piece)
	// A foreign listener holds the persisted port so the probe would answer,
	// and the witness names a pid whose executable is not the service binary.
	foreign := reservePort(t)
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(foreign))
	if err != nil {
		t.Fatalf("listen on the foreign port: %v", err)
	}
	foreignSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})}
	served := make(chan error, 1)
	go func() { served <- foreignSrv.Serve(ln) }()
	t.Cleanup(func() {
		_ = foreignSrv.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("foreign listener serve = %v, want ErrServerClosed", err)
		}
	})
	// REAL-TIME: the witness's unix stamp is only sane against the wall clock
	writeServiceStateFile(t, "argsvc", fmt.Sprintf(`{"hostPort":%d,"pid":%d,"startedAt":%d}`, foreign, os.Getpid(), time.Now().Unix()))

	port := reservePort(t)
	fixedPortArgs(t, mgr, port)
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	reapDetachServe(t, statePath)
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady}) {
		t.Fatalf("frames = %v, want [starting ready]: a foreign pid must fall to the spawn", got)
	}
	pid, gotPort, _ := helperState(t, statePath)
	if pid == os.Getpid() {
		t.Errorf("witness pid = %d, want a fresh spawn, not the foreign pid", pid)
	}
	if gotPort != port {
		t.Errorf("fresh serve bound %d, want the args' fixed port %d", gotPort, port)
	}
	stFile, err2 := readServiceState(mgr.dataDir("argsvc"))
	if err2 != nil {
		t.Fatalf("readServiceState: %v", err2)
	}
	if stFile.PID != pid || stFile.HostPort != port {
		t.Errorf("state.json witness = pid %d port %d, want the fresh spawn pid %d port %d", stFile.PID, stFile.HostPort, pid, port)
	}
}

// Registration precedes the args-file check on purpose: a config PUT that
// emptied the args file does not kill an already-running serve at boot — the
// probe answers first and the row registers it; the emptied file takes effect
// on the next explicit restart.
func TestServiceDetach_RegistrationPrecedesArgsCheck(t *testing.T) {
	mgrA, _, piece, statePath := newArgsFileFixture(t)
	piece = withDetach(piece)
	port := reservePort(t)
	fixedPortArgs(t, mgrA, port)
	if err := mgrA.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("first daemon Reconcile: %v", err)
	}
	reapDetachServe(t, statePath)
	pid1, _, _ := helperState(t, statePath)
	mgrA.Close()

	mgrB := NewServiceManager(OSCommandRunner(), mgrA.opts)
	recB := &stateRecorder{}
	mgrB.OnState(recB.onState)
	t.Cleanup(mgrB.Close)
	writeSvcArgs(t, mgrB, "") // the config no longer wants a serve
	if err := mgrB.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("second daemon Reconcile: %v", err)
	}
	if got := recB.states(); !reflect.DeepEqual(got, []string{stateReady}) {
		t.Fatalf("frames = %v, want exactly [ready]: the probe answers before the args file is read", got)
	}
	pid2, port2, _ := helperState(t, statePath)
	if pid2 != pid1 || port2 != port {
		t.Errorf("witness = pid %d port %d, want the running serve pid %d port %d kept", pid2, port2, pid1, port)
	}
}

// The exit close skips the kill only for detach: a managed serve dies with
// its daemon, byte-for-byte today's behavior.
func TestServiceCloseSkipsDetachButNotManaged(t *testing.T) {
	t.Run("detach serve survives", func(t *testing.T) {
		mgr, _, piece, statePath := newArgsFileFixture(t)
		piece = withDetach(piece)
		port := reservePort(t)
		fixedPortArgs(t, mgr, port)
		if err := mgr.Reconcile(context.Background(), piece); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		reapDetachServe(t, statePath)
		pid, _, _ := helperState(t, statePath)
		mgr.Close()
		if !pidAlive(pid) {
			t.Fatalf("Close killed the detach serve (pid %d)", pid)
		}
		if result, _ := probeHealth(port, "/health"); result != probeOK {
			t.Errorf("the serve stopped answering on %d after Close: %v", port, result)
		}
	})

	t.Run("managed serve dies", func(t *testing.T) {
		mgr, _, piece, statePath := newArgsFileFixture(t)
		port := reservePort(t)
		fixedPortArgs(t, mgr, port)
		if err := mgr.Reconcile(context.Background(), piece); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		pid, _, _ := helperState(t, statePath)
		mgr.Close()
		waitFor(t, "the managed serve to die", func() bool { return !pidAlive(pid) })
	})

	t.Run("explicit stop still kills a detach serve", func(t *testing.T) {
		mgr, _, piece, statePath := newArgsFileFixture(t)
		piece = withDetach(piece)
		port := reservePort(t)
		fixedPortArgs(t, mgr, port)
		if err := mgr.Reconcile(context.Background(), piece); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		reapDetachServe(t, statePath)
		pid, _, _ := helperState(t, statePath)
		if err := mgr.StopService("argsvc", "svc"); err != nil {
			t.Fatalf("StopService: %v", err)
		}
		waitFor(t, "the detach serve to die", func() bool { return !pidAlive(pid) })
		if st, ok := mgr.State("argsvc", "svc"); !ok || st.State != stateStopped {
			t.Errorf("State after StopService = %+v, %v; want stopped", st, ok)
		}
	})
}

// A config PUT restart over a registered serve: the row's registered record
// is the kill handle, so the old process dies and the rewritten args file's
// fixed port is rebound by the replacement.
func TestServiceDetach_RestartKillsRegisteredServe(t *testing.T) {
	mgrA, _, piece, statePath := newArgsFileFixture(t)
	piece = withDetach(piece)
	port := reservePort(t)
	fixedPortArgs(t, mgrA, port)
	if err := mgrA.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("first daemon Reconcile: %v", err)
	}
	reapDetachServe(t, statePath)
	pid1, _, _ := helperState(t, statePath)
	mgrA.Close()

	mgrB := NewServiceManager(OSCommandRunner(), mgrA.opts)
	recB := &stateRecorder{}
	mgrB.OnState(recB.onState)
	t.Cleanup(mgrB.Close)
	if err := mgrB.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("second daemon Reconcile: %v", err)
	}
	if got := recB.states(); !reflect.DeepEqual(got, []string{stateReady}) {
		t.Fatalf("precondition: frames = %v, want the registration [ready]", got)
	}

	if err := mgrB.Restart("argsvc", "svc"); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	waitFor(t, "the replacement serve on the same port", func() bool {
		pid2, port2, _ := helperState(t, statePath)
		return pid2 > 0 && pid2 != pid1 && port2 == port
	})
	waitFor(t, "the registered serve to die", func() bool { return !pidAlive(pid1) })
	waitFor(t, "the ready state after the restart", func() bool {
		st, ok := mgrB.State("argsvc", "svc")
		return ok && st.State == stateReady && st.HostPort == port
	})
	if got := recB.states(); !reflect.DeepEqual(got, []string{stateReady, stateStarting, stateReady}) {
		t.Errorf("frames = %v, want [ready starting ready]", got)
	}
}

// Each guard clause refuses on its own: a witness that fails any one of the
// registration conditions must fall to the spawn even though the probe would
// answer, so no clause is dead weight the optimizer can fold away.
func registrationGuardCase(t *testing.T, why, witness string, detach bool) {
	mgr, rec, piece, statePath := newArgsFileFixture(t)
	if detach {
		piece = withDetach(piece)
	}
	// The probe listener sits on the witness's hostPort, a DIFFERENT port from
	// the args' fixed spawn port: a listener on the spawn port would starve
	// the real helper of its bind and the health probe would answer 200 to
	// the manager through it, faking a ready that never wrote state.json.
	probePort := reservePort(t)
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(probePort))
	if err != nil {
		t.Fatalf("listen on %d: %v", probePort, err)
	}
	port := reservePort(t)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("probe listener serve = %v, want ErrServerClosed", err)
		}
	})
	// REAL-TIME: the witness's unix stamp is only sane against the wall clock
	writeServiceStateFile(t, "argsvc", fmt.Sprintf(witness, port, os.Getpid(), time.Now().Unix()))
	fixedPortArgs(t, mgr, port)
	if err := mgr.Reconcile(context.Background(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	reapDetachServe(t, statePath)
	if got := rec.states(); !reflect.DeepEqual(got, []string{stateStarting, stateReady}) {
		t.Fatalf("frames = %v, want [starting ready]: %s must fall to the spawn", got, why)
	}
	pid, gotPort, _ := helperState(t, statePath)
	if pid == os.Getpid() {
		t.Errorf("witness pid = %d, want a fresh spawn, not the test process", pid)
	}
	if gotPort != port {
		t.Errorf("fresh serve bound %d, want the args' fixed port %d", gotPort, port)
	}
}

func TestServiceDetach_GuardClauseManagedWitness(t *testing.T) {
	registrationGuardCase(t, "a managed lifecycle never registers", `{"hostPort":%d,"pid":%d,"startedAt":%d}`, false)
}

func TestServiceDetach_GuardClauseWitnessWithoutPid(t *testing.T) {
	registrationGuardCase(t, "a witness without a pid is not a registration", `{"hostPort":%d,"pid":0,"startedAt":%d}`, true)
}

func TestServiceDetach_GuardClauseWitnessWithoutPort(t *testing.T) {
	registrationGuardCase(t, "a witness without a port cannot be probed", `{"hostPort":0,"pid":%d,"startedAt":%d}`, true)
}
