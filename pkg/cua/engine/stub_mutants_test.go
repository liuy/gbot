package engine

import (
	"testing"
)

// stub_mutants_test.go pins the value-shaped stub members: the cursor,
// screen-size and launch results are exact, so a ±1 zero or a zeroed scale
// cannot ride through.

// The stub's cursor reads as (0,0) through the tool: a ±1 on either zero
// shifts the reported cursor.
func TestStubCursorPositionExact(t *testing.T) {
	c := newCoreForTest(NewStubBackend())
	res := callAction(t, c.getCursorPosition, getCursorPositionIn{})
	if res.IsError {
		t.Fatalf("stub get_cursor_position errored: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Cursor at (0, 0)" {
		t.Fatalf("text = %q, want the stub zero cursor", got)
	}
	structured := resultStructured(t, res)
	if structured["x"] != int32(0) || structured["y"] != int32(0) {
		t.Fatalf("structured = %v, want x/y = 0", structured)
	}
}

// The stub's screen reads 0x0 @ 1x: the scale literal is 1 (a zeroed return
// would read @ 0x) and both dimensions are exact zeroes.
func TestStubScreenSizeExact(t *testing.T) {
	c := newCoreForTest(NewStubBackend())
	res := callAction(t, c.getScreenSize, getScreenSizeIn{})
	if res.IsError {
		t.Fatalf("stub get_screen_size errored: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Main display: 0x0 pixels @ 1x" {
		t.Fatalf("text = %q, want 0x0 @ 1x", got)
	}
	structured := resultStructured(t, res)
	if structured["width"] != int32(0) || structured["height"] != int32(0) || structured["scale_factor"] != float64(1) {
		t.Fatalf("structured = %v, want 0x0 scale 1", structured)
	}
}

// The stub's Launch returns the zero pid alongside its refusal: a pid of 1
// with an error would leak a phantom process handle to callers that read
// both values.
func TestStubLaunchZeroPidWithRefusal(t *testing.T) {
	b := NewStubBackend()
	pid, err := b.Launch(LaunchSpec{})
	r, ok := err.(*Refusal)
	if !ok || r.Code != "unsupported_platform" {
		t.Fatalf("err = %v, want the unsupported_platform refusal", err)
	}
	if pid != 0 {
		t.Fatalf("pid = %d, want 0 alongside the refusal", pid)
	}
}
