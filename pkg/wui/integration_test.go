package wui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/engine"
	"github.com/liuy/gbot/pkg/hub"
	"github.com/liuy/gbot/pkg/llm"
	"github.com/liuy/gbot/pkg/memory/short"
	"github.com/liuy/gbot/pkg/tool"
	"github.com/liuy/gbot/pkg/tool/message"
	"github.com/liuy/gbot/pkg/types"
)

// ---- Section 1: New() constructor + registerEngine() ----

// TestNew_RegistersAllEngines verifies that New() iterates all engines in
// the manager and creates a slot for each one, plus sets the active engine.
func TestNew_RegistersAllEngines(t *testing.T) {
	mgr := engine.NewEngineManager()

	h1 := hub.NewHub()
	eng1 := engine.New(&engine.Params{EngineID: "main"})
	eng1.SetDispatcher(h1)
	mgr.Add(&engine.EngineViewState{ID: "main", Name: "main", Engine: eng1})

	h2 := hub.NewHub()
	eng2 := engine.New(&engine.Params{EngineID: "e2"})
	eng2.SetDispatcher(h2)
	mgr.Add(&engine.EngineViewState{ID: "e2", Name: "agent-2", Engine: eng2})

	c := New(mgr, nil, nil)
	t.Cleanup(c.Stop)

	c.slotsMu.RLock()
	mainSlot, mainOk := c.slots["main"]
	e2Slot, e2Ok := c.slots["e2"]
	c.slotsMu.RUnlock()

	if !mainOk || mainSlot == nil {
		t.Fatal("slot for 'main' not created")
	}
	if !e2Ok || e2Slot == nil {
		t.Fatal("slot for 'e2' not created")
	}
	if mainSlot.engineID != "main" {
		t.Errorf("main slot engineID = %q, want 'main'", mainSlot.engineID)
	}
	if e2Slot.engineID != "e2" {
		t.Errorf("e2 slot engineID = %q, want 'e2'", e2Slot.engineID)
	}
	if mainSlot.hub == nil {
		t.Error("main slot hub is nil")
	}
	if e2Slot.hub == nil {
		t.Error("e2 slot hub is nil")
	}

	if c.ActiveID() != "main" {
		t.Errorf("ActiveID = %q, want 'main' (first engine is active)", c.ActiveID())
	}

	// Slots are created but not marked active until a WS connection triggers
	// serveChatWS → switchEngine. This is by design: the active flag gates
	// live event delivery, which only starts after a client connects.
	if e2Slot.active.Load() {
		t.Error("e2 slot should NOT be active (no WS connection)")
	}
}

// TestNew_HubEventsReachWS verifies that events dispatched via an engine's
// hub reach the WS through the engineHubShim subscription set up by New().
func TestNew_HubEventsReachWS(t *testing.T) {
	mgr := engine.NewEngineManager()
	h := hub.NewHub()
	eng := engine.New(&engine.Params{EngineID: "main"})
	eng.SetDispatcher(h)
	mgr.Add(&engine.EngineViewState{ID: "main", Name: "main", Engine: eng})

	c := New(mgr, nil, nil)
	t.Cleanup(c.Stop)

	ws := dialAndStore(t, c)

	h.Dispatch(types.QueryEvent{Type: types.EventTextDelta, Text: "from-hub"})

	msg := readWSMessage(t, ws)
	var env struct {
		Event struct {
			Text string `json:"text"`
		} `json:"event"`
	}
	if err := json.Unmarshal(msg, &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Event.Text != "from-hub" {
		t.Errorf("event.text = %q, want 'from-hub'", env.Event.Text)
	}
}

// TestRegisterEngine_CreatesSlotAndSubscribes verifies registerEngine
// creates a slot and subscribes the connector to the engine's hub.
func TestRegisterEngine_CreatesSlotAndSubscribes(t *testing.T) {
	mgr := engine.NewEngineManager()
	h1 := hub.NewHub()
	eng1 := engine.New(&engine.Params{EngineID: "main"})
	eng1.SetDispatcher(h1)
	mgr.Add(&engine.EngineViewState{ID: "main", Name: "main", Engine: eng1})

	c := New(mgr, nil, nil)
	t.Cleanup(c.Stop)

	h2 := hub.NewHub()
	eng2 := engine.New(&engine.Params{EngineID: "e2"})
	eng2.SetDispatcher(h2)

	c.RegisterEngine(&engine.EngineViewState{ID: "e2", Name: "agent-2", Engine: eng2})

	c.slotsMu.RLock()
	e2Slot := c.slots["e2"]
	c.slotsMu.RUnlock()

	if e2Slot == nil {
		t.Fatal("slot for 'e2' not created after RegisterEngine")
	}
	if e2Slot.engineID != "e2" {
		t.Errorf("engineID = %q, want 'e2'", e2Slot.engineID)
	}
	if e2Slot.hub == nil {
		t.Error("hub is nil")
	}
	if e2Slot.unsubscribe == nil {
		t.Error("unsubscribe func is nil — not subscribed")
	}
	// Field-clear mutants on the slot literal must fail here: a nil
	// taskToolIDs panics on the first Task tool event, and nil jobs maps
	// panic in the lifecycle/tail/capture paths.
	if e2Slot.taskToolIDs == nil {
		t.Error("taskToolIDs map is nil")
	}
	if e2Slot.jobView == nil || e2Slot.streams == nil {
		t.Error("jobs maps are nil — registerEngine must initialize them")
	}
	// The streams map must carry the "" chat-root region from construction:
	// a slot without it renders no takeover snapshot until an event arrives.
	e2Slot.ssMu.Lock()
	root := e2Slot.streams[""]
	e2Slot.ssMu.Unlock()
	if root == nil {
		t.Error("streams map has no \"\" chat-root region — registerEngine must install it")
	}
}

// TestRegisterEngine_Idempotent verifies that registering the same engine
// ID twice is a no-op: only one slot exists and no double subscription.
func TestRegisterEngine_Idempotent(t *testing.T) {
	mgr := engine.NewEngineManager()
	h := hub.NewHub()
	eng := engine.New(&engine.Params{EngineID: "main"})
	eng.SetDispatcher(h)
	mgr.Add(&engine.EngineViewState{ID: "main", Name: "main", Engine: eng})

	c := New(mgr, nil, nil)
	t.Cleanup(c.Stop)

	// Register the same engine again.
	c.RegisterEngine(&engine.EngineViewState{ID: "main", Name: "main", Engine: eng})

	c.slotsMu.RLock()
	slotCount := len(c.slots)
	c.slotsMu.RUnlock()

	if slotCount != 1 {
		t.Fatalf("slots count = %d, want 1 (duplicate registerEngine should be no-op)", slotCount)
	}
}

// ---- Section 2: engineAdapter delegates ----

// TestEngineAdapter_Delegates verifies that each engineAdapter method
// correctly forwards to the underlying *engine.Engine. This exercises the
// thin wrapper layer that is otherwise 0% covered (tests use mockEngine).
func TestEngineAdapter_Delegates(t *testing.T) {
	h := hub.NewHub()
	eng := engine.New(&engine.Params{
		EngineID: "main",
		Model:    "test-model",
	})
	eng.SetDispatcher(h)

	a := &engineAdapter{eng: eng}

	// --- Read-only delegates ---

	if a.EngineID() != "main" {
		t.Errorf("EngineID() = %q, want 'main'", a.EngineID())
	}
	if a.Model() != "test-model" {
		t.Errorf("Model() = %q, want 'test-model'", a.Model())
	}

	// Messages() on a fresh engine returns nil — that's valid.
	a.Messages()

	tools := a.Tools()
	if tools == nil {
		t.Error("Tools() = nil, want empty map")
	}

	if a.IsBusy() {
		t.Error("IsBusy() = true, want false")
	}

	if a.SystemPrompt() != "" {
		t.Errorf("SystemPrompt() = %q, want empty", a.SystemPrompt())
	}

	tl := a.TaskList()
	if tl == nil {
		t.Error("TaskList() = nil, want non-nil")
	}

	if a.ProjectDir() != "" {
		t.Errorf("ProjectDir() = %q, want empty", a.ProjectDir())
	}

	// SessionID on a fresh engine is empty until NewSession is called.
	a.SessionID()

	// --- State-mutating delegates ---

	a.SetMaxTokens(8000)
	a.SetInputModalities([]string{"text", "image"})
	a.UpdateAutoCompactConfig(engine.AutoCompactConfig{ContextWindow: 100000})

	// Abort should not panic.
	a.Abort()
}

// TestEngineAdapter_RemainingDelegates covers the adapter methods that
// require heavier engine setup: Query, EnqueueAttachment, RemoveAttachment,
// ListSessions, SetProvider.
func TestEngineAdapter_RemainingDelegates(t *testing.T) {
	h := hub.NewHub()
	eng := engine.New(&engine.Params{
		EngineID: "main",
		Model:    "test-model",
	})
	eng.SetDispatcher(h)
	a := &engineAdapter{eng: eng}

	// EnqueueAttachment + RemoveAttachment
	a.EnqueueAttachment(types.QueuedItem{
		Value: "test",
		UUID:  "uuid-1",
		Mode:  types.ItemModePrompt,
	})
	removed := a.RemoveAttachment("uuid-1")
	if !removed {
		t.Error("RemoveAttachment(uuid-1) = false, want true")
	}

	// ListSessions — engine without a store returns an error.
	_, err := a.ListSessions(50)
	if err == nil {
		t.Error("ListSessions on engine without store: error = nil, want non-nil")
	}

	// Query — fires on a background goroutine. Use a canceled context so it
	// exits immediately without calling the LLM.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a.Query(ctx, "test message", "")

	// SetProvider — nil is safe (clears the provider).
	a.SetProvider(nil)
	if a.Provider() != nil {
		t.Error("Provider() != nil after SetProvider(nil)")
	}
}

// TestEngineAdapter_RewindTo verifies the adapter discards the result
// and returns only the error from engine.RewindTo.
func TestEngineAdapter_RewindTo(t *testing.T) {
	h := hub.NewHub()
	eng := engine.New(&engine.Params{EngineID: "main"})
	eng.SetDispatcher(h)
	a := &engineAdapter{eng: eng}

	err := a.RewindTo(0)
	if err == nil {
		return
	}
	// RewindTo(0) on an empty engine may error (e.g. "index out of range")
	// or succeed — both are acceptable. The test verifies no panic.
	if err.Error() == "" {
		t.Error("RewindTo returned an error with empty message")
	}
}

// TestEngineAdapter_SetProviderSetModel verifies SetProvider and SetModel
// round-trip through Provider() and Model().
func TestEngineAdapter_SetProviderSetModel(t *testing.T) {
	h := hub.NewHub()
	eng := engine.New(&engine.Params{EngineID: "main"})
	eng.SetDispatcher(h)
	a := &engineAdapter{eng: eng}

	if a.Provider() != nil {
		t.Error("Provider() should be nil before SetProvider")
	}

	a.SetModel("new-model")
	if a.Model() != "new-model" {
		t.Errorf("Model() = %q, want 'new-model'", a.Model())
	}
}

// ---- Section 3: handleAsk ----

// TestHandleAsk_NilAskNoOp verifies that handleAsk does not panic or
// produce a WS message when the Ask field is nil.
func TestHandleAsk_NilAskNoOp(t *testing.T) {
	c := newTestConnector(t)
	ws := dialAndStore(t, c)

	c.handleAsk(types.QueryEvent{Type: types.EventAsk, Ask: nil})

	// No WS message should arrive: write something else and verify only
	// that arrives (handleAsk with nil Ask is a silent no-op).
	// We verify by checking that no pending asks were created.
	c.pendingMu.Lock()
	pendingCount := len(c.pendingAsks)
	c.pendingMu.Unlock()

	if pendingCount != 0 {
		t.Errorf("pendingAsks count = %d, want 0 (nil Ask should be no-op)", pendingCount)
	}

	// Verify the WS is still alive by sending a normal event.
	c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "still alive"})
	msg := readWSMessage(t, ws)
	var env struct {
		Event struct {
			Text string `json:"text"`
		} `json:"event"`
	}
	if err := json.Unmarshal(msg, &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Event.Text != "still alive" {
		t.Errorf("event.text = %q, want 'still alive'", env.Event.Text)
	}
}

// TestHandleAsk_InputKind verifies that AskInput kind maps to "input"
// in the outbound payload.
func TestHandleAsk_InputKind(t *testing.T) {
	c := newTestConnector(t)
	ws := dialAndStore(t, c)

	c.handleAsk(types.QueryEvent{
		Type: types.EventAsk,
		Ask: &types.AskEvent{
			Kind:   types.AskInput,
			Prompt: "Enter a value:",
		},
	})

	msg := readWSMessage(t, ws)
	var got struct {
		Type   string `json:"type"`
		Kind   string `json:"kind"`
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal(msg, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Type != "ask" {
		t.Errorf("type = %q, want 'ask'", got.Type)
	}
	if got.Kind != "input" {
		t.Errorf("kind = %q, want 'input'", got.Kind)
	}
	if got.Prompt != "Enter a value:" {
		t.Errorf("prompt = %q, want 'Enter a value:'", got.Prompt)
	}
}

// TestHandleAsk_InputKind_DeadlineWireSerialization verifies the
// deadline_unix field is emitted only for input-kind asks with a non-zero
// Deadline, and omitted otherwise. Permission asks never carry it.
func TestHandleAsk_InputKind_DeadlineWireSerialization(t *testing.T) {
	t.Run("input_kind_zero_deadline_omits_field", func(t *testing.T) {
		c := newTestConnector(t)
		ws := dialAndStore(t, c)

		c.handleAsk(types.QueryEvent{
			Type: types.EventAsk,
			Ask: &types.AskEvent{
				Kind:   types.AskInput,
				Prompt: "pw?",
				// Deadline zero-value
			},
		})

		msg := readWSMessage(t, ws)
		var raw map[string]any
		if err := json.Unmarshal(msg, &raw); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, present := raw["deadline_unix"]; present {
			t.Errorf("deadline_unix present in payload, want omitted for zero deadline: %v", raw["deadline_unix"])
		}
	})

	t.Run("input_kind_nonzero_deadline_emits_unix", func(t *testing.T) {
		c := newTestConnector(t)
		ws := dialAndStore(t, c)

		// Fixed deadline (not time.Now — avoids flaky time-based weak pattern).
		dl := time.Unix(1800000000, 0) // ~2027-01-15
		c.handleAsk(types.QueryEvent{
			Type: types.EventAsk,
			Ask: &types.AskEvent{
				Kind:     types.AskInput,
				Prompt:   "pw?",
				Deadline: dl,
			},
		})

		msg := readWSMessage(t, ws)
		var got struct {
			DeadlineUnix int64 `json:"deadline_unix"`
		}
		if err := json.Unmarshal(msg, &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.DeadlineUnix != dl.Unix() {
			t.Errorf("deadline_unix = %d, want %d", got.DeadlineUnix, dl.Unix())
		}
	})

	t.Run("permission_kind_never_emits_deadline", func(t *testing.T) {
		c := newTestConnector(t)
		ws := dialAndStore(t, c)

		// Permission kind with non-zero Deadline (edge case — should still omit).
		dl := time.Unix(1800000000, 0)
		c.handleAsk(types.QueryEvent{
			Type: types.EventAsk,
			Ask: &types.AskEvent{
				Kind:     types.AskPermission,
				ToolName: "Bash",
				Deadline: dl,
			},
		})

		msg := readWSMessage(t, ws)
		var raw map[string]any
		if err := json.Unmarshal(msg, &raw); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, present := raw["deadline_unix"]; present {
			t.Errorf("deadline_unix present in permission-kind payload, want omitted")
		}
	})
}

// ---- Section 4: onEngineEvent Ask for inactive engine ----

// TestOnEngineEvent_AskDroppedForInactiveEngine verifies that Ask events
// from inactive engines are silently dropped (no WS message, no pending ask).
func TestOnEngineEvent_AskDroppedForInactiveEngine(t *testing.T) {
	c := newTestConnector(t)
	_, hubB := addMockEngine(t, c, "engineB")

	// engineB is not the active engine.
	if c.ActiveID() != "main" {
		t.Fatalf("ActiveID = %q, want 'main'", c.ActiveID())
	}

	// Dispatch an Ask through engineB's hub — should be dropped.
	hubB.Dispatch(types.QueryEvent{
		Type: types.EventAsk,
		Ask: &types.AskEvent{
			Kind:     types.AskPermission,
			ToolName: "Bash",
		},
	})

	// Wait briefly for the hub goroutine to process.
	if !waitFor(500*time.Millisecond, func() bool {
		c.pendingMu.Lock()
		count := len(c.pendingAsks)
		c.pendingMu.Unlock()
		return count == 0
	}) {
		c.pendingMu.Lock()
		count := len(c.pendingAsks)
		c.pendingMu.Unlock()
		t.Errorf("pendingAsks count = %d, want 0 (Ask from inactive engine should be dropped)", count)
	}
}

// ---- Section 5: updateStreamState nil edge cases ----

// TestUpdateStreamState_AgentBlockNamedFromToolUseInput verifies that an
// Agent block's display name is derived from the tool_use input at
// tool_start (non-streaming) or tool_run (streaming), so a snapshot taken
// before a background launch's late turn_start already reads "Agent Planner"
// and that turn_start has nothing left to add.
func TestUpdateStreamState_AgentBlockNamedFromToolUseInput(t *testing.T) {
	t.Run("non-streaming input names the block at tool_start", func(t *testing.T) {
		var ss streamState
		updateStreamState(&ss, types.QueryEvent{
			Type: types.EventToolStart,
			ToolUse: &types.ToolUseEvent{
				ID:    "agent-1",
				Name:  "Agent",
				Input: json.RawMessage(`{"subagent_type":"Planner","prompt":"plan it"}`),
			},
		})
		if ss.blocks[0].Name != "Agent Planner" {
			t.Fatalf("name at tool_start = %q, want %q", ss.blocks[0].Name, "Agent Planner")
		}
		// The name must not change what the brief is carved from: the brief
		// reads the raw tool name, the display name carries the agent type.
		if ss.blocks[0].Brief != "plan it" {
			t.Errorf("brief = %q, want %q", ss.blocks[0].Brief, "plan it")
		}
	})

	t.Run("streaming input names the block at tool_run", func(t *testing.T) {
		var ss streamState
		updateStreamState(&ss, types.QueryEvent{
			Type:    types.EventToolStart,
			ToolUse: &types.ToolUseEvent{ID: "agent-1", Name: "Agent"},
		})
		if ss.blocks[0].Name != "Agent" {
			t.Fatalf("name before tool_run = %q, want %q", ss.blocks[0].Name, "Agent")
		}
		updateStreamState(&ss, types.QueryEvent{
			Type: types.EventToolRun,
			ToolUse: &types.ToolUseEvent{
				ID:    "agent-1",
				Name:  "Agent",
				Input: json.RawMessage(`{"subagent_type":"Planner","prompt":"plan it"}`),
			},
		})
		if ss.blocks[0].Name != "Agent Planner" {
			t.Errorf("name after tool_run = %q, want %q", ss.blocks[0].Name, "Agent Planner")
		}
		if ss.blocks[0].Brief != "plan it" {
			t.Errorf("brief = %q, want %q", ss.blocks[0].Brief, "plan it")
		}
	})

	t.Run("late child turn_start never renames or double-appends", func(t *testing.T) {
		// A background spawn's turn_start lands after the parent tool_end; the
		// snapshot name must already be final and stay exactly so.
		var ss streamState
		updateStreamState(&ss, types.QueryEvent{
			Type: types.EventToolStart,
			ToolUse: &types.ToolUseEvent{
				ID:    "agent-1",
				Name:  "Agent",
				Input: json.RawMessage(`{"subagent_type":"Planner"}`),
			},
		})
		updateStreamState(&ss, types.QueryEvent{
			Type:  types.EventToolEnd,
			Agent: nil,
		})
		updateStreamState(&ss, types.QueryEvent{
			Type: types.EventTurnStart,
			Agent: &types.AgentMeta{
				ParentToolUseID: "agent-1",
				AgentType:       "Planner",
				JobID:           "agent-9",
			},
		})
		if ss.blocks[0].Name != "Agent Planner" {
			t.Errorf("name after late turn_start = %q, want %q", ss.blocks[0].Name, "Agent Planner")
		}
	})

	t.Run("a typeless tool_run never downgrades an already-named block", func(t *testing.T) {
		var ss streamState
		updateStreamState(&ss, types.QueryEvent{
			Type:    types.EventToolStart,
			ToolUse: &types.ToolUseEvent{ID: "agent-1", Name: "Agent", Input: json.RawMessage(`{"subagent_type":"Planner"}`)},
		})
		updateStreamState(&ss, types.QueryEvent{
			Type:    types.EventToolRun,
			ToolUse: &types.ToolUseEvent{ID: "agent-1", Name: "Agent", Input: json.RawMessage(`{}`)},
		})
		if ss.blocks[0].Name != "Agent Planner" {
			t.Errorf("name after typeless tool_run = %q, want %q", ss.blocks[0].Name, "Agent Planner")
		}
	})

	t.Run("fork and typeless inputs keep the plain name", func(t *testing.T) {
		for _, input := range []string{`{"fork":true}`, `{"subagent_type":"fork"}`, `{}`, `not json`} {
			var ss streamState
			updateStreamState(&ss, types.QueryEvent{
				Type:    types.EventToolStart,
				ToolUse: &types.ToolUseEvent{ID: "agent-1", Name: "Agent", Input: json.RawMessage(input)},
			})
			if ss.blocks[0].Name != "Agent" {
				t.Errorf("input %s: name = %q, want %q", input, ss.blocks[0].Name, "Agent")
			}
		}
	})

	t.Run("live names stay raw for non-Agent tools", func(t *testing.T) {
		// Only history replay reformats MCP names; the browser formats live
		// names itself, so the snapshot must not pre-format them.
		var ss streamState
		updateStreamState(&ss, types.QueryEvent{
			Type:    types.EventToolStart,
			ToolUse: &types.ToolUseEvent{ID: "m1", Name: "mcp__github__create_issue", Input: json.RawMessage(`{}`)},
		})
		if ss.blocks[0].Name != "mcp__github__create_issue" {
			t.Errorf("name = %q, want the raw %q", ss.blocks[0].Name, "mcp__github__create_issue")
		}
	})
}

// TestUpdateStreamState_NilToolParamDelta verifies that a ToolParamDelta
// event with nil PartialInput is a no-op (no panic).
func TestUpdateStreamState_NilToolParamDelta(t *testing.T) {
	var ss streamState
	// First create a tool block to make it realistic.
	updateStreamState(&ss, types.QueryEvent{
		Type:    types.EventToolStart,
		ToolUse: &types.ToolUseEvent{ID: "t1", Name: "Bash"},
	})
	// Now send a param delta with nil PartialInput.
	updateStreamState(&ss, types.QueryEvent{
		Type:         types.EventToolParamDelta,
		PartialInput: nil,
	})

	if len(ss.blocks) != 1 {
		t.Fatalf("blocks = %d, want 1 (tool_start created one block)", len(ss.blocks))
	}
	if ss.blocks[0].State != "running" {
		t.Errorf("block state = %q, want 'running' (unchanged)", ss.blocks[0].State)
	}
}

// TestUpdateStreamState_NilToolResultOnEnd verifies that a ToolEnd event
// with nil ToolResult is a no-op (no panic, tool stays in current state).
func TestUpdateStreamState_NilToolResultOnEnd(t *testing.T) {
	var ss streamState
	updateStreamState(&ss, types.QueryEvent{
		Type:    types.EventToolStart,
		ToolUse: &types.ToolUseEvent{ID: "t1", Name: "Bash"},
	})
	updateStreamState(&ss, types.QueryEvent{
		Type:       types.EventToolEnd,
		ToolResult: nil,
	})

	if len(ss.blocks) != 1 {
		t.Fatalf("blocks = %d, want 1", len(ss.blocks))
	}
	if ss.blocks[0].State != "running" {
		t.Errorf("state = %q, want 'running' (nil ToolResult should not change state)", ss.blocks[0].State)
	}
}

// TestUpdateStreamState_NilToolResultOnOutputDelta verifies that a
// ToolOutputDelta event with nil ToolResult is a no-op.
func TestUpdateStreamState_NilToolResultOnOutputDelta(t *testing.T) {
	var ss streamState
	updateStreamState(&ss, types.QueryEvent{
		Type:    types.EventToolStart,
		ToolUse: &types.ToolUseEvent{ID: "t1", Name: "Bash"},
	})
	updateStreamState(&ss, types.QueryEvent{
		Type:       types.EventToolOutputDelta,
		ToolResult: nil,
	})

	if len(ss.blocks) != 1 {
		t.Fatalf("blocks = %d, want 1", len(ss.blocks))
	}
	if ss.blocks[0].DisplayOutput != "" {
		t.Errorf("DisplayOutput = %q, want empty (nil ToolResult should not set output)", ss.blocks[0].DisplayOutput)
	}
}

// TestUpdateStreamState_NilThinkingOnDelta verifies that a ThinkingDelta
// event with nil Thinking is a no-op.
func TestUpdateStreamState_NilThinkingOnDelta(t *testing.T) {
	var ss streamState
	updateStreamState(&ss, types.QueryEvent{Type: types.EventThinkingStart})
	updateStreamState(&ss, types.QueryEvent{
		Type:     types.EventThinkingDelta,
		Thinking: nil,
	})

	if len(ss.blocks) != 1 {
		t.Fatalf("blocks = %d, want 1 (thinking_start)", len(ss.blocks))
	}
	if ss.blocks[0].Text != "" {
		t.Errorf("Text = %q, want empty (nil Thinking should not append)", ss.blocks[0].Text)
	}
}

// TestUpdateStreamState_NilThinkingOnEnd verifies that a ThinkingEnd event
// with nil Thinking is a no-op.
func TestUpdateStreamState_NilThinkingOnEnd(t *testing.T) {
	var ss streamState
	updateStreamState(&ss, types.QueryEvent{Type: types.EventThinkingStart})
	updateStreamState(&ss, types.QueryEvent{
		Type:     types.EventThinkingEnd,
		Thinking: nil,
	})

	if len(ss.blocks) != 1 {
		t.Fatalf("blocks = %d, want 1", len(ss.blocks))
	}
	if ss.blocks[0].Active != true {
		t.Errorf("Active = %v, want true (nil Thinking should not finalize)", ss.blocks[0].Active)
	}
	if ss.blocks[0].DurationNs != 0 {
		t.Errorf("DurationNs = %d, want 0 (nil Thinking should not set duration)", ss.blocks[0].DurationNs)
	}
}

// Mid-run form of the drain: turn_start precedes the attachment, so the
// user echo block exists (idle arrivals produce none — see
// AttachmentRegionAssignment).
func TestUpdateStreamState_AttachmentMidQueryAddsUserBlock(t *testing.T) {
	var ss streamState
	updateStreamState(&ss, types.QueryEvent{Type: types.EventTurnStart})

	updateStreamState(&ss, types.QueryEvent{
		Type: types.EventAttachment,
		Message: &types.Message{
			Role: types.RoleUser,
			Content: []types.ContentBlock{
				{Type: types.ContentTypeText, Text: "make check"},
			},
		},
	})

	if len(ss.blocks) != 1 {
		t.Fatalf("blocks = %d, want 1", len(ss.blocks))
	}
	if ss.blocks[0].Kind != "user" {
		t.Errorf("kind = %q, want user", ss.blocks[0].Kind)
	}
	if ss.blocks[0].Text != "make check" {
		t.Errorf("text = %q, want 'make check'", ss.blocks[0].Text)
	}
}

// TestUpdateStreamState_AttachmentRegionAssignment pins the two-region model:
// a drained message's snapshot representation depends on whether turns are
// running at arrival time. Mid-run (turn_start seen — real queries and
// auto-turns alike emit it) the message lives ONLY in the streaming region —
// buildHistory truncates at queryStartMsgIdx, so the user block is its sole
// representation until turn-end commits it. Idle (no turn_start — the
// auto-turn's processAttachments fires the first batch's attachment events
// before runTurns emits anything) history already owns the row: an echo
// block here would double-render it on every takeover during the auto-turn.
func TestUpdateStreamState_AttachmentRegionAssignment(t *testing.T) {
	newArrival := func() types.QueryEvent {
		return types.QueryEvent{
			Type: types.EventAttachment,
			Message: &types.Message{
				Role:      types.RoleUser,
				Timestamp: time.Date(2026, 10, 14, 2, 39, 0, 0, time.UTC),
				Content:   []types.ContentBlock{types.NewTextBlock("<message from=\"main\">\nhello\n</message>")},
				Attachment: &types.Attachment{
					Type:       types.AttachmentTypeQueued,
					Prompt:     "<message from=\"main\">\nhello\n</message>",
					SourceUUID: "arr-1",
					Mode:       types.ItemModeMessage,
				},
			},
		}
	}

	// Idle arrival: no turn_start precedes the attachment event.
	idle := streamState{}
	updateStreamState(&idle, newArrival())
	if len(idle.blocks) != 0 {
		t.Fatalf("idle arrival produced %d blocks, want 0 (history owns the row; an echo double-renders on takeover)", len(idle.blocks))
	}

	// Mid-run arrival: turn_start precedes the attachment event.
	mid := streamState{}
	updateStreamState(&mid, types.QueryEvent{Type: types.EventTurnStart})
	updateStreamState(&mid, newArrival())
	if len(mid.blocks) != 1 {
		t.Fatalf("mid-run arrival produced %d blocks, want 1 (the streaming region is its only representation)", len(mid.blocks))
	}
	if mid.blocks[0].Kind != "user" || mid.blocks[0].Text != "<message from=\"main\">\nhello\n</message>" {
		t.Errorf("mid-run block = (%s, %q), want the user echo", mid.blocks[0].Kind, mid.blocks[0].Text)
	}
}

// Nil-message guard, exercised mid-run so the gate cannot make the
// assertion vacuous (idle would produce 0 blocks regardless).
func TestUpdateStreamState_AttachmentNilMessageNoOp(t *testing.T) {
	var ss streamState
	updateStreamState(&ss, types.QueryEvent{Type: types.EventTurnStart})
	updateStreamState(&ss, types.QueryEvent{Type: types.EventAttachment})
	if len(ss.blocks) != 0 {
		t.Errorf("nil Message should be no-op, got %d blocks", len(ss.blocks))
	}
}

// Empty-text guard, exercised mid-run for the same reason as the nil-message
// guard above.
func TestUpdateStreamState_AttachmentEmptyTextNoOp(t *testing.T) {
	var ss streamState
	updateStreamState(&ss, types.QueryEvent{Type: types.EventTurnStart})
	updateStreamState(&ss, types.QueryEvent{
		Type: types.EventAttachment,
		Message: &types.Message{
			Role:    types.RoleUser,
			Content: []types.ContentBlock{{Type: types.ContentTypeText, Text: ""}},
		},
	})
	if len(ss.blocks) != 0 {
		t.Errorf("empty text should be no-op, got %d blocks", len(ss.blocks))
	}
}

// An Agent-tagged EventAttachment follows the same routing as every other
// sub-agent event: nested under the parent tool's children in the snapshot,
// never appended at the root — a root append would double-render the reminder
// the jobs feed already shows. An unknown parent drops the event (targetList
// returns nil).
func TestUpdateStreamState_AttachmentAgentNestsUnderParent(t *testing.T) {
	envelope := "<system-reminder>\nA background command completed:\n<job-notification>\n<job-id>bg-9</job-id>\n</job-notification>\n</system-reminder>"
	ts := time.Date(2026, 10, 13, 13, 43, 5, 0, time.UTC)
	newAttachment := func() types.QueryEvent {
		return types.QueryEvent{
			Type: types.EventAttachment,
			Agent: &types.AgentMeta{
				ParentToolUseID: "p1",
				AgentType:       "fork",
				Depth:           1,
			},
			Message: &types.Message{
				Role:      types.RoleUser,
				Timestamp: ts,
				Content:   []types.ContentBlock{types.NewTextBlock(envelope)},
				Attachment: &types.Attachment{
					Type:       types.AttachmentTypeQueued,
					Prompt:     envelope,
					SourceUUID: "job-9",
					Mode:       types.ItemModeJob,
				},
			},
		}
	}

	ss := streamState{}
	ss.blocks = append(ss.blocks, streamBlock{Kind: "tool", ID: "p1", Name: "Agent", State: "done", Children: []streamBlock{}})
	updateStreamState(&ss, newAttachment())
	if len(ss.blocks) != 1 {
		t.Fatalf("root blocks = %d, want 1 (attachment must not land at the root)", len(ss.blocks))
	}
	children := ss.blocks[0].Children
	if len(children) != 1 {
		t.Fatalf("parent children = %d, want 1", len(children))
	}
	if children[0].Kind != "user" {
		t.Errorf("nested block kind = %q, want user", children[0].Kind)
	}
	if children[0].Text != envelope {
		t.Errorf("nested block text = %q, want the raw envelope %q", children[0].Text, envelope)
	}
	if children[0].StartedAt != ts.UnixMilli() {
		t.Errorf("nested StartedAt = %d, want the message timestamp %d", children[0].StartedAt, ts.UnixMilli())
	}

	// Unknown parent: dropped, not appended to the root.
	ssUnknown := streamState{}
	updateStreamState(&ssUnknown, newAttachment())
	if len(ssUnknown.blocks) != 0 {
		t.Errorf("unknown parent produced %d root blocks, want 0", len(ssUnknown.blocks))
	}
}

// ---- Section 6: SetCreateEngineFn ----

// TestSetCreateEngineFn verifies SetCreateEngineFn stores the closure
// so handleEngineNew can invoke it.
func TestSetCreateEngineFn(t *testing.T) {
	c := newTestConnector(t)
	called := false
	c.SetCreateEngineFn(func(name string) (string, error) {
		called = true
		if name != "test" {
			t.Errorf("name = %q, want 'test'", name)
		}
		return "engine-x", nil
	})

	if c.createEngine == nil {
		t.Fatal("createEngine is nil after SetCreateEngineFn")
	}

	id, err := c.createEngine("test")
	if err != nil {
		t.Fatalf("createEngine error: %v", err)
	}
	if !called {
		t.Error("closure was not called")
	}
	if id != "engine-x" {
		t.Errorf("createEngine returned %q, want 'engine-x'", id)
	}
}

// ---- Section 7: ActiveID / activeEngine edge cases ----

// TestActiveID_EmptyConnector verifies ActiveID returns empty string when
// the active pointer is not set.
func TestActiveID_EmptyPointer(t *testing.T) {
	c := &WUIConnector{}
	// active is nil (zero-value atomic.Pointer)
	if c.ActiveID() != "" {
		t.Errorf("ActiveID() = %q, want empty (nil pointer)", c.ActiveID())
	}
}

// TestActiveEngine_NilWhenNoSlots verifies activeEngine returns nil when
// no slots exist.
func TestActiveEngine_NilWhenNoSlots(t *testing.T) {
	c := &WUIConnector{slots: make(map[string]*engineSlot)}
	emptyID := ""
	c.active.Store(&emptyID)
	if c.activeEngine() != nil {
		t.Error("activeEngine() != nil, want nil when no slots exist")
	}
}

// ---- Section 8: registerEngine nil Engine panics ----

// TestRegisterEngine_NilEnginePanics verifies that registerEngine panics
// when called with a nil Engine (programming error).
func TestRegisterEngine_NilEnginePanics(t *testing.T) {
	mgr := engine.NewEngineManager()
	c := New(mgr, nil, nil)
	t.Cleanup(c.Stop)

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("registerEngine with nil Engine should panic")
		}
	}()

	c.registerEngine(&engine.EngineViewState{ID: "ghost", Engine: nil})
}

// ---- Section 9: RegisterChatWS upgrade error path ----

// TestRegisterChatWS_NonWSRequest verifies that a plain HTTP GET (not a WS
// upgrade) to the chat endpoint returns an error. This exercises the
// upgrade-failed branch in RegisterChatWS.
func TestRegisterChatWS_NonWSRequest(t *testing.T) {
	c := newTestConnector(t)
	mux := http.NewServeMux()
	RegisterChatWS(mux, c)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/ws/chat")
	if err != nil {
		t.Fatalf("GET /ws/chat: %v", err)
	}
	defer resp.Body.Close()

	// The WS upgrader rejects plain HTTP with 400 Bad Request.
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want %d (non-WS request rejected)", resp.StatusCode, http.StatusBadRequest)
	}
}

// ---- Section 10: handleAskResponse unknown ID ----

// TestHandleAskResponse_UnknownID verifies that responding to an ask that
// doesn't exist is a safe no-op.
func TestHandleAskResponse_UnknownID(t *testing.T) {
	c := newTestConnector(t)
	// Should not panic.
	c.handleAskResponse("nonexistent-id", "allow", "", false, false)

	c.pendingMu.Lock()
	count := len(c.pendingAsks)
	c.pendingMu.Unlock()

	if count != 0 {
		t.Errorf("pendingAsks = %d, want 0", count)
	}
}

// TestHandleAskResponse_InputKind_TextBranch verifies that responding to an
// input-kind ask delivers {Text, Aborted:false} to the engine's ResponseCh
// (NOT the permission path that would set Decision).
func TestHandleAskResponse_InputKind_TextBranch(t *testing.T) {
	c := newTestConnector(t)
	respCh := make(chan types.AskResponse, 1)
	evt := &types.AskEvent{Kind: types.AskInput, ResponseCh: respCh}

	c.pendingMu.Lock()
	c.pendingAsks["input-1"] = evt
	c.pendingMu.Unlock()

	c.handleAskResponse("input-1", "", "hunter2", false, false)

	select {
	case resp := <-respCh:
		if resp.Text != "hunter2" {
			t.Errorf("Text = %q, want \"hunter2\"", resp.Text)
		}
		if resp.Aborted {
			t.Errorf("Aborted = true, want false")
		}
		if resp.Decision != "" {
			t.Errorf("Decision = %q, want empty for input kind", resp.Decision)
		}
	case <-time.After(time.Second):
		t.Fatal("no response received on ResponseCh")
	}

	// Pending ask must be cleaned up.
	c.pendingMu.Lock()
	remaining := len(c.pendingAsks)
	c.pendingMu.Unlock()
	if remaining != 0 {
		t.Errorf("pendingAsks = %d after response, want 0", remaining)
	}
}

// TestHandleAskResponse_InputKind_AbortBranch verifies that an aborted input
// ask delivers {Text:"", Aborted:true, Timeout:timeoutFlag} to the ResponseCh.
// The timeout flag distinguishes countdown expiry from a user-initiated cancel.
func TestHandleAskResponse_InputKind_AbortBranch(t *testing.T) {
	c := newTestConnector(t)
	respCh := make(chan types.AskResponse, 1)
	evt := &types.AskEvent{Kind: types.AskInput, ResponseCh: respCh}

	c.pendingMu.Lock()
	c.pendingAsks["input-2"] = evt
	c.pendingMu.Unlock()

	c.handleAskResponse("input-2", "", "", true, true)

	select {
	case resp := <-respCh:
		if resp.Text != "" {
			t.Errorf("Text = %q, want empty on abort", resp.Text)
		}
		if !resp.Aborted {
			t.Errorf("Aborted = false, want true")
		}
		if !resp.Timeout {
			t.Errorf("Timeout = false, want true for countdown-expiry abort")
		}
	case <-time.After(time.Second):
		t.Fatal("no response received on ResponseCh")
	}
}

// TestHandleAskResponse_PermissionKind_Regression verifies the permission-kind
// response path still sets Decision (not Text/Aborted) — guards against
// refactors that accidentally route permission responses through the input branch.
func TestHandleAskResponse_PermissionKind_Regression(t *testing.T) {
	c := newTestConnector(t)
	respCh := make(chan types.AskResponse, 1)
	evt := &types.AskEvent{Kind: types.AskPermission, ResponseCh: respCh}

	c.pendingMu.Lock()
	c.pendingAsks["perm-1"] = evt
	c.pendingMu.Unlock()

	c.handleAskResponse("perm-1", "allow_always", "ignored-text", true, false)

	select {
	case resp := <-respCh:
		if resp.Decision != types.DecisionAllowAlways {
			t.Errorf("Decision = %q, want %q", resp.Decision, types.DecisionAllowAlways)
		}
		if resp.Text != "" {
			t.Errorf("Text = %q, want empty for permission kind (text arg should be ignored)", resp.Text)
		}
		if resp.Aborted {
			t.Errorf("Aborted = true, want false for permission kind (aborted arg should be ignored)")
		}
	case <-time.After(time.Second):
		t.Fatal("no response received on ResponseCh")
	}
}

// TestOnEngineEvent_UnknownEngineID verifies that events for an engine ID
// with no registered slot are silently dropped (no panic).
func TestOnEngineEvent_UnknownEngineID(t *testing.T) {
	c := newTestConnector(t)

	// Should not panic for unknown engine.
	c.onEngineEvent("nonexistent", hub.Event{Type: types.EventTextDelta, Text: "ghost"})

	// Verify no streamState was created.
	if streamStateCount(c, "nonexistent") != 0 {
		t.Error("streamState created for unknown engine ID")
	}
}

// ---- Section 12: handleMessageInbound nil engine ----

// TestHandleMessageInbound_NilEngine verifies that handleMessageInbound
// is a safe no-op when there is no active engine.
func TestHandleMessageInbound_NilEngine(t *testing.T) {
	c := &WUIConnector{
		slots:       make(map[string]*engineSlot),
		pendingAsks: make(map[string]*types.AskEvent),
		done:        make(chan struct{}),
	}
	c.outQ.Store(newOutQueue(16))
	emptyID := ""
	c.active.Store(&emptyID)
	go c.wsWriter()
	t.Cleanup(c.Stop)

	// Should not panic.
	c.handleMessageInbound("test message", nil, false, false)
}

// ---- Section 13: handleStop nil engine ----

// TestHandleStop_NilEngine verifies handleStop does not panic when there
// is no active engine.
func TestHandleStop_NilEngine(t *testing.T) {
	c := &WUIConnector{
		slots: make(map[string]*engineSlot),
	}
	emptyID := ""
	c.active.Store(&emptyID)

	// Should not panic.
	c.handleStop()
}

// ---- Section 14: switchEngine with nil metadata slot ----

// TestSwitchEngine_FromNilOldSlot verifies switchEngine works correctly
// when there is no old slot (e.g., first-ever switch on a connector with
// an empty active ID).
func TestSwitchEngine_FromNilOldSlot(t *testing.T) {
	mgr := engine.NewEngineManager()
	h := hub.NewHub()
	eng := engine.New(&engine.Params{EngineID: "main"})
	eng.SetDispatcher(h)
	mgr.Add(&engine.EngineViewState{ID: "main", Name: "main", Engine: eng})

	c := New(mgr, nil, nil)
	t.Cleanup(c.Stop)

	// Clear active ID to simulate a state where the old slot lookup fails.
	emptyID := ""
	c.active.Store(&emptyID)

	// Switch to main — should work even with nil old slot.
	c.switchEngine("main")

	if c.ActiveID() != "main" {
		t.Errorf("ActiveID = %q, want 'main'", c.ActiveID())
	}
}

// ---- Section 15: buildEngineList with nil mgr ----

// TestBuildEngineList_NilMgr verifies buildEngineList handles a nil manager
// gracefully (returns empty list).
func TestBuildEngineList_NilMgr(t *testing.T) {
	c := &WUIConnector{mgr: nil}
	activeID := "test"
	c.active.Store(&activeID)

	payload := c.buildEngineList()

	var env struct {
		Type     string           `json:"type"`
		Engines  []engineListItem `json:"engines"`
		ActiveID string           `json:"activeID"`
	}
	if err := json.Unmarshal(payload, &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Type != "engine_list" {
		t.Errorf("type = %q, want 'engine_list'", env.Type)
	}
	if len(env.Engines) != 0 {
		t.Errorf("engines count = %d, want 0", len(env.Engines))
	}
	if env.ActiveID != "test" {
		t.Errorf("activeID = %q, want 'test'", env.ActiveID)
	}
}

// ---- Section 16: errors.AsType coverage ----

// TestHandle_QueryEndAbortErrorWithPartialContent verifies that when an abort
// arrives with partial assistant content present, the connector relays the
// engine's emitted text_start/text_delta(InterruptMessage)/text_end triple
// in order before query_end, and emits exactly one interrupt text_delta
// (regression: catch double-emission if both engine and connector fire).
func TestHandle_QueryEndAbortErrorWithPartialContent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	abortErr := &engine.AbortError{Phase: "streaming", Err: ctx.Err()}

	c := newTestConnector(t)
	mock := c.mock()
	mock.messagesFn = func() []types.Message {
		return []types.Message{
			{
				ID:        "u1",
				Role:      types.RoleUser,
				Timestamp: time.Unix(1000, 0),
				Content:   []types.ContentBlock{{Type: types.ContentTypeText, Text: "hello"}},
			},
			{
				ID:        "a1",
				Role:      types.RoleAssistant,
				Timestamp: time.Unix(1001, 0),
				Content: []types.ContentBlock{
					{Type: types.ContentTypeText, Text: "partial"},
				},
			},
		}
	}
	ws := dialAndStore(t, c)

	// Pre-feed the engine's interrupt triple before query_end.
	c.Handle(types.QueryEvent{Type: types.EventTextStart})
	c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: types.InterruptMessage})
	c.Handle(types.QueryEvent{Type: types.EventTextEnd})
	c.Handle(types.QueryEvent{Type: types.EventQueryEnd, Error: abortErr})

	// Walk the WS messages and count interrupt text_deltas; assert exactly 1.
	var interruptDeltas int
	var sawQueryEnd bool
	for range 10 {
		msg := readWSMessage(t, ws)
		s := string(msg)
		if strings.Contains(s, types.InterruptMessage) {
			interruptDeltas++
		}
		if strings.Contains(s, "query_end") {
			sawQueryEnd = true
			break
		}
	}
	if interruptDeltas != 1 {
		t.Errorf("expected exactly 1 interrupt text_delta, got %d", interruptDeltas)
	}
	if !sawQueryEnd {
		t.Error("expected query_end to be relayed")
	}
}

// ---- Section 17: handleModelSwitch error paths ----

// TestHandleModelSwitch_NilEngine verifies handleModelSwitch is a safe
// no-op when there is no active engine.
func TestHandleModelSwitch_NilEngine(t *testing.T) {
	c := &WUIConnector{
		slots:       make(map[string]*engineSlot),
		pendingAsks: make(map[string]*types.AskEvent),
		done:        make(chan struct{}),
		providers:   make(map[string]llm.Provider),
	}
	c.outQ.Store(newOutQueue(16))
	emptyID := ""
	c.active.Store(&emptyID)
	go c.wsWriter()
	t.Cleanup(c.Stop)

	c.handleModelSwitch("provider", "model")
}

// TestHandleModelSwitch_UnknownProvider verifies handleModelSwitch sends
// an error for an unknown provider.
func TestHandleModelSwitch_UnknownProvider(t *testing.T) {
	c := newTestConnector(t)
	ws := dialAndStore(t, c)

	c.handleModelSwitch("nonexistent", "model")

	msg := readWSMessage(t, ws)
	var env struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(msg, &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Type != "error" {
		t.Errorf("type = %q, want 'error'", env.Type)
	}
	if !strings.Contains(env.Message, "nonexistent") {
		t.Errorf("message = %q, want it to contain 'nonexistent'", env.Message)
	}
}

// ---- Section 18: handleSessionSwitch error paths ----

// TestHandleSessionSwitch_NilEngine verifies handleSessionSwitch is safe
// when there is no active engine.
func TestHandleSessionSwitch_NilEngine(t *testing.T) {
	c := &WUIConnector{
		slots:       make(map[string]*engineSlot),
		pendingAsks: make(map[string]*types.AskEvent),
		done:        make(chan struct{}),
	}
	c.outQ.Store(newOutQueue(16))
	emptyID := ""
	c.active.Store(&emptyID)
	go c.wsWriter()
	t.Cleanup(c.Stop)

	c.handleSessionSwitch("session-1")
}

// TestHandleSessionSwitch_SwitchError verifies handleSessionSwitch sends
// an error when SwitchSession fails.
func TestHandleSessionSwitch_SwitchError(t *testing.T) {
	c := newTestConnector(t)
	c.mock().switchSessionFn = func(sessionID string) error {
		return errors.New("session not found")
	}
	ws := dialAndStore(t, c)

	c.handleSessionSwitch("bad-session")

	msg := readWSMessage(t, ws)
	var env struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(msg, &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Type != "error" {
		t.Errorf("type = %q, want 'error'", env.Type)
	}
	if env.Message != "session not found" {
		t.Errorf("message = %q, want 'session not found'", env.Message)
	}
}

// ---- Section 19: buildSessionList edge cases ----

// TestBuildSessionList_NilEngine verifies buildSessionList returns nil
// when there is no active engine.
func TestBuildSessionList_NilEngine(t *testing.T) {
	c := &WUIConnector{slots: make(map[string]*engineSlot)}
	emptyID := ""
	c.active.Store(&emptyID)

	if payload := c.buildSessionList(); payload != nil {
		t.Errorf("buildSessionList() = %v, want nil", payload)
	}
}

// TestBuildSessionList_EmptySessions verifies buildSessionList returns nil
// when the engine returns no sessions.
func TestBuildSessionList_EmptySessions(t *testing.T) {
	c := newTestConnector(t)
	c.mock().listSessionsFn = func(limit int) ([]*short.Session, error) {
		return nil, nil
	}

	if payload := c.buildSessionList(); payload != nil {
		t.Errorf("buildSessionList() = %v, want nil when no sessions", payload)
	}
}

// updateStreamState must unwrap queued message events: the persisted message
// carries the reminder envelope in content, but the takeover snapshot echo
// shows the original user text (att.Prompt), matching what the live client
// rendered. Mid-run form — the echo block only exists while turns are
// running.
func TestUpdateStreamState_QueuedMessageEchoUsesOriginalText(t *testing.T) {
	envelope := "<system-reminder>\nThe user sent a new message while you were working:\ncheck the logs" +
		"\n\nIMPORTANT: After completing your current task, you MUST address the user's message above. Do not ignore it.\n</system-reminder>"
	ss := streamState{}
	updateStreamState(&ss, types.QueryEvent{Type: types.EventTurnStart})
	updateStreamState(&ss, types.QueryEvent{
		Type: types.EventAttachment,
		Message: &types.Message{
			Role:    types.RoleUser,
			Content: []types.ContentBlock{types.NewTextBlock(envelope)},
			Attachment: &types.Attachment{
				Type:       types.AttachmentTypeQueued,
				Prompt:     "check the logs",
				SourceUUID: "u-1",
				Mode:       types.ItemModePrompt,
			},
		},
	})
	if len(ss.blocks) != 1 {
		t.Fatalf("streamState blocks = %d, want 1", len(ss.blocks))
	}
	if ss.blocks[0].Kind != "user" {
		t.Errorf("block kind = %q, want user", ss.blocks[0].Kind)
	}
	if ss.blocks[0].Text != "check the logs" {
		t.Errorf("echo text = %q, want unwrapped %q", ss.blocks[0].Text, "check the logs")
	}
}

// A drained reminder's snapshot block keeps the raw envelope as a user block
// (the client sniffs it into a Reminder row at render time) and carries the
// message timestamp as StartedAt — the row's wall-clock duration slot must
// show the message's own time, not the render time, so takeover matches a
// refresh. Mid-run form — the echo block only exists while turns are
// running.
func TestUpdateStreamState_ReminderEnvelopeKeepsStartedAt(t *testing.T) {
	envelope := "<system-reminder>\nA background command completed:\n<job-notification>\n<job-id>bg-1</job-id>\n" +
		"</job-notification>\n</system-reminder>"
	ts := time.Date(2026, 10, 13, 13, 43, 5, 0, time.UTC)
	ss := streamState{}
	updateStreamState(&ss, types.QueryEvent{Type: types.EventTurnStart})
	updateStreamState(&ss, types.QueryEvent{
		Type: types.EventAttachment,
		Message: &types.Message{
			Role:      types.RoleUser,
			Timestamp: ts,
			Content:   []types.ContentBlock{types.NewTextBlock(envelope)},
			Attachment: &types.Attachment{
				Type:       types.AttachmentTypeQueued,
				Prompt:     envelope,
				SourceUUID: "job-1",
				Mode:       types.ItemModeJob,
			},
		},
	})
	if len(ss.blocks) != 1 {
		t.Fatalf("streamState blocks = %d, want 1", len(ss.blocks))
	}
	if ss.blocks[0].Kind != "user" {
		t.Errorf("block kind = %q, want user", ss.blocks[0].Kind)
	}
	if ss.blocks[0].Text != envelope {
		t.Errorf("block text = %q, want the raw envelope %q", ss.blocks[0].Text, envelope)
	}
	if ss.blocks[0].StartedAt != ts.UnixMilli() {
		t.Errorf("block StartedAt = %d, want the message timestamp %d", ss.blocks[0].StartedAt, ts.UnixMilli())
	}
}

// The engine registers the *MessageTool wrapper, not the inner builtTool;
// interface embedding hides DecodeResult from the wrapper, so history replay
// fed the raw wire JSON straight through RenderResult. The wrapper must
// re-expose it (same as FormatWireBlocks).
func TestRenderToolOutput_MessageWrapperDecodesWireBlocks(t *testing.T) {
	msg := message.New(nil)
	tools := map[string]tool.Tool{"Message": msg}
	got := renderToolOutput("Message", []byte(`[{"type":"text","text":"hello there"}]`), tools)
	if got != "hello there" {
		t.Errorf("renderToolOutput = %q, want hello there", got)
	}
}
