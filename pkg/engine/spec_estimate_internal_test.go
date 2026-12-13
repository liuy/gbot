package engine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/liuy/gbot/pkg/context"
	"github.com/liuy/gbot/pkg/utils"
)

func newMemoTestEngine(t *testing.T, memDir string) *Engine {
	t.Helper()
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "1")
	t.Setenv("HOME", t.TempDir())
	e := newTestEngineForBreakdown(t)
	e.ContextTokens = 50_000
	return e
}

func writeMemoIndex(t *testing.T, memDir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// promptSectionsEqual compares recursively: the Children slice (per-skill
// rows) is part of the memo's value, so a stale memo must be observable
// through it too.
func promptSectionsEqual(a, b []PromptSection) bool {
	return slices.EqualFunc(a, b, func(x, y PromptSection) bool {
		return x.ID == y.ID && x.Text == y.Text && x.Tokens == y.Tokens && x.Source == y.Source &&
			promptSectionsEqual(x.Children, y.Children)
	})
}

// The item-6 anchor: two breakdowns over an unchanged engine state compute
// the spec half exactly once, and the products are fully equal.
func TestSpecEstimateMemo_SameSpecZeroRecompute(t *testing.T) {
	memDir := t.TempDir()
	writeMemoIndex(t, memDir, "# Memory\n\n- [A](a.md) — hook a\n")
	e := newMemoTestEngine(t, memDir)
	e.SetSystemPromptSpec(withMemoryInjectionAtBuild(t, context.BuildSystemPromptSpec(e.workingDir, e.projectDir, nil, "test-skill: a test", memDir)))

	bd1 := e.ContextBreakdown()
	count1 := e.specEstimateComputes.Load()
	bd2 := e.ContextBreakdown()
	count2 := e.specEstimateComputes.Load()

	if count2 != 1 {
		t.Errorf("spec estimate computes = %d, want 1 (first call computes, second must hit the memo; counts %d→%d)", count2, count1, count2)
	}
	if !slices.Equal(bd1.Categories, bd2.Categories) {
		t.Error("categories differ between two memoized breakdowns")
	}
	if !promptSectionsEqual(bd1.SystemPromptSections, bd2.SystemPromptSections) {
		t.Error("system prompt sections differ between two memoized breakdowns")
	}
	if !promptSectionsEqual(bd1.MemorySections, bd2.MemorySections) {
		t.Error("memory sections differ between two memoized breakdowns")
	}
	if len(bd1.MemorySections) != 2 {
		t.Fatalf("memory sections = %v, want two (precondition: the spec carries a memory block)", sectionIDs(bd1.MemorySections))
	}
}

// A spec swap invalidates immediately: the new spec's memory half must show
// up in the very next breakdown, with the compute count moving by exactly
// one.
func TestSpecEstimateMemo_SpecSwapInvalidates(t *testing.T) {
	memDir := t.TempDir()
	writeMemoIndex(t, memDir, "# Memory\n\n- [Alpha](alpha.md) — hook alpha\n")
	e := newMemoTestEngine(t, memDir)
	e.SetSystemPromptSpec(withMemoryInjectionAtBuild(t, context.BuildSystemPromptSpec(e.workingDir, e.projectDir, nil, "", memDir)))
	bd1 := e.ContextBreakdown()

	// The swap: a different memory index behind a fresh spec pointer.
	writeMemoIndex(t, memDir, "# Memory\n\n- [Beta](beta.md) — hook beta\n"+strings.Repeat("- [Filler](filler.md) — a much longer hook line to move the token estimate\n", 20))
	e.SetSystemPromptSpec(withMemoryInjectionAtBuild(t, context.BuildSystemPromptSpec(e.workingDir, e.projectDir, nil, "", memDir)))
	bd2 := e.ContextBreakdown()

	if got := e.specEstimateComputes.Load(); got != 2 {
		t.Errorf("spec estimate computes = %d, want 2 (one per distinct spec)", got)
	}
	idx1 := sectionByID(bd1.MemorySections, "index")
	if !strings.Contains(idx1.Text, "Alpha") || strings.Contains(idx1.Text, "Beta") {
		t.Errorf("first spec's memory index = %q, want the Alpha line", idx1.Text)
	}
	idx2 := sectionByID(bd2.MemorySections, "index")
	if !strings.Contains(idx2.Text, "Beta") || strings.Contains(idx2.Text, "Alpha") {
		t.Errorf("second spec's memory index = %q, want the swapped Beta line", idx2.Text)
	}
	if idx2.Tokens == idx1.Tokens {
		t.Errorf("memory index tokens identical (%d) across different index bodies — stale memo value served", idx2.Tokens)
	}
}

// A model change invalidates: the key carries the model, so the sections'
// {{MODEL}} expansion must refresh.
func TestSpecEstimateMemo_ModelChangeInvalidates(t *testing.T) {
	memDir := t.TempDir()
	writeMemoIndex(t, memDir, "# Memory\n\n- [A](a.md) — hook a\n")
	e := newMemoTestEngine(t, memDir)
	e.SetSystemPromptSpec(withMemoryInjectionAtBuild(t, context.BuildSystemPromptSpec(e.workingDir, e.projectDir, nil, "", memDir)))
	e.ContextBreakdown()

	e.SetModel("claude-other")
	bd := e.ContextBreakdown()

	if got := e.specEstimateComputes.Load(); got != 2 {
		t.Errorf("spec estimate computes = %d, want 2 (the model change must invalidate)", got)
	}
	runtimeSection := sectionByID(bd.SystemPromptSections, "runtime")
	if !strings.Contains(runtimeSection.Text, "model=claude-other") {
		t.Errorf("runtime section lacks the new model: %q", firstLine(runtimeSection.Text))
	}
}

// A ratios refit invalidates: calibration refits online, and the estimator
// is a pure function of (text, ratios), so the same spec must recompute —
// a memo key that dropped the ratios would serve stale estimates until the
// spec itself changed.
func TestSpecEstimateMemo_RatiosRefitInvalidates(t *testing.T) {
	memDir := t.TempDir()
	writeMemoIndex(t, memDir, "# Memory\n\n- [A](a.md) — hook a\n")
	e := newMemoTestEngine(t, memDir)
	e.SetSystemPromptSpec(withMemoryInjectionAtBuild(t, context.BuildSystemPromptSpec(e.workingDir, e.projectDir, nil, "", memDir)))
	e.ContextBreakdown()
	if got := e.specEstimateComputes.Load(); got != 1 {
		t.Fatalf("spec estimate computes = %d, want 1 (precondition)", got)
	}

	// Refit the model in place: same spec, same model, different ratios.
	key := e.modelKey()
	cal := e.calibrations[key]
	if cal == nil {
		t.Fatal("no calibration registered for the engine's model key (precondition)")
	}
	cal.R = [6]float64{2, 2, 2, 2, 2, 2}
	cal.fitted = true
	cal.obs = make([]calibObservation, calibrationMinObs)
	if cal.ratios() == (utils.SeedTokenRatios) {
		t.Fatal("refit did not move the ratios (precondition)")
	}

	e.ContextBreakdown()
	if got := e.specEstimateComputes.Load(); got != 2 {
		t.Errorf("spec estimate computes = %d, want 2 — a ratios refit must invalidate the memo", got)
	}
}

// A SYSTEM.md edit invalidates: the spec bytes are unchanged but the stub
// expands against the file, so the cached base estimate would be stale.
func TestSpecEstimateMemo_SystemMdEditInvalidates(t *testing.T) {
	memDir := t.TempDir()
	writeMemoIndex(t, memDir, "# Memory\n\n- [A](a.md) — hook a\n")
	e := newMemoTestEngine(t, memDir)
	e.SetSystemPromptSpec(withMemoryInjectionAtBuild(t, context.BuildSystemPromptSpec(e.workingDir, e.projectDir, nil, "", memDir)))
	bd1 := e.ContextBreakdown()

	gbotDir := filepath.Join(os.Getenv("HOME"), ".gbot")
	if err := os.MkdirAll(gbotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gbotDir, "SYSTEM.md"), []byte("SENTINEL-SYSTEMMD-EDIT-8b44 "+strings.Repeat("tail padding ", 40)), 0o644); err != nil {
		t.Fatal(err)
	}
	bd2 := e.ContextBreakdown()

	if got := e.specEstimateComputes.Load(); got != 2 {
		t.Errorf("spec estimate computes = %d, want 2 (the SYSTEM.md edit must invalidate)", got)
	}
	if base2 := sectionByID(bd2.SystemPromptSections, "base"); !strings.Contains(base2.Text, "SENTINEL-SYSTEMMD-EDIT-8b44") {
		t.Errorf("base section after the SYSTEM.md edit lacks the sentinel: %q", firstLine(base2.Text))
	}
	if got, want := len(bd2.SystemPromptSections[0].Text), len(bd1.SystemPromptSections[0].Text); got == want {
		t.Errorf("base section text length unchanged (%d) across a SYSTEM.md edit — stale memo value served", got)
	}
}
