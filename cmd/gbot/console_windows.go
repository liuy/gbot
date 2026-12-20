//go:build windows

package main

import (
	"os"
	"syscall"
	"unsafe"
)

func init() {
	attachParentConsoleImpl = attachConsole
	ownConsoleImpl = ownConsole
}

// attachConsole reopens stdin/stdout/stderr on the parent's console so CLI
// output (`gbot start`/`stop`/`status`) is visible when launched from cmd or
// Windows Terminal — a windowsgui-subsystem process gets no console, and a
// GUI process never attaches to the parent automatically. Best effort:
// failure (double-click / Explorer — no parent console; or an
// already-attached console returning ERROR_ACCESS_DENIED) leaves the
// process untouched. Never AllocConsole: a fresh console window is worse
// than silence here.
func attachConsole() {
	// ATTACH_PARENT_PROCESS = ^uintptr(0). r1 == 0 covers both the
	// no-parent-console and the already-attached refusals.
	attach := syscall.NewLazyDLL("kernel32.dll").NewProc("AttachConsole")
	r1, _, _ := attach.Call(^uintptr(0))
	if r1 == 0 {
		return
	}
	bindStdHandles()
}

// ownConsole gives the interactive TUI a console of its own: AllocConsole
// creates one the TUI exclusively owns (the launching shell keeps readline-
// ing a shared console — keystrokes split, observed live). Its window host
// is conhost (AllocConsole is not routed to Windows Terminal by the
// default-terminal setting), so the VT mode and the font are set explicitly
// here to lift the rendering to what the TUI expects.
func ownConsole() {
	// FreeConsole first: a windowsgui exe launched from a shell has already
	// attached to that shell's console (attachParentConsole), and
	// AllocConsole REFUSES a process that is still attached
	// (ERROR_ACCESS_DENIED) — the silent no-window failure. Freeing drops
	// the shared console so Alloc hands us a fresh, exclusively-owned one.
	free := syscall.NewLazyDLL("kernel32.dll").NewProc("FreeConsole")
	free.Call()
	alloc := syscall.NewLazyDLL("kernel32.dll").NewProc("AllocConsole")
	r1, _, _ := alloc.Call()
	if r1 == 0 {
		return
	}
	bindStdHandles()
	enableVTOnStdout()
	setTUIFont()
}

// bindStdHandles reopens stdin/stdout/stderr on the current console's
// input/output buffers. GENERIC_WRITE is required on CONIN$: bubbletea's
// MakeRaw calls SetConsoleMode on this handle, and SetConsoleMode needs
// write access — a read-only CONIN$ boots the whole TUI into "error making
// raw: Access is denied." (observed on a real windowsgui install, 3/3 runs).
func bindStdHandles() {
	const (
		genericRead  = syscall.GENERIC_READ
		genericWrite = syscall.GENERIC_WRITE
		shareRW      = syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE
		openExisting = syscall.OPEN_EXISTING
	)
	stdin, err := syscall.CreateFile(syscall.StringToUTF16Ptr("CONIN$"), genericRead|genericWrite, shareRW, nil, openExisting, 0, 0)
	if err != nil {
		return
	}
	stdout, err := syscall.CreateFile(syscall.StringToUTF16Ptr("CONOUT$"), genericRead|genericWrite, shareRW, nil, openExisting, 0, 0)
	if err != nil {
		return
	}
	// The Go runtime cached the original (absent) handles at init; the CLI
	// surfaces read os.Stdin/os.Stdout/os.Stderr at call time, so the
	// assignment is what makes fmt output and TUI stdin reach the console.
	os.Stdin = os.NewFile(uintptr(stdin), "CONIN$")
	os.Stdout = os.NewFile(uintptr(stdout), "CONOUT$")
	os.Stderr = os.NewFile(uintptr(stdout), "CONOUT$")
}

// enableVTOnStdout turns on virtual-terminal processing: a fresh
// AllocConsole leaves it off, and without it bubbletea's escape sequences
// are printed literally — the flat, colorless "crude" look.
func enableVTOnStdout() {
	var mode uint32
	getMode := syscall.NewLazyDLL("kernel32.dll").NewProc("GetConsoleMode")
	setMode := syscall.NewLazyDLL("kernel32.dll").NewProc("SetConsoleMode")
	r1, _, _ := getMode.Call(os.Stdout.Fd(), uintptr(unsafe.Pointer(&mode)))
	if r1 == 0 {
		return
	}
	const enableVirtualTerminalProcessing = 0x0004
	setMode.Call(os.Stdout.Fd(), uintptr(mode|enableVirtualTerminalProcessing))
}

// coord is the SHORT pair inside CONSOLE_FONT_INFO_EX; layout must match
// the win32 structure exactly or SetCurrentConsoleFontEx rejects the call.
type coord struct{ x, y int16 }

// setTUIFont switches the fresh conhost away from its raster default to
// ClearType Consolas — the biggest single contributor to the "crude" look.
// Best effort: older systems without SetCurrentConsoleFontEx keep the
// default font silently.
func setTUIFont() {
	const lfFacesize = 32
	type consoleFontInfoEx struct {
		cbSize     uint32
		nFont      uint32
		fontSize   coord
		fontFamily uint32
		fontWeight uint32
		faceName   [lfFacesize]uint16
	}
	var cf consoleFontInfoEx
	cf.cbSize = uint32(unsafe.Sizeof(cf))
	cf.fontSize = coord{x: 0, y: 20} // height 20; width 0 = derive
	cf.fontFamily = 0x36             // MONO | CLEARTYPE_QUALITY
	cf.fontWeight = 400
	for i, r := range []rune("Consolas") {
		cf.faceName[i] = uint16(r)
	}
	setFont := syscall.NewLazyDLL("kernel32.dll").NewProc("SetCurrentConsoleFontEx")
	const maximumWindow = 1 // SetCurrentConsoleFontEx bMaximumWindow
	setFont.Call(os.Stdout.Fd(), maximumWindow, uintptr(unsafe.Pointer(&cf)))
}
