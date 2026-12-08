//go:build windows

package launch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLaunchShellExePathRoutesCreateProcess(t *testing.T) {
	// A file-path .exe target is CreateProcessW territory. The route is
	// observable through the failing call's name — no real launch needed.
	// The target must EXIST (isExeFile stats it) yet not be launchable, so a
	// garbage .exe exercises the route and CreateProcessW itself renders the
	// failure; a nonexistent path would detour into the shell route instead.
	bad := filepath.Join(t.TempDir(), "not-an-image.exe")
	if err := os.WriteFile(bad, []byte("not a pe image"), 0o755); err != nil {
		t.Fatalf("write staging exe: %v", err)
	}
	_, err := LaunchShell(bad, "", false)
	if err == nil {
		t.Fatal("launching a non-image exe must fail")
	}
	if !strings.Contains(err.Error(), "CreateProcessW") {
		t.Fatalf("exe path did not route through CreateProcessW: %v", err)
	}
}

func TestLaunchShellLaunchesExePath(t *testing.T) {
	// The routed branch actually spawns: cmd exits instantly and the pid is
	// the verdict's seed.
	pid, err := LaunchShell(`C:\Windows\System32\cmd.exe`, "/c exit 7", false)
	if err != nil {
		t.Fatalf("LaunchShell(cmd.exe): %v", err)
	}
	if pid == 0 {
		t.Fatal("CreateProcessW launch returned pid 0")
	}
}

func TestLaunchShellNameFormStaysOnShellExecute(t *testing.T) {
	// Name-form (PATH/association lookup) keeps the shell route even when
	// the name misses. The route runs through the self-helper
	// (helper_windows_test.go's init gives this test binary the entry), so
	// the failure is the child's ERR line mapped back to the in-process
	// "ShellExecuteExW(...)" shape — the full
	// parent→spawn→ShellExecuteExW→protocol chain, not an in-process call.
	_, err := LaunchShell("gbot-cua-no-such-app-xyz", "", false)
	if err == nil {
		t.Fatal("name lookup of a nonexistent app must fail")
	}
	if !strings.Contains(err.Error(), "ShellExecuteExW") {
		t.Fatalf("name-form target did not route through ShellExecuteExW: %v", err)
	}
}

// rungSpy records which route LaunchShell took, with the arguments it
// forwarded; the seams default to the real functions and the cleanup puts
// them back.
type rungSpy struct {
	createFile, shellFile   string
	createArgs, shellArgs   string
	createShow, shellShow   int32
	createCalls, shellCalls int
	searchTarget            string
	searchCalls             int
	searchResult            string
}

func TestLaunchShell_SearchPathRungResolvesNameForm(t *testing.T) {
	// A bare name the PATH rung resolves to an existing .exe launches via
	// CreateProcessW on the resolved absolute path.
	const resolved = `C:\Windows\System32\notepad.exe`
	spy := &rungSpy{searchResult: resolved}
	restore := stubLaunchSeams(t, spy)
	defer restore()
	pid, err := LaunchShell("notepad", "-arg", true)
	if err != nil {
		t.Fatalf("LaunchShell(notepad): %v", err)
	}
	if pid != 42 {
		t.Fatalf("pid = %d, want the stub's 42", pid)
	}
	if spy.searchCalls != 1 || spy.searchTarget != "notepad" {
		t.Fatalf("search calls=%d target=%q, want exactly 1 for %q", spy.searchCalls, spy.searchTarget, "notepad")
	}
	if spy.createCalls != 1 || spy.createFile != resolved || spy.createArgs != "-arg" || spy.createShow != swShowminnoactive {
		t.Fatalf("create calls=%d file=%q args=%q show=%d, want 1 × (%q, -arg, %d)",
			spy.createCalls, spy.createFile, spy.createArgs, spy.createShow, resolved, swShowminnoactive)
	}
	if spy.shellCalls != 0 {
		t.Fatalf("shell route ran %d time(s); the resolved name must bypass ShellExecuteExW", spy.shellCalls)
	}
}

func TestLaunchShell_SearchPathMissKeepsShellRoute(t *testing.T) {
	// What SearchPathW cannot resolve falls through to the shell route —
	// the "ShellExecuteExW(...)" error shape of the still-unresolved case
	// stays, and the resolved-name CreateProcessW route must not run.
	spy := &rungSpy{}
	restore := stubLaunchSeams(t, spy)
	defer restore()
	pid, err := LaunchShell("gbot-cua-no-such-app-xyz", "", false)
	if err != nil {
		t.Fatalf("the stubbed shell route must succeed: %v", err)
	}
	if pid != 7 {
		t.Fatalf("pid = %d, want the stub's 7", pid)
	}
	if spy.searchCalls != 1 || spy.searchTarget != "gbot-cua-no-such-app-xyz" {
		t.Fatalf("search calls=%d target=%q, want exactly 1 for the name", spy.searchCalls, spy.searchTarget)
	}
	if spy.shellCalls != 1 || spy.shellFile != "gbot-cua-no-such-app-xyz" || spy.shellArgs != "" || spy.shellShow != swShownoactivate {
		t.Fatalf("shell calls=%d file=%q args=%q show=%d, want 1 × (name, \"\", %d)",
			spy.shellCalls, spy.shellFile, spy.shellArgs, spy.shellShow, swShownoactivate)
	}
	if spy.createCalls != 0 {
		t.Fatalf("create route ran %d time(s) on an unresolved name", spy.createCalls)
	}
}

func TestLaunchShell_SearchPathNonExeKeepsAssociation(t *testing.T) {
	// The guard itself, against the real SearchPathW: a name resolving to a
	// non-exe is not claimed for CreateProcessW (the association semantics
	// stay on the shell route), and a name resolving to an existing .exe is.
	// SearchPathW's lpPath-NULL order includes the current directory, so the
	// fixture files live in a temp cwd.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	tmp := t.TempDir()
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("chdir %s: %v", tmp, err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })
	exe := filepath.Join(tmp, "gbot-cua-rung-exe.exe")
	if err := os.WriteFile(exe, []byte("not a pe image"), 0o755); err != nil {
		t.Fatalf("write exe fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "gbot-cua-rung-doc.txt"), []byte("doc"), 0o644); err != nil {
		t.Fatalf("write doc fixture: %v", err)
	}
	got := searchPathExe("gbot-cua-rung-exe")
	if got == "" {
		t.Fatal("searchPathExe must resolve the .exe fixture from the current directory")
	}
	if !strings.EqualFold(got, exe) {
		t.Fatalf("searchPathExe = %q, want %q", got, exe)
	}
	if doc := searchPathExe("gbot-cua-rung-doc"); doc != "" {
		t.Fatalf("searchPathExe = %q, want \"\" for a non-exe resolution", doc)
	}
	if miss := searchPathExe("gbot-cua-rung-no-such-name"); miss != "" {
		t.Fatalf("searchPathExe = %q, want \"\" on a miss", miss)
	}
}

// stubLaunchSeams wires the routing seams to the spy: searchPathFn answers
// spy.searchResult ("" = miss) and the route sinks record instead of
// launching.
func stubLaunchSeams(t *testing.T, spy *rungSpy) func() {
	t.Helper()
	prevSearch, prevCreate, prevShell := searchPathFn, createProcessFn, shellExecuteFn
	searchPathFn = func(target string) string {
		spy.searchCalls++
		spy.searchTarget = target
		return spy.searchResult
	}
	createProcessFn = func(file, args string, nShow int32) (uint32, error) {
		spy.createCalls++
		spy.createFile, spy.createArgs, spy.createShow = file, args, nShow
		return 42, nil
	}
	shellExecuteFn = func(file, args string, nShow int32) (uint32, error) {
		spy.shellCalls++
		spy.shellFile, spy.shellArgs, spy.shellShow = file, args, nShow
		return 7, nil
	}
	return func() { searchPathFn, createProcessFn, shellExecuteFn = prevSearch, prevCreate, prevShell }
}

// TestEqualFoldASCIILengthMismatch pins the length gate: extensions longer
// than ".exe" (".docx", ".jpeg") arrive as the `a` argument from
// isExeFile(filepath.Ext(target), ".exe") and previously indexed b out of
// range — an agent-reachable daemon-killing panic.
func TestEqualFoldASCIILengthMismatch(t *testing.T) {
	cases := []struct {
		a, b   string
		expect bool
	}{
		{".exe", ".exe", true},
		{".EXE", ".exe", true},
		{".docx", ".exe", false},
		{".jpeg", ".exe", false},
		{".ex", ".exe", false},
		{".exe", ".docx", false},
		{"", ".exe", false},
		{".exe", "", false},
	}
	for _, tc := range cases {
		if got := equalFoldASCII(tc.a, tc.b); got != tc.expect {
			t.Errorf("equalFoldASCII(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.expect)
		}
	}
}
