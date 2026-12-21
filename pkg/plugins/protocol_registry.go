package plugins

import (
	"log/slog"
	"sort"
	"sync"

	"github.com/liuy/gbot/pkg/transport"
)

// ProtocolRegistry owns the daemon's live protocol runners keyed by plugin
// name. The startup wiring boots it; every reload reconciles it against the
// freshly loaded plugin set (disabled plugins close, re-enabled ones boot a
// fresh VM). Lives beside ProtocolRunner because the reload path (pkg/reload)
// must drive it and cannot import pkg/app.
//
// Concurrency: the mutex guards the map only. SetServiceStateFn applies the
// fn to the runners present at call time, so a Boot racing it can register a
// runner that never receives the fn. Callers must serialize the two —
// production does (SetServiceStateFn runs once in the startup wiring, before
// any reload exists; reloads are single-flighted by the Orchestrator's
// TryLock), and tests must keep the same discipline.
type ProtocolRegistry struct {
	mu      sync.Mutex
	runners map[string]*ProtocolRunner
	hub     *transport.Hub
	// stateFn is handed to every runner, present and future: a runner booted
	// by a late reload must answer host.serviceState exactly like the
	// startup ones (Manager.State is safe for concurrent use).
	stateFn func(plugin, id string) (ServiceState, bool)
	// logTailFn backs host.serviceLogTail with the same wiring rules.
	logTailFn func(plugin, id string, offset int64) (string, int64, bool)
}

// NewProtocolRegistry builds the registry over hub. The hub is created by the
// caller so the startup wiring keeps a single hub instance for transport.
func NewProtocolRegistry(hub *transport.Hub) *ProtocolRegistry {
	return &ProtocolRegistry{runners: make(map[string]*ProtocolRunner), hub: hub}
}

// SetServiceStateFn wires host.serviceState for every runner in the registry
// and every one booted later. Existing runners are updated outside the lock:
// runner.SetServiceStateFn takes the runner's own mutex and Close (called
// under reg.mu by Reconcile) takes the hub lock — nesting those would order
// reg.mu against both.
func (reg *ProtocolRegistry) SetServiceStateFn(fn func(plugin, id string) (ServiceState, bool)) {
	reg.mu.Lock()
	reg.stateFn = fn
	present := make([]*ProtocolRunner, 0, len(reg.runners))
	for _, r := range reg.runners {
		present = append(present, r)
	}
	reg.mu.Unlock()
	for _, r := range present {
		r.SetServiceStateFn(fn)
	}
}

// SetServiceLogTailFn wires host.serviceLogTail with the same discipline as
// SetServiceStateFn.
func (reg *ProtocolRegistry) SetServiceLogTailFn(fn func(plugin, id string, offset int64) (string, int64, bool)) {
	reg.mu.Lock()
	reg.logTailFn = fn
	present := make([]*ProtocolRunner, 0, len(reg.runners))
	for _, r := range reg.runners {
		present = append(present, r)
	}
	reg.mu.Unlock()
	for _, r := range present {
		r.SetServiceLogTailFn(fn)
	}
}

// Boot loads mod into a fresh runner and tracks it. A load failure returns
// the error untouched — the caller owns the logging.
func (reg *ProtocolRegistry) Boot(mod ProtocolModule) (*ProtocolRunner, error) {
	r, err := LoadProtocol(mod, reg.hub)
	if err != nil {
		return nil, err
	}
	reg.mu.Lock()
	reg.runners[mod.Plugin] = r
	fn := reg.stateFn
	lfn := reg.logTailFn
	reg.mu.Unlock()
	if fn != nil {
		r.SetServiceStateFn(fn)
	}
	if lfn != nil {
		r.SetServiceLogTailFn(lfn)
	}
	return r, nil
}

// Reconcile diffs the runners against mods: a plugin that vanished (disabled
// or deleted — skipDisabled drops it before pieces are read) closes its
// runner, a newly present one boots a fresh VM, an already-tracked one keeps
// its runner untouched (no bounce for unrelated reloads). Closes run before
// boots so a re-enabled name never meets its own predecessor.
func (reg *ProtocolRegistry) Reconcile(mods []ProtocolModule) {
	reg.mu.Lock()
	want := make(map[string]ProtocolModule, len(mods))
	for _, m := range mods {
		want[m.Plugin] = m
	}
	var closing []*ProtocolRunner
	for name, r := range reg.runners {
		if _, ok := want[name]; !ok {
			closing = append(closing, r)
			delete(reg.runners, name)
		}
	}
	// Sorted by plugin name: Reconcile is map-driven, and a fixed order keeps
	// the boot sequence and the failure logs reproducible.
	bootNames := make([]string, 0, len(want))
	for name := range want {
		if _, ok := reg.runners[name]; !ok {
			bootNames = append(bootNames, name)
		}
	}
	sort.Strings(bootNames)
	reg.mu.Unlock()

	for _, r := range closing {
		// Close takes the hub lock and the runner mutex — never call it under
		// reg.mu.
		r.Close()
	}
	for _, name := range bootNames {
		if _, err := reg.Boot(want[name]); err != nil {
			// One broken module must not disable the others' live views.
			slog.Warn("plugins: protocol module failed on reload, plugin live view disabled", "plugin", name, "error", err)
		}
	}
}

// Shutdown closes one plugin's runner and forgets it. Returns false when the
// plugin had no runner (already shut down or never booted).
func (reg *ProtocolRegistry) Shutdown(plugin string) bool {
	reg.mu.Lock()
	r, ok := reg.runners[plugin]
	if ok {
		delete(reg.runners, plugin)
	}
	reg.mu.Unlock()
	if ok {
		r.Close()
	}
	return ok
}

// ShutdownAll closes and forgets every runner (daemon exit path).
func (reg *ProtocolRegistry) ShutdownAll() {
	reg.mu.Lock()
	closing := make([]*ProtocolRunner, 0, len(reg.runners))
	for _, r := range reg.runners {
		closing = append(closing, r)
	}
	reg.runners = make(map[string]*ProtocolRunner)
	reg.mu.Unlock()
	for _, r := range closing {
		r.Close()
	}
}

// Notify routes a daemon-authored frame to the named plugin's module. An
// unknown plugin is a no-op: services without a protocol emit state changes
// on every transition, and most plugins have no module.
func (reg *ProtocolRegistry) Notify(plugin, payload string) {
	reg.mu.Lock()
	r, ok := reg.runners[plugin]
	reg.mu.Unlock()
	if !ok {
		return
	}
	r.Notify(payload)
}

// Runner looks one runner up (assertions and tests).
func (reg *ProtocolRegistry) Runner(plugin string) (*ProtocolRunner, bool) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	r, ok := reg.runners[plugin]
	return r, ok
}

// Len reports the tracked runner count (tests and assertions).
func (reg *ProtocolRegistry) Len() int {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return len(reg.runners)
}
