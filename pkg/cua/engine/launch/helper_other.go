//go:build !windows

package launch

import (
	"fmt"
	"os"
)

// RunShellLaunchHelper answers the helper protocol off-Windows with an ERR
// line: the helper exists only to give ShellExecuteExW a pristine STA
// process, which is a Windows problem, so there is no success path here.
func RunShellLaunchHelper() (int, bool) {
	if len(os.Args) < 2 || os.Args[1] != shellLaunchHelperFlag {
		return 0, false
	}
	fmt.Println(formatHelperResult(0, "launch: the shell launch helper is windows-only"))
	return 0, true
}
