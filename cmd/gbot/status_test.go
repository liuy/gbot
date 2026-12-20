package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/project"
)

func TestRunStatus_Stopped(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("missing pid file", func(t *testing.T) {
		var buf bytes.Buffer
		if code := runStatus(nil, "http://127.0.0.1:1", &buf); code != 1 {
			t.Fatalf("exit code = %d, want 1 for a stopped daemon", code)
		}
		if buf.String() != "stopped\n" {
			t.Errorf("output = %q, want \"stopped\"", buf.String())
		}
	})
	t.Run("dead pid in file", func(t *testing.T) {
		if err := os.WriteFile(project.PIDFile(dir), []byte("999999999"), 0o644); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if code := runStatus(nil, "http://127.0.0.1:1", &buf); code != 1 {
			t.Fatalf("exit code = %d, want 1 for a stale pid file", code)
		}
		if buf.String() != "stopped\n" {
			t.Errorf("output = %q, want \"stopped\"", buf.String())
		}
	})
}

func pinStatusDirWithPid(t *testing.T, pid int) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(project.PIDFile(dir), []byte(strconv.Itoa(pid)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The payload's pid field deliberately differs from the file's pid: the
// exact `running (PID <file pid>)` output proves the FILE pid is the printed
// one, not the payload's.
func TestRunStatus_Idle(t *testing.T) {
	pinStatusDirWithPid(t, os.Getpid())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/admin/restart" {
			t.Errorf("request path = %q, want /api/admin/restart", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"busy":false,"items":[],"pid":424242,"build":"x"}`))
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runStatus(nil, srv.URL, &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "running (PID " + strconv.Itoa(os.Getpid()) + ") · ws " + strings.TrimPrefix(srv.URL, "http://") + " · idle\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

func TestRunStatus_Busy(t *testing.T) {
	pinStatusDirWithPid(t, os.Getpid())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"busy":true,"items":[` +
			`{"kind":"query","engine":"Main","engineId":"main","session":"调试会话","detail":"fix the scanner bug"},` +
			`{"kind":"job","engine":"Side","engineId":"side","session":"","detail":"npm run build"}],"pid":424242}`))
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runStatus(nil, srv.URL, &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "running (PID " + strconv.Itoa(os.Getpid()) + ") · ws " + strings.TrimPrefix(srv.URL, "http://") +
		" · busy (2 active: [query] Main (调试会话): fix the scanner bug; [job] Side: npm run build)\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

// Busy with an empty item list must not render "(0 active: )" — the bare
// busy suffix covers it.
func TestRunStatus_BusyZeroItems(t *testing.T) {
	pinStatusDirWithPid(t, os.Getpid())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"busy":true,"items":[],"pid":424242}`))
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runStatus(nil, srv.URL, &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "running (PID " + strconv.Itoa(os.Getpid()) + ") · ws " + strings.TrimPrefix(srv.URL, "http://") + " · busy\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

// A live PID file with a mute daemon still reports running, exit 0 — the
// process is up, only its API is beyond reach.
func TestRunStatus_Unreachable(t *testing.T) {
	pinStatusDirWithPid(t, os.Getpid())
	var buf bytes.Buffer
	if code := runStatus(nil, "http://127.0.0.1:1", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0 for a live daemon with a mute API", code)
	}
	want := "running (PID " + strconv.Itoa(os.Getpid()) + ") · http unreachable\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

// A live PID file whose API serves garbage JSON is the same story: running,
// exit 0, unreachable suffix.
func TestRunStatus_DecodeFailUnreachable(t *testing.T) {
	pinStatusDirWithPid(t, os.Getpid())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{not json`))
	}))
	defer srv.Close()

	var buf bytes.Buffer
	if code := runStatus(nil, srv.URL, &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0 for an undecodable payload", code)
	}
	want := "running (PID " + strconv.Itoa(os.Getpid()) + ") · http unreachable\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

func TestRunStatus_Supervised(t *testing.T) {
	t.Setenv("GBOT_SUPERVISED", "1")
	var buf bytes.Buffer
	if code := runStatus(nil, "http://127.0.0.1:1", &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1 in supervised mode", code)
	}
	if buf.String() != "daemon lifecycle is managed by the Android app\n" {
		t.Errorf("output = %q, want the managed-lifecycle sentence", buf.String())
	}
}

func TestRunStatus_ProjectDirError(t *testing.T) {
	t.Setenv("HOME", "")
	var buf bytes.Buffer
	if code := runStatus(nil, "http://127.0.0.1:1", &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1 when the home dir cannot be resolved", code)
	}
	if !strings.HasPrefix(buf.String(), "Error: ") {
		t.Errorf("output = %q, want an Error line", buf.String())
	}
}

func TestPinStatusHTTPTimeout(t *testing.T) {
	if statusHTTPTimeout != 3*time.Second {
		t.Errorf("statusHTTPTimeout = %v, want 3s", statusHTTPTimeout)
	}
}

// status --here probes the CWD instance on its METADATA port: the ws addr in
// the line must be the instance's own, not the global baseURL's.
func TestRunStatus_Here(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	cwd := t.TempDir()
	t.Chdir(cwd)
	dir := project.Dir(cwd)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/admin/restart" {
			t.Errorf("probe path = %q, want /api/admin/restart", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"busy":false,"items":[],"pid":424242}`))
	}))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	data := fmt.Sprintf(`{"pid":%d,"port":%s,"here":true}`, os.Getpid(), port)
	if err := os.WriteFile(project.PIDFile(dir), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if code := runStatus([]string{"status", "--here"}, "http://127.0.0.1:1", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "running (PID " + strconv.Itoa(os.Getpid()) + ") · ws 127.0.0.1:" + port + " · idle\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q (the ws addr must be the metadata port)", buf.String(), want)
	}
}

// A here instance with legacy bare-int metadata has no port to probe: the
// bare running line is the honest answer (no fabricated addr).
func TestRunStatus_HereLegacyNoPort(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	cwd := t.TempDir()
	t.Chdir(cwd)
	dir := project.Dir(cwd)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(project.PIDFile(dir), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if code := runStatus([]string{"status", "--here"}, "http://127.0.0.1:1", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	want := "running (PID " + strconv.Itoa(os.Getpid()) + ")\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

// status --all lists every live instance sorted by slug, skips dead entries,
// and annotates the global daemon's slug with its ws addr.
func TestRunStatus_All(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GBOT_SUPERVISED", "")
	root := filepath.Join(home, ".gbot", "projects")
	mk := func(slug, content string) {
		t.Helper()
		dir := filepath.Join(root, slug)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(project.PIDFile(dir), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	live := strconv.Itoa(os.Getpid())
	mk("zzz-cwd", live)
	mk("a-cwd", live)
	mk("dead-cwd", "999999999")
	daemonDir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	mk(filepath.Base(daemonDir), live)

	var buf bytes.Buffer
	if code := runStatus([]string{"status", "--all"}, "http://127.0.0.1:8765", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0; output %q", code, buf.String())
	}
	// The daemon slug sorts first: the temp home path slugs to "-tmp-…", and
	// '-' precedes alphanumerics.
	want := filepath.Base(daemonDir) + "  PID " + live + "  running  (global daemon · ws 127.0.0.1:8765)\n" +
		"a-cwd  PID " + live + "  running\n" +
		"zzz-cwd  PID " + live + "  running\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

func TestRunStatus_All_NoneRunning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GBOT_SUPERVISED", "")
	var buf bytes.Buffer
	if code := runStatus([]string{"status", "--all"}, "http://127.0.0.1:8765", &buf); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if buf.String() != "no running instances\n" {
		t.Errorf("output = %q, want \"no running instances\"", buf.String())
	}
}

func TestRunStatus_MutuallyExclusiveScope(t *testing.T) {
	var buf bytes.Buffer
	if code := runStatus([]string{"status", "--here", "--all"}, "http://127.0.0.1:1", &buf); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if buf.String() != "Error: --here and --all are mutually exclusive\n" {
		t.Errorf("output = %q, want the mutual-exclusion refusal", buf.String())
	}
}
