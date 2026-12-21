package wui

// Rolling-batch STT integration tests: the daemon is the assembly under test,
// the fake upstream is an httptest /audio/transcriptions endpoint that can
// park responses (hold) so rounds serialize deterministically. Same
// discipline as stt_test.go: newSttBridge swaps HOME process-wide — no
// t.Parallel.

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// --- fake batch upstream ---------------------------------------------------

type rbFakeUpstream struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	bodies  [][]byte // decoded PCM payloads per POST (WAV header stripped)
	models  []string
	prompts []string // recorded only when the multipart field is present
	vads    []string // chunking_strategy[type] per POST
	auths   []string
	status  int      // response status for every POST
	texts   []string // canned transcripts, served by POST order
	textIdx int      // next canned transcript to serve
	held    bool
	gate    chan struct{} // closed by releaseHold
	warning string        // the X-Speech-Warning the handler answers with

}

func newRbFakeUpstream(t *testing.T, texts []string) *rbFakeUpstream {
	f := &rbFakeUpstream{
		t:      t,
		status: http.StatusOK,
		texts:  texts,
		gate:   make(chan struct{}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/audio/transcriptions", f.handle)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *rbFakeUpstream) handle(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		f.t.Errorf("multipart parse: %v", err)
		http.Error(w, "bad multipart", http.StatusBadRequest)
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		f.t.Errorf("multipart file: %v", err)
		http.Error(w, "no file", http.StatusBadRequest)
		return
	}
	wav := make([]byte, 0, 4096)
	buf := make([]byte, 64*1024)
	for {
		n, rerr := file.Read(buf)
		wav = append(wav, buf[:n]...)
		if rerr != nil {
			break
		}
	}
	_ = file.Close()
	f.mu.Lock()
	if len(wav) < 44 {
		f.t.Errorf("POST body shorter than a WAV header: %d bytes", len(wav))
	}
	f.bodies = append(f.bodies, wav[44:])
	f.models = append(f.models, r.FormValue("model"))
	f.vads = append(f.vads, r.FormValue("chunking_strategy[type]"))
	if _, present := r.Form["prompt"]; present {
		f.prompts = append(f.prompts, r.FormValue("prompt"))
	}
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	text := ""
	if f.textIdx < len(f.texts) {
		text = f.texts[f.textIdx]
		f.textIdx++
	}
	status := f.status
	park := f.held
	warning := f.warning
	f.mu.Unlock()
	if warning != "" {
		w.Header().Set("X-Speech-Warning", warning)
	}
	if park {
		select {
		case <-f.gate:
		case <-r.Context().Done():
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"text": text})
}

// holdNext parks every POST from now until releaseHold.
func (f *rbFakeUpstream) holdNext() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held = true
	f.gate = make(chan struct{})
}

func (f *rbFakeUpstream) releaseHold() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held = false
	close(f.gate)
}

func (f *rbFakeUpstream) setStatus(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

// waitPosts blocks until the fake has recorded at least n POSTs (absolute
// count — the tests number their rounds).
func (f *rbFakeUpstream) waitPosts(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second) // REAL-TIME
	for {
		f.mu.Lock()
		got := len(f.bodies)
		f.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) { // REAL-TIME
			t.Fatalf("only %d/%d POSTs recorded", got, n)
		}
		time.Sleep(20 * time.Millisecond) // REAL-TIME
	}
}

// postCount returns how many POSTs the fake has recorded so far.
func (f *rbFakeUpstream) postCount(t *testing.T) int {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

func (f *rbFakeUpstream) body(t *testing.T, i int) []byte {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.bodies) {
		t.Fatalf("POST %d not recorded (%d total)", i, len(f.bodies))
	}
	return f.bodies[i]
}

// --- bridge-side helpers ---------------------------------------------------

func rbSettings(upstreamURL string) string {
	// The leftover "engine":"speechcpp" key is deliberate: real settings
	// files written before the field was retired still carry it, and this
	// fixture pins end-to-end that config.Load ignores it.
	return `{"providers":[{"name":"speechcpp","url":` + quoteGo(upstreamURL) + `,"type":"audio","keys":["sk-rt"],"engine":"speechcpp","models":{"Qwen3-ASR-0.6B":{}}}],"stt":{"default":"speechcpp/Qwen3-ASR-0.6B"}}`
}

func quoteGo(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

type rbStartMsg struct {
	Type   string `json:"type"`
	Prompt string `json:"prompt,omitempty"`
	PTT    bool   `json:"ptt,omitempty"`
}

type rbStopMsg struct {
	Type string `json:"type"`
}

// rbSession dials /ws/stt and starts a rolling utterance. Every start carries
// ptt:true — the wire shape chat.ts always sends (hold-to-talk); without it
// the 2s-silence dictation endpointer would finalize the utterance under the
// test feeds.
func rbSession(t *testing.T, f *rbFakeUpstream, start rbStartMsg) *websocket.Conn {
	t.Helper()
	start.PTT = true
	srv := newSttBridge(t, rbSettings(f.srv.URL+"/v1"))
	ws := dialSttWS(t, srv)
	sttSendJSON(t, ws, start)
	sttExpectReady(t, ws, "batch")
	return ws
}

type rbFrame struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Message string `json:"message"`
}

func rbExpectFrame(t *testing.T, ws *websocket.Conn, wantType, wantText string) {
	t.Helper()
	var m rbFrame
	if err := json.Unmarshal(readWSMessage(t, ws), &m); err != nil {
		t.Fatalf("client frame: %v", err)
	}
	if m.Type != wantType {
		t.Fatalf("frame type = %q, want %q", m.Type, wantType)
	}
	if wantType == "error" {
		if m.Message != wantText {
			t.Fatalf("error message = %q, want %q", m.Message, wantText)
		}
		return
	}
	if m.Text != wantText {
		t.Fatalf("text = %q, want %q", m.Text, wantText)
	}
}

// rbExpectDone reads frames until done and returns every text frame seen
// before it — partials that leaked past an aborted round would show up here.
func rbExpectDone(t *testing.T, ws *websocket.Conn, wantDone string) []string {
	t.Helper()
	var partials []string
	for {
		var m rbFrame
		if err := json.Unmarshal(readWSMessage(t, ws), &m); err != nil {
			t.Fatalf("frame before done: %v", err)
		}
		switch m.Type {
		case "partial":
			partials = append(partials, m.Text)
		case "done":
			if m.Text != wantDone {
				t.Fatalf("done = %q, want %q", m.Text, wantDone)
			}
			return partials
		default:
			t.Fatalf("unexpected %s frame before done: %+v", m.Type, m)
		}
	}
}

func rbTone(seconds float64) []byte { return tonePCM(0.3, int(seconds*16000)) }

func rbSilence(seconds float64) []byte { return silencePCM(int(seconds * 16000)) }

// rbFeed512 sends pcm as 512-sample frames, the shape the browser worklet
// produces.
func rbFeed512(t *testing.T, ws *websocket.Conn, pcm []byte) {
	t.Helper()
	sttSendFrames(t, ws, pcm)
}

// --- tests -----------------------------------------------------------------

// TestSttRollingTickSingleFlight: one 1s chunk starts exactly one decode even
// when more audio (and wake attempts) pile up behind it; tick rounds never
// roll, so the next round re-reads the whole buffer and the release posts it
// again — three byte-identical windows pinned exactly.
func TestSttRollingTickSingleFlight(t *testing.T) {
	f := newRbFakeUpstream(t, []string{"一", "二", "三"})
	ws := rbSession(t, f, rbStartMsg{Type: "start"})
	f.holdNext()
	one := rbTone(1)
	sttSendBinaries(t, ws, [][]byte{one})
	f.waitPosts(t, 1)
	// Four more seconds pile onto the merged wake while round one is parked.
	for i := 0; i < 4; i++ {
		sttSendBinaries(t, ws, [][]byte{rbTone(1)})
	}
	time.Sleep(300 * time.Millisecond) // REAL-TIME: a wrong (unmerged) round would have landed
	if n := f.postCount(t); n != 1 {
		t.Fatalf("POSTs while round one parked = %d, want 1 (wake burst must merge)", n)
	}
	if got := f.body(t, 0); string(got) != string(one) {
		t.Fatalf("first window = %d bytes, want the exact 1s chunk (%d bytes)", len(got), len(one))
	}
	f.releaseHold()
	// First client frame ever: the parked round's partial. Anything earlier
	// (a delta from a phantom round) would surface here as a type mismatch.
	rbExpectFrame(t, ws, "partial", "一")
	f.waitPosts(t, 2)
	five := make([]byte, 0, 5*len(one))
	for i := 0; i < 5; i++ {
		five = append(five, one...)
	}
	if got := f.body(t, 1); string(got) != string(five) {
		t.Fatalf("second window = %d bytes, want the whole 5s buffer (%d bytes) — tick rounds must not roll", len(got), len(five))
	}
	rbExpectFrame(t, ws, "partial", "二")
	if m := f.models[0]; m != "Qwen3-ASR-0.6B" {
		t.Errorf("multipart model = %q, want Qwen3-ASR-0.6B", m)
	}
	if v := f.vads[0]; v != "" {
		t.Errorf("chunking_strategy[type] = %q, want none — VAD is the server's capability, asked for by no one", v)
	}
	if a := f.auths[0]; a != "Bearer sk-rt" {
		t.Errorf("Authorization = %q, want Bearer sk-rt", a)
	}
	if len(f.prompts) != 0 {
		t.Errorf("promptless start produced %d prompt fields, want none", len(f.prompts))
	}
	sttSendJSON(t, ws, rbStopMsg{Type: "stop"})
	f.waitPosts(t, 3)
	if got := f.body(t, 2); string(got) != string(five) {
		t.Fatalf("final batch = %d bytes, want the whole 5s buffer (%d bytes)", len(got), len(five))
	}
	if parts := rbExpectDone(t, ws, "三"); len(parts) != 0 {
		t.Fatalf("frames between last partial and done: %v", parts)
	}
}

// TestSttRollingEndpointCut: 800ms of quiet after speech arms an endpoint at
// the silence midpoint; the next round cuts exactly there (byte-exact), rolls
// the segment, and the release posts only the remainder.
func TestSttRollingEndpointCut(t *testing.T) {
	const frameSamples = 512
	speechFrames := 32 // 1.024s of tone
	// Exactly 25 quiet frames = the 12800-sample arming threshold: the 25th
	// append arms the endpoint and its wake dispatches round two, so the
	// snapshot provably holds every fed frame (no race, no extra tick).
	silenceFrames := 25
	// Endpoint = silence midpoint: total at the arming frame (29184 samples)
	// minus half of the 12800-sample quiet run.
	armed := (speechFrames + silenceFrames) * frameSamples
	endpoint := (armed - silenceFrames*frameSamples/2) * 2
	f := newRbFakeUpstream(t, []string{"首读数", "第一段", " 尾段"})
	ws := rbSession(t, f, rbStartMsg{Type: "start", Prompt: "词1 词2"})
	f.holdNext()
	speech := tonePCM(0.3, speechFrames*frameSamples)
	silence := silencePCM(silenceFrames * frameSamples)
	rbFeed512(t, ws, speech)
	f.waitPosts(t, 1) // round one parked on the held response
	f.releaseHold()   // it was a plain tick over the speech: no roll
	rbFeed512(t, ws, silence)
	f.waitPosts(t, 2) // the endpoint round: armed by the last append
	want := append(append([]byte{}, speech...), silence[:endpoint-len(speech)]...)
	if got := f.body(t, 1); string(got) != string(want) {
		t.Fatalf("endpoint cut = %d bytes, want the exact silence midpoint at %d bytes", len(got), len(want))
	}
	rbExpectFrame(t, ws, "partial", "首读数")
	rbExpectFrame(t, ws, "partial", "第一段")
	if p := f.prompts[0]; p != "词1 词2" {
		t.Errorf("prompt field = %q, want the start prompt forwarded", p)
	}
	// Release: the final batch carries only the post-endpoint remainder
	// (half of the 12800-sample quiet run = 12800 bytes of silence tail).
	sttSendJSON(t, ws, rbStopMsg{Type: "stop"})
	f.waitPosts(t, 3)
	if got := f.body(t, 2); string(got) != string(silence[12800:]) {
		t.Fatalf("final batch = %d bytes, want the %d-byte post-endpoint remainder", len(got), len(silence)-12800)
	}
	rbExpectDone(t, ws, "第一段尾段") // join strips the qwen leading space after a CJK tail
}

// TestSttRollingCapChunk: a hold with no endpoint must not grow the decode
// window without bound — at 20s the buffer chunks. Fallback (no quiet run):
// the whole cap is the segment. With a quiet run: the cut is its midpoint.
func TestSttRollingCapChunk(t *testing.T) {
	t.Run("fallback cuts at the cap boundary", func(t *testing.T) {
		f := newRbFakeUpstream(t, []string{"整窗", "续", "终"})
		ws := rbSession(t, f, rbStartMsg{Type: "start", PTT: true})
		cap20 := rbTone(20) // 320000 samples of pure tone: no quiet run anywhere
		sttSendBinaries(t, ws, [][]byte{cap20})
		f.waitPosts(t, 1)
		if got := f.body(t, 0); string(got) != string(cap20) {
			t.Fatalf("capped window = %d bytes, want the exact 20s cap (%d bytes)", len(got), len(cap20))
		}
		rbExpectFrame(t, ws, "partial", "整窗")
		one := rbTone(1)
		sttSendBinaries(t, ws, [][]byte{one})
		f.waitPosts(t, 2)
		if got := f.body(t, 1); string(got) != string(one) {
			t.Fatalf("post-cap tick = %d bytes, want only the rolled remainder (%d bytes)", len(got), len(one))
		}
		// The partial after a finalized segment is the accumulated text; the
		// tick reading itself stays display-only.
		rbExpectFrame(t, ws, "partial", "整窗续")
		sttSendJSON(t, ws, rbStopMsg{Type: "stop"})
		f.waitPosts(t, 3)
		// done = committed prefix + the final batch's own reading of the
		// remainder — it supersedes the tick reading, never queues behind it.
		rbExpectDone(t, ws, "整窗终")
	})
	t.Run("quiet-run midpoint wins over the boundary", func(t *testing.T) {
		f := newRbFakeUpstream(t, []string{"前段", "尾"})
		ws := rbSession(t, f, rbStartMsg{Type: "start"})
		pcm := append(rbSilence(19), rbTone(2)...) // 21s: cap triggers, 19s quiet run inside
		sttSendBinaries(t, ws, [][]byte{pcm})
		f.waitPosts(t, 1)
		// Midpoint of the chunk-aligned quiet run: the run ends at the last
		// 512-sample chunk fully inside the silence.
		runEnd := 19 * 16000 * 2 / 1024 * 1024
		cut := runEnd / 2
		if got := f.body(t, 0); string(got) != string(pcm[:cut]) {
			t.Fatalf("cap split = %d bytes, want the quiet-run midpoint at %d bytes", len(got), cut)
		}
		rbExpectFrame(t, ws, "partial", "前段")
		sttSendJSON(t, ws, rbStopMsg{Type: "stop"})
		f.waitPosts(t, 2)
		if got := f.body(t, 1); string(got) != string(pcm[cut:]) {
			t.Fatalf("final batch = %d bytes, want the %d-byte remainder", len(got), len(pcm)-cut)
		}
		rbExpectDone(t, ws, "前段尾")
	})
}

// TestSttRollingReleaseCancelsInflight: the final batch must not queue behind
// the in-flight decode — the release cancels it, and the final POST lands
// while the old response is still parked.
func TestSttRollingReleaseCancelsInflight(t *testing.T) {
	f := newRbFakeUpstream(t, []string{"被取消的读数", "终稿文本"})
	ws := rbSession(t, f, rbStartMsg{Type: "start"})
	f.holdNext()
	sttSendBinaries(t, ws, [][]byte{rbTone(1)})
	f.waitPosts(t, 1)
	two := append(rbTone(1), rbTone(1)...)
	sttSendBinaries(t, ws, [][]byte{rbTone(1)})
	sttSendJSON(t, ws, rbStopMsg{Type: "stop"})
	// The final batch POST arrives while the first response is still parked:
	// the in-flight round was cancelled, not waited on.
	f.waitPosts(t, 2)
	f.mu.Lock()
	stillHeld := f.held
	f.mu.Unlock()
	if !stillHeld {
		t.Fatal("hold was released before the final batch arrived — the release queued behind the in-flight decode")
	}
	if got := f.body(t, 1); string(got) != string(two) {
		t.Fatalf("final batch = %d bytes, want the full 2s buffer (%d bytes) — the aborted round must not roll", len(got), len(two))
	}
	f.releaseHold()
	if parts := rbExpectDone(t, ws, "终稿文本"); len(parts) != 0 {
		t.Fatalf("partials leaked past the cancelled round: %v", parts)
	}
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second)) // REAL-TIME
	if _, _, err := ws.ReadMessage(); err == nil {
		t.Error("socket still open after done")
	}
}

// syncLogBuffer is a bytes.Buffer safe against the session goroutines that
// slog uses as writers: the test reads the captured text while the server
// side may still be logging.
type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *syncLogBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *syncLogBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// TestSttRollingWarningLogged: the server's degradation announcement (a VAD
// the server cannot honor) lands in the log — silence there reads as health.
func TestSttRollingWarningLogged(t *testing.T) {
	var logBuf syncLogBuffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	f := newRbFakeUpstream(t, []string{"读数", "读数"})
	f.warning = "chunking_strategy server_vad requested, but no detection model is loaded"
	ws := rbSession(t, f, rbStartMsg{Type: "start"})
	sttSendBinaries(t, ws, [][]byte{rbTone(1)})
	rbExpectFrame(t, ws, "partial", "读数")
	sttSendJSON(t, ws, rbStopMsg{Type: "stop"})
	f.waitPosts(t, 2)
	rbExpectDone(t, ws, "读数")
	if !strings.Contains(logBuf.String(), "no detection model is loaded") {
		t.Fatalf("X-Speech-Warning never logged: %q", logBuf.String())
	}
}

// TestSttRolling5xxSkipsRound: a 503 neither kills the connection nor rolls
// the buffer — the next round retries with the full (bigger) window.
func TestSttRolling5xxSkipsRound(t *testing.T) {
	// POSTs one and two land while 503 is up (their texts are discarded);
	// three and four carry the recovered reading for the partial and done.
	f := newRbFakeUpstream(t, []string{"x", "x", "恢复后读数", "恢复后读数"})
	f.setStatus(http.StatusServiceUnavailable)
	ws := rbSession(t, f, rbStartMsg{Type: "start"})
	sttSendBinaries(t, ws, [][]byte{rbTone(1)})
	f.waitPosts(t, 1)
	one := rbTone(1)
	sttSendBinaries(t, ws, [][]byte{one})
	f.waitPosts(t, 2)
	two := append(append([]byte{}, one...), one...)
	if got := f.body(t, 1); string(got) != string(two) {
		t.Fatalf("retry window = %d bytes, want the un-rolled 2s buffer (%d bytes)", len(got), len(two))
	}
	f.setStatus(http.StatusOK)
	sttSendBinaries(t, ws, [][]byte{rbTone(1)})
	f.waitPosts(t, 3)
	rbExpectFrame(t, ws, "partial", "恢复后读数")
	sttSendJSON(t, ws, rbStopMsg{Type: "stop"})
	f.waitPosts(t, 4)
	rbExpectDone(t, ws, "恢复后读数")
}

// TestSttRollingSubSecondNoTick: the tick is audio-driven — a half-second
// feed never wakes the loop; crossing 1s does, with the whole accumulated
// buffer as the window.
func TestSttRollingSubSecondNoTick(t *testing.T) {
	f := newRbFakeUpstream(t, []string{"读数"})
	ws := rbSession(t, f, rbStartMsg{Type: "start"})
	sttSendBinaries(t, ws, [][]byte{rbTone(0.5)})
	// No wake token can exist below 1s of new audio — a POST here means the
	// trigger fired early, not that a slow machine lost a race.
	time.Sleep(300 * time.Millisecond) // REAL-TIME
	if n := f.postCount(t); n != 0 {
		t.Fatalf("POSTs after 0.5s of audio = %d, want 0 (the tick needs a full second)", n)
	}
	sttSendBinaries(t, ws, [][]byte{rbTone(0.6)})
	f.waitPosts(t, 1)
	want := append(append([]byte{}, rbTone(0.5)...), rbTone(0.6)...)
	if got := f.body(t, 0); string(got) != string(want) {
		t.Fatalf("tick window = %d bytes, want the whole 1.1s buffer (%d bytes)", len(got), len(want))
	}
	rbExpectFrame(t, ws, "partial", "读数")
}

// TestSttRollingRefusedTerminal: nothing listening upstream is permanent —
// the exact terminal closes the socket instead of skipping round after round
// against a server that will never answer.
func TestSttRollingRefusedTerminal(t *testing.T) {
	srv := httptest.NewServer(http.NewServeMux())
	dead := srv.URL + "/v1"
	srv.Close() // the port now refuses every dial
	s := newSttBridge(t, rbSettings(dead))
	ws := dialSttWS(t, s)
	sttSendJSON(t, ws, rbStartMsg{Type: "start", PTT: true})
	sttExpectReady(t, ws, "batch")
	sttSendBinaries(t, ws, [][]byte{rbTone(1)})
	log := sttReadUntilClose(t, ws)
	if len(log.errs) != 1 {
		t.Fatalf("errors = %v, want exactly one terminal", log.errs)
	}
	if !strings.HasPrefix(log.errs[0], "stt: transcription failed: ") || !strings.Contains(log.errs[0], "connection refused") {
		t.Fatalf("error = %q, want the transcription failure naming the refusal", log.errs[0])
	}
	if log.closeErr == nil {
		t.Error("socket not closed after the refusal terminal")
	}
}

// TestSttRolling404Terminal: a wrong model is permanent — the exact error
// terminal closes the socket and no further rounds fire.
func TestSttRolling404Terminal(t *testing.T) {
	f := newRbFakeUpstream(t, []string{"never"})
	f.setStatus(http.StatusNotFound)
	ws := rbSession(t, f, rbStartMsg{Type: "start"})
	sttSendBinaries(t, ws, [][]byte{rbTone(1)})
	log := sttReadUntilClose(t, ws)
	want := "stt: transcription failed: upstream HTTP 404"
	if len(log.errs) != 1 || log.errs[0] != want {
		t.Fatalf("errors = %v, want exactly [%s]", log.errs, want)
	}
	if log.closeErr == nil {
		t.Error("socket not closed after the 404 terminal")
	}
	time.Sleep(300 * time.Millisecond) // REAL-TIME: a post-terminal round would have landed
	if n := f.postCount(t); n != 1 {
		t.Errorf("POSTs after the terminal = %d, want 1 (the loop must stop)", n)
	}
}

// TestSttRolling400Terminal: a malformed request is permanent — the exact
// error terminal closes the socket and no further rounds fire.
func TestSttRolling400Terminal(t *testing.T) {
	f := newRbFakeUpstream(t, []string{"never"})
	f.setStatus(http.StatusBadRequest)
	ws := rbSession(t, f, rbStartMsg{Type: "start"})
	sttSendBinaries(t, ws, [][]byte{rbTone(1)})
	log := sttReadUntilClose(t, ws)
	want := "stt: transcription failed: upstream HTTP 400"
	if len(log.errs) != 1 || log.errs[0] != want {
		t.Fatalf("errors = %v, want exactly [%s]", log.errs, want)
	}
	if log.closeErr == nil {
		t.Error("socket not closed after the 400 terminal")
	}
	time.Sleep(300 * time.Millisecond) // REAL-TIME: a post-terminal round would have landed
	if n := f.postCount(t); n != 1 {
		t.Errorf("POSTs after the terminal = %d, want 1 (the loop must stop)", n)
	}
}

// TestSttRollingSilenceNoPartial: silent audio decodes to empty text — no
// partial frame is ever sent, and a release over pure silence resolves done ""
// through the final batch.
func TestSttRollingSilenceNoPartial(t *testing.T) {
	f := newRbFakeUpstream(t, []string{"", "", ""})
	ws := rbSession(t, f, rbStartMsg{Type: "start"})
	sttSendBinaries(t, ws, [][]byte{rbSilence(1)})
	f.waitPosts(t, 1)
	sttSendBinaries(t, ws, [][]byte{rbSilence(1)})
	f.waitPosts(t, 2)
	sttSendJSON(t, ws, rbStopMsg{Type: "stop"})
	f.waitPosts(t, 3)
	if parts := rbExpectDone(t, ws, ""); len(parts) != 0 {
		t.Fatalf("partials on a silent utterance: %v", parts)
	}
}

// TestSttRollingEmptyRelease: stop with zero audio resolves done "" locally —
// the upstream is never contacted.
func TestSttRollingEmptyRelease(t *testing.T) {
	f := newRbFakeUpstream(t, []string{"never"})
	ws := rbSession(t, f, rbStartMsg{Type: "start"})
	sttSendJSON(t, ws, rbStopMsg{Type: "stop"})
	rbExpectDone(t, ws, "")
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second)) // REAL-TIME
	if _, _, err := ws.ReadMessage(); err == nil {
		t.Error("socket still open after the local done")
	}
	time.Sleep(300 * time.Millisecond) // REAL-TIME: a wrong-path POST would have landed
	if n := f.postCount(t); n != 0 {
		t.Errorf("POSTs = %d, want 0 (empty release must not decode)", n)
	}
}

// TestSttRollingTeardownSilent: a mid-decode client disconnect cancels the
// round without any terminal — an active close is not an upstream failure.
func TestSttRollingTeardownSilent(t *testing.T) {
	h := installSttTerminalHook(t)
	f := newRbFakeUpstream(t, []string{"never"})
	ws := rbSession(t, f, rbStartMsg{Type: "start"})
	f.holdNext()
	sttSendBinaries(t, ws, [][]byte{rbTone(1)})
	f.waitPosts(t, 1)
	_ = ws.Close()
	f.releaseHold()                    // unblock the handler regardless of the cancel race
	time.Sleep(300 * time.Millisecond) // REAL-TIME: a wrong terminal would have landed
	if n := h.count(); n != 0 {
		t.Fatalf("teardown delivered %d terminal(s), want 0", n)
	}
}

// TestRbSplitPoint pins the cap-chunk split: only quiet runs of at least 20ms
// are eligible (a 10ms gap is a plosive, not a pause), the last qualifying
// run's midpoint wins, and a window without any qualifying run falls back to
// the window end.
func TestRbSplitPoint(t *testing.T) {
	// Tone 1s + a 160-sample (10ms) gap + quiet to exactly chunk 96 + tone:
	// the 10ms gap lands inside the mixed chunk 31 (speech), the eligible run
	// is chunks 32..95, and the cut is its midpoint.
	pcm := append(append(rbTone(1), silencePCM(160/2)...), silencePCM((96*512 - 16000 - 80))...)
	pcm = append(pcm, rbTone(1)...)
	want := (96*512 - (96*512-16384)/2) * 2
	if got := rbSplitPoint(pcm); got != want {
		t.Fatalf("split = %d, want %d (the ≥20ms run midpoint, past the 10ms gap)", got, want)
	}
	// Only a 10ms gap: no qualifying run — fall back to the window end.
	short := append(rbTone(1), silencePCM(160/2)...)
	short = append(short, rbTone(1)...)
	if got := rbSplitPoint(short); got != len(short) {
		t.Fatalf("split = %d, want %d (window end: no run reached 20ms)", got, len(short))
	}
	// Fully silent window: the run midpoint is the window middle.
	all := rbSilence(2)
	if got := rbSplitPoint(all); got != len(all)/2 {
		t.Fatalf("split = %d, want %d (midpoint of the only run)", got, len(all)/2)
	}
}

// TestRbJoinText pins the segment-join rules shared with the frontend's
// joinSttText.
func TestRbJoinText(t *testing.T) {
	cases := []struct{ prev, next, want string }{
		{"", "尾", "尾"},
		{"首", "", "首"},
		{"第一段", " 尾段", "第一段尾段"},   // qwen leading space after a CJK tail: stripped
		{"abc", "def", "abc def"}, // ASCII word boundary: one space
		{"你好。", "世界", "你好。世界"},    // CJK punctuation tail, no leading space: verbatim
		{"abc", " 你好", "abc 你好"},  // space kept when the boundary is not CJK-adjacent
	}
	for _, c := range cases {
		if got := rbJoinText(c.prev, c.next); got != c.want {
			t.Errorf("rbJoinText(%q, %q) = %q, want %q", c.prev, c.next, got, c.want)
		}
	}
}

// TestRbTransportPins: the 5s POST timeout is the half-open protection for
// the release path — retuning it silently would hang done behind a dead
// upstream.
func TestRbTransportPins(t *testing.T) {
	if rbClient.Timeout != rbPostTimeout {
		t.Errorf("rbClient.Timeout = %v, want the %v constant", rbClient.Timeout, rbPostTimeout)
	}
	if rbPostTimeout != 5*time.Second {
		t.Errorf("rbPostTimeout = %v, want 5s", rbPostTimeout)
	}
}
