package main

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/audio/capture"
)

var errFakeOpen = errors.New("fake open failure")

// fakeWindow records every ExecJS payload.
type fakeWindow struct {
	mu sync.Mutex
	js []string
}

func (w *fakeWindow) ExecJS(js string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.js = append(w.js, js)
}

func (w *fakeWindow) snapshot() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.js...)
}

// fakeFrame scripts one pump input frame.
type fakeFrame struct {
	pcm   []byte
	level float64
}

func (f fakeFrame) PCM() []byte    { return f.pcm }
func (f fakeFrame) Level() float64 { return f.level }

// fakeSource scripts the pump's inputs: frames pushed via add, loss via the
// lost channel, and a stop that closes the frame channel exactly like the
// real Session does. Two scripted teardown delays exist because the tests
// need opposite parking semantics: parkStopOn leaves the caller running with
// the frames still open (so a slot-state read races nothing), blockStopOn
// parks the caller itself (so a synchronous Stop is distinguishable from a
// goroutine one). selfClose ends the stream from the source side, the shape
// a device failure takes.
type fakeSource struct {
	mu        sync.Mutex
	frames    chan fakeFrame
	lost      chan struct{}
	stopped   bool
	stopGate  chan struct{}
	blockStop chan struct{}
}

func newFakeSource() *fakeSource {
	return &fakeSource{
		frames: make(chan fakeFrame, 64),
		lost:   make(chan struct{}),
	}
}

func (s *fakeSource) Frames() <-chan fakeFrame { return s.frames }

func (s *fakeSource) Lost() <-chan struct{} { return s.lost }

func (s *fakeSource) Stop() {
	s.mu.Lock()
	gate := s.stopGate
	block := s.blockStop
	s.mu.Unlock()
	if gate != nil {
		// The scripted teardown waits off-thread, so the caller keeps
		// running while the frames stay open.
		go func() {
			<-gate
			s.closeFrames()
		}()
		return
	}
	if block != nil {
		<-block
	}
	s.closeFrames()
}

func (s *fakeSource) closeFrames() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	s.stopped = true
	close(s.frames)
}

func (s *fakeSource) parkStopOn(gate chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopGate = gate
}

func (s *fakeSource) blockStopOn(gate chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blockStop = gate
}

func (s *fakeSource) selfClose() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	s.stopped = true
	close(s.frames)
}

func (s *fakeSource) hasStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

func (s *fakeSource) add(pcm []byte, level float64) {
	s.frames <- fakeFrame{pcm: pcm, level: level}
}

// fakeCapture counts opens; every successful open hands out a fresh
// fakeSource the test can drive.
type fakeCapture struct {
	mu      sync.Mutex
	openErr error
	opens   int
	live    []*fakeSource
}

func (c *fakeCapture) open() (*fakeSource, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.opens++
	if c.openErr != nil {
		return nil, c.openErr
	}
	s := newFakeSource()
	c.live = append(c.live, s)
	return s, nil
}

func (c *fakeCapture) openCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.opens
}

// stubActive swaps the wails entry's bridge accessor for a scripted one —
// the real accessor caches in a sync.Once, so every entry-level test must
// stub instead of racing the process-wide build.
func stubActive(t *testing.T, b *voiceBridge) {
	t.Helper()
	old := voiceActive
	voiceActive = func() *voiceBridge { return b }
	t.Cleanup(func() { voiceActive = old })
}

// stubBeginWith threads a scripted source constructor through the entry's
// voice-begin dispatch: the production closure is beginCapture over the
// bridge's field, and the field cannot carry a fake (its type names the
// unexportedly-built *capture.Session) — so the entry-level tests replace
// the closure instead.
func stubBeginWith(t *testing.T, fc *fakeCapture) {
	t.Helper()
	old := voiceBegin
	voiceBegin = func(b *voiceBridge, win desktopWindow) { beginCapture(b, win, fc.open) }
	t.Cleanup(func() { voiceBegin = old })
}

// stubRealBridge rewinds the once-guard so the REAL accessor rebuilds from
// the current voiceNewCapture stub — the only way to drive the lazy-build
// path (backend down, real capture) from a test. The guard is rewound again on
// cleanup (a sync.Once cannot be copied back, so it goes back empty rather
// than to its previous state): a bridge built under one test's stub must not
// leak into the next test's build, which would make test order load-bearing.
func stubRealBridge(t *testing.T) {
	t.Helper()
	voiceInit = sync.Once{}
	voiceBuilt = nil
	t.Cleanup(func() {
		voiceInit = sync.Once{}
		voiceBuilt = nil
	})
}

// waitFor polls cond until it holds or the deadline passes — the pump runs
// on its own goroutine with no channel back to the test, so every
// observation needs a bounded wait. REAL-TIME
func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second) // REAL-TIME
	for time.Now().Before(deadline) {            // REAL-TIME
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
	t.Fatal(msg)
}

// resetAppLog empties the package-global ring before a test that can write
// it (every voice control message logs a line) and after it, so one test's
// lines never leak into another's assertions.
func resetAppLog(t *testing.T) {
	t.Helper()
	appLogs.clear()
	t.Cleanup(appLogs.clear)
}

// slogRecord is one captured log line: level, message and every attribute
// rendered "key=value" in order.
type slogRecord struct {
	level slog.Level
	msg   string
	attrs []string
}

// slogRecorder captures the default logger's output, so the bridge's slog
// calls become assertable records instead of stderr noise.
type slogRecorder struct {
	mu   sync.Mutex
	recs []slogRecord
}

func (h *slogRecorder) Handle(_ context.Context, r slog.Record) error {
	attrs := make([]string, 0, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		attrs = append(attrs, a.Key+"="+a.Value.String())
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recs = append(h.recs, slogRecord{level: r.Level, msg: r.Message, attrs: attrs})
	return nil
}

func (h *slogRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (h *slogRecorder) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *slogRecorder) WithGroup(string) slog.Handler { return h }

func (h *slogRecorder) snapshot() []slogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]slogRecord(nil), h.recs...)
}

// stubSlog swaps the default logger for a recorder and restores it on
// cleanup. Records must be read only from the goroutine that logged them or
// through snapshot, which takes the recorder's lock.
func stubSlog(t *testing.T) *slogRecorder {
	t.Helper()
	h := &slogRecorder{}
	old := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(old) })
	return h
}

// countRecs counts the captured records at one exact level and message.
func countRecs(h *slogRecorder, level slog.Level, msg string) int {
	n := 0
	for _, r := range h.snapshot() {
		if r.level == level && r.msg == msg {
			n++
		}
	}
	return n
}

func TestOriginHost(t *testing.T) {
	cases := []struct {
		origin string
		host   string
		ok     bool
	}{
		{"http://192.168.3.252:1234", "192.168.3.252:1234", true},
		{"http://localhost:8765/", "localhost:8765", true},
		{"https://daemon.lan:443/chat", "daemon.lan:443", true},
		{"", "", false},
		{"not a url", "", false}, // parses as a path: no host is still a failure
		{"http://", "", false},
	}
	for _, tc := range cases {
		host, ok := originHost(tc.origin)
		if ok != tc.ok || host != tc.host {
			t.Fatalf("originHost(%q) = %q,%v; want %q,%v", tc.origin, host, ok, tc.host, tc.ok)
		}
	}
}

func TestVoiceHandleMessageStartPumpsBase64Frames(t *testing.T) {
	resetAppLog(t)
	fc := &fakeCapture{}
	rec := &fakeWindow{}
	stubBeginWith(t, fc)
	stubActive(t, &voiceBridge{})
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://192.168.3.252:1234")
	if fc.openCount() != 1 {
		t.Fatalf("opens after voice-start = %d, want 1", fc.openCount())
	}
	pcm := []byte{1, 2, 3, 4}
	fc.live[0].add(pcm, 0.5)
	want := `window.__voiceFrame('` + base64.StdEncoding.EncodeToString(pcm) + `')`
	waitFor(t, func() bool {
		js := rec.snapshot()
		return len(js) == 1 && js[0] == want
	}, "frame never reached the page as base64 ExecJS")
}

func TestVoiceHandleMessageStopIsIdempotentAndEndsDelivery(t *testing.T) {
	resetAppLog(t)
	fc := &fakeCapture{}
	rec := &fakeWindow{}
	stubBeginWith(t, fc)
	stubActive(t, &voiceBridge{})
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	voiceHandleMessage(rec, `{"type":"voice-stop"}`, "http://h:1")
	voiceHandleMessage(rec, `{"type":"voice-stop"}`, "http://h:1")
	waitFor(t, func() bool { return fc.live[0].hasStopped() }, "voice-stop never stopped the session")
	if fc.openCount() != 1 {
		t.Fatalf("opens = %d, want 1", fc.openCount())
	}
	// The pump exits on the closed channel and pushes exactly one script
	// after that: the tail marker the page's stop-drain waits on. Frames
	// never reach the page after the stop.
	waitFor(t, func() bool {
		js := rec.snapshot()
		return len(js) == 1 && js[0] == `window.__voiceTail()`
	}, "stop must leave exactly one tail-marker ExecJS")
}

// The tail marker is the page's drain signal: it must be the LAST script the
// pump pushes, behind every frame — running it is what tells the page that
// all queued frames have crossed into it, so the page's own ws stop frame
// can finally go out without truncating the utterance tail.
func TestVoiceHandleMessageTailFollowsAllFrames(t *testing.T) {
	resetAppLog(t)
	fc := &fakeCapture{}
	rec := &fakeWindow{}
	stubBeginWith(t, fc)
	stubActive(t, &voiceBridge{})
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	for i := range 3 {
		fc.live[0].add([]byte{byte(i), 0, 0, 0}, 0.5)
	}
	voiceHandleMessage(rec, `{"type":"voice-stop"}`, "http://h:1")
	waitFor(t, func() bool {
		js := rec.snapshot()
		// Three frame scripts plus the trailing marker, nothing else.
		return len(js) == 4 && js[len(js)-1] == `window.__voiceTail()`
	}, "tail marker never landed last")
	frames := 0
	for _, js := range rec.snapshot()[:len(rec.snapshot())-1] {
		if strings.HasPrefix(js, "window.__voiceFrame(") {
			frames++
		}
	}
	if frames != 3 {
		t.Fatalf("frame scripts before the tail = %d, want 3", frames)
	}
}

func TestVoiceHandleMessageLevelEveryFifthFrame(t *testing.T) {
	resetAppLog(t)
	fc := &fakeCapture{}
	rec := &fakeWindow{}
	stubBeginWith(t, fc)
	stubActive(t, &voiceBridge{})
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	for i := range 12 {
		fc.live[0].add([]byte{byte(i)}, float64(i)/12)
	}
	waitFor(t, func() bool { return len(rec.snapshot()) == 14 }, "pump never delivered 12 frames + 2 levels")
	js := rec.snapshot()
	if n := strings.Count(strings.Join(js, "\n"), `window.__voiceFrame('`); n != 12 {
		t.Fatalf("frame ExecJS count = %d, want 12", n)
	}
	// Interleave: five frames, level, five frames, level, two frames —
	// levels at indexes 5 and 11.
	want5 := `window.__voiceLevel(` + strconv.FormatFloat(4.0/12, 'f', -1, 64) + `)`
	want10 := `window.__voiceLevel(` + strconv.FormatFloat(9.0/12, 'f', -1, 64) + `)`
	if js[5] != want5 || js[11] != want10 {
		t.Fatalf("levels at [5],[11] = %q,%q; want %q,%q", js[5], js[11], want5, want10)
	}
}

func TestVoiceHandleMessageDeviceLostSignalsErrorAndFreesSlot(t *testing.T) {
	stubAppClock(t)
	resetAppLog(t)
	fc := &fakeCapture{}
	rec := &fakeWindow{}
	stubBeginWith(t, fc)
	stubActive(t, &voiceBridge{})
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	first := fc.live[0]
	first.lost <- struct{}{}
	waitFor(t, func() bool {
		js := rec.snapshot()
		// The error, then the pump's exit tail marker (the page's drain
		// signal — harmless here, the session is already error-torn).
		return len(js) == 2 &&
			js[0] == `window.__voiceText({"type":"error","message":"device lost"})` &&
			js[1] == `window.__voiceTail()`
	}, "device-lost error never reached the page")
	// The slot must be free before the page can react (release precedes the
	// ExecJS): a re-press opens a fresh session, and the dead one still gets
	// its deferred Stop.
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	if fc.openCount() != 2 {
		t.Fatalf("opens after lost+restart = %d, want 2", fc.openCount())
	}
	if reclaims := countLine("voice: start reclaimed an orphaned session"); reclaims != 0 {
		t.Fatalf("a device-lost re-press reclaimed instead of opening fresh: %d reclaim lines, want 0 (ring %q)", reclaims, ringLines())
	}
	waitFor(t, func() bool { return first.hasStopped() }, "device-lost session never stopped")
}

func TestVoiceHandleMessageIgnoresNonVoiceMessages(t *testing.T) {
	resetAppLog(t)
	fc := &fakeCapture{}
	rec := &fakeWindow{}
	stubBeginWith(t, fc)
	stubActive(t, &voiceBridge{})
	voiceHandleMessage(rec, `{"type":"pointerdown"}`, "http://h:1")
	voiceHandleMessage(rec, `not json at all`, "http://h:1")
	voiceHandleMessage(rec, `null`, "http://h:1")
	voiceHandleMessage(rec, `{"type":""}`, "http://h:1")
	if fc.openCount() != 0 {
		t.Fatalf("opens = %d, want 0 (only voice-start opens)", fc.openCount())
	}
	if js := rec.snapshot(); len(js) != 0 {
		t.Fatalf("ExecJS = %v, want none", js)
	}
	// After the junk, a real start still works.
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	if fc.openCount() != 1 {
		t.Fatalf("opens after junk+start = %d, want 1", fc.openCount())
	}
}

func TestVoiceHandleMessageUnparseableOriginWarnsButProceeds(t *testing.T) {
	resetAppLog(t)
	fc := &fakeCapture{}
	rec := &fakeWindow{}
	stubBeginWith(t, fc)
	stubActive(t, &voiceBridge{})
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "not a url")
	if fc.openCount() != 1 {
		t.Fatalf("opens with unparseable origin = %d, want 1 (warn, never gate)", fc.openCount())
	}
}

func TestVoiceBridgeAudioBackendDownDisablesBridge(t *testing.T) {
	resetAppLog(t)
	old := voiceNewCapture
	voiceNewCapture = func() (*capture.Capture, error) { return nil, errFakeOpen }
	t.Cleanup(func() { voiceNewCapture = old })
	stubRealBridge(t)
	rec := &fakeWindow{}
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	if js := rec.snapshot(); len(js) != 0 {
		t.Fatalf("ExecJS = %v, want none (no bridge without an audio backend)", js)
	}
}

func TestVoiceBridgeStartFailureSignalsError(t *testing.T) {
	resetAppLog(t)
	h := stubSlog(t)
	win := &fakeWindow{}
	fc := &fakeCapture{}
	fc.mu.Lock()
	fc.openErr = errFakeOpen
	fc.mu.Unlock()
	b := &voiceBridge{}
	beginCapture(b, win, fc.open)
	waitFor(t, func() bool {
		js := win.snapshot()
		return len(js) == 1 && js[0] == captureFailedJS
	}, "capture-start failure never reached the page")
	// The failed open left the slot empty: the next press retries the open.
	beginCapture(b, win, fc.open)
	if fc.openCount() != 2 {
		t.Fatalf("opens after failure+retry = %d, want 2", fc.openCount())
	}
	recs := h.snapshot()
	if len(recs) != 2 {
		t.Fatalf("log records = %v, want one start-failed warn per failed open", recs)
	}
	for i, r := range recs {
		if r.level != slog.LevelWarn || r.msg != "voice bridge: capture start failed" || r.attrs[0] != "error=fake open failure" {
			t.Fatalf("record %d = %v, want the start-failed warn carrying the open error", i, r)
		}
	}
}

func TestVoiceBridgeSecondStartReclaimsOrphanSession(t *testing.T) {
	resetAppLog(t)
	fc := &fakeCapture{}
	win := &fakeWindow{}
	b := &voiceBridge{}
	beginCapture(b, win, fc.open)
	first := fc.live[0]
	// The page cannot double-press, so a second start means the first session
	// was orphaned (reload / JS exception / WebView2 recycled). Swallowing it
	// would leave the slot permanently held and every later press dead.
	beginCapture(b, win, fc.open)
	waitFor(t, func() bool { return first.hasStopped() }, "second start never stopped the orphaned session")
	if fc.openCount() != 2 {
		t.Fatalf("opens = %d, want 2 (a second start reclaims the slot)", fc.openCount())
	}
	// The reclaimed session owns the slot: its frames reach the page.
	second := fc.live[1]
	second.add([]byte{7, 7}, 0.5)
	want := `window.__voiceFrame('` + base64.StdEncoding.EncodeToString([]byte{7, 7}) + `')`
	waitFor(t, func() bool {
		return strings.Contains(strings.Join(win.snapshot(), "\n"), want)
	}, "reclaimed session never framed to the page")
	// And voice-stop tears the NEW one down — the dying pump's release must
	// not have freed the new session's slot.
	b.end()
	waitFor(t, func() bool { return second.hasStopped() }, "voice-stop never stopped the reclaimed session")
}

func TestVoiceBridgeEmptyFramesSkipped(t *testing.T) {
	resetAppLog(t)
	fc := &fakeCapture{}
	win := &fakeWindow{}
	b := &voiceBridge{}
	beginCapture(b, win, fc.open)
	fc.live[0].add(nil, 0)
	fc.live[0].add(nil, 0)
	fc.live[0].add([]byte{9, 9}, 0.25)
	waitFor(t, func() bool { return len(win.snapshot()) == 1 }, "non-empty frame never delivered")
	if js := win.snapshot(); !strings.HasPrefix(js[0], `window.__voiceFrame('`) {
		t.Fatalf("ExecJS = %q, want a __voiceFrame call", js[0])
	}
}

// captureFailedJS is the page signal beginCapture sends when the open bounces.
const captureFailedJS = `window.__voiceText({"type":"error","message":"capture failed"})`

// noCaptureDevice lists the capture sentinels that mean "this machine has no
// usable microphone" — the only open failures that are an environment limit.
// The errno/HResult detail after the sentinel is free-form. Any other error
// landing on the same page signal is a wiring bug, and a skip would hide it.
var noCaptureDevice = regexp.MustCompile(`^capture: (no device|access denied|format not supported|device busy): `)

// realOpenError runs the bridge's own production open once to learn WHY the
// bridge bounced: the page payload is a fixed string carrying no backend
// detail, so the skip decision needs the error itself.
func realOpenError() error {
	c, err := voiceNewCapture()
	if err != nil {
		return err
	}
	s, err := c.OpenSession()
	if err != nil {
		return err
	}
	s.Stop()
	return nil
}

func TestVoiceBridgeProductionOpenDrivesRealCapture(t *testing.T) {
	resetAppLog(t)
	// The production voiceBegin closure compiles against the bridge field
	// only; this test proves the wiring runs — real capture, real field, the
	// same chain gui_windows.go's RawMessageHandler lands on.
	stubRealBridge(t)
	rec := &fakeWindow{}
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	if js := rec.snapshot(); len(js) == 1 && js[0] == captureFailedJS {
		openErr := realOpenError()
		if openErr == nil {
			t.Fatal("the bridge bounced the open but a direct production open succeeded")
		}
		if !noCaptureDevice.MatchString(openErr.Error()) {
			t.Fatalf("capture open failed with %v, not a no-device error", openErr)
		}
		t.Skipf("no capture device in this environment: %v", openErr)
	}
	// The null backend streams silent 20ms frames (640 bytes at 16k mono
	// s16); a real session must reach the page as base64 __voiceFrame calls.
	waitFor(t, func() bool {
		return strings.Contains(strings.Join(rec.snapshot(), "\n"), `window.__voiceFrame('`)
	}, "real capture never framed to the page")
	for _, js := range rec.snapshot() {
		if !strings.HasPrefix(js, `window.__voiceFrame('`) && !strings.HasPrefix(js, `window.__voiceLevel(`) {
			t.Fatalf("unexpected ExecJS on the real-capture path: %q", js)
		}
	}
	voiceHandleMessage(rec, `{"type":"voice-stop"}`, "http://h:1")
	// After stop the frame flow freezes: a still-live device would keep
	// framing (null-device quiescence on a real audio session). REAL-TIME
	waitFor(t, func() bool {
		n := len(rec.snapshot())
		time.Sleep(120 * time.Millisecond) // REAL-TIME
		return len(rec.snapshot()) == n
	}, "frames kept flowing after voice-stop")
}

// TestVoiceJunkPostMessageLogsExactlyOneDebug: junk postMessages are the raw
// handler's norm, so each leaves exactly the one Debug line and nothing
// else — no ExecJS, no ring line, and no fall-through into the voice
// dispatch behind the guard.
func TestVoiceJunkPostMessageLogsExactlyOneDebug(t *testing.T) {
	resetAppLog(t)
	rec := &fakeWindow{}
	stubActive(t, &voiceBridge{})
	h := stubSlog(t)
	for range 2 {
		voiceHandleMessage(rec, `{"type":`, "http://h:1")
	}
	if n := countRecs(h, slog.LevelDebug, "voice bridge: ignoring non-JSON postMessage"); n != 2 {
		t.Fatalf("non-JSON debug lines = %d, want one per junk message (records %v)", n, h.snapshot())
	}
	if recs := h.snapshot(); len(recs) != 2 {
		t.Fatalf("junk messages produced %v, want only the non-JSON debug lines", recs)
	}
	if js := rec.snapshot(); len(js) != 0 {
		t.Fatalf("ExecJS = %v, want none for junk", js)
	}
	// A well-formed message of no interest to the bridge must not cross the
	// non-JSON guard.
	voiceHandleMessage(rec, `{"type":"pointerdown"}`, "http://h:1")
	if n := countRecs(h, slog.LevelDebug, "voice bridge: ignoring non-JSON postMessage"); n != 2 {
		t.Fatalf("a parsed message hit the non-JSON guard (records %v)", h.snapshot())
	}
}

// TestLogControlOriginDiagnostics: logControl warns exactly once per
// unparseable origin and never on a parseable one; the control-debug line
// and the ring line carry the resolved host: nothing after "host=" for the
// unparseable shape, host:port once parsed.
func TestLogControlOriginDiagnostics(t *testing.T) {
	stubAppClock(t)
	h := stubSlog(t)
	logControl("voice-start", "not a url")
	recs := h.snapshot()
	if len(recs) != 2 ||
		recs[0].level != slog.LevelWarn || recs[0].msg != "voice bridge: unparseable page origin" || recs[0].attrs[0] != "origin=not a url" ||
		recs[1].level != slog.LevelDebug || recs[1].msg != "voice bridge: control message" || recs[1].attrs[0] != "type=voice-start" || recs[1].attrs[1] != "host=" {
		t.Fatalf("records for an unparseable origin = %v", recs)
	}
	if lines := ringLines(); len(lines) != 1 || lines[0] != ringPrefix+"voice: voice-start host=" {
		t.Fatalf("ring = %q, want the host-less control line", lines)
	}
	logControl("voice-stop", "http://h:1")
	recs = h.snapshot()
	if len(recs) != 3 {
		t.Fatalf("records after a parseable origin = %v, want only one more control-debug line", recs)
	}
	if n := countRecs(h, slog.LevelWarn, "voice bridge: unparseable page origin"); n != 1 {
		t.Fatalf("a parseable origin warned (%d warn records), want no new one", n)
	}
	if recs[2].level != slog.LevelDebug || recs[2].msg != "voice bridge: control message" || recs[2].attrs[0] != "type=voice-stop" || recs[2].attrs[1] != "host=h:1" {
		t.Fatalf("control-debug for a parseable origin = %v", recs[2])
	}
	if lines := ringLines(); len(lines) != 2 || lines[1] != ringPrefix+"voice: voice-stop host=h:1" {
		t.Fatalf("ring = %q, want the two control lines in order", lines)
	}
}

// TestVoiceFailedReopenDoesNotReclaimTwice: the reclaim path nils the slot
// before the open, so a FAILED open leaves the slot empty and the next press
// opens fresh instead of reclaiming the same dead session a second time.
func TestVoiceFailedReopenDoesNotReclaimTwice(t *testing.T) {
	stubAppClock(t)
	fc := &fakeCapture{}
	win := &fakeWindow{}
	b := &voiceBridge{}
	beginCapture(b, win, fc.open)
	fc.mu.Lock()
	fc.openErr = errFakeOpen
	fc.mu.Unlock()
	beginCapture(b, win, fc.open) // reclaims the orphan, then the open fails
	fc.mu.Lock()
	fc.openErr = nil
	fc.mu.Unlock()
	beginCapture(b, win, fc.open)
	if fc.openCount() != 3 {
		t.Fatalf("opens = %d, want 3 (reclaim, failed open, fresh open)", fc.openCount())
	}
	if reclaims := countLine("voice: start reclaimed an orphaned session"); reclaims != 1 {
		t.Fatalf("reclaim lines = %d, want 1 (ring %q)", reclaims, ringLines())
	}
	b.end()
}

// TestVoiceOrphanStopOffTheMessageThread: the orphan's Stop leaves the
// message thread while the device teardown is still parked — the second open
// must run behind it, never wait for it. The re-press runs on its own
// goroutine because a synchronous orphan Stop parks that goroutine, which is
// exactly what the waitFor must catch.
func TestVoiceOrphanStopOffTheMessageThread(t *testing.T) {
	resetAppLog(t)
	fc := &fakeCapture{}
	win := &fakeWindow{}
	b := &voiceBridge{}
	beginCapture(b, win, fc.open)
	first := fc.live[0] // captured before the re-press goroutine runs: no race on the slice
	gate := make(chan struct{})
	first.blockStopOn(gate)
	go beginCapture(b, win, fc.open) // reclaims: the orphan's Stop parks on the gate
	waitFor(t, func() bool { return fc.openCount() == 2 },
		"the second open never ran - a synchronous orphan Stop blocks the message thread")
	close(gate)
	waitFor(t, func() bool { return first.hasStopped() }, "the orphaned session never stopped")
	b.end()
}

// TestVoiceStopFreesSlotBeforeNextStart: voice-stop nils the slot before the
// teardown runs, so the next press opens fresh even while that teardown is
// still parked.
func TestVoiceStopFreesSlotBeforeNextStart(t *testing.T) {
	stubAppClock(t)
	fc := &fakeCapture{}
	win := &fakeWindow{}
	b := &voiceBridge{}
	beginCapture(b, win, fc.open)
	gate := make(chan struct{})
	fc.live[0].parkStopOn(gate)
	b.end() // the teardown parks on the gate; the slot is already nil
	beginCapture(b, win, fc.open)
	if fc.openCount() != 2 {
		t.Fatalf("opens after stop+restart = %d, want 2", fc.openCount())
	}
	if reclaims := countLine("voice: start reclaimed an orphaned session"); reclaims != 0 {
		t.Fatalf("a stopped slot was reclaimed: %d reclaim lines, want 0 (ring %q)", reclaims, ringLines())
	}
	close(gate)
	waitFor(t, func() bool { return fc.live[0].hasStopped() }, "the stopped session never finished its teardown")
	b.end()
}

// TestVoicePumpExitFreesTheSlot: a source whose frames close without a Stop
// (the shape a stream failure takes) ends in the pump's deferred release, so
// the next press opens fresh instead of reclaiming the dead session.
func TestVoicePumpExitFreesTheSlot(t *testing.T) {
	stubAppClock(t)
	fc := &fakeCapture{}
	win := &fakeWindow{}
	b := &voiceBridge{}
	beginCapture(b, win, fc.open)
	fc.live[0].selfClose()
	waitFor(t, func() bool {
		js := win.snapshot()
		return len(js) == 1 && js[0] == `window.__voiceTail()`
	}, "the pump never exited after the source closed its frames")
	beginCapture(b, win, fc.open)
	if fc.openCount() != 2 {
		t.Fatalf("opens after the pump exit = %d, want 2", fc.openCount())
	}
	if reclaims := countLine("voice: start reclaimed an orphaned session"); reclaims != 0 {
		t.Fatalf("a pump exit left the slot held: %d reclaim lines, want 0 (ring %q)", reclaims, ringLines())
	}
	b.end()
}

// deviceLostJS is the page signal the pump's device-lost case sends.
const deviceLostJS = `window.__voiceText({"type":"error","message":"device lost"})`

// blockingWindow parks the pump inside the ExecJS of one payload: the test
// then reads the bridge's slot state at that exact program point, with the
// pump unable to run any further statement.
type blockingWindow struct {
	fakeWindow
	blockOn string
	once    sync.Once
	blocked chan struct{}
	proceed chan struct{}
}

func (w *blockingWindow) ExecJS(js string) {
	w.fakeWindow.ExecJS(js)
	if js == w.blockOn {
		w.once.Do(func() { close(w.blocked) })
		<-w.proceed
	}
}

// TestVoiceDeviceLostReleasesSlotBeforeTheError: the lost case frees the slot
// before the error reaches the page — while the pump is parked inside the
// error's ExecJS, a fresh open must succeed without reclaiming.
func TestVoiceDeviceLostReleasesSlotBeforeTheError(t *testing.T) {
	stubAppClock(t)
	fc := &fakeCapture{}
	rec := &blockingWindow{blockOn: deviceLostJS, blocked: make(chan struct{}), proceed: make(chan struct{})}
	b := &voiceBridge{}
	beginCapture(b, rec, fc.open)
	fc.live[0].lost <- struct{}{}
	<-rec.blocked
	probe := &fakeCapture{}
	beginCapture(b, &fakeWindow{}, probe.open)
	if probe.openCount() != 1 {
		t.Fatalf("probe opens = %d, want 1", probe.openCount())
	}
	if reclaims := countLine("voice: start reclaimed an orphaned session"); reclaims != 0 {
		t.Fatalf("the slot was still held when the error reached the page: %d reclaim lines, want 0 (ring %q)", reclaims, ringLines())
	}
	if lost := countLine("voice: device lost"); lost != 1 {
		t.Fatalf("device-lost lines = %d, want 1 (ring %q)", lost, ringLines())
	}
	close(rec.proceed)
	waitFor(t, func() bool { return fc.live[0].hasStopped() }, "the lost session never stopped")
	b.end()
}
