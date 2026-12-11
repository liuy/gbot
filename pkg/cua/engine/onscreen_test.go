package engine

import (
	"strings"
	"testing"
)

// TestResolveOnscreen ports impl_.rs resolve_onscreen_point_with_scroll's
// table plus zoom.rs:211 resolver_refuses_cached_center_read_while_minimized,
// over a fake backend and a fake element.

type fakeBackend struct {
	stubBackend
	window    Window
	hasWindow bool
	iconic    bool
	metrics   Metrics
}

func (f *fakeBackend) WindowInfoByHandle(hwnd uint64) (Window, bool) {
	if f.hasWindow && f.window.Hwnd == hwnd {
		return f.window, true
	}
	return Window{}, false
}

func (f *fakeBackend) IsIconic(uint64) bool { return f.iconic }

func (f *fakeBackend) Metrics() Metrics { return f.metrics }

type fakeElement struct {
	offscreen    bool
	offscreenErr error
	scrollInto   int
	scrollCenter [2]int32
	scrollOK     bool
}

func (e *fakeElement) Center() (int32, int32)                   { return 0, 0 }
func (e *fakeElement) Rect() (int32, int32, int32, int32, bool) { return 0, 0, 0, 0, false }
func (e *fakeElement) IsEnabled() (bool, error)                 { return true, nil }
func (e *fakeElement) HasKeyboardFocus() (bool, error)          { return false, nil }
func (e *fakeElement) IsOffscreen() (bool, error)               { return e.offscreen, e.offscreenErr }
func (e *fakeElement) SetFocus() error                          { return nil }
func (e *fakeElement) Invoke() error                            { return nil }
func (e *fakeElement) Toggle() error                            { return nil }
func (e *fakeElement) Select() error                            { return nil }
func (e *fakeElement) Expand() error                            { return nil }
func (e *fakeElement) SetValueRoute(string) (string, error)     { return "ValuePattern", nil }
func (e *fakeElement) IsComboBox() bool                         { return false }
func (e *fakeElement) ScrollIntoView() (int32, int32, bool) {
	e.scrollInto++
	if e.scrollOK {
		return e.scrollCenter[0], e.scrollCenter[1], true
	}
	return 0, 0, false
}
func (e *fakeElement) Scroll(string, int) error { return nil }
func (e *fakeElement) HasPattern(Pattern) bool  { return false }
func (e *fakeElement) Release()                 {}

func onscreenBackend() *fakeBackend {
	return &fakeBackend{
		window:    Window{Hwnd: 9, PID: 1, X: 0, Y: 0, W: 800, H: 600, OnScreen: true},
		hasWindow: true,
		metrics:   Metrics{ScreenW: 1920, ScreenH: 1080, VirtX: 0, VirtY: 0, VirtW: 1920, VirtH: 1080},
	}
}

func TestResolveOnscreen_CachedCenterInsideAndVisibleReturnsUnchanged(t *testing.T) {
	b := onscreenBackend()
	el := &fakeElement{offscreen: false}
	x, y, err := ResolveOnscreenPointWithScroll(b, el, 9, 0, 100, 100, "clicking", false)
	if err != nil || x != 100 || y != 100 {
		t.Fatalf("resolve = %d %d %v", x, y, err)
	}
	if el.scrollInto != 0 {
		t.Fatal("ScrollIntoView must never be called on the fast path")
	}
	// An unreadable IsOffscreen also fails open on the fast path.
	el2 := &fakeElement{offscreenErr: errProperty}
	if _, _, err := ResolveOnscreenPointWithScroll(b, el2, 9, 0, 100, 100, "clicking", false); err != nil {
		t.Fatalf("unreadable property must fail open: %v", err)
	}
	if el2.scrollInto != 0 {
		t.Fatal("ScrollIntoView must never be called when the read fails open")
	}
}

func TestResolveOnscreen_ReadWhileMinimizedScrollsThenReturns(t *testing.T) {
	b := onscreenBackend()
	el := &fakeElement{offscreen: true, scrollOK: true, scrollCenter: [2]int32{150, 160}}
	x, y, err := ResolveOnscreenPointWithScroll(b, el, 9, 0, 100, 100, "clicking", true)
	if err != nil || x != 150 || y != 160 {
		t.Fatalf("resolve = %d %d %v", x, y, err)
	}
	if el.scrollInto != 1 {
		t.Fatalf("scrollInto = %d, want 1", el.scrollInto)
	}
}

func TestResolveOnscreen_StillOffScreenAfterScrollRefused(t *testing.T) {
	b := onscreenBackend()
	// ScrollIntoView returns a point outside the window rect.
	el := &fakeElement{offscreen: true, scrollOK: true, scrollCenter: [2]int32{5000, 5000}}
	x, y, err := ResolveOnscreenPointWithScroll(b, el, 9, 0, 900, 900, "clicking", false)
	if x != 0 || y != 0 {
		t.Fatalf("resolve = %d %d, want the zero coordinates on a refusal", x, y)
	}
	ref, ok := err.(*Refusal)
	if !ok || ref.Code != "element_not_visible" {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(ref.Message, "tried UIA ScrollIntoView but it is still off-screen") {
		t.Fatalf("message = %q", ref.Message)
	}
	// ScrollIntoView unavailable too.
	el2 := &fakeElement{offscreen: true, scrollOK: false}
	x2, y2, err := ResolveOnscreenPointWithScroll(b, el2, 9, 0, 900, 900, "clicking", false)
	if err == nil {
		t.Fatal("scroll-less element must refuse")
	}
	if x2 != 0 || y2 != 0 {
		t.Fatalf("resolve = %d %d, want the zero coordinates on a refusal", x2, y2)
	}
}

func TestResolveOnscreen_TrustRestoredByLiveRead(t *testing.T) {
	// read-while-minimized + IsOffscreen false + center inside: the cached
	// fast path is skipped, the element re-reveals itself, and the re-read
	// center (inside the window) comes back.
	b := onscreenBackend()
	el := &fakeElement{offscreen: false, scrollOK: true, scrollCenter: [2]int32{100, 100}}
	x, y, err := ResolveOnscreenPointWithScroll(b, el, 9, 0, 100, 100, "clicking", true)
	if err != nil || x != 100 || y != 100 {
		t.Fatalf("resolve = %d %d %v", x, y, err)
	}
	if el.scrollInto != 1 {
		t.Fatalf("scrollInto = %d, want 1", el.scrollInto)
	}
}

func TestResolveOnscreen_IconicWindowRefusedBeforeAnyCOMCall(t *testing.T) {
	b := onscreenBackend()
	b.iconic = true
	el := &fakeElement{}
	x, y, err := ResolveOnscreenPointWithScroll(b, el, 9, 0, 100, 100, "clicking", false)
	if x != 0 || y != 0 {
		t.Fatalf("resolve = %d %d, want the zero coordinates on a refusal", x, y)
	}
	ref, ok := err.(*Refusal)
	if !ok || ref.Code != "window_minimized" {
		t.Fatalf("err = %v", err)
	}
	if !strings.HasPrefix(ref.Message, "refused (window_minimized): ") {
		t.Fatalf("message = %q", ref.Message)
	}
	if !strings.Contains(ref.Message, "Call bring_to_front") {
		t.Fatalf("message = %q", ref.Message)
	}
	if el.scrollInto != 0 {
		t.Fatal("the guard must run before any COM call")
	}
}

func TestResolveOnscreen_OutsideVirtualDesktopRefused(t *testing.T) {
	b := onscreenBackend()
	// Window spans (0,0)-(800,600); the virtual desktop is only (0,0)-(100,100).
	// (200,50) is inside the window but off the virtual desktop.
	b.metrics = Metrics{VirtX: 0, VirtY: 0, VirtW: 100, VirtH: 100}
	el := &fakeElement{}
	x, y, err := ResolveOnscreenPointWithScroll(b, el, 9, 0, 200, 50, "clicking", false)
	if x != 0 || y != 0 {
		t.Fatalf("resolve = %d %d, want the zero coordinates on a refusal", x, y)
	}
	ref, ok := err.(*Refusal)
	if !ok || ref.Code != "element_not_visible" {
		t.Fatalf("err = %v", err)
	}
	if !contains(ref.Message, "outside the live Windows virtual desktop") {
		t.Fatalf("message = %q", ref.Message)
	}
}

func TestResolveOnscreen_NoElement(t *testing.T) {
	b := onscreenBackend()
	// (g) no element + center inside → returned
	x, y, err := ResolveOnscreenPointWithScroll(b, nil, 9, 0, 100, 100, "clicking", false)
	if err != nil || x != 100 || y != 100 {
		t.Fatalf("resolve = %d %d %v", x, y, err)
	}
	// (h) no element + center outside → refusal
	x, y, err = ResolveOnscreenPointWithScroll(b, nil, 9, 0, 900, 900, "clicking", false)
	if x != 0 || y != 0 {
		t.Fatalf("resolve = %d %d, want the zero coordinates on a refusal", x, y)
	}
	if ref, ok := err.(*Refusal); !ok || ref.Code != "element_not_visible" {
		t.Fatalf("err = %v", err)
	}
}

// zoom.rs:211 resolver_refuses_cached_center_read_while_minimized, on the
// seam: a flagged (read-while-minimized) element whose stale center sits
// inside the window bounds and cannot be re-revealed is refused, while a
// fresh one passes.
func TestResolveOnscreen_ResolverRefusesCachedCenterReadWhileMinimized(t *testing.T) {
	b := onscreenBackend()
	b.metrics = Metrics{VirtX: 0, VirtY: 0, VirtW: 1920, VirtH: 1080}
	stale := &fakeElement{offscreen: true, scrollOK: false}
	x, y, err := ResolveOnscreenPointWithScroll(b, stale, 9, 0, 500, 300, "clicking", true)
	if err == nil {
		t.Fatal("flagged element must be refused")
	}
	if x != 0 || y != 0 {
		t.Fatalf("resolve = %d %d, want the zero coordinates on a refusal", x, y)
	}
	ref := err.(*Refusal)
	if ref.Code != "element_not_visible" {
		t.Fatalf("code = %q", ref.Code)
	}
	fresh := &fakeElement{offscreen: false}
	if _, _, err := ResolveOnscreenPointWithScroll(b, fresh, 9, 0, 500, 300, "clicking", false); err != nil {
		t.Fatalf("fresh element must pass: %v", err)
	}
}

var errProperty = &Refusal{Code: "property", Message: "unreadable"}

func contains(s, sub string) bool {
	return strings.Contains(s, sub)
}
