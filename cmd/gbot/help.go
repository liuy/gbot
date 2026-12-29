package main

import (
	"fmt"
	"io"
	"slices"
)

// isHelpRequest reports whether args carry the exact `--help` or `-h` token.
// Exact spellings only, mirroring isVersionRequest: `-v` is --verbose here,
// and a bare `help` word would be a subcommand alias, which is out of scope.
func isHelpRequest(args []string) bool {
	return slices.Contains(args, "--help") || slices.Contains(args, "-h")
}

// helpText is the top-level usage, hand-inventoried from the real routing:
// dispatchLifecycle's start/stop/restart/status, main's wechat login, and
// the flags parseFlags/parseScopeArgs actually accept. Editing a subcommand
// or flag without this text lies to the user, so TestPrintHelp pins it
// verbatim.
const helpText = `Usage:
  gbot [flags]            interactive TUI
  gbot <command> [flags]  one-shot subcommand

Commands:
  start          spawn the daemon detached and wait until it is ready
  stop           stop the targeted instance (--all: every live instance)
  restart        restart the targeted instance; exit 2 while it is busy
  status         report the targeted instance (--all: every live instance)
  wechat login   run the WeChat login flow

Flags:
  -d, --daemon    headless: no TUI, isolated global daemon at ~/.gbot/daemon
  -v, --verbose   verbose logging (also GBOT_VERBOSE)
  -p, --port <n>  serve the web UI on port n instead of the TUI (default 8765)
      --here      target the current directory's instance, not the global daemon
      --all       target every live instance (status, stop)
      --version   print the build identity and exit
  -h, --help      print this usage and exit

Examples:
  gbot                  interactive TUI
  gbot -p 9000 start    daemon serving the web UI on port 9000
  gbot status --all     list every live instance
  gbot stop --here      stop this directory's instance
`

// printHelp handles `gbot --help` / `gbot -h`: writes the usage and reports
// whether main must exit 0 right there, before anything else boots. It sits
// next to printVersion in main and before ParseFlags so it stays a pure read
// in every environment: a windowsgui build has no console, and a bare
// `gbot --help` under an agent's bash has no tty stdin (the --version
// precedent).
func printHelp(args []string, out io.Writer) bool {
	if !isHelpRequest(args) {
		return false
	}
	_, _ = fmt.Fprint(out, helpText)
	return true
}

// unknownFlagMessage renders the rejection for a mistyped flag: the token
// and the way out. main prints it to stderr and exits 2.
func unknownFlagMessage(flag string) string {
	return "unknown flag: " + flag + "\n" + "run 'gbot --help'\n"
}
