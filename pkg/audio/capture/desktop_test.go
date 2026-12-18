package capture

// Device-free unit tests for the capture layer: frameLevel's codec math,
// the exported frame-accessor view, and the Session teardown/lost semantics
// — all driven by injecting onData/onStop callbacks directly, so no audio
// device is ever opened (a deviceless container cannot run these).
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

// TestSessionOnDataToFrames drives the audio-thread callback by hand and
// reads frames through the exported accessors — the exact view the desktop
// bridge's pump consumes: copies land in the queued channel in order, the
// level rides along, and Stop closes the channel exactly once.
func TestSessionOnDataToFrames(t *testing.T) {
	c := &Capture{}
	s := c.session()
	frames := s.Frames()
	pcm1 := []byte{1, 2, 3, 4}
	pcm2 := []byte{5, 6, 7, 8, 9}
	s.onData(pcm1, 2, false)
	s.onData(pcm2, 3, false)
	got1 := <-frames
	if string(got1.PCM()) != string(pcm1) {
		t.Fatalf("first frame PCM = %v, want %v", got1.PCM(), pcm1)
	}
	if math.Abs(got1.Level()-frameLevel(pcm1)) > 1e-12 {
		t.Fatalf("first frame level = %v, want %v", got1.Level(), frameLevel(pcm1))
	}
	got2 := <-frames
	if string(got2.PCM()) != string(pcm2) {
		t.Fatalf("second frame PCM = %v, want %v", got2.PCM(), pcm2)
	}
	// onData reuses nothing: the caller's buffer mutation must not leak
	// into the queued copy.
	pcm1[0] = 0xff
	if got1.PCM()[0] != 1 {
		t.Fatalf("queued frame aliased the caller's buffer: %v", got1.PCM())
	}
	// Empty callbacks produce no frame.
	s.onData(nil, 0, false)
	s.Stop()
	if _, ok := <-frames; ok {
		t.Fatal("Frames stayed open after Stop")
	}
	// Stop is idempotent: a repeat must not panic on a double close.
	s.Stop()
}

// TestSessionOnDataDropsOnFullQueue pins the audio-thread contract: a wedged
// consumer drops frames instead of blocking the callback.
func TestSessionOnDataDropsOnFullQueue(t *testing.T) {
	c := &Capture{}
	s := c.session()
	frame := make([]byte, 4)
	for range frameQueue + 10 {
		s.onData(frame, 2, false) // nobody drains: frameQueue fill, then drops
	}
	if got := s.dropped.Load(); got != 10 {
		t.Fatalf("dropped = %d, want 10 (queue holds exactly %d)", got, frameQueue)
	}
	s.Stop()
}

// TestSessionLostSemantics drives audiogo's single Stop callback shape: a
// non-deliberate stop is a loss (fires once), deliberate stops are swallowed.
func TestSessionLostSemantics(t *testing.T) {
	c := &Capture{}
	s := c.session()
	// Deliberate stop in flight: the callback must not signal loss.
	s.closing.Store(true)
	s.onStop()
	select {
	case <-s.lostCh:
		t.Fatal("loss signaled for a deliberate stop")
	default:
	}
	s.closing.Store(false)
	// Already-done sessions (failed start / stopped) swallow too.
	s.done.Store(true)
	s.onStop()
	select {
	case <-s.lostCh:
		t.Fatal("loss signaled for a done session")
	default:
	}
	s.done.Store(false)
	// A genuine loss fires exactly once.
	s.onStop()
	select {
	case <-s.lostCh:
	default:
		t.Fatal("no loss signaled for a backend stop")
	}
	s.onStop()
	// A second callback is the Uninit echo: still one signal, no panic.
	select {
	case <-s.lostCh:
	default:
		t.Fatal("lost channel closed unexpectedly")
	}
}
