package repl

import (
	"context"
	"strings"
	"testing"

	cuarouter "github.com/liuy/gbot/pkg/cua/router"
)

// The tool prompt stays GENERIC: the cua global's API reference lives in the
// /cua bundled skill, and a live session on a desktop-less host still greets
// the platform gate refusal (the daemon installs the global either way).
// Pinned so cua-specific docs can never leak back into the shared prompt.
func TestToolPromptGeneric_NoCuaSection(t *testing.T) {
	host := cuarouter.NewHost(cuarouter.HostOptions{})
	t.Cleanup(host.Close)
	SetCuaHost(host)
	t.Cleanup(func() { SetCuaHost(nil) })
	sess, err := NewSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	out, _, err := sess.Execute(context.Background(), `
		try { await cua.connect(); console.log("OPEN"); }
		catch (e) { console.log("GATED:", e.message); }
	`, "", nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	gated, answered := strings.Contains(out, "GATED: DESKTOP_UNREACHABLE: local cua unsupported on this platform"), strings.Contains(out, "OPEN")
	if gated == answered {
		t.Fatalf("cua.connect() on a default host must be exactly one of the gate refusal or a handle; output = %q", out)
	}
	if !gated {
		t.Skip("this build drives a local desktop; the gate refusal arm is covered elsewhere")
	}
	for _, banned := range []string{"cua.connect", "cua — Windows desktop automation", "DESKTOP_UNREACHABLE"} {
		if strings.Contains(toolPrompt, banned) {
			t.Errorf("toolPrompt carries cua content %q — the cua API reference lives in the /cua skill", banned)
		}
	}
	for _, section := range []string{"### setTimeout(", "### cwd (global variable)", "## Timeout", "## Session Management", "## Examples"} {
		if strings.Count(toolPrompt, section) != 1 {
			t.Errorf("section %q appears %d times, want 1", section, strings.Count(toolPrompt, section))
		}
	}
}
