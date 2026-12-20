package app

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/liuy/gbot/pkg/project"
)

// Grace window for a dying predecessor. The Android app stops the old daemon
// and respawns immediately; the old process needs a moment to release the PID
// file, and failing instantly left the phone without a daemon for minutes
// (the app's respawn backoff). Vars (not consts) so tests can shrink them.
var (
	pidWaitTotal = 10 * time.Second
	pidWaitStep  = 250 * time.Millisecond
)

// restartWaitEnv marks a Windows restart successor: its predecessor is mid-
// teardown (no tableflip handover on Windows), so both the PID guard and the
// final bind must wait instead of failing fast. Cleared on acquire so a
// later restart spawned by this daemon does not inherit the marker.
const restartWaitEnv = "GBOT_RESTART_WAIT"

// restartWaitMode reports the GBOT_RESTART_WAIT successor marker.
func restartWaitMode() bool { return os.Getenv(restartWaitEnv) != "" }

// Window for a Windows restart successor whose predecessor is mid-teardown.
// Var (not const) so tests can shrink it.
var restartWaitTotal = 15 * time.Second

// InstanceMeta is the instance metadata file's JSON payload (project.PIDFile
// path, upgraded from the legacy bare-pid format): the owning process id,
// the ws port it listens on, and whether it is a --here (cwd-scoped)
// instance. The CLI reads it to target the right instance and to reuse the
// port across `restart --here` without -p.
type InstanceMeta struct {
	PID  int  `json:"pid"`
	Port int  `json:"port"`
	Here bool `json:"here"`
}

// parseInstanceMeta parses the metadata file tolerantly: the JSON format, or
// the legacy bare-int pid (port unknown → 0, here false). Garbage reads as
// absent — pre-JSON callers (the lock guard, the CLI) must treat that as "no
// instance known", never as a hard failure.
func parseInstanceMeta(data []byte) (InstanceMeta, bool) {
	var meta InstanceMeta
	if err := json.Unmarshal(data, &meta); err == nil && meta.PID > 0 {
		return meta, true
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return InstanceMeta{}, false
	}
	return InstanceMeta{PID: pid}, true
}

// ReadInstanceMeta parses the instance metadata file at path tolerantly:
// missing, unreadable or garbage content all read as absent.
func ReadInstanceMeta(path string) (InstanceMeta, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return InstanceMeta{}, false
	}
	return parseInstanceMeta(data)
}

// wsPortNumber parses Options.WSPort for the metadata file. parseFlags
// digit-guards the value, but Options can also be built directly (tests),
// and an unparsable port records 0 (unknown) rather than failing the boot.
func wsPortNumber(port string) int {
	n, err := strconv.Atoi(port)
	if err != nil {
		return 0
	}
	return n
}

// acquirePID writes the current PID (plus the ws port and here-scope marker,
// so the CLI can target and restart the instance) to the project's PID file
// and returns a cleanup function that removes it. Returns an error if another
// live process already holds the PID file — unless skipLiveGuard is set: a
// tableflip upgraded child boots while its parent still holds the file (the
// parent overwrote nothing; the child takes ownership by overwriting it), so
// the liveness check is skipped there while the file still gets rewritten with
// the child's PID.
func acquirePID(projectDir string, port int, here bool, skipLiveGuard bool) (cleanup func(), err error) {
	if mkErr := os.MkdirAll(projectDir, 0755); mkErr != nil {
		return nil, fmt.Errorf("create project dir: %w", mkErr)
	}

	pidPath := project.PIDFile(projectDir)

	if !skipLiveGuard {
		if err := waitForPIDRelease(pidPath); err != nil {
			return nil, err
		}
	}

	// json.Marshal cannot fail on a plain int/bool struct — the only real
	// write failure mode is WriteFile's, handled below.
	meta := InstanceMeta{PID: os.Getpid(), Port: port, Here: here}
	data, _ := json.Marshal(meta)
	if writeErr := os.WriteFile(pidPath, append(data, '\n'), 0644); writeErr != nil {
		return nil, fmt.Errorf("write PID file: %w", writeErr)
	}

	// This process owns the lock now: drop the successor marker so a restart
	// IT later spawns does not wait out a predecessor that no longer exists.
	_ = os.Unsetenv(restartWaitEnv)

	cleanup = func() {
		_ = os.Remove(pidPath)
	}
	return cleanup, nil
}

// isProcessAlive checks whether a process with the given PID exists.
// Platform-specific: see pid_unix.go and pid_windows.go.
func isProcessAlive(pid int) bool {
	return isProcessAliveImpl(pid)
}

// IsProcessAlive is the exported liveness check for cmd/gbot lifecycle
// subcommands polling the daemon's PID file.
func IsProcessAlive(pid int) bool { return isProcessAlive(pid) }

// waitForPIDRelease blocks while the PID file names a live process, up to
// pidWaitTotal. A nil return means the file is gone, unparseable, or names a
// dead process — i.e. the lock is free. The error keeps the historical
// "already running" wording for a holder that outlives the window (a real
// second instance, as opposed to our own dying predecessor).
//
// The wait window is for the Android app's supervised respawn only: it stops
// the old daemon and respawns immediately, so the new process must wait out
// the dying predecessor (an instant failure once left the phone daemon-less
// for minutes). Every other start — a manual ./gbot against a live daemon —
// has no dying predecessor to wait for and fails fast instead. The same
// applies to a GBOT_RESTART_WAIT successor on Windows: its predecessor is
// mid-teardown by construction, and its window is restartWaitTotal.
func waitForPIDRelease(pidPath string) error {
	total := pidWaitTotal
	if restartWaitMode() {
		total = restartWaitTotal
	}
	wait := supervisedMode() || restartWaitMode()
	deadline := time.Now().Add(total)
	for {
		data, readErr := os.ReadFile(pidPath)
		if readErr != nil {
			return nil // no file: lock free
		}
		meta, ok := parseInstanceMeta(data)
		if !ok || !isProcessAlive(meta.PID) {
			return nil // stale or garbage: lock free
		}
		if !wait || !time.Now().Before(deadline) {
			return fmt.Errorf("another gbot instance is already running (PID %d)", meta.PID)
		}
		time.Sleep(pidWaitStep)
	}
}
