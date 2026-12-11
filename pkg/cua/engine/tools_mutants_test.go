package engine

import (
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The New/guardTool seams: which backend gets wired, what the close func
// tears down, and what the request log records per outcome.

func wireSession(t *testing.T, b Backend) *mcp.ClientSession {
	t.Helper()
	srv, closeFn, err := New(Options{Backend: b})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = closeFn() })
	ts := httptest.NewServer(HTTPHandler(srv))
	t.Cleanup(ts.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "wire-test", Version: "0.0.1"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func callTool(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s call: %v", name, err)
	}
	return res
}

func listWindowsFixtureBackend() *toolBackend {
	b := &toolBackend{}
	b.windows = []Window{{Hwnd: 0x10, PID: 7, Title: "Doc", OnScreen: true}}
	b.procs = []Process{{PID: 7, Name: "notepad.exe"}}
	return b
}

// A caller-supplied backend is the one the tools run against.
func TestNew_UsesTheCallerBackend(t *testing.T) {
	session := wireSession(t, listWindowsFixtureBackend())
	res := callTool(t, session, "list_windows", map[string]any{})
	if res.IsError {
		t.Fatalf("list_windows errored: %s", resultText(res))
	}
	if !strings.HasPrefix(resultText(res), "✅ Found 1 window(s)") {
		t.Fatalf("text = %q", resultText(res))
	}
}

// With no caller backend and no registered default, the stub's refusal is
// what the caller sees — not a nil-backend panic.
func TestNew_NilBackendWithoutDefaultFallsToStub(t *testing.T) {
	saved := defaultBackendFn
	defaultBackendFn = nil
	t.Cleanup(func() { defaultBackendFn = saved })
	session := wireSession(t, nil)
	res := callTool(t, session, "list_windows", map[string]any{})
	wantRefusal(t, res, "unsupported_platform")
}

// A registered default backend constructor serves New's nil case.
func TestNew_NilBackendUsesDefaultFn(t *testing.T) {
	saved := defaultBackendFn
	defaultBackendFn = func() Backend { return listWindowsFixtureBackend() }
	t.Cleanup(func() { defaultBackendFn = saved })
	session := wireSession(t, nil)
	res := callTool(t, session, "list_windows", map[string]any{})
	if res.IsError {
		t.Fatalf("list_windows errored: %s", resultText(res))
	}
	if !strings.HasPrefix(resultText(res), "✅ Found 1 window(s)") {
		t.Fatalf("text = %q", resultText(res))
	}
}

// The close func cancels the engine ctx and releases the store, twice over,
// without panicking on any core field.
func TestNew_CloseReleasesCleanly(t *testing.T) {
	srv, closeFn, err := New(Options{Backend: listWindowsFixtureBackend()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if srv == nil {
		t.Fatal("server = nil")
	}
	if err := closeFn(); err != nil {
		t.Fatalf("first close = %v", err)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("second close = %v", err)
	}
}

// logCapture records slog's default-logger output for the guard's request
// log assertions.
type logCapture struct {
	mu      sync.Mutex
	records []capturedLog
}

type capturedLog struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

func (h *logCapture) Enabled(context.Context, slog.Level) bool { return true }

func (h *logCapture) Handle(_ context.Context, r slog.Record) error {
	attrs := map[string]string{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = fmt.Sprint(a.Value)
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, capturedLog{level: r.Level, msg: r.Message, attrs: attrs})
	return nil
}

func (h *logCapture) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *logCapture) WithGroup(string) slog.Handler      { return h }

func (h *logCapture) find(t *testing.T, msg string, want map[string]string) capturedLog {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.records {
		if r.msg != msg {
			continue
		}
		matched := true
		for k, v := range want {
			if r.attrs[k] != v {
				matched = false
				break
			}
		}
		if matched {
			return r
		}
	}
	t.Fatalf("no %q record with attrs %v in %d records", msg, want, len(h.records))
	return capturedLog{}
}

// Every guarded call leaves exactly one request-log trace naming the tool,
// and a panicking handler logs at Error with the panic value.
func TestGuardTool_RequestLog(t *testing.T) {
	sink := &logCapture{}
	old := slog.Default()
	slog.SetDefault(slog.New(sink))
	t.Cleanup(func() { slog.SetDefault(old) })

	session := wireSession(t, listWindowsFixtureBackend())
	// The refusal path: isError results log their text, not a bare duration.
	res := callTool(t, session, "zoom", map[string]any{
		"pid": 8, "window_id": 16, "x1": 0.0, "y1": 0.0, "x2": 10.0, "y2": 10.0,
	})
	structured, ok := res.StructuredContent.(map[string]any)
	if !ok || !res.IsError {
		t.Fatalf("zoom must refuse: %v %v", res.StructuredContent, res.IsError)
	}
	ref := structured["refusal"].(map[string]any)
	rec := sink.find(t, "tool call", map[string]string{
		"tool":  "zoom",
		"error": fmt.Sprint(ref["message"]),
	})
	if _, has := rec.attrs["error"]; !has {
		t.Fatalf("refusal record must carry the error attr: %v", rec.attrs)
	}

	// The panic path: the guard logs the panic at Error with the tool name.
	wireSessionBackendPanic(t, sink)
}

func wireSessionBackendPanic(t *testing.T, sink *logCapture) {
	t.Helper()
	b, _ := gwsBackend()
	b.panicOnKill = true
	session := wireSession(t, b)
	res := callTool(t, session, "stop_app", map[string]any{"pid": 5, "mode": "kill"})
	if !res.IsError {
		t.Fatal("the panicking handler must surface as isError")
	}
	rec := sink.find(t, "tool panic", map[string]string{"tool": "stop_app"})
	if rec.level != slog.LevelError {
		t.Fatalf("panic logged at %v, want Error", rec.level)
	}
}

// A handler's ctx is live: waitExpect must be able to read it (a nil ctx
// panics on the first Err call and surfaces as a guard error instead).
func TestGuardTool_HandlerContextIsLive(t *testing.T) {
	savedBudget, savedPoll := expectBudget, expectPollInterval
	expectBudget, expectPollInterval = 20*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { expectBudget, expectPollInterval = savedBudget, savedPoll })

	session := wireSession(t, listWindowsFixtureBackend())
	res := callTool(t, session, "list_windows", map[string]any{"expect": "zzz-never"})
	if res.IsError {
		t.Fatalf("an expired expectation still answers: %s", resultText(res))
	}
	structured := resultStructured(t, res)
	if structured["expect_matched"] != false {
		t.Fatalf("expect_matched = %v, want false", structured["expect_matched"])
	}
	if _, has := structured["expect_reason"]; !has {
		t.Fatalf("structured payload = %v, want expect_reason", structured)
	}
}

// mustSchema refuses to build a tool from broken embedded JSON.
func TestMustSchema_RejectsBrokenJSON(t *testing.T) {
	if s := mustSchema(`{"type":"object","properties":{}}`); s == nil {
		t.Fatal("a valid schema must parse")
	}
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("broken embedded JSON must panic")
		}
		if msg := fmt.Sprint(r); !strings.HasPrefix(msg, "engine: bad embedded schema") {
			t.Fatalf("panic = %q", msg)
		}
	}()
	mustSchema(`{"type":`)
}

// Every tool keeps its upstream description through registration.
func TestRegisterTools_KeepsEveryToolDescription(t *testing.T) {
	session := wireSession(t, listWindowsFixtureBackend())
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	want := map[string]string{
		"list_apps":           listAppsDescription,
		"list_windows":        listWindowsDescription,
		"get_window_state":    getWindowStateDescription,
		"get_desktop_state":   getDesktopStateDescription,
		"stop_app":            stopAppDescription,
		"bring_to_front":      bringToFrontDescription,
		"zoom":                zoomDescription,
		"click":               clickDescription,
		"type_text":           typeTextDescription,
		"press_key":           pressKeyDescription,
		"hotkey":              hotkeyDescription,
		"set_value":           setValueDescription,
		"scroll":              scrollDescription,
		"drag":                dragDescription,
		"get_cursor_position": getCursorPositionDescription,
		"get_screen_size":     getScreenSizeDescription,
		"start_app":           startAppDescription,
	}
	if len(tools.Tools) != len(want) {
		t.Fatalf("tools/list = %d tools, want %d", len(tools.Tools), len(want))
	}
	for _, tool := range tools.Tools {
		wantDesc, known := want[tool.Name]
		if !known {
			t.Fatalf("unexpected tool %q", tool.Name)
		}
		if tool.Description != wantDesc {
			t.Fatalf("%s description = %q, want %q", tool.Name, tool.Description, wantDesc)
		}
	}
}
