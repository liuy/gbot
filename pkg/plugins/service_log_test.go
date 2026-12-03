package plugins

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestLog(t *testing.T) (*cappedLog, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "service.log")
	l, err := openCappedLog(path)
	if err != nil {
		t.Fatalf("openCappedLog: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l, path
}

func mustWriteLog(t *testing.T, l *cappedLog, s string) {
	t.Helper()
	n, err := l.Write([]byte(s))
	if n != len(s) || err != nil {
		t.Fatalf("Write(%q) = %d, %v, want %d, nil", s, n, err, len(s))
	}
}

func TestCappedLog_OpenCreatesFile(t *testing.T) {
	t.Run("new file", func(t *testing.T) {
		l, path := newTestLog(t)
		if got := filePerm(t, path); got != 0o600 {
			t.Errorf("mode = %o, want 600", got)
		}
		if l.n != 0 {
			t.Errorf("n = %d, want 0", l.n)
		}
		if l.max != serviceLogMaxBytes {
			t.Errorf("max = %d, want %d", l.max, serviceLogMaxBytes)
		}
	})

	t.Run("existing file resumes at its size", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "service.log")
		if err := os.WriteFile(path, []byte("earlier\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		l, err := openCappedLog(path)
		if err != nil {
			t.Fatalf("openCappedLog: %v", err)
		}
		defer func() { _ = l.Close() }()
		if l.n != 8 {
			t.Errorf("n = %d, want the pre-existing 8", l.n)
		}
		mustWriteLog(t, l, "later\n")
		if got := string(readBytes(t, path)); got != "earlier\nlater\n" {
			t.Errorf("file = %q, want append", got)
		}
		if l.n != 14 {
			t.Errorf("n after append = %d, want 14", l.n)
		}
	})
}

func TestCappedLog_WritesBelowCapLandInOrder(t *testing.T) {
	l, path := newTestLog(t)
	for _, s := range []string{"first\n", "second\n", "third\n"} {
		mustWriteLog(t, l, s)
	}
	if got := string(readBytes(t, path)); got != "first\nsecond\nthird\n" {
		t.Errorf("file = %q, want the writes in order", got)
	}
	if l.n != 19 {
		t.Errorf("n = %d, want 19", l.n)
	}
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Errorf("a rotation happened below the cap: %v", err)
	}
}

func TestCappedLog_RotatesAtCap(t *testing.T) {
	l, path := newTestLog(t)
	l.max = 10
	mustWriteLog(t, l, "0123456789")
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("a full file must not rotate yet: %v", err)
	}
	mustWriteLog(t, l, "abc")
	if got := string(readBytes(t, path+".1")); got != "0123456789" {
		t.Errorf(".1 = %q, want the pre-rotation content", got)
	}
	if got := string(readBytes(t, path)); got != "abc" {
		t.Errorf("file = %q, want only the new write", got)
	}
	if got := filePerm(t, path); got != 0o600 {
		t.Errorf("reopened mode = %o, want 600", got)
	}
	if l.n != 3 {
		t.Errorf("n = %d, want 3 after the rotation", l.n)
	}
	mustWriteLog(t, l, "def")
	if got := string(readBytes(t, path)); got != "abcdef" {
		t.Errorf("file = %q, want abcdef", got)
	}
	if got := string(readBytes(t, path+".1")); got != "0123456789" {
		t.Errorf(".1 = %q, want untouched by a below-cap write", got)
	}
}

func TestCappedLog_OversizeWriteGoesWhole(t *testing.T) {
	l, path := newTestLog(t)
	l.max = 10
	mustWriteLog(t, l, "12345")
	big := strings.Repeat("x", 30)
	mustWriteLog(t, l, big)
	if got := string(readBytes(t, path+".1")); got != "12345" {
		t.Errorf(".1 = %q, want the first generation", got)
	}
	if got := string(readBytes(t, path)); got != big {
		t.Errorf("file = %q, want the oversize write whole", got)
	}
	if l.n != 30 {
		t.Errorf("n = %d, want 30", l.n)
	}
	// The next write rotates again: one previous generation only.
	mustWriteLog(t, l, "y")
	if got := string(readBytes(t, path+".1")); got != big {
		t.Errorf(".1 = %q, want the oversize generation", got)
	}
	if got := string(readBytes(t, path)); got != "y" {
		t.Errorf("file = %q, want y", got)
	}
}

func TestCappedLog_Tail(t *testing.T) {
	l, path := newTestLog(t)
	body := strings.Repeat("a", 600) + strings.Repeat("b", 400)
	mustWriteLog(t, l, body)
	if got := l.Tail(); got != strings.Repeat("b", 400) {
		t.Errorf("Tail() = %d bytes, want the last %d", len(got), serviceLogTailBytes)
	}
	exact := strings.Repeat("c", serviceLogTailBytes)
	l2, path2 := newTestLog(t)
	mustWriteLog(t, l2, exact)
	if got := l2.Tail(); got != exact {
		t.Errorf("Tail() = %d bytes, want the whole %d-byte file", len(got), serviceLogTailBytes)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := l.Tail(); got != strings.Repeat("b", 400) {
		t.Errorf("Tail() after Close = %d bytes, want the file re-read from disk", len(got))
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := l.Tail(); got != "" {
		t.Errorf("Tail() of a removed file = %q, want empty", got)
	}
	if err := os.Remove(path2); err != nil {
		t.Fatal(err)
	}
	if got := l2.Tail(); got != "" {
		t.Errorf("Tail() of a removed open file = %q, want empty", got)
	}
}

func TestCappedLog_WriteAfterClose(t *testing.T) {
	l, path := newTestLog(t)
	mustWriteLog(t, l, "before\n")
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	buf := captureSlog(t)
	n, err := l.Write([]byte("after\n"))
	if n != 6 || err != nil {
		t.Errorf("Write after Close = %d, %v, want 6, nil", n, err)
	}
	// The dropped write is swallowed silently: a per-write warning for a
	// deliberately closed log would be noise on every teardown.
	if strings.Contains(buf.String(), "service log write failed") {
		t.Errorf("log = %q, want no write-failure warning after Close", buf.String())
	}
	if got := string(readBytes(t, path)); got != "before\n" {
		t.Errorf("file = %q, want the closed content only", got)
	}
	if err := l.Close(); err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}
}

func TestCappedLog_RenameFailureKeepsWriting(t *testing.T) {
	l, path := newTestLog(t)
	l.max = 5
	mustWriteLog(t, l, "ab")
	// A directory cannot be replaced by the rename, so the rotation fails.
	if err := os.MkdirAll(filepath.Join(path+".1", "blocker"), 0o700); err != nil {
		t.Fatal(err)
	}
	buf := captureSlog(t)
	mustWriteLog(t, l, "cdef")
	if !strings.Contains(buf.String(), "service log rotate") {
		t.Errorf("log missing the rotate failure; got:\n%s", buf.String())
	}
	if got := string(readBytes(t, path)); got != "abcdef" {
		t.Errorf("file = %q, want the write to land in the same file", got)
	}
	if l.n != 6 {
		t.Errorf("n = %d, want 6", l.n)
	}
	if err := os.RemoveAll(path + ".1"); err != nil {
		t.Fatal(err)
	}
	mustWriteLog(t, l, "g")
	if got := string(readBytes(t, path+".1")); got != "abcdef" {
		t.Errorf(".1 = %q, want the rotation to succeed once the directory is gone", got)
	}
	if got := string(readBytes(t, path)); got != "g" {
		t.Errorf("file = %q, want g", got)
	}
}

func TestCappedLog_OpenFailure(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "notadir")
	if err := os.WriteFile(parent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, "service.log")
	_, err := openCappedLog(path)
	if err == nil {
		t.Fatal("openCappedLog must fail when the parent is a file")
	}
	want := "plugins: open service log " + path + ": "
	if !strings.HasPrefix(err.Error(), want) {
		t.Errorf("error = %q, want the open-service-log wrap %q", err.Error(), want)
	}
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) || pathErr.Path != path {
		t.Errorf("error = %v, want the *fs.PathError cause with path %q", err, path)
	}
}

// The production cap is 1 MiB: the last write under it stays in the current
// generation, the first one across it rotates. The bytes are literals so the
// test pins the value instead of moving with the constant.
func TestCappedLog_RotatesAtProductionCap(t *testing.T) {
	l, path := newTestLog(t)
	mustWriteLog(t, l, strings.Repeat("a", 1048571))
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("a write under the cap must not rotate: %v", err)
	}
	mustWriteLog(t, l, "bcdefghij")
	if got := string(readBytes(t, path+".1")); len(got) != 1048571 {
		t.Errorf(".1 = %d bytes, want the pre-rotation 1048571", len(got))
	}
	if got := string(readBytes(t, path)); got != "bcdefghij" {
		t.Errorf("file = %q, want only the write that crossed the cap", got)
	}
	if l.n != 9 {
		t.Errorf("n = %d, want 9 after the rotation", l.n)
	}
}

// A write that fails on the file handle still reports its full length with a
// nil error (a failed copy would block the child on its pipe) and warns.
func TestCappedLog_WriteFailureWarns(t *testing.T) {
	dir := t.TempDir()
	f, err := os.OpenFile(filepath.Join(dir, "elsewhere.log"), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	l := &cappedLog{path: filepath.Join(dir, "service.log"), max: serviceLogMaxBytes, f: f}
	buf := captureSlog(t)
	if n, err := l.Write([]byte("lost\n")); n != 5 || err != nil {
		t.Errorf("Write on a failing handle = %d, %v, want 5, nil", n, err)
	}
	if !strings.Contains(buf.String(), "service log write failed") {
		t.Errorf("log = %q, want the write-failure warning", buf.String())
	}
}

// Successful writes must stay silent: the write-failure warning is the
// signal something is wrong, not a per-write log line.
func TestCappedLog_WriteSuccessStaysQuiet(t *testing.T) {
	l, _ := newTestLog(t)
	buf := captureSlog(t)
	mustWriteLog(t, l, "one\n")
	mustWriteLog(t, l, "two\n")
	if strings.Contains(buf.String(), "service log write failed") {
		t.Errorf("log = %q, want no write-failure warning on successful writes", buf.String())
	}
}
