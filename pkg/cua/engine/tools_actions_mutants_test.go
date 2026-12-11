package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// tools_actions_mutants_test.go pins the action tools' admission gates,
// delivery fallbacks and refusal shapes over the same fixtures as
// tools_actions_test.go, with a decoupled element fake (focus truth is
// scriptable independently of SetFocus's outcome) for the focus-protocol
// branches.

// mElement is an Element fake whose focus protocol is decoupled: SetFocus's
// error, the focus read-back value and the read-back error are independent,
// matching a real UIA element where the write and the property read can
// disagree.
type mElement struct {
	center [2]int32
	calls  []string

	invokeErr, toggleErr, selectErr, expandErr error

	disabled bool

	setFocusErr    error
	setFocusCalled bool
	focusVal       func() bool
	focusErr       error

	offscreen    bool
	scrollIntoOK bool
	scrollIntoX  int32
	scrollIntoY  int32
	scrollErr    error

	isCombo    bool
	valueRoute string
	valueErr   error
}

func (e *mElement) Center() (int32, int32) { return e.center[0], e.center[1] }
func (e *mElement) Rect() (int32, int32, int32, int32, bool) {
	return 0, 0, 100, 100, true
}
func (e *mElement) IsEnabled() (bool, error) { return !e.disabled, nil }
func (e *mElement) HasKeyboardFocus() (bool, error) {
	if e.focusErr != nil {
		return false, e.focusErr
	}
	if e.focusVal != nil {
		return e.focusVal(), nil
	}
	return e.setFocusCalled && e.setFocusErr == nil, nil
}
func (e *mElement) IsOffscreen() (bool, error) { return e.offscreen, nil }
func (e *mElement) SetFocus() error {
	e.calls = append(e.calls, "SetFocus")
	e.setFocusCalled = true
	return e.setFocusErr
}
func (e *mElement) Invoke() error {
	e.calls = append(e.calls, "invoke")
	return e.invokeErr
}
func (e *mElement) Toggle() error {
	e.calls = append(e.calls, "toggle")
	return e.toggleErr
}
func (e *mElement) Select() error {
	e.calls = append(e.calls, "select")
	return e.selectErr
}
func (e *mElement) Expand() error {
	e.calls = append(e.calls, "expand")
	return e.expandErr
}
func (e *mElement) IsComboBox() bool { return e.isCombo }
func (e *mElement) SetValueRoute(v string) (string, error) {
	e.calls = append(e.calls, "setValue:"+v)
	if e.valueErr != nil {
		return "", e.valueErr
	}
	return e.valueRoute, nil
}
func (e *mElement) ScrollIntoView() (int32, int32, bool) {
	e.calls = append(e.calls, "ScrollIntoView")
	return e.scrollIntoX, e.scrollIntoY, e.scrollIntoOK
}
func (e *mElement) Scroll(direction string, amount int) error {
	e.calls = append(e.calls, fmt.Sprintf("scroll:%s:%d", direction, amount))
	return e.scrollErr
}
func (e *mElement) HasPattern(Pattern) bool { return false }
func (e *mElement) Release()                {}

// publishElementAt mints a one-row snapshot for pid 7 at an arbitrary hwnd.
func publishElementAt(t *testing.T, c *core, el Element, hwnd uint64) string {
	t.Helper()
	tree := &Tree{Complete: true, Nodes: []Node{{
		Index: 0, ControlType: "Button", Name: "OK", Element: el,
		Enabled: boolPtr(true), CenterX: 150, CenterY: 250,
		Rect: [4]int32{100, 200, 200, 300}, HasRect: true,
	}}}
	id, _ := c.store.Publish(7, hwnd, tree, 1, 100, 100, 100, 100)
	return TokenFor(id, 0)
}

// refuseMessage extracts the refusal envelope's message text.
func refuseMessage(t *testing.T, res *mcp.CallToolResult, code string) string {
	t.Helper()
	structured := wantRefusal(t, res, code)
	return structured["refusal"].(map[string]any)["message"].(string)
}

// ── resolveActionTarget admission ────────────────────────────────────────────

// A token names its snapshot's window even when no window_id was passed: the
// ownership probe runs against THAT window, so a token minted for a window
// that no longer exists refuses instead of silently falling back to the
// pid's first window.
func TestClick_TokenWindowOwnershipRefusal(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	el := &mElement{center: [2]int32{150, 250}}
	token := publishElementAt(t, c, el, 77)
	res := callAction(t, c.click, clickIn{PID: 7, ElementToken: token})
	if got := wantError(t, res); got != "window_id 77 is closed, stale, or invalid." {
		t.Fatalf("text = %q", got)
	}
	structured := resultStructured(t, res)
	if structured["code"] != "window_target_not_found" {
		t.Fatalf("code = %v", structured["code"])
	}
	if len(el.calls) != 0 || len(b.clicks) != 0 {
		t.Fatalf("dispatched on a dead token window: %v %v", el.calls, b.clicks)
	}
}

// type_text on a window target without an element skips the focus closure
// entirely (the disabled guard must pass the nil element through, not crash
// on it).
func TestTypeText_NoTokenSkipsElementFocus(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	res := callAction(t, c.typeText, typeTextIn{PID: 7, WindowID: 9, Text: "ab"})
	if res.IsError {
		t.Fatalf("window-only type_text refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Typed 2 char(s) on pid 7 via SendInput (delivery_mode:foreground)." {
		t.Fatalf("text = %q", got)
	}
	if b.typedText != "ab" || len(b.keys) != 0 {
		t.Fatalf("typed = %q keys = %v", b.typedText, b.keys)
	}
	if len(b.clicks) != 0 {
		t.Fatalf("clicks = %v, want none without an element", b.clicks)
	}
}

// ── the UWP-bypass hook registration ─────────────────────────────────────────

// SetUWPBypassHook must replace the default pass-through: a hook that
// reports every rung failed pushes the click to SendInput and makes expand
// report the Expand failure shape (with a nil call error, since the hook
// never ran the pattern to completion).
func TestUWPBypassHook_Registered(t *testing.T) {
	old := uwpBypassHook
	SetUWPBypassHook(func(hwnd uint64, fn func() bool) bool { _ = fn(); return false })
	t.Cleanup(func() { SetUWPBypassHook(old) })

	b := actionBackendForTest()
	c := newCoreForTest(b)
	el := &mElement{center: [2]int32{150, 250}}
	token := publishElement(t, c, el)
	res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token})
	if res.IsError {
		t.Fatalf("click refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Performed SendInput click on [0] at screen (150,250) (delivery_mode:foreground)." {
		t.Fatalf("text = %q", got)
	}
	if len(b.clicks) != 1 {
		t.Fatalf("clicks = %v, want the SendInput fallback", b.clicks)
	}
	// Every rung was attempted under the bypass before falling back.
	if len(el.calls) != 4 || el.calls[0] != "invoke" || el.calls[3] != "expand" {
		t.Fatalf("rung calls = %v", el.calls)
	}

	res2 := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token, Action: "expand"})
	if !res2.IsError || resultText(res2) != "ExpandCollapse.Expand failed: <nil>" {
		t.Fatalf("expand under a failing hook: isError=%v text=%q", res2.IsError, resultText(res2))
	}
}

// ── click: ladder rungs and the pattern guard ────────────────────────────────

func TestClick_LadderRungTexts(t *testing.T) {
	nope := errors.New("no")
	rows := []struct {
		name string
		el   *mElement
		want string
	}{
		{"invoke", &mElement{center: [2]int32{150, 250}},
			"✅ Performed UIA Invoke on [0] (screen (150,250))."},
		{"toggle", &mElement{center: [2]int32{150, 250}, invokeErr: nope},
			"✅ Performed UIA Toggle on [0] (screen (150,250))."},
		{"selection_item", &mElement{center: [2]int32{150, 250}, invokeErr: nope, toggleErr: nope},
			"✅ Performed UIA SelectionItem.Select on [0] (screen (150,250))."},
		{"expand", &mElement{center: [2]int32{150, 250}, invokeErr: nope, toggleErr: nope, selectErr: nope},
			"✅ Performed UIA ExpandCollapse.Expand on [0] (screen (150,250))."},
	}
	for _, r := range rows {
		b := actionBackendForTest()
		c := newCoreForTest(b)
		token := publishElement(t, c, r.el)
		res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token})
		if res.IsError {
			t.Fatalf("%s rung refused: %s", r.name, resultText(res))
		}
		if got := resultText(res); got != r.want {
			t.Fatalf("%s rung text = %q, want %q", r.name, got, r.want)
		}
		structured := res.StructuredContent.(map[string]any)
		if structured["path"] != "ax" || structured["verified"] != false || structured["effect"] != "unverifiable" {
			t.Fatalf("%s rung structured = %v", r.name, structured)
		}
		if len(b.clicks) != 0 {
			t.Fatalf("%s rung dispatched SendInput: %v", r.name, b.clicks)
		}
	}
}

// The ladder runs for a single click of either ladder-eligible button and
// stays off for right; each ineligible shape goes straight to SendInput.
func TestClick_PatternGuardButtons(t *testing.T) {
	rows := []struct {
		button   string
		count    int
		wantText string
		wantRuns bool
	}{
		{"left", 1, "✅ Performed UIA Invoke on [0] (screen (150,250)).", true},
		{"middle", 1, "✅ Performed UIA Invoke on [0] (screen (150,250)).", true},
		{"right", 1, "✅ Performed SendInput click on [0] at screen (150,250) (delivery_mode:foreground).", false},
		{"left", 3, "✅ Performed SendInput click on [0] at screen (150,250) (delivery_mode:foreground).", false},
	}
	for _, r := range rows {
		b := actionBackendForTest()
		c := newCoreForTest(b)
		el := &mElement{center: [2]int32{150, 250}}
		token := publishElement(t, c, el)
		res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token, Button: r.button, Count: intPtr(r.count)})
		if res.IsError {
			t.Fatalf("click(%s,%d) refused: %s", r.button, r.count, resultText(res))
		}
		if got := resultText(res); got != r.wantText {
			t.Fatalf("click(%s,%d) text = %q, want %q", r.button, r.count, got, r.wantText)
		}
		if r.wantRuns != (len(el.calls) == 1) {
			t.Fatalf("click(%s,%d) rung calls = %v, runs=%v", r.button, r.count, el.calls, r.wantRuns)
		}
	}
}

// A disabled element refuses the click before any pattern or dispatch.
func TestClick_DisabledElementRefused(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	token := publishElement(t, c, &mElement{center: [2]int32{150, 250}, disabled: true})
	res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token})
	msg := refuseMessage(t, res, "element_disabled")
	if !strings.Contains(msg, "refusing click") {
		t.Fatalf("message = %q", msg)
	}
	if len(b.clicks) != 0 || len(b.calls) != 0 {
		t.Fatalf("dispatched on a disabled element: %v %v", b.clicks, b.calls)
	}
}

// Half a coordinate pair is no coordinate pair: x alone and y alone both
// refuse before any screenshot context is consulted.
func TestClick_HalfCoordinatePairRefused(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	for _, in := range []clickIn{
		{PID: 7, WindowID: 9, X: pf(50)},
		{PID: 7, WindowID: 9, Y: pf(50)},
	} {
		res := callAction(t, c.click, in)
		if got := wantError(t, res); got != "Provide element_token or (x, y) to address the click target." {
			t.Fatalf("text = %q", got)
		}
	}
	if len(b.clicks) != 0 || len(b.calls) != 0 {
		t.Fatalf("dispatched on a half pair: %v %v", b.clicks, b.calls)
	}
}

// A pixel click with no screenshot context refuses before dispatch.
func TestClick_PixelScreenshotContextMissing(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, X: pf(50), Y: pf(50)})
	refuseMessage(t, res, "screenshot_context_missing")
	if len(b.clicks) != 0 {
		t.Fatalf("clicks = %v", b.clicks)
	}
}

// Triple-click wording rides the pixel path's count switch.
func TestClick_PixelTripleClick(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	publishElement(t, c, &mElement{})
	res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, X: pf(50), Y: pf(50), Count: intPtr(3)})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Sent triple-click via SendInput to pid 7 at (150,250) (delivery_mode:foreground)." {
		t.Fatalf("text = %q", got)
	}
	if len(b.clicks) != 1 || b.clicks[0] != "ClickScreen(0x9,150,250,left,3)" {
		t.Fatalf("clicks = %v", b.clicks)
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["path"] != "pixel" || structured["verified"] != false || structured["effect"] != "unverifiable" {
		t.Fatalf("structured = %v", structured)
	}
}

// The SendInput rung's result carries the full structured triple on the
// element path too.
func TestClick_ElementSendInputRungStructured(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	nope := errors.New("no")
	el := &mElement{center: [2]int32{150, 250},
		invokeErr: nope, toggleErr: nope, selectErr: nope, expandErr: nope}
	token := publishElement(t, c, el)
	res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["path"] != "pixel" || structured["verified"] != false || structured["effect"] != "unverifiable" {
		t.Fatalf("structured = %v", structured)
	}
}

// A SendInput failure is a plain error and skips the foreground restore
// (the tool layer restores only on a successful click).
func TestClick_SendInputErrorSkipsRestore(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	nope := errors.New("no")
	el := &mElement{center: [2]int32{150, 250},
		invokeErr: nope, toggleErr: nope, selectErr: nope, expandErr: nope}
	token := publishElement(t, c, el)
	b.clickErr = errors.New("SendInput failed")
	res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token})
	if got := wantError(t, res); got != "SendInput failed" {
		t.Fatalf("text = %q", got)
	}
	for _, call := range b.calls {
		if strings.HasPrefix(call, "RestoreForeground") {
			t.Fatalf("restored after a failed click: %v", b.calls)
		}
	}
}

// The SendInput rung refuses when the element's center cannot be made
// visible (off-screen and ScrollIntoView failed).
func TestClick_OnscreenResolutionRefused(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	nope := errors.New("no")
	el := &mElement{center: [2]int32{150, 250}, offscreen: true,
		invokeErr: nope, toggleErr: nope, selectErr: nope, expandErr: nope}
	token := publishElement(t, c, el)
	res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token})
	msg := refuseMessage(t, res, "element_not_visible")
	if !strings.Contains(msg, "Element [0] resolves to (150,250)") {
		t.Fatalf("message = %q", msg)
	}
	if len(b.clicks) != 0 {
		t.Fatalf("clicks = %v", b.clicks)
	}
}

// ── type_text ────────────────────────────────────────────────────────────────

func TestTypeText_RevisionRefusal(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	token := publishElement(t, c, &mElement{center: [2]int32{150, 250}})
	stale := uint64(5)
	res := callAction(t, c.typeText, typeTextIn{PID: 7, WindowID: 9, ElementToken: token, Text: "x", UITreeRevision: &stale})
	structured := wantRefusal(t, res, "stale_revision")
	if structured["refusal"].(map[string]any)["reason"] != "no_revision" {
		t.Fatalf("reason = %v", structured["refusal"])
	}
	if b.typedText != "" {
		t.Fatalf("typed = %q on a refused call", b.typedText)
	}
}

func TestTypeText_FocusProtocol(t *testing.T) {
	t.Run("confirmed focus sends without the click fallback", func(t *testing.T) {
		b := actionBackendForTest()
		c := newCoreForTest(b)
		el := &mElement{center: [2]int32{150, 250}}
		token := publishElement(t, c, el)
		res := callAction(t, c.typeText, typeTextIn{PID: 7, WindowID: 9, ElementToken: token, Text: "hi"})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		if got := resultText(res); got != "✅ Typed 2 char(s) on pid 7 via SendInput (delivery_mode:foreground)." {
			t.Fatalf("text = %q", got)
		}
		structured := res.StructuredContent.(map[string]any)
		if structured["path"] != "key_events" || structured["characters"] != 2 || structured["effect"] != "unverifiable" {
			t.Fatalf("structured = %v", structured)
		}
		if len(el.calls) != 1 || el.calls[0] != "SetFocus" {
			t.Fatalf("calls = %v", el.calls)
		}
		// The click fallback is only for a rejected focus: none here.
		if len(b.clicks) != 0 {
			t.Fatalf("clicked despite confirmed focus: %v", b.clicks)
		}
	})

	// REAL-TIME: the focus read-back never lands, so both waits run to their
	// deadlines before the honest refusal.
	t.Run("unconfirmed focus clicks then refuses", func(t *testing.T) {
		b := actionBackendForTest()
		c := newCoreForTest(b)
		el := &mElement{center: [2]int32{150, 250}, focusVal: func() bool { return false }}
		token := publishElement(t, c, el)
		res := callAction(t, c.typeText, typeTextIn{PID: 7, WindowID: 9, ElementToken: token, Text: "hi"})
		msg := refuseMessage(t, res, "foreground_unavailable")
		want := "Windows did not confirm keyboard focus on exact UIA element [0] in HWND 0x9; no keyboard input was sent"
		if msg != want {
			t.Fatalf("message = %q, want %q", msg, want)
		}
		if len(b.clicks) != 1 || b.clicks[0] != "ClickScreen(0x9,150,250,left,1)" {
			t.Fatalf("clicks = %v", b.clicks)
		}
		if b.typedText != "" {
			t.Fatalf("typed = %q on a refused call", b.typedText)
		}
	})

	// REAL-TIME: focus lands only once the fallback click has been delivered.
	t.Run("focus lands on the click fallback", func(t *testing.T) {
		b := actionBackendForTest()
		c := newCoreForTest(b)
		el := &mElement{center: [2]int32{150, 250}, focusVal: func() bool { return b.clickCount() >= 1 }}
		token := publishElement(t, c, el)
		res := callAction(t, c.typeText, typeTextIn{PID: 7, WindowID: 9, ElementToken: token, Text: "hi"})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		if got := resultText(res); got != "✅ Typed 2 char(s) on pid 7 via SendInput (delivery_mode:foreground)." {
			t.Fatalf("text = %q", got)
		}
		if len(b.clicks) != 1 {
			t.Fatalf("clicks = %v, want exactly the fallback click", b.clicks)
		}
	})

	// REAL-TIME: a SetFocus rejection is reported in the refusal detail.
	t.Run("rejected SetFocus is reported", func(t *testing.T) {
		b := actionBackendForTest()
		c := newCoreForTest(b)
		el := &mElement{center: [2]int32{150, 250}, setFocusErr: errors.New("SetFocus rejected"),
			focusVal: func() bool { return false }}
		token := publishElement(t, c, el)
		res := callAction(t, c.typeText, typeTextIn{PID: 7, WindowID: 9, ElementToken: token, Text: "hi"})
		msg := refuseMessage(t, res, "foreground_unavailable")
		want := "Windows did not confirm keyboard focus on exact UIA element [0] in HWND 0x9; " +
			"UIA SetFocus failed: SetFocus rejected; no keyboard input was sent"
		if msg != want {
			t.Fatalf("message = %q, want %q", msg, want)
		}
		if len(b.clicks) != 1 {
			t.Fatalf("clicks = %v, want the fallback click", b.clicks)
		}
	})

	// REAL-TIME: SetFocus erroring does not by itself reject the closure —
	// the confirmed focus read-back still ends it, but only after the click
	// fallback (the guard demands both).
	t.Run("SetFocus error with confirmed focus still clicks first", func(t *testing.T) {
		b := actionBackendForTest()
		c := newCoreForTest(b)
		el := &mElement{center: [2]int32{150, 250}, setFocusErr: errors.New("SetFocus rejected"),
			focusVal: func() bool { return true }}
		token := publishElement(t, c, el)
		res := callAction(t, c.typeText, typeTextIn{PID: 7, WindowID: 9, ElementToken: token, Text: "hi"})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		if len(b.clicks) != 1 {
			t.Fatalf("clicks = %v, want the guard's fallback click", b.clicks)
		}
	})

	// REAL-TIME: an unreadable focus property never counts as focus.
	t.Run("unreadable focus property refuses after the fallback", func(t *testing.T) {
		b := actionBackendForTest()
		c := newCoreForTest(b)
		el := &mElement{center: [2]int32{150, 250}, focusErr: errors.New("property gone")}
		token := publishElement(t, c, el)
		res := callAction(t, c.typeText, typeTextIn{PID: 7, WindowID: 9, ElementToken: token, Text: "hi"})
		msg := refuseMessage(t, res, "foreground_unavailable")
		if !strings.Contains(msg, "no keyboard input was sent") || strings.Contains(msg, "SetFocus failed") {
			t.Fatalf("message = %q", msg)
		}
		if len(b.clicks) != 1 {
			t.Fatalf("clicks = %v, want the fallback click", b.clicks)
		}
	})

	// A failing fallback click surfaces as the tool error, verbatim.
	t.Run("failing fallback click is the tool error", func(t *testing.T) {
		b := actionBackendForTest()
		c := newCoreForTest(b)
		el := &mElement{center: [2]int32{150, 250}, setFocusErr: errors.New("SetFocus rejected"),
			focusVal: func() bool { return false }}
		token := publishElement(t, c, el)
		b.clickErr = errors.New("click dispatch failed")
		res := callAction(t, c.typeText, typeTextIn{PID: 7, WindowID: 9, ElementToken: token, Text: "hi"})
		if got := wantError(t, res); got != "click dispatch failed" {
			t.Fatalf("text = %q", got)
		}
		if b.typedText != "" {
			t.Fatalf("typed = %q on a failed focus", b.typedText)
		}
	})
}

// An element that cannot be made visible refuses type_text before the
// transaction.
func TestTypeText_OnscreenResolutionRefused(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	el := &mElement{center: [2]int32{150, 250}, offscreen: true}
	token := publishElement(t, c, el)
	res := callAction(t, c.typeText, typeTextIn{PID: 7, WindowID: 9, ElementToken: token, Text: "hi"})
	msg := refuseMessage(t, res, "element_not_visible")
	if !strings.Contains(msg, "tried UIA ScrollIntoView") {
		t.Fatalf("message = %q", msg)
	}
	if b.typedText != "" || len(b.clicks) != 0 {
		t.Fatalf("dispatched on an invisible element: %q %v", b.typedText, b.clicks)
	}
}

// ── press_key / hotkey ───────────────────────────────────────────────────────

func TestPressKey_RevisionRefusal(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	stale := uint64(5)
	res := callAction(t, c.pressKey, pressKeyIn{PID: 7, WindowID: 9, Key: "end", UITreeRevision: &stale})
	wantRefusal(t, res, "stale_revision")
	if len(b.keys) != 0 {
		t.Fatalf("keys = %v on a refused call", b.keys)
	}
}

// An element-carrying press_key focuses the element through the same
// closure (SetFocus, click fallback) before the key is delivered.
func TestPressKey_ElementFocusClosure(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	el := &mElement{center: [2]int32{150, 250}}
	token := publishElement(t, c, el)
	res := callAction(t, c.pressKey, pressKeyIn{PID: 7, WindowID: 9, ElementToken: token, Key: "end"})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Sent end via SendInput on pid 7 (delivery_mode:foreground)." {
		t.Fatalf("text = %q", got)
	}
	if len(el.calls) != 1 || el.calls[0] != "SetFocus" {
		t.Fatalf("element calls = %v, want SetFocus", el.calls)
	}
	if len(b.keys) != 1 || b.keys[0] != "end" || len(b.keyMods) != 0 {
		t.Fatalf("keys = %v mods = %v", b.keys, b.keyMods)
	}
}

// REAL-TIME: with the focus gated on the fallback click, press_key clicks
// once and then delivers.
func TestPressKey_FocusLandsViaClickFallback(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	el := &mElement{center: [2]int32{150, 250}, focusVal: func() bool { return b.clickCount() >= 1 }}
	token := publishElement(t, c, el)
	res := callAction(t, c.pressKey, pressKeyIn{PID: 7, WindowID: 9, ElementToken: token, Key: "end"})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	if len(b.clicks) != 1 {
		t.Fatalf("clicks = %v, want exactly the fallback click", b.clicks)
	}
	if len(b.keys) != 1 || b.keys[0] != "end" {
		t.Fatalf("keys = %v", b.keys)
	}
}

func TestPressKey_BackendErrorPropagates(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	b.keyErr = errors.New("key dispatch failed")
	res := callAction(t, c.pressKey, pressKeyIn{PID: 7, WindowID: 9, Key: "end"})
	if got := wantError(t, res); got != "key dispatch failed" {
		t.Fatalf("text = %q", got)
	}

	// The same propagation on the element route, where the focus closure has
	// already run before the delivery fails.
	b2 := actionBackendForTest()
	c2 := newCoreForTest(b2)
	el := &mElement{center: [2]int32{150, 250}}
	token := publishElement(t, c2, el)
	b2.keyErr = errors.New("key dispatch failed")
	res2 := callAction(t, c2.pressKey, pressKeyIn{PID: 7, WindowID: 9, ElementToken: token, Key: "end"})
	if got := wantError(t, res2); got != "key dispatch failed" {
		t.Fatalf("element-route text = %q", got)
	}
	if len(el.calls) != 1 || el.calls[0] != "SetFocus" {
		t.Fatalf("element calls = %v, want the focus attempt", el.calls)
	}
}

func TestHotkey_EmptyAndSingleKeyChords(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	res := callAction(t, c.hotkey, hotkeyIn{PID: 7, WindowID: 9, Keys: []string{}})
	if got := wantError(t, res); got != "keys must be a non-empty array of strings." {
		t.Fatalf("empty = %q", got)
	}
	if len(b.keys) != 0 {
		t.Fatalf("keys = %v", b.keys)
	}

	res2 := callAction(t, c.hotkey, hotkeyIn{PID: 7, WindowID: 9, Keys: []string{"t"}})
	if res2.IsError {
		t.Fatalf("single-key chord refused: %s", resultText(res2))
	}
	if got := resultText(res2); got != "✅ Pressed t on pid 7 via SendInput (Win32 target)." {
		t.Fatalf("single-key text = %q", got)
	}
	if len(b.keys) != 1 || b.keys[0] != "t" || len(b.keyMods) != 0 {
		t.Fatalf("single-key delivery = %v %v", b.keys, b.keyMods)
	}
}

// The chord's LAST non-modifier is the triggering key; scanning continues
// past it only by accident, so the first non-modifier from the right must
// win.
func TestHotkey_LastNonModifierWins(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	res := callAction(t, c.hotkey, hotkeyIn{PID: 7, WindowID: 9, Keys: []string{"ctrl", "t", "x"}})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Pressed ctrl+t+x on pid 7 via SendInput (Win32 target)." {
		t.Fatalf("text = %q", got)
	}
	if len(b.keys) != 1 || b.keys[0] != "x" {
		t.Fatalf("keys = %v, want x", b.keys)
	}
	if len(b.keyMods) != 2 || b.keyMods[0] != "ctrl" || b.keyMods[1] != "t" {
		t.Fatalf("mods = %v", b.keyMods)
	}
}

// ── set_value ────────────────────────────────────────────────────────────────

func TestSetValue_Refusals(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	token := publishElement(t, c, &mElement{valueRoute: "ValuePattern"})

	stale := uint64(5)
	res := callAction(t, c.setValue, setValueIn{PID: 7, WindowID: 9, ElementToken: token, Value: "x", UITreeRevision: &stale})
	wantRefusal(t, res, "stale_revision")
	if len(b.calls) != 0 {
		t.Fatalf("route ran on a refused call: %v", b.calls)
	}

	res2 := callAction(t, c.setValue, setValueIn{PID: 7, WindowID: 9, Value: "x"})
	if got := wantError(t, res2); got != "set_value requires an admitted element target." {
		t.Fatalf("no-token = %q", got)
	}

	b2 := actionBackendForTest()
	c2 := newCoreForTest(b2)
	el2 := &mElement{valueRoute: "ValuePattern", disabled: true}
	token2 := publishElement(t, c2, el2)
	res3 := callAction(t, c2.setValue, setValueIn{PID: 7, WindowID: 9, ElementToken: token2, Value: "x"})
	msg := refuseMessage(t, res3, "element_disabled")
	if !strings.Contains(msg, "refusing set_value") {
		t.Fatalf("message = %q", msg)
	}
	if len(el2.calls) != 0 {
		t.Fatalf("route ran on a disabled element: %v", el2.calls)
	}
}

func TestSetValue_ComboBoxStructured(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	el := &mElement{valueRoute: "ValuePattern", isCombo: true}
	token := publishElement(t, c, el)
	res := callAction(t, c.setValue, setValueIn{PID: 7, WindowID: 9, ElementToken: token, Value: "x"})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	if got := resultText(res); got != "Set the UIA value of combo box [0] to 'x'. This combo box is not a native "+
		"Win32 one, and a UIA value write may change the shown text without the app treating it as a selection. "+
		"Check with get_window_state; if the app did not react, click the combo box and then the option." {
		t.Fatalf("combo text = %q", got)
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["path"] != "ax" || structured["verified"] != false || structured["effect"] != "unverifiable" {
		t.Fatalf("structured = %v", structured)
	}
}

// ── scroll ───────────────────────────────────────────────────────────────────

// The amount clamp is [1, 50] inclusive on both ends.
func TestScroll_AmountClampBoundaries(t *testing.T) {
	rows := []struct{ in, want int }{
		{0, 1}, {1, 1}, {2, 2}, {50, 50}, {51, 50}, {200, 50},
	}
	for _, r := range rows {
		b := actionBackendForTest()
		c := newCoreForTest(b)
		el := &mElement{}
		token := publishElement(t, c, el)
		res := callAction(t, c.scroll, scrollIn{PID: 7, WindowID: 9, ElementToken: token, Direction: "down", Amount: intPtr(r.in)})
		if res.IsError {
			t.Fatalf("amount %d refused: %s", r.in, resultText(res))
		}
		if got := resultText(res); got != fmt.Sprintf("Scrolled down %d ticks via UIA (delivery_mode:background).", r.want) {
			t.Fatalf("amount %d text = %q, want %d ticks", r.in, got, r.want)
		}
		if len(el.calls) != 1 || el.calls[0] != fmt.Sprintf("scroll:down:%d", r.want) {
			t.Fatalf("amount %d delivered = %v, want %d", r.in, el.calls, r.want)
		}
	}
}

// Every wheel direction maps to its axis and sign.
func TestScroll_WheelAxisAndSign(t *testing.T) {
	rows := []struct {
		name      string
		direction string
		amount    int
		x, y      *float64
		wantWheel string
		wantText  string
	}{
		{"up", "up", 3, nil, nil, "Wheel(500,500,3,false)",
			"✅ Scrolled up via SendInput wheel (3 tick(s)) at screen (500,500) (delivery_mode:foreground)."},
		{"down", "down", 3, nil, nil, "Wheel(500,500,-3,false)",
			"✅ Scrolled down via SendInput wheel (3 tick(s)) at screen (500,500) (delivery_mode:foreground)."},
		{"down-single", "down", 1, nil, nil, "Wheel(500,500,-1,false)",
			"✅ Scrolled down via SendInput wheel (1 tick(s)) at screen (500,500) (delivery_mode:foreground)."},
		{"left-xy", "left", 2, pf(50), pf(50), "Wheel(150,250,-2,true)",
			"✅ Scrolled left via SendInput wheel (2 tick(s)) at screen (150,250) (delivery_mode:foreground)."},
		{"right-xy", "right", 2, pf(50), pf(50), "Wheel(150,250,2,true)",
			"✅ Scrolled right via SendInput wheel (2 tick(s)) at screen (150,250) (delivery_mode:foreground)."},
	}
	for _, r := range rows {
		b := actionBackendForTest()
		c := newCoreForTest(b)
		el := &mElement{scrollErr: errors.New("no scroll pattern")}
		token := publishElement(t, c, el)
		res := callAction(t, c.scroll, scrollIn{PID: 7, WindowID: 9, ElementToken: token,
			Direction: r.direction, Amount: intPtr(r.amount), X: r.x, Y: r.y})
		if res.IsError {
			t.Fatalf("%s refused: %s", r.name, resultText(res))
		}
		if got := resultText(res); got != r.wantText {
			t.Fatalf("%s text = %q, want %q", r.name, got, r.wantText)
		}
		if len(b.wheels) != 1 || b.wheels[0] != r.wantWheel {
			t.Fatalf("%s wheels = %v, want %s", r.name, b.wheels, r.wantWheel)
		}
	}
}

func TestScroll_HalfCoordinatePairRefused(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	publishElement(t, c, &mElement{})
	for _, in := range []scrollIn{
		{PID: 7, WindowID: 9, Direction: "down", X: pf(5)},
		{PID: 7, WindowID: 9, Direction: "down", Y: pf(5)},
	} {
		res := callAction(t, c.scroll, in)
		if got := wantError(t, res); got != "scroll requires x and y together." {
			t.Fatalf("text = %q", got)
		}
	}
	if len(b.wheels) != 0 {
		t.Fatalf("wheels = %v on a half pair", b.wheels)
	}
}

func TestScroll_ScreenshotContextMissingXY(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	res := callAction(t, c.scroll, scrollIn{PID: 7, WindowID: 9, Direction: "down", X: pf(5), Y: pf(5)})
	refuseMessage(t, res, "screenshot_context_missing")
	if len(b.wheels) != 0 {
		t.Fatalf("wheels = %v", b.wheels)
	}
}

func TestScroll_RevisionRefusal(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	publishElement(t, c, &mElement{})
	stale := uint64(5)
	res := callAction(t, c.scroll, scrollIn{PID: 7, WindowID: 9, Direction: "down", UITreeRevision: &stale})
	wantRefusal(t, res, "stale_revision")
	if len(b.wheels) != 0 {
		t.Fatalf("wheels = %v on a refused call", b.wheels)
	}
}

func TestScroll_WheelErrorPropagates(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	el := &mElement{scrollErr: errors.New("no scroll pattern")}
	token := publishElement(t, c, el)
	b.wheelErr = errors.New("wheel dispatch failed")
	res := callAction(t, c.scroll, scrollIn{PID: 7, WindowID: 9, ElementToken: token, Direction: "down"})
	if got := wantError(t, res); got != "wheel dispatch failed" {
		t.Fatalf("text = %q", got)
	}
	if len(b.wheels) != 1 {
		t.Fatalf("wheels = %v", b.wheels)
	}
}

// scrollMissBackend hides a window from the enumeration while the ownership
// probe still knows it: the wheel's bounds lookup cannot resolve it.
type scrollMissBackend struct {
	*actionBackend
}

func (b *scrollMissBackend) ListWindows(pid *uint32) ([]Window, error) {
	return []Window{{Hwnd: 9, PID: 7, Title: "only", X: 0, Y: 0, W: 100, H: 100, OnScreen: true}}, nil
}

// REAL-TIME (the element scroll error does not sleep): a token window the
// enumeration does not list refuses the wheel instead of aiming at (0,0).
func TestScroll_WindowBoundsNotResolvable(t *testing.T) {
	sb := &scrollMissBackend{actionBackend: actionBackendForTest()}
	sb.windows = append(sb.windows, Window{Hwnd: 77, PID: 7, Title: "ghost", X: 100, Y: 200, W: 800, H: 600, OnScreen: true})
	c := newCoreForTest(sb)
	el := &mElement{scrollErr: errors.New("no scroll pattern")}
	token := publishElementAt(t, c, el, 77)
	res := callAction(t, c.scroll, scrollIn{PID: 7, ElementToken: token, Direction: "down"})
	want := "scroll: could not resolve on-screen bounds for window 0x4d (pid 7) to target the wheel. " +
		"The window may be minimized or off-screen — call bring_to_front first."
	if got := wantError(t, res); got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
	if len(sb.wheels) != 0 {
		t.Fatalf("wheels = %v", sb.wheels)
	}

	// A failing enumeration refuses with the same bounds text.
	b2 := actionBackendForTest()
	c2 := newCoreForTest(b2)
	el2 := &mElement{scrollErr: errors.New("no scroll pattern")}
	token2 := publishElement(t, c2, el2)
	b2.listWinErr = errors.New("enum failed")
	res2 := callAction(t, c2.scroll, scrollIn{PID: 7, WindowID: 9, ElementToken: token2, Direction: "down"})
	want2 := "scroll: could not resolve on-screen bounds for window 0x9 (pid 7) to target the wheel. " +
		"The window may be minimized or off-screen — call bring_to_front first."
	if got := wantError(t, res2); got != want2 {
		t.Fatalf("list-error text = %q, want %q", got, want2)
	}
	if len(b2.wheels) != 0 {
		t.Fatalf("wheels = %v", b2.wheels)
	}
}

// ── drag ─────────────────────────────────────────────────────────────────────

// Each individually-missing coordinate is refused with the same wording.
func TestDrag_EachMissingCoordinateRefused(t *testing.T) {
	full := func() dragIn {
		return dragIn{PID: 7, WindowID: 9, FromX: pf(1), FromY: pf(1), ToX: pf(2), ToY: pf(2)}
	}
	rows := []struct {
		name string
		mut  func(dragIn) dragIn
	}{
		{"from_x", func(d dragIn) dragIn { d.FromX = nil; return d }},
		{"from_y", func(d dragIn) dragIn { d.FromY = nil; return d }},
		{"to_x", func(d dragIn) dragIn { d.ToX = nil; return d }},
		{"to_y", func(d dragIn) dragIn { d.ToY = nil; return d }},
	}
	for _, r := range rows {
		b := actionBackendForTest()
		c := newCoreForTest(b)
		res := callAction(t, c.drag, r.mut(full()))
		if got := wantError(t, res); got != "from_x, from_y, to_x, and to_y are all required (window-local pixels)." {
			t.Fatalf("%s text = %q", r.name, got)
		}
		if len(b.drags) != 0 {
			t.Fatalf("%s dispatched: %v", r.name, b.drags)
		}
	}
}

func TestDrag_ClampBoundaries(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	publishElement(t, c, &mElement{})
	res := callAction(t, c.drag, dragIn{PID: 7, WindowID: 9,
		FromX: pf(0), FromY: pf(0), ToX: pf(10), ToY: pf(0), DurationMS: intPtr(-1)})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	if len(b.drags) != 1 || b.drags[0] != "DragScreen(0x9,100,200,110,200,0,20,left,[])" {
		t.Fatalf("duration -1 clamps = %v, want 0", b.drags)
	}

	b2 := actionBackendForTest()
	c2 := newCoreForTest(b2)
	publishElement(t, c2, &mElement{})
	res2 := callAction(t, c2.drag, dragIn{PID: 7, WindowID: 9,
		FromX: pf(0), FromY: pf(0), ToX: pf(10), ToY: pf(0), Steps: intPtr(201)})
	if res2.IsError {
		t.Fatalf("refused: %s", resultText(res2))
	}
	if len(b2.drags) != 1 || b2.drags[0] != "DragScreen(0x9,100,200,110,200,500,200,left,[])" {
		t.Fatalf("steps 201 clamps = %v, want 200", b2.drags)
	}
}

func TestDrag_ZoomContextGuards(t *testing.T) {
	// A snapshot whose read carried no screenshot has no frame, hence no
	// zoom context: refuse before touching coordinates.
	b := actionBackendForTest()
	c := newCoreForTest(b)
	tree := &Tree{Complete: true, Nodes: []Node{{
		Index: 0, ControlType: "Button", Name: "OK", Element: &mElement{},
	}}}
	c.store.Publish(7, 9, tree, 0, 0, 0, 0, 0)
	res := callAction(t, c.drag, dragIn{PID: 7, WindowID: 9,
		FromX: pf(10), FromY: pf(10), ToX: pf(20), ToY: pf(10), FromZoom: true})
	want := "The zoom coordinate context is missing or was replaced by a newer snapshot. " +
		"Call get_window_state and zoom again on the same connection before using from_zoom coordinates."
	if got := refuseMessage(t, res, "zoom_context_missing"); got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
	if len(b.drags) != 0 {
		t.Fatalf("drags = %v", b.drags)
	}
}

func TestDrag_ScreenshotContextMissing(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	res := callAction(t, c.drag, dragIn{PID: 7, WindowID: 9,
		FromX: pf(1), FromY: pf(1), ToX: pf(2), ToY: pf(2)})
	refuseMessage(t, res, "screenshot_context_missing")
	if len(b.drags) != 0 {
		t.Fatalf("drags = %v", b.drags)
	}
}
