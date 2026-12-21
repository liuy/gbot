package wui

// Arion-style rolling batch STT (the speechcpp engine): audio buffers up on
// the readLoop while a single decode loop keeps re-reading the unconsumed
// window and posting it as WAV to /audio/transcriptions. Rolling — not
// streaming — is what fixes the CPU-slow-server failure mode of the realtime
// client: a batch decode returns the whole window text at once, so partials
// advance in window-sized steps instead of a trickle of prefix deltas.
//
// Trigger and split rules follow the Arion recognizer: every 1s of new audio
// wakes the loop (a 1-cap channel merges bursts), an energy endpoint (800ms
// below the speech RMS after speech) finalizes a segment at the silence
// midpoint, and a 20s cap bounds a windowless hold by chunking the first
// segment at a quiet midpoint.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/liuy/gbot/pkg/audio/stt"
)

const (
	rbSampleRate = 16000
	// Speech threshold on the [-1,1] RMS scale (Arion -42dBFS).
	rbSpeechRMS = 0.008
	// Endpoint: this many samples (800ms) of consecutive quiet after speech
	// finalize a segment at the silence midpoint.
	rbEndpointQuiet = rbSampleRate * 4 / 5
	// A quiet run shorter than this (20ms) is a plosive gap, not a pause: it
	// never arms the endpoint and never becomes a cap split point.
	rbMinQuietSamples = rbSampleRate / 50
	// Tick: one wake per this much new audio (1s).
	rbTickSamples = rbSampleRate
	// Decode-window cap (20s): a hold with no endpoints must not grow the
	// per-round decode cost without bound.
	rbCapSamples = 20 * rbSampleRate
)

// rbPostTimeout bounds each upstream POST — a stalled decode must not park
// the loop (and with it every later partial and the release path) forever.
const rbPostTimeout = 5 * time.Second

// rbClient is the decode POST client. Package-level as a transport pin: the
// 5s timeout is the half-open protection for the release path.
var rbClient = &http.Client{Timeout: rbPostTimeout}

// sttRolling holds one utterance's rolling-batch state. buf is the audio not
// yet rolled away; every field is guarded by mu because the readLoop
// (rbAppend/rbFinalize) and the decode loop (rbRound) interleave.
type sttRolling struct {
	mu sync.Mutex

	buf          []byte // unconsumed 16k s16le PCM
	newSamples   int    // audio appended since the last round started (tick debt)
	quietSamples int    // trailing quiet run inside buf, in samples
	speechSeen   bool   // speech occurred since the last roll (endpoint arming)
	endpointAt   int    // byte offset of the pending endpoint cut; -1 = none
	finalText    string // transcripts of already-rolled segments
	finalizing   bool   // release seen: the loop drains to the final batch

	wake        chan struct{}      // cap 1: trigger bursts merge into one round
	cancelRound context.CancelFunc // aborts the in-flight decode POST
}

func newSttRolling() *sttRolling {
	return &sttRolling{wake: make(chan struct{}, 1), endpointAt: -1}
}

// startRolling flips the connection into the rolling engine. There is no dial
// step — the first POST happens on the first trigger — so unlike the realtime
// client this cannot fail before ready.
func startRolling(c *sttConn) {
	c.rb = newSttRolling()
	c.sendJSON(struct {
		Type string `json:"type"`
		Mode string `json:"mode"`
	}{Type: "ready", Mode: "batch"})
	go c.rbLoop()
}

// rbAppend buffers one PCM frame and fires the triggers: 1s tick, energy
// endpoint, 20s cap. Runs on readLoop.
func (c *sttConn) rbAppend(pcm []byte) {
	rb := c.rb
	n := len(pcm) / 2
	rms := frameRMS(pcm)
	rb.mu.Lock()
	rb.buf = append(rb.buf, pcm...)
	rb.newSamples += n
	if rms >= rbSpeechRMS {
		rb.speechSeen = true
		rb.quietSamples = 0
	} else {
		rb.quietSamples += n
		if rb.speechSeen && rb.endpointAt < 0 && rb.quietSamples >= rbEndpointQuiet {
			// Endpoint = midpoint of the silence run: the cut keeps half the
			// pause as the segment tail.
			rb.endpointAt = (len(rb.buf)/2 - rb.quietSamples/2) * 2
		}
	}
	if rb.newSamples >= rbTickSamples || rb.endpointAt >= 0 || len(rb.buf) >= rbCapSamples*2 {
		select {
		case rb.wake <- struct{}{}:
		default:
		}
	}
	rb.mu.Unlock()
}

// rbFinalize is the release path: kill the in-flight decode (its result would
// only delay done behind a full model pass), then wake the loop to post the
// whole remaining buffer. The loop runs that final POST only after the
// aborted round returned — the serialization that keeps the upstream from
// queueing two decodes back to back. Runs on readLoop.
func (c *sttConn) rbFinalize() {
	rb := c.rb
	rb.mu.Lock()
	rb.finalizing = true
	if rb.cancelRound != nil {
		rb.cancelRound()
	}
	rb.mu.Unlock()
	select {
	case rb.wake <- struct{}{}:
	default:
	}
}

// rbLoop drains trigger wakes into decode rounds until the utterance ends.
func (c *sttConn) rbLoop() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.rb.wake:
		}
		if !c.rbRound() {
			return
		}
	}
}

// rbRound runs one decode. False return ends the loop (terminal sent, or the
// connection is tearing down).
func (c *sttConn) rbRound() bool {
	rb := c.rb
	rb.mu.Lock()
	if rb.finalizing {
		rb.mu.Unlock()
		c.rbFinalBatch()
		return false
	}
	rb.newSamples = 0 // tick debt paid at round start: ≤1 wake per second of new audio
	cut, final := rb.cutLocked()
	seg := make([]byte, cut)
	copy(seg, rb.buf[:cut])
	roundCtx, cancel := context.WithCancel(c.ctx)
	rb.cancelRound = cancel
	rb.mu.Unlock()

	text, status, err := c.rbPost(roundCtx, seg)
	// Classify the cancellation BEFORE tearing the round down: cancel() below
	// would blur "aborted mid-flight" (release/teardown took over) into every
	// completed failure.
	cancelled := roundCtx.Err() != nil
	rb.mu.Lock()
	rb.cancelRound = nil
	rb.mu.Unlock()
	cancel()
	if err != nil {
		if cancelled {
			// Cancelled: the release path took over (its wake token runs the
			// final batch next) or the conn is tearing down — stay silent.
			return c.ctx.Err() == nil
		}
		if status == http.StatusNotFound || status == http.StatusBadRequest ||
			errors.Is(err, syscall.ECONNREFUSED) {
			// Wrong model / malformed request / nothing listening: every retry
			// fails the same way — fail fast rather than skip against a dead
			// upstream until release.
			slog.Warn("stt: upstream fail-fast", "status", status, "err", err.Error())
			c.failConn("stt: transcription failed: " + err.Error())
			return false
		}
		// 5xx / timeout / refused: skip the round, the next wake retries with
		// a bigger window. Nothing rolled, so no audio is lost.
		slog.Warn("stt: round skipped, will retry", "status", status, "err", err.Error(), "audioMs", len(seg)/32)
		return true
	}

	rb.mu.Lock()
	if final {
		rb.finalText = rbJoinText(rb.finalText, text)
		text = rb.finalText
		rb.rollLocked(cut)
	} else {
		// A tick window is read in place: the partial carries the committed
		// prefix plus the fresh window reading, never the window alone.
		text = rbJoinText(rb.finalText, text)
	}
	rb.mu.Unlock()
	if text != "" {
		c.sendJSON(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{Type: "partial", Text: text})
	}
	return true
}

// cutLocked picks the decode range for the next round. Endpoint cuts and cap
// cuts are final (the buffer rolls past them after the decode); a plain tick
// re-reads the whole unconsumed window in place.
func (rb *sttRolling) cutLocked() (cut int, final bool) {
	if rb.endpointAt >= 0 {
		return rb.endpointAt, true
	}
	if len(rb.buf) >= rbCapSamples*2 {
		return rbSplitPoint(rb.buf[:rbCapSamples*2]), true
	}
	return len(rb.buf), false
}

// rollLocked consumes a final cut: the buffer and the endpoint state rebase
// into the remaining domain, so the next endpoint needs fresh speech.
func (rb *sttRolling) rollLocked(cut int) {
	// total is the pre-cut buffer length: the cut landed inside the trailing
	// quiet run exactly when the tail past the cut is shorter than the quiet
	// run itself.
	total := len(rb.buf)
	rb.buf = rb.buf[cut:]
	if cut >= total-rb.quietSamples*2 {
		// The cut landed inside the trailing quiet run — what remains of the
		// buffer is its tail.
		rb.quietSamples = len(rb.buf) / 2
	}
	rb.speechSeen = false
	rb.endpointAt = -1
}

// rbSplitPoint picks the cap-chunk cut: the midpoint of the last quiet run
// that reached the 20ms floor inside the window, or the window end when the
// speech never dips (a mid-word cut still bounds the decode cost).
func rbSplitPoint(win []byte) int {
	const frameBytes = 512 * 2
	best := len(win)
	quiet := 0
	for off := 0; off < len(win); off += frameBytes {
		end := off + frameBytes
		if end > len(win) {
			end = len(win)
		}
		if frameRMS(win[off:end]) < rbSpeechRMS {
			quiet += (end - off) / 2
			if quiet >= rbMinQuietSamples {
				best = (end/2 - quiet/2) * 2
			}
		} else {
			quiet = 0
		}
	}
	return best
}

// rbFinalBatch posts the whole remaining buffer (everything the endpoints and
// caps never rolled away) and sends done with the joined text. Runs on the
// loop goroutine right after the in-flight round aborted, so the final decode
// never queues behind a cancelled one.
func (c *sttConn) rbFinalBatch() {
	rb := c.rb
	rb.mu.Lock()
	seg := make([]byte, len(rb.buf))
	copy(seg, rb.buf)
	rb.buf = nil
	text := rb.finalText
	rb.mu.Unlock()
	if len(seg) > 0 {
		final, _, err := c.rbPost(c.ctx, seg)
		if err != nil {
			if c.ctx.Err() == nil {
				slog.Warn("stt: final failed", "err", err.Error(), "audioMs", len(seg)/32)
				c.failConn("stt: transcription failed: " + err.Error())
			}
			return
		}
		text = rbJoinText(text, final)
	}
	c.terminalSend("done", text, sttMustJSON(struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{Type: "done", Text: text}))
}

// rbPost uploads one chunk as WAV to {base}/audio/transcriptions. Non-2xx
// responses return the extracted upstream message with the status so the
// caller can split retryable (5xx) from permanent (404/400) failures.
func (c *sttConn) rbPost(ctx context.Context, pcm []byte) (text string, status int, err error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="file"; filename="audio.wav"`)
	h.Set("Content-Type", "audio/wav")
	fw, err := mw.CreatePart(h)
	if err != nil {
		return "", 0, err
	}
	if _, err = fw.Write(stt.EncodeWavPCM16(pcm, rbSampleRate, 1)); err != nil {
		return "", 0, err
	}
	// model: the settings default resolves empty for "auto" (the backend
	// answers with whatever it has mounted), and a mounted-model name
	// otherwise — an empty form field is what makes the single mounted
	// model the unambiguous target.
	if c.model != "" {
		if err = mw.WriteField("model", c.model); err != nil {
			return "", 0, err
		}
	}
	// No chunking_strategy: VAD is the server's capability, not this
	// client's choice — a server that holds the detection model segments by
	// it (its own default), one that does not transcribes the whole file.
	// The old hard-coded server_vad turned the second case into a 400.
	if c.prompt != "" {
		if err = mw.WriteField("prompt", c.prompt); err != nil {
			return "", 0, err
		}
	}
	if err = mw.Close(); err != nil {
		return "", 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+"/audio/transcriptions", &body)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := rbClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", resp.StatusCode, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, errors.New(sttUpstreamError(resp.StatusCode, data))
	}
	// The server transcribed the whole file where the client asked for VAD
	// regions it cannot honor; say so once, or the silence reads as health.
	if w := resp.Header.Get("X-Speech-Warning"); w != "" {
		slog.Warn("stt: server degraded the transcription", "warning", w)
	}
	var parsed struct {
		Text string `json:"text"`
	}
	if err = json.Unmarshal(data, &parsed); err != nil {
		return "", resp.StatusCode, err
	}
	return parsed.Text, resp.StatusCode, nil
}

// rbJoinText merges one more segment transcript into the rolling text with
// the same two rules as the frontend joinSttText (stt.ts): qwen emits a
// leading space before CJK continuations — strip it; an ASCII word boundary
// gets exactly one space.
func rbJoinText(prev, next string) string {
	if prev == "" {
		return next
	}
	if next == "" {
		return prev
	}
	if cjkTail(prev) && strings.HasPrefix(next, " ") {
		return prev + strings.TrimLeft(next, " ")
	}
	if wordByte(prev[len(prev)-1]) && wordByte(next[0]) {
		return prev + " " + next
	}
	return prev + next
}

func wordByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

// cjkTail mirrors stt.ts CJK_TAIL: ideographs, CJK punctuation, fullwidth
// forms.
func cjkTail(s string) bool {
	r, _ := utf8.DecodeLastRuneInString(s)
	return r >= 0x4e00 && r <= 0x9fff || r >= 0x3000 && r <= 0x303f || r >= 0xff00 && r <= 0xffef
}
