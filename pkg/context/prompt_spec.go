package context

import (
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/liuy/gbot/pkg/memory/long"
)

// PromptBlockKind names one block of the assembled system prompt. The string
// values double as the wui context panel's section IDs — SEGMENT_I18N in
// web/ui/src/header.ts keys on exactly these spellings — so renaming a kind
// breaks the panel's labels, not just Go code.
type PromptBlockKind string

const (
	BlockBase    PromptBlockKind = "base"
	BlockSoul    PromptBlockKind = "soul"
	BlockRuntime PromptBlockKind = "runtime"
	BlockMemory  PromptBlockKind = "memory"
	BlockSkills  PromptBlockKind = "skills"
	BlockVoice   PromptBlockKind = "voice"
	BlockOther   PromptBlockKind = "other" // hand-set prompts, legacy memory branch
)

// PromptBlock is one WriteString unit of the Build assembly. The first block
// carries no separator; every later block's Text starts with the "\n\n" that
// separates it from its predecessor, so a plain concat of block texts
// reproduces the assembled prompt byte for byte.
type PromptBlock struct {
	Kind PromptBlockKind
	Text string
}

// PromptSource registers a prompt segment that owns an independent token
// bucket in the /context breakdown. Today memory is the only such segment.
// Start/End index into the owning block's Text, skipping its leading
// separator: the two separator bytes stay in the generic base bucket, which
// is <1 token of estimate noise versus the pre-structured estimator.
type PromptSource struct {
	ID    string // "memory"
	Kind  PromptBlockKind
	Label string // informational; the wire does not carry it
	Path  string
	Block int
	Start int
	End   int
}

// SystemPrompt is the immutable structured form of a built system prompt.
// Construction computes Text; nothing mutates the value afterwards, so
// readers can share one pointer without locking.
type SystemPrompt struct {
	Blocks  []PromptBlock
	Sources []PromptSource
	Text    string // == strings.Join(BlockTexts(), "")
	// MemoryDir is the memory directory the canonical assembly resolved —
	// the dir the engine's transient injection re-reads at each cold moment.
	// Empty on literal and hand-built specs (no memory lifecycle attached).
	MemoryDir string
}

// LiteralSystemPrompt wraps a hand-set prompt string as a single unattributed
// block — dream's static prompt, sub-engine prompts, tests. No sources means
// the breakdown cannot attribute buckets it never assembled.
func LiteralSystemPrompt(text string) *SystemPrompt {
	blocks := []PromptBlock{{Kind: BlockOther, Text: text}}
	return &SystemPrompt{Blocks: blocks, Text: text}
}

// Flatten returns the prompt bytes; nil reads as the empty prompt so callers
// never need a nil branch.
func (sp *SystemPrompt) Flatten() string {
	if sp == nil {
		return ""
	}
	return sp.Text
}

// BlockTexts returns the block texts in order; nil spec reads as no blocks.
func (sp *SystemPrompt) BlockTexts() []string {
	if sp == nil {
		return nil
	}
	out := make([]string, len(sp.Blocks))
	for i, b := range sp.Blocks {
		out[i] = b.Text
	}
	return out
}

// ClampSpan narrows a source's [Start, End) into textLen — the same clamp
// the read side (SourceText) applies — so a partially-valid span carves the
// same bytes the memory bucket bills. ok is false when nothing remains.
func ClampSpan(src PromptSource, textLen int) (start, end int, ok bool) {
	start = min(max(src.Start, 0), textLen)
	end = min(max(src.End, 0), textLen)
	return start, end, start < end
}

// SourceText returns the registered span of a source. Out-of-range indices
// clamp instead of panicking: a caller holding a stale source against a
// rewritten spec gets empty text, not a crash.
func (sp *SystemPrompt) SourceText(src PromptSource) string {
	if sp == nil || src.Block < 0 || src.Block >= len(sp.Blocks) {
		return ""
	}
	block := sp.Blocks[src.Block].Text
	start, end, ok := ClampSpan(src, len(block))
	if !ok {
		return ""
	}
	return block[start:end]
}

// WithVoiceBlock returns a copy of sp with the voice block appended — the
// structured counterpart of AppendVoiceBlock. The receiver is never mutated:
// app-layer prompt swaps hand out new spec values, and an in-place append
// would retroactively change what every reader of the old spec sees. An empty
// spec yields only the voice block, matching AppendVoiceBlock's empty-string
// rule (no leading blank line).
func (sp *SystemPrompt) WithVoiceBlock() *SystemPrompt {
	if sp == nil || sp.Text == "" {
		return &SystemPrompt{
			Blocks: []PromptBlock{{Kind: BlockVoice, Text: VoicePromptBlock}},
			Text:   VoicePromptBlock,
		}
	}
	blocks := make([]PromptBlock, len(sp.Blocks), len(sp.Blocks)+1)
	copy(blocks, sp.Blocks)
	blocks = append(blocks, PromptBlock{Kind: BlockVoice, Text: "\n\n" + VoicePromptBlock})
	return &SystemPrompt{
		Blocks:  blocks,
		Sources: slices.Clone(sp.Sources),
		Text:    sp.Text + "\n\n" + VoicePromptBlock,
	}
}

// PromptSourceClaims is the attribution of a SystemPrompt's sources against
// the effective block texts a consumer sees. Source refs (bp reference:
// omp context-usage.ts claimPromptSources).
type PromptSourceClaims struct {
	ByBlock map[int][]PromptSource // per block, ordered by Start
	Left    []PromptSource         // block changed, moved, or out of range
}

// ClaimPromptSources attributes each source whose block the effective prompt
// still holds unchanged at the same index; a block that changed or moved
// leaves its sources unclaimed. Unclaimed bytes are simply not carved out —
// they stay in the generic bucket rather than gaining a fabricated
// attribution. The engine's own call site passes the same blocks the spec
// was built from, so every source claims today; the seam exists for callers
// whose effective prompt genuinely diverges (omp's status line, and future
// per-turn injected blocks, which land in Left).
func ClaimPromptSources(effective []string, sp *SystemPrompt) PromptSourceClaims {
	claims := PromptSourceClaims{ByBlock: map[int][]PromptSource{}}
	if sp == nil {
		return claims
	}
	for _, src := range sp.Sources {
		if src.Block < 0 || src.Block >= len(effective) || src.Block >= len(sp.Blocks) ||
			effective[src.Block] != sp.Blocks[src.Block].Text {
			claims.Left = append(claims.Left, src)
			continue
		}
		claims.ByBlock[src.Block] = append(claims.ByBlock[src.Block], src)
	}
	for _, list := range claims.ByBlock {
		sort.Slice(list, func(i, j int) bool { return list[i].Start < list[j].Start })
	}
	return claims
}

// ExpandRequestStubs expands the four request-path stubs in one string:
// {{SYSTEM}} → SYSTEM.md (default prompt fallback), {{SOUL}} → the persona
// wrapper, {{MODEL}}, and {{MODALITIES}} (empty list reads as "text"). Each
// stub replaces only its first occurrence. callLLM, DumpAPIRequest, and the
// breakdown estimator previously spelled this sequence out independently and
// drifted apart; sharing one function pins them to identical bytes.
func ExpandRequestStubs(text, model string, modalities []string) string {
	systemText, _ := LoadSystemFile()
	if systemText == "" {
		systemText = DefaultBasePrompt()
	}
	text = strings.Replace(text, "{{SYSTEM}}", systemText, 1)
	text = strings.Replace(text, "{{SOUL}}", SoulExpansion(), 1)
	text = strings.Replace(text, "{{MODEL}}", model, 1)
	if len(modalities) == 0 {
		modalities = []string{"text"}
	}
	text = strings.Replace(text, "{{MODALITIES}}", strings.Join(modalities, "+"), 1)
	return text
}

// joinBlockTexts is the single spelling of the blocks→text invariant.
func joinBlockTexts(blocks []PromptBlock) string {
	var b strings.Builder
	for _, block := range blocks {
		b.WriteString(block.Text)
	}
	return b.String()
}

// MemoryInjection is one fresh read of the typed-memory prompt — the
// transient half of the prompt lifecycle: canonical assembly keeps the
// prompt out, and the engine injects it at each cold moment from this value.
type MemoryInjection struct {
	Prompt string
	Path   string
}

// ReadMemoryInjection reads the typed-memory prompt for memoryDir at call
// time. ok is false when memory is disabled or the prompt is empty — nothing
// to inject, and the caller keeps the canonical prompt as-is.
func ReadMemoryInjection(memoryDir string) (MemoryInjection, bool) {
	prompt := long.BuildMemoryPromptDir(memoryDir)
	if prompt == "" {
		return MemoryInjection{}, false
	}
	return MemoryInjection{
		Prompt: prompt,
		Path:   filepath.Join(memoryDir, long.EntrypointName),
	}, true
}

// WithMemoryBlock returns a copy of sp with the memory block inserted before
// the first skills/voice block (tail when neither exists) and its source
// registered, span [2, 2+len) inside the inserted block — the same
// registration the pre-lifecycle Builder performed, so the breakdown's
// attribution and the wui accordion order are byte-identical to the baked-in
// layout. Inserting before skills OR voice, not skills alone: a voiced spec
// without skills is a real production shape, and tail-appending memory there
// would put the memory block after the voice block. The receiver is never
// mutated; sources after the insert position shift by one block so they keep
// pointing at their own blocks. An empty injection or empty spec follows
// WithVoiceBlock's single-block empty rule, with the source spanning the
// whole block (no leading separator to skip).
func (sp *SystemPrompt) WithMemoryBlock(inj MemoryInjection) *SystemPrompt {
	if inj.Prompt == "" {
		return sp
	}
	if sp == nil || sp.Text == "" {
		spec := &SystemPrompt{
			Blocks:  []PromptBlock{{Kind: BlockMemory, Text: inj.Prompt}},
			Text:    inj.Prompt,
			Sources: []PromptSource{memorySourceFor(inj, 0, 0, len(inj.Prompt))},
		}
		return spec
	}
	insert := len(sp.Blocks)
	for i, block := range sp.Blocks {
		if block.Kind == BlockSkills || block.Kind == BlockVoice {
			insert = i
			break
		}
	}
	blocks := make([]PromptBlock, 0, len(sp.Blocks)+1)
	blocks = append(blocks, sp.Blocks[:insert]...)
	blocks = append(blocks, PromptBlock{Kind: BlockMemory, Text: "\n\n" + inj.Prompt})
	blocks = append(blocks, sp.Blocks[insert:]...)
	sources := make([]PromptSource, 0, len(sp.Sources)+1)
	for _, src := range sp.Sources {
		if src.Block >= insert {
			src.Block++
		}
		sources = append(sources, src)
	}
	sources = append(sources, memorySourceFor(inj, insert, 2, len(inj.Prompt)))
	return &SystemPrompt{
		Blocks:    blocks,
		Sources:   sources,
		Text:      joinBlockTexts(blocks),
		MemoryDir: sp.MemoryDir,
	}
}

// memorySourceFor registers the injected memory block's source: start skips
// the block's leading separator (0 on the lone-block empty-spec shape)
// exactly like the Builder-era registration, so the memory bucket bills the
// same bytes as before.
func memorySourceFor(inj MemoryInjection, block, start, promptLen int) PromptSource {
	return PromptSource{
		ID:    "memory",
		Kind:  BlockMemory,
		Label: "Memory",
		Path:  inj.Path,
		Block: block,
		Start: start,
		End:   start + promptLen,
	}
}

// MemoryDirFor resolves the memory dir a spec's transient injection reads:
// the spec's resolved dir when set, otherwise the workingDir-derived default.
func MemoryDirFor(spec *SystemPrompt, workingDir string) string {
	if spec != nil && spec.MemoryDir != "" {
		return spec.MemoryDir
	}
	return long.GetMemoryPath(workingDir)
}
