package context

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/liuy/gbot/pkg/memory/long"
)

// newSpecTestBuilder builds a real Builder against a temp workspace with
// typed memory on and a non-empty MEMORY.md, so BuildSpec exercises its full
// assembly path.
func newSpecTestBuilder(t *testing.T) (b *Builder, memDir, memPrompt string) {
	t.Helper()
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "1")
	dir := t.TempDir()
	memDir = t.TempDir()
	idx := "# Memory\n\n- [Alpha](mem_alpha.md) — hook a\n- [Beta](mem_beta.md) — hook b\n"
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte(idx), 0o644); err != nil {
		t.Fatalf("create MEMORY.md: %v", err)
	}
	memPrompt = FormatMemoryPrompt(dir, memDir)
	if memPrompt == "" {
		t.Fatal("FormatMemoryPrompt returned empty; typed memory must be enabled")
	}
	b = NewBuilder(dir)
	b.ProjectDir = t.TempDir()
	b.MemoryDirOverride = memDir
	return b, memDir, memPrompt
}

func blockKinds(spec *SystemPrompt) []PromptBlockKind {
	out := make([]PromptBlockKind, len(spec.Blocks))
	for i, blk := range spec.Blocks {
		out[i] = blk.Kind
	}
	return out
}

func TestBuildSpec_BlockLayoutAndJoin(t *testing.T) {
	b, memDir, _ := newSpecTestBuilder(t)
	b.SkillListing = "- alpha — runs checks\n- beta — files results"
	runtimeInfo := b.RuntimeInfo()
	spec := b.BuildSpec()

	// Canonical: no memory block — the transient layer injects it at cold moments.
	wantKinds := []PromptBlockKind{BlockBase, BlockSoul, BlockRuntime, BlockSkills}
	if got := blockKinds(spec); !slices.Equal(got, wantKinds) {
		t.Fatalf("block kinds = %v, want %v", got, wantKinds)
	}
	if spec.Blocks[0].Text != "{{SYSTEM}}" {
		t.Errorf("base block = %q, want the {{SYSTEM}} stub", spec.Blocks[0].Text)
	}
	if spec.Blocks[1].Text != "\n\n{{SOUL}}" {
		t.Errorf("soul block = %q, want the separator + {{SOUL}} stub", spec.Blocks[1].Text)
	}
	if spec.Blocks[2].Text != runtimeInfo {
		t.Errorf("runtime block != RuntimeInfo() output (len %d vs %d)", len(spec.Blocks[2].Text), len(runtimeInfo))
	}
	if spec.Blocks[3].Text != "\n\n## Available Skills\n\n"+b.SkillListing {
		t.Errorf("skills block = %q, want the Build header + listing", spec.Blocks[3].Text)
	}
	if spec.MemoryDir != memDir {
		t.Errorf("spec.MemoryDir = %q, want the builder's override %q", spec.MemoryDir, memDir)
	}

	if spec.Text != strings.Join(spec.BlockTexts(), "") {
		t.Error("Text != Join(BlockTexts(), \"\") — the flatten invariant is broken")
	}
	want := "{{SYSTEM}}" + "\n\n{{SOUL}}" + runtimeInfo +
		"\n\n## Available Skills\n\n" + b.SkillListing
	if spec.Text != want {
		t.Errorf("Text (len %d) != manual assembly (len %d) — join drifted from the old Build bytes", len(spec.Text), len(want))
	}
	if spec.Text != b.Build() {
		t.Error("BuildSpec().Text != Build() — the two assemblies diverged")
	}
}

// The memory source is registered by the transient insertion, not by
// BuildSpec; its span must match the pre-lifecycle Builder's registration
// byte for byte so the breakdown's attribution is unchanged.
func TestWithMemoryBlock_RegistersSource(t *testing.T) {
	b, memDir, memPrompt := newSpecTestBuilder(t)
	spec := b.BuildSpec().WithMemoryBlock(MemoryInjection{Prompt: memPrompt, Path: filepath.Join(memDir, "MEMORY.md")})

	if len(spec.Sources) != 1 {
		t.Fatalf("sources = %d, want exactly the memory source", len(spec.Sources))
	}
	src := spec.Sources[0]
	if src.ID != "memory" || src.Kind != BlockMemory {
		t.Errorf("source id/kind = %q/%q, want memory/memory", src.ID, src.Kind)
	}
	if src.Label != "Memory" {
		t.Errorf("source label = %q, want Memory", src.Label)
	}
	if src.Block != 3 {
		t.Errorf("source block = %d, want 3 (after base, soul, runtime)", src.Block)
	}
	if src.Start != 2 || src.End != 2+len(memPrompt) {
		t.Errorf("source span = [%d,%d), want [2,%d) (skip the block separator)", src.Start, src.End, 2+len(memPrompt))
	}
	if src.Path != filepath.Join(memDir, "MEMORY.md") {
		t.Errorf("source path = %q, want %q", src.Path, filepath.Join(memDir, "MEMORY.md"))
	}
	if got := spec.SourceText(src); got != memPrompt {
		t.Errorf("SourceText = %q, want the memory prompt byte for byte (len %d vs %d)", firstRunes(got, 20), len(got), len(memPrompt))
	}

	// Clamping instead of panicking on stale hand-built spans.
	overshoot := src
	overshoot.Start, overshoot.End = 0, len(spec.Blocks[src.Block].Text)+1000
	if got, want := spec.SourceText(overshoot), spec.Blocks[src.Block].Text; got != want {
		t.Errorf("SourceText(overshoot) = %q, want the whole block (end clamped)", firstRunes(got, 20))
	}
	inverted := src
	inverted.Start, inverted.End = src.End, src.Start
	if got := spec.SourceText(inverted); got != "" {
		t.Errorf("SourceText(inverted) = %q, want empty", got)
	}
	if got := spec.SourceText(PromptSource{Block: len(spec.Blocks) + 5, Start: 0, End: 2}); got != "" {
		t.Errorf("SourceText(out-of-range block) = %q, want empty", got)
	}
}

// SourceText's contract is clamp-not-panic, and Builder-produced sources
// never exercise the boundaries, so the shapes below are hand-built: block 0
// is a legal index, the nil receiver answers instead of dereferencing, and
// both span ends clamp at the block edges.
func TestSourceText_HandBuiltBoundaries(t *testing.T) {
	spec := &SystemPrompt{
		Blocks:  []PromptBlock{{Kind: BlockOther, Text: "hello"}},
		Sources: []PromptSource{{Block: 0, Start: 0, End: 5}},
	}

	if got := spec.SourceText(PromptSource{Block: 0, Start: 0, End: 5}); got != "hello" {
		t.Errorf("SourceText(block 0) = %q, want hello", got)
	}
	if got := spec.SourceText(PromptSource{Block: -1, Start: 0, End: 2}); got != "" {
		t.Errorf("SourceText(block -1) = %q, want empty", got)
	}
	if got := spec.SourceText(PromptSource{Block: len(spec.Blocks), Start: 0, End: 2}); got != "" {
		t.Errorf("SourceText(block == len(Blocks)) = %q, want empty", got)
	}

	var nilSpec *SystemPrompt
	if got := nilSpec.SourceText(PromptSource{Block: 0, Start: 0, End: 5}); got != "" {
		t.Errorf("nil receiver SourceText = %q, want empty", got)
	}

	if got := spec.SourceText(PromptSource{Block: 0, Start: -3, End: 2}); got != "he" {
		t.Errorf("SourceText(start -3, end 2) = %q, want the clamped prefix he", got)
	}
	for _, end := range []int{0, -5} {
		if got := spec.SourceText(PromptSource{Block: 0, Start: 0, End: end}); got != "" {
			t.Errorf("SourceText(start 0, end %d) = %q, want empty", end, got)
		}
	}
}

// ClampSpan is the one clamp spelling both the read side (SourceText) and the
// breakdown's carve go through; pinning its exact narrowing keeps the two
// paths from drifting apart again — the drift this helper exists to fix.
func TestClampSpan(t *testing.T) {
	cases := []struct {
		name    string
		src     PromptSource
		textLen int
		wantS   int
		wantE   int
		wantOK  bool
	}{
		{"in range stays untouched", PromptSource{Start: 2, End: 7}, 10, 2, 7, true},
		{"negative start clamps to zero", PromptSource{Start: -3, End: 4}, 10, 0, 4, true},
		{"end past length clamps to the tail", PromptSource{Start: 2, End: 11}, 10, 2, 10, true},
		{"start past length collapses to nothing", PromptSource{Start: 12, End: 20}, 10, 10, 10, false},
		{"negative end clamps to zero", PromptSource{Start: 0, End: -5}, 10, 0, 0, false},
		{"inverted span stays skipped", PromptSource{Start: 5, End: 2}, 10, 5, 2, false},
		{"empty span yields nothing", PromptSource{Start: 3, End: 3}, 10, 3, 3, false},
		{"zero-length text yields nothing", PromptSource{Start: 0, End: 4}, 0, 0, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start, end, ok := ClampSpan(tc.src, tc.textLen)
			if start != tc.wantS || end != tc.wantE || ok != tc.wantOK {
				t.Errorf("ClampSpan(Start:%d End:%d, %d) = (%d, %d, %v), want (%d, %d, %v)",
					tc.src.Start, tc.src.End, tc.textLen, start, end, ok, tc.wantS, tc.wantE, tc.wantOK)
			}
		})
	}
}

// Without a MemoryDirOverride the canonical spec's MemoryDir must resolve
// through the workingDir-derived default — the dir the cold-moment promotion
// re-reads and the source path renders, not a bare entrypoint name.
func TestBuildSpec_MemorySourcePathNoOverride(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "1")
	// project.Dir keys the memory dir off HOME, so isolation keeps the
	// default resolution observable and away from a real ~/.gbot.
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	b := NewBuilder(dir)
	spec := b.BuildSpec()

	if spec.MemoryDir != long.GetMemoryPath(dir) {
		t.Errorf("spec.MemoryDir = %q, want the workingDir-derived default %q", spec.MemoryDir, long.GetMemoryPath(dir))
	}
	if inj, ok := ReadMemoryInjection(spec.MemoryDir); ok {
		injected := spec.WithMemoryBlock(inj)
		if len(injected.Sources) != 1 {
			t.Fatalf("sources = %d, want the memory source (enabled memory injects even with an empty index)", len(injected.Sources))
		}
		want := filepath.Join(long.GetMemoryPath(dir), long.EntrypointName)
		if injected.Sources[0].Path != want {
			t.Errorf("source path = %q, want the workingDir-derived default %q", injected.Sources[0].Path, want)
		}
	}
}

func TestBuildSpec_MemoryDisabled(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "0")
	b := NewBuilder(t.TempDir())
	b.SkillListing = "- alpha — runs checks"
	spec := b.BuildSpec()

	if got := blockKinds(spec); !slices.Equal(got, []PromptBlockKind{BlockBase, BlockSoul, BlockRuntime, BlockSkills}) {
		t.Errorf("block kinds = %v, want no memory block", got)
	}
	if len(spec.Sources) != 0 {
		t.Errorf("sources = %d, want none with memory disabled", len(spec.Sources))
	}
}

// The legacy branch (manual MemoryFiles under a disabled memory system) is
// unreachable through BuildSystemPrompt but reachable through a hand-built
// Builder; its bytes must land in an unattributed other block.
func TestBuildSpec_LegacyMemoryFilesOtherBlock(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "0")
	dir := t.TempDir()
	b := NewBuilder(dir)
	b.MemoryFiles = []MemoryFile{{Path: filepath.Join(dir, "notes.md"), Content: "durable note"}}
	spec := b.BuildSpec()

	if got := blockKinds(spec); !slices.Equal(got, []PromptBlockKind{BlockBase, BlockSoul, BlockRuntime, BlockOther}) {
		t.Fatalf("block kinds = %v, want the legacy memory bytes in an other block", got)
	}
	if !strings.Contains(spec.Text, FormatMemorySection(b.MemoryFiles)) {
		t.Error("Text lacks the FormatMemorySection bytes")
	}
	if len(spec.Sources) != 0 {
		t.Errorf("sources = %d, want none — legacy memory bytes carry no claimable source", len(spec.Sources))
	}
}

func TestBuildSpec_NoSkillsNoMemory(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "0")
	b := NewBuilder(t.TempDir())
	spec := b.BuildSpec()

	if got := blockKinds(spec); !slices.Equal(got, []PromptBlockKind{BlockBase, BlockSoul, BlockRuntime}) {
		t.Errorf("block kinds = %v, want the minimal [base soul runtime] layout", got)
	}
	if spec.Text != "{{SYSTEM}}\n\n{{SOUL}}"+b.RuntimeInfo() {
		t.Errorf("Text = %q, want base stub + soul stub + runtime info", firstRunes(spec.Text, 40))
	}
}

func TestWithVoiceBlock(t *testing.T) {
	b, memDir, _ := newSpecTestBuilder(t)
	b.SkillListing = "- alpha — runs checks"
	inj, ok := ReadMemoryInjection(memDir)
	if !ok {
		t.Fatal("ReadMemoryInjection returned false; typed memory must be enabled")
	}
	canonical := b.BuildSpec()
	spec := canonical.WithMemoryBlock(inj)
	blocksBefore := slices.Clone(spec.Blocks)
	textBefore := spec.Text

	voiced := spec.WithVoiceBlock()

	if got := blockKinds(voiced); !slices.Equal(got, []PromptBlockKind{BlockBase, BlockSoul, BlockRuntime, BlockMemory, BlockSkills, BlockVoice}) {
		t.Fatalf("voiced kinds = %v, want the voice block appended last", got)
	}
	if voiced.Blocks[len(voiced.Blocks)-1].Text != "\n\n"+VoicePromptBlock {
		t.Error("voice block text must carry its leading separator")
	}
	if len(spec.Blocks) != len(blocksBefore) || spec.Text != textBefore || !slices.Equal(spec.Blocks, blocksBefore) {
		t.Error("WithVoiceBlock mutated the receiver — callers share the old spec value")
	}
	// The memoryless side of the byte pairing: the canonical BuildSpec has
	// no memory block, so its voice pairing is the pure string-path check.
	// The memory+voice byte pairing is pinned by
	// TestWithMemoryBlock_ByteLayoutEqualsLegacyBuild's voiced subtest.
	if canonical.WithVoiceBlock().Text != AppendVoiceBlock(b.Build()) {
		t.Error("canonical WithVoiceBlock().Text != AppendVoiceBlock(Build()) — the byte pairing with the string path broke")
	}
	if len(voiced.Sources) != len(spec.Sources) {
		t.Errorf("voiced sources = %d, want the receiver's %d carried over", len(voiced.Sources), len(spec.Sources))
	}

	// Empty spec: the voice block alone, mirroring AppendVoiceBlock("").
	for _, empty := range []*SystemPrompt{nil, {}} {
		got := empty.WithVoiceBlock()
		if got.Text != VoicePromptBlock || len(got.Blocks) != 1 || got.Blocks[0].Kind != BlockVoice {
			t.Errorf("empty spec WithVoiceBlock = %v, want a lone voice block", blockKinds(got))
		}
		// The block text is what BlockTexts/flattening consumers read; without
		// it the lone section renders empty even though Text is right.
		if got.Blocks[0].Text != VoicePromptBlock {
			t.Errorf("voice block text = %q, want VoicePromptBlock", got.Blocks[0].Text)
		}
		if got.Text != strings.Join(got.BlockTexts(), "") {
			t.Error("empty spec WithVoiceBlock broke the Text == Join(BlockTexts()) invariant")
		}
	}
}

func TestLiteralSystemPrompt(t *testing.T) {
	sp := LiteralSystemPrompt("hand-written prompt")
	if got := blockKinds(sp); !slices.Equal(got, []PromptBlockKind{BlockOther}) {
		t.Fatalf("kinds = %v, want a single other block", got)
	}
	if got := sp.BlockTexts(); len(got) != 1 || got[0] != "hand-written prompt" {
		t.Errorf("BlockTexts = %v, want the literal carried by the block", got)
	}
	if sp.Text != strings.Join(sp.BlockTexts(), "") {
		t.Error("literal spec broke the Text == Join(BlockTexts()) invariant")
	}
	if len(sp.Sources) != 0 {
		t.Errorf("sources = %d, want none for a hand-set prompt", len(sp.Sources))
	}
	if sp.Flatten() != "hand-written prompt" {
		t.Errorf("Flatten = %q, want the literal", sp.Flatten())
	}

	var nilSpec *SystemPrompt
	if nilSpec.Flatten() != "" {
		t.Error("nil spec Flatten must read as the empty prompt")
	}
	if nilSpec.BlockTexts() != nil {
		t.Error("nil spec BlockTexts must read as no blocks")
	}
}

func TestClaimPromptSources_AllClaimed(t *testing.T) {
	b, memDir, _ := newSpecTestBuilder(t)
	b.SkillListing = "- alpha — runs checks"
	inj, ok := ReadMemoryInjection(memDir)
	if !ok {
		t.Fatal("ReadMemoryInjection returned false; typed memory must be enabled")
	}
	spec := b.BuildSpec().WithMemoryBlock(inj)
	if len(spec.Sources) != 1 {
		t.Fatalf("fixture sources = %d, want 1", len(spec.Sources))
	}
	src := spec.Sources[0]

	// A second source in the same block, registered out of Start order: the
	// claim output must sort by Start regardless of registration order.
	srcSmall := src
	srcSmall.Start = 0
	srcSmall.End = 2
	multi := &SystemPrompt{Blocks: spec.Blocks, Sources: []PromptSource{src, srcSmall}}

	claims := ClaimPromptSources(spec.BlockTexts(), multi)

	if len(claims.Left) != 0 {
		t.Errorf("Left = %d, want none — every block is unchanged", len(claims.Left))
	}
	got := claims.ByBlock[src.Block]
	if len(got) != 2 {
		t.Fatalf("ByBlock[%d] = %d sources, want 2", src.Block, len(got))
	}
	if got[0].Start > got[1].Start {
		t.Errorf("ByBlock[%d] order = [%d,%d], want Start-ascending", src.Block, got[0].Start, got[1].Start)
	}
	if got[1] != src || got[0] != srcSmall {
		t.Error("claimed sources differ from the registered ones")
	}
}

func TestClaimPromptSources_ChangedBlockGoesLeft(t *testing.T) {
	b, memDir, _ := newSpecTestBuilder(t)
	inj, ok := ReadMemoryInjection(memDir)
	if !ok {
		t.Fatal("ReadMemoryInjection returned false; typed memory must be enabled")
	}
	spec := b.BuildSpec().WithMemoryBlock(inj)
	src := spec.Sources[0]

	effective := spec.BlockTexts()
	effective[src.Block] = effective[src.Block][:len(effective[src.Block])-1] + "X"

	claims := ClaimPromptSources(effective, spec)
	if len(claims.Left) != 1 || claims.Left[0] != src {
		t.Fatalf("Left = %v, want the source whose block changed", claims.Left)
	}
	if len(claims.ByBlock) != 0 {
		t.Errorf("ByBlock = %v, want empty", claims.ByBlock)
	}
}

func TestClaimPromptSources_EffectiveLengthMismatchGoesLeft(t *testing.T) {
	b, memDir, _ := newSpecTestBuilder(t)
	b.SkillListing = "- alpha — runs checks"
	inj, ok := ReadMemoryInjection(memDir)
	if !ok {
		t.Fatal("ReadMemoryInjection returned false; typed memory must be enabled")
	}
	spec := b.BuildSpec().WithMemoryBlock(inj)
	src := spec.Sources[0]

	// Shorter: the memory block's index falls past the truncated prompt.
	short := spec.BlockTexts()[:src.Block]
	claims := ClaimPromptSources(short, spec)
	if len(claims.Left) != 1 || claims.Left[0] != src {
		t.Fatalf("shorter effective: Left = %v, want the source left by index", claims.Left)
	}

	// Longer via an inserted block: the memory bytes moved past their
	// registered index, so the same index now holds different bytes.
	shifted := slices.Insert(slices.Clone(spec.BlockTexts()), src.Block, "inserted preamble\n\n")
	claims = ClaimPromptSources(shifted, spec)
	if len(claims.Left) != 1 || claims.Left[0] != src {
		t.Fatalf("shifted effective: Left = %v, want the source left by the moved index", claims.Left)
	}

	// A negative block index can only come from a hand-built source; it must
	// not index into effective at all.
	negative := &SystemPrompt{Blocks: spec.Blocks, Sources: []PromptSource{{ID: "memory", Kind: BlockMemory, Block: -1, Start: 0, End: 1}}}
	claims = ClaimPromptSources(spec.BlockTexts(), negative)
	if len(claims.Left) != 1 || len(claims.ByBlock) != 0 {
		t.Fatalf("negative block index: Left = %v ByBlock = %v, want the source left", claims.Left, claims.ByBlock)
	}

	// A source registered past the spec's own block list must not index into
	// Blocks even when effective is long enough to hold the index.
	pastBlocks := &SystemPrompt{Blocks: spec.Blocks, Sources: []PromptSource{{ID: "memory", Kind: BlockMemory, Block: len(spec.Blocks), Start: 0, End: 1}}}
	claims = ClaimPromptSources(append(spec.BlockTexts(), "extra block"), pastBlocks)
	if len(claims.Left) != 1 || len(claims.ByBlock) != 0 {
		t.Fatalf("block past spec: Left = %v ByBlock = %v, want the source left", claims.Left, claims.ByBlock)
	}
}

func TestClaimPromptSources_NilSpec(t *testing.T) {
	claims := ClaimPromptSources([]string{"x"}, nil)
	if len(claims.Left) != 0 || len(claims.ByBlock) != 0 {
		t.Errorf("nil spec claims = %+v, want empty", claims)
	}
}

// Claim boundaries on hand-built specs: block 0 is claimable, a source one
// past the effective list goes Left, a Left source must not end the scan,
// and equal-Start ties keep registration order — consumers pick by position
// (the breakdown's findClaimedMemorySource returns the first claimed).
func TestClaimPromptSources_Boundaries(t *testing.T) {
	oneBlock := &SystemPrompt{
		Blocks:  []PromptBlock{{Kind: BlockMemory, Text: "memory bytes"}},
		Sources: []PromptSource{{ID: "memory", Kind: BlockMemory, Block: 0, Start: 0, End: len("memory bytes")}},
	}
	claims := ClaimPromptSources([]string{"memory bytes"}, oneBlock)
	if len(claims.Left) != 0 || len(claims.ByBlock[0]) != 1 || claims.ByBlock[0][0] != oneBlock.Sources[0] {
		t.Fatalf("block 0: Left = %v ByBlock = %v, want the source claimed", claims.Left, claims.ByBlock)
	}

	// One past the effective list is out of range even though the index is a
	// legal shape against the spec's own longer block list.
	pastEffective := &SystemPrompt{
		Blocks: []PromptBlock{
			{Kind: BlockOther, Text: "first"},
			{Kind: BlockMemory, Text: "memory bytes"},
		},
		Sources: []PromptSource{{ID: "memory", Kind: BlockMemory, Block: 1, Start: 0, End: 4}},
	}
	claims = ClaimPromptSources([]string{"first"}, pastEffective)
	if len(claims.Left) != 1 || claims.Left[0] != pastEffective.Sources[0] || len(claims.ByBlock) != 0 {
		t.Fatalf("block == len(effective): Left = %v ByBlock = %v, want the source left", claims.Left, claims.ByBlock)
	}

	// The first source's block changed, so it goes Left — the scan must reach
	// the second source and claim it anyway.
	twoBlock := &SystemPrompt{
		Blocks: []PromptBlock{
			{Kind: BlockOther, Text: "first"},
			{Kind: BlockMemory, Text: "second"},
		},
		Sources: []PromptSource{
			{ID: "stale", Block: 0, Start: 0, End: 5},
			{ID: "memory", Kind: BlockMemory, Block: 1, Start: 0, End: 6},
		},
	}
	claims = ClaimPromptSources([]string{"CHANGED", "second"}, twoBlock)
	if len(claims.Left) != 1 || claims.Left[0] != twoBlock.Sources[0] {
		t.Fatalf("Left = %v, want only the stale source", claims.Left)
	}
	if len(claims.ByBlock[1]) != 1 || claims.ByBlock[1][0] != twoBlock.Sources[1] {
		t.Fatalf("ByBlock[1] = %v, want the second source still claimed after a Left", claims.ByBlock[1])
	}

	tieA := PromptSource{ID: "a", Kind: BlockMemory, Block: 0, Start: 2, End: 5}
	tieB := PromptSource{ID: "b", Kind: BlockMemory, Block: 0, Start: 2, End: 7}
	ties := &SystemPrompt{
		Blocks:  []PromptBlock{{Kind: BlockMemory, Text: "0123456789"}},
		Sources: []PromptSource{tieA, tieB},
	}
	claims = ClaimPromptSources([]string{"0123456789"}, ties)
	if got := claims.ByBlock[0]; len(got) != 2 || got[0] != tieA || got[1] != tieB {
		t.Fatalf("ByBlock[0] = %v, want registration order for the equal-Start tie", got)
	}
}

func TestExpandRequestStubs(t *testing.T) {
	// Default branch: isolated home without SYSTEM.md/SOUL.md.
	t.Setenv("HOME", t.TempDir())
	raw := "A {{SYSTEM}} B {{SOUL}} C {{MODEL}} D {{MODALITIES}} E {{SYSTEM}} F {{SOUL}} G {{MODEL}} H {{MODALITIES}}"
	got := ExpandRequestStubs(raw, "claude-test", []string{"text", "image"})
	want := "A " + DefaultBasePrompt() + " B " + SoulExpansion() + " C claude-test D text+image E {{SYSTEM}} F {{SOUL}} G {{MODEL}} H {{MODALITIES}}"
	if got != want {
		t.Errorf("default expansion mismatch: got %q, want %q", firstRunes(got, 60), firstRunes(want, 60))
	}

	if got := ExpandRequestStubs("M={{MODALITIES}}", "m", nil); got != "M=text" {
		t.Errorf("nil modalities = %q, want text", got)
	}

	// File branch: SYSTEM.md/SOUL.md present in the isolated home.
	home := t.TempDir()
	t.Setenv("HOME", home)
	gbotDir := filepath.Join(home, ".gbot")
	if err := os.MkdirAll(gbotDir, 0o755); err != nil {
		t.Fatalf("mkdir .gbot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gbotDir, "SYSTEM.md"), []byte("my system rules"), 0o644); err != nil {
		t.Fatalf("create SYSTEM.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gbotDir, "SOUL.md"), []byte("my soul"), 0o644); err != nil {
		t.Fatalf("create SOUL.md: %v", err)
	}
	got = ExpandRequestStubs("{{SYSTEM}}\n\n{{SOUL}}", "m", []string{"text"})
	if got != "my system rules\n\n"+SoulExpansion() {
		t.Errorf("file expansion = %q, want SYSTEM.md bytes + SoulExpansion", firstRunes(got, 40))
	}
	if !strings.Contains(got, "my soul") {
		t.Error("SoulExpansion must embed the SOUL.md bytes when the file exists")
	}
}

func firstRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// canonicalSpec builds the memoryless three-block head by hand: the layout
// BuildSpec emits in its canonical (pre-injection) form. Hand assembly keeps
// the test independent of which side of the lifecycle flip the Builder is on.
func canonicalSpec(b *Builder) *SystemPrompt {
	runtimeInfo := b.RuntimeInfo()
	return &SystemPrompt{
		Blocks: []PromptBlock{
			{Kind: BlockBase, Text: "{{SYSTEM}}"},
			{Kind: BlockSoul, Text: "\n\n{{SOUL}}"},
			{Kind: BlockRuntime, Text: runtimeInfo},
		},
		Text: "{{SYSTEM}}" + "\n\n{{SOUL}}" + runtimeInfo,
	}
}

// The injected layout must be byte-identical to the legacy baked-in one, in
// every production shape — including the voiced-without-skills spec where
// tail-appending memory would land it after the voice block.
func TestWithMemoryBlock_ByteLayoutEqualsLegacyBuild(t *testing.T) {
	b, memDir, memPrompt := newSpecTestBuilder(t)
	inj, ok := ReadMemoryInjection(memDir)
	if !ok || inj.Prompt != memPrompt {
		t.Fatalf("ReadMemoryInjection = (%q, %v), want the builder's memory prompt", firstRunes(inj.Prompt, 20), ok)
	}
	listing := "- alpha — runs checks"

	t.Run("memoryless head, no skills no voice", func(t *testing.T) {
		canonical := canonicalSpec(b)
		injected := canonical.WithMemoryBlock(inj)
		if got := blockKinds(injected); !slices.Equal(got, []PromptBlockKind{BlockBase, BlockSoul, BlockRuntime, BlockMemory}) {
			t.Fatalf("kinds = %v, want memory tail-inserted", got)
		}
		want := "{{SYSTEM}}" + "\n\n{{SOUL}}" + b.RuntimeInfo() + "\n\n" + memPrompt
		if injected.Text != want {
			t.Errorf("text (len %d) != legacy assembly (len %d)", len(injected.Text), len(want))
		}
		if injected.Text != strings.Join(injected.BlockTexts(), "") {
			t.Error("Text != Join(BlockTexts()) — the flatten invariant is broken")
		}
	})

	t.Run("skills present, memory slots before skills", func(t *testing.T) {
		canonical := canonicalSpec(b)
		canonical.Blocks = append(slices.Clone(canonical.Blocks), PromptBlock{Kind: BlockSkills, Text: "\n\n## Available Skills\n\n" + listing})
		canonical.Text = canonical.Text + "\n\n## Available Skills\n\n" + listing
		injected := canonical.WithMemoryBlock(inj)
		if got := blockKinds(injected); !slices.Equal(got, []PromptBlockKind{BlockBase, BlockSoul, BlockRuntime, BlockMemory, BlockSkills}) {
			t.Fatalf("kinds = %v, want memory before skills", got)
		}
		want := "{{SYSTEM}}" + "\n\n{{SOUL}}" + b.RuntimeInfo() + "\n\n" + memPrompt + "\n\n## Available Skills\n\n" + listing
		if injected.Text != want {
			t.Errorf("text (len %d) != legacy assembly (len %d)", len(injected.Text), len(want))
		}
	})

	t.Run("voiced without skills, memory slots before voice", func(t *testing.T) {
		// BuildSkillListing(nil) == "" is a real production shape: a voiced
		// session with no skills must keep [base soul runtime memory voice],
		// not tail-append memory behind voice.
		injected := canonicalSpec(b).WithVoiceBlock().WithMemoryBlock(inj)
		if got := blockKinds(injected); !slices.Equal(got, []PromptBlockKind{BlockBase, BlockSoul, BlockRuntime, BlockMemory, BlockVoice}) {
			t.Fatalf("kinds = %v, want memory before the voice block", got)
		}
		want := "{{SYSTEM}}" + "\n\n{{SOUL}}" + b.RuntimeInfo() + "\n\n" + memPrompt + "\n\n" + VoicePromptBlock
		if injected.Text != want {
			t.Errorf("text (len %d) != legacy assembly (len %d)", len(injected.Text), len(want))
		}
	})

	t.Run("source registration matches the legacy span", func(t *testing.T) {
		injected := canonicalSpec(b).WithMemoryBlock(inj)
		if len(injected.Sources) != 1 {
			t.Fatalf("sources = %d, want the memory source", len(injected.Sources))
		}
		src := injected.Sources[0]
		if src.ID != "memory" || src.Kind != BlockMemory || src.Block != 3 {
			t.Errorf("source = %+v, want the memory source at block 3", src)
		}
		if src.Start != 2 || src.End != 2+len(memPrompt) {
			t.Errorf("source span = [%d,%d), want [2,%d) (skip the separator)", src.Start, src.End, 2+len(memPrompt))
		}
		if src.Path != filepath.Join(memDir, "MEMORY.md") {
			t.Errorf("source path = %q, want %q", src.Path, filepath.Join(memDir, "MEMORY.md"))
		}
		if got := injected.SourceText(src); got != memPrompt {
			t.Errorf("SourceText (len %d) != the memory prompt (len %d)", len(got), len(memPrompt))
		}
	})

	t.Run("receiver is not mutated", func(t *testing.T) {
		canonical := canonicalSpec(b)
		blocksBefore := slices.Clone(canonical.Blocks)
		textBefore := canonical.Text
		canonical.WithMemoryBlock(inj)
		if canonical.Text != textBefore || !slices.Equal(canonical.Blocks, blocksBefore) {
			t.Error("WithMemoryBlock mutated the receiver — callers share the canonical value")
		}
	})
}

// Sources registered after the insert position must shift with their blocks:
// the insert moves block indices, and a source left pointing at its old
// index would attribute the wrong block's bytes.
func TestWithMemoryBlock_ShiftsLaterSourceIndices(t *testing.T) {
	skillsText := "\n\n## Available Skills\n\n- alpha: runs checks"
	spec := &SystemPrompt{
		Blocks: []PromptBlock{
			{Kind: BlockBase, Text: "base text"},
			{Kind: BlockSkills, Text: skillsText},
		},
		Text:    "base text" + skillsText,
		Sources: []PromptSource{{ID: "skills", Kind: BlockSkills, Block: 1, Start: 2, End: len(skillsText)}},
	}
	inj := MemoryInjection{Prompt: "memory prompt bytes", Path: "/mem/MEMORY.md"}

	injected := spec.WithMemoryBlock(inj)

	if got := blockKinds(injected); !slices.Equal(got, []PromptBlockKind{BlockBase, BlockMemory, BlockSkills}) {
		t.Fatalf("kinds = %v, want memory between base and skills", got)
	}
	if len(injected.Sources) != 2 {
		t.Fatalf("sources = %d, want the shifted skills source + the new memory source", len(injected.Sources))
	}
	shifted := injected.Sources[0]
	if shifted.Block != 2 {
		t.Errorf("shifted skills source block = %d, want 2 (one past the insert)", shifted.Block)
	}
	if got := injected.SourceText(shifted); got != skillsText[2:] {
		t.Errorf("shifted SourceText = %q, want the skills span %q", got, skillsText[2:])
	}
	mem := injected.Sources[1]
	if mem.Block != 1 || mem.Start != 2 || mem.End != 2+len(inj.Prompt) {
		t.Errorf("memory source = %+v, want block 1 span [2,%d)", mem, 2+len(inj.Prompt))
	}
	if got := injected.SourceText(mem); got != inj.Prompt {
		t.Errorf("memory SourceText = %q, want the injected prompt", got)
	}
}

// Skills AND voice both present: memory slots before the FIRST of them, so
// the order is [base soul runtime memory skills voice] — a scan that keeps
// running past the first match would slot memory before the last one
// instead, after skills.
func TestWithMemoryBlock_SkillsAndVoiceOrder(t *testing.T) {
	b, memDir, memPrompt := newSpecTestBuilder(t)
	inj := MemoryInjection{Prompt: memPrompt, Path: filepath.Join(memDir, "MEMORY.md")}
	skillsText := "\n\n## Available Skills\n\n- alpha: runs checks"
	voiceText := "\n\n" + VoicePromptBlock
	canonical := canonicalSpec(b)
	canonical.Blocks = append(slices.Clone(canonical.Blocks),
		PromptBlock{Kind: BlockSkills, Text: skillsText},
		PromptBlock{Kind: BlockVoice, Text: voiceText})
	canonical.Text = canonical.Text + skillsText + voiceText

	injected := canonical.WithMemoryBlock(inj)

	wantKinds := []PromptBlockKind{BlockBase, BlockSoul, BlockRuntime, BlockMemory, BlockSkills, BlockVoice}
	if got := blockKinds(injected); !slices.Equal(got, wantKinds) {
		t.Fatalf("kinds = %v, want memory before the first skills/voice: %v", got, wantKinds)
	}
	want := "{{SYSTEM}}" + "\n\n{{SOUL}}" + b.RuntimeInfo() + "\n\n" + memPrompt + skillsText + voiceText
	if injected.Text != want {
		t.Errorf("text (len %d) != assembly (len %d)", len(injected.Text), len(want))
	}
	if len(injected.Sources) != 1 || injected.Sources[0].Block != 3 {
		t.Errorf("memory source = %+v, want the source registered at block 3 (the first skills/voice slot)", injected.Sources)
	}
}

// The injected spec carries the canonical's MemoryDir: the transient
// re-read must resolve the same dir the assembly did, or the transient
// layer reads a different memory store than the one the spec was built for.
func TestWithMemoryBlock_CarriesMemoryDir(t *testing.T) {
	b, memDir, memPrompt := newSpecTestBuilder(t)
	spec := b.BuildSpec()
	if spec.MemoryDir != memDir {
		t.Fatalf("precondition: spec.MemoryDir = %q, want the builder override %q", spec.MemoryDir, memDir)
	}
	injected := spec.WithMemoryBlock(MemoryInjection{Prompt: memPrompt, Path: filepath.Join(memDir, "MEMORY.md")})
	if injected.MemoryDir != memDir {
		t.Errorf("injected.MemoryDir = %q, want the carried %q", injected.MemoryDir, memDir)
	}
	if got := MemoryDirFor(injected, "/some-other-workspace"); got != memDir {
		t.Errorf("MemoryDirFor = %q, want the carried override %q — the transient re-read would resolve a different dir", got, memDir)
	}
}

func TestWithMemoryBlock_EmptyInjection(t *testing.T) {
	b, _, _ := newSpecTestBuilder(t)
	canonical := canonicalSpec(b)
	if got := canonical.WithMemoryBlock(MemoryInjection{}); got != canonical {
		t.Error("empty injection must return the receiver as-is")
	}
	if got := canonical.WithMemoryBlock(MemoryInjection{Path: "/x"}); got != canonical {
		t.Error("path-only injection has no bytes to add and must return the receiver as-is")
	}
}

// Empty-spec shape mirrors WithVoiceBlock's lone-block rule, except the
// memory block carries its source: the whole block is the span (no leading
// separator to skip).
func TestWithMemoryBlock_EmptySpec(t *testing.T) {
	inj := MemoryInjection{Prompt: "lone memory prompt", Path: "/mem/MEMORY.md"}
	for _, empty := range []*SystemPrompt{nil, {}} {
		got := empty.WithMemoryBlock(inj)
		if got.Text != inj.Prompt {
			t.Errorf("empty spec text = %q, want the injection prompt", got.Text)
		}
		if len(got.Blocks) != 1 || got.Blocks[0].Kind != BlockMemory || got.Blocks[0].Text != inj.Prompt {
			t.Errorf("empty spec blocks = %v, want a lone memory block", blockKinds(got))
		}
		if len(got.Sources) != 1 {
			t.Fatalf("empty spec sources = %d, want the memory source", len(got.Sources))
		}
		src := got.Sources[0]
		if src.Block != 0 || src.Start != 0 || src.End != len(inj.Prompt) || src.Path != inj.Path {
			t.Errorf("empty spec source = %+v, want block 0 span [0,%d) at the injection path", src, len(inj.Prompt))
		}
		if got.SourceText(src) != inj.Prompt {
			t.Errorf("empty spec SourceText = %q, want the whole prompt", got.SourceText(src))
		}
	}
}

func TestReadMemoryInjection_Disabled(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "0")
	inj, ok := ReadMemoryInjection(t.TempDir())
	if ok || inj.Prompt != "" || inj.Path != "" {
		t.Errorf("ReadMemoryInjection(disabled) = (%q, %q, %v), want empty and false", inj.Prompt, inj.Path, ok)
	}
}

// An empty index is not an error: the placeholder prompt is real bytes the
// request carries, so ok is true and the path still points at the
// entrypoint file.
func TestReadMemoryInjection_EmptyIndex(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "1")
	t.Setenv("HOME", t.TempDir())
	memDir := t.TempDir()

	inj, ok := ReadMemoryInjection(memDir)
	if !ok {
		t.Fatal("ReadMemoryInjection(empty index) ok = false, want true (placeholder prompt)")
	}
	if !strings.Contains(inj.Prompt, "currently empty") {
		t.Errorf("prompt lacks the empty placeholder: %q", firstRunes(inj.Prompt, 40))
	}
	if inj.Path != filepath.Join(memDir, "MEMORY.md") {
		t.Errorf("path = %q, want the entrypoint in the memory dir", inj.Path)
	}
}

func TestReadMemoryInjection_Content(t *testing.T) {
	_, memDir, memPrompt := newSpecTestBuilder(t)
	inj, ok := ReadMemoryInjection(memDir)
	if !ok {
		t.Fatal("ReadMemoryInjection ok = false, want true with a populated index")
	}
	if inj.Prompt != memPrompt {
		t.Errorf("prompt (len %d) != FormatMemoryPrompt output (len %d) from the same builder fixture", len(inj.Prompt), len(memPrompt))
	}
	if inj.Path != filepath.Join(memDir, "MEMORY.md") {
		t.Errorf("path = %q, want the entrypoint in the memory dir", inj.Path)
	}
}

// MemoryDirFor is the spec-side resolution: the spec's own dir when set,
// otherwise the workingDir-derived default — the same rule the Builder-era
// source path used.
func TestMemoryDirFor(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workingDir := t.TempDir()
	def := long.GetMemoryPath(workingDir)

	if got := MemoryDirFor(nil, workingDir); got != def {
		t.Errorf("nil spec dir = %q, want the default %q", got, def)
	}
	if got := MemoryDirFor(&SystemPrompt{}, workingDir); got != def {
		t.Errorf("empty spec dir = %q, want the default %q", got, def)
	}
	if got := MemoryDirFor(&SystemPrompt{MemoryDir: "/override"}, workingDir); got != "/override" {
		t.Errorf("spec override dir = %q, want /override", got)
	}
}
