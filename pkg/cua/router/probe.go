package router

import (
	"context"
	"time"

	"github.com/liuy/gbot/pkg/cua"
)

// probe.go is the install probe's connection test: bare initialize +
// tools/list. Never dials into the call path's connection pool — a probe
// shares nothing with it. The machine's own desktop probes in-process
// (instant and always consistent with what callers get); every other host
// under ConnectTimeout.

// ProbeResult is one connection test outcome.
type ProbeResult struct {
	OK            bool   `json:"ok"`
	LatencyMs     int64  `json:"latencyMs"`
	ServerVersion string `json:"serverVersion,omitempty"`
	ToolCount     int    `json:"toolCount,omitempty"`
	Error         string `json:"error,omitempty"`
}

// Probe tests one desktop connection: initialize + tools/list.
func Probe(ctx context.Context, d cua.Desktop) ProbeResult {
	start := time.Now()
	session, closer, version, err := dialDesktop(ctx, d, nil, defaultConnectTimeout)
	if err != nil {
		return ProbeResult{OK: false, Error: err.Error()}
	}
	defer closer.CloseIdleConnections()
	defer func() {
		_ = session.Close()
	}()
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		return ProbeResult{OK: false, LatencyMs: time.Since(start).Milliseconds(), Error: err.Error()}
	}
	return ProbeResult{
		OK:            true,
		LatencyMs:     time.Since(start).Milliseconds(),
		ServerVersion: version,
		ToolCount:     len(tools.Tools),
	}
}
