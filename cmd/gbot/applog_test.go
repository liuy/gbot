package main

// The shell app-log ring and its pull channel. Every ring assertion carries
// the "[HH:mm:ss] " prefix the append stamps, read under the fixed clock
// stubAppClock installs; where several lines land in one scenario (a
// voice-stop logs its own line, the pump's device-lost line arrives from
// another goroutine) the assertions count each expected line rather than
// compare the whole ring.

import (
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/audio/capture"
)

// ringPrefix is stubAppClock's stamp.
const ringPrefix = "[10:00:00] "

// stubAppClock fixes the ring's clock at 10:00:00 local time for one test
// and empties the ring before and after it.
func stubAppClock(t *testing.T) {
	t.Helper()
	fixed := time.Date(2026, 1, 1, 10, 0, 0, 0, time.Local)
	old := appLogNow
	appLogNow = func() time.Time { return fixed }
	appLogs.clear()
	t.Cleanup(func() {
		appLogNow = old
		appLogs.clear()
	})
}

// ringLines returns every line the ring holds (all stamped ringPrefix).
func ringLines() []string {
	text := appLogs.tail(1 << 20)
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// countLine counts the ring lines equal to ringPrefix+msg.
func countLine(msg string) int {
	n := 0
	for _, l := range ringLines() {
		if l == ringPrefix+msg {
			n++
		}
	}
	return n
}

// countPrefix counts the ring lines starting with prefix.
func countPrefix(prefix string) int {
	n := 0
	for _, l := range ringLines() {
		if strings.HasPrefix(strings.TrimPrefix(l, ringPrefix), prefix) {
			n++
		}
	}
	return n
}

func TestAppLogAppendFormat(t *testing.T) {
	stubAppClock(t)
	appLogs.append("a")
	appLogs.append("b")
	if got := appLogs.tail(500); got != "[10:00:00] a\n[10:00:00] b" {
		t.Fatalf("tail(500) = %q", got)
	}
	if got := appLogs.text; got != "[10:00:00] a\n[10:00:00] b\n" {
		t.Fatalf("raw ring = %q", got)
	}
}

func TestAppLogTail(t *testing.T) {
	stubAppClock(t)
	if got := appLogs.tail(5); got != "" {
		t.Fatalf("empty ring tail = %q, want \"\"", got)
	}
	appLogs.append("a")
	appLogs.append("b")
	appLogs.append("c")
	if got := appLogs.tail(2); got != "[10:00:00] b\n[10:00:00] c" {
		t.Fatalf("tail(2) = %q", got)
	}
	if got := appLogs.tail(1); got != "[10:00:00] c" {
		t.Fatalf("tail(1) = %q", got)
	}
	if got := appLogs.tail(10); got != "[10:00:00] a\n[10:00:00] b\n[10:00:00] c" {
		t.Fatalf("tail(10) = %q", got)
	}
	if got := appLogs.tail(0); got != "" {
		t.Fatalf("tail(0) = %q, want \"\"", got)
	}
	if got := appLogs.tail(-3); got != "" {
		t.Fatalf("tail(-3) = %q, want \"\"", got)
	}
	// A char cut can leave a leading newline on the buffer; Kotlin's
	// trim('\n') strips both ends, so the first real line is intact.
	appLogs.mu.Lock()
	appLogs.text = "\n[10:00:00] a\n"
	appLogs.mu.Unlock()
	if got := appLogs.tail(500); got != "[10:00:00] a" {
		t.Fatalf("tail after a leading-newline cut = %q, want %q", got, "[10:00:00] a")
	}
}

// TestAppLogTruncationMatchesAndroid: each "[10:00:00] x\n" line is 13
// chars; 769 lines are 9997 (no cut), the 770th makes 10010, and Android's
// delete(0, len-5000) keeps exactly the last 5000 chars (a whole-line cut
// would keep 5005 or 4992). The cut is char-based, so it lands inside a
// line: the buffer then starts with '0' (the 5th char of a line), and
// tail(1) is still one whole line.
func TestAppLogTruncationMatchesAndroid(t *testing.T) {
	stubAppClock(t)
	for range 769 {
		appLogs.append("x")
	}
	if got := len(appLogs.text); got != 9997 {
		t.Fatalf("769 lines = %d chars, want 9997 (no cut yet)", got)
	}
	appLogs.append("x")
	if got := len(appLogs.text); got != 5000 {
		t.Fatalf("after the 770th line the ring holds %d chars, want 5000", got)
	}
	if first := appLogs.text[0]; first != '0' {
		t.Fatalf("the ring starts with %q, want '0' (a char cut inside a line, not a line cut)", first)
	}
	if got := appLogs.tail(1); got != "[10:00:00] x" {
		t.Fatalf("tail(1) = %q", got)
	}
	// Every whole line that survived is intact: 5000 chars from offset 5 of a
	// line leave 384 whole lines after the partial first one.
	if got := len(ringLines()); got != 385 {
		t.Fatalf("lines after the cut = %d, want 385 (one partial first line + 384 whole)", got)
	}
	if got := ringLines()[0]; got != "0:00] x" {
		t.Fatalf("first (partial) line = %q, want %q", got, "0:00] x")
	}
}

func TestAppLogClear(t *testing.T) {
	stubAppClock(t)
	appLogs.append("a")
	appLogs.clear()
	if got := appLogs.tail(5); got != "" || appLogs.text != "" {
		t.Fatalf("after clear: tail=%q text=%q", got, appLogs.text)
	}
	appLogs.clear() // idempotent
}

func TestAppLogf(t *testing.T) {
	stubAppClock(t)
	appLogf("voice: %s host=%s", "voice-start", "h:1")
	if lines := ringLines(); len(lines) != 1 || lines[0] != "[10:00:00] voice: voice-start host=h:1" {
		t.Fatalf("ring = %q, want exactly the formatted line", lines)
	}
}

// TestAppLogTruncationBoundary pins the cut window exactly: at 10000 chars
// the buffer is kept whole (a >= or a lowered cap would already have cut),
// and one char past it cuts to exactly the last 5000 (a raised cap would
// keep the whole 10001-char buffer).
func TestAppLogTruncationBoundary(t *testing.T) {
	stubAppClock(t)
	appLogs.append(strings.Repeat("m", 9988)) // 11-char stamp + 9988 + newline
	if size := len(appLogs.text); size != 10000 {
		t.Fatalf("buffer at the cap holds %d chars, want 10000 (kept whole)", size)
	}
	appLogs.clear()
	appLogs.append(strings.Repeat("m", 9989)) // 10001 chars: one past the cap
	if size := len(appLogs.text); size != 5000 {
		t.Fatalf("buffer past the cap holds %d chars, want 5000", size)
	}
	// The char cut lands inside the line: 4999 surviving m's plus the
	// trailing newline of the cutting line.
	if kept := appLogs.text; kept != strings.Repeat("m", 4999)+"\n" {
		t.Fatalf("kept tail = %q..., want 4999 m's and a newline", kept[:20])
	}
}

// TestAppLogCaptureEvent: the capture event sink writes the line verbatim
// under the ring's stamp (the production wiring is exercised end to end on
// a box with a microphone; here the mic-less open emits nothing to forward).
func TestAppLogCaptureEvent(t *testing.T) {
	stubAppClock(t)
	appLogCaptureEvent("capture: stop frames=1 silent=1 peak=0.000 dropped=0")
	if lines := ringLines(); len(lines) != 1 || lines[0] != "[10:00:00] capture: stop frames=1 silent=1 peak=0.000 dropped=0" {
		t.Fatalf("ring = %q", lines)
	}
}

func TestAppLogsJS(t *testing.T) {
	if got := appLogsJS(7, "a\"b\nc"); got != `window.__appLogs(7,"a\"b\nc")` {
		t.Fatalf("appLogsJS = %q", got)
	}
	if got := appLogsJS(-1, ""); got != `window.__appLogs(-1,"")` {
		t.Fatalf("appLogsJS(empty) = %q", got)
	}
	if got := appLogsJS(0, "ü ⟶ x"); got != `window.__appLogs(0,"ü ⟶ x")` {
		t.Fatalf("appLogsJS(unicode) = %q", got)
	}
	// 100 renders differently in base 9 ("121") and base 11 ("91"), so this
	// pins the decimal base, which single-digit ids cannot do.
	if got := appLogsJS(100, "x"); got != `window.__appLogs(100,"x")` {
		t.Fatalf("appLogsJS(100) = %q, want the id in base 10", got)
	}
}

func TestHandleAppLogsTailMessage(t *testing.T) {
	stubAppClock(t)
	appLogs.append("a")
	appLogs.append("b")
	rec := &fakeWindow{}
	voiceHandleMessage(rec, `{"type":"app-logs-tail","id":7,"n":5}`, "http://h:1")
	js := rec.snapshot()
	if len(js) != 1 || js[0] != `window.__appLogs(7,"[10:00:00] a\n[10:00:00] b")` {
		t.Fatalf("ExecJS = %q", js)
	}
	// n bounds the tail: the last line only.
	voiceHandleMessage(rec, `{"type":"app-logs-tail","id":8,"n":1}`, "http://h:1")
	js = rec.snapshot()
	if len(js) != 2 || js[1] != `window.__appLogs(8,"[10:00:00] b")` {
		t.Fatalf("ExecJS after tail(1) = %q", js)
	}
	// The request itself is not logged: reads leave no trace in the ring.
	if lines := ringLines(); len(lines) != 2 {
		t.Fatalf("ring = %q, want only the two appended lines", lines)
	}
}

// TestHandleAppLogsTailWithoutBridge: the logs do not depend on the audio
// backend. A nil bridge (backend down) must still answer the pull.
func TestHandleAppLogsTailWithoutBridge(t *testing.T) {
	stubAppClock(t)
	stubActive(t, nil)
	appLogs.append("a")
	rec := &fakeWindow{}
	voiceHandleMessage(rec, `{"type":"app-logs-tail","id":1,"n":5}`, "http://h:1")
	js := rec.snapshot()
	if len(js) != 1 || js[0] != `window.__appLogs(1,"[10:00:00] a")` {
		t.Fatalf("ExecJS = %q, want the tail answer without a bridge", js)
	}
}

func TestHandleAppLogsTailBadFields(t *testing.T) {
	stubAppClock(t)
	rec := &fakeWindow{}
	voiceHandleMessage(rec, `{"type":"app-logs-tail","id":"x"}`, "http://h:1")
	if js := rec.snapshot(); len(js) != 0 {
		t.Fatalf("ExecJS = %q, want none for a malformed request", js)
	}
	if lines := ringLines(); len(lines) != 1 || lines[0] != `[10:00:00] shell: bad app-logs request origin="http://h:1"` {
		t.Fatalf("ring = %q", lines)
	}
}

func TestHandleAppLogsClear(t *testing.T) {
	stubAppClock(t)
	appLogs.append("a")
	rec := &fakeWindow{}
	voiceHandleMessage(rec, `{"type":"app-logs-clear"}`, "http://h:1")
	if js := rec.snapshot(); len(js) != 0 {
		t.Fatalf("ExecJS = %q, want none (clear is void)", js)
	}
	if lines := ringLines(); len(lines) != 1 || lines[0] != "[10:00:00] shell: app log cleared" {
		t.Fatalf("ring = %q, want only the cleared marker", lines)
	}
}

func TestVoiceEventsReachRing(t *testing.T) {
	stubAppClock(t)
	fc := &fakeCapture{}
	rec := &fakeWindow{}
	stubBeginWith(t, fc)
	stubActive(t, &voiceBridge{})
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1") // orphan reclaim
	first := fc.live[0]
	second := fc.live[1]
	second.lost <- struct{}{}
	voiceHandleMessage(rec, `{"type":"voice-stop"}`, "http://h:1")
	waitFor(t, func() bool { return countLine("voice: device lost") == 1 }, "device-lost line never reached the ring")
	waitFor(t, func() bool { return first.hasStopped() && second.hasStopped() }, "sessions never stopped")
	wantCounts := map[string]int{
		"voice: voice-start host=h:1":                2,
		"voice: start reclaimed an orphaned session": 1,
		"voice: device lost":                         1,
		"voice: voice-stop host=h:1":                 1,
	}
	for line, want := range wantCounts {
		if got := countLine(line); got != want {
			t.Fatalf("%q appears %d times, want %d (ring %q)", line, got, want, ringLines())
		}
	}
	if got := len(ringLines()); got != 5 {
		t.Fatalf("ring holds %d lines, want 5: %q", got, ringLines())
	}
}

func TestVoiceStartFailureInRing(t *testing.T) {
	stubAppClock(t)
	fc := &fakeCapture{}
	fc.mu.Lock()
	fc.openErr = errFakeOpen
	fc.mu.Unlock()
	rec := &fakeWindow{}
	stubBeginWith(t, fc)
	stubActive(t, &voiceBridge{})
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	if lines := ringLines(); len(lines) != 2 ||
		lines[0] != "[10:00:00] voice: voice-start host=h:1" ||
		lines[1] != "[10:00:00] voice: capture start failed: fake open failure" {
		t.Fatalf("ring = %q", lines)
	}
	if js := rec.snapshot(); len(js) != 1 || js[0] != captureFailedJS {
		t.Fatalf("ExecJS = %q", js)
	}
}

func TestVoiceBackendDownInRing(t *testing.T) {
	stubAppClock(t)
	h := stubSlog(t)
	old := voiceNewCapture
	voiceNewCapture = func() (*capture.Capture, error) { return nil, errFakeOpen }
	t.Cleanup(func() { voiceNewCapture = old })
	stubRealBridge(t)
	rec := &fakeWindow{}
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	if lines := ringLines(); len(lines) != 1 || lines[0] != "[10:00:00] voice: audio backend unavailable: fake open failure" {
		t.Fatalf("ring = %q", lines)
	}
	recs := h.snapshot()
	if len(recs) != 1 || recs[0].level != slog.LevelWarn || recs[0].msg != "voice bridge: audio backend unavailable" || recs[0].attrs[0] != "error=fake open failure" {
		t.Fatalf("records = %v, want exactly the backend-down warn carrying the open error", recs)
	}
	if js := rec.snapshot(); len(js) != 0 {
		t.Fatalf("ExecJS = %q, want none", js)
	}
}

// TestNonJSONPostMessageKeepsRingClean: the raw handler sees every page
// postMessage, so junk is the norm (slog.Debug only). A ring line per junk
// message would flood the 10 KB ring and push the capture lines out, so the
// ring must hold exactly what it held before a burst of them.
func TestNonJSONPostMessageKeepsRingClean(t *testing.T) {
	stubAppClock(t)
	rec := &fakeWindow{}
	appLogf("capture: stop frames=1 silent=1 peak=0.000 dropped=0")
	for range 50 {
		voiceHandleMessage(rec, "not json", "http://h:1")
		voiceHandleMessage(rec, `{"type":`, "http://h:1")
	}
	if js := rec.snapshot(); len(js) != 0 {
		t.Fatalf("ExecJS = %q, want none", js)
	}
	if lines := ringLines(); len(lines) != 1 || lines[0] != "[10:00:00] capture: stop frames=1 silent=1 peak=0.000 dropped=0" {
		t.Fatalf("ring = %q, want only the capture line", lines)
	}
}

var (
	prodOpenColdRe = regexp.MustCompile(`^capture: open cold (null|alsa|wasapi|coreaudio) "[^"]*" [0-9]+Hz [0-9]+ch (u8|s16|s24|s32|f32) -> (passthrough|16000Hz 1ch s16)$`)
	prodStopRe     = regexp.MustCompile(`^capture: stop frames=\d+ silent=\d+ peak=[0-9.]+ dropped=\d+$`)
)

// TestCaptureEventsReachRingThroughProductionBridge: newVoiceBridge wires
// capture.SetEventSink into the ring, so the production backend's open and
// stop lines land next to the bridge's own. On a mic-less box the open
// fails; that path is proven too (the start-failed line, and no open line
// for a failed open) before the environment skip.
func TestCaptureEventsReachRingThroughProductionBridge(t *testing.T) {
	stubAppClock(t)
	stubRealBridge(t)
	t.Cleanup(func() { capture.SetEventSink(nil) })
	rec := &fakeWindow{}
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	js := rec.snapshot()
	if len(js) == 1 && js[0] == captureFailedJS {
		openErr := realOpenError()
		if openErr == nil {
			t.Fatal("the bridge bounced the open but a direct production open succeeded")
		}
		if !noCaptureDevice.MatchString(openErr.Error()) {
			t.Fatalf("capture open failed with %v, not a no-device error", openErr)
		}
		if got := countLine("voice: capture start failed: " + openErr.Error()); got != 1 {
			t.Fatalf("the start-failed line with the production error appears %d times, want 1 (ring %q)", got, ringLines())
		}
		if got := countPrefix("capture: open cold"); got != 0 {
			t.Fatalf("a failed open described a device: %q", ringLines())
		}
		t.Skipf("no capture device in this environment: %v", openErr)
	}
	waitFor(t, func() bool {
		return strings.Contains(strings.Join(rec.snapshot(), "\n"), `window.__voiceFrame('`)
	}, "real capture never framed to the page")
	voiceHandleMessage(rec, `{"type":"voice-stop"}`, "http://h:1")
	// The ring is the evidence on failure, so poll inline and fail with its
	// contents (waitFor's message is static and cannot carry them).
	deadline := time.Now().Add(10 * time.Second)                                   // REAL-TIME
	for time.Now().Before(deadline) && countPrefix("capture: stop frames=") != 1 { // REAL-TIME
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
	if countPrefix("capture: stop frames=") != 1 {
		t.Fatalf("the production stop line never reached the ring; ring=%q", ringLines())
	}
	strip := func(l string) string { return strings.TrimPrefix(l, ringPrefix) }
	var cold, stop []string
	for _, l := range ringLines() {
		if prodOpenColdRe.MatchString(strip(l)) {
			cold = append(cold, l)
		}
		if prodStopRe.MatchString(strip(l)) {
			stop = append(stop, l)
		}
	}
	if len(cold) != 1 || len(stop) != 1 {
		t.Fatalf("open cold lines %q and stop lines %q, want exactly one of each (ring %q)", cold, stop, ringLines())
	}
	if got := countLine("voice: voice-start host=h:1"); got != 1 {
		t.Fatalf("voice-start line appears %d times, want 1", got)
	}
	if got := countLine("voice: voice-stop host=h:1"); got != 1 {
		t.Fatalf("voice-stop line appears %d times, want 1", got)
	}
	if got := countPrefix("capture: stream failed"); got != 0 {
		t.Fatalf("a stream failure was reported: %q", ringLines())
	}
}

// TestAppLogConcurrentRing: every ring method holds the lock for its whole
// body. An early unlock turns append's read-modify-write into a lost update,
// lets a wipe land inside a writer's read-modify-write and tear a hole into
// that writer's surviving suffix, and leaves the tail reader racing the
// writers — that last one is what the race detector flags.
func TestAppLogConcurrentRing(t *testing.T) {
	appLogs.clear()
	t.Cleanup(appLogs.clear)
	const writers = 8
	const perWriter = 60
	stopReading := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			select {
			case <-stopReading:
				return
			default:
				appLogs.tail(4)
			}
		}
	}()
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range perWriter {
				appLogs.append(fmt.Sprintf("w%d-%d", w, i))
			}
		})
	}
	wg.Wait()
	close(stopReading)
	<-readerDone
	msgs := make([]string, 0, writers*perWriter)
	for _, l := range ringLines() {
		parts := strings.SplitN(l, "] ", 2)
		if len(parts) != 2 {
			t.Fatalf("ring line %q is not [stamp] message", l)
		}
		msgs = append(msgs, parts[1])
	}
	if len(msgs) != writers*perWriter {
		t.Fatalf("ring holds %d lines, want %d (every append survives exactly once)", len(msgs), writers*perWriter)
	}
	counts := map[string]int{}
	for _, m := range msgs {
		counts[m]++
	}
	if len(counts) != writers*perWriter {
		t.Fatalf("ring holds %d distinct lines, want %d", len(counts), writers*perWriter)
	}
	for m, n := range counts {
		if n != 1 {
			t.Fatalf("%q appears %d times, want 1", m, n)
		}
	}
	// The wipe holds the lock across the whole clear, so each writer's
	// survivors are the suffix of its sequence appended after the wipe: a
	// hole or a phase-one line means the wipe crossed a writer's
	// read-modify-write.
	const wipers = 4
	const perWiper = 60
	stopReading2 := make(chan struct{})
	reader2Done := make(chan struct{})
	go func() {
		defer close(reader2Done)
		for {
			select {
			case <-stopReading2:
				return
			default:
				appLogs.tail(4)
			}
		}
	}()
	var wg2 sync.WaitGroup
	wg2.Go(func() { appLogs.clear() })
	for w := range wipers {
		wg2.Go(func() {
			for i := range perWiper {
				appLogs.append(fmt.Sprintf("x%d-%d", w, i))
			}
		})
	}
	wg2.Wait()
	close(stopReading2)
	<-reader2Done
	survivors := make([][]int, wipers)
	for _, l := range ringLines() {
		parts := strings.SplitN(l, "] ", 2)
		if len(parts) != 2 {
			t.Fatalf("ring line %q is not [stamp] message", l)
		}
		var w, i int
		if _, err := fmt.Sscanf(parts[1], "x%d-%d", &w, &i); err != nil {
			t.Fatalf("a pre-wipe line survived the clear: %q", parts[1])
		}
		survivors[w] = append(survivors[w], i)
	}
	for w := range wipers {
		s := survivors[w]
		sort.Ints(s)
		for j := 1; j < len(s); j++ {
			if s[j] == s[j-1] || s[j] != s[j-1]+1 {
				t.Fatalf("writer %d's surviving lines have a hole or duplicate: %v", w, s)
			}
		}
		if n := len(s); n > 0 && s[n-1] != perWiper-1 {
			t.Fatalf("writer %d's last surviving line is %d, want %d (survivors are a suffix)", w, s[n-1], perWiper-1)
		}
	}
}
