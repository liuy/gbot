package engine

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"

	"golang.org/x/image/draw"
)

// PNG / JPEG helpers, port of cua-driver-core/src/image_utils.rs (the pieces
// the engine uses): PNG dimensions from the IHDR chunk, downscale-if-needed,
// BGRA→PNG encode, and zoom's crop-to-JPEG (cursor-overlay capture_utils.rs,
// 20% padding, 500px cap).

// PNGDimensions parses width and height from a PNG IHDR chunk.
func PNGDimensions(data []byte) (int, int, error) {
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, fmt.Errorf("png dimensions: %w", err)
	}
	return cfg.Width, cfg.Height, nil
}

// NeedsResize reports whether either dimension exceeds maxDim (0 = native).
func NeedsResize(w, h, maxDim int) bool {
	return maxDim != 0 && (w > maxDim || h > maxDim)
}

// ResizedDimensions scales the long edge down to maxDim, aspect kept, both
// dimensions at least 1.
func ResizedDimensions(w, h, maxDim int) (int, int) {
	scale := float64(maxDim) / float64(max(w, h))
	return max(int(float64(w)*scale+0.5), 1), max(int(float64(h)*scale+0.5), 1)
}

// ResizePNGIfNeeded downscales png bytes so neither dimension exceeds maxDim.
// If maxDim == 0 or the image already fits, the original bytes come back.
func ResizePNGIfNeeded(pngBytes []byte, maxDim int) ([]byte, error) {
	if maxDim == 0 {
		return pngBytes, nil
	}
	w, h, err := PNGDimensions(pngBytes)
	if err != nil {
		return nil, err
	}
	if !NeedsResize(w, h, maxDim) {
		return pngBytes, nil
	}
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return nil, fmt.Errorf("decode for resize: %w", err)
	}
	newW, newH := ResizedDimensions(w, h, maxDim)
	dst := image.NewRGBA(image.Rect(0, 0, newW, newH))
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, img.Bounds(), draw.Over, nil)
	var out bytes.Buffer
	if err := png.Encode(&out, dst); err != nil {
		return nil, fmt.Errorf("encode resize: %w", err)
	}
	return out.Bytes(), nil
}

// EncodeBGRAToPNG packs top-down BGRA pixels into a PNG.
func EncodeBGRAToPNG(bgra []byte, w, h int) ([]byte, error) {
	if len(bgra) != w*h*4 {
		return nil, fmt.Errorf("bgra buffer is %d bytes, want %d for %dx%d", len(bgra), w*h*4, w, h)
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		row := bgra[y*w*4 : (y+1)*w*4]
		dst := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for x := 0; x < w; x++ {
			dst[x*4+0] = row[x*4+2]
			dst[x*4+1] = row[x*4+1]
			dst[x*4+2] = row[x*4+0]
			dst[x*4+3] = row[x*4+3]
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return nil, fmt.Errorf("encode png: %w", err)
	}
	return out.Bytes(), nil
}

// ImageDimensionLimits resolve the screenshot long-edge limit for one
// capture: the canonical per-call value overrides everything, including 0
// for native; the legacy field caps the configured default when the
// canonical field is omitted (image_utils.rs ImageDimensionLimits::resolve).
type ImageDimensionLimits struct {
	Configured         int
	LegacyMaxDimension int // 0 = absent
	MaxImageDimension  int // -1 = absent
}

// Resolve returns the effective long-edge cap (0 = native).
func (l ImageDimensionLimits) Resolve() int {
	if l.MaxImageDimension >= 0 {
		return l.MaxImageDimension
	}
	limit := l.Configured
	if l.LegacyMaxDimension > 0 && (limit == 0 || l.LegacyMaxDimension < limit) {
		limit = l.LegacyMaxDimension
	}
	return limit
}

// CropResult carries a zoom crop's bytes and the coordinate metadata that
// translates zoom-image pixels back to full-window pixels.
type CropResult struct {
	JPEG    []byte
	OutW    int
	OutH    int
	OriginX float64
	OriginY float64
	// ScaleInv is the inverse of the resize scale (cw / outW); multiply a
	// zoom-image X by it to get the full-window offset from origin. 1.0 when
	// no downscale was applied.
	ScaleInv float64
}

// CropToJPEG decodes a PNG, crops to the given region with 20% padding on
// all sides, optionally scales down to maxWidth, and re-encodes as JPEG
// (cursor-overlay crop_png_to_jpeg).
func CropToJPEG(pngBytes []byte, x1, y1, x2, y2 float64, maxWidth int) (*CropResult, error) {
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return nil, fmt.Errorf("decode for crop: %w", err)
	}
	bounds := img.Bounds()
	imgW, imgH := bounds.Dx(), bounds.Dy()
	// Region dimensions (at least 1px to avoid divide-by-zero).
	rw := max(x2-x1, 1)
	rh := max(y2-y1, 1)
	// 20% outward padding on each side.
	padX := rw * 0.20
	padY := rh * 0.20
	cx1 := clampInt(int(max(x1-padX, 0)), 0, imgW)
	cy1 := clampInt(int(max(y1-padY, 0)), 0, imgH)
	cx2 := clampInt(int(min(x2+padX, float64(imgW))), 0, imgW)
	cy2 := clampInt(int(min(y2+padY, float64(imgH))), 0, imgH)
	cw := max(cx2-cx1, 1)
	ch := max(cy2-cy1, 1)
	cropped := image.NewRGBA(image.Rect(0, 0, cw, ch))
	draw.Draw(cropped, cropped.Bounds(), img, bounds.Min.Add(image.Pt(cx1, cy1)), draw.Src)

	outW, outH := cw, ch
	var scaled image.Image = cropped
	if cw > maxWidth {
		scale := float64(maxWidth) / float64(cw)
		newH := max(int(float64(ch)*scale+0.5), 1)
		dst := image.NewRGBA(image.Rect(0, 0, maxWidth, newH))
		draw.CatmullRom.Scale(dst, dst.Bounds(), cropped, cropped.Bounds(), draw.Over, nil)
		scaled = dst
		outW, outH = maxWidth, newH
	}
	scaleInv := float64(cw) / float64(outW) // 1.0 if no resize
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, scaled, nil); err != nil {
		return nil, fmt.Errorf("encode jpeg: %w", err)
	}
	return &CropResult{
		JPEG:     buf.Bytes(),
		OutW:     outW,
		OutH:     outH,
		OriginX:  float64(cx1),
		OriginY:  float64(cy1),
		ScaleInv: scaleInv,
	}, nil
}

// IsMostlyBlackBGRA is capture.rs is_mostly_black_bgra: after GetDIBits we
// have BGRA bytes; if essentially every sampled pixel is black (B+G+R == 0,
// alpha ignored), treat the capture as "PrintWindow didn't render this
// surface". Sparse sampling (every 64th pixel at least) keeps it cheap on 4K
// windows; > 99.5% black is the threshold.
func IsMostlyBlackBGRA(bgra []byte) bool {
	if len(bgra) < 16 {
		return true
	}
	pixelCount := len(bgra) / 4
	if pixelCount == 0 {
		return true
	}
	stride := max(pixelCount/1024, 1)
	sampled := 0
	black := 0
	for i := 0; i < pixelCount; i += stride {
		off := i * 4
		if bgra[off] == 0 && bgra[off+1] == 0 && bgra[off+2] == 0 {
			black++
		}
		sampled++
	}
	return sampled > 0 && black*200 >= sampled*199
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
