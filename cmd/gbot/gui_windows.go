//go:build windows

package main

import (
	"fmt"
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

// windowOptions is the seam gui_windows_test.go asserts on: runDaemon
// starts the message loop immediately, so the options are built separately.
// StartState stays maximised so the first paint covers the screen; the
// restore size only shows once the user un-maximizes.
func windowOptions(wsPort string) application.WebviewWindowOptions {
	return application.WebviewWindowOptions{
		Title:      "",
		Width:      defaultRestoreWidth,
		Height:     defaultRestoreHeight,
		StartState: application.WindowStateMaximised,
		URL:        fmt.Sprintf("http://localhost:%s/", wsPort),
	}
}

func runDaemon(inst *app.Instance, wsPort string) {
	wailsApp := application.New(application.Options{
		Name: "GBot",
	})
	w := wailsApp.Window.NewWithOptions(windowOptions(wsPort))
	w.Show()
	if err := wailsApp.Run(); err != nil {
		slog.Error("wails: run failed", "error", err)
	}
}
