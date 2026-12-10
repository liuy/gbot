//go:build windows

package uia

import (
	"sync"
	"unsafe"

	"github.com/liuy/gbot/pkg/cua/engine"
	"github.com/liuy/gbot/pkg/cua/engine/win32"
)

// node.go ports uia/snapshot.rs's RetainedElement: a COM reference held from
// the walk until Release. Center/Rect/HasPattern read walk-time values and
// never enter a thread hop; every COM-touching method is one Do.

// Scroll drives the element's ScrollPattern (delegates to scroll.go).
func (e *RetainedElement) Scroll(direction string, amount int) error {
	return ScrollElement(e, direction, amount)
}

// ScrollIntoView asks the element to reveal itself and returns its fresh
// center (the scroll.rs ladder); ok=false when neither strategy lands it.
// The walked window is the host: the UWP bypass is keyed by it and a
// recentred point must land inside its bounds (upstream
// scroll_into_view_and_recenter(hwnd, ..) over point_in_window_bounds).
func (e *RetainedElement) ScrollIntoView() (int32, int32, bool) {
	return ScrollIntoViewAndRecenter(e.hostHwnd, e, func(x, y int32) bool {
		return win32.PointInWindowBounds(e.hostHwnd, x, y)
	})
}

// RetainedElement implements engine.Element over a live
// IUIAutomationElement pointer.
type RetainedElement struct {
	mu  sync.Mutex
	ptr unsafe.Pointer

	centerX, centerY int32
	rect             [4]int32
	hasRect          bool

	patterns map[int32]bool

	// hostHwnd / index are the walk context: SetValueRoute's UWP bypass is
	// keyed by the walked window and the neither-pattern refusal names the
	// row index. role / name are the walk-time row identity: the refusals
	// name what the index actually resolved to, so a mis-targeted action is
	// diagnosable from the error alone.
	hostHwnd uint64
	index    int
	role     string
	name     string
}

// NewRetainedElement takes its own reference to the raw
// IUIAutomationElement pointer (IUnknown::AddRef, slot 1) and records the
// values cached at walk time. The caller keeps its reference — the walker
// releases the raw pointer itself after the subtree walk — so without the
// AddRef both owners would drop the same reference and the store's later
// Release would fault on freed memory. patterns maps the pattern ids
// GetCachedPattern reported at walk time.
func NewRetainedElement(ptr unsafe.Pointer, centerX, centerY int32, rect [4]int32, hasRect bool, patterns map[int32]bool, hostHwnd uint64, index int, role, name string) *RetainedElement {
	if patterns == nil {
		patterns = map[int32]bool{}
	}
	if ptr != nil {
		vtCall(vtblOf(ptr)[1], uintptr(ptr))
	}
	return &RetainedElement{
		ptr:      ptr,
		centerX:  centerX,
		centerY:  centerY,
		rect:     rect,
		hasRect:  hasRect,
		patterns: patterns,
		hostHwnd: hostHwnd,
		index:    index,
		role:     role,
		name:     name,
	}
}

// Descriptor returns the walk-time row identity for error messages: the
// control-type name and the (possibly empty) name.
func (e *RetainedElement) Descriptor() (string, string) {
	return e.role, e.name
}

// compile-time check: RetainedElement implements engine.Element.
var _ engine.Element = (*RetainedElement)(nil)

func (e *RetainedElement) Center() (int32, int32) { return e.centerX, e.centerY }

func (e *RetainedElement) Rect() (int32, int32, int32, int32, bool) {
	return e.rect[0], e.rect[1], e.rect[2], e.rect[3], e.hasRect
}

func (e *RetainedElement) HasPattern(p engine.Pattern) bool {
	id, ok := enginePatternID(p)
	if !ok {
		return false
	}
	return e.patterns[id]
}

func enginePatternID(p engine.Pattern) (int32, bool) {
	switch p {
	case engine.PatternInvoke:
		return patternInvoke, true
	case engine.PatternToggle:
		return patternToggle, true
	case engine.PatternSelectionItem:
		return patternSelectionItem, true
	case engine.PatternExpandCollapse:
		return patternExpandCollapse, true
	case engine.PatternValue:
		return patternValue, true
	case engine.PatternRangeValue:
		return patternRangeValue, true
	case engine.PatternText:
		return patternText, true
	case engine.PatternScroll:
		return patternScroll, true
	}
	return 0, false
}

// Release drops the retained reference; idempotent.
func (e *RetainedElement) Release() {
	e.mu.Lock()
	ptr := e.ptr
	e.ptr = nil
	e.mu.Unlock()
	if ptr != nil {
		releaseCOM(ptr)
	}
}

func (e *RetainedElement) live() unsafe.Pointer {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ptr
}

// withElement runs fn against the live element inside one Do (one OS
// thread + one COM init per method call).
func (e *RetainedElement) withElement(fn func(*element) error) error {
	return Do(func() error {
		ptr := e.live()
		if ptr == nil {
			return errReleased
		}
		return fn(&element{ptr: ptr})
	})
}

var errReleased = &uiaError{"element released"}

type uiaError struct{ msg string }

func (e *uiaError) Error() string { return e.msg }

func (e *RetainedElement) IsEnabled() (bool, error) {
	var v bool
	err := e.withElement(func(el *element) error {
		enabled, ok := el.currentIsEnabled()
		if !ok {
			return &uiaError{"IsEnabled unreadable"}
		}
		v = enabled
		return nil
	})
	return v, err
}

func (e *RetainedElement) HasKeyboardFocus() (bool, error) {
	var v bool
	err := e.withElement(func(el *element) error {
		focus, ok := el.currentHasKeyboardFocus()
		if !ok {
			return &uiaError{"HasKeyboardFocus unreadable"}
		}
		v = focus
		return nil
	})
	return v, err
}

// IsOffscreen: err = property unreadable (upstream Option::None → callers
// fail open).
func (e *RetainedElement) IsOffscreen() (bool, error) {
	var v bool
	err := e.withElement(func(el *element) error {
		off, ok := el.currentIsOffscreen()
		if !ok {
			return &uiaError{"IsOffscreen unreadable"}
		}
		v = off
		return nil
	})
	return v, err
}

func (e *RetainedElement) SetFocus() error {
	return e.withElement(func(el *element) error {
		if !el.setFocus() {
			return &uiaError{"SetFocus failed"}
		}
		return nil
	})
}

func (e *RetainedElement) Invoke() error {
	return e.withElement(func(el *element) error {
		raw, ok := el.getCurrentPattern(patternInvoke)
		if !ok {
			return &uiaError{"InvokePattern unavailable"}
		}
		defer releaseCOM(raw)
		p := &invokePattern{ptr: raw}
		if !p.invoke() {
			return &uiaError{"InvokePattern.Invoke failed"}
		}
		return nil
	})
}

func (e *RetainedElement) Toggle() error {
	return e.withElement(func(el *element) error {
		raw, ok := el.getCurrentPattern(patternToggle)
		if !ok {
			return &uiaError{"TogglePattern unavailable"}
		}
		defer releaseCOM(raw)
		p := &togglePattern{ptr: raw}
		if !p.toggle() {
			return &uiaError{"TogglePattern.Toggle failed"}
		}
		return nil
	})
}

func (e *RetainedElement) Select() error {
	return e.withElement(func(el *element) error {
		raw, ok := el.getCurrentPattern(patternSelectionItem)
		if !ok {
			return &uiaError{"SelectionItemPattern unavailable"}
		}
		defer releaseCOM(raw)
		p := &selectionItemPattern{ptr: raw}
		if !p.select_() {
			return &uiaError{"SelectionItemPattern.Select failed"}
		}
		return nil
	})
}

func (e *RetainedElement) Expand() error {
	return e.withElement(func(el *element) error {
		raw, ok := el.getCurrentPattern(patternExpandCollapse)
		if !ok {
			return &uiaError{"ExpandCollapsePattern unavailable"}
		}
		defer releaseCOM(raw)
		p := &expandCollapsePattern{ptr: raw}
		if !p.expand() {
			return &uiaError{"ExpandCollapse.Expand failed"}
		}
		return nil
	})
}

// IsComboBox reads the live ControlType (slot 21) — set_value's wording
// gate (upstream CurrentControlType == UIA_ComboBoxControlTypeId).
func (e *RetainedElement) IsComboBox() bool { return IsComboBox(e) }

// SetValueRoute writes through ValuePattern (falling through to
// RangeValuePattern for numeric ranges) and names the route that accepted
// the write; the UWP bypass is keyed by the walked window.
func (e *RetainedElement) SetValueRoute(v string) (string, error) {
	return SetPatternValue(e.hostHwnd, e, e.index, v)
}
