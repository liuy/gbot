package engine

import (
	"math"
	"testing"
)

// elementframe_mutants_test.go pins the frame helpers: the finite-positive
// scale gate at all four of its edges, and PublishFrameScale's publish
// decision plus the exact values on both of its return paths.

func TestScreenshotFramesValid_EdgeTable(t *testing.T) {
	rows := []struct {
		name  string
		scale float64
		want  bool
	}{
		{"zero", 0, false},
		{"valid", 0.5, true},
		{"negative", -1, false},
		{"fractional-negative", -0.5, false},
		{"plus-inf", math.Inf(1), false},
		{"minus-inf", math.Inf(-1), false},
		{"nan", math.NaN(), false},
	}
	for _, r := range rows {
		if got := ScreenshotFramesValid(r.scale); got != r.want {
			t.Fatalf("%s (%v): valid = %v, want %v", r.name, r.scale, got, r.want)
		}
	}
}

// The publish gate is captured > 0 AND delivered < captured: a zero-width
// capture never publishes even for a negative delivered width, and a
// delivered width of zero against a one-pixel capture still publishes its
// 0 scale.
func TestPublishFrameScale_GateEdges(t *testing.T) {
	if scale, orig, ok := PublishFrameScale(-5, 0); ok || scale != 0 || orig != 0 {
		t.Fatalf("PublishFrameScale(-5, 0) = (%v, %v, %v), want the zero false triple", scale, orig, ok)
	}
	if scale, orig, ok := PublishFrameScale(0, 1); !ok || scale != 0 || orig != 1 {
		t.Fatalf("PublishFrameScale(0, 1) = (%v, %v, %v), want (0, 1, true)", scale, orig, ok)
	}
}

// The no-publish return keeps exact zeroes on all three values.
func TestPublishFrameScale_NoPublishIsExactZero(t *testing.T) {
	scale, orig, ok := PublishFrameScale(1334, 1334)
	if ok || scale != 0 || orig != 0 {
		t.Fatalf("PublishFrameScale(1334, 1334) = (%v, %v, %v), want (0, 0, false)", scale, orig, ok)
	}
}
