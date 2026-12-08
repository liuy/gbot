package main

import (
	"bytes"
	"runtime"
	"strings"
	"testing"
)

// The dispatch entry opens the install log under HOME and runs the sequence;
// on a non-Windows host the platform deps are nil, so the run answers
// Windows-only with exit 2 (the orchestrator's linux coverage of the seam).
func TestRunCuaInstall_NonWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows host runs the real deps")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	var out bytes.Buffer
	if code := runCuaInstall(&out); code != 2 {
		t.Fatalf("exit = %d, want 2 on linux", code)
	}
	if out.String() != "cua install is Windows-only\n" {
		t.Fatalf("out = %q, want the Windows-only line", out.String())
	}
	if strings.Contains(out.String(), "install ok") {
		t.Fatalf("out = %q, must not claim success", out.String())
	}
}
