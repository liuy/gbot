package main

import (
	"os"
	"testing"
)

// The daemon-skip token scan: every daemon-bound invocation carries -d or
// --daemon (successorArgs rewrites start→--daemon, the stderr re-exec passes
// os.Args[1:] verbatim, the restart successor inherits daemon-shaped args),
// so scanning the tokens covers every chain without reaching into spawn
// internals. A CLI invocation that wants output for ITSELF attaches.
func TestAttachParentConsole_DaemonTokensSkipAttach(t *testing.T) {
	cases := []struct {
		name  string
		args  []string
		calls int
	}{
		{"short daemon flag", []string{"-d"}, 0},
		{"long daemon flag", []string{"--daemon"}, 0},
		{"daemon with subcommand", []string{"-d", "wechat", "login"}, 0},
		{"start subcommand attaches", []string{"start", "-p", "9000"}, 1},
		{"bare CLI attaches", []string{"-p", "9000"}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			prevImpl := attachParentConsoleImpl
			attachParentConsoleImpl = func() { calls++ }
			t.Cleanup(func() { attachParentConsoleImpl = prevImpl })

			prevArgs := os.Args
			os.Args = append([]string{"gbot"}, tc.args...)
			t.Cleanup(func() { os.Args = prevArgs })

			attachParentConsole()

			if calls != tc.calls {
				t.Errorf("attach called %d times for args %v, want %d", calls, tc.args, tc.calls)
			}
		})
	}
}

// The scan starts at os.Args[1:]: a daemon token in the PROGRAM NAME slot
// (argv[0]) is not a daemon-bound invocation — parseFlags never sees argv[0].
// This is the case that distinguishes a [0:] scan from the real [1:] one.
func TestAttachParentConsole_ArgZeroNotASubcommand(t *testing.T) {
	calls := 0
	prevImpl := attachParentConsoleImpl
	attachParentConsoleImpl = func() { calls++ }
	t.Cleanup(func() { attachParentConsoleImpl = prevImpl })

	prevArgs := os.Args
	os.Args = []string{"-d", "start"}
	t.Cleanup(func() { os.Args = prevArgs })

	attachParentConsole()

	if calls != 1 {
		t.Errorf("attach called %d times with argv[0]=\"-d\", want 1 (the scan covers os.Args[1:] only)", calls)
	}
}

// The long-flag half of the token scan needs its own argv[0] case: a
// "--daemon" in the program-name slot is still not a subcommand token.
func TestAttachParentConsole_ArgZeroLongForm(t *testing.T) {
	calls := 0
	prevImpl := attachParentConsoleImpl
	attachParentConsoleImpl = func() { calls++ }
	t.Cleanup(func() { attachParentConsoleImpl = prevImpl })

	prevArgs := os.Args
	os.Args = []string{"--daemon", "start"}
	t.Cleanup(func() { os.Args = prevArgs })

	attachParentConsole()

	if calls != 1 {
		t.Errorf("attach called %d times with argv[0]=\"--daemon\", want 1 (the scan covers os.Args[1:] only)", calls)
	}
}
