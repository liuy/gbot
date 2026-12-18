package wui

// /ws/stt bridge integration tests: every utterance runs the rolling-batch
// engine (the only STT engine), so the fake upstream is a plain
// /v1/audio/transcriptions endpoint answering the canned transcript. The
// hook-using tests (sttTerminalSendHook) must NOT call t.Parallel: they swap
// package-level seams, and sequential tests never overlap each other.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/liuy/gbot/pkg/config"
	"github.com/liuy/gbot/pkg/hub"
	"github.com/liuy/gbot/pkg/llm"
)

// --- fake upstream ---------------------------------------------------------

// sttFakeUpstream answers every /v1/audio/transcriptions POST with the canned
// transcript (or batchStatus when set) and records the multipart fields for
// the contract pins. The last POST of an utterance is the rolling engine's
// final batch, so the recorded file is the utterance's exact PCM window.
type sttFakeUpstream struct {
	t   *testing.T
	srv *httptest.Server

	mu          sync.Mutex
	batchStatus int
	multiModel  string
	multiPrompt string
	multiFile   []byte
}

func newSttFakeUpstream(t *testing.T) *sttFakeUpstream {
	t.Helper()
	f := &sttFakeUpstream{t: t}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/audio/transcriptions", f.handleBatch)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *sttFakeUpstream) handleBatch(w http.ResponseWriter, r *http.Request) {
	mr, err := r.MultipartReader()
	if err != nil {
		f.t.Errorf("batch request not multipart: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var file []byte
	form := map[string]string{}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			// rbFinalize cancels the in-flight round's POST, aborting its
			// upload mid-body — the vanished reader is the release path
			// working, not a protocol failure.
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return
			}
			f.t.Errorf("batch multipart part: %v", err)
			return
		}
		if part.FormName() == "file" {
			file, _ = io.ReadAll(part)
			continue
		}
		b, _ := io.ReadAll(part)
		form[part.FormName()] = string(b)
	}
	f.mu.Lock()
	f.multiModel = form["model"]
	f.multiPrompt = form["prompt"]
	f.multiFile = file
	status := f.batchStatus
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if status != 0 {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"message":"batch boom"}}`))
		return
	}
	_, _ = w.Write([]byte(`{"text":"你好","timing":{"ttft_ms":50}}`))
}

func (f *sttFakeUpstream) got(t *testing.T) (multiModel, multiPrompt string, multiFile []byte) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.multiModel, f.multiPrompt, f.multiFile
}

// --- bridge + client helpers ---------------------------------------------

// sttSettings builds a settings.json with one audio provider and stt.default.
// key == "" omits the keys array (keyless probe/write).
func sttSettings(upstreamURL, key, def string) string {
	keys := ""
	if key != "" {
		keys = fmt.Sprintf(`"keys":[%q],`, key)
	}
	return fmt.Sprintf(`{"providers":[{"name":"audiocpp","url":%q,"type":"audio",%s"models":{"stt-stream":{},"stt":{}}}],"stt":{"default":%q}}`,
		upstreamURL, keys, def)
}

// newSttBridge seeds an isolated HOME with the settings and mounts /ws/stt.
func newSttBridge(t *testing.T, settings string) *httptest.Server {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir()) // keep any project-local .gbot/settings.json out
	if err := os.MkdirAll(filepath.Join(home, ".gbot"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".gbot", "settings.json"), []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	RegisterSTTRoutes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func dialSttWS(t *testing.T, srv *httptest.Server) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/stt", nil)
	if err != nil {
		t.Fatalf("dial /ws/stt: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func sttSendJSON(t *testing.T, c *websocket.Conn, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.WriteMessage(websocket.TextMessage, b); err != nil {
		t.Fatalf("send %s: %v", b, err)
	}
}

func sttSendBinaries(t *testing.T, c *websocket.Conn, blocks [][]byte) {
	t.Helper()
	for i, b := range blocks {
		if err := c.WriteMessage(websocket.BinaryMessage, b); err != nil {
			t.Fatalf("send binary block %d: %v", i, err)
		}
	}
}

func sttSendFrames(t *testing.T, c *websocket.Conn, pcm []byte) {
	t.Helper()
	sttSendBinaries(t, c, framesOf(pcm))
}

type sttReady struct {
	Type string `json:"type"`
	Mode string `json:"mode"`
}

func sttExpectReady(t *testing.T, c *websocket.Conn, wantMode string) {
	t.Helper()
	var r sttReady
	if err := json.Unmarshal(readWSMessage(t, c), &r); err != nil {
		t.Fatalf("ready frame: %v", err)
	}
	if r.Type != "ready" || r.Mode != wantMode {
		t.Fatalf("ready = %+v, want {ready %s}", r, wantMode)
	}
}

// sttClientLog is everything the client observed until the WS closed.
type sttClientLog struct {
	deltas   []string
	partials []string
	done     string
	errs     []string
	others   []string
	closeErr error
}

func sttReadUntilClose(t *testing.T, c *websocket.Conn) sttClientLog {
	t.Helper()
	var log sttClientLog
	for {
		_ = c.SetReadDeadline(time.Now().Add(30 * time.Second)) // REAL-TIME
		_, data, err := c.ReadMessage()
		if err != nil {
			log.closeErr = err
			return log
		}
		var m struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &m) != nil {
			log.others = append(log.others, string(data))
			continue
		}
		switch m.Type {
		case "delta":
			log.deltas = append(log.deltas, m.Text)
		case "partial":
			log.partials = append(log.partials, m.Text)
		case "done":
			log.done = m.Text
		case "error":
			log.errs = append(log.errs, m.Message)
		default:
			log.others = append(log.others, string(data))
		}
	}
}

// --- hook installers ------------------------------------------------------

type sttHookCounter struct {
	mu    sync.Mutex
	kinds []string
	msgs  []string
}

func (h *sttHookCounter) record(kind, msg string) {
	h.mu.Lock()
	h.kinds = append(h.kinds, kind)
	h.msgs = append(h.msgs, msg)
	h.mu.Unlock()
}

func (h *sttHookCounter) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.kinds)
}

func (h *sttHookCounter) countKind(kind string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, k := range h.kinds {
		if k == kind {
			n++
		}
	}
	return n
}

func installSttTerminalHook(t *testing.T) *sttHookCounter {
	t.Helper()
	h := &sttHookCounter{}
	old := sttTerminalSendHook
	sttTerminalSendHook = h.record
	t.Cleanup(func() { sttTerminalSendHook = old })
	return h
}

// --- core flow tests ------------------------------------------------------

// Core integration: WS → rolling engine → endpointing (epd) → final batch →
// done → close. Pure silence auto-closes at frame 63 (2.016s ≥ 2.0s); the two
// extra frames arrive after finalizing and must be dropped — the final-batch
// byte pin catches both the endpointing frame count and the drop.
func TestSttWS_SilenceAutoCloses(t *testing.T) {
	f := newSttFakeUpstream(t)
	srv := newSttBridge(t, sttSettings(f.srv.URL+"/v1", "", "audiocpp/stt"))
	ws := dialSttWS(t, srv)
	sttSendJSON(t, ws, map[string]any{"type": "start"})
	sttExpectReady(t, ws, "batch")

	sttSendFrames(t, ws, silencePCM(65*epdFrameSamples))

	log := sttReadUntilClose(t, ws)
	if log.done != "你好" {
		t.Fatalf("done = %q; errors = %q", log.done, log.errs)
	}
	if len(log.errs) != 0 {
		t.Errorf("errors = %q, want none", log.errs)
	}
	if !websocket.IsCloseError(log.closeErr, websocket.CloseNormalClosure) {
		t.Errorf("close error = %v, want normal closure after done", log.closeErr)
	}
	_, _, file := f.got(t)
	if len(file) != 44+63*1024 {
		t.Fatalf("final batch = %d bytes, want %d (63 frames; frames 64+ dropped after endpointing)", len(file), 44+63*1024)
	}
	if !bytes.Equal(file[44:], silencePCM(63*epdFrameSamples)) {
		t.Error("final batch payload differs from the forwarded frames")
	}
}

// epd auto-closes at the 63rd silence frame; a manual stop arriving right
// after is ignored (finalizing), and exactly one done traverses the unified
// terminal exit. Pure silence keeps the rolling engine's own endpoint from
// arming (speechSeen=false), so the final batch is exactly the frames up to
// the endpointing one — frames 64+ and the stop are both no-ops.
func TestSttWS_StopAfterAutoStopIgnored(t *testing.T) {
	f := newSttFakeUpstream(t)
	hook := installSttTerminalHook(t)

	srv := newSttBridge(t, sttSettings(f.srv.URL+"/v1", "", "audiocpp/stt"))
	ws := dialSttWS(t, srv)
	sttSendJSON(t, ws, map[string]any{"type": "start"})
	sttExpectReady(t, ws, "batch")

	sttSendFrames(t, ws, silencePCM(65*epdFrameSamples))
	sttSendJSON(t, ws, map[string]any{"type": "stop"})

	log := sttReadUntilClose(t, ws)
	if len(log.errs) != 0 {
		t.Errorf("errors = %q, want none (stop after auto-stop is silently ignored)", log.errs)
	}
	if log.done != "你好" {
		t.Errorf("done = %q, want 你好", log.done)
	}
	if !websocket.IsCloseError(log.closeErr, websocket.CloseNormalClosure) {
		t.Errorf("close error = %v, want normal closure (a double-finalize would close abnormally)", log.closeErr)
	}
	if hook.countKind("done") != 1 {
		t.Errorf("terminal hook done count = %d, want exactly 1 (done must traverse the unified exit)", hook.countKind("done"))
	}
	if hook.count() != 1 {
		t.Errorf("terminal hook total count = %d, want 1 (the ignored stop must not produce a second terminal)", hook.count())
	}
	_, _, file := f.got(t)
	if len(file) != 44+63*1024 {
		t.Fatalf("final batch = %d bytes, want %d (63 frames; frames 64+ dropped after endpointing)", len(file), 44+63*1024)
	}
	if !bytes.Equal(file[44:], silencePCM(63*epdFrameSamples)) {
		t.Error("final batch payload differs from the frames up to the endpointing frame")
	}
}

// start while an utterance is in progress: non-terminal refusal, connection
// and utterance survive (stop still finalizes).
func TestSttWS_StartWhileActive(t *testing.T) {
	f := newSttFakeUpstream(t)
	srv := newSttBridge(t, sttSettings(f.srv.URL+"/v1", "", "audiocpp/stt"))
	ws := dialSttWS(t, srv)
	sttSendJSON(t, ws, map[string]any{"type": "start"})
	sttExpectReady(t, ws, "batch")

	sttSendJSON(t, ws, map[string]any{"type": "start"})
	var second struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(readWSMessage(t, ws), &second); err != nil {
		t.Fatalf("second start reply: %v", err)
	}
	if second.Type != "error" || !strings.Contains(second.Message, "in progress") {
		t.Fatalf("second start reply = %+v, want error 'utterance in progress'", second)
	}

	// Non-terminal: the utterance still finalizes through stop.
	sttSendFrames(t, ws, speechPCM(2*epdFrameSamples))
	sttSendJSON(t, ws, map[string]any{"type": "stop"})
	log := sttReadUntilClose(t, ws)
	if log.done != "你好" {
		t.Errorf("done = %q, want 你好 (refusal must not kill the utterance); errs = %q", log.done, log.errs)
	}
	if len(log.errs) != 0 {
		t.Errorf("errors = %q, want none", log.errs)
	}
}

// Frames that arrive before any start must vanish silently — no crash; the
// connection still accepts a start afterwards, and the pre-start frames must
// not ride into the final transcription.
func TestSttWS_FramesBeforeStartDropped(t *testing.T) {
	f := newSttFakeUpstream(t)
	srv := newSttBridge(t, sttSettings(f.srv.URL+"/v1", "", "audiocpp/stt"))
	ws := dialSttWS(t, srv)
	sttSendBinaries(t, ws, framesOf(silencePCM(4*epdFrameSamples)))

	sttSendJSON(t, ws, map[string]any{"type": "start", "prompt": "gbot"})
	sttExpectReady(t, ws, "batch")
	sttSendFrames(t, ws, speechPCM(2*epdFrameSamples))
	sttSendJSON(t, ws, map[string]any{"type": "stop"})
	log := sttReadUntilClose(t, ws)
	if log.done != "你好" {
		t.Fatalf("done = %q; errors = %q", log.done, log.errs)
	}
	if len(log.errs) != 0 {
		t.Fatalf("errors = %q, want none (pre-start frames are drops, not failures)", log.errs)
	}
	model, prompt, file := f.got(t)
	if model != "stt" {
		t.Errorf("multipart model = %q, want stt", model)
	}
	if prompt != "gbot" {
		t.Errorf("multipart prompt = %q, want gbot", prompt)
	}
	// 2 frames of speech + nothing else — the 4 pre-start frames must not
	// ride along (44-byte WAV header + 2048 PCM).
	if len(file) != 44+2*1024 {
		t.Errorf("final batch = %d bytes, want %d (pre-start frames leaked into the buffer)", len(file), 44+2*1024)
	}
}

// A malformed text frame is dropped, not fatal: the read loop keeps serving
// the same connection (text-frame mirror of FramesBeforeStartDropped).
func TestSttWS_MalformedJSONFrameDropped(t *testing.T) {
	f := newSttFakeUpstream(t)
	srv := newSttBridge(t, sttSettings(f.srv.URL+"/v1", "", "audiocpp/stt"))
	ws := dialSttWS(t, srv)
	if err := ws.WriteMessage(websocket.TextMessage, []byte("{not json")); err != nil {
		t.Fatalf("send malformed frame: %v", err)
	}

	sttSendJSON(t, ws, map[string]any{"type": "start"})
	sttExpectReady(t, ws, "batch")
	sttSendFrames(t, ws, speechPCM(2*epdFrameSamples))
	sttSendJSON(t, ws, map[string]any{"type": "stop"})
	log := sttReadUntilClose(t, ws)
	if len(log.errs) != 0 {
		t.Fatalf("errors = %q, want none (malformed frames are drops)", log.errs)
	}
	if log.done != "你好" {
		t.Fatal("no done — connection must stay usable after a malformed frame")
	}
	_, _, file := f.got(t)
	if len(file) != 44+2*1024 {
		t.Errorf("final batch = %d bytes, want %d", len(file), 44+2*1024)
	}
}

// start failures surface as terminal error frames with the cause in the
// message: missing stt.default and unreadable settings.json.
func TestSttWS_StartResolveFailures(t *testing.T) {
	f := newSttFakeUpstream(t)
	srv := newSttBridge(t, `{"providers":[{"name":"audiocpp","url":`+fmt.Sprintf("%q", f.srv.URL+"/v1")+`,"type":"audio","models":{"stt-stream":{}}}]}`)
	ws := dialSttWS(t, srv)
	sttSendJSON(t, ws, map[string]any{"type": "start"})
	log := sttReadUntilClose(t, ws)
	if len(log.errs) != 1 || !strings.Contains(log.errs[0], "no default configured") {
		t.Fatalf("errors = %q, want the missing-default message", log.errs)
	}
}

func TestSttWS_StartConfigLoadFailure(t *testing.T) {
	srv := newSttBridge(t, `{not json`)
	ws := dialSttWS(t, srv)
	sttSendJSON(t, ws, map[string]any{"type": "start"})
	log := sttReadUntilClose(t, ws)
	if len(log.errs) != 1 || !strings.Contains(log.errs[0], "config load failed") {
		t.Fatalf("errors = %q, want a config-load failure message", log.errs)
	}
}

// An oversized single frame (above the WS read limit) kills the connection:
// gorilla refuses the frame and the bridge stops reading.
func TestSttWS_GiantFrameDisconnects(t *testing.T) {
	f := newSttFakeUpstream(t)
	srv := newSttBridge(t, sttSettings(f.srv.URL+"/v1", "", "audiocpp/stt"))
	ws := dialSttWS(t, srv)
	sttSendJSON(t, ws, map[string]any{"type": "start"})
	sttExpectReady(t, ws, "batch")

	// Above the WS read limit: gorilla refuses the frame and the bridge
	// stops reading — the client write is parked in its socket until
	// the close propagates, so it must not run on the test goroutine.
	go func() {
		_ = ws.WriteMessage(websocket.BinaryMessage, make([]byte, sttReadLimit+1))
	}()
	_ = ws.SetReadDeadline(time.Now().Add(30 * time.Second)) // REAL-TIME
	if _, _, err := ws.ReadMessage(); err == nil {
		t.Fatal("connection should be dead after an oversized frame")
	}
}

// The upgrader accepts any Origin (same-origin deployment posture, same as
// the chat/VNC upgraders); gorilla's default would 403 a foreign Origin.
func TestSttWS_AcceptsForeignOrigin(t *testing.T) {
	f := newSttFakeUpstream(t)
	srv := newSttBridge(t, sttSettings(f.srv.URL+"/v1", "", "audiocpp/stt"))
	hdr := http.Header{}
	hdr.Set("Origin", "http://foreign.example")
	ws, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/stt", hdr)
	if err != nil {
		t.Fatalf("dial with foreign Origin: %v (status %v)", err, respStatus(resp))
	}
	defer ws.Close()
	sttSendJSON(t, ws, map[string]any{"type": "start"})
	sttExpectReady(t, ws, "batch")
}

func respStatus(resp *http.Response) any {
	if resp == nil {
		return "nil"
	}
	return resp.StatusCode
}

// A plain GET without upgrade headers is refused by the upgrader itself
// (gorilla writes the 400); the handler must return, never enter the WS
// loop with a nil conn.
func TestSttWS_PlainGetRejected(t *testing.T) {
	srv := newSttBridge(t, sttSettings("http://127.0.0.1:1/v1", "", "audiocpp/stt"))
	resp, err := http.Get(srv.URL + "/ws/stt")
	if err != nil {
		t.Fatalf("plain GET: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read refusal body: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
	if string(body) != "Bad Request\n" {
		t.Errorf("body = %q, want gorilla's handshake refusal", body)
	}
}

// sttUpstreamError shapes: nested error.message, flat message, and the
// status-line fallback for empty or malformed bodies.
func TestSttUpstreamError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"nested error message", 400, `{"error":{"message":"boom"}}`, "boom"},
		{"flat message", 401, `{"message":"insufficient quota"}`, "insufficient quota"},
		{"empty fields fall to status line", 500, `{}`, "upstream HTTP 500"},
		{"malformed body falls to status line", 502, "{not json", "upstream HTTP 502"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sttUpstreamError(tc.status, []byte(tc.body)); got != tc.want {
				t.Errorf("sttUpstreamError(%d, %s) = %q, want %q", tc.status, tc.body, got, tc.want)
			}
		})
	}
}

// --- settings-layer tests -------------------------------------------------

const sttSettingsFixture = `{
  "model": {"default": "zhipu/glm-5.3"},
  "providers": [
    {"name": "zhipu", "url": "https://open.bigmodel.cn/api/paas/v4", "keys": ["k"], "models": {"glm-5.3": {}}},
    {"name": "audiocpp", "url": "http://127.0.0.1:8082/v1", "type": "audio", "models": {"stt-stream": {}, "stt": {}}}
  ],
  "stt": {"default": "audiocpp/stt-stream"}
}`

func TestSttDefaultPut(t *testing.T) {
	srv := newSettingsServer(t)
	seedSettings(t, sttSettingsFixture)

	resp, err := http.NewRequest(http.MethodPut, srv.URL+"/api/settings/stt", strings.NewReader(`{"provider":"audiocpp","model":"stt-stream"}`))
	if err != nil {
		t.Fatal(err)
	}
	httpResp, err := http.DefaultClient.Do(resp)
	if err != nil {
		t.Fatal(err)
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", httpResp.StatusCode)
	}
	raw, err := os.ReadFile(filepath.Join(homeDir(t), ".gbot", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		STT map[string]string `json:"stt"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.STT["default"] != "audiocpp/stt-stream" {
		t.Errorf("stt.default = %q, want audiocpp/stt-stream", doc.STT["default"])
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{"non-audio provider", `{"provider":"zhipu","model":"glm-5.3"}`},
		{"unknown provider", `{"provider":"nope","model":"stt"}`},
		{"unknown model", `{"provider":"audiocpp","model":"nope"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/settings/stt", strings.NewReader(tc.body))
			r, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Body.Close()
			if r.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", r.StatusCode)
			}
		})
	}
}

func homeDir(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	return home
}

func TestValidateProviders_AudioAccepted(t *testing.T) {
	p := config.Provider{Name: "a", URL: "http://127.0.0.1:8082/v1", Type: config.ProviderTypeAudio}
	p.Models.Set("stt-stream", config.ModelConfig{})
	if msg := validateProviders([]config.Provider{p}, nil); msg != "" {
		t.Errorf("validateProviders(audio) = %q, want accepted", msg)
	}
}

func TestProbeProvider_AudioKeyless(t *testing.T) {
	probed := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case probed <- r.URL.Path + "|" + r.Header.Get("Authorization"):
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	p := &config.Provider{Name: "a", URL: srv.URL, Type: config.ProviderTypeAudio}
	latency, err := probeProvider(context.Background(), p)
	if err != nil {
		t.Fatalf("probeProvider keyless audio: %v", err)
	}
	if latency < 0 {
		t.Errorf("latency = %d, want >= 0", latency)
	}
	select {
	case got := <-probed:
		if got != "/models|" {
			t.Errorf("probe hit %q, want /models with no Authorization", got)
		}
	default:
		t.Error("probe made no request")
	}
}

func TestBuildConfig_SttFlag(t *testing.T) {
	audio := &config.Provider{Name: "audiocpp", URL: "http://127.0.0.1:8082/v1", Type: config.ProviderTypeAudio}
	audio.Models.Set("stt-stream", config.ModelConfig{})
	c := newTestConnectorWithConfig(t, hub.NewHub(), buildTestProviders(), map[string]*config.Provider{
		"zhipu":    buildTestProviderConfigs()["zhipu"],
		"audiocpp": audio,
	})
	c.mock().providerFn = func() llm.Provider { return &stubLLMProvider{name: "zhipu"} }
	c.mock().modelFn = func() string { return "glm-5.2" }

	c.SetSTTDefault("audiocpp/stt-stream")
	payload := c.buildConfig(c.activeSlotTest(t))
	if !strings.Contains(string(payload), `"stt":true`) {
		t.Errorf("config frame with STT default = %s, want stt:true", payload)
	}

	c.SetSTTDefault("")
	payload = c.buildConfig(c.activeSlotTest(t))
	if strings.Contains(string(payload), `"stt"`) {
		t.Errorf("config frame without STT default = %s, want the stt field omitted", payload)
	}
}

func TestGetProviders_SttPayload(t *testing.T) {
	srv := newSettingsServer(t)
	seedSettings(t, sttSettingsFixture)

	var got struct {
		Stt *struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
		} `json:"stt"`
	}
	resp := getJSON(t, srv.URL+"/api/settings/providers", &got)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got.Stt == nil {
		t.Fatal("stt payload missing — configured default must surface")
	}
	if got.Stt.Provider != "audiocpp" || got.Stt.Model != "stt-stream" {
		t.Errorf("stt = %s/%s, want audiocpp/stt-stream", got.Stt.Provider, got.Stt.Model)
	}
}

// PUT /api/settings/stt contract pins: exact ok body, malformed-body 400,
// and internal-failure 500 (read-only HOME makes the save fail).
func TestSttDefaultPutContract(t *testing.T) {
	t.Run("ok body is exactly {\"ok\":true}", func(t *testing.T) {
		srv := newSettingsServer(t)
		seedSettings(t, sttSettingsFixture)
		req, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/settings/stt", strings.NewReader(`{"provider":"audiocpp","model":"stt"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if string(body) != `{"ok":true}` {
			t.Errorf("body = %s, want exactly {\"ok\":true}", body)
		}
	})
	t.Run("malformed body is a 400", func(t *testing.T) {
		srv := newSettingsServer(t)
		seedSettings(t, sttSettingsFixture)
		req, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/settings/stt", strings.NewReader(`{nope`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", resp.StatusCode)
		}
		body, _ := io.ReadAll(resp.Body)
		if !strings.Contains(string(body), "invalid body") {
			t.Errorf("body = %s, want the invalid-body message (not a save-path error)", body)
		}
	})
	t.Run("save failure is a 500", func(t *testing.T) {
		srv := newSettingsServer(t)
		seedSettings(t, sttSettingsFixture)
		// Read-only config dir: validation passes (file exists) but every
		// write path fails.
		home := homeDir(t)
		if err := os.Chmod(filepath.Join(home, ".gbot"), 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(home, ".gbot"), 0o755) })
		req, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/settings/stt", strings.NewReader(`{"provider":"audiocpp","model":"stt"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", resp.StatusCode)
		}
	})
}

// probeProvider's audio branch: malformed URL errors with zero latency;
// the key rides as Bearer when present.
func TestProbeProvider_AudioBranches(t *testing.T) {
	t.Run("malformed URL errors", func(t *testing.T) {
		p := &config.Provider{Name: "a", URL: "http://127.0.0.1:1\x7f", Type: config.ProviderTypeAudio}
		latency, err := probeProvider(context.Background(), p)
		if err == nil {
			t.Fatal("probeProvider with malformed URL must error")
		}
		if latency != 0 {
			t.Errorf("latency = %d, want 0 on failure", latency)
		}
	})
	t.Run("keyed probe sends Bearer", func(t *testing.T) {
		var auth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)
		p := &config.Provider{Name: "a", URL: srv.URL, Type: config.ProviderTypeAudio, Keys: []string{"sk-2"}}
		if _, err := probeProvider(context.Background(), p); err != nil {
			t.Fatalf("probeProvider: %v", err)
		}
		if auth != "Bearer sk-2" {
			t.Errorf("probe Authorization = %q, want Bearer sk-2", auth)
		}
	})
}

// --- PTT mode (voice-face mic leg: start frame ptt:true) --------------------

// sttFrameReader owns ALL reads on the conn from one goroutine. gorilla's
// read error is sticky: a deadline timeout on a direct ReadMessage would
// poison the conn for the rest of the test, so negative probes ("nothing may
// arrive") poll this channel instead.
type sttFrameReader struct {
	ch chan string
}

func newSttFrameReader(c *websocket.Conn) *sttFrameReader {
	r := &sttFrameReader{ch: make(chan string, 256)}
	go func() {
		for {
			_ = c.SetReadDeadline(time.Now().Add(30 * time.Second)) // REAL-TIME
			mt, data, err := c.ReadMessage()
			if err != nil {
				close(r.ch)
				return
			}
			if mt == websocket.TextMessage {
				r.ch <- string(data)
			}
		}
	}()
	return r
}

func (r *sttFrameReader) next(timeout time.Duration) (string, bool) {
	select {
	case f, ok := <-r.ch:
		return f, ok
	case <-time.After(timeout): // REAL-TIME
		return "", false
	}
}

func (r *sttFrameReader) expectNone(t *testing.T, window time.Duration) {
	t.Helper()
	if f, ok := r.next(window); ok {
		t.Fatalf("unexpected frame within %v: %.100q", window, f)
	}
}

// expectNoTerminal asserts no done/error frame arrives within the window —
// the rolling engine legitimately emits tick partials while draining, so the
// negative probe for PTT must target finalization, not silence on the wire.
func (r *sttFrameReader) expectNoTerminal(t *testing.T, window time.Duration) {
	t.Helper()
	timeout := time.After(window) // REAL-TIME
	for {
		select {
		case f, ok := <-r.ch:
			if !ok {
				return
			}
			var m struct {
				Type string `json:"type"`
			}
			if json.Unmarshal([]byte(f), &m) == nil && (m.Type == "done" || m.Type == "error") {
				t.Fatalf("terminal frame %q within %v, want none (PTT: silence must not finalize)", f, window)
			}
		case <-timeout:
			return
		}
	}
}

// readUntilDone consumes frames until the terminal done frame, failing on any
// error frame or a closed socket first.
func (r *sttFrameReader) readUntilDone(t *testing.T) string {
	t.Helper()
	for {
		f, ok := r.next(30 * time.Second) // REAL-TIME
		if !ok {
			t.Fatal("socket closed before done")
		}
		var m struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(f), &m) != nil {
			continue
		}
		switch m.Type {
		case "done":
			return m.Text
		case "error":
			t.Fatalf("error frame = %q, want done", m.Message)
		}
	}
}

// readUntilReady consumes frames until the ready frame and returns its mode.
func (r *sttFrameReader) readUntilReady(t *testing.T) string {
	t.Helper()
	for {
		f, ok := r.next(30 * time.Second) // REAL-TIME
		if !ok {
			t.Fatal("socket closed before ready")
		}
		var m struct {
			Type string `json:"type"`
			Mode string `json:"mode"`
		}
		if json.Unmarshal([]byte(f), &m) == nil && m.Type == "ready" {
			return m.Mode
		}
	}
}

// PTT: silence never auto-finalizes; the manual stop still does.
func TestSttWS_PTT_SilenceDoesNotFinalize(t *testing.T) {
	f := newSttFakeUpstream(t)
	srv := newSttBridge(t, sttSettings(f.srv.URL+"/v1", "", "audiocpp/stt"))
	ws := dialSttWS(t, srv)
	sttSendJSON(t, ws, map[string]any{"type": "start", "ptt": true})
	sttExpectReady(t, ws, "batch")
	r := newSttFrameReader(ws)

	// 3s of pure silence, no stop frame. Ticks decode it (partials may
	// arrive) but nothing may finalize.
	sttSendFrames(t, ws, silencePCM(3*16000))
	r.expectNoTerminal(t, 600*time.Millisecond)

	// Manual stop finalizes.
	sttSendJSON(t, ws, map[string]any{"type": "stop"})
	if got := r.readUntilDone(t); got != "你好" {
		t.Errorf("done after manual stop = %q, want 你好", got)
	}
}

// PTT: the 60s forgot-to-stop insurance fires without any stop frame. Pure
// tone keeps the rolling engine endpoint-free (no quiet run), so the text is
// only segment joins of the canned transcript; how many cap segments decode
// before the finalize cancels the rest is a scheduling race (2 or 3 — both
// orderings are correct), never zero.
func TestSttWS_PTT_SixtySecondCapAutoFinalizes(t *testing.T) {
	f := newSttFakeUpstream(t)
	srv := newSttBridge(t, sttSettings(f.srv.URL+"/v1", "", "audiocpp/stt"))
	ws := dialSttWS(t, srv)
	sttSendJSON(t, ws, map[string]any{"type": "start", "ptt": true})
	sttExpectReady(t, ws, "batch")

	// 61s of tone in 32KB (1.024s) blocks — no stop frame at any point.
	pcm := tonePCM(0.3, 61*16000)
	blocks := make([][]byte, 0, len(pcm)/32000+1)
	for i := 0; i+32000 <= len(pcm); i += 32000 {
		blocks = append(blocks, pcm[i:i+32000])
	}
	if i := len(pcm) / 32000 * 32000; i < len(pcm) {
		blocks = append(blocks, pcm[i:])
	}
	sttSendBinaries(t, ws, blocks)

	r := newSttFrameReader(ws)
	done := r.readUntilDone(t)
	if n := strings.Count(done, "你好"); n == 0 || strings.Repeat("你好", n) != done {
		t.Errorf("done after >60s of audio = %q, want a non-empty join of canned transcripts (PTT insurance must fire)", done)
	}
}

// stop with no live turn is silently ignored — no error frame, socket usable
// afterwards (the voice page's release can race a failed round).
func TestSttWS_StopWithoutStart(t *testing.T) {
	f := newSttFakeUpstream(t)
	srv := newSttBridge(t, sttSettings(f.srv.URL+"/v1", "", "audiocpp/stt"))
	ws := dialSttWS(t, srv)
	r := newSttFrameReader(ws)

	sttSendJSON(t, ws, map[string]any{"type": "stop"})
	r.expectNone(t, 300*time.Millisecond)

	sttSendJSON(t, ws, map[string]any{"type": "start"})
	if mode := r.readUntilReady(t); mode != "batch" {
		t.Fatalf("ready mode = %q, want batch", mode)
	}
	sttSendFrames(t, ws, speechPCM(2*epdFrameSamples))
	sttSendJSON(t, ws, map[string]any{"type": "stop"})
	if got := r.readUntilDone(t); got != "你好" {
		t.Errorf("done after late start = %q, want 你好", got)
	}
}
