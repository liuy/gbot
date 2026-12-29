package app

import (
	"os"
	"runtime"
	"strings"

	"golang.org/x/term"
)

func ParseFlags(args []string) Options {
	return parseFlags(runtime.GOOS, os.Stdin, args)
}

// parseFlags takes the platform and stdin so the no-console default is
// testable off-Windows.
func parseFlags(goos string, stdin *os.File, args []string) Options {
	var opts Options
	opts.WSPort = "8765"
	// Android has no terminal; force the headless path so the WUI HTTP+WS server
	// mounts and the Java WebView has something to load. A windowsgui Windows
	// build has none either, however it is launched (see noConsoleDaemon).
	if goos == "android" || noConsoleDaemon(goos, stdin) {
		opts.DaemonMode = true
		opts.NoTUI = true
	}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-d", "--daemon":
			// Global isolated daemon: no TUI, chdir to ~/.gbot/daemon.
			opts.DaemonMode = true
			opts.NoTUI = true
		case "-v", "--verbose":
			opts.Verbose = true
		case "--here":
			// --here instance: skip the global daemon's ~/.gbot/daemon chdir
			// so the project dir stays the cwd's. DaemonMode/NoTUI still come
			// from -d/-p — the CLI's spawn always composes --daemon --here.
			opts.HereDaemon = true
		case "-p", "--port":
			// Any explicit port flag = serve wui, no TUI. Bare -p keeps
			// the default port — the presence is the intent signal, so
			// `-p 8765` counts the same as `-p 1234`.
			opts.NoTUI = true
			// Consume the next token as the port ONLY if it is a port:
			// `-p -v` must stay verbose-and-default-port, and
			// `-p restart` (subcommand typo) must not become a listen
			// address of ":restart".
			if i+1 < len(args) && IsPortNumber(args[i+1]) {
				opts.WSPort = args[i+1]
				i++
			}
		}
	}
	if !opts.Verbose && os.Getenv("GBOT_VERBOSE") != "" {
		opts.Verbose = true
	}
	return opts
}

// knownFlags is every token the CLI accepts as a flag: parseFlags' own
// cases, the lifecycle scope flags parseScopeArgs reads out of the same argv
// (--all never reaches parseFlags but `gbot status --all` does reach this
// scan), and the pure reads main intercepts before parsing (--version,
// --help/-h). Keep in sync when adding a flag to either consumer.
var knownFlags = map[string]bool{
	"-d": true, "--daemon": true,
	"-v": true, "--verbose": true,
	"--here": true, "--all": true,
	"-p": true, "--port": true,
	"--version": true, "-h": true, "--help": true,
}

// UnknownFlag reports the first dash-prefixed token no gbot flag accepts.
// main consults it before ParseFlags so a mistyped flag fails loudly instead
// of vanishing into parseFlags' silent default (which booted the TUI as if
// nothing had been said). No consumption walk for -p's value is needed: the
// value must be all digits (IsPortNumber), so it can never be dash-prefixed,
// and subcommand/positional tokens carry no dash either. Internal helper
// flags need no entry here — the shell-launch helper is dispatched before
// this scan and never parses argv as flags.
func UnknownFlag(args []string) (string, bool) {
	for _, a := range args {
		if strings.HasPrefix(a, "-") && !knownFlags[a] {
			return a, true
		}
	}
	return "", false
}

// noConsoleDaemon reports whether a TUI has no console to run in: the
// windowsgui installer build never gets one, even from cmd or wt.exe (a GUI
// process does not attach to its parent's console), and the TUI would die
// opening CONIN$ with no window and no message — so this is the -d path
// instead. A console-subsystem build run from cmd keeps the TUI default.
func noConsoleDaemon(goos string, stdin *os.File) bool {
	return goos == "windows" && !term.IsTerminal(int(stdin.Fd()))
}

// IsPortNumber guards the -p consumer: only digits are a port, so a flag
// (`-p -v`) or a subcommand typo (`-p restart`) leaves the default in place
// instead of becoming the listen address ":"+token.
func IsPortNumber(s string) bool {
	return s != "" && strings.TrimLeft(s, "0123456789") == ""
}
