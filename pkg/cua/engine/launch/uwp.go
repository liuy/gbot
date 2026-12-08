//go:build windows

package launch

import (
	"fmt"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// uwp.go ports launch_uwp.rs: the packaged-app activation through
// IApplicationActivationManager (STA + CLSCTX_LOCAL_SERVER), the
// synchronous best-effort foreground restore after activation, and the
// Session-0 short-circuit (ActivateApplication relies on the per-user AppX
// runtime that doesn't exist in services; calling it in Session 0 hangs
// indefinitely).

var procGetCurrentProcessID = kernel32.NewProc("GetCurrentProcessId")
var procProcessIDToSessionID = kernel32.NewProc("ProcessIdToSessionId")

// currentSessionID reports the calling process's terminal-services session.
func currentSessionID() (uint32, bool) {
	pid, _, _ := procGetCurrentProcessID.Call()
	var session uint32
	if r, _, _ := procProcessIDToSessionID.Call(pid, uintptr(unsafe.Pointer(&session))); r == 0 {
		return 0, false
	}
	return session, true
}

// LaunchUWP activates the packaged app `aumid` and returns its pid
// (launch_uwp.rs launch_uwp). The foreground restore runs inside the same
// STA call, right after ActivateApplication.
func LaunchUWP(aumid, args string) (pidOut uint32, errOut error) {
	// Session-0 short-circuit: fail fast so tools / tests don't time out
	// silently.
	if session, ok := currentSessionID(); ok && session == 0 {
		return 0, fmt.Errorf(
			"UWP activation of %q requires an interactive session — current process is in "+
				"Session 0 (services). Re-run from an interactive logon (RDP, console, or "+
				"scheduled task in the user's session).", aumid)
	}
	// The same UTF-16 validity check the generated wrapper applies, up front
	// so a bad AUMID/argument string fails with its own message.
	if _, err := syscall.UTF16PtrFromString(aumid); err != nil {
		return 0, fmt.Errorf("launch: bad aumid: %w", err)
	}
	if _, err := syscall.UTF16PtrFromString(args); err != nil {
		return 0, fmt.Errorf("launch: bad arguments: %w", err)
	}
	err := DoSTA(func() error {
		// AAM is a local-server COM object that historically requires STA on
		// the calling thread; DoSTA provides the apartment.
		var manager unsafe.Pointer
		hr, _, _ := procCoCreateInstance.Call(
			uintptr(unsafe.Pointer(&clsidAppActivationManager)),
			0,
			uintptr(clsctxLocalServer),
			uintptr(unsafe.Pointer(&iidIApplicationActivationManager)),
			uintptr(unsafe.Pointer(&manager)),
		)
		if hrFailed(hr) {
			return fmt.Errorf("CoCreateInstance(ApplicationActivationManager) failed: 0x%x", hr)
		}
		defer releaseCOM(manager)

		// Snapshot the prior foreground BEFORE activation — that's our
		// restore target. Captured even if null; the restore is a no-op then.
		priorFG, _, _ := procGetForegroundWindowSTA.Call()
		pid, ok := (&activationManager{ptr: manager}).activateApplication(aumid, args)
		if !ok {
			return fmt.Errorf("ActivateApplication(%q) failed", aumid)
		}
		restoreForegroundBestEffort(priorFG)
		pidOut = pid
		return nil
	})
	return pidOut, err
}

var procGetForegroundWindowSTA = windows.NewLazySystemDLL("user32.dll").NewProc("GetForegroundWindow")
var procKeybdEventSTA = windows.NewLazySystemDLL("user32.dll").NewProc("keybd_event")

// restoreForegroundBestEffort ports launch_uwp.rs
// restore_foreground_best_effort: claim "owner of last input" with the
// reserved VK_NONAME key so SetForegroundWindow isn't dropped by the
// foreground lock, then retry ≤ 3 times at 50ms. Failures are swallowed —
// the launch itself succeeded and a focus-restore corner case must not fail
// the tool call.
func restoreForegroundBestEffort(priorFG uintptr) {
	if priorFG == 0 {
		return
	}
	const (
		vkNoname    = 0xFC
		keyeventfUp = 0x2
	)
	procKeybdEventSTA.Call(uintptr(vkNoname), 0, 0, 0)
	procKeybdEventSTA.Call(uintptr(vkNoname), 0, uintptr(keyeventfUp), 0)
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(50 * time.Millisecond)
		}
		isWin, _, _ := procIsWindowSTA.Call(priorFG)
		if isWin == 0 {
			return
		}
		ok, _, _ := procSetForegroundWindowSTA.Call(priorFG)
		if ok != 0 {
			return
		}
	}
}

var (
	procIsWindowSTA            = windows.NewLazySystemDLL("user32.dll").NewProc("IsWindow")
	procSetForegroundWindowSTA = windows.NewLazySystemDLL("user32.dll").NewProc("SetForegroundWindow")
)
