package capture

// The desktop voice bridge (cmd/gbot/voicebridge.go) consumes sessions
// in-process, and an external package can neither build one (session() is
// unexported) nor name the frame channel's element type — so the handoff
// surface lives here, next to the unexported parts it opens up. capture.go
// pools the initialized device behind this same surface: a deliberate Stop
// parks it in the idle pool and the next OpenSession rebinds it. The surface
// is deliberately accessor-only:
// the pump ranges the real Frames() channel (no relay goroutine, no second
// channel) and the frames leave Go base64-encoded on ExecJS
// window.__voiceFrame for the page's own /ws/stt socket.

// OpenSession builds and starts one capture session. The one-session-at-a-
// time rule is the caller's slot to enforce, exactly as the bridge's busy
// slot did.
func (c *Capture) OpenSession() (*Session, error) {
	s := c.session()
	if err := s.Start(); err != nil {
		return nil, err
	}
	return s, nil
}

// PCM returns the frame's s16le PCM block (the /ws/stt binary codec) — the
// passthrough that lets the bridge's pump read Frames() without naming
// captureFrame.
func (f captureFrame) PCM() []byte { return f.pcm }

// Level returns the frame's mic level (frameLevel scale).
func (f captureFrame) Level() float64 { return f.level }
