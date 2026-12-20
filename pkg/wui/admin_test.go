package wui

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"github.com/liuy/gbot/pkg/memory/short"
	"github.com/liuy/gbot/pkg/tool/job"
	"github.com/liuy/gbot/pkg/types"
)

// newAdminTestServer mounts the admin routes on a real HTTP server with a
// connector-backed Probe (mockEngine) and the given Upgrade fake, so the
// REAL RequestRestart gating runs behind the full handler path.
func newAdminTestServer(t *testing.T, c *WUIConnector, upgrade func() error) *httptest.Server {
	return newAdminTestServerDeps(t, c, AdminDeps{
		Probe:   c.BusyReport,
		Upgrade: upgrade,
		Version: AdminVersion{Build: "test-v · test-c"},
	})
}

func newAdminTestServerDeps(t *testing.T, c *WUIConnector, deps AdminDeps) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	RegisterAdminRoutes(mux, deps)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func postAdminRestart(t *testing.T, url string) (int, adminStatePayloadResponse) {
	t.Helper()
	resp, err := http.Post(url+"/api/admin/restart", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /api/admin/restart: %v", err)
	}
	defer resp.Body.Close()
	var body adminStatePayloadResponse
	if resp.StatusCode != http.StatusAccepted {
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode %d body: %v", resp.StatusCode, err)
		}
	}
	return resp.StatusCode, body
}

// adminStatePayloadResponse decodes both the GET state shape and the 409
// BusyReport body (a subset).
type adminStatePayloadResponse struct {
	Busy       bool          `json:"busy"`
	Items      []busyItemRaw `json:"items"`
	Upgradable bool          `json:"upgradable"`
	Reason     string        `json:"reason"`
	Build      string        `json:"build"`
	Phase      string        `json:"phase"`
	LastError  string        `json:"lastError"`
}

type busyItemRaw struct {
	Kind     string `json:"kind"`
	Engine   string `json:"engine"`
	EngineID string `json:"engineId"`
	Session  string `json:"session"`
	Detail   string `json:"detail"`
}

func getAdminRestart(t *testing.T, url string) adminStatePayloadResponse {
	t.Helper()
	resp, err := http.Get(url + "/api/admin/restart")
	if err != nil {
		t.Fatalf("GET /api/admin/restart: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", resp.StatusCode)
	}
	var body adminStatePayloadResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode GET body: %v", err)
	}
	return body
}

// setSlotName labels the connector's mock slot with a display name.
func setSlotName(t *testing.T, c *WUIConnector, name string) {
	t.Helper()
	c.slotsMu.Lock()
	defer c.slotsMu.Unlock()
	s := c.slots["main"]
	if s == nil {
		t.Fatal("no main slot")
	}
	s.name = name
}

func TestAdminRestartPOST_BusyQuery409(t *testing.T) {
	c := newTestConnector(t)
	setSlotName(t, c, "Main")
	c.mock().isBusyFn = func() bool { return true }
	c.mock().SetMessagesFn(func() []types.Message {
		return []types.Message{{
			ID: "u1", Role: types.RoleUser,
			Content: []types.ContentBlock{{Type: types.ContentTypeText, Text: "fix the scanner bug"}},
		}}
	})
	c.mock().queryStartMsgIdxFn = func() int { return 0 }
	c.mock().sessionIDFn = func() string { return "sess-1" }
	c.mock().listSessionsFn = func(int) ([]*short.Session, error) {
		return []*short.Session{{SessionID: "sess-1", Title: "debugging"}}, nil
	}

	upgradeCalled := false
	srv := newAdminTestServer(t, c, func() error { upgradeCalled = true; return nil })

	status, body := postAdminRestart(t, srv.URL)
	if status != http.StatusConflict {
		t.Fatalf("POST status = %d, want 409", status)
	}
	if !body.Busy {
		t.Error("body.busy = false, want true")
	}
	if len(body.Items) != 1 {
		t.Fatalf("items len = %d, want exactly 1 (query only)", len(body.Items))
	}
	item := body.Items[0]
	if item.Kind != "query" {
		t.Errorf("item.kind = %q, want \"query\"", item.Kind)
	}
	if item.EngineID != "main" {
		t.Errorf("item.engineId = %q, want \"main\"", item.EngineID)
	}
	if item.Engine != "Main" {
		t.Errorf("item.engine = %q, want \"Main\" (display name)", item.Engine)
	}
	if item.Session != "debugging" {
		t.Errorf("item.session = %q, want \"debugging\"", item.Session)
	}
	if item.Detail != "fix the scanner bug" {
		t.Errorf("item.detail = %q, want \"fix the scanner bug\"", item.Detail)
	}
	if upgradeCalled {
		t.Error("Upgrade fake was called despite busy report — the 409 path must not start an upgrade")
	}
}

func TestAdminRestartPOST_BusyJob409(t *testing.T) {
	c := newTestConnector(t)
	c.mock().SetJobsFn(func() []*job.JobInfo {
		return []*job.JobInfo{
			{ID: "j1", Status: "running", Command: "npm run build"},
			{ID: "j2", Status: "completed", Command: "make test"},
		}
	})

	srv := newAdminTestServer(t, c, func() error { return nil })

	status, body := postAdminRestart(t, srv.URL)
	if status != http.StatusConflict {
		t.Fatalf("POST status = %d, want 409", status)
	}
	if len(body.Items) != 1 {
		t.Fatalf("items len = %d, want exactly 1 (running job only, completed excluded)", len(body.Items))
	}
	item := body.Items[0]
	if item.Kind != "job" {
		t.Errorf("item.kind = %q, want \"job\"", item.Kind)
	}
	if item.Detail != "npm run build" {
		t.Errorf("item.detail = %q, want \"npm run build\"", item.Detail)
	}
}

func TestAdminRestartPOST_LongPromptTruncated(t *testing.T) {
	c := newTestConnector(t)
	c.mock().isBusyFn = func() bool { return true }
	// 120 ASCII + 80 CJK runes = 200 runes; a rune-safe cut keeps the
	// first 80 ASCII chars and appends a single ellipsis rune.
	var sb strings.Builder
	for range 120 {
		sb.WriteByte('a')
	}
	for range 80 {
		sb.WriteRune('中')
	}
	long := sb.String()
	c.mock().SetMessagesFn(func() []types.Message {
		return []types.Message{{
			ID: "u1", Role: types.RoleUser,
			Content: []types.ContentBlock{{Type: types.ContentTypeText, Text: long}},
		}}
	})
	c.mock().queryStartMsgIdxFn = func() int { return 0 }

	srv := newAdminTestServer(t, c, func() error { return nil })

	status, body := postAdminRestart(t, srv.URL)
	if status != http.StatusConflict {
		t.Fatalf("POST status = %d, want 409", status)
	}
	if len(body.Items) != 1 {
		t.Fatalf("items len = %d, want 1", len(body.Items))
	}
	detail := body.Items[0].Detail
	n := utf8.RuneCountInString(detail)
	if n > 81 {
		t.Errorf("detail rune count = %d, want <= 81 (80 + ellipsis)", n)
	}
	if !strings.HasSuffix(detail, "…") {
		t.Errorf("detail must end with ellipsis, got %q", detail)
	}
	if !strings.HasPrefix(detail, strings.Repeat("a", 80)) {
		t.Errorf("detail must start with the first 80 ASCII runes, got %q", detail)
	}
}

func TestAdminRestartPOST_SystemEngineIgnored(t *testing.T) {
	c := newTestConnector(t)
	c.mock().isBusyFn = func() bool { return true }
	c.slotsMu.Lock()
	if s := c.slots["main"]; s != nil {
		s.system = true
	}
	c.slotsMu.Unlock()

	srv := newAdminTestServer(t, c, func() error { return nil })

	body := getAdminRestart(t, srv.URL)
	if body.Busy {
		t.Error("GET busy = true, want false (system engine must not block restart)")
	}
	if len(body.Items) != 0 {
		t.Errorf("items len = %d, want 0", len(body.Items))
	}
}

func TestAdminRestartPOST_Idle202TriggersUpgrade(t *testing.T) {
	c := newTestConnector(t)
	upgraded := make(chan struct{}, 1)
	srv := newAdminTestServer(t, c, func() error {
		upgraded <- struct{}{}
		return nil
	})

	resp, err := http.Post(srv.URL+"/api/admin/restart", "application/json", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST status = %d, want 202", resp.StatusCode)
	}
	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode 202 body: %v", err)
	}
	if body.Status != "upgrading" {
		t.Errorf("body.status = %q, want \"upgrading\"", body.Status)
	}
	select {
	case <-upgraded:
	case <-time.After(2 * time.Second): // REAL-TIME — async launch assertion
		t.Fatal("Upgrade fake never fired within 2s after 202")
	}
}

// A failed handover leaves this process serving with no 1012 for the page —
// the GET payload's phase/lastError is the only way the wui learns the
// outcome (2026-12-06: the restart spun "upgrading" forever on failure).
// resetRestartRecord isolates the process-wide attempt record between tests
// that read it (none of these run in parallel).
func resetRestartRecord(t *testing.T) {
	t.Helper()
	restartRecord.set("", "")
	t.Cleanup(func() { restartRecord.set("", "") })
}

func TestAdminRestart_FailedUpgradeSurfacesOnGET(t *testing.T) {
	resetRestartRecord(t)
	c := newTestConnector(t)
	srv := newAdminTestServer(t, c, func() error {
		return errors.New("new child pid=780099 timed out")
	})

	status, _ := postAdminRestart(t, srv.URL)
	if status != http.StatusAccepted {
		t.Fatalf("POST status = %d, want 202", status)
	}
	// The outcome callback runs right after upgrade() returns — a count-bounded
	// retry keeps this off the clock while the goroutine lands the record.
	var body adminStatePayloadResponse
	for range 100 {
		body = getAdminRestart(t, srv.URL)
		if body.Phase == "failed" {
			break
		}
		runtime.Gosched()
	}
	if body.Phase != "failed" {
		t.Fatalf("phase = %q after the failed upgrade, want \"failed\" (body=%+v)", body.Phase, body)
	}
	if body.LastError != "new child pid=780099 timed out" {
		t.Errorf("lastError = %q, want the upgrade error verbatim", body.LastError)
	}
}

// Outcomes that start nothing must not leave a stale "upgrading" record —
// nor erase the previous attempt's failure record.
func TestAdminRestart_BusyDoesNotRecordUpgrading(t *testing.T) {
	resetRestartRecord(t)
	c := newTestConnector(t)
	c.mock().isBusyFn = func() bool { return true }
	srv := newAdminTestServer(t, c, func() error { return nil })

	status, _ := postAdminRestart(t, srv.URL)
	if status != http.StatusConflict {
		t.Fatalf("POST status = %d, want 409", status)
	}
	if body := getAdminRestart(t, srv.URL); body.Phase != "" {
		t.Errorf("phase = %q after a busy refusal, want empty (no attempt started)", body.Phase)
	}
}

func TestAdminRestart_BusyKeepsFailedRecord(t *testing.T) {
	resetRestartRecord(t)
	c := newTestConnector(t)
	srv := newAdminTestServer(t, c, func() error { return errors.New("child timed out") })

	if status, _ := postAdminRestart(t, srv.URL); status != http.StatusAccepted {
		t.Fatalf("POST status = %d, want 202", status)
	}
	var body adminStatePayloadResponse
	for range 100 {
		if body = getAdminRestart(t, srv.URL); body.Phase == "failed" {
			break
		}
		runtime.Gosched()
	}
	if body.Phase != "failed" {
		t.Fatalf("phase = %q after the failed upgrade, want \"failed\"", body.Phase)
	}

	c.mock().isBusyFn = func() bool { return true }
	if status, _ := postAdminRestart(t, srv.URL); status != http.StatusConflict {
		t.Fatalf("second POST status = %d, want 409", status)
	}
	body = getAdminRestart(t, srv.URL)
	if body.Phase != "failed" || body.LastError != "child timed out" {
		t.Errorf("busy refusal erased the failure record: phase=%q lastError=%q", body.Phase, body.LastError)
	}
}

// A second POST while an attempt is in flight joins it: launching again only
// draws tableflip's "upgrade in progress", which the outcome callback would
// record as the LIVE attempt failing.
func TestAdminRestart_SecondPostJoinsInFlightAttempt(t *testing.T) {
	resetRestartRecord(t)
	c := newTestConnector(t)
	release := make(chan struct{})
	var launches atomic.Int32
	srv := newAdminTestServer(t, c, func() error {
		launches.Add(1)
		<-release
		return nil
	})

	if status, _ := postAdminRestart(t, srv.URL); status != http.StatusAccepted {
		t.Fatalf("first POST status = %d, want 202", status)
	}
	// The join branch keys on the record, not on the upgrade goroutine having
	// run — but the launch count below is only meaningful once it has.
	for launches.Load() == 0 {
		runtime.Gosched()
	}
	resp, err := http.Post(srv.URL+"/api/admin/restart", "application/json", nil)
	if err != nil {
		t.Fatalf("second POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("second POST status = %d, want 202 (joins the in-flight attempt)", resp.StatusCode)
	}
	var joinBody struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&joinBody); err != nil {
		t.Fatalf("decode join body: %v", err)
	}
	if joinBody.Status != "upgrading" {
		t.Errorf("join body.status = %q, want \"upgrading\" (the page arms its outcome poll on it)", joinBody.Status)
	}
	if n := launches.Load(); n != 1 {
		t.Fatalf("upgrade launched %d times, want 1", n)
	}
	if body := getAdminRestart(t, srv.URL); body.Phase != "upgrading" {
		t.Fatalf("phase = %q while in flight, want \"upgrading\"", body.Phase)
	}

	close(release)
	var body adminStatePayloadResponse
	for range 100 {
		if body = getAdminRestart(t, srv.URL); body.Phase == "" {
			break
		}
		runtime.Gosched()
	}
	if body.Phase != "" || body.LastError != "" {
		t.Errorf("record after a successful handover start = phase %q lastError %q, want both empty", body.Phase, body.LastError)
	}
}

func TestAdminRestartPOST_Unsupported501(t *testing.T) {
	c := newTestConnector(t)
	srv := newAdminTestServer(t, c, nil)

	resp, err := http.Post(srv.URL+"/api/admin/restart", "application/json", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("POST status = %d, want 501", resp.StatusCode)
	}
	body := getAdminRestart(t, srv.URL)
	if body.Upgradable {
		t.Error("GET upgradable = true with nil Upgrade, want false")
	}
	if body.Build != "test-v · test-c" {
		t.Errorf("GET build = %q, want %q", body.Build, "test-v · test-c")
	}

	// Wired case: non-nil Upgrade must report upgradable.
	srv2 := newAdminTestServer(t, newTestConnector(t), func() error { return nil })
	if body := getAdminRestart(t, srv2.URL); !body.Upgradable {
		t.Error("GET upgradable = false with non-nil Upgrade, want true")
	}
}

func TestAdminRestartPOST_CodedRefusalCarriesCodeAndMessage(t *testing.T) {
	c := newTestConnector(t)
	mux := http.NewServeMux()
	RegisterAdminRoutes(mux, AdminDeps{
		Probe:              c.BusyReport,
		Upgrade:            nil,
		UnsupportedCode:    RefusalTUIMode,
		UnsupportedMessage: "TUI mode cannot hot-restart",
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Post(srv.URL+"/api/admin/restart", "application/json", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("POST status = %d, want 501", resp.StatusCode)
	}
	var refused struct {
		Error  string `json:"error"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&refused); err != nil {
		t.Fatalf("decode 501 body: %v", err)
	}
	if refused.Reason != RefusalTUIMode {
		t.Errorf("501 reason = %q, want code %q (frontend i18n key)", refused.Reason, RefusalTUIMode)
	}
	if refused.Error != "TUI mode cannot hot-restart" {
		t.Errorf("501 error = %q, want the human message for CLI", refused.Error)
	}
	body := getAdminRestart(t, srv.URL)
	if body.Reason != RefusalTUIMode {
		t.Errorf("GET reason = %q, want code %q", body.Reason, RefusalTUIMode)
	}
}

// TestRefusalTUIMode_MatchesBundledFrontend pins the Go↔TS contract: the
// embedded SPA must know the "tui_mode" code (REFUSAL_TUI_MODE in
// web/ui/src/upgrade_mode.ts). The constants are duplicated across
// languages by necessity; this catches silent drift at build time — if the
// frontend renames the code, every TUI refusal degrades to the fallback
// sentence and this test forces the reconciliation.
func TestRefusalTUIMode_MatchesBundledFrontend(t *testing.T) {
	bundle, err := os.ReadFile("assets/index.html")
	if err != nil {
		t.Fatalf("read bundled SPA: %v", err)
	}
	if !bytes.Contains(bundle, []byte(`"tui_mode"`)) {
		t.Error(`bundled frontend does not recognize "tui_mode" — REFUSAL_TUI_MODE drift between Go and TS`)
	}
}

func TestCloseForUpgrade_Sends1012(t *testing.T) {
	c := newTestConnector(t)
	ws := dialAndStore(t, c)

	c.CloseForUpgrade()

	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second)) // REAL-TIME
	_, _, err := ws.ReadMessage()
	closeErr, ok := err.(*websocket.CloseError)
	if !ok {
		t.Fatalf("read after CloseForUpgrade: %v, want CloseError", err)
	}
	if closeErr.Code != 1012 {
		t.Errorf("close code = %d, want 1012 (Service Restart)", closeErr.Code)
	}
}

// ---------------------------------------------------------------------------
// RequestRestart unit tests (plain fakes — no pkg/app dependency).
// ---------------------------------------------------------------------------

func TestRequestRestart_BusyRefusesWithoutUpgrade(t *testing.T) {
	upgradeCalled := false
	outcome, report := RequestRestart(
		func() BusyReport {
			return BusyReport{Busy: true, Items: []BusyItem{{Kind: "query", Engine: "Main", EngineID: "main", Session: "s", Detail: "long job"}}}
		},
		func() error { upgradeCalled = true; return nil },
	)
	if outcome != RestartBusy {
		t.Fatalf("outcome = %v, want RestartBusy", outcome)
	}
	if !report.Busy {
		t.Error("report.Busy = false, want true")
	}
	if len(report.Items) != 1 {
		t.Fatalf("report.Items len = %d, want 1", len(report.Items))
	}
	if report.Items[0].Detail != "long job" {
		t.Errorf("report.Items[0].Detail = %q, want \"long job\"", report.Items[0].Detail)
	}
	if upgradeCalled {
		t.Error("upgrade fake called on busy path — the busy path never launches the goroutine")
	}
}

func TestRequestRestart_IdleStartsUpgrade(t *testing.T) {
	upgraded := make(chan struct{}, 1)
	outcome, report := RequestRestart(
		func() BusyReport { return BusyReport{Busy: false, Items: []BusyItem{}} },
		func() error { upgraded <- struct{}{}; return nil },
	)
	if outcome != RestartStarted {
		t.Fatalf("outcome = %v, want RestartStarted", outcome)
	}
	if report.Busy {
		t.Error("report.Busy = true, want false")
	}
	select {
	case <-upgraded:
	case <-time.After(2 * time.Second): // REAL-TIME — async launch assertion
		t.Fatal("upgrade fake never fired within 2s (must be launched asynchronously)")
	}
}

func TestRequestRestart_NilUpgradeUnsupported(t *testing.T) {
	outcome, _ := RequestRestart(
		func() BusyReport { return BusyReport{Busy: false, Items: []BusyItem{}} },
		nil,
	)
	if outcome != RestartUnsupported {
		t.Fatalf("outcome = %v, want RestartUnsupported", outcome)
	}
}

// TestBusyReport_ItemsNeverNil pins the JSON wire shape: an idle connector
// must serialize items as [], not null (the frontend iterates it).
func TestBusyReport_ItemsNeverNil(t *testing.T) {
	c := newTestConnector(t)
	report := c.BusyReport()
	if report.Busy {
		t.Error("busy = true on idle connector, want false")
	}
	if report.Items == nil {
		t.Fatal("Items = nil, want empty slice (JSON must be [] not null)")
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !bytes.Contains(raw, []byte(`"items":[]`)) {
		t.Errorf("wire shape = %s, want items:[]", raw)
	}
}

// --- stepdown (app-supervised restart handover) ---

func TestStepdown_Idle200ReleasesOnce(t *testing.T) {
	c := newTestConnector(t)
	released := 0
	srv := newAdminTestServerDeps(t, c, AdminDeps{
		Probe: c.BusyReport,
		Stepdown: func() (bool, BusyReport) {
			report := c.BusyReport()
			if report.Busy {
				return true, report
			}
			released++
			return false, report
		},
	})
	resp, err := http.Post(srv.URL+"/api/admin/stepdown", "application/json", nil)
	if err != nil {
		t.Fatalf("POST stepdown: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if released != 1 {
		t.Errorf("released = %d, want 1", released)
	}
}

func TestStepdown_Busy409KeepsLock(t *testing.T) {
	c := newTestConnector(t)
	setSlotName(t, c, "Main")
	c.mock().isBusyFn = func() bool { return true }
	released := false
	srv := newAdminTestServerDeps(t, c, AdminDeps{
		Probe: c.BusyReport,
		Stepdown: func() (bool, BusyReport) {
			report := c.BusyReport()
			if report.Busy {
				return true, report
			}
			released = true
			return false, report
		},
	})
	resp, err := http.Post(srv.URL+"/api/admin/stepdown", "application/json", nil)
	if err != nil {
		t.Fatalf("POST stepdown: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("status = %d, want 409", resp.StatusCode)
	}
	if released {
		t.Error("lock must stay held on busy refusal")
	}
}

func TestStepdown_Nil501(t *testing.T) {
	c := newTestConnector(t)
	srv := newAdminTestServer(t, c, nil)
	resp, err := http.Post(srv.URL+"/api/admin/stepdown", "application/json", nil)
	if err != nil {
		t.Fatalf("POST stepdown: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", resp.StatusCode)
	}
}

// The GET payload carries this process's PID so the supervising app can
// detect the replacement daemon behind a REUSEPORT overlap.
func TestAdminStateGET_CarriesPid(t *testing.T) {
	c := newTestConnector(t)
	srv := newAdminTestServerDeps(t, c, AdminDeps{
		Probe: c.BusyReport,
		PID:   4242,
	})
	resp, err := http.Get(srv.URL + "/api/admin/restart")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	var body struct {
		Pid   int    `json:"pid"`
		Build string `json:"build"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Pid != 4242 {
		t.Errorf("pid = %d, want 4242", body.Pid)
	}
	if body.Build != "" {
		t.Errorf("build must stay top-level, got %q", body.Build)
	}
}

// ---------------------------------------------------------------------------
// BusyReport / activeSessionTitle / inFlightPromptExcerpt / truncateRunes
// (lines 893-997)
// ---------------------------------------------------------------------------

func busyMockA3(id string, busy bool, jobs []*job.JobInfo) *mockEngine {
	return &mockEngine{
		engineIDFn: func() string { return id },
		isBusyFn:   func() bool { return busy },
		jobsFn:     func() []*job.JobInfo { return jobs },
		listSessionsFn: func(int) ([]*short.Session, error) {
			return []*short.Session{{SessionID: "test-session", Title: "Sess-" + id}}, nil
		},
		messagesFn: func() []types.Message {
			return []types.Message{{Role: types.RoleUser, Content: []types.ContentBlock{types.NewTextBlock("prompt-" + id)}}}
		},
		queryStartMsgIdxFn: func() int { return 0 },
	}
}

func TestBusyReportQueryItems(t *testing.T) {
	c := &WUIConnector{pendingAsks: map[string]*types.AskEvent{}}
	c.slots = map[string]*engineSlot{
		"sys":  {engineID: "sys", engine: busyMockA3("sys", true, nil), name: "sys-name", system: true, taskToolIDs: map[string]bool{}},
		"work": {engineID: "work", engine: busyMockA3("work", true, nil), name: "work-name", taskToolIDs: map[string]bool{}},
	}
	// Map iteration order is random: assert on EVERY iteration so an early
	// break at the system slot cannot hide behind a lucky ordering.
	for i := 0; i < 50; i++ {
		rep := c.BusyReport()
		if !rep.Busy || len(rep.Items) != 1 {
			t.Fatalf("iter %d: busy=%v items=%d, want busy with exactly 1 item", i, rep.Busy, len(rep.Items))
		}
		it := rep.Items[0]
		if it.Kind != "query" || it.Engine != "work-name" || it.EngineID != "work" ||
			it.Session != "Sess-work" || it.Detail != "prompt-work" {
			t.Fatalf("iter %d: item = %+v", i, it)
		}
	}
}

func TestBusyReportJobItems(t *testing.T) {
	c := &WUIConnector{pendingAsks: map[string]*types.AskEvent{}}
	c.slots = map[string]*engineSlot{
		"jobs": {engineID: "jobs", engine: busyMockA3("jobs", false, []*job.JobInfo{
			nil,
			{ID: "j-done", Status: "completed", Command: "old-cmd"},
			{ID: "j-run", Status: "running", Command: "cmd-x"},
			{ID: "j-nocmd", Status: "running", Description: "desc-y"},
		}), name: "jobs-name", taskToolIDs: map[string]bool{}},
	}
	rep := c.BusyReport()
	if len(rep.Items) != 2 {
		t.Fatalf("items = %d, want 2 (nil and completed jobs skipped)", len(rep.Items))
	}
	if it := rep.Items[0]; it.Kind != "job" || it.EngineID != "jobs" || it.Detail != "cmd-x" {
		t.Fatalf("first job item = %+v", it)
	}
	if it := rep.Items[1]; it.Detail != "desc-y" {
		t.Fatalf("empty Command must fall back to Description, got %+v", it)
	}
}

// ---------------------------------------------------------------------------
// admin.go
// ---------------------------------------------------------------------------

// Kills admin.go:56 (concurrency/goroutine-remove): a synchronous upgrade
// call would block RequestRestart for the upgrade's full duration.
func TestRequestRestart_UpgradeMustNotBlockCaller(t *testing.T) {
	upgradeReturned := make(chan struct{})
	start := time.Now() // REAL-TIME
	outcome, _ := RequestRestart(
		func() BusyReport { return BusyReport{} },
		func() error { time.Sleep(300 * time.Millisecond); close(upgradeReturned); return nil }, // REAL-TIME
	)
	elapsed := time.Since(start) // REAL-TIME
	if outcome != RestartStarted {
		t.Fatalf("outcome = %v, want RestartStarted", outcome)
	}
	if elapsed > 150*time.Millisecond {
		t.Fatalf("RequestRestart blocked %v on the upgrade call; tableflip blocks until the child is ready, so the launch must be a goroutine", elapsed)
	}
	<-upgradeReturned
}

// Kills admin.go:57 (expression/error-guard), admin.go:57 (conditional/negated,
// together with the success-path test below), admin.go:58 (branch/if) and
// admin.go:58 (statement/remove): a failed upgrade must produce the warn.
func TestRequestRestart_UpgradeFailureWarns(t *testing.T) {
	rec := mutDCaptureSlog(t)
	outcome, _ := RequestRestart(
		func() BusyReport { return BusyReport{} },
		func() error { return errors.New("tableflip: exit status 1") },
	)
	if outcome != RestartStarted {
		t.Fatalf("outcome = %v, want RestartStarted", outcome)
	}
	rec.waitFor(t, slog.LevelWarn, "upgrade: failed", 2*time.Second)
}

// Kills the conditional/negated flavor of admin.go:57 (err == nil would log).
func TestRequestRestart_UpgradeSuccessSilent(t *testing.T) {
	rec := mutDCaptureSlog(t)
	upgradeDone := make(chan struct{})
	outcome, _ := RequestRestart(
		func() BusyReport { return BusyReport{} },
		func() error { close(upgradeDone); return nil },
	)
	if outcome != RestartStarted {
		t.Fatalf("outcome = %v, want RestartStarted", outcome)
	}
	<-upgradeDone
	rec.assertNoneWithin(t, slog.LevelWarn, "upgrade: failed", 150*time.Millisecond)
}

// Kills admin.go:54 (statement/return): the unsupported outcome must still
// hand the caller the busy report (409/501 bodies reuse it).
func TestRequestRestart_UnsupportedCarriesReport(t *testing.T) {
	outcome, report := RequestRestart(
		func() BusyReport {
			return BusyReport{Busy: false, Items: []BusyItem{{Kind: "job", EngineID: "main", Detail: "make test"}}}
		},
		nil,
	)
	if outcome != RestartUnsupported {
		t.Fatalf("outcome = %v, want RestartUnsupported", outcome)
	}
	if report.Busy {
		t.Error("report.Busy = true, want false")
	}
	if len(report.Items) != 1 {
		t.Fatalf("report.Items len = %d, want 1 (the report must be passed through, not zeroed)", len(report.Items))
	}
	if report.Items[0].Detail != "make test" {
		t.Errorf("report.Items[0].Detail = %q, want %q", report.Items[0].Detail, "make test")
	}
}

// Kills admin.go:61 (statement/return, both entries): the started outcome must
// return the probe's report, not a zero BusyReport.
func TestRequestRestart_StartedCarriesReport(t *testing.T) {
	outcome, report := RequestRestart(
		func() BusyReport {
			return BusyReport{Busy: false, Items: []BusyItem{{Kind: "query", EngineID: "main", Detail: "scan"}}}
		},
		func() error { return nil },
	)
	if outcome != RestartStarted {
		t.Fatalf("outcome = %v, want RestartStarted", outcome)
	}
	if len(report.Items) != 1 {
		t.Fatalf("report.Items len = %d, want 1 (the report must be passed through, not zeroed)", len(report.Items))
	}
	if report.Items[0].Detail != "scan" {
		t.Errorf("report.Items[0].Detail = %q, want %q", report.Items[0].Detail, "scan")
	}
}

// Kills admin.go:113 (statement/remove: Cache-Control header) and
// admin.go:115 (composite/field-clear: embedded BusyReport zeroed).
func TestAdminGET_NoStoreHeaderAndBusyState(t *testing.T) {
	srv := newAdminTestServerDeps(t, newTestConnector(t), AdminDeps{
		Probe: func() BusyReport {
			return BusyReport{Busy: true, Items: []BusyItem{{Kind: "query", EngineID: "main", Detail: "scanning files"}}}
		},
	})
	resp, err := http.Get(srv.URL + "/api/admin/restart")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store (state must not be cached across a restart)", cc)
	}
	var body adminStatePayloadResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if !body.Busy {
		t.Error("busy = false, want true (probe result must reach the payload)")
	}
	if len(body.Items) != 1 || body.Items[0].Detail != "scanning files" {
		t.Errorf("items = %+v, want one entry with detail %q", body.Items, "scanning files")
	}
}

// Kills admin.go:125 (composite/field-clear: 501 error field) and
// admin.go:134 (composite/field-clear: stepped_down status field).
func TestAdminStepdown_Bodies(t *testing.T) {
	c := newTestConnector(t)

	nilSrv := newAdminTestServerDeps(t, c, AdminDeps{Probe: c.BusyReport})
	resp, err := http.Post(nilSrv.URL+"/api/admin/stepdown", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("nil Stepdown status = %d, want 501", resp.StatusCode)
	}
	var refused struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&refused); err != nil {
		t.Fatal(err)
	}
	if refused.Error != "stepdown not supported: no supervisor owns this daemon" {
		t.Errorf("501 error = %q, want the supervisor sentence", refused.Error)
	}

	idleSrv := newAdminTestServerDeps(t, c, AdminDeps{
		Probe:    c.BusyReport,
		Stepdown: func() (bool, BusyReport) { return false, BusyReport{} },
	})
	resp2, err := http.Post(idleSrv.URL+"/api/admin/stepdown", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("idle Stepdown status = %d, want 200", resp2.StatusCode)
	}
	var ok struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&ok); err != nil {
		t.Fatal(err)
	}
	if ok.Status != "stepped_down" {
		t.Errorf("200 status field = %q, want stepped_down", ok.Status)
	}
}

// Kills admin.go:144 (branch/if) and admin.go:144 (statement/remove): an empty
// UnsupportedMessage must fall back to the platform sentence.
func TestAdminRestartPOST_UnsupportedDefaultMessage(t *testing.T) {
	srv := newAdminTestServerDeps(t, newTestConnector(t), AdminDeps{Probe: newTestConnector(t).BusyReport})
	resp, err := http.Post(srv.URL+"/api/admin/restart", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", resp.StatusCode)
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.Error != "restart not supported on this platform" {
		t.Errorf("error = %q, want the default platform sentence", body.Error)
	}
}

// --- shutdown (gbot stop's endpoint) ---

// The 202 must be on the wire BEFORE the shutdown trigger fires: the client
// sees its ack while the process is still alive. If the implementation
// skipped the Flush or shut down first, the POST could not return before
// shutdownCh closes, and the order assertions below flip red.
func TestAdminShutdownPOST_AckBeforeShutdown(t *testing.T) {
	old := shutdownAckDelay
	shutdownAckDelay = 500 * time.Millisecond
	t.Cleanup(func() { shutdownAckDelay = old })

	shutdownCh := make(chan struct{})
	srv := newAdminTestServerDeps(t, newTestConnector(t), AdminDeps{
		Probe:    func() BusyReport { return BusyReport{} },
		Shutdown: func() { close(shutdownCh) },
	})
	type ack struct {
		status int
		err    error
	}
	ackCh := make(chan ack, 1)
	go func() {
		resp, err := http.Post(srv.URL+"/api/admin/shutdown", "application/json", nil)
		a := ack{err: err}
		if err == nil {
			a.status = resp.StatusCode
			_ = resp.Body.Close()
		}
		ackCh <- a
	}()

	select {
	case got := <-ackCh:
		if got.err != nil {
			t.Fatalf("POST shutdown: %v", got.err)
		}
		if got.status != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", got.status)
		}
	case <-time.After(2 * time.Second): // REAL-TIME: bounded wait for the flushed 202
		t.Fatal("POST never returned — the 202 was never flushed")
	}

	select {
	case <-shutdownCh:
		t.Fatal("shutdown fired before the client got its 202 — the ack lost the race against os.Exit")
	default:
	}

	select {
	case <-shutdownCh:
	case <-time.After(2 * time.Second): // REAL-TIME: bounded wait for the ack-delayed shutdown
		t.Fatal("Shutdown was never invoked after the ack delay")
	}
}

// Stop means stop: a busy daemon still answers 202 and reports the busy
// jobs — the deliberate contrast to restart's 409 refusal, pinned here.
func TestAdminShutdownPOST_BusyStill202AndReports(t *testing.T) {
	shutdowns := 0
	want := BusyReport{Busy: true, Items: []BusyItem{
		{Kind: "query", Engine: "Main", EngineID: "main", Session: "debugging", Detail: "fix the scanner bug"},
		{Kind: "job", Engine: "Side", EngineID: "side", Detail: "npm run build"},
	}}
	shutdownCh := make(chan struct{})
	srv := newAdminTestServerDeps(t, newTestConnector(t), AdminDeps{
		Probe:    func() BusyReport { return want },
		Shutdown: func() { shutdowns++; close(shutdownCh) },
	})
	resp, err := http.Post(srv.URL+"/api/admin/shutdown", "application/json", nil)
	if err != nil {
		t.Fatalf("POST shutdown: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 even when busy (stop must not be refused)", resp.StatusCode)
	}
	var body struct {
		Status string     `json:"status"`
		Busy   bool       `json:"busy"`
		Items  []BusyItem `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Status != "shutting_down" {
		t.Errorf("status = %q, want shutting_down", body.Status)
	}
	if !body.Busy {
		t.Error("busy = false, want the busy report surfaced at top level")
	}
	if len(body.Items) != 2 {
		t.Fatalf("items = %d, want both busy jobs reported", len(body.Items))
	}
	if body.Items[0] != want.Items[0] || body.Items[1] != want.Items[1] {
		t.Errorf("items = %+v, want %+v", body.Items, want.Items)
	}
	// The ack delay keeps the handler alive briefly after the response; the
	// trigger fires once it elapses.
	select {
	case <-shutdownCh:
	case <-time.After(2 * time.Second): // REAL-TIME: bounded wait for the ack-delayed shutdown
		t.Fatal("Shutdown never invoked")
	}
	if shutdowns != 1 {
		t.Errorf("Shutdown called %d times, want exactly 1 (busy jobs are reported, never block)", shutdowns)
	}
}

func TestAdminShutdownPOST_NilDep501(t *testing.T) {
	srv := newAdminTestServerDeps(t, newTestConnector(t), AdminDeps{
		Probe: func() BusyReport { return BusyReport{} },
	})
	resp, err := http.Post(srv.URL+"/api/admin/shutdown", "application/json", nil)
	if err != nil {
		t.Fatalf("POST shutdown: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", resp.StatusCode)
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.Error != "shutdown not supported: this daemon has no shutdown trigger" {
		t.Errorf("error = %q, want the no-trigger sentence", body.Error)
	}
}

// The ack delay must stay wide enough for the flushed 202 to reach a
// loopback client before the shutdown call, yet short enough not to stall
// `gbot stop`; the default is pinned like the other package-var timers.
func TestPinShutdownAckDelay(t *testing.T) {
	if shutdownAckDelay != 100*time.Millisecond {
		t.Errorf("shutdownAckDelay = %v, want 100ms", shutdownAckDelay)
	}
}
