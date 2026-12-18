//go:build windows

package main

import (
	"testing"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// The window must open maximized: a normal-state window gets centered on
// small screens (the win11 test container is 1280x800), pushing the title
// bar and the wui header off-screen with no way to drag it back. The 960x680
// restore size only matters once the user un-maximizes. The URL must be the
// daemon itself: with no Assets configured nothing intercepts requests, so
// WebView2 loads the page like a plain browser and no wails runtime reaches
// it — the wails layer is pure windowing.
//
// Frameless stays off: the frameless/non-client shell hung win10
// (WebView2Feedback#5293 + SetFrameless hang), so the product direction is
// a plain framed window with the native titlebar.
func TestWindowOptionsStartMaximised(t *testing.T) {
	opts := windowOptions("1234")
	if opts.StartState != application.WindowStateMaximised {
		t.Fatalf("StartState = %v, want WindowStateMaximised", opts.StartState)
	}
	// Literal pin, not the helper: the port must be the daemon's so the page
	// and its same-origin websockets land on the daemon directly.
	if want := "http://127.0.0.1:1234/"; opts.URL != want {
		t.Fatalf("URL = %q, want %q", opts.URL, want)
	}
	if opts.Width != 960 || opts.Height != 680 {
		t.Fatalf("restore size = %dx%d, want 960x680", opts.Width, opts.Height)
	}
	if opts.Frameless {
		t.Fatal("Frameless = true, want false (native titlebar; frameless hung win10)")
	}
	if opts.Windows.NonClientRegionSupport {
		t.Fatal("Windows.NonClientRegionSupport = true, want zero value (no frameless shell)")
	}
	// The desktop dictation control channel moved off the simple-emit event
	// path onto RawMessageHandler: the page's bare voice-start/voice-stop
	// postMessages reach the voice bridge only through it, so both halves are
	// pinned. The old option must stay OFF — the wails:event:emit path would
	// be an unguarded second entry — and the handler must be wired, or the
	// page's messages vanish and dictation silently degrades to getUserMedia
	// (a regression no compile error would catch).
	if opts.AllowSimpleEventEmit {
		t.Fatal("AllowSimpleEventEmit = true, want false (control moved to RawMessageHandler)")
	}
	if appOptions().RawMessageHandler == nil {
		t.Fatal("RawMessageHandler = nil, want wired (bare postMessage voice control)")
	}
}
