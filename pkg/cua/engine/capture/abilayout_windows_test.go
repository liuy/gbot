//go:build windows

package capture

import (
	"testing"
	"unsafe"
)

// The package's hand-declared syscall structs pinned against the wingdi.h
// amd64 layouts. GetDIBits reads the BITMAPINFO the struct's address points
// at (biSize inside it drives the decode), DwmGetWindowAttribute's
// cbAttribute counts BYTES of the RECT out-buffer, and the
// EnumDisplayMonitors callback dereferences LPRECT — every one of those
// breaks if these drift.

func TestCaptureABILayout(t *testing.T) {
	var (
		hdr bitmapInfoHeader
		q   rgbQuad
		bi  bitmapInfo
		r   rect
	)
	pins := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		// BITMAPINFOHEADER: biSize must equal 40.
		{"bitmapInfoHeader.sizeof", unsafe.Sizeof(hdr), 40},
		{"bitmapInfoHeader.BiSize", unsafe.Offsetof(hdr.BiSize), 0},
		{"bitmapInfoHeader.BiWidth", unsafe.Offsetof(hdr.BiWidth), 4},
		{"bitmapInfoHeader.BiHeight", unsafe.Offsetof(hdr.BiHeight), 8},
		{"bitmapInfoHeader.BiPlanes", unsafe.Offsetof(hdr.BiPlanes), 12},
		{"bitmapInfoHeader.BiBitCount", unsafe.Offsetof(hdr.BiBitCount), 14},
		{"bitmapInfoHeader.BiCompression", unsafe.Offsetof(hdr.BiCompression), 16},
		{"bitmapInfoHeader.BiSizeImage", unsafe.Offsetof(hdr.BiSizeImage), 20},
		{"bitmapInfoHeader.BiXPelsPerMeter", unsafe.Offsetof(hdr.BiXPelsPerMeter), 24},
		{"bitmapInfoHeader.BiYPelsPerMeter", unsafe.Offsetof(hdr.BiYPelsPerMeter), 28},
		{"bitmapInfoHeader.BiClrUsed", unsafe.Offsetof(hdr.BiClrUsed), 32},
		{"bitmapInfoHeader.BiClrImportant", unsafe.Offsetof(hdr.BiClrImportant), 36},

		{"rgbQuad.sizeof", unsafe.Sizeof(q), 4},
		// BITMAPINFO = header + 1 RGBQUAD (the buffer GetDIBits walks).
		{"bitmapInfo.sizeof", unsafe.Sizeof(bi), 44},
		{"bitmapInfo.Header", unsafe.Offsetof(bi.Header), 0},
		{"bitmapInfo.Colors", unsafe.Offsetof(bi.Colors), 40},

		// RECT: GetWindowRect out-buffer and the enum callback's LPRECT.
		{"rect.sizeof", unsafe.Sizeof(r), 16},
		{"rect.Right", unsafe.Offsetof(r.Right), 8},
	}
	for _, p := range pins {
		if p.got != p.want {
			t.Errorf("%s = %d, want %d", p.name, p.got, p.want)
		}
	}
}
