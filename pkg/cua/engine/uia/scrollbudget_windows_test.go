//go:build windows

package uia

import (
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

// The never-visible fixture: one scrollable ancestor whose Scroll succeeds
// but never moves the target into its viewport — the pathological path the
// ancestor ladder's wall-clock budget exists for (16 containers × 60 steps ×
// 15ms ≈ 14.4s of sleeps without it).
func TestScrollAncestorsIntoView_NeverVisibleDeadline(t *testing.T) {
	var p1Scrolls atomic.Int32
	var target, p1, p1sp, walker, automation *synthCOM
	patternOut := func(args [2]unsafe.Pointer, pattern *synthCOM) uintptr {
		if uintptr(args[0]) != uintptr(patternScroll) {
			return hresultEFail
		}
		pattern.addRef()
		*(*unsafe.Pointer)(args[1]) = pattern.ptr()
		return 0
	}
	rectOut := func(r uiaRect) func([2]unsafe.Pointer) uintptr {
		return func(args [2]unsafe.Pointer) uintptr {
			*(*uiaRect)(args[0]) = r
			return 0
		}
	}
	boolOut := func(v int32) func([2]unsafe.Pointer) uintptr {
		return func(args [2]unsafe.Pointer) uintptr {
			*(*int32)(args[0]) = v
			return 0
		}
	}
	target = newSynthCOM(map[int]func([2]unsafe.Pointer) uintptr{
		slotGetCurrentPattern: func(args [2]unsafe.Pointer) uintptr { return hresultEFail },
		slotCurrentIsOffscreen: func(args [2]unsafe.Pointer) uintptr {
			*(*int32)(args[0]) = 1 // never visible, whatever the scroll did
			return 0
		},
		slotCurrentBoundingRectangle: rectOut(uiaRect{Left: 10, Top: 1000, Right: 30, Bottom: 1020}),
	})
	p1sp = newSynthCOM(map[int]func([2]unsafe.Pointer) uintptr{
		slotCurrentVerticallyScrollable: boolOut(1),
		slotScroll: func(args [2]unsafe.Pointer) uintptr {
			p1Scrolls.Add(1)
			return 0 // accepted, but the target never moves
		},
	})
	p1 = newSynthCOM(map[int]func([2]unsafe.Pointer) uintptr{
		slotGetCurrentPattern:        func(args [2]unsafe.Pointer) uintptr { return patternOut(args, p1sp) },
		slotCurrentBoundingRectangle: rectOut(uiaRect{Right: 300, Bottom: 300}),
	})
	parentOf := map[*synthCOM]*synthCOM{target: p1}
	walker = newSynthCOM(map[int]func([2]unsafe.Pointer) uintptr{
		slotGetParentElement: func(args [2]unsafe.Pointer) uintptr {
			parent, ok := parentOf[(*synthCOM)(args[0])]
			if !ok {
				return hresultEFail
			}
			parent.addRef()
			*(*unsafe.Pointer)(args[1]) = parent.ptr()
			return 0
		},
	})
	automation = newSynthCOM(map[int]func([2]unsafe.Pointer) uintptr{
		slotGetControlViewWalker: func(args [2]unsafe.Pointer) uintptr {
			walker.addRef()
			*(*unsafe.Pointer)(args[0]) = walker.ptr()
			return 0
		},
	})
	prevAutomation := newAutomation
	newAutomation = func() *uiAutomation { return &uiAutomation{ptr: automation.ptr()} }
	defer func() { newAutomation = prevAutomation }()
	prevBudget := scrollAncestorBudget
	scrollAncestorBudget = 30 * time.Millisecond
	defer func() { scrollAncestorBudget = prevBudget }()

	re := NewRetainedElement(target.ptr(), 20, 1010, [4]int32{10, 1000, 30, 1020}, true, nil, 0, 0, "Edit", "")
	defer re.Release()
	start := time.Now() // REAL-TIME: the assertion is on the wall-clock budget itself
	x, y, ok := ScrollIntoViewAndRecenter(0, re, func(int32, int32) bool { return true })
	elapsed := time.Since(start)
	// The deadline exit must carry the exhausted-steps semantics: the
	// strategy reports failure, never a fabricated center.
	if ok {
		t.Fatalf("never-visible recenter = (%d,%d,true), want ok=false", x, y)
	}
	if got := p1Scrolls.Load(); got > 10 {
		t.Fatalf("p1 scrolls = %d, want the 30ms budget to stop the ladder near 2-3 (60 = the unbounded ladder)", got)
	}
	if elapsed > 300*time.Millisecond {
		t.Fatalf("recenter took %v, want the shrunk 30ms budget honored (the unbounded ladder sleeps ~900ms here, ~14.4s at 16 containers)", elapsed)
	}
}
