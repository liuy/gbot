package wui

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/liuy/gbot/pkg/types"
)

// TestTakeover_NewConnectionReceivesHistoryThenLiveStream verifies that when a
// new WS connection takes over mid-stream, it receives (a) history inside the
// metadata frame, (b) a streamState snapshot embedded in the same metadata
// frame (containing accumulated text from d0..d4), and (c) all subsequent live
// events. The old connection receives nothing after takeover.
func TestTakeover_NewConnectionReceivesHistoryThenLiveStream(t *testing.T) {
	hermeticWUI(t, func(t *testing.T, c *WUIConnector, hs *chatServer) {
		// Conn1 connects first, becomes active.
		ws1 := hs.dialDrained(t)

		// Set up engine history AFTER ws1 connects so ws1 doesn't get a history
		// frame (buildHistoryMessage returns nil for empty Messages).
		historyMsgs := []types.Message{
			{ID: "u1", Role: types.RoleUser, Timestamp: time.Unix(1000, 0),
				Content: []types.ContentBlock{{Type: types.ContentTypeText, Text: "prior q"}}},
			{ID: "a1", Role: types.RoleAssistant, Timestamp: time.Unix(1001, 0),
				Content: []types.ContentBlock{{Type: types.ContentTypeText, Text: "prior a"}}},
		}
		c.mock().SetMessagesFn(func() []types.Message { return historyMsgs })

		// Engine streams 5 text_delta events to ws1.
		for i := range 5 {
			c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: fmt.Sprintf("d%d", i)})
		}

		// Assert ws1 received exactly d0..d4 (as 5 individual event frames).
		var got1 []string
		for i := range 5 {
			msg := readWSMessage(t, ws1)
			var env struct {
				Event struct {
					Text string `json:"text"`
				} `json:"event"`
			}
			if err := json.Unmarshal(msg, &env); err != nil {
				t.Fatalf("ws1 delta %d unmarshal: %v", i, err)
			}
			got1 = append(got1, env.Event.Text)
		}
		want1 := []string{"d0", "d1", "d2", "d3", "d4"}
		if !reflect.DeepEqual(got1, want1) {
			t.Fatalf("ws1 deltas = %v, want %v", got1, want1)
		}

		// Conn2 connects → takeover. Drain the metadata frame which contains
		// connect, config, engines, stats.
		ws2 := hs.dialWS(t)
		meta := readMetadata(t, ws2)
		hs.awaitTakeover(t)

		// v2: metadata no longer embeds history/snapshot; the unified page
		// carries both (committed rows in messages, in-flight in stream).
		if meta.History != nil || meta.Snapshot != nil {
			t.Fatalf("metadata embeds history/snapshot (%.40s / %.40s), want both stripped", meta.History, meta.Snapshot)
		}
		page := parseHistPage(t, requestHistory(t, ws2, "", 30, 1))
		if len(page.Messages) != 2 {
			t.Fatalf("page messages = %d, want 2", len(page.Messages))
		}
		if page.Messages[0].ID != "u1" || page.Messages[1].ID != "a1" {
			t.Fatalf("page messages = %s,%s, want u1,a1", page.Messages[0].ID, page.Messages[1].ID)
		}
		if len(page.Stream) != 1 || page.Stream[0].Kind != "text" || page.Stream[0].Text != "d0d1d2d3d4" {
			t.Fatalf("page stream = %+v, want one text block 'd0d1d2d3d4'", page.Stream)
		}

		// Now send live events d5, d6, d7. These arrive as plain event frames
		// (snapshot was already in metadata).
		for i := 5; i < 8; i++ {
			c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: fmt.Sprintf("d%d", i)})
		}

		// Read from ws2: 3 event frames (snapshot was in metadata, already drained).
		var got2 []string
		for range 3 {
			msg := readWSMessage(t, ws2)
			var head struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(msg, &head) != nil {
				continue
			}
			if head.Type == "event" {
				var env struct {
					Event struct {
						Text string `json:"text"`
					} `json:"event"`
				}
				if err := json.Unmarshal(msg, &env); err != nil {
					continue
				}
				if env.Event.Text != "" {
					got2 = append(got2, env.Event.Text)
				}
			}
		}
		want2 := []string{"d5", "d6", "d7"}
		if !reflect.DeepEqual(got2, want2) {
			t.Fatalf("ws2 live deltas = %v, want %v", got2, want2)
		}

		// ws1 (invalidated) receives a close frame with code 1000 + reason
		// "taken_over" from the server, then the connection closes. No other
		// data messages should arrive. The 200ms observation span runs on the
		// bubble's virtual clock, so "nothing but the close frame within 200ms"
		// is proven deterministically.
		_ = ws1.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		if _, data, err := ws1.ReadMessage(); err == nil {
			t.Errorf("ws1 received unexpected data message after takeover: %s", string(data))
		}
	})
}

// TestWSWriter_FailureMarksInactive verifies that when wsWriter's
// WriteMessage fails (closed TCP), it clears activeWS so subsequent writes
// are no-ops.
func TestWSWriter_FailureMarksInactive(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		c := newTestConnector(t)
		defer c.Stop()

		srvWSCh := make(chan *websocket.Conn, 1)
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		mux := http.NewServeMux()
		mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			srvWSCh <- ws
		})
		srv := startHermeticServer(mux)
		defer srv.close()

		cc := srv.newClientConn()
		d := websocket.Dialer{NetDial: func(_, _ string) (net.Conn, error) { return cc, nil }}
		clientWS, _, err := d.Dial("ws://wui-hermetic/ws", nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		srvWS := <-srvWSCh
		c.activeWS.Store(srvWS)

		if uc := srvWS.UnderlyingConn(); uc != nil {
			_ = uc.Close()
		}

		c.sendWS([]byte(`{"type":"event"}`))

		if !waitFor(time.Second, func() bool { return c.activeWS.Load() == nil }) {
			t.Fatal("activeWS not nil after wsWriter write failure — wsWriter should Store(nil) on error")
		}
		_ = clientWS.Close()
	})
}

// TestSendWS_NoActiveWSIsNoOp verifies that sendWS with nil activeWS
// is a silent no-op — the payload goes into the outbound queue but
// wsWriter drops it
// because activeWS is nil.
func TestSendWS_NoActiveWSIsNoOp(t *testing.T) {
	c := newTestConnector(t)
	c.sendWS([]byte(`{"type":"event"}`))
	if c.activeStreamBufLen() != 0 {
		t.Fatalf("streamState should be empty (no activeWS, event not buffered), got %d", c.activeStreamBufLen())
	}
}

// TestServeChatWS_EraGuard_PreventsClobberOnManualSwap verifies that a stale
// connection exiting after a newer takeover does NOT clear activeWS: the test
// drives the cleanup CAS itself (not the production stale-exit path), pinning
// that CompareAndSwap only clears when it still holds the exiting ws.
func TestServeChatWS_EraGuard_PreventsClobberOnManualSwap(t *testing.T) {
	hermeticWUI(t, func(t *testing.T, c *WUIConnector, hs *chatServer) {
		ws1 := hs.dialDrained(t)

		// ws2 connects → takeover → activeWS now points to ws2.
		ws2 := hs.dialDrained(t)
		// serveChatWS runs takeover asynchronously. Wait for ws2 to become
		// active before simulating ws1's exit — otherwise CompareAndSwap(ws1)
		// races with ws2's pending Store and clears the nil left by ws2's takeover.
		waitFor(2*time.Second, func() bool { return c.activeWS.Load() == ws2 })
		if c.activeWS.Load() == nil {
			t.Fatal("activeWS nil after ws2 takeover")
		}

		// Simulate ws1's readLoop finally exiting. Its cleanup must NOT clear
		// activeWS because ws1 != ws2.
		c.activeWS.CompareAndSwap(ws1, nil)
		if c.activeWS.Load() == nil {
			t.Fatal("ws1 stale exit cleared activeWS — should only clear if it equals the exiting ws")
		}

		// ws2 still receives events after the stale cleanup.
		c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "post-stale"})
		msg := readWSMessage(t, ws2)
		var env struct {
			Event struct {
				Text string `json:"text"`
			} `json:"event"`
		}
		if err := json.Unmarshal(msg, &env); err != nil {
			t.Fatalf("ws2 post-stale unmarshal: %v", err)
		}
		if env.Event.Text != "post-stale" {
			t.Fatalf("ws2 post-stale text = %q, want \"post-stale\"", env.Event.Text)
		}
	})
}

// TestWritePayloadAndClear_ClearsBufferOnDisconnect verifies that
// query_end clears streamState even when activeWS is nil
// (client disconnected during the turn). Without this, a takeover replay
// would re-send events from a turn that's already committed to
// engine.Messages(), causing duplication on the client.
func TestWritePayloadAndClear_ClearsBufferOnDisconnect(t *testing.T) {
	c := newTestConnector(t)

	// Simulate streaming events into buffer (no active WS — disconnected).
	// 2 text_deltas accumulate into a single text block (count=1).
	c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "delta1"})
	c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "delta2"})

	if c.activeStreamBufLen() != 1 {
		t.Fatalf("buffer should have 1 entry (accumulated text), got %d", c.activeStreamBufLen())
	}

	// query_end arrives while disconnected. Resets streamState.
	c.Handle(types.QueryEvent{Type: types.EventQueryEnd})

	if c.activeStreamBufLen() != 0 {
		t.Fatalf("buffer should be empty after query_end, got %d frames — replay would duplicate committed turn", c.activeStreamBufLen())
	}
}

// TestSubAgentTurnEnd_DoesNotClearBuffer verifies that a sub-agent's
// turn_end does NOT clear streamState. Sub-agent turns are nested
// inside a parent Agent tool call — clearing the buffer on sub-agent
// turn_end would wipe the parent's setup events (turn_start, tool_start)
// that are still needed for takeover replay.
//
// Without this fix, a reconnect during sub-agent execution produces a
// replay buffer with only sub-agent events (no parent setup), so the
// client can't render the sub-agent's output inside the parent tool.
//
// New counting: text deltas accumulate (count=1), each tool_start = 1,
// thinking_start = 1. No text_delta in these events, so count =
// tools(1) + thinking(1) = 2.
func TestSubAgentTurnEnd_DoesNotClearBuffer(t *testing.T) {
	c := newTestConnector(t)

	// Main agent setup events — these MUST survive sub-agent turn_end.
	c.Handle(types.QueryEvent{Type: types.EventTurnStart})
	c.Handle(types.QueryEvent{Type: types.EventThinkingStart, Thinking: &types.ThinkingEvent{}})
	c.Handle(types.QueryEvent{Type: types.EventThinkingEnd, Thinking: &types.ThinkingEvent{Duration: 1 * time.Millisecond}})
	c.Handle(types.QueryEvent{
		Type:    types.EventToolStart,
		ToolUse: &types.ToolUseEvent{ID: "tu1", Name: "Agent"},
	})

	// Sub-agent turn — has Agent set (parent_tool_use_id).
	agent := &types.AgentMeta{ParentToolUseID: "tu1", AgentType: "Reviewer"}
	c.Handle(types.QueryEvent{Type: types.EventTurnStart, Agent: agent})
	c.Handle(types.QueryEvent{Type: types.EventThinkingStart, Agent: agent, Thinking: &types.ThinkingEvent{}})
	c.Handle(types.QueryEvent{Type: types.EventThinkingEnd, Agent: agent, Thinking: &types.ThinkingEvent{Duration: 1 * time.Millisecond}})
	c.Handle(types.QueryEvent{Type: types.EventTurnEnd, Agent: agent})

	// Buffer must still contain state — sub-agent turn_end must NOT have
	// cleared it. Root blocks: [thinking, Agent-tool] = 2.
	if c.activeStreamBufLen() != 2 {
		t.Fatalf("buffer should have 2 entries after sub-agent turn_end (must not clear), got %d — sub-agent turn_end cleared parent setup events", c.activeStreamBufLen())
	}

	// Now main agent commits the assistant response — query_end resets streamState.
	c.slotsMu.RLock()
	slot := c.slots["main"]
	c.slotsMu.RUnlock()
	if slot != nil {
		c.Handle(types.QueryEvent{Type: types.EventQueryEnd})
	}
	if c.activeStreamBufLen() != 0 {
		t.Fatalf("buffer should be empty after query_end, got %d", c.activeStreamBufLen())
	}
}

// TestTakeoverConcurrent_NoRaceOnBufferLen verifies that reading
// c.activeStreamBufLen() during takeover doesn't race with concurrent
// Handle appends. The takeover log line reads buffer length outside
// slotsMu — race detector catches this when Handle and serveChatWS
// run concurrently.
//
// Run with: go test -race -run TestTakeoverConcurrent
func TestTakeoverConcurrent_NoRaceOnBufferLen(t *testing.T) {
	hermeticWUI(t, func(t *testing.T, c *WUIConnector, hs *chatServer) {
		_ = hs.dialDrained(t)

		// Concurrently pump Handle events while repeatedly dialing new WS
		// connections (triggering takeover). If c.activeStreamBufLen() is read
		// outside slotsMu, the race detector fires.
		//
		// No wall/virtual sleeps anywhere: inside a synctest bubble the clock
		// only advances when every goroutine is durably blocked, and this
		// flood is runnable in stretches (era flips reset the backlog; a nil
		// activeWS makes the writer drop frames), so any sleep here would
		// deadlock. Termination is purely channel-driven: the takeover
		// goroutine's dials synchronize with the server via the pipe, and
		// Stop releases a flood pusher parked on a full queue.
		var wg sync.WaitGroup
		stop := make(chan struct{})

		// Writer goroutine: continuously append to buffer via Handle.
		wg.Go(func() {
			i := 0
			for {
				select {
				case <-stop:
					return
				default:
					c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: fmt.Sprintf("d%d", i)})
					i++
				}
			}
		})

		// Takeover goroutine: repeatedly dial new WS to trigger serveChatWS.
		takeoverDone := make(chan struct{})
		wg.Go(func() {
			defer close(takeoverDone)
			for range 20 {
				conn := hs.dialWS(t)
				_ = conn.Close()
			}
		})

		<-takeoverDone
		close(stop)
		// Release a flood pusher parked on a full queue (idempotent — the
		// deferred Stop after the bubble is a no-op).
		c.Stop()
		wg.Wait()
	})
}

// TestWritePayloadAndClear_ClearsBufferWithActiveWS verifies that
// updateStreamState is called on the active path (events go to both
// streamState and WS), and query_end clears it.
func TestWritePayloadAndClear_ClearsBufferWithActiveWS(t *testing.T) {
	c := newTestConnector(t)
	ws := dialAndStore(t, c)

	// When the engine is active and WS is connected, events go to both
	// streamState and WS (design decision 2: both paths call updateStreamState).
	c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "delta1"})
	c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "delta2"})

	// query_end clears streamState.
	c.Handle(types.QueryEvent{Type: types.EventQueryEnd})

	if c.activeStreamBufLen() != 0 {
		t.Fatalf("buffer should be empty after query_end, got %d", c.activeStreamBufLen())
	}

	// Drain: streamState snapshot (with accumulated text), 2 event frames, query_end.
	// The snapshot has 1 text block with "delta1delta2".
	// Then event frames for delta1 and delta2, then query_end.
	for {
		msg := readWSMessage(t, ws)
		var env struct {
			Event struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"event"`
		}
		if err := json.Unmarshal(msg, &env); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if env.Event.Type == "query_end" {
			break
		}
	}
}

// TestWritePayloadAndClear_WriteFailureStillClearsBuffer verifies that
// query_end clears the buffer even when the write fails
// (e.g. broken pipe). The turn is committed regardless of delivery.
func TestWritePayloadAndClear_WriteFailureStillClearsBuffer(t *testing.T) {
	hermeticWUI(t, func(t *testing.T, c *WUIConnector, hs *chatServer) {
		_ = hs.dialDrained(t)

		// Break the WS so writes fail and activeWS becomes nil. After that,
		// events go to streamState (since activeWS is nil).
		srvWS := c.activeWS.Load()
		if srvWS == nil {
			t.Fatal("activeWS nil")
		}
		_ = srvWS.UnderlyingConn().Close()

		// Pump until write fails (pipe write errors immediately once the
		// underlying conn is closed).
		for range 10 {
			c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "fill"})
		}
		// activeWS should now be nil (wsWriter marked inactive on failure).
		if c.activeWS.Load() != nil {
			// Keep pumping until it clears. The 10ms gaps run on the virtual
			// clock: they elapse exactly when the wsWriter has drained the
			// queue and parked on notify, so each round deterministically
			// gives the writer a chance to observe the failed write.
			for i := 0; i < 50 && c.activeWS.Load() != nil; i++ {
				c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "fill"})
				time.Sleep(10 * time.Millisecond)
			}
		}

		// Now activeWS is nil, so events go to streamState. Send some events
		// to populate the buffer.
		c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "delta1"})
		c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "delta2"})

		// 2 text_deltas accumulate into one text block (count=1).
		if c.activeStreamBufLen() != 1 {
			t.Fatalf("buffer should have 1 entry (accumulated text), got %d", c.activeStreamBufLen())
		}

		// query_end clears streamState.
		c.Handle(types.QueryEvent{Type: types.EventQueryEnd})

		if c.activeStreamBufLen() != 0 {
			t.Fatalf("buffer should be empty after query_end even on write failure, got %d", c.activeStreamBufLen())
		}
	})
}

// TestTakeover_DoesNotClearBuffer verifies that takeover replay does NOT
// clear streamState. The buffer must persist across multiple takeovers
// (reconnects) until query_end clears it.
//
// Scenario: sub-agent (Reviewer) running inside Agent tool. User
// reconnects multiple times during sub-agent execution. Each reconnect
// must see the full sub-agent content (including tool results). After
// sub-agent query_end, reconnect must see the tool result summary via
// history replay.
//
// New counting: root blocks = [tool(Agent)] = 1. Sub-agent events nest
// inside Agent's children, so root count stays at 1.
func TestTakeover_DoesNotClearBuffer(t *testing.T) {
	hermeticWUI(t, func(t *testing.T, c *WUIConnector, hs *chatServer) {
		c.Handle(types.QueryEvent{Type: types.EventTurnStart})
		c.Handle(types.QueryEvent{
			Type:    types.EventToolStart,
			ToolUse: &types.ToolUseEvent{ID: "tu1", Name: "Agent"},
		})
		agent := &types.AgentMeta{ParentToolUseID: "tu1", AgentType: "Reviewer"}
		c.Handle(types.QueryEvent{Type: types.EventTurnStart, Agent: agent})
		c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "sub-agent text", Agent: agent})
		c.Handle(types.QueryEvent{
			Type:    types.EventToolStart,
			ToolUse: &types.ToolUseEvent{ID: "tu2", Name: "Grep"},
			Agent:   agent,
		})
		c.Handle(types.QueryEvent{
			Type:       types.EventToolEnd,
			ToolResult: &types.ToolResultEvent{ToolUseID: "tu2", DisplayOutput: "grep result"},
			Agent:      agent,
		})

		// Root has 1 block: Agent tool. Sub-agent events nest in children.
		if c.activeStreamBufLen() != 1 {
			t.Fatalf("buffer should have 1 root block (Agent), got %d", c.activeStreamBufLen())
		}

		// ── First takeover ──
		ws1 := hs.dialDrained(t)

		if c.activeStreamBufLen() != 1 {
			t.Fatalf("buffer should still have 1 root block after first takeover, got %d", c.activeStreamBufLen())
		}

		// Send a live event — nests in children.
		c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "more text", Agent: agent})

		// Root block count unchanged (live event nests in children).
		if c.activeStreamBufLen() != 1 {
			t.Fatalf("buffer should still have 1 root block after new event, got %d", c.activeStreamBufLen())
		}

		// ws1 receives event frame (more text). Snapshot was in metadata (drained).
		ws1GotMoreText := false
		msg := readWSMessage(t, ws1)
		if strings.Contains(string(msg), "more text") {
			ws1GotMoreText = true
		}
		if !ws1GotMoreText {
			t.Error("ws1 did not receive 'more text' in event frame")
		}

		// ── Second takeover ──
		_ = ws1.Close()
		// The virtual 100ms gap elapses exactly when every goroutine is
		// durably blocked — i.e. the old connection's readLoop has fully
		// unwound — so the second takeover starts from a quiesced server.
		time.Sleep(100 * time.Millisecond)

		ws2 := hs.dialDrained(t)

		if c.activeStreamBufLen() != 1 {
			t.Fatalf("buffer should still have 1 root block after second takeover, got %d — repeated reconnects must not shrink buffer", c.activeStreamBufLen())
		}

		// Send a live event.
		c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "final", Agent: agent})

		// ws2 receives event frame (final). Snapshot (with grep result) was in metadata.
		ws2GotFinal := false
		msg = readWSMessage(t, ws2)
		if strings.Contains(string(msg), "final") {
			ws2GotFinal = true
		}
		if !ws2GotFinal {
			t.Error("ws2 did not receive 'final' in event frame")
		}
	})
}

// TestBufferClearedOnQueryEnd verifies that takeover replay does not
// duplicate events already reflected in engine history.
//
// Full integration test through WS connections — no internal buffer checks,
// no direct query_end calls. Tests observable behavior only.
func TestBufferClearedOnQueryEnd(t *testing.T) {
	hermeticWUI(t, func(t *testing.T, c *WUIConnector, hs *chatServer) {
		// History: main agent's assistant response (committed to engine.Messages).
		agentResponse := types.Message{
			ID: "a1", Role: types.RoleAssistant, Timestamp: time.Unix(1001, 0),
			Content: []types.ContentBlock{{
				Type: types.ContentTypeText, Text: "committed response",
			}},
		}
		c.mock().messagesFn = func() []types.Message {
			return []types.Message{agentResponse}
		}

		// Mock engine: when Query runs, it dispatches streaming events,
		// then query_end clears streamState. After commit, tool execution
		// dispatches sub-agent events. This mirrors the real engine lifecycle.
		c.mock().queryFn = func(ctx context.Context, userMessage, systemPrompt string) {
			// LLM streaming: main agent response events.
			c.Handle(types.QueryEvent{Type: types.EventTurnStart})
			c.Handle(types.QueryEvent{Type: types.EventThinkingStart})
			c.Handle(types.QueryEvent{Type: types.EventThinkingEnd})
			c.Handle(types.QueryEvent{
				Type:    types.EventToolStart,
				ToolUse: &types.ToolUseEvent{ID: "tu1", Name: "Agent"},
			})
			// query_end clears streamState after the LLM turn finishes.
			c.Handle(types.QueryEvent{Type: types.EventQueryEnd})
		}

		// Trigger the full lifecycle: query → streaming → query_end (streamState cleared).
		c.mock().Query(context.Background(), "test", "")

		// Sub-agent events arrive AFTER query_end (tool execution phase).
		// With the new tree model, tu1 was cleared by query_end.
		// These sub-agent events target tu1's children but tu1 doesn't exist,
		// so they are dropped (matching the "unknown parent" behavior).
		agent := &types.AgentMeta{ParentToolUseID: "tu1", AgentType: "Reviewer"}
		c.Handle(types.QueryEvent{Type: types.EventTurnStart, Agent: agent})
		c.Handle(types.QueryEvent{Type: types.EventThinkingStart, Agent: agent})
		c.Handle(types.QueryEvent{Type: types.EventThinkingEnd, Agent: agent})

		// Connect WS2 → takeover → read metadata frame.
		ws2 := hs.dialWS(t)
		// The committed response rides the unified page, not the metadata.
		meta := readMetadata(t, ws2)
		hs.awaitTakeover(t)
		if meta.History != nil || meta.Snapshot != nil {
			t.Fatalf("metadata embeds history/snapshot (%.40s / %.40s), want both stripped", meta.History, meta.Snapshot)
		}
		page := parseHistPage(t, requestHistory(t, ws2, "", 30, 1))
		foundCommitted := false
		for _, m := range page.Messages {
			if m.Text == "committed response" {
				foundCommitted = true
			}
		}
		if !foundCommitted {
			t.Fatalf("page missing the committed response: %+v", page.Messages)
		}
		if len(page.Stream) != 0 {
			t.Fatalf("page stream = %+v, want none (query_end cleared the region; sub-agent events targeted a dead parent)", page.Stream)
		}

		// Send a live event. Since tu1 was cleared, the event targets a
		// non-existent parent and is dropped. No snapshot is sent.
		c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "sub output", Agent: agent})

		// Read from ws2: just the event frame (no snapshot since blocks is empty).
		var gotEvents []replayEvent
		for range 1 {
			_ = ws2.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			_, payload, err := ws2.ReadMessage()
			if err != nil {
				break
			}
			var env struct {
				Event replayEvent `json:"event"`
			}
			if json.Unmarshal(payload, &env) == nil && env.Event.Type != "" {
				gotEvents = append(gotEvents, env.Event)
			}
		}

		// ws2 should see NO main agent events — they were committed to history
		// and cleared from streamState by query_end.
		for _, ev := range gotEvents {
			if ev.Agent == nil {
				t.Errorf("unexpected main agent event %q after snapshot — leaked into buffer after commit", ev.Type)
			}
		}
	})
}

type replayEvent struct {
	Type  string `json:"type"`
	Agent any    `json:"agent"`
}

// TestTakeover_StatsMessageSentAfterReplay verifies that:
//  1. The metadata frame contains a stats field with accumulated values.
//  2. The connect field (connect_status) does NOT carry stats fields
//     (usage/queryStartMs/toolCount/thinkingMs).
//  3. The stats field carries the accumulated values from slot.queryStats.
func TestTakeover_StatsMessageSentAfterReplay(t *testing.T) {
	c := newTestConnector(t)

	ws1 := dialAndStore(t, c)
	t.Cleanup(func() { _ = ws1.Close() })

	// Accumulate stats on the server.
	c.Handle(types.QueryEvent{Type: types.EventQueryStart})
	c.Handle(types.QueryEvent{Type: types.EventUsage, Usage: &types.UsageEvent{
		InputTokens: 5000, OutputTokens: 300, CacheReadInputTokens: 200,
	}})
	c.Handle(types.QueryEvent{Type: types.EventToolStart, ToolUse: &types.ToolUseEvent{ID: "t1", Name: "Bash"}})
	c.Handle(types.QueryEvent{Type: types.EventThinkingEnd, Thinking: &types.ThinkingEvent{Duration: 1500 * time.Millisecond}})

	// Dial ws2 → takeover.
	mux2 := http.NewServeMux()
	RegisterChatWS(mux2, c)
	srv2 := httptest.NewServer(mux2)
	t.Cleanup(srv2.Close)
	ws2 := dialChatWS(t, "ws"+strings.TrimPrefix(srv2.URL, "http")+"/ws/chat")

	// The server sends a single metadata frame.
	meta := readMetadata(t, ws2)

	// 2. connect_status must NOT contain stats fields.
	for _, field := range []string{`"usage"`, `"queryStartMs"`, `"toolCount"`, `"thinkingMs"`} {
		if strings.Contains(string(meta.Connect), field) {
			t.Errorf("connect_status must NOT contain %s; got: %s", field, string(meta.Connect))
		}
	}

	// 3. stats field must carry the accumulated values.
	var stats struct {
		Usage *struct {
			InputTokens          int `json:"input_tokens"`
			OutputTokens         int `json:"output_tokens"`
			CacheReadInputTokens int `json:"cache_read_input_tokens"`
		} `json:"usage"`
		QueryStartMs int64 `json:"queryStartMs"`
		ToolCount    int   `json:"toolCount"`
		ThinkingMs   int64 `json:"thinkingMs"`
	}
	if err := json.Unmarshal(meta.Stats, &stats); err != nil {
		t.Fatalf("unmarshal stats: %v\nraw: %s", err, meta.Stats)
	}
	if stats.Usage == nil {
		t.Fatal("stats.usage is nil")
	}
	if stats.Usage.InputTokens != 5000 {
		t.Errorf("stats.usage.input_tokens = %d, want 5000", stats.Usage.InputTokens)
	}
	if stats.Usage.OutputTokens != 300 {
		t.Errorf("stats.usage.output_tokens = %d, want 300", stats.Usage.OutputTokens)
	}
	if stats.Usage.CacheReadInputTokens != 200 {
		t.Errorf("stats.usage.cache_read_input_tokens = %d, want 200", stats.Usage.CacheReadInputTokens)
	}
	if stats.QueryStartMs == 0 {
		t.Error("stats.queryStartMs = 0, want non-zero (query_start was emitted)")
	}
	if stats.ToolCount != 1 {
		t.Errorf("stats.toolCount = %d, want 1", stats.ToolCount)
	}
	if stats.ThinkingMs != 1500 {
		t.Errorf("stats.thinkingMs = %d, want 1500", stats.ThinkingMs)
	}
}

// TestTakeover_SnapshotIncludesPreAttachmentBlocks verifies that the takeover
// page's stream window includes ALL streaming blocks from query start, even
// when a queued attachment message is drained mid-query at a turn boundary.
//
// Scenario: query in progress, turn 1 produces text + tool blocks, then a
// queued user message is drained (EventAttachment), then turn 2 starts.
// The page stream must contain the turn-1 blocks AND the attachment echo.
func TestTakeover_SnapshotIncludesPreAttachmentBlocks(t *testing.T) {
	c := newTestConnector(t)

	// Conn1 connects first, becomes active (cleanup is dialAndStore's own).
	_ = dialAndStore(t, c)

	// Empty history — all content comes from streaming.
	c.mock().SetMessagesFn(func() []types.Message { return nil })

	// Simulate query start + first turn start — a real query emits both
	// (Query then runTurns); the turn_start-only auto-turn path is covered
	// by AutoTurnDrainEchoedInSnapshot below.
	c.Handle(types.QueryEvent{Type: types.EventQueryStart})
	c.Handle(types.QueryEvent{Type: types.EventTurnStart})

	// Turn 1: assistant produces text
	c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "hello "})
	c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "world"})

	// Turn 1: assistant uses a tool
	c.Handle(types.QueryEvent{
		Type:    types.EventToolStart,
		ToolUse: &types.ToolUseEvent{ID: "tool-1", Name: "Bash", Summary: "ls"},
	})
	c.Handle(types.QueryEvent{
		Type:       types.EventToolEnd,
		ToolResult: &types.ToolResultEvent{ToolUseID: "tool-1", DisplayOutput: "file1"},
	})

	// Turn boundary: queued message "make check" is drained
	c.Handle(types.QueryEvent{
		Type: types.EventAttachment,
		Message: &types.Message{
			Role: types.RoleUser,
			Content: []types.ContentBlock{
				{Type: types.ContentTypeText, Text: "make check"},
			},
		},
	})

	// Turn 2: assistant produces more text
	c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "done"})

	// Conn2 connects → takeover
	mux2 := http.NewServeMux()
	RegisterChatWS(mux2, c)
	srv2 := httptest.NewServer(mux2)
	t.Cleanup(srv2.Close)
	ws2 := dialChatWS(t, "ws"+strings.TrimPrefix(srv2.URL, "http")+"/ws/chat")
	meta := readMetadata(t, ws2)
	if meta.History != nil || meta.Snapshot != nil {
		t.Fatalf("metadata embeds history/snapshot (%.40s / %.40s), want both stripped", meta.History, meta.Snapshot)
	}

	snapBlocks := extractPageStream(t, requestHistory(t, ws2, "", 30, 1))

	// Snapshot must contain:
	// 1. text block "hello world" (turn 1)
	// 2. tool block "Bash" (turn 1)
	// 3. user block "make check" (attachment)
	// 4. text block "done" (turn 2)
	var textContents []string
	var toolNames []string
	var userTexts []string
	for _, b := range snapBlocks {
		switch b.Kind {
		case "text":
			textContents = append(textContents, b.Text)
		case "tool":
			toolNames = append(toolNames, b.Name)
		case "user":
			userTexts = append(userTexts, b.Text)
		}
	}

	// Turn 1 text must be in snapshot
	foundHello := false
	for _, t := range textContents {
		if strings.Contains(t, "hello world") {
			foundHello = true
		}
	}
	if !foundHello {
		t.Errorf("snapshot missing turn-1 text 'hello world', texts: %v", textContents)
	}

	// Turn 1 tool must be in snapshot
	foundTool := false
	for _, n := range toolNames {
		if n == "Bash" {
			foundTool = true
		}
	}
	if !foundTool {
		t.Errorf("snapshot missing turn-1 tool 'Bash', tools: %v", toolNames)
	}

	// Attachment user echo must be in snapshot
	foundMakeCheck := false
	for _, u := range userTexts {
		if strings.Contains(u, "make check") {
			foundMakeCheck = true
		}
	}
	if !foundMakeCheck {
		t.Errorf("snapshot missing attachment 'make check', users: %v", userTexts)
	}

	// Turn 2 text must be in snapshot
	foundDone := false
	for _, t := range textContents {
		if strings.Contains(t, "done") {
			foundDone = true
		}
	}
	if !foundDone {
		t.Errorf("snapshot missing turn-2 text 'done', texts: %v", textContents)
	}
}

// TestTakeover_AutoTurnDrainEchoedInSnapshot pins the auto-turn half of the
// two-region contract: the drain now opens with query_start, but the
// query-liveness gate still reads turn_start (updateStreamState has no
// query_start case). A mid-run drain under a query_start-only gate looks
// idle and its echo is dropped; buildHistory truncates everything past
// queryStartMsgIdx (snapshotted before runTurns), so without the echo the
// drained message vanishes from every takeover snapshot.
func TestTakeover_AutoTurnDrainEchoedInSnapshot(t *testing.T) {
	c := newTestConnector(t)

	// Conn1 connects first, becomes active (cleanup is dialAndStore's own).
	_ = dialAndStore(t, c)

	// Empty history — all content comes from streaming.
	c.mock().SetMessagesFn(func() []types.Message { return nil })

	// Auto-turn already streaming: runTurns' turn_start.
	c.Handle(types.QueryEvent{Type: types.EventTurnStart})
	c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "working"})

	// Mid-run drain at the turn boundary: a queued message arrives.
	c.Handle(types.QueryEvent{
		Type: types.EventAttachment,
		Message: &types.Message{
			Role: types.RoleUser,
			Content: []types.ContentBlock{
				{Type: types.ContentTypeText, Text: "make check"},
			},
		},
	})

	// Conn2 connects → takeover
	mux2 := http.NewServeMux()
	RegisterChatWS(mux2, c)
	srv2 := httptest.NewServer(mux2)
	t.Cleanup(srv2.Close)
	ws2 := dialChatWS(t, "ws"+strings.TrimPrefix(srv2.URL, "http")+"/ws/chat")
	meta := readMetadata(t, ws2)
	if meta.History != nil || meta.Snapshot != nil {
		t.Fatalf("metadata embeds history/snapshot (%.40s / %.40s), want both stripped", meta.History, meta.Snapshot)
	}

	snapBlocks := extractPageStream(t, requestHistory(t, ws2, "", 30, 1))

	var textContents []string
	var userTexts []string
	for _, b := range snapBlocks {
		switch b.Kind {
		case "text":
			textContents = append(textContents, b.Text)
		case "user":
			userTexts = append(userTexts, b.Text)
		}
	}

	foundWorking := false
	for _, txt := range textContents {
		if strings.Contains(txt, "working") {
			foundWorking = true
		}
	}
	if !foundWorking {
		t.Errorf("page stream missing auto-turn streaming text 'working', texts: %v", textContents)
	}

	foundMakeCheck := false
	for _, u := range userTexts {
		if strings.Contains(u, "make check") {
			foundMakeCheck = true
		}
	}
	if !foundMakeCheck {
		t.Errorf("snapshot missing drained message 'make check' (auto-turn mid-run drain must echo as a user block — buildHistory truncates the row, the echo is its only snapshot representation), users: %v", userTexts)
	}
}

// TestTakeover_DrainRunWithInlineSubagentCarriesQueryStartMs 复现实拍场景：
// 马拉松由排水进入（query_start → turn_start 开场，processAttachments 先发
// query_start），内联子代理事件流穿插其中。接管后 metadata.stats.queryStartMs
// 必须锚定在排水的 query_start；带标签的子代理 query_start/query_end 既不
// 重锚也不清零。
func TestTakeover_DrainRunWithInlineSubagentCarriesQueryStartMs(t *testing.T) {
	c := newTestConnector(t)
	ws1 := dialAndStore(t, c)
	t.Cleanup(func() { _ = ws1.Close() })
	c.mock().SetQueryStartMsgIdxFn(func() int { return 3 }) // busy=true
	// 排水形状：query_start → turn_start 开场。
	c.Handle(types.QueryEvent{Type: types.EventQueryStart})
	c.Handle(types.QueryEvent{Type: types.EventTurnStart})
	c.Handle(types.QueryEvent{Type: types.EventToolStart,
		ToolUse: &types.ToolUseEvent{ID: "t1", Name: "Bash"}})
	agent := &types.AgentMeta{ParentToolUseID: "tu-agent-1", AgentType: "General"}
	// 内联子代理全程带标签：turn/tool/甚至 query_start + query_end。
	c.Handle(types.QueryEvent{Type: types.EventTurnStart, Agent: agent})
	c.Handle(types.QueryEvent{Type: types.EventToolStart, Agent: agent,
		ToolUse: &types.ToolUseEvent{ID: "s1", Name: "Grep"}})
	c.Handle(types.QueryEvent{Type: types.EventToolEnd, Agent: agent,
		ToolResult: &types.ToolResultEvent{ToolUseID: "s1"}})
	c.Handle(types.QueryEvent{Type: types.EventQueryStart, Agent: agent})
	c.Handle(types.QueryEvent{Type: types.EventQueryEnd, Agent: agent})
	c.Handle(types.QueryEvent{Type: types.EventToolStart,
		ToolUse: &types.ToolUseEvent{ID: "t2", Name: "Read"}})

	mux2 := http.NewServeMux()
	RegisterChatWS(mux2, c)
	srv2 := httptest.NewServer(mux2)
	t.Cleanup(srv2.Close)
	ws2 := dialChatWS(t, "ws"+strings.TrimPrefix(srv2.URL, "http")+"/ws/chat")
	meta := readMetadata(t, ws2)
	var stats struct {
		QueryStartMs int64 `json:"queryStartMs"`
		ToolCount    int   `json:"toolCount"`
	}
	if err := json.Unmarshal(meta.Stats, &stats); err != nil {
		t.Fatalf("unmarshal stats: %v\nraw: %s", err, meta.Stats)
	}
	if stats.ToolCount != 3 {
		t.Errorf("stats.toolCount = %d, want 3 (t1+s1+t2; job-less sub tools count, tagged query_* don't)", stats.ToolCount)
	}
	if stats.QueryStartMs == 0 {
		t.Fatal("queryStartMs = 0, want non-zero — a drain-entered run must anchor at its top-level query_start; tagged sub query_start/query_end must neither anchor nor reset")
	}
}

// TestTakeover_DrainRunWithoutQueryStartIdxReportsIdle pins the
// QueryStartMsgIdx>=0 conjunct of the busy gate: an auto-turn's live root
// region (turn_start opened it, no engine query behind it) must report
// busy:false — the client arms the bar from the live turn_start instead.
func TestTakeover_DrainRunWithoutQueryStartIdxReportsIdle(t *testing.T) {
	c := newTestConnector(t)
	ws1 := dialAndStore(t, c)
	t.Cleanup(func() { _ = ws1.Close() })
	c.mock().SetQueryStartMsgIdxFn(func() int { return -1 })
	c.Handle(types.QueryEvent{Type: types.EventTurnStart})
	mux2 := http.NewServeMux()
	RegisterChatWS(mux2, c)
	srv2 := httptest.NewServer(mux2)
	t.Cleanup(srv2.Close)
	ws2 := dialChatWS(t, "ws"+strings.TrimPrefix(srv2.URL, "http")+"/ws/chat")
	meta := readMetadata(t, ws2)
	if meta.Busy != nil && *meta.Busy {
		t.Error("metadata busy = true, want absent/false — a live root region with QueryStartMsgIdx<0 (auto-turn drain, no engine query) must not report busy")
	}
	page := parseHistPage(t, requestHistory(t, ws2, "", 30, 1))
	if page.Busy {
		t.Error("page busy = true, want false — the same conjunct on the buildHistory producer")
	}
}

// TestTakeover_SnapshotQueryEndAttachmentPath verifies the idle-region half
// of the two-region contract when a queued attachment is drained AFTER
// query_end (processAttachments path — the idle drain now opens with
// query_start, but query_start does not open the echo region: the idle
// first batch's rows are history-owned). The drained row is appended before
// processAttachments' snapshotQueryStart, so history owns it; the snapshot
// must carry only the auto-turn's live streaming, with no user-block echo
// that would double-render the history row. The first query's content is
// likewise history-only (cleared from streamState by query_end).
func TestTakeover_SnapshotQueryEndAttachmentPath(t *testing.T) {
	c := newTestConnector(t)

	// Conn1 connects first, becomes active (cleanup is dialAndStore's own).
	_ = dialAndStore(t, c)

	// Engine has: [query1User, query1Response, makeCheckAttachment]
	// processAttachments calls snapshotQueryStart() after appendMessages,
	// so idx = 3 (len of all messages). buildHistory returns msgs[:4] =
	// all 3 messages (including query1Response).
	var msgs = []types.Message{
		{ID: "u1", Role: types.RoleUser, Timestamp: time.Unix(1000, 0),
			Content: []types.ContentBlock{{Type: types.ContentTypeText, Text: "query1 input"}}},
		{ID: "a1", Role: types.RoleAssistant, Timestamp: time.Unix(1001, 0),
			Content: []types.ContentBlock{{Type: types.ContentTypeText, Text: "query1 response"}}},
		{ID: "att1", Role: types.RoleUser, Timestamp: time.Unix(1002, 0),
			Content:     []types.ContentBlock{{Type: types.ContentTypeText, Text: "make check"}},
			MessageType: types.MessageTypeAttachment},
	}
	c.mock().SetMessagesFn(func() []types.Message { return msgs })
	c.mock().SetQueryStartMsgIdxFn(func() int { return len(msgs) })

	// Query 1: streaming events
	c.Handle(types.QueryEvent{Type: types.EventQueryStart})
	c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "query1 response"})
	c.Handle(types.QueryEvent{Type: types.EventQueryEnd})

	// After query_end: processAttachments picks up queued "make check"
	c.Handle(types.QueryEvent{
		Type: types.EventAttachment,
		Message: &types.Message{
			Role: types.RoleUser,
			Content: []types.ContentBlock{
				{Type: types.ContentTypeText, Text: "make check"},
			},
		},
	})

	// processAttachments: new streaming
	c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "running make check"})

	// Conn2 connects → takeover
	mux2 := http.NewServeMux()
	RegisterChatWS(mux2, c)
	srv2 := httptest.NewServer(mux2)
	t.Cleanup(srv2.Close)
	ws2 := dialChatWS(t, "ws"+strings.TrimPrefix(srv2.URL, "http")+"/ws/chat")
	meta := readMetadata(t, ws2)
	if meta.History != nil || meta.Snapshot != nil {
		t.Fatalf("metadata embeds history/snapshot (%.40s / %.40s), want both stripped", meta.History, meta.Snapshot)
	}

	pageRaw := requestHistory(t, ws2, "", 30, 1)
	snapBlocks := extractPageStream(t, pageRaw)

	var textContents []string
	var userTexts []string
	for _, b := range snapBlocks {
		switch b.Kind {
		case "text":
			textContents = append(textContents, b.Text)
		case "user":
			userTexts = append(userTexts, b.Text)
		}
	}

	// Snapshot must NOT contain the attachment echo: no turn_start preceded
	// it (the idle first batch drains before runTurns emits one), so the row
	// lives in history — an echo here is the double-render takeover bug.
	for _, u := range userTexts {
		if strings.Contains(u, "make check") {
			t.Errorf("snapshot carries a user echo %q for an idle-drained message — history owns the row, users: %v", u, userTexts)
		}
	}

	// Snapshot must contain the new streaming text "running make check"
	foundRunning := false
	for _, txt := range textContents {
		if strings.Contains(txt, "running make check") {
			foundRunning = true
		}
	}
	if !foundRunning {
		t.Errorf("snapshot missing text 'running make check', texts: %v", textContents)
	}

	// Snapshot must NOT contain query1's text (it was cleared by query_end
	// and should be in history instead)
	for _, txt := range textContents {
		if strings.Contains(txt, "query1 response") {
			t.Errorf("snapshot should NOT contain query1 text (cleared by query_end, should be in history), got: %v", textContents)
		}
	}

	// History must contain query1 response — without snapshotQueryStart in
	// processAttachments, QueryStartMsgIdx truncation hides committed turns.
	var hist struct {
		Messages []struct {
			Text string `json:"text"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(pageRaw, &hist); err != nil {
		t.Fatalf("unmarshal history: %v", err)
	}
	foundQuery1Response := false
	foundMakeCheck := false
	for _, m := range hist.Messages {
		if strings.Contains(m.Text, "query1 response") {
			foundQuery1Response = true
		}
		if strings.Contains(m.Text, "make check") {
			foundMakeCheck = true
		}
	}
	if !foundQuery1Response {
		t.Errorf("history missing query1 response — QueryStartMsgIdx truncation")
	}
	if !foundMakeCheck {
		t.Errorf("history missing the idle-drained attachment row 'make check' — the history region must own it")
	}
}

// TestTakeover_PrefillBusyPage verifies that a client subscribing to an
// engine captured in the prefill window (query started, no streamed blocks
// yet) learns the in-flight state from the page's busy field: metadata
// carries busy=true, no event frame follows it (the query_start replay is
// gone), and the page holds the user query message with busy=true and an
// empty stream window.
func TestTakeover_PrefillBusyPage(t *testing.T) {
	c := newTestConnector(t)

	// ws1 connects first (drains its metadata with empty history), then the
	// engine enters the prefill window: one user message, query in flight,
	// zero streamed blocks.
	_ = dialAndStore(t, c)
	// The root region must be open for busy to mean "a query is live"; this
	// frame goes to ws1, the then-active client, so ws2 below stays frame-silent.
	c.Handle(types.QueryEvent{Type: types.EventTurnStart})
	c.mock().SetMessagesFn(func() []types.Message {
		return []types.Message{
			{ID: "u1", Role: types.RoleUser, Timestamp: time.Unix(1000, 0),
				Content: []types.ContentBlock{{Type: types.ContentTypeText, Text: "prefill query"}}},
		}
	})
	c.mock().SetQueryStartMsgIdxFn(func() int { return 0 })

	// ws2 takes over → metadata frame only.
	mux2 := http.NewServeMux()
	RegisterChatWS(mux2, c)
	srv2 := httptest.NewServer(mux2)
	t.Cleanup(srv2.Close)
	ws2 := dialChatWS(t, "ws"+strings.TrimPrefix(srv2.URL, "http")+"/ws/chat")
	meta := readMetadata(t, ws2)
	if meta.Busy == nil || !*meta.Busy {
		t.Fatalf("prefill metadata busy = %v, want true (query in flight)", meta.Busy)
	}
	if meta.History != nil || meta.Snapshot != nil {
		t.Fatalf("metadata embeds history/snapshot (%.40s / %.40s), want both stripped", meta.History, meta.Snapshot)
	}

	// The page is the in-flight signal: busy=true, no stream blocks, the
	// user query row in messages. (The request also pins that no event frame
	// sneaks between metadata and the page: the page must be the next frame.)
	page := parseHistPage(t, requestHistory(t, ws2, "", 30, 1))
	if !page.Busy {
		t.Error("page busy = false, want true (frozen mid-prefill)")
	}
	if len(page.Stream) != 0 {
		t.Errorf("page stream = %+v, want none (no streamed blocks in the prefill window)", page.Stream)
	}
	if len(page.Messages) != 1 || page.Messages[0].ID != "u1" || page.Messages[0].Text != "prefill query" {
		t.Errorf("page messages = %+v, want the user query row u1", page.Messages)
	}

	// No event frame may follow the metadata unprompted (no replay exists).
	// Runs last: a read timeout is terminal for a gorilla connection.
	_ = ws2.SetReadDeadline(time.Now().Add(300 * time.Millisecond)) // REAL-TIME
	if _, data, err := ws2.ReadMessage(); err == nil {
		t.Fatalf("prefill takeover must not push frames after metadata (replay deleted), got: %s", string(data))
	}
}

// TestTakeover_IdleEngineNoReplay verifies that a takeover of an idle engine
// (no query in flight) sends nothing after the metadata frame.
func TestTakeover_IdleEngineNoReplay(t *testing.T) {
	hermeticWUI(t, func(t *testing.T, c *WUIConnector, hs *chatServer) {
		_ = hs.dialDrained(t) // mock default queryStartMsgIdxFn → -1

		ws2 := hs.dialWS(t)
		readMetadata(t, ws2)

		// If an idle engine also gets a replay, this read returns a frame and
		// fails. The 300ms observation span runs on the bubble's virtual clock.
		_ = ws2.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		if _, data, err := ws2.ReadMessage(); err == nil {
			t.Fatalf("idle engine received unexpected frame after metadata: %s", string(data))
		}
	})
}

// TestTakeover_SnapshotBecomesPageStream verifies that when streamed blocks
// exist, the takeover delivers them through the page's stream window (the
// successor of the old metadata snapshot channel) — and still sends no frame
// after the metadata itself.
func TestTakeover_SnapshotBecomesPageStream(t *testing.T) {
	hermeticWUI(t, func(t *testing.T, c *WUIConnector, hs *chatServer) {
		_ = hs.dialDrained(t)

		c.mock().SetQueryStartMsgIdxFn(func() int { return 0 })
		// Stream one block into streamState while ws1 is active.
		c.Handle(types.QueryEvent{Type: types.EventQueryStart})
		c.Handle(types.QueryEvent{Type: types.EventTextDelta, Text: "d0"})

		ws2 := hs.dialWS(t)
		meta := readMetadata(t, ws2)
		if meta.History != nil || meta.Snapshot != nil {
			t.Fatalf("metadata embeds history/snapshot (%.40s / %.40s), want both stripped", meta.History, meta.Snapshot)
		}

		// The streamed block rides the page's stream window (and the page
		// must be the very next frame after metadata).
		stream := extractPageStream(t, requestHistory(t, ws2, "", 30, 1))
		if len(stream) != 1 {
			t.Fatalf("page stream should have 1 text block, got %d", len(stream))
		}
		if stream[0].Kind != "text" || stream[0].Text != "d0" {
			t.Fatalf("page stream block = kind=%s text=%q, want text \"d0\"", stream[0].Kind, stream[0].Text)
		}

		// Nothing may follow the metadata unprompted.
		// The 300ms observation span runs on the bubble's virtual clock: it
		// advances only when every goroutine is durably blocked, so "no frame
		// within 300ms" is proven deterministically and in zero real time.
		// Runs last: a read timeout is terminal for a gorilla connection.
		_ = ws2.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		if _, data, err := ws2.ReadMessage(); err == nil {
			t.Fatalf("takeover must not push frames after metadata, got: %s", string(data))
		}
	})
}

// TestTakeover_ReplayIdxPastMessagesNoReplay pins the no-frame takeover
// contract on a stale query-start index (index pointing past the message
// list): with the query_start replay deleted, nothing may follow the
// metadata regardless of the recorded index.
func TestTakeover_ReplayIdxPastMessagesNoReplay(t *testing.T) {
	hermeticWUI(t, func(t *testing.T, c *WUIConnector, hs *chatServer) {
		_ = hs.dialDrained(t)

		// One message on record, index pointing one past its end.
		c.mock().SetMessagesFn(func() []types.Message {
			return []types.Message{
				{ID: "u1", Role: types.RoleUser, Timestamp: time.Unix(1000, 0),
					Content: []types.ContentBlock{{Type: types.ContentTypeText, Text: "prefill query"}}},
			}
		})
		c.mock().SetQueryStartMsgIdxFn(func() int { return 1 })

		ws2 := hs.dialWS(t)
		readMetadata(t, ws2)

		// The 300ms observation span proves no frame follows the metadata,
		// on the bubble's virtual clock.
		_ = ws2.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		if _, data, err := ws2.ReadMessage(); err == nil {
			t.Fatalf("stale query start index must not produce frames after metadata, got: %s", string(data))
		}
	})
}
