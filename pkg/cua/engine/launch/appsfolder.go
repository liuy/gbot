//go:build windows

package launch

import (
	"errors"
	"sort"
	"strings"
	"syscall"
	"unsafe"
)

// appsfolder.go ports launch_uwp.rs's enumerate_apps_folder: enumerate
// shell:AppsFolder through IShellItem BindToHandler(BHID_EnumItems), read
// each item's PKEY_AppUserModel_ID (IShellItem2::GetString 17) and display
// name (IShellItem::GetDisplayName 5). The name resolution over the
// entries (the cache, the bounded lookup, the match passes) is the
// platform-neutral appsfolder_lookup.go.

func init() { appsFolderEnumerate = enumerateAppsFolderEntryList }

// enumerateAppsFolder is the installed-apps read (a fresh walk every time):
// every AppsFolder item with a non-opaque family name becomes a `uwp`
// InstalledApp (launch_path = shell:appsFolder\<aumid>, bundle_id = family).
func enumerateAppsFolder() ([]InstalledApp, error) {
	entries, err := enumerateAppsFolderEntries()
	if err != nil {
		return nil, err
	}
	var apps []InstalledApp
	for _, e := range entries {
		if looksLikeOpaqueSystemFamily(e.Aumid) {
			continue
		}
		apps = append(apps, InstalledApp{
			Name:       e.DisplayName,
			BundleID:   packageFamilyOf(e.Aumid),
			LaunchPath: `shell:appsFolder\` + e.Aumid,
			Kind:       "uwp",
		})
	}
	return apps, nil
}

// enumerateAppsFolderEntryList walks the AppsFolder via
// SHCreateItemFromParsingName("shell:AppsFolder") → BindToHandler
// (BHID_EnumItems) → IEnumShellItems::Next, reading PKEY_AppUserModel_ID
// (GetString 17) and the display name (GetDisplayName 5).
func enumerateAppsFolderEntryList() ([]appsFolderEntry, error) {
	var out []appsFolderEntry
	err := DoSTA(func() error {
		folder, err := shCreateItemFromParsingName(`shell:AppsFolder`)
		if err != nil {
			return err
		}
		defer releaseCOM(folder.ptr)
		enum, ok := folder.bindToEnumItems()
		if !ok {
			return errStr("BindToHandler(BHID_EnumItems) failed")
		}
		defer releaseCOM(enum.ptr)
		for {
			raw, ok := enum.next()
			if !ok {
				return errStr("IEnumShellItems::Next failed")
			}
			if raw == nil {
				return nil // fetched == 0, or the null slot upstream breaks on
			}
			item := &shellItem{ptr: raw}
			aumid, hasAumid := item.getString(&propKeyAppUserModelID)
			name, _ := item.getDisplayName()
			releaseCOM(raw)
			// Skip order mirrors launch_uwp.rs:481-495: no app id → not a
			// packaged/registered app; empty display name → not resolvable
			// by name.
			if !hasAumid || aumid == "" || name == "" {
				continue
			}
			out = append(out, appsFolderEntry{Aumid: aumid, DisplayName: name, LowerName: strings.ToLower(name)})
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// enumerateAppsFolderEntries is the sorted fresh read the installed-apps
// listing and the tests use; the name lookup reads the cache instead.
func enumerateAppsFolderEntries() ([]appsFolderEntry, error) {
	entries, err := enumerateAppsFolderEntryList()
	if err != nil {
		return nil, err
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].Aumid < entries[j].Aumid
	})
	return entries, nil
}

// shCreateItemFromParsingName wraps SHCreateItemFromParsingName.
func shCreateItemFromParsingName(path string) (*shellItem, error) {
	pstr, err := utf16Ptr(path)
	if err != nil {
		return nil, err
	}
	iid := iidIShellItem
	var out unsafe.Pointer
	hr, _, _ := procSHCreateItemFromParsingName.Call(
		uintptr(unsafe.Pointer(pstr)), 0, /* pbc */
		uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&out)))
	if hrFailed(hr) || out == nil {
		return nil, errStr("SHCreateItemFromParsingName(" + path + ") failed")
	}
	return &shellItem{ptr: out}, nil
}

func utf16Ptr(s string) (*uint16, error) { return syscall.UTF16PtrFromString(s) }

func errStr(s string) error { return errors.New(s) }

// packageFamilyOf is the `{Family}!{App}` AUMID's family half.
func packageFamilyOf(aumid string) string {
	family, _, found := strings.Cut(aumid, "!")
	if !found {
		return aumid
	}
	return family
}

// looksLikeOpaqueSystemFamily ports looks_like_opaque_system_family: system
// infrastructure families whose entries would surface as fake apps.
func looksLikeOpaqueSystemFamily(aumid string) bool {
	family := packageFamilyOf(aumid)
	for _, prefix := range []string{
		"Microsoft.Windows.ShellHost",
		"Microsoft.Windows.AppRep.ChxApp",
		"Microsoft.Windows.ContentDeliveryManager",
		"Microsoft.Windows.PrintDialog",
		"Microsoft.Windows.Photon",
		"Microsoft.AAD.BrokerPlugin",
		"Microsoft.Windows.CloudExperienceHost",
		"Microsoft.Windows.CapturePicker",
		"Microsoft.Windows.XvpApp",
		"Microsoft.Win32.WebHost",
		"Microsoft.Windows.PinningConfirmationDialog",
		"Microsoft.Windows.AddSuggestedFoldersToLibraryDialog",
		"Microsoft.Windows.SecondaryTileConfirmation",
		"Microsoft.Windows.AdminShellext",
		"Microsoft.Windows.FilePicker",
		"Microsoft.Windows.MultiAppContainer",
		"Microsoft.Windows.UniversalDisc",
		"Microsoft.Windows.PrintDialog",
	} {
		if family == prefix {
			return true
		}
	}
	return false
}

// ResolveAppsFolderTarget is launch_app's name lookup (upstream
// resolve_apps_folder_target_by_name_bounded). A packaged hit is the AUMID
// ActivateApplication takes; a desktop registration is its
// shell:AppsFolder parsing path for ShellExecuteExW. A miss answers
// ("", AppsFolderMiss, nil) and the caller falls back to the PATH lookup;
// an error is a lookup that could not answer (Timeout / Busy / Unavailable).
func ResolveAppsFolderTarget(name string) (string, AppsFolderKind, error) {
	// Session 0 has no interactive shell broker and the AppsFolder walk
	// hangs without one: skip straight to the PATH lookup. Packaged-only
	// apps do not resolve there — the explicit aumid is the workaround.
	if session, ok := currentSessionID(); ok && session == 0 {
		return "", AppsFolderMiss, nil
	}
	hit, err := resolveAppsFolderTargetBounded(name)
	if err != nil {
		return "", AppsFolderMiss, err
	}
	if hit.kind == AppsFolderMiss {
		return "", AppsFolderMiss, nil
	}
	return hit.target, hit.kind, nil
}
