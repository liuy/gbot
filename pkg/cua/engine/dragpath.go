package engine

import "math"

// dragpath.go carries the drag tool's path interpolation (upstream
// mouse.rs send_drag_synthesized_impl's inline step math) as a pure
// function: the ToVirtualdeskAbsolute precedent — cross-platform, so the
// rounding contract is unit-tested off-guest.

// DragPathPoint returns the i-th interpolated point (i in 1..steps) of the
// straight line from (fromX, fromY) to (toX, toY). The per-axis delta is
// scaled by t = i/steps and rounded half-away-from-zero before the origin
// is added — Rust's f64::round, which math.Round mirrors exactly; rounding
// the absolute coordinate instead would make the first point already
// off-origin for fractional starts.
func DragPathPoint(fromX, fromY, toX, toY int32, i, steps int) (int32, int32) {
	t := float64(i) / float64(steps)
	return fromX + int32(math.Round(float64(toX-fromX)*t)),
		fromY + int32(math.Round(float64(toY-fromY)*t))
}
