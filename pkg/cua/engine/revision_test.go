package engine

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Ports of ui_tree_revision.rs's tests.

func revisionView(maxElements int) ViewKey {
	return ViewKey{MaxElements: maxElements, MaxDepth: 25}
}

func TestRevision_SameRowsKeepRevisionChangedRowsMoveIt(t *testing.T) {
	l := NewRevisionLedger()
	first := l.RecordRevision(9101, 1, revisionView(250), `- [1] Button "OK"`)
	again := l.RecordRevision(9101, 1, revisionView(250), `- [1] Button "OK"`)
	if first != again {
		t.Fatalf("same rows moved the revision: %d → %d", first, again)
	}
	changed := l.RecordRevision(9101, 1, revisionView(250), `- [1] Button "Done"`)
	if changed <= first {
		t.Fatalf("changed rows must move forward: %d > %d", changed, first)
	}
	if now, ok := l.CurrentRevision(9101, 1); !ok || now != changed {
		t.Fatalf("current = %d %v, want %d", now, ok, changed)
	}
}

func TestRevision_NewViewKeepsRevisionOwnChangeMovesIt(t *testing.T) {
	l := NewRevisionLedger()
	first := l.RecordRevision(9102, 1, revisionView(250), `- [1] Button "OK"`)
	other := l.RecordRevision(9102, 1, revisionView(10), `- [1] Button "OK" (short)`)
	if first != other {
		t.Fatalf("a first read of a new view moved the revision: %d → %d", first, other)
	}
	if got := l.RecordRevision(9102, 1, revisionView(250), `- [1] Button "OK"`); got != first {
		t.Fatalf("alternating views with unchanged rows moved it: %d → %d", first, got)
	}
	if got := l.RecordRevision(9102, 1, revisionView(10), `- [1] Button "OK" (short)`); got != first {
		t.Fatalf("alternating views with unchanged rows moved it: %d → %d", first, got)
	}
	if got := l.RecordRevision(9102, 1, revisionView(10), `- [1] Button "Done"`); got <= first {
		t.Fatalf("changed rows must move it: %d > %d", got, first)
	}
}

func TestRevision_WindowsHaveTheirOwnRevisions(t *testing.T) {
	l := NewRevisionLedger()
	a := l.RecordRevision(9103, 1, revisionView(250), `- [1] Button "OK"`)
	b := l.RecordRevision(9103, 2, revisionView(250), `- [1] Button "OK"`)
	if a == b {
		t.Fatalf("two windows share a revision %d", a)
	}
	if now, ok := l.CurrentRevision(9103, 1); !ok || now != a {
		t.Fatalf("current = %d %v, want %d", now, ok, a)
	}
	if _, ok := l.CurrentRevision(9103, 3); ok {
		t.Fatal("unread window must have no revision")
	}
}

func revisionRefusalCode(err error) (string, string, string) {
	rr, ok := err.(*RevisionRefusal)
	if !ok {
		return "", "", ""
	}
	return rr.Code, rr.Reason, rr.Message
}

func TestRevision_CurrentPassesAndMovedRefused(t *testing.T) {
	l := NewRevisionLedger()
	rev := l.RecordRevision(9104, 7, revisionView(250), `- [1] Button "OK"`)
	if err := l.CheckRevision("click", rev, 9104, 7); err != nil {
		t.Fatalf("current revision refused: %v", err)
	}
	now := l.RecordRevision(9104, 7, revisionView(250), `- [1] Button "Done"`)
	err := l.CheckRevision("click", rev, 9104, 7)
	if err == nil {
		t.Fatal("moved revision must refuse")
	}
	code, reason, _ := revisionRefusalCode(err)
	if code != "stale_revision" || reason != "changed" {
		t.Fatalf("refusal = %s/%s", code, reason)
	}
	rr := err.(*RevisionRefusal)
	if rr.Expected != rev || rr.Current != now {
		t.Fatalf("expected/current = %d/%d, want %d/%d", rr.Expected, rr.Current, rev, now)
	}
}

func TestRevision_UnreadWindowRefused(t *testing.T) {
	l := NewRevisionLedger()
	err := l.CheckRevision("click", 5, 9105, 1)
	if err == nil {
		t.Fatal("unread window must refuse")
	}
	code, reason, msg := revisionRefusalCode(err)
	if code != "stale_revision" || reason != "no_revision" {
		t.Fatalf("refusal = %s/%s", code, reason)
	}
	if !strings.Contains(msg, "has no ui_tree_revision") {
		t.Fatalf("message = %q", msg)
	}
}

func TestRevision_RevisionsTrackWallClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var last uint64
		first := nextRevision(&last)
		// The bubble's clock does not advance while this runs, so the first
		// revision is exactly the wall clock in microseconds, and `last`
		// tracks what was handed out.
		nowUs := uint64(time.Now().UnixMicro())
		if first != nowUs || last != first {
			t.Fatalf("first = %d last = %d, want both = now %d", first, last, nowUs)
		}
		if got := nextRevision(&last); got != first+1 {
			t.Fatalf("a second revision must grow past the clock: %d, want %d", got, first+1)
		}
		ahead := ^uint64(0) / 2
		if got := nextRevision(&ahead); got != ^uint64(0)/2+1 {
			t.Fatalf("nextRevision past a huge last = %d", got)
		}
	})
}

func TestRevision_WindowsLRU(t *testing.T) {
	l := NewRevisionLedger()
	for p := uint32(1); p <= WindowsCap; p++ {
		l.RecordRevision(p, 1, revisionView(250), `- [1] Button "OK"`)
	}
	if _, ok := l.CurrentRevision(1, 1); !ok {
		t.Fatal("full ledger still holds window 1")
	}
	l.RecordRevision(WindowsCap+1, 1, revisionView(250), `- [1] Button "OK"`)
	if _, ok := l.CurrentRevision(1, 1); ok {
		t.Fatal("the least recently read window must be dropped")
	}
	if _, ok := l.CurrentRevision(2, 1); !ok {
		t.Fatal("other windows stay")
	}
}

func TestRevision_ViewLRUCap(t *testing.T) {
	l := NewRevisionLedger()
	rev := l.RecordRevision(9106, 1, revisionView(1), `- [1] Button "OK"`)
	// Fill the per-window view list past ViewsPerWindow; the oldest view's
	// slot is forgotten, so re-reading it is a first read of a view again and
	// keeps the revision.
	for i := 2; i <= ViewsPerWindow+1; i++ {
		l.RecordRevision(9106, 1, revisionView(i), `- [1] Button "OK"`)
	}
	if got := l.RecordRevision(9106, 1, revisionView(1), `- [1] Button "OK"`); got != rev {
		t.Fatalf("a forgotten view's first re-read must keep the revision: %d vs %d", got, rev)
	}
	// The re-read made view(1) most recent; changing its rows now moves it.
	if got := l.RecordRevision(9106, 1, revisionView(1), `- [1] Button "Done"`); got <= rev {
		t.Fatalf("changed rows must move it: %d > %d", got, rev)
	}
}

func TestRowsHashStable(t *testing.T) {
	first := rowsHash("abc")
	if first != rowsHash("abc") {
		t.Fatal("hash must be stable")
	}
	if first == rowsHash("abd") {
		t.Fatal("different rows must hash differently")
	}
}
