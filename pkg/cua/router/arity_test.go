package router

import (
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Wrong-arity window calls reject with the plain argument-shape text (the
// SKILL contract) — never a recovered "cua internal error" panic. Each case
// pins one unguarded args[N] access that used to panic.
func TestCuaWindowArity(t *testing.T) {
	prev := platformSupportsLocal
	platformSupportsLocal = true
	t.Cleanup(func() { platformSupportsLocal = prev })
	ct := newCuaTest(t, map[string]handlerFunc{
		"list_windows": func(args map[string]any) *mcp.CallToolResult {
			return okResult("✅ Found 1 window(s).", map[string]any{"windows": []any{windowRow()}})
		},
	})
	out, rej := ct.runBody(`
		const d = cua.connect();
		const rec = d.windows()[0];
		const w = d.window(rec.pid, rec.window_id);
		const errs = [];
		for (const attempt of [
			() => w.type("just text"),
			() => w.setValue(3),
			() => w.click(),
			() => w.key(),
			() => w.hotkey(),
			() => w.scroll(),
			() => d.stop(),
			() => d.start(),
		]) {
			try {
				attempt();
				errs.push("NO-ERROR");
			} catch (e) {
				errs.push(String(e.message || e).split("\n")[0]);
			}
		}
		return {errs};
	`)
	if rej != "" {
		t.Fatalf("arity probes rejected: %s", rej)
	}
	m := mustMap(t, out, "arity")
	errs, _ := m["errs"].([]any)
	if len(errs) != 8 {
		t.Fatalf("errs = %#v, want 8 probes", m["errs"])
	}
	for i, e := range errs {
		s, _ := e.(string)
		if s == "NO-ERROR" {
			t.Fatalf("probe %d raised nothing", i)
		}
		if strings.Contains(s, "internal error") || strings.Contains(s, "DRIVER_ERROR") {
			t.Fatalf("probe %d = %q, want the plain argument-shape text", i, s)
		}
	}
	if !strings.Contains(errs[0].(string), "type") || !strings.Contains(errs[0].(string), "target") {
		t.Fatalf("type arity = %q, want the signature hint", errs[0])
	}
	if !strings.Contains(errs[6].(string), "stop") || !strings.Contains(errs[6].(string), "pid") {
		t.Fatalf("stop arity = %q, want the signature hint", errs[6])
	}
	if !strings.Contains(errs[7].(string), "start") || !strings.Contains(errs[7].(string), "target") {
		t.Fatalf("start arity = %q, want the signature hint", errs[7])
	}
}

// The panic-stack diagnostic gate: GBOT_DEBUG_PANIC_STACK=1 appends the
// goroutine trace to the recovered-panic error; the flag unset keeps the
// clean coded text. Driven against runCua directly — the wrong-arity
// guards intercept before any panic, so the recover path needs a real one.
func TestCuaPanicStackDiagnostic(t *testing.T) {
	s := &scope{}
	run := func() string {
		_, err := s.runCua(func() (outcome, error) { panic("boom-diag") })
		if err == nil {
			t.Fatal("a panicking body must surface the coded error")
		}
		return err.Error()
	}
	t.Setenv("GBOT_DEBUG_PANIC_STACK", "1")
	withStack := run()
	if !strings.Contains(withStack, "boom-diag") || !strings.Contains(withStack, "goroutine") {
		t.Fatalf("flagged panic error = %q, want the panic value and the stack", strings.SplitN(withStack, "\n", 2)[0])
	}
	t.Setenv("GBOT_DEBUG_PANIC_STACK", "")
	without := run()
	if !strings.Contains(without, "boom-diag") || strings.Contains(without, "goroutine") {
		t.Fatalf("unflagged panic error = %q, want the panic value without the stack", strings.SplitN(without, "\n", 2)[0])
	}
}
