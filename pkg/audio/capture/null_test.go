package capture

import (
	"testing"
	"time"
)

type nullPacket struct {
	dirty  bool
	frames uint32
	silent bool
}

// TestNullCaptureInputIsSilent (audiogo's test, adapted to the callback
// shape): every packet is all zeros, flagged silent, and holds exactly 320
// frames, which is 20 ms at 16 kHz with two bytes per frame.
func TestNullCaptureInputIsSilent(t *testing.T) {
	packets := make(chan nullPacket, 2)
	s := &sink{data: func(in []byte, frames uint32, silent bool) {
		dirty := false
		for _, b := range in {
			dirty = dirty || b != 0
		}
		select {
		case packets <- nullPacket{dirty: dirty, frames: frames, silent: silent}:
		default:
		}
		for i := range in {
			in[i] = 0xff
		}
	}}
	st, err := openNull(nil, s)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if err := st.start(1); err != nil {
		t.Fatal(err)
	}
	var got [2]nullPacket
	for i := range got {
		select {
		case p := <-packets:
			got[i] = p
		case <-time.After(2 * time.Second):
			t.Fatalf("no packet %d within 2s", i)
		}
	}
	if err := st.stop(); err != nil {
		t.Fatal(err)
	}
	for i, p := range got {
		if p.dirty {
			t.Fatalf("packet %d: null capture input is not silent", i)
		}
		if !p.silent {
			t.Fatalf("packet %d: null capture input was not flagged silent", i)
		}
		if p.frames != 320 {
			t.Fatalf("packet %d: frames = %d, want 320 (20 ms at 16 kHz, two bytes per frame)", i, p.frames)
		}
	}
}

// blockingSinkData hands one packet to the test and then parks the audio
// goroutine until release closes: everything stop() does after close(quit)
// happens while the run is still inside the callback, so a stop that returns
// early is observable from the main goroutine. Once release is closed the
// callback drains immediately: a ticker tick that arrives after the park is
// over must not block on an entered send nobody receives.
func blockingSinkData(entered chan struct{}, release chan struct{}) func([]byte, uint32, bool) {
	return func([]byte, uint32, bool) {
		select {
		case entered <- struct{}{}:
			<-release
		case <-release:
		}
	}
}

// TestNullStreamLifecycle pins the null stream's struct fields and the
// stop-contract: start arms quit, stop closes the channel, waits for the run
// to actually exit, disarms quit, and stays safe when repeated or called on
// a stream that never started.
func TestNullStreamLifecycle(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	st, err := openNull(nil, &sink{data: blockingSinkData(entered, release)})
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	ns := st.(*nullStream)
	if ns.frames != 320 || ns.period != 20*time.Millisecond || len(ns.buf) != 640 {
		t.Fatalf("null stream geometry: frames=%d period=%v buf=%d, want 320/20ms/640", ns.frames, ns.period, len(ns.buf))
	}
	if err := st.start(0); err != nil {
		t.Fatal(err)
	}
	if ns.quit == nil {
		t.Fatal("start did not arm the quit channel")
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("no packet within 2s")
	}
	stopDone := make(chan error, 1)
	go func() { stopDone <- st.stop() }()
	select {
	case err := <-stopDone:
		t.Fatalf("stop returned %v while the run was still inside the sink", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("stop: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stop did not return after the sink was released")
	}
	if ns.quit != nil {
		t.Fatal("stop left the quit channel armed")
	}
	if err := st.stop(); err != nil {
		t.Fatalf("second stop: %v", err)
	}
	// stop before start: no channel to close, nothing to wait for.
	idle, err := openNull(nil, &sink{data: func([]byte, uint32, bool) {}})
	if err != nil {
		t.Fatal(err)
	}
	defer idle.close()
	if err := idle.stop(); err != nil {
		t.Fatalf("stop on a never-started stream: %v", err)
	}
}
