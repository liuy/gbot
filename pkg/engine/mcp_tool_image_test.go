package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"sync"
	"testing"

	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/tool"
	"github.com/liuy/gbot/pkg/types"

	"github.com/liuy/gbot/pkg/tool/repl"
)

// testPNG returns a w×h opaque PNG; the gradient makes every pixel
// non-trivial so a resize would change the bytes.
func testPNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.NRGBA{R: uint8(x), G: uint8(y), B: 0x7f, A: 0xff})
		}
	}
	var buf bytes.Buffer
	// bytes.Buffer writes never fail.
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// sunkImage is one inline image a tool handed to the sink.
type sunkImage struct{ mime, data string }

// recordingSink stands in for the repl evidence queue.
type recordingSink struct{ sunk []sunkImage }

func (s *recordingSink) AddImage(mime, dataB64 string) {
	s.sunk = append(s.sunk, sunkImage{mime: mime, data: dataB64})
}

// imageSinkTool builds the MCPTool adapter for the in-memory server's
// "image" tool (text + 4x3 PNG).
func imageSinkTool(t *testing.T) *MCPTool {
	t.Helper()
	cs := setupInMemoryEchoServer(t)
	registry := mcp.NewRegistry(nil, mcp.ChangeCallbacks{})
	t.Cleanup(func() { _ = registry.Close() })
	registry.SetConnectionForTest("test-srv", cs)
	return NewMCPTool(mcp.DiscoveredTool{
		Name:         "mcp__test-srv__image",
		OriginalName: "image",
		ServerName:   "test-srv",
	}, registry)
}

// An MCP image block cannot ride the string result; the ctx sink is how it
// reaches the caller that asked for it (the repl evidence queue).
func TestMCPTool_Call_InMemoryServer_ImageToSink(t *testing.T) {
	tl := imageSinkTool(t)
	sink := &recordingSink{}
	result, err := tl.Call(tool.WithImageSink(context.Background(), sink), json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if text, ok := result.Data.(string); !ok || text != "shot taken" {
		t.Fatalf("Data = %#v, want text %q (images never enter the text)", result.Data, "shot taken")
	}
	if len(sink.sunk) != 1 {
		t.Fatalf("sink received %d images, want 1", len(sink.sunk))
	}
	if sink.sunk[0].mime != "image/png" {
		t.Errorf("sink mime = %q, want image/png", sink.sunk[0].mime)
	}
	got, err := base64.StdEncoding.DecodeString(sink.sunk[0].data)
	if err != nil {
		t.Fatalf("sink data is not base64: %v", err)
	}
	if want := testPNG(4, 3); !bytes.Equal(got, want) {
		t.Errorf("sink bytes differ from the tool's PNG (got %d bytes, want %d)", len(got), len(want))
	}
}

// Call fills MCPMeta.StructuredContent from the server's structured result —
// the repl boundary (ExecuteTool) shapes it into JS-visible JSON; dropping it
// here is what blinded callers to launch results (pid/windows live only in
// the structured payload).
func TestMCPTool_Call_InMemoryServer_StructuredContentCarried(t *testing.T) {
	cs := setupInMemoryEchoServer(t)
	registry := mcp.NewRegistry(nil, mcp.ChangeCallbacks{})
	t.Cleanup(func() { _ = registry.Close() })
	registry.SetConnectionForTest("test-srv", cs)
	tl := NewMCPTool(mcp.DiscoveredTool{
		Name:         "mcp__test-srv__launch-like",
		OriginalName: "launch-like",
		ServerName:   "test-srv",
	}, registry)

	result, err := tl.Call(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if text, ok := result.Data.(string); !ok || text != "✅ Launched gbot (pid 42)." {
		t.Fatalf("Data = %#v, want the tool's text", result.Data)
	}
	if result.MCPMeta == nil || result.MCPMeta.StructuredContent == nil {
		t.Fatal("MCPMeta.StructuredContent is nil — structured content was dropped")
	}
	if got := result.MCPMeta.StructuredContent["pid"]; got != float64(42) {
		t.Errorf("structuredContent.pid = %v, want 42", got)
	}
	wins, ok := result.MCPMeta.StructuredContent["windows"].([]any)
	if !ok || len(wins) != 1 {
		t.Fatalf("structuredContent.windows = %#v, want 1 window", result.MCPMeta.StructuredContent["windows"])
	}
}

// Without a sink in ctx the call behaves exactly as before — no panic, no
// collection: the direct model path and js hooks carry no evidence queue.
func TestMCPTool_Call_InMemoryServer_ImageWithoutSink(t *testing.T) {
	tl := imageSinkTool(t)
	result, err := tl.Call(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if text, ok := result.Data.(string); !ok || text != "shot taken" {
		t.Fatalf("Data = %#v, want text %q", result.Data, "shot taken")
	}
	blocks := tl.FormatWireBlocks(result.Data)
	if len(blocks) != 1 || blocks[0].Type != types.ContentTypeText {
		t.Fatalf("wire blocks = %+v, want the single text block", blocks)
	}
}

// Full path: js() → repl toolFn → ExecuteTool → MCPTool.Call → ctx sink →
// repl evidence → wire image block. Before the sink the image died at
// extractMCPText and the model only ever saw "shot taken".
func TestIntegration_ReplInnerMCPImage_ReachesEvidence(t *testing.T) {
	shotTool := imageSinkTool(t)
	replTool := repl.New()
	t.Cleanup(replTool.Close)

	eng := New(&Params{
		Provider: &mockProvider{},
		Model:    "test-model",
		ToolsProvider: func() map[string]tool.Tool {
			return map[string]tool.Tool{replTool.Name(): replTool, shotTool.Name(): shotTool}
		},
	})
	t.Cleanup(func() { eng.Close() })

	// Production wiring, same as bootstrap.go: toolFn → engine ExecuteTool.
	var replAskMu sync.Mutex
	var replSessionAllowed sync.Map
	replTool.SetToolExecutor(func(toolCtx context.Context, name string, args json.RawMessage) (string, error) {
		return eng.ExecuteTool(toolCtx, name, args, &replSessionAllowed, &replAskMu)
	})
	replTool.SetToolLister(func() []repl.ToolMeta {
		return []repl.ToolMeta{{Name: shotTool.Name(), Description: "canned"}}
	})

	// tools.* keys are JS identifiers: the server name's hyphen sanitizes
	// to an underscore.
	input, _ := json.Marshal(map[string]any{"code": `const r = tools.mcp__test_srv__image({}); console.log(r);`})
	result, err := replTool.Call(context.Background(), input, &tool.ToolUseContext{
		Options:    tool.ToolUseOptions{SessionID: "inline-img"},
		WorkingDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("repl Call: %v", err)
	}
	blocks := replTool.FormatWireBlocks(result.Data)
	if len(blocks) != 2 {
		t.Fatalf("wire blocks = %d (%+v), want text + image", len(blocks), blocks)
	}
	if blocks[0].Type != types.ContentTypeText || blocks[0].Text != "shot taken\n" {
		t.Errorf("text block = %+v, want the tool text", blocks[0])
	}
	img := blocks[1]
	if img.Type != types.ContentTypeImage || img.Source == nil {
		t.Fatalf("second block = %+v, want an image block with source", img)
	}
	if img.Source.Type != "base64" || img.Source.MediaType != "image/png" {
		t.Errorf("image source = %+v, want base64 image/png", img.Source)
	}
	got, err := base64.StdEncoding.DecodeString(img.Source.Data)
	if err != nil {
		t.Fatalf("image data is not base64: %v", err)
	}
	if want := testPNG(4, 3); !bytes.Equal(got, want) {
		t.Errorf("image bytes differ from the tool's PNG (got %d bytes, want %d)", len(got), len(want))
	}

	// The next Execute starts with an empty queue: the inline image is not
	// re-attached to unrelated runs.
	input2, _ := json.Marshal(map[string]any{"code": `console.log("later");`})
	result2, err := replTool.Call(context.Background(), input2, &tool.ToolUseContext{
		Options:    tool.ToolUseOptions{SessionID: "inline-img"},
		WorkingDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("second repl Call: %v", err)
	}
	blocks2 := replTool.FormatWireBlocks(result2.Data)
	if len(blocks2) != 1 || blocks2[0].Text != "later\n" {
		t.Fatalf("second wire blocks = %+v, want text only", blocks2)
	}
}
