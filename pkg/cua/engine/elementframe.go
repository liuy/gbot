package engine

import "math"

// Element rectangles in the two coordinate spaces a caller uses, port of
// element_frame.rs. `frame` is the element's rectangle in screen coordinates
// (the space of desktop-scope actions); `screenshot_frame` is the same
// rectangle in pixels of the window screenshot returned by the same response
// — the space of window-local pointer x/y.

// ScreenshotFrame is one element's rectangle in screenshot pixels:
// x/y are round((screen - origin) * scale), w/h are round(size * scale).
func ScreenshotFrame(frame [4]int32, originX, originY, scale float64) [4]int32 {
	l, t, r, b := float64(frame[0]), float64(frame[1]), float64(frame[2]), float64(frame[3])
	return [4]int32{
		int32(math.Round((l - originX) * scale)),
		int32(math.Round((t - originY) * scale)),
		int32(math.Round((r - l) * scale)),
		int32(math.Round((b - t) * scale)),
	}
}

// WithScreenshotFrames reports whether screenshot frames should be attached:
// only for a finite, positive scale (upstream with_screenshot_frames guard).
func ScreenshotFramesValid(scale float64) bool {
	return !math.IsInf(scale, 0) && !math.IsNaN(scale) && scale > 0
}

// PublishFrameScale reports the delivered/captured ratio fields when the
// capture was downsized: a caller that reads no frame_scale can take
// screenshot pixels as window pixels. Returns (scale, originalWidth, publish).
func PublishFrameScale(deliveredWidth, capturedWidth int) (float64, int, bool) {
	if capturedWidth > 0 && deliveredWidth < capturedWidth {
		return float64(deliveredWidth) / float64(capturedWidth), capturedWidth, true
	}
	return 0, 0, false
}

// WindowFrameNote is the coordinate-space note on a window read (element_frame.rs
// WINDOW_FRAME_NOTE), naming the window-local pointer tools this engine
// serves (click with its button / count shapes, and scroll).
const WindowFrameNote = "x/y for click / scroll on this window are pixels of " +
	"THIS screenshot (window-local, 0..screenshot_width x 0..screenshot_height), as is each " +
	"element's screenshot_frame; an element's frame is in screen coordinates, so pass the " +
	"centre of its screenshot_frame, not of its frame, as x/y. frame_scale < 1 says the window " +
	"was downsized to this screenshot. window_bounds is where it sits on the screen."
