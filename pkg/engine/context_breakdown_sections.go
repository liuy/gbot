// Section extraction for the wui context panel accordion. The spec's blocks
// are the Build assembly units; each block renders one accordion section with
// the display text the request path sends (count=1 stub expansions). Claimed
// memory blocks render nothing here — their bytes belong to the memory
// accordion via buildMemorySections.
package engine

import (
	"strings"

	"github.com/liuy/gbot/pkg/context"
	"github.com/liuy/gbot/pkg/memory/long"
)

// buildSystemPromptSections renders one section per block, in block order.
// Whitespace-only blocks render no section; a spec that yields no sections
// returns nil (the wire omits the field). An unclaimed memory block renders
// as "other": its bytes stayed in the generic bucket, and the wui
// SEGMENT_I18N table has no "memory" key, so the block's own kind spelling
// must not become the section id.
func (e *Engine) buildSystemPromptSections(
	spec *context.SystemPrompt,
	claims context.PromptSourceClaims,
	model string,
	modalities []string,
) []PromptSection {
	if spec == nil {
		return nil
	}
	if len(modalities) == 0 {
		modalities = []string{"text"}
	}

	expand := func(text string) string {
		text = strings.Replace(text, "{{MODEL}}", model, 1)
		return strings.Replace(text, "{{MODALITIES}}", strings.Join(modalities, "+"), 1)
	}

	var sections []PromptSection
	for i, block := range spec.Blocks {
		if strings.TrimSpace(block.Text) == "" {
			continue
		}
		var sec PromptSection
		switch block.Kind {
		case context.BlockBase:
			systemText, _ := context.LoadSystemFile()
			source := "system_md"
			if systemText == "" {
				systemText = context.DefaultBasePrompt()
				source = ""
			}
			sec = PromptSection{
				ID:     "base",
				Text:   strings.Replace(block.Text, "{{SYSTEM}}", systemText, 1),
				Source: source,
			}
		case context.BlockSoul:
			// The expansion value carries its own leading "\n\n" on top of the
			// block's; both must go for the persona header to lead the display.
			// Badge mirrors the base section: SOUL.md present → file badge,
			// embedded default → none.
			soul, _ := context.LoadSoulFile()
			source := "soul_md"
			if soul == "" {
				source = ""
			}
			sec = PromptSection{
				ID:     "soul",
				Text:   strings.TrimPrefix(context.SoulExpansion(), "\n\n"),
				Source: source,
			}
		case context.BlockRuntime:
			sec = PromptSection{
				ID:   "runtime",
				Text: expand(strings.TrimPrefix(block.Text, "\n\n")),
			}
		case context.BlockMemory:
			// Claimed memory bytes bill to the memory accordion instead;
			// unclaimed bytes stay visible in the generic bucket.
			if len(claims.ByBlock[i]) > 0 {
				continue
			}
			sec = PromptSection{
				ID:   "other",
				Text: expand(block.Text),
			}
		case context.BlockSkills:
			text := strings.TrimPrefix(block.Text, "\n\n")
			sec = PromptSection{
				ID:       "skills",
				Text:     text,
				Children: skillListingChildren(text, e),
			}
		case context.BlockVoice:
			sec = PromptSection{
				ID:   "voice",
				Text: strings.TrimPrefix(block.Text, "\n\n"),
			}
		case context.BlockOther:
			sec = PromptSection{
				ID:   "other",
				Text: expand(block.Text),
			}
		}
		sec.Tokens = e.EstimateTokensCalibrated(sec.Text)
		sections = append(sections, sec)
	}
	return sections
}

// skillListingChildren carves the skills listing's per-skill rows out of the
// section text: every non-empty line under the listing header is one entry
// (BuildSkillListing emits exactly one "- name: …" line per skill), and the
// child text is that line's exact bytes — the same spans the section's token
// estimate bills, so text and tokens reconcile. The name parse mirrors
// buildDetails' skill rows.
func skillListingChildren(text string, e *Engine) []PromptSection {
	var children []PromptSection
	for line := range strings.SplitSeq(text, "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "## ") {
			continue
		}
		name := strings.TrimPrefix(strings.TrimSpace(line), "- ")
		if idx := strings.Index(name, ": "); idx >= 0 {
			name = name[:idx]
		}
		children = append(children, PromptSection{
			ID:     name,
			Text:   line,
			Tokens: e.EstimateTokensCalibrated(line),
		})
	}
	return children
}

// buildMemorySections splits the typed-memory prompt at the MEMORY.md
// entrypoint marker: behavioral instructions above, the index below. A
// missing marker (unreachable through BuildMemoryPrompt) degrades to a
// single instructions section so no bytes are dropped.
func (e *Engine) buildMemorySections(memPrompt string) []PromptSection {
	if memPrompt == "" {
		return nil
	}
	marker := "\n## " + long.EntrypointName + "\n\n"
	idx := strings.Index(memPrompt, marker)
	if idx < 0 {
		return []PromptSection{{
			ID:     "instructions",
			Text:   memPrompt,
			Tokens: e.EstimateTokensCalibrated(memPrompt),
		}}
	}
	instructions := memPrompt[:idx]
	index := memPrompt[idx+1:]
	return []PromptSection{
		{
			ID:     "instructions",
			Text:   instructions,
			Tokens: e.EstimateTokensCalibrated(instructions),
		},
		{
			ID:     "index",
			Text:   index,
			Tokens: e.EstimateTokensCalibrated(index),
			Source: "memory_md",
		},
	}
}
