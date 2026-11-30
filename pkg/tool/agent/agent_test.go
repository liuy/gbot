package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/tool"
	"github.com/liuy/gbot/pkg/tool/job"
	"github.com/liuy/gbot/pkg/types"
)

// mockTool implements tool.Tool for testing.
type mockTool struct {
	name string
}

func (m *mockTool) Name() string                                { return m.name }
func (m *mockTool) Aliases() []string                           { return nil }
func (m *mockTool) Description(json.RawMessage) (string, error) { return "", nil }
func (m *mockTool) InputSchema() json.RawMessage                { return nil }
func (m *mockTool) Call(context.Context, json.RawMessage, *tool.ToolUseContext) (*tool.ToolResult, error) {
	return nil, nil
}
func (m *mockTool) CheckPermissions(json.RawMessage, *tool.ToolUseContext) types.PermissionResult {
	return types.PermissionAllowDecision{}
}
func (m *mockTool) IsReadOnly(json.RawMessage) bool           { return false }
func (m *mockTool) IsDestructive(json.RawMessage) bool        { return false }
func (m *mockTool) IsConcurrencySafe(json.RawMessage) bool    { return false }
func (m *mockTool) IsEnabled() bool                           { return true }
func (m *mockTool) InterruptBehavior() tool.InterruptBehavior { return tool.InterruptBlock }
func (m *mockTool) Prompt() string                            { return "" }
func (m *mockTool) RenderResult(any) string                   { return "" }

func (m *mockTool) MaxResultSize() int { return 50000 }

func makeTestTools(names ...string) map[string]tool.Tool {
	m := make(map[string]tool.Tool, len(names))
	for _, n := range names {
		m[n] = &mockTool{name: n}
	}
	return m
}

// mockSubEngine implements SubagentEngine for testing.
type mockSubEngine struct {
	runFn    func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error)
	captured []AgentOpts
}

func (m *mockSubEngine) RunAgent(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
	m.captured = append(m.captured, opts)
	if m.runFn != nil {
		return m.runFn(ctx, opts)
	}
	return &types.SubQueryResult{AgentType: opts.AgentType, Content: "ok"}, nil
}

func TestAgentInputParsing(t *testing.T) {
	// Normal JSON
	input := `{"description":"search code","prompt":"find the Query method"}`
	var parsed types.AgentInput
	if err := json.Unmarshal([]byte(input), &parsed); err != nil {
		t.Fatalf("failed to parse valid input: %v", err)
	}
	if parsed.Description != "search code" {
		t.Errorf("Description = %q, want %q", parsed.Description, "search code")
	}
	if parsed.Prompt != "find the Query method" {
		t.Errorf("Prompt = %q, want %q", parsed.Prompt, "find the Query method")
	}
}

func TestAgentInputMissingFields(t *testing.T) {
	// Missing prompt — JSON is valid but Prompt is empty
	badInput := `{"description":"no prompt"}`
	var parsed types.AgentInput
	if err := json.Unmarshal([]byte(badInput), &parsed); err != nil {
		t.Fatalf("unmarshal should not fail on missing optional fields: %v", err)
	}
	if parsed.Prompt != "" {
		t.Errorf("Prompt should be empty, got %q", parsed.Prompt)
	}
}

// An orchestration prompt once omitted subagent_type and the spawn silently
// ran as General, so a "review" task lost Reviewer discipline. The tool must
// reject the omission instead, naming every available type so the retry can
// pick one.
func TestCall_MissingSubagentType_RejectedWithAvailableTypes(t *testing.T) {
	prev := globalLoader
	globalLoader = nil
	defer func() { globalLoader = prev }()

	engineRan := false
	at := New()
	at.SetEngine(&mockSubEngine{runFn: func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		engineRan = true
		return &types.SubQueryResult{AgentType: "General", Content: "ok"}, nil
	}})
	at.SetRegistry(NewAgentRegistry())
	at.SetNotifyFn(func(xml string) {}, func() string { return "" })

	_, err := at.Call(context.Background(), json.RawMessage(`{"description":"test","prompt":"do it"}`), nil)
	if err == nil {
		t.Fatal("Call accepted a missing subagent_type")
	}
	msg := err.Error()
	for _, want := range []string{
		"subagent_type is required",
		"unless fork is true",
		"Available:",
		"General",
		"Explore",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing-type error lacks %q, got: %s", want, msg)
		}
	}

	// The background path must fail before the registry launch: the error
	// reaches the caller synchronously, not as a failed job notification.
	_, err = at.Call(context.Background(), json.RawMessage(`{"description":"test","prompt":"do it","run_in_background":true}`), nil)
	if err == nil {
		t.Fatal("background Call accepted a missing subagent_type")
	}
	if !strings.Contains(err.Error(), "subagent_type is required") {
		t.Errorf("background error = %q, want the missing-type rejection", err.Error())
	}

	if engineRan {
		t.Error("engine must not run when subagent_type is missing")
	}
	if len(at.bgReg.List()) != 0 {
		t.Errorf("registry holds %d agents, want 0 (no launch may happen)", len(at.bgReg.List()))
	}
}

// A missing type with fork:true stays legal — forks inherit the parent role
// and do not select a type.
func TestCall_MissingSubagentType_ForkAllowed(t *testing.T) {
	t.Parallel()
	var captured AgentOpts
	at := New()
	at.SetEngine(&mockSubEngine{runFn: func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		captured = opts
		return &types.SubQueryResult{Content: "ok"}, nil
	}})
	at.SetRegistry(NewAgentRegistry())
	at.SetNotifyFn(func(xml string) {}, func() string { return "" })

	if _, err := at.Call(context.Background(), json.RawMessage(`{"description":"test","prompt":"do it","fork":true}`), nil); err != nil {
		t.Fatalf("fork with no subagent_type must stay allowed: %v", err)
	}
	if captured.AgentType != "fork" {
		t.Errorf("AgentType = %q, want %q (fork inherits the parent role)", captured.AgentType, "fork")
	}
}

// General stays a legal explicit choice — the rule kills only the implicit
// default, not the type.
func TestCall_ExplicitGeneralTypeAllowed(t *testing.T) {
	t.Parallel()
	var captured AgentOpts
	at := New()
	at.SetEngine(&mockSubEngine{runFn: func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		captured = opts
		return &types.SubQueryResult{Content: "ok"}, nil
	}})

	if _, err := at.Call(context.Background(), json.RawMessage(`{"description":"test","prompt":"do it","subagent_type":"General"}`), nil); err != nil {
		t.Fatalf("explicit General must stay allowed: %v", err)
	}
	if captured.AgentType != "General" {
		t.Errorf("AgentType = %q, want %q", captured.AgentType, "General")
	}
}

// A typo'd type (e.g. "reviewr") used to fail deep inside engine RunAgent —
// after the background launch, as a failed notification, with no type list.
// The input layer must reject it up front with the available types.
func TestCall_UnknownSubagentType_RejectedWithAvailableTypes(t *testing.T) {
	prev := globalLoader
	globalLoader = nil
	defer func() { globalLoader = prev }()

	engineRan := false
	at := New()
	at.SetEngine(&mockSubEngine{runFn: func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		engineRan = true
		return &types.SubQueryResult{Content: "ok"}, nil
	}})

	_, err := at.Call(context.Background(), json.RawMessage(`{"description":"test","prompt":"do it","subagent_type":"reviewr"}`), nil)
	if err == nil {
		t.Fatal("Call accepted an unknown subagent_type")
	}
	msg := err.Error()
	for _, want := range []string{
		`unknown subagent_type "reviewr"`,
		"Available:",
		"General",
		"Explore",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("unknown-type error lacks %q, got: %s", want, msg)
		}
	}
	if engineRan {
		t.Error("engine must not run for an unknown subagent_type")
	}

	// Case-insensitive resolution stays legal (the engine's built-in fallback
	// has always accepted "explore").
	if _, err := at.Call(context.Background(), json.RawMessage(`{"description":"test","prompt":"do it","subagent_type":"explore"}`), nil); err != nil {
		t.Errorf("case-insensitive type must stay allowed: %v", err)
	}
}

// subagent_type:"fork" without fork:true used to pass validation and run
// General — GetAgentDefinition maps the string "fork" to the General
// definition, so the spawn only looked like a fork. The validator must
// reject the string and point the caller at the boolean parameter.
func TestCall_ForkStringType_Rejected(t *testing.T) {
	prev := globalLoader
	globalLoader = nil
	defer func() { globalLoader = prev }()

	engineRan := false
	at := New()
	at.SetEngine(&mockSubEngine{runFn: func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		engineRan = true
		return &types.SubQueryResult{Content: "ok"}, nil
	}})
	at.SetRegistry(NewAgentRegistry())
	at.SetNotifyFn(func(xml string) {}, func() string { return "" })

	for _, in := range []string{
		`{"description":"test","prompt":"do it","subagent_type":"fork"}`,
		`{"description":"test","prompt":"do it","subagent_type":"fork","run_in_background":true}`,
	} {
		_, err := at.Call(context.Background(), json.RawMessage(in), nil)
		if err == nil {
			t.Fatalf("Call accepted the fork string as a type: %s", in)
		}
		for _, want := range []string{
			"fork is a boolean parameter, not a type",
			"set fork:true or choose a real subagent_type",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("fork-string error lacks %q, got: %s", want, err.Error())
			}
		}
	}
	if engineRan {
		t.Error("engine must not run when subagent_type is the fork string")
	}
	if len(at.bgReg.List()) != 0 {
		t.Errorf("registry holds %d agents, want 0 (no launch may happen)", len(at.bgReg.List()))
	}
}

// fork:true plus a non-empty subagent_type is contradictory input: the fork
// inherits the parent conversation, a subagent_type starts a fresh agent —
// the fork path used to quietly prefer the type and discard the fork
// semantics. run_in_background stays orthogonal and combines legally with
// either form.
func TestCall_ForkWithSubagentType_Rejected(t *testing.T) {
	t.Parallel()
	engineRan := false
	at := New()
	at.SetEngine(&mockSubEngine{runFn: func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		engineRan = true
		return &types.SubQueryResult{Content: "ok"}, nil
	}})
	at.SetRegistry(NewAgentRegistry())
	at.SetNotifyFn(func(xml string) {}, func() string { return "" })

	for _, in := range []string{
		`{"description":"test","prompt":"do it","fork":true,"subagent_type":"Explore"}`,
		`{"description":"test","prompt":"do it","fork":true,"run_in_background":true,"subagent_type":"General"}`,
	} {
		_, err := at.Call(context.Background(), json.RawMessage(in), nil)
		if err == nil {
			t.Fatalf("Call accepted fork plus subagent_type: %s", in)
		}
		if !strings.Contains(err.Error(), "pass either fork or subagent_type, not both") {
			t.Errorf("error = %q, want the either-or rejection for %s", err.Error(), in)
		}
	}
	if engineRan {
		t.Error("engine must not run when fork and subagent_type are both set")
	}
	if len(at.bgReg.List()) != 0 {
		t.Errorf("registry holds %d agents, want 0 (no launch may happen)", len(at.bgReg.List()))
	}
}
func TestCallFactoryError(t *testing.T) {
	factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		return nil, fmt.Errorf("engine crashed: out of memory")
	}

	_ = makeTestTools("Bash")
	at := New()
	at.SetEngine(&mockSubEngine{runFn: factory})

	input := json.RawMessage(`{"description":"test","prompt":"do it","subagent_type":"General"}`)
	_, err := at.Call(context.Background(), input, nil)
	if err == nil {
		t.Fatal("expected error when factory returns error")
	}
	if !strings.Contains(err.Error(), "sub-agent execution failed") {
		t.Errorf("error should mention 'sub-agent execution failed', got: %v", err)
	}
}

func TestResultExtractionNormal(t *testing.T) {
	messages := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("search")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("found it")}},
	}

	startTime := time.Now().Add(-1 * time.Second) // REAL-TIME: startTime for FinalizeResult
	result := FinalizeResult(messages, "General", startTime, types.Usage{InputTokens: 100, OutputTokens: 50}, 0)

	if result.Content != "found it" {
		t.Errorf("Content = %q, want %q", result.Content, "found it")
	}
	if result.AgentType != "General" {
		t.Errorf("AgentType = %q, want %q", result.AgentType, "General")
	}
	if result.TotalTokens != 150 {
		t.Errorf("TotalTokens = %d, want 150", result.TotalTokens)
	}
}

func TestResultExtractionFallback(t *testing.T) {
	// Last assistant has only tool_use (no text), previous has text
	messages := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("search")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewTextBlock("found something"),
			types.NewToolUseBlock("id1", "Read", json.RawMessage(`{}`)),
		}},
		{Role: types.RoleUser, Content: []types.ContentBlock{
			types.NewToolResultBlock("id1", json.RawMessage(`"file content"`), false),
		}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewToolUseBlock("id2", "Grep", json.RawMessage(`{}`)),
		}},
	}

	startTime := time.Now().Add(-2 * time.Second) // REAL-TIME: startTime for FinalizeResult
	result := FinalizeResult(messages, "Explore", startTime, types.Usage{InputTokens: 200, OutputTokens: 100}, 2)

	// Should walk backward and find "found something" from the first assistant
	if result.Content != "found something" {
		t.Errorf("Content = %q, want %q (backward walk fallback)", result.Content, "found something")
	}
	if result.AgentType != "Explore" {
		t.Errorf("AgentType = %q, want %q", result.AgentType, "Explore")
	}
	if result.TotalToolUseCount != 2 {
		t.Errorf("TotalToolUseCount = %d, want 2", result.TotalToolUseCount)
	}
}

func TestResultExtractionNoText(t *testing.T) {
	// All messages have no text — pure tool_use scenario
	messages := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("search")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewToolUseBlock("id1", "Grep", json.RawMessage(`{}`)),
		}},
	}

	startTime := time.Now() // REAL-TIME: startTime for FinalizeResult
	result := FinalizeResult(messages, "Plan", startTime, types.Usage{}, 1)

	if !strings.Contains(result.Content, "no text output") {
		t.Errorf("Content should mention 'no text output', got %q", result.Content)
	}
}

// Legacy: engine no longer places the interrupt marker on user messages;
// FinalizeResult's scan-all behavior is preserved for backward compatibility
// with persisted sessions created before the unified-interrupt refactor.
func TestResultExtractionInterruptOnUserMessage(t *testing.T) {
	// Sub-agent was interrupted — interrupt marker is on user message (tool_result).
	// FinalizeResult should detect it and return interrupted message, not "completed".
	messages := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("search")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewToolUseBlock("id1", "Read", json.RawMessage(`{}`)),
		}},
		{Role: types.RoleUser, Content: []types.ContentBlock{
			types.NewToolResultBlock("id1", json.RawMessage(`"file contents"`), false),
			types.NewTextBlock(types.InterruptMessage),
		}},
	}

	startTime := time.Now() // REAL-TIME: startTime for FinalizeResult
	result := FinalizeResult(messages, "Plan", startTime, types.Usage{}, 1)

	if strings.Contains(result.Content, "completed") {
		t.Errorf("should not say 'completed' when interrupted, got: %q", result.Content)
	}
	if !strings.Contains(result.Content, "interrupted") {
		t.Errorf("Content should mention 'interrupted', got: %q", result.Content)
	}
}

func TestResultExtractionInterruptOnAssistantMessage(t *testing.T) {
	// Sub-agent interrupted mid-stream — interrupt on assistant message.
	messages := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("search")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewTextBlock("Let me check"),
			types.NewTextBlock(types.InterruptMessage),
		}},
	}

	startTime := time.Now() // REAL-TIME: startTime for FinalizeResult
	result := FinalizeResult(messages, "Explore", startTime, types.Usage{}, 0)

	// Should return the text content found ("Let me check[Request interrupted by user]")
	if !strings.Contains(result.Content, "Let me check") {
		t.Errorf("should contain text content, got: %q", result.Content)
	}
	if !strings.Contains(result.Content, types.InterruptMessage) {
		t.Errorf("should contain interrupt marker, got: %q", result.Content)
	}
}

func TestCallNilFactory(t *testing.T) {
	at := New() // No SetFactory called

	input := json.RawMessage(`{"description":"test","prompt":"do something"}`)
	_, err := at.Call(context.Background(), input, nil)
	if err == nil {
		t.Fatal("expected error when factory is nil")
	}
	if !strings.Contains(err.Error(), "agent tool not initialized") {
		t.Errorf("error should mention 'not initialized', got: %v", err)
	}
}

func TestCall_InvalidAgentType_FallsBackToEmpty(t *testing.T) {
	t.Parallel()
	mockEng := &mockSubEngine{}
	at := New()
	at.SetEngine(mockEng)

	input := json.RawMessage(`{"description":"test","prompt":"do","subagent_type":"General"}`)
	_, err := at.Call(context.Background(), input, nil)
	if err != nil {
		t.Fatalf("Call returned unexpected error: %v", err)
	}
	// Engine handles agent def; Call just passes the value through
}

// TestCallPassesToolUseID is a regression test: when the LLM invokes the
// Agent tool, the parent tool_use_id (from ToolUseContext.ToolUseID) must
// be forwarded to engine.RunAgent via AgentOpts.ParentToolUseID.
//
// Without it, NewSubEngine skips wiring the taggedDispatcher, and every
// sub-agent event (text_delta, tool_start, tool_end, ...) dispatched inside
// the sub-engine is dropped on the floor. Symptom: the Agent tool card in
// the TUI shows no progress while the sub-agent runs; only the final result
// appears. See taggedDispatcher guard in engine.NewSubEngine:
//
//	if e.dispatcher != nil && opts.ParentToolUseID != "" { ... }
//
// Fork path (callFork) already forwards this; the non-fork path used to
// forget it.
func TestCallPassesToolUseID(t *testing.T) {
	var capturedOpts AgentOpts
	factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		capturedOpts = opts
		return &types.SubQueryResult{
			AgentType: "General",
			Content:   "done",
		}, nil
	}

	_ = makeTestTools("Bash", "Read")
	at := New()
	at.SetEngine(&mockSubEngine{runFn: factory})

	input := json.RawMessage(`{"description":"test","prompt":"do it","subagent_type":"General"}`)
	tctx := &tool.ToolUseContext{
		ToolUseID: "call_abc123",
	}
	result, err := at.Call(context.Background(), input, tctx)
	if err != nil {
		t.Fatalf("Call returned error: %v", err)
	}
	if result == nil {
		t.Fatal("result is nil")
	}

	// The critical assertion: factory must receive ParentToolUseID.
	// Without this, NewSubEngine's taggedDispatcher is never wired and
	// sub-agent events never reach the parent TUI tool card.
	if capturedOpts.ParentToolUseID != "call_abc123" {
		t.Errorf("AgentOpts.ParentToolUseID = %q, want %q (from ToolUseContext.ToolUseID)",
			capturedOpts.ParentToolUseID, "call_abc123")
	}
}
func TestInterfaceCompliance(t *testing.T) {
	// Verify AgentTool satisfies tool.Tool interface
	var _ tool.Tool = New()
}

func TestName(t *testing.T) {
	at := New()
	if got := at.Name(); got != "Agent" {
		t.Errorf("Name() = %q, want %q", got, "Agent")
	}
}

func TestAliases(t *testing.T) {
	at := New()
	if got := at.Aliases(); got != nil {
		t.Errorf("Aliases() = %v, want nil", got)
	}
}

func TestInputSchema(t *testing.T) {
	at := New()
	schema := at.InputSchema()
	if len(schema) == 0 {
		t.Fatal("InputSchema() returned empty")
	}
	// Verify it's valid JSON containing expected fields
	var parsed map[string]any
	if err := json.Unmarshal(schema, &parsed); err != nil {
		t.Fatalf("InputSchema() is not valid JSON: %v", err)
	}
	props, ok := parsed["properties"].(map[string]any)
	if !ok {
		t.Fatal("InputSchema() missing properties")
	}
	if _, ok := props["description"]; !ok {
		t.Error("InputSchema() missing description property")
	}
	if _, ok := props["prompt"]; !ok {
		t.Error("InputSchema() missing prompt property")
	}
}

// The model param is gone: the sonnet/opus/haiku enum was a Claude Code port
// artifact whose tier resolution sent composite strings to the parent
// provider. The schema must stop advertising it entirely.
func TestInputSchema_NoModelProperty(t *testing.T) {
	at := New()
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(at.InputSchema(), &schema); err != nil {
		t.Fatalf("unmarshal InputSchema: %v", err)
	}
	if _, ok := schema.Properties["model"]; ok {
		t.Error("schema properties contain \"model\", want it removed")
	}
	for _, r := range schema.Required {
		if r == "model" {
			t.Error("schema required contains \"model\", want it removed")
		}
	}
}

// The schema must tell the LLM the omission is fatal — the old "Agent type to
// use" phrasing left the parameter looking optional, which is exactly how the
// silent General default kept surviving.
func TestInputSchema_SubagentTypeDocumentedAsRequired(t *testing.T) {
	at := New()
	var schema struct {
		Properties map[string]struct {
			Description string `json:"description"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(at.InputSchema(), &schema); err != nil {
		t.Fatalf("unmarshal InputSchema: %v", err)
	}
	desc, ok := schema.Properties["subagent_type"]
	if !ok {
		t.Fatal("InputSchema has no subagent_type property")
	}
	for _, want := range []string{"Required unless fork is true", "error"} {
		if !strings.Contains(desc.Description, want) {
			t.Errorf("subagent_type description lacks %q, got: %q", want, desc.Description)
		}
	}
}

func TestPermissionMethods(t *testing.T) {
	at := New()
	input := json.RawMessage(`{}`)

	if got := at.CheckPermissions(input, nil); got.Behavior() != types.BehaviorAllow {
		t.Errorf("CheckPermissions() = %v, want allow", got)
	}
	if got := at.IsReadOnly(input); got != false {
		t.Errorf("IsReadOnly() = %v, want false", got)
	}
	if got := at.IsDestructive(input); got != false {
		t.Errorf("IsDestructive() = %v, want false", got)
	}
	if got := at.IsConcurrencySafe(input); got != true {
		t.Errorf("IsConcurrencySafe() = %v, want true", got)
	}
	if got := at.IsEnabled(); got != true {
		t.Errorf("IsEnabled() = %v, want true", got)
	}
	if got := at.InterruptBehavior(); got != tool.InterruptBlock {
		t.Errorf("InterruptBehavior() = %v, want InterruptBlock", got)
	}
	if got := at.MaxResultSize(); got != 100000 {
		t.Errorf("MaxResultSize() = %d, want 100000", got)
	}
}

func TestSetMcpConnect(t *testing.T) {
	at := New()
	var fn McpConnectFunc = func(ctx context.Context, name string, specs []json.RawMessage) (*McpConnectResult, error) {
		return nil, nil
	}
	at.SetMcpConnect(fn)
	// McpConnect flows via Runner() → AgentOpts → Engine.RunAgent.
}

func TestJobAdapter_NilForkReg(t *testing.T) {
	at := New()
	if got := at.JobAdapter(); got != nil {
		t.Error("JobAdapter() should return nil when bgReg is nil")
	}
}

func TestJobAdapter_NonNilForkReg(t *testing.T) {
	at := New()
	at.SetRegistry(NewAgentRegistry())
	at.SetNotifyFn(func(string) {}, func() string { return "" })
	if got := at.JobAdapter(); got == nil {
		t.Error("JobAdapter() should return non-nil when bgReg is set")
	}
}

func TestBackgroundAgentJobAdapter_Prefix(t *testing.T) {
	reg := NewAgentRegistry()
	a := NewBackgroundAgentJobAdapter(reg)
	if got := a.Prefix(); got != "agent-" {
		t.Errorf("Prefix() = %q, want %q", got, "agent-")
	}
}

func TestRenderResultNonSubQueryResult(t *testing.T) {
	at := New()
	// Pass a non-*SubQueryResult type — should fall through to json.Marshal
	result := at.RenderResult(map[string]string{"key": "value"})
	if !strings.Contains(result, "key") {
		t.Errorf("RenderResult for non-SubQueryResult should contain JSON, got %q", result)
	}
}

func TestRenderResult_JSONRawMessage(t *testing.T) {
	at := New()
	// Resume path: array-form wire wrapping a SubQueryResult.
	inner := `{"content":"Found 3 files matching the pattern","usage":{"input_tokens":100,"output_tokens":50}}`
	textBytes, _ := json.Marshal(inner)
	raw := json.RawMessage(`[{"type":"text","text":` + string(textBytes) + `}]`)
	v, err := at.DecodeResult(raw)
	if err != nil {
		t.Fatalf("DecodeResult failed: %v", err)
	}
	got := at.RenderResult(v)
	if !strings.Contains(got, "Found 3 files") {
		t.Errorf("RenderResult(decoded) should contain result content, got: %q", got)
	}
	// Must NOT show raw JSON keys like "usage"
	if strings.Contains(got, `"usage"`) {
		t.Errorf("RenderResult should not show raw JSON, got: %q", got)
	}
}

func TestAgent_DecodeResult_RejectsBareStruct(t *testing.T) {
	t.Parallel()

	at := New()
	_, err := at.DecodeResult(json.RawMessage(`{"content":"x"}`))
	if err == nil {
		t.Error("DecodeResult must reject bare struct form")
	}
}

func TestPrompt(t *testing.T) {
	at := New()
	prompt := at.Prompt()
	if prompt == "" {
		t.Fatal("Prompt() returned empty string")
	}
	// Without a Loader initialized, ListAgentDefinitions returns only the
	// hardcoded General/Explore agents. Bundled Planner/Executor/Reviewer
	// appear once the Loader is initialized (see loader_test.go).
	for _, name := range []string{"General", "Explore"} {
		if !strings.Contains(prompt, name) {
			t.Errorf("Prompt() should contain %q", name)
		}
	}
}

func TestFormatAgentLine(t *testing.T) {
	def := &types.AgentDefinition{
		AgentType:       "Test",
		WhenToUse:       "Test agent",
		Tools:           []string{"Read", "Bash"},
		DisallowedTools: nil,
	}
	line := FormatAgentLine(def)
	if !strings.Contains(line, "Test") {
		t.Errorf("formatAgentLine should contain agent type, got %q", line)
	}
	if !strings.Contains(line, "Read, Bash") {
		t.Errorf("formatAgentLine should contain tools, got %q", line)
	}
}

func TestGetToolsDescription_AllowlistAndDenylist(t *testing.T) {
	// Both allowlist and denylist — effective tools = allowlist minus denylist
	def := &types.AgentDefinition{
		Tools:           []string{"Read", "Bash", "Grep"},
		DisallowedTools: []string{"Bash"},
	}
	got := getToolsDescription(def)
	if got != "Read, Grep" {
		t.Errorf("getToolsDescription(allow+deny) = %q, want %q", got, "Read, Grep")
	}
}

func TestGetToolsDescription_AllowlistOnly(t *testing.T) {
	def := &types.AgentDefinition{
		Tools:           []string{"Read", "Bash"},
		DisallowedTools: nil,
	}
	got := getToolsDescription(def)
	if got != "Read, Bash" {
		t.Errorf("getToolsDescription(allowlist only) = %q, want %q", got, "Read, Bash")
	}
}

func TestGetToolsDescription_DenylistOnly(t *testing.T) {
	def := &types.AgentDefinition{
		Tools:           nil,
		DisallowedTools: []string{"Edit", "Write"},
	}
	got := getToolsDescription(def)
	if got != "All tools except Edit, Write" {
		t.Errorf("getToolsDescription(denylist only) = %q, want %q", got, "All tools except Edit, Write")
	}
}

func TestGetToolsDescription_Neither(t *testing.T) {
	def := &types.AgentDefinition{
		Tools:           nil,
		DisallowedTools: nil,
	}
	got := getToolsDescription(def)
	if got != "All tools" {
		t.Errorf("getToolsDescription(neither) = %q, want %q", got, "All tools")
	}
}

func TestGetToolsDescription_AllowlistEmptyAfterDenylist(t *testing.T) {
	// All allowed tools are also disallowed → returns "None"
	def := &types.AgentDefinition{
		Tools:           []string{"Edit"},
		DisallowedTools: []string{"Edit"},
	}
	got := getToolsDescription(def)
	if got != "None" {
		t.Errorf("getToolsDescription(empty after deny) = %q, want %q", got, "None")
	}
}

func TestModelInheritResolvedToEmpty(t *testing.T) {
	// All built-in agents have Model="inherit", which must be resolved to ""
	// before passing to the factory. Otherwise NewSubEngine treats "inherit"
	// as a literal model name and passes it to the API.
	var capturedOpts AgentOpts
	factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		capturedOpts = opts
		return &types.SubQueryResult{Content: "done"}, nil
	}

	_ = makeTestTools("Bash")
	at := New()
	at.SetEngine(&mockSubEngine{runFn: factory})

	// No model specified → agentDef.Model="inherit" → should resolve to ""
	input := json.RawMessage(`{"description":"test","prompt":"do it","subagent_type":"General"}`)
	_, err := at.Call(context.Background(), input, nil)
	if err != nil {
		t.Fatalf("Call returned error: %v", err)
	}
	if capturedOpts.Model != "" {
		t.Errorf("Model = %q, want %q (inherit should resolve to empty for parent inheritance)", capturedOpts.Model, "")
	}
}

func TestFilterToolsForAgent_GlobalDisallowed(t *testing.T) {
	// Temporarily add a global disallowed tool
	orig := AllAgentDisallowedTools
	AllAgentDisallowedTools = map[string]bool{"Bash": true}
	defer func() { AllAgentDisallowedTools = orig }()

	allTools := makeTestTools("Read", "Bash", "Grep")
	def := &types.AgentDefinition{}
	filtered := FilterToolsForAgent(allTools, def)

	if _, ok := filtered["Bash"]; ok {
		t.Error("filtered should not contain globally disallowed tool Bash")
	}
	if _, ok := filtered["Read"]; !ok {
		t.Error("filtered should still contain Read")
	}
}

// ---------------------------------------------------------------------------
// Fork agent tests
// ---------------------------------------------------------------------------

func TestCallFork_LaunchesInBackground(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var capturedOpts AgentOpts
	factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		mu.Lock()
		capturedOpts = opts
		mu.Unlock()
		return &types.SubQueryResult{Content: "fork done", AgentType: "fork"}, nil
	}

	_ = makeTestTools("Bash", "Read")
	at := New()
	at.SetEngine(&mockSubEngine{runFn: factory})
	at.SetRegistry(NewAgentRegistry())
	at.SetNotifyFn(func(xml string) {}, func() string { return "" })

	input := json.RawMessage(`{"description":"bg task","prompt":"search code","fork":true,"run_in_background":true}`)
	result, err := at.Call(context.Background(), input, &tool.ToolUseContext{ToolUseID: "call_fork_1"})
	if err != nil {
		t.Fatalf("Call returned error: %v", err)
	}

	sqr, ok := result.Data.(*types.SubQueryResult)
	if !ok {
		t.Fatalf("result.Data = %T, want *SubQueryResult", result.Data)
	}
	if !sqr.AsyncLaunched {
		t.Error("AsyncLaunched should be true for fork agent")
	}
	if sqr.AgentType != "fork" {
		t.Errorf("AgentType = %q, want %q", sqr.AgentType, "fork")
	}
	if sqr.AgentID == "" {
		t.Error("AgentID should not be empty")
	}
	if want := fmt.Sprintf("Fork agent %q launched in background", sqr.AgentID); sqr.Content != want {
		t.Errorf("Content = %q, want %q", sqr.Content, want)
	}

	// Wait for fork agent to complete via registry
	at.bgReg.Wait(sqr.AgentID)

	// Verify factory received fork messages
	mu.Lock()
	opts := capturedOpts
	mu.Unlock()

	if len(opts.ForkMessages) == 0 {
		t.Error("factory should receive non-empty ForkMessages")
	}
	if opts.AgentType != "fork" {
		t.Errorf("AgentType = %q, want %q", opts.AgentType, "fork")
	}
	if opts.MaxTurns != 200 {
		t.Errorf("MaxTurns = %d, want 200", opts.MaxTurns)
	}
}

// name does NOT select an agent type — name is only a display label (TUI +
// completion notification); addressing is by ID via the message tool. With
// fork set the spawned AgentType stays "fork" whatever the name says.
func TestCallFork_AgentTypeName(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var capturedOpts AgentOpts
	factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		mu.Lock()
		capturedOpts = opts
		mu.Unlock()
		return &types.SubQueryResult{Content: "ok"}, nil
	}

	_ = makeTestTools("Bash")
	at := New()
	at.SetEngine(&mockSubEngine{runFn: factory})
	at.SetRegistry(NewAgentRegistry())
	at.SetNotifyFn(func(xml string) {}, func() string { return "" })

	input := json.RawMessage(`{"description":"audit","prompt":"check","fork":true,"run_in_background":true,"name":"ship-audit"}`)
	result, err := at.Call(context.Background(), input, &tool.ToolUseContext{ToolUseID: "call_audit"})
	if err != nil {
		t.Fatalf("Call returned error: %v", err)
	}
	sqr := result.Data.(*types.SubQueryResult)
	at.bgReg.Wait(sqr.AgentID)

	mu.Lock()
	opts := capturedOpts
	mu.Unlock()
	if opts.AgentType != "fork" {
		t.Errorf("AgentType = %q, want %q (name is a display label, not a type)", opts.AgentType, "fork")
	}
}

func TestCallFork_RecursiveGuard(t *testing.T) {
	t.Parallel()
	at := New()
	mockEng := &mockSubEngine{runFn: func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		return &types.SubQueryResult{}, nil
	}}
	at.SetEngine(mockEng)
	at.SetNotifyFn(func(xml string) {}, func() string { return "" })

	input := json.RawMessage(`{"description":"nested","prompt":"do it","fork":true,"run_in_background":true}`)

	// Simulate being inside a fork child (messages contain fork-boilerplate)
	tctx := &tool.ToolUseContext{
		ToolUseID: "call_nested",
		Messages: []types.Message{
			{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("<fork-boilerplate>STOP</fork-boilerplate>")}},
		},
	}

	_, err := at.Call(context.Background(), input, tctx)
	if err == nil {
		t.Fatal("expected error for recursive fork")
	}
	if !strings.Contains(err.Error(), "cannot spawn agents from within a fork agent") {
		t.Errorf("error = %q, want mention of recursive fork", err.Error())
	}
}

func TestCallFork_NotificationDelivered(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var notifications []string

	factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		return &types.SubQueryResult{
			Content:         "search complete",
			TotalDurationMs: 500,
			TotalTokens:     1000,
		}, nil
	}

	_ = makeTestTools("Bash")
	at := New()
	at.SetEngine(&mockSubEngine{runFn: factory})
	at.SetRegistry(NewAgentRegistry())
	at.SetNotifyFn(
		func(xml string) {
			mu.Lock()
			defer mu.Unlock()
			notifications = append(notifications, xml)
		},
		func() string { return "system prompt" },
	)

	input := json.RawMessage(`{"description":"bg search","prompt":"find TODOs","fork":true,"run_in_background":true}`)
	result, _ := at.Call(context.Background(), input, &tool.ToolUseContext{ToolUseID: "call_notif"})

	// Wait for fork to complete via registry
	sqr := result.Data.(*types.SubQueryResult)
	at.bgReg.Wait(sqr.AgentID)

	mu.Lock()
	defer mu.Unlock()
	if len(notifications) != 1 {
		t.Fatalf("expected 1 notification, got %d", len(notifications))
	}
	if !strings.Contains(notifications[0], "<job-notification>") {
		t.Errorf("notification should contain <job-notification>, got %q", notifications[0])
	}
	if !strings.Contains(notifications[0], "search complete") {
		t.Errorf("notification should contain result content, got %q", notifications[0])
	}
}

// Bare SetNotifyFn must not mint a registry: background and fork spawns stay
// rejected until SetRegistry injects one, so a half-wired tool cannot fork
// ids off a private counter.
func TestSetNotifyFn_DoesNotCreateRegistry(t *testing.T) {
	t.Parallel()
	at := New()
	if at.bgReg != nil {
		t.Fatal("bgReg should be nil before SetNotifyFn")
	}
	at.SetNotifyFn(func(xml string) {}, func() string { return "" })
	if at.bgReg != nil {
		t.Error("bgReg should stay nil after bare SetNotifyFn — only SetRegistry sets it")
	}
}

func TestCallFork_NoForkWithoutSetNotifyFn(t *testing.T) {
	t.Parallel()
	at := New()
	mockEng := &mockSubEngine{runFn: func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		return &types.SubQueryResult{}, nil
	}}
	at.SetEngine(mockEng)
	// SetNotifyFn NOT called — fork not enabled

	input := json.RawMessage(`{"description":"bg","prompt":"do it","fork":true,"run_in_background":true}`)
	_, err := at.Call(context.Background(), input, nil)
	if err == nil {
		t.Fatal("expected error when fork=true but SetNotifyFn not called")
	}
	if !strings.Contains(err.Error(), "fork mode is not available") {
		t.Errorf("error = %q, want mention of fork mode not available", err.Error())
	}
}

// ---------------------------------------------------------------------------
// FormatWireBlocks tests
// ---------------------------------------------------------------------------

func TestFormatWireBlocks_ExploreUniformTrailer(t *testing.T) {
	at := New()
	result := &types.SubQueryResult{
		AgentType:         "Explore",
		Content:           "found 3 files",
		TotalDurationMs:   500,
		TotalTokens:       1000,
		TotalToolUseCount: 2,
	}
	blocks := at.FormatWireBlocks(result)
	if len(blocks) != 1 {
		t.Fatalf("len(blocks) = %d, want 1", len(blocks))
	}
	if blocks[0].Type != types.ContentTypeText {
		t.Fatalf("blocks[0].Type = %q, want %q", blocks[0].Type, types.ContentTypeText)
	}
	if blocks[0].Text != "found 3 files\n1.0k tok · 2 tools · 0s" {
		t.Errorf("Explore result should carry the uniform usage trailer, got %q", blocks[0].Text)
	}
}

func TestFormatWireBlocks_PlanUniformTrailer(t *testing.T) {
	at := New()
	result := &types.SubQueryResult{
		AgentType:         "Plan",
		Content:           "implementation plan",
		TotalDurationMs:   800,
		TotalTokens:       2000,
		TotalToolUseCount: 3,
	}
	blocks := at.FormatWireBlocks(result)
	if len(blocks) != 1 {
		t.Fatalf("len(blocks) = %d, want 1", len(blocks))
	}
	if blocks[0].Type != types.ContentTypeText {
		t.Fatalf("blocks[0].Type = %q, want %q", blocks[0].Type, types.ContentTypeText)
	}
	if blocks[0].Text != "implementation plan\n2.0k tok · 3 tools · 0s" {
		t.Errorf("Plan result should carry the uniform usage trailer, got %q", blocks[0].Text)
	}
}

func TestFormatWireBlocks_GeneralAgent(t *testing.T) {
	at := New()
	result := &types.SubQueryResult{
		AgentType:         "General",
		Content:           "task done",
		TotalDurationMs:   1000,
		TotalTokens:       5000,
		TotalToolUseCount: 5,
	}
	blocks := at.FormatWireBlocks(result)
	if len(blocks) != 1 {
		t.Fatalf("len(blocks) = %d, want 1", len(blocks))
	}
	if blocks[0].Type != types.ContentTypeText {
		t.Fatalf("blocks[0].Type = %q, want %q", blocks[0].Type, types.ContentTypeText)
	}
	if !strings.Contains(blocks[0].Text, "task done") {
		t.Errorf("should contain content, got %q", blocks[0].Text)
	}
	if blocks[0].Text != "task done\n5.0k tok · 5 tools · 1s" {
		t.Errorf("General agent should append one-line usage trailer, got %q", blocks[0].Text)
	}
	if strings.Contains(blocks[0].Text, "agentId:") {
		t.Errorf("General without AgentID should not have agentId hint, got %q", blocks[0].Text)
	}
}

func TestFormatWireBlocks_SyncResultNoAgentIdHint(t *testing.T) {
	at := New()
	result := &types.SubQueryResult{
		AgentID:           "fork-1",
		AgentType:         "General",
		Content:           "completed",
		TotalDurationMs:   2000,
		TotalTokens:       3000,
		TotalToolUseCount: 1,
	}
	blocks := at.FormatWireBlocks(result)
	if len(blocks) != 1 {
		t.Fatalf("len(blocks) = %d, want 1", len(blocks))
	}
	// "addressable while running" is an empty promise for a finished agent:
	// the sync result never carries the agentId hint.
	if strings.Contains(blocks[0].Text, "agentId:") {
		t.Errorf("sync result must not contain an agentId hint, got %q", blocks[0].Text)
	}
	if blocks[0].Text != "completed\n3.0k tok · 1 tools · 2s" {
		t.Errorf("sync result should be content + usage trailer only, got %q", blocks[0].Text)
	}
}

func TestFormatWireBlocks_AsyncLaunched(t *testing.T) {
	at := New()
	result := &types.SubQueryResult{
		AgentID:       "fork-2",
		AgentType:     "fork",
		Content:       `Fork agent "fork-2" launched in background`,
		AsyncLaunched: true,
	}
	blocks := at.FormatWireBlocks(result)
	if len(blocks) != 1 {
		t.Fatalf("len(blocks) = %d, want 1", len(blocks))
	}
	if blocks[0].Text != `Fork agent "fork-2" launched in background` {
		t.Errorf("async-launched should return only content, got %q", blocks[0].Text)
	}
}

func TestFormatWireBlocks_ExploreWithAgentIDNoHint(t *testing.T) {
	at := New()
	result := &types.SubQueryResult{
		AgentID:           "fork-3",
		AgentType:         "Explore",
		Content:           "search results",
		TotalDurationMs:   300,
		TotalTokens:       500,
		TotalToolUseCount: 1,
	}
	blocks := at.FormatWireBlocks(result)
	if len(blocks) != 1 {
		t.Fatalf("len(blocks) = %d, want 1", len(blocks))
	}
	if strings.Contains(blocks[0].Text, "agentId:") {
		t.Errorf("sync result must not contain an agentId hint, got %q", blocks[0].Text)
	}
	if blocks[0].Text != "search results\n500 tok · 1 tools · 0s" {
		t.Errorf("result with AgentID should be content + uniform trailer, got %q", blocks[0].Text)
	}
}

func TestFormatWireBlocks_NonSubQueryResult(t *testing.T) {
	at := New()
	blocks := at.FormatWireBlocks("plain string")
	if len(blocks) != 1 {
		t.Fatalf("len(blocks) = %d, want 1", len(blocks))
	}
	if blocks[0].Type != types.ContentTypeText {
		t.Fatalf("blocks[0].Type = %q, want %q", blocks[0].Type, types.ContentTypeText)
	}
	// Should fallback to JSON marshaling
	if !strings.Contains(blocks[0].Text, "plain string") {
		t.Errorf("non-SubQueryResult should be JSON-marshaled, got %q", blocks[0].Text)
	}
}

func TestFormatUsageTokens(t *testing.T) {
	cases := []struct {
		n    int
		want string
	}{
		{0, "0"},
		{999, "999"},
		{1000, "1.0k"},
		{84800, "84.8k"},
		{999999, "1000.0k"},
		{1000000, "1.0m"},
		{1500000, "1.5m"},
		// Huge magnitudes make an off-by-one in the 1e6 divisor visible at
		// one decimal place.
		{100000000000, "100000.0m"},
	}
	for _, c := range cases {
		if got := formatUsageTokens(c.n); got != c.want {
			t.Errorf("formatUsageTokens(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}

func TestFormatUsageDuration(t *testing.T) {
	cases := []struct {
		ms   int64
		want string
	}{
		{0, "0s"},
		{500, "0s"},
		{42000, "42s"},
		{59999, "59s"},
		{60000, "1m"},
		// 119999 crosses a minute boundary only when divided by 59999, and
		// 3599999 lands in the h-branch only when the bound is 3599999.
		{119999, "1m"},
		{1920000, "32m"},
		{3599000, "59m"},
		{3599999, "59m"},
		{3600000, "1.0h"},
		{5040000, "1.4h"},
		// Huge magnitude makes an off-by-one in the 3.6e6 divisor visible at
		// one decimal place.
		{2000000000000, "555555.6h"},
	}
	for _, c := range cases {
		if got := formatUsageDuration(c.ms); got != c.want {
			t.Errorf("formatUsageDuration(%d) = %q, want %q", c.ms, got, c.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Step 4: User context injection + <env> block system prompt tests
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Step 6: Skill preloading integration tests
// ---------------------------------------------------------------------------

func TestCall_SkillPreloading_Integration(t *testing.T) {
	// Test the full skill loading pipeline with types.SkillCommand directly.
	// File loading is handled by skills.Registry, tested in pkg/skills/.
	// (Call() integration tested separately via TestCall_SkillPreloading_EmptySkills)
	allSkills := []types.SkillCommand{
		{Name: "commit", Content: "# Commit Skill\nCreate atomic commits"},
		{Name: "review", Content: "# Review Skill\nReview code quality"},
	}

	resolved := ResolveSkillNames([]string{"commit", "review"}, allSkills, "General")
	if len(resolved) != 2 {
		t.Fatalf("ResolveSkillNames should resolve 2, got %d", len(resolved))
	}

	msgs := BuildSkillMessages(resolved)
	if len(msgs) != 2 {
		t.Fatalf("BuildSkillMessages should produce 2 messages, got %d", len(msgs))
	}

	// Verify message structure
	for i, msg := range msgs {
		if msg.Role != types.RoleUser {
			t.Errorf("msg[%d].Role = %q, want %q", i, msg.Role, types.RoleUser)
		}
		text := msg.Content[0].Text
		if !strings.Contains(text, "<command-message>") {
			t.Errorf("msg[%d] should contain command-message tag", i)
		}
		if !strings.Contains(text, "<skill-format>true</skill-format>") {
			t.Errorf("msg[%d] should contain skill-format tag", i)
		}
	}
}

func TestCall_SkillPreloading_EmptySkills(t *testing.T) {
	var capturedOpts AgentOpts
	factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		capturedOpts = opts
		return &types.SubQueryResult{Content: "done"}, nil
	}

	_ = makeTestTools("Bash")
	at := New()
	at.SetEngine(&mockSubEngine{runFn: factory})

	// General agent has no Skills defined — no skill messages
	input := json.RawMessage(`{"description":"test","prompt":"do it","subagent_type":"General"}`)
	_, err := at.Call(context.Background(), input, nil)
	if err != nil {
		t.Fatalf("Call returned error: %v", err)
	}

	// UserContextMessages is empty in production unless the caller injects
	// context; the loop only guards against skill messages leaking in.
	for _, msg := range capturedOpts.UserContextMessages {
		if strings.Contains(msg.Content[0].Text, "<command-message>") {
			t.Error("no skill messages expected when agent has no Skills defined")
		}
	}
}

func TestEnhanceSystemPrompt_FallbackOnEmpty(t *testing.T) {
	result := EnhanceSystemPrompt("", nil, "/tmp", "")
	if !strings.Contains(result, defaultAgentPrompt) {
		t.Error("expected defaultAgentPrompt fallback when basePrompt is empty")
	}
}

func TestEnhanceSystemPrompt_UsesCustomPrompt(t *testing.T) {
	result := EnhanceSystemPrompt("Custom agent prompt", nil, "/tmp", "")
	if !strings.Contains(result, "Custom agent prompt") {
		t.Error("expected custom prompt to be used")
	}
	if strings.Contains(result, defaultAgentPrompt) {
		t.Error("default prompt should NOT appear when custom is provided")
	}
}

func TestEnhanceSystemPrompt_ContainsNotes(t *testing.T) {
	result := EnhanceSystemPrompt("test", nil, "/tmp", "")
	if !strings.Contains(result, "always absolute, never relative") {
		t.Error("expected notes about absolute paths")
	}
	if !strings.Contains(result, "avoid using emojis") {
		t.Error("expected notes about emojis")
	}
	if !strings.Contains(result, "Do not use a colon before tool calls") {
		t.Error("expected notes about colons")
	}
}

func TestEnhanceSystemPrompt_ContainsEnvBlock(t *testing.T) {
	repoDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatalf("create .git: %v", err)
	}
	result := EnhanceSystemPrompt("test", nil, repoDir, "glm-5.3")
	if !strings.Contains(result, "<env>") {
		t.Error("expected <env> block")
	}
	if !strings.Contains(result, "Working directory: "+repoDir) {
		t.Errorf("expected working directory %q in env block, got:\n%s", repoDir, result)
	}
	if !strings.Contains(result, "Is directory a git repo: Yes") {
		t.Error("expected isGit=Yes for a dir containing .git")
	}
	if !strings.Contains(result, "You are powered by the model glm-5.3") {
		t.Error("expected model name")
	}
}

func TestEnhanceSystemPrompt_NotGitRepo(t *testing.T) {
	result := EnhanceSystemPrompt("test", nil, t.TempDir(), "")
	if !strings.Contains(result, "Is directory a git repo: No") {
		t.Error("expected isGit=No for a dir with no .git in any parent")
	}
}

func TestEnhanceSystemPrompt_NoModel(t *testing.T) {
	result := EnhanceSystemPrompt("test", nil, "/tmp", "")
	if strings.Contains(result, "You are powered by the model") {
		t.Error("model line should not appear when model is empty")
	}
}

func TestEnhanceSystemPrompt_ToolNames(t *testing.T) {
	tools := map[string]tool.Tool{
		"Grep": &mockTool{name: "Grep"},
		"Read": &mockTool{name: "Read"},
		"Bash": &mockTool{name: "Bash"},
	}
	result := EnhanceSystemPrompt("test", tools, "/tmp", "")
	if !strings.Contains(result, "Enabled tools:") {
		t.Error("expected Enabled tools section")
	}
	if !strings.Contains(result, "- Bash") {
		t.Error("expected Bash in tool list")
	}
	if !strings.Contains(result, "- Grep") {
		t.Error("expected Grep in tool list")
	}
	if !strings.Contains(result, "- Read") {
		t.Error("expected Read in tool list")
	}
}

func TestFormatToolNamesList_Empty(t *testing.T) {
	if got := formatToolNamesList(nil); got != "" {
		t.Errorf("expected empty string for nil tools, got %q", got)
	}
}

func TestFormatToolNamesList_Sorted(t *testing.T) {
	tools := map[string]tool.Tool{
		"Zebra":  &mockTool{name: "Zebra"},
		"Alpha":  &mockTool{name: "Alpha"},
		"Middle": &mockTool{name: "Middle"},
	}
	got := formatToolNamesList(tools)
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d", len(lines))
	}
	if lines[0] != "- Alpha" {
		t.Errorf("expected first tool Alpha, got %q", lines[0])
	}
	if lines[1] != "- Middle" {
		t.Errorf("expected second tool Middle, got %q", lines[1])
	}
	if lines[2] != "- Zebra" {
		t.Errorf("expected third tool Zebra, got %q", lines[2])
	}
}

func TestExtractPartialResult_LastAssistantWithText(t *testing.T) {
	messages := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("hello")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("I found the issue")}},
	}
	got := ExtractPartialResult(messages)
	if got != "I found the issue" {
		t.Errorf("expected %q, got %q", "I found the issue", got)
	}
}

func TestExtractPartialResult_MultipleAssistants(t *testing.T) {
	messages := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("first")}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("msg")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("second")}},
	}
	got := ExtractPartialResult(messages)
	if got != "second" {
		t.Errorf("expected last assistant text %q, got %q", "second", got)
	}
}

func TestExtractPartialResult_OnlyToolUseSkipsToEarlier(t *testing.T) {
	messages := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewTextBlock("earlier text"),
		}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewToolUseBlock("id1", "Read", nil),
		}},
	}
	got := ExtractPartialResult(messages)
	if got != "earlier text" {
		t.Errorf("expected %q (skipped tool_use-only assistant), got %q", "earlier text", got)
	}
}

func TestExtractPartialResult_EmptySlice(t *testing.T) {
	got := ExtractPartialResult(nil)
	if got != "" {
		t.Errorf("expected empty string for nil slice, got %q", got)
	}
	got = ExtractPartialResult([]types.Message{})
	if got != "" {
		t.Errorf("expected empty string for empty slice, got %q", got)
	}
}

func TestExtractPartialResult_AllNonAssistant(t *testing.T) {
	messages := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("hi")}},
		{Role: types.RoleSystem, Content: []types.ContentBlock{types.NewTextBlock("sys")}},
	}
	got := ExtractPartialResult(messages)
	if got != "" {
		t.Errorf("expected empty string (no assistant messages), got %q", got)
	}
}

func TestExtractPartialResult_EmptyTextBlockSkipped(t *testing.T) {
	messages := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: ""},
		}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewTextBlock("actual content"),
		}},
	}
	got := ExtractPartialResult(messages)
	if got != "actual content" {
		t.Errorf("expected %q (skipped empty text), got %q", "actual content", got)
	}
}

func TestExtractPartialResult_MultipleTextBlocksJoined(t *testing.T) {
	messages := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewTextBlock("part one"),
			types.NewToolUseBlock("id1", "Read", nil),
			types.NewTextBlock("part two"),
		}},
	}
	got := ExtractPartialResult(messages)
	want := "part one\npart two"
	if got != want {
		t.Errorf("expected %q, got %q", want, got)
	}
}

// ---------------------------------------------------------------------------
// CountToolUses
// ---------------------------------------------------------------------------

func TestCountToolUses_EmptySlice(t *testing.T) {
	if got, want := CountToolUses(nil), 0; got != want {
		t.Fatalf("nil: got %d, want %d", got, want)
	}
	if got, want := CountToolUses([]types.Message{}), 0; got != want {
		t.Fatalf("empty: got %d, want %d", got, want)
	}
}

func TestCountToolUses_OnlyUserMessages(t *testing.T) {
	messages := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("hi")}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("there")}},
	}
	got := CountToolUses(messages)
	if got, want := got, 0; got != want {
		t.Fatalf("got %d, want %d (no assistant messages)", got, want)
	}
}

func TestCountToolUses_MultipleAssistants(t *testing.T) {
	messages := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewToolUseBlock("1", "Read", nil),
			types.NewToolUseBlock("2", "Grep", nil),
		}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewToolUseBlock("3", "Bash", nil),
		}},
	}
	if got := CountToolUses(messages); got != 3 {
		t.Errorf("expected 3 tool_use blocks, got %d", got)
	}
}

func TestCountToolUses_MixedTextAndToolUse(t *testing.T) {
	messages := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewTextBlock("let me check"),
			types.NewToolUseBlock("1", "Read", nil),
			types.NewTextBlock("now searching"),
			types.NewToolUseBlock("2", "Grep", nil),
		}},
	}
	if got := CountToolUses(messages); got != 2 {
		t.Errorf("expected 2 (text blocks ignored), got %d", got)
	}
}

func TestCountToolUses_AssistantWithNoToolUse(t *testing.T) {
	messages := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewTextBlock("just text, no tools"),
		}},
	}
	// Text-only assistant content contributes no tool_use blocks.
	want := 0
	if got := CountToolUses(messages); got != want {
		t.Errorf("expected %d tool_use blocks (no tool_use), got %d", want, got)
	}
}

// ---------------------------------------------------------------------------
// GetLastToolUseName
// ---------------------------------------------------------------------------

func TestGetLastToolUseName_NonAssistant(t *testing.T) {
	msg := types.Message{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("hi")}}
	if got := GetLastToolUseName(msg); got != "" {
		t.Errorf("expected empty string for non-assistant, got %q", got)
	}
}

func TestGetLastToolUseName_AssistantNoToolUse(t *testing.T) {
	msg := types.Message{Role: types.RoleAssistant, Content: []types.ContentBlock{
		types.NewTextBlock("just text"),
	}}
	if got := GetLastToolUseName(msg); got != "" {
		t.Errorf("expected empty string (no tool_use), got %q", got)
	}
}

func TestGetLastToolUseName_MultipleToolUses(t *testing.T) {
	msg := types.Message{Role: types.RoleAssistant, Content: []types.ContentBlock{
		types.NewToolUseBlock("1", "Read", nil),
		types.NewTextBlock("checking"),
		types.NewToolUseBlock("2", "Grep", nil),
	}}
	got := GetLastToolUseName(msg)
	if got != "Grep" {
		t.Errorf("expected last tool_use name %q, got %q", "Grep", got)
	}
}

func TestGetLastToolUseName_TextAndToolUse(t *testing.T) {
	msg := types.Message{Role: types.RoleAssistant, Content: []types.ContentBlock{
		types.NewTextBlock("let me read"),
		types.NewToolUseBlock("1", "Read", nil),
	}}
	got := GetLastToolUseName(msg)
	if got != "Read" {
		t.Errorf("expected %q, got %q", "Read", got)
	}
}

func TestGetLastToolUseName_EmptyContent(t *testing.T) {
	msg := types.Message{Role: types.RoleAssistant, Content: []types.ContentBlock{}}
	if got := GetLastToolUseName(msg); got != "" {
		t.Errorf("expected empty string for empty content, got %q", got)
	}
}

func TestGetLastToolUseName_ToolUseAtStart(t *testing.T) {
	msg := types.Message{Role: types.RoleAssistant, Content: []types.ContentBlock{
		types.NewToolUseBlock("1", "Bash", nil),
		types.NewTextBlock("done"),
	}}
	got := GetLastToolUseName(msg)
	if got != "Bash" {
		t.Errorf("expected %q (only tool_use, found via backward walk), got %q", "Bash", got)
	}
}

func TestBuildEnvBlock_ContainsShellAndModel(t *testing.T) {
	env := buildEnvBlock("/tmp", "test-model")
	if !strings.Contains(env, "/tmp") {
		t.Errorf("env block should contain working dir, got: %q", env)
	}
	if !strings.Contains(env, "test-model") {
		t.Errorf("env block should contain model, got: %q", env)
	}
	if !strings.Contains(env, "Shell:") {
		t.Errorf("env block should contain Shell line, got: %q", env)
	}
}

func TestIsGitRepo_DotGitDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatalf("create .git dir: %v", err)
	}
	if !isGitRepo(dir) {
		t.Errorf("isGitRepo(%q) = false, want true — dir itself holds a .git directory", dir)
	}
}

func TestIsGitRepo_WalksUpFromSubdir(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatalf("create .git dir: %v", err)
	}
	nested := filepath.Join(root, "a", "b", "c")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("create nested dir: %v", err)
	}
	if !isGitRepo(nested) {
		t.Errorf("isGitRepo(%q) = false, want true — .git is three levels up", nested)
	}
}

func TestIsGitRepo_DotGitFileCounts(t *testing.T) {
	dir := t.TempDir()
	// Worktrees and submodules write .git as a file pointing at the real gitdir.
	if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: /elsewhere/.git\n"), 0o644); err != nil {
		t.Fatalf("create .git file: %v", err)
	}
	if !isGitRepo(dir) {
		t.Errorf("isGitRepo(%q) = false, want true — a .git file is a valid repo marker", dir)
	}
}

func TestIsGitRepo_PlainDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatalf("create src: %v", err)
	}
	if isGitRepo(dir) {
		t.Errorf("isGitRepo(%q) = true, want false — no .git anywhere on the path", dir)
	}
}

func TestIsGitRepo_MissingDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "does-not-exist")
	if isGitRepo(dir) {
		t.Errorf("isGitRepo(%q) = true, want false — path does not exist", dir)
	}
}

func TestIsGitRepo_MissingDirUnderRepoIsNotARepo(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatalf("create .git dir: %v", err)
	}
	missing := filepath.Join(root, "gone")
	if isGitRepo(missing) {
		t.Errorf("isGitRepo(%q) = true, want false — walking up must not rescue a path that does not exist", missing)
	}
}

func TestForkSync_InheritsContext(t *testing.T) {
	// fork=true + run_in_background=false → sync fork, inherits parent context
	var capturedOpts AgentOpts
	factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		capturedOpts = opts
		return &types.SubQueryResult{
			AgentType: "fork",
			Content:   "found 3 files",
		}, nil
	}

	_ = makeTestTools("Bash", "Read", "Grep")
	at := New()
	at.SetEngine(&mockSubEngine{runFn: factory})
	at.SetRegistry(NewAgentRegistry())
	at.SetNotifyFn(func(string) {}, func() string { return "parent system prompt" })

	assistantMsg := types.Message{
		Role: types.RoleAssistant,
		Content: []types.ContentBlock{
			types.NewTextBlock("I'll search"),
			types.NewToolUseBlock("call_1", "Agent", json.RawMessage(`{}`)),
		},
	}
	tctx := &tool.ToolUseContext{
		ToolUseID: "call_1",
		Messages: []types.Message{
			{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("search")}},
			assistantMsg,
		},
	}

	input := json.RawMessage(`{"description":"fork sync search","prompt":"find all test files","fork":true}`)
	result, err := at.Call(context.Background(), input, tctx)
	if err != nil {
		t.Fatalf("Call returned error: %v", err)
	}

	sqr, ok := result.Data.(*types.SubQueryResult)
	if !ok {
		t.Fatalf("result.Data should be *SubQueryResult, got %T", result.Data)
	}
	if sqr.AsyncLaunched {
		t.Error("result should NOT have AsyncLaunched for sync fork")
	}
	if sqr.Content != "found 3 files" {
		t.Errorf("Content = %q, want %q", sqr.Content, "found 3 files")
	}

	// Verify fork messages were built (not the fresh agent path)
	if len(capturedOpts.ForkMessages) == 0 {
		t.Error("factory should receive ForkMessages for fork path")
	}
	// Verify parent system prompt was inherited
	if capturedOpts.SystemPrompt != "parent system prompt" {
		t.Errorf("SystemPrompt = %q, want parent system prompt", capturedOpts.SystemPrompt)
	}
	// Tools are resolved by Engine.RunAgent, not passed through AgentOpts in fork path.
	_ = capturedOpts.Tools
}

func TestForkTrue_NoForkReg_ReturnsError(t *testing.T) {
	// fork=true but bgReg is nil → error
	factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		return nil, fmt.Errorf("should not be called")
	}

	_ = makeTestTools("Bash")
	at := New()
	at.SetEngine(&mockSubEngine{runFn: factory})
	// No SetNotifyFn → bgReg is nil

	input := json.RawMessage(`{"description":"fork no reg","prompt":"test","fork":true}`)
	_, err := at.Call(context.Background(), input, nil)
	if err == nil {
		t.Fatal("expected error when fork=true but bgReg is nil")
	}
	if !strings.Contains(err.Error(), "fork mode is not available") {
		t.Errorf("error = %q, want mention of fork mode not available", err.Error())
	}
}

// ---------------------------------------------------------------------------
// Background subagent tests (subagent_type + run_in_background)
// ---------------------------------------------------------------------------

// launchBackground spawns a background subagent via at.Call and returns the
// async-launched result. The engine's runFn may block forever — pre-feature
// the call runs the engine synchronously, so a timeout here fails the test
// fast instead of hanging the run.
func launchBackground(t *testing.T, at *AgentTool, input json.RawMessage, tctx *tool.ToolUseContext) *types.SubQueryResult {
	t.Helper()
	type callOut struct {
		result *tool.ToolResult
		err    error
	}
	out := make(chan callOut, 1)
	go func() {
		result, err := at.Call(context.Background(), input, tctx)
		out <- callOut{result: result, err: err}
	}()
	select {
	case got := <-out:
		if got.err != nil {
			t.Fatalf("Call returned error: %v", got.err)
		}
		sqr, ok := got.result.Data.(*types.SubQueryResult)
		if !ok {
			t.Fatalf("result.Data = %T, want *SubQueryResult", got.result.Data)
		}
		return sqr
	case <-time.After(5 * time.Second):
		t.Fatal("Call did not return — subagent background launch must return immediately")
		return nil
	}
}

func TestCallSubagent_BackgroundReturnsImmediately(t *testing.T) {
	t.Parallel()
	blocked := make(chan struct{})
	var mu sync.Mutex
	var captured AgentOpts
	factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		mu.Lock()
		captured = opts
		mu.Unlock()
		<-blocked
		return &types.SubQueryResult{Content: "bg done"}, nil
	}

	at := New()
	at.SetEngine(&mockSubEngine{runFn: factory})
	at.SetRegistry(NewAgentRegistry())
	at.SetNotifyFn(func(xml string) {}, func() string { return "" })

	input := json.RawMessage(`{"description":"bg","prompt":"p","subagent_type":"General","run_in_background":true}`)
	sqr := launchBackground(t, at, input, &tool.ToolUseContext{ToolUseID: "call_1"})

	// The engine is still blocked — proving Call returned before it finished.
	select {
	case <-blocked:
		t.Fatal("Call returned but the engine already finished")
	default:
	}

	if !sqr.AsyncLaunched {
		t.Error("AsyncLaunched = false, want true")
	}
	if sqr.AgentID != "agent-1" {
		t.Errorf("AgentID = %q, want %q", sqr.AgentID, "agent-1")
	}
	if sqr.AgentType != "General" {
		t.Errorf("AgentType = %q, want %q", sqr.AgentType, "General")
	}
	if sqr.Content != `General agent "agent-1" launched in background` {
		t.Errorf("Content = %q, want %q", sqr.Content, `General agent "agent-1" launched in background`)
	}

	close(blocked)
	at.bgReg.Wait(sqr.AgentID)

	mu.Lock()
	opts := captured
	mu.Unlock()
	// The background opts must be field-identical to the sync path's —
	// MaxTurns 0 lets RunAgent apply the agent-def default (fork's 200 would
	// leak in from a copy-paste of callFork).
	if opts.Prompt != "p" {
		t.Errorf("opts.Prompt = %q, want %q", opts.Prompt, "p")
	}
	if opts.AgentType != "General" {
		t.Errorf("opts.AgentType = %q, want %q", opts.AgentType, "General")
	}
	if opts.MaxTurns != 0 {
		t.Errorf("opts.MaxTurns = %d, want 0 (agent-def default applies, not fork's 200)", opts.MaxTurns)
	}
	if opts.ParentToolUseID != "call_1" {
		t.Errorf("opts.ParentToolUseID = %q, want %q", opts.ParentToolUseID, "call_1")
	}
	if opts.ForkMessages != nil {
		t.Errorf("opts.ForkMessages = %v, want nil (no fork context on the subagent path)", opts.ForkMessages)
	}
	if opts.SystemPrompt != "" {
		t.Errorf("opts.SystemPrompt = %q, want empty (subagent renders its own system prompt)", opts.SystemPrompt)
	}
}

func TestCallSubagent_BackgroundNotificationDelivered(t *testing.T) {
	t.Parallel()
	t.Run("type label", func(t *testing.T) {
		var mu sync.Mutex
		var notifications []string
		factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
			return &types.SubQueryResult{
				Content:           "found 3 todos",
				TotalTokens:       100,
				TotalToolUseCount: 2,
				TotalDurationMs:   500,
			}, nil
		}

		at := New()
		at.SetEngine(&mockSubEngine{runFn: factory})
		at.SetRegistry(NewAgentRegistry())
		at.SetNotifyFn(func(xml string) {
			mu.Lock()
			defer mu.Unlock()
			notifications = append(notifications, xml)
		}, func() string { return "" })

		input := json.RawMessage(`{"description":"count todos","prompt":"p","subagent_type":"General","run_in_background":true}`)
		sqr := launchBackground(t, at, input, &tool.ToolUseContext{ToolUseID: "call_n"})
		at.bgReg.Wait(sqr.AgentID)

		mu.Lock()
		defer mu.Unlock()
		if len(notifications) != 1 {
			t.Fatalf("notifications = %d, want 1", len(notifications))
		}
		xml := notifications[0]
		for _, want := range []string{
			"<job-notification>",
			"<job-id>agent-1</job-id>",
			"<agent-type>General</agent-type>",
			"<status>completed</status>",
			"found 3 todos",
			"<tool-use-id>call_n</tool-use-id>",
		} {
			if !strings.Contains(xml, want) {
				t.Errorf("notification missing %q, got:\n%s", want, xml)
			}
		}
	})

	t.Run("name override", func(t *testing.T) {
		var mu sync.Mutex
		var notifications []string
		factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
			return &types.SubQueryResult{Content: "done"}, nil
		}

		at := New()
		at.SetEngine(&mockSubEngine{runFn: factory})
		at.SetRegistry(NewAgentRegistry())
		at.SetNotifyFn(func(xml string) {
			mu.Lock()
			defer mu.Unlock()
			notifications = append(notifications, xml)
		}, func() string { return "" })

		input := json.RawMessage(`{"description":"find","prompt":"p","subagent_type":"General","name":"finder","run_in_background":true}`)
		sqr := launchBackground(t, at, input, &tool.ToolUseContext{ToolUseID: "call_name"})
		at.bgReg.Wait(sqr.AgentID)

		mu.Lock()
		defer mu.Unlock()
		if len(notifications) != 1 {
			t.Fatalf("notifications = %d, want 1", len(notifications))
		}
		if !strings.Contains(notifications[0], "<agent-type>finder</agent-type>") {
			t.Errorf("notification should use name as agent-type, got:\n%s", notifications[0])
		}
	})
}

func TestCallSubagent_BackgroundJobListShowsAgent(t *testing.T) {
	t.Parallel()
	blocked := make(chan struct{})
	factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		<-blocked
		return &types.SubQueryResult{Content: "found it", AgentType: "General"}, nil
	}

	at := New()
	at.SetEngine(&mockSubEngine{runFn: factory})
	at.SetRegistry(NewAgentRegistry())
	at.SetNotifyFn(func(xml string) {}, func() string { return "" })

	input := json.RawMessage(`{"description":"bg search","prompt":"p","subagent_type":"General","run_in_background":true}`)
	sqr := launchBackground(t, at, input, &tool.ToolUseContext{ToolUseID: "call_list"})

	jobTool := job.NewJob(job.NewMultiRegistry(at.JobAdapter()))
	listResult, err := jobTool.Call(context.Background(), json.RawMessage(`{"action":"list"}`), nil)
	if err != nil {
		t.Fatalf("Job list returned error: %v", err)
	}
	list := listResult.Data.(*job.JobOutput).List
	if len(list.Jobs) != 1 {
		t.Fatalf("Job list has %d jobs, want 1: %+v", len(list.Jobs), list.Jobs)
	}
	j := list.Jobs[0]
	if j.ID != "agent-1" {
		t.Errorf("job ID = %q, want %q", j.ID, "agent-1")
	}
	if j.Type != "agent" {
		t.Errorf("job Type = %q, want %q", j.Type, "agent")
	}
	if j.Status != "running" {
		t.Errorf("job Status = %q, want %q", j.Status, "running")
	}
	if j.Description != "bg search" {
		t.Errorf("job Description = %q, want %q", j.Description, "bg search")
	}

	close(blocked)
	at.bgReg.Wait(sqr.AgentID)

	pollResult, err := jobTool.Call(context.Background(), json.RawMessage(`{"action":"poll","job_id":"agent-1","block":false}`), nil)
	if err != nil {
		t.Fatalf("Job poll returned error: %v", err)
	}
	poll := pollResult.Data.(*job.JobOutput).Poll
	if poll.RetrievalStatus != "success" {
		t.Errorf("poll retrieval_status = %q, want %q", poll.RetrievalStatus, "success")
	}
	if poll.Task.Status != "completed" {
		t.Errorf("poll status = %q, want %q", poll.Task.Status, "completed")
	}
	if poll.Task.Output != "found it" {
		t.Errorf("poll output = %q, want %q", poll.Task.Output, "found it")
	}
	if poll.Task.AgentType != "General" {
		t.Errorf("poll agent_type = %q, want %q", poll.Task.AgentType, "General")
	}
}

// A background spawn must hand its own registry to RunAgent via opts — that
// is how the engine attaches the sub-engine sink into the spawning engine's
// table instead of a global one.
func TestSpawnBackground_PassesRegistryInOpts(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var captured AgentOpts
	at := New()
	at.SetEngine(&mockSubEngine{runFn: func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		mu.Lock()
		captured = opts
		mu.Unlock()
		return &types.SubQueryResult{Content: "done"}, nil
	}})
	reg := NewAgentRegistry()
	at.SetRegistry(reg)
	at.SetNotifyFn(func(string) {}, func() string { return "" })
	input := json.RawMessage(`{"description":"bg","prompt":"p","subagent_type":"General","run_in_background":true}`)
	sqr := launchBackground(t, at, input, &tool.ToolUseContext{ToolUseID: "call_reg"})
	at.bgReg.Wait(sqr.AgentID)
	mu.Lock()
	defer mu.Unlock()
	if captured.AgentID != sqr.AgentID {
		t.Fatalf("captured AgentID = %q, want %q", captured.AgentID, sqr.AgentID)
	}
	if captured.Registry != reg {
		t.Fatal("opts.Registry is not the injected registry — RunAgent would attach the sink into the wrong table")
	}
}

func TestCallSubagent_BackgroundStopKillsAgent(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}

	at := New()
	at.SetEngine(&mockSubEngine{runFn: factory})
	at.SetRegistry(NewAgentRegistry())
	at.SetNotifyFn(func(xml string) {}, func() string { return "" })

	input := json.RawMessage(`{"description":"long bg","prompt":"p","subagent_type":"General","run_in_background":true}`)
	sqr := launchBackground(t, at, input, &tool.ToolUseContext{ToolUseID: "call_stop"})
	<-started

	jobTool := job.NewJob(job.NewMultiRegistry(at.JobAdapter()))
	stopResult, err := jobTool.Call(context.Background(), json.RawMessage(`{"action":"stop","job_id":"agent-1"}`), nil)
	if err != nil {
		t.Fatalf("Job stop returned error: %v", err)
	}
	stop := stopResult.Data.(*job.JobOutput).Stop
	if stop.Status != "killed" {
		t.Errorf("stop status = %q, want %q", stop.Status, "killed")
	}
	if stop.Type != "agent" {
		t.Errorf("stop type = %q, want %q", stop.Type, "agent")
	}

	final, ok := at.bgReg.Wait(sqr.AgentID)
	if !ok {
		t.Fatal("Wait returned false")
	}
	if final.Status != AgentCancelled {
		t.Errorf("registry status = %q, want %q", final.Status, AgentCancelled)
	}

	// Stopping a terminal job errors instead of reporting a second kill.
	_, err = jobTool.Call(context.Background(), json.RawMessage(`{"action":"stop","job_id":"agent-1"}`), nil)
	if err == nil {
		t.Fatal("expected error stopping a terminal agent")
	}
	if !strings.Contains(err.Error(), "not running") {
		t.Errorf("error = %q, want mention of not running", err.Error())
	}
}

func TestCallSubagent_BackgroundErrorSurfacesInNotification(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var notifications []string
	factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		return nil, errors.New("boom")
	}

	at := New()
	at.SetEngine(&mockSubEngine{runFn: factory})
	at.SetRegistry(NewAgentRegistry())
	at.SetNotifyFn(func(xml string) {
		mu.Lock()
		defer mu.Unlock()
		notifications = append(notifications, xml)
	}, func() string { return "" })

	input := json.RawMessage(`{"description":"will fail","prompt":"p","subagent_type":"General","run_in_background":true}`)
	sqr := launchBackground(t, at, input, &tool.ToolUseContext{ToolUseID: "call_err"})

	final, ok := at.bgReg.Wait(sqr.AgentID)
	if !ok {
		t.Fatal("Wait returned false")
	}
	if final.Status != AgentFailed {
		t.Errorf("registry status = %q, want %q", final.Status, AgentFailed)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(notifications) != 1 {
		t.Fatalf("notifications = %d, want 1", len(notifications))
	}
	if !strings.Contains(notifications[0], "<status>failed</status>") {
		t.Errorf("notification should carry failed status, got:\n%s", notifications[0])
	}
	if !strings.Contains(notifications[0], "Error: boom") {
		t.Errorf("notification should carry error text, got:\n%s", notifications[0])
	}

	info, found := at.JobAdapter().Get("agent-1")
	if !found {
		t.Fatal("JobAdapter Get returned false")
	}
	if info.Status != "failed" {
		t.Errorf("job status = %q, want %q", info.Status, "failed")
	}
	if info.ExitCode != 1 {
		t.Errorf("exit code = %d, want 1", info.ExitCode)
	}
}

func TestCallSubagent_BackgroundNoRegistryError(t *testing.T) {
	t.Parallel()
	at := New()
	at.SetEngine(&mockSubEngine{runFn: func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		return &types.SubQueryResult{Content: "ran sync"}, nil
	}})
	// SetNotifyFn NOT called — background registry not initialized.

	input := json.RawMessage(`{"description":"bg no reg","prompt":"p","subagent_type":"General","run_in_background":true}`)
	_, err := at.Call(context.Background(), input, nil)
	if err == nil {
		t.Fatal("expected error when run_in_background=true but registry not initialized")
	}
	if !strings.Contains(err.Error(), "background mode is not available") {
		t.Errorf("error = %q, want mention of background mode not available", err.Error())
	}
}

// A background spawn with no subagent_type used to label itself General and
// resolve the default inside the engine — the silent default this package
// removed. The launch must be rejected up front instead.
func TestCallSubagent_BackgroundMissingTypeError(t *testing.T) {
	t.Parallel()
	at := New()
	at.SetEngine(&mockSubEngine{runFn: func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		t.Error("engine must not run for a missing subagent_type")
		return &types.SubQueryResult{Content: "done"}, nil
	}})
	at.SetRegistry(NewAgentRegistry())
	at.SetNotifyFn(func(xml string) {}, func() string { return "" })

	input := json.RawMessage(`{"description":"no type","prompt":"p","run_in_background":true}`)
	_, err := at.Call(context.Background(), input, nil)
	if err == nil {
		t.Fatal("expected error when run_in_background=true with no subagent_type")
	}
	if !strings.Contains(err.Error(), "subagent_type is required") {
		t.Errorf("error = %q, want the missing-type rejection", err.Error())
	}
	if len(at.bgReg.List()) != 0 {
		t.Errorf("registry holds %d agents, want 0 (no launch may happen)", len(at.bgReg.List()))
	}
}

// The sync path must hand the caller's context to the engine so caller-side
// cancellation (user abort, deadline) stops the sub-agent.
func TestCallSubagent_SyncPropagatesCallerContext(t *testing.T) {
	t.Parallel()
	factory := func(ctx context.Context, opts AgentOpts) (*types.SubQueryResult, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &types.SubQueryResult{Content: "done"}, nil
	}

	at := New()
	at.SetEngine(&mockSubEngine{runFn: factory})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	input := json.RawMessage(`{"description":"cancel me","prompt":"p","subagent_type":"General"}`)
	_, err := at.Call(ctx, input, nil)
	if err == nil {
		t.Fatal("expected error when caller context is already canceled")
	}
	if !strings.Contains(err.Error(), "context canceled") {
		t.Errorf("error = %q, want mention of context canceled", err.Error())
	}
}

func TestRenderResult_BackgroundByType(t *testing.T) {
	t.Parallel()
	at := New()
	fork := at.RenderResult(&types.SubQueryResult{AgentID: "fork-1", AgentType: "fork", AsyncLaunched: true})
	if fork != "Fork agent fork-1 running in background..." {
		t.Errorf("fork render = %q, want %q", fork, "Fork agent fork-1 running in background...")
	}
	gen := at.RenderResult(&types.SubQueryResult{AgentID: "agent-2", AgentType: "General", AsyncLaunched: true})
	if gen != "General agent agent-2 running in background..." {
		t.Errorf("General render = %q, want %q", gen, "General agent agent-2 running in background...")
	}
}
