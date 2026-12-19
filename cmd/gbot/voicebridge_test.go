package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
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

// eventLog orders the events a test stages — opens, stops and the ExecJS
// payloads land in one slice — so "strictly after" is an index comparison
// instead of a race-prone flag read.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) record(e string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *eventLog) indexOf(e string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, x := range l.events {
		if x == e {
			return i
		}
	}
	return -1
}

// fakeWindow records every ExecJS payload and, when wired to an eventLog,
// also stamps it there for ordering assertions.
type fakeWindow struct {
	mu  sync.Mutex
	js  []string
	log *eventLog
}

func (w *fakeWindow) ExecJS(js string) {
	w.mu.Lock()
	w.js = append(w.js, js)
	w.mu.Unlock()
	if w.log != nil {
		w.log.record("js:" + js)
	}
}

func (w *fakeWindow) snapshot() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.js...)
}

// fakeSource is the scripted session the fake open hands out: the test
// drives frames through push and a device loss through lose, and gates Stop
// to stage teardown interleavings. After Stop, push is a no-op — the real
// session's contract is that no Data callback runs past a synchronous Stop,
// and this fake models it.
type fakeSource struct {
	mu        sync.Mutex
	onFrame   func(pcm []byte, level float64)
	onLost    func()
	stopped   bool
	stopGate  chan struct{}
	blockStop chan struct{}
	log       *eventLog
}

func newFakeSource(log *eventLog) *fakeSource {
	return &fakeSource{log: log}
}

func (s *fakeSource) setCallbacks(onFrame func(pcm []byte, level float64), onLost func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onFrame, s.onLost = onFrame, onLost
}

func (s *fakeSource) push(pcm []byte, level float64) {
	s.mu.Lock()
	f, stopped := s.onFrame, s.stopped
	s.mu.Unlock()
	if f == nil || stopped {
		return
	}
	f(pcm, level)
}

func (s *fakeSource) lose() {
	s.mu.Lock()
	f, stopped := s.onLost, s.stopped
	s.mu.Unlock()
	if f == nil || stopped {
		return
	}
	f()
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

func (s *fakeSource) Stop() {
	s.mu.Lock()
	gate, block := s.stopGate, s.blockStop
	s.mu.Unlock()
	if gate != nil {
		// Stop's contract is synchronous: return means the teardown is done
		// and no frame callback can follow (the tail ordering relies on it),
		// so the scripted teardown waits inline.
		<-gate
		s.finishStop()
		return
	}
	if block != nil {
		<-block
	}
	s.finishStop()
}

func (s *fakeSource) finishStop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	s.stopped = true
	if s.log != nil {
		s.log.record("stopped")
	}
}

func (s *fakeSource) hasStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

// fakeCapture counts opens; every successful open hands out a fresh
// fakeSource the test can drive. loseDuringOpen invokes the loss callback
// while the open is still in flight — the window where the bridge's captured
// session variable is still nil.
type fakeCapture struct {
	mu             sync.Mutex
	openErr        error
	opens          int
	live           []*fakeSource
	log            *eventLog
	loseDuringOpen bool
}

func (c *fakeCapture) open(onFrame func(pcm []byte, level float64), onLost func()) (voiceSession, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.opens++
	if c.log != nil {
		c.log.record(fmt.Sprintf("open:%d", c.opens))
	}
	if c.openErr != nil {
		return nil, c.openErr
	}
	s := newFakeSource(c.log)
	s.setCallbacks(onFrame, onLost)
	if c.loseDuringOpen {
		s.lose()
	}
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

// waitFor polls cond until it holds or the deadline passes — the loss path's
// teardown Stop and the real backend's threads run on goroutines of their
// own, so every observation of them needs a bounded wait. REAL-TIME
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
// lines never leak into another's assertions. It also pins the ring's clock:
// countLine matches whole stamped lines, which only compares equal under the
// fixed stamp.
func resetAppLog(t *testing.T) {
	t.Helper()
	stubAppClock(t)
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

// TestVoiceHandleMessageStartDeliversBase64Frames: voice-start opens the
// session and every frame the session pushes lands on the page as a base64
// __voiceFrame ExecJS, straight from the audio thread's callback.
func TestVoiceHandleMessageStartDeliversBase64Frames(t *testing.T) {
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
	fc.live[0].push(pcm, 0.5)
	want := `window.__voiceFrame('` + base64.StdEncoding.EncodeToString(pcm) + `')`
	if js := rec.snapshot(); len(js) != 1 || js[0] != want {
		t.Fatalf("ExecJS = %q, want exactly [%q]", js, want)
	}
	// The first frame's diagnostics live in the ring.
	if n := countLine("voice: frames flowing"); n != 1 {
		t.Fatalf("frames-flowing lines = %d, want 1 (ring %q)", n, ringLines())
	}
}

// TestVoiceHandleMessageStopIsIdempotentAndEndsDelivery: the first voice-stop
// tears the session down and sends the tail marker once; further stops (and
// further pushes from a session whose Stop returned) change nothing.
func TestVoiceHandleMessageStopIsIdempotentAndEndsDelivery(t *testing.T) {
	resetAppLog(t)
	fc := &fakeCapture{}
	rec := &fakeWindow{}
	stubBeginWith(t, fc)
	stubActive(t, &voiceBridge{})
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	voiceHandleMessage(rec, `{"type":"voice-stop"}`, "http://h:1")
	voiceHandleMessage(rec, `{"type":"voice-stop"}`, "http://h:1")
	if fc.openCount() != 1 {
		t.Fatalf("opens = %d, want 1", fc.openCount())
	}
	if !fc.live[0].hasStopped() {
		t.Fatal("voice-stop never stopped the session")
	}
	// Exactly one script after the stop: the tail marker the page's
	// stop-drain waits on. Stop is synchronous, so it has already landed.
	if js := rec.snapshot(); len(js) != 1 || js[0] != `window.__voiceTail()` {
		t.Fatalf("stop must leave exactly one tail-marker ExecJS: %q", js)
	}
	// A push after the session's Stop returned must not reach the page (the
	// real backend guarantees no Data callback past Stop; the fake models it).
	fc.live[0].push([]byte{9, 9}, 0.5)
	if js := rec.snapshot(); len(js) != 1 {
		t.Fatalf("a post-stop push changed the ExecJS stream: %q", js)
	}
}

// The tail marker is the page's drain signal: it must be the LAST script —
// Stop guarantees every frame was pushed before it returned, and ExecJS
// delivery preserves queue order, so the tail landing after them is what
// tells the page all frames have crossed into it.
func TestVoiceHandleMessageTailFollowsAllFrames(t *testing.T) {
	resetAppLog(t)
	fc := &fakeCapture{}
	rec := &fakeWindow{}
	stubBeginWith(t, fc)
	stubActive(t, &voiceBridge{})
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	for i := range 3 {
		fc.live[0].push([]byte{byte(i), 0, 0, 0}, 0.5)
	}
	voiceHandleMessage(rec, `{"type":"voice-stop"}`, "http://h:1")
	js := rec.snapshot()
	// Three frame scripts plus the trailing marker, nothing else.
	if len(js) != 4 || js[len(js)-1] != `window.__voiceTail()` {
		t.Fatalf("ExecJS = %q, want 3 frames then the tail marker", js)
	}
	frames := 0
	for _, j := range js[:len(js)-1] {
		if strings.HasPrefix(j, "window.__voiceFrame(") {
			frames++
		}
	}
	if frames != 3 {
		t.Fatalf("frame scripts before the tail = %d, want 3", frames)
	}
	// The hold's frame count diagnostic is exact and per-hold.
	if n := countLine("voice: hold ended after 3 frames"); n != 1 {
		t.Fatalf("hold-ended lines = %d, want 1 (ring %q)", n, ringLines())
	}
}

// TestVoiceHandleMessageLevelEveryFifthFrame: one level ExecJS per five
// frames, interleaved right behind its fifth frame.
func TestVoiceHandleMessageLevelEveryFifthFrame(t *testing.T) {
	resetAppLog(t)
	fc := &fakeCapture{}
	rec := &fakeWindow{}
	stubBeginWith(t, fc)
	stubActive(t, &voiceBridge{})
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	for i := range 12 {
		fc.live[0].push([]byte{byte(i)}, float64(i)/12)
	}
	js := rec.snapshot()
	if len(js) != 14 {
		t.Fatalf("ExecJS count = %d, want 12 frames + 2 levels", len(js))
	}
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

// TestVoiceHandleMessageFrameDiagnosticsArePerHold: the pushed counter resets
// on every start, so the heartbeat indexes count the current hold.
func TestVoiceHandleMessageFrameDiagnosticsArePerHold(t *testing.T) {
	resetAppLog(t)
	fc := &fakeCapture{}
	rec := &fakeWindow{}
	stubBeginWith(t, fc)
	stubActive(t, &voiceBridge{})
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	for range 100 {
		fc.live[0].push([]byte{1}, 0.5)
	}
	voiceHandleMessage(rec, `{"type":"voice-stop"}`, "http://h:1")
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	fc.live[1].push([]byte{2}, 0.5) // hold 2's FIRST frame, not its 101st
	if n := countLine("voice: frames flowing"); n != 2 {
		t.Fatalf("frames-flowing lines = %d, want 2 (one per hold, ring %q)", n, ringLines())
	}
	if n := countLine("voice: frame 100"); n != 1 {
		t.Fatalf("frame-100 lines = %d, want 1 (ring %q)", n, ringLines())
	}
	if n := countLine("voice: hold ended after 100 frames"); n != 1 {
		t.Fatalf("hold-ended-100 lines = %d, want 1 (ring %q)", n, ringLines())
	}
}

// TestVoiceHandleMessageDeviceLostSignalsErrorAndFreesSlot: the loss reaches
// the page as the /ws/stt error frame, frees the slot BEFORE the error
// (release precedes the ExecJS), and tears the dead session down off the
// message thread.
func TestVoiceHandleMessageDeviceLostSignalsErrorAndFreesSlot(t *testing.T) {
	stubAppClock(t)
	resetAppLog(t)
	fc := &fakeCapture{}
	rec := &fakeWindow{}
	stubBeginWith(t, fc)
	stubActive(t, &voiceBridge{})
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	first := fc.live[0]
	first.push([]byte{1, 2}, 0.5)
	first.lose()
	// The error frame, and nothing else — there is no pump to exit, so no
	// tail marker rides the loss path.
	if js := rec.snapshot(); len(js) != 2 ||
		js[0] != `window.__voiceFrame('`+base64.StdEncoding.EncodeToString([]byte{1, 2})+`')` ||
		js[1] != deviceLostJS {
		t.Fatalf("ExecJS after the loss = %q, want the frame then %q", js, deviceLostJS)
	}
	// The slot must be free before the page can react: a re-press opens a
	// fresh session, and the dead one gets its off-thread Stop.
	voiceHandleMessage(rec, `{"type":"voice-start"}`, "http://h:1")
	if fc.openCount() != 2 {
		t.Fatalf("opens after lost+restart = %d, want 2", fc.openCount())
	}
	if reclaims := countLine("voice: start reclaimed an orphaned session"); reclaims != 0 {
		t.Fatalf("a device-lost re-press reclaimed instead of opening fresh: %d reclaim lines, want 0 (ring %q)", reclaims, ringLines())
	}
	waitFor(t, func() bool { return first.hasStopped() }, "device-lost session never stopped")
}

// blockingWindow parks the caller inside the ExecJS of one payload: the test
// then reads the bridge's slot state at that exact program point, with the
// caller unable to run any further statement.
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

// TestVoiceDeviceLostReleasesSlotBeforeTheError: while the loss callback is
// parked inside the error's ExecJS, a fresh open must succeed without
// reclaiming — the slot was freed before the page learned of the loss.
func TestVoiceDeviceLostReleasesSlotBeforeTheError(t *testing.T) {
	stubAppClock(t)
	fc := &fakeCapture{}
	rec := &blockingWindow{blockOn: deviceLostJS, blocked: make(chan struct{}), proceed: make(chan struct{})}
	b := &voiceBridge{}
	beginCapture(b, rec, fc.open)
	// The loss fires from the capture loop's goroutine in production (every
	// backend failure path converges there), and onLost blocks inside the
	// parked ExecJS — on the test goroutine it would deadlock against its
	// own proceed gate.
	go fc.live[0].lose()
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

// TestVoiceLossDuringOpenStillSignalsPage: a loss fired while the open is
// still in flight (the bridge's captured session variable is still nil) must
// reach the page, and the session that lands in the slot afterwards is torn
// down by the next end.
func TestVoiceLossDuringOpenStillSignalsPage(t *testing.T) {
	resetAppLog(t)
	fc := &fakeCapture{loseDuringOpen: true}
	rec := &fakeWindow{}
	b := &voiceBridge{}
	beginCapture(b, rec, fc.open)
	if js := rec.snapshot(); len(js) != 1 || js[0] != deviceLostJS {
		t.Fatalf("ExecJS = %q, want exactly the device-lost error", js)
	}
	if b.live == nil {
		t.Fatal("the session that opened after its own loss never took the slot")
	}
	b.end()
	if !fc.live[0].hasStopped() {
		t.Fatal("end never stopped the session that lost during its open")
	}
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
	if js := win.snapshot(); len(js) != 1 || js[0] != captureFailedJS {
		t.Fatalf("ExecJS = %q, want exactly [%q]", js, captureFailedJS)
	}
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
	if !first.hasStopped() {
		t.Fatal("second start never stopped the orphaned session")
	}
	if fc.openCount() != 2 {
		t.Fatalf("opens = %d, want 2 (a second start reclaims the slot)", fc.openCount())
	}
	// The reclaimed session owns the slot: its frames reach the page.
	second := fc.live[1]
	second.push([]byte{7, 7}, 0.5)
	want := `window.__voiceFrame('` + base64.StdEncoding.EncodeToString([]byte{7, 7}) + `')`
	if js := win.snapshot(); len(js) != 1 || js[0] != want {
		t.Fatalf("ExecJS = %q, want exactly [%q]", js, want)
	}
	// And voice-stop tears the NEW one down — the orphan's teardown must not
	// have freed the new session's slot.
	b.end()
	if !second.hasStopped() {
		t.Fatal("voice-stop never stopped the reclaimed session")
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
	s, err := c.OpenSession(nil, nil)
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
	// The stop is synchronous: the tail marker lands as the last script, and
	// after it the frame flow freezes (a still-live device would keep
	// framing — null-device quiescence on a real audio session). REAL-TIME
	if js := rec.snapshot(); len(js) == 0 || js[len(js)-1] != `window.__voiceTail()` {
		t.Fatalf("the tail marker never landed last: %q", js[len(js)-1:])
	}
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

// TestVoiceOrphanStopIsStrictlyPaired: the reclaiming open must not run —
// must not even start — while the orphan's Stop is still tearing the device
// down, so the new open never overlaps a live stream.
func TestVoiceOrphanStopIsStrictlyPaired(t *testing.T) {
	resetAppLog(t)
	log := &eventLog{}
	fc := &fakeCapture{log: log}
	win := &fakeWindow{log: log}
	b := &voiceBridge{}
	beginCapture(b, win, fc.open)
	first := fc.live[0] // captured before the re-press goroutine runs: no race on the slice
	gate := make(chan struct{})
	first.blockStopOn(gate)
	go beginCapture(b, win, fc.open) // reclaims: parks on the orphan's synchronous Stop
	// While the orphan's Stop is parked, the second open must not have run.
	// The gate stays closed for a bounded real-time probe: an open in that
	// window is the pairing bug this test exists to catch.
	// REAL-TIME: polling deadline, not an assertion on wall-clock order.
	deadline := time.Now().Add(100 * time.Millisecond)
	// REAL-TIME
	for time.Now().Before(deadline) {
		if fc.openCount() != 1 {
			t.Fatal("the second open ran before the orphan's Stop completed")
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
	close(gate)
	waitFor(t, func() bool { return fc.openCount() == 2 && first.hasStopped() },
		"the orphan never stopped or the second open never ran")
	if log.indexOf("stopped") >= log.indexOf("open:2") {
		t.Fatalf("the orphan's Stop did not complete before the second open (log %v)", log.events)
	}
	b.end()
}

// TestVoiceEndPairsStopAndTail: end() stops the session synchronously — the
// tail marker only lands after Stop returned — and while that teardown is
// parked, the freed slot lets a fresh press open without reclaiming.
func TestVoiceEndPairsStopAndTail(t *testing.T) {
	stubAppClock(t)
	log := &eventLog{}
	fc := &fakeCapture{log: log}
	win := &fakeWindow{log: log}
	b := &voiceBridge{}
	beginCapture(b, win, fc.open)
	gate := make(chan struct{})
	fc.live[0].parkStopOn(gate)
	done := make(chan struct{})
	go func() { b.end(); close(done) }()
	// While the teardown is parked: the slot is already free and no tail has
	// landed. A fresh press opens without reclaim.
	waitFor(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.live == nil
	}, "end never freed the slot before its Stop completed")
	if len(win.snapshot()) != 0 {
		t.Fatalf("the tail marker landed before Stop returned: %q", win.snapshot())
	}
	beginCapture(b, &fakeWindow{}, fc.open)
	if fc.openCount() != 2 {
		t.Fatalf("opens during the teardown = %d, want 2 (the freed slot opens fresh)", fc.openCount())
	}
	if reclaims := countLine("voice: start reclaimed an orphaned session"); reclaims != 0 {
		t.Fatalf("a stopped slot was reclaimed: %d reclaim lines, want 0 (ring %q)", reclaims, ringLines())
	}
	close(gate)
	waitFor(t, func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}, "end never returned after its Stop completed")
	if log.indexOf("stopped") >= log.indexOf("js:window.__voiceTail()") {
		t.Fatalf("the tail marker landed before the session stopped (log %v)", log.events)
	}
	b.end()
}
