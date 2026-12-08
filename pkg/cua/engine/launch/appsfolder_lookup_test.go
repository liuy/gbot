package launch

import (
	"errors"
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
	)
	entries := []appsFolderEntry{
		{Aumid: calculator, DisplayName: "Calculator", LowerName: "calculator"},
		{Aumid: "Contoso.CalcPlus_arandom", DisplayName: "Calculator Plus", LowerName: "calculator plus"},
		{Aumid: notepad, DisplayName: "Notepad", LowerName: "notepad"},
		{Aumid: "MSEdge", DisplayName: "Microsoft Edge", LowerName: "microsoft edge"},
		{Aumid: paint, DisplayName: "Éditeur Paint", LowerName: "éditeur paint"},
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

// ── the bounded lookup ────────────────────────────────────────────────────────

func TestRunAppsFolderLookup_WedgedWorkerIsSingleFlightAndRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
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
		close(release)
		for gate.isInFlight() {
			synctest.Wait()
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
	})
}
