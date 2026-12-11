package engine

import (
	"errors"
	"reflect"
	"testing"
)

// Needle-derivation edges beyond launchresolve_test.go's table: separator and
// brace shapes, camel-boundary corners, and the sort that makes needle sets
// deterministic.
func TestLaunchIdentityNeedles_ShapeEdges(t *testing.T) {
	for _, tc := range []struct {
		name          string
		target, aumid string
		want          []string
	}{
		// The family path may start with the separator itself; the strip
		// must still happen (LastIndexAny finds it at index 0).
		{"separator at the front", `\notepad_h1!App`, "", []string{"notepad"}},
		// A lowercase family keeps the path prefix in the first camel word
		// unless the separator itself is stripped off.
		{"lowercase family after a path prefix", `shell:appsFolder\notepad_h1!App`, "", []string{"notepad"}},
		// Braced aumids (the shell round-trip form) lose their braces before
		// the words split.
		{"braced aumid with a hash", "", "{notepad_h1!App}", []string{"notepad"}},
		{"braced aumid without a hash", "", "{edge!App}", []string{"edge!"}},
		// A family whose only word starts with '_' still strips the hash at
		// index 0; without the strip the underscore fuses into the word.
		{"underscore-prefixed family", "", "_ab!App", nil},
		// The tail word after the last camel boundary must be flushed.
		{"camel boundary after a single-char word", "", "AbCNotepad_h1!App", []string{"notepad"}},
		{"leading lowercase word", "", "aBCNotepad_h1!App", []string{"notepad"}},
		// A trailing uppercase rune sits at the rune-slice end: the lookahead
		// must stay inside the bounds.
		{"trailing uppercase rune", "", "NotepaD_h1!App", []string{"notepa"}},
		// The final upper-lower pair decides by lookahead alone.
		{"camel pair at the tail", "", "aXYb_h1!App", nil},
		// A word of exactly three runes still clears the length floor.
		{"three-rune word", "", "Abc_h1!App", []string{"abc"}},
		// Needle sets are sorted, whatever order the words come out in.
		{"multi-word family sorts", "", "Notepad.Checker_1!App", []string{"checker", "notepad"}},
		// The basename fallback trims separator, extension and quotes.
		{"leading-separator basename", `\app.exe`, "", []string{"app"}},
		{"unterminated quoted basename", `"app.exe`, "", []string{"app"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := LaunchIdentityNeedles(tc.target, tc.aumid)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("needles(%q, %q) = %v, want %v", tc.target, tc.aumid, got, tc.want)
			}
		})
	}
}

// The pre-launch snapshot feeds tier 2's pid diff and tier 3's hwnd diff; a
// successful enumeration fills both, a failed one leaves both empty.
func TestPreLaunchWindowSnapshot(t *testing.T) {
	b := &toolBackend{}
	b.windows = []Window{
		{Hwnd: 0x10, PID: 7, Title: "a"},
		{Hwnd: 0x40, PID: 8, Title: "b"},
	}
	owners, hwnds := preLaunchWindowSnapshot(b)
	wantOwners := map[uint32]bool{7: true, 8: true}
	wantHwnds := map[uint64]bool{0x10: true, 0x40: true}
	if !reflect.DeepEqual(owners, wantOwners) {
		t.Fatalf("owners = %v, want %v", owners, wantOwners)
	}
	if !reflect.DeepEqual(hwnds, wantHwnds) {
		t.Fatalf("hwnds = %v, want %v", hwnds, wantHwnds)
	}

	b.listWinErr = errors.New("enum failed")
	owners, hwnds = preLaunchWindowSnapshot(b)
	if len(owners) != 0 || len(hwnds) != 0 {
		t.Fatalf("a failed enumeration must degrade to empty sets: %v %v", owners, hwnds)
	}
}

// Tier 2 adopts the first post-launch pid whose identity matches, skipping
// pre-launch pids and identity misses in z-order.
func TestNewWindowMatch_Tier2(t *testing.T) {
	needles := []string{"notepad"}
	rows := []Window{
		{Hwnd: 100, PID: 7, Title: "old"},
		{Hwnd: 150, PID: 55, Title: "Browser"},
		{Hwnd: 200, PID: 99, Title: "*Untitled - Notepad"},
	}
	names := map[uint32]string{7: "notepad.exe", 55: "browser.exe", 99: "notepad.exe"}
	pre := map[uint32]bool{7: true}
	w, ok := newWindowMatch(rows, names, pre, needles)
	if !ok || w.Hwnd != 200 {
		t.Fatalf("tier 2 must adopt hwnd 200, got ok=%v w=%v", ok, w)
	}
	if _, ok := newWindowMatch(rows, names, pre, nil); ok {
		t.Fatal("empty needles disable tier 2")
	}
}

// A pid-gated row in front of the handoff only skips: the scan must reach the
// rows behind it.
func TestExistingWindowMatch_PidGatedRowsScanOn(t *testing.T) {
	preOwners := map[uint32]bool{7: true}
	preHwnds := map[uint64]bool{}
	rows := []Window{
		{Hwnd: 150, PID: 99, Title: "Notepad"},
		{Hwnd: 200, PID: 7, Title: "*Untitled - Notepad"},
	}
	w, ok := existingWindowMatch(rows, map[uint32]string{7: "Notepad.exe"}, preOwners, preHwnds, []string{"notepad"}, 42)
	if !ok || w.Hwnd != 200 {
		t.Fatalf("the scan must pass the tier-2 pid and match hwnd 200, got ok=%v w=%v", ok, w)
	}
}
