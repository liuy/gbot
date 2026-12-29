package main

import (
	"bytes"
	"testing"
)

func TestIsHelpRequest(t *testing.T) {
	tests := []struct {
		args []string
		want bool
	}{
		{[]string{"--help"}, true},
		{[]string{"-h"}, true},
		{[]string{"-d", "--help"}, true},
		{[]string{"status", "-h"}, true},
		{nil, false},
		{[]string{}, false},
		// Exact tokens only, mirroring isVersionRequest: -v is --verbose
		// here, and a bare `help` word would be a subcommand alias, which is
		// out of scope.
		{[]string{"-v"}, false},
		{[]string{"--version"}, false},
		{[]string{"-version"}, false},
		{[]string{"help"}, false},
		{[]string{"--help=1"}, false},
		{[]string{"-hv"}, false},
	}
	for _, tt := range tests {
		if got := isHelpRequest(tt.args); got != tt.want {
			t.Errorf("isHelpRequest(%q) = %v, want %v", tt.args, got, tt.want)
		}
	}
}

// The full-text pin is the strong assertion: any dropped, reworded or
// reordered line of the usage fails here, which is what keeps the text in
// sync with the real routing it documents.
func TestPrintHelp(t *testing.T) {
	var buf bytes.Buffer
	if !printHelp([]string{"-h"}, &buf) {
		t.Fatal("printHelp(-h) = false, want true")
	}
	if got := buf.String(); got != helpText {
		t.Errorf("printHelp(-h) wrote %q, want the helpText constant verbatim", got)
	}
	buf.Reset()
	if !printHelp([]string{"-d", "--help", "start"}, &buf) {
		t.Fatal("printHelp(-d --help start) = false, want true (--help anywhere in argv)")
	}
	if buf.String() != helpText {
		t.Errorf("printHelp mid-argv wrote %q, want helpText verbatim", buf.String())
	}

	buf.Reset()
	if printHelp([]string{"-v"}, &buf) {
		t.Error("printHelp(-v) = true, want false: -v is --verbose here")
	}
	if buf.String() != "" {
		t.Errorf("printHelp(-v) wrote %q, want nothing", buf.String())
	}
	buf.Reset()
	if printHelp([]string{"--version"}, &buf) {
		t.Error("printHelp(--version) = true, want false: --version is printVersion's")
	}
	if buf.String() != "" {
		t.Errorf("printHelp(--version) wrote %q, want nothing", buf.String())
	}
}

func TestUnknownFlagMessage(t *testing.T) {
	if got, want := unknownFlagMessage("--hepl"), "unknown flag: --hepl\nrun 'gbot --help'\n"; got != want {
		t.Errorf("unknownFlagMessage(--hepl) = %q, want %q", got, want)
	}
}
