package repl

import (
	"context"
	"runtime"
	"strings"
	"testing"

	cuarouter "github.com/liuy/gbot/pkg/cua/router"
)

// cuaPromptShips mirrors the router's platform gate (platformSupportsLocal is
// unexported), so the mirror is pinned to the observable it must track: a
// default-options host carries the section exactly when its cua.connect()
// does not refuse with the platform-gate text.
func TestToolPromptCuaSectionFollowsDefaultRouterGate(t *testing.T) {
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
	ships := strings.Contains(toolPrompt, cuaPrompt)
	if ships == gated {
		t.Fatalf("toolPrompt carries the cua section = %v while the default router host is gated = %v; output = %q", ships, gated, out)
	}
}

// Both arms of the gate, and the seams they cut: the shipped prompt is the
// head and the tail with the cua section between them or not at all.
func TestBuildPromptCuaGate(t *testing.T) {
	prev := cuaPromptShips
	t.Cleanup(func() { cuaPromptShips = prev })

	cuaPromptShips = true
	if got := buildPrompt(); got != promptHead+cuaPrompt+promptTail {
		t.Fatalf("gated on: buildPrompt() is not promptHead + cuaPrompt + promptTail (len %d)", len(got))
	}

	cuaPromptShips = false
	off := buildPrompt()
	if off != promptHead+promptTail {
		t.Fatalf("gated off: buildPrompt() is not promptHead + promptTail (len %d)", len(off))
	}
	for _, section := range []string{"### setTimeout(", "### cwd (global variable)", "## Timeout", "## Session Management", "## Examples"} {
		if strings.Count(off, section) != 1 {
			t.Errorf("gated off: section %q appears %d times, want 1", section, strings.Count(off, section))
		}
	}
	if strings.Contains(off, "await cua.connect()") {
		t.Error("gated off: the prompt still teaches the cua global")
	}

	// toolPrompt itself was built at init from the real platform gate.
	if has := strings.Contains(toolPrompt, cuaPrompt); has != (runtime.GOOS == "windows") {
		t.Fatalf("toolPrompt carries the cua section = %v on %s", has, runtime.GOOS)
	}
}
