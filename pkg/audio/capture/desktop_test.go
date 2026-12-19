package capture

// Device-free unit tests for the capture layer: frameLevel's codec math and
// the Session onData/onStop semantics — all driven by injecting the backend
// callbacks directly, so no audio device is ever opened (a deviceless
// container cannot run these).
import (
	"math"
	"testing"
)

func TestFrameLevelCodec(t *testing.T) {
	// Full scale ×3.2 clamps to exactly 1; half scale lands on its RMS;
	// silence is 0; an odd trailing byte is not a sample.
	full := []byte{0xff, 0x7f, 0x01, 0x80} // +32767, -32767
	if got := frameLevel(full); got != 1 {
		t.Fatalf("frameLevel(full scale) = %v, want 1 (clamped)", got)
	}
	half := []byte{}
	for i := range 16 {
		v := int16(16384) // exactly half of 32767-rounded scale
		if i%2 == 1 {
			v = -16384
		}
		half = append(half, byte(v), byte(v>>8))
	}
	// Alternating ±half: every |sample| = 16384/32767 → RMS = that, ×3.2.
	want := math.Min(1, (16384.0/32767)*3.2)
	if got := frameLevel(half); math.Abs(got-want) > 1e-9 {
		t.Fatalf("frameLevel(alternating half) = %v, want %v", got, want)
	}
	silence := make([]byte, 64)
	if got := frameLevel(silence); got != 0 {
		t.Fatalf("frameLevel(silence) = %v, want 0", got)
	}
	if got := frameLevel([]byte{0xff}); got != 0 {
		t.Fatalf("frameLevel(odd byte) = %v, want 0 (a partial sample is not a sample)", got)
	}
	if got := frameLevel(nil); got != 0 {
		t.Fatalf("frameLevel(empty) = %v, want 0", got)
	}
}

// TestSessionOnDataToCallback drives the audio-thread callback by hand and
// reads the session's own onFrame deliveries — the exact view the desktop
// bridge's push closure consumes: copies land in order, the level rides
// along, and the caller's buffer is never aliased.
func TestSessionOnDataToCallback(t *testing.T) {
	c := &Capture{}
	var gotPCM [][]byte
	var gotLevel []float64
	s := c.session(func(pcm []byte, level float64) {
		gotPCM = append(gotPCM, append([]byte(nil), pcm...))
		gotLevel = append(gotLevel, level)
	}, nil)
	pcm1 := []byte{1, 2, 3, 4}
	pcm2 := []byte{5, 6, 7, 8, 9}
	s.onData(pcm1, 2, false)
	s.onData(pcm2, 3, false)
	if len(gotPCM) != 2 {
		t.Fatalf("onFrame fired %d times, want 2", len(gotPCM))
	}
	if string(gotPCM[0]) != string(pcm1) {
		t.Fatalf("first frame PCM = %v, want %v", gotPCM[0], pcm1)
	}
	if math.Abs(gotLevel[0]-frameLevel(pcm1)) > 1e-12 {
		t.Fatalf("first frame level = %v, want %v", gotLevel[0], frameLevel(pcm1))
	}
	if string(gotPCM[1]) != string(pcm2) {
		t.Fatalf("second frame PCM = %v, want %v", gotPCM[1], pcm2)
	}
	// onData reuses nothing: the caller's buffer mutation must not leak
	// into the delivered copy.
	pcm1[0] = 0xff
	if gotPCM[0][0] != 1 {
		t.Fatalf("delivered frame aliased the caller's buffer: %v", gotPCM[0])
	}
	// Empty callbacks produce no frame delivery.
	s.onData(nil, 0, false)
	if len(gotPCM) != 2 {
		t.Fatalf("an empty packet fired onFrame (%d deliveries)", len(gotPCM))
	}
	s.Stop()
	// Stop is idempotent: a repeat must not panic or re-deliver.
	s.Stop()
	if len(gotPCM) != 2 {
		t.Fatalf("Stop changed the frame deliveries (%d)", len(gotPCM))
	}
}

// TestSessionLostSemantics drives audiogo's single Stop callback shape: a
// non-deliberate stop is a loss (onLost fires exactly once), deliberate and
// done stops are swallowed.
func TestSessionLostSemantics(t *testing.T) {
	c := &Capture{}
	lost := 0
	s := c.session(nil, func() { lost++ })
	// Deliberate stop in flight: the callback must not signal loss.
	s.closing.Store(true)
	s.onStop()
	if lost != 0 {
		t.Fatalf("loss signaled %d times for a deliberate stop", lost)
	}
	s.closing.Store(false)
	// Already-done sessions (failed start / stopped) swallow too.
	s.done.Store(true)
	s.onStop()
	if lost != 0 {
		t.Fatalf("loss signaled %d times for a done session", lost)
	}
	s.done.Store(false)
	// A genuine loss fires exactly once.
	s.onStop()
	if lost != 1 {
		t.Fatalf("onLost fired %d times for a backend stop, want 1", lost)
	}
	// A second callback is the Uninit echo: still one delivery.
	s.onStop()
	if lost != 1 {
		t.Fatalf("the Uninit echo fired onLost again (%d)", lost)
	}
}
