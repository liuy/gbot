//go:build windows

package uia

import (
	"syscall"
	"testing"
	"unsafe"
)

// fakeCOM is a minimal IUnknown-shaped object with instrumented AddRef /
// Release — the refcount seam the walk's raw-pointer handoff leans on. The
// vtbl field must stay first: the COM convention reads the interface
// pointer's first word as the vtable, so vtblOf sees the slots. The
// callbacks close over the object (self is ignored) — no uintptr
// round-trip.
type fakeCOM struct {
	vtbl     *[3]uintptr
	addrefs  int32
	releases int32
}

func newFakeCOM() *fakeCOM {
	obj := &fakeCOM{}
	qi := syscall.NewCallback(func(self, riid, out uintptr) uintptr { return 0x80004005 })
	addRef := syscall.NewCallback(func(self uintptr) uintptr {
		obj.addrefs++
		return uintptr(obj.addrefs)
	})
	release := syscall.NewCallback(func(self uintptr) uintptr {
		obj.releases++
		return uintptr(obj.releases)
	})
	obj.vtbl = &[3]uintptr{qi, addRef, release}
	return obj
}

func TestNewRetainedElementTakesOwnReference(t *testing.T) {
	obj := newFakeCOM()
	re := NewRetainedElement(unsafe.Pointer(obj), 5, 6, [4]int32{1, 2, 3, 4}, true, nil, 9, 0, "Button", "Save")
	if got := obj.addrefs; got != 1 {
		t.Fatalf("AddRef count after NewRetainedElement = %d, want 1", got)
	}
	re.Release()
	if got := obj.releases; got != 1 {
		t.Fatalf("Release count = %d, want 1", got)
	}
	// Release is idempotent: the second call must not reach the pointer.
	re.Release()
	if got := obj.releases; got != 1 {
		t.Fatalf("releases after double Release = %d, want 1", got)
	}
}

func TestRetainedElementDescriptor(t *testing.T) {
	obj := newFakeCOM()
	re := NewRetainedElement(unsafe.Pointer(obj), 0, 0, [4]int32{}, false, nil, 0, 3, "MenuItem", "编辑")
	role, name := re.Descriptor()
	if role != "MenuItem" || name != "编辑" {
		t.Fatalf("Descriptor = (%q, %q), want the walk-time row identity", role, name)
	}
	blank := NewRetainedElement(unsafe.Pointer(obj), 0, 0, [4]int32{}, false, nil, 0, 4, "", "")
	role, name = blank.Descriptor()
	if role != "" || name != "" {
		t.Fatalf("blank Descriptor = (%q, %q), want empty", role, name)
	}
	re.Release()
	blank.Release()
}

func TestRetainedElementWalkHandoffBalanced(t *testing.T) {
	// The second-walk crash's exact shape: the walker wraps the raw pointer
	// into a RetainedElement and then releases its own reference
	// (walkCachedBounded's child.release). Every reference must be dropped
	// exactly once — before the AddRef fix both owners dropped the walker's
	// single reference and the store's release faulted on freed memory.
	obj := newFakeCOM()
	re := NewRetainedElement(unsafe.Pointer(obj), 0, 0, [4]int32{}, false, nil, 0, 0, "", "")
	walkerRef := &element{ptr: unsafe.Pointer(obj)}
	walkerRef.release()
	if got := obj.releases; got != 1 {
		t.Fatalf("walker release count = %d, want 1", got)
	}
	re.Release()
	// One release per reference: the walker's initial reference plus the
	// one NewRetainedElement took.
	if obj.releases != obj.addrefs+1 {
		t.Fatalf("releases = %d, addrefs = %d — every reference must drop exactly once",
			obj.releases, obj.addrefs)
	}
}
