// Package main is the CLI entrypoint for gbot.
//
// Source reference: main.tsx
// Bootstraps config, LLM provider, tools, engine, and launches the TUI.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"time"

	"github.com/liuy/gbot/pkg/app"
	"github.com/liuy/gbot/pkg/config"
	"github.com/liuy/gbot/pkg/connector/wechat"
	"github.com/liuy/gbot/pkg/cua/engine/launch"
	"github.com/liuy/gbot/pkg/project"
)

// Android's time.initLocal() is a stub that hardcodes time.Local to UTC and
// ignores $TZ (golang/go#20455). When the host passes an explicit TZ (the
// Android app does, from TimeZone.getDefault()), set time.Local from it. On
// other platforms the standard initLocal already handles this and TZ is
// typically unset, so this is a no-op there.
func init() {
	if tz := os.Getenv("TZ"); tz != "" && tz != "UTC" {
		if loc, err := time.LoadLocation(tz); err == nil {
			time.Local = loc
		}
	}
}

func main() {
	// The shell-launch self-helper (--cua-shell-launch) must be dispatched
	// before any daemon init: its whole point is a pristine fresh process
	// (pkg/cua/engine/launch/shell.go). No-op off Windows.
	if code, ok := launch.RunShellLaunchHelper(); ok {
		os.Exit(code)
	}
	// Before app.ParseFlags: a bare gbot under an agent's bash has no tty
	// stdin, so noConsoleDaemon boots a daemon and tableflip takes the port
	// from the running GUI (12-04 incident). --version must stay a pure read.
	if printVersion(os.Args[1:], os.Stdout) {
		os.Exit(0)
	}
	// `gbot cua install` one-shot (D11): per-user, admin-free install of the
	// daemon autostart. Bounds-checked so a bare "cua" (or "cua" last) never
	// panics the index read; ParseFlags ignores the tokens otherwise.
	cuaIdx := slices.IndexFunc(os.Args[1:], func(a string) bool { return a == "cua" })
	cuaOk := cuaIdx >= 0 && cuaIdx+1 < len(os.Args[1:]) && os.Args[1:][cuaIdx+1] == "install"
	if cuaOk {
		os.Exit(runCuaInstall(os.Stdout))
	}
	// windowsgui swallows panics too — log before the default crash print.
	defer func() {
		if r := recover(); r != nil {
			slog.Error("startup panic", "panic", r, "stack", string(debug.Stack()))
			panic(r)
		}
	}()
	opts := app.ParseFlags(os.Args[1:])

	// WeChat login subcommand: `gbot wechat login` or `gbot -d wechat login`.
	// Checked before app.Start() so the PID guard does not create a PID
	// file for this one-shot command.
	loginIdx := slices.IndexFunc(os.Args[1:], func(a string) bool { return a == "wechat" })
	loginOk := loginIdx >= 0 && loginIdx+1 < len(os.Args[1:]) && os.Args[1:][loginIdx+1] == "login"
	if loginOk {
		home, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		workingDir, _ := os.Getwd()
		projectDir := project.Dir(workingDir)
		if opts.DaemonMode {
			// No MkdirAll here: wechat.SaveState creates the daemon dir on demand.
			daemonDir := filepath.Join(home, ".gbot", "daemon")
			projectDir = project.Dir(daemonDir)
		}

		cfg, err := config.Load()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error loading config: %v\n", err)
			os.Exit(1)
		}
		client := cfg.ProxyHTTPClient()
		accountID, err := wechat.Login(context.Background(), client, projectDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "WeChat login failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("WeChat login successful. Account: %s\n", accountID)
		os.Exit(0)
	}

	// `gbot restart` subcommand: POST the admin restart endpoint. Checked
	// before app.Start() so no PID file is created for this one-shot
	// command. ParseFlags ignores the bare "restart" token, so -p works
	// before or after it.
	if slices.IndexFunc(os.Args[1:], func(a string) bool { return a == "restart" }) >= 0 {
		os.Exit(runRestart(restartBaseURL(opts.WSPort), os.Stdout))
	}

	inst, err := app.Start(opts)
	if err != nil {
		slog.Error("startup fatal", "error", err)
		os.Exit(1)
	}
	defer inst.Cleanup()

	if opts.NoTUI {
		// WS server is already started inside app.Start(). runDaemon waits
		// for a signal (non-Windows) or shows a wails window (Windows).
		runDaemon(inst, opts.WSPort)
		return
	}

	if err := inst.RunTUI(); err != nil {
		inst.Cleanup()
		slog.Error("startup fatal", "error", err)
		os.Exit(1)
	}
}
