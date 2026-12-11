package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// tools_actions_test.go ports upstream's action-tool test tables (click.rs /
// type_text.rs / press_key.rs / hotkey.rs / set_value.rs / scroll.rs /
// start_app.rs #[cfg(test)] where they are pure; the rung tables here are
// the port's own over the seams). Every assertion is about observable tool
// output: the result text, the structured payload, or the recorded backend
// call sequence.

// actionElement scripts the rung outcomes the ladder tests need.
type actionElement struct {
	center          [2]int32
	invokeErr       error
	toggleErr       error
	selectErr       error
	expandErr       error
	expandUnavail   bool
	calls           []string
	isCombo         bool
	valueRoute      string
	valueErr        error
	disabled        bool
	scrollErr       error
	offscreen       bool
	scrollIntoOK    bool
	scrollIntoPoint [2]int32
	setFocusFails   bool
	setFocusCalled  bool
	focusSeen       []string
}

func (e *actionElement) Center() (int32, int32) { return e.center[0], e.center[1] }
func (e *actionElement) Rect() (int32, int32, int32, int32, bool) {
	return 0, 0, 100, 100, true
}
func (e *actionElement) IsEnabled() (bool, error) { return !e.disabled, nil }
func (e *actionElement) HasKeyboardFocus() (bool, error) {
	e.focusSeen = append(e.focusSeen, "HasKeyboardFocus")
	return e.setFocusCalled && !e.setFocusFails, nil
}
func (e *actionElement) IsOffscreen() (bool, error) { return e.offscreen, nil }
func (e *actionElement) SetFocus() error {
	e.calls = append(e.calls, "SetFocus")
	e.setFocusCalled = true
	if e.setFocusFails {
		return errors.New("SetFocus rejected")
	}
	return nil
}
func (e *actionElement) Invoke() error {
	e.calls = append(e.calls, "invoke")
	return e.invokeErr
}
func (e *actionElement) Toggle() error {
	e.calls = append(e.calls, "toggle")
	return e.toggleErr
}
func (e *actionElement) Select() error {
	e.calls = append(e.calls, "select")
	return e.selectErr
}
func (e *actionElement) Expand() error {
	e.calls = append(e.calls, "expand")
	if e.expandUnavail {
		return errors.New("ExpandCollapsePattern unavailable")
	}
	return e.expandErr
}
func (e *actionElement) IsComboBox() bool { return e.isCombo }
func (e *actionElement) SetValueRoute(v string) (string, error) {
	e.calls = append(e.calls, "setValue:"+v)
	if e.valueErr != nil {
		return "", e.valueErr
	}
	return e.valueRoute, nil
}
func (e *actionElement) ScrollIntoView() (int32, int32, bool) {
	e.calls = append(e.calls, "ScrollIntoView")
	return e.scrollIntoPoint[0], e.scrollIntoPoint[1], e.scrollIntoOK
}
func (e *actionElement) Scroll(direction string, amount int) error {
	e.calls = append(e.calls, fmt.Sprintf("scroll:%s:%d", direction, amount))
	return e.scrollErr
}
func (e *actionElement) HasPattern(Pattern) bool { return false }
func (e *actionElement) Release()                {}

// actionBackend extends toolBackend with the Phase 2 input seams, recorded.
type actionBackend struct {
	toolBackend
	clickErr     error
	wheelErr     error
	clicks       []string
	wheels       []string
	dragErr      error
	drags        []string
	cursorX      int32
	cursorY      int32
	screenW      int32
	screenH      int32
	screenScale  float64
	typedText    string
	keys         []string
	keyMods      []string
	keyErr       error
	launchSpec   LaunchSpec
	launchPID    uint32
	launchErr    error
	shownWindows []uint64
	shownCmd     uint32
	uwpHost      *Window
	related      []uint32
	iconic       bool
	// spawnWindows materialize at Launch time (the snapshot the launch took
	// beforehand must not contain them).
	spawnWindows []Window
}

func (b *actionBackend) IsIconic(uint64) bool { return b.iconic }
func (b *actionBackend) ClickScreen(hwnd uint64, x, y int32, button string, count int) error {
	call := fmt.Sprintf("ClickScreen(0x%x,%d,%d,%s,%d)", hwnd, x, y, button, count)
	// Recorded in the shared sequence too, so tests can order it against
	// the surrounding restore / probe calls.
	b.record(call)
	b.clicks = append(b.clicks, call)
	return b.clickErr
}

// clickCount is the focus-oracle's counter: the focus callbacks answer
// "did the fallback click land" without exposing the slice shape.
func (b *actionBackend) clickCount() int { return len(b.clicks) }
func (b *actionBackend) Wheel(x, y int32, ticks int32, horizontal bool) error {
	b.wheels = append(b.wheels, fmt.Sprintf("Wheel(%d,%d,%d,%v)", x, y, ticks, horizontal))
	return b.wheelErr
}
func (b *actionBackend) TypeText(_ context.Context, hwnd uint64, text string, focus func() error) error {
	if focus != nil {
		if err := focus(); err != nil {
			return err
		}
	}
	b.typedText = text
	return nil
}
func (b *actionBackend) PressKey(hwnd uint64, key string, mods []string, focus func() error) error {
	if focus != nil {
		if err := focus(); err != nil {
			return err
		}
	}
	b.keys = append(b.keys, key)
	b.keyMods = mods
	return b.keyErr
}
func (b *actionBackend) Launch(spec LaunchSpec) (uint32, error) {
	b.launchSpec = spec
	b.windows = append(b.windows, b.spawnWindows...)
	return b.launchPID, b.launchErr
}
func (b *actionBackend) ShowWindow(hwnd uint64, cmd uint32) error {
	b.shownWindows = append(b.shownWindows, hwnd)
	b.shownCmd = cmd
	return nil
}
func (b *actionBackend) ResolveUWPHostWindow(appPID uint32) (Window, bool) {
	// The host frame answers for the launched app pid; the frame's own PID
	// (its owner) is the AFH pid the verdict reports.
	if b.uwpHost != nil && appPID == b.launchPID {
		return *b.uwpHost, true
	}
	return Window{}, false
}
func (b *actionBackend) RelatedProcesses(rootPID uint32) []uint32 { return b.related }
func (b *actionBackend) RestoreForeground(prev uint64, pid uint32) {
	b.record(fmt.Sprintf("RestoreForeground(%d,%d)", prev, pid))
}

func (b *actionBackend) DragScreen(_ context.Context, hwnd uint64, sxFrom, syFrom, sxTo, syTo int32, durationMs, steps int, button string, modifiers []string) error {
	call := fmt.Sprintf(
		"DragScreen(0x%x,%d,%d,%d,%d,%d,%d,%s,%v)",
		hwnd, sxFrom, syFrom, sxTo, syTo, durationMs, steps, button, modifiers)
	// Recorded in the shared sequence too, so tests can order it against the
	// surrounding restore calls (ClickScreen's pattern).
	b.record(call)
	b.drags = append(b.drags, call)
	return b.dragErr
}

func (b *actionBackend) CursorPosition() (int32, int32) { return b.cursorX, b.cursorY }

func (b *actionBackend) ScreenSize() (int32, int32, float64) {
	return b.screenW, b.screenH, b.screenScale
}

func actionBackendForTest() *actionBackend {
	b := &actionBackend{}
	b.windows = []Window{
		{Hwnd: 9, PID: 7, Title: "t", X: 100, Y: 200, W: 800, H: 600, OnScreen: true},
	}
	b.metricsV = Metrics{ScreenW: 1920, ScreenH: 1080, VirtX: 0, VirtY: 0, VirtW: 1920, VirtH: 1080}
	b.originX, b.originY, b.originOK = 100, 200, true
	b.fg = 5
	return b
}

// publishElement mints a one-row snapshot for pid 7 / hwnd 9 and returns the
// element token.
func publishElement(t *testing.T, c *core, el Element) string {
	t.Helper()
	tree := &Tree{Complete: true, Nodes: []Node{{
		Index: 0, ControlType: "Button", Name: "OK", Element: el,
		Enabled: boolPtr(true), CenterX: 150, CenterY: 250,
		Rect: [4]int32{100, 200, 200, 300}, HasRect: true,
	}}}
	id, _ := c.store.Publish(7, 9, tree, 1, 100, 100, 100, 100)
	return TokenFor(id, 0)
}

// callAction invokes a tool handler the way the server does and drops the
// unused out value.
func callAction[In any](t *testing.T, h mcp.ToolHandlerFor[In, any], in In) *mcp.CallToolResult {
	t.Helper()
	res, _, _ := h(context.Background(), nil, in)
	return res
}

func pf(v float64) *float64 { return &v }
func intPtr(v int) *int     { return &v }
func uptr(v uint64) *uint64 { return &v }

// ── click ────────────────────────────────────────────────────────────────────

func TestClick_InvokeRung(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	el := &actionElement{center: [2]int32{150, 250}}
	token := publishElement(t, c, el)
	res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token})
	if res.IsError {
		t.Fatalf("click refused: %s", resultText(res))
	}
	want := "✅ Performed UIA Invoke on [0] (screen (150,250))."
	if got := resultText(res); got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["path"] != "ax" || structured["verified"] != false || structured["effect"] != "unverifiable" {
		t.Fatalf("structured = %v", structured)
	}
	if len(b.clicks) != 0 {
		t.Fatalf("SendInput ran on the ladder path: %v", b.clicks)
	}
	if len(el.calls) != 1 || el.calls[0] != "invoke" {
		t.Fatalf("rung calls = %v", el.calls)
	}
}

func TestClick_LadderFallsThroughRungs(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	el := &actionElement{center: [2]int32{150, 250}, invokeErr: errors.New("x")}
	token := publishElement(t, c, el)
	res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token})
	if res.IsError {
		t.Fatalf("click refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Performed UIA Toggle on [0] (screen (150,250))." {
		t.Fatalf("text = %q", got)
	}
	if len(el.calls) != 2 || el.calls[0] != "invoke" || el.calls[1] != "toggle" {
		t.Fatalf("rung order = %v", el.calls)
	}
}

func TestClick_AllRungsFailFallsToClickScreen(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	err := errors.New("no")
	el := &actionElement{center: [2]int32{150, 250},
		invokeErr: err, toggleErr: err, selectErr: err, expandErr: err}
	token := publishElement(t, c, el)
	res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token})
	if res.IsError {
		t.Fatalf("click refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Performed SendInput click on [0] at screen (150,250) (delivery_mode:foreground)." {
		t.Fatalf("text = %q", got)
	}
	if len(b.clicks) != 1 || b.clicks[0] != "ClickScreen(0x9,150,250,left,1)" {
		t.Fatalf("clicks = %v", b.clicks)
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["path"] != "pixel" {
		t.Fatalf("path = %v", structured["path"])
	}
	// prevFG capture → ClickScreen → non-blocking restore. The resolver's
	// reads also pass through b.calls; the restore must come after the click
	// and carry the foreground value ForegroundWindow returned.
	clickIdx, restoreIdx := -1, -1
	for i, call := range b.calls {
		switch {
		case strings.HasPrefix(call, "ClickScreen("):
			clickIdx = i
		case call == "RestoreForeground(5,7)":
			restoreIdx = i
		}
	}
	if clickIdx < 0 || restoreIdx < clickIdx {
		t.Fatalf("the restore must follow the click: calls = %v", b.calls)
	}
}

// A token names its window: the click succeeds without window_id, and a
// window_id that disagrees with the token's snapshot is refused before any
// window validation or dispatch.
func TestClick_TokenWithoutWindowID(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	el := &actionElement{center: [2]int32{150, 250}}
	token := publishElement(t, c, el)
	res := callAction(t, c.click, clickIn{PID: 7, ElementToken: token})
	if res.IsError {
		t.Fatalf("token-only click refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Performed UIA Invoke on [0] (screen (150,250))." {
		t.Fatalf("text = %q", got)
	}
	// 10 is no window of the fixture: the conflict is answered before the
	// window_target_not_found probe would run.
	res = callAction(t, c.click, clickIn{PID: 7, WindowID: 10, ElementToken: token})
	wantRefusal(t, res, "conflicting_element_target")
	if got := wantError(t, res); got != "element_token conflicts with window_id" {
		t.Fatalf("text = %q", got)
	}
	if len(el.calls) != 1 || len(b.clicks) != 0 {
		t.Fatalf("the conflicting click dispatched: %v %v", el.calls, b.clicks)
	}
}

// The ui_tree_revision guard applies to the pixel path too, where window_id
// is omitted and the target is the pid's first window.
func TestClick_PixelPathRevisionGuardWithoutWindowID(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	publishElement(t, c, &actionElement{})
	stale := uint64(5)
	res := callAction(t, c.click, clickIn{PID: 7, X: pf(50), Y: pf(50), UITreeRevision: &stale})
	structured := wantRefusal(t, res, "stale_revision")
	if structured["refusal"].(map[string]any)["reason"] != "no_revision" {
		t.Fatalf("reason = %v", structured["refusal"])
	}
	if len(b.clicks) != 0 {
		t.Fatalf("an unguarded revision dispatched: %v", b.clicks)
	}
	current := c.rev.RecordRevision(7, 9, ViewKey{MaxElements: 250}, "- [0] Button \"OK\"")
	res = callAction(t, c.click, clickIn{PID: 7, X: pf(50), Y: pf(50), UITreeRevision: &current})
	if res.IsError {
		t.Fatalf("current revision refused: %s", resultText(res))
	}
	if len(b.clicks) != 1 || b.clicks[0] != "ClickScreen(0x9,150,250,left,1)" {
		t.Fatalf("clicks = %v", b.clicks)
	}
	// The same revision once the tree moved is stale.
	c.rev.RecordRevision(7, 9, ViewKey{MaxElements: 250}, "- [0] Button \"Done\"")
	res = callAction(t, c.click, clickIn{PID: 7, X: pf(50), Y: pf(50), UITreeRevision: &current})
	structured = wantRefusal(t, res, "stale_revision")
	if structured["refusal"].(map[string]any)["reason"] != "changed" {
		t.Fatalf("reason = %v", structured["refusal"])
	}
	if len(b.clicks) != 1 {
		t.Fatalf("a stale revision dispatched: %v", b.clicks)
	}
}

func TestClick_GuardOffGoesStraightToClickScreen(t *testing.T) {
	type row struct {
		button string
		count  int
	}
	for _, r := range []row{{"right", 1}, {"middle", 2}, {"left", 2}} {
		b := actionBackendForTest()
		c := newCoreForTest(b)
		el := &actionElement{center: [2]int32{150, 250}}
		token := publishElement(t, c, el)
		res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token, Button: r.button, Count: intPtr(r.count)})
		if res.IsError {
			t.Fatalf("click(%v) refused: %s", r, resultText(res))
		}
		if len(el.calls) != 0 {
			t.Fatalf("guard off ran patterns (button=%q count=%d): %v", r.button, r.count, el.calls)
		}
		if len(b.clicks) != 1 {
			t.Fatalf("guard off clicks = %v", b.clicks)
		}
	}
}

func TestClick_ExpandAction(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	el := &actionElement{center: [2]int32{150, 250}}
	token := publishElement(t, c, el)
	res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token, Action: "expand"})
	if res.IsError {
		t.Fatalf("expand refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Expanded UIA element [0] via ExpandCollapsePattern." {
		t.Fatalf("text = %q", got)
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["path"] != "uia_expand_collapse" {
		t.Fatalf("path = %v", structured["path"])
	}
	if len(el.calls) != 1 || el.calls[0] != "expand" {
		t.Fatalf("calls = %v", el.calls)
	}
	if len(b.clicks) != 0 {
		t.Fatalf("SendInput ran on the expand path: %v", b.clicks)
	}

	// Unavailable pattern and failed call carry the two upstream shapes.
	el2 := &actionElement{expandUnavail: true}
	token2 := publishElement(t, c, el2)
	res2 := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token2, Action: "expand"})
	if !res2.IsError || !strings.Contains(resultText(res2), "ExpandCollapsePattern unavailable:") {
		t.Fatalf("unavailable: isError=%v text=%q", res2.IsError, resultText(res2))
	}
	el3 := &actionElement{expandErr: errors.New("hr failed")}
	token3 := publishElement(t, c, el3)
	res3 := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token3, Action: "expand"})
	if !res3.IsError || resultText(res3) != "ExpandCollapse.Expand failed: hr failed" {
		t.Fatalf("failed: isError=%v text=%q", res3.IsError, resultText(res3))
	}
}

func TestClick_MinimizedRefusedBeforePatterns(t *testing.T) {
	b := actionBackendForTest()
	b.iconic = true
	c := newCoreForTest(b)
	el := &actionElement{center: [2]int32{150, 250}}
	token := publishElement(t, c, el)
	res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, ElementToken: token})
	if !res.IsError {
		t.Fatal("minimized click must refuse")
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["code"] != "window_minimized" {
		t.Fatalf("code = %v", structured["code"])
	}
	if len(el.calls) != 0 || len(b.clicks) != 0 {
		t.Fatalf("minimized click dispatched: %v %v", el.calls, b.clicks)
	}
}

func TestClick_UnknownButtonNoBackendCall(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, Button: "x"})
	if !res.IsError || resultText(res) != `click: unknown button "x" — expected one of left, right, middle.` {
		t.Fatalf("isError=%v text=%q", res.IsError, resultText(res))
	}
	if len(b.clicks) != 0 || len(b.calls) != 0 {
		t.Fatalf("backend called: %v %v", b.clicks, b.calls)
	}
}

func TestClick_PixelPath(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	// A published snapshot gives the pixel path its screenshot frame.
	publishElement(t, c, &actionElement{})
	res := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, X: pf(50), Y: pf(50)})
	if res.IsError {
		t.Fatalf("pixel click refused: %s", resultText(res))
	}
	// bitmap (50,50) at scale 1 with origin (100,200) → screen (150,250).
	if got := resultText(res); got != "✅ Sent click via SendInput to pid 7 at (150,250) (delivery_mode:foreground)." {
		t.Fatalf("text = %q", got)
	}
	if len(b.clicks) != 1 || b.clicks[0] != "ClickScreen(0x9,150,250,left,1)" {
		t.Fatalf("clicks = %v", b.clicks)
	}

	// Double click wording.
	res2 := callAction(t, c.click, clickIn{PID: 7, WindowID: 9, X: pf(50), Y: pf(50), Count: intPtr(2)})
	if got := resultText(res2); !strings.HasPrefix(got, "✅ Sent double-click via SendInput to pid 7") {
		t.Fatalf("double text = %q", got)
	}

	// No target named.
	res3 := callAction(t, c.click, clickIn{PID: 7, WindowID: 9})
	if !res3.IsError || resultText(res3) != "Provide element_token or (x, y) to address the click target." {
		t.Fatalf("no-target: isError=%v text=%q", res3.IsError, resultText(res3))
	}
}

func TestClick_WindowTargetValidation(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	res := callAction(t, c.click, clickIn{PID: 8, WindowID: 9, X: pf(1), Y: pf(1)})
	if !res.IsError {
		t.Fatal("mismatched pid must refuse")
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["code"] != "window_target_mismatch" {
		t.Fatalf("code = %v", structured["code"])
	}
	if got := resultText(res); got != "window_id 9 belongs to pid 7, not pid 8." {
		t.Fatalf("text = %q", got)
	}
	res2 := callAction(t, c.click, clickIn{PID: 8, WindowID: 99, X: pf(1), Y: pf(1)})
	structured2 := res2.StructuredContent.(map[string]any)
	if structured2["code"] != "window_target_not_found" || resultText(res2) != "window_id 99 is closed, stale, or invalid." {
		t.Fatalf("missing: text=%q code=%v", resultText(res2), structured2["code"])
	}
}

// ── type_text / press_key / hotkey ───────────────────────────────────────────

func TestTypeText_FocusClosureAndResult(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	el := &actionElement{center: [2]int32{150, 250}}
	token := publishElement(t, c, el)
	res := callAction(t, c.typeText, typeTextIn{PID: 7, WindowID: 9, ElementToken: token, Text: "héllo😀"})
	if res.IsError {
		t.Fatalf("type_text refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Typed 6 char(s) on pid 7 via SendInput (delivery_mode:foreground)." {
		t.Fatalf("text = %q", got)
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["characters"] != 6 || structured["path"] != "key_events" {
		t.Fatalf("structured = %v", structured)
	}
	if b.typedText != "héllo😀" {
		t.Fatalf("typed = %q", b.typedText)
	}
	// The focus closure ran SetFocus (the fake's HasKeyboardFocus reads false,
	// then the click fallback fires — the resolved point).
	if len(el.calls) == 0 || el.calls[0] != "SetFocus" {
		t.Fatalf("focus calls = %v", el.calls)
	}
}

func TestTypeText_DisabledRefused(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	tree := &Tree{Complete: true, Nodes: []Node{{
		Index: 0, ControlType: "Edit", Element: &actionElement{disabled: true},
		Enabled: boolPtr(false),
	}}}
	id, _ := c.store.Publish(7, 9, tree, 1, 100, 100, 100, 100)
	token := TokenFor(id, 0)
	res := callAction(t, c.typeText, typeTextIn{PID: 7, WindowID: 9, ElementToken: token, Text: "x"})
	if !res.IsError {
		t.Fatal("disabled element must refuse")
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["code"] != "element_disabled" {
		t.Fatalf("code = %v", structured["code"])
	}
	if !strings.Contains(resultText(res), "refusing type_text") {
		t.Fatalf("text = %q", resultText(res))
	}
}

func TestPressKey_RoutesKeyAndMods(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	res := callAction(t, c.pressKey, pressKeyIn{PID: 7, WindowID: 9, Key: "end"})
	if res.IsError {
		t.Fatalf("press_key refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Sent end via SendInput on pid 7 (delivery_mode:foreground)." {
		t.Fatalf("text = %q", got)
	}
	if len(b.keys) != 1 || b.keys[0] != "end" || len(b.keyMods) != 0 {
		t.Fatalf("keys = %v mods = %v", b.keys, b.keyMods)
	}

	// The single printable letter goes to PressKey as that key.
	b2 := actionBackendForTest()
	c2 := newCoreForTest(b2)
	res2 := callAction(t, c2.pressKey, pressKeyIn{PID: 7, WindowID: 9, Key: "a"})
	if res2.IsError || b2.keys[0] != "a" {
		t.Fatalf("letter: text=%q keys=%v", resultText(res2), b2.keys)
	}
}

func TestHotkey_SplitsModifiers(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	res := callAction(t, c.hotkey, hotkeyIn{PID: 7, WindowID: 9, Keys: []string{"ctrl", "shift", "t"}})
	if res.IsError {
		t.Fatalf("hotkey refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Pressed ctrl+shift+t on pid 7 via SendInput (Win32 target)." {
		t.Fatalf("text = %q", got)
	}
	if len(b.keys) != 1 || b.keys[0] != "t" {
		t.Fatalf("keys = %v", b.keys)
	}
	if len(b.keyMods) != 2 || b.keyMods[0] != "ctrl" || b.keyMods[1] != "shift" {
		t.Fatalf("mods = %v", b.keyMods)
	}

	// All-modifier arrays refuse.
	b2 := actionBackendForTest()
	c2 := newCoreForTest(b2)
	res2 := callAction(t, c2.hotkey, hotkeyIn{PID: 7, WindowID: 9, Keys: []string{"ctrl", "alt"}})
	if !res2.IsError || resultText(res2) != "keys must include at least one non-modifier key." {
		t.Fatalf("all-mods: isError=%v text=%q", res2.IsError, resultText(res2))
	}
}

// ── set_value ────────────────────────────────────────────────────────────────

func TestSetValue_Routes(t *testing.T) {
	// ValuePattern → the plain text, no structured content.
	b := actionBackendForTest()
	c := newCoreForTest(b)
	el := &actionElement{valueRoute: "ValuePattern"}
	token := publishElement(t, c, el)
	res := callAction(t, c.setValue, setValueIn{PID: 7, WindowID: 9, ElementToken: token, Value: "hello"})
	if res.IsError {
		t.Fatalf("set_value refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Set AXValue on [0] (UIA ValuePattern)." {
		t.Fatalf("text = %q", got)
	}
	if sc, ok := res.StructuredContent.(map[string]any); ok && len(sc) != 0 {
		t.Fatalf("ValuePattern result must carry no structured content: %v", sc)
	}

	// ComboBox → the caution text + structured path ax.
	b2 := actionBackendForTest()
	c2 := newCoreForTest(b2)
	el2 := &actionElement{valueRoute: "ValuePattern", isCombo: true}
	token2 := publishElement(t, c2, el2)
	res2 := callAction(t, c2.setValue, setValueIn{PID: 7, WindowID: 9, ElementToken: token2, Value: "x"})
	if res2.IsError || !strings.HasPrefix(resultText(res2), "Set the UIA value of combo box [0] to 'x'.") {
		t.Fatalf("combo: isError=%v text=%q", res2.IsError, resultText(res2))
	}
	if sc := res2.StructuredContent.(map[string]any); sc["path"] != "ax" {
		t.Fatalf("combo path = %v", sc["path"])
	}

	// RangeValue parse failure text.
	b3 := actionBackendForTest()
	c3 := newCoreForTest(b3)
	el3 := &actionElement{valueErr: errors.New("set_value: target element exposes RangeValuePattern (Slider / " +
		"ProgressBar / numeric range). `value` must be a parseable f64; got \"nope\".")}
	token3 := publishElement(t, c3, el3)
	res3 := callAction(t, c3.setValue, setValueIn{PID: 7, WindowID: 9, ElementToken: token3, Value: "nope"})
	if !res3.IsError || !strings.Contains(resultText(res3), "must be a parseable f64") {
		t.Fatalf("range: isError=%v text=%q", res3.IsError, resultText(res3))
	}

	// Neither pattern text.
	b4 := actionBackendForTest()
	c4 := newCoreForTest(b4)
	el4 := &actionElement{valueErr: errors.New("set_value: element [0] does not implement " +
		"ValuePattern or RangeValuePattern. For controls with TogglePattern (CheckBox) " +
		"or SelectionItemPattern (RadioButton / ComboBoxItem), use the `click` tool instead.")}
	token4 := publishElement(t, c4, el4)
	res4 := callAction(t, c4.setValue, setValueIn{PID: 7, WindowID: 9, ElementToken: token4, Value: "x"})
	if !res4.IsError || !strings.Contains(resultText(res4), "does not implement ValuePattern or RangeValuePattern") {
		t.Fatalf("neither: isError=%v text=%q", res4.IsError, resultText(res4))
	}
}

// ── scroll ───────────────────────────────────────────────────────────────────

func TestScroll_ElementRung(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	el := &actionElement{}
	token := publishElement(t, c, el)
	res := callAction(t, c.scroll, scrollIn{PID: 7, WindowID: 9, ElementToken: token, Direction: "down", Amount: intPtr(3)})
	if res.IsError {
		t.Fatalf("scroll refused: %s", resultText(res))
	}
	if got := resultText(res); got != "Scrolled down 3 ticks via UIA (delivery_mode:background)." {
		t.Fatalf("text = %q", got)
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["path"] != "uia" || structured["delivery_mode"] != "background" {
		t.Fatalf("structured = %v", structured)
	}
	if len(el.calls) != 1 || el.calls[0] != "scroll:down:3" {
		t.Fatalf("element calls = %v", el.calls)
	}

	// Element scroll error falls through to the wheel at the window center.
	b2 := actionBackendForTest()
	c2 := newCoreForTest(b2)
	el2 := &actionElement{scrollErr: errors.New("no scroll pattern")}
	token2 := publishElement(t, c2, el2)
	res2 := callAction(t, c2.scroll, scrollIn{PID: 7, WindowID: 9, ElementToken: token2, Direction: "down", Amount: intPtr(3)})
	if res2.IsError {
		t.Fatalf("fallback refused: %s", resultText(res2))
	}
	// center = (100+800/2, 200+600/2)
	if got := resultText(res2); got != "✅ Scrolled down via SendInput wheel (3 tick(s)) at screen (500,500) (delivery_mode:foreground)." {
		t.Fatalf("wheel text = %q", got)
	}
}

func TestScroll_TicksMath(t *testing.T) {
	type row struct {
		direction string
		by        string
		amount    *int
		want      string
	}
	page := 2
	for _, r := range []row{
		{"up", "", nil, "✅ Scrolled up via SendInput wheel (3 tick(s)) at screen (500,500) (delivery_mode:foreground)."},
		{"down", "", nil, "✅ Scrolled down via SendInput wheel (3 tick(s)) at screen (500,500) (delivery_mode:foreground)."},
		{"up", "page", &page, "✅ Scrolled up via SendInput wheel (6 tick(s)) at screen (500,500) (delivery_mode:foreground)."},
	} {
		b := actionBackendForTest()
		c := newCoreForTest(b)
		res := callAction(t, c.scroll, scrollIn{PID: 7, WindowID: 9, Direction: r.direction, By: r.by, Amount: r.amount})
		if res.IsError || resultText(res) != r.want {
			t.Fatalf("scroll(%s,%s,%v): isError=%v text=%q want %q", r.direction, r.by, r.amount, res.IsError, resultText(res), r.want)
		}
	}

	// Unknown direction, and x without y.
	b := actionBackendForTest()
	c := newCoreForTest(b)
	publishElement(t, c, &actionElement{})
	res := callAction(t, c.scroll, scrollIn{PID: 7, WindowID: 9, Direction: "sideways"})
	if !res.IsError || resultText(res) != `scroll: unknown direction "sideways" — expected up, down, left, right.` {
		t.Fatalf("unknown: isError=%v text=%q", res.IsError, resultText(res))
	}
	res2 := callAction(t, c.scroll, scrollIn{PID: 7, WindowID: 9, Direction: "down", X: pf(5)})
	if !res2.IsError || resultText(res2) != "scroll requires x and y together." {
		t.Fatalf("x-only: isError=%v text=%q", res2.IsError, resultText(res2))
	}
	// x,y routes the wheel through bitmap_to_screen.
	res3 := callAction(t, c.scroll, scrollIn{PID: 7, WindowID: 9, Direction: "left", X: pf(50), Y: pf(50), Amount: intPtr(2)})
	if res3.IsError {
		t.Fatalf("xy scroll refused: %s", resultText(res3))
	}
	if got := resultText(res3); got != "✅ Scrolled left via SendInput wheel (2 tick(s)) at screen (150,250) (delivery_mode:foreground)." {
		t.Fatalf("xy text = %q", got)
	}
}

// ── drag ─────────────────────────────────────────────────────────────────────

func TestDrag_PixelPathDefaultsAndMapping(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	publishElement(t, c, &actionElement{})
	res := callAction(t, c.drag, dragIn{PID: 7, WindowID: 9,
		FromX: pf(50), FromY: pf(50), ToX: pf(150), ToY: pf(80)})
	if res.IsError {
		t.Fatalf("drag refused: %s", resultText(res))
	}
	// bitmap (50,50)/(150,80) at scale 1 with origin (100,200) → screen
	// (150,250)/(250,280); duration and steps carry the upstream defaults.
	if len(b.drags) != 1 || b.drags[0] != "DragScreen(0x9,150,250,250,280,500,20,left,[])" {
		t.Fatalf("drags = %v", b.drags)
	}
	if got := resultText(res); got != "✅ Sent drag via SendInput on pid 7 from screen (150,250) → (250,280) in 500ms / 20 steps (delivery_mode:foreground)." {
		t.Fatalf("text = %q", got)
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["path"] != "pixel" || structured["verified"] != false || structured["effect"] != "unverifiable" {
		t.Fatalf("structured = %v", structured)
	}
	// The restore follows the dispatch and carries the captured foreground.
	dragIdx, restoreIdx := -1, -1
	for i, call := range b.calls {
		switch {
		case strings.HasPrefix(call, "DragScreen("):
			dragIdx = i
		case call == "RestoreForeground(5,7)":
			restoreIdx = i
		}
	}
	if dragIdx < 0 || restoreIdx <= dragIdx {
		t.Fatalf("the restore must follow the drag: calls = %v", b.calls)
	}
}

func TestDrag_ButtonSuffixAndExplicitArgs(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	publishElement(t, c, &actionElement{})
	res := callAction(t, c.drag, dragIn{PID: 7, WindowID: 9,
		FromX: pf(0), FromY: pf(0), ToX: pf(10), ToY: pf(0),
		DurationMS: intPtr(1200), Steps: intPtr(7), Button: "right",
		Modifier: []string{"ctrl", "shift"}})
	if res.IsError {
		t.Fatalf("drag refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Sent drag (right button) via SendInput on pid 7 from screen (100,200) → (110,200) in 1200ms / 7 steps (delivery_mode:foreground)." {
		t.Fatalf("text = %q", got)
	}
	if len(b.drags) != 1 || b.drags[0] != "DragScreen(0x9,100,200,110,200,1200,7,right,[ctrl shift])" {
		t.Fatalf("drags = %v", b.drags)
	}
}

func TestDrag_Clamps(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	publishElement(t, c, &actionElement{})
	res := callAction(t, c.drag, dragIn{PID: 7, WindowID: 9,
		FromX: pf(0), FromY: pf(0), ToX: pf(10), ToY: pf(0),
		DurationMS: intPtr(-5), Steps: intPtr(0)})
	if res.IsError {
		t.Fatalf("drag refused: %s", resultText(res))
	}
	// Negative duration clamps to 0, steps below 1 to 1 (the schema minimums).
	if len(b.drags) != 1 || b.drags[0] != "DragScreen(0x9,100,200,110,200,0,1,left,[])" {
		t.Fatalf("drags = %v", b.drags)
	}
	b2 := actionBackendForTest()
	c2 := newCoreForTest(b2)
	publishElement(t, c2, &actionElement{})
	res2 := callAction(t, c2.drag, dragIn{PID: 7, WindowID: 9,
		FromX: pf(0), FromY: pf(0), ToX: pf(10), ToY: pf(0),
		DurationMS: intPtr(20000), Steps: intPtr(500)})
	if res2.IsError {
		t.Fatalf("drag refused: %s", resultText(res2))
	}
	// The schema maximums: 5000ms (clamped), 200 steps.
	if len(b2.drags) != 1 || b2.drags[0] != "DragScreen(0x9,100,200,110,200,5000,200,left,[])" {
		t.Fatalf("drags = %v", b2.drags)
	}
	// The clamp boundary: 5001 clamps to 5000 (kills an off-by-one on the
	// comparison's right side); 5000 itself passes through untouched.
	b3 := actionBackendForTest()
	c3 := newCoreForTest(b3)
	publishElement(t, c3, &actionElement{})
	res3 := callAction(t, c3.drag, dragIn{PID: 7, WindowID: 9,
		FromX: pf(0), FromY: pf(0), ToX: pf(10), ToY: pf(0),
		DurationMS: intPtr(5001)})
	if res3.IsError {
		t.Fatalf("5001 drag refused: %s", resultText(res3))
	}
	res4 := callAction(t, c3.drag, dragIn{PID: 7, WindowID: 9,
		FromX: pf(0), FromY: pf(0), ToX: pf(10), ToY: pf(0),
		DurationMS: intPtr(5000)})
	if res4.IsError {
		t.Fatalf("5000 drag refused: %s", resultText(res4))
	}
	if b3.drags[0] != "DragScreen(0x9,100,200,110,200,5000,20,left,[])" {
		t.Fatalf("5001 clamps = %v, want 5000", b3.drags[0])
	}
	if b3.drags[1] != "DragScreen(0x9,100,200,110,200,5000,20,left,[])" {
		t.Fatalf("5000 passes through = %v, want 5000 untouched", b3.drags[1])
	}
}

func TestDrag_RequiredFieldRefusals(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	res := callAction(t, c.drag, dragIn{FromX: pf(1), FromY: pf(1), ToX: pf(2), ToY: pf(2)})
	if !res.IsError || resultText(res) != "Missing required integer field pid." {
		t.Fatalf("pid: isError=%v text=%q", res.IsError, resultText(res))
	}
	if len(b.drags) != 0 {
		t.Fatalf("drags = %v, want none on the pid refusal", b.drags)
	}
	res2 := callAction(t, c.drag, dragIn{PID: 7, FromX: pf(1), FromY: pf(1)})
	if !res2.IsError || resultText(res2) != "from_x, from_y, to_x, and to_y are all required (window-local pixels)." {
		t.Fatalf("coords: isError=%v text=%q", res2.IsError, resultText(res2))
	}
	if len(b.drags) != 0 {
		t.Fatalf("drags = %v, want none on the coords refusal", b.drags)
	}
	// No window for the pid.
	res3 := callAction(t, c.drag, dragIn{PID: 8, FromX: pf(1), FromY: pf(1), ToX: pf(2), ToY: pf(2)})
	if !res3.IsError || resultText(res3) != "No windows found for pid 8. Provide window_id." {
		t.Fatalf("no-window: isError=%v text=%q", res3.IsError, resultText(res3))
	}
}

func TestDrag_ForegroundRefusalEnvelope(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	publishElement(t, c, &actionElement{})
	b.dragErr = errors.New("foreground_unavailable: Windows did not activate exact target HWND 0x9")
	res := callAction(t, c.drag, dragIn{PID: 7, WindowID: 9,
		FromX: pf(1), FromY: pf(1), ToX: pf(2), ToY: pf(2)})
	if !res.IsError {
		t.Fatal("foreground refusal must be an isError result")
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["code"] != "foreground_unavailable" {
		t.Fatalf("code = %v", structured["code"])
	}
	ref := structured["refusal"].(map[string]any)
	if ref["code"] != "foreground_unavailable" || ref["message"] != b.dragErr.Error() {
		t.Fatalf("refusal envelope = %v", ref)
	}
	// The restore runs even on the refusal: the activation happened before
	// the gates, so the target is fronted and must be handed back.
	found := false
	for _, call := range b.calls {
		if call == "RestoreForeground(5,7)" {
			found = true
		}
	}
	if !found {
		t.Fatalf("calls = %v, want the unconditional RestoreForeground", b.calls)
	}

	// The covered-start refusal carries the same coded shape.
	b2 := actionBackendForTest()
	c2 := newCoreForTest(b2)
	publishElement(t, c2, &actionElement{})
	b2.dragErr = errors.New("drag start not reachable at (150,250): the topmost window there is hwnd 0x5150 (pid 999, class \"Other\") — no mouse input was sent. Move or restore the target window onto a hit-testable spot and retry.")
	res2 := callAction(t, c2.drag, dragIn{PID: 7, WindowID: 9,
		FromX: pf(1), FromY: pf(1), ToX: pf(2), ToY: pf(2)})
	structured2 := res2.StructuredContent.(map[string]any)
	if !res2.IsError || structured2["code"] != "foreground_unavailable" {
		t.Fatalf("reach refusal: isError=%v structured=%v", res2.IsError, structured2)
	}

	// Any other backend error stays a plain isError with the message.
	b3 := actionBackendForTest()
	c3 := newCoreForTest(b3)
	publishElement(t, c3, &actionElement{})
	b3.dragErr = errors.New("SendInput inserted fewer drag moves than expected; the button was released.")
	res3 := callAction(t, c3.drag, dragIn{PID: 7, WindowID: 9,
		FromX: pf(1), FromY: pf(1), ToX: pf(2), ToY: pf(2)})
	if !res3.IsError || !strings.Contains(resultText(res3), "button was released") {
		t.Fatalf("plain error: isError=%v text=%q", res3.IsError, resultText(res3))
	}
	if _, hasCode := res3.StructuredContent.(map[string]any); hasCode {
		t.Fatalf("a non-refusal backend error must not carry a structured payload: %v", res3.StructuredContent)
	}
}

func TestDrag_FromZoomMapsThroughZoomContext(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	publishElement(t, c, &actionElement{})
	// The zoom context rides the published snapshot: zoom-image (10,10) maps
	// back to window pixel (origin 40,40 + 10*2 = 60,60), then
	// bitmap_to_screen at scale 1 with origin (100,200) → (160,260).
	snap, ok := c.store.SnapshotFor(7, 9)
	if !ok || snap == nil {
		t.Fatal("no snapshot after publish")
	}
	if err := c.store.SetZoom(7, 9, snap.ID, &ZoomContext{OriginX: 40, OriginY: 40, ScaleInv: 2}); err != nil {
		t.Fatalf("SetZoom: %v", err)
	}
	res := callAction(t, c.drag, dragIn{PID: 7, WindowID: 9,
		FromX: pf(10), FromY: pf(10), ToX: pf(20), ToY: pf(10), FromZoom: true})
	if res.IsError {
		t.Fatalf("from_zoom drag refused: %s", resultText(res))
	}
	// (60,60) → screen (160,260); (80,60) → (180,260).
	if len(b.drags) != 1 || b.drags[0] != "DragScreen(0x9,160,260,180,260,500,20,left,[])" {
		t.Fatalf("drags = %v", b.drags)
	}

	// A missing zoom context refuses with the coded shape before any dispatch.
	b2 := actionBackendForTest()
	c2 := newCoreForTest(b2)
	publishElement(t, c2, &actionElement{})
	res2 := callAction(t, c2.drag, dragIn{PID: 7, WindowID: 9,
		FromX: pf(10), FromY: pf(10), ToX: pf(20), ToY: pf(10), FromZoom: true})
	if !res2.IsError {
		t.Fatal("missing zoom context must refuse")
	}
	structured := res2.StructuredContent.(map[string]any)
	if structured["code"] != "zoom_context_missing" {
		t.Fatalf("code = %v", structured["code"])
	}
	if len(b2.drags) != 0 {
		t.Fatalf("drags = %v, want none on the zoom refusal", b2.drags)
	}
}

func TestDragPathPoint_InterpolatesAndRounds(t *testing.T) {
	for _, r := range []struct {
		fromX, fromY, toX, toY int32
		i, steps               int
		wantX, wantY           int32
	}{
		// The full line: step `steps` lands exactly on the target.
		{100, 200, 300, 400, 1, 2, 200, 300},
		{100, 200, 300, 400, 2, 2, 300, 400},
		// Rust f64::round is half-away-from-zero: 0.5 rounds up.
		{0, 0, 1, 0, 1, 2, 1, 0},
		{0, 0, 5, 0, 1, 10, 1, 0}, // 0.5 again
		{0, 0, 5, 0, 2, 10, 1, 0}, // 1.0 exact
		// Negative direction rounds the same way (-2.5 → -3).
		{0, 0, -5, 0, 1, 2, -3, 0},
		// A single-step drag jumps straight to the target.
		{10, 20, -30, -40, 1, 1, -30, -40},
	} {
		gotX, gotY := DragPathPoint(r.fromX, r.fromY, r.toX, r.toY, r.i, r.steps)
		if gotX != r.wantX || gotY != r.wantY {
			t.Fatalf("DragPathPoint(%d,%d→%d,%d, i=%d, steps=%d) = (%d,%d), want (%d,%d)",
				r.fromX, r.fromY, r.toX, r.toY, r.i, r.steps, gotX, gotY, r.wantX, r.wantY)
		}
	}
}

// ── get_cursor_position / get_screen_size ────────────────────────────────────

func TestGetCursorPosition_Result(t *testing.T) {
	b := actionBackendForTest()
	b.cursorX, b.cursorY = 1234, -567
	c := newCoreForTest(b)
	res := callAction(t, c.getCursorPosition, getCursorPositionIn{})
	if res.IsError {
		t.Fatalf("get_cursor_position refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Cursor at (1234, -567)" {
		t.Fatalf("text = %q", got)
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["x"] != int32(1234) || structured["y"] != int32(-567) {
		t.Fatalf("structured = %v", structured)
	}
}

func TestGetScreenSize_Result(t *testing.T) {
	b := actionBackendForTest()
	b.screenW, b.screenH, b.screenScale = 1920, 1080, 1.25
	c := newCoreForTest(b)
	res := callAction(t, c.getScreenSize, getScreenSizeIn{})
	if res.IsError {
		t.Fatalf("get_screen_size refused: %s", resultText(res))
	}
	if got := resultText(res); got != "✅ Main display: 1920x1080 pixels @ 1.25x" {
		t.Fatalf("text = %q", got)
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["width"] != int32(1920) || structured["height"] != int32(1080) || structured["scale_factor"] != 1.25 {
		t.Fatalf("structured = %v", structured)
	}

	// The DPI==0 fallback reads as scale 1 (upstream `if dpi == 0 { 1.0 }`),
	// formatted without decimals.
	b2 := actionBackendForTest()
	b2.screenW, b2.screenH, b2.screenScale = 800, 600, 1
	c2 := newCoreForTest(b2)
	res2 := callAction(t, c2.getScreenSize, getScreenSizeIn{})
	if got := resultText(res2); got != "✅ Main display: 800x600 pixels @ 1x" {
		t.Fatalf("scale-1 text = %q", got)
	}
}

// ── start_app ───────────────────────────────────────────────────────────────

func TestLaunchApp_LadderTable(t *testing.T) {
	type row struct {
		name     string
		in       startAppIn
		wantSpec func(t *testing.T, s LaunchSpec)
	}
	for _, r := range []row{
		{"name", startAppIn{Name: "notepad", ResolveTimeoutMs: uptr(100)}, func(t *testing.T, s LaunchSpec) {
			if s.File != "notepad" || s.Aumid != "" {
				t.Fatalf("name spec = %+v", s)
			}
		}},
		{"path", startAppIn{Path: `C:\tools\app.exe`, ResolveTimeoutMs: uptr(100)}, func(t *testing.T, s LaunchSpec) {
			if s.File != `C:\tools\app.exe` {
				t.Fatalf("path spec = %+v", s)
			}
		}},
		{"aumid", startAppIn{Aumid: "A!B", ResolveTimeoutMs: uptr(100)}, func(t *testing.T, s LaunchSpec) {
			if s.Aumid != "A!B" || s.File != "" {
				t.Fatalf("aumid spec = %+v", s)
			}
		}},
		{"launch_path", startAppIn{LaunchPath: `"C:\p\app.exe" --flag`, ResolveTimeoutMs: uptr(100)}, func(t *testing.T, s LaunchSpec) {
			if s.File != `C:\p\app.exe` || s.Args != "--flag" {
				t.Fatalf("launch_path spec = %+v", s)
			}
		}},
		{"bundle_id", startAppIn{BundleID: "Fam!App", ResolveTimeoutMs: uptr(100)}, func(t *testing.T, s LaunchSpec) {
			if s.Aumid != "Fam!App" {
				t.Fatalf("bundle aumid spec = %+v", s)
			}
		}},
	} {
		b := actionBackendForTest()
		b.launchPID = 42
		c := newCoreForTest(b)
		res := callAction(t, c.startApp, r.in)
		if res.IsError {
			t.Fatalf("launch(%s) refused: %s", r.name, resultText(res))
		}
		r.wantSpec(t, b.launchSpec)
	}
}

func TestLaunchApp_NameResolvesAppsFolder(t *testing.T) {
	// A packaged hit routes as the AUMID.
	b := actionBackendForTest()
	b.launchPID = 9
	b.appsFolderTK = "Microsoft.WindowsNotepad_8wekyb3d8bbwe!App"
	b.appsFolderKD = AppsFolderPackaged
	c := newCoreForTest(b)
	res := callAction(t, c.startApp, startAppIn{Name: "notepad", ResolveTimeoutMs: uptr(100)})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	if b.launchSpec.Aumid == "" {
		t.Fatalf("packaged name must route to the UWP path: %+v", b.launchSpec)
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["bundle_id"] != "Microsoft.WindowsNotepad_8wekyb3d8bbwe!App" {
		t.Fatalf("bundle_id = %v", structured["bundle_id"])
	}
}

func TestLaunchApp_VerdictNoWindow(t *testing.T) {
	b := actionBackendForTest()
	b.launchPID = 42
	// No windows for the launched pid 42 (the fixture's window belongs to 7).
	c := newCoreForTest(b)
	res := callAction(t, c.startApp, startAppIn{Name: "ghost", ResolveTimeoutMs: uptr(100)})
	if res.IsError {
		t.Fatalf("no-window verdict must not be isError: %s", resultText(res))
	}
	if got := resultText(res); got != "⚠️ Launched ghost (pid 42) but no window appeared within 100 ms — the process died young or is stuck without a window (launcher stubs: list_windows(pid) later)" {
		t.Fatalf("text = %q", got)
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["ok"] != false {
		t.Fatalf("ok = %v", structured["ok"])
	}
	if _, has := structured["reason"]; !has {
		t.Fatalf("reason missing: %v", structured)
	}
}

func TestLaunchApp_VerdictSuccessAndExpectWindow(t *testing.T) {
	b := actionBackendForTest()
	b.launchPID = 7 // the fixture's window (hwnd 9) belongs to pid 7
	c := newCoreForTest(b)
	res := callAction(t, c.startApp, startAppIn{Name: "app"})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	want := "✅ Launched app (pid 7) in background.\n\nWindows:\n- \"t\" [window_id: 9]\n→ Call get_window_state(pid: 7, window_id) to inspect."
	if got := resultText(res); got != want {
		t.Fatalf("text = %q want %q", got, want)
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["ok"] != true || structured["running"] != true || structured["active"] != false {
		t.Fatalf("structured = %v", structured)
	}
	// Tier 1: the launched pid owns the window — no handoff reported.
	if structured["pid_redirected"] != false {
		t.Fatalf("pid_redirected = %v", structured["pid_redirected"])
	}
	if _, has := structured["original_pid"]; has {
		t.Fatalf("original_pid must be absent without a handoff: %v", structured)
	}

	// expect_window:true runs ONE immediate resolution pass and fails
	// honestly when nothing resolves. The old contract (ok:true + windows:[]
	// for a windowless pid) is exactly the stub-handoff blind spot this
	// tool's real-pid resolution exists to close.
	b2 := actionBackendForTest()
	b2.launchPID = 42
	c2 := newCoreForTest(b2)
	start := time.Now() // REAL-TIME: wall-clock guard — expect_window must not poll
	res2 := callAction(t, c2.startApp, startAppIn{Name: "ghost", ExpectWindow: true})
	if res2.IsError {
		t.Fatalf("expect_window miss must be a verdict, not isError: %s", resultText(res2))
	}
	structured2 := res2.StructuredContent.(map[string]any)
	if structured2["ok"] != false {
		t.Fatalf("windowless expect_window must fail honestly, got ok=%v", structured2["ok"])
	}
	if reason, _ := structured2["reason"].(string); !strings.Contains(reason, "expect_window skips the wait") {
		t.Fatalf("reason = %v", structured2["reason"])
	}
	rows2, _ := structured2["windows"].([]map[string]any)
	if len(rows2) != 0 {
		t.Fatalf("windows = %v", structured2["windows"])
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("expect_window must not poll (%v)", time.Since(start))
	}

	// expect_window:true still resolves the real owner: a window CREATED BY
	// THE LAUNCH under the pre-existing single-instance pid answers
	// immediately via tier 3, with the handoff reported. The pre-launch old
	// window (hwnd 500) keeps pid 10912 in the snapshot so tier 2 skips and
	// only the HWND-delta tier 3 can match.
	b3 := actionBackendForTest()
	b3.launchPID = 13020
	b3.windows = append(b3.windows, Window{Hwnd: 500, PID: 10912, Title: "old", OnScreen: true})
	b3.spawnWindows = append(b3.spawnWindows, Window{Hwnd: 501, PID: 10912, Title: "*Untitled - Notepad", OnScreen: true, Minimized: true})
	b3.procs = []Process{{PID: 10912, ParentPID: 4, Name: "Notepad.exe"}}
	c3 := newCoreForTest(b3)
	start = time.Now() // REAL-TIME: wall-clock guard — expect_window must not poll
	res3 := callAction(t, c3.startApp, startAppIn{Name: "notepad", ExpectWindow: true})
	if res3.IsError {
		t.Fatalf("expect_window handoff refused: %s", resultText(res3))
	}
	structured3 := res3.StructuredContent.(map[string]any)
	if structured3["ok"] != true || structured3["pid"] != uint32(10912) {
		t.Fatalf("expect_window verdict = %v", structured3)
	}
	if structured3["pid_redirected"] != true || structured3["original_pid"] != uint32(13020) {
		t.Fatalf("handoff fields = %v", structured3)
	}
	rows3, _ := structured3["windows"].([]map[string]any)
	if len(rows3) != 1 || rows3[0]["window_id"] != uint64(501) {
		t.Fatalf("windows = %v", structured3["windows"])
	}
	// The verdict rows carry the list_windows fields: app_name resolved
	// from the process list, minimized from the window state.
	if rows3[0]["app_name"] != "Notepad.exe" || rows3[0]["minimized"] != true {
		t.Fatalf("verdict row = %v, want app_name Notepad.exe and minimized true", rows3[0])
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("expect_window resolution must be immediate (%v)", time.Since(start))
	}
}

// The Win11 stub handoff measured live: the launched exe (a ~7KB
// System32\notepad.exe stub) exits windowless and a NEWLY spawned packaged
// Notepad owns the window — tier 2 resolves it via the pre-launch snapshot
// diff, skipping new windows whose identity does not match.
func TestLaunchApp_Tier2SnapshotDiff(t *testing.T) {
	b := actionBackendForTest()
	b.launchPID = 42
	b.procs = []Process{
		{PID: 200, ParentPID: 4, Name: "CalculatorApp.exe"},
		{PID: 100, ParentPID: 42, Name: "Notepad.exe"},
	}
	// z-order: the new Calculator window sits in front of the new Notepad
	// window; only the identity match may pick.
	b.spawnWindows = []Window{
		{Hwnd: 300, PID: 200, Title: "Calculator", OnScreen: true},
		{Hwnd: 200, PID: 100, Title: "Untitled - Notepad", OnScreen: true},
	}
	c := newCoreForTest(b)
	res := callAction(t, c.startApp, startAppIn{Path: `C:\Windows\System32\notepad.exe`, ResolveTimeoutMs: uptr(100)})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["pid"] != uint32(100) {
		t.Fatalf("pid = %v, want the identity-matched new owner 100", structured["pid"])
	}
	if structured["pid_redirected"] != true || structured["original_pid"] != uint32(42) {
		t.Fatalf("handoff fields = %v", structured)
	}
	rows, _ := structured["windows"].([]map[string]any)
	if len(rows) != 1 || rows[0]["window_id"] != uint64(200) {
		t.Fatalf("windows = %v", structured["windows"])
	}
	if rows[0]["pid"] != uint32(100) {
		t.Fatalf("row pid = %v, want the resolved owner 100", rows[0]["pid"])
	}
	if !strings.Contains(resultText(res), "pid redirected: launch pid 42 handed the window to pid 100") {
		t.Fatalf("text = %q", resultText(res))
	}
}

// The single-instance handoff measured live: a re-activation spawns a fresh
// pid that exits windowless while the ALREADY-RUNNING instance keeps the
// window — tier 3 resolves to the pre-existing owner.
func TestLaunchApp_Tier3SingleInstanceHandoff(t *testing.T) {
	b := actionBackendForTest()
	b.launchPID = 13020
	// Pre-launch: the existing instance's OLD window (pid 10912 pre-dates
	// the launch, HWND 500 with it). The launch hands off by creating a NEW
	// window (HWND 501) under that same pre-existing pid — the single-
	// instance handoff definition. A pre-existing HWND must never match:
	// that would hand the agent an unrelated window (the cmd.exe/console
	// mis-target class).
	b.windows = append(b.windows, Window{Hwnd: 500, PID: 10912, Title: "old", OnScreen: true})
	b.procs = []Process{{PID: 10912, ParentPID: 4, Name: "Notepad.exe"}}
	b.spawnWindows = append(b.spawnWindows, Window{Hwnd: 501, PID: 10912, Title: "*Untitled - Notepad", OnScreen: true})
	c := newCoreForTest(b)
	res := callAction(t, c.startApp, startAppIn{Name: "notepad", ResolveTimeoutMs: uptr(100)})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["pid"] != uint32(10912) {
		t.Fatalf("pid = %v, want the existing instance 10912", structured["pid"])
	}
	if structured["pid_redirected"] != true || structured["original_pid"] != uint32(13020) {
		t.Fatalf("handoff fields = %v", structured)
	}
	rows, _ := structured["windows"].([]map[string]any)
	if len(rows) != 1 || rows[0]["window_id"] != uint64(501) {
		t.Fatalf("windows = %v, want exactly the launch-created window 501", structured["windows"])
	}
}

func TestLaunchApp_UWPHostAndStubDescendants(t *testing.T) {
	// UWP: the reported pid/window is the ApplicationFrameHost frame.
	b := actionBackendForTest()
	b.launchPID = 30
	b.uwpHost = &Window{Hwnd: 77, PID: 99, Title: "frame", W: 400, H: 300, OnScreen: true}
	c := newCoreForTest(b)
	res := callAction(t, c.startApp, startAppIn{Aumid: "A!B", ResolveTimeoutMs: uptr(100)})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["pid"] != uint32(99) {
		t.Fatalf("pid = %v (want the AFH pid 99)", structured["pid"])
	}
	rows, _ := structured["windows"].([]map[string]any)
	if len(rows) != 1 || rows[0]["window_id"] != uint64(77) {
		t.Fatalf("windows = %v", structured["windows"])
	}

	// Launcher-stub: the launched pid exits windowless; a related process
	// owns the window and is reported instead.
	b2 := actionBackendForTest()
	b2.launchPID = 42
	b2.related = []uint32{43}
	b2.windows = append(b2.windows, Window{Hwnd: 55, PID: 43, Title: "real"})
	c2 := newCoreForTest(b2)
	res2 := callAction(t, c2.startApp, startAppIn{Path: `C:\x\swriter.exe`, ResolveTimeoutMs: uptr(3000)})
	structured2 := res2.StructuredContent.(map[string]any)
	if structured2["pid"] != uint32(43) {
		t.Fatalf("stub pid = %v", structured2["pid"])
	}

	// ListWindows failing degrades every rung at once: the snapshot stays
	// empty (preLaunchWindowSnapshot), the tier-2/3 scan rows stay nil
	// (allWindows), and tier 1's pidWindows is blind too — the verdict must
	// be the honest miss, with the launched pid reported unswapped.
	bErr := actionBackendForTest()
	bErr.launchPID = 42
	bErr.spawnWindows = []Window{{Hwnd: 200, PID: 100, Title: "Untitled - Notepad", OnScreen: true}}
	bErr.listWinErr = errors.New("enum failed")
	cErr := newCoreForTest(bErr)
	resErr := callAction(t, cErr.startApp, startAppIn{Path: `C:\Windows\System32\notepad.exe`, ResolveTimeoutMs: uptr(100)})
	if resErr.IsError {
		t.Fatalf("listing failure must be a verdict, not isError: %s", resultText(resErr))
	}
	structuredErr := resErr.StructuredContent.(map[string]any)
	if structuredErr["ok"] != false {
		t.Fatalf("listing failure must fail honestly, got ok=%v", structuredErr["ok"])
	}
	if reason, _ := structuredErr["reason"].(string); !strings.Contains(reason, "no window within 100 ms") {
		t.Fatalf("reason = %v", structuredErr["reason"])
	}
	if structuredErr["pid"] != uint32(42) {
		t.Fatalf("pid = %v, want the unswapped launch pid 42", structuredErr["pid"])
	}
	if _, has := structuredErr["pid_redirected"]; has {
		t.Fatalf("no swap without resolution: %v", structuredErr)
	}
	rowsErr, _ := structuredErr["windows"].([]map[string]any)
	if len(rowsErr) != 0 {
		t.Fatalf("windows = %v", structuredErr["windows"])
	}

	// procNames failing degrades the identity match to title-only: the
	// needle still resolves the new owner (tier 2) and reports the handoff.
	bNames := actionBackendForTest()
	bNames.launchPID = 42
	bNames.spawnWindows = []Window{{Hwnd: 200, PID: 100, Title: "Untitled - Notepad", OnScreen: true}}
	bNames.procErr = errors.New("enum failed")
	cNames := newCoreForTest(bNames)
	resNames := callAction(t, cNames.startApp, startAppIn{Path: `C:\Windows\System32\notepad.exe`, ResolveTimeoutMs: uptr(100)})
	if resNames.IsError {
		t.Fatalf("refused: %s", resultText(resNames))
	}
	structuredNames := resNames.StructuredContent.(map[string]any)
	if structuredNames["pid"] != uint32(100) {
		t.Fatalf("pid = %v, want the title-matched owner 100", structuredNames["pid"])
	}
	if structuredNames["pid_redirected"] != true || structuredNames["original_pid"] != uint32(42) {
		t.Fatalf("handoff fields = %v", structuredNames)
	}
	rowsNames, _ := structuredNames["windows"].([]map[string]any)
	if len(rowsNames) != 1 || rowsNames[0]["window_id"] != uint64(200) {
		t.Fatalf("windows = %v", structuredNames["windows"])
	}

	// start_minimized post-pass minimizes the resolved windows.
	b3 := actionBackendForTest()
	b3.launchPID = 7
	c3 := newCoreForTest(b3)
	res3 := callAction(t, c3.startApp, startAppIn{Name: "app", StartMinimized: true})
	if res3.IsError {
		t.Fatalf("minimized launch refused: %s", resultText(res3))
	}
	if len(b3.shownWindows) != 1 || b3.shownWindows[0] != 9 || b3.shownCmd != SW_SHOWMINNOACTIVE {
		t.Fatalf("shown = %v cmd = %d", b3.shownWindows, b3.shownCmd)
	}
}

func TestLaunchApp_ErrorsPropagate(t *testing.T) {
	b := actionBackendForTest()
	b.launchErr = errors.New("ShellExecuteExW failed")
	c := newCoreForTest(b)
	res := callAction(t, c.startApp, startAppIn{Path: `C:\x\y.exe`})
	if !res.IsError || !strings.HasPrefix(resultText(res), "Failed to launch: ShellExecuteExW failed") {
		t.Fatalf("isError=%v text=%q", res.IsError, resultText(res))
	}

	b2 := actionBackendForTest()
	b2.launchErr = errors.New("activation refused")
	c2 := newCoreForTest(b2)
	res2 := callAction(t, c2.startApp, startAppIn{Aumid: "A!B"})
	if !res2.IsError || !strings.Contains(resultText(res2), `Failed to activate packaged app "A!B"`) {
		t.Fatalf("aumid error: text=%q", resultText(res2))
	}

	// No target at all.
	b3 := actionBackendForTest()
	c3 := newCoreForTest(b3)
	res3 := callAction(t, c3.startApp, startAppIn{})
	if !res3.IsError || resultText(res3) != "Provide one of: bundle_id, name, aumid, path, or launch_path to identify the app to launch." {
		t.Fatalf("no-target: text=%q", resultText(res3))
	}
}

func TestLaunchApp_ChromiumFlagsInjected(t *testing.T) {
	b := actionBackendForTest()
	b.launchPID = 1
	c := newCoreForTest(b)
	res := callAction(t, c.startApp, startAppIn{Path: `C:\x\msedge.exe`, AdditionalArgs: []string{"--foo"}, ResolveTimeoutMs: uptr(100)})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	joined := b.launchSpec.Args
	if !strings.Contains(joined, "--disable-features=CalculateNativeWinOcclusion") ||
		!strings.Contains(joined, "--disable-backgrounding-occluded-windows") ||
		!strings.Contains(joined, "--foo") {
		t.Fatalf("args = %q", b.launchSpec.Args)
	}
}

func TestStopApp_Result(t *testing.T) {
	b := actionBackendForTest()
	c := newCoreForTest(b)
	res := callAction(t, c.stopApp, stopAppIn{PID: 42, Mode: "kill"})
	if res.IsError || resultText(res) != "✅ Terminated pid 42." {
		t.Fatalf("isError=%v text=%q", res.IsError, resultText(res))
	}
	if len(b.killed) != 1 || b.killed[0] != 42 {
		t.Fatalf("killed = %v", b.killed)
	}
	b2 := actionBackendForTest()
	c2 := newCoreForTest(b2)
	res2 := callAction(t, c2.stopApp, stopAppIn{PID: 42, Mode: "kill"})
	if res2.IsError || resultText(res2) != "✅ Terminated pid 42." {
		t.Fatalf("second kill: isError=%v text=%q", res2.IsError, resultText(res2))
	}
	if len(b2.killed) != 1 || b2.killed[0] != 42 {
		t.Fatalf("second backend killed = %v", b2.killed)
	}
	b2.killErr = errors.New("OpenProcess failed")
	res3 := callAction(t, c2.stopApp, stopAppIn{PID: 43, Mode: "kill"})
	if !res3.IsError || !strings.Contains(resultText(res3), "stop_app: OpenProcess failed") {
		t.Fatalf("kill error: text=%q", resultText(res3))
	}
}

func TestImageContentWireSingleBase64(t *testing.T) {
	img := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x01, 0x02, 0x03}
	raw, err := json.Marshal(imageContent(img, "image/png"))
	if err != nil {
		t.Fatalf("marshal image content: %v", err)
	}
	var wire struct {
		Type     string `json:"type"`
		MIMEType string `json:"mimeType"`
		Data     []byte `json:"data"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("unmarshal image wire: %v", err)
	}
	if wire.Type != "image" {
		t.Errorf("wire type = %q, want image", wire.Type)
	}
	if wire.MIMEType != "image/png" {
		t.Errorf("wire mimeType = %q, want image/png", wire.MIMEType)
	}
	if !bytes.Equal(wire.Data, img) {
		t.Errorf("wire data must decode once to the original image bytes, got %x want %x", wire.Data, img)
	}
}
