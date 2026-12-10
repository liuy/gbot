//go:build windows

package uia

import (
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"unsafe"
)

// synthCOM is a synthetic COM object for the vtable-driven paths: the vtable
// pointer is its first field, so the `self` every callback receives is the
// object itself (what vtblOf reads). Exactly one thunk exists per vtable
// slot — syscall.NewCallback thunks are never reclaimed — and the slot's
// handler sees the object plus the two argument words after self (a slot
// called with fewer arguments leaves the rest unread; an integer argument is
// read back through uintptr). Like COM, an object handed out through an out
// parameter carries one reference the receiver releases.
type synthCOM struct {
	vt       *[128]uintptr
	refs     atomic.Int32
	handlers map[int]func(args [2]unsafe.Pointer) uintptr
}

var (
	fakeThunks    [128]uintptr
	fakeThunkOnce [128]sync.Once
)

func fakeThunk(slot int) uintptr {
	fakeThunkOnce[slot].Do(func() {
		fakeThunks[slot] = syscall.NewCallback(func(self, a, b unsafe.Pointer) uintptr {
			return (*synthCOM)(self).handle(slot, [2]unsafe.Pointer{a, b})
		})
	})
	return fakeThunks[slot]
}

// newSynthCOM builds an object answering the IUnknown pair itself; it starts
// with no reference (whatever is handed out addRefs).
func newSynthCOM(handlers map[int]func(args [2]unsafe.Pointer) uintptr) *synthCOM {
	o := &synthCOM{vt: &[128]uintptr{}, handlers: handlers}
	o.vt[1] = fakeThunk(1)
	o.vt[2] = fakeThunk(2)
	for slot := range handlers {
		o.vt[slot] = fakeThunk(slot)
	}
	return o
}

func (o *synthCOM) handle(slot int, args [2]unsafe.Pointer) uintptr {
	switch slot {
	case 1:
		return uintptr(o.refs.Add(1))
	case 2:
		return uintptr(o.refs.Add(-1))
	}
	return o.handlers[slot](args)
}

// addRef is the callee side of an out parameter: one reference for the
// receiver.
func (o *synthCOM) addRef() { o.refs.Add(1) }

func (o *synthCOM) ptr() unsafe.Pointer { return unsafe.Pointer(o) }

const hresultEFail = uintptr(0x80004005)

// The ancestor walk: target → p1 (a scrollable list) → p2 (ScrollPattern,
// not scrollable) → p3 (a scrollable page whose parent lookup fails, so it
// is the last `cur` AND a stored container). The target's live rect starts
// below p1's viewport and rises 200 px per p1 Scroll, so four scrolls land
// its center inside p1 — every ancestor is collected before any is driven,
// and every interface the walk obtained comes back to zero references.
func TestScrollAncestorsIntoView_MultiAncestorOwnership(t *testing.T) {
	var targetTop atomic.Int32
	targetTop.Store(1000)
	var p1Scrolls atomic.Int32
	var target, p1, p2, p3, p1sp, p2sp, p3sp, walker, automation *synthCOM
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
			off := int32(0)
			if targetTop.Load() > 300 {
				off = 1
			}
			*(*int32)(args[0]) = off
			return 0
		},
		slotCurrentBoundingRectangle: func(args [2]unsafe.Pointer) uintptr {
			top := targetTop.Load()
			*(*uiaRect)(args[0]) = uiaRect{Left: 10, Top: top, Right: 30, Bottom: top + 20}
			return 0
		},
	})
	p1sp = newSynthCOM(map[int]func([2]unsafe.Pointer) uintptr{
		slotCurrentVerticallyScrollable: boolOut(1),
		slotScroll: func(args [2]unsafe.Pointer) uintptr {
			if int32(uintptr(args[1])) == scrollAmountLargeIncrement {
				targetTop.Add(-200)
				p1Scrolls.Add(1)
			}
			return 0
		},
	})
	p2sp = newSynthCOM(map[int]func([2]unsafe.Pointer) uintptr{slotCurrentVerticallyScrollable: boolOut(0)})
	p3sp = newSynthCOM(map[int]func([2]unsafe.Pointer) uintptr{slotCurrentVerticallyScrollable: boolOut(1)})
	p1 = newSynthCOM(map[int]func([2]unsafe.Pointer) uintptr{
		slotGetCurrentPattern:        func(args [2]unsafe.Pointer) uintptr { return patternOut(args, p1sp) },
		slotCurrentBoundingRectangle: rectOut(uiaRect{Right: 300, Bottom: 300}),
	})
	p2 = newSynthCOM(map[int]func([2]unsafe.Pointer) uintptr{
		slotGetCurrentPattern:        func(args [2]unsafe.Pointer) uintptr { return patternOut(args, p2sp) },
		slotCurrentBoundingRectangle: rectOut(uiaRect{Right: 300, Bottom: 300}),
	})
	p3 = newSynthCOM(map[int]func([2]unsafe.Pointer) uintptr{
		slotGetCurrentPattern:        func(args [2]unsafe.Pointer) uintptr { return patternOut(args, p3sp) },
		slotCurrentBoundingRectangle: rectOut(uiaRect{Right: 1000, Bottom: 1000}),
	})
	parentOf := map[*synthCOM]*synthCOM{target: p1, p1: p2, p2: p3}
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

	re := NewRetainedElement(target.ptr(), 20, 1010, [4]int32{10, 1000, 30, 1020}, true, nil, 0, 0, "Edit", "")
	defer re.Release()
	x, y, ok := ScrollIntoViewAndRecenter(0, re, func(int32, int32) bool { return true })
	if !ok || x != 20 || y != 210 {
		t.Fatalf("recenter = (%d,%d,%v), want (20,210,true) after four 200px scrolls", x, y, ok)
	}
	if got := p1Scrolls.Load(); got != 4 {
		t.Fatalf("p1 scrolls = %d, want 4 (1010 → 210 inside the 0..300 viewport)", got)
	}
	// Ownership: each interface the walk obtained is released exactly once —
	// the stored ancestors (p1, p3) once for the container plus once for
	// cur's own turn, the patterns once, the never-stored cur (p2) once.
	for _, o := range []*synthCOM{p1, p2, p3, p1sp, p2sp, p3sp, walker, automation} {
		if got := o.refs.Load(); got != 0 {
			t.Fatalf("object %p left with %d reference(s)", o, got)
		}
	}
	if got := target.refs.Load(); got != 1 {
		t.Fatalf("target refs = %d, want the retained element's one", got)
	}
}

// readCachedString reads a BSTR its VARIANT owns: VariantClear frees it, so
// the read must only copy — SysFreeString here was the double free. The
// get_CachedName out BSTR, by contrast, is the caller's to free.
func TestReadCachedString_LeavesTheVariantOwnedBSTR(t *testing.T) {
	procSysAllocString := oleaut32.NewProc("SysAllocString")
	alloc := func(s string) unsafe.Pointer {
		w, err := syscall.UTF16PtrFromString(s)
		if err != nil {
			t.Fatalf("UTF16PtrFromString(%q): %v", s, err)
		}
		p, _, _ := procSysAllocString.Call(uintptr(unsafe.Pointer(w)))
		if p == 0 {
			t.Fatalf("SysAllocString(%q) failed", s)
		}
		// The syscall returns an address as uintptr; retype it without the
		// uintptr→unsafe.Pointer conversion vet cannot prove safe.
		return *(*unsafe.Pointer)(unsafe.Pointer(&p))
	}
	valueBSTR, nameBSTR := alloc("hello"), alloc("Named")
	el := newSynthCOM(map[int]func([2]unsafe.Pointer) uintptr{
		slotGetCachedPropertyValue: func(args [2]unsafe.Pointer) uintptr {
			*(*variantLayout)(args[1]) = variantLayout{vt: varTypeBSTR, p: valueBSTR}
			return 0
		},
		slotCachedName: func(args [2]unsafe.Pointer) uintptr {
			*(*unsafe.Pointer)(args[0]) = nameBSTR
			return 0
		},
	})
	var frees atomic.Int32
	prevFree := freeBSTR
	freeBSTR = func(bstr unsafe.Pointer) { frees.Add(1); prevFree(bstr) }
	defer func() { freeBSTR = prevFree }()

	if got := readCachedString(&element{ptr: el.ptr()}, propValueValue); got != "hello" {
		t.Fatalf("value = %q, want hello", got)
	}
	if got := frees.Load(); got != 0 {
		t.Fatalf("readCachedString freed the VARIANT-owned BSTR %d time(s); VariantClear owns it", got)
	}
	name, ok := (&element{ptr: el.ptr()}).cachedName()
	if !ok || name != "Named" {
		t.Fatalf("cachedName = %q %v", name, ok)
	}
	if got := frees.Load(); got != 1 {
		t.Fatalf("frees = %d, want 1 (the callee-allocated name BSTR)", got)
	}
	if got := el.refs.Load(); got != 0 {
		t.Fatalf("property reads must not touch the element's refcount: %d", got)
	}
}
