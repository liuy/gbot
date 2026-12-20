package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/liuy/gbot/pkg/app"
)

// statusPayload is the CLI-side decode of wui's adminStatePayload (that type
// is unexported in pkg/wui). The payload's pid is never printed: the PID
// FILE's value is the one this command reports.
type statusPayload struct {
	Busy  bool              `json:"busy"`
	Items []restartBusyItem `json:"items"`
	Pid   int               `json:"pid"`
}

// statusHTTPTimeout bounds the state probe; a daemon that ignores GETs
// must not hang `gbot status`. Var (not const) so tests can pin it.
var statusHTTPTimeout = 3 * time.Second

// runStatus probes the targeted instance's state in one line: the PID file
// decides running vs stopped (a dead-but-present file means the holder is
// gone), HTTP is enrichment on the running case. Unreachable HTTP is still
// exit 0 — the daemon is up, only its API is beyond reach. --all lists
// every live instance from the projects scan instead.
func runStatus(args []string, baseURL string, out io.Writer) int {
	if rejectSupervised(out) {
		return 1
	}
	scope, err := parseScopeArgs(args)
	if err != nil {
		_, _ = fmt.Fprintf(out, "Error: %v\n", err)
		return 1
	}
	if scope.all {
		return runStatusAll(baseURL, out)
	}
	projectDir, err := instanceProjectDir(scope.here)
	if err != nil {
		_, _ = fmt.Fprintf(out, "Error: %v\n", err)
		return 1
	}
	meta, ok := readInstanceMeta(projectDir)
	if !ok || !app.IsProcessAlive(meta.PID) {
		_, _ = fmt.Fprintln(out, "stopped")
		return 1
	}
	probeURL, addr := baseURL, strings.TrimPrefix(strings.TrimPrefix(baseURL, "https://"), "http://")
	if scope.here {
		// The here instance answers on its own port — the global baseURL
		// would probe (and report) the wrong instance.
		if meta.Port <= 0 {
			// Legacy bare-pid metadata: no port known, nothing to probe.
			_, _ = fmt.Fprintf(out, "running (PID %d)\n", meta.PID)
			return 0
		}
		addr = "127.0.0.1:" + strconv.Itoa(meta.Port)
		probeURL = "http://" + addr
	}
	client := &http.Client{Timeout: statusHTTPTimeout}
	resp, err := client.Get(probeURL + "/api/admin/restart")
	if err != nil {
		_, _ = fmt.Fprintf(out, "running (PID %d) · http unreachable\n", meta.PID)
		return 0
	}
	defer resp.Body.Close()
	var payload statusPayload
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		_, _ = fmt.Fprintf(out, "running (PID %d) · http unreachable\n", meta.PID)
		return 0
	}
	if payload.Busy {
		if len(payload.Items) == 0 {
			_, _ = fmt.Fprintf(out, "running (PID %d) · ws %s · busy\n", meta.PID, addr)
			return 0
		}
		lines := make([]string, len(payload.Items))
		for i, it := range payload.Items {
			lines[i] = busyItemLine(it)
		}
		_, _ = fmt.Fprintf(out, "running (PID %d) · ws %s · busy (%d active: %s)\n", meta.PID, addr, len(payload.Items), strings.Join(lines, "; "))
		return 0
	}
	_, _ = fmt.Fprintf(out, "running (PID %d) · ws %s · idle\n", meta.PID, addr)
	return 0
}

// runStatusAll lists every live instance from the projects scan, sorted by
// slug, one row per instance. Dead or unparseable entries are skipped; an
// empty scan is a valid listing, not an error.
func runStatusAll(baseURL string, out io.Writer) int {
	rows, err := scanLiveInstances()
	if err != nil {
		_, _ = fmt.Fprintf(out, "Error: %v\n", err)
		return 1
	}
	if len(rows) == 0 {
		_, _ = fmt.Fprintln(out, "no running instances")
		return 0
	}
	addr := strings.TrimPrefix(strings.TrimPrefix(baseURL, "https://"), "http://")
	for _, row := range rows {
		if row.Global {
			_, _ = fmt.Fprintf(out, "%s  PID %d  running  (global daemon · ws %s)\n", row.Slug, row.PID, addr)
			continue
		}
		_, _ = fmt.Fprintf(out, "%s  PID %d  running\n", row.Slug, row.PID)
	}
	return 0
}
