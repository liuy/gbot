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
// wails asset host: processRequest intercepts only http requests to hosts
// prefixed "wails.localhost" (webview_window_windows.go) and serves them
// in-process, which is what makes window.wails — and the wui's dormant
// BrowserOpenURL link bridge (chat.ts) — come alive.
func TestWindowOptionsStartMaximised(t *testing.T) {
	opts := windowOptions("1234")
	if opts.StartState != application.WindowStateMaximised {
		t.Fatalf("StartState = %v, want WindowStateMaximised", opts.StartState)
	}
	// Literal pin, not the helper: the port must be the daemon's so the
	// same-origin websockets bypass interception and land on it directly.
	if want := "http://wails.localhost:1234/"; opts.URL != want {
		t.Fatalf("URL = %q, want %q", opts.URL, want)
	}
	if opts.Width != 960 || opts.Height != 680 {
		t.Fatalf("restore size = %dx%d, want 960x680", opts.Width, opts.Height)
	}
}
