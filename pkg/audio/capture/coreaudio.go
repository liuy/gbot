package capture

import (
	"encoding/binary"
	"unsafe"
)

// CoreAudio declarations that need no macOS build: the fourCC selectors, the
// struct mirrors whose layouts the AudioToolbox ABI and the assembly callback
// depend on, the stream-format builder and the AudioBufferList reader.

func fourCC(s string) uint32 { return binary.BigEndian.Uint32([]byte(s)) }

var (
	selDefaultInput   = fourCC("dIn ")
	selName           = fourCC("lnam")
	selStreamConfig   = fourCC("slay")
	selNominalRate    = fourCC("nsrt")
	scopeGlobal       = fourCC("glob")
	scopeInput        = fourCC("inpt")
	formatLinearPCM   = fourCC("lpcm")
	errUnsupportedFmt = int32(fourCC("fmt?"))
)

const (
	systemObject     = 1
	formatFlagFloat  = 1 << 0
	formatFlagSigned = 1 << 2
	formatFlagPacked = 1 << 3
	// coreAudioFormat is the format the queues run natively: float32, which
	// every macOS input device delivers through AudioQueue.
	coreAudioFormat = FormatF32
)

// queueRing is shared with queueCallback in sys_darwin_*.s; the offsets are
// fixed there. Only one Audio Queue writes a ring, and a queue never owns
// more than maxQueueBuffers buffers, so the ring cannot overflow.
type queueRing struct {
	sem  uintptr // offset 0
	head uint32  // offset 8
	_    uint32
	bufs [queueRingSize]uintptr // offset 16
}

const (
	queueRingSize   = 64 // must match the mask in assembly
	maxQueueBuffers = 16
)

// audioQueueBuffer mirrors AudioQueueBuffer.
type audioQueueBuffer struct {
	capacity        uint32
	data            unsafe.Pointer
	size            uint32
	userData        unsafe.Pointer
	packetDescCap   uint32
	packetDescs     unsafe.Pointer
	packetDescCount uint32
}

// audioStreamBasicDescription mirrors AudioStreamBasicDescription.
type audioStreamBasicDescription struct {
	sampleRate       float64
	formatID         uint32
	formatFlags      uint32
	bytesPerPacket   uint32
	framesPerPacket  uint32
	bytesPerFrame    uint32
	channelsPerFrame uint32
	bitsPerChannel   uint32
	reserved         uint32
}

// propertyAddress mirrors AudioObjectPropertyAddress.
type propertyAddress struct {
	selector, scope, element uint32
}

// audioValueRange mirrors AudioValueRange.
type audioValueRange struct {
	min, max float64
}

// cptr converts a C address to a pointer. C memory is not managed by Go.
func cptr(p uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&p))
}

// streamFormat describes a packed linear PCM format for an Audio Queue.
func streamFormat(format FormatType, channels, rate uint32) (audioStreamBasicDescription, error) {
	size := uint32(SampleSizeInBytes(format))
	var flags uint32 = formatFlagPacked
	switch format {
	case FormatU8:
	case FormatS16, FormatS24, FormatS32:
		flags |= formatFlagSigned
	case FormatF32:
		flags |= formatFlagFloat
	default:
		return audioStreamBasicDescription{}, ErrFormatNotSupported
	}
	return audioStreamBasicDescription{
		sampleRate:       float64(rate),
		formatID:         formatLinearPCM,
		formatFlags:      flags,
		bytesPerPacket:   size * channels,
		framesPerPacket:  1,
		bytesPerFrame:    size * channels,
		channelsPerFrame: channels,
		bitsPerChannel:   size * 8,
	}, nil
}

// parseBufferListChannels reads an AudioBufferList: UInt32 count, then
// 16-byte AudioBuffers (channels, byte size, data pointer) at offset 8.
func parseBufferListChannels(b []byte) uint32 {
	if len(b) < 4 {
		return 0
	}
	var channels uint32
	n := binary.NativeEndian.Uint32(b)
	for i := range n {
		off := 8 + int(i)*16
		if off+4 > len(b) {
			break
		}
		channels += binary.NativeEndian.Uint32(b[off:])
	}
	return channels
}
