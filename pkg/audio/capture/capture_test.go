package capture

// Pool state-machine tests: driven through the real acquire/Stop path with
// initDevice stubbed to a recording fake, so no audio device is ever opened.
// Test identity is the observable: exact call counts, device pointer
// identity, the frames the onFrame callback recorded, the event lines. Tests
// are sequential (no t.Parallel) because the initDevice seam is a
// package-level var; every stub restores via t.Cleanup.
import (
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var errFakeStart = errors.New("fake start failure")

// fakeDevice mirrors the real sink semantics: Start success sets running;
// Stop, Uninit, and failBackend fire the registered Stop callback only while
// a run is live and then CLEAR it: the run is consumed on the first stop
// (sink.finish), so a later Device.Stop fires no callback. That fidelity is
// load-bearing: the lost path's teardown Stop must arrive silent, exactly as
// it does against WASAPI.
type fakeDevice struct {
	cbs        DeviceCallbacks
	name       string
	format     string
	starts     int
	stops      int
	uninits    int
	failStarts int
	// startData is the payload a successful Start delivers through the Data
	// callback, mirroring a real backend's first frame of the run.
	startData []byte
	// stopData is the payload Stop delivers through the Data callback before
	// it returns: a real backend can flush a last frame inside the stop.
	stopData []byte
	running  bool
}

func (f *fakeDevice) describe() (string, string) { return f.name, f.format }

func (f *fakeDevice) Start() error {
	f.starts++
	if f.failStarts > 0 {
		f.failStarts--
		return errFakeStart
	}
	f.running = true
	if f.startData != nil {
		f.cbs.Data(append([]byte(nil), f.startData...), 1, false)
	}
	return nil
}

func (f *fakeDevice) Stop() error {
	f.stops++
	if f.running {
		f.running = false
		if f.stopData != nil {
			f.cbs.Data(append([]byte(nil), f.stopData...), 1, false)
		}
		f.cbs.Stop()
	}
	return nil
}

func (f *fakeDevice) Uninit() {
	f.uninits++
	if f.running {
		f.running = false
		f.cbs.Stop()
	}
}

// failBackend simulates a backend failure: the Stop callback arrives with no
// client stop at all.
func (f *fakeDevice) failBackend() {
	if f.running {
		f.running = false
		f.cbs.Stop()
	}
}

// stubInit replaces initDevice with a factory recording every fakeDevice it
// builds; the returned getter snapshots the record (a plain slice return
// would go stale: the factory's appends mutate the closure's variable, not
// the header captured at return time). Every fake describes itself the way
// the null backend would, so the open event lines have something to carry.
func stubInit(t *testing.T) func() []*fakeDevice {
	t.Helper()
	orig := initDevice
	var devices []*fakeDevice
	initDevice = func(c *Capture, cbs DeviceCallbacks) (device, error) {
		d := &fakeDevice{cbs: cbs, name: "fake device", format: "16000Hz 1ch s16 -> passthrough"}
		devices = append(devices, d)
		return d, nil
	}
	t.Cleanup(func() { initDevice = orig })
	return func() []*fakeDevice { return devices }
}

// stubInitFailFirst arms the first device the factory builds to fail its
// first Start: the fake must be armed at factory time, before acquire starts
// it, or the cold-start failure cannot be staged at all.
func stubInitFailFirst(t *testing.T) func() []*fakeDevice {
	t.Helper()
	get := stubInit(t)
	orig := initDevice
	armed := false
	initDevice = func(c *Capture, cbs DeviceCallbacks) (device, error) {
		d, err := orig(c, cbs)
		if err != nil {
			return d, err
		}
		if !armed {
			armed = true
			d.(*fakeDevice).failStarts = 1
		}
		return d, nil
	}
	t.Cleanup(func() { initDevice = orig })
	return get
}

// stubInitStartData arms every device the factory builds with a first-frame
// payload. Like the failing-start arm, it has to happen at factory time:
// acquire Starts the device it just opened, with no window in between for
// the test to arm it from outside.
func stubInitStartData(t *testing.T, data []byte) func() []*fakeDevice {
	t.Helper()
	get := stubInit(t)
	orig := initDevice
	initDevice = func(c *Capture, cbs DeviceCallbacks) (device, error) {
		d, err := orig(c, cbs)
		if err != nil {
			return d, err
		}
		d.(*fakeDevice).startData = data
		return d, nil
	}
	t.Cleanup(func() { initDevice = orig })
	return get
}

func stubInitErr(t *testing.T, err error) {
	t.Helper()
	orig := initDevice
	initDevice = func(c *Capture, cbs DeviceCallbacks) (device, error) {
		return nil, err
	}
	t.Cleanup(func() { initDevice = orig })
}

// frameRecorder is the onFrame sink the tests wire into OpenSession: it
// records every (pcm, level) pair the session hands over. All deliveries in
// these tests are synchronous on the test goroutine, so plain counters are
// race-free and give exact-count assertions.
type frameRecorder struct {
	pcm   [][]byte
	level []float64
	lost  int
}

func (r *frameRecorder) onFrame(pcm []byte, level float64) {
	r.pcm = append(r.pcm, append([]byte(nil), pcm...))
	r.level = append(r.level, level)
}

func (r *frameRecorder) onLost() { r.lost++ }

func (r *frameRecorder) frames() int { return len(r.pcm) }

// wantFrame pins one recorded frame's payload.
func wantFrame(t *testing.T, r *frameRecorder, i int, want []byte, what string) {
	t.Helper()
	if r.frames() <= i {
		t.Fatalf("%s: only %d frames recorded, want at least %d", what, r.frames(), i+1)
	}
	if string(r.pcm[i]) != string(want) {
		t.Fatalf("%s: frame %d PCM = %v, want %v", what, i, r.pcm[i], want)
	}
}

// newTestCapture builds the Capture under test with the fake backend's name,
// which is what its event lines carry.
func newTestCapture() *Capture {
	return &Capture{backend: "fake"}
}

// TestOpenSessionReusesParkedDevice is the two-hold integration path:
// OpenSession → Start → acquire → callbacks → frames → Stop → park, twice.
// The second hold must rebind the parked device, not init a new one. Both
// Starts deliver their first frame from inside Start (the fake's startData),
// which pins the feed-before-Start ordering: a frame the backend fires before
// Start returns must reach the session that is just being bound.
func TestOpenSessionReusesParkedDevice(t *testing.T) {
	c := newTestCapture()
	cold := []byte{0x00, 0x20}
	devices := stubInitStartData(t, cold)
	var rec1, rec2 frameRecorder

	s1, err := c.OpenSession(rec1.onFrame, rec1.onLost)
	if err != nil {
		t.Fatalf("first OpenSession: %v", err)
	}
	wantFrame(t, &rec1, 0, cold, "cold-start frame (the feed must be bound before Start)")
	s1.Stop()

	// Re-armed for the parked restart, whose payload must reach the NEW
	// session: that is the rebind-before-Start half of the invariant.
	parked := []byte{0x00, 0x08}
	dev := devices()[0]
	dev.startData = parked

	s2, err := c.OpenSession(rec2.onFrame, rec2.onLost)
	if err != nil {
		t.Fatalf("second OpenSession: %v", err)
	}
	if len(devices()) != 1 {
		t.Fatalf("initDevice calls = %d, want 1 (the parked device must be reused)", len(devices()))
	}
	if s2.dev.dev != device(dev) {
		t.Fatal("the second session bound a different device than the parked one")
	}
	wantFrame(t, &rec2, 0, parked, "parked-restart frame (the rebind must precede Start)")

	// Cycle 2 streams: both payloads ride the per-device feed into s2.
	full := []byte{0x00, 0x40} // one half-scale sample: clamps to exactly 1
	mid := []byte{0x00, 0x10}
	dev.cbs.Data(full, 1, false)
	dev.cbs.Data(mid, 1, false)
	if rec2.frames() != 3 {
		t.Fatalf("frames recorded = %d, want 3 (parked-restart, full, mid)", rec2.frames())
	}
	if rec2.level[1] != 1 {
		t.Fatalf("first streamed level = %v, want 1 (clamped)", rec2.level[1])
	}
	want := 4096.0 / 32767 * 3.2
	if math.Abs(rec2.level[2]-want) > 1e-9 {
		t.Fatalf("second streamed level = %v, want %v", rec2.level[2], want)
	}
	s2.Stop()
	if dev.starts != 2 || dev.stops != 2 || dev.uninits != 0 {
		t.Fatalf("device counters = (starts %d, stops %d, uninits %d), want (2, 2, 0)",
			dev.starts, dev.stops, dev.uninits)
	}
	if rec1.lost != 0 || rec2.lost != 0 {
		t.Fatalf("loss recorded on a clean two-hold run (%d, %d)", rec1.lost, rec2.lost)
	}
}

// TestDeliberateStopSwallowsCallback pins the deliberate-stop path: a frame
// the backend flushes inside dev.Stop still reaches the session (the park's
// feed CAS runs after Stop returns), the synchronous Stop callback fired by
// that same dev.Stop must swallow itself, and a parked device drops stray
// callbacks without waking the session.
func TestDeliberateStopSwallowsCallback(t *testing.T) {
	c := newTestCapture()
	devices := stubInit(t)
	var rec frameRecorder

	s1, err := c.OpenSession(rec.onFrame, rec.onLost)
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	dev := devices()[0]

	// The last frame of the run, delivered by the fake's Stop before it
	// returns: the feed is still bound to s1 at that moment, so it must land
	// in the recorder rather than being dropped.
	late := []byte{0x00, 0x20}
	dev.stopData = late

	// The closing flag as the bridge's onStop entry sees it — the swallow
	// depends on closing spanning the whole Stop window. This observes the
	// bridge entry only: the feed has not been consulted yet at that point, so
	// it cannot tell a forwarded callback from one dropped at a nil feed. The
	// late frame below is what pins the routing.
	var closingDuringStop bool
	orig := dev.cbs.Stop
	dev.cbs.Stop = func() {
		closingDuringStop = s1.closing.Load()
		orig()
	}

	s1.Stop()
	if !closingDuringStop {
		t.Fatal("the teardown Stop callback ran without closing set")
	}
	wantFrame(t, &rec, 0, late, "in-stop frame (the feed must stay bound until dev.Stop returns)")
	if dev.uninits != 0 {
		t.Fatalf("uninits = %d, want 0 (a deliberate stop parks)", dev.uninits)
	}
	if s1.closing.Load() {
		t.Fatal("closing stayed set after Stop returned")
	}
	if rec.lost != 0 {
		t.Fatalf("loss signaled %d times for a deliberate stop", rec.lost)
	}

	// Stray callbacks on the parked device are fired directly on the
	// recorded callbacks, deliberately bypassing fakeDevice.Stop's running
	// gate: a real backend can deliver a late callback to a stopped device,
	// and the gate would hide exactly that arrival. The park CAS'd the feed
	// to nil, so both must drop: no loss, and no frame.
	dev.cbs.Stop()
	dev.cbs.Data([]byte{0x00, 0x40}, 1, false)
	if rec.lost != 0 {
		t.Fatal("loss leaked through a parked device's stray callback")
	}
	if rec.frames() != 1 {
		t.Fatalf("a parked device's stray frame was delivered (%d frames)", rec.frames())
	}
	if c.idle == nil || c.idle.dev != device(dev) {
		t.Fatal("the device did not stay parked")
	}
}

// TestLostDeviceDestroyedNotParked: a backend failure condemns the device —
// the session signals loss through onLost, the teardown destroys instead of
// parking, and the reopen pays a full init.
func TestLostDeviceDestroyedNotParked(t *testing.T) {
	c := newTestCapture()
	devices := stubInit(t)
	var rec frameRecorder

	s1, err := c.OpenSession(rec.onFrame, rec.onLost)
	if err != nil {
		t.Fatalf("first OpenSession: %v", err)
	}
	dev1 := devices()[0]
	dev1.failBackend()
	if rec.lost != 1 {
		t.Fatalf("onLost fired %d times after the backend failure, want 1", rec.lost)
	}
	// The teardown Stop fires no callback: the failure already consumed the
	// run, so running is cleared.
	s1.Stop()
	if dev1.stops != 1 {
		t.Fatalf("dev1 stops = %d, want 1", dev1.stops)
	}
	if dev1.uninits != 1 {
		t.Fatalf("dev1 uninits = %d, want 1 (a lost device is destroyed, never parked)", dev1.uninits)
	}

	s2, err := c.OpenSession(rec.onFrame, rec.onLost)
	if err != nil {
		t.Fatalf("reopen after loss: %v", err)
	}
	if len(devices()) != 2 {
		t.Fatalf("devices = %d, want 2 (a fresh device, not the lost one)", len(devices()))
	}
	if dev1.starts != 1 {
		t.Fatalf("dev1 starts = %d, want 1 (the dead device is never restarted)", dev1.starts)
	}
	dev2 := devices()[1]
	s2.Stop()
	if dev2.uninits != 0 {
		t.Fatalf("dev2 uninits = %d, want 0 (the second session parks normally)", dev2.uninits)
	}
	if rec.lost != 1 {
		t.Fatalf("onLost fired %d times in total, want 1 (lostOnce)", rec.lost)
	}
}

// TestParkedStartFailureFallsBackToFreshDevice: when the parked device's
// endpoint vanished, the failed Start is swallowed in place and the caller
// gets one clean OpenSession on a fresh device.
func TestParkedStartFailureFallsBackToFreshDevice(t *testing.T) {
	c := newTestCapture()
	devices := stubInit(t)
	var rec frameRecorder

	s1, err := c.OpenSession(rec.onFrame, rec.onLost)
	if err != nil {
		t.Fatalf("first OpenSession: %v", err)
	}
	s1.Stop()
	dev1 := devices()[0]
	dev1.failStarts = 1

	s2, err := c.OpenSession(rec.onFrame, rec.onLost)
	if err != nil {
		t.Fatalf("reopen with a failing parked device: %v (the stale-device error must not surface)", err)
	}
	if dev1.starts != 2 || dev1.uninits != 1 {
		t.Fatalf("parked device counters = (starts %d, uninits %d), want (2, 1) (attempted, then destroyed)",
			dev1.starts, dev1.uninits)
	}
	if len(devices()) != 2 {
		t.Fatalf("devices = %d, want 2 (the fallback paid a full init)", len(devices()))
	}
	dev2 := devices()[1]
	if dev2.starts != 1 {
		t.Fatalf("fresh device starts = %d, want 1", dev2.starts)
	}
	// The fresh device is the live one: its Data callback round-trips to s2.
	payload := []byte{0x00, 0x10}
	dev2.cbs.Data(payload, 1, false)
	wantFrame(t, &rec, 0, payload, "fresh session frame")
	s2.Stop()
	if dev2.uninits != 0 {
		t.Fatalf("fresh device uninits = %d, want 0 (it parks like any deliberate stop)", dev2.uninits)
	}
}

// TestColdStartFailure covers the pool-empty entry paths: init error, failed
// first Start, and recovery from each.
func TestColdStartFailure(t *testing.T) {
	t.Run("init error leaves the pool empty", func(t *testing.T) {
		c := newTestCapture()
		sentinel := errors.New("cold init failed")
		stubInitErr(t, sentinel)
		if _, err := c.OpenSession(nil, nil); !errors.Is(err, sentinel) {
			t.Fatalf("OpenSession error = %v, want %v", err, sentinel)
		}
		if c.idle != nil {
			t.Fatal("idle slot occupied after a failed init")
		}
		// The observable proof the slot stayed empty: the next open is a
		// full init and succeeds.
		devices := stubInit(t)
		var rec frameRecorder
		s, err := c.OpenSession(rec.onFrame, rec.onLost)
		if err != nil {
			t.Fatalf("open after init failure: %v", err)
		}
		if len(devices()) != 1 {
			t.Fatalf("devices = %d, want 1 (full init, not a pool take)", len(devices()))
		}
		s.Stop()
	})
	t.Run("failed start releases the device", func(t *testing.T) {
		c := newTestCapture()
		devices := stubInitFailFirst(t)
		var rec frameRecorder
		s := c.session(rec.onFrame, rec.onLost)
		err := s.Start()
		if !errors.Is(err, errFakeStart) {
			t.Fatalf("Start error = %v, want %v", err, errFakeStart)
		}
		if devices()[0].uninits != 1 {
			t.Fatalf("uninits = %d, want 1 (the failed device is released)", devices()[0].uninits)
		}
		// The destroyed device must not be wired to the session anymore: a
		// late Data callback finds a nil feed and drops.
		devices()[0].cbs.Data([]byte{0x00, 0x40}, 1, false)
		if rec.frames() != 0 {
			t.Fatalf("frame arrived on a failed session: %v", rec.pcm[0])
		}
		// A follow-up Stop is a full no-op: done was set by the failed start.
		s.Stop()
		if devices()[0].stops != 0 {
			t.Fatalf("stops = %d, want 0 (the failed start is terminal)", devices()[0].stops)
		}
		if devices()[0].uninits != 1 {
			t.Fatalf("uninits = %d, want 1 (no second release)", devices()[0].uninits)
		}
		if rec.frames() != 0 || rec.lost != 0 {
			t.Fatalf("a no-op Stop changed the callbacks (frames %d, lost %d)", rec.frames(), rec.lost)
		}
	})
	t.Run("reopen after failed start succeeds", func(t *testing.T) {
		c := newTestCapture()
		devices := stubInitFailFirst(t)
		s := c.session(nil, nil)
		if err := s.Start(); !errors.Is(err, errFakeStart) {
			t.Fatalf("Start error = %v, want %v", err, errFakeStart)
		}
		var rec frameRecorder
		s2, err := c.OpenSession(rec.onFrame, rec.onLost)
		if err != nil {
			t.Fatalf("reopen after failed start: %v", err)
		}
		if len(devices()) != 2 {
			t.Fatalf("devices = %d, want 2 (a fresh device)", len(devices()))
		}
		s2.Stop()
	})
}

// TestFramesRouteToBoundSessionOnly: the per-device feed pins every callback
// to its own session — the dead session never receives, and an idle device
// retains no session at all.
func TestFramesRouteToBoundSessionOnly(t *testing.T) {
	c := newTestCapture()
	devices := stubInit(t)
	var rec1, rec2 frameRecorder

	s1, err := c.OpenSession(rec1.onFrame, rec1.onLost)
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}
	s1.Stop()

	s2, err := c.OpenSession(rec2.onFrame, rec2.onLost)
	if err != nil {
		t.Fatalf("open s2: %v", err)
	}
	dev := devices()[0]
	payload := []byte{0x00, 0x40}
	dev.cbs.Data(payload, 1, false)
	wantFrame(t, &rec2, 0, payload, "s2 frame")
	// The dead session's recorder must have stayed empty: its feed was CAS'd
	// to nil at Stop.
	if rec1.frames() != 0 {
		t.Fatalf("s1 received %d frames after its session ended", rec1.frames())
	}
	s2.Stop()
	if s1.dev != nil {
		t.Fatal("a stopped session still holds its device binding")
	}
	if c.idle == nil || c.idle.feed.Load() != nil {
		t.Fatal("the idle device retained a session (the park must CAS the feed to nil)")
	}
}

// TestSurplusParkDestroysArrivingDevice pins the single-slot policy: with
// the slot already parked, a second deliberate stop destroys its device and
// keeps the first.
func TestSurplusParkDestroysArrivingDevice(t *testing.T) {
	c := newTestCapture()
	devices := stubInit(t)

	s1, err := c.OpenSession(nil, nil)
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}
	s2, err := c.OpenSession(nil, nil)
	if err != nil {
		t.Fatalf("open s2: %v", err)
	}
	s1.Stop() // parks device 1
	s2.Stop() // surplus: device 2 must be destroyed
	devs := devices()
	dev1, dev2 := devs[0], devs[1]
	if dev2.uninits != 1 {
		t.Fatalf("dev2 uninits = %d, want 1 (a surplus park destroys)", dev2.uninits)
	}
	if dev1.uninits != 0 {
		t.Fatalf("dev1 uninits = %d, want 0 (the first park keeps the slot)", dev1.uninits)
	}
	if c.idle == nil || c.idle.dev != device(dev1) {
		t.Fatal("device 1 did not stay parked")
	}

	s3, err := c.OpenSession(nil, nil)
	if err != nil {
		t.Fatalf("open s3: %v", err)
	}
	if len(devices()) != 2 {
		t.Fatalf("devices = %d, want 2 (the parked device 1 is reused)", len(devices()))
	}
	if dev1.starts != 2 {
		t.Fatalf("dev1 starts = %d, want 2", dev1.starts)
	}
	s3.Stop()
}

// TestCloseReleasesIdleDevice: Close drains the parked device once and is a
// no-op on the empty slot; the next open afterwards pays a full init.
func TestCloseReleasesIdleDevice(t *testing.T) {
	c := newTestCapture()
	devices := stubInit(t)

	s1, err := c.OpenSession(nil, nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	s1.Stop()
	dev1 := devices()[0]

	c.Close()
	if dev1.uninits != 1 {
		t.Fatalf("dev1 uninits = %d, want 1 (Close drains the pool)", dev1.uninits)
	}
	c.Close() // empty slot: the second Close must change nothing
	if dev1.uninits != 1 || len(devices()) != 1 {
		t.Fatalf("second Close changed state (uninits %d, devices %d), want (1, 1)",
			dev1.uninits, len(devices()))
	}

	s2, err := c.OpenSession(nil, nil)
	if err != nil {
		t.Fatalf("open after Close: %v", err)
	}
	if len(devices()) != 2 {
		t.Fatalf("devices = %d, want 2 (full init after the drain)", len(devices()))
	}
	dev2 := devices()[1]
	if dev2.starts != 1 {
		t.Fatalf("dev2 starts = %d, want 1", dev2.starts)
	}
	s2.Stop()
}

// TestStopBeforeStart: a session that never started still ends cleanly.
func TestStopBeforeStart(t *testing.T) {
	c := newTestCapture()
	s := c.session(nil, nil)
	s.Stop() // must not panic with s.dev == nil
	if c.idle != nil {
		t.Fatal("a device-less Stop parked something")
	}
}

// TestDoubleBackendFailureFiresOnce: the second failure callback must not
// fire onLost twice (lostOnce), and the teardown still destroys.
func TestDoubleBackendFailureFiresOnce(t *testing.T) {
	c := newTestCapture()
	devices := stubInit(t)
	var rec frameRecorder

	s1, err := c.OpenSession(rec.onFrame, rec.onLost)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	dev := devices()[0]
	dev.failBackend()
	if rec.lost != 1 {
		t.Fatalf("onLost fired %d times, want 1", rec.lost)
	}
	// The repeat failure is fired directly on the recorded callback,
	// deliberately bypassing fakeDevice.Stop's running gate: the raw backend
	// callback can repeat after the run was consumed, which is the exact
	// arrival lostOnce exists for.
	dev.cbs.Stop()
	if rec.lost != 1 {
		t.Fatalf("onLost fired %d times after the repeat failure, want 1", rec.lost)
	}
	s1.Stop()
	if dev.uninits != 1 {
		t.Fatalf("uninits = %d, want 1 (the lost teardown destroys)", dev.uninits)
	}
}

// TestFrameLevelGolden pins the two single-sample cases desktop_test's codec
// table lacks. The mid-scale golden is the test-side expression, never
// frameLevel: the literal 0.4 differs from the true value by more than 1e-9.
func TestFrameLevelGolden(t *testing.T) {
	if got := frameLevel([]byte{0x00, 0x40}); got != 1 {
		t.Fatalf("frameLevel(0x4000) = %v, want 1 (single-sample clamp)", got)
	}
	want := 4096.0 / 32767 * 3.2
	if got := frameLevel([]byte{0x00, 0x10}); math.Abs(got-want) > 1e-9 {
		t.Fatalf("frameLevel(0x1000) = %v, want %v", got, want)
	}
}

// TestNew pins the constructor: it cannot fail and names the platform
// backend the chain selected. Close is idempotent on the empty pool.
func TestNew(t *testing.T) {
	c := New()
	if c == nil {
		t.Fatal("New returned a nil Capture")
	}
	if c.backend != backendName {
		t.Fatalf("New().backend = %q, want %q", c.backend, backendName)
	}
	c.Close()
	c.Close()
}

// TestSessionCountsSilentAndPeak pins the per-hold counters behind the stop
// event line: frames and silent are counted per packet before the frame
// callback, and the peak is the highest frame level of the hold (a
// half-scale sample clamps to exactly 1).
func TestSessionCountsSilentAndPeak(t *testing.T) {
	rec := stubEventSink(t)
	c := newTestCapture()
	var frames frameRecorder
	s := c.session(frames.onFrame, frames.onLost)
	s.onData(make([]byte, 640), 320, true)
	s.onData([]byte{0x00, 0x40}, 1, false)
	s.onData(nil, 0, false)
	s.Stop()
	lines := rec.drain(t)
	want := "capture: stop frames=321 silent=320 peak=1.000"
	if len(lines) != 1 || lines[0] != want {
		t.Fatalf("event lines = %q, want exactly [%q]", lines, want)
	}
}

// TestAcquireEmitsOpenEvents pins the three open-path event lines: a cold
// open describes the device, a parked reuse says so, and a parked restart
// failure is reported before the fallback re-opens cold.
func TestAcquireEmitsOpenEvents(t *testing.T) {
	c := newTestCapture()
	devices := stubInit(t)
	rec := stubEventSink(t)
	const coldLine = `capture: open cold fake "fake device" 16000Hz 1ch s16 -> passthrough`

	s1, err := c.OpenSession(nil, nil)
	if err != nil {
		t.Fatalf("cold OpenSession: %v", err)
	}
	open := rec.drain(t)
	if countExact(open, coldLine) != 1 {
		t.Fatalf("cold open lines = %q, want exactly one %q", open, coldLine)
	}
	if slices.ContainsFunc(open, func(l string) bool { return strings.HasPrefix(l, "capture: open parked") }) {
		t.Fatalf("a cold open reported a parked reuse: %q", open)
	}
	s1.Stop()
	rec.drain(t) // hold 1's stop line

	s2, err := c.OpenSession(nil, nil)
	if err != nil {
		t.Fatalf("parked OpenSession: %v", err)
	}
	open = rec.drain(t)
	if len(open) != 1 || open[0] != "capture: open parked (fake device reused)" {
		t.Fatalf("parked open lines = %q, want exactly one parked reuse", open)
	}
	s2.Stop()
	rec.drain(t)

	devices()[0].failStarts = 1
	s3, err := c.OpenSession(nil, nil)
	if err != nil {
		t.Fatalf("OpenSession after a failing parked restart: %v", err)
	}
	open = rec.drain(t)
	if countExact(open, "capture: parked restart failed (fake start failure), re-initializing") != 1 {
		t.Fatalf("fallback lines = %q, want the restart failure", open)
	}
	if countExact(open, coldLine) != 1 {
		t.Fatalf("fallback lines = %q, want exactly one fresh cold open", open)
	}
	s3.Stop()
}

// TestSetEventSinkNilDisables: a nil sink disables emission; a sink set
// afterwards is live again.
func TestSetEventSinkNilDisables(t *testing.T) {
	var n atomic.Int32
	counting := func(string) { n.Add(1) }
	SetEventSink(counting)
	t.Cleanup(func() { SetEventSink(nil) })
	emit("capture: stop frames=%d", 1)
	if got := n.Load(); got != 1 {
		t.Fatalf("emits reached the sink %d times, want 1", got)
	}
	SetEventSink(nil)
	emit("capture: stop frames=%d", 1)
	if got := n.Load(); got != 1 {
		t.Fatalf("a nil sink still received an emit (%d)", got)
	}
	SetEventSink(counting)
	emit("capture: stop frames=%d", 1)
	if got := n.Load(); got != 2 {
		t.Fatalf("a re-set sink received %d emits in total, want 2", got)
	}
}

// TestCloseHoldsMutexThroughUninit and TestStartHoldsMutexThroughAcquire pin
// the deferred unlocks: while the guarded call runs, another goroutine must
// not be able to take devMu.
func TestCloseHoldsMutexThroughUninit(t *testing.T) {
	c := newTestCapture()
	entered := make(chan struct{})
	release := make(chan struct{})
	c.idle = &liveDevice{dev: blockingDevice{entered: entered, release: release}}
	done := make(chan struct{})
	go func() { c.Close(); close(done) }()
	<-entered
	if c.devMu.TryLock() {
		c.devMu.Unlock()
		t.Fatal("Close released devMu while Uninit was still running")
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close never returned")
	}
	if c.idle != nil {
		t.Fatal("Close did not drain the idle slot")
	}
}

type blockingDevice struct {
	entered, release chan struct{}
}

func (b blockingDevice) Start() error               { return nil }
func (b blockingDevice) Stop() error                { return nil }
func (b blockingDevice) describe() (string, string) { return "", "" }
func (b blockingDevice) Uninit()                    { b.entered <- struct{}{}; <-b.release }

func TestStartHoldsMutexThroughAcquire(t *testing.T) {
	c := newTestCapture()
	s := c.session(nil, nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	orig := initDevice
	initDevice = func(*Capture, DeviceCallbacks) (device, error) {
		entered <- struct{}{}
		<-release
		return &fakeDevice{cbs: DeviceCallbacks{}}, nil
	}
	t.Cleanup(func() { initDevice = orig })
	done := make(chan error, 1)
	go func() { done <- s.Start() }()
	<-entered
	if s.cap.devMu.TryLock() {
		s.cap.devMu.Unlock()
		t.Fatal("Start released devMu while acquire was still opening the device")
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start never returned")
	}
	if s.dev == nil {
		t.Fatal("Start did not bind the device")
	}
}

// TestStopPeakKeepsMaximum: a quieter packet must not pull the hold's peak
// down — the stop line reports the maximum level seen.
func TestStopPeakKeepsMaximum(t *testing.T) {
	rec := stubEventSink(t)
	c := newTestCapture()
	var frames frameRecorder
	s := c.session(frames.onFrame, frames.onLost)
	s.onData([]byte{0x00, 0x10}, 1, false) // level ~0.400
	s.onData([]byte{0x00, 0x08}, 1, false) // level ~0.200
	s.Stop()
	lines := rec.drain(t)
	want := "capture: stop frames=2 silent=0 peak=0.400"
	if len(lines) != 1 || lines[0] != want {
		t.Fatalf("stop lines = %q, want exactly [%q]", lines, want)
	}
}

func TestFrameLevelSumsSamplePairs(t *testing.T) {
	want := 1024.0 / 32767 * 3.2
	if got := frameLevel([]byte{0x00, 0x04, 0x00, 0xFC}); math.Abs(got-want) > 1e-9 {
		t.Fatalf("frameLevel(±1024) = %v, want %v", got, want)
	}
	if got := frameLevel([]byte{0x00, 0x04, 0x00, 0xFC, 0x7F}); math.Abs(got-want) > 1e-9 {
		t.Fatalf("frameLevel with a trailing partial sample = %v, want %v", got, want)
	}
}

type recordHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordHandler) Handle(_ context.Context, rec slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, rec)
	return nil
}

func (h *recordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordHandler) WithGroup(string) slog.Handler      { return h }

// stubSlog captures the package-level slog output and restores the previous
// default logger on cleanup.
func stubSlog(t *testing.T) func() []slog.Record {
	t.Helper()
	h := &recordHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func() []slog.Record {
		h.mu.Lock()
		defer h.mu.Unlock()
		return append([]slog.Record(nil), h.records...)
	}
}

func recordAttr(rec slog.Record, key string) (any, bool) {
	var found any
	ok := false
	rec.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			found, ok = a.Value.Any(), true
			return false
		}
		return true
	})
	return found, ok
}

func findRecord(records []slog.Record, msg string) *slog.Record {
	for i := range records {
		if records[i].Message == msg {
			return &records[i]
		}
	}
	return nil
}

// TestParkedRestartFailureLogsDebug pins the debug line the parked-restart
// fallback writes next to its event line.
func TestParkedRestartFailureLogsDebug(t *testing.T) {
	records := stubSlog(t)
	rec := stubEventSink(t)
	c := newTestCapture()
	devices := stubInit(t)

	s1, err := c.OpenSession(nil, nil)
	if err != nil {
		t.Fatalf("cold open: %v", err)
	}
	s1.Stop()
	rec.drain(t)
	devices()[0].failStarts = 1
	s2, err := c.OpenSession(nil, nil)
	if err != nil {
		t.Fatalf("open with a failing parked restart: %v", err)
	}
	s2.Stop()
	r := findRecord(records(), "capture: parked device restart failed, re-initializing")
	if r == nil {
		t.Fatal("the parked-restart failure was not logged")
	}
	if v, ok := recordAttr(*r, "error"); !ok || v != errFakeStart {
		t.Fatalf("debug record error attr = %v (%v), want %v", v, ok, errFakeStart)
	}
}

// TestStarvedStopMarksThePool pins the zero-frame verdict: a hold that ended
// without a single frame after at least a second of streaming means the
// device opened but delivered nothing (the Bluetooth HFP death signature),
// and the next acquire must rebuild instead of handing out another silent
// hold. startedAt is set explicitly in each case, so the verdict is
// deterministic without real sleeps.
func TestStarvedStopMarksThePool(t *testing.T) {
	t.Run("zero frames after a second forces a rebuild", func(t *testing.T) {
		records := stubSlog(t)
		c := newTestCapture()
		devices := stubInit(t)
		var rec frameRecorder
		s1, err := c.OpenSession(rec.onFrame, rec.onLost)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		// The device "streamed" for two seconds and delivered nothing.
		// REAL-TIME: backdating startedAt to build the starved scenario.
		s1.startedAt = time.Now().Add(-2 * time.Second)
		s1.Stop()
		if devices()[0].uninits != 0 {
			t.Fatalf("uninits = %d, want 0 (the park itself is deliberate)", devices()[0].uninits)
		}
		if !c.lastStarved.Load() {
			t.Fatal("a zero-frame hold after a second did not mark the pool starved")
		}

		// The next acquire destroys the parked (dead) device and cold-opens,
		// with the Warn keeping the self-heal visible.
		s2, err := c.OpenSession(rec.onFrame, rec.onLost)
		if err != nil {
			t.Fatalf("open after a starved hold: %v", err)
		}
		if devices()[0].uninits != 1 {
			t.Fatalf("starved park uninits = %d, want 1 (the dead device is rebuilt)", devices()[0].uninits)
		}
		if len(devices()) != 2 {
			t.Fatalf("devices = %d, want 2 (a fresh device, not the starved park)", len(devices()))
		}
		if findRecord(records(), "capture: previous hold starved, device rebuilt") == nil {
			t.Fatal("the starved rebuild was not warned")
		}
		if c.lastStarved.Load() {
			t.Fatal("the starved flag survived its own rebuild")
		}

		// The rebuilt device parks and is reused normally afterwards.
		s2.Stop()
		s3, err := c.OpenSession(nil, nil)
		if err != nil {
			t.Fatalf("third open: %v", err)
		}
		if len(devices()) != 2 || devices()[1].starts != 2 {
			t.Fatalf("third open = (%d devices, %d starts), want (2, 2) (the rebuilt park is reused)",
				len(devices()), devices()[1].starts)
		}
		s3.Stop()
	})
	t.Run("a fast zero-frame stop is not a starve", func(t *testing.T) {
		c := newTestCapture()
		devices := stubInit(t)
		var rec frameRecorder
		s, err := c.OpenSession(rec.onFrame, rec.onLost)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		// A session that stops within a second of starting legitimately has
		// zero frames: the verdict must stay off.
		// REAL-TIME: a just-started session, exercising the verdict's floor.
		s.startedAt = time.Now()
		s.Stop()
		if c.lastStarved.Load() {
			t.Fatal("a fast zero-frame stop was judged a starved device")
		}
		s2, err := c.OpenSession(nil, nil)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		if len(devices()) != 1 || devices()[0].uninits != 0 {
			t.Fatalf("(devices %d, uninits %d), want (1, 0) (a healthy park is reused)",
				len(devices()), devices()[0].uninits)
		}
		s2.Stop()
	})
	t.Run("frames present never starve", func(t *testing.T) {
		c := newTestCapture()
		var rec frameRecorder
		s := c.session(rec.onFrame, rec.onLost)
		s.onData([]byte{0x00, 0x10}, 1, false)
		// REAL-TIME: backdating startedAt; the assertion is on lastStarved.
		s.startedAt = time.Now().Add(-2 * time.Second)
		s.Stop()
		if c.lastStarved.Load() {
			t.Fatal("a hold that delivered frames was judged starved")
		}
	})
}
