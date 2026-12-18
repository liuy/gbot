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
// their vtables with syscall.SyscallN, so it needs no cgo. The client is
// initialized with the engine's mix format and AUDCLNT_STREAMFLAGS_EVENTCALLBACK
// only: every format, channel and rate conversion happens in codec.go, the
// same code path as CoreAudio and ALSA. audiogo requested the client format
// with AUTOCONVERTPCM | SRC_DEFAULT_QUALITY, which makes Windows convert and
// is the cpal #1200 all-zero-samples signature on communications-class
// endpoints; miniaudio's noAutoConvertSRC path is what this ports.

func init() {
	if startCOM() == nil {
		backendOpen, backendName = openWasapi, "wasapi"
	}
}

var (
	modole32             = syscall.NewLazyDLL("ole32.dll")
	procCoInitializeEx   = modole32.NewProc("CoInitializeEx")
	procCoCreateInstance = modole32.NewProc("CoCreateInstance")
	procCoTaskMemFree    = modole32.NewProc("CoTaskMemFree")
	procPropVariantClear = modole32.NewProc("PropVariantClear")
	modkernel32          = syscall.NewLazyDLL("kernel32.dll")
	procCreateEventW     = modkernel32.NewProc("CreateEventW")
	procWaitForMultiple  = modkernel32.NewProc("WaitForMultipleObjects")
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

func newEnumerator() (unsafe.Pointer, error) {
	var enum unsafe.Pointer
	r, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAll,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&enum)))
	if failed(r) {
		return nil, &HResult{Op: "CoCreateInstance", HR: uint32(r), Kind: ErrFailedToOpenBackendDevice}
	}
	return enum, nil
}

func utf16PtrToString(p *uint16) string {
	if p == nil {
		return ""
	}
	n := 0
	for *(*uint16)(unsafe.Add(unsafe.Pointer(p), n*2)) != 0 {
		n++
	}
	return syscall.UTF16ToString(unsafe.Slice(p, n))
}

// friendlyName returns the endpoint's PKEY_Device_FriendlyName, or "" on any
// failure: the name is for the event line only.
func friendlyName(dev unsafe.Pointer) string {
	var store unsafe.Pointer
	if failed(hr(syscall.SyscallN(vtbl(dev, mDevOpenPropertyStore), uintptr(dev), 0, uintptr(unsafe.Pointer(&store))))) {
		return ""
	}
	defer comRelease(store)
	var pv propVariant
	if failed(hr(syscall.SyscallN(vtbl(store, mPropGetValue), uintptr(store), uintptr(unsafe.Pointer(&pkeyFriendlyName)), uintptr(unsafe.Pointer(&pv))))) {
		return ""
	}
	defer procPropVariantClear.Call(uintptr(unsafe.Pointer(&pv)))
	if pv.vt != vtLPWSTR {
		return ""
	}
	return utf16PtrToString((*uint16)(pv.val))
}

// defaultCaptureEndpoint returns the system default capture endpoint
// (role eConsole, as audiogo and miniaudio both use).
func defaultCaptureEndpoint(enum unsafe.Pointer) (unsafe.Pointer, error) {
	var dev unsafe.Pointer
	if r := hr(syscall.SyscallN(vtbl(enum, mGetDefaultAudioEndpoint), uintptr(enum), eCapture, eConsole, uintptr(unsafe.Pointer(&dev)))); failed(r) {
		return nil, &HResult{Op: "IMMDeviceEnumerator::GetDefaultAudioEndpoint", HR: uint32(r), Kind: ErrNoDevice}
	}
	return dev, nil
}

func activateClient(dev unsafe.Pointer) (unsafe.Pointer, error) {
	var client unsafe.Pointer
	if r := hr(syscall.SyscallN(vtbl(dev, mDevActivate), uintptr(dev), uintptr(unsafe.Pointer(&iidIAudioClient)), clsctxAll, 0, uintptr(unsafe.Pointer(&client)))); failed(r) {
		return nil, &HResult{Op: "IMMDevice::Activate", HR: uint32(r), Kind: ErrFailedToOpenBackendDevice}
	}
	return client, nil
}

// openWasapi activates the default capture endpoint's IAudioClient with the
// mix format and EVENTCALLBACK. Every COM reference is released where it was
// obtained, so none outlives its use; from Initialize on, a failure closes
// the half-built stream (close is nil-safe) and returns the HResult.
func openWasapi(c *Capture, s *sink) (stream, error) {
	enum, err := newEnumerator()
	if err != nil {
		return nil, err
	}
	defer comRelease(enum)
	dev, err := defaultCaptureEndpoint(enum)
	if err != nil {
		return nil, err
	}
	defer comRelease(dev)
	name := friendlyName(dev)
	client, err := activateClient(dev)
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
	st := &wasapiStream{sink: s, client: client, name: name, codec: codec, frameBytes: SampleSizeInBytes(format) * int(channels)}
	// 20 ms periods, three of them, in 100 ns units.
	period := uint64(framesPerPeriod(rate)) * hnsPerSec / uint64(rate)
	duration := period * uint64(max(periods, 2))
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
	name         string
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
			go st.sink.fail(run) // device error: report the stop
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

func (st *wasapiStream) describe() (string, string) {
	return st.name, st.codec.describe()
}
