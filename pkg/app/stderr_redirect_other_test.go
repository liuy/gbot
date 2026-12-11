//go:build !windows

package app

import (
	"errors"
	"testing"
)

// The spawn seam's real implementation is windows-only, so the symbol this
// build carries must refuse rather than pretend: shouldReexecForStderrLog is
// the only thing standing between a linux daemon and this error path, and a
// stub that returned nil would make a probe bug look like a successful
// re-exec (the parent would then exit with no child).
func TestReexecSelfWithStderrLogUnsupportedOffWindows(t *testing.T) {
	err := reexecSelfWithStderrLog([]string{"-d"}, "/nonexistent/gbot.log")
	if !errors.Is(err, errStderrReexecUnsupported) {
		t.Fatalf("reexecSelfWithStderrLog error = %v, want %v", err, errStderrReexecUnsupported)
	}
}
