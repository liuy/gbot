//go:build windows

package launch

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The helper is a short-lived copy of this executable started by
// shellExecute (shell.go) with shellLaunchHelperFlag as argv[1] —
// standard_user_launch.rs's helper pattern, kept so a shell launch never
// depends on the daemon's own COM state: the daemon's pooled threads carry
// uia's MTA anchor, where CoInitializeEx(STA) answers RPC_E_CHANGED_MODE
// (ShellExecuteEx from an MTA thread fails with "Access is denied",
// devblogs.microsoft.com/oldnewthing/20101118-00), while a fresh process
// starts with none. A wrong-mode answer is retried on a fresh thread, never
// tolerated.

var (
	kernel32            = windows.NewLazySystemDLL("kernel32.dll")
	procShellExecuteExW = shell32.NewProc("ShellExecuteExW")
	procGetProcessID    = kernel32.NewProc("GetProcessId")
	procCloseHandleL    = kernel32.NewProc("CloseHandle")
)

const (
	seeMaskNocloseProcess = 0x00000040
	seeMaskFlagNoUI       = 0x00000400

	// coinitDisableOLE1DDE keeps DDE-fallback shell verbs off OLE1 (upstream's
	// helper_shell_execute passes the same COINIT union).
	coinitDisableOLE1DDE = 0x4
)

// shellExecuteInfoW mirrors SHELLEXECUTEINFOW (ShellApi.h) field for field.
// The amd64 layout is 112 bytes: dwHotKey's 4-byte tail pad puts the
// union{hIcon, hMonitor} at 96 and hProcess at 104. ShellExecuteExW
// validates cbSize and reads the struct through that layout, so the size
// must be exact: a 104-byte copy made every call fail with "Access is
// denied", and SEE_MASK_NOCLOSEPROCESS then writes hProcess 8 bytes past
// such a struct. helper_windows_test.go pins every offset.
type shellExecuteInfoW struct {
	CBSize       uint32  // 0
	FMask        uint32  // 4
	Hwnd         uintptr // 8
	Verb         uintptr // 16
	File         uintptr // 24
	Parameters   uintptr // 32
	Directory    uintptr // 40
	Show         int32   // 48
	_pad         uint32  // 52
	InstApp      uintptr // 56
	IDList       uintptr // 64
	Class        uintptr // 72
	HkeyClass    uintptr // 80
	HotKey       uint32  // 88
	_pad2        uint32  // 92
	hIconMonitor uintptr // 96: union { HANDLE hIcon; HANDLE hMonitor; }
	hProcess     uintptr // 104
}

// RunShellLaunchHelper dispatches the hidden helper mode. It runs the one
// ShellExecuteExW, prints `PID <n>` or `ERR <message>` and reports
// (0, true) — always exit 0 once a result line was printed; every ordinary
// invocation gets (0, false) and proceeds to normal startup.
// cmd/gbot/main.go calls this before any daemon init.
func RunShellLaunchHelper() (int, bool) {
	if len(os.Args) < 2 || os.Args[1] != shellLaunchHelperFlag {
		return 0, false
	}
	makeStdioNonInheritable()
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	var req shellLaunchRequest
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &req); err != nil {
		fmt.Println(formatHelperResult(0, fmt.Sprintf("launch: bad helper request: %v", err)))
		return 0, true
	}
	pid, errMsg := helperShellLaunchWithSTA(req)
	fmt.Println(formatHelperResult(pid, errMsg))
	return 0, true
}

// makeStdioNonInheritable clears HANDLE_FLAG_INHERIT on the helper's stdio
// handles. The parent made them inheritable so the helper could receive
// them, and ShellExecuteExW starts the target with handle inheritance on:
// a target holding the result pipe's write end would keep the parent's
// Wait blocked past the helper's exit. Best-effort — the parent's
// WaitDelay is the backstop.
func makeStdioNonInheritable() {
	for _, f := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
		_ = windows.SetHandleInformation(windows.Handle(f.Fd()), windows.HANDLE_FLAG_INHERIT, 0)
	}
}

// helperShellLaunchWithSTA runs the single ShellExecuteExW on a thread whose
// CoInitializeEx(STA) succeeded, retrying CHANGED_MODE on fresh threads
// (staRetry — belt-and-braces: a fresh process normally offers clean
// threads, but the daemon-side lesson still applies if anything in the
// process init anchored another mode; ShellExecuteExW on a wrong-mode
// apartment fails with access denied). The single-shot protocol is
// preserved: the shell call runs only after a successful init, so at most
// one runs and one result line is printed.
func helperShellLaunchWithSTA(req shellLaunchRequest) (uint32, string) {
	type attempt struct {
		res     staInitResult
		pid     uint32
		errMsg  string
		initErr error
	}
	var pid uint32
	var errMsg string
	err := staRetry(func() (staInitResult, error) {
		ch := make(chan attempt, 1)
		go func() {
			// The apartment binds to the OS thread and the Go runtime may
			// migrate goroutines: pin the thread for the init + shell call
			// (upstream's Rust helper is single-threaded by construction).
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			hr := coInitExSTA(coinitAPARTMENTTHREADED | coinitDisableOLE1DDE)
			switch staInitClassify(hr) {
			case staInitOK:
				p, m := helperShellExecute(req.File, req.Args, req.Show)
				ch <- attempt{res: staInitOK, pid: p, errMsg: m}
			case staInitChangedMode:
				ch <- attempt{res: staInitChangedMode, initErr: &staChangedModeError{hr: hr}}
			default:
				ch <- attempt{res: staInitFailed, initErr: fmt.Errorf("COM STA init failed: hr=0x%08x", hr)}
			}
		}()
		a := <-ch
		pid, errMsg = a.pid, a.errMsg
		return a.res, a.initErr
	})
	if err != nil {
		return 0, err.Error()
	}
	return pid, errMsg
}

// helperShellExecute runs the single ShellExecuteExW (open verb,
// SEE_MASK_NOCLOSEPROCESS | SEE_MASK_FLAG_NO_UI) and reports the hProcess
// pid — 0 when the verb didn't create a process (document activation, a
// URL handed to a running handler) — or the shell error text.
func helperShellExecute(file, args string, nShow int32) (pidOut uint32, errMsg string) {
	fileW, err := syscall.UTF16PtrFromString(file)
	if err != nil {
		return 0, fmt.Sprintf("launch: bad target path: %v", err)
	}
	verbW, _ := syscall.UTF16PtrFromString("open")
	var argsW *uint16
	if args != "" {
		argsW, err = syscall.UTF16PtrFromString(args)
		if err != nil {
			return 0, fmt.Sprintf("launch: bad arguments: %v", err)
		}
	}
	var info shellExecuteInfoW
	info.CBSize = uint32(unsafe.Sizeof(info))
	info.FMask = seeMaskNocloseProcess | seeMaskFlagNoUI
	info.Verb = uintptr(unsafe.Pointer(verbW))
	info.File = uintptr(unsafe.Pointer(fileW))
	if argsW != nil {
		info.Parameters = uintptr(unsafe.Pointer(argsW))
	}
	info.Show = nShow
	ok, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&info)))
	if ok == 0 {
		return 0, callErr.Error()
	}
	if h := info.hProcess; h != 0 && h != ^uintptr(0) {
		// hProcess is INVALID_HANDLE_VALUE when the verb didn't create a
		// process (document activation) — pid stays 0.
		p, _, _ := procGetProcessID.Call(h)
		pidOut = uint32(p)
		procCloseHandleL.Call(h)
	}
	return pidOut, ""
}
