package main

import (
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/url"
	"strconv"
	"sync"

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

// desktopWindow is the window seam: frames, levels and capture errors reach
// the page through ExecJS (window.__voiceFrame / __voiceLevel / __voiceText,
// consumed by web/ui/src/desktop_stt.ts). Production is the
// application.Window voiceRawMessage forwards (gui_windows.go) — a seam
// narrower than the wails interface keeps this file's tests free of faking
// it.
type desktopWindow interface {
	ExecJS(js string)
}

// frame is the pump's view of one capture frame: the real captureFrame via
// its exported accessors (pkg/audio/capture/desktop.go), a scripted fake in
// tests.
type frame interface {
	PCM() []byte
	Level() float64
}

// desktopSource is the pump's capture seam. Generic because
// Session.Frames() hands out the unexported captureFrame: with the accessor
// constraint the pump ranges the REAL channel — no relay type, no relay
// goroutine. Production is *capture.Session; tests script fakes (device
// lost, empty frames and start failure are unreachable against the null
// audio backend).
type desktopSource[F frame] interface {
	Frames() <-chan F
	Lost() <-chan struct{}
	Stop()
}

// liveSource is the slot type the bridge stores: the Lost/Stop slice of
// desktopSource, which is all end/release need — the frame side exists only
// inside the pump goroutine.
type liveSource interface {
	Lost() <-chan struct{}
	Stop()
}

// voiceBridge owns the one live desktop capture session. voice-start opens
// it and pumps frames into the page (window.__voiceFrame); voice-stop tears
// it down. The frames feed the page's own /ws/stt socket — the utterance
// lives entirely on the page side (start/stop frames and the downstream
// delta/partial/done ride that socket, to whichever daemon the page dialed).
// Go never touches the text path.
type voiceBridge struct {
	// open is the capture-session constructor — capture.Capture.OpenSession
	// in production, a scripted fake in tests.
	open func() (*capture.Session, error)

	mu   sync.Mutex
	live liveSource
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
	return &voiceBridge{open: cap.OpenSession}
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
// beginCapture over the bridge's constructor; var seam because generic type
// parameters cannot be spelled on a struct field — the entry-level tests
// stub this one function to thread scripted sources through the full
// dispatch chain instead.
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
// by a session the page has lost track of (reload, JS exception, the WebView2
// process recycled). Swallowing it would wedge the slot forever — every later
// press silently dead. The old session is reclaimed instead: its Stop closes
// Frames(), which ends its pump, and release is identity-checked so the
// dying pump cannot free the new session's slot. Stop runs off the lock
// because device teardown can block.
func beginCapture[F frame, S desktopSource[F]](b *voiceBridge, win desktopWindow, open func() (S, error)) {
	b.mu.Lock()
	if b.live != nil {
		old := b.live
		b.live = nil
		appLogf("voice: start reclaimed an orphaned session")
		go old.Stop()
	}
	// open() runs on the WebView2 raw-message thread and can briefly block
	// on devMu behind the orphan's Stop — bounded by one device period
	// (20ms), so the message loop never stalls for long.
	s, err := open()
	if err != nil {
		b.mu.Unlock()
		slog.Warn("voice bridge: capture start failed", "error", err)
		appLogf("voice: capture start failed: %v", err)
		// The /ws/stt error-frame shape, so the page reuses its session fail
		// path verbatim (mic red, overlay close, teardown).
		win.ExecJS(`window.__voiceText({"type":"error","message":"capture failed"})`)
		return
	}
	b.live = s
	b.mu.Unlock()
	go pumpFrames(b, win, s)
}

// end stops the live session on voice-stop (or any pump exit): Stop closes
// Frames(), which is what ends the pump.
func (b *voiceBridge) end() {
	b.mu.Lock()
	s := b.live
	b.live = nil
	b.mu.Unlock()
	if s != nil {
		s.Stop()
	}
}

// release frees the slot without stopping — the device-lost path frees it
// BEFORE the page learns of the loss, so the recovery re-press never races a
// full slot.
func (b *voiceBridge) release(s liveSource) {
	b.mu.Lock()
	if b.live == s {
		b.live = nil
	}
	b.mu.Unlock()
}

// pumpFrames drains the session's frames into the page: each PCM block
// base64-encoded onto window.__voiceFrame, the level onto __voiceLevel one
// frame in levelEveryFrames. The page feeds its own /ws/stt socket, so a
// frame dropped here is dropped from the utterance the user hears. Whatever
// ends the stream (Stop closing Frames, device lost), the deferred teardown
// stops the device and frees the slot exactly once — Stop is idempotent and
// release identity-checked, so repeats are harmless.
func pumpFrames[F frame, S desktopSource[F]](b *voiceBridge, win desktopWindow, s S) {
	defer func() {
		b.release(s)
		s.Stop()
		// The tail marker rides the same ExecJS queue as the frame scripts,
		// so running it on the page means every queued frame has crossed
		// into the page and gone out on its socket. The page holds its /ws
		// stop frame for exactly this signal: a stop frame that outruns the
		// pump's last frames truncates the utterance tail at the daemon.
		win.ExecJS(`window.__voiceTail()`)
	}()
	frames := s.Frames()
	lost := s.Lost()
	n := 0
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				return
			}
			pcm := f.PCM()
			if len(pcm) == 0 {
				continue // an empty callback produces no frame
			}
			win.ExecJS(`window.__voiceFrame('` + base64.StdEncoding.EncodeToString(pcm) + `')`)
			n++
			if n%levelEveryFrames == 0 {
				win.ExecJS(`window.__voiceLevel(` + strconv.FormatFloat(f.Level(), 'f', -1, 64) + `)`)
			}
		case <-lost:
			b.release(s)
			appLogf("voice: device lost")
			win.ExecJS(`window.__voiceText({"type":"error","message":"device lost"})`)
			return
		}
	}
}
