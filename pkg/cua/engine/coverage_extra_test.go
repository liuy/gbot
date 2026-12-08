package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Coverage completion: every stub method, the remaining pure branches, and
// the helper paths the main tables do not reach.

func TestStubBackend_AllMethodsRefuse(t *testing.T) {
	b := NewStubBackend()
	// Value-shaped members.
	if pid, ok := b.WindowOwnerPID(1); ok || pid != 0 {
		t.Fatalf("WindowOwnerPID = %d %v", pid, ok)
	}
	if cls := b.ClassName(1); cls != "" {
		t.Fatalf("ClassName = %q", cls)
	}
	if b.IsIconic(1) {
		t.Fatal("IsIconic = true")
	}
	if w, ok := b.ResolveUWPHostWindow(1); ok || w != (Window{}) {
		t.Fatalf("ResolveUWPHostWindow = %v %v", w, ok)
	}
	if got := b.RelatedProcesses(1); got != nil {
		t.Fatalf("RelatedProcesses = %v", got)
	}
	b.RestoreForeground(1, 2) // returns without spawning; nothing to assert but the non-block
	if x, y, ok := b.WindowCaptureOrigin(1); ok || x != 0 || y != 0 {
		t.Fatalf("WindowCaptureOrigin = %d %d %v", x, y, ok)
	}
}

func TestSetDefaultBackend(t *testing.T) {
	prev := defaultBackendFn
	defer func() { defaultBackendFn = prev }()
	SetDefaultBackend(func() Backend { return stubBackend{} })
	if defaultBackendFn == nil {
		t.Fatal("SetDefaultBackend must store the constructor")
	}
	b := defaultBackendFn()
	if _, err := b.ListProcesses(); err == nil {
		t.Fatal("the registered constructor must produce a working backend")
	}
	// New's nil option resolves through it.
	srv, closeFn, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if srv == nil || closeFn == nil {
		t.Fatal("New must return the server and close func")
	}
	if err := closeFn(); err != nil {
		t.Fatalf("close = %v", err)
	}
}

func TestRefusalResult_RevisionFields(t *testing.T) {
	rr := &RevisionRefusal{
		Refusal:    Refusal{Code: "stale_revision", Message: "refused"},
		Reason:     "changed",
		Expected:   7,
		Current:    9,
		HasCurrent: true,
	}
	res := refusalResult(rr)
	if !res.IsError {
		t.Fatal("isError")
	}
	structured := res.StructuredContent.(map[string]any)
	ref := structured["refusal"].(map[string]any)
	if ref["reason"] != "changed" || ref["expected"] != uint64(7) || ref["current"] != uint64(9) {
		t.Fatalf("revision fields = %v", ref)
	}
	if structured["code"] != "stale_revision" {
		t.Fatalf("code = %v", structured["code"])
	}
	// The typed refusal converts through refuse() too.
	if got := refuse(rr); got == nil {
		t.Fatal("refuse must dispatch RevisionRefusal")
	}
	// A missing current marshals null.
	rr2 := &RevisionRefusal{Refusal: Refusal{Code: "stale_revision", Message: "m"}, Reason: "no_revision", Expected: 1}
	res2 := refusalResult(rr2)
	ref2 := res2.StructuredContent.(map[string]any)["refusal"].(map[string]any)
	if cur, has := ref2["current"]; !has || cur != nil {
		t.Fatalf("current = %v %v", cur, has)
	}
	if got := refuse(errors.New("plain")); got != nil {
		t.Fatalf("plain error = %v", got)
	}
	// A plain Refusal keeps the two-field shape.
	res3 := refusalResult(&Refusal{Code: "x", Message: "m3"})
	ref3 := res3.StructuredContent.(map[string]any)["refusal"].(map[string]any)
	if ref3["code"] != "x" || ref3["message"] != "m3" {
		t.Fatalf("plain refusal = %v", ref3)
	}
	if _, has := ref3["reason"]; has {
		t.Fatal("plain refusal must not carry revision fields")
	}
}

func TestControlTypeName_FullTable(t *testing.T) {
	want := map[int32]string{
		50000: "Button", 50001: "Calendar", 50002: "CheckBox", 50003: "ComboBox",
		50004: "Edit", 50005: "Hyperlink", 50006: "Image", 50007: "ListItem",
		50008: "List", 50009: "Menu", 50010: "MenuBar", 50011: "MenuItem",
		50012: "ProgressBar", 50013: "RadioButton", 50014: "ScrollBar",
		50015: "Slider", 50016: "Spinner", 50017: "StatusBar", 50018: "Tab",
		50019: "TabItem", 50020: "Text", 50021: "ToolBar", 50022: "ToolTip",
		50023: "Tree", 50024: "TreeItem", 50025: "Custom", 50026: "Group",
		50027: "Thumb", 50028: "DataGrid", 50029: "DataItem", 50030: "Document",
		50031: "SplitButton", 50032: "Window", 50033: "Pane", 50034: "Header",
		50035: "HeaderItem", 50036: "Table", 50037: "TitleBar", 50038: "Separator",
		50039: "SemanticZoom", 50040: "AppBar",
	}
	for id, name := range want {
		if got := ControlTypeName(id); got != name {
			t.Fatalf("ControlTypeName(%d) = %q, want %q", id, got, name)
		}
	}
	for _, id := range []int32{-1, 0, 49999, 50041, 60000} {
		if got := ControlTypeName(id); got != "Unknown" {
			t.Fatalf("ControlTypeName(%d) = %q, want Unknown", id, got)
		}
	}
}

func TestRenderLines(t *testing.T) {
	got := RenderLines([]WalkRow{{Depth: 0, Row: "- [0] W"}, {Depth: 1, Row: "- [1] B"}})
	if got != "- [0] W\n  - [1] B\n" {
		t.Fatalf("render = %q", got)
	}
	if got := RenderLines(nil); got != "" {
		t.Fatalf("empty = %q", got)
	}
}

func TestImageDimensionLimits_Resolve(t *testing.T) {
	cases := []ImageDimensionLimits{
		{Configured: 1568, MaxImageDimension: -1},                           // configured default
		{Configured: 1568, LegacyMaxDimension: 800, MaxImageDimension: -1},  // legacy caps
		{Configured: 1568, LegacyMaxDimension: 2000, MaxImageDimension: -1}, // configured tighter wins
		{Configured: 1568, MaxImageDimension: 0},                            // 0 = native
		{Configured: 1568, MaxImageDimension: 3000},                         // canonical override
	}
	want := []int{1568, 800, 1568, 0, 3000}
	for i, c := range cases {
		if got := c.Resolve(); got != want[i] {
			t.Fatalf("case %d: resolve = %d, want %d", i, got, want[i])
		}
	}
}

func TestOwnerChainReachesTarget_OverSixtyFourHops(t *testing.T) {
	// An owner chain that never reaches the target exhausts the hop budget.
	got := OwnerChainReachesTarget(1, 1000, func(hwnd uint64) (uint64, bool) {
		return hwnd + 1, true
	})
	if got {
		t.Fatal("a 64-hop chain that never reaches must be denied")
	}
}

func TestDescendants_CycleSafe(t *testing.T) {
	// A parent cycle must not loop forever; the dedup keeps each pid once.
	processes := []Process{
		{PID: 10, ParentPID: 11, Name: "a"},
		{PID: 11, ParentPID: 10, Name: "b"},
		{PID: 12, ParentPID: 10, Name: "c"},
	}
	got := DescendantsFromProcesses(10, processes)
	if len(got) != 3 || got[0] != 10 {
		t.Fatalf("cycle descendants = %v", got)
	}
}

func TestParseToken_EdgeShapes(t *testing.T) {
	// Overlong row index rejected.
	if _, _, ok := ParseToken("s00000001:1234567890123456789"); ok {
		t.Fatal("overlong index must reject")
	}
	if _, _, ok := ParseToken("s00000001:"); ok {
		t.Fatal("empty index must reject")
	}
	// Uppercase hex parses.
	if id, _, ok := ParseToken("s0000ABCD:1"); !ok || id != 0xABCD {
		t.Fatalf("uppercase hex = %d %v", id, ok)
	}
	// Empty token is not digits.
	if isAllDigits("") {
		t.Fatal("empty is not digits")
	}
	// The generic malformed message path (non-digit, non-bare-row).
	_, _, _, ref := NewStore().Resolve(1, "zz:1", 2)
	if ref == nil || !contains(ref.Message, "has invalid format") {
		t.Fatalf("generic refusal = %v", ref)
	}
}

func TestParseSnapshotHandle_BadHex(t *testing.T) {
	if _, ok := ParseSnapshotHandle("s0000000g"); ok {
		t.Fatal("bad hex must reject")
	}
}

func TestStore_RefreshScreenshotMissing(t *testing.T) {
	s := NewStore()
	// No lane for the pid.
	if _, ok := s.RefreshScreenshot(7, 100, 1, 0, 0, 0, 0); ok {
		t.Fatal("missing pid must not refresh")
	}
	// Lane exists, window does not.
	s.Publish(7, 1, fakeTree(1), 1.0, 0, 0, 0, 0)
	if _, ok := s.RefreshScreenshot(7, 100, 1, 0, 0, 0, 0); ok {
		t.Fatal("missing window must not refresh")
	}
	// Snapshot without elements (screenshot-only publish).
	s.Publish(7, 100, nil, 1.0, 0, 0, 0, 0)
	if _, ok := s.RefreshScreenshot(7, 100, 1, 0, 0, 0, 0); ok {
		t.Fatal("element-less snapshot must not refresh")
	}
	// Retired lookup misses.
	if s.Retired(99999) {
		t.Fatal("unknown id must not be retired")
	}
}

func TestStore_ReleaseAllReleasesElements(t *testing.T) {
	s := NewStore()
	el := &fakeElem{}
	s.Publish(7, 100, &Tree{Nodes: []Node{{Index: 0, Element: Element(el)}}}, 1.0, 0, 0, 0, 0)
	s.ReleaseAll()
	if el.released != 1 {
		t.Fatalf("released = %d, want 1", el.released)
	}
	if _, ok := s.SnapshotFor(7, 100); ok {
		t.Fatal("lanes must be empty after ReleaseAll")
	}
	// Idempotent.
	s.ReleaseAll()
}

func TestCropToJPEG_BadPNG(t *testing.T) {
	if _, err := CropToJPEG([]byte("not a png"), 0, 0, 10, 10, 500); err == nil {
		t.Fatal("bad png must error")
	}
}

func TestCropToJPEG_ClampsHigh(t *testing.T) {
	src := encodeTestPNG(100, 100)
	// A crop whose padded bounds exceed the image clamps at both ends:
	// (90,90)-(100,100) with 20% padding → (88,88)-(100,100).
	crop, err := CropToJPEG(src, 90, 90, 100, 100, 500)
	if err != nil || crop.OutW != 12 || crop.OutH != 12 || crop.OriginX != 88 || crop.OriginY != 88 {
		t.Fatalf("high clamp = %+v %v", crop, err)
	}
	// Downscale rounding keeps at least 1px of height.
	crop, err = CropToJPEG(src, 0, 0, 60, 1, 20)
	if err != nil || crop.OutW != 20 || crop.OutH < 1 {
		t.Fatalf("thin crop = %+v %v", crop, err)
	}
}

func TestResizePNGIfNeeded_BadPNG(t *testing.T) {
	if _, err := ResizePNGIfNeeded([]byte("junk"), 100); err == nil {
		t.Fatal("bad png must error")
	}
}

func TestPNGDimensions_BadData(t *testing.T) {
	if _, _, err := PNGDimensions(nil); err == nil {
		t.Fatal("nil png must error")
	}
}

func TestIsMostlyBlackBGRA_TinyBuffers(t *testing.T) {
	if !IsMostlyBlackBGRA([]byte{1, 2, 3}) {
		t.Fatal("sub-16-byte buffers report black")
	}
	if !IsMostlyBlackBGRA(make([]byte, 16)) {
		t.Fatal("all-zero 4px frame is black")
	}
}

func TestPointInWindowBounds_Miss(t *testing.T) {
	b := &toolBackend{windows: []Window{{Hwnd: 1, PID: 1, X: 0, Y: 0, W: 10, H: 10}}}
	if pointInWindowBounds(b, 1, 10, 5) {
		t.Fatal("x == right is outside")
	}
	if pointInWindowBounds(b, 1, 5, 10) {
		t.Fatal("y == bottom is outside")
	}
	if pointInWindowBounds(b, 99, 5, 5) {
		t.Fatal("unknown hwnd is outside")
	}
}

func TestNewCloseReleasesAndCancels(t *testing.T) {
	b := &toolBackend{}
	srv, closeFn, err := New(Options{Backend: b})
	if err != nil || srv == nil {
		t.Fatalf("New = %v", err)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("close = %v", err)
	}
	// The core's ctx is cancelled: a second close is a no-op, not a panic.
	if err := closeFn(); err != nil {
		t.Fatalf("second close = %v", err)
	}
	// New without any default backend resolves to the stub.
	prev := defaultBackendFn
	defaultBackendFn = nil
	defer func() { defaultBackendFn = prev }()
	srv2, close2, err := New(Options{})
	if err != nil || srv2 == nil {
		t.Fatalf("New(stub) = %v", err)
	}
	_ = close2
	_ = time.Second
}

func TestFormatNodeLine_HelpAttr(t *testing.T) {
	n := testNode(3, "Button", "Go")
	n.HelpText = "tooltip"
	if got, want := FormatNodeLine(n), `- [3] Button "Go" [help=tooltip]`; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestGetWindowState_WalkErrorRefuses(t *testing.T) {
	b, c := gwsBackend()
	b.treeErr = &Refusal{Code: "unsupported_platform", Message: "gbot-cua drives Windows desktops only"}
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	wantRefusal(t, res, "unsupported_platform")
}

func TestGetWindowState_MissingCaptureOrigin(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(800, 600, 0), W: 800, H: 600}
	b.originOK = false
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	if res.IsError {
		t.Fatalf("error: %s", resultText(res))
	}
	elements := resultStructured(t, res)["elements"].([]elementEntry)
	// No origin → the screenshot frame maps from (0,0).
	if elements[0].ScreenshotFrame == nil || elements[0].ScreenshotFrame.X != 120-0 {
		t.Fatalf("screenshot_frame = %+v", elements[0].ScreenshotFrame)
	}
}

func TestBuildElementEntry_WebContentAndNoRect(t *testing.T) {
	n := &Node{Index: 4, ControlType: "Button", Name: "B", InWebContent: true, ParentIndex: -1}
	e, ok := buildElementEntry(n, 3)
	if !ok || !e.InWebContent || e.Frame != nil || e.ParentIndex != nil {
		t.Fatalf("entry = %+v ok=%v", e, ok)
	}
}

func TestGetDesktopState_EncodeError(t *testing.T) {
	b := &toolBackend{}
	b.capture = Image{Pix: []byte{1, 2, 3}, W: 10, H: 10}
	c := newCoreForTest(b)
	res, _, _ := c.getDesktopState(context.Background(), nil, getDesktopStateIn{})
	if got := wantError(t, res); !strings.Contains(got, "Desktop screenshot failed") {
		t.Fatalf("err = %q", got)
	}
}

func TestZoom_EncodeError(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(800, 600, 0), W: 800, H: 600}
	if _, _, err := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10}); err != nil {
		t.Fatalf("prime: %v", err)
	}
	// A second capture with a short buffer fails the PNG encode.
	b.capture = Image{Pix: []byte{1}, W: 800, H: 600}
	res, _, _ := c.zoom(context.Background(), nil, zoomIn{PID: 7, WindowID: 0x10, X1: 0, Y1: 0, X2: 10, Y2: 10})
	if got := wantError(t, res); !strings.HasPrefix(got, "Zoom failed:") {
		t.Fatalf("err = %q", got)
	}
}

func TestListWindows_ProcessErrorRefuses(t *testing.T) {
	b := &toolBackend{procErr: errors.New("snapshot failed")}
	c := newCoreForTest(b)
	res, _, _ := c.listWindows(context.Background(), nil, listWindowsIn{})
	if got := wantError(t, res); got != "snapshot failed" {
		t.Fatalf("err = %q", got)
	}
	// The enumeration never ran past the failed process table.
	if strings.Join(b.calls, ",") != "ListProcesses" {
		t.Fatalf("backend called: %v", b.calls)
	}
}

func TestListWindows_ListErrorRefuses(t *testing.T) {
	b := &toolBackend{listWinErr: errors.New("enum failed")}
	c := newCoreForTest(b)
	res, _, _ := c.listWindows(context.Background(), nil, listWindowsIn{})
	if got := wantError(t, res); got != "enum failed" {
		t.Fatalf("err = %q", got)
	}
	// bring_to_front's auto-resolve surfaces the same error.
	res, _, _ = c.bringToFront(context.Background(), nil, bringToFrontIn{PID: 7})
	if got := wantError(t, res); got != "enum failed" {
		t.Fatalf("wrapped = %q", got)
	}
	if res.StructuredContent != nil {
		t.Fatalf("a backend error is a plain isError, not a refusal envelope: %v", res.StructuredContent)
	}
}

func TestListApps_ProcessErrorRefuses(t *testing.T) {
	b := &toolBackend{procErr: errors.New("snapshot failed")}
	c := newCoreForTest(b)
	res, _, _ := c.listApps(context.Background(), nil, listAppsIn{})
	if got := wantError(t, res); got != "snapshot failed" {
		t.Fatalf("err = %q", got)
	}
}

func TestPlanChunks_ClampsMaxToTwo(t *testing.T) {
	// plan_chunks clamps max to ≥2 (upstream max.max(2)).
	got := PlanChunks(textKinds(5), 1)
	for _, r := range got {
		if r[1]-r[0] > 2 {
			t.Fatalf("chunk %v exceeds the clamped max", r)
		}
	}
	if got[0] != [2]int{0, 2} {
		t.Fatalf("first chunk = %v", got[0])
	}
}

func TestResizePNGIfNeeded_CorruptPixelData(t *testing.T) {
	// Valid IHDR, truncated body: DecodeConfig passes, Decode fails.
	src := encodeTestPNG(100, 100)
	if _, _, err := PNGDimensions(src[:40]); err != nil {
		t.Fatalf("truncated header must still parse: %v", err)
	}
	if _, err := ResizePNGIfNeeded(src[:40], 50); err == nil {
		t.Fatal("truncated pixel data must error the resize")
	}
}

func TestListApps_ListAndInstallErrorRefuse(t *testing.T) {
	b := &toolBackend{listWinErr: errors.New("enum failed")}
	c := newCoreForTest(b)
	res, _, _ := c.listApps(context.Background(), nil, listAppsIn{})
	if got := wantError(t, res); got != "enum failed" {
		t.Fatalf("err = %q", got)
	}
	// The Start Menu scan's failure surfaces after the running set resolved.
	b2 := &toolBackend{installErr: errors.New("start menu failed")}
	b2.windows = []Window{{Hwnd: 1, PID: 1, Title: "x"}}
	c2 := newCoreForTest(b2)
	res, _, _ = c2.listApps(context.Background(), nil, listAppsIn{})
	if got := wantError(t, res); got != "start menu failed" {
		t.Fatalf("err = %q", got)
	}
	if !strings.Contains(strings.Join(b2.calls, ","), "ListInstalledApps") {
		t.Fatalf("calls = %v", b2.calls)
	}
}

func TestGetWindowState_ExplicitCaps(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(800, 600, 0), W: 800, H: 600}
	maxE, maxD := 42, 7
	if _, _, err := c.getWindowState(context.Background(), nil, getWindowStateIn{
		PID: 7, WindowID: 0x10, MaxElements: &maxE, MaxDepth: &maxD,
	}); err != nil {
		t.Fatalf("err = %v", err)
	}
	for _, call := range b.calls {
		if strings.HasPrefix(call, "WalkTree") {
			if !strings.Contains(call, ",42,7,") {
				t.Fatalf("caps not passed: %q", call)
			}
			return
		}
	}
	t.Fatalf("no WalkTree call in %v", b.calls)
}

func TestGetWindowState_ScreenshotOnlyPublishReplaces(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(800, 600, 0), W: 800, H: 600}
	// A window whose snapshot has no elements: the screenshot-only read
	// cannot refresh in place and publishes a new one, replacing the old.
	b.tree = &Tree{Complete: true, Markdown: "(empty)"}
	if _, _, err := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10}); err != nil {
		t.Fatalf("prime: %v", err)
	}
	snap, _ := c.store.SnapshotFor(7, 0x10)
	no := false
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10, IncludeAccessibilityTree: &no})
	structured := resultStructured(t, res)
	if structured["snapshot_id"] == nil || structured["screenshot_refreshed_snapshot"] != nil {
		t.Fatalf("element-less refresh = %v", structured)
	}
	invalidated := structured["invalidated_snapshot_ids"].([]string)
	if len(invalidated) != 1 || invalidated[0] != FormatSnapshotID(snap.ID) {
		t.Fatalf("invalidated = %v, want [%s]", invalidated, FormatSnapshotID(snap.ID))
	}
	found := false
	for _, txt := range resultTexts(res) {
		if strings.HasPrefix(txt, "Invalidated snapshots s") {
			found = true
		}
	}
	if !found {
		t.Fatalf("invalidation text missing in %q", resultTexts(res))
	}
}

func TestGetWindowState_NoContent(t *testing.T) {
	b, c := gwsBackend()
	b.captureErr = errors.New("GetDC failed")
	no := false
	// Capture-only + capture failure: the response still carries the
	// "screenshot unavailable" text block, so it is not the empty-content
	// error (that arm is defensively unreachable here, mirroring upstream).
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10, IncludeAccessibilityTree: &no})
	if res.IsError {
		t.Fatalf("capture failure rides the structured error: %q", resultTexts(res))
	}
	structured := resultStructured(t, res)
	if structured["screenshot_error"] != "GetDC failed" {
		t.Fatalf("screenshot_error = %v", structured["screenshot_error"])
	}
	if structured["snapshot_id"] != nil {
		t.Fatalf("a capture-only read without a prior snapshot publishes none: %v", structured["snapshot_id"])
	}
}

func TestBuildElementEntry_LabelFallbacks(t *testing.T) {
	byID := &Node{Index: 1, ControlType: "Button", AutomationID: "btn1", ParentIndex: -1}
	e, ok := buildElementEntry(byID, 1)
	if !ok || e.Label != "btn1" {
		t.Fatalf("automation-id label = %+v", e)
	}
	byHelp := &Node{Index: 2, ControlType: "Button", HelpText: "press me", ParentIndex: -1}
	e, ok = buildElementEntry(byHelp, 1)
	if !ok || e.Label != "press me" {
		t.Fatalf("help label = %+v", e)
	}
}

func TestZoom_CaptureError(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(800, 600, 0), W: 800, H: 600}
	if _, _, err := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10}); err != nil {
		t.Fatalf("prime: %v", err)
	}
	b.captureErr = errors.New("PrintWindow failed")
	res, _, _ := c.zoom(context.Background(), nil, zoomIn{PID: 7, WindowID: 0x10, X1: 0, Y1: 0, X2: 10, Y2: 10})
	if got := wantError(t, res); got != "Zoom failed: PrintWindow failed" {
		t.Fatalf("err = %q", got)
	}
}

func TestClampI64Arms(t *testing.T) {
	if got := clampI64(-5, 0, 65535); got != 0 {
		t.Fatalf("lo arm = %d", got)
	}
	if got := clampI64(70000, 0, 65535); got != 65535 {
		t.Fatalf("hi arm = %d", got)
	}
	if got := clampI64(50, 0, 65535); got != 50 {
		t.Fatalf("pass-through = %d", got)
	}
}

func TestFilterRows_NilChainSlotsSkip(t *testing.T) {
	// A matching row at depth 2 behind a depth gap: the chain's gap slot is
	// nil and is skipped without emitting.
	walked := rowsOf([][2]any{
		{0, "- [0] Window \"W\""},
		{2, "- [2] Button \"Apply\""},
	})
	tree, _ := FilterRows(walked, ParseQuery("apply"), 1<<30)
	want := "- [0] Window \"W\"\n    - [2] Button \"Apply\"\n"
	if tree != want {
		t.Fatalf("tree = %q, want %q", tree, want)
	}
}

func TestTruncationNote_UnknownReasonVerbatim(t *testing.T) {
	note := TruncationNote("weird_cut", 1000, 1, 2)
	if !strings.HasPrefix(note, "⚠️ PARTIAL TREE: weird_cut after 1 node(s)") {
		t.Fatalf("note = %q", note)
	}
}

func TestWalkState_MarkIncomplete(t *testing.T) {
	state := NewWalkState(NodesOnly(10), 25)
	state.MarkIncomplete()
	if state.Complete {
		t.Fatal("MarkIncomplete must clear completeness")
	}
}
