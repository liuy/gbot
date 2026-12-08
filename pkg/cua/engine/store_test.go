package engine

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// Ports of element_token.rs / snapshot_store.rs's refusal tests (the
// session-less store).

type fakeElem struct {
	released int
}

func (e *fakeElem) Center() (int32, int32)                   { return 0, 0 }
func (e *fakeElem) Rect() (int32, int32, int32, int32, bool) { return 0, 0, 0, 0, false }
func (e *fakeElem) IsEnabled() (bool, error)                 { return true, nil }
func (e *fakeElem) HasKeyboardFocus() (bool, error)          { return false, nil }
func (e *fakeElem) IsOffscreen() (bool, error)               { return false, nil }
func (e *fakeElem) SetFocus() error                          { return nil }
func (e *fakeElem) Invoke() error                            { return nil }
func (e *fakeElem) Toggle() error                            { return nil }
func (e *fakeElem) Select() error                            { return nil }
func (e *fakeElem) Expand() error                            { return nil }
func (e *fakeElem) SetValueRoute(string) (string, error)     { return "ValuePattern", nil }
func (e *fakeElem) IsComboBox() bool                         { return false }
func (e *fakeElem) ScrollIntoView() (int32, int32, bool)     { return 0, 0, false }
func (e *fakeElem) Scroll(string, int) error                 { return nil }
func (e *fakeElem) HasPattern(Pattern) bool                  { return false }
func (e *fakeElem) Release()                                 { e.released++ }

func fakeTree(n int) *Tree {
	t := &Tree{}
	for i := 0; i < n; i++ {
		t.Nodes = append(t.Nodes, Node{Index: i, Element: &fakeElem{}, ControlType: "Button"})
	}
	return t
}

func TestTokenRoundTrips(t *testing.T) {
	if got := TokenFor(0x1234, 42); got != "s00001234:42" {
		t.Fatalf("token = %q", got)
	}
	id, idx, ok := ParseToken(TokenFor(0x1234, 42))
	if !ok || id != 0x1234 || idx != 42 {
		t.Fatalf("parse = %d %d %v", id, idx, ok)
	}
	if got := TokenFor(1, 0); got != "s00000001:0" {
		t.Fatalf("token = %q", got)
	}
	if got := TokenFor(0, 999); got != "s00000000:999" {
		t.Fatalf("token = %q", got)
	}
	if got := TokenFor(0x00010001, 3); got != "s00010001:3" {
		t.Fatalf("token = %q", got)
	}
	if id, _, ok := ParseToken("s00010001:3"); !ok || id != 0x00010001 {
		t.Fatalf("parse = %d %v", id, ok)
	}
}

func TestParseTokenRejectsUnknownShape(t *testing.T) {
	for _, token := range []string{
		"", "x00001234:42", "s00001234", "s000012345:42", "s1234:42", "szzzzzzzz:42", "s00001234:abc",
	} {
		if _, _, ok := ParseToken(token); ok {
			t.Fatalf("%q parsed", token)
		}
	}
}

func TestStorePublishReplacesAndReleases(t *testing.T) {
	s := NewStore()
	old := &fakeElem{}
	_, _ = s.Publish(7, 100, &Tree{Nodes: []Node{{Index: 0, Element: Element(old)}}}, 1.0, 10, 10, 10, 10)
	if old.released != 0 {
		t.Fatalf("live snapshot released early (%d)", old.released)
	}
	id, _ := s.Publish(7, 100, fakeTree(2), 1.0, 10, 10, 10, 10)
	if old.released != 1 {
		t.Fatalf("replaced snapshot released %d times, want 1", old.released)
	}
	if !s.Retired(id - 1) {
		t.Fatal("replaced id must be remembered as retired")
	}
	_, idx, el, ref := s.Resolve(7, TokenFor(id, 1), 100)
	if ref != nil || idx != 1 || el == nil {
		t.Fatalf("resolve = %d %v %v", idx, el, ref)
	}
}

func TestStorePublishReturnsInvalidated(t *testing.T) {
	s := NewStore()
	first, _ := s.Publish(7, 100, fakeTree(1), 1.0, 0, 0, 0, 0)
	_, invalidated := s.Publish(7, 100, fakeTree(1), 1.0, 0, 0, 0, 0)
	if len(invalidated) != 1 || invalidated[0] != first {
		t.Fatalf("invalidated = %v, want [%d]", invalidated, first)
	}
}

func TestStoreLRUEvictionPerPID(t *testing.T) {
	s := NewStore()
	firstID, _ := s.Publish(7, 1, fakeTree(1), 1.0, 0, 0, 0, 0)
	for w := uint64(2); w <= LRUCapPerPID; w++ {
		s.Publish(7, w, fakeTree(1), 1.0, 0, 0, 0, 0)
	}
	// 8 windows held; a 9th evicts the first.
	_, invalidated := s.Publish(7, 9, fakeTree(1), 1.0, 0, 0, 0, 0)
	if len(invalidated) != 1 || invalidated[0] != firstID {
		t.Fatalf("invalidated = %v, want the LRU victim %d", invalidated, firstID)
	}
	if _, ok := s.SnapshotFor(7, 1); ok {
		t.Fatal("evicted window must be gone")
	}
	if _, ok := s.SnapshotFor(7, 2); !ok {
		t.Fatal("remaining windows stay")
	}
}

func TestStorePIDCap(t *testing.T) {
	s := NewStore()
	firstID, _ := s.Publish(1, 1, fakeTree(0), 1.0, 0, 0, 0, 0)
	for p := uint32(2); p <= PIDCap; p++ {
		id, inv := s.Publish(p, 1, fakeTree(0), 1.0, 0, 0, 0, 0)
		if id == 0 {
			t.Fatalf("pid %d: minted snapshot id 0", p)
		}
		if len(inv) != 0 {
			t.Fatalf("pid %d: filling to the cap must not evict, invalidated %v", p, inv)
		}
	}
	// The pid cap evicts the oldest lane when a NEW pid arrives.
	_, inv := s.Publish(PIDCap+1, 1, fakeTree(0), 1.0, 0, 0, 0, 0)
	if len(inv) != 1 || inv[0] != firstID {
		t.Fatalf("publishing pid %d must evict exactly pid 1's lane: got %v, want [%d]", PIDCap+1, inv, firstID)
	}
	if _, ok := s.SnapshotFor(1, 1); ok {
		t.Fatal("pid 1's lane must be evicted")
	}
	if _, ok := s.SnapshotFor(2, 1); !ok {
		t.Fatal("other lanes stay")
	}
}

func TestStoreResolveRefusals(t *testing.T) {
	s := NewStore()
	id, _ := s.Publish(7, 100, fakeTree(3), 1.0, 0, 0, 0, 0)

	// malformed token
	_, _, _, ref := s.Resolve(7, "garbage", 100)
	if ref == nil || ref.Code != "invalid_element_token" {
		t.Fatalf("malformed refusal = %v", ref)
	}
	if !contains(ref.Message, "has invalid format") {
		t.Fatalf("malformed message = %q", ref.Message)
	}
	// bare row number
	_, _, _, ref = s.Resolve(7, "3", 100)
	if ref == nil || ref.Code != "invalid_element_token" {
		t.Fatalf("bare-row refusal = %v", ref)
	}
	if !contains(ref.Message, "bare row number") || !contains(ref.Message, "pass the full token") {
		t.Fatalf("bare-row message = %q", ref.Message)
	}
	// out of range
	_, _, _, ref = s.Resolve(7, TokenFor(id, 3), 100)
	if ref == nil || ref.Code != "invalid_element_token" {
		t.Fatalf("range refusal = %v", ref)
	}
	if !contains(ref.Message, "rows [0] to [2] only") || !contains(ref.Message, "(3 element(s))") {
		t.Fatalf("range message = %q", ref.Message)
	}
	// empty snapshot out of range
	emptyID, _ := s.Publish(7, 101, fakeTree(0), 0, 0, 0, 0, 0)
	_, _, _, ref = s.Resolve(7, TokenFor(emptyID, 0), 101)
	if ref == nil || !contains(ref.Message, "no rows") {
		t.Fatalf("empty-snapshot message = %q", ref.Message)
	}
	// stale: another snapshot is current for the window
	newID, _ := s.Publish(7, 100, fakeTree(2), 1.0, 0, 0, 0, 0)
	_, _, _, ref = s.Resolve(7, TokenFor(id, 0), 100)
	if ref == nil || ref.Code != "stale_element_token" {
		t.Fatalf("stale refusal = %v", ref)
	}
	want := fmt.Sprintf("%s; %s", STALETokenError, CurrentSnapshotsPhrase(7, s.CurrentSnapshots(7)))
	if ref.Message != want {
		t.Fatalf("stale message = %q, want %q", ref.Message, want)
	}
	if !contains(want, FormatSnapshotID(newID)+" (window 100)") {
		t.Fatalf("phrase = %q", want)
	}
	// retired ids still attribute a stale token
	if !s.Retired(id) {
		t.Fatal("the replaced id is retired")
	}
	// happy path still resolves the current snapshot
	_, idx, el, ref := s.Resolve(7, TokenFor(newID, 1), 100)
	if ref != nil || idx != 1 || el == nil {
		t.Fatalf("resolve = %d %v %v", idx, el, ref)
	}
	// The replacing publish releases every element of the replaced snapshot
	// exactly once — counted on top of the caller's own two Release calls
	// (Release is the idempotent primitive the store relies on).
	el.Release()
	el.Release()
	if _, _, again, ref := s.Resolve(7, TokenFor(newID, 1), 100); ref != nil || again != el {
		t.Fatalf("after the caller's Release: resolve = %v %v", again, ref)
	}
	s.Publish(7, 100, fakeTree(1), 1.0, 0, 0, 0, 0)
	if got := el.(*fakeElem).released; got != 3 {
		t.Fatalf("released = %d, want 3 (two caller releases + the replacing publish)", got)
	}
}

// A full token names its snapshot by id: window_id may be omitted (the
// snapshot's own window is answered), while a window_id that disagrees with
// the snapshot's window is the conflicting_element_target refusal.
func TestStoreResolveTokenWithoutWindow(t *testing.T) {
	s := NewStore()
	id, _ := s.Publish(7, 100, fakeTree(2), 1.0, 0, 0, 0, 0)
	s.Publish(7, 101, fakeTree(1), 1.0, 0, 0, 0, 0)
	for _, windowID := range []uint64{0, 100} {
		snap, idx, el, ref := s.Resolve(7, TokenFor(id, 1), windowID)
		if ref != nil || idx != 1 || el == nil || snap.WindowID != 100 {
			t.Fatalf("Resolve(window %d) = %+v %d %v %v", windowID, snap, idx, el, ref)
		}
	}
	_, _, _, ref := s.Resolve(7, TokenFor(id, 0), 101)
	if ref == nil || ref.Code != "conflicting_element_target" || ref.Message != "element_token conflicts with window_id" {
		t.Fatalf("conflict refusal = %+v", ref)
	}
	// Another pid's snapshots never answer it, window named or not.
	_, _, _, ref = s.Resolve(8, TokenFor(id, 0), 0)
	if ref == nil || ref.Code != "stale_element_token" {
		t.Fatalf("other-pid refusal = %+v", ref)
	}
	// A snapshot that is no longer current is stale even when its id matches
	// a window the caller names.
	s.Publish(7, 100, fakeTree(1), 1.0, 0, 0, 0, 0)
	_, _, _, ref = s.Resolve(7, TokenFor(id, 0), 100)
	if ref == nil || ref.Code != "stale_element_token" {
		t.Fatalf("stale refusal = %+v", ref)
	}
}

// SnapshotFor hands out copies: a reader racing Publish (which nils the
// replaced snapshot's elements), RefreshScreenshot and SetZoom never observes
// those writes — on the store's live pointer the race detector fails this.
func TestStoreConcurrentReadersGetCopies(t *testing.T) {
	s := NewStore()
	_, _ = s.Publish(7, 100, fakeTree(2), 1.0, 10, 10, 20, 20)
	zoomID, _ := s.Publish(7, 102, fakeTree(1), 1.0, 10, 10, 20, 20)
	snap, ok := s.SnapshotFor(7, 100)
	if !ok || len(snap.Elements) != 2 {
		t.Fatalf("snapshot = %+v %v", snap, ok)
	}
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				switch w {
				case 0:
					s.Publish(7, 100, fakeTree(2), 1.0, 0, 0, 0, 0)
				case 1:
					s.RefreshScreenshot(7, 100, 0.5, 5, 5, 10, 10)
				case 2:
					if err := s.SetZoom(7, 102, zoomID, &ZoomContext{OriginX: float64(i), ScaleInv: 2}); err != nil {
						t.Errorf("SetZoom on the live snapshot %d: %v", zoomID, err)
					}
				default:
					got, ok := s.SnapshotFor(7, 100)
					if !ok {
						continue
					}
					if got.Frame != nil {
						_ = got.Frame.Scale
					}
					resolved, idx, el, ref := s.Resolve(7, TokenFor(got.ID, 0), 0)
					if ref == nil && (idx != 0 || el == nil || resolved.ID != got.ID) {
						t.Errorf("resolve = %+v %d %v for snapshot %d", resolved, idx, el, got.ID)
					}
				}
			}
		}(w)
	}
	wg.Wait()
	// The copy handed out before the writers ran is exactly what was read.
	if len(snap.Elements) != 2 || snap.Frame == nil || snap.Frame.Scale != 1.0 || snap.Frame.W != 10 {
		t.Fatalf("the copy handed out changed under the writers: %+v %+v", snap.Elements, snap.Frame)
	}
}

func TestCurrentSnapshotsPhrase(t *testing.T) {
	if got := CurrentSnapshotsPhrase(7, nil); got != "current snapshots for pid 7: none" {
		t.Fatalf("phrase = %q", got)
	}
	got := CurrentSnapshotsPhrase(7, []CurrentSnapshot{{"s0000002a", 100}, {"s0000002b", 101}})
	want := "current snapshots for pid 7: s0000002a (window 100), s0000002b (window 101)"
	if got != want {
		t.Fatalf("phrase = %q, want %q", got, want)
	}
}

func TestStoreScreenshotContext(t *testing.T) {
	s := NewStore()
	// window_never_read
	_, err := s.ScreenshotContext(7, 100)
	ref, ok := err.(*Refusal)
	if !ok || ref.Code != "screenshot_context_missing" || !contains(ref.Message, "has not been read yet") {
		t.Fatalf("window_never_read = %v", err)
	}
	// no_screenshot: a tree-only read has no frame
	_, _ = s.Publish(7, 100, fakeTree(1), 0, 0, 0, 0, 0)
	_, err = s.ScreenshotContext(7, 100)
	ref, ok = err.(*Refusal)
	if !ok || ref.Code != "screenshot_context_missing" || !contains(ref.Message, "No screenshot frame") {
		t.Fatalf("no_screenshot = %v", err)
	}
	// happy path
	_, _ = s.Publish(7, 100, fakeTree(1), 2.0, 100, 50, 200, 100)
	scale, err := s.ScreenshotContext(7, 100)
	if err != nil || scale != 2.0 {
		t.Fatalf("scale = %v %v", scale, err)
	}
}

func TestStoreScreenshotOnlyRefreshKeepsTokens(t *testing.T) {
	s := NewStore()
	id, _ := s.Publish(7, 100, fakeTree(2), 1.0, 100, 50, 100, 50)
	// A tree-only read keeps the replaced snapshot's frame.
	id2, _ := s.Publish(7, 100, fakeTree(2), 0, 0, 0, 0, 0)
	if id2 != id+1 {
		t.Fatalf("ids mint sequentially: %d then %d", id, id2)
	}
	if _, err := s.ScreenshotContext(7, 100); err != nil {
		t.Fatalf("tree-only read must keep the frame: %v", err)
	}
	// Screenshot-only refresh keeps the snapshot id.
	refreshed, ok := s.RefreshScreenshot(7, 100, 0.5, 50, 25, 100, 50)
	if !ok || refreshed != id2 {
		t.Fatalf("refresh = %d %v, want %d true", refreshed, ok, id2)
	}
	scale, err := s.ScreenshotContext(7, 100)
	if err != nil || scale != 0.5 {
		t.Fatalf("refreshed scale = %v %v", scale, err)
	}
	_, idx, el, ref := s.Resolve(7, TokenFor(id2, 1), 100)
	if ref != nil || idx != 1 || el == nil {
		t.Fatalf("tokens must stay valid: %d %v %v", idx, el, ref)
	}
}

func TestStoreZoomContext(t *testing.T) {
	s := NewStore()
	id, _ := s.Publish(7, 100, fakeTree(1), 1.0, 0, 0, 0, 0)
	// The zoom context rides the snapshot's frame: none before any zoom.
	snap, _ := s.SnapshotFor(7, 100)
	if snap.Frame == nil || snap.Frame.Zoom != nil {
		t.Fatalf("frame before zoom = %+v", snap.Frame)
	}
	if err := s.SetZoom(7, 100, id, &ZoomContext{OriginX: 10, OriginY: 20, ScaleInv: 2}); err != nil {
		t.Fatalf("set zoom: %v", err)
	}
	snap, _ = s.SnapshotFor(7, 100)
	if z := snap.Frame.Zoom; z == nil || z.OriginX != 10 || z.OriginY != 20 || z.ScaleInv != 2 {
		t.Fatalf("zoom = %+v", snap.Frame.Zoom)
	}
	// A new publish invalidates the zoom context.
	_, _ = s.Publish(7, 100, fakeTree(1), 1.0, 0, 0, 0, 0)
	snap, _ = s.SnapshotFor(7, 100)
	if snap.Frame == nil || snap.Frame.Zoom != nil {
		t.Fatalf("new publish must invalidate the zoom context: %+v", snap.Frame)
	}
	// SetZoom against a replaced snapshot refuses.
	if err := s.SetZoom(7, 100, id, &ZoomContext{}); err == nil {
		t.Fatal("stale snapshot set_zoom must refuse")
	}
}

func TestStoreRetiredMemoryCap(t *testing.T) {
	s := NewStore()
	for i := 0; i < RetiredMemory+40; i++ {
		s.Publish(7, 100, fakeTree(0), 0, 0, 0, 0, 0)
	}
	if s.RetiredCount() != RetiredMemory {
		t.Fatalf("retired memory = %d, want the cap %d", s.RetiredCount(), RetiredMemory)
	}
}

func TestStoreReadWhileMinimizedCopied(t *testing.T) {
	s := NewStore()
	_, _ = s.Publish(7, 100, &Tree{ReadWhileMinimized: true}, 1.0, 0, 0, 0, 0)
	snap, ok := s.SnapshotFor(7, 100)
	if !ok || !snap.ReadWhileMinimized {
		t.Fatalf("snapshot = %+v", snap)
	}
}

func TestBitmapToScreen(t *testing.T) {
	b := stubBackend{}
	// stub has no capture origin → (0,0) + pixel*scale
	x, y := BitmapToScreen(b, 5, 10, 20, 2.0)
	if x != 20 || y != 40 {
		t.Fatalf("bitmap_to_screen = %d %d, want 20 40", x, y)
	}
}

func TestMintSnapshotIDStartsAtOne(t *testing.T) {
	// The counter is process-wide; only the sequence is asserted.
	a := MintSnapshotID()
	b := MintSnapshotID()
	if b != a+1 {
		t.Fatalf("ids = %d then %d", a, b)
	}
}

func TestSessionIdleTimeout(t *testing.T) {
	if SessionIdleTimeout != 30*time.Minute {
		t.Fatalf("SessionIdleTimeout = %v", SessionIdleTimeout)
	}
}
