// Package engine implements the core agentic loop.
//
// This file: MCP tool adapter — wraps MCP DiscoveredTool as tool.Tool
// so the engine can route mcp__-prefixed tool calls through MCP protocol.
package engine

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/tool"
	"github.com/liuy/gbot/pkg/types"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---------------------------------------------------------------------------
// MCPTool — adapts an MCP DiscoveredTool to the tool.Tool interface
// ---------------------------------------------------------------------------

// MCPTool wraps an MCP DiscoveredTool as a tool.Tool.
// When Call is invoked, it routes the call through the MCP protocol
// using the registry's connected server.
type MCPTool struct {
	info     mcp.DiscoveredTool
	registry *mcp.Registry
}

// NewMCPTool creates a tool.Tool adapter for an MCP DiscoveredTool.
func NewMCPTool(info mcp.DiscoveredTool, registry *mcp.Registry) *MCPTool {
	return &MCPTool{info: info, registry: registry}
}

// SearchHint returns a short, curated summary for the tool, or empty string if none.
func (t *MCPTool) SearchHint() string {
	return t.info.SearchHint
}

func (t *MCPTool) Name() string                              { return t.info.Name }
func (t *MCPTool) Aliases() []string                         { return nil }
func (t *MCPTool) InputSchema() json.RawMessage              { return t.info.InputSchema }
func (t *MCPTool) IsEnabled() bool                           { return true }
func (t *MCPTool) InterruptBehavior() tool.InterruptBehavior { return tool.InterruptCancel }
func (t *MCPTool) MaxResultSize() int                        { return 50000 }
func (t *MCPTool) Prompt() string                            { return "" }

func (t *MCPTool) Description(_ json.RawMessage) (string, error) {
	if t.info.SearchHint != "" {
		return t.info.SearchHint, nil
	}
	return t.info.Description, nil
}

func (t *MCPTool) RenderResult(data any) string {
	if data == nil {
		return ""
	}
	switch v := data.(type) {
	case string:
		return v
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

// FormatWireBlocks sends the MCP result text as a single text block.
// Source: MCPTool.ts:70-76 — wire content is the result verbatim;
// extractMCPText has already joined multi-block text into one string.
func (t *MCPTool) FormatWireBlocks(data any) []types.ContentBlock {
	if s, ok := data.(string); ok {
		return []types.ContentBlock{types.NewTextBlock(s)}
	}
	raw, _ := json.Marshal(data)
	return []types.ContentBlock{types.NewTextBlock(string(raw))}
}

func (t *MCPTool) DecodeResult(raw json.RawMessage) (any, error) {
	text, err := tool.UnmarshalSingleBlock(raw)
	if err != nil {
		return nil, err
	}
	// Wire history: pre-plaintext sessions stored json.Marshal(string), so
	// the wire text is itself a JSON string literal — unwrap once more for
	// those. New wires carry the raw result; a raw result that happens to
	// be a valid JSON string literal loses one layer of quotes (accepted
	// ambiguity, same tradeoff as Repl/Lsp).
	var s string
	if json.Unmarshal([]byte(text), &s) == nil {
		return s, nil
	}
	return text, nil
}

// Call routes the tool invocation through MCP.
// Source: client.ts:3029-3245 — callMCPTool
func (t *MCPTool) Call(ctx context.Context, input json.RawMessage, tctx *tool.ToolUseContext) (*tool.ToolResult, error) {
	// Register with the registry's in-flight counter so a manual config
	// reload's Reconcile drains this call before killing the server process.
	callDone := t.registry.EnterCall(t.info.ServerName)
	defer callDone()

	// Get connection from registry, with single reconnect attempt on "not
	// found" or a stored FailedServer. The FailedServer case matters after a
	// server process died and one reconnect attempt failed: without it the
	// entry would stay failed until a manual config reload.
	conn, ok := t.registry.GetConnection(t.info.ServerName)
	if !ok || conn.ConnType() == "failed" {
		var reconnectErr error
		conn, reconnectErr = t.registry.Reconnect(ctx, t.info.ServerName)
		if reconnectErr != nil {
			return nil, fmt.Errorf("mcp: server %q not found (reconnect failed: %w)", t.info.ServerName, reconnectErr)
		}
	}
	cs, ok := conn.(*mcp.ConnectedServer)
	if !ok {
		return nil, fmt.Errorf("mcp: server %q not connected (state: %s)", t.info.ServerName, conn.ConnType())
	}

	// Parse input args
	var args map[string]any
	if len(input) > 0 {
		if err := json.Unmarshal(input, &args); err != nil {
			return nil, fmt.Errorf("mcp: invalid input for %q: %w", t.info.Name, err)
		}
	}

	// Build OnProgress closure if tctx provides one.
	// Routes MCP progress notifications → engine's EventToolOutputDelta → TUI update.
	var onProgress func(mcp.MCPProgress)
	if tctx != nil && tctx.OnProgress != nil {
		onProgress = func(p mcp.MCPProgress) {
			msg := mcp.FormatMCPProgress(p)
			if msg == "" {
				return // skip empty progress updates
			}
			tctx.OnProgress(tool.ProgressUpdate{Lines: []string{msg}})
		}
	}

	// Call through MCP protocol
	params := mcp.CallMCPToolParams{
		Server:     cs,
		ToolName:   t.info.OriginalName,
		Args:       args,
		OnProgress: onProgress,
	}
	result, err := mcp.CallMCPTool(ctx, params)
	if err != nil && mcp.IsConnectionDeadError(err) {
		// The server process died between (re)connect and call, leaving a
		// stale entry behind. Evict this exact stale connection, reconnect
		// once (single-flight protected), retry once.
		originalErr := err
		t.registry.EvictIfSame(t.info.ServerName, cs)
		newConn, reconnectErr := t.registry.Reconnect(ctx, t.info.ServerName)
		if reconnectErr != nil {
			return nil, fmt.Errorf("mcp: server %q connection died: %w (reconnect failed: %w)", t.info.ServerName, originalErr, reconnectErr)
		}
		newCS, ok := newConn.(*mcp.ConnectedServer)
		if !ok {
			return nil, fmt.Errorf("mcp: server %q connection died: %w (reconnect returned state %s)", t.info.ServerName, originalErr, newConn.ConnType())
		}
		params.Server = newCS
		result, err = mcp.CallMCPTool(ctx, params)
		if err != nil && mcp.IsConnectionDeadError(err) {
			// The reconnect can land on a server dying at that very moment
			// (e.g. it rode an in-flight single-flight reconnect). A freshly
			// adopted connection carrying death evidence must not stay in
			// the registry as connected.
			t.registry.EvictIfSame(t.info.ServerName, newCS)
		}
	}
	if err != nil {
		return nil, err
	}

	// Extract text from content blocks
	text := extractMCPText(result)
	// Structured content rides MCPMeta for the repl boundary (ExecuteTool
	// shapes it into {text, structuredContent} JSON); the streaming
	// model-facing path renders text blocks only, so this never reaches
	// the model.
	var structured map[string]any
	if result.StructuredContent != nil {
		if m, ok := result.StructuredContent.(map[string]any); ok {
			structured = mcp.NormalizeNumbers(m).(map[string]any)
		} else if b, err := json.Marshal(result.StructuredContent); err == nil {
			_ = json.Unmarshal(b, &structured)
		}
	}

	// Image blocks cannot ride the string result: a caller that collects
	// them (the repl evidence queue) receives them through the ctx sink,
	// through the same resize/MIME-sniff path as every other MCP image
	// consumer.
	if sink := tool.ImageSinkFrom(ctx); sink != nil {
		for _, c := range result.Content {
			img, ok := c.(*mcpsdk.ImageContent)
			if !ok {
				continue
			}
			for _, tr := range mcp.TransformResultContent(img, t.info.ServerName) {
				if tr.Type == mcp.MCPResultImage {
					sink.AddImage(tr.MIMEType, tr.RawData)
				}
			}
		}
	}

	return &tool.ToolResult{
		Data: text,
		MCPMeta: &tool.MCPMeta{
			Meta:              result.Meta,
			StructuredContent: structured,
		},
	}, nil
}

// extractMCPText concatenates text content from MCP result blocks.
func extractMCPText(result *mcp.MCPToolCallResult) string {
	var text string
	for _, block := range result.Content {
		if tc, ok := block.(*mcpsdk.TextContent); ok {
			if text != "" {
				text += "\n"
			}
			text += tc.Text
		}
	}
	return text
}

// CheckPermissions implements permission gating for MCP tools.
// Source: TS getToolNameForPermissionCheck + destructiveHint prompt
func (t *MCPTool) CheckPermissions(_ json.RawMessage, _ *tool.ToolUseContext) types.PermissionResult {
	// MCP tools are allowed by default; destructive tools require confirmation
	// handled at a higher level via the destructiveHint annotation.
	return types.PermissionAllowDecision{}
}

func (t *MCPTool) IsReadOnly(_ json.RawMessage) bool {
	return t.info.IsReadOnly()
}

func (t *MCPTool) IsDestructive(_ json.RawMessage) bool {
	return t.info.IsDestructive()
}

// IsDeferred implements IsDeferredTool.
// Source: TS prompt.ts:62-68 — alwaysLoad → false, isMcp → true.
// gbot extension: server mode direct/code override the per-tool _meta
// alwaysLoad signal; code tools are not "deferred" (hidden-from-LLM is a
// separate axis from deferred-but-discoverable).
func (t *MCPTool) IsDeferred() bool {
	switch t.info.Mode {
	case mcp.ModeDirect, mcp.ModeCode:
		return false
	default: // ModeDeferred and "" keep the historical rule
		return !t.info.AlwaysLoad
	}
}

// IsCodeOnly implements CodeOnlyTool: excluded from the LLM tool list,
// ToolSearch, and the deferred announcement, but still executable via
// ExecuteTool (REPL tools.*).
func (t *MCPTool) IsCodeOnly() bool { return t.info.Mode == mcp.ModeCode }

func (t *MCPTool) IsConcurrencySafe(_ json.RawMessage) bool {
	// Remote MCP tools are concurrency-safe (they don't share local state).
	return true
}

// Summary implements tool.ToolWithSummary.
// Returns SearchHint (curated short text) or extracts common params from input.
func (t *MCPTool) Summary(input json.RawMessage) string {
	if t.info.SearchHint != "" {
		return t.info.SearchHint
	}
	return extractCommonParams(string(input))
}

// extractCommonParams tries common parameter field names from potentially incomplete JSON.
func extractCommonParams(input string) string {
	for _, field := range []string{"url", "query", "file_path", "pattern", "command", "path"} {
		if v := extractJSONStringField(input, field, "", 60); v != "" {
			return v
		}
	}
	return ""
}
