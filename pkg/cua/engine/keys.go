package engine

import "strings"

// Pure launch/filter tables ported from tools/impl_.rs and tool_args.rs.
// They feed list_windows' app filter, launch_app's resolution ladder, and
// the XAML / Chromium gating the windows packages share.

// ZIndexFromFrontToBack normalizes list_windows' front-to-back position to
// zero-based higher-is-frontmost (window_target.rs).
func ZIndexFromFrontToBack(total, position int) int {
	return max(max(total-1, 0)-max(position, 0), 0)
}

// AppFilterMatches is whether a window owned by an app with names (and,
// where known, bundleID) passes list_windows' app filter: a case-insensitive
// substring of any of the names, or the exact bundle id. An empty filter
// matches everything (tool_args.rs app_filter_matches).
func AppFilterMatches(filter string, names []string, bundleID string) bool {
	filter = strings.TrimSpace(filter)
	if filter == "" {
		return true
	}
	if bundleID != "" && strings.EqualFold(bundleID, filter) {
		return true
	}
	lower := strings.ToLower(filter)
	for _, name := range names {
		if strings.Contains(strings.ToLower(name), lower) {
			return true
		}
	}
	return false
}

// SplitLaunchableTarget splits a launch_path round-tripped from list_apps
// into a single ShellExecuteEx lpFile token plus a trailing arguments string
// (impl_.rs split_launchable_target). Handles a bare path, a quoted-exe +
// args, and an AUMID / shell launch token (which passes through whole).
// Args are trimmed; their internal quoting is preserved as-is so
// `--profile-directory="Profile 2"` survives.
func SplitLaunchableTarget(s string) (file, args string) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", ""
	}
	// AUMID / shell launch tokens go through unchanged.
	if strings.HasPrefix(trimmed, "shell:") || strings.Contains(trimmed, "!") {
		return trimmed, ""
	}
	if rest, ok := strings.CutPrefix(trimmed, "\""); ok {
		if close_, rest2, found := strings.Cut(rest, "\""); found {
			return close_, strings.TrimLeft(rest2, " \t\n\v\f\r")
		}
		// Unterminated quote — hand the whole thing back.
		return trimmed, ""
	}
	// No quoting: be permissive. If the input contains a space and the first
	// whitespace-separated token names a `.exe`, treat it as `<exe> <args>`.
	// Otherwise hand the string back whole (lets bare paths with embedded
	// spaces still work — most installs put `Program Files` shortcuts through
	// the quoted branch above).
	if idx := strings.IndexFunc(trimmed, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\v' || r == '\f' || r == '\r'
	}); idx >= 0 {
		first, rest := trimmed[:idx], trimmed[idx:]
		if strings.HasSuffix(strings.ToLower(first), ".exe") {
			return first, strings.TrimLeft(rest, " \t\n\v\f\r")
		}
	}
	return trimmed, ""
}

// chromiumBrowserStems is the executable-stem set of is_chromium_browser_target
// (impl_.rs): launch targets whose hidden launch under SW_SHOWNOACTIVATE
// triggers renderer-occlusion throttling unless the anti-throttling flags are
// injected. Matched by basename stem, case-insensitive, with or without
// `.exe`. "browser" is Yandex Browser's exe.
var chromiumBrowserStems = map[string]bool{
	"msedge": true, "chrome": true, "brave": true, "opera": true,
	"vivaldi": true, "chromium": true, "thorium": true, "iridium": true,
	"browser": true, "arc": true,
}

// IsChromiumBrowserTarget reports whether the launch target names a
// Chromium-based browser. Accepts bare names, full paths, and round-tripped
// launch paths with trailing arguments (the first token is matched via
// SplitLaunchableTarget).
func IsChromiumBrowserTarget(target string) bool {
	file, _ := SplitLaunchableTarget(target)
	candidate := target
	if file != "" {
		candidate = file
	}
	lower := strings.ToLower(candidate)
	basename := lower
	if i := strings.LastIndexByte(lower, '\\'); i >= 0 {
		basename = lower[i+1:]
	} else if i := strings.LastIndexByte(lower, '/'); i >= 0 {
		basename = lower[i+1:]
	}
	stem := strings.TrimSuffix(basename, ".exe")
	return chromiumBrowserStems[stem]
}

// chromiumOcclusionFeature is the --disable-features value the injection
// merges in (launch_app.rs inject_chromium_anti_throttling_flags).
const chromiumOcclusionFeature = "CalculateNativeWinOcclusion"

// InjectChromiumAntiThrottlingFlags returns additional_arguments extended for
// a hidden-launched Chromium renderer: CalculateNativeWinOcclusion merged
// into any existing --disable-features= entry (or a fresh one at the front),
// plus the two boolean toggles, each inserted at the front only when not
// already present — so the result is idempotent.
func InjectChromiumAntiThrottlingFlags(args []string) []string {
	out := make([]string, len(args))
	copy(out, args)
	hasOcclusion := false
	disableFeaturesIdx := -1
	for i, a := range out {
		if v, ok := strings.CutPrefix(a, "--disable-features="); ok {
			for _, f := range strings.Split(v, ",") {
				if strings.TrimSpace(f) == chromiumOcclusionFeature {
					hasOcclusion = true
				}
			}
			disableFeaturesIdx = i
		}
	}
	if !hasOcclusion {
		if disableFeaturesIdx >= 0 {
			out[disableFeaturesIdx] = out[disableFeaturesIdx] + "," + chromiumOcclusionFeature
		} else {
			out = append([]string{"--disable-features=" + chromiumOcclusionFeature}, out...)
		}
	}
	for _, flag := range []string{
		"--disable-backgrounding-occluded-windows",
		"--disable-renderer-backgrounding",
	} {
		present := false
		for _, a := range out {
			if a == flag {
				present = true
				break
			}
		}
		if !present {
			out = append([]string{flag}, out...)
		}
	}
	return out
}

// IsAUMID reports whether s has the `{PackageFamilyName}!{AppId}` shape
// (launch_uwp.rs is_aumid): exactly one '!', non-empty halves on each side.
func IsAUMID(s string) bool {
	family, app, found := strings.Cut(s, "!")
	return found && family != "" && app != "" && !strings.Contains(app, "!")
}

// LaunchTargetShape is the resolved launch-target params, used to decide
// whether the best-effort foreground-restore guard should fire. `urls` is
// not ported, so the URLs-only carve-out has no input here.
type LaunchTargetShape struct {
	HasAumid      bool
	HasBundleID   bool
	HasName       bool
	HasPath       bool
	HasLaunchPath bool
}

// ShouldRestoreForegroundAfterLaunch ports launch_app.rs
// should_restore_foreground_after_launch: an app-identifying launch is a
// hidden-launch + background drive, so the prior foreground is restored; a
// URLs-only launch (not ported) would have skipped the restore.
func ShouldRestoreForegroundAfterLaunch(shape LaunchTargetShape) bool {
	return shape.HasAumid || shape.HasBundleID || shape.HasName || shape.HasPath || shape.HasLaunchPath
}

// xamlHostClasses are the window classes that identify a XAML / WinUI3 /
// UWP host (keyboard.rs XAML_HOST_CLASSES), matched against the top-level
// class first, then against descendants for ambiguous basenames.
var xamlHostClasses = map[string]bool{
	"ApplicationFrameWindow":                      true,
	"WinUIDesktopWin32WindowClass":                true,
	"Windows.UI.Core.CoreWindow":                  true,
	"Microsoft.UI.Content.DesktopChildSiteBridge": true,
}

// xamlHostExes are exe basenames that are XAML hosts on their own: only a
// UWP/packaged host process ever owns a window under these names.
var xamlHostExes = map[string]bool{
	"calculatorapp.exe":        true, // UWP Calculator
	"calc.exe":                 true, // some Win 11 builds expose the stub directly
	"applicationframehost.exe": true, // generic UWP frame host
	"photos.exe":               true, // UWP Photos
	"systemsettings.exe":       true, // modern Settings
}

// ambiguousXamlHostExes are basenames that exist BOTH as a classic Win32 app
// and as a XAML host depending on the OS version / packaging, so the
// basename alone must never decide the routing.
var ambiguousXamlHostExes = map[string]bool{
	"notepad.exe": true, // Win 10 classic Win32 vs Win 11 WinUI3 (MSIX)
}

// IsXAMLHostClass reports whether cls is one of the XAML host window classes.
func IsXAMLHostClass(cls string) bool { return xamlHostClasses[cls] }

// ExeBasenameOf is the lowercased basename of an image path
// (`C:\Windows\System32\Notepad.EXE` → `notepad.exe`).
func ExeBasenameOf(path string) string {
	basename := path
	if i := strings.LastIndexAny(path, "\\/"); i >= 0 {
		basename = path[i+1:]
	}
	return strings.ToLower(basename)
}

// IsPackagedExePath reports whether path is a packaged (MSIX / Store)
// payload. Windows 11's modern Notepad, Calculator, Photos and Settings all
// run from `...\WindowsApps\...`, while the classic Win32 apps with the same
// names live in `C:\Windows\System32`.
func IsPackagedExePath(path string) bool {
	lower := strings.ToLower(path)
	return strings.Contains(lower, "\\windowsapps\\") || strings.Contains(lower, "/windowsapps/")
}

// ExePathRoutesAsXAML reports whether a process with image path should take
// the XAML route. An unambiguous basename decides alone; an ambiguous one
// also needs a packaged (MSIX) image path or a XAML host class below the
// window, which hasXAMLDescendant reports and is only asked for when needed.
func ExePathRoutesAsXAML(path string, hasXAMLDescendant func() bool) bool {
	exe := ExeBasenameOf(path)
	if xamlHostExes[exe] {
		return true
	}
	if ambiguousXamlHostExes[exe] {
		return IsPackagedExePath(path) || hasXAMLDescendant()
	}
	return false
}

// AsciiAlphanumericVirtualKeyCode ports keycodes.rs
// ascii_alphanumeric_virtual_key_code: Windows defines the A-Z / 0-9
// virtual-key codes as the corresponding uppercase ASCII value, independent
// of the active keyboard layout. Returns 0 for anything else (including
// multi-character names).
func AsciiAlphanumericVirtualKeyCode(key string) uint16 {
	b := len(key) == 1 && key[0] <= 127
	if !b {
		return 0
	}
	c := key[0]
	switch {
	case c >= 'a' && c <= 'z':
		return uint16(c-'a') + 'A'
	case (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'):
		return uint16(c)
	}
	return 0
}

// UnshiftedLayoutKey ports keycodes.rs unshifted_layout_key: the virtual key
// that types a character unshifted on the target's layout, given that
// character's VkKeyScanExW result. 0,false means the key cannot be sent as a
// plain virtual key: the layout has no key for the character (-1, whose
// shift byte is also set), it needs a shift state, or it is only on the
// numpad (0x60..=0x6F), which types a navigation key when NumLock is off.
func UnshiftedLayoutKey(vkScan int16) (uint16, bool) {
	vk := uint8(vkScan)
	shiftState := uint8(vkScan >> 8)
	if shiftState == 0 && (vk < 0x60 || vk > 0x6F) {
		return uint16(vk), true
	}
	return 0, false
}
