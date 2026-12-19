//go:build windows && (amd64 || arm64)

package capture

// Windows-only tests for the async device activation: the completion
// handler's method bodies are called directly (no real COM), GetActivateResult
// is scripted through a fake operation object, and the real-API paths are
// smoke-gated like TestWasapiCaptureSmoke.
import (
	"syscall"
	"testing"
	"unsafe"
)

// TestActivationHandlerVtblWiring pins the vtbl contract: the array-literal
// order is IUnknown QI/AddRef/Release, then ActivateCompleted, and the
// handler's first field is what COM dereferences.
func TestActivationHandlerVtblWiring(t *testing.T) {
	want := [4]uintptr{
		actQueryInterfaceThunk,
		actAddRefThunk,
		actReleaseThunk,
		actActivateCompletedThunk,
	}
	if activationHandlerVtbl != want {
		t.Fatalf("activationHandlerVtbl = %v, want the IActivateAudioInterfaceCompletionHandler order %v", activationHandlerVtbl, want)
	}
	var h activationHandler
	h.lpVtbl = &activationHandlerVtbl
	if h.lpVtbl != &activationHandlerVtbl {
		t.Fatal("the handler does not point at the package vtbl")
	}
}

// TestActQueryInterface: the handler accepts the three IIDs the activation
// machinery may query (handing the instance address back), rejects every
// other IID with E_NOINTERFACE and a nulled *ppv, and answers E_POINTER with
// no *ppv write when either argument is null.
func TestActQueryInterface(t *testing.T) {
	rejectIID := comGUID{0x12345678, 0x1111, 0x2222, [8]byte{1, 2, 3, 4, 5, 6, 7, 8}}
	for name, iid := range map[string]comGUID{
		"IUnknown": iidIUnknown,
		"IActivateAudioInterfaceCompletionHandler": iidIActivateAudioInterfaceCompletionHandler,
		"IAgileObject": iidIAgileObject,
	} {
		var ppv uintptr
		if hr := actQueryInterface(unsafe.Pointer(&activationHandlerVtbl), &iid, &ppv); hr != 0 {
			t.Fatalf("QI %s hr = 0x%08X, want S_OK", name, uint32(hr))
		}
		if ppv == 0 {
			t.Fatalf("QI %s left *ppv null", name)
		}
	}
	ppv := uintptr(0xdead)
	if hr := actQueryInterface(nil, &rejectIID, &ppv); hr != eNoInterface {
		t.Fatalf("QI reject hr = 0x%08X, want E_NOINTERFACE", uint32(hr))
	}
	if ppv != 0 {
		t.Fatalf("QI reject left *ppv = %#x, want nulled", ppv)
	}
	ppv = 0xdead
	if hr := actQueryInterface(nil, nil, &ppv); hr != ePointer {
		t.Fatalf("QI null riid hr = 0x%08X, want E_POINTER", uint32(hr))
	}
	if ppv != 0xdead {
		t.Fatalf("QI null riid wrote *ppv = %#x, want untouched", ppv)
	}
	if hr := actQueryInterface(nil, &iidIUnknown, nil); hr != ePointer {
		t.Fatalf("QI null ppv hr = 0x%08X, want E_POINTER", uint32(hr))
	}
}

// TestActRefCountsNeverZero: Release must never report zero — the memory is
// Go's, and a zero refcount would invite COM to free it.
func TestActRefCountsNeverZero(t *testing.T) {
	if got := actAddRef(nil); got != 2 {
		t.Fatalf("AddRef = %d, want 2", got)
	}
	if got := actRelease(nil); got != 1 {
		t.Fatalf("Release = %d, want 1 (never zero, never frees)", got)
	}
}

// fakeActivateOp is a scripted IActivateAudioInterfaceAsyncOperation: its
// GetActivateResult slot (vtbl index 3) answers with the test's numbers.
type fakeActivateOp struct {
	lpVtbl      *[4]uintptr
	callHR      uintptr // what the GetActivateResult call itself returns
	resultHR    uintptr // the activation HRESULT written to the out param
	activated   *activatedIUnknown
	wroteResult bool
}

// fakeGetActivateResultThunk is the scripted vtbl slot: it writes the
// scripted result pair and returns the scripted call HRESULT. Pointer-typed
// params, same as the production thunks — NewCallback hands every argument
// over as one machine word either way.
func fakeGetActivateResultThunk(this unsafe.Pointer, res *uintptr, itf **activatedIUnknown) uintptr {
	op := (*fakeActivateOp)(this)
	*res = op.resultHR
	*itf = op.activated
	op.wroteResult = true
	return op.callHR
}

var fakeActivateOpVtbl = [4]uintptr{0, 0, 0,
	syscall.NewCallback(fakeGetActivateResultThunk),
}

// newEvent allocates the auto-reset event a handler needs and registers its
// cleanup.
func newEvent(t *testing.T) uintptr {
	t.Helper()
	h, _, _ := procCreateEventW.Call(0, 0, 0, 0)
	if h == 0 {
		t.Fatal("CreateEventW failed")
	}
	t.Cleanup(func() { syscall.CloseHandle(syscall.Handle(h)) })
	return h
}

// waitSignaled reports whether the event is signaled right now (a zero
// timeout probe), after an optional bounded wait in ms.
func waitSignaled(h uintptr, ms uint32) bool {
	r, _, _ := procWaitForSingle.Call(h, uintptr(ms))
	return r == 0 // WAIT_OBJECT_0
}

// TestActActivateCompletedSuccess: a successful activation reads through
// GetActivateResult into the handler's slots, stores the activation HRESULT
// and the interface, sets the event, and answers S_OK.
func TestActActivateCompletedSuccess(t *testing.T) {
	var h activationHandler
	h.lpVtbl = &activationHandlerVtbl
	h.event = newEvent(t)
	op := &fakeActivateOp{lpVtbl: &fakeActivateOpVtbl, callHR: 0, resultHR: 0,
		activated: &activatedIUnknown{lpVtbl: 0x1234}}
	if r := actActivateCompleted(unsafe.Pointer(&h), unsafe.Pointer(op)); r != 0 {
		t.Fatalf("ActivateCompleted = 0x%08X, want S_OK", uint32(r))
	}
	if !op.wroteResult {
		t.Fatal("ActivateCompleted never called GetActivateResult")
	}
	if actHR := h.hr.Load(); actHR != 0 {
		t.Fatalf("handler hr = 0x%08X, want the successful activation result 0", actHR)
	}
	if h.activated.Load() != op.activated {
		t.Fatal("the activated interface was not stored")
	}
	if !waitSignaled(h.event, 2000) {
		t.Fatal("the completion event was never set")
	}
}

// TestActActivateCompletedFailurePaths: a failing GetActivateResult call
// stores the call's own HRESULT; a call that succeeds but reports a failed
// activation stores the activation HRESULT. Both leave the wait releasable.
func TestActActivateCompletedFailurePaths(t *testing.T) {
	t.Run("GetActivateResult call fails", func(t *testing.T) {
		var h activationHandler
		h.lpVtbl = &activationHandlerVtbl
		h.event = newEvent(t)
		const callErr = 0x8000FFFF
		op := &fakeActivateOp{lpVtbl: &fakeActivateOpVtbl, callHR: callErr}
		if r := actActivateCompleted(unsafe.Pointer(&h), unsafe.Pointer(op)); r != 0 {
			t.Fatalf("ActivateCompleted = 0x%08X, want S_OK (the completion itself succeeded)", uint32(r))
		}
		if actHR := h.hr.Load(); actHR != callErr {
			t.Fatalf("handler hr = 0x%08X, want the failing call HRESULT 0x%08X", actHR, callErr)
		}
		if h.activated.Load() != nil {
			t.Fatal("a failed GetActivateResult stored an interface")
		}
		if !waitSignaled(h.event, 2000) {
			t.Fatal("the failure path never released the waiter")
		}
	})
	t.Run("activation result failed", func(t *testing.T) {
		var h activationHandler
		h.lpVtbl = &activationHandlerVtbl
		h.event = newEvent(t)
		const activateErr = 0x88890004 // AUDCLNT_E_DEVICE_INVALIDATED
		op := &fakeActivateOp{lpVtbl: &fakeActivateOpVtbl, callHR: 0, resultHR: activateErr,
			activated: &activatedIUnknown{lpVtbl: 0x1234}}
		actActivateCompleted(unsafe.Pointer(&h), unsafe.Pointer(op))
		if actHR := h.hr.Load(); actHR != activateErr {
			t.Fatalf("handler hr = 0x%08X, want the failed activation result 0x%08X", actHR, activateErr)
		}
	})
}

// TestWasapiDescribeNamesTheDefault: the async activation returns no device
// object, so describe reports the abstraction, never an endpoint name.
func TestWasapiDescribeNamesTheDefault(t *testing.T) {
	codec, err := newCodec(FormatS16, 1, 16000)
	if err != nil {
		t.Fatalf("newCodec: %v", err)
	}
	st := &wasapiStream{codec: codec}
	name, format := st.describe()
	if name != "default capture" {
		t.Fatalf("describe name = %q, want %q", name, "default capture")
	}
	if format != codec.describe() {
		t.Fatalf("describe format = %q, want the codec's %q", format, codec.describe())
	}
}

// TestActivateDefaultClientSmoke drives the real ActivateAudioInterfaceAsync
// against the default-capture abstraction, skipped wherever COM or a capture
// device is unavailable. A non-nil client that answers GetMixFormat is the
// proof the completion-handler COM object and the wait loop are wired right.
func TestActivateDefaultClientSmoke(t *testing.T) {
	if err := startCOM(); err != nil {
		t.Skipf("no COM in this environment: %v", err)
	}
	client, err := activateDefaultClient()
	if err != nil {
		t.Skipf("no activatable capture device in this environment: %v", err)
	}
	defer comRelease(client)
	var osCopy *waveFormatEx
	if r := hr(syscall.SyscallN(vtbl(client, mClientGetMixFormat), uintptr(client), uintptr(unsafe.Pointer(&osCopy)))); failed(r) {
		t.Fatalf("GetMixFormat on the activated client failed hr=0x%08X", uint32(r))
	}
	defer coTaskMemFree(unsafe.Pointer(osCopy))
	if osCopy == nil || osCopy.samplesPerSec == 0 {
		t.Fatalf("GetMixFormat returned an unusable format %+v", osCopy)
	}
}

func TestWasapiCaptureSmoke(t *testing.T) {
	runCaptureSmoke(t, "wasapi")
}
