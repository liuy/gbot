package launch

// appsfolder_lookup.go is the platform-neutral half of the shell:AppsFolder
// name resolution (launch_uwp.rs): the entry classification, the
// process-lifetime cache, the bounded single-flight lookup and the match
// passes. It holds no Win32 calls so the logic is testable off-guest;
// appsfolder.go (windows) supplies the COM enumeration behind it.

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/liuy/gbot/pkg/cua/engine"
)

// AppsFolderKind mirrors engine.AppsFolderKind (the backend bridges them).
type AppsFolderKind int

const (
	AppsFolderMiss AppsFolderKind = iota
	AppsFolderPackaged
	AppsFolderShell
)

// appsFolderLookupTimeout bounds the caller's wait on the cold AppsFolder
// COM walk: it can stop making progress when its interactive shell broker
// is unhealthy.
const appsFolderLookupTimeout = 4 * time.Second

// appsFolderLookupRecoveryCooldown keeps a hot retry loop from immediately
// re-entering the broker a timed-out worker just left.
const appsFolderLookupRecoveryCooldown = 30 * time.Second

// appsFolderEntry is one shell:AppsFolder row. LowerName is the display
// name lowercased once at enumeration: the prefix pass runs over every
// cached entry on every lookup, and a fresh lowercase per entry per call
// would allocate a few hundred strings per resolve.
type appsFolderEntry struct {
	Aumid       string
	DisplayName string
	LowerName   string
}

// appsFolderTarget is one resolved lookup hit.
type appsFolderTarget struct {
	target string
	kind   AppsFolderKind
}

// appsFolderLookupError is why a display-name lookup could not produce a
// definitive answer.
type appsFolderLookupError int

const (
	appsFolderTimeout appsFolderLookupError = iota + 1
	appsFolderBusy
	appsFolderUnavailable
)

// Error renders the cause for launch_app's "temporarily unavailable"
// refusal.
func (e appsFolderLookupError) Error() string {
	switch e {
	case appsFolderTimeout:
		return fmt.Sprintf("Windows did not respond to the shell:AppsFolder query within %ds",
			int(appsFolderLookupTimeout.Seconds()))
	case appsFolderBusy:
		return "a prior Windows shell lookup is still running or cooling down"
	default:
		return "the Windows shell lookup worker failed"
	}
}

// classifyAppsFolderAppID ports classify_apps_folder_app_id: PKEY_AppUserModel_ID
// is exposed by packaged and desktop apps alike, and only the
// `{PackageFamilyName}!{ApplicationId}` shape is accepted by
// IApplicationActivationManager — every other id goes back to the shell
// namespace that supplied it, through its shell:AppsFolder parsing path.
func classifyAppsFolderAppID(appID string) (string, AppsFolderKind) {
	if engine.IsAUMID(appID) {
		return appID, AppsFolderPackaged
	}
	return `shell:AppsFolder\` + appID, AppsFolderShell
}

// appsFolderCache is the process-lifetime snapshot of shell:AppsFolder.
// Enumeration is slow (~200ms cold: a few hundred entries, each
// round-tripping the shell namespace), so the result is kept until the
// daemon exits. The pid ActivateApplication returns is real regardless of
// staleness; the only cost is that an app installed after the daemon
// started stays invisible to name-based lookup until a restart — the
// explicit aumid always works.
var appsFolderCache struct {
	sync.RWMutex
	entries []appsFolderEntry
	loaded  bool
}

// loadOrGetCache ports load_or_get_cache: the cached snapshot, else a fresh
// enumeration stored on first sight. An enumeration error is the empty set
// — and is cached like any other result, as upstream's unwrap_or_default
// does. Two racing cold callers both enumerate; the second's result is
// discarded (read-only work, no correctness hazard).
func loadOrGetCache(enumerate func() ([]appsFolderEntry, error)) []appsFolderEntry {
	appsFolderCache.RLock()
	loaded, entries := appsFolderCache.loaded, appsFolderCache.entries
	appsFolderCache.RUnlock()
	if loaded {
		return entries
	}
	fresh, _ := enumerate()
	appsFolderCache.Lock()
	if !appsFolderCache.loaded {
		appsFolderCache.entries, appsFolderCache.loaded = fresh, true
	}
	appsFolderCache.Unlock()
	return fresh
}

// resolveAppsFolderTargetByName ports resolve_apps_folder_target_by_name:
// an exact case-insensitive display-name match, then the shortest
// case-insensitive prefix match on the display name. `.exe` is stripped
// first so the Win32 idiom resolves identically. False = no entry matches;
// the caller falls back to ShellExecuteExW's PATH/association lookup.
func resolveAppsFolderTargetByName(entries []appsFolderEntry, displayName string) (appsFolderTarget, bool) {
	query := strings.ToLower(strings.TrimSpace(displayName))
	if query == "" {
		return appsFolderTarget{}, false
	}
	query = strings.TrimSuffix(query, ".exe")
	for _, e := range entries {
		if equalFoldASCII(e.DisplayName, query) {
			target, kind := classifyAppsFolderAppID(e.Aumid)
			return appsFolderTarget{target: target, kind: kind}, true
		}
	}
	var best *appsFolderEntry
	for i := range entries {
		e := &entries[i]
		if !strings.HasPrefix(e.LowerName, query) {
			continue
		}
		if best == nil || len(e.DisplayName) < len(best.DisplayName) {
			best = e
		}
	}
	if best == nil {
		return appsFolderTarget{}, false
	}
	target, kind := classifyAppsFolderAppID(best.Aumid)
	return appsFolderTarget{target: target, kind: kind}, true
}

// equalFoldASCII reports ASCII-only case-insensitive equality (Rust's
// eq_ignore_ascii_case): non-ASCII letters compare exactly.
func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// appsFolderEnumerate is the COM walk behind the cache; appsfolder.go
// installs the real one on windows (a non-Windows build has no shell to
// walk and answers the miss its callers expect).
var appsFolderEnumerate = func() ([]appsFolderEntry, error) {
	return nil, errors.New("shell:AppsFolder enumeration is windows-only")
}

// appsFolderLookupGate is the process-wide bound for the uncancellable
// shell:AppsFolder COM walk.
var appsFolderLookupGate = newSingleFlight(appsFolderLookupRecoveryCooldown)

// resolveAppsFolderTargetBounded ports resolve_apps_folder_target_by_name_bounded:
// the cached resolution behind the gate, so an unhealthy shell broker
// cannot wedge the tool stream and retries fail fast instead of piling up
// abandoned workers.
func resolveAppsFolderTargetBounded(displayName string) (appsFolderTarget, error) {
	hit, err := runAppsFolderLookup(appsFolderLookupGate, appsFolderLookupTimeout, func() appsFolderTarget {
		target, _ := resolveAppsFolderTargetByName(loadOrGetCache(appsFolderEnumerate), displayName)
		return target
	})
	switch {
	case errors.Is(err, appsFolderTimeout):
		slog.Warn("shell:AppsFolder name lookup exceeded its bound; keeping its worker single-flight until COM returns",
			"timeout_ms", appsFolderLookupTimeout.Milliseconds())
	case errors.Is(err, appsFolderBusy):
		slog.Debug("shell:AppsFolder name lookup skipped while a prior lookup is running or cooling down")
	}
	return hit, err
}

// runAppsFolderLookup runs work behind the gate under the caller's timeout
// (upstream run_apps_folder_lookup). A timed-out worker keeps the gate
// until its COM call actually returns.
func runAppsFolderLookup[T any](gate *singleFlight, timeout time.Duration, work func() T) (T, error) {
	var zero T
	permit := gate.tryAcquire()
	if permit == nil {
		return zero, appsFolderBusy
	}
	deadline := permit.deadline()
	type outcome struct {
		value    T
		panicked error
	}
	ch := make(chan outcome, 1)
	go func() {
		// Registered first so it runs last: the gate stays closed until work
		// has fully returned. On the success path the caller has usually
		// already released, and this is an idempotent busy=false (same
		// generation); on the timeout path this is the release that starts
		// the cooldown when the uncancellable call finally returns.
		defer permit.release()
		defer func() {
			if r := recover(); r != nil {
				ch <- outcome{panicked: fmt.Errorf("%v", r)}
			}
		}()
		value := work()
		if permit.didTimeOut() {
			slog.Warn("shell:AppsFolder lookup worker returned after its caller timed out; cooling down before retry")
		}
		ch <- outcome{value: value}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case out := <-ch:
		// The caller releases the gate itself: the worker's deferred release
		// only runs when the worker is next scheduled, and under load that
		// quantum can arrive arbitrarily late — every back-to-back lookup in
		// the gap was refused Busy. The outcome proves work() has fully
		// returned (the worker sends it last), so reopening now cannot let a
		// second worker overlap the first. release validates generation
		// ownership, so the worker's deferred release stays harmless.
		permit.release()
		if out.panicked != nil {
			slog.Warn("shell:AppsFolder lookup worker failed", "error", out.panicked)
			return zero, appsFolderUnavailable
		}
		return out.value, nil
	case <-timer.C:
		// Starts the cooldown even when the worker returned between the
		// deadline firing and this call.
		deadline.expire()
		return zero, appsFolderTimeout
	}
}

// singleFlight is a process-wide admission gate for blocking platform calls
// that cannot be cancelled once they start (cua-driver-core single_flight.rs).
// A caller that gives up on a timed-out worker cannot stop it, so the worker
// keeps the gate until its call actually returns and retries fail fast
// instead of stranding one more worker per attempt. Once a timed-out worker
// returns, a cooldown keeps a hot retry loop out of the same unhealthy
// provider. The gate owns admission only; each caller keeps its own worker,
// deadline and error type.
type singleFlight struct {
	mu       sync.Mutex
	busy     bool      // a worker holds the gate
	timedOut bool      // the worker's caller gave up on it (it still holds the gate)
	cooling  time.Time // a timed-out worker returned: refused until this time (zero = open)
	cooldown time.Duration
	gen      uint64 // admission generation: only the current permit's release reopens the gate
}

func newSingleFlight(cooldown time.Duration) *singleFlight {
	return &singleFlight{cooldown: cooldown}
}

// sfPermit owns the gate for one worker; release reopens it.
type sfPermit struct {
	gate     *singleFlight
	gen      uint64
	timedOut *atomic.Bool
}

// sfDeadline is the caller's handle for giving up on its worker.
type sfDeadline struct {
	gate     *singleFlight
	timedOut *atomic.Bool
}

// tryAcquire admits one worker, or answers nil while another worker holds
// the gate or the recovery cooldown is running.
func (g *singleFlight) tryAcquire() *sfPermit {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.busy || time.Now().Before(g.cooling) {
		return nil
	}
	g.gen++
	g.busy, g.timedOut = true, false
	return &sfPermit{gate: g, gen: g.gen, timedOut: new(atomic.Bool)}
}

// isInFlight reports whether a worker currently holds the gate.
func (g *singleFlight) isInFlight() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.busy
}

func (g *singleFlight) afterTimeout() time.Time {
	if g.cooldown == 0 {
		return time.Time{}
	}
	return time.Now().Add(g.cooldown)
}

func (p *sfPermit) deadline() sfDeadline {
	return sfDeadline{gate: p.gate, timedOut: p.timedOut}
}

// didTimeOut reports whether the caller gave up on this worker.
func (p *sfPermit) didTimeOut() bool { return p.timedOut.Load() }

// release reopens the gate, or starts the cooldown when the caller's
// deadline expired before the worker returned. Ownership is validated
// against the gate's admission generation, which is what makes the
// success-path double release safe: the caller releases as soon as it holds
// the outcome, and the worker's deferred release follows — both are the
// same permit, so both see the same generation and the second busy=false is
// an idempotent no-op. A stale permit's release (a new worker was admitted
// in between) no-ops instead of clobbering the new worker's gate. The
// generation check also keeps the caller's release unconditionally
// effective: a once-flag here would let the worker's in-flight deferred
// release claim the release while it is still parked on a contended mutex,
// leaving the gate closed past the caller's return — the same late-release
// window this caller-release fixes, under a different disguise.
func (p *sfPermit) release() {
	g := p.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gen != p.gen {
		return
	}
	if g.timedOut {
		g.busy, g.timedOut, g.cooling = false, false, g.afterTimeout()
		return
	}
	g.busy = false
}

// expire marks the caller's deadline: the worker sees it, and the gate is
// marked so the worker's return starts the cooldown. A worker that already
// returned has reopened the gate, so the cooldown starts now instead.
func (d sfDeadline) expire() {
	d.timedOut.Store(true)
	g := d.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.busy {
		g.timedOut = true
		return
	}
	g.cooling = g.afterTimeout()
}
