package repl

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"os"
	"sync"
	"time"

	"github.com/liuy/gbot/pkg/tool"
	"github.com/liuy/gbot/pkg/tool/fileread"
	"github.com/liuy/gbot/pkg/types"
)

// replResult is the structured output of one Execute: captured console output
// plus image evidence attached via image(). Unexported on purpose — it only
// crosses the wire through FormatWireBlocks/DecodeResult, never as raw JSON.
type replResult struct {
	Text   string               `json:"text"`
	Images []types.ContentBlock `json:"images,omitempty"`
}

// REPLTool — concrete struct implementing tool.Tool (like AgentTool).

// replInput is the JSON input schema for the REPL tool.
type replInput struct {
	Code      string `json:"code"`
	Reset     bool   `json:"reset"`
	SessionID string `json:"session_id"`
}

// REPLTool implements tool.Tool for JavaScript REPL execution.
// Uses SetToolExecutor injection (like AgentTool's SetEngine) to get full
// permission-checked tool execution from the engine.
//
// Session lifecycle: ownership-based cleanup. Callers (engine/sub-engine)
// are responsible for calling CleanSession(sessionID) when they shut down.
// Close() releases all remaining sessions on process exit.
type REPLTool struct {
	sessions     sync.Map // sessionID → *Session
	toolExecutor func(ctx context.Context, name string, args json.RawMessage) (string, error)
	toolLister   func() []ToolMeta
}

// New creates a new REPLTool. Returns concrete type for SetToolExecutor injection.
// Not using BuildTool because post-construction injection is needed (like AgentTool).
func New() *REPLTool {
	return &REPLTool{}
}

// Close releases all remaining sessions. Call on process exit.
func (t *REPLTool) Close() {
	t.sessions.Range(func(key, value any) bool {
		value.(*Session).Close()
		t.sessions.Delete(key)
		return true
	})
}

// SetToolExecutor injects the tool execution function from main.go.
// The closure contains full three-phase permission checking:
//  1. permissionChecker.Check(name, args) → deny
//  2. permissionChecker.Check(name, args) → ask → askUser → TUI
//  3. checkContentPermissions → content-level rules
//
// Pattern mirrors AgentTool.SetEngine (injection to break circular dependency).
func (t *REPLTool) SetToolExecutor(fn func(ctx context.Context, name string, args json.RawMessage) (string, error)) {
	t.toolExecutor = fn
}

// SetToolLister injects the fresh tool inventory provider from bootstrap.
// The lister is invoked on every Execute (not snapshotted) so MCP tools that
// connect/disconnect mid-session appear and disappear in the JS tools object.
func (t *REPLTool) SetToolLister(fn func() []ToolMeta) {
	t.toolLister = fn
}

// replScripts are plugin-supplied harness sources preloaded into every new
// session (set at startup and on config reload; engine-agnostic because
// sessions are created lazily inside whatever engine runs the tool).
var replScripts []ReplScript

// replScriptsMu guards replScripts: config reload writes it concurrently
// with session-creation reads (previously startup-set-once, so unlocked).
var replScriptsMu sync.RWMutex

// ReplScript is one preloaded plugin JS file. Same shape as
// plugins.ReplScript (duplicated here to avoid an import cycle; bootstrap
// converts between them).
type ReplScript struct {
	Name   string
	Source string
}

// SetReplScripts sets the harness scripts evaluated into new sessions.
// Existing sessions keep their evaluated globals; later calls only affect
// sessions created afterwards.
func SetReplScripts(scripts []ReplScript) {
	replScriptsMu.Lock()
	defer replScriptsMu.Unlock()
	replScripts = scripts
}

// ReplScripts returns the harness scripts that new sessions will evaluate.
// Exported so the plugin→REPL wiring done at startup is observable from
// outside this package; the snapshot keeps a caller from mutating the live
// slice.
func ReplScripts() []ReplScript { return currentReplScripts() }

// currentReplScripts returns a copy of the current harness scripts under the
// read lock; the caller iterates its own snapshot.
func currentReplScripts() []ReplScript {
	replScriptsMu.RLock()
	defer replScriptsMu.RUnlock()
	return append([]ReplScript(nil), replScripts...)
}

// Name returns the tool name.
func (t *REPLTool) Name() string { return "Repl" }

// Aliases returns tool aliases.
func (t *REPLTool) Aliases() []string { return nil }

// Description returns the tool description for API tool definitions and TUI display.
// nil/empty input → detailed description for LLM (API tool definition).
// Non-empty input → short snippet for TUI tool card.
func (t *REPLTool) Description(input json.RawMessage) (string, error) {
	if input == nil || string(input) == "null" || string(input) == "{}" {
		return replDescription, nil
	}
	var parsed replInput
	if err := json.Unmarshal(input, &parsed); err != nil {
		return "Execute JavaScript code", nil
	}
	if parsed.Code != "" {
		return parsed.Code, nil
	}
	return "Execute JavaScript code", nil
}

// InputSchema returns the JSON schema for REPL tool input.
func (t *REPLTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
	  "type": "object",
	  "properties": {
	    "code": {"type": "string", "description": "JavaScript code to execute"},
	    "reset": {"type": "boolean", "description": "Clear session state and VM"},
	    "session_id": {"type": "string", "description": "Session ID to reuse or target for reset"}
	  }
	}`)
}

// Call executes the REPL tool.
// Dispatches: reset=true → clear session, otherwise execute JS code.
func (t *REPLTool) Call(ctx context.Context, input json.RawMessage, tctx *tool.ToolUseContext) (*tool.ToolResult, error) {
	var parsed replInput
	if err := json.Unmarshal(input, &parsed); err != nil {
		return nil, fmt.Errorf("invalid REPL input: %w", err)
	}

	// Resolve session ID from input or ToolUseContext
	sessionID := parsed.SessionID
	if sessionID == "" && tctx != nil {
		sessionID = tctx.Options.SessionID
	}
	if sessionID == "" {
		sessionID = generateSessionID()
	}
	// The hooks key is reserved: the hooks session owns hook globalThis state
	// and its marker-wrapped tool wiring — a user-driven Execute/reset into
	// it would run arbitrary code against hook state and swap per-run state
	// (buf, toolFn) underneath a hook dispatch in flight.
	if sessionID == hookSessionID {
		return nil, fmt.Errorf("repl: session_id %q is reserved for hook evaluation", hookSessionID)
	}

	// Reset action
	if parsed.Reset {
		return t.handleReset(sessionID)
	}

	// Normal execution
	if parsed.Code == "" {
		return nil, fmt.Errorf("REPL requires code input")
	}

	return t.handleExecute(ctx, parsed.Code, sessionID, tctx)
}

// handleExecute runs JS code in a session.
func (t *REPLTool) handleExecute(ctx context.Context, code, sessionID string, tctx *tool.ToolUseContext) (*tool.ToolResult, error) {
	cleanCode, timeoutMs, err := parsePragma(code)
	if err != nil {
		return nil, err
	}

	// Get or create session
	sessionI, loaded := t.sessions.Load(sessionID)
	if !loaded {
		newSess, err := NewSession()
		if err != nil {
			return nil, fmt.Errorf("create session: %w", err)
		}
		t.sessions.Store(sessionID, newSess)
		sessionI = newSess
	}
	session := sessionI.(*Session)

	// Build tool adapter: errors propagate to JS as throws — no string prefix.
	var toolFn ToolCallFn
	if t.toolExecutor != nil {
		toolFn = func(ctx context.Context, name, argsJSON string) (string, error) {
			return t.toolExecutor(ctx, name, json.RawMessage(argsJSON))
		}
	}

	// Determine working directory — fall back to os.Getwd() if not set.
	// Mirrors Bash/Grep/Glob tools which all have the same fallback.
	cwd := ""
	if tctx != nil {
		cwd = tctx.WorkingDir
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	// Execute the code — the lister rides along so the session installs a
	// fresh tools inventory under its own lock (per-Execute state must not
	// be written from outside it).
	output, evidence, execErr := session.Execute(ctx, cleanCode, cwd, toolFn, timeoutMs, t.toolLister)
	if execErr != nil {
		return nil, execErr
	}

	res := replResult{Text: output}

	// Attach image evidence collected via image() and inline tool images.
	// Cap enforced at read time: each image rides the tool_result wire, so
	// extra entries are dropped with a warning instead of silently flooding
	// the context.
	if n := len(evidence); n > maxImagesPerExecute {
		res.Text += fmt.Sprintf("\n[image] limit reached: kept first %d of %d", maxImagesPerExecute, n)
	}
	for _, ev := range evidence {
		if len(res.Images) == maxImagesPerExecute {
			break
		}
		if ev.Path == "" {
			// Inline bytes arrive unchecked: the MCP resizer hands back the
			// raw block when it cannot decode it, so one truncated screenshot
			// would otherwise 400 the whole LLM request. Header-validate and
			// degrade to a warning like the unreadable image(path) case.
			raw, err := base64.StdEncoding.DecodeString(ev.Data)
			if _, _, derr := image.DecodeConfig(bytes.NewReader(raw)); err != nil || derr != nil {
				res.Text += "\n[image] unreadable inline image (" + ev.MIME + ")"
				continue
			}
			res.Images = append(res.Images, types.NewImageBlock(types.ImageSource{
				Type: "base64", MediaType: ev.MIME, Data: ev.Data,
			}))
			continue
		}
		block, ok := fileread.ReadAsImageBlock(ctx, ev.Path)
		if !ok {
			res.Text += "\n[image] unreadable: " + ev.Path
			continue
		}
		res.Images = append(res.Images, block)
	}

	return &tool.ToolResult{Data: res}, nil
}

// handleReset clears a session.
func (t *REPLTool) handleReset(sessionID string) (*tool.ToolResult, error) {
	sessionVal, ok := t.sessions.Load(sessionID)
	if !ok {
		return &tool.ToolResult{Data: replResult{Text: "Session reset (new)"}}, nil
	}
	session := sessionVal.(*Session)
	if err := session.Reset(); err != nil {
		return nil, fmt.Errorf("reset session: %w", err)
	}
	return &tool.ToolResult{Data: replResult{Text: "Session reset"}}, nil
}

// CheckPermissions returns PermissionAllowDecision.
// Permissions are handled by the injected toolExecutor (three-phase check).
func (t *REPLTool) CheckPermissions(input json.RawMessage, tctx *tool.ToolUseContext) types.PermissionResult {
	return types.PermissionAllowDecision{}
}

func (t *REPLTool) IsReadOnly(input json.RawMessage) bool        { return false }
func (t *REPLTool) IsDestructive(input json.RawMessage) bool     { return false }
func (t *REPLTool) IsConcurrencySafe(input json.RawMessage) bool { return false }
func (t *REPLTool) IsEnabled() bool                              { return true }
func (t *REPLTool) InterruptBehavior() tool.InterruptBehavior    { return tool.InterruptCancel }
func (t *REPLTool) MaxResultSize() int                           { return 50000 }
func (t *REPLTool) Prompt() string                               { return toolPrompt }

// RenderResult formats the tool result for TUI display.
func (t *REPLTool) RenderResult(data any) string {
	if data == nil {
		return ""
	}
	switch v := data.(type) {
	case string:
		return v
	case replResult:
		out := v.Text
		if len(v.Images) > 0 {
			// TUI cards are text-only; the images themselves travel on the
			// wire, so the card just shows a placeholder count line.
			out += fmt.Sprintf("\n📎 %d images", len(v.Images))
		}
		return out
	default:
		b, _ := json.Marshal(data)
		return string(b)
	}
}

// FormatWireBlocks sends the console output as one text block followed by one
// image block per evidence image. The string path preserves the pre-evidence
// wire shape (TS REPLTool has no mapToolResult override — raw output is the wire).
func (t *REPLTool) FormatWireBlocks(data any) []types.ContentBlock {
	switch v := data.(type) {
	case replResult:
		blocks := make([]types.ContentBlock, 0, 1+len(v.Images))
		blocks = append(blocks, types.NewTextBlock(v.Text))
		blocks = append(blocks, v.Images...)
		return blocks
	case string:
		return []types.ContentBlock{types.NewTextBlock(v)}
	default:
		raw, _ := json.Marshal(data)
		return []types.ContentBlock{types.NewTextBlock(string(raw))}
	}
}

func (t *REPLTool) DecodeResult(raw json.RawMessage) (any, error) {
	if len(raw) == 0 || raw[0] != '[' {
		preview := string(raw)
		if runes := []rune(preview); len(runes) > 80 {
			preview = string(runes[:80])
		}
		return nil, fmt.Errorf("repl: DecodeResult expects array-form content, got %q", preview)
	}
	var blocks []types.ContentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, err
	}
	var text string
	var images []types.ContentBlock
	haveText := false
	for _, b := range blocks {
		switch b.Type {
		case types.ContentTypeText:
			// First text block wins; later ones are duplicates from old wires.
			if !haveText {
				text, haveText = b.Text, true
			}
		case types.ContentTypeImage:
			if b.Source != nil {
				images = append(images, b)
			}
		}
	}
	if !haveText {
		return nil, fmt.Errorf("repl: DecodeResult found no text block in array")
	}
	if len(images) == 0 {
		// Wire history: pre-plaintext sessions stored json.Marshal(string), so
		// the wire text is itself a JSON string literal — unwrap once more for
		// those. New wires carry the raw output; a raw output that happens to be
		// a valid JSON string literal loses one layer of quotes (accepted
		// ambiguity, same tradeoff as Lsp).
		var s string
		if json.Unmarshal([]byte(text), &s) == nil {
			return s, nil
		}
		return text, nil
	}
	return replResult{Text: text, Images: images}, nil
}

// CleanSession removes a session from the map and closes it.
// Call this when the owning engine/sub-engine shuts down.
func (t *REPLTool) CleanSession(sessionID string) {
	if v, ok := t.sessions.LoadAndDelete(sessionID); ok {
		v.(*Session).Close()
	}
}

// ---------------------------------------------------------------------------
// RunHook — js hook evaluation entry (implements hooks.JsHookRunner)
// ---------------------------------------------------------------------------

// hookSessionID is the fixed session key holding the hook evaluation session.
// One per REPLTool instance (= per engine: engine-side dispatch pins its own
// REPL via hooks.WithJsRunner), so hook JS state (globalThis) is scoped to
// the engine whose event fired while never colliding with engine session IDs
// (16-byte hex). The key is not reachable through Call — hook state can only
// be read back by another hook in the same REPL.
const hookSessionID = "hooks"

// ErrNoSession reports hook execution against a session that no longer exists
// (closed before the hook ran). Hook dispatch maps every runner error — this
// one included — to a non_blocking_error outcome: the failure is recorded as a
// warning and dispatch continues; it never blocks the engine.
var ErrNoSession = errors.New("repl: no live session for hook execution")

// RunHook evaluates a js hook's function expression in a dedicated session.
// The session is created lazily on first hook and persists across events so
// hook code can accumulate state in globalThis without touching conversation
// sessions. A closed/missing session is rebuilt on demand — hooks must keep
// working after a Goja panic killed the previous instance, and a hooks
// session holds no conversation state worth failing over.
// Like every new session it evaluates the replScripts plugin suite, so plugin
// side effects run once per created instance (a hooks + conversation pair
// evaluates them twice).
// The hooks session gets the same tool face as conversation Executes (the
// engine-injected executor + live lister): hooks may call tools.* — a Stop
// hook closing browser tabs is the flagship case — and those calls carry the
// hook-origin ctx marker so js hook dispatch never re-enters this session.
func (t *REPLTool) RunHook(ctx context.Context, source string, input json.RawMessage, timeout time.Duration) (string, error) {
	// Same executor adapter as handleExecute: errors propagate to JS as
	// throws, no string prefix.
	var toolFn ToolCallFn
	if t.toolExecutor != nil {
		toolFn = func(ctx context.Context, name, argsJSON string) (string, error) {
			return t.toolExecutor(ctx, name, json.RawMessage(argsJSON))
		}
	}
	if v, ok := t.sessions.Load(hookSessionID); ok {
		if !v.(*Session).isClosed() {
			return v.(*Session).RunHook(ctx, source, input, timeout, toolFn, t.toolLister)
		}
		// CompareAndDelete, not Delete: a concurrent healer may have stored
		// a fresh session between our Load and here — only the dead instance
		// we inspected may be removed.
		t.sessions.CompareAndDelete(hookSessionID, v)
	}
	sess, err := NewSession()
	if err != nil {
		return "", fmt.Errorf("repl: create hook session: %w", err)
	}
	v, loaded := t.sessions.LoadOrStore(hookSessionID, sess)
	if loaded {
		sess.Close() // lost the create race; the stored session wins
	}
	return v.(*Session).RunHook(ctx, source, input, timeout, toolFn, t.toolLister)
}

// generateSessionID creates a cryptographically random session ID.
func generateSessionID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
