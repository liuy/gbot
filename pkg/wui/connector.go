// Package wui implements the gbot web chat connector: an HTTP+WS server
// that serves a React SPA, bridges the engine's QueryEvent stream over
// WebSocket to browser/WebView clients, and handles Ask (permission)
// interactions via a request/response WS protocol.
//
// The connector subscribes to the main engine's hub (the same engine the TUI
// drives). It is request-driven: inbound WS messages trigger queries; the
// connector itself owns no polling loop.
package wui

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/liuy/gbot/pkg/config"
	"github.com/liuy/gbot/pkg/engine"
	"github.com/liuy/gbot/pkg/hub"
	"github.com/liuy/gbot/pkg/llm"
	"github.com/liuy/gbot/pkg/media"
	"github.com/liuy/gbot/pkg/memory/short"
	"github.com/liuy/gbot/pkg/quota"
	"github.com/liuy/gbot/pkg/tool"
	"github.com/liuy/gbot/pkg/tool/job"
	"github.com/liuy/gbot/pkg/tool/task"
	"github.com/liuy/gbot/pkg/transport"
	"github.com/liuy/gbot/pkg/types"
	"github.com/liuy/gbot/pkg/utils"
	"unicode/utf8"
)

// queryEventWithAbort embeds QueryEvent and adds an "aborted" boolean for the
// query_end wire payload. The engine's terminal Error is `json:"-"` so it
// never crosses the WS boundary; this is the only channel for the frontend to
// learn the query was user-interrupted (mirrors TUI's
// errors.AsType[*engine.AbortError] check at pkg/tui/repl.go:1134). For
// non-abort events Aborted is false and omitempty drops the key, so the wire
// shape is byte-identical to marshalling QueryEvent directly.
type queryEventWithAbort struct {
	types.QueryEvent
	Aborted bool `json:"aborted,omitempty"`
	// Rewound reports that the server actually auto-rewound the aborted
	// prompt out of the transcript. The client rewinds its bubbles only on
	// this flag — its queue view can diverge from the engine's, and a
	// client-side rewind without the server's would resurrect the prompt on
	// the next history load.
	Rewound bool `json:"rewound,omitempty"`
	// RewoundText names the exact prompt the server rewound (first text
	// block), so clients pop THAT message instead of guessing "my last user
	// message" — a stale-streaming queue misroute, an observer tab, or a
	// takeover snapshot can all leave the rewound prompt absent from a
	// client's local view, and the boolean alone then pops the wrong (old)
	// message. Absent when no rewind ran or the prompt had no text block
	// (attachment-only prompts fall back to legacy client behavior).
	RewoundText string `json:"rewound_text,omitempty"`
}

// engineClient is the subset of engine.Engine methods the connector uses.
// Defined as an interface so tests can substitute a mock without polluting
// production code with test-only seam fields.
type engineClient interface {
	Query(ctx context.Context, userMessage, systemPrompt string)
	QueryWithContent(ctx context.Context, content []types.ContentBlock, systemPrompt string)
	IsBusy() bool
	Messages() []types.Message
	QueryStartMsgIdx() int
	Tools() map[string]tool.Tool
	EnqueueAttachment(item types.QueuedItem)
	Abort()
	RewindTo(idx int) error
	RemoveAttachment(uuid string) bool
	PendingAttachments() []types.QueuedItem
	SystemPrompt() string
	TaskList() *task.List
	SwitchSession(sessionID string) error
	ListSessions(limit int) ([]*short.Session, error)
	NewSession() (string, error)
	UpdateSessionTitle(sessionID, title string) error
	SessionID() string
	EngineID() string
	Model() string
	ProjectDir() string
	ContextWindow() int
	GetContextTokens() int
	ContextBreakdown() *engine.ContextBreakdown
	SetProvider(provider llm.Provider)
	SetModel(model string)
	Provider() llm.Provider
	SetThinking(effort llm.Effort) error
	Thinking() llm.Effort
	SetMaxTokens(n int)
	SetInputModalities(modalities []string)
	UpdateAutoCompactConfig(cfg engine.AutoCompactConfig)
	// PreCompactMessages pages SQLite messages that live before the last
	// compact boundary. See engineAdapter.PreCompactMessages for contract.
	PreCompactMessages(delivered, limit int) (msgs []*short.TranscriptMessage, total int, hasBoundary bool)
	ManualCompact(ctx context.Context, userMsg types.Message, customInstructions string) (*short.CompactResult, error)
	// Jobs snapshots the engine's background jobs for the restart busy probe.
	Jobs() []*job.JobInfo
	// KillJob terminates a background job by ID (prefix-routed by the
	// MultiRegistry to the bash/agent registry).
	KillJob(id string) error
	// JobTail returns the rolling tail of a background bash job's output.
	JobTail(id string) (string, bool)
	// JobSummaries lists background jobs without materializing per-job
	// output buffers — sendMetadata enumerates it once per takeover to
	// reconcile the panel. See job.SummaryLister.
	JobSummaries() []*job.JobInfo
}

// engineAdapter wraps *engine.Engine so it satisfies engineClient. The only
// mismatch is RewindTo: the engine returns (*RewindResult, error) but the
// connector only cares whether it succeeded, so the adapter discards the result.
type engineAdapter struct {
	eng *engine.Engine
}

var _ engineClient = (*engineAdapter)(nil)

func (a *engineAdapter) Query(ctx context.Context, userMessage, systemPrompt string) {
	a.eng.Query(ctx, userMessage, systemPrompt)
}
func (a *engineAdapter) QueryWithContent(ctx context.Context, content []types.ContentBlock, systemPrompt string) {
	a.eng.QueryWithContent(ctx, content, systemPrompt)
}
func (a *engineAdapter) IsBusy() bool                { return a.eng.IsBusy() }
func (a *engineAdapter) Messages() []types.Message   { return a.eng.Messages() }
func (a *engineAdapter) QueryStartMsgIdx() int       { return a.eng.QueryStartMsgIdx() }
func (a *engineAdapter) Tools() map[string]tool.Tool { return a.eng.Tools() }
func (a *engineAdapter) EnqueueAttachment(item types.QueuedItem) {
	a.eng.EnqueueAttachment(item)
}
func (a *engineAdapter) Abort()                            { a.eng.Abort() }
func (a *engineAdapter) RemoveAttachment(uuid string) bool { return a.eng.RemoveAttachment(uuid) }
func (a *engineAdapter) PendingAttachments() []types.QueuedItem {
	return a.eng.PendingAttachments()
}
func (a *engineAdapter) SystemPrompt() string { return a.eng.SystemPrompt() }
func (a *engineAdapter) TaskList() *task.List { return a.eng.TaskList() }
func (a *engineAdapter) RewindTo(idx int) error {
	res, err := a.eng.RewindTo(idx)
	if err != nil {
		return err
	}
	// Partial restore (lost backup): the rewind itself succeeded — do not
	// fail the caller, but leave a trace for diagnosis.
	if res != nil && res.RestoreErr != nil {
		slog.Warn("wui:rewind:partial_restore", "idx", idx, "error", res.RestoreErr)
	}
	return nil
}
func (a *engineAdapter) SwitchSession(sessionID string) error {
	_, err := a.eng.SwitchSession(sessionID)
	return err
}
func (a *engineAdapter) ListSessions(limit int) ([]*short.Session, error) {
	return a.eng.ListSessions(limit)
}
func (a *engineAdapter) NewSession() (string, error) {
	if err := a.eng.NewSession(a.eng.ProjectDir(), ""); err != nil {
		return "", err
	}
	return a.eng.SessionID(), nil
}
func (a *engineAdapter) UpdateSessionTitle(sessionID, title string) error {
	store := a.eng.Store()
	if store == nil {
		return fmt.Errorf("engine: no store")
	}
	return store.UpdateSessionTitle(sessionID, title)
}

func (a *engineAdapter) SessionID() string     { return a.eng.SessionID() }
func (a *engineAdapter) EngineID() string      { return a.eng.EngineID() }
func (a *engineAdapter) Model() string         { return a.eng.Model() }
func (a *engineAdapter) ProjectDir() string    { return a.eng.ProjectDir() }
func (a *engineAdapter) ContextWindow() int    { return a.eng.ContextWindow() }
func (a *engineAdapter) GetContextTokens() int { return a.eng.GetContextTokens() }
func (a *engineAdapter) ContextBreakdown() *engine.ContextBreakdown {
	return a.eng.ContextBreakdown()
}

func (a *engineAdapter) SetProvider(p llm.Provider)     { a.eng.SetProvider(p) }
func (a *engineAdapter) SetModel(m string)              { a.eng.SetModel(m) }
func (a *engineAdapter) Provider() llm.Provider         { return a.eng.Provider() }
func (a *engineAdapter) SetThinking(e llm.Effort) error { return a.eng.SetThinking(e) }
func (a *engineAdapter) Thinking() llm.Effort           { return a.eng.Thinking() }
func (a *engineAdapter) SetMaxTokens(n int)             { a.eng.SetMaxTokens(n) }
func (a *engineAdapter) SetInputModalities(m []string)  { a.eng.SetInputModalities(m) }
func (a *engineAdapter) UpdateAutoCompactConfig(cfg engine.AutoCompactConfig) {
	a.eng.UpdateAutoCompactConfig(cfg)
}

// PreCompactMessages pages SQLite messages that live before the engine's last
// compact boundary. Delegates to the standalone preCompactMessages helper so
// the core logic can be tested without constructing a full *engine.Engine.
// Returns nil/0/false when the engine has no store or no boundary exists.
func (a *engineAdapter) PreCompactMessages(delivered, limit int) ([]*short.TranscriptMessage, int, bool) {
	store := a.eng.Store()
	if store == nil {
		return nil, 0, false
	}
	return preCompactMessages(store, a.eng.SessionID(), delivered, limit)
}

func (a *engineAdapter) ManualCompact(ctx context.Context, userMsg types.Message, customInstructions string) (*short.CompactResult, error) {
	return a.eng.ManualCompact(ctx, userMsg, customInstructions)
}

func (a *engineAdapter) Jobs() []*job.JobInfo {
	refs := a.eng.ToolRefs()
	if refs.JobReg == nil {
		return nil
	}
	return refs.JobReg.List()
}

func (a *engineAdapter) KillJob(id string) error {
	refs := a.eng.ToolRefs()
	if refs.JobReg == nil {
		return fmt.Errorf("job registry not available")
	}
	return refs.JobReg.Kill(id)
}

func (a *engineAdapter) JobTail(id string) (string, bool) {
	refs := a.eng.ToolRefs()
	if refs.BashReg == nil {
		return "", false
	}
	bt, ok := refs.BashReg.Get(id)
	if !ok {
		return "", false
	}
	return bt.Tail(), true
}

// JobSummaries calls ListSummaries directly: ToolRefs().JobReg is a concrete
// *job.MultiRegistry, which always implements SummaryLister, so an
// assertion-with-fallback here would be dead code. The fallback lives inside
// MultiRegistry where sub-registries are interface values.
func (a *engineAdapter) JobSummaries() []*job.JobInfo {
	refs := a.eng.ToolRefs()
	if refs.JobReg == nil {
		return nil
	}
	return refs.JobReg.ListSummaries()
}

// queryStats accumulates per-query stats (usage + start time + tool count +
// thinking duration) for connect_status. All fields are atomic because they
// are written by onEngineEvent (hub goroutine) and read by switchEngine/
// sendMetadata (readLoop goroutine) without a lock. Reset on any
// runTurns-exit EventQueryEnd (mainline query or attachment drain); startMs
// is anchored by EventQueryStart or the first top-level EventTurnStart of
// the run (drains emit no query_start).
type queryStats struct {
	inputTokens              atomic.Int64
	outputTokens             atomic.Int64
	cacheReadInputTokens     atomic.Int64
	cacheCreationInputTokens atomic.Int64
	toolCount                atomic.Int64
	thinkingMs               atomic.Int64
	startMs                  atomic.Int64
}

// thumbCache memoizes resized history thumbnails so buildHistoryChatMsg
// does not re-decode + re-scale + re-base64 the same image on every
// history_request. Key is "<path>|<mtime>" so a replaced file invalidates.
// Bounded to ~100 entries via FIFO eviction (LRU is aspirational — a simple
// map + insertion-order slice is fine for this workload, since history is
// rebuilt in temporal order each time).
type thumbCache struct {
	mu    sync.Mutex
	order []string
	m     map[string]string
	cap   int
}

func newThumbCache() *thumbCache {
	return &thumbCache{m: map[string]string{}, cap: 100}
}

func (tc *thumbCache) get(key string) (string, bool) {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	v, ok := tc.m[key]
	return v, ok
}

func (tc *thumbCache) put(key, dataURL string) {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if _, exists := tc.m[key]; exists {
		tc.m[key] = dataURL
		// Move-to-back: a re-put on an existing key refreshes its position
		// in the FIFO order so it is not evicted before newer entries. This
		// gives the cache LRU-like semantics for the workload where the
		// same path is requested multiple times across history refreshes.
		for i, k := range tc.order {
			if k == key {
				tc.order = append(tc.order[:i], tc.order[i+1:]...)
				break
			}
		}
		tc.order = append(tc.order, key)
		return
	}
	tc.m[key] = dataURL
	tc.order = append(tc.order, key)
	if len(tc.order) > tc.cap {
		evict := tc.order[0]
		tc.order = tc.order[1:]
		delete(tc.m, evict)
	}
}

// streamBlock is one node in the streaming Block[] tree, matching client
// model.ts Block type. JSON tags produce the exact field names the client expects.
type streamBlock struct {
	Kind          string        `json:"kind"`                    // "text" | "thinking" | "tool"
	ID            string        `json:"id"`                      // all kinds
	Text          string        `json:"text,omitempty"`          // kind == "text" | "thinking"
	Name          string        `json:"name,omitempty"`          // kind == "tool"
	Summary       string        `json:"summary,omitempty"`       // kind == "tool"
	IsSearch      bool          `json:"isSearch,omitempty"`      // kind == "tool"
	IsRead        bool          `json:"isRead,omitempty"`        // kind == "tool"
	IsList        bool          `json:"isList,omitempty"`        // kind == "tool"
	IsLsp         bool          `json:"isLsp,omitempty"`         // kind == "tool"
	IsTask        bool          `json:"isTask,omitempty"`        // kind == "tool"
	IsWeb         bool          `json:"isWeb,omitempty"`         // kind == "tool"
	Brief         string        `json:"brief,omitempty"`         // kind == "tool": Agent orchestrator prompt for the brief box
	State         string        `json:"state,omitempty"`         // kind == "tool": "running" | "done" | "error"
	DisplayOutput string        `json:"displayOutput,omitempty"` // kind == "tool"
	TimingNs      int64         `json:"timingNs,omitempty"`      // kind == "tool"
	DurationNs    int64         `json:"durationNs,omitempty"`    // kind == "thinking"
	Active        bool          `json:"active,omitempty"`        // kind == "thinking"
	StartedAt     int64         `json:"startedAt,omitempty"`     // kind == "thinking" | "tool"
	Children      []streamBlock `json:"children"`                // kind == "tool"
	// Truncated/TruncatedCursor are set by the recursive window freeze when
	// a block's children were head-truncated: Truncated counts the hidden
	// older children and TruncatedCursor ("s:E:G") anchors subtree paging
	// back into them while the region is still in flight.
	Truncated       int    `json:"truncated,omitempty"`
	TruncatedCursor string `json:"truncatedCursor,omitempty"`
}

// wuiMonotonic is the process-level counter seeding stream-region
// generations and stamping page/event seq numbers. Process-level (not
// per-slot) on purpose: a rebuilt slot must never reuse a generation some
// old anchor still points at, and page seqs must never regress across an
// engine switch — both fall out of one monotonic source.
var wuiMonotonic atomic.Uint64

// streamState is one region of a slot's stream (blocks plus the query-active
// boundary marker). Everything — the map and every region's contents — is
// protected by slot.ssMu (hub goroutine in onEngineEvent, readLoop goroutine
// in sendMetadata).
type streamState struct {
	blocks []streamBlock
	// gen identifies this region incarnation for anchor cursors: query_end
	// replaces the region wholesale, so a block count alone cannot tell an
	// old anchor "your blocks are gone" from "they are still there".
	gen int
	// queryActive marks the two-region boundary: while turns are running,
	// drained messages live here as user blocks (buildHistory truncates at
	// queryStartMsgIdx so this is their only representation); idle, history
	// owns every appended row and an echo block would double-render on
	// takeover. Set by top-level turn_start, cleared implicitly by the
	// query_end reset of the "" region.
	queryActive bool
	// feedAnchor is the job's own parent tool id: the job engine's events
	// carry it in Agent.ParentToolUseID and are masked to the region root;
	// deeper parents nest by block tree. The chat root's anchor is always ""
	// and never read.
	feedAnchor string
	// frozen marks a terminated job's region. Phase C truncates it to the
	// last jobTerminalLastN blocks and drops later process events (a late
	// idle-kick query on a dead job must not resurrect the card).
	frozen bool
}

// engineSlot holds the per-engine state. Each engine gets its own streams map,
// queryStats, and taskToolIDs so background engines accumulate state
// independently of the active one. The active flag + ssMu mutex are
// atomic because they are set by switchEngine (readLoop goroutine) and read
// by onEngineEvent (hub goroutine).
type engineSlot struct {
	engineID    string
	engine      engineClient
	hub         *hub.Hub
	unsubscribe func()
	ssMu        sync.Mutex
	// streams is ONE stream partitioned by lifetime region, not several
	// streams. Key "" is the query-world region — the chat timeline, born at
	// query start, reset at query_end, its content lands in the DB — and a
	// job id keys that job's session-world region — the job card, born at
	// job_started, dying at job_terminated. Inside every region the same
	// streamState + tool-id nesting rules apply, and the chat view and the
	// jobs-panel view are disjoint projections of the same stream: a
	// JobID-tagged event lands in exactly one region.
	//
	// Locking: the map AND every region's contents (the whole jobs panel
	// state below included) are one unified ssMu domain. engineClient calls
	// (JobSummaries, JobTail — the latter only at takeover hydration) are
	// ALWAYS made holding NO connector lock — under ssMu they would close the
	// cycle ssMu → s.mu (StreamingOutput.Write holds s.mu across onProgress →
	// hub.Dispatch → onEngineEvent taking ssMu) → ssMu.
	streams     map[string]*streamState
	queryStats  queryStats
	taskToolIDs map[string]bool
	// cancelEpoch bumps on every cancel_queued for this engine. The async
	// assemble goroutine captures it at frame receipt and compares before
	// enqueueing — a bump means the user cancelled while a document was
	// still parsing (up to 30s), and the item must NOT enter the queue
	// (the client has already cleared its bubbles); it is restored to the
	// client instead, exactly like a synchronous pop.
	cancelEpoch atomic.Uint64
	active      atomic.Bool
	// name is the manager's display name; system marks dream-like engines.
	// Both feed the restart busy report (system engines are excluded there).
	name   string
	system bool

	// Background-jobs panel state, guarded by ssMu (same unified domain as
	// streams: written by onEngineEvent's lifecycle/delta/stream branches and
	// the readLoop's session/takeover paths). Maps are nil on slots built
	// directly by tests (guarded); the streams map always carries the ""
	// chat-root region on built slots.
	jobView      map[string]*jobViewEntry // id → display snapshot (terminal kept until cleared)
	lastJobsPush string                   // last job_list JSON, diff baseline
}

// wsMsg carries one outbound WS frame through the outbound queue. isBinary
// selects the gorilla opcode (TextMessage vs BinaryMessage) in wsWriter, so
// a single queue + single writer goroutine owns both frame types and FIFO
// ordering is the only synchronization needed between frame types.
type wsMsg struct {
	data     []byte
	isBinary bool
}

// outQueue is one era's outbound frame queue. A new era starts at every
// sendMetadata (takeover, engine_switch, session switch/new): the old queue
// is closed — pending frames are dropped and blocked pushers released — and
// metadata becomes the first frame of a fresh queue. Queue identity (not
// sequence numbers) is what orders frames vs the handshake: a pusher that
// captured the old queue cannot interleave with the new era.
type outQueue struct {
	mu     sync.Mutex
	frames []wsMsg
	cap    int
	closed bool
	pushes int           // total frames ever pushed; 0 means pristine
	notify chan struct{} // cap 1, writer wakeup; closed on close
	room   chan struct{} // cap 1, pusher wakeup on take; closed on close
}

func newOutQueue(capacity int) *outQueue {
	return &outQueue{
		cap:    capacity,
		notify: make(chan struct{}, 1),
		room:   make(chan struct{}, 1),
	}
}

// signalLocked nudges ch without blocking. A cap-1 channel may already hold
// a token, which is fine: a token therefore pends whenever frames are
// queued or room exists, so a waiter always wakes. Callers must hold mu and
// have already observed !closed — close() closes both channels under mu, so
// a signaler holding mu can never send on a closed channel.
func (q *outQueue) signalLocked(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// push appends m, blocking while the queue is at capacity (one warn per
// blocking episode, mirroring the old sendWS full-channel warn). The frame
// is dropped — not an error — when the queue closes (its era was superseded)
// or done fires (shutdown).
func (q *outQueue) push(m wsMsg, done <-chan struct{}) {
	q.mu.Lock()
	warned := false
	for {
		if q.closed {
			q.mu.Unlock()
			return
		}
		if len(q.frames) < q.cap {
			q.frames = append(q.frames, m)
			q.pushes++
			q.signalLocked(q.notify)
			q.mu.Unlock()
			return
		}
		if !warned {
			warned = true
			slog.Warn("wui:sendWS blocked (outbound queue full)", "len", len(q.frames), "cap", q.cap)
		}
		q.mu.Unlock()
		select {
		case <-q.room:
		case <-done:
			return
		}
		q.mu.Lock()
	}
}

// take atomically swaps out all queued frames (nil when empty). After close
// it returns nil forever: a closed queue never resurrects frames.
func (q *outQueue) take() []wsMsg {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || len(q.frames) == 0 {
		return nil
	}
	frames := q.frames
	q.frames = nil
	q.signalLocked(q.room)
	return frames
}

// close drops all pending frames and wakes every blocked pusher (room) and
// the writer (notify). A closed channel receives forever, which is correct
// here: each queue is single-era, so close is terminal. Idempotent because
// Stop, CloseForUpgrade, and serveChatWS may all see the same queue.
func (q *outQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.closed = true
	q.frames = nil
	close(q.room)
	close(q.notify)
}

// isPristine reports whether no frame was ever pushed. sendMetadata reuses
// a pristine queue (first connect) and flips to a fresh one otherwise.
func (q *outQueue) isPristine() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.pushes == 0
}

// len returns the number of queued frames. Test helper.
func (q *outQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.frames)
}

// WUIConnector drives the web chat. It owns an EngineManager, subscribes
// to every engine's hub, and routes events to the single active WS
// connection. Inbound WS messages operate on the active engine;
// engine_switch swaps the active engine via atomic flag flip and pushes
// metadata (with embedded streamState snapshot).
type WUIConnector struct {
	mgr   *engine.EngineManager
	slots map[string]*engineSlot // keyed by engine ID

	// active is the active engine ID. atomic.Pointer for lock-free reads.
	active atomic.Pointer[string]

	// Ask → ResponseCh plumbing. When the engine dispatches EventAsk, Handle
	// stores evt.Ask under a fresh monotonic id and emits the ask outbound.
	// When the client responds, the WS handler looks up the id and writes to
	// ResponseCh. On disconnect, all pending asks are aborted.
	pendingAsks map[string]*types.AskEvent
	pendingMu   sync.Mutex
	askCounter  atomic.Int64

	// The single active WS connection. The connector supports one client at a
	// time; a new connection replaces the prior one via takeover.
	activeWS atomic.Pointer[websocket.Conn]

	// outQ is the current era's outbound frame queue. All WS writes go
	// through sendWS → outQ → wsWriter, which enforces gorilla's
	// single-writer constraint without a mutex on the hot path. The queue
	// is swapped — and the old one closed, dropping its frames — at every
	// metadata handshake, so frames queued for a superseded client can
	// neither delay nor precede the new client's metadata. Takeover
	// (serveChatWS) is the one write exception: it uses WriteControl
	// (gorilla's only concurrency-safe write method) to send a close frame
	// directly, bypassing the queue.
	outQ atomic.Pointer[outQueue]

	// done signals the wsWriter goroutine to exit during shutdown.
	done chan struct{}

	// slotsMu guards only the slots map (registerEngine at runtime).
	slotsMu sync.RWMutex

	// providers + providerConfigs drive the model picker (config message +
	// model_switch handler). providers maps provider name → llm.Provider
	// (only providers with resolved API keys appear here). providerConfigs
	// is the full config map used for model ordering + capability resolution.
	providers       map[string]llm.Provider
	providerConfigs map[string]*config.Provider

	// sttDefault mirrors config.STT.Default (set via SetSTTDefault at
	// startup); buildConfig uses it with providerConfigs to decide whether
	// the mic button is offered.
	sttDefault string

	// ttsDefault mirrors config.TTS.Default the same way; the voice entry
	// is offered only when stt AND tts both resolve.
	ttsDefault string

	// degradedFn, when set, is the live source of the degrade reason for the
	// config frame's banner field. It reads the reload env holder so a
	// successful reload clears the banner without a new push channel.
	degradedFn func() string

	// providersFn, when set, supersedes the construction-time provider maps:
	// a degraded boot starts with empty maps and only a reload can repopulate
	// the picker/model_switch/quota/stt views without a restart.
	providersFn func() (map[string]llm.Provider, map[string]*config.Provider)

	// createEngine builds a new engine, registers it in the manager, and
	// subscribes this connector to its hub. Set by main.go via
	// SetCreateEngineFn. nil when engine_new is not supported.
	createEngine func(name string) (string, error)
	// deleteSessions removes every persisted session bound to one engine.
	// Set by main.go via SetDeleteSessionsFn; the store lives outside the
	// connector, exactly like createEngine's engine factory. nil skips the
	// session cleanup (tests without a store).
	deleteSessions func(engineID string) error

	// mediaCache saves files uploaded via the HTTP upload route and backs the
	// content-addressed attachment ids the commit frame resolves. nil until
	// SetMediaCache is called — handlers must check for nil and degrade to
	// text-only when unset.
	mediaCache *media.Store

	// restoreMu guards rewindStash (written by the hub goroutine in
	// autoRewindOnAbortFor, consumed by readLoop's restore_attachments
	// handler).
	restoreMu   sync.Mutex
	rewindStash *rewindStash

	// thumbs memoizes resized history thumbnails (data URL form) so
	// buildHistoryChatMsg does not re-decode on every history_request.
	thumbs *thumbCache

	// testMock caches the mockEngine for lock-free test access via mock().
	// nil in production connectors. Set only by newTestConnector* helpers.
	// Typed as any so the production file does not depend on the test-only
	// mockEngine type; mock() (in helpers_test.go) does the type assertion.
	testMock any

	// transport routes plugin stream channels for this connector's active
	// client (see pkg/transport). nil until SetTransport is called — readLoop
	// and channel_open degrade to errors without it. activeSink holds the
	// channel sink of the CURRENT WS connection era; takeover swaps it and
	// unbinds the previous client's channels.
	transport  *transport.Hub
	activeSink atomic.Pointer[channelSink]

	// stopOnce makes Stop idempotent: synctest-based tests stop the
	// connector inside the bubble via defer, and the helper's t.Cleanup
	// fires Stop again after the bubble exits. Production calls Stop once;
	// double-close of done would panic there otherwise.
	stopOnce sync.Once
}

// outQueueCapacity keeps backpressure parity with the old wsCh: a slow
// current-era client still parks event senders, but a handshake never
// queues behind them (era close releases parked pushers instantly).
const outQueueCapacity = 1024

// New builds a WUIConnector bound to an EngineManager. The connector
// subscribes to every engine's hub immediately. The active engine is set
// from mgr.ActiveID(). main.go must call SetCreateEngineFn to enable
// engine_new.
func New(mgr *engine.EngineManager, providers map[string]llm.Provider, providerConfigs map[string]*config.Provider) *WUIConnector {
	c := &WUIConnector{
		mgr:             mgr,
		slots:           make(map[string]*engineSlot),
		pendingAsks:     make(map[string]*types.AskEvent),
		providers:       providers,
		providerConfigs: providerConfigs,
		done:            make(chan struct{}),
		thumbs:          newThumbCache(),
	}
	c.outQ.Store(newOutQueue(outQueueCapacity))
	for _, vs := range mgr.List() {
		c.registerEngine(vs)
	}
	activeID := mgr.ActiveID()
	c.active.Store(&activeID)
	go c.wsWriter()
	return c
}

// ActiveID returns the active engine ID in a lock-free manner.
func (c *WUIConnector) ActiveID() string {
	p := c.active.Load()
	if p == nil {
		return ""
	}
	return *p
}

// SetSTTDefault records the configured STT default ("provider/model") for
// buildConfig's mic-availability flag.
func (c *WUIConnector) SetSTTDefault(d string) {
	c.sttDefault = d
}

// SetTTSDefault records the configured TTS default the same way.
func (c *WUIConnector) SetTTSDefault(d string) {
	c.ttsDefault = d
}

// SetDegradedFn injects the live degrade-reason source (empty = healthy).
// Mirrors the SetSTTDefault pre-listen injection pattern; nil keeps the
// connector in its previous behavior (never degraded).
func (c *WUIConnector) SetDegradedFn(fn func() string) {
	c.degradedFn = fn
}

// SetProvidersFn injects the live provider-map source, superseding the
// construction-time maps when set. nil keeps construction-time behavior
// (test fixtures that inject maps via New keep working).
func (c *WUIConnector) SetProvidersFn(fn func() (map[string]llm.Provider, map[string]*config.Provider)) {
	c.providersFn = fn
}

// liveProviders returns the current provider tables: the injected live
// source when set (degraded boot → reload recovery repopulates without a
// restart), else the construction-time maps.
func (c *WUIConnector) liveProviders() (map[string]llm.Provider, map[string]*config.Provider) {
	if c.providersFn != nil {
		if providers, configs := c.providersFn(); providers != nil && configs != nil {
			return providers, configs
		}
	}
	return c.providers, c.providerConfigs
}

// sttAvailable reports whether the STT default resolves to a model on an
// audio provider. Uses the startup-cached sttDefault + providerConfigs, so
// no disk read happens per config frame.
func (c *WUIConnector) sttAvailable() bool {
	if c.sttDefault == "" {
		return false
	}
	_, providerConfigs := c.liveProviders()
	providers := make([]config.Provider, 0, len(providerConfigs))
	for _, p := range providerConfigs {
		providers = append(providers, *p)
	}
	cfg := &config.Config{Providers: providers, STT: config.STTConfig{Default: c.sttDefault}}
	_, _, err := cfg.ResolveSTT()
	return err == nil
}

// ttsAvailable mirrors sttAvailable for the TTS default (startup cache only,
// no disk read per config frame).
func (c *WUIConnector) ttsAvailable() bool {
	if c.ttsDefault == "" {
		return false
	}
	_, providerConfigs := c.liveProviders()
	providers := make([]config.Provider, 0, len(providerConfigs))
	for _, p := range providerConfigs {
		providers = append(providers, *p)
	}
	cfg := &config.Config{Providers: providers, TTS: config.TTSConfig{Default: c.ttsDefault}}
	_, _, err := cfg.ResolveTTS()
	return err == nil
}

// wsWriter is the single WS writer goroutine. All outbound frames — text and
// binary — flow through the current era's outQueue. Started in New(),
// stopped by closing done in Stop(). A queue whose era ended (closed by a
// metadata handshake) wakes the writer via its closed notify channel; the
// loop-top re-load then picks up the new era's queue.
func (c *WUIConnector) wsWriter() {
	for {
		q := c.outQ.Load()
		frames := q.take()
		if frames == nil {
			select {
			case <-q.notify: // fires on push or on queue close
			case <-c.done:
				return
			}
			continue
		}
		for _, msg := range frames {
			// Load the conn BEFORE the era check, i.e. in the OPPOSITE
			// order of serveChatWS's swaps (outQ first, then activeWS):
			// observing a NEW conn here implies the outQ swap already
			// happened, so the era check right after breaks. Loaded in
			// the other order, both swaps could land between the two
			// loads — the check would pass, the conn would be the NEW
			// one, and an old-era frame would beat the new client's
			// metadata.
			ws := c.activeWS.Load()
			// Era check per frame: this batch was taken from q, but the
			// era can flip (takeover swaps outQ) while the batch is
			// mid-write. Without this check the batch tail would land on
			// the NEW conn before its metadata frame.
			if c.outQ.Load() != q {
				break
			}
			if ws == nil {
				continue // no conn: drop (existing semantics)
			}
			opcode := websocket.TextMessage
			if msg.isBinary {
				opcode = websocket.BinaryMessage
			}
			_ = ws.SetWriteDeadline(time.Now().Add(30 * time.Second))
			if err := ws.WriteMessage(opcode, msg.data); err != nil {
				// CAS, not Store: this ws may already be superseded by a
				// takeover — Store(nil) would clobber the freshly installed
				// conn and silently drop the whole new era.
				c.activeWS.CompareAndSwap(ws, nil)
				slog.Warn("wui:ws write failed", "error", err)
			}
		}
	}
}

// sendWS enqueues a payload for the wsWriter goroutine.
// Logs a warning if the outbound queue is full (slow WS client).
func (c *WUIConnector) sendWS(payload []byte) {
	c.outQ.Load().push(wsMsg{data: payload, isBinary: false}, c.done)
}

// activeSlot returns the slot for the active engine. Uses ActiveID() for
// lock-free read. Returns nil if active is unset or the slot is missing.
func (c *WUIConnector) activeSlot() *engineSlot {
	c.slotsMu.RLock()
	defer c.slotsMu.RUnlock()
	return c.slots[c.ActiveID()]
}

// activeEngine returns the active engine's engineClient (may be nil during
// init). Convenience wrapper for inbound WS handlers that always operate on
// the active engine.
func (c *WUIConnector) activeEngine() engineClient {
	if s := c.activeSlot(); s != nil {
		return s.engine
	}
	return nil
}

// ObserveLLM resolves the active engine's provider/model for the game observe
// handler. Any missing piece (no active engine, nil provider, empty model)
// reports not-ok — the handler answers 503 instead of attempting a call it
// cannot make.
func (c *WUIConnector) ObserveLLM() (llm.Provider, string, bool) {
	eng := c.activeEngine()
	if eng == nil {
		return nil, "", false
	}
	p, m := eng.Provider(), eng.Model()
	if p == nil || m == "" {
		return nil, "", false
	}
	return p, m, true
}

// engineHubShim is a per-engine hub.EventHandler that tags each event with
// the engine ID so onEngineEvent knows which slot to route to. One shim
// is created per registered engine and subscribed to that engine's hub.
type engineHubShim struct {
	engineID string
	c        *WUIConnector
}

func (s *engineHubShim) Handle(event hub.Event) {
	s.c.onEngineEvent(s.engineID, event)
}

// registerEngine subscribes the connector to vs.Engine's hub and creates a
// per-engine slot. Idempotent: a second call for an existing ID logs and
// returns without re-subscribing (re-subscribing would double-deliver every
// event). Exported as RegisterEngine so main.go can add engines created
// outside the connector (engine_new flow).
func (c *WUIConnector) registerEngine(vs *engine.EngineViewState) {
	if vs.Engine == nil {
		panic(fmt.Sprintf("wui: registerEngine called with nil Engine for %q", vs.ID))
	}
	c.slotsMu.Lock()
	if _, exists := c.slots[vs.ID]; exists {
		c.slotsMu.Unlock()
		slog.Warn("wui: registerEngine called twice for same engine, ignoring", "id", vs.ID)
		return
	}
	c.slotsMu.Unlock()

	h, ok := vs.Engine.Dispatcher().(*hub.Hub)
	if !ok {
		slog.Warn("wui: engine dispatcher is not *hub.Hub, skipping", "id", vs.ID)
		return
	}
	slot := &engineSlot{
		engineID:    vs.ID,
		engine:      &engineAdapter{eng: vs.Engine},
		hub:         h,
		taskToolIDs: map[string]bool{},
		name:        vs.Name,
		system:      vs.System,
		jobView:     make(map[string]*jobViewEntry),
		streams:     map[string]*streamState{"": {gen: int(wuiMonotonic.Add(1))}},
	}
	slot.unsubscribe = h.Subscribe(&engineHubShim{engineID: vs.ID, c: c})

	c.slotsMu.Lock()
	c.slots[vs.ID] = slot
	c.slotsMu.Unlock()
}

// RegisterEngine is the exported wrapper around registerEngine, used by
// main.go's createEngineForWUI to register engines created after boot.
func (c *WUIConnector) RegisterEngine(vs *engine.EngineViewState) {
	c.registerEngine(vs)
}

// Stop unsubscribes from all engine hubs, aborts any pending asks, and clears
// the active WS. Does NOT abort the active query — a brief disconnect (e.g.
// mobile browser backgrounding) should not interrupt the LLM.
func (c *WUIConnector) Stop() {
	c.stopOnce.Do(func() {
		close(c.done)
		// Close the current era so pushers parked on a full queue exit promptly
		// instead of waiting for the done-select inside their blocking loop.
		c.outQ.Load().close()
		c.slotsMu.Lock()
		for _, slot := range c.slots {
			if slot.unsubscribe != nil {
				slot.unsubscribe()
			}
		}
		c.slotsMu.Unlock()
		c.cleanupConn()
	})
}

// CloseForUpgrade closes the active chat WS with 1012 (Service Restart)
// so the client enters upgrade mode (fast reconnect, no error visuals)
// instead of the generic reconnect path. WriteControl is gorilla's only
// concurrency-safe write vs the wsWriter goroutine — same exception as
// takeover.
func (c *WUIConnector) CloseForUpgrade() {
	// Pending frames target the pre-upgrade client; the reconnect's
	// sendMetadata starts a new era anyway. A fresh queue must REPLACE the
	// closed one (same as serveChatWS): a closed queue's notify receives
	// forever and its take() returns nil forever, so the writer would
	// busy-spin at 100% CPU for the seconds of Shutdown before the
	// upgrade's os.Exit. Frames pushed to the interregnum queue are
	// dropped at write time — activeWS is nil by the end of this call.
	oldQ := c.outQ.Swap(newOutQueue(outQueueCapacity))
	oldQ.close()
	if ws := c.activeWS.Swap(nil); ws != nil {
		closeFrame := websocket.FormatCloseMessage(1012, "upgrading")
		_ = ws.WriteControl(websocket.CloseMessage, closeFrame, time.Now().Add(time.Second))
		_ = ws.Close()
	}
}

// BusyReport lists what a restart would interrupt right now. Dream
// (system) engines are excluded on purpose: an interrupted dream tick is
// acceptable — its watermark self-heals on the next tick. Exported
// because pkg/app wires it into AdminDeps.Probe AND the SIGUSR2
// handler — both triggers must see the same activity list.
func (c *WUIConnector) BusyReport() BusyReport {
	c.slotsMu.RLock()
	slots := make([]*engineSlot, 0, len(c.slots))
	for _, s := range c.slots {
		slots = append(slots, s)
	}
	c.slotsMu.RUnlock()

	report := BusyReport{Items: []BusyItem{}}
	for _, s := range slots {
		if s.system {
			continue
		}
		if s.engine.IsBusy() {
			report.Items = append(report.Items, BusyItem{
				Kind:     "query",
				Engine:   s.name,
				EngineID: s.engine.EngineID(),
				Session:  activeSessionTitle(s.engine),
				Detail:   inFlightPromptExcerpt(s.engine),
			})
			report.Busy = true
		}
		for _, j := range s.engine.Jobs() {
			if j == nil || j.Status != "running" {
				continue
			}
			detail := j.Command
			if detail == "" {
				detail = j.Description
			}
			report.Items = append(report.Items, BusyItem{
				Kind:     "job",
				Engine:   s.name,
				EngineID: s.engine.EngineID(),
				Detail:   detail,
			})
			report.Busy = true
		}
	}
	return report
}

// activeSessionTitle resolves the engine's current session title from its
// recent-session list. Empty string when nothing matches — a missing title
// must not blank the rest of the busy item.
func activeSessionTitle(eng engineClient) string {
	sid := eng.SessionID()
	if sid == "" {
		return ""
	}
	sessions, err := eng.ListSessions(50)
	if err != nil {
		return ""
	}
	for _, s := range sessions {
		if s != nil && s.SessionID == sid {
			return s.Title
		}
	}
	return ""
}

// busyDetailMaxRunes caps the in-flight prompt excerpt; the trailing
// ellipsis is added only when truncation actually happened.
const busyDetailMaxRunes = 80

// inFlightPromptExcerpt extracts the user prompt of the query in flight:
// the first user message at or after QueryStartMsgIdx, text blocks joined.
func inFlightPromptExcerpt(eng engineClient) string {
	msgs := eng.Messages()
	start := eng.QueryStartMsgIdx()
	if start < 0 {
		start = 0
	}
	if start > len(msgs) {
		start = len(msgs)
	}
	for _, m := range msgs[start:] {
		if m.Role != types.RoleUser {
			continue
		}
		var parts []string
		for _, cb := range m.Content {
			if cb.Text != "" {
				parts = append(parts, cb.Text)
			}
		}
		if len(parts) == 0 {
			continue
		}
		return truncateRunes(strings.Join(parts, " "), busyDetailMaxRunes)
	}
	return ""
}

// truncateRunes cuts by runes so multi-byte prompts survive truncation
// intact (a byte cut could split a CJK character and corrupt the display).
func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// Handle dispatches an event to the active engine. Kept for test
// compatibility: existing tests call c.Handle(event) to simulate hub dispatch.
// Production code routes events through engineHubShim → onEngineEvent.
func (c *WUIConnector) Handle(event hub.Event) {
	c.onEngineEvent(c.ActiveID(), event)
}

// resetQueryStats zeros all atomic fields in queryStats.
func resetQueryStats(qs *queryStats) {
	qs.inputTokens.Store(0)
	qs.outputTokens.Store(0)
	qs.cacheReadInputTokens.Store(0)
	qs.cacheCreationInputTokens.Store(0)
	qs.toolCount.Store(0)
	qs.thinkingMs.Store(0)
	qs.startMs.Store(0)
}

// accumulateStats adds the event's usage/tool/thinking contributions into
// the slot's atomic queryStats. Called by onEngineEvent for every event.
// Sub-agent events count, but a background job's own token/tool/thinking
// progress is excluded — the job's tokens bill to its completion notification
// <tokens>. The browser's live filter skips job-tagged events the same way,
// and buildStats feeds the takeover restore — both sides must skip in
// lockstep or the numbers jump on takeover.
func accumulateStats(qs *queryStats, event hub.Event) {
	if event.Type == types.EventUsage && event.Usage != nil &&
		(event.Agent == nil || event.Agent.JobID == "") {
		qs.inputTokens.Add(int64(event.Usage.InputTokens))
		qs.outputTokens.Add(int64(event.Usage.OutputTokens))
		qs.cacheReadInputTokens.Add(int64(event.Usage.CacheReadInputTokens))
		qs.cacheCreationInputTokens.Add(int64(event.Usage.CacheCreationInputTokens))
	}
	if event.Type == types.EventQueryStart && event.Agent == nil {
		qs.startMs.Store(time.Now().UnixMilli())
	}
	// Drain-entered runs (processAttachments→runTurns) emit no EventQueryStart;
	// the first top-level turn_start is their only start marker. Anchor once
	// per stats epoch: query_start wins when both fire (mainline queries),
	// later turn_starts never re-anchor, and the next runTurns-exit query_end
	// resets — so the epoch spans exactly one run, matching how toolCount and
	// usage reset on the same event.
	if event.Type == types.EventTurnStart && event.Agent == nil && qs.startMs.Load() == 0 {
		qs.startMs.Store(time.Now().UnixMilli())
	}
	if event.Type == types.EventToolStart && event.ToolUse != nil &&
		(event.Agent == nil || event.Agent.JobID == "") {
		qs.toolCount.Add(1)
	}
	if event.Type == types.EventThinkingEnd && event.Thinking != nil &&
		(event.Agent == nil || event.Agent.JobID == "") {
		qs.thinkingMs.Add(event.Thinking.Duration.Milliseconds())
	}
}

// findBlock searches the block tree depth-first for a tool block with the
// given ID. Returns nil if not found.
func findBlock(blocks []streamBlock, id string) *streamBlock {
	for i := range blocks {
		if blocks[i].Kind == "tool" && blocks[i].ID == id {
			return &blocks[i]
		}
		if len(blocks[i].Children) > 0 {
			if found := findBlock(blocks[i].Children, id); found != nil {
				return found
			}
		}
	}
	return nil
}

// targetList returns the block slice that an event should append to.
// For sub-agent events (Agent != nil), it finds the parent tool's children.
// For top-level events, it returns the root blocks slice.
func targetList(ss *streamState, event hub.Event) *[]streamBlock {
	if event.Agent != nil && event.Agent.ParentToolUseID != "" {
		parent := findBlock(ss.blocks, event.Agent.ParentToolUseID)
		if parent != nil {
			return &parent.Children
		}
		return nil
	}
	return &ss.blocks
}

// updateStreamState mutates streamState from an event. Tree-aware: sub-agent
// events nest into the parent tool's children. Only called from the slot's
// own hub goroutine (onEngineEvent), so no lock needed.
func updateStreamState(ss *streamState, event hub.Event) {
	switch event.Type {
	case types.EventTextDelta:
		list := targetList(ss, event)
		if list == nil {
			return
		}
		if n := len(*list); n > 0 && (*list)[n-1].Kind == "text" {
			(*list)[n-1].Text += event.Text
		} else {
			*list = append(*list, streamBlock{Kind: "text", Text: event.Text})
		}

	case types.EventToolStart:
		if event.ToolUse == nil {
			return
		}
		list := targetList(ss, event)
		if list == nil {
			return
		}
		blk := streamBlock{
			Kind: "tool",
			ID:   event.ToolUse.ID,
			// Raw tool name plus the sub-agent type from the input — the same
			// source history replay reads (agentTypeFromInput) — so a snapshot
			// taken before the sub-agent's first turn_start already carries
			// "Agent Planner". MCP names stay raw here: the browser formats
			// live names itself.
			Name:      liveAgentToolName(event.ToolUse.Name, event.ToolUse.Input),
			Summary:   event.ToolUse.Summary,
			IsSearch:  event.ToolUse.IsSearch,
			IsRead:    event.ToolUse.IsRead,
			IsList:    event.ToolUse.IsList,
			IsLsp:     event.ToolUse.IsLsp,
			IsTask:    event.ToolUse.IsTask,
			IsWeb:     event.ToolUse.Name == "Web",
			State:     "running",
			StartedAt: time.Now().UnixMilli(),
			Children:  []streamBlock{},
		}
		// Non-streaming providers deliver the full input on content_block_start,
		// so the brief can be carved immediately; streaming ones leave it empty
		// here and tool_run fills it in. The raw tool name keys the carve — the
		// display name above already carries the agent type.
		blk.Brief = agentBriefFromInput(event.ToolUse.Name, event.ToolUse.Input)
		*list = append(*list, blk)

	case types.EventToolRun:
		if event.ToolUse == nil {
			return
		}
		b := findBlock(ss.blocks, event.ToolUse.ID)
		if b == nil {
			return
		}
		if brief := agentBriefFromInput(event.ToolUse.Name, event.ToolUse.Input); brief != "" {
			b.Brief = brief
		}
		// Streaming providers deliver the input here: a sub-agent type the
		// tool_start input lacked lands the display name now, before tool_end
		// (immediate for background spawns) closes the block. Never downgrades:
		// a typeless tool_run input leaves an already-named block alone.
		if t := agentTypeFromInput(event.ToolUse.Name, event.ToolUse.Input); t != "" {
			b.Name = event.ToolUse.Name + " " + t
		}

	case types.EventTurnStart:
		// Top-level turn_start opens the streaming region for
		// drained-message echoes. turn_start rather than query_start:
		// auto-turns (processAttachments→runTurns) emit no query_start,
		// and buildHistory truncates their mid-run drains past
		// queryStartMsgIdx — without the echo a takeover renders nothing
		// of them. The idle first batch drains before the first
		// turn_start, so those rows stay history-owned.
		if event.Agent == nil {
			ss.queryActive = true
		}

	case types.EventToolParamDelta:
		if event.PartialInput == nil {
			return
		}
		b := findBlock(ss.blocks, event.PartialInput.ID)
		if b == nil {
			return
		}
		if event.PartialInput.Summary != "" {
			b.Summary = event.PartialInput.Summary
		}
		if event.PartialInput.IsSearch {
			b.IsSearch = true
		}
		if event.PartialInput.IsRead {
			b.IsRead = true
		}
		if event.PartialInput.IsList {
			b.IsList = true
		}
		if event.PartialInput.IsLsp {
			b.IsLsp = true
		}
		if event.PartialInput.IsTask {
			b.IsTask = true
		}

	case types.EventAttachment:
		// Queued message drained at a turn boundary mid-run (or a mid-turn
		// queued message / job-message reminder arriving while turns are
		// running — query or auto-turn). Append a user echo block so
		// takeover snapshot includes it. Prompt-mode attachments carry the
		// original text in attachment.prompt; queued message events and
		// reminder events carry the reminder ENVELOPE in content, so prefer
		// the prompt to keep the snapshot echo unwrapped. StartedAt feeds
		// the client-side reminder row's wall-clock duration slot (the
		// client sniffs the envelope at render time and swaps the echo for
		// a Reminder row). Agent-tagged reminders nest under the parent
		// tool like every other sub-agent event — a root append would
		// double-render what the jobs feed's parent-tool view already
		// shows. Idle arrivals (the auto-turn's processAttachments fires
		// the first batch's attachment events before the first turn_start)
		// are the exception: history already owns those rows — the snapshot
		// echo exists only for messages whose insert landed past
		// queryStartMsgIdx, which buildHistory truncates away.
		if event.Message == nil {
			return
		}
		if event.Agent == nil && !ss.queryActive {
			return
		}
		var text string
		if att := event.Message.Attachment; att != nil && att.Mode == types.ItemModePrompt && att.Prompt != "" {
			text = att.Prompt
			// Origin outranks mode: a fired cron prompt echoes as the reminder
			// ENVELOPE (the exact bytes the mid-turn persist path stores), not
			// the bare prompt — the client's row classifier sniffs content, so
			// the echo renders the same Reminder row live and on takeover.
			if att.Origin != nil && att.Origin.Kind == types.OriginCron {
				text = utils.BuildCronReminderEnvelope(att.Prompt)
			}
		} else {
			for _, cb := range event.Message.Content {
				if cb.Type == types.ContentTypeText {
					text += cb.Text
				}
			}
		}
		if text == "" {
			return
		}
		list := targetList(ss, event)
		if list == nil {
			return
		}
		*list = append(*list, streamBlock{
			Kind:      "user",
			Text:      text,
			StartedAt: event.Message.Timestamp.UnixMilli(),
		})

	case types.EventToolEnd:
		if event.ToolResult == nil {
			return
		}
		b := findBlock(ss.blocks, event.ToolResult.ToolUseID)
		if b == nil {
			return
		}
		if event.ToolResult.IsError {
			b.State = "error"
		} else {
			b.State = "done"
		}
		b.DisplayOutput = event.ToolResult.DisplayOutput
		if event.ToolResult.IsSearch {
			b.IsSearch = true
		}
		if event.ToolResult.IsRead {
			b.IsRead = true
		}
		if event.ToolResult.IsList {
			b.IsList = true
		}
		if event.ToolResult.IsLsp {
			b.IsLsp = true
		}
		if event.ToolResult.IsTask {
			b.IsTask = true
		}
		b.TimingNs = int64(event.ToolResult.Duration)
		// Agent tool: children were populated by sub-agent streaming events
		// during execution. Clear them on completion so snapshot/takeover
		// doesn't render stale sub-agent activity.
		b.Children = []streamBlock{}

	case types.EventToolOutputDelta:
		if event.ToolResult == nil {
			return
		}
		b := findBlock(ss.blocks, event.ToolResult.ToolUseID)
		if b == nil {
			return
		}
		b.DisplayOutput = event.ToolResult.DisplayOutput

	case types.EventThinkingStart:
		list := targetList(ss, event)
		if list == nil {
			return
		}
		*list = append(*list, streamBlock{
			Kind:      "thinking",
			Active:    true,
			StartedAt: time.Now().UnixMilli(),
		})

	case types.EventThinkingDelta:
		if event.Thinking == nil {
			return
		}
		list := targetList(ss, event)
		if list == nil {
			return
		}
		if n := len(*list); n > 0 && (*list)[n-1].Kind == "thinking" {
			(*list)[n-1].Text += event.Thinking.Text
		}

	case types.EventThinkingEnd:
		if event.Thinking == nil {
			return
		}
		list := targetList(ss, event)
		if list == nil {
			return
		}
		if n := len(*list); n > 0 && (*list)[n-1].Kind == "thinking" {
			(*list)[n-1].Active = false
			(*list)[n-1].DurationNs = int64(event.Thinking.Duration)
		}
	}
}

// onEngineEvent is the per-engine event handler, called by engineHubShim for
// each event on that engine's hub. All events from all engines are processed
// here. Stats always accumulate (atomic). streamState is updated for every
// engine in real-time (like TUI's background drain), and the streamState
// snapshot is embedded in the metadata frame by sendMetadata (under ssMu).
// State updates and the outbound-capture decision happen INSIDE the ssMu
// critical section while the frame push happens OUTSIDE it — a pusher parked
// on a full outbound queue therefore never holds ssMu, so the takeover
// handshake can always acquire the lock (hub.Dispatch is synchronous on the
// engine goroutine; parking under ssMu would stall the engine itself).
//
// Ask events from inactive engines are silently dropped: an Ask demands a UI
// prompt, and only the active engine's UI is visible.
func (c *WUIConnector) onEngineEvent(engineID string, event hub.Event) {
	if event.Type == types.EventAsk {
		if engineID != c.ActiveID() {
			return
		}
		c.handleAsk(event)
		return
	}

	c.slotsMu.RLock()
	slot := c.slots[engineID]
	c.slotsMu.RUnlock()
	if slot == nil {
		return
	}

	// Job lifecycle events feed the panel fast path and stop here: they are
	// never forwarded to browsers as generic event frames (wire compat —
	// browsers keep consuming only job_list/job_output).
	if isJobLifecycleEventType(event.Type) {
		if event.Job == nil {
			return
		}
		for _, p := range c.applyJobLifecycleEvent(slot, event) {
			c.sendWS([]byte(p))
		}
		return
	}

	// Background bash job output snapshots route to the jobs panel tail;
	// never forwarded as generic event frames (wire compat — browsers consume
	// only job_list/job_output for jobs). Agent-family deltas fall through to
	// the generic path: they address stream regions, not the bash tail.
	if event.Type == types.EventToolOutputDelta && event.Agent != nil && event.Agent.JobID != "" {
		if frames, routed := c.applyJobOutputDelta(slot, event); routed {
			for _, p := range frames {
				c.sendWS([]byte(p))
			}
			return
		}
	}

	// Track Task tool calls so tool_end can push task_list. Sub-agents share
	// the parent engine's task list (RunAgent passes e.taskList to CreateTools),
	// so we MUST track sub-agent Task calls too — otherwise panel updates only
	// arrive on reconnect. The Agent filter stays for query_end/stat resets
	// below, which are per-engine; task tracking is shared.
	if event.Type == types.EventToolStart &&
		event.ToolUse != nil &&
		event.ToolUse.Name == "Task" {
		slot.taskToolIDs[event.ToolUse.ID] = true
	}

	accumulateStats(&slot.queryStats, event)

	isQueryEnd := event.Type == types.EventQueryEnd && event.Agent == nil

	aborted := false
	rewound := false
	rewoundText := ""
	if isQueryEnd && event.Error != nil {
		if _, ok := errors.AsType[*engine.AbortError](event.Error); ok {
			aborted = true
			rewound, rewoundText = c.autoRewindOnAbortFor(slot.engine)
			slog.Info("wui:abort", "engine", engineID, "rewound", rewound, "rewound_text", rewoundText, "msgs", len(slot.engine.Messages()))
			// Engine emits the interrupt text via text_start/delta/end on
			// its own; the connector only needs to drive rewind here.
		}
	}

	// Pre-built envelope: Seq is stamped inside the ssMu critical section
	// below (taking the number and applying the effect must be atomic for the
	// client's page-absorption rule), the marshal runs after the unlock.
	frame := struct {
		Type  string              `json:"type"`
		Event queryEventWithAbort `json:"event"`
		Seq   uint64              `json:"seq,omitempty"`
	}{Type: "event", Event: queryEventWithAbort{QueryEvent: event, Aborted: aborted, Rewound: rewound, RewoundText: rewoundText}}

	slog.Debug("wui:event", "type", event.Type, "engine", engineID,
		"agentType", agentTypeLog(event.Agent), "parentID", parentIDLog(event.Agent))

	slot.ssMu.Lock()
	// Single delivery: events stamped with a background job id belong to the
	// jobs feed only. The launch card's name comes from the tool_use input at
	// tool_start/tool_run (updateStreamState), so no job-tagged event needs
	// to reach the chat stream or the snapshot.
	if event.Agent == nil || event.Agent.JobID == "" {
		// Construction always installs the "" region; the lazy init only
		// covers slots built directly by tests that dispatch events.
		if slot.streams == nil {
			slot.streams = make(map[string]*streamState)
		}
		root := slot.streams[""]
		if root == nil {
			root = &streamState{gen: int(wuiMonotonic.Add(1))}
			slot.streams[""] = root
		}
		updateStreamState(root, event)
	}
	// Job regions of the same stream, same ssMu section (unified lock
	// domain; the caller holds ssMu). Before the isQueryEnd reset so a
	// query's last blocks still land in any live job region.
	c.applyJobStreamEvent(slot, event)
	var q *outQueue
	if slot.active.Load() && c.activeWS.Load() != nil {
		// Capture decision MUST be under the lock: active flips false→true
		// under ssMu at every handshake. An event that read false pre-lock,
		// then waited behind sendMetadata, updates state AFTER the page
		// freeze — it must land in the live tail, not the inactive branch.
		q = c.outQ.Load()
		// Seq stamping shares this critical section: the number is taken in
		// the same atomic step as the effect's application above, so any page
		// frozen later carries every effect with a smaller seq.
		frame.Seq = wuiMonotonic.Add(1)
	}
	if isQueryEnd {
		// Only the "" region dies with the query; job regions outlive it.
		// The map is non-nil here: isQueryEnd implies event.Agent == nil,
		// which took the root-update branch above and lazy-initialized it.
		slot.streams[""] = &streamState{gen: int(wuiMonotonic.Add(1))}
		resetQueryStats(&slot.queryStats)
		slot.taskToolIDs = make(map[string]bool)
	}
	slot.ssMu.Unlock()
	if q != nil {
		// frame is plain value types; json.Marshal cannot fail here.
		payload, _ := json.Marshal(frame)
		q.push(wsMsg{data: payload}, c.done)
		if isQueryEnd && event.Error != nil && !aborted {
			c.sendWS(buildError(event.Error))
		}
		// Sub-agent Task tool_end must also push task_list (see ToolStart
		// comment); guarded by q != nil to match the active-branch-only
		// behavior. Plain sendWS loads the CURRENT queue: dropped with the
		// era or delivered after metadata are both correct — the metadata
		// rebuild covers task state.
		if event.Type == types.EventToolEnd && event.ToolResult != nil {
			if slot.taskToolIDs[event.ToolResult.ToolUseID] {
				if taskPayload := c.buildTaskList(slot); taskPayload != nil {
					c.sendWS(taskPayload)
				}
			}
		}
	}
}

// shouldAutoRewindFor checks whether autoRewindOnAbortFor would rewind, using
// the given engine (per-engine, not global).
func (c *WUIConnector) shouldAutoRewindFor(eng engineClient) bool {
	// TS parity: the auto-restore guard requires an empty command queue
	// (REPL.tsx getCommandQueueLength() === 0). When the user queued B while
	// A ran, aborting A keeps A as an interrupted turn and B runs next —
	// restoring A's prompt into the input while B starts answering would be
	// incoherent. Safe against the B-drain race only because hub.Dispatch
	// runs onEngineEvent synchronously inside emitEvent and the drain starts
	// in a deferred endQuery after runTurns returns — B is deterministically
	// still queued here. An async-dispatch refactor would need re-verification
	// (a drained B would NOT be caught by the synthetic check below: an
	// empty tail makes it vacuously true). Non-meta filter is deliberate —
	// meta prompts are system-generated, unlike TS's user-command queue.
	for _, item := range eng.PendingAttachments() {
		if item.Mode == types.ItemModePrompt && !item.IsMeta {
			return false
		}
	}
	msgs := eng.Messages()
	lastUserIdx := utils.LastSelectableUserMessageIndex(msgs)
	if lastUserIdx < 0 {
		return true
	}
	return utils.MessagesAfterAreOnlySynthetic(msgs, lastUserIdx)
}

// rewindStash captures the attachment blocks of the prompt removed by an
// auto-rewind abort. The rewind runs in onEngineEvent BEFORE the aborted
// query_end frame reaches the client, so by the time the client asks to
// re-stage its attachments the prompt is already gone from engine history —
// a walk over Messages() alone would find nothing (or an older prompt).
type rewindStash struct {
	engineID string
	blocks   []types.ContentBlock
}

// autoRewindOnAbortFor mirrors TUI's tryAutoRewind, operating on the given
// engine. Returns whether the rewind ran and the text of the rewound prompt
// (first text block, captured before the rewind drops it).
func (c *WUIConnector) autoRewindOnAbortFor(eng engineClient) (bool, string) {
	if !c.shouldAutoRewindFor(eng) {
		return false, ""
	}
	msgs := eng.Messages()
	lastUserIdx := utils.LastSelectableUserMessageIndex(msgs)
	if lastUserIdx < 0 {
		return false, ""
	}
	// Capture the prompt's text BEFORE the rewind drops it — the query_end
	// frame must name the rewound target so clients never guess it from the
	// boolean alone.
	rewoundText := utils.FirstTextBlockContent(msgs[lastUserIdx])
	// Stash the prompt's attachment blocks BEFORE the rewind drops them —
	// restore_attachments arrives after RewindTo, so this is the only copy.
	// A text-only rewind stores nil, which also retires any older stash.
	var attBlocks []types.ContentBlock
	for _, cb := range msgs[lastUserIdx].Content {
		if cb.Type == types.ContentTypeImage || cb.Type == types.ContentTypeDocument {
			attBlocks = append(attBlocks, cb)
		}
	}
	c.restoreMu.Lock()
	c.rewindStash = &rewindStash{engineID: eng.EngineID(), blocks: attBlocks}
	c.restoreMu.Unlock()
	if err := eng.RewindTo(lastUserIdx); err != nil {
		slog.Warn("wui: autoRewind failed", "idx", lastUserIdx, "error", err)
		return false, ""
	}
	return true, rewoundText
}

// inputHistoryEntry is the JSONL on-disk format for the shared input history,
// matching pkg/tui/history.go historyEntry.
type inputHistoryEntry struct {
	Display   string `json:"display"`
	Timestamp int64  `json:"timestamp"`
}

// inputHistoryPath returns the shared per-engine input history JSONL path,
// mirroring pkg/tui/app.go historyPathFor. Returns "" when projectDir or
// engineID is empty (connector has no engine bound).
func (c *WUIConnector) inputHistoryPath() string {
	eng := c.activeEngine()
	if eng == nil {
		return ""
	}
	return c.inputHistoryPathFor(eng)
}

// inputHistoryPathFor computes the history path for a specific engine.
func (c *WUIConnector) inputHistoryPathFor(eng engineClient) string {
	dir := eng.ProjectDir()
	id := eng.EngineID()
	if dir == "" || id == "" {
		return ""
	}
	return filepath.Join(dir, "history", id+".jsonl")
}

// loadInputHistory reads the shared per-engine input history JSONL and returns
// the display entries oldest-first, applying the same consecutive-duplicate
// skip, empty-display skip, malformed-line skip, and maxSize cap as
// pkg/tui/history.go load(). Returns nil (not an empty slice) when the file
// doesn't exist or yields no entries so the JSON field can be omitempty.
func (c *WUIConnector) loadInputHistory() []string {
	path := c.inputHistoryPath()
	return loadInputHistoryFromFile(path)
}

// loadInputHistoryFor reads input history for a specific engine (used by
// buildConnectStatusMessageForSlot during engine_switch, when the slot is not
// yet the active engine).
func (c *WUIConnector) loadInputHistoryFor(eng engineClient) []string {
	path := c.inputHistoryPathFor(eng)
	return loadInputHistoryFromFile(path)
}

// loadInputHistoryFromFile reads the shared per-engine input history JSONL
// from path and returns the display entries oldest-first, applying the same
// consecutive-duplicate skip, empty-display skip, malformed-line skip, and
// maxSize cap as pkg/tui/history.go load(). Returns nil (not an empty slice)
// when the file doesn't exist or yields no entries so the JSON field can be
// omitempty.
func loadInputHistoryFromFile(path string) []string {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil // file doesn't exist yet — that's fine
	}
	defer f.Close()
	const maxSize = 1000
	var items []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var entry inputHistoryEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue // skip malformed lines
		}
		if entry.Display == "" {
			continue
		}
		if len(items) > 0 && items[len(items)-1] == entry.Display {
			continue // skip consecutive duplicates
		}
		items = append(items, entry.Display)
	}
	if len(items) > maxSize {
		items = items[len(items)-maxSize:]
	}
	return items
}

// appendInputHistory appends a single entry to the shared per-engine input
// history JSONL, mirroring pkg/tui/history.go save(). The file is purely
// append-only; consecutive-duplicate skip and cap happen on read. Errors are
// swallowed — history is best-effort and never blocks the query path.
func (c *WUIConnector) appendInputHistory(cmd string) {
	path := c.inputHistoryPath()
	if path == "" {
		return
	}
	entry := inputHistoryEntry{
		Display:   cmd,
		Timestamp: time.Now().UnixMilli(),
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.Write(line); err != nil {
		return
	}
	if _, err := f.Write([]byte("\n")); err != nil {
		return
	}
}

// handleAsk stores the AskEvent under a fresh id, builds the askOutbound
// struct (NOT marshalling *types.AskEvent directly — its fields have no json
// tags), and writes it to the active WS via sendWS.
func (c *WUIConnector) handleAsk(event hub.Event) {
	if event.Ask == nil {
		return
	}
	id := strconv.FormatInt(c.askCounter.Add(1), 10)
	c.pendingMu.Lock()
	c.pendingAsks[id] = event.Ask
	c.pendingMu.Unlock()

	kind := "permission"
	if event.Ask.Kind == types.AskInput {
		kind = "input"
	}
	out := askOutbound{
		Type:       "ask",
		ID:         id,
		Kind:       kind,
		ToolName:   event.Ask.ToolName,
		Input:      event.Ask.Input,
		Message:    event.Ask.Message,
		RuleDetail: event.Ask.RuleDetail,
		Prompt:     event.Ask.Prompt,
		Masked:     event.Ask.Masked,
		AgentType:  event.Ask.AgentType,
	}
	if kind == "input" && !event.Ask.Deadline.IsZero() {
		out.DeadlineUnix = event.Ask.Deadline.Unix()
	}
	payload, err := json.Marshal(out)
	if err != nil {
		slog.Warn("wui: marshal ask failed", "id", id, "error", err)
		return
	}
	c.sendWS(payload)
}

// buildHistory returns a JSON "history" message containing a PAGINATED
// slice of the engine's conversation, or nil if there are no messages at all.
//
// cursor is an opaque token encoding how many messages from the END have
// already been delivered in prior pages ("0"/"" → deliver the most recent
// page). limit defaults to 30 when <= 0. The payload carries nextCursor and
// hasMore so the frontend can request further pages via history_request.
//
// The full history is still computed (needed to resolve tool_result
// cross-references); only the serialized payload shrinks. Tool summaries and
// outputs are rendered via the tool's own Description/RenderResult — the same
// path as TUI's engineMessagesToViews — so history looks identical to streaming.
func hasTextContent(m types.Message) bool {
	for _, b := range m.Content {
		if b.Type == types.ContentTypeText {
			return true
		}
	}
	return false
}

// preCompactMessages pages SQLite messages that live before the last compact
// boundary of sessionID. delivered is TAIL-RELATIVE: 0 returns the limit
// messages immediately preceding the LAST boundary (boundary-adjacent); each
// subsequent request advances delivered by the previous page length. The
// returned slice is ASC (chronological) so the client's prepend logic is
// unchanged.
//
// Cross-epoch: rows strictly before the LAST boundary include intermediate
// compact_boundary markers (one per prior compact). Those markers are kept
// (Subtype=="compact_boundary") and returned in-line; other system subtypes
// (informational, transient, error_notification, etc.) and attachments are
// dropped.
//
// Returns (page, totalFiltered, hasBoundary). When limit==0 the function does
// NOT load messages — it only probes whether a boundary exists
// ((nil, 0, true) when one does). When no boundary exists the result is
// (nil, 0, false). When delivered >= total the result is (nil, total, true)
// so the client sees a final empty page with hasMore=false.
//
// The total counts ONLY filtered messages so tail offsets stay stable across
// conversation growth (pre-compact slice is immutable post-compact).
func preCompactMessages(store *short.Store, sessionID string, delivered, limit int) ([]*short.TranscriptMessage, int, bool) {
	_, boundarySeq, err := store.GetLastBoundary(sessionID)
	if err != nil || boundarySeq == 0 {
		return nil, 0, false
	}
	if limit == 0 {
		return nil, 0, true
	}
	pre, err := store.LoadMessagesBeforeSeq(sessionID, boundarySeq)
	if err != nil {
		return nil, 0, false
	}
	filtered := make([]*short.TranscriptMessage, 0, len(pre))
	for _, m := range pre {
		if m.Type == string(types.RoleSystem) && m.Subtype != "compact_boundary" {
			continue
		}
		if m.Type == "attachment" {
			continue
		}
		if m.Subtype != "compact_boundary" && hasFilteredFlag(m) {
			continue
		}
		filtered = append(filtered, m)
	}
	if delivered >= len(filtered) {
		return nil, len(filtered), true
	}
	end := len(filtered) - delivered
	start := max(end-limit, 0)
	return filtered[start:end], len(filtered), true
}

// hasFilteredFlag decodes the message's metadata JSON and reports whether
// FlagMeta or FlagCompactSummary is set. Used to drop compact summaries and
// meta-tagged rows. Boundary markers are excluded by the caller (subtype check).
func hasFilteredFlag(m *short.TranscriptMessage) bool {
	if m.Metadata == "" {
		return false
	}
	var meta struct {
		Flags types.MessageFlag `json:"flags,omitempty"`
	}
	if err := json.Unmarshal([]byte(m.Metadata), &meta); err != nil {
		return false
	}
	return meta.Flags&(types.FlagMeta|types.FlagCompactSummary) != 0
}

// buildHistoryChatMsg converts a single types.Message into the wire-shape
// historyChatMsg. It runs the same per-block loop as TUI's
// engineMessagesToViews so pre-compact and post-compact messages render
// identically. toolResults maps tool_use_id → result block for cross-reference.
//
// Defined as a method on *WUIConnector so it can access c.thumbs for
// memoizing resized image thumbnails.
func (c *WUIConnector) buildHistoryChatMsg(m types.Message, tools map[string]tool.Tool, toolResults map[string]types.ContentBlock, richResults map[string]any) historyChatMsg {
	hm := historyChatMsg{
		ID:        m.ID,
		Role:      string(m.Role),
		StartedAt: m.Timestamp.UnixMilli(),
		Status:    "done",
	}
	// Legacy store rows only (pre-envelope-persistence): a drained cron fire
	// persisted as an attachment carries the bare prompt; the client's row
	// classifier sniffs content, so the text is re-wrapped into the envelope
	// the live echo sends — wui live == wui replay for the same message list.
	// Current fires persist the envelope already and pass through verbatim.
	cronFire := m.Attachment != nil && m.Attachment.Origin != nil &&
		m.Attachment.Origin.Kind == types.OriginCron
	for _, cb := range m.Content {
		switch cb.Type {
		case types.ContentTypeText:
			// Flagged API-error messages render as an error box on replay,
			// matching the live query_end path. The flag round-trips through
			// the store's metadata JSON, so restart styling needs no
			// content sniffing.
			if m.HasFlag(types.FlagAPIError) {
				hm.Error += cb.Text
				continue
			}
			// Empty/whitespace-only prompts stay unwrapped: the block loop
			// below drops them, and a wrapped-but-blockless envelope would
			// strand hm.Text as an unsniffable raw bubble on the client.
			if cronFire && strings.TrimSpace(cb.Text) != "" {
				cb.Text = utils.BuildCronReminderEnvelope(cb.Text)
			}
			hm.Text += cb.Text
			// Match TUI's engineMessagesToViews: skip whitespace-only text
			// blocks in the ordered array so they don't consume an
			// eventIndex slot in the frontend. Legacy hm.Text concatenates
			// all text including whitespace (unchanged behavior).
			if strings.TrimSpace(cb.Text) != "" {
				hm.Blocks = append(hm.Blocks, historyBlock{Kind: "text", Text: cb.Text})
			}
		case types.ContentTypeImage:
			dataURL, ok := c.historyImageDataURL(cb)
			if !ok {
				// Degrade: never silently drop the attachment. Emit a
				// placeholder text block so the user sees the image existed
				// but the bytes are gone (file deleted, cache miss, etc.).
				placeholder := "[image]"
				if cb.Source != nil && cb.Source.Path != "" {
					placeholder = "[image: " + filepath.Base(cb.Source.Path) + "]"
				}
				hm.Text += placeholder
				hm.Blocks = append(hm.Blocks, historyBlock{Kind: "text", Text: placeholder})
				continue
			}
			hm.Blocks = append(hm.Blocks, historyBlock{Kind: "image", Src: dataURL})
		case types.ContentTypeDocument:
			// Reference metadata only, like the image block above: the parsed
			// markdown is re-derived at LLM-request time and never rendered in
			// chat history.
			hm.Blocks = append(hm.Blocks, historyBlock{
				Kind: "document",
				Name: cb.Name,
				Mime: cb.Mime,
				Size: cb.Size,
			})
		case types.ContentTypeThinking:
			if strings.TrimSpace(cb.Thinking) != "" {
				thinkingEntry := historyThinkingEntry{
					Text:       cb.Thinking,
					DurationNs: cb.ThinkingDurationNs,
				}
				hm.Thinking = append(hm.Thinking, thinkingEntry)
				hm.Blocks = append(hm.Blocks, historyBlock{Kind: "thinking", Thinking: &thinkingEntry})
			}
		case types.ContentTypeToolUse:
			entry := historyToolEntry{
				ID:      cb.ID,
				Name:    historyAgentToolName(cb.Name, cb.Input),
				Summary: computeToolSummary(cb.Name, cb.Input, tools),
				Brief:   agentBriefFromInput(cb.Name, cb.Input),
			}
			// Compute search/read/list classification from tool definition.
			if t, ok := tools[cb.Name]; ok {
				if ts, ok := t.(tool.ToolWithSearchOrRead); ok {
					srk := ts.IsSearchOrRead(cb.Input)
					entry.IsSearch = srk.IsSearch
					entry.IsRead = srk.IsRead
					entry.IsList = srk.IsList
					entry.IsLsp = srk.IsLsp
					entry.IsTask = srk.IsTask
				}
			}
			if result, ok := toolResults[cb.ID]; ok {
				entry.IsError = result.IsError
				// Rich-data slot first: wire-plaintext tools (Edit/Write/MCP)
				// persist an LLM-facing summary as content; the rich view for
				// replay comes from ToolResultData. The tool must still be
				// resolvable — an MCP server that has disconnected would leave
				// the rich JSON undecodable, and raw-JSON beats the readable
				// wire text. Legacy sessions without the slot fall back to
				// decoding the wire content.
				_, hasTool := tools[cb.Name]
				if data, hasRich := richResults[cb.ID]; hasRich && hasTool {
					if raw := tool.WrapRichToolResult(data); raw != nil {
						entry.DisplayOutput = renderToolOutput(cb.Name, raw, tools)
					} else {
						entry.DisplayOutput = renderToolOutput(cb.Name, result.Content, tools)
					}
				} else {
					entry.DisplayOutput = renderToolOutput(cb.Name, result.Content, tools)
				}
				entry.DurationNs = result.ToolDurationNs
			} else {
				entry.IsRunning = true
			}
			hm.Tools = append(hm.Tools, entry)
			hm.Blocks = append(hm.Blocks, historyBlock{Kind: "tool", Tool: &entry})
		}
	}
	if m.Usage != nil {
		hm.Usage = historyUsage{
			InputTokens:   m.Usage.InputTokens,
			OutputTokens:  m.Usage.OutputTokens,
			CacheRead:     m.Usage.CacheReadInputTokens,
			CacheCreation: m.Usage.CacheCreationInputTokens,
		}
	}
	return hm
}

// historyImageDataURL converts an image ContentBlock into a data: URL for
// history replay. Both source types are decoded to raw bytes and resized to
// 512px long edge (JPEG q80); the result is cached on c.thumbs. File sources
// key by path+mtime; base64 sources key by a sha256 prefix of the source
// string (avoiding 100KB+ map keys). Returns (dataURL, false) on any
// decode/resize failure so the caller can emit a placeholder block.
func (c *WUIConnector) historyImageDataURL(cb types.ContentBlock) (string, bool) {
	if cb.Source == nil {
		return "", false
	}
	var (
		raw      []byte
		cacheKey string
	)
	switch cb.Source.Type {
	case "file":
		key := cb.Source.Path
		if fi, err := os.Stat(cb.Source.Path); err == nil {
			key = cb.Source.Path + "|" + fi.ModTime().String()
			if v, ok := c.thumbs.get(key); ok {
				return v, true
			}
		}
		data, err := os.ReadFile(cb.Source.Path)
		if err != nil {
			return "", false
		}
		raw = data
		cacheKey = key
	case "base64":
		// Hash the encoded string (not the decoded bytes) so identical
		// source strings hit the cache without paying for a second decode.
		sum := sha256.Sum256([]byte(cb.Source.Data))
		key := "b64:" + hex.EncodeToString(sum[:8])
		if v, ok := c.thumbs.get(key); ok {
			return v, true
		}
		data, err := base64.StdEncoding.DecodeString(cb.Source.Data)
		if err != nil {
			return "", false
		}
		raw = data
		cacheKey = key
	default:
		return "", false
	}
	thumb, mt, err := utils.ResizeForThumbnail(raw, 512)
	if err != nil {
		return "", false
	}
	dataURL := "data:" + mt + ";base64," + base64.StdEncoding.EncodeToString(thumb)
	c.thumbs.put(cacheKey, dataURL)
	return dataURL, true
}

// isCompactBoundaryMarker checks whether a FlagCompactSummary message is a
// compact_boundary marker (as opposed to the human-readable summary). The
// boundary marker's content is a JSON string containing "subtype":"compact_boundary".
func isCompactBoundaryMarker(m types.Message) bool {
	for _, cb := range m.Content {
		if cb.Type == types.ContentTypeText && strings.Contains(cb.Text, `"compact_boundary"`) {
			return true
		}
	}
	return false
}

// viewRev formats the committed-view revision "count:lastID" over an already
// truncated message view.
func viewRev(msgs []types.Message) string {
	if len(msgs) == 0 {
		return "0:"
	}
	return strconv.Itoa(len(msgs)) + ":" + msgs[len(msgs)-1].ID
}

// sessionRev computes the committed-view revision for cache short-circuiting:
// identical strings mean an identical committed view, so a page0 built for one
// is valid for the other. Busy engines truncate at the query boundary so
// in-flight streaming never churns the rev while it runs.
func sessionRev(eng engineClient) string {
	msgs := eng.Messages()
	if idx := eng.QueryStartMsgIdx(); idx >= 0 && idx < len(msgs) {
		msgs = msgs[:idx+1]
	}
	return viewRev(msgs)
}

// histUnit is one pagination unit of the merged view: a committed message
// (rawIdx into the truncated message view) or a compact_boundary marker.
type histUnit struct {
	rawIdx int
	marker bool
}

// Frozen-window shape limits. freezeTailChildren (K) caps each node's kept
// children so one expand click backfills a screen's worth; freezeNodeBudget
// (N) caps the total marshaled child nodes per frozen window (headers
// included) so the serialized page stays bounded no matter how many marathon
// blocks sit in the window. subtreeDefaultLimit is the subtree-page fetch
// size the client asks for.
const (
	freezeTailChildren  = 30
	freezeNodeBudget    = 200
	subtreeDefaultLimit = 30
)

// freezeChildren walks kids tail-first through two gates — the per-node tail
// cap K and the shared node budget — stopping at the first kid that fails
// either; that kid and everything older is dropped. Kept kids are value
// copies whose own Children are recursively frozen, so the result never
// aliases the live tree. kept is always a contiguous tail of kids: the
// subtree anchor math (E = hidden head length) depends on it. Budget is
// charged one per kept node (header included), depth ≥ 1 only.
func freezeChildren(kids []streamBlock, budget *int, gen int) (kept []streamBlock, dropped int) {
	kept = make([]streamBlock, 0, min(len(kids), freezeTailChildren))
	for i := len(kids) - 1; i >= 0; i-- {
		if len(kept) >= freezeTailChildren || *budget <= 0 {
			dropped = i + 1
			break
		}
		*budget--
		kid := kids[i]
		if len(kid.Children) > 0 {
			sub, _ := freezeChildren(kid.Children, budget, gen)
			kid.Children = sub
			if hidden := len(kids[i].Children) - len(sub); hidden > 0 {
				kid.Truncated = hidden
				kid.TruncatedCursor = fmt.Sprintf("s:%d:%d", hidden, gen)
			}
		}
		kept = append(kept, kid)
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	return kept, dropped
}

// freezeWindow produces the frozen copy of one history-page stream window:
// every top-level block is value-copied (top headers are never dropped — the
// phase-1 anchor window math counts them) and each block's children go
// through freezeChildren against one fresh budget. The source tree is never
// modified; blocks without children keep their existing wire shape
// (nil stays null, empty stays []).
func freezeWindow(blocks []streamBlock, gen int) []streamBlock {
	budget := freezeNodeBudget
	out := make([]streamBlock, len(blocks))
	for i := len(blocks) - 1; i >= 0; i-- {
		out[i] = blocks[i]
		if len(blocks[i].Children) > 0 {
			kept, _ := freezeChildren(blocks[i].Children, &budget, gen)
			out[i].Children = kept
			if hidden := len(blocks[i].Children) - len(kept); hidden > 0 {
				out[i].Truncated = hidden
				out[i].TruncatedCursor = fmt.Sprintf("s:%d:%d", hidden, gen)
			}
		}
	}
	return out
}

// queryWindowLive reports whether the root stream region is inside a live
// query. QueryStartMsgIdx only clears in the deferred endQuery after runTurns
// returns, while the root region is replaced on the root query_end inside the
// same ssMu section that stamps its seq — so the region flag is what closes
// the drain window for a page or metadata frame minted in between.
// The caller must hold slot.ssMu (both callers do).
func queryWindowLive(slot *engineSlot) bool {
	r := slot.streams[""]
	return r != nil && r.queryActive
}

// buildHistory serves one page of the merged committed+stream view. The
// IsBusy exclusion: when the engine is streaming, the assistant's streaming
// response (after the last user text message) is omitted so the page's
// stream window + live events provide that data instead (zero overlap). The
// user's query message itself is included in history.
//
// cursor namespaces: "" (tail page), "a:C:S:G" (anchor into the merged
// committed+stream view), and "precompact:D" which hands off to
// buildPreCompactHistory reading SQLite rows strictly before the last
// compact boundary.
func (c *WUIConnector) buildHistory(slot *engineSlot, cursor string, limit int, nonce ...uint64) []byte {
	if slot == nil {
		return nil
	}
	if strings.HasPrefix(cursor, "precompact:") {
		return c.buildPreCompactHistory(slot, cursor, limit, nonce...)
	}
	msgs := slot.engine.Messages()

	// Query in progress: exclude messages[idx+1:] (in-flight assistant
	// streaming covered by the frozen stream window + live events). The user
	// query at messages[idx] MUST be included — the stream window only
	// carries assistant streaming blocks, not the user's input. Without this,
	// the current query vanishes from history (and on reconnect).
	if idx := slot.engine.QueryStartMsgIdx(); idx >= 0 && idx < len(msgs) {
		msgs = msgs[:idx+1]
	}

	// Classification scan: every message becomes a unit, a boundary marker,
	// or is skipped — mirroring the old render-loop filters exactly.
	units := make([]histUnit, 0, len(msgs))
	for i, m := range msgs {
		if m.Role == types.RoleSystem && !isCompactBoundaryMarker(m) {
			continue
		}
		if m.HasFlag(types.FlagMeta) {
			continue
		}
		if m.HasFlag(types.FlagCompactSummary) {
			// FlagCompactSummary covers both compact_boundary markers and
			// the human-readable compact summary message. Only the boundary
			// marker becomes a divider; the summary is skipped (its content
			// is a system instruction for the LLM, not user-visible).
			if isCompactBoundaryMarker(m) {
				units = append(units, histUnit{rawIdx: i, marker: true})
			}
			continue
		}
		units = append(units, histUnit{rawIdx: i})
	}

	root := slot.streams[""]
	sNow, gen := 0, 0
	if root != nil {
		sNow, gen = len(root.blocks), root.gen
	}
	cNow := len(units)

	if limit <= 0 {
		limit = 30
	}

	// Cursor resolution. The anchor "a:C:S:G" names the exclusive end of the
	// next window in the merged view. Anything unresolvable yields the
	// terminal empty page.
	cFront, sFront := cNow, sNow
	terminal := false
	switch cursor {
	case "":
		// Tail page: front is the live edge of both regions.
	default:
		if anchor, ok := strings.CutPrefix(cursor, "a:"); ok {
			parts := strings.Split(anchor, ":")
			var c, s, g int
			bad := len(parts) != 3
			if !bad {
				var e1, e2, e3 error
				c, e1 = strconv.Atoi(parts[0])
				s, e2 = strconv.Atoi(parts[1])
				g, e3 = strconv.Atoi(parts[2])
				bad = e1 != nil || e2 != nil || e3 != nil
			}
			if bad {
				slog.Warn("wui: malformed anchor cursor, returning empty page", "cursor", cursor)
				terminal = true
			} else {
				if g != gen && s > 0 {
					// Generation died (query_end reset / slot rebuild): the
					// anchored stream blocks were absorbed into history or
					// cleared, so the correct continuation is committed-only.
					s = 0
				}
				if c > cNow || s > sNow || c < 0 || s < 0 {
					terminal = true
				} else {
					cFront, sFront = c, s
				}
			}
		} else {
			// Neither anchor nor tail "" (numeric shapes included — the
			// legacy alias is gone): no client legitimately produces this
			// shape, so stop paging loudly.
			slog.Warn("wui: malformed cursor, returning empty page", "cursor", cursor)
			terminal = true
		}
	}

	page := []historyChatMsg{}
	var streamWindow []streamBlock
	hasMore := false
	nextCursor := ""
	if !terminal {
		// Window: the ≤limit contiguous units ending at (cFront, sFront).
		streamTake := min(limit, sFront)
		committedTake := min(limit-streamTake, cFront)
		if committedTake > 0 {
			// A tool_use inside the window must pair with its result row even
			// when the result sits past the window edge (same-turn results
			// trail the assistant row), so scan from the window's first raw
			// message to the end of the truncated view.
			tools := slot.engine.Tools()
			toolResults := make(map[string]types.ContentBlock)
			richResults := make(map[string]any)
			for _, m := range msgs[units[cFront-committedTake].rawIdx:] {
				for _, cb := range m.Content {
					if cb.Type == types.ContentTypeToolResult && cb.ToolUseID != "" {
						toolResults[cb.ToolUseID] = cb
					}
				}
				maps.Copy(richResults, m.ToolResultData)
			}
			page = make([]historyChatMsg, 0, committedTake)
			for _, u := range units[cFront-committedTake : cFront] {
				if u.marker {
					m := msgs[u.rawIdx]
					page = append(page, historyChatMsg{
						ID:              m.ID,
						Role:            "system",
						CompactBoundary: true,
						StartedAt:       m.Timestamp.UnixMilli(),
					})
					continue
				}
				page = append(page, c.buildHistoryChatMsg(msgs[u.rawIdx], tools, toolResults, richResults))
			}
		}
		if streamTake > 0 {
			streamWindow = freezeWindow(root.blocks[sFront-streamTake:sFront], gen)
		}
		hasMore = cFront-committedTake > 0 || sFront-streamTake > 0
		if hasMore {
			nextCursor = fmt.Sprintf("a:%d:%d:%d", cFront-committedTake, sFront-streamTake, gen)
		} else if _, _, hasBoundary := slot.engine.PreCompactMessages(0, 0); hasBoundary {
			// In-memory top reached AND a compact boundary exists: extend
			// pagination into the SQLite pre-compact region. The limit=0
			// probe avoids loading messages — preCompactMessages returns
			// hasBoundary without touching the DB rows.
			hasMore = true
			nextCursor = "precompact:0"
		}
	}

	n := uint64(0)
	if len(nonce) > 0 {
		n = nonce[0]
	}
	payload, _ := json.Marshal(struct {
		Type       string           `json:"type"`
		Messages   []historyChatMsg `json:"messages"`
		Stream     []streamBlock    `json:"stream,omitempty"`
		NextCursor string           `json:"nextCursor"`
		HasMore    bool             `json:"hasMore"`
		Rev        string           `json:"rev"`
		Busy       bool             `json:"busy,omitempty"`
		Seq        uint64           `json:"seq,omitempty"`
		Nonce      uint64           `json:"nonce,omitempty"`
	}{Type: "history", Messages: page, Stream: streamWindow, NextCursor: nextCursor, HasMore: hasMore,
		Rev: viewRev(msgs), Busy: slot.engine.QueryStartMsgIdx() >= 0 && queryWindowLive(slot),
		Seq: wuiMonotonic.Add(1), Nonce: n})
	return payload
}

// buildPreCompactHistory serves the SQLite-side pre-compact page. Parses the
// delivered offset from cursor "precompact:D" (malformed → 0), pages through
// preCompactMessages, runs each non-marker message through buildHistoryChatMsg,
// and emits in-page compact_boundary markers as synthetic
// historyChatMsg{role:"system", compactBoundary:true}.
func (c *WUIConnector) buildPreCompactHistory(slot *engineSlot, cursor string, limit int, nonce ...uint64) []byte {
	if slot == nil {
		return nil
	}
	if limit <= 0 {
		limit = 30
	}
	n := uint64(0)
	if len(nonce) > 0 {
		n = nonce[0]
	}
	delivered := 0
	if rest, ok := strings.CutPrefix(cursor, "precompact:"); ok {
		if n, err := strconv.Atoi(rest); err == nil && n > 0 {
			delivered = n
		} else if err != nil {
			slog.Warn("wui: malformed precompact cursor, treating as 0", "cursor", cursor)
		}
	}

	page, total, hasBoundary := slot.engine.PreCompactMessages(delivered, limit)
	if !hasBoundary {
		// Defensive: cursor pointed at pre-compact but the boundary vanished
		// between requests (e.g. session switch). Return an empty page with
		// hasMore=false so the client stops paging.
		payload, _ := json.Marshal(struct {
			Type       string           `json:"type"`
			Messages   []historyChatMsg `json:"messages"`
			NextCursor string           `json:"nextCursor"`
			HasMore    bool             `json:"hasMore"`
			Seq        uint64           `json:"seq,omitempty"`
			Nonce      uint64           `json:"nonce,omitempty"`
		}{Type: "history", Messages: []historyChatMsg{}, NextCursor: "", HasMore: false,
			Seq: wuiMonotonic.Add(1), Nonce: n})
		return payload
	}

	tools := slot.engine.Tools()
	// Pre-compact messages never see in-flight tool_results (they are
	// immutable, persisted with their results). Re-scan blocks to populate the
	// toolResults map so renderToolOutput can resolve them by tool_use_id.
	toolResults := make(map[string]types.ContentBlock)
	richResults := make(map[string]any)
	for _, m := range page {
		for _, cb := range short.ParseContentBlocks(m.Content) {
			if cb.Type == types.ContentTypeToolResult && cb.ToolUseID != "" {
				toolResults[cb.ToolUseID] = cb
			}
		}
		maps.Copy(richResults, short.StoreMessageToEngine(m).ToolResultData)
	}

	out := make([]historyChatMsg, 0, len(page))
	for _, tm := range page {
		if tm.Type == string(types.RoleSystem) && tm.Subtype == "compact_boundary" {
			out = append(out, historyChatMsg{
				ID:              tm.UUID,
				Role:            string(types.RoleSystem),
				StartedAt:       tm.CreatedAt.UnixMilli(),
				Status:          "done",
				CompactBoundary: true,
			})
			continue
		}
		em := short.StoreMessageToEngine(tm)
		out = append(out, c.buildHistoryChatMsg(em, tools, toolResults, richResults))
	}

	end := delivered + len(out)
	hasMore := end < total
	nextCursor := ""
	if hasMore {
		nextCursor = "precompact:" + strconv.Itoa(end)
	}

	payload, _ := json.Marshal(struct {
		Type       string           `json:"type"`
		Messages   []historyChatMsg `json:"messages"`
		NextCursor string           `json:"nextCursor"`
		HasMore    bool             `json:"hasMore"`
		Seq        uint64           `json:"seq,omitempty"`
		Nonce      uint64           `json:"nonce,omitempty"`
	}{Type: "history", Messages: out, NextCursor: nextCursor, HasMore: hasMore,
		Seq: wuiMonotonic.Add(1), Nonce: n})
	return payload
}

// serveHistoryPage answers one history_request: it freezes the active slot's
// merged view (committed + in-flight) and pushes the page frame inside a
// single ssMu critical section. Freeze, seq stamp, and push sharing the
// section is what makes the page wire-order-independent: any event that
// numbered below the page's seq has its effect in the page, any event after
// numbers above it, regardless of which frame the queue emits first.
func (c *WUIConnector) serveHistoryPage(cursor string, limit int, nonce uint64) {
	slot := c.activeSlot()
	if slot == nil {
		return
	}
	slot.ssMu.Lock()
	if payload := c.buildHistory(slot, cursor, limit, nonce); payload != nil {
		c.sendWS(payload)
	}
	slot.ssMu.Unlock()
}

// serveSubtreePage answers one subtree_request: it freezes the requested
// block's older children page inside the same single ssMu critical section
// discipline as serveHistoryPage (freeze + seq stamp + push atomic), so the
// page content is by construction older than every live increment numbered
// above its seq.
func (c *WUIConnector) serveSubtreePage(blockID, anchor string, limit int, nonce uint64) {
	slot := c.activeSlot()
	if slot == nil {
		return
	}
	slot.ssMu.Lock()
	if payload := c.buildSubtreePage(slot, blockID, anchor, limit, nonce); payload != nil {
		c.sendWS(payload)
	}
	slot.ssMu.Unlock()
}

// buildSubtreePage serves the hidden-head page of one frozen-truncated tool
// block, anchored by "s:E:G" (E = hidden head length at freeze time, G = the
// region generation the cursor was minted in). Only the root region is
// served — job regions serialize their blocks whole and have no subtree
// paging. Any unresolvable input yields a stale frame (echoing blockID and
// nonce so the client can drop its pending entry and button) instead of an
// error: stale is a normal outcome of racing tool_end / query_end.
func (c *WUIConnector) buildSubtreePage(slot *engineSlot, blockID, anchor string, limit int, nonce uint64) []byte {
	if slot == nil {
		return nil
	}
	subtreeFrame := func(kids []streamBlock, nextAnchor string, hasMore bool, remaining int, isStale bool) []byte {
		payload, _ := json.Marshal(struct {
			Type       string        `json:"type"`
			BlockID    string        `json:"blockID"`
			Children   []streamBlock `json:"children,omitempty"`
			NextAnchor string        `json:"nextAnchor"`
			HasMore    bool          `json:"hasMore"`
			Remaining  int           `json:"remaining"`
			Stale      bool          `json:"stale,omitempty"`
			Seq        uint64        `json:"seq,omitempty"`
			Nonce      uint64        `json:"nonce,omitempty"`
		}{Type: "subtree_page", BlockID: blockID, Children: kids, NextAnchor: nextAnchor,
			HasMore: hasMore, Remaining: remaining, Stale: isStale, Seq: wuiMonotonic.Add(1), Nonce: nonce})
		return payload
	}
	stale := func() []byte { return subtreeFrame(nil, "", false, 0, true) }

	root := slot.streams[""]
	if root == nil {
		return stale()
	}

	// Anchor "s:E:G": E = hidden head length, G = region generation.
	e, g := -1, -1
	if rest, ok := strings.CutPrefix(anchor, "s:"); ok {
		parts := strings.Split(rest, ":")
		if len(parts) == 2 {
			var e1, e2 error
			e, e1 = strconv.Atoi(parts[0])
			g, e2 = strconv.Atoi(parts[1])
			if e1 != nil || e2 != nil || e < 0 || g < 0 {
				e, g = -1, -1
			}
		}
	}
	if e < 0 {
		slog.Warn("wui: malformed subtree anchor, returning stale page", "anchor", anchor)
		return stale()
	}
	if g != root.gen {
		return stale()
	}
	b := findBlock(root.blocks, blockID)
	if b == nil {
		return stale()
	}
	if e > len(b.Children) {
		return stale()
	}

	if limit <= 0 {
		limit = subtreeDefaultLimit
	}
	take := min(limit, e)
	start := e - take
	budget := freezeNodeBudget
	kids, dropped := freezeChildren(b.Children[start:e], &budget, root.gen)

	// Budget-exhausted drops fold into the next page's cursor: nextStart is
	// the new hidden-head length, strictly below E (every request gets a
	// fresh budget, and with take ≥ 1 the youngest kid always survives, so
	// repeated clicks converge to nextStart=0 in finitely many steps).
	nextStart := start + dropped
	hasMore := nextStart > 0
	nextAnchor := ""
	if hasMore {
		nextAnchor = fmt.Sprintf("s:%d:%d", nextStart, root.gen)
	}
	return subtreeFrame(kids, nextAnchor, hasMore, nextStart, false)
}

// formatToolDisplayName mirrors TUI's logic for MCP tool names.
func formatToolDisplayName(name string) string {
	if !strings.HasPrefix(name, "mcp__") {
		return name
	}
	parts := strings.SplitN(name, "__", 3)
	if len(parts) < 3 {
		return name
	}
	return parts[1] + " - " + parts[2] + " (MCP)"
}

// agentTypeFromInput returns the sub-agent type an Agent tool_use names, or
// "" for other tools, undecodable input, and the runtime "fork" pseudo-type.
// It is the one source for the "Agent <type>" display name in every path:
// live tool_start/tool_run (updateStreamState) and history replay alike.
func agentTypeFromInput(name string, input json.RawMessage) string {
	if name != "Agent" {
		return ""
	}
	var parsed types.AgentInput
	if err := json.Unmarshal(input, &parsed); err != nil {
		return ""
	}
	if parsed.SubagentType == "" || parsed.SubagentType == "fork" {
		return ""
	}
	return parsed.SubagentType
}

// liveAgentToolName is historyAgentToolName without the MCP reformatting:
// the live stream has always carried raw tool names and the browser formats
// them itself.
func liveAgentToolName(name string, input json.RawMessage) string {
	if t := agentTypeFromInput(name, input); t != "" {
		return name + " " + t
	}
	return name
}

// historyAgentToolName returns the display name for a history tool_use block:
// the MCP-formatted tool name plus the sub-agent type for Agent tools,
// recovered from the persisted input since no tool-start event is replayed.
func historyAgentToolName(name string, input json.RawMessage) string {
	display := formatToolDisplayName(name)
	if t := agentTypeFromInput(name, input); t != "" {
		return display + " " + t
	}
	return display
}

// agentBriefMaxRunes caps the brief stored in stream snapshots and history:
// metadata frames resend the snapshot on every takeover, so a pathological
// multi-megabyte prompt must not ride along. LLM context keeps the full text.
const agentBriefMaxRunes = 16384

// agentBriefFromInput extracts the orchestrator's prompt from an Agent tool
// call input for the wui brief box. Non-Agent names and undecodable input
// return "" — the box simply doesn't render.
func agentBriefFromInput(name string, input json.RawMessage) string {
	if name != "Agent" || len(input) == 0 {
		return ""
	}
	var parsed types.AgentInput
	if err := json.Unmarshal(input, &parsed); err != nil {
		return ""
	}
	if parsed.Prompt == "" {
		return ""
	}
	return tool.TruncateRunes(parsed.Prompt, agentBriefMaxRunes)
}

// computeToolSummary calls the tool's Description — same as TUI.
func computeToolSummary(name string, input json.RawMessage, tools map[string]tool.Tool) string {
	t, ok := tools[name]
	if !ok {
		return ""
	}
	desc, err := t.Description(input)
	if err != nil {
		return ""
	}
	return desc
}

// renderToolOutput renders persisted tool_result content via the tool's
// RenderResult — same logic as TUI's renderToolOutput in app.go.
//
// After the array-form unification every DecodeResult strictly accepts the
// wire array shape. We pass the raw array straight through; legacy
// string-form sessions replayed from disk fail DecodeResult and fall through
// to text extraction.
func renderToolOutput(toolName string, raw json.RawMessage, tools map[string]tool.Tool) string {
	if len(raw) == 0 {
		return ""
	}

	// Pass the raw array straight through. After the array-form unification
	// every DecodeResult accepts this shape; legacy string-form rows fail
	// DecodeResult and fall through.
	if r, ok := renderViaTool(toolName, raw, tools); ok {
		return r
	}

	// DecodeResult unavailable or errored — extract text from blocks.
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return string(raw)
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	if len(parts) == 0 {
		return string(raw)
	}
	rest := strings.Join(parts, "\n")

	// Persisted-output: file content is bare inner text. Re-wrap into the
	// array form DecodeResult expects.
	if strings.HasPrefix(rest, "<persisted-output>") {
		if data := readPersistedFile(rest); data != nil {
			wrapped := tool.WrapSingleBlock(string(data))
			if r, ok := renderViaTool(toolName, wrapped, tools); ok {
				return r
			}
		}
		return extractPersistedPreview(rest)
	}

	// DecodeResult rejected the payload (e.g., Edit error stored as a text
	// block — fileedit.DecodeResult expects an Output struct). Tools with a
	// string-form RenderResult (like renderEditError) get one more chance to
	// shorten / format the text. Without this, streaming shows the short
	// form (emitToolError calls RenderResult) but history replay shows raw.
	if t, ok := tools[toolName]; ok {
		return t.RenderResult(rest)
	}
	return rest
}

// renderViaTool finds the tool, decodes the raw JSON to its concrete result
// type via DecodeResult, then calls RenderResult. Returns (rendered, false)
// if the tool is not in the map or DecodeResult errors — caller must apply
// its own fallback.
func renderViaTool(toolName string, raw json.RawMessage, tools map[string]tool.Tool) (string, bool) {
	t, ok := tools[toolName]
	if !ok {
		return "", false
	}
	if dt, ok := t.(tool.ToolWithDecodeResult); ok {
		if v, err := dt.DecodeResult(raw); err == nil {
			return t.RenderResult(v), true
		}
		return "", false
	}
	return t.RenderResult(string(raw)), true
}

func readPersistedFile(s string) json.RawMessage {
	_, after, ok := strings.Cut(s, "Full output saved to: ")
	if !ok {
		return nil
	}
	pathEnd := strings.IndexByte(after, '\n')
	if pathEnd < 0 {
		pathEnd = len(after)
	}
	filePath := strings.TrimSpace(after[:pathEnd])
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil
	}
	return json.RawMessage(data)
}

func extractPersistedPreview(s string) string {
	_, after, ok := strings.Cut(s, "Preview (")
	if !ok {
		return "<output saved to file>"
	}
	_, after0, ok0 := strings.Cut(after, "):\n")
	if !ok0 {
		return "<output saved to file>"
	}
	preview := after0
	lines := strings.SplitN(preview, "\n", 6)
	if len(lines) > 5 {
		lines = lines[:5]
		lines = append(lines, "...")
	}
	result := strings.Join(lines, "\n")
	if result == "" {
		return "<output saved to file>"
	}
	return result
}

// historyChatMsg is the wire shape for a single history message.
type historyChatMsg struct {
	ID              string                 `json:"id"`
	Role            string                 `json:"role"`
	CompactBoundary bool                   `json:"compactBoundary,omitempty"`
	Text            string                 `json:"text"`
	Thinking        []historyThinkingEntry `json:"thinking"`
	Tools           []historyToolEntry     `json:"tools"`
	Blocks          []historyBlock         `json:"blocks,omitempty"`
	Usage           historyUsage           `json:"usage"`
	Error           string                 `json:"error"`
	Status          string                 `json:"status"`
	StartedAt       int64                  `json:"startedAt"`
}

// historyBlock is one entry in the ordered Blocks array. It mirrors a single
// content block from the engine message's Content[], preserving original event
// order so the frontend can interleave text/thinking/tool correctly. The legacy
// Text/Thinking/Tools fields concatenate same-type blocks and lose ordering;
// Blocks is authoritative when present.
type historyBlock struct {
	Kind     string                `json:"kind"`               // "text" | "thinking" | "tool" | "image" | "document"
	Text     string                `json:"text,omitempty"`     // kind == "text"
	Thinking *historyThinkingEntry `json:"thinking,omitempty"` // kind == "thinking"
	Tool     *historyToolEntry     `json:"tool,omitempty"`     // kind == "tool"
	Src      string                `json:"src,omitempty"`      // kind == "image": data URL
	// kind == "document": reference metadata only — the frontend renders a
	// chip, never the parsed markdown.
	Name string `json:"name,omitempty"`
	Mime string `json:"mime,omitempty"`
	Size int64  `json:"size,omitempty"`
}

type historyThinkingEntry struct {
	Text       string `json:"text"`
	DurationNs int64  `json:"durationNs,omitempty"`
}

type historyToolEntry struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Summary       string `json:"summary,omitempty"`
	DisplayOutput string `json:"displayOutput,omitempty"`
	// Brief is the Agent orchestrator prompt extracted from the persisted
	// tool_use input, for the wui brief box on history replay.
	Brief      string `json:"brief,omitempty"`
	IsError    bool   `json:"isError,omitempty"`
	IsRunning  bool   `json:"isRunning,omitempty"`
	DurationNs int64  `json:"durationNs,omitempty"`
	IsSearch   bool   `json:"is_search,omitempty"`
	IsRead     bool   `json:"is_read,omitempty"`
	IsList     bool   `json:"is_list,omitempty"`
	IsLsp      bool   `json:"is_lsp,omitempty"`
	IsTask     bool   `json:"is_task,omitempty"`
}

type historyUsage struct {
	InputTokens   int `json:"inputTokens"`
	OutputTokens  int `json:"outputTokens"`
	CacheRead     int `json:"cacheRead"`
	CacheCreation int `json:"cacheCreation"`
}

// buildError formats a query_end error payload for the WS client.
func buildError(err error) []byte {
	msg := "unknown error"
	if err != nil {
		msg = llm.FormatLLMError(err)
	}
	out, _ := json.Marshal(struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}{Type: "error", Message: msg})
	return out
}

// engineDeleteScope marks error frames produced by the engine_delete
// handler. The client routes scoped errors to a transient notice instead of
// the chat error box — a rejected delete must not tear down streaming state.
const engineDeleteScope = "engine_delete"

// buildScopedError is buildError plus the originating handler's scope.
func buildScopedError(scope string, err error) []byte {
	msg := "unknown error"
	if err != nil {
		msg = llm.FormatLLMError(err)
	}
	out, _ := json.Marshal(struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Scope   string `json:"scope,omitempty"`
	}{Type: "error", Message: msg, Scope: scope})
	return out
}

// askOutbound is the wire shape for an Ask event. It exists because
// *types.AskEvent fields have no json tags — marshalling it directly would
// emit PascalCase keys. The React client expects snake_case (Phase 0).
type askOutbound struct {
	Type         string          `json:"type"`
	ID           string          `json:"id"`
	Kind         string          `json:"kind"`
	ToolName     string          `json:"tool_name"`
	Input        json.RawMessage `json:"input,omitempty"`
	Message      string          `json:"message,omitempty"`
	RuleDetail   string          `json:"rule_detail,omitempty"`
	Prompt       string          `json:"prompt,omitempty"`
	Masked       bool            `json:"masked,omitempty"`
	AgentType    string          `json:"agent_type,omitempty"`
	DeadlineUnix int64           `json:"deadline_unix,omitempty"`
}

func agentTypeLog(m *types.AgentMeta) string {
	if m == nil {
		return ""
	}
	return m.AgentType
}

func parentIDLog(m *types.AgentMeta) string {
	if m == nil {
		return ""
	}
	return m.ParentToolUseID
}

// taskListOutbound is the wire payload for a task list snapshot. The frontend
// renders the panel from this. Idempotent: a newer task_list replaces the prior
// one entirely.
type taskListOutbound struct {
	Type  string             `json:"type"` // "task_list"
	Tasks []taskListWireItem `json:"tasks"`
}

// taskListWireItem is the wire shape for a single task. Status mirrors the
// engine's task.TaskStatus string values (pending|in_progress|completed).
type taskListWireItem struct {
	ID         string   `json:"id"`
	Subject    string   `json:"subject"`
	Status     string   `json:"status"`
	Owner      string   `json:"owner,omitempty"`
	BlockedBy  []string `json:"blockedBy,omitempty"`
	ActiveForm string   `json:"activeForm,omitempty"`
}

// buildTaskList reads the slot's engine task list, filters internal
// tasks, resolves blockedBy from task IDs to subjects, and returns the JSON
// task_list payload. Returns nil when there are no user-visible tasks.
func (c *WUIConnector) buildTaskList(slot *engineSlot) []byte {
	if slot == nil {
		return nil
	}
	tl := slot.engine.TaskList()
	if tl == nil || tl.Dir() == "" {
		return nil
	}
	allTasks, err := tl.ListTasks()
	if err != nil {
		return nil
	}

	completedIDs := make(map[string]bool)
	subjectByID := make(map[string]string)
	for _, t := range allTasks {
		if t.Status == task.StatusCompleted {
			completedIDs[t.ID] = true
		}
		subjectByID[t.ID] = t.Subject
	}

	var items []taskListWireItem
	for _, t := range allTasks {
		if t.Metadata != nil && t.Metadata["_internal"] != nil {
			continue
		}
		var activeBlockedBy []string
		for _, id := range t.BlockedBy {
			if !completedIDs[id] {
				activeBlockedBy = append(activeBlockedBy, subjectByID[id])
			}
		}
		items = append(items, taskListWireItem{
			ID:         t.ID,
			Subject:    t.Subject,
			Status:     string(t.Status),
			Owner:      t.Owner,
			BlockedBy:  activeBlockedBy,
			ActiveForm: t.ActiveForm,
		})
	}
	if len(items) == 0 {
		// Empty list still needs a push so the client clears its panel.
		// Returning nil here would leave stale tasks visible until reconnect.
		payload, _ := json.Marshal(taskListOutbound{Type: "task_list", Tasks: []taskListWireItem{}})
		return payload
	}

	payload, _ := json.Marshal(taskListOutbound{Type: "task_list", Tasks: items})

	allDone := true
	for _, item := range items {
		if item.Status != string(task.StatusCompleted) {
			allDone = false
			break
		}
	}
	if allDone {
		_ = tl.CleanupCompleted()
	}
	return payload
}

// sessionListItem is the wire shape for a session entry in session_list.
type sessionListItem struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	UpdatedAt int64  `json:"updatedAt"`
}

// configModelItem is one entry in the config message's models array.
type configModelItem struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// configCurrent is the active provider/model in the config message.
type configCurrent struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// buildConfig is the per-slot config builder, used by
// handleEngineSwitch for non-active slots.
func (c *WUIConnector) buildConfig(slot *engineSlot) []byte {
	var currentProvider string
	if p := slot.engine.Provider(); p != nil {
		currentProvider = p.Name()
	}
	currentModel := slot.engine.Model()
	liveProviders, liveConfigs := c.liveProviders()
	present := func(name string) bool { _, ok := liveProviders[name]; return ok }
	items := config.BuildModelItems(liveConfigs, present, currentProvider, currentModel)

	degraded := ""
	if c.degradedFn != nil {
		degraded = c.degradedFn()
	}
	out := struct {
		Type     string            `json:"type"`
		Models   []configModelItem `json:"models"`
		Current  configCurrent     `json:"current"`
		Thinking string            `json:"thinking"`
		Stt      bool              `json:"stt,omitempty"`
		Tts      bool              `json:"tts,omitempty"`
		Degraded string            `json:"degraded,omitempty"`
	}{
		Type:     "config",
		Models:   []configModelItem{},
		Current:  configCurrent{Provider: currentProvider, Model: currentModel},
		Thinking: string(slot.engine.Thinking()),
		Stt:      c.sttAvailable(),
		Tts:      c.ttsAvailable(),
		Degraded: degraded,
	}
	for _, it := range items {
		out.Models = append(out.Models, configModelItem{Provider: it.Provider, Model: it.Model})
	}
	payload, _ := json.Marshal(out)
	return payload
}

// buildQuota fetches quota for all providers and sends the result as a
// quota_result WS message. Called on demand (not during metadata) so the
// quota API is only hit when the model picker is open.
func (c *WUIConnector) buildQuota() {
	ws := c.activeWS.Load()
	if ws == nil {
		return
	}
	type quotaEntry struct {
		Provider string `json:"provider"`
		Quota    string `json:"quota"`
	}
	var entries []quotaEntry
	_, providerConfigs := c.liveProviders()
	for name := range providerConfigs {
		p := providerConfigs[name]
		f := quota.Detect(p)
		if f == nil {
			continue
		}
		info, err := f.Fetch(context.Background())
		if err != nil {
			continue
		}
		entries = append(entries, quotaEntry{Provider: name, Quota: formatQuota(&info)})
	}
	if len(entries) == 0 {
		return
	}
	payload, _ := json.Marshal(struct {
		Type    string       `json:"type"`
		Entries []quotaEntry `json:"entries"`
	}{Type: "quota_result", Entries: entries})
	c.sendWS(payload)
}

// formatQuota formats quota.Info into a compact display string like "85%/2h30m".
func formatQuota(info *quota.Info) string {
	if info == nil {
		return ""
	}
	rem := info.Remaining()
	left := max(time.Until(info.ResetAt), 0)
	hours := int(left.Hours())
	if hours >= 24 {
		days := hours / 24
		return fmt.Sprintf("%d%%/%dd", rem, days)
	}
	if hours > 0 {
		mins := int(left.Minutes()) % 60
		return fmt.Sprintf("%d%%/%dh%dm", rem, hours, mins)
	}
	mins := int(left.Minutes())
	if mins > 0 {
		return fmt.Sprintf("%d%%/%dm", rem, mins)
	}
	return fmt.Sprintf("%d%%/0m", rem)
}

// buildConnectStatus builds connect_status for a specific slot.
// The client calls resetAllState on every connect_status, then loads the
// subsequent history frame. engineID and engineName are included so the
// frontend can track which engine is active during a switch.
// Stats (usage/toolCount/thinkingMs/queryStartMs) are NOT included here —
// since v2 they ride in the metadata frame's stats field; the separate
// "stats" frame AFTER replay described in v1 no longer exists.
func (c *WUIConnector) buildConnectStatus(slot *engineSlot) []byte {
	eng := slot.engine
	engineName := c.engineNameForSlot(slot)
	inputHistory := c.loadInputHistoryFor(eng)
	payload, _ := json.Marshal(struct {
		Type         string   `json:"type"`
		Connected    bool     `json:"connected"`
		Agent        string   `json:"agent"`
		Model        string   `json:"model"`
		SessionID    string   `json:"sessionID"`
		InputHistory []string `json:"inputHistory,omitempty"`
		EngineID     string   `json:"engineID"`
		EngineName   string   `json:"engineName"`
		WuiHash      string   `json:"wuiHash"`
	}{
		Type:         "connect_status",
		Connected:    true,
		Agent:        engineName,
		Model:        eng.Model(),
		SessionID:    eng.SessionID(),
		InputHistory: inputHistory,
		EngineID:     slot.engineID,
		EngineName:   engineName,
		WuiHash:      wuiAssetHash(),
	})
	return payload
}

// buildStats builds the stats payload from the slot's atomic
// queryStats. No lock needed — all fields are atomic.
func (c *WUIConnector) buildStats(slot *engineSlot) []byte {
	qs := &slot.queryStats
	ctxUsed := slot.engine.GetContextTokens()
	if ctxUsed == 0 {
		ctxUsed = engine.TokenCountWithEstimation(slot.engine.Messages())
	}
	payload, _ := json.Marshal(struct {
		Type         string      `json:"type"`
		Usage        types.Usage `json:"usage"`
		QueryStartMs int64       `json:"queryStartMs"`
		ToolCount    int         `json:"toolCount"`
		ThinkingMs   int64       `json:"thinkingMs"`
		ContextUsed  int         `json:"contextUsed"`
		ContextTotal int         `json:"contextTotal"`
	}{
		Type: "stats",
		Usage: types.Usage{
			InputTokens:              int(qs.inputTokens.Load()),
			OutputTokens:             int(qs.outputTokens.Load()),
			CacheReadInputTokens:     int(qs.cacheReadInputTokens.Load()),
			CacheCreationInputTokens: int(qs.cacheCreationInputTokens.Load()),
		},
		QueryStartMs: qs.startMs.Load(),
		ToolCount:    int(qs.toolCount.Load()),
		ThinkingMs:   qs.thinkingMs.Load(),
		ContextUsed:  ctxUsed,
		ContextTotal: slot.engine.ContextWindow(),
	})
	return payload
}

// engineNameForSlot resolves the engine's display name from the manager. Falls
// back to the engine ID if the manager lookup fails.
func (c *WUIConnector) engineNameForSlot(slot *engineSlot) string {
	if c.mgr != nil {
		if vs := c.mgr.Get(slot.engineID); vs != nil {
			return vs.Name
		}
	}
	return slot.engineID
}

// buildSessionList returns a session_list payload for the active engine
// with up to 50 sessions, or nil when the store returns none.
func (c *WUIConnector) buildSessionList() []byte {
	eng := c.activeEngine()
	if eng == nil {
		return nil
	}
	sessions, err := eng.ListSessions(50)
	if err != nil || len(sessions) == 0 {
		return nil
	}
	items := make([]sessionListItem, 0, len(sessions))
	for _, s := range sessions {
		items = append(items, sessionListItem{
			ID:        s.SessionID,
			Title:     s.Title,
			UpdatedAt: s.UpdatedAt.UnixMilli(),
		})
	}
	payload, _ := json.Marshal(struct {
		Type     string            `json:"type"`
		Sessions []sessionListItem `json:"sessions"`
	}{Type: "session_list", Sessions: items})
	return payload
}

// buildEngineListMessage returns an engine_list payload with all engines from
// the manager and the active engine ID. Reads mgr.Snapshot() (lock-safe).
type engineListItem struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Model  string `json:"model"`
	Busy   bool   `json:"busy"`
	System bool   `json:"system,omitempty"`
}

func (c *WUIConnector) buildEngineList() []byte {
	var views []engine.EngineViewSnapshot
	activeID := c.ActiveID()
	if c.mgr != nil {
		views, activeID = c.mgr.Snapshot()
	}
	items := make([]engineListItem, 0, len(views))
	for _, v := range views {
		item := engineListItem{
			ID:     v.ID,
			Name:   v.Name,
			Model:  v.Model,
			System: v.System,
		}
		// busy is computed at pull time from the engine's own in-query state
		// (IsBusy: a query, attachment-processing turn, or manual compact in
		// flight — the "turn in flight" judgment), never from event
		// bookkeeping: the picker pulls (engine_list_request on open), so the
		// value must reflect the engine as it is NOW, including a query that
		// ended moments ago. Every Engine-backed view state is registered
		// into slots by New/RegisterEngine; slot-less entries are unspawned
		// lazy states and read idle.
		c.slotsMu.RLock()
		slot := c.slots[v.ID]
		c.slotsMu.RUnlock()
		if slot != nil && slot.engine != nil {
			item.Busy = slot.engine.IsBusy()
		}
		items = append(items, item)
	}
	payload, _ := json.Marshal(struct {
		Type     string           `json:"type"`
		Engines  []engineListItem `json:"engines"`
		ActiveID string           `json:"activeID"`
	}{Type: "engine_list", Engines: items, ActiveID: activeID})
	return payload
}

// handleSessionSwitch loads the target session into the active engine, then
// pushes connect_status + history + config + stats. Rejected while the
// engine is busy.
// errBusySessionOp rejects session operations that would swap the context
// out from under a running query — remaining responses would land in the
// wrong session.
var errBusySessionOp = errors.New("engine is busy — wait for the current query to finish")

func (c *WUIConnector) handleSessionSwitch(sessionID string) {
	eng := c.activeEngine()
	if eng == nil {
		return
	}
	if eng.IsBusy() {
		c.sendWS(buildError(errBusySessionOp))
		return
	}
	if err := eng.SwitchSession(sessionID); err != nil {
		c.sendWS(buildError(err))
		return
	}
	// Persist the selection like the TUI picker does (vs.ActiveSessionID +
	// persistWorkspaceMeta) so a restart resumes the switched-to session
	// instead of reverting to the last persisted one.
	if c.mgr != nil {
		if vs := c.mgr.Active(); vs != nil {
			vs.ActiveSessionID = sessionID
		}
		if err := c.mgr.PersistMeta(eng.ProjectDir()); err != nil {
			slog.Warn("wui:session switch:PersistMeta failed", "error", err)
		}
	}
	slot := c.activeSlot()
	if slot == nil {
		return
	}
	// The previous session's finished jobs are view residue — drop them
	// before the metadata push below renders the new session's panel.
	// Running jobs belong to the engine and survive the switch.
	if slot.jobView != nil {
		slot.ssMu.Lock()
		c.clearTerminalJobsLocked(slot)
		slot.ssMu.Unlock()
	}
	if c.activeWS.Load() != nil {
		c.sendMetadata(slot)
	}
}

// handleSessionNew creates a fresh session on the active engine, then pushes
// connect_status + config + stats. Rejected while the engine is busy
// (the sidebar grays its controls as an affordance).
func (c *WUIConnector) handleSessionNew() {
	eng := c.activeEngine()
	if eng == nil {
		return
	}
	if eng.IsBusy() {
		c.sendWS(buildError(errBusySessionOp))
		return
	}
	if _, err := eng.NewSession(); err != nil {
		c.sendWS(buildError(err))
		return
	}
	// Persist the new session like the TUI /session -n path does, so a
	// restart resumes into it instead of the previous one.
	if c.mgr != nil {
		if vs := c.mgr.Active(); vs != nil {
			vs.ActiveSessionID = eng.SessionID()
		}
		if err := c.mgr.PersistMeta(eng.ProjectDir()); err != nil {
			slog.Warn("wui:session new:PersistMeta failed", "error", err)
		}
	}
	slot := c.activeSlot()
	if slot == nil {
		return
	}
	// Defensive clear — a brand-new session's view should start empty; any
	// terminal entries here are residue from the session this engine just
	// left (engine switch without session switch leaves them behind).
	if slot.jobView != nil {
		slot.ssMu.Lock()
		c.clearTerminalJobsLocked(slot)
		slot.ssMu.Unlock()
	}
	if c.activeWS.Load() != nil {
		c.sendMetadata(slot)
	}
	if payload := c.buildSessionList(); payload != nil {
		c.sendWS(payload)
	}
}

// handleModelSwitch switches the active engine's provider + model, syncs
// capabilities, then pushes fresh connect_status + config so the header
// updates immediately.
func (c *WUIConnector) handleModelSwitch(providerName, modelName string) {
	eng := c.activeEngine()
	if eng == nil {
		return
	}
	liveProviders, liveConfigs := c.liveProviders()
	provider, ok := liveProviders[providerName]
	if !ok {
		c.sendWS(buildError(fmt.Errorf("unknown provider: %s", providerName)))
		return
	}
	cfgProv := liveConfigs[providerName]
	if cfgProv == nil {
		c.sendWS(buildError(fmt.Errorf("no config for provider %s", providerName)))
		return
	}
	if !cfgProv.HasModel(modelName) {
		c.sendWS(buildError(fmt.Errorf("model %q not found in provider %s", modelName, providerName)))
		return
	}
	eng.SetProvider(provider)
	eng.SetModel(modelName)
	eng.SetMaxTokens(cfgProv.ResolveMaxTokens(modelName))
	eng.SetInputModalities(cfgProv.ResolveInput(modelName))
	eng.UpdateAutoCompactConfig(engine.AutoCompactConfig{
		ContextWindow:          cfgProv.ResolveContext(modelName),
		MaxConsecutiveFailures: 3,
	})

	if c.mgr != nil {
		fullModel := providerName + "/" + modelName
		c.mgr.SetActiveModel(fullModel)
		if err := c.mgr.PersistMeta(eng.ProjectDir()); err != nil {
			slog.Warn("wui: failed to persist model selection", "error", err)
		}
	}

	slog.Info("wui:model switched", "provider", providerName, "model", modelName)

	ctxUsed := eng.GetContextTokens()
	if ctxUsed == 0 {
		ctxUsed = engine.TokenCountWithEstimation(eng.Messages())
	}
	c.sendWS(buildModelSwitched(ctxUsed, eng.ContextWindow(), eng.Thinking()))
}

// buildModelSwitched carries the post-switch context numbers plus the
// re-resolved effort — without an override the new model's baseline applies,
// so the client pill must be re-synced on every model switch.
func buildModelSwitched(contextUsed, contextTotal int, effort llm.Effort) []byte {
	payload, _ := json.Marshal(struct {
		Type         string `json:"type"`
		ContextUsed  int    `json:"contextUsed"`
		ContextTotal int    `json:"contextTotal"`
		Thinking     string `json:"thinking"`
	}{
		Type:         "model_switched",
		ContextUsed:  contextUsed,
		ContextTotal: contextTotal,
		Thinking:     string(effort),
	})
	return payload
}

// handleThinkingSwitch sets the active engine's effort and pushes a fresh
// config frame so the pill renders only server-resolved state (the engine is
// the single source of truth).
func (c *WUIConnector) handleThinkingSwitch(effort string) {
	eng := c.activeEngine()
	if eng == nil {
		return
	}
	e, err := llm.ParseEffort(effort)
	if err != nil {
		c.sendWS(buildError(err))
		return
	}
	if err := eng.SetThinking(e); err != nil {
		c.sendWS(buildError(err))
		return
	}
	if c.mgr != nil {
		c.mgr.SetActiveThinking(e)
		if err := c.mgr.PersistMeta(eng.ProjectDir()); err != nil {
			slog.Warn("wui:thinking persist failed", "error", err)
		}
	}
	slog.Info("wui:thinking switched", "effort", e)
	slot := c.activeSlot()
	if slot == nil {
		return
	}
	if c.activeWS.Load() != nil {
		c.sendWS(c.buildConfig(slot))
	}
}

// SetCreateEngineFn injects the engine creation closure used by engine_new.
// main.go calls this to wire engineFactory + engineMgr + store into the
// connector.
func (c *WUIConnector) SetCreateEngineFn(fn func(name string) (string, error)) {
	c.createEngine = fn
}

// SetDeleteSessionsFn injects the session-deletion closure used by
// engine_delete (the caller owns the store and project directory).
func (c *WUIConnector) SetDeleteSessionsFn(fn func(engineID string) error) {
	c.deleteSessions = fn
}

// SetMediaCache injects the media store backing the HTTP upload route and the
// content-addressed attachment ids. Without this call, uploads answer 503 and
// commits with attachment ids answer "attachment not found".
func (c *WUIConnector) SetMediaCache(store *media.Store) {
	c.mediaCache = store
}

// SetTransport injects the plugin stream hub. Without it, channel_open
// requests get a channel_error reply instead of a hard failure.
func (c *WUIConnector) SetTransport(h *transport.Hub) {
	c.transport = h
}

// sendMetadata sends a composite metadata message containing connect_status,
// config, engine_list, task_list, queuedMsgs, and stats. The committed and
// in-flight chat content is NOT embedded: metadata carries only rev/busy, and
// the client fetches the unified tail page via history_request (takeover cost
// is O(page), not O(streamState)). queuedMsgs restores user-typed messages
// still waiting in the attachment queue so a reconnecting client can re-render
// its pending queue.
//
// Every sendMetadata starts a new outbound era: frames already queued belong
// to a view this metadata frame replaces (the client's resetAllState), so
// the old queue is closed — dropping them and releasing parked pushers — and
// metadata becomes the first frame of a fresh queue. The handshake can never
// queue behind a backlog.
func (c *WUIConnector) sendMetadata(slot *engineSlot) {
	type metaPayload struct {
		Type       string          `json:"type"`
		Connect    json.RawMessage `json:"connect"`
		Config     json.RawMessage `json:"config"`
		Engines    json.RawMessage `json:"engines"`
		Tasks      json.RawMessage `json:"tasks,omitempty"`
		Rev        string          `json:"rev"`
		Busy       bool            `json:"busy,omitempty"`
		QueuedMsgs []queuedMsgJSON `json:"queuedMsgs,omitempty"`
		Stats      json.RawMessage `json:"stats"`
		// Jobs embeds the background-jobs snapshot (feeds + tails) so a
		// reconnecting client hydrates the panel from this one frame.
		Jobs json.RawMessage `json:"jobs,omitempty"`
	}

	// Reconcile inputs, gathered BEFORE the ssMu section and in this order:
	// now must precede the enumeration — the vanish predicate treats rows
	// whose StartedMs is ≥ now as "minted after the snapshot" (a job_started
	// event that landed between the two reads) and spares them. Both calls
	// run with NO connector lock (see the ssMu deadlock-cycle note on
	// engineSlot).
	now := time.Now()
	summaries := slot.engine.JobSummaries()

	slot.ssMu.Lock()
	c.reconcileJobsFromRegistry(slot, summaries, now)
	// Takeover tail refresh, fill-empty-only: bash rows with no event-fed
	// tail (reconcile-born rows, foreground-completed rows, slots built
	// before events) take a one-time registry snapshot. The fetch runs
	// between the ssMu sections holding NO connector lock (JobTail takes the
	// output's s.mu — under ssMu it would close the s.mu → ssMu → s.mu
	// cycle); an event-fed tail written during the gap makes the row
	// non-empty and the write-back skips it, so event freshness always wins.
	bashIDs := make([]string, 0, len(slot.jobView))
	for id, entry := range slot.jobView {
		if entry.item.Kind == "bash" {
			bashIDs = append(bashIDs, id)
		}
	}
	slot.ssMu.Unlock()

	tails := make(map[string]string, len(bashIDs))
	for _, id := range bashIDs {
		if tail, ok := slot.engine.JobTail(id); ok && tail != "" {
			tails[id] = tail
		}
	}

	slot.ssMu.Lock()
	for id, tail := range tails {
		if entry, ok := slot.jobView[id]; ok && entry.tail == "" {
			entry.tail = tail
		}
	}

	payload, _ := json.Marshal(metaPayload{
		Type:       "metadata",
		Connect:    c.buildConnectStatus(slot),
		Config:     c.buildConfig(slot),
		Engines:    c.buildEngineList(),
		Tasks:      c.buildTaskList(slot),
		Rev:        sessionRev(slot.engine),
		Busy:       slot.engine.QueryStartMsgIdx() >= 0 && queryWindowLive(slot),
		QueuedMsgs: buildQueuedMsgs(slot.engine.PendingAttachments()),
		Stats:      c.buildStats(slot),
		Jobs:       c.buildJobsMetadata(slot),
	})
	// Era flip: any frame already queued belongs to a view this metadata
	// frame replaces (client resetAllState) — drop it so metadata is first.
	q := c.outQ.Load()
	if !q.isPristine() {
		q.close()
		q = newOutQueue(outQueueCapacity)
		c.outQ.Store(q)
	}
	q.push(wsMsg{data: payload}, c.done)
	// Activate inside the same critical section: an event taking ssMu after
	// this point misses the page freeze (updateStreamState runs first) and
	// therefore sees active=true under the lock → stamped and pushed live
	// after metadata; one taking it before is inside whatever page the
	// client's request freezes. Either way the client's seq rule sorts the
	// overlap. This pairing only holds because onEngineEvent makes the
	// capture decision under ssMu — activating here while events decided
	// pre-lock would reopen the gap.
	slot.active.Store(true)
	slot.ssMu.Unlock()
}

// queuedAttachmentJSON is the wire shape for one attachment on a queued
// message: metadata only — never base64 bytes (a 50MB image would bloat the
// metadata frame). Image blocks carry no filename (filenames don't survive
// into ContentBlock), so Name stays empty there; the client derives the
// attachment kind from the mime prefix (image/* vs document mimes).
type queuedAttachmentJSON struct {
	Name string `json:"name,omitempty"`
	Mime string `json:"mime"`
	// ID and Size are set ONLY on the cancel-restore path: a fresh upload id
	// re-bound to the cached bytes lets the client rebuild a chip that
	// re-sends without re-uploading.
	ID   string `json:"id,omitempty"`
	Size int    `json:"size,omitempty"`
}

// queuedMsgJSON is the wire shape for a queued user message restored on
// takeover. Matches the frontend's queuedMsgs entry type {uuid, text,
// attachments?}.
type queuedMsgJSON struct {
	UUID        string                 `json:"uuid"`
	Text        string                 `json:"text"`
	Attachments []queuedAttachmentJSON `json:"attachments,omitempty"`
}

// buildRestoredMsg maps ONE popped queue item to the cancel-restore wire
// shape: text plus attachments re-staged under content-addressed ids. Bytes
// already in the media cache bind to their cache id with no IO; blocks over
// outside paths (and base64 images, whose bytes live only in the queued item)
// are materialized into the cache by cachedID. Ids are pure functions of the
// bytes, so they stay valid across reconnects, page reloads, and daemon
// restarts — no session or connection state is involved.
func (c *WUIConnector) buildRestoredMsg(item types.QueuedItem) queuedMsgJSON {
	msg := queuedMsgJSON{UUID: item.UUID}
	var sb strings.Builder
	for _, cb := range item.Content {
		switch cb.Type {
		case types.ContentTypeText:
			if cb.Text != "" {
				sb.WriteString(cb.Text)
			}
		case types.ContentTypeDocument:
			if cb.Path == "" || c.mediaCache == nil {
				continue
			}
			if id := cachedID(c.mediaCache, cb.Path, "document"); id != "" {
				msg.Attachments = append(msg.Attachments, queuedAttachmentJSON{
					ID: id, Name: cb.Name, Mime: cb.Mime, Size: int(cb.Size),
				})
			}
		case types.ContentTypeImage:
			if cb.Source == nil {
				continue
			}
			if cb.Source.Data == "" {
				// File-sourced image blocks (sessions rehydrated from the
				// store keep file references instead of inlined base64):
				// bind the existing path like the document branch. Live-
				// dispatched prompts carry base64 and take the path below.
				if cb.Source.Path == "" || c.mediaCache == nil {
					continue
				}
				if id := cachedID(c.mediaCache, cb.Source.Path, "image"); id != "" {
					msg.Attachments = append(msg.Attachments, queuedAttachmentJSON{
						ID: id, Mime: cb.Source.MediaType,
					})
				}
				continue
			}
			if c.mediaCache == nil {
				continue
			}
			data, err := base64.StdEncoding.DecodeString(cb.Source.Data)
			if err != nil {
				slog.Warn("wui:restore image decode failed, dropping attachment", "error", err)
				continue
			}
			ext := ".png"
			if i := strings.Index(cb.Source.MediaType, "/"); i >= 0 {
				ext = "." + cb.Source.MediaType[i+1:]
			}
			path, err := c.mediaCache.Save(media.CategoryImage, data, sanitizeUploadExt(ext))
			if err != nil {
				slog.Warn("wui:restore image re-materialize failed", "error", err)
				continue
			}
			id := attachmentID(media.CategoryImage, path)
			msg.Attachments = append(msg.Attachments, queuedAttachmentJSON{
				ID: id, Mime: cb.Source.MediaType, Size: len(data),
			})
		}
	}
	// Same precedence as buildQueuedMsgs: content text wins when present,
	// otherwise the plain Value field (they duplicate each other for
	// messages assembled from text+attachments).
	if sb.Len() > 0 {
		msg.Text = sb.String()
	} else {
		msg.Text = item.Value
	}
	return msg
}

// buildQueuedMsgs filters pending attachment items down to user-typed prompt
// messages and maps them to the wire shape. Job-mode items (system-generated
// notifications) and meta-tagged items are excluded so only real user input
// is restored. Text is pulled from Content blocks when present (image/structured
// attachments), falling back to the plain Value field. Image and document
// blocks are summarized as attachment metadata so the reconnected client can
// re-render the queue with the same chips as a normal user message.
func buildQueuedMsgs(items []types.QueuedItem) []queuedMsgJSON {
	var out []queuedMsgJSON
	for _, item := range items {
		if item.Mode != types.ItemModePrompt || item.IsMeta {
			continue
		}
		text := item.Value
		var attachments []queuedAttachmentJSON
		if len(item.Content) > 0 {
			var sb strings.Builder
			for _, cb := range item.Content {
				switch cb.Type {
				case types.ContentTypeText:
					sb.WriteString(cb.Text)
				case types.ContentTypeImage:
					if cb.Source != nil {
						attachments = append(attachments, queuedAttachmentJSON{Mime: cb.Source.MediaType})
					}
				case types.ContentTypeDocument:
					attachments = append(attachments, queuedAttachmentJSON{Name: cb.Name, Mime: cb.Mime})
				}
			}
			if sb.Len() > 0 {
				text = sb.String()
			}
		}
		out = append(out, queuedMsgJSON{UUID: item.UUID, Text: text, Attachments: attachments})
	}
	return out
}

// takeRewindStash consumes the auto-rewind stash for engineID. One-shot on
// purpose: a second restore request must not resurrect an already-served
// prompt. A stash for a different engine (background abort) stays put.
func (c *WUIConnector) takeRewindStash(engineID string) []types.ContentBlock {
	c.restoreMu.Lock()
	defer c.restoreMu.Unlock()
	if c.rewindStash == nil || c.rewindStash.engineID != engineID || len(c.rewindStash.blocks) == 0 {
		return nil
	}
	blocks := c.rewindStash.blocks
	c.rewindStash = nil
	return blocks
}

// lastPromptAttachmentBlocks walks backwards for the last real user prompt
// carrying image/document blocks. tool_result messages ALSO carry Role user
// (and the engine batches several into one message), and meta messages are
// system-generated — both are skipped. A prompt without attachment blocks
// does not match and the walk continues past it.
func lastPromptAttachmentBlocks(msgs []types.Message) []types.ContentBlock {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role != types.RoleUser || m.HasFlag(types.FlagMeta) {
			continue
		}
		var blocks []types.ContentBlock
		hasToolResult := false
		for _, cb := range m.Content {
			switch cb.Type {
			case types.ContentTypeToolResult:
				hasToolResult = true
			case types.ContentTypeImage, types.ContentTypeDocument:
				blocks = append(blocks, cb)
			}
		}
		if hasToolResult || len(blocks) == 0 {
			continue
		}
		return blocks
	}
	return nil
}

// handleRestoreAttachments serves the client's abort-rewind re-stage request:
// the client popped the empty-aborted user bubble (restoring its text
// locally) and asks the connector to make the dropped attachments
// re-sendable. Prefers the stash captured at auto-rewind time — the rewind
// already removed the prompt from engine history before the client could
// ask — and falls back to walking Messages() for the last attachment-bearing
// prompt. Responds restore_result with the re-staged attachments reusing
// buildRestoredMsg's cachedID machinery: ids are content-addressed, so a
// re-send commit resolves them without re-uploading bytes.
func (c *WUIConnector) handleRestoreAttachments() {
	attachments := []queuedAttachmentJSON{}
	if slot := c.activeSlot(); slot != nil && slot.engine != nil {
		blocks := c.takeRewindStash(slot.engineID)
		if len(blocks) == 0 {
			blocks = lastPromptAttachmentBlocks(slot.engine.Messages())
		}
		if len(blocks) > 0 {
			attachments = append(attachments, c.buildRestoredMsg(types.QueuedItem{Content: blocks}).Attachments...)
		}
	}
	resp, _ := json.Marshal(struct {
		Type        string                 `json:"type"`
		Attachments []queuedAttachmentJSON `json:"attachments"`
	}{Type: "restore_result", Attachments: attachments})
	c.sendWS(resp)
}

// switchEngine is the unified engine switch (pointer swap only). Deactivates
// old engine (its events start updating streamState), flips active ID, syncs
// EngineManager, and sends metadata (with embedded streamState snapshot under
// ssMu). Activation happens INSIDE sendMetadata's ssMu section so the
// snapshot/live-tail pairing holds (see the comment there); the no-conn path
// still activates directly — without a client there is no handshake to pair
// with.
func (c *WUIConnector) switchEngine(newID string) {
	c.slotsMu.RLock()
	oldID := c.ActiveID()
	oldSlot := c.slots[oldID]
	newSlot := c.slots[newID]
	c.slotsMu.RUnlock()
	if newSlot == nil {
		c.sendWS(buildError(fmt.Errorf("unknown engine: %s", newID)))
		return
	}

	if oldSlot != nil {
		oldSlot.active.Store(false)
	}

	newIDCopy := newID
	c.active.Store(&newIDCopy)

	if c.mgr != nil {
		if err := c.mgr.SetActive(newID); err != nil {
			slog.Warn("wui:switchEngine:SetActive failed", "error", err)
		} else {
			dir := newSlot.engine.ProjectDir()
			if err := c.mgr.PersistMeta(dir); err != nil {
				slog.Warn("wui:switchEngine:PersistMeta failed", "error", err)
			}
		}
	}

	if c.activeWS.Load() != nil {
		c.sendMetadata(newSlot)
	} else {
		newSlot.active.Store(true)
	}
}

// engineRenameScope marks error frames produced by the engine_rename
// handler: the client toasts them like engine_delete rejections instead of
// routing the refusal into the chat error box.
const engineRenameScope = "engine_rename"

// maxEngineNameLen caps a rename: the name renders in the header combo and
// the picker rows, where an unbounded string would blow out the layout.
const maxEngineNameLen = 64

// handleEngineRename sets a new display name on an engine, persists the
// updated meta.json, and answers with a fresh engine list (action-receipt
// pattern — no dedicated push channel). Rejections answer with a scoped
// error frame on the same channel as engine_delete failures.
func (c *WUIConnector) handleEngineRename(engineID, name string) {
	if c.mgr == nil {
		c.sendWS(buildScopedError(engineRenameScope, errors.New("engine manager unavailable")))
		return
	}
	vs := c.mgr.Get(engineID)
	if vs == nil {
		c.sendWS(buildScopedError(engineRenameScope, fmt.Errorf("unknown engine: %s", engineID)))
		return
	}
	// Same identity rejection as engine_delete: an external connector owns
	// this engine's state, so its display name is not ours to change.
	if vs.ReadOnly {
		c.sendWS(buildScopedError(engineRenameScope, fmt.Errorf("engine %q is driven by an external connector and cannot be renamed", vs.Name)))
		return
	}
	// Trim before the checks: a whitespace-only name IS an empty name, and
	// the stored/echoed name must never carry padding (same normalization
	// as createEngineForWUI).
	name = strings.TrimSpace(name)
	if name == "" {
		c.sendWS(buildScopedError(engineRenameScope, errors.New("engine name must not be empty")))
		return
	}
	// Characters, not bytes: the cap reads "64 characters" and a CJK name
	// would trip a byte cap at ~21 runes.
	if utf8.RuneCountInString(name) > maxEngineNameLen {
		c.sendWS(buildScopedError(engineRenameScope, fmt.Errorf("engine name must be at most %d characters", maxEngineNameLen)))
		return
	}
	// Renaming to the engine's own current name is a no-op success —
	// ValidateName would reject it as a duplicate of itself.
	if vs.Name == name {
		c.sendWS(c.buildEngineList())
		return
	}
	// The creation-path name contract applies to renames too (reserved
	// ids, agent-N grammar, duplicates): GetByName resolution depends on
	// names staying unambiguous.
	if err := c.mgr.ValidateName(name); err != nil {
		c.sendWS(buildScopedError(engineRenameScope, err))
		return
	}
	if err := c.mgr.Rename(engineID, name); err != nil {
		c.sendWS(buildScopedError(engineRenameScope, err))
		return
	}
	// Same dir resolution as handleEngineDelete (slot first, view-state
	// engine second): PersistMeta writes ALL engines from one shared
	// project dir, any engine's dir locates the file. Empty dir (lazy view
	// state with no slot) degrades to a no-op persist — in production the
	// rename target is the active engine, which is always materialized.
	dir := ""
	c.slotsMu.RLock()
	slot := c.slots[engineID]
	c.slotsMu.RUnlock()
	if slot != nil && slot.engine != nil {
		dir = slot.engine.ProjectDir()
	} else if vs.Engine != nil {
		dir = vs.Engine.ProjectDir()
	}
	if err := c.mgr.PersistMeta(dir); err != nil {
		slog.Warn("wui:engine_rename:PersistMeta failed", "error", err)
	}
	c.sendWS(c.buildEngineList())
}

// handleEngineSwitch is kept for test compatibility and readLoop dispatch.
// Delegates to switchEngine.
func (c *WUIConnector) handleEngineSwitch(engineID string) {
	c.switchEngine(engineID)
}

// handleEngineNew creates a new engine via the injected createEngine closure,
// then switches to it. If createEngine is nil (not configured), sends an error.
func (c *WUIConnector) handleEngineNew(name string) {
	if c.createEngine == nil {
		c.sendWS(buildError(fmt.Errorf("engine creation not configured")))
		return
	}
	engineID, err := c.createEngine(name)
	if err != nil {
		c.sendWS(buildError(err))
		return
	}
	// The list must ride the NEW era: switchEngine's sendMetadata flips any
	// queue that already carries a push, so a frame pushed before the switch
	// is dropped whenever the writer loses the drain race. Pushing after the
	// switch lands it behind the metadata on the fresh queue — delivered
	// deterministically (same ordering handleSessionNew uses).
	c.switchEngine(engineID)
	c.sendWS(c.buildEngineList())
}

// handleEngineDelete removes a non-primary engine end to end: abort it if a
// turn is in flight, close it, tear down the slot, drop it from the manager
// (falling back to the newest remaining engine when it was the active one),
// persist the shrunken meta.json, delete its persisted sessions, and push a
// fresh engine list. Rejections answer with a scoped error frame so the
// client can toast without disturbing the chat stream.
func (c *WUIConnector) handleEngineDelete(engineID string) {
	if c.mgr == nil {
		c.sendWS(buildScopedError(engineDeleteScope, errors.New("engine manager unavailable")))
		return
	}
	vs := c.mgr.Get(engineID)
	if vs == nil {
		c.sendWS(buildScopedError(engineDeleteScope, fmt.Errorf("unknown engine: %s", engineID)))
		return
	}
	if engineID == "main" {
		c.sendWS(buildScopedError(engineDeleteScope, errors.New("the main engine cannot be deleted")))
		return
	}
	if vs.System {
		c.sendWS(buildScopedError(engineDeleteScope, fmt.Errorf("system engine %q cannot be deleted", vs.Name)))
		return
	}
	if vs.ReadOnly {
		c.sendWS(buildScopedError(engineDeleteScope, fmt.Errorf("engine %q is driven by an external connector and cannot be deleted", vs.Name)))
		return
	}
	if c.mgr.Count() <= 1 {
		c.sendWS(buildScopedError(engineDeleteScope, errors.New("must keep at least one engine")))
		return
	}

	c.slotsMu.RLock()
	slot := c.slots[engineID]
	c.slotsMu.RUnlock()
	// Abort BEFORE Close: the abort log line lands in the engine's own log
	// context, making an in-flight delete diagnosable after the fact.
	if slot != nil && slot.engine != nil && slot.engine.IsBusy() {
		slot.engine.Abort()
	}
	if vs.Engine != nil {
		vs.Engine.Close()
	}
	if slot != nil {
		c.slotsMu.Lock()
		delete(c.slots, engineID)
		c.slotsMu.Unlock()
		if slot.unsubscribe != nil {
			slot.unsubscribe()
		}
	}

	wasActive := engineID == c.ActiveID()
	if err := c.mgr.Remove(engineID); err != nil {
		c.sendWS(buildScopedError(engineDeleteScope, err))
		return
	}
	// Persist the shrunken meta BEFORE deleting sessions: a crash between
	// the two leaves orphan session rows — meta already omits the engine,
	// so nothing adopts them and CleanupOldSessions reaps them by age. The
	// reverse order would resurrect the engine on restart while its session
	// ids are already gone — the ghost-id shape the boot restore has to
	// defend against.
	dir := ""
	if slot != nil && slot.engine != nil {
		dir = slot.engine.ProjectDir()
	} else if vs.Engine != nil {
		dir = vs.Engine.ProjectDir()
	}
	if err := c.mgr.PersistMeta(dir); err != nil {
		slog.Warn("wui:engine_delete:PersistMeta failed", "error", err)
	}
	var cleanupErr error
	if c.deleteSessions != nil {
		cleanupErr = c.deleteSessions(engineID)
		if cleanupErr != nil {
			slog.Warn("wui:engine_delete:session cleanup failed", "engine", engineID, "error", cleanupErr)
		}
	}
	// The cleanup receipt rides AFTER the fresh list/metadata push: the
	// client's scoped-error handler re-renders the picker from the last
	// engine_list it saw, so an error-first order would flash the deleted
	// row back before the fresh list removes it again.
	notifyCleanup := func() {
		if cleanupErr != nil {
			// %v, not %w: the frame is terminal text over the wire — no
			// consumer past the WS boundary can ever unwrap the chain.
			c.sendWS(buildScopedError(engineDeleteScope, fmt.Errorf("session cleanup failed: %v", cleanupErr)))
		}
	}

	if wasActive {
		// Remove already fell back to the newest remaining engine; the
		// switch pushes metadata (embedding the fresh engine list) and the
		// client follows the new active engine. Slots built directly by
		// tests can lack the fallback, so degrade to the bare list push.
		fallback := c.mgr.ActiveID()
		c.slotsMu.RLock()
		fallbackSlot := c.slots[fallback]
		c.slotsMu.RUnlock()
		if fallbackSlot != nil {
			c.switchEngine(fallback)
			notifyCleanup()
			return
		}
	}
	c.sendWS(c.buildEngineList())
	notifyCleanup()
}
