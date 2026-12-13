// Package engine: context breakdown computation for /context command.
//
// Translates Claude Code's analyzeContext.ts into Go. Uses proportional
// scaling: estimates each component with a heuristic, then scales the
// estimates so they sum to the exact API-reported total (ContextTokens).
//
// Source: claude-code-source-code/src/utils/analyzeContext.ts
package engine

import (
	"encoding/json"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/liuy/gbot/pkg/context"
	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/tool"
	agenttool "github.com/liuy/gbot/pkg/tool/agent"
	"github.com/liuy/gbot/pkg/types"
)

// -----------------------------------------------------------------------
// Data structures
// -----------------------------------------------------------------------

// ContextBreakdown is the full snapshot of context usage.
// Source: analyzeContext.ts:131-214 — ContextData
type ContextBreakdown struct {
	Model         string
	ContextWindow int
	TotalTokens   int
	Percentage    float64

	Categories    []ContextCategory
	GridRows      [][]GridSquare
	IsAutoCompact bool

	MCPToolsLoaded       []MCPToolDetail
	MCPToolsDeferred     []MCPToolDetail
	DeferredBuiltinTools []SystemToolDetail
	SystemTools          []SystemToolDetail
	MemoryFiles          []MemoryFileDetail
	Agents               []AgentDetail
	Skills               []SkillDetail
	MessageBreakdown     *MessageBreakdown

	// SystemPromptSections / MemorySections feed the wui context panel's
	// accordion: exact display text + per-section token estimates.
	SystemPromptSections []PromptSection
	MemorySections       []PromptSection
}

// PromptSection is one collapsible segment of the system prompt or the typed
// memory prompt. Source badges the segment's origin: system_md/soul_md/
// memory_md render as literal file-name badges; readonly/builtin go through
// the client's i18n; empty renders no badge. Children nests one level deeper
// (the skills listing's per-skill rows); nil renders the section as a plain
// text segment.
type PromptSection struct {
	ID     string
	Text   string
	Tokens int
	Source string

	Children []PromptSection
}

// ContextCategory is one slice of the context pie.
// Source: analyzeContext.ts:83-92
type ContextCategory struct {
	Name       string
	Tokens     int
	Percentage float64
	Color      string // lipgloss color name
	IsFree     bool
	IsReserved bool

	// ID is the stable semantic identifier the web UI translates client-side;
	// Name stays English for the TUI and as the wui fallback.
	ID string
}

// GridSquare is one cell in the visualization grid.
// Source: analyzeContext.ts:120-128
type GridSquare struct {
	Color          string
	IsFilled       bool
	CategoryName   string
	Tokens         int
	Percentage     float64
	SquareFullness float64 // 0-1
}

// MCPToolDetail describes an MCP tool entry.
// Source: analyzeContext.ts:102-106
type MCPToolDetail struct {
	Name       string
	ServerName string
	Tokens     int
	IsLoaded   bool
}

// SystemToolDetail describes a built-in tool's contribution. Text carries
// the full request entry (name + Prompt + schema) for the wui accordion;
// deferred entries leave it empty — their prompt never enters the context.
// Source: analyzeContext.ts:107-110
type SystemToolDetail struct {
	Name   string
	Tokens int
	Text   string
}

// MemoryFileDetail describes one loaded memory file.
// Source: analyzeContext.ts:97-100
type MemoryFileDetail struct {
	Path   string
	Tokens int
}

// AgentDetail describes an agent definition.
// Source: analyzeContext.ts:117-120
type AgentDetail struct {
	AgentType string
	Source    string
	Tokens    int

	// Line is the exact FormatAgentLine text the Agent tool's Prompt() embeds —
	// the subagents accordion's body text, whose estimate is Tokens.
	Line string
}

// SkillDetail describes one skill frontmatter.
// Source: analyzeContext.ts:122-126
type SkillDetail struct {
	Name   string
	Source string
	Tokens int
}

// MessageBreakdown categorizes token usage across message types.
// Source: analyzeContext.ts:189-198
type MessageBreakdown struct {
	ToolCallTokens      int
	ToolResultTokens    int
	AttachmentTokens    int
	AssistantTextTokens int
	UserTextTokens      int
	ToolCallsByType     []ToolCallByType
	AttachmentsByType   []AttachmentByType
}

// ToolCallByType aggregates one tool's call + result tokens.
// Source: analyzeContext.ts:195
type ToolCallByType struct {
	Name         string
	CallTokens   int
	ResultTokens int
}

// AttachmentByType aggregates one attachment type's tokens.
// Source: analyzeContext.ts:196
type AttachmentByType struct {
	Name   string
	Tokens int
}

// CategoryColorPalette — TUI-friendly color names for categories.
const (
	ColorSystemPrompt = "12"      // blue
	ColorMemoryFiles  = "220"     // yellow
	ColorSystemTools  = "45"      // green-cyan
	ColorSubagents    = "#e86ab0" // pink
	ColorMCPLoaded    = "46"      // green
	ColorMCPDeferred  = "22"      // dark green
	ColorMessages     = "255"     // white
	ColorFree         = "240"     // dim
	ColorReserved     = "160"     // red
)

// GridWidth is always 20 columns.
const GridWidth = 20

// GridHeight is always 5 rows.
const GridHeight = 5

// TotalSquares is GridWidth × GridHeight = 100.
func TotalSquares(contextWindow int) int {
	return GridWidth * GridHeight
}

// Grid symbols — block characters for intuitive fullness representation.
const (
	SymFilledFull = "█" // U+2588 full block (>=70% full)
	SymFilledPart = "▓" // U+2593 dark shade (<70% full)
	SymFreeSpace  = "░" // U+2591 light shade (free)
	SymReserved   = "▒" // U+2592 medium shade (autocompact buffer)
)

// ContextBreakdown computes a full context breakdown for /context command.
func (e *Engine) ContextBreakdown() *ContextBreakdown {
	// Snapshot engine state under a single RLock.
	e.mu.RLock()
	totalExact := e.ContextTokens
	contextWindow := e.autoCompactConfig.ContextWindow
	maxTokens := e.maxTokens
	messages := slicesCloneMessages(e.messages)
	toolsSnapshot := toolsClone(e.tools)
	toolSearchSnap := e.toolSearch
	// Read the field directly: this function already holds e.mu.RLock and
	// Go's RWMutex forbids recursive RLock (a queued writer between the two
	// acquisitions would deadlock).
	skillListing := e.skillListing
	agentDefs := agentDefsClone(e.agentDefs)
	// The spec is immutable: the pointer read under the lock stays a valid
	// snapshot after release — a concurrent swap installs a different spec,
	// never rewrites this one.
	spec := e.systemPrompt
	mcpReg := e.mcpRegistry
	model := e.model
	modalities := e.inputModalities
	e.mu.RUnlock()

	breakdown := &ContextBreakdown{
		Model:         model,
		ContextWindow: contextWindow,
		TotalTokens:   totalExact,
	}

	if totalExact == 0 {
		// No API response yet — caller should show a "send a message first" hint.
		return breakdown
	}

	// Reserved (autocompact buffer) is part of free space — it is the
	// portion of unused tokens set aside for autocompact. Cap at free so
	// it never exceeds what's actually available.
	freeTokens := contextWindow - totalExact
	reserved := min(computeReservedTokens(contextWindow, maxTokens), max(freeTokens, 0))

	// Structure consumption replaces text archaeology: the spec carries the
	// blocks Build actually wrote and the sources registered at birth, so the
	// breakdown claims them against the same blocks and derives the memory
	// bucket from the claim — no marker scan, no disk recompute that drifts
	// the moment MEMORY.md is edited mid-session. The whole pure-spec half is
	// memoized (spec_estimate.go): same spec/model/modalities/ratios/SYSTEM/
	// SOUL → the same value, zero recompute.
	memo := e.specEstimate(spec, model, modalities)
	estimates := e.estimateComponents(
		memo.baseTokens, memo.memoryTokens, toolsSnapshot, toolSearchSnap, mcpReg,
	)

	// Fixed components keep their own estimates; Messages absorbs the
	// residual (total − fixedSum, clamped at zero). Reserved (autocompact
	// buffer) is part of free space, not used tokens, so it stays out of the
	// residual target.
	//
	// Subagents carve: the per-agent lines are real bytes inside the Agent
	// tool's Prompt() half, which the System tools estimate bills wholesale.
	// The carve reattributes exactly those bytes (the per-agent detail rows
	// already estimate the same lines) to their own category; the fixedSum is
	// unchanged, so Messages absorbs the same residual as before the split.
	agentCarve := 0
	if t, ok := toolsSnapshot["Agent"]; ok && billedSystemTool("Agent", t, toolSearchSnap) {
		for _, d := range agentDefs {
			if d == nil {
				continue
			}
			agentCarve += e.EstimateTokensCalibrated(agenttool.FormatAgentLine(d))
		}
	}
	// The lines are a strict subset of the billed Agent prompt bytes, so the
	// carve can only exceed the category estimate through a stubbed Agent
	// tool (tests); clamping keeps both categories non-negative and their sum
	// conserved.
	agentCarve = min(agentCarve, estimates.SystemTools)
	estimates.SystemTools -= agentCarve
	estimates.Subagents = agentCarve

	scaled := assignResidual(estimates, totalExact)

	detailSlices := e.buildDetails(
		memo.memFiles, toolsSnapshot, toolSearchSnap,
		skillListing, agentDefs, messages, mcpReg,
	)

	if freeTokens < 0 {
		freeTokens = 0
	}

	// Assemble categories in the canonical order matching the TS source.
	// Free space is the remaining unused tokens after subtracting the
	// autocompact buffer (reserved is part of free, shown separately).
	breakdown.Categories = buildCategories(scaled, freeTokens-reserved, reserved, contextWindow)
	breakdown.GridRows = BuildGrid(breakdown.Categories, contextWindow)
	breakdown.SystemPromptSections = memo.sysSections
	breakdown.MemorySections = memo.memSections
	breakdown.MCPToolsLoaded = detailSlices.mcpLoaded
	breakdown.MCPToolsDeferred = detailSlices.mcpDeferred
	breakdown.DeferredBuiltinTools = detailSlices.deferredBuiltin
	breakdown.SystemTools = detailSlices.systemTools
	breakdown.MemoryFiles = detailSlices.memoryFiles
	breakdown.Agents = detailSlices.agents
	breakdown.Skills = detailSlices.skills
	breakdown.MessageBreakdown = detailSlices.messageBreakdown
	breakdown.IsAutoCompact = contextWindow > 0
	breakdown.Percentage = min(safePct(totalExact, contextWindow), 100.0)

	return breakdown
}

// -----------------------------------------------------------------------
// Per-component estimates
// -----------------------------------------------------------------------

// sysPromptSections holds the pre-computed system prompt base token estimate.
// The typed-memory section carries its own "Memory files" category; platform
// info and the skill listing are part of the base ("System prompt").
type sysPromptSections struct {
	base int
}

type componentEstimates struct {
	SystemPromptBase int
	MemoryFiles      int
	SystemTools      int
	Subagents        int
	MCPLoaded        int
}

func (e *Engine) estimateComponents(
	baseTokens int,
	memoryTokens int,
	toolsSnapshot map[string]tool.Tool,
	toolSearchSnap *toolSearchState,
	mcpReg *mcp.Registry,
) componentEstimates {
	est := componentEstimates{
		SystemPromptBase: baseTokens,
		MemoryFiles:      memoryTokens,
	}

	// 3. System tools (built-in, non-MCP).
	est.SystemTools = e.estimateSystemTools(toolsSnapshot, toolSearchSnap, mcpReg)

	// 4. MCP loaded tools.
	est.MCPLoaded = e.estimateMCPLoadedTools(mcpReg)

	return est
}

// findClaimedMemorySource returns the first claimed memory source — block
// index ascending, Start ascending within a block — or (zero, false) when no
// memory source survived its claim (hand-set prompts, disabled memory, or a
// rewritten block).
func findClaimedMemorySource(claims context.PromptSourceClaims) (context.PromptSource, bool) {
	blocks := slices.Sorted(maps.Keys(claims.ByBlock))
	for _, block := range blocks {
		for _, src := range claims.ByBlock[block] {
			if src.Kind == context.BlockMemory {
				return src, true
			}
		}
	}
	return context.PromptSource{}, false
}

// estimateSystemPromptSections returns the base system prompt token estimate.
// Source: analyzeContext.ts:289-298 — countSystemPromptSections
//
// The base bills every block's bytes except the spans claimed by memory
// sources: the memory prompt carries its own "Memory files" category, and
// estimating the full text would count those bytes twice. The span prefix
// (the block's leading separator) stays in the base — a 2-byte residue,
// under one estimate token. Left (unclaimed) sources are not carved: their
// bytes stay in the generic bucket rather than gaining a fabricated
// attribution.
func (e *Engine) estimateSystemPromptSections(
	spec *context.SystemPrompt,
	claims context.PromptSourceClaims,
	model string,
	modalities []string,
) sysPromptSections {
	if spec == nil {
		return sysPromptSections{}
	}

	var b strings.Builder
	for i, block := range spec.Blocks {
		text := block.Text
		// Carve back-to-front so earlier spans' offsets stay valid; ByBlock
		// lists sources Start-ascending. Malformed or stale spans clamp via
		// ClampSpan — the same spelling the read side (SourceText) uses — so
		// a partially-valid span carves exactly the bytes the memory bucket
		// bills; skipping it whole would bill those bytes twice.
		claimed := claims.ByBlock[i]
		for _, src := range slices.Backward(claimed) {
			start, end, ok := context.ClampSpan(src, len(text))
			if !ok {
				continue
			}
			text = text[:start] + text[end:]
		}
		b.WriteString(text)
	}

	// The request path (engine.go callLLM) hot-expands {{SYSTEM}}/{{SOUL}}/
	// {{MODEL}} before the prompt reaches the API; estimating the stub form
	// would leave those thousands of tokens invisible to the fixed System
	// prompt bucket, and the shortfall rides the residual into the Messages
	// bucket (Messages is total minus the fixed sum, so whatever the fixed
	// half fails to bill lands there). The whole string is expanded in one
	// pass — count=1 replacements mirror the wire, so a second stub
	// occurrence is billed literally exactly as the request carries it.
	base := context.ExpandRequestStubs(b.String(), model, modalities)
	return sysPromptSections{base: e.EstimateTokensCalibrated(base)}
}

// billedSystemTool reports whether a built-in tool's request form is billed
// into the "System tools" estimate: enabled, non-MCP, and not an
// undiscovered deferred tool. Shared by the estimate loop and the subagents
// carve, so the two can never disagree about whether the Agent tool's
// prompt bytes are in the request.
func billedSystemTool(name string, t tool.Tool, toolSearchSnap *toolSearchState) bool {
	if !t.IsEnabled() {
		return false
	}
	if isMCPToolName(name) {
		return false
	}
	if tool.IsDeferred(t) && toolSearchSnap != nil && !toolSearchSnap.IsDiscovered(name) {
		return false
	}
	return true
}

// estimateSystemTools sums the request entries (name + prompt + input schema
// JSON) of enabled built-in tools, excluding deferred-undiscovered tools and
// MCP tools. The Agent tool is a built-in like any other: estimateSingleTool
// bills its full request form, whose Prompt() half carries the per-agent
// lines.
func (e *Engine) estimateSystemTools(
	toolsSnapshot map[string]tool.Tool,
	toolSearchSnap *toolSearchState,
	mcpReg *mcp.Registry,
) int {
	total := 0
	for name, t := range toolsSnapshot {
		if !billedSystemTool(name, t, toolSearchSnap) {
			continue
		}
		total += e.estimateSingleTool(t)
	}
	return total
}

// mcpToolLLMLoaded reports whether a discovered MCP tool enters the LLM
// request: direct-mode servers always load; code-mode never; default keeps
// the historical _meta alwaysLoad signal.
func mcpToolLLMLoaded(t mcp.DiscoveredTool) bool {
	switch t.Mode {
	case mcp.ModeDirect:
		return true
	case mcp.ModeCode:
		return false
	default:
		return t.AlwaysLoad
	}
}

func (e *Engine) estimateMCPLoadedTools(mcpReg *mcp.Registry) int {
	if mcpReg == nil {
		return 0
	}
	tools := mcpReg.GetTools()
	total := 0
	for _, t := range tools {
		if mcpToolLLMLoaded(t) {
			total += e.estimateMCPSchema(t.Description, t.InputSchema)
		}
	}
	return total
}

// name + prompt + input schema JSON — the full request form buildToolDefs
// ships per tool. Description() is UI-only and never enters the request.
func (e *Engine) estimateSingleTool(t tool.Tool) int {
	return e.EstimateTokensCalibrated(t.Name()+t.Prompt()) + e.EstimateTokensCalibrated(string(t.InputSchema()))
}

func (e *Engine) estimateMCPSchema(desc string, schema json.RawMessage) int {
	return e.EstimateTokensCalibrated(desc) + e.EstimateTokensCalibrated(string(schema))
}

func (e *Engine) tokenCountForBlock(block types.ContentBlock) int {
	switch block.Type {
	case types.ContentTypeText:
		return e.EstimateTokensCalibrated(block.Text)
	case types.ContentTypeToolResult:
		return e.EstimateTokensCalibrated(string(block.Content))
	case types.ContentTypeThinking:
		return e.EstimateTokensCalibrated(block.Thinking)
	case types.ContentTypeToolUse:
		return e.EstimateTokensCalibrated(block.Name + string(block.Input))
	case types.ContentTypeDocument:
		// Mirrors the estimator's document case; the default JSON branch
		// would show a 50k-token document as ~20.
		if block.EstTokens > 0 {
			return block.EstTokens
		}
		return int(block.Size) / 4
	default:
		raw, _ := json.Marshal(block)
		return e.EstimateTokensCalibrated(string(raw))
	}
}

// toolAttribution resolves each tool_result block to the tool that produced it
// and accumulates those tokens per tool name. TS keeps the two halves as
// separate Maps — a tool_use_id→name pre-scan (:871-886) and toolResultsByType
// (:777-778) — and merges the second into the first's buckets once the scan
// ends (:1299-1314). Go maps iterate in random order, so the arrival order of
// result buckets is tracked explicitly to reproduce a Map's insertion order in
// the merged slice.
type toolAttribution struct {
	useNames map[string]string
	results  map[string]int
	order    []string
}

// newToolAttribution pre-scans the whole history for tool_use ids, so a result
// resolves a call that sits later in the transcript (analyzeContext.ts:871-886).
func newToolAttribution(messages []types.Message) *toolAttribution {
	ta := &toolAttribution{useNames: map[string]string{}, results: map[string]int{}}
	for _, m := range messages {
		if m.Role != types.RoleAssistant {
			continue
		}
		for _, b := range m.Content {
			// Only tool_use blocks seed the map, and an empty id is skipped
			// (analyzeContext.ts:876-882) — that is what keeps a tool_result
			// without a tool_use_id from resolving to some other block.
			if b.Type == types.ContentTypeToolUse && b.ID != "" {
				ta.useNames[b.ID] = blockToolName(b)
			}
		}
	}
	return ta
}

// blockToolName — analyzeContext.ts:793: block.name || 'unknown'. It feeds both
// the call bucket and the id→name map, so an unnamed tool's call and result
// merge into one bucket instead of splitting between "" and "unknown".
func blockToolName(b types.ContentBlock) string {
	if b.Name == "" {
		return "unknown"
	}
	return b.Name
}

// resultToolName — analyzeContext.ts:825-827. A tool_result whose tool_use_id
// matches nothing (missing field, or a call trimmed from the transcript) stays
// in the "unknown" bucket instead of being dropped. TS guards the lookup twice
// — `if (toolUseId)` on the way in (:879) and `toolUseId ? … : undefined` on
// the way out (:826) — one guard is enough here because the prescan never keys
// an empty id and a stored name is never empty, so a miss (including an empty
// id) always reads as absent.
func (ta *toolAttribution) resultToolName(b types.ContentBlock) string {
	if name, ok := ta.useNames[b.ToolUseID]; ok {
		return name
	}
	return "unknown"
}

func (ta *toolAttribution) addResult(name string, tokens int) {
	if _, ok := ta.results[name]; !ok {
		ta.order = append(ta.order, name)
	}
	ta.results[name] += tokens
}

// merge folds the accumulated result tokens into their call buckets
// (analyzeContext.ts:1310-1314). Result-only buckets — an orphan, or a tool
// whose call was trimmed from the transcript — are appended after every bucket
// that has a call, which is where TS's two-Map merge puts them.
func (ta *toolAttribution) merge(mb *MessageBreakdown) {
	for _, name := range ta.order {
		mb.upsertToolCall(name, 0, ta.results[name])
	}
}

func classifyMessageBlock(
	msg types.Message,
	block types.ContentBlock,
	tokens int,
	mb *MessageBreakdown,
	ta *toolAttribution,
) {
	switch block.Type {
	case types.ContentTypeToolUse:
		mb.ToolCallTokens += tokens
		mb.upsertToolCall(blockToolName(block), tokens, 0)
	case types.ContentTypeToolResult:
		mb.ToolResultTokens += tokens
		ta.addResult(ta.resultToolName(block), tokens)
	default:
		// Compact summary is synthetic, not real user input.
		if msg.HasFlag(types.FlagCompactSummary) {
			return
		}
		// FlagMeta messages (tool screenshots, etc.) are tool products
		// placed in user messages due to API constraints. Count them as
		// tool result tokens, not user text.
		if msg.HasFlag(types.FlagMeta) {
			mb.ToolResultTokens += tokens
			return
		}
		switch msg.Role {
		case types.RoleAssistant:
			mb.AssistantTextTokens += tokens
		case types.RoleUser:
			switch block.Type {
			case types.ContentTypeImage, types.ContentTypeVideo:
				mb.AttachmentTokens += tokens
			default:
				mb.UserTextTokens += tokens
			}
		}
	}
}

func (mb *MessageBreakdown) upsertToolCall(name string, call, result int) {
	for i := range mb.ToolCallsByType {
		if mb.ToolCallsByType[i].Name == name {
			mb.ToolCallsByType[i].CallTokens += call
			mb.ToolCallsByType[i].ResultTokens += result
			return
		}
	}
	mb.ToolCallsByType = append(mb.ToolCallsByType, ToolCallByType{
		Name: name, CallTokens: call, ResultTokens: result,
	})
}

func (mb *MessageBreakdown) upsertAttachment(name string, tokens int) {
	for i := range mb.AttachmentsByType {
		if mb.AttachmentsByType[i].Name == name {
			mb.AttachmentsByType[i].Tokens += tokens
			return
		}
	}
	mb.AttachmentsByType = append(mb.AttachmentsByType, AttachmentByType{
		Name: name, Tokens: tokens,
	})
}

// Bucket key — source: analyzeContext.ts:846 — msg.attachment.type || 'unknown'.
// Empty type falls back so untyped attachments still get attributed.
func attachmentBucket(att *types.Attachment) string {
	if att.Type == "" {
		return "unknown"
	}
	return string(att.Type)
}

// -----------------------------------------------------------------------
// Residual assignment
// -----------------------------------------------------------------------

type scaledComponents map[string]int

// assignResidual keeps every fixed component at its own estimate and puts
// the residual (total − fixedSum) into Messages, clamped at zero. A negative
// residual means the fixed estimates exceed the API-reported total — an
// honest over-config is displayed as-is (Messages = 0, category sum above
// total), never smeared back onto the fixed components: that would let the
// proportional scaling return through the back door.
func assignResidual(est componentEstimates, total int) scaledComponents {
	fixedSum := est.SystemPromptBase + est.MemoryFiles + est.SystemTools + est.Subagents + est.MCPLoaded
	return scaledComponents{
		"System prompt": est.SystemPromptBase,
		"Memory files":  est.MemoryFiles,
		"System tools":  est.SystemTools,
		"Subagents":     est.Subagents,
		"MCP tools":     est.MCPLoaded,
		"Messages":      max(total-fixedSum, 0),
	}
}

// -----------------------------------------------------------------------
// Categories + grid
// -----------------------------------------------------------------------

var categoryOrder = []string{
	"System prompt",
	"Memory files",
	"System tools",
	"Subagents",
	"MCP tools",
	"Deferred tools",
	"Messages",
	"Free space",
	"Autocompact buffer",
}

var categoryColors = map[string]string{
	"System prompt":      ColorSystemPrompt,
	"Memory files":       ColorMemoryFiles,
	"System tools":       ColorSystemTools,
	"Subagents":          ColorSubagents,
	"MCP tools":          ColorMCPLoaded,
	"Deferred tools":     ColorMCPDeferred,
	"Messages":           ColorMessages,
	"Free space":         ColorFree,
	"Autocompact buffer": ColorReserved,
}

// categoryIDs maps every emittable category name to its wire-level semantic
// id. "Deferred tools" is absent because buildCategories only emits names
// present in the scaled map, which never contains it.
var categoryIDs = map[string]string{
	"System prompt":      "system_prompt",
	"Memory files":       "memory_files",
	"System tools":       "system_tools",
	"Subagents":          "subagents",
	"MCP tools":          "mcp_tools",
	"Messages":           "messages",
	"Free space":         "free_space",
	"Autocompact buffer": "autocompact_buffer",
}

func buildCategories(scaled scaledComponents, free, reserved, total int) []ContextCategory {
	out := make([]ContextCategory, 0, len(categoryOrder))
	for _, name := range categoryOrder {
		tokens := 0
		isFree := false
		isReserved := false
		switch name {
		case "Free space":
			tokens = free
			isFree = true
		case "Autocompact buffer":
			tokens = reserved
			isReserved = true
		default:
			tokens = scaled[name]
		}
		if tokens == 0 && !isFree && !isReserved {
			continue
		}
		out = append(out, ContextCategory{
			Name:       name,
			Tokens:     tokens,
			Percentage: safePct(tokens, total),
			Color:      categoryColors[name],
			IsFree:     isFree,
			IsReserved: isReserved,
			ID:         categoryIDs[name],
		})
	}
	return out
}

// absorbing the remainder so the grid always totals TotalSquares.
// Exported for use by TUI render tests.
// Source: analyzeContext.ts:1176-1300 — buildGrid
func BuildGrid(cats []ContextCategory, contextWindow int) [][]GridSquare {
	totalSquares := TotalSquares(contextWindow)
	width := GridWidth

	// Compute reserved squares first so content categories don't over-allocate.
	reservedSquares := 0
	// perSquare: tokens per grid square based on the total context window.
	// All tokens (content + reserved + free) share totalSquares proportionally.
	allTokens := 0
	for _, c := range cats {
		allTokens += c.Tokens
	}
	perSquare := float64(allTokens) / float64(totalSquares)

	// Phase 1: assign squares for reserved categories.
	assignments := make([]int, len(cats))
	if perSquare > 0 {
		for i, c := range cats {
			if c.IsReserved {
				sq := int(math.Round(float64(c.Tokens) / perSquare))
				if sq == 0 && c.Tokens > 0 {
					sq = 1
				}
				assignments[i] = sq
				reservedSquares += sq
			}
		}
	}

	// Phase 2: assign squares for content categories.
	// Cap content so it leaves room for free space squares.
	contentCap := totalSquares - reservedSquares
	totalAssigned := 0
	for i, c := range cats {
		if c.IsFree || c.IsReserved {
			continue
		}
		if perSquare == 0 {
			assignments[i] = 0
			continue
		}
		assignments[i] = int(math.Round(float64(c.Tokens) / perSquare))
		if c.Tokens > 0 && assignments[i] == 0 {
			assignments[i] = 1
		}
		totalAssigned += assignments[i]
	}
	// If content overflows the cap, scale down proportionally.
	if totalAssigned > contentCap {
		scale := float64(contentCap) / float64(totalAssigned)
		totalAssigned = 0
		for i, c := range cats {
			if c.IsFree || c.IsReserved {
				continue
			}
			assignments[i] = max(int(math.Round(float64(assignments[i])*scale)), 0)
			if c.Tokens > 0 && assignments[i] == 0 {
				assignments[i] = 1
			}
			totalAssigned += assignments[i]
		}
	}

	// Phase 3: free space absorbs the remainder.
	freeIdx := -1
	for i, c := range cats {
		if c.IsFree {
			freeIdx = i
			break
		}
	}
	if freeIdx >= 0 {
		assignments[freeIdx] = max(totalSquares-totalAssigned-reservedSquares, 0)
	}

	// Build the square list.
	type sq struct {
		color    string
		name     string
		fullness float64
	}
	var squares []sq
	for i, c := range cats {
		for k := 0; k < assignments[i]; k++ {
			fullness := 0.0
			// Source: analyzeContext.ts:1208-1211 — squareFullness.
			if !c.IsFree && !c.IsReserved && perSquare > 0 {
				idealSquares := float64(c.Tokens) / perSquare
				if idealSquares > 0 {
					fullness = 1.0 / idealSquares
					if fullness > 1.0 {
						fullness = 1.0
					}
				}
			} else if c.IsFree {
				fullness = 0.0
			} else if c.IsReserved {
				fullness = 1.0
			}
			squares = append(squares, sq{
				color:    c.Color,
				name:     c.Name,
				fullness: fullness,
			})
		}
	}

	// Reshape into rows.
	rows := make([][]GridSquare, 0, GridHeight)
	for r := range GridHeight {
		start := r * width
		end := start + width
		if start >= len(squares) {
			break
		}
		if end > len(squares) {
			end = len(squares)
		}
		row := make([]GridSquare, 0, width)
		for _, s := range squares[start:end] {
			row = append(row, GridSquare{
				Color:          s.color,
				IsFilled:       !strings.Contains(s.name, "Free") && s.fullness >= 0.7,
				CategoryName:   s.name,
				SquareFullness: s.fullness,
			})
		}
		// Pad row with free-space squares if needed.
		for len(row) < width {
			row = append(row, GridSquare{
				Color:          ColorFree,
				IsFilled:       false,
				CategoryName:   "Free space",
				SquareFullness: 0,
			})
		}
		rows = append(rows, row)
	}
	return rows
}

// -----------------------------------------------------------------------
// Per-item details
// -----------------------------------------------------------------------

type detailSlices struct {
	mcpLoaded        []MCPToolDetail
	mcpDeferred      []MCPToolDetail
	deferredBuiltin  []SystemToolDetail
	systemTools      []SystemToolDetail
	memoryFiles      []MemoryFileDetail
	agents           []AgentDetail
	skills           []SkillDetail
	messageBreakdown *MessageBreakdown
}

func (e *Engine) buildDetails(
	memFiles []context.MemoryFile,
	toolsSnapshot map[string]tool.Tool,
	toolSearchSnap *toolSearchState,
	skillListing string,
	agentDefs []*types.AgentDefinition,
	messages []types.Message,
	mcpReg *mcp.Registry,
) detailSlices {
	ds := detailSlices{
		messageBreakdown: &MessageBreakdown{},
	}

	for _, f := range memFiles {
		ds.memoryFiles = append(ds.memoryFiles, MemoryFileDetail{
			Path:   f.Path,
			Tokens: e.EstimateTokensCalibrated(f.Content),
		})
	}

	// System tools (per-tool) and deferred built-in tools. The Agent tool is
	// billed like every other built-in — its full request entry, whose
	// Prompt() half carries the per-agent lines.
	for name, t := range toolsSnapshot {
		if !t.IsEnabled() {
			continue
		}
		if isMCPToolName(name) {
			continue
		}
		if tool.IsDeferred(t) {
			if toolSearchSnap != nil && !toolSearchSnap.IsDiscovered(name) {
				ds.deferredBuiltin = append(ds.deferredBuiltin, SystemToolDetail{
					Name:   name,
					Tokens: e.estimateSingleTool(t),
				})
			}
			continue
		}
		ds.systemTools = append(ds.systemTools, SystemToolDetail{
			Name:   name,
			Tokens: e.estimateSingleTool(t),
			Text:   t.Name() + "\n\n" + t.Prompt() + "\n\n" + string(t.InputSchema()),
		})
	}
	// The tools map iterates randomly; the wire payload needs a stable order.
	slices.SortStableFunc(ds.systemTools, func(a, b SystemToolDetail) int {
		return strings.Compare(a.Name, b.Name)
	})

	// MCP tools (loaded vs deferred).
	if mcpReg != nil {
		for _, t := range mcpReg.GetTools() {
			// Code-mode tools are neither loaded nor deferred in the breakdown —
			// they never enter the LLM request, and the dump mirrors the request.
			if t.Mode == mcp.ModeCode {
				continue
			}
			detail := MCPToolDetail{
				Name:       t.OriginalName,
				ServerName: t.ServerName,
				Tokens:     e.estimateMCPSchema(t.Description, t.InputSchema),
			}
			// An MCP tool is "loaded" iff it's in the engine's tools map.
			if _, ok := toolsSnapshot[BuildMcpName(t.ServerName, t.OriginalName)]; ok {
				detail.IsLoaded = true
				ds.mcpLoaded = append(ds.mcpLoaded, detail)
			} else {
				ds.mcpDeferred = append(ds.mcpDeferred, detail)
			}
		}
	}

	// Agents. The rows are informational detail: each row estimates the
	// definition's FormatAgentLine text, the same lines the Agent tool's
	// Prompt() embeds — the breakdown carves their tokens out of the
	// "System tools" estimate into the "Subagents" category.
	for _, d := range agentDefs {
		if d == nil {
			continue
		}
		line := agenttool.FormatAgentLine(d)
		ds.agents = append(ds.agents, AgentDetail{
			AgentType: d.AgentType,
			Source:    string(d.Source),
			Tokens:    e.EstimateTokensCalibrated(line),
			Line:      line,
		})
	}

	// Skills (one entry per line in the skill listing). The true source comes
	// from the registry entry matching the line's skill name — bundled
	// renders "built-in" to match the agents panel; unattributable lines
	// keep the legacy "plugin" label.
	skillSources := map[string]string{}
	if e.sharedDeps != nil && e.sharedDeps.SkillReg != nil {
		for _, sc := range e.sharedDeps.SkillReg.GetAllSkills() {
			skillSources[sc.Name] = string(sc.Source)
		}
	}
	if skillListing != "" {
		for line := range strings.SplitSeq(skillListing, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			name := strings.TrimPrefix(line, "- ")
			if idx := strings.Index(name, ": "); idx >= 0 {
				name = name[:idx]
			}
			source := "plugin"
			if sc, ok := skillSources[name]; ok {
				if sc == string(types.SkillSourceBundled) {
					source = "built-in"
				} else {
					source = sc
				}
			}
			ds.skills = append(ds.skills, SkillDetail{
				Name:   line,
				Source: source,
				Tokens: e.EstimateTokensCalibrated(line),
			})
		}
	}

	// Message breakdown.
	attribution := newToolAttribution(messages)
	for i := range messages {
		if messages[i].Role != types.RoleUser && messages[i].Role != types.RoleAssistant {
			continue
		}
		if messages[i].Attachment != nil {
			attTokens := e.EstimateTokensCalibrated(messages[i].Attachment.Prompt)
			ds.messageBreakdown.AttachmentTokens += attTokens
			ds.messageBreakdown.upsertAttachment(
				attachmentBucket(messages[i].Attachment), attTokens)
		}
		for _, block := range messages[i].Content {
			t := e.tokenCountForBlock(block)
			classifyMessageBlock(messages[i], block, t, ds.messageBreakdown, attribution)
		}
	}
	attribution.merge(ds.messageBreakdown)
	// Sort by call + result tokens desc; TS (:1316-1325) sorts without a top-N
	// slice, and Array.prototype.sort is stable — ties keep insertion order.
	sort.SliceStable(ds.messageBreakdown.ToolCallsByType, func(i, j int) bool {
		a := ds.messageBreakdown.ToolCallsByType[i]
		b := ds.messageBreakdown.ToolCallsByType[j]
		return a.CallTokens+a.ResultTokens > b.CallTokens+b.ResultTokens
	})
	sort.SliceStable(ds.messageBreakdown.AttachmentsByType, func(i, j int) bool {
		return ds.messageBreakdown.AttachmentsByType[i].Tokens >
			ds.messageBreakdown.AttachmentsByType[j].Tokens
	})

	return ds
}

// -----------------------------------------------------------------------
// Helpers
// -----------------------------------------------------------------------

func computeReservedTokens(contextWindow, maxTokens int) int {
	if contextWindow <= 0 {
		return 0
	}
	// 7% of effective window, min 3K. Source: autoCompactBuffer.
	buf := max(contextWindow*7/100, 3000)
	return buf
}

func safePct(part, whole int) float64 {
	if whole <= 0 {
		return 0
	}
	return float64(part) * 100.0 / float64(whole)
}

// MCP tools are stored in e.tools with names like "mcp__server__tool".
func isMCPToolName(name string) bool {
	return strings.HasPrefix(name, "mcp__")
}

// Mirrors mcp.BuildMcpToolName. We can't import mcp here for the build
// (circular), so this is a small string concat. The mcp package exposes
// the canonical builder; tests can compare against it.
func BuildMcpName(server, toolName string) string {
	// Simplified form used in engine.tools keys.
	return "mcp__" + server + "__" + toolName
}

func slicesCloneMessages(m []types.Message) []types.Message {
	if m == nil {
		return nil
	}
	out := make([]types.Message, len(m))
	copy(out, m)
	return out
}

func toolsClone(m map[string]tool.Tool) map[string]tool.Tool {
	if m == nil {
		return nil
	}
	out := make(map[string]tool.Tool, len(m))
	maps.Copy(out, m)
	return out
}

func agentDefsClone(defs []*types.AgentDefinition) []*types.AgentDefinition {
	if defs == nil {
		return nil
	}
	out := make([]*types.AgentDefinition, len(defs))
	copy(out, defs)
	return out
}
