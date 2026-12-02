//go:build windows

package main

import (
	"fmt"
	"log/slog"

	"github.com/liuy/gbot/pkg/app"
	"github.com/wailsapp/wails/v3/pkg/application"
)

// windowOptions is the seam gui_windows_test.go asserts on: runDaemon
// starts the message loop immediately, so the options are built separately.
func windowOptions(wsPort string) application.WebviewWindowOptions {
	return application.WebviewWindowOptions{
		Title:      "",
		Width:      1200,
		Height:     800,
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
