package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShouldReexecForStderrLog(t *testing.T) {
	cases := []struct {
		name       string
		goos       string
		daemonMode bool
		markerSet  bool
		want       bool
	}{
		{"windows GUI daemon, fresh", "windows", true, false, true},
		{"marker already set (re-exec child)", "windows", true, true, false},
		{"TUI mode has a console", "windows", false, false, false},
		{"linux daemon keeps its console", "linux", true, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldReexecForStderrLog(tc.goos, tc.daemonMode, tc.markerSet); got != tc.want {
				t.Fatalf("shouldReexecForStderrLog(%q, %v, %v) = %v, want %v",
					tc.goos, tc.daemonMode, tc.markerSet, got, tc.want)
			}
		})
	}
}

func TestBuildReexecCmd(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "stderr.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	env := []string{"A=1", "B=2"}
	cmd := buildReexecCmd("/usr/bin/gbot", []string{"-d", "--verbose"}, env, f)
	if cmd.Path != "/usr/bin/gbot" {
		t.Errorf("cmd.Path = %q, want the exe path", cmd.Path)
	}
	if len(cmd.Args) != 3 || cmd.Args[1] != "-d" || cmd.Args[2] != "--verbose" {
		t.Errorf("cmd.Args = %v, want the args preserved", cmd.Args)
	}
	if cmd.Stderr != f {
		t.Errorf("cmd.Stderr is not the log file handle")
	}
	joined := ""
	for _, kv := range cmd.Env {
		joined += kv + "\n"
	}
	if !strings.Contains(joined, stderrLoggedEnv+"=1") || !strings.Contains(joined, "GOTRACEBACK=all") {
		t.Errorf("cmd.Env missing GBOT_STDERR_LOGGED/GOTRACEBACK=all:\n%s", joined)
	}
	// The original environment must survive the two added markers.
	if !strings.Contains(joined, "A=1") || !strings.Contains(joined, "B=2") {
		t.Errorf("cmd.Env lost the original environment:\n%s", joined)
	}
}

// withReexecHook swaps the spawn seam for the duration of a test, so the
// wiring around the (Windows-only, untestable-here) exec is covered.
func withReexecHook(t *testing.T, hook func(args []string, logPath string) error) {
	t.Helper()
	previous := reexecSelfHook
	reexecSelfHook = hook
	previousInTest := inTestBinary
	inTestBinary = false
	t.Cleanup(func() {
		reexecSelfHook = previous
		inTestBinary = previousInTest
	})
}

func TestTryReexecForStderrLogIgnoresStaleTableflipMarker(t *testing.T) {
	// tableflip never runs on Windows (upgrade_windows.go), so a TABLEFLIP_
	// marker in a Windows environment is always stale — guarding on it would
	// only deny the panic logging to a daemon that inherited junk.
	t.Setenv(tableflipEnvPrefix+"HAS_PARENT_TEST", "1")
	t.Setenv(stderrLoggedEnv, "")
	calls := 0
	withReexecHook(t, func([]string, string) error {
		calls++
		return nil
	})
	if !tryReexecForStderrLog("windows", true, filepath.Join(t.TempDir(), "gbot.log")) {
		t.Fatal("tryReexecForStderrLog = false despite a stale tableflip marker, want true")
	}
	if calls != 1 {
		t.Errorf("spawn hook called %d times, want 1", calls)
	}
}

func TestTryReexecForStderrLogAnyMarkerValueBlocks(t *testing.T) {
	// The spawn appends GBOT_STDERR_LOGGED=1 without filtering inherited
	// entries and Windows duplicate keys resolve to the first — a value
	// check narrower than "non-empty" would let marker=0 spawn-chain.
	t.Setenv(stderrLoggedEnv, "0")
	calls := 0
	withReexecHook(t, func([]string, string) error {
		calls++
		return nil
	})
	if tryReexecForStderrLog("windows", true, filepath.Join(t.TempDir(), "gbot.log")) {
		t.Fatal("marker=0 must count as already-redirected, want no re-exec")
	}
	if calls != 0 {
		t.Errorf("spawn hook called %d times with marker set, want 0", calls)
	}
}

func TestTryReexecForStderrLogSkipsTestBinary(t *testing.T) {
	// Start(DaemonMode:true) tests run on Windows hosts too; without this
	// guard the test binary re-execs itself (parent exits 0 mid-suite, a
	// detached child daemonizes under ~/.gbot). inTestBinary is true here.
	t.Setenv(stderrLoggedEnv, "")
	calls := 0
	previous := reexecSelfHook
	reexecSelfHook = func([]string, string) error {
		calls++
		return nil
	}
	t.Cleanup(func() { reexecSelfHook = previous })
	if tryReexecForStderrLog("windows", true, filepath.Join(t.TempDir(), "gbot.log")) {
		t.Fatal("re-exec fired inside a test binary, want the guard to block it")
	}
	if calls != 0 {
		t.Errorf("spawn hook called %d times in a test binary, want 0", calls)
	}
}

func TestTryReexecForStderrLogExitsAfterSpawn(t *testing.T) {
	t.Setenv(stderrLoggedEnv, "")
	var gotArgs []string
	var gotPath string
	withReexecHook(t, func(args []string, logPath string) error {
		gotArgs = args
		gotPath = logPath
		return nil
	})
	previousArgs := os.Args
	os.Args = []string{"/usr/bin/gbot", "-d", "--verbose"}
	t.Cleanup(func() { os.Args = previousArgs })

	logPath := filepath.Join(t.TempDir(), "gbot.log")
	if !tryReexecForStderrLog("windows", true, logPath) {
		t.Fatal("tryReexecForStderrLog = false, want true (the parent must exit)")
	}
	if len(gotArgs) != 2 || gotArgs[0] != "-d" || gotArgs[1] != "--verbose" {
		t.Errorf("spawn hook args = %v, want os.Args[1:] preserved", gotArgs)
	}
	if gotPath != logPath {
		t.Errorf("spawn hook logPath = %q, want %q", gotPath, logPath)
	}
}

func TestTryReexecForStderrLogFailedSpawnContinuesStartup(t *testing.T) {
	t.Setenv(stderrLoggedEnv, "")
	withReexecHook(t, func([]string, string) error { return errors.New("spawn failed") })
	if tryReexecForStderrLog("windows", true, filepath.Join(t.TempDir(), "gbot.log")) {
		t.Fatal("tryReexecForStderrLog = true after a failed spawn, want false (start unredirected)")
	}
}

// The exit lives behind the osExit seam because runtime.GOOS is a constant in
// a Linux test: without the seam the exit line is unreachable here, and
// deleting it would leave the parent daemonized next to its child — two
// processes holding a PID file and writing gbot.log — with no test red.

func TestMaybeReexecForStderrLogExitsOnceAfterSpawn(t *testing.T) {
	t.Setenv(stderrLoggedEnv, "")
	spawns := 0
	withReexecHook(t, func([]string, string) error {
		spawns++
		return nil
	})
	var codes []int
	onExit(t, func(code int) { codes = append(codes, code) })

	maybeReexecForStderrLog("windows", true, filepath.Join(t.TempDir(), "gbot.log"))

	if len(codes) != 1 || codes[0] != 0 {
		t.Errorf("osExit calls = %v, want exactly one call with code 0", codes)
	}
	if spawns != 1 {
		t.Errorf("spawn hook called %d times, want 1", spawns)
	}
}

func TestMaybeReexecForStderrLogFailedSpawnNeverExits(t *testing.T) {
	t.Setenv(stderrLoggedEnv, "")
	withReexecHook(t, func([]string, string) error { return errors.New("spawn failed") })
	exits := 0
	onExit(t, func(int) { exits++ })

	maybeReexecForStderrLog("windows", true, filepath.Join(t.TempDir(), "gbot.log"))

	if exits != 0 {
		t.Errorf("osExit called %d times after a failed spawn, want 0 (startup continues)", exits)
	}
}

func TestMaybeReexecForStderrLogSkipsNonWindowsDaemon(t *testing.T) {
	spawns := 0
	withReexecHook(t, func([]string, string) error {
		spawns++
		return nil
	})
	exits := 0
	onExit(t, func(int) { exits++ })

	maybeReexecForStderrLog("linux", true, filepath.Join(t.TempDir(), "gbot.log"))

	if spawns != 0 {
		t.Errorf("spawn hook called %d times for a linux daemon, want 0", spawns)
	}
	if exits != 0 {
		t.Errorf("osExit called %d times for a linux daemon, want 0", exits)
	}
}
