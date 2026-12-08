package engine

// Pure math for MOUSEEVENTF_VIRTUALDESK absolute-coordinate normalization,
// port of virtualdesk.rs. SendInput with
// MOUSEEVENTF_ABSOLUTE|MOUSEEVENTF_VIRTUALDESK interprets dx/dy as normalized
// coordinates in 0..=65535 spanning the union of all monitors; a secondary
// monitor to the left of / above the primary makes the virtual origin
// negative, so the translation happens BEFORE the scale. The (virt_w - 1)
// divisor matters: Windows maps dx=0 to the FIRST column and dx=65535 to the
// LAST column of the virtual screen.
//
// Round-trip target: ToVirtualdeskAbsolute followed by FromVirtualdeskAbsolute
// must recover the input screen pixel within ±1 (rounding only — never
// sign-flip, never land on a different monitor).

// ToVirtualdeskAbsolute converts a screen-space pixel to the normalized
// absolute coordinate for MOUSEINPUT. All intermediate math is int64 so
// products like (sx - virtX) * 65535 cannot overflow.
func ToVirtualdeskAbsolute(sx, sy, virtX, virtY, virtW, virtH int32) (int32, int32) {
	denomX := max(int64(virtW)-1, 1)
	denomY := max(int64(virtH)-1, 1)
	nx := (int64(sx) - int64(virtX)) * 65535 / denomX
	ny := (int64(sy) - int64(virtY)) * 65535 / denomY
	return int32(clampI64(nx, 0, 65535)), int32(clampI64(ny, 0, 65535))
}

// FromVirtualdeskAbsolute mirrors Windows' own reverse mapping; the tests
// use it for the ±1 round-trip assertion. The forward direction truncates,
// so the inverse rounds to nearest — a truncating inverse would compound
// rounding bias at the right/bottom edges.
func FromVirtualdeskAbsolute(dx, dy, virtX, virtY, virtW, virtH int32) (int32, int32) {
	const denom = int64(65535)
	spanX := max(int64(virtW)-1, 0)
	spanY := max(int64(virtH)-1, 0)
	sx := (int64(dx)*spanX+denom/2)/denom + int64(virtX)
	sy := (int64(dy)*spanY+denom/2)/denom + int64(virtY)
	return int32(sx), int32(sy)
}

func clampI64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
