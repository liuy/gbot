package engine

import (
	"reflect"
	"testing"
)

// keys_mutants_test.go pins launch-table and keycode behavior the package
// mutation run left standing. The two keycode ports had no coverage at all,
// so their tables are pinned value-for-value at every comparison boundary;
// the launch-table pins target the guard/passthrough forks the existing
// tables miss.

// The z-index clamp loses its negative-position guard to a 0 → -1 decrement:
// a front-to-back position below zero must clamp to 0, not add back a slot.
func TestZIndexFromFrontToBack_Boundaries(t *testing.T) {
	for _, row := range []struct {
		total, position, want int
	}{
		{5, 0, 4},
		{5, 4, 0},
		{5, 5, 0},
		{5, 9, 0},
		{5, -1, 4},
		{5, -9, 4},
		{1, 0, 0},
		{1, 1, 0},
		{2, 1, 0},
		{0, 0, 0},
	} {
		if got := ZIndexFromFrontToBack(row.total, row.position); got != row.want {
			t.Fatalf("ZIndexFromFrontToBack(%d, %d) = %d, want %d", row.total, row.position, got, row.want)
		}
	}
}

// The blank-filter early return must fire before the names loop: with no
// names at all, a blank filter still matches everything (a skipped guard
// falls into the loop and answers false). The bundle-id disjunct needs its
// own negative: a non-matching bundle id must not early-return true.
func TestAppFilterMatches_BlankFilterAndBundleGuard(t *testing.T) {
	if !AppFilterMatches("", nil, "") {
		t.Fatal("a blank filter matches everything, names or not")
	}
	if !AppFilterMatches("   ", nil, "") {
		t.Fatal("a whitespace-only filter is blank after trimming")
	}
	if AppFilterMatches("firefox", []string{"Finder"}, "com.google.Chrome") {
		t.Fatal("a non-matching bundle id must not match")
	}
}

// AUMID / shell tokens pass through whole even when quoting or an exe stem
// would otherwise split them: the '!' passthrough must win over the quoted
// branch, and the shell: prefix must win even when the first token looks
// like a launchable exe.
func TestSplitLaunchableTarget_AumidPassthroughBoundaries(t *testing.T) {
	for _, c := range []struct{ in, file, args string }{
		{`C:\tools\a!b.exe --flag`, `C:\tools\a!b.exe --flag`, ""},
		{`shell:app.exe --x`, `shell:app.exe --x`, ""},
	} {
		file, args := SplitLaunchableTarget(c.in)
		if file != c.file || args != c.args {
			t.Fatalf("SplitLaunchableTarget(%q) = (%q,%q), want (%q,%q)", c.in, file, args, c.file, c.args)
		}
	}
}

// The token split accepts all six whitespace kinds — each must split, so a
// check dropped from the IndexFunc predicate is observable on its own kind.
func TestSplitLaunchableTarget_SplitsOnEveryWhitespaceKind(t *testing.T) {
	for _, sep := range []string{" ", "\t", "\n", "\v", "\f", "\r"} {
		in := "app.exe" + sep + "--flag"
		file, args := SplitLaunchableTarget(in)
		if file != "app.exe" || args != "--flag" {
			t.Fatalf("SplitLaunchableTarget(%q) = (%q,%q), want (app.exe,--flag)", in, file, args)
		}
	}
}

// The injector's front-insert order and its fresh-feature merge are exact:
// without an existing --disable-features entry the feature must be prepended
// as its own flag (an off-by-one start index would corrupt args[0] instead).
func TestChromium_InjectsExactArgsOrder(t *testing.T) {
	got := InjectChromiumAntiThrottlingFlags([]string{"--foo"})
	want := []string{
		"--disable-renderer-backgrounding",
		"--disable-backgrounding-occluded-windows",
		"--disable-features=CalculateNativeWinOcclusion",
		"--foo",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("args = %v, want %v", got, want)
	}
	got = InjectChromiumAntiThrottlingFlags([]string{"--disable-features=Foo"})
	want = []string{
		"--disable-renderer-backgrounding",
		"--disable-backgrounding-occluded-windows",
		"--disable-features=Foo,CalculateNativeWinOcclusion",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("merged args = %v, want %v", got, want)
	}
}

// Every member of the unambiguous XAML host exe table routes on the basename
// alone; dropping any entry would fall through to a plain-Win32 answer.
func TestXAMLHostExeTable_Complete(t *testing.T) {
	for _, exe := range []string{"calculatorapp.exe", "calc.exe", "photos.exe", "systemsettings.exe"} {
		path := `C:\Windows\System32\` + exe
		if !ExePathRoutesAsXAML(path, func() bool { panic("unambiguous basename must not probe") }) {
			t.Fatalf("%s must route as XAML", path)
		}
	}
}

// Both separator kinds are basename boundaries: a separator at index 0 still
// yields the basename, and either separator kind terminates the directory.
func TestExeBasenameOf_SeparatorBoundaries(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`\Notepad.EXE`, "notepad.exe"},
		{`C:\a\B.EXE`, "b.exe"},
		{`C:/x/N.EXE`, "n.exe"},
		{"plain.EXE", "plain.exe"},
	} {
		if got := ExeBasenameOf(c.in); got != c.want {
			t.Fatalf("ExeBasenameOf(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// A separator at index 0 is still a basename boundary: a target that is only
// a leading `\` or `/` plus the exe must resolve to the stem, so dropping the
// `>= 0` boundary on either LastIndexByte check (the whole path stays the
// candidate) cannot survive.
func TestChromiumBrowserTarget_LeadingSeparatorBoundary(t *testing.T) {
	for _, target := range []string{`\msedge.exe`, `/msedge.exe`} {
		if !IsChromiumBrowserTarget(target) {
			t.Fatalf("%q should match: the leading separator still splits the basename", target)
		}
	}
}

// The A-Z / 0-9 virtual-key identity is exact at every range edge and
// non-alnum neighbor; multi-char and non-ASCII names answer 0.
func TestAsciiAlphanumericVirtualKeyCode_Table(t *testing.T) {
	for _, c := range []struct {
		key  string
		want uint16
	}{
		{"a", 65}, {"z", 90}, {"m", 77},
		{"A", 65}, {"Z", 90}, {"B", 66},
		{"0", 48}, {"9", 57}, {"5", 53},
		{"", 0}, {"ab", 0}, {"{", 0}, {"@", 0}, {"[", 0},
		{"/", 0}, {":", 0}, {"\x00", 0}, {"\x7f", 0}, {"\xc8", 0},
	} {
		if got := AsciiAlphanumericVirtualKeyCode(c.key); got != c.want {
			t.Fatalf("AsciiAlphanumericVirtualKeyCode(%q) = %d, want %d", c.key, got, c.want)
		}
	}
}

// unshifted_layout_key admits exactly the shift-free, non-numpad virtual keys:
// both numpad edges (0x5F in, 0x60..0x6F out) and both shift states are exact.
func TestUnshiftedLayoutKey_Table(t *testing.T) {
	for _, c := range []struct {
		scan int16
		vk   uint16
		ok   bool
	}{
		{0x0041, 0x41, true},
		{0x005F, 0x5F, true},
		{0x0060, 0, false},
		{0x0065, 0, false},
		{0x006F, 0, false},
		{0x0070, 0x70, true},
		{0x0081, 0x81, true},
		{0x0141, 0, false},
	} {
		vk, ok := UnshiftedLayoutKey(c.scan)
		if vk != c.vk || ok != c.ok {
			t.Fatalf("UnshiftedLayoutKey(%#04x) = (%#04x, %v), want (%#04x, %v)", c.scan, vk, ok, c.vk, c.ok)
		}
	}
}
