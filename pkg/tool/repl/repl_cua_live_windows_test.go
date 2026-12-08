//go:build windows

package repl

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/liuy/gbot/pkg/cua/engine"
	// The blank import runs the windows backend's init (SetDefaultBackend):
	// without it engine.New(Options{}) falls back to the stub and every
	// launch answers "drives Windows desktops only".
	_ "github.com/liuy/gbot/pkg/cua/engine/backend"
	cuarouter "github.com/liuy/gbot/pkg/cua/router"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// repl_cua_live_windows_test.go runs the cua global against the REAL engine
// (in-process, real windows backend) and the deterministic testapp. The
// orchestrator's runner stages bin\testapp-*.exe next to the test binary
// (scripts/test-windows.sh recipe); the test never stages anything itself.
// It doubles as the A/B latency probe: tree()/vision() ×10 through the
// in-process MCP host functions (A) vs a raw in-memory MCP client session
// driving the same engine (B), medians logged for the image out-of-band
// sink decision.

// findStagedTestapp returns the staged per-run testapp exe. A stale SMB
// handle on the staged original survives a process kill, so the run copies
// it before starting.
func findStagedTestapp(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(exe))
	if err != nil {
		t.Fatalf("readdir %s: %v", filepath.Dir(exe), err)
	}
	for _, e := range entries {
		if n := e.Name(); strings.HasPrefix(n, "testapp-") && strings.HasSuffix(n, ".exe") {
			return filepath.Join(filepath.Dir(exe), n)
		}
	}
	t.Skipf("no testapp-*.exe staged in %s — the live rows run on the win11 guest only", filepath.Dir(exe))
	return ""
}

// startTestapp copies the staged exe to a per-run %TEMP% name and starts it;
// the kill is the test's cleanup.
func startTestapp(t *testing.T, staged string) string {
	t.Helper()
	// Kill every leftover instance first: a wedged zombie would pass the
	// title match and hang every call into it.
	_ = exec.Command("powershell", "-NoProfile", "-Command",
		`Get-Process -Name 'testapp*','gbot-cua-testapp*' -ErrorAction SilentlyContinue | Stop-Process -Force`).Run()
	time.Sleep(500 * time.Millisecond) // REAL-TIME: let the kills land
	dst := filepath.Join(os.TempDir(), fmt.Sprintf("testapp-%d-live.exe", time.Now().UnixNano()))
	if out, err := exec.Command("cmd", "/c", "copy", "/y", staged, dst).CombinedOutput(); err != nil {
		t.Fatalf("copy testapp to temp: %v (%s)", err, out)
	}
	cmd := exec.Command(dst)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start testapp: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return dst
}

// liveCua bundles the real in-process engine, the host functions over it and
// the raw client session the A/B rows dial through.
type liveCua struct {
	sess   *Session
	client *mcp.ClientSession
}

func newLiveCua(t *testing.T) *liveCua {
	t.Helper()
	srv, closeFn, err := engine.New(engine.Options{})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = closeFn() })
	host := cuarouter.NewHost(cuarouter.HostOptions{
		LocalEngine: func() (*mcp.Server, func() error, error) { return srv, closeFn, nil },
	})
	t.Cleanup(host.Close)
	SetCuaHost(host)
	t.Cleanup(func() { SetCuaHost(nil) })
	sess, err := NewSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })

	// B: a raw in-memory client session over the same engine — no hostfunc
	// layer, identical transport shape.
	mem1, mem2 := mcp.NewInMemoryTransports()
	runCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Run(runCtx, mem2)
	}()
	t.Cleanup(func() { <-done })
	client, err := mcp.NewClient(&mcp.Implementation{Name: "ab", Version: "0"}, nil).Connect(context.Background(), mem1, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return &liveCua{sess: sess, client: client}
}

// execOK runs code whose promises must all fulfil; a rejection fails the
// test with the reported output.
func (lc *liveCua) execOK(t *testing.T, code string) string {
	t.Helper()
	out, _, err := lc.sess.Execute(context.Background(), code, "", nil, 0, nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if strings.Contains(out, "JS Error") {
		t.Fatalf("code rejected:\n%s", out)
	}
	return out
}

// linesOf pulls "KEY value" lines out of Execute output.
func linesOf(out, key string) string {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, key+" ") {
			return strings.TrimPrefix(line, key+" ")
		}
	}
	return ""
}

func toNum(t *testing.T, s string) float64 {
	t.Helper()
	var v float64
	if _, err := fmt.Sscanf(s, "%g", &v); err != nil {
		t.Fatalf("number %q: %v", s, err)
	}
	return v
}

// launchTestapp drives d.start through the cua global and returns the
// launched pid and its window id, gated by the ghost probe: a Windows ghost
// window answers WM_NULL and still enumerates with the dead process's pid
// (fresh run 2026-12-09 08:46: the e2e adopted ghost pid=6444 through exactly
// the WM_NULL/pid ladder, then every real interaction hit the dead thread and
// one stuck call burned the flow's repl Execute budget). The acquired row
// must walk the fixture's signature rows (Button + Edit) within a bounded
// budget before it is adopted; a ghost dies with its process tree and the
// launch path (stage + d.start path-form, proven PASS) runs again — once,
// a second ghost verdict fails the test with the evidence.
func (lc *liveCua) launchTestapp(t *testing.T, exe string) (float64, float64) {
	t.Helper()
	for round := 0; ; round++ {
		pid, wid := lc.launchTestappOnce(t, exe)
		if lc.fixtureSemanticProbe(t, pid, wid) {
			return pid, wid
		}
		t.Logf("fixture: ghost window pid=%g window_id=%g killed (semantic probe failed)", pid, wid)
		killOut, killErr := exec.Command("taskkill", "/PID", strconv.FormatUint(uint64(pid), 10), "/T", "/F").CombinedOutput()
		t.Logf("fixture: taskkill /PID %g /T /F: err=%v out=%s", pid, killErr, string(killOut))
		if round > 0 {
			t.Fatalf("fixture: the fresh relaunch also failed the semantic probe (pid=%g window_id=%g) — "+
				"two consecutive ghost acquisitions are an environment failure the flow must not walk into", pid, wid)
		}
		exe = startTestapp(t, findStagedTestapp(t))
	}
}

// launchTestappOnce performs the launch itself. The windows() row probe is
// bounded (5 × 2s, the e2e fixture's poll shape): Win32 window registration
// can lag the launch verdict on this guest (live 2026-12-08: windows() missed
// the launched pid on its first answer).
func (lc *liveCua) launchTestappOnce(t *testing.T, exe string) (float64, float64) {
	t.Helper()
	out := lc.execOK(t, fmt.Sprintf(`
		const d = await cua.connect();
		if (d.name !== "local" || d.host !== "in-process") throw new Error("handle identity: " + JSON.stringify(d));
		const verdict = await d.start(%q);
		if (verdict.ok !== true || !verdict.pid) throw new Error("launch verdict: " + JSON.stringify(verdict));
		console.log("PID " + verdict.pid);
		let row = null;
		for (let i = 0; i < 5 && !row; i++) {
			if (i > 0) await new Promise(r => setTimeout(r, 2000));
			row = (await d.windows()).find(w => w.pid === verdict.pid);
		}
		if (!row) throw new Error("windows() missed the launched pid after 5 probes: " + JSON.stringify(await d.windows()));
		console.log("WID " + row.window_id);
		globalThis.d = d;
	`, exe))
	pid, wid := linesOf(out, "PID"), linesOf(out, "WID")
	if pid == "" || wid == "" {
		t.Fatalf("launch flow output = %q", out)
	}
	return toNum(t, pid), toNum(t, wid)
}

// cuaLiveProbeBudget bounds the ghost-gate probe: a live fixture walks in
// ~150ms on this guest, while a ghost's walk hangs to UIA's own provider
// timeout — the hang that consumed the whole repl Execute budget on
// 2026-12-09 08:46. The client cut keeps the verdict far under the 120s
// deadline the flow's Execute runs under.
const cuaLiveProbeBudget = 15 * time.Second

// fixtureSemanticProbe requires the fixture's signature rows (Button
// "Click me" + Edit, the same tokens the flow's walk asserts on) from
// get_window_state over the bounded raw client. WM_NULL/pid liveness cannot
// distinguish a ghost — it keeps the title and answers messages — but a ghost
// has no tree: isError, a walk without the signature rows, or the budget cut
// all fail the probe.
func (lc *liveCua) fixtureSemanticProbe(t *testing.T, pid, wid float64) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), cuaLiveProbeBudget)
	defer cancel()
	res, err := lc.client.CallTool(ctx, &mcp.CallToolParams{
		Name: "get_window_state",
		Arguments: map[string]any{
			"pid": uint32(pid), "window_id": uint64(wid), "include_screenshot": false,
		},
	})
	if err != nil {
		t.Logf("fixture: semantic probe pid=%g window_id=%g: %v", pid, wid, err)
		return false
	}
	sc, _ := res.StructuredContent.(map[string]any)
	els, _ := sc["elements"].([]any)
	btn, edit := false, false
	for _, e := range els {
		m, _ := e.(map[string]any)
		if m == nil {
			continue
		}
		role, _ := m["role"].(string)
		role = strings.ToLower(role)
		if strings.Contains(role, "button") && m["label"] == "Click me" {
			btn = true
		}
		if strings.Contains(role, "edit") {
			edit = true
		}
	}
	if res.IsError || !btn || !edit {
		t.Logf("fixture: semantic probe pid=%g window_id=%g isError=%v rows=%d button=%v edit=%v",
			pid, wid, res.IsError, len(els), btn, edit)
		return false
	}
	return true
}

// ── fixture placement (the cloaked-park guard) ───────────────────────────────

var (
	liveUser32        = syscall.NewLazyDLL("user32.dll")
	liveSetWindowPos  = liveUser32.NewProc("SetWindowPos")
	liveShowWindow    = liveUser32.NewProc("ShowWindow")
	liveGetWindowRect = liveUser32.NewProc("GetWindowRect")
	liveWindowFromPt  = liveUser32.NewProc("WindowFromPoint")
	liveGetSysMetrics = liveUser32.NewProc("GetSystemMetrics")
	liveWinPID        = liveUser32.NewProc("GetWindowThreadProcessId")
	liveSendMsgTo     = liveUser32.NewProc("SendMessageTimeoutW")
)

// liveWindowAtPoint wraps WindowFromPoint. POINT passes BY VALUE: on amd64
// the two int32s pack into the single uintptr slot an 8-byte struct argument
// occupies (the same packing input_windows_test.go pinned; a pointer here is
// read as x/y coordinates and always answers 0).
func liveWindowAtPoint(x, y int32) uintptr {
	pt := uintptr(uint64(uint32(x)) | uint64(uint32(y))<<32)
	h, _, _ := liveWindowFromPt.Call(pt)
	return h
}

// liveWindowResponsive probes the fixture's message queue with
// SendMessageTimeout(WM_NULL, SMTO_ABORTIFHUNG) until it answers or the retry
// budget is spent: a fixture whose UI thread is hung answers nothing (the
// message-sending SetWindowPos / ShowWindow below would block the test
// instead of failing it — the e2e copy died in SetWindowPos this way, run
// 20261208-150000), but a FRESH fixture also stays silent until its thread
// first pumps, which on this guest lands at ~2s after window registration —
// exactly the probe budget, so a single shot races the pump (the same run's
// WindowFlow died in the gate while LatencyAB's identical gate passed at the
// wire). Upstream's wait_for_target_pump (cua-driver input/keyboard.rs) does
// the same probe in a bounded retry for this reason. A genuinely hung thread
// trips SMTO_ABORTIFHUNG instantly (the 5s hang rule), so retries cost it
// nothing and the hung verdict stays fast.
func liveWindowResponsive(hwnd uint64) bool {
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			// REAL-TIME: Win32 queue state — no channel observable from this process.
			time.Sleep(250 * time.Millisecond)
		}
		var res uintptr
		r, _, _ := liveSendMsgTo.Call(uintptr(hwnd), 0x0000 /*WM_NULL*/, 0, 0,
			0x0002 /*SMTO_ABORTIFHUNG*/, 2000, uintptr(unsafe.Pointer(&res)))
		if r != 0 {
			return true
		}
	}
	return false
}

// livePumpAlive is a single-shot WM_NULL probe (1s): the live flow's
// responsibility check. The fixture's UI thread wedges mid-flow on this guest
// (run 20261209-0002: WindowFlow's fixture died between type_text and
// set_value — the set_value retry ladder then spent the JS budget probing a
// dead pump), and the flow's remaining assertions would measure a corpse.
func livePumpAlive(hwnd uint64) bool {
	var res uintptr
	r, _, _ := liveSendMsgTo.Call(uintptr(hwnd), 0x0000 /*WM_NULL*/, 0, 0,
		0x0002 /*SMTO_ABORTIFHUNG*/, 1000, uintptr(unsafe.Pointer(&res)))
	return r != 0
}

// reviveFixture replaces a fixture whose UI thread stopped pumping mid-flow:
// fresh process, fresh park, fresh tree and Edit index. The assertions stay;
// only the target under them is live again. The wedged process dies with the
// old cmd's cleanup handle.
func (lc *liveCua) reviveFixture(t *testing.T, staged string) (float64, float64, string) {
	t.Helper()
	exe := startTestapp(t, staged)
	pid, wid := lc.launchTestapp(t, exe)
	parkFixtureVisible(t, uint64(wid), uint32(pid))
	out := lc.execOK(t, fmt.Sprintf(`
		const d = globalThis.d;
		const w = d.window(%g, %g);
		const text = await w.tree();
		if (!/Click me/.test(text)) throw new Error("revive tree lost the button caption:\n" + text);
		let editIdx = -1;
		for (const m of text.matchAll(/\[(\d+)\] Edit/g)) editIdx = Number(m[1]);
		if (editIdx < 0) throw new Error("revive: no Edit row in the tree:\n" + text);
		console.log("EDIT " + editIdx);
		globalThis.w = w;
	`, pid, wid))
	editIdx := linesOf(out, "EDIT")
	if editIdx == "" {
		t.Fatalf("revive tree output = %q", out)
	}
	return pid, wid, editIdx
}

// parkFixtureVisible places the live flow's fixture where the OS hit-test
// can actually answer with it, before any tree/type/vision step. Run
// 20261208-150000 drove the whole flow against a fixture whose parked
// placement WindowFromPoint never named (cloaked/phantom desktop area): the
// clicks landed nowhere, and type_text's retained-element UIA provider calls
// hung to UIA's own two-minute provider timeout — which blew the repl
// Execute's exact-120s budget and left the rest of the flow an empty string
// on the interrupted VM. Candidate list and self-verify mirror the e2e's
// parkFixtureVisible (pkg/cua/e2e/mcp_e2e_windows_test.go): move →
// ShowWindow(SW_SHOW) (a launch can leave the fixture iconic) → poll
// WindowFromPoint at the fixture's real rect centre until it names the
// fixture's pid. Fatal when no candidate verifies — the flow's assertions
// stay, but they must run against a reachable window.
func parkFixtureVisible(t *testing.T, hwnd uint64, pid uint32) {
	t.Helper()
	// Gate on responsiveness BEFORE any move: a hung fixture thread wedges
	// the park forever, and the cause must be in the log, not inferred from
	// a missing verdict.
	if !liveWindowResponsive(hwnd) {
		t.Fatalf("parkFixtureVisible: fixture hwnd=0x%x pid=%d never answered SendMessageTimeout("+
			"WM_NULL, SMTO_ABORTIFHUNG) across 4 probes (2s each, 8s budget) — its UI thread is hung "+
			"(a pre-kill-sweep survivor of a crashed run wedges exactly this way; a fresh fixture's "+
			"pump comes up within the budget, so this verdict is earned, not raced), so no park can be "+
			"verified and the flow's steps would hang or land nowhere; the fixture must be killed and "+
			"relaunched", hwnd, pid)
	}
	candidates := [][2]int32{{900, 300}, {400, 300}, {200, 500}}
	sm := func(idx uintptr) int32 {
		v, _, _ := liveGetSysMetrics.Call(idx)
		return int32(v)
	}
	candidates = append(candidates, [2]int32{sm(0) / 2, sm(1) / 2})
	for i, c := range candidates {
		// SWP_ASYNCWINDOWPOS: the move posts to the owning thread instead of
		// sending, so a thread that hung between the gate and here cannot
		// wedge the test — the poll below just fails this candidate.
		t.Logf("stage: park candidate %d/%d at (%d,%d) hwnd=0x%x pid=%d",
			i+1, len(candidates), c[0], c[1], hwnd, pid)
		liveSetWindowPos.Call(uintptr(hwnd), 0, uintptr(uint32(c[0])), uintptr(uint32(c[1])), 0, 0, 0x1|0x4|0x10|0x4000)
		liveShowWindow.Call(uintptr(hwnd), 5 /* SW_SHOW */)
		// REAL-TIME: the OS applies the move/show asynchronously — poll the hit-test, no fixed settle.
		for deadline := time.Now().Add(1500 * time.Millisecond); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
			var r struct{ Left, Top, Right, Bottom int32 }
			if hr, _, _ := liveGetWindowRect.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&r))); hr == 0 ||
				r.Right <= r.Left || r.Bottom <= r.Top {
				continue
			}
			at := liveWindowAtPoint((r.Left+r.Right)/2, (r.Top+r.Bottom)/2)
			if at == 0 {
				continue
			}
			var atPID uint32
			liveWinPID.Call(at, uintptr(unsafe.Pointer(&atPID)))
			if atPID == pid {
				t.Logf("fixture parked at screen (%d,%d) — WindowFromPoint names pid %d", c[0], c[1], atPID)
				return
			}
		}
	}
	t.Fatalf("parkFixtureVisible: no candidate verified — WindowFromPoint never named pid %d at "+
		"(900,300) (400,300) (200,500) or the screen centre; the fixture is not hit-testable "+
		"anywhere on this desktop, so the flow's steps would hang or land nowhere", pid)
}

// TestCuaLive_WindowFlow drives launch → tree → type → set_value → scroll →
// zoom → to_front → vision → stop against the testapp through the cua
// global and verifies the outcomes by re-reading state.
func TestCuaLive_WindowFlow(t *testing.T) {
	exe := startTestapp(t, findStagedTestapp(t))
	lc := newLiveCua(t)
	pid, wid := lc.launchTestapp(t, exe)
	// Place + verify the fixture BEFORE any walk/type/vision step (see
	// parkFixtureVisible): run 20261208-150000 failed here first.
	parkFixtureVisible(t, uint64(wid), uint32(pid))

	// tree(): the header binds the observation state and the controls carry
	// their captions; the Edit row is what every text action addresses.
	out := lc.execOK(t, fmt.Sprintf(`
		const d = globalThis.d;
		const w = d.window(%g, %g);
		const text = await w.tree();
		if (!text.includes("snapshot_id=") || !text.includes("ui_tree_revision=")) {
			throw new Error("tree header missing: " + text.split("\n")[0]);
		}
		if (!/Click me/.test(text)) throw new Error("tree lost the button caption:\n" + text);
		let editIdx = -1;
		for (const m of text.matchAll(/\[(\d+)\] Edit/g)) editIdx = Number(m[1]);
		if (editIdx < 0) throw new Error("no Edit row in the tree:\n" + text);
		console.log("EDIT " + editIdx);
		globalThis.w = w;
	`, pid, wid))
	editIdx := linesOf(out, "EDIT")
	if editIdx == "" {
		t.Fatalf("tree flow output = %q", out)
	}

	// type + set_value + verify: the value the actions wrote comes back in a
	// fresh tree. The focus click inside type() races the elevated runner
	// terminal for the foreground on this guest (live 2026-12-08:
	// FOREGROUND_UNAVAILABLE, actual foreground HWND 0x1aa0404), so the
	// click+verify block retries three times and re-bring-to-front between
	// attempts; setValue replaces the whole value, so a partially-typed
	// earlier attempt cannot poison the final assertion.
	// Pump gate first: a mid-flow wedge (run 20261209-0002, dead between
	// type_text and set_value) would burn the JS budget inside the retry
	// ladder answering a corpse; one revival keeps the verdicts honest
	// against a live window.
	liveRevives := 0
	if !livePumpAlive(uint64(wid)) {
		t.Logf("WindowFlow: pump-check before type block: DEAD (hwnd=0x%x pid=%d) — reviving", uint64(wid), uint32(pid))
		liveRevives++
		pid, wid, editIdx = lc.reviveFixture(t, exe)
	} else {
		t.Logf("WindowFlow: pump-check before type block: alive")
	}
	lc.execOK(t, fmt.Sprintf(`
		const w = globalThis.w;
		let last = "";
		let ok = false;
		for (let i = 0; i < 3 && !ok; i++) {
			if (i > 0) await w.toFront();
			try {
				await w.type(%s, "typed-");
				await w.setValue(%s, "typed-set");
				const again = await w.tree({query: "typed-set"});
				if (!/typed-set/.test(String(again))) throw new Error("the edit value did not land:\n" + again);
				ok = true;
			} catch (e) { last = String(e); }
		}
		if (!ok) throw new Error("type/set_value failed 3 attempts (re-fronted between): " + last);
	`, editIdx, editIdx))

	// scroll / zoom / toFront resolve with the engine's verdicts.
	out = lc.execOK(t, `
		const w = globalThis.w;
		const scrolled = await w.scroll("down", 2);
		if (!/Scrolled/.test(String(scrolled))) throw new Error("scroll verdict: " + scrolled);
		// zoom's pixel coordinates are pixels of the window's latest screenshot;
		// tree() reads carry none (the wrapper pins include_screenshot:false), so
		// the pixel tools refuse until a screenshot read refreshes the frame.
		await w.vision();
		const zoomed = await w.zoom(0, 0, 100, 100);
		if (!/Zoom/.test(String(zoomed))) throw new Error("zoom verdict: " + zoomed);
		const fronted = await w.toFront();
		if (!/bring_to_front/.test(String(fronted))) throw new Error("toFront verdict: " + fronted);
		console.log("ACTIONS ok");
	`)
	if !strings.Contains(out, "ACTIONS ok") {
		t.Fatalf("action flow output = %q", out)
	}

	// vision(): the desktop and window PNGs land in the evidence queue as
	// inline images. Same pump gate: an abandoned capture returns no image
	// and would fail the evidence count against a corpse, not the tool.
	if !livePumpAlive(uint64(wid)) {
		if liveRevives >= 1 {
			t.Fatalf("WindowFlow: pump-check before vision block: DEAD again (hwnd=0x%x pid=%d) — a second wedge is a pattern the log must surface, not launder", uint64(wid), uint32(pid))
		}
		t.Logf("WindowFlow: pump-check before vision block: DEAD — reviving")
		liveRevives++
		pid, wid, editIdx = lc.reviveFixture(t, exe)
	} else {
		t.Logf("WindowFlow: pump-check before vision block: alive")
	}
	_, evidence, err := lc.sess.Execute(context.Background(), `
		const d = globalThis.d;
		await d.vision();
		const w = globalThis.w;
		await w.vision();
	`, "", nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(evidence) != 2 {
		t.Fatalf("vision evidence = %d images, want the desktop + the window shot", len(evidence))
	}
	for i, ev := range evidence {
		if ev.Path != "" || ev.MIME != "image/png" || len(ev.Data) == 0 {
			t.Fatalf("evidence[%d] = %+v, want an inline PNG", i, ev)
		}
	}

	// stop(): default mode=close — the testapp exits on WM_CLOSE, so the
	// dispatched envelope ends the testapp through the polite path.
	out = lc.execOK(t, fmt.Sprintf(`
		const d = globalThis.d;
		const stopped = await d.stop(%g);
		if (stopped.dispatched !== true) throw new Error("stop envelope: " + JSON.stringify(stopped));
		if (!/exited/.test(stopped.detail)) throw new Error("stop verdict missing the exit: " + stopped.detail);
		console.log("STOPPED");
	`, pid))
	if !strings.Contains(out, "STOPPED") {
		t.Fatalf("stop output = %q", out)
	}
}

// TestCuaLive_LatencyAB is the E2 decision data: tree()/vision() ×10 through
// the host functions (A) vs the same tools over a raw in-memory MCP client
// (B). Medians go to the test log — the out-of-band image sink decision
// reads them; nothing asserts on them.
func TestCuaLive_LatencyAB(t *testing.T) {
	exe := startTestapp(t, findStagedTestapp(t))
	lc := newLiveCua(t)
	pid, wid := lc.launchTestapp(t, exe)
	// Same cloaked-park guard as the WindowFlow: the A/B tree()/vision()
	// samples must measure a reachable window, not a placement the OS
	// hit-test does not answer.
	parkFixtureVisible(t, uint64(wid), uint32(pid))
	lc.execOK(t, fmt.Sprintf(`
		globalThis.w = globalThis.d.window(%g, %g);
		await globalThis.w.tree();
	`, pid, wid))

	median := func(samples []float64) float64 {
		sorted := append([]float64(nil), samples...)
		for i := 1; i < len(sorted); i++ {
			for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
				sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
			}
		}
		return sorted[len(sorted)/2]
	}

	const runs = 10
	aTree, aVision := make([]float64, 0, runs), make([]float64, 0, runs)
	bTree, bVision := make([]float64, 0, runs), make([]float64, 0, runs)
	treeArgs := map[string]any{"pid": uint32(pid), "window_id": uint64(wid), "include_screenshot": false}
	visionArgs := map[string]any{"pid": uint32(pid), "window_id": uint64(wid)}

	// sampleBounded bounds one raw-MCP sample and returns its wall-clock
	// latency: a server-side wedge (run 20261208-150000: PrintWindow held the
	// handler past the binary's alarm) must fail the sample with its identity,
	// not cost the whole binary its 5-minute timeout. 45s is ~6x the worst
	// bounded server call (walk abandon + capture abandon + grace) and 6x
	// under the binary's own budget.
	sampleBounded := func(kind string, i int, args map[string]any) time.Duration {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		start := time.Now() // REAL-TIME: the A/B samples are wall-clock latencies
		if _, err := lc.client.CallTool(ctx, &mcp.CallToolParams{
			Name: "get_window_state", Arguments: args,
		}); err != nil {
			t.Fatalf("B %s sample %d: %v (elapsed %s) — the server wedged on hwnd=0x%x pid=%d; "+
				"the remaining samples would measure the same wedge", kind, i, err, time.Since(start), uint64(wid), uint32(pid))
		}
		return time.Since(start)
	}

	for i := 0; i < runs; i++ {
		start := time.Now() // REAL-TIME: the A/B samples are wall-clock latencies
		lc.execOK(t, `await globalThis.w.tree();`)
		aTree = append(aTree, float64(time.Since(start).Milliseconds())) // REAL-TIME: one hostfunc tree() sample

		start = time.Now() // REAL-TIME: the A/B samples are wall-clock latencies
		if _, _, err := lc.sess.Execute(context.Background(), `await globalThis.w.vision();`, "", nil, 0, nil); err != nil {
			t.Fatal(err)
		}
		aVision = append(aVision, float64(time.Since(start).Milliseconds())) // REAL-TIME: one hostfunc vision() sample

		bTree = append(bTree, float64(sampleBounded("tree", i, treeArgs).Milliseconds()))         // REAL-TIME: one raw-MCP tree() sample
		bVision = append(bVision, float64(sampleBounded("vision", i, visionArgs).Milliseconds())) // REAL-TIME: one raw-MCP vision() sample
	}
	t.Logf("A/B ms tree():   hostfunc median %v vs raw-MCP median %v", median(aTree), median(bTree))
	t.Logf("A/B ms vision(): hostfunc median %v vs raw-MCP median %v", median(aVision), median(bVision))
}
