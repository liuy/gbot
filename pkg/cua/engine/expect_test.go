package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// expect_test.go pins the engine-side expect contract: the wait loop, the
// match rule (ParseQuery reuse), the structured verdict shape, and the
// per-tool wiring on get_window_state and list_windows.

// treeBackend scripts per-call WalkTree answers with a call counter.
type treeBackend struct {
	*toolBackend
	mu       sync.Mutex
	walks    int
	trees    []*Tree
	firstErr error              // only the FIRST walk fails (the transient-error fixture)
	cancel   context.CancelFunc // fired on the first walk when non-nil
}

func (b *treeBackend) WalkTree(hwnd uint64, query string, maxElements, maxDepth int, timeout time.Duration) (*Tree, error) {
	b.mu.Lock()
	b.walks++
	cancel := b.cancel
	if cancel != nil {
		b.cancel = nil
	}
	n := b.walks
	errFirst := b.firstErr != nil && n == 1
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if errFirst {
		return nil, b.firstErr
	}
	if n <= len(b.trees) {
		return b.trees[n-1], nil
	}
	return b.trees[len(b.trees)-1], nil
}

// growingWindowsBackend appends a matching window on the second ListWindows
// call when grow is set (the list_windows expect retry fixture); it always
// counts its calls.
type growingWindowsBackend struct {
	*toolBackend
	mu        sync.Mutex
	calls     int
	grow      bool
	listErr   error     // every ListWindows call fails (the expect-loop error fixture)
	listErr1  error     // only the FIRST ListWindows call fails (the transient-error fixture)
	procCalls int       // separate counter: observe lists processes before windows
	procs2    []Process // replaces the process list from the second walk on (the vanished-process fixture)
}

func (b *growingWindowsBackend) ListWindows(pid *uint32) ([]Window, error) {
	b.mu.Lock()
	b.calls++
	dob := b.grow && b.calls == 2
	errFirst := b.calls == 1 && b.listErr1 != nil
	b.mu.Unlock()
	if b.listErr != nil {
		return nil, b.listErr
	}
	if errFirst {
		return nil, b.listErr1
	}
	if dob {
		b.windows = append(b.windows, Window{Hwnd: 77, PID: 42, Title: "w", OnScreen: true})
	}
	return b.toolBackend.ListWindows(pid)
}

// ListProcesses serves procs2 from the second walk on: the pidToName map
// must be rebuilt per walk or a process that vanished between walks keeps
// naming its stale window rows.
func (b *growingWindowsBackend) ListProcesses() ([]Process, error) {
	b.mu.Lock()
	b.procCalls++
	use2 := b.procCalls >= 2 && b.procs2 != nil
	b.mu.Unlock()
	if use2 {
		return b.procs2, nil
	}
	return b.toolBackend.ListProcesses()
}

func (b *growingWindowsBackend) listCalls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func mdTree(markdown string) *Tree {
	return &Tree{Complete: true, Markdown: markdown, Nodes: []Node{{
		Index: 0, ControlType: "Button", Name: markdown, Enabled: boolPtr(true),
	}}}
}

func shrinkExpect(t *testing.T, budget, poll time.Duration) {
	t.Helper()
	prevBudget, prevPoll := expectBudget, expectPollInterval
	expectBudget, expectPollInterval = budget, poll
	t.Cleanup(func() { expectBudget, expectPollInterval = prevBudget, prevPoll })
}

// The shipped defaults are contract (the SKILL names the 3s budget and the
// 200ms cadence): pinned so a silent retune cannot slip through — every
// other test shrinks them via the seam.
func TestExpectDefaults(t *testing.T) {
	if expectBudget != 3*time.Second {
		t.Fatalf("expectBudget = %v, want the documented 3s", expectBudget)
	}
	if expectPollInterval != 200*time.Millisecond {
		t.Fatalf("expectPollInterval = %v, want the documented 200ms", expectPollInterval)
	}
}

// waitExpect's clock paths, pinned by wall-clock brackets (the poll is 20ms
// so a mutated comparison or clamp shifts the waited time out of its
// bracket — no sleeps-long-enough-to-be-flaky, no sleeps-short-enough-to-
// be-meaningless):
//   - a canceled ctx returns IMMEDIATELY (both ctx checks), well inside the
//     budget — the select's Done case too;
//   - a never-matching observation expires with waited ∈ [budget, budget+
//     poll] — the deadline comparison and the remaining<pause clamp
//     together mean the last sleep is the truncated remainder, never a
//     full poll past the deadline.
func TestWaitExpect_ClockPaths(t *testing.T) {
	shrinkExpect(t, 80*time.Millisecond, 20*time.Millisecond)
	never := func() string { return "nope" }

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	matched, waited := waitExpect(ctx, "x", never)
	if matched {
		t.Fatal("a canceled ctx must not report a match")
	}
	if waited >= 80*time.Millisecond {
		t.Fatalf("canceled ctx waited %v, want an immediate return (both ctx checks live)", waited)
	}

	matched, waited = waitExpect(context.Background(), "x", never)
	if matched {
		t.Fatal("an expired budget must not report a match")
	}
	if waited < 80*time.Millisecond || waited > 100*time.Millisecond {
		t.Fatalf("expiry waited %v, want [80ms, 100ms] — the deadline check and the truncated last sleep both live", waited)
	}
}

// TestExpectMatched_Table pins the matcher byte-for-byte on the query
// projection's semantics: case-insensitive substring, "|" alternatives,
// blank alternatives dropped, empty expect matches everything.
func TestExpectMatched_Table(t *testing.T) {
	table := []struct {
		obs, expect string
		want        bool
	}{
		{"- [3] Button \"Save\"", "Save", true},
		{"- [3] Button \"save as\"", "SAVE", true},
		{"row A", "alpha|beta", false},
		{"row beta", "alpha|beta", true},
		{"row alpha", "alpha|beta", true},
		{"a||b target", "||target", true}, // blank alternatives dropped
		{"trailing| x", "x|", true},       // trailing "|" dropped
		{"anything at all", "", true},     // empty expect matches
		{"|literal", "|", true},           // bare "|" matched literally
		{"- [0] Button B", "Save", false}, // miss
	}
	for _, row := range table {
		if got := expectMatched(row.obs, row.expect); got != row.want {
			t.Fatalf("expectMatched(%q, %q) = %v, want %v", row.obs, row.expect, got, row.want)
		}
	}
}

// A matching tree on the second walk: expect_matched true, the wait bounded
// by one poll sleep, exactly two walks, and the verdict tokens from the LAST
// walk.
func TestGetWindowStateExpect_MatchesAfterRetry(t *testing.T) {
	b := &treeBackend{toolBackend: &toolBackend{
		windows: []Window{{Hwnd: 9, PID: 7, Title: "t", OnScreen: true}},
	}}
	b.trees = []*Tree{mdTree("- [0] Button B"), mdTree("- [3] Save")}
	c := newCoreForTest(b)
	shrinkExpect(t, 400*time.Millisecond, 20*time.Millisecond)

	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 9, Expect: "Save"})
	if res.IsError {
		t.Fatalf("isError: %s", resultText(res))
	}
	m := resultStructured(t, res)
	if m["expect_matched"] != true {
		t.Fatalf("expect_matched = %v, want true", m["expect_matched"])
	}
	waited, ok := m["expect_waited_ms"].(int64)
	if !ok || waited < 1 || waited > 400 {
		t.Fatalf("expect_waited_ms = %v (%T), want int64 in [1,400]", m["expect_waited_ms"], m["expect_waited_ms"])
	}
	if _, has := m["expect_reason"]; has {
		t.Fatalf("a matched verdict carries no reason: %v", m)
	}
	if b.walks != 2 {
		t.Fatalf("WalkTree calls = %d, want exactly 2", b.walks)
	}
	// The binding comes from the LAST walk: the response carries the second
	// tree's markdown, its publish's snapshot id, and element tokens minted
	// from that id.
	if md, _ := m["tree_markdown"].(string); md != "- [3] Save" {
		t.Fatalf("tree_markdown = %q, want the last walk's tree", md)
	}
	sid, _ := m["snapshot_id"].(string)
	if sid == "" {
		t.Fatalf("no snapshot_id: %v", m)
	}
	if text := resultText(res); !strings.Contains(text, "snapshot_id="+sid) {
		t.Fatalf("text = %q, want the header to name %s", text, sid)
	}
	elements, _ := m["elements"].([]elementEntry)
	if len(elements) != 1 || !strings.HasPrefix(elements[0].ElementToken, sid+":") {
		t.Fatalf("elements = %+v, want tokens minted from %s", m["elements"], sid)
	}
	if _, ok := m["ui_tree_revision"].(uint64); !ok {
		t.Fatalf("ui_tree_revision = %v (%T), want uint64 from the last RecordRevision", m["ui_tree_revision"], m["ui_tree_revision"])
	}
	if text := resultText(res); strings.Contains(text, "⚠️") {
		t.Fatalf("matched text carries a warning: %q", text)
	}
}

// A never-matching walk: the verdict is honest (matched false, reason naming
// the expectation and the budget), the tree still travels, nothing is an
// error, and the retry actually happened.
func TestGetWindowStateExpect_Expires(t *testing.T) {
	b := &treeBackend{toolBackend: &toolBackend{
		windows: []Window{{Hwnd: 9, PID: 7, Title: "t", OnScreen: true}},
	}}
	b.trees = []*Tree{mdTree("- [0] Button B")}
	c := newCoreForTest(b)
	shrinkExpect(t, 400*time.Millisecond, 20*time.Millisecond)

	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 9, Expect: "Save"})
	if res.IsError {
		t.Fatalf("an expired expectation is an observation, not an error: %s", resultText(res))
	}
	m := resultStructured(t, res)
	if m["expect_matched"] != false {
		t.Fatalf("expect_matched = %v, want false", m["expect_matched"])
	}
	waited, ok := m["expect_waited_ms"].(int64)
	if !ok || waited < 380 || waited > 450 {
		t.Fatalf("expect_waited_ms = %v (%T), want the truncated final sleep in [380,450]", m["expect_waited_ms"], m["expect_waited_ms"])
	}
	reason, _ := m["expect_reason"].(string)
	// The budget text is waited.Round(ms) — slice jitter can shift it ±1ms,
	// so pin the shape (the spent budget itself is the [380,450] bound below).
	if !strings.HasPrefix(reason, `no match for "Save" within `) || !strings.HasSuffix(reason, "ms") {
		t.Fatalf("expect_reason = %q, want the expectation and the budget named", reason)
	}
	if text := resultText(res); !strings.Contains(text, "⚠️ expect not matched: "+reason) {
		t.Fatalf("text = %q, want the warning line", text)
	}
	// The warning is the markdown's LAST line and carries the reason spelled
	// out — a dropped reason or a truncated line must fail here.
	if text := resultText(res); !strings.HasSuffix(text, "\n⚠️ expect not matched: "+reason) {
		t.Fatalf("text = %q, want it to end with the warning line carrying %q", text, reason)
	}
	if _, has := m["tree_markdown"]; !has {
		t.Fatalf("the last tree must still travel: %v", m)
	}
	if b.walks < 2 {
		t.Fatalf("WalkTree calls = %d, want the retry to have happened", b.walks)
	}
}

// A walk error inside the retry is transient: the first walk fails, the
// second matches, and the remembered error must have been cleared — a stale
// walkErr would turn the matched verdict into a surface error.
func TestGetWindowStateExpect_TransientWalkError(t *testing.T) {
	boom := errors.New("transient walk failure")
	b := &treeBackend{toolBackend: &toolBackend{
		windows: []Window{{Hwnd: 9, PID: 7, Title: "t", OnScreen: true}},
	}, firstErr: boom}
	b.trees = []*Tree{mdTree("- [0] Button B"), mdTree("- [3] Save")}
	c := newCoreForTest(b)
	shrinkExpect(t, 400*time.Millisecond, 20*time.Millisecond)

	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 9, Expect: "Save"})
	if res.IsError {
		t.Fatalf("a transient first-walk error must not mask a later match: %s", resultText(res))
	}
	m := resultStructured(t, res)
	if m["expect_matched"] != true {
		t.Fatalf("expect_matched = %v, want true — the matching walk must clear the remembered error", m["expect_matched"])
	}
	if md, _ := m["tree_markdown"].(string); md != "- [3] Save" {
		t.Fatalf("tree_markdown = %q, want the matching walk's tree", md)
	}
	if b.walks != 2 {
		t.Fatalf("WalkTree calls = %d, want exactly 2", b.walks)
	}
}

// A ctx cancelled mid-wait returns promptly, unmatched, without a busy loop.
func TestGetWindowStateExpect_ContextCancel(t *testing.T) {
	b := &treeBackend{toolBackend: &toolBackend{
		windows: []Window{{Hwnd: 9, PID: 7, Title: "t", OnScreen: true}},
	}}
	b.trees = []*Tree{mdTree("- [0] Button B")}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	b.cancel = cancel
	c := newCoreForTest(b)
	shrinkExpect(t, 10*time.Second, 20*time.Millisecond)

	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, _, _ := c.getWindowState(ctx, nil, getWindowStateIn{PID: 7, WindowID: 9, Expect: "Save"})
		done <- res
	}()
	select {
	case res := <-done:
		m := resultStructured(t, res)
		if m["expect_matched"] != false {
			t.Fatalf("expect_matched = %v, want false on a cancelled wait", m["expect_matched"])
		}
	case <-time.After(time.Second):
		t.Fatal("the cancelled wait did not return within 1s — waitExpect ignores ctx")
	}
	if b.walks > 2 {
		t.Fatalf("WalkTree calls = %d, want a small count (no busy loop past the cancel)", b.walks)
	}
}

// expect without the accessibility tree is a plain argument error: there is
// nothing to match against.
func TestGetWindowStateExpect_RequiresTree(t *testing.T) {
	b := &treeBackend{toolBackend: &toolBackend{
		windows: []Window{{Hwnd: 9, PID: 7, Title: "t", OnScreen: true}},
	}}
	c := newCoreForTest(b)
	no := false
	res, _, _ := c.getWindowState(context.Background(), nil,
		getWindowStateIn{PID: 7, WindowID: 9, Expect: "Save", IncludeAccessibilityTree: &no})
	if !res.IsError {
		t.Fatalf("expect with include_accessibility_tree:false must be an error, got %+v", res)
	}
	if text := wantError(t, res); !strings.Contains(text, "expect requires the accessibility tree") {
		t.Fatalf("error text = %q, want the tree requirement", text)
	}
}

// The expect loop's error path: enumeration failures inside the retry are
// tolerated (transient), but when the FINAL observation errors the call
// surfaces it (isError) with the cause verbatim — an expired expectation
// must not mask a broken enumeration.
func TestListWindowsExpect_ObserveError(t *testing.T) {
	boom := errors.New("enumeration exploded")
	b := &growingWindowsBackend{toolBackend: &toolBackend{
		windows: []Window{{Hwnd: 9, PID: 7, Title: "t", OnScreen: true}},
		procs:   []Process{{PID: 7, Name: "App.exe"}},
	}, listErr: boom}
	c := newCoreForTest(b)
	shrinkExpect(t, 300*time.Millisecond, 20*time.Millisecond)
	res, _, _ := c.listWindows(context.Background(), nil, listWindowsIn{Expect: "Ghost"})
	if !res.IsError {
		t.Fatalf("a failed enumeration inside the expect loop must error, got: %s", resultText(res))
	}
	if txt := resultText(res); !strings.Contains(txt, "enumeration exploded") {
		t.Fatalf("error text = %q, want the underlying cause verbatim", txt)
	}
	if b.listCalls() < 2 {
		t.Fatalf("ListWindows calls = %d, want the transient-error retries to have happened", b.listCalls())
	}
}

// The tree expect loop's error path: walk failures inside the retry are
// tolerated (transient), but when the FINAL walk errors the call surfaces
// it (isError) with the cause verbatim — an expired expectation must not
// mask a broken walk.
func TestGetWindowStateExpect_WalkError(t *testing.T) {
	boom := errors.New("walk exploded")
	b := &toolBackend{
		windows: []Window{{Hwnd: 9, PID: 7, Title: "t", OnScreen: true}},
		treeErr: boom,
	}
	c := newCoreForTest(b)
	shrinkExpect(t, 300*time.Millisecond, 20*time.Millisecond)
	res, _, _ := c.getWindowState(context.Background(), nil, getWindowStateIn{PID: 7, WindowID: 9, Expect: "Save"})
	if !res.IsError {
		t.Fatalf("a failed final walk must error, got: %s", resultText(res))
	}
	if txt := resultText(res); !strings.Contains(txt, "walk exploded") {
		t.Fatalf("error text = %q, want the underlying cause verbatim", txt)
	}
}

// list_windows runs the same contract over the row text (app_name + " "
// + title): a row appearing on the second listing matches; a never-matching
// list expires honestly and still returns the rows.
func TestListWindowsExpect_MatchAndExpire(t *testing.T) {
	t.Run("match", func(t *testing.T) {
		b := &growingWindowsBackend{toolBackend: &toolBackend{
			windows: []Window{{Hwnd: 9, PID: 7, Title: "t", OnScreen: true}},
			procs:   []Process{{PID: 7, Name: "App.exe"}, {PID: 42, Name: "Ghost.exe"}},
		}, grow: true}
		c := newCoreForTest(b)
		shrinkExpect(t, 400*time.Millisecond, 20*time.Millisecond)
		res, _, _ := c.listWindows(context.Background(), nil, listWindowsIn{Expect: "Ghost"})
		if res.IsError {
			t.Fatalf("isError: %s", resultText(res))
		}
		m := resultStructured(t, res)
		if m["expect_matched"] != true {
			t.Fatalf("expect_matched = %v, want true", m["expect_matched"])
		}
		waited, ok := m["expect_waited_ms"].(int64)
		if !ok || waited < 1 || waited > 400 {
			t.Fatalf("expect_waited_ms = %v (%T), want int64 in [1,400]", m["expect_waited_ms"], m["expect_waited_ms"])
		}
		rows, _ := m["windows"].([]windowRow)
		if len(rows) != 2 || rows[1].Title != "w" || rows[1].PID != 42 || rows[1].AppName != "Ghost.exe" {
			t.Fatalf("rows = %+v, want the matched row last with its app name", m["windows"])
		}
		if b.listCalls() != 2 {
			t.Fatalf("ListWindows calls = %d, want exactly 2", b.listCalls())
		}
	})
	t.Run("expire", func(t *testing.T) {
		// The Ghost process vanishes after the first walk while its window
		// row stays: the per-walk pidToName rebuild must drop the stale
		// name — a carried-over map would keep matching "Ghost" forever.
		b := &growingWindowsBackend{toolBackend: &toolBackend{
			windows: []Window{{Hwnd: 9, PID: 7, Title: "t", OnScreen: true}},
			procs:   []Process{{PID: 7, Name: "App.exe"}, {PID: 42, Name: "Ghost.exe"}},
		}, grow: true, procs2: []Process{{PID: 7, Name: "App.exe"}}}
		c := newCoreForTest(b)
		shrinkExpect(t, 300*time.Millisecond, 20*time.Millisecond)
		res, _, _ := c.listWindows(context.Background(), nil, listWindowsIn{Expect: "Ghost"})
		if res.IsError {
			t.Fatalf("an expired expectation is an observation, not an error: %s", resultText(res))
		}
		m := resultStructured(t, res)
		if m["expect_matched"] != false {
			t.Fatalf("expect_matched = %v, want false — the vanished process must not name its row", m["expect_matched"])
		}
		waited, ok := m["expect_waited_ms"].(int64)
		if !ok || waited < 300 || waited > 350 {
			t.Fatalf("expect_waited_ms = %v (%T), want the truncated final sleep in [300,350]", m["expect_waited_ms"], m["expect_waited_ms"])
		}
		// The reason quotes the expectation (%q) and names the spent budget:
		// the waited slice jitters ±1ms, so pin the shape through "within ".
		reason, _ := m["expect_reason"].(string)
		if !strings.HasPrefix(reason, `no match for "Ghost" within `) || !strings.HasSuffix(reason, "ms") {
			t.Fatalf("expect_reason = %q, want the quoted expectation and the budget named", reason)
		}
		rows, _ := m["windows"].([]windowRow)
		if len(rows) != 2 || rows[0].AppName != "App.exe" || rows[1].Title != "w" ||
			rows[1].PID != 42 || rows[1].AppName != "" {
			t.Fatalf("rows = %+v, want the last walk's rows with the vanished pid's app name empty", m["windows"])
		}
		if text := resultText(res); !strings.Contains(text, "⚠️ expect not matched:") {
			t.Fatalf("text = %q, want the warning line", text)
		}
		if b.listCalls() < 2 {
			t.Fatalf("ListWindows calls = %d, want the retry to have happened", b.listCalls())
		}
	})
	t.Run("transient error then match", func(t *testing.T) {
		boom := errors.New("transient enumeration hiccup")
		b := &growingWindowsBackend{toolBackend: &toolBackend{
			windows: []Window{{Hwnd: 9, PID: 7, Title: "t", OnScreen: true}},
			procs:   []Process{{PID: 7, Name: "App.exe"}, {PID: 42, Name: "Ghost.exe"}},
		}, grow: true, listErr1: boom}
		c := newCoreForTest(b)
		shrinkExpect(t, 400*time.Millisecond, 20*time.Millisecond)
		res, _, _ := c.listWindows(context.Background(), nil, listWindowsIn{Expect: "Ghost"})
		if res.IsError {
			t.Fatalf("a transient first-walk error must not mask a later match: %s", resultText(res))
		}
		m := resultStructured(t, res)
		if m["expect_matched"] != true {
			t.Fatalf("expect_matched = %v, want true — the matching walk must clear the remembered error", m["expect_matched"])
		}
		rows, _ := m["windows"].([]windowRow)
		if len(rows) != 2 || rows[1].Title != "w" || rows[1].AppName != "Ghost.exe" {
			t.Fatalf("rows = %+v, want the matching walk's rows", m["windows"])
		}
		if b.listCalls() != 2 {
			t.Fatalf("ListWindows calls = %d, want exactly 2", b.listCalls())
		}
	})
}

// The start budget default is 10000 ms (was 20000): a windowless launch's
// miss reason names it. The wait itself is shrunk — the real default would
// cost the full windowless-launch wait per test run (and per mutant).
func TestStartBudget(t *testing.T) {
	if defaultResolveBudget != 10000*time.Millisecond {
		t.Fatalf("defaultResolveBudget = %v, want the documented 10000 ms", defaultResolveBudget)
	}
	prev := defaultResolveBudget
	defaultResolveBudget = 50 * time.Millisecond
	t.Cleanup(func() { defaultResolveBudget = prev })
	b := actionBackendForTest()
	b.launchPID = 42
	c := newCoreForTest(b)
	res := callAction(t, c.startApp, startAppIn{Path: `C:\x\notepad.exe`})
	if res.IsError {
		t.Fatalf("isError: %s", resultText(res))
	}
	m := resultStructured(t, res)
	if m["ok"] != false {
		t.Fatalf("windowless launch must miss honestly: %v", m)
	}
	if reason, _ := m["reason"].(string); !strings.Contains(reason, "within 50 ms") {
		t.Fatalf("reason = %q, want the shrunk budget named", reason)
	}
}
