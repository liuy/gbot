// Package context assembles the system prompt context for each LLM call.
//
// Source reference: context.ts, utils/claudemd.ts
package context

import (
	"github.com/liuy/gbot/pkg/memory/long"
)

// Builder assembles the system prompt context.
// Source: context.ts — builds the full system prompt from components.
type Builder struct {
	// WorkingDir is the current working directory — where bash runs,
	// where the LLM operates (reads, writes, searches files).
	WorkingDir string

	// ProjectDir is the gbot state directory (~/.gbot/daemon or project-derived).
	// Contains gbot.log, gbot.pid, memory/, session_notes/, file-history/, meta.json.
	ProjectDir string

	// SkillListing is the formatted skill listing within context window budget.
	SkillListing string

	// MemoryFiles are loaded memory files for the system prompt.
	MemoryFiles []MemoryFile

	// MemoryDirOverride, when non-empty, replaces the workingDir-derived memory path.
	MemoryDirOverride string

	// Runtime, when set, replaces the environment collection in RuntimeInfo —
	// the refresh path supplies the snapshot it collected for the signature so
	// the rebuilt bytes and the signature can never disagree. nil collects.
	Runtime *RuntimeInfoSnapshot

	// MaxTokens is the token budget for the system prompt.
	MaxTokens int
}

// NewBuilder creates a new context builder.
func NewBuilder(workingDir string) *Builder {
	return &Builder{
		WorkingDir: workingDir,
		MaxTokens:  100000, // Will be dynamically calculated
	}
}

// Build assembles the full system prompt.
// Source: context.ts — the complete context assembly algorithm.
func (b *Builder) Build() string {
	return b.BuildSpec().Text
}

// BuildSpec assembles the canonical prompt: base, soul, runtime, legacy
// other block, skills. The typed-memory prompt is deliberately absent — it
// is the transient layer's cold-moment injection (SystemPrompt.WithMemoryBlock
// over ReadMemoryInjection), never baked in, so MEMORY.md freshness changes
// without touching the canonical's rebuild signature. The legacy memory
// branch (manual MemoryFiles
// under a disabled memory system — unreachable through BuildSystemPrompt,
// which never loads files under a disabled memory system) stays an
// unattributed other block: with memory enabled it would double-bill the
// bytes the transient layer injects anyway.
func (b *Builder) BuildSpec() *SystemPrompt {
	var blocks []PromptBlock

	// 1. Base system prompt template
	blocks = append(blocks, PromptBlock{Kind: BlockBase, Text: b.BaseSystemPrompt()})

	// 2. SOUL placeholder — right after SYSTEM, before operational context
	blocks = append(blocks, PromptBlock{Kind: BlockSoul, Text: "\n\n{{SOUL}}"})

	// 3. Platform info
	blocks = append(blocks, PromptBlock{Kind: BlockRuntime, Text: b.RuntimeInfo()})

	// 4. Legacy manual memory files — only when the typed-memory system is
	// off; the transient layer never runs in that state, so no double billing.
	if len(b.MemoryFiles) > 0 && !long.IsAutoMemoryEnabled() {
		blocks = append(blocks, PromptBlock{Kind: BlockOther, Text: FormatMemorySection(b.MemoryFiles)})
	}

	// 5. Skill listing
	if b.SkillListing != "" {
		blocks = append(blocks, PromptBlock{Kind: BlockSkills, Text: "\n\n## Available Skills\n\n" + b.SkillListing})
	}

	return &SystemPrompt{
		Blocks:    blocks,
		Text:      joinBlockTexts(blocks),
		MemoryDir: memoryDirFor(b.WorkingDir, b.MemoryDirOverride),
	}
}
