//go:build windows

// Package backend is the engine.Backend implementation: windows wiring
// over the win32/uia/capture/launch packages. backend_other.go builds the
// cross-platform stub on every other GOOS.
package backend

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/liuy/gbot/pkg/cua/engine"
	"github.com/liuy/gbot/pkg/cua/engine/capture"
	"github.com/liuy/gbot/pkg/cua/engine/input"
	"github.com/liuy/gbot/pkg/cua/engine/launch"
	"github.com/liuy/gbot/pkg/cua/engine/uia"
	"github.com/liuy/gbot/pkg/cua/engine/win32"
)

func init() {
	engine.SetDefaultBackend(New)
	// The click ladder's UWP foreground-steal shield: the tool layer's pure
	// rungs call through this hook, so a XAML host cannot self-foreground on
	// a UIA-driven Invoke / Toggle / Select / Expand.
	engine.SetUWPBypassHook(uia.RunWithUWPBypass)
}

// windowsBackend is the real wiring.
type windowsBackend struct {
	initOnce sync.Once
	initErr  error
}

// New builds the windows backend. The constructor is registered as the
// engine's default via init.
func New() engine.Backend {
	return &windowsBackend{}
}

// Init prepares DPI awareness (process-level, the daemon exe has no
// manifest), the MTA anchor and the STA anchor.
func (b *windowsBackend) Init() error {
	b.initOnce.Do(func() {
		if err := win32.Init(); err != nil {
			b.initErr = err
			return
		}
		uia.Init()
		launch.EnsureSTA()
	})
	return b.initErr
}

func (b *windowsBackend) ListProcesses() ([]engine.Process, error) {
	procs := win32.ListProcesses()
	out := make([]engine.Process, len(procs))
	for i, p := range procs {
		out[i] = engine.Process{PID: p.PID, ParentPID: p.ParentPID, Name: p.Name}
	}
	return out, nil
}

func (b *windowsBackend) PackageIdentity(pid uint32) engine.PackageIdentity {
	id := win32.PackageIdentityOf(pid)
	return engine.PackageIdentity{FamilyName: id.FamilyName, Aumid: id.Aumid}
}

func toEngineWindow(w *win32.Window) engine.Window {
	if w == nil {
		return engine.Window{}
	}
	return engine.Window{
		Hwnd: w.Hwnd, PID: w.PID, Title: w.Title,
		X: w.X, Y: w.Y, W: w.W, H: w.H,
		OnScreen: w.OnScreen, Minimized: w.Minimized,
	}
}

func (b *windowsBackend) ListWindows(pid *uint32) ([]engine.Window, error) {
	wins := win32.ListWindows(pid)
	out := make([]engine.Window, len(wins))
	for i := range wins {
		out[i] = toEngineWindow(&wins[i])
	}
	return out, nil
}

func (b *windowsBackend) WindowOwnerPID(hwnd uint64) (uint32, bool) {
	return win32.WindowOwnerPID(hwnd)
}

func (b *windowsBackend) WindowInfoByHandle(hwnd uint64) (engine.Window, bool) {
	w := win32.WindowInfoByHandle(hwnd)
	if w == nil {
		return engine.Window{}, false
	}
	return toEngineWindow(w), true
}

func (b *windowsBackend) ClassName(hwnd uint64) string {
	return win32.WindowClassName(hwnd)
}

func (b *windowsBackend) IsIconic(hwnd uint64) bool {
	return win32.IsIconic(hwnd)
}

func (b *windowsBackend) Metrics() engine.Metrics {
	m := win32.Metrics()
	return engine.Metrics{
		ScreenW: m.ScreenW, ScreenH: m.ScreenH,
		VirtX: m.VirtX, VirtY: m.VirtY, VirtW: m.VirtW, VirtH: m.VirtH,
	}
}

func (b *windowsBackend) ResolveUWPHostWindow(appPID uint32) (engine.Window, bool) {
	w := win32.ResolveUWPHostWindow(appPID)
	if w == nil {
		return engine.Window{}, false
	}
	return toEngineWindow(w), true
}

func (b *windowsBackend) RelatedProcesses(rootPID uint32) []uint32 {
	procs, _ := b.ListProcesses()
	return engine.RelatedProcessesFromProcesses(rootPID, procs)
}

func (b *windowsBackend) ListInstalledApps() ([]engine.InstalledApp, error) {
	apps, err := launch.ListInstalledApps()
	if err != nil {
		return nil, err
	}
	out := make([]engine.InstalledApp, len(apps))
	for i, a := range apps {
		out[i] = engine.InstalledApp{
			Name: a.Name, BundleID: a.BundleID, LaunchPath: a.LaunchPath,
			Kind: a.Kind, LastUsed: a.LastUsed,
		}
	}
	return out, nil
}

func (b *windowsBackend) ResolveAppsFolderTarget(name string) (string, engine.AppsFolderKind, error) {
	target, kind, err := launch.ResolveAppsFolderTarget(name)
	if err != nil {
		return "", engine.AppsFolderMiss, err
	}
	switch kind {
	case launch.AppsFolderPackaged:
		return target, engine.AppsFolderPackaged, nil
	case launch.AppsFolderShell:
		return target, engine.AppsFolderShell, nil
	}
	return "", engine.AppsFolderMiss, nil
}

func (b *windowsBackend) WindowCaptureOrigin(hwnd uint64) (int32, int32, bool) {
	return capture.WindowCaptureOrigin(hwnd)
}

// captureBudget bounds the GDI capture. PrintWindow sends into the target's
// UI thread, and a target whose pump stopped mid-session never answers (a
// seen wedge: the handler goroutine sat in the PrintWindow syscall for 2+
// minutes, so the client's call had no reply until the binary's 5-minute
// alarm) — the same abandon shape as the UIA walk
// backstop (walker.go), minus the fabricated result: a window whose thread
// stopped pumping has no pixels to give.
const captureBudget = 5 * time.Second

func (b *windowsBackend) CaptureWindow(hwnd uint64) (engine.Image, error) {
	type captured struct {
		img engine.Image
		err error
	}
	ch := make(chan captured, 1)
	go func() {
		// guardTool recovers the tool handler's goroutine, but the capture
		// runs on its own (the budget select needs that), so a capture-side
		// panic — the LazyProc wrong-DLL class — would otherwise exit the
		// process (2026-12-11 daemon death). Surface it as a tool error.
		defer func() {
			if r := recover(); r != nil {
				// The stack is the point: the LazyProc wrong-DLL class is only
				// diagnosable from the frame that panicked (guardTool's shape).
				slog.Error("window capture panic", "hwnd", fmt.Sprintf("0x%x", hwnd), "panic", r, "stack", string(debug.Stack()))
				select {
				case ch <- captured{engine.Image{}, fmt.Errorf("window capture panicked for hwnd 0x%x: %v", hwnd, r)}:
				default:
				}
			}
		}()
		pix, w, h, _, occluded, err := capture.CaptureWindow(hwnd)
		// the get_window_state tool reads the refusal text; occlusion rides the pixels path
		_ = occluded
		if err != nil {
			ch <- captured{engine.Image{}, err}
			return
		}
		ch <- captured{engine.Image{Pix: pix, W: int(w), H: int(h), ScaleFactor: 1.0}, nil}
	}()
	select {
	case c := <-ch:
		return c.img, c.err
	case <-time.After(captureBudget):
		return engine.Image{}, fmt.Errorf(
			"window capture abandoned after %s: PrintWindow never returned for hwnd 0x%x — "+
				"its UI thread stopped pumping, so there are no pixels; act on the tree instead",
			captureBudget, hwnd)
	}
}

func (b *windowsBackend) CaptureScreen() (engine.Image, error) {
	pix, w, h, scaleFactor, err := capture.CaptureScreen()
	if err != nil {
		return engine.Image{}, err
	}
	return engine.Image{Pix: pix, W: int(w), H: int(h), ScaleFactor: scaleFactor}, nil
}

func (b *windowsBackend) WalkTree(hwnd uint64, query string, maxElements, maxDepth int, timeout time.Duration) (*engine.Tree, error) {
	// with_read_while_minimized(iconic_before || window_is_iconic(hwnd)):
	// the geometry of a minimized window's elements is the iconic sentinel
	// even after a restore, so the onscreen resolver distrusts it.
	iconicBefore := win32.IsIconic(hwnd)
	tree, err := uia.Walk(hwnd, query, maxElements, maxDepth, timeout)
	if err != nil {
		return nil, err
	}
	tree.ReadWhileMinimized = iconicBefore || win32.IsIconic(hwnd)
	return tree, nil
}

func (b *windowsBackend) BringToFront(hwnd uint64) (engine.BringResult, error) {
	// port of tools/bring_to_front.rs's spawn_blocking body.
	if !win32.IsWindow(hwnd) {
		return engine.BringResult{}, fmt.Errorf("hwnd 0x%x is not a valid window", hwnd)
	}
	var res engine.BringResult
	err := input.Do(func() error {
		// The transaction spans ForceForegroundAssisted's AttachThreadInput
		// attach/detach pair: it must stay on one locked thread.
		res.PrevFG = win32.ForegroundWindow()

		// Iconic windows have no rendered pixels and live at the sentinel
		// (-32000, -32000) position. Restore before changing z-order so
		// bring_to_front is also the advertised recovery path for capture.
		res.Restored = win32.IsIconic(hwnd)
		if res.Restored {
			if err := win32.ShowWindowAsync(hwnd, swRestore); err != nil {
				return err
			}
			for i := 0; i < 20; i++ {
				if !win32.IsIconic(hwnd) {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			if win32.IsIconic(hwnd) {
				return fmt.Errorf("restore request did not complete for minimized hwnd 0x%x", hwnd)
			}
		}

		// Lock-free z-order raise FIRST (HWND_TOPMOST → HWND_NOTOPMOST with
		// SWP_NOACTIVATE): the window reaches the visible front even when the
		// foreground-lock denies focus — SetWindowPos z-order is not gated by
		// the foreground lock.
		res.Raised = win32.SetWindowPosRaiseNoActivate(hwnd)

		// The caller explicitly requested a visible transition, so the shared
		// foreground helper may claim the most-recent-input token.
		_ = win32.ForceForegroundAssisted(hwnd)
		res.NowFG = win32.ForegroundWindow()
		return nil
	})
	if err != nil {
		return engine.BringResult{}, err
	}
	return res, nil
}

const swRestore = 9

func (b *windowsBackend) ForegroundWindow() uint64 {
	return win32.ForegroundWindow()
}

func (b *windowsBackend) RestoreForeground(prev uint64, pid uint32) {
	// NON-blocking: upstream tokio::spawn(restore_foreground_polling_best_effort).
	go func() {
		// Upstream's tokio::spawn isolates a panicking task to itself; a
		// panicking Go goroutine kills the whole daemon, and this one
		// did — the best-effort restore must never take the process down.
		defer func() {
			if r := recover(); r != nil {
				slog.Warn("restore_foreground goroutine panicked", "panic", r)
			}
		}()
		win32.RestoreForegroundPollingBestEffort(prev, pid)
	}()
}

func (b *windowsBackend) ShowWindow(hwnd uint64, cmd uint32) error {
	return win32.ShowWindow(hwnd, cmd)
}

// Input transactions and launch execution, wired to pkg/cua/engine/input
// and launch. Each transaction runs on a dedicated LockOSThread goroutine
// inside the input package; the tool layer owns the prevFG capture +
// RestoreForeground around ClickScreen.

func (b *windowsBackend) ClickScreen(hwnd uint64, x, y int32, button string, count int) error {
	return input.SendClickSynthesizedActiveMods(hwnd, x, y, count, button)
}

func (b *windowsBackend) DragScreen(ctx context.Context, hwnd uint64, sxFrom, syFrom, sxTo, syTo int32, durationMs, steps int, button string, modifiers []string) error {
	return input.SendDragSynthesizedActiveMods(ctx, hwnd, sxFrom, syFrom, sxTo, syTo, durationMs, steps, button, modifiers)
}

func (b *windowsBackend) CursorPosition() (int32, int32) {
	return win32.CursorPos()
}

func (b *windowsBackend) ScreenSize() (int32, int32, float64) {
	m := win32.Metrics()
	dpi := win32.SystemDpi()
	scale := 1.0
	if dpi != 0 {
		scale = float64(dpi) / 96.0
	}
	return m.ScreenW, m.ScreenH, scale
}

func (b *windowsBackend) Wheel(x, y int32, ticks int32, horizontal bool) error {
	return input.SendWheelSynthesized(x, y, ticks, horizontal)
}

func (b *windowsBackend) TypeText(ctx context.Context, hwnd uint64, text string, focus func() error) error {
	return input.SendTextSynthesizedAfterFocus(ctx, hwnd, text, focus)
}

func (b *windowsBackend) PressKey(hwnd uint64, key string, mods []string, focus func() error) error {
	return input.SendKeySynthesizedAfterFocus(hwnd, key, mods, focus)
}

func (b *windowsBackend) Launch(spec engine.LaunchSpec) (uint32, error) {
	return launch.Launch(launch.LaunchSpec{
		File:      spec.File,
		Args:      spec.Args,
		Aumid:     spec.Aumid,
		Minimized: spec.Minimized,
	})
}

func (b *windowsBackend) Kill(pid uint32) error {
	return win32.KillProcess(pid)
}

func (b *windowsBackend) SendClose(hwnd uint64) error {
	return win32.SendCloseMsg(hwnd)
}

func (b *windowsBackend) WaitForProcessExit(pid uint32, timeout time.Duration) bool {
	return win32.WaitForProcessExit(pid, timeout)
}

// BackendCloser: nothing process-wide to release (the MTA anchor thread
// dies with the process; snapshots' elements release with the engine store).
func (b *windowsBackend) Close() error { return nil }

var _ engine.Backend = (*windowsBackend)(nil)
