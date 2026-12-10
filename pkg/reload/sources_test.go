package reload

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/config"
	ctxbuild "github.com/liuy/gbot/pkg/context"
	"github.com/liuy/gbot/pkg/memory/long"
)

// stampT0/stampT1 pin mtimes to fixed instants so tests never depend on
// time.Now or filesystem timestamp granularity.
var (
	stampT0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	stampT1 = stampT0.Add(time.Hour)
)

type sourcesEnv struct{ home, work string }

func newSourcesEnv(t *testing.T) *sourcesEnv {
	t.Helper()
	e := &sourcesEnv{home: t.TempDir(), work: t.TempDir()}
	t.Setenv("HOME", e.home)
	return e
}

func (e *sourcesEnv) write(t *testing.T, path, content string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	// Always Chtimes: filesystem mtime granularity would otherwise make
	// same-second writes indistinguishable from older stamps.
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
}

func (e *sourcesEnv) gbot(t *testing.T, name, content string, mtime time.Time) string {
	t.Helper()
	p := filepath.Join(e.home, ".gbot", name)
	e.write(t, p, content, mtime)
	return p
}

func (e *sourcesEnv) remove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove %s: %v", path, err)
	}
}

func ids(st Status) []string {
	out := make([]string, 0, len(st.Sources))
	for _, s := range st.Sources {
		out = append(out, string(s.ID))
	}
	return out
}

func row(t *testing.T, st Status, id SourceID) Source {
	t.Helper()
	for _, s := range st.Sources {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no row for %s in %v", id, ids(st))
	return Source{}
}

func TestSourceTracker_FullSetSynced(t *testing.T) {
	e := newSourcesEnv(t)
	e.gbot(t, "settings.json", `{"providers":[]}`, stampT0)
	e.gbot(t, "CLAUDE.md", "global claude", stampT0)
	e.gbot(t, "AGENTS.md", "global agents", stampT0)
	e.gbot(t, "SYSTEM.md", "system", stampT0)
	e.gbot(t, "SOUL.md", "soul", stampT0)
	e.write(t, filepath.Join(e.work, "CLAUDE.md"), "project claude", stampT0)
	e.write(t, filepath.Join(e.work, "AGENTS.md"), "project agents", stampT0)
	e.write(t, long.GetMemoryEntrypoint(e.work), "mem", stampT0)

	st := NewSourceTracker(e.work).Status()
	want := []string{"settings_json", "claude_md_global", "claude_md_project", "agents_md_global", "agents_md_project", "memory_md", "system_md", "soul_md"}
	wantMeta := map[SourceID][2]string{
		SrcSettingsJSON:  {"settings.json", "global"},
		SrcClaudeGlobal:  {"CLAUDE.md", "global"},
		SrcClaudeProject: {"CLAUDE.md", "project"},
		SrcAgentsGlobal:  {"AGENTS.md", "global"},
		SrcAgentsProject: {"AGENTS.md", "project"},
		SrcMemory:        {"MEMORY.md", "memory"},
		SrcSystem:        {"SYSTEM.md", "global"},
		SrcSoul:          {"SOUL.md", "global"},
	}
	got := ids(st)
	if len(got) != len(want) {
		t.Fatalf("ids = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ids = %v, want %v", got, want)
		}
		s := st.Sources[i]
		if s.State != StateSynced {
			t.Errorf("%s state = %q, want synced", want[i], s.State)
		}
		meta := wantMeta[s.ID]
		if s.Name != meta[0] || string(s.Scope) != meta[1] {
			t.Errorf("%s meta = %q/%q, want %q/%q", s.ID, s.Name, s.Scope, meta[0], meta[1])
		}
	}
	if st.Stale != 0 {
		t.Errorf("Stale = %d, want 0", st.Stale)
	}
	if p := row(t, st, SrcSettingsJSON).Paths; len(p) != 1 || p[0] != "~/.gbot/settings.json" {
		t.Errorf("settings_json paths = %v, want [~/.gbot/settings.json]", p)
	}
	if r := row(t, st, SrcMemory); r.Scope != ScopeMemory {
		t.Errorf("memory_md scope = %q, want memory", r.Scope)
	}
}

func TestSourceTracker_ColdStartNothingOnDisk(t *testing.T) {
	e := newSourcesEnv(t)
	st := NewSourceTracker(e.work).Status()
	wantIDs := []SourceID{SrcSettingsJSON, SrcMemory, SrcSystem, SrcSoul}
	wantStates := []SourceState{StateMissing, StateMissing, StateBuiltin, StateBuiltin}
	got := ids(st)
	if len(got) != len(wantIDs) {
		t.Fatalf("ids = %v, want %v", got, wantIDs)
	}
	for i, id := range wantIDs {
		if got[i] != string(id) {
			t.Fatalf("ids = %v, want %v", got, wantIDs)
		}
		r := row(t, st, id)
		if r.State != wantStates[i] {
			t.Errorf("%s state = %q, want %q", id, r.State, wantStates[i])
		}
		if r.Paths == nil || len(r.Paths) != 0 {
			t.Errorf("%s paths = %v (nil=%v), want empty non-nil []", id, r.Paths, r.Paths == nil)
		}
	}
	if st.Stale != 0 {
		t.Errorf("Stale = %d, want 0", st.Stale)
	}
	// Known ids with no emitted row take the default branch: ok with the
	// missing envelope, never ok=false (400) and never a panic.
	for _, id := range []SourceID{SrcClaudeProject, SrcAgentsGlobal} {
		c, ok := NewSourceTracker(e.work).Content(string(id))
		if !ok {
			t.Fatalf("Content(%q) ok = false, want true", id)
		}
		if c.ID != id || c.State != StateMissing || c.Content != "" {
			t.Errorf("Content(%q) = %+v, want {id, missing, \"\"}", id, c)
		}
	}
}

func TestSourceTracker_ModifiedMtimeIsStale(t *testing.T) {
	e := newSourcesEnv(t)
	p := filepath.Join(e.work, "CLAUDE.md")
	e.write(t, p, "v1 content", stampT0)
	tr := NewSourceTracker(e.work)

	e.write(t, p, "v2 content", stampT1)
	st := tr.Status()
	if r := row(t, st, SrcClaudeProject); r.State != StateStale {
		t.Errorf("claude_md_project state = %q, want stale", r.State)
	}
	if st.Stale != 1 {
		t.Errorf("Stale = %d, want 1", st.Stale)
	}
	if r := row(t, st, SrcSettingsJSON); r.State != StateMissing {
		t.Errorf("settings_json state = %q, want missing", r.State)
	}
}

func TestSourceTracker_SizeChangeIsStale(t *testing.T) {
	e := newSourcesEnv(t)
	p := filepath.Join(e.work, "CLAUDE.md")
	e.write(t, p, "v1", stampT0)
	tr := NewSourceTracker(e.work)

	e.write(t, p, "v22", stampT0) // new mtime NOT set: size differs only
	st := tr.Status()
	if r := row(t, st, SrcClaudeProject); r.State != StateStale {
		t.Errorf("claude_md_project state = %q, want stale (size change)", r.State)
	}
	if st.Stale != 1 {
		t.Errorf("Stale = %d, want 1", st.Stale)
	}
}

func TestSourceTracker_SameMtimeAndSizeIsSynced(t *testing.T) {
	e := newSourcesEnv(t)
	p := filepath.Join(e.work, "CLAUDE.md")
	e.write(t, p, "aaa\nbbb", stampT0)
	tr := NewSourceTracker(e.work)

	e.write(t, p, "xxx\nyyy", stampT0) // same length, same mtime, new bytes
	st := tr.Status()
	if r := row(t, st, SrcClaudeProject); r.State != StateSynced {
		t.Errorf("claude_md_project state = %q, want synced", r.State)
	}
	// Known limitation ruled by the user: same mtime + same size edits are
	// undetectable; this test pins that contract instead of "fixing" it.
	if st.Stale != 0 {
		t.Errorf("Stale = %d, want 0", st.Stale)
	}
}

func TestSourceTracker_VanishedProjectFileCountsStaleWithRow(t *testing.T) {
	e := newSourcesEnv(t)
	p := filepath.Join(e.work, "CLAUDE.md")
	e.write(t, p, "v1", stampT0)
	tr := NewSourceTracker(e.work)

	e.remove(t, p)
	st := tr.Status()
	r := row(t, st, SrcClaudeProject) // row() Fatalfs if the row vanished
	if r.State != StateStale {
		t.Errorf("claude_md_project state = %q, want stale", r.State)
	}
	wantPath := filepath.Join(e.work, "CLAUDE.md")
	if len(r.Paths) != 1 || r.Paths[0] != wantPath {
		t.Errorf("paths = %v, want [%s] (snapshot fallback, temp dir has no ~)", r.Paths, wantPath)
	}
	if st.Stale != 1 {
		t.Errorf("Stale = %d, want 1", st.Stale)
	}
	if c, ok := tr.Content(string(SrcClaudeProject)); !ok || c.State != StateStale || c.Content != "" {
		t.Errorf("Content = %+v ok=%v, want stale/empty/ok", c, ok)
	}
}

func TestSourceTracker_BlankFileHasNoRow(t *testing.T) {
	e := newSourcesEnv(t)
	p := filepath.Join(e.work, "CLAUDE.md")
	e.write(t, p, "   \n\t\n", stampT0) // blank from the very start
	tr := NewSourceTracker(e.work)

	st := tr.Status()
	for _, id := range ids(st) {
		if id == string(SrcClaudeProject) {
			t.Errorf("blank-only file must have no row, got %v", ids(st))
		}
	}
	if st.Stale != 0 {
		t.Errorf("Stale = %d, want 0", st.Stale)
	}

	// Loaded non-empty, then blanked: the row stays, stale, with no content —
	// the engine treats blank as absent, so "on disk" no longer matches
	// "loaded" regardless of mtime/size.
	e.write(t, p, "v1", stampT0)
	tr.Install(tr.Scan())
	e.write(t, p, "  \n\t ", stampT1)
	st = tr.Status()
	r := row(t, st, SrcClaudeProject)
	if r.State != StateStale {
		t.Errorf("blanked-after-load state = %q, want stale", r.State)
	}
	if st.Stale != 1 {
		t.Errorf("Stale = %d, want 1", st.Stale)
	}
	if c, ok := tr.Content(string(SrcClaudeProject)); !ok || c.Content != "" {
		t.Errorf("Content = %+v ok=%v, want empty content", c, ok)
	}
}

func TestSourceTracker_NewFileAfterLoadIsStale(t *testing.T) {
	e := newSourcesEnv(t)
	tr := NewSourceTracker(e.work)

	p := filepath.Join(e.work, "CLAUDE.md")
	e.write(t, p, "created later", stampT0)
	st := tr.Status()
	if r := row(t, st, SrcClaudeProject); r.State != StateStale {
		t.Errorf("newly created file state = %q, want stale", r.State)
	}
	if st.Stale != 1 {
		t.Errorf("Stale = %d, want 1", st.Stale)
	}
}

func TestSourceTracker_SystemSoulNeverStale(t *testing.T) {
	e := newSourcesEnv(t)
	tr := NewSourceTracker(e.work) // no SYSTEM/SOUL on disk → builtin

	st := tr.Status()
	if r := row(t, st, SrcSystem); r.State != StateBuiltin {
		t.Errorf("system_md = %q, want builtin", r.State)
	}
	if r := row(t, st, SrcSoul); r.State != StateBuiltin {
		t.Errorf("soul_md = %q, want builtin", r.State)
	}
	if st.Stale != 0 {
		t.Errorf("Stale = %d, want 0", st.Stale)
	}

	// Created without a Rescan: hot-read says synced even though the snapshot
	// never stamped them (engine reads these files on every API call).
	sys := e.gbot(t, "SYSTEM.md", "sys", stampT0)
	soul := e.gbot(t, "SOUL.md", "soul", stampT0)
	st = tr.Status()
	if r := row(t, st, SrcSystem); r.State != StateSynced {
		t.Errorf("system_md = %q, want synced after create (hot read)", r.State)
	}
	if r := row(t, st, SrcSoul); r.State != StateSynced {
		t.Errorf("soul_md = %q, want synced after create (hot read)", r.State)
	}
	if st.Stale != 0 {
		t.Errorf("Stale = %d, want 0 (never stale)", st.Stale)
	}

	e.write(t, soul, "soul v2", stampT1)
	if r := row(t, tr.Status(), SrcSoul); r.State != StateSynced {
		t.Errorf("soul_md = %q after edit, want synced (still hot)", r.State)
	}

	e.remove(t, sys)
	if r := row(t, tr.Status(), SrcSystem); r.State != StateBuiltin {
		t.Errorf("system_md = %q after delete, want builtin", r.State)
	}
}

func TestSourceTracker_SettingsDeletedIsStale(t *testing.T) {
	e := newSourcesEnv(t)
	user := e.gbot(t, "settings.json", `{"providers":[]}`, stampT0)
	tr := NewSourceTracker(e.work)

	e.remove(t, user)
	st := tr.Status()
	r := row(t, st, SrcSettingsJSON)
	if r.State != StateStale {
		t.Errorf("settings_json = %q, want stale", r.State)
	}
	if len(r.Paths) != 1 || r.Paths[0] != "~/.gbot/settings.json" {
		t.Errorf("paths = %v, want snapshot fallback [~/.gbot/settings.json]", r.Paths)
	}
	if st.Stale != 1 {
		t.Errorf("Stale = %d, want 1", st.Stale)
	}

	// Project settings present: paths lists both files; touching the project
	// file alone still flips the row stale.
	e.write(t, filepath.Join(e.work, ".gbot", "settings.json"), `{"providers":[]}`, stampT0)
	e.gbot(t, "settings.json", `{"providers":[]}`, stampT0)
	tr = NewSourceTracker(e.work)
	st = tr.Status()
	r = row(t, st, SrcSettingsJSON)
	if r.State != StateSynced {
		t.Fatalf("settings_json = %q, want synced before touch", r.State)
	}
	want := []string{"~/.gbot/settings.json", filepath.Join(e.work, ".gbot", "settings.json")}
	if len(r.Paths) != 2 || r.Paths[0] != want[0] || r.Paths[1] != want[1] {
		t.Errorf("paths = %v, want %v", r.Paths, want)
	}
	e.write(t, filepath.Join(e.work, ".gbot", "settings.json"), `{"providers":[]}`, stampT1)
	if r := row(t, tr.Status(), SrcSettingsJSON); r.State != StateStale {
		t.Errorf("project-file touch: settings_json = %q, want stale", r.State)
	}
}

func TestSourceTracker_MemoryDeletedIsStale(t *testing.T) {
	e := newSourcesEnv(t)
	mem := long.GetMemoryEntrypoint(e.work)
	e.write(t, mem, "# mem", stampT0)
	tr := NewSourceTracker(e.work)

	e.remove(t, mem)
	if c := tr.readContent(SrcMemory); c != "" {
		t.Errorf("readContent on a vanished memory file = %q, want \"\"", c)
	}
	st := tr.Status()
	r := row(t, st, SrcMemory)
	if r.State != StateStale {
		t.Errorf("memory_md = %q, want stale", r.State)
	}
	if len(r.Paths) != 1 || r.Paths[0] != displayPath(mem) {
		t.Errorf("paths = %v, want snapshot fallback [%s]", r.Paths, displayPath(mem))
	}
	if st.Stale != 1 {
		t.Errorf("Stale = %d, want 1", st.Stale)
	}
}

func TestSourceTracker_RescanClearsStale(t *testing.T) {
	e := newSourcesEnv(t)
	p := filepath.Join(e.work, "CLAUDE.md")
	e.write(t, p, "v1", stampT0)
	tr := NewSourceTracker(e.work)
	e.write(t, p, "v2", stampT1)
	if st := tr.Status(); st.Stale != 1 {
		t.Fatalf("Stale = %d, want 1 before rescan", st.Stale)
	}

	tr.Rescan()
	st := tr.Status()
	if r := row(t, st, SrcClaudeProject); r.State != StateSynced || st.Stale != 0 {
		t.Errorf("after Rescan: state %q stale %d, want synced/0", r.State, st.Stale)
	}
	// A fresh tracker built from the same disk state (a literal restart) also
	// reports synced: construction rescans, so no stale state can survive.
	if st := NewSourceTracker(e.work).Status(); st.Stale != 0 {
		t.Errorf("fresh tracker Stale = %d, want 0", st.Stale)
	}
	if r := row(t, NewSourceTracker(e.work).Status(), SrcClaudeProject); r.State != StateSynced {
		t.Errorf("fresh tracker claude_md_project = %q, want synced", r.State)
	}
}

func TestSourceTracker_ContentSettingsVerbatimAndProjectSection(t *testing.T) {
	e := newSourcesEnv(t)
	userRaw := "{\n  \"model\": \"t/m\"\n}\n"
	user := e.gbot(t, "settings.json", userRaw, stampT0)
	tr := NewSourceTracker(e.work)

	if c, ok := tr.Content(string(SrcSettingsJSON)); !ok || c.Content != userRaw {
		t.Errorf("user-only content = %q ok=%v, want verbatim %q", c.Content, ok, userRaw)
	}

	projRaw := "{\n    \"deep\": true\n}\n"
	proj := filepath.Join(e.work, ".gbot", "settings.json")
	e.write(t, proj, projRaw, stampT0)
	tr.Install(tr.Scan())
	want := userRaw + "\n\n--- " + filepath.Join(e.work, ".gbot", "settings.json") + " ---\n" + projRaw
	c, ok := tr.Content(string(SrcSettingsJSON))
	if !ok {
		t.Fatal("Content(settings_json) ok = false")
	}
	if !strings.HasPrefix(c.Content, userRaw) {
		t.Errorf("content must start with the user file bytes, got %q", c.Content)
	}
	if c.Content != want {
		t.Errorf("content = %q, want %q", c.Content, want)
	}

	// Boundary Len()==0: user file gone, project file present — no separator
	// may precede the section header.
	e.remove(t, user)
	if c := tr.readContent(SrcSettingsJSON); c != "--- "+filepath.Join(e.work, ".gbot", "settings.json")+" ---\n"+projRaw {
		t.Errorf("no-user-file content = %q, want bare section", c)
	}
	// Boundary Len()==1: a one-byte user file still earns its separator.
	oneByte := "{"
	e.write(t, user, oneByte, stampT1)
	if c := tr.readContent(SrcSettingsJSON); c != oneByte+"\n\n--- "+filepath.Join(e.work, ".gbot", "settings.json")+" ---\n"+projRaw {
		t.Errorf("one-byte user file content = %q, want %q", c, oneByte+"\n\n--- "+filepath.Join(e.work, ".gbot", "settings.json")+" ---\n"+projRaw)
	}
}

func TestSourceTracker_ContentBuiltinDefaults(t *testing.T) {
	e := newSourcesEnv(t)
	tr := NewSourceTracker(e.work)

	if c, ok := tr.Content(string(SrcSystem)); !ok || c.State != StateBuiltin || c.Content != ctxbuild.DefaultBasePrompt() {
		t.Errorf("system content = %+v ok=%v, want builtin default", c, ok)
	}
	if c, ok := tr.Content(string(SrcSoul)); !ok || c.State != StateBuiltin || c.Content != ctxbuild.DefaultSoulPrompt() {
		t.Errorf("soul content = %+v ok=%v, want builtin default", c, ok)
	}
}

func TestSourceTracker_ContentWalkMultiFile(t *testing.T) {
	e := newSourcesEnv(t)
	rootRaw := "# root claude"
	cwdRaw := "# cwd claude\nwith a second line"
	parent := filepath.Dir(e.work)
	e.write(t, filepath.Join(parent, "CLAUDE.md"), rootRaw, stampT0)
	e.write(t, filepath.Join(e.work, "CLAUDE.md"), cwdRaw, stampT0)
	tr := NewSourceTracker(e.work)

	c, ok := tr.Content(string(SrcClaudeProject))
	if !ok {
		t.Fatal("Content(claude_md_project) ok = false")
	}
	want := "--- " + filepath.Join(e.work, "CLAUDE.md") + " ---\n" + cwdRaw + "\n\n--- " + filepath.Join(parent, "CLAUDE.md") + " ---\n" + rootRaw
	if c.Content != want {
		t.Errorf("multi-file content = %q, want cwd section first: %q", c.Content, want)
	}

	// Single walk file: trimmed bytes of ContextFile.Content, no section header.
	e.remove(t, filepath.Join(parent, "CLAUDE.md"))
	tr.Install(tr.Scan())
	c, ok = tr.Content(string(SrcClaudeProject))
	if !ok {
		t.Fatal("Content(claude_md_project) ok = false")
	}
	if c.Content != cwdRaw || strings.Contains(c.Content, "---") {
		t.Errorf("single-file content = %q, want trimmed bytes without a section header", c.Content)
	}
}

func TestSourceTracker_ContentMissing(t *testing.T) {
	e := newSourcesEnv(t)
	tr := NewSourceTracker(e.work)
	c, ok := tr.Content(string(SrcMemory))
	if !ok {
		t.Fatal("Content(memory_md) ok = false")
	}
	if c.State != StateMissing || c.Content != "" {
		t.Errorf("content = %+v, want missing/empty", c)
	}
}

func TestSourceTracker_ContentUnknownID(t *testing.T) {
	e := newSourcesEnv(t)
	tr := NewSourceTracker(e.work)
	for _, id := range []string{"", "../../etc/passwd", "SYSTEM.md", "settings_json "} {
		if c, ok := tr.Content(id); ok {
			t.Errorf("Content(%q) ok = true with %+v, want ok=false", id, c)
		}
	}
	// Defensive defaults behind the knownSource guard: unreachable through
	// Content, pinned via direct calls so the branches stay covered.
	if got := tr.readContent("nope"); got != "" {
		t.Errorf("readContent(unknown) = %q, want \"\"", got)
	}
	if name, scope := sourceMeta("nope"); name != "" || scope != "" {
		t.Errorf("sourceMeta(unknown) = %q/%q, want \"\"/\"\"", name, scope)
	}
	// Helper contracts pinned directly (their public paths cannot express the
	// difference): sameStamps is path-sensitive; stampsOf keeps scanning after
	// an unreadable path; stampsByName never returns nil.
	t0 := stampT0
	if sameStamps(
		[]fileStamp{{Path: "/a", Mtime: t0, Size: 1}},
		[]fileStamp{{Path: "/b", Mtime: t0, Size: 1}},
	) {
		t.Error("sameStamps must compare paths")
	}
	if got := stampsOf(filepath.Join(t.TempDir(), "gone"), e.gbot(t, "stamps-of-probe.txt", "x", t0)); len(got) != 1 {
		t.Errorf("stampsOf([missing, existing]) = %d stamps, want 1 (scan continues past stat errors)", len(got))
	}
	if got := stampsByName(nil, "AGENTS.md"); got == nil || len(got) != 0 {
		t.Errorf("stampsByName(nil, name) = %v, want non-nil empty", got)
	}
}

func TestSourceTracker_ConcurrentStatusAndInstall(t *testing.T) {
	e := newSourcesEnv(t)
	e.gbot(t, "settings.json", `{"providers":[]}`, stampT0)
	e.write(t, filepath.Join(e.work, "CLAUDE.md"), "v1", stampT0)
	tr := NewSourceTracker(e.work)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				_ = tr.Status()
				tr.Install(tr.Scan())
			}
		})
	}
	wg.Wait()
}

func TestSourceTracker_BlankSystemIsBuiltin(t *testing.T) {
	e := newSourcesEnv(t)
	e.gbot(t, "SYSTEM.md", "  \n\t\n", stampT0) // whitespace-only = absent
	e.gbot(t, "SOUL.md", "# soul", stampT0)
	tr := NewSourceTracker(e.work)

	st := tr.Status()
	sys := row(t, st, SrcSystem)
	if sys.State != StateBuiltin {
		t.Errorf("blank SYSTEM.md state = %q, want builtin", sys.State)
	}
	if len(sys.Paths) != 0 {
		t.Errorf("blank SYSTEM.md paths = %v, want empty", sys.Paths)
	}
	soul := row(t, st, SrcSoul)
	if soul.State != StateSynced {
		t.Errorf("SOUL.md state = %q, want synced", soul.State)
	}
	if len(soul.Paths) != 1 || soul.Paths[0] != "~/.gbot/SOUL.md" {
		t.Errorf("SOUL.md paths = %v, want [~/.gbot/SOUL.md]", soul.Paths)
	}
	if st.Stale != 0 {
		t.Errorf("Stale = %d, want 0", st.Stale)
	}
	if c, ok := tr.Content(string(SrcSystem)); !ok || c.Content != ctxbuild.DefaultBasePrompt() {
		t.Errorf("blank SYSTEM.md content = %+v, want the builtin default", c)
	}
	// Trimmed bytes via LoadSoulFile — ==, not Contains: an untrimmed read
	// (raw file bytes) would still contain "# soul" and slip past.
	if c, ok := tr.Content(string(SrcSoul)); !ok || c.Content != "# soul" {
		t.Errorf("soul content = %q ok=%v, want exactly %q", c.Content, ok, "# soul")
	}

	// Non-blank again, no Rescan: hot-read flips to synced and the content is
	// the TrimSpace'd bytes — a leading/trailing-whitespace file must not leak
	// whitespace into the viewer.
	sysPath := e.gbot(t, "SYSTEM.md", "# sys", stampT1)
	st = tr.Status()
	if r := row(t, st, SrcSystem); r.State != StateSynced {
		t.Errorf("SYSTEM.md state = %q, want synced", r.State)
	}
	if c, ok := tr.Content(string(SrcSystem)); !ok || c.Content != "# sys" {
		t.Errorf("system content = %q ok=%v, want exactly %q", c.Content, ok, "# sys")
	}

	e.write(t, sysPath, "  \n\t\n", stampT1)
	if r := row(t, tr.Status(), SrcSystem); r.State != StateBuiltin {
		t.Errorf("re-blanked SYSTEM.md state = %q, want builtin", r.State)
	}
}

func TestSourceTracker_ContentMemoryAndAgents(t *testing.T) {
	e := newSourcesEnv(t)
	mem := long.GetMemoryEntrypoint(e.work)
	memRaw := "# mem\n\n- item  \n"
	e.write(t, mem, memRaw, stampT0)
	tr := NewSourceTracker(e.work)

	// Memory is a verbatim viewer: bytes untouched (trailing spaces, final
	// newline kept), unlike the walk sources.
	if c, ok := tr.Content(string(SrcMemory)); !ok || c.Content != memRaw {
		t.Errorf("memory content = %q ok=%v, want verbatim %q", c.Content, ok, memRaw)
	}

	agentsRaw := "  agents rules  \n"
	e.write(t, filepath.Join(e.work, "AGENTS.md"), agentsRaw, stampT0)
	tr.Install(tr.Scan())
	if c, ok := tr.Content(string(SrcAgentsProject)); !ok {
		t.Fatal("Content(agents_md_project) ok = false")
	} else if c.Content != strings.TrimSpace(agentsRaw) {
		t.Errorf("agents content = %q, want trimmed %q", c.Content, strings.TrimSpace(agentsRaw))
	} else if strings.Contains(c.Content, "---") {
		t.Errorf("single walk file must not carry a section header, got %q", c.Content)
	}

	parent := filepath.Dir(e.work)
	parentRaw := "# parent agents"
	e.write(t, filepath.Join(parent, "AGENTS.md"), parentRaw, stampT0)
	tr.Install(tr.Scan())
	c, ok := tr.Content(string(SrcAgentsProject))
	if !ok {
		t.Fatal("Content(agents_md_project) ok = false")
	}
	want := "--- " + filepath.Join(e.work, "AGENTS.md") + " ---\n" + strings.TrimSpace(agentsRaw) + "\n\n--- " + filepath.Join(parent, "AGENTS.md") + " ---\n" + parentRaw
	if c.Content != want {
		t.Errorf("two-section content = %q, want %q", c.Content, want)
	}

	// Global AGENTS.md alone: one section, trimmed bytes.
	e.remove(t, filepath.Join(e.work, "AGENTS.md"))
	e.remove(t, filepath.Join(parent, "AGENTS.md"))
	e.gbot(t, "AGENTS.md", agentsRaw, stampT0)
	tr.Install(tr.Scan())
	if c, ok := tr.Content(string(SrcAgentsGlobal)); !ok {
		t.Fatal("Content(agents_md_global) ok = false")
	} else if c.Content != strings.TrimSpace(agentsRaw) || strings.Contains(c.Content, "---") {
		t.Errorf("global agents content = %q, want trimmed single section", c.Content)
	}

	// Global CLAUDE.md alongside it: same trimmed-bytes semantics on the
	// claude_md_global id.
	e.gbot(t, "CLAUDE.md", "# global claude", stampT0)
	tr.Install(tr.Scan())
	if c, ok := tr.Content(string(SrcClaudeGlobal)); !ok {
		t.Fatal("Content(claude_md_global) ok = false")
	} else if c.Content != "# global claude" {
		t.Errorf("global claude content = %q, want %q", c.Content, "# global claude")
	}
}

func TestSourceTracker_NoHomeLeavesGlobalSourcesUnstamped(t *testing.T) {
	work := t.TempDir()
	// Relative-path traps: with the ConfigDir error ignored,
	// filepath.Join("", "SYSTEM.md") = "SYSTEM.md" would stat these against
	// the process cwd and report synced rows for files that are not ~/.gbot's.
	e := &sourcesEnv{home: "", work: work}
	e.write(t, filepath.Join(work, "SYSTEM.md"), "trap system", stampT0)
	e.write(t, filepath.Join(work, "settings.json"), "{}", stampT0)
	e.write(t, filepath.Join(work, ".gbot", "settings.json"), `{"providers":[]}`, stampT0)
	t.Chdir(work)
	t.Setenv("HOME", "")

	tr := NewSourceTracker(work)
	st := tr.Status()
	s := row(t, st, SrcSettingsJSON)
	if s.State != StateSynced {
		t.Errorf("settings_json = %q, want synced (project file on disk)", s.State)
	}
	want := []string{filepath.Join(work, ".gbot", "settings.json")}
	if len(s.Paths) != 1 || s.Paths[0] != want[0] {
		t.Errorf("settings_json paths = %v, want exactly %v", s.Paths, want)
	}
	for _, id := range []SourceID{SrcSystem, SrcSoul} {
		if r := row(t, st, id); r.State != StateBuiltin || len(r.Paths) != 0 {
			t.Errorf("%s = %q paths %v, want builtin with no paths (ConfigDir guard)", id, r.State, r.Paths)
		}
	}
	if st.Stale != 0 {
		t.Errorf("Stale = %d, want 0", st.Stale)
	}
	// Scan must keep the SYSTEM/SOUL keys present (non-nil, even when unstamped):
	// the pre-seeded empty stamps are what keeps the snap shape stable without
	// a HOME.
	snap := tr.Scan()
	if snap[SrcSystem] == nil || snap[SrcSoul] == nil {
		t.Errorf("Scan() with no HOME: system/soul stamps nil (%v/%v), want non-nil empty", snap[SrcSystem], snap[SrcSoul])
	}
	if _, err := config.ConfigDir(); err == nil {
		t.Fatal("precondition: empty HOME must make config.ConfigDir fail")
	}
}

// ---------------------------------------------------------------------------
// skills source
// ---------------------------------------------------------------------------

// skill lays out <skillsDir>/<name>/SKILL.md and returns the SKILL.md path
// (the skill DIR is that path's parent, which is what the fingerprint names).
func (e *sourcesEnv) skill(t *testing.T, skillsDir, name, content string, mtime time.Time) string {
	t.Helper()
	p := filepath.Join(skillsDir, name, "SKILL.md")
	e.write(t, p, content, mtime)
	return p
}

func (e *sourcesEnv) userSkillsDir() string { return filepath.Join(e.home, ".gbot", "skills") }
func (e *sourcesEnv) projSkillsDir() string { return filepath.Join(e.work, ".gbot", "skills") }

func TestSourceTracker_SkillsRowSyncedWithBothLevels(t *testing.T) {
	e := newSourcesEnv(t)
	e.skill(t, e.userSkillsDir(), "taste-skill", "user skill", stampT0)
	e.skill(t, e.projSkillsDir(), "proj-skill", "project skill", stampT0)
	tr := NewSourceTracker(e.work)

	st := tr.Status()
	r := row(t, st, SrcSkills)
	if r.State != StateSynced {
		t.Errorf("skills state = %q, want synced", r.State)
	}
	if r.Name != "skills" {
		t.Errorf("skills name = %q, want skills", r.Name)
	}
	// A cross-level row carries no scope: the level belongs to the listing
	// entries inside the content view, never to the row.
	if r.Scope != "" {
		t.Errorf("skills scope = %q, want empty", r.Scope)
	}
	if st.Stale != 0 {
		t.Errorf("Stale = %d, want 0", st.Stale)
	}
	// newSourcesEnv creates home before work, so the user dir sorts first.
	want := []string{"~/.gbot/skills", filepath.Join(e.work, ".gbot", "skills")}
	if len(r.Paths) != 2 || r.Paths[0] != want[0] || r.Paths[1] != want[1] {
		t.Errorf("skills paths = %v, want the level roots %v", r.Paths, want)
	}
}

func TestSourceTracker_SkillsNewDirIsStale(t *testing.T) {
	e := newSourcesEnv(t)
	e.skill(t, e.userSkillsDir(), "alpha", "a", stampT0)
	tr := NewSourceTracker(e.work)

	e.skill(t, e.userSkillsDir(), "beta", "b", stampT0)
	st := tr.Status()
	if r := row(t, st, SrcSkills); r.State != StateStale {
		t.Errorf("skills state after a new skill dir = %q, want stale", r.State)
	}
	if st.Stale != 1 {
		t.Errorf("Stale = %d, want 1", st.Stale)
	}
}

func TestSourceTracker_SkillsProjectLevelDirIsStale(t *testing.T) {
	e := newSourcesEnv(t)
	e.skill(t, e.userSkillsDir(), "alpha", "a", stampT0)
	tr := NewSourceTracker(e.work)

	e.skill(t, e.projSkillsDir(), "proj-skill", "p", stampT0)
	if r := row(t, tr.Status(), SrcSkills); r.State != StateStale {
		t.Errorf("skills state after a new PROJECT skill dir = %q, want stale", r.State)
	}
}

func TestSourceTracker_SkillsEditedSkillMDIsStale(t *testing.T) {
	e := newSourcesEnv(t)
	md := e.skill(t, e.userSkillsDir(), "alpha", "v1", stampT0)
	tr := NewSourceTracker(e.work)

	// Same size, new mtime: the mtime half of the stamp is what flips the row
	// here, so a fingerprint that ignored it would stay synced.
	e.write(t, md, "v2", stampT1)
	if r := row(t, tr.Status(), SrcSkills); r.State != StateStale {
		t.Errorf("skills state after a SKILL.md edit = %q, want stale", r.State)
	}
}

func TestSourceTracker_SkillsRemovedDirIsStale(t *testing.T) {
	e := newSourcesEnv(t)
	e.skill(t, e.userSkillsDir(), "alpha", "a", stampT0)
	betaMD := e.skill(t, e.userSkillsDir(), "beta", "b", stampT0)
	tr := NewSourceTracker(e.work)

	if err := os.RemoveAll(filepath.Dir(betaMD)); err != nil {
		t.Fatalf("remove skill dir: %v", err)
	}
	st := tr.Status()
	if r := row(t, st, SrcSkills); r.State != StateStale {
		t.Errorf("skills state after a removed skill dir = %q, want stale", r.State)
	}
	if st.Stale != 1 {
		t.Errorf("Stale = %d, want 1", st.Stale)
	}
	// A removed skill is a change the engine has not applied yet, so it must
	// appear by name — the baseline stamp is the only place that name survives.
	c, ok := tr.Content(string(SrcSkills))
	if !ok {
		t.Fatal("Content(skills) ok = false")
	}
	if c.Skills == nil {
		t.Fatal("Content(skills) has no structured section while the row is stale")
	}
	want := []SkillChange{{Name: "beta", Scope: "global"}}
	if !reflect.DeepEqual(c.Skills.Changed, want) {
		t.Errorf("changed = %+v, want %+v", c.Skills.Changed, want)
	}
	if c.Skills.Unchanged != 1 || c.Skills.Total != 2 {
		t.Errorf("unchanged/total = %d/%d, want 1/2 (total is the union of loaded and on-disk)", c.Skills.Unchanged, c.Skills.Total)
	}
}

// Every loaded skill gone: the row must survive the empty scan (the engine
// still holds the old skills) with the snapshot's level roots as its paths,
// and the delta must name every removed skill.
func TestSourceTracker_SkillsAllRemovedKeepsRowWithBaselineDelta(t *testing.T) {
	e := newSourcesEnv(t)
	e.skill(t, e.userSkillsDir(), "alpha", "a", stampT0)
	e.skill(t, e.userSkillsDir(), "beta", "b", stampT0)
	e.skill(t, e.projSkillsDir(), "proj-skill", "p", stampT0)
	tr := NewSourceTracker(e.work)

	if err := os.RemoveAll(e.userSkillsDir()); err != nil {
		t.Fatalf("remove user skills dir: %v", err)
	}
	if err := os.RemoveAll(e.projSkillsDir()); err != nil {
		t.Fatalf("remove project skills dir: %v", err)
	}
	st := tr.Status()
	r := row(t, st, SrcSkills) // row() Fatalfs if the row vanished with the dirs
	if r.State != StateStale {
		t.Errorf("skills state after every skill dir vanished = %q, want stale", r.State)
	}
	if st.Stale != 1 {
		t.Errorf("Stale = %d, want 1", st.Stale)
	}
	wantPaths := []string{"~/.gbot/skills", filepath.Join(e.work, ".gbot", "skills")}
	if len(r.Paths) != len(wantPaths) || r.Paths[0] != wantPaths[0] || r.Paths[1] != wantPaths[1] {
		t.Errorf("skills paths = %v, want the snapshot level roots %v", r.Paths, wantPaths)
	}
	c, ok := tr.Content(string(SrcSkills))
	if !ok || c.Skills == nil {
		t.Fatalf("Content(skills) = %+v ok=%v, want the structured section", c, ok)
	}
	want := []SkillChange{{Name: "alpha", Scope: "global"}, {Name: "beta", Scope: "global"}, {Name: "proj-skill", Scope: "project"}}
	if !reflect.DeepEqual(c.Skills.Changed, want) {
		t.Errorf("changed = %+v, want %+v", c.Skills.Changed, want)
	}
	if c.Skills.Unchanged != 0 || c.Skills.Total != 3 {
		t.Errorf("unchanged/total = %d/%d, want 0/3 (total = the baseline count)", c.Skills.Unchanged, c.Skills.Total)
	}
	if c.State != StateStale {
		t.Errorf("content state = %q, want stale", c.State)
	}
}

// One scan that adds, edits and removes: all three land in Changed, in path
// order — the removed entry sorts by the path it had in the baseline. The
// removed name sorts BEFORE the added one on purpose: each diff walk yields
// a sorted run, and this inversion is what forces the merge sort — with the
// roles swapped the concatenation is already ordered and the sort survives.
func TestSourceTracker_SkillsDeltaMixedAddEditRemoveIsSorted(t *testing.T) {
	e := newSourcesEnv(t)
	alphaMD := e.skill(t, e.userSkillsDir(), "alpha", "v1", stampT0)
	e.skill(t, e.userSkillsDir(), "keep", "k", stampT0)
	betaMD := e.skill(t, e.userSkillsDir(), "beta", "z", stampT0)
	tr := NewSourceTracker(e.work)

	e.skill(t, e.userSkillsDir(), "zeta", "a", stampT0) // added
	e.write(t, betaMD, "v2", stampT1)                   // edited
	if err := os.RemoveAll(filepath.Dir(alphaMD)); err != nil {
		t.Fatalf("remove alpha: %v", err)
	}
	c, ok := tr.Content(string(SrcSkills))
	if !ok || c.Skills == nil {
		t.Fatalf("Content(skills) = %+v ok=%v, want the structured section", c, ok)
	}
	want := []SkillChange{{Name: "alpha", Scope: "global"}, {Name: "beta", Scope: "global"}, {Name: "zeta", Scope: "global"}}
	if !reflect.DeepEqual(c.Skills.Changed, want) {
		t.Errorf("changed = %+v, want path-sorted %+v", c.Skills.Changed, want)
	}
	if c.Skills.Unchanged != 1 || c.Skills.Total != 4 {
		t.Errorf("unchanged/total = %d/%d, want 1/4", c.Skills.Unchanged, c.Skills.Total)
	}
}

// The Changed order is part of the wire contract, and the two diff walks each
// yield a sorted run whose concatenation need not be: an unsorted result would
// still pass a small case by luck, so eight skills created in reverse order
// pin it beyond any accidental ordering.
func TestSourceTracker_SkillsDeltaChangedIsPathSorted(t *testing.T) {
	e := newSourcesEnv(t)
	names := []string{"zulu", "yankee", "xray", "whiskey", "victor", "uniform", "tango", "sierra"}
	var mds []string
	for _, n := range names {
		mds = append(mds, e.skill(t, e.userSkillsDir(), n, "v1", stampT0))
	}
	tr := NewSourceTracker(e.work)
	for _, md := range mds {
		e.write(t, md, "v2", stampT1)
	}
	c, ok := tr.Content(string(SrcSkills))
	if !ok || c.Skills == nil {
		t.Fatalf("Content(skills) = %+v ok=%v, want the structured section", c, ok)
	}
	wantNames := slices.Clone(names)
	slices.Sort(wantNames)
	want := make([]SkillChange, 0, len(wantNames))
	for _, n := range wantNames {
		want = append(want, SkillChange{Name: n, Scope: "global"})
	}
	if !reflect.DeepEqual(c.Skills.Changed, want) {
		t.Errorf("changed = %+v, want path-sorted %+v", c.Skills.Changed, want)
	}
	if c.Skills.Total != 8 || c.Skills.Unchanged != 0 {
		t.Errorf("total/unchanged = %d/%d, want 8/0", c.Skills.Total, c.Skills.Unchanged)
	}
}

func TestSourceTracker_SkillsProjectOnlyNoUserDir(t *testing.T) {
	e := newSourcesEnv(t)
	// No ~/.gbot/skills at all: a missing level must not stop the scan, the
	// project level behind it still counts.
	e.skill(t, e.projSkillsDir(), "proj-skill", "p", stampT0)
	r := row(t, NewSourceTracker(e.work).Status(), SrcSkills)
	want := filepath.Join(e.work, ".gbot", "skills")
	if len(r.Paths) != 1 || r.Paths[0] != want {
		t.Errorf("skills paths = %v, want [%s]", r.Paths, want)
	}
}

func TestSourceTracker_SkillsDirWithoutSkillMDDoesNotStopScan(t *testing.T) {
	e := newSourcesEnv(t)
	// ReadDir is sorted, so the SKILL.md-less dir is visited first: skipping it
	// must not end the entry scan.
	if err := os.MkdirAll(filepath.Join(e.userSkillsDir(), "a-no-md"), 0o755); err != nil {
		t.Fatalf("mkdir a-no-md: %v", err)
	}
	e.skill(t, e.userSkillsDir(), "b-skill", "b", stampT0)
	r := row(t, NewSourceTracker(e.work).Status(), SrcSkills)
	if len(r.Paths) != 1 || r.Paths[0] != "~/.gbot/skills" {
		t.Errorf("skills paths = %v, want [~/.gbot/skills]", r.Paths)
	}
}

// The loader refuses to read an SKILL.md over 1 MiB (pkg/skills/loader.go:291),
// so such a dir is never a loaded skill: fingerprinting it would leave the row
// permanently stale over a change reload can never apply. The boundary is the
// loader's `>` — exactly 1 MiB is still a skill.
func TestSourceTracker_SkillsOversizedSkillMDIsNotFingerprinted(t *testing.T) {
	e := newSourcesEnv(t)
	e.skill(t, e.userSkillsDir(), "huge", strings.Repeat("x", (1<<20)+1), stampT0)
	e.skill(t, e.userSkillsDir(), "exact", strings.Repeat("y", 1<<20), stampT0)
	tr := NewSourceTracker(e.work)

	r := row(t, tr.Status(), SrcSkills)
	if len(r.Paths) != 1 || r.Paths[0] != "~/.gbot/skills" {
		t.Errorf("skills paths = %v, want [~/.gbot/skills] (only the 1 MiB skill counts)", r.Paths)
	}
	c, ok := tr.Content(string(SrcSkills))
	if !ok || c.Skills == nil {
		t.Fatalf("Content(skills) = %+v ok=%v, want the structured section", c, ok)
	}
	if c.Skills.Total != 1 || c.Skills.Unchanged != 1 || len(c.Skills.Changed) != 0 {
		t.Errorf("delta = %+v, want 1 total / 1 unchanged / 0 changed", c.Skills)
	}
}

// A working dir symlinked onto one of its own ancestors puts the same physical
// skills dir in the level list twice under two spellings. The loader dedups by
// resolved identity (pkg/skills/loader.go:322); the fingerprint must agree, or
// every count in the delta doubles.
func TestSourceTracker_SkillsSymlinkedLevelCountsOnce(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	work := filepath.Join(base, "link")
	if err := os.Symlink(base, work); err != nil {
		t.Fatalf("symlink work dir: %v", err)
	}
	e := &sourcesEnv{home: base, work: work}
	e.skill(t, filepath.Join(base, ".gbot", "skills"), "alpha", "a", stampT0)
	tr := NewSourceTracker(work)

	r := row(t, tr.Status(), SrcSkills)
	if len(r.Paths) != 1 || r.Paths[0] != "~/.gbot/skills" {
		t.Errorf("skills paths = %v, want [~/.gbot/skills] (the symlinked level deduped)", r.Paths)
	}
	c, ok := tr.Content(string(SrcSkills))
	if !ok || c.Skills == nil {
		t.Fatalf("Content(skills) = %+v ok=%v, want the structured section", c, ok)
	}
	if c.Skills.Total != 1 || c.Skills.Unchanged != 1 || len(c.Skills.Changed) != 0 {
		t.Errorf("delta = %+v, want 1 total / 1 unchanged / 0 changed", c.Skills)
	}
}

func TestSourceTracker_SkillsSizeOnlyEditIsStale(t *testing.T) {
	e := newSourcesEnv(t)
	md := e.skill(t, e.userSkillsDir(), "alpha", "v1", stampT0)
	tr := NewSourceTracker(e.work)

	// Same mtime, longer bytes: the size half of the stamp is what flips it.
	e.write(t, md, "v1111", stampT0)
	st := tr.Status()
	if r := row(t, st, SrcSkills); r.State != StateStale {
		t.Errorf("skills state after a size-only SKILL.md edit = %q, want stale", r.State)
	}
	c, ok := tr.Content(string(SrcSkills))
	if !ok || c.Skills == nil {
		t.Fatalf("Content(skills) = %+v ok=%v, want the structured section", c, ok)
	}
	want := []SkillChange{{Name: "alpha", Scope: "global"}}
	if !reflect.DeepEqual(c.Skills.Changed, want) {
		t.Errorf("changed = %+v, want %+v", c.Skills.Changed, want)
	}
}

// The loader's upward walk stops at HOME: every level between cwd and HOME
// counts, HOME's own dir counts once (it is also the user level), and an
// ancestor of HOME never does. The three levels below land in a different
// order walking than sorting, which is what pins the sort.
func TestSourceTracker_SkillsProjectLevelsStopAtHome(t *testing.T) {
	outer := t.TempDir()
	home := filepath.Join(outer, "home")
	work := filepath.Join(home, "proj", "work")
	for _, d := range []string{home, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", home)
	e := &sourcesEnv{home: home, work: work}
	e.skill(t, e.userSkillsDir(), "user", "u", stampT0)
	e.skill(t, filepath.Join(home, "proj", ".gbot", "skills"), "mid", "m", stampT0)
	e.skill(t, filepath.Join(work, ".gbot", "skills"), "deep", "d", stampT0)
	e.skill(t, filepath.Join(outer, ".gbot", "skills"), "ancestor", "a", stampT0)

	r := row(t, NewSourceTracker(work).Status(), SrcSkills)
	// HOME is <outer>/home, so the two project levels display under ~ too.
	want := []string{
		"~/.gbot/skills",
		"~/proj/.gbot/skills",
		"~/proj/work/.gbot/skills",
	}
	if len(r.Paths) != len(want) || r.Paths[0] != want[0] || r.Paths[1] != want[1] || r.Paths[2] != want[2] {
		t.Fatalf("skills paths = %v, want %v", r.Paths, want)
	}
}

// cwd == HOME is the loader's other quirk, mirrored exactly: the walk only
// stops when its PARENT is HOME, so from HOME itself it keeps going upward and
// an ancestor's .gbot/skills is a project level.
func TestSourceTracker_SkillsCwdIsHomeWalkContinuesAboveHome(t *testing.T) {
	outer := t.TempDir()
	home := filepath.Join(outer, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", home)
	e := &sourcesEnv{home: home, work: home}
	e.skill(t, e.userSkillsDir(), "user", "u", stampT0)
	e.skill(t, filepath.Join(outer, ".gbot", "skills"), "ancestor", "a", stampT0)

	r := row(t, NewSourceTracker(home).Status(), SrcSkills)
	want := []string{
		filepath.Join(outer, ".gbot", "skills"),
		"~/.gbot/skills",
	}
	if len(r.Paths) != len(want) || r.Paths[0] != want[0] || r.Paths[1] != want[1] {
		t.Fatalf("skills paths = %v, want %v", r.Paths, want)
	}
}

func TestSourceTracker_SkillsDisabledAndNonSkillDirsNeverCount(t *testing.T) {
	e := newSourcesEnv(t)
	// The .disabled marker dir is state: neither it nor anything parked under
	// it is fingerprinted as a skill.
	e.skill(t, filepath.Join(e.userSkillsDir(), ".disabled"), "retired", "x", stampT0)
	// Even a SKILL.md directly inside .disabled/ is state, not a skill.
	e.write(t, filepath.Join(e.userSkillsDir(), ".disabled", "SKILL.md"), "marker", stampT0)
	e.write(t, filepath.Join(e.userSkillsDir(), "notes.txt"), "not a skill", stampT0)
	if err := os.MkdirAll(filepath.Join(e.userSkillsDir(), "no-skill-md"), 0o755); err != nil {
		t.Fatalf("mkdir no-skill-md: %v", err)
	}
	// A symlink is not a dir entry to os.ReadDir, and the loader skips it for
	// the same reason — so it must stay unfingerprinted too.
	e.skill(t, filepath.Join(e.home, "elsewhere"), "real", "r", stampT0)
	if err := os.Symlink(filepath.Join(e.home, "elsewhere", "real"), filepath.Join(e.userSkillsDir(), "linked")); err != nil {
		t.Fatalf("symlink skill dir: %v", err)
	}
	tr := NewSourceTracker(e.work)

	st := tr.Status()
	for _, id := range ids(st) {
		if id == string(SrcSkills) {
			t.Errorf("disabled/plain dirs must not emit a skills row, got %v", ids(st))
		}
	}
	if st.Stale != 0 {
		t.Errorf("Stale = %d, want 0", st.Stale)
	}

	// A real skill dir later on does count.
	e.skill(t, e.userSkillsDir(), "alpha", "a", stampT0)
	if r := row(t, tr.Status(), SrcSkills); r.State != StateStale {
		t.Errorf("skills state after a real skill dir = %q, want stale", r.State)
	}
}

func TestSourceTracker_SkillsNoSkillsEmitNoRow(t *testing.T) {
	e := newSourcesEnv(t)
	tr := NewSourceTracker(e.work)

	st := tr.Status()
	for _, id := range ids(st) {
		if id == string(SrcSkills) {
			t.Errorf("no skills on disk must emit no row, got %v", ids(st))
		}
	}
	if st.Stale != 0 {
		t.Errorf("Stale = %d, want 0", st.Stale)
	}
	c, ok := tr.Content(string(SrcSkills))
	if !ok {
		t.Fatal("Content(skills) ok = false for a known id")
	}
	if c.State != StateMissing || c.Content != "" || c.Skills != nil {
		t.Errorf("Content(skills) = %+v, want missing/empty/no section", c)
	}
}

// A project inside HOME: the loader's upward walk ends at HOME and re-adds
// the user skills dir. The fingerprint must count that dir once — a doubled
// entry would double every count in the delta view.
func TestSourceTracker_SkillsHomeWalkCountsUserDirOnce(t *testing.T) {
	home := t.TempDir()
	work := filepath.Join(home, "proj", "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatalf("mkdir work: %v", err)
	}
	t.Setenv("HOME", home)
	e := &sourcesEnv{home: home, work: work}
	e.skill(t, e.userSkillsDir(), "alpha", "a", stampT0)
	tr := NewSourceTracker(work)

	st := tr.Status()
	r := row(t, st, SrcSkills)
	if r.State != StateSynced {
		t.Errorf("skills state = %q, want synced", r.State)
	}
	if len(r.Paths) != 1 || r.Paths[0] != "~/.gbot/skills" {
		t.Errorf("skills paths = %v, want [~/.gbot/skills]", r.Paths)
	}
	c, ok := tr.Content(string(SrcSkills))
	if !ok || c.Skills == nil {
		t.Fatalf("Content(skills) = %+v ok=%v, want the structured section", c, ok)
	}
	if c.Skills.Total != 1 || c.Skills.Unchanged != 1 || len(c.Skills.Changed) != 0 {
		t.Errorf("delta = %+v, want 1 total / 1 unchanged / 0 changed", c.Skills)
	}
}

func TestSourceTracker_SkillsContentDeltaNewSkill(t *testing.T) {
	e := newSourcesEnv(t)
	e.skill(t, e.userSkillsDir(), "alpha", "a", stampT0)
	e.skill(t, e.userSkillsDir(), "beta", "b", stampT0)
	tr := NewSourceTracker(e.work)

	e.skill(t, e.userSkillsDir(), "gamma", "g", stampT0)
	c, ok := tr.Content(string(SrcSkills))
	if !ok {
		t.Fatal("Content(skills) ok = false")
	}
	if c.Skills == nil {
		t.Fatal("Content(skills) has no structured section")
	}
	want := []SkillChange{{Name: "gamma", Scope: "global"}}
	if !reflect.DeepEqual(c.Skills.Changed, want) {
		t.Errorf("changed = %+v, want %+v", c.Skills.Changed, want)
	}
	if c.Skills.Unchanged != 2 || c.Skills.Total != 3 {
		t.Errorf("unchanged/total = %d/%d, want 2/3", c.Skills.Unchanged, c.Skills.Total)
	}
	if c.State != StateStale {
		t.Errorf("state = %q, want stale", c.State)
	}
	// The delta view replaces the text body: no file bytes for skills.
	if c.Content != "" {
		t.Errorf("content = %q, want empty for the skills id", c.Content)
	}
}

func TestSourceTracker_SkillsContentDeltaEditedAndProjectScope(t *testing.T) {
	e := newSourcesEnv(t)
	md := e.skill(t, e.userSkillsDir(), "alpha", "v1", stampT0)
	e.skill(t, e.userSkillsDir(), "beta", "b", stampT0)
	tr := NewSourceTracker(e.work)

	e.write(t, md, "v2", stampT1)
	e.skill(t, e.projSkillsDir(), "proj-skill", "p", stampT0)
	c, ok := tr.Content(string(SrcSkills))
	if !ok {
		t.Fatal("Content(skills) ok = false")
	}
	if c.Skills == nil {
		t.Fatal("Content(skills) has no structured section")
	}
	// Sorted by path: the user dir (created first by newSourcesEnv) precedes
	// the project dir.
	want := []SkillChange{{Name: "alpha", Scope: "global"}, {Name: "proj-skill", Scope: "project"}}
	if !reflect.DeepEqual(c.Skills.Changed, want) {
		t.Errorf("changed = %+v, want %+v", c.Skills.Changed, want)
	}
	if c.Skills.Unchanged != 1 || c.Skills.Total != 3 {
		t.Errorf("unchanged/total = %d/%d, want 1/3", c.Skills.Unchanged, c.Skills.Total)
	}
}

func TestSourceTracker_SkillsContentAllSynced(t *testing.T) {
	e := newSourcesEnv(t)
	e.skill(t, e.userSkillsDir(), "alpha", "a", stampT0)
	e.skill(t, e.userSkillsDir(), "beta", "b", stampT0)
	e.skill(t, e.projSkillsDir(), "gamma", "g", stampT0)
	tr := NewSourceTracker(e.work)

	c, ok := tr.Content(string(SrcSkills))
	if !ok {
		t.Fatal("Content(skills) ok = false")
	}
	if c.Skills == nil {
		t.Fatal("Content(skills) has no structured section for a synced row")
	}
	if !reflect.DeepEqual(c.Skills.Changed, []SkillChange{}) {
		t.Errorf("changed = %+v, want empty non-nil", c.Skills.Changed)
	}
	if c.Skills.Unchanged != 3 || c.Skills.Total != 3 {
		t.Errorf("unchanged/total = %d/%d, want 3/3", c.Skills.Unchanged, c.Skills.Total)
	}
	if c.State != StateSynced {
		t.Errorf("state = %q, want synced", c.State)
	}
}
