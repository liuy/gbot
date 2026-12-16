package wui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ctxbuild "github.com/liuy/gbot/pkg/context"
	"github.com/liuy/gbot/pkg/types"
)

// TestRegisterChatWS_EnqueueFrameForcesQueue pins the enqueue frame contract:
// an idle engine still enqueues, because the client already made the queue
// decision on fresh state — the server re-consulting IsBusy on a stale flag
// is exactly what lost the message.
func TestRegisterChatWS_EnqueueFrameForcesQueue(t *testing.T) {
	c := newTestConnector(t)
	mock := c.mock()
	mock.isBusyFn = func() bool { return false }

	mux := http.NewServeMux()
	RegisterChatWS(mux, c)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	ws := dialChatWS(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/chat")
	drainInitialFrames(t, ws)

	writeWSText(t, ws, map[string]any{"type": "enqueue", "text": "lost msg"})

	var item types.QueuedItem
	if !waitFor(time.Second, func() bool {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		if len(mock.enqueueCalls) != 1 {
			return false
		}
		item = mock.enqueueCalls[0]
		return true
	}) {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		t.Fatalf("enqueueCalls len = %d, want 1", len(mock.enqueueCalls))
	}
	if item.Value != "lost msg" {
		t.Errorf("enqueued Value = %q, want %q", item.Value, "lost msg")
	}
	if item.Mode != types.ItemModePrompt {
		t.Errorf("enqueued Mode = %v, want ItemModePrompt", item.Mode)
	}
	if item.Priority != types.PriorityNext {
		t.Errorf("enqueued Priority = %v, want PriorityNext", item.Priority)
	}
	if item.Origin == nil || item.Origin.Kind != types.OriginHuman {
		t.Errorf("enqueued Origin = %+v, want OriginHuman", item.Origin)
	}
	if item.UUID == "" {
		t.Error("enqueued UUID = \"\", want server-assigned uuid")
	}
	mock.mu.Lock()
	if len(mock.queryCalls) != 0 {
		t.Errorf("queryCalls = %d, want 0", len(mock.queryCalls))
	}
	if len(mock.queryWithContentCalls) != 0 {
		t.Errorf("queryWithContentCalls = %d, want 0", len(mock.queryWithContentCalls))
	}
	mock.mu.Unlock()

	var ack struct {
		Type string `json:"type"`
		UUID string `json:"uuid"`
	}
	if err := json.Unmarshal(readWSMessage(t, ws), &ack); err != nil {
		t.Fatalf("unmarshal ack frame: %v", err)
	}
	if ack.Type != "queued" {
		t.Errorf("ack type = %q, want \"queued\"", ack.Type)
	}
	if ack.UUID != item.UUID {
		t.Errorf("ack uuid = %q, want enqueued item's uuid %q (ack must pair with the item)", ack.UUID, item.UUID)
	}
}

func TestHandleMessageInbound_ForceEnqueuesWhenIdle(t *testing.T) {
	c := newTestConnector(t)
	mock := c.mock()
	mock.isBusyFn = func() bool { return false }

	c.handleMessageInbound("hi", nil, false, true)

	if !waitFor(time.Second, func() bool {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		return len(mock.enqueueCalls) == 1
	}) {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		t.Fatalf("enqueueCalls len = %d, want 1", len(mock.enqueueCalls))
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.enqueueCalls[0].Value != "hi" {
		t.Errorf("enqueued Value = %q, want %q", mock.enqueueCalls[0].Value, "hi")
	}
	if len(mock.queryCalls) != 0 {
		t.Errorf("queryCalls = %d, want 0", len(mock.queryCalls))
	}
}

func TestRegisterChatWS_EnqueueFrameWithAttachment(t *testing.T) {
	c, srv := setupAttachmentServer(t)
	mock := c.mock()
	mock.isBusyFn = func() bool { return false }
	mock.systemPromptFn = func() string { return "" }

	ws := dialChatWS(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/chat")
	drainInitialFrames(t, ws)

	resp := postUpload(t, srv, "photo.png", pngFixture)
	if !uploadImageID.MatchString(resp.ID) {
		t.Fatalf("id = %q, want image id", resp.ID)
	}
	writeWSText(t, ws, map[string]any{
		"type": "enqueue",
		"text": "see this",
		"attachments": []map[string]any{
			{"id": resp.ID, "name": "photo.png", "mime": resp.Mime, "size": resp.Size},
		},
	})

	if !waitFor(2*time.Second, func() bool {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		return len(mock.enqueueCalls) == 1
	}) {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		t.Fatalf("enqueueCalls len = %d, want 1", len(mock.enqueueCalls))
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	blocks := mock.enqueueCalls[0].Content
	if len(blocks) != 2 {
		t.Fatalf("enqueued Content blocks = %d, want 2 (text + image)", len(blocks))
	}
	if blocks[0].Type != types.ContentTypeText || blocks[0].Text != "see this" {
		t.Errorf("blocks[0] = %v, want text \"see this\"", blocks[0])
	}
	if blocks[1].Type != types.ContentTypeImage {
		t.Errorf("blocks[1].Type = %v, want image", blocks[1].Type)
	}
	if len(mock.queryCalls) != 0 {
		t.Errorf("queryCalls = %d, want 0", len(mock.queryCalls))
	}
}

func TestRegisterChatWS_EnqueueFrameMissingAttachmentRejects(t *testing.T) {
	c, srv := setupAttachmentServer(t)
	mock := c.mock()
	mock.isBusyFn = func() bool { return false }

	ws := dialChatWS(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/chat")
	drainInitialFrames(t, ws)

	writeWSText(t, ws, map[string]any{
		"type": "enqueue",
		"text": "lost pic",
		"attachments": []map[string]any{
			{"id": "d:deadbeefdeadbeef.txt", "name": "gone.txt", "mime": "text/plain", "size": 3},
		},
	})

	var errFrame struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(readWSMessage(t, ws), &errFrame); err != nil {
		t.Fatalf("unmarshal error frame: %v", err)
	}
	if errFrame.Type != "error" {
		t.Errorf("frame type = %q, want \"error\"", errFrame.Type)
	}
	if !strings.Contains(errFrame.Message, "attachment not found") {
		t.Errorf("error message = %q, want \"attachment not found\" (gate must be shared, not skipped)", errFrame.Message)
	}
	if waitFor(200*time.Millisecond, func() bool {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		return len(mock.enqueueCalls) != 0
	}) {
		t.Error("enqueueCalls landed despite missing attachment")
		return
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.enqueueCalls) != 0 {
		t.Errorf("enqueueCalls = %d, want 0 (rejected frame must not reach the engine)", len(mock.enqueueCalls))
	}
}

func TestHandleMessageInbound_ForceVoiceMarksText(t *testing.T) {
	c := newTestConnector(t)
	mock := c.mock()
	mock.isBusyFn = func() bool { return false }

	c.handleMessageInbound("hi", nil, true, true)

	if !waitFor(time.Second, func() bool {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		return len(mock.enqueueCalls) == 1
	}) {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		t.Fatalf("enqueueCalls len = %d, want 1", len(mock.enqueueCalls))
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if want := ctxbuild.VoiceMsgMarker + "hi"; mock.enqueueCalls[0].Value != want {
		t.Errorf("enqueued Value = %q, want %q", mock.enqueueCalls[0].Value, want)
	}
}
