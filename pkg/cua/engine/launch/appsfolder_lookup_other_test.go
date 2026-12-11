//go:build !windows

package launch

import "testing"

// TestAppsFolderEnumerateStubErrorsOffWindows pins the default enumerate
// seam: off-Windows there is no shell to walk, and the stub must say so
// rather than answer a silent empty success a future caller could read as
// "no apps installed".
func TestAppsFolderEnumerateStubErrorsOffWindows(t *testing.T) {
	entries, err := appsFolderEnumerate()
	if entries != nil {
		t.Fatalf("entries = %v, want nil off-Windows", entries)
	}
	if err == nil || err.Error() != "shell:AppsFolder enumeration is windows-only" {
		t.Fatalf("err = %v, want the exact windows-only error", err)
	}
}
