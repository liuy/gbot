package engine

import (
	"bytes"
	stdctx "context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/liuy/gbot/pkg/context"
	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/memory/long"
	"github.com/liuy/gbot/pkg/skills"
	"github.com/liuy/gbot/pkg/tool"
	agenttool "github.com/liuy/gbot/pkg/tool/agent"
	"github.com/liuy/gbot/pkg/types"
)

// defaultSoulWrappedForTest is the request-path {{SOUL}} expansion with the
// embedded default persona, for tests that isolate HOME without a SOUL.md.
func defaultSoulWrappedForTest() string {
	return "\n\n---\n\nEmbody the persona and tone defined below. Follow its guidance unless higher-priority instructions override it.\n\n" + context.DefaultSoulPrompt()
}

func newTestEngineForBreakdown(t *testing.T) *Engine {
	t.Helper()
	tmpDir := t.TempDir()
	// Create a minimal CLAUDE.md so estimateMemoryFiles finds something.
	if err := os.WriteFile(filepath.Join(tmpDir, "CLAUDE.md"), []byte("# test\n"), 0o644); err != nil {
		t.Fatalf("create CLAUDE.md: %v", err)
	}
	reg := mcp.NewRegistry(mcp.NewClientManager(nil, false, ""), mcp.ChangeCallbacks{})
	t.Cleanup(func() { _ = reg.Close() })
	eng := New(&Params{
		Model:       "claude-test",
		MaxTokens:   16000,
		TokenBudget: 200000,
		AutoCompact: AutoCompactConfig{ContextWindow: 200000},
		WorkingDir:  tmpDir,
		Logger:      slog.Default(),
		MCPRegistry: reg,
	})
	t.Cleanup(func() { eng.Close() })
	return eng
}

// TestContextBreakdown_EmptyWhenNoAPICall verifies the no-data guard.
func TestContextBreakdown_EmptyWhenNoAPICall(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	bd := e.ContextBreakdown()
	if bd == nil {
		t.Fatal("ContextBreakdown returned nil")
	}
	if bd.TotalTokens != 0 {
		t.Errorf("TotalTokens = %d, want 0 (no API call yet)", bd.TotalTokens)
	}
	if len(bd.Categories) != 0 {
		t.Errorf("Categories = %d, want 0", len(bd.Categories))
	}
}

// TestContextBreakdown_ResidualSumsToTotal verifies that with the residual
// assignment, all categories sum to the context window (content + reserved +
// free) — content categories sum to TotalTokens exactly when the fixed sum
// does not exceed it.
func TestContextBreakdown_ResidualSumsToTotal(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("You are a test assistant.")
	e.SetSkillListing("test-skill: a test")
	e.SetAgentDefs([]*types.AgentDefinition{
		{AgentType: "TestAgent", WhenToUse: "test use"},
	})
	e.tools["Bash"] = &stubTool{
		name:   "Bash",
		prompt: "Run a shell command. Args: command.",
	}
	e.tools["Read"] = &stubTool{
		name:   "Read",
		prompt: "Read a file. Args: path.",
	}
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "Hello world"},
		}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "Hi there, how can I help?"},
		}},
	}
	const totalExact = 50_000
	e.ContextTokens = totalExact

	bd := e.ContextBreakdown()
	if bd.TotalTokens != totalExact {
		t.Errorf("TotalTokens = %d, want %d", bd.TotalTokens, totalExact)
	}

	// Categories sum to context window (content + reserved + free).
	sum := 0
	for _, c := range bd.Categories {
		sum += c.Tokens
	}
	window := e.autoCompactConfig.ContextWindow
	if sum != window {
		t.Errorf("sum of categories = %d, want %d (diff=%d)", sum, window, window-sum)
	}

	for _, c := range bd.Categories {
		if c.Tokens > 0 && c.Percentage <= 0 {
			t.Errorf("category %q has tokens=%d but percentage=%.2f", c.Name, c.Tokens, c.Percentage)
		}
	}
}

// TestContextBreakdown_GridDimensions verifies the grid has the right size.
func TestContextBreakdown_GridDimensions(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("Test system prompt.")
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: "shell"}
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "hi"},
		}},
	}
	e.ContextTokens = 100_000

	bd := e.ContextBreakdown()
	if len(bd.GridRows) != GridHeight {
		t.Errorf("GridRows = %d, want %d", len(bd.GridRows), GridHeight)
	}
	for i, row := range bd.GridRows {
		if len(row) != GridWidth {
			t.Errorf("row %d width = %d, want %d", i, len(row), GridWidth)
		}
	}
}

// TestContextBreakdown_ReservedAtEnd verifies autocompact squares are last.
func TestContextBreakdown_ReservedAtEnd(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: "x"}
	e.ContextTokens = 200_000
	bd := e.ContextBreakdown()
	if len(bd.GridRows) == 0 {
		t.Fatal("no grid rows")
	}
	lastReservedIdx := -1
	for i, row := range bd.GridRows {
		for j, sq := range row {
			if sq.CategoryName == "Autocompact buffer" {
				idx := i*GridWidth + j
				if idx > lastReservedIdx {
					lastReservedIdx = idx
				}
			}
		}
	}
	for i, row := range bd.GridRows {
		for j, sq := range row {
			if sq.CategoryName != "Autocompact buffer" && sq.CategoryName != "Free space" {
				idx := i*GridWidth + j
				if lastReservedIdx >= 0 && idx > lastReservedIdx {
					t.Errorf("non-reserved square at idx %d appears after reserved at %d", idx, lastReservedIdx)
				}
			}
		}
	}
}

// assignResidual is the exact math of the pie: fixed components keep their
// own estimates, Messages takes total − fixedSum clamped at zero.
func TestAssignResidual_ExactMap(t *testing.T) {
	t.Parallel()
	est := componentEstimates{
		SystemPromptBase: 1_000,
		MemoryFiles:      500,
		SystemTools:      300,
		Subagents:        100,
		MCPLoaded:        200,
	}
	got := scaledSig(assignResidual(est, 10_000))
	want := []string{
		"System prompt=1000", "Memory files=500",
		"System tools=300", "Subagents=100", "MCP tools=200", "Messages=7900",
	}
	if !slices.Equal(got, want) {
		t.Errorf("assigned = %v, want %v", got, want)
	}
}

// A negative residual clamps Messages to zero; the fixed components are
// never scaled down to absorb the overage.
func TestAssignResidual_NegativeResidualClampsToZero(t *testing.T) {
	t.Parallel()
	est := componentEstimates{
		SystemPromptBase: 1_000,
		MemoryFiles:      500,
	}
	got := scaledSig(assignResidual(est, 600))
	want := []string{
		"System prompt=1000", "Memory files=500",
		"System tools=0", "Subagents=0", "MCP tools=0", "Messages=0",
	}
	if !slices.Equal(got, want) {
		t.Errorf("assigned = %v, want %v (fixed kept, messages clamped)", got, want)
	}
}

// TestContextBreakdown_FreeSpaceNotNegative verifies the free space guard.
func TestContextBreakdown_FreeSpaceNotNegative(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: "x"}
	e.ContextTokens = 50_000
	bd := e.ContextBreakdown()
	for _, c := range bd.Categories {
		if c.IsFree && c.Tokens < 0 {
			t.Errorf("Free space negative: %d", c.Tokens)
		}
	}
}

// TestContextBreakdown_MCPLoadedAndDeferred splits MCP tools correctly.
func TestContextBreakdown_MCPLoadedAndDeferred(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	reg := mcp.NewRegistry(mcp.NewClientManager(nil, false, ""), mcp.ChangeCallbacks{})
	t.Cleanup(func() { _ = reg.Close() })
	reg.SetToolsForTest([]mcp.DiscoveredTool{
		{
			Name: "mcp__srv__always", OriginalName: "always",
			ServerName: "srv", Description: "always load",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			AlwaysLoad:  true,
		},
		{
			Name: "mcp__srv__ondemand", OriginalName: "ondemand",
			ServerName: "srv", Description: "load on demand",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			AlwaysLoad:  false,
		},
	})
	e.mcpRegistry = reg
	e.SetSystemPrompt("x")
	e.ContextTokens = 10_000
	bd := e.ContextBreakdown()
	if len(bd.MCPToolsLoaded)+len(bd.MCPToolsDeferred) == 0 {
		t.Error("expected MCP tool details; got none")
	}
}

// TestContextBreakdown_ThreadSafety runs ContextBreakdown from multiple
// goroutines to surface races.
func TestContextBreakdown_ThreadSafety(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: "x"}
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "hi"},
		}},
	}
	e.ContextTokens = 5_000

	done := make(chan struct{})
	for range 4 {
		go func() {
			for range 50 {
				_ = e.ContextBreakdown()
			}
			done <- struct{}{}
		}()
	}
	for range 4 {
		<-done
	}
}

// TestContextBreakdown_PercentagesSumTo100 verifies category percentages
// sum to 100% (within rounding).
func TestContextBreakdown_PercentagesSumTo100(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: "x"}
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "hi"},
		}},
	}
	e.ContextTokens = 8_000
	bd := e.ContextBreakdown()
	total := 0.0
	for _, c := range bd.Categories {
		total += c.Percentage
	}
	if math.Abs(total-100.0) > 0.1 {
		t.Errorf("percentages sum = %.4f, want 100.0", total)
	}
}

// TestContextBreakdown_CategoryIDs verifies every emitted category carries a
// stable semantic ID for wui-side i18n. Every entry in the fixture's expected
// set must actually emit, otherwise its ID mapping goes untested.
func TestContextBreakdown_CategoryIDs(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "1")
	memDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte("# Memory\n\n- [Note](notes.md) — some durable memory notes\n"), 0o644); err != nil {
		t.Fatalf("create MEMORY.md: %v", err)
	}
	e := newTestEngineForBreakdown(t)
	inj, ok := context.ReadMemoryInjection(memDir)
	if !ok {
		t.Fatal("ReadMemoryInjection returned false; typed memory must be enabled")
	}
	e.SetSystemPromptSpec(context.BuildSystemPromptSpec(e.workingDir, e.projectDir, nil, "test-skill: a test", memDir).WithMemoryBlock(inj))
	e.SetSkillListing("test-skill: a test")
	e.SetAgentDefs([]*types.AgentDefinition{
		{AgentType: "TestAgent", WhenToUse: "test use"},
	})
	reg := mcp.NewRegistry(mcp.NewClientManager(nil, false, ""), mcp.ChangeCallbacks{})
	t.Cleanup(func() { _ = reg.Close() })
	reg.SetToolsForTest([]mcp.DiscoveredTool{
		{
			Name: "mcp__srv__always", OriginalName: "always",
			ServerName: "srv", Description: "always load",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			AlwaysLoad:  true,
		},
	})
	e.mcpRegistry = reg
	// stubTool and testTool both feed "System tools": the merged category
	// bills each built-in's full request entry (name + Prompt + schema),
	// and the Agent stub contributes exactly that same form. The stub prompt
	// embeds the per-agent line (as the real prompt does), so it stays larger
	// than the subagents carve and "System tools" keeps emitting.
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: "Run a shell command."}
	e.tools["Read"] = &testTool{name: "Read"}
	e.tools["Agent"] = &stubTool{name: "Agent", prompt: "Launch a new agent. - TestAgent: test use (Tools: All tools)"}
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "Hello world"},
		}},
	}
	e.ContextTokens = 50_000

	want := map[string]string{
		"System prompt":      "system_prompt",
		"Memory files":       "memory_files",
		"System tools":       "system_tools",
		"Subagents":          "subagents",
		"MCP tools":          "mcp_tools",
		"Messages":           "messages",
		"Free space":         "free_space",
		"Autocompact buffer": "autocompact_buffer",
	}

	bd := e.ContextBreakdown()
	emitted := map[string]bool{}
	for _, c := range bd.Categories {
		id, ok := want[c.Name]
		if !ok {
			t.Fatalf("unexpected category name %q", c.Name)
		}
		if c.ID != id {
			t.Errorf("category %q ID = %q, want %q", c.Name, c.ID, id)
		}
		emitted[c.Name] = true
	}
	for name := range want {
		if !emitted[name] {
			t.Errorf("category %q not emitted; its ID mapping is untested", name)
		}
	}
}

// 2026-11-15 category merge: "Platform info" and "Skill listing" fold into
// "System prompt", "Custom agents" into "System tools". 2026-12-13 reorg:
// the per-agent lines are carved back out of "System tools" into their own
// "Subagents" category (the wui subagents accordion's billing bucket). The
// emitted category list is exactly the seven categories plus the
// always-emitted free/reserved slices — with every input source active.
func TestContextBreakdown_MergedCategoriesExactlySeven(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "1")
	e := newTestEngineForBreakdown(t)
	// The memory source rides in the injected block so "Memory files" is
	// nonzero — attributed at injection, not fabricated from disk state.
	memDir := t.TempDir()
	inj, ok := context.ReadMemoryInjection(memDir)
	if !ok {
		t.Fatal("ReadMemoryInjection returned false; typed memory must be enabled")
	}
	e.SetSystemPromptSpec(context.BuildSystemPromptSpec(e.workingDir, e.projectDir, nil, "test-skill: a test", memDir).WithMemoryBlock(inj))
	e.SetSkillListing("test-skill: a test")
	e.SetAgentDefs([]*types.AgentDefinition{
		{AgentType: "TestAgent", WhenToUse: "test use"},
	})
	reg := mcp.NewRegistry(mcp.NewClientManager(nil, false, ""), mcp.ChangeCallbacks{})
	t.Cleanup(func() { _ = reg.Close() })
	reg.SetToolsForTest([]mcp.DiscoveredTool{
		{
			Name: "mcp__srv__always", OriginalName: "always",
			ServerName: "srv", Description: "always load",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			AlwaysLoad:  true,
		},
	})
	e.mcpRegistry = reg
	// The stub prompt embeds the per-agent line (as the real prompt does),
	// so "System tools" keeps a nonzero remainder after the carve.
	e.tools["Agent"] = &stubTool{name: "Agent", prompt: "Launch a new agent. - TestAgent: test use (Tools: All tools)"}
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "Hello world"},
		}},
	}
	e.ContextTokens = 50_000

	want := []string{
		"System prompt", "Memory files", "System tools", "Subagents", "MCP tools",
		"Messages", "Free space", "Autocompact buffer",
	}
	bd := e.ContextBreakdown()
	var got []string
	for _, c := range bd.Categories {
		got = append(got, c.Name)
		if c.Tokens == 0 {
			t.Errorf("category %q emitted with zero tokens", c.Name)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("categories = %v\nwant exactly the seven categories plus free/reserved:\n  %v", got, want)
	}
}

// The merged "System prompt" estimate keeps the platform and skills text in
// the base: with exactly System prompt and Messages nonzero and
// ContextTokens set to their estimate sum, proportional scaling is the
// identity, so the category value must equal the expanded-raw estimate
// (stubs expanded, memory stripped — platform/skills NOT stripped).
func TestContextBreakdown_SystemPromptIncludesPlatformAndSkills(t *testing.T) {
	// Memory off and an isolated home pin the stub expansion: no memory
	// section, DefaultBasePrompt fallback, empty soul.
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "0")
	e := newTestEngineForBreakdown(t)
	t.Setenv("HOME", t.TempDir())

	skillListing := "- merge-alpha — pinned skill line alpha\n- merge-beta — pinned skill line beta"
	b := context.NewBuilder(e.workingDir)
	b.ProjectDir = e.projectDir
	b.SkillListing = skillListing
	raw := b.Build()
	e.SetSystemPrompt(raw)
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "hello world"},
		}},
	}

	wantText := strings.Replace(raw, "{{SYSTEM}}", context.DefaultBasePrompt(), 1)
	wantText = strings.Replace(wantText, "{{SOUL}}", defaultSoulWrappedForTest(), 1)
	wantText = strings.Replace(wantText, "{{MODEL}}", "claude-test", 1)
	wantText = strings.Replace(wantText, "{{MODALITIES}}", "text", 1)
	wantBase := e.EstimateTokensCalibrated(wantText)
	wantMessages := int(math.Ceil(float64(e.EstimateTokensCalibrated("hello world")) * 4.0 / 3.0))
	e.ContextTokens = wantBase + wantMessages

	bd := e.ContextBreakdown()
	for _, c := range bd.Categories {
		switch c.Name {
		case "System prompt":
			if c.Tokens != wantBase {
				t.Errorf("System prompt = %d, want %d (base + platform + skills, stubs expanded; raw alone estimates at %d)",
					c.Tokens, wantBase, e.EstimateTokensCalibrated(raw))
			}
		case "Messages":
			if c.Tokens != wantMessages {
				t.Errorf("Messages = %d, want %d (4/3-padded user text)", c.Tokens, wantMessages)
			}
		}
	}
}

// The merged "System tools" category bills the Agent tool's full request
// entry — estimateSingleTool, whose Prompt() half naturally carries the
// per-agent lines — not the zero-agent boilerplate static item.
func TestContextBreakdown_SystemToolsBillsAgentFullEntry(t *testing.T) {
	// Memory off keeps the scaled pie at exactly base + tools + messages, so
	// the category value maps 1:1 to the estimate.
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "0")
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	agentStub := &stubTool{name: "Agent", prompt: strings.Repeat("agent full prompt body ", 300)}
	e.tools["Agent"] = agentStub
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "hi"},
		}},
	}

	wantTools := e.estimateSingleTool(agentStub)
	wantBase := e.EstimateTokensCalibrated("x")
	wantMessages := int(math.Ceil(float64(e.EstimateTokensCalibrated("hi")) * 4.0 / 3.0))
	e.ContextTokens = wantBase + wantTools + wantMessages

	bd := e.ContextBreakdown()
	for _, c := range bd.Categories {
		if c.Name == "System tools" {
			if c.Tokens != wantTools {
				t.Errorf("System tools = %d, want %d (estimateSingleTool on the Agent stub: full Prompt(), not the boilerplate static item)",
					c.Tokens, wantTools)
			}
			return
		}
	}
	t.Fatal(`"System tools" category not emitted`)
}

// The subagents carve reattributes the per-agent lines out of "System
// tools": the new category's tokens equal the per-agent detail rows' sum
// (same FormatAgentLine bytes, same estimator), and the deduction conserves
// the pre-carve System tools estimate exactly.
func TestContextBreakdown_SubagentsCarveReattributesAgentLines(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "0")
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	line := agenttool.FormatAgentLine(&types.AgentDefinition{AgentType: "Worker", WhenToUse: "grunt work"})
	// The Agent tool's request form embeds the line, as the real prompt does;
	// enough boilerplate around it that the carve stays a strict subset.
	e.tools["Agent"] = &stubTool{name: "Agent", prompt: "Launch agents.\n" + line + "\n" + strings.Repeat("boilerplate prose ", 60)}
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: "Run a shell command."}
	e.SetAgentDefs([]*types.AgentDefinition{{AgentType: "Worker", WhenToUse: "grunt work"}})
	e.ContextTokens = 50_000

	bd := e.ContextBreakdown()
	var sys, sub, order int
	for _, c := range bd.Categories {
		switch c.Name {
		case "System tools":
			sys = c.Tokens
			if order != 0 {
				t.Errorf("System tools appears after another carved category (order=%d)", order)
			}
			order = 1
		case "Subagents":
			sub = c.Tokens
			if order != 1 {
				t.Errorf("Subagents emitted out of order after System tools (order=%d)", order)
			}
			order = 2
		}
	}
	if order != 2 {
		t.Fatalf("System tools/Subagents not both emitted (order=%d)", order)
	}

	agentSum := 0
	for _, a := range bd.Agents {
		agentSum += a.Tokens
	}
	if agentSum == 0 {
		t.Fatal("agent detail rows sum to zero; fixture agent definition missing")
	}
	if sub != agentSum {
		t.Errorf("Subagents = %d, want %d (sum of the per-agent detail rows' estimates)", sub, agentSum)
	}
	wantSys := e.estimateSystemTools(e.tools, nil, nil) - agentSum
	if sys != wantSys {
		t.Errorf("System tools = %d, want %d (pre-carve estimate minus the agent lines)", sys, wantSys)
	}
	if sys+sub != e.estimateSystemTools(e.tools, nil, nil) {
		t.Errorf("System tools (%d) + Subagents (%d) != pre-carve estimate (%d) — carve not conserved",
			sys, sub, e.estimateSystemTools(e.tools, nil, nil))
	}
	// The wui labels off the id, not the English name.
	for _, c := range bd.Categories {
		if c.Name == "Subagents" && c.ID != "subagents" {
			t.Errorf("Subagents ID = %q, want subagents", c.ID)
		}
	}
}

// The carve bills only when the Agent tool's prompt is actually in the
// request: a disabled or undiscovered-deferred Agent tool contributes no
// agent-line bytes, so no Subagents category may appear.
func TestContextBreakdown_SubagentsAbsentWhenAgentToolNotBilled(t *testing.T) {
	defs := []*types.AgentDefinition{{AgentType: "Worker", WhenToUse: "grunt work"}}

	t.Run("deferred undiscovered", func(t *testing.T) {
		e := newTestEngineForBreakdown(t)
		e.SetSystemPrompt("x")
		e.toolSearch = newToolSearchState()
		e.tools["Agent"] = deferredStubTool("Agent")
		e.SetAgentDefs(defs)
		e.ContextTokens = 5_000
		for _, c := range e.ContextBreakdown().Categories {
			if c.Name == "Subagents" {
				t.Errorf("Subagents = %d tokens, but the deferred-undiscovered Agent tool's prompt never enters the request", c.Tokens)
			}
		}
	})

	t.Run("disabled", func(t *testing.T) {
		e := newTestEngineForBreakdown(t)
		e.SetSystemPrompt("x")
		e.tools["Agent"] = namedDisabledTool{name: "Agent"}
		e.SetAgentDefs(defs)
		e.ContextTokens = 5_000
		for _, c := range e.ContextBreakdown().Categories {
			if c.Name == "Subagents" {
				t.Errorf("Subagents = %d tokens, but the disabled Agent tool's prompt never enters the request", c.Tokens)
			}
		}
	})
}

// The clamp caps the carve at the pre-carve "System tools" estimate. A real
// Agent prompt embeds the lines, so the clamp is only reachable with a
// stubbed near-empty prompt plus agent lines whose sum overshoots the
// category. The clamped category lands on exactly zero, which buildCategories
// drops (it would still emit a negative), and Subagents carries the capped
// value instead of the overshooting Σ lines.
func TestContextBreakdown_SubagentsCarveClampedToSystemTools(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "0")
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	e.tools["Agent"] = &stubTool{name: "Agent", prompt: ""}
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: "Run a shell command."}
	var defs []*types.AgentDefinition
	for i := range 8 {
		defs = append(defs, &types.AgentDefinition{
			AgentType: fmt.Sprintf("worker-%d", i),
			WhenToUse: strings.Repeat("diligent over-provisioned grunt work prose ", 40),
		})
	}
	e.SetAgentDefs(defs)
	e.ContextTokens = 50_000

	preCarve := e.estimateSystemTools(e.tools, nil, nil)
	carve := 0
	for _, d := range defs {
		carve += e.EstimateTokensCalibrated(agenttool.FormatAgentLine(d))
	}
	if carve <= preCarve {
		t.Fatalf("fixture does not exercise the clamp: Σ agent lines %d <= System tools estimate %d", carve, preCarve)
	}

	bd := e.ContextBreakdown()
	sub := -1
	for _, c := range bd.Categories {
		switch c.Name {
		case "System tools":
			t.Errorf("System tools emitted with %d tokens, but the clamp zeroes the category and the zero-token rule drops it", c.Tokens)
		case "Subagents":
			sub = c.Tokens
		}
	}
	if sub == -1 {
		t.Fatal(`"Subagents" category not emitted`)
	}
	if sub != preCarve {
		t.Errorf("Subagents = %d, want %d (pre-carve System tools estimate; the uncapped Σ agent lines is %d)", sub, preCarve, carve)
	}
}

// "Tool prompts" merged into "System tools": the merged category bills each
// built-in's full request entry (name + Prompt + schema), so a prompt-heavy
// tool must make "System tools" — not a separate prompt category — carry the
// bytes, at the tool's own estimate (fixed components are never rescaled).
func TestContextBreakdown_NoToolPromptsCategory(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: strings.Repeat("Run a shell command. ", 500)}
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("hello world ", 20))}},
	}
	e.ContextTokens = 5_000

	bd := e.ContextBreakdown()
	systemTools, messages := -1, -1
	for _, c := range bd.Categories {
		switch c.Name {
		case "Tool prompts":
			t.Error(`category "Tool prompts" still emitted; it merged into "System tools"`)
		case "System tools":
			systemTools = c.Tokens
		case "Messages":
			messages = c.Tokens
		}
	}
	if systemTools < 0 {
		t.Fatal(`"System tools" category not emitted`)
	}
	if messages < 0 {
		t.Fatal(`"Messages" category not emitted`)
	}
	if want := e.estimateSingleTool(e.tools["Bash"]); systemTools != want {
		t.Errorf("System tools = %d, want %d — the prompt-heavy tool's full request entry at its own estimate", systemTools, want)
	}
}

// An undiscovered deferred tool never enters the request — callLLM routes
// through FilterToolsForRequest, which partitions it out — so no category may
// bill its request form. The detail list still shows it as deferred.
func TestContextBreakdown_DeferredUndiscoveredExcluded(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	e.toolSearch = newToolSearchState()
	e.tools["PlanSearch"] = tool.BuildTool(tool.ToolDef{
		Name_:        "PlanSearch",
		ShouldDefer_: true,
		Prompt_:      strings.Repeat("plan search prompt body ", 200),
		InputSchema_: func() json.RawMessage { return json.RawMessage(`{"type":"object"}`) },
		Description_: func(json.RawMessage) (string, error) { return "plan search", nil },
		Call_: func(_ stdctx.Context, _ json.RawMessage, _ *tool.ToolUseContext) (*tool.ToolResult, error) {
			return &tool.ToolResult{Data: "ok"}, nil
		},
	})
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("hi")}},
	}
	e.ContextTokens = 5_000

	bd := e.ContextBreakdown()
	for _, c := range bd.Categories {
		if c.Name == "Tool prompts" || c.Name == "System tools" {
			t.Errorf("category %q bills PlanSearch, which never enters the request", c.Name)
		}
	}
	if len(bd.DeferredBuiltinTools) != 1 || bd.DeferredBuiltinTools[0].Name != "PlanSearch" {
		t.Errorf("DeferredBuiltinTools = %v, want exactly PlanSearch", toolDetailSig(bd.DeferredBuiltinTools))
	}
}

// TestContextBreakdown_SectionsOnPayload: the accordion payload carries the
// section arrays once a real breakdown exists (2026-11-15 reintroduction —
// the old per-section field was removed for duplicating categories; the new
// one is the accordion's content source, not a category duplicate).
func TestContextBreakdown_SectionsOnPayload(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("You are a test assistant.")
	e.SetSkillListing("test-skill: a test")
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: "Run a shell command."}
	e.ContextTokens = 50_000

	bd := e.ContextBreakdown()
	if len(bd.SystemPromptSections) == 0 {
		t.Fatal("SystemPromptSections empty, want at least the other section")
	}
	if bd.SystemPromptSections[0].ID != "other" {
		t.Errorf("first section id = %q, want other for an anchorless prompt", bd.SystemPromptSections[0].ID)
	}
	payload, err := json.Marshal(bd)
	if err != nil {
		t.Fatalf("marshal breakdown: %v", err)
	}
	// Match the quoted JSON key, not the bare name: t.TempDir() embeds the
	// test's own name into the projectspace path, which MemoryFiles carries.
	if !bytes.Contains(payload, []byte(`"SystemPromptSections"`)) {
		t.Error("payload lacks SystemPromptSections")
	}
}

// TestContextBreakdown_MessageBreakdown verifies message breakdown fields.
func TestContextBreakdown_MessageBreakdown(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: "x"}
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "user text"},
		}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolUse, Name: "Bash", Input: json.RawMessage(`{"command":"ls"}`)},
		}},
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolResult, Content: json.RawMessage(`"file1\nfile2"`)},
		}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "Here you go."},
		}},
	}
	e.ContextTokens = 5_000
	bd := e.ContextBreakdown()
	if bd.MessageBreakdown == nil {
		t.Fatal("MessageBreakdown is nil")
	}
	mb := bd.MessageBreakdown
	if mb.ToolCallTokens == 0 {
		t.Error("ToolCallTokens should be > 0")
	}
	if mb.ToolResultTokens == 0 {
		t.Error("ToolResultTokens should be > 0")
	}
	if mb.UserTextTokens == 0 {
		t.Error("UserTextTokens should be > 0")
	}
	if mb.AssistantTextTokens == 0 {
		t.Error("AssistantTextTokens should be > 0")
	}
	found := false
	for _, tc := range mb.ToolCallsByType {
		if tc.Name == "Bash" {
			found = true
			break
		}
	}
	if !found {
		t.Error("Bash tool should appear in ToolCallsByType")
	}
}

// TestComputeReservedTokens verifies reserved token formula.
func TestComputeReservedTokens(t *testing.T) {
	if got := computeReservedTokens(200_000, 16_000); got != 14_000 {
		t.Errorf("computeReservedTokens(200K) = %d, want 14000 (7%% of 200K)", got)
	}
	if got := computeReservedTokens(20_000, 16_000); got != 3_000 {
		t.Errorf("computeReservedTokens(20K) = %d, want 3000 (min)", got)
	}
	if got := computeReservedTokens(0, 0); got != 0 {
		t.Errorf("computeReservedTokens(0) = %d, want 0", got)
	}
}

// TestBuildGrid_ReservedCategoryHasSquares verifies reserved categories get grid squares.
func TestBuildGrid_ReservedCategoryHasSquares(t *testing.T) {
	cats := []ContextCategory{
		{Name: "Messages", Tokens: 80_000, Color: ColorMessages},
		{Name: "Free space", Tokens: 106_000, Color: ColorFree, IsFree: true},
		{Name: "Autocompact buffer", Tokens: 14_000, Color: ColorReserved, IsReserved: true},
	}
	rows := BuildGrid(cats, 200_000)

	var reservedCount int
	for _, row := range rows {
		for _, sq := range row {
			if sq.CategoryName == "Autocompact buffer" {
				reservedCount++
			}
		}
	}
	if reservedCount == 0 {
		t.Errorf("Autocompact buffer should have at least 1 grid square, got %d", reservedCount)
	}
}

// TestBuildGrid_FreeSpaceHasSquares verifies free space gets grid squares.
func TestBuildGrid_FreeSpaceHasSquares(t *testing.T) {
	cats := []ContextCategory{
		{Name: "Messages", Tokens: 50_000, Color: ColorMessages},
		{Name: "Free space", Tokens: 136_000, Color: ColorFree, IsFree: true},
		{Name: "Autocompact buffer", Tokens: 14_000, Color: ColorReserved, IsReserved: true},
	}
	rows := BuildGrid(cats, 200_000)

	var freeCount int
	for _, row := range rows {
		for _, sq := range row {
			if sq.CategoryName == "Free space" {
				freeCount++
			}
		}
	}
	if freeCount == 0 {
		t.Errorf("Free space should have at least 1 grid square, got %d", freeCount)
	}
}

// TestContextBreakdown_FreeSpaceNotZeroWhenContextHalfFull verifies free space
// has tokens when context usage is well below the window.
func TestContextBreakdown_FreeSpaceNotZeroWhenContextHalfFull(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: "x"}
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "hi"},
		}},
	}
	// Half of 200K window.
	e.ContextTokens = 100_000

	bd := e.ContextBreakdown()
	var freeCat *ContextCategory
	for i := range bd.Categories {
		if bd.Categories[i].IsFree {
			freeCat = &bd.Categories[i]
			break
		}
	}
	if freeCat == nil {
		t.Fatal("no Free space category in breakdown")
	}
	if freeCat.Tokens == 0 {
		t.Errorf("Free space tokens = 0, want > 0 (context only uses half the window)")
	}
}

// TestIsMCPToolName verifies MCP tool name detection.
func TestIsMCPToolName(t *testing.T) {
	if !isMCPToolName("mcp__srv__tool") {
		t.Error("expected mcp__srv__tool to be MCP")
	}
	if isMCPToolName("Bash") {
		t.Error("Bash should not be MCP")
	}
}

// TestDumpAPIRequest_SnapshotsState verifies DumpAPIRequest returns a non-nil
// dump with the correct engine state and messages.
func TestDumpAPIRequest_SnapshotsState(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("You are a test assistant.")
	e.SetMessages([]types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "Hello"},
		}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "Hi there"},
		}},
	})

	dump := e.DumpAPIRequest()
	if dump == nil {
		t.Fatal("DumpAPIRequest returned nil")
	}
	if dump.Model != "claude-test" {
		t.Errorf("Model = %q, want claude-test", dump.Model)
	}
	if dump.MaxTokens != 16000 {
		t.Errorf("MaxTokens = %d, want 16000", dump.MaxTokens)
	}
	if dump.ContextWindow != 200000 {
		t.Errorf("ContextWindow = %d, want 200000", dump.ContextWindow)
	}
	if dump.IsSubagent {
		t.Error("IsSubagent should be false")
	}
	// 2 original messages + 1 prepended context message = 3.
	if len(dump.Messages) != 3 {
		t.Errorf("Messages count = %d, want 3 (2 original + 1 context prepend)", len(dump.Messages))
	}
	if len(dump.SystemPrompt) == 0 {
		t.Error("SystemPrompt should not be empty")
	}

	// Verify messages include prepended context (CLAUDE.md).
	// The first message should be a user message with <system-reminder>.
	if dump.Messages[0].Role != types.RoleUser {
		t.Errorf("first message role = %q, want user (context prepend)", dump.Messages[0].Role)
	}
}

// ---------------------------------------------------------------------------
// upsertAttachment / upsertToolCall unit tests
// ---------------------------------------------------------------------------

func TestUpsertAttachment_NewEntry(t *testing.T) {
	t.Parallel()
	mb := &MessageBreakdown{}
	mb.upsertAttachment("file", 100)
	if len(mb.AttachmentsByType) != 1 {
		t.Fatalf("expected 1 attachment, got %d", len(mb.AttachmentsByType))
	}
	if mb.AttachmentsByType[0].Name != "file" {
		t.Errorf("name = %q, want %q", mb.AttachmentsByType[0].Name, "file")
	}
	if mb.AttachmentsByType[0].Tokens != 100 {
		t.Errorf("tokens = %d, want 100", mb.AttachmentsByType[0].Tokens)
	}
}

func TestUpsertAttachment_Accumulate(t *testing.T) {
	t.Parallel()
	mb := &MessageBreakdown{}
	mb.upsertAttachment("file", 100)
	mb.upsertAttachment("file", 50)
	if len(mb.AttachmentsByType) != 1 {
		t.Fatalf("expected 1 attachment (accumulated), got %d", len(mb.AttachmentsByType))
	}
	if mb.AttachmentsByType[0].Tokens != 150 {
		t.Errorf("tokens = %d, want 150 (accumulated)", mb.AttachmentsByType[0].Tokens)
	}
}

func TestUpsertToolCall_UpdateExisting(t *testing.T) {
	t.Parallel()
	mb := &MessageBreakdown{}
	mb.upsertToolCall("Bash", 100, 0)
	mb.upsertToolCall("Bash", 50, 0)
	if len(mb.ToolCallsByType) != 1 {
		t.Fatalf("expected 1 tool call entry, got %d", len(mb.ToolCallsByType))
	}
	if mb.ToolCallsByType[0].CallTokens != 150 {
		t.Errorf("CallTokens = %d, want 150", mb.ToolCallsByType[0].CallTokens)
	}
	if mb.ToolCallsByType[0].ResultTokens != 0 {
		t.Errorf("ResultTokens = %d, want 0", mb.ToolCallsByType[0].ResultTokens)
	}
}

// ---------------------------------------------------------------------------
// tokenCountForBlock tests
// ---------------------------------------------------------------------------

func TestTokenCountForBlock_Document(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	// est wins over the size-based fallback and over the tiny JSON branch.
	est := e.tokenCountForBlock(types.NewDocumentBlock("a.pdf", "/x/a.pdf", "application/pdf", 2<<20, 5000))
	if est != 5000 {
		t.Errorf("document est-tokens branch = %d, want 5000", est)
	}
	fallback := e.tokenCountForBlock(types.NewDocumentBlock("a.bin", "/x/a.bin", "application/octet-stream", 400, 0))
	if fallback != 100 {
		t.Errorf("document size/4 fallback = %d, want 100", fallback)
	}
}

func TestTokenCountForBlock_Thinking(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	block := types.ContentBlock{Type: types.ContentTypeThinking, Thinking: "I need to think about this carefully"}
	got := e.tokenCountForBlock(block)
	// Seed-ratio 6-feature estimate for "I need to think about this carefully":
	// 36 runes → Other 36, Words 7 (no CJK/struct/digit/indent);
	// 7×0.48 + 36×0.11 = 7.32 → 7.
	if got != 7 {
		t.Errorf("thinking block token count = %d, want 7", got)
	}
}

func TestTokenCountForBlock_UnknownType(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	block := types.ContentBlock{Type: "image", Text: "an image block"}
	got := e.tokenCountForBlock(block)
	// Marshal yields {"type":"image","text":"an image block"} — 40 runes:
	// Struct 12 (quotes/braces/colons; ',' is not a struct char), Other 28
	// (25 letters + 2 spaces + comma), Words 3.
	// 12×1.38 + 3×0.48 + 28×0.11 = 21.08 → 21.
	if got != 21 {
		t.Errorf("unknown-type token count = %d, want 21", got)
	}
}

// ---------------------------------------------------------------------------
// safePct tests
// ---------------------------------------------------------------------------

func TestSafePct_ZeroWhole(t *testing.T) {
	t.Parallel()
	// safePct guards the divide: a zero or negative whole yields exactly 0.
	want := 0.0
	if got := safePct(50, 0); got != want {
		t.Errorf("safePct(50, 0) = %f, want %f", got, want)
	}
	if got := safePct(50, -1); got != want {
		t.Errorf("safePct(50, -1) = %f, want %f", got, want)
	}
}

func TestSafePct_Normal(t *testing.T) {
	t.Parallel()
	if got := safePct(50, 100); got != 50.0 {
		t.Errorf("safePct(50, 100) = %f, want 50.0", got)
	}
}

func TestSafePct_Fraction(t *testing.T) {
	t.Parallel()
	got := safePct(1, 3)
	if math.Abs(got-33.333333) > 0.01 {
		t.Errorf("safePct(1, 3) = %f, want ~33.33", got)
	}
}

// ---------------------------------------------------------------------------
// toolsClone tests
// ---------------------------------------------------------------------------

func TestToolsClone_Nil(t *testing.T) {
	t.Parallel()
	if got := toolsClone(nil); got != nil {
		t.Error("expected nil for nil input")
	}
}

func TestToolsClone_Copy(t *testing.T) {
	t.Parallel()
	original := map[string]tool.Tool{
		"Bash": &stubTool{name: "Bash"},
	}
	cloned := toolsClone(original)
	if len(cloned) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(cloned))
	}
	if _, ok := cloned["Bash"]; !ok {
		t.Error("cloned map missing Bash")
	}
	// Mutating clone should not affect original
	cloned["Read"] = &stubTool{name: "Read"}
	if _, ok := original["Read"]; ok {
		t.Error("original should not have Read after clone mutation")
	}
}

// ---------------------------------------------------------------------------
// estimateComponents — attachment path
// ---------------------------------------------------------------------------

func TestContextBreakdown_AttachmentInMessages(t *testing.T) {
	t.Parallel()
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: "x"}
	e.messages = []types.Message{
		{
			Role: types.RoleUser,
			Content: []types.ContentBlock{
				{Type: types.ContentTypeText, Text: "user text"},
			},
			Attachment: &types.Attachment{
				Type:   types.AttachmentTypeQueued,
				Prompt: "this is an attached file content that has some tokens",
			},
		},
	}
	e.ContextTokens = 10_000

	bd := e.ContextBreakdown()
	if bd.MessageBreakdown == nil {
		t.Fatal("MessageBreakdown is nil")
	}
	if bd.MessageBreakdown.AttachmentTokens == 0 {
		t.Error("AttachmentTokens should be > 0 when message has Attachment")
	}
	if len(bd.MessageBreakdown.AttachmentsByType) == 0 {
		t.Error("AttachmentsByType should have entries when message has Attachment")
	}
}

// ---------------------------------------------------------------------------
// estimateSystemTools — deferred + toolSearch paths
// Note: deferredStubTool is defined in toolsearch_test.go as a function returning tool.Tool.

func TestEstimateSystemTools_DeferredDiscovered(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	ts := newToolSearchState()
	ts.DiscoverTools([]string{"ToolSearch"})
	tools := map[string]tool.Tool{
		"ToolSearch": deferredStubTool("ToolSearch"),
		"Bash":       &stubTool{name: "Bash", prompt: "shell"},
	}
	got := e.estimateSystemTools(tools, ts, nil)
	// Both tools: ToolSearch is deferred but discovered → included.
	bashTokens := e.estimateSingleTool(tools["Bash"])
	toolSearchTokens := e.estimateSingleTool(tools["ToolSearch"])
	wantTotal := bashTokens + toolSearchTokens
	if got != wantTotal {
		t.Errorf("expected Bash+ToolSearch tokens (%d), got %d", wantTotal, got)
	}
}

func TestEstimateSystemTools_DeferredNotDiscovered(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	ts := newToolSearchState()
	tools := map[string]tool.Tool{
		"ToolSearch": deferredStubTool("ToolSearch"),
		"Bash":       &stubTool{name: "Bash", prompt: "shell"},
	}
	got := e.estimateSystemTools(tools, ts, nil)
	// ToolSearch is deferred+not discovered → skipped. Bash alone: ~1 token.
	// Verify by name: only Bash should be in the count.
	if got != e.estimateSingleTool(tools["Bash"]) {
		t.Errorf("expected only Bash tokens (%d), got %d (ToolSearch not skipped?)",
			e.estimateSingleTool(tools["Bash"]), got)
	}
}

func TestEstimateSystemTools_NilToolSearch(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	tools := map[string]tool.Tool{
		"ToolSearch": deferredStubTool("ToolSearch"),
		"Bash":       &stubTool{name: "Bash", prompt: "shell"},
	}
	got := e.estimateSystemTools(tools, nil, nil)
	// With nil toolSearch, deferred ToolSearch is included.
	bashTokens := e.estimateSingleTool(tools["Bash"])
	toolSearchTokens := e.estimateSingleTool(tools["ToolSearch"])
	wantTotal := bashTokens + toolSearchTokens
	if got != wantTotal {
		t.Errorf("expected Bash+ToolSearch tokens (%d), got %d", wantTotal, got)
	}
}

// ---------------------------------------------------------------------------
// buildDetails — attachment bucketing and by-type breakdowns
// ---------------------------------------------------------------------------

func TestContextBreakdown_BuildDetails_AttachmentBreakdown(t *testing.T) {
	t.Parallel()
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: "x"}
	// Six distinct attachment types: every one keeps its own bucket (TS neither
	// collapses nor truncates attachmentsByType). Descending prompt sizes make
	// the tokens-desc order deterministic.
	prompts := []string{
		strings.Repeat("alpha ", 60),
		strings.Repeat("beta ", 45),
		strings.Repeat("gamma ", 30),
		strings.Repeat("delta ", 20),
		strings.Repeat("eps ", 12),
		"tiny",
	}
	names := []types.AttachmentType{"doc", "image", "video", "audio", "code", "patch"}
	e.messages = []types.Message{}
	for i, p := range prompts {
		e.messages = append(e.messages, types.Message{
			Role: types.RoleUser,
			Content: []types.ContentBlock{
				{Type: types.ContentTypeText, Text: "msg"},
			},
			Attachment: &types.Attachment{Type: names[i], Prompt: p},
		})
	}
	e.ContextTokens = 20_000

	bd := e.ContextBreakdown()
	if bd.MessageBreakdown == nil {
		t.Fatal("MessageBreakdown is nil")
	}
	att := bd.MessageBreakdown.AttachmentsByType
	if len(att) != len(prompts) {
		t.Fatalf("AttachmentsByType = %d entries, want %d: %+v", len(att), len(prompts), att)
	}
	wantSum := 0
	for i, p := range prompts {
		want := e.EstimateTokensCalibrated(p)
		wantSum += want
		if att[i].Name != string(names[i]) {
			t.Errorf("bucket %d name = %q, want %q", i, att[i].Name, string(names[i]))
		}
		if att[i].Tokens != want {
			t.Errorf("bucket %q tokens = %d, want %d", names[i], att[i].Tokens, want)
		}
	}
	if bd.MessageBreakdown.AttachmentTokens != wantSum {
		t.Errorf("AttachmentTokens = %d, want %d", bd.MessageBreakdown.AttachmentTokens, wantSum)
	}
}

func TestContextBreakdown_BuildDetails_SkillsAndAgents(t *testing.T) {
	t.Parallel()
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: "x"}
	e.SetSkillListing("- skill-a: do something\n- skill-b: do another thing\n")
	e.SetAgentDefs([]*types.AgentDefinition{
		{AgentType: "TestAgent", WhenToUse: "for testing"},
		{AgentType: "CodeReview", WhenToUse: "for reviewing"},
	})
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("hi")}},
	}
	e.ContextTokens = 10_000

	bd := e.ContextBreakdown()
	if len(bd.Skills) == 0 {
		t.Error("expected skill details")
	}
	if len(bd.Agents) == 0 {
		t.Error("expected agent details")
	}
}

// Agent detail rows share the Agent prompt's own line assembly, so each
// row's tokens are the FormatAgentLine text (Tools segment included). The
// rows are informational detail; the cost itself sits inside the Agent
// tool's Prompt() and is billed to "System tools".
func TestContextBreakdown_AgentDetailRowsUsePromptLines(t *testing.T) {
	t.Parallel()
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	e.tools["Agent"] = &stubTool{name: "Agent", prompt: "agent prompt"}
	defs := []*types.AgentDefinition{
		{AgentType: "Alpha", WhenToUse: "when alpha"},
		{AgentType: "Beta", WhenToUse: "when beta", Tools: []string{"Read", "Bash"}},
	}
	e.SetAgentDefs(defs)
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("hi")}},
	}
	e.ContextTokens = 10_000

	bd := e.ContextBreakdown()
	if len(bd.Agents) != len(defs) {
		t.Fatalf("Agents = %d entries, want %d", len(bd.Agents), len(defs))
	}
	for i, d := range defs {
		want := e.EstimateTokensCalibrated(agenttool.FormatAgentLine(d))
		if bd.Agents[i].AgentType != d.AgentType {
			t.Errorf("Agents[%d].AgentType = %q, want %q", i, bd.Agents[i].AgentType, d.AgentType)
		}
		if bd.Agents[i].Tokens != want {
			t.Errorf("agent %q tokens = %d, want %d (FormatAgentLine estimate)",
				d.AgentType, bd.Agents[i].Tokens, want)
		}
	}
}

func TestContextBreakdown_BuildDetails_MultipleToolCallsAllKept(t *testing.T) {
	t.Parallel()
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	// Seven tool calls with strictly increasing input sizes: every bucket
	// must survive (no top-N slice) in descending call+result order.
	var msgs []types.Message
	for i := range 7 {
		input := json.RawMessage(`{"p":"` + strings.Repeat("x", i*40) + `"}`)
		id := fmt.Sprintf("tu-%d", i)
		msgs = append(msgs,
			types.Message{
				Role: types.RoleAssistant,
				Content: []types.ContentBlock{
					{Name: fmt.Sprintf("Tool%d", i), ID: id, Type: types.ContentTypeToolUse, Input: input},
				},
			},
			types.Message{
				Role: types.RoleUser,
				Content: []types.ContentBlock{
					{Type: types.ContentTypeToolResult, ToolUseID: id, Content: json.RawMessage(`"ok"`)},
				},
			},
		)
	}
	e.messages = msgs
	e.ContextTokens = 30_000

	bd := e.ContextBreakdown()
	if bd.MessageBreakdown == nil {
		t.Fatal("MessageBreakdown is nil")
	}
	got := make([]string, 0, len(bd.MessageBreakdown.ToolCallsByType))
	for _, tc := range bd.MessageBreakdown.ToolCallsByType {
		got = append(got, tc.Name)
	}
	want := []string{"Tool6", "Tool5", "Tool4", "Tool3", "Tool2", "Tool1", "Tool0"}
	if !slices.Equal(got, want) {
		t.Errorf("ToolCallsByType = %v, want %v (all kept, sorted desc)", got, want)
	}
}

func TestEstimateSystemPromptSections_UsesRawSystemPrompt(t *testing.T) {
	t.Parallel()
	raw := strings.Repeat("word ", 500) // ~500 tokens
	spec := context.LiteralSystemPrompt(raw)
	claims := context.ClaimPromptSources(spec.BlockTexts(), spec)
	sections := (&Engine{}).estimateSystemPromptSections(spec, claims, "", nil)
	if sections.base < 400 {
		t.Errorf("base tokens = %d, want >= 400 (raw systemPrompt has ~500 tokens)", sections.base)
	}
}

// TestContextBreakdown_ResidualSumsToTotalExact verifies that the content
// (non-free, non-reserved) categories sum to TotalTokens — the API-reported
// actual usage — with Messages carrying the exact residual. Autocompact
// buffer (reserved) is part of free space, not part of used tokens.
func TestContextBreakdown_ResidualSumsToTotalExact(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	spec := context.LiteralSystemPrompt(strings.Repeat("word ", 1000))
	e.SetSystemPromptSpec(spec)
	e.ContextTokens = 50_000

	bd := e.ContextBreakdown()
	if bd.TotalTokens != 50_000 {
		t.Fatalf("TotalTokens = %d, want 50000", bd.TotalTokens)
	}

	contentSum := 0
	freeSum := 0
	for _, c := range bd.Categories {
		if c.IsFree || c.IsReserved {
			freeSum += c.Tokens
		} else {
			contentSum += c.Tokens
		}
	}
	if contentSum != bd.TotalTokens {
		t.Errorf("content categories sum = %d, want %d (TotalTokens = used). reserved is leaking into used.",
			contentSum, bd.TotalTokens)
	}
	window := e.autoCompactConfig.ContextWindow
	if freeSum != window-bd.TotalTokens {
		t.Errorf("free+reserved sum = %d, want %d (contextWindow - TotalTokens)", freeSum, window-bd.TotalTokens)
	}
	// The residual lands in Messages precisely: the fixed estimate here is
	// the expanded literal's token count, and nothing else is nonzero.
	fixed := 0
	for _, c := range bd.Categories {
		if !c.IsFree && !c.IsReserved && c.Name != "Messages" {
			fixed += c.Tokens
		}
	}
	msgs, ok := categoryByName(bd.Categories, "Messages")
	if !ok {
		t.Fatalf("category %q missing from the breakdown", "Messages")
	}
	if msgs.Tokens != bd.TotalTokens-fixed {
		t.Errorf("Messages = %d, want the exact residual %d (fixed %d)", msgs.Tokens, bd.TotalTokens-fixed, fixed)
	}
}

// TestMessageBreakdown_CompactSummaryNotUserText verifies that compact
// summary messages (RoleUser + FlagCompactSummary) are NOT classified as
// UserTextTokens — they are a separate category, not real user input.
// Also verifies image blocks go to AttachmentTokens, not UserTextTokens.
func TestMessageBreakdown_CompactSummaryNotUserText(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	e.messages = []types.Message{
		// Compact summary — should NOT count as user text
		{Role: types.RoleUser, Flags: types.FlagCompactSummary, Content: []types.ContentBlock{
			types.NewTextBlock(strings.Repeat("summary content ", 1000)),
		}},
		// Image block — should count as attachment, not user text
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeImage},
		}},
		// Screenshot from Computer tool — RoleUser + FlagMeta, should NOT count as user text
		{Role: types.RoleUser, Flags: types.FlagMeta, Content: []types.ContentBlock{
			types.NewTextBlock(strings.Repeat("Screenshot captured. ", 500)),
			{Type: types.ContentTypeImage},
		}},
		// Real user input
		{Role: types.RoleUser, Content: []types.ContentBlock{
			types.NewTextBlock("hi"),
		}},
	}
	e.ContextTokens = 100_000

	bd := e.ContextBreakdown()
	if bd.MessageBreakdown == nil {
		t.Fatal("MessageBreakdown is nil")
	}
	if bd.MessageBreakdown.UserTextTokens > 10 {
		t.Errorf("UserTextTokens = %d, want <= 10 (compact summary + image should not count as user text)",
			bd.MessageBreakdown.UserTextTokens)
	}
	// FlagMeta messages (tool screenshots) should be classified as tool
	// result tokens, not silently dropped.
	if bd.MessageBreakdown.ToolResultTokens == 0 {
		t.Errorf("ToolResultTokens = 0, want > 0 (FlagMeta image should count as tool result)")
	}
}

// With a MEMORY.md index the system prompt injects the typed-memory prompt,
// not each memory file's contents — the breakdown must estimate what is
// actually injected. The spec registers the memory source at birth, so the
// bucket bills the claimed span, not a disk recompute.
func TestContextBreakdown_MemoryEstimatesActualInjection(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	memDir := t.TempDir()
	// Two real memory files behind the index, each with substantial content.
	const filler = " substantial memory body content "
	for _, name := range []string{"mem_alpha.md", "mem_beta.md"} {
		body := strings.Repeat(filler, 100) // ~3.4 KB each
		if err := os.WriteFile(filepath.Join(memDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	idx := "# Memory\n\n- [Alpha](mem_alpha.md) — hook a\n- [Beta](mem_beta.md) — hook b\n"
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte(idx), 0o644); err != nil {
		t.Fatal(err)
	}
	spec := withMemoryInjectionAtBuild(t, context.BuildSystemPromptSpec(e.workingDir, "", nil, "", memDir))
	e.SetSystemPromptSpec(spec)
	e.ContextTokens = 50_000

	bd := e.ContextBreakdown()

	if len(bd.MemoryFiles) != 1 {
		t.Fatalf("memory file details = %d, want 1 (the typed-memory prompt as one entry); paths: %v",
			len(bd.MemoryFiles), memoryDetailPaths(bd.MemoryFiles))
	}
	if len(spec.Sources) != 1 {
		t.Fatalf("spec sources = %d, want the memory source", len(spec.Sources))
	}
	want := e.EstimateTokensCalibrated(spec.SourceText(spec.Sources[0]))
	if got := bd.MemoryFiles[0].Tokens; got != want {
		t.Errorf("memory entry tokens = %d, want %d (EstimateTokensCalibrated of the injected prompt)", got, want)
	}
	if p := bd.MemoryFiles[0].Path; p != spec.Sources[0].Path {
		t.Errorf("memory entry path = %q, want %q (the spec-registered source path)", p, spec.Sources[0].Path)
	}
	for _, d := range bd.MemoryFiles {
		if strings.Contains(d.Path, "mem_alpha") || strings.Contains(d.Path, "mem_beta") {
			t.Errorf("memory detail lists full file %q — breakdown must not enumerate memory files that are not injected", d.Path)
		}
	}
}

// Mid-session MEMORY.md edits change what a fresh FormatMemoryPrompt returns.
// The breakdown must estimate the section the spec actually carries (Build's
// bytes at prompt-build time), not the recomputed disk state — the spec's
// memory bytes are frozen until the next prompt rebuild.
func TestContextBreakdown_MemoryStripSurvivesDiskEdit(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "1")
	// Isolated home so the {{SYSTEM}}/{{SOUL}} expansion below is
	// deterministic: DefaultBasePrompt fallback, empty soul.
	t.Setenv("HOME", t.TempDir())

	e := newTestEngineForBreakdown(t)
	memDir := t.TempDir()
	idxV1 := "# Memory\n\n" + strings.Repeat("- [Alpha](mem_alpha.md) — hook line a\n", 150)
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte(idxV1), 0o644); err != nil {
		t.Fatal(err)
	}
	memPromptV1 := context.FormatMemoryPrompt(e.workingDir, memDir)
	if memPromptV1 == "" {
		t.Fatal("FormatMemoryPrompt returned empty; typed memory must be enabled")
	}
	b := context.NewBuilder(e.workingDir)
	b.ProjectDir = e.projectDir
	b.MemoryDirOverride = memDir
	spec := withMemoryInjectionAtBuild(t, b.BuildSpec())
	e.SetSystemPromptSpec(spec)
	e.ContextTokens = 50_000

	// The mid-session edit: the index on disk no longer matches what Build
	// wrote into the prompt.
	idxV2 := "# Memory\n\n- [Beta](mem_beta.md) — hook b\n"
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte(idxV2), 0o644); err != nil {
		t.Fatal(err)
	}

	bd := e.ContextBreakdown()

	// The detail bucket mirrors the section the spec actually carries (v1),
	// not the freshly recomputed v2.
	if len(bd.MemoryFiles) != 1 {
		t.Fatalf("memory file details = %d, want 1 (the typed-memory prompt as one entry); paths: %v",
			len(bd.MemoryFiles), memoryDetailPaths(bd.MemoryFiles))
	}
	if got, want := bd.MemoryFiles[0].Tokens, e.EstimateTokensCalibrated(memPromptV1); got != want {
		t.Errorf("memory entry tokens = %d, want %d (the section inside the prompt, not the edited disk state)", got, want)
	}

	// The base estimate must carve v1's span out of the spec's blocks, so the
	// scaled pie matches the pie derived from v1 inputs (template base +
	// platform info + v1 memory) — not the double-counted v2 form. The carve
	// keeps the memory block's leading separator: this fixture's memory block
	// is last, so the carved prompt is the raw one shortened by exactly
	// memPromptV1's bytes.
	raw := spec.Text
	wantText := raw[:len(raw)-len(memPromptV1)]
	wantText = strings.Replace(wantText, "{{SYSTEM}}", context.DefaultBasePrompt(), 1)
	wantText = strings.Replace(wantText, "{{SOUL}}", defaultSoulWrappedForTest(), 1)
	wantText = strings.Replace(wantText, "{{MODEL}}", "claude-test", 1)
	wantText = strings.Replace(wantText, "{{MODALITIES}}", "text", 1)
	wantBase := e.EstimateTokensCalibrated(wantText)
	wantScaled := assignResidual(componentEstimates{
		SystemPromptBase: wantBase,
		MemoryFiles:      e.EstimateTokensCalibrated(memPromptV1),
	}, 50_000)
	for _, name := range []string{"System prompt", "Memory files"} {
		got, ok := categoryByName(bd.Categories, name)
		if !ok {
			t.Errorf("category %q missing from the breakdown", name)
			continue
		}
		if got.Tokens != wantScaled[name] {
			t.Errorf("scaled %s = %d, want %d (carve must hit the section the spec carries)", name, got.Tokens, wantScaled[name])
		}
	}
}

func memoryDetailPaths(ds []MemoryFileDetail) []string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = d.Path
	}
	return out
}

// withMemoryInjectionAtBuild installs one fresh memory read into a canonical
// spec — the fixture-side snapshot semantics: the spec carries the bytes read
// at construction time, immune to later disk edits (shared by the breakdown
// and sections test files).
func withMemoryInjectionAtBuild(t *testing.T, spec *context.SystemPrompt) *context.SystemPrompt {
	t.Helper()
	inj, ok := context.ReadMemoryInjection(context.MemoryDirFor(spec, ""))
	if !ok {
		t.Fatalf("ReadMemoryInjection(%q) returned false; typed memory must be enabled", context.MemoryDirFor(spec, ""))
	}
	return spec.WithMemoryBlock(inj)
}

// TestContextBreakdown_FixedComponentsKeepOwnEstimates is the red→green
// anchor for residual estimation: the fixed components keep their own
// estimates at any TotalTokens, with the residual landing in Messages — the
// old proportional scaling moved every category with the total.
func TestContextBreakdown_FixedComponentsKeepOwnEstimates(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "1")
	// Isolated home so the {{SYSTEM}}/{{SOUL}} expansion below is
	// deterministic: DefaultBasePrompt fallback, empty soul.
	t.Setenv("HOME", t.TempDir())

	dir := t.TempDir()
	memDir := t.TempDir()
	idx := "# Memory\n\n" + strings.Repeat("- [Note](mem_n.md) — hook n\n", 150)
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte(idx), 0o644); err != nil {
		t.Fatal(err)
	}
	memPrompt := context.FormatMemoryPrompt(dir, memDir)
	if memPrompt == "" {
		t.Fatal("FormatMemoryPrompt returned empty; typed memory must be enabled")
	}
	listing := strings.Repeat("- skill-kkk — does a distinct thing\n", 200)
	b := context.NewBuilder(dir)
	b.ProjectDir = t.TempDir()
	b.MemoryDirOverride = memDir
	b.SkillListing = listing
	spec := withMemoryInjectionAtBuild(t, b.BuildSpec())

	// The fixed components' own estimates: base with the memory span carved
	// out and the request stubs expanded, plus the memory prompt itself.
	raw := spec.Text
	wantText := strings.Replace(raw, memPrompt, "", 1)
	wantText = strings.Replace(wantText, "{{SYSTEM}}", context.DefaultBasePrompt(), 1)
	wantText = strings.Replace(wantText, "{{SOUL}}", defaultSoulWrappedForTest(), 1)
	wantText = strings.Replace(wantText, "{{MODEL}}", "claude-test", 1)
	wantText = strings.Replace(wantText, "{{MODALITIES}}", "text", 1)

	for _, tc := range []struct {
		name  string
		total int
	}{
		{"small total barely above the fixed sum", 0},
		{"large total far above the fixed sum", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEngineForBreakdown(t)
			// Same spec/estimator pair across the runs: the fixed estimates
			// are a pure function of the prompt bytes, computed once here.
			wantBase := e.EstimateTokensCalibrated(wantText)
			wantMem := e.EstimateTokensCalibrated(memPrompt)
			if tc.total == 0 {
				tc.total = wantBase + wantMem
				if tc.name == "small total barely above the fixed sum" {
					tc.total += tc.total / 10
				} else {
					tc.total *= 20
				}
			}
			e.SetSystemPromptSpec(spec)
			e.SetSkillListing(listing)
			e.ContextTokens = tc.total

			bd := e.ContextBreakdown()
			sys, ok := categoryByName(bd.Categories, "System prompt")
			if !ok {
				t.Fatalf("category %q missing from the breakdown", "System prompt")
			}
			if sys.Tokens != wantBase {
				t.Errorf("%s: scaled System prompt = %d, want the own estimate %d (fixed components must not shrink or grow with the total)", tc.name, sys.Tokens, wantBase)
			}
			mem, ok := categoryByName(bd.Categories, "Memory files")
			if !ok {
				t.Fatalf("category %q missing from the breakdown", "Memory files")
			}
			if mem.Tokens != wantMem {
				t.Errorf("%s: scaled Memory files = %d, want the own estimate %d (fixed components must not shrink or grow with the total)", tc.name, mem.Tokens, wantMem)
			}
		})
	}
}

// Messages is the exact residual: total minus the four fixed categories,
// with real components in play (memory injection + tools + messages).
func TestContextBreakdown_MessagesIsExactResidual(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "1")
	t.Setenv("HOME", t.TempDir())
	e := newTestEngineForBreakdown(t)
	memDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte("# Memory\n\n- [A](a.md) — hook a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.SetSystemPromptSpec(withMemoryInjectionAtBuild(t, context.BuildSystemPromptSpec(e.workingDir, e.projectDir, nil, "", memDir)))
	e.tools["Bash"] = &stubTool{name: "Bash", prompt: "Run a shell command."}
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "Hello world"},
		}},
	}
	const total = 50_000
	e.ContextTokens = total

	bd := e.ContextBreakdown()
	fixed := 0
	for _, c := range bd.Categories {
		if !c.IsFree && !c.IsReserved && c.Name != "Messages" {
			fixed += c.Tokens
		}
	}
	msgs, ok := categoryByName(bd.Categories, "Messages")
	if !ok {
		t.Fatalf("category %q missing from the breakdown", "Messages")
	}
	if msgs.Tokens != total-fixed {
		t.Errorf("Messages = %d, want the exact residual %d (fixed sum %d)", msgs.Tokens, total-fixed, fixed)
	}
	if fixed == 0 {
		t.Fatal("fixed components are all zero — the residual assertion is vacuous")
	}
}

// Negative residual: the fixed estimates exceed TotalTokens (a huge skill
// listing with a tiny reported total). Messages clamps to zero, nothing
// panics, and the grid keeps a legal 5x20 shape — the overage is displayed
// honestly rather than smeared back.
func TestContextBreakdown_NegativeResidualClampsMessagesToZero(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "1")
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	idx := "# Memory\n\n" + strings.Repeat("- [Note](mem_n.md) — hook n\n", 150)
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte(idx), 0o644); err != nil {
		t.Fatal(err)
	}
	listing := strings.Repeat("- skill-kkk — does a distinct thing\n", 200)
	b := context.NewBuilder(dir)
	b.ProjectDir = t.TempDir()
	b.MemoryDirOverride = memDir
	b.SkillListing = listing
	spec := withMemoryInjectionAtBuild(t, b.BuildSpec())

	e := newTestEngineForBreakdown(t)
	e.SetSystemPromptSpec(spec)
	e.SetSkillListing(listing)
	// A total far below the fixed estimates: the residual goes negative.
	e.ContextTokens = 1_000

	bd := e.ContextBreakdown()

	// The zero-token emission rule drops a clamped-to-zero Messages category
	// (same rule that drops any zero-token content slice); if it is emitted,
	// it must be zero — never negative.
	msgs, ok := categoryByName(bd.Categories, "Messages")
	if ok && msgs.Tokens != 0 {
		t.Errorf("Messages = %d, want 0 (negative residual must clamp)", msgs.Tokens)
	}
	if len(bd.GridRows) != GridHeight {
		t.Fatalf("GridRows = %d, want %d even with a clamped residual", len(bd.GridRows), GridHeight)
	}
	for i, row := range bd.GridRows {
		if len(row) != GridWidth {
			t.Fatalf("row %d width = %d, want %d", i, len(row), GridWidth)
		}
		for j, sq := range row {
			if sq.Tokens < 0 || sq.SquareFullness < 0 {
				t.Errorf("square (%d,%d) carries negative math: tokens=%d fullness=%f", i, j, sq.Tokens, sq.SquareFullness)
			}
		}
	}
	// The overage is reported honestly: the fixed categories keep their own
	// estimates, so their sum exceeds TotalTokens instead of being smeared
	// back down to fit it.
	contentSum := 0
	for _, c := range bd.Categories {
		if !c.IsFree && !c.IsReserved {
			contentSum += c.Tokens
		}
	}
	if contentSum <= bd.TotalTokens {
		t.Errorf("content categories sum to %d, want > TotalTokens %d — the fixed buckets must keep their estimates and let the sum report the overage", contentSum, bd.TotalTokens)
	}
}

// The dream engine sets a static, hand-written system prompt
// (start.go: SetSystemPrompt(dream.SystemPrompt)) and wires no refresher.
// A hand-set prompt carries no Build-authored memory section, so the
// breakdown must not fabricate one from disk: no "Memory files" category,
// no memory sections, no memory file details — the prompt's bytes bill
// entirely to "System prompt".
func TestContextBreakdown_HandPromptNoMemoryAttribution(t *testing.T) {
	// Memory left at its default-ON state with real content on disk: exactly
	// the dream scene the disk fallback fabricated a bucket from.
	e := newTestEngineForBreakdown(t)
	memDir := long.GetMemoryPath(e.workingDir)
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatalf("mkdir memory dir: %v", err)
	}
	idx := "# Memory\n\n- [Dream](dream.md) — consolidated overnight\n"
	if err := os.WriteFile(filepath.Join(memDir, long.EntrypointName), []byte(idx), 0o644); err != nil {
		t.Fatalf("create MEMORY.md: %v", err)
	}
	const handPrompt = "static dream-style prompt body"
	e.SetSystemPrompt(handPrompt)
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("hello world")}},
	}

	// Identity scaling: with only prompt + messages nonzero and ContextTokens
	// set to their estimate sum, every category must map 1:1 to its estimate.
	wantBase := e.EstimateTokensCalibrated(handPrompt)
	wantMessages := int(math.Ceil(float64(e.EstimateTokensCalibrated("hello world")) * 4.0 / 3.0))
	e.ContextTokens = wantBase + wantMessages

	bd := e.ContextBreakdown()

	if _, ok := categoryByName(bd.Categories, "Memory files"); ok {
		t.Error(`"Memory files" category emitted for a hand-set prompt — no memory bytes exist to attribute`)
	}
	if bd.MemorySections != nil {
		t.Errorf("MemorySections = %v, want nil (no memory source to claim)", sectionIDs(bd.MemorySections))
	}
	if len(bd.MemoryFiles) != 0 {
		t.Errorf("MemoryFiles = %v, want none (the prompt carries no memory bytes)", memoryDetailPaths(bd.MemoryFiles))
	}
	sys, ok := categoryByName(bd.Categories, "System prompt")
	if !ok {
		t.Fatal(`"System prompt" category missing`)
	}
	if sys.Tokens != wantBase {
		t.Errorf(`"System prompt" = %d, want %d (the full hand-set prompt; a fabricated memory share leaves the category short under identity scaling)`,
			sys.Tokens, wantBase)
	}
}

// ---------------------------------------------------------------------------
// Batch-B mutation sweep helpers.
// ---------------------------------------------------------------------------

// rleGrid flattens a grid into run-length-encoded cells so a whole 100-square
// grid can be asserted with one slice comparison. GridSquare is comparable, so
// a run continues only while every field (color, fullness, filled, name) is
// identical — the encoding therefore pins all four fields of every square.
func rleGrid(rows [][]GridSquare) []string {
	var out []string
	var cur GridSquare
	have := false
	n := 0
	flush := func() {
		if have {
			out = append(out, fmt.Sprintf("%s|%s|f%v|fill%v|%d", cur.CategoryName, cur.Color, cur.SquareFullness, cur.IsFilled, n))
		}
	}
	for _, row := range rows {
		for _, sq := range row {
			if have && sq == cur {
				n++
				continue
			}
			flush()
			cur, n, have = sq, 1, true
		}
	}
	flush()
	return append([]string{fmt.Sprintf("rows=%d", len(rows))}, out...)
}

// namedDisabledTool is an enabled-looking tool that reports IsEnabled false; its
// token estimate is non-zero so skipping it changes any total.
type namedDisabledTool struct{ name string }

func (t namedDisabledTool) Name() string                 { return t.name }
func (t namedDisabledTool) Aliases() []string            { return nil }
func (t namedDisabledTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (t namedDisabledTool) Description(json.RawMessage) (string, error) {
	return t.name + " disabled tool description", nil
}
func (t namedDisabledTool) IsEnabled() bool                           { return false }
func (t namedDisabledTool) Prompt() string                            { return t.name + " prompt text here" }
func (t namedDisabledTool) InterruptBehavior() tool.InterruptBehavior { return tool.InterruptCancel }
func (t namedDisabledTool) MaxResultSize() int                        { return 0 }
func (t namedDisabledTool) RenderResult(any) string                   { return "" }
func (t namedDisabledTool) Call(stdctx.Context, json.RawMessage, *tool.ToolUseContext) (*tool.ToolResult, error) {
	return nil, nil
}
func (t namedDisabledTool) CheckPermissions(json.RawMessage, *tool.ToolUseContext) types.PermissionResult {
	return types.PermissionAllowDecision{}
}
func (t namedDisabledTool) IsReadOnly(json.RawMessage) bool        { return false }
func (t namedDisabledTool) IsDestructive(json.RawMessage) bool     { return false }
func (t namedDisabledTool) IsConcurrencySafe(json.RawMessage) bool { return false }

func categoryByName(cats []ContextCategory, name string) (ContextCategory, bool) {
	for _, c := range cats {
		if c.Name == name {
			return c, true
		}
	}
	return ContextCategory{}, false
}

// ---------------------------------------------------------------------------
// Grid constants
// ---------------------------------------------------------------------------

func TestGridConstants(t *testing.T) {
	t.Parallel()
	if GridWidth != 20 {
		t.Errorf("GridWidth = %d, want 20", GridWidth)
	}
	if GridHeight != 5 {
		t.Errorf("GridHeight = %d, want 5", GridHeight)
	}
	// TotalSquares ignores its argument: the grid is always 20×5.
	if got := TotalSquares(0); got != 100 {
		t.Errorf("TotalSquares(0) = %d, want 100", got)
	}
	if got := TotalSquares(200_000); got != 100 {
		t.Errorf("TotalSquares(200000) = %d, want 100", got)
	}
}

// ---------------------------------------------------------------------------
// BuildGrid — one fixture per allocation path, asserted cell by cell.
// ---------------------------------------------------------------------------

func TestBuildGrid_Proportional(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Alpha", Tokens: 40_000, Color: "1"},
		{Name: "Beta", Tokens: 20_000, Color: "2"},
		{Name: "Free space", Tokens: 126_000, Color: ColorFree, IsFree: true},
		{Name: "Autocompact buffer", Tokens: 14_000, Color: ColorReserved, IsReserved: true},
	}
	// perSquare = 200000/100 = 2000 → reserved 7, Alpha 20, Beta 10, free 63.
	want := []string{
		"rows=5",
		"Alpha|1|f0.05|fillfalse|20",
		"Beta|2|f0.1|fillfalse|10",
		"Free space|" + ColorFree + "|f0|fillfalse|63",
		"Autocompact buffer|" + ColorReserved + "|f1|filltrue|7",
	}
	if got := rleGrid(BuildGrid(cats, 200_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_FreeFirst(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Free space", Tokens: 130_000, Color: ColorFree, IsFree: true},
		{Name: "Alpha", Tokens: 40_000, Color: "1"},
		{Name: "Beta", Tokens: 20_000, Color: "2"},
		{Name: "Autocompact buffer", Tokens: 10_000, Color: ColorReserved, IsReserved: true},
	}
	// The free category sits at index 0: phase 2 must skip it (freeIdx == 0
	// must still be treated as "found"), and phase 3 must give it the
	// remainder (65), not the 65 squares phase 2 would have assigned it.
	want := []string{
		"rows=5",
		"Free space|" + ColorFree + "|f0|fillfalse|65",
		"Alpha|1|f0.05|fillfalse|20",
		"Beta|2|f0.1|fillfalse|10",
		"Autocompact buffer|" + ColorReserved + "|f1|filltrue|5",
	}
	if got := rleGrid(BuildGrid(cats, 200_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_MinimumReservedSquare(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Alpha", Tokens: 89_900, Color: "1"},
		{Name: "Free space", Tokens: 10_000, Color: ColorFree, IsFree: true},
		{Name: "Autocompact buffer", Tokens: 100, Color: ColorReserved, IsReserved: true},
	}
	// perSquare = 1000 → reserved rounds to 0 squares but must keep one.
	want := []string{
		"rows=5",
		"Alpha|1|f0.011123470522803113|fillfalse|90",
		"Free space|" + ColorFree + "|f0|fillfalse|9",
		"Autocompact buffer|" + ColorReserved + "|f1|filltrue|1",
	}
	if got := rleGrid(BuildGrid(cats, 100_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_ZeroTokenReservedGetsNone(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Alpha", Tokens: 40_000, Color: "1"},
		{Name: "Beta", Tokens: 20_000, Color: "2"},
		{Name: "Free space", Tokens: 126_000, Color: ColorFree, IsFree: true},
		{Name: "Autocompact buffer", Tokens: 14_000, Color: ColorReserved, IsReserved: true},
		{Name: "Autocompact buffer 2", Tokens: 0, Color: "161", IsReserved: true},
	}
	// A reserved category with zero tokens must get zero squares — the
	// "never drop a category" bump is gated on Tokens > 0.
	want := []string{
		"rows=5",
		"Alpha|1|f0.05|fillfalse|20",
		"Beta|2|f0.1|fillfalse|10",
		"Free space|" + ColorFree + "|f0|fillfalse|63",
		"Autocompact buffer|" + ColorReserved + "|f1|filltrue|7",
	}
	if got := rleGrid(BuildGrid(cats, 200_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_TwoReserved(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Alpha", Tokens: 40_000, Color: "1"},
		{Name: "Free space", Tokens: 120_000, Color: ColorFree, IsFree: true},
		{Name: "Autocompact buffer", Tokens: 14_000, Color: ColorReserved, IsReserved: true},
		{Name: "Autocompact buffer 2", Tokens: 6_000, Color: "161", IsReserved: true},
	}
	// reservedSquares must accumulate across both reserved categories (7+3=10),
	// otherwise the free remainder is wrong.
	want := []string{
		"rows=5",
		"Alpha|1|f0.045|fillfalse|22",
		"Free space|" + ColorFree + "|f0|fillfalse|67",
		"Autocompact buffer|" + ColorReserved + "|f1|filltrue|8",
		"Autocompact buffer 2|161|f1|filltrue|3",
	}
	if got := rleGrid(BuildGrid(cats, 200_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_AllZeroTokens(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Alpha", Tokens: 0, Color: "1"},
		{Name: "Free space", Tokens: 0, Color: ColorFree, IsFree: true},
		{Name: "Autocompact buffer", Tokens: 0, Color: ColorReserved, IsReserved: true},
	}
	// perSquare == 0 → no content or reserved squares; free absorbs all 100.
	want := []string{"rows=5", "Free space|" + ColorFree + "|f0|fillfalse|100"}
	if got := rleGrid(BuildGrid(cats, 1_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_NoSquaresNoRows(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Alpha", Tokens: 0, Color: "1"},
		{Name: "Autocompact buffer", Tokens: 0, Color: ColorReserved, IsReserved: true},
	}
	// No squares at all and no free category to absorb the remainder: the row
	// loop breaks on the first row (start 0 >= len 0), so there are no rows.
	if got := rleGrid(BuildGrid(cats, 1_000)); !slices.Equal(got, []string{"rows=0"}) {
		t.Errorf("grid = %v, want [rows=0]", got)
	}
}

func TestBuildGrid_SmallWindowReservedOnly(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Autocompact buffer", Tokens: 50, Color: ColorReserved, IsReserved: true},
	}
	// perSquare = 0.5: the reserved phase must still run (perSquare > 0, not
	// perSquare > 1) and hand the whole grid to the buffer.
	want := []string{"rows=5", "Autocompact buffer|" + ColorReserved + "|f1|filltrue|100"}
	if got := rleGrid(BuildGrid(cats, 5_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_OverflowScaled(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Alpha", Tokens: 1_000, Color: "1"},
		{Name: "Beta", Tokens: 1, Color: "2"},
		{Name: "Gamma", Tokens: 1, Color: "3"},
		{Name: "Delta", Tokens: 1, Color: "4"},
		{Name: "Free space", Tokens: 0, Color: ColorFree, IsFree: true},
	}
	// perSquare = 10.03 → Alpha 100 + three bumped tiny categories = 103 >
	// contentCap 100 → the rescale pass brings Alpha down to 97.
	want := []string{
		"rows=5",
		"Alpha|1|f0.010029999999999999|fillfalse|97",
		"Beta|2|f1|filltrue|1",
		"Gamma|3|f1|filltrue|1",
		"Delta|4|f1|filltrue|1",
	}
	if got := rleGrid(BuildGrid(cats, 1_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_OverflowWithFree(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Alpha", Tokens: 1_000, Color: "1"},
		{Name: "Beta", Tokens: 1, Color: "2"},
		{Name: "Gamma", Tokens: 1, Color: "3"},
		{Name: "Eps", Tokens: 1, Color: "4"},
		{Name: "Free space", Tokens: 500, Color: ColorFree, IsFree: true},
	}
	// allTokens 1503 → perSquare 15.03 → Alpha 67 + three bumped = 70 ≤
	// contentCap 100, so free keeps the 30-square remainder.
	want := []string{
		"rows=5",
		"Alpha|1|f0.01503|fillfalse|67",
		"Beta|2|f1|filltrue|1",
		"Gamma|3|f1|filltrue|1",
		"Eps|4|f1|filltrue|1",
		"Free space|" + ColorFree + "|f0|fillfalse|30",
	}
	if got := rleGrid(BuildGrid(cats, 1_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_ZeroTokenContentInOverflow(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Alpha", Tokens: 1_000, Color: "1"},
		{Name: "Beta", Tokens: 1, Color: "2"},
		{Name: "Gamma", Tokens: 1, Color: "3"},
		{Name: "Delta", Tokens: 1, Color: "4"},
		{Name: "Zero", Tokens: 0, Color: "5"},
		{Name: "Free space", Tokens: 0, Color: ColorFree, IsFree: true},
	}
	// The rescale pass must not hand a square to a zero-token category: the
	// floor is 0 and the "never drop" bump is gated on Tokens > 0.
	want := []string{
		"rows=5",
		"Alpha|1|f0.010029999999999999|fillfalse|97",
		"Beta|2|f1|filltrue|1",
		"Gamma|3|f1|filltrue|1",
		"Delta|4|f1|filltrue|1",
	}
	if got := rleGrid(BuildGrid(cats, 1_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_TinyCategoriesKeepSquares(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{{Name: "Alpha", Tokens: 1_000, Color: "1"}}
	for i := range 60 {
		cats = append(cats, ContextCategory{Name: fmt.Sprintf("T%02d", i), Tokens: 1, Color: "9"})
	}
	cats = append(cats,
		ContextCategory{Name: "Autocompact buffer", Tokens: 1_590, Color: ColorReserved, IsReserved: true},
		ContextCategory{Name: "Free space", Tokens: 0, Color: ColorFree, IsFree: true},
	)
	rows := BuildGrid(cats, 1_000)
	// The rescale pass scales every assignment below 0.5 for the tiny
	// categories; each must still keep exactly one square.
	counts := map[string]int{}
	for _, row := range rows {
		for _, sq := range row {
			counts[sq.CategoryName]++
		}
	}
	for i := range 60 {
		name := fmt.Sprintf("T%02d", i)
		if counts[name] != 1 {
			t.Errorf("%s squares = %d, want 1", name, counts[name])
		}
	}
	if counts["Alpha"] != 16 {
		t.Errorf("Alpha squares = %d, want 16", counts["Alpha"])
	}
	if counts["Free space"] != 0 {
		t.Errorf("Free space squares = %d, want 0", counts["Free space"])
	}
	if counts["Autocompact buffer"] != 24 {
		t.Errorf("Autocompact buffer squares = %d, want 24", counts["Autocompact buffer"])
	}
}

func TestBuildGrid_PartialRowPadded(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Alpha", Tokens: 1, Color: "1"},
		{Name: "Beta", Tokens: 1, Color: "2"},
		{Name: "Gamma", Tokens: 1, Color: "3"},
	}
	// 99 squares (33 each) with no free category: the last row holds 19 real
	// squares plus one padded free square.
	want := []string{
		"rows=5",
		"Alpha|1|f0.03|fillfalse|33",
		"Beta|2|f0.03|fillfalse|33",
		"Gamma|3|f0.03|fillfalse|33",
		"Free space|" + ColorFree + "|f0|fillfalse|1",
	}
	if got := rleGrid(BuildGrid(cats, 100)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_TwoFreeCategories(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Free one", Tokens: 0, Color: "240", IsFree: true},
		{Name: "Free two", Tokens: 0, Color: "241", IsFree: true},
		{Name: "Alpha", Tokens: 1, Color: "1"},
		{Name: "Beta", Tokens: 1, Color: "2"},
		{Name: "Gamma", Tokens: 1, Color: "3"},
	}
	// freeIdx must be the FIRST free category; the leftover square goes to it.
	want := []string{
		"rows=5",
		"Free one|240|f0|fillfalse|1",
		"Alpha|1|f0.03|fillfalse|33",
		"Beta|2|f0.03|fillfalse|33",
		"Gamma|3|f0.03|fillfalse|33",
	}
	if got := rleGrid(BuildGrid(cats, 100)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_FullnessExactlyThreshold(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Alpha", Tokens: 1, Color: "1"},
		{Name: "Beta", Tokens: 69, Color: "2"},
	}
	// perSquare 0.7 → Alpha's ideal is 10/7 squares, so its fullness is
	// exactly 0.7 and the square counts as filled (>=, not >).
	want := []string{
		"rows=5",
		"Alpha|1|f0.7|filltrue|1",
		"Beta|2|f0.010144927536231883|fillfalse|99",
	}
	if got := rleGrid(BuildGrid(cats, 70)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_FullnessCappedToOne(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Alpha", Tokens: 994, Color: "1"},
		{Name: "Beta", Tokens: 6, Color: "2"},
	}
	// Beta's ideal is 0.6 squares → raw fullness 1.666… must be capped to 1.0.
	want := []string{
		"rows=5",
		"Alpha|1|f0.01006036217303823|fillfalse|99",
		"Beta|2|f1|filltrue|1",
	}
	if got := rleGrid(BuildGrid(cats, 1_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

// ---------------------------------------------------------------------------
// buildCategories — full field-by-field snapshot of the emitted pie.
// ---------------------------------------------------------------------------

func categorySig(cats []ContextCategory) []string {
	out := make([]string, 0, len(cats))
	for _, c := range cats {
		out = append(out, fmt.Sprintf("%s|%d|p%.4f|%s|free=%v|res=%v|%s",
			c.Name, c.Tokens, c.Percentage, c.Color, c.IsFree, c.IsReserved, c.ID))
	}
	return out
}

func TestBuildCategories_AllCategories(t *testing.T) {
	t.Parallel()
	scaled := scaledComponents{
		"System prompt":  1_000,
		"Memory files":   600,
		"System tools":   500,
		"MCP tools":      400,
		"Messages":       200,
		"Deferred tools": 100, // never emitted: not part of the scaled map in practice
	}
	got := categorySig(buildCategories(scaled, 1_000, 500, 10_000))
	want := []string{
		"System prompt|1000|p10.0000|" + ColorSystemPrompt + "|free=false|res=false|system_prompt",
		"Memory files|600|p6.0000|" + ColorMemoryFiles + "|free=false|res=false|memory_files",
		"System tools|500|p5.0000|" + ColorSystemTools + "|free=false|res=false|system_tools",
		"MCP tools|400|p4.0000|" + ColorMCPLoaded + "|free=false|res=false|mcp_tools",
		"Deferred tools|100|p1.0000|" + ColorMCPDeferred + "|free=false|res=false|",
		"Messages|200|p2.0000|" + ColorMessages + "|free=false|res=false|messages",
		"Free space|1000|p10.0000|" + ColorFree + "|free=true|res=false|free_space",
		"Autocompact buffer|500|p5.0000|" + ColorReserved + "|free=false|res=true|autocompact_buffer",
	}
	if !slices.Equal(got, want) {
		t.Errorf("categories =\n  %v\nwant\n  %v", got, want)
	}
}

func TestBuildCategories_ZeroTokenCategoriesDropped(t *testing.T) {
	t.Parallel()
	scaled := scaledComponents{
		"System prompt": 0,
		"Messages":      0,
		"Memory files":  7,
	}
	// Free space and the autocompact buffer are emitted even at zero tokens —
	// the drop rule only applies to ordinary (non-free, non-reserved) slices.
	got := categorySig(buildCategories(scaled, 0, 0, 100))
	want := []string{
		"Memory files|7|p7.0000|" + ColorMemoryFiles + "|free=false|res=false|memory_files",
		"Free space|0|p0.0000|" + ColorFree + "|free=true|res=false|free_space",
		"Autocompact buffer|0|p0.0000|" + ColorReserved + "|free=false|res=true|autocompact_buffer",
	}
	if !slices.Equal(got, want) {
		t.Errorf("categories =\n  %v\nwant\n  %v", got, want)
	}
}

// ---------------------------------------------------------------------------
// assignResidual — exact maps via the shared scaledSig.
// ---------------------------------------------------------------------------

func scaledSig(out scaledComponents) []string {
	names := []string{
		"System prompt", "Memory files", "System tools", "Subagents", "MCP tools", "Messages",
	}
	sig := make([]string, 0, len(out)+1)
	for _, n := range names {
		v, ok := out[n]
		if !ok {
			sig = append(sig, n+"=MISSING")
			continue
		}
		sig = append(sig, fmt.Sprintf("%s=%d", n, v))
	}
	if len(out) != len(names) {
		sig = append(sig, fmt.Sprintf("len=%d", len(out)))
	}
	return sig
}

func TestAssignResidual_AllKeysPresent(t *testing.T) {
	t.Parallel()
	out := assignResidual(componentEstimates{}, 1_000)
	if out == nil {
		t.Fatal("assignResidual returned nil")
	}
	got := scaledSig(out)
	want := []string{
		"System prompt=0", "Memory files=0",
		"System tools=0", "Subagents=0", "MCP tools=0", "Messages=1000",
	}
	if !slices.Equal(got, want) {
		t.Errorf("assigned = %v, want %v", got, want)
	}
}

func TestEstimateComponents_Exact(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	est := e.estimateComponents(
		10,
		e.EstimateTokensCalibrated("memory one content")+e.EstimateTokensCalibrated("memory two content"),
		nil, nil, nil,
	)

	if est.SystemPromptBase != 10 {
		t.Errorf("base tokens not copied: %+v", est)
	}
	wantMem := e.EstimateTokensCalibrated("memory one content") + e.EstimateTokensCalibrated("memory two content")
	if est.MemoryFiles != wantMem {
		t.Errorf("MemoryFiles = %d, want %d", est.MemoryFiles, wantMem)
	}
	// Messages lives in the residual (assignResidual), not the estimate —
	// the per-category classification of message bytes is the buildDetails
	// path (TestContextBreakdown_MessageBreakdown covers it).
}

// ---------------------------------------------------------------------------
// estimateSystemPromptSections
// ---------------------------------------------------------------------------

func TestEstimateSystemPromptSections_Exact(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	skillListing := "- alpha: first skill\n- beta: second skill"
	// The skills section rides inside the raw prompt; after the merge it is
	// part of the base, not stripped into its own estimate.
	raw := "You are a test assistant.\n\n## Available Skills\n\n" + skillListing
	spec := context.LiteralSystemPrompt(raw)
	claims := context.ClaimPromptSources(spec.BlockTexts(), spec)
	got := e.estimateSystemPromptSections(spec, claims, "", nil)

	wantBase := e.EstimateTokensCalibrated(raw)
	if got.base != wantBase {
		t.Errorf("base = %d, want %d", got.base, wantBase)
	}
}

// The claimed memory span is carved out of the base exactly once — the
// source's span in its own block. A second copy of the same text living in an
// other block (an agent preamble quoting the memory prompt, say) is real base
// content and must survive.
func TestEstimateSystemPromptSections_CarvesOnlyClaimedSource(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "1")
	// Isolated home so the {{SYSTEM}}/{{SOUL}} expansion below is
	// deterministic: DefaultBasePrompt fallback, empty soul.
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte("# Memory\n\n- [A](a.md) — hook\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	memPrompt := context.FormatMemoryPrompt(dir, memDir)
	if memPrompt == "" {
		t.Fatal("FormatMemoryPrompt returned empty; typed memory must be enabled")
	}

	b := context.NewBuilder(dir)
	b.MemoryDirOverride = memDir
	skillListing := "- alpha — runs checks\n- beta — files results"
	b.SkillListing = skillListing
	inj, ok := context.ReadMemoryInjection(memDir)
	if !ok {
		t.Fatal("ReadMemoryInjection returned false; typed memory must be enabled")
	}
	spec := b.BuildSpec().WithMemoryBlock(inj)
	tail := "\n\n# Agent preamble\n\n" + b.RuntimeInfo() + "\n\n" + memPrompt +
		"\n\n## Available Skills\n\n" + skillListing
	// The spec shape a Builder never produces (an other block quoting the
	// memory text); assembled from exported fields so the claim's
	// carve-exactly-once rule is testable against real Build bytes. The
	// third source carries a malformed span — the carve must skip it, not
	// panic on it.
	newTexts := append(spec.BlockTexts(), tail)
	sp := &context.SystemPrompt{
		Blocks: append(slices.Clone(spec.Blocks), context.PromptBlock{Kind: context.BlockOther, Text: tail}),
		Sources: append(slices.Clone(spec.Sources), context.PromptSource{
			ID: "malformed", Kind: context.BlockOther, Block: 3, Start: 5, End: 2,
		}),
		Text: strings.Join(newTexts, ""),
	}

	claims := context.ClaimPromptSources(sp.BlockTexts(), sp)
	got := (&Engine{}).estimateSystemPromptSections(sp, claims, "claude-test", nil)

	// The carve removes only the source span; the memory block's leading
	// separator (2 bytes) stays in the base. The tail's copy survives. Stub
	// expansion replaces first occurrences only, so Build's RuntimeInfo gets
	// model/modalities expanded while the tail's copy keeps the literal
	// stubs.
	raw := sp.Text
	wantText := strings.Replace(raw, memPrompt, "", 1)
	wantText = strings.Replace(wantText, "{{SYSTEM}}", context.DefaultBasePrompt(), 1)
	wantText = strings.Replace(wantText, "{{SOUL}}", defaultSoulWrappedForTest(), 1)
	wantText = strings.Replace(wantText, "{{MODEL}}", "claude-test", 1)
	wantText = strings.Replace(wantText, "{{MODALITIES}}", "text", 1)
	wantBase := (&Engine{}).EstimateTokensCalibrated(wantText)
	if got.base != wantBase {
		t.Errorf("base = %d, want %d (source span carved once, separator retained, tail copy kept)",
			got.base, wantBase)
	}
}

// The carve shares the read side's clamp spelling (ClampSpan): a partially
// out-of-range span carves exactly the bytes the memory bucket bills via
// SourceText, and only a span left empty or inverted by the clamp is skipped.
// Each malformed shape is fed alone, and the surviving bytes are pinned
// through the token estimate (the estimator distinguishes every length used
// here).
func TestEstimateSystemPromptSections_CarveGuardBoundaries(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	e := &Engine{}
	const text = "0123456789"

	cases := []struct {
		name string
		src  context.PromptSource
		want string
	}{
		{"start zero carves", context.PromptSource{Block: 0, Start: 0, End: 4}, "456789"},
		{"end at block length carves the tail", context.PromptSource{Block: 0, Start: 2, End: 10}, "01"},
		{"negative start clamps to zero", context.PromptSource{Block: 0, Start: -3, End: 4}, "456789"},
		// -1 is the off-by-one boundary of the clamp's lower bound: a
		// decrementer mutant (max(x, -1)) leaves start at -1 and panics on
		// text[:start] here.
		{"start minus one clamps to zero", context.PromptSource{Block: 0, Start: -1, End: 4}, "456789"},
		{"end past length clamps to the tail", context.PromptSource{Block: 0, Start: 2, End: 11}, "01"},
		{"inverted span alone is skipped", context.PromptSource{Block: 0, Start: 5, End: 2}, text},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := &context.SystemPrompt{
				Blocks: []context.PromptBlock{{Kind: context.BlockOther, Text: text}},
				Text:   text,
			}
			claims := context.PromptSourceClaims{ByBlock: map[int][]context.PromptSource{0: {tc.src}}}
			got := e.estimateSystemPromptSections(spec, claims, "", nil)
			if want := e.EstimateTokensCalibrated(tc.want); got.base != want {
				t.Errorf("base = %d, want %d (surviving bytes %q)", got.base, want, tc.want)
			}
		})
	}
}

func TestEstimateSystemPromptSections_EmptyRawReturnsZero(t *testing.T) {
	t.Parallel()
	got := (&Engine{}).estimateSystemPromptSections(nil, context.PromptSourceClaims{}, "", nil)
	if got != (sysPromptSections{}) {
		t.Errorf("sections = %+v, want the zero value for a nil spec", got)
	}
}

// The request path (engine.go callLLM) hot-expands {{SYSTEM}}/{{SOUL}}/
// {{MODEL}} before the prompt reaches the API. Estimating the stub form
// leaves the real SYSTEM/SOUL tokens invisible to every category, which
// proportional scaling then smears across the board. Isolated home with no
// SYSTEM.md/SOUL.md pins the DefaultBasePrompt/DefaultSoulPrompt fallback
// branches of the expansion.
func TestEstimateSystemPromptSections_ExpandsRequestStubs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	e := &Engine{}

	raw := "You are {{MODEL}}. {{SYSTEM}}\n\n{{SOUL}}"
	spec := context.LiteralSystemPrompt(raw)
	claims := context.ClaimPromptSources(spec.BlockTexts(), spec)
	got := e.estimateSystemPromptSections(spec, claims, "claude-test", nil)

	soulWrapped := "\n\n---\n\nEmbody the persona and tone defined below. Follow its guidance unless higher-priority instructions override it.\n\n" + context.DefaultSoulPrompt()
	// The raw's own "{{SYSTEM}}\n\n{{SOUL}}" separator is real wire content:
	// the expansion replaces stubs in place, so it survives alongside the
	// wrapper's leading newlines.
	wantText := "You are claude-test. " + context.DefaultBasePrompt() + "\n\n" + soulWrapped
	wantBase := e.EstimateTokensCalibrated(wantText)
	if got.base != wantBase {
		t.Errorf("base = %d, want %d (stub form estimates at %d — the default base+soul were invisible)",
			got.base, wantBase, e.EstimateTokensCalibrated(raw))
	}
}

// SYSTEM.md and SOUL.md present in the isolated home: {{SYSTEM}} expands to
// the file's contents (not the default fallback), {{SOUL}} gets the request
// path's persona wrapper header verbatim.
func TestEstimateSystemPromptSections_ExpandsSystemAndSoulFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	gbotDir := filepath.Join(home, ".gbot")
	if err := os.MkdirAll(gbotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	systemMd := strings.Repeat("custom system rule\n", 200)
	if err := os.WriteFile(filepath.Join(gbotDir, "SYSTEM.md"), []byte(systemMd), 0o644); err != nil {
		t.Fatal(err)
	}
	soulMd := "Speak with pirate flair."
	if err := os.WriteFile(filepath.Join(gbotDir, "SOUL.md"), []byte(soulMd), 0o644); err != nil {
		t.Fatal(err)
	}

	e := &Engine{}
	spec := context.LiteralSystemPrompt("{{SYSTEM}}\n\n{{SOUL}}")
	claims := context.ClaimPromptSources(spec.BlockTexts(), spec)
	got := e.estimateSystemPromptSections(spec, claims, "claude-test", nil)

	// Mirror the raw's "{{SYSTEM}}\n\n{{SOUL}}" separator: stub replacement
	// is in-place, so the joiner survives next to the wrapper's newlines.
	wantText := strings.TrimSpace(systemMd) +
		"\n\n" +
		"\n\n---\n\nEmbody the persona and tone defined below. Follow its guidance unless higher-priority instructions override it.\n\n" +
		strings.TrimSpace(soulMd)
	wantBase := e.EstimateTokensCalibrated(wantText)
	if got.base != wantBase {
		t.Errorf("base = %d, want %d (SYSTEM.md contents + SOUL persona wrapper must be counted)", got.base, wantBase)
	}
}

// Only the FIRST occurrence of each stub is expanded — the request path
// replaces with count 1 (the request-path tests pin exactly-once there), so
// a second occurrence is literal base content and must survive.
func TestEstimateSystemPromptSections_ReplacesOnlyFirstStubOccurrence(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	e := &Engine{}

	raw := "A {{MODEL}} B {{SYSTEM}} C {{SOUL}} D {{MODEL}} E {{SYSTEM}} F {{SOUL}}"
	spec := context.LiteralSystemPrompt(raw)
	claims := context.ClaimPromptSources(spec.BlockTexts(), spec)
	got := e.estimateSystemPromptSections(spec, claims, "claude-test", nil)

	wantText := "A claude-test B " + context.DefaultBasePrompt() + " C " + defaultSoulWrappedForTest() + " D {{MODEL}} E {{SYSTEM}} F {{SOUL}}"
	wantBase := e.EstimateTokensCalibrated(wantText)
	if got.base != wantBase {
		t.Errorf("base = %d, want %d (exactly one occurrence of each stub expanded)", got.base, wantBase)
	}
}

// {{MODALITIES}} expands with the engine's modality list joined by "+" —
// the request path's exact spelling (callLLM) — and only its first
// occurrence; an empty list defaults to ["text"], again matching the
// request path.
func TestEstimateSystemPromptSections_ExpandsModalitiesStub(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	e := &Engine{}

	raw := "A {{MODALITIES}} B {{MODALITIES}}"
	spec := context.LiteralSystemPrompt(raw)
	claims := context.ClaimPromptSources(spec.BlockTexts(), spec)
	got := e.estimateSystemPromptSections(spec, claims, "claude-test", []string{"text", "image"})
	wantBase := e.EstimateTokensCalibrated("A text+image B {{MODALITIES}}")
	if got.base != wantBase {
		t.Errorf("base = %d, want %d (first {{MODALITIES}} expanded, second literal)", got.base, wantBase)
	}

	mod := context.LiteralSystemPrompt("M={{MODALITIES}}")
	claims = context.ClaimPromptSources(mod.BlockTexts(), mod)
	got = e.estimateSystemPromptSections(mod, claims, "claude-test", nil)
	wantBase = e.EstimateTokensCalibrated("M=text")
	if got.base != wantBase {
		t.Errorf("base = %d, want %d (nil modalities default to text)", got.base, wantBase)
	}
}

// ---------------------------------------------------------------------------
// estimateSystemTools — skip rules must skip, not stop.
// ---------------------------------------------------------------------------

func TestEstimateSystemTools_SkipsDoNotStopTheLoop(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	tools := contextToolSet()
	ts := newToolSearchState() // nothing discovered → the deferred tools are skipped
	got := e.estimateSystemTools(tools, ts, nil)
	want := 0
	for _, n := range enabledToolNames {
		want += e.estimateSingleTool(tools[n])
	}
	want += e.estimateSingleTool(tools["Agent"])
	if got != want {
		t.Errorf("estimateSystemTools = %d, want %d (enabled built-ins incl. the Agent tool's full entry)", got, want)
	}
}

func TestEstimateSystemTools_DiscoveredDeferredCounts(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	tools := map[string]tool.Tool{
		"Bash":       &testTool{name: "Bash"},
		"ToolSearch": deferredStubTool("ToolSearch"),
	}
	ts := newToolSearchState()
	ts.DiscoverTools([]string{"ToolSearch"})
	got := e.estimateSystemTools(tools, ts, nil)
	want := e.estimateSingleTool(tools["Bash"]) + e.estimateSingleTool(tools["ToolSearch"])
	if got != want {
		t.Errorf("estimateSystemTools = %d, want %d", got, want)
	}
}

// The Agent tool's System-tools share is its full request entry — name +
// Prompt() + schema — exactly like every other built-in. A stub whose
// Prompt() embeds line-shaped text is billed verbatim: the per-agent lines
// live inside that Prompt() and belong to this category.
func TestEstimateSystemTools_AgentBilledAsFullEntry(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	schema := json.RawMessage(`{"type":"object","properties":{"prompt":{"type":"string"}}}`)
	agentStub := tool.BuildTool(tool.ToolDef{
		Name_:        "Agent",
		Prompt_:      "STUB PROMPT WITH LINE - Alpha: stub line (Tools: Read)",
		InputSchema_: func() json.RawMessage { return schema },
		Description_: func(json.RawMessage) (string, error) { return "", nil },
		Call_: func(_ stdctx.Context, _ json.RawMessage, _ *tool.ToolUseContext) (*tool.ToolResult, error) {
			return &tool.ToolResult{Data: "ok"}, nil
		},
	})
	tools := map[string]tool.Tool{
		"Bash":  &stubTool{name: "Bash", prompt: "Run a shell command."},
		"Agent": agentStub,
	}
	want := e.estimateSingleTool(tools["Bash"]) + e.estimateSingleTool(agentStub)
	if got := e.estimateSystemTools(tools, nil, nil); got != want {
		t.Errorf("estimateSystemTools = %d, want %d (Bash full entry + Agent full entry: name+Prompt+schema)",
			got, want)
	}
}

// ---------------------------------------------------------------------------
// MCP tool loading
// ---------------------------------------------------------------------------

func TestMCPToolLLMLoaded_Modes(t *testing.T) {
	t.Parallel()
	// Code mode never enters the request, even when the server marks the tool
	// always-load; direct mode always does, even without that flag.
	if !mcpToolLLMLoaded(mcp.DiscoveredTool{Mode: mcp.ModeDirect}) {
		t.Error("direct mode must load")
	}
	if mcpToolLLMLoaded(mcp.DiscoveredTool{Mode: mcp.ModeCode, AlwaysLoad: true}) {
		t.Error("code mode must not load even with AlwaysLoad")
	}
	if !mcpToolLLMLoaded(mcp.DiscoveredTool{AlwaysLoad: true}) {
		t.Error("default mode with AlwaysLoad must load")
	}
	if mcpToolLLMLoaded(mcp.DiscoveredTool{}) {
		t.Error("default mode without AlwaysLoad must not load")
	}
}

func TestEstimateMCPLoadedTools_NilRegistry(t *testing.T) {
	t.Parallel()
	want := 0
	if got := (&Engine{}).estimateMCPLoadedTools(nil); got != want {
		t.Errorf("estimateMCPLoadedTools(nil) = %d, want %d", got, want)
	}
}

func TestEstimateMCPLoadedTools_SumsLoadedTools(t *testing.T) {
	t.Parallel()
	reg := mcp.NewRegistry(mcp.NewClientManager(nil, false, ""), mcp.ChangeCallbacks{})
	t.Cleanup(func() { _ = reg.Close() })
	schemaA := json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}}}`)
	schemaB := json.RawMessage(`{"type":"object","properties":{"b":{"type":"number"}}}`)
	reg.SetToolsForTest([]mcp.DiscoveredTool{
		{Name: "mcp__s__one", OriginalName: "one", ServerName: "s", Description: "first tool", InputSchema: schemaA, Mode: mcp.ModeDirect},
		{Name: "mcp__s__two", OriginalName: "two", ServerName: "s", Description: "second tool", InputSchema: schemaB, AlwaysLoad: true},
		{Name: "mcp__s__code", OriginalName: "code", ServerName: "s", Description: "code mode", InputSchema: schemaA, Mode: mcp.ModeCode, AlwaysLoad: true},
		{Name: "mcp__s__lazy", OriginalName: "lazy", ServerName: "s", Description: "not loaded", InputSchema: schemaB},
	})
	e := &Engine{}
	want := e.estimateMCPSchema("first tool", schemaA) + e.estimateMCPSchema("second tool", schemaB)
	if got := e.estimateMCPLoadedTools(reg); got != want {
		t.Errorf("estimateMCPLoadedTools = %d, want %d", got, want)
	}
}

// The estimate must mirror the request form buildToolDefs ships per tool —
// name + Prompt() + InputSchema. Description() is UI-only and never enters
// the request, so a huge Description must not inflate the estimate.
func TestEstimateSingleTool_UsesRequestFormNotDescription(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	desc := strings.Repeat("ui-only description body ", 400)
	tl := tool.BuildTool(tool.ToolDef{
		Name_:        "Bash",
		Prompt_:      "Run a shell command.",
		InputSchema_: func() json.RawMessage { return json.RawMessage(`{"type":"object"}`) },
		Description_: func(json.RawMessage) (string, error) { return desc, nil },
		Call_: func(_ stdctx.Context, _ json.RawMessage, _ *tool.ToolUseContext) (*tool.ToolResult, error) {
			return &tool.ToolResult{Data: "ok"}, nil
		},
	})
	want := e.EstimateTokensCalibrated("Bash"+"Run a shell command.") +
		e.EstimateTokensCalibrated(`{"type":"object"}`)
	if got := e.estimateSingleTool(tl); got != want {
		t.Errorf("estimateSingleTool = %d, want %d (name+Prompt+schema; the %d-token Description must not count)",
			got, want, e.EstimateTokensCalibrated(desc))
	}
}

func TestEstimateMCPSchema_AddsSchema(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	schema := json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}}}`)
	want := e.EstimateTokensCalibrated("a tool description") + e.EstimateTokensCalibrated(string(schema))
	if got := e.estimateMCPSchema("a tool description", schema); got != want {
		t.Errorf("estimateMCPSchema = %d, want %d", got, want)
	}
}

// ---------------------------------------------------------------------------
// tokenCountForBlock / classifyMessageBlock / upsertToolCall
// ---------------------------------------------------------------------------

func TestTokenCountForBlock_DocumentEstTokensOne(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	// EstTokens == 1 must still win over the size/4 fallback.
	doc := types.NewDocumentBlock("a.pdf", "/x/a.pdf", "application/pdf", 4000, 1)
	if got := e.tokenCountForBlock(doc); got != 1 {
		t.Errorf("document with EstTokens=1 = %d, want 1", got)
	}
}

func TestClassifyMessageBlock_Exact(t *testing.T) {
	t.Parallel()
	assistant := types.Message{Role: types.RoleAssistant}
	user := types.Message{Role: types.RoleUser}

	mb := &MessageBreakdown{}
	ta := newToolAttribution(nil)
	classifyMessageBlock(assistant, types.ContentBlock{Type: types.ContentTypeToolUse, Name: "Bash"}, 10, mb, ta)
	classifyMessageBlock(assistant, types.ContentBlock{Type: types.ContentTypeToolUse, Name: "Bash"}, 7, mb, ta)
	classifyMessageBlock(assistant, types.ContentBlock{Type: types.ContentTypeToolUse, Name: "Read"}, 5, mb, ta)
	if mb.ToolCallTokens != 22 {
		t.Errorf("ToolCallTokens = %d, want 22", mb.ToolCallTokens)
	}
	wantCalls := []ToolCallByType{{Name: "Bash", CallTokens: 17, ResultTokens: 0}, {Name: "Read", CallTokens: 5, ResultTokens: 0}}
	if !slices.Equal(mb.ToolCallsByType, wantCalls) {
		t.Errorf("ToolCallsByType = %v, want %v", mb.ToolCallsByType, wantCalls)
	}

	mb = &MessageBreakdown{}
	ta = newToolAttribution(nil)
	classifyMessageBlock(user, types.ContentBlock{Type: types.ContentTypeToolResult, ToolUseID: "tu-absent"}, 12, mb, ta)
	classifyMessageBlock(user, types.ContentBlock{Type: types.ContentTypeToolResult}, 5, mb, ta)
	ta.merge(mb)
	if mb.ToolResultTokens != 17 {
		t.Errorf("tool result ToolResultTokens = %d, want 17 (accumulated)", mb.ToolResultTokens)
	}
	// The empty attribution map makes both results orphans: TS (:825-827)
	// attributes them to "unknown", and the merge runs after the scan.
	if want := []ToolCallByType{{Name: "unknown", CallTokens: 0, ResultTokens: 17}}; !slices.Equal(mb.ToolCallsByType, want) {
		t.Errorf("orphan ToolCallsByType = %v, want %v", mb.ToolCallsByType, want)
	}

	mb = &MessageBreakdown{}
	ta = newToolAttribution(nil)
	classifyMessageBlock(types.Message{Role: types.RoleUser, Flags: types.FlagMeta}, types.NewTextBlock("x"), 9, mb, ta)
	classifyMessageBlock(types.Message{Role: types.RoleUser, Flags: types.FlagMeta}, types.NewTextBlock("y"), 6, mb, ta)
	if mb.ToolResultTokens != 15 || mb.UserTextTokens != 0 {
		t.Errorf("meta message: ToolResultTokens=%d UserTextTokens=%d, want 15/0", mb.ToolResultTokens, mb.UserTextTokens)
	}
	if len(mb.ToolCallsByType) != 0 {
		t.Errorf("meta message buckets = %v, want none", mb.ToolCallsByType)
	}

	mb = &MessageBreakdown{}
	ta = newToolAttribution(nil)
	classifyMessageBlock(assistant, types.NewTextBlock("x"), 4, mb, ta)
	classifyMessageBlock(assistant, types.NewTextBlock("y"), 6, mb, ta)
	if mb.AssistantTextTokens != 10 {
		t.Errorf("AssistantTextTokens = %d, want 10 (accumulated)", mb.AssistantTextTokens)
	}

	mb = &MessageBreakdown{}
	ta = newToolAttribution(nil)
	classifyMessageBlock(user, types.ContentBlock{Type: types.ContentTypeImage}, 6, mb, ta)
	classifyMessageBlock(user, types.ContentBlock{Type: types.ContentTypeVideo}, 3, mb, ta)
	if mb.AttachmentTokens != 9 {
		t.Errorf("AttachmentTokens = %d, want 9 (image+video)", mb.AttachmentTokens)
	}
	if mb.UserTextTokens != 0 {
		t.Errorf("UserTextTokens = %d, want 0 for media blocks", mb.UserTextTokens)
	}

	mb = &MessageBreakdown{}
	ta = newToolAttribution(nil)
	classifyMessageBlock(user, types.NewTextBlock("x"), 8, mb, ta)
	if mb.UserTextTokens != 8 {
		t.Errorf("UserTextTokens = %d, want 8", mb.UserTextTokens)
	}

	mb = &MessageBreakdown{}
	ta = newToolAttribution(nil)
	classifyMessageBlock(types.Message{Role: types.RoleUser, Flags: types.FlagCompactSummary}, types.NewTextBlock("x"), 11, mb, ta)
	if mb.ToolCallTokens != 0 || mb.ToolResultTokens != 0 || mb.AttachmentTokens != 0 ||
		mb.AssistantTextTokens != 0 || mb.UserTextTokens != 0 ||
		len(mb.ToolCallsByType) != 0 || len(mb.AttachmentsByType) != 0 {
		t.Errorf("compact summary classified as %+v, want nothing counted", mb)
	}
}

func TestUpsertToolCall_AccumulatesBothFields(t *testing.T) {
	t.Parallel()
	mb := &MessageBreakdown{}
	mb.upsertToolCall("Bash", 10, 3)
	mb.upsertToolCall("Bash", 5, 4)
	if len(mb.ToolCallsByType) != 1 {
		t.Fatalf("ToolCallsByType len = %d, want 1", len(mb.ToolCallsByType))
	}
	want := ToolCallByType{Name: "Bash", CallTokens: 15, ResultTokens: 7}
	if mb.ToolCallsByType[0] != want {
		t.Errorf("ToolCallsByType[0] = %+v, want %+v", mb.ToolCallsByType[0], want)
	}
}

func TestUpsertToolCall_NewEntryFields(t *testing.T) {
	t.Parallel()
	mb := &MessageBreakdown{}
	mb.upsertToolCall("Read", 12, 34)
	want := []ToolCallByType{{Name: "Read", CallTokens: 12, ResultTokens: 34}}
	if !slices.Equal(mb.ToolCallsByType, want) {
		t.Errorf("ToolCallsByType = %v, want %v", mb.ToolCallsByType, want)
	}
}

// ---------------------------------------------------------------------------
// buildDetails — per-item detail slices.
// ---------------------------------------------------------------------------

func TestBuildDetails_MemoryFiles(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	ds := e.buildDetails([]context.MemoryFile{
		{Path: "/m/one.md", Content: "memory one content"},
		{Path: "/m/two.md", Content: "memory two content"},
	}, nil, nil, "", nil, nil, nil)
	want := []MemoryFileDetail{
		{Path: "/m/one.md", Tokens: e.EstimateTokensCalibrated("memory one content")},
		{Path: "/m/two.md", Tokens: e.EstimateTokensCalibrated("memory two content")},
	}
	if !slices.Equal(ds.memoryFiles, want) {
		t.Errorf("memoryFiles = %v, want %v", ds.memoryFiles, want)
	}
}

// contextToolSet builds a tool map with several enabled built-ins plus several
// tools that must be skipped for different reasons. Repeating each skip reason
// makes an early `break` observable for (almost) every map iteration order:
// the mutant only survives if every skip-worthy tool happens to come last.
func contextToolSet() map[string]tool.Tool {
	tools := map[string]tool.Tool{}
	for _, n := range []string{"Bash", "Grep", "Read", "Lsp"} {
		tools[n] = &testTool{name: n}
	}
	for _, n := range []string{"OffA", "OffB", "OffC", "OffD"} {
		tools[n] = namedDisabledTool{name: n}
	}
	for _, n := range []string{"mcp__s__a", "mcp__s__b", "mcp__s__c"} {
		tools[n] = &testTool{name: n}
	}
	for _, n := range []string{"ToolSearch", "PlanSearch", "DocSearch"} {
		tools[n] = deferredStubTool(n)
	}
	// Agent is enabled and non-deferred: System tools bills its full request
	// entry (name + Prompt + schema) like every other built-in.
	tools["Agent"] = &stubTool{name: "Agent", prompt: "agent boilerplate"}
	return tools
}

var enabledToolNames = []string{"Bash", "Grep", "Read", "Lsp"}
var deferredToolNames = []string{"ToolSearch", "PlanSearch", "DocSearch"}

func toolDetailSig(ds []SystemToolDetail) []string {
	out := make([]string, 0, len(ds))
	for _, d := range ds {
		out = append(out, fmt.Sprintf("%s=%d", d.Name, d.Tokens))
	}
	slices.Sort(out)
	return out
}

func TestBuildDetails_SystemAndDeferredTools(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	tools := contextToolSet()
	ts := newToolSearchState()
	ds := e.buildDetails(nil, tools, ts, "", nil, nil, nil)

	wantSystem := make([]string, 0, 5)
	for _, n := range []string{"Bash", "Grep", "Read", "Lsp"} {
		wantSystem = append(wantSystem, fmt.Sprintf("%s=%d", n, e.estimateSingleTool(tools[n])))
	}
	wantSystem = append(wantSystem, fmt.Sprintf("Agent=%d", e.estimateSingleTool(tools["Agent"])))
	slices.Sort(wantSystem)
	if got := toolDetailSig(ds.systemTools); !slices.Equal(got, wantSystem) {
		t.Errorf("systemTools = %v, want %v", got, wantSystem)
	}
	wantDeferred := make([]string, 0, 3)
	for _, n := range deferredToolNames {
		wantDeferred = append(wantDeferred, fmt.Sprintf("%s=%d", n, e.estimateSingleTool(tools[n])))
	}
	slices.Sort(wantDeferred)
	if got := toolDetailSig(ds.deferredBuiltin); !slices.Equal(got, wantDeferred) {
		t.Errorf("deferredBuiltin = %v, want %v", got, wantDeferred)
	}
}

// The systemTools partition carries an Agent row billed at the full request
// entry — name + Prompt() + schema — like every other built-in; a stub
// whose Prompt() is line-shaped text feeds the row verbatim.
func TestBuildDetails_SystemToolsAgentRowUsesFullEntry(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	agentStub := &stubTool{name: "Agent", prompt: "- Alpha: stub line (Tools: Read)"}
	tools := map[string]tool.Tool{"Agent": agentStub}
	ds := e.buildDetails(nil, tools, nil, "", nil, nil, nil)
	if len(ds.systemTools) != 1 || ds.systemTools[0].Name != "Agent" {
		t.Fatalf("systemTools = %v, want exactly one Agent row", toolDetailSig(ds.systemTools))
	}
	want := e.estimateSingleTool(agentStub)
	if ds.systemTools[0].Tokens != want {
		t.Errorf("Agent row tokens = %d, want %d (full request entry: name+Prompt+schema)",
			ds.systemTools[0].Tokens, want)
	}
}

func TestBuildDetails_DiscoveredDeferredIsSkipped(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	tools := contextToolSet()
	ts := newToolSearchState()
	ts.DiscoverTools([]string{"ToolSearch", "PlanSearch", "DocSearch"})
	ds := e.buildDetails(nil, tools, ts, "", nil, nil, nil)

	// A discovered deferred tool is neither a loaded system tool nor a
	// deferred entry: the deferred branch always continues past it.
	wantSystem := make([]string, 0, 5)
	for _, n := range []string{"Bash", "Grep", "Read", "Lsp"} {
		wantSystem = append(wantSystem, fmt.Sprintf("%s=%d", n, e.estimateSingleTool(tools[n])))
	}
	wantSystem = append(wantSystem, fmt.Sprintf("Agent=%d", e.estimateSingleTool(tools["Agent"])))
	slices.Sort(wantSystem)
	if got := toolDetailSig(ds.systemTools); !slices.Equal(got, wantSystem) {
		t.Errorf("systemTools = %v, want %v", got, wantSystem)
	}
	if len(ds.deferredBuiltin) != 0 {
		t.Errorf("deferredBuiltin = %v, want empty", toolDetailSig(ds.deferredBuiltin))
	}
}

func TestBuildDetails_NilToolSearchDropsDeferredEntry(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	tools := contextToolSet()
	ds := e.buildDetails(nil, tools, nil, "", nil, nil, nil)
	// With no tool-search state the deferred tool is not listed as deferred
	// (the dump mirrors what the request carries), and it is not a loaded
	// system tool either.
	if len(ds.deferredBuiltin) != 0 {
		t.Errorf("deferredBuiltin = %v, want empty", toolDetailSig(ds.deferredBuiltin))
	}
	wantSystem := make([]string, 0, 5)
	for _, n := range []string{"Bash", "Grep", "Read", "Lsp"} {
		wantSystem = append(wantSystem, fmt.Sprintf("%s=%d", n, e.estimateSingleTool(tools[n])))
	}
	wantSystem = append(wantSystem, fmt.Sprintf("Agent=%d", e.estimateSingleTool(tools["Agent"])))
	slices.Sort(wantSystem)
	if got := toolDetailSig(ds.systemTools); !slices.Equal(got, wantSystem) {
		t.Errorf("systemTools = %v, want %v", got, wantSystem)
	}
}

func TestBuildDetails_MCPLoadedAndDeferred(t *testing.T) {
	t.Parallel()
	reg := mcp.NewRegistry(mcp.NewClientManager(nil, false, ""), mcp.ChangeCallbacks{})
	t.Cleanup(func() { _ = reg.Close() })
	schemaLoaded := json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}}}`)
	schemaLazy := json.RawMessage(`{"type":"object"}`)
	reg.SetToolsForTest([]mcp.DiscoveredTool{
		{Name: "mcp__srv__loaded", OriginalName: "loaded", ServerName: "srv", Description: "loaded tool", InputSchema: schemaLoaded, Mode: mcp.ModeDirect},
		{Name: "mcp__srv__lazy", OriginalName: "lazy", ServerName: "other", Description: "lazy tool", InputSchema: schemaLazy},
		{Name: "mcp__srv__code", OriginalName: "code", ServerName: "srv", Description: "code tool", InputSchema: schemaLazy, Mode: mcp.ModeCode},
	})
	e := &Engine{}
	tools := map[string]tool.Tool{"mcp__srv__loaded": NewMCPTool(reg.GetTools()[0], nil)}
	ds := e.buildDetails(nil, tools, nil, "", nil, nil, reg)

	wantLoaded := []MCPToolDetail{{
		Name: "loaded", ServerName: "srv", IsLoaded: true,
		Tokens: e.estimateMCPSchema("loaded tool", schemaLoaded),
	}}
	if !slices.Equal(ds.mcpLoaded, wantLoaded) {
		t.Errorf("mcpLoaded = %v, want %v", ds.mcpLoaded, wantLoaded)
	}
	wantDeferred := []MCPToolDetail{{
		Name: "lazy", ServerName: "other",
		Tokens: e.estimateMCPSchema("lazy tool", schemaLazy),
	}}
	if !slices.Equal(ds.mcpDeferred, wantDeferred) {
		t.Errorf("mcpDeferred = %v, want %v", ds.mcpDeferred, wantDeferred)
	}
}

func TestBuildDetails_Agents(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	defs := []*types.AgentDefinition{
		nil,
		{AgentType: "Alpha", WhenToUse: "when alpha", Source: types.AgentSourceBuiltIn},
	}
	ds := e.buildDetails(nil, nil, nil, "", defs, nil, nil)
	want := []AgentDetail{{
		AgentType: "Alpha",
		Source:    "built-in",
		Tokens:    e.EstimateTokensCalibrated(agenttool.FormatAgentLine(defs[1])),
		Line:      agenttool.FormatAgentLine(defs[1]),
	}}
	if !slices.Equal(ds.agents, want) {
		t.Errorf("agents = %+v, want %+v", ds.agents, want)
	}
}

func TestBuildDetails_Skills(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	listing := "  alpha: first skill\n\n\tbeta: second skill\t\n"
	ds := e.buildDetails(nil, nil, nil, listing, nil, nil, nil)
	want := []SkillDetail{
		{Name: "alpha: first skill", Source: "plugin", Tokens: e.EstimateTokensCalibrated("alpha: first skill")},
		{Name: "beta: second skill", Source: "plugin", Tokens: e.EstimateTokensCalibrated("beta: second skill")},
	}
	if !slices.Equal(ds.skills, want) {
		t.Errorf("skills = %v, want %v", ds.skills, want)
	}
}

func TestBuildDetails_SkillsEmptyListing(t *testing.T) {
	t.Parallel()
	ds := (&Engine{}).buildDetails(nil, nil, nil, "", nil, nil, nil)
	if len(ds.skills) != 0 {
		t.Errorf("skills = %v, want empty for an empty listing", ds.skills)
	}
}

func TestBuildDetails_MessageBreakdownRoles(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	messages := []types.Message{
		{Role: types.RoleSystem,
			Content:    []types.ContentBlock{types.NewTextBlock("system message text")},
			Attachment: &types.Attachment{Type: types.AttachmentTypeQueued, Prompt: "system attachment prompt"}},
		{Role: types.RoleUser,
			Content:    []types.ContentBlock{types.NewTextBlock("user text body")},
			Attachment: &types.Attachment{Type: types.AttachmentTypeQueued, Prompt: "first attachment prompt"}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolUse, Name: "Bash", Input: json.RawMessage(`{"command":"ls"}`)},
		}},
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolResult, Content: json.RawMessage(`"tool output"`)},
		}},
		{Role: types.RoleUser,
			Content:    []types.ContentBlock{types.NewTextBlock("second user text")},
			Attachment: &types.Attachment{Type: types.AttachmentTypeQueued, Prompt: "second attachment prompt"}},
	}
	ds := e.buildDetails(nil, nil, nil, "", nil, messages, nil)
	mb := ds.messageBreakdown
	if mb == nil {
		t.Fatal("messageBreakdown is nil")
	}
	a1 := e.EstimateTokensCalibrated("first attachment prompt")
	a2 := e.EstimateTokensCalibrated("second attachment prompt")
	if mb.AttachmentTokens != a1+a2 {
		t.Errorf("AttachmentTokens = %d, want %d", mb.AttachmentTokens, a1+a2)
	}
	wantAttach := []AttachmentByType{{Name: "queued_item", Tokens: a1 + a2}}
	if !slices.Equal(mb.AttachmentsByType, wantAttach) {
		t.Errorf("AttachmentsByType = %v, want %v", mb.AttachmentsByType, wantAttach)
	}
	wantUser := e.EstimateTokensCalibrated("user text body") + e.EstimateTokensCalibrated("second user text")
	if mb.UserTextTokens != wantUser {
		t.Errorf("UserTextTokens = %d, want %d", mb.UserTextTokens, wantUser)
	}
	wantCall := e.EstimateTokensCalibrated("Bash" + `{"command":"ls"}`)
	if mb.ToolCallTokens != wantCall {
		t.Errorf("ToolCallTokens = %d, want %d", mb.ToolCallTokens, wantCall)
	}
	wantResult := e.EstimateTokensCalibrated(`"tool output"`)
	if mb.ToolResultTokens != wantResult {
		t.Errorf("ToolResultTokens = %d, want %d", mb.ToolResultTokens, wantResult)
	}
}

func TestBuildDetails_ToolCallsSortedAllKept(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	// Seven tool calls with strictly increasing call tokens; all buckets must
	// survive in descending order (TS sorts without a top-N slice).
	var messages []types.Message
	want := make([]string, 0, 7)
	for i := range 7 {
		input := json.RawMessage(`{"p":"` + strings.Repeat("x", i*40) + `"}`)
		messages = append(messages, types.Message{
			Role: types.RoleAssistant,
			Content: []types.ContentBlock{
				{Type: types.ContentTypeToolUse, Name: fmt.Sprintf("Tool%d", i), Input: input},
			},
		})
	}
	ds := e.buildDetails(nil, nil, nil, "", nil, messages, nil)
	got := make([]string, 0, len(ds.messageBreakdown.ToolCallsByType))
	for _, tc := range ds.messageBreakdown.ToolCallsByType {
		got = append(got, tc.Name)
	}
	for i := 6; i >= 0; i-- {
		want = append(want, fmt.Sprintf("Tool%d", i))
	}
	if !slices.Equal(got, want) {
		t.Errorf("ToolCallsByType order = %v, want %v", got, want)
	}
}

// ---------------------------------------------------------------------------
// ContextBreakdown end-to-end field wiring.
// ---------------------------------------------------------------------------

func TestContextBreakdown_FieldWiring(t *testing.T) {
	t.Parallel()
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("You are a test assistant.")
	e.tools["Bash"] = &testTool{name: "Bash"}
	e.tools["ToolSearch"] = deferredStubTool("ToolSearch")
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("hello there")}},
		{Role: types.RoleAssistant,
			Content: []types.ContentBlock{types.NewTextBlock("answer")},
			Usage: &types.Usage{
				InputTokens:              1234,
				OutputTokens:             567,
				CacheCreationInputTokens: 89,
				CacheReadInputTokens:     1011,
			}},
	}
	e.ContextTokens = 50_000

	bd := e.ContextBreakdown()
	if bd.Model != "claude-test" {
		t.Errorf("Model = %q, want claude-test", bd.Model)
	}
	if bd.ContextWindow != 200_000 {
		t.Errorf("ContextWindow = %d, want 200000", bd.ContextWindow)
	}
	if bd.TotalTokens != 50_000 {
		t.Errorf("TotalTokens = %d, want 50000", bd.TotalTokens)
	}
	if !bd.IsAutoCompact {
		t.Error("IsAutoCompact = false, want true for a positive context window")
	}
	if got := toolDetailSig(bd.SystemTools); !slices.Equal(got,
		[]string{fmt.Sprintf("Bash=%d", e.estimateSingleTool(e.tools["Bash"]))}) {
		t.Errorf("SystemTools = %v, want only Bash", got)
	}
	if got := toolDetailSig(bd.DeferredBuiltinTools); !slices.Equal(got,
		[]string{fmt.Sprintf("ToolSearch=%d", e.estimateSingleTool(e.tools["ToolSearch"]))}) {
		t.Errorf("DeferredBuiltinTools = %v, want only ToolSearch", got)
	}
}

func TestContextBreakdown_OverWindowClampsFreeAndReserved(t *testing.T) {
	t.Parallel()
	e := newTestEngineForBreakdown(t)
	e.autoCompactConfig.ContextWindow = 10_000
	e.SetSystemPrompt("You are a test assistant.")
	e.messages = []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("hello there")}},
	}
	// One token over the window: freeTokens is exactly -1.
	e.ContextTokens = 10_001

	bd := e.ContextBreakdown()
	free, ok := categoryByName(bd.Categories, "Free space")
	if !ok {
		t.Fatal("Free space category missing")
	}
	if free.Tokens != 0 {
		t.Errorf("Free space tokens = %d, want 0 when the window is over-full", free.Tokens)
	}
	res, ok := categoryByName(bd.Categories, "Autocompact buffer")
	if !ok {
		t.Fatal("Autocompact buffer category missing")
	}
	if res.Tokens != 0 {
		t.Errorf("Autocompact buffer tokens = %d, want 0 when nothing is free", res.Tokens)
	}
	if bd.Percentage != 100.0 {
		t.Errorf("Percentage = %v, want 100 (capped)", bd.Percentage)
	}
}

func TestContextBreakdown_IsAutoCompactWindowBoundary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		window int
		want   bool
	}{
		{200_000, true},
		{1, true},
		{0, false},
		{-1, false},
	} {
		e := newTestEngineForBreakdown(t)
		e.autoCompactConfig.ContextWindow = tc.window
		e.SetSystemPrompt("You are a test assistant.")
		e.ContextTokens = 500
		bd := e.ContextBreakdown()
		if bd.IsAutoCompact != tc.want {
			t.Errorf("IsAutoCompact for window %d = %v, want %v", tc.window, bd.IsAutoCompact, tc.want)
		}
	}
}

func TestContextBreakdown_ReleasesReadLock(t *testing.T) {
	t.Parallel()
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("You are a test assistant.")
	e.ContextTokens = 5_000
	e.ContextBreakdown()
	// ContextBreakdown must hand back the read lock; a leaked RLock makes the
	// writer-side TryLock fail forever.
	if !e.mu.TryLock() {
		t.Fatal("ContextBreakdown leaked the engine read lock")
	}
	e.mu.Unlock()
}

func TestContextBreakdown_LegacyMemoryFilesWhenPromptEmpty(t *testing.T) {
	// With typed memory disabled the spec registers no memory source, so
	// nothing claims a bucket — a literal hand-set prompt attributes no
	// memory files regardless of disk state.
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "0")
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("You are a test assistant.")
	e.ContextTokens = 5_000
	bd := e.ContextBreakdown()
	if len(bd.MemoryFiles) != 0 {
		t.Errorf("memory files = %v, want none when typed memory is disabled", bd.MemoryFiles)
	}
}

// TestSetSystemPromptSpec_RoundTrip pins the engine's prompt-state swap API:
// a fresh engine reads empty, a spec install round-trips its bytes, the
// string setter stays the literal it was handed, and a nil spec is the
// defensive empty literal rather than a nil deref.
func TestSetSystemPromptSpec_RoundTrip(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	if got := e.SystemPrompt(); got != "" {
		t.Errorf("fresh engine SystemPrompt = %q, want empty", got)
	}

	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "1")
	b := context.NewBuilder(e.workingDir)
	b.MemoryDirOverride = t.TempDir()
	b.SkillListing = "- alpha — runs checks"
	spec := b.BuildSpec()
	e.SetSystemPromptSpec(spec)
	if got := e.SystemPrompt(); got != spec.Text {
		t.Errorf("SystemPrompt() length = %d, want the spec bytes (length %d)", len(got), len(spec.Text))
	}

	e.SetSystemPrompt("x")
	if got := e.SystemPrompt(); got != "x" {
		t.Errorf("SetSystemPrompt(\"x\") → SystemPrompt() = %q, want x", got)
	}

	e.SetSystemPromptSpec(nil)
	if got := e.SystemPrompt(); got != "" {
		t.Errorf("SetSystemPromptSpec(nil) → SystemPrompt() = %q, want empty", got)
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func TestComputeReservedTokens_SmallWindow(t *testing.T) {
	t.Parallel()
	if got := computeReservedTokens(1, 0); got != 3_000 {
		t.Errorf("computeReservedTokens(1) = %d, want 3000 (the 3K floor)", got)
	}
	if got := computeReservedTokens(-5, 0); got != 0 {
		t.Errorf("computeReservedTokens(-5) = %d, want 0", got)
	}
}

func TestSafePct_WholeOne(t *testing.T) {
	t.Parallel()
	if got := safePct(1, 1); got != 100.0 {
		t.Errorf("safePct(1, 1) = %v, want 100", got)
	}
}

func TestCloneHelpers_Nil(t *testing.T) {
	t.Parallel()
	if got := slicesCloneMessages(nil); got != nil {
		t.Errorf("slicesCloneMessages(nil) = %v, want nil", got)
	}
	if got := agentDefsClone(nil); got != nil {
		t.Errorf("agentDefsClone(nil) = %v, want nil", got)
	}
	msgs := []types.Message{{Role: types.RoleUser}}
	if got := slicesCloneMessages(msgs); len(got) != 1 || got[0].Role != types.RoleUser {
		t.Errorf("slicesCloneMessages = %v, want a one-message copy", got)
	}
	defs := []*types.AgentDefinition{{AgentType: "Alpha"}}
	if got := agentDefsClone(defs); len(got) != 1 || got[0].AgentType != "Alpha" {
		t.Errorf("agentDefsClone = %v, want a one-entry copy", got)
	}
}

func TestBuildGrid_OverflowFreeFirst(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Free space", Tokens: 500, Color: ColorFree, IsFree: true},
		{Name: "Alpha", Tokens: 1_000, Color: "1"},
		{Name: "Beta", Tokens: 1, Color: "2"},
		{Name: "Gamma", Tokens: 1, Color: "3"},
		{Name: "Delta", Tokens: 1, Color: "4"},
	}
	// The free category leads the slice: any pass that forgets to skip it
	// (or stops at it) changes the whole allocation.
	want := []string{
		"rows=5",
		"Free space|" + ColorFree + "|f0|fillfalse|30",
		"Alpha|1|f0.01503|fillfalse|67",
		"Beta|2|f1|filltrue|1",
		"Gamma|3|f1|filltrue|1",
		"Delta|4|f1|filltrue|1",
	}
	if got := rleGrid(BuildGrid(cats, 1_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_RescaledOverflowKeepsFreeRemainder(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Free space", Tokens: 1, Color: ColorFree, IsFree: true},
		{Name: "Alpha", Tokens: 12_215, Color: "1"},
		{Name: "Beta", Tokens: 19_758, Color: "2"},
		{Name: "Gamma", Tokens: 12_228, Color: "3"},
		{Name: "Delta", Tokens: 3_478, Color: "4"},
		{Name: "Autocompact buffer", Tokens: 14_671, Color: ColorReserved, IsReserved: true},
	}
	// Phase 2 assigns 78 content squares against a cap of 76, the rescale
	// lands on 75, and free space keeps the single leftover square.
	want := []string{
		"rows=5",
		"Free space|" + ColorFree + "|f0|fillfalse|1",
		"Alpha|1|f0.05104461727384363|fillfalse|19",
		"Beta|2|f0.03155734386071465|fillfalse|31",
		"Gamma|3|f0.0509903500163559|fillfalse|19",
		"Delta|4|f0.1792725704427832|fillfalse|6",
		"Autocompact buffer|" + ColorReserved + "|f1|filltrue|24",
	}
	if got := rleGrid(BuildGrid(cats, 200_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_ZeroTokenContentFirstInOverflow(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Zero", Tokens: 0, Color: "5"},
		{Name: "Alpha", Tokens: 1_000, Color: "1"},
		{Name: "Beta", Tokens: 1, Color: "2"},
		{Name: "Gamma", Tokens: 1, Color: "3"},
		{Name: "Delta", Tokens: 1, Color: "4"},
		{Name: "Free space", Tokens: 0, Color: ColorFree, IsFree: true},
	}
	// Same overflow as OverflowScaled, but the zero-token category leads the
	// slice so a square wrongly handed to it is not truncated away.
	want := []string{
		"rows=5",
		"Alpha|1|f0.010029999999999999|fillfalse|97",
		"Beta|2|f1|filltrue|1",
		"Gamma|3|f1|filltrue|1",
		"Delta|4|f1|filltrue|1",
	}
	if got := rleGrid(BuildGrid(cats, 1_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildGrid_SingleTokenReservedKeepsSquare(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Alpha", Tokens: 99_999, Color: "1"},
		{Name: "Free space", Tokens: 0, Color: ColorFree, IsFree: true},
		{Name: "Autocompact buffer", Tokens: 1, Color: ColorReserved, IsReserved: true},
	}
	// One token is still a non-zero category: the buffer keeps its square.
	want := []string{
		"rows=5",
		"Alpha|1|f0.01000010000100001|fillfalse|99",
		"Autocompact buffer|" + ColorReserved + "|f1|filltrue|1",
	}
	if got := rleGrid(BuildGrid(cats, 100_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

// TestBuildGrid_ReservedOvershootClampsNegativeShare pins the negative-share
// clamp of the overflow rescale. Every reserved category keeps a minimum
// square, so 101 of them overshoot the 100-square grid and the content cap
// goes negative; the rescale then hands the content category a negative
// share. It must land on zero and pick up the minimum square — a negative
// count would silently delete the category from the grid.
func TestBuildGrid_ReservedOvershootClampsNegativeShare(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{{Name: "Alpha", Tokens: 1_000, Color: "1"}}
	for range 101 {
		cats = append(cats, ContextCategory{
			Name: "Autocompact buffer", Tokens: 1, Color: ColorReserved, IsReserved: true})
	}
	cats = append(cats, ContextCategory{Name: "Free space", Tokens: 1, Color: ColorFree, IsFree: true})
	// perSquare = 1102/100 = 11.02 → Alpha 91 squares, reserved 101 squares,
	// cap = 100-101 = -1 → rescale 91×(-1/91) = -1 → clamped to 0 → minimum
	// square 1. Free space absorbs max(100-1-101, 0) = 0 squares.
	want := []string{
		"rows=5",
		"Alpha|1|f0.011019999999999999|fillfalse|1",
		"Autocompact buffer|" + ColorReserved + "|f1|filltrue|99",
	}
	if got := rleGrid(BuildGrid(cats, 200_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildDetails_ToolCallsSixAllKept(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	// Six distinct call sizes: the TS source sorts by tokens without any
	// top-N slice, so every bucket must survive in sorted order.
	var messages []types.Message
	for i := range 6 {
		input := json.RawMessage(`{"p":"` + strings.Repeat("x", i*40) + `"}`)
		messages = append(messages, types.Message{
			Role: types.RoleAssistant,
			Content: []types.ContentBlock{
				{Type: types.ContentTypeToolUse, Name: fmt.Sprintf("Tool%d", i), Input: input},
			},
		})
	}
	ds := e.buildDetails(nil, nil, nil, "", nil, messages, nil)
	got := make([]string, 0, len(ds.messageBreakdown.ToolCallsByType))
	for _, tc := range ds.messageBreakdown.ToolCallsByType {
		got = append(got, tc.Name)
	}
	want := []string{"Tool5", "Tool4", "Tool3", "Tool2", "Tool1", "Tool0"}
	if !slices.Equal(got, want) {
		t.Errorf("ToolCallsByType = %v, want %v", got, want)
	}
}

func TestBuildGrid_FreeNamedContentSquareNotFilled(t *testing.T) {
	t.Parallel()
	cats := []ContextCategory{
		{Name: "Free space", Tokens: 1, Color: "7"},
		{Name: "Alpha", Tokens: 100, Color: "1"},
	}
	// IsFilled is decided by the category NAME, not the IsFree flag: a
	// fullness-1.0 square named "Free space" still renders unfilled.
	want := []string{
		"rows=5",
		"Free space|7|f1|fillfalse|1",
		"Alpha|1|f0.0101|fillfalse|99",
	}
	if got := rleGrid(BuildGrid(cats, 1_000)); !slices.Equal(got, want) {
		t.Errorf("grid = %v, want %v", got, want)
	}
}

func TestBuildDetails_EqualCallTokensKeepInsertionOrder(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	// Two calls with identical token counts: the sort is a strict `>` on call
	// tokens, so the insertion order survives (a `>=` comparator would swap
	// them and break the strict weak ordering sort.Slice relies on).
	input := json.RawMessage(`{"p":"same payload"}`)
	messages := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolUse, Name: "ToolA", Input: input},
		}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolUse, Name: "ToolB", Input: input},
		}},
	}
	ds := e.buildDetails(nil, nil, nil, "", nil, messages, nil)
	if len(ds.messageBreakdown.ToolCallsByType) != 2 {
		t.Fatalf("ToolCallsByType = %v, want 2 entries", ds.messageBreakdown.ToolCallsByType)
	}
	if ds.messageBreakdown.ToolCallsByType[0].CallTokens != ds.messageBreakdown.ToolCallsByType[1].CallTokens {
		t.Fatalf("fixture lost its point: tokens differ (%d vs %d)",
			ds.messageBreakdown.ToolCallsByType[0].CallTokens,
			ds.messageBreakdown.ToolCallsByType[1].CallTokens)
	}
	got := []string{ds.messageBreakdown.ToolCallsByType[0].Name, ds.messageBreakdown.ToolCallsByType[1].Name}
	want := []string{"ToolA", "ToolB"}
	if !slices.Equal(got, want) {
		t.Errorf("ToolCallsByType order = %v, want %v", got, want)
	}
}

// ---------------------------------------------------------------------------
// tool_result attribution + call+result sort key (analyzeContext.ts:871-886,
// :823-831, :1299-1325).
// ---------------------------------------------------------------------------

func TestBuildDetails_ToolResultAttribution(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	const (
		bashIn  = `{"command":"ls -la"}`
		readIn  = `{"file_path":"/a/main.go"}`
		bashOut = `"file1 file2 file3 file4 file5 file6"`
		readOut = `"p"`
	)
	messages := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolUse, ID: "tu-1", Name: "Bash", Input: json.RawMessage(bashIn)},
			{Type: types.ContentTypeToolUse, ID: "tu-2", Name: "Read", Input: json.RawMessage(readIn)},
		}},
		// Results arrive Read-first: that arrival order must neither open a new
		// bucket nor move Read ahead of Bash.
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolResult, ToolUseID: "tu-2", Content: json.RawMessage(readOut)},
			{Type: types.ContentTypeToolResult, ToolUseID: "tu-1", Content: json.RawMessage(bashOut)},
		}},
	}
	ds := e.buildDetails(nil, nil, nil, "", nil, messages, nil)
	mb := ds.messageBreakdown
	bashCall := e.EstimateTokensCalibrated("Bash" + bashIn)
	readCall := e.EstimateTokensCalibrated("Read" + readIn)
	bashRes := e.EstimateTokensCalibrated(bashOut)
	readRes := e.EstimateTokensCalibrated(readOut)
	if bashCall+bashRes <= readCall+readRes {
		t.Fatalf("fixture lost its point: sums out of order (bash %d+%d, read %d+%d)",
			bashCall, bashRes, readCall, readRes)
	}
	want := []ToolCallByType{
		{Name: "Bash", CallTokens: bashCall, ResultTokens: bashRes},
		{Name: "Read", CallTokens: readCall, ResultTokens: readRes},
	}
	if !slices.Equal(mb.ToolCallsByType, want) {
		t.Errorf("ToolCallsByType = %v, want %v", mb.ToolCallsByType, want)
	}
	if mb.ToolCallTokens != bashCall+readCall {
		t.Errorf("ToolCallTokens = %d, want %d", mb.ToolCallTokens, bashCall+readCall)
	}
	if mb.ToolResultTokens != bashRes+readRes {
		t.Errorf("ToolResultTokens = %d, want %d", mb.ToolResultTokens, bashRes+readRes)
	}
}

func TestBuildDetails_SortsToolBucketsByCallPlusResult(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	// HeavyCall has the larger call, LightCall the larger result. Sorting on
	// call tokens alone would keep HeavyCall first; the TS key is the sum.
	bigIn := json.RawMessage(`{"p":"` + strings.Repeat("x", 400) + `"}`)
	smallIn := json.RawMessage(`{"p":"a"}`)
	bigOut := `"ok"`
	smallOut := `"` + strings.Repeat("y", 600) + `"`
	messages := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolUse, ID: "tu-1", Name: "HeavyCall", Input: bigIn},
			{Type: types.ContentTypeToolUse, ID: "tu-2", Name: "LightCall", Input: smallIn},
		}},
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolResult, ToolUseID: "tu-1", Content: json.RawMessage(bigOut)},
			{Type: types.ContentTypeToolResult, ToolUseID: "tu-2", Content: json.RawMessage(smallOut)},
		}},
	}
	ds := e.buildDetails(nil, nil, nil, "", nil, messages, nil)
	heavyCall := e.EstimateTokensCalibrated("HeavyCall" + string(bigIn))
	lightCall := e.EstimateTokensCalibrated("LightCall" + string(smallIn))
	heavyRes := e.EstimateTokensCalibrated(bigOut)
	lightRes := e.EstimateTokensCalibrated(smallOut)
	if heavyCall <= lightCall || lightCall+lightRes <= heavyCall+heavyRes {
		t.Fatalf("fixture lost its point: heavy call %d+%d, light call %d+%d",
			heavyCall, heavyRes, lightCall, lightRes)
	}
	want := []ToolCallByType{
		{Name: "LightCall", CallTokens: lightCall, ResultTokens: lightRes},
		{Name: "HeavyCall", CallTokens: heavyCall, ResultTokens: heavyRes},
	}
	if !slices.Equal(ds.messageBreakdown.ToolCallsByType, want) {
		t.Errorf("ToolCallsByType = %v, want %v (sorted by call+result)", ds.messageBreakdown.ToolCallsByType, want)
	}
}

func TestBuildDetails_OrphanToolResultBucketsAsUnknown(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	const (
		callIn  = `{"command":"ls -la"}`
		orphanA = `"output whose tool_use_id matches no tool_use"`
		orphanB = `"output with no tool_use_id field"`
	)
	messages := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolResult, ToolUseID: "tu-missing", Content: json.RawMessage(orphanA)},
			{Type: types.ContentTypeToolResult, Content: json.RawMessage(orphanB)},
		}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolUse, ID: "tu-1", Name: "Bash", Input: json.RawMessage(callIn)},
		}},
	}
	ds := e.buildDetails(nil, nil, nil, "", nil, messages, nil)
	call := e.EstimateTokensCalibrated("Bash" + callIn)
	orphan := e.EstimateTokensCalibrated(orphanA) + e.EstimateTokensCalibrated(orphanB)
	// TS (:825-827) sends every unmatched tool_use_id — missing field or
	// unknown id — to the "unknown" bucket; it is not dropped.
	want := []ToolCallByType{
		{Name: "unknown", CallTokens: 0, ResultTokens: orphan},
		{Name: "Bash", CallTokens: call, ResultTokens: 0},
	}
	if !slices.Equal(ds.messageBreakdown.ToolCallsByType, want) {
		t.Errorf("ToolCallsByType = %v, want %v", ds.messageBreakdown.ToolCallsByType, want)
	}
	if ds.messageBreakdown.ToolResultTokens != orphan {
		t.Errorf("ToolResultTokens = %d, want %d", ds.messageBreakdown.ToolResultTokens, orphan)
	}
}

func TestBuildDetails_ToolResultIgnoresNonToolUseIDs(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	const out = `"some tool output"`
	// Only tool_use blocks seed the id→name map (analyzeContext.ts:876-882):
	// a non-tool_use block that happens to carry the same ID must not become a
	// mapping target, so the result stays an orphan.
	messages := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, ID: "tu-x", Name: "Ghost", Text: "prose"},
		}},
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolResult, ToolUseID: "tu-x", Content: json.RawMessage(out)},
		}},
	}
	ds := e.buildDetails(nil, nil, nil, "", nil, messages, nil)
	want := []ToolCallByType{{
		Name:         "unknown",
		CallTokens:   0,
		ResultTokens: e.EstimateTokensCalibrated(out),
	}}
	if !slices.Equal(ds.messageBreakdown.ToolCallsByType, want) {
		t.Errorf("ToolCallsByType = %v, want %v", ds.messageBreakdown.ToolCallsByType, want)
	}
}

func TestBuildDetails_PrescanSeedsFromAssistantMessagesOnly(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	const out = `"tool output body"`
	// The pre-scan walks assistant messages only (analyzeContext.ts:874). A
	// tool_use parked in some other role seeds nothing, and the block is not
	// counted either — the result stays an orphan.
	messages := []types.Message{
		{Role: types.RoleSystem, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolUse, ID: "tu-1", Name: "Bash", Input: json.RawMessage(`{"command":"ls"}`)},
		}},
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolResult, ToolUseID: "tu-1", Content: json.RawMessage(out)},
		}},
	}
	ds := e.buildDetails(nil, nil, nil, "", nil, messages, nil)
	want := []ToolCallByType{{
		Name:         "unknown",
		CallTokens:   0,
		ResultTokens: e.EstimateTokensCalibrated(out),
	}}
	if !slices.Equal(ds.messageBreakdown.ToolCallsByType, want) {
		t.Errorf("ToolCallsByType = %v, want %v", ds.messageBreakdown.ToolCallsByType, want)
	}
}

func TestBuildDetails_ToolResultWithoutIDNeverMatchesEmptyID(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	const (
		callIn  = `{"command":"ls"}`
		callOut = `"file1 file2"`
	)
	// A tool_use with no id never enters the map (analyzeContext.ts:879), so a
	// tool_result with no tool_use_id cannot pair with it: the result stays an
	// orphan even though it is the only candidate call in the transcript.
	messages := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolUse, Name: "Bash", Input: json.RawMessage(callIn)},
		}},
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolResult, Content: json.RawMessage(callOut)},
		}},
	}
	ds := e.buildDetails(nil, nil, nil, "", nil, messages, nil)
	want := []ToolCallByType{
		{Name: "Bash", CallTokens: e.EstimateTokensCalibrated("Bash" + callIn), ResultTokens: 0},
		{Name: "unknown", CallTokens: 0, ResultTokens: e.EstimateTokensCalibrated(callOut)},
	}
	if !slices.Equal(ds.messageBreakdown.ToolCallsByType, want) {
		t.Errorf("ToolCallsByType = %v, want %v", ds.messageBreakdown.ToolCallsByType, want)
	}
}

func TestBuildDetails_ToolResultResolvesToolUseLaterInHistory(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	const (
		callIn  = `{"file_path":"/a/new.go"}`
		callOut = `"file written"`
	)
	// The id→name map is built by a pre-scan over the whole history
	// (:871-886), so a result sitting before its own tool_use still resolves
	// instead of falling into "unknown".
	messages := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolResult, ToolUseID: "tu-9", Content: json.RawMessage(callOut)},
		}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolUse, ID: "tu-9", Name: "Write", Input: json.RawMessage(callIn)},
		}},
	}
	ds := e.buildDetails(nil, nil, nil, "", nil, messages, nil)
	want := []ToolCallByType{{
		Name:         "Write",
		CallTokens:   e.EstimateTokensCalibrated("Write" + callIn),
		ResultTokens: e.EstimateTokensCalibrated(callOut),
	}}
	if !slices.Equal(ds.messageBreakdown.ToolCallsByType, want) {
		t.Errorf("ToolCallsByType = %v, want %v", ds.messageBreakdown.ToolCallsByType, want)
	}
}

func TestBuildDetails_ToolUseWithoutNameSharesUnknownBucket(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	const (
		callIn  = `{"command":"ls -la"}`
		callOut = `"file1 file2"`
	)
	// block.name || 'unknown' (:793) feeds both the call bucket and the
	// id→name map, so an unnamed call and its result merge into one "unknown"
	// bucket instead of splitting between "" and "unknown".
	messages := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolUse, ID: "tu-1", Input: json.RawMessage(callIn)},
		}},
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolResult, ToolUseID: "tu-1", Content: json.RawMessage(callOut)},
		}},
	}
	ds := e.buildDetails(nil, nil, nil, "", nil, messages, nil)
	want := []ToolCallByType{{
		Name:         "unknown",
		CallTokens:   e.EstimateTokensCalibrated(callIn),
		ResultTokens: e.EstimateTokensCalibrated(callOut),
	}}
	if !slices.Equal(ds.messageBreakdown.ToolCallsByType, want) {
		t.Errorf("ToolCallsByType = %v, want %v", ds.messageBreakdown.ToolCallsByType, want)
	}
}

func TestBreakdown_CodeModeMCPToolsHidden(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	reg := mcp.NewRegistry(mcp.NewClientManager(nil, false, ""), mcp.ChangeCallbacks{})
	t.Cleanup(func() { _ = reg.Close() })
	directSchema := json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}}}`)
	reg.SetToolsForTest([]mcp.DiscoveredTool{
		// Code-mode tool first: the skip must not abort iteration over the
		// tools that follow it.
		{
			Name: "mcp__srv__secret", OriginalName: "secret", ServerName: "srv",
			Description: "hidden", InputSchema: json.RawMessage(`{"type":"object"}`),
			Mode: mcp.ModeCode,
		},
		{
			Name: "mcp__srv__direct", OriginalName: "direct", ServerName: "srv",
			Description: "direct load", InputSchema: directSchema,
			Mode: mcp.ModeDirect, // AlwaysLoad stays false: direct must still load
		},
		{
			Name: "mcp__srv__ondemand", OriginalName: "ondemand", ServerName: "srv",
			Description: "load on demand", InputSchema: json.RawMessage(`{"type":"object"}`),
		},
	})
	e.mcpRegistry = reg
	// Mirror refreshTools: discovered MCP tools land in the engine tool map.
	e.tools["mcp__srv__direct"] = NewMCPTool(reg.GetTools()[1], nil)
	e.tools["mcp__srv__secret"] = NewMCPTool(reg.GetTools()[0], nil)
	e.SetSystemPrompt("x")
	e.ContextTokens = 50_000

	// Estimator: only the direct-mode tool counts as LLM-loaded.
	want := e.estimateMCPSchema("direct load", directSchema)
	if got := e.estimateMCPLoadedTools(reg); got != want {
		t.Errorf("estimateMCPLoadedTools = %d, want %d (direct only)", got, want)
	}

	bd := e.ContextBreakdown()
	for _, d := range bd.MCPToolsLoaded {
		if d.Name == "secret" {
			t.Error("code-mode tool must not appear in MCPToolsLoaded")
		}
	}
	for _, d := range bd.MCPToolsDeferred {
		if d.Name == "secret" {
			t.Error("code-mode tool must not appear in MCPToolsDeferred")
		}
	}
	var directLoaded bool
	for _, d := range bd.MCPToolsLoaded {
		if d.Name == "direct" {
			directLoaded = true
		}
	}
	if !directLoaded {
		t.Error("direct-mode tool must appear in MCPToolsLoaded even with AlwaysLoad=false")
	}
}

// --- TestCB_*: second-round mutation gaps in the grid builder and the
// system-tool estimate loop.

func flattenGrid(rows [][]GridSquare) []GridSquare {
	var out []GridSquare
	for _, r := range rows {
		out = append(out, r...)
	}
	return out
}

func TestCB_GridSquareCountsAndFullness(t *testing.T) {
	cats := []ContextCategory{
		{Name: "Free space", ID: "free_space", Tokens: 400, Color: ColorFree, IsFree: true},
		{Name: "Messages", ID: "messages", Tokens: 400, Color: ColorMessages},
		{Name: "Autocompact buffer", ID: "autocompact_buffer", Tokens: 200, Color: ColorReserved, IsReserved: true},
	}
	rows := BuildGrid(cats, 1000)
	if len(rows) != GridHeight {
		t.Fatalf("rows = %d, want %d", len(rows), GridHeight)
	}
	squares := flattenGrid(rows)
	if len(squares) != TotalSquares(1000) {
		t.Fatalf("squares = %d, want %d", len(squares), TotalSquares(1000))
	}
	counts := map[string]int{}
	fullness := map[string]float64{}
	filled := map[string]bool{}
	for _, s := range squares {
		counts[s.CategoryName]++
		if n := counts[s.CategoryName]; n == 1 {
			fullness[s.CategoryName] = s.SquareFullness
			filled[s.CategoryName] = s.IsFilled
		} else if fullness[s.CategoryName] != s.SquareFullness || filled[s.CategoryName] != s.IsFilled {
			t.Errorf("%s squares disagree on fullness/filled: %v vs %v", s.CategoryName,
				fullness[s.CategoryName], s.SquareFullness)
		}
	}
	wantCounts := map[string]int{"Free space": 40, "Messages": 40, "Autocompact buffer": 20}
	for name, want := range wantCounts {
		if counts[name] != want {
			t.Errorf("%s squares = %d, want %d (all: %v)", name, counts[name], want, counts)
		}
	}
	if fullness["Free space"] != 0.0 {
		t.Errorf("free square fullness = %v, want 0", fullness["Free space"])
	}
	if fullness["Autocompact buffer"] != 1.0 {
		t.Errorf("reserved square fullness = %v, want 1", fullness["Autocompact buffer"])
	}
	if fullness["Messages"] != 0.025 {
		t.Errorf("content square fullness = %v, want 0.025 (1 / (400 tokens / 10 tokens-per-square))",
			fullness["Messages"])
	}
	if !filled["Autocompact buffer"] {
		t.Error("reserved squares IsFilled = false, want true (fullness 1 >= 0.7)")
	}
	if filled["Free space"] || filled["Messages"] {
		t.Error("free and content squares IsFilled = true, want false (fullness below 0.7)")
	}
}

func TestCB_GridWithoutSquaresHasNoRows(t *testing.T) {
	rows := BuildGrid(nil, 1000)
	if len(rows) != 0 {
		t.Errorf("rows for empty categories = %d, want 0 (row loop stops once squares run out)", len(rows))
	}
}

func TestCB_SystemToolsSkipsMCPWithoutStoppingTheLoop(t *testing.T) {
	e := newTestEngineForBreakdown(t)
	tools := map[string]tool.Tool{}
	want := 0
	for i := range 10 {
		name := fmt.Sprintf("NormalTool%d", i)
		st := &stubTool{name: name, prompt: fmt.Sprintf("prompt %d", i)}
		tools[name] = st
		want += e.estimateSingleTool(st)
	}
	if want == 0 {
		t.Fatal("expected non-zero tool estimates for the baseline")
	}
	for i := range 10 {
		name := fmt.Sprintf("mcp__srv__tool%d", i)
		tools[name] = &stubTool{name: name, prompt: "mcp schema must not be counted here"}
	}
	got := e.estimateSystemTools(tools, nil, nil)
	if got != want {
		t.Errorf("estimateSystemTools = %d, want %d (every non-MCP tool counted, MCP ones skipped)", got, want)
	}
}

func TestCB_AttachmentBucketsByRealType(t *testing.T) {
	// The bucket key is the attachment's real type; repeated types accumulate
	// and an empty type falls back to "unknown" (TS: msg.attachment.type ||
	// 'unknown'). Prompt sizes keep the tokens-desc order unambiguous.
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	const (
		queued1 = "note alpha note beta note gamma note delta note eps note zeta"
		queued2 = "note alpha note beta note gamma"
		doc1    = "document body with a distinct length from the queued notes"
		untyped = "no type set"
	)
	msgs := []types.Message{
		{Role: types.RoleUser,
			Content:    []types.ContentBlock{types.NewTextBlock("msg")},
			Attachment: &types.Attachment{Type: types.AttachmentTypeQueued, Prompt: queued1}},
		{Role: types.RoleUser,
			Content:    []types.ContentBlock{types.NewTextBlock("msg")},
			Attachment: &types.Attachment{Type: types.AttachmentTypeQueued, Prompt: queued2}},
		{Role: types.RoleUser,
			Content:    []types.ContentBlock{types.NewTextBlock("msg")},
			Attachment: &types.Attachment{Type: "doc", Prompt: doc1}},
		// Untyped attachment: the "unknown" fallback bucket.
		{Role: types.RoleUser,
			Content:    []types.ContentBlock{types.NewTextBlock("msg")},
			Attachment: &types.Attachment{Prompt: untyped}},
	}
	e.messages = msgs
	e.ContextTokens = 20_000

	bd := e.ContextBreakdown()
	if bd.MessageBreakdown == nil {
		t.Fatal("MessageBreakdown is nil")
	}
	att := bd.MessageBreakdown.AttachmentsByType
	want := []AttachmentByType{
		{Name: "queued_item", Tokens: e.EstimateTokensCalibrated(queued1) + e.EstimateTokensCalibrated(queued2)},
		{Name: "doc", Tokens: e.EstimateTokensCalibrated(doc1)},
		{Name: "unknown", Tokens: e.EstimateTokensCalibrated(untyped)},
	}
	if !slices.Equal(att, want) {
		t.Errorf("AttachmentsByType = %v, want %v", att, want)
	}
	wantSum := want[0].Tokens + want[1].Tokens + want[2].Tokens
	if bd.MessageBreakdown.AttachmentTokens != wantSum {
		t.Errorf("AttachmentTokens = %d, want %d", bd.MessageBreakdown.AttachmentTokens, wantSum)
	}
}

func TestCB_AttachmentDescendingRegardlessOfArrival(t *testing.T) {
	// Buckets must come out tokens-desc even when arrival order is ascending:
	// dropping the sort would leave the smallest bucket first.
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	const (
		small = "tiny body"
		big   = "much longer attachment body that clearly costs more tokens than the tiny one"
	)
	msgs := []types.Message{
		{Role: types.RoleUser, Attachment: &types.Attachment{Type: "memo", Prompt: small}},
		{Role: types.RoleUser, Attachment: &types.Attachment{Type: "doc", Prompt: big}},
	}
	e.messages = msgs
	e.ContextTokens = 20_000
	bd := e.ContextBreakdown()
	if bd.MessageBreakdown == nil {
		t.Fatal("MessageBreakdown is nil")
	}
	want := []AttachmentByType{
		{Name: "doc", Tokens: e.EstimateTokensCalibrated(big)},
		{Name: "memo", Tokens: e.EstimateTokensCalibrated(small)},
	}
	if got := bd.MessageBreakdown.AttachmentsByType; !slices.Equal(got, want) {
		t.Errorf("AttachmentsByType = %v, want tokens-desc %v", got, want)
	}
}

func TestCB_AttachmentTiesKeepInsertionOrder(t *testing.T) {
	// TS Array.prototype.sort is stable; with equal bucket tokens the display
	// order must follow message arrival, not sort internals.
	e := newTestEngineForBreakdown(t)
	e.SetSystemPrompt("x")
	const shared = "identical prompt body for both buckets"
	msgs := []types.Message{
		{Role: types.RoleUser, Attachment: &types.Attachment{Type: "zeta", Prompt: shared}},
		{Role: types.RoleUser, Attachment: &types.Attachment{Type: "alpha", Prompt: shared}},
	}
	e.messages = msgs
	e.ContextTokens = 20_000
	bd := e.ContextBreakdown()
	if bd.MessageBreakdown == nil {
		t.Fatal("MessageBreakdown is nil")
	}
	tk := e.EstimateTokensCalibrated(shared)
	want := []AttachmentByType{{Name: "zeta", Tokens: tk}, {Name: "alpha", Tokens: tk}}
	if got := bd.MessageBreakdown.AttachmentsByType; !slices.Equal(got, want) {
		t.Errorf("AttachmentsByType = %v, want tie order %v", got, want)
	}
}

// The context panel labels each skill with its true source (bundled renders
// "built-in", matching the agents panel). 2026-12-12: every line was
// hardcoded "plugin", so bundled cua/goal showed as plugin on Windows.
func TestBuildDetails_SkillSourcesFromRegistry(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	skillDir := filepath.Join(tmpDir, ".gbot", "skills", "apps-automation")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("create user skill dir: %v", err)
	}
	skillMD := "---\ndescription: Operate connected SaaS apps\n---\nbody\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatalf("write user SKILL.md: %v", err)
	}

	e := newTestEngineForBreakdown(t)
	reg := skills.NewRegistry(t.TempDir())
	if err := reg.Load(); err != nil {
		t.Fatalf("registry load: %v", err)
	}
	e.sharedDeps = &SharedDeps{SkillReg: reg} // breakdown reads sharedDeps, not slash-dispatch skillReg

	listing := "- goal: Plan-Execute-Review orchestrator\n- apps-automation: Operate connected SaaS apps"
	ds := e.buildDetails(nil, nil, nil, listing, nil, nil, nil)

	if len(ds.skills) != 2 {
		t.Fatalf("skills = %d entries, want 2: %+v", len(ds.skills), ds.skills)
	}
	sourceOf := map[string]string{}
	for _, s := range ds.skills {
		sourceOf[s.Source] += s.Name + " | "
	}
	if !strings.Contains(sourceOf["built-in"], "goal") {
		t.Errorf("bundled skill not labelled built-in: %v", sourceOf)
	}
	if !strings.Contains(sourceOf["user"], "apps-automation") {
		t.Errorf("user skill not labelled user: %v", sourceOf)
	}
}
