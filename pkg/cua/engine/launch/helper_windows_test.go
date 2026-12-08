//go:build windows

package launch

import (
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The `go test` binary has no cmd/gbot main(), but the tests below re-exec
// the test binary itself (os.Executable + shellLaunchHelperFlag). This init
// gives the test binary the same helper entry main.go installs in
// production: when argv[1] is the flag it runs the helper body and exits
// before the testing framework starts.
func init() {
	if code, ok := RunShellLaunchHelper(); ok {
		os.Exit(code)
	}
}

func TestShellExecuteThroughHelperLaunches(t *testing.T) {
	// Full chain: parent → self-helper spawn → pristine STA →
	// ShellExecuteExW → PID protocol line → parsed pid. cmd exits instantly.
	pid, err := shellExecute(`C:\Windows\System32\cmd.exe`, "/c exit 7", swShownoactivate)
	if err != nil {
		t.Fatalf("shellExecute(cmd.exe): %v", err)
	}
	if pid == 0 {
		t.Fatal("helper launch returned pid 0 for a process-creating verb")
	}
}

func TestShellExecuteHelperMapsErrToTypedError(t *testing.T) {
	// The helper's ERR line must come back as the typed error with the
	// in-process text shape; the OS message is locale-dependent, so only
	// the shape is pinned, not the message text.
	_, err := shellExecute("gbot-cua-no-such-app-xyz", "", swShownoactivate)
	if err == nil {
		t.Fatal("shell lookup of a nonexistent app must fail")
	}
	var se *shellExecuteError
	if !errors.As(err, &se) {
		t.Fatalf("err %T is not *shellExecuteError: %v", err, err)
	}
	if se.file != "gbot-cua-no-such-app-xyz" {
		t.Fatalf("shellExecuteError.file = %q", se.file)
	}
	if !strings.HasPrefix(err.Error(), `ShellExecuteExW("gbot-cua-no-such-app-xyz") failed: `) {
		t.Fatalf("error text shape changed: %v", err)
	}
	if se.msg == "" {
		t.Fatal("shellExecuteError.msg is empty — the shell error did not survive the protocol")
	}
}

// helperTestFlags swaps the CoInitializeEx seam for an injected sequence.
func helperTestFlags(t *testing.T, hr func(call int) uintptr) *atomic.Int32 {
	t.Helper()
	withFastSTARetry(t)
	prev := coInitExSTA
	var calls atomic.Int32
	coInitExSTA = func(uint32) uintptr {
		return hr(int(calls.Add(1)))
	}
	t.Cleanup(func() { coInitExSTA = prev })
	return &calls
}

func TestHelperShellLaunchWithSTA_RetriesChangedModeThenLaunches(t *testing.T) {
	calls := helperTestFlags(t, func(call int) uintptr {
		if call == 1 {
			return rpcEChangedMode
		}
		return 0
	})
	pid, errMsg := helperShellLaunchWithSTA(shellLaunchRequest{
		File: `C:\Windows\System32\cmd.exe`, Args: "/c exit 7", Show: swShownoactivate,
	})
	if errMsg != "" {
		t.Fatalf("errMsg = %q, want empty", errMsg)
	}
	if pid == 0 {
		t.Fatal("pid 0 for a process-creating verb")
	}
	if c := calls.Load(); c != 2 {
		t.Fatalf("CoInitializeEx calls = %d, want 2 (one CHANGED_MODE miss, one hit)", c)
	}
}

func TestHelperShellLaunchWithSTA_ChangedModeExhaustionKeepsSingleShot(t *testing.T) {
	calls := helperTestFlags(t, func(int) uintptr { return rpcEChangedMode })
	pid, errMsg := helperShellLaunchWithSTA(shellLaunchRequest{
		File: `C:\Windows\System32\cmd.exe`, Args: "/c exit 0", Show: swShownoactivate,
	})
	if pid != 0 {
		t.Fatalf("pid = %d, want 0 when STA init never succeeded", pid)
	}
	if got, want := errMsg, "COM STA init failed: hr=0x80010106"; got != want {
		t.Fatalf("errMsg = %q, want %q", got, want)
	}
	if c := calls.Load(); c != 8 {
		t.Fatalf("CoInitializeEx calls = %d, want 8 (the exhaustion bound, pinned literally)", c)
	}
}

// TestShellExecuteInfoWABILayout pins shellExecuteInfoW against the
// SHELLEXECUTEINFOW header layout on amd64. ShellExecuteExW validates cbSize
// and reads/writes the struct through this exact layout (hProcess through
// the last slot), so a drift would either fail every call or read garbage
// as the pid.
func TestShellExecuteInfoWABILayout(t *testing.T) {
	var info shellExecuteInfoW
	pins := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"sizeof", unsafe.Sizeof(info), 112},
		{"CBSize", unsafe.Offsetof(info.CBSize), 0},
		{"FMask", unsafe.Offsetof(info.FMask), 4},
		{"Hwnd", unsafe.Offsetof(info.Hwnd), 8},
		{"Verb", unsafe.Offsetof(info.Verb), 16},
		{"File", unsafe.Offsetof(info.File), 24},
		{"Parameters", unsafe.Offsetof(info.Parameters), 32},
		{"Directory", unsafe.Offsetof(info.Directory), 40},
		{"Show", unsafe.Offsetof(info.Show), 48},
		{"InstApp", unsafe.Offsetof(info.InstApp), 56},
		{"IDList", unsafe.Offsetof(info.IDList), 64},
		{"Class", unsafe.Offsetof(info.Class), 72},
		{"HkeyClass", unsafe.Offsetof(info.HkeyClass), 80},
		{"HotKey", unsafe.Offsetof(info.HotKey), 88},
		{"hIconMonitor", unsafe.Offsetof(info.hIconMonitor), 96},
		{"hProcess", unsafe.Offsetof(info.hProcess), 104},
	}
	for _, p := range pins {
		if p.got != p.want {
			t.Errorf("%s = %d, want %d", p.name, p.got, p.want)
		}
	}
}

// TestMakeStdioNonInheritable pins the handle bound through a fresh pipe
// standing in for stdout (os.Pipe hands out inheritable handles, the same
// property the parent's exec gives the helper's real stdio): after the
// call the handle is no longer inheritable, so a target ShellExecuteExW
// starts cannot keep the parent's result pipe open.
func TestMakeStdioNonInheritable(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
	oldStdout := os.Stdout
	os.Stdout = w
	t.Cleanup(func() { os.Stdout = oldStdout })

	inheritable := func() bool {
		var flags uint32
		ok, _, err := kernel32.NewProc("GetHandleInformation").Call(w.Fd(), uintptr(unsafe.Pointer(&flags)))
		if ok == 0 {
			t.Fatalf("GetHandleInformation: %v", err)
		}
		return flags&windows.HANDLE_FLAG_INHERIT != 0
	}
	if !inheritable() {
		t.Fatal("the fresh pipe handle is not inheritable: the pin cannot observe the clear")
	}
	makeStdioNonInheritable()
	if inheritable() {
		t.Fatal("the stdout stand-in is still inheritable")
	}
}
