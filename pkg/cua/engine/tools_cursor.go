package engine

import (
	"context"
	"fmt"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// tools_cursor.go ports platform-windows/src/tools/{get_cursor_position,
// get_screen_size}.rs (MIT, Copyright (c) 2026 Cua AI, Inc.): the two
// read-only coordinate tools. Each is one syscall behind the Backend seam.

const getCursorPositionDescription = "Return the current mouse cursor position in screen points " +
	"(origin top-left)."

const getCursorPositionSchema = `{"type":"object","properties":{},"additionalProperties":false}`

type getCursorPositionIn struct{}

func (c *core) getCursorPosition(ctx context.Context, req *mcp.CallToolRequest, in getCursorPositionIn) (*mcp.CallToolResult, any, error) {
	x, y := c.backend.CursorPosition()
	return textStructured(fmt.Sprintf("✅ Cursor at (%d, %d)", x, y),
		map[string]any{"x": x, "y": y}), nil, nil
}

const getScreenSizeDescription = "Return the size of the main display in physical pixels plus its " +
	"display scale factor. On Windows, screenshots and pixel clicks use this same physical-pixel " +
	"coordinate space. Requires no special permissions."

const getScreenSizeSchema = `{"type":"object","properties":{},"additionalProperties":false}`

type getScreenSizeIn struct{}

func (c *core) getScreenSize(ctx context.Context, req *mcp.CallToolRequest, in getScreenSizeIn) (*mcp.CallToolResult, any, error) {
	w, h, scale := c.backend.ScreenSize()
	// Upstream formats the f64 scale with Rust's Display (1, 1.25); Go's -1
	// precision produces the same minimal representation.
	return textStructured(fmt.Sprintf("✅ Main display: %dx%d pixels @ %sx", w, h,
		strconv.FormatFloat(scale, 'f', -1, 64)),
		map[string]any{"width": w, "height": h, "scale_factor": scale}), nil, nil
}
