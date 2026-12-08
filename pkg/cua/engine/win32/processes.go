//go:build windows

package win32

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// processes.go + package.go ports win32/apps.rs: the toolhelp32 process
// walk, the launch receipt descendants, and the token package identity. The
// descendant walk itself is the pure engine.DescendantsFromProcesses.

// Process is one row of the process table.
type Process struct {
	PID       uint32
	ParentPID uint32
	Name      string
}

type processEntry32W struct {
	Size            uint32
	Usage           uint32
	ProcessID       uint32
	DefaultHeapID   uintptr
	ModuleID        uint32
	Threads         uint32
	ParentProcessID uint32
	PriClassBase    int32
	Flags           uint32
	ExeFile         [windows.MAX_PATH]uint16
}

// ListProcesses ports list_processes: CreateToolhelp32Snapshot /
// Process32FirstW / Process32NextW.
func ListProcesses() []Process {
	var result []Process
	h, _, _ := procCreateToolhelp32Snapshot.Call(uintptr(th32csSnapProcess), 0)
	if h == 0 || h == uintptr(^uintptr(0)) {
		return result
	}
	defer procCloseHandle.Call(h)
	var entry processEntry32W
	entry.Size = uint32(unsafe.Sizeof(entry))
	ok, _, _ := procProcess32FirstW.Call(h, uintptr(unsafe.Pointer(&entry)))
	if int32(ok) == 0 {
		return result
	}
	for {
		result = append(result, Process{
			PID:       entry.ProcessID,
			ParentPID: entry.ParentProcessID,
			Name:      decodeWstr(entry.ExeFile[:]),
		})
		more, _, _ := procProcess32NextW.Call(h, uintptr(unsafe.Pointer(&entry)))
		if int32(more) == 0 {
			break
		}
	}
	return result
}

func decodeWstr(buf []uint16) string {
	for i, c := range buf {
		if c == 0 {
			return windows.UTF16ToString(buf[:i])
		}
	}
	return windows.UTF16ToString(buf)
}

// PackageIdentity is the identity Windows attests for a running process;
// both fields are "" for an unpackaged process.
type PackageIdentity struct {
	FamilyName string
	Aumid      string
}

// PackageIdentityOf ports process_package_identity: read the package
// identity from the process's token — unlike the executable name, this
// cannot be claimed by an unpackaged process.
func PackageIdentityOf(pid uint32) PackageIdentity {
	h, _, _ := procOpenProcess.Call(uintptr(processQueryLimitedInformation), 0, uintptr(pid))
	if h == 0 {
		return PackageIdentity{}
	}
	defer procCloseHandle.Call(h)

	// PACKAGE_FAMILY_NAME_MAX_LENGTH is 64 and
	// APPLICATION_USER_MODEL_ID_MAX_LENGTH is 130 (plus the terminator);
	// the buffers double those for safety, as upstream does.
	var family [128]uint16
	familyLen := uint32(len(family))
	identity := PackageIdentity{}
	hr, _, _ := procGetPackageFamilyName.Call(h, uintptr(unsafe.Pointer(&familyLen)), uintptr(unsafe.Pointer(&family[0])))
	if hr == 0 { // ERROR_SUCCESS
		if s := decodeWstr(family[:]); s != "" {
			identity.FamilyName = s
		}
	}
	var aumid [256]uint16
	aumidLen := uint32(len(aumid))
	hr, _, _ = procGetApplicationUserModelId.Call(h, uintptr(unsafe.Pointer(&aumidLen)), uintptr(unsafe.Pointer(&aumid[0])))
	if hr == 0 {
		if s := decodeWstr(aumid[:]); s != "" {
			identity.Aumid = s
		}
	}
	return identity
}

// OwningExePath is the full image path of a process (the XAML detector's
// owning_exe_path equivalent, used by the backend's IsXAMLHostHwnd).
func OwningExePath(pid uint32) string {
	h, _, _ := procOpenProcess.Call(uintptr(processQueryLimitedInformation), 0, uintptr(pid))
	if h == 0 {
		return ""
	}
	defer procCloseHandle.Call(h)
	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	// BOOL-returning: failure = r1 == 0. On a too-small buffer the call also
	// writes the REQUIRED size, so size alone cannot signal failure.
	r1, _, _ := procQueryFullProcessImageNameW.Call(h, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r1 == 0 || size == 0 {
		return ""
	}
	return windows.UTF16ToString(buf[:size])
}
