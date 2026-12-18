package wui

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/liuy/gbot/pkg/config"
)

// sttUpgrader upgrades /ws/stt clients. No permessage-deflate: frames are
// binary PCM (low compression yield, saves CPU) — same choice as the VNC
// upgrader.
var sttUpgrader = websocket.Upgrader{
	CheckOrigin: func(*http.Request) bool { return true },
}

// sttTerminalSendHook is a test observation seam (nil in production), called
// inside the terminal exit after the terminal-flag check passes: it is the
// only reliable kill point for a deleted flag check, because gorilla refuses
// WriteMessage after a close frame (bytes never reach the client — the second
// send is invisible on the wire). Read without a lock; hook-using tests must
// not call t.Parallel and must restore the nil value with defer.
var sttTerminalSendHook func(kind, msg string)

// sttReadLimit caps a single WS frame: 20MB is far past any legitimate PCM
// frame — protocol abuse, not audio.
const sttReadLimit = 20<<20 + 1024

// RegisterSTTRoutes mounts the dictation WebSocket bridge at /ws/stt.
func RegisterSTTRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /ws/stt", func(w http.ResponseWriter, r *http.Request) {
		ws, err := sttUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		serveSttWS(ws)
	})
}

// sttConn is one /ws/stt connection = one utterance (done/error are terminal
// and close the socket). All fields without a note are readLoop-only.
type sttConn struct {
	ws     *websocket.Conn
	sendMu sync.Mutex // serializes every ws.WriteMessage / terminal flag

	// terminal is the single dedup mechanism for done/error (first sender
	// wins). Guarded by sendMu.
	terminal bool

	active     bool // start accepted, utterance in progress
	finalizing bool // readLoop-side idempotency: race-frame drop, stop dedup
	prompt     string

	epd endpointer

	// rolling-batch state (the only STT engine) — assigned on readLoop in
	// startRolling before rbLoop launches; non-nil for the whole utterance
	// (the loop only ever talks to the buffered audio, so there is no dial
	// step that could leave it nil).
	rb *sttRolling

	// readLoop-only: how much PCM this connection pushed (close-out log).
	binFrames int
	binBytes  int

	// upstream target resolved at start.
	baseURL string
	apiKey  string
	model   string

	ctx    context.Context
	cancel context.CancelFunc
}

func serveSttWS(ws *websocket.Conn) {
	ws.SetReadLimit(sttReadLimit)
	c := &sttConn{ws: ws}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	defer c.cancel()
	for {
		mt, data, err := ws.ReadMessage()
		if err != nil {
			// One line per utterance: the close reason plus how much audio the
			// client actually pushed — the difference between "never sent" and
			// "sent and lost" lives here.
			slog.Info("stt: ws closed", "err", err.Error(), "frames", c.binFrames, "bytes", c.binBytes)
			return
		}
		if mt == websocket.BinaryMessage {
			c.handleBinary(data)
			continue
		}
		var msg struct {
			Type   string `json:"type"`
			Prompt string `json:"prompt"`
			PTT    bool   `json:"ptt"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "start":
			c.handleStart(msg.Prompt, msg.PTT)
		case "stop":
			c.handleStop()
		}
	}
}

// handleStart resolves the STT provider and starts the rolling-batch engine
// (the only STT engine — the audio.cpp live/probe path is retired). Runs on
// readLoop. ptt=true (voice-face mic leg) switches the endpointer to
// push-to-talk: silence never finalizes, only the 60s cap and the manual stop
// do. Absent ptt (dictation) is the 10-25 production path — zero behavior
// change.
func (c *sttConn) handleStart(prompt string, ptt bool) {
	if c.active {
		// Non-terminal refusal: the in-flight utterance is unaffected.
		c.sendJSON(struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		}{Type: "error", Message: "utterance in progress"})
		return
	}
	cfg, err := config.Load()
	if err != nil {
		c.failConn("stt: config load failed: " + err.Error())
		return
	}
	p, model, err := cfg.ResolveSTT()
	if err != nil {
		c.failConn("stt: " + err.Error())
		return
	}
	c.baseURL = strings.TrimRight(p.URL, "/")
	c.apiKey = p.ResolveKey()
	c.model = model
	c.prompt = prompt
	c.active = true
	c.finalizing = false
	c.epd = endpointer{PTT: ptt}
	startRolling(c)
}

// handleBinary forwards one PCM frame. Runs on readLoop (naturally serial).
func (c *sttConn) handleBinary(pcm []byte) {
	// ReadLoop-only diagnostics for the close-out line.
	c.binFrames++
	c.binBytes += len(pcm)
	if !c.active || c.finalizing {
		// Race frames after the endpointer fired / after terminal — dropped.
		return
	}
	// Rolling batch: buffer and trigger bookkeeping.
	c.rbAppend(pcm)
	if c.epd.observe(pcm) {
		c.finalizeUtterance()
	}
}

// handleStop honors a manual stop. Runs on readLoop.
func (c *sttConn) handleStop() {
	if !c.active || c.finalizing {
		return // stop after auto-stop is silently ignored
	}
	c.finalizeUtterance()
}

// finalizeUtterance is the single entry for endpointing and manual stop.
func (c *sttConn) finalizeUtterance() {
	c.finalizing = true
	// Rolling batch: cancel any in-flight decode, then the loop posts the
	// remaining buffer and delivers done itself.
	c.rbFinalize()
}

// sendJSON writes one non-terminal frame under sendMu.
func (c *sttConn) sendJSON(v any) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	_ = c.ws.WriteMessage(websocket.TextMessage, sttMustJSON(v))
}

// failConn is the terminal error exit.
func (c *sttConn) failConn(msg string) {
	// The client sees the error frame; the daemon log gets the same line so
	// a user report can be matched against the server side.
	slog.Warn("stt: conn failed", "msg", msg)
	c.terminalSend("error", msg, sttMustJSON(struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}{Type: "error", Message: msg}))
}

// terminalSend is the ONE exit every done/error share: under sendMu the
// terminal flag is checked, set, observed by the hook, then the message and a
// normal close frame are written. First sender wins; later senders return
// without writing.
func (c *sttConn) terminalSend(kind, msg string, payload []byte) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.terminal {
		return
	}
	c.terminal = true
	if sttTerminalSendHook != nil {
		sttTerminalSendHook(kind, msg)
	}
	_ = c.ws.WriteMessage(websocket.TextMessage, payload)
	_ = c.ws.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
		time.Now().Add(time.Second))
}

// sttUpstreamError extracts the message from a non-2xx transcription
// response (nested {"error":{"message"}} → flat {"message"} → status line).
func sttUpstreamError(status int, body []byte) string {
	var nested struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &nested) == nil {
		if nested.Error.Message != "" {
			return nested.Error.Message
		}
		if nested.Message != "" {
			return nested.Message
		}
	}
	return "upstream HTTP " + strconv.Itoa(status)
}

func sttMustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{"type":"error","message":"encode failed"}`)
	}
	return b
}
