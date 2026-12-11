package engine

import (
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The scenarios walk_test's ported suite does not cover: stale-flag resets in
// FilterTree's ancestor dedup, chain alignment across depth jumps, and the
// budget edges whose escapes survive the ported tests.

// A stale emittedSet entry must be cleared when the walk ascends past it:
// the second X sits under B, so the P flagged emitted for A must be emitted
// again for B.
func TestFilterTree_ResetStaleAncestorFlags(t *testing.T) {
	markdown := "- A \"one\"\n" +
		"  - P \"mid\"\n" +
		"    - X \"hit\"\n" +
		"- B \"two\"\n" +
		"  - P \"mid\"\n" +
		"    - X \"hit\"\n"
	want := "- A \"one\"\n" +
		"  - P \"mid\"\n" +
		"    - X \"hit\"\n" +
		"- B \"two\"\n" +
		"  - P \"mid\"\n" +
		"    - X \"hit\"\n"
	if got := FilterTree(markdown, "hit"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A same-depth sibling with identical text keeps the dedup flag alive: the
// second X reuses the already-emitted P at the same position.
func TestFilterTree_SameDepthSiblingKeepsDedupFlag(t *testing.T) {
	markdown := "- A \"one\"\n" +
		"  - P \"mid\"\n" +
		"    - X \"hit\"\n" +
		"  - P \"mid\"\n" +
		"    - X \"hit\"\n"
	want := "- A \"one\"\n" +
		"  - P \"mid\"\n" +
		"    - X \"hit\"\n" +
		"    - X \"hit\"\n"
	if got := FilterTree(markdown, "hit"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A match two levels below the last row skips the never-filled ancestor slot
// instead of emitting a blank ancestor line.
func TestFilterTree_SkipsUnfilledAncestorSlots(t *testing.T) {
	markdown := "- R \"top\"\n    - D \"deep\"\n"
	want := "- R \"top\"\n    - D \"deep\"\n"
	if got := FilterTree(markdown, "deep"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A matching group marks itself emitted: the deeper match under it must not
// print the group twice.
func TestFilterTree_MatchingRowMarksItselfEmitted(t *testing.T) {
	markdown := "- W \"win\"\n" +
		"  - G \"grp\"\n" +
		"    - X \"grp\"\n"
	want := "- W \"win\"\n  - G \"grp\"\n    - X \"grp\"\n"
	if got := FilterTree(markdown, "grp"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A row two levels deeper than its predecessor needs the chain's nil filler
// slots: without them the deep row shifts into the ancestor position and is
// re-emitted as the next match's ancestor.
func TestFilterRows_DepthJumpKeepsChainSlots(t *testing.T) {
	rows := rowsOf([][2]any{
		{0, "- [0] W"},
		{2, "- [1] deep"},
		{2, "- [2] hit"},
	})
	tree, cut := FilterRows(rows, ParseQuery("hit"), 1<<30)
	if cut {
		t.Fatal("unbounded filter must not cut")
	}
	if tree != "- [0] W\n    - [2] hit\n" {
		t.Fatalf("tree = %q", tree)
	}
}

// A matched row never shows continuation lines that do not match; the
// ancestor's indexed first line still does.
func TestFilterRows_OwnRowContinuationsMustMatch(t *testing.T) {
	rows := rowsOf([][2]any{
		{0, "- [0] W"},
		{1, "- [1] Button \"Apply\"\n  plain"},
	})
	tree, _ := FilterRows(rows, ParseQuery("apply"), 1<<30)
	want := "- [0] W\n  - [1] Button \"Apply\"\n"
	if tree != want {
		t.Fatalf("tree = %q, want %q", tree, want)
	}
}

// A matching line above the first "- " row counts as its own row: no row has
// been matched yet at that point.
func TestMatchingRows_LineBeforeFirstRow(t *testing.T) {
	if got := MatchingRows("loose target note\n- [1] other\n", "target"); got != 1 {
		t.Fatalf("matching rows = %d, want 1", got)
	}
}

// The first blank line ends the tree: rows after it are a note, not rows.
func TestMatchingRows_BlankLineEndsTheTree(t *testing.T) {
	if got := MatchingRows("- [1] target\n\n- [2] target\n", "target"); got != 1 {
		t.Fatalf("matching rows = %d, want 1", got)
	}
}

// NodesOnly's clock is a year so it never fires; the constant is observable
// through timeout_ms and must not drift by even one unit.
func TestWalkBudget_NodesOnlyKeepsTheYearClock(t *testing.T) {
	const yearMs = 365 * 24 * 60 * 60 * 1000
	if got := NodesOnly(7).Outcome().TimeoutMs; got != yearMs {
		t.Fatalf("timeout_ms = %d, want %d", got, yearMs)
	}
	if d, ok := NodesOnly(7).TimeLimit(); ok || d != 0 {
		t.Fatalf("time_limit = %v %v, want 0 false", d, ok)
	}
}

// Reserves draw from one shared free pool: the second reserve must see the
// first reserve's hold, or a later reserve would hand out nodes twice.
func TestWalkBudget_ReservesDrawFromOneFreePool(t *testing.T) {
	budget := NodesOnly(3)
	if !budget.Admit() {
		t.Fatal("first admit")
	}
	wantFirst, wantSecond := 2, 0
	if got := budget.Reserve(10); got != wantFirst {
		t.Fatalf("first reserve = %d, want %d", got, wantFirst)
	}
	if got := budget.Reserve(1); got != wantSecond {
		t.Fatalf("second reserve = %d, want %d", got, wantSecond)
	}
}

// An app-lookup stop refuses every later Admit, counting the node as pending.
func TestWalkBudget_AppLookupTimeoutRefusesAdmit(t *testing.T) {
	budget := NewWalkBudget(1000, 10)
	budget.StopForAppLookupTimeout()
	if budget.Admit() {
		t.Fatal("an app-lookup stop must refuse the node")
	}
	out := budget.Outcome()
	if out.Reason() != "app_lookup_timeout" || out.NodesPending != 1 || out.NodesVisited != 0 {
		t.Fatalf("outcome = %+v", out)
	}
}

// RestartMatches on a budget that never stopped must not dereference the nil
// stop and leaves the walk admittable.
func TestWalkBudget_RestartMatchesOnCleanBudget(t *testing.T) {
	budget := NewWalkBudget(60000, 5)
	budget.CountMatches("apply")
	budget.RestartMatches()
	if !budget.Admit() {
		t.Fatal("a restarted clean budget admits")
	}
}

// Restarting the match counter must not clear a timeout stop: the walk ran
// out of time regardless of which tree the rows came from.
func TestWalkBudget_RestartMatchesKeepsTimeoutStop(t *testing.T) {
	budget := NewWalkBudget(1000, 5)
	budget.StopForTimeout()
	budget.CountMatches("apply")
	budget.RestartMatches()
	if budget.Admit() {
		t.Fatal("the timeout stop survives a restart")
	}
	if budget.Outcome().Reason() != "timeout" {
		t.Fatalf("reason = %q, want timeout", budget.Outcome().Reason())
	}
}

// With max_elements 0 every match count is already at budget: zero matches
// restart to a spent budget, so a restart must land on exactly 0, not below.
func TestWalkBudget_RestartLandsOnZeroMatches(t *testing.T) {
	budget := NewWalkBudget(60000, 0)
	budget.CountMatches("apply")
	budget.ObserveRow("- [0] Button \"Apply\"")
	budget.RestartMatches()
	if budget.Admit() {
		t.Fatal("a zero-cap budget is spent even at zero matches")
	}
	if budget.Outcome().Reason() != "node_budget" {
		t.Fatalf("reason = %q, want node_budget", budget.Outcome().Reason())
	}
}

// A budget that never admitted a node reports zero elapsed, zero visits.
func TestWalkBudget_FreshOutcomeHasZeroElapsed(t *testing.T) {
	out := NewWalkBudget(1000, 5).Outcome()
	if out.ElapsedMs != 0 || out.NodesVisited != 0 || out.NodesPending != 0 || out.Truncated() {
		t.Fatalf("outcome = %+v", out)
	}
}

// Elapsed tracks the clock from the first admitted node.
func TestWalkBudget_ElapsedTracksTheWalkClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := NewWalkBudget(50, 10)
		if !budget.Admit() {
			t.Fatal("first admit")
		}
		time.Sleep(40 * time.Millisecond)
		out := budget.Outcome()
		if out.ElapsedMs != 40 || out.NodesVisited != 1 {
			t.Fatalf("outcome = %+v, want elapsed 40 with 1 visit", out)
		}
	})
}

// The structured payload carries every walk field, filled or zero.
func TestWalkOutcome_StructuredFieldsExactShape(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := NewWalkBudget(1000, 2)
		// Two separate calls: the budget is stateful, so the second Admit
		// observes the first's spend (a shared expression would pin a
		// stateless read instead).
		first, second := budget.Admit(), budget.Admit()
		if !first || !second {
			t.Fatal("first two admits")
		}
		if budget.Admit() {
			t.Fatal("the third node must be refused")
		}
		want := map[string]any{
			"truncated":         true,
			"truncation_reason": "node_budget",
			"nodes_visited":     2,
			"nodes_pending":     1,
			"walk_elapsed_ms":   uint64(0),
			"timeout_ms":        uint64(1000),
		}
		got := budget.Outcome().StructuredFields()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("fields = %v, want %v", got, want)
		}
	})
}

// The default case names an unknown stop verbatim and gives the empty reason
// its own wording.
func TestTruncationNote_DefaultReasons(t *testing.T) {
	empty := TruncationNote("", 1000, 3, 2)
	if !strings.Contains(empty, "the walk stopped early") {
		t.Fatalf("note = %q", empty)
	}
	if !strings.Contains(empty, "after 3 node(s) (2 discovered but not visited)") {
		t.Fatalf("note = %q", empty)
	}
	unknown := TruncationNote("weird_stop", 1000, 3, 2)
	if !strings.Contains(unknown, "weird_stop") {
		t.Fatalf("note = %q", unknown)
	}
}

// The walk caps are contract: callers build budgets from them.
func TestDefaultWalkCaps(t *testing.T) {
	if DefaultMaxDepth != 25 {
		t.Fatalf("DefaultMaxDepth = %d, want 25", DefaultMaxDepth)
	}
	if DefaultMaxTotalElements != 5000 {
		t.Fatalf("DefaultMaxTotalElements = %d, want 5000", DefaultMaxTotalElements)
	}
}
