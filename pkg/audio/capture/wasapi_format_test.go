package capture

import (
	"errors"
	"testing"
	"unsafe"
)

func TestWASAPILayout(t *testing.T) {
	var ex waveFormatEx
	var ext waveFormatExtensible
	// waveFormatExtensible is 40 bytes with the extension at its ABI offset
	// (validBits 18, channelMask 20, subFormat 24); waveFormatEx's fields end
	// at 18 and Go pads the struct to 20.
	if unsafe.Sizeof(ext) != 40 || unsafe.Offsetof(ext.validBits) != 18 || unsafe.Offsetof(ext.channelMask) != 20 || unsafe.Offsetof(ext.subFormat) != 24 {
		t.Fatalf("waveFormatExtensible layout: size %d, validBits@%d channelMask@%d subFormat@%d",
			unsafe.Sizeof(ext), unsafe.Offsetof(ext.validBits), unsafe.Offsetof(ext.channelMask), unsafe.Offsetof(ext.subFormat))
	}
	if unsafe.Sizeof(ex) != 20 || unsafe.Offsetof(ex.cbSize) != 16 || unsafe.Offsetof(ex.samplesPerSec) != 4 || unsafe.Offsetof(ex.avgBytesPerSec) != 8 {
		t.Fatalf("waveFormatEx layout: size %d, samplesPerSec@%d avgBytesPerSec@%d cbSize@%d",
			unsafe.Sizeof(ex), unsafe.Offsetof(ex.samplesPerSec), unsafe.Offsetof(ex.avgBytesPerSec), unsafe.Offsetof(ex.cbSize))
	}
	if unsafe.Sizeof(comGUID{}) != 16 {
		t.Fatalf("comGUID size = %d, want 16", unsafe.Sizeof(comGUID{}))
	}
}

func TestWASAPITableIndices(t *testing.T) {
	cases := []struct {
		name string
		got  int
		want int
	}{
		{"mQueryInterface", mQueryInterface, 0},
		{"mActGetActivateResult", mActGetActivateResult, 3},
		{"mClientInitialize", mClientInitialize, 3},
		{"mClientGetBufferSize", mClientGetBufferSize, 4},
		{"mClientGetMixFormat", mClientGetMixFormat, 8},
		{"mClientStart", mClientStart, 10},
		{"mClientStop", mClientStop, 11},
		{"mClientReset", mClientReset, 12},
		{"mClientSetEventHandle", mClientSetEventHandle, 13},
		{"mClientGetService", mClientGetService, 14},
		{"mBufGetBuffer", mBufGetBuffer, 3},
		{"mBufReleaseBuffer", mBufReleaseBuffer, 4},
		{"mCaptureGetNextPacket", mCaptureGetNextPacket, 5},
		{"mRelease", mRelease, 2},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
}

// TestWASAPIFlags pins the one flag the client is initialized with. The
// AUTOCONVERTPCM and SRC_DEFAULT_QUALITY bits audiogo also passed are not
// defined anywhere in the package on purpose; adding one has to touch this.
func TestWASAPIFlags(t *testing.T) {
	if streamFlagsEventCallback != 0x00040000 {
		t.Fatalf("streamFlagsEventCallback = 0x%08X, want 0x00040000", streamFlagsEventCallback)
	}
	if initStreamFlags != streamFlagsEventCallback {
		t.Fatalf("initStreamFlags = 0x%08X, want EVENTCALLBACK only (0x%08X)", initStreamFlags, streamFlagsEventCallback)
	}
	if initStreamFlags&0x80000000 != 0 || initStreamFlags&0x08000000 != 0 {
		t.Fatal("initStreamFlags carries AUTOCONVERTPCM or SRC_DEFAULT_QUALITY")
	}
	if bufferFlagsSilent != 0x2 {
		t.Fatalf("bufferFlagsSilent=%#x, want 0x2", bufferFlagsSilent)
	}
}

func TestFailed(t *testing.T) {
	if failed(0) || failed(0x00040000) || !failed(0x80004005) || !failed(0x88890004) || !failed(^uintptr(0)) {
		t.Fatal("failed() does not read the severity bit")
	}
}

// TestWASAPISDKConstants pins the SDK identifiers the syscall half reaches
// through. A typo in a GUID is a silent Windows-only failure no Linux test
// would otherwise catch, so every field is spelled out here from the headers.
func TestWASAPISDKConstants(t *testing.T) {
	guids := map[string]comGUID{
		"IID_IAudioClient":                             iidIAudioClient,
		"IID_IAudioCaptureClient":                      iidIAudioCaptureClient,
		"IID_IActivateAudioInterfaceCompletionHandler": iidIActivateAudioInterfaceCompletionHandler,
		"IID_IAgileObject":                             iidIAgileObject,
		"IID_IUnknown":                                 iidIUnknown,
		"KSDATAFORMAT_SUBTYPE_PCM":                     subtypePCM,
		"KSDATAFORMAT_SUBTYPE_IEEE_FLOAT":              subtypeFloat,
	}
	wantData1 := map[string]uint32{
		"IID_IAudioClient": 0x1CB9AD4C, "IID_IAudioCaptureClient": 0xC8ADBD64,
		"IID_IActivateAudioInterfaceCompletionHandler": 0x41D949AB,
		"IID_IAgileObject": 0x94EA2B94, "IID_IUnknown": 0,
		"KSDATAFORMAT_SUBTYPE_PCM": 1, "KSDATAFORMAT_SUBTYPE_IEEE_FLOAT": 3,
	}
	wantData4 := map[string][8]byte{
		"IID_IAudioClient":                             {0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2},
		"IID_IAudioCaptureClient":                      {0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17},
		"IID_IActivateAudioInterfaceCompletionHandler": {0x80, 0xF6, 0xC2, 0x61, 0x33, 0x4D, 0xA5, 0xEB},
		"IID_IAgileObject":                             {0xC0, 0xFF, 0xEE, 0x64, 0xCA, 0x8F, 0x5B, 0x90},
		"IID_IUnknown":                                 {0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46},
		"KSDATAFORMAT_SUBTYPE_PCM":                     {0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71},
		"KSDATAFORMAT_SUBTYPE_IEEE_FLOAT":              {0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71},
	}
	for name, g := range guids {
		if g.data1 != wantData1[name] || g.data4 != wantData4[name] {
			t.Errorf("%s = %+v, want data1 %#x data4 %v", name, g, wantData1[name], wantData4[name])
		}
	}
	if g := subtypePCM; g.data2 != 0 || g.data3 != 0x0010 {
		t.Fatalf("subtype PCM = %+v", g)
	}
	// The middle fields the maps above do not cover.
	if g := iidIActivateAudioInterfaceCompletionHandler; g.data2 != 0x9862 || g.data3 != 0x444A {
		t.Fatalf("IID_IActivateAudioInterfaceCompletionHandler = %+v", g)
	}
	if g := iidIAgileObject; g.data2 != 0xE9CC || g.data3 != 0x49E0 {
		t.Fatalf("IID_IAgileObject = %+v", g)
	}
	// DEVINTERFACE_AUDIO_CAPTURE as StringFromIID renders it: the abstraction
	// string ActivateAudioInterfaceAsync opens, whose automatic OS stream
	// migration is the whole point of the open path.
	if devinterfaceAudioCapture != "{2EEF81BE-33FA-4800-9670-1CD474972C3F}" {
		t.Fatalf("devinterfaceAudioCapture = %q, want the DEVINTERFACE_AUDIO_CAPTURE literal", devinterfaceAudioCapture)
	}
	// int64: the two 32-bit constants overflow int on a 32-bit test build.
	if waitFailed != 0xFFFFFFFF || waitInfinite != 0xFFFFFFFF || hrChanged != 0x80010106 || hnsPerSec != 10_000_000 {
		t.Fatalf("waitFailed=%#x waitInfinite=%#x hrChanged=%#x hnsPerSec=%d", int64(waitFailed), int64(waitInfinite), int64(hrChanged), hnsPerSec)
	}
	if eNoInterface != 0x80004002 || ePointer != 0x80004003 {
		t.Fatalf("eNoInterface=%#x ePointer=%#x", int64(eNoInterface), int64(ePointer))
	}
}

func extensible(formatTag uint16, channels uint16, rate uint32, bits uint16, cbSize uint16, sub comGUID) waveFormatExtensible {
	return waveFormatExtensible{
		formatTag: formatTag, channels: channels, samplesPerSec: rate,
		avgBytesPerSec: rate * uint32(bits) / 8 * uint32(channels), blockAlign: bits / 8 * channels,
		bitsPerSample: bits, cbSize: cbSize, validBits: bits, channelMask: 0x3, subFormat: sub,
	}
}

func TestFormatFromWave(t *testing.T) {
	cases := []struct {
		name string
		wf   waveFormatExtensible
		want FormatType
		ok   bool
	}{
		{"extensible float 32", extensible(waveFormatTagExtensible, 2, 48000, 32, 22, subtypeFloat), FormatF32, true},
		{"extensible pcm 16", extensible(waveFormatTagExtensible, 2, 44100, 16, 22, subtypePCM), FormatS16, true},
		{"extensible pcm 24", extensible(waveFormatTagExtensible, 1, 48000, 24, 22, subtypePCM), FormatS24, true},
		{"extensible pcm 32", extensible(waveFormatTagExtensible, 8, 96000, 32, 22, subtypePCM), FormatS32, true},
		{"extensible pcm 8", extensible(waveFormatTagExtensible, 1, 8000, 8, 22, subtypePCM), FormatU8, true},
		{"plain ieee float", waveFormatExtensible{formatTag: waveFormatFloat, channels: 1, samplesPerSec: 44100, bitsPerSample: 32}, FormatF32, true},
		{"plain pcm 16, cbSize 0", waveFormatExtensible{formatTag: waveFormatPCM, channels: 2, samplesPerSec: 48000, bitsPerSample: 16}, FormatS16, true},
		{"plain pcm 8, cbSize 0", waveFormatExtensible{formatTag: waveFormatPCM, channels: 1, samplesPerSec: 8000, bitsPerSample: 8}, FormatU8, true},
		// An extensible header whose cbSize is too small for the GUID is
		// rejected before bitsPerSample is consulted: audiogo typed this S32.
		{"extensible with cbSize 0: the GUID is unreadable", extensible(waveFormatTagExtensible, 2, 48000, 32, 0, subtypeFloat), 0, false},
		{"extensible with cbSize 21: the GUID is unreadable", extensible(waveFormatTagExtensible, 2, 48000, 32, 21, subtypeFloat), 0, false},
		{"extensible with cbSize 0, 8-bit: still unreadable", extensible(waveFormatTagExtensible, 2, 48000, 8, 0, subtypePCM), 0, false},
		{"bits 0", extensible(waveFormatTagExtensible, 2, 48000, 0, 22, subtypePCM), 0, false},
		{"bits 12", extensible(waveFormatTagExtensible, 2, 48000, 12, 22, subtypePCM), 0, false},
		// float with 16 bits falls through to the bit size, as the C does.
		{"float with 16 bits", extensible(waveFormatTagExtensible, 2, 48000, 16, 22, subtypeFloat), FormatS16, true},
	}
	for _, tc := range cases {
		format, channels, rate, err := formatFromWave(&tc.wf)
		if tc.ok {
			if err != nil || format != tc.want || channels != uint32(tc.wf.channels) || rate != tc.wf.samplesPerSec {
				t.Errorf("%s: formatFromWave = (%d, %d, %d, %v), want (%d, %d, %d, nil)",
					tc.name, format, channels, rate, err, tc.want, tc.wf.channels, tc.wf.samplesPerSec)
			}
			continue
		}
		if !errors.Is(err, ErrFormatNotSupported) {
			t.Errorf("%s: formatFromWave error = %v, want ErrFormatNotSupported", tc.name, err)
		}
	}
}

// TestCopyMixFormat pins the cbSize-safe copy: the extension is read only
// when the tag is extensible and cbSize says it is there, so a bare
// WAVEFORMATEX allocation is never over-read.
func TestCopyMixFormat(t *testing.T) {
	raw := [40]byte{}
	src := (*waveFormatEx)(unsafe.Pointer(&raw[0]))
	src.formatTag = waveFormatTagExtensible
	src.channels = 2
	src.samplesPerSec = 48000
	src.bitsPerSample = 32
	src.cbSize = 22
	*(*uint16)(unsafe.Pointer(&raw[18])) = 32
	*(*uint32)(unsafe.Pointer(&raw[20])) = 0x3
	*(*comGUID)(unsafe.Pointer(&raw[24])) = subtypeFloat

	var dst waveFormatExtensible
	copyMixFormat(&dst, src)
	if dst.validBits != 32 || dst.channelMask != 0x3 || dst.subFormat != subtypeFloat || dst.cbSize != 22 {
		t.Fatalf("extensible copy = %+v", dst)
	}

	src.cbSize = 0
	raw[18], raw[19], raw[20], raw[21], raw[22], raw[23] = 0xff, 0xff, 0xff, 0xff, 0xff, 0xff
	copyMixFormat(&dst, src)
	if dst.validBits != 0 || dst.channelMask != 0 || dst.subFormat != (comGUID{}) {
		t.Fatalf("a cbSize 0 header read the extension: %+v", dst)
	}
	if dst.formatTag != waveFormatTagExtensible || dst.bitsPerSample != 32 {
		t.Fatalf("header not copied: %+v", dst)
	}

	src.formatTag = waveFormatPCM
	src.cbSize = 22 // a plain header whose cbSize is garbage still copies only the header
	copyMixFormat(&dst, src)
	if dst.subFormat != (comGUID{}) || dst.validBits != 0 || dst.channelMask != 0 {
		t.Fatalf("a non-extensible header read the extension: %+v", dst)
	}
	if dst.formatTag != waveFormatPCM || dst.channels != 2 || dst.samplesPerSec != 48000 || dst.bitsPerSample != 32 || dst.cbSize != 22 {
		t.Fatalf("header fields not copied: %+v", dst)
	}
}

func TestWASAPISDKGUIDFieldsAreLiteral(t *testing.T) {
	cases := []struct {
		name string
		got  comGUID
		want comGUID
	}{
		{"IID_IAudioClient", iidIAudioClient, comGUID{0x1CB9AD4C, 0xDBFA, 0x4C32, [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}},
		{"IID_IAudioCaptureClient", iidIAudioCaptureClient, comGUID{0xC8ADBD64, 0xE71E, 0x48A0, [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}},
		{"IID_IActivateAudioInterfaceCompletionHandler", iidIActivateAudioInterfaceCompletionHandler, comGUID{0x41D949AB, 0x9862, 0x444A, [8]byte{0x80, 0xF6, 0xC2, 0x61, 0x33, 0x4D, 0xA5, 0xEB}}},
		{"IID_IAgileObject", iidIAgileObject, comGUID{0x94EA2B94, 0xE9CC, 0x49E0, [8]byte{0xC0, 0xFF, 0xEE, 0x64, 0xCA, 0x8F, 0x5B, 0x90}}},
		{"KSDATAFORMAT_SUBTYPE_PCM", subtypePCM, comGUID{1, 0, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}},
		{"KSDATAFORMAT_SUBTYPE_IEEE_FLOAT", subtypeFloat, comGUID{3, 0, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %+v, want the SDK literal %+v", c.name, c.got, c.want)
		}
	}
	if waveFormatPCM != 1 || waveFormatFloat != 3 || waveFormatTagExtensible != 0xFFFE || waveFormatExtensibleSize != 22 {
		t.Errorf("wave tags: pcm=%d float=%d extensible=%#x extSize=%d", waveFormatPCM, waveFormatFloat, waveFormatTagExtensible, waveFormatExtensibleSize)
	}
}

func TestFormatFromWaveRejectionReturnsZeros(t *testing.T) {
	wf := extensible(waveFormatTagExtensible, 2, 48000, 12, 22, subtypePCM)
	format, channels, rate, err := formatFromWave(&wf)
	if !errors.Is(err, ErrFormatNotSupported) {
		t.Fatalf("bits 12 error = %v, want ErrFormatNotSupported", err)
	}
	if format != 0 || channels != 0 || rate != 0 {
		t.Fatalf("a rejected format returned (%d, %d, %d), want zeros", format, channels, rate)
	}
}

// TestFormatFromWavePlainPCMWithFloatSubGUID: the sub-format GUID is only
// consulted for an extensible tag, so a plain PCM header carrying a stray
// float GUID still types by its bit depth.
func TestFormatFromWavePlainPCMWithFloatSubGUID(t *testing.T) {
	wf := waveFormatExtensible{formatTag: waveFormatPCM, channels: 1, samplesPerSec: 48000, bitsPerSample: 32, subFormat: subtypeFloat}
	format, _, _, err := formatFromWave(&wf)
	if err != nil || format != FormatS32 {
		t.Fatalf("plain PCM 32 with a stray float sub-GUID = (%d, %v), want s32", format, err)
	}
}

func TestCopyMixFormatCarriesByteRates(t *testing.T) {
	var raw [40]byte
	src := (*waveFormatEx)(unsafe.Pointer(&raw[0]))
	src.formatTag = waveFormatPCM
	src.channels = 2
	src.samplesPerSec = 48000
	src.avgBytesPerSec = 192000
	src.blockAlign = 4
	src.bitsPerSample = 16
	src.cbSize = 0
	var dst waveFormatExtensible
	copyMixFormat(&dst, src)
	if dst.avgBytesPerSec != 192000 || dst.blockAlign != 4 {
		t.Fatalf("header copy = %+v, want avgBytesPerSec 192000 blockAlign 4", dst)
	}
}
