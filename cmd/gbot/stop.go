package main

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/liuy/gbot/pkg/app"
)

var (
	stopPollTotal = 10 * time.Second       // shrinkable: release window for each stop stage
	stopPollStep  = 250 * time.Millisecond // shrinkable
)

// signalDaemon is the kill seam (pattern: reexecSelfHook): stop_test.go
// reassigns it to a no-op so the ladder's timing is testable without real
// signals.
var signalDaemon = platformSignalDaemon

// taskkillDaemon is the windows hard-stop seam (pattern: signalDaemon): the
// windows path has no signal ladder, so a daemon that ignores the shutdown
// endpoint can only be killed by taskkill — and the seam lets linux tests
// drive that path.
var taskkillDaemon = platformTaskkillDaemon

// stopHTTPTimeout bounds the shutdown POST; an old daemon's mute endpoint
// must not hang `gbot stop` before the ladder. Var (not const) so tests can
// pin it.
var stopHTTPTimeout = 10 * time.Second

// postShutdown asks the daemon to exit itself. nil error ⇔ 202: any
// transport error or other status is "unreachable", which also covers an
// old daemon's 404 for this endpoint.
func postShutdown(baseURL string) error {
	client := &http.Client{Timeout: stopHTTPTimeout}
	resp, err := client.Post(baseURL+"/api/admin/shutdown", "application/json", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return nil
}

// waitReleased polls until the daemon PROCESS is dead — not until the PID
// file disappears. pidCleanup removes the file before osExit, so "file gone"
// completes while the process is still holding its last descriptors: a
// `gbot stop && gbot start` chain then reads "already running" from the dying
// holder and never spawns a successor, leaving no daemon at all (observed
// live on the win11 guest). The process itself is the only honest signal.
func waitReleased(pid int) bool {
	deadline := time.Now().Add(stopPollTotal)
	for {
		if !app.IsProcessAlive(pid) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(stopPollStep)
	}
}

// stopLadder is the unix fallback ("stop means stop"): TERM, then KILL, each
// followed by its own release poll. It also runs after an
// acknowledged-but-unreleased 202 — HTTP was answered but the lock never
// let go. Returns 0 only when the daemon actually released.
func stopLadder(pid int) bool {
	_ = signalDaemon(pid, false)
	if waitReleased(pid) {
		return true
	}
	_ = signalDaemon(pid, true)
	return waitReleased(pid)
}

// taskkillRelease is the windows hard-stop rescue: force-kill, then wait for
// the process to actually release. False = taskkill errored or the process
// survived it.
func taskkillRelease(pid int) bool {
	if err := taskkillDaemon(pid); err != nil {
		return false
	}
	return waitReleased(pid)
}

// instanceURL targets an instance's own shutdown endpoint via its metadata
// port. "" when the metadata predates the port (legacy bare-int file): no
// endpoint is known, and the caller must go straight to the fallback chain —
// posting to the global baseURL would stop the WRONG instance.
func instanceURL(port int) string {
	if port <= 0 {
		return ""
	}
	return "http://127.0.0.1:" + strconv.Itoa(port)
}

// stopInstance is the per-pid stop chain for the --all listing: the shutdown
// endpoint when the instance's port is known, then the platform fallback —
// unix signal ladder, windows taskkill.
func stopInstance(targetURL string, pid int, goos string) bool {
	if targetURL != "" {
		if err := postShutdown(targetURL); err == nil && waitReleased(pid) {
			return true
		}
	}
	if goos == "windows" {
		return taskkillRelease(pid)
	}
	return stopLadder(pid)
}

// runStop stops the targeted instance: shutdown endpoint first, unix signal
// ladder / windows taskkill as the fallback. Windows has no signals — the
// taskkill rescue is its only hard stop.
func runStop(args []string, baseURL string, out io.Writer, goos string) int {
	if rejectSupervised(out) {
		return 1
	}
	scope, err := parseScopeArgs(args)
	if err != nil {
		_, _ = fmt.Fprintf(out, "Error: %v\n", err)
		return 1
	}
	if scope.all {
		return runStopAll(out, goos)
	}
	projectDir, err := instanceProjectDir(scope.here)
	if err != nil {
		_, _ = fmt.Fprintf(out, "Error: %v\n", err)
		return 1
	}
	meta, ok := readInstanceMeta(projectDir)
	if !ok || !app.IsProcessAlive(meta.PID) {
		_, _ = fmt.Fprintln(out, "not running")
		return 0
	}
	pid := meta.PID
	targetURL := baseURL
	if scope.here {
		// The here instance answers on its own port — a shutdown POST to the
		// global baseURL would stop the wrong instance.
		targetURL = instanceURL(meta.Port)
	}
	if targetURL == "" {
		// Legacy bare-pid metadata: no endpoint known, straight to the
		// platform fallback.
		if goos == "windows" {
			return reportStopped(projectDir, pid, out, taskkillRelease(pid))
		}
		return reportStopped(projectDir, pid, out, stopLadder(pid))
	}
	if err := postShutdown(targetURL); err != nil {
		if goos == "windows" {
			if taskkillRelease(pid) {
				_, _ = fmt.Fprintf(out, "stopped (was PID %d)\n", pid)
				return 0
			}
			_, _ = fmt.Fprintf(out, "cannot reach daemon (PID %d): %v\n", pid, err)
			return 1
		}
		return reportStopped(projectDir, pid, out, stopLadder(pid))
	}
	if !waitReleased(pid) {
		if goos == "windows" {
			if taskkillRelease(pid) {
				_, _ = fmt.Fprintf(out, "stopped (was PID %d)\n", pid)
				return 0
			}
			_, _ = fmt.Fprintf(out, "stop timed out: daemon (PID %d) still running\n", pid)
			return 1
		}
		return reportStopped(projectDir, pid, out, stopLadder(pid))
	}
	_, _ = fmt.Fprintf(out, "stopped (was PID %d)\n", pid)
	return 0
}

// runStopAll stops every live instance from the --all scan, one line per
// instance. Exit 0 only when every instance released.
func runStopAll(out io.Writer, goos string) int {
	rows, err := scanLiveInstances()
	if err != nil {
		_, _ = fmt.Fprintf(out, "Error: %v\n", err)
		return 1
	}
	if len(rows) == 0 {
		_, _ = fmt.Fprintln(out, "no running instances")
		return 0
	}
	exit := 0
	for _, row := range rows {
		if stopInstance(instanceURL(row.Port), row.PID, goos) {
			_, _ = fmt.Fprintf(out, "stopped (was PID %d) [%s]\n", row.PID, row.Slug)
			continue
		}
		_, _ = fmt.Fprintf(out, "failed: daemon (PID %d) still running [%s]\n", row.PID, row.Slug)
		exit = 1
	}
	return exit
}

// reportStopped prints the shared outcome lines for the fallback paths.
func reportStopped(projectDir string, pid int, out io.Writer, released bool) int {
	if released {
		_, _ = fmt.Fprintf(out, "stopped (was PID %d)\n", pid)
		return 0
	}
	_, _ = fmt.Fprintf(out, "failed to stop daemon (PID %d)\n", pid)
	return 1
}
