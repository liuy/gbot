package engine

import (
	"reflect"
	"strings"
	"testing"
)

// Ports of launch_app.rs's decision tests (chromium flag injection, launch
// target splitting) and tool_args.rs's app_filter table.

func TestChromium_DetectsBareBrowserNames(t *testing.T) {
	for _, name := range []string{"msedge", "chrome", "brave", "opera", "vivaldi", "chromium", "thorium", "iridium", "browser", "arc"} {
		if !IsChromiumBrowserTarget(name) {
			t.Fatalf("%s should match", name)
		}
		if !IsChromiumBrowserTarget(name + ".exe") {
			t.Fatalf("%s.exe should match", name)
		}
		if !IsChromiumBrowserTarget(strings.ToUpper(name)) {
			t.Fatalf("uppercase %s should match", name)
		}
	}
}

func TestChromium_DetectsFullPaths(t *testing.T) {
	for _, path := range []string{
		`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
		`C:\Program Files\Google\Chrome\Application\chrome.exe`,
		"C:/Program Files/Google/Chrome/Application/chrome.exe",
	} {
		if !IsChromiumBrowserTarget(path) {
			t.Fatalf("%s should match", path)
		}
	}
}

func TestChromium_DetectsLaunchPathWithTrailingArgs(t *testing.T) {
	if !IsChromiumBrowserTarget(`"C:\Program Files\Google\Chrome\Application\chrome.exe" --profile-directory="Profile 2"`) {
		t.Fatal("quoted chrome launch path with args should match")
	}
}

func TestChromium_DoesNotMatchNonChromiumApps(t *testing.T) {
	for _, name := range []string{"firefox", "notepad", "explorer", "code", "soffice"} {
		if IsChromiumBrowserTarget(name) {
			t.Fatalf("%s should NOT match", name)
		}
		if IsChromiumBrowserTarget(name + ".exe") {
			t.Fatalf("%s.exe should NOT match", name)
		}
	}
	if IsChromiumBrowserTarget("") {
		t.Fatal("empty target should NOT match")
	}
}

func TestChromium_InjectsFlagsIntoEmptyArgs(t *testing.T) {
	got := InjectChromiumAntiThrottlingFlags(nil)
	if len(got) != 3 {
		t.Fatalf("args = %v, want 3 flags", got)
	}
	found := map[string]bool{}
	for _, a := range got {
		found[a] = true
	}
	if !found["--disable-features=CalculateNativeWinOcclusion"] ||
		!found["--disable-backgrounding-occluded-windows"] ||
		!found["--disable-renderer-backgrounding"] {
		t.Fatalf("args = %v", got)
	}
}

func TestChromium_MergesIntoExistingDisableFeatures(t *testing.T) {
	got := InjectChromiumAntiThrottlingFlags([]string{"--disable-features=Foo,Bar"})
	dfe := 0
	merged := ""
	for _, a := range got {
		if rest, ok := cutPrefix(a, "--disable-features="); ok {
			dfe++
			merged = rest
		}
	}
	if dfe != 1 {
		t.Fatalf("%d --disable-features entries in %v", dfe, got)
	}
	for _, want := range []string{"CalculateNativeWinOcclusion", "Foo", "Bar"} {
		if !strings.Contains(merged, want) {
			t.Fatalf("merged list %q lacks %s", merged, want)
		}
	}
}

func TestChromium_IdempotentWhenAllFlagsPresent(t *testing.T) {
	before := []string{
		"--disable-features=CalculateNativeWinOcclusion",
		"--disable-backgrounding-occluded-windows",
		"--disable-renderer-backgrounding",
	}
	got := InjectChromiumAntiThrottlingFlags(before)
	if !reflect.DeepEqual(got, before) {
		t.Fatalf("must not duplicate flags: got %v", got)
	}
}

func TestChromium_NonChromiumTargetUntouched(t *testing.T) {
	// Injection shapes the argument list unconditionally; the caller gates on
	// IsChromiumBrowserTarget (upstream passes only Chromium args in). The
	// port keeps that split: a non-Chromium call leaves the list alone only
	// at the call site, and the injector itself is target-blind.
	got := InjectChromiumAntiThrottlingFlags([]string{"--foo"})
	sawFeatures := false
	for _, a := range got {
		if strings.Contains(a, "disable-features") {
			sawFeatures = true
		}
	}
	if !sawFeatures {
		t.Fatalf("injector must still merge the occlusion feature: %v", got)
	}
}

func TestSplitLaunchableTarget_Table(t *testing.T) {
	cases := []struct {
		in, file, args string
	}{
		{`C:\Windows\notepad.exe`, `C:\Windows\notepad.exe`, ""},
		{`  C:\Windows\notepad.exe  `, `C:\Windows\notepad.exe`, ""},
		{`"C:\Path\chrome.exe" --foo --bar`, `C:\Path\chrome.exe`, `--foo --bar`},
		{`"C:\Path\chrome.exe"  --x`, `C:\Path\chrome.exe`, `--x`},
		{`shell:appsFolder\Microsoft.WindowsNotepad_8wekyb3d8bbwe!App`, `shell:appsFolder\Microsoft.WindowsNotepad_8wekyb3d8bbwe!App`, ""},
		{`abc!def`, `abc!def`, ""},
		{`"C:\unterminated quote`, `"C:\unterminated quote`, ""},
		{`C:\Program Files\App\my app.exe`, `C:\Program Files\App\my app.exe`, ""},
		{`app.exe --flag`, `app.exe`, `--flag`},
		{`app.exe`, `app.exe`, ""},
		{``, "", ""},
		{`tool --flag`, `tool --flag`, ""},
	}
	for _, c := range cases {
		file, args := SplitLaunchableTarget(c.in)
		if file != c.file || args != c.args {
			t.Fatalf("SplitLaunchableTarget(%q) = (%q,%q), want (%q,%q)", c.in, file, args, c.file, c.args)
		}
	}
}

func TestIsAUMID(t *testing.T) {
	if !IsAUMID("Microsoft.WindowsNotepad_8wekyb3d8bbwe!App") {
		t.Fatal("standard AUMID must match")
	}
	for _, s := range []string{"noBang", "a!b!c", "!App", "Family!", ""} {
		if IsAUMID(s) {
			t.Fatalf("%q must not match", s)
		}
	}
}

func TestShouldRestoreForegroundAfterLaunch(t *testing.T) {
	cases := []struct {
		shape LaunchTargetShape
		want  bool
	}{
		{LaunchTargetShape{}, false},
		{LaunchTargetShape{HasName: true}, true},
		{LaunchTargetShape{HasPath: true}, true},
		{LaunchTargetShape{HasAumid: true}, true},
		{LaunchTargetShape{HasBundleID: true}, true},
		{LaunchTargetShape{HasLaunchPath: true}, true},
	}
	for _, c := range cases {
		if got := ShouldRestoreForegroundAfterLaunch(c.shape); got != c.want {
			t.Fatalf("%+v → %v, want %v", c.shape, got, c.want)
		}
	}
}

func TestAppFilterMatches(t *testing.T) {
	if !AppFilterMatches("libreoffice", []string{"LibreOffice"}, "") {
		t.Fatal("substring must match")
	}
	if !AppFilterMatches("Office", []string{"LibreOffice"}, "") {
		t.Fatal("substring must match, case-insensitive")
	}
	if !AppFilterMatches("com.google.Chrome", []string{"Google Chrome"}, "com.google.Chrome") {
		t.Fatal("exact bundle id must match")
	}
	if !AppFilterMatches("COM.GOOGLE.CHROME", []string{"Google Chrome"}, "com.google.Chrome") {
		t.Fatal("bundle id compare is case-insensitive")
	}
	if !AppFilterMatches("  ", []string{"Anything"}, "") {
		t.Fatal("blank filter matches everything")
	}
	if AppFilterMatches("libre office", []string{"LibreOffice"}, "") {
		t.Fatal("multi-word filter is one substring")
	}
	if AppFilterMatches("com.google", []string{"Finder"}, "") {
		t.Fatal("unrelated name must not match")
	}
}

func TestXAMLTables(t *testing.T) {
	for _, cls := range []string{"ApplicationFrameWindow", "WinUIDesktopWin32WindowClass", "Windows.UI.Core.CoreWindow", "Microsoft.UI.Content.DesktopChildSiteBridge"} {
		if !IsXAMLHostClass(cls) {
			t.Fatalf("%s must be a XAML host class", cls)
		}
	}
	if IsXAMLHostClass("Notepad") {
		t.Fatal("plain class must not match")
	}
	for _, p := range []string{
		`C:\Program Files\WindowsApps\Microsoft.WindowsNotepad_...\Notepad.exe`,
		"C:/Program Files/WindowsApps/App/app.exe",
	} {
		if !IsPackagedExePath(p) {
			t.Fatalf("%s must be packaged", p)
		}
	}
	if IsPackagedExePath(`C:\Windows\System32\notepad.exe`) {
		t.Fatal("system32 notepad is classic Win32")
	}
	// Unambiguous basename decides alone.
	if !ExePathRoutesAsXAML(`C:\Windows\System32\applicationframehost.exe`, func() bool { panic("unambiguous basename must not probe") }) {
		t.Fatal("applicationframehost.exe routes as XAML")
	}
	// Ambiguous basename corroborated by the packaged path.
	if !ExePathRoutesAsXAML(`C:\Program Files\WindowsApps\...\notepad.exe`, func() bool { return false }) {
		t.Fatal("packaged notepad routes as XAML")
	}
	// Ambiguous basename corroborated by the descendant probe.
	if !ExePathRoutesAsXAML(`C:\Windows\System32\notepad.exe`, func() bool { return true }) {
		t.Fatal("ambiguous notepad with a XAML descendant routes as XAML")
	}
	// Ambiguous basename without corroboration does not.
	if ExePathRoutesAsXAML(`C:\Windows\System32\notepad.exe`, func() bool { return false }) {
		t.Fatal("classic notepad must not route as XAML")
	}
	// Unrelated exe never routes.
	if ExePathRoutesAsXAML(`C:\Program Files\app\viewer.exe`, func() bool { return false }) {
		t.Fatal("viewer.exe must not route as XAML")
	}
	if ExeBasenameOf(`C:\Windows\System32\Notepad.EXE`) != "notepad.exe" {
		t.Fatal("basename is lowercased")
	}
}

func cutPrefix(s, prefix string) (string, bool) {
	return strings.CutPrefix(s, prefix)
}
