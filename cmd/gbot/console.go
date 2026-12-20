package main

import (
	"os"
	"slices"
)

// attachParentConsoleImpl is the raw syscall edge; console_windows.go swaps
// this default no-op in via init(). No console_other.go is needed — the
// neutral default IS the non-Windows no-op.
var attachParentConsoleImpl = func() {}

// ownConsoleImpl is the TUI's exclusive-console edge (windows: AllocConsole
// — a windowsgui exe is never waited for by its launching shell, which keeps
// readline-ing the shared console and splits keystrokes); the neutral
// default is the non-Windows no-op — unix TUIs own their terminal by
// construction.
var ownConsoleImpl = func() {}

// A daemon must never own the launcher's console: it would die with the
// terminal (CTRL_CLOSE_EVENT). Every daemon-bound chain carries a token —
// successorArgs rewrites start→--daemon, the stderr re-exec passes
// os.Args[1:] verbatim (buildReexecCmd appends env, never filters args),
// the restart successor inherits daemon-shaped args — so the token scan
// covers them all.
func attachParentConsole() {
	if slices.Contains(os.Args[1:], "-d") || slices.Contains(os.Args[1:], "--daemon") {
		return
	}
	attachParentConsoleImpl()
}
