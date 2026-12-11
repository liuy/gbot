package engine

import (
	"strings"
	"testing"
)

// onscreen_mutants_test.go pins the on-screen resolver's pure geometry: the
// window/virtual-desktop point-in-rect tables at every edge, the iconic
// guard's nil-backend arm, the stale-geometry fast path's error direction,
// the refusal paths' zero coordinates, and the two refusal messages' split
// between the off-desktop and the not-actionable shapes.

// windowBoundsBackend serves one 800x600 window at (0,0) and a configurable
// virtual desktop.
type windowBoundsBackend struct {
	stubBackend
	metrics Metrics
}

func (b *windowBoundsBackend) WindowInfoByHandle(uint64) (Window, bool) {
	return Window{Hwnd: 9, PID: 1, X: 0, Y: 0, W: 800, H: 600, OnScreen: true}, true
}

func (b *windowBoundsBackend) Metrics() Metrics { return b.metrics }

func TestPointInWindowBounds_EdgeTable(t *testing.T) {
	b := &windowBoundsBackend{}
	rows := []struct {
		x, y int32
		want bool
	}{
		{0, 5, true},    // left edge is inside
		{5, 0, true},    // top edge is inside
		{800, 5, false}, // x == right is outside
		{5, 600, false}, // y == bottom is outside
		{-1, 5, false},  // left of the window
		{801, 5, false}, // right of the window
		{5, -1, false},  // above the window
		{5, 601, false}, // below the window
	}
	for _, r := range rows {
		if got := pointInWindowBounds(b, 9, r.x, r.y); got != r.want {
			t.Fatalf("pointInWindowBounds(%d,%d) = %v, want %v", r.x, r.y, got, r.want)
		}
	}
}

func TestPointOnVirtualDesktop_EdgeTable(t *testing.T) {
	b := &windowBoundsBackend{metrics: Metrics{VirtX: 0, VirtY: 0, VirtW: 1920, VirtH: 1080}}
	rows := []struct {
		x, y int32
		want bool
	}{
		{0, 0, true},
		{1919, 1079, true},
		{1920, 5, false}, // x == right edge is off the desktop
		{5, 1080, false}, // y == bottom edge is off the desktop
		{-1, 0, false},
		{0, -1, false},
	}
	for _, r := range rows {
		if got := pointOnVirtualDesktop(b, r.x, r.y); got != r.want {
			t.Fatalf("pointOnVirtualDesktop(%d,%d) = %v, want %v", r.x, r.y, got, r.want)
		}
	}
}

// A center that is neither in the window nor on the desktop must fall through
// to the not-actionable refusal, not the stale-bounds one.
func TestResolveOnscreen_OffWindowAndOffDesktopKeepsActionableWording(t *testing.T) {
	b := &windowBoundsBackend{metrics: Metrics{VirtX: 0, VirtY: 0, VirtW: 100, VirtH: 100}}
	x, y, err := ResolveOnscreenPointWithScroll(b, nil, 9, 0, 900, 900, "clicking", false)
	if x != 0 || y != 0 {
		t.Fatalf("resolve = %d %d, want the zero coordinates on a refusal", x, y)
	}
	ref, ok := err.(*Refusal)
	if !ok || ref.Code != "element_not_visible" {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(ref.Message, "not visibly actionable") {
		t.Fatalf("message = %q, want the not-actionable wording", ref.Message)
	}
	if strings.Contains(ref.Message, "outside the live Windows virtual desktop") {
		t.Fatalf("message = %q, the stale-bounds wording needs an in-window center", ref.Message)
	}
}

// An unreadable IsOffscreen must fail open even when the element reports
// itself offscreen — the error direction alone decides the fast path.
func TestResolveOnscreen_UnreadableOffscreenFailsOpen(t *testing.T) {
	b := onscreenBackend()
	el := &fakeElement{offscreen: true, offscreenErr: errProperty}
	x, y, err := ResolveOnscreenPointWithScroll(b, el, 9, 0, 100, 100, "clicking", false)
	if err != nil || x != 100 || y != 100 {
		t.Fatalf("resolve = %d %d %v, want the cached center", x, y, err)
	}
	if el.scrollInto != 0 {
		t.Fatal("ScrollIntoView must never run on the fail-open path")
	}
}

// The iconic guard's nil arm: no backend means no minimized window, without
// dereferencing the nil seam.
func TestMinimizedElementRefusal_NilBackendIsNil(t *testing.T) {
	if refusal := MinimizedElementRefusal(nil, 9, 0, 100, 100, "clicking"); refusal != nil {
		t.Fatalf("refusal = %v, want nil for a nil backend", refusal)
	}
}
