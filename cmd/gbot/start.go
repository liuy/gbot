package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/liuy/gbot/pkg/app"
)

var (
	startPollTotal = 10 * time.Second       // shrinkable: readiness window for the spawned daemon
	startPollStep  = 250 * time.Millisecond // shrinkable
	// Enrichment GET bound: a dead API must not stall the CLI on a boot
	// that already succeeded by the PID-file standard. Var (not const) so
	// tests can pin the magnitude.
	startHTTPTimeout = 2 * time.Second
)

// startPollPause is the poll loop's pacing seam: tests assert the loop
// actually sleeps between polls (a hot spin would be invisible to every
// outcome-level assertion).
var startPollPause = time.Sleep

// spawnDetachedHook is the spawn seam (pattern: reexecSelfHook): the real
// detached spawn is platform syscall edge, tests swap the hook.
var spawnDetachedHook = spawnDetached

// osExecutable is the exe-resolution seam: os.Executable has no portable
// failure trigger for tests.
var osExecutable = os.Executable

// successorArgs rewrites the `start` subcommand token into `--daemon`, so
// the spawned child boots the daemon path. Order-independent — exact token
// match only, and `-p start` cannot occur (isPortNumber guards parseFlags).
func successorArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == "start" {
			out[i] = "--daemon"
		} else {
			out[i] = a
		}
	}
	return out
}

// runStart spawns the daemon detached and polls for readiness: the PID file
// appearing with a live PID is success (it lands at the very top of boot,
// long before the wui listener opens — requiring HTTP would false-fail slow
// boots); one best-effort GET then appends the ws addr as enrichment.
func runStart(args []string, baseURL string, out io.Writer) int {
	if rejectSupervised(out) {
		return 1
	}
	scope, err := parseScopeArgs(args)
	if err != nil {
		_, _ = fmt.Fprintf(out, "Error: %v\n", err)
		return 1
	}
	if scope.all {
		_, _ = fmt.Fprintln(out, "Error: --all is not supported for start")
		return 1
	}
	projectDir, err := instanceProjectDir(scope.here)
	if err != nil {
		_, _ = fmt.Fprintf(out, "Error: %v\n", err)
		return 1
	}
	if meta, ok := readInstanceMeta(projectDir); ok && app.IsProcessAlive(meta.PID) && startGateAlive(scope.here, meta.Port, baseURL) {
		_, _ = fmt.Fprintf(out, "already running (PID %d)\n", meta.PID)
		return 0
	}
	exe, err := osExecutable()
	if err != nil {
		_, _ = fmt.Fprintf(out, "Error: %v\n", err)
		return 1
	}
	if err := spawnDetachedHook(exe, successorArgs(args), os.Environ()); err != nil {
		_, _ = fmt.Fprintf(out, "failed to spawn daemon: %v\n", err)
		return 1
	}
	if pollInstanceReady(projectDir, scope.here, baseURL, out) {
		return 0
	}
	return 1
}

// pollInstanceReady waits out the readiness window for projectDir's metadata
// file to name a live process, then reports the started line. False = the
// window ran out; the start-failed line is printed here because only it
// knows the project dir for the log path.
func pollInstanceReady(projectDir string, here bool, baseURL string, out io.Writer) bool {
	deadline := time.Now().Add(startPollTotal)
	for {
		meta, ok := readInstanceMeta(projectDir)
		if ok && app.IsProcessAlive(meta.PID) {
			printStarted(here, meta, baseURL, out)
			return true
		}
		if !time.Now().Before(deadline) {
			_, _ = fmt.Fprintf(out, "start failed: daemon not ready after %v; see %s\n", startPollTotal, filepath.Join(projectDir, "gbot.log"))
			return false
		}
		startPollPause(startPollStep)
	}
}

// startGateAlive arbitrates the already-running gate's HTTP half. The global
// path probes baseURL (the GBOT_WS_ADDR override may point anywhere); a
// --here instance answers on its metadata port — the global daemon's port is
// meaningless there.
func startGateAlive(here bool, port int, baseURL string) bool {
	if !here {
		return daemonHTTPAlive(baseURL)
	}
	if port <= 0 {
		return false
	}
	return daemonHTTPAlive("http://127.0.0.1:" + strconv.Itoa(port))
}

// printStarted reports the readiness outcome. The enrichment GET stays
// best-effort: a PID file without a reachable API is a successful boot by
// the PID-file standard, only without the ws suffix. A --here instance's
// addr comes from its metadata port (0 = legacy file, no addr known).
func printStarted(here bool, meta app.InstanceMeta, baseURL string, out io.Writer) {
	if here {
		if meta.Port > 0 {
			addr := "127.0.0.1:" + strconv.Itoa(meta.Port)
			client := &http.Client{Timeout: startHTTPTimeout}
			if resp, err := client.Get("http://" + addr + "/api/admin/restart"); err == nil {
				_ = resp.Body.Close()
				_, _ = fmt.Fprintf(out, "started (PID %d, ws %s)\n", meta.PID, addr)
				return
			}
		}
		_, _ = fmt.Fprintf(out, "started (PID %d)\n", meta.PID)
		return
	}
	addr := strings.TrimPrefix(strings.TrimPrefix(baseURL, "https://"), "http://")
	client := &http.Client{Timeout: startHTTPTimeout}
	if resp, err := client.Get(baseURL + "/api/admin/restart"); err == nil {
		_ = resp.Body.Close()
		_, _ = fmt.Fprintf(out, "started (PID %d, ws %s)\n", meta.PID, addr)
	} else {
		_, _ = fmt.Fprintf(out, "started (PID %d)\n", meta.PID)
	}
}

// daemonHTTPAlive arbitrates the live-PID check: on Windows a dead process's
// object stays "alive" while anything (conhost, the spawning shell) holds a
// handle to it, so IsProcessAlive alone false-positives on a dying daemon —
// observed live: `gbot stop && gbot start` read "already running" from the
// corpse and never spawned a successor. A daemon that cannot answer HTTP is
// dying or wedged either way; the successor's PID guard and bind retry
// handle both.
func daemonHTTPAlive(baseURL string) bool {
	client := &http.Client{Timeout: startHTTPTimeout}
	resp, err := client.Get(baseURL + "/api/admin/restart")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return true
}
