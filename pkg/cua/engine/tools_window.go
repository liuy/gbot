package engine

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Window tools, ported from platform-windows/src/tools/{get_window_state,
// zoom,bring_to_front}.rs.

// UIAWalkBackstopGrace is the slack past timeout_ms before a walk task is
// abandoned (get_window_state.rs UIA_WALK_BACKSTOP_GRACE); the windows
// backend enforces it inside WalkTree.
const UIAWalkBackstopGrace = 500 * time.Millisecond

// The walker's built-in screenshot limit (walk defaults: 250 / 25 / 1568).
const DefaultMaxImageDimension = 1568

// ResolveTimeoutMs ports tool_schema.rs resolve_timeout_ms: explicit values
// clamped 100..120000, omitted → upstream's default 1000.
const (
	TimeoutMsDefault = uint64(1000)
	TimeoutMsMin     = uint64(100)
	TimeoutMsMax     = uint64(120000)
)

func ResolveTimeoutMs(v *int) uint64 {
	if v == nil {
		return TimeoutMsDefault
	}
	u := uint64(*v)
	return min(max(u, TimeoutMsMin), TimeoutMsMax)
}

const getWindowStateDescription = "Walk a running app's UIA tree and return it as compact Markdown. " +
	"Every actionable element is tagged `[N]` (an element_index); its element_token is " +
	"`<snapshot_id>:N`, where `snapshot_id` is printed in the response header and returned in " +
	"structuredContent. `Edit` elements carry `is_password` (`true` for a password field), and " +
	"the Markdown row marks a password field with `password`.\n\n" +
	"Size: a read is bounded by default (`max_elements` 250, `max_depth` 25, `timeout_ms` 1000). " +
	"When the walk stops at a budget the response carries the PARTIAL tree it collected and says " +
	"so (`truncated: true` + a ⚠️ PARTIAL TREE note); pass a larger `max_elements` / " +
	"`max_depth` / `timeout_ms`, or `query`, to reach the rest.\n\n" +
	"INVARIANT: call `get_window_state` once per turn per (pid, window_id) before any element " +
	"action against that window. This runtime's next snapshot of the same (pid, window_id) " +
	"replaces this one, stales its element tokens, and lists the replaced ids in " +
	"`invalidated_snapshot_ids`. A screenshot-only read (`include_accessibility_tree:false`) " +
	"keeps the current snapshot's rows and tokens valid. Setting BOTH " +
	"`include_accessibility_tree:false` and `include_screenshot:false` is an error.\n\n" +
	"The UIA tree walked is the window's tree (HWND-scoped); the screenshot and window bounds " +
	"reported come from the same `window_id`.\n\n" +
	"`window_id` MUST belong to `pid`; the call returns isError otherwise. The driver does not " +
	"auto-fall-back to a different window.\n\n" +
	"Set `query` to a case-insensitive substring (`a|b` for either) to project the tree to " +
	"matching rows plus their ancestor chain. Original element indices are preserved. " +
	"`total_element_count` reports the unprojected walked snapshot; `returned_element_count` " +
	"reports the projection. `elements_complete` describes the underlying walk and is " +
	"unaffected by query projection.\n\n" +
	"Always returns BOTH the element tree AND a screenshot — ground on both and cross-check " +
	"(the tree lies on some surfaces). Optional `max_image_dimension` overrides the screenshot " +
	"long-edge limit for this call; pass 0 for native resolution.\n\n" +
	"COORDINATES: x/y for the pointer tools are pixels of the delivered screenshot, top-left " +
	"origin. In the `elements` array, `frame` is the element's rectangle in screen coordinates " +
	"and `screenshot_frame` is the same rectangle in screenshot pixels: click the centre of " +
	"`screenshot_frame`, never of `frame`, or the click lands offset by the window's screen " +
	"position and any downsizing. `frame_scale` < 1 reports that the screenshot was downsized " +
	"from the captured window.\n\n" +
	"Uses `IUIAutomationCacheRequest` to batch-fetch all element properties in a single COM " +
	"call. Optional `max_elements` / `max_depth` bound the UIA walk; Markdown and structured " +
	"elements are truncated identically. `elements_complete` is false when a bound skips a " +
	"node or subtree; ending exactly at a bound remains complete.\n\n" +
	"Windows requires no special permissions."

const getWindowStateSchema = `{"type":"object","required":["pid","window_id"],"properties":{
	"pid":{"type":"integer","description":"Process ID from ` + "`list_apps`" + `."},
	"window_id":{"type":"integer","description":"HWND of the target window. Must belong to ` + "`pid`" + `. Enumerate via ` + "`list_windows`" + ` or read from ` + "`launch_app`" + `'s ` + "`windows`" + ` array."},
	"include_accessibility_tree":{"type":"boolean","description":"Default true — walk the UIA tree and return it alongside the screenshot. Set false to SKIP the UIA walk entirely and return just the screenshot plus window metadata (window_bounds, app_name, window_title) — the capture-only path for a live window preview / picture-in-picture. Setting BOTH include_accessibility_tree:false AND include_screenshot:false is an error (nothing to return)."},
	"include_screenshot":{"type":"boolean","description":"Default true — returns a grounding screenshot alongside the tree. Set false to skip the grab and return tree only (the cheap path for re-indexing before an element action)."},
	"query":{"type":"string","description":"Optional case-insensitive substring; a|b matches either. Projects both tree_markdown and structured elements to matches plus ancestors while preserving original indices. Compare total_element_count with returned_element_count; elements_complete continues to describe the underlying unprojected walk."},
	"max_elements":{"type":"integer","minimum":1,"description":"Cap on the total number of UIA nodes walked. Truncates depth-first; markdown and structured elements truncate together. Default 250; the response states when the tree was cut. With query it caps the rows that match instead: rows that do not match cost nothing, and timeout_ms bounds the search."},
	"max_depth":{"type":"integer","minimum":1,"description":"Cap on the UIA-tree walk depth. Anonymous Group/Pane/Custom wrappers (no name, value, automation id, help or action) do not count toward it; the raw depth stays capped at 25. Omit for the default (25). Lower for deep menu / Electron trees."},
	"timeout_ms":{"type":"integer","minimum":100,"maximum":120000,"description":"Wall-clock budget for the accessibility walk. The walk stops at whichever budget runs out first and the tool returns the PARTIAL tree it has. Default 1000."},
	"max_image_dimension":{"type":"integer","minimum":0,"description":"Per-call long-edge limit for the returned screenshot, in pixels (aspect ratio preserved). 0 returns native resolution. Default 1568."},
	"expect":{"type":"string","description":"Case-insensitive substring the tree must contain before the call answers (| separates alternatives). The tool re-walks up to its internal budget and reports expect_matched + expect_waited_ms; an expired expectation still returns the last tree with a warning."}
},"additionalProperties":false}`

type getWindowStateIn struct {
	PID                      uint32 `json:"pid"`
	WindowID                 uint64 `json:"window_id"`
	IncludeScreenshot        *bool  `json:"include_screenshot"`
	IncludeAccessibilityTree *bool  `json:"include_accessibility_tree"`
	Query                    string `json:"query"`
	MaxElements              *int   `json:"max_elements"`
	MaxDepth                 *int   `json:"max_depth"`
	TimeoutMs                *int   `json:"timeout_ms"`
	MaxImageDimension        *int   `json:"max_image_dimension"`
	Expect                   string `json:"expect"`
}

// elementEntry is one row of get_window_state's structured `elements`
// (upstream build_element_entry). Optional fields are omitempty.
type elementEntry struct {
	ElementIndex    int        `json:"element_index"`
	ElementToken    string     `json:"element_token,omitempty"`
	Role            string     `json:"role"`
	Label           string     `json:"label,omitempty"`
	Value           string     `json:"value,omitempty"`
	Enabled         *bool      `json:"enabled,omitempty"`
	Selected        *bool      `json:"selected,omitempty"`
	IsPassword      *bool      `json:"is_password,omitempty"`
	Actions         []string   `json:"actions,omitempty"`
	ParentIndex     *int       `json:"parent_index,omitempty"`
	Frame           *frameJSON `json:"frame,omitempty"`
	ScreenshotFrame *frameJSON `json:"screenshot_frame,omitempty"`
	InWebContent    bool       `json:"in_web_content,omitempty"`
}

type frameJSON struct {
	X int32 `json:"x"`
	Y int32 `json:"y"`
	W int32 `json:"w"`
	H int32 `json:"h"`
}

func (c *core) getWindowState(ctx context.Context, req *mcp.CallToolRequest, in getWindowStateIn) (*mcp.CallToolResult, any, error) {
	b := c.backend
	pid, hwnd := in.PID, in.WindowID
	// Validate window belongs to pid — the two-step lookup. The exact
	// HWND is probed through Win32 first; the full listing runs only on a miss.
	lookup := LookupWindowForPID(pid, hwnd,
		func(h uint64) (Window, bool) { return b.WindowInfoByHandle(h) },
		func() []Window { w, _ := b.ListWindows(nil); return w })
	var window Window
	switch lookup.Kind {
	case LookupFound:
		window = lookup.Window
	case LookupOtherPid:
		return errorResult(fmt.Errorf(
			"window_id %d belongs to pid %d, not pid %d. Call `list_windows({\"pid\": %d})` to get this pid's own windows.",
			hwnd, lookup.Owner, pid, pid)), nil, nil
	default:
		return errorResult(fmt.Errorf(
			"No window with window_id %d exists. Call `list_windows({\"pid\": %d})` for candidates.",
			hwnd, pid)), nil, nil
	}

	// Window identity metadata: title + on-screen rectangle from the lookup we
	// already did, plus the owning process's executable name.
	appName := ""
	if procs, err := b.ListProcesses(); err == nil {
		for _, p := range procs {
			if p.PID == pid {
				appName = p.Name
				break
			}
		}
	}
	// The canonical per-call cap wins outright (0 = native); without it the
	// configured default applies.
	limits := ImageDimensionLimits{Configured: DefaultMaxImageDimension, MaxImageDimension: -1}
	if in.MaxImageDimension != nil {
		limits.MaxImageDimension = *in.MaxImageDimension
	}
	maxDim := limits.Resolve()
	timeoutMs := ResolveTimeoutMs(in.TimeoutMs)
	maxElements := 250
	if in.MaxElements != nil {
		maxElements = *in.MaxElements
	}
	maxDepth := DefaultMaxDepth
	if in.MaxDepth != nil {
		maxDepth = *in.MaxDepth
	}
	doTree := in.IncludeAccessibilityTree == nil || *in.IncludeAccessibilityTree
	doShot := (in.IncludeScreenshot == nil || *in.IncludeScreenshot)
	if !doTree && !doShot {
		return errorResult(fmt.Errorf(
			"Nothing to return: both include_accessibility_tree:false and include_screenshot:false. " +
				"Set at least one to true.")), nil, nil
	}
	if in.Expect != "" && !doTree {
		return errorResult(fmt.Errorf(
			"expect requires the accessibility tree; include_accessibility_tree:false leaves nothing to match.")), nil, nil
	}

	// The tree walk runs under timeout_ms inside the backend (the backstop is
	// the backend's own; an uninterruptible provider is abandoned at
	// budget+grace and arrives as the fabricated empty tree). With expect set
	// the walk re-runs inside waitExpect until the tree body carries the
	// expectation, the budget expires, or ctx ends; a walk error inside the
	// loop is remembered and surfaces only when the FINAL walk errored.
	var tree *Tree
	var expectMatched bool
	var expectWaited time.Duration
	if doTree {
		var walkErr error
		walk := func() string {
			t, err := b.WalkTree(hwnd, in.Query, maxElements, maxDepth, time.Duration(timeoutMs)*time.Millisecond)
			if err != nil {
				walkErr = err
				return ""
			}
			walkErr = nil
			tree = t
			return t.Markdown
		}
		if in.Expect != "" {
			expectMatched, expectWaited = waitExpect(ctx, in.Expect, walk)
		} else {
			walk()
		}
		if walkErr != nil {
			return fail(walkErr), nil, nil
		}
	}

	// Screenshot AND its error travel together, so the response can surface
	// *why* there is no image (the minimized-window guard is the load-bearing
	// case).
	var (
		pngBytes                 []byte
		screenshotErr            string
		screenshotW, screenshotH int
		nativeW, nativeH         int
		haveScreenshot           bool
	)
	if doShot {
		img, err := b.CaptureWindow(hwnd)
		if err != nil {
			screenshotErr = err.Error()
		} else {
			nativeW, nativeH = img.W, img.H
			raw, encErr := EncodeBGRAToPNG(img.Pix, img.W, img.H)
			if encErr != nil {
				screenshotErr = encErr.Error()
			} else {
				resized, rerr := ResizePNGIfNeeded(raw, maxDim)
				if rerr != nil {
					screenshotErr = rerr.Error()
				} else {
					pngBytes = resized
					screenshotW, screenshotH, _ = PNGDimensions(pngBytes)
					haveScreenshot = true
				}
			}
		}
	}

	var content []mcp.Content
	structured := map[string]any{"window_id": hwnd, "pid": pid}
	if in.Expect != "" {
		structured["expect_matched"] = expectMatched
		structured["expect_waited_ms"] = expectWaited.Milliseconds()
	}
	var invalidated []string
	revision := uint64(0)

	if tree != nil {
		count := 0
		for i := range tree.Nodes {
			if tree.Nodes[i].Index >= 0 {
				count++
			}
		}
		walk := tree.Outcome

		// Publish the snapshot (tokens mint from its id). The revision is
		// recorded from the same read; the identity suffix rides the text
		// header's first line, as upstream's window_state_view::apply does.
		scale := 0.0
		sw, sh, nw := 0, 0, 0
		if haveScreenshot && nativeW > 0 {
			scale = float64(nativeW) / float64(screenshotW)
			sw, sh, nw = screenshotW, screenshotH, nativeW
		}
		snapshotID, replaced := c.store.Publish(pid, hwnd, tree, scale, sw, sh, nw, nativeH)
		for _, id := range replaced {
			invalidated = append(invalidated, FormatSnapshotID(id))
		}
		structured["snapshot_id"] = FormatSnapshotID(snapshotID)
		revision = c.rev.RecordRevision(pid, hwnd,
			ViewKey{Query: in.Query, MaxElements: maxElements, MaxDepth: maxDepth},
			tree.Markdown)
		structured["ui_tree_revision"] = revision

		header := fmt.Sprintf("window_id=%d pid=%d elements=%d snapshot_id=%s ui_tree_revision=%d",
			hwnd, pid, count, FormatSnapshotID(snapshotID), revision)
		if note := tree.WalkNote; note != "" {
			header += "\n" + note
		}
		markdown := header + "\n\n" + tree.Markdown
		if in.Expect != "" && !expectMatched {
			reason := fmt.Sprintf("no match for %q within %s", in.Expect, expectWaited.Round(time.Millisecond))
			structured["expect_reason"] = reason
			markdown += "\n⚠️ expect not matched: " + reason
		}
		content = append(content, &mcp.TextContent{Text: markdown})
		structured["element_count"] = count
		structured["elements_complete"] = tree.Complete
		structured["tree_markdown"] = tree.Markdown
		for k, v := range walk.StructuredFields() {
			structured[k] = v
		}

		// Structured elements — the preferred consumption path.
		elements := make([]elementEntry, 0, count)
		for i := range tree.Nodes {
			if e, ok := buildElementEntry(&tree.Nodes[i], snapshotID); ok {
				elements = append(elements, e)
			}
		}
		// Screenshot pixels: the capture's top-left is the DWM bitmap origin
		// (the inverse of the pixel tools' bitmap_to_screen), downsized by
		// delivered/native.
		if haveScreenshot && nativeW > 0 {
			ox, oy, ok := b.WindowCaptureOrigin(hwnd)
			if !ok {
				ox, oy = 0, 0
			}
			deliveredScale := float64(screenshotW) / float64(nativeW)
			for i := range elements {
				if elements[i].Frame != nil && ScreenshotFramesValid(deliveredScale) {
					f := ScreenshotFrame(
						[4]int32{elements[i].Frame.X, elements[i].Frame.Y,
							elements[i].Frame.X + elements[i].Frame.W, elements[i].Frame.Y + elements[i].Frame.H},
						float64(ox), float64(oy), deliveredScale)
					elements[i].ScreenshotFrame = &frameJSON{X: f[0], Y: f[1], W: f[2], H: f[3]}
				}
			}
		}
		// A query read projects the elements to the rows the filtered tree
		// renders (indices preserved).
		if in.Query != "" {
			visible := map[int]bool{}
			for _, line := range strings.Split(tree.Markdown, "\n") {
				rendered := strings.TrimSpace(strings.TrimPrefix(strings.TrimLeft(line, " "), "- ["))
				if idxText, _, found := strings.Cut(rendered, "]"); found {
					if n, err := strconv.Atoi(strings.TrimSpace(idxText)); err == nil {
						visible[n] = true
					}
				}
			}
			kept := make([]elementEntry, 0, len(elements))
			for _, e := range elements {
				if visible[e.ElementIndex] {
					kept = append(kept, e)
				}
			}
			elements = kept
		}
		structured["total_element_count"] = count
		structured["returned_element_count"] = len(elements)
		structured["elements"] = elements

		// A walk that found zero actionable elements is NOT a clean snapshot —
		// mark it degraded per upstream's count == 0 arms.
		if count == 0 {
			structured["degraded"] = true
			if note := tree.WalkNote; note != "" {
				structured["degraded_reason"] = note
			} else {
				structured["degraded_reason"] = "ax_tree_empty: the UIA walk returned no actionable " +
					"elements. The window may be a non-UIA surface (canvas/WebGL/custom-drawn) or " +
					"its accessibility tree was not ready (Chromium/Electron require a UIA-enable + " +
					"settle). Do not treat element data as authoritative — re-snapshot if the app " +
					"just launched, otherwise switch to the visual path."
				structured["escalation"] = map[string]any{
					"recommended": "px",
					"reason":      "non-AX surface — act by pixel (x,y) off the screenshot in this response (an element px action).",
				}
			}
		}
	}

	// A screenshot-only read adds an image but no element rows: it refreshes
	// the current snapshot's pixel frame in place and keeps its tokens valid.
	// Only a window with no element snapshot yet gets a new, empty one.
	if tree == nil && haveScreenshot && nativeW > 0 {
		scale := float64(nativeW) / float64(screenshotW)
		if id, ok := c.store.RefreshScreenshot(pid, hwnd, scale, screenshotW, screenshotH, nativeW, nativeH); ok {
			sid := FormatSnapshotID(id)
			content = append(content, &mcp.TextContent{Text: fmt.Sprintf(
				"Screenshot only: snapshot %s keeps its rows, and its element_tokens (%s:N) stay valid.", sid, sid)})
			structured["snapshot_id"] = sid
			structured["screenshot_refreshed_snapshot"] = true
		} else {
			id, replaced := c.store.Publish(pid, hwnd, nil, scale, screenshotW, screenshotH, nativeW, nativeH)
			structured["snapshot_id"] = FormatSnapshotID(id)
			for _, rid := range replaced {
				invalidated = append(invalidated, FormatSnapshotID(rid))
			}
		}
	}
	if len(invalidated) > 0 {
		content = append(content, &mcp.TextContent{Text: fmt.Sprintf(
			"Invalidated snapshots %s: their element_tokens are stale.", strings.Join(invalidated, ", "))})
		structured["invalidated_snapshot_ids"] = invalidated
	}

	if haveScreenshot {
		content = append(content, imageContent(pngBytes, "image/png"))
		structured["screenshot_width"] = screenshotW
		structured["screenshot_height"] = screenshotH
		if scale, orig, ok := PublishFrameScale(screenshotW, nativeW); ok {
			structured["frame_scale"] = scale
			structured["screenshot_original_width"] = orig
		}
		structured["screenshot_mime_type"] = "image/png"
	} else if screenshotErr != "" {
		content = append(content, &mcp.TextContent{Text: "screenshot unavailable: " + screenshotErr})
		structured["screenshot_error"] = screenshotErr
	}

	if window.Title != "" {
		structured["window_title"] = window.Title
	}
	structured["window_bounds"] = map[string]any{
		"x": window.X, "y": window.Y, "width": window.W, "height": window.H,
	}
	if appName != "" {
		structured["app_name"] = appName
	}
	structured["coordinate_frame"] = "window"
	structured["frame_note"] = WindowFrameNote

	res := &mcp.CallToolResult{Content: content, StructuredContent: structured}
	if len(content) == 0 {
		return errorResult(fmt.Errorf(
			"No content produced for window_id %d: the accessibility tree was skipped "+
				"(include_accessibility_tree:false) and no screenshot was returned.", hwnd)), nil, nil
	}
	return res, nil, nil
}

// buildElementEntry ports get_window_state.rs build_element_entry: nil
// (display-only rows render in markdown only) when the row has no index.
func buildElementEntry(n *Node, snapshotID uint32) (elementEntry, bool) {
	if n.Index < 0 {
		return elementEntry{}, false
	}
	entry := elementEntry{
		ElementIndex: n.Index,
		Role:         n.ControlType,
		InWebContent: n.InWebContent,
	}
	entry.ElementToken = TokenFor(snapshotID, n.Index)
	// label: name → value → automation_id → help_text.
	label := n.Name
	if label == "" {
		label = n.Value
	}
	if label == "" {
		label = n.AutomationID
	}
	if label == "" {
		label = n.HelpText
	}
	if label != "" {
		entry.Label = label
	}
	// Value rides separately from label: a control with both a name AND text
	// would otherwise hide the text from a caller reading the structured side.
	if n.Value != "" {
		entry.Value = n.Value
	}
	entry.Enabled = n.Enabled
	entry.Selected = n.Selected
	entry.IsPassword = n.IsPassword
	if len(n.Actions) > 0 {
		entry.Actions = n.Actions
	}
	if n.ParentIndex >= 0 {
		p := n.ParentIndex
		entry.ParentIndex = &p
	}
	if n.HasRect {
		entry.Frame = &frameJSON{X: n.Rect[0], Y: n.Rect[1], W: n.Rect[2] - n.Rect[0], H: n.Rect[3] - n.Rect[1]}
	}
	return entry, true
}

// ── bring_to_front ───────────────────────────────────────────────────────────

const bringToFrontDescription = "Activate `pid`'s window (or `window_id` if specified) -- bring it to " +
	"the OS foreground.\n\n" +
	"**This deliberately breaks the no-foreground contract.** It is not part of the normal " +
	"input ladder. Use `bring_to_front` only for a focus-proxy surface that must remain " +
	"foreground across multiple calls, such as an RDP or Windows App session, or when repeated " +
	"action-scoped activation prevents the remote surface from accepting input, and as the " +
	"recovery path for a minimized window's capture.\n\n" +
	"Implementation uses the `AttachThreadInput` trick to bypass Windows' foreground-lock when " +
	"the daemon is not at UIAccess integrity. Returns structured `{previous_fg_hwnd, " +
	"now_fg_hwnd}` so callers can later restore. Windows only."

const bringToFrontSchema = `{"type":"object","required":["pid"],"properties":{
	"pid":{"type":"integer","description":"Target process ID."},
	"window_id":{"type":"integer","description":"Optional HWND. Defaults to pid's first visible top-level window."}
},"additionalProperties":false}`

type bringToFrontIn struct {
	PID      uint32  `json:"pid"`
	WindowID *uint64 `json:"window_id"`
}

func (c *core) bringToFront(ctx context.Context, req *mcp.CallToolRequest, in bringToFrontIn) (*mcp.CallToolResult, any, error) {
	b := c.backend
	hwnd := uint64(0)
	if in.WindowID != nil {
		hwnd = *in.WindowID
	} else {
		windows, err := b.ListWindows(&in.PID)
		if err != nil {
			return fail(err), nil, nil
		}
		if len(windows) == 0 {
			return errorResult(fmt.Errorf(
				"bring_to_front: no windows found for pid %d. Provide window_id.", in.PID)), nil, nil
		}
		hwnd = windows[0].Hwnd
	}
	outcome, err := b.BringToFront(hwnd)
	if err != nil {
		return errorResult(fmt.Errorf("bring_to_front: %w", err)), nil, nil
	}
	prev, now, raised, restored := outcome.PrevFG, outcome.NowFG, outcome.Raised, outcome.Restored
	focused := now == hwnd
	var msg string
	structured := map[string]any{
		"previous_fg_hwnd": fmt.Sprintf("0x%x", prev),
		"now_fg_hwnd":      fmt.Sprintf("0x%x", now),
		"target_hwnd":      fmt.Sprintf("0x%x", hwnd),
		"landed_on_target": focused,
		"raised":           raised,
		"restored":         restored,
	}
	if focused {
		msg = fmt.Sprintf("✅ bring_to_front: pid %d hwnd 0x%x is now foreground (was 0x%x).", in.PID, hwnd, prev)
		return textStructured(msg, structured), nil, nil
	}
	if raised {
		msg = fmt.Sprintf("bring_to_front: exact target hwnd 0x%x was raised in z-order, but "+
			"Windows kept foreground on hwnd 0x%x; foreground activation failed.", hwnd, now)
	} else {
		msg = fmt.Sprintf("bring_to_front could neither focus nor raise target 0x%x (current "+
			"foreground 0x%x).", hwnd, now)
	}
	structured["code"] = "foreground_unavailable"
	structured["effect"] = "refused"
	structured["pid"] = in.PID
	structured["window_id"] = hwnd
	structured["actual_foreground_window_id"] = now
	res := errorResult(fmt.Errorf("%s", msg))
	res.StructuredContent = structured
	return res, nil, nil
}

// ── zoom ─────────────────────────────────────────────────────────────────────

const zoomDescription = "Zoom into a rectangular region of a window screenshot at full (native) " +
	"resolution. Use this when `get_window_state` returned a resized image and you need to " +
	"read small text, identify icons, or verify UI details.\n\n" +
	"Corners, not a size: x1,y1 is the top-left and x2,y2 the bottom-right. Coordinates are " +
	"in the same pixel space as the screenshot returned by `get_window_state` (i.e. the " +
	"resized image if `max_image_dimension` is active). The maximum zoom region width is " +
	"500 px in scaled-image coordinates.\n\n" +
	"A 20% padding is automatically added on every side of the requested region so the target " +
	"remains visible even if the caller's coordinates are slightly off."

const zoomSchema = `{"type":"object","required":["pid","window_id","x1","y1","x2","y2"],"properties":{
	"pid":{"type":"integer","description":"Target process ID."},
	"window_id":{"type":"integer","description":"HWND of the target window."},
	"x1":{"type":"number","description":"Left edge of the region (resized-image pixels)."},
	"y1":{"type":"number","description":"Top edge of the region (resized-image pixels)."},
	"x2":{"type":"number","description":"Right edge of the region (resized-image pixels)."},
	"y2":{"type":"number","description":"Bottom edge of the region (resized-image pixels)."}
},"additionalProperties":false}`

type zoomIn struct {
	PID      uint32  `json:"pid"`
	WindowID uint64  `json:"window_id"`
	X1       float64 `json:"x1"`
	Y1       float64 `json:"y1"`
	X2       float64 `json:"x2"`
	Y2       float64 `json:"y2"`
}

func (c *core) zoom(ctx context.Context, req *mcp.CallToolRequest, in zoomIn) (*mcp.CallToolResult, any, error) {
	b := c.backend
	if in.X2 <= in.X1 || in.Y2 <= in.Y1 {
		return errorResult(fmt.Errorf("Invalid region: x2 must be > x1 and y2 must be > y1.")), nil, nil
	}
	if in.X2-in.X1 > 500.0 {
		return errorResult(fmt.Errorf(
			"Zoom region too wide: %d px > 500 px max. Use a narrower region (max 500 px in scaled-image coordinates).",
			int(in.X2-in.X1))), nil, nil
	}

	// The caller's coordinates are in the (possibly downscaled) screenshot
	// space of the last get_window_state call, but the crop below runs on a
	// fresh native-resolution capture. Scale by the stored resize ratio so the
	// crop lands on the intended region.
	scale, err := c.store.ScreenshotContext(in.PID, in.WindowID)
	if err != nil {
		return refuse(err), nil, nil
	}
	snap, snapOK := c.store.SnapshotFor(in.PID, in.WindowID)
	if !snapOK || snap == nil {
		return refuse(&Refusal{Code: "screenshot_context_missing", Message: "No screenshot frame for this window: call get_window_state(pid, window_id) with the default screenshot and take x,y from that image."}), nil, nil
	}
	nx1, ny1, nx2, ny2 := in.X1*scale, in.Y1*scale, in.X2*scale, in.Y2*scale

	bgra, cerr := b.CaptureWindow(in.WindowID)
	if cerr != nil {
		return errorResult(fmt.Errorf("Zoom failed: %w", cerr)), nil, nil
	}
	png, perr := EncodeBGRAToPNG(bgra.Pix, bgra.W, bgra.H)
	if perr != nil {
		return errorResult(fmt.Errorf("Zoom failed: %w", perr)), nil, nil
	}
	crop, jerr := CropToJPEG(png, nx1, ny1, nx2, ny2, 500)
	if jerr != nil {
		return errorResult(fmt.Errorf("Zoom failed: %w", jerr)), nil, nil
	}
	if zerr := c.store.SetZoom(in.PID, in.WindowID, snap.ID, &ZoomContext{
		OriginX: crop.OriginX, OriginY: crop.OriginY, ScaleInv: crop.ScaleInv,
	}); zerr != nil {
		return refuse(zerr), nil, nil
	}
	// Upstream continues with from_zoom click advice; trimmed — our click
	// has no from_zoom.
	summary := "✅ Zoomed region captured at native resolution."
	structured := map[string]any{
		"width":     crop.OutW,
		"height":    crop.OutH,
		"format":    "jpeg",
		"mime_type": "image/jpeg",
	}
	return textStructured(summary, structured, imageContent(crop.JPEG, "image/jpeg")), nil, nil
}
