package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// tools_window_mutants_test.go pins get_window_state / bring_to_front / zoom
// behavior the package mutation run left standing. The kills lean
// on the same fixtures as backend_test.go (gwsBackend, toolBackend) and
// expect_test.go (treeBackend, mdTree); the spy work lives here only where no
// existing fixture can observe the mutation.

// ── documented magnitudes ────────────────────────────────────────────────────

// The backstop grace, the walker's screenshot cap and the timeout clamp are
// load-bearing magnitudes: each is pinned at its exact value.
func TestGws_DocumentedMagnitudes(t *testing.T) {
	if UIAWalkBackstopGrace != 500*time.Millisecond {
		t.Fatalf("UIAWalkBackstopGrace = %v, want exactly 500ms", UIAWalkBackstopGrace)
	}
	if DefaultMaxImageDimension != 1568 {
		t.Fatalf("DefaultMaxImageDimension = %d, want 1568", DefaultMaxImageDimension)
	}
	if got := ResolveTimeoutMs(nil); got != 1000 {
		t.Fatalf("ResolveTimeoutMs(nil) = %d, want the 1000 default", got)
	}
	for _, row := range []struct{ in, want uint64 }{{99, 100}, {100, 100}, {101, 101}, {120000, 120000}, {120001, 120000}} {
		v := int(row.in)
		if got := ResolveTimeoutMs(&v); got != row.want {
			t.Fatalf("ResolveTimeoutMs(%d) = %d, want %d", row.in, got, row.want)
		}
	}
}

// ── app name selection ───────────────────────────────────────────────────────

// The process listing can carry several rows per pid (main + helpers): the
// FIRST matching row names the app, so a scan that runs past its hit must be
// observable against a second same-pid row.
func TestGws_AppNameIsFirstMatchingProcess(t *testing.T) {
	b := &toolBackend{}
	b.windows = []Window{{Hwnd: 0x10, PID: 7, Title: "Doc", OnScreen: true}}
	b.procs = []Process{{PID: 7, Name: "first.exe"}, {PID: 8, Name: "other.exe"}, {PID: 7, Name: "second.exe"}}
	b.tree = mdTree("- [0] Button B")
	b.capture = Image{Pix: bgraFill(10, 10, 32), W: 10, H: 10}
	c := newCoreForTest(b)
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	if got := resultStructured(t, res)["app_name"]; got != "first.exe" {
		t.Fatalf("app_name = %v, want the first same-pid row", got)
	}
}

// ── the include flags ────────────────────────────────────────────────────────

// An EXPLICIT true must behave like the omitted default: a tree read returns
// rows, a screenshot read returns the image. A flag read that only honors the
// nil case silently disables explicitly requested data.
func TestGws_ExplicitTrueFlagsCarry(t *testing.T) {
	t.Run("explicit tree with screenshot off", func(t *testing.T) {
		b, c := gwsBackend()
		b.capture = Image{Pix: bgraFill(800, 600, 32), W: 800, H: 600}
		yes, no := true, false
		res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{
			PID: 7, WindowID: 0x10, IncludeAccessibilityTree: &yes, IncludeScreenshot: &no,
		})
		if res.IsError {
			t.Fatalf("tree-only read refused: %s", resultText(res))
		}
		structured := resultStructured(t, res)
		elements, _ := structured["elements"].([]elementEntry)
		if len(elements) != 3 {
			t.Fatalf("elements = %d, want the explicitly requested tree walked", len(elements))
		}
		if images := resultImages(res); images != 0 {
			t.Fatalf("image blocks = %d, want none with include_screenshot:false", images)
		}
		if _, has := structured["screenshot_error"]; has {
			t.Fatalf("screenshot_error = %v, a skipped screenshot is not an error", structured["screenshot_error"])
		}
	})
	t.Run("explicit screenshot with tree", func(t *testing.T) {
		b, c := gwsBackend()
		b.capture = Image{Pix: bgraFill(800, 600, 32), W: 800, H: 600}
		yes := true
		res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{
			PID: 7, WindowID: 0x10, IncludeScreenshot: &yes,
		})
		if res.IsError {
			t.Fatalf("refused: %s", resultText(res))
		}
		if images := resultImages(res); images != 1 {
			t.Fatalf("image blocks = %d, want the explicitly requested screenshot", images)
		}
	})
}

// ── the default dimension cap ────────────────────────────────────────────────

// Without a per-call override the screenshot is downscaled to the walker's
// 1568 cap — the cap comes from the configured default (not from an implicit
// 0/native or a lost MaxImageDimension sentinel), and the delivered ratio
// fields ride along.
func TestGws_DefaultCapDownsizesAndReportsRatio(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(2000, 1000, 32), W: 2000, H: 1000}
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	structured := resultStructured(t, res)
	if structured["screenshot_width"] != 1568 || structured["screenshot_height"] != 784 {
		t.Fatalf("delivered = %v x %v, want the 1568 cap applied",
			structured["screenshot_width"], structured["screenshot_height"])
	}
	if structured["frame_scale"] != float64(1568)/float64(2000) {
		t.Fatalf("frame_scale = %v, want delivered/native", structured["frame_scale"])
	}
	if structured["screenshot_original_width"] != 2000 {
		t.Fatalf("screenshot_original_width = %v, want the captured width",
			structured["screenshot_original_width"])
	}
}

// ── screenshot pipeline error paths ──────────────────────────────────────────

// An encode failure must surface ITS OWN error text: a swallowed encode error
// falls through to the resize step and gets misattributed to it.
func TestGws_EncodeErrorSurfacesVerbatim(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: []byte{1, 2, 3}, W: 10, H: 10}
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	if res.IsError {
		t.Fatalf("an encode failure rides the tree: %s", resultText(res))
	}
	structured := resultStructured(t, res)
	if structured["screenshot_error"] != "bgra buffer is 3 bytes, want 400 for 10x10" {
		t.Fatalf("screenshot_error = %v, want the encode error verbatim", structured["screenshot_error"])
	}
	found := false
	for _, txt := range resultTexts(res) {
		if txt == "screenshot unavailable: bgra buffer is 3 bytes, want 400 for 10x10" {
			found = true
		}
	}
	if !found {
		t.Fatalf("unavailable text missing in %q", resultTexts(res))
	}
	if images := resultImages(res); images != 0 {
		t.Fatalf("image blocks = %d, want none on an encode failure", images)
	}
	// A swallowed encode error must not publish a frame either: the read's
	// scale stays 0 (nativeW/screenshotW would divide by screenshotW == 0).
	snap, ok := c.store.SnapshotFor(7, 0x10)
	if !ok {
		t.Fatal("no snapshot published for window 0x10")
	}
	if snap.Frame != nil {
		t.Fatalf("an encode-failed read published frame %+v, want none", snap.Frame)
	}
}

// ── the happy read's full payload ────────────────────────────────────────────

// One read asserts every field the run left unpinned: identity keys, the full
// window bounds, the frame note, the element's frame and screenshot_frame in
// all four components, the published frame's pixels, and the absence of the
// screenshot-only refresh fields on a tree read.
func TestGws_HappyReadFullPayload(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(800, 600, 32), W: 800, H: 600}
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	structured := resultStructured(t, res)
	if structured["window_id"] != uint64(0x10) || structured["pid"] != uint32(7) {
		t.Fatalf("identity = %v %v, want the request's window and pid",
			structured["window_id"], structured["pid"])
	}
	bounds, _ := structured["window_bounds"].(map[string]any)
	if bounds["x"] != int32(100) || bounds["y"] != int32(200) || bounds["width"] != int32(800) || bounds["height"] != int32(600) {
		t.Fatalf("window_bounds = %v, want all four components", bounds)
	}
	if structured["frame_note"] != WindowFrameNote {
		t.Fatalf("frame_note = %v, want the window-frame note verbatim", structured["frame_note"])
	}
	elements := structured["elements"].([]elementEntry)
	if elements[0].Frame == nil || elements[0].Frame.X != 120 || elements[0].Frame.Y != 240 ||
		elements[0].Frame.W != 60 || elements[0].Frame.H != 40 {
		t.Fatalf("frame = %+v, want the screen rectangle 120,240 60x40", elements[0].Frame)
	}
	// Origin (101,201), delivered/native = 1: (120-101, 240-201) at size 60x40.
	sf := elements[0].ScreenshotFrame
	if sf == nil || sf.X != 19 || sf.Y != 39 || sf.W != 60 || sf.H != 40 {
		t.Fatalf("screenshot_frame = %+v, want 19,39 60x40", sf)
	}
	// The password row carries no rect: it must get no screenshot frame.
	if elements[2].ScreenshotFrame != nil {
		t.Fatalf("rect-less row grew a screenshot_frame: %+v", elements[2].ScreenshotFrame)
	}
	snap, ok := c.store.SnapshotFor(7, 0x10)
	if !ok || snap.Frame == nil {
		t.Fatalf("published frame = %+v %v", snap.Frame, ok)
	}
	if snap.Frame.Scale != 1 || snap.Frame.W != 800 || snap.Frame.H != 600 ||
		snap.Frame.NativeW != 800 || snap.Frame.NativeH != 600 {
		t.Fatalf("frame = %+v, want the capture at scale 1", snap.Frame)
	}
	if _, has := structured["screenshot_refreshed_snapshot"]; has {
		t.Fatal("a tree read must not carry the screenshot-only refresh flag")
	}
	for _, txt := range resultTexts(res) {
		if strings.Contains(txt, "Screenshot only") {
			t.Fatalf("a tree read carries screenshot-only text: %q", txt)
		}
	}
}

// A one-pixel capture still yields scale 1: the frame publishes with real
// dimensions and the element rectangles map onto the delivered image.
func TestGws_OnePixelCaptureKeepsScaleAndFrames(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(1, 1, 32), W: 1, H: 1}
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	structured := resultStructured(t, res)
	if structured["screenshot_width"] != 1 || structured["screenshot_height"] != 1 {
		t.Fatalf("delivered = %v x %v, want the 1px capture verbatim",
			structured["screenshot_width"], structured["screenshot_height"])
	}
	elements := structured["elements"].([]elementEntry)
	if elements[0].ScreenshotFrame == nil {
		t.Fatalf("screenshot_frame = %+v, want it mapped at scale 1", elements[0].ScreenshotFrame)
	}
	snap, ok := c.store.SnapshotFor(7, 0x10)
	if !ok {
		t.Fatal("no snapshot published for window 0x10")
	}
	if snap.Frame == nil || snap.Frame.Scale != 1 {
		t.Fatalf("published frame = %+v, want scale 1", snap.Frame)
	}
}

// The capture origin is the delivered image's map origin on BOTH axes: an
// unmapped origin must read as (0,0), not as ±1 on either axis.
func TestGws_MissingOriginMapsFromZero(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(800, 600, 32), W: 800, H: 600}
	b.originOK = false
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	elements := resultStructured(t, res)["elements"].([]elementEntry)
	sf := elements[0].ScreenshotFrame
	if sf == nil || sf.X != 120 || sf.Y != 240 {
		t.Fatalf("screenshot_frame = %+v, want 120,240 from origin (0,0)", sf)
	}
}

// ── invalidation bookkeeping ─────────────────────────────────────────────────

// Filling the 64-pid table and reading a 65th pid evicts the OLDEST pid's
// whole lane in one publish: both of its snapshot ids must reach
// invalidated_snapshot_ids, each on its own loop iteration.
func TestGws_PidCapEvictionListsEveryReplacedID(t *testing.T) {
	b := &toolBackend{}
	b.tree = mdTree("- [0] Button B")
	b.capture = Image{Pix: bgraFill(10, 10, 32), W: 10, H: 10}
	c := newCoreForTest(b)
	// pid 1 owns two windows; pids 2..64 one each.
	wins := []Window{{Hwnd: 0x10, PID: 1}, {Hwnd: 0x11, PID: 1}}
	for pid := uint32(2); pid <= 64; pid++ {
		wins = append(wins, Window{Hwnd: uint64(pid) * 0x100, PID: pid})
	}
	wins = append(wins, Window{Hwnd: 0x4100, PID: 65})
	b.windows = wins

	if _, _, err := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 1, WindowID: 0x10}); err != nil {
		t.Fatalf("pid1 w1: %v", err)
	}
	first, _ := c.store.SnapshotFor(1, 0x10)
	if _, _, err := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 1, WindowID: 0x11}); err != nil {
		t.Fatalf("pid1 w2: %v", err)
	}
	second, _ := c.store.SnapshotFor(1, 0x11)
	for pid := uint32(2); pid <= 64; pid++ {
		if _, _, err := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: pid, WindowID: uint64(pid) * 0x100}); err != nil {
			t.Fatalf("pid%d: %v", pid, err)
		}
	}
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 65, WindowID: 0x4100})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	invalidated, ok := resultStructured(t, res)["invalidated_snapshot_ids"].([]string)
	if !ok {
		t.Fatal("invalidated_snapshot_ids missing")
	}
	want := []string{FormatSnapshotID(first.ID), FormatSnapshotID(second.ID)}
	if len(invalidated) != 2 || invalidated[0] != want[0] || invalidated[1] != want[1] {
		t.Fatalf("invalidated = %v, want the evicted lane %v", invalidated, want)
	}
}

// ── the screenshot-only refresh's frame guard ────────────────────────────────

// The refresh branch requires the read to actually HAVE a screenshot: a
// frameless read (failed encode) must neither refresh nor corrupt the primed
// frame, while a 1px window (nativeW == 1) must still count as a real
// refresh.
func TestGws_ScreenshotOnlyRefreshKeepsPrimedFrame(t *testing.T) {
	t.Run("a frameless read neither refreshes nor corrupts", func(t *testing.T) {
		b, c := gwsBackend()
		b.capture = Image{Pix: bgraFill(800, 600, 32), W: 800, H: 600}
		if _, _, err := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10}); err != nil {
			t.Fatalf("prime: %v", err)
		}
		b.capture = Image{Pix: []byte{1, 2, 3}, W: 800, H: 600}
		no := false
		res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10, IncludeAccessibilityTree: &no})
		structured := resultStructured(t, res)
		if structured["screenshot_error"] == nil {
			t.Fatalf("screenshot_error = %v, want the encode failure surfaced", structured["screenshot_error"])
		}
		if structured["screenshot_refreshed_snapshot"] != nil {
			t.Fatal("a frameless read must not report a refresh")
		}
		snap, ok := c.store.SnapshotFor(7, 0x10)
		if !ok {
			t.Fatal("no snapshot published for window 0x10")
		}
		if snap.Frame == nil || snap.Frame.Scale != 1 || snap.Frame.W != 800 {
			t.Fatalf("frame after failed refresh = %+v, want the primed 800-wide scale 1", snap.Frame)
		}
	})
	t.Run("one-pixel refresh is still a refresh", func(t *testing.T) {
		b, c := gwsBackend()
		b.capture = Image{Pix: bgraFill(1, 1, 32), W: 1, H: 1}
		if _, _, err := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10}); err != nil {
			t.Fatalf("prime: %v", err)
		}
		no := false
		res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10, IncludeAccessibilityTree: &no})
		structured := resultStructured(t, res)
		if structured["screenshot_refreshed_snapshot"] != true {
			t.Fatalf("refresh flag = %v, want a 1px window's frame refreshed", structured["screenshot_refreshed_snapshot"])
		}
		snap, ok := c.store.SnapshotFor(7, 0x10)
		if !ok {
			t.Fatal("no snapshot published for window 0x10")
		}
		if snap.Frame == nil || snap.Frame.Scale != 1 || snap.Frame.W != 1 {
			t.Fatalf("refreshed frame = %+v, want 1px at scale 1", snap.Frame)
		}
	})
}

// ── the view key separates views ─────────────────────────────────────────────

// The revision ledger's ViewKey is (query, max_elements, max_depth): a first
// read of a DIFFERENT view keeps the window's revision even when its rows
// changed. A cleared key field collides with the first view and would move
// the revision on the row change.
func TestGws_ViewKeyFieldsSeparateViews(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(800, 600, 32), W: 800, H: 600}
	res, _, err := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10})
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	rev1 := resultStructured(t, res)["ui_tree_revision"].(uint64)

	changed := "- [0] Button \"Changed\"\n"
	original := b.tree.Markdown
	me := 100
	md := 5
	for _, row := range []struct {
		name string
		in   getWindowStateIn
	}{
		{"query", getWindowStateIn{PID: 7, WindowID: 0x10, Query: "Changed"}},
		{"max_elements", getWindowStateIn{PID: 7, WindowID: 0x10, MaxElements: &me}},
		{"max_depth", getWindowStateIn{PID: 7, WindowID: 0x10, MaxDepth: &md}},
	} {
		b.tree.Markdown = changed
		res, _, err := c.getWindowState(context.Background(), nil, row.in)
		if err != nil {
			t.Fatalf("%s read: %v", row.name, err)
		}
		if got := resultStructured(t, res)["ui_tree_revision"].(uint64); got != rev1 {
			t.Fatalf("%s: a different view's first read moved the revision %d → %d", row.name, rev1, got)
		}
		b.tree.Markdown = original
	}
}

// ── the expired-expect response shape ────────────────────────────────────────

// An expired expectation still answers with the full response: header first,
// the walked tree beneath it, the warning line last. The warning must not
// REPLACE the markdown.
func TestGws_ExpiredExpectKeepsHeaderAndTree(t *testing.T) {
	b := &treeBackend{toolBackend: &toolBackend{
		windows: []Window{{Hwnd: 9, PID: 7, Title: "t", OnScreen: true}},
	}}
	b.trees = []*Tree{mdTree("- [0] Button B")}
	c := newCoreForTest(b)
	shrinkExpect(t, 400*time.Millisecond, 20*time.Millisecond)
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 9, Expect: "Save"})
	if res.IsError {
		t.Fatalf("refused: %s", resultText(res))
	}
	text := resultText(res)
	if !strings.HasPrefix(text, "window_id=9 pid=7 elements=1 snapshot_id=") {
		t.Fatalf("text = %q, want the header first", text)
	}
	if !strings.Contains(text, "- [0] Button B") {
		t.Fatalf("text = %q, want the walked tree", text)
	}
	if !strings.Contains(text, "⚠️ expect not matched: no match for \"Save\" within") {
		t.Fatalf("text = %q, want the warning line carrying the reason", text)
	}
	// The warning is APPENDED: the tree renders before it.
	treeAt := strings.Index(text, "- [0] Button B")
	warnAt := strings.Index(text, "⚠️")
	if treeAt < 0 || warnAt < treeAt {
		t.Fatalf("text = %q, want the tree before the warning", text)
	}
}

// ── bring_to_front refusal payload ───────────────────────────────────────────

// The foreground_unavailable refusal names the caller's pid and the window it
// targeted, not just the z-order outcome.
func TestBringToFront_RefusalNamesTarget(t *testing.T) {
	b := &toolBackend{}
	b.windows = []Window{{Hwnd: 0x10, PID: 7, Title: "Doc"}}
	b.bring = BringResult{PrevFG: 0x99, NowFG: 0x55, Raised: true}
	c := newCoreForTest(b)
	res, _, _ := c.bringToFront(context.Background(), nil, bringToFrontIn{PID: 7})
	wantError(t, res)
	structured := resultStructured(t, res)
	if structured["pid"] != uint32(7) || structured["window_id"] != uint64(0x10) {
		t.Fatalf("target fields = %v %v, want pid 7 window 0x10",
			structured["pid"], structured["window_id"])
	}
}

// A backend BringToFront failure rides the result with its cause intact: the
// text names the failure and errors.Is still finds the original error.
func TestBringToFront_BackendErrorStaysWrapped(t *testing.T) {
	b := &toolBackend{}
	b.windows = []Window{{Hwnd: 1, PID: 7}}
	b.bringErr = errors.New("hwnd 0x1 is not a valid window")
	c := newCoreForTest(b)
	res, _, _ := c.bringToFront(context.Background(), nil, bringToFrontIn{PID: 7})
	if got := wantError(t, res); got != "bring_to_front: hwnd 0x1 is not a valid window" {
		t.Fatalf("text = %q", got)
	}
	if !errors.Is(res.GetError(), b.bringErr) {
		t.Fatal("the wrapped backend error must stay errors.Is-able through the result")
	}
}

// ── zoom validation and scaling ──────────────────────────────────────────────

// Degenerate (zero-area) and inverted regions are refusals: the equality
// boundary belongs to the refusal, and each conjunct must independently
// reject its own inverted axis.
func TestZoom_DegenerateAndInvertedRegionsRefuse(t *testing.T) {
	_, c := zoomSetup(t)
	for _, row := range []struct {
		name string
		in   zoomIn
	}{
		{"x2 == x1", zoomIn{PID: 7, WindowID: 0x10, X1: 50, Y1: 10, X2: 50, Y2: 60}},
		{"y2 == y1", zoomIn{PID: 7, WindowID: 0x10, X1: 10, Y1: 60, X2: 110, Y2: 60}},
		{"x inverted", zoomIn{PID: 7, WindowID: 0x10, X1: 50, Y1: 10, X2: 40, Y2: 60}},
		{"y inverted", zoomIn{PID: 7, WindowID: 0x10, X1: 10, Y1: 60, X2: 110, Y2: 10}},
	} {
		res, _, _ := c.zoom(context.Background(), nil, row.in)
		if got := wantError(t, res); got != "Invalid region: x2 must be > x1 and y2 must be > y1." {
			t.Fatalf("%s = %q, want the region refusal", row.name, got)
		}
	}
}

// A 500-px-wide region is the acceptance boundary (allowed, and delivered at
// the 500 cap), a region far from the origin scales by its edges not their
// sum, and the too-wide message reports the region's width — not the sum of
// the coordinates.
func TestZoom_WidthBoundaryAndWidthMath(t *testing.T) {
	_, c := zoomSetup(t)
	res, _, _ := c.zoom(context.Background(), nil, zoomIn{PID: 7, WindowID: 0x10, X1: 0, Y1: 0, X2: 500, Y2: 100})
	if res.IsError {
		t.Fatalf("a 500px region must pass: %s", resultText(res))
	}
	structured := resultStructured(t, res)
	if structured["width"] != 500 {
		t.Fatalf("width = %v, want the padded crop delivered at the cap", structured["width"])
	}
	res, _, _ = c.zoom(context.Background(), nil, zoomIn{PID: 7, WindowID: 0x10, X1: 300, Y1: 0, X2: 400, Y2: 100})
	if res.IsError {
		t.Fatalf("a 100px region at offset 300 must pass: %s", resultText(res))
	}
	res, _, _ = c.zoom(context.Background(), nil, zoomIn{PID: 7, WindowID: 0x10, X1: 1, Y1: 0, X2: 502, Y2: 100})
	if got := wantError(t, res); got != "Zoom region too wide: 501 px > 500 px max. Use a narrower region (max 500 px in scaled-image coordinates)." {
		t.Fatalf("too-wide text = %q, want the region width 501", got)
	}
}

// A lane whose latest read had no screenshot (Frame nil) refuses the zoom up
// front: the pixel tools have no coordinate space to scale into.
func TestZoom_FramelessLaneRefuses(t *testing.T) {
	b, c := gwsBackend()
	b.captureErr = errors.New("GetDC failed")
	if _, _, err := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10}); err != nil {
		t.Fatalf("prime: %v", err)
	}
	res, _, _ := c.zoom(context.Background(), nil, zoomIn{PID: 7, WindowID: 0x10, X1: 0, Y1: 0, X2: 10, Y2: 10})
	wantRefusal(t, res, "screenshot_context_missing")
}

// The zoom's encode failure keeps the encode error's own wording and its
// cause: a swallowed encode error resurfaces misattributed as a crop decode
// failure, and a %v-ified message drops the cause from the error chain.
func TestZoom_EncodeErrorSurfacesVerbatim(t *testing.T) {
	b, c := zoomSetup(t)
	b.capture = Image{Pix: []byte{1}, W: 800, H: 600}
	res, _, _ := c.zoom(context.Background(), nil, zoomIn{PID: 7, WindowID: 0x10, X1: 0, Y1: 0, X2: 10, Y2: 10})
	if got := wantError(t, res); got != "Zoom failed: bgra buffer is 1 bytes, want 1920000 for 800x600" {
		t.Fatalf("err = %q, want the encode error verbatim", got)
	}
	if errors.Unwrap(res.GetError()) == nil {
		t.Fatal("the encode error's cause must stay reachable via errors.Unwrap")
	}

	// A capture failure after the context is primed keeps its cause too.
	b2, c2 := zoomSetup(t)
	sentinel := errors.New("GetDC failed")
	b2.captureErr = sentinel
	res, _, _ = c2.zoom(context.Background(), nil, zoomIn{PID: 7, WindowID: 0x10, X1: 0, Y1: 0, X2: 10, Y2: 10})
	if got := wantError(t, res); got != "Zoom failed: GetDC failed" {
		t.Fatalf("capture-failure err = %q, want the capture error verbatim", got)
	}
	if !errors.Is(res.GetError(), sentinel) {
		t.Fatal("the capture error's cause must stay errors.Is-able through the result")
	}
}

// The zoom scales the caller's delivered-image coordinates by the stored
// ratio on BOTH axes and records the padded crop's origin: an unscaled or
// summed corner shifts the crop, and a cleared zoom context loses the
// origin the caller needs to map zoom pixels back to the window.
func TestZoom_ScalesByStoredRatioAndRecordsCropOrigin(t *testing.T) {
	b, c := gwsBackend()
	b.capture = Image{Pix: bgraFill(800, 600, 64), W: 800, H: 600}
	maxDim := 400 // delivered 400x300 of native 800x600 → stored scale 2
	if _, _, err := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 0x10, MaxImageDimension: &maxDim}); err != nil {
		t.Fatalf("prime: %v", err)
	}
	// (100,100)-(200,150) delivered = (200,200)-(400,300) native; 20% pad
	// → crop (160,180)-(440,320), 280x140, under the 500 cap.
	res, _, _ := c.zoom(context.Background(), nil, zoomIn{PID: 7, WindowID: 0x10, X1: 100, Y1: 100, X2: 200, Y2: 150})
	if res.IsError {
		t.Fatalf("zoom refused: %s", resultText(res))
	}
	structured := resultStructured(t, res)
	if structured["width"] != 280 || structured["height"] != 140 {
		t.Fatalf("crop = %v x %v, want the padded native crop 280x140",
			structured["width"], structured["height"])
	}
	z := zoomContextOf(t, c)
	if z.OriginX != 160 || z.OriginY != 180 || z.ScaleInv != 1 {
		t.Fatalf("zoom ctx = %+v, want origin 160,180 at scale_inv 1", z)
	}
}

// ── element entry copies ─────────────────────────────────────────────────────

// Selected rides the entry beside Enabled and IsPassword: each state pointer
// must survive the mapping independently. A node with an empty-but-non-nil
// Actions slice maps to NO actions field (the > 0 guard, not just non-nil).
func TestBuildElementEntry_StatePointersCopied(t *testing.T) {
	enabled, selected, password := true, false, true
	n := &Node{Index: 5, ControlType: "Edit", Name: "pw", ParentIndex: -1,
		Enabled: &enabled, Selected: &selected, IsPassword: &password}
	e, ok := buildElementEntry(n, 2)
	if !ok {
		t.Fatal("indexed row must map")
	}
	if e.Enabled == nil || !*e.Enabled || e.Selected == nil || *e.Selected || e.IsPassword == nil || !*e.IsPassword {
		t.Fatalf("state = %v %v %v, want the node's own pointers' values",
			e.Enabled, e.Selected, e.IsPassword)
	}
	if e.Actions != nil {
		t.Fatalf("actions = %v, want no actions field for an actionless node", e.Actions)
	}
	empty := []string{}
	e2, ok := buildElementEntry(&Node{Index: 6, ControlType: "Button", ParentIndex: -1, Actions: empty}, 2)
	if !ok {
		t.Fatal("indexed row must map")
	}
	if e2.Actions != nil {
		t.Fatalf("actions = %v, want nil for an empty action slice", e2.Actions)
	}
}
