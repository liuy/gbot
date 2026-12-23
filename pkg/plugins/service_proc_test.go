package plugins

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMergeEnv_LastWins(t *testing.T) {
	base := []string{"A=1", "B=2", "C=3"}
	overrides := []string{"A=9", "D=4"}
	got := mergeEnv(base, overrides)
	want := []string{"B=2", "C=3", "A=9", "D=4"}
	if len(got) != len(want) {
		t.Fatalf("mergeEnv = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("mergeEnv[%d] = %q, want %q (full: %q)", i, got[i], want[i], got)
		}
	}
	count := 0
	for _, kv := range got {
		if kv == "A=9" || kv == "A=1" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("A appears %d times in %q, want exactly once", count, got)
	}
	if got := mergeEnv(nil, []string{"X=1"}); len(got) != 1 || got[0] != "X=1" {
		t.Errorf("mergeEnv(nil, [X=1]) = %q, want [X=1]", got)
	}
	if got := mergeEnv([]string{"X=1"}, nil); len(got) != 1 || got[0] != "X=1" {
		t.Errorf("mergeEnv([X=1], nil) = %q, want [X=1]", got)
	}
}

func TestStartServiceProc_MissingBinary(t *testing.T) {
	log, err := openCappedLog(filepath.Join(t.TempDir(), "service.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	missing := filepath.Join(t.TempDir(), exeName("no-such-svc", "goos"))
	_, err = startServiceProc(missing, nil, nil, t.TempDir(), log, true)
	if err == nil {
		t.Fatal("startServiceProc must fail for a missing binary")
	}
	if !strings.HasPrefix(err.Error(), "start "+missing+":") {
		t.Errorf("error = %q, want it to start with %q", err.Error(), "start "+missing+":")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error %v must keep the not-exist cause reachable", err)
	}
}

// A process that already exited has nothing to terminate; the stop returns as
// soon as its Wait has landed and the recorded status is the real one.
// The child runs with the service directory as its cwd: relative paths it
// writes land beside its log, not wherever the daemon happened to start.
func TestStartServiceProc_RunsInItsCwd(t *testing.T) {
	p, log, _ := spawnFakeService(t, "")
	if want := filepath.Dir(log.path); p.cmd.Dir != want {
		t.Errorf("cmd.Dir = %q, want %q", p.cmd.Dir, want)
	}
}

func TestStopProc_AlreadyExited(t *testing.T) {
	p, _, statePath := spawnFakeService(t, "exit")
	<-p.done
	returned := make(chan struct{})
	go func() {
		stopProc(p, 5*time.Second)
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second): // REAL-TIME: an exited process must not sit out the grace period
		t.Fatal("stopProc waited on an already-exited process")
	}
	if got := p.exitStatus(); got != "exit status 1" {
		t.Errorf("exitStatus() = %q, want exit status 1", got)
	}
	if p.alive() {
		t.Error("alive() = true after the exit")
	}
	if got := p.log.Tail(); got != "boom\n" {
		t.Errorf("Tail() = %q, want boom\\n: stderr shares the log", got)
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Errorf("the exit mode acts before the listener; state file err = %v, want not-exist", err)
	}
}

// The spawn-site predicate is a one-liner, but its negation would kill the
// detach serve on every daemon restart — the e440ddb4 guarantee. Pin both
// branches so the inline expression cannot drift from the gate contract.
func TestOrphanKillForFollowsLifecycle(t *testing.T) {
	if !orphanKillFor(&ServiceSpec{}) {
		t.Error("orphanKillFor(empty) = false, want true: empty lifecycle reads as managed")
	}
	if orphanKillFor(&ServiceSpec{Lifecycle: lifecycleDetach}) {
		t.Error("orphanKillFor(detach) = true, want false: detach survives daemon death")
	}
}
