//go:build windows

package backend

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/cua/engine"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The gate G1 end-to-end tool tests: the real backend through the engine's
// MCP server (in-memory transports) against the deterministic test app.

func newTestBackend(t *testing.T) engine.Backend {
	t.Helper()
	b := New()
	if err := b.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return b
}

type testHarness struct {
	b       engine.Backend
	session *mcp.ClientSession
	cancel  context.CancelFunc
	hwnd    uint64
	pid     uint32
}

func firstLineOf(v any) string {
	if str, ok := v.(string); ok {
		if i := strings.IndexByte(str, '\n'); i >= 0 {
			return str[:i]
		}
		return str
	}
	return fmt.Sprintf("%v", v)
}

// numOf reads a decoded-JSON number: the MCP pipe transport renders every
// numeric field as float64 regardless of the engine's original int type.
func numOf(t *testing.T, m map[string]any, key string) float64 {
	t.Helper()
	v, ok := m[key].(float64)
	if !ok {
		t.Fatalf("%s = %v (%T), want a number", key, m[key], m[key])
	}
	return v
}

func setupHarness(t *testing.T) *testHarness {
	t.Helper()
	b := newTestBackend(t)
	srv, closeFn, err := engine.New(engine.Options{Backend: b})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	// srv.Run must be serving before client.Connect: Connect completes the
	// initialize handshake over the in-memory pipe, and a net.Pipe write
	// blocks until the reader consumes it — connecting first deadlocks the
	// handshake with nobody on the server side.
	go func() { _ = srv.Run(ctx, serverTransport) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "backend-test", Version: "0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		cancel()
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() {
		_ = session.Close()
		cancel()
		_ = closeFn()
	})
	h := &testHarness{b: b, session: session, cancel: cancel}
	h.launchTestapp(t)
	return h
}

func (h *testHarness) call(t *testing.T, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s call: %v", name, err)
	}
	return res
}

func resultTextOf(res *mcp.CallToolResult) string {
	for _, ct := range res.Content {
		if tc, ok := ct.(*mcp.TextContent); ok {
			return tc.Text
		}
	}
	return ""
}

func resultPNGOf(t *testing.T, res *mcp.CallToolResult) []byte {
	t.Helper()
	for _, ct := range res.Content {
		if img, ok := ct.(*mcp.ImageContent); ok && img.MIMEType == "image/png" {
			data, err := base64Decode(img.Data)
			if err != nil {
				t.Fatalf("decode png: %v", err)
			}
			return data
		}
	}
	t.Fatal("no PNG image content in the response")
	return nil
}

func (h *testHarness) launchTestapp(t *testing.T) {
	// Kill leftovers, launch the staged testapp, wait for its window.
	_ = exec.Command("powershell", "-NoProfile", "-Command",
		`Get-Process -Name 'testapp*' -ErrorAction SilentlyContinue | Stop-Process -Force`).Run()
	time.Sleep(500 * time.Millisecond) // REAL-TIME: let the killed leftovers die before relaunching the same-name exe
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	binDir := filepath.Dir(exe)
	entries, rerr := os.ReadDir(binDir)
	if rerr != nil {
		t.Fatalf("readdir: %v", rerr)
	}
	src := ""
	for _, e := range entries {
		name := strings.ToLower(e.Name())
		if strings.HasPrefix(name, "testapp-") && strings.HasSuffix(name, ".exe") {
			src = filepath.Join(binDir, e.Name())
			break
		}
	}
	if src == "" {
		t.Fatalf("no testapp-*.exe staged in %s", binDir)
	}
	dst := filepath.Join(os.TempDir(), "testapp-run.exe")
	_ = exec.Command("cmd", "/c", "copy", "/y", src, dst).Run()
	cmd := exec.Command(dst)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start testapp: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second) // REAL-TIME: bounded launch wait
	h.hwnd = uint64(findWindowByTitle(t, deadline, "gbot-cua test app"))
	if h.hwnd == 0 {
		_ = cmd.Process.Kill()
		t.Fatal("testapp window did not appear within 10s")
	}
	pid, _ := h.b.WindowOwnerPID(h.hwnd)
	h.pid = pid
	t.Cleanup(func() {
		_ = exec.Command("taskkill", "/IM", "testapp-run.exe", "/F").Run()
		_ = cmd.Process.Kill()
	})
}

func TestTools_Discover_ListWindowsSeesTestApp(t *testing.T) {
	h := setupHarness(t)
	res := h.call(t, "list_windows", map[string]any{"pid": h.pid})
	if res.IsError {
		t.Fatalf("list_windows errored: %v", resultTextOf(res))
	}
	if !strings.Contains(resultTextOf(res), "gbot-cua test app") {
		t.Fatalf("list_windows text = %q", resultTextOf(res))
	}
	structured := res.StructuredContent.(map[string]any)
	windows, ok := structured["windows"].([]any)
	if !ok || len(windows) == 0 {
		t.Fatalf("structured windows = %v", structured["windows"])
	}
	found := false
	for _, w := range windows {
		row := w.(map[string]any)
		if row["window_id"].(float64) == float64(h.hwnd) {
			found = true
			if row["z_index"].(float64) < 0 {
				t.Fatal("z_index negative")
			}
		}
	}
	if !found {
		t.Fatalf("window_id %d missing from the list", h.hwnd)
	}
}

func TestTools_GetWindowStateRows(t *testing.T) {
	h := setupHarness(t)
	// A fresh window may need a beat before UIA sees the children.
	var res *mcp.CallToolResult
	for i := 0; i < 15; i++ {
		res = h.call(t, "get_window_state", map[string]any{"pid": h.pid, "window_id": h.hwnd})
		if !res.IsError {
			structured := res.StructuredContent.(map[string]any)
			if n, _ := structured["element_count"].(int); n >= 2 {
				break
			}
		}
		time.Sleep(300 * time.Millisecond) // REAL-TIME: bounded poll (15×) for UIA children to appear
	}
	if res.IsError {
		t.Fatalf("get_window_state errored: %v", resultTextOf(res))
	}
	structured := res.StructuredContent.(map[string]any)
	if n := numOf(t, structured, "element_count"); n < 2 {
		// An element-less tree usually means the walk was abandoned at the
		// budget backstop (the in-band note says so) — surface the diagnosis,
		// not just the symptom.
		t.Fatalf("element_count = %v, want the BUTTON + EDIT at least; tree says: %s",
			structured["element_count"], firstLineOf(structured["tree_markdown"]))
	}
	if structured["elements_complete"] != true {
		t.Fatalf("elements_complete = %v", structured["elements_complete"])
	}
	sid := structured["snapshot_id"].(string)
	if len(sid) != 9 || sid[0] != 's' {
		t.Fatalf("snapshot_id = %q", sid)
	}
	if _, hasRev := structured["ui_tree_revision"]; !hasRev {
		t.Fatal("ui_tree_revision missing")
	}
	elements := structured["elements"].([]any)
	foundButton, foundEdit := false, false
	for _, e := range elements {
		row := e.(map[string]any)
		token := row["element_token"].(string)
		if !strings.HasPrefix(token, sid+":") {
			t.Fatalf("token %q does not carry the snapshot id", token)
		}
		switch row["role"] {
		case "Button":
			foundButton = true
			if row["label"] != "Click me" {
				t.Fatalf("button label = %v", row["label"])
			}
			if row["actions"].([]any)[0].(string) != "invoke" {
				t.Fatalf("button actions = %v", row["actions"])
			}
		case "Edit":
			foundEdit = true
		}
	}
	if !foundButton || !foundEdit {
		t.Fatalf("rows missing BUTTON(%v)/EDIT(%v)", foundButton, foundEdit)
	}
	// The screenshot PNG dims = the structured dims; the PNG parses.
	sw := int(numOf(t, structured, "screenshot_width"))
	sh := int(numOf(t, structured, "screenshot_height"))
	if sw <= 0 || sh <= 0 {
		t.Fatalf("screenshot dims = %dx%d", sw, sh)
	}
	pngBytes := resultPNGOf(t, res)
	cfg, err := png.DecodeConfig(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("screenshot png: %v", err)
	}
	if cfg.Width != sw || cfg.Height != sh {
		t.Fatalf("png %dx%d != structured %dx%d", cfg.Width, cfg.Height, sw, sh)
	}
	// The header line identity.
	if !strings.HasPrefix(resultTextOf(res), "window_id=") ||
		!strings.Contains(strings.Split(resultTextOf(res), "\n")[0], "snapshot_id="+sid) {
		t.Fatalf("header = %q", strings.Split(resultTextOf(res), "\n")[0])
	}
}

func TestTools_GetDesktopState(t *testing.T) {
	h := setupHarness(t)
	res := h.call(t, "get_desktop_state", map[string]any{})
	if res.IsError {
		t.Fatalf("get_desktop_state errored: %v", resultTextOf(res))
	}
	structured := res.StructuredContent.(map[string]any)
	screenW := int32(numOf(t, structured, "screen_width"))
	screenH := int32(numOf(t, structured, "screen_height"))
	if screenW <= 0 || screenH <= 0 {
		t.Fatalf("screen = %dx%d", screenW, screenH)
	}
	if structured["platform"] != "windows" || structured["display"] != "primary" {
		t.Fatalf("identity = %v %v", structured["platform"], structured["display"])
	}
	if int(numOf(t, structured, "screenshot_width")) != int(screenW) || int(numOf(t, structured, "screenshot_height")) != int(screenH) {
		t.Fatalf("native-size capture = %v %v, want %dx%d",
			structured["screenshot_width"], structured["screenshot_height"], screenW, screenH)
	}
}

func TestTools_ZoomCrop(t *testing.T) {
	h := setupHarness(t)
	// Prime the screenshot context.
	if res := h.call(t, "get_window_state", map[string]any{"pid": h.pid, "window_id": h.hwnd}); res.IsError {
		t.Fatalf("prime read errored: %v", resultTextOf(res))
	}
	res := h.call(t, "zoom", map[string]any{
		"pid": h.pid, "window_id": h.hwnd, "x1": 10.0, "y1": 10.0, "x2": 60.0, "y2": 40.0,
	})
	if res.IsError {
		t.Fatalf("zoom errored: %v", resultTextOf(res))
	}
	structured := res.StructuredContent.(map[string]any)
	w, h2 := int(numOf(t, structured, "width")), int(numOf(t, structured, "height"))
	if w <= 0 || h2 <= 0 || w > 500 {
		t.Fatalf("crop dims = %dx%d", w, h2)
	}
	if structured["mime_type"] != "image/jpeg" {
		t.Fatalf("mime = %v", structured["mime_type"])
	}
}

func TestTools_BringToFront(t *testing.T) {
	h := setupHarness(t)
	res := h.call(t, "bring_to_front", map[string]any{"pid": h.pid, "window_id": h.hwnd})
	if res.IsError {
		t.Fatalf("bring_to_front refused: %v (the test app must be raisable on the interactive desktop)", resultTextOf(res))
	}
	structured := res.StructuredContent.(map[string]any)
	if structured["landed_on_target"] != true {
		t.Fatalf("landed_on_target = %v", structured["landed_on_target"])
	}
	if structured["now_fg_hwnd"] != structured["target_hwnd"] {
		t.Fatalf("now_fg %v != target %v", structured["now_fg_hwnd"], structured["target_hwnd"])
	}
}

func TestTools_ListAppsIncludesNotepadAndTestApp(t *testing.T) {
	h := setupHarness(t)
	res := h.call(t, "list_apps", map[string]any{})
	if res.IsError {
		t.Fatalf("list_apps errored: %v", resultTextOf(res))
	}
	structured := res.StructuredContent.(map[string]any)
	apps := structured["apps"].([]any)
	var sawTestApp, sawNotepad bool
	for _, a := range apps {
		row := a.(map[string]any)
		if row["running"] == true && row["pid"].(float64) == float64(h.pid) {
			sawTestApp = true
			if row["active"] != true {
				t.Fatalf("the foreground test app is not active: %v", row)
			}
		}
		// Notepad is identified by its package family (the uwp row's
		// bundle_id), not its display name: the zh-CN guest image names the
		// app 记事本, so an English display-name match can never see it.
		if bid, _ := row["bundle_id"].(string); strings.HasPrefix(strings.ToLower(bid), "microsoft.windowsnotepad") {
			sawNotepad = true
			if row["running"] == false && row["kind"] != "uwp" && row["kind"] != "desktop" {
				t.Fatalf("notepad kind = %v", row["kind"])
			}
		}
	}
	if !sawTestApp {
		t.Fatalf("the test app (pid %d) missing from %d apps", h.pid, len(apps))
	}
	if !sawNotepad {
		t.Fatal("Notepad missing from the installed apps (Start Menu scan + AppsFolder)")
	}
}

// TestTools_StopAppCloseEndsTestapp is the close-mode integration row: the
// windowed testapp exits on WM_CLOSE, so the polite path (default mode)
// must end it and confirm the exit.
func TestTools_StopAppCloseEndsTestapp(t *testing.T) {
	h := setupHarness(t)
	res := h.call(t, "stop_app", map[string]any{"pid": h.pid})
	if res.IsError {
		t.Fatalf("stop_app errored: %v", resultTextOf(res))
	}
	if !strings.Contains(resultTextOf(res), "✅ Closed pid") ||
		!strings.Contains(resultTextOf(res), "1/1 window(s) got WM_CLOSE") {
		t.Fatalf("stop text = %q", resultTextOf(res))
	}
	// The tool already waited for exit; the process object must be gone now.
	if !h.b.WaitForProcessExit(h.pid, 2*time.Second) {
		t.Fatalf("pid %d still alive after a successful close verdict", h.pid)
	}
}

// TestTools_StopAppWindowlessKill covers the windowless pid against the
// real backend: mode=close refuses honestly (no windows to close), and
// mode=kill is the documented escalation that ends the process.
func TestTools_StopAppWindowlessKill(t *testing.T) {
	h := setupHarness(t)
	// Launch the windowless variant: a bare process with no window.
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	entries, rerr := os.ReadDir(filepath.Dir(exe))
	if rerr != nil {
		t.Fatalf("readdir: %v", rerr)
	}
	testapp := ""
	for _, e := range entries {
		name := strings.ToLower(e.Name())
		if strings.HasPrefix(name, "testapp-") && strings.HasSuffix(name, ".exe") {
			testapp = filepath.Join(filepath.Dir(exe), e.Name())
			break
		}
	}
	if testapp == "" {
		t.Fatalf("no testapp-*.exe staged in %s", filepath.Dir(exe))
	}
	cmd := exec.Command(testapp, "--no-window")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	pid := uint32(cmd.Process.Pid)
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	time.Sleep(300 * time.Millisecond) // REAL-TIME: let the spawned process finish initializing before stopping it

	res := h.call(t, "stop_app", map[string]any{"pid": pid})
	if !res.IsError || !strings.Contains(resultTextOf(res), fmt.Sprintf("stop_app: pid %d has no windows to close; use mode:kill", pid)) {
		t.Fatalf("windowless close = isError %v, text %q", res.IsError, resultTextOf(res))
	}
	res = h.call(t, "stop_app", map[string]any{"pid": pid, "mode": "kill"})
	if res.IsError {
		t.Fatalf("stop_app kill errored: %v", resultTextOf(res))
	}
	if !strings.Contains(resultTextOf(res), "✅ Terminated pid") {
		t.Fatalf("kill text = %q", resultTextOf(res))
	}
	// The process really ends.
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the killed process is still alive after 5s")
	}
}
