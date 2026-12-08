package engine

import (
	"fmt"
	"sync"
	"sync/atomic"
)

// Snapshot store / element staleness, port of snapshot_store.rs +
// element_token.rs (session-less: one current snapshot per (pid, window),
// no session lanes, no bare-row attribution, no since reads).

// LRU cap and pid cap (element_token.rs LRU_CAP_PER_PID / snapshot_store.rs).
const (
	LRUCapPerPID = 8
	PIDCap       = 64
	// How many retired snapshot ids the store remembers, so a refusal for a
	// token whose snapshot is gone is still recognizably stale.
	RetiredMemory = 256
)

// STALETokenError is upstream STALE_TOKEN_ERROR.
const STALETokenError = "element_token is stale; call get_window_state again to refresh"

var snapshotCounter atomic.Uint32

// MintSnapshotID hands out process-wide ids starting at 1.
func MintSnapshotID() uint32 { return snapshotCounter.Add(1) }

// FormatSnapshotID renders s%08x (element_token.rs format_snapshot_id).
func FormatSnapshotID(id uint32) string { return fmt.Sprintf("s%08x", id) }

// TokenFor renders `<snapshot_id>:<row>`.
func TokenFor(snapshotID uint32, elementIndex int) string {
	return fmt.Sprintf("%s:%d", FormatSnapshotID(snapshotID), elementIndex)
}

// ParseToken parses `<snapshot_id>:<row>`; the handle must be `s` + exactly
// 8 hex chars. A bare row number (no colon) is not a token.
func ParseToken(token string) (uint32, int, bool) {
	handle, index, ok := cutToken(token)
	if !ok {
		return 0, 0, false
	}
	id, ok := ParseSnapshotHandle(handle)
	if !ok {
		return 0, 0, false
	}
	n := 0
	if index == "" || len(index) > 18 {
		return 0, 0, false
	}
	for _, c := range index {
		if c < '0' || c > '9' {
			return 0, 0, false
		}
		n = n*10 + int(c-'0')
	}
	return id, n, true
}

func cutToken(token string) (handle, index string, ok bool) {
	for i := 0; i < len(token); i++ {
		if token[i] == ':' {
			return token[:i], token[i+1:], true
		}
	}
	return "", "", false
}

// ParseSnapshotHandle parses `s` + exactly 8 hex chars.
func ParseSnapshotHandle(handle string) (uint32, bool) {
	hex, ok := cutPrefixS(handle)
	if !ok || len(hex) != 8 {
		return 0, false
	}
	var v uint32
	for i := 0; i < len(hex); i++ {
		c := hex[i]
		var d uint32
		switch {
		case c >= '0' && c <= '9':
			d = uint32(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint32(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint32(c-'A') + 10
		default:
			return 0, false
		}
		v = v*16 + d
	}
	return v, true
}

func cutPrefixS(s string) (string, bool) {
	if len(s) >= 1 && s[0] == 's' {
		return s[1:], true
	}
	return "", false
}

// CurrentSnapshot is a snapshot a refusal names as current, so the caller
// can tell whether it already holds a newer one instead of re-reading blind.
type CurrentSnapshot struct {
	SnapshotID string
	WindowID   uint64
}

// CurrentSnapshotsPhrase is `current snapshots for pid P: sXXXXXXXX (window
// H)` — the phrase every stale refusal shares.
func CurrentSnapshotsPhrase(pid uint32, current []CurrentSnapshot) string {
	if len(current) == 0 {
		return fmt.Sprintf("current snapshots for pid %d: none", pid)
	}
	s := fmt.Sprintf("current snapshots for pid %d:", pid)
	for i, c := range current {
		if i > 0 {
			s += ","
		}
		s += fmt.Sprintf(" %s (window %d)", c.SnapshotID, c.WindowID)
	}
	return s
}

// ZoomContext is the zoom tool's coordinate context: the crop origin and
// inverse scale that map zoom-image pixels back to window pixels.
type ZoomContext struct {
	OriginX, OriginY float64
	ScaleInv         float64
}

// Frame is the screenshot coordinate frame a snapshot's pixel coordinates
// refer to. Scale is native-image-width / delivered-image-width.
type Frame struct {
	Scale            float64
	W, H             int
	NativeW, NativeH int
	Zoom             *ZoomContext
}

// Snapshot is one published tree read.
type Snapshot struct {
	ID                 uint32
	WindowID           uint64
	Elements           []Element
	Frame              *Frame
	ReadWhileMinimized bool
}

// clone copies the snapshot's mutable parts. Publish nils a replaced
// snapshot's Elements and RefreshScreenshot / SetZoom swap its Frame under
// the lock; a reader that keeps the store's own pointer would race those
// writes. The elements themselves (and a ZoomContext) are shared: they are
// never mutated, only Released.
func (snap *Snapshot) clone() *Snapshot {
	out := *snap
	if snap.Elements != nil {
		out.Elements = append([]Element(nil), snap.Elements...)
	}
	if snap.Frame != nil {
		frame := *snap.Frame
		out.Frame = &frame
	}
	return &out
}

// BitmapToScreen converts window-local screenshot pixels to screen
// coordinates: the capture crops the PrintWindow bitmap to the DWM frame
// with a 1px inset, so the bitmap origin is (dwm.left+1, dwm.top+1), scaled
// by the delivered/native ratio.
func BitmapToScreen(b Backend, hwnd uint64, px, py int32, scale float64) (int32, int32) {
	left, top, ok := b.WindowCaptureOrigin(hwnd)
	if !ok {
		left, top = 0, 0
	}
	return left + int32(float64(px)*scale), top + int32(float64(py)*scale)
}

type storeEntry struct {
	snapshot *Snapshot
	windowID uint64
}

// Store keeps one current snapshot per (pid, window_id), LRU-bounded.
type Store struct {
	mu      sync.Mutex
	lanes   map[uint32][]storeEntry // pid → entries, oldest first
	retired []uint32
}

// NewStore builds an empty store.
func NewStore() *Store {
	return &Store{lanes: map[uint32][]storeEntry{}}
}

func (s *Store) rememberRetired(ids []uint32) {
	for _, id := range ids {
		if len(s.retired) == RetiredMemory {
			s.retired = s.retired[1:]
		}
		s.retired = append(s.retired, id)
	}
}

// CurrentSnapshots lists the pid's current snapshots in refusal shape.
func (s *Store) CurrentSnapshots(pid uint32) []CurrentSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currentSnapshots(pid)
}

// currentSnapshots is CurrentSnapshots under the lock.
func (s *Store) currentSnapshots(pid uint32) []CurrentSnapshot {
	var out []CurrentSnapshot
	for _, e := range s.lanes[pid] {
		out = append(out, CurrentSnapshot{SnapshotID: FormatSnapshotID(e.snapshot.ID), WindowID: e.windowID})
	}
	return out
}

// Publish replaces the pid's current snapshot of the window, releasing the
// replaced snapshot's elements and remembering their ids as retired. scale <=
// 0 records that this read delivered no actionable screenshot; a tree-only
// publish keeps the replaced snapshot's frame (same image, same size).
// Returns the new snapshot id and the ids it replaced or evicted.
func (s *Store) Publish(pid uint32, windowID uint64, tree *Tree, scale float64, w, h, nativeW, nativeH int) (uint32, []uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lane := s.lanes[pid]
	var replaced *storeEntry
	var kept []storeEntry
	for _, e := range lane {
		if e.windowID == windowID {
			replaced = &storeEntry{snapshot: e.snapshot, windowID: e.windowID}
			continue
		}
		kept = append(kept, e)
	}
	var invalidated []uint32
	var retiredSnapshots []*Snapshot
	if replaced != nil {
		invalidated = append(invalidated, replaced.snapshot.ID)
		retiredSnapshots = append(retiredSnapshots, replaced.snapshot)
	}
	// LRU: 8 windows per pid; evict the oldest owned entry.
	if len(kept) >= LRUCapPerPID {
		invalidated = append(invalidated, kept[0].snapshot.ID)
		retiredSnapshots = append(retiredSnapshots, kept[0].snapshot)
		kept = kept[1:]
	}
	// Frame: a capture brings its own frame; a tree-only read keeps the
	// replaced snapshot's frame (the window's size is unchanged for our
	// session-less contract's purposes).
	var frame *Frame
	if scale > 0 {
		frame = &Frame{Scale: scale, W: w, H: h, NativeW: nativeW, NativeH: nativeH}
	} else if replaced != nil && replaced.snapshot.Frame != nil {
		old := *replaced.snapshot.Frame
		old.Zoom = nil // a new read invalidates the zoom context
		frame = &old
	}
	id := MintSnapshotID()
	snapshot := &Snapshot{ID: id, WindowID: windowID, Frame: frame}
	if tree != nil {
		// Actionable rows carry their retained element; the element list is
		// index-aligned with the rows' Index fields.
		elements := make([]Element, 0, len(tree.Nodes))
		for i := range tree.Nodes {
			if tree.Nodes[i].Element != nil {
				elements = append(elements, tree.Nodes[i].Element)
			}
		}
		snapshot.Elements = elements
		snapshot.ReadWhileMinimized = tree.ReadWhileMinimized
	}
	kept = append(kept, storeEntry{snapshot: snapshot, windowID: windowID})
	// 64 pids: evict the pid with the oldest lane when over the cap.
	if len(s.lanes) >= PIDCap {
		if _, ok := s.lanes[pid]; !ok {
			oldest := uint32(0)
			first := true
			for p, l := range s.lanes {
				if first || l[0].snapshot.ID < s.lanes[oldest][0].snapshot.ID {
					oldest = p
					first = false
				}
			}
			for _, e := range s.lanes[oldest] {
				invalidated = append(invalidated, e.snapshot.ID)
				retiredSnapshots = append(retiredSnapshots, e.snapshot)
			}
			delete(s.lanes, oldest)
		}
	}
	s.lanes[pid] = kept
	// Replaced/evicted snapshots' elements are released (Release is
	// idempotent) and their ids remembered so a stale token attributes.
	for _, snap := range retiredSnapshots {
		for _, el := range snap.Elements {
			el.Release()
		}
		snap.Elements = nil
	}
	s.rememberRetired(invalidated)
	return id, invalidated
}

// RefreshScreenshot refreshes the window's current snapshot's pixel frame in
// place, keeping its id, its elements and their tokens (the screenshot-only
// read). Returns the kept snapshot id, or false when there is no element
// snapshot yet (the caller then publishes a new one).
func (s *Store) RefreshScreenshot(pid uint32, windowID uint64, scale float64, w, h, nativeW, nativeH int) (uint32, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lane, ok := s.lanes[pid]
	if !ok {
		return 0, false
	}
	for i := range lane {
		if lane[i].windowID != windowID {
			continue
		}
		snap := lane[i].snapshot
		if len(snap.Elements) == 0 {
			return 0, false
		}
		snap.Frame = &Frame{Scale: scale, W: w, H: h, NativeW: nativeW, NativeH: nativeH}
		return snap.ID, true
	}
	return 0, false
}

// SnapshotFor returns a copy of the pid's current snapshot of the window:
// the elements slice and the frame are copied under the lock, so a
// concurrent Publish (which nils the replaced snapshot's elements) or
// RefreshScreenshot / SetZoom (which swap the frame) cannot race the
// caller's reads.
func (s *Store) SnapshotFor(pid uint32, windowID uint64) (*Snapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.lanes[pid] {
		if e.windowID == windowID {
			return e.snapshot.clone(), true
		}
	}
	return nil, false
}

// Resolve resolves an element_token against the pid's current snapshots
// (upstream snapshot_store.rs resolve): a full token names its snapshot by
// id, whichever window it was read under, and a windowID — when given —
// must agree with that snapshot's window. Refusals: malformed token →
// invalid_element_token ("use <snapshot_id>:<row>"); bare row number →
// invalid_element_token ("pass the full token"); token's snapshot not
// current → stale_element_token naming the current snapshots; window
// disagreement → conflicting_element_target; row out of range →
// invalid_element_token ("rows [0] to [N-1] only").
func (s *Store) Resolve(pid uint32, token string, windowID uint64) (*Snapshot, int, Element, *Refusal) {
	id, index, ok := ParseToken(token)
	if !ok {
		// A bare row number (all digits) gets its own wording.
		if isAllDigits(token) {
			return nil, 0, nil, &Refusal{Code: "invalid_element_token",
				Message: fmt.Sprintf("element_token %q is a bare row number: pass the full token <snapshot_id>:<row>, e.g. %s:%s.", token, FormatSnapshotID(2), token)}
		}
		return nil, 0, nil, &Refusal{Code: "invalid_element_token",
			Message: fmt.Sprintf("element_token %q has invalid format: use <snapshot_id>:<row>.", token)}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var found *Snapshot
	for _, e := range s.lanes[pid] {
		if e.snapshot.ID == id {
			found = e.snapshot
			break
		}
	}
	if found == nil {
		phrase := CurrentSnapshotsPhrase(pid, s.currentSnapshots(pid))
		return nil, 0, nil, &Refusal{Code: "stale_element_token",
			Message: fmt.Sprintf("%s; %s", STALETokenError, phrase)}
	}
	if windowID != 0 && windowID != found.WindowID {
		return nil, 0, nil, &Refusal{Code: "conflicting_element_target",
			Message: "element_token conflicts with window_id"}
	}
	if index < 0 || index >= len(found.Elements) {
		rows := "no rows"
		if n := len(found.Elements); n > 0 {
			rows = fmt.Sprintf("rows [0] to [%d] only", n-1)
		}
		return nil, 0, nil, &Refusal{Code: "invalid_element_token",
			Message: fmt.Sprintf("element_token %s is out of range: snapshot %s has %s (%d element(s)).",
				TokenFor(id, index), FormatSnapshotID(id), rows, len(found.Elements))}
	}
	return found.clone(), index, found.Elements[index], nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ScreenshotContext resolves the pid's current screenshot transform for the
// window (the pixel tools' scale source). Refusals carry the upstream
// wording the harness keys off.
func (s *Store) ScreenshotContext(pid uint32, windowID uint64) (float64, error) {
	snap, ok := s.SnapshotFor(pid, windowID)
	if !ok {
		return 0, &Refusal{Code: "screenshot_context_missing", Message: fmt.Sprintf(
			"No screenshot of window %d in this runtime: it has not been read yet. Call "+
				"get_window_state(pid:%d, window_id:%d) and take x,y from that window's own "+
				"screenshot; pixels read off another window's screenshot do not apply to it.",
			windowID, pid, windowID)}
	}
	if snap.Frame == nil {
		return 0, &Refusal{Code: "screenshot_context_missing", Message: fmt.Sprintf(
			"No screenshot frame for window %d: its latest read had no screenshot and the window "+
				"changed size since the last one (or it was never captured). Call "+
				"get_window_state(pid:%d, window_id:%d) with the default screenshot and take x,y "+
				"from that image.", windowID, pid, windowID)}
	}
	return snap.Frame.Scale, nil
}

// SetZoom records the zoom coordinate context on the snapshot the zoom was
// taken against; refused when the snapshot was replaced meanwhile
// (zoom_context_missing).
func (s *Store) SetZoom(pid uint32, windowID uint64, snapshotID uint32, zoom *ZoomContext) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.lanes[pid] {
		if e.windowID == windowID && e.snapshot.ID == snapshotID && e.snapshot.Frame != nil {
			e.snapshot.Frame.Zoom = zoom
			return nil
		}
	}
	return &Refusal{Code: "zoom_context_missing", Message: "The zoom coordinate context is missing or was replaced by a newer snapshot. Call get_window_state and zoom again on the same connection before using from_zoom coordinates."}
}

// RetiredCount is how many retired snapshot ids the store remembers (the
// bookkeeping a stale token's attribution uses; capped at RetiredMemory).
func (s *Store) RetiredCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.retired)
}

// Retired reports whether id was retired (replaced or evicted) and is still
// in the memory window.
func (s *Store) Retired(id uint32) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.retired {
		if r == id {
			return true
		}
	}
	return false
}

// ReleaseAll releases every held snapshot's elements (engine shutdown).
func (s *Store) ReleaseAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for pid, lane := range s.lanes {
		for _, e := range lane {
			for _, el := range e.snapshot.Elements {
				el.Release()
			}
		}
		delete(s.lanes, pid)
	}
}
