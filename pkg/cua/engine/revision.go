package engine

import (
	"fmt"
	"sync"
	"time"
)

// Per-window UI-tree revision, port of ui_tree_revision.rs. Every
// get_window_state tree read records its rendered rows; a window's revision
// stays the same while reads of the same view return the same rows and moves
// to a new, larger value when they change. An action carrying
// ui_tree_revision is checked before delivery and refused with
// stale_revision when a later read saw the tree change.

// ViewKey inputs identify the view a snapshot was read with; a diff is only
// meaningful between two reads of the same view.
type ViewKey struct {
	Query       string
	MaxElements int
	MaxDepth    int
}

// Revision caps (ui_tree_revision.rs): views remembered per window, windows
// remembered (least recently read dropped).
const (
	ViewsPerWindow = 4
	WindowsCap     = 64
)

type revisionEntry struct {
	revision uint64
	views    []viewHash // most recent last
	lastRead uint64
}

type viewHash struct {
	key  ViewKey
	hash uint64
}

type revisionLedger struct {
	windows      map[revisionWindow]revisionEntry
	reads        uint64
	lastRevision uint64
}

type revisionWindow struct {
	pid      uint32
	windowID uint64
}

// RevisionLedger is the process-wide revision bookkeeping. The zero value is
// ready; all methods are safe for concurrent use.
type RevisionLedger struct {
	mu     sync.Mutex
	ledger revisionLedger
}

// NewRevisionLedger builds an empty ledger.
func NewRevisionLedger() *RevisionLedger {
	return &RevisionLedger{ledger: revisionLedger{windows: map[revisionWindow]revisionEntry{}}}
}

// nextRevision is the larger of the previous one plus one and the wall clock
// in microseconds, so revisions only grow and one handed out by an earlier
// process stays below those of a later process.
func nextRevision(last *uint64) uint64 {
	nowUs := uint64(time.Now().UnixMicro())
	*last = max(*last+1, nowUs)
	return *last
}

// rowsHash hashes the rendered rows. Any stable hash does: the ledger only
// ever compares hashes it computed itself.
func rowsHash(markdown string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := 0; i < len(markdown); i++ {
		h ^= uint64(markdown[i])
		h *= prime64
	}
	return h
}

// RecordRevision records a tree read of (pid, windowID) and returns the
// window's revision. The first read of a window, and a read whose rows
// differ from the last read of the same view, take a new revision. A view
// read for the first time keeps the window's revision.
func (l *RevisionLedger) RecordRevision(pid uint32, windowID uint64, view ViewKey, markdown string) uint64 {
	hash := rowsHash(markdown)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ledger.reads++
	read := l.ledger.reads
	key := revisionWindow{pid: pid, windowID: windowID}
	entry, ok := l.ledger.windows[key]
	if !ok {
		entry = revisionEntry{revision: nextRevision(&l.ledger.lastRevision), lastRead: read}
	}
	entry.lastRead = read
	pos := -1
	for i := range entry.views {
		if entry.views[i].key == view {
			pos = i
			break
		}
	}
	if pos >= 0 {
		previous := entry.views[pos].hash
		entry.views = append(entry.views[:pos], entry.views[pos+1:]...)
		if previous != hash {
			entry.revision = nextRevision(&l.ledger.lastRevision)
		}
	} else if len(entry.views) >= ViewsPerWindow {
		entry.views = entry.views[1:]
	}
	entry.views = append(entry.views, viewHash{key: view, hash: hash})
	l.ledger.windows[key] = entry
	if len(l.ledger.windows) > WindowsCap {
		var oldest revisionWindow
		first := true
		for w, e := range l.ledger.windows {
			if first || e.lastRead < l.ledger.windows[oldest].lastRead {
				oldest = w
				first = false
			}
		}
		delete(l.ledger.windows, oldest)
	}
	return entry.revision
}

// CurrentRevision returns the window's current revision, and whether this
// ledger has read its tree.
func (l *RevisionLedger) CurrentRevision(pid uint32, windowID uint64) (uint64, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry, ok := l.ledger.windows[revisionWindow{pid: pid, windowID: windowID}]
	return entry.revision, ok
}

// CheckRevision checks the revision an action was planned from against its
// target window's current revision. The refusal is stale_revision with
// reason changed / no_revision (ui_tree_revision::check). Upstream's third
// reason, unknown_window, covers the element_token-only window resolution —
// not ported: our schema makes pid and window_id required, so the window is
// always named and an unread one is no_revision.
func (l *RevisionLedger) CheckRevision(tool string, expected uint64, pid uint32, windowID uint64) error {
	now, ok := l.CurrentRevision(pid, windowID)
	if ok && now == expected {
		return nil
	}
	var reason, message string
	if !ok {
		reason = "no_revision"
		message = fmt.Sprintf("%s refused: this driver has no ui_tree_revision for the window. "+
			"Read it with get_window_state and plan the action from that read.", tool)
	} else {
		reason = "changed"
		message = fmt.Sprintf("%s refused: the window's tree changed since ui_tree_revision %d "+
			"(now %d). Read it again with get_window_state and plan the action from that read.",
			tool, expected, now)
	}
	return &RevisionRefusal{Refusal: Refusal{Code: "stale_revision", Message: message}, Reason: reason, Expected: expected, Current: now, HasCurrent: ok}
}

// RevisionRefusal is the stale_revision refusal with its upstream structured
// fields (reason, expected, current).
type RevisionRefusal struct {
	Refusal
	Reason     string
	Expected   uint64
	Current    uint64
	HasCurrent bool
}
