//go:build windows

// Package uia is the COM/UIA glue: the MTA anchor thread, the
// MS-header-derived vtables, the cached-subtree walker and the retained
// elements the engine's Backend seam hands out.
package uia

import (
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	oleaut32          = windows.NewLazySystemDLL("oleaut32.dll")
	procSysFreeString = oleaut32.NewProc("SysFreeString")

	procCoInitializeEx   = windows.NewLazySystemDLL("ole32.dll").NewProc("CoInitializeEx")
	procCoCreateInstance = windows.NewLazySystemDLL("ole32.dll").NewProc("CoCreateInstance")
)

const (
	coinitMTA          = 0x0
	coinitSTA          = 0x2
	clsctxInprocServer = 0x1
	rpcEChangedMode    = 0x80010106
)

// GUID is the 16-byte COM identifier; the literal GUIDs live in vt_gen.go
// (generated from UIAutomationClient.h — no string parsing at runtime).
type GUID = windows.GUID

// ── property / pattern / scope ids (UIAutomationClient.h) ────────────────────

const (
	propBoundingRectangle       = 30001
	propProcessId               = 30002
	propControlType             = 30003
	propName                    = 30005
	propIsEnabled               = 30010
	propAutomationId            = 30011
	propHelpText                = 30013
	propIsPassword              = 30019
	propIsOffscreen             = 30022
	propValueValue              = 30045
	propSelectionItemIsSelected = 30079
	propToggleToggleState       = 30086

	patternInvoke         = 10000
	patternValue          = 10002
	patternRangeValue     = 10003
	patternScroll         = 10004
	patternExpandCollapse = 10005
	patternSelectionItem  = 10010
	patternText           = 10014
	patternToggle         = 10015
	patternScrollItem     = 10017

	treeScopeElement     = 0x1
	treeScopeChildren    = 0x2
	treeScopeDescendants = 0x4
	treeScopeSubtree     = treeScopeElement | treeScopeChildren | treeScopeDescendants
)

// ScrollAmount values (UIAutomationClient.h enum ScrollAmount).
const (
	scrollAmountLargeDecrement = -1
	scrollAmountNoAmount       = 0
	scrollAmountLargeIncrement = 1
	scrollAmountSmallDecrement = -2
	scrollAmountSmallIncrement = 2
)

// ToggleState values (UIAutomationClient.h enum ToggleState).
const (
	toggleStateOff = 0
	toggleStateOn  = 1
)

// hrFailed reports a failing HRESULT.
func hrFailed(hr uintptr) bool { return int32(hr) < 0 }

// vtCall invokes one vtable entry. self is the COM interface pointer, fn its
// vtable entry; the args slice is spread whole (Go rejects
// positional-plus-spread calls) so no arity panics for future wrappers.
func vtCall(fn, self uintptr, args ...uintptr) uintptr {
	all := make([]uintptr, 0, len(args)+1)
	all = append(all, self)
	all = append(all, args...)
	hr, _, _ := syscall.SyscallN(fn, all...)
	return hr
}

// vtblOf reads an interface pointer's vtable as a fixed-size pointer array.
func vtblOf(obj unsafe.Pointer) *[128]uintptr {
	return (*[128]uintptr)(*(*unsafe.Pointer)(obj))
}

// comInitResult ports uia/mod.rs com_init_result: S_OK, S_FALSE and
// RPC_E_CHANGED_MODE are all success (the thread is already an apartment of
// either mode, where UIA works).
func comInitResult(hr uintptr) error {
	if !hrFailed(hr) || uint32(hr) == rpcEChangedMode {
		return nil
	}
	return fmt.Errorf("COM init failed: hr=0x%08x", hr)
}

// ── threading: every COM call runs inside Do ────────────────────────────────

// Do runs fn on a fresh OS thread inside the MTA. Granularity: the
// whole walk is one Do, and every retained-element method that touches COM
// is one Do per call; Center, Rect and HasPattern read walk-time values and
// never enter Do. CoUninitialize is never called: retained element pointers
// outlive the call, and COM releases a thread's apartment when the thread
// exits. A hung UIA provider leaks exactly this thread — upstream leaks a
// blocking-pool thread the same way (restart the daemon if
// `uia: provider call abandoned` accumulates in the log).
func Do(fn func() error) error {
	errCh := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		// A panicking daemon goroutine kills the process: a failed
		// LazyProc lookup or nil deref inside fn must surface as the
		// call's error, not take the daemon down.
		defer func() {
			if r := recover(); r != nil {
				errCh <- fmt.Errorf("uia call panicked: %v", r)
			}
		}()
		if err := comInitResult(coInitializeEx(coinitMTA)); err != nil {
			errCh <- err
			return
		}
		errCh <- fn()
	}()
	return <-errCh
}

func coInitializeEx(mode uintptr) uintptr {
	v, _, _ := procCoInitializeEx.Call(0, mode)
	return v
}

// createUIA ports uia/mod.rs's CoCreateInstance(CUIAutomation,
// CLSCTX_INPROC_SERVER). The returned pointer carries one reference; the
// caller releases it (slot 2).
func createUIA() (unsafe.Pointer, error) {
	clsid, iid := clsidCUIAutomation, iidIUIAutomation
	var out unsafe.Pointer
	hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsid)),
		0,
		uintptr(clsctxInprocServer),
		uintptr(unsafe.Pointer(&iid)),
		uintptr(unsafe.Pointer(&out)),
	)
	if hrFailed(hr) || out == nil {
		return nil, fmt.Errorf("UIA init failed: hr=0x%08x", hr)
	}
	return out, nil
}

// bstrCopy reads a BSTR's text without freeing it: for a BSTR its owner
// still holds — a VARIANT (VariantClear frees it) or a callee-allocated
// pointer the caller reads twice.
func bstrCopy(bstr unsafe.Pointer) string {
	if bstr == nil {
		return ""
	}
	chars := (*[1 << 28]uint16)(bstr)
	n := 0
	for chars[n] != 0 {
		n++
	}
	return syscall.UTF16ToString(chars[:n])
}

// freeBSTR is SysFreeString; a var so the BSTR-ownership test can count the
// frees a read performs.
var freeBSTR = func(bstr unsafe.Pointer) { procSysFreeString.Call(uintptr(bstr)) }

// bstrToString reads a callee-allocated out BSTR (a get_* property's) and
// frees it — the caller owns that allocation. A BSTR inside a VARIANT is
// NOT freed here: releaseVariant owns it, and freeing both is a double free.
func bstrToString(bstr unsafe.Pointer) string {
	s := bstrCopy(bstr)
	if bstr != nil {
		freeBSTR(bstr)
	}
	return s
}

// addRef takes one more interface reference (slot 1) — for a pointer that
// will be stored past its current owner's release.
func addRef(obj unsafe.Pointer) {
	if obj != nil {
		v := vtblOf(obj)
		vtCall(v[1], uintptr(obj))
	}
}

// releaseCOM drops one interface reference (slot 2).
func releaseCOM(obj unsafe.Pointer) {
	if obj != nil {
		v := vtblOf(obj)
		vtCall(v[2], uintptr(obj))
	}
}

// qi returns a new interface reference for iid (slot 0); release the result.
func qi(obj unsafe.Pointer, iid *GUID) (unsafe.Pointer, bool) {
	v := vtblOf(obj)
	var out unsafe.Pointer
	hr := vtCall(v[0], uintptr(obj), uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out)))
	if hrFailed(hr) || out == nil {
		return nil, false
	}
	return out, true
}

// ── the MTA anchor ───────────────────────────────────────────────────────────

var anchorOnce sync.Once

// Init starts the MTA anchor goroutine: one LockOSThread goroutine that
// joins the multithreaded apartment and blocks forever, so the process-wide
// MTA never empties between Do calls while snapshots hold elements.
func Init() {
	anchorOnce.Do(func() {
		go func() {
			runtime.LockOSThread()
			_ = coInitializeEx(coinitMTA)
			block := make(chan struct{})
			<-block // never closed
		}()
	})
}
