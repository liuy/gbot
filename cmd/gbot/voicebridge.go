package main

import (
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/liuy/gbot/pkg/audio/capture"
)

// voiceStartType / voiceStopType are the JSON types of the bare postMessages
// the page's desktop adapter sends (web/ui/src/desktop_stt.ts). Wails routes
// every postMessage without the wails: prefix into HandleRawMessage, so the
// page strings are the protocol — no event bus in between.
const (
	voiceStartType = "voice-start"
	voiceStopType  = "voice-stop"
)

// levelEveryFrames throttles the level JS: one per 5 frames = 100ms at the
// 20ms capture period — fast enough for the aura field, rare enough to keep
// ExecJS off the frame path.
const levelEveryFrames = 5

// frameLogEvery spaces the frame-progress diagnostics: at 20ms a period,
// every 100th frame is a 2s heartbeat in the app log.
const frameLogEvery = 100

// deviceLostJS is the page signal the lost path sends.
const deviceLostJS = `window.__voiceText({"type":"error","message":"device lost"})`

// desktopWindow is the window seam: frames, levels and capture errors reach
// the page through ExecJS (window.__voiceFrame / __voiceLevel / __voiceText,
// consumed by web/ui/src/desktop_stt.ts). Production is the
// application.Window voiceRawMessage forwards (gui_windows.go) — a seam
// narrower than the wails interface keeps this file's tests free of faking
// it.
type desktopWindow interface {
	ExecJS(js string)
}

// voiceSession is the slice of capture.Session the slot drives: begin stores
// it, the lost path and end stop it.
type voiceSession interface {
	Stop()
}

// voiceBridge owns the one live desktop capture session. voice-start opens
// it with the push closures and the frames leave the audio thread straight
// through onFrame's ExecJS (window.__voiceFrame) — there is no pump
// goroutine and no queue; voice-stop tears it down. The frames feed the
// page's own /ws/stt socket — the utterance lives entirely on the page side
// (start/stop frames and the downstream delta/partial/done ride that socket,
// to whichever daemon the page dialed). Go never touches the text path.
type voiceBridge struct {
	// open is the capture-session constructor — capture.Capture.OpenSession
	// behind an adapter in production (the concrete *Session return does not
	// spell the interface), a scripted fake in tests.
	open func(onFrame func(pcm []byte, level float64), onLost func()) (voiceSession, error)

	mu   sync.Mutex
	live voiceSession
	// win is the window the live session's frames push into; it leaves the
	// slot with the session so end() can run Stop and the tail marker
	// strictly paired. Guarded by mu.
	win desktopWindow
	// pushed counts the live hold's frames for the first/every-100/total
	// diagnostics; atomic because onFrame runs on the audio thread while
	// end() reads it on the message thread.
	pushed atomic.Int64
}

// voiceNewCapture builds the process-level capture. Var for the same reason
// stt.go's seams are: the backend chain always ends at the null backend and
// cannot be made to fail from a test, so this is the only way to drive the
// backend-down path.
var voiceNewCapture = func() (*capture.Capture, error) { return capture.New(), nil }

var (
	voiceInit  sync.Once
	voiceBuilt *voiceBridge
)

// voiceActive yields the process's one bridge, building it on first use —
// no subscription phase exists anymore (RawMessageHandler is wired on the
// options), so there is nothing to do eagerly at boot. Var seam: tests stub
// it so the wails-shaped entry drives a scripted bridge.
var voiceActive = func() *voiceBridge {
	voiceInit.Do(func() { voiceBuilt = newVoiceBridge() })
	return voiceBuilt
}

func newVoiceBridge() *voiceBridge {
	cap, err := voiceNewCapture()
	if err != nil {
		slog.Warn("voice bridge: audio backend unavailable", "error", err)
		appLogf("voice: audio backend unavailable: %v", err)
		return nil
	}
	// The capture package's event lines (open cold/parked, per-hold stop
	// summary, stream failures) go into the app log next to the bridge's own;
	// the sink takes no lock but the ring's, as SetEventSink's contract asks.
	capture.SetEventSink(appLogCaptureEvent)
	return &voiceBridge{open: func(onFrame func(pcm []byte, level float64), onLost func()) (voiceSession, error) {
		return cap.OpenSession(onFrame, onLost)
	}}
}

// appLogCaptureEvent is the capture package's event sink.
func appLogCaptureEvent(line string) { appLogf("%s", line) }

// voiceHandleMessage is the wails entry's target (gui_windows.go's
// RawMessageHandler unwraps the wails-shaped window/originInfo pair down to
// this seam; that shape stays in the windows-tagged file because importing
// wails here would drag its linux/cgo backends into every non-Windows build
// of the package). The message is parsed once here: the app-log pull channel
// is answered at package level, before the voice bridge is consulted, so the
// log keeps working while the audio backend is down. The origin is
// diagnostic only (frames ride the page's own socket, so nothing routes by
// host): it answers "which daemon is this window showing" when a capture
// misbehaves on a remote-target page.
func voiceHandleMessage(win desktopWindow, message, origin string) {
	var msg struct {
		Type string `json:"type"`
	}
	// The raw handler sees every page postMessage, so junk strings are the
	// norm, not an error: debug log only, never the shell ring, which a line
	// per junk message would flood and push the capture lines out of.
	if err := json.Unmarshal([]byte(message), &msg); err != nil {
		slog.Debug("voice bridge: ignoring non-JSON postMessage")
		return
	}
	switch msg.Type {
	case appLogsTailType:
		handleAppLogsTail(win, message, origin)
		return
	case appLogsClearType:
		handleAppLogsClear()
		return
	}
	b := voiceActive()
	if b == nil {
		return
	}
	b.handleMessage(win, msg.Type, origin)
}

// originHost pulls the host:port out of an Origin header value
// (http://192.168.3.252:1234 → 192.168.3.252:1234). ok=false when the origin
// is empty or carries no host.
func originHost(origin string) (string, bool) {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return "", false
	}
	return u.Host, true
}

// voiceBegin opens the capture slot on voice-start. Production is
// beginCapture over the bridge's constructor; var seam because the entry's
// tests thread scripted constructors through the full dispatch chain
// instead.
var voiceBegin = func(b *voiceBridge, win desktopWindow) {
	beginCapture(b, win, b.open)
}

// handleMessage dispatches an already-parsed voice control message.
func (b *voiceBridge) handleMessage(win desktopWindow, msgType, origin string) {
	switch msgType {
	case voiceStartType:
		logControl(msgType, origin)
		voiceBegin(b, win)
	case voiceStopType:
		logControl(msgType, origin)
		b.end()
	}
}

// logControl annotates a control message only. The raw handler is the sink
// for every postMessage the page sends (pointer events, wails lifecycle
// strings), so origin diagnostics must not fire on messages the bridge has
// no interest in. The app log gets the same line: it is the per-hold record
// the settings page shows.
func logControl(msgType, origin string) {
	host, ok := originHost(origin)
	if !ok {
		slog.Warn("voice bridge: unparseable page origin", "origin", origin)
	}
	slog.Debug("voice bridge: control message", "type", msgType, "host", host)
	appLogf("voice: %s host=%s", msgType, host)
}

// beginCapture opens the capture session on voice-start. A start while a
// session is live is an orphan signal, never a double-press: the page hold
// state machine cannot press twice, so the live slot can only still be held
// by a session the page has lost track of (reload, JS exception, the
// WebView2 process recycled). Swallowing it would wedge the slot forever —
// every later press silently dead. The old session is reclaimed instead:
// its Stop runs synchronously, strictly paired with the start that opened
// it, so the new open never overlaps a live stream. Stop runs off the lock
// because device teardown can block.
func beginCapture(b *voiceBridge, win desktopWindow, open func(onFrame func(pcm []byte, level float64), onLost func()) (voiceSession, error)) {
	b.mu.Lock()
	old := b.live
	b.live, b.win = nil, nil
	b.mu.Unlock()
	if old != nil {
		appLogf("voice: start reclaimed an orphaned session")
		old.Stop()
	}
	// pushed resets here so the frame diagnostics below count the current
	// hold only: the previous hold's stop already happened (synchronously,
	// above, and Stop guarantees no frame callback past it), so nothing can
	// be mid-flight into the old count.
	b.pushed.Store(0)
	// s is captured by the closures below, which can fire the moment the
	// device's feed is bound — before open() returns and the assignment
	// runs. The lost path therefore guards a nil s: a loss in that window
	// still reaches the page, and the dead session left in the slot is torn
	// down by the next end or reclaim.
	var s voiceSession
	s, err := open(
		func(pcm []byte, level float64) {
			n := b.pushed.Add(1)
			win.ExecJS(`window.__voiceFrame('` + base64.StdEncoding.EncodeToString(pcm) + `')`)
			if n%levelEveryFrames == 0 {
				win.ExecJS(`window.__voiceLevel(` + strconv.FormatFloat(level, 'f', -1, 64) + `)`)
			}
			if n == 1 {
				appLogf("voice: frames flowing")
			} else if n%frameLogEvery == 0 {
				appLogf("voice: frame %d", n)
			}
		},
		func() {
			b.release(s)
			appLogf("voice: device lost")
			win.ExecJS(deviceLostJS)
			// Safe synchronously: run's defers unwind LIFO, so wg.Done has
			// already fired before this fail closure runs — Stop's join
			// finds the counter at zero instead of waiting on this very
			// goroutine. Stop is idempotent, so end()'s teardown is a no-op
			// if it also fires.
			if s != nil {
				s.Stop()
			}
		},
	)
	if err != nil {
		slog.Warn("voice bridge: capture start failed", "error", err)
		appLogf("voice: capture start failed: %v", err)
		// The /ws/stt error-frame shape, so the page reuses its session fail
		// path verbatim (mic red, overlay close, teardown).
		win.ExecJS(`window.__voiceText({"type":"error","message":"capture failed"})`)
		return
	}
	b.mu.Lock()
	b.live, b.win = s, win
	b.mu.Unlock()
}

// end stops the live session on voice-stop. Stop is synchronous and the
// backend guarantees no frame callback after it returns, so every pushed
// frame has crossed into the page by then; ExecJS delivery preserves queue
// order, and the tail marker is what the page's stop-drain waits on — a stop
// frame that outruns the last frames truncates the utterance tail at the
// daemon.
func (b *voiceBridge) end() {
	b.mu.Lock()
	s, win := b.live, b.win
	b.live, b.win = nil, nil
	b.mu.Unlock()
	if s == nil {
		return
	}
	s.Stop()
	appLogf("voice: hold ended after %d frames", b.pushed.Load())
	win.ExecJS(`window.__voiceTail()`)
}

// release frees the slot without stopping — the device-lost path frees it
// BEFORE the page learns of the loss, so the recovery re-press never races a
// full slot. The identity check keeps a dying session from freeing the slot
// a newer session already took.
func (b *voiceBridge) release(s voiceSession) {
	if s == nil {
		return // the closure fired before open() returned: nothing to free
	}
	b.mu.Lock()
	if b.live == s {
		b.live, b.win = nil, nil
	}
	b.mu.Unlock()
}
