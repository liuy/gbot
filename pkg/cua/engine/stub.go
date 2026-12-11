package engine

import (
	"context"
	"time"
)

// The cross-platform stub backend: non-Windows builds and engine-only
// processes get one whose every method refuses with unsupported_platform,
// except the value-shaped members. package backend's backend_other.go New()
// returns this same stub, so the daemon's mount needs no platform switch.

type stubBackend struct{}

// NewStubBackend builds the unsupported-platform backend.
func NewStubBackend() Backend { return stubBackend{} }

func (stubBackend) Init() error { return nil }

func (stubBackend) refuse() *Refusal { return UnsupportedPlatform() }

func (b stubBackend) ListProcesses() ([]Process, error)          { return nil, b.refuse() }
func (b stubBackend) PackageIdentity(uint32) PackageIdentity     { return PackageIdentity{} }
func (b stubBackend) ListWindows(*uint32) ([]Window, error)      { return nil, b.refuse() }
func (stubBackend) WindowOwnerPID(uint64) (uint32, bool)         { return 0, false }
func (stubBackend) WindowInfoByHandle(uint64) (Window, bool)     { return Window{}, false }
func (stubBackend) ClassName(uint64) string                      { return "" }
func (stubBackend) IsIconic(uint64) bool                         { return false }
func (b stubBackend) Metrics() Metrics                           { return Metrics{} }
func (b stubBackend) ResolveUWPHostWindow(uint32) (Window, bool) { return Window{}, false }
func (b stubBackend) RelatedProcesses(uint32) []uint32           { return nil }
func (b stubBackend) ListInstalledApps() ([]InstalledApp, error) { return nil, b.refuse() }
func (stubBackend) ResolveAppsFolderTarget(string) (string, AppsFolderKind, error) {
	return "", AppsFolderMiss, nil
}
func (stubBackend) WindowCaptureOrigin(uint64) (int32, int32, bool) { return 0, 0, false }
func (b stubBackend) CaptureWindow(uint64) (Image, error)           { return Image{}, b.refuse() }
func (b stubBackend) CaptureScreen() (Image, error)                 { return Image{}, b.refuse() }
func (b stubBackend) WalkTree(uint64, string, int, int, time.Duration) (*Tree, error) {
	return nil, b.refuse()
}
func (b stubBackend) BringToFront(uint64) (BringResult, error) { return BringResult{}, b.refuse() }
func (stubBackend) ForegroundWindow() uint64                   { return 0 }
func (stubBackend) RestoreForeground(uint64, uint32)           {}
func (b stubBackend) ShowWindow(uint64, uint32) error          { return b.refuse() }
func (b stubBackend) ClickScreen(uint64, int32, int32, string, int) error {
	return b.refuse()
}
func (b stubBackend) DragScreen(context.Context, uint64, int32, int32, int32, int32, int, int, string, []string) error {
	return b.refuse()
}
func (stubBackend) CursorPosition() (int32, int32)          { return 0, 0 }
func (stubBackend) ScreenSize() (int32, int32, float64)     { return 0, 0, 1 }
func (b stubBackend) Wheel(int32, int32, int32, bool) error { return b.refuse() }
func (b stubBackend) TypeText(context.Context, uint64, string, func() error) error {
	return b.refuse()
}
func (b stubBackend) PressKey(uint64, string, []string, func() error) error {
	return b.refuse()
}
func (b stubBackend) Launch(LaunchSpec) (uint32, error) { return 0, b.refuse() }
func (b stubBackend) Kill(uint32) error                 { return b.refuse() }
func (b stubBackend) SendClose(uint64) error            { return b.refuse() }
func (stubBackend) WaitForProcessExit(uint32, time.Duration) bool {
	return false
}
