//go:build windows

// Package launch is the shell/launch COM layer: the STA thread hop, the
// Start Menu .lnk scan (IShellLinkW + IPersistFile), the shell:AppsFolder
// enumeration (IShellItem/IShellItem2/IEnumShellItems) and the app-name
// resolution, plus the write side — the ShellExecuteExW self-helper
// (shell.go / helper_windows.go) and the UWP activation (uwp.go).
package launch

import (
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	ole32                           = windows.NewLazySystemDLL("ole32.dll")
	shell32                         = windows.NewLazySystemDLL("shell32.dll")
	combase                         = windows.NewLazySystemDLL("combase.dll")
	procCoInitializeExSTA           = ole32.NewProc("CoInitializeEx")
	procCoCreateInstance            = ole32.NewProc("CoCreateInstance")
	procSHCreateItemFromParsingName = shell32.NewProc("SHCreateItemFromParsingName")
	procWindowsCreateString         = combase.NewProc("WindowsCreateString")
	procWindowsDeleteString         = combase.NewProc("WindowsDeleteString")
)

const (
	coinitAPARTMENTTHREADED = 0x2
	clsctxInprocServer      = 0x1
	clsctxLocalServer       = 0x4
)

// The GUIDs, PKEY_AppUserModel_ID and sigdnNormalDisplay live in vt_gen.go
// (generated from ShObjIdl_core.h / ObjIdl.h / ShlGuid.h / propkey.h —
// windows.GUIDFromString string parsing is retired).

// vtCall is the fixed-arity vtable dispatcher (same shape as uia's). The
// args slice is spread whole (Go rejects positional-plus-spread calls) so no
// arity panics for future wrappers.
func vtCall(fn, self uintptr, args ...uintptr) uintptr {
	all := make([]uintptr, 0, len(args)+1)
	all = append(all, self)
	all = append(all, args...)
	hr, _, _ := syscall.SyscallN(fn, all...)
	return hr
}

func vtblOf(obj unsafe.Pointer) *[64]uintptr {
	return (*[64]uintptr)(*(*unsafe.Pointer)(obj))
}

func releaseCOM(obj unsafe.Pointer) {
	if obj != nil {
		v := vtblOf(obj)
		vtCall(v[2], uintptr(obj))
	}
}

// qi returns a new interface reference for iid.
func qi(obj unsafe.Pointer, iid *windows.GUID) (unsafe.Pointer, bool) {
	v := vtblOf(obj)
	var out unsafe.Pointer
	hr := vtCall(v[0], uintptr(obj), uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out)))
	if hrFailed(hr) || out == nil {
		return nil, false
	}
	return out, true
}

// ── DoSTA: the shell COM hop ─────────────────────────────────────────────────

var staOnce sync.Once

// coInitExSTA is the CoInitializeEx seam (tests inject CHANGED_MODE hr
// sequences through it to pin the retry wiring without real COM state).
var coInitExSTA = func(flags uint32) uintptr {
	hr, _, _ := procCoInitializeExSTA.Call(0, uintptr(flags))
	return hr
}

// DoSTA runs fn on a fresh OS thread inside an STA, mirroring upstream's
// thread init for the shell COM (the Start Menu scan, UWP activation and
// AppsFolder enumeration all init STA upstream). Every interface is released
// inside fn; the thread exits right after, so no pump loop is needed
// (outgoing STA calls pump internally).
//
// RPC_E_CHANGED_MODE is not tolerated: a goroutine can land on one of the
// daemon's pooled threads that anchors uia's MTA, and running the shell COM
// on a wrong-mode apartment fails with access denied. staRetry instead
// re-spawns on a fresh thread until CoInitializeEx sees a clean one.
func DoSTA(fn func() error) error {
	return staRetry(func() (staInitResult, error) {
		type attempt struct {
			res staInitResult
			err error
		}
		ch := make(chan attempt, 1)
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			// A panicking daemon goroutine kills the process: surface
			// fn's panic as the call's error instead.
			defer func() {
				if r := recover(); r != nil {
					ch <- attempt{staInitFailed, fmt.Errorf("shell COM call panicked: %v", r)}
				}
			}()
			hr := coInitExSTA(coinitAPARTMENTTHREADED)
			switch staInitClassify(hr) {
			case staInitOK:
				ch <- attempt{staInitOK, fn()}
			case staInitChangedMode:
				ch <- attempt{staInitChangedMode, &staChangedModeError{hr: hr}}
			default:
				ch <- attempt{staInitFailed, fmt.Errorf("COM STA init failed: hr=0x%08x", hr)}
			}
		}()
		a := <-ch
		return a.res, a.err
	})
}

// EnsureSTA installs the process-wide STA anchor the same way uia.Init
// anchors the MTA: shell COM pointers may outlive a single DoSTA call.
func EnsureSTA() {
	staOnce.Do(func() {
		go func() {
			runtime.LockOSThread()
			_, _, _ = procCoInitializeExSTA.Call(0, uintptr(coinitAPARTMENTTHREADED))
			block := make(chan struct{})
			<-block // never closed
		}()
	})
}
