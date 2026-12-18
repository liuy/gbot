package capture

// CoreAudio pure-code tests (audiogo's backend_coreaudio_darwin_test.go, the
// ones that survive the capture-only port): the struct layouts the
// AudioToolbox ABI and the assembly callback depend on, the stream format
// builder, and the AudioBufferList reader.

import (
	"encoding/binary"
	"errors"
	"testing"
	"unsafe"
)

func TestCoreAudioLayout(t *testing.T) {
	var r queueRing
	if unsafe.Offsetof(r.sem) != 0 || unsafe.Offsetof(r.head) != 8 || unsafe.Offsetof(r.bufs) != 16 || len(r.bufs) != 64 {
		t.Fatalf("queueRing layout %d/%d/%d/%d no longer matches sys_darwin_*.s", unsafe.Offsetof(r.sem), unsafe.Offsetof(r.head), unsafe.Offsetof(r.bufs), len(r.bufs))
	}
	if unsafe.Sizeof(audioStreamBasicDescription{}) != 40 || unsafe.Sizeof(propertyAddress{}) != 12 || unsafe.Sizeof(audioValueRange{}) != 16 {
		t.Fatalf("Core Audio struct sizes: %d %d %d", unsafe.Sizeof(audioStreamBasicDescription{}), unsafe.Sizeof(propertyAddress{}), unsafe.Sizeof(audioValueRange{}))
	}
	// Field offsets the C ABI reads: AudioObjectPropertyAddress is three
	// UInt32s, AudioValueRange two Float64s, AudioStreamBasicDescription ends
	// in a reserved UInt32 at 36.
	addr := propertyAddress{selector: selName, scope: scopeGlobal, element: 7}
	if addr.selector != selName || addr.scope != scopeGlobal || addr.element != 7 {
		t.Fatalf("propertyAddress fields do not round-trip: %+v", addr)
	}
	if unsafe.Offsetof(addr.selector) != 0 || unsafe.Offsetof(addr.scope) != 4 || unsafe.Offsetof(addr.element) != 8 {
		t.Fatalf("propertyAddress offsets: %d %d %d", unsafe.Offsetof(addr.selector), unsafe.Offsetof(addr.scope), unsafe.Offsetof(addr.element))
	}
	vr := audioValueRange{min: 44100, max: 96000}
	if unsafe.Offsetof(vr.min) != 0 || unsafe.Offsetof(vr.max) != 8 || vr.max-vr.min != 51900 {
		t.Fatalf("audioValueRange offsets: %d %d", unsafe.Offsetof(vr.min), unsafe.Offsetof(vr.max))
	}
	var desc audioStreamBasicDescription
	if unsafe.Offsetof(desc.reserved) != 36 {
		t.Fatalf("audioStreamBasicDescription.reserved offset = %d, want 36", unsafe.Offsetof(desc.reserved))
	}
	var b audioQueueBuffer
	if unsafe.Offsetof(b.data) != 8 || unsafe.Offsetof(b.size) != 16 {
		t.Fatalf("AudioQueueBuffer layout: data@%d size@%d", unsafe.Offsetof(b.data), unsafe.Offsetof(b.size))
	}
}

func TestStreamFormat(t *testing.T) {
	f, err := streamFormat(FormatS16, 2, 44100)
	if err != nil || f.formatFlags != formatFlagSigned|formatFlagPacked || f.bytesPerFrame != 4 || f.bitsPerChannel != 16 || f.sampleRate != 44100 || f.bytesPerPacket != 4 || f.framesPerPacket != 1 || f.channelsPerFrame != 2 || f.formatID != formatLinearPCM || f.reserved != 0 {
		t.Fatalf("s16: %+v %v", f, err)
	}
	if f, _ := streamFormat(FormatF32, 1, 48000); f.formatFlags&formatFlagFloat == 0 || f.bytesPerFrame != 4 || f.formatFlags&formatFlagSigned != 0 {
		t.Fatalf("f32: %+v", f)
	}
	if f, _ := streamFormat(FormatS24, 1, 48000); f.bytesPerFrame != 3 || f.bitsPerChannel != 24 {
		t.Fatalf("s24: %+v", f)
	}
	if f, _ := streamFormat(FormatU8, 1, 48000); f.bytesPerFrame != 1 || f.formatFlags != formatFlagPacked {
		t.Fatalf("u8: %+v", f)
	}
	if _, err := streamFormat(FormatType(0), 1, 48000); !errors.Is(err, ErrFormatNotSupported) {
		t.Fatalf("unknown format: %v", err)
	}
}

func TestCoreAudioSelectors(t *testing.T) {
	// The fourCC selectors and scopes the HAL property reads name
	// (kAudioHardwarePropertyDefaultInputDevice, kAudioDevicePropertyStreams,
	// kAudioDevicePropertyNominalSampleRate, kAudioObjectPropertyScopeGlobal
	// / Input), plus the queue's 'fmt?' error and the lpcm format ID.
	if fourCC("lnam") != selName || fourCC("dIn ") != selDefaultInput || fourCC("slay") != selStreamConfig || fourCC("nsrt") != selNominalRate ||
		fourCC("glob") != scopeGlobal || fourCC("inpt") != scopeInput || fourCC("lpcm") != formatLinearPCM ||
		fourCC("fmt?") != uint32(errUnsupportedFmt) {
		t.Fatalf("selectors: selName=%#x selDefaultInput=%#x selStreamConfig=%#x selNominalRate=%#x scopeGlobal=%#x scopeInput=%#x errUnsupportedFmt=%d",
			selName, selDefaultInput, selStreamConfig, selNominalRate, scopeGlobal, scopeInput, errUnsupportedFmt)
	}
	if selName != 0x6c6e616d || selDefaultInput != 0x64496e20 || coreAudioFormat != FormatF32 || systemObject != 1 || formatFlagFloat != 1 || formatFlagSigned != 4 || formatFlagPacked != 8 {
		t.Fatalf("selName=%#x selDefaultInput=%#x coreAudioFormat=%d systemObject=%d flags %d/%d/%d",
			selName, selDefaultInput, coreAudioFormat, systemObject, formatFlagFloat, formatFlagSigned, formatFlagPacked)
	}
}

// TestCptr: a C address round-trips to the Go pointer it names.
func TestCptr(t *testing.T) {
	var buf audioQueueBuffer
	buf.size = 42
	if got := (*audioQueueBuffer)(cptr(uintptr(unsafe.Pointer(&buf)))); got != &buf || got.size != 42 {
		t.Fatalf("cptr = %p, want %p", got, &buf)
	}
}

func TestParseBufferListChannels(t *testing.T) {
	b := make([]byte, 8+2*16)
	*(*uint32)(unsafe.Pointer(&b[0])) = 2
	*(*uint32)(unsafe.Pointer(&b[8])) = 2
	*(*uint32)(unsafe.Pointer(&b[24])) = 6
	if got := parseBufferListChannels(b); got != 8 {
		t.Fatalf("channels = %d, want 8", got)
	}
	if parseBufferListChannels(b[:2]) != 0 || parseBufferListChannels(b[:24]) != 2 || parseBufferListChannels(nil) != 0 {
		t.Fatal("short buffer lists")
	}
	// A count larger than the buffer holds sums only the buffers present.
	binary.LittleEndian.PutUint32(b[0:], 5)
	if got := parseBufferListChannels(b); got != 8 {
		t.Fatalf("channels with an over-count = %d, want 8", got)
	}
}

func TestCoreAudioRingAndFlagLiterals(t *testing.T) {
	if systemObject != 1 || queueRingSize != 64 || maxQueueBuffers != 16 {
		t.Fatalf("ring constants: systemObject=%d queueRingSize=%d maxQueueBuffers=%d", systemObject, queueRingSize, maxQueueBuffers)
	}
	if f, err := streamFormat(FormatS16, 1, 16000); err != nil || f.formatFlags != 12 {
		t.Fatalf("s16 flags = %d (%v), want packed|signed = 12", f.formatFlags, err)
	}
	if f, _ := streamFormat(FormatF32, 1, 48000); f.formatFlags != 9 {
		t.Fatalf("f32 flags = %d, want packed|float = 9", f.formatFlags)
	}
	if f, _ := streamFormat(FormatU8, 1, 48000); f.formatFlags != 8 {
		t.Fatalf("u8 flags = %d, want packed = 8", f.formatFlags)
	}
}

// TestParseBufferListBoundaries probes the exact byte counts the reader
// branches on: 3 bytes must not touch the count word, 11 must stop before the
// first channel word, 12 must read it.
func TestParseBufferListBoundaries(t *testing.T) {
	cases := []struct {
		name   string
		bufLen int
		count  uint32
		ch     uint32
		want   uint32
	}{
		{"too short for the count", 3, 1, 0, 0},
		{"too short for channel 0", 11, 1, 0, 0},
		{"exactly one channel word", 12, 1, 5, 5},
		{"one channel, room to spare", 16, 1, 7, 7},
	}
	for _, tc := range cases {
		b := make([]byte, tc.bufLen)
		*(*uint32)(unsafe.Pointer(&b[0])) = tc.count
		if tc.bufLen >= 12 {
			*(*uint32)(unsafe.Pointer(&b[8])) = tc.ch
		}
		if got := parseBufferListChannels(b); got != tc.want {
			t.Errorf("%s (len %d, count %d): channels = %d, want %d", tc.name, tc.bufLen, tc.count, got, tc.want)
		}
	}
}
