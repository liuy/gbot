package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/liuy/gbot/pkg/app"
	"github.com/liuy/gbot/pkg/project"
)

// daemonProjectDir resolves the daemon's project dir: the slugged
// ~/.gbot/projects/<slug-of-~/.gbot/daemon>/ the daemon itself chdir's into —
// NOT ~/.gbot/daemon. Same pattern as main.go's wechat-login block.
func daemonProjectDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return project.Dir(filepath.Join(home, ".gbot", "daemon")), nil
}

// cwdProjectDir resolves the CURRENT directory's project dir — the --here
// scope's instance lives there (the here-daemon skips the ~/.gbot/daemon
// chdir and derives its project dir from its cwd).
func cwdProjectDir() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return project.Dir(wd), nil
}

// instanceProjectDir resolves the targeted instance's project dir: --here
// targets the cwd's, the default (no scope flag) the global daemon's.
func instanceProjectDir(here bool) (string, error) {
	if here {
		return cwdProjectDir()
	}
	return daemonProjectDir()
}

// readInstanceMeta parses an instance metadata file tolerantly: missing,
// unreadable or garbage content all read as "no instance known". The format
// is the JSON upgrade of the legacy bare-pid file — app.ReadInstanceMeta
// single-sources the parse (JSON, legacy bare-int, garbage).
func readInstanceMeta(projectDir string) (app.InstanceMeta, bool) {
	return app.ReadInstanceMeta(project.PIDFile(projectDir))
}

// rejectSupervised reports (and announces) that the Android app owns the
// daemon lifecycle: all CLI lifecycle subcommands must defer to it.
func rejectSupervised(out io.Writer) bool {
	if app.SupervisedMode() {
		_, _ = fmt.Fprintln(out, "daemon lifecycle is managed by the Android app")
		return true
	}
	return false
}

// busyItemLine renders one restartBusyItem — the exact formats of restart.go's
// 409 branches, minus the "- " list prefix, so stop/status can reuse them.
func busyItemLine(it restartBusyItem) string {
	if it.Kind == "job" {
		return fmt.Sprintf("[job] %s: %s", it.Engine, it.Detail)
	}
	if it.Session != "" {
		return fmt.Sprintf("[%s] %s (%s): %s", it.Kind, it.Engine, it.Session, it.Detail)
	}
	return fmt.Sprintf("[%s] %s: %s", it.Kind, it.Engine, it.Detail)
}

// lifecycleScope is the --here/--all/-p selection parsed out of a lifecycle
// invocation. --here and --all are mutually exclusive (error, exit 1); -p is
// the port override for start/restart --here.
type lifecycleScope struct {
	here bool
	all  bool
	port string
}

// parseScopeArgs extracts --here/--all/-p from the FULL invocation args (not
// a stripped tail, so flag-first forms like `--here start` scope correctly).
// Non-flag tokens are ignored — parseFlags owns them. -p consumes the next
// token only when it is a port number (`-p restart` stays a typo, not a
// listen address), matching parseFlags' guard.
func parseScopeArgs(args []string) (lifecycleScope, error) {
	var sc lifecycleScope
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--here":
			sc.here = true
		case "--all":
			sc.all = true
		case "-p", "--port":
			if i+1 < len(args) && app.IsPortNumber(args[i+1]) {
				sc.port = args[i+1]
				i++
			}
		}
	}
	if sc.here && sc.all {
		return sc, errors.New("--here and --all are mutually exclusive")
	}
	return sc, nil
}

// instanceScan is one live instance found by the --all scan.
type instanceScan struct {
	Slug string
	PID  int
	Port int
	// Global marks the global daemon's own slug — status --all annotates it
	// with the ws addr so it is distinguishable from cwd instances.
	Global bool
}

// scanLiveInstances globs ~/.gbot/projects/*/gbot.pid and returns every entry
// whose metadata names a live process, sorted by slug. Tolerant per-entry:
// a legacy bare-int or garbage file with a dead/absent pid is skipped, never
// a scan failure.
func scanLiveInstances() ([]instanceScan, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	root := filepath.Join(home, ".gbot", "projects")
	pidName := filepath.Base(project.PIDFile(""))
	matches, err := filepath.Glob(filepath.Join(root, "*", pidName))
	if err != nil {
		return nil, err
	}
	daemonSlug := ""
	if dir, err := daemonProjectDir(); err == nil {
		daemonSlug = filepath.Base(dir)
	}
	var live []instanceScan
	for _, pidPath := range matches {
		meta, ok := app.ReadInstanceMeta(pidPath)
		if !ok || !app.IsProcessAlive(meta.PID) {
			continue
		}
		slug := filepath.Base(filepath.Dir(pidPath))
		live = append(live, instanceScan{Slug: slug, PID: meta.PID, Port: meta.Port, Global: slug == daemonSlug})
	}
	sort.Slice(live, func(i, j int) bool { return live[i].Slug < live[j].Slug })
	return live, nil
}

// dispatchLifecycle routes the one-shot lifecycle subcommands (restart,
// start, stop, status), each before app.Start() so no PID file is created
// by the CLI itself. Returns (exitCode, true) when the invocation carries a
// lifecycle token, (0, false) to fall through to the daemon/TUI boot.
func dispatchLifecycle(args []string, wsPort string) (int, bool) {
	// Route on the first POSITIONAL argument: leading flags belong to
	// ParseFlags (`-p 9000 start` must route, not fall through), and a
	// subcommand token anywhere else must not match (`gbot stop 77 gbot
	// start` — a mistyped && — once matched "start" via Contains and ran
	// runStart ahead of runStop, printing "already running" and never
	// stopping the daemon).
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		if (args[i] == "-p" || args[i] == "--port") && i+1 < len(args) && app.IsPortNumber(args[i+1]) {
			i++ // the port token was consumed by the flag
		}
		i++
	}
	if i >= len(args) {
		return 0, false
	}
	rest := args[i:]
	switch rest[0] {
	case "restart":
		// The Android app owns the daemon lifecycle: a supervised invocation
		// defers to it.
		if rejectSupervised(os.Stdout) {
			return 1, true
		}
		return runRestart(args, restartBaseURL(wsPort), os.Stdout), true
	case "start":
		return runStart(args, restartBaseURL(wsPort), os.Stdout), true
	case "stop":
		return runStop(args, restartBaseURL(wsPort), os.Stdout, runtime.GOOS), true
	case "status":
		return runStatus(args, restartBaseURL(wsPort), os.Stdout), true
	}
	return 0, false
}
