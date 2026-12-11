//go:build windows

// Package capture is the GDI capture layer: PrintWindow with
// PW_RENDERFULLCONTENT, the BitBlt fallback, the DWM extended-frame crop
// with the 1px inset, GetDIBits 32bpp top-down, and the screen-region BitBlt
// fallback for the mostly-black DirectComposition surfaces PrintWindow
// cannot reach (CUA-542). GDI only: DXGI Desktop Duplication and WGC are not
// ported.
package capture

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/liuy/gbot/pkg/cua/engine"
	"github.com/liuy/gbot/pkg/cua/engine/win32"
)

var (
	user32                     = windows.NewLazySystemDLL("user32.dll")
	gdi32                      = windows.NewLazySystemDLL("gdi32.dll")
	dwmapi                     = windows.NewLazySystemDLL("dwmapi.dll")
	procGetDC                  = user32.NewProc("GetDC")
	procGetWindowDC            = user32.NewProc("GetWindowDC")
	procReleaseDC              = user32.NewProc("ReleaseDC")
	procCreateCompatibleDC     = gdi32.NewProc("CreateCompatibleDC")
	procCreateCompatibleBitmap = gdi32.NewProc("CreateCompatibleBitmap")
	procSelectObject           = gdi32.NewProc("SelectObject")
	procDeleteObject           = gdi32.NewProc("DeleteObject")
	procDeleteDC               = gdi32.NewProc("DeleteDC")
	procBitBlt                 = gdi32.NewProc("BitBlt")
	procGetDIBits              = gdi32.NewProc("GetDIBits")
	procPrintWindow            = user32.NewProc("PrintWindow")
	procGetWindowRect          = user32.NewProc("GetWindowRect")
	procIsIconic               = user32.NewProc("IsIconic")
	procGetSystemMetrics       = user32.NewProc("GetSystemMetrics")
	procGetWindowLongPtrW      = user32.NewProc("GetWindowLongPtrW")
	procGetAncestor            = user32.NewProc("GetAncestor")
	// EnumDisplayMonitors is a USER32 export, not GDI32 — a wrong DLL here
	// once panicked the LazyProc lookup inside the screen-region fallback
	// and killed the daemon (2026-12-11: capturing a Windows Terminal-hosted
	// console window, the only path that reaches monitorBounds).
	procEnumDisplayMonitors   = user32.NewProc("EnumDisplayMonitors")
	procDwmGetWindowAttribute = dwmapi.NewProc("DwmGetWindowAttribute")
)

const (
	pwRenderFullContent      = 2 // PRINT_WINDOW_FLAGS(2)
	srccopy                  = 0x00CC0020
	biRGB                    = 0
	dibRGBColors             = 0
	dwmwaExtendedFrameBounds = 9
	dwmwaCloaked             = 14
	gwlExStyle               = ^uintptr(19) // -20, two's complement (GetWindowLongPtrW)
	wsExLayered              = 0x00080000
	gaRoot                   = 2
	smCXScreen               = 0
	smCYScreen               = 1
)

type rect struct{ Left, Top, Right, Bottom int32 }

type bitmapInfoHeader struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type rgbQuad struct{ Blue, Green, Red, Reserved byte }

type bitmapInfo struct {
	Header bitmapInfoHeader
	Colors [1]rgbQuad
}

// bounds is one (l, t, r, b) rectangle in screen coordinates.
type bounds = [4]int32

// frameGeometry is capture.rs FrameGeometry.
type frameGeometry struct {
	Left, Top, Width, Height int32
}

func frameFromBounds(l, t, r, b int32) (frameGeometry, bool) {
	w := r - l
	h := b - t
	if w <= 0 || h <= 0 {
		return frameGeometry{}, false
	}
	return frameGeometry{Left: l, Top: t, Width: w, Height: h}, true
}

// cropped ports FrameGeometry::cropped: shrink the DWM frame by 1px on each
// side; a crop that leaves the frame (or fails) keeps the window rect.
func (g frameGeometry) cropped(dwmBounds *bounds) frameGeometry {
	if dwmBounds == nil {
		return g
	}
	b := *dwmBounds
	crop, ok := frameFromBounds(b[0]+1, b[1]+1, b[2]-1, b[3]-1)
	if !ok {
		return g
	}
	x := int64(crop.Left) - int64(g.Left)
	y := int64(crop.Top) - int64(g.Top)
	if x >= 0 && y >= 0 &&
		x+int64(crop.Width) <= int64(g.Width) &&
		y+int64(crop.Height) <= int64(g.Height) {
		return crop
	}
	return g
}

// localPoint ports FrameGeometry::local_point.
func (g frameGeometry) localPoint(x, y int32) (float64, float64, bool) {
	lx := int64(x) - int64(g.Left)
	ly := int64(y) - int64(g.Top)
	if lx >= 0 && ly >= 0 && lx < int64(g.Width) && ly < int64(g.Height) {
		return float64(lx), float64(ly), true
	}
	return 0, 0, false
}

// windowGeometry ports capture.rs window_geometry: GetWindowRect plus the
// best-effort DWM extended-frame bounds.
func windowGeometry(hwnd uint64) (frameGeometry, *bounds, error) {
	var wr rect
	hr, _, _ := procGetWindowRect.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&wr)))
	if int32(hr) == 0 {
		return frameGeometry{}, nil, fmt.Errorf("GetWindowRect failed for 0x%x", hwnd)
	}
	geometry, ok := frameFromBounds(wr.Left, wr.Top, wr.Right, wr.Bottom)
	if !ok {
		return frameGeometry{}, nil, fmt.Errorf("window has invalid bounds")
	}
	var dwm rect
	hr, _, _ = procDwmGetWindowAttribute.Call(
		uintptr(hwnd),
		uintptr(dwmwaExtendedFrameBounds),
		uintptr(unsafe.Pointer(&dwm)),
		uintptr(unsafe.Sizeof(dwm)),
	)
	if int32(hr) < 0 {
		return geometry, nil, nil
	}
	b := bounds{dwm.Left, dwm.Top, dwm.Right, dwm.Bottom}
	return geometry, &b, nil
}

// WindowCaptureOrigin ports capture.rs window_capture_origin: the cropped
// frame's top-left, the bitmap_to_screen input origin.
func WindowCaptureOrigin(hwnd uint64) (int32, int32, bool) {
	geometry, dwm, err := windowGeometry(hwnd)
	if err != nil {
		return 0, 0, false
	}
	geometry = geometry.cropped(dwm)
	return geometry.Left, geometry.Top, true
}

// isMostlyBlackBGRA is capture.rs is_mostly_black_bgra (see
// engine.IsMostlyBlackBGRA — same heuristic, shared tests).
func isMostlyBlackBGRA(bgra []byte) bool { return engine.IsMostlyBlackBGRA(bgra) }

// CaptureWindow ports screenshot_window_bytes_with_occlusion_unsafe's GDI
// ladder (iconic refusal → PrintWindow → DWM crop → mostly-black →
// screen-region BitBlt fallback) and returns BGRA pixels + the crop
// geometry. The occluded flag means the screen-region fallback ran AND
// another window visibly covered the target — the bitmap shows the covering
// window's pixels, and the caller attaches the warning.
func CaptureWindow(hwnd uint64) ([]byte, int32, int32, frameGeometry, bool, error) {
	// Bail loudly on minimized (iconic) windows BEFORE any capture path:
	// GetWindowRect on an iconic HWND returns the off-screen sentinel and
	// PrintWindow paints nothing — an all-black ~160x28 PNG that wastes
	// model turns retrying (upstream #1973). ErrIconic rides the engine's
	// typed refusal.
	if iconic(hwnd) {
		return nil, 0, 0, frameGeometry{}, false, fmt.Errorf(
			"%w: cannot capture minimized window 0x%x: it has no rendered content. "+
				"Call bring_to_front with this window_id to restore it first. The PrintWindow "+
				"GDI path and the screen-region BitBlt fallback both return an all-black bitmap "+
				"for iconic windows.", engine.ErrIconic, hwnd)
	}
	// WS_EX_LAYERED windows are not drawn through the ordinary GDI window
	// surface; PrintWindow on them has been seen to kill the process
	// (upstream #5783). Skip straight to the screen-region read.
	if layered(hwnd) {
		pix, fw, fh, geo, terr := screenshotViaScreenRegion(hwnd)
		if terr != nil {
			return nil, 0, 0, frameGeometry{}, false, fmt.Errorf(
				"layered window 0x%x: desktop-region fallback failed: %w", hwnd, terr)
		}
		return pix, fw, fh, geo, targetIsObscured(hwnd), nil
	}

	pix, fw, fh, geo, primaryErr := screenshotViaPrintWindow(hwnd)
	if primaryErr == nil {
		return pix, fw, fh, geo, false, nil
	}

	// The screen-region BitBlt fallback: DirectComposition-backed UWP /
	// WinUI3 surfaces render straight to the GPU compositor and have no GDI
	// back buffer for PrintWindow to copy from — the result is all-black
	// (CUA-542). Works when the window is on-screen and not covered.
	pix, fw, fh, geo, terr := screenshotViaScreenRegion(hwnd)
	if terr != nil {
		return nil, 0, 0, frameGeometry{}, false, fmt.Errorf(
			"%w; desktop-region fallback failed: %v", primaryErr, terr)
	}
	return pix, fw, fh, geo, targetIsObscured(hwnd), nil
}

func iconic(hwnd uint64) bool {
	v, _, _ := procIsIconic.Call(uintptr(hwnd))
	return v != 0
}

func layered(hwnd uint64) bool {
	style, _, _ := procGetWindowLongPtrW.Call(uintptr(hwnd), uintptr(gwlExStyle))
	return uintptr(int32(style))&wsExLayered != 0
}

// screenshotViaPrintWindow ports screenshot_window_bytes_with_occlusion_unsafe's
// primary path: whole-window buffer (GetWindowRect — VCL puts dialog button
// strips OUTSIDE the client area), PrintWindow with PW_RENDERFULLCONTENT,
// BitBlt when PrintWindow fails, GetDIBits 32bpp top-down, then the DWM
// extended-frame crop with the 1px inset that removes the Win11 rounded-
// corner hairline. A mostly-black result routes to the screen-region
// fallback by the caller.
func screenshotViaPrintWindow(hwnd uint64) ([]byte, int32, int32, frameGeometry, error) {
	geometry, dwmBounds, err := windowGeometry(hwnd)
	if err != nil {
		return nil, 0, 0, frameGeometry{}, err
	}
	w, h := geometry.Width, geometry.Height

	screenDC, _, _ := procGetWindowDC.Call(uintptr(hwnd))
	if screenDC == 0 {
		return nil, 0, 0, frameGeometry{}, fmt.Errorf("GetWindowDC failed for 0x%x", hwnd)
	}
	memDC, _, _ := procCreateCompatibleDC.Call(screenDC)
	bitmap, _, _ := procCreateCompatibleBitmap.Call(screenDC, uintptr(w), uintptr(h))
	oldBitmap, _, _ := procSelectObject.Call(memDC, bitmap)

	pwOK, _, _ := procPrintWindow.Call(uintptr(hwnd), memDC, uintptr(pwRenderFullContent))
	if pwOK == 0 {
		// PrintWindow failed — BitBlt the window DC directly (both are
		// BOOL-returning APIs: failure = r1 == 0).
		bltOK, _, _ := procBitBlt.Call(memDC, 0, 0, uintptr(w), uintptr(h), screenDC, 0, 0, uintptr(srccopy))
		if bltOK == 0 {
			releaseCaptureObjects(bitmap, memDC, screenDC, uintptr(hwnd))
			return nil, 0, 0, frameGeometry{}, fmt.Errorf("window capture: PrintWindow and BitBlt both failed for 0x%x", hwnd)
		}
	}

	var bmi bitmapInfo
	bmi.Header = bitmapInfoHeader{
		BiSize:        uint32(unsafe.Sizeof(bmi.Header)),
		BiWidth:       w,
		BiHeight:      -h, // top-down
		BiPlanes:      1,
		BiBitCount:    32,
		BiCompression: biRGB,
		BiSizeImage:   uint32(w * h * 4),
	}
	pixelCount := int(w) * int(h)
	pixels := make([]byte, pixelCount*4)
	// GetDIBits requires the bitmap deselected from every DC.
	procSelectObject.Call(memDC, oldBitmap)
	copied, _, _ := procGetDIBits.Call(
		memDC, bitmap, 0, uintptr(h),
		uintptr(unsafe.Pointer(&pixels[0])),
		uintptr(unsafe.Pointer(&bmi)),
		uintptr(dibRGBColors),
	)
	releaseCaptureObjects(bitmap, memDC, screenDC, uintptr(hwnd))

	if int32(copied) != h {
		return nil, 0, 0, frameGeometry{}, fmt.Errorf("window capture: GetDIBits copied %d of %d scanlines", int32(copied), h)
	}

	// Crop to the DWM extended-frame bounds (minus the shadow margin
	// PrintWindow does not paint), best-effort: a failed DWM call keeps the
	// full-window bitmap.
	croppedGeometry := geometry.cropped(dwmBounds)
	if croppedGeometry != geometry {
		offX := croppedGeometry.Left - geometry.Left
		offY := croppedGeometry.Top - geometry.Top
		strideFull := int(w) * 4
		strideCrop := int(croppedGeometry.Width) * 4
		cropped := make([]byte, int(croppedGeometry.Width)*int(croppedGeometry.Height)*4)
		for row := 0; row < int(croppedGeometry.Height); row++ {
			src := (int(offY)+row)*strideFull + int(offX)*4
			dst := row * strideCrop
			copy(cropped[dst:dst+strideCrop], pixels[src:src+strideCrop])
		}
		pixels, w, h = cropped, croppedGeometry.Width, croppedGeometry.Height
		geometry = croppedGeometry
	}

	if isMostlyBlackBGRA(pixels) {
		// CUA-542: the all-black bitmap DirectComposition surfaces leave.
		// Route to the screen-region fallback by the caller.
		return pixels, w, h, geometry, fmt.Errorf(
			"PrintWindow returned a mostly-black bitmap for 0x%x (DirectComposition surface?)", hwnd)
	}
	return pixels, w, h, geometry, nil
}

func releaseCaptureObjects(bitmap, memDC, screenDC, hwnd uintptr) {
	procDeleteObject.Call(bitmap)
	procDeleteDC.Call(memDC)
	procReleaseDC.Call(hwnd, screenDC)
}

// monitorEnum is one monitorBounds call's accumulator; the callback receives
// its address as EnumDisplayMonitors' dwData (the thunk itself is
// package-level: syscall.NewCallback thunks are never reclaimed).
type monitorEnum struct {
	out []bounds
}

var monitorEnumCB = syscall.NewCallback(func(_, _ uintptr, rectPtr *rect, lparam unsafe.Pointer) uintptr {
	st := (*monitorEnum)(lparam)
	if rectPtr != nil {
		st.out = append(st.out, bounds{rectPtr.Left, rectPtr.Top, rectPtr.Right, rectPtr.Bottom})
	}
	return 1
})

// monitorBounds is capture.rs monitor_bounds: every display's rectangle.
func monitorBounds() []bounds {
	st := &monitorEnum{}
	procEnumDisplayMonitors.Call(0, 0, monitorEnumCB, uintptr(unsafe.Pointer(st)))
	return st.out
}

// monitorsCover ports monitors_cover: every pixel of target lies on some
// monitor. The virtual screen's bounding box is not enough — staggered
// monitors leave gaps BitBlt reads as black — so the union is tested cell by
// cell over the clipped edges.
func monitorsCover(target bounds, monitors []bounds) bool {
	left, top, right, bottom := target[0], target[1], target[2], target[3]
	if left >= right || top >= bottom {
		return false
	}
	var clipped []bounds
	for _, m := range monitors {
		l, t := max(m[0], left), max(m[1], top)
		r, b := min(m[2], right), min(m[3], bottom)
		if l < r && t < b {
			clipped = append(clipped, bounds{l, t, r, b})
		}
	}
	if len(clipped) == 0 {
		return false
	}
	xs := edgeSet(clipped, 0, 2, left, right)
	ys := edgeSet(clipped, 1, 3, top, bottom)
	for i := 0; i+1 < len(xs); i++ {
		for j := 0; j+1 < len(ys); j++ {
			x0, x1 := xs[i], xs[i+1]
			y0, y1 := ys[j], ys[j+1]
			covered := false
			for _, m := range clipped {
				if m[0] <= x0 && x1 <= m[2] && m[1] <= y0 && y1 <= m[3] {
					covered = true
					break
				}
			}
			if !covered {
				return false
			}
		}
	}
	return true
}

// edgeSet collects the coordinate edges of the clipped monitors plus the
// target's bounds, sorted and deduplicated.
func edgeSet(clipped []bounds, lo, hi int, low, high int32) []int32 {
	set := map[int32]bool{low: true, high: true}
	for _, m := range clipped {
		set[m[lo]] = true
		set[m[hi]] = true
	}
	out := make([]int32, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// targetIsObscured ports target_is_obscured: sample WindowFromPoint at the
// target's center + four corners (2px inset); two or more samples returning
// a foreign root mean real content is being covered. One corner covered can
// be a layered overlay that is not opaque over the content.
func targetIsObscured(target uint64) bool {
	if target == 0 {
		return false
	}
	var wr rect
	hr, _, _ := procGetWindowRect.Call(uintptr(target), uintptr(unsafe.Pointer(&wr)))
	if int32(hr) == 0 {
		return false
	}
	w, h := wr.Right-wr.Left, wr.Bottom-wr.Top
	if w <= 4 || h <= 4 {
		return false
	}
	pts := [5][2]int32{
		{wr.Left + 2, wr.Top + 2},
		{wr.Right - 3, wr.Top + 2},
		{wr.Left + 2, wr.Bottom - 3},
		{wr.Right - 3, wr.Bottom - 3},
		{(wr.Left + wr.Right) / 2, (wr.Top + wr.Bottom) / 2},
	}
	targetRoot, _, _ := procGetAncestor.Call(uintptr(target), uintptr(gaRoot))
	covered := 0
	for _, p := range pts {
		owner := win32.WindowFromPoint(p[0], p[1])
		if owner == 0 {
			continue
		}
		ownerRoot, _, _ := procGetAncestor.Call(uintptr(owner), uintptr(gaRoot))
		if ownerRoot != targetRoot {
			covered++
		}
	}
	return covered >= 2
}

// screenshotViaScreenRegion ports screenshot_via_screen_region: BitBlt the
// desktop DC over the window's cropped on-screen bounds. Works for UWP /
// WinUI3 / DirectComposition surfaces PrintWindow cannot reach, as long as
// the window is on-screen. Under Per-Monitor V2 the coordinates are already
// physical pixels on both sides (issue #1879: scaling by DPI/96 would
// oversize the region).
func screenshotViaScreenRegion(hwnd uint64) ([]byte, int32, int32, frameGeometry, error) {
	geometry, dwmBounds, err := windowGeometry(hwnd)
	if err != nil {
		return nil, 0, 0, frameGeometry{}, fmt.Errorf("screen-region fallback: %w", err)
	}
	// Match PrintWindow's DWM crop and the bitmap_to_screen input mapping:
	// the raw GetWindowRect would include invisible shadow margins and shift
	// clicks derived from the screenshot.
	geometry = geometry.cropped(dwmBounds)
	w, h := geometry.Width, geometry.Height
	target := bounds{geometry.Left, geometry.Top, geometry.Left + w, geometry.Top + h}
	if !monitorsCover(target, monitorBounds()) {
		return nil, 0, 0, frameGeometry{}, fmt.Errorf(
			"screen-region fallback: window is partly off-screen; bring it fully on-screen first")
	}

	screenDC, _, _ := procGetDC.Call(0)
	if screenDC == 0 {
		return nil, 0, 0, frameGeometry{}, fmt.Errorf("screen-region fallback: GetDC(NULL) failed")
	}
	memDC, _, _ := procCreateCompatibleDC.Call(screenDC)
	bitmap, _, _ := procCreateCompatibleBitmap.Call(screenDC, uintptr(w), uintptr(h))
	oldBitmap, _, _ := procSelectObject.Call(memDC, bitmap)

	bltOK, _, _ := procBitBlt.Call(memDC, 0, 0, uintptr(w), uintptr(h), screenDC,
		uintptr(geometry.Left), uintptr(geometry.Top), uintptr(srccopy))

	var bmi bitmapInfo
	bmi.Header = bitmapInfoHeader{
		BiSize:        uint32(unsafe.Sizeof(bmi.Header)),
		BiWidth:       w,
		BiHeight:      -h,
		BiPlanes:      1,
		BiBitCount:    32,
		BiCompression: biRGB,
		BiSizeImage:   uint32(w * h * 4),
	}
	pixels := make([]byte, int(w)*int(h)*4)
	procSelectObject.Call(memDC, oldBitmap)
	copied, _, _ := procGetDIBits.Call(memDC, bitmap, 0, uintptr(h),
		uintptr(unsafe.Pointer(&pixels[0])), uintptr(unsafe.Pointer(&bmi)), uintptr(dibRGBColors))

	procDeleteObject.Call(bitmap)
	procDeleteDC.Call(memDC)
	procReleaseDC.Call(0, screenDC)

	if int32(bltOK) == 0 {
		return nil, 0, 0, frameGeometry{}, fmt.Errorf("screen-region fallback: BitBlt failed")
	}
	if int32(copied) != h {
		return nil, 0, 0, frameGeometry{}, fmt.Errorf(
			"screen-region fallback: GetDIBits copied %d of %d scanlines", int32(copied), h)
	}
	return pixels, w, h, geometry, nil
}

// CaptureScreen ports screenshot_display_bytes' GDI path: the primary
// display at native size, BitBlt + GetDIBits. ScaleFactor rides
// GetDpiForSystem/96 (the get_desktop_state structured field).
func CaptureScreen() ([]byte, int32, int32, float64, error) {
	wm, _, _ := procGetSystemMetrics.Call(uintptr(smCXScreen))
	hm, _, _ := procGetSystemMetrics.Call(uintptr(smCYScreen))
	w, h := int32(wm), int32(hm)
	if w <= 0 || h <= 0 {
		return nil, 0, 0, 0, fmt.Errorf("Could not get screen metrics")
	}
	scaleFactor := systemScaleFactor()

	screenDC, _, _ := procGetDC.Call(0)
	if screenDC == 0 {
		return nil, 0, 0, 0, fmt.Errorf("GetDC(NULL) failed")
	}
	memDC, _, _ := procCreateCompatibleDC.Call(screenDC)
	bitmap, _, _ := procCreateCompatibleBitmap.Call(screenDC, uintptr(w), uintptr(h))
	oldBitmap, _, _ := procSelectObject.Call(memDC, bitmap)
	bltOK, _, _ := procBitBlt.Call(memDC, 0, 0, uintptr(w), uintptr(h), screenDC, 0, 0, uintptr(srccopy))

	var bmi bitmapInfo
	bmi.Header = bitmapInfoHeader{
		BiSize:        uint32(unsafe.Sizeof(bmi.Header)),
		BiWidth:       w,
		BiHeight:      -h,
		BiPlanes:      1,
		BiBitCount:    32,
		BiCompression: biRGB,
		BiSizeImage:   uint32(w * h * 4),
	}
	pixels := make([]byte, int(w)*int(h)*4)
	procSelectObject.Call(memDC, oldBitmap)
	copied, _, _ := procGetDIBits.Call(memDC, bitmap, 0, uintptr(h),
		uintptr(unsafe.Pointer(&pixels[0])), uintptr(unsafe.Pointer(&bmi)), uintptr(dibRGBColors))

	procDeleteObject.Call(bitmap)
	procDeleteDC.Call(memDC)
	procReleaseDC.Call(0, screenDC)

	if int32(bltOK) == 0 {
		return nil, 0, 0, 0, fmt.Errorf("desktop capture: BitBlt failed")
	}
	if int32(copied) != h {
		return nil, 0, 0, 0, fmt.Errorf("desktop capture: GetDIBits copied %d of %d scanlines", int32(copied), h)
	}
	return pixels, w, h, scaleFactor, nil
}

var (
	procGetDpiForSystem = windows.NewLazySystemDLL("user32.dll").NewProc("GetDpiForSystem")
)

// systemScaleFactor is GetDpiForSystem/96 (0 → 1.0, get_desktop_state.rs).
func systemScaleFactor() float64 {
	dpi, _, _ := procGetDpiForSystem.Call()
	if dpi == 0 {
		return 1.0
	}
	return float64(dpi) / 96.0
}
