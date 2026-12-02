//go:build windows

package main

import (
	"testing"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// The window must open maximized: a fixed 1200x800 normal-state window
// is taller than small screens (the win11 test container is 1280x800) and
// Windows centers it, pushing the title bar and the wui header off-screen
// with no way to drag it back.
func TestWindowOptionsStartMaximised(t *testing.T) {
	opts := windowOptions("1234")
	if opts.StartState != application.WindowStateMaximised {
		t.Fatalf("StartState = %v, want WindowStateMaximised", opts.StartState)
	}
	if want := "http://localhost:1234/"; opts.URL != want {
		t.Fatalf("URL = %q, want %q", opts.URL, want)
	}
}
