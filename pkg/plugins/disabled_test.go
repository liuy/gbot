package plugins

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// captureStderr redirects os.Stderr into a pipe; the returned func closes the
// write end and returns everything written so far. Discovery's skip lines go
// to stderr, not slog.
func captureStderr(t *testing.T) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stderr
	os.Stderr = w
	t.Cleanup(func() {
		os.Stderr = prev
		_ = w.Close() // already closed when the reader ran; a double close is harmless here
		_ = r.Close()
	})
	return func() string {
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
}

func TestDisabledMarkerPath(t *testing.T) {
	want := filepath.Join("home", "plugins", ".disabled", "apps")
	if got := DisabledMarkerPath(filepath.Join("home", "plugins"), "apps"); got != want {
		t.Errorf("DisabledMarkerPath = %q, want %q", got, want)
	}
}

func TestIsDisabled(t *testing.T) {
	root := t.TempDir()
	if IsDisabled(root, "apps") {
		t.Error("IsDisabled = true with no marker, want false (the default enabled state)")
	}
	if err := os.MkdirAll(filepath.Join(root, ".disabled"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(DisabledMarkerPath(root, "apps"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !IsDisabled(root, "apps") {
		t.Error("IsDisabled = false with a marker, want true")
	}
	if IsDisabled(root, "browser") {
		t.Error("IsDisabled(browser) = true, want false: a marker names one plugin")
	}
}

// A marker path that cannot be stat'ed for a reason other than "absent" reads
// as enabled and warns: an unreadable marker dir must not silently hide
// plugins.
func TestIsDisabled_StatErrorFailsOpen(t *testing.T) {
	root := t.TempDir()
	// .disabled as a regular file: stat(.disabled/apps) fails with ENOTDIR.
	if err := os.WriteFile(filepath.Join(root, ".disabled"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	buf := captureSlog(t)
	if IsDisabled(root, "apps") {
		t.Error("IsDisabled = true on a stat error, want false (fail open)")
	}
	logged := buf.String()
	if !strings.Contains(logged, "plugins: disabled marker unreadable") || !strings.Contains(logged, DisabledMarkerPath(root, "apps")) {
		t.Errorf("want a warning naming the path, got %q", logged)
	}
}

// The plugins dir holds state, not only plugins: .disabled/ (markers) and
// loose files are skipped silently — never listed, never warned about — while
// a non-dotted non-plugin dir (the data/ sibling) keeps today's warn-and-skip.
func TestDiscoverPluginsFromDir_SkipsDottedEntries(t *testing.T) {
	dir := t.TempDir()
	writePluginFixture(t, dir, "real", map[string]string{"plugin.json": `{"name":"real","version":"1.0.0"}`})
	if err := os.MkdirAll(filepath.Join(dir, ".disabled"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(DisabledMarkerPath(dir, "real"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "data", "apps"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("not a plugin"), 0o644); err != nil {
		t.Fatal(err)
	}

	stderr := captureStderr(t)
	list, err := DiscoverPluginsFromDir(dir)
	logged := stderr()
	if err != nil {
		t.Fatalf("DiscoverPluginsFromDir: %v", err)
	}
	if len(list) != 1 || list[0].Name != "real" {
		t.Errorf("list = %+v, want exactly [real]", list)
	}
	if n := strings.Count(logged, "plugins: skip "); n != 1 {
		t.Errorf("skip lines = %d, want exactly 1 (the non-dotted data/ dir):\n%s", n, logged)
	}
	if !strings.Contains(logged, "plugins: skip data: ") {
		t.Errorf("want the data/ dir's skip line kept, got %q", logged)
	}
	if strings.Contains(logged, ".disabled") {
		t.Errorf(".disabled must never be scanned or warned about, got %q", logged)
	}
	if strings.Contains(logged, "README.md") {
		t.Errorf("a loose file must be skipped silently, got %q", logged)
	}
}
