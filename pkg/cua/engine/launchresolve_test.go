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
