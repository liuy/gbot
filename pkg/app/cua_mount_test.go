package app

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// cua_mount_test.go pins the D2 route recipe (ServeMux precedence: method
// patterns beat the bare path, the bare path beats the SPA's "/") and the
// non-Windows stub answering through the mount.

// TestMountCuaRoutes_Precedence: with a SPA-like "/" registered first,
// GET/PUT /cua → 405 + Allow, POST /cua reaches the engine.
func TestMountCuaRoutes_Precedence(t *testing.T) {
	localEngine, shutdown, h, err := newCuaEngineParts()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(shutdown)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("spa"))
	})
	mountCuaRoutes(mux, h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch} {
		req, _ := http.NewRequest(method, srv.URL+"/cua", nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s /cua = %d, want 405", method, res.StatusCode)
		}
		if allow := res.Header.Get("Allow"); allow != "POST, DELETE" {
			t.Fatalf("Allow = %q", allow)
		}
	}
	// POST initialize reaches the engine (the Linux stub backend still
	// serves MCP): a JSON-RPC result naming gbot-cua comes back.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/cua",
		bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"t","version":"0"}}}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("initialize = %d", res.StatusCode)
	}
	// With both accept types offered the SDK answers as an SSE event
	// stream; the initialize result rides the data: line.
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	var dataLine []byte
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("data:")) {
			dataLine = bytes.TrimSpace(line[len("data:"):])
			break
		}
	}
	if dataLine == nil {
		dataLine = raw
	}
	var body struct {
		Result struct {
			ServerInfo struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal(dataLine, &body); err != nil {
		t.Fatalf("initialize body: %v (%.120s)", err, raw)
	}
	if body.Result.ServerInfo.Name != "gbot-cua" {
		t.Fatalf("initialize name = %q", body.Result.ServerInfo.Name)
	}

	// The localEngine factory hands back a live server (the in-process dial
	// target the cua host uses).
	if localEngine == nil {
		t.Fatal("localEngine factory is nil")
	}
	if srvGot, _, err := localEngine(); err != nil || srvGot == nil {
		t.Fatalf("localEngine() = %v, %v", srvGot, err)
	}
}
