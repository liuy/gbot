package capture

// The desktop voice bridge (cmd/gbot/voicebridge.go) consumes sessions
// in-process, and an external package can neither build one (session() is
// unexported) nor wire its callbacks — so the handoff surface lives here,
// next to the unexported parts it opens up. capture.go pools the initialized
// device behind this same surface: a deliberate Stop parks it in the idle
// pool and the next OpenSession rebinds it. The surface is deliberately
// callback-only: the session hands each frame straight to onFrame and the
// loss to onLost — there is no channel or queue between the audio thread and
// the consumer, and the frames leave Go base64-encoded on ExecJS
// window.__voiceFrame for the page's own /ws/stt socket.

// OpenSession builds and starts one capture session wired to the callbacks:
// onFrame receives every 16 kHz mono s16le block with its mic level (on the
// audio thread, may block), onLost fires at most once when the device
// disappears mid-stream. The one-session-at-a-time rule is the caller's slot
// to enforce, exactly as the bridge's busy slot did.
func (c *Capture) OpenSession(onFrame func(pcm []byte, level float64), onLost func()) (*Session, error) {
	s := c.session(onFrame, onLost)
	if err := s.Start(); err != nil {
		return nil, err
	}
	return s, nil
}
