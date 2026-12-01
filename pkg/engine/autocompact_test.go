package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/liuy/gbot/pkg/llm"
	"github.com/liuy/gbot/pkg/memory/short"
	"github.com/liuy/gbot/pkg/types"
)

// testEngineMeta implements EngineCompactorMeta for tests.
type testEngineMeta struct {
	model         string
	sessionID     string
	contextWindow int
	provider      llm.Provider
}

func (t *testEngineMeta) Model() string          { return t.model }
func (t *testEngineMeta) SessionID() string      { return t.sessionID }
func (t *testEngineMeta) ContextWindow() int     { return t.contextWindow }
func (t *testEngineMeta) Provider() llm.Provider { return t.provider }

// ---------------------------------------------------------------------------
// Mock Compactor (for engine-level auto-compact tests)
// ---------------------------------------------------------------------------

// mockCompactor tracks compact calls for testing.
type mockCompactor struct {
	mu        sync.Mutex
	callCount int
	lastInput []types.Message
	result    []types.Message
	err       error
}

func (m *mockCompactor) Compact(_ context.Context, msgs []types.Message) (*short.CompactResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.callCount++
	m.lastInput = msgs
	if m.result != nil {
		return &short.CompactResult{
			BeforeTokens: len(msgs) * 100,
			AfterTokens:  len(m.result) * 100,
			Messages:     m.result,
		}, m.err
	}
	// Default: return a minimal user+assistant pair (valid API sequence)
	msgs2 := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("[Previous conversation compacted]")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("[Summary acknowledged]")}},
	}
	return &short.CompactResult{
		BeforeTokens: len(msgs) * 100,
		AfterTokens:  len(msgs2) * 100,
		Messages:     msgs2,
	}, m.err
}

func (m *mockCompactor) CallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.callCount
}

// ---------------------------------------------------------------------------
// Mock provider for AutoCompactor LLM calls
// ---------------------------------------------------------------------------

type compactMockProvider struct {
	mu               sync.Mutex
	compactCallCount int
	compactInput     []string
	compactErr       error
}

func (m *compactMockProvider) Stream(_ context.Context, _ *llm.Request) (<-chan llm.StreamEvent, error) {
	ch := make(chan llm.StreamEvent, 1)
	ch <- llm.StreamEvent{Type: "content_block_delta", Index: 0, Delta: &llm.StreamDelta{Type: "text_delta", Text: "ok"}}
	close(ch)
	return ch, nil
}

func (m *compactMockProvider) Name() string { return "compact" }

func (m *compactMockProvider) Complete(_ context.Context, req *llm.Request) (*llm.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.compactCallCount++

	if len(req.Messages) >= 2 {
		lastMsg := req.Messages[len(req.Messages)-1]
		m.compactInput = append(m.compactInput, extractTextFromBlocks(lastMsg.Content))
	}

	if m.compactErr != nil {
		return nil, m.compactErr
	}

	summaryIdx := m.compactCallCount - 1
	summary := "Test summary of previous conversation"
	if summaryIdx < len(m.compactInput) {
		summary = m.compactInput[summaryIdx]
	}

	return &llm.Response{
		ID:    "compact-" + string(rune('0'+m.compactCallCount)),
		Type:  "message",
		Role:  "assistant",
		Model: "compact-model",
		Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "<summary>\n" + summary + "\n</summary>"},
		},
		StopReason: "end_turn",
	}, nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func extractTextFromBlocks(blocks []types.ContentBlock) string {
	var sb strings.Builder
	for _, b := range blocks {
		if b.Text != "" {
			sb.WriteString(b.Text)
		}
	}
	return sb.String()
}

// makeLargeMessages creates n messages of charsPerMsg 'x' chars each.
//
// findKeepFrom operates on TranscriptMessage.Content (the JSON-marshalled
// block array). With the 6-feature seed model the store form
// `[{"type":"text","text":"<C x's>"}]` prices at 0.11·C + 21.23 tokens
// (Struct 14×1.38 + Other (C+13)×0.11 + Words 1×0.48) — the parameter is
// raw chars, not target tokens. Call-site comments carry the arithmetic.
func makeLargeMessages(n, charsPerMsg int) []types.Message {
	text := strings.Repeat("x", charsPerMsg)
	msgs := make([]types.Message, n)
	for i := range msgs {
		role := types.RoleUser
		if i%2 == 1 {
			role = types.RoleAssistant
		}
		msgs[i] = types.Message{
			Role:    role,
			Content: []types.ContentBlock{types.NewTextBlock(text)},
		}
	}
	return msgs
}

// makeMessages creates n messages with ~charCount chars each.
// The last message has unique content for round-trip verification.
func makeMessages(n, charCount int) []types.Message {
	msgs := make([]types.Message, n)
	text := strings.Repeat("x", charCount)
	for i := range msgs {
		role := types.RoleUser
		if i%2 == 1 {
			role = types.RoleAssistant
		}
		content := types.ContentBlock{Type: types.ContentTypeText, Text: text}
		if i == n-1 {
			content.Text = "recent-message-" + string(rune('0'+i))
		}
		msgs[i] = types.Message{
			Role:      role,
			Content:   []types.ContentBlock{content},
			Timestamp: time.Now(), // REAL-TIME: needed for message timestamp in test
		}
	}
	return msgs
}

// ---------------------------------------------------------------------------
// Proactive auto-compact tests
// ---------------------------------------------------------------------------

// TestAutoCompact_Proactive_TriggersWhenOverThreshold verifies proactive compact
// fires when estimated tokens exceed the configured threshold percentage.
// TS align: autoCompact.ts:shouldAutoCompact()
func TestAutoCompact_Proactive_TriggersWhenOverThreshold(t *testing.T) {
	t.Parallel()

	mp := &mockProvider{}
	mp.addResponse(textStreamEvents("test-model", "After compact."), nil)

	mc := &mockCompactor{}

	eng := New(&Params{
		Provider:  mp,
		Model:     "test-model",
		Compactor: mc,
		AutoCompact: AutoCompactConfig{
			ContextWindow: 1000,
		},
		Logger: slog.Default(),
	})
	t.Cleanup(func() { eng.Close() })

	eng.SetMessages(makeLargeMessages(10, 100))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result := eng.QuerySync(ctx, "continue", "")
	if result.Error != nil {
		t.Fatalf("unexpected error: %v", result.Error)
	}

	if mc.CallCount() == 0 {
		t.Error("proactive auto-compact should have been triggered (tokens exceed 90% threshold)")
	}
}

func TestAutoCompact_Proactive_DoesNotTriggerWhenUnderThreshold(t *testing.T) {
	t.Parallel()

	mp := &mockProvider{}
	mp.addResponse(textStreamEvents("test-model", "Normal response."), nil)

	mc := &mockCompactor{}

	eng := New(&Params{
		Provider:  mp,
		Model:     "test-model",
		Compactor: mc,
		AutoCompact: AutoCompactConfig{
			ContextWindow: 100000,
		},
		Logger: slog.Default(),
	})
	t.Cleanup(func() { eng.Close() })

	eng.SetMessages([]types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("hi")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("hello")}},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result := eng.QuerySync(ctx, "continue", "")
	if result.Error != nil {
		t.Fatalf("unexpected error: %v", result.Error)
	}

	if mc.CallCount() != 0 {
		t.Errorf("proactive auto-compact should NOT have been triggered, got %d calls", mc.CallCount())
	}
}

func TestAutoCompact_Proactive_CompactedMessagesReplaced(t *testing.T) {
	t.Parallel()

	mp := &mockProvider{}
	mp.addResponse(textStreamEvents("test-model", "After compact."), nil)

	mc := &mockCompactor{
		result: []types.Message{
			{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("[summary of conversation]")}},
			{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("[acknowledged]")}},
		},
	}

	eng := New(&Params{
		Provider:  mp,
		Model:     "test-model",
		Compactor: mc,
		AutoCompact: AutoCompactConfig{
			ContextWindow: 100,
		},
		Logger: slog.Default(),
	})
	t.Cleanup(func() { eng.Close() })

	eng.SetMessages(makeLargeMessages(10, 50))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result := eng.QuerySync(ctx, "continue", "")
	if result.Error != nil {
		t.Fatalf("unexpected error: %v", result.Error)
	}

	foundSummary := false
	for _, msg := range result.Messages {
		for _, block := range msg.Content {
			if block.Text == "[summary of conversation]" {
				foundSummary = true
			}
		}
	}
	if !foundSummary {
		t.Error("expected compact summary in final messages after proactive compact")
	}
}

// ---------------------------------------------------------------------------
// Reactive auto-compact tests
// ---------------------------------------------------------------------------

// TestAutoCompact_Reactive_TriggersOnContextOverflow verifies reactive compact
// fires when the API returns a prompt_too_long error.
// TS align: query.ts:1119-1175 — reactiveCompact.tryReactiveCompact()
func TestAutoCompact_Reactive_TriggersOnContextOverflow(t *testing.T) {
	t.Parallel()

	mp := &mockProvider{}
	mp.addResponse(nil, &llm.APIError{
		Status:    400,
		ErrorCode: "prompt_too_long",
		Message:   "input length and max_tokens exceed context limit",
	})
	mp.addResponse(textStreamEvents("test-model", "Recovered after compact."), nil)

	mc := &mockCompactor{}

	eng := New(&Params{
		Provider:  mp,
		Model:     "test-model",
		Compactor: mc,
		AutoCompact: AutoCompactConfig{
			ContextWindow: 100000,
		},
		Logger: slog.Default(),
	})
	t.Cleanup(func() { eng.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result := eng.QuerySync(ctx, "test", "")
	if result.Error != nil {
		t.Fatalf("expected recovery after reactive compact, got error: %v", result.Error)
	}

	if mc.CallCount() == 0 {
		t.Error("reactive auto-compact should have been triggered on prompt_too_long")
	}
}

// TestAutoCompact_Reactive_NoSecondRetry verifies no infinite retry loop.
func TestAutoCompact_Reactive_NoSecondRetry(t *testing.T) {
	t.Parallel()

	mp := &mockProvider{}
	mp.addResponse(nil, &llm.APIError{
		Status:    400,
		ErrorCode: "prompt_too_long",
		Message:   "still too long",
	})
	mp.addResponse(nil, &llm.APIError{
		Status:    400,
		ErrorCode: "prompt_too_long",
		Message:   "still too long after compact",
	})

	mc := &mockCompactor{}

	eng := New(&Params{
		Provider:  mp,
		Model:     "test-model",
		Compactor: mc,
		AutoCompact: AutoCompactConfig{
			ContextWindow: 100000,
		},
		Logger: slog.Default(),
	})
	t.Cleanup(func() { eng.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result := eng.QuerySync(ctx, "test", "")
	if result.Error == nil {
		t.Fatal("expected error when reactive compact retry also fails")
	}
	if !strings.Contains(result.Error.Error(), "too long") {
		t.Errorf("error should mention too long, got: %v", result.Error)
	}

	if mc.CallCount() != 1 {
		t.Errorf("expected 1 compact call (reactive, no second retry), got %d", mc.CallCount())
	}
}

func TestAutoCompact_Reactive_NoCompactor_ReturnsError(t *testing.T) {
	t.Parallel()

	mp := &mockProvider{}
	mp.addResponse(nil, &llm.APIError{
		Status:    400,
		ErrorCode: "prompt_too_long",
		Message:   "too long",
	})

	eng := New(&Params{
		Provider: mp,
		Model:    "test-model",
		Logger:   slog.Default(),
	})
	t.Cleanup(func() { eng.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result := eng.QuerySync(ctx, "test", "")
	if result.Error == nil {
		t.Fatal("expected error when no compactor available")
	}
	if !strings.Contains(result.Error.Error(), "too long") {
		t.Errorf("error should mention too long, got: %v", result.Error)
	}

}

// ---------------------------------------------------------------------------
// Circuit breaker
// ---------------------------------------------------------------------------

// TestAutoCompact_CircuitBreaker_StopsAfterFailures verifies that after
// MaxConsecutiveFailures, proactive compact stops being attempted.
// TS align: autoCompact.ts:241-290
func TestAutoCompact_CircuitBreaker_StopsAfterFailures(t *testing.T) {
	t.Parallel()

	mp := &mockProvider{}
	for range 5 {
		mp.addResponse(textStreamEvents("test-model", "ok"), nil)
	}

	mc := &mockCompactor{err: errors.New("compact failed")}

	eng := New(&Params{
		Provider:  mp,
		Model:     "test-model",
		Compactor: mc,
		AutoCompact: AutoCompactConfig{
			ContextWindow:          100,
			MaxConsecutiveFailures: 2,
		},
		Logger: slog.Default(),
	})
	t.Cleanup(func() { eng.Close() })

	eng.SetMessages(makeLargeMessages(10, 50))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result := eng.QuerySync(ctx, "test", "")
	if result.Error != nil {
		t.Fatalf("unexpected error: %v", result.Error)
	}

	calls := mc.CallCount()
	if calls == 0 {
		t.Error("expected at least one compact attempt before circuit breaker")
	}
	if calls > 3 {
		t.Errorf("circuit breaker should limit compact attempts after %d failures, got %d calls", 2, calls)
	}
}

// ---------------------------------------------------------------------------
// No compactor = graceful degradation
// ---------------------------------------------------------------------------

func TestAutoCompact_NoCompactor_NormalQuery(t *testing.T) {
	t.Parallel()

	mp := &mockProvider{}
	mp.addResponse(textStreamEvents("test-model", "Hello!"), nil)

	eng := New(&Params{
		Provider: mp,
		Model:    "test-model",
		Logger:   slog.Default(),
	})
	t.Cleanup(func() { eng.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result := eng.QuerySync(ctx, "test", "")
	if result.Error != nil {
		t.Fatalf("unexpected error: %v", result.Error)
	}

}

// ---------------------------------------------------------------------------
// AutoCompactor struct tests
// ---------------------------------------------------------------------------

func TestCompactor_Compact_EmptyMessages(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	mp := &compactMockProvider{}
	sc := NewAutoCompactor(&testEngineMeta{model: "test-model", sessionID: "test-session", contextWindow: 200000, provider: mp})

	_, err = sc.Compact(context.Background(), []types.Message{})
	if err == nil {
		t.Error("Compact with empty messages should return error")
	}
}

func TestCompactor_Compact_FewMessages_CompactAll(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	mp := &compactMockProvider{}
	sc := NewAutoCompactor(&testEngineMeta{model: "test-model", sessionID: "test-session", contextWindow: 200000, provider: mp})

	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("hello")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("hi")}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("continue")}},
	}

	result, err := sc.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact should succeed (compact everything), got: %v", err)
	}
	// Compact-all: result should have boundary + summary, no kept messages.
	if len(result.Messages) < 2 {
		t.Errorf("expected at least boundary + summary, got %d messages", len(result.Messages))
	}
	if result.BeforeMessages != 3 {
		t.Errorf("BeforeMessages should be 3, got %d", result.BeforeMessages)
	}
}

func TestCompactor_Compact_SummarizesOldMessages(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	mp := &compactMockProvider{}
	sc := NewAutoCompactor(&testEngineMeta{model: "test-model", sessionID: "test-session", contextWindow: 40000, provider: mp})

	// 9 large + 1 "recent" message; cw=40K → budget 8K. 9×1121 ≈ 10.1K
	// store-estimated tokens > 8K, so the head is summarized.
	msgs := makeMessages(10, 10000)

	result, err := sc.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact failed: %v", err)
	}

	if mp.compactCallCount == 0 {
		t.Error("expected LLM call for summary generation")
	}

	foundBoundary := false
	for _, msg := range result.Messages {
		for _, block := range msg.Content {
			var content struct {
				Subtype string `json:"subtype"`
			}
			if json.Unmarshal([]byte(block.Text), &content) == nil && content.Subtype == "compact_boundary" {
				foundBoundary = true
			}
		}
	}
	if !foundBoundary {
		t.Error("expected compact_boundary subtype in result")
	}
}

// TestCompactor_Compact_EmptyHeadText_ReturnsError verifies that when
// head messages have no extractable text, Compact returns an error
// instead of a no-op "success" with empty summary.
func TestCompactor_Compact_EmptyHeadText_ReturnsError(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	session, err := store.CreateSession(tmpDir, "test-model")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	mp := &compactMockProvider{}
	sc := NewAutoCompactor(&testEngineMeta{model: "test-model", sessionID: session.SessionID, contextWindow: 10000, provider: mp})

	// All messages have only thinking blocks - no extractable text.
	// Each message is padded large enough that total tokens exceed the
	// findKeepFrom tail budget (contextWindow 10000 → 2000), so compact
	// proceeds to summarizeMessages and hits the empty-head-text error path.
	msgs := []types.Message{}
	for i := range 5 {
		msgs = append(msgs, types.Message{
			Role:    types.RoleAssistant,
			Content: []types.ContentBlock{{Type: "thinking", Text: strings.Repeat(fmt.Sprintf("thinking %d ", i), 200)}},
		})
		msgs = append(msgs, types.Message{
			Role:    types.RoleUser,
			Content: []types.ContentBlock{{Type: "thinking", Text: strings.Repeat(fmt.Sprintf("response %d ", i), 200)}},
		})
	}

	_, err = sc.Compact(context.Background(), msgs)
	if err == nil {
		t.Fatal("expected error when all messages have no extractable text")
	}
	if !strings.Contains(err.Error(), "no extractable text") {
		t.Errorf("error should mention 'no extractable text', got: %v", err)
	}
	if mp.compactCallCount != 0 {
		t.Errorf("no LLM call expected for empty head text, got %d", mp.compactCallCount)
	}
}

func TestCompactor_Compact_LLMErrors_ReturnsError(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	mp := &compactMockProvider{compactErr: errors.New("LLM unavailable")}
	sc := NewAutoCompactor(&testEngineMeta{model: "test-model", sessionID: "test-session", contextWindow: 1000, provider: mp})

	msgs := makeMessages(10, 5000)
	result, err := sc.Compact(context.Background(), msgs)
	if err == nil {
		t.Fatal("expected error when LLM call fails")
	}
	if !strings.Contains(err.Error(), "summarize failed") {
		t.Errorf("error should mention 'summarize failed', got: %v", err)
	}
	if !strings.Contains(err.Error(), "LLM unavailable") {
		t.Errorf("error should wrap LLM error, got: %v", err)
	}
	if result != nil {
		t.Errorf("expected nil result on error, got %+v", result)
	}
	if mp.compactCallCount == 0 {
		t.Error("expected LLM call attempt")
	}
}

func TestCompactor_Compact_PreservesRecentMessages(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	mp := &compactMockProvider{}
	sc := NewAutoCompactor(&testEngineMeta{model: "test-model", sessionID: "test-session", contextWindow: 8000, provider: mp})

	msgs := makeMessages(10, 3000)

	result, err := sc.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact failed: %v", err)
	}

	foundRecentContent := false
	for _, msg := range result.Messages {
		for _, block := range msg.Content {
			if block.Text == "recent-message-9" {
				foundRecentContent = true
			}
		}
	}
	if !foundRecentContent {
		t.Error("expected recent messages to be preserved in compact result")
	}
}

// ---------------------------------------------------------------------------
// Engine integration with AutoCompactor
// ---------------------------------------------------------------------------

func TestCompactor_EngineIntegration_ReactiveCompact(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	mp := &mockProvider{}
	mp.addResponse(nil, &llm.APIError{
		Status:    400,
		ErrorCode: "prompt_too_long",
		Message:   "context too long",
	})
	mp.addResponse(textStreamEvents("test-model", "Success after compact"), nil)

	sc := NewAutoCompactor(&testEngineMeta{model: "test-model", sessionID: "test-session", contextWindow: 200000, provider: mp})
	eng := New(&Params{
		Provider:  mp,
		Model:     "test-model",
		Compactor: sc,
		AutoCompact: AutoCompactConfig{
			ContextWindow: 100000,
		},
	})

	largeMsgs := makeLargeMessages(20, 5000)
	eng.SetMessages(largeMsgs)
	// Set ContextTokens to a small value so auto-compact doesn't trigger.
	// In production, post-turn compact ensures context stays below threshold;
	// this simulates that state.
	eng.ContextTokens = 1000

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	result := eng.QuerySync(ctx, "continue", "")
	if result.Error != nil {
		t.Fatalf("unexpected error: %v", result)
	}
	if result.Error != nil {
		t.Errorf("expected success, got: %v", result.Error)
	}
}

// ---------------------------------------------------------------------------
// ShortMessageToEngine round-trip tests
// ---------------------------------------------------------------------------

func TestShortMessageToEngine_ContentRoundTrip(t *testing.T) {
	t.Parallel()

	original := types.Message{
		Role:      types.RoleUser,
		Content:   []types.ContentBlock{types.NewTextBlock("hello world")},
		Timestamp: time.Now(), // REAL-TIME: needed for message timestamp in test
	}

	contentBytes, _ := json.Marshal(original.Content)
	shortMsg := &short.TranscriptMessage{
		UUID:      "test-uuid",
		Type:      string(original.Role),
		Content:   string(contentBytes),
		CreatedAt: original.Timestamp,
	}

	converted := short.StoreMessageToEngine(shortMsg)
	if converted.Role != original.Role {
		t.Errorf("Role round-trip: got %s, want %s", converted.Role, original.Role)
	}
	if len(converted.Content) != 1 {
		t.Fatalf("Content blocks: got %d, want 1", len(converted.Content))
	}
	if converted.Content[0].Text != "hello world" {
		t.Errorf("Content text: got %q, want %q", converted.Content[0].Text, "hello world")
	}
}

func TestShortMessageToEngine_NonJSONContent(t *testing.T) {
	t.Parallel()

	shortMsg := &short.TranscriptMessage{
		Type:      "user",
		Content:   "plain text content",
		CreatedAt: time.Now(), // REAL-TIME: needed for CreatedAt field in test
	}

	converted := short.StoreMessageToEngine(shortMsg)
	if converted.Role != types.RoleUser {
		t.Errorf("Role: got %s, want user", converted.Role)
	}
	if len(converted.Content) != 1 {
		t.Fatalf("Content blocks: got %d, want 1", len(converted.Content))
	}
	if converted.Content[0].Text != "plain text content" {
		t.Errorf("Text: got %q, want %q", converted.Content[0].Text, "plain text content")
	}
}

func TestShortMessageToEngine_ToolBlocks(t *testing.T) {
	t.Parallel()

	blocks := []types.ContentBlock{
		{Type: "text", Text: "result"},
		{Type: "tool_use", Name: "Read", ID: "tu_1", Input: json.RawMessage(`{"path":"/a.go"}`)},
	}
	contentBytes, _ := json.Marshal(blocks)
	shortMsg := &short.TranscriptMessage{
		Type:      "assistant",
		Content:   string(contentBytes),
		CreatedAt: time.Now(), // REAL-TIME: needed for CreatedAt field in test
	}

	converted := short.StoreMessageToEngine(shortMsg)
	if converted.Role != types.RoleAssistant {
		t.Errorf("Role: got %s, want assistant", converted.Role)
	}
	if len(converted.Content) != 2 {
		t.Errorf("Content blocks: got %d, want 2", len(converted.Content))
	}
	if converted.Content[1].Name != "Read" {
		t.Errorf("Tool name: got %s, want Read", converted.Content[1].Name)
	}
}

func TestAutoCompactor_SummarizeMessages_Empty(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	db, _ := short.NewStore(filepath.Join(tmpDir, "test.db"))
	defer db.Close()
	sc := NewAutoCompactor(&testEngineMeta{model: "model", sessionID: "sess", contextWindow: 1000, provider: &compactMockProvider{}})
	got, err := sc.summarizeMessages(context.Background(), nil, "")
	if err != nil {
		t.Fatalf("summarizeMessages(nil) error: %v", err)
	}
	if got != "" {
		t.Errorf("summarizeMessages(nil) = %q, want empty", got)
	}
}

func TestAutoCompactor_SummarizeMessages_NoText(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	db, _ := short.NewStore(filepath.Join(tmpDir, "test.db"))
	defer db.Close()
	sc := NewAutoCompactor(&testEngineMeta{model: "model", sessionID: "sess", contextWindow: 1000, provider: &compactMockProvider{}})
	// Message with no text content (empty JSON array)
	msgs := []*short.TranscriptMessage{{Type: "user", Content: "[]"}}
	got, err := sc.summarizeMessages(context.Background(), msgs, "")
	if err == nil {
		t.Fatal("expected error for no extractable text in head messages")
	}
	if !strings.Contains(err.Error(), "no extractable text") {
		t.Errorf("error should mention 'no extractable text', got: %v", err)
	}
	if got != "" {
		t.Errorf("summarizeMessages(no text) = %q, want empty", got)
	}
}

func TestAutoCompactor_SummarizeMessages_LLMError(t *testing.T) {
	tmpDir := t.TempDir()
	db, _ := short.NewStore(filepath.Join(tmpDir, "test.db"))
	defer db.Close()
	mp := &compactMockProvider{compactErr: fmt.Errorf("LLM unavailable")}
	c := NewAutoCompactor(&testEngineMeta{model: "model", sessionID: "sess", contextWindow: 1000, provider: mp})

	msgs := []*short.TranscriptMessage{
		{Type: "user", Content: `[{"type":"text","text":"hello"}]`},
	}
	_, err := c.summarizeMessages(context.Background(), msgs, "")
	if err == nil {
		t.Fatal("expected error from LLM failure")
	}
	if !strings.Contains(err.Error(), "summarize LLM call") {
		t.Errorf("expected summarize error, got: %v", err)
	}
}

func TestAutoCompactor_SummarizeMessages_EmptyResponse(t *testing.T) {
	// Provider returns a response with no text content
	tmpDir2 := t.TempDir()
	db, _ := short.NewStore(filepath.Join(tmpDir2, "test.db"))
	defer db.Close()
	mp := &emptyResponseProvider{}
	c := NewAutoCompactor(&testEngineMeta{model: "model", sessionID: "sess", contextWindow: 1000, provider: mp})

	msgs := []*short.TranscriptMessage{
		{Type: "user", Content: `[{"type":"text","text":"hello"}]`},
	}
	_, err := c.summarizeMessages(context.Background(), msgs, "")
	if err == nil {
		t.Fatal("expected error for empty response")
	}
	if !strings.Contains(err.Error(), "no text in LLM response") {
		t.Errorf("expected 'no text' error, got: %v", err)
	}
}

type emptyResponseProvider struct{}

func (e *emptyResponseProvider) Name() string { return "empty" }

func (e *emptyResponseProvider) Stream(_ context.Context, _ *llm.Request) (<-chan llm.StreamEvent, error) {
	ch := make(chan llm.StreamEvent)
	close(ch)
	return ch, nil
}
func (e *emptyResponseProvider) Complete(_ context.Context, _ *llm.Request) (*llm.Response, error) {
	return &llm.Response{ID: "empty", Content: []types.ContentBlock{}}, nil
}

func TestAutoCompactor_BuildResultMessages_NoBoundary(t *testing.T) {
	tmpDir3 := t.TempDir()
	db, _ := short.NewStore(filepath.Join(tmpDir3, "test.db"))
	defer db.Close()
	mp := &compactMockProvider{}
	c := NewAutoCompactor(&testEngineMeta{model: "model", sessionID: "sess", contextWindow: 50000, provider: mp})

	pcr := &short.CompactResult{
		BoundaryMarker: nil,
		MessagesToKeep: []*short.TranscriptMessage{
			{Type: "user", Content: `[{"type":"text","text":"kept"}]`},
		},
	}
	msgs := c.buildResultMessages(pcr, "")
	if len(msgs) < 1 {
		t.Fatal("expected at least boundary message")
	}
	if !strings.Contains(msgs[0].Content[0].Text, "compacted") {
		t.Errorf("expected default boundary text, got %q", msgs[0].Content[0].Text)
	}
}

func TestAutoCompactor_BuildResultMessages_WithSummary(t *testing.T) {
	tmpDir4 := t.TempDir()
	db, _ := short.NewStore(filepath.Join(tmpDir4, "test.db"))
	defer db.Close()
	mp := &compactMockProvider{}
	c := NewAutoCompactor(&testEngineMeta{model: "model", sessionID: "sess", contextWindow: 50000, provider: mp})

	pcr := &short.CompactResult{
		BoundaryMarker: &short.TranscriptMessage{
			Content: `[{"type":"text","text":"boundary text"}]`,
		},
		MessagesToKeep: []*short.TranscriptMessage{
			{Type: "user", Content: `[{"type":"text","text":"kept"}]`},
		},
	}
	msgs := c.buildResultMessages(pcr, "test summary")
	if len(msgs) != 3 {
		t.Fatalf("expected 3 messages (boundary+summary+kept), got %d", len(msgs))
	}
}

// MessagesToKeep may contain boundary/summary from a previous compact round
// (when findKeepFrom's tail budget includes them). These must be filtered out
// — otherwise consecutive compacts produce stacked dividers.
func TestAutoCompactor_BuildResultMessages_FiltersStaleCompactMarkers(t *testing.T) {
	tmpDir := t.TempDir()
	db, _ := short.NewStore(filepath.Join(tmpDir, "test.db"))
	defer db.Close()
	mp := &compactMockProvider{}
	c := NewAutoCompactor(&testEngineMeta{model: "model", sessionID: "sess", contextWindow: 50000, provider: mp})

	// Simulate a previous compact boundary + summary that landed in the tail.
	prevBoundary := short.CreateCompactBoundaryMessage("auto", 10000, "")
	prevSummary := &short.TranscriptMessage{
		UUID:    uuid.New().String(),
		Type:    "user",
		Content: `[{"type":"text","text":"summary of prev compact"}]`,
	}
	tmpMsg := types.Message{Flags: types.FlagCompactSummary}
	prevSummary.Metadata = tmpMsg.MetadataToJSON()

	normalKept := &short.TranscriptMessage{
		UUID:    uuid.New().String(),
		Type:    "user",
		Content: `[{"type":"text","text":"normal kept message"}]`,
	}

	pcr := &short.CompactResult{
		BoundaryMarker: short.CreateCompactBoundaryMessage("auto", 5000, ""),
		MessagesToKeep: []*short.TranscriptMessage{prevBoundary, prevSummary, normalKept},
	}
	msgs := c.buildResultMessages(pcr, "new summary")

	// Expect: [new boundary, new summary, normalKept] = 3
	// NOT: [new boundary, new summary, prev boundary, prev summary, normalKept] = 5
	if len(msgs) != 3 {
		var texts []string
		for _, m := range msgs {
			texts = append(texts, m.Content[0].Text)
		}
		t.Fatalf("expected 3 messages, got %d: %v", len(msgs), texts)
	}
	if !strings.Contains(msgs[2].Content[0].Text, "normal kept message") {
		t.Errorf("last message should be normal kept, got %q", msgs[2].Content[0].Text)
	}
}

func TestShortMessageToEngine_Nil(t *testing.T) {
	got := short.StoreMessageToEngine(nil)
	if got.Role != "" || len(got.Content) != 0 {
		t.Errorf("expected empty message for nil, got %+v", got)
	}
}

func TestExtractTextFromShortContent_ToolUse(t *testing.T) {
	content := `[{"type":"tool_use","name":"Bash"},{"type":"text","text":"output"}]`
	got := extractTextFromShortContent(content)
	if !strings.Contains(got, "[Bash]") {
		t.Errorf("expected [Bash] in output, got %q", got)
	}
	if !strings.Contains(got, "output") {
		t.Errorf("expected 'output', got %q", got)
	}
}

func TestExtractTextFromShortContent_ToolResult(t *testing.T) {
	content := `[{"type":"tool_result","content":"\"result text\""}]`
	got := extractTextFromShortContent(content)
	// Content is a JSON string "\"result text\"" which unquotes to "result text" (with quotes)
	if got != `"result text"` {
		t.Errorf("expected '\"result text\"', got %q", got)
	}
}

func TestExtractTextFromShortContent_PlainText(t *testing.T) {
	got := extractTextFromShortContent("just plain text")
	if got != "just plain text" {
		t.Errorf("expected 'just plain text', got %q", got)
	}
}

func TestExtractTextFromShortContent_Empty(t *testing.T) {
	got := extractTextFromShortContent("")
	if got != "" {
		t.Errorf("expected empty, got %q", got)
	}
}

func TestExtractTextFromShortContent_ToolUseEmptyName(t *testing.T) {
	content := `[{"type":"tool_use","name":""},{"type":"text","text":"ok"}]`
	got := extractTextFromShortContent(content)
	if strings.Contains(got, "[]") {
		t.Error("empty name should not produce [] brackets")
	}
	if !strings.Contains(got, "ok") {
		t.Errorf("expected 'ok' in output, got %q", got)
	}
}

func TestExtractTextFromShortContent_ToolResultNonStringContent(t *testing.T) {
	content := `[{"type":"tool_result","content":{"nested":true}}]`
	got := extractTextFromShortContent(content)
	if got != "" {
		t.Errorf("non-string content should be skipped, got %q", got)
	}
}

func TestExtractTextFromShortContent_ToolResultEmptyContent(t *testing.T) {
	content := `[{"type":"tool_result","content":null}]`
	got := extractTextFromShortContent(content)
	if got != "" {
		t.Errorf("null content should produce empty, got %q", got)
	}
}

func TestExtractTextFromShortContent_MultipleTextBlocks(t *testing.T) {
	content := `[{"type":"text","text":"hello"},{"type":"text","text":"world"}]`
	got := extractTextFromShortContent(content)
	if got != "hello world" {
		t.Errorf("expected 'hello world', got %q", got)
	}
}

// TestBuildResultMessages_RemovesOrphanedToolResults verifies that after compact,
// tool_result blocks whose tool_use was removed are stripped.
// This reproduces the production"tool result's tool id not found".
func TestBuildResultMessages_RemovesOrphanedToolResults(t *testing.T) {
	t.Parallel()

	compactor := &AutoCompactor{}

	// Simulate compact result where head had the tool_use but tail has the tool_result.
	// The kept messages have:
	//   - user msg with tool_result (tool_use_id="orphan_1") — no matching tool_use
	//   - assistant msg with tool_use (id="kept_1")
	//   - user msg with tool_result (tool_use_id="kept_1") — has matching tool_use
	kept := []*short.TranscriptMessage{
		{
			UUID:    "u1",
			Type:    "user",
			Content: `[{"type":"tool_result","tool_use_id":"orphan_1","content":"\"old data\""}]`,
		},
		{
			UUID:    "a1",
			Type:    "assistant",
			Content: `[{"type":"tool_use","id":"kept_1","name":"Bash","input":"{\"command\":\"ls\"}"}]`,
		},
		{
			UUID:    "u2",
			Type:    "user",
			Content: `[{"type":"tool_result","tool_use_id":"kept_1","content":"\"kept data\""}]`,
		},
	}

	pcr := &short.CompactResult{
		BoundaryMarker: &short.TranscriptMessage{
			UUID:    "boundary",
			Type:    "user",
			Content: `[{"type":"text","text":"Previous conversation compacted"}]`,
		},
		MessagesToKeep: kept,
	}

	result := compactor.buildResultMessages(pcr, "summary text")

	// Collect all tool_use IDs in result
	toolUseIDs := make(map[string]bool)
	for _, msg := range result {
		for _, block := range msg.Content {
			if block.Type == types.ContentTypeToolUse {
				toolUseIDs[block.ID] = true
			}
		}
	}

	// Check: no orphaned tool_results
	for _, msg := range result {
		for _, block := range msg.Content {
			if block.Type == types.ContentTypeToolResult {
				if !toolUseIDs[block.ToolUseID] {
					t.Errorf("orphaned tool_result: tool_use_id=%q has no matching tool_use block", block.ToolUseID)
				}
			}
		}
	}

	// Check: valid tool_result is preserved
	foundKept := false
	for _, msg := range result {
		for _, block := range msg.Content {
			if block.Type == types.ContentTypeToolResult && block.ToolUseID == "kept_1" {
				foundKept = true
			}
		}
	}
	if !foundKept {
		t.Error("tool_result for kept_1 should be preserved")
	}
}

// ---------------------------------------------------------------------------
// findKeepFrom: [0, targetKeepTokens] design
//
// Invariant: tail = messages[keepFrom:] fits the token budget
// (contextWindow/5 clamped to [2K, 30K]). Walk backwards from tail, stop when
// the budget is hit. keepFrom == len means "everything fits" (compact() treats
// it as a no-op); the newest message is always kept, so an oversized tail
// message yields keepFrom = len-1, never len.
// ---------------------------------------------------------------------------

// newFindKeepFromHelper creates a compactor and returns keepFrom for the given messages.
func newFindKeepFromHelper(t *testing.T, contextWindow int, msgs []types.Message) int {
	t.Helper()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()
	sc := NewAutoCompactor(&testEngineMeta{model: "test-model", sessionID: "test-session", contextWindow: contextWindow, provider: &compactMockProvider{}})
	shortMsgs := short.EngineMessagesToStore(msgs)
	return sc.findKeepFrom(shortMsgs)
}

func TestFindKeepFrom_SingleHugeMessage_TailZero(t *testing.T) {
	t.Parallel()
	// contextWindow=40K → target=8K. One message of 40K chars (~10K tokens) > 8K.
	// With a single message the unconditional-keep of the newest makes the
	// loop a no-op: keepFrom = len (with len == 1 this is both "everything
	// fits" and "only the newest survives" — the two are indistinguishable).
	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			types.NewTextBlock(strings.Repeat("x", 40000)),
		}},
	}
	keepFrom := newFindKeepFromHelper(t, 40000, msgs)
	if keepFrom != len(msgs) {
		t.Errorf("single huge msg: keepFrom should be len(%d), got %d", len(msgs), keepFrom)
	}
}

func TestFindKeepFrom_LastMessageHuge_KeepsNewest(t *testing.T) {
	t.Parallel()
	// 10 messages: 9 small + 1 huge last. Last alone exceeds 8K budget.
	// The newest message is kept unconditionally: keepFrom = len-1, head is
	// summarized. (Returning len here used to collide with the "everything
	// fits" sentinel and made compact() noop — 2026-10-04 incident.)
	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("msg 0")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("msg 1")}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("msg 2")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("msg 3")}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("msg 4")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("msg 5")}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("msg 6")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("msg 7")}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("msg 8")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewTextBlock(strings.Repeat("x", 73000)), // ~8.1K tokens > 8K budget
		}},
	}
	keepFrom := newFindKeepFromHelper(t, 40000, msgs)
	// Huge last message exceeds the budget but is still kept: tail = 1,
	// keepFrom = len-1 = 9, so compact() summarizes the head and never noops.
	if keepFrom != len(msgs)-1 {
		t.Errorf("should return len-1(%d) when only the newest (oversized) message survives the budget, got %d",
			len(msgs)-1, keepFrom)
	}
}

func TestFindKeepFrom_AllHuge_CompactEverything(t *testing.T) {
	t.Parallel()
	// 8 messages, each ~4.4K store-estimated tokens. contextWindow=40K →
	// target=8K. Each message alone (4.4K) fits, but two (8.8K) > 8K budget.
	// So tail = 1 message, keepFrom = len - 1 = 7.
	msgs := makeLargeMessages(8, 40000)
	keepFrom := newFindKeepFromHelper(t, 40000, msgs)
	tail := len(msgs) - keepFrom
	if tail != 1 {
		t.Errorf("tail should be 1 (first fits, second overflows), got tail=%d keepFrom=%d", tail, keepFrom)
	}
}

func TestFindKeepFrom_SmallMessages_AllFit_NothingToCompact(t *testing.T) {
	t.Parallel()
	// 20 small messages, each ~100 tokens. Total = ~2K tokens << 8K budget.
	// All fit → return len (nothing to compact).
	msgs := makeLargeMessages(20, 100)
	keepFrom := newFindKeepFromHelper(t, 40000, msgs)
	if keepFrom != len(msgs) {
		t.Errorf("all fit: should return len(%d), got %d", len(msgs), keepFrom)
	}
}

func TestFindKeepFrom_Mixed_StopsAtTokenBudget(t *testing.T) {
	t.Parallel()
	// Messages with varying sizes. Budget = 8K tokens, maxKeep = 8 messages.
	// Tail should stop when token budget is hit, even if count < 8.
	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("old 1")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("old 2")}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("old 3")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("old 4")}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("old 5")}},
		// Last 3 messages: each ~3.3K store-estimated tokens (30000 chars in
		// the JSON-wrapped representation). Last 2 = 6.6K ≤ 8K; adding the
		// 3rd = 9.9K > 8K budget.
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewTextBlock(strings.Repeat("a", 30000)),
		}},
		{Role: types.RoleUser, Content: []types.ContentBlock{
			types.NewTextBlock(strings.Repeat("b", 30000)),
		}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			types.NewTextBlock(strings.Repeat("c", 30000)),
		}},
	}
	keepFrom := newFindKeepFromHelper(t, 40000, msgs)
	tail := len(msgs) - keepFrom
	// Last 2 messages: 6K tokens < 8K. Adding 3rd: 9K > 8K. So tail = 2.
	if tail != 2 {
		t.Errorf("tail should be 2 (budget hit), got %d (keepFrom=%d)", tail, keepFrom)
	}
}

func TestFindKeepFrom_Empty_ReturnsZero(t *testing.T) {
	t.Parallel()
	keepFrom := newFindKeepFromHelper(t, 40000, nil)
	if keepFrom != 0 {
		t.Errorf("empty messages should return 0, got %d", keepFrom)
	}
}

func TestFindKeepFrom_AllFit_NothingToCompact(t *testing.T) {
	t.Parallel()
	// 3 small messages, all fit in 8K budget and under 8 count.
	// Nothing to compact → return len.
	msgs := makeLargeMessages(3, 100)
	keepFrom := newFindKeepFromHelper(t, 40000, msgs)
	if keepFrom != len(msgs) {
		t.Errorf("all fit: should return len(%d), got %d", len(msgs), keepFrom)
	}
}

// ---------------------------------------------------------------------------
// Compact round-trip must preserve metadata (MessageType, Flags)
//
// ---------------------------------------------------------------------------

func TestEngineToShort_PreservesMetadata(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t.Parallel()
	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("hello")}, Timestamp: now},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("hi")}, Timestamp: now},
		// Queued message with MessageTypeAttachment
		{Role: types.RoleUser, MessageType: types.MessageTypeAttachment, Content: []types.ContentBlock{types.NewTextBlock("123")}, Timestamp: now},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("ok")}, Timestamp: now},
		// Skill message with FlagMeta
		{Role: types.RoleUser, Flags: types.FlagMeta, Content: []types.ContentBlock{types.NewTextBlock("<command-message>test</command-message>")}, Timestamp: now},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("done")}, Timestamp: now},
	}

	// Convert engine → short → back to engine (simulates compact round-trip)
	shortMsgs := short.EngineMessagesToStore(msgs)

	// Verify short messages have metadata
	for i, sm := range shortMsgs {
		msgType := msgs[i].MessageType
		flags := msgs[i].Flags
		if msgType != "" || flags != 0 {
			if sm.Metadata == "" {
				t.Errorf("shortMsg[%d] has empty metadata, but original had MessageType=%q Flags=%v", i, msgType, flags)
			}
		}
	}

	// Convert back to engine messages
	for i, sm := range shortMsgs {
		restored := short.StoreMessageToEngine(sm)
		orig := msgs[i]

		if orig.MessageType != "" && restored.MessageType != orig.MessageType {
			t.Errorf("msg[%d]: MessageType lost: got %q, want %q", i, restored.MessageType, orig.MessageType)
		}
		if orig.Flags != 0 && restored.Flags != orig.Flags {
			t.Errorf("msg[%d]: Flags lost: got %v, want %v", i, restored.Flags, orig.Flags)
		}
	}
}

func TestEngineToShort_PreservesAttachmentFields(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t.Parallel()
	// Specific test: MessageTypeAttachment message survives engineToShort round-trip
	msg := types.Message{
		Role:        types.RoleUser,
		MessageType: types.MessageTypeAttachment,
		Content:     []types.ContentBlock{types.NewTextBlock("queued text")},
		Timestamp:   now,
	}

	shortMsgs := short.EngineMessagesToStore([]types.Message{msg})
	if len(shortMsgs) != 1 {
		t.Fatalf("expected 1 short message, got %d", len(shortMsgs))
	}

	// The short message MUST have metadata containing message_type
	sm := shortMsgs[0]
	if sm.Metadata == "" {
		t.Fatal("metadata lost after EngineMessagesToStore: MessageTypeAttachment not preserved")
	}

	restored := short.StoreMessageToEngine(sm)
	if restored.MessageType != types.MessageTypeAttachment {
		t.Errorf("MessageType lost after round-trip: got %q, want %q", restored.MessageType, types.MessageTypeAttachment)
	}
}

func TestEngineToShort_PreservesFlagMeta(t *testing.T) {
	t.Parallel()
	msg := types.Message{
		Role:    types.RoleUser,
		Flags:   types.FlagMeta,
		Content: []types.ContentBlock{types.NewTextBlock("<command-message>skill</command-message>")},
	}

	shortMsgs := short.EngineMessagesToStore([]types.Message{msg})
	sm := shortMsgs[0]
	if sm.Metadata == "" {
		t.Fatal("metadata lost after EngineMessagesToStore: FlagMeta not preserved")
	}

	restored := short.StoreMessageToEngine(sm)
	if !restored.HasFlag(types.FlagMeta) {
		t.Errorf("FlagMeta lost after round-trip: Flags=%v, want FlagMeta(%v)", restored.Flags, types.FlagMeta)
	}
}

// compactCaptureProvider records the last Complete request for inspection.
type compactCaptureProvider struct {
	lastReq *llm.Request
}

func (p *compactCaptureProvider) Name() string { return "compact" }

func (p *compactCaptureProvider) Stream(context.Context, *llm.Request) (<-chan llm.StreamEvent, error) {
	return nil, errors.New("compactCaptureProvider: Stream not used")
}

func (p *compactCaptureProvider) Complete(_ context.Context, req *llm.Request) (*llm.Response, error) {
	p.lastReq = req
	return &llm.Response{
		ID:    "capture-resp",
		Type:  "message",
		Role:  "assistant",
		Model: "test-model",
		Content: []types.ContentBlock{
			{Type: types.ContentTypeText, Text: "<summary>ok</summary>"},
		},
		StopReason: "end_turn",
	}, nil
}

// TestAutoCompact_Summarize_EnsuresToolResultPairing verifies that
// summarizeMessages repairs tool_use/tool_result pairing before calling
// the LLM. Without EnsureToolResultPairing in the path, an orphan
// tool_use (assistant with tool_use, following user message with no
// matching tool_result) reaches the provider and triggers provider-side
// validation errors (e.g. minimax 2013 "tool call result does not
// follow tool call").
func TestAutoCompact_Summarize_EnsuresToolResultPairing(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	session, err := store.CreateSession(tmpDir, "test-model")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Head messages with an orphan tool_use: assistant emits tool_use
	// "toolu_orphan", but the following user message is plain text with
	// no tool_result block. This is the exact shape that produces
	// minimax error 2013 when sent unmodified.
	engineMsgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("please list files")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolUse, ID: "toolu_orphan", Name: "Bash", Input: json.RawMessage(`{"command":"ls"}`)},
		}},
		// Following user has text only — no tool_result for toolu_orphan.
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("never mind, just chat")}},
	}

	storeMsgs := make([]*short.TranscriptMessage, len(engineMsgs))
	for i, m := range engineMsgs {
		contentBytes, _ := json.Marshal(m.Content)
		storeMsgs[i] = &short.TranscriptMessage{
			UUID:      fmt.Sprintf("msg-%d", i),
			Type:      string(m.Role),
			Content:   string(contentBytes),
			CreatedAt: time.Now(), // REAL-TIME: needed for CreatedAt field in test
		}
	}

	p := &compactCaptureProvider{}
	compactor := NewAutoCompactor(&testEngineMeta{model: "test-model", sessionID: session.SessionID, contextWindow: 100000, provider: p})

	if _, err := compactor.summarizeMessages(context.Background(), storeMsgs, ""); err != nil {
		t.Fatalf("summarizeMessages error: %v", err)
	}

	req := p.lastReq
	if req == nil {
		t.Fatal("Complete was not called")
	}

	// Verify: every assistant tool_use must be followed by a user message
	// whose tool_result blocks cover all tool_use IDs in that assistant.
	for i, msg := range req.Messages {
		if msg.Role != types.RoleAssistant {
			continue
		}
		var toolUseIDs []string
		for _, b := range msg.Content {
			if b.Type == types.ContentTypeToolUse {
				toolUseIDs = append(toolUseIDs, b.ID)
			}
		}
		if len(toolUseIDs) == 0 {
			continue
		}
		if i+1 >= len(req.Messages) {
			t.Errorf("assistant at index %d has tool_use IDs %v but no following user message to carry tool_results",
				i, toolUseIDs)
			continue
		}
		next := req.Messages[i+1]
		if next.Role != types.RoleUser {
			t.Errorf("assistant at index %d followed by role=%s, want user", i, next.Role)
			continue
		}
		covered := make(map[string]bool)
		for _, b := range next.Content {
			if b.Type == types.ContentTypeToolResult {
				covered[b.ToolUseID] = true
			}
		}
		for _, id := range toolUseIDs {
			if !covered[id] {
				t.Errorf("tool_use %q (assistant index %d) has no matching tool_result in the following user message — "+
					"EnsureToolResultPairing was not applied", id, i)
			}
		}
	}
}

// TestAutoCompact_Summarize_DisablesThinking pins Thinking=EffortNone on the
// summarize request: glm-5.3-flash burned the whole maxTokens budget on
// reasoning and returned zero text (2026-12-01 compact failure). The chat
// dialect has no separate thinking budget to raise, so hard-off is the only
// safe pairing.
func TestAutoCompact_Summarize_DisablesThinking(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	store, err := short.NewStore(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	session, err := store.CreateSession(tmpDir, "test-model")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	storeMsgs := []*short.TranscriptMessage{
		{UUID: "msg-0", Type: "user", Content: `[{"type":"text","text":"hello"}]`},
	}
	p := &compactCaptureProvider{}
	compactor := NewAutoCompactor(&testEngineMeta{model: "test-model", sessionID: session.SessionID, contextWindow: 100000, provider: p})
	if _, err := compactor.summarizeMessages(context.Background(), storeMsgs, ""); err != nil {
		t.Fatalf("summarizeMessages error: %v", err)
	}
	if p.lastReq == nil {
		t.Fatal("Complete was not called")
	}
	if p.lastReq.Thinking != llm.EffortNone {
		t.Errorf("summarize request Thinking = %q, want EffortNone", p.lastReq.Thinking)
	}
	if p.lastReq.Stream {
		t.Errorf("summarize request Stream = true, want false (non-streaming contract)")
	}
}

// TestAutoCompactor_CompactWithInstructions verifies that custom instructions
// are threaded into the compact prompt sent to the LLM. GetCompactPrompt
// appends "\n\nAdditional Instructions:\n<custom text>" when non-empty
// (prompt.go), so the captured request's last user message must contain that
// marker. Mirrors TS compact.ts:compactConversation(messages, ..., customInstructions, false).
func TestAutoCompactor_CompactWithInstructions(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	custom := "focus on API design decisions"
	p := &compactCaptureProvider{}
	sc := NewAutoCompactor(&testEngineMeta{
		model:         "test-model",
		sessionID:     "test-session",
		contextWindow: 1000,
		provider:      p,
	})

	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("hello, please count ", 600))}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("1 2 3")}},
	}

	if _, err := sc.CompactWithInstructions(context.Background(), msgs, custom); err != nil {
		t.Fatalf("CompactWithInstructions error: %v", err)
	}

	req := p.lastReq
	if req == nil {
		t.Fatal("Complete was not called")
	}
	if len(req.Messages) == 0 {
		t.Fatal("request has no messages")
	}
	// Compact prompt is appended as the last user message.
	last := req.Messages[len(req.Messages)-1]
	if last.Role != types.RoleUser {
		t.Fatalf("last message role = %s, want user", last.Role)
	}
	var lastText string
	for _, b := range last.Content {
		if b.Type == types.ContentTypeText {
			lastText = b.Text
			break
		}
	}
	if lastText == "" {
		t.Fatal("last user message has no text block")
	}
	if !strings.Contains(lastText, "Additional Instructions:\n"+custom) {
		t.Errorf("compact prompt does not contain custom instructions.\nwant substring: %q\n got prompt tail: %q",
			"Additional Instructions:\n"+custom, lastText[max(0, len(lastText)-300):])
	}
}

// TestAutoCompactor_CompactWithInstructions_NoInstructions_OmitsMarker verifies
// the inverse: when customInstructions is empty, the prompt must NOT contain
// the "Additional Instructions:" marker. Guards against accidentally injecting
// it unconditionally.
func TestAutoCompactor_CompactWithInstructions_NoInstructions_OmitsMarker(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	p := &compactCaptureProvider{}
	sc := NewAutoCompactor(&testEngineMeta{
		model:         "test-model",
		sessionID:     "test-session",
		contextWindow: 1000,
		provider:      p,
	})

	msgs := []types.Message{
		// ~2.1K store-estimated tokens alone; with the "hi" message the tail
		// scan exceeds the 2000-token budget, so compact runs.
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("hello ", 1800))}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("hi")}},
	}

	if _, err := sc.CompactWithInstructions(context.Background(), msgs, ""); err != nil {
		t.Fatalf("CompactWithInstructions error: %v", err)
	}

	req := p.lastReq
	if req == nil {
		t.Fatal("Complete was not called")
	}
	last := req.Messages[len(req.Messages)-1]
	var lastText string
	for _, b := range last.Content {
		if b.Type == types.ContentTypeText {
			lastText = b.Text
			break
		}
	}
	if strings.Contains(lastText, "Additional Instructions:") {
		t.Errorf("empty customInstructions must not inject Additional Instructions marker; got prompt tail: %q",
			lastText[max(0, len(lastText)-300):])
	}
}

func TestCompactor_PartialCompact_BoundaryMetadata(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	mp := &compactMockProvider{}
	sc := NewAutoCompactor(&testEngineMeta{model: "test-model", sessionID: "test-session", contextWindow: 200000, provider: mp})

	// Messages exceed the tail budget → goes through PartialCompact.
	// tail budget = min(200000/5, 30000) = 30000 tokens.
	// 5 messages × ~13.4K store-estimated tokens each ≈ 67K > 30K budget →
	// tail keeps the newest messages under budget, head is compacted.
	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("a", 122000))}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("b", 122000))}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("c", 122000))}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("d", 122000))}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("e", 122000))}},
	}

	t.Run("auto_compact_trigger", func(t *testing.T) {
		result, err := sc.Compact(context.Background(), msgs)
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if len(result.Messages) == 0 {
			t.Fatal("expected at least boundary message")
		}
		// Parse boundary metadata from first message.
		boundary := result.Messages[0]
		meta := parseBoundaryMetadata(t, boundary)
		if meta["trigger"] != "auto" {
			t.Errorf("trigger should be %q, got %q", "auto", meta["trigger"])
		}
		// preTokens should reflect actual token count, not 0.
		preTokens, ok := meta["preTokens"].(float64)
		if !ok {
			t.Fatalf("preTokens should be a number, got %T: %v", meta["preTokens"], meta["preTokens"])
		}
		if preTokens == 0 {
			t.Error("preTokens should be > 0 for actual messages, got 0")
		}
	})

	t.Run("manual_compact_trigger", func(t *testing.T) {
		result, err := sc.CompactWithInstructions(context.Background(), msgs, "")
		if err != nil {
			t.Fatalf("CompactWithInstructions: %v", err)
		}
		if len(result.Messages) == 0 {
			t.Fatal("expected at least boundary message")
		}
		boundary := result.Messages[0]
		meta := parseBoundaryMetadata(t, boundary)
		if meta["trigger"] != "manual" {
			t.Errorf("trigger should be %q, got %q", "manual", meta["trigger"])
		}
		preTokens, ok := meta["preTokens"].(float64)
		if !ok {
			t.Fatalf("preTokens should be a number, got %T: %v", meta["preTokens"], meta["preTokens"])
		}
		if preTokens == 0 {
			t.Error("preTokens should be > 0 for actual messages, got 0")
		}
	})
}

// parseBoundaryMetadata extracts compactMetadata from a compact boundary message.
func parseBoundaryMetadata(t *testing.T, msg types.Message) map[string]any {
	t.Helper()
	if len(msg.Content) == 0 {
		t.Fatal("message has no content")
	}
	text := msg.Content[0].Text
	// The boundary content is JSON containing a "compactMetadata" field.
	var contentMap map[string]any
	if err := json.Unmarshal([]byte(text), &contentMap); err != nil {
		t.Fatalf("failed to parse boundary JSON: %v\ncontent: %s", err, text)
	}
	metaRaw, ok := contentMap["compactMetadata"]
	if !ok {
		t.Fatalf("boundary JSON missing compactMetadata field: %s", text)
	}
	meta, ok := metaRaw.(map[string]any)
	if !ok {
		t.Fatalf("compactMetadata should be an object, got %T: %v", metaRaw, metaRaw)
	}
	return meta
}

func TestCompactor_Compact_SmallMessages_NoOp(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	mp := &compactMockProvider{}
	// contextWindow=200000 → tail budget = min(200000/5, 30000) = 30000 tokens.
	sc := NewAutoCompactor(&testEngineMeta{model: "test-model", sessionID: "test-session", contextWindow: 200000, provider: mp})

	// 3 small messages, total ~100 tokens << 30000 budget.
	// findKeepFrom returns len(messages) → "nothing to compact".
	// compact() should return original messages unchanged, NOT [boundary, summary].
	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("hello")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("hi")}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("bye")}},
	}

	result, err := sc.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}

	// Without the no-op gate, compact() returns [boundary, summary] = 2 messages.
	// With the gate, it returns the original 3 messages unchanged.
	if len(result.Messages) != len(msgs) {
		t.Errorf("expected %d messages (no-op), got %d — compact() should not compact when all messages fit in tail budget",
			len(msgs), len(result.Messages))
	}
	// BeforeTokens should equal AfterTokens (nothing was compacted).
	if result.BeforeTokens != result.AfterTokens {
		t.Errorf("BeforeTokens (%d) should equal AfterTokens (%d) for no-op compact",
			result.BeforeTokens, result.AfterTokens)
	}
}

// TestAutoCompactor_Compact_RealContextGate_CJKUnderestimate reproduces the
// 2026-10-04 incident: a CJK conversation whose char-estimated transcript fits
// the tail budget (findKeepFrom → len → noop) while the usage-anchored token
// count — the same number the UI shows, including system prompt, tool schemas
// and the real tokenizer's CJK cost — is far above budget. Compact must not
// noop in that case.
func TestAutoCompactor_Compact_RealContextGate_CJKUnderestimate(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	p := &compactMockProvider{}
	// contextWindow=262144 → tail budget = min(262144/5, 30000) = 30000.
	sc := NewAutoCompactor(&testEngineMeta{model: "qwen", sessionID: "s-cjk", contextWindow: 262144, provider: p})

	// 20 CJK messages × 2200 chars ≈ 44k chars → char estimate 44k×0.65 ≈ 28.6k
	// tokens < 30000 budget, but the last assistant turn carries a usage block
	// anchoring the real context at 100039 tokens (what the API actually bills).
	mkText := func() string {
		return strings.Repeat("这是一段用于校准压缩预算口径的中文测试消息。", 100)
	}
	msgs := make([]types.Message, 0, 20)
	for i := range 20 {
		role := types.RoleUser
		if i%2 == 1 {
			role = types.RoleAssistant
		}
		msgs = append(msgs, types.Message{Role: role, Content: []types.ContentBlock{types.NewTextBlock(mkText())}})
	}
	// Usage anchor on the last assistant message: TokenCountWithEstimation
	// prefers it over the full char estimate.
	msgs = append(msgs, types.Message{
		Role:    types.RoleAssistant,
		Content: []types.ContentBlock{types.NewTextBlock("done")},
		Usage: &types.Usage{
			InputTokens:          99000,
			OutputTokens:         1000,
			CacheReadInputTokens: 39,
		},
	})

	result, err := sc.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if p.compactCallCount == 0 {
		t.Fatal("compact noop'd: summary LLM never called although the usage-anchored context (100039) far exceeds the tail budget (30000)")
	}
	if len(result.Messages) >= len(msgs) {
		t.Errorf("expected compacted message count < %d, got %d", len(msgs), len(result.Messages))
	}
	if result.AfterTokens >= result.BeforeTokens {
		t.Errorf("expected AfterTokens < BeforeTokens after a real compact, got %d -> %d", result.BeforeTokens, result.AfterTokens)
	}
}

// TestAutoCompactor_Compact_RescaleWhenEstimateAlreadyOverBudget covers the
// blind spot of the len-only gate: when the char estimate itself already
// exceeds the keep budget, the first scan stops mid-conversation and the old
// code kept a tail sized ~estimate-budget — which under-counts CJK by ~2.5x,
// so the kept tail far exceeded the real budget and the next auto-compact
// re-triggered. The unified rescale must shrink the split point into
// estimate-space in this case too.
func TestAutoCompactor_Compact_RescaleWhenEstimateAlreadyOverBudget(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	p := &compactMockProvider{}
	// contextWindow=262144 → keep budget 30000.
	sc := NewAutoCompactor(&testEngineMeta{model: "qwen", sessionID: "s-cjk2", contextWindow: 262144, provider: p})

	// 40 CJK messages × 2200 chars → char estimate ≈ 40×1430 ≈ 57.2k, already
	// over the 30000 budget, while the usage anchor says the real context is
	// 100039. Rescaled effective budget ≈ 30000×57.2k/100039 ≈ 17.2k in
	// estimate-space → roughly 11 messages kept, not ~36.
	fixture := strings.Repeat("这是一段用于校准压缩预算口径的中文测试消息。", 100)
	msgs := make([]types.Message, 0, 41)
	for i := range 40 {
		role := types.RoleUser
		if i%2 == 1 {
			role = types.RoleAssistant
		}
		msgs = append(msgs, types.Message{Role: role, Content: []types.ContentBlock{types.NewTextBlock(fixture)}})
	}
	msgs = append(msgs, types.Message{
		Role:    types.RoleAssistant,
		Content: []types.ContentBlock{types.NewTextBlock("done")},
		Usage: &types.Usage{
			InputTokens:          99000,
			OutputTokens:         1000,
			CacheReadInputTokens: 39,
		},
	})

	result, err := sc.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if p.compactCallCount == 0 {
		t.Fatal("compact noop'd: summary LLM never called")
	}
	// Count how many original fixture messages survive in the tail.
	kept := 0
	for _, m := range result.Messages {
		for _, b := range m.Content {
			if b.Type == types.ContentTypeText && strings.Contains(b.Text, "用于校准压缩预算口径") {
				kept++
			}
		}
	}
	// Rescaled tail lands on exactly 11 (deterministic: mock provider, pure
	// integer arithmetic). The old un-rescaled scan kept ≈ 36. A ±10%
	// budget-formula regression trips the tightened window.
	if kept > 13 {
		t.Errorf("kept %d fixture messages: tail not rescaled (expected 11, old behavior ≈36)", kept)
	}
	if kept < 9 {
		t.Errorf("kept only %d fixture messages: rescale overshot (expected 11)", kept)
	}
	if result.AfterTokens >= result.BeforeTokens {
		t.Errorf("expected AfterTokens < BeforeTokens, got %d -> %d", result.BeforeTokens, result.AfterTokens)
	}
}

// TestAutoCompactor_Compact_LastMessageOversized_NotNoop covers the
// findKeepFrom boundary: when the newest message alone exceeds the tail
// budget, the old loop returned i+1 == len on its first iteration, which
// collided with the "everything fits" sentinel and made compact() noop.
// The newest message must be kept unconditionally and the head compacted.
func TestAutoCompactor_Compact_LastMessageOversized_NotNoop(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	p := &compactMockProvider{}
	// contextWindow=1000 → budget = max(min(200, 30000), 2000) = 2000.
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "s-big", contextWindow: 1000, provider: p})

	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("small one")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("small two")}},
		// 40k ASCII chars → 8000 tokens > 2000 budget on its own.
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("x", 40000))}},
	}

	result, err := sc.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if p.compactCallCount == 0 {
		t.Fatal("compact noop'd: the oversized newest message made findKeepFrom return len (sentinel collision)")
	}
	// The oversized tail message must survive verbatim.
	found := false
	for _, m := range result.Messages {
		for _, b := range m.Content {
			if b.Type == types.ContentTypeText && strings.Contains(b.Text, strings.Repeat("x", 100)) {
				found = true
			}
		}
	}
	if !found {
		t.Error("the oversized newest message was not kept in the compact result")
	}
}

func TestAutoCompactor_KeepBudget_Cap30K(t *testing.T) {
	t.Parallel()
	cases := []struct{ window, want int }{
		{384000, 30000}, // cap 生效（旧值 60000）
		{262144, 30000}, // window/5=52428 > 30000 → cap
		{100000, 20000}, // window/5 < cap，比例段不变
		{1000, 2000},    // floor 段不变
	}
	for _, tc := range cases {
		sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "s", contextWindow: tc.window, provider: &compactMockProvider{}})
		if got := sc.keepBudget(); got != tc.want {
			t.Errorf("keepBudget(window=%d) = %d, want %d", tc.window, got, tc.want)
		}
	}
}

// TestCompactor_Compact_MidSizeTranscript_CompressesUnder30KCap: a transcript
// priced between the new cap (30k) and the old cap (60k) must compact. 35
// messages × 12000 chars price at ~1341 store tokens each (0.11·C+21.23) ≈ 47k
// total — under the old 60000 cap everything fit the tail budget (noop); under
// the 30000 cap the head must be summarized.
func TestCompactor_Compact_MidSizeTranscript_CompressesUnder30KCap(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	p := &compactMockProvider{}
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "s-midsize", contextWindow: 384000, provider: p})

	msgs := makeLargeMessages(35, 12000) // ~47k est: fits 60k (noop) but not 30k
	result, err := sc.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if p.compactCallCount == 0 {
		t.Fatal("compact noop'd: 47k transcript fits the old 60000 cap but must compact under 30000")
	}
	if len(result.Messages) >= len(msgs) {
		t.Errorf("result has %d messages, want fewer than the %d input", len(result.Messages), len(msgs))
	}
	if result.AfterTokens >= result.BeforeTokens {
		t.Errorf("expected AfterTokens < BeforeTokens, got %d -> %d", result.BeforeTokens, result.AfterTokens)
	}
}

// TestAutoCompactor_Compact_SingleRound_WholeTranscript covers the keepFrom==0
// branch: an assistant-led transcript is one API-round group, so alignment
// clamps the split to 0 and everything is summarized with no tail kept. The
// result's token bookkeeping (BeforeTokens passthrough, AfterTokens > 0 on the
// built [boundary, summary]) must still be filled in on this branch.
func TestAutoCompactor_Compact_SingleRound_WholeTranscript(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	store, err := short.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	p := &compactMockProvider{}
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "s-whole", contextWindow: 10000, provider: p})

	// Assistant-led pair → single round group; ~2.2k est each, combined over
	// the 2000 budget → keepFrom=1 → align clamps to 0 → whole-transcript path.
	msgs := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("x", 20000))}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("y", 20000))}},
	}

	result, err := sc.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if p.compactCallCount == 0 {
		t.Fatal("compact noop'd: single round over budget must summarize everything")
	}
	wantBefore := TokenCountWithEstimation(msgs)
	if result.BeforeTokens != wantBefore {
		t.Errorf("BeforeTokens = %d, want %d (measured context passthrough)", result.BeforeTokens, wantBefore)
	}
	wantAfter := EstimateMessagesTokens(result.Messages)
	if result.AfterTokens != wantAfter {
		t.Errorf("AfterTokens = %d, want %d (est of built messages)", result.AfterTokens, wantAfter)
	}
	if result.AfterTokens == 0 {
		t.Error("AfterTokens = 0: whole-transcript branch left the post-compact ledger empty")
	}
	if len(result.Messages) != 2 { // [boundary, summary], no tail kept
		t.Errorf("result has %d messages, want 2 (boundary + summary)", len(result.Messages))
	}
}

// ctxRecordingProvider records the context it was handed and returns a fixed summary.
type ctxRecordingProvider struct {
	mu      sync.Mutex
	sawNil  bool
	sawDone bool
	err     error
	text    string
}

func (p *ctxRecordingProvider) Name() string { return "ac-prov" }

func (p *ctxRecordingProvider) Stream(context.Context, *llm.Request) (<-chan llm.StreamEvent, error) {
	return nil, errors.New("ctxRecordingProvider: Stream not used")
}

func (p *ctxRecordingProvider) Complete(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
	p.mu.Lock()
	if ctx == nil {
		p.sawNil = true
	} else if ctx.Err() != nil {
		p.sawDone = true
	}
	text := p.text
	p.mu.Unlock()
	if p.err != nil {
		return nil, p.err
	}
	if text == "" {
		text = "<summary>ac summary</summary>"
	}
	return &llm.Response{
		ID:         "ac-prov",
		Type:       "message",
		Role:       "assistant",
		Model:      "ac-model",
		Content:    []types.ContentBlock{{Type: types.ContentTypeText, Text: text}},
		StopReason: "end_turn",
	}, nil
}

func (p *ctxRecordingProvider) state() (sawNil, sawDone bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sawNil, p.sawDone
}

// TestCompactPartialPathProducesBoundary pins the partial-compact path of
// Compact: boundary marker, kept tail, and the LLM summary.
func TestCompactPartialPathProducesBoundary(t *testing.T) {
	t.Parallel()
	p := &ctxRecordingProvider{}
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "ac-store", contextWindow: 10000, provider: p})

	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("x", 20000))}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("y", 20000))}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("recent")}},
	}
	res, err := sc.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if res.BoundaryMarker == nil {
		t.Error("partial compact produced no boundary marker")
	}
	if len(res.MessagesToKeep) == 0 {
		t.Error("partial compact kept no tail")
	}
	if !strings.Contains(res.Summary, "ac summary") {
		t.Errorf("partial-path CompactResult.Summary = %q, want the LLM summary text", res.Summary)
	}
}

// TestPartialCompactOnlyFailsOnBadSplit pins why compact()'s
// PartialCompact error branch is unreachable: with the split compact()
// guarantees (0 < keepFrom < len) the call cannot fail.
func TestPartialCompactOnlyFailsOnBadSplit(t *testing.T) {
	t.Parallel()
	msgs := []*short.TranscriptMessage{
		{UUID: "a", Type: "user", Content: `[{"type":"text","text":"one"}]`},
		{UUID: "b", Type: "assistant", Content: `[{"type":"text","text":"two"}]`},
		{UUID: "c", Type: "user", Content: `[{"type":"text","text":"three"}]`},
	}
	for _, keepFrom := range []int{1, 2} {
		res, err := short.PartialCompact(msgs, keepFrom, "auto")
		if err != nil {
			t.Errorf("PartialCompact(keepFrom=%d) error = %v, want nil", keepFrom, err)
		}
		if res == nil {
			t.Errorf("PartialCompact(keepFrom=%d) returned a nil result", keepFrom)
		}
	}
	if _, err := short.PartialCompact(msgs, 0, "auto"); err == nil {
		t.Error("PartialCompact(keepFrom=0) must reject the split")
	}
	if _, err := short.PartialCompact(msgs, len(msgs), "auto"); err == nil {
		t.Error("PartialCompact(keepFrom=len) must reject the split")
	}
}

// TestCompactThreadsContext pins the ctx argument on every hop from
// Compact/CompactWithInstructions down to the provider's Complete.
func TestCompactThreadsContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// Partial path (head summarized, tail kept).
	p := &ctxRecordingProvider{}
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "ac-ctx", contextWindow: 10000, provider: p})
	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("x", 20000))}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("y", 20000))}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("recent")}},
	}
	if _, err := sc.CompactWithInstructions(ctx, msgs, "be brief"); err != nil {
		t.Fatalf("CompactWithInstructions: %v", err)
	}
	// Whole-transcript path.
	p2 := &ctxRecordingProvider{}
	sc2 := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "ac-ctx-all", contextWindow: 10000, provider: p2})
	all := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("x", 20000))}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("y", 20000))}},
	}
	if _, err := sc2.Compact(ctx, all); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	for name, prov := range map[string]*ctxRecordingProvider{"partial": p, "whole": p2} {
		sawNil, sawDone := prov.state()
		if sawNil {
			t.Errorf("%s path: provider received a nil context", name)
		}
		if !sawDone {
			t.Errorf("%s path: provider did not see the cancelled context — ctx was dropped on the way", name)
		}
	}
}

// TestCompactNoopLogsRecord pins the noop diagnostic: a transcript that
// fits the tail budget must announce itself as a no-op.
func TestCompactNoopLogsRecord(t *testing.T) {
	t.Parallel()
	rec := &slogCapture{}
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "ac-noop", contextWindow: 200000, provider: &ctxRecordingProvider{}})
	sc.logger = slog.New(rec)

	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("hello")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("hi")}},
	}
	res, err := sc.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if len(res.Messages) != len(msgs) {
		t.Fatalf("noop expected, got %d messages", len(res.Messages))
	}
	log, ok := rec.find("compact:noop", acceptAny)
	if !ok {
		t.Fatal("compact:noop record missing — the noop path is now silent")
	}
	if got := attrInt(log.attrs["messages"]); got != 2 {
		t.Errorf("compact:noop messages attr = %v, want 2", got)
	}
	if got := attrInt(log.attrs["tokens"]); got != int64(res.BeforeTokens) {
		t.Errorf("compact:noop tokens attr = %v, want %d", got, res.BeforeTokens)
	}
}

// TestWholeTranscriptResultFields pins the compact-all result: the summary
// text and the store-basis PreCompactTokens must both be filled in.
func TestWholeTranscriptResultFields(t *testing.T) {
	t.Parallel()
	p := &ctxRecordingProvider{text: "<summary>whole-transcript summary</summary>"}
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "ac-all", contextWindow: 10000, provider: p})
	msgs := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("x", 20000))}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("y", 20000))}},
	}
	res, err := sc.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !strings.Contains(res.Summary, "whole-transcript summary") {
		t.Errorf("CompactResult.Summary = %q, want the LLM summary text", res.Summary)
	}
	shortMsgs := short.EngineMessagesToStore(msgs)
	wantPre := sc.estimateStoreTokens(shortMsgs)
	if res.PreCompactTokens != wantPre {
		t.Errorf("PreCompactTokens = %d, want %d (store-estimate basis)", res.PreCompactTokens, wantPre)
	}
}

// TestSummarizeErrorWrapsCause pins the wrapping of summarizer failures on
// both compact paths: the caller must be able to unwrap the provider error.
func TestSummarizeErrorWrapsCause(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("provider exploded")

	partial := &ctxRecordingProvider{err: sentinel}
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "ac-err-partial", contextWindow: 10000, provider: partial})
	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("x", 20000))}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("y", 20000))}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("recent")}},
	}
	_, err := sc.Compact(context.Background(), msgs)
	if !errors.Is(err, sentinel) {
		t.Errorf("partial path error = %v, want it to wrap %v", err, sentinel)
	}

	whole := &ctxRecordingProvider{err: sentinel}
	sc2 := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "ac-err-whole", contextWindow: 10000, provider: whole})
	all := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("x", 20000))}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("y", 20000))}},
	}
	_, err = sc2.Compact(context.Background(), all)
	if !errors.Is(err, sentinel) {
		t.Errorf("whole-transcript path error = %v, want it to wrap %v", err, sentinel)
	}
}

// TestSummarizeFailureLogged pins the failure diagnostic emitted before
// the summarizer error is returned.
func TestSummarizeFailureLogged(t *testing.T) {
	t.Parallel()
	rec := &slogCapture{}
	p := &ctxRecordingProvider{err: errors.New("boom")}
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "ac-faillog", contextWindow: 10000, provider: p})
	sc.logger = slog.New(rec)

	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("x", 20000))}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("y", 20000))}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("recent")}},
	}
	if _, err := sc.Compact(context.Background(), msgs); err == nil {
		t.Fatal("Compact must fail when the summarizer fails")
	}
	log, ok := rec.find("compact:summarize_failed", acceptAny)
	if !ok {
		t.Fatal("compact:summarize_failed record missing")
	}
	if got := log.attrs["error"]; got == nil {
		t.Error("compact:summarize_failed carries no error attribute")
	}
	if got := log.attrs["model"]; got != "m" {
		t.Errorf("compact:summarize_failed model attr = %v, want %q", got, "m")
	}
}

// TestSummarizeRequestLogged pins the request-shape diagnostic, including
// the max-tokens value the request actually carried.
func TestSummarizeRequestLogged(t *testing.T) {
	t.Parallel()
	rec := &slogCapture{}
	p := &ctxRecordingProvider{}
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "ac-reqlog", contextWindow: 10000, provider: p})
	sc.logger = slog.New(rec)

	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("x", 20000))}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("y", 20000))}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("recent")}},
	}
	if _, err := sc.Compact(context.Background(), msgs); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	log, ok := rec.find("compact:summarize_request", acceptAny)
	if !ok {
		t.Fatal("compact:summarize_request record missing")
	}
	if got := attrInt(log.attrs["maxTokens"]); got != 16000 {
		t.Errorf("compact:summarize_request maxTokens attr = %v, want 16000", got)
	}
	if got, _ := log.attrs["model"].(string); got != "m" {
		t.Errorf("compact:summarize_request model attr = %v, want %q", got, "m")
	}
	if got := attrInt(log.attrs["contextWindow"]); got != 10000 {
		t.Errorf("compact:summarize_request contextWindow attr = %v, want 10000", got)
	}
}

// TestSummaryLogPreview pins the llm_summary diagnostic: the preview is
// capped at exactly 200 chars of the raw (pre-format) summary.
func TestSummaryLogPreview(t *testing.T) {
	t.Parallel()
	rec := &slogCapture{}
	raw := "<summary>" + strings.Repeat("z", 300) + "</summary>"
	p := &ctxRecordingProvider{text: raw}
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "ac-prev", contextWindow: 10000, provider: p})
	sc.logger = slog.New(rec)

	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("x", 20000))}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("y", 20000))}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("recent")}},
	}
	if _, err := sc.Compact(context.Background(), msgs); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	log, ok := rec.find("compact:llm_summary", acceptAny)
	if !ok {
		t.Fatal("compact:llm_summary record missing")
	}
	preview, _ := log.attrs["raw_preview"].(string)
	if len(preview) != 200 {
		t.Errorf("raw_preview length = %d, want exactly 200 (raw summary is %d chars)", len(preview), len(raw))
	}
	if got := attrInt(log.attrs["raw_len"]); got != int64(len(raw)) {
		t.Errorf("raw_len attr = %v, want %d", got, len(raw))
	}
	if got, _ := log.attrs["has_summary_tag"].(bool); !got {
		t.Errorf("has_summary_tag attr = %v, want true", got)
	}
	if got, _ := log.attrs["formatted_len"].(int64); got == 0 {
		t.Errorf("formatted_len attr = %v, want the formatted summary length", got)
	}
}

// TestEstimateStoreTokensExact pins the accumulator's start value: the sum
// must be the estimator values and nothing else.
func TestEstimateStoreTokensExact(t *testing.T) {
	t.Parallel()
	sc := &AutoCompactor{estimator: func(string) int { return 7 }}
	msgs := []*short.TranscriptMessage{
		{UUID: "a", Type: "user", Content: "one"},
		{UUID: "b", Type: "assistant", Content: "two"},
		{UUID: "c", Type: "user", Content: "three"},
	}
	if got := sc.estimateStoreTokens(msgs); got != 21 {
		t.Errorf("estimateStoreTokens = %d, want 21 (3 × 7)", got)
	}
	if got := sc.estimateStoreTokens(nil); got != 0 {
		t.Errorf("estimateStoreTokens(nil) = %d, want 0", got)
	}
}

// TestFindKeepFromBudgetBoundary pins the budget test at the exact
// boundary: a tail whose total equals the budget still fits.
func TestFindKeepFromBudgetBoundary(t *testing.T) {
	t.Parallel()
	sc := &AutoCompactor{estimator: func(string) int { return 100 }}
	msgs := []*short.TranscriptMessage{
		{UUID: "m0", Type: "user", Content: "a"},
		{UUID: "m1", Type: "assistant", Content: "b"},
		{UUID: "m2", Type: "user", Content: "c"},
		{UUID: "m3", Type: "assistant", Content: "d"},
	}
	// Tail m1..m3 costs exactly 300: an exactly-fitting tail is kept.
	if got := sc.findKeepFromBudget(msgs, 300); got != 1 {
		t.Errorf("findKeepFromBudget(budget 300) = %d, want 1 (m1..m3 = 300 fits exactly)", got)
	}
	// One token less and m1 no longer fits.
	if got := sc.findKeepFromBudget(msgs, 299); got != 2 {
		t.Errorf("findKeepFromBudget(budget 299) = %d, want 2", got)
	}
}

// TestRescaleOnlyWhenMeasuredExceedsBudget pins the rescale gate at
// beforeTokens == keepBudget: an exactly-fitting measured context must not be
// rescaled (which would rescale the budget to the full estimate and noop).
func TestRescaleOnlyWhenMeasuredExceedsBudget(t *testing.T) {
	t.Parallel()
	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("x", 20000))}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("y", 20000))}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("z", 20000))}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock("recent")}},
	}
	before := TokenCountWithEstimation(msgs)
	if before < 2000 || before > 30000 {
		t.Fatalf("fixture measured %d tokens, want it inside the keepBudget clamp [2000,30000]", before)
	}
	p := &ctxRecordingProvider{}
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "ac-gate", contextWindow: 5 * before, provider: p})

	shortMsgs := short.EngineMessagesToStore(msgs)
	if sc.estimateStoreTokens(shortMsgs) <= before {
		t.Fatalf("fixture must estimate above the measured context for the split to matter")
	}

	res, err := sc.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if res.BoundaryMarker == nil {
		t.Errorf("compact noop'd at beforeTokens == keepBudget: the rescale gate must be strictly greater")
	}
	if res.AfterTokens >= res.BeforeTokens {
		t.Errorf("AfterTokens = %d, BeforeTokens = %d: an exactly-fitting measured context must still split",
			res.AfterTokens, res.BeforeTokens)
	}
}

// TestSummarizeScansAllHeadMessages pins the conversation-text scan: a
// head whose first message has no extractable text must still be summarizable.
func TestSummarizeScansAllHeadMessages(t *testing.T) {
	t.Parallel()
	p := &ctxRecordingProvider{}
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "ac-scan", contextWindow: 10000, provider: p})

	shortMsgs := []*short.TranscriptMessage{
		{UUID: "a", Type: "user", Content: `[{"type":"image"}]`},
		{UUID: "b", Type: "user", Content: `[{"type":"text","text":"real content"}]`},
	}
	// The scan's only effect is the extractable-text gate: stopping at the
	// first (textless) message turns a summarizable head into an error.
	if _, err := sc.summarizeMessages(context.Background(), shortMsgs, ""); err != nil {
		t.Fatalf("summarizeMessages: %v — the conversation scan stopped at the first (textless) message", err)
	}
}

// TestSummarizeRequestShape pins the summarizer request: max tokens, the
// media strip and the API normalization (empty thinking blocks dropped).
func TestSummarizeRequestShape(t *testing.T) {
	t.Parallel()
	p := &compactCaptureProvider{}
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "ac-req", contextWindow: 10000, provider: p})

	shortMsgs := []*short.TranscriptMessage{
		{UUID: "u", Type: "user", Content: `[{"type":"text","text":"look at this"},{"type":"image","source":{"type":"base64"}}]`},
		{UUID: "a", Type: "assistant", Content: `[{"type":"thinking","thinking":""},{"type":"text","text":"noted"}]`},
	}
	if _, err := sc.summarizeMessages(context.Background(), shortMsgs, ""); err != nil {
		t.Fatalf("summarizeMessages: %v", err)
	}
	req := p.lastReq
	if req == nil {
		t.Fatal("Complete was not called")
	}
	if req.MaxTokens != 16000 {
		t.Errorf("request MaxTokens = %d, want 16000", req.MaxTokens)
	}
	var images, emptyThinking int
	for _, m := range req.Messages {
		for _, b := range m.Content {
			switch b.Type {
			case types.ContentTypeImage:
				images++
			case types.ContentTypeThinking:
				if b.Thinking == "" {
					emptyThinking++
				}
			}
		}
	}
	if images != 0 {
		t.Errorf("summarizer request carries %d image blocks, want 0 (media stripped)", images)
	}
	if emptyThinking != 0 {
		t.Errorf("summarizer request carries %d empty thinking blocks, want 0 (normalized)", emptyThinking)
	}
}

// TestSummaryBlockSelection pins which response block becomes the summary:
// the first text block that actually carries text.
func TestSummaryBlockSelection(t *testing.T) {
	t.Parallel()
	p := &blockOnlyProvider{}
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "ac-blocks", contextWindow: 10000, provider: p})

	shortMsgs := []*short.TranscriptMessage{
		{UUID: "u", Type: "user", Content: `[{"type":"text","text":"content"}]`},
	}
	text, err := sc.summarizeMessages(context.Background(), shortMsgs, "")
	if err != nil {
		t.Fatalf("summarizeMessages: %v", err)
	}
	if !strings.Contains(text, "the real summary") {
		t.Errorf("summary = %q, want the FIRST usable text block (non-text and empty blocks skipped, later blocks ignored)", text)
	}
}

// blockOnlyProvider answers with a block sequence that separates the three
// selection conditions.
type blockOnlyProvider struct{}

func (p *blockOnlyProvider) Name() string { return "ac-blocks" }

func (p *blockOnlyProvider) Stream(context.Context, *llm.Request) (<-chan llm.StreamEvent, error) {
	return nil, errors.New("blockOnlyProvider: Stream not used")
}

func (p *blockOnlyProvider) Complete(_ context.Context, _ *llm.Request) (*llm.Response, error) {
	return &llm.Response{
		ID:   "blocks",
		Type: "message",
		Role: "assistant",
		Content: []types.ContentBlock{
			{Type: types.ContentTypeThinking, Text: "wrong block"},
			{Type: types.ContentTypeText, Text: ""},
			{Type: types.ContentTypeText, Text: "<summary>the real summary</summary>"},
			{Type: types.ContentTypeText, Text: "<summary>a later text block</summary>"},
		},
		StopReason: "end_turn",
	}, nil
}

// TestSummaryMessageSuppressesFollowUp pins the continuation instruction
// on the post-compact summary message.
func TestSummaryMessageSuppressesFollowUp(t *testing.T) {
	t.Parallel()
	p := &ctxRecordingProvider{text: "<summary>keep going</summary>"}
	sc := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "ac-followup", contextWindow: 10000, provider: p})
	msgs := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("x", 20000))}},
		{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock(strings.Repeat("y", 20000))}},
	}
	res, err := sc.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	var found bool
	for _, m := range res.Messages {
		for _, b := range m.Content {
			if strings.Contains(b.Text, "Continue the conversation from where it left off") {
				found = true
			}
		}
	}
	if !found {
		t.Error("summary message lost the resume-directly continuation (suppressFollowUp)")
	}
}

// TestRemoveOrphanedToolResults pins the orphan filter block by block:
// matched results and plain text stay, unmatched results go, and only user
// messages are rewritten.
func TestRemoveOrphanedToolResults(t *testing.T) {
	t.Parallel()
	msgs := []types.Message{
		{Role: types.RoleUser, Content: []types.ContentBlock{
			types.NewTextBlock("keep me"),
			{Type: types.ContentTypeToolResult, ToolUseID: "gone"},
			{Type: types.ContentTypeToolResult, ToolUseID: "kept_1"},
		}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolUse, ID: "kept_1", Name: "Bash"},
		}},
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolResult, ToolUseID: "kept_1"},
			types.NewTextBlock("tail"),
		}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolResult, ToolUseID: "assistant_orphan"},
		}},
	}

	got := removeOrphanedToolResults(msgs)
	if len(got) != 4 {
		t.Fatalf("message count = %d, want 4 (no message is dropped whole)", len(got))
	}
	type blockKey struct {
		msg  int
		kind string
		id   string
	}
	var keys []blockKey
	for i, m := range got {
		for _, b := range m.Content {
			keys = append(keys, blockKey{i, string(b.Type), b.ToolUseID + b.ID})
		}
	}
	want := []blockKey{
		{0, string(types.ContentTypeText), ""},
		{0, string(types.ContentTypeToolResult), "kept_1"},
		{1, string(types.ContentTypeToolUse), "kept_1"},
		{2, string(types.ContentTypeToolResult), "kept_1"},
		{2, string(types.ContentTypeText), ""},
		{3, string(types.ContentTypeToolResult), "assistant_orphan"},
	}
	if len(keys) != len(want) {
		t.Fatalf("blocks after filtering = %v, want %v", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("blocks after filtering = %v, want %v", keys, want)
		}
	}
}

// TestExtractTextToolResultSeparator pins the space that separates a tool
// result's text from the following block in the summarizer transcript.
func TestExtractTextToolResultSeparator(t *testing.T) {
	t.Parallel()
	content := `[{"type":"tool_result","tool_use_id":"t1","content":"\"first\""},{"type":"tool_result","tool_use_id":"t2","content":"\"second\""}]`
	if got := extractTextFromShortContent(content); got != `"first" "second"` {
		t.Errorf("extractTextFromShortContent = %q, want %q (space-separated)", got, `"first" "second"`)
	}
}

// TestEngineMessagesToStoreDegradesUnserializable pins the converter's
// degrade-don't-fail contract (now enforced by its error-free signature):
// messages with broken JSON still convert, degrading in place.
func TestEngineMessagesToStoreDegradesUnserializable(t *testing.T) {
	t.Parallel()
	msgs := []types.Message{
		{Role: types.RoleAssistant, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolUse, ID: "t1", Name: "Bash", Input: json.RawMessage(`{"broken":`)},
		}},
		{Role: types.RoleUser, Content: []types.ContentBlock{
			{Type: types.ContentTypeToolResult, ToolUseID: "t1", Content: json.RawMessage(`{"also":`)},
		}},
	}
	stored := short.EngineMessagesToStore(msgs)
	if len(stored) != 2 {
		t.Fatalf("converted %d messages, want 2", len(stored))
	}
}

// ---------------------------------------------------------------------------
// Extraction-wait rescale pins
// ---------------------------------------------------------------------------

// transcriptMsgs builds a store transcript with the given content strings,
// alternating user/assistant so each message is its own API round.
func transcriptMsgs(contents ...string) []*short.TranscriptMessage {
	roles := []string{"user", "assistant"}
	out := make([]*short.TranscriptMessage, 0, len(contents))
	for i, c := range contents {
		out = append(out, &short.TranscriptMessage{
			UUID:    fmt.Sprintf("acg-%d", i),
			Type:    roles[i%2],
			Content: c,
		})
	}
	return out
}

// The rescale trigger is "the estimate total is usable", i.e. non-zero: a
// transcript estimated at exactly one token must still be rescaled, otherwise
// a measured context of 100k against an 8k keep budget keeps the whole tail.
func TestRescaledKeepFrom_RescalesWhenEstimateIsOneToken(t *testing.T) {
	t.Parallel()
	ac := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "acg-rescale", contextWindow: 40000})
	// utils.EstimateTokens("hello") == 1, so the transcript estimate is 1.
	msgs := transcriptMsgs("hello", "", "")
	if got := ac.rescaledKeepFrom(msgs, 100000); got != 1 {
		t.Errorf("rescaledKeepFrom = %d, want 1 (estTotal 1 must still rescale the budget)", got)
	}
}

// estTotal 0 (every store content empty) has no usable ratio: the plain scan's
// verdict stands, and the rescale branch must not divide by it.
func TestRescaledKeepFrom_SkipsRescaleWhenEstimateIsZero(t *testing.T) {
	t.Parallel()
	ac := NewAutoCompactor(&testEngineMeta{model: "m", sessionID: "acg-rescale0", contextWindow: 40000})
	msgs := transcriptMsgs("", "", "")
	if got := ac.rescaledKeepFrom(msgs, 100000); got != len(msgs) {
		t.Errorf("rescaledKeepFrom = %d, want %d (estTotal 0 keeps the plain scan)", got, len(msgs))
	}
}

// With nothing orphaned the function must hand back the caller's own slice:
// the copy path is reserved for messages that actually lost a block.
func TestRemoveOrphanedToolResults_KeepsInputSliceWhenNothingIsOrphaned(t *testing.T) {
	t.Parallel()
	msgs := []types.Message{
		{Role: types.RoleSystem, Content: []types.ContentBlock{types.NewTextBlock("boundary")}},
		{Role: types.RoleAssistant, Content: []types.ContentBlock{types.NewToolUseBlock("tu_1", "Read", json.RawMessage(`{}`))}},
		{Role: types.RoleUser, Content: []types.ContentBlock{
			types.NewTextBlock("plain user turn"),
			types.NewToolResultBlock("tu_1", json.RawMessage(`"ok"`), false),
		}},
		{Role: types.RoleUser},
	}
	out := removeOrphanedToolResults(msgs)
	if len(out) != len(msgs) {
		t.Fatalf("result length = %d, want %d", len(out), len(msgs))
	}
	if &out[0] != &msgs[0] {
		t.Error("nothing was orphaned but a copy was returned — the no-op path must return the input slice")
	}
	if out[3].Content != nil {
		t.Errorf("user message with no blocks got Content %#v, want nil (it was not rebuilt)", out[3].Content)
	}
	if len(out[2].Content) != 2 || string(out[2].Content[1].Content) != `"ok"` {
		t.Errorf("user message content = %+v, want the original two blocks", out[2].Content)
	}
}
