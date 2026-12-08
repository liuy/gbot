package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/liuy/gbot/pkg/cua"
	"github.com/liuy/gbot/pkg/cua/router"
)

// runCuaInstall is the `gbot cua install` one-shot, run by the NSIS
// installer once the program files are in place: opens the install log (a
// failure is never fatal — the run continues with a discarded log and a
// stderr line), wires the probe to the router's bare initialize + tools/list,
// and runs the install sequence.
// The exit code is the only channel NSIS reads — the windowsgui exe has no
// console, so stdout is visible only under redirection.
func runCuaInstall(out io.Writer) int {
	logw, err := cua.OpenInstallLog()
	if err != nil {
		slog.Warn("cua install: install.log unavailable", "error", err)
		fmt.Fprintln(os.Stderr, "cua install: install.log unavailable:", err)
		logw = discardedLog{}
	} else {
		defer logw.Close()
	}
	cua.ProbeDaemon = func(ctx context.Context, host string) cua.ProbeResult {
		r := router.Probe(ctx, cua.Desktop{Name: "probe", Host: host})
		return cua.ProbeResult{OK: r.OK, ServerVersion: r.ServerVersion, ToolCount: r.ToolCount, Err: r.Error}
	}
	return cua.RunInstall(out, logw)
}

// discardedLog adapts io.Discard to the WriteCloser the run closes.
type discardedLog struct{}

func (discardedLog) Write(p []byte) (int, error) { return len(p), nil }
func (discardedLog) Close() error                { return nil }
