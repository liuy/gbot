package engine

import (
	"fmt"
	"strings"
	"testing"
)

// store_mutants_test.go pins the snapshot store behavior the package mutation
// run left standing: the copy-on-read contract, the three documented caps at
// their absolute values, the eviction release bookkeeping, and the refusal
// payloads word-for-word (the tooling keys off exact wording).

// SnapshotFor hands out copies: mutating the handed-out slice or frame must
// not leak into the store's snapshot. A shared backing array or frame pointer
// would carry the mutation into the next read.
func TestStoreSnapshotForHandsOutIndependentCopies(t *testing.T) {
	s := NewStore()
	_, _ = s.Publish(7, 100, fakeTree(2), 2.0, 100, 50, 200, 90)
	snap, ok := s.SnapshotFor(7, 100)
	if !ok {
		t.Fatal("no snapshot published for window 100")
	}
	snap.Elements[0] = nil
	snap.Frame.Scale = 9
	again, ok := s.SnapshotFor(7, 100)
	if !ok {
		t.Fatal("snapshot vanished after an independent-copy write")
	}
	if len(again.Elements) != 2 || again.Elements[0] == nil {
		t.Fatalf("elements = %d (first %v), want the store's own two live elements", len(again.Elements), again.Elements[0])
	}
	if again.Frame == nil || again.Frame.Scale != 2.0 || again.Frame.W != 100 || again.Frame.H != 50 || again.Frame.NativeW != 200 || again.Frame.NativeH != 90 {
		t.Fatalf("frame = %+v, want the published geometry at scale 2", again.Frame)
	}
}

// The per-pid LRU cap holds eight windows: no eviction through the eighth
// publish, the ninth evicts the first. The existing tests size their loops
// from the constant, so only a literal count here catches a ±1 cap.
func TestStoreLRUCapIsExactlyEight(t *testing.T) {
	s := NewStore()
	first, _ := s.Publish(7, 1, fakeTree(1), 1.0, 0, 0, 0, 0)
	for w := uint64(2); w <= 8; w++ {
		_, inv := s.Publish(7, w, fakeTree(1), 1.0, 0, 0, 0, 0)
		if len(inv) != 0 {
			t.Fatalf("window %d publish evicted %v: the cap must hold eight windows", w, inv)
		}
	}
	_, inv := s.Publish(7, 9, fakeTree(1), 1.0, 0, 0, 0, 0)
	if len(inv) != 1 || inv[0] != first {
		t.Fatalf("invalidated = %v, want the first window's snapshot %d", inv, first)
	}
	if _, ok := s.SnapshotFor(7, 1); ok {
		t.Fatal("window 1 must be evicted")
	}
	if _, ok := s.SnapshotFor(7, 8); !ok {
		t.Fatal("window 8 must stay")
	}
}

// The pid cap holds 64 lanes: no eviction through pid 64, and a 65th pid
// evicts exactly the oldest lane (pid 1's) in one publish.
func TestStorePIDCapIsExactlySixtyFour(t *testing.T) {
	s := NewStore()
	first, _ := s.Publish(1, 1, fakeTree(1), 1.0, 0, 0, 0, 0)
	for p := uint32(2); p <= 64; p++ {
		_, inv := s.Publish(p, 1, fakeTree(1), 1.0, 0, 0, 0, 0)
		if len(inv) != 0 {
			t.Fatalf("pid %d publish evicted %v: the cap must hold 64 pids", p, inv)
		}
	}
	_, inv := s.Publish(65, 1, fakeTree(1), 1.0, 0, 0, 0, 0)
	if len(inv) != 1 || inv[0] != first {
		t.Fatalf("invalidated = %v, want pid 1's snapshot %d", inv, first)
	}
	if _, ok := s.SnapshotFor(1, 1); ok {
		t.Fatal("pid 1's lane must be evicted")
	}
	if _, ok := s.SnapshotFor(2, 1); !ok {
		t.Fatal("other lanes must stay")
	}
}

// RetiredMemory remembers the last 256 retired ids exactly: after 301
// publishes the window holds the last 256 retired ids and forgets the first
// 44. The existing test reads the constant back, so only literals catch a
// ±1 cap.
func TestStoreRetiredMemoryIsExactlyTwoHundredFiftySix(t *testing.T) {
	s := NewStore()
	var retired []uint32
	for i := 0; i < 301; i++ {
		_, inv := s.Publish(7, 100, fakeTree(0), 0, 0, 0, 0, 0)
		retired = append(retired, inv...)
	}
	// The first publish retires nothing; the rest retire one id each.
	if len(retired) != 300 {
		t.Fatalf("retired ids = %d, want 300", len(retired))
	}
	if got := s.RetiredCount(); got != 256 {
		t.Fatalf("retired memory = %d, want 256", got)
	}
	if s.Retired(retired[42]) || s.Retired(retired[43]) {
		t.Fatal("ids beyond the memory window must be forgotten")
	}
	if !s.Retired(retired[44]) || !s.Retired(retired[298]) || !s.Retired(retired[299]) {
		t.Fatal("ids inside the memory window must be remembered")
	}
}

// The LRU eviction releases the victim's elements and retires its id, and
// must not touch the neighboring lane entry: a scan that reads kept[1]
// releases a still-live snapshot's elements.
func TestStoreLRUEvictionReleasesAndRetiresTheVictim(t *testing.T) {
	s := NewStore()
	e1 := &fakeElem{}
	first, _ := s.Publish(7, 1, &Tree{Nodes: []Node{{Index: 0, Element: e1}}}, 1.0, 0, 0, 0, 0)
	e2 := &fakeElem{}
	second, _ := s.Publish(7, 2, &Tree{Nodes: []Node{{Index: 0, Element: e2}}}, 1.0, 0, 0, 0, 0)
	for w := uint64(3); w <= 8; w++ {
		s.Publish(7, w, fakeTree(1), 1.0, 0, 0, 0, 0)
	}
	_, inv := s.Publish(7, 9, fakeTree(1), 1.0, 0, 0, 0, 0)
	if len(inv) != 1 || inv[0] != first {
		t.Fatalf("invalidated = %v, want [%d]", inv, first)
	}
	if e1.released != 1 {
		t.Fatalf("victim released %d times, want 1", e1.released)
	}
	if !s.Retired(first) {
		t.Fatal("victim id must be retired")
	}
	if e2.released != 0 {
		t.Fatalf("window 2's element released %d times, want 0", e2.released)
	}
	_, idx, el, ref := s.Resolve(7, TokenFor(second, 0), 2)
	if ref != nil || idx != 0 || el == nil {
		t.Fatalf("survivor resolve = %d %v %v", idx, el, ref)
	}
}

// The published frame carries all five capture numbers verbatim; a cleared
// field falls back to zero and silently breaks the pixel tools' mapping.
func TestStorePublishFrameFieldsExact(t *testing.T) {
	s := NewStore()
	_, _ = s.Publish(7, 100, fakeTree(1), 2.0, 100, 50, 200, 90)
	snap, ok := s.SnapshotFor(7, 100)
	if !ok || snap.Frame == nil {
		t.Fatalf("frame = %+v %v", snap.Frame, ok)
	}
	if snap.Frame.Scale != 2.0 || snap.Frame.W != 100 || snap.Frame.H != 50 || snap.Frame.NativeW != 200 || snap.Frame.NativeH != 90 {
		t.Fatalf("frame = %+v, want scale 2, 100x50 of 200x90", snap.Frame)
	}
}

// A tree-only read keeps the replaced snapshot's frame (same geometry) but
// invalidates its zoom context: a carried zoom would map new pixels through
// a stale crop origin.
func TestStoreTreeOnlyPublishKeepsFrameDropsZoom(t *testing.T) {
	s := NewStore()
	id, _ := s.Publish(7, 100, fakeTree(1), 2.0, 100, 50, 200, 90)
	if err := s.SetZoom(7, 100, id, &ZoomContext{OriginX: 3, OriginY: 4, ScaleInv: 2}); err != nil {
		t.Fatalf("set zoom: %v", err)
	}
	_, _ = s.Publish(7, 100, fakeTree(1), 0, 0, 0, 0, 0)
	snap, ok := s.SnapshotFor(7, 100)
	if !ok || snap.Frame == nil {
		t.Fatalf("tree-only read must keep the frame: %+v %v", snap.Frame, ok)
	}
	if snap.Frame.Zoom != nil {
		t.Fatalf("zoom context = %+v, want it invalidated", snap.Frame.Zoom)
	}
	if snap.Frame.Scale != 2.0 || snap.Frame.W != 100 || snap.Frame.H != 50 || snap.Frame.NativeW != 200 || snap.Frame.NativeH != 90 {
		t.Fatalf("kept frame = %+v, want the old geometry", snap.Frame)
	}
}

// RefreshScreenshot refuses every non-refreshable state with the zero id and
// false (never a minted id), scans past non-matching lane entries to the
// window it names, and swaps the frame in place with all five numbers exact.
func TestStoreRefreshScreenshotRefusalsAndFrame(t *testing.T) {
	s := NewStore()
	if id, ok := s.RefreshScreenshot(99, 1, 1, 1, 1, 1, 1); id != 0 || ok {
		t.Fatalf("unknown pid refresh = (%d, %v), want (0, false)", id, ok)
	}
	id100, _ := s.Publish(7, 100, fakeTree(2), 1.0, 0, 0, 0, 0)
	if id, ok := s.RefreshScreenshot(7, 555, 1, 1, 1, 1, 1); id != 0 || ok {
		t.Fatalf("unknown window refresh = (%d, %v), want (0, false)", id, ok)
	}
	_, _ = s.Publish(7, 102, fakeTree(0), 1.0, 0, 0, 0, 0)
	if id, ok := s.RefreshScreenshot(7, 102, 1, 1, 1, 1, 1); id != 0 || ok {
		t.Fatalf("element-less refresh = (%d, %v), want (0, false)", id, ok)
	}
	id101, _ := s.Publish(7, 101, fakeTree(1), 0, 0, 0, 0, 0)
	refreshed, ok := s.RefreshScreenshot(7, 101, 0.5, 50, 25, 100, 50)
	if !ok || refreshed != id101 {
		t.Fatalf("refresh = (%d, %v), want the kept snapshot id %d", refreshed, ok, id101)
	}
	snap, ok := s.SnapshotFor(7, 101)
	if !ok || snap.Frame == nil {
		t.Fatalf("refreshed frame = %+v %v", snap.Frame, ok)
	}
	if snap.Frame.Scale != 0.5 || snap.Frame.W != 50 || snap.Frame.H != 25 || snap.Frame.NativeW != 100 || snap.Frame.NativeH != 50 {
		t.Fatalf("refreshed frame = %+v, want scale 0.5, 50x25 of 100x50", snap.Frame)
	}
	// The sibling snapshot's id and tokens are untouched by the refresh.
	if _, _, _, ref := s.Resolve(7, TokenFor(id100, 1), 100); ref != nil {
		t.Fatalf("sibling snapshot resolve = %v", ref)
	}
}

// The pid-cap eviction releases and retires every snapshot of the evicted
// lane, in lane order, and drops the lane entirely.
func TestStorePidCapEvictionReleasesWholeLane(t *testing.T) {
	s := NewStore()
	e1 := &fakeElem{}
	idA, _ := s.Publish(1, 1, &Tree{Nodes: []Node{{Index: 0, Element: e1}}}, 1.0, 0, 0, 0, 0)
	e2 := &fakeElem{}
	idB, _ := s.Publish(1, 2, &Tree{Nodes: []Node{{Index: 0, Element: e2}}}, 1.0, 0, 0, 0, 0)
	for p := uint32(2); p <= 64; p++ {
		s.Publish(p, 1, fakeTree(0), 1.0, 0, 0, 0, 0)
	}
	_, inv := s.Publish(65, 1, fakeTree(0), 1.0, 0, 0, 0, 0)
	if len(inv) != 2 || inv[0] != idA || inv[1] != idB {
		t.Fatalf("invalidated = %v, want the evicted lane [%d %d]", inv, idA, idB)
	}
	if !s.Retired(idA) || !s.Retired(idB) {
		t.Fatal("both evicted ids must be retired")
	}
	if e1.released != 1 || e2.released != 1 {
		t.Fatalf("released = %d %d, want each evicted element released once", e1.released, e2.released)
	}
	if _, ok := s.SnapshotFor(1, 1); ok {
		t.Fatal("pid 1 window 1 must be gone")
	}
	if _, ok := s.SnapshotFor(1, 2); ok {
		t.Fatal("pid 1 window 2 must be gone")
	}
}

// ScreenshotContext answers 0 on both refusal shapes: the scale is only
// meaningful alongside a nil error.
func TestStoreScreenshotContextRefusalsKeepZeroScale(t *testing.T) {
	s := NewStore()
	scale, err := s.ScreenshotContext(7, 100)
	if err == nil || scale != 0 {
		t.Fatalf("unread window = (%v, %v), want (0, refusal)", scale, err)
	}
	if ref, ok := err.(*Refusal); !ok || ref.Code != "screenshot_context_missing" {
		t.Fatalf("unread window err = %v, want screenshot_context_missing", err)
	}
	s.Publish(7, 100, fakeTree(1), 0, 0, 0, 0, 0)
	scale, err = s.ScreenshotContext(7, 100)
	if err == nil || scale != 0 {
		t.Fatalf("frameless window = (%v, %v), want (0, refusal)", scale, err)
	}
}

// SetZoom refuses a wrong window, a stale snapshot and a frameless snapshot
// (a nil frame cannot carry a zoom context), and the refusal names its code
// and guidance verbatim.
func TestStoreSetZoomGuardsAndRefusalShape(t *testing.T) {
	s := NewStore()
	id, _ := s.Publish(7, 100, fakeTree(1), 1.0, 0, 0, 0, 0)
	if err := s.SetZoom(7, 555, id, &ZoomContext{OriginX: 1}); err == nil {
		t.Fatal("a zoom taken against another window must refuse")
	}
	frameless, _ := s.Publish(7, 101, fakeTree(1), 0, 0, 0, 0, 0)
	if err := s.SetZoom(7, 101, frameless, &ZoomContext{OriginX: 1}); err == nil {
		t.Fatal("a zoom on a frameless snapshot must refuse")
	}
	err := s.SetZoom(7, 555, id, &ZoomContext{})
	ref, ok := err.(*Refusal)
	if !ok || ref.Code != "zoom_context_missing" {
		t.Fatalf("err = %v, want zoom_context_missing", err)
	}
	if ref.Message != "The zoom coordinate context is missing or was replaced by a newer snapshot. Call get_window_state and zoom again on the same connection before using from_zoom coordinates." {
		t.Fatalf("message = %q", ref.Message)
	}
}

// Every Resolve refusal answers with the zero index, the nil element and its
// exact wording — including the bare-row example rendered from snapshot id 2,
// the digit-shape boundaries, and both out-of-range row wordings.
func TestStoreResolveRefusalPayloadsExact(t *testing.T) {
	s := NewStore()
	id, _ := s.Publish(7, 100, fakeTree(2), 1.0, 0, 0, 0, 0)

	for _, token := range []string{"3", "0", "9"} {
		_, idx, el, ref := s.Resolve(7, token, 100)
		if ref == nil || idx != 0 || el != nil {
			t.Fatalf("Resolve(%q) = idx %d el %v ref %v, want a refusal at idx 0", token, idx, el, ref)
		}
		want := fmt.Sprintf("element_token %q is a bare row number: pass the full token <snapshot_id>:<row>, e.g. s00000002:%s.", token, token)
		if ref.Message != want {
			t.Fatalf("bare-row message = %q, want %q", ref.Message, want)
		}
	}
	for _, token := range []string{"a3", "/3", ":3"} {
		_, idx, el, ref := s.Resolve(7, token, 100)
		if ref == nil || idx != 0 || el != nil {
			t.Fatalf("Resolve(%q) = idx %d el %v ref %v, want a refusal at idx 0", token, idx, el, ref)
		}
		want := fmt.Sprintf("element_token %q has invalid format: use <snapshot_id>:<row>.", token)
		if ref.Message != want {
			t.Fatalf("malformed message = %q, want %q", ref.Message, want)
		}
	}

	// Row 0 resolves: the range gate opens at zero.
	_, idx, el, ref := s.Resolve(7, TokenFor(id, 0), 100)
	if ref != nil || idx != 0 || el == nil {
		t.Fatalf("row-0 resolve = %d %v %v", idx, el, ref)
	}

	// Out-of-range wording counts the real row span, empty or not.
	one, _ := s.Publish(7, 101, fakeTree(1), 1.0, 0, 0, 0, 0)
	_, idx, el, ref = s.Resolve(7, TokenFor(one, 5), 101)
	if ref == nil || idx != 0 || el != nil {
		t.Fatalf("out-of-range resolve = %d %v %v", idx, el, ref)
	}
	want := fmt.Sprintf("element_token %s is out of range: snapshot %s has rows [0] to [0] only (1 element(s)).", TokenFor(one, 5), FormatSnapshotID(one))
	if ref.Message != want {
		t.Fatalf("one-row message = %q, want %q", ref.Message, want)
	}
	empty, _ := s.Publish(7, 102, fakeTree(0), 1.0, 0, 0, 0, 0)
	_, idx, el, ref = s.Resolve(7, TokenFor(empty, 0), 102)
	if ref == nil || idx != 0 || el != nil {
		t.Fatalf("empty-snapshot resolve = %d %v %v", idx, el, ref)
	}
	want = fmt.Sprintf("element_token %s is out of range: snapshot %s has no rows (0 element(s)).", TokenFor(empty, 0), FormatSnapshotID(empty))
	if ref.Message != want {
		t.Fatalf("no-rows message = %q, want %q", ref.Message, want)
	}

	// Stale and conflicting refusals keep the zero index too.
	_, _ = s.Publish(7, 100, fakeTree(1), 1.0, 0, 0, 0, 0)
	_, idx, el, ref = s.Resolve(7, TokenFor(id, 0), 100)
	if ref == nil || ref.Code != "stale_element_token" || idx != 0 || el != nil {
		t.Fatalf("stale resolve = %d %v %v", idx, el, ref)
	}
	current, _ := s.Publish(7, 103, fakeTree(1), 1.0, 0, 0, 0, 0)
	_, idx, el, ref = s.Resolve(7, TokenFor(current, 0), 999)
	if ref == nil || ref.Code != "conflicting_element_target" || idx != 0 || el != nil {
		t.Fatalf("conflicting resolve = %d %v %v", idx, el, ref)
	}
}

// Token parsing is exact at every shape boundary: a leading colon is a
// handle-less token, the row span opens at 18 digits and closes at 19, and
// each hex digit class contributes its own nibble at its own edges.
func TestParseTokenAndHandleBoundaries(t *testing.T) {
	for _, c := range []struct {
		token string
		id    uint32
		index int
		ok    bool
	}{
		{"s00000001:0", 1, 0, true},
		{"s00000001:9", 1, 9, true},
		{"s00000001:123", 1, 123, true},
		{"s0000000c:42", 12, 42, true},
		{"s00000001:" + strings.Repeat("0", 18), 1, 0, true},
		{"s00000001:" + strings.Repeat("0", 19), 0, 0, false},
		{"s00000001:/", 0, 0, false},
		{"s00000001::", 0, 0, false},
		{"s00000001:abc", 0, 0, false},
		{"s000012345:42", 0, 0, false},
		{"s0000123:42", 0, 0, false},
		{"x00001234:42", 0, 0, false},
		{"garbage", 0, 0, false},
		{"", 0, 0, false},
		{":42", 0, 0, false},
		{":s12345678:9", 0, 0, false},
	} {
		id, index, ok := ParseToken(c.token)
		if id != c.id || index != c.index || ok != c.ok {
			t.Fatalf("ParseToken(%q) = (%d, %d, %v), want (%d, %d, %v)", c.token, id, index, ok, c.id, c.index, c.ok)
		}
	}
	for _, c := range []struct {
		handle string
		id     uint32
		ok     bool
	}{
		{"s10000001", 0x10000001, true},
		{"s00000005", 5, true},
		{"s0000000a", 10, true},
		{"s0000000f", 15, true},
		{"s0000000A", 10, true},
		{"s0000000F", 15, true},
		{"s0000000z", 0, false},
		{"s0000000g", 0, false},
		// A non-hex char below 'A' (here '/') fails the `c >= 'A'` arm's false
		// side and must fall to the default: an `&&`-to-`||` flip on that arm
		// routes it into the digit math and answers a huge id with true.
		{"s/0000012", 0, false},
		{"s0000123", 0, false},
		{"s", 0, false},
		{"", 0, false},
	} {
		id, ok := ParseSnapshotHandle(c.handle)
		if id != c.id || ok != c.ok {
			t.Fatalf("ParseSnapshotHandle(%q) = (%d, %v), want (%d, %v)", c.handle, id, ok, c.id, c.ok)
		}
	}
}
