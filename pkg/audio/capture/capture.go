// Package capture wraps the platform capture API into a process-level
// context and per-utterance device sessions. The desktop bridge
// (cmd/gbot/voicebridge.go) receives each session's frames through the
// session's onFrame callback and streams them base64-encoded into the page
// (ExecJS window.__voiceFrame); the page feeds them to its own /ws/stt
// session. Every stream delivers 16 kHz mono s16le through codec.go,
// whatever the device runs natively.
package capture

import (
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// DeviceCallbacks contains the callbacks of one initialized device.
type DeviceCallbacks struct {
	// Data delivers one packet of 16 kHz mono s16le PCM (frames = len(in)/2:
	// two bytes per frame, every stream derives it through codec.go's
	// outFrames). silent is set when the backend flagged the packet as
	// silence (WASAPI AUDCLNT_BUFFERFLAGS_SILENT, the null backend): the
	// bytes are zeros either way, but the flag separates "the OS says the mic
	// is silent" from "packets of zeros nobody flagged", which are the two
	// shapes the all-zero investigation has to tell apart.
	Data func(in []byte, frames uint32, silent bool)
	// Stop is called when the device stopped.
	Stop func()
}

// device is the slice of the backend Device the pool touches; *Device
// satisfies it directly. The indirection exists only so tests can stub
// device lifecycles without audio hardware.
type device interface {
	Start() error
	Stop() error
	Uninit()
	// describe names the device and its conversion for the open event.
	describe() (name, format string)
}

// initDevice is the seam tests replace; production binds newDevice.
var initDevice = func(c *Capture, cbs DeviceCallbacks) (device, error) {
	return newDevice(c, cbs)
}

// Capture owns the process-level backend: the platform opener is selected
// once at init (New records its name) and devices are opened per session,
// then parked (stream stopped, device still open) in the single-slot idle
// pool between sessions, so a dictation hold pays the expensive device
// activation once, not per hold. devMu serializes every device lifecycle
// transition (open, park, take, destroy) so the bridge's synchronous orphan
// Stop never overlaps the next session's open. Device routing itself is the
// OS's job (the WASAPI client is activated through the default-device
// abstraction, which the OS migrates on default changes) — the pool never
// consults the endpoint identity.
type Capture struct {
	// backend is the platform opener's name for the event lines.
	backend string
	devMu   sync.Mutex
	// idle is the parked device, nil when the slot is empty; guarded by devMu.
	idle *liveDevice
	// lastStarved is set when a session ends with zero frames: the device
	// opened fine but delivered nothing at all (Bluetooth HFP link death
	// behaves exactly this way — no error, no callback, just silence). The
	// next acquire destroys the parked device and cold-opens rather than
	// handing the user another silent hold. atomic: written by Session.Stop,
	// read under devMu in acquire.
	lastStarved atomic.Bool
}

// New returns the process-level capture. It cannot fail: the platform
// backend chain always ends at the null backend, so a machine with no audio
// hardware still gets silent frames. The idle pool is always on; there is no
// option to disable it.
func New() *Capture {
	return &Capture{backend: backendName}
}

// Close drains the idle pool: the parked device is the only process-level
// resource the pool defers. No production caller exists today (the daemon
// has no shutdown hook), so it completes the pool's lifecycle for tests.
func (c *Capture) Close() {
	c.devMu.Lock()
	defer c.devMu.Unlock()
	if c.idle != nil {
		c.idle.dev.Uninit()
		c.idle = nil
	}
}

// liveDevice bridges one opened device to whichever Session currently owns
// it. The backend binds callbacks at open time into its own sink with no way
// to re-bind them, so the bridge is fixed per device and the session is the
// variable. The feed lives on the device (not the Capture) because the
// reclaim race hands the old device's Stop to the reclaiming caller: while
// that device is still running, its callbacks must route to the old session,
// not to whatever the next session is doing. The feed is CAS'd to nil at
// park, so an idle device retains no session and no frame sink.
type liveDevice struct {
	dev  device
	feed atomic.Pointer[Session]
}

// onData runs on the audio thread: it never locks.
func (d *liveDevice) onData(in []byte, frames uint32, silent bool) {
	if s := d.feed.Load(); s != nil {
		s.onData(in, frames, silent)
	}
}

// onStop runs on a backend thread under the same discipline as onData: a
// nil feed (parked or torn-down device) drops the callback.
func (d *liveDevice) onStop() {
	if s := d.feed.Load(); s != nil {
		s.onStop()
	}
}

// acquire binds s to a running device, reusing the parked one when the slot
// holds it. Caller holds devMu.
func (c *Capture) acquire(s *Session) (*liveDevice, error) {
	if c.lastStarved.Load() {
		// The previous hold got zero frames: the parked stream is dead even
		// though its Start succeeded. Destroy and cold-open rather than
		// handing the user another silent hold. The Warn keeps the device
		// layer's failure visible instead of masked by the self-heal.
		if c.idle != nil {
			c.idle.dev.Uninit()
			c.idle = nil
		}
		c.lastStarved.Store(false)
		slog.Warn("capture: previous hold starved, device rebuilt")
	}
	if parked := c.idle; parked != nil {
		c.idle = nil
		parked.feed.Store(s)
		err := parked.dev.Start()
		if err == nil {
			emit("capture: open parked (%s device reused)", c.backend)
			return parked, nil
		}
		// The parked stream is not running, so OS routing does not cover it:
		// the endpoint may have vanished while parked (device uninstalled,
		// dock unplugged). Destroy and pay a full open rather than surfacing
		// the stale-device error. This fallback is also the reopen-time
		// re-validation. The error is swallowed on purpose, so it goes to both
		// logs: without it a device that keeps vanishing looks like a plain
		// silent restart in the field.
		slog.Debug("capture: parked device restart failed, re-initializing", "error", err)
		emit("capture: parked restart failed (%v), re-initializing", err)
		parked.dev.Uninit()
	}
	d := &liveDevice{}
	dev, err := initDevice(c, DeviceCallbacks{
		Data: d.onData,
		Stop: d.onStop,
	})
	if err != nil {
		return nil, err
	}
	d.dev = dev
	d.feed.Store(s) // before Start: the audio thread can callback first
	if err := d.dev.Start(); err != nil {
		// A failed Start calls sink.finish WITHOUT notifyStop (Device.Start
		// in backend.go): no Stop callback fires on this path. done is kept
		// defensive: it marks the session terminal so a later Stop() is a
		// full no-op (no park, no callbacks).
		s.done.Store(true)
		d.feed.Store(nil)
		dev.Uninit()
		return nil, err
	}
	name, format := dev.describe()
	emit("capture: open cold %s %q %s", c.backend, name, format)
	return d, nil
}

// Session binds one capture device for its lifetime; the device itself may
// outlive the session, parked in the Capture's idle pool, which owns it
// between sessions. Start opens the default device at its native format and
// streams 16 kHz mono s16 frames into the session's callbacks.
type Session struct {
	cap *Capture
	// onFrame is the frame sink: called on the audio thread with a copied
	// 16 kHz mono s16le block and its mic level. It may block — while the
	// consumer is busy, WASAPI's one-second endpoint buffer is the backstop
	// and no frames are lost; there is no queue behind the callback.
	onFrame func(pcm []byte, level float64)
	// onLost is the device-loss sink: called at most once, on whatever
	// backend thread reported the failure.
	onLost func()
	dev    *liveDevice // guarded by cap.devMu
	// startedAt marks when the device began streaming; the starved verdict
	// needs it because a session that stops within milliseconds of starting
	// legitimately has zero frames and must NOT be judged a dead device.
	startedAt time.Time // guarded by cap.devMu
	// closing spans the whole deliberate Stop (Stop+Uninit): the backend runs
	// the SAME Stop callback for a client-initiated stop and a backend
	// failure, and Uninit re-triggers it after Stop already fired it. Only
	// the flag separates "user released the key" from "device vanished".
	closing atomic.Bool
	// done marks Stop (or a failed Start) as already run; the callback
	// swallow and Stop's idempotence both hang off it.
	done atomic.Bool
	// lost marks a backend failure; the teardown in Stop consults it to
	// destroy the device instead of parking it. Stored before onLost runs,
	// so a Stop that happens-after the loss callback sees it.
	lost atomic.Bool
	// lostOnce delivers the loss to onLost at most once.
	lostOnce sync.Once
	// frameCount and silentCount count the frames the backend delivered and
	// how many of those it flagged silent; peak is the highest frame level of
	// the hold as float64 bits. All three feed the stop event line.
	frameCount  atomic.Uint64
	silentCount atomic.Uint64
	peak        atomic.Uint64
}

// session builds one Session wired to the frame and loss callbacks. Each
// start takes the parked device when the slot holds one, else pays a fresh
// open; the busy slot in the bridge, not the Capture, enforces "one at a
// time".
func (c *Capture) session(onFrame func(pcm []byte, level float64), onLost func()) *Session {
	return &Session{cap: c, onFrame: onFrame, onLost: onLost}
}

// Start opens and starts the default capture device: the OS-managed default,
// migrated by the OS itself when it changes. Single-shot per session: a
// second Start rebinds a new device and orphans the running one in the pool,
// which is worse than before pooling (the orphan stays open).
func (s *Session) Start() error {
	s.cap.devMu.Lock()
	defer s.cap.devMu.Unlock()
	d, err := s.cap.acquire(s)
	if err != nil {
		return err
	}
	s.dev = d
	s.startedAt = time.Now()
	return nil
}

// Stop halts the session; any path may call it (client stop, dead
// connection, device lost) and call it again. A deliberate stop parks the
// opened device (dev.Stop only: the activation is kept) in the idle pool for
// the next session; the lost and surplus paths Uninit it. Stop is
// synchronous: the backend guarantees no Data callback after it returns, so
// every onFrame call has completed by the time Stop returns.
func (s *Session) Stop() {
	if !s.done.CompareAndSwap(false, true) {
		return
	}
	s.closing.Store(true)
	s.cap.devMu.Lock()
	d := s.dev
	s.dev = nil
	if d != nil {
		// A failed stop still leaves the stream released; Uninit below
		// closes it regardless (the backend's own Uninit does the same).
		_ = d.dev.Stop()
		// The feed CAS stays after Stop: the synchronous Stop callback a
		// deliberate stop fires must still find feed == s (closing swallows
		// it). On the lost path the backend failure already consumed the run
		// (sink.finish), so this Stop fires no callback at all.
		d.feed.CompareAndSwap(s, nil)
		if s.lost.Load() || s.cap.idle != nil {
			// lost: the backend failure condemned the device; surplus: the
			// slot holds a parked device and capture keeps one.
			d.dev.Uninit()
		} else {
			s.cap.idle = d
		}
	}
	s.cap.devMu.Unlock()
	s.closing.Store(false)
	// One summary line per hold, even for frames=0: `silent==frames, peak=0`
	// is an OS-silent mic; `silent=0, frames>0, peak=0` is unflagged zero
	// packets; `frames=0` is no packets at all.
	// Zero frames only count as a dead device if the stream had real time to
	// deliver (a live link feeds ambient-noise packets continuously, ~100/s,
	// even when the user says nothing). A session that stops within a second
	// of starting legitimately has zero or near-zero frames.
	if s.frameCount.Load() == 0 && time.Since(s.startedAt) >= time.Second {
		s.cap.lastStarved.Store(true)
	}
	emit("capture: stop frames=%d silent=%d peak=%.3f",
		s.frameCount.Load(), s.silentCount.Load(), math.Float64frombits(s.peak.Load()))
}

// onData runs on the audio thread: count the packet, copy the frame out (the
// backend reuses its buffer), compute the level, and hand both to the frame
// sink. The sink may block — the endpoint's one-second buffer absorbs the
// audio meanwhile, so nothing is dropped.
func (s *Session) onData(in []byte, frames uint32, silent bool) {
	s.frameCount.Add(uint64(frames))
	if silent {
		s.silentCount.Add(uint64(frames))
	}
	if len(in) == 0 {
		return
	}
	pcm := make([]byte, len(in))
	copy(pcm, in)
	level := frameLevel(pcm)
	for {
		old := s.peak.Load()
		if math.Float64frombits(old) >= level {
			break
		}
		if s.peak.CompareAndSwap(old, math.Float64bits(level)) {
			break
		}
	}
	s.onFrame(pcm, level)
}

// onStop is the backend's single Stop callback: it fires for deliberate
// stops (Device.Stop and Uninit both trigger it) AND backend failures
// (sink.fail). Only a non-closing, non-done arrival is a loss.
func (s *Session) onStop() {
	if s.closing.Load() || s.done.Load() {
		return
	}
	s.lost.Store(true)
	s.lostOnce.Do(s.onLost)
}

// frameLevel is the per-frame mic level: RMS over the s16 samples on the
// stt.ts rmsOf scale (÷32767, ×3.2, clamped) so the page's BALL_ACTIVE_RMS
// threshold reads bridge levels natively. An odd trailing byte is ignored:
// a partial sample is not a sample.
func frameLevel(pcm []byte) float64 {
	var sum float64
	n := 0
	for i := 0; i+1 < len(pcm); i += 2 {
		v := int16(uint16(pcm[i]) | uint16(pcm[i+1])<<8)
		f := float64(v) / 32767
		sum += f * f
		n++
	}
	if n == 0 {
		return 0
	}
	return math.Min(1, math.Sqrt(sum/float64(n))*3.2)
}
