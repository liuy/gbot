package capture

// Linear resampler: a port of miniaudio's ma_linear_resampler s16 path
// (miniaudio.h 0.11.26, lines 53231-53710) with the low-pass cascade it is
// built from (ma_lpf / ma_lpf2 / ma_biquad, 47343-48486). Every input sample
// runs through a 4th-order Butterworth low-pass (two second-order sections),
// then output frames are linearly interpolated on a rational time grid. All
// arithmetic is int32 fixed point exactly as the C: the wrap-around in the
// biquad register update is intended (the C relies on it too) and the >>14
// shifts are Go's arithmetic shift, same as gcc's on ma_int32.

import "math"

const (
	// resamplerLPFOrder is MA_DEFAULT_RESAMPLER_LPF_ORDER (miniaudio.h
	// 12259-12265), which the device path copies into its converter.
	resamplerLPFOrder = 4
	// maxFilterOrder is MA_MAX_FILTER_ORDER (miniaudio.h 4284).
	maxFilterOrder = 8
	// biquadShift is MA_BIQUAD_FIXED_POINT_SHIFT (miniaudio.h 47343-47345).
	biquadShift = 14
	// interpolateShift is the s16 interpolation shift (miniaudio.h 53516).
	interpolateShift = 12
)

// biquad is one second-order section in direct form 2 transposed, fixed point.
type biquad struct {
	b0, b1, b2, a1, a2 int32
	r1, r2             int32
}

// process is ma_biquad_process_pcm_frame_s16__direct_form_2_transposed for
// one channel (miniaudio.h 47607-47613).
func (b *biquad) process(x int16) int16 {
	y := (b.b0*int32(x) + b.r1) >> biquadShift
	b.r1 = b.b1*int32(x) - b.a1*y + b.r2
	b.r2 = b.b2*int32(x) - b.a2*y
	return int16(clampInt32(y, -32768, 32767))
}

// onePole is ma_lpf1's s16 path (miniaudio.h 47893-47911): a first-order
// section that an odd filter order prepends to the cascade. Unlike the biquad
// it keeps the unclamped output as its register.
type onePole struct {
	a  int32 // exp(-2*pi*cutoff/rate) in 14-bit fixed point
	r1 int32
}

func (f *onePole) process(x int16) int16 {
	b := 1<<biquadShift - f.a
	y := (b*int32(x) + f.a*f.r1) >> biquadShift
	f.r1 = y
	return int16(y)
}

// sectionCoefficients are ma_lpf2__get_biquad_config's unnormalized
// coefficients (miniaudio.h 47959-47987).
type sectionCoefficients struct {
	q          float64
	b0, b1, b2 float64
	a0, a1, a2 float64
}

func lpf2Section(sampleRate, cutoff, q float64) sectionCoefficients {
	w := 2 * math.Pi * cutoff / sampleRate
	s := math.Sin(w)
	c := math.Cos(w)
	a := s / (2 * q)
	return sectionCoefficients{
		q:  q,
		b0: (1 - c) / 2,
		b1: 1 - c,
		b2: (1 - c) / 2,
		a0: 1 + a,
		a1: -2 * c,
		a2: 1 - a,
	}
}

// gcd is ma_gcf_u32 (miniaudio.h 14052-14064).
func gcd(a, b uint32) uint32 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// butterworthSections designs the low-pass cascade of ma_lpf for the given
// order exactly as ma_linear_resampler_set_rate_internal and
// ma_lpf_reinit__internal build it (miniaudio.h 53295-53308, 48267-48316):
// the rates are reduced by their GCD, the filter runs at max(in, out) with
// cutoff min(in, out) * 0.5 (lpfNyquistFactor = 1), an odd order prepends one
// first-order section (returned as onePole), and every second-order section k
// gets the Butterworth Q 1/(2*cos(a_k)). The angle depends on the parity:
// a_k = (1 + 2k)*pi/(order*2) for an even order, a_k = (1 + k)*pi/order for
// an odd one (lpf1Count == 1 in the C). Production order 4 is even; the odd
// branch is what order 1's and 3's goldens pin.
func butterworthSections(rateIn, rateOut uint32, order int) (first *onePole, sections []sectionCoefficients, err error) {
	if rateIn == 0 || rateOut == 0 || order > maxFilterOrder {
		return nil, nil, ErrFormatNotSupported
	}
	g := gcd(rateIn, rateOut)
	in, out := rateIn/g, rateOut/g
	lo, hi := in, out
	if in > out {
		lo, hi = out, in
	}
	sampleRate := float64(hi)
	cutoff := float64(lo) * 0.5
	if order%2 == 1 {
		a := math.Exp(-2 * math.Pi * cutoff / sampleRate)
		first = &onePole{a: biquadFixedPoint(a)}
	}
	for k := 0; k < order/2; k++ {
		var angle float64
		if order%2 == 1 {
			angle = (1 + float64(k)) * (math.Pi / float64(order))
		} else {
			angle = (1 + 2*float64(k)) * (math.Pi / float64(order*2))
		}
		q := 1 / (2 * math.Cos(angle))
		sections = append(sections, lpf2Section(sampleRate, cutoff, q))
	}
	return first, sections, nil
}

// biquadFixedPoint is ma_biquad_float_to_fp (miniaudio.h 47347-47350): the
// C cast truncates toward zero, as int32() does in Go.
func biquadFixedPoint(x float64) int32 {
	return int32(x * (1 << biquadShift))
}

// newBiquad is ma_biquad_reinit's normalization for s16 (miniaudio.h
// 47523-47536): divide every coefficient by a0, then quantize.
func newBiquad(s sectionCoefficients) biquad {
	return biquad{
		b0: biquadFixedPoint(s.b0 / s.a0),
		b1: biquadFixedPoint(s.b1 / s.a0),
		b2: biquadFixedPoint(s.b2 / s.a0),
		a1: biquadFixedPoint(s.a1 / s.a0),
		a2: biquadFixedPoint(s.a2 / s.a0),
	}
}

// linearResampler is ma_linear_resampler for one s16 channel. in and out are
// the GCD-reduced rates; x0/x1 are the two input samples the interpolation
// straddles; inTimeInt/inTimeFrac count input frames owed before the next
// output frame, in whole frames plus a fraction over out.
type linearResampler struct {
	in, out                     uint32
	inAdvanceInt, inAdvanceFrac uint32
	inTimeInt, inTimeFrac       uint32
	x0, x1                      int16
	first                       *onePole
	lpf                         []biquad
}

// newLinearResampler is ma_linear_resampler_init (miniaudio.h 53412-53451).
func newLinearResampler(rateIn, rateOut uint32, order int) (*linearResampler, error) {
	first, sections, err := butterworthSections(rateIn, rateOut, order)
	if err != nil {
		return nil, err
	}
	r := &linearResampler{in: rateIn, out: rateOut, first: first}
	for _, s := range sections {
		r.lpf = append(r.lpf, newBiquad(s))
	}
	// The C stores the unreduced rates in config and reduces them in place
	// (53296-53298); the advances are derived from the reduced pair
	// (53325-53326).
	g := gcd(rateIn, rateOut)
	r.in, r.out = rateIn/g, rateOut/g
	r.inAdvanceInt = r.in / r.out
	r.inAdvanceFrac = r.in % r.out
	r.reset()
	return r, nil
}

// reset returns the resampler to ma_linear_resampler_init's state: zeroed
// sample and filter registers (the heap is zeroed at 53431) and inTimeInt = 1,
// which forces an input sample to be loaded for the first output frame
// (53447-53448). A new stream run starts here.
func (r *linearResampler) reset() {
	r.x0, r.x1 = 0, 0
	r.inTimeInt, r.inTimeFrac = 1, 0
	if r.first != nil {
		r.first.r1 = 0
	}
	for i := range r.lpf {
		r.lpf[i].r1, r.lpf[i].r2 = 0, 0
	}
}

// filter is ma_lpf_process_pcm_frame_s16 (miniaudio.h 48470-48486): the
// first-order sections, then the second-order sections, in cascade order.
func (r *linearResampler) filter(x int16) int16 {
	if r.first != nil {
		x = r.first.process(x)
	}
	for i := range r.lpf {
		x = r.lpf[i].process(x)
	}
	return x
}

// interpolate is ma_linear_resampler_interpolate_frame_s16 with
// ma_linear_resampler_mix_s16 (miniaudio.h 53496-53528).
func (r *linearResampler) interpolate() int16 {
	a := (r.inTimeFrac << interpolateShift) / r.out
	b := int32(r.x0) * ((1 << interpolateShift) - int32(a))
	c := int32(r.x1) * int32(a)
	return int16((b + c) >> interpolateShift)
}

// advance moves the input time pointer forward by one output frame
// (miniaudio.h 53610-53616).
func (r *linearResampler) advance() {
	r.inTimeInt += r.inAdvanceInt
	r.inTimeFrac += r.inAdvanceFrac
	if r.inTimeFrac >= r.out {
		r.inTimeFrac -= r.out
		r.inTimeInt++
	}
}

// process consumes whole frames from in and writes as many output frames as
// fit in out; it returns how many of each were produced. It is
// ma_linear_resampler_process_pcm_frames_s16 (miniaudio.h 53701-53710): the
// downsample loop when in > out, the upsample loop otherwise. The caller
// never passes a nil input (no flush call), so the C's pFramesIn == NULL
// zero-fill branches have no counterpart.
func (r *linearResampler) process(in, out []int16) (nIn, nOut int) {
	if r.in > r.out {
		return r.processDownsample(in, out)
	}
	return r.processUpsample(in, out)
}

// processDownsample is ma_linear_resampler_process_pcm_frames_s16_downsample
// (miniaudio.h 53549-53623): every input sample is filtered as it is loaded,
// so the filter timeline is continuous across output frames.
func (r *linearResampler) processDownsample(in, out []int16) (nIn, nOut int) {
	for nOut < len(out) {
		for r.inTimeInt > 0 && nIn < len(in) {
			r.x0 = r.x1
			r.x1 = in[nIn]
			nIn++
			// Filtering at equal rates would glitch (53587-53590).
			if r.in != r.out {
				r.x1 = r.filter(r.x1)
			}
			r.inTimeInt--
		}
		if r.inTimeInt > 0 {
			break // ran out of input
		}
		out[nOut] = r.interpolate()
		nOut++
		r.advance()
	}
	return nIn, nOut
}

// processUpsample is ma_linear_resampler_process_pcm_frames_s16_upsample
// (miniaudio.h 53625-53699): the filter runs on each interpolated output
// frame instead of on the input.
func (r *linearResampler) processUpsample(in, out []int16) (nIn, nOut int) {
	for nOut < len(out) {
		for r.inTimeInt > 0 && nIn < len(in) {
			r.x0 = r.x1
			r.x1 = in[nIn]
			nIn++
			r.inTimeInt--
		}
		if r.inTimeInt > 0 {
			break // ran out of input
		}
		out[nOut] = r.interpolate()
		if r.in != r.out {
			out[nOut] = r.filter(out[nOut])
		}
		nOut++
		r.advance()
	}
	return nIn, nOut
}

func clampInt32(x, lo, hi int32) int32 {
	if x < lo {
		return lo
	}
	if x > hi {
		return hi
	}
	return x
}
