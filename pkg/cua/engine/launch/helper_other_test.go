//go:build !windows

package launch

import (
	"io"
	"os"
	"strings"
	"testing"
)

// The off-Windows helper answers the protocol without touching stdin (the
// windows body reads the request line there).
func TestRunShellLaunchHelperOffWindows(t *testing.T) {
	// No flag: ordinary startup proceeds.
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"gbot", "-d"}
	if code, ok := RunShellLaunchHelper(); ok || code != 0 {
		t.Fatalf("without the flag: (code=%d ok=%v), want (0 false)", code, ok)
	}
	// A bare argv has no flag position to inspect: the helper must decide
	// on the argument count alone.
	os.Args = []string{"gbot"}
	if code, ok := RunShellLaunchHelper(); ok || code != 0 {
		t.Fatalf("with no arguments: (code=%d ok=%v), want (0 false)", code, ok)
	}
	// With the flag: the ERR line answers the protocol.
	os.Args = []string{"gbot", shellLaunchHelperFlag}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	oldStdout := os.Stdout
	os.Stdout = w
	code, ok := RunShellLaunchHelper()
	os.Stdout = oldStdout
	if err := w.Close(); err != nil {
		t.Fatalf("close pipe writer: %v", err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read pipe: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("close pipe reader: %v", err)
	}
	if code != 0 || !ok {
		t.Fatalf("with the flag: (code=%d ok=%v), want (0 true)", code, ok)
	}
	if got, want := strings.TrimSpace(string(out)), "ERR launch: the shell launch helper is windows-only"; got != want {
		t.Fatalf("helper said %q, want %q", got, want)
	}
}
