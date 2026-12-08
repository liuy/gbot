//go:build windows

// Command testapp is the plan's controlled test target (D15): a Win32 window
// whose every automation rung has a deterministic observable effect, so the
// engine's desktop tests can assert real state changes instead of HRESULTs.
package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	className = "GbotCuaTestApp"
	winTitle  = "gbot-cua test app"
)

// Control ids (plan D15 naming; IDC_STATIC keeps the windows convention).
const (
	IDC_STATIC  = -1
	IDC_BUTTON1 = 1001
	IDC_EDIT1   = 1002
	IDC_CHECK1  = 1003
	IDC_RADIO1  = 1004
	IDC_COMBO1  = 1005
	IDC_LIST1   = 1006
)

const (
	WS_CHILD            = 0x40000000
	WS_VISIBLE          = 0x10000000
	WS_BORDER           = 0x00800000
	WS_VSCROLL          = 0x00200000
	WS_OVERLAPPEDWINDOW = 0x00CF0000
	BS_PUSHBUTTON       = 0x00000000
	BS_AUTOCHECKBOX     = 0x00000003
	BS_AUTORADIOBUTTON  = 0x00000009
	CBS_DROPDOWNLIST    = 0x00000003
	LBS_NOTIFY          = 0x00000001
	ES_AUTOHSCROLL      = 0x00000080
	SW_SHOW             = 5
	COLOR_WINDOW        = 5
)

const (
	WM_COMMAND    = 0x0111
	WM_TIMER      = 0x0113
	WM_CLOSE      = 0x0010
	WM_DESTROY    = 0x0002
	BN_CLICKED    = 0
	CBN_SELCHANGE = 1
	CBN_DROPDOWN  = 7
	CBN_SELENDOK  = 9
	LBN_SELCHANGE = 1
	CB_ADDSTRING  = 0x0143
	CB_GETCURSEL  = 0x0147
	LB_ADDSTRING  = 0x0180
	LB_GETCURSEL  = 0x0188
)

var (
	kernel32             = windows.NewLazySystemDLL("kernel32.dll")
	user32               = windows.NewLazySystemDLL("user32.dll")
	procGetModuleHandleW = kernel32.NewProc("GetModuleHandleW")
	procRegisterClassExW = user32.NewProc("RegisterClassExW")
	procCreateWindowExW  = user32.NewProc("CreateWindowExW")
	procDefWindowProcW   = user32.NewProc("DefWindowProcW")
	procGetMessageW      = user32.NewProc("GetMessageW")
	procTranslateMessage = user32.NewProc("TranslateMessage")
	procDispatchMessageW = user32.NewProc("DispatchMessageW")
	procPostQuitMessage  = user32.NewProc("PostQuitMessage")
	procShowWindow       = user32.NewProc("ShowWindow")
	procSetWindowTextW   = user32.NewProc("SetWindowTextW")
	procGetWindowTextW   = user32.NewProc("GetWindowTextW")
	procDestroyWindow    = user32.NewProc("DestroyWindow")
	procSendMessageW     = user32.NewProc("SendMessageW")
	procSetTimer         = user32.NewProc("SetTimer")
)

type point struct{ X, Y int32 }

// msg mirrors MSG (winuser.h, amd64 = 48 bytes); the lPrivate tail some
// headers carry is _MAC-only and must not widen the buffer GetMessageW fills.
type msg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      point
}

type wndclassexw struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  uintptr
	lpszClassName uintptr
	hIconSm       uintptr
}

var (
	hStatic uintptr
	hEdit   uintptr
	clicked int
)

func utf16Ptr(s string) uintptr {
	p, err := syscall.UTF16PtrFromString(s)
	if err != nil {
		return 0
	}
	return uintptr(unsafe.Pointer(p))
}

// appendEdit keeps the edit's full text: every action's observable trace
// accumulates so a test can assert "gained k" without re-reading history.
func appendEdit(suffix string) {
	buf := make([]uint16, 2048)
	n, _, _ := procGetWindowTextW.Call(hEdit, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	text := syscall.UTF16ToString(buf[:n])
	next := text + suffix
	procSetWindowTextW.Call(hEdit, utf16Ptr(next))
}

func wndProc(hwnd, message, wParam, lParam uintptr) uintptr {
	switch message {
	case WM_COMMAND:
		id := int(wParam & 0xFFFF)
		notif := int(wParam >> 16)
		switch id {
		case IDC_BUTTON1:
			if notif == BN_CLICKED {
				clicked++
				procSetWindowTextW.Call(hStatic, utf16Ptr("clicked "+strconv.Itoa(clicked)))
				appendEdit("c")
			}
		case IDC_CHECK1:
			if notif == BN_CLICKED {
				appendEdit("k")
			}
		case IDC_RADIO1:
			if notif == BN_CLICKED {
				appendEdit("r")
			}
		case IDC_COMBO1:
			switch notif {
			case CBN_SELENDOK, CBN_SELCHANGE:
				// WM_COMMAND reaches the parent; the selection query goes to
				// the control (lParam), which alone answers with the index.
				sel, _, _ := procSendMessageW.Call(lParam, CB_GETCURSEL, 0, 0)
				appendEdit("o" + strconv.Itoa(int(sel)))
			case CBN_DROPDOWN:
				appendEdit("d")
			}
		case IDC_LIST1:
			if notif == LBN_SELCHANGE {
				sel, _, _ := procSendMessageW.Call(lParam, LB_GETCURSEL, 0, 0)
				appendEdit("l" + strconv.Itoa(int(sel)))
			}
		}
		return 0
	case WM_TIMER:
		// 300 s maximum lifetime (I11): a scheduled task stdin-EOF exit would
		// fire immediately, so a timer reaps orphans instead.
		procPostQuitMessage.Call(0)
		return 0
	case WM_CLOSE:
		procDestroyWindow.Call(hwnd)
		return 0
	case WM_DESTROY:
		procPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, message, wParam, lParam)
	return ret
}

func mkChild(parent uintptr, kind string, text string, style uint32, x, y, w, h int32, id int) uintptr {
	hwnd, _, _ := procCreateWindowExW.Call(0, utf16Ptr(kind), utf16Ptr(text),
		uintptr(style)|WS_CHILD|WS_VISIBLE, uintptr(int32(x)), uintptr(int32(y)),
		uintptr(int32(w)), uintptr(int32(h)), parent, uintptr(uint32(int32(id))), 0, 0)
	return hwnd
}

func main() {
	if len(os.Args) > 1 && strings.TrimSpace(os.Args[1]) == "--no-window" {
		time.Sleep(20 * time.Second)
		return
	}

	// Deterministic keyboard content: an active Chinese IME would swallow
	// SendInput letters into pinyin composition, so the fixture thread runs
	// IME-free (imm32 ImmDisableIME(0) = the calling thread).
	windows.NewLazySystemDLL("imm32.dll").NewProc("ImmDisableIME").Call(0)

	hInst, _, _ := procGetModuleHandleW.Call(0)
	cls := wndclassexw{
		cbSize:        uint32(unsafe.Sizeof(wndclassexw{})),
		lpfnWndProc:   syscall.NewCallback(wndProc),
		hInstance:     hInst,
		hbrBackground: uintptr(COLOR_WINDOW + 1),
		lpszClassName: utf16Ptr(className),
	}
	if _, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&cls))); err != syscall.Errno(0) {
		fmt.Fprintf(os.Stderr, "RegisterClassExW failed: %v\n", err)
		os.Exit(1)
	}

	hwnd, _, err := procCreateWindowExW.Call(0, utf16Ptr(className), utf16Ptr(winTitle),
		uintptr(WS_OVERLAPPEDWINDOW), uintptr(100), uintptr(100), uintptr(520), uintptr(440),
		0, 0, hInst, 0)
	if hwnd == 0 {
		fmt.Fprintf(os.Stderr, "CreateWindowExW failed: %v\n", err)
		os.Exit(1)
	}

	hStatic = mkChild(hwnd, "STATIC", "idle", 0, 170, 26, 220, 20, IDC_STATIC)
	hEdit = mkChild(hwnd, "EDIT", "", WS_BORDER|ES_AUTOHSCROLL, 20, 60, 460, 24, IDC_EDIT1)
	mkChild(hwnd, "BUTTON", "Click me", BS_PUSHBUTTON, 20, 20, 130, 30, IDC_BUTTON1)
	mkChild(hwnd, "BUTTON", "Check me", BS_AUTOCHECKBOX, 20, 100, 130, 22, IDC_CHECK1)
	mkChild(hwnd, "BUTTON", "Pick me", BS_AUTORADIOBUTTON, 20, 130, 130, 22, IDC_RADIO1)
	hCombo := mkChild(hwnd, "COMBOBOX", "", CBS_DROPDOWNLIST, 20, 165, 170, 120, IDC_COMBO1)
	for _, item := range []string{"Alpha", "Beta", "Gamma"} {
		procSendMessageW.Call(hCombo, CB_ADDSTRING, 0, utf16Ptr(item))
	}
	hList := mkChild(hwnd, "LISTBOX", "", LBS_NOTIFY|WS_VSCROLL|WS_BORDER, 210, 100, 250, 60, IDC_LIST1)
	for i := 1; i <= 12; i++ {
		procSendMessageW.Call(hList, LB_ADDSTRING, 0, utf16Ptr("Item "+strconv.Itoa(i)))
	}

	procSetTimer.Call(hwnd, 1, 300000, 0) // 300 s maximum lifetime (I11)
	procShowWindow.Call(hwnd, uintptr(SW_SHOW))
	fmt.Printf("hwnd=%d\n", hwnd)

	for {
		var m msg
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}
