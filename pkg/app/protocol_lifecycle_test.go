package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/plugins"
)

// TestStart_ReloadEnableDisableCyclesProtocolRunner walks one plugin through
// enable→disable→enable on a real Start: the runner exists only between an
// enable and the next disable, the service it declares follows the same
// cycle, and a re-enable boots a fresh VM wired to the Manager's live state.
// This is the integration net for the reload Reconcile: mutate the reload's
// Reconcile call away and the enable's OpenChannel fails with "no provider".
func TestStart_ReloadEnableDisableCyclesProtocolRunner(t *testing.T) {
	home := reloadHome(t, "32k")
	t.Setenv("HOME", home)
	t.Setenv("GBOT_WS_ADDR", "127.0.0.1:0")
	t.Setenv("GBOT_PPROF_ADDR", "off")
	root := filepath.Join(home, ".gbot", "plugins", "apps")
	writeServicesFiles(t, root, map[string]string{"plugin.json": servicesManifest(""), "protocol.js": servicesProtocolBody})
	installFakeBinary(t, filepath.Join(home, ".gbot", "bin"), "oc-fake")
	marker := plugins.DisabledMarkerPath(filepath.Join(home, ".gbot", "plugins"), "apps")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	startInTempProject(t)

	inst, err := Start(Options{NoTUI: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Full Cleanup, not just the LSP shutdown: the re-enabled service is a
	// live child process and its runner a live goja loop — both must die with
	// the test.
	t.Cleanup(inst.Cleanup)

	// Cold start with the marker present: skipDisabled drops apps before any
	// piece loads, so nothing exists — the counterfactual is a runner that
	// was booted anyway and now serves nothing.
	if inst.TransportHub.Connected("apps") {
		t.Fatal("a boot-time-disabled plugin must not have a runner")
	}
	if n := inst.Protocols.Len(); n != 0 {
		t.Fatalf("registry after a disabled boot = %d runners, want 0", n)
	}

	// Enable: the reload boots the runner synchronously, the drain starts the
	// service in its own goroutine.
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if rep := inst.Reloader.Reload(ctx); !rep.Applied {
		t.Fatalf("enable reload failed: %+v", rep)
	}
	if !inst.TransportHub.Connected("apps") {
		t.Fatal("the enabled plugin's runner must be booted (provider registered)")
	}
	runner1, ok := inst.Protocols.Runner("apps")
	if !ok {
		t.Fatal("the registry must track the booted runner")
	}
	sink := &wiringSink{}
	id, err := inst.TransportHub.OpenChannel(sink, "apps")
	if err != nil {
		t.Fatalf("OpenChannel after enable: %v", err)
	}

	// Poll to ready with __probe. The sink stays bound the whole time, so the
	// drain's starting/ready service frames (echoed by the fixture) interleave
	// with probe replies: frames are discriminated by shape — a probe reply is
	// the serviceState object (top-level id, no type), everything else
	// (service frames, null while the drain has not tracked oc yet) is
	// skipped and the cursor advances past it.
	sendProbe := func() { inst.TransportHub.ChannelSend(id, []byte(`{"type":"__probe"}`)) }
	sendProbe()
	deadline := time.Now().Add(3 * time.Second) // REAL-TIME: drain + spawn have no completion signal
	cursor := len(sink.snapshot())              // frames that landed before polling count as consumed
	var reply map[string]any
	for reply == nil && time.Now().Before(deadline) { // REAL-TIME
		frames := sink.snapshot()
		for ; cursor < len(frames); cursor++ {
			var m map[string]any
			if err := json.Unmarshal(frames[cursor][1:], &m); err != nil {
				continue // noise
			}
			if m == nil {
				sendProbe() // null here is only ever a probe reply (service frames are objects, channel_close skips the binary snapshot): re-probe or the poll stalls
				continue
			}
			if _, has := m["id"]; !has {
				continue
			}
			if _, has := m["type"]; has {
				continue // a service frame the fixture echoed back
			}
			if st, _ := m["state"].(string); st != "ready" {
				sendProbe() // starting, or null while untracked: ask again
				continue
			}
			reply = m
			break
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
	if reply == nil {
		t.Fatalf("no ready probe reply within 3s; frames = %s", describeFrames(sink.snapshot()))
	}
	statePath := filepath.Join(home, ".gbot", "bin", "state.json")
	pid, port := readHelperPidPort(t, statePath)
	proxyPort, ok := reply["proxyPort"].(float64)
	if !ok || proxyPort <= 0 {
		t.Fatalf("probe reply proxyPort = %v, want a live port", reply["proxyPort"])
	}
	// The reload-booted runner must carry the Manager's serviceState lookup:
	// a missing SetServiceStateFn shows up as a null or truncated reply here.
	// The live facts (rssBytes/startedAt) are the query path's; their values
	// are asserted as such and dropped before the canonical comparison.
	rss, _ := reply["rssBytes"].(float64)
	if rss <= 0 {
		t.Fatalf("probe reply rssBytes = %v, want the live resident set", reply["rssBytes"])
	}
	startedAt, _ := reply["startedAt"].(float64)
	if startedAt <= 0 || startedAt > float64(time.Now().Unix()) { // REAL-TIME: the unix stamp is only sane against the wall clock
		t.Fatalf("probe reply startedAt = %v, want a fresh unix stamp", reply["startedAt"])
	}
	delete(reply, "rssBytes")
	delete(reply, "startedAt")
	adminToken, runtimeToken := readSecrets(t, home)
	want := map[string]any{
		"id": "oc", "state": "ready",
		"hostPort":  float64(port),
		"proxyPort": proxyPort,
		"env": map[string]any{
			"OOMOL_CONNECT_ADMIN_TOKEN":   adminToken,
			"OOMOL_CONNECT_RUNTIME_TOKEN": runtimeToken,
			"OOMOL_CONNECT_ORIGIN":        "http://127.0.0.1:" + strconv.Itoa(int(proxyPort)),
			"PORT":                        strconv.Itoa(port),
		},
	}
	if !reflect.DeepEqual(reply, want) {
		t.Fatalf("probe reply = %v, want %v", reply, want)
	}

	// Disable: the runner closes inside the reload; the drain stops the
	// service asynchronously, so the process assertions wait for it first.
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if rep := inst.Reloader.Reload(ctx); !rep.Applied {
		t.Fatalf("disable reload failed: %+v", rep)
	}
	if inst.TransportHub.Connected("apps") {
		t.Fatal("the disabled plugin's runner must be closed inside the reload (zombie VM)")
	}
	awaitGone := func() {
		t.Helper()
		d := time.Now().Add(3 * time.Second) // REAL-TIME: the drain has no completion signal
		for {                                // REAL-TIME: polling deadline
			if _, ok := inst.Services.State("apps", "oc"); !ok {
				return // stopTrackedNotIn stopped AND forgot the service
			}
			if time.Now().After(d) { // REAL-TIME
				t.Fatal("the disabled plugin's service was never stopped")
			}
			time.Sleep(5 * time.Millisecond) // REAL-TIME
		}
	}
	awaitGone()
	// Reaching !ok means the stop ran to completion (its return waits for the
	// process to be reaped), so Signal(0) failing here is deterministic.
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("find %d: %v", pid, err)
	}
	if err := proc.Signal(syscall.Signal(0)); err == nil {
		t.Fatalf("helper pid %d still alive after disable", pid)
	} else if !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("Signal(0) on %d = %v, want ESRCH or ErrProcessDone", pid, err)
	}
	// The binding died with the runner: a client frame must reach nothing.
	// (The dropped binding's channel_close is JSON, which wiringSink's binary
	// snapshot never records.)
	before := len(sink.snapshot())
	inst.TransportHub.ChannelSend(id, []byte(`{"type":"x"}`))
	quiet := time.Now().Add(3 * time.Second) // REAL-TIME: the window must exceed any legit reply
	for time.Now().Before(quiet) {           // REAL-TIME
		if got := len(sink.snapshot()); got != before {
			t.Fatalf("frames = %d after a frame to the disabled runner, want still %d", got, before)
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}

	// Re-enable: a fresh VM, never the closed one.
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if rep := inst.Reloader.Reload(ctx); !rep.Applied {
		t.Fatalf("re-enable reload failed: %+v", rep)
	}
	if !inst.TransportHub.Connected("apps") {
		t.Fatal("the re-enabled plugin's runner must be booted again")
	}
	runner2, ok := inst.Protocols.Runner("apps")
	if !ok || runner2 == runner1 {
		t.Fatalf("re-enable reused the runner: %p -> %p (ok=%v), want a fresh VM", runner1, runner2, ok)
	}
	if _, err := inst.TransportHub.OpenChannel(sink, "apps"); err != nil {
		t.Fatalf("OpenChannel after re-enable: %v", err)
	}
}

// readHelperPidPort parses the fake service's {"pid","port"} file (written
// once its listener is bound, so after a ready state it is there).
func readHelperPidPort(t *testing.T, statePath string) (pid, port int) {
	t.Helper()
	var st struct {
		Pid  int `json:"pid"`
		Port int `json:"port"`
	}
	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read the helper state %s: %v", statePath, err)
	}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatalf("parse the helper state %s: %v", statePath, err)
	}
	if st.Pid <= 0 || st.Port <= 0 {
		t.Fatalf("helper state = %+v, want a live pid and port", st)
	}
	return st.Pid, st.Port
}
