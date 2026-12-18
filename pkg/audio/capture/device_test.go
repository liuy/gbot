package capture

// Device/sink lifecycle tests ported from audiogo_internal_test.go
// (TestSinkRuns, TestDeviceLifecycle, TestDeviceBackendFailureThenRestart,
// TestDeviceStopCallbackMayRestart, TestDeviceUninitRejectsRestart,
// TestDeviceStartError): run-numbering, Start-after-Stop, failed-run release,
// closing rejecting Start, and the Stop callback running outside the lock.
// The assertions are unchanged; only the fake grew a describe method.

import (
	"errors"
	"testing"
	"time"
)

func TestSinkRuns(t *testing.T) {
	var stops int
	s := &sink{onStop: func() { stops++ }}
	s.fail(0) // not started
	first := s.begin()
	second := s.begin()
	s.fail(first) // a late failure of an old run must not stop the new one
	if !s.isStarted() || stops != 0 {
		t.Fatalf("stale failure stopped the device: started=%v stops=%d", s.isStarted(), stops)
	}
	s.fail(second)
	s.fail(second)
	if s.isStarted() || stops != 1 {
		t.Fatalf("started=%v stops=%d, want stopped once", s.isStarted(), stops)
	}
	s.process(nil, 1, true) // nil Data is allowed
}

// fakeStream records calls and lets a test simulate a backend failure.
type fakeStream struct {
	sink              *sink
	run               uint64
	starts, stops     int
	closed            bool
	startErr, stopErr error
}

func (f *fakeStream) start(run uint64) error {
	f.starts++
	f.run = run
	return f.startErr
}

func (f *fakeStream) stop() error {
	f.stops++
	return f.stopErr
}

func (f *fakeStream) close() { f.closed = true }

func (f *fakeStream) describe() (string, string) { return "", "" }

func newFakeDevice(cb DeviceCallbacks) (*Device, *fakeStream) {
	s := &sink{data: cb.Data, onStop: cb.Stop}
	f := &fakeStream{sink: s}
	return &Device{sink: s, stream: f}, f
}

func TestDeviceLifecycle(t *testing.T) {
	var stops int
	dev, f := newFakeDevice(DeviceCallbacks{Stop: func() { stops++ }})
	if err := dev.Stop(); err != nil || f.stops != 0 {
		t.Fatalf("Stop before Start: %v stops=%d", err, f.stops)
	}
	if err := dev.Start(); err != nil || !dev.IsStarted() {
		t.Fatal(err)
	}
	if err := dev.Start(); err != nil || f.starts != 1 {
		t.Fatalf("second Start must be a no-op: starts=%d", f.starts)
	}
	if err := dev.Stop(); err != nil || dev.IsStarted() || stops != 1 || f.stops != 1 {
		t.Fatalf("Stop: err=%v started=%v callbacks=%d stops=%d", err, dev.IsStarted(), stops, f.stops)
	}
	dev.Uninit()
	if !f.closed || dev.Start() != ErrDeviceNotInitialized {
		t.Fatal("Uninit must close the stream")
	}
	dev.Uninit() // second Uninit is a no-op
}

func TestDeviceBackendFailureThenRestart(t *testing.T) {
	var stops int
	dev, f := newFakeDevice(DeviceCallbacks{Stop: func() { stops++ }})
	if err := dev.Start(); err != nil {
		t.Fatal(err)
	}
	f.sink.fail(f.run) // the backend worker died
	if dev.IsStarted() || stops != 1 {
		t.Fatalf("failure: started=%v stops=%d", dev.IsStarted(), stops)
	}
	// Start must release the failed run before starting a new one.
	if err := dev.Start(); err != nil || f.stops != 1 || f.starts != 2 || !dev.IsStarted() {
		t.Fatalf("restart: err=%v stops=%d starts=%d", err, f.stops, f.starts)
	}
	dev.Uninit()
	if stops != 2 || f.stops != 2 {
		t.Fatalf("Uninit: callbacks=%d stops=%d", stops, f.stops)
	}
}

// TestDeviceStartReleaseFailureSurfaces: when the release of the failed run
// itself fails, Start returns that error and the new run never begins.
func TestDeviceStartReleaseFailureSurfaces(t *testing.T) {
	dev, f := newFakeDevice(DeviceCallbacks{})
	if err := dev.Start(); err != nil {
		t.Fatal(err)
	}
	f.sink.fail(f.run)
	f.stopErr = ErrFailedToStopBackendDevice
	if err := dev.Start(); err != ErrFailedToStopBackendDevice || dev.IsStarted() || f.starts != 1 || f.stops != 1 {
		t.Fatalf("release failure: err=%v started=%v starts=%d stops=%d", err, dev.IsStarted(), f.starts, f.stops)
	}
	f.stopErr = nil
	// The failed release already cleared running, so the retry starts the
	// new run without another stop.
	if err := dev.Start(); err != nil || !dev.IsStarted() || f.starts != 2 || f.stops != 1 {
		t.Fatalf("retry: err=%v started=%v starts=%d stops=%d", err, dev.IsStarted(), f.starts, f.stops)
	}
	dev.Uninit()
}

func TestDeviceStopCallbackMayRestart(t *testing.T) {
	var dev *Device
	restarted := false
	dev, _ = newFakeDevice(DeviceCallbacks{Stop: func() {
		if !restarted {
			restarted = true
			if err := dev.Start(); err != nil { // must not deadlock
				t.Error(err)
			}
		}
	}})
	if err := dev.Start(); err != nil {
		t.Fatal(err)
	}
	if err := dev.Stop(); err != nil {
		t.Fatal(err)
	}
	if !dev.IsStarted() {
		t.Fatal("Start from the Stop callback did not take effect")
	}
	dev.Uninit()
}

func TestDeviceUninitRejectsRestart(t *testing.T) {
	var dev *Device
	var f *fakeStream
	var startErr error
	dev, f = newFakeDevice(DeviceCallbacks{Stop: func() {
		startErr = dev.Start()
	}})
	if err := dev.Start(); err != nil {
		t.Fatal(err)
	}
	dev.Uninit()
	if startErr != ErrDeviceNotInitialized {
		t.Fatalf("Start from the Stop callback during Uninit: %v", startErr)
	}
	if f.starts != 1 || f.stops != 1 || !f.closed || dev.IsStarted() {
		t.Fatalf("starts=%d stops=%d closed=%v started=%v", f.starts, f.stops, f.closed, dev.IsStarted())
	}
}

func TestDeviceStartError(t *testing.T) {
	dev, f := newFakeDevice(DeviceCallbacks{})
	f.startErr = ErrFailedToStartBackendDevice
	if err := dev.Start(); err != ErrFailedToStartBackendDevice || dev.IsStarted() {
		t.Fatalf("got %v started=%v", err, dev.IsStarted())
	}
	if err := dev.Stop(); err != nil || f.stops != 0 {
		t.Fatal("a failed start must not be stopped")
	}
	f.startErr = nil
	f.stopErr = ErrFailedToStopBackendDevice
	if err := dev.Start(); err != nil {
		t.Fatal(err)
	}
	dev.Uninit() // a failed stop still closes
	if !f.closed {
		t.Fatal("stream not closed after failed stop")
	}
}

// TestNewDeviceWithoutBackendIsNull: with no platform opener registered,
// newDevice falls back to the null stream and the device describes it. The
// lifecycle then runs through the real null stream: Start delivers silent
// packets, Stop, and Uninit closes the stream (the null backend's close is a
// no-op: the ticker and quit channel are released by stop) and rejects a
// restart.
func TestNewDeviceWithoutBackendIsNull(t *testing.T) {
	origOpen, origName := backendOpen, backendName
	backendOpen, backendName = nil, "null"
	t.Cleanup(func() { backendOpen, backendName = origOpen, origName })
	packets := make(chan uint32, 1)
	dev, err := newDevice(&Capture{}, DeviceCallbacks{Data: func(_ []byte, frames uint32, _ bool) {
		select {
		case packets <- frames:
		default:
		}
	}})
	if err != nil {
		t.Fatalf("newDevice: %v", err)
	}
	if _, ok := dev.stream.(*nullStream); !ok {
		t.Fatalf("stream type %T, want *nullStream", dev.stream)
	}
	name, format := dev.describe()
	if name != "null device" || format != "16000Hz 1ch s16 -> passthrough" {
		t.Fatalf("describe = (%q, %q)", name, format)
	}
	if err := dev.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case frames := <-packets:
		if frames != 320 {
			t.Fatalf("packet = %d frames, want 320", frames)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no packet within 2s")
	}
	if err := dev.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	dev.Uninit()
	if dev.stream != nil {
		t.Fatalf("stream %T still held after Uninit", dev.stream)
	}
	if err := dev.Start(); !errors.Is(err, ErrDeviceNotInitialized) {
		t.Fatalf("Start after Uninit = %v, want ErrDeviceNotInitialized", err)
	}
}

func TestFramesPerPeriodTable(t *testing.T) {
	cases := []struct {
		rate uint32
		want uint32
	}{
		{0, 1},
		{24, 1},
		{50, 1},
		{1000, 20},
		{16000, 320},
		{44100, 882},
		{49950, 999},
		{96000, 1920},
	}
	for _, c := range cases {
		if got := framesPerPeriod(c.rate); got != c.want {
			t.Errorf("framesPerPeriod(%d) = %d, want %d", c.rate, got, c.want)
		}
	}
}

// TestPeriodGeometry pins the audiogo period defaults and the packet they
// produce: 20 ms of 16 kHz mono s16 is the 320-frame / 640-byte packet every
// backend hands upward. The count of three periods feeds the platform
// geometries (the WASAPI duration, the ALSA paramPeriods range, the
// AudioQueue buffer count) that no linux test compiles, so the literal is
// that constant's only observable here.
func TestPeriodGeometry(t *testing.T) {
	if periodMillis != 20 || periods != 3 {
		t.Fatalf("period defaults = %d ms x %d periods, want 20 x 3", periodMillis, periods)
	}
	if got := framesPerPeriod(outRate); got != 320 {
		t.Fatalf("framesPerPeriod(16 kHz) = %d, want 320", got)
	}
	st, err := openNull(nil, &sink{data: func([]byte, uint32, bool) {}})
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	ns := st.(*nullStream)
	if ns.frames != 320 || len(ns.buf) != 640 {
		t.Fatalf("null packet = %d frames / %d bytes, want 320/640", ns.frames, len(ns.buf))
	}
}

func TestNewDeviceWiresSinkCallbacks(t *testing.T) {
	origOpen := backendOpen
	backendOpen = nil
	t.Cleanup(func() { backendOpen = origOpen })
	var dataN, stopN int
	dev, err := newDevice(&Capture{}, DeviceCallbacks{
		Data: func([]byte, uint32, bool) { dataN++ },
		Stop: func() { stopN++ },
	})
	if err != nil {
		t.Fatal(err)
	}
	if dev.sink.data == nil || dev.sink.onStop == nil {
		t.Fatal("newDevice left a callback unwired")
	}
	dev.sink.process(nil, 0, false)
	dev.sink.notifyStop()
	if dataN != 1 || stopN != 1 {
		t.Fatalf("callbacks: data=%d stop=%d, want 1 and 1", dataN, stopN)
	}
}

func TestDeviceStartGuards(t *testing.T) {
	dev := &Device{sink: &sink{}}
	if err := dev.Start(); err != ErrDeviceNotInitialized {
		t.Fatalf("Start with no stream = %v, want ErrDeviceNotInitialized", err)
	}
	dev2, f := newFakeDevice(DeviceCallbacks{})
	dev2.closing = true
	if err := dev2.Start(); err != ErrDeviceNotInitialized {
		t.Fatalf("Start on a closing device = %v, want ErrDeviceNotInitialized", err)
	}
	if f.starts != 0 {
		t.Fatalf("a closing device started its stream (%d starts)", f.starts)
	}
}

func TestDeviceStopUninitialized(t *testing.T) {
	dev := &Device{sink: &sink{}}
	if err := dev.Stop(); err != ErrDeviceNotInitialized {
		t.Fatalf("Stop with no stream = %v, want ErrDeviceNotInitialized", err)
	}
	if !dev.mu.TryLock() {
		dev.mu.Unlock()
		t.Fatal("Stop on an uninitialized device left dev.mu locked")
	}
}

func TestDeviceStopIsSingleShot(t *testing.T) {
	dev, f := newFakeDevice(DeviceCallbacks{})
	if err := dev.Start(); err != nil {
		t.Fatal(err)
	}
	f.stopErr = ErrFailedToStopBackendDevice
	if err := dev.Stop(); err != ErrFailedToStopBackendDevice {
		t.Fatalf("Stop = %v, want the stream's stop error", err)
	}
	if f.stops != 1 {
		t.Fatalf("stops = %d after the first Stop, want 1", f.stops)
	}
	if err := dev.Stop(); err != nil {
		t.Fatalf("second Stop = %v, want nil", err)
	}
	if f.stops != 1 {
		t.Fatalf("an idle device stopped its stream again (%d stops)", f.stops)
	}
}

// blockingStream parks inside the call a test chooses, so the test can probe
// whether the Device still holds its mutex while that call runs.
type blockingStream struct {
	entered, release chan struct{}
}

func (b *blockingStream) start(uint64) error {
	b.entered <- struct{}{}
	<-b.release
	return nil
}

func (b *blockingStream) stop() error { return nil }

func (b *blockingStream) close() {
	b.entered <- struct{}{}
	<-b.release
}

func (b *blockingStream) describe() (string, string) { return "", "" }

func TestDeviceStartHoldsMutexThroughStreamStart(t *testing.T) {
	f := &blockingStream{entered: make(chan struct{}), release: make(chan struct{})}
	dev := &Device{sink: &sink{}, stream: f}
	done := make(chan error, 1)
	go func() { done <- dev.Start() }()
	<-f.entered
	if dev.mu.TryLock() {
		dev.mu.Unlock()
		t.Fatal("Start released dev.mu while stream.start was running")
	}
	close(f.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start never returned")
	}
	if !dev.running {
		t.Fatal("Start did not mark the device running")
	}
}

func TestDeviceUninitHoldsMutexThroughStreamClose(t *testing.T) {
	f := &blockingStream{entered: make(chan struct{}), release: make(chan struct{})}
	dev := &Device{sink: &sink{}, stream: f}
	done := make(chan struct{})
	go func() { dev.Uninit(); close(done) }()
	<-f.entered
	if dev.mu.TryLock() {
		dev.mu.Unlock()
		t.Fatal("Uninit released dev.mu while stream.close was running")
	}
	close(f.release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Uninit never returned")
	}
	if dev.stream != nil {
		t.Fatal("Uninit did not clear the stream")
	}
}
