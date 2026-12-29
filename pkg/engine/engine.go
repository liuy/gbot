// Package engine implements the core agentic loop for gbot.
//
// Source reference: query.ts (~1730 lines), QueryEngine.ts
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	ctxbuild "github.com/liuy/gbot/pkg/context"
	"github.com/liuy/gbot/pkg/filehistory"
	"github.com/liuy/gbot/pkg/hooks"
	"github.com/liuy/gbot/pkg/llm"
	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/media"
	"github.com/liuy/gbot/pkg/permission"
	"github.com/liuy/gbot/pkg/skills"
	"github.com/liuy/gbot/pkg/tool"
	agenttool "github.com/liuy/gbot/pkg/tool/agent"
	mcpresource "github.com/liuy/gbot/pkg/tool/mcp"
	"github.com/liuy/gbot/pkg/tool/send"
	"github.com/liuy/gbot/pkg/tool/task"
	"github.com/liuy/gbot/pkg/tool/toolresult"
	"github.com/liuy/gbot/pkg/tool/toolsearch"
	"github.com/liuy/gbot/pkg/types"
	"github.com/liuy/gbot/pkg/utils"

	"github.com/liuy/gbot/pkg/memory/session"
	"github.com/liuy/gbot/pkg/memory/short"

	"github.com/liuy/gbot/pkg/engine/attachment"
)

// Compactor is the interface for auto-compact operations.
// The engine calls this when it detects token usage approaching limits
// (proactive) or when the API returns a context overflow error (reactive).
// TS align: autoCompact.ts + reactiveCompact.ts
type Compactor interface {
	Compact(ctx context.Context, messages []types.Message) (*short.CompactResult, error)
}

// PostTurnHook is called after each successful turn in the agentic loop.
// TS source: utils/hooks/postSamplingHooks.ts — PostSamplingHook.
// Only fires on the main engine (not sub-agents), and only when auto-compact
// is enabled (ContextWindow > 0), matching TS behavior where session memory
// depends on auto-compact.
type PostTurnHook func(ctx context.Context, messages []types.Message, currentTokens int, querySource string)

// TS auto-compact constants.
// Source: services/compact/autoCompact.ts
const (
	maxOutputTokensForSummary = 20_000 // MAX_OUTPUT_TOKENS_FOR_SUMMARY: reserve for compact output
	manualCompactBufferTokens = 3_000  // MANUAL_COMPACT_BUFFER_TOKENS: token-prune buffer

	// coalesceWindow is the time window for batching streaming deltas.
	// Matches TS's Ink 16ms render throttle effective rate.
	coalesceWindow = 100 * time.Millisecond

	stopReasonContextWindowExceeded = "model_context_window_exceeded"
	stopReasonMaxTokens             = "max_tokens"
	maxTokensRecoveryLimit          = 3
	// closeJoinTimeout bounds Close's wait for in-flight query goroutines;
	// a stuck goroutine must not hang Close (sequential session cleanup).
	closeJoinTimeout = 5 * time.Second

	// continuationPrompt is appended as a meta user message when stop_reason
	// signals truncated output. Source: TS query.ts:1226 — identical text.
	continuationPrompt = "Output token limit hit. Resume directly — no apology, no recap of what you were doing. Pick up mid-thought if that is where the cut happened. Break remaining work into smaller pieces."
)

// autoCompactBuffer returns the dynamic buffer for the auto-compact threshold.
// TS uses a fixed 13K, but that's too aggressive for small windows (50% of 30K).
// Dynamic: 7% of effectiveWindow, minimum 3K. At 200K window this ≈ 12.6K (≈ TS's 13K).
func autoCompactBuffer(effectiveWindow int) int {
	buf := max(effectiveWindow*7/100, 3000)
	return buf
}

// AutoCompactConfig configures auto-compact behavior.
// TS align: autoCompact.ts configuration
type AutoCompactConfig struct {
	// ContextWindow is the model's maximum context window in tokens.
	// If 0, proactive auto-compact is disabled.
	ContextWindow int
	// MaxConsecutiveFailures is the number of consecutive compact failures before
	// the circuit breaker trips and stops attempting proactive auto-compact. Default: 3.
	MaxConsecutiveFailures int
}

// subEngineSeq generates unique suffixes for sub-engine session IDs.
// Plan Issue 2: each sub-engine must have unique SessionID to isolate REPLTool sessions.
var subEngineSeq atomic.Int64

// Engine is the core agentic loop.
// Source: QueryEngine.ts — outer orchestrator + query.ts inner loop.
type Engine struct {
	provider           llm.Provider
	tools              map[string]tool.Tool
	toolOrder          []string
	toolsProvider      func() map[string]tool.Tool
	model              string
	maxTokens          int
	logger             *slog.Logger
	mu                 sync.RWMutex
	messages           []types.Message
	sessionID          string
	tokenBudget        int
	turnCount          int
	dispatcher         types.EventDispatcher
	workingDir         string // mutable — bash cd tracking updates it via setWorkingDir
	originalWorkingDir string // session-start dir, frozen at construction; spawn fallback when workingDir is deleted
	memoryDir          string // override for GetMemoryPath; empty = use workingDir-derived path
	attachments        *attachment.Queue
	reminderEngine     *attachment.ReminderEngine
	systemPrompt       *ctxbuild.SystemPrompt   // effective prompt: canonical base + transient memory block; swapped wholesale under mu (see SystemPrompt/SetSystemPromptSpec)
	basePrompt         *ctxbuild.SystemPrompt   // canonical prompt without the transient memory layer; the rollback target for session switches and the base promotions land on
	skillListing       string                   // formatted skill listing for /context breakdown
	agentDefs          []*types.AgentDefinition // agent definitions for /context breakdown
	queryActive        atomic.Int32             // atomic: 1 = query/turn loop running, 0 = idle
	// compacting covers ManualCompact's LLM call: the compactor rewrites
	// e.messages wholesale, so a turn loop spawned concurrently (queued-item
	// flush, direct Query) would race the rewrite. beginQueryIfIdle and
	// IsBusy both consult it so submissions queue instead.
	compacting       atomic.Bool
	queryStartMsgIdx int

	// Queued-message watermarks, guarded by mu. queuedMsgSeq counts reminder-
	// form user messages appended mid-turn; runTurns snapshots it into
	// queuedMsgSeen before each LLM call. seq != seen at the terminal exit
	// means a queued message arrived that no LLM call has observed yet, so the
	// loop must run one more turn to address it.
	queuedMsgSeq  uint64
	queuedMsgSeen uint64

	// activeCancel is the cancel function for the currently running query
	// or attachment processing. Protected by activeCancelMu.
	// Exposed via Abort() so TUI can cancel any active engine operation.
	//
	// activeGen is the ownership generation of activeCancel: each beginQuery
	// increments it, and exit cleanups only release state whose token still
	// matches. Without it, a finished query's exit defer can wipe the cancel
	// and busy flag a back-to-back successor just registered.
	activeCancelMu sync.Mutex
	activeCancel   context.CancelFunc
	activeGen      uint64
	// closing flips at the top of Close. Without it, the endQuery tail of a
	// cancelled query can still kick attachment processing (beginQueryIfIdle
	// sees idle, spawns, and the new cancel has no owner) — Close's join then
	// waits on work it can no longer cancel (observed: 12 close_join_timeout
	// warnings in one shuffled engine run).
	closing bool
	// queryWg tracks every goroutine this engine spawns that can reach the
	// turn loop or persistence (Query, RunSkill, attachment processing, exit
	// jobs). Close cancels them and then joins: an unjoined runTurns defer
	// calls PersistNewMessages → time.Now() after its test ended, racing
	// another test's time.Local write (observed as DATA RACE under shuffle).
	queryWg sync.WaitGroup

	// isSubagent is true for sub-agent engines created by AgentTool.
	// Sub-agents bypass token budget exhaustion checks, matching TS behavior
	// where agentId presence disables budget tracking.
	// Source: tokenBudget.ts:45-53 — checkTokenBudget skips when agentId is set.
	isSubagent bool

	// omitClaudeMd mirrors TS agentDefinition.omitClaudeMd: read-only agents
	// (Explore) drop CLAUDE.md from their user context. It lives on the engine
	// because the injection point is callLLM's per-request prepend rather than
	// RunAgent's message seeding, so the injector is the one that has to know.
	omitClaudeMd bool

	// userContextMap is the claudeMd/projectMd context, read from the
	// construction-time working dir and swapped wholesale by refreshContext.
	// Per-call re-reading followed bash `cd` and flipped the prepend on/off,
	// breaking the prompt-cache prefix on every flip, so the dir is never
	// re-resolved — only the files behind that one dir are re-read.
	//
	// Guarded by mu, and never mutated in place: readers take the reference
	// under RLock and iterate it unlocked, which is safe only because a
	// refresh assigns a fresh map instead of editing the live one.
	userContextMap map[string]string
	// contextRefresher rebuilds the two prompt-cache prefix halves (system
	// prompt + user context) from the construction-time dir. Injected by the
	// app layer; nil means "no refresh" — sub-engines and tests. Sub-engines
	// deliberately get none: a running sub-agent must not change instructions
	// mid-task, so it keeps the map NewSubEngine copied from its parent.
	// Guarded by mu, like the two fields it rewrites.
	contextRefresher func() (systemPrompt *ctxbuild.SystemPrompt, userContext map[string]string)

	// agentType is the sub-agent type (e.g. "General", "Explore", "Planner").
	// Empty for the main engine. Set by NewSubEngine from SubEngineOptions.AgentType.
	agentType string

	// maxTurns is the maximum number of agentic turns before stopping.
	// 0 means no limit — aligns with TS built-in agents (undefined maxTurns).
	maxTurns int

	// modelThinking maps model name → migrated six-value effort baseline
	// (from settings.json). Resolution order for the next request's effort:
	// thinkingOverride (explicit runtime choice) → modelThinking[model] →
	// "" (=auto). Unset models resolve to auto.
	modelThinking map[string]llm.Effort

	// thinkingOverride is the sticky runtime effort set via SetThinking
	// (/think, wui pill). Empty means "no override" — the per-model config
	// baseline applies and switches follow each model's configured value.
	thinkingOverride llm.Effort

	// inputModalities lists the input types the current model accepts
	// (e.g. ["text"], ["text", "image", "video"]). Initialized by New() from
	// Params.InputModalities (default ["text"], the most conservative value)
	// and updated by SetInputModalities on a /model switch. When "image"/"video"
	// is absent, callLLM strips media blocks before sending to avoid API errors
	// on text-only models.
	inputModalities []string

	// retryConfig controls retry behavior for stream-level failures.
	// nil means use llm.DefaultRetryConfig(). Tests can override for faster backoff.
	retryConfig *llm.RetryConfig

	// Auto-compact fields
	compactor                  Compactor
	autoCompactConfig          AutoCompactConfig
	consecutiveCompactFailures int

	// postTurnHooks are called after each successful agentic turn.
	// TS source: utils/hooks/postSamplingHooks.ts — postSamplingHooks array.
	// Session memory extraction registers here.
	postTurnHooks []PostTurnHook

	// sessionMemory manages background session notes extraction.
	// TS source: services/SessionMemory/sessionMemory.ts.
	// nil when session memory is disabled (auto-compact off or not configured).
	sessionMemory *session.SessionMemory

	// ContextTokens stores the context token count from the last API response.
	// Value = TotalInputTokens() + OutputTokens (input + cache + output of last turn).
	// Persisted to sessions table so resume can restore the exact value,
	// avoiding heuristic overestimation that triggers false compacts.
	// After compact, decremented by message delta (heuristic) and corrected
	// on next API response.
	ContextTokens int
	// contextOverhead is the learned request-shape overhead (system prompt,
	// tool schemas, skill listing, memory files) that real usage bills but
	// message-content estimation cannot see. Refreshed on every response;
	// guarded by calibMu. Transient by design — like the calibration ratios
	// it re-learns after the first post-restart response.
	contextOverhead int
	// contextOverheadSet marks contextOverhead as populated (learned from a
	// response or seeded from a usage anchor at compact time), so the seed
	// never clobbers a value — including a legitimate learned 0.
	contextOverheadSet bool

	// mcpRegistry manages MCP server connections and tool discovery.
	mcpRegistry *mcp.Registry

	// sharedDeps holds tool creation dependencies for recursive sub-engine
	// creation in RunAgent. Only set on the main engine; nil on sub-engines.
	sharedDeps *SharedDeps

	// skillReg provides skill lookup for RunSkill (slash command dispatch).
	skillReg *skills.Registry

	// hooks is the user-configurable lifecycle hooks system.
	// Nil when no hooks are configured.
	hooks *hooks.Hooks

	// turnToolNames records which tools were actually executed during the
	// current query (deduped). Reset at query start by runTurns, recorded by
	// each StreamingToolExecutor through SetToolNameRecorder, read by
	// runStopHook to fill HookInput.ToolNames for Stop matcher gating.
	// Dedicated mutex: recorders run on parallel tool goroutines while e.mu
	// is busy elsewhere; a private lock keeps the tool path deadlock-free.
	turnToolMu    sync.Mutex
	turnToolNames map[string]struct{}

	// agentMetaDepth tracks nesting depth for sub-agent rendering.
	// 0 = main engine, 1 = direct child, 2 = grandchild, etc.
	agentMetaDepth int

	// jobID is the enclosing background job's id when this engine runs
	// inside one ("" = none). Stamped onto the dispatcher meta and
	// inherited by deeper sync spawns.
	jobID string

	// onCloseFn is called during Close() so callers (main.go) can wire
	// session-scoped cleanup (e.g. REPL CleanSession) without Engine
	// knowing about REPLTool directly.
	onCloseFn func(sessionID string)

	// fileHistory tracks file backups for rewind/restore.
	// Set by TUI layer via SetFileHistory after session init.
	// Sub-engines share the same Tracker (sub-agent edits are also tracked).
	fileHistory *filehistory.Tracker

	// permissionChecker evaluates permission rules for tool invocations.
	// Nil when no permission rules are configured (default allow).
	// Source: permissionsLoader.ts — loadAllPermissionRulesFromDisk.
	permissionChecker permission.PermissionChecker

	// Per-engine coalescing buffers. emitEvent is reached from two
	// goroutines: the streaming loop (text/thinking/param deltas) and
	// tool execution workers (output deltas via doEmit). coalesceMu
	// serializes buffer access across both.
	coalesceMu     sync.Mutex
	textCoalesce   coalesceBuf
	thinkCoalesce  coalesceBuf
	paramCoalesce  toolDeltaCoalesce
	outputCoalesce toolDeltaCoalesce

	// window overrides coalesceWindow for testing. Zero = use default.
	window time.Duration

	// contentReplacementState tracks per-message tool result budget decisions
	// across turns for prompt cache stability.
	// TS: ContentReplacementState (toolResultStorage.ts:390-393)
	// contentReplacementMu serializes enforce (main turn writes) against clone
	// (background sub-engine spawns, e.g. sessionMemory.Extract): the maps are
	// plain, and concurrent iteration+write is a fatal runtime throw.
	// The pointer itself is write-once after New() — applyBudget's bare nil
	// check reads it outside the mutex and relies on that.
	contentReplacementMu    sync.Mutex
	contentReplacementState *toolresult.ContentReplacementState

	// taskList provides access to file-backed task storage for context injection.
	taskList *task.List

	// toolSearch tracks which deferred tools have been discovered via ToolSearch.
	// When ToolSearch is active (any deferred tools exist),
	// undiscovered deferred tools are omitted from the API request and listed by name
	// in a synthetic user message prefix.
	// Source: utils/toolSearch.ts — discoveredTools
	toolSearch *toolSearchState

	// recordWriter persists ContentReplacementRecords to transcript storage.
	// Set via SetRecordWriter after engine construction when the store is available.
	// TS: writeToTranscript callback in applyToolResultBudget (toolResultStorage.ts:924-936).
	recordWriter func([]toolresult.ContentReplacementRecord)

	// fileHistoryWriter persists fileHistory state after MakeSnapshot.
	// Set via SetFileHistoryWriter after engine construction when the store is available.
	fileHistoryWriter func(filehistory.FileHistoryState)

	// currentTurnMsgID is the UUID of the user message that started the current query.
	// Used by TrackEdit and MakeSnapshot so they consistently use the same messageID,
	// even though tool_result messages also have RoleUser and would confuse
	// a "find last user message" search.
	currentTurnMsgID string

	// Persistence fields — owned by Engine, set via SetStore.
	// TS align: QueryEngine.ts calls recordTranscript directly.
	store            *short.Store
	lastPersistedIdx int    // messages[:lastPersistedIdx] already persisted to store
	forkParentUUID   string // rewind sets this; next persist uses AppendMessagesWithForkPoint
	projectDir       string // working directory for workspace meta

	// engineID is the owning EngineManager ID. Default "main" for legacy single-engine
	// use; SetEngineID by EngineManager.Add when the engine is registered. Used to
	// bind sessions created via NewSession to their owning engine.
	engineID string

	// toolRefs holds the ToolRefs the engine's tools were built from. Zero-valued
	// (nil Reg) for engines not built via CreateTools + SetToolRefs. Stashed so
	// callers that need the mutable registry post-construction (e.g. main.go
	// registering WeChat-only tools on a restored engine) can reach it.
	toolRefs ToolRefs

	// senders routes Send tool calls to the connector that originated the
	// query. Keyed by source string set via WithSource on the Query ctx.
	// Empty for engines never given a FileSender (TUI main engine, WUI
	// engines, sub-engines).
	senders   map[string]send.FileSender
	sendersMu sync.RWMutex

	// calibrations holds per-model token-estimation calibration state
	// (token_calibration.go), keyed by providerName/model. Engine-local by
	// design: no global mutable state, sub-engines calibrate independently.
	// calibMu is a dedicated lock so estimation never competes with e.mu;
	// global order is e.mu → calibMu, never reversed.
	calibrations map[string]*tokenCalibration
	calibMu      sync.Mutex

	// specEstimateMemo caches the pure-spec half of the /context breakdown
	// (spec_estimate.go): single slot, atomic pointer swap, no lock — the
	// compute path may not hold e.mu (it reads modelKey). specEstimateComputes
	// counts misses for test observability.
	specEstimateMemo     atomic.Pointer[specEstimateEntry]
	specEstimateComputes atomic.Int64
}

// getWorkingDir returns the engine's current working directory.
// workingDir is mutable (bash cd tracking), so every read must hold e.mu —
// a stale unlocked read races with setWorkingDir from a tool goroutine.
func (e *Engine) getWorkingDir() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.workingDir
}

// setWorkingDir updates the engine's working directory after a tool observed
// a cwd change (bash cd tracking). Last-writer-wins under parallel tool
// calls, matching TS Shell.ts setCwd semantics.
func (e *Engine) setWorkingDir(dir string) {
	e.mu.Lock()
	e.workingDir = dir
	e.mu.Unlock()
}

// Params holds the constructor arguments for Engine.
type Params struct {
	Provider          llm.Provider
	ToolsProvider     func() map[string]tool.Tool // dynamic tool resolution — called each turn
	Model             string
	MaxTokens         int
	MaxTurns          int // 0 = no limit
	TokenBudget       int
	Logger            *slog.Logger
	Dispatcher        types.EventDispatcher
	Compactor         Compactor
	AutoCompact       AutoCompactConfig
	MCPRegistry       *mcp.Registry
	Hooks             *hooks.Hooks
	PermissionChecker permission.PermissionChecker
	WorkingDir        string     // working directory for file history snapshots
	TaskList          *task.List // file-backed task storage for context injection

	// ModelThinking holds per-model thinking-effort baselines keyed by model
	// name, migrated from config onto the six-value axis. Models not in the
	// map resolve to auto.
	ModelThinking map[string]llm.Effort

	// InputModalities lists the input types the model accepts (e.g. ["text"],
	// ["text","image","video"]). Empty defaults to ["text"] in New() — the
	// most conservative value, which strips image/video for text-only models.
	// Resolved from config.Provider.ResolveInput at engine creation.
	InputModalities []string

	// EngineID is the owning EngineManager ID. Defaults to "main" when empty.
	// Used to bind sessions created via NewSession to a specific engine.
	EngineID string
}

// QueryResult is the final result of a query.
type QueryResult struct {
	Messages   []types.Message
	Reply      string // text of the last assistant message, if any
	TurnCount  int
	TotalUsage types.Usage
	Error      error
}

// lastAssistantText returns the text content of the last assistant message
// in msgs, or empty string if there is none.
func lastAssistantText(msgs []types.Message) string {
	for _, msg := range slices.Backward(msgs) {
		if msg.Role != types.RoleAssistant {
			continue
		}
		var sb strings.Builder
		for _, block := range msg.Content {
			if block.Type == types.ContentTypeText {
				sb.WriteString(block.Text)
			}
		}
		return sb.String()
	}
	return ""
}

// New creates a new Engine.
func New(p *Params) *Engine {
	if p.MaxTokens == 0 {
		p.MaxTokens = 16000
	}
	if p.TokenBudget == 0 {
		p.TokenBudget = 200000
	}
	if p.Logger == nil {
		p.Logger = slog.Default()
	}

	// Resolve initial tools: prefer dynamic provider, fall back to static slice.
	toolsProvider := p.ToolsProvider
	toolMap := map[string]tool.Tool{}
	if toolsProvider != nil {
		toolMap = toolsProvider()
	}
	toolOrder := slices.Sorted(maps.Keys(toolMap))

	engineID := p.EngineID
	if engineID == "" {
		engineID = "main"
	}

	// inputModalities defaults to ["text"] — the most conservative value — so a
	// text-only model built without explicit modalities strips media before it
	// reaches the API. Callers override with config.Provider.ResolveInput.
	inputModalities := p.InputModalities
	if len(inputModalities) == 0 {
		inputModalities = []string{"text"}
	}

	// Each engine gets its own task list. Callers that inject via Params.TaskList
	// (the factory, tests) supply their own; engines built without a list (test
	// helpers) get a fresh one whose dir is resolved by setTaskDirForSession.
	taskList := p.TaskList
	if taskList == nil {
		taskList = task.NewList("")
	}

	// The bash tool falls back to os.Getwd() when Params.WorkingDir is empty,
	// so the deleted-cwd recovery fallback must use that same directory —
	// an empty fallback could never be spawned in.
	originalWorkingDir := p.WorkingDir
	if originalWorkingDir == "" {
		originalWorkingDir, _ = os.Getwd()
	}

	e := &Engine{
		provider:           p.Provider,
		tools:              toolMap,
		toolOrder:          toolOrder,
		toolsProvider:      toolsProvider,
		model:              p.Model,
		inputModalities:    inputModalities,
		maxTokens:          p.MaxTokens,
		logger:             p.Logger,
		tokenBudget:        p.TokenBudget,
		dispatcher:         p.Dispatcher,
		attachments:        &attachment.Queue{},
		reminderEngine:     attachment.NewReminderEngine(attachment.NewTaskReminderProvider()),
		maxTurns:           p.MaxTurns,
		compactor:          p.Compactor,
		autoCompactConfig:  p.AutoCompact,
		mcpRegistry:        p.MCPRegistry,
		hooks:              p.Hooks,
		permissionChecker:  p.PermissionChecker,
		workingDir:         p.WorkingDir,
		originalWorkingDir: originalWorkingDir,
		// p.WorkingDir only, not the os.Getwd() fallback: that fallback
		// serves bash-cwd recovery, and letting it drive the context read
		// injects the test-runner's repo CLAUDE.md into engines built
		// without an explicit dir.
		userContextMap:          ctxbuild.LoadContextFiles(p.WorkingDir),
		contentReplacementState: toolresult.NewContentReplacementState(),
		agentMetaDepth:          0,
		toolSearch:              newToolSearchState(),
		taskList:                taskList,
		modelThinking:           p.ModelThinking,
		engineID:                engineID,
		senders:                 make(map[string]send.FileSender),
		calibrations:            make(map[string]*tokenCalibration),
	}

	// Auto-create compactor from provider if not set. Compactor reads live
	// engine state (model/sessionID/contextWindow) at compact time.
	// Only auto-create when AutoCompact is explicitly configured (ContextWindow > 0).
	if e.compactor == nil && p.Provider != nil && p.AutoCompact.ContextWindow > 0 {
		e.compactor = NewAutoCompactor(e)
	}

	return e
}

// EnqueueAttachment adds an item to the attachment queue.
// Thread-safe: may be called from any goroutine.
// Mid-turn user prompts (query active, prompt mode, wrapOriginText's default
// branch) ride this same queue: the turn boundary drains them through
// appendQueuedUserMessage so the reminder-wrapped message lands at the
// sequence tail — after the completed assistant and its tool results. That
// keeps the visible time order true and leaves the live decode's KV prefix
// reusable for the follow-up request; an immediate append used to insert the
// message before the in-flight assistant(tool_use), forcing every later
// request to re-read the whole response. The seq watermark then makes the
// terminal unaddressed check run one more turn so the model answers them.
// Job/message origins run the same queue and persist in final form at the
// drain point (appendQueuedReminderMessage): inserted and persisted
// immediately with no seq bump — the notification is already visible to the
// next call in the same query, so it buys no extra turn.
//
// Known gap: prompts that bypass both drains persist in bare-text form and
// are wrapped only at assembly time. Two entry points: a prompt enqueued in
// the millisecond window between the last turn-boundary drain and endQuery,
// and — deliberately — an aborted query's queued messages, which the idle
// path (processAttachments) runs so they are answered rather than stranded;
// aborting is an explicit user action, so its bare-text persist is an
// accepted cost for keeping the message runnable.
func (e *Engine) EnqueueAttachment(item types.QueuedItem) {
	// Backstop only: every production caller passes a Priority explicitly
	// (PriorityNext, or PriorityLater for post-query work). The per-mode
	// split this replaces assigned the same value on both sides.
	if item.Priority == "" {
		item.Priority = types.PriorityNext
	}
	e.attachments.Enqueue(item)
	p := item.Value
	if len(p) > 80 {
		p = p[:80] + "..."
	}
	e.logger.Info("engine:attachment_enqueued", "mode", item.Mode, "priority", item.Priority, "value_preview", p)
	// Auto-process when idle: engine takes responsibility for draining
	// and running turns. TUI renders notifications when attachments are drained.
	e.startProcessAttachmentsIfIdle()
}

// isUserQueuedOrigin mirrors wrapOriginText's default branch: any origin
// outside the job family (including nil) wraps with the
// "user sent a new message" text, so exactly that set is attached in final
// reminder form at the turn boundary.
func isUserQueuedOrigin(origin *types.MessageOrigin) bool {
	if origin == nil {
		return true
	}
	switch origin.Kind {
	case types.OriginJob, types.OriginJobCommand, types.OriginMessage:
		return false
	}
	return true
}

// drainQueuedUserAttachments attaches mid-turn queued user messages at a turn
// boundary. Call it only once the assistant message is complete and its tool
// results are in history, so the tail append keeps time order and
// tool_use/tool_result pairing intact (queuedInsertIndex inside
// appendQueuedUserMessage stays as the pairing defense). The seq bump makes
// the terminal unaddressed check run one more turn so the model answers.
func (e *Engine) drainQueuedUserAttachments() {
	for _, item := range e.attachments.DrainIf(func(i types.QueuedItem) bool {
		return i.Mode == types.ItemModePrompt && isUserQueuedOrigin(i.Origin)
	}) {
		e.appendQueuedUserMessage(item)
	}
}

// appendQueuedUserMessage appends the reminder-wrapped user message to history
// (pairing-safe position), persists it (immediately when idle; mid-query the
// commit waits for runTurns' batch persists), and emits EventAttachment so UIs
// echo it. Content is byte-identical to what normalizeAttachmentForAPI built at
// request time for queued items — the cross-version prefix pin.
func (e *Engine) appendQueuedUserMessage(item types.QueuedItem) {
	content := item.Content
	if len(content) == 0 {
		content = []types.ContentBlock{types.NewTextBlock(item.Value)}
	}
	var textParts []string
	for _, b := range content {
		if b.Type == types.ContentTypeText {
			textParts = append(textParts, b.Text)
		}
	}
	msg := newQueuedMessage(item, buildReminderContent(content, item.Origin))

	e.insertQueuedMessage(msg, true)

	// The stored message must be an ordinary history message (no Attachment),
	// but the event copy carries the stub so existing TUI/WUI attachment
	// handlers render the original text instead of the envelope.
	eventMsg := msg
	eventMsg.Attachment = &types.Attachment{
		Type:       types.AttachmentTypeQueued,
		Prompt:     strings.Join(textParts, "\n"),
		SourceUUID: item.UUID,
		Mode:       types.ItemModePrompt,
		Origin:     item.Origin,
	}
	e.emitEvent(types.QueryEvent{Type: types.EventAttachment, Message: &eventMsg})
}

// queuedFinalContent builds the content a drained item is stored and sent
// with: the reminder envelope for job items, their own envelope verbatim for
// message and notification items. The origin inference mirrors
// normalizeAttachmentForAPI exactly — without it, the nil-origin job items
// legacy/hand-built enqueues carry would persist through wrapOriginText's
// default branch as user 插话 text.
func queuedFinalContent(item types.QueuedItem) []types.ContentBlock {
	content := item.Content
	if len(content) == 0 {
		content = []types.ContentBlock{types.NewTextBlock(item.Value)}
	}
	if item.Mode == types.ItemModeMessage || item.Mode == types.ItemModeNotification {
		return content // own single-layer envelope; never reminder-wrapped
	}
	origin := item.Origin
	if origin == nil && item.Mode == types.ItemModeJob {
		origin = &types.MessageOrigin{Kind: types.OriginJob}
	}
	return buildReminderContent(content, origin)
}

// newQueuedMessage builds the history message for a drained queued item: a
// plain user message with no flags. MessageType must be stamped — an
// unstamped row round-trips through the store metadata as "" (empty
// MetadataToJSON), so it would never reload as MessageTypeUser.
func newQueuedMessage(item types.QueuedItem, content []types.ContentBlock) types.Message {
	msg := types.Message{
		ID:          item.UUID,
		Role:        types.RoleUser,
		MessageType: types.MessageTypeUser,
		Content:     content,
		Timestamp:   item.Timestamp,
	}
	// A zero Timestamp marshals as a zero-year prefix in memory while the
	// store replaces it with time.Now() — the reloaded form would differ.
	if msg.Timestamp.IsZero() {
		msg.Timestamp = time.Now()
	}
	return msg
}

// insertQueuedMessage inserts msg at the pairing-safe index past the persist
// cursor. Persist is conditional on query ownership: while a query is active
// (a turn loop is running) the batch persist points runTurns already owns —
// the turn-boundary PersistNewMessages and the query-exit defer, both
// sweeping the uncommitted slice past the cursor — will commit this row, so
// an immediate persist here would only race them. Idle, no turn loop will
// run for this row, so it persists here immediately.
// bumpSeq drives the terminal unaddressed check: a user message that arrived
// after the last LLM call needs one more turn to be answered; job/message
// notifications are already visible to the next call in the same query, so
// they must not bump (a bump would buy a redundant LLM turn).
func (e *Engine) insertQueuedMessage(msg types.Message, bumpSeq bool) {
	e.mu.Lock()
	// Clamp to the persist cursor: a crash-recovered session can carry an
	// unpaired trailing assistant from BEFORE the cursor (markAllPersisted
	// set it to len on load); an index below the cursor would drop the
	// queued message from the uncommitted slice and it would never persist.
	idx := max(queuedInsertIndex(e.messages), e.lastPersistedIdx)
	e.messages = slices.Insert(e.messages, idx, msg)
	if bumpSeq {
		e.queuedMsgSeq++
	}
	idle := e.queryActive.Load() == 0
	e.mu.Unlock()

	if idle {
		e.PersistNewMessages()
	}
}

// appendQueuedReminderMessage persists a drained job/message item as its
// final-form history message: inserted at the pairing-safe index, persisted
// immediately only when the engine is idle (mid-query the commit waits for
// runTurns' batch persists), no seq bump (a bump would buy a redundant LLM
// turn — the notification is already visible to the next call in the same
// query), persisted bytes untouched. EventAttachment fires with an event-copy
// stub so TUI/WUI insert the row live; the stored message stays a plain user
// message for history replay.
// item.IsMeta is deliberately ignored — its only consumer was the ephemeral
// attachment message's FlagMeta, which the wui history filter drops; the
// persisted row must be a plain user message to stay renderable.
func (e *Engine) appendQueuedReminderMessage(item types.QueuedItem) {
	msg := newQueuedMessage(item, queuedFinalContent(item))
	e.insertQueuedMessage(msg, false)
	var text strings.Builder
	for _, b := range msg.Content {
		if b.Type == types.ContentTypeText {
			text.WriteString(b.Text)
		}
	}
	eventMsg := msg
	eventMsg.Attachment = &types.Attachment{
		Type:       types.AttachmentTypeQueued,
		Prompt:     text.String(),
		SourceUUID: item.UUID,
		Mode:       item.Mode,
		Origin:     item.Origin,
	}
	e.emitEvent(types.QueryEvent{Type: types.EventAttachment, Message: &eventMsg})
}

// appendDrainedItem appends ONE drained item in its channel's form and
// returns the attachment message it produced (prompt mode only, nil
// otherwise — reminder events fire inside appendQueuedReminderMessage, and
// cron-origin prompt items fire inside appendQueuedUserMessage, which also
// persists their envelope; human-origin prompt events stay at the call
// sites). Shared by the turn-boundary drain and processAttachments so the
// two cannot drift. All four ItemModes are covered by the branches: prompt
// goes through createAttachmentMessages below (unless cron-origin); job,
// message and notification persist in their own final form.
func (e *Engine) appendDrainedItem(item types.QueuedItem) *types.Message {
	if item.Mode == types.ItemModePrompt {
		// Cron fires are system-originated, not user input: they take the
		// queued-message final form (appendQueuedUserMessage — the same
		// construction the stranded-fire path uses), so the store keeps the
		// envelope bytes and a reload replays the fire as the reminder row
		// instead of a plain user bubble. The attachment row's prompt-mode
		// persist would strip the envelope and store the bare prompt.
		if item.Origin != nil && item.Origin.Kind == types.OriginCron {
			e.appendQueuedUserMessage(item)
			return nil
		}
		msgs := e.createAttachmentMessages([]types.QueuedItem{item})
		if len(msgs) == 0 {
			return nil
		}
		e.appendMessage(msgs[0])
		return &msgs[0]
	}
	// Non-prompt items (job/message/notification) persist in their own final
	// form instead of becoming ephemeral attachment messages — stored bytes
	// must equal the assembled wire bytes or the prompt-cache prefix diverges
	// across restarts.
	e.appendQueuedReminderMessage(item)
	return nil
}

// queuedInsertIndex returns the history index at which an queued message
// may be inserted without breaking tool_use/tool_result adjacency: before the
// last assistant message holding tool_use blocks that have no tool_result
// yet (a tool is executing — its result will be appended at the end and must
// directly follow that assistant). len(messages) otherwise (plain append).
// Must be called with e.mu held.
func queuedInsertIndex(messages []types.Message) int {
	paired := make(map[string]bool)
	for _, m := range messages {
		if m.Role != types.RoleUser {
			continue
		}
		for _, b := range m.Content {
			if b.Type == types.ContentTypeToolResult {
				paired[b.ToolUseID] = true
			}
		}
	}
	for i, message := range slices.Backward(messages) {
		if message.Role != types.RoleAssistant {
			continue
		}
		for _, b := range message.Content {
			if b.Type == types.ContentTypeToolUse && !paired[b.ID] {
				return i
			}
		}
		// No unpaired tool_use in this assistant — keep scanning older ones,
		// though an older unpaired assistant behind newer messages cannot
		// exist in practice (results append before the next turn starts).
	}
	return len(messages)
}

// RemoveAttachment removes a queued attachment by UUID. No-op if uuid is empty
// or the item is no longer queued (already drained).
// Source: TS messageQueueManager popAllEditable — popped items must be removed
// from the queue so they are never drained as a turn.
func (e *Engine) RemoveAttachment(uuid string) bool {
	if uuid == "" {
		return false
	}
	if e.attachments.RemoveByUUID(uuid) {
		e.logger.Info("engine:attachment_removed", "uuid", uuid)
		return true
	}
	return false
}

// PendingAttachments exposes queued items for the WUI connector to restore on
// takeover. Does not drain.
func (e *Engine) PendingAttachments() []types.QueuedItem {
	return e.attachments.Snapshot()
}

// Abort cancels the currently active query or attachment processing.
// Safe to call from any goroutine; no-op if nothing is active.
func (e *Engine) Abort() {
	e.activeCancelMu.Lock()
	defer e.activeCancelMu.Unlock()
	if e.activeCancel != nil {
		e.logger.Info("engine:abort_entered")
		e.activeCancel()
		e.activeCancel = nil
		e.logger.Info("engine:abort_cancel_returned")
	} else {
		e.logger.Info("engine:abort_noop_no_active_cancel")
	}
}

// beginQuery registers cancel for Abort and marks the engine busy,
// returning an ownership token (monotonic generation).
func (e *Engine) beginQuery(cancel context.CancelFunc) uint64 {
	e.activeCancelMu.Lock()
	defer e.activeCancelMu.Unlock()
	return e.beginLocked(cancel)
}

// beginQueryIfIdle is the conditional counterpart of beginQuery: it starts
// only when the engine is idle, with the check and the registration in one
// atomic section. startProcessAttachmentsIfIdle uses this so two concurrent
// kicks cannot both observe idle and double-spawn attachment processing.
// Unconditional callers (Query and friends) must NOT use this — a new query
// always takes over, by design.
func (e *Engine) beginQueryIfIdle(cancel context.CancelFunc) (uint64, bool) {
	e.activeCancelMu.Lock()
	defer e.activeCancelMu.Unlock()
	// Atomic read: processAttachments' public-entry path writes this flag
	// outside the mutex, so the lock alone does not order this read.
	if e.queryActive.Load() != 0 || e.compacting.Load() {
		return 0, false
	}
	tok := e.beginLocked(cancel)
	if tok == 0 {
		return 0, false
	}
	return tok, true
}

// beginLocked mutates the active-query state; caller must hold activeCancelMu.
// Token 0 means "engine is closing" — callers must not spawn the goroutine.
func (e *Engine) beginLocked(cancel context.CancelFunc) uint64 {
	if e.closing {
		return 0
	}
	e.activeGen++
	e.activeCancel = cancel
	e.queryActive.Store(1)
	return e.activeGen
}

// endQuery releases query ownership unless a newer query has taken over —
// a stale goroutine's cleanup must not clobber the new owner's cancel/flag.
// The attachment kick runs after unlock: startProcessAttachmentsIfIdle
// re-enters beginQuery, and the mutex is not reentrant.
func (e *Engine) endQuery(token uint64) {
	e.activeCancelMu.Lock()
	if token == 0 || token != e.activeGen {
		e.activeCancelMu.Unlock()
		return
	}
	e.activeCancel = nil
	e.queryActive.Store(0)
	e.activeCancelMu.Unlock()
	e.startProcessAttachmentsIfIdle()
}

// beginCompact marks the engine busy for a manual compact unless a query,
// attachment run, or another compact is active. Check and set share the
// activeCancelMu critical section with beginQueryIfIdle so a compact cannot
// slip past a kick that just saw idle, and vice versa.
func (e *Engine) beginCompact() bool {
	e.activeCancelMu.Lock()
	defer e.activeCancelMu.Unlock()
	if e.queryActive.Load() != 0 || e.compacting.Load() {
		return false
	}
	e.compacting.Store(true)
	return true
}

// endCompact releases the compact-busy mark and kicks the queued-item flush,
// mirroring endQuery: clear under the lock, kick after. Anything enqueued
// during the compact then runs against post-compact history instead of
// stranding until the next query.
func (e *Engine) endCompact() {
	e.activeCancelMu.Lock()
	e.compacting.Store(false)
	e.activeCancelMu.Unlock()
	e.startProcessAttachmentsIfIdle()
}

// Query executes the agentic loop for a user message.
// Source: query.ts:queryLoop() — the while(true) agentic loop.
func (e *Engine) Query(ctx context.Context, userMessage string, systemPrompt string) {
	ctx, cancel := context.WithCancel(ctx)
	token := e.beginQuery(cancel)
	if token == 0 {
		cancel()
		e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: errors.New("engine: query on closed engine")})
		return
	}
	e.goRun(func() {
		defer e.endQuery(token)
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				slog.Error("engine: panic in queryLoop", "error", r, "stack", string(debug.Stack()))
				e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: fmt.Errorf("internal error: %v", r)})
			}
		}()
		e.queryLoop(ctx, userMessage, systemPrompt)
	})
}

// ProcessAttachments drains pending attachments and runs the turn loop.
// Public API for callers that need to explicitly trigger attachment processing.
// Registers no cancel (Abort does not target it), so its run carries no
// ownership token — processAttachments manages only the busy flag for it.
func (e *Engine) ProcessAttachments(ctx context.Context, systemPrompt string) {
	e.goRun(func() { e.processAttachments(ctx, 0, systemPrompt) })
}

// SetSharedDeps injects the tool creation dependencies for RunAgent.
// Called by main.go after engine construction. Only the main engine needs this.
func (e *Engine) SetSharedDeps(deps *SharedDeps) {
	e.sharedDeps = deps
}

// SetToolRefs records the ToolRefs the engine's tools were built from. Called
// by factory wiring (main.go / engineFactory) right after CreateTools so the
// mutable registry is reachable post-construction.
func (e *Engine) SetToolRefs(refs ToolRefs) {
	e.toolRefs = refs
}

// ToolRefs returns the ToolRefs stashed by SetToolRefs. Reg may be nil if
// SetToolRefs was never called. Used by callers that need to register
// additional tools on an already-built engine (e.g. main.go registering the
// WeChat-only Send tool on a restored engine).
func (e *Engine) ToolRefs() ToolRefs {
	return e.toolRefs
}

// RunAgent creates a sub-engine and executes a sub-agent synchronously.
// This is the unified sub-agent execution entry point — used by AgentTool,
// SkillTool (fork path), and RunSkill (slash command dispatch).
// Implements agent.SubagentEngine.
// Mirrors TS runAgent(): one function that handles all sub-agent execution.
func (e *Engine) RunAgent(ctx context.Context, opts agenttool.AgentOpts) (*types.SubQueryResult, error) {
	if e.sharedDeps == nil {
		return nil, fmt.Errorf("engine: RunAgent called but sharedDeps is nil (sub-engines cannot spawn sub-agents)")
	}

	startTime := time.Now()

	// Resolve agent type
	agentType := opts.AgentType
	if agentType == "" {
		agentType = "General"
	}

	agentDef, err := agenttool.GetAgentDefinition(agentType)
	if err != nil {
		return nil, fmt.Errorf("unknown agent type %q: %w", agentType, err)
	}

	// Model semantics: ""/"inherit" = parent's provider+model; anything else
	// must be "provider/model". A bare name used to pass through ResolveTier's
	// default fallback as a composite string the parent provider rejected
	// per-request (10-retry backoff storm, 2026-10-19 incident); hard-fail
	// instead so the bad value and its source surface immediately.
	// Resolved before tool filtering/MCP so a bad value never starts an MCP
	// server first.
	model := opts.Model
	if model == "" {
		model = agentDef.Model
	}
	var subProvider llm.Provider
	if model == "" || model == "inherit" {
		model = ""
	} else {
		if _, _, ok := strings.Cut(model, "/"); !ok {
			return nil, fmt.Errorf("agent %q: invalid model %q: must be %q or %q", agentType, model, "inherit", "provider/model")
		}
		if e.sharedDeps.Cfg == nil {
			return nil, fmt.Errorf("agent %q: cannot resolve model %q: no config on shared deps", agentType, model)
		}
		cfgProv, bare, err := e.sharedDeps.Cfg.ResolveModelByName(model)
		if err != nil {
			return nil, fmt.Errorf("agent %q: invalid model %q: %w", agentType, model, err)
		}
		prov, ok := e.sharedDeps.Providers[cfgProv.Name]
		if !ok {
			return nil, fmt.Errorf("agent %q: model %q: provider %q has no live provider instance", agentType, model, cfgProv.Name)
		}
		subProvider, model = prov, bare
	}

	// Filter tools from parent engine's tool set by agent definition.
	// e.tools may be nil in tests where the engine isn't fully initialized;
	// ResolveAgentTools handles nil/empty safely (returns empty map).
	parentTools := e.tools
	if parentTools == nil {
		parentTools = make(map[string]tool.Tool)
	}
	filteredTools := agenttool.ResolveAgentTools(parentTools, agentDef)
	filteredTools = agenttool.FilterMCPToolsForAgent(filteredTools, agentDef.RequiredMcpServers)

	// Agent-specific MCP servers (from agentDef.McpServersRaw)
	if len(agentDef.McpServersRaw) > 0 && opts.McpConnect != nil {
		mcpResult, mcpErr := opts.McpConnect(ctx, "agent-"+agentType, agentDef.McpServersRaw)
		if mcpErr != nil {
			slog.Warn("agent MCP connect failed", "agent", agentType, "error", mcpErr)
		}
		if mcpResult != nil {
			if mcpResult.Cleanup != nil {
				defer func() {
					if cerr := mcpResult.Cleanup(); cerr != nil {
						slog.Warn("agent MCP cleanup failed", "agent", agentType, "error", cerr)
					}
				}()
			}
			maps.Copy(filteredTools, mcpResult.Tools)
		}
	}

	// Skill allowedTools override
	if len(opts.AllowedTools) > 0 {
		restricted := make(map[string]tool.Tool, len(opts.AllowedTools))
		for _, name := range opts.AllowedTools {
			if t, ok := filteredTools[name]; ok {
				restricted[name] = t
			}
		}
		filteredTools = restricted
	}

	// Agent cwd override (TS AgentTool input `cwd`): everything the sub-agent
	// touches — prompt env block, tool set, shell cwd — resolves under it.
	// Empty means inherit.
	subWorkingDir := e.sharedDeps.WorkingDir
	if opts.Cwd != "" {
		subWorkingDir = opts.Cwd
	}

	// Build system prompt (if not pre-built)
	systemPrompt := opts.SystemPrompt
	if systemPrompt == "" {
		basePrompt := agentDef.SystemPrompt()
		systemPrompt = agenttool.EnhanceSystemPrompt(basePrompt, filteredTools, subWorkingDir, model)
	}

	// Build user context messages
	userCtxMsgs := opts.UserContextMessages

	// Skill preloading
	if len(agentDef.Skills) > 0 && e.sharedDeps.SkillReg != nil {
		allSkills := e.sharedDeps.SkillReg.GetAllSkills()
		resolved := agenttool.ResolveSkillNames(agentDef.Skills, allSkills, agentType)
		skillMsgs := agenttool.BuildSkillMessages(resolved)
		userCtxMsgs = append(userCtxMsgs, skillMsgs...)
	}

	// ---- Sub-engine creation ----

	// Per-call copy: CreateTools takes SharedDeps by value, so the cwd
	// override reaches the sub-agent's tools without mutating the deps shared
	// by every engine (a grandchild re-reads e.sharedDeps, not this copy).
	subDeps := *e.sharedDeps
	subDeps.WorkingDir = subWorkingDir
	// Session-root binding (bash/job side; the Agent side is re-pointed below
	// via SetRegistry): every sidechain engine shares the session root's
	// registries so background jobs stay visible/stoppable in the root's job
	// view, while remaining isolated across slots. ToolRefs stay private —
	// WireEngine wires the sub's own notification sink into them.
	subRefs := CreateTools(subDeps, e.taskList, WithSessionRootRefs(&e.toolRefs))

	if e.sharedDeps.McpReg != nil {
		for _, dt := range e.sharedDeps.McpReg.GetTools() {
			subRefs.Reg.MustRegister(NewMCPTool(dt, e.sharedDeps.McpReg))
		}
	}

	subTools := subRefs.Reg.ToolMap()
	// Filter fresh sub-tools to match the agent-filtered tool set
	if len(filteredTools) > 0 {
		filtered := make(map[string]tool.Tool, len(filteredTools))
		for name := range filteredTools {
			if t, ok := subTools[name]; ok {
				filtered[name] = t
			}
		}
		subTools = filtered
	}

	// MaxTurns: caller override takes precedence over agentDef default.
	maxTurns := agentDef.MaxTurns
	if opts.MaxTurns > 0 {
		maxTurns = opts.MaxTurns
	}

	// opts.AgentID is the registry id spawnBackground set for background
	// spawns — the job id the wui panel routes events by. Sync spawns ("")
	// inherit the spawning engine's ambient job id so grandchildren of a
	// background job address its feed.
	jobID := opts.AgentID
	if jobID == "" {
		jobID = e.jobID
	}

	subEng := e.NewSubEngine(SubEngineOptions{
		Tools:           subTools,
		SystemPrompt:    systemPrompt,
		MaxTurns:        maxTurns,
		Model:           model,
		ParentToolUseID: opts.ParentToolUseID,
		AgentType:       agentType,
		WorkingDir:      opts.Cwd,
		JobID:           jobID,
	})

	// Stamped after construction because only RunAgent has the agent definition
	// in hand; callLLM reads it to decide whether CLAUDE.md belongs in the
	// request's user context.
	subEng.omitClaudeMd = agentDef.OmitClaudeMd

	// A "provider/model" spawn keeps the parent's provider at construction
	// (NewSubEngine has no provider parameter); swap it here so the sub-agent
	// talks to the resolved provider while everything else stays shared.
	if subProvider != nil {
		subEng.SetProvider(subProvider)
	}

	WireEngine(subEng, subRefs, e.sharedDeps.McpReg)

	// The sub's cron Manager (sessionOnly) starts when the sub creates a
	// session task and must die with the run. Stop via subRefs — NOT
	// subEng.toolRefs, which aliases THIS engine's refs: stopping the alias
	// would kill the session's scheduler. Stop is idempotent; no-op when the
	// sub never started it.
	if subRefs.Cron != nil {
		defer subRefs.Cron.Stop()
	}

	// Root-table routing: the sub's Agent tool is re-pointed at THIS engine's
	// table, so every background spawn by this sub — at any depth — lands in
	// the session root's table at spawn time and resolves through the root
	// engine's manager entry (NewSubEngine inherits toolRefs, so the
	// executor's Agent tool IS the session root's at every depth). Assembly
	// contract: RunAgent requires a fully assembled engine (CreateTools /
	// WireEngine shape — CreateTools injects the Agent tool's registry
	// unconditionally); bare test engines are built by the test helper
	// newRunAgentEngine (engine_test.go) which supplies the same shape.
	subRefs.Agent.SetRegistry(e.toolRefs.Agent.Registry())

	// Messaging identity: ALWAYS set — background agents address as their
	// own registry id (opts.AgentID), sync subs fall back to this engine's
	// id (NewSubEngine never sets engineID, so subEng.EngineID() is empty).
	// The same id feeds the sub's Agent tool so grandchildren identity lines
	// name a resolvable sender. A sync sub self-rejects messaging its own
	// parent engine — intended: it IS that engine's context, and any queued
	// delivery would only be read after the sub returns.
	selfID := opts.AgentID
	if selfID == "" {
		selfID = e.EngineID()
	}
	subRefs.Message.SetSelfID(selfID)
	subRefs.Agent.SetEngineID(selfID)
	// The sub-engine is live and deliverable from this point on. No
	// AgentID != "" guard: AttachSink is a documented no-op for unknown ids,
	// which is exactly the sync-sub case ("" is never registered). The sink
	// goes into the spawning engine's own table — the registry the bg spawn
	// was created in, handed over via opts.
	if opts.Registry != nil {
		opts.Registry.AttachSink(opts.AgentID, subEng)
	}
	// Fire SubagentStart hook
	if e.sharedDeps.Hooks != nil {
		hookInput := &hooks.HookInput{
			HookEventName: "SubagentStart",
			AgentID:       subEng.SessionID(),
			AgentType:     agentType,
			// subEng already holds "override or parent live dir"; the parent's
			// sharedDeps.WorkingDir is the session-frozen dir and would hide the
			// override from the hook.
			Cwd: subEng.getWorkingDir(),
		}
		// RunAgent executes on the parent engine, so the dispatch pins the
		// parent's REPL — the sub-agent's lifecycle hooks share the parent
		// engine's hook session.
		for _, r := range e.sharedDeps.Hooks.SubagentStart(e.jsHookCtx(ctx), hookInput) {
			if r.AdditionalContext != "" {
				userCtxMsgs = append(userCtxMsgs, types.NewUserMessage(
					[]types.ContentBlock{types.NewTextBlock(r.AdditionalContext)},
				))
			}
		}
	}

	// Assemble messages
	messages := userCtxMsgs
	if opts.Prompt != "" {
		messages = append(messages, types.NewUserMessage(
			[]types.ContentBlock{types.NewTextBlock(opts.Prompt)},
		))
	}
	if len(opts.ForkMessages) > 0 {
		messages = append(opts.ForkMessages, messages...)
	}

	// Execute. TS has one sub-agent entry point: runAgent.ts:373 builds
	// initialMessages and runAgent.ts:748 always calls query({messages:
	// initialMessages}). The removed synchronous fallback was Go-only, and it
	// was the only route by which a sub-engine could emit EventQueryStart into
	// the parent hub — the WeChat connector resets its per-query stat counters
	// on that event, so a sub-agent spawn would blank the parent's stat line.
	result := subEng.RunForkedQuery(ctx, messages, systemPrompt)

	if result.Error != nil {
		if ctx.Err() != nil {
			result.Error = nil
		}
	}

	if result.Error != nil {
		return nil, result.Error
	}

	toolUseCount := agenttool.CountToolUses(result.Messages)

	// Sub-agent was cancelled and produced no real assistant content. The
	// engine's autoRewind path skipped mutating messages (correctly), so
	// FinalizeResult would fall through to "(agent completed with no text
	// output)" — losing the cancellation signal in the parent's tool_result.
	// Synthesize the interrupt result here, reusing the same predicate as
	// appendInlineInterruptMessage so the two definitions cannot diverge.
	if ctx.Err() != nil {
		lastUserIdx := utils.LastSelectableUserMessageIndex(result.Messages)
		if lastUserIdx < 0 || utils.MessagesAfterAreOnlySynthetic(result.Messages, lastUserIdx) {
			return &types.SubQueryResult{
				AgentType:         agentType,
				Content:           "(agent interrupted by user)",
				TotalDurationMs:   time.Since(startTime).Milliseconds(),
				TotalTokens:       result.TotalUsage.InputTokens + result.TotalUsage.OutputTokens,
				TotalToolUseCount: toolUseCount,
			}, nil
		}
	}
	return agenttool.FinalizeResult(result.Messages, agentType, startTime, result.TotalUsage, toolUseCount), nil
}

// SetSkillRegistry injects the skill registry for slash command dispatch.
func (e *Engine) SetSkillRegistry(reg *skills.Registry) {
	e.skillReg = reg
}

// RunSkill dispatches a skill invoked via slash command (/skill-name args).
// Mirrors TS processSlashCommand: TUI intercepts /skill-name, engine looks up
// the skill, and either runs it inline (content → user message → runTurns) or
// forks it (→ RunAgent → sub-engine). Streaming events flow normally so TUI
// rendering works identically to a regular query.
func (e *Engine) RunSkill(ctx context.Context, skillName, args, systemPrompt string) {
	ctx, cancel := context.WithCancel(ctx)
	token := e.beginQuery(cancel)
	if token == 0 {
		cancel()
		e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: errors.New("engine: skill on closed engine")})
		return
	}
	e.goRun(func() {
		defer e.endQuery(token)
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				slog.Error("engine: panic in RunSkill", "error", r, "stack", string(debug.Stack()))
				e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: fmt.Errorf("internal error: %v", r)})
			}
		}()

		if e.skillReg == nil {
			e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: fmt.Errorf("skill registry not configured")})
			return
		}

		cmd := e.skillReg.FindSkill(skillName)
		if cmd == nil {
			e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: fmt.Errorf("unknown skill: %s", skillName)})
			return
		}

		content := skills.SubstituteArguments(cmd.Content, args, skills.ArgNames(cmd), true)
		content = strings.ReplaceAll(content, "${SKILL_DIR}", cmd.SourceDir)
		e.skillReg.AddInvokedSkill(skillName, string(cmd.Source)+":"+skillName, content, "")

		slog.Info("engine: running skill", "name", skillName, "context", cmd.Context)

		if cmd.Context == "fork" || cmd.Context == "new" {
			// Emit QueryStart first so TUI creates the assistant message
			// placeholder. Tool events need an assistant message to attach to.
			userMsg := types.NewUserMessage(
				[]types.ContentBlock{types.NewTextBlock("/" + skillName)},
			)
			e.snapshotQueryStart()
			e.currentTurnMsgID = userMsg.ID
			e.appendMessage(userMsg)
			e.emitEvent(types.QueryEvent{Type: types.EventQueryStart, Message: &userMsg, Model: e.model})

			// Virtual tool card for sub-agent events (like Compact).
			forkToolID := "skill-fork-" + uuid.New().String()[:8]
			e.emitEvent(types.QueryEvent{
				Type: types.EventToolStart,
				ToolUse: &types.ToolUseEvent{
					ID:      forkToolID,
					Name:    "Skill",
					Summary: skillName,
				},
			})
			e.emitEvent(types.QueryEvent{
				Type:    types.EventToolRun,
				ToolUse: &types.ToolUseEvent{ID: forkToolID, Name: "Skill"},
			})

			result, runErr := e.RunAgent(ctx, agenttool.AgentOpts{
				Prompt:          content,
				AgentType:       cmd.AgentType,
				Model:           cmd.Model,
				ParentToolUseID: forkToolID,
			})

			resultText := "Skill execution completed"
			if runErr == nil && result != nil && result.Content != "" {
				resultText = result.Content
			}

			e.emitEvent(types.QueryEvent{
				Type: types.EventToolEnd,
				ToolResult: &types.ToolResultEvent{
					ToolUseID:     forkToolID,
					DisplayOutput: resultText,
					IsError:       runErr != nil,
				},
			})

			if runErr != nil {
				e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: runErr})
				return
			}
			// Sub-agent result is already shown via the virtual tool card.
			// Append it as an assistant message context, then run the main loop.
			skillResultMsg := types.NewUserMessage(
				[]types.ContentBlock{types.NewTextBlock("Skill \"" + skillName + "\" completed.\n\n" + resultText)},
			)
			skillResultMsg.Flags = types.FlagMeta
			e.appendMessage(skillResultMsg)
			e.runTurns(ctx, systemPrompt)
		} else {
			// Inline skill: skill content becomes the user message directly.
			userMsg := types.NewUserMessage([]types.ContentBlock{types.NewTextBlock(content)})
			e.snapshotQueryStart()
			e.currentTurnMsgID = userMsg.ID
			e.appendMessage(userMsg)
			e.emitEvent(types.QueryEvent{Type: types.EventQueryStart, Message: &userMsg, Model: e.model})
			e.runTurns(ctx, systemPrompt)
		}
	})
}

// startProcessAttachmentsIfIdle checks whether the attachment queue has items
// and the engine is idle, then spawns a processAttachments goroutine.
// The context is registered as activeCancel so Abort() can cancel it.
// No timeout — processAttachments runs the same agentic loop as Query,
// which may take arbitrarily long (complex tool use, sub-agents).
func (e *Engine) startProcessAttachmentsIfIdle() {
	// Read through the getter: refreshContext swaps the prompt from the query
	// goroutine, and this kick runs on whatever goroutine enqueued the item.
	systemPrompt := e.SystemPrompt()
	if systemPrompt == "" {
		return
	}
	if e.attachments.Len() == 0 {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	token, ok := e.beginQueryIfIdle(cancel)
	if !ok {
		cancel() // release the WithCancel resources; someone else is running
		return
	}
	e.goRun(func() {
		defer cancel()
		e.processAttachments(ctx, token, systemPrompt)
	})
}

// processAttachments is the internal implementation shared by EnqueueAttachment
// auto-processing and the public ProcessAttachments API. token comes from
// beginQuery when this run registered a cancel (the startProcessAttachmentsIfIdle
// path); 0 for the public entry, which registers no cancel and therefore owns
// neither the cancel handle nor its cleanup — only the busy flag.
// Emits EventQueryStart (gated !isSubagent) before the drain frames.
func (e *Engine) processAttachments(ctx context.Context, token uint64, systemPrompt string) {
	if token == 0 {
		e.queryActive.Store(1)
	}
	defer func() {
		if token == 0 {
			e.queryActive.Store(0)
			e.startProcessAttachmentsIfIdle()
			return
		}
		e.endQuery(token)
	}()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("engine: panic in processAttachments", "error", r, "stack", string(debug.Stack()))
			e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: fmt.Errorf("internal error: %v", r)})
		}
	}()
	pendingItems := e.attachments.DrainAll()
	if len(pendingItems) == 0 {
		return
	}
	var attMsgs []types.Message
	// Snapshot before the drain appends the reminder/attachment rows, so
	// queryStartMsgIdx marks the last user-side row: buildHistory's
	// msgs[:idx+1] then admits the drained user rows but excludes the
	// in-flight assistant row the snapshot streams — the same boundary a
	// normal query gets by snapshotting before appendMessage. Snapshotting
	// after the drain (the old placement) pointed the +1 at the assistant
	// row instead, so a fresh client rendered it from both history and
	// snapshot. This also refreshes the stale prior-query idx before
	// runTurns, keeping committed turns in buildHistory.
	e.snapshotQueryStart()
	// The drain batch is one logical query — post-query-end triggers are new
	// queries, matching TS idle input re-entering query() — so the run opens
	// with query_start before any drain frame. Message stays nil: the drained
	// rows already reach consumers via their EventAttachment frames and no
	// consumer renders the payload. Sub-engines are excluded because WeChat's
	// query_start reset is not Agent-filtered — a tagged start would blank the
	// parent query's stat line.
	if !e.isSubagent {
		e.emitEvent(types.QueryEvent{Type: types.EventQueryStart, Model: e.model})
	}
	for i := range pendingItems {
		// nil return = reminder item (job/message) or cron-origin prompt
		// (envelope-persisted): the event already fired inside the append* helper.
		if m := e.appendDrainedItem(pendingItems[i]); m != nil {
			attMsgs = append(attMsgs, *m)
		}
	}
	for i := range attMsgs {
		e.emitEvent(types.QueryEvent{
			Type:    types.EventAttachment,
			Message: &attMsgs[i],
		})
	}
	e.runTurns(ctx, systemPrompt)
}

// createAttachmentMessages converts drained items to attachment messages.
// TS source: attachments.ts:1046 — getQueuedCommandAttachments
//   - attachments.ts:3201 — createAttachmentMessage
func (e *Engine) createAttachmentMessages(items []types.QueuedItem) []types.Message {
	var msgs []types.Message
	for _, item := range items {
		if item.Mode != types.ItemModePrompt && item.Mode != types.ItemModeJob {
			continue
		}
		attachment := types.Attachment{
			Type:       types.AttachmentTypeQueued,
			Prompt:     item.Value,
			SourceUUID: item.UUID,
			Mode:       item.Mode,
			Origin:     item.Origin,
			IsMeta:     item.IsMeta,
		}
		isMeta := item.Mode == types.ItemModeJob || item.IsMeta
		msg := types.Message{
			ID:          item.UUID,
			Role:        types.RoleUser,
			MessageType: types.MessageTypeAttachment,
			Content: func() []types.ContentBlock {
				if len(item.Content) > 0 {
					return item.Content
				}
				return []types.ContentBlock{types.NewTextBlock(item.Value)}
			}(),
			Attachment: &attachment,
			Timestamp:  item.Timestamp,
		}
		if isMeta {
			msg.Flags |= types.FlagMeta
		}
		msgs = append(msgs, msg)
	}
	return msgs
}

// wrapOriginText prepends context-appropriate text based on message origin.
// TS source: messages.ts:5496-5512 — wrapCommandText
func wrapOriginText(raw string, origin *types.MessageOrigin) string {
	switch {
	case origin != nil && origin.Kind == types.OriginJobCommand:
		return "A background command completed:\n" + raw
	case origin != nil && origin.Kind == types.OriginMessage:
		return raw
	case origin != nil && origin.Kind == types.OriginJob:
		return "A background agent completed a job:\n" + raw
	case origin != nil && origin.Kind == types.OriginCron:
		return "A scheduled cron task fired:\n" + raw
	default:
		return "The user sent a new message while you were working:\n" + raw +
			"\n\nIMPORTANT: After completing your current task, you MUST address the user's message above. Do not ignore it."
	}
}

// buildReminderContent produces the API content for a queued item: all text
// blocks joined into one system-reminder-wrapped line, non-text blocks
// (image, document) riding along verbatim so attachments queued mid-stream
// survive the API hop. TS filters to image blocks only; gbot's queued items
// can also carry document reference blocks, so every non-text block passes.
// Value-only items reach here with Content=[text(Value)] (createAttachmentMessages
// fallback / appendQueuedUserMessage fallback), which joins to the same wrapped
// string the string-prompt branch produced. Shared by normalizeAttachmentForAPI
// (assembly) and appendQueuedUserMessage (persist-in-final-form) — one builder so
// both paths cannot drift apart.
func buildReminderContent(content []types.ContentBlock, origin *types.MessageOrigin) []types.ContentBlock {
	var textParts []string
	var nonText []types.ContentBlock
	for _, b := range content {
		if b.Type == types.ContentTypeText {
			textParts = append(textParts, b.Text)
		} else {
			nonText = append(nonText, b)
		}
	}
	out := make([]types.ContentBlock, 0, len(nonText)+1)
	out = append(out,
		types.NewTextBlock("<system-reminder>\n"+wrapOriginText(strings.Join(textParts, "\n"), origin)+"\n</system-reminder>"))
	return append(out, nonText...)
}

// normalizeAttachmentForAPI converts an attachment message to API format.
// TS source: messages.ts:3739-3796 — normalizeAttachmentForAPI case 'queued_command'
func normalizeAttachmentForAPI(msg types.Message) types.Message {
	att := msg.Attachment

	// Resolve origin: explicit > inferred from mode
	origin := att.Origin
	if origin == nil && att.Mode == types.ItemModeJob {
		origin = &types.MessageOrigin{Kind: types.OriginJob}
	}

	isMeta := origin != nil || att.IsMeta

	result := types.Message{
		ID:      att.SourceUUID,
		Role:    types.RoleUser,
		Content: buildReminderContent(msg.Content, origin),
	}
	if isMeta {
		result.Flags |= types.FlagMeta
	}
	return result
}

// coalesceBuf holds a per-event-type coalescing buffer.
// Access serialized by Engine.coalesceMu (see emitEvent).
type coalesceBuf struct {
	buf       strings.Builder
	lastFlush time.Time
}

// write appends text to the buffer. If the coalesce window has expired
// since the last flush, it calls onFlush first to drain accumulated data.
func (c *coalesceBuf) write(text string, window time.Duration, onFlush func()) {
	if !c.lastFlush.IsZero() && time.Since(c.lastFlush) >= window {
		onFlush()
	}
	c.buf.WriteString(text)
	if c.lastFlush.IsZero() {
		c.lastFlush = time.Now()
	}
}

// flush drains the buffer and calls dispatch with the accumulated text.
func (c *coalesceBuf) flush(dispatch func(string)) {
	if c.buf.Len() == 0 {
		return
	}
	text := c.buf.String()
	c.buf.Reset()
	c.lastFlush = time.Now()
	dispatch(text)
}

// toolDeltaCoalesce coalesces tool streaming deltas (tool_param_delta,
// tool_output_delta) per tool_use_id. Unlike coalesceBuf, it maintains a
// separate buffer per id because multiple tool calls can stream concurrently.
// meta preserves the last metadata payload per id so flush can reconstruct
// full events (Name/Summary/classification for params, nothing extra for
// output yet) instead of just the accumulated text. agents preserves the last
// Agent tag per id so flush can re-attach it — the root engine has no
// taggedDispatcher, so without this the tag set by emitters dies at the
// coalesce boundary (sub-engines re-tag upstream; root-engine bash job
// deltas never get a second chance).
type toolDeltaCoalesce struct {
	bufs      map[string]*strings.Builder
	meta      map[string]any
	order     []string // first-seen id order: flush must not depend on map iteration
	agents    map[string]*types.AgentMeta
	lastFlush time.Time
}

func (t *toolDeltaCoalesce) write(id, text string, meta any, window time.Duration, onFlush func()) {
	if !t.lastFlush.IsZero() && time.Since(t.lastFlush) >= window {
		onFlush()
	}
	if t.bufs == nil {
		t.bufs = make(map[string]*strings.Builder)
		t.meta = make(map[string]any)
		t.agents = make(map[string]*types.AgentMeta)
	}
	b := t.bufs[id]
	if b == nil {
		b = &strings.Builder{}
		t.bufs[id] = b
		t.order = append(t.order, id)
	}
	b.WriteString(text)
	if meta != nil {
		t.meta[id] = meta
	}
	if t.lastFlush.IsZero() {
		t.lastFlush = time.Now()
	}
}

// replace buffers text as the id's sole content — output deltas carry window
// snapshots, not fragments, so the coalesced flush must replay only the
// newest window; appending would splice the previous window's tail into the
// next one (duplicate lines on fast output). Param deltas stay on write:
// those payloads ARE fragments. agent is re-attached by flush: the root
// engine dispatches straight to the hub (no taggedDispatcher upstream),
// so this map is the only carrier of the tag across the coalesce window.
func (t *toolDeltaCoalesce) replace(id, text string, meta any, agent *types.AgentMeta, window time.Duration, onFlush func()) {
	if !t.lastFlush.IsZero() && time.Since(t.lastFlush) >= window {
		onFlush()
	}
	if t.bufs == nil {
		t.bufs = make(map[string]*strings.Builder)
		t.meta = make(map[string]any)
		t.agents = make(map[string]*types.AgentMeta)
	}
	b := t.bufs[id]
	if b == nil {
		b = &strings.Builder{}
		t.bufs[id] = b
		t.order = append(t.order, id)
	}
	b.Reset()
	b.WriteString(text)
	if meta != nil {
		t.meta[id] = meta
	}
	if agent != nil {
		t.agents[id] = agent
	}
	if t.lastFlush.IsZero() {
		t.lastFlush = time.Now()
	}
}

func (t *toolDeltaCoalesce) flush(dispatch func(id, text string, meta any, agent *types.AgentMeta)) {
	for _, id := range t.order {
		// order and bufs are written together in write()/replace(), so every id
		// here has a builder; only the empty-buffer case is a real skip.
		b := t.bufs[id]
		if b.Len() == 0 {
			continue
		}
		dispatch(id, b.String(), t.meta[id], t.agents[id])
	}
	t.bufs = nil
	t.meta = nil
	t.order = nil
	t.agents = nil
	t.lastFlush = time.Now()
}

// emitEvent sends an event via the dispatcher (Hub).
// Streaming deltas (text_delta, thinking_delta) are buffered per-engine and
// coalesced to reduce channel writes. Non-delta events flush pending buffers
// first to preserve ordering. coalesceMu serializes buffer access because
// emitEvent is called from both the streaming loop and tool worker goroutines.
func (e *Engine) emitEvent(event types.QueryEvent) {
	if e.dispatcher == nil {
		return
	}

	event.SessionID = e.sessionID

	e.coalesceMu.Lock()
	defer e.coalesceMu.Unlock()

	switch event.Type {
	case types.EventTextDelta:
		e.textCoalesce.write(event.Text, e.effectiveWindow(), e.flushTextBuf)
		return

	case types.EventThinkingDelta:
		if event.Thinking != nil && event.Thinking.Text != "" {
			e.thinkCoalesce.write(event.Thinking.Text, e.effectiveWindow(), e.flushThinkBuf)
		}
		return

	case types.EventToolParamDelta:
		if event.PartialInput != nil && event.PartialInput.Delta != "" {
			e.paramCoalesce.write(event.PartialInput.ID, event.PartialInput.Delta, event.PartialInput, e.effectiveWindow(), e.flushParamBuf)
		} else if event.PartialInput != nil && event.PartialInput.Summary != "" {
			e.dispatcher.Dispatch(event)
		}
		return

	case types.EventToolOutputDelta:
		if event.ToolResult != nil && event.ToolResult.DisplayOutput != "" {
			// Output deltas are window snapshots: replace keeps the buffer at
			// the newest window; Agent rides the agents map because the root
			// engine has no re-tag layer upstream of this flush.
			e.outputCoalesce.replace(event.ToolResult.ToolUseID, event.ToolResult.DisplayOutput, event.ToolResult, event.Agent, e.effectiveWindow(), e.flushOutputBuf)
		}
		return
	}

	// Non-delta event: flush all buffers first to preserve ordering
	e.flushBufs()
	e.dispatcher.Dispatch(event)
}

func (e *Engine) effectiveWindow() time.Duration {
	if e.window > 0 {
		return e.window
	}
	return coalesceWindow
}

func (e *Engine) flushBufs() {
	e.flushTextBuf()
	e.flushThinkBuf()
	e.flushParamBuf()
	e.flushOutputBuf()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func (e *Engine) flushTextBuf() {
	e.textCoalesce.flush(func(text string) {
		slog.Info("engine:flush_text", "agent", e.agentType, "len", len(text), "preview", truncate(text, 40))
		// Token estimate computed once per coalesced flush so every consumer
		// (TUI, wui) shares one source instead of re-estimating locally.
		// Lock chain here is coalesceMu (emitEvent, deferred) → e.mu.RLock
		// (modelKey reads provider/model) → calibMu (ratiosFor); the
		// e.mu → calibMu segment matches the global order (see Engine
		// field docs), and no path takes calibMu then coalesceMu.
		e.dispatcher.Dispatch(types.QueryEvent{Type: types.EventTextDelta, Text: text, Tokens: e.EstimateTokensCalibrated(text)})
	})
}

func (e *Engine) flushThinkBuf() {
	e.thinkCoalesce.flush(func(text string) {
		slog.Info("engine:flush_think", "agent", e.agentType, "len", len(text), "preview", truncate(text, 40))
		// Same coalesceMu → e.mu.RLock → calibMu chain as flushTextBuf.
		e.dispatcher.Dispatch(types.QueryEvent{
			Type:     types.EventThinkingDelta,
			Thinking: &types.ThinkingEvent{Text: text},
			Tokens:   e.EstimateTokensCalibrated(text),
		})
	})
}

func (e *Engine) flushParamBuf() {
	e.paramCoalesce.flush(func(id, text string, meta any, _ *types.AgentMeta) {
		pi := &types.PartialInputEvent{
			ID:    id,
			Delta: text,
		}
		if m, ok := meta.(*types.PartialInputEvent); ok {
			pi.Name = m.Name
			pi.Summary = m.Summary
		}
		// Same coalesceMu → e.mu.RLock → calibMu chain as flushTextBuf.
		e.dispatcher.Dispatch(types.QueryEvent{
			Type:         types.EventToolParamDelta,
			PartialInput: pi,
			Tokens:       e.EstimateTokensCalibrated(text),
		})
	})
}

func (e *Engine) flushOutputBuf() {
	e.outputCoalesce.flush(func(id, text string, meta any, agent *types.AgentMeta) {
		tr := &types.ToolResultEvent{
			ToolUseID:     id,
			DisplayOutput: text,
		}
		if m, ok := meta.(*types.ToolResultEvent); ok {
			tr.IsError = m.IsError
			tr.IsBackground = m.IsBackground
		}
		e.dispatcher.Dispatch(types.QueryEvent{
			Type:       types.EventToolOutputDelta,
			Agent:      agent,
			ToolResult: tr,
		})
	})
}

// queryLoop is the main agentic loop.
// Source: query.ts — the while(true) loop with 28 stages.
func (e *Engine) queryLoop(ctx context.Context, userMessage string, systemPrompt string) QueryResult {
	return e.queryLoopWithContent(ctx,
		[]types.ContentBlock{types.NewTextBlock(userMessage)}, systemPrompt)
}

// queryLoopWithContent is the shared body of queryLoop / QueryWithContent
// (and the test-only syncQueryWithContent). It assembles a user Message from the given content blocks,
// appends it, emits EventQueryStart (so subscribers render the assembled
// message, including any image blocks), and runs the turn loop.
func (e *Engine) queryLoopWithContent(ctx context.Context, content []types.ContentBlock, systemPrompt string) QueryResult {
	userMsg := types.NewUserMessage(content)
	e.snapshotQueryStart()
	e.currentTurnMsgID = userMsg.ID
	e.appendMessage(userMsg)
	e.emitEvent(types.QueryEvent{Type: types.EventQueryStart, Message: &userMsg, Model: e.model})

	return e.runTurns(ctx, systemPrompt)
}

// snapshotExitState captures the fields runTurns reads after emitting
// EventQueryEnd. Subscribers may start the next query on receiving that
// event — its appendMessage takes the write lock — so bare field reads on
// the exit path race with it.
// No clone: exit paths only read the slice header (len), and async callers
// discard the result. Element reads here would race with
// appendInlineInterruptMessage's in-place mutation.
func (e *Engine) snapshotExitState() (msgs []types.Message, turns int) {
	e.mu.RLock()
	msgs = e.messages
	turns = e.turnCount
	e.mu.RUnlock()
	return msgs, turns
}

// runTurns executes the agentic turn loop. Shared by queryLoop (normal path)
// and RunForkedQuery (fork agent path).
//
// Locking contract: e.mu only guarantees memory safety. A caller rewriting
// e.messages (SetMessages/Rewind) while a query is in flight leaves the loop
// reading a stale reference — semantics undefined, tracked as a follow-up.
func (e *Engine) runTurns(ctx context.Context, systemPrompt string) QueryResult {
	e.resetTurnTools()
	var totalUsage types.Usage
	// Per-phase wall-clock accumulators (milliseconds) for latency triage.
	// Filled during the loop, logged in the deferred query_summary.
	queryStart := time.Now()
	var llmTotalMs, toolTotalMs, snapshotTotalMs int64
	// Persist messages on every exit path (success, abort, error).
	// Prevents message loss when the user aborts mid-query — successful
	// turns must survive a restart.
	defer func() {
		if !e.isSubagent {
			e.PersistNewMessages()
		}
	}()
	// Exit-path trace: pairs with the PersistNewMessages defer so a query
	// whose messages never reach the DB can be attributed to a specific
	// return path in gbot.log.
	defer func() {
		if r := recover(); r != nil {
			e.logger.Error("engine:runTurns_panic", "panic", r, "stack", string(debug.Stack()))
			panic(r)
		}
		msgs, turns := e.snapshotExitState()
		e.logger.Info("engine:runTurns_exit",
			"engine_id", e.engineID,
			"session", fmt.Sprintf("%.8s", e.sessionID),
			"store_nil", e.store == nil,
			"messages", len(msgs),
			"turns", turns,
		)
	}()
	// Log query summary on every exit path.
	defer func() {
		// Always log; even when tokens are 0 we want the latency breakdown.
		total := totalUsage.InputTokens + totalUsage.CacheReadInputTokens + totalUsage.CacheCreationInputTokens
		cacheStatus := "miss"
		if totalUsage.CacheReadInputTokens > 0 && total > 0 {
			pct := totalUsage.CacheReadInputTokens * 100 / total
			cacheStatus = fmt.Sprintf("hit %d%%", pct)
		} else if totalUsage.CacheCreationInputTokens > 0 {
			cacheStatus = "warm"
		}
		e.mu.RLock()
		turns := e.turnCount
		e.mu.RUnlock()
		e.logger.Info("engine:query_summary",
			"input", totalUsage.InputTokens,
			"output", totalUsage.OutputTokens,
			"cache_read", totalUsage.CacheReadInputTokens,
			"cache_creation", totalUsage.CacheCreationInputTokens,
			"turns", turns,
			"cache", cacheStatus,
			"wall_ms", time.Since(queryStart).Milliseconds(),
			"llm_ms", llmTotalMs,
			"tools_ms", toolTotalMs,
			"snapshot_ms", snapshotTotalMs,
		)
	}()

	// Crash window: get the query's user message to the DB before any LLM
	// spend. TS align: QueryEngine.ts:451 awaits the user message write ahead
	// of the query loop, so a kill right after submit loses nothing.
	if !e.isSubagent && e.store != nil && e.sessionID != "" {
		e.PersistNewMessages()
	}

	// MakeSnapshot BEFORE the tool loop — aligned with TS QueryEngine.ts:641-654.
	// TS calls fileHistoryMakeSnapshot before the ask() loop, so the snapshot
	// captures pre-edit state. Rewind can then restore files to before edits.
	if e.fileHistory != nil && e.currentTurnMsgID != "" && !e.isSubagent {
		snapStart := time.Now()
		if err := e.fileHistory.MakeSnapshot(e.currentTurnMsgID); err != nil {
			e.logger.Error("engine:make_snapshot_failed", "err", err)
		} else {
			snapDur := time.Since(snapStart)
			snapshotTotalMs += snapDur.Milliseconds()
			slog.Info("engine:make_snapshot", "msgID", e.currentTurnMsgID, "trackedFiles", len(e.fileHistory.State().TrackedFiles), "snapshots", len(e.fileHistory.State().Snapshots), "dur_ms", snapDur.Milliseconds())
			if e.fileHistoryWriter != nil {
				e.fileHistoryWriter(e.fileHistory.State())
			}
		}
	}

	reactiveCompactDone := false
	contextWindowRecoveryDone := false
	maxTokensRecoveryCount := 0

	for e.maxTurns == 0 || e.turnCount < e.maxTurns {
		compactSucceeded := false

		// Stage 4: Loop-top abort check.
		// Source: query.ts — context cancellation check at loop top.
		if err := ShouldAbort(ctx, "streaming"); err != nil {
			e.appendInlineInterruptMessage()
			e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: err})
			msgs, _ := e.snapshotExitState()
			return QueryResult{
				Messages: msgs,
				Error:    err,
			}
		}

		// Pre-turn auto-compact: check before API call, like TS.
		// Uses ContextTokens from previous turn (set after API response).
		if e.shouldAutoCompact() {
			compactID := "compact-auto-" + uuid.New().String()[:8]
			e.emitEvent(types.QueryEvent{
				Type: types.EventToolStart,
				ToolUse: &types.ToolUseEvent{
					ID:      compactID,
					Name:    "Compact",
					Summary: "Compacting conversation...",
				},
			})
			e.emitEvent(types.QueryEvent{
				Type:    types.EventToolRun,
				ToolUse: &types.ToolUseEvent{ID: compactID, Name: "Compact"},
			})
			e.fireCompactHooks(ctx, "auto", "pre")
			result, compactErr := e.runCompact(ctx)
			if compactErr != nil {
				e.emitEvent(types.QueryEvent{
					Type: types.EventToolEnd,
					ToolResult: &types.ToolResultEvent{
						ToolUseID:     compactID,
						DisplayOutput: fmt.Sprintf("Compact failed: %v", compactErr),
						IsError:       true,
					},
				})
				e.mu.Lock()
				e.consecutiveCompactFailures++
				failures := e.consecutiveCompactFailures
				e.mu.Unlock()
				e.logger.Warn("pre-turn auto-compact failed",
					"error", compactErr,
					"consecutiveFailures", failures)
			} else {
				// Only count as success if compact actually reduced tokens.
				// AutoCompactor can return a no-op result (BeforeTokens == AfterTokens)
				// when head messages have no extractable text.
				if result.BeforeTokens > result.AfterTokens {
					compactSucceeded = true
				}
				e.mu.Lock()
				if compactSucceeded {
					e.consecutiveCompactFailures = 0
				} else {
					e.consecutiveCompactFailures++
				}
				e.mu.Unlock()
				e.emitEvent(types.QueryEvent{
					Type: types.EventToolParamDelta,
					PartialInput: &types.PartialInputEvent{
						ID:      compactID,
						Summary: CompactSummaryLine(result),
					},
				})
				e.emitEvent(types.QueryEvent{
					Type: types.EventToolEnd,
					ToolResult: &types.ToolResultEvent{
						ToolUseID:     compactID,
						DisplayOutput: FormatCompactOutput(result),
					},
				})
				e.logger.Info("pre-turn auto-compact succeeded",
					"messages", len(result.Messages))
				e.fireCompactHooks(ctx, "auto", "post")
				// Deliberately not inside fireCompactHooks: it returns early
				// when no hooks are configured.
				// callLLM is handed the parameter, not the field, so the
				// refreshed prompt has to replace it — otherwise the rest of
				// this query sends new CLAUDE.md over the old system prompt.
				if e.refreshContext() {
					systemPrompt = e.SystemPrompt()
				}
			}
		}

		// Token-based pruning: when auto-compact failed and context is oversized,
		// try clearing old compactable tool result content as last resort.
		// gbot equivalent of TS Cached Microcompact (which uses Anthropic cache_editing).
		if !e.isSubagent && !compactSucceeded && e.autoCompactConfig.ContextWindow > 0 {
			if pruned := e.maybeTokenPrune(); pruned != nil {
				e.logger.Info("engine:token_prune",
					"cleared", pruned.Cleared,
					"tokens_saved", pruned.TokensSaved)
				e.mu.Lock()
				e.ContextTokens -= pruned.TokensSaved
				if e.ContextTokens < 0 {
					e.ContextTokens = 0
				}
				e.mu.Unlock()
			}
		}

		// Stage 14-15: API call streaming loop.
		// The estimate rides on turn_start so the ↑input counter moves before
		// the provider answers; history at this point already carries what
		// this turn sends (the query's user message, prior turns' tool
		// results), so it can never describe the previous turn.
		// Sub-agents compute it too and the value is simply unused: both
		// clients drop agent-tagged turn_start events before reading the
		// estimate, so the filter sits on the consumer side, not here.
		e.emitEvent(types.QueryEvent{Type: types.EventTurnStart, InputEstimate: e.currentInputTokens()})

		// Watermark: everything appended to history so far is about to be
		// observed by this LLM call. An queued message arriving afterwards
		// bumps seq past seen, which the terminal path reads to decide
		// whether one more turn must run so the message is addressed.
		e.mu.Lock()
		e.queuedMsgSeen = e.queuedMsgSeq
		e.mu.Unlock()

		llmStart := time.Now()
		resp, streamingExecutor, err := e.callLLMWithRetry(ctx, systemPrompt)
		llmTotalMs += time.Since(llmStart).Milliseconds()
		if err != nil {
			// Abort check: if ctx was cancelled during callLLM, return *AbortError
			// with inline interrupt message. This handles the common case where
			// the user presses Escape during streaming (text, thinking, or tool_use).
			if abortErr := ShouldAbort(ctx, "streaming"); abortErr != nil {
				e.appendInlineInterruptMessage()
				e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: abortErr, Usage: &types.UsageEvent{
					InputTokens:              totalUsage.InputTokens,
					OutputTokens:             totalUsage.OutputTokens,
					CacheReadInputTokens:     totalUsage.CacheReadInputTokens,
					CacheCreationInputTokens: totalUsage.CacheCreationInputTokens,
				}})
				msgs, turns := e.snapshotExitState()
				return QueryResult{
					Messages:   msgs,
					TurnCount:  turns,
					TotalUsage: totalUsage,
					Error:      abortErr,
				}
			}
			// Reactive compact: try compact + retry on context overflow.
			// TS align: query.ts:1119-1175 — reactiveCompact.tryReactiveCompact()
			if e.compactor != nil && llm.IsContextOverflow(err) && !reactiveCompactDone {
				// Recursion guard: compact/session_memory forked agents
				// must not retry on overflow — they'd deadlock.
				src := e.querySource()
				if src != QuerySourceCompact && src != QuerySourceSessionMemory {
					compactID := "compact-reactive-" + uuid.New().String()[:8]
					e.emitEvent(types.QueryEvent{
						Type: types.EventToolStart,
						ToolUse: &types.ToolUseEvent{
							ID:      compactID,
							Name:    "Compact",
							Summary: "Compacting after context overflow...",
						},
					})
					e.emitEvent(types.QueryEvent{
						Type:    types.EventToolRun,
						ToolUse: &types.ToolUseEvent{ID: compactID, Name: "Compact"},
					})
					e.fireCompactHooks(ctx, "auto", "pre")
					result, compactErr := e.runCompact(ctx)
					if compactErr == nil {
						e.fireCompactHooks(ctx, "auto", "post")
						// The new summary already cost the cache prefix, so any
						// miss from re-reading the head here rides on that miss.
						if e.refreshContext() {
							// callLLM is handed the parameter, not the field.
							systemPrompt = e.SystemPrompt()
						}
						e.emitEvent(types.QueryEvent{
							Type: types.EventToolParamDelta,
							PartialInput: &types.PartialInputEvent{
								ID:      compactID,
								Summary: CompactSummaryLine(result),
							},
						})
						e.emitEvent(types.QueryEvent{
							Type: types.EventToolEnd,
							ToolResult: &types.ToolResultEvent{
								ToolUseID:     compactID,
								DisplayOutput: FormatCompactOutput(result),
							},
						})
						reactiveCompactDone = true
						e.logger.Info("reactive auto-compact succeeded, retrying")
						continue
					}
					e.emitEvent(types.QueryEvent{
						Type: types.EventToolEnd,
						ToolResult: &types.ToolResultEvent{
							ToolUseID:     compactID,
							DisplayOutput: fmt.Sprintf("Compact failed: %v", compactErr),
							IsError:       true,
						},
					})
					e.logger.Warn("reactive auto-compact failed", "error", compactErr)
				}
			}

			// Stage 15.5: Abort check after reactive compact attempt.
			// If ctx was cancelled during compact, return *AbortError instead
			// of the original API error (overflow, rate limit, etc.).
			if abortErr := ShouldAbort(ctx, "streaming"); abortErr != nil {
				e.appendInlineInterruptMessage()
				e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: abortErr})
				msgs, turns := e.snapshotExitState()
				return QueryResult{
					Messages:   msgs,
					TurnCount:  turns,
					TotalUsage: totalUsage,
					Error:      abortErr,
				}
			}

			// Stage 16: Error handling — all errors are terminal here.
			// Retry is handled by callLLMWithRetry (stream-level only).
			e.logger.Error("callLLM error (terminal)", "error", err, "turn", e.turnCount)
			// Persist the failure as a flagged assistant message (TS
			// createAssistantAPIErrorMessage / isApiErrorMessage): without it
			// a restart shows a lone user query, and the next turn's model
			// has no idea the request failed. Visible on purpose.
			// FormatLLMError sanitizes (no raw URLs/IPs) and already
			// prefixes APIError with "API Error 429: ..." — prepend only
			// when missing so the durable marker never doubles.
			errText := llm.FormatLLMError(err)
			if !strings.HasPrefix(errText, "API Error") {
				errText = "API Error: " + errText
			}
			errMsg := types.NewAssistantMessage([]types.ContentBlock{
				types.NewTextBlock(errText),
			})
			errMsg.Flags |= types.FlagAPIError
			e.appendMessage(errMsg)
			// TS query.ts:1259-1265: an API-error turn skips normal stop
			// hooks (the model never produced a response — a blocking Stop
			// hook would loop error→hook→retry→error) and fires the
			// dedicated StopFailure hooks instead, fire-and-forget so the
			// error return never waits on notification scripts.
			if e.hooks != nil {
				input := &hooks.HookInput{
					HookEventName: string(hooks.HookStopFailure),
					SessionID:     e.sessionID,
					Reason:        errText,
					Cwd:           e.getWorkingDir(),
				}
				// Deliberately not goRun-tracked: the hook runs under
				// context.Background() and cannot be cancelled by Close;
				// joining it would stall Close (sequential session cleanup
				// would pay the join cap per engine). Fire-and-forget by design.
				go func() {
					// runAsyncHook precedent: a panicking hook executor must
					// never take down the engine goroutine.
					defer func() {
						if r := recover(); r != nil {
							e.logger.Error("StopFailure hook panic", "panic", r)
						}
					}()
					e.hooks.StopFailure(e.jsHookCtx(context.Background()), input)
				}()
			}
			e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: err})
			errMsgs, _ := e.snapshotExitState()
			return QueryResult{
				Messages: errMsgs,
				Error:    err,
			}
		}

		// Accumulate usage
		if resp.Usage != nil {
			totalUsage.InputTokens += resp.Usage.InputTokens
			totalUsage.OutputTokens += resp.Usage.OutputTokens
			totalUsage.CacheReadInputTokens += resp.Usage.CacheReadInputTokens
			totalUsage.CacheCreationInputTokens += resp.Usage.CacheCreationInputTokens
			// Store context size estimate for currentInputTokens().
			// API InputTokens is non-cached input only; TotalInputTokens()
			// adds cache read/creation. OutputTokens included because the
			// response will be part of the next request context.
			// Aligns with TS tokenCountWithEstimation (input + output).
			e.mu.Lock()
			e.ContextTokens = resp.Usage.TotalInputTokens() + resp.Usage.OutputTokens
			e.mu.Unlock()
			e.persistContextTokens()
		}

		// Add assistant message to history
		e.appendMessage(*resp)
		// Calibration observation: the usage just landed on a message that is
		// now in history — exactly the anchor point the differential
		// observation needs (token_calibration.go).
		e.recordCalibrationObservation(resp)
		e.recordContextOverhead(resp)

		// Populate conversation history on the executor so tools
		// (e.g. Agent tool) can access the full parent conversation.
		if streamingExecutor != nil {
			e.mu.RLock()
			execMsgs := e.messages
			e.mu.RUnlock()
			streamingExecutor.SetMessages(execMsgs)

			// Stage 18: Post-streaming abort check.
			// Source: query.ts:1015-1029 — consume getRemainingResults or yieldMissingToolResultBlocks.
			// appendInlineInterruptMessage now also generates synthetic tool_results.
			if err := ShouldAbort(ctx, "streaming"); err != nil {
				e.appendInlineInterruptMessage()
				streamingExecutor.Discard()
				e.emitEvent(types.QueryEvent{Type: types.EventTurnEnd})
				e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: err, Usage: &types.UsageEvent{
					InputTokens:              totalUsage.InputTokens,
					OutputTokens:             totalUsage.OutputTokens,
					CacheReadInputTokens:     totalUsage.CacheReadInputTokens,
					CacheCreationInputTokens: totalUsage.CacheCreationInputTokens,
				}})
				msgs, turns := e.snapshotExitState()
				return QueryResult{
					Messages:   msgs,
					TurnCount:  turns,
					TotalUsage: totalUsage,
					Error:      err,
				}
			}
		}

		// Stage 20: No-tool-use terminal path
		if streamingExecutor == nil {
			// Stop reason recovery: compact (context_window_exceeded) or continue
			// directly (max_tokens), then append continuation meta message.
			// Source: TS query.ts:1223-1256.
			// context_window_exceeded: compact once, then continue. No counter —
			// compact either frees enough space (no re-trigger) or fails (falls through).
			if resp.StopReason == stopReasonContextWindowExceeded && !contextWindowRecoveryDone {
				src := e.querySource()
				if src != QuerySourceCompact && src != QuerySourceSessionMemory {

					if e.compactor != nil {
						// Context window exceeded: compact to free space for next turn.
						compactID := "compact-recovery-" + uuid.New().String()[:8]
						e.emitEvent(types.QueryEvent{
							Type: types.EventToolStart,
							ToolUse: &types.ToolUseEvent{
								ID:      compactID,
								Name:    "Compact",
								Summary: "Compacting to continue truncated response...",
							},
						})
						e.emitEvent(types.QueryEvent{
							Type:    types.EventToolRun,
							ToolUse: &types.ToolUseEvent{ID: compactID, Name: "Compact"},
						})
						e.fireCompactHooks(ctx, "auto", "pre")
						result, compactErr := e.runCompact(ctx)
						if compactErr != nil {
							e.emitEvent(types.QueryEvent{
								Type: types.EventToolEnd,
								ToolResult: &types.ToolResultEvent{
									ToolUseID:     compactID,
									DisplayOutput: fmt.Sprintf("Compact failed: %v", compactErr),
									IsError:       true,
								},
							})
							// Compact failed — fall through to existing terminal path.
						} else {
							e.fireCompactHooks(ctx, "auto", "post")
							if e.refreshContext() {
								// callLLM is handed the parameter, not the field.
								systemPrompt = e.SystemPrompt()
							}
							e.emitEvent(types.QueryEvent{
								Type: types.EventToolParamDelta,
								PartialInput: &types.PartialInputEvent{
									ID:      compactID,
									Summary: CompactSummaryLine(result),
								},
							})
							e.emitEvent(types.QueryEvent{
								Type: types.EventToolEnd,
								ToolResult: &types.ToolResultEvent{
									ToolUseID:     compactID,
									DisplayOutput: FormatCompactOutput(result),
								},
							})
							contextWindowRecoveryDone = true
							e.emitEvent(types.QueryEvent{Type: types.EventTurnEnd})
							continue
						}
					}
				}
			}
			// max_tokens: continuation is safe for all agents (no compact involved).
			if resp.StopReason == stopReasonMaxTokens && maxTokensRecoveryCount < maxTokensRecoveryLimit {
				maxTokensRecoveryCount++
				contMsg := types.NewUserMessage([]types.ContentBlock{
					types.NewTextBlock(continuationPrompt),
				})
				contMsg.Flags = types.FlagMeta
				e.appendMessage(contMsg)
				e.emitEvent(types.QueryEvent{Type: types.EventTurnEnd})
				continue
			}
			if blockResult := e.runStopHook(ctx); blockResult != nil {
				e.logger.Info("stop hook blocked, continuing turn")
				hookMsg := types.NewUserMessage([]types.ContentBlock{
					types.NewTextBlock(hooks.StopHookMessage(*blockResult)),
				})
				// FlagMeta: the feedback is a nudge for the model, not something
				// the user said. Without it the message renders as a user bubble,
				// becomes a rewind candidate, counts as user text in the context
				// breakdown, and gets a timestamp prefix from injectTimestamp.
				// Source: stopHooks.ts:258-261 — createUserMessage({isMeta: true}).
				hookMsg.Flags = types.FlagMeta
				e.appendMessage(hookMsg)
				e.emitEvent(types.QueryEvent{Type: types.EventTurnEnd})
				e.mu.Lock()
				e.turnCount++
				e.mu.Unlock()
				e.firePostTurnHooks(ctx)
				continue
			}

			// A user queued message landed after the last LLM call began (e.g.
			// during this response's streaming): the model has never seen it.
			// Attach it now that the (tool-free) response is complete, then
			// let the check below see the seq bump and run one more turn so
			// the message is addressed instead of silently sitting in history
			// behind an answer that predates it.
			e.drainQueuedUserAttachments()
			e.mu.Lock()
			unaddressed := e.queuedMsgSeq != e.queuedMsgSeen
			seq := e.queuedMsgSeq
			e.mu.Unlock()
			if unaddressed {
				e.logger.Info("engine:queued message_unaddressed", "seq", seq)
				e.emitEvent(types.QueryEvent{Type: types.EventTurnEnd})
				e.mu.Lock()
				e.turnCount++
				e.mu.Unlock()
				e.firePostTurnHooks(ctx)
				continue
			}

			e.emitEvent(types.QueryEvent{Type: types.EventTurnEnd})
			e.mu.Lock()
			e.turnCount++
			e.mu.Unlock()
			e.firePostTurnHooks(ctx)
			e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Usage: &types.UsageEvent{
				InputTokens:              totalUsage.InputTokens,
				OutputTokens:             totalUsage.OutputTokens,
				CacheReadInputTokens:     totalUsage.CacheReadInputTokens,
				CacheCreationInputTokens: totalUsage.CacheCreationInputTokens,
			}})
			msgs, turns := e.snapshotExitState()
			return QueryResult{
				Messages:   msgs,
				TurnCount:  turns,
				TotalUsage: totalUsage,
			}
		}

		// Stage 21: Wait for stream-started tools to complete, collect results.
		// Source: query.ts:1381 — getRemainingResults().
		toolStart := time.Now()
		execResult := streamingExecutor.ExecuteAll(nil)
		toolTotalMs += time.Since(toolStart).Milliseconds()

		// ToolSearch: register any tools discovered by ToolSearch execution.
		// Source: utils/toolSearch.ts — discovered tools are extracted from results
		// and added to the active set for subsequent API calls.
		if _, tsActive := e.tools[ToolSearchToolName]; tsActive {
			streamingExecutor.mu.Lock()
			for _, tt := range streamingExecutor.tools {
				if tt.Name == ToolSearchToolName && tt.Result != nil && tt.Err == nil {
					names := ExtractDiscoveredToolNamesFromResult(tt.Result.Data)
					if len(names) > 0 {
						e.toolSearch.DiscoverTools(names)
						e.logger.Info("toolSearch:discovered",
							"count", len(names),
							"names", strings.Join(names, ","))
					}
				}
			}
			streamingExecutor.mu.Unlock()
		}

		// Add tool results as user message (MUST come before NewMessages).
		// The Anthropic API requires tool_result to directly follow the
		// assistant's tool_use block without intermediate user messages.
		// TS reference: toolExecution.ts — addToolResult() line 1456 first,
		// then newMessages line 1566 after.
		if len(execResult.ToolResultBlocks) > 0 {
			toolResultMsg := types.NewUserMessage(execResult.ToolResultBlocks)
			// Rich-data slot for replay: content carries the LLM wire view,
			// ToolResultData carries the tool's rich output. TS parity:
			// toolExecution.ts:1456-1466 sets both on the same user message.
			// Divergence: TS leaves toolUseResult undefined for sub-agents
			// (agentId && !preserveToolUseResults); gbot attaches
			// unconditionally — sub-agent replay also benefits from the rich
			// view and nothing consumes it on the wire (json:"-").
			toolResultMsg.ToolResultData = execResult.ToolResultData
			e.appendMessage(toolResultMsg)
		}

		// Post-tool abort check comes FIRST: an aborted query must leave
		// queued user messages in the queue so endQuery's idle path
		// (startProcessAttachmentsIfIdle) runs them as a fresh turn — the
		// pre-c7359230 behavior. Draining here instead would attach the
		// message into a query that is about to return, with no turn left
		// to answer it.
		if err := ShouldAbort(ctx, "tools"); err != nil {
			e.appendInlineInterruptMessage()
			e.emitEvent(types.QueryEvent{Type: types.EventTurnEnd})
			e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: err, Usage: &types.UsageEvent{
				InputTokens:              totalUsage.InputTokens,
				OutputTokens:             totalUsage.OutputTokens,
				CacheReadInputTokens:     totalUsage.CacheReadInputTokens,
				CacheCreationInputTokens: totalUsage.CacheCreationInputTokens,
			}})
			msgs, turns := e.snapshotExitState()
			return QueryResult{
				Messages:   msgs,
				TurnCount:  turns,
				TotalUsage: totalUsage,
				Error:      err,
			}
		}

		// Turn boundary for queued user messages: the assistant is complete
		// and its tool results are in history, so the tail append is
		// pairing-safe. Must run after the abort check — see above.
		e.drainQueuedUserAttachments()

		// Drain queued attachments at turn boundary.
		// Drains PriorityNow + PriorityNext items (e.g. prompt input, job notifications).
		// PriorityLater items wait for DrainAll() at query end.
		// See types.QueuePriority for full drain timing documentation.
		if drainedItems := e.attachments.DrainByPriority(types.PriorityNext); len(drainedItems) > 0 {
			for i := range drainedItems {
				// nil return = reminder item (job/message) or cron-origin
				// prompt (envelope-persisted): the event already fired inside
				// the append* helper.
				if m := e.appendDrainedItem(drainedItems[i]); m != nil {
					e.emitEvent(types.QueryEvent{
						Type:    types.EventAttachment,
						Message: m,
					})
				}
			}
		}

		// Append NewMessages AFTER tool_result.
		// Tool-provided messages (e.g., skill content) follow the tool_result.
		if len(execResult.NewMessages) > 0 {
			e.appendMessages(execResult.NewMessages)
		}
		// Collect and inject reminders at turn boundary.
		// Reminders are appended to the message tail (not prepended to the
		// prefix) so prompt cache is preserved.
		// TS reference: query.ts:1596 — toolResults.push(attachment).
		if e.reminderEngine != nil {
			e.mu.RLock()
			reminderMsgs := e.messages
			reminderTurns := e.turnCount
			e.mu.RUnlock()
			reminderCtx := attachment.ReminderContext{
				Messages:   reminderMsgs,
				TurnCount:  reminderTurns,
				IsSubagent: e.isSubagent,
				TaskList:   &taskListReaderAdapter{list: e.taskList},
			}
			for _, msg := range e.reminderEngine.Collect(reminderCtx) {
				e.appendMessage(msg)
			}
		}

		// End of this streaming round
		e.emitEvent(types.QueryEvent{Type: types.EventTurnEnd})

		// Stage 25-26: Turn counting
		e.mu.Lock()
		e.turnCount++
		e.mu.Unlock()

		// Post-turn hooks (session memory extraction, etc.)
		// TS: executePostSamplingHooks in query.ts after each sampling step.
		e.firePostTurnHooks(ctx)

		// Persist at the turn boundary so a mid-query process kill (OOM, power
		// loss) loses at most the in-flight turn, not every completed turn of
		// the query. The query-exit defer still covers the terminal-turn final
		// answer, which returns from a branch that never reaches this point.
		if !e.isSubagent && e.store != nil && e.sessionID != "" {
			e.PersistNewMessages()
		}
	}

	e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Usage: &types.UsageEvent{
		InputTokens:              totalUsage.InputTokens,
		OutputTokens:             totalUsage.OutputTokens,
		CacheReadInputTokens:     totalUsage.CacheReadInputTokens,
		CacheCreationInputTokens: totalUsage.CacheCreationInputTokens,
	}})
	msgs, turns := e.snapshotExitState()
	return QueryResult{
		Messages:   msgs,
		TurnCount:  turns,
		TotalUsage: totalUsage,
	}
}

// recordTurnTool adds a tool name to the current query's collection.
// Called from parallel tool-execution goroutines. Lazy map init: engines
// that never ran a query (ExecuteTool on a literal-built Engine) would
// otherwise panic on the nil-map write.
func (e *Engine) recordTurnTool(name string) {
	e.turnToolMu.Lock()
	if e.turnToolNames == nil {
		e.turnToolNames = make(map[string]struct{})
	}
	e.turnToolNames[name] = struct{}{}
	e.turnToolMu.Unlock()
}

// resetTurnTools clears the collection at query start so Stop gating sees
// only the current query's tools, never a previous query's leftovers.
func (e *Engine) resetTurnTools() {
	e.turnToolMu.Lock()
	e.turnToolNames = make(map[string]struct{})
	e.turnToolMu.Unlock()
}

// snapshotTurnToolNames returns the query's executed tool names in stable
// order (sorted) for HookInput.ToolNames.
func (e *Engine) snapshotTurnToolNames() []string {
	e.turnToolMu.Lock()
	defer e.turnToolMu.Unlock()
	names := make([]string, 0, len(e.turnToolNames))
	for name := range e.turnToolNames {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// jsHookCtx pins this engine's REPL as the js hook runner for a dispatch, so
// js hooks evaluate in this engine's hook session: globalThis state stays
// per-engine and tools.* resolve through this engine's executor (WireEngine
// wiring). Engines never given SetToolRefs (lazy views, hand-built test
// engines) keep the ctx bare and dispatch falls back to the process-global
// default runner.
func (e *Engine) jsHookCtx(ctx context.Context) context.Context {
	if e.toolRefs.REPL == nil {
		return ctx
	}
	return hooks.WithJsRunner(ctx, e.toolRefs.REPL)
}

// runStopHook calls the Stop or SubagentStop hook.
// Returns non-nil if any hook blocks (exit 2), giving the LLM another turn.
// Source: stopHooks.ts — handleStopHooks.
func (e *Engine) runStopHook(ctx context.Context) *hooks.HookResult {
	if e.hooks == nil {
		return nil
	}
	input := &hooks.HookInput{
		HookEventName: string(hooks.HookStop),
		SessionID:     e.sessionID,
		ToolNames:     e.snapshotTurnToolNames(),
		Cwd:           e.getWorkingDir(),
	}
	if e.isSubagent {
		input.HookEventName = string(hooks.HookSubagentStop)
		input.AgentType = e.agentType
		return e.hooks.SubagentStop(e.jsHookCtx(ctx), input)
	}
	return e.hooks.Stop(e.jsHookCtx(ctx), input)
}

// callLLM sends the messages to the LLM and collects the full response.
// Source: query.ts — streaming API call accumulation.

// fireCompactHooks fires PreCompact and PostCompact hooks around compaction.
// Hooks are best-effort — errors are logged but don't prevent compact.
func (e *Engine) fireCompactHooks(ctx context.Context, trigger string, phase string) {
	if e.hooks == nil {
		return
	}
	input := &hooks.HookInput{
		SessionID: e.sessionID,
		Trigger:   trigger,
		Cwd:       e.getWorkingDir(),
	}
	switch phase {
	case "pre":
		input.HookEventName = string(hooks.HookPreCompact)
		e.hooks.PreCompact(e.jsHookCtx(ctx), input)
	case "post":
		input.HookEventName = string(hooks.HookPostCompact)
		e.hooks.PostCompact(e.jsHookCtx(ctx), input)
	}
}

// buildToolDefs converts a slice of tools into LLM tool definitions.
// TS: tool.prompt() is the API description; Description() is UI-only.
func buildToolDefs(tools []tool.Tool) []llm.ToolDef {
	defs := make([]llm.ToolDef, 0, len(tools))
	for _, t := range tools {
		if !t.IsEnabled() {
			continue
		}
		schema := t.InputSchema()
		defs = append(defs, llm.ToolDef{
			Name:        t.Name(),
			Description: t.Prompt(),
			InputSchema: schema,
		})
	}
	return defs
}

// StreamInterruptedError indicates the stream ended with content
// but no stop_reason — genuine mid-stream failure safe to retry.
// Created by callLLM when hasContent && !streamComplete && ctx is alive.
type StreamInterruptedError struct {
	ContentBlocks int
	Model         string
}

func (e *StreamInterruptedError) Error() string {
	return "Connection interrupted. The response was lost mid-stream"
}

// StreamEndedError indicates the stream ended without any content
// and without a completion signal.
type StreamEndedError struct{}

func (e *StreamEndedError) Error() string {
	return "Connection lost. No response was received"
}

// isStreamError reports whether err is a transient stream failure safe to retry
// (connection interrupted or ended without content), or a retryable APIError
// (SSE idle timeout, server overload). Non-retryable API errors (4xx/5xx
// terminal, auth) stay terminal here — the provider already exhausted its
// HTTP-level retries for those.
func isStreamError(err error) bool {
	if _, ok := errors.AsType[*StreamInterruptedError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*StreamEndedError](err); ok {
		return true
	}
	if apiErr, ok := errors.AsType[*llm.APIError](err); ok && apiErr.Retryable {
		return true
	}
	return false
}

// retryErrorType maps a stream error to its display category for the TUI.
func retryErrorType(err error) types.RetryErrorType {
	if _, ok := errors.AsType[*StreamInterruptedError](err); ok {
		return types.RetryErrorStreamInterrupted
	}
	if _, ok := errors.AsType[*StreamEndedError](err); ok {
		return types.RetryErrorStreamEnded
	}
	return ""
}

// callLLMWithRetry wraps callLLM with exponential backoff retry for stream-level failures.
// Sub-agents bypass retry to prevent deadlock.
// AbortError is never retried because callLLM mutates e.messages on ctx cancellation.
// Stream-level errors and retryable APIErrors (SSE idle timeout, overload) are
// retried; non-retryable API errors are terminal here — the provider already
// handled HTTP-level retries.
func (e *Engine) callLLMWithRetry(ctx context.Context, systemPrompt string) (*types.Message, *StreamingToolExecutor, error) {
	cfg := e.retryConfig
	if cfg == nil {
		cfg = llm.DefaultRetryConfig()
	}
	for attempt := 1; attempt <= cfg.MaxRetries+1; attempt++ {
		e.logger.Debug("engine:callLLM_start", "attempt", attempt)
		// callLLM internally calls Discard() on the executor for stream errors,
		// so no goroutine leak on failed attempts.
		msg, exec, err := e.callLLM(ctx, systemPrompt)
		e.logger.Debug("engine:callLLM_returned", "attempt", attempt, "err", err)
		if err == nil {
			return msg, exec, nil
		}

		// AbortError means messages were mutated — retrying would corrupt history.
		if _, ok := errors.AsType[*AbortError](err); ok {
			return nil, nil, err
		}

		// Non-stream errors (non-retryable API errors) are terminal here.
		if !isStreamError(err) {
			return nil, nil, err
		}
		if attempt > cfg.MaxRetries {
			return nil, nil, err
		}

		delay := llm.CalculateBackoff(attempt-1, cfg)
		e.emitEvent(types.QueryEvent{
			Type: types.EventRetryAttempt,
			RetryAttempt: &types.RetryAttemptEvent{
				Attempt:    attempt,
				MaxRetries: cfg.MaxRetries,
				RetryInMs:  delay.Milliseconds(),
				ErrorType:  retryErrorType(err),
				Error:      err.Error(),
			},
		})
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, nil, ShouldAbort(ctx, "streaming")
		}
	}
	return nil, nil, fmt.Errorf("callLLMWithRetry: unreachable")
}

// resolveThinking returns the next request's effort: an explicit runtime
// override (SetThinking) wins, then the model's config baseline, then ""
// (=auto).
func (e *Engine) resolveThinking(model string) llm.Effort {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.thinkingOverride != "" {
		return e.thinkingOverride
	}
	if e.modelThinking != nil {
		if v, ok := e.modelThinking[model]; ok && v != "" {
			return v
		}
	}
	return ""
}

// SetThinking sets the runtime override, applied to all subsequent requests
// and sticky across model switches. Illegal values and the empty string error.
func (e *Engine) SetThinking(effort llm.Effort) error {
	// Valid("")==true, but the empty string means "no override" in
	// resolveThinking and would silently clear the override; an explicit
	// auto choice must go through EffortAuto.
	if effort == "" {
		return fmt.Errorf("thinking effort must not be empty (use \"auto\")")
	}
	if !effort.Valid() {
		return fmt.Errorf("invalid thinking effort %q (none|auto|low|medium|high|max)", effort)
	}
	e.mu.Lock()
	e.thinkingOverride = effort
	e.mu.Unlock()
	return nil
}

// Thinking returns the current model's resolved effort, normalizing empty to
// auto so the UI never sees the sentinel.
func (e *Engine) Thinking() llm.Effort {
	v := e.resolveThinking(e.model)
	if v == "" {
		return llm.EffortAuto
	}
	return v
}

// emitCloseEventsForOpenBlocks emits thinking_end/text_end/tool_end events
// for contentBlocks that never received content_block_stop. Used by all three
// exit paths inside callLLM (in-loop ctx.Done, post-loop ctx.Err, and
// event.Error) so the frontend's "running" block doesn't get stuck open
// when the stream is aborted mid-flight.
func (e *Engine) emitCloseEventsForOpenBlocks(contentBlocks []types.ContentBlock, blockStopped map[int]bool, thinkingStart time.Time) {
	for i, cb := range contentBlocks {
		if blockStopped[i] {
			continue
		}
		switch cb.Type {
		case types.ContentTypeThinking:
			e.emitEvent(types.QueryEvent{
				Type:     types.EventThinkingEnd,
				Thinking: &types.ThinkingEvent{Duration: time.Since(thinkingStart)},
			})
		case types.ContentTypeText:
			e.emitEvent(types.QueryEvent{
				Type: types.EventTextEnd,
			})
		case types.ContentTypeToolUse:
			e.emitEvent(types.QueryEvent{
				Type: types.EventToolEnd,
				ToolResult: &types.ToolResultEvent{
					ToolUseID: cb.ID,
					IsError:   true,
				},
			})
		}
	}
}

// flushUnstoppedText moves streamed text that never received a
// content_block_stop into its open block, so EVERY abort exit stores what the
// provider actually generated instead of an empty block. The in-loop
// checkpoint and the post-loop exit were unequal here until 2026-12-12.
func flushUnstoppedText(contentBlocks []types.ContentBlock, currentText *strings.Builder, hasContent bool) []types.ContentBlock {
	if hasContent && len(contentBlocks) == 0 {
		return append(contentBlocks, types.NewTextBlock(currentText.String()))
	}
	if currentText.Len() > 0 {
		for i := range contentBlocks {
			if contentBlocks[i].Type == types.ContentTypeText && contentBlocks[i].Text == "" {
				contentBlocks[i].Text = currentText.String()
				break
			}
		}
	}
	return contentBlocks
}

func (e *Engine) callLLM(ctx context.Context, systemPrompt string) (*types.Message, *StreamingToolExecutor, error) {
	e.refreshTools()

	// ToolSearch: check if filtering is active.
	// Source: utils/toolSearch.ts — isToolSearchEnabled + extractDiscoveredToolNames
	_, toolSearchActive := e.tools[ToolSearchToolName]
	var deferredAnnouncement string
	var activeTools []tool.Tool

	if toolSearchActive {
		var deferredTools []tool.Tool
		activeTools, deferredTools, _ = FilterToolsForRequest(e.tools, e.toolSearch, e.toolOrder)
		deferredAnnouncement = DeferredToolsAnnouncement(deferredTools)
	}

	// Build tool definitions for API (filtered if ToolSearch is active).
	var toolsToBuild []tool.Tool
	if toolSearchActive && len(activeTools) > 0 {
		toolsToBuild = activeTools
	} else {
		for _, name := range e.toolOrder {
			if t, ok := e.tools[name]; ok && t.IsEnabled() && !tool.IsCodeOnly(t) {
				toolsToBuild = append(toolsToBuild, t)
			}
		}
	}
	toolDefs := buildToolDefs(toolsToBuild)

	e.logger.Info("callLLM:tools", "count", len(toolDefs), "names", func() string {
		var names []string
		for _, td := range toolDefs {
			names = append(names, td.Name)
		}
		return strings.Join(names, ",")
	}())

	// Marshal messages for the API request
	apiMessages := e.prepareAPIMessages(ctx)

	// Prepend user context (AGENTS.md/CLAUDE.md).
	// Source: query.ts:660 — prependUserContext(messages, userContext).
	// TS injects for all agents (main + subagent); runAgent.ts:380-383 resolves
	// userContext from getUserContext() and runAgent.ts:390-398 strips claudeMd
	// for agents flagged omitClaudeMd. This is the single injection point for
	// every agent type — nothing is seeded into the stored conversation, so
	// each request regenerates it and the transcript stays free of CLAUDE.md.
	// Placed before ToolSearch prepend so final order matches TS:
	// [deferred-tools, claudeMd, ...conversation]
	// No currentDate: it changes at midnight and breaks the cache prefix;
	// message timestamps already carry the date.
	//
	// The context map is frozen at construction (userContextMap): a bash `cd`
	// changes the working dir mid-session, and re-reading CLAUDE.md per call
	// made the prepend appear/disappear with the dir — each flip broke the
	// whole prompt-cache prefix. TS memoizes getUserContext for the same
	// effect; a frozen field is the plain-Go form. refreshContext swaps the
	// map after a compaction but never re-resolves the dir, so cd stays inert.
	ctxMap := e.userContext()
	if e.omitClaudeMd {
		filtered := make(map[string]string, len(ctxMap))
		for k, v := range ctxMap {
			if k != ctxbuild.KeyClaudeMd && k != ctxbuild.KeyProjectClaudeMd {
				filtered[k] = v
			}
		}
		ctxMap = filtered
	}
	if len(ctxMap) > 0 {
		ctxText := ctxbuild.BuildPrependUserContext(ctxMap)
		if ctxText != "" {
			ctxMsg := types.Message{
				Role:    types.RoleUser,
				Content: []types.ContentBlock{types.NewTextBlock(ctxText)},
				Flags:   types.FlagMeta,
			}
			apiMessages = append([]types.Message{ctxMsg}, apiMessages...)
		}
	}

	// ToolSearch: prepend deferred tools announcement to first user message.
	// Source: utils/toolSearch.ts — <available-deferred-tools> user message prefix
	if toolSearchActive && deferredAnnouncement != "" && len(apiMessages) > 0 {
		// Prepend as a synthetic user message at the beginning of the conversation
		// so it doesn't disrupt the conversation flow.
		prefixMsg := types.Message{
			Role: types.RoleUser,
			Content: []types.ContentBlock{
				types.NewTextBlock(deferredAnnouncement),
			},
		}
		apiMessages = append([]types.Message{prefixMsg}, apiMessages...)
	}

	// Enable prompt caching: wrap system prompt into structured blocks
	// so applyCacheControlToSystem can inject cache_control markers.
	// Source: claude.ts:1374-1376 — always on by default.
	var systemBlocks []llm.SystemBlockParam
	var cacheControl *types.CacheControlConfig
	var promptStateKey *llm.PromptStateKey
	if systemPrompt != "" {
		// Hot-load SYSTEM.md/SOUL.md and the model/modalities stubs — the
		// single shared expansion, byte-identical to DumpAPIRequest and the
		// breakdown estimator.
		modalities := e.inputModalities
		systemPrompt = ctxbuild.ExpandRequestStubs(systemPrompt, e.model, modalities)
		systemBlocks = []llm.SystemBlockParam{
			{Type: "text", Text: systemPrompt},
		}
		if e.isSubagent {
			// Sub-agent: 5m TTL, agent-specific QuerySource
			// Source: promptCategory.ts:16-28 — getQuerySourceForAgent
			cacheControl = &types.CacheControlConfig{Type: "ephemeral", TTL: "5m"}
			promptStateKey = &llm.PromptStateKey{
				QuerySource: e.querySource(),
				AgentID:     e.agentType,
			}
		} else {
			cacheControl = &types.CacheControlConfig{Type: "ephemeral", TTL: "1h"}
			promptStateKey = &llm.PromptStateKey{
				QuerySource: e.querySource(),
				AgentID:     e.engineID,
			}
		}
	}

	req := &llm.Request{
		Model:          e.model,
		MaxTokens:      e.maxTokens,
		Messages:       apiMessages,
		System:         mustMarshalString(systemPrompt),
		SystemBlocks:   systemBlocks,
		Tools:          toolDefs,
		Stream:         true,
		CacheControl:   cacheControl,
		PromptStateKey: promptStateKey,
		Thinking:       e.resolveThinking(e.model),
	}
	e.logger.Info("callLLM:effort", "resolved", string(req.Thinking), "override", string(e.thinkingOverride))

	streamCh, err := e.provider.Stream(ctx, req)
	if err != nil {
		e.logger.Error("stream request failed", "error", err)
		return nil, nil, err
	}

	// Accumulate streaming response
	var contentBlocks []types.ContentBlock
	var currentText strings.Builder
	var model string
	var stopReason string
	var usage types.Usage
	var thinkingStart time.Time

	// Per-index accumulator for parallel tool calls.
	// OpenAI SSE can interleave input_json_delta across multiple tool_use
	// blocks; each block's state must be isolated by event.Index.
	type blockAccumulator struct {
		toolInput     strings.Builder
		toolID        string
		toolName      string
		toolStartedAt time.Time // when EventToolStart fired (content_block_start)
	}
	var blockAcc []*blockAccumulator

	// StreamingToolExecutor — lazily created on first tool_use block.
	// Source: query.ts:562-568 — executor created before streaming.
	// Source: query.ts:841-843 — addTool called as each tool_use completes.
	var streamingExecutor *StreamingToolExecutor
	hasContent := false
	streamComplete := false
	// Track which content blocks received content_block_stop.
	// Used by the error path to emit close events for blocks left open.
	blockStopped := make(map[int]bool)

	for event := range streamCh {
		if event.Error != nil {
			e.logger.Error("stream event error", "error", event.Error)
			// Match ctx.Done() path: generate synthetic tool_results for
			// any tool_use blocks already accumulated, then append the
			// partial assistant message so orphaned tool_use blocks
			// don't cause API 400 errors on the next turn.
			e.emitCloseEventsForOpenBlocks(contentBlocks, blockStopped, thinkingStart)
			var orphanedBlocks []types.ContentBlock
			if streamingExecutor != nil {
				orphanedBlocks = SyntheticToolResultsForBlocks(
					contentBlocks, nil, AbortReasonStreamingFallback)
				streamingExecutor.Discard()
			}
			if len(contentBlocks) > 0 {
				intMsg := types.NewAssistantMessage(contentBlocks)
				intMsg.Model = model
				intMsg.StopReason = stopReason
				e.appendMessage(intMsg)
				if len(orphanedBlocks) > 0 {
					e.appendMessage(types.NewUserMessage(orphanedBlocks))
				}
			}
			return nil, nil, event.Error
		}

		switch event.Type {
		case "message_start":
			if event.Message != nil {
				model = event.Message.Model
				usage = event.Message.Usage
				// message_start usage is often all-zero across providers.
				// Real usage arrives in message_delta (stop_reason + final counts).
				// The abort exits store a partial message with Usage: nil: only the
				// normal return carries the turn's ledger (see the interrupt blocks below).
			}

		case "content_block_start":
			if event.ContentBlock != nil {
				cb := *event.ContentBlock
				contentBlocks = append(contentBlocks, cb)
				switch cb.Type {
				case types.ContentTypeToolUse:
					acc := &blockAccumulator{toolID: cb.ID, toolName: cb.Name, toolStartedAt: time.Now()}
					bidx := event.Index
					for len(blockAcc) <= bidx {
						blockAcc = append(blockAcc, nil)
					}
					blockAcc[bidx] = acc
					summary := e.computeSummary(cb.Name, cb.Input)
					e.emitEvent(types.QueryEvent{
						Type: types.EventToolStart,
						ToolUse: &types.ToolUseEvent{
							ID:      cb.ID,
							Name:    cb.Name,
							Input:   cb.Input,
							Summary: summary,
						},
					})
				case types.ContentTypeThinking:
					thinkingStart = time.Now()
					e.emitEvent(types.QueryEvent{
						Type: types.EventThinkingStart,
					})
				case types.ContentTypeText:
					e.emitEvent(types.QueryEvent{
						Type: types.EventTextStart,
					})
				}
			}

		case "content_block_delta":
			if event.Delta != nil {
				switch event.Delta.Type {
				case "text_delta":
					currentText.WriteString(event.Delta.Text)
					hasContent = true
					e.emitEvent(types.QueryEvent{
						Type: types.EventTextDelta,
						Text: event.Delta.Text,
					})
				case "input_json_delta":
					hasContent = true
					if event.Index < len(blockAcc) && blockAcc[event.Index] != nil {
						acc := blockAcc[event.Index]
						acc.toolInput.WriteString(event.Delta.PartialJSON)
						summary := e.computeSummary(acc.toolName, json.RawMessage(acc.toolInput.String()))
						e.emitEvent(types.QueryEvent{
							Type: types.EventToolParamDelta,
							PartialInput: &types.PartialInputEvent{
								ID:      acc.toolID,
								Name:    acc.toolName,
								Delta:   event.Delta.PartialJSON,
								Summary: summary,
							},
						})
					}
				case "thinking_delta":
					hasContent = true
					currentText.WriteString(event.Delta.Thinking)
					e.emitEvent(types.QueryEvent{
						Type: types.EventThinkingDelta,
						Thinking: &types.ThinkingEvent{
							Text: event.Delta.Thinking,
						},
					})
				case "signature_delta":
					if event.Index < len(contentBlocks) {
						cb := &contentBlocks[event.Index]
						if cb.Type == types.ContentTypeThinking {
							cb.Signature = event.Delta.Signature
						}
					}
				}
			}

		case "content_block_stop":
			idx := event.Index
			blockStopped[idx] = true
			if idx < len(contentBlocks) {
				cb := &contentBlocks[idx]
				switch cb.Type {
				case types.ContentTypeText:
					cb.Text = currentText.String()
					currentText.Reset()
					e.emitEvent(types.QueryEvent{
						Type: types.EventTextEnd,
					})
				case types.ContentTypeToolUse:
					if idx < len(blockAcc) && blockAcc[idx] != nil {
						cb.Input = json.RawMessage(blockAcc[idx].toolInput.String())
					}
					// Source: query.ts:841-843 — addTool as soon as input is complete.
					// Tools begin executing during LLM streaming, not after.
					if streamingExecutor == nil {
						// Build ToolUseContext with all tools and pending MCP servers.
						// Previously passed nil, which forced each tool to create a
						// minimal context without access to the full tool map.
						// When ToolSearch is active, use filtered tool map so undiscovered
						// deferred tools return "No such tool available" instead of executing.
						// Code-only tools must never enter the LLM dispatch map, even when
						// ToolSearch is inactive: a hallucinated tool_use for a code-mode tool
						// must fail with "No such tool", not execute.
						executorToolMap := make(map[string]tool.Tool, len(e.tools))
						for name, t := range e.tools {
							if tool.IsCodeOnly(t) {
								continue
							}
							executorToolMap[name] = t
						}
						if toolSearchActive && len(activeTools) > 0 {
							executorToolMap = make(map[string]tool.Tool, len(activeTools))
							for _, t := range activeTools {
								executorToolMap[t.Name()] = t
							}
						}
						baseTctx := &tool.ToolUseContext{
							Ctx:                ctx,
							WorkingDir:         e.getWorkingDir(),
							OriginalWorkingDir: e.originalWorkingDir,
							SetWorkingDir:      e.setWorkingDir,
							Options: tool.ToolUseOptions{
								Tools:             e.tools,
								PendingMCPServers: e.pendingMCPServerNames(),
								SessionID:         e.sessionID,
							},
						}
						streamingExecutor = NewStreamingToolExecutor(
							executorToolMap, baseTctx,
							func(evt types.QueryEvent) { e.emitEvent(evt) },
							ctx,
						)
						// baseTctx.WorkingDir is a snapshot; the supplier lets
						// every tool call re-read the live dir after a cd.
						streamingExecutor.SetWorkingDirSupplier(e.getWorkingDir)
						e.mu.RLock()
						streamMsgs := e.messages
						e.mu.RUnlock()
						streamingExecutor.SetMessages(streamMsgs)
						streamingExecutor.SetMemoryDir(e.memoryDir)
						streamingExecutor.SetHooks(e.hooks, e.sessionID)
						streamingExecutor.SetJsRunner(e.toolRefs.REPL)
						streamingExecutor.SetToolNameRecorder(e.recordTurnTool)
						streamingExecutor.SetPermissionChecker(e.permissionChecker)
						streamingExecutor.SetFileHistory(e.fileHistory)
						streamingExecutor.currentTurnMsgID = e.currentTurnMsgID
						if e.isSubagent {
							streamingExecutor.SetSubEngine(true)
						}
					}
					e.emitEvent(types.QueryEvent{
						Type: types.EventToolRun,
						ToolUse: &types.ToolUseEvent{
							ID:    cb.ID,
							Name:  cb.Name,
							Input: cb.Input,
						},
					})
					streamingExecutor.SetAssistantContent(contentBlocks)
					streamingExecutor.AddTool(*cb, blockAcc[idx].toolStartedAt)
				case types.ContentTypeThinking:
					cb.Thinking = currentText.String()
					currentText.Reset()
					elapsed := time.Since(thinkingStart)
					cb.ThinkingDurationNs = elapsed.Nanoseconds()
					e.emitEvent(types.QueryEvent{
						Type: types.EventThinkingEnd,
						Thinking: &types.ThinkingEvent{
							Duration: elapsed,
						},
					})
				}
			}

		case "message_delta":
			if event.DeltaMsg != nil {
				stopReason = event.DeltaMsg.StopReason
			}
			if event.Usage != nil {
				// Align with TS updateUsage (claude.ts:2924-2946):
				// input/cache: overwrite if > 0, else keep start value.
				// output: direct set (like TS ??).
				if event.Usage.InputTokens > 0 {
					usage.InputTokens = event.Usage.InputTokens
				}
				usage.OutputTokens = event.Usage.OutputTokens
				if event.Usage.CacheReadInputTokens > 0 {
					usage.CacheReadInputTokens = event.Usage.CacheReadInputTokens
				}
				if event.Usage.CacheCreationInputTokens > 0 {
					usage.CacheCreationInputTokens = event.Usage.CacheCreationInputTokens
				}
				e.emitEvent(types.QueryEvent{
					Type: types.EventUsage,
					Usage: &types.UsageEvent{
						InputTokens:              usage.InputTokens,
						OutputTokens:             usage.OutputTokens,
						CacheReadInputTokens:     usage.CacheReadInputTokens,
						CacheCreationInputTokens: usage.CacheCreationInputTokens,
						StopReason:               stopReason,
					},
				})
			}

		case "message_stop":
			// Done
			streamComplete = true

		case "ping":
			// Keepalive
		}

		// Abort checkpoint: evaluated only after the event just read is handled.
		// The gate lives inside the ctx.Done case, not outside the select: gate
		// and select are two separate observations, and a consumer descheduled
		// between them sees an empty buffer at the gate and a filled one (plus a
		// fired cancel) at the select — aborting there discards delivered events,
		// the exact bug this checkpoint moved to fix. Inside the case the check
		// is atomic with the abort: cancelled while events are still buffered or
		// the stream already completed → loop back and handle them first.
		// Running the check ahead of the handle step discarded the rest of the
		// buffer whenever a cancel landed between two reads: under load that
		// threw away a message_delta + message_stop pair the provider had
		// already sent, and the Stage 18 exit (turn_end + usage) degraded into an
		// abort with an empty ledger. TS has no pre-handle check at all:
		// claude.ts:1940 handles every part its iterator yields and query.ts:1015
		// is the single post-streaming abort point. The checkpoint is kept for
		// what TS gets from its iterator instead: a producer that holds the
		// channel open after the cancel must not park the query.
		select {
		case <-ctx.Done():
			if !streamComplete && len(streamCh) == 0 {
				// Source: query.ts Stage 2+3 — streaming interrupted:
				// 1. Generate synthetic tool_results for ALL tool_use blocks.
				//    ExecuteAll never runs after mid-stream abort, so even started tools
				//    need synthetic results to prevent orphaned tool_use blocks.
				// 2. Append partial assistant message for conversation consistency
				e.emitCloseEventsForOpenBlocks(contentBlocks, blockStopped, thinkingStart)
				var orphanedBlocks []types.ContentBlock
				if streamingExecutor != nil {
					orphanedBlocks = SyntheticToolResultsForBlocks(
						contentBlocks, nil, AbortReasonStreamingFallback)
					streamingExecutor.Discard()
				}
				contentBlocks = flushUnstoppedText(contentBlocks, &currentText, hasContent)
				if len(contentBlocks) > 0 {
					intMsg := types.NewAssistantMessage(contentBlocks)
					intMsg.Model = model
					intMsg.StopReason = stopReason
					e.appendMessage(intMsg)
					if len(orphanedBlocks) > 0 {
						e.appendMessage(types.NewUserMessage(orphanedBlocks))
					}
				}
				return nil, nil, ShouldAbort(ctx, "streaming")
			}
			// Cancelled but events are still buffered or the stream already
			// completed: fall through, loop back, and handle them first — the
			// checkpoint re-runs after the next handled event.
		default:
		}
	}

	contentBlocks = flushUnstoppedText(contentBlocks, &currentText, hasContent)

	// Post-loop: stream ended without message_stop — determine why.
	//
	// Go channel semantics create a control flow gap: when ctx is cancelled,
	// the provider closes streamCh, causing for-range to exit naturally
	// without reaching the abort checkpoint, which only runs after an event is handled.
	if !streamComplete {
		if ctx.Err() != nil {
			// User cancelled — provider closed channel after detecting ctx cancellation.
			e.emitCloseEventsForOpenBlocks(contentBlocks, blockStopped, thinkingStart)
			var orphanedBlocks []types.ContentBlock
			if streamingExecutor != nil {
				orphanedBlocks = SyntheticToolResultsForBlocks(contentBlocks, nil, AbortReasonStreamingFallback)
				streamingExecutor.Discard()
			}
			if len(contentBlocks) > 0 {
				intMsg := types.NewAssistantMessage(contentBlocks)
				intMsg.Model = model
				intMsg.StopReason = stopReason
				e.appendMessage(intMsg)
				if len(orphanedBlocks) > 0 {
					e.appendMessage(types.NewUserMessage(orphanedBlocks))
				}
			}
			return nil, nil, ShouldAbort(ctx, "streaming")
		}
		if hasContent {
			// Genuine stream failure: content received but no stop signal.
			// Close any open blocks (thinking/text/tool_use that never got
			// content_block_stop) so the frontend doesn't leave them stuck
			// in "running" state.
			e.emitCloseEventsForOpenBlocks(contentBlocks, blockStopped, thinkingStart)
			if streamingExecutor != nil {
				streamingExecutor.Discard()
			}
			e.logger.Error("stream interrupted", "contentBlocks", len(contentBlocks), "model", model)
			return nil, nil, &StreamInterruptedError{ContentBlocks: len(contentBlocks), Model: model}
		}
		// No content and no cancel — stream ended immediately without explanation.
		e.logger.Error("stream ended without content or completion signal")
		return nil, nil, &StreamEndedError{}
	}

	msg := types.NewAssistantMessage(contentBlocks)
	msg.Model = model
	msg.StopReason = stopReason
	msg.Usage = &usage
	return &msg, streamingExecutor, nil
}

// computeSummary returns a human-readable summary for a tool invocation.
// Fallback chain: ToolWithSummary → Description() → extractSummaryFromPartial.
func (e *Engine) computeSummary(name string, input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}
	if t, ok := e.tools[name]; ok {
		// 1. Try ToolWithSummary (MCP tools with SearchHint or param extraction)
		if ts, ok := t.(tool.ToolWithSummary); ok {
			if s := ts.Summary(input); s != "" {
				return s
			}
		}
		// 2. Fallback: Description() for built-in tools
		if desc, err := t.Description(input); err == nil && desc != "" {
			return desc
		}
	}
	// 3. Final: extract from partial JSON
	return extractSummaryFromPartial(name, string(input))
}

// extractSummaryFromPartial extracts a summary from partial JSON using string matching.
// Handles incomplete JSON where full unmarshal fails.
func extractSummaryFromPartial(name, partial string) string {
	normalized := strings.ReplaceAll(strings.ReplaceAll(name, "_", ""), "-", "")
	switch normalized {
	case "Bash", "shell":
		return extractJSONStringField(partial, "command", "", 30)
	case "Read", "Write", "Edit", "fileread", "filewrite", "fileedit":
		return extractJSONStringField(partial, "file_path", "", 40)
	case "Glob", "Grep", "fileglob", "searchcode":
		return extractJSONStringField(partial, "pattern", "", 40)
	}
	// MCP tools and unknown tools: try common param names
	for _, field := range []string{"url", "query", "file_path", "pattern", "command", "path"} {
		if v := extractJSONStringField(partial, field, "", 60); v != "" {
			return v
		}
	}
	return ""
}

// extractJSONStringField extracts a string field value from potentially incomplete JSON.
func extractJSONStringField(jsonStr, fieldName, prefix string, maxLen int) string {
	key := `"` + fieldName + `"`
	_, after, ok := strings.Cut(jsonStr, key)
	if !ok {
		return ""
	}
	rest := after
	colonIdx := strings.Index(rest, ":")
	if colonIdx < 0 {
		return ""
	}
	valueStart := colonIdx + 1
	for valueStart < len(rest) && (rest[valueStart] == ' ' || rest[valueStart] == '\n' || rest[valueStart] == '\t') {
		valueStart++
	}
	if valueStart >= len(rest) || rest[valueStart] != '"' {
		return ""
	}
	valueStart++
	valueEnd := valueStart
	for valueEnd < len(rest) && rest[valueEnd] != '"' && rest[valueEnd] != ',' && rest[valueEnd] != '}' {
		valueEnd++
	}
	value := rest[valueStart:valueEnd]
	if value == "" {
		return ""
	}
	if len(value) > maxLen {
		value = value[:maxLen] + "..."
	}
	return prefix + value
}

// currentInputTokens estimates current context token count.
// TS align: tokenCountWithEstimation (utils/tokens.ts:226).
//
// Walks backward through messages to find the last assistant message with
// real API usage data. Uses that precise value as base, then estimates
// tokens for messages added after it (tool results, user queries).
// Falls back to full estimation when no message has usage data.
func (e *Engine) currentInputTokens() int {
	e.mu.RLock()
	msgs := e.messages
	e.mu.RUnlock()
	return e.tokenCountWithEstimation(msgs)
}

// maybeTokenPrune attempts token-based tool result pruning when the context
// is oversized and auto-compact could not help.
// Returns nil if pruning is not needed or not possible.
func (e *Engine) maybeTokenPrune() *TokenPruneResult {
	config := getTokenPruneConfig()
	if !config.Enabled {
		return nil
	}

	// Compute token budget for pruning threshold.
	reservedTokens := min(e.maxTokens, maxOutputTokensForSummary)
	effectiveWindow := e.autoCompactConfig.ContextWindow - reservedTokens
	tokenBudget := effectiveWindow - manualCompactBufferTokens

	currentTokens := e.currentInputTokens()
	if currentTokens <= tokenBudget {
		return nil
	}

	result := maybeTokenBasedMicrocompact(
		e.Messages(),
		currentTokens,
		tokenBudget,
		config,
		e.querySource(),
		e.logger,
	)
	if result == nil {
		return nil
	}

	// Apply pruned messages to engine state
	e.setMessages(result.Messages)
	return result
}

// shouldAutoCompact returns true if proactive auto-compact should be triggered.
// TS align: autoCompact.ts:shouldAutoCompact()
func (e *Engine) shouldAutoCompact() bool {
	// Estimate tokens first (takes its own RLock) to avoid nested locking.
	tokens := e.currentInputTokens()

	e.mu.RLock()
	defer e.mu.RUnlock()

	if e.compactor == nil {
		return false
	}
	cfg := e.autoCompactConfig
	if cfg.ContextWindow <= 0 {
		return false
	}
	// Recursion guard: compact and session_memory are forked agents
	// that would deadlock if they triggered another compact.
	// Source: TS autoCompact.ts:169-172
	src := e.querySource()
	if src == QuerySourceCompact || src == QuerySourceSessionMemory || src == QuerySourceAutoDream {
		return false
	}
	// Circuit breaker
	maxFail := cfg.MaxConsecutiveFailures
	if maxFail <= 0 {
		maxFail = 3
	}
	if e.consecutiveCompactFailures >= maxFail {
		return false
	}
	// TS formula: effectiveWindow = contextWindow - min(maxTokens, 20K)
	// threshold = effectiveWindow - 13K
	reservedTokens := min(e.maxTokens, maxOutputTokensForSummary)
	effectiveWindow := cfg.ContextWindow - reservedTokens
	threshold := effectiveWindow - autoCompactBuffer(effectiveWindow)
	return tokens > threshold
}

// applyCompactResult persists and installs a compaction result: boundary rows
// first, then the transcript swap and the context ledger.
//
// A real compact (BoundaryMarker set) invalidates every billed Usage anchor it
// keeps. The tail assistant's Usage prices the PRE-compact request; leaving it
// anchors lastAnchoredTokenCount — and the turn_start InputEstimate riding on
// it — at the old request size (the "212k after compact" display defect). Both
// the persisted rows and the live transcript are stripped: a row that keeps its
// usage metadata hands the dead anchor straight back to the next process, since
// RecordCompact INSERT OR REPLACEs the kept tail and SwitchSession/restart/fork
// reload Usage through the message metadata. The anchor dies with the request
// it billed; the next real usage event re-anchors truth.
//
// The seed runs before the compactor (at both entry points), not here: the
// compactor's AfterTokens passes through the overhead-aware estimator, so a
// resumed engine must have the live anchor's residual seeded before
// compaction prices the shrunken transcript. The only poisonous seed is one
// taken off a STALE anchor (a Usage that survived an earlier compaction);
// the row strip below removes those before they persist, so a resumed engine
// only ever seeds from live anchors.
func (e *Engine) applyCompactResult(result *short.CompactResult) {
	if result.BoundaryMarker != nil {
		for _, kept := range result.MessagesToKeep {
			var m types.Message
			m.SetMetadataFromJSON(kept.Metadata)
			m.Usage = nil
			kept.Metadata = m.MetadataToJSON()
		}
		// Persist boundary to DB — single point for all compact strategies
		if e.store != nil {
			if err := e.store.RecordCompact(e.sessionID, result); err != nil {
				e.logger.Warn("RecordCompact failed", "error", err)
			}
		}
		for i := range result.Messages {
			if result.Messages[i].Role == types.RoleAssistant {
				result.Messages[i].Usage = nil
			}
		}
	}

	e.mu.Lock()
	e.messages = result.Messages
	e.ContextTokens = result.AfterTokens
	e.markAllPersisted()
	e.mu.Unlock()
	e.persistContextTokens()
}

// runCompact runs the compactor and atomically applies the result (messages + ContextTokens).
// Regardless of which compact strategy succeeds (SM-compact or LLM compact),
// RecordCompact is called exactly once to persist the boundary to the DB.
func (e *Engine) runCompact(ctx context.Context) (*short.CompactResult, error) {
	e.mu.RLock()
	sm := e.sessionMemory
	comp := e.compactor
	e.mu.RUnlock()

	// Seed before ANY compactor path prices AfterTokens (SM and LLM both go
	// through the overhead-aware estimator): a resumed engine with a live
	// anchor and unlearned overhead must seed first or the post-compact
	// ledger goes content-only (d07d29eb).
	e.seedContextOverhead(e.Messages())
	var result *short.CompactResult

	// TS: sessionMemoryCompact.ts — trySessionMemoryCompaction runs before LLM compact.
	if sm != nil {
		if ac, ok := comp.(*AutoCompactor); ok {
			if smResult, _ := ac.TrySMCompact(e.Messages(), sm); smResult != nil {
				result = smResult
			}
		}
	}

	// Fall back to LLM summarization compact
	if result == nil {
		var err error
		result, err = comp.Compact(ctx, e.Messages())
		if err != nil {
			return nil, err
		}
	}

	e.applyCompactResult(result)
	return result, nil
}

// ManualCompact compacts the conversation on user request (/compact command).
// Unlike runCompact (auto-compact), it fires PreCompact/PostCompact hooks with
// trigger="manual" and passes custom instructions to the summarizer.
// TS align: commands/compact/compact.ts:call — manual path
func (e *Engine) ManualCompact(ctx context.Context, userMsg types.Message, customInstructions string) (*short.CompactResult, error) {
	e.mu.RLock()
	comp := e.compactor
	e.mu.RUnlock()

	if comp == nil {
		return nil, fmt.Errorf("compaction not configured")
	}
	if !e.beginCompact() {
		return nil, errors.New("engine: busy — a query or compaction is already in progress")
	}
	defer e.endCompact()

	e.emitEvent(types.QueryEvent{Type: types.EventQueryStart, Message: &userMsg, Model: e.model})

	compactID := "compact-manual-" + uuid.New().String()[:8]
	summary := "Compacting conversation..."
	if customInstructions != "" {
		summary = fmt.Sprintf("Compacting conversation (%s)", customInstructions)
	}
	e.emitEvent(types.QueryEvent{
		Type: types.EventToolStart,
		ToolUse: &types.ToolUseEvent{
			ID:      compactID,
			Name:    "Compact",
			Summary: summary,
		},
	})
	e.emitEvent(types.QueryEvent{
		Type:    types.EventToolRun,
		ToolUse: &types.ToolUseEvent{ID: compactID, Name: "Compact"},
	})

	e.fireCompactHooks(ctx, "manual", "pre")

	// Same seed as runCompact: before the compactor prices the shrunken
	// transcript, a resumed engine must seed overhead from its live anchor
	// (d07d29eb) — stale anchors are stripped by applyCompactResult, so this
	// only ever measures the real request shape.
	e.seedContextOverhead(e.Messages())

	var result *short.CompactResult

	// TS: sessionMemoryCompact.ts — trySessionMemoryCompaction runs first, but
	// ONLY when no custom instructions (session memory compaction ignores
	// custom instructions). Mirrors compact.ts:55-57.
	if customInstructions == "" {
		e.mu.RLock()
		sm := e.sessionMemory
		e.mu.RUnlock()
		if sm != nil {
			if ac, ok := comp.(*AutoCompactor); ok {
				if smResult, _ := ac.TrySMCompact(e.Messages(), sm); smResult != nil {
					result = smResult
				}
			}
		}
	}

	if result == nil {
		var err error
		if ac, ok := comp.(*AutoCompactor); ok {
			result, err = ac.CompactWithInstructions(ctx, e.Messages(), customInstructions)
		} else {
			result, err = comp.Compact(ctx, e.Messages())
		}
		if err != nil {
			e.emitEvent(types.QueryEvent{
				Type: types.EventToolEnd,
				ToolResult: &types.ToolResultEvent{
					ToolUseID:     compactID,
					DisplayOutput: fmt.Sprintf("Compact failed: %v", err),
					IsError:       true,
				},
			})
			e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: err})
			return nil, err
		}
	}

	e.applyCompactResult(result)

	e.emitEvent(types.QueryEvent{
		Type: types.EventToolParamDelta,
		PartialInput: &types.PartialInputEvent{
			ID:      compactID,
			Summary: CompactSummaryLine(result),
		},
	})
	e.emitEvent(types.QueryEvent{
		Type: types.EventToolEnd,
		ToolResult: &types.ToolResultEvent{
			ToolUseID:     compactID,
			DisplayOutput: FormatCompactOutput(result),
		},
	})

	e.fireCompactHooks(ctx, "manual", "post")
	e.refreshContext()
	e.emitEvent(types.QueryEvent{
		Type:  types.EventUsage,
		Usage: &types.UsageEvent{InputTokens: result.AfterTokens},
	})
	e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd})
	return result, nil
}

// injectTimestamp prepends [HH:MM:SS] to the first text block of user messages
// so the LLM knows when each query was sent. Skips FlagMeta (system-generated) messages.
func injectTimestamp(blocks []types.ContentBlock, msg types.Message) []types.ContentBlock {
	if msg.Role != types.RoleUser || msg.Flags&types.FlagMeta != 0 {
		return blocks
	}
	if len(blocks) > 0 && blocks[0].Type == types.ContentTypeToolResult {
		return blocks
	}
	// Restored messages carry UTC location from the driver scan; render local wall clock — store UTC, convert on read.
	ts := "[" + msg.Timestamp.Local().Format("2006-01-02 15:04:05 MST") + "]"
	if len(blocks) > 0 && blocks[0].Type == types.ContentTypeText {
		blocks[0] = types.ContentBlock{
			Type: types.ContentTypeText,
			Text: ts + " " + blocks[0].Text,
		}
	} else {
		blocks = append([]types.ContentBlock{{
			Type: types.ContentTypeText,
			Text: ts,
		}}, blocks...)
	}
	return blocks
}

func (e *Engine) marshalMessages() []types.Message {
	e.mu.RLock()
	msgs := e.messages
	e.mu.RUnlock()
	var result []types.Message
	for _, msg := range msgs {
		// Skip system messages
		if msg.Role == types.RoleSystem {
			continue
		}

		// Attachment messages: normalize and merge into last user message
		if msg.MessageType == types.MessageTypeAttachment {
			normalized := normalizeAttachmentForAPI(msg)
			if len(result) > 0 && result[len(result)-1].Role == types.RoleUser {
				last := result[len(result)-1]
				last.Content = append(last.Content, normalized.Content...)
				result[len(result)-1] = last
			} else {
				result = append(result, normalized)
			}
			continue
		}

		contentCopy := make([]types.ContentBlock, len(msg.Content))
		copy(contentCopy, msg.Content)
		contentCopy = injectTimestamp(contentCopy, msg)

		result = append(result, types.Message{
			// ID must survive: the content-replacement budget groups
			// tool_results by assistant message ID; dropping it here collapses
			// the whole conversation into one group and frozen accumulates
			// across turns (TS normalizeMessagesForAPI keeps message.id).
			ID:          msg.ID,
			Role:        msg.Role,
			Content:     contentCopy,
			MessageType: msg.MessageType,
		})
	}

	// Add cache_control to the last block of the last message.
	if len(result) > 0 {
		last := &result[len(result)-1]
		if len(last.Content) > 0 {
			lastBlock := &last.Content[len(last.Content)-1]
			lastBlock.CacheControl = &types.CacheControlConfig{Type: "ephemeral"}
		}
	}

	return result
}

// NormalizeMessagesForAPI filters messages before sending to the LLM API.
// Source: TS normalizeMessagesForAPI in utils/messages.ts:1989.
// Filters out system messages (compact boundaries, etc.) that are local
// metadata for tool search, not LLM context.
func NormalizeMessagesForAPI(messages []types.Message) []types.Message {
	result := make([]types.Message, 0, len(messages))
	for _, msg := range messages {
		if msg.Role == types.RoleSystem {
			continue
		}
		// Sanitize tool_use blocks with partial/invalid JSON input.
		// Stream interruption may leave tool_use input as incomplete JSON.
		// OpenAI-compatible APIs require valid JSON in function arguments.
		// Strip thinking blocks with empty Thinking field (left by
		// compact/storage) and sanitize tool_use input. Empty thinking
		// blocks cause "missing field thinking" API errors.
		n := 0
		for i := range msg.Content {
			if msg.Content[i].Type == types.ContentTypeThinking && msg.Content[i].Thinking == "" {
				continue
			}
			if msg.Content[i].Type == types.ContentTypeToolUse {
				if !json.Valid(msg.Content[i].Input) {
					msg.Content[i].Input = json.RawMessage("{}")
				}
			}
			if msg.Content[i].Type == types.ContentTypeToolResult {
				if len(msg.Content[i].Content) > 0 && !json.Valid(msg.Content[i].Content) {
					msg.Content[i].Content = json.RawMessage(`[{"type":"text","text":"[corrupted tool result — sanitized]"}]`)
				}
			}
			msg.Content[n] = msg.Content[i]
			n++
		}
		msg.Content = msg.Content[:n]
		if len(msg.Content) == 0 {
			continue
		}
		result = append(result, msg)
	}
	return result
}

// StripMediaFromMessages replaces image/video/document content blocks with
// [image]/[video]/[document] text placeholders so text-only models don't
// receive unsupported media payloads. Source: services/compact/compact.ts:145-200.
//
// Only user messages carry media (directly attached or nested inside
// tool_result content). Nested replacement is ONE level deep inside
// tool_result.content, matching the TS implementation exactly — no recursion.
// The input slice is not mutated; a new slice is returned.
func StripMediaFromMessages(messages []types.Message) []types.Message {
	result := make([]types.Message, 0, len(messages))
	for _, msg := range messages {
		if msg.Role != types.RoleUser {
			result = append(result, msg)
			continue
		}

		hasMediaBlock := false
		newContent := make([]types.ContentBlock, 0, len(msg.Content))
		for _, block := range msg.Content {
			switch {
			case block.Type == types.ContentTypeImage:
				hasMediaBlock = true
				newContent = append(newContent, types.NewTextBlock("[image]"))
			case block.Type == types.ContentTypeVideo:
				hasMediaBlock = true
				newContent = append(newContent, types.NewTextBlock("[video]"))
			case block.Type == types.ContentTypeDocument:
				hasMediaBlock = true
				newContent = append(newContent, types.NewTextBlock("[document]"))
			case block.Type == types.ContentTypeToolResult && len(block.Content) > 0:
				stripped, toolHasMedia := stripNestedMedia(block.Content)
				if toolHasMedia {
					hasMediaBlock = true
					block.Content = stripped
				}
				newContent = append(newContent, block)
			default:
				newContent = append(newContent, block)
			}
		}

		if !hasMediaBlock {
			result = append(result, msg)
			continue
		}
		msg.Content = newContent
		result = append(result, msg)
	}
	return result
}

// stripNestedMedia replaces image/video/document blocks inside a tool_result
// content JSON array ONE level deep. Source: compact.ts:166-176.
func stripNestedMedia(raw json.RawMessage) (json.RawMessage, bool) {
	var blocks []types.ContentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return raw, false
	}
	hasMedia := false
	for i, b := range blocks {
		switch b.Type {
		case types.ContentTypeImage:
			hasMedia = true
			blocks[i] = types.NewTextBlock("[image]")
		case types.ContentTypeVideo:
			hasMedia = true
			blocks[i] = types.NewTextBlock("[video]")
		case types.ContentTypeDocument:
			hasMedia = true
			blocks[i] = types.NewTextBlock("[document]")
		}
	}
	if !hasMedia {
		return raw, false
	}
	out, err := json.Marshal(blocks)
	if err != nil {
		return raw, false
	}
	return out, true
}

// applyBudget applies the per-message tool result budget to API messages.
// Converts types.Message → toolresult.BudgetMessage, runs the budget algorithm,
// then copies modified tool_result content back to the types.Message slice.
func (e *Engine) applyBudget(msgs []types.Message) []types.Message {
	if e.contentReplacementState == nil {
		return msgs
	}

	// Convert to budget messages.
	budgetMsgs := make([]toolresult.BudgetMessage, len(msgs))
	for i, msg := range msgs {
		blocks := make([]toolresult.BudgetBlock, len(msg.Content))
		for j, b := range msg.Content {
			blocks[j] = toolresult.BudgetBlock{
				Type:      string(b.Type),
				ID:        b.ID,
				Name:      b.Name,
				ToolUseID: b.ToolUseID,
				Content:   b.Content,
			}
		}
		budgetMsgs[i] = toolresult.BudgetMessage{
			ID:      msg.ID,
			Role:    string(msg.Role),
			Content: blocks,
		}
	}

	// Apply budget.
	skipNames := map[string]bool{"Read": true} // Read results are the LLM's working set; preview would force a re-Read, and exec-time 50K persistence already caps disasters
	e.contentReplacementMu.Lock()
	result, records := toolresult.EnforceToolResultBudget(budgetMsgs, e.contentReplacementState, e.sessionID, skipNames)
	e.contentReplacementMu.Unlock()

	// Persist records to transcript for session resume stability.
	if len(records) > 0 && e.recordWriter != nil {
		e.recordWriter(records)
	}

	// Copy modified content back.
	changed := false
	for i := range msgs {
		if result[i].Role != "user" {
			continue
		}
		for j := range result[i].Content {
			b := &result[i].Content[j]
			if b.Type == "tool_result" && !bytes.Equal(b.Content, msgs[i].Content[j].Content) {
				msgs[i].Content[j].Content = b.Content
				changed = true
			}
		}
	}

	if changed {
		e.logger.Debug("applyBudget: modified tool result content")
	}

	return msgs
}

// prepareAPIMessages runs the full marshal → expand → budget → normalize →
// strip → pairing pipeline that callLLM sends to the provider. Extracted so
// tests can exercise the exact production transformation chain.
func (e *Engine) prepareAPIMessages(ctx context.Context) []types.Message {
	apiMessages := e.marshalMessages()

	// Expand document reference blocks into text (parsed markdown from the
	// media parse cache). Runs right after marshal so every downstream stage
	// (budget, normalize, strip, pairing) sees plain text — this single choke
	// point covers the idle QueryWithContent path, the busy
	// processAttachments path, and restored-session history alike, mirroring
	// how image blocks flow through unchanged.
	for i := range apiMessages {
		apiMessages[i].Content = media.ExpandDocumentBlocks(ctx, apiMessages[i].Content)
	}

	// Apply per-message tool result budget (TS: applyToolResultBudget).
	// Replaces large tool results with previews when aggregate per-message
	// size exceeds 200K. Budget decisions are cached for prompt cache stability.
	//
	// MUST run before Normalize/Pairing (TS query.ts:379 runs it at query layer,
	// pairing is API layer claude.ts:1301): the budget groups tool_results by
	// assistant message ID, and EnsureToolResultPairing rebuilds messages
	// without IDs — running the budget after pairing collapses all turns into
	// one group and frozen accumulates across turns (every tiny result then
	// gets force-persisted once the group exceeds the limit).
	apiMessages = e.applyBudget(apiMessages)

	// Budget was the last consumer of message IDs (grouping). The Anthropic
	// path serializes Request.Messages verbatim, and TS never sends local
	// message IDs on the wire — clear them like the pairing rebuild does.
	for i := range apiMessages {
		apiMessages[i].ID = ""
	}

	// Filter out messages not intended for the LLM (system messages, etc.)
	// Source: TS normalizeMessagesForAPI — called before API call in claude.ts:1266.
	apiMessages = NormalizeMessagesForAPI(apiMessages)

	// Strip media blocks the current model can't accept. Text-only models
	// (e.g. glm-5.2) reject image/video content blocks with API errors.
	// Non-destructive: operates on the marshaled copy, not e.messages.
	// Only strip when BOTH image and video are unsupported: a model that
	// accepts either should let that media through rather than have it
	// replaced by a placeholder.
	if !e.SupportsModality("image") && !e.SupportsModality("video") {
		apiMessages = StripMediaFromMessages(apiMessages)
	}

	// Repair tool_use/tool_result pairing mismatches before sending to API.
	// Source: TS claude.ts:1301 — ensureToolResultPairing(messagesForAPI).
	return EnsureToolResultPairing(apiMessages)
}

func (e *Engine) AddSystemMessage(content string) {
	e.appendMessage(types.NewSystemMessage([]types.ContentBlock{
		types.NewTextBlock(content),
	}))
}

// Messages returns a copy of the current message history.
// Thread-safe: acquires RLock and returns a clone so callers can read
// without holding the lock (safe for concurrent access from TUI).
func (e *Engine) Messages() []types.Message {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return slices.Clone(e.messages)
}

func (e *Engine) snapshotQueryStart() {
	e.mu.Lock()
	e.queryStartMsgIdx = len(e.messages)
	e.mu.Unlock()
}

func (e *Engine) QueryStartMsgIdx() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.queryActive.Load() == 0 {
		return -1
	}
	return e.queryStartMsgIdx
}

// Tools returns the tool map used by the engine.
func (e *Engine) Tools() map[string]tool.Tool {
	return e.tools
}

// APIRequestDump holds the assembled request data for /context dump.
// Mirrors what callLLM would send to the API, but without side effects
// (no refreshTools, no applyBudget, no provider.Stream).
type APIRequestDump struct {
	Model         string
	MaxTokens     int
	ContextWindow int
	ContextTokens int
	IsSubagent    bool
	WorkingDir    string
	SystemPrompt  string
	Messages      []types.Message
	Tools         []llm.ToolDef
}

// DumpAPIRequest snapshots engine state and assembles the request as callLLM
// would, but without side effects. Differences from the real pipeline: skips
// refreshTools (uses current tool snapshot) and applyBudget / ID-clearing
// (no recordWriter side effect; IDs stay empty because marshalMessagesFrom
// never sets them).
// Used by /context dump for debugging.
func (e *Engine) DumpAPIRequest() *APIRequestDump {
	e.mu.RLock()
	messages := slicesCloneMessages(e.messages)
	toolsSnapshot := toolsClone(e.tools)
	toolSearchSnap := e.toolSearch
	toolOrderCopy := make([]string, len(e.toolOrder))
	copy(toolOrderCopy, e.toolOrder)
	systemPromptRaw := e.systemPrompt.Flatten()
	// Snapshot with systemPrompt so the dump shows one generation of the
	// prefix, not a refreshed head over a stale tail.
	ctxMap := e.userContextMap
	workingDir := e.workingDir
	isSubagent := e.isSubagent
	omitClaudeMd := e.omitClaudeMd
	model := e.model
	modalities := e.inputModalities
	maxTokens := e.maxTokens
	contextWindow := e.autoCompactConfig.ContextWindow
	contextTokens := e.ContextTokens
	e.mu.RUnlock()

	// ToolSearch filtering (pure function, no side effects).
	_, toolSearchActive := toolsSnapshot[ToolSearchToolName]
	var toolsToBuild []tool.Tool
	if toolSearchActive {
		activeTools, _, _ := FilterToolsForRequest(toolsSnapshot, toolSearchSnap, toolOrderCopy)
		if len(activeTools) > 0 {
			toolsToBuild = activeTools
		}
	}
	if len(toolsToBuild) == 0 {
		for _, name := range toolOrderCopy {
			if t, ok := toolsSnapshot[name]; ok && t.IsEnabled() && !tool.IsCodeOnly(t) {
				toolsToBuild = append(toolsToBuild, t)
			}
		}
	}
	toolDefs := buildToolDefs(toolsToBuild)

	// Marshal messages: deep copy + normalize (same as callLLM path).
	// We reuse marshalMessages logic but operate on our snapshot.
	// Since marshalMessages reads e.messages directly, we inline the
	// essential steps here on our snapshot.
	apiMessages := marshalMessagesFrom(messages)
	apiMessages = NormalizeMessagesForAPI(apiMessages)

	// Repair tool_use/tool_result pairing mismatches before sending to API.
	// Source: TS claude.ts:1301 — ensureToolResultPairing(messagesForAPI).
	apiMessages = EnsureToolResultPairing(apiMessages)
	// Intentionally skip applyBudget — it has a write side effect.

	// Prepend user context (CLAUDE.md/AGENTS.md); no currentDate — see the
	// matching callLLM site for why the date is not injected. Sub-agents are
	// not skipped: the dump has to mirror the request callLLM actually sends.
	if omitClaudeMd {
		filtered := make(map[string]string, len(ctxMap))
		for k, v := range ctxMap {
			if k != ctxbuild.KeyClaudeMd && k != ctxbuild.KeyProjectClaudeMd {
				filtered[k] = v
			}
		}
		ctxMap = filtered
	}
	if len(ctxMap) > 0 {
		ctxText := ctxbuild.BuildPrependUserContext(ctxMap)
		if ctxText != "" {
			ctxMsg := types.Message{
				Role:    types.RoleUser,
				Content: []types.ContentBlock{types.NewTextBlock(ctxText)},
				Flags:   types.FlagMeta,
			}
			apiMessages = append([]types.Message{ctxMsg}, apiMessages...)
		}
	}

	// Prepend deferred tools announcement.
	if toolSearchActive {
		_, deferredTools, _ := FilterToolsForRequest(toolsSnapshot, toolSearchSnap, toolOrderCopy)
		if ann := DeferredToolsAnnouncement(deferredTools); ann != "" && len(apiMessages) > 0 {
			prefixMsg := types.Message{
				Role:    types.RoleUser,
				Content: []types.ContentBlock{types.NewTextBlock(ann)},
			}
			apiMessages = append([]types.Message{prefixMsg}, apiMessages...)
		}
	}

	// Hot-load SYSTEM.md and SOUL.md — the shared expansion, byte-identical
	// to callLLM and the breakdown estimator.
	systemPromptRaw = ctxbuild.ExpandRequestStubs(systemPromptRaw, model, modalities)

	return &APIRequestDump{
		Model:         model,
		MaxTokens:     maxTokens,
		ContextWindow: contextWindow,
		ContextTokens: contextTokens,
		IsSubagent:    isSubagent,
		WorkingDir:    workingDir,
		SystemPrompt:  systemPromptRaw,
		Messages:      apiMessages,
		Tools:         toolDefs,
	}
}

// marshalMessagesFrom is a pure-function version of marshalMessages that
// operates on a pre-snapshotted message slice instead of reading e.messages.
func marshalMessagesFrom(messages []types.Message) []types.Message {
	var out []types.Message
	for _, msg := range messages {
		if msg.Role == types.RoleSystem {
			continue
		}
		// Deep copy content blocks.
		blocks := make([]types.ContentBlock, len(msg.Content))
		copy(blocks, msg.Content)
		blocks = injectTimestamp(blocks, msg)

		out = append(out, types.Message{
			Role:    msg.Role,
			Content: blocks,
			Flags:   msg.Flags,
		})
	}
	// Set cache_control on the last block of the last message.
	if len(out) > 0 && len(out[len(out)-1].Content) > 0 {
		last := &out[len(out)-1].Content[len(out[len(out)-1].Content)-1]
		if last.CacheControl == nil {
			last.CacheControl = &types.CacheControlConfig{Type: "ephemeral"}
		}
	}
	return out
}

// refreshTools rebuilds the tool map and order from the provider if set,
// then merges MCP tools from the registry.
// Called at the start of each callLLM so late-registered tools are visible.
func (e *Engine) refreshTools() {
	if e.toolsProvider == nil {
		return
	}
	e.tools = e.toolsProvider()

	// Merge MCP tools from registry into the tool map.
	for _, t := range e.MCPTools() {
		e.tools[t.Name()] = t
	}

	// Register MCP resource tools only when at least one server supports resources.
	// Source: client.ts:2171-2198 — conditional tool injection.
	// gbot unifies into one path — refreshTools rebuilds from scratch each call.
	if e.mcpRegistry != nil && e.mcpRegistry.HasResourceSupport() {
		// Name-collision guard: don't register if an MCP server already provides these tools.
		// Source: client.ts:2183-2190 — toolMatchesName check
		if _, exists := e.tools["ListMcpResources"]; !exists {
			e.tools["ListMcpResources"] = mcpresource.NewListMcpResources(e.mcpRegistry)
		}
		if _, exists := e.tools["ReadMcpResource"]; !exists {
			e.tools["ReadMcpResource"] = mcpresource.NewReadMcpResource(e.mcpRegistry)
		}
	}

	// Register ToolSearch when deferred tool count meets activation threshold.
	// Source: utils/toolSearch.ts — shouldEnableToolSearch
	deferredCount := 0
	for _, t := range e.tools {
		if tool.IsDeferred(t) {
			deferredCount++
		}
	}
	if deferredCount > 0 {
		if _, exists := e.tools[ToolSearchToolName]; !exists {
			e.tools[ToolSearchToolName] = toolsearch.New()
		}
	}

	e.toolOrder = make([]string, 0, len(e.tools))
	for name := range e.tools {
		e.toolOrder = append(e.toolOrder, name)
	}
	slices.Sort(e.toolOrder)
}

// ---------------------------------------------------------------------------
// MCP integration — tool merging + shutdown
// ---------------------------------------------------------------------------

// MCPTools returns MCP tools as tool.Tool adapters from the registry.
func (e *Engine) MCPTools() []tool.Tool {
	if e.mcpRegistry == nil {
		return nil
	}
	discovered := e.mcpRegistry.GetTools()
	tools := make([]tool.Tool, 0, len(discovered))
	for _, dt := range discovered {
		tools = append(tools, NewMCPTool(dt, e.mcpRegistry))
	}
	return tools
}

// AllTools returns the combined tool map including MCP tools.
func (e *Engine) AllTools() map[string]tool.Tool {
	result := make(map[string]tool.Tool, len(e.tools))
	maps.Copy(result, e.tools)
	for _, t := range e.MCPTools() {
		result[t.Name()] = t
	}
	return result
}

// RequestToolCount reports how many tools a callLLM request would carry:
// enabled non-code-only tools plus deferred ones only after discovery.
// FilterToolsForRequest is the single source for that selection — inventory
// displays (the TUI tool counter) must match the request, not the registry,
// or the number drifts with MCP connection timing.
func (e *Engine) RequestToolCount() int {
	merged := make(map[string]tool.Tool, len(e.tools))
	maps.Copy(merged, e.tools)
	for _, t := range e.MCPTools() {
		merged[t.Name()] = t
	}
	order := make([]string, 0, len(merged))
	for name := range merged {
		order = append(order, name)
	}
	slices.Sort(order)
	active, _, _ := FilterToolsForRequest(merged, e.toolSearch, order)
	return len(active)
}

// pendingMCPServerNames returns the names of MCP servers that are still connecting.
// Source: ToolSearchTool.ts:335-339 — getPendingServerNames()
func (e *Engine) pendingMCPServerNames() []string {
	if e.mcpRegistry == nil {
		return nil
	}
	return e.mcpRegistry.PendingServerNames()
}

// Close shuts down the engine and its MCP registry.
// goRun spawns an engine-owned background goroutine and tracks it in queryWg
// so Close can join it. Add happens on the caller side: a racing Close must
// never Wait an unregistered spawn.
func (e *Engine) goRun(f func()) {
	e.activeCancelMu.Lock()
	if e.closing {
		e.activeCancelMu.Unlock()
		return
	}
	e.queryWg.Add(1)
	e.activeCancelMu.Unlock()
	go func() {
		defer e.queryWg.Done()
		f()
	}()
}

func (e *Engine) Close() {
	// Cancel any in-flight attachment processing goroutine. closing flips
	// first: after this point beginQueryIfIdle refuses and goRun skips, so
	// the cancelled queries' endQuery tails cannot spawn unowned work.
	e.activeCancelMu.Lock()
	e.closing = true
	if e.activeCancel != nil {
		e.activeCancel()
		e.activeCancel = nil
	}
	e.activeCancelMu.Unlock()
	// Join the cancelled goroutines: their exit defers (PersistNewMessages)
	// must land before Close returns, or they outlive the caller — usually a
	// test, where the stray time.Now() then races an unrelated test's
	// time.Local pin. Bounded: a stuck goroutine must not hang Close.
	joined := make(chan struct{})
	go func() {
		e.queryWg.Wait()
		close(joined)
	}()
	select {
	case <-joined:
	case <-time.After(closeJoinTimeout):
		// The waiter goroutine stays parked until the stuck work finishes —
		// bounded by how many Closes time out, accepted trade-off.
		e.logger.Warn("engine:close_join_timeout", "session", e.sessionID, "cap", closeJoinTimeout)
	}

	// Stop the cron scheduler. The !isSubagent guard is load-bearing: sub-engines
	// alias the parent's toolRefs (NewSubEngine), and the session-notes extractor
	// closes a sub-engine mid-session — an unguarded stop would kill the parent's
	// scheduler. (The old scheduler-lock release rationale is gone with the lock.)
	if e.toolRefs.Cron != nil && !e.isSubagent {
		e.toolRefs.Cron.Stop()
	}

	if e.onCloseFn != nil {
		e.onCloseFn(e.sessionID)
	}

	if e.hooks != nil {
		_ = e.hooks.SessionEnd(e.jsHookCtx(context.Background()), &hooks.HookInput{
			HookEventName: string(hooks.HookSessionEnd),
			SessionID:     e.sessionID,
			Cwd:           e.getWorkingDir(),
		})
	}
}

func (e *Engine) SetOnClose(fn func(sessionID string)) {
	e.onCloseFn = fn
}

// MaxTokens returns the max tokens setting.
func (e *Engine) MaxTokens() int {
	return e.maxTokens
}

// TokenBudget returns the token budget setting.
func (e *Engine) TokenBudget() int {
	return e.tokenBudget
}

// Reset clears the conversation history.
func (e *Engine) Reset() {
	e.mu.Lock()
	e.messages = nil
	e.turnCount = 0
	e.ContextTokens = 0
	e.toolSearch = newToolSearchState()
	e.lastPersistedIdx = 0
	e.forkParentUUID = ""
	// Roll back the transient memory layer to the canonical base, then — after
	// the unlock, the promotion takes its own lock — re-read fresh memory: a
	// reset is a cache-cold moment, the new transcript's first request carries
	// the current index.
	e.systemPrompt = e.basePrompt
	e.mu.Unlock()
	e.PromoteTurnPrompt()
}

// NewSession creates a new empty session and resets engine state.
// The session is bound to this engine's EngineID for ListSessionsByEngine filtering.
func (e *Engine) NewSession(projectDir, title string) error {
	if e.store == nil {
		return fmt.Errorf("engine: no store")
	}
	session, err := e.store.CreateSessionWithEngine(projectDir, e.model, e.engineID)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	if title != "" {
		if err := e.store.UpdateSessionTitle(session.SessionID, title); err != nil {
			slog.Error("NewSession: set title", "error", err)
		}
	}
	e.Reset()
	e.mu.Lock()
	e.sessionID = session.SessionID
	e.projectDir = projectDir
	e.setTaskDirForSession(session.SessionID)
	// NewSession goes through Reset, which already rolled back the transient
	// layer; the fields below only rebind the session identity.
	e.mu.Unlock()
	return nil
}

// ForkSession forks the current session with the given title.
// Returns the forked messages for TUI to render.
func (e *Engine) ForkSession(title string) ([]types.Message, error) {
	forked, err := e.store.ForkSession(e.sessionID, 0, "")
	if err != nil {
		return nil, fmt.Errorf("fork session: %w", err)
	}
	if title != "" {
		if err := e.store.UpdateSessionTitle(forked.SessionID, title); err != nil {
			slog.Error("ForkSession: set title", "error", err)
		}
	}
	engineMsgs, err := e.LoadMessages(forked.SessionID)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.messages = engineMsgs
	e.sessionID = forked.SessionID
	e.markAllPersisted()
	e.forkParentUUID = ""
	e.setTaskDirForSession(forked.SessionID)
	// Roll back the transient memory layer to the canonical base, then — after
	// the unlock, the promotion takes its own lock — re-read fresh memory: a
	// fork is a cache-cold moment, the forked transcript's first request
	// carries the current index no matter how many promotions preceded the
	// switch.
	e.systemPrompt = e.basePrompt
	e.mu.Unlock()
	e.PromoteTurnPrompt()
	return engineMsgs, nil
}

// SwitchSession switches to an existing session by loading its messages.
// Returns the loaded messages for TUI to render.
func (e *Engine) SwitchSession(sessionID string) ([]types.Message, error) {
	// Reject sessions with no DB row: LoadChainMessages cannot distinguish
	// an empty session from a nonexistent one, and silently switching into
	// a ghost session bricks persistence for the engine (every append fails
	// the messages→sessions FK). restoreEngines relies on this error to
	// fall back to a fresh session.
	if e.store == nil {
		return nil, fmt.Errorf("switch session: no store")
	}
	ses, err := e.store.GetSession(sessionID)
	if err != nil {
		return nil, fmt.Errorf("switch session: %w", err)
	}
	engineMsgs, err := e.LoadMessages(sessionID)
	if err != nil {
		return nil, err
	}
	// Restore persisted usage before taking the lock (DB already read): the
	// context meter and auto-compact thresholds must reflect the target
	// session, not the one being left.
	ctxTokens := ses.ContextTokens
	e.mu.Lock()
	e.messages = engineMsgs
	e.sessionID = sessionID
	e.ContextTokens = ctxTokens
	e.markAllPersisted()
	e.forkParentUUID = ""
	e.setTaskDirForSession(sessionID)
	// Roll back the transient memory layer to the canonical base, then — after
	// the unlock, the promotion takes its own lock — re-read fresh memory: a
	// session switch is a cache-cold moment, the switched-to transcript's
	// first request carries the current index.
	e.systemPrompt = e.basePrompt
	e.mu.Unlock()
	e.PromoteTurnPrompt()
	return engineMsgs, nil
}

// appendMessage adds a message to the history under Lock.
func (e *Engine) appendMessage(msg types.Message) {
	e.mu.Lock()
	e.messages = append(e.messages, msg)
	e.mu.Unlock()
}

// appendInlineInterruptMessage appends [Request interrupted by user] to the
// last assistant message and emits text_start/delta/end so the frontend
// renders the marker as an assistant text block (not a user bubble).
//
// Two paths:
//   - autoRewind: when no real assistant content exists after the last
//     selectable user message, skip both mutation and emit. The connector's
//     autoRewind logic will rewind; appending the marker would pollute the
//     user query.
//   - emit: otherwise, find the last assistant message (searching backwards
//     because tool_result user messages may follow), append a text block,
//     run appendSyntheticToolResultsLocked for orphaned tool_use blocks,
//     and emit the contiguous text_start → text_delta → text_end triple
//     after releasing the mutex.
//
// Source: TS createUserInterruptionMessage + yieldMissingToolResultBlocks
// (query.ts:1015-1029) — generates synthetic tool_result blocks for all
// tool_use blocks in assistant messages when the abort signal fires.
func (e *Engine) appendInlineInterruptMessage() {
	e.mu.Lock()
	if len(e.messages) == 0 {
		e.mu.Unlock()
		return
	}
	lastUserIdx := utils.LastSelectableUserMessageIndex(e.messages)
	if lastUserIdx < 0 {
		e.mu.Unlock()
		return
	}
	if utils.MessagesAfterAreOnlySynthetic(e.messages, lastUserIdx) {
		e.mu.Unlock()
		return
	}
	var last *types.Message
	for i := len(e.messages) - 1; i >= 0; i-- {
		if e.messages[i].Role == types.RoleAssistant {
			last = &e.messages[i]
			break
		}
	}
	if last == nil {
		e.mu.Unlock()
		return
	}
	last.Content = append(last.Content, types.NewTextBlock(types.InterruptMessage))
	e.logger.Info("engine:append_inline_interrupt",
		"total_messages", len(e.messages),
		"content_blocks", len(last.Content))
	e.appendSyntheticToolResultsLocked()
	e.mu.Unlock()

	// Emit outside the lock — emitEvent takes coalesceMu (different mutex)
	// but emitting under e.mu would interleave confusingly with concurrent
	// readers. The text_end event flushes any pending textCoalesce buffer,
	// so the three events dispatch in order before any subsequent query_end.
	e.emitEvent(types.QueryEvent{Type: types.EventTextStart})
	e.emitEvent(types.QueryEvent{Type: types.EventTextDelta, Text: types.InterruptMessage})
	e.emitEvent(types.QueryEvent{Type: types.EventTextEnd})
}

// appendSyntheticToolResultsLocked generates synthetic tool_result blocks for
// any tool_use blocks in assistant messages that don't have a matching
// tool_result in subsequent user messages. Must be called with e.mu held.
func (e *Engine) appendSyntheticToolResultsLocked() {
	// Collect all tool_use IDs that already have matching tool_results.
	hasResult := make(map[string]bool)
	for _, msg := range e.messages {
		if msg.Role != types.RoleUser {
			continue
		}
		for _, block := range msg.Content {
			if block.Type == types.ContentTypeToolResult {
				hasResult[block.ToolUseID] = true
			}
		}
	}

	// Find orphaned tool_use IDs from all assistant messages.
	var orphans []string
	for _, msg := range e.messages {
		if msg.Role != types.RoleAssistant {
			continue
		}
		for _, block := range msg.Content {
			if block.Type == types.ContentTypeToolUse && !hasResult[block.ID] {
				orphans = append(orphans, block.ID)
			}
		}
	}

	if len(orphans) == 0 {
		return
	}

	// Build synthetic tool_result blocks for all orphaned tool_use IDs.
	blocks := make([]types.ContentBlock, 0, len(orphans))
	for _, id := range orphans {
		blocks = append(blocks, CreateSyntheticErrorBlock(id, AbortReasonUserInterrupted))
	}

	synthMsg := types.NewUserMessage(blocks)
	e.messages = append(e.messages, synthMsg)
}

// appendMessages adds multiple messages to the history under Lock.
func (e *Engine) appendMessages(msgs []types.Message) {
	e.mu.Lock()
	e.messages = append(e.messages, msgs...)
	e.mu.Unlock()
}

// setMessages replaces the message history under Lock.
func (e *Engine) setMessages(msgs []types.Message) {
	e.mu.Lock()
	e.messages = msgs
	RestoreToolSearchState(msgs, e.toolSearch)
	e.mu.Unlock()
}

// SetMessages replaces the engine's message history under Lock.
func (e *Engine) SetMessages(msgs []types.Message) {
	e.setMessages(msgs)
}

// SetFileHistory sets the file history tracker for rewind/restore.
// Must be called after Engine construction, before any tool execution.
// Sub-engines inherit the same Tracker automatically.
func (e *Engine) SetFileHistory(fh *filehistory.Tracker) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.fileHistory = fh
}

// SetFileHistoryWriter sets the persistence callback for file history state.
// Called after each MakeSnapshot to persist state across session restarts.
// SetFileHistory must be called before SetFileHistoryWriter.
func (e *Engine) SetFileHistoryWriter(fn func(filehistory.FileHistoryState)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.fileHistoryWriter = fn
}

// markAllPersisted resets lastPersistedIdx to len(e.messages).
// Called after operations that replace e.messages and already persisted them:
// compact (RecordCompact), SetStore, NewSession, ForkSession, SwitchSession.
// MUST be called under e.mu.Lock().
func (e *Engine) markAllPersisted() {
	e.lastPersistedIdx = len(e.messages)
}

// SetStore wires the short-term store for persistence.
// lastPersistedIdx is initialized via markAllPersisted() — an initial value that
// will be overwritten by lifecycle methods (NewSession, SwitchSession).
func (e *Engine) SetStore(store *short.Store, projectDir string) {
	e.mu.Lock()
	e.store = store
	e.projectDir = projectDir
	e.markAllPersisted()
	e.forkParentUUID = ""
	e.mu.Unlock()
}

// persistContextTokens saves the current ContextTokens to the session store.
// Called after API responses, autocompact, and rewind — all places that update
// ContextTokens — so restarts can restore the value for /context.
// Caller must NOT hold e.mu (uses RLock internally).
func (e *Engine) persistContextTokens() {
	e.mu.RLock()
	store := e.store
	sid := e.sessionID
	tokens := e.ContextTokens
	e.mu.RUnlock()
	if store == nil || sid == "" {
		return
	}
	if err := store.UpdateContextTokens(sid, tokens); err != nil {
		slog.Error("persistContextTokens", "error", err, "session", sid)
	}
}

// persistContextTokensLocked is the same as persistContextTokens but for call
// sites that already hold e.mu for writing. Reads fields directly without
// re-acquiring the lock.
func (e *Engine) persistContextTokensLocked() {
	store := e.store
	sid := e.sessionID
	tokens := e.ContextTokens
	if store == nil || sid == "" {
		return
	}
	if err := store.UpdateContextTokens(sid, tokens); err != nil {
		slog.Error("persistContextTokensLocked", "error", err, "session", sid)
	}
}

// HasStore returns true if the engine has a persistence store wired.
func (e *Engine) HasStore() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.store != nil
}

// Store returns the engine's short-term memory store (nil if unset).
// Callers that need to share the store across engines (e.g. App.createNewEngine
// wiring a new engine to the same SQLite DB) use this accessor.
func (e *Engine) Store() *short.Store {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.store
}

// LastPersistedIdx returns the count of messages that have been persisted.
func (e *Engine) LastPersistedIdx() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.lastPersistedIdx
}

// ListSessions returns sessions for the current project directory.
func (e *Engine) ListSessions(limit int) ([]*short.Session, error) {
	e.mu.RLock()
	store := e.store
	projectDir := e.projectDir
	engineID := e.engineID
	e.mu.RUnlock()
	if store == nil {
		return nil, fmt.Errorf("engine: no store")
	}
	return store.ListSessionsByEngine(projectDir, engineID, limit)
}

// PruneEmptySessions deletes orphan sessions (no messages, no title) in the
// current project directory. Called before opening the session picker so the
// list isn't polluted by /clear sessions that were never used.
func (e *Engine) PruneEmptySessions() ([]string, error) {
	e.mu.RLock()
	store := e.store
	projectDir := e.projectDir
	e.mu.RUnlock()
	if store == nil {
		return nil, fmt.Errorf("engine: no store")
	}
	return store.PruneEmptySessions(projectDir)
}

// RewindResult contains information about what was rewound.
type RewindResult struct {
	MessageCount  int      // number of messages after rewind
	RestoredFiles []string // files restored to pre-edit state
	// RestoreErr is a file-restore failure that did not abort the rewind
	// (e.g. a backup file was lost to the pre-fix eviction bug). The message
	// truncation succeeded either way; callers/UI must surface this to
	// distinguish a partial restore from a clean one.
	RestoreErr error
}

// RewindScope controls what RewindToScoped affects.
type RewindScope int

const (
	RewindAll          RewindScope = iota // messages + files (default, same as RewindTo)
	RewindMessagesOnly                    // truncate messages + records, keep files
	RewindFilesOnly                       // restore files, keep messages
)

// RewindTo truncates conversation to messages[:idx] and restores file history.
// Equivalent to RewindToScoped(idx, RewindAll).
// Returns RewindResult with info about what was restored, or error if idx is invalid.
// Thread-safe: acquires Engine lock internally.
func (e *Engine) RewindTo(idx int) (*RewindResult, error) {
	return e.RewindToScoped(idx, RewindAll)
}

// RewindToScoped rewinds the conversation and/or files based on scope.
// Thread-safe: acquires Engine lock internally.
func (e *Engine) RewindToScoped(idx int, scope RewindScope) (*RewindResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if idx < 0 || idx > len(e.messages) {
		return nil, fmt.Errorf("rewind index %d out of range [0, %d]", idx, len(e.messages))
	}

	result := &RewindResult{}

	// Derive snapshot messageID BEFORE truncating messages.
	// Source: TS MessageSelector.tsx uses preselectedMessage.uuid directly for
	// both fileHistoryGetDiffStats and fileHistoryRewind. No backwards search.
	var snapshotID string
	if e.fileHistory != nil && idx < len(e.messages) {
		snapshotID = e.messages[idx].ID
	}

	switch scope {
	case RewindAll, RewindMessagesOnly:
		// Truncate messages + rebuild toolSearch
		e.messages = e.messages[:idx]
		RestoreToolSearchState(e.messages, e.toolSearch)
		result.MessageCount = len(e.messages)
		// TS align: tokenCountWithEstimation is lazy/derived from messages,
		// so after rewind it naturally returns the correct count. gbot stores
		// ContextTokens, so recalculate from remaining messages with usage.
		// Locked variant: RewindToScoped holds e.mu in write mode.
		e.ContextTokens = e.tokenCountWithEstimationLocked(e.messages)
		e.persistContextTokensLocked()
	}

	if scope == RewindAll || scope == RewindFilesOnly {
		result.MessageCount = len(e.messages)
	}

	// Restore file history using snapshot-based API.
	// Source: TS uses preselectedMessage.uuid directly for rewind and truncation.
	if e.fileHistory != nil && snapshotID != "" {
		switch scope {
		case RewindAll:
			restored, err := e.fileHistory.Rewind(snapshotID)
			if err != nil {
				e.logger.Error("engine:rewind:file_restore_failed", "err", err)
				result.RestoreErr = err
			} else {
				result.RestoredFiles = restored
			}
		case RewindFilesOnly:
			restored, err := e.fileHistory.RewindFilesOnly(snapshotID)
			if err != nil {
				e.logger.Error("engine:rewind:file_restore_failed", "err", err)
				result.RestoreErr = err
			} else {
				result.RestoredFiles = restored
			}
		case RewindMessagesOnly:
			e.fileHistory.TruncateSnapshotsFrom(snapshotID)
		}
	}

	// Capture fork point if rewind crosses persisted boundary.
	// Direct field access — RewindToScoped already holds e.mu.Lock().
	if (scope == RewindAll || scope == RewindMessagesOnly) &&
		e.store != nil && e.sessionID != "" && idx < e.lastPersistedIdx {
		if idx > 0 {
			e.forkParentUUID = e.messages[idx-1].ID
		} else {
			e.forkParentUUID = ""
		}
		e.lastPersistedIdx = idx
	}

	return result, nil
}

// SetSessionID sets the session ID for this engine.
func (e *Engine) SetSessionID(id string) {
	e.mu.Lock()
	e.sessionID = id
	e.setTaskDirForSession(id)
	e.mu.Unlock()
}

// SessionID returns the current session ID.
func (e *Engine) SessionID() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.sessionID
}

// TaskList returns this engine's task list. Returns nil on sub-engines
// (NewSubEngine does not populate taskList). e.taskList is write-once
// (assigned once in New, never reassigned); *task.List guards its own
// fields with its internal mutex. The RLock here only protects the
// struct field read itself.
func (e *Engine) TaskList() *task.List {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.taskList
}

// setTaskDirForSession resolves ~/.gbot/tasks/<sanitized sessionID> and points
// this engine's taskList at it. Called from every session lifecycle method so
// /new, /switch, /resume, /rewind, /fork, and restart all pick up the right
// task directory. No-op for sub-engines (nil taskList) and empty sessionID.
func (e *Engine) setTaskDirForSession(sessionID string) {
	if e.taskList == nil || sessionID == "" {
		return
	}
	dir, err := task.TasksDir(sessionID)
	if err != nil {
		slog.Warn("engine: tasks dir resolve failed", "sessionID", sessionID, "error", err)
		return
	}
	// SetDir only records the path now that dir creation is lazy; the error
	// return stays for interface stability but cannot fire today.
	_ = e.taskList.SetDir(dir)
}

// EngineID returns the owning EngineManager ID for this engine.
func (e *Engine) EngineID() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.engineID
}

// SetEngineID overrides the owning EngineManager ID. Called by EngineManager.Add
// to bind an engine to a specific ID (e.g. when loading from meta.json).
func (e *Engine) SetEngineID(id string) {
	e.mu.Lock()
	e.engineID = id
	e.mu.Unlock()
}

// SetModel sets the model name for subsequent API calls.
func (e *Engine) SetModel(model string) {
	e.mu.Lock()
	e.model = model
	e.mu.Unlock()
}

// Provider returns the LLM provider used for API calls.
func (e *Engine) Provider() llm.Provider {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.provider
}

// SetProvider replaces the LLM provider for subsequent API calls.
func (e *Engine) SetProvider(provider llm.Provider) {
	e.mu.Lock()
	e.provider = provider
	e.mu.Unlock()
}

// SetCompactor configures the auto-compact compactor and threshold.
// Call after engine construction when the store is available.
func (e *Engine) SetCompactor(c Compactor, cfg AutoCompactConfig) {
	e.mu.Lock()
	e.compactor = c
	e.autoCompactConfig = cfg
	e.mu.Unlock()
}

// RegisterPostTurnHook adds a hook to be called after each successful agentic turn.
// TS source: registerPostSamplingHook in postSamplingHooks.ts.
func (e *Engine) RegisterPostTurnHook(hook PostTurnHook) {
	e.mu.Lock()
	e.postTurnHooks = append(e.postTurnHooks, hook)
	e.mu.Unlock()
}

// firePostTurnHooks calls all registered post-turn hooks.
// Only fires when auto-compact is enabled (ContextWindow > 0), matching TS behavior
// where session memory depends on auto-compact. Hooks run sequentially; errors are
// logged but do not abort the loop (fire-and-forget).
// TS source: executePostSamplingHooks in postSamplingHooks.ts.
func (e *Engine) firePostTurnHooks(ctx context.Context) {
	if e.isSubagent || e.autoCompactConfig.ContextWindow <= 0 {
		return
	}
	e.mu.RLock()
	hooks := make([]PostTurnHook, len(e.postTurnHooks))
	copy(hooks, e.postTurnHooks)
	msgs := e.messages
	src := e.querySource()
	e.mu.RUnlock()
	for _, hook := range hooks {
		func() {
			defer func() {
				if r := recover(); r != nil {
					e.logger.Warn("post-turn hook panicked", "error", r)
				}
			}()
			hook(ctx, msgs, e.ContextTokens, src)
		}()
	}
}

// SetRecordWriter configures the callback for persisting ContentReplacementRecords.
// TS: writeToTranscript callback (toolResultStorage.ts:924-936).
func (e *Engine) SetRecordWriter(fn func([]toolresult.ContentReplacementRecord)) {
	e.mu.Lock()
	e.recordWriter = fn
	e.mu.Unlock()
}

// UpdateAutoCompactConfig updates only the auto-compact configuration
// without replacing the compactor. Used during model switch to update
// context window and max tokens.
func (e *Engine) UpdateAutoCompactConfig(cfg AutoCompactConfig) {
	e.mu.Lock()
	e.autoCompactConfig = cfg
	e.mu.Unlock()
}

// SetSessionMemory configures the session memory manager for this engine.
// Also registers the session memory extraction as a post-turn hook.
// TS source: sessionMemory.ts:357 — initSessionMemory.
func (e *Engine) SetSessionMemory(sm *session.SessionMemory) {
	e.mu.Lock()
	e.sessionMemory = sm
	e.mu.Unlock()

	if sm != nil {
		e.RegisterPostTurnHook(func(ctx context.Context, messages []types.Message, currentTokens int, querySource string) {
			// Only extract on main thread — TS: querySource check
			if !isMainThreadSource(querySource) {
				return
			}
			if !sm.ShouldExtract(currentTokens, messages) {
				return
			}
			// Count tool calls in last assistant turn
			toolCalls := 0
			for _, message := range slices.Backward(messages) {
				if message.Role == types.RoleAssistant {
					for _, block := range message.Content {
						if block.Type == types.ContentTypeToolUse {
							toolCalls++
						}
					}
					break
				}
			}
			sm.RecordToolCalls(toolCalls)

			// Run extraction asynchronously — TS: extractSessionMemory runs in background via runForkedAgent.
			// Deliberately not goRun-tracked: it runs under WithoutCancel by
			// design (survives ESC) and Close cannot cancel it; joining would
			// stall Close on an unbounded forked agent.
			go func() {
				if err := sm.Extract(context.WithoutCancel(ctx), messages, currentTokens); err != nil {
					e.logger.Warn("session memory extraction failed", "error", err)
				}
			}()
		})
	}
}

// SessionMemory returns the wired session memory (nil if not configured).
func (e *Engine) SessionMemory() *session.SessionMemory {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.sessionMemory
}

// ContextWindow returns the configured context window size in tokens.
func (e *Engine) ContextWindow() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.autoCompactConfig.ContextWindow
}

// GetContextTokens returns the current context token count (thread-safe).
// Used by TUI to read ContextTokens without racing with the query goroutine.
func (e *Engine) GetContextTokens() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ContextTokens
}

// SetContextTokens sets the total context token count. Used by tests and
// internal callers that need to simulate API response state without
// actually calling the LLM.
func (e *Engine) SetContextTokens(n int) {
	e.mu.Lock()
	e.ContextTokens = n
	e.mu.Unlock()
}

// PersistContextTokens exports persistContextTokens for use by external
// test packages that need to verify persistence behavior.
func (e *Engine) PersistContextTokens() {
	e.persistContextTokens()
}

// SetMaxTokens updates the max output tokens for the current model.
// Called during model switch to reflect the new model's capabilities.
func (e *Engine) SetMaxTokens(n int) {
	e.mu.Lock()
	e.maxTokens = n
	e.mu.Unlock()
}

func (e *Engine) SetInputModalities(modalities []string) {
	e.mu.Lock()
	e.inputModalities = modalities
	e.mu.Unlock()
}

// SupportsModality returns true if the current model accepts the given input
// type (e.g. "image", "video"). Never returns true for an unknown modality:
// every engine is initialized with at least ["text"] by New()/NewSubEngine().
func (e *Engine) SupportsModality(modality string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return slices.Contains(e.inputModalities, modality)
}

// ---------------------------------------------------------------------------
// TaggedDispatcher — wraps parent dispatcher to inject AgentMeta into sub-agent events
// ---------------------------------------------------------------------------

// taggedDispatcher wraps an types.EventDispatcher and injects AgentMeta into every event.
// Used by sub-engines so their tool events reach the parent TUI with agent context.
type taggedDispatcher struct {
	parent types.EventDispatcher
	meta   *types.AgentMeta
}

func (d *taggedDispatcher) Dispatch(event types.QueryEvent) {
	// Preserve the deepest agent meta. When a grandchild event bubbles up
	// through sub → main, each layer's taggedDispatcher used to overwrite
	// event.Agent, leaving the TUI with the outermost (least-nested) meta
	// and causing grandchildren to render at their parent's indent.
	// Keep the first (deepest) assignment; outer layers only forward.
	if event.Agent == nil {
		event.Agent = d.meta
	}
	slog.Info("tagged:dispatch", "type", event.Type, "agentType", d.meta.AgentType, "parentID", d.meta.ParentToolUseID, "depth", d.meta.Depth, "jobID", d.meta.JobID, "toolID", eventToolID(event), "eventAgentDepth", agentDepthField(event.Agent), "text", truncate(event.Text, 40))
	d.parent.Dispatch(event)
}

// agentDepthField safely extracts Depth from a possibly-nil AgentMeta for logging.
func agentDepthField(m *types.AgentMeta) int {
	if m == nil {
		return -1
	}
	return m.Depth
}

// eventToolID extracts the tool use ID from an event for logging, or "" if none.
func eventToolID(event types.QueryEvent) string {
	if event.ToolUse != nil {
		return event.ToolUse.ID
	}
	return ""
}

// ---------------------------------------------------------------------------
// Sub-engine support — source: tools/AgentTool/runAgent.ts:330-500
// ---------------------------------------------------------------------------

// SubEngineOptions configures the creation of a sub-engine for agent execution.
type SubEngineOptions struct {
	SystemPrompt    string               // sub-agent's system prompt
	Tools           map[string]tool.Tool // filtered tool set
	MaxTurns        int                  // 0 = no limit
	Model           string               // "" = inherit from parent; bare name only — switching provider is RunAgent's job (SetProvider after construction)
	ParentToolUseID string               // parent Agent tool call ID for event tagging
	AgentType       string               // "General", "Explore", "Planner", etc.
	WorkingDir      string               // absolute cwd override; "" = inherit the parent's live dir
	JobID           string               // enclosing background job id; "" = none (stamped onto the dispatcher meta and inherited by deeper sync spawns)
}

// NewSubEngine creates a new Engine that shares the Provider and Logger
// with the parent but has fully independent state (messages, tools, budget).
// Source: runAgent.ts:330-500 — runAgent setup phase
func (e *Engine) NewSubEngine(opts SubEngineOptions) *Engine {
	model := e.model
	if opts.Model != "" {
		model = opts.Model
	}

	// Build toolOrder from the filtered tool set
	var toolOrder []string
	for name := range opts.Tools {
		toolOrder = append(toolOrder, name)
	}
	slices.Sort(toolOrder)

	// If parent has a dispatcher, wrap it to tag sub-agent events.
	var dispatcher types.EventDispatcher
	if e.dispatcher != nil && opts.ParentToolUseID != "" {
		depth := e.agentMetaDepth + 1
		dispatcher = &taggedDispatcher{
			parent: e.dispatcher,
			meta: &types.AgentMeta{
				ParentToolUseID: opts.ParentToolUseID,
				AgentType:       opts.AgentType,
				Depth:           depth,
				JobID:           opts.JobID,
			},
		}
	}

	// Sub-engines inherit the parent's live dir at construction (their
	// session-start dir) unless the caller pins an absolute override — the
	// Agent tool's cwd parameter does, and the executor's working-dir supplier
	// reads this field, so tools resolve relative paths under the override.
	subWorkingDir := e.getWorkingDir()
	if opts.WorkingDir != "" {
		subWorkingDir = opts.WorkingDir
	}

	// Clone under the lock: a concurrent applyBudget on the parent would
	// otherwise iterate+write the same maps (fatal throw, see field comment).
	e.contentReplacementMu.Lock()
	subBudgetState := toolresult.CloneContentReplacementState(e.contentReplacementState)
	e.contentReplacementMu.Unlock()
	return &Engine{
		provider:        e.provider,
		tools:           opts.Tools,
		toolOrder:       toolOrder,
		model:           model,
		inputModalities: e.inputModalities,
		maxTokens:       e.maxTokens,
		logger:          e.logger,
		messages:        []types.Message{},
		tokenBudget:     0, // sub-agents bypass budget checks via isSubagent
		turnCount:       0,
		dispatcher:      dispatcher,
		attachments:     &attachment.Queue{},
		reminderEngine:  attachment.NewReminderEngine(attachment.NewTaskReminderProvider()),
		isSubagent:      true,
		agentMetaDepth:  e.agentMetaDepth + 1,
		jobID:           opts.JobID,
		agentType:       opts.AgentType,
		maxTurns:        subMaxTurns(opts.MaxTurns),
		// Share the parent's context map as it stands right now (read-only;
		// omitClaudeMd filtering copies) — a sub-agent must inject the same
		// CLAUDE.md the parent would, from the same construction-time dir.
		// contextRefresher is deliberately left nil: the sub-engine keeps this
		// snapshot for its whole life, so a parent compaction cannot rewrite
		// a running sub-agent's instructions mid-task.
		userContextMap: e.userContext(),
		// sharedDeps propagates so sub-agents can themselves spawn
		// sub-agents (grandchildren). Without this, AgentTool.Call inside
		// a sub-agent hits RunAgent's "sharedDeps is nil" guard and the
		// grandchild never runs — e.g. Planner (a sub-agent) trying to
		// dispatch parallel explore agents fails on every call.
		sharedDeps: e.sharedDeps,
		// toolRefs rides along so the sub-engine's dispatches land in the
		// parent engine's hook session. The sub-engine's TOOLS are fresh
		// CreateTools instances (RunAgent builds subRefs per sub-agent —
		// see bootstrap.go), but its lifecycle events (SubagentStop) are
		// parent-engine events: js hooks must resolve the parent's REPL or
		// they fall back to the process-global default and lose the engine
		// binding.
		toolRefs:                e.toolRefs,
		compactor:               e.compactor,
		autoCompactConfig:       e.autoCompactConfig,
		mcpRegistry:             e.mcpRegistry,
		hooks:                   e.hooks,
		permissionChecker:       e.permissionChecker,
		contentReplacementState: subBudgetState,
		toolSearch:              newToolSearchState(), // fresh state; parent tools inherited via opts.Tools
		sessionID:               e.sessionID + "-sub-" + fmt.Sprintf("%d", subEngineSeq.Add(1)),
		onCloseFn:               e.onCloseFn,
		fileHistory:             e.fileHistory, // share same Tracker — sub-agent edits tracked too
		// The two engines never sync after construction — a sub-agent's cd must
		// not move the parent's cwd. originalWorkingDir stays the session
		// start, matching TS's single global originalCwd.
		workingDir:         subWorkingDir,
		originalWorkingDir: e.originalWorkingDir,
		// The literal prompt doubles as the sub-engine's base: the sub-engine
		// never promotes (no refresher), but session-switch rollbacks assign
		// basePrompt wholesale, and a nil base would wipe the literal.
		systemPrompt: ctxbuild.LiteralSystemPrompt(opts.SystemPrompt),
		basePrompt:   ctxbuild.LiteralSystemPrompt(opts.SystemPrompt),
		senders:      make(map[string]send.FileSender),
	}
}

// isBuiltInAgent returns true for built-in agent types: hardcoded
// General/Explore plus bundled Planner/Executor/Reviewer.
// Custom user/project agents return false and route to QuerySourceAgentCustom.
func isBuiltInAgent(agentType string) bool {
	if agentType == "" {
		return false
	}
	switch agentType {
	case "General", "Explore", "Plan", "Planner", "Executor", "Reviewer":
		return true
	}
	// Consult the loader (when initialized) so future bundled agents are
	// recognized without updating this switch.
	if def, err := agenttool.GetAgentDefinition(agentType); err == nil && def != nil {
		return def.Source == types.AgentSourceBuiltIn
	}
	return false
}

// taskListReaderAdapter wraps engine's *task.List to satisfy
// attachment.TaskListReader without leaking engine internals.
type taskListReaderAdapter struct {
	list *task.List
}

func (a *taskListReaderAdapter) ListPending() ([]attachment.TaskItem, error) {
	if a.list == nil {
		return nil, nil
	}
	tasks, err := a.list.ListTasks()
	if err != nil {
		return nil, err
	}
	var items []attachment.TaskItem
	for _, t := range tasks {
		if t.Status == task.StatusPending || t.Status == task.StatusInProgress {
			items = append(items, attachment.TaskItem{
				ID:          t.ID,
				Subject:     t.Subject,
				Status:      string(t.Status),
				Description: t.Description,
			})
		}
	}
	return items, nil
}

// querySource returns the query source identifier for prompt caching and token pruning.
// Source: utils/promptCategory.ts:16-28 — getQuerySourceForAgent()
func (e *Engine) querySource() string {
	if !e.isSubagent {
		return QuerySourceReplMainThread
	}
	// Forked agents with recursion guards — must return their dedicated
	// QuerySource constant so shouldAutoCompact can prevent deadlocks.
	if e.agentType == "compact" {
		return QuerySourceCompact
	}
	if e.agentType == "session_memory" {
		return QuerySourceSessionMemory
	}
	if e.agentType == "auto_dream" {
		return QuerySourceAutoDream
	}
	if isBuiltInAgent(e.agentType) {
		return "agent:builtin:" + e.agentType
	}
	return QuerySourceAgentCustom
}

// QueryWithContent runs the agentic loop with the given user content blocks
// (text + image). Like Query but for callers (the WeChat connector) that have
// already assembled content blocks rather than a plain string. Emits
// EventQueryStart with the assembled message so subscribers (TUI, connector)
// render it. Async — returns immediately; results arrive via the event stream.
func (e *Engine) QueryWithContent(ctx context.Context, content []types.ContentBlock, systemPrompt string) {
	ctx, cancel := context.WithCancel(ctx)
	token := e.beginQuery(cancel)
	if token == 0 {
		cancel()
		e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: errors.New("engine: query on closed engine")})
		return
	}
	e.goRun(func() {
		defer e.endQuery(token)
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				slog.Error("engine: panic in queryLoop", "error", r, "stack", string(debug.Stack()))
				e.emitEvent(types.QueryEvent{Type: types.EventQueryEnd, Error: fmt.Errorf("internal error: %v", r)})
			}
		}()
		e.queryLoopWithContent(ctx, content, systemPrompt)
	})
}

// RunForkedQuery executes the agentic turn loop starting from
// pre-constructed messages (no user message injection). Used by fork agents
// that build their own conversation history.
func (e *Engine) RunForkedQuery(ctx context.Context, messages []types.Message, systemPrompt string) QueryResult {
	ctx, cancel := context.WithCancel(ctx)
	token := e.beginQuery(cancel)
	if token == 0 {
		cancel()
		return QueryResult{Error: errors.New("engine: query on closed engine")}
	}
	defer e.endQuery(token)
	defer cancel()
	e.setMessages(messages)
	// Set currentTurnMsgID from the last user message in the provided messages.
	// Used by TrackEdit and MakeSnapshot for consistent messageID.
	e.currentTurnMsgID = ""
	for _, message := range slices.Backward(messages) {
		if message.Role == types.RoleUser {
			e.currentTurnMsgID = message.ID
			break
		}
	}
	result := e.runTurns(ctx, systemPrompt)
	result.Reply = lastAssistantText(result.Messages)
	return result
}

// Model returns the engine's model name.
func (e *Engine) Model() string { return e.model }

// ProjectDir returns the current project directory. Read-locked because
// NewSession/SwitchSession mutate e.projectDir under the write lock.
func (e *Engine) ProjectDir() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.projectDir
}

// SystemPrompt returns the stored system prompt bytes. The spec is immutable,
// so the value read under the lock stays valid after it is released: a
// concurrent swap installs a different pointer, never rewrites this one.
func (e *Engine) SystemPrompt() string {
	e.mu.RLock()
	spec := e.systemPrompt
	e.mu.RUnlock()
	return spec.Flatten()
}

// IsBusy reports whether a query, attachment-processing turn, or manual
// compact is running.
func (e *Engine) IsBusy() bool {
	return e.queryActive.Load() != 0 || e.compacting.Load()
}

// AttachmentsLen returns the number of items in the attachment queue.
func (e *Engine) AttachmentsLen() int {
	return e.attachments.Len()
}

// SetSystemPrompt stores a hand-set system prompt as a single anonymous
// block — dream's static prompt, sub-engine prompts, tests. No sources, so
// the breakdown attributes nothing from a prompt it never assembled.
func (e *Engine) SetSystemPrompt(sp string) {
	e.SetSystemPromptSpec(ctxbuild.LiteralSystemPrompt(sp))
}

// SetSystemPromptSpec installs a canonical base spec wholesale: basePrompt
// and systemPrompt both take it — the effective prompt equals the base until
// the next cold moment (boot, session switch/fork/Reset, refresh) promotes
// fresh memory. Callers installing a spec that already carries a memory
// block get it double-billed on the next promotion; production wiring
// installs memoryless canonicals (see BuildSystemPromptSpec). The whole value
// is swapped in one lock hold: string and sources never tear apart, which is
// the invariant every reader below relies on.
func (e *Engine) SetSystemPromptSpec(sp *ctxbuild.SystemPrompt) {
	if sp == nil {
		sp = ctxbuild.LiteralSystemPrompt("")
	}
	e.mu.Lock()
	e.basePrompt = sp
	e.systemPrompt = sp
	e.mu.Unlock()
}

// SetContextRefresher injects the callback that rebuilds the prompt-cache
// prefix halves. See refreshContext for when it runs.
func (e *Engine) SetContextRefresher(fn func() (systemPrompt *ctxbuild.SystemPrompt, userContext map[string]string)) {
	e.mu.Lock()
	e.contextRefresher = fn
	e.mu.Unlock()
}

// userContext returns the current claudeMd/projectMd map. The reference is
// taken under the read lock and then used unlocked: a refresh assigns a fresh
// map rather than editing this one, so a reader can never see a torn map, only
// the old or the new one.
func (e *Engine) userContext() map[string]string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.userContextMap
}

// refreshContext re-reads the system prompt and the CLAUDE.md/AGENTS.md context
// and swaps both in, reporting whether a refresh actually happened — callers
// inside a turn loop need the bool to replace a system prompt they already
// captured as a parameter. It runs after a compaction and from the exported
// RefreshContext (the wui config card's reload button): both are moments the
// prompt-cache prefix is either already destroyed by the new summary or
// deliberately traded for fresh config, so any miss this rebuild costs is
// absorbed by a miss we are already paying.
//
// Unconditional on purpose. A rebuild with nothing edited usually lands on the
// same bytes and so still hits, since caching keys on content, not object
// identity; it is not guaranteed to (the runtime section re-detects the repo
// root and the LSP list, which changes while servers start up), and that is
// acceptable because the compaction that triggered the rebuild already cost the
// prefix. Change detection would add state that can go stale and buy nothing.
func (e *Engine) refreshContext() bool {
	e.mu.RLock()
	refresh := e.contextRefresher
	e.mu.RUnlock()
	if refresh == nil {
		return false
	}
	// Built outside the lock: it does file I/O, and mu is held by the request
	// path on every turn. The critical section below stays two assignments with
	// no calls inside, which is what keeps it deadlock-free.
	spec, userContext := refresh()
	// A nil spec means "the refresher produced nothing": install the empty
	// literal and inject no memory — a placeholder bolted onto an empty
	// literal would fabricate half a prompt, not extend one.
	eff := spec
	if spec == nil {
		spec = ctxbuild.LiteralSystemPrompt("")
		eff = spec
	} else if inj, ok := ctxbuild.ReadMemoryInjection(ctxbuild.MemoryDirFor(spec, e.originalWorkingDir)); ok {
		// The canonical rebuild re-inserts fresh memory: the effective
		// prompt a compaction or manual reload hands back must carry the
		// current index, not the pre-refresh baked bytes.
		eff = spec.WithMemoryBlock(inj)
	}
	e.mu.Lock()
	e.basePrompt = spec
	// nil guard: New wires a refresher without a spec, and e.systemPrompt ==
	// nil is a legal pre-first-install state — Flatten() guards nil, this bare
	// .Text read would panic. Byte-equal refresh keeps the old pointer: spec
	// identity feeds the estimate memo key, and byte-stable requests keep the
	// prompt-cache prefix.
	if e.systemPrompt == nil || eff.Text != e.systemPrompt.Text {
		e.systemPrompt = eff
	}
	e.userContextMap = userContext
	e.mu.Unlock()
	return true
}

// promptPromotion is the prepared half of a per-query memory injection: the
// disk read happens outside e.mu (prepare), the installation inside
// (commit) — the same lock discipline SetSystemPromptSpec/refreshContext use.
type promptPromotion struct {
	inj    ctxbuild.MemoryInjection
	hasMem bool
}

// preparePromptPromotion reads the memory injection without holding e.mu.
// Gating: only engines wired with a refresher promote — sub-agents and dream
// engines carry literal prompts with no refresher, so their frozen
// instructions survive by construction — and only a non-empty canonical
// base has a transient layer to build on.
func (e *Engine) preparePromptPromotion() *promptPromotion {
	e.mu.RLock()
	refresh := e.contextRefresher
	base := e.basePrompt
	e.mu.RUnlock()
	if refresh == nil || e.isSubagent || base == nil || base.Text == "" {
		return nil
	}
	inj, ok := ctxbuild.ReadMemoryInjection(ctxbuild.MemoryDirFor(base, e.originalWorkingDir))
	if !ok {
		return &promptPromotion{}
	}
	return &promptPromotion{inj: inj, hasMem: true}
}

// commitPromptPromotion installs the injection on the base as it stands at
// commit time — a concurrent refreshContext/SetSystemPromptSpec that swapped
// the base wins, and the injection lands on that base, never on the
// prepare-time snapshot. A byte-equal effective prompt keeps the installed
// one: spec identity feeds the estimate memo key and byte-stable requests
// keep hitting the prompt-cache prefix across queries.
func (e *Engine) commitPromptPromotion(p *promptPromotion) bool {
	if p == nil || !p.hasMem {
		return false
	}
	e.mu.Lock()
	eff := e.basePrompt.WithMemoryBlock(p.inj)
	if e.systemPrompt == nil || eff.Text != e.systemPrompt.Text {
		e.systemPrompt = eff
		e.mu.Unlock()
		return true
	}
	e.mu.Unlock()
	return false
}

// PromoteTurnPrompt re-reads the memory injection and installs it on the
// base as it stands — the engine's one cold-cache entry point for memory
// freshness. It runs at boot (the app factory and the wechat daemon wiring,
// right after the refresher install) and at every session-switch/fork/Reset
// rollback, and nowhere else: a hot session's queries never re-read memory,
// so a mid-session MEMORY.md edit waits for the wui config card's reload
// (RefreshContext) — the one mid-session control point — to reach the next
// request.
func (e *Engine) PromoteTurnPrompt() bool {
	return e.commitPromptPromotion(e.preparePromptPromotion())
}

// RefreshContext is the exported trigger for manual config reload: same
// semantics as the compaction-time refresh (see refreshContext).
func (e *Engine) RefreshContext() bool { return e.refreshContext() }

func (e *Engine) SetMemoryDir(dir string) { e.memoryDir = dir }
func (e *Engine) MemoryDir() string       { return e.memoryDir }

// SetSkillListing stores the formatted skill listing for /context breakdown.
func (e *Engine) SetSkillListing(sl string) { e.skillListing = sl }

// SetAgentDefs stores agent definitions for /context breakdown.
func (e *Engine) SetAgentDefs(defs []*types.AgentDefinition) { e.agentDefs = defs }

// subMaxTurns returns the max turns for a sub-engine.
// 0 or negative means no limit (same as TS built-in agents).
func subMaxTurns(n int) int {
	if n <= 0 {
		return 0
	}
	return n
}

// SetDispatcher is exported for use by external test packages.
// It allows tests to observe events dispatched by the engine.
func (e *Engine) SetDispatcher(d types.EventDispatcher) {
	e.dispatcher = d
}

// Dispatcher returns the event dispatcher for virtual tool events (e.g. dream).
func (e *Engine) Dispatcher() types.EventDispatcher {
	return e.dispatcher
}

func mustMarshalString(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return json.RawMessage(b)
}

// sourceCtxKey keys the connector source string stored on a Query ctx so the
// Send tool can route to the originating connector's FileSender.
type sourceCtxKey struct{}

// WithSource returns a derived ctx carrying the source identifier (e.g.
// "wechat", "wui"). Connectors wrap the ctx they pass to Query/QueryWithContent
// so the engine's SendFile can route by source.
func WithSource(ctx context.Context, source string) context.Context {
	return context.WithValue(ctx, sourceCtxKey{}, source)
}

// SourceFromContext extracts the source set by WithSource. Returns "" when no
// source was injected (e.g. TUI main engine never wraps its ctx).
func SourceFromContext(ctx context.Context) string {
	s, _ := ctx.Value(sourceCtxKey{}).(string)
	return s
}

// RegisterFileSender binds a connector's FileSender to a source key. The Send
// tool, bound to the engine via send.New(eng), routes by the source on the
// Query ctx to the sender registered here. Idempotent: a second call for the
// same source replaces the prior sender.
func (e *Engine) RegisterFileSender(source string, sender send.FileSender) {
	e.sendersMu.Lock()
	defer e.sendersMu.Unlock()
	e.senders[source] = sender
}

// SendFile routes a file delivery to the FileSender registered for the source
// on ctx. Called by the Send tool (which is bound to the engine). The sender
// lookup happens under RLock but the sender's own SendFile runs lock-free so
// a slow connector I/O cannot block RegisterFileSender.
func (e *Engine) SendFile(ctx context.Context, filePath, caption string) error {
	source := SourceFromContext(ctx)
	e.sendersMu.RLock()
	sender, ok := e.senders[source]
	e.sendersMu.RUnlock()
	if !ok {
		return fmt.Errorf("send: no FileSender registered for source %q", source)
	}
	return sender.SendFile(ctx, filePath, caption)
}
