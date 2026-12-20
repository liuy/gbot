package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/app"
	"github.com/liuy/gbot/pkg/project"
)

func TestBusyItemLine(t *testing.T) {
	cases := []struct {
		name string
		item restartBusyItem
		want string
	}{
		{"job", restartBusyItem{Kind: "job", Engine: "Side", Detail: "npm run build"}, "[job] Side: npm run build"},
		// A job WITH a session must still render the job shape (the job
		// branch ignores Session) — the case that separates the job branch
		// from the plain no-session fallback.
		{"job with session", restartBusyItem{Kind: "job", Engine: "Side", Session: "title", Detail: "npm run build"}, "[job] Side: npm run build"},
		{"query with session", restartBusyItem{Kind: "query", Engine: "Main", Session: "debugging", Detail: "fix the scanner bug"}, "[query] Main (debugging): fix the scanner bug"},
		{"no session", restartBusyItem{Kind: "query", Engine: "Main", Detail: "idle prompt"}, "[query] Main: idle prompt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := busyItemLine(tc.item); got != tc.want {
				t.Errorf("busyItemLine = %q, want %q", got, tc.want)
			}
		})
	}
}

// The shared renderer must stay byte-identical to restart.go's old 409
// branches (now "- " + busyItemLine): a drift here would change `gbot
// restart`'s pinned output.
func TestBusyItemLine_MatchesRestart409Output(t *testing.T) {
	it := restartBusyItem{Kind: "job", Engine: "Side", Detail: "npm run build"}
	if got, want := "- "+busyItemLine(it), "- [job] Side: npm run build"; got != want {
		t.Errorf("409 line = %q, want %q", got, want)
	}
}

func TestReadInstanceMeta(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatalf("daemonProjectDir: %v", err)
	}
	pidPath := project.PIDFile(dir)

	if meta, ok := readInstanceMeta(dir); ok || meta != (app.InstanceMeta{}) {
		t.Errorf("missing file: got (%+v, %v), want (zero, false)", meta, ok)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pidPath, []byte("not-a-pid"), 0o644); err != nil {
		t.Fatal(err)
	}
	if meta, ok := readInstanceMeta(dir); ok || meta != (app.InstanceMeta{}) {
		t.Errorf("garbage file: got (%+v, %v), want (zero, false)", meta, ok)
	}

	// Legacy bare-int (pre-JSON writer) parses as pid-only metadata.
	if err := os.WriteFile(pidPath, []byte("424242\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	meta, ok := readInstanceMeta(dir)
	if !ok || meta.PID != 424242 || meta.Port != 0 || meta.Here {
		t.Errorf("legacy bare-int: got (%+v, %v), want ({424242 0 false}, true)", meta, ok)
	}

	// JSON roundtrip: pid + port + here survive the file.
	if err := os.WriteFile(pidPath, []byte(`{"pid":77,"port":9412,"here":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	meta, ok = readInstanceMeta(dir)
	if !ok || meta.PID != 77 || meta.Port != 9412 || !meta.Here {
		t.Errorf("json: got (%+v, %v), want ({77 9412 true}, true)", meta, ok)
	}
}

func TestRejectSupervised(t *testing.T) {
	t.Run("supervised defers with the message", func(t *testing.T) {
		t.Setenv("GBOT_SUPERVISED", "1")
		var buf bytes.Buffer
		if !rejectSupervised(&buf) {
			t.Fatal("rejectSupervised = false with GBOT_SUPERVISED=1, want true")
		}
		if got, want := buf.String(), "daemon lifecycle is managed by the Android app\n"; got != want {
			t.Errorf("output = %q, want %q", got, want)
		}
	})
	t.Run("unsupervised proceeds silently", func(t *testing.T) {
		t.Setenv("GBOT_SUPERVISED", "")
		var buf bytes.Buffer
		if rejectSupervised(&buf) {
			t.Fatal("rejectSupervised = true without GBOT_SUPERVISED=1, want false")
		}
		if buf.String() != "" {
			t.Errorf("output = %q, want silence", buf.String())
		}
	})
}

// daemonProjectDir must be the SLUGGED daemon dir the daemon itself chdir's
// into (~/.gbot/projects/<slug-of-~/.gbot/daemon>/), not ~/.gbot/daemon —
// the Slug maps every non-alphanumeric byte to '-', so the /. between .gbot
// and daemon yields a double dash.
func TestDaemonProjectDir_IsSluggedDaemonDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir, err := daemonProjectDir()
	if err != nil {
		t.Fatalf("daemonProjectDir: %v", err)
	}
	want := filepath.Join(home, ".gbot", "projects", project.Slug(filepath.Join(home, ".gbot", "daemon")))
	if dir != want {
		t.Errorf("daemonProjectDir = %q, want %q", dir, want)
	}
	if !strings.Contains(filepath.Base(dir), "--") {
		t.Errorf("slug %q lacks the double dash (the /. separator collapsed to '-')", filepath.Base(dir))
	}
	if filepath.Base(dir) != project.Slug(filepath.Join(home, ".gbot", "daemon")) {
		t.Errorf("dir base %q != Slug(~/.gbot/daemon)", filepath.Base(dir))
	}
}

// project.Dir resolves the home through os.UserHomeDir: a missing HOME is
// the one error daemonProjectDir can hit, and every CLI subcommand must
// print it and exit 1 rather than misplace the daemon dir under "~".
func TestDaemonProjectDir_HomeError(t *testing.T) {
	t.Setenv("HOME", "")
	if dir, err := daemonProjectDir(); err == nil {
		t.Errorf("daemonProjectDir with empty HOME = %q, want an error", dir)
	}
}

// The lifecycle routing: every token is handled (exit before app.Start can
// create a PID file), a non-lifecycle invocation falls through. The
// supervised gate doubles as a hermetic probe — each subcommand answers
// with the managed-lifecycle refusal before any spawn/HTTP/HOME access.
// Tokens sit at position 0 on purpose: IndexFunc returns 0 for a
// first-element match, which must satisfy >= 0.
func TestDispatchLifecycle(t *testing.T) {
	// A reachable busy daemon: the supervised restart gate must answer 1
	// WITHOUT posting (runRestart's busy outcome would be 2) — the gate and
	// the runner must stay distinguishable.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"busy":true,"items":[]}`))
	}))
	defer srv.Close()
	t.Setenv("GBOT_WS_ADDR", srv.URL)
	t.Setenv("GBOT_SUPERVISED", "1")
	for _, token := range []string{"restart", "start", "stop", "status"} {
		code, handled := dispatchLifecycle([]string{token, "-p", "9000"}, "18765")
		if !handled {
			t.Errorf("%s: handled = false, want the subcommand routed", token)
			continue
		}
		if code != 1 {
			t.Errorf("%s: code = %d, want 1 (supervised refusal)", token, code)
		}
	}
	t.Run("positional routing: flag-first start and mid-args stop", func(t *testing.T) {
		// The two motivating regressions of the positional rewrite:
		// `-p 9000 start` must route (the old args[0] form fell through),
		// and `stop 77 gbot start` must route STOP (the old Contains form
		// matched "start" and ran runStart ahead of runStop). Both are
		// observed through runX's own output — not-running for stop (no
		// PID file), the spawn pipeline for start (supervised refusal).
		t.Setenv("GBOT_SUPERVISED", "1")
		code, handled := dispatchLifecycle([]string{"-p", "9000", "start"}, "18765")
		if !handled || code != 1 {
			t.Errorf("flag-first start: (%d, %v), want routed with supervised refusal", code, handled)
		}
		t.Setenv("GBOT_SUPERVISED", "")
		pinStopDir(t)
		// runStop with no PID file prints "not running" and exits 0; the old
		// Contains form would have routed runStart instead (spawn + poll, a
		// 10s default window then "start failed" / exit 1) — the code pair
		// (0, true) is only reachable when STOP handled the line.
		code, handled = dispatchLifecycle([]string{"stop", "77", "gbot", "start"}, "18765")
		if !handled || code != 0 {
			t.Fatalf("mid-args stop: (%d, %v), want routed to runStop as (0, true)", code, handled)
		}
	})
	t.Run("non-lifecycle falls through", func(t *testing.T) {
		if code, handled := dispatchLifecycle([]string{"-d", "wechat", "login"}, "18765"); handled || code != 0 {
			t.Errorf("wechat login: (%d, %v), want fall-through (0, false)", code, handled)
		}
		if code, handled := dispatchLifecycle(nil, "18765"); handled || code != 0 {
			t.Errorf("no args: (%d, %v), want fall-through (0, false)", code, handled)
		}
	})
	t.Run("unsupervised restart routes runRestart's outcome", func(t *testing.T) {
		// A busy (409) daemon: runRestart maps that to exit 2. The route
		// must surface the handler's code AND report handled — either half
		// dropped would silently swallow a restart attempt into a boot.
		t.Setenv("GBOT_SUPERVISED", "")
		code, handled := dispatchLifecycle([]string{"restart"}, "18765")
		if !handled || code != 2 {
			t.Errorf("unsupervised restart: (%d, %v), want (2, true) — runRestart's busy outcome routed through", code, handled)
		}
	})
}

// cwdProjectDir must be the CWD's project dir — the --here scope's instance
// home — computed the same slugged way as daemonProjectDir.
func TestCwdProjectDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	work := t.TempDir()
	t.Chdir(work)
	got, err := cwdProjectDir()
	if err != nil {
		t.Fatalf("cwdProjectDir: %v", err)
	}
	want := filepath.Join(home, ".gbot", "projects", project.Slug(work))
	if got != want {
		t.Errorf("cwdProjectDir = %q, want %q", got, want)
	}
	if _, err := daemonProjectDir(); err != nil {
		t.Errorf("daemonProjectDir: %v", err)
	}
}

func TestCwdProjectDir_GetwdError(t *testing.T) {
	// A deleted cwd makes os.Getwd fail; the CLI must report it, not misplace
	// the instance dir under an empty path.
	home := t.TempDir()
	t.Setenv("HOME", home)
	gone := filepath.Join(home, "gone")
	if err := os.MkdirAll(gone, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(gone)
	if err := os.Remove(gone); err != nil {
		t.Skipf("cannot remove the cwd on this platform: %v", err)
	}
	if dir, err := cwdProjectDir(); err == nil {
		t.Errorf("cwdProjectDir in a deleted cwd = %q, want an error", dir)
	}
}

func TestParseScopeArgs(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want lifecycleScope
	}{
		{"empty", nil, lifecycleScope{}},
		{"bare", []string{"start"}, lifecycleScope{}},
		{"token-first here", []string{"start", "--here"}, lifecycleScope{here: true}},
		{"flag-first here", []string{"--here", "start"}, lifecycleScope{here: true}},
		{"all", []string{"status", "--all"}, lifecycleScope{all: true}},
		{"port with start", []string{"start", "--here", "-p", "1234"}, lifecycleScope{here: true, port: "1234"}},
		{"long port form", []string{"--port", "9", "status"}, lifecycleScope{port: "9"}},
		{"bare -p ignored", []string{"start", "-p"}, lifecycleScope{}},
		{"-p before flag ignored", []string{"-p", "-v", "start"}, lifecycleScope{}},
		{"non-flag tokens ignored", []string{"stop", "77", "gbot", "start"}, lifecycleScope{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseScopeArgs(tc.args)
			if err != nil {
				t.Fatalf("parseScopeArgs(%v) errored: %v", tc.args, err)
			}
			if got != tc.want {
				t.Errorf("parseScopeArgs(%v) = %+v, want %+v", tc.args, got, tc.want)
			}
		})
	}
	t.Run("here and all are mutually exclusive", func(t *testing.T) {
		for _, args := range [][]string{{"--here", "--all", "start"}, {"start", "--all", "--here"}} {
			sc, err := parseScopeArgs(args)
			if err == nil {
				t.Errorf("parseScopeArgs(%v) = %+v, want the mutual-exclusion error", args, sc)
			}
			if !strings.Contains(err.Error(), "mutually exclusive") {
				t.Errorf("err = %v, want it to name the exclusivity", err)
			}
		}
	})
}

// The --all scan must list only LIVE instances, sorted by slug, and flag the
// global daemon's slug. Dead, stale-legacy and garbage files are skipped.
func TestScanLiveInstances(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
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
	// Sorted-fixture order on purpose: z before the daemon slug before a.
	mk("zzz-project", live)
	mk("a-project", live)
	mk("dead-project", "999999999")
	mk("garbage-project", "}{")
	daemonDir, err := daemonProjectDir()
	if err != nil {
		t.Fatal(err)
	}
	mk(filepath.Base(daemonDir), live)

	rows, err := scanLiveInstances()
	if err != nil {
		t.Fatalf("scanLiveInstances: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("scan returned %+v, want exactly 3 live rows (dead, stale-legacy and garbage skipped)", rows)
	}
	wantSlugs := []string{filepath.Base(daemonDir), "a-project", "zzz-project"}
	for i, want := range wantSlugs {
		if rows[i].Slug != want {
			t.Errorf("rows[%d].Slug = %q, want %q (sorted by slug)", i, rows[i].Slug, want)
		}
		if rows[i].PID != os.Getpid() {
			t.Errorf("rows[%d].PID = %d, want %d", i, rows[i].PID, os.Getpid())
		}
	}
	if rows[1].Global || rows[2].Global {
		t.Errorf("cwd rows flagged global: %+v", rows)
	}
	if !rows[0].Global {
		t.Errorf("daemon slug %q not flagged Global: %+v", wantSlugs[0], rows[0])
	}

	// The metadata port rides the scan row (stop --all targets it).
	mk("port-project", `{"pid":`+live+`,"port":9412,"here":true}`)
	rows, err = scanLiveInstances()
	if err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("rescan returned %d rows, want 4", len(rows))
	}
	if rows[2].Slug != "port-project" || rows[2].Port != 9412 {
		t.Errorf("port row = %+v, want slug port-project with port 9412", rows[2])
	}
}

func TestScanLiveInstances_HomeError(t *testing.T) {
	t.Setenv("HOME", "")
	if _, err := scanLiveInstances(); err == nil {
		t.Error("scanLiveInstances with empty HOME succeeded, want an error")
	}
}

// The --here scope must survive dispatch: runX parses the FULL args, so a
// flag-first `--here start` scopes to the cwd project dir. Proven by planting
// the PID file ONLY in the cwd dir — the readiness poll finds it there (exit
// 0 "started"); a global misroute would poll the daemon dir and time out.
func TestDispatchLifecycle_HereRouting(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GBOT_SUPERVISED", "")
	cwd := t.TempDir()
	t.Chdir(cwd)
	cwdDir := project.Dir(cwd)
	if err := os.MkdirAll(cwdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldTotal, oldStep := startPollTotal, startPollStep
	startPollTotal, startPollStep = 200*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { startPollTotal, startPollStep = oldTotal, oldStep })

	var gotArgs []string
	prevHook := spawnDetachedHook
	spawnDetachedHook = func(exe string, args, env []string) error {
		gotArgs = args
		return os.WriteFile(project.PIDFile(cwdDir), []byte(strconv.Itoa(os.Getpid())), 0o644)
	}
	t.Cleanup(func() { spawnDetachedHook = prevHook })

	// successorArgs preserves positional order, so each flag-first form maps
	// 1:1 onto the successor's argv; parseFlags in the child is
	// order-independent either way.
	cases := []struct {
		invocation []string
		wantArgs   string
	}{
		{[]string{"--here", "start", "-p", "1"}, "--here --daemon -p 1"},
		{[]string{"start", "--here", "-p", "1"}, "--daemon --here -p 1"},
	}
	for _, tc := range cases {
		code, handled := dispatchLifecycle(tc.invocation, "18765")
		if !handled || code != 0 {
			t.Errorf("%v: (%d, %v), want (0, true) — the cwd PID file is the readiness evidence", tc.invocation, code, handled)
			continue
		}
		if strings.Join(gotArgs, " ") != tc.wantArgs {
			t.Errorf("%v: spawned successor args = %v, want [%s]", tc.invocation, gotArgs, tc.wantArgs)
		}
		// The gate must not read "already running" from the successor we just
		// wrote: only the poll found it. Reset for the second invocation.
		if err := os.Remove(project.PIDFile(cwdDir)); err != nil {
			t.Fatal(err)
		}
	}
}

// Scope conflicts surface through dispatch with exit 1 — the invocation never
// reaches a spawn or an HTTP probe. (The refusal sentences themselves are
// pinned at the runX level, which owns the io.Writer.)
func TestDispatchLifecycle_ScopeConflicts(t *testing.T) {
	t.Setenv("GBOT_SUPERVISED", "")
	for _, invocation := range [][]string{
		{"--here", "--all", "start"},
		{"start", "--all"},
		{"restart", "--all"},
	} {
		code, handled := dispatchLifecycle(invocation, "18765")
		if !handled || code != 1 {
			t.Errorf("%v: (%d, %v), want (1, true)", invocation, code, handled)
		}
	}
}

// A HOME containing an unterminated glob class makes the scan's Glob pattern
// malformed: the scan reports the error instead of returning a silent
// partial listing.
func TestScanLiveInstances_GlobPatternError(t *testing.T) {
	t.Setenv("HOME", filepath.Join(t.TempDir(), "we[ird"))
	if _, err := scanLiveInstances(); err == nil {
		t.Error("scanLiveInstances with a glob-hostile HOME succeeded, want the pattern error")
	}
}
