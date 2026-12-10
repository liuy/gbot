package engine

import (
	"reflect"
	"testing"
)

func TestLaunchIdentityNeedles(t *testing.T) {
	for _, tc := range []struct {
		name          string
		target, aumid string
		want          []string
	}{
		{"path form", `C:\Windows\System32\notepad.exe`, "", []string{"notepad"}},
		{"bare name", "notepad", "", []string{"notepad"}},
		{"quoted launch_path with args", `"C:\p\app.exe" --flag`, "", []string{"app"}},
		{"aumid param drops hash and generics", "", "Microsoft.WindowsNotepad_8wekyb3d8bbwe!App", []string{"notepad"}},
		{"edge family keeps the distinctive word", "", "Microsoft.MicrosoftEdge_8wekyb3d8bbwe!App", []string{"edge"}},
		{"shell round-trip form", `shell:appsFolder\Microsoft.WindowsNotepad_8wekyb3d8bbwe!App`, "", []string{"notepad"}},
		{"sub-3-rune basename disables the tiers", "go", "", nil},
		{"family of only generic words disables the tiers", "", "Microsoft.App_Hash123", nil},
		{"family of only sub-3-rune words disables the tiers", "", "X.Y!App", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := LaunchIdentityNeedles(tc.target, tc.aumid)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("needles(%q, %q) = %v, want %v", tc.target, tc.aumid, got, tc.want)
			}
		})
	}
}

func TestWindowIdentityMatch(t *testing.T) {
	needles := []string{"notepad"}
	if !windowIdentityMatch(Window{Title: "*Untitled - Notepad"}, "", needles) {
		t.Fatalf("title match missed")
	}
	if !windowIdentityMatch(Window{Title: "t"}, "Notepad.exe", needles) {
		t.Fatalf("process-name match missed")
	}
	if windowIdentityMatch(Window{Title: "Calculator"}, "CalculatorApp.exe", needles) {
		t.Fatalf("false positive on a non-matching window")
	}
	if windowIdentityMatch(Window{Title: "Notepad"}, "Notepad.exe", nil) {
		t.Fatalf("empty needles must disable matching entirely")
	}
}

// Tier 3's predicate is the single-instance handoff definition itself: a
// window CREATED BY THIS LAUNCH (an HWND absent from the pre-launch
// snapshot) owned by a PRE-EXISTING same-identity process. The cmd.exe
// case pinned here: an unrelated pre-existing console shares the app
// identity but its HWND predates the launch — matching it would hand the
// agent a window that has nothing to do with the launch.
func TestExistingWindowMatchHWNDDelta(t *testing.T) {
	needles := []string{"notepad"}
	preOwners := map[uint32]bool{7: true}
	preHwnds := map[uint64]bool{100: true}

	// The handoff: a new HWND (200) under the pre-existing pid 7.
	handoff := Window{Hwnd: 200, PID: 7, Title: "*Untitled - Notepad", OnScreen: true}
	w, ok := existingWindowMatch([]Window{handoff}, map[uint32]string{7: "Notepad.exe"}, preOwners, preHwnds, needles, 42)
	if !ok || w.Hwnd != 200 {
		t.Fatalf("handoff (new HWND under an old pid) must match, got ok=%v w=%v", ok, w)
	}

	// The cmd.exe case: the pre-existing HWND (100) is excluded even though
	// the pid and identity both match — that window predates the launch.
	old := Window{Hwnd: 100, PID: 7, Title: "pywmcp-server", OnScreen: true}
	if _, ok := existingWindowMatch([]Window{old}, map[uint32]string{7: "cmd.exe"}, preOwners, preHwnds, []string{"cmd"}, 42); ok {
		t.Fatalf("a pre-existing HWND must never match: the launch did not create it")
	}

	// The launched pid itself had tier 1's chance.
	launched := Window{Hwnd: 300, PID: 42, Title: "Notepad", OnScreen: true}
	if _, ok := existingWindowMatch([]Window{launched}, map[uint32]string{42: "Notepad.exe"}, preOwners, preHwnds, needles, 42); ok {
		t.Fatalf("the launched pid must stay excluded from tier 3")
	}

	// The launched pid stays excluded even when the pre-launch snapshot knew
	// it (pid reuse): its fresh HWND is still tier 1's territory, and tier 3
	// must not adopt it just because the owner pre-dates the launch.
	pre := map[uint32]bool{7: true, 42: true}
	reused := Window{Hwnd: 300, PID: 42, Title: "Notepad", OnScreen: true}
	if _, ok := existingWindowMatch([]Window{reused}, map[uint32]string{42: "Notepad.exe"}, pre, preHwnds, needles, 42); ok {
		t.Fatalf("the launched pid stays excluded even as a pre-launch owner")
	}

	// A gated row in front of the handoff (z-order) only skips: the scan must
	// continue to the rows behind it, not stop at the first gated one.
	rows := []Window{
		{Hwnd: 100, PID: 7, Title: "t", OnScreen: true},
		{Hwnd: 200, PID: 7, Title: "*Untitled - Notepad", OnScreen: true},
	}
	w, ok = existingWindowMatch(rows, map[uint32]string{7: "Notepad.exe"}, preOwners, preHwnds, needles, 42)
	if !ok || w.Hwnd != 200 {
		t.Fatalf("the scan must continue past a gated row and match the handoff 200, got ok=%v w=%v", ok, w)
	}

	// A new pid is tier 2's territory.
	fresh := Window{Hwnd: 400, PID: 99, Title: "Notepad", OnScreen: true}
	if _, ok := existingWindowMatch([]Window{fresh}, map[uint32]string{99: "Notepad.exe"}, preOwners, preHwnds, needles, 42); ok {
		t.Fatalf("a post-launch pid belongs to tier 2, not tier 3")
	}
}
