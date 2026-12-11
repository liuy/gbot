//go:build !windows

package app

import "errors"

// reexecSelfWithStderrLog is the Windows-only self re-exec; on other
// platforms the daemon keeps its console and shouldReexecForStderrLog
// already returns false.
var errStderrReexecUnsupported = errors.New("app: stderr re-exec unsupported on this platform")

func reexecSelfWithStderrLog([]string, string) error {
	return errStderrReexecUnsupported
}
