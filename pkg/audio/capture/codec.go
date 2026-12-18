package capture

// Codec: miniaudio's ma_data_converter for the one shape every capture
// backend needs, native device format -> 16 kHz mono s16 (miniaudio.h
// 0.11.26, 56099-57130). The device hands whatever format, channel count and
// rate it runs natively (the WASAPI mix format, the CoreAudio stream, the
// ALSA hardware geometry) and this turns it into the frames the pool hands
// upward, identically on every OS. The execution paths and their order are
// miniaudio's channels_first family: pre-format conversion to s16, then
// channel conversion to mono, then resampling. The C's stack-buffer chunking
// of ma_data_converter_process_pcm_frames is not ported: the resampler is
// stateful across calls and consumes whole input frames, so the output does
// not depend on the chunk boundaries (verified byte-identical against the C).

import (
	"encoding/binary"
	"fmt"
	"math"
)

// outRate is the rate every stream delivers.
const outRate = 16000

// FormatType keeps audiogo's / miniaudio's ma_format values (U8=1..F32=5).
type FormatType uint32

const (
	FormatU8 FormatType = iota + 1
	FormatS16
	FormatS24
	FormatS32
	FormatF32
)

// SampleSizeInBytes is miniaudio's ma_get_bytes_per_sample; 0 for an unknown
// format (audiogo's miniaudio.go).
func SampleSizeInBytes(f FormatType) int {
	switch f {
	case FormatU8:
		return 1
	case FormatS16:
		return 2
	case FormatS24:
		return 3
	case FormatS32, FormatF32:
		return 4
	default:
		return 0
	}
}

func formatName(f FormatType) string {
	switch f {
	case FormatU8:
		return "u8"
	case FormatS16:
		return "s16"
	case FormatS24:
		return "s24"
	case FormatS32:
		return "s32"
	case FormatF32:
		return "f32"
	default:
		return fmt.Sprintf("format(%d)", uint32(f))
	}
}

// codecPath is ma_data_converter_execution_path (miniaudio.h 5618-5626).
// resample_first never applies: it needs channelsIn < channelsOut and the
// output is always mono.
type codecPath int

const (
	pathPassthrough codecPath = iota
	pathFormatOnly
	pathChannelsOnly
	pathResampleOnly
	pathChannelsFirst
)

type codec struct {
	format   FormatType
	channels uint32
	rate     uint32
	path     codecPath
	rs       *linearResampler
	// scratch holds the decoded s16 frames of one packet (all channels, then
	// the mono mixdown in place); rsOut holds the resampler's output. Both
	// are reused across calls so the audio thread does not allocate.
	scratch []int16
	rsOut   []int16
}

// newCodec is ma_data_converter_init_preallocated (miniaudio.h 56281-56412)
// for formatOut = s16, channelsOut = 1, sampleRateOut = 16000, dither none.
func newCodec(format FormatType, channels, rate uint32) (*codec, error) {
	if SampleSizeInBytes(format) == 0 {
		return nil, fmt.Errorf("%w: codec: format %d", ErrFormatNotSupported, uint32(format))
	}
	if channels == 0 {
		return nil, fmt.Errorf("%w: codec: channels 0", ErrFormatNotSupported)
	}
	if rate == 0 {
		return nil, fmt.Errorf("%w: codec: sample rate 0", ErrFormatNotSupported)
	}
	c := &codec{format: format, channels: channels, rate: rate}
	// hasChannelConverter is channelsIn != channelsOut (a NULL channel map
	// with equal counts is a passthrough); hasResampler is rate != outRate;
	// the mid format is s16 because formatOut is s16 (56147-56170).
	switch {
	case format == FormatS16 && channels == 1 && rate == outRate:
		c.path = pathPassthrough
	case channels == 1 && rate == outRate:
		c.path = pathFormatOnly
	case rate == outRate:
		c.path = pathChannelsOnly
	case channels == 1:
		c.path = pathResampleOnly
	default:
		c.path = pathChannelsFirst
	}
	if rate != outRate {
		rs, err := newLinearResampler(rate, outRate, resamplerLPFOrder)
		if err != nil {
			return nil, err
		}
		c.rs = rs
	}
	return c, nil
}

// reset starts a new run from the resampler's init state. miniaudio does not
// reset on a device restart; the difference is confined to the first two
// output frames of a hold.
func (c *codec) reset() {
	if c.rs != nil {
		c.rs.reset()
	}
}

// convert appends the 16 kHz mono s16le frames of in to dst. in is consumed
// in whole frames of the codec's input format; a partial trailing frame is
// dropped (a packet boundary that splits a frame is not a frame).
func (c *codec) convert(dst, in []byte) []byte {
	frameBytes := SampleSizeInBytes(c.format) * int(c.channels)
	frames := len(in) / frameBytes
	switch c.path {
	case pathPassthrough:
		return append(dst, in[:frames*frameBytes]...)
	case pathFormatOnly:
		buf := c.decode(in, frames)
		return appendS16LE(dst, buf)
	case pathChannelsOnly:
		buf := c.decode(in, frames)
		return appendS16LE(dst, c.mixMono(buf, frames))
	case pathResampleOnly:
		buf := c.decode(in, frames)
		return c.appendResampled(dst, buf)
	case pathChannelsFirst:
		buf := c.decode(in, frames)
		return c.appendResampled(dst, c.mixMono(buf, frames))
	}
	return dst // every codecPath returns above
}

// describe names the conversion for the `capture: open cold` event line.
func (c *codec) describe() string {
	if c.path == pathPassthrough {
		return fmt.Sprintf("%dHz %dch %s -> passthrough", c.rate, c.channels, formatName(c.format))
	}
	return fmt.Sprintf("%dHz %dch %s -> %dHz 1ch s16", c.rate, c.channels, formatName(c.format), outRate)
}

// decode is the pre-format conversion ma_convert_pcm_frames_format with
// dither none (miniaudio.h 45293-46672): every sample of every frame to s16.
func (c *codec) decode(in []byte, frames int) []int16 {
	n := frames * int(c.channels)
	if cap(c.scratch) < n {
		c.scratch = make([]int16, n)
	}
	buf := c.scratch[:n]
	size := SampleSizeInBytes(c.format)
	for i := range n {
		s := in[i*size:]
		switch c.format {
		case FormatS16:
			buf[i] = int16(binary.LittleEndian.Uint16(s))
		case FormatF32:
			x := math.Float32frombits(binary.LittleEndian.Uint32(s))
			if x < -1 {
				x = -1
			} else if x > 1 {
				x = 1
			}
			buf[i] = int16(x * 32767.0)
		case FormatS32:
			buf[i] = int16(int32(binary.LittleEndian.Uint32(s)) >> 16)
		case FormatS24:
			buf[i] = int16(binary.LittleEndian.Uint16(s[1:]))
		case FormatU8:
			buf[i] = int16((int16(s[0]) - 128) << 8)
		}
	}
	return buf
}

// mixMono is the channel converter's mono_out path for s16 (miniaudio.h
// 55875-55888): an int32 sum over the input channels divided by channelsIn
// with C's truncating division; the result is written over the input frames.
//
// Deliberate divergence: the C divides by channelsIn, a ma_uint32, so the
// int32 sum turns unsigned first. A negative sum then comes back as the
// floor of the quotient for power-of-two channel counts (one LSB below Go's
// truncation on odd sums: -3/2 is -2 there, -1 here) and as garbage for the
// rest (3 channels: 20753 for -3277/3). Go divides signed on purpose: the
// production stereo mixdown differs only on that LSB, and the alternative
// for three or more channels is nonsense. TestMixMonoSignedAverage pins the
// 3-channel case.
func (c *codec) mixMono(buf []int16, frames int) []int16 {
	ch := int(c.channels)
	for i := range frames {
		var sum int32
		for c := range ch {
			sum += int32(buf[i*ch+c])
		}
		buf[i] = int16(sum / int32(ch))
	}
	return buf[:frames]
}

// appendResampled runs the resampler over buf and appends the s16le output.
func (c *codec) appendResampled(dst []byte, buf []int16) []byte {
	// One output frame per out/in input frames, plus the frame the
	// inTimeInt = 1 start and a fractional carry can add.
	maxOut := len(buf)*int(c.rs.out)/int(c.rs.in) + 2
	if cap(c.rsOut) < maxOut {
		c.rsOut = make([]int16, maxOut)
	}
	out := c.rsOut[:maxOut]
	_, n := c.rs.process(buf, out)
	return appendS16LE(dst, out[:n])
}

func appendS16LE(dst []byte, s []int16) []byte {
	for _, v := range s {
		dst = binary.LittleEndian.AppendUint16(dst, uint16(v))
	}
	return dst
}

// outFrames is the frame count every stream hands sink.process: two bytes
// per frame of 16 kHz mono s16.
func outFrames(b []byte) uint32 { return uint32(len(b) / 2) }
