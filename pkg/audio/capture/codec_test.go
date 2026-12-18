package capture

// The codec is judged byte-exact against goldens produced by miniaudio's own
// ma_data_converter (testdata/golden, see golden_gen.c): a wrong coefficient,
// shift, rounding mode or section order fails here. The remaining tests pin
// the constructor contract, the execution-path selection and the two
// frame-count rules every stream relies on.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const goldenDir = "testdata/golden"

// goldenCase mirrors one row of golden_gen.c's case table. order is the
// lpfOrder the generator ran with; it equals the codec's default except for
// the odd-order case, whose resampler the test swaps in.
type goldenCase struct {
	name           string
	format         FormatType
	channels, rate uint32
	path           codecPath
	order          int
}

var goldenCases = []goldenCase{
	{"f32_stereo_48k_dc", FormatF32, 2, 48000, pathChannelsFirst, resamplerLPFOrder},
	{"f32_stereo_48k_sine1k", FormatF32, 2, 48000, pathChannelsFirst, resamplerLPFOrder},
	{"f32_mono_44k1_sine1k", FormatF32, 1, 44100, pathResampleOnly, resamplerLPFOrder},
	{"f32_mono_48k_impulse7", FormatF32, 1, 48000, pathResampleOnly, resamplerLPFOrder},
	{"f32_stereo_48k_antisym", FormatF32, 2, 48000, pathChannelsFirst, resamplerLPFOrder},
	{"s16_stereo_48k_dc", FormatS16, 2, 48000, pathChannelsFirst, resamplerLPFOrder},
	{"s24_mono_48k_dc", FormatS24, 1, 48000, pathResampleOnly, resamplerLPFOrder},
	{"s32_mono_48k_dc", FormatS32, 1, 48000, pathResampleOnly, resamplerLPFOrder},
	{"u8_mono_48k_dc", FormatU8, 1, 48000, pathResampleOnly, resamplerLPFOrder},
	{"f32_mono_16k_sine1k", FormatF32, 1, 16000, pathFormatOnly, resamplerLPFOrder},
	{"s16_mono_16k_dc", FormatS16, 1, 16000, pathPassthrough, resamplerLPFOrder},
	{"f32_stereo_16k_dc", FormatF32, 2, 16000, pathChannelsOnly, resamplerLPFOrder},
	{"f32_mono_8k_sine1k", FormatF32, 1, 8000, pathResampleOnly, resamplerLPFOrder},
	{"f32_mono_48k_dc_lpf1", FormatF32, 1, 48000, pathResampleOnly, 1},
	{"f32_mono_48k_dc_lpf3", FormatF32, 1, 48000, pathResampleOnly, 3},
}

func goldenCodec(t *testing.T, tc goldenCase) (*codec, []byte, []byte) {
	t.Helper()
	in, err := os.ReadFile(filepath.Join(goldenDir, tc.name+".in"))
	if err != nil {
		t.Fatalf("read .in: %v", err)
	}
	want, err := os.ReadFile(filepath.Join(goldenDir, tc.name+".out"))
	if err != nil {
		t.Fatalf("read .out: %v", err)
	}
	c, err := newCodec(tc.format, tc.channels, tc.rate)
	if err != nil {
		t.Fatalf("newCodec(%d, %d, %d): %v", tc.format, tc.channels, tc.rate, err)
	}
	if tc.order != resamplerLPFOrder {
		c.rs, err = newLinearResampler(tc.rate, outRate, tc.order)
		if err != nil {
			t.Fatalf("newLinearResampler(order %d): %v", tc.order, err)
		}
	}
	return c, in, want
}

// firstDiff returns the index of the first differing s16 sample, or -1.
func firstDiff(a, b []byte) int {
	n := min(len(a), len(b)) / 2
	for i := range n {
		if binary.LittleEndian.Uint16(a[i*2:]) != binary.LittleEndian.Uint16(b[i*2:]) {
			return i
		}
	}
	return -1
}

func samples(b []byte, n int) []int16 {
	out := make([]int16, 0, min(n, len(b)/2))
	for i := 0; i < n && i*2+1 < len(b); i++ {
		out = append(out, int16(binary.LittleEndian.Uint16(b[i*2:])))
	}
	return out
}

func TestCodecGolden(t *testing.T) {
	for _, tc := range goldenCases {
		t.Run(tc.name, func(t *testing.T) {
			c, in, want := goldenCodec(t, tc)
			got := c.convert(nil, in)
			if !bytes.Equal(got, want) {
				i := firstDiff(got, want)
				t.Fatalf("%s: output differs from the C golden (got %d samples, want %d, first diff at %d)\n got  %v\n want %v",
					tc.name, len(got)/2, len(want)/2, i, samples(got, 16), samples(want, 16))
			}
		})
	}
}

// TestCodecGoldenChunked pins the one thing the dropped stack-buffer chunking
// relies on: the output does not depend on how the input is split into
// packets, because the resampler state carries across calls. A resampler
// re-created per packet restarts from x0 = 0 and shows it in the first sample
// of every packet.
func TestCodecGoldenChunked(t *testing.T) {
	cases := []struct {
		name   string
		frames int
	}{
		{"f32_stereo_48k_sine1k", 160},
		{"f32_mono_44k1_sine1k", 147},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var g goldenCase
			for _, c := range goldenCases {
				if c.name == tc.name {
					g = c
				}
			}
			c, in, want := goldenCodec(t, g)
			packet := tc.frames * SampleSizeInBytes(g.format) * int(g.channels)
			var got []byte
			for offset := 0; offset < len(in); offset += packet {
				got = c.convert(got, in[offset:min(offset+packet, len(in))])
			}
			if !bytes.Equal(got, want) {
				i := firstDiff(got, want)
				t.Fatalf("chunked output differs (got %d samples, want %d, first diff at %d)", len(got)/2, len(want)/2, i)
			}
		})
	}
}

func TestNewCodecRejects(t *testing.T) {
	cases := []struct {
		format         FormatType
		channels, rate uint32
		want           string
	}{
		{FormatType(0), 1, 48000, "capture: format not supported: codec: format 0"},
		{FormatType(9), 1, 48000, "capture: format not supported: codec: format 9"},
		{FormatF32, 0, 48000, "capture: format not supported: codec: channels 0"},
		{FormatF32, 1, 0, "capture: format not supported: codec: sample rate 0"},
	}
	for _, tc := range cases {
		c, err := newCodec(tc.format, tc.channels, tc.rate)
		if !errors.Is(err, ErrFormatNotSupported) {
			t.Fatalf("newCodec(%d, %d, %d) error = %v, want ErrFormatNotSupported", tc.format, tc.channels, tc.rate, err)
		}
		if err.Error() != tc.want {
			t.Fatalf("newCodec(%d, %d, %d) error = %q, want %q", tc.format, tc.channels, tc.rate, err, tc.want)
		}
		if c != nil {
			t.Fatal("a rejected codec was returned")
		}
	}
}

// TestCodecPaths pins ma_data_converter's execution-path selection
// (miniaudio.h 56379-56409) against the path the C reported for each golden.
func TestCodecPaths(t *testing.T) {
	for _, tc := range goldenCases {
		c, err := newCodec(tc.format, tc.channels, tc.rate)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if c.path != tc.path {
			t.Fatalf("%s: path = %d, want %d", tc.name, c.path, tc.path)
		}
		hasResampler := c.rs != nil
		if want := tc.rate != outRate; hasResampler != want {
			t.Fatalf("%s: resampler present = %v, want %v", tc.name, hasResampler, want)
		}
	}
}

func TestCodecDescribe(t *testing.T) {
	cases := []struct {
		format         FormatType
		channels, rate uint32
		want           string
	}{
		{FormatF32, 2, 48000, "48000Hz 2ch f32 -> 16000Hz 1ch s16"},
		{FormatS16, 1, 16000, "16000Hz 1ch s16 -> passthrough"},
		{FormatS24, 1, 44100, "44100Hz 1ch s24 -> 16000Hz 1ch s16"},
		{FormatS32, 8, 96000, "96000Hz 8ch s32 -> 16000Hz 1ch s16"},
		{FormatU8, 1, 8000, "8000Hz 1ch u8 -> 16000Hz 1ch s16"},
		{FormatF32, 2, 16000, "16000Hz 2ch f32 -> 16000Hz 1ch s16"},
	}
	for _, tc := range cases {
		c, err := newCodec(tc.format, tc.channels, tc.rate)
		if err != nil {
			t.Fatalf("newCodec(%d, %d, %d): %v", tc.format, tc.channels, tc.rate, err)
		}
		if got := c.describe(); got != tc.want {
			t.Fatalf("describe(%d, %d, %d) = %q, want %q", tc.format, tc.channels, tc.rate, got, tc.want)
		}
	}
}

func TestResamplerRejectsOrder(t *testing.T) {
	if _, err := newLinearResampler(48000, 16000, maxFilterOrder+1); !errors.Is(err, ErrFormatNotSupported) {
		t.Fatalf("order %d error = %v, want ErrFormatNotSupported", maxFilterOrder+1, err)
	}
	if _, err := newLinearResampler(0, 16000, 4); !errors.Is(err, ErrFormatNotSupported) {
		t.Fatalf("rate 0 error = %v, want ErrFormatNotSupported", err)
	}
	if _, err := newLinearResampler(48000, 0, 4); !errors.Is(err, ErrFormatNotSupported) {
		t.Fatalf("rate 0 error = %v, want ErrFormatNotSupported", err)
	}
	// Order 0 builds no filter sections at all, yet still resamples on the
	// rational grid: 300 constant frames at 48 kHz become 100 at 16 kHz, the
	// first one interpolated from x0 = 0.
	r, err := newLinearResampler(48000, 16000, 0)
	if err != nil {
		t.Fatalf("order 0: %v", err)
	}
	if r.first != nil || len(r.lpf) != 0 {
		t.Fatalf("order 0 built filter sections: first=%v lpf=%d", r.first != nil, len(r.lpf))
	}
	in := make([]int16, 300)
	for i := range in {
		in[i] = 16383
	}
	out := make([]int16, 128)
	nIn, nOut := r.process(in, out)
	if nIn != 300 || nOut != 100 {
		t.Fatalf("process = (%d, %d), want (300, 100)", nIn, nOut)
	}
	if out[0] != 0 || out[1] != 16383 || out[99] != 16383 {
		t.Fatalf("outputs = %v %v %v, want 0 16383 16383", out[0], out[1], out[99])
	}
}

// TestOddOrderStructure pins the cascade an odd order builds: one first-order
// section whose coefficient is exp(-2*pi*cutoff/rate) in 14-bit fixed point
// (miniaudio.h 47849-47854), then the Butterworth sections at the odd-order
// angle a_k = (1+k)*pi/order (miniaudio.h 48298-48299), not the even-order
// (1+2k)*pi/(order*2). Order 3 at 48k->16k: w = pi/3, q_0 = 1/(2*cos(pi/3))
// = 1 and the section the C runs with is lpf2_sections.txt's order-3 row; the
// even-order angle would give q_0 = 0.577 and b0 = 2340 instead.
func TestOddOrderStructure(t *testing.T) {
	r, err := newLinearResampler(48000, 16000, 1)
	if err != nil {
		t.Fatal(err)
	}
	wantA := int32(math.Exp(-2*math.Pi*0.5/3) * (1 << biquadShift))
	if r.first == nil || r.first.a != wantA || len(r.lpf) != 0 {
		t.Fatalf("order 1: first=%v lpf=%d, want a=%d lpf=0", r.first != nil, len(r.lpf), wantA)
	}
	r, err = newLinearResampler(48000, 16000, 3)
	if err != nil {
		t.Fatal(err)
	}
	// Fatalf's arguments are evaluated before the call: a nil first section
	// must be reported, not dereferenced into a panic.
	firstA := int32(-1)
	if r.first != nil {
		firstA = r.first.a
	}
	if r.first == nil || firstA != wantA || len(r.lpf) != 1 {
		t.Fatalf("order 3: first=%v a=%d lpf=%d, want one first-order section (a=%d) and one second-order section", r.first != nil, firstA, len(r.lpf), wantA)
	}
	lines := readSectionLines(t)
	var order3 *sectionLine
	for i := range lines {
		if lines[i].order == 3 && lines[i].rateIn == 48000 {
			order3 = &lines[i]
		}
	}
	if order3 == nil {
		t.Fatal("lpf2_sections.txt has no order-3 48000->16000 row")
	}
	if order3.q < 0.99999999 || order3.q > 1.00000001 {
		t.Fatalf("order 3 C section Q = %v, want 1 (a_0 = pi/3)", order3.q)
	}
	if r.lpf[0] != order3.fp {
		t.Fatalf("order 3 section = %+v, want the C's %+v", r.lpf[0], order3.fp)
	}
	// Order 5 keeps the first-order section and adds the two order-5
	// Butterworth sections at a_k = (1+k)*pi/5: q = 0.618034 and 1.618034
	// (the even-order angle would give 0.525731 and 1.701302).
	r, err = newLinearResampler(48000, 16000, 5)
	if err != nil {
		t.Fatal(err)
	}
	if r.first == nil || len(r.lpf) != 2 {
		t.Fatalf("order 5: first=%v lpf=%d, want one first-order and two second-order sections", r.first != nil, len(r.lpf))
	}
	_, sections, err := butterworthSections(48000, 16000, 5)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(sections[0].q-0.618034) > 1e-6 || math.Abs(sections[1].q-1.618034) > 1e-6 {
		t.Fatalf("order 5 section Q = %v %v, want 0.618034 1.618034", sections[0].q, sections[1].q)
	}
}

// TestMixMonoSignedAverage pins the one deliberate divergence from the C:
// miniaudio's mono_out path divides the int32 channel sum as ma_uint32
// (miniaudio.h 55886), so a negative sum becomes a huge unsigned quotient and
// truncates to garbage (the generator prints 20753 for the first eight frames
// of this input). The Go mixdown divides signed, which is the average the
// samples actually ask for: (-29490 + 16383 + 9830) / 3 = -1092 for the
// negative frames, (-29490 + 16383 + 22936) / 3 = 3276 for the positive ones.
// The generator writes the .in only; there is no C .out to match.
func TestMixMonoSignedAverage(t *testing.T) {
	in, err := os.ReadFile(filepath.Join(goldenDir, "f32_3ch_16k_dc_neg.in"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(goldenDir, "f32_3ch_16k_dc_neg.out")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("f32_3ch_16k_dc_neg.out exists (%v): the C's unsigned mixdown must not be a golden", err)
	}
	c, err := newCodec(FormatF32, 3, 16000)
	if err != nil {
		t.Fatal(err)
	}
	if c.path != pathChannelsOnly {
		t.Fatalf("path = %d, want channels_only (%d)", c.path, pathChannelsOnly)
	}
	got := samples(c.convert(nil, in), 16)
	want := []int16{-1092, -1092, -1092, -1092, -1092, -1092, -1092, -1092, 3276, 3276, 3276, 3276, 3276, 3276, 3276, 3276}
	if !slices.Equal(got, want) {
		t.Fatalf("mixdown = %v, want %v (the signed average; the C's unsigned division gives 20753 for the negative frames)", got, want)
	}
}

// sectionLine is one lpf2_sections.txt row: the C's design values for one
// second-order section, then the fixed-point coefficients ma_lpf2_init hands
// the s16 runtime.
type sectionLine struct {
	rateIn, rateOut, order, index uint32
	q, b0, b1, b2, a0, a1, a2     float64
	cutoff                        float64
	fp                            biquad
}

// readSectionLines parses every section row the generator wrote.
func readSectionLines(t *testing.T) []sectionLine {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(goldenDir, "lpf2_sections.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []sectionLine
	for line := range strings.SplitSeq(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 17 {
			t.Fatalf("sections line %q has %d fields, want 17", line, len(f))
		}
		var s sectionLine
		uints := []*uint32{&s.rateIn, &s.rateOut, &s.order, &s.index}
		for i, dst := range uints {
			v, err := strconv.ParseUint(f[i], 10, 32)
			if err != nil {
				t.Fatalf("field %d of %q: %v", i, line, err)
			}
			*dst = uint32(v)
		}
		floats := []*float64{&s.q, &s.b0, &s.b1, &s.b2, &s.a0, &s.a1, &s.a2, &s.cutoff}
		for i, dst := range floats {
			v, err := strconv.ParseFloat(f[4+i], 64)
			if err != nil {
				t.Fatalf("field %d of %q: %v", 4+i, line, err)
			}
			*dst = v
		}
		ints := []*int32{&s.fp.b0, &s.fp.b1, &s.fp.b2, &s.fp.a1, &s.fp.a2}
		for i, dst := range ints {
			v, err := strconv.Atoi(f[12+i])
			if err != nil {
				t.Fatalf("field %d of %q: %v", 12+i, line, err)
			}
			*dst = int32(v)
		}
		lines = append(lines, s)
	}
	if len(lines) != 5 {
		t.Fatalf("sections lines = %d, want 5 (two per 4th-order pair, one for order 3)", len(lines))
	}
	return lines
}

// TestButterworthSections compares the Go section design against the
// coefficients the C printed from ma_lpf2__get_biquad_config and ma_lpf2_init
// for the production rate pairs and the order-3 case (testdata/golden/
// lpf2_sections.txt).
func TestButterworthSections(t *testing.T) {
	for _, s := range readSectionLines(t) {
		first, sections, err := butterworthSections(s.rateIn, s.rateOut, int(s.order))
		if err != nil {
			t.Fatalf("butterworthSections(%d, %d, %d): %v", s.rateIn, s.rateOut, s.order, err)
		}
		odd := s.order%2 == 1
		if (first != nil) != odd || len(sections) != int(s.order/2) || s.index >= s.order/2 {
			t.Fatalf("%d->%d order %d: first=%v sections=%d index=%d, want first=%v, %d sections, index < %d",
				s.rateIn, s.rateOut, s.order, first != nil, len(sections), s.index, odd, s.order/2, s.order/2)
		}
		sec := sections[s.index]
		got := []float64{sec.q, sec.b0, sec.b1, sec.b2, sec.a0, sec.a1, sec.a2}
		want := []float64{s.q, s.b0, s.b1, s.b2, s.a0, s.a1, s.a2}
		names := []string{"q", "b0", "b1", "b2", "a0", "a1", "a2"}
		for i := range got {
			if math.Abs(got[i]-want[i]) > 1e-12 {
				t.Fatalf("%d->%d order %d section %d %s = %.17g, want %.17g", s.rateIn, s.rateOut, s.order, s.index, names[i], got[i], want[i])
			}
		}
		// The cutoff the C designed for: min(in, out) * 0.5 after the GCD
		// reduction: 0.5 for 3->1, 80 for 441->160.
		wantCutoff := 0.5
		if s.rateIn == 44100 {
			wantCutoff = 80
		}
		if s.cutoff != wantCutoff {
			t.Fatalf("%d->%d cutoff = %v, want %v", s.rateIn, s.rateOut, s.cutoff, wantCutoff)
		}
		// The cascade the s16 runtime executes is ma_biquad_reinit's
		// normalization quantized; the C printed it from ma_lpf2_init.
		if fp := newBiquad(sec); fp != s.fp {
			t.Fatalf("%d->%d order %d section %d fixed point = %+v, want %+v", s.rateIn, s.rateOut, s.order, s.index, fp, s.fp)
		}
	}
	q0 := 1 / (2 * math.Cos(math.Pi/8))
	q1 := 1 / (2 * math.Cos(3*math.Pi/8))
	if math.Abs(q0-0.541196) > 1e-6 || math.Abs(q1-1.306563) > 1e-6 {
		t.Fatalf("Butterworth Q = %v, %v, want 0.541196, 1.306563", q0, q1)
	}
	// The section Q values the design returns for both pairs are those two.
	for _, rates := range [][2]uint32{{48000, 16000}, {44100, 16000}} {
		_, sections, err := butterworthSections(rates[0], rates[1], resamplerLPFOrder)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(sections[0].q-q0) > 1e-12 || math.Abs(sections[1].q-q1) > 1e-12 {
			t.Fatalf("%v: section Q = %v %v, want %v %v", rates, sections[0].q, sections[1].q, q0, q1)
		}
	}
}

func TestConvertDropsPartialFrame(t *testing.T) {
	cases := []goldenCase{goldenCases[0], goldenCases[10], goldenCases[12]} // channels_first f32 stereo, passthrough s16 mono, upsample f32 mono
	for _, g := range cases {
		frame := SampleSizeInBytes(g.format) * int(g.channels)
		full := make([]byte, 10*frame)
		for i := range full {
			full[i] = byte(i * 7)
		}
		// Two fresh codecs: a resampled path carries state across calls, and
		// the comparison here is about the input length only. The tail is
		// frame-1 bytes, the longest partial frame there is.
		c, err := newCodec(g.format, g.channels, g.rate)
		if err != nil {
			t.Fatal(err)
		}
		want := c.convert(nil, full)
		c, err = newCodec(g.format, g.channels, g.rate)
		if err != nil {
			t.Fatal(err)
		}
		padded := append([]byte(nil), full...)
		for range frame - 1 {
			padded = append(padded, 0xff)
		}
		got := c.convert(nil, padded)
		if !bytes.Equal(got, want) {
			t.Fatalf("%s: a %d-byte trailing partial frame changed the output (got %d bytes, want %d)", g.name, frame-1, len(got), len(want))
		}
		if got := c.convert(nil, full[:frame-1]); len(got) != 0 {
			t.Fatalf("%s: a sub-frame input produced %d bytes", g.name, len(got))
		}
	}
}

func TestCodecResetRestartsResampler(t *testing.T) {
	c, in, want := goldenCodec(t, goldenCases[1]) // f32_stereo_48k_sine1k
	first := c.convert(nil, in)
	if !bytes.Equal(first, want) {
		t.Fatal("first conversion does not match the golden")
	}
	second := c.convert(nil, in)
	if bytes.Equal(second[:2], first[:2]) {
		t.Fatal("the second conversion started from a reset state (resampler state did not carry)")
	}
	c.reset()
	third := c.convert(nil, in)
	if !bytes.Equal(third, want) {
		i := firstDiff(third, want)
		t.Fatalf("conversion after reset differs from the golden at sample %d", i)
	}
}

func TestOutFrames(t *testing.T) {
	cases := []struct {
		in   []byte
		want uint32
	}{
		{make([]byte, 640), 320},
		{nil, 0},
		{[]byte{1}, 0},
		{[]byte{1, 2, 3}, 1},
	}
	for _, tc := range cases {
		if got := outFrames(tc.in); got != tc.want {
			t.Fatalf("outFrames(%d bytes) = %d, want %d", len(tc.in), got, tc.want)
		}
	}
}

func TestSampleSizeInBytes(t *testing.T) {
	cases := map[FormatType]int{
		FormatType(0): 0, FormatU8: 1, FormatS16: 2, FormatS24: 3, FormatS32: 4, FormatF32: 4, FormatType(99): 0,
	}
	for format, want := range cases {
		if got := SampleSizeInBytes(format); got != want {
			t.Errorf("SampleSizeInBytes(%d) = %d, want %d", format, got, want)
		}
	}
}

func TestFormatName(t *testing.T) {
	cases := map[FormatType]string{
		FormatU8: "u8", FormatS16: "s16", FormatS24: "s24", FormatS32: "s32", FormatF32: "f32", FormatType(0): "format(0)",
	}
	for format, want := range cases {
		if got := formatName(format); got != want {
			t.Errorf("formatName(%d) = %q, want %q", format, got, want)
		}
	}
}

func TestGCD(t *testing.T) {
	cases := [][3]uint32{{48000, 16000, 16000}, {44100, 16000, 100}, {7, 0, 7}, {0, 5, 5}, {9, 6, 3}}
	for _, c := range cases {
		if got := gcd(c[0], c[1]); got != c[2] {
			t.Errorf("gcd(%d, %d) = %d, want %d", c[0], c[1], got, c[2])
		}
	}
}

func TestFormatTypeCodesAreMiniaudio(t *testing.T) {
	if FormatU8 != 1 || FormatS16 != 2 || FormatS24 != 3 || FormatS32 != 4 || FormatF32 != 5 {
		t.Fatalf("ma_format codes drifted: u8=%d s16=%d s24=%d s32=%d f32=%d", FormatU8, FormatS16, FormatS24, FormatS32, FormatF32)
	}
}

// TestCodecPathSelectionMatrix pins every case of the execution-path switch
// with an input the golden cases do not carry: each row flips exactly one
// conjunct of the first two cases.
func TestCodecPathSelectionMatrix(t *testing.T) {
	cases := []struct {
		format         FormatType
		channels, rate uint32
		want           codecPath
	}{
		{FormatS16, 1, 16000, pathPassthrough},
		{FormatF32, 1, 16000, pathFormatOnly},
		{FormatS16, 2, 16000, pathChannelsOnly},
		{FormatF32, 2, 16000, pathChannelsOnly},
		{FormatS16, 1, 48000, pathResampleOnly},
		{FormatF32, 2, 48000, pathChannelsFirst},
	}
	for _, tc := range cases {
		c, err := newCodec(tc.format, tc.channels, tc.rate)
		if err != nil {
			t.Fatalf("newCodec(%d, %d, %d): %v", tc.format, tc.channels, tc.rate, err)
		}
		if c.path != tc.want {
			t.Errorf("newCodec(%d, %d, %d) path = %d, want %d", tc.format, tc.channels, tc.rate, c.path, tc.want)
		}
	}
}

// TestF32DecodeClampsToS16Range: out-of-range floats clamp to ±1 before the
// scaling, in-range ones pass through truncated toward zero.
func TestF32DecodeClampsToS16Range(t *testing.T) {
	c, err := newCodec(FormatF32, 1, 16000)
	if err != nil {
		t.Fatal(err)
	}
	var in []byte
	for _, f := range []float32{-1.5, -0.5, 0.5, 1.5} {
		in = binary.LittleEndian.AppendUint32(in, math.Float32bits(f))
	}
	got := samples(c.convert(nil, in), 4)
	want := []int16{-32767, -16383, 16383, 32767}
	if !slices.Equal(got, want) {
		t.Fatalf("f32 decode = %v, want %v", got, want)
	}
}

// TestConvertUnknownPathReturnsDst pins the defensive return behind the
// execution-path switch: a codec whose path no case covers hands the caller's
// dst back, not the zero slice.
func TestConvertUnknownPathReturnsDst(t *testing.T) {
	c := &codec{format: FormatS16, channels: 1, rate: outRate, path: pathChannelsFirst + 1}
	got := c.convert([]byte{0xAA}, []byte{0x01, 0x02})
	if !bytes.Equal(got, []byte{0xAA}) {
		t.Fatalf("convert on an unswitched path = %v, want the untouched dst", got)
	}
}

// TestConvertSteadyStateDoesNotAllocate pins the no-alloc contract the scratch
// buffers exist for: after one packet both sit exactly at their formula size,
// so a < turned <= on either capacity check would re-make the buffer on every
// packet and show up here as an allocation.
func TestConvertSteadyStateDoesNotAllocate(t *testing.T) {
	c, err := newCodec(FormatS16, 1, 48000)
	if err != nil {
		t.Fatal(err)
	}
	in := make([]byte, 640) // 320 s16 frames
	dst := make([]byte, 0, 1024)
	if got := c.convert(dst[:0], in); len(got) != 214 {
		t.Fatalf("first convert = %d bytes, want the 107 resampled frames", len(got))
	}
	if allocs := testing.AllocsPerRun(100, func() { c.convert(dst[:0], in) }); allocs != 0 {
		t.Fatalf("steady-state convert allocates %v per packet, want 0", allocs)
	}
}

// TestResampleOnlyCapacityGolden pins appendResampled's sizing formula on a
// hand-computed packet: 320 frames at 48 kHz (the GCD-reduced pair 3 -> 1)
// resample to 107 frames — the first eats one input frame, every further one
// three — and the scratch holds len(in)*out/in + 2 = 108. Every arithmetic
// swap or ±1 on that formula lands on another capacity or truncates the
// packet, so the byte count, the first frame and the capacity are exact.
func TestResampleOnlyCapacityGolden(t *testing.T) {
	c, err := newCodec(FormatS16, 1, 48000)
	if err != nil {
		t.Fatal(err)
	}
	in := make([]byte, 640) // 320 s16 frames
	got := c.convert(nil, in)
	if len(got) != 214 {
		t.Fatalf("resampled packet = %d bytes, want 214 (107 frames)", len(got))
	}
	if first := int16(binary.LittleEndian.Uint16(got)); first != 0 {
		t.Fatalf("first output frame = %d, want the 0 the untouched x0 register interpolates", first)
	}
	if cap(c.rsOut) != 108 {
		t.Fatalf("rsOut capacity = %d, want 320*1/3 + 2 = 108", cap(c.rsOut))
	}
}

func TestResamplerOrderLimitIsLiteral(t *testing.T) {
	if maxFilterOrder != 8 || resamplerLPFOrder != 4 || biquadShift != 14 || interpolateShift != 12 {
		t.Fatalf("resampler constants: maxOrder=%d lpfOrder=%d biquadShift=%d interpShift=%d",
			maxFilterOrder, resamplerLPFOrder, biquadShift, interpolateShift)
	}
	if _, err := newLinearResampler(48000, 16000, maxFilterOrder); err != nil {
		t.Fatalf("order %d (the max) must build: %v", maxFilterOrder, err)
	}
}

// TestBiquadS16ClampsFullScale drives a biquad whose gain overflows the s16
// range in both directions, so the clamp bounds are read, not skipped.
func TestBiquadS16ClampsFullScale(t *testing.T) {
	b := biquad{b0: 1 << 15}
	if got := b.process(32767); got != 32767 {
		t.Fatalf("b.process(32767) = %d, want the +full-scale clamp", got)
	}
	if got := b.process(-32768); got != -32768 {
		t.Fatalf("b.process(-32768) = %d, want the -full-scale clamp", got)
	}
}

// TestResamplerResetZeroesRegisters dirties every register an odd-order
// resampler keeps, resets, and pins each one to zero — including inTimeInt's
// start value of 1, which forces the first input load.
func TestResamplerResetZeroesRegisters(t *testing.T) {
	r, err := newLinearResampler(48000, 16000, 3)
	if err != nil {
		t.Fatal(err)
	}
	if r.first == nil || len(r.lpf) != 1 {
		t.Fatalf("order 3 built first=%v lpf=%d, want one of each", r.first != nil, len(r.lpf))
	}
	r.first.r1 = 42
	r.lpf[0].r1, r.lpf[0].r2 = 42, 42
	r.x0, r.x1 = 5, 6
	r.inTimeInt, r.inTimeFrac = 7, 9
	r.reset()
	if r.x0 != 0 || r.x1 != 0 || r.inTimeInt != 1 || r.inTimeFrac != 0 {
		t.Fatalf("reset time state: x0=%d x1=%d t=%d.%d, want 0 0 1.0", r.x0, r.x1, r.inTimeInt, r.inTimeFrac)
	}
	if r.first.r1 != 0 {
		t.Fatalf("reset left the first-order register at %d", r.first.r1)
	}
	if r.lpf[0].r1 != 0 || r.lpf[0].r2 != 0 {
		t.Fatalf("reset left the biquad registers at %d/%d", r.lpf[0].r1, r.lpf[0].r2)
	}
}

// TestResamplerAdvance pins the rational advance: whole frames accumulate,
// the fraction adds and wraps at out with a carry into the whole count.
func TestResamplerAdvance(t *testing.T) {
	r, err := newLinearResampler(44100, 16000, 0)
	if err != nil {
		t.Fatal(err)
	}
	r.inTimeInt, r.inTimeFrac = 5, 20
	r.advance()
	if r.inTimeInt != 7 || r.inTimeFrac != 141 {
		t.Fatalf("advance = %d.%d, want 7.141", r.inTimeInt, r.inTimeFrac)
	}
	r.inTimeInt, r.inTimeFrac = 0, 39
	r.advance()
	if r.inTimeInt != 3 || r.inTimeFrac != 0 {
		t.Fatalf("wrapping advance = %d.%d, want 3.0", r.inTimeInt, r.inTimeFrac)
	}
}

// TestResamplerShortInputCounts pins what process returns when the input runs
// out before the output capacity: the exact consumed and produced counts on
// both the downsample and the upsample loop.
func TestResamplerShortInputCounts(t *testing.T) {
	down, err := newLinearResampler(44100, 16000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if nIn, nOut := down.process([]int16{100, -100}, make([]int16, 4)); nIn != 2 || nOut != 1 {
		t.Fatalf("downsample short input = (%d, %d), want (2, 1)", nIn, nOut)
	}
	up, err := newLinearResampler(8000, 16000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if nIn, nOut := up.process([]int16{100}, make([]int16, 4)); nIn != 1 || nOut != 2 {
		t.Fatalf("upsample short input = (%d, %d), want (1, 2)", nIn, nOut)
	}
}

func TestClampInt32Bounds(t *testing.T) {
	cases := []struct{ x, want int32 }{
		{-40000, -32768},
		{40000, 32767},
		{-5, -5},
		{5, 5},
	}
	for _, c := range cases {
		if got := clampInt32(c.x, -32768, 32767); got != c.want {
			t.Errorf("clampInt32(%d) = %d, want %d", c.x, got, c.want)
		}
	}
}
