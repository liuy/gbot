package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/liuy/gbot/pkg/app"
)

// restartBaseURL resolves the daemon endpoint: GBOT_WS_ADDR (the daemon's
// own override) wins, else 127.0.0.1:<port>.
func restartBaseURL(port string) string {
	if addr := os.Getenv("GBOT_WS_ADDR"); addr != "" {
		if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
			return addr
		}
		return "http://" + addr
	}
	return "http://127.0.0.1:" + port
}

type restartBusyItem struct {
	Kind     string `json:"kind"`
	Engine   string `json:"engine"`
	EngineID string `json:"engineId"`
	Session  string `json:"session"`
	Detail   string `json:"detail"`
}

// runRestart restarts the targeted instance. Global (no scope flag) POSTs
// /api/admin/restart for the tableflip self-upgrade. --here is
// CLI-orchestrated — stop the cwd instance, then spawn its successor:
// without -p the successor REUSES the metadata port (captured before the
// stop, because the dying daemon removes the file), -p overrides it.
// Exit codes: 0 = upgrading/started, 2 = busy (409), 1 = unreachable/other.
func runRestart(args []string, baseURL string, out io.Writer) int {
	scope, err := parseScopeArgs(args)
	if err != nil {
		_, _ = fmt.Fprintf(out, "Error: %v\n", err)
		return 1
	}
	if scope.all {
		_, _ = fmt.Fprintln(out, "Error: --all is not supported for restart")
		return 1
	}
	if !scope.here {
		return postRestart(baseURL, out)
	}
	return restartHere(scope, out)
}

// postRestart is the global daemon's HTTP self-upgrade path.
func postRestart(baseURL string, out io.Writer) int {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(baseURL+"/api/admin/restart", "application/json", nil)
	if err != nil {
		_, _ = fmt.Fprintf(out, "cannot reach gbot daemon at %s: %v\n", baseURL, err)
		return 1
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusAccepted:
		_, _ = fmt.Fprintln(out, "Upgrading: gbot is restarting into the new binary; the web UI reconnects automatically.")
		return 0
	case http.StatusConflict:
		var body struct {
			Items []restartBusyItem `json:"items"`
		}
		if derr := json.NewDecoder(resp.Body).Decode(&body); derr != nil {
			_, _ = fmt.Fprintf(out, "unexpected 409 body: %v\n", derr)
			return 1
		}
		_, _ = fmt.Fprintf(out, "Restart deferred — %d active:\n", len(body.Items))
		for _, it := range body.Items {
			_, _ = fmt.Fprintf(out, "- %s\n", busyItemLine(it))
		}
		return 2
	case http.StatusNotImplemented:
		// Prefer the server's refusal sentence (TUI gate, future codes);
		// fall back to the platform default only when the body is mute.
		var body struct {
			Error string `json:"error"`
		}
		msg := "restart not supported on this platform"
		if derr := json.NewDecoder(resp.Body).Decode(&body); derr == nil && body.Error != "" {
			msg = body.Error
		}
		_, _ = fmt.Fprintln(out, msg)
		return 1
	default:
		_, _ = fmt.Fprintf(out, "unexpected status %d\n", resp.StatusCode)
		return 1
	}
}

// restartHere stops the cwd instance (when live) and spawns its successor in
// place: the metadata port is captured first — the dying daemon removes the
// file in its cleanup — and a stale (dead-instance) file's port still counts,
// so restart --here without -p keeps the instance's original port.
func restartHere(scope lifecycleScope, out io.Writer) int {
	projectDir, err := cwdProjectDir()
	if err != nil {
		_, _ = fmt.Fprintf(out, "Error: %v\n", err)
		return 1
	}
	meta, ok := readInstanceMeta(projectDir)
	if ok && app.IsProcessAlive(meta.PID) {
		if !stopInstance(instanceURL(meta.Port), meta.PID, runtime.GOOS) {
			_, _ = fmt.Fprintf(out, "failed to stop daemon (PID %d)\n", meta.PID)
			return 1
		}
	}
	spawnArgs := []string{"--daemon", "--here"}
	port := scope.port
	if port == "" && meta.Port > 0 {
		port = strconv.Itoa(meta.Port)
	}
	if port != "" {
		spawnArgs = append(spawnArgs, "-p", port)
	}
	exe, err := osExecutable()
	if err != nil {
		_, _ = fmt.Fprintf(out, "Error: %v\n", err)
		return 1
	}
	if err := spawnDetachedHook(exe, spawnArgs, os.Environ()); err != nil {
		_, _ = fmt.Fprintf(out, "failed to spawn daemon: %v\n", err)
		return 1
	}
	if pollInstanceReady(projectDir, true, "", out) {
		return 0
	}
	return 1
}
