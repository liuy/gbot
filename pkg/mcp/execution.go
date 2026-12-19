// Package mcp implements the MCP (Model Context Protocol) client infrastructure.
// Source: src/services/mcp/ (22 files, ~12K lines TS)
//
// This file: tool execution, result transformation, and large output handling.
// Source: client.ts:2478-3245 (transformResultContent, processMCPResult, callMCPTool)
package mcp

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
	"image/jpeg"
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"golang.org/x/image/draw"
	// jpeg, png registered by image.Decode; gif and webp need explicit import
	_ "golang.org/x/image/webp"
	_ "image/gif"
)

// ---------------------------------------------------------------------------
// MCPProgress — progress callback data
// Source: client.ts:3055-3066 — onProgress callback shape
// ---------------------------------------------------------------------------

// MCPProgress represents progress data from an MCP tool call.
type MCPProgress struct {
	Type            string // "progress"
	Status          string // e.g. "in_progress"
	ServerName      string
	ToolName        string
	Progress        float64
	Total           float64
	ProgressMessage string
}

// ---------------------------------------------------------------------------
// Progress token registry — routes SDK client-level notifications to per-call callbacks
// Source: Go SDK has client-level ProgressNotificationHandler, not per-call like TS.
// We use sync.Map to map progressToken → callback, bridging the gap.
// ---------------------------------------------------------------------------

// progressRegistry maps progress token (string) → func(MCPProgress).
// Tokens are registered before CallTool and unregistered after return.
var progressRegistry sync.Map

func registerProgress(token string, cb func(MCPProgress)) {
	progressRegistry.Store(token, cb)
}

func unregisterProgress(token string) {
	progressRegistry.Delete(token)
}

// progressDrainGrace bounds how long a finished call keeps its progress token
// registered. The go-sdk delivers notifications on goroutines spawned by its
// handleAsync loop, which can run after the CallTool response has already
// unblocked the caller — unregistering at return silently drops the last
// notification(s). The window only covers goroutine scheduling skew (µs…ms),
// so this constant sits far above what it needs; it is a pure tail on
// progress-enabled calls, not a wait on dispatch completion.
const progressDrainGrace = 50 * time.Millisecond

// drainProgress holds a token's registration open for the grace window so
// in-flight SDK dispatch goroutines can still deliver. Strictly time-bounded:
// a consumer callback that never returns must not be able to deadlock the
// caller (the SDK serializes dispatches, so one stuck callback would
// otherwise park every later notification behind it).
func drainProgress(token string) {
	time.Sleep(progressDrainGrace)
}

// dispatchProgress looks up a progress token and calls the registered callback.
// Returns false if the token is not found (e.g., already unregistered after CallTool returned).
func dispatchProgress(tokenStr string, p MCPProgress) bool {
	v, ok := progressRegistry.Load(tokenStr)
	if !ok {
		return false
	}
	cb, ok := v.(func(MCPProgress))
	if !ok {
		// Defensive: corrupted registry entry — clean up
		slog.Error("mcp: invalid progress callback type in registry", "token", tokenStr)
		progressRegistry.Delete(tokenStr)
		return false
	}
	cb(p)
	return true
}

// formatMCPProgress formats an MCPProgress into a human-readable string.
// Returns empty string if there's nothing to display (caller should skip the update).
func FormatMCPProgress(p MCPProgress) string {
	hasMsg := p.ProgressMessage != ""
	hasTotal := p.Total > 0

	switch {
	case hasMsg && hasTotal:
		return fmt.Sprintf("%s (%.0f/%.0f)", p.ProgressMessage, p.Progress, p.Total)
	case hasMsg:
		return p.ProgressMessage
	case hasTotal:
		return fmt.Sprintf("%.0f/%.0f", p.Progress, p.Total)
	default:
		return ""
	}
}

// ---------------------------------------------------------------------------
// Image resize constants — Source: client.ts:449-454, imageResizer.ts, apiLimits.ts
// ---------------------------------------------------------------------------

var (
	// imageMaxWidth/Height are the maximum image dimensions.
	// Source: apiLimits.ts — IMAGE_MAX_WIDTH, IMAGE_MAX_HEIGHT
	imageMaxWidth  = 2000
	imageMaxHeight = 2000

	// imageTargetRawSize is the maximum raw image size (3.75MB = 5MB * 3/4).
	// Source: apiLimits.ts — IMAGE_TARGET_RAW_SIZE
	imageTargetRawSize int64 = 5 * 1024 * 1024 * 3 / 4
)

// ---------------------------------------------------------------------------
// Tool timeout — Source: client.ts:3068-3089 getMcpToolTimeoutMs
// ---------------------------------------------------------------------------

// GetToolTimeoutMs returns the tool call timeout from MCP_TOOL_TIMEOUT env or default.
// Source: client.ts:3068 — parseInt(process.env.MCP_TOOL_TIMEOUT) || 100_000_000
func GetToolTimeoutMs() int {
	if v := os.Getenv("MCP_TOOL_TIMEOUT"); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
			return ms
		}
	}
	return DefaultToolCallTimeoutMs
}

// ---------------------------------------------------------------------------
// CallMCPTool — execute a tool on a connected MCP server
// Source: client.ts:3029-3245 — callMCPTool
// ---------------------------------------------------------------------------

// CallMCPToolParams holds the parameters for an MCP tool call.
// Source: client.ts:3029-3045
type CallMCPToolParams struct {
	Server     *ConnectedServer
	ToolName   string
	Args       map[string]any
	Meta       map[string]any
	OnProgress func(MCPProgress)
}

// MCPToolCallResult holds the result of an MCP tool call.
type MCPToolCallResult struct {
	Content           []mcp.Content
	Meta              map[string]any
	StructuredContent any
}

// isAuthFailure reports whether err looks like an authentication rejection.
// Connection-death errors are never auth — see the call site for why the
// port-substring false positive matters.
func isAuthFailure(err error) bool {
	if IsConnectionDeadError(err) {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "401") || strings.Contains(msg, "Unauthorized")
}

// CallMCPTool executes a tool on a connected MCP server with timeout and progress.
// Source: client.ts:3029-3245
func CallMCPTool(ctx context.Context, params CallMCPToolParams) (*MCPToolCallResult, error) {
	if params.Server == nil {
		return nil, fmt.Errorf("mcp: server not connected")
	}
	if params.Server.Session == nil {
		// Reachable when mcp_tool's type-assert branch is skipped (a
		// *ConnectedServer with a dead session) — the name is the only
		// attribution the caller gets.
		return nil, fmt.Errorf("mcp: server %q not connected", params.Server.Name)
	}

	timeoutMs := GetToolTimeoutMs()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()

	// Source: client.ts:3080-3089 — callTool with timeout
	callParams := &mcp.CallToolParams{
		Name:      params.ToolName,
		Arguments: params.Args,
		Meta:      params.Meta,
	}

	// Register progress token if OnProgress callback is provided.
	// Go SDK handles progress at the Client level via ProgressNotificationHandler,
	// so we use a sync.Map registry to route notifications to the correct callback.
	if params.OnProgress != nil {
		tokenBytes := make([]byte, 16)
		// crypto/rand.Read is documented to never return an error (Go 1.24+).
		_, _ = rand.Read(tokenBytes)
		token := hex.EncodeToString(tokenBytes)
		registerProgress(token, params.OnProgress)
		defer func() {
			// Drain before unregister: see progressDrainGrace — the SDK's
			// dispatch goroutines may still be holding this token's last
			// notifications when CallTool returns.
			drainProgress(token)
			unregisterProgress(token)
		}()
		callParams.SetProgressToken(token)
	}

	result, err := params.Server.Session.CallTool(ctx, callParams)
	if err != nil {
		// Source: client.ts:3196-3208 — auth error detection.
		// Dead connections are excluded first: their text can contain "401"
		// as a bare port substring (127.0.0.1:40193), and misrouting a
		// refused dial into McpAuthError (which has no Unwrap) makes the
		// dead link unclassifiable and strands the registry entry.
		if isAuthFailure(err) {
			return nil, &McpAuthError{
				ServerName: params.Server.Name,
				Message:    err.Error(),
			}
		}
		// Source: client.ts:3210-3231 — session expiry detection
		if IsMcpSessionExpiredError(err) {
			return nil, &McpToolCallError{
				ServerName: params.Server.Name,
				ToolName:   params.ToolName,
				Err:        fmt.Errorf("session expired: %w", err),
			}
		}
		return nil, &McpToolCallError{
			ServerName: params.Server.Name,
			ToolName:   params.ToolName,
			Err:        err,
		}
	}

	// Source: client.ts:3124-3149 — isError result handling
	if result.IsError {
		errMsg := extractErrorMessage(result)
		return nil, &McpToolCallError{
			ServerName: params.Server.Name,
			ToolName:   params.ToolName,
			Err:        fmt.Errorf("%s", errMsg),
		}
	}

	// Source: client.ts:3150-3178 — process result
	var meta map[string]any
	if result.Meta != nil {
		meta = result.Meta
	}

	return &MCPToolCallResult{
		Content:           result.Content,
		Meta:              meta,
		StructuredContent: result.StructuredContent,
	}, nil
}

// extractErrorMessage extracts error message from an error tool result.
// Source: client.ts:3131-3145
func extractErrorMessage(result *mcp.CallToolResult) string {
	if len(result.Content) > 0 {
		if tc, ok := result.Content[0].(*mcp.TextContent); ok {
			return tc.Text
		}
	}
	return "unknown tool error"
}

// ---------------------------------------------------------------------------
// InferCompactSchema — recursive type signature
// Source: client.ts:2644-2660 — inferCompactSchema
// ---------------------------------------------------------------------------

// InferCompactSchema generates a compact type signature string for a value.
// Source: client.ts:2644-2660
func InferCompactSchema(value any, depth ...int) string {
	d := 2
	if len(depth) > 0 {
		d = depth[0]
	}

	if value == nil {
		return "null"
	}

	switch v := value.(type) {
	case bool:
		return "boolean"
	case float64, float32, int, int64, int32:
		return "number"
	case string:
		return "string"

	case []any:
		if len(v) == 0 {
			return "[]"
		}
		return "[" + InferCompactSchema(v[0], d-1) + "]"

	case map[string]any:
		if d <= 0 {
			return "{...}"
		}
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		limit := min(len(keys), 10)
		parts := make([]string, 0, limit)
		for i := range limit {
			parts = append(parts, keys[i]+": "+InferCompactSchema(v[keys[i]], d-1))
		}
		result := "{" + strings.Join(parts, ", ")
		if len(keys) > 10 {
			result += ", ..."
		}
		result += "}"
		return result

	default:
		// Try JSON round-trip for other types
		b, err := json.Marshal(v)
		if err != nil {
			return "unknown"
		}
		var decoded any
		// Unmarshal of Marshal's own output cannot fail.
		_ = json.Unmarshal(b, &decoded)
		return InferCompactSchema(decoded, d)
	}
}

// ---------------------------------------------------------------------------
// TransformResultContent — per-content-block transformation
// Source: client.ts:2478-2591 — transformResultContent
// ---------------------------------------------------------------------------

// TransformResultContent transforms a single MCP content block into text.
// Source: client.ts:2478-2591
//
// Handles text, image, audio, resource, and resource_link content types.
// Returns one or more TransformedMCPResult items.
func TransformResultContent(content mcp.Content, serverName string) []TransformedMCPResult {
	switch c := content.(type) {
	case *mcp.TextContent:
		// Source: client.ts:2482-2484 — identity passthrough
		return []TransformedMCPResult{{
			Type:    MCPResultText,
			Content: c.Text,
		}}

	case *mcp.ImageContent:
		// Source: client.ts:2503-2523 — decode, resize, re-encode
		imgData := c.Data
		imgMIME := c.MIMEType
		if resized, err := resizeImage(imgData, imgMIME); err == nil && len(resized) > 0 {
			imgData = resized
			// TS takes media_type from the resizer's own output
			// (client.ts:2503-2519); sniff the payload instead.
			if _, cfgFormat, derr := image.DecodeConfig(bytes.NewReader(resized)); derr == nil {
				imgMIME = "image/" + cfgFormat
			}
		} else if err != nil {
			slog.Debug("mcp: image resize failed, using original", "error", err)
		}
		data := base64.StdEncoding.EncodeToString(imgData)
		return []TransformedMCPResult{{
			Type: MCPResultImage,
			Content: fmt.Sprintf(
				"[Image from %s: %s, %d bytes]",
				serverName, imgMIME, len(imgData),
			),
			RawData:  data,
			MIMEType: imgMIME,
		}}

	case *mcp.AudioContent:
		// Source: client.ts:2488-2510 — audio → persist or text
		return []TransformedMCPResult{{
			Type: MCPResultAudio,
			Content: fmt.Sprintf(
				"[Audio from %s: %s, %d bytes]",
				serverName, c.MIMEType, len(c.Data),
			),
			RawData:  base64.StdEncoding.EncodeToString(c.Data),
			MIMEType: c.MIMEType,
		}}

	case *mcp.EmbeddedResource:
		// Source: client.ts:2538-2588 — resource text or blob
		if c.Resource == nil {
			return nil
		}
		if c.Resource.Text != "" {
			return []TransformedMCPResult{{
				Type:    MCPResultResource,
				Content: fmt.Sprintf("[Resource from %s at %s]\n%s", serverName, c.Resource.URI, c.Resource.Text),
			}}
		}
		if len(c.Resource.Blob) > 0 {
			return []TransformedMCPResult{{
				Type: MCPResultResource,
				Content: fmt.Sprintf(
					"[Binary resource from %s at %s: %s, %d bytes]",
					serverName, c.Resource.URI, c.Resource.MIMEType, len(c.Resource.Blob),
				),
				RawData:  base64.StdEncoding.EncodeToString(c.Resource.Blob),
				MIMEType: c.Resource.MIMEType,
			}}
		}
		return nil

	case *mcp.ResourceLink:
		// Source: client.ts:2559-2562 — resource_link
		desc := c.Description
		if desc == "" {
			desc = "no description"
		}
		return []TransformedMCPResult{{
			Type:    MCPResultText,
			Content: fmt.Sprintf("[Resource link: %s] %s (%s)", c.Name, c.URI, desc),
		}}

	default:
		return nil
	}
}

// ---------------------------------------------------------------------------
// TransformMCPResult — result type discrimination
// Source: client.ts:2662-2706 — transformMCPResult
// ---------------------------------------------------------------------------

// TransformMCPResult discriminates the result type and transforms content.
// Source: client.ts:2662-2706
// NormalizeNumbers rewrites json.Number values into float64, recursively.
// The go-sdk v1.9 decodes StructuredContent with json/v2 exact-number
// semantics (json.Number); every downstream consumer — Go assertions, the
// goja JS face — expects the plain float64 model, so call this once at the
// decode boundary.
func NormalizeNumbers(v any) any {
	switch t := v.(type) {
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return v
		}
		return f
	case map[string]any:
		for k, e := range t {
			t[k] = NormalizeNumbers(e)
		}
		return t
	case []any:
		for i, e := range t {
			t[i] = NormalizeNumbers(e)
		}
		return t
	default:
		return v
	}
}

func TransformMCPResult(result *mcp.CallToolResult, toolName, serverName string) ([]TransformedMCPResult, string) {
	// Source: client.ts:2675-2683 — structuredContent
	if result.StructuredContent != nil {
		schema := InferCompactSchema(result.StructuredContent)
		b, _ := json.Marshal(result.StructuredContent)
		return []TransformedMCPResult{{
			Type:    MCPResultText,
			Content: string(b),
		}}, schema
	}

	// Source: client.ts:2686-2696 — content array
	if len(result.Content) > 0 {
		var all []TransformedMCPResult
		for _, c := range result.Content {
			all = append(all, TransformResultContent(c, serverName)...)
		}
		schema := ""
		if len(all) > 0 {
			schema = InferCompactSchema(all[0].Content)
		}
		return all, schema
	}

	return nil, ""
}

// ---------------------------------------------------------------------------
// ContentContainsImages — image detection
// Source: client.ts:2713-2718
// ---------------------------------------------------------------------------

// ContentContainsImages returns true if any content block is an image.
// Source: client.ts:2713-2718
func ContentContainsImages(content []mcp.Content) bool {
	for _, c := range content {
		if _, ok := c.(*mcp.ImageContent); ok {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// ProcessMCPResult — large output handling
// Source: client.ts:2720-2799
// ---------------------------------------------------------------------------

// maxMCPContentChars is the threshold for large output persistence.
// Source: client.ts:2734-2736 — mcpContentNeedsTruncation
const maxMCPContentChars = 50000

// ProcessMCPResult transforms and optionally persists large MCP tool output.
// Source: client.ts:2720-2799
func ProcessMCPResult(result *mcp.CallToolResult, toolName, serverName string) (string, error) {
	transformed, _ := TransformMCPResult(result, toolName, serverName)

	// Combine all text content
	var parts []string
	for _, t := range transformed {
		if s, ok := t.Content.(string); ok && s != "" {
			parts = append(parts, s)
		}
	}
	content := strings.Join(parts, "\n")

	// Source: client.ts:2734-2736 — check if truncation needed
	if len(content) <= maxMCPContentChars {
		return content, nil
	}

	// Source: client.ts:2741-2748 — ENABLE_MCP_LARGE_OUTPUT_FILES gate
	if env := os.Getenv("ENABLE_MCP_LARGE_OUTPUT_FILES"); env != "" {
		if env == "false" || env == "0" {
			return truncateContent(content, maxMCPContentChars), nil
		}
	}

	// Source: client.ts:2758-2765 — image content fallback
	if ContentContainsImages(result.Content) {
		return truncateContent(content, maxMCPContentChars), nil
	}

	// Source: client.ts:2768-2798 — persist to file
	persistID := fmt.Sprintf("mcp-%s-%s-%d", serverName, toolName, time.Now().UnixMilli())
	filePath, err := persistToolResult(content, persistID)
	if err != nil {
		// Fallback to truncation on failure
		return truncateContent(content, maxMCPContentChars), nil
	}

	return fmt.Sprintf("[Large output persisted to %s (%d chars). Read the file to see full output.]",
		filePath, len(content)), nil
}

// resizeImage resizes image data if it exceeds dimension or size limits.
// Source: imageResizer.ts:169-433 — maybeResizeAndDownsampleImageBuffer
//
// Returns the (possibly resized) image bytes, or an error.
// On error, callers should fall back to the original data.
// resizeImage resizes image data if it exceeds the maximum dimensions or size.
func resizeImage(data []byte, mimeType string) ([]byte, error) {
	return resizeImageWithLimits(data, mimeType, imageMaxWidth, imageMaxHeight, imageTargetRawSize)
}

// resizeImageWithLimits resizes image data using the given limits.
// Separated from resizeImage for fast unit testing with small dimensions.
func resizeImageWithLimits(data []byte, mimeType string, maxWidth, maxHeight int, targetRawSize int64) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("mcp: empty image data")
	}

	// Decode once — reuse for both dimension check and resize
	img, format, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("mcp: decode image: %w", err)
	}

	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()

	// Fast path: within limits — return original
	if int64(len(data)) <= targetRawSize && w <= maxWidth && h <= maxHeight {
		return data, nil
	}

	// Calculate target dimensions preserving aspect ratio
	if w > maxWidth {
		h = h * maxWidth / w
		w = maxWidth
	}
	if h > maxHeight {
		w = w * maxHeight / h
		h = maxHeight
	}
	// Extreme aspect ratios floor the preserved side to 0 (e.g. 4001x1 under
	// a 2000px cap); encoders reject zero dimensions, so clamp to 1. TS
	// diverges here: sharp throws on the zero side and its catch returns the
	// original buffer; Go resizes to the clamped shape instead.
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}

	// Resize using CatmullRom interpolation
	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.CatmullRom.Scale(rgba, rgba.Bounds(), img, bounds, draw.Over, nil)

	// Encode: prefer JPEG for compression, PNG for lossless formats.
	// With dimensions clamped to >=1, the only remaining encode error
	// source is the writer, and bytes.Buffer's Write never errors.
	var buf bytes.Buffer
	switch format {
	case "png":
		_ = png.Encode(&buf, rgba)
	default:
		_ = jpeg.Encode(&buf, rgba, &jpeg.Options{Quality: 80})
	}

	// If still over size limit, walk the TS quality ladder [60,40,20] and
	// stop at the first rung that fits (imageResizer.ts:256-273). If none
	// fits, TS falls through to a second resize at min(width,1000)+q20
	// (imageResizer.ts:348-372); Go has already resized to the same cap,
	// so the smallest rung is returned instead (known divergence).
	if buf.Len() > int(targetRawSize) {
		for _, q := range []int{60, 40, 20} {
			buf.Reset()
			_ = jpeg.Encode(&buf, rgba, &jpeg.Options{Quality: q})
			if buf.Len() <= int(targetRawSize) {
				break
			}
		}
	}

	return buf.Bytes(), nil
}

// truncateContent truncates content to maxLen with a truncation notice.
func truncateContent(content string, maxLen int) string {
	if len(content) <= maxLen {
		return content
	}
	return content[:maxLen] + "\n... [truncated]"
}

// persistToolResult writes tool output to a temp file.
// Source: client.ts:2768-2798 — persistToolResult
func persistToolResult(content, persistID string) (string, error) {
	tmpDir := os.TempDir()
	fileName := persistID + ".txt"
	filePath := filepath.Join(tmpDir, fileName)

	if err := os.WriteFile(filePath, []byte(content), 0600); err != nil {
		return "", fmt.Errorf("mcp: failed to persist tool result: %w", err)
	}

	return filePath, nil
}

// ---------------------------------------------------------------------------
// CallMCPToolWithUrlElicitationRetry — stub
// Source: client.ts:2813-3027
//
// URL elicitation retry is a complex feature requiring UI integration.
// This stub delegates to CallMCPTool directly.
// ---------------------------------------------------------------------------

// _callMCPTool is the internal call target for CallMCPToolWithUrlElicitationRetry.
// It defaults to CallMCPTool but can be overridden in tests.
var _callMCPTool = CallMCPTool

// CallMCPToolWithUrlElicitationRetry calls an MCP tool with URL elicitation retry.
// Source: client.ts:2813-3027 — handles -32042 (UrlElicitationRequired) error code
// with up to maxURLElicitationRetries (3) retries.
// The Go SDK handles URL elicitation at the session level via ElicitationHandler.
// This wrapper detects -32042 errors that escape the SDK (no handler configured)
// and returns a clear error message. Full retry logic requires TUI integration.
func CallMCPToolWithUrlElicitationRetry(ctx context.Context, params CallMCPToolParams) (*MCPToolCallResult, error) {
	const maxURLElicitationRetries = 3
	for attempt := 0; ; attempt++ {
		result, err := _callMCPTool(ctx, params)
		if err != nil {
			if isURLElicitationError(err) {
				if attempt >= maxURLElicitationRetries {
					return nil, fmt.Errorf("mcp: URL elicitation required for server %q, max retries (%d) exceeded: %w",
						params.Server.Name, maxURLElicitationRetries, err)
				}
				slog.Info("mcp: URL elicitation required, retrying",
					"server", params.Server.Name, "tool", params.ToolName, "attempt", attempt+1)
				continue
			}
			return nil, err
		}
		return result, nil
	}
}

// isURLElicitationError checks if an error is a URL elicitation required error (-32042).
// Source: client.ts:2862-2868 — checks McpError.code !== ErrorCode.UrlElicitationRequired
func isURLElicitationError(err error) bool {
	// Unwrap McpToolCallError to get the underlying error
	if toolErr, ok := errors.AsType[*McpToolCallError](err); ok {
		err = toolErr.Err
	}
	if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); ok {
		return rpcErr.Code == mcp.CodeURLElicitationRequired
	}
	return false
}
