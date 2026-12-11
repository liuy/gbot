package app

import (
	"log/slog"
	"os"
	"os/exec"
	"testing"
)

// The windowsgui daemon has no console: the Go runtime's panic/fatal writer
// goes to a STDERR handle nobody holds, so every goroutine panic dies
// silently (2026-12-11 hunt: a cua type_text crash left no trace anywhere —
// not in gbot.log, not in WER). The runtime caches the STDERR handle at
// init, before main runs, so setting it in-process is too late. The fix is
// a self re-exec: the parent opens gbot.log in append mode and spawns
// itself with that file as the child's STDERR handle; the child's runtime
// then caches the file, and panic/fatal stacks land in gbot.log forever.
const stderrLoggedEnv = "GBOT_STDERR_LOGGED"

// shouldReexecForStderrLog decides whether this process must re-exec itself
// with stderr redirected into gbot.log. Any Windows daemon-mode start: a TUI
// or a Linux daemon has a real console. No tableflip-upgrade guard is needed
// because tableflip never runs on Windows (upgrade_windows.go: a marker found
// in a Windows environment is always stale), so guarding on it could only
// skip the fix for a daemon that inherited junk.
//
// The decision is goos+daemonMode alone, so a console-subsystem Windows build
// (the one test-windows.sh drives) hits it too, and its child loses stdout:
// the spawn hands over the stderr handle only, so the child's stdout goes to
// NUL. Accepted — everything the daemon reports goes through slog into
// gbot.log, and the panic stacks this exists for are the part that would
// otherwise vanish. The console build also loses Ctrl+C (the parent exits
// before signal.Notify): stop it with `gbot restart` or taskkill.
func shouldReexecForStderrLog(goos string, daemonMode bool, markerSet bool) bool {
	return goos == "windows" && daemonMode && !markerSet
}

// buildReexecCmd assembles the self re-exec: same exe, same args, the log
// file as the child's stderr, and the markers that keep the child from
// re-execing again (GBOT_STDERR_LOGGED) and make a fatal error print every
// goroutine (GOTRACEBACK=all). Not "system": that level adds an OS crash
// hook, and on Windows the hook is a WER dialog the daemon sits in forever —
// a live process holding the PID lock and the port is worse than the silent
// exit this whole file works around.
func buildReexecCmd(exe string, args []string, env []string, stderr *os.File) *exec.Cmd {
	cmd := exec.Command(exe, args...)
	cmd.Stderr = stderr
	cmd.Env = append(env, stderrLoggedEnv+"=1", "GOTRACEBACK=all")
	return cmd
}

// reexecSelfHook is the spawn seam. The real spawn is the windowsgui-only
// exec, which no Linux test can run; the seam keeps the decision wiring
// (env probe → spawn → exit-or-continue) under test.
var reexecSelfHook = reexecSelfWithStderrLog

// inTestBinary blocks the re-exec inside test binaries: several pkg/app
// tests call Start(DaemonMode:true), and on a Windows host the test binary
// would re-exec itself with its -test.* flags — the parent exits 0 mid-suite
// (false green) while a detached child runs a real daemon under ~/.gbot.
// Tests that exercise the wiring set this false around the seam.
var inTestBinary = testing.Testing()

// tryReexecForStderrLog re-execs the daemon with stderr appended to logPath.
// Returns true when the parent must exit (the child owns the daemon now);
// false when nothing was done and startup continues unredirected. Best
// effort: a failed spawn logs a warning and the daemon runs without the
// redirect rather than refusing to start.
func tryReexecForStderrLog(goos string, daemonMode bool, logPath string) bool {
	// Any non-empty marker value means "already the redirected child" — the
	// spawn appends its own =1 without filtering inherited entries, and Windows
	// resolves duplicate env keys to the first occurrence: an == "1" check
	// would let GBOT_STDERR_LOGGED=0 re-spawn forever.
	if inTestBinary || !shouldReexecForStderrLog(goos, daemonMode, os.Getenv(stderrLoggedEnv) != "") {
		return false
	}
	if err := reexecSelfHook(os.Args[1:], logPath); err != nil {
		// Best effort: a failed spawn keeps the daemon running unredirected
		// rather than refusing to start.
		slog.Warn("app: stderr re-exec failed, continuing unredirected", "error", err)
		return false
	}
	return true
}

// maybeReexecForStderrLog is the startup call: once the spawn succeeds the
// parent must die before any further startup side effect runs — the child
// owns the daemon, the PID file and the stderr handle. The exit goes through
// the osExit seam because runtime.GOOS is a constant under test: without the
// seam no Linux test reaches the exit, and deleting it would leave parent and
// child both daemonized (two PID-file writers) with nothing to catch it.
func maybeReexecForStderrLog(goos string, daemonMode bool, logPath string) {
	if tryReexecForStderrLog(goos, daemonMode, logPath) {
		osExit(0)
	}
}
