//go:build windows

package main

import (
	"log/slog"

	"github.com/liuy/gbot/pkg/app"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// defaultRestoreWidth/Height: the un-maximized window size. Small enough
// for a 1366x768 laptop's ~728px work area, wide enough for the desktop
// shell's 768px gate (nav 288 + chat 480) with slack.
const (
	defaultRestoreWidth  = 960
	defaultRestoreHeight = 680
)

// appOptions is the seam gui_windows_test.go asserts on alongside
// windowOptions: RawMessageHandler is the desktop adapter's whole control
// channel — every page postMessage without the wails: prefix lands there
// (application.go handleWindowMessage), and the bridge acts only on the
// voice-start/voice-stop JSON types. The window loads only the daemon's own
// page, so nothing beyond the capture slot is reachable from a synthesized
// message.
func appOptions() application.Options {
	return application.Options{
		Name:              "GBot",
		RawMessageHandler: voiceRawMessage,
	}
}

// voiceRawMessage adapts the wails-shaped handler to the voice bridge's
// narrow seam. It lives in this windows-tagged file, not voicebridge.go:
// importing wails there would drag its linux/cgo backends (gtk4/webkitgtk
// pkg-config) into every non-Windows build and test of the package.
func voiceRawMessage(win application.Window, message string, originInfo *application.OriginInfo) {
	origin := ""
	if originInfo != nil {
		origin = originInfo.Origin
	}
	voiceHandleMessage(win, message, origin)
}

// windowOptions is the seam gui_windows_test.go asserts on: runDaemon
// starts the message loop immediately, so the options are built separately.
// StartState stays maximised so the first paint covers the screen; the
// restore size only shows once the user un-maximizes.
//
// DIAG (win10 instant-freeze + periodic no-response) is now the product
// direction, pending win10 confirmation: direct connection, native titlebar.
// The frameless shell (wui bands as titlebar via non-client region support)
// hung win10 — WebView2Feedback#5293 platform race plus a SetFrameless hang
// reproduced twice — so the window stays a plain framed window.
func windowOptions(wsPort string) application.WebviewWindowOptions {
	return application.WebviewWindowOptions{
		// Title rides the hidden frameless chrome: the cua engine's Win32
		// enumeration drops untitled windows, so an empty title makes the
		// always-present wails window invisible to list_windows.
		Title:      "GBot",
		Width:      defaultRestoreWidth,
		Height:     defaultRestoreHeight,
		StartState: application.WindowStateMaximised,
		URL:        "http://127.0.0.1:" + wsPort + "/",
		Frameless:  false,
	}
}

func runDaemon(inst *app.Instance, wsPort string) {
	// No Assets: the wildcard WebResourceRequested filter is still installed
	// by wails, but processRequest early-returns when assets are nil, so
	// WebView2 serves the page itself (only the User-Agent is wails-tagged).
	// The window loads the daemon directly, like a plain browser page — the
	// wails layer is pure windowing, nothing is injected. The previous
	// frameless + asset-bridge shell (synchronous loopback roundtrips inside
	// document interception, runtime bootstrap injection) is the confirmed
	// root cause of the win10 boot hangs and periodic no-response freezes.
	wailsApp := application.New(appOptions())
	w := wailsApp.Window.NewWithOptions(windowOptions(wsPort))
	// ExecJS calls made before the page runtime exists are queued until this
	// event; the app log records when the queue is released, so a pull that
	// never answers can be told apart from a page that never loaded.
	w.OnWindowEvent(events.Common.WindowRuntimeReady, func(*application.WindowEvent) {
		appLogf("shell: page runtime ready (ExecJS queue released)")
	})
	w.Show()
	if err := wailsApp.Run(); err != nil {
		slog.Error("wails: run failed", "error", err)
	}
}
