package plugins

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/transport"
)

// writeRegMod is writeMod with a caller-chosen plugin name: the registry keys
// runners by name, so its tests need distinct names in one registry.
func writeRegMod(t *testing.T, name, body string) ProtocolModule {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "protocol.js")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return ProtocolModule{Plugin: name, RootPath: dir, Path: path}
}

// regEnv bundles the registry under test with its hub and a bound sink.
type regEnv struct {
	reg  *ProtocolRegistry
	hub  *transport.Hub
	sink *testSink
}

func newRegEnv(t *testing.T) *regEnv {
	t.Helper()
	hub := transport.New()
	reg := NewProtocolRegistry(hub)
	t.Cleanup(func() {
		reg.ShutdownAll()
		hub.Close()
	})
	return &regEnv{reg: reg, hub: hub}
}

// open binds a client pipe to the named plugin and returns the channel id.
func (e *regEnv) open(t *testing.T, plugin string) uint8 {
	t.Helper()
	e.sink = &testSink{}
	id, err := e.hub.OpenChannel(e.sink, plugin)
	if err != nil {
		t.Fatalf("OpenChannel(%s): %v", plugin, err)
	}
	return id
}

// send pushes a client frame into the plugin's pipe.
func (e *regEnv) send(id uint8, payload string) {
	e.hub.ChannelSend(id, []byte(payload))
}

// requireProbeReply asserts frames[n-1] is exactly the JSON object want with
// the channel id prefix — the field-by-field shape a weak Contains would blur.
func requireProbeReply(t *testing.T, frames []string, n int, id uint8, want map[string]any) {
	t.Helper()
	if len(frames) != n {
		t.Fatalf("frames = %q, want exactly %d", frames, n)
	}
	f := frames[n-1]
	if len(f) < 1 || f[0] != id {
		t.Fatalf("frame %q must carry channel id %d", f, id)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(f[1:]), &got); err != nil {
		t.Fatalf("frame payload %q is not a JSON object: %v", f[1:], err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("probe reply = %v, want %v", got, want)
	}
}

// regStateFn is the ready-oc lookup the probe module answers with.
func regStateFn(t *testing.T, plugin, id string) func(string, string) (ServiceState, bool) {
	t.Helper()
	return func(p, sid string) (ServiceState, bool) {
		if p != plugin || sid != id {
			t.Errorf("serviceState(%q, %q), want (%q, %q)", p, sid, plugin, id)
		}
		return ServiceState{ID: id, State: "ready", HostPort: 1234}, true
	}
}

const regProbeBody = `
var ch = host.channel('p')
ch.onMessage(function(m) { ch.send(JSON.stringify(host.serviceState('oc'))) })
`

// Boot must both track the runner and pre-wire the service-state fn onto it:
// a registry-booted runner that answers serviceState with null is the
// production bug that leaves a re-enabled panel stuck on "starting" forever.
func TestRegistryBootTracksAndWiresServiceState(t *testing.T) {
	e := newRegEnv(t)
	e.reg.SetServiceStateFn(regStateFn(t, "p", "oc"))
	if _, err := e.reg.Boot(writeRegMod(t, "p", regProbeBody)); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	id := e.open(t, "p")
	e.send(id, "__probe")
	frames := e.sink.waitFrames(1, 3*time.Second)
	requireProbeReply(t, frames, 1, id, map[string]any{"id": "oc", "state": "ready", "hostPort": float64(1234)})
}

// The fn is set after boot in the startup wiring (wireTransport runs before
// wireServices), so SetServiceStateFn must reach runners already in the map —
// storing it for future boots only would leave the startup runners answering
// null forever.
func TestRegistrySetServiceStateFnReachesExistingRunners(t *testing.T) {
	e := newRegEnv(t)
	if _, err := e.reg.Boot(writeRegMod(t, "p", regProbeBody)); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	id := e.open(t, "p")
	e.send(id, "__probe")
	frames := e.sink.waitFrames(1, 3*time.Second)
	if len(frames) != 1 || frames[0][1:] != "null" {
		t.Fatalf("frames = %q, want exactly one null reply (no fn set yet)", frames)
	}
	e.reg.SetServiceStateFn(regStateFn(t, "p", "oc"))
	e.send(id, "__probe")
	frames = e.sink.waitFrames(2, 3*time.Second)
	requireProbeReply(t, frames, 2, id, map[string]any{"id": "oc", "state": "ready", "hostPort": float64(1234)})
}

// Shutdown must unregister from the map AND close the runner: keeping the
// runner in the map lets it receive frames after Close (zombie), forgetting
// it without Close leaks the hub provider.
func TestRegistryShutdownUnregistersAndCloses(t *testing.T) {
	e := newRegEnv(t)
	if _, err := e.reg.Boot(writeRegMod(t, "p", `var ch = host.channel('p')`)); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if !e.hub.Connected("p") {
		t.Fatal("setup: the booted runner must register its provider")
	}
	if got := e.reg.Shutdown("p"); !got {
		t.Fatal("Shutdown = false, want true for a tracked plugin")
	}
	if e.hub.Connected("p") {
		t.Fatal("Shutdown must close the runner (provider unregistered)")
	}
	if _, ok := e.reg.Runner("p"); ok {
		t.Fatal("Runner must forget the shut-down plugin")
	}
	if got := e.reg.Shutdown("p"); got {
		t.Fatal("second Shutdown = true, want false (map delete is what makes it idempotent)")
	}
}

// Notify must route by plugin name — a plugin with no module (most of them)
// emits state changes on every transition, so a miss must be a silent no-op,
// not a panic or a frame delivered to someone else.
func TestRegistryNotifyRoutesAndSkipsUnknown(t *testing.T) {
	e := newRegEnv(t)
	if _, err := e.reg.Boot(writeRegMod(t, "p", `
var ch = host.channel('p')
ch.onMessage(function(m) { ch.send(m) })
`)); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	id := e.open(t, "p")
	e.reg.Notify("p", "hello")
	frames := e.sink.waitFrames(1, 3*time.Second)
	if len(frames) != 1 || frames[0][0] != id || frames[0][1:] != "hello" {
		t.Fatalf("frames = %q, want exactly one %d|hello", frames, id)
	}
	e.reg.Notify("ghost", "x")
	if frames := e.sink.waitFrames(2, 150*time.Millisecond); len(frames) != 1 {
		t.Fatalf("frames after the unknown-plugin Notify = %d, want still 1", len(frames))
	}
}

// Reconcile is a diff, not a rebuild: a plugin absent from the wanted set
// closes, a new one boots, and an untouched one keeps its exact runner (an
// unrelated reload must not bounce the terminal's VM and kill its sessions).
func TestRegistryReconcileDiff(t *testing.T) {
	e := newRegEnv(t)
	mods := map[string]ProtocolModule{
		"a": writeRegMod(t, "a", `var ch = host.channel('a')`),
		"b": writeRegMod(t, "b", `var ch = host.channel('b')`),
		"c": writeRegMod(t, "c", `var ch = host.channel('c')`),
	}
	if _, err := e.reg.Boot(mods["a"]); err != nil {
		t.Fatalf("Boot a: %v", err)
	}
	runnerB, err := e.reg.Boot(mods["b"])
	if err != nil {
		t.Fatalf("Boot b: %v", err)
	}
	e.reg.Reconcile([]ProtocolModule{mods["b"], mods["c"]})
	if e.hub.Connected("a") {
		t.Fatal("the dropped plugin's runner must be closed (provider unregistered)")
	}
	gotB, ok := e.reg.Runner("b")
	if !ok || gotB != runnerB {
		t.Fatalf("Runner(b) = %p, %v; want the same %p pointer (no bounce)", gotB, ok, runnerB)
	}
	if !e.hub.Connected("c") {
		t.Fatal("the newly enabled plugin must be booted")
	}
	if got := e.reg.Len(); got != 2 {
		t.Fatalf("Len = %d, want 2", got)
	}
}

// Reconciling the same set twice must be a no-op: repeated enables must not
// churn VMs (every boot drops the module's connections and timers).
func TestRegistryReconcileIdempotent(t *testing.T) {
	e := newRegEnv(t)
	mods := []ProtocolModule{
		writeRegMod(t, "a", `var ch = host.channel('a')`),
		writeRegMod(t, "b", `var ch = host.channel('b')`),
	}
	e.reg.Reconcile(mods)
	before := map[string]*ProtocolRunner{"a": nil, "b": nil}
	for name := range before {
		r, ok := e.reg.Runner(name)
		if !ok {
			t.Fatalf("setup: runner %s missing after the first reconcile", name)
		}
		before[name] = r
	}
	e.reg.Reconcile(mods)
	if got := e.reg.Len(); got != 2 {
		t.Fatalf("Len = %d after the second reconcile, want 2", got)
	}
	for name, want := range before {
		r, ok := e.reg.Runner(name)
		if !ok || r != want {
			t.Fatalf("Runner(%s) changed across the identical reconcile: %p -> %p, %v", name, want, r, ok)
		}
		if !e.hub.Connected(name) {
			t.Fatalf("%s must stay connected across the identical reconcile", name)
		}
	}
}

// regLogRec captures one slog record with its attrs: the registry's failure
// warn must name the plugin, and the capture in host_test.go records only
// messages.
type regLogRec struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type regLogHandler struct {
	mu   sync.Mutex
	recs []regLogRec
}

func (h *regLogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *regLogHandler) Handle(_ context.Context, r slog.Record) error {
	rec := regLogRec{level: r.Level, msg: r.Message, attrs: map[string]any{}}
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	h.recs = append(h.recs, rec)
	h.mu.Unlock()
	return nil
}

func (h *regLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *regLogHandler) WithGroup(string) slog.Handler      { return h }

func (h *regLogHandler) find(msg string) []regLogRec {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []regLogRec
	for _, rec := range h.recs {
		if rec.msg == msg {
			out = append(out, rec)
		}
	}
	return out
}

// One broken module must degrade alone: the reconcile continues with the
// remaining modules and logs exactly one warn per broken plugin, in the
// documented sorted-by-name order (the boot list is map-driven, so the sort
// is the only thing making the sequence reproducible).
func TestRegistryReconcileBootFailureWarnsAndSkips(t *testing.T) {
	h := &regLogHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })
	e := newRegEnv(t)
	brokenNames := []string{"zulu", "alpha", "mike", "bravo", "charlie", "delta"}
	mods := []ProtocolModule{writeRegMod(t, "good", `host.log('up')`)}
	for _, name := range brokenNames {
		mods = append(mods, writeRegMod(t, name, `throw new Error('boom')`))
	}
	e.reg.Reconcile(mods)
	if !e.hub.Connected("good") {
		t.Fatal("the good module must be booted despite the broken ones")
	}
	for _, name := range brokenNames {
		if e.hub.Connected(name) {
			t.Errorf("the broken module %s must not leave a provider registered", name)
		}
	}
	if got := e.reg.Len(); got != 1 {
		t.Fatalf("Len = %d, want 1", got)
	}
	const warn = "plugins: protocol module failed on reload, plugin live view disabled"
	fails := h.find(warn)
	if len(fails) != len(brokenNames) {
		t.Fatalf("reconcile failure warnings = %d, want exactly %d", len(fails), len(brokenNames))
	}
	gotNames := make([]string, 0, len(fails))
	for _, rec := range fails {
		if rec.level != slog.LevelWarn {
			t.Errorf("warning level = %v, want WARN", rec.level)
		}
		name, _ := rec.attrs["plugin"].(string)
		gotNames = append(gotNames, name)
		if rec.attrs["error"] == nil {
			t.Errorf("the warning for %s must carry the underlying error", name)
		}
	}
	sorted := append([]string(nil), brokenNames...)
	sort.Strings(sorted)
	if !reflect.DeepEqual(gotNames, sorted) {
		t.Fatalf("failure warnings in order %v, want the sorted %v", gotNames, sorted)
	}
}

// ShutdownAll is Cleanup's teardown: every runner must be closed (unregistered)
// and forgotten, or the exit path leaks goja loops and hub providers.
func TestRegistryShutdownAllClosesEverything(t *testing.T) {
	e := newRegEnv(t)
	for _, name := range []string{"a", "b"} {
		if _, err := e.reg.Boot(writeRegMod(t, name, `var ch = host.channel('`+name+`')`)); err != nil {
			t.Fatalf("Boot %s: %v", name, err)
		}
	}
	e.reg.ShutdownAll()
	if n := e.reg.Len(); n != 0 {
		t.Fatalf("Len = %d after ShutdownAll, want 0", n)
	}
	for _, name := range []string{"a", "b"} {
		if e.hub.Connected(name) {
			t.Errorf("%s still connected after ShutdownAll", name)
		}
	}
}

// Reader and writer goroutines hammer the registry at once: the map is
// mutex-guarded, so -race must stay silent and b must never vanish (an
// unlock-before-read regression in the accessors races Boot's writes here).
func TestRegistryConcurrentAccess(t *testing.T) {
	e := newRegEnv(t)
	mods := map[string]ProtocolModule{
		"a": writeRegMod(t, "a", `var ch = host.channel('a')`),
		"b": writeRegMod(t, "b", `var ch = host.channel('b')`),
	}
	if _, err := e.reg.Boot(mods["b"]); err != nil {
		t.Fatalf("Boot b: %v", err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		// One full Boot+Shutdown pair per iteration: exiting at any point
		// leaves "a" untracked, so the post-churn Len assertion is exact.
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := e.reg.Boot(mods["a"]); err != nil {
				t.Errorf("Boot a: %v", err)
				return
			}
			e.reg.Shutdown("a")
		}
	})
	deadline := time.Now().Add(150 * time.Millisecond) // REAL-TIME: race detection needs concurrent access, not a schedule
	for time.Now().Before(deadline) {                  // REAL-TIME
		if _, ok := e.reg.Runner("b"); !ok {
			t.Errorf("Runner(b) vanished while a churned")
			break
		}
		_ = e.reg.Len()
	}
	close(stop)
	wg.Wait()
	if e.reg.Len() != 1 {
		t.Fatalf("Len = %d after the churn, want 1 (b untouched)", e.reg.Len())
	}
}
