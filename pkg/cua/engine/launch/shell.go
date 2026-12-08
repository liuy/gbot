//go:build windows

package launch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// procSearchPathW is kernel32!SearchPathW, the PATH-lookup rung for
// name-form targets (see searchPathExe).
var procSearchPathW = kernel32.NewProc("SearchPathW")

// shell.go ports launch_app.rs's legacy ShellExecuteExW branch: the open
// verb with SEE_MASK_NOCLOSEPROCESS | SEE_MASK_FLAG_NO_UI, nShow from
// start_minimized, a 15s bound (a blocking shell dialog on the session
// desktop cannot be dismissed by the daemon, so the request is abandoned —
// upstream's spawn_blocking thread leaks the same way), and the direct
// CreateProcessW path for an executable file target (STARTF_USESHOWWINDOW).
// The standard-user launch token is not ported (we run as the logged-in
// user).
//
// Shell-form launches never call ShellExecuteExW in this process: the call
// needs an STA thread and the daemon's pooled threads carry uia's MTA
// anchor (CoInitializeEx(STA) answers RPC_E_CHANGED_MODE there, where the
// shell call fails with "Access is denied."). They run in a short-lived
// self-helper — shellExecute spawns this executable with
// shellLaunchHelperFlag and a pristine COM state, the
// standard_user_launch.rs helper pattern with the request on stdin as one
// JSON line instead of argv.

const (
	swShownoactivate    = int32(4)
	swShowminnoactive   = int32(7)
	startfUseShowWindow = 0x0001
)

// launchShellTimeout bounds the helper wait: ShellExecuteExW returns once
// activation starts, so a healthy launch resolves in well under a second,
// while an unregistered handler can block on a modal shell dialog the
// daemon cannot see or dismiss.
const launchShellTimeout = 15 * time.Second

// helperWaitDelay bounds the helper's pipe drain after its process is gone:
// the launched target can inherit the result pipe and hold it open past
// the helper's exit, and without a bound cmd.Wait — its goroutine, the
// pipes and the process handle — would leak for the target's lifetime.
const helperWaitDelay = 2 * time.Second

// LaunchSpec is one resolved launch target.
type LaunchSpec struct {
	File      string // the ShellExecuteEx lpFile token (never an AUMID)
	Args      string
	Aumid     string // non-empty → the packaged activation path
	Minimized bool
}

// Launch runs one resolved target and returns the launched pid (0 when the
// shell didn't hand one back). Aumid routes to the packaged activation;
// everything else goes through LaunchShell's file-vs-shell routing.
func Launch(spec LaunchSpec) (uint32, error) {
	if spec.Aumid != "" {
		return LaunchUWP(spec.Aumid, spec.Args)
	}
	return LaunchShell(spec.File, spec.Args, spec.Minimized)
}

// LaunchShell is the legacy branch. A plain executable file target (an
// existing .exe path — no name lookup, no association semantics) starts via
// CreateProcessW with the nShow hint at creation: a file target needs
// nothing the shell broker provides, and the helper round-trip would only
// add a process hop. Name-form targets get a SearchPathW PATH-lookup rung
// first, so a bare name that resolves to an existing .exe launches directly
// for the same reason. What SearchPathW cannot resolve (associations,
// shell:AppsFolder parsing paths, documents) keeps the shell route —
// shellExecute, the self-helper — whose ShellExecuteExW provides the
// association semantics.
func LaunchShell(file, args string, minimized bool) (uint32, error) {
	if file == "" {
		return 0, errors.New("launch: no target file to launch")
	}
	nShow := swShownoactivate
	if minimized {
		nShow = swShowminnoactive
	}
	if isExeFile(file) {
		return createProcessFn(file, args, nShow)
	}
	if resolved := searchPathFn(file); resolved != "" {
		return createProcessFn(resolved, args, nShow)
	}
	return shellExecuteFn(file, args, nShow)
}

// The routing seams are package-level indirections (the input package's
// sendInputFn pattern) so the rung tests pin route + arguments without a
// live shell broker; production values are the real functions.
var (
	searchPathFn    = searchPathExe
	createProcessFn = createProcess
	shellExecuteFn  = shellExecute
)

// searchPathExe resolves a name-form target through SearchPathW's PATH rung
// (lpPath NULL: the loaded-application directory, the current directory, the
// system directories, then PATH) with ".exe" appended to extensionless
// names. It only claims the resolution for an existing .exe — a resolved
// document target would lose its association semantics on CreateProcessW —
// and "" on any miss so the caller falls through to the shell route.
func searchPathExe(name string) string {
	nameW, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return ""
	}
	extW, err := syscall.UTF16PtrFromString(".exe")
	if err != nil {
		return ""
	}
	buf := make([]uint16, windows.MAX_PATH)
	n, _, _ := procSearchPathW.Call(0, uintptr(unsafe.Pointer(nameW)),
		uintptr(unsafe.Pointer(extW)), uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])), 0)
	if n == 0 {
		return ""
	}
	if n > uintptr(len(buf)) {
		// The return is the required size when the buffer is too small:
		// re-ask once with that exact capacity (the +1 keeps the terminating
		// null inside the buffer whichever convention the size follows).
		buf = make([]uint16, n+1)
		n, _, _ = procSearchPathW.Call(0, uintptr(unsafe.Pointer(nameW)),
			uintptr(unsafe.Pointer(extW)), uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])), 0)
		if n == 0 || n > uintptr(len(buf)) {
			return ""
		}
	}
	resolved := syscall.UTF16ToString(buf[:n])
	if !isExeFile(resolved) {
		return ""
	}
	return resolved
}

func isExeFile(target string) bool {
	info, err := os.Stat(target)
	return err == nil && !info.IsDir() && equalFoldASCII(filepath.Ext(target), ".exe")
}

// shellExecuteError is the helper's ERR line mapped back to the in-process
// error shape — callers and tests match on this text.
type shellExecuteError struct {
	file string
	msg  string
}

func (e *shellExecuteError) Error() string {
	return fmt.Sprintf("ShellExecuteExW(%q) failed: %v", e.file, e.msg)
}

// shellExecute launches through the self-helper (helper_windows.go): the
// fresh process CoInitializeEx(STA)s on a pristine thread, runs the one
// ShellExecuteExW and reports PID <n> or ERR <message> on its stdout. The
// wait is bounded by launchShellTimeout; the helper itself makes its stdio
// non-inheritable so the target cannot hold the result pipe open.
func shellExecute(file, args string, nShow int32) (uint32, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, fmt.Errorf("launch: could not locate the gbot executable: %w", err)
	}
	req, err := json.Marshal(shellLaunchRequest{File: file, Args: args, Show: nShow})
	if err != nil {
		return 0, fmt.Errorf("launch: encode helper request: %w", err)
	}
	cmd := exec.Command(exe, shellLaunchHelperFlag)
	cmd.Stdin = bytes.NewReader(req)
	var out bytes.Buffer
	cmd.Stdout = &out
	// Separate sink: exec runs two copy goroutines, one shared buffer would
	// race the moment the helper writes anything to stderr. Only stdout is
	// parsed; stderr just needs somewhere harmless to go.
	cmd.Stderr = io.Discard
	// After the process is gone Wait closes the pipes and returns once the
	// delay elapses, so a target that still holds one cannot pin Wait's
	// goroutine (and the process handle it releases) forever.
	cmd.WaitDelay = helperWaitDelay
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("could not start the shell launch helper: %w", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(launchShellTimeout):
		// Kill and return without waiting on done: the pipe can outlive the
		// killed helper for up to helperWaitDelay (a launched target holding
		// the handle), and the verdict must not wait for it.
		_ = cmd.Process.Kill()
		return 0, shellLaunchTimeoutError(file)
	}
	pid, shellErrMsg, perr := parseHelperOutput(out.String(), cmd.ProcessState.ExitCode())
	if perr != nil {
		return 0, perr
	}
	if shellErrMsg != "" {
		return 0, &shellExecuteError{file: file, msg: shellErrMsg}
	}
	return pid, nil
}

// createProcess starts an executable file directly with
// STARTF_USESHOWWINDOW | nShow (launch_app.rs's CreateProcessW branch,
// which upstream takes only for the start_minimized .exe target).
func createProcess(file, args string, nShow int32) (uint32, error) {
	fileW, err := syscall.UTF16PtrFromString(file)
	if err != nil {
		return 0, fmt.Errorf("launch: bad target path: %w", err)
	}
	commandLineText := fmt.Sprintf("%q", file)
	if args != "" {
		commandLineText += " " + args
	}
	cmdW, err := syscall.UTF16PtrFromString(commandLineText)
	if err != nil {
		return 0, fmt.Errorf("launch: bad command line: %w", err)
	}
	var startup windows.StartupInfo
	startup.Cb = uint32(unsafe.Sizeof(startup))
	startup.Flags = startfUseShowWindow
	startup.ShowWindow = uint16(nShow)
	var proc windows.ProcessInformation
	if err := windows.CreateProcess(fileW, cmdW, nil, nil, false, 0, nil, nil, &startup, &proc); err != nil {
		return 0, fmt.Errorf("CreateProcessW(%q) failed: %v", file, err)
	}
	windows.CloseHandle(proc.Thread)
	windows.CloseHandle(proc.Process)
	return proc.ProcessId, nil
}
