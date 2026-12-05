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
//
// Frameless + NonClientRegionSupport: the wui's own 44px top bands are the
// titlebar (a native one would duplicate them), and the WebView2 non-client
// region support is what turns the wui's CSS app-region: drag into native
// HTCAPTION hit testing — without it a frameless window has no drag-move at
// all. The frameless behaviors themselves prove out in the win11 e2e; this
// test pins that the options reach the window at all.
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
	if !opts.Frameless {
		t.Fatal("Frameless = false, want true (the wui's top bands are the titlebar)")
	}
	if !opts.Windows.NonClientRegionSupport {
		t.Fatal("Windows.NonClientRegionSupport = false, want true (CSS app-region needs it)")
	}
}
