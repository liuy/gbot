package engine

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The request log guardTool emits (Defect: provider stalls were invisible
// on the daemon side — no per-request duration or error was logged).

type logRecorder struct {
	mu      sync.Mutex
	records []slog.Record
}

func (r *logRecorder) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (r *logRecorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, rec)
	return nil
}

func (r *logRecorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *logRecorder) WithGroup(string) slog.Handler      { return r }

func swapLogRecorder(t *testing.T) *logRecorder {
	t.Helper()
	rec := &logRecorder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(rec))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return rec
}

func logAttrs(t *testing.T, rec slog.Record) map[string]any {
	t.Helper()
	m := map[string]any{}
	rec.Attrs(func(a slog.Attr) bool {
		m[a.Key] = a.Value.Any()
		return true
	})
	return m
}

func TestGuardToolLogsRequest(t *testing.T) {
	rec := swapLogRecorder(t)
	type probeIn struct{}
	h := guardTool("probe_tool", func(ctx context.Context, req *mcp.CallToolRequest, in probeIn) (*mcp.CallToolResult, any, error) {
		return textStructured("done", nil), nil, nil
	})
	res, _, err := h(context.Background(), nil, probeIn{})
	if err != nil || res.IsError {
		t.Fatalf("handler = %v isError=%v", err, res.IsError)
	}
	if len(rec.records) != 1 {
		t.Fatalf("log records = %d, want 1", len(rec.records))
	}
	got := rec.records[0]
	if got.Level != slog.LevelInfo || got.Message != "tool call" {
		t.Fatalf("record = %v %q, want INFO \"tool call\"", got.Level, got.Message)
	}
	attrs := logAttrs(t, got)
	if attrs["tool"] != "probe_tool" {
		t.Fatalf("tool attr = %v, want probe_tool", attrs["tool"])
	}
	dur, ok := attrs["dur_ms"].(int64)
	if !ok || dur < 0 {
		t.Fatalf("dur_ms attr = %v, want a non-negative int64", attrs["dur_ms"])
	}
	if _, present := attrs["error"]; present {
		t.Fatalf("success log carries an error attr: %v", attrs)
	}
}

func TestGuardToolLogsErrorAndRefusal(t *testing.T) {
	rec := swapLogRecorder(t)
	type probeIn struct{}
	// Refusals travel as isError results (err stays nil): the message must
	// still land in the log.
	refusing := guardTool("refusing_tool", func(ctx context.Context, req *mcp.CallToolRequest, in probeIn) (*mcp.CallToolResult, any, error) {
		return errorResult(errors.New("refused: no such window")), nil, nil
	})
	res, _, err := refusing(context.Background(), nil, probeIn{})
	if err != nil || !res.IsError {
		t.Fatalf("refusing handler = %v isError=%v", err, res.IsError)
	}
	// Returned errors keep the error channel.
	erroring := guardTool("erroring_tool", func(ctx context.Context, req *mcp.CallToolRequest, in probeIn) (*mcp.CallToolResult, any, error) {
		return nil, nil, errors.New("boom")
	})
	if _, _, err := erroring(context.Background(), nil, probeIn{}); err == nil {
		t.Fatal("error must propagate out of the guard")
	}
	// An isError result with no text block: the log line must still carry
	// the (empty) error attribute, not skip the error channel.
	bare := guardTool("bare_tool", func(ctx context.Context, req *mcp.CallToolRequest, in probeIn) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{IsError: true}, nil, nil
	})
	bareRes, _, err := bare(context.Background(), nil, probeIn{})
	if err != nil || !bareRes.IsError {
		t.Fatalf("bare handler = %v isError=%v", err, bareRes.IsError)
	}
	if len(rec.records) != 3 {
		t.Fatalf("log records = %d, want 3", len(rec.records))
	}
	refusal := logAttrs(t, rec.records[0])
	if refusal["tool"] != "refusing_tool" || refusal["error"] != "refused: no such window" {
		t.Fatalf("refusal attrs = %v", refusal)
	}
	errorAttrs := logAttrs(t, rec.records[1])
	if errorAttrs["tool"] != "erroring_tool" || errorAttrs["error"] != "boom" {
		t.Fatalf("error attrs = %v", errorAttrs)
	}
	bareAttrs := logAttrs(t, rec.records[2])
	if bareAttrs["tool"] != "bare_tool" || bareAttrs["error"] != "" {
		t.Fatalf("bare attrs = %v", bareAttrs)
	}
}
