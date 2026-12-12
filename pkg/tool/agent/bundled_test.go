package agent

import (
	"strings"
	"testing"
)

// Same Windows trap as the skills loader: filepath.Join builds a backslash
// path and embed.FS ReadFile skips every bundled agent prompt. Unkillable on
// Linux (both Joins agree there) — pinned for the cross-build.
func TestLoadBundledAgentFilesPathsUseForwardSlashes(t *testing.T) {
	entries := loadBundledAgentFiles()
	if len(entries) == 0 {
		t.Fatal("loadBundledAgentFiles returned no entries")
	}
	for _, e := range entries {
		if strings.Contains(e.filePath, "\\") {
			t.Errorf("bundled agent path %q contains a backslash: embed.FS reads would fail on Windows", e.filePath)
		}
	}
}
