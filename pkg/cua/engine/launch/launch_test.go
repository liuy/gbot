//go:build windows

package launch

import (
	"errors"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

func unsafeSizeofUintptr() uintptr { return unsafe.Sizeof(uintptr(0)) }

// TestShellVtables_AreSane pins the generated vtable structs' Offsetofs for
// the STA rows of the table; the semantic half lives in the tests below
// (TestInstalledApps_Notepad / TestAppsFolder_Notepad /
// TestActivateApplication_Slot3Semantics).

func TestShellVtables_AreSane(t *testing.T) {
	var link iShellLinkWVtbl
	var persist iPersistFileVtbl
	var item iShellItemVtbl
	var item2 iShellItem2Vtbl
	var enumItems iEnumShellItemsVtbl
	var activation iApplicationActivationManagerVtbl

	sz := unsafeSizeofUintptr()
	pins := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"IShellLinkW.GetPath", unsafe.Offsetof(link.GetPath), 3 * sz},
		{"IShellLinkW.GetArguments", unsafe.Offsetof(link.GetArguments), 10 * sz},
		{"IPersistFile.Load", unsafe.Offsetof(persist.Load), 5 * sz},
		{"IShellItem.BindToHandler", unsafe.Offsetof(item.BindToHandler), 3 * sz},
		{"IShellItem.GetDisplayName", unsafe.Offsetof(item.GetDisplayName), 5 * sz},
		{"IShellItem2.GetString", unsafe.Offsetof(item2.GetString), 17 * sz},
		{"IEnumShellItems.Next", unsafe.Offsetof(enumItems.Next), 3 * sz},
		{"IApplicationActivationManager.ActivateApplication", unsafe.Offsetof(activation.ActivateApplication), 3 * sz},
	}
	for _, pin := range pins {
		if pin.got != pin.want {
			t.Fatalf("%s at offset %d, want slot %d", pin.name, pin.got, pin.want/8)
		}
	}
}

func TestInstalledApps_Notepad(t *testing.T) {
	apps, err := ListInstalledApps()
	if err != nil {
		t.Fatalf("ListInstalledApps: %v", err)
	}
	if len(apps) == 0 {
		t.Fatal("no installed apps found (the Start Menu scan came up empty)")
	}
	sawNotepad := false
	sawDesktopExe := false
	var uwpRows []string
	for _, a := range apps {
		switch a.Kind {
		case "desktop":
			if strings.HasSuffix(strings.ToLower(a.LaunchPath), ".exe") {
				sawDesktopExe = true
			}
		case "uwp":
			uwpRows = append(uwpRows, a.BundleID+"="+a.Name)
			// Notepad is identified by its package family, not its display
			// name: the guest image is zh-CN and names the app 记事本, so an
			// English display-name pin can never match. The family (the
			// AUMID's pre-! half) is locale-independent.
			if strings.HasPrefix(strings.ToLower(a.BundleID), "microsoft.windowsnotepad") {
				sawNotepad = true
				if a.LaunchPath == "" {
					t.Fatalf("notepad uwp row %q has an empty launch_path", a.BundleID)
				}
			}
		default:
			t.Fatalf("unknown kind %q", a.Kind)
		}
	}
	// The semantic pin for IShellLinkW::GetPath 3 + IPersistFile::Load 5:
	// at least one desktop row whose launch_path ends in .exe (on Win11
	// Notepad itself is packaged, so the .lnk pin must not depend on it).
	if !sawDesktopExe {
		t.Fatal("no desktop-kind app with a .exe launch_path — GetPath 3/Load 5 produce nothing")
	}
	if !sawNotepad {
		sample := uwpRows
		if len(sample) > 8 {
			sample = sample[:8]
		}
		t.Fatalf("Notepad missing from the merged installed list (%d uwp rows, sample %v)", len(uwpRows), sample)
	}
}

func TestAppsFolder_Notepad(t *testing.T) {
	// The semantic pins for BindToHandler 3 → Next 3 → GetString 17: the
	// enumeration is non-empty and every kept row carries an AUMID-shaped
	// GetString result plus a non-empty display name (a wrong GetString slot,
	// 16 = GetInt32, cannot yield an AUMID string).
	entries, err := enumerateAppsFolderEntries()
	if err != nil {
		t.Fatalf("enumerate: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("shell:AppsFolder enumerated zero entries")
	}
	// The guest image is zh-CN (display name 记事本), so the packaged Notepad
	// is located by its locale-independent package family; the resolution pin
	// then uses the entry's own display name, which the resolver must match
	// exactly whatever the locale.
	var pad *appsFolderEntry
	for i := range entries {
		if strings.HasPrefix(strings.ToLower(entries[i].Aumid), "microsoft.windowsnotepad") {
			pad = &entries[i]
			break
		}
	}
	if pad == nil {
		sample := entries
		if len(sample) > 8 {
			sample = sample[:8]
		}
		t.Fatalf("no WindowsNotepad AUMID among %d entries (sample %v)", len(entries), sample)
	}
	if !strings.Contains(pad.Aumid, "!") {
		t.Fatalf("aumid = %q, want the Family!App shape (GetString slot 17)", pad.Aumid)
	}
	if strings.TrimSpace(pad.DisplayName) == "" {
		t.Fatalf("display name empty for %q (GetDisplayName slot 5)", pad.Aumid)
	}
	aumid, kind, err := ResolveAppsFolderTarget(pad.DisplayName)
	if err != nil {
		t.Fatalf("ResolveAppsFolderTarget(%q): %v", pad.DisplayName, err)
	}
	if kind != AppsFolderPackaged || aumid == "" {
		t.Fatalf("target = %q kind = %v, want a packaged AUMID", aumid, kind)
	}
	if aumid != pad.Aumid {
		t.Fatalf("target = %q, want %q", aumid, pad.Aumid)
	}
}

// TestListInstalledApps_SwallowsAppsFolderFailure pins list_installed_apps's
// swallow rule for the AppsFolder source: a failing enumeration costs the
// UWP rows and nothing else — the Start Menu rows still answer and the
// catalog is not an error.
func TestListInstalledApps_SwallowsAppsFolderFailure(t *testing.T) {
	prev := enumerateAppsFolderFn
	t.Cleanup(func() { enumerateAppsFolderFn = prev })
	enumerateAppsFolderFn = func() ([]InstalledApp, error) {
		return nil, errors.New("BindToHandler(BHID_EnumItems) failed")
	}
	apps, err := ListInstalledApps()
	if err != nil {
		t.Fatalf("ListInstalledApps = %v, want nil despite the AppsFolder failure", err)
	}
	if len(apps) == 0 {
		t.Fatal("no installed apps: the Start Menu rows must survive an AppsFolder failure")
	}
	for _, a := range apps {
		if a.Kind != "desktop" {
			t.Fatalf("row %+v is not a Start Menu row although the AppsFolder read failed", a)
		}
	}
}

// fakeCOMObject is a COM-shaped double: its first word is the vtable
// pointer vtCall dispatches through.
type fakeCOMObject struct{ vtbl *[64]uintptr }

// activateSpy records what one ActivateApplication call received.
type activateSpy struct {
	calls       int
	self        *fakeCOMObject
	aumid, args string
	options     uint32
	pidAddr     *uint32
	hr          uintptr // a failing value is returned as-is
}

// TestActivateApplication_Slot3Semantics pins the wrapper's contract
// against a fake vtable: the call goes through the vtable struct's
// ActivateApplication slot (a drifted slot constant would reach a stranger
// and return no pid), receives the object as `this`, both UTF-16 strings
// and AO_NONE in order, and writes the pid through the forwarded
// out-pointer; a failing HRESULT and a NUL inside either string are the
// (0, false) verdicts.
func TestActivateApplication_Slot3Semantics(t *testing.T) {
	spy := &activateSpy{}
	vtbl := new([64]uintptr)
	noop := syscall.NewCallback(func() uintptr { return 0 })
	for i := range vtbl {
		vtbl[i] = noop
	}
	slot := unsafe.Offsetof(iApplicationActivationManagerVtbl{}.ActivateApplication) / unsafe.Sizeof(uintptr(0))
	vtbl[slot] = syscall.NewCallback(func(self *fakeCOMObject, aumid, arguments *uint16, options uint32, pid *uint32) uintptr {
		spy.calls++
		spy.self = self
		spy.aumid = pwstrToString(unsafe.Pointer(aumid))
		spy.args = pwstrToString(unsafe.Pointer(arguments))
		spy.options = options
		spy.pidAddr = pid
		if hrFailed(spy.hr) {
			return spy.hr
		}
		*pid = 4242
		return 0
	})
	obj := &fakeCOMObject{vtbl: vtbl}
	m := &activationManager{ptr: unsafe.Pointer(obj)}
	const aumid = "Microsoft.WindowsNotepad_8wekyb3d8bbwe!App"

	pid, ok := m.activateApplication(aumid, "/a.txt")
	if !ok || pid != 4242 {
		t.Fatalf("activateApplication = (%d, %v), want (4242, true)", pid, ok)
	}
	if spy.calls != 1 {
		t.Fatalf("slot calls = %d, want 1", spy.calls)
	}
	if spy.self != obj {
		t.Fatalf("slot received this = %p, want the object %p", spy.self, obj)
	}
	if spy.aumid != aumid || spy.args != "/a.txt" {
		t.Fatalf("slot received (%q, %q), want (%q, \"/a.txt\")", spy.aumid, spy.args, aumid)
	}
	if spy.options != 0 {
		t.Fatalf("options = %#x, want AO_NONE", spy.options)
	}
	if spy.pidAddr == nil {
		t.Fatal("no pid out-pointer was forwarded")
	}

	// A failing HRESULT is the (0, false) verdict.
	spy.hr = 0x80004005
	if pid, ok = m.activateApplication(aumid, ""); ok || pid != 0 {
		t.Fatalf("failed HRESULT = (%d, %v), want (0, false)", pid, ok)
	}

	// A NUL inside either string is refused before the slot is reached: a
	// UTF-16 string is NUL-terminated, so the wide copy cannot carry one.
	calls := spy.calls
	if pid, ok = m.activateApplication("bad\x00aumid", ""); ok || pid != 0 {
		t.Fatalf("NUL aumid = (%d, %v), want (0, false)", pid, ok)
	}
	if pid, ok = m.activateApplication(aumid, "a\x00b"); ok || pid != 0 {
		t.Fatalf("NUL arguments = (%d, %v), want (0, false)", pid, ok)
	}
	if spy.calls != calls {
		t.Fatalf("slot calls = %d, want %d (a NUL string never reaches the slot)", spy.calls, calls)
	}
}
