package app

import (
	"os"
	"runtime"
	"testing"
)

func TestParseFlags_Default(t *testing.T) {
	opts := ParseFlags(nil)
	if opts.WSPort != "8765" {
		t.Errorf("WSPort = %q, want 8765", opts.WSPort)
	}
	if runtime.GOOS == "android" {
		if !opts.DaemonMode {
			t.Errorf("DaemonMode = false, want true on android")
		}
		if !opts.NoTUI {
			t.Errorf("NoTUI = false, want true on android (no terminal — a bubbletea loop would fail and wui would never mount)")
		}
	} else {
		if opts.DaemonMode {
			t.Errorf("DaemonMode = true, want false")
		}
		if opts.NoTUI {
			t.Errorf("NoTUI = true, want false")
		}
	}
	if opts.Verbose {
		t.Errorf("Verbose = true, want false")
	}
}

func TestParseFlags_Daemon(t *testing.T) {
	opts := ParseFlags([]string{"-d"})
	if !opts.DaemonMode {
		t.Errorf("DaemonMode = false, want true")
	}
	if opts.WSPort != "8765" {
		t.Errorf("WSPort = %q, want 8765", opts.WSPort)
	}
}

func TestParseFlags_Port(t *testing.T) {
	opts := ParseFlags([]string{"-p", "9999"})
	if opts.WSPort != "9999" {
		t.Errorf("WSPort = %q, want 9999", opts.WSPort)
	}
}

func TestParseFlags_VerboseEnv(t *testing.T) {
	t.Setenv("GBOT_VERBOSE", "1")
	opts := ParseFlags(nil)
	if !opts.Verbose {
		t.Errorf("Verbose = false, want true (GBOT_VERBOSE set)")
	}
}

func TestParseFlags_PortMissingValue(t *testing.T) {
	opts := ParseFlags([]string{"-p"})
	if opts.WSPort != "8765" {
		t.Errorf("WSPort = %q, want 8765 (default when -p has no value)", opts.WSPort)
	}
}

// --here only marks the cwd-scoped instance (the chdir gate reads it);
// DaemonMode/NoTUI stay governed by -d/-p, because the CLI's spawn always
// composes --daemon --here and a bare `gbot --here` console boot is not a
// supported entry.
func TestParseFlags_Here(t *testing.T) {
	opts := ParseFlags([]string{"--here"})
	if !opts.HereDaemon {
		t.Error("HereDaemon = false, want true for --here")
	}
	if opts.DaemonMode || opts.NoTUI {
		t.Errorf("DaemonMode/NoTUI = %v/%v, want false/false (--here alone must not force headless)", opts.DaemonMode, opts.NoTUI)
	}
	opts = ParseFlags([]string{"--daemon", "--here", "-p", "9412"})
	if !opts.HereDaemon || !opts.DaemonMode || !opts.NoTUI || opts.WSPort != "9412" {
		t.Errorf("spawned composition = %+v, want here+daemon+NoTUI with port 9412", opts)
	}
	if opts := ParseFlags(nil); opts.HereDaemon {
		t.Error("HereDaemon = true with no flags, want false")
	}
}

func TestParseFlags_AllFlags(t *testing.T) {
	opts := ParseFlags([]string{"-d", "-v", "-p", "3000"})
	if !opts.DaemonMode {
		t.Errorf("DaemonMode = false, want true")
	}
	if !opts.Verbose {
		t.Errorf("Verbose = false, want true")
	}
	if opts.WSPort != "3000" {
		t.Errorf("WSPort = %q, want 3000", opts.WSPort)
	}
}

func TestParseFlags_LongFlags(t *testing.T) {
	opts := ParseFlags([]string{"--daemon", "--verbose", "--port", "4000"})
	if !opts.DaemonMode {
		t.Errorf("DaemonMode = false, want true")
	}
	if !opts.Verbose {
		t.Errorf("Verbose = false, want true")
	}
	if opts.WSPort != "4000" {
		t.Errorf("WSPort = %q, want 4000", opts.WSPort)
	}
}

// TestParseFlags_PortImpliesNoTUI pins the 2026-09-23 flag matrix:
// bare `gbot` = TUI only (unchanged); ANY explicit -p/--port presence
// (value given or not, default value or not) = serve wui, no TUI.
// -d is NoTUI + the global isolated daemon (chdir).
func TestParseFlags_PortImpliesNoTUI(t *testing.T) {
	if runtime.GOOS == "android" {
		t.Skip("android forces DaemonMode; flag matrix is moot")
	}
	cases := []struct {
		name     string
		args     []string
		wantNoT  bool
		wantPT   string
		wantDaem bool
	}{
		{"no flags", nil, false, "8765", false},
		{"bare -p", []string{"-p"}, true, "8765", false},
		{"-p with port", []string{"-p", "1234"}, true, "1234", false},
		{"explicit default port still counts", []string{"-p", "8765"}, true, "8765", false},
		{"--port long form", []string{"--port", "9"}, true, "9", false},
		{"verbose alone stays TUI", []string{"-v"}, false, "8765", false},
		{"-p followed by a flag keeps default port", []string{"-p", "-v"}, true, "8765", false},
		{"-p followed by a subcommand keeps default port", []string{"-p", "restart"}, true, "8765", false},
		{"-p followed by a host:port keeps default port", []string{"-p", "127.0.0.1:9"}, true, "8765", false},
		{"-p followed by an empty token keeps default port", []string{"-p", ""}, true, "8765", false},
		{"daemon is NoTUI and isolated", []string{"-d"}, true, "8765", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := ParseFlags(tc.args)
			if opts.NoTUI != tc.wantNoT {
				t.Errorf("NoTUI = %v, want %v", opts.NoTUI, tc.wantNoT)
			}
			if opts.WSPort != tc.wantPT {
				t.Errorf("WSPort = %q, want %q", opts.WSPort, tc.wantPT)
			}
			if opts.DaemonMode != tc.wantDaem {
				t.Errorf("DaemonMode = %v, want %v", opts.DaemonMode, tc.wantDaem)
			}
		})
	}

	// `-p -v` must keep Verbose — the flag after -p is not its port.
	if opts := ParseFlags([]string{"-p", "-v"}); !opts.Verbose {
		t.Error("-v after bare -p must still register as Verbose")
	}
}

func TestParseFlags_PortAndVerbose(t *testing.T) {
	t.Setenv("GBOT_VERBOSE", "")
	got := ParseFlags([]string{"-p", "1234", "-v"})
	if got.WSPort != "1234" || !got.NoTUI || !got.Verbose || got.DaemonMode {
		t.Errorf("ParseFlags(-p 1234 -v) = %+v, want port 1234, no TUI, verbose", got)
	}
	got = ParseFlags([]string{"-p", "-v"})
	if got.WSPort != "8765" || !got.NoTUI || !got.Verbose {
		t.Errorf("ParseFlags(-p -v) = %+v, want the default port kept and verbose", got)
	}
	got = ParseFlags([]string{"-d"})
	if !got.DaemonMode || !got.NoTUI || got.Verbose {
		t.Errorf("ParseFlags(-d) = %+v, want daemon and no TUI", got)
	}
	t.Setenv("GBOT_VERBOSE", "1")
	got = ParseFlags(nil)
	if !got.Verbose {
		t.Error("GBOT_VERBOSE must turn verbosity on")
	}
	if got.WSPort != "8765" {
		t.Errorf("default WSPort = %q, want 8765", got.WSPort)
	}
}

// A windowsgui build never gets a console, even from cmd or wt.exe: the TUI
// would die on CONIN$ with no window and no message, so no console means
// the -d path (headless daemon rooted at ~/.gbot/daemon). Other platforms
// are untouched.
func TestNoConsoleWindows(t *testing.T) {
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pipeR.Close(); _ = pipeW.Close() })
	tests := []struct {
		name  string
		goos  string
		stdin *os.File
		want  bool
	}{
		{name: "windows without console", goos: "windows", stdin: pipeR, want: true},
		{name: "linux without console", goos: "linux", stdin: pipeR, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := noConsoleDaemon(tt.goos, tt.stdin); got != tt.want {
				t.Errorf("noConsoleDaemon(%q) = %v, want %v", tt.goos, got, tt.want)
			}
		})
	}
}

func TestParseFlags_NoConsoleWindowsBehavesLikeDashD(t *testing.T) {
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pipeR.Close(); _ = pipeW.Close() })
	got := parseFlags("windows", pipeR, nil)
	if !got.NoTUI || !got.DaemonMode {
		t.Errorf("NoTUI=%v DaemonMode=%v, want both true", got.NoTUI, got.DaemonMode)
	}
	if got.WSPort != "8765" {
		t.Errorf("WSPort = %q, want default 8765", got.WSPort)
	}
}

// -p on a console-less Windows launch keeps the explicit port and, like the
// Android precedent, still lands in the isolated daemon home — so it shares
// that home's PID lock with a running -d instead of silently running twice.
func TestParseFlags_NoConsoleWindowsWithPortKeepsPort(t *testing.T) {
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pipeR.Close(); _ = pipeW.Close() })
	got := parseFlags("windows", pipeR, []string{"-p", "9999"})
	if !got.NoTUI || !got.DaemonMode || got.WSPort != "9999" {
		t.Errorf("NoTUI=%v DaemonMode=%v WSPort=%q, want true true 9999", got.NoTUI, got.DaemonMode, got.WSPort)
	}
}

// Android has no terminal at all: headless regardless of what stdin looks
// like, so the Java WebView has a WUI to load.
func TestParseFlags_AndroidForcesHeadless(t *testing.T) {
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pipeR.Close(); _ = pipeW.Close() })
	got := parseFlags("android", pipeR, nil)
	if !got.NoTUI || !got.DaemonMode {
		t.Errorf("NoTUI=%v DaemonMode=%v, want both true", got.NoTUI, got.DaemonMode)
	}
}

// UnknownFlag is the scan main runs before ParseFlags so a mistyped flag
// fails loudly instead of vanishing into parseFlags' silent default case.
// Only dash-prefixed tokens are flags, so ports, subcommands and positionals
// must all pass untouched.
func TestUnknownFlag(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantFlag string
		wantBad  bool
	}{
		{"typo'd long flag", []string{"--hepl"}, "--hepl", true},
		{"unknown short flag", []string{"-x"}, "-x", true},
		{"bare dash is flag-shaped", []string{"-"}, "-", true},
		{"first unknown wins", []string{"--foo", "-bar"}, "--foo", true},
		{"unknown after subcommand", []string{"start", "--hepl"}, "--hepl", true},
		{"no args", nil, "", false},
		{"empty token is not a flag", []string{""}, "", false},
		{"port value is not a flag", []string{"-p", "9000"}, "", false},
		{"subcommand after port is not a flag", []string{"-p", "9000", "start"}, "", false},
		{"positional after bare -p is not a flag", []string{"-p", "restart"}, "", false},
		{"known flag after bare -p", []string{"-p", "-v"}, "", false},
		{"lifecycle scope flag passes", []string{"status", "--all"}, "", false},
		{"flag-first lifecycle form", []string{"--here", "start"}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotFlag, bad := UnknownFlag(tt.args)
			if bad != tt.wantBad {
				t.Errorf("UnknownFlag(%q) bad = %v, want %v", tt.args, bad, tt.wantBad)
			}
			if gotFlag != tt.wantFlag {
				t.Errorf("UnknownFlag(%q) flag = %q, want %q", tt.args, gotFlag, tt.wantFlag)
			}
		})
	}

	// Direct walk over every accepted token: a mutated or dropped member of
	// the known set must fail here, token by token.
	for _, token := range []string{"-d", "--daemon", "-v", "--verbose", "--here", "--all", "-p", "--port", "--version", "-h", "--help"} {
		if flag, bad := UnknownFlag([]string{token}); bad {
			t.Errorf("UnknownFlag(%q) = (%q, true), want accepted", token, flag)
		}
	}
}
