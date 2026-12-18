package capture

import "sync"

// stream is an initialized device of a backend (audiogo backend.go). Data
// callbacks are only made between start and the return of stop. A stream
// that stops on its own error calls sink.fail(run) after its worker has
// exited; stop must still be called.
type stream interface {
	start(run uint64) error
	// stop is synchronous and idempotent: no Data callback runs after it returns.
	stop() error
	close()
	// describe names the device and its conversion for the `capture: open
	// cold` event line; the name is "" when the backend has none.
	describe() (name, format string)
}

// backendOpen is the platform opener, set by the platform file's init; nil
// selects the timer-driven null backend, so the chain always ends at a
// stream. backendName is what the event lines call it.
var (
	backendOpen func(c *Capture, s *sink) (stream, error)
	backendName = "null"
)

// periodMillis and periods are audiogo's defaults for our fixed config: 20 ms
// periods, three of them.
const (
	periodMillis = 20
	periods      = 3
)

// framesPerPeriod is the period size at the given rate (audiogo
// deviceParams.framesPerPeriod with no explicit frame count).
func framesPerPeriod(rate uint32) uint32 {
	return max(1, uint32(uint64(rate)*uint64(periodMillis)/1000))
}

// sink connects a stream to the Device that owns it (audiogo backend.go).
// Every start is a numbered run, so that a backend reporting a failure late
// cannot stop a later run.
type sink struct {
	data   func(in []byte, frames uint32, silent bool)
	onStop func()

	mu      sync.Mutex
	run     uint64
	started bool
}

func (s *sink) process(in []byte, frames uint32, silent bool) {
	if s.data != nil {
		s.data(in, frames, silent)
	}
}

// begin starts a new run and returns its number.
func (s *sink) begin() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run++
	s.started = true
	return s.run
}

func (s *sink) isStarted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started
}

// finish marks run stopped. It reports whether this call stopped it, which
// is when the Stop callback must be called.
func (s *sink) finish(run uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || s.run != run {
		return false
	}
	s.started = false
	return true
}

func (s *sink) notifyStop() {
	if s.onStop != nil {
		s.onStop()
	}
}

// fail is called by a backend whose stream stopped on an error.
func (s *sink) fail(run uint64) {
	if s.finish(run) {
		s.notifyStop()
	}
}

// Device is a streaming instance (audiogo device.go, capture only). The
// config validation InitDevice did is gone with the config: newDevice is the
// sink, the platform open, and this struct.
type Device struct {
	mu      sync.Mutex
	sink    *sink
	stream  stream
	run     uint64 // run number of the last successful start
	running bool   // stream.start succeeded and stream.stop is still due
	closing bool   // Uninit has begun; Start is rejected
}

func newDevice(c *Capture, cbs DeviceCallbacks) (*Device, error) {
	s := &sink{data: cbs.Data, onStop: cbs.Stop}
	open := backendOpen
	if open == nil {
		open = openNull
	}
	st, err := open(c, s)
	if err != nil {
		return nil, err
	}
	return &Device{sink: s, stream: st}, nil
}

// Start activates the device. Starting a started device is a no-op.
func (dev *Device) Start() error {
	dev.mu.Lock()
	defer dev.mu.Unlock()
	if dev.stream == nil || dev.closing {
		return ErrDeviceNotInitialized
	}
	if dev.running {
		if dev.sink.isStarted() {
			return nil
		}
		// The previous run stopped on a backend error; release it first.
		dev.running = false
		if err := dev.stream.stop(); err != nil {
			return err
		}
	}
	run := dev.sink.begin()
	if err := dev.stream.start(run); err != nil {
		dev.sink.finish(run)
		return err
	}
	dev.run, dev.running = run, true
	return nil
}

func (dev *Device) IsStarted() bool {
	return dev.sink.isStarted()
}

// Stop puts the device to sleep, but does not uninitialize it. No data
// callback runs after Stop returns. The Stop callback is called without
// internal locks held, so it may call Start.
func (dev *Device) Stop() error {
	dev.mu.Lock()
	if dev.stream == nil {
		dev.mu.Unlock()
		return ErrDeviceNotInitialized
	}
	if !dev.running {
		dev.mu.Unlock()
		return nil
	}
	dev.running = false
	err := dev.stream.stop()
	notify := dev.sink.finish(dev.run)
	dev.mu.Unlock()
	if notify {
		dev.sink.notifyStop()
	}
	return err
}

// Uninit uninitializes a device. This will explicitly stop the device; it is
// harmless if Stop was already called.
func (dev *Device) Uninit() {
	// Reject Start from here on, including from the Stop callback, so that
	// the stream is stopped when it is closed.
	dev.mu.Lock()
	dev.closing = true
	dev.mu.Unlock()
	// A failed stop still leaves the stream released; close it regardless.
	if err := dev.Stop(); err == ErrDeviceNotInitialized {
		return
	}
	dev.mu.Lock()
	defer dev.mu.Unlock()
	if dev.stream != nil {
		dev.stream.close()
		dev.stream = nil
	}
}

// describe delegates to the stream. The stream pointer is immutable between
// newDevice and Uninit, and every caller (the cold-open emission) runs under
// the Capture's devMu with Uninit, so no lock is taken here.
func (dev *Device) describe() (name, format string) {
	return dev.stream.describe()
}
