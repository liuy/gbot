package engine

import "testing"

// virtualdesk_mutants_test.go pins the normalized-coordinate math: the
// (virt-1) divisors via exact values on layouts too small for the ±1 error
// to hide inside the round-trip tolerance, the degenerate single-column/
// single-row desktops that keep the max() floors live, the clamp arms at the
// int32 range edges, and the inverse's half-up rounding at its .5 boundaries.

func TestToVirtualdeskAbsolute_ExactSmallLayouts(t *testing.T) {
	rows := []struct {
		name           string
		sx, sy         int32
		vx, vy, vw, vh int32
		wantDX, wantDY int32
	}{
		// 3x3: midpoints exercise /2 exactly, so a 65536 numerator or a
		// shifted divisor lands one unit off.
		{"3x3-x", 1, 0, 0, 0, 3, 3, 32767, 0},
		{"3x3-y", 0, 1, 0, 0, 3, 3, 0, 32767},
		// 4x4: the quotient 43690 pins the divisor against virt-2 and virt-0.
		{"4x4-x", 2, 0, 0, 0, 4, 4, 43690, 0},
		// 4x7 pins the y divisor independently of x.
		{"4x7-y", 0, 2, 0, 0, 4, 7, 0, 21845},
		// Below/above the virtual origin clamps at zero, not at ±1.
		{"below-origin-x", -2000, 540, -1920, 0, 3840, 1080, 0, 32797},
		{"above-origin-y", 540, -100, 0, 0, 1920, 1080, 18441, 0},
		// The int32 range edges clamp to the normalized bounds.
		{"overflow-hi-x", 2147483647, 0, 0, 0, 1920, 1080, 65535, 0},
		{"overflow-hi-y", 0, 2147483647, 0, 0, 1920, 1080, 0, 65535},
		{"overflow-lo-x", -2147483648, 0, 0, 0, 1920, 1080, 0, 0},
		{"overflow-lo-y", 0, -2147483648, 0, 0, 1920, 1080, 0, 0},
	}
	for _, r := range rows {
		dx, dy := ToVirtualdeskAbsolute(r.sx, r.sy, r.vx, r.vy, r.vw, r.vh)
		if dx != r.wantDX || dy != r.wantDY {
			t.Fatalf("%s: To(%d,%d) = (%d,%d), want (%d,%d)",
				r.name, r.sx, r.sy, dx, dy, r.wantDX, r.wantDY)
		}
	}
}

// A one-column/one-row virtual desktop is the only input where the max()
// floors are live: the divisors must stay 1 and the inverse's span must stay
// 0, or the mapping (and the div-by-zero guard) breaks.
func TestVirtualdeskDegenerateSingleAxis(t *testing.T) {
	if dx, _ := ToVirtualdeskAbsolute(0, 500, 0, 0, 1, 1080); dx != 0 {
		t.Fatalf("1-wide desktop origin dx = %d, want 0", dx)
	}
	if dx, _ := ToVirtualdeskAbsolute(1, 0, 0, 0, 1, 1080); dx != 65535 {
		t.Fatalf("1-wide desktop x=1 dx = %d, want 65535", dx)
	}
	if _, dy := ToVirtualdeskAbsolute(0, 1, 0, 0, 1080, 1); dy != 65535 {
		t.Fatalf("1-tall desktop y=1 dy = %d, want 65535", dy)
	}
	if x, _ := FromVirtualdeskAbsolute(65535, 0, 0, 0, 1, 1); x != 0 {
		t.Fatalf("1-wide inverse of 65535 = %d, want 0 (zero span)", x)
	}
	if _, y := FromVirtualdeskAbsolute(0, 65535, 0, 0, 1, 1); y != 0 {
		t.Fatalf("1-tall inverse of 65535 = %d, want 0 (zero span)", y)
	}
	if _, y := FromVirtualdeskAbsolute(0, 65535, 0, 0, 1, 4); y != 3 {
		t.Fatalf("1-tall 4-row inverse of 65535 = %d, want 3", y)
	}
}

func TestFromVirtualdeskAbsolute_ExactRounding(t *testing.T) {
	rows := []struct {
		name           string
		dx, dy         int32
		vx, vy, vw, vh int32
		wantX, wantY   int32
	}{
		// denom/2 rounds half-up: 21845*3 = 65535 lands exactly on .49999 and
		// stays at 1 — a floor (-denom/2) drops it to 0 and /3 keeps 1 but
		// /1 pushes 49152 to 3.
		{"half-below-x", 21845, 0, 0, 0, 4, 4, 1, 0},
		{"half-up-boundary", 10923, 0, 0, 0, 4, 4, 1, 0},
		{"three-quarters-x", 49152, 0, 0, 0, 4, 4, 2, 0},
		{"right-edge-x", 65535, 0, 0, 0, 4, 4, 3, 0},
		{"half-below-y", 0, 21845, 0, 0, 4, 4, 0, 1},
		{"half-up-y", 0, 10923, 0, 0, 4, 4, 0, 1},
		{"three-quarters-y", 0, 49152, 0, 0, 4, 4, 0, 2},
		{"right-edge-y", 0, 65535, 0, 0, 1, 4, 0, 3},
		// The origin addends keep their signs on non-zero origins.
		{"negative-origin-x", 2133, 0, -1920, 0, 3840, 1080, -1795, 0},
		{"negative-origin-y", 0, 23247, 0, -1080, 1920, 2160, 0, -314},
		{"origin-x", 0, 0, -1920, 0, 3840, 1080, -1920, 0},
	}
	for _, r := range rows {
		x, y := FromVirtualdeskAbsolute(r.dx, r.dy, r.vx, r.vy, r.vw, r.vh)
		if x != r.wantX || y != r.wantY {
			t.Fatalf("%s: From(%d,%d) = (%d,%d), want (%d,%d)",
				r.name, r.dx, r.dy, x, y, r.wantX, r.wantY)
		}
	}
}
