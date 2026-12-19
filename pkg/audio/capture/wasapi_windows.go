//go:build windows && (amd64 || arm64)

package capture

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// The WASAPI backend calls the Windows Core Audio COM interfaces through
// their vtables with syscall.SyscallN, so it needs no cgo. The client comes
// from ActivateAudioInterfaceAsync on the default-capture-device abstraction
// string, so Windows owns the device routing: when the default capture
// device changes (Bluetooth connect/disconnect), the OS migrates the live
// stream to the new endpoint — there is no enumerator, no IMMDevice and no
// notification client anywhere in the open path. The client is initialized
// with the engine's mix format and AUDCLNT_STREAMFLAGS_EVENTCALLBACK only:
// every format, channel and rate conversion happens in codec.go, the same
// code path as CoreAudio and ALSA. audiogo requested the client format
// with AUTOCONVERTPCM | SRC_DEFAULT_QUALITY, which makes Windows convert and
// is the cpal #1200 all-zero-samples signature on communications-class
// endpoints; miniaudio's noAutoConvertSRC path is what this ports.

func init() {
	if startCOM() == nil {
		backendOpen, backendName = openWasapi, "wasapi"
	}
}

var (
	modole32           = syscall.NewLazyDLL("ole32.dll")
	procCoInitializeEx = modole32.NewProc("CoInitializeEx")
	procCoTaskMemFree  = modole32.NewProc("CoTaskMemFree")

	modmmdevapi                     = syscall.NewLazyDLL("mmdevapi.dll")
	procActivateAudioInterfaceAsync = modmmdevapi.NewProc("ActivateAudioInterfaceAsync")

	modkernel32         = syscall.NewLazyDLL("kernel32.dll")
	procCreateEventW    = modkernel32.NewProc("CreateEventW")
	procSetEvent        = modkernel32.NewProc("SetEvent")
	procWaitForSingle   = modkernel32.NewProc("WaitForSingleObject")
	procWaitForMultiple = modkernel32.NewProc("WaitForMultipleObjects")
)

var (
	comOnce sync.Once
	comErr  error
)

// startCOM keeps one thread in the multithreaded apartment for the life of
// the process, which makes every other thread an implicit MTA member.
func startCOM() error {
	comOnce.Do(func() {
		done := make(chan error)
		go func() {
			runtime.LockOSThread()
			hr, _, _ := procCoInitializeEx.Call(0, 0) // COINIT_MULTITHREADED
			if failed(hr) && uint32(hr) != hrChanged {
				done <- fmt.Errorf("%w: wasapi: CoInitializeEx failed hr=0x%08X", ErrFailedToOpenBackendDevice, uint32(hr))
				return
			}
			done <- nil
			select {} // park the MTA thread forever
		}()
		comErr = <-done
	})
	return comErr
}

func vtbl(obj unsafe.Pointer, i int) uintptr {
	return (*(**[32]uintptr)(obj))[i]
}

// hr returns the HRESULT of a syscall.SyscallN call. Method calls are written
// as hr(syscall.SyscallN(vtbl(obj, m), uintptr(obj), ...)) so that every
// uintptr(unsafe.Pointer(&x)) argument is converted in the SyscallN call
// itself, where the compiler keeps x alive and in place.
func hr(r, _ uintptr, _ syscall.Errno) uintptr { return r }

func comRelease(obj unsafe.Pointer) {
	if obj != nil {
		hr(syscall.SyscallN(vtbl(obj, mRelease), uintptr(obj)))
	}
}

func coTaskMemFree(p unsafe.Pointer) {
	if p != nil {
		procCoTaskMemFree.Call(uintptr(p))
	}
}

// The activation completion handler is a fixed Go struct handed to
// ActivateAudioInterfaceAsync as an IActivateAudioInterfaceCompletionHandler,
// one per open (miniaudio.h 22317-22420 embeds the same object in its stack
// frame). The four vtable slots are package-level NewCallback thunks — never
// reclaimed, same as monitorEnumCB in the desktop capture. The thunk runs on
// an RPC thread-pool thread: it reads the operation's GetActivateResult into
// the handler's slots and releases the waiter with SetEvent; everything else
// happens on the thread that waits.

type activationHandler struct {
	lpVtbl *[4]uintptr
	event  uintptr
	// hr and activated are written by ActivateCompleted on the RPC thread and
	// read after WaitForSingleObject returns; the atomics give the Go race
	// detector the handoff edge the kernel event gives the hardware.
	hr        atomic.Uintptr
	activated atomic.Pointer[activatedIUnknown]
}

// activatedIUnknown is the typed stand-in for the interface GetActivateResult
// hands back (as IUnknown); it is never dereferenced as this type — every
// method goes through vtbl().
type activatedIUnknown struct {
	lpVtbl uintptr
}

// actQueryInterface answers the three IIDs the activation machinery may
// query (miniaudio.h 22336-22351): IUnknown, the completion handler itself,
// and IAgileObject — the marker interface WASAPI consults for its internal
// multithreading management.
func actQueryInterface(this unsafe.Pointer, riid *comGUID, ppv *uintptr) uintptr {
	// BOTH null arguments are E_POINTER, and with either null there is no
	// *ppv write to make.
	if riid == nil || ppv == nil {
		return ePointer
	}
	switch *riid {
	case iidIUnknown, iidIActivateAudioInterfaceCompletionHandler, iidIAgileObject:
		// No AddRef on success: miniaudio does AddRef (22349), but that
		// pairs with a real Release — here the refcount never reaches zero
		// (see actAddRef) and Go owns the lifetime, so the extra pair is a
		// no-op we skip.
		*ppv = uintptr(this)
		return 0
	default:
		*ppv = 0
		return eNoInterface
	}
}

// actAddRef/actRelease never let the refcount reach zero: the memory is
// Go's, and the waiting caller — not Release — owns the object's lifetime.
func actAddRef(_ unsafe.Pointer) uintptr  { return 2 }
func actRelease(_ unsafe.Pointer) uintptr { return 1 }

// actActivateCompleted reads the activation outcome out of the operation
// (IActivateAudioInterfaceAsyncOperation vtbl index 3: QI, AddRef, Release,
// GetActivateResult with the HRESULT* / void** out pair) and releases the
// waiter. The op pointer is valid only for this call, so GetActivateResult
// is the last thing that touches it; SetEvent is the callback's final
// action, which is what makes the handler's slots safe to read after the
// wait returns.
func actActivateCompleted(this, op unsafe.Pointer) uintptr {
	h := (*activationHandler)(this)
	var res uintptr
	var itf *activatedIUnknown
	r := hr(syscall.SyscallN(vtbl(op, mActGetActivateResult), uintptr(op),
		uintptr(unsafe.Pointer(&res)), uintptr(unsafe.Pointer(&itf))))
	if failed(r) {
		h.hr.Store(r)
	} else {
		h.hr.Store(res)
	}
	h.activated.Store(itf)
	procSetEvent.Call(h.event)
	return 0
}

// Array-literal order IS the vtbl contract: IUnknown QI/AddRef/Release, then
// ActivateCompleted.
var (
	actQueryInterfaceThunk    = syscall.NewCallback(actQueryInterface)
	actAddRefThunk            = syscall.NewCallback(actAddRef)
	actReleaseThunk           = syscall.NewCallback(actRelease)
	actActivateCompletedThunk = syscall.NewCallback(actActivateCompleted)

	activationHandlerVtbl = [4]uintptr{
		actQueryInterfaceThunk,
		actAddRefThunk,
		actReleaseThunk,
		actActivateCompletedThunk,
	}
)

// activateDefaultClient runs one ActivateAudioInterfaceAsync against the
// default-capture abstraction and returns the IAudioClient it produced, in
// miniaudio's UWP flow (ma_context_get_IAudioClient_UWP__wasapi, miniaudio.h
// 23323-23410): GUID string → completion handler init → async activation →
// event wait → outcome read → QI to IAudioClient. The activationParams slot
// stays NULL — the proc accepts it (MA_PFN at miniaudio.h 22309).
func activateDefaultClient() (unsafe.Pointer, error) {
	devPath, err := syscall.UTF16PtrFromString(devinterfaceAudioCapture)
	if err != nil {
		return nil, fmt.Errorf("%w: wasapi: %v", ErrFailedToOpenBackendDevice, err)
	}
	var handler activationHandler
	handler.lpVtbl = &activationHandlerVtbl
	handler.event, _, _ = procCreateEventW.Call(0, 0, 0, 0) // auto-reset
	if handler.event == 0 {
		return nil, fmt.Errorf("%w: wasapi: CreateEventW failed", ErrFailedToOpenBackendDevice)
	}
	var op *activatedIUnknown
	if r := hr(syscall.SyscallN(procActivateAudioInterfaceAsync.Addr(),
		uintptr(unsafe.Pointer(devPath)),
		uintptr(unsafe.Pointer(&iidIAudioClient)),
		0, // activationParams
		uintptr(unsafe.Pointer(&handler)),
		uintptr(unsafe.Pointer(&op)))); failed(r) {
		syscall.CloseHandle(syscall.Handle(handler.event))
		return nil, &HResult{Op: "ActivateAudioInterfaceAsync", HR: uint32(r), Kind: ErrFailedToOpenBackendDevice}
	}
	procWaitForSingle.Call(handler.event, waitInfinite)
	syscall.CloseHandle(syscall.Handle(handler.event))
	comRelease(unsafe.Pointer(op))
	actHR := handler.hr.Load()
	act := handler.activated.Load()
	if failed(actHR) || act == nil {
		comRelease(unsafe.Pointer(act))
		return nil, &HResult{Op: "ActivateAudioInterfaceAsync", HR: uint32(actHR), Kind: ErrFailedToOpenBackendDevice}
	}
	var client unsafe.Pointer
	if r := hr(syscall.SyscallN(vtbl(unsafe.Pointer(act), mQueryInterface), uintptr(unsafe.Pointer(act)),
		uintptr(unsafe.Pointer(&iidIAudioClient)), uintptr(unsafe.Pointer(&client)))); failed(r) {
		comRelease(unsafe.Pointer(act))
		return nil, &HResult{Op: "IUnknown::QueryInterface", HR: uint32(r), Kind: ErrFailedToOpenBackendDevice}
	}
	comRelease(unsafe.Pointer(act))
	return client, nil
}

// openWasapi activates the default capture device's IAudioClient with the
// mix format and EVENTCALLBACK. Every COM reference is released where it was
// obtained, so none outlives its use; from Initialize on, a failure closes
// the half-built stream (close is nil-safe) and returns the HResult.
func openWasapi(c *Capture, s *sink) (stream, error) {
	client, err := activateDefaultClient()
	if err != nil {
		return nil, err
	}
	var osCopy *waveFormatEx
	if r := hr(syscall.SyscallN(vtbl(client, mClientGetMixFormat), uintptr(client), uintptr(unsafe.Pointer(&osCopy)))); failed(r) {
		comRelease(client)
		return nil, &HResult{Op: "IAudioClient::GetMixFormat", HR: uint32(r), Kind: ErrFailedToOpenBackendDevice}
	}
	defer coTaskMemFree(unsafe.Pointer(osCopy))
	var ourCopy waveFormatExtensible
	copyMixFormat(&ourCopy, osCopy)
	format, channels, rate, err := formatFromWave(&ourCopy)
	if err != nil {
		comRelease(client)
		return nil, fmt.Errorf("%w: wasapi: mix format tag=0x%04X bits=%d cbSize=%d", err, ourCopy.formatTag, ourCopy.bitsPerSample, ourCopy.cbSize)
	}
	codec, err := newCodec(format, channels, rate)
	if err != nil {
		comRelease(client)
		return nil, err
	}
	st := &wasapiStream{sink: s, client: client, codec: codec, frameBytes: SampleSizeInBytes(format) * int(channels)}
	// 20 ms periods, three of them, in 100 ns units. The endpoint buffer
	// itself gets a full second — the official capture example's size. A
	// capture buffer is pure capacity: latency is set by the 20ms period as
	// long as we drain promptly, so the extra room is free headroom against
	// page stalls, lock contention and slow HFP renegotiation instead of
	// overflowing at 60ms and losing audio. It is also the backstop for the
	// frame callback: a busy page may block the capture loop in the push,
	// and this buffer is what absorbs the audio meanwhile.
	duration := hnsPerSec
	if r := hr(syscall.SyscallN(vtbl(client, mClientInitialize), uintptr(client), 0, initStreamFlags, uintptr(duration), 0, uintptr(unsafe.Pointer(&ourCopy)), 0)); failed(r) {
		st.close()
		return nil, initError(uint32(r))
	}
	if r := hr(syscall.SyscallN(vtbl(client, mClientGetBufferSize), uintptr(client), uintptr(unsafe.Pointer(&st.bufferFrames)))); failed(r) {
		st.close()
		return nil, &HResult{Op: "IAudioClient::GetBufferSize", HR: uint32(r), Kind: ErrFailedToOpenBackendDevice}
	}
	st.event, _, _ = procCreateEventW.Call(0, 0, 0, 0)
	if st.event == 0 {
		st.close()
		return nil, fmt.Errorf("%w: wasapi: CreateEventW failed", ErrFailedToOpenBackendDevice)
	}
	if r := hr(syscall.SyscallN(vtbl(client, mClientSetEventHandle), uintptr(client), st.event)); failed(r) {
		st.close()
		return nil, &HResult{Op: "IAudioClient::SetEventHandle", HR: uint32(r), Kind: ErrFailedToOpenBackendDevice}
	}
	if r := hr(syscall.SyscallN(vtbl(client, mClientGetService), uintptr(client), uintptr(unsafe.Pointer(&iidIAudioCaptureClient)), uintptr(unsafe.Pointer(&st.service)))); failed(r) {
		st.close()
		return nil, &HResult{Op: "IAudioClient::GetService", HR: uint32(r), Kind: ErrFailedToOpenBackendDevice}
	}
	return st, nil
}

var errWaitFailed = errors.New("wasapi: WaitForMultipleObjects failed")

type wasapiStream struct {
	client       unsafe.Pointer
	service      unsafe.Pointer
	event        uintptr
	bufferFrames uint32
	frameBytes   int
	codec        *codec
	outBuf       []byte
	zeros        []byte
	stopping     atomic.Bool
	wg           sync.WaitGroup
	sink         *sink
}

func (st *wasapiStream) start(run uint64) error {
	st.stopping.Store(false)
	st.codec.reset()
	if r := hr(syscall.SyscallN(vtbl(st.client, mClientStart), uintptr(st.client))); failed(r) {
		_ = st.stopClients() // already failing; the start error wins
		return startError(uint32(r))
	}
	st.wg.Add(1)
	go st.run(run)
	return nil
}

func (st *wasapiStream) run(run uint64) {
	var failure error
	defer func() {
		if !st.stopping.Load() {
			if failure != nil {
				emit("capture: stream failed: %v", failure)
			}
			// Synchronous: the session's onLost hands the loss to the bridge
			// from this goroutine. Defers unwind LIFO — wg.Done (registered
			// below) fires before this closure, so the bridge's Stop joins a
			// zero counter instead of this goroutine.
			st.sink.fail(run) // device error: report the stop
		}
	}()
	defer st.wg.Done()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	events := []uintptr{st.event}
	for !st.stopping.Load() {
		// On a timeout the buffers are polled anyway.
		r, _, _ := procWaitForMultiple.Call(uintptr(len(events)), uintptr(unsafe.Pointer(&events[0])), 0, 50)
		if r == waitFailed {
			failure = errWaitFailed
			break
		}
		if st.stopping.Load() {
			break
		}
		if failure = st.capture(); failure != nil {
			break
		}
	}
}

// capture drains every available packet through the codec. A packet the OS
// flagged AUDCLNT_BUFFERFLAGS_SILENT has undefined contents and is never
// read: zeros go through the codec so the resampler timeline and filter state
// stay continuous, and the silent flag is surfaced to the session.
func (st *wasapiStream) capture() error {
	for {
		var packet uint32
		if r := hr(syscall.SyscallN(vtbl(st.service, mCaptureGetNextPacket), uintptr(st.service), uintptr(unsafe.Pointer(&packet)))); failed(r) {
			return bufError("GetNextPacketSize", uint32(r))
		}
		if packet == 0 {
			return nil
		}
		var data *byte
		var frames, flags uint32
		if r := hr(syscall.SyscallN(vtbl(st.service, mBufGetBuffer), uintptr(st.service), uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&frames)), uintptr(unsafe.Pointer(&flags)), 0, 0)); failed(r) {
			return bufError("GetBuffer", uint32(r))
		}
		in := unsafe.Slice(data, int(frames)*st.frameBytes)
		silent := flags&bufferFlagsSilent != 0
		if silent {
			if len(st.zeros) < int(frames)*st.frameBytes {
				st.zeros = make([]byte, int(frames)*st.frameBytes)
			}
			in = st.zeros[:int(frames)*st.frameBytes]
		}
		st.outBuf = st.codec.convert(st.outBuf[:0], in)
		st.sink.process(st.outBuf, outFrames(st.outBuf), silent)
		if r := hr(syscall.SyscallN(vtbl(st.service, mBufReleaseBuffer), uintptr(st.service), uintptr(frames))); failed(r) {
			return bufError("ReleaseBuffer", uint32(r))
		}
	}
}

func (st *wasapiStream) stopClients() error {
	var err error
	if r := hr(syscall.SyscallN(vtbl(st.client, mClientStop), uintptr(st.client))); failed(r) {
		err = &HResult{Op: "IAudioClient::Stop", HR: uint32(r), Kind: ErrFailedToStopBackendDevice}
	}
	hr(syscall.SyscallN(vtbl(st.client, mClientReset), uintptr(st.client)))
	return err
}

func (st *wasapiStream) stop() error {
	st.stopping.Store(true)
	st.wg.Wait()
	return st.stopClients()
}

func (st *wasapiStream) close() {
	comRelease(st.service)
	comRelease(st.client)
	st.service, st.client = nil, nil
	if st.event != 0 {
		syscall.CloseHandle(syscall.Handle(st.event))
		st.event = 0
	}
}

// describe names the device for the open event line. The async activation
// returns no device object, so the endpoint's friendly name is unknowable on
// this path — what opened is the OS-managed default, whichever endpoint that
// currently is.
func (st *wasapiStream) describe() (string, string) {
	return "default capture", st.codec.describe()
}
