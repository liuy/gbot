package skills

import (
	"slices"
	"strings"
	"testing"

	"github.com/liuy/gbot/pkg/types"
)

func TestRegisterBundledSkills_ExactSet(t *testing.T) {
	// Bundled entries cost a system-prompt listing line on every call, so the
	// set is closed: goal (2026-09-30 ruling) and cua (2026-12-08, Windows
	// desktop automation; 2026-12-09 ungated — remote connect(url) works from
	// any platform) only. Anything else ships as a plugin or project skill.
	reg := NewRegistry(t.TempDir())
	reg.RegisterBundledSkills()
	var names []string
	for _, s := range reg.GetAllSkills() {
		if s.Source == types.SkillSourceBundled {
			names = append(names, s.Name)
		}
	}
	slices.Sort(names)
	if len(names) != 2 || names[0] != "cua" || names[1] != "goal" {
		t.Fatalf("bundled skills = %v, want exactly [cua goal]", names)
	}
}

func TestRegisterBundledSkills_LoadsGoal(t *testing.T) {
	reg := NewRegistry(t.TempDir())
	reg.RegisterBundledSkills()

	all := reg.GetAllSkills()
	var found bool
	for _, s := range all {
		if s.Name == "goal" {
			found = true
			if s.Description == "" {
				t.Error("goal skill has empty description")
			}
			if s.Content == "" {
				t.Error("goal skill has empty content")
			}
			if !s.IsUserInvocable {
				t.Error("goal skill should be user-invocable")
			}
		}
	}
	if !found {
		t.Fatal("goal skill not found in bundled skills")
	}
}

func TestRegisterBundledSkills_AvailableViaFindSkill(t *testing.T) {
	reg := NewRegistry(t.TempDir())
	reg.RegisterBundledSkills()

	cmd := reg.FindSkill("goal")
	if cmd == nil {
		t.Fatal("FindSkill(\"goal\") returned nil")
	}
	if cmd.Name != "goal" {
		t.Errorf("Name = %q, want goal", cmd.Name)
	}
}

func TestRegisterBundledSkills_LoadsCua(t *testing.T) {
	reg := NewRegistry(t.TempDir())
	reg.RegisterBundledSkills()

	cmd := reg.FindSkill("cua")
	if cmd == nil {
		t.Fatal("FindSkill(\"cua\") returned nil")
	}
	if cmd.Source != types.SkillSourceBundled {
		t.Errorf("Source = %v, want bundled", cmd.Source)
	}
	if cmd.Description == "" {
		t.Error("cua skill has empty description")
	}
	if cmd.Content == "" {
		t.Error("cua skill has empty content")
	}
	if !cmd.IsUserInvocable {
		t.Error("cua skill should be user-invocable")
	}
}

func TestRegisterBundledSkills_CuaSingleDocument(t *testing.T) {
	// The cua skill is ONE self-contained document: operating manual, error
	// table and the full API surface merged (the references/ split was
	// retired — the embed FS is the only delivery path, so a second file
	// would just be a second header in the agent's single view). Pinned: the
	// merged doc starts with the manual, carries the API surface, and the
	// retired tools.md seams (duplicate intros, Rule 0) never return.
	reg := NewRegistry(t.TempDir())
	reg.RegisterBundledSkills()
	cmd := reg.FindSkill("cua")
	if cmd == nil {
		t.Fatal("FindSkill(\"cua\") returned nil")
	}
	if !strings.HasPrefix(cmd.Content, "# Desktop Control") {
		t.Errorf("cua skill Content does not start with the manual: %q", cmd.Content[:60])
	}
	for _, marker := range []string{"CuaWindow", "w.toFront()", "## Behavior laws", "## API surface", "pid_redirected", "EXPECT_TIMEOUT"} {
		if !strings.Contains(cmd.Content, marker) {
			t.Errorf("cua skill Content missing marker %q", marker)
		}
	}
	for _, seam := range []string{"Rule 0", "# cua API — exact surface"} {
		if strings.Contains(cmd.Content, seam) {
			t.Errorf("cua skill Content carries the retired tools.md seam %q", seam)
		}
	}
	if cmd.ContentLength != len(cmd.Content) {
		t.Errorf("ContentLength = %d, want %d", cmd.ContentLength, len(cmd.Content))
	}
}

func TestRegisterBundledSkills_SkillWithoutReferencesUntouched(t *testing.T) {
	// goal has no references/ dir: its Content must be the bare SKILL.md
	// body — no separator, no count drift from the reference append.
	reg := NewRegistry(t.TempDir())
	reg.RegisterBundledSkills()

	cmd := reg.FindSkill("goal")
	if cmd == nil {
		t.Fatal("FindSkill(\"goal\") returned nil")
	}
	if strings.Contains(cmd.Content, "\n\n---\n\n") {
		t.Error("goal skill Content contains a reference separator but has no references/ dir")
	}
	if cmd.ContentLength != len(cmd.Content) {
		t.Errorf("ContentLength = %d, want %d", cmd.ContentLength, len(cmd.Content))
	}
}

// TestLoad_PreservesBundledSkills verifies that Registry.Load() — which is
// the real entry point from main.go — does not wipe out the bundled skills
// registered via RegisterBundledSkills. Without the bundled skills merged
// into allSkills before the unconditional/conditional split, the final
// r.skills = unconditional assignment silently overwrites r.skills.
func TestLoad_PreservesBundledSkills(t *testing.T) {
	t.Parallel()

	reg := NewRegistry(t.TempDir())
	if err := reg.Load(); err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	// /goal must be discoverable via FindSkill (the main lookup path).
	if cmd := reg.FindSkill("goal"); cmd == nil {
		t.Fatal("FindSkill(\"goal\") returned nil after Load() — bundled skill was wiped")
	}

	// And visible in GetAllSkills (the path used by GetSkillToolSkills →
	// RegisterSlashCommands in main.go).
	var found bool
	for _, s := range reg.GetAllSkills() {
		if s.Name == "goal" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("GetAllSkills() does not contain bundled \"goal\" skill after Load() — /goal will not be user-invocable")
	}
}

// The embed FS is slash-separated by contract; building the read path with
// filepath.Join yields backslashes on Windows and ReadFile silently skips
// every bundled skill (2026-12-12: total=0 on the Windows build). The
// forward-slash form is identical to filepath.Join on Linux, so this test
// cannot kill that mutant here — it pins the contract for cross-builds.
func TestParseBundledSkillsSourcePathsUseForwardSlashes(t *testing.T) {
	skills := parseBundledSkills()
	if len(skills) == 0 {
		t.Fatal("parseBundledSkills returned no skills")
	}
	for _, s := range skills {
		if strings.Contains(s.SourcePath, "\\") {
			t.Errorf("bundled skill SourcePath %q contains a backslash: embed.FS reads would fail on Windows", s.SourcePath)
		}
	}
}
