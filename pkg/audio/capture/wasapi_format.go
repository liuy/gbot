package capture

import (
	"fmt"
	"unsafe"
)

// WASAPI declarations that need no Windows build: GUIDs, the format structs,
// vtable indices, flags and the HRESULT table. Pure so the Linux tests
// cover them; the syscall half is wasapi_windows.go.

type comGUID struct {
	data1        uint32
	data2, data3 uint16
	data4        [8]byte
}

var (
	iidIAudioClient        = comGUID{0x1CB9AD4C, 0xDBFA, 0x4C32, [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}
	iidIAudioCaptureClient = comGUID{0xC8ADBD64, 0xE71E, 0x48A0, [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}
	// iidIActivateAudioInterfaceCompletionHandler is what the activation
	// machinery queries the completion handler for (miniaudio.h 21860);
	// iidIAgileObject is the marker interface WASAPI's internal multithreading
	// asks for; iidIUnknown is what every QI must additionally accept.
	iidIActivateAudioInterfaceCompletionHandler = comGUID{0x41D949AB, 0x9862, 0x444A, [8]byte{0x80, 0xF6, 0xC2, 0x61, 0x33, 0x4D, 0xA5, 0xEB}}
	iidIAgileObject                             = comGUID{0x94EA2B94, 0xE9CC, 0x49E0, [8]byte{0xC0, 0xFF, 0xEE, 0x64, 0xCA, 0x8F, 0x5B, 0x90}}
	iidIUnknown                                 = comGUID{0x00000000, 0x0000, 0x0000, [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
	subtypePCM                                  = comGUID{0x00000001, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}
	subtypeFloat                                = comGUID{0x00000003, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}
)

// devinterfaceAudioCapture is the default-capture-device abstraction
// ActivateAudioInterfaceAsync opens: the StringFromIID rendering of
// DEVINTERFACE_AUDIO_CAPTURE. Activation through the abstraction — rather
// than an enumerated IMMDevice — is what makes the OS migrate the stream
// when the default changes.
const devinterfaceAudioCapture = "{2EEF81BE-33FA-4800-9670-1CD474972C3F}"

// waveFormatEx mirrors WAVEFORMATEX: 18 bytes of fields. Go pads the struct
// to its 4-byte alignment (unsafe.Sizeof is 20); only the field offsets are
// ABI, cbSize sits at 16.
type waveFormatEx struct {
	formatTag      uint16
	channels       uint16
	samplesPerSec  uint32
	avgBytesPerSec uint32
	blockAlign     uint16
	bitsPerSample  uint16
	cbSize         uint16
}

// waveFormatExtensible mirrors WAVEFORMATEXTENSIBLE (40 bytes): the
// WAVEFORMATEX header, then the cbSize-counted extension at offset 18. It is
// written flat: embedding waveFormatEx would let Go's trailing padding push
// the extension off its ABI offset.
type waveFormatExtensible struct {
	formatTag      uint16
	channels       uint16
	samplesPerSec  uint32
	avgBytesPerSec uint32
	blockAlign     uint16
	bitsPerSample  uint16
	cbSize         uint16
	validBits      uint16
	channelMask    uint32
	subFormat      comGUID
}

// copyMixFormat copies an OS-allocated format into dst: the 18-byte header,
// then the 22-byte extension only when the tag is extensible and cbSize says
// it is there (miniaudio.h 23830-23851). audiogo cast the pointer straight
// to 40 bytes, an over-read when the allocation is a bare WAVEFORMATEX.
func copyMixFormat(dst *waveFormatExtensible, src *waveFormatEx) {
	*dst = waveFormatExtensible{
		formatTag:      src.formatTag,
		channels:       src.channels,
		samplesPerSec:  src.samplesPerSec,
		avgBytesPerSec: src.avgBytesPerSec,
		blockAlign:     src.blockAlign,
		bitsPerSample:  src.bitsPerSample,
		cbSize:         src.cbSize,
	}
	if src.formatTag == waveFormatTagExtensible && src.cbSize >= waveFormatExtensibleSize {
		p := unsafe.Pointer(src)
		dst.validBits = *(*uint16)(unsafe.Add(p, 18))
		dst.channelMask = *(*uint32)(unsafe.Add(p, 20))
		dst.subFormat = *(*comGUID)(unsafe.Add(p, 24))
	}
}

// formatFromWave types the mix format for the codec. An extensible header
// whose cbSize is too small to hold the sub-format GUID is rejected before
// anything is read: falling through to bitsPerSample (audiogo's behavior)
// would type an extensible-float header as S32 and mis-decode every sample.
func formatFromWave(wf *waveFormatExtensible) (format FormatType, channels, rate uint32, err error) {
	if wf.formatTag == waveFormatTagExtensible && wf.cbSize < waveFormatExtensibleSize {
		return 0, 0, 0, ErrFormatNotSupported
	}
	isFloat := wf.formatTag == waveFormatFloat || (wf.formatTag == waveFormatTagExtensible && wf.subFormat == subtypeFloat)
	switch {
	case isFloat && wf.bitsPerSample == 32:
		format = FormatF32
	case wf.bitsPerSample == 8:
		format = FormatU8
	case wf.bitsPerSample == 16:
		format = FormatS16
	case wf.bitsPerSample == 24:
		format = FormatS24
	case wf.bitsPerSample == 32:
		format = FormatS32
	default:
		return 0, 0, 0, ErrFormatNotSupported
	}
	return format, uint32(wf.channels), wf.samplesPerSec, nil
}

// initError maps a failed IAudioClient::Initialize (D7): the four HRESULTs
// that name a real condition keep their sentinel, everything else is a
// generic open failure.
func initError(hrCode uint32) *HResult {
	return &HResult{Op: "IAudioClient::Initialize", HR: hrCode, Kind: initializeKind(hrCode)}
}

// startError maps a failed IAudioClient::Start: always a start failure, and
// errors.Is also reports the hr-specific sentinel when there is one.
func startError(hrCode uint32) *HResult {
	return &HResult{Op: "IAudioClient::Start", HR: hrCode, Kind: startKind(hrCode)}
}

// bufError maps a failed IAudioCaptureClient buffer call (GetBuffer and
// friends) the way startError does: the pump treats a mid-stream buffer
// failure like a start failure, and the Op names the method that failed so
// the shell log does not blame IAudioClient::Start for a GetBuffer error.
func bufError(method string, hrCode uint32) error {
	return &HResult{Op: "IAudioCaptureClient::" + method, HR: hrCode, Kind: startKind(hrCode)}
}

// startKind is always a start failure, plus the hr-specific sentinel when
// there is one.
func startKind(hrCode uint32) error {
	kind := ErrFailedToStartBackendDevice
	if specific := initializeKind(hrCode); specific != ErrFailedToOpenBackendDevice {
		kind = fmt.Errorf("%w: %w", kind, specific)
	}
	return kind
}

func initializeKind(hrCode uint32) error {
	switch hrCode {
	case 0x88890008:
		return ErrFormatNotSupported
	case 0x80070005:
		return ErrAccessDenied
	case 0x8889000A:
		return ErrBusy
	case 0x88890004:
		return ErrNoDevice
	default:
		return ErrFailedToOpenBackendDevice
	}
}

// vtable indices (IUnknown = 0..2; the SDK order).
const (
	mQueryInterface = 0
	mRelease        = 2

	mActGetActivateResult = 3 // IActivateAudioInterfaceAsyncOperation

	mClientInitialize     = 3
	mClientGetBufferSize  = 4
	mClientGetMixFormat   = 8
	mClientStart          = 10
	mClientStop           = 11
	mClientReset          = 12
	mClientSetEventHandle = 13
	mClientGetService     = 14

	mBufGetBuffer         = 3
	mBufReleaseBuffer     = 4
	mCaptureGetNextPacket = 5
)

const (
	// streamFlagsEventCallback is the only flag the client is initialized
	// with. AUTOCONVERTPCM and SRC_DEFAULT_QUALITY (audiogo's other two)
	// are deliberately not defined: with them Windows converts the mix
	// format itself, which is the cpal #1200 all-zero signature on
	// communications-class endpoints; codec.go does the conversion instead.
	streamFlagsEventCallback = 0x00040000
	// initStreamFlags is what the Initialize call site passes; a future flag
	// has to touch the test that pins it.
	initStreamFlags = streamFlagsEventCallback

	bufferFlagsSilent = 0x2

	waveFormatPCM            = 1
	waveFormatFloat          = 3
	waveFormatTagExtensible  = 0xFFFE
	waveFormatExtensibleSize = 22

	waitFailed   = 0xFFFFFFFF
	waitInfinite = 0xFFFFFFFF
	hrChanged    = 0x80010106 // RPC_E_CHANGED_MODE
	hnsPerSec    = 10_000_000

	// The HRESULTs the completion handler's QI answers with.
	eNoInterface = 0x80004002 // E_NOINTERFACE
	ePointer     = 0x80004003 // E_POINTER
)

// failed reports a failing HRESULT.
func failed(hr uintptr) bool { return uint32(hr)&0x80000000 != 0 }
