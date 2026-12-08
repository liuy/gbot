package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Options configures New. Backend nil → the platform backend (the windows
// wiring registers itself via SetDefaultBackend; anything else gets the
// cross-platform stub).
type Options struct {
	Backend Backend
}

// defaultBackendFn is set by package backend's init, so New's nil case
// resolves to the real wiring without engine importing backend (the backend
// package implements engine's interfaces; the reverse edge would cycle).
var defaultBackendFn func() Backend

// SetDefaultBackend registers the platform backend constructor. Called by
// the backend package's init; not for other callers.
func SetDefaultBackend(f func() Backend) { defaultBackendFn = f }

// core carries the state every tool handler shares.
type core struct {
	backend Backend
	store   *Store
	rev     *RevisionLedger
	ctx     context.Context
	cancel  context.CancelFunc
}

// New builds the engine's MCP server: serverInfo gbot-cua/0.1.0,
// capabilities: tools only. The returned close func cancels the engine ctx
// (ending in-flight sessions) and releases the snapshots' retained elements.
func New(opts Options) (*mcp.Server, func() error, error) {
	b := opts.Backend
	if b == nil {
		if defaultBackendFn != nil {
			b = defaultBackendFn()
		} else {
			b = NewStubBackend()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &core{backend: b, store: NewStore(), rev: NewRevisionLedger(), ctx: ctx, cancel: cancel}
	srv := mcp.NewServer(&mcp.Implementation{Name: ServerName, Version: Version}, nil)
	registerTools(srv, c)
	return srv, func() error {
		cancel()
		c.store.ReleaseAll()
		return nil
	}, nil
}

// guardTool wraps every tool handler: the SDK runs handlers on async
// goroutines and never recovers a panic, so an unwrapped one would kill the
// daemon. A panicking handler returns the isError result instead. It is
// also the request log: tool + duration + error at INFO, so a transient
// provider stall (the >10s "uia: provider call abandoned" class) leaves a
// per-request trace on the daemon side.
func guardTool[In any](name string, fn mcp.ToolHandlerFor[In, any]) mcp.ToolHandlerFor[In, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, input In) (result *mcp.CallToolResult, out any, err error) {
		start := time.Now()
		defer func() {
			durMs := time.Since(start).Milliseconds()
			if r := recover(); r != nil {
				slog.Error("tool panic", "tool", name, "panic", r, "stack", string(debug.Stack()))
				result, out, err = errorResult(fmt.Errorf("gbot-cua internal error in %s: %v", name, r)), nil, nil
			}
			// Refusals travel as isError results (err stays nil), so the
			// error text comes off whichever channel carries it.
			if err != nil {
				slog.Info("tool call", "tool", name, "dur_ms", durMs, "error", err.Error())
			} else if result != nil && result.IsError {
				slog.Info("tool call", "tool", name, "dur_ms", durMs, "error", resultTextOf(result))
			} else {
				slog.Info("tool call", "tool", name, "dur_ms", durMs)
			}
		}()
		return fn(ctx, req, input)
	}
}

// resultTextOf renders an isError result's first text block (the refusal
// message for the request log).
func resultTextOf(res *mcp.CallToolResult) string {
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			return t.Text
		}
	}
	return ""
}

// ── result builders ──────────────────────────────────────────────────────────

// textStructured builds a success result: text (+ extra content) and the
// structured payload.
func textStructured(text string, structured map[string]any, content ...mcp.Content) *mcp.CallToolResult {
	res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
	res.Content = append(res.Content, content...)
	res.StructuredContent = structured
	return res
}

// errorResult builds an isError:true result carrying the error text.
func errorResult(err error) *mcp.CallToolResult {
	res := &mcp.CallToolResult{}
	res.SetError(err)
	return res
}

// refusalResult builds the refusal envelope: isError:true with structured
// {status:"refused", refusal:{code, message}, code}. A *RevisionRefusal adds
// the upstream reason/expected/current fields.
func refusalResult(err error) *mcp.CallToolResult {
	res := errorResult(errors.New(err.Error()))
	structured := map[string]any{
		"status": "refused",
		"code":   "",
		"refusal": map[string]any{
			"code":    "",
			"message": err.Error(),
		},
	}
	ref := structured["refusal"].(map[string]any)
	switch r := err.(type) {
	case *RevisionRefusal:
		structured["code"] = r.Code
		ref["code"] = r.Code
		ref["reason"] = r.Reason
		ref["expected"] = r.Expected
		if r.HasCurrent {
			ref["current"] = r.Current
		} else {
			ref["current"] = nil
		}
	case *Refusal:
		structured["code"] = r.Code
		ref["code"] = r.Code
	}
	res.StructuredContent = structured
	return res
}

// refuse converts a typed refusal into the result, or nil when err is not
// one.
func refuse(err error) *mcp.CallToolResult {
	switch err.(type) {
	case *RevisionRefusal, *Refusal:
		return refusalResult(err)
	}
	return nil
}

// fail renders any backend error: typed refusals keep the refusal envelope,
// everything else is a plain isError.
func fail(err error) *mcp.CallToolResult {
	if res := refuse(err); res != nil {
		return res
	}
	return errorResult(err)
}

// imageContent builds one image content block. Data carries the raw image
// bytes: the SDK marshals []byte to base64 on the wire, so pre-encoding here
// would ship base64-of-base64 and every MCP client would fail to decode it.
func imageContent(data []byte, mime string) *mcp.ImageContent {
	return &mcp.ImageContent{Data: data, MIMEType: mime}
}

// mustSchema parses an embedded upstream JSON schema.
func mustSchema(raw string) *jsonschema.Schema {
	s := &jsonschema.Schema{}
	if err := s.UnmarshalJSON([]byte(raw)); err != nil {
		panic(fmt.Sprintf("engine: bad embedded schema: %v", err))
	}
	return s
}

// registerTools registers the engine's tools and returns their names in
// registration order: the 17-tool surface — discovery/window tools, the
// action tools, the coordinate tools, and start_app.
func registerTools(srv *mcp.Server, c *core) []string {
	names := []string{
		"list_apps", "list_windows", "get_window_state", "get_desktop_state",
		"stop_app", "bring_to_front", "zoom",
		"click", "type_text", "press_key", "hotkey", "set_value", "scroll",
		"drag",
		"get_cursor_position", "get_screen_size",
		"start_app",
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "list_apps", Description: listAppsDescription, InputSchema: mustSchema(listAppsSchema)}, guardTool("list_apps", c.listApps))
	mcp.AddTool(srv, &mcp.Tool{Name: "list_windows", Description: listWindowsDescription, InputSchema: mustSchema(listWindowsSchema)}, guardTool("list_windows", c.listWindows))
	mcp.AddTool(srv, &mcp.Tool{Name: "get_window_state", Description: getWindowStateDescription, InputSchema: mustSchema(getWindowStateSchema)}, guardTool("get_window_state", c.getWindowState))
	mcp.AddTool(srv, &mcp.Tool{Name: "get_desktop_state", Description: getDesktopStateDescription, InputSchema: mustSchema(getDesktopStateSchema)}, guardTool("get_desktop_state", c.getDesktopState))
	mcp.AddTool(srv, &mcp.Tool{Name: "stop_app", Description: stopAppDescription, InputSchema: mustSchema(stopAppSchema)}, guardTool("stop_app", c.stopApp))
	mcp.AddTool(srv, &mcp.Tool{Name: "bring_to_front", Description: bringToFrontDescription, InputSchema: mustSchema(bringToFrontSchema)}, guardTool("bring_to_front", c.bringToFront))
	mcp.AddTool(srv, &mcp.Tool{Name: "zoom", Description: zoomDescription, InputSchema: mustSchema(zoomSchema)}, guardTool("zoom", c.zoom))
	mcp.AddTool(srv, &mcp.Tool{Name: "click", Description: clickDescription, InputSchema: mustSchema(clickSchema)}, guardTool("click", c.click))
	mcp.AddTool(srv, &mcp.Tool{Name: "type_text", Description: typeTextDescription, InputSchema: mustSchema(typeTextSchema)}, guardTool("type_text", c.typeText))
	mcp.AddTool(srv, &mcp.Tool{Name: "press_key", Description: pressKeyDescription, InputSchema: mustSchema(pressKeySchema)}, guardTool("press_key", c.pressKey))
	mcp.AddTool(srv, &mcp.Tool{Name: "hotkey", Description: hotkeyDescription, InputSchema: mustSchema(hotkeySchema)}, guardTool("hotkey", c.hotkey))
	mcp.AddTool(srv, &mcp.Tool{Name: "set_value", Description: setValueDescription, InputSchema: mustSchema(setValueSchema)}, guardTool("set_value", c.setValue))
	mcp.AddTool(srv, &mcp.Tool{Name: "scroll", Description: scrollDescription, InputSchema: mustSchema(scrollSchema)}, guardTool("scroll", c.scroll))
	mcp.AddTool(srv, &mcp.Tool{Name: "drag", Description: dragDescription, InputSchema: mustSchema(dragSchema)}, guardTool("drag", c.drag))
	mcp.AddTool(srv, &mcp.Tool{Name: "get_cursor_position", Description: getCursorPositionDescription, InputSchema: mustSchema(getCursorPositionSchema)}, guardTool("get_cursor_position", c.getCursorPosition))
	mcp.AddTool(srv, &mcp.Tool{Name: "get_screen_size", Description: getScreenSizeDescription, InputSchema: mustSchema(getScreenSizeSchema)}, guardTool("get_screen_size", c.getScreenSize))
	mcp.AddTool(srv, &mcp.Tool{Name: "start_app", Description: startAppDescription, InputSchema: mustSchema(startAppSchema)}, guardTool("start_app", c.startApp))
	return names
}
