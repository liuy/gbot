//go:build windows

package launch

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// startmenu.go ports win32/installed_apps.rs's Start Menu half:
// start_menu_roots, walk_for_lnks, resolve_lnk (per .lnk: IShellLinkW +
// IPersistFile inside one DoSTA), app_sort_key, and the desktop-entry shape.
// The UWP set comes from the shell:AppsFolder walk in appsfolder.go — the
// WinRT PackageManager upstream uses is not available in pure Go.

// InstalledApp mirrors engine.InstalledApp.
type InstalledApp struct {
	Name       string
	BundleID   string
	LaunchPath string
	Kind       string // "desktop" | "uwp"
	LastUsed   string
}

// startMenuRoots ports start_menu_roots: machine-wide (ProgramData /
// CSIDL_COMMON_PROGRAMS) first, then per-user (APPDATA / CSIDL_PROGRAMS).
func startMenuRoots() []string {
	var roots []string
	if p := os.Getenv("ProgramData"); p != "" {
		roots = append(roots, p+`\Microsoft\Windows\Start Menu\Programs`)
	}
	if p := os.Getenv("APPDATA"); p != "" {
		roots = append(roots, p+`\Microsoft\Windows\Start Menu\Programs`)
	}
	return roots
}

// ListInstalledApps ports list_installed_apps: every Start Menu .lnk with a
// resolvable .exe target, merged with the AppsFolder UWP entries, deduped
// by (kind, bundle_id) (a per-user and a machine-wide shortcut for the same
// target collapse), then sorted by app_sort_key. Either source's failure
// is swallowed — the catalog is best-effort, never guaranteed complete —
// except the COM hop itself, which no source can do without.
func ListInstalledApps() ([]InstalledApp, error) {
	var apps []InstalledApp
	err := DoSTA(func() error {
		link, pf, err := createShellLink()
		if err != nil {
			return err
		}
		defer func() {
			releaseCOM(pf.ptr)
			releaseCOM(link.ptr)
		}()
		for _, lnk := range walkForLnks(startMenuRoots()) {
			if app, ok := resolveLnk(link, pf, lnk); ok {
				apps = append(apps, app)
			}
		}
		if uwp, err := enumerateAppsFolderFn(); err == nil {
			apps = append(apps, uwp...)
		} else {
			slog.Warn("list_apps: shell:AppsFolder enumeration failed; reporting the Start Menu apps without UWP rows", "error", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return sortApps(dedupeApps(apps)), nil
}

// enumerateAppsFolderFn is the AppsFolder read behind ListInstalledApps (a
// seam so the swallow rule below is testable without breaking the shell).
var enumerateAppsFolderFn = enumerateAppsFolder

// resolveLnk ports resolve_lnk (installed_apps.rs:163-204): .exe targets
// only, name from the .lnk's file stem, bundle_id = the exe path alone (the
// by-basename merge in list_apps relies on it), launch_path = target
// [+ quoted exe + trimmed args] — many shortcuts encode behavior in their
// arguments (profile launchers), so dropping or mangling them breaks
// launch_app(path=...) round-trips.
func resolveLnk(link *shellLink, pf *persistFile, lnkPath string) (InstalledApp, bool) {
	target, args, ok := readLnkTarget(link, pf, lnkPath)
	if !ok {
		return InstalledApp{}, false
	}
	if !strings.HasSuffix(strings.ToLower(target), ".exe") {
		return InstalledApp{}, false
	}
	name := strings.TrimSuffix(filepath.Base(lnkPath), ".lnk")
	if name == "" {
		return InstalledApp{}, false
	}
	launchPath := target
	if strings.TrimSpace(args) != "" {
		exeToken := target
		if strings.Contains(target, " ") {
			exeToken = `"` + target + `"`
		}
		launchPath = exeToken + " " + strings.TrimSpace(args)
	}
	return InstalledApp{
		Name:       name,
		BundleID:   target,
		Kind:       "desktop",
		LaunchPath: launchPath,
		LastUsed:   lastUsedRFC3339(lnkPath),
	}, true
}

// readLnkTarget ports read_lnk_target: Load the .lnk, read GetPath +
// GetArguments (args empty when the field is unset or GetArguments fails).
func readLnkTarget(link *shellLink, pf *persistFile, lnkPath string) (string, string, bool) {
	if !pf.load(lnkPath) {
		return "", "", false
	}
	// MAX_PATH+1 for the target, INFOTIPSIZE+1 (1025) for the arguments
	// field's documented upper bound (installed_apps.rs:216-222).
	var pathBuf [261]uint16
	target, ok := link.getPath(pathBuf[:])
	if !ok {
		return "", "", false
	}
	var argsBuf [1025]uint16
	args, _ := link.getArguments(argsBuf[:])
	return target, args, true
}

// walkForLnks ports walk_for_lnks: every .lnk under the roots (recursive).
func walkForLnks(roots []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, root := range roots {
		filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil // unreadable subtree: skip, never fail the scan
			}
			if d.IsDir() || !strings.EqualFold(filepath.Ext(path), ".lnk") {
				return nil
			}
			key := strings.ToLower(path)
			if !seen[key] {
				seen[key] = true
				out = append(out, path)
			}
			return nil
		})
	}
	return out
}

// lastUsedRFC3339 reads the launcher's mtime as RFC3339 (empty when
// unreadable).
func lastUsedRFC3339(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return info.ModTime().UTC().Format(time.RFC3339)
}

// dedupeApps ports list_installed_apps's retain pass: first entry wins per
// (kind, bundle_id) (installed_apps.rs:75-78).
func dedupeApps(apps []InstalledApp) []InstalledApp {
	seen := make(map[string]bool, len(apps))
	out := make([]InstalledApp, 0, len(apps))
	for _, a := range apps {
		key := a.Kind + "\x00" + a.BundleID
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, a)
	}
	return out
}

// sortApps ports app_sort_key (installed_apps.rs:83-94): last_used
// descending — recently used apps surface first — then name; entries with
// an unreadable last_used sort after the readable ones. RFC3339 strings
// order lexicographically = chronologically.
func sortApps(apps []InstalledApp) []InstalledApp {
	sort.SliceStable(apps, func(i, j int) bool {
		a, b := apps[i], apps[j]
		switch {
		case a.LastUsed != "" && b.LastUsed != "":
			if a.LastUsed != b.LastUsed {
				return a.LastUsed > b.LastUsed
			}
			return strings.ToLower(a.Name) < strings.ToLower(b.Name)
		case a.LastUsed != "":
			return true
		case b.LastUsed != "":
			return false
		default:
			return strings.ToLower(a.Name) < strings.ToLower(b.Name)
		}
	})
	return apps
}

func fmtErr(msg string) error { return errors.New(msg) }
