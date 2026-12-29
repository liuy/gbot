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
	// Attach the parent's console AFTER the shell-launch dispatch (that
	// helper needs a pristine process — attach must not perturb it) and
	// BEFORE printVersion (version output benefits from a console). Windows
	// only; it skips daemon-bound invocations — a daemon owning the
	// launcher's terminal would die when it closes.
	attachParentConsole()
	// Before app.ParseFlags: a bare gbot under an agent's bash has no tty
	// stdin, so noConsoleDaemon boots a daemon and tableflip takes the port
	// from the running GUI (12-04 incident). --version must stay a pure read.
	if printVersion(os.Args[1:], os.Stdout) {
		os.Exit(0)
	}
	// --help mirrors --version: a pure read that must answer in every
	// environment (no tty, no console) before any daemon or TUI boots.
	if printHelp(os.Args[1:], os.Stdout) {
		os.Exit(0)
	}
	// windowsgui swallows panics too — log before the default crash print.
	defer func() {
		if r := recover(); r != nil {
			slog.Error("startup panic", "panic", r, "stack", string(debug.Stack()))
			panic(r)
		}
	}()
	// parseFlags skips tokens it does not know, so a mistyped flag used to
	// boot the TUI as if nothing had been said (`gbot --hepl`). Fail loudly
	// instead; this runs before ParseFlags and sees the same argv.
	if flag, bad := app.UnknownFlag(os.Args[1:]); bad {
		fmt.Fprint(os.Stderr, unknownFlagMessage(flag))
		os.Exit(2)
	}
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

	// One-shot lifecycle subcommands: checked before app.Start() so no PID
	// file is created by the CLI itself. Routing + handlers: daemonctl.go.
	if code, handled := dispatchLifecycle(os.Args[1:], opts.WSPort); handled {
		os.Exit(code)
	}

	inst, err := app.Start(opts)
	if err != nil {
		// slog is file-directed by the time Start fails, so a plain stderr
		// print is the only thing a TUI user sees — e.g. the pid guard's
		// "another gbot instance is already running" on a held directory.
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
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
	// Windows: a windowsgui exe is never waited for by its launching shell,
	// which keeps readline-ing the shared console — keystrokes split between
	// the TUI and the shell (observed live; MS confirms it is by design).
	// Give the TUI a console of its own: the window lives exactly as long
	// as this process. Unix TUIs own their terminal by construction.
	ownConsoleImpl()
	if err := inst.RunTUI(); err != nil {
		inst.Cleanup()
		slog.Error("startup fatal", "error", err)
		os.Exit(1)
	}
}
