package repl

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestReplScriptPreload(t *testing.T) {
	SetReplScripts([]ReplScript{
		{Name: "t:harness.js", Source: "globalThis.browser = { ping: () => 42 };"},
	})
	defer SetReplScripts(nil)
	s := newTestSession(t)
	output, _, err := s.Execute(context.Background(), `console.log(String(browser.ping()))`, "", nil, 10000, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := strings.TrimSpace(output); got != "42" {
		t.Errorf("browser.ping() output = %q, want 42", output)
	}
}

// Scripts are per-session: state agents hang off the harness object (SKILL.md
// teaches globalThis state) must survive every Execute in the same session.
func TestReplScript_EvaluatedOncePerSession(t *testing.T) {
	SetReplScripts([]ReplScript{
		{Name: "t:once.js", Source: "globalThis.browser = { state: [] };"},
	})
	defer SetReplScripts(nil)
	s := newTestSession(t)
	ctx := context.Background()

	out1, _, err := s.Execute(ctx, `browser.state.push("first"); console.log(String(browser.state.length))`, "", nil, 10000, nil)
	if err != nil {
		t.Fatalf("first Execute: %v", err)
	}
	if got := strings.TrimSpace(out1); got != "1" {
		t.Errorf("after first Execute browser.state.length = %q, want 1", out1)
	}

	out2, _, err := s.Execute(ctx, `browser.state.push("second"); console.log(String(browser.state.length))`, "", nil, 10000, nil)
	if err != nil {
		t.Fatalf("second Execute: %v", err)
	}
	// A re-evaluation would replace browser and the length would reset to 1.
	if got := strings.TrimSpace(out2); got != "2" {
		t.Errorf("after second Execute browser.state.length = %q, want 2 — harness state must survive across Executes", out2)
	}
}

func TestReplScript_BrokenSkipped(t *testing.T) {
	SetReplScripts([]ReplScript{
		{Name: "t:broken.js", Source: "this is not } javascript"},
		{Name: "t:ok.js", Source: "globalThis.__marker = 'alive';"},
	})
	defer SetReplScripts(nil)
	s := newTestSession(t)
	output, _, err := s.Execute(context.Background(), `console.log(__marker)`, "", nil, 10000, nil)
	if err != nil {
		t.Fatalf("Execute after broken script: %v", err)
	}
	if got := strings.TrimSpace(output); got != "alive" {
		t.Errorf("__marker output = %q, want alive", output)
	}
}

// The exported getter must mirror what was set and hand out a copy — the
// app-side wiring pin reads it from outside the package.
func TestReplScripts_GetterRoundTrip(t *testing.T) {
	SetReplScripts([]ReplScript{{Name: "t:get.js", Source: "x"}})
	defer SetReplScripts(nil)
	got := ReplScripts()
	if len(got) != 1 || got[0].Name != "t:get.js" || got[0].Source != "x" {
		t.Fatalf("ReplScripts() = %+v, want the one script that was set", got)
	}
	got[0].Source = "clobbered"
	if again := ReplScripts(); len(again) != 1 || again[0].Source != "x" {
		t.Errorf("ReplScripts() handed out the live slice: %+v, want the stored source", again)
	}
	SetReplScripts(nil)
	if again := ReplScripts(); len(again) != 0 {
		t.Errorf("ReplScripts() after clearing = %+v, want empty", again)
	}
}

func TestReplScript_CanReadAllTools(t *testing.T) {
	SetReplScripts([]ReplScript{
		{Name: "t:h.js", Source: "globalThis.browser = { toolCount: () => ALL_TOOLS.length };"},
	})
	defer SetReplScripts(nil)
	s := newTestSession(t)
	output, _, err := s.Execute(context.Background(), `console.log(String(browser.toolCount() >= 0))`, "", nil, 10000, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(output, "true") {
		t.Errorf("harness cannot see ALL_TOOLS, output = %q", output)
	}
}

// ---------------------------------------------------------------------------
// apps plugin harness (plugins/apps/repls/harness.js)
// ---------------------------------------------------------------------------

// The apps tests load the real shipped harness file, not a copy — a fix to
// the file that breaks an invariant must redden here, and vice versa.
func loadAppsHarnessSource(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../../plugins/apps/repls/harness.js")
	if err != nil {
		t.Fatalf("read apps harness.js: %v", err)
	}
	return string(data)
}

func newAppsHarnessSession(t *testing.T) *Session {
	t.Helper()
	SetReplScripts([]ReplScript{{Name: "apps/harness.js", Source: loadAppsHarnessSource(t)}})
	t.Cleanup(func() { SetReplScripts(nil) })
	return newTestSession(t)
}

// appsRecorder returns a tool executor answering from the canned envelopes
// (keyed by full tool name) plus a snapshot reader for the recorded calls.
func appsRecorder(t *testing.T, replies map[string]string) (ToolCallFn, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var calls []string
	fn := func(_ context.Context, name, argsJSON string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, name+" "+argsJSON)
		resp, ok := replies[name]
		if !ok {
			t.Fatalf("unexpected tool call: %s (args: %s)", name, argsJSON)
		}
		return resp, nil
	}
	return fn, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), calls...)
	}
}

// ocToolLister advertises the five code-mode Open Connector tools the
// harness routes to; the LLM never sees them, only tools.*.
func ocToolLister() []ToolMeta {
	names := []string{"search_actions", "get_action_guide", "execute_action", "list_apps", "list_connections"}
	metas := make([]ToolMeta, 0, len(names))
	for _, n := range names {
		metas = append(metas, ToolMeta{Name: "mcp__plugin_apps_oc__" + n})
	}
	return metas
}

// jsErrorMessage returns the message of the "[JS Error] Error: <msg>" line
// with stack frames dropped, so assertions pin the message and not the
// harness's line numbers.
func jsErrorMessage(output string) string {
	for line := range strings.SplitSeq(output, "\n") {
		if msg, ok := strings.CutPrefix(line, "[JS Error] Error: "); ok {
			return msg
		}
	}
	return ""
}

// The engine hands valid-JSON tool results to JS as real objects — the
// primary live shape: envelope parsed by the bridge, harness returns data
// as-is with nextCursor riding on the array.
func TestReplScript_AppsHarnessSearchSuccess(t *testing.T) {
	toolFn, calls := appsRecorder(t, map[string]string{
		"mcp__plugin_apps_oc__search_actions": `{"ok":true,"data":[{"id":"gmail.send_email","description":"Send an email","available":true},{"id":"gmail.search","description":"Search mail","available":false}],"nextCursor":"cur-2"}`,
	})
	s := newAppsHarnessSession(t)
	output, _, err := s.Execute(context.Background(), `
const r = await apps.search("send email", "gmail");
console.log("isArray:" + Array.isArray(r));
console.log("n:" + r.length);
console.log("id0:" + r[0].id);
console.log("desc0:" + r[0].description);
console.log("avail0:" + r[0].available);
console.log("avail1:" + r[1].available);
console.log("cursor:" + r.nextCursor);
`, "", toolFn, 10000, ocToolLister)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	want := strings.Join([]string{
		"isArray:true",
		"n:2",
		"id0:gmail.send_email",
		"desc0:Send an email",
		"avail0:true",
		"avail1:false",
		"cursor:cur-2",
	}, "\n")
	if got := strings.TrimSpace(output); got != want {
		t.Errorf("search output = %q, want %q", got, want)
	}
	gotCalls := calls()
	wantCall := `mcp__plugin_apps_oc__search_actions {"limit":5,"query":"send email","service":"gmail"}`
	if len(gotCalls) != 1 || gotCalls[0] != wantCall {
		t.Errorf("tool calls = %v, want exactly [%s] (default limit, explicit service)", gotCalls, wantCall)
	}
}

// guide/run/connections mapping, including connectionName omission when the
// caller leaves it out (a null key would trip server-side validation).
func TestReplScript_AppsHarnessGuideRunConnections(t *testing.T) {
	toolFn, calls := appsRecorder(t, map[string]string{
		"mcp__plugin_apps_oc__get_action_guide": `{"ok":true,"data":{"capability":"mail","markdown":"# send_email\n- to: string\n- subject: string"}}`,
		"mcp__plugin_apps_oc__execute_action":   `{"ok":true,"data":{"messageId":"m-123"}}`,
		"mcp__plugin_apps_oc__list_connections": `{"ok":true,"data":[{"name":"work","email":"liuy@example.com"}]}`,
	})
	s := newAppsHarnessSession(t)
	output, _, err := s.Execute(context.Background(), `
const g = await apps.guide("gmail.send_email");
console.log("cap:" + g.capability);
console.log("md:" + g.markdown.split("\n")[0]);
const r1 = await apps.run("gmail.send_email", {to: "a@b.c", subject: "hi"}, "work");
console.log("run1:" + r1.messageId);
const r2 = await apps.run("gmail.send_email", {to: "c@d.e", subject: "yo"});
console.log("run2:" + r2.messageId);
const r3 = await apps.run("gmail.send_email");
console.log("run3:" + r3.messageId);
const c = await apps.connections("gmail");
console.log("conn:" + c[0].name + "/" + c[0].email);
`, "", toolFn, 10000, ocToolLister)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	want := strings.Join([]string{
		"cap:mail",
		"md:# send_email",
		"run1:m-123",
		"run2:m-123",
		"run3:m-123",
		"conn:work/liuy@example.com",
	}, "\n")
	if got := strings.TrimSpace(output); got != want {
		t.Errorf("guide/run/connections output = %q, want %q", got, want)
	}
	// An omitted input goes as {} (the gateway rejects null) and an omitted
	// connectionName is left out entirely.
	wantCalls := []string{
		`mcp__plugin_apps_oc__get_action_guide {"actionId":"gmail.send_email"}`,
		`mcp__plugin_apps_oc__execute_action {"actionId":"gmail.send_email","connectionName":"work","input":{"subject":"hi","to":"a@b.c"}}`,
		`mcp__plugin_apps_oc__execute_action {"actionId":"gmail.send_email","input":{"subject":"yo","to":"c@d.e"}}`,
		`mcp__plugin_apps_oc__execute_action {"actionId":"gmail.send_email","input":{}}`,
		`mcp__plugin_apps_oc__list_connections {"service":"gmail"}`,
	}
	gotCalls := calls()
	if len(gotCalls) != len(wantCalls) {
		t.Fatalf("tool calls = %v, want %v", gotCalls, wantCalls)
	}
	for i := range wantCalls {
		if gotCalls[i] != wantCalls[i] {
			t.Errorf("tool call %d = %q, want %q", i, gotCalls[i], wantCalls[i])
		}
	}
}

// apps.list composes over the two built-ins on top of the oc tools: Read for
// the managed service's state.json, Web for the gateway's /api/connections.
func appsListToolLister() []ToolMeta {
	return append(ocToolLister(), ToolMeta{Name: "Read"}, ToolMeta{Name: "Web"})
}

// appsStateJSON mirrors ~/.gbot/plugins/data/apps/services/oc/state.json;
// the harness consumes proxyPort only.
const appsStateJSON = `{"hostPort":34567,"proxyPort":41001,"image":"ghcr.io/oomol-lab/open-connector:v1.11.0","keepData":true,"volumeFrom":"/home/u/.gbot/plugins/data/apps/oc-data","updatedAt":"2026-11-28T14:40:01Z"}`

// appsConnectionsJSON mirrors GET /api/connections as measured against the
// live gateway: a bare array of connection rows, displayName nested under
// profile, and no status on the virtual no-auth entries. The last row is a
// defensive shape the gateway does not emit today: a virtual entry with no
// profile at all, so displayName has to fall back to the service id.
const appsConnectionsJSON = `[
{"id":"github:work","service":"github","connectionName":"work","authType":"oauth","configured":true,"virtual":false,"default":true,"profile":{"accountId":"u1","displayName":"GitHub Work Public","grantedScopes":["repo"]},"status":"active"},
{"id":"gmail:default","service":"gmail","connectionName":"default","authType":"oauth","configured":false,"virtual":false,"default":true,"profile":{"accountId":"u2","displayName":"Gmail","grantedScopes":[]},"status":"reauth_required"},
{"id":"hackernews:default","service":"hackernews","connectionName":"default","authType":"no_auth","configured":true,"virtual":true,"default":true,"profile":{"accountId":"","displayName":"Hacker News Public","grantedScopes":[]}},
{"id":"slack:default","service":"slack","connectionName":"default","authType":"oauth","configured":false,"virtual":false,"default":true,"profile":{"accountId":"u3","displayName":"Slack","grantedScopes":["chat:write"]}},
{"id":"wikipedia:default","service":"wikipedia","connectionName":"default","authType":"no_auth","configured":true,"virtual":true,"default":true}
]`

// apps.list = usable apps only: logged in (status "active") or no-login
// (virtual), mapped to exactly {service, displayName}; displayName falls back
// to the service id when the row has no profile. reauth_required and
// disconnected rows drop out.
func TestReplScript_AppsHarnessListUsable(t *testing.T) {
	toolFn, calls := appsRecorder(t, map[string]string{
		"Read": appsStateJSON,
		"Web":  appsConnectionsJSON,
	})
	s := newAppsHarnessSession(t)
	output, _, err := s.Execute(context.Background(), `
const a = await apps.list();
console.log("isArray:" + Array.isArray(a));
console.log("n:" + a.length);
console.log("svc0:" + a[0].service + "/" + a[0].displayName);
console.log("svc1:" + a[1].service + "/" + a[1].displayName);
console.log("svc2:" + a[2].service + "/" + a[2].displayName);
console.log("keys:" + Object.keys(a[2]).join(","));
`, "", toolFn, 10000, appsListToolLister)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	want := strings.Join([]string{
		"isArray:true",
		"n:3",
		"svc0:github/GitHub Work Public",
		"svc1:hackernews/Hacker News",
		"svc2:wikipedia/wikipedia",
		"keys:service,displayName",
	}, "\n")
	if got := strings.TrimSpace(output); got != want {
		t.Errorf("list output = %q, want %q", got, want)
	}
	assertReadThenWeb(t, calls())
}

// The double-encoded bridge shape (JSON arriving as a JS string) must parse
// on both hops — neither Read nor Web may be assumed to yield an object.
func TestReplScript_AppsHarnessListStringWire(t *testing.T) {
	toolFn, _ := appsRecorder(t, map[string]string{
		"Read": strconv.Quote(appsStateJSON),
		"Web":  strconv.Quote(appsConnectionsJSON),
	})
	s := newAppsHarnessSession(t)
	output, _, err := s.Execute(context.Background(), `
const a = await apps.list();
console.log("n:" + a.length);
console.log("svc0:" + a[0].service + "/" + a[0].displayName);
`, "", toolFn, 10000, appsListToolLister)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	want := strings.Join([]string{"n:3", "svc0:github/GitHub Work Public"}, "\n")
	if got := strings.TrimSpace(output); got != want {
		t.Errorf("string-wire list output = %q, want %q", got, want)
	}
}

// Web absent is reported the same way as an absent Read: by name.
func TestReplScript_AppsHarnessListMissingWeb(t *testing.T) {
	toolFn, _ := appsRecorder(t, map[string]string{"Read": appsStateJSON})
	s := newAppsHarnessSession(t)
	readOnly := func() []ToolMeta { return append(ocToolLister(), ToolMeta{Name: "Read"}) }
	output, _, err := s.Execute(context.Background(), `await apps.list()`, "", toolFn, 10000, readOnly)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got, want := jsErrorMessage(output), "tool missing: Web"; got != want {
		t.Errorf("missing Web error = %q, want %q (output %q)", got, want, output)
	}
}

// Read absent from the inventory is a tool problem, not a service one: the
// throw names the missing tool instead of wrapping the TypeError as "not
// ready", which would send the conversation chasing the connector service.
func TestReplScript_AppsHarnessListMissingRead(t *testing.T) {
	toolFn, _ := appsRecorder(t, map[string]string{})
	s := newAppsHarnessSession(t)
	output, _, err := s.Execute(context.Background(), `await apps.list()`, "", toolFn, 10000, ocToolLister)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got, want := jsErrorMessage(output), "tool missing: Read"; got != want {
		t.Errorf("missing Read error = %q, want %q (output %q)", got, want, output)
	}
}

// No state.json (service not up) or a state without a proxy port: throw
// "not ready" carrying the cause, and never fall back to the provider catalog.
func TestReplScript_AppsHarnessListNotReady(t *testing.T) {
	t.Run("missing state.json", func(t *testing.T) {
		toolFn := func(_ context.Context, name, argsJSON string) (string, error) {
			if name != "Read" {
				t.Fatalf("unexpected tool call %s (args %s): list must not fall back to the catalog", name, argsJSON)
			}
			return "", errors.New("file does not exist: /home/u/.gbot/plugins/data/apps/services/oc/state.json")
		}
		s := newAppsHarnessSession(t)
		output, _, err := s.Execute(context.Background(), `await apps.list()`, "", toolFn, 10000, appsListToolLister)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		want := "connector service not ready: file does not exist: /home/u/.gbot/plugins/data/apps/services/oc/state.json"
		if got := jsErrorMessage(output); got != want {
			t.Errorf("missing state error = %q, want %q (output %q)", got, want, output)
		}
	})
	t.Run("state without proxyPort", func(t *testing.T) {
		toolFn, calls := appsRecorder(t, map[string]string{"Read": `{"hostPort":34567,"image":"x"}`})
		s := newAppsHarnessSession(t)
		output, _, err := s.Execute(context.Background(), `await apps.list()`, "", toolFn, 10000, appsListToolLister)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if got, want := jsErrorMessage(output), "connector service not ready"; got != want {
			t.Errorf("no-proxyPort error = %q, want %q (output %q)", got, want, output)
		}
		if gotCalls := calls(); len(gotCalls) != 1 || !strings.HasPrefix(gotCalls[0], "Read ") {
			t.Errorf("tool calls = %v, want only Read", gotCalls)
		}
	})
}

// A failed /api/connections fetch throws: non-JSON verbatim, a JSON
// non-array (the gateway's failure envelope) with its body spelled out.
// Neither path reaches list_apps.
func TestReplScript_AppsHarnessListBadConnections(t *testing.T) {
	t.Run("non-json", func(t *testing.T) {
		toolFn, calls := appsRecorder(t, map[string]string{"Read": appsStateJSON, "Web": `<html><body>502 Bad Gateway</body></html>`})
		s := newAppsHarnessSession(t)
		output, _, err := s.Execute(context.Background(), `await apps.list()`, "", toolFn, 10000, appsListToolLister)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if got, want := jsErrorMessage(output), "<html><body>502 Bad Gateway</body></html>"; got != want {
			t.Errorf("non-json error = %q, want %q (output %q)", got, want, output)
		}
		assertReadThenWeb(t, calls())
	})
	// JSON.stringify on a bridged Go map emits keys in map order, so the
	// envelope's fields are asserted one by one rather than as one string.
	t.Run("json non-array", func(t *testing.T) {
		toolFn, calls := appsRecorder(t, map[string]string{"Read": appsStateJSON, "Web": `{"success":false,"errorCode":"unauthorized","message":"missing bearer"}`})
		s := newAppsHarnessSession(t)
		output, _, err := s.Execute(context.Background(), `await apps.list()`, "", toolFn, 10000, appsListToolLister)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		got := jsErrorMessage(output)
		if !strings.HasPrefix(got, "/api/connections returned no list: {") || !strings.HasSuffix(got, "}") {
			t.Errorf("non-array error = %q, want the /api/connections prefix + body (output %q)", got, output)
		}
		for _, field := range []string{`"success":false`, `"errorCode":"unauthorized"`, `"message":"missing bearer"`} {
			if !strings.Contains(got, field) {
				t.Errorf("non-array error %q lacks %s", got, field)
			}
		}
		assertReadThenWeb(t, calls())
	})
}

// assertReadThenWeb pins the exact two built-in calls list() makes and that
// nothing else (the catalog in particular) was consulted.
func assertReadThenWeb(t *testing.T, gotCalls []string) {
	t.Helper()
	wantCalls := []string{
		`Read {"file_path":"~/.gbot/plugins/data/apps/services/oc/state.json"}`,
		`Web {"query":"http://127.0.0.1:41001/api/connections"}`,
	}
	if len(gotCalls) != len(wantCalls) {
		t.Fatalf("tool calls = %v, want %v (no catalog fallback)", gotCalls, wantCalls)
	}
	for i := range wantCalls {
		if gotCalls[i] != wantCalls[i] {
			t.Errorf("tool call %d = %q, want %q", i, gotCalls[i], wantCalls[i])
		}
	}
}

// apps.browse is the catalog listing under its new name: default limit 20,
// query key only when given, .nextCursor riding along for paging — and no
// dependency on the built-ins list() composes over.
func TestReplScript_AppsHarnessBrowse(t *testing.T) {
	toolFn, calls := appsRecorder(t, map[string]string{
		"mcp__plugin_apps_oc__list_apps": `{"ok":true,"data":[{"service":"gmail","displayName":"Gmail"},{"service":"slack","displayName":"Slack"}],"nextCursor":"20"}`,
	})
	s := newAppsHarnessSession(t)
	output, _, err := s.Execute(context.Background(), `
const a = await apps.browse();
console.log("n:" + a.length);
console.log("svc0:" + a[0].service + "/" + a[0].displayName);
console.log("cursor:" + a.nextCursor);
const b = await apps.browse("chat");
console.log("svc1:" + b[1].service);
`, "", toolFn, 10000, ocToolLister)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	want := strings.Join([]string{
		"n:2",
		"svc0:gmail/Gmail",
		"cursor:20",
		"svc1:slack",
	}, "\n")
	if got := strings.TrimSpace(output); got != want {
		t.Errorf("browse output = %q, want %q", got, want)
	}
	wantCalls := []string{
		`mcp__plugin_apps_oc__list_apps {"limit":20}`,
		`mcp__plugin_apps_oc__list_apps {"limit":20,"query":"chat"}`,
	}
	gotCalls := calls()
	if len(gotCalls) != len(wantCalls) {
		t.Fatalf("tool calls = %v, want %v", gotCalls, wantCalls)
	}
	for i := range wantCalls {
		if gotCalls[i] != wantCalls[i] {
			t.Errorf("tool call %d = %q, want %q", i, gotCalls[i], wantCalls[i])
		}
	}
}

// A string result carrying JSON exercises the JSON.parse branch: the engine
// bridge double-encodes in this shape, the harness must still unwrap it.
func TestReplScript_AppsHarnessStringEnvelope(t *testing.T) {
	envelope := `{"ok":true,"data":[{"id":"slack.post"}],"nextCursor":"cur-9"}`
	toolFn, _ := appsRecorder(t, map[string]string{
		"mcp__plugin_apps_oc__search_actions": strconv.Quote(envelope),
	})
	s := newAppsHarnessSession(t)
	output, _, err := s.Execute(context.Background(), `
const r = await apps.search("post");
console.log("id:" + r[0].id);
console.log("cursor:" + r.nextCursor);
`, "", toolFn, 10000, ocToolLister)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	want := strings.Join([]string{"id:slack.post", "cursor:cur-9"}, "\n")
	if got := strings.TrimSpace(output); got != want {
		t.Errorf("string-envelope output = %q, want %q", got, want)
	}
}

// Object data (guide/run) carries the cursor via a native copy too — the
// reflect-wrapped object from the engine bridge drops property writes.
func TestReplScript_AppsHarnessObjectCursor(t *testing.T) {
	toolFn, _ := appsRecorder(t, map[string]string{
		"mcp__plugin_apps_oc__get_action_guide": `{"ok":true,"data":{"capability":"mail","markdown":"inputs"},"nextCursor":"g-1"}`,
	})
	s := newAppsHarnessSession(t)
	output, _, err := s.Execute(context.Background(), `
const g = await apps.guide("x.search");
console.log("cap:" + g.capability);
console.log("cursor:" + g.nextCursor);
`, "", toolFn, 10000, ocToolLister)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	want := strings.Join([]string{"cap:mail", "cursor:g-1"}, "\n")
	if got := strings.TrimSpace(output); got != want {
		t.Errorf("object-cursor output = %q, want %q", got, want)
	}
}

// Business failures throw code + message so the conversation can see why.
func TestReplScript_AppsHarnessEnvelopeError(t *testing.T) {
	toolFn, _ := appsRecorder(t, map[string]string{
		"mcp__plugin_apps_oc__execute_action": `{"ok":false,"error":{"code":"NOT_CONNECTED","message":"no credentials for service gmail"}}`,
	})
	s := newAppsHarnessSession(t)
	output, _, err := s.Execute(context.Background(), `await apps.run("gmail.send_email", {to: "a@b.c"})`, "", toolFn, 10000, ocToolLister)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(output, "[JS Error]") {
		t.Fatalf("ok:false must surface as a throw, output = %q", output)
	}
	if !strings.Contains(output, "NOT_CONNECTED: no credentials for service gmail") {
		t.Errorf("thrown message must carry code + message, output = %q", output)
	}
}

// Input-validation failures are plain text, not JSON — the original text is
// the whole diagnostic, it must reach the conversation verbatim.
func TestReplScript_AppsHarnessPlainTextError(t *testing.T) {
	toolFn, _ := appsRecorder(t, map[string]string{
		"mcp__plugin_apps_oc__search_actions": `Input validation error: limit must be between 1 and 20`,
	})
	s := newAppsHarnessSession(t)
	output, _, err := s.Execute(context.Background(), `await apps.search("x", "gmail", 99)`, "", toolFn, 10000, ocToolLister)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(output, "[JS Error]") {
		t.Fatalf("plain-text error must surface as a throw, output = %q", output)
	}
	if !strings.Contains(output, "Input validation error: limit must be between 1 and 20") {
		t.Errorf("plain-text error must be thrown verbatim, output = %q", output)
	}
}

// With the oc tools absent from the inventory, the harness must name the
// missing tool instead of failing on an undefined function.
func TestReplScript_AppsHarnessMissingTool(t *testing.T) {
	toolFn, _ := appsRecorder(t, map[string]string{})
	s := newAppsHarnessSession(t)
	output, _, err := s.Execute(context.Background(), `await apps.search("x")`, "", toolFn, 10000, func() []ToolMeta { return nil })
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(output, "oc tool missing: search_actions") {
		t.Errorf("missing tool must be named, output = %q", output)
	}
}

// The bridge can hand MCP text content back wrapped as {text: "<json>"} —
// observed live against the github provider, whose search_actions returns
// the envelope as a JSON string inside the text field. The harness must
// unwrap that container, and must NOT unwrap business payloads whose text
// field is plain prose (e.g. a transcription result).
func TestReplScript_AppsHarnessTextWrappedEnvelope(t *testing.T) {
	inner := `{"ok":true,"data":[{"id":"github.create_pull_request","description":"Create a pull request","available":true}]}`
	wrapped := `{"text":"` + strings.ReplaceAll(inner, `"`, `\"`) + `"}`
	toolFn, _ := appsRecorder(t, map[string]string{
		"mcp__plugin_apps_oc__search_actions": wrapped,
		"mcp__plugin_apps_oc__execute_action": `{"text":"just a prose transcription, not json"}`,
	})
	s := newAppsHarnessSession(t)
	output, _, err := s.Execute(context.Background(), `
const hits = await apps.search("create pull request", "github");
console.log("n:" + hits.length);
console.log("id0:" + hits[0].id);
console.log("avail0:" + hits[0].available);
const run = await apps.run("github.create_pull_request", {title: "t"});
console.log("textField:" + run.text);
console.log("proseOk:" + (run.ok === undefined));
`, "", toolFn, 10000, ocToolLister)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	for _, want := range []string{"n:1", "id0:github.create_pull_request", "avail0:true", "textField:just a prose transcription, not json", "proseOk:true"} {
		if !strings.Contains(output, want) {
			t.Errorf("output missing %q: %s", want, output)
		}
	}
}

// The error twin of the fixed case: an envelope wrapped in {text} with
// ok:false must still throw "code: message", and a scalar JSON payload
// inside the wrapper stays wrapped (no phantom envelope).
func TestReplScript_AppsHarnessTextWrappedErrorAndScalar(t *testing.T) {
	innerErr := `{"ok":false,"error":{"code":"invalid_request","message":"missing title"}}`
	wrappedErr := `{"text":"` + strings.ReplaceAll(innerErr, `"`, `\"`) + `"}`
	toolFn, _ := appsRecorder(t, map[string]string{
		"mcp__plugin_apps_oc__execute_action": wrappedErr,
		"mcp__plugin_apps_oc__search_actions": `{"text":"42"}`,
	})
	s := newAppsHarnessSession(t)
	output, _, err := s.Execute(context.Background(), `
let thrown = "";
try { await apps.run("github.create_pull_request", {}); } catch (e) { thrown = e.message; }
console.log("thrown:" + thrown);
const hits = await apps.search("x");
console.log("scalarStillWrapped:" + (hits.text === "42" && hits.data === undefined));
`, "", toolFn, 10000, ocToolLister)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	for _, want := range []string{"thrown:invalid_request: missing title", "scalarStillWrapped:true"} {
		if !strings.Contains(output, want) {
			t.Errorf("output missing %q: %s", want, output)
		}
	}
}
