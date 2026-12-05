//go:build windows

package main

import (
	"log/slog"

	"github.com/liuy/gbot/pkg/app"
	"github.com/wailsapp/wails/v3/pkg/application"
)

// defaultRestoreWidth/Height: the un-maximized window size. Small enough
// for a 1366x768 laptop's ~728px work area, wide enough for the desktop
// shell's 768px gate (nav 288 + chat 480) with slack.
const (
	defaultRestoreWidth  = 960
	defaultRestoreHeight = 680
)

// wailsWindowURL is the form webview_window_windows.go's processRequest
// intercepts (http scheme + strings.HasPrefix(host, "wails.localhost") — a
// port rides along) and serves in-process from the asset host. The port is
// the daemon's on purpose: WebView2 raises WebResourceRequested only for
// http(s), so the wui's same-origin websockets (chat stream, STT, noVNC)
// bypass interception, Chromium resolves *.localhost to loopback, and the
// sockets land directly on the daemon's own listener — no relay, no second
// port.
func wailsWindowURL(wsPort string) string {
	return "http://wails.localhost:" + wsPort + "/"
}

// windowOptions is the seam gui_windows_test.go asserts on: runDaemon
// starts the message loop immediately, so the options are built separately.
// StartState stays maximised so the first paint covers the screen; the
// restore size only shows once the user un-maximizes.
//
// Frameless: the wui's own top bands (chat header, sessions band, sheet
// bars) are the titlebar — a native one would duplicate them. The webview's
// non-client region support turns CSS app-region: drag (painted by the wui
// on those bands) into HTCAPTION hit testing, so drag-move and double-click
// maximize stay native while the min/max/close trio is plain DOM calling
// window.wails.Window (see web/ui/src/win_controls.ts).
func windowOptions(wsPort string) application.WebviewWindowOptions {
	return application.WebviewWindowOptions{
		Title:      "",
		Width:      defaultRestoreWidth,
		Height:     defaultRestoreHeight,
		StartState: application.WindowStateMaximised,
		URL:        wailsWindowURL(wsPort),
		Frameless:  true,
		Windows: application.WindowsWindow{
			NonClientRegionSupport: true,
		},
	}
}

func runDaemon(inst *app.Instance, wsPort string) {
	wailsApp := application.New(application.Options{
		Name: "GBot",
		// Without assets processRequest lets WebView2 handle every request
		// itself and wails' runtime never reaches the page; with them the
		// wails.localhost URL above is served in-process from this handler,
		// which forwards everything to the loopback daemon.
		Assets: application.AssetOptions{Handler: bridgeHandler(wsPort)},
	})
	w := wailsApp.Window.NewWithOptions(windowOptions(wsPort))
	w.Show()
	if err := wailsApp.Run(); err != nil {
		slog.Error("wails: run failed", "error", err)
	}
}
