package launch

// helper.go is the --cua-shell-launch self-helper protocol. The encoding and
// parsing halves live here (no syscall deps) so they are unit testable
// off-Windows; the windows-only body is helper_windows.go.
//
// The helper exists because ShellExecuteEx requires an STA thread (Raymond
// Chen, devblogs.microsoft.com/oldnewthing/20101118-00): in the daemon
// process the launch goroutine lands on pooled threads already contaminated
// by uia's MTA anchor, where CoInitializeEx(STA) answers RPC_E_CHANGED_MODE
// and the shell call fails with "Access is denied." A fresh process has
// pristine COM, so the daemon does not call ShellExecuteExW in-process — it
// pipes one JSON request to a short-lived copy of itself
// (standard_user_launch.rs's helper pattern) and reads back one result line.

import (
	"fmt"
	"strconv"
	"strings"
)

// shellLaunchHelperFlag is the hidden first argument that turns the gbot
// executable into the shell launch helper. Never a public command; cmd/gbot
// main dispatches it before any daemon init.
const shellLaunchHelperFlag = "--cua-shell-launch"

// shellLaunchRequest is the one JSON line the parent pipes to the helper's
// stdin: the ShellExecuteEx lpFile token, its argument string and the nShow
// hint.
type shellLaunchRequest struct {
	File string `json:"file"`
	Args string `json:"args"`
	Show int32  `json:"show"`
}

// parseHelperOutput interprets the helper's single result line. A
// "PID <n>" line yields the launched pid (0 when the shell handed none
// back); an "ERR <message>" line yields the shell's error text; anything
// else is a protocol failure naming the helper's exit code.
func parseHelperOutput(output string, exitCode int) (pid uint32, shellErrMsg string, err error) {
	line := output
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	line = strings.TrimSpace(line)
	if rest, ok := strings.CutPrefix(line, "PID "); ok {
		n, perr := strconv.ParseUint(strings.TrimSpace(rest), 10, 32)
		if perr != nil {
			return 0, "", fmt.Errorf("the shell launch helper reported %q", line)
		}
		return uint32(n), "", nil
	}
	if rest, ok := strings.CutPrefix(line, "ERR "); ok {
		return 0, strings.TrimSpace(rest), nil
	}
	return 0, "", fmt.Errorf("the shell launch helper exited with code %#x without a result", exitCode)
}

// formatHelperResult renders the helper's stdout line: exactly one of
// "PID <n>" or "ERR <message>".
func formatHelperResult(pid uint32, errMsg string) string {
	if errMsg != "" {
		return "ERR " + errMsg
	}
	return "PID " + strconv.FormatUint(uint64(pid), 10)
}

// shellLaunchTimeoutError is the 15s-bound verdict, shared so the exact
// text is pinned off-Windows too.
func shellLaunchTimeoutError(file string) error {
	return fmt.Errorf(
		"Launch of %q timed out after 15s — the target likely has no "+
			"registered handler and a blocking shell dialog appeared on the "+
			"session desktop; aborted to keep the daemon responsive.", file)
}
