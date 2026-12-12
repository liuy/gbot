package assertions_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Embed-FS read paths must be built with path.Join, never filepath.Join:
// filepath.Join yields backslashes on Windows and embed.FS rejects them, so
// every bundled entry is silently skipped (2026-12-12: skills: loaded
// total=0 on the Windows build while the bytes sat in the exe). These are
// the only files allowed to read from an embed.FS today; extend the list
// when a new one appears.
func TestEmbedFSReadersUsePathJoin(t *testing.T) {
	guarded := []string{
		"../pkg/skills/bundled.go",
		"../pkg/tool/agent/bundled.go",
	}
	for _, f := range guarded {
		data, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if strings.Contains(string(data), "filepath.Join(") {
			t.Errorf("%s uses filepath.Join: embed.FS paths are slash-separated — on Windows a backslash path makes ReadFile fail and every bundled entry is silently skipped. Use path.Join.", f)
		}
	}
}
