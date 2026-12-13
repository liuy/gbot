package context

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/memory/long"
)

func baseRefreshInputs() RefreshInputs {
	return RefreshInputs{
		WorkingDir:   "/w",
		ProjectDir:   "/p",
		SkillListing: "- alpha — runs checks",
		MemoryDir:    "/m",
		Runtime: RuntimeInfoSnapshot{
			Host: "h", OS: "Ubuntu 22.04 (amd64)", Shell: "/bin/zsh",
			GoVer: "go1.27", RepoRoot: "/repo",
		},
		Global: []ContextFile{{Path: "/home/.gbot/CLAUDE.md", Content: "global ctx"}},
		Project: []ContextFile{
			{Path: "/w/CLAUDE.md", Content: "project ctx", Depth: 0},
			{Path: "/CLAUDE.md", Content: "root ctx", Depth: 2},
		},
	}
}

// The signature is the rebuild gate: identical inputs must serialize
// identically, and every input the build reads must move it — anything less
// is a silent stale prompt. MemoryDir is the declared exception: it is a
// closure constant, not a change signal.
func TestRefreshInputs_SignatureStableAndSensitive(t *testing.T) {
	a, b := baseRefreshInputs(), baseRefreshInputs()
	if a.Signature() != b.Signature() {
		t.Fatal("identical inputs produced different signatures (precondition)")
	}

	cases := []struct {
		name  string
		mutcb func(in *RefreshInputs)
	}{
		{"claudeMd content", func(in *RefreshInputs) { in.Global[0].Content = "edited global ctx" }},
		{"project file content", func(in *RefreshInputs) { in.Project[1].Content = "edited root ctx" }},
		{"project file added", func(in *RefreshInputs) {
			in.Project = append(in.Project, ContextFile{Path: "/w/AGENTS.md", Content: "agents ctx"})
		}},
		{"skillListing", func(in *RefreshInputs) { in.SkillListing = "- beta — files results" }},
		{"repoRoot", func(in *RefreshInputs) { in.Runtime.RepoRoot = "/other-repo" }},
		{"hostname", func(in *RefreshInputs) { in.Runtime.Host = "other-host" }},
		{"os", func(in *RefreshInputs) { in.Runtime.OS = "macOS 15 (arm64)" }},
		{"shell", func(in *RefreshInputs) { in.Runtime.Shell = "/bin/bash" }},
		{"goVersion", func(in *RefreshInputs) { in.Runtime.GoVer = "go1.28" }},
		{"workingDir", func(in *RefreshInputs) { in.WorkingDir = "/w2" }},
		{"projectDir", func(in *RefreshInputs) { in.ProjectDir = "/p2" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := baseRefreshInputs()
			tc.mutcb(&mutated)
			if mutated.Signature() == a.Signature() {
				t.Errorf("signature insensitive to %s — a rebuild would be skipped on a changed input", tc.name)
			}
		})
	}

	t.Run("memoryDir is a constant not a signal", func(t *testing.T) {
		mutated := baseRefreshInputs()
		mutated.MemoryDir = "/other-memory"
		if mutated.Signature() != a.Signature() {
			t.Error("signature moved with MemoryDir — it is a closure constant and must not gate rebuilds")
		}
	})

	t.Run("digest is deterministic", func(t *testing.T) {
		if a.SignatureDigest() != b.SignatureDigest() {
			t.Error("identical inputs produced different digests")
		}
		if a.SignatureDigest() == "" {
			t.Error("digest is empty")
		}
		mutated := baseRefreshInputs()
		mutated.SkillListing = "- beta — files results"
		if mutated.SignatureDigest() == a.SignatureDigest() {
			t.Error("digest did not move with a changed input")
		}
	})
}

// TestRefreshMemo_UnchangedInputsZeroRebuilds is the item-4 anchor: an
// unchanged input set must not rebuild, and the memoized product must be the
// identical pointer so the byte-identity guarantee holds for free.
func TestRefreshMemo_UnchangedInputsZeroRebuilds(t *testing.T) {
	inputs := baseRefreshInputs()
	builds := 0
	memo := NewRefreshMemo(
		func() RefreshInputs { return inputs },
		func(in RefreshInputs) (*SystemPrompt, map[string]string) {
			builds++
			return LiteralSystemPrompt("built:" + in.SkillListing), map[string]string{"k": "v"}
		},
	)

	spec1, ctx1 := memo.Refresh()
	if builds != 1 {
		t.Fatalf("builds after first refresh = %d, want 1", builds)
	}
	spec2, ctx2 := memo.Refresh()
	if builds != 1 {
		t.Errorf("builds after second refresh = %d, want 1 — unchanged inputs must not rebuild", builds)
	}
	if spec1 != spec2 {
		t.Error("second refresh returned a different spec pointer — memo must hand out the stored value")
	}
	if spec2.Flatten() != "built:- alpha — runs checks" {
		t.Errorf("spec text = %q, want the build product", spec2.Flatten())
	}
	if len(ctx1) != 1 || ctx1["k"] != "v" || ctx2["k"] != "v" {
		t.Errorf("user context = %v, want the memoized map", ctx2)
	}
}

// TestRefreshMemo_AnyInputChangeRebuilds is the counterpart anchor: any
// signature-relevant input change must rebuild and surface the new bytes.
func TestRefreshMemo_AnyInputChangeRebuilds(t *testing.T) {
	base := baseRefreshInputs()
	current := base
	memo := NewRefreshMemo(
		func() RefreshInputs { return current },
		func(in RefreshInputs) (*SystemPrompt, map[string]string) {
			return LiteralSystemPrompt("sentinel:" + in.SkillListing + in.Global[0].Content + in.Runtime.RepoRoot), nil
		},
	)

	memo.Refresh()
	mutate := func(name string, m func(in *RefreshInputs), wantSubstr string) {
		t.Helper()
		next := base
		m(&next)
		current = next
		spec, _ := memo.Refresh()
		if !strings.Contains(spec.Flatten(), wantSubstr) {
			t.Errorf("%s: rebuilt spec lacks %q: %q", name, wantSubstr, spec.Flatten())
		}
	}
	mutate("CLAUDE.md content", func(in *RefreshInputs) { in.Global[0].Content = "SENTINEL-EDITED-GLOBAL" }, "SENTINEL-EDITED-GLOBAL")
	mutate("skillListing", func(in *RefreshInputs) { in.SkillListing = "SENTINEL-SKILLS" }, "SENTINEL-SKILLS")
	mutate("repoRoot", func(in *RefreshInputs) { in.Runtime.RepoRoot = "/SENTINEL-REPO" }, "/SENTINEL-REPO")

	// MemoryDir flips must NOT rebuild (constant semantics): the flip rides
	// on an otherwise-identical input set, so the signature must not move.
	specBefore, _ := memo.Refresh()
	current.MemoryDir = "/flipped-constant"
	specAfter, _ := memo.Refresh()
	if specBefore != specAfter {
		t.Error("MemoryDir flip triggered a rebuild — it is a closure constant, not an input")
	}
}

// TestRefreshMemo_ConcurrentRefresh: the collect→build sequence serializes,
// so racing refreshers share one build instead of duplicating work or
// tearing the stored pair.
func TestRefreshMemo_ConcurrentRefresh(t *testing.T) {
	inputs := baseRefreshInputs()
	builds := 0
	memo := NewRefreshMemo(
		func() RefreshInputs { return inputs },
		func(in RefreshInputs) (*SystemPrompt, map[string]string) {
			builds++
			return LiteralSystemPrompt("built"), nil
		},
	)

	const workers = 8
	var wg sync.WaitGroup
	results := make([]*SystemPrompt, workers)
	for i := range workers {
		wg.Go(func() {
			spec, _ := memo.Refresh()
			results[i] = spec
		})
	}
	wg.Wait()

	if builds != 1 {
		t.Errorf("concurrent refreshes built %d times, want 1 — the build must serialize", builds)
	}
	for i, spec := range results {
		if spec == nil || spec.Flatten() != "built" {
			t.Errorf("worker %d got %v, want the built spec", i, spec)
		}
	}
}

// LoadContextFilesFrom must assemble exactly what LoadContextFiles assembles
// for the same on-disk tree — the memo path and the direct path cannot drift.
func TestLoadContextFilesFrom_RoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := writeContextFile(filepath.Join(home, ".gbot", "CLAUDE.md"), "global content"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := writeContextFile(filepath.Join(dir, "CLAUDE.md"), "cwd content"); err != nil {
		t.Fatal(err)
	}

	global, project := ContextFiles(dir)
	got := LoadContextFilesFrom(global, project)
	want := LoadContextFiles(dir)
	if len(got) != len(want) {
		t.Fatalf("keys = %v, want %v", keysOf(got), keysOf(want))
	}
	for k, wantV := range want {
		if got[k] != wantV {
			t.Errorf("key %q: From = %q, want %q", k, got[k], wantV)
		}
	}
	if !strings.Contains(got[KeyClaudeMd], "global content") {
		t.Errorf("global half = %q, want the global file content", got[KeyClaudeMd])
	}
	if !strings.Contains(got[KeyProjectClaudeMd], "cwd content") {
		t.Errorf("project half = %q, want the project file content", got[KeyProjectClaudeMd])
	}
}

// The signature is a wire format: the field writes, the separators between
// them, and the per-record separators inside the file loops are each
// load-bearing. Sensitivity checks cannot catch a dropped separator (both
// sides get computed by the same mutated code and still differ when a field
// changes), so the serialization is pinned byte for byte against a
// hand-written expected string.
func TestRefreshInputs_SignatureExactSerialization(t *testing.T) {
	in := baseRefreshInputs()
	want := "/w\x1f/p\x1f- alpha — runs checks\x1f" +
		"h\x1fUbuntu 22.04 (amd64)\x1f/bin/zsh\x1fgo1.27\x1f/repo\x1f" +
		"/home/.gbot/CLAUDE.md\x1eglobal ctx\x1f" +
		"/w/CLAUDE.md\x1eproject ctx\x1f" +
		"/CLAUDE.md\x1eroot ctx\x1f"
	if got := in.Signature(); got != want {
		t.Errorf("Signature() =\n%q\nwant\n%q", got, want)
	}
}

// Separator-less field concatenation would let distinct input sets collide
// into one signature — the pair below splits at every field boundary, so a
// dropped separator makes the two signatures equal.
func TestRefreshInputs_SignatureSeparatorPreventsCollisions(t *testing.T) {
	a := RefreshInputs{WorkingDir: "x", ProjectDir: "y"}
	b := RefreshInputs{WorkingDir: "xy", ProjectDir: ""}
	if a.Signature() == b.Signature() {
		t.Errorf("colliding signatures %q — the field separator is load-bearing", a.Signature())
	}
}

// A build that returned a nil spec is not memoized: nil means "no product",
// so the next refresh must re-run the build instead of serving the cached
// nil back (the m.spec != nil half of the memo gate).
func TestRefreshMemo_NilSpecNotMemoized(t *testing.T) {
	builds := 0
	memo := NewRefreshMemo(
		func() RefreshInputs { return baseRefreshInputs() },
		func(in RefreshInputs) (*SystemPrompt, map[string]string) {
			builds++
			if builds == 1 {
				return nil, nil
			}
			return LiteralSystemPrompt("recovered"), nil
		},
	)
	spec1, _ := memo.Refresh()
	if spec1 != nil {
		t.Fatalf("first refresh = %v, want the nil product", spec1)
	}
	spec2, _ := memo.Refresh()
	if spec2 == nil || spec2.Flatten() != "recovered" {
		t.Errorf("second refresh = %v, want the rebuilt non-nil spec — a nil product must not be memoized", spec2)
	}
	if builds != 2 {
		t.Errorf("builds = %d, want 2 — the cached nil must not suppress the second build", builds)
	}
}

// Refresh holds the mutex across collect→build: while one refresh is parked
// inside collect, a second must block on the lock instead of racing a
// duplicate build. (The mutant that drops the defer unlocks immediately, so
// the second refresh completes while the first is still mid-critical-
// section — the channel gates below make that ordering deterministic.)
func TestRefreshMemo_HoldsMutexDuringCriticalSection(t *testing.T) {
	inCollect := make(chan struct{})
	release := make(chan struct{})
	firstCollect := true
	inputs := baseRefreshInputs()
	memo := NewRefreshMemo(
		func() RefreshInputs {
			if firstCollect {
				firstCollect = false
				close(inCollect)
				<-release
			}
			return inputs
		},
		func(in RefreshInputs) (*SystemPrompt, map[string]string) {
			return LiteralSystemPrompt("built"), nil
		},
	)
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		if spec, _ := memo.Refresh(); spec == nil {
			t.Error("first refresh returned nil")
		}
	}()
	<-inCollect

	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		if spec, _ := memo.Refresh(); spec == nil {
			t.Error("second refresh returned nil")
		}
	}()
	select {
	case <-secondDone:
		t.Error("the second refresh completed while the first was still inside collect — the mutex was not held across the critical section")
		close(release)
		<-firstDone
	case <-time.After(200 * time.Millisecond):
		// Still blocked on the lock, as the serialization contract requires.
		close(release)
		<-firstDone
		<-secondDone
	}
}

// FromInputs is the app refresh path's only builder: every RefreshInputs
// field must reach the built spec, or the refresh silently drops that input
// from the rebuilt prompt.
func TestBuildSystemPromptSpecFromInputs_PinsEveryInput(t *testing.T) {
	dir := t.TempDir()
	in := RefreshInputs{
		WorkingDir:   dir,
		ProjectDir:   "/proj-pin",
		SkillListing: "SKILL-LISTING-PIN-4c1a",
		MemoryDir:    "/mem-pin",
		Runtime: RuntimeInfoSnapshot{
			Host: "HOST-PIN", OS: "OS-PIN", Shell: "/bin/SHELL-PIN",
			GoVer: "GOVER-PIN", RepoRoot: "/REPOROOT-PIN",
		},
	}
	spec := BuildSystemPromptSpecFromInputs(in)
	if spec == nil || spec.Text == "" {
		t.Fatalf("spec = %v, want a built non-empty spec", spec)
	}
	if !strings.Contains(spec.Text, "projectspace=/proj-pin") {
		t.Errorf("spec drops ProjectDir — no projectspace pin in:\n%.200s", spec.Text)
	}
	if !strings.Contains(spec.Text, "SKILL-LISTING-PIN-4c1a") {
		t.Errorf("spec drops SkillListing — no skills block in:\n%.200s", spec.Text)
	}
	// A nil Runtime would silently re-collect the live environment, so the
	// snapshot's values must land in the runtime block verbatim.
	for _, pin := range []string{"host=HOST-PIN", "os=OS-PIN", "go=GOVER-PIN", "shell=/bin/SHELL-PIN", "repo=/REPOROOT-PIN"} {
		if !strings.Contains(spec.Text, pin) {
			t.Errorf("spec drops the Runtime snapshot — %q absent from:\n%.200s", pin, spec.Text)
		}
	}
	if spec.MemoryDir != "/mem-pin" {
		t.Errorf("spec.MemoryDir = %q, want the override %q", spec.MemoryDir, "/mem-pin")
	}

	// The override's other half: an empty MemoryDir resolves the
	// workingDir-derived default, the same dir the Builder would pick.
	defaults := in
	defaults.MemoryDir = ""
	defSpec := BuildSystemPromptSpecFromInputs(defaults)
	if want := long.GetMemoryPath(dir); defSpec.MemoryDir != want {
		t.Errorf("default MemoryDir = %q, want the workingDir-derived %q", defSpec.MemoryDir, want)
	}
}

func writeContextFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A Builder carrying the snapshot must render byte-identical runtime info to
// one collecting on the spot — the refresh path feeds the snapshot into the
// rebuild, and any drift would flip the prompt cache prefix per refresh.
func TestRuntimeInfoSnapshot_RenderEquivalence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())

	snap := CollectRuntimeInfo(dir)
	direct := NewBuilder(dir)
	snapshotted := NewBuilder(dir)
	snapshotted.Runtime = &snap

	if direct.RuntimeInfo() != snapshotted.RuntimeInfo() {
		t.Errorf("runtime info differs between collect-on-build and snapshot:\nsnapshot len=%d\ndirect len=%d",
			len(snapshotted.RuntimeInfo()), len(direct.RuntimeInfo()))
	}
	rendered := snapshotted.RuntimeInfo()
	if !strings.Contains(rendered, "host="+snap.Host) ||
		!strings.Contains(rendered, "os="+snap.OS) ||
		!strings.Contains(rendered, "go="+snap.GoVer) ||
		!strings.Contains(rendered, "shell="+snap.Shell) {
		t.Errorf("runtime info does not render every snapshot field:\n%s", rendered)
	}
	if snap.RepoRoot != "" && !strings.Contains(rendered, "repo="+snap.RepoRoot) {
		t.Errorf("runtime info drops the collected repo root %q", snap.RepoRoot)
	}
}
