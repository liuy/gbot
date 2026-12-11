package engine

import (
	"strings"
	"testing"
)

// revision_mutants_test.go pins the freshness ledger: rowsHash byte-for-byte,
// the two cap literals through behaviors their loops cannot adapt to, the
// LRU's re-read refresh, the changed-rows revision move through a view-list
// state, and the stale_revision refusal's structured fields.

// The hash is FNV-1 over the rendered rows: a skipped first byte, a dropped
// multiply or a shifted prime all change these exact values, and XOR-only
// hashing folds byte order away.
func TestRowsHash_ExactValues(t *testing.T) {
	if got := rowsHash("x"); got != 12638214688346347271 {
		t.Fatalf("rowsHash(%q) = %d", "x", got)
	}
	if got := rowsHash("xy"); got != 644383116220033818 {
		t.Fatalf("rowsHash(%q) = %d", "xy", got)
	}
	if got := rowsHash("ab"); got == rowsHash("ba") {
		t.Fatalf("rowsHash must be order-sensitive: ab = ba = %d", got)
	}
}

// ViewsPerWindow is exactly 4. The existing test derives its loop from the
// constant, so the caps are pinned here by the observable forget/move split:
//
//   - after five distinct views the first view is forgotten (its changed
//     re-read keeps the revision) — a cap of 5 keeps it and moves the
//     revision, as does a disabled eviction;
//   - after four distinct views it is still remembered (a changed re-read
//     moves the revision) — a cap of 3 forgot it at the fourth;
//   - after a fifth view read, the SECOND view is still remembered — a
//     two-at-a-time eviction dropped it.
func TestRevision_ViewsPerWindowIsExactlyFour(t *testing.T) {
	l := NewRevisionLedger()
	rev := l.RecordRevision(9201, 1, revisionView(1), `- [1] Button "OK"`)
	for i := 2; i <= 5; i++ {
		l.RecordRevision(9201, 1, revisionView(i), `- [1] Button "OK"`)
	}
	if got := l.RecordRevision(9201, 1, revisionView(1), `- [1] Button "Done"`); got != rev {
		t.Fatalf("a forgotten view's changed re-read must keep the revision: %d vs %d", got, rev)
	}

	l = NewRevisionLedger()
	rev = l.RecordRevision(9202, 1, revisionView(1), `- [1] Button "OK"`)
	for i := 2; i <= 4; i++ {
		l.RecordRevision(9202, 1, revisionView(i), `- [1] Button "OK"`)
	}
	if got := l.RecordRevision(9202, 1, revisionView(1), `- [1] Button "Done"`); got <= rev {
		t.Fatalf("the fourth view must not evict the first: %d vs %d", got, rev)
	}

	l = NewRevisionLedger()
	rev = l.RecordRevision(9203, 1, revisionView(1), `- [1] Button "OK"`)
	for i := 2; i <= 5; i++ {
		l.RecordRevision(9203, 1, revisionView(i), `- [1] Button "OK"`)
	}
	if got := l.RecordRevision(9203, 1, revisionView(2), `- [1] Button "Done"`); got <= rev {
		t.Fatalf("view 2 must survive the fifth view's read: %d vs %d", got, rev)
	}
}

// The window LRU refreshes a window's recency on re-read: after touching
// window 1 again, the overflow evicts window 2, not window 1.
func TestRevision_LRURefreshesOnReread(t *testing.T) {
	l := NewRevisionLedger()
	for p := uint32(1); p <= WindowsCap; p++ {
		l.RecordRevision(p, 1, revisionView(250), `- [1] Button "OK"`)
	}
	l.RecordRevision(1, 1, revisionView(250), `- [1] Button "OK"`)
	l.RecordRevision(WindowsCap+1, 1, revisionView(250), `- [1] Button "OK"`)
	if _, ok := l.CurrentRevision(1, 1); !ok {
		t.Fatal("the refreshed window must not be evicted")
	}
	if _, ok := l.CurrentRevision(2, 1); ok {
		t.Fatal("the untouched window must be evicted")
	}
}

// WindowsCap bounds the windows map (least recently read dropped). The LRU
// test above loops on the constant, so a ±1 on the literal adapts; this fill
// uses the literal 65 itself: after exactly 65 one-record windows the oldest
// read (window 1) is gone, its neighbor (window 2) and the newest (window 65)
// are still there — a cap of 63 evicts window 2 too, a cap of 65 keeps
// window 1.
func TestRevision_WindowsCapIsExactlySixtyFour(t *testing.T) {
	l := NewRevisionLedger()
	for p := uint32(1); p <= 65; p++ {
		l.RecordRevision(p, 1, revisionView(250), `- [1] Button "OK"`)
	}
	if _, ok := l.CurrentRevision(1, 1); ok {
		t.Fatal("the 65-window fill must evict window 1")
	}
	if _, ok := l.CurrentRevision(2, 1); !ok {
		t.Fatal("window 2 must survive the 65-window fill")
	}
	if _, ok := l.CurrentRevision(65, 1); !ok {
		t.Fatal("window 65 must survive the 65-window fill")
	}
}

// The first read of a window hands out a real revision, never the zero value.
func TestRevision_FirstReadIsNonZero(t *testing.T) {
	l := NewRevisionLedger()
	if rev := l.RecordRevision(9204, 1, revisionView(250), `- [1] Button "OK"`); rev == 0 {
		t.Fatal("the first read's revision = 0")
	}
}

// A changed view re-read moves the revision even after that view's hash
// changed back and forth: the matched view must be replaced, not duplicated.
func TestRevision_ChangedRowsMoveAfterFlipFlop(t *testing.T) {
	l := NewRevisionLedger()
	view := revisionView(250)
	l.RecordRevision(9205, 1, view, `- [1] Button "A"`)
	second := l.RecordRevision(9205, 1, view, `- [1] Button "B"`)
	third := l.RecordRevision(9205, 1, view, `- [1] Button "A"`)
	if third <= second {
		t.Fatalf("reverting the rows must move the revision again: %d vs %d", third, second)
	}
}

// CheckRevision refuses an unread window even when the expected revision is
// 0 — the zero must not alias "matches the zero-value current".
func TestRevision_UnreadWindowRefusedAtZeroExpected(t *testing.T) {
	l := NewRevisionLedger()
	err := l.CheckRevision("click", 0, 9206, 1)
	if err == nil {
		t.Fatal("expected 0 must not match an unread window")
	}
	if _, reason, _ := revisionRefusalCode(err); reason != "no_revision" {
		t.Fatalf("reason = %s, want no_revision", reason)
	}
}

// The changed refusal names the expected and current revisions in its message
// and carries HasCurrent: true on a read window, false on an unread one.
func TestRevision_ChangedRefusalMessageAndHasCurrent(t *testing.T) {
	l := NewRevisionLedger()
	rev := l.RecordRevision(9207, 1, revisionView(250), `- [1] Button "OK"`)
	l.RecordRevision(9207, 1, revisionView(250), `- [1] Button "Done"`)
	err := l.CheckRevision("click", rev, 9207, 1)
	rr, ok := err.(*RevisionRefusal)
	if !ok {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(rr.Message, "tree changed since") {
		t.Fatalf("message = %q, want the changed wording", rr.Message)
	}
	if !rr.HasCurrent {
		t.Fatal("a changed refusal must carry HasCurrent")
	}
	unread := l.CheckRevision("click", rev, 9207, 2)
	rr2, ok := unread.(*RevisionRefusal)
	if !ok {
		t.Fatalf("err = %v", unread)
	}
	if rr2.HasCurrent {
		t.Fatal("a no_revision refusal must not carry HasCurrent")
	}
}
