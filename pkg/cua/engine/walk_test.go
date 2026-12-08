package engine

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Ports of walk_budget.rs's 19 tests. The three rows upstream proves with
// thread::sleep run in a testing/synctest bubble: WalkBudget's elapsed reads
// are time.Now-based and see the bubble's fake clock.

func TestWalkBudget_NodeBudgetStopsAndCountsPending(t *testing.T) {
	budget := NodesOnly(2)
	// Admit is stateful (each call consumes the budget), so the paired
	// checks are separate statements, not one || condition.
	if !budget.Admit() {
		t.Fatal("first admit must pass")
	}
	if !budget.Admit() {
		t.Fatal("second admit must pass")
	}
	if budget.Admit() {
		t.Fatal("an admit past the budget must refuse")
	}
	if budget.Admit() {
		t.Fatal("a second admit past the budget must refuse")
	}
	out := budget.Outcome()
	if out.Reason() != "node_budget" {
		t.Fatalf("reason = %q, want node_budget", out.Reason())
	}
	if out.NodesVisited != 2 || out.NodesPending != 2 {
		t.Fatalf("visited/pending = %d/%d, want 2/2", out.NodesVisited, out.NodesPending)
	}
}

func TestWalkBudget_ReservedNodeSurvivesDeepEarlierSibling(t *testing.T) {
	budget := NodesOnly(4)
	if !budget.Admit() {
		t.Fatal("parent admit")
	}
	if got := budget.Reserve(3); got != 3 {
		t.Fatalf("reserve = %d, want 3", got)
	}
	budget.Release(1)
	if !budget.Admit() {
		t.Fatal("first sibling admit")
	}
	if budget.Admit() {
		t.Fatal("its subtree must stop at the held nodes")
	}
	budget.Release(1)
	if !budget.Admit() {
		t.Fatal("second sibling admit")
	}
	budget.Release(1)
	if !budget.Admit() {
		t.Fatal("third sibling admit")
	}
	if budget.Admit() {
		t.Fatal("fourth node must refuse")
	}
	out := budget.Outcome()
	if out.Reason() != "node_budget" || out.NodesVisited != 4 || out.NodesPending != 2 {
		t.Fatalf("outcome = %v (%s), want 4 visited / 2 pending node_budget", out, out.Reason())
	}
}

func TestWalkBudget_TimeoutAfterNodeBudgetRefusalReportedAsTimeout(t *testing.T) {
	for _, giveBack := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			budget := NewWalkBudget(30, 2)
			if !budget.Admit() {
				t.Fatal("first admit")
			}
			if got := budget.Reserve(1); got != 1 {
				t.Fatalf("reserve = %d, want 1", got)
			}
			if budget.Admit() {
				t.Fatal("held node refuses the deep child")
			}
			time.Sleep(40 * time.Millisecond)
			if giveBack {
				budget.Release(1)
			}
			if budget.Admit() {
				t.Fatal("the deadline has passed")
			}
			if budget.Outcome().Reason() != "timeout" {
				t.Fatalf("reason = %q, want timeout", budget.Outcome().Reason())
			}
		})
	}
}

func TestWalkBudget_QueryBudgetCountsMatchingRowsNotNodes(t *testing.T) {
	budget := NewWalkBudget(60000, 2)
	budget.CountMatches("apply|ok")
	if !budget.CountsMatches() {
		t.Fatal("counts_matches must be on")
	}
	want := 0 // a query budget never reserves node budget
	if got := budget.Reserve(8); got != want {
		t.Fatalf("reserve under query = %d, want %d", got, want)
	}
	for n := 0; n < 50; n++ {
		if !budget.Admit() {
			t.Fatalf("non-matching node %d refused", n)
		}
		budget.ObserveRow(strings.Repeat("- [", 1) + itoa(n) + "] AXStaticText \"row " + itoa(n) + "\"")
	}
	if !budget.Admit() {
		t.Fatal("the node after 50 non-matches must pass")
	}
	budget.ObserveRow("- [50] AXButton \"Apply\"")
	if !budget.Admit() {
		t.Fatal("second match node must pass")
	}
	budget.ObserveRow("- [51] AXButton \"OK\"")
	if budget.Admit() {
		t.Fatal("max_elements matches found")
	}
	out := budget.Outcome()
	if out.Reason() != "node_budget" {
		t.Fatalf("reason = %q, want node_budget", out.Reason())
	}
	if out.NodesVisited != 52 || out.NodesPending != 1 {
		t.Fatalf("visited/pending = %d/%d, want 52/1", out.NodesVisited, out.NodesPending)
	}
}

func TestWalkBudget_QueryBudgetChargesRowsAsTheFilterMatchesThem(t *testing.T) {
	budget := NewWalkBudget(60000, 1)
	budget.CountMatches("Alpha\nBeta|Save")
	if !budget.Admit() {
		t.Fatal("first admit")
	}
	budget.ObserveRow("- AXStaticText = \"Alpha\nBeta\"")
	if !budget.Admit() {
		t.Fatal("no single line matched, so nothing was spent")
	}
	budget.ObserveRow("- [0] AXButton \"Save\"")
	if budget.Admit() {
		t.Fatal("the Save match spent the budget")
	}
}

func TestWalkBudget_QueryBudgetStillStopsAtTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := NewWalkBudget(30, 1)
		budget.CountMatches("Apply")
		if !budget.Admit() {
			t.Fatal("first admit")
		}
		time.Sleep(40 * time.Millisecond)
		if budget.Admit() {
			t.Fatal("past the deadline")
		}
		if budget.Outcome().Reason() != "timeout" {
			t.Fatalf("reason = %q, want timeout", budget.Outcome().Reason())
		}
	})
}

func TestWalkBudget_QueryFilterCapsMatchesAtMaxElements(t *testing.T) {
	rows := []WalkRow{
		{Depth: 0, Row: "- [0] Window \"W\""},
		{Depth: 1, Row: "- [1] Button \"Apply\""},
		{Depth: 1, Row: "- [2] Button \"Apply all\""},
	}
	budget := NewWalkBudget(60000, 1)
	budget.CountMatches("apply")
	want := "- [0] Window \"W\"\n  - [1] Button \"Apply\"\n"
	if got := budget.FilterQueryRows(rows, "apply"); got != want {
		t.Fatalf("filtered = %q, want %q", got, want)
	}
	if budget.Outcome().Reason() != "node_budget" {
		t.Fatalf("reason = %q, want node_budget", budget.Outcome().Reason())
	}

	uncapped := NodesOnly(1)
	if got := uncapped.FilterQueryRows(rows, "apply"); len(strings.Split(strings.TrimRight(got, "\n"), "\n")) != 3 {
		t.Fatalf("uncapped filter kept %q", got)
	}
	if uncapped.Outcome().Truncated() {
		t.Fatal("uncapped walk must not be truncated")
	}
}

func TestWalkBudget_RestartingMatchesFreesMatchBudget(t *testing.T) {
	budget := NewWalkBudget(60000, 1)
	budget.CountMatches("Apply")
	if !budget.Admit() {
		t.Fatal("first admit")
	}
	budget.ObserveRow("- Group \"Apply\"")
	if budget.Admit() {
		t.Fatal("the match spent the budget")
	}
	budget.RestartMatches()
	if !budget.Admit() {
		t.Fatal("the fallback tree starts with the full budget")
	}
	if budget.Outcome().Truncated() {
		t.Fatal("restart must clear the node_budget stop")
	}
}

func TestWalkBudget_OnlyClockedBudgetWithRealQueryCountsMatches(t *testing.T) {
	blank := NewWalkBudget(60000, 1)
	blank.CountMatches("  ")
	if blank.CountsMatches() {
		t.Fatal("blank query counts nodes")
	}
	unclocked := NodesOnly(1)
	unclocked.CountMatches("Apply")
	if unclocked.CountsMatches() {
		t.Fatal("node-only budget ignores queries")
	}
	if !unclocked.Admit() {
		t.Fatal("first admit")
	}
	unclocked.ObserveRow("- [0] AXButton \"Cancel\"")
	if unclocked.Admit() {
		t.Fatal("still a node budget")
	}
}

func TestWalkBudget_ReservationNeverExceedsFreeBudget(t *testing.T) {
	budget := NodesOnly(3)
	if !budget.Admit() {
		t.Fatal("first admit")
	}
	if got := budget.Reserve(10); got != 2 {
		t.Fatalf("reserve = %d, want 2", got)
	}
	if got := budget.Reserve(1); got != 0 {
		t.Fatalf("second reserve = %d, want 0", got)
	}
	budget.Release(1)
	budget.Release(1)
	budget.Release(1)
	if !budget.Admit() {
		t.Fatal("a released node is admittable")
	}
	if !budget.Admit() {
		t.Fatal("the second released node is admittable")
	}
	if budget.Admit() {
		t.Fatal("the third node is still beyond the budget")
	}
}

func TestWalkBudget_OnlyCallerBudgetBoundsSetupWaits(t *testing.T) {
	if d, ok := NewWalkBudget(1500, 10).TimeLimit(); !ok || d != 1500*time.Millisecond {
		t.Fatalf("time_limit = %v %v, want 1500ms true", d, ok)
	}
	if _, ok := NodesOnly(10).TimeLimit(); ok {
		t.Fatal("node-only budget has no time limit")
	}
}

func TestWalkBudget_AppLookupTimeout(t *testing.T) {
	budget := NewWalkBudget(1000, 10)
	budget.StopForAppLookupTimeout()
	out := budget.Outcome()
	if !out.Truncated() {
		t.Fatal("app lookup timeout truncates")
	}
	if out.Reason() != "app_lookup_timeout" {
		t.Fatalf("reason = %q", out.Reason())
	}
	if out.NodesVisited != 0 || out.NodesPending != 0 {
		t.Fatalf("visited/pending = %d/%d, want 0/0", out.NodesVisited, out.NodesPending)
	}
	f := out.StructuredFields()
	if f["truncated"] != true || f["truncation_reason"] != "app_lookup_timeout" {
		t.Fatalf("structured fields = %v", f)
	}
	note, ok := out.Note()
	if !ok || !strings.Contains(note, "not reachable through its accessibility API") || !strings.Contains(note, "1000 ms") {
		t.Fatalf("note = %q", note)
	}
}

func TestWalkBudget_ExpiredDeadlineStopsWithTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := NewWalkBudget(0, 100)
		// Setup before the first node does not count against the budget.
		if budget.Expired() {
			t.Fatal("expired before start")
		}
		if budget.Admit() {
			t.Fatal("zero budget refuses the first node")
		}
		if !budget.Expired() {
			t.Fatal("expired after start")
		}
		out := budget.Outcome()
		if out.Reason() != "timeout" || out.NodesVisited != 0 || out.NodesPending != 1 {
			t.Fatalf("outcome = %+v", out)
		}
	})
}

func TestWalkBudget_ClockStartsAtFirstNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := NewWalkBudget(50, 100)
		time.Sleep(80 * time.Millisecond)
		if !budget.Admit() {
			t.Fatal("setup time must not exhaust the budget")
		}
	})
}

func TestWalkBudget_CompleteWalkNotTruncated(t *testing.T) {
	budget := NewWalkBudget(60000, 10)
	for i := 0; i < 10; i++ {
		if !budget.Admit() {
			t.Fatalf("admit %d", i)
		}
	}
	out := budget.Outcome()
	if out.Truncated() {
		t.Fatal("complete walk truncated")
	}
	if _, ok := out.Note(); ok {
		t.Fatal("complete walk has no note")
	}
	f := out.StructuredFields()
	if f["truncated"] != false {
		t.Fatalf("truncated field = %v", f["truncated"])
	}
	if _, has := f["truncation_reason"]; has {
		t.Fatal("truncation_reason must be absent")
	}
	if f["nodes_visited"] != 10 || f["timeout_ms"] != uint64(60000) {
		t.Fatalf("fields = %v", f)
	}
}

func TestWalkOutcome_TimedOut(t *testing.T) {
	out := TimedOutOutcome(1000, 1200*time.Millisecond)
	f := out.StructuredFields()
	if f["truncated"] != true || f["truncation_reason"] != "timeout" {
		t.Fatalf("fields = %v", f)
	}
	note, ok := out.Note()
	if !ok || !strings.HasPrefix(note, "⚠️ PARTIAL TREE: the 1000 ms timeout_ms budget ran out") {
		t.Fatalf("note = %q", note)
	}
}

func TestTruncationNote_NamesBudgetAndCounts(t *testing.T) {
	note := TruncationNote("timeout", 1000, 240, 88)
	if !strings.HasPrefix(note, "⚠️ PARTIAL TREE: the 1000 ms timeout_ms budget ran out") {
		t.Fatalf("note = %q", note)
	}
	if !strings.Contains(note, "240 node(s)") || !strings.Contains(note, "88 discovered") {
		t.Fatalf("note = %q", note)
	}
	if n := TruncationNote("app_unresponsive", 1000, 3, 0); !strings.Contains(n, "stopped answering") {
		t.Fatalf("note = %q", n)
	}
	if n := TruncationNote("app_lookup_timeout", 250, 0, 0); !strings.Contains(n, "250 ms") || !strings.Contains(n, "still be launching") {
		t.Fatalf("note = %q", n)
	}
	if n := TruncationNote("huge_container", 1000, 1918, 0); !strings.Contains(n, "not expanded") {
		t.Fatalf("note = %q", n)
	}
}

// remedy returns the advice after "If the element you need is absent,".
func remedy(note string) string {
	_, after, found := strings.Cut(note, "If the element you need is absent, ")
	if !found {
		return ""
	}
	return strings.TrimSuffix(after, ".")
}

func TestTruncationNote_RemedyMatchesCut(t *testing.T) {
	cases := []struct {
		reason     string
		expected   string
		wrongKnobs []string
	}{
		{"timeout", "retry with a larger timeout_ms (e.g. 5000) or narrow with query / max_depth", []string{"max_elements"}},
		{"node_budget", "retry with a larger max_elements or narrow with query / max_depth", []string{"timeout_ms"}},
		{"app_unresponsive", "retry in a moment or with a larger timeout_ms (e.g. 5000)", []string{"max_elements", "query"}},
		{"app_lookup_timeout", "retry in a moment or with a larger timeout_ms (e.g. 5000)", []string{"max_elements", "query"}},
		{"huge_container", "retry with a max_elements above that container's child count, or act inside it by pixel (x,y) off the screenshot", []string{"timeout_ms", "query"}},
		{"", "retry with a larger timeout_ms (e.g. 5000) or narrow with query / max_depth", []string{"max_elements"}},
	}
	for _, c := range cases {
		note := TruncationNote(c.reason, 1000, 20, 15)
		advice := remedy(note)
		if advice != c.expected {
			t.Fatalf("%q: advice = %q, want %q", c.reason, advice, c.expected)
		}
		for _, knob := range c.wrongKnobs {
			if strings.Contains(advice, knob) {
				t.Fatalf("%q advises %s: %s", c.reason, knob, advice)
			}
		}
	}
}

func TestWalkBudget_MaxElementsCutAdvisesMaxElements(t *testing.T) {
	budget := NewWalkBudget(1000, 20)
	for i := 0; i < 20; i++ {
		if !budget.Admit() {
			t.Fatalf("admit %d", i)
		}
	}
	for i := 0; i < 15; i++ {
		if budget.Admit() {
			t.Fatalf("refused admit %d", i)
		}
	}
	want := "⚠️ PARTIAL TREE: the max_elements node budget ran out after 20 node(s) " +
		"(15 discovered but not visited). Every element listed is real; elements after " +
		"the cut are missing. If the element you need is absent, retry with a larger " +
		"max_elements or narrow with query / max_depth."
	note, ok := budget.Outcome().Note()
	if !ok || note != want {
		t.Fatalf("note = %q (ok %v)", note, ok)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// ── element_query.rs tests ───────────────────────────────────────────────────

const queryTree = "- [0] AXWindow \"Xcode\"\n  - [1] AXGroup \"Toolbar\"\n    - [2] AXButton \"Build\"\n    - [3] AXButton \"Run\"\n  - [4] AXGroup \"Editor\"\n    - [5] AXButton \"Reload plugin\"\n"

func TestFilterTree_KeepsMatchingRowsAndAncestors(t *testing.T) {
	want := "- [0] AXWindow \"Xcode\"\n  - [1] AXGroup \"Toolbar\"\n    - [2] AXButton \"Build\"\n"
	if got := FilterTree(queryTree, "build"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := MatchingRows(FilterTree(queryTree, "build"), "build"); got != 1 {
		t.Fatalf("matching rows = %d, want 1", got)
	}
}

func TestFilterTree_BarSeparatesAlternatives(t *testing.T) {
	want := "- [0] AXWindow \"Xcode\"\n  - [1] AXGroup \"Toolbar\"\n    - [2] AXButton \"Build\"\n  - [4] AXGroup \"Editor\"\n    - [5] AXButton \"Reload plugin\"\n"
	if got := FilterTree(queryTree, "Build | plugin|"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := MatchingRows(FilterTree(queryTree, "Build | plugin|"), "Build | plugin|"); got != 2 {
		t.Fatalf("matching rows = %d, want 2", got)
	}
}

func rowsOf(pairs [][2]any) []WalkRow {
	rows := make([]WalkRow, len(pairs))
	for i, p := range pairs {
		rows[i] = WalkRow{Depth: p[0].(int), Row: p[1].(string)}
	}
	return rows
}

func TestFilterRows_CountsEachMatchingRowOnce(t *testing.T) {
	save := ParseQuery("save")
	walked := rowsOf([][2]any{
		{0, "- [0] Window \"Doc\""},
		{1, "- [1] Edit value=\"Save\nSave as\n- Save copy\""},
		{1, "- [2] Button \"Save\""},
		{1, "- [3] Button \"Cancel\""},
	})
	tree, cut := FilterRows(walked, save, 2)
	if cut {
		t.Fatal("2-row budget keeps all matches")
	}
	want := "- [0] Window \"Doc\"\n  - [1] Edit value=\"Save\nSave as\n- Save copy\"\n  - [2] Button \"Save\"\n"
	if tree != want {
		t.Fatalf("tree = %q, want %q", tree, want)
	}
	if got := MatchingRows(tree, "save"); got != 3 {
		t.Fatalf("filter_tree's reading counts %d, want 3", got)
	}
	tree, cut = FilterRows(walked, save, 1)
	if !cut {
		t.Fatal("1-row budget cuts")
	}
	if strings.Contains(tree, "[2]") {
		t.Fatalf("tree keeps the second match: %q", tree)
	}

	// A row shows the lines that match, so a blank line inside its value
	// never ends the tree early.
	notes := rowsOf([][2]any{
		{0, "- [0] Edit value=\"Notes\n\nApply\""},
		{0, "- [1] Button \"OK\""},
	})
	tree, _ = FilterRows(notes, ParseQuery("apply"), 1<<30)
	if tree != "- [0] Edit value=\"Notes\nApply\"\n" {
		t.Fatalf("tree = %q", tree)
	}
	if got := MatchingRows(tree, "apply"); got != 1 {
		t.Fatalf("matching rows = %d, want 1", got)
	}

	// A row matched only by a continuation line keeps its indexed first line,
	// so its element survives the projection.
	edit := rowsOf([][2]any{
		{0, "- [0] Window \"W\""},
		{1, "- [1] Edit value=\"Notes\n    Apply\""},
	})
	tree, _ = FilterRows(edit, ParseQuery("apply"), 1<<30)
	if tree != "- [0] Window \"W\"\n  - [1] Edit value=\"Notes\n    Apply\"\n" {
		t.Fatalf("tree = %q", tree)
	}

	// A match never spans lines.
	split := ParseQuery("Alpha\nBeta|Save")
	if split.MatchesRow("- AXStaticText = \"Alpha\nBeta\"") {
		t.Fatal("match spanned lines")
	}
	if !split.MatchesRow("- [1] AXButton \"Save\"") {
		t.Fatal("Save row must match")
	}
}

func TestFilterRows_KeepsTrueAncestors(t *testing.T) {
	walked := rowsOf([][2]any{
		{0, "- [0] Window \"W\""},
		{1, "- [1] Group \"Left\""},
		{2, "- [2] Button \"Old\""},
		{2, "- Text = \"x\""},
		{3, "- [3] Button \"Apply\""},
	})
	tree, _ := FilterRows(walked, ParseQuery("apply"), 1<<30)
	want := "- [0] Window \"W\"\n  - [1] Group \"Left\"\n    - Text = \"x\"\n      - [3] Button \"Apply\"\n"
	if tree != want {
		t.Fatalf("tree = %q, want %q", tree, want)
	}
}

func TestFilterTree_NoMatchYieldsEmpty(t *testing.T) {
	if got := FilterTree(queryTree, "Settings|Preferences"); got != "" {
		t.Fatalf("got %q", got)
	}
	if got := MatchingRows(queryTree, "Settings|Preferences"); got != 0 {
		t.Fatalf("matching rows = %d", got)
	}
}

func TestFilterTree_OnlyBarsMatchedLiterally(t *testing.T) {
	if got := FilterTree(queryTree, "|"); got != "" {
		t.Fatalf("got %q", got)
	}
	piped := "- [0] AXStaticText \"a | b\"\n"
	if got := FilterTree(piped, " | "); got != piped {
		t.Fatalf("got %q, want %q", got, piped)
	}
}

// ── uia/mod.rs walk/format tests ─────────────────────────────────────────────

func starTree(childCount int) [][]int {
	children := make([][]int, childCount+1)
	for i := 1; i <= childCount; i++ {
		children[0] = append(children[0], i)
	}
	return children
}

func chainTree(length int) [][]int {
	children := make([][]int, length)
	for i := 0; i < length-1; i++ {
		children[i] = []int{i + 1}
	}
	return children
}

func walkSyntheticWrappers(children [][]int, wrappers []int, node, depth, logicalDepth int, state *WalkState, seen *[]int) {
	if !state.Enter(depth, logicalDepth) {
		return
	}
	*seen = append(*seen, node)
	isWrapper := false
	for _, w := range wrappers {
		if w == node {
			isWrapper = true
		}
	}
	childDepth, childLogical := ChildDepths(depth, logicalDepth, isWrapper)
	for _, child := range children[node] {
		walkSyntheticWrappers(children, wrappers, child, childDepth, childLogical, state, seen)
	}
}

func TestIsAnonymousWrapper(t *testing.T) {
	cases := []struct {
		controlType               string
		name, value, autoID, help string
		hasActions                bool
		want                      bool
	}{
		{"Group", "", "", "", "", false, true},
		{"Pane", " ", "", "", "", false, true},
		{"Custom", "", "", "", "", false, true},
		{"Group", "Toolbar", "", "", "", false, false},
		{"Group", "", "3", "", "", false, false},
		{"Pane", "", "", "sidebar", "", false, false},
		{"Group", "", "", "", "tip", false, false},
		{"Group", "", "", "", "", true, false},
		{"List", "", "", "", "", false, false},
		{"Document", "", "", "", "", false, false},
	}
	for _, c := range cases {
		if got := IsAnonymousWrapper(c.controlType, c.name, c.value, c.autoID, c.help, c.hasActions); got != c.want {
			t.Fatalf("IsAnonymousWrapper(%q,%q,%q,%q,%q,%v) = %v, want %v",
				c.controlType, c.name, c.value, c.autoID, c.help, c.hasActions, got, c.want)
		}
	}
}

func TestChildDepths(t *testing.T) {
	if d, l := ChildDepths(2, 3, false); d != 3 || l != 4 {
		t.Fatalf("plain child depths = %d/%d, want 3/4", d, l)
	}
	if d, l := ChildDepths(2, 3, true); d != 3 || l != 3 {
		t.Fatalf("wrapper child depths = %d/%d, want 3/3", d, l)
	}
}

func TestAnonymousWrappersSpendNoMaxDepth(t *testing.T) {
	tree := chainTree(6)
	// window(0) > wrapper(1) > wrapper(2) > wrapper(3) > pane(4) > button(5)
	var seen []int
	state := NewWalkState(NodesOnly(100), 2)
	walkSyntheticWrappers(tree, []int{1, 2, 3}, 0, 0, 0, state, &seen)
	if len(seen) != 6 {
		t.Fatalf("seen = %v, want all 6", seen)
	}
	if !state.Complete {
		t.Fatal("complete")
	}

	// The same chain without wrappers stops at max_depth.
	seen = nil
	state = NewWalkState(NodesOnly(100), 2)
	walkSyntheticWrappers(tree, nil, 0, 0, 0, state, &seen)
	if len(seen) != 3 {
		t.Fatalf("seen = %v, want 3", seen)
	}
	if state.Complete {
		t.Fatal("incomplete")
	}

	// A chain of wrappers deeper than the platform cap stops there.
	deep := chainTree(DefaultMaxDepth + 3)
	wrappers := make([]int, len(deep))
	for i := range wrappers {
		wrappers[i] = i
	}
	seen = nil
	state = NewWalkState(NodesOnly(100), 2)
	walkSyntheticWrappers(deep, wrappers, 0, 0, 0, state, &seen)
	if len(seen) != DefaultMaxDepth+1 {
		t.Fatalf("seen = %d, want %d", len(seen), DefaultMaxDepth+1)
	}
	if state.Complete {
		t.Fatal("incomplete")
	}
}

func TestWalkState_CompleteOnlyWhenNoBoundSkips(t *testing.T) {
	cases := []struct {
		name         string
		children     [][]int
		maxElements  int
		maxDepth     int
		wantVisited  int
		wantComplete bool
	}{
		{"default bounds admit a 55-node tree", starTree(54), DefaultMaxTotalElements, DefaultMaxDepth, 55, true},
		{"visiting exactly max_elements is still complete", starTree(54), 55, DefaultMaxDepth, 55, true},
		{"skipping a node past max_elements is incomplete", starTree(54), 54, DefaultMaxDepth, 54, false},
		{"a leaf at exactly max_depth is still complete", chainTree(3), 10, 2, 3, true},
		{"skipping a descendant past max_depth is incomplete", chainTree(3), 10, 1, 2, false},
	}
	for _, c := range cases {
		state := NewWalkState(NodesOnly(c.maxElements), c.maxDepth)
		var seen []int
		walkSyntheticWrappers(c.children, nil, 0, 0, 0, state, &seen)
		if got := state.Budget.Outcome().NodesVisited; got != c.wantVisited {
			t.Fatalf("%s: visited %d, want %d", c.name, got, c.wantVisited)
		}
		if state.Complete != c.wantComplete {
			t.Fatalf("%s: complete = %v, want %v", c.name, state.Complete, c.wantComplete)
		}
	}
}

func TestWalkState_KeepsCallerBudgetAcrossWalks(t *testing.T) {
	budget := NodesOnly(2)
	if !budget.Admit() {
		t.Fatal("pre-admit")
	}
	state := NewWalkState(budget, DefaultMaxDepth)
	var seen []int
	walkSyntheticWrappers(starTree(1), nil, 0, 0, 0, state, &seen)
	if state.Complete {
		t.Fatal("incomplete")
	}
	out := state.Budget.Outcome()
	if out.NodesVisited != 2 || out.NodesPending != 1 {
		t.Fatalf("visited/pending = %d/%d, want 2/1", out.NodesVisited, out.NodesPending)
	}
	if out.Reason() != "node_budget" {
		t.Fatalf("reason = %q", out.Reason())
	}
}

func TestWalkState_TimedOutCannotReportComplete(t *testing.T) {
	budget := NewWalkBudget(100, 10)
	budget.StopForTimeout()
	state := NewWalkState(budget, DefaultMaxDepth)
	var seen []int
	walkSyntheticWrappers(starTree(0), nil, 0, 0, 0, state, &seen)
	if state.Complete {
		t.Fatal("incomplete")
	}
	if budget.Outcome().Reason() != "timeout" || budget.Outcome().NodesVisited != 0 {
		t.Fatalf("outcome = %+v", budget.Outcome())
	}
}

// ── uia/mod.rs format_node_line / password tests ─────────────────────────────

func testNode(index int, controlType, name string) *Node {
	return &Node{Index: index, ControlType: controlType, Name: name, ParentIndex: -1}
}

func TestFormatNodeLine_DisabledRowSaysSo(t *testing.T) {
	node := testNode(7, "CheckBox", "Reset")
	node.AutomationID = "chk-reset"
	node.Actions = []string{"toggle"}
	node.Enabled = boolPtr(false)
	node.Selected = boolPtr(false)
	want := `- [7] CheckBox "Reset" [id=chk-reset enabled=false selected=false actions=[toggle]]`
	if got := FormatNodeLine(node); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	node.Enabled = boolPtr(true)
	want = `- [7] CheckBox "Reset" [id=chk-reset selected=false actions=[toggle]]`
	if got := FormatNodeLine(node); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestFormatNodeLine_ToggleSelectionState(t *testing.T) {
	node := testNode(115, "Button", "Rapid charge")
	node.AutomationID = "rapid-charge-checkbox"
	node.Actions = []string{"toggle", "set_value"}
	node.Selected = boolPtr(true)
	want := `- [115] Button "Rapid charge" [id=rapid-charge-checkbox selected=true actions=[toggle,set_value]]`
	if got := FormatNodeLine(node); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	node.Selected = boolPtr(false)
	want = `- [115] Button "Rapid charge" [id=rapid-charge-checkbox selected=false actions=[toggle,set_value]]`
	if got := FormatNodeLine(node); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	node.Selected = nil
	want = `- [115] Button "Rapid charge" [id=rapid-charge-checkbox actions=[toggle,set_value]]`
	if got := FormatNodeLine(node); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}

	item := testNode(-1, "ListItem", "Archived")
	item.AutomationID = "itmArchived"
	item.Selected = boolPtr(true)
	want = `- ListItem "Archived" [id=itmArchived selected=true]`
	if got := FormatNodeLine(item); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestFormatNodeLine_DisplayOnlyRowsKeepAutomationID(t *testing.T) {
	label := testNode(-1, "Text", "RP-20417")
	label.AutomationID = "lblAgent"
	if got, want := FormatNodeLine(label), `- Text "RP-20417" [id=lblAgent]`; got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	status := testNode(-1, "Text", "Offline")
	status.AutomationID = "lblStatus"
	status.Value = "since 10:15"
	status.Enabled = boolPtr(false)
	if got, want := FormatNodeLine(status), `- Text "Offline" = "since 10:15" [id=lblStatus enabled=false]`; got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	secret := testNode(-1, "Edit", "PIN")
	secret.AutomationID = "txtPin"
	secret.IsPassword = boolPtr(true)
	if got, want := FormatNodeLine(secret), `- Edit "PIN" [id=txtPin password]`; got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	bare := testNode(-1, "Text", "Agent:")
	if got, want := FormatNodeLine(bare), `- Text "Agent:"`; got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestFormatNodeLine_PasswordMarking(t *testing.T) {
	n := testNode(1, "Edit", "Password")
	n.Actions = []string{"set_value"}
	n.IsPassword = boolPtr(true)
	if got, want := FormatNodeLine(n), `- [1] Edit "Password" [password actions=[set_value]]`; got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	n.IsPassword = boolPtr(false)
	if got, want := FormatNodeLine(n), `- [1] Edit "Password" [actions=[set_value]]`; got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	n.Index = -1
	n.IsPassword = boolPtr(true)
	if got, want := FormatNodeLine(n), `- Edit "Password" [password]`; got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	n.IsPassword = boolPtr(false)
	if got, want := FormatNodeLine(n), `- Edit "Password"`; got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestControlTypeName(t *testing.T) {
	if got := ControlTypeName(50000); got != "Button" {
		t.Fatalf("50000 = %q", got)
	}
	if got := ControlTypeName(50004); got != "Edit" {
		t.Fatalf("50004 = %q", got)
	}
	if got := ControlTypeName(50040); got != "AppBar" {
		t.Fatalf("50040 = %q", got)
	}
	if got := ControlTypeName(49999); got != "Unknown" {
		t.Fatalf("49999 = %q", got)
	}
}

func TestTextEntryIsPassword(t *testing.T) {
	cases := []struct {
		in    *bool
		ctype string
		want  *bool
	}{
		{boolPtr(true), "Button", boolPtr(true)},
		{boolPtr(true), "Edit", boolPtr(true)},
		{boolPtr(false), "Edit", boolPtr(false)},
		{boolPtr(false), "Slider", nil},
		{boolPtr(false), "Document", nil},
		{boolPtr(false), "Button", nil},
		{nil, "Edit", nil},
	}
	for _, c := range cases {
		if got := TextEntryIsPassword(c.in, c.ctype); !boolPtrEq(got, c.want) {
			t.Fatalf("TextEntryIsPassword(%v,%q) = %v, want %v", c.in, c.ctype, got, c.want)
		}
	}
}

func TestRedactPasswordValue(t *testing.T) {
	if _, ok := RedactPasswordValue("hunter2", true, boolPtr(true)); ok {
		t.Fatal("password value must be dropped")
	}
	if v, ok := RedactPasswordValue("hunter2", true, boolPtr(false)); !ok || v != "hunter2" {
		t.Fatalf("got %q %v", v, ok)
	}
	if v, ok := RedactPasswordValue("hunter2", true, nil); !ok || v != "hunter2" {
		t.Fatalf("got %q %v", v, ok)
	}
}

func boolPtrEq(a, b *bool) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}
