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
	if unsafe.Sizeof(propVariant{}) != 24 || unsafe.Offsetof(propVariant{}.val) != 8 || unsafe.Sizeof(comGUID{}) != 16 || unsafe.Sizeof(propertyKey{}) != 20 {
		t.Fatalf("propvariant %d (val@%d), guid %d, propertyKey %d",
			unsafe.Sizeof(propVariant{}), unsafe.Offsetof(propVariant{}.val), unsafe.Sizeof(comGUID{}), unsafe.Sizeof(propertyKey{}))
	}
}

func TestWASAPITableIndices(t *testing.T) {
	cases := []struct {
		name string
		got  int
		want int
	}{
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
		{"mGetDefaultAudioEndpoint", mGetDefaultAudioEndpoint, 4},
		{"mDevActivate", mDevActivate, 3},
		{"mDevOpenPropertyStore", mDevOpenPropertyStore, 4},
		{"mPropGetValue", mPropGetValue, 5},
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
	if bufferFlagsSilent != 0x2 || eCapture != 1 || eConsole != 0 || clsctxAll != 0x17 {
		t.Fatalf("bufferFlagsSilent=%#x eCapture=%d eConsole=%d clsctxAll=%#x", bufferFlagsSilent, eCapture, eConsole, clsctxAll)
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
		"CLSID_MMDeviceEnumerator":        clsidMMDeviceEnumerator,
		"IID_IMMDeviceEnumerator":         iidIMMDeviceEnumerator,
		"IID_IAudioClient":                iidIAudioClient,
		"IID_IAudioCaptureClient":         iidIAudioCaptureClient,
		"KSDATAFORMAT_SUBTYPE_PCM":        subtypePCM,
		"KSDATAFORMAT_SUBTYPE_IEEE_FLOAT": subtypeFloat,
	}
	wantData1 := map[string]uint32{
		"CLSID_MMDeviceEnumerator": 0xBCDE0395, "IID_IMMDeviceEnumerator": 0xA95664D2,
		"IID_IAudioClient": 0x1CB9AD4C, "IID_IAudioCaptureClient": 0xC8ADBD64,
		"KSDATAFORMAT_SUBTYPE_PCM": 1, "KSDATAFORMAT_SUBTYPE_IEEE_FLOAT": 3,
	}
	wantData4 := map[string][8]byte{
		"CLSID_MMDeviceEnumerator":        {0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E},
		"IID_IMMDeviceEnumerator":         {0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6},
		"IID_IAudioClient":                {0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2},
		"IID_IAudioCaptureClient":         {0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17},
		"KSDATAFORMAT_SUBTYPE_PCM":        {0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71},
		"KSDATAFORMAT_SUBTYPE_IEEE_FLOAT": {0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71},
	}
	for name, g := range guids {
		if g.data1 != wantData1[name] || g.data4 != wantData4[name] {
			t.Errorf("%s = %+v, want data1 %#x data4 %v", name, g, wantData1[name], wantData4[name])
		}
	}
	if g := subtypePCM; g.data2 != 0 || g.data3 != 0x0010 {
		t.Fatalf("subtype PCM = %+v", g)
	}
	// PKEY_Device_FriendlyName = {A45C254E-DF1C-4EFD-8020-67D146A850E0}, 14.
	if pkeyFriendlyName.fmtid.data1 != 0xA45C254E || pkeyFriendlyName.fmtid.data2 != 0xDF1C || pkeyFriendlyName.fmtid.data3 != 0x4EFD || pkeyFriendlyName.pid != 14 {
		t.Fatalf("PKEY_Device_FriendlyName = %+v", pkeyFriendlyName)
	}
	// int64: the two 32-bit constants overflow int on a 32-bit test build.
	if vtLPWSTR != 31 || waitFailed != 0xFFFFFFFF || hrChanged != 0x80010106 || hnsPerSec != 10_000_000 {
		t.Fatalf("vtLPWSTR=%d waitFailed=%#x hrChanged=%#x hnsPerSec=%d", vtLPWSTR, int64(waitFailed), int64(hrChanged), hnsPerSec)
	}
	var pv propVariant
	pv.vt = vtLPWSTR
	if pv.vt != vtLPWSTR {
		t.Fatal("propVariant.vt does not round-trip")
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
		{"CLSID_MMDeviceEnumerator", clsidMMDeviceEnumerator, comGUID{0xBCDE0395, 0xE52F, 0x467C, [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}},
		{"IID_IMMDeviceEnumerator", iidIMMDeviceEnumerator, comGUID{0xA95664D2, 0x9614, 0x4F35, [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}},
		{"IID_IAudioClient", iidIAudioClient, comGUID{0x1CB9AD4C, 0xDBFA, 0x4C32, [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}},
		{"IID_IAudioCaptureClient", iidIAudioCaptureClient, comGUID{0xC8ADBD64, 0xE71E, 0x48A0, [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}},
		{"KSDATAFORMAT_SUBTYPE_PCM", subtypePCM, comGUID{1, 0, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}},
		{"KSDATAFORMAT_SUBTYPE_IEEE_FLOAT", subtypeFloat, comGUID{3, 0, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %+v, want the SDK literal %+v", c.name, c.got, c.want)
		}
	}
	if pkeyFriendlyName != (propertyKey{comGUID{0xA45C254E, 0xDF1C, 0x4EFD, [8]byte{0x80, 0x20, 0x67, 0xD1, 0x46, 0xA8, 0x50, 0xE0}}, 14}) {
		t.Errorf("PKEY_Device_FriendlyName = %+v, want the SDK literal", pkeyFriendlyName)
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
