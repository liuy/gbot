//go:build windows

package input

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// uipi.go ports input/mod.rs: the integrity-level probe and
// post_message_blocked_by_uipi. SendInput from a lower-integrity process is
// subject to the same foreground-set refusal, so the click/keyboard
// transactions surface the diagnostic before any input is sent.

const processQueryLimitedInfoOnly = 0x1000

// Windows mandatory integrity-level RIDs. Higher = more privileged.
var ilNames = map[uint32]string{
	0x0000: "Untrusted",
	0x1000: "Low",
	0x2000: "Medium",
	0x2100: "Medium+",
	0x3000: "High",
	0x4000: "System",
}

func ilName(rid uint32) string {
	if n, ok := ilNames[rid]; ok {
		return n
	}
	return "unknown"
}

// processIntegrityRID reads the mandatory integrity level (the last
// sub-authority of the integrity SID) of a process handle. Returns 0,false
// on any API failure.
func processIntegrityRID(process windows.Handle) (uint32, bool) {
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return 0, false
	}
	defer token.Close()
	var needed uint32
	// First call: probe required buffer size. Returns
	// ERROR_INSUFFICIENT_BUFFER and writes `needed`; we don't check the
	// error because we always need a second call to actually populate buf.
	_ = windows.GetTokenInformation(token, windows.TokenIntegrityLevel, nil, 0, &needed)
	if needed == 0 {
		return 0, false
	}
	buf := make([]byte, needed)
	if err := windows.GetTokenInformation(token, windows.TokenIntegrityLevel, &buf[0], needed, &needed); err != nil {
		return 0, false
	}
	tml := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&buf[0]))
	sid := tml.Label.Sid
	count := sid.SubAuthorityCount()
	if count == 0 {
		return 0, false
	}
	return sid.SubAuthority(uint32(count) - 1), true
}

// PostMessageBlockedByUIPI is the upstream diagnostic surfaced before any
// input reaches a higher-integrity target: the input would be dropped (or
// the foreground set refused) and the caller deserves to know why. Returns
// "" when the delivery is allowed.
var (
	procOpenProcess = windows.NewLazySystemDLL("kernel32.dll").NewProc("OpenProcess")
	procCloseHandle = windows.NewLazySystemDLL("kernel32.dll").NewProc("CloseHandle")
)

func PostMessageBlockedByUIPI(hwnd uint64) string {
	var pid uint32
	tid, _, _ := procGetWindowThreadPID.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&pid)))
	if tid == 0 || pid == 0 {
		return ""
	}
	own, ok := processIntegrityRID(windows.CurrentProcess())
	if !ok {
		return ""
	}
	h, _, _ := procOpenProcess.Call(uintptr(processQueryLimitedInfoOnly), 0, uintptr(pid))
	if h == 0 {
		return ""
	}
	defer procCloseHandle.Call(h)
	target, ok := processIntegrityRID(windows.Handle(h))
	if !ok {
		return ""
	}
	if target > own {
		return fmt.Sprintf(
			"UIPI: target hwnd 0x%x (pid %d) is at %s integrity; "+
				"gbot is at %s integrity. Input to a higher integrity "+
				"window is blocked by User Interface Privilege Isolation — the "+
				"call would return success but no input would land. Common cause: "+
				"a Win32 app whose application manifest requests "+
				"requireAdministrator (most Program-Files installs of Notepad++, "+
				"VS Code system-scope, etc. land at High integrity). Run the "+
				"daemon elevated to drive these, or use a non-elevated copy of "+
				"the target. See https://learn.microsoft.com/en-us/windows/win32/winauto/uipi",
			hwnd, pid, ilName(target), ilName(own))
	}
	return ""
}
