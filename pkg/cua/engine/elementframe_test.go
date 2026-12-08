package engine

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

// Ports of element_frame.rs's tests and capture.rs frame_geometry /
// is_mostly_black tests, plus image_utils resize/crop.

func TestScreenshotFrame_MapsScreenIntoDeliveredImage(t *testing.T) {
	// element at screen (144,150) size 100x40; screenshot origin (44,40), scale 0.5
	f := ScreenshotFrame([4]int32{144, 150, 244, 190}, 44, 40, 0.5)
	if f != [4]int32{50, 55, 50, 20} {
		t.Fatalf("screenshot_frame = %v, want [50 55 50 20]", f)
	}
}

func TestScreenshotFrame_PointFramesScaleToRetinaPixels(t *testing.T) {
	// Windows rects are integral, so the half-pixel case upstream exercises
	// (a fractional macOS point) bites here on downscales: (101-0)*0.5 = 50.5
	// rounds away from zero to 51.
	f := ScreenshotFrame([4]int32{101, 220, 131, 230}, 0, 0, 0.5)
	if f != [4]int32{51, 110, 15, 5} {
		t.Fatalf("screenshot_frame = %v, want [51 110 15 5]", f)
	}
}

func TestScreenshotFramesValid_DegenerateScaleAddsNothing(t *testing.T) {
	if ScreenshotFramesValid(0) {
		t.Fatal("zero scale is invalid")
	}
	if !ScreenshotFramesValid(0.5) {
		t.Fatal("0.5 is valid")
	}
}

func TestPublishFrameScale_OnlyForDownsizedCapture(t *testing.T) {
	scale, orig, ok := PublishFrameScale(1568, 2560)
	if !ok || scale != 1568.0/2560.0 || orig != 2560 {
		t.Fatalf("publish = %v %v %v", scale, orig, ok)
	}
	for _, c := range [][2]int{{1334, 1334}, {100, 0}} {
		if _, _, ok := PublishFrameScale(c[0], c[1]); ok {
			t.Fatalf("%d/%d must not publish", c[0], c[1])
		}
	}
}

func TestWindowFrameNoteNamesTheClickSpace(t *testing.T) {
	if !contains(WindowFrameNote, "screenshot_frame") || !contains(WindowFrameNote, "screen coordinates") {
		t.Fatal("frame note must name the coordinate spaces")
	}
}

// capture.rs frame_geometry tests.

func fgFromBounds(b [4]int32) (fg [4]int32, ok bool) {
	w, h := b[2]-b[0], b[3]-b[1]
	if w <= 0 || h <= 0 {
		return [4]int32{}, false
	}
	return b, true
}

// cropped ports FrameGeometry::cropped: shrink by 1px on each side, reject
// when the crop leaves the frame.
func fgCropped(frame, cropBounds [4]int32) [4]int32 {
	const inset = 1
	crop := [4]int32{cropBounds[0] + inset, cropBounds[1] + inset, cropBounds[2] - inset, cropBounds[3] - inset}
	w, h := crop[2]-crop[0], crop[3]-crop[1]
	if w <= 0 || h <= 0 {
		return frame
	}
	x, y := int64(crop[0])-int64(frame[0]), int64(crop[1])-int64(frame[1])
	fw, fh := int64(frame[2]-frame[0]), int64(frame[3]-frame[1])
	if x >= 0 && y >= 0 && x+int64(w) <= fw && y+int64(h) <= fh {
		return crop
	}
	return frame
}

func TestFrameGeometry_DWMCropMapsScreenPointToActualFrame(t *testing.T) {
	frame, ok := fgFromBounds([4]int32{-100, 20, 300, 320})
	if !ok {
		t.Fatal("frame")
	}
	crop := fgCropped(frame, [4]int32{-92, 20, 292, 312})
	// Crop rect (l,t,r,b) form; size 382x290 as upstream's FrameGeometry.
	want := [4]int32{-91, 21, 291, 311}
	if crop != want {
		t.Fatalf("crop = %v, want %v", crop, want)
	}
	if crop[2]-crop[0] != 382 || crop[3]-crop[1] != 290 {
		t.Fatalf("crop size = %dx%d, want 382x290", crop[2]-crop[0], crop[3]-crop[1])
	}
	// local_point checks
	if lp := localPoint(crop, -90, 22); lp == nil || lp[0] != 1 || lp[1] != 1 {
		t.Fatalf("local_point(-90,22) = %v", lp)
	}
	for _, p := range [][2]int32{{291, 22}, {-92, 22}, {-90, 311}, {-90, 20}} {
		if lp := localPoint(crop, p[0], p[1]); lp != nil {
			t.Fatalf("local_point(%d,%d) = %v, want nil", p[0], p[1], lp)
		}
	}
}

func TestFrameGeometry_FailedOrOutsideCropKeepsWindowRectOrigin(t *testing.T) {
	frame, ok := fgFromBounds([4]int32{100, -200, 500, 100})
	if !ok {
		t.Fatal("frame")
	}
	for _, b := range [][4]int32{
		{100, -200, 100, -200}, // degenerate → no crop (upstream's None)
		{0, 0, 100, 100},
		{100, -200, 600, 100},
		{100, -200, 101, -199},
	} {
		if got := fgCropped(frame, b); got != frame {
			t.Fatalf("crop %v changed the frame to %v", b, got)
		}
	}
	if lp := localPoint(frame, 100, -200); lp == nil || lp[0] != 0 || lp[1] != 0 {
		t.Fatalf("local_point origin = %v", lp)
	}
	if lp := localPoint(frame, 499, 99); lp == nil || lp[0] != 399 || lp[1] != 299 {
		t.Fatalf("local_point(499,99) = %v", lp)
	}
}

func TestFrameGeometry_ExtremeBoundsDoNotOverflow(t *testing.T) {
	if _, ok := fgFromBounds([4]int32{-2147483648, 0, 2147483647, 1}); ok {
		t.Fatal("overflowing bounds must not form a frame")
	}
	if _, ok := fgFromBounds([4]int32{0, 0, 1, 0}); ok {
		t.Fatal("zero height must not form a frame")
	}
}

func localPoint(frame [4]int32, x, y int32) *[2]float64 {
	lx, ly := int64(x)-int64(frame[0]), int64(y)-int64(frame[1])
	if lx >= 0 && ly >= 0 && lx < int64(frame[2]-frame[0]) && ly < int64(frame[3]-frame[1]) {
		return &[2]float64{float64(lx), float64(ly)}
	}
	return nil
}

// capture.rs is_mostly_black tests.

func bgraFrame(w, h int, fill func(x, y int) [4]byte) []byte {
	buf := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			px := fill(x, y)
			off := (y*w + x) * 4
			buf[off], buf[off+1], buf[off+2], buf[off+3] = px[0], px[1], px[2], px[3]
		}
	}
	return buf
}

func TestIsMostlyBlack(t *testing.T) {
	// All black (any alpha) → mostly black.
	if !IsMostlyBlackBGRA(bgraFrame(64, 64, func(int, int) [4]byte { return [4]byte{0, 0, 0, 255} })) {
		t.Fatal("opaque black must be mostly black")
	}
	if !IsMostlyBlackBGRA(bgraFrame(64, 64, func(int, int) [4]byte { return [4]byte{0, 0, 0, 0} })) {
		t.Fatal("transparent black must be mostly black")
	}
	// A frame whose sampled non-black share reaches 0.5% is preserved. The
	// sparse-sampling stride (pixelCount/1024) samples 1024 of the 4096
	// pixels here; 6 bright samples put black at 99.4%, under the threshold.
	dense := bgraFrame(4096, 4096, func(int, int) [4]byte { return [4]byte{0, 0, 0, 255} })
	for i := 0; i < 6; i++ {
		off := i * 16384 * 4
		dense[off], dense[off+1], dense[off+2] = 255, 255, 255
	}
	if IsMostlyBlackBGRA(dense) {
		t.Fatal("a frame with 6 bright sampled pixels is not mostly black")
	}
	// Malformed frames count as black.
	if !IsMostlyBlackBGRA(nil) || !IsMostlyBlackBGRA([]byte{1, 2, 3}) {
		t.Fatal("malformed frames must report black")
	}
	// Mostly bright content is not black.
	if IsMostlyBlackBGRA(bgraFrame(64, 64, func(int, int) [4]byte { return [4]byte{255, 255, 255, 255} })) {
		t.Fatal("white content is not black")
	}
}

// image_utils tests.

func encodeTestPNG(w, h int) []byte {
	img := imageNewRGBA(w, h)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func imageNewRGBA(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 128, 255})
		}
	}
	return img
}

func TestPNGDimensionsAndResize(t *testing.T) {
	src := encodeTestPNG(2560, 400)
	w, h, err := PNGDimensions(src)
	if err != nil || w != 2560 || h != 400 {
		t.Fatalf("dims = %d %d %v", w, h, err)
	}
	// resize_png_if_needed: fits → unchanged.
	if got, err := ResizePNGIfNeeded(src, 0); err != nil || !bytes.Equal(got, src) {
		t.Fatalf("maxDim 0 must return the bytes unchanged (%v)", err)
	}
	if got, err := ResizePNGIfNeeded(src, 3000); err != nil || !bytes.Equal(got, src) {
		t.Fatalf("fitting image must be unchanged")
	}
	// Long edge scaled down, aspect kept.
	got, err := ResizePNGIfNeeded(src, 1568)
	if err != nil {
		t.Fatalf("resize: %v", err)
	}
	nw, nh, err := PNGDimensions(got)
	if err != nil || nw != 1568 {
		t.Fatalf("resized dims = %d %d %v", nw, nh, err)
	}
	// 400 * 1568/2560, rounded to nearest — computed at run time so the
	// float conversion matches ResizedDimensions' arithmetic.
	scale := float64(1568) / float64(2560)
	wantH := int(float64(400)*scale + 0.5)
	if nh != wantH {
		t.Fatalf("resized height = %d, want %d", nh, wantH)
	}
}

func TestResizedDimensions(t *testing.T) {
	if w, h := ResizedDimensions(2560, 400, 1568); w != 1568 || h != 245 {
		t.Fatalf("resized = %d %d, want 1568 245", w, h)
	}
	// The formula itself scales by max_dim/max(w,h); the caller only invokes
	// it when NeedsResize said the image exceeded the cap.
	if w, h := ResizedDimensions(100, 100, 50); w != 50 || h != 50 {
		t.Fatalf("resized = %d %d, want 50 50", w, h)
	}
}

func TestNeedsResize(t *testing.T) {
	if NeedsResize(10, 10, 0) {
		t.Fatal("0 means native")
	}
	if !NeedsResize(2561, 10, 2560) || NeedsResize(10, 10, 2560) {
		t.Fatal("needs_resize table")
	}
}

func TestEncodeBGRAToPNG_RoundTrip(t *testing.T) {
	bgra := bgraFrame(4, 2, func(x, y int) [4]byte {
		return [4]byte{byte(x), byte(y), 128, 255} // B, G, R, A
	})
	pngBytes, err := EncodeBGRAToPNG(bgra, 4, 2)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	b := img.Bounds()
	if b.Dx() != 4 || b.Dy() != 2 {
		t.Fatalf("dims = %dx%d", b.Dx(), b.Dy())
	}
	// pixel (1,2)? h=2 so (2,1): R should be BGRA[off+2]=128, G=1*... check pixel (1,0):
	r, g, bb, a := img.At(1, 0).RGBA()
	if uint8(r>>8) != 128 || uint8(g>>8) != 0 || uint8(bb>>8) != 1 || uint8(a>>8) != 255 {
		t.Fatalf("pixel(1,0) = %d %d %d %d, want BGRA→RGBA 128/0/1/255", uint8(r>>8), uint8(g>>8), uint8(bb>>8), uint8(a>>8))
	}
	// length mismatch refused
	if _, err := EncodeBGRAToPNG(bgra[:10], 4, 2); err == nil {
		t.Fatal("length mismatch must error")
	}
}

func TestCropToJPEG_PaddingAndCap(t *testing.T) {
	src := encodeTestPNG(200, 200)
	// Region (50,50)-(150,150) → 20% padding each side → (30,30)-(170,170)
	crop, err := CropToJPEG(src, 50, 50, 150, 150, 500)
	if err != nil {
		t.Fatalf("crop: %v", err)
	}
	if crop.OutW != 140 || crop.OutH != 140 {
		t.Fatalf("crop = %dx%d, want 140x140", crop.OutW, crop.OutH)
	}
	if crop.OriginX != 30 || crop.OriginY != 30 {
		t.Fatalf("origin = %v %v", crop.OriginX, crop.OriginY)
	}
	if crop.ScaleInv != 1 {
		t.Fatalf("scale_inv = %v, want 1", crop.ScaleInv)
	}
	// Oversized crop scales down to the cap, height proportional.
	crop, err = CropToJPEG(src, 0, 0, 200, 200, 100)
	if err != nil {
		t.Fatalf("crop cap: %v", err)
	}
	if crop.OutW != 100 || crop.OutH != 100 {
		t.Fatalf("capped crop = %dx%d", crop.OutW, crop.OutH)
	}
	if crop.ScaleInv != 2 {
		t.Fatalf("scale_inv = %v, want 2", crop.ScaleInv)
	}
	// Padding clamps at the image edge.
	crop, err = CropToJPEG(src, 0, 0, 10, 10, 500)
	if err != nil || crop.OriginX != 0 || crop.OriginY != 0 {
		t.Fatalf("edge crop = %+v %v", crop, err)
	}
	// Degenerate region gets at least 1px.
	crop, err = CropToJPEG(src, 10, 10, 10, 10, 500)
	if err != nil || crop.OutW < 1 || crop.OutH < 1 {
		t.Fatalf("degenerate crop = %+v %v", crop, err)
	}
}
