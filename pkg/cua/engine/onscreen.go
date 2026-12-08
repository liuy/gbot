package engine

import "fmt"

// ResolveOnscreenPointWithScroll ports tools/impl_.rs
// resolve_onscreen_point_with_scroll: resolve the screen point a
// coordinate action should actuate at, scrolling the target element into
// view first when its cached center lands off-screen. Pure over the Backend
// and Element seams, so the ladder is Linux-tested with a fake element.
//
// The element cache captures each element's center at walk time. On a short
// display a tall window reflows so some controls sit below the visible area;
// their cached center then falls outside the window rect and a raw tap would
// land on the taskbar / another window instead of the control. Before
// failing, the control is asked to scroll itself visible via UIA
// ScrollIntoView, then its *live* bounding-rect center is re-read.
//
// readWhileMinimized is the snapshot's Tree.ReadWhileMinimized flag: geometry
// read while minimized is stale even when it happens to land inside the
// restored window rect, so it never takes the cached fast path.
//
// actionVerb names the action in refusals ("clicking", "foreground typing").
func ResolveOnscreenPointWithScroll(b Backend, admitted Element, hwnd uint64, idx int, cx, cy int32, actionVerb string, readWhileMinimized bool) (int32, int32, error) {
	// Issue #2015: refuse the iconic sentinel BEFORE the containment check,
	// which structurally cannot catch it. A minimized window's GetWindowRect
	// is the off-screen iconic position (-32000, -32000)-(-31840, -31972), and
	// UIA mirrors that same sentinel into every element's BoundingRectangle —
	// a sentinel center tests as *inside* its sentinel window rect, the guard
	// passes, and the click is posted to coordinates no monitor covers.
	if refusal := MinimizedElementRefusal(b, hwnd, idx, cx, cy, actionVerb); refusal != nil {
		return 0, 0, refusal
	}
	cachedCenterInWindow := pointInWindowBounds(b, hwnd, cx, cy)
	if cachedCenterInWindow && !pointOnVirtualDesktop(b, cx, cy) {
		return 0, 0, &Refusal{Code: "element_not_visible", Message: fmt.Sprintf(
			"Element [%d] resolves to (%d,%d) inside window 0x%x, but that point is outside "+
				"the live Windows virtual desktop. The bounds may be a stale iconic position, so "+
				"%s was refused before input dispatch. Restore or move the window onto a display, "+
				"then re-snapshot with get_window_state before retrying.",
			idx, cx, cy, hwnd, actionVerb)}
	}
	trustCached := cachedCenterInWindow && !readWhileMinimized
	if admitted != nil {
		// UIA's IsOffscreen is authoritative for a center clipped by a
		// ScrollViewer or docked sibling while still inside the outer HWND
		// rectangle; a property that cannot be read fails open.
		off, err := admitted.IsOffscreen()
		if trustCached && (err != nil || !off) {
			return cx, cy, nil
		}
		if nx, ny, ok := admitted.ScrollIntoView(); ok {
			if pointInWindowBounds(b, hwnd, nx, ny) {
				return nx, ny, nil
			}
		}
	} else if trustCached {
		return cx, cy, nil
	}
	return 0, 0, &Refusal{Code: "element_not_visible", Message: fmt.Sprintf(
		"Element [%d] resolves to (%d,%d) but is not visibly actionable — tried UIA "+
			"ScrollIntoView but it is still off-screen, so %s would land on whatever covers "+
			"that point. Make the window taller or scroll the region into view, then retry.",
		idx, cx, cy, actionVerb)}
}

// MinimizedElementRefusal is the iconic-sentinel guard (impl_.rs
// minimized_element_refusal): nil when the window is not minimized.
func MinimizedElementRefusal(b Backend, hwnd uint64, idx int, cx, cy int32, actionVerb string) error {
	if b == nil || !b.IsIconic(hwnd) {
		return nil
	}
	message := fmt.Sprintf(
		"Element [%d] resolves to (%d,%d), which is the Win32 iconic sentinel rather than "+
			"a location on any display — window 0x%x is minimized, so %s would be posted "+
			"off-screen and silently do nothing. Call bring_to_front with this window_id to "+
			"restore it, then re-snapshot with get_window_state before retrying.",
		idx, cx, cy, hwnd, actionVerb)
	return &Refusal{Code: "window_minimized", Message: "refused (window_minimized): " + message}
}

// pointInWindowBounds ports input/inject.rs point_in_window_bounds over the
// seam: the point is inside the window's on-screen bounds.
func pointInWindowBounds(b Backend, hwnd uint64, x, y int32) bool {
	w, ok := b.WindowInfoByHandle(hwnd)
	if !ok {
		return false
	}
	return x >= w.X && x < w.X+w.W && y >= w.Y && y < w.Y+w.H
}

// pointOnVirtualDesktop ports input/inject.rs point_on_virtual_desktop.
func pointOnVirtualDesktop(b Backend, x, y int32) bool {
	m := b.Metrics()
	return x >= m.VirtX && x < m.VirtX+m.VirtW && y >= m.VirtY && y < m.VirtY+m.VirtH
}
