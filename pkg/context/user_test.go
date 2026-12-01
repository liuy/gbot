package context_test

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/liuy/gbot/pkg/context"
)

// ---------------------------------------------------------------------------
// LoadContextFiles
// ---------------------------------------------------------------------------

func TestLoadContextFiles_NoFiles(t *testing.T) {
	tmpDir := t.TempDir()
	result := context.LoadContextFiles(tmpDir)
	if len(result) != 0 {
		t.Errorf("expected empty map with no files, got %d keys", len(result))
	}
}

func TestLoadContextFiles_UserGlobal(t *testing.T) {
	homeDir := t.TempDir()
	gbotDir := filepath.Join(homeDir, ".gbot")
	if err := os.MkdirAll(gbotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gbotDir, "CLAUDE.md"), []byte("Use strict mode."), 0o644); err != nil {
		t.Fatal(err)
	}

	// Override home dir for test
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", homeDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	workDir := t.TempDir()
	result := context.LoadContextFiles(workDir)
	content, ok := result[context.KeyClaudeMd]
	if !ok {
		t.Fatal("expected claudeMd key in result")
	}
	if !strings.Contains(content, "Use strict mode.") {
		t.Errorf("claudeMd should contain CLAUDE.md content, got %q", content)
	}
}

func TestLoadContextFiles_UserGlobalAgentsMd(t *testing.T) {
	homeDir := t.TempDir()
	gbotDir := filepath.Join(homeDir, ".gbot")
	if err := os.MkdirAll(gbotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gbotDir, "AGENTS.md"), []byte("Agent rules."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gbotDir, "CLAUDE.md"), []byte("Claude rules."), 0o644); err != nil {
		t.Fatal(err)
	}

	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", homeDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	workDir := t.TempDir()
	result := context.LoadContextFiles(workDir)
	content, ok := result[context.KeyClaudeMd]
	if !ok {
		t.Fatal("expected claudeMd key")
	}
	if !strings.Contains(content, "Agent rules.") {
		t.Error("claudeMd should contain AGENTS.md content")
	}
	if !strings.Contains(content, "Claude rules.") {
		t.Error("claudeMd should contain CLAUDE.md content")
	}
	// AGENTS.md should appear before CLAUDE.md (AGENTS.md read first)
	agentsIdx := strings.Index(content, "Agent rules.")
	claudeIdx := strings.Index(content, "Claude rules.")
	if agentsIdx >= claudeIdx {
		t.Error("AGENTS.md content should appear before CLAUDE.md content")
	}
}

func TestLoadContextFiles_ProjectOnly(t *testing.T) {
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", "/nonexistent")
	defer func() { _ = os.Setenv("HOME", origHome) }()

	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "CLAUDE.md"), []byte("Project instructions."), 0o644); err != nil {
		t.Fatal(err)
	}

	result := context.LoadContextFiles(tmpDir)
	if _, ok := result[context.KeyClaudeMd]; ok {
		t.Error("should not have claudeMd when only project files exist")
	}
	content, ok := result[context.KeyProjectClaudeMd]
	if !ok {
		t.Fatal("expected projectClaudeMd key")
	}
	if !strings.Contains(content, "Project instructions.") {
		t.Errorf("projectClaudeMd should contain project content, got %q", content)
	}
}

func TestLoadContextFiles_ProjectPriority(t *testing.T) {
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", "/nonexistent")
	defer func() { _ = os.Setenv("HOME", origHome) }()

	// Create structure: root/sub/cwd
	root := t.TempDir()
	subDir := filepath.Join(root, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Root has CLAUDE.md
	if err := os.WriteFile(filepath.Join(root, "CLAUDE.md"), []byte("Root level."), 0o644); err != nil {
		t.Fatal(err)
	}
	// Subdir has CLAUDE.md
	if err := os.WriteFile(filepath.Join(subDir, "CLAUDE.md"), []byte("Sub level."), 0o644); err != nil {
		t.Fatal(err)
	}

	result := context.LoadContextFiles(subDir)
	content := result[context.KeyProjectClaudeMd]

	rootIdx := strings.Index(content, "Root level.")
	subIdx := strings.Index(content, "Sub level.")
	if rootIdx == -1 || subIdx == -1 {
		t.Fatalf("expected both root and sub content, got %q", content)
	}
	// Root should appear before sub (root first, CWD last = highest priority)
	if rootIdx > subIdx {
		t.Error("root content should appear before sub content (root→CWD ordering)")
	}
}

func TestLoadContextFiles_Both(t *testing.T) {
	homeDir := t.TempDir()
	gbotDir := filepath.Join(homeDir, ".gbot")
	if err := os.MkdirAll(gbotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gbotDir, "CLAUDE.md"), []byte("Global instructions."), 0o644); err != nil {
		t.Fatal(err)
	}

	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", homeDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "AGENTS.md"), []byte("Project instructions."), 0o644); err != nil {
		t.Fatal(err)
	}

	result := context.LoadContextFiles(workDir)
	globalContent, ok := result[context.KeyClaudeMd]
	if !ok {
		t.Fatal("expected claudeMd key")
	}
	if !strings.Contains(globalContent, "Global instructions.") {
		t.Error("claudeMd should contain global content")
	}

	projectContent, ok := result[context.KeyProjectClaudeMd]
	if !ok {
		t.Fatal("expected projectClaudeMd key")
	}
	if !strings.Contains(projectContent, "Project instructions.") {
		t.Error("projectClaudeMd should contain project content")
	}
}

func TestLoadContextFiles_EmptyFile(t *testing.T) {
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", "/nonexistent")
	defer func() { _ = os.Setenv("HOME", origHome) }()

	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "AGENTS.md"), []byte("   "), 0o644); err != nil {
		t.Fatal(err)
	}

	result := context.LoadContextFiles(tmpDir)
	if len(result) != 0 {
		t.Errorf("whitespace-only file should be skipped, got %d keys", len(result))
	}
}

// ---------------------------------------------------------------------------
// ContextFiles
// ---------------------------------------------------------------------------

func TestContextFiles_GlobalNameOrder(t *testing.T) {
	homeDir := t.TempDir()
	gbotDir := filepath.Join(homeDir, ".gbot")
	if err := os.MkdirAll(gbotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gbotDir, "CLAUDE.md"), []byte("  Claude rules.  \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gbotDir, "AGENTS.md"), []byte("Agent rules."), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", homeDir)

	global, project := context.ContextFiles(t.TempDir())
	if len(project) != 0 {
		t.Errorf("expected no project files, got %d", len(project))
	}
	if len(global) != 2 {
		t.Fatalf("expected 2 global files, got %d: %+v", len(global), global)
	}
	if want := filepath.Join(gbotDir, "AGENTS.md"); global[0].Path != want {
		t.Errorf("global[0].Path = %q, want %q", global[0].Path, want)
	}
	if want := filepath.Join(gbotDir, "CLAUDE.md"); global[1].Path != want {
		t.Errorf("global[1].Path = %q, want %q", global[1].Path, want)
	}
	if global[0].Content != "Agent rules." {
		t.Errorf("global[0].Content = %q, want %q", global[0].Content, "Agent rules.")
	}
	if global[1].Content != "Claude rules." {
		t.Errorf("global[1].Content = %q, want trimmed %q", global[1].Content, "Claude rules.")
	}
	if global[0].Depth != 0 || global[1].Depth != 0 {
		t.Errorf("global depths = %d, %d, want 0, 0", global[0].Depth, global[1].Depth)
	}
}

func TestContextFiles_ProjectCwdFirstWithDepth(t *testing.T) {
	t.Setenv("HOME", "/nonexistent")
	work := t.TempDir()
	sub := filepath.Join(work, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "AGENTS.md"), []byte("sub agents"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "CLAUDE.md"), []byte("sub claude"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "CLAUDE.md"), []byte("work claude"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, project := context.ContextFiles(sub)
	if len(project) != 3 {
		t.Fatalf("expected 3 project files, got %d: %+v", len(project), project)
	}
	wantPaths := []string{
		filepath.Join(sub, "AGENTS.md"),
		filepath.Join(sub, "CLAUDE.md"),
		filepath.Join(work, "CLAUDE.md"),
	}
	wantDepths := []int{0, 0, 1}
	for i, w := range wantPaths {
		if project[i].Path != w {
			t.Errorf("project[%d].Path = %q, want %q", i, project[i].Path, w)
		}
		if project[i].Depth != wantDepths[i] {
			t.Errorf("project[%d].Depth = %d, want %d", i, project[i].Depth, wantDepths[i])
		}
	}
}

func TestContextFiles_SkipsEmptyAndUnreadable(t *testing.T) {
	t.Setenv("HOME", "/nonexistent")
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "CLAUDE.md"), []byte("   \n\t\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(work, "AGENTS.md"), 0o755); err != nil {
		t.Fatal(err)
	}

	global, project := context.ContextFiles(work)
	if len(global) != 0 {
		t.Errorf("expected no global files, got %d", len(global))
	}
	if len(project) != 0 {
		t.Errorf("whitespace-only and unreadable files must be skipped, got %+v", project)
	}
}

func TestLoadContextFiles_MatchesContextFiles(t *testing.T) {
	homeDir := t.TempDir()
	gbotDir := filepath.Join(homeDir, ".gbot")
	if err := os.MkdirAll(gbotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gbotDir, "AGENTS.md"), []byte("global agents"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", homeDir)

	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "CLAUDE.md"), []byte("root claude"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "AGENTS.md"), []byte("sub agents"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := context.LoadContextFiles(sub)
	global, project := context.ContextFiles(sub)

	wantClaude := ""
	for i, f := range global {
		if i > 0 {
			wantClaude += "\n\n"
		}
		wantClaude += fmt.Sprintf("Contents of %s:\n\n%s", f.Path, f.Content)
	}
	if got[context.KeyClaudeMd] != wantClaude {
		t.Errorf("claudeMd mismatch.\ngot:  %q\nwant: %q", got[context.KeyClaudeMd], wantClaude)
	}

	type dirContent struct {
		depth   int
		content string
	}
	var wantParts []dirContent
	for _, f := range project {
		wantParts = append(wantParts, dirContent{f.Depth, fmt.Sprintf("Contents of %s:\n\n%s", f.Path, f.Content)})
	}
	sort.Slice(wantParts, func(i, j int) bool { return wantParts[i].depth > wantParts[j].depth })
	wantProject := ""
	for i, pc := range wantParts {
		if i > 0 {
			wantProject += "\n\n"
		}
		wantProject += pc.content
	}
	if got[context.KeyProjectClaudeMd] != wantProject {
		t.Errorf("projectClaudeMd mismatch.\ngot:  %q\nwant: %q", got[context.KeyProjectClaudeMd], wantProject)
	}
}

func TestContextFiles_NoHomeSkipsGlobal(t *testing.T) {
	work := t.TempDir()
	if err := os.MkdirAll(filepath.Join(work, ".gbot"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".gbot", "AGENTS.md"), []byte("trap: cwd hit if the guard is dropped"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)
	t.Setenv("HOME", "")

	if err := os.WriteFile(filepath.Join(work, "CLAUDE.md"), []byte("project claude"), 0o644); err != nil {
		t.Fatal(err)
	}

	global, project := context.ContextFiles(work)
	if len(global) != 0 {
		t.Fatalf("no HOME must skip the ~/.gbot sources (Join(\"\", \".gbot\", name) would read the cwd trap), got %+v", global)
	}
	if len(project) != 1 || project[0].Path != filepath.Join(work, "CLAUDE.md") || project[0].Content != "project claude" {
		t.Errorf("project walk must still work with no HOME, got %+v", project)
	}
}

// ---------------------------------------------------------------------------
// BuildPrependUserContext
// ---------------------------------------------------------------------------

func TestBuildPrependUserContext_Empty(t *testing.T) {
	result := context.BuildPrependUserContext(map[string]string{})
	if result != "" {
		t.Errorf("expected empty string for empty map, got %q", result)
	}
}

func TestBuildPrependUserContext_SingleKey(t *testing.T) {
	result := context.BuildPrependUserContext(map[string]string{
		context.KeyClaudeMd: "Global rules.",
	})
	if !strings.Contains(result, "<system-reminder>") {
		t.Error("expected <system-reminder> wrapper")
	}
	if !strings.Contains(result, "# claudeMd") {
		t.Error("expected # claudeMd header")
	}
	if !strings.Contains(result, "Global rules.") {
		t.Error("expected claudeMd value")
	}
	if !strings.Contains(result, "IMPORTANT: this context may or may not be relevant") {
		t.Error("expected IMPORTANT footer")
	}
	if !strings.Contains(result, "</system-reminder>") {
		t.Error("expected closing </system-reminder>")
	}
}

func TestBuildPrependUserContext_MultipleKeys(t *testing.T) {
	result := context.BuildPrependUserContext(map[string]string{
		context.KeyClaudeMd:        "Global rules.",
		context.KeyProjectClaudeMd: "Project rules.",
	})
	if !strings.Contains(result, "# claudeMd") {
		t.Error("expected # claudeMd header")
	}
	if !strings.Contains(result, "# projectClaudeMd") {
		t.Error("expected # projectClaudeMd header")
	}
	if !strings.Contains(result, "Global rules.") {
		t.Error("expected global content")
	}
	if !strings.Contains(result, "Project rules.") {
		t.Error("expected project content")
	}

	// Key ordering: claudeMd before projectClaudeMd
	claudeIdx := strings.Index(result, "# claudeMd")
	projectIdx := strings.Index(result, "# projectClaudeMd")
	if claudeIdx >= projectIdx {
		t.Error("claudeMd should appear before projectClaudeMd")
	}
}

func TestBuildPrependUserContext_FormatExact(t *testing.T) {
	// Deliberate divergence from TS's prependUserContext (which also emits a
	// currentDate section): the date changes at midnight and would break the
	// cache prefix, and message timestamps already carry the date.
	m := map[string]string{
		context.KeyClaudeMd: "User global content.",
	}
	result := context.BuildPrependUserContext(m)

	expected := "<system-reminder>\nAs you answer the user's questions, you can use the following context:\n# claudeMd\nUser global content.\n\n      IMPORTANT: this context may or may not be relevant to your tasks. You should not respond to this context unless it is highly relevant to your task.\n</system-reminder>"

	if result != expected {
		t.Errorf("output does not match TS format.\ngot:\n%s\n\nwant:\n%s", result, expected)
	}
}
