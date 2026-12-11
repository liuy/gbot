package engine

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"testing"
)

// image_mutants_test.go pins the image_utils pipeline: the BGRA swizzle
// channel-for-channel, the resize scale math incl. its rounding and floors,
// the PNG/JPEG crop metadata, the dimension-limit guards, and the
// mostly-black sampler's stride and 99.5% boundary.

func decodePNG(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	return img
}

// ── PNGDimensions ────────────────────────────────────────────────────────────

// A decode failure returns exact zeroes, and the wrapped error keeps the
// decode cause reachable (errors.Is) — not a flattened message.
func TestPNGDimensions_MutantPins(t *testing.T) {
	w, h, err := PNGDimensions(nil)
	if err == nil {
		t.Fatal("nil png must error")
	}
	if w != 0 || h != 0 {
		t.Fatalf("dims = %d x %d, want zeroes on error", w, h)
	}
	src := encodeTestPNG(100, 100)
	if _, _, err := PNGDimensions(src[:20]); !isUnexpectedEOF(err) {
		t.Fatalf("truncated header err = %v, want the decode cause wrapped", err)
	}
}

// errors.Is against the stdlib's truncated-input error: true only while the
// wrap verb survives.
func isUnexpectedEOF(err error) bool {
	return err != nil && errors.Is(err, io.ErrUnexpectedEOF)
}

// ── NeedsResize ──────────────────────────────────────────────────────────────

// Exactly at the limit no resize is needed (the comparison is strict), and a
// zero maxDim means native regardless of size.
func TestNeedsResize_MutantPins(t *testing.T) {
	if NeedsResize(100, 100, 100) {
		t.Fatal("100x100 within a 100 cap does not need resize")
	}
	if NeedsResize(200, 50, 0) {
		t.Fatal("maxDim 0 means native: no resize")
	}
	if !NeedsResize(101, 50, 100) || !NeedsResize(50, 101, 100) {
		t.Fatal("either dimension over the cap needs resize")
	}
}

// ── ResizedDimensions ────────────────────────────────────────────────────────

// The long edge maps exactly; the short edge rounds half-up (the +0.5 is
// load-bearing) and both edges floor at 1.
func TestResizedDimensions_MutantPins(t *testing.T) {
	if w, h := ResizedDimensions(8, 7, 4); w != 4 || h != 4 {
		t.Fatalf("ResizedDimensions(8,7,4) = %d %d, want 4 4 (round-half-up on the short edge)", w, h)
	}
	if w, h := ResizedDimensions(7, 8, 4); w != 4 || h != 4 {
		t.Fatalf("ResizedDimensions(7,8,4) = %d %d, want 4 4", w, h)
	}
	if w, h := ResizedDimensions(1, 3, 1); w != 1 || h != 1 {
		t.Fatalf("ResizedDimensions(1,3,1) = %d %d, want 1 1 (the 1px floors)", w, h)
	}
	if w, h := ResizedDimensions(3, 1, 1); w != 1 || h != 1 {
		t.Fatalf("ResizedDimensions(3,1,1) = %d %d, want 1 1", w, h)
	}
}

// ── ResizePNGIfNeeded ────────────────────────────────────────────────────────

// maxDim 0 is a passthrough BEFORE any decode (invalid bytes must survive),
// the downscale's output carries the resampled pixels (not a blank canvas),
// and decode failures keep their cause.
func TestResizePNGIfNeeded_MutantPins(t *testing.T) {
	junk := []byte("junk")
	out, err := ResizePNGIfNeeded(junk, 0)
	if err != nil {
		t.Fatalf("maxDim 0 must not even decode: %v", err)
	}
	if !bytes.Equal(out, junk) {
		t.Fatal("maxDim 0 must return the original bytes")
	}

	src := encodeTestPNG(100, 100)
	out, err = ResizePNGIfNeeded(src, 50)
	if err != nil {
		t.Fatalf("resize: %v", err)
	}
	img := decodePNG(t, out)
	if bounds := img.Bounds(); bounds.Dx() != 50 || bounds.Dy() != 50 {
		t.Fatalf("resized bounds = %v, want 50x50", bounds)
	}
	// The gradient at (25,25) resamples to ≈ source (50,50): a skipped draw
	// leaves the canvas blank and every channel reads 0.
	r := nrgbaAt(t, img, 25, 25)
	if r.R < 44 || r.R > 56 || r.G < 44 || r.G > 56 || r.B < 122 || r.B > 134 {
		t.Fatalf("resized pixel = %v, want the gradient carried through", r)
	}
	if _, err := ResizePNGIfNeeded(src[:40], 50); !isUnexpectedEOF(err) {
		t.Fatalf("truncated body err = %v, want the decode cause wrapped", err)
	}
}

// ── EncodeBGRAToPNG ──────────────────────────────────────────────────────────

// The size guard errors with the exact byte count and no image, and the BGRA
// buffer swizzles channel-for-channel (B,G,R,A → R,G,B,A) row by row.
func TestEncodeBGRAToPNG_MutantPins(t *testing.T) {
	out, err := EncodeBGRAToPNG([]byte{1, 2, 3}, 10, 10)
	if err == nil || err.Error() != "bgra buffer is 3 bytes, want 400 for 10x10" {
		t.Fatalf("err = %v, want the exact size mismatch text", err)
	}
	if out != nil {
		t.Fatalf("out = %v, want nil on a size mismatch", out)
	}

	// (B,G,R,A) per pixel; the encoder un-premultiplies non-opaque RGBA, so
	// the expected NRGBA comes from the same model conversion.
	bgra := []byte{
		10, 20, 30, 40, 50, 60, 70, 80, // row 0
		90, 100, 110, 120, 130, 140, 150, 160, // row 1
	}
	wantPixels := []color.RGBA{
		{R: 30, G: 20, B: 10, A: 40}, {R: 70, G: 60, B: 50, A: 80},
		{R: 110, G: 100, B: 90, A: 120}, {R: 150, G: 140, B: 130, A: 160},
	}
	pngBytes, err := EncodeBGRAToPNG(bgra, 2, 2)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	img := decodePNG(t, pngBytes)
	for i, w := range wantPixels {
		x, y := i%2, i/2
		want, _ := color.NRGBAModel.Convert(w).(color.NRGBA)
		got := nrgbaAt(t, img, x, y)
		if got != want {
			t.Fatalf("pixel (%d,%d) = %v, want %v", x, y, got, want)
		}
	}
}

// ── ImageDimensionLimits ─────────────────────────────────────────────────────

// The legacy field only caps a positive configured default when STRICTLY
// positive: an absent legacy (0) must leave the default intact, and a legacy
// of 1 caps a zero default to 1.
func TestImageDimensionLimits_LegacyGuards(t *testing.T) {
	if got := (ImageDimensionLimits{Configured: 1568, LegacyMaxDimension: 0, MaxImageDimension: -1}).Resolve(); got != 1568 {
		t.Fatalf("absent legacy over a default = %d, want 1568", got)
	}
	if got := (ImageDimensionLimits{Configured: 0, LegacyMaxDimension: 1, MaxImageDimension: -1}).Resolve(); got != 1 {
		t.Fatalf("legacy 1 over no default = %d, want 1", got)
	}
	// A legacy SMALLER than the configured default must cap it (the < is
	// load-bearing, as is limit == 0 admitting the legacy value).
	if got := (ImageDimensionLimits{Configured: 1568, LegacyMaxDimension: 500, MaxImageDimension: -1}).Resolve(); got != 500 {
		t.Fatalf("legacy 500 over a 1568 default = %d, want 500", got)
	}
	// A legacy LARGER than the configured default must not lift the cap (the
	// limit == 0 term must not fire on a nonzero limit).
	if got := (ImageDimensionLimits{Configured: 1, LegacyMaxDimension: 2, MaxImageDimension: -1}).Resolve(); got != 1 {
		t.Fatalf("legacy 2 over a 1 default = %d, want 1", got)
	}
}

// ── CropToJPEG ───────────────────────────────────────────────────────────────

// The crop carries its full metadata and real pixels: dims after any cap
// downscale, the crop origin, the inverse scale, non-empty JPEG whose pixels
// carry the source gradient through.
func TestCropToJPEG_MutantPins(t *testing.T) {
	src := encodeTestPNG(100, 100)

	t.Run("downscaled crop with metadata", func(t *testing.T) {
		crop, err := CropToJPEG(src, 0, 0, 100, 100, 50)
		if err != nil {
			t.Fatalf("crop: %v", err)
		}
		if crop.OutW != 50 || crop.OutH != 50 {
			t.Fatalf("out = %d x %d, want 50x50", crop.OutW, crop.OutH)
		}
		if crop.OriginX != 0 || crop.OriginY != 0 {
			t.Fatalf("origin = %v %v, want the clamped crop origin", crop.OriginX, crop.OriginY)
		}
		if crop.ScaleInv != 2 {
			t.Fatalf("scale_inv = %v, want 100/50", crop.ScaleInv)
		}
		if len(crop.JPEG) == 0 {
			t.Fatal("JPEG bytes missing")
		}
		img := decodeJPEG(t, crop.JPEG)
		if bounds := img.Bounds(); bounds.Dx() != 50 || bounds.Dy() != 50 {
			t.Fatalf("jpeg bounds = %v, want 50x50", bounds)
		}
		r := nrgbaAt(t, img, 25, 25)
		if r.R < 44 || r.R > 56 || r.B < 110 || r.B > 146 {
			t.Fatalf("crop pixel = %v, want the gradient carried through", r)
		}
	})
	t.Run("no downscale keeps scale 1", func(t *testing.T) {
		crop, err := CropToJPEG(src, 10, 10, 50, 50, 500)
		if err != nil {
			t.Fatalf("crop: %v", err)
		}
		if crop.OutW != 56 || crop.OutH != 56 {
			t.Fatalf("out = %d x %d, want the padded 56x56 crop", crop.OutW, crop.OutH)
		}
		if crop.OriginX != 2 || crop.OriginY != 2 {
			t.Fatalf("origin = %v %v, want the padded top-left", crop.OriginX, crop.OriginY)
		}
		if crop.ScaleInv != 1 {
			t.Fatalf("scale_inv = %v, want 1 without a downscale", crop.ScaleInv)
		}
	})
	t.Run("round-half-up on the capped height", func(t *testing.T) {
		// Padded crop 100x13 at cap 50: 13*0.5 = 6.5 rounds to 7, not 6.
		crop, err := CropToJPEG(src, 0, 0, 100, 11, 50)
		if err != nil {
			t.Fatalf("crop: %v", err)
		}
		if crop.OutH != 7 {
			t.Fatalf("out height = %d, want 7 (half-up rounding)", crop.OutH)
		}
	})
	t.Run("degenerate region floors at one pixel", func(t *testing.T) {
		// 0.1px region: the padding rounds both edges onto one pixel.
		crop, err := CropToJPEG(src, 4.2, 4.2, 4.3, 4.3, 500)
		if err != nil {
			t.Fatalf("crop: %v", err)
		}
		if crop.OutW != 1 || crop.OutH != 1 {
			t.Fatalf("out = %d x %d, want the 1px floor", crop.OutW, crop.OutH)
		}
		img := decodeJPEG(t, crop.JPEG)
		if bounds := img.Bounds(); bounds.Dx() != 1 || bounds.Dy() != 1 {
			t.Fatalf("jpeg bounds = %v, want 1x1", bounds)
		}
	})
	t.Run("thin region keeps its 1px height", func(t *testing.T) {
		// 72x1 padded crop at cap 20: the scaled height rounds to 1.
		crop, err := CropToJPEG(src, 0, 0, 60, 1, 20)
		if err != nil {
			t.Fatalf("crop: %v", err)
		}
		if crop.OutW != 20 || crop.OutH != 1 {
			t.Fatalf("out = %d x %d, want 20x1", crop.OutW, crop.OutH)
		}
	})
	// The sub-pixel region's 1px floor pads by 20% of that floor (0.2px): the
	// origin is int(5.1-0.2)=4. A 0-floor region would pad 0.02px and int()
	// to 5; a 2-floor region would pad 0.4px — both origins are pinned here
	// and in the 4.35 row below (whose 4.35-0.4 lands at int 3).
	t.Run("degenerate origin pins the 1px region's pad", func(t *testing.T) {
		crop, err := CropToJPEG(src, 5.1, 5.1, 5.2, 5.2, 500)
		if err != nil {
			t.Fatalf("crop: %v", err)
		}
		if crop.OriginX != 4 || crop.OriginY != 4 {
			t.Fatalf("origin = %v %v, want 4 4 (region floor 1 pads 0.2)", crop.OriginX, crop.OriginY)
		}
		if crop.OutW != 1 || crop.OutH != 1 {
			t.Fatalf("out = %d x %d, want 1x1", crop.OutW, crop.OutH)
		}
	})
	t.Run("a grown pad must not cross the pixel floor", func(t *testing.T) {
		crop, err := CropToJPEG(src, 4.35, 4.35, 4.45, 4.45, 500)
		if err != nil {
			t.Fatalf("crop: %v", err)
		}
		if crop.OriginX != 4 || crop.OriginY != 4 {
			t.Fatalf("origin = %v %v, want 4 4 (a 0.4 pad would floor to 3)", crop.OriginX, crop.OriginY)
		}
	})
	t.Run("truncated input keeps the decode cause", func(t *testing.T) {
		if _, err := CropToJPEG(src[:40], 0, 0, 10, 10, 500); !isUnexpectedEOF(err) {
			t.Fatalf("err = %v, want the decode cause wrapped", err)
		}
	})
}

// ── IsMostlyBlackBGRA ────────────────────────────────────────────────────────

// The 16-byte gate is strict on BOTH sides, the stride comes from
// pixelCount/1024 (not ×, and not one step up), every channel participates in
// the black test, and the 99.5% threshold is exact at its boundary.
func TestIsMostlyBlackBGRA_MutantPins(t *testing.T) {
	oneBright := make([]byte, 16)
	oneBright[0], oneBright[1], oneBright[2] = 255, 255, 255
	if IsMostlyBlackBGRA(oneBright) {
		t.Fatal("a 16-byte frame with a bright pixel is not black (len gate is < 16)")
	}
	short := make([]byte, 15)
	for i := range short {
		short[i] = 7
	}
	if !IsMostlyBlackBGRA(short) {
		t.Fatal("a 15-byte frame reports black (len gate is < 16)")
	}

	// 4K frame, only pixel 0 black: the sparse stride (pixelCount/1024) must
	// still sample the bright pixels — a ×1024 stride collapses to pixel 0.
	sparse := bgraFrame(64, 64, func(x, y int) [4]byte {
		if x == 0 && y == 0 {
			return [4]byte{0, 0, 0, 255}
		}
		return [4]byte{0, 0, 255, 255}
	})
	if IsMostlyBlackBGRA(sparse) {
		t.Fatal("a frame that is bright beyond pixel 0 is not black")
	}
	// 16 pixels with only pixel 1 bright: stride must stay 1 for small frames.
	tiny := bgraFrame(4, 4, func(x, y int) [4]byte {
		if x*4+y == 1 {
			return [4]byte{0, 0, 255, 255}
		}
		return [4]byte{0, 0, 0, 255}
	})
	if IsMostlyBlackBGRA(tiny) {
		t.Fatal("a frame whose only bright pixel sits at index 1 is not black (stride 1)")
	}

	// On a 4K frame the stride is pixelCount/1024 = 4: black on every 4th
	// pixel with bright pixels between the sampled lattice is still "mostly
	// black". A stride of 3 (1025) would sample the bright pixels and flip
	// the verdict.
	lattice := bgraFrame(64, 64, func(x, y int) [4]byte {
		if (y*64+x)%4 == 0 {
			return [4]byte{0, 0, 0, 255}
		}
		return [4]byte{0, 0, 255, 255}
	})
	if !IsMostlyBlackBGRA(lattice) {
		t.Fatal("a frame black on the whole /1024 stride lattice is mostly black")
	}

	// Each channel participates: a bright BLUE, GREEN, RED, or G+R frame is
	// not black.
	for _, px := range [][4]byte{{255, 0, 0, 255}, {0, 255, 0, 255}, {0, 0, 255, 255}, {0, 255, 255, 255}, {0, 0, 255, 0}} {
		frame := bgraFrame(2, 2, func(int, int) [4]byte { return px })
		if IsMostlyBlackBGRA(frame) {
			t.Fatalf("frame of %v is not black (all channels count)", px)
		}
	}

	// 99.5% is exact: 199/200 sampled black is black, 198/200 and 397/400 are
	// not.
	if !IsMostlyBlackBGRA(blackRatio(200, 199)) {
		t.Fatal("199/200 black is mostly black (the threshold is >=)")
	}
	if IsMostlyBlackBGRA(blackRatio(100, 99)) {
		t.Fatal("99/100 black is not mostly black")
	}
	if IsMostlyBlackBGRA(blackRatio(400, 397)) {
		t.Fatal("397/400 black is not mostly black")
	}
}

// blackRatio builds a frame with exactly black black pixels out of total,
// bright pixels at the tail (stride 1 over small counts).
func blackRatio(total, black int) []byte {
	buf := make([]byte, total*4)
	for i := black; i < total; i++ {
		off := i * 4
		buf[off], buf[off+1], buf[off+2] = 255, 255, 255
	}
	return buf
}

func decodeJPEG(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("jpeg decode: %v", err)
	}
	return img
}

func nrgbaAt(t *testing.T, img image.Image, x, y int) color.NRGBA {
	t.Helper()
	c, ok := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
	if !ok {
		t.Fatalf("pixel (%d,%d) = %T", x, y, img.At(x, y))
	}
	return c
}
