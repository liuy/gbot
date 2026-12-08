//go:build windows

package uia

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// VARIANT access (oleauto.h layout, amd64): vt + reserved words, the union
// at offset 8, padding to 24 bytes. The walk reads VT_BSTR, VT_BOOL and
// VT_I4 (UIA's ProcessId type), all of which live in the union's first
// pointer-sized slot.

var (
	procVariantClear = oleaut32.NewProc("VariantClear")

	user32Mod              = windows.NewLazySystemDLL("user32.dll")
	procGetClassName       = user32Mod.NewProc("GetClassNameW")
	procGetWindowThreadPID = user32Mod.NewProc("GetWindowThreadProcessId")
	procEnumChildWindows   = user32Mod.NewProc("EnumChildWindows")

	kernel32Mod                    = windows.NewLazySystemDLL("kernel32.dll")
	procOpenProcess                = kernel32Mod.NewProc("OpenProcess")
	procCloseHandle                = kernel32Mod.NewProc("CloseHandle")
	procQueryFullProcessImageNameW = kernel32Mod.NewProc("QueryFullProcessImageNameW")
)

// processQueryLimitedInformation is the OpenProcess right the image-path
// probe needs.
const processQueryLimitedInformation = 0x1000

const (
	varTypeEmpty = 0
	varTypeNull  = 1
	varTypeI4    = 3
	varTypeBSTR  = 8
	varTypeBool  = 11
)

type variantLayout struct {
	vt uint16
	_  [3]uint16
	p  unsafe.Pointer // union (BSTR pointer / bool / int share this slot)
	_  uintptr
}

func variantType(v unsafe.Pointer) uint16 { return (*variantLayout)(v).vt }

func variantBSTR(v unsafe.Pointer) unsafe.Pointer { return (*variantLayout)(v).p }

func variantBool(v unsafe.Pointer) bool {
	return *(*int16)(unsafe.Pointer(&(*variantLayout)(v).p)) != 0
}

func variantI4(v unsafe.Pointer) int32 {
	return *(*int32)(unsafe.Pointer(&(*variantLayout)(v).p))
}

// releaseVariant clears one VARIANT (VariantClear) so a BSTR payload does
// not leak.
func releaseVariant(v unsafe.Pointer) {
	procVariantClear.Call(uintptr(v))
}

// classNameOf reads hwnd's window class (the did-not-answer note names it).
func classNameOf(hwnd uint64) string {
	var buf [64]uint16
	n, _, _ := procGetClassName.Call(
		uintptr(hwnd),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if n <= 0 {
		return ""
	}
	return windows.UTF16ToString(buf[:n])
}

// pidFromHwnd resolves the owning process id (uia/mod.rs pid_from_hwnd):
// none when the API fails or the HWND is invalid.
func pidFromHwnd(hwnd uint64) uint32 {
	var pid uint32
	tid, _, _ := procGetWindowThreadPID.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&pid)))
	if tid == 0 || pid == 0 {
		return 0
	}
	return pid
}
