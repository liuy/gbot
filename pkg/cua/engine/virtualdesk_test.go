package engine

import "testing"

// Ports of virtualdesk.rs's layout tests.

type vdLayout struct {
	label          string
	vx, vy, vw, vh int32
	points         [][2]int32
}

func vdLayouts() []vdLayout {
	return []vdLayout{
		{"secondary-left-of-primary", -1920, 0, 3840, 1080, [][2]int32{
			{-1920, 0}, {1919, 1079}, {-1, 0}, {0, 0}, {-1795, 383}, {-1198, 292},
		}},
		{"secondary-right-of-primary", 0, 0, 3840, 1080, [][2]int32{
			{0, 0}, {3839, 1079}, {1919, 0}, {1920, 0}, {2125, 383},
		}},
		{"secondary-above-primary", 0, -1080, 1920, 2160, [][2]int32{
			{0, -1080}, {1919, 1079}, {0, -1}, {0, 0}, {960, -540},
		}},
		{"secondary-below-primary", 0, 0, 1920, 2160, [][2]int32{
			{0, 0}, {1919, 2159}, {0, 1079}, {0, 1080}, {960, 1620},
		}},
		{"three-horiz-mixed-signs", -1920, 0, 5760, 1080, [][2]int32{
			{-1920, 0}, {-1, 0}, {0, 0}, {1919, 0}, {1920, 0}, {3839, 1079}, {-1795, 383},
		}},
		{"single-monitor-1920x1080", 0, 0, 1920, 1080, [][2]int32{
			{0, 0}, {1919, 1079}, {960, 540}, {1, 1},
		}},
		{"hidpi-secondary-left-2560x1440", -2560, 0, 4480, 1440, [][2]int32{
			{-2560, 0}, {4479 - 2560, 1439}, {-1, 0}, {0, 0}, {-2000, 720}, {1000, 540},
		}},
		{"mixed-vertical-and-horizontal", -1920, -1080, 3840, 2160, [][2]int32{
			{-1920, -1080}, {1919, 1079}, {0, 0}, {-960, -540}, {960, 540},
		}},
	}
}

func TestVirtualDesk_OutputAlwaysInNormalizedRange(t *testing.T) {
	for _, l := range vdLayouts() {
		for _, p := range l.points {
			dx, dy := ToVirtualdeskAbsolute(p[0], p[1], l.vx, l.vy, l.vw, l.vh)
			if dx < 0 || dx > 65535 {
				t.Fatalf("%s: dx=%d out of [0, 65535] for screen (%d,%d)", l.label, dx, p[0], p[1])
			}
			if dy < 0 || dy > 65535 {
				t.Fatalf("%s: dy=%d out of [0, 65535] for screen (%d,%d)", l.label, dy, p[0], p[1])
			}
		}
	}
}

func TestVirtualDesk_RoundTripRecoversInputWithinOnePixel(t *testing.T) {
	for _, l := range vdLayouts() {
		for _, p := range l.points {
			dx, dy := ToVirtualdeskAbsolute(p[0], p[1], l.vx, l.vy, l.vw, l.vh)
			rx, ry := FromVirtualdeskAbsolute(dx, dy, l.vx, l.vy, l.vw, l.vh)
			d := rx - p[0]
			if d < 0 {
				d = -d
			}
			if d > 1 {
				t.Fatalf("%s: x round-trip drift: screen=%d → abs=%d → screen=%d", l.label, p[0], dx, rx)
			}
			d = ry - p[1]
			if d < 0 {
				d = -d
			}
			if d > 1 {
				t.Fatalf("%s: y round-trip drift: screen=%d → abs=%d → screen=%d", l.label, p[1], dy, ry)
			}
		}
	}
}

func TestVirtualDesk_MonotonicInXAndY(t *testing.T) {
	for _, l := range vdLayouts() {
		for sx := l.vx; sx < l.vx+l.vw-1; sx += 7 {
			dxA, _ := ToVirtualdeskAbsolute(sx, l.vy, l.vx, l.vy, l.vw, l.vh)
			dxB, _ := ToVirtualdeskAbsolute(sx+1, l.vy, l.vx, l.vy, l.vw, l.vh)
			if dxA > dxB {
				t.Fatalf("%s: x monotonicity break at sx=%d: %d > %d", l.label, sx, dxA, dxB)
			}
		}
		for sy := l.vy; sy < l.vy+l.vh-1; sy += 7 {
			_, dyA := ToVirtualdeskAbsolute(l.vx, sy, l.vx, l.vy, l.vw, l.vh)
			_, dyB := ToVirtualdeskAbsolute(l.vx, sy+1, l.vx, l.vy, l.vw, l.vh)
			if dyA > dyB {
				t.Fatalf("%s: y monotonicity break at sy=%d: %d > %d", l.label, sy, dyA, dyB)
			}
		}
	}
}

func TestVirtualDesk_CornersMapToExtremes(t *testing.T) {
	for _, l := range vdLayouts() {
		tlx, tly := ToVirtualdeskAbsolute(l.vx, l.vy, l.vx, l.vy, l.vw, l.vh)
		if tlx != 0 || tly != 0 {
			t.Fatalf("%s: top-left = (%d,%d), want (0,0)", l.label, tlx, tly)
		}
		brx, bry := ToVirtualdeskAbsolute(l.vx+l.vw-1, l.vy+l.vh-1, l.vx, l.vy, l.vw, l.vh)
		if brx != 65535 || bry != 65535 {
			t.Fatalf("%s: bottom-right = (%d,%d), want (65535,65535)", l.label, brx, bry)
		}
	}
}

func TestVirtualDesk_ReporterPixelLandsOnSecondaryMonitor(t *testing.T) {
	dx, dy := ToVirtualdeskAbsolute(-1795, 383, -1920, 0, 3840, 1080)
	if dx >= 65535/2 {
		t.Fatalf("reporter pixel: dx=%d fell on PRIMARY half; should be on SECONDARY half", dx)
	}
	if dx < 2000 || dx > 2400 {
		t.Fatalf("reporter pixel: dx=%d outside expected ~2133 ± 200 band", dx)
	}
	if dy < 23000 || dy > 24000 {
		t.Fatalf("reporter pixel: dy=%d outside expected ~23247 ± rounding band", dy)
	}
	rx, ry := FromVirtualdeskAbsolute(dx, dy, -1920, 0, 3840, 1080)
	d := rx - (-1795)
	if d < 0 {
		d = -d
	}
	if d > 1 {
		t.Fatalf("round-trip x drift: %d vs -1795", rx)
	}
	d = ry - 383
	if d < 0 {
		d = -d
	}
	if d > 1 {
		t.Fatalf("round-trip y drift: %d vs 383", ry)
	}
}

func TestVirtualDesk_LeftOfSeamStaysOnSecondaryHalf(t *testing.T) {
	for _, sx := range []int32{-1920, -1500, -1000, -500, -100, -1} {
		dx, _ := ToVirtualdeskAbsolute(sx, 540, -1920, 0, 3840, 1080)
		if dx >= 32768 {
			t.Fatalf("sx=%d (secondary monitor) produced dx=%d in the PRIMARY half", sx, dx)
		}
	}
	for _, sx := range []int32{0, 100, 500, 1000, 1919} {
		dx, _ := ToVirtualdeskAbsolute(sx, 540, -1920, 0, 3840, 1080)
		if dx < 32768 {
			t.Fatalf("sx=%d (primary monitor) produced dx=%d in the SECONDARY half", sx, dx)
		}
	}
}
