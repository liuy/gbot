//go:build windows

package uia

import (
	"time"

	"github.com/liuy/gbot/pkg/cua/engine"
)

// scroll.go ports uia/scroll.rs: background-safe "scroll an off-screen
// element into view" over the retained element, plus the ScrollPattern
// drive the scroll tool uses. Both are delivered
// over the accessibility channel, wrapped in the UWP foreground-steal
// bypass; neither raises nor activates the window.

// ElementIsOffscreen returns UIA's live IsOffscreen for a retained element.
// ok=false means the property could not be read: callers fail open so a
// transient UIA query never blocks an otherwise valid coordinate action.
func ElementIsOffscreen(e engine.Element) (offscreen bool, ok bool) {
	re, okEl := e.(*RetainedElement)
	if !okEl || re.live() == nil {
		return false, false
	}
	off, err := re.IsOffscreen()
	if err != nil {
		return false, false
	}
	return off, true
}

// newAutomation is the IUIAutomation factory scrollAncestorsIntoView runs
// on its (Do-locked) thread; a var so the vtable tests can hand it a fake.
var newAutomation = newUIAOnThisThread

// scrollAncestorBudget caps one scrollAncestorsIntoView drive phase's wall
// clock: a container that never reveals the target would otherwise burn the
// full 16-ancestor × 60-step × 15ms ladder (~14.4s of sleeps) before the
// strategy gives up. A var so tests shrink it.
var scrollAncestorBudget = 2 * time.Second

// ScrollIntoViewAndRecenter asks the element behind the retained element to
// scroll itself into view, then returns its fresh on-screen center (from the
// element's *live* bounding rect, since the cached center is stale once the
// control has moved). ok=false when neither strategy lands the element
// inside its host window.
//
// Two strategies, tried in order (upstream scroll.rs): ScrollItemPattern's
// ScrollIntoView first — only items inside an items-control implement it —
// then the nearest vertically-scrollable ancestors via ScrollPattern, 16
// ancestors / 60 steps / 15ms as upstream.
func ScrollIntoViewAndRecenter(hostHwnd uint64, e engine.Element, inWindowBounds func(x, y int32) bool) (int32, int32, bool) {
	re, okEl := e.(*RetainedElement)
	if !okEl || re.live() == nil {
		return 0, 0, false
	}
	var cx, cy int32
	found := false
	err := re.withElement(func(el *element) error {
		// A recentred point only counts if it actually lands inside the host
		// window — otherwise the coordinate tap would still miss. This mirrors
		// the caller's own bounds check so an ineffective scroll falls through
		// to the next strategy instead of returning a bogus center.
		actionable := func(x, y int32) bool {
			visible, ok := el.currentIsOffscreen()
			if ok && visible {
				return false
			}
			return inWindowBounds(x, y)
		}
		if x, y, ok := scrollItemIntoView(hostHwnd, el); ok && actionable(x, y) {
			cx, cy, found = x, y, true
			return nil
		}
		if x, y, ok := scrollAncestorsIntoView(hostHwnd, el, actionable); ok {
			cx, cy, found = x, y, true
		}
		return nil
	})
	if err != nil {
		return 0, 0, false
	}
	return cx, cy, found
}

// scrollItemIntoView is strategy 1: ScrollItemPattern.ScrollIntoView on the
// element itself, under the UWP foreground-steal bypass (no-op for non-XAML
// hosts) so a XAML host can't self-raise on the layout change. ok=false when
// the element carries no ScrollItemPattern or the call failed; the center is
// the element's live rect center once the call landed.
func scrollItemIntoView(hostHwnd uint64, el *element) (int32, int32, bool) {
	item, ok := el.getCurrentPattern(patternScrollItem)
	if !ok {
		return 0, 0, false
	}
	defer releaseCOM(item)
	scrolled := RunWithUWPBypass(hostHwnd, (&scrollItemPattern{ptr: item}).scrollIntoView)
	if !scrolled {
		return 0, 0, false
	}
	return liveCenter(el)
}

// liveCenter is the element's live bounding-rect center; ok=false when the
// rect cannot be read.
func liveCenter(el *element) (int32, int32, bool) {
	rect, ok := el.currentBoundingRectangle()
	if !ok {
		return 0, 0, false
	}
	return (rect.Left + rect.Right) / 2, (rect.Top + rect.Bottom) / 2, true
}

// scrollAncestorsIntoView is strategy 2: walk every vertically-scrollable
// ancestor and ScrollPattern.Scroll it until the target's live rect re-enters
// a visible viewport. actionable is the caller's in-window test; the final
// live center is handed back only when it passes (upstream's and_then).
func scrollAncestorsIntoView(hostHwnd uint64, el *element, actionable func(x, y int32) bool) (int32, int32, bool) {
	automation := newAutomation()
	if automation == nil {
		return 0, 0, false
	}
	defer releaseCOM(automation.ptr)
	walkerPtr, hasWalker := automation.getControlViewWalker()
	if !hasWalker {
		return 0, 0, false
	}
	defer releaseCOM(walkerPtr)
	walker := &treeWalker{ptr: walkerPtr}

	// Collect every vertically-scrollable ancestor. Nested controls are
	// common — a ListItem may already be visible inside its ListBox while
	// that entire ListBox is clipped by an outer page ScrollViewer. Each
	// stored pair holds its own element reference (upstream's
	// cur.clone()): cur itself is released as the walk moves up, so a
	// stored pointer must not ride on cur's reference.
	type container struct {
		el *element
		sp *scrollPattern
	}
	var containers []container
	defer func() {
		for _, c := range containers {
			releaseCOM(c.sp.ptr)
			c.el.release()
		}
	}()
	curRaw, okCur := walker.getParentElement(el.ptr)
	if !okCur {
		return 0, 0, false
	}
	cur := &element{ptr: curRaw}
	defer cur.release()
	for i := 0; i < 16; i++ {
		if raw, ok := cur.getCurrentPattern(patternScroll); ok {
			sp := &scrollPattern{ptr: raw}
			scrollable, okS := sp.currentVerticallyScrollable()
			if okS && scrollable {
				addRef(cur.ptr)
				containers = append(containers, container{el: &element{ptr: cur.ptr}, sp: sp})
			} else {
				releaseCOM(raw)
			}
		}
		parentRaw, okParent := walker.getParentElement(cur.ptr)
		if !okParent {
			break
		}
		next := &element{ptr: parentRaw}
		cur.release()
		cur = next
	}
	// The drive phase starts here: the wall-clock budget below caps the whole
	// ladder, not each container, so a never-visible chain of ancestors
	// cannot accumulate 16 × 60 steps of pacing sleeps.
	started := time.Now()
	for _, c := range containers {
		crect, okRect := c.el.currentBoundingRectangle()
		if !okRect {
			// Upstream's `?`: a container whose rect cannot be read ends the
			// strategy rather than skipping to the next ancestor.
			return 0, 0, false
		}
		// Iteratively scroll this container until the target's center sits
		// inside its viewport; overshooting switches to small steps.
		lastDir := int32(0)
		for step := 0; step < 60; step++ {
			// The budget exit is the exhausted-steps path: the per-container
			// postlude (and the callers') visibility judgment runs unchanged.
			if time.Since(started) >= scrollAncestorBudget {
				break
			}
			tr, okTR := el.currentBoundingRectangle()
			if !okTR {
				return 0, 0, false
			}
			tcy := (tr.Top + tr.Bottom) / 2
			if tcy >= crect.Top && tcy <= crect.Bottom {
				break
			}
			dir := int32(1)
			if tcy < crect.Top {
				dir = -1
			}
			overshot := lastDir != 0 && dir != lastDir
			amount := int32(scrollAmountLargeIncrement)
			if dir < 0 {
				amount = int32(scrollAmountLargeDecrement)
			}
			if overshot {
				if dir < 0 {
					amount = int32(scrollAmountSmallDecrement)
				} else {
					amount = int32(scrollAmountSmallIncrement)
				}
			}
			scrolled := RunWithUWPBypass(hostHwnd, func() bool {
				return c.sp.scroll(scrollAmountNoAmount, amount)
			})
			if !scrolled {
				break
			}
			lastDir = dir
			scrollSleep()
		}
		if x, y, ok := liveCenter(el); ok && actionable(x, y) {
			return x, y, true
		}
	}
	// Neither ancestor proved the element visible; the final live center is
	// handed back only if it is actionable (upstream's and_then).
	x, y, ok := liveCenter(el)
	if !ok || !actionable(x, y) {
		return 0, 0, false
	}
	return x, y, true
}

// ScrollElement drives an element's ScrollPattern (the scroll tool's
// element rung): direction× amount LargeIncrements on the axis.
func ScrollElement(e engine.Element, direction string, amount int) error {
	re, okEl := e.(*RetainedElement)
	if !okEl || re.live() == nil {
		return &uiaError{"cached UIA scroll element is null"}
	}
	return re.withElement(func(el *element) error {
		raw, ok := el.getCurrentPattern(patternScroll)
		if !ok {
			return &uiaError{"UIA ScrollPattern unavailable"}
		}
		defer releaseCOM(raw)
		sp := &scrollPattern{ptr: raw}
		vertical := int32(scrollAmountLargeIncrement)
		if direction == "up" || direction == "left" {
			vertical = int32(scrollAmountLargeDecrement)
		}
		horizontal := direction == "left" || direction == "right"
		n := amount
		if n < 1 {
			n = 1
		}
		for i := 0; i < n; i++ {
			var okScroll bool
			if horizontal {
				okScroll = sp.scroll(vertical, scrollAmountNoAmount)
			} else {
				okScroll = sp.scroll(scrollAmountNoAmount, vertical)
			}
			if !okScroll {
				return &uiaError{"UIA scroll failed"}
			}
		}
		return nil
	})
}
