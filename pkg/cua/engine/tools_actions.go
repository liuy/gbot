package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// tools_actions.go ports platform-windows/src/tools/{click,type_text,
// press_key,hotkey,set_value,scroll,drag}.rs (MIT, Copyright (c) 2026 Cua AI,
// Inc.; commit 0b7a14ae). The click has one route (a documented deviation
// from upstream): the UIA pattern ladder (upstream's background rung) first,
// then foreground SendInput; PostMessage / targeted injection sit between
// them upstream and are not ported. Keyboard and wheel delivery is
// foreground-only. The drag likewise ports only upstream's
// delivery_mode:"foreground" SendInput route — the desktop-scope
// coordinate-routed route, the posted-message drag, the synthetic-pen
// fallback and the cursor-overlay tracking have no counterpart in this
// engine's foreground-only delivery model (the engine package doc lists the
// cut).

const clickDescription = "Click a UI element identified by `element_token` (from the most recent " +
	"`get_window_state` for this window) or by screenshot-pixel coordinates `x`,`y`. The single " +
	"route tries the UIA pattern ladder first (Invoke → Toggle → SelectionItem → ExpandCollapse, " +
	"semantic actions that work even when the element is occluded) and falls back to a real " +
	"SendInput click at the resolved screen point, briefly fronting the window. Buttons: left / " +
	"right / middle; `count` 2 and 3 emit double / triple clicks. `action: \"expand\"` on an " +
	"`element_token` opens the element through UIA ExpandCollapsePattern. UIA patterns are only " +
	"tried for a single left/middle click on an element target; every other shape goes straight " +
	"to the SendInput rung.\n\n" +
	"COORDINATES: x/y are pixels of the delivered screenshot (top-left origin) — click the " +
	"centre of `screenshot_frame`, never of `frame`, or the click lands offset.\n\n" +
	"INVARIANT: call `get_window_state` once per turn per (pid, window_id) before any element " +
	"action against that window; snapshot ids from older reads are refused as stale."

const clickSchema = `{"type":"object","properties":{
	"pid":{"type":"integer","description":"Target process ID."},
	"window_id":{"type":"integer","description":"HWND of the target window. Omit when element_token is supplied (the token carries it)."},
	"element_token":{"type":"string","pattern":"^s[0-9a-f]{8}:[0-9]+$","description":"Opaque element handle from get_window_state. When supplied, the click is addressed to that exact element."},
	"action":{"type":"string","description":"Accessibility action for an element_token target. \"expand\" opens the element through UIA ExpandCollapsePattern. Omit for the default click."},
	"x":{"type":"number","description":"X in window-local screenshot pixels — same space as the PNG get_window_state returns. Must be provided together with y."},
	"y":{"type":"number","description":"Y in window-local screenshot pixels. Must be provided together with x."},
	"button":{"type":"string","enum":["left","right","middle"],"description":"Mouse button. Default left."},
	"count":{"type":"integer","minimum":1,"maximum":3,"description":"Click count — 1 (single), 2 (double), 3 (triple). Default 1."},
	"ui_tree_revision":{"type":"integer","description":"Optional freshness guard: the ui_tree_revision returned with your get_window_state read. The call is refused when the tree changed since that read."}
},"additionalProperties":false}`

type clickIn struct {
	PID            uint32   `json:"pid"`
	WindowID       uint64   `json:"window_id"`
	ElementToken   string   `json:"element_token"`
	Action         string   `json:"action"`
	X              *float64 `json:"x"`
	Y              *float64 `json:"y"`
	Button         string   `json:"button"`
	Count          *int     `json:"count"`
	UITreeRevision *uint64  `json:"ui_tree_revision"`
}

const typeTextDescription = "Type `text` at the target window's focused element via SendInput " +
	"(foreground delivery: the window is fronted for the transaction and the previous foreground " +
	"restored afterwards). Pass `element_token` (from get_window_state) to focus that exact " +
	"element first — with a real click fallback when UIA SetFocus is rejected. Line breaks are " +
	"delivered as real Enter keystrokes and \\r\\n collapses to one Return; text is sent in " +
	"batches of up to 16 key events."

const typeTextSchema = `{"type":"object","required":["text"],"properties":{
	"pid":{"type":"integer","description":"Target process ID."},
	"window_id":{"type":"integer","description":"HWND of the target window. Omit when element_token is supplied (the token carries it)."},
	"element_token":{"type":"string","pattern":"^s[0-9a-f]{8}:[0-9]+$","description":"Opaque element handle from get_window_state. When supplied, the element is focused (UIA SetFocus, click fallback) before the text is sent."},
	"text":{"type":"string","description":"Text to insert at the focused element's cursor."},
	"ui_tree_revision":{"type":"integer","description":"Optional freshness guard: the ui_tree_revision returned with your get_window_state read. The call is refused when the tree changed since that read."}
},"additionalProperties":false}`

type typeTextIn struct {
	PID            uint32  `json:"pid"`
	WindowID       uint64  `json:"window_id"`
	ElementToken   string  `json:"element_token"`
	Text           string  `json:"text"`
	UITreeRevision *uint64 `json:"ui_tree_revision"`
}

const pressKeyDescription = "Press a named key (optionally with modifiers) on the target window " +
	"via SendInput (foreground delivery). The key resolves on the target thread's keyboard " +
	"layout, so a single letter types what a user's keyboard would type. Pass `element_token` " +
	"to focus that exact element first."

const pressKeySchema = `{"type":"object","required":["key"],"properties":{
	"pid":{"type":"integer","description":"Target process ID."},
	"window_id":{"type":"integer","description":"HWND of the target window. Omit when element_token is supplied (the token carries it)."},
	"element_token":{"type":"string","pattern":"^s[0-9a-f]{8}:[0-9]+$","description":"Opaque element handle from get_window_state. When supplied, the element is focused before the key is sent."},
	"key":{"type":"string","description":"Key name: a single character, or enter, tab, escape, space, backspace, delete, insert, home, end, pageup, pagedown, up, down, left, right, f1-f12, capslock, numlock."},
	"modifiers":{"type":"array","items":{"type":"string"},"description":"Modifier keys held during the press: ctrl, shift, alt, win."},
	"ui_tree_revision":{"type":"integer","description":"Optional freshness guard: the ui_tree_revision returned with your get_window_state read. The call is refused when the tree changed since that read."}
},"additionalProperties":false}`

type pressKeyIn struct {
	PID            uint32   `json:"pid"`
	WindowID       uint64   `json:"window_id"`
	ElementToken   string   `json:"element_token"`
	Key            string   `json:"key"`
	Modifiers      []string `json:"modifiers"`
	UITreeRevision *uint64  `json:"ui_tree_revision"`
}

const hotkeyDescription = "Press a key combination: `keys` is the chord in array order, e.g. " +
	"[\"ctrl\",\"shift\",\"t\"] — every modifier is held while the last non-modifier key is " +
	"pressed, then released in reverse. Sent via SendInput so TranslateAccelerator-based apps " +
	"see the shortcut. At least two keys. Pass `element_token` to focus that exact element first."

const hotkeySchema = `{"type":"object","required":["keys"],"properties":{
	"pid":{"type":"integer","description":"Target process ID."},
	"window_id":{"type":"integer","description":"HWND of the target window. Omit when element_token is supplied (the token carries it)."},
	"element_token":{"type":"string","pattern":"^s[0-9a-f]{8}:[0-9]+$","description":"Opaque element handle from get_window_state. When supplied, the element is focused before the chord is sent."},
	"keys":{"type":"array","items":{"type":"string"},"description":"The chord in array order: modifiers first, the triggering key last (e.g. [\"ctrl\",\"s\"])."},
	"ui_tree_revision":{"type":"integer","description":"Optional freshness guard: the ui_tree_revision returned with your get_window_state read. The call is refused when the tree changed since that read."}
},"additionalProperties":false}`

type hotkeyIn struct {
	PID            uint32   `json:"pid"`
	WindowID       uint64   `json:"window_id"`
	ElementToken   string   `json:"element_token"`
	Keys           []string `json:"keys"`
	UITreeRevision *uint64  `json:"ui_tree_revision"`
}

const setValueDescription = "Set the value of an editable element (text field, slider, progress " +
	"bar) through UIA: ValuePattern first, RangeValuePattern for numeric ranges (`value` must " +
	"parse as a float there). Requires `element_token`. For combo boxes, check boxes and radio " +
	"buttons use `click` instead — a UIA value write on a combo box may change the shown text " +
	"without the app treating it as a selection."

const setValueSchema = `{"type":"object","required":["value","element_token"],"properties":{
	"pid":{"type":"integer","description":"Target process ID."},
	"window_id":{"type":"integer","description":"HWND of the target window."},
	"element_token":{"type":"string","pattern":"^s[0-9a-f]{8}:[0-9]+$","description":"Opaque element handle from get_window_state."},
	"value":{"type":"string","description":"The value to set. RangeValuePattern targets parse it as a float."},
	"ui_tree_revision":{"type":"integer","description":"Optional freshness guard: the ui_tree_revision returned with your get_window_state read. The call is refused when the tree changed since that read."}
},"additionalProperties":false}`

type setValueIn struct {
	PID            uint32  `json:"pid"`
	WindowID       uint64  `json:"window_id"`
	ElementToken   string  `json:"element_token"`
	Value          string  `json:"value"`
	UITreeRevision *uint64 `json:"ui_tree_revision"`
}

const scrollDescription = "Scroll a window or element. With `element_token` the element's UIA " +
	"ScrollPattern is driven directly (works while occluded). Otherwise a SendInput wheel event " +
	"routes to the window under the coordinates: pass screenshot-pixel `x`,`y` (e.g. the centre " +
	"of a scrollable region from get_window_state) or omit them for the window centre. " +
	"`by:\"page\"` multiplies the tick count by three."

const scrollSchema = `{"type":"object","required":["direction"],"properties":{
	"pid":{"type":"integer","description":"Target process ID."},
	"window_id":{"type":"integer","description":"HWND of the target window. Omit when element_token is supplied (the token carries it)."},
	"element_token":{"type":"string","pattern":"^s[0-9a-f]{8}:[0-9]+$","description":"Opaque element handle from get_window_state. When supplied, the element's UIA ScrollPattern is driven."},
	"direction":{"type":"string","enum":["up","down","left","right"],"description":"Scroll direction."},
	"by":{"type":"string","enum":["line","page"],"description":"Unit for the scroll amount. Default line; page multiplies by 3."},
	"amount":{"type":"integer","minimum":1,"maximum":50,"description":"Scroll amount in wheel detents / UIA increments. Default 3."},
	"x":{"type":"number","description":"X in window-local screenshot pixels for the wheel target. Must be provided together with y."},
	"y":{"type":"number","description":"Y in window-local screenshot pixels for the wheel target."},
	"ui_tree_revision":{"type":"integer","description":"Optional freshness guard: the ui_tree_revision returned with your get_window_state read. The call is refused when the tree changed since that read."}
},"additionalProperties":false}`

type scrollIn struct {
	PID            uint32   `json:"pid"`
	WindowID       uint64   `json:"window_id"`
	ElementToken   string   `json:"element_token"`
	Direction      string   `json:"direction"`
	By             string   `json:"by"`
	Amount         *int     `json:"amount"`
	X              *float64 `json:"x"`
	Y              *float64 `json:"y"`
	UITreeRevision *uint64  `json:"ui_tree_revision"`
}

// ── shared plumbing ──────────────────────────────────────────────────────────

// actionTarget is the resolved target of an element-addressed tool: the
// admitted snapshot row (nil when the call is pixel-addressed), its index,
// and the validated host window.
type actionTarget struct {
	snapshot *Snapshot
	idx      int
	element  Element
	hwnd     uint64
}

// resolveActionTarget is the common prefix of every element-addressed tool:
// token resolution (the token alone names its window — a window_id, when
// given, must agree with it) → window resolution (the pid's first window
// when neither names one) → the revision check against that resolved window
// → window validation (the coded window_target_* refusals). pixel-addressed
// calls skip the token step.
func (c *core) resolveActionTarget(tool string, pid uint32, windowID uint64, token string, revision *uint64) (*actionTarget, *mcp.CallToolResult) {
	t := &actionTarget{}
	if token != "" {
		snap, idx, el, refusal := c.store.Resolve(pid, token, windowID)
		if refusal != nil {
			return nil, refusalResult(refusal)
		}
		t.snapshot, t.idx, t.element = snap, idx, el
		windowID = snap.WindowID
	}
	if windowID == 0 {
		// No window_id and no token: fall back to the pid's first window.
		wins, err := c.backend.ListWindows(&pid)
		if err != nil || len(wins) == 0 {
			return nil, errorResult(fmt.Errorf(
				"No windows found for pid %d. Provide window_id.", pid))
		}
		windowID = wins[0].Hwnd
	}
	// The freshness guard applies to the pixel path too, where window_id
	// may have been omitted — hence after the window is resolved.
	if revision != nil {
		if err := c.rev.CheckRevision(tool, *revision, pid, windowID); err != nil {
			return nil, refusalResult(err)
		}
	}
	// exact_window_ownership_result: a mismatched or dead HWND is a coded
	// refusal before any dispatch.
	owner, ok := c.backend.WindowOwnerPID(windowID)
	switch {
	case ok && owner != pid:
		return nil, refusalResult(&Refusal{
			Code: "window_target_mismatch",
			Message: fmt.Sprintf("window_id %d belongs to pid %d, not pid %d.",
				windowID, owner, pid),
		})
	case !ok:
		return nil, refusalResult(&Refusal{
			Code:    "window_target_not_found",
			Message: fmt.Sprintf("window_id %d is closed, stale, or invalid.", windowID),
		})
	}
	t.hwnd = windowID
	return t, nil
}

// refuseIfDisabled ports impl_.rs refuse_if_disabled: an admitted element
// reporting IsEnabled=false refuses the action — the app would ignore it.
func refuseIfDisabled(el Element, tool string) *mcp.CallToolResult {
	if el == nil {
		return nil
	}
	enabled, err := el.IsEnabled()
	if err != nil || enabled {
		return nil
	}
	return refusalResult(&Refusal{Code: "element_disabled", Message: fmt.Sprintf(
		"refusing %s: the target reports IsEnabled=false, so the app would ignore it. "+
			"Nothing was sent. Snapshot again and act once the element reports enabled", tool)})
}

// uwpBypassHook carries the windows fg_bypass shield into the pure ladder;
// the default runs fn directly (Linux fakes, the stub backend). The windows
// wiring registers uia.RunWithUWPBypass via SetUWPBypassHook.
var uwpBypassHook = func(hwnd uint64, fn func() bool) bool { return fn() }

// SetUWPBypassHook registers the fg_bypass shield. Called by the windows
// backend's init; not for other callers.
func SetUWPBypassHook(h func(hwnd uint64, fn func() bool) bool) { uwpBypassHook = h }

// clickLadder ports click.rs 903-962: Invoke → Toggle → SelectionItem →
// ExpandCollapse, each under the UWP foreground-steal bypass; the first
// rung that returns nil wins and its name is the result. "" = every rung
// failed (the caller falls through to SendInput).
func clickLadder(hwnd uint64, el Element) string {
	for _, r := range []struct {
		name string
		fn   func() error
	}{
		{"invoke", el.Invoke},
		{"toggle", el.Toggle},
		{"selection_item", el.Select},
		{"expand", el.Expand},
	} {
		if uwpBypassHook(hwnd, func() bool { return r.fn() == nil }) {
			return r.name
		}
	}
	return ""
}

// expandElement is the action:"expand" rung: ExpandCollapse.Expand only,
// under the bypass — a semantic request, never a pixel gesture. The
// unavailable / failed distinction is upstream's two error shapes.
func expandElement(hwnd uint64, el Element) error {
	var callErr error
	if uwpBypassHook(hwnd, func() bool { callErr = el.Expand(); return callErr == nil }) {
		return nil
	}
	if callErr != nil && strings.Contains(callErr.Error(), "unavailable") {
		return fmt.Errorf("ExpandCollapsePattern unavailable: %v", callErr)
	}
	return fmt.Errorf("ExpandCollapse.Expand failed: %v", callErr)
}

// focusCachedElementForForeground ports impl_.rs's helper of the same name:
// UIA SetFocus + a CurrentHasKeyboardFocus read-back (≤ 350 ms), a real
// click at the fallback point when SetFocus is rejected (≤ 500 ms
// read-back), and the honest refusal when neither lands. The fg_bypass
// shield is a background-only mechanism and is not applied here (the
// foreground route has already activated the exact HWND).
func focusCachedElementForForeground(b Backend, el Element, hwnd uint64, idx int, clickX, clickY int32, hasClick bool) error {
	if el == nil {
		return &Refusal{Code: "foreground_unavailable", Message: fmt.Sprintf(
			"Windows did not confirm keyboard focus on exact UIA element [%d] in HWND 0x%x; "+
				"no keyboard input was sent", idx, hwnd)}
	}
	setFocusErr := el.SetFocus()
	if setFocusErr == nil && waitForCachedElementKeyboardFocus(el, 350*time.Millisecond) {
		return nil
	}
	if hasClick {
		if err := b.ClickScreen(hwnd, clickX, clickY, "left", 1); err != nil {
			return err
		}
		if waitForCachedElementKeyboardFocus(el, 500*time.Millisecond) {
			return nil
		}
	}
	detail := ""
	if setFocusErr != nil {
		detail = "; UIA SetFocus failed: " + setFocusErr.Error()
	}
	return &Refusal{Code: "foreground_unavailable", Message: fmt.Sprintf(
		"Windows did not confirm keyboard focus on exact UIA element [%d] in HWND 0x%x%s; "+
			"no keyboard input was sent", idx, hwnd, detail)}
}

// waitForCachedElementKeyboardFocus polls the live CurrentHasKeyboardFocus
// property until it flips true or the timeout passes (10 ms steps).
func waitForCachedElementKeyboardFocus(el Element, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if focused, err := el.HasKeyboardFocus(); err == nil && focused {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ── click ────────────────────────────────────────────────────────────────────

func (c *core) click(ctx context.Context, req *mcp.CallToolRequest, in clickIn) (*mcp.CallToolResult, any, error) {
	b := c.backend
	button := strings.ToLower(in.Button)
	if button == "" {
		button = "left"
	}
	if button != "left" && button != "right" && button != "middle" {
		return errorResult(fmt.Errorf(
			"click: unknown button %q — expected one of left, right, middle.", in.Button)), nil, nil
	}
	count := 1
	if in.Count != nil {
		count = *in.Count
	}
	// Upstream's UIA-ladder guard: only a single left/middle element click
	// tries patterns; right / middle / multi-click go straight to SendInput.
	useUIAInvoke := (button == "left" || button == "middle") && count == 1

	t, res := c.resolveActionTarget("click", in.PID, in.WindowID, in.ElementToken, in.UITreeRevision)
	if res != nil {
		return res, nil, nil
	}
	if t.element == nil {
		// Pixel click: screenshot pixel → screen point, no element.
		if in.X == nil || in.Y == nil {
			return errorResult(fmt.Errorf(
				"Provide element_token or (x, y) to address the click target.")), nil, nil
		}
		scale, err := c.store.ScreenshotContext(in.PID, t.hwnd)
		if err != nil {
			return refusalResult(err), nil, nil
		}
		sx, sy := BitmapToScreen(b, t.hwnd, int32(*in.X), int32(*in.Y), scale)
		return c.deliverClick(in.PID, t.hwnd, -1, sx, sy, button, count)
	}
	if res := refuseIfDisabled(t.element, "click"); res != nil {
		return res, nil, nil
	}
	snap := t.snapshot
	cx, cy := t.element.Center()

	// action:"expand" is a semantic request: ExpandCollapse.Expand only,
	// never a pixel gesture.
	if in.Action == "expand" {
		if err := expandElement(t.hwnd, t.element); err != nil {
			return errorResult(err), nil, nil
		}
		return textStructured(fmt.Sprintf(
			"✅ Expanded UIA element [%d] via ExpandCollapsePattern.", t.idx),
			map[string]any{"path": "uia_expand_collapse", "verified": false, "effect": "unverifiable"}), nil, nil
	}

	// A UIA pattern click succeeds without a user-visible effect on an iconic
	// target; refuse before any dispatch.
	if err := MinimizedElementRefusal(b, t.hwnd, t.idx, cx, cy, "clicking"); err != nil {
		return refusalResult(err), nil, nil
	}
	if useUIAInvoke {
		if rung := clickLadder(t.hwnd, t.element); rung != "" {
			text := ""
			switch rung {
			case "invoke":
				text = fmt.Sprintf("✅ Performed UIA Invoke on [%d] (screen (%d,%d)).", t.idx, cx, cy)
			case "toggle":
				text = fmt.Sprintf("✅ Performed UIA Toggle on [%d] (screen (%d,%d)).", t.idx, cx, cy)
			case "selection_item":
				text = fmt.Sprintf("✅ Performed UIA SelectionItem.Select on [%d] (screen (%d,%d)).", t.idx, cx, cy)
			case "expand":
				text = fmt.Sprintf("✅ Performed UIA ExpandCollapse.Expand on [%d] (screen (%d,%d)).", t.idx, cx, cy)
			}
			return textStructured(text,
				map[string]any{"path": "ax", "verified": false, "effect": "unverifiable"}), nil, nil
		}
	}
	// Every rung failed (or the guard was off): resolve the on-screen point
	// (scroll into view first) and deliver a real foreground click.
	sx, sy, err := ResolveOnscreenPointWithScroll(b, t.element, t.hwnd, t.idx, cx, cy, "clicking", snap.ReadWhileMinimized)
	if err != nil {
		return refusalResult(err), nil, nil
	}
	return c.deliverClick(in.PID, t.hwnd, t.idx, sx, sy, button, count)
}

// deliverClick runs the foreground SendInput click with the prevFG capture +
// non-blocking restore around it (the tool layer owns the restore
// on both routes) and renders the result text. deliverMode "pixel" names the
// path upstream's background_element_click_result reports as `pixel`.
func (c *core) deliverClick(pid uint32, hwnd uint64, idx int, sx, sy int32, button string, count int) (*mcp.CallToolResult, any, error) {
	prevFG := c.backend.ForegroundWindow()
	if err := c.backend.ClickScreen(hwnd, sx, sy, button, count); err != nil {
		return fail(err), nil, nil
	}
	c.backend.RestoreForeground(prevFG, uint32(pid))
	if idx < 0 {
		clickWord := "click"
		switch count {
		case 2:
			clickWord = "double-click"
		case 3:
			clickWord = "triple-click"
		}
		return textStructured(fmt.Sprintf(
			"✅ Sent %s via SendInput to pid %d at (%d,%d) (delivery_mode:foreground).",
			clickWord, pid, sx, sy),
			map[string]any{"path": "pixel", "verified": false, "effect": "unverifiable"}), nil, nil
	}
	return textStructured(fmt.Sprintf(
		"✅ Performed SendInput click on [%d] at screen (%d,%d) (delivery_mode:foreground).",
		idx, sx, sy),
		map[string]any{"path": "pixel", "verified": false, "effect": "unverifiable"}), nil, nil
}

// ── type_text ────────────────────────────────────────────────────────────────

func (c *core) typeText(ctx context.Context, req *mcp.CallToolRequest, in typeTextIn) (*mcp.CallToolResult, any, error) {
	b := c.backend
	t, res := c.resolveActionTarget("type_text", in.PID, in.WindowID, in.ElementToken, in.UITreeRevision)
	if res != nil {
		return res, nil, nil
	}
	if res := refuseIfDisabled(t.element, "type_text"); res != nil {
		return res, nil, nil
	}
	// The focus closure is built before the transaction: the element's
	// on-screen point is resolved first (scroll into view), and the click
	// fallback lands at that resolved point.
	focus := func() error { return nil }
	if t.element != nil {
		cx, cy := t.element.Center()
		sx, sy, err := ResolveOnscreenPointWithScroll(b, t.element, t.hwnd, t.idx, cx, cy, "foreground typing", t.snapshot.ReadWhileMinimized)
		if err != nil {
			return refusalResult(err), nil, nil
		}
		focus = func() error {
			return focusCachedElementForForeground(b, t.element, t.hwnd, t.idx, sx, sy, true)
		}
	}
	if err := b.TypeText(t.hwnd, in.Text, focus); err != nil {
		return fail(err), nil, nil
	}
	n := len([]rune(in.Text))
	return textStructured(fmt.Sprintf(
		"✅ Typed %d char(s) on pid %d via SendInput (delivery_mode:foreground).", n, in.PID),
		map[string]any{"path": "key_events", "characters": n, "effect": "unverifiable"}), nil, nil
}

// ── press_key / hotkey ───────────────────────────────────────────────────────

func (c *core) pressKey(ctx context.Context, req *mcp.CallToolRequest, in pressKeyIn) (*mcp.CallToolResult, any, error) {
	return c.sendKey("press_key", in.PID, in.WindowID, in.ElementToken, in.Key, in.Modifiers, in.UITreeRevision,
		func(b Backend, hwnd uint64, key string, mods []string, focus func() error) error {
			return b.PressKey(hwnd, key, mods, focus)
		},
		fmt.Sprintf("✅ Sent %s via SendInput on pid %d (delivery_mode:foreground).", in.Key, in.PID))
}

func (c *core) hotkey(ctx context.Context, req *mcp.CallToolRequest, in hotkeyIn) (*mcp.CallToolResult, any, error) {
	// keys array: every modifier entry (in order) + the last non-modifier is
	// the key. Nothing else may be empty.
	raw := in.Keys
	if len(raw) == 0 {
		return errorResult(fmt.Errorf("keys must be a non-empty array of strings.")), nil, nil
	}
	var mods []string
	var key string
	for i := len(raw) - 1; i >= 0; i-- {
		if !isModifierName(raw[i]) {
			key = raw[i]
			mods = raw[:i]
			break
		}
	}
	if key == "" {
		return errorResult(fmt.Errorf("keys must include at least one non-modifier key.")), nil, nil
	}
	return c.sendKey("hotkey", in.PID, in.WindowID, in.ElementToken, key, mods, in.UITreeRevision,
		func(b Backend, hwnd uint64, key string, mods []string, focus func() error) error {
			return b.PressKey(hwnd, key, mods, focus)
		},
		fmt.Sprintf("✅ Pressed %s on pid %d via SendInput (Win32 target).", strings.Join(raw, "+"), in.PID))
}

// isModifierName is hotkey.rs is_modifier.
func isModifierName(k string) bool {
	switch strings.ToLower(k) {
	case "ctrl", "control", "shift", "alt", "win", "windows", "cmd", "command":
		return true
	}
	return false
}

// sendKey is press_key/hotkey's shared body: the focus closure uses the RAW
// cached center for the click fallback (no onscreen resolution — upstream
// passes element.center untouched), then the foreground-confirmed delivery.
func (c *core) sendKey(tool string, pid uint32, windowID uint64, token, key string, mods []string, revision *uint64,
	deliver func(Backend, uint64, string, []string, func() error) error, text string) (*mcp.CallToolResult, any, error) {
	b := c.backend
	t, res := c.resolveActionTarget(tool, pid, windowID, token, revision)
	if res != nil {
		return res, nil, nil
	}
	if t.element != nil {
		cx, cy := t.element.Center()
		focus := func() error {
			return focusCachedElementForForeground(b, t.element, t.hwnd, t.idx, cx, cy, true)
		}
		if err := deliver(b, t.hwnd, key, mods, focus); err != nil {
			return fail(err), nil, nil
		}
		return textStructured(text, nil), nil, nil
	}
	if err := deliver(b, t.hwnd, key, mods, func() error { return nil }); err != nil {
		return fail(err), nil, nil
	}
	return textStructured(text, nil), nil, nil
}

// ── set_value ────────────────────────────────────────────────────────────────

func (c *core) setValue(ctx context.Context, req *mcp.CallToolRequest, in setValueIn) (*mcp.CallToolResult, any, error) {
	t, res := c.resolveActionTarget("set_value", in.PID, in.WindowID, in.ElementToken, in.UITreeRevision)
	if res != nil {
		return res, nil, nil
	}
	if res := refuseIfDisabled(t.element, "set_value"); res != nil {
		return res, nil, nil
	}
	if t.element == nil {
		return errorResult(fmt.Errorf("set_value requires an admitted element target.")), nil, nil
	}
	route, err := t.element.SetValueRoute(in.Value)
	if err != nil {
		return errorResult(err), nil, nil
	}
	if t.element.IsComboBox() {
		return textStructured(fmt.Sprintf(
			"Set the UIA value of combo box [%d] to '%s'. This combo box is not a native "+
				"Win32 one, and a UIA value write may change the shown text without the app "+
				"treating it as a selection. Check with get_window_state; if the app did not "+
				"react, click the combo box and then the option.", t.idx, in.Value),
			map[string]any{"path": "ax", "verified": false, "effect": "unverifiable"}), nil, nil
	}
	return textStructured(fmt.Sprintf("✅ Set AXValue on [%d] (UIA %s).", t.idx, route), nil), nil, nil
}

// ── scroll ───────────────────────────────────────────────────────────────────

func (c *core) scroll(ctx context.Context, req *mcp.CallToolRequest, in scrollIn) (*mcp.CallToolResult, any, error) {
	b := c.backend
	by := in.By
	if by == "" {
		by = "line"
	}
	amount := 3
	if in.Amount != nil {
		amount = *in.Amount
		if amount < 1 {
			amount = 1
		}
		if amount > 50 {
			amount = 50
		}
	}
	t, res := c.resolveActionTarget("scroll", in.PID, in.WindowID, in.ElementToken, in.UITreeRevision)
	if res != nil {
		return res, nil, nil
	}
	// Element target: the UIA ScrollPattern rung (works while occluded).
	if t.element != nil {
		if err := t.element.Scroll(in.Direction, amount); err == nil {
			return textStructured(fmt.Sprintf(
				"Scrolled %s %d ticks via UIA (delivery_mode:background).", in.Direction, amount),
				map[string]any{"path": "uia", "verified": false, "delivery_mode": "background"}), nil, nil
		}
		// The element's ScrollPattern call failed: fall through to the wheel.
	}
	// Wheel path: direction validation, page = 3 detents, sign per direction.
	var horizontal bool
	var sign int32
	switch in.Direction {
	case "up":
		horizontal, sign = false, 1
	case "down":
		horizontal, sign = false, -1
	case "right":
		horizontal, sign = true, 1
	case "left":
		horizontal, sign = true, -1
	default:
		return errorResult(fmt.Errorf(
			"scroll: unknown direction %q — expected up, down, left, right.", in.Direction)), nil, nil
	}
	per := int32(1)
	if by == "page" {
		per = 3
	}
	ticks := sign * int32(amount) * per
	// A supplied pixel target routes the wheel there (nested web scrollers);
	// otherwise the whole-window centre.
	var cx, cy int32
	if in.X != nil || in.Y != nil {
		if in.X == nil || in.Y == nil {
			return errorResult(fmt.Errorf("scroll requires x and y together.")), nil, nil
		}
		scale, err := c.store.ScreenshotContext(in.PID, t.hwnd)
		if err != nil {
			return refusalResult(err), nil, nil
		}
		cx, cy = BitmapToScreen(b, t.hwnd, int32(*in.X), int32(*in.Y), scale)
	} else {
		wins, err := b.ListWindows(&in.PID)
		if err != nil {
			return errorResult(fmt.Errorf("scroll: could not resolve on-screen bounds for window 0x%x (pid %d) to target the wheel. The window may be minimized or off-screen — call bring_to_front first.", t.hwnd, in.PID)), nil, nil
		}
		found := false
		for _, w := range wins {
			if w.Hwnd == t.hwnd {
				cx, cy = w.X+w.W/2, w.Y+w.H/2
				found = true
				break
			}
		}
		if !found {
			return errorResult(fmt.Errorf("scroll: could not resolve on-screen bounds for window 0x%x (pid %d) to target the wheel. The window may be minimized or off-screen — call bring_to_front first.", t.hwnd, in.PID)), nil, nil
		}
	}
	if err := b.Wheel(cx, cy, ticks, horizontal); err != nil {
		return fail(err), nil, nil
	}
	return textStructured(fmt.Sprintf(
		"✅ Scrolled %s via SendInput wheel (%d tick(s)) at screen (%d,%d) (delivery_mode:foreground).",
		in.Direction, abs32(ticks), cx, cy), nil), nil, nil
}

func abs32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

// ── drag ─────────────────────────────────────────────────────────────────────

const dragDescription = "Press-drag-release gesture from (from_x, from_y) to (to_x, to_y) in " +
	"window-local screenshot pixels. duration_ms (default 500) is the wall-clock budget; steps " +
	"(default 20) interpolates intermediate mouse-move events along the path. The drag is " +
	"delivered as real pointer input via SendInput: the target is activated, and the call is " +
	"refused with foreground_unavailable, sending nothing, when another window still covers the " +
	"start point. After a zoom call, pass from_zoom=true. `modifier` holds keys (ctrl, shift, " +
	"alt, win) from press to release via SendInput, so targets that read live key state during " +
	"their drag handler see a modified drag. A drag that starts on a window caption / title bar " +
	"or resize border moves or resizes the window itself (the OS interactive move/resize loop " +
	"drives it); point at client content when you want in-window effects.\n\n" +
	"COORDINATES: from/to are pixels of the delivered screenshot (top-left origin) — same space " +
	"as the PNG get_window_state returns.\n\n" +
	"INVARIANT: call `get_window_state` once per turn per (pid, window_id) before a pixel drag " +
	"against that window; snapshot ids from older reads are refused as stale."

const dragSchema = `{"type":"object","required":["from_x","from_y","to_x","to_y"],"properties":{
	"pid":{"type":"integer","description":"Target process ID."},
	"window_id":{"type":"integer","description":"HWND of the target window. Omit to use the pid's frontmost window."},
	"from_x":{"type":"number","description":"Drag-start X in window-local screenshot pixels."},
	"from_y":{"type":"number","description":"Drag-start Y in window-local screenshot pixels."},
	"to_x":{"type":"number","description":"Drag-end X in window-local screenshot pixels."},
	"to_y":{"type":"number","description":"Drag-end Y in window-local screenshot pixels."},
	"duration_ms":{"type":"integer","minimum":0,"maximum":10000,"description":"Wall-clock duration of drag path. Default: 500."},
	"steps":{"type":"integer","minimum":1,"maximum":200,"description":"Number of intermediate mouse-move events. Default: 20."},
	"modifier":{"type":"array","items":{"type":"string"},"description":"Modifier keys held from press to release: ctrl, shift, alt, win."},
	"button":{"type":"string","enum":["left","right","middle"],"description":"Mouse button. Default left."},
	"from_zoom":{"type":"boolean","description":"When true, coordinates are in the last zoom image for this pid."},
	"ui_tree_revision":{"type":"integer","description":"Optional freshness guard: the ui_tree_revision returned with your get_window_state read. The call is refused when the tree changed since that read."}
},"additionalProperties":false}`

type dragIn struct {
	PID            uint32   `json:"pid"`
	WindowID       uint64   `json:"window_id"`
	FromX          *float64 `json:"from_x"`
	FromY          *float64 `json:"from_y"`
	ToX            *float64 `json:"to_x"`
	ToY            *float64 `json:"to_y"`
	DurationMS     *int     `json:"duration_ms"`
	Steps          *int     `json:"steps"`
	Modifier       []string `json:"modifier"`
	Button         string   `json:"button"`
	FromZoom       bool     `json:"from_zoom"`
	UITreeRevision *uint64  `json:"ui_tree_revision"`
}

func (c *core) drag(ctx context.Context, req *mcp.CallToolRequest, in dragIn) (*mcp.CallToolResult, any, error) {
	b := c.backend
	// Upstream's window path requires the pid at runtime with this wording.
	if in.PID == 0 {
		return errorResult(fmt.Errorf("Missing required integer field pid.")), nil, nil
	}
	if in.FromX == nil || in.FromY == nil || in.ToX == nil || in.ToY == nil {
		return errorResult(fmt.Errorf(
			"from_x, from_y, to_x, and to_y are all required (window-local pixels).")), nil, nil
	}
	durationMS := 500
	if in.DurationMS != nil {
		durationMS = *in.DurationMS
		if durationMS < 0 {
			durationMS = 0
		}
		if durationMS > 10000 {
			durationMS = 10000
		}
	}
	steps := 20
	if in.Steps != nil {
		steps = *in.Steps
		if steps < 1 {
			steps = 1
		}
		if steps > 200 {
			steps = 200
		}
	}
	button := strings.ToLower(in.Button)
	if button == "" {
		button = "left"
	}

	t, res := c.resolveActionTarget("drag", in.PID, in.WindowID, "", in.UITreeRevision)
	if res != nil {
		return res, nil, nil
	}

	// Same correction as the click tools — bitmap pixels are anchored to the
	// DWM-frame top-left, not the client area top-left. from_zoom maps zoom
	// image pixels back to full-window pixels first (origin + p*scaleInv);
	// otherwise the screenshot's delivered/native ratio scales first. Both
	// end up at bitmap_to_screen: origin + px.
	var fromXf, fromYf, toXf, toYf float64
	if in.FromZoom {
		snap, ok := c.store.SnapshotFor(in.PID, t.hwnd)
		if !ok || snap == nil || snap.Frame == nil || snap.Frame.Zoom == nil {
			return refusalResult(&Refusal{Code: "zoom_context_missing", Message: "The zoom coordinate context is missing or was replaced by a newer snapshot. Call get_window_state and zoom again on the same connection before using from_zoom coordinates."}), nil, nil
		}
		z := snap.Frame.Zoom
		fromXf = z.OriginX + *in.FromX*z.ScaleInv
		fromYf = z.OriginY + *in.FromY*z.ScaleInv
		toXf = z.OriginX + *in.ToX*z.ScaleInv
		toYf = z.OriginY + *in.ToY*z.ScaleInv
		sxFrom, syFrom := BitmapToScreen(b, t.hwnd, int32(fromXf), int32(fromYf), 1)
		sxTo, syTo := BitmapToScreen(b, t.hwnd, int32(toXf), int32(toYf), 1)
		return c.deliverDrag(in.PID, t.hwnd, sxFrom, syFrom, sxTo, syTo, durationMS, steps, button, in.Modifier)
	}
	scale, err := c.store.ScreenshotContext(in.PID, t.hwnd)
	if err != nil {
		return refusalResult(err), nil, nil
	}
	sxFrom, syFrom := BitmapToScreen(b, t.hwnd, int32(*in.FromX), int32(*in.FromY), scale)
	sxTo, syTo := BitmapToScreen(b, t.hwnd, int32(*in.ToX), int32(*in.ToY), scale)
	return c.deliverDrag(in.PID, t.hwnd, sxFrom, syFrom, sxTo, syTo, durationMS, steps, button, in.Modifier)
}

// deliverDrag runs the foreground SendInput drag with the prevFG capture
// around it. Upstream spawns restore_foreground_polling_best_effort
// unconditionally once the dispatch returns — the activation happened
// before the gates, so a refusal leaves the target fronted even harder than
// a success — hence the restore on every path (deliverClick restores only
// on success; the drag's upstream shape is the stricter one).
func (c *core) deliverDrag(pid uint32, hwnd uint64, sxFrom, syFrom, sxTo, syTo int32, durationMS, steps int, button string, modifiers []string) (*mcp.CallToolResult, any, error) {
	prevFG := c.backend.ForegroundWindow()
	err := c.backend.DragScreen(hwnd, sxFrom, syFrom, sxTo, syTo, durationMS, steps, button, modifiers)
	c.backend.RestoreForeground(prevFG, pid)
	if err != nil {
		// Upstream attaches the structured foreground_unavailable code to the
		// bare text when the dispatch refused with it; the refusal envelope is
		// this engine's coded shape.
		msg := err.Error()
		if strings.HasPrefix(msg, "foreground_unavailable:") ||
			strings.HasPrefix(msg, "drag start not reachable at") {
			return refusalResult(&Refusal{Code: "foreground_unavailable", Message: msg}), nil, nil
		}
		return fail(err), nil, nil
	}
	buttonSuffix := ""
	if button != "left" {
		buttonSuffix = fmt.Sprintf(" (%s button)", button)
	}
	return textStructured(fmt.Sprintf(
		"✅ Sent drag%s via SendInput on pid %d from screen (%d,%d) → (%d,%d) in %dms / %d steps (delivery_mode:foreground).",
		buttonSuffix, pid, sxFrom, syFrom, sxTo, syTo, durationMS, steps),
		map[string]any{"path": "pixel", "verified": false, "effect": "unverifiable"}), nil, nil
}
