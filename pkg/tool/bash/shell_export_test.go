package bash

import "testing"

// These tests mutate the package-level shellCommand global. They cannot use
// t.Parallel() — parallel runs would race on the shared variable.

// ShellCommand is what the plugin host runs for a bare "bash": the resolver's
// answer, whatever the platform settled on.
func TestShellCommandReturnsResolvedShell(t *testing.T) {
	orig := shellCommand
	defer func() { shellCommand = orig }()
	shellCommand = "/nonexistent/shell/xyz"

	if got := ShellCommand(); got != "/nonexistent/shell/xyz" {
		t.Fatalf("ShellCommand() = %q, want %q", got, "/nonexistent/shell/xyz")
	}
}
