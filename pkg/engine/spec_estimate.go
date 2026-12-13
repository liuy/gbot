// spec_estimate.go — the memoized pure-spec half of the /context breakdown.
//
// The spec's estimates (carved+expanded base tokens, accordion sections,
// memory half) are pure functions of (spec, model, modalities, ratios,
// SYSTEM.md, SOUL.md); recomputing them per breakdown is wasted work keyed
// on exactly the inputs below. tools/MCP estimates stay OUT: e.tools is
// mutable with no revision counter, so keying them on the spec would serve
// stale sizes after a ToolSearch discovery or an enable/disable.
package engine

import (
	"strings"

	"github.com/liuy/gbot/pkg/context"
)

// specEstimateKey is the memo identity. Comparison is exact-value (pointer,
// strings, ratio array), not a digest: reuse must be guaranteed-correct, and
// a hash would only make staleness probabilistic. ratios is part of the key
// because calibration refits online (token_calibration.go) — the estimator
// is a pure function of (text, ratios), so a refit invalidates. systemMd/
// soulMd are part because the estimate hot-expands them at compute time —
// the spec's stub bytes are unchanged while the file behind a stub can be.
type specEstimateKey struct {
	spec       *context.SystemPrompt
	model      string
	modalities string // strings.Join(modalities, "+")
	ratios     [6]float64
	systemMd   string // LoadSystemFile raw bytes ("" = the default fallback too)
	soulMd     string
}

type specEstimateValue struct {
	baseTokens   int
	sysSections  []PromptSection
	memSections  []PromptSection
	memFiles     []context.MemoryFile
	memoryTokens int
}

type specEstimateEntry struct {
	key specEstimateKey
	val specEstimateValue
}

// specEstimate returns the memoized estimates for (spec, model, modalities).
// Must not be called while holding e.mu: it reads e.modelKey(), which takes
// e.mu.RLock — the recursive-RLock deadlock context_breakdown.go:204 already
// documents. The memo is one atomic-swapped entry: two concurrent misses
// each compute their own value and the later store wins — idempotent, since
// the value is a pure function of the key. The returned slices are shared
// immutable: every consumer (wui convert, TUI) reads, none mutates.
func (e *Engine) specEstimate(spec *context.SystemPrompt, model string, modalities []string) specEstimateValue {
	systemMd, _ := context.LoadSystemFile()
	soulMd, _ := context.LoadSoulFile()
	key := specEstimateKey{
		spec:       spec,
		model:      model,
		modalities: strings.Join(modalities, "+"),
		ratios:     e.ratiosFor(e.modelKey()),
		systemMd:   systemMd,
		soulMd:     soulMd,
	}
	if entry := e.specEstimateMemo.Load(); entry != nil && entry.key == key {
		return entry.val
	}
	e.specEstimateComputes.Add(1)
	val := e.computeSpecEstimate(spec, model, modalities)
	e.specEstimateMemo.Store(&specEstimateEntry{key: key, val: val})
	return val
}

// computeSpecEstimate is the unmemoized path: the claim/cave/expand/section
// pipeline the breakdown previously ran inline. The bodies it calls stay in
// context_breakdown(_sections).go — direct tests of those functions are
// unaffected.
func (e *Engine) computeSpecEstimate(spec *context.SystemPrompt, model string, modalities []string) specEstimateValue {
	claims := context.ClaimPromptSources(spec.BlockTexts(), spec)
	memSrc, memClaimed := findClaimedMemorySource(claims)
	sections := e.estimateSystemPromptSections(spec, claims, model, modalities)
	sysSections := e.buildSystemPromptSections(spec, claims, model, modalities)
	memPrompt := ""
	if memClaimed {
		memPrompt = spec.SourceText(memSrc)
	}
	memSections := e.buildMemorySections(memPrompt)
	// The system prompt injects the typed-memory prompt, not every memory
	// file's contents — the bucket bills the one entry the claim located.
	var memFiles []context.MemoryFile
	if memClaimed {
		memFiles = []context.MemoryFile{{
			Path:    memSrc.Path,
			Content: memPrompt,
		}}
	}
	memoryTokens := 0
	for _, f := range memFiles {
		memoryTokens += e.EstimateTokensCalibrated(f.Content)
	}
	return specEstimateValue{
		baseTokens:   sections.base,
		sysSections:  sysSections,
		memSections:  memSections,
		memFiles:     memFiles,
		memoryTokens: memoryTokens,
	}
}
