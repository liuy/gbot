package capture

// Helpers for the per-platform smoke tests (TestWasapiCaptureSmoke,
// TestCoreAudioCaptureSmoke, TestAlsaCaptureSmoke) and the event-line tests.
// The smoke tests are device-test evidence judged from -test.v: they print
// every capture event line and a self-sufficient PASS/FAIL summary.

import (
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// eventRecorder collects capture event lines from every goroutine; the test
// goroutine drains and logs them, so no t.Log can race the test's end.
type eventRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *eventRecorder) record(line string) {
	r.mu.Lock()
	r.lines = append(r.lines, line)
	r.mu.Unlock()
}

// drain swaps the recorded lines out under the lock, logs each, and returns
// the drained slice.
func (r *eventRecorder) drain(t *testing.T) []string {
	t.Helper()
	r.mu.Lock()
	lines := r.lines
	r.lines = nil
	r.mu.Unlock()
	for _, line := range lines {
		t.Logf("%s", line)
	}
	return lines
}

// stubEventSink installs a recorder as the package event sink for one test
// and disables the sink again at its end.
func stubEventSink(t *testing.T) *eventRecorder {
	t.Helper()
	rec := &eventRecorder{}
	SetEventSink(rec.record)
	t.Cleanup(func() { SetEventSink(nil) })
	return rec
}

// frameCounter counts the frames a smoke session's onFrame delivers. The
// audio goroutine pushes non-blockingly (a run delivers far more frames than
// the test drains); the test goroutine pulls until it has seen enough or the
// window closes.
type frameCounter struct {
	ch chan struct{}
}

func (f *frameCounter) onFrame([]byte, float64) {
	select {
	case f.ch <- struct{}{}:
	default:
	}
}

// collectFrames drains f until want frames arrived or the timeout fires, and
// returns how many arrived.
func collectFrames(f *frameCounter, want int, timeout time.Duration) int {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	n := 0
	for n < want {
		select {
		case <-f.ch:
			n++
		case <-timer.C:
			return n
		}
	}
	return n
}

var (
	smokeColdRe = regexp.MustCompile(`^capture: open cold ([a-z]+) "[^"]*" [0-9]+Hz [0-9]+ch (u8|s16|s24|s32|f32) -> 16000Hz 1ch s16$`)
	smokeStopRe = regexp.MustCompile(`^capture: stop frames=([0-9]+) silent=([0-9]+) peak=([0-9.]+)$`)
)

// countMatching counts the lines that match re and start with prefix.
func countMatching(lines []string, re *regexp.Regexp, prefix string) int {
	n := 0
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) && re.MatchString(l) {
			n++
		}
	}
	return n
}

// countExact counts the lines equal to want.
func countExact(lines []string, want string) int {
	n := 0
	for _, l := range lines {
		if l == want {
			n++
		}
	}
	return n
}

// runCaptureSmoke is the per-platform device test: ten holds on the real
// backend, judged from -test.v alone. The first hold pays a cold open and
// must describe the device; the other nine must reuse the parked one. Every
// hold must deliver frames and a stop summary, and no hold may report a
// stream failure. A missing or privacy-blocked device is an environment
// SKIP, not a verdict on the port; any other open error is.
func runCaptureSmoke(t *testing.T, backend string) {
	t.Helper()
	rec := &eventRecorder{}
	SetEventSink(rec.record)
	t.Cleanup(func() { SetEventSink(nil) })
	c := New()
	t.Cleanup(c.Close)

	cold, parked, cycles := 0, 0, 10
	// SMOKE_REOPEN destroys the parked device after every Stop, so each cycle
	// pays a full open: measures the no-pool cost and whether a fresh stream
	// sidesteps the stale-backlog / half-dead behaviors of Stop→Start reuse.
	reopen := os.Getenv("SMOKE_REOPEN") != ""
	var totalFrames, totalSilent uint64
	var maxPeak float64
	deviceLine := ""
	fail := func(format string, args ...any) {
		t.Logf("%s smoke: FAIL cold=%d parked=%d cycles=%d: %s", backend, cold, parked, cycles, fmt.Sprintf(format, args...))
		t.Fatalf(format, args...)
	}
	fc := &frameCounter{ch: make(chan struct{}, 64)}
	for cycle := 1; cycle <= cycles; cycle++ {
		t0 := time.Now() // REAL-TIME: real-device open cost is the measurement
		s, err := c.OpenSession(fc.onFrame, func() {
			// onLost runs on the audio goroutine: Errorf, never Fatalf. The
			// cycle's frame assertion below turns the loss into a verdict.
			t.Errorf("%s smoke: cycle %d: the device was lost mid-hold", backend, cycle)
		})
		openCost := time.Since(t0)
		if errors.Is(err, ErrNoDevice) || errors.Is(err, ErrAccessDenied) {
			t.Skipf("no capture device in this environment: %v", err)
		}
		if err != nil {
			fail("cycle %d open: %v", cycle, err)
		}
		open := rec.drain(t)
		parkedLine := fmt.Sprintf("capture: open parked (%s device reused)", backend)
		coldPrefix := "capture: open cold " + backend + " "
		if cycle == 1 || reopen {
			matches := countMatching(open, smokeColdRe, coldPrefix)
			if matches != 1 {
				fail("cycle %d: want exactly one cold open line for %s, got %q", cycle, backend, open)
			}
			for _, l := range open {
				if strings.HasPrefix(l, coldPrefix) {
					deviceLine = l
				}
			}
			cold++
			if slices.Contains(open, parkedLine) {
				fail("cycle %d: a parked reuse was reported where a cold open was due: %q", cycle, open)
			}
		} else {
			if !slices.Contains(open, parkedLine) {
				fail("cycle %d: the parked device was not reused: %q", cycle, open)
			}
			parked++
			for _, l := range open {
				if strings.HasPrefix(l, "capture: open cold ") {
					fail("cycle %d: a cold open on a later hold: %q", cycle, open)
				}
			}
		}
		// The cold cycle gets a 5s window: a Bluetooth HFP link can come up
		// well after the device open returns (APK awaits the SCO link for the
		// same reason). Parked cycles keep the 2s budget — that is the
		// starvation signature we are hunting.
		window := 2 * time.Second
		if cycle == 1 || reopen {
			window = 5 * time.Second
		}
		// SMOKE_GAP inserts an idle gap between Stop and the next Start — the
		// win11 Bluetooth half-dead hold reproduces only around a ~1s gap
		// (HFP idle suspend timer), never on the 0-gap restart.
		if gap := os.Getenv("SMOKE_GAP"); gap != "" && cycle > 1 {
			d, err := time.ParseDuration(gap)
			if err != nil {
				t.Fatalf("SMOKE_GAP: %v", err)
			}
			time.Sleep(d) // REAL-TIME: the gap is the real idle window being measured
		}
		t1 := time.Now() // REAL-TIME: frame pacing on the real device
		frames := collectFrames(fc, 5, window)
		fiveFramesCost := time.Since(t1)
		t2 := time.Now() // REAL-TIME: real-device stop cost
		s.Stop()
		stopCost := time.Since(t2)
		if reopen {
			c.Close() // Uninit the parked device: the next cycle opens cold
		}
		t.Logf("%s smoke: cycle %d open=%dms fiveFrames=%dms stop=%dms frames=%d",
			backend, cycle, openCost.Milliseconds(), fiveFramesCost.Milliseconds(), stopCost.Milliseconds(), frames)
		stop := rec.drain(t)
		var stopLines []string
		for _, l := range stop {
			if strings.HasPrefix(l, "capture: stream failed") {
				fail("cycle %d: %s", cycle, l)
			}
			if smokeStopRe.MatchString(l) {
				stopLines = append(stopLines, l)
			}
		}
		if len(stopLines) != 1 {
			fail("cycle %d: want exactly one stop summary, got %q", cycle, stop)
		}
		m := smokeStopRe.FindStringSubmatch(stopLines[0])
		f, _ := strconv.ParseUint(m[1], 10, 64)
		sil, _ := strconv.ParseUint(m[2], 10, 64)
		peak, _ := strconv.ParseFloat(m[3], 64)
		totalFrames += f
		totalSilent += sil
		maxPeak = math.Max(maxPeak, peak)
		if frames != 5 {
			// Five frames = 100ms of audio inside the budget: anything less is
			// a stream that stopped delivering packets (the win11 Bluetooth
			// half-dead hold: Start succeeds, GetNextPacketSize yields ~20ms
			// then nothing). Reported per cycle so one starve cannot hide the
			// other nine.
			t.Errorf("%s smoke: cycle %d: got %d of 5 frames in %s (stream starved)", backend, cycle, frames, window)
		}
	}
	t.Logf("%s smoke: PASS cold=%d parked=%d cycles=%d frames=%d silent=%d peak=%.3f reopen=%v device=%s",
		backend, cold, parked, cycles, totalFrames, totalSilent, maxPeak, reopen, deviceLine)
}
