package capture

// Helpers for the per-platform smoke tests (TestWasapiCaptureSmoke,
// TestCoreAudioCaptureSmoke, TestAlsaCaptureSmoke) and the event-line tests.
// The smoke tests are device-test evidence judged from -test.v: they print
// every capture event line and a self-sufficient PASS/FAIL summary.

import (
	"errors"
	"fmt"
	"math"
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

// collectFrames reads s.Frames() until want frames arrived or the timeout
// fires, and returns how many arrived.
func collectFrames(s *Session, want int, timeout time.Duration) int {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	n := 0
	for n < want {
		select {
		case _, ok := <-s.Frames():
			if !ok {
				return n
			}
			n++
		case <-timer.C:
			return n
		}
	}
	return n
}

var (
	smokeColdRe = regexp.MustCompile(`^capture: open cold ([a-z]+) "[^"]*" [0-9]+Hz [0-9]+ch (u8|s16|s24|s32|f32) -> 16000Hz 1ch s16$`)
	smokeStopRe = regexp.MustCompile(`^capture: stop frames=([0-9]+) silent=([0-9]+) peak=([0-9.]+) dropped=([0-9]+)$`)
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
	var totalFrames, totalSilent uint64
	var maxPeak float64
	deviceLine := ""
	fail := func(format string, args ...any) {
		t.Logf("%s smoke: FAIL cold=%d parked=%d cycles=%d: %s", backend, cold, parked, cycles, fmt.Sprintf(format, args...))
		t.Fatalf(format, args...)
	}
	for cycle := 1; cycle <= cycles; cycle++ {
		s, err := c.OpenSession()
		if errors.Is(err, ErrNoDevice) || errors.Is(err, ErrAccessDenied) {
			t.Skipf("no capture device in this environment: %v", err)
		}
		if err != nil {
			fail("cycle %d open: %v", cycle, err)
		}
		open := rec.drain(t)
		parkedLine := fmt.Sprintf("capture: open parked (%s device reused)", backend)
		coldPrefix := "capture: open cold " + backend + " "
		if cycle == 1 {
			matches := countMatching(open, smokeColdRe, coldPrefix)
			if matches != 1 {
				fail("cycle 1: want exactly one cold open line for %s, got %q", backend, open)
			}
			for _, l := range open {
				if strings.HasPrefix(l, coldPrefix) {
					deviceLine = l
				}
			}
			cold++
			if slices.Contains(open, parkedLine) {
				fail("cycle 1: a parked reuse was reported on the first hold: %q", open)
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
		frames := collectFrames(s, 5, 2*time.Second)
		s.Stop()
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
		if frames == 0 {
			fail("cycle %d: no frames within 2s", cycle)
		}
	}
	t.Logf("%s smoke: PASS cold=%d parked=%d cycles=%d frames=%d silent=%d peak=%.3f device=%s",
		backend, cold, parked, cycles, totalFrames, totalSilent, maxPeak, deviceLine)
}
