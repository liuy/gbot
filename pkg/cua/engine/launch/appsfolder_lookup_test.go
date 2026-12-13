package launch

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// appsfolder_lookup_test.go pins the platform-neutral AppsFolder resolution
// off-guest: the classification, both match passes, the cache and the
// bounded single-flight lookup.

func resetAppsFolderCache(t *testing.T) {
	t.Helper()
	appsFolderCache.Lock()
	appsFolderCache.entries, appsFolderCache.loaded = nil, false
	appsFolderCache.Unlock()
}

// slogCapture records what the default logger emits so the refusal
// diagnostics (the only trace a timed-out AppsFolder worker leaves behind)
// can be pinned without scraping terminal output.
type slogCapture struct {
	mu      sync.Mutex
	records []slog.Record
}

func newSlogCapture(t *testing.T) *slogCapture {
	t.Helper()
	c := &slogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(c))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return c
}

func (c *slogCapture) Enabled(context.Context, slog.Level) bool { return true }

func (c *slogCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.records = append(c.records, r)
	return nil
}

func (c *slogCapture) WithAttrs([]slog.Attr) slog.Handler { return c }

func (c *slogCapture) WithGroup(string) slog.Handler { return c }

// has reports whether exactly this level+message pair was captured.
func (c *slogCapture) has(level slog.Level, msg string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.records {
		if r.Level == level && r.Message == msg {
			return true
		}
	}
	return false
}

func TestClassifyAppsFolderAppID(t *testing.T) {
	const aumid = "Microsoft.WindowsNotepad_8wekyb3d8bbwe!App"
	if target, kind := classifyAppsFolderAppID(aumid); target != aumid || kind != AppsFolderPackaged {
		t.Fatalf("packaged id = (%q, %v), want (%q, AppsFolderPackaged)", target, kind, aumid)
	}
	if target, kind := classifyAppsFolderAppID("MSEdge"); target != `shell:AppsFolder\MSEdge` || kind != AppsFolderShell {
		t.Fatalf("desktop id = (%q, %v), want the shell:AppsFolder parsing path", target, kind)
	}
}

func TestResolveAppsFolderTargetByName(t *testing.T) {
	const (
		notepad    = "Microsoft.WindowsNotepad_8wekyb3d8bbwe!App"
		calculator = "Microsoft.WindowsCalculator_8wekyb3d8bbwe!App"
		paint      = "Microsoft.Paint_8wekyb3d8bbwe!App"
		calcPlus   = `shell:AppsFolder\Contoso.CalcPlus_arandom`
		edge       = `shell:AppsFolder\MSEdge`
		notepadAcc = "Contoso.Notepad_8wekyb3d8bbwe!App"
	)
	entries := []appsFolderEntry{
		{Aumid: calculator, DisplayName: "Calculator", LowerName: "calculator"},
		{Aumid: "Contoso.CalcPlus_arandom", DisplayName: "Calculator Plus", LowerName: "calculator plus"},
		{Aumid: notepad, DisplayName: "Notepad", LowerName: "notepad"},
		{Aumid: "MSEdge", DisplayName: "Microsoft Edge", LowerName: "microsoft edge"},
		{Aumid: paint, DisplayName: "Éditeur Paint", LowerName: "éditeur paint"},
		// "NotÉpad" and "Notépad" lower to the same bytes, but the exact
		// pass folds ASCII only, so only the é twin is an exact hit; the É
		// row leads the equal-length prefix field and is what a dead exact
		// pass resolves through the prefix pass.
		{Aumid: "Contoso.Note_arandom", DisplayName: "NotÉpad", LowerName: "notépad"},
		{Aumid: notepadAcc, DisplayName: "Notépad", LowerName: "notépad"},
	}
	rows := []struct {
		name   string
		target string
		kind   AppsFolderKind
		ok     bool
	}{
		{"Notepad", notepad, AppsFolderPackaged, true},
		{"  NOTEPAD ", notepad, AppsFolderPackaged, true},  // trimmed, ASCII case folded
		{"notepad.exe", notepad, AppsFolderPackaged, true}, // the Win32 idiom
		{"calc", calculator, AppsFolderPackaged, true},     // the shortest display name wins
		{"calculator p", calcPlus, AppsFolderShell, true},  // a desktop registration takes the shell path
		{"Microsoft Edge", edge, AppsFolderShell, true},
		{"microsoft e", edge, AppsFolderShell, true},
		// The exact hit beats the first-enumerated equal-length prefix hit:
		// only the é twin folds equal, so a dead exact pass falls back to
		// the prefix pass and resolves the É row above.
		{"NOTÉPAD", notepadAcc, AppsFolderPackaged, true},
		// The exact pass folds ASCII only; the prefix pass matches on the
		// lowercased display name, so a non-ASCII name resolves there.
		{"ÉDITEUR PAINT", paint, AppsFolderPackaged, true},
		{"éditeur", paint, AppsFolderPackaged, true},
		// Display names only: an AUMID prefix never matches.
		{"WindowsNotepad", "", AppsFolderMiss, false},
		{"zzz", "", AppsFolderMiss, false},
		{"", "", AppsFolderMiss, false},
		{"   ", "", AppsFolderMiss, false},
		// The `.exe`-only idiom strips to the empty prefix, which every
		// display name carries: the shortest one wins, as upstream.
		{".exe", notepad, AppsFolderPackaged, true},
	}
	for _, r := range rows {
		hit, ok := resolveAppsFolderTargetByName(entries, r.name)
		if ok != r.ok || hit.target != r.target || hit.kind != r.kind {
			t.Fatalf("resolve(%q) = (%q, %v, %v), want (%q, %v, %v)",
				r.name, hit.target, hit.kind, ok, r.target, r.kind, r.ok)
		}
	}
}

// TestEqualFoldASCII pins the exact pass's fold: ASCII-only, byte-wise, with
// the A-Z boundaries exact. Folding is the only difference between a hit and
// a miss here — any byte that folds when it must not (or vice versa) turns a
// display name the resolver should find into a miss.
func TestEqualFoldASCII(t *testing.T) {
	for _, r := range []struct {
		a, b string
		want bool
	}{
		{"", "", true},
		{"a", "a", true},
		{"A", "a", true},
		{"a", "A", true},
		{"B", "b", true},
		{"b", "B", true},
		{"Z", "z", true},
		{"z", "Z", true},
		{"NOTEPAD", "notepad", true},
		{"notepad", "NOTEPAD", true},
		// Length is compared before any folding: a shorter tail is a miss
		// even when the rest folds equal.
		{"", "a", false},
		{"ab", "abc", false},
		// The fold must not skip the first byte, and only the ASCII range
		// folds: punctuation, control bytes and non-ASCII letters compare
		// exactly (this is eq_ignore_ascii_case, not Unicode folding).
		{"Xotepad", "notepad", false},
		{"[", "{", false},
		{"{", "[", false},
		{"!", "A", false},
		{"A", "!", false},
		// A byte below 'A' must not fold even onto its +32 partner: the
		// 'A'<=x lower bound is load-bearing on both the a and the b side.
		{"\x01", "!", false},
		{"[", ";", false},
		{"~", "\x9e", false},
		{"\x9e", "~", false},
		{"é", "É", false},
		{"É", "é", false},
	} {
		if got := equalFoldASCII(r.a, r.b); got != r.want {
			t.Fatalf("equalFoldASCII(%q, %q) = %v, want %v", r.a, r.b, got, r.want)
		}
	}
}

func TestResolveAppsFolderTargetByNameShortestPrefixTie(t *testing.T) {
	// Equally short display names carrying the query as a prefix: the
	// resolver must stay with the first enumerated row, so a stable
	// enumeration order yields a stable answer.
	const apple = "Contoso.Apple_8wekyb3d8bbwe!App"
	entries := []appsFolderEntry{
		{Aumid: apple, DisplayName: "Apple", LowerName: "apple"},
		{Aumid: "Contoso.Apply_8wekyb3d8bbwe!App", DisplayName: "Apply", LowerName: "apply"},
	}
	hit, ok := resolveAppsFolderTargetByName(entries, "app")
	if !ok || hit.target != apple || hit.kind != AppsFolderPackaged {
		t.Fatalf("resolve(app) = (%q, %v, %v), want the first enumerated row", hit.target, hit.kind, ok)
	}
}

func TestLoadOrGetCache(t *testing.T) {
	resetAppsFolderCache(t)
	var calls int
	failing := false
	enumerate := func() ([]appsFolderEntry, error) {
		calls++
		if failing {
			return nil, errors.New("BindToHandler(BHID_EnumItems) failed")
		}
		return []appsFolderEntry{{Aumid: "A!B", DisplayName: "B"}}, nil
	}
	got := loadOrGetCache(enumerate)
	if calls != 1 || len(got) != 1 || got[0].Aumid != "A!B" {
		t.Fatalf("cold read = %v after %d enumerations, want the one enumerated row", got, calls)
	}
	got = loadOrGetCache(enumerate)
	if calls != 1 || len(got) != 1 || got[0].Aumid != "A!B" {
		t.Fatalf("warm read = %v after %d enumerations, want the cached row and no second walk", got, calls)
	}

	// A failed enumeration is the empty set — cached like any other result.
	resetAppsFolderCache(t)
	calls, failing = 0, true
	if got := loadOrGetCache(enumerate); calls != 1 || len(got) != 0 {
		t.Fatalf("failed read = %v after %d enumerations, want empty", got, calls)
	}
	failing = false
	if got := loadOrGetCache(enumerate); calls != 1 || len(got) != 0 {
		t.Fatalf("read after a failure = %v after %d enumerations, want the cached empty set", got, calls)
	}
}

// TestResolveAppsFolderTargetBounded runs the whole lookup on an injected
// walk: the gate admits, the cache absorbs the second lookup, and a miss is
// an answer, not an error.
func TestResolveAppsFolderTargetBounded(t *testing.T) {
	resetAppsFolderCache(t)
	prevEnumerate, prevGate := appsFolderEnumerate, appsFolderLookupGate
	t.Cleanup(func() { appsFolderEnumerate, appsFolderLookupGate = prevEnumerate, prevGate })
	var walks int
	appsFolderEnumerate = func() ([]appsFolderEntry, error) {
		walks++
		return []appsFolderEntry{{Aumid: "MSEdge", DisplayName: "Microsoft Edge", LowerName: "microsoft edge"}}, nil
	}
	// A fresh gate: another test's cooldown must not answer Busy here.
	appsFolderLookupGate = newSingleFlight(appsFolderLookupRecoveryCooldown)
	hit, err := resolveAppsFolderTargetBounded("microsoft e")
	if err != nil || hit.target != `shell:AppsFolder\MSEdge` || hit.kind != AppsFolderShell {
		t.Fatalf("cold lookup = (%q, %v, %v), want the Edge shell path", hit.target, hit.kind, err)
	}
	if hit, err = resolveAppsFolderTargetBounded("microsoft e"); err != nil || hit.target != `shell:AppsFolder\MSEdge` || walks != 1 {
		t.Fatalf("warm lookup = (%q, %v, %v) after %d walks, want the cached hit and no second walk", hit.target, hit.kind, err, walks)
	}
	if hit, err := resolveAppsFolderTargetBounded("zzz"); err != nil || hit.kind != AppsFolderMiss {
		t.Fatalf("miss = (%q, %v, %v), want (Miss, nil)", hit.target, hit.kind, err)
	}
}

func TestAppsFolderLookupErrorTexts(t *testing.T) {
	// launch_app wraps these as "App name lookup for %q is temporarily
	// unavailable: %v"; the bounds ride along so the refusal is readable.
	for e, want := range map[appsFolderLookupError]string{
		appsFolderTimeout:     "Windows did not respond to the shell:AppsFolder query within 4s",
		appsFolderBusy:        "a prior Windows shell lookup is still running or cooling down",
		appsFolderUnavailable: "the Windows shell lookup worker failed",
	} {
		if got := e.Error(); got != want {
			t.Fatalf("error %d = %q, want %q", e, got, want)
		}
	}
	if appsFolderLookupTimeout != 4*time.Second || appsFolderLookupRecoveryCooldown != 30*time.Second {
		t.Fatalf("bounds = %v / %v, want 4s / 30s", appsFolderLookupTimeout, appsFolderLookupRecoveryCooldown)
	}
}

// ── the gate (single_flight.rs's test table) ─────────────────────────────────

func TestSingleFlight_InTimeReturnReopensAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newSingleFlight(time.Hour)
		permit := gate.tryAcquire()
		if permit == nil {
			t.Fatal("an open gate admits a worker")
		}
		if !gate.isInFlight() {
			t.Fatal("an admitted worker holds the gate")
		}
		if gate.tryAcquire() != nil {
			t.Fatal("a second worker must be refused while the first holds the gate")
		}
		permit.release()
		if gate.isInFlight() {
			t.Fatal("the worker's return must reopen the gate")
		}
		if next := gate.tryAcquire(); next == nil {
			t.Fatal("the gate must admit again without a cooldown")
		} else {
			next.release()
		}
	})
}

// TestSingleFlight_StalePermitReleaseCannotReopenTheGate pins the
// generation guard behind release: the success path has the caller and the
// worker both releasing the same permit, and the worker's deferred release
// can land after the next worker was already admitted. A stale permit's
// release must be a no-op there, or it would clobber the new worker's
// single-flight.
func TestSingleFlight_StalePermitReleaseCannotReopenTheGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newSingleFlight(time.Hour)
		first := gate.tryAcquire()
		if first == nil {
			t.Fatal("an open gate admits a worker")
		}
		first.release()
		second := gate.tryAcquire()
		if second == nil {
			t.Fatal("the released gate must admit the next worker")
		}
		// The first worker's deferred release arrives now, one admission
		// later: a stale permit, no longer the gate's owner.
		first.release()
		if !gate.isInFlight() {
			t.Fatal("a stale permit's release must not reopen the gate while the new worker holds it")
		}
		second.release()
		if gate.isInFlight() {
			t.Fatal("the current worker's release must reopen the gate")
		}
	})
}

func TestSingleFlight_TimedOutWorkerKeepsGateThenCoolsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newSingleFlight(50 * time.Millisecond)
		permit := gate.tryAcquire()
		permit.deadline().expire()
		if !permit.didTimeOut() {
			t.Fatal("the worker must see that its caller gave up")
		}
		if !gate.isInFlight() {
			t.Fatal("a timeout does not stop the worker: it still holds the gate")
		}
		if gate.tryAcquire() != nil {
			t.Fatal("retries must fail fast while the timed-out worker is still running")
		}
		permit.release()
		if gate.isInFlight() {
			t.Fatal("the late return released the gate")
		}
		if gate.tryAcquire() != nil {
			t.Fatal("a late return must start the cooldown")
		}
		time.Sleep(80 * time.Millisecond)
		if next := gate.tryAcquire(); next == nil {
			t.Fatal("the gate must recover after the cooldown")
		} else {
			next.release()
		}
	})
}

func TestSingleFlight_ExpireAfterReturnStillCoolsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newSingleFlight(time.Hour)
		permit := gate.tryAcquire()
		deadline := permit.deadline()
		permit.release()
		if first := gate.tryAcquire(); first == nil {
			t.Fatal("the worker's return reopened the gate")
		} else {
			first.release()
		}
		// The deadline firing after the worker returned starts the cooldown
		// now instead, so the race cannot launch another worker.
		deadline.expire()
		if gate.tryAcquire() != nil {
			t.Fatal("an expire observed after the return must still cool down")
		}
	})
}

func TestSingleFlight_ZeroCooldownReopensOnReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newSingleFlight(0)
		permit := gate.tryAcquire()
		permit.deadline().expire()
		if gate.tryAcquire() != nil {
			t.Fatal("the gate stays closed until the timed-out worker returns")
		}
		permit.release()
		if gate.tryAcquire() == nil {
			t.Fatal("a zero cooldown reopens as soon as the worker returns")
		}
	})
}

func TestSingleFlight_AfterTimeoutZeroCooldownSentinel(t *testing.T) {
	// A zero cooldown must produce the gate's "not cooling" sentinel (the
	// zero time), never a now-ish deadline a racing acquire could land on;
	// a real cooldown must produce a future deadline to compare against.
	synctest.Test(t, func(t *testing.T) {
		if !newSingleFlight(0).afterTimeout().IsZero() {
			t.Fatal("zero cooldown = gate open: afterTimeout must return the zero time")
		}
		if got := newSingleFlight(time.Hour).afterTimeout(); got.IsZero() || !got.After(time.Now()) {
			t.Fatal("a real cooldown must produce a future deadline")
		}
	})
}

func TestSingleFlight_CooldownRunsFromTheLateReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newSingleFlight(time.Second)
		permit := gate.tryAcquire()
		permit.deadline().expire()
		time.Sleep(400 * time.Millisecond) // the worker keeps running past its deadline
		permit.release()
		time.Sleep(650 * time.Millisecond)
		if gate.tryAcquire() != nil {
			t.Fatal("the cooldown must start when the late worker returns, not when its deadline fired")
		}
		time.Sleep(500 * time.Millisecond)
		if next := gate.tryAcquire(); next == nil {
			t.Fatal("the gate must recover once the cooldown has run out")
		} else {
			next.release()
		}
	})
}

// ── the bounded lookup ────────────────────────────────────────────────────────

func TestRunAppsFolderLookup_WedgedWorkerIsSingleFlightAndRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		capture := newSlogCapture(t)
		gate := newSingleFlight(500 * time.Millisecond)
		var starts atomic.Int32
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		work := func() int {
			switch starts.Add(1) {
			case 1:
				entered <- struct{}{}
				<-release
				return 7
			default:
				return 42
			}
		}
		got, err := runAppsFolderLookup(gate, 100*time.Millisecond, work)
		if got != 0 || !errors.Is(err, appsFolderTimeout) {
			t.Fatalf("first lookup = (%d, %v), want (0, the timeout)", got, err)
		}
		<-entered
		for range 100 {
			if _, err := runAppsFolderLookup(gate, 100*time.Millisecond, work); !errors.Is(err, appsFolderBusy) {
				t.Fatalf("retry while the worker is wedged = %v, want busy", err)
			}
		}
		if got := starts.Load(); got != 1 {
			t.Fatalf("workers started = %d, want 1: retries never spawn a worker", got)
		}
		// The caller gave up, but its worker is uncancellable: the gate
		// stays shut until the worker's call actually returns.
		if !gate.isInFlight() {
			t.Fatal("the wedged worker must still hold the gate after its caller timed out")
		}
		close(release)
		for gate.isInFlight() {
			synctest.Wait()
		}
		if !capture.has(slog.LevelWarn, "shell:AppsFolder lookup worker returned after its caller timed out; cooling down before retry") {
			t.Fatal("the late return must warn: the cooldown it started is otherwise unexplained")
		}
		if _, err := runAppsFolderLookup(gate, 100*time.Millisecond, work); !errors.Is(err, appsFolderBusy) {
			t.Fatalf("retry after the late return = %v, want busy (the recovery cooldown)", err)
		}
		time.Sleep(600 * time.Millisecond)
		got, err = runAppsFolderLookup(gate, time.Second, work)
		if got != 42 || err != nil {
			t.Fatalf("lookup after the cooldown = (%d, %v), want (42, nil)", got, err)
		}
		if got := starts.Load(); got != 2 {
			t.Fatalf("workers started = %d, want 2 (the wedged one and the recovered one)", got)
		}
	})
}

func TestRunAppsFolderLookup_AnswersInTimeAndOnPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		capture := newSlogCapture(t)
		gate := newSingleFlight(time.Hour)
		got, err := runAppsFolderLookup(gate, time.Second, func() string { return "ok" })
		if got != "ok" || err != nil {
			t.Fatalf("in-time lookup = (%q, %v), want (\"ok\", nil)", got, err)
		}
		// A worker that dies without a result is Unavailable, and its
		// return reopened the gate.
		_, err = runAppsFolderLookup(gate, time.Second, func() int { panic("boom") })
		if !errors.Is(err, appsFolderUnavailable) {
			t.Fatalf("panicking worker = %v, want unavailable", err)
		}
		if gate.isInFlight() {
			t.Fatal("the panicking worker kept the gate")
		}
		if !capture.has(slog.LevelWarn, "shell:AppsFolder lookup worker failed") {
			t.Fatal("a worker dying without a result must warn with its failure")
		}
	})
}

// TestRunAppsFolderLookup_GateReopensOnSuccess pins the release the caller
// owes on the success path: the worker's deferred release only runs when the
// worker is next scheduled, so under load a back-to-back lookup found the
// gate still busy and was refused (the production flake: two launch_app
// calls in a row, the second "temporarily unavailable"). Work has fully
// returned by the time the caller holds the outcome, so the gate must admit
// again the moment runAppsFolderLookup returns.
//
// The churn goroutine polls the gate's mutex in bursts so the worker's
// deferred release parks on a contended lock while the just-woken caller
// can barge-steal it with its immediate tryAcquire, which is what a loaded
// machine's scheduling did to the two-in-a-row lookups; GOMAXPROCS=2 widens
// the woken-worker limbo the same way real load does. 25 iterations give the
// pre-fix interleaving many chances while the fixed caller-release makes
// every iteration pass without any scheduling luck.
func TestRunAppsFolderLookup_GateReopensOnSuccess(t *testing.T) {
	prev := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(prev)
	gate := newSingleFlight(time.Hour)
	stop := make(chan struct{})
	churnDone := make(chan struct{})
	go func() {
		defer close(churnDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			gate.isInFlight()
			runtime.Gosched()
		}
	}()
	defer func() { close(stop); <-churnDone }()
	for range 25 {
		got, err := runAppsFolderLookup(gate, time.Second, func() string { return "ok" })
		if got != "ok" || err != nil {
			t.Fatalf("lookup = (%q, %v), want (\"ok\", nil)", got, err)
		}
		next := gate.tryAcquire()
		if next == nil {
			t.Fatal("the gate must admit again immediately after a successful lookup; the worker's deferred release runs a scheduling quantum later")
		}
		next.release()
	}
}

// TestResolveAppsFolderTargetBoundedRefusesWithDiagnostics runs the bounded
// lookup against a wedged walk: the refusal kinds must survive the wrapper
// (timeout and busy, never a silent miss) and each refusal must leave its
// diagnostic in the log — the timeout warn is the only trace of why the
// worker is being kept single-flight.
func TestResolveAppsFolderTargetBoundedRefusesWithDiagnostics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetAppsFolderCache(t)
		capture := newSlogCapture(t)
		prevEnumerate, prevGate := appsFolderEnumerate, appsFolderLookupGate
		t.Cleanup(func() { appsFolderEnumerate, appsFolderLookupGate = prevEnumerate, prevGate })
		entered := make(chan struct{})
		release := make(chan struct{})
		appsFolderEnumerate = func() ([]appsFolderEntry, error) {
			entered <- struct{}{}
			<-release
			return nil, nil
		}
		appsFolderLookupGate = newSingleFlight(appsFolderLookupRecoveryCooldown)
		type outcome struct {
			hit appsFolderTarget
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			hit, err := resolveAppsFolderTargetBounded("Microsoft Edge")
			done <- outcome{hit: hit, err: err}
		}()
		<-entered
		if _, err := resolveAppsFolderTargetBounded("Microsoft Edge"); !errors.Is(err, appsFolderBusy) {
			t.Fatalf("retry while the walk runs = %v, want busy", err)
		}
		if !capture.has(slog.LevelDebug, "shell:AppsFolder name lookup skipped while a prior lookup is running or cooling down") {
			t.Fatal("a busy refusal must be logged at debug")
		}
		// The caller's 4s bound fires in virtual time while its walk is
		// still wedged.
		synctest.Wait()
		r := <-done
		if !errors.Is(r.err, appsFolderTimeout) {
			t.Fatalf("wedge = (%q, %v), want the timeout refusal", r.hit.target, r.err)
		}
		if !capture.has(slog.LevelWarn, "shell:AppsFolder name lookup exceeded its bound; keeping its worker single-flight until COM returns") {
			t.Fatal("a timeout refusal must warn that the worker is being left alone")
		}
		close(release)
		for appsFolderLookupGate.isInFlight() {
			synctest.Wait()
		}
		if appsFolderLookupGate.tryAcquire() != nil {
			t.Fatal("the recovery cooldown must keep retries out after the late return")
		}
	})
}
