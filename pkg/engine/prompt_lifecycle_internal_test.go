package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ctxbuild "github.com/liuy/gbot/pkg/context"
	"github.com/liuy/gbot/pkg/llm"
	"github.com/liuy/gbot/pkg/memory/short"
)

// queryWithLivePrompt mirrors the production call shape: TUI/wui hand
// runTurns whatever eng.SystemPrompt() returns at call time, so the request
// bytes follow the engine's cold-moment installs — never a re-read the query
// itself performs.
func queryWithLivePrompt(t *testing.T, eng *Engine, msg string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if r := eng.syncQuery(ctx, msg, eng.SystemPrompt()); r.Error != nil {
		t.Fatalf("syncQuery(%q): %v", msg, r.Error)
	}
}

// Queries never touch the installed prompt: with no cold moment in between,
// two queries serve identical request bytes and keep the installed spec
// pointer even though MEMORY.md changed on disk — the engine's cold moments
// (boot, session switch/fork/Reset, refresh) are the only readers of the
// memory dir. This is the prompt-cache stability the cold gating buys.
func TestPromptPromotion_QueriesNeverTouchInstalledPrompt(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	memoryMd := filepath.Join(memDir, "MEMORY.md")
	const v1, v2 = "STABLE-V1-a61f", "STABLE-V2-b72e"
	if err := os.WriteFile(memoryMd, []byte("# Memory\n\n- [A](a.md) — "+v1+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var systems []string
	mp := &testProvider{onStream: func(req *llm.Request) {
		systems = append(systems, requestSystem(req))
	}}
	mp.responses = []testResponse{
		{events: textStreamEvents("test", "one")},
		{events: textStreamEvents("test", "two")},
	}
	eng := New(&Params{Provider: mp, Model: "test", WorkingDir: dir})
	t.Cleanup(func() { eng.Close() })
	eng.SetContextRefresher(appStyleRefresherWithMem(dir, memDir))
	canonical := ctxbuild.BuildSystemPromptSpec(dir, "", nil, "", memDir)
	eng.SetSystemPromptSpec(canonical)
	// The boot shape: install the canonical, promote once.
	if !eng.PromoteTurnPrompt() {
		t.Fatal("boot promotion returned false; v1 must install")
	}
	eng.mu.RLock()
	specBefore := eng.systemPrompt
	eng.mu.RUnlock()

	queryWithLivePrompt(t, eng, "first")
	if err := os.WriteFile(memoryMd, []byte("# Memory\n\n- [A](a.md) — "+v2+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	queryWithLivePrompt(t, eng, "second")

	if len(systems) != 2 {
		t.Fatalf("requests sent = %d, want 2", len(systems))
	}
	if !strings.Contains(systems[0], v1) {
		t.Fatalf("first request lacks the v1 sentinel (len %d)", len(systems[0]))
	}
	if systems[0] != systems[1] {
		t.Errorf("the query path re-read memory: request bytes flipped between two queries with no cold moment in between (len %d vs %d)", len(systems[0]), len(systems[1]))
	}
	if strings.Contains(systems[1], v2) {
		t.Errorf("second request carries the mid-session v2 edit — only a cold moment may swap the prompt bytes")
	}
	eng.mu.RLock()
	specAfter := eng.systemPrompt
	eng.mu.RUnlock()
	if specBefore != specAfter {
		t.Error("a query swapped the installed spec pointer — queries must never touch the installed prompt")
	}
}

// The main anchor of the cold gating: MEMORY.md freshness changes hands only
// at cache-cold moments. Two consecutive queries with no reload in between
// keep serving the boot-installed v1 bytes, and the next RefreshContext (the
// wui config card's reload button — the one mid-session control point) is
// what carries the edit to the request.
func TestPromptPromotion_MemoryEditsAppliedOnReload(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	memoryMd := filepath.Join(memDir, "MEMORY.md")
	const v1, v2 = "ANCHOR-MEM-V1-b8f2", "ANCHOR-MEM-V2-47c1"
	if err := os.WriteFile(memoryMd, []byte("# Memory\n\n- [A](a.md) — "+v1+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var systems []string
	mp := &testProvider{onStream: func(req *llm.Request) {
		systems = append(systems, requestSystem(req))
	}}
	mp.responses = []testResponse{
		{events: textStreamEvents("test", "one")},
		{events: textStreamEvents("test", "two")},
		{events: textStreamEvents("test", "three")},
	}
	eng := New(&Params{Provider: mp, Model: "test", WorkingDir: dir})
	t.Cleanup(func() { eng.Close() })
	eng.SetContextRefresher(appStyleRefresherWithMem(dir, memDir))
	canonical := ctxbuild.BuildSystemPromptSpec(dir, "", nil, "", memDir)
	eng.SetSystemPromptSpec(canonical)
	// The boot shape: the factory installs the canonical and promotes once —
	// the request bytes below can only come from that install, never from a
	// query-time re-read.
	if !eng.PromoteTurnPrompt() {
		t.Fatal("boot promotion returned false; v1 must install")
	}

	queryWithLivePrompt(t, eng, "first")
	if len(systems) != 1 {
		t.Fatalf("requests after the first query = %d, want 1", len(systems))
	}
	if n := strings.Count(systems[0], v1); n != 1 {
		t.Fatalf("first request's v1 sentinel count = %d, want 1 (precondition: the boot promotion must inject):\n%s", n, tailOf(systems[0], 300))
	}

	if err := os.WriteFile(memoryMd, []byte("# Memory\n\n- [A](a.md) — "+v2+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// No reload: the hot session keeps the boot-installed bytes.
	queryWithLivePrompt(t, eng, "second")
	if len(systems) != 2 {
		t.Fatalf("requests sent = %d, want 2", len(systems))
	}
	if n := strings.Count(systems[1], v2); n != 0 {
		t.Errorf("second request's v2 sentinel count = %d, want 0 — a hot session's query must keep the boot-installed bytes; only a reload may swap them:\n%s", n, tailOf(systems[1], 300))
	}
	if n := strings.Count(systems[1], v1); n != 1 {
		t.Errorf("second request's v1 sentinel count = %d, want 1 — the cache-stable anchor:\n%s", n, tailOf(systems[1], 300))
	}

	if !eng.RefreshContext() {
		t.Fatal("RefreshContext returned false; the refresher is wired")
	}
	queryWithLivePrompt(t, eng, "third")
	if len(systems) != 3 {
		t.Fatalf("requests sent = %d, want 3", len(systems))
	}
	if n := strings.Count(systems[2], v2); n != 1 {
		t.Errorf("third request's v2 sentinel count = %d, want 1 — the reload must carry the edit to the next request:\n%s", n, tailOf(systems[2], 300))
	}
	if n := strings.Count(systems[2], v1); n != 0 {
		t.Errorf("third request's stale v1 sentinel count = %d, want 0:\n%s", n, tailOf(systems[2], 300))
	}
}

// The commit lands on the base as it stands at commit time: a concurrent
// canonical swap wins, and the injection rides the new base (tail form —
// the replacement canonical carries no skills/voice, so no insert slot
// exists).
func TestPromptPromotion_CommitLandsOnWinningBase(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte("# Memory\n\n- [A](a.md) — hook a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng := New(&Params{Model: "test", WorkingDir: dir})
	t.Cleanup(func() { eng.Close() })
	eng.SetContextRefresher(appStyleRefresherWithMem(dir, memDir))
	canonical := ctxbuild.BuildSystemPromptSpec(dir, "", nil, "", memDir)
	eng.SetSystemPromptSpec(canonical)

	p := eng.preparePromptPromotion()
	if p == nil || !p.hasMem {
		t.Fatal("prepare returned no injection; the refresher+base gating must promote")
	}
	newCanonical := ctxbuild.BuildSystemPromptSpec(dir, "proj", nil, "", memDir)
	eng.SetSystemPromptSpec(newCanonical)
	if !eng.commitPromptPromotion(p) {
		t.Fatal("commit returned false; the effective prompt must change")
	}

	eng.mu.RLock()
	eff := eng.systemPrompt
	eng.mu.RUnlock()
	if !strings.HasPrefix(eff.Text, newCanonical.Text) {
		t.Errorf("effective prompt does not start with the winning base (prefix len %d of %d)", len(newCanonical.Text), len(eff.Text))
	}
	if !strings.HasSuffix(eff.Text, "\n\n"+p.inj.Prompt) {
		t.Error("effective prompt does not end with the injected memory block (separator included)")
	}
}

// No refresher means no transient layer: the caller's frozen parameter is
// the request's system prompt, byte for byte.
func TestPromptPromotion_NoRefresherKeepsFrozenPrompt(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte("# Memory\n\n- [A](a.md) — hook a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const frozen = "FROZEN-LITERAL-PROMPT-6f31"
	var systems []string
	mp := &testProvider{onStream: func(req *llm.Request) {
		systems = append(systems, requestSystem(req))
	}}
	mp.responses = []testResponse{{events: textStreamEvents("test", "reply")}}
	eng := New(&Params{Provider: mp, Model: "test", WorkingDir: dir})
	t.Cleanup(func() { eng.Close() })
	// A canonical base is installed but no refresher: the promotion gate
	// keys on the refresher, not the base.
	eng.SetSystemPromptSpec(ctxbuild.BuildSystemPromptSpec(dir, "", nil, "", memDir))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if r := eng.syncQuery(ctx, "msg", frozen); r.Error != nil {
		t.Fatalf("QuerySync: %v", r.Error)
	}
	if len(systems) != 1 {
		t.Fatalf("requests sent = %d, want 1", len(systems))
	}
	if systems[0] != frozen {
		t.Errorf("request system = %d bytes, want the frozen %d-byte literal — an unrefreshered engine must never rewrite the caller's prompt", len(systems[0]), len(frozen))
	}
}

// The canonical install is memoryless: until a cold moment runs (the boot
// promotion, a refresh, or a session-switch rollback) the engine's prompt
// stays exactly the canonical bytes — the transient layer never arrives at
// a query.
func TestEngineWithoutColdMoment_HoldsCanonicalPrompt(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte("# Memory\n\n- [A](a.md) — hook a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng := New(&Params{Model: "test", WorkingDir: dir})
	t.Cleanup(func() { eng.Close() })
	eng.SetContextRefresher(appStyleRefresherWithMem(dir, memDir))
	canonical := ctxbuild.BuildSystemPromptSpec(dir, "", nil, "", memDir)
	eng.SetSystemPromptSpec(canonical)

	inj, ok := ctxbuild.ReadMemoryInjection(memDir)
	if !ok {
		t.Fatal("ReadMemoryInjection returned false; typed memory must be enabled")
	}
	if got := eng.SystemPrompt(); got != canonical.Text {
		t.Errorf("pre-promotion prompt = canonical + %d extra bytes, want exactly the canonical bytes — the transient layer installs at cold moments only", len(got)-len(canonical.Text))
	}
	if !eng.PromoteTurnPrompt() {
		t.Fatal("the cold-start promotion must install")
	}
	if got := eng.SystemPrompt(); !strings.Contains(got, inj.Prompt) {
		t.Error("post-promotion prompt lacks the injected memory block")
	}
}

// A session switch is cache-cold: the rollback drops the installed layer and
// immediately re-reads fresh memory, so the switched-to transcript's first
// request carries the current index — neither the stale pre-switch layer nor
// the bare canonical.
func TestSessionRollback_SwitchCarriesFreshMemory(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	memoryMd := filepath.Join(memDir, "MEMORY.md")
	const v1, v2 = "SWITCH-V1-c83d", "SWITCH-V2-d94e"
	if err := os.WriteFile(memoryMd, []byte("# Memory\n\n- [A](a.md) — "+v1+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	projectDir := t.TempDir()
	store, err := short.NewStore(filepath.Join(projectDir, "test.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	eng := New(&Params{Model: "test", WorkingDir: dir})
	t.Cleanup(func() { eng.Close() })
	eng.SetStore(store, projectDir)
	eng.SetContextRefresher(appStyleRefresherWithMem(dir, memDir))
	canonical := ctxbuild.BuildSystemPromptSpec(dir, "", nil, "", memDir)
	eng.SetSystemPromptSpec(canonical)
	if err := eng.NewSession(projectDir, ""); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sessionID := eng.SessionID()

	// NewSession's Reset is itself a cold moment: the rollback point installs
	// the current layer, which here is v1.
	if !strings.Contains(eng.SystemPrompt(), v1) {
		t.Fatal("precondition: the reset's cold promotion must have installed v1")
	}
	if err := os.WriteFile(memoryMd, []byte("# Memory\n\n- [A](a.md) — "+v2+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SwitchSession(sessionID); err != nil {
		t.Fatalf("SwitchSession: %v", err)
	}
	got := eng.SystemPrompt()
	if !strings.Contains(got, v2) {
		t.Errorf("post-switch prompt lacks the fresh memory %q — the rollback point must re-read at the switch:\n%s", v2, tailOf(got, 300))
	}
	if strings.Contains(got, v1) {
		t.Errorf("post-switch prompt still carries the stale pre-switch layer %q:\n%s", v1, tailOf(got, 300))
	}
	if got == canonical.Text {
		t.Error("post-switch prompt is the bare canonical — the switch must leave the fresh memory installed")
	}
}

// Two promotions, one rollback target: the base never moves, so a switch
// after any number of promotions lands on exactly the base plus the memory
// as it stands at the switch — the cold re-read, byte for byte.
func TestSessionRollback_TwoPromotionsOneTarget(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	memoryMd := filepath.Join(memDir, "MEMORY.md")
	write := func(v string) {
		t.Helper()
		if err := os.WriteFile(memoryMd, []byte("# Memory\n\n- [A](a.md) — "+v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("v1")
	projectDir := t.TempDir()
	store, err := short.NewStore(filepath.Join(projectDir, "test.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	eng := New(&Params{Model: "test", WorkingDir: dir})
	t.Cleanup(func() { eng.Close() })
	eng.SetStore(store, projectDir)
	eng.SetContextRefresher(appStyleRefresherWithMem(dir, memDir))
	canonical := ctxbuild.BuildSystemPromptSpec(dir, "", nil, "", memDir)
	eng.SetSystemPromptSpec(canonical)
	if err := eng.NewSession(projectDir, ""); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sessionID := eng.SessionID()

	// First promotion: NewSession's Reset (a cold moment) installed v1.
	if !strings.Contains(eng.SystemPrompt(), "v1") {
		t.Fatal("precondition: the reset's promotion must have installed v1")
	}
	write("v2")
	if !eng.PromoteTurnPrompt() {
		t.Fatal("second promotion must install")
	}
	if got := eng.SystemPrompt(); !strings.Contains(got, "v2") {
		t.Fatalf("precondition: the second promotion must carry v2, got %d bytes", len(got))
	}
	if _, err := eng.SwitchSession(sessionID); err != nil {
		t.Fatalf("SwitchSession: %v", err)
	}
	freshInj, ok := ctxbuild.ReadMemoryInjection(memDir)
	if !ok {
		t.Fatal("ReadMemoryInjection returned false; typed memory must be enabled")
	}
	want := canonical.WithMemoryBlock(freshInj).Text
	if got := eng.SystemPrompt(); got != want {
		t.Errorf("post-switch prompt = %d bytes, want exactly the base + current memory (%d) — one rollback target regardless of promotion count", len(got), len(want))
	}
}

// Compaction-time rebuild re-appends fresh memory: the refreshed effective
// prompt carries the current MEMORY.md bytes (risk ruling c).
func TestRefreshContext_ReappendsFreshMemory(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	memoryMd := filepath.Join(memDir, "MEMORY.md")
	const v1, v2 = "REAPPEND-V1-1e5c", "REAPPEND-V2-77a2"
	if err := os.WriteFile(memoryMd, []byte("# Memory\n\n- [A](a.md) — "+v1+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng := New(&Params{Model: "test", WorkingDir: dir})
	t.Cleanup(func() { eng.Close() })
	eng.SetContextRefresher(appStyleRefresherWithMem(dir, memDir))

	if err := os.WriteFile(memoryMd, []byte("# Memory\n\n- [A](a.md) — "+v2+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !eng.refreshContext() {
		t.Fatal("refreshContext returned false; the refresher is wired")
	}
	got := eng.SystemPrompt()
	if !strings.Contains(got, v2) {
		t.Errorf("refreshed prompt lacks the edited memory %q — the rebuild must re-insert fresh memory", v2)
	}
	if strings.Contains(got, v1) {
		t.Errorf("refreshed prompt still carries the stale memory %q", v1)
	}
}

// Reset is cache-cold like a session switch: the rollback drops the stale
// layer and re-reads fresh memory.
func TestReset_RollbackCarriesFreshMemory(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	memoryMd := filepath.Join(memDir, "MEMORY.md")
	const v1, v2 = "RESET-V1-e05f", "RESET-V2-f16a"
	if err := os.WriteFile(memoryMd, []byte("# Memory\n\n- [A](a.md) — "+v1+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng := New(&Params{Model: "test", WorkingDir: dir})
	t.Cleanup(func() { eng.Close() })
	eng.SetContextRefresher(appStyleRefresherWithMem(dir, memDir))
	canonical := ctxbuild.BuildSystemPromptSpec(dir, "", nil, "", memDir)
	eng.SetSystemPromptSpec(canonical)

	if !eng.PromoteTurnPrompt() {
		t.Fatal("precondition: a prior cold moment must have installed v1")
	}
	if err := os.WriteFile(memoryMd, []byte("# Memory\n\n- [A](a.md) — "+v2+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng.Reset()
	got := eng.SystemPrompt()
	if !strings.Contains(got, v2) {
		t.Errorf("post-reset prompt lacks the fresh memory %q — Reset must re-read at the rollback:\n%s", v2, tailOf(got, 300))
	}
	if strings.Contains(got, v1) {
		t.Errorf("post-reset prompt still carries the stale layer %q:\n%s", v1, tailOf(got, 300))
	}
}

// Boundary: disabled memory leaves the promotion a no-op — the request
// carries exactly the canonical bytes.
func TestPromptPromotion_MemoryDisabledKeepsCanonical(t *testing.T) {
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "0")
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	var systems []string
	mp := &testProvider{onStream: func(req *llm.Request) {
		systems = append(systems, requestSystem(req))
	}}
	mp.responses = []testResponse{{events: textStreamEvents("test", "reply")}}
	eng := New(&Params{Provider: mp, Model: "test", WorkingDir: dir})
	t.Cleanup(func() { eng.Close() })
	eng.SetContextRefresher(appStyleRefresherWithMem(dir, memDir))
	canonical := ctxbuild.BuildSystemPromptSpec(dir, "", nil, "", memDir)
	eng.SetSystemPromptSpec(canonical)
	// The caller hands runTurns the canonical bytes: with memory disabled the
	// cold-start promotion is a no-op, so the canonical is what the request
	// carries.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if r := eng.syncQuery(ctx, "msg", canonical.Flatten()); r.Error != nil {
		t.Fatalf("QuerySync: %v", r.Error)
	}
	if len(systems) != 1 {
		t.Fatalf("requests sent = %d, want 1", len(systems))
	}
	// The request path expands the stubs; the assertion compares against the
	// expanded canonical so "no injection" is byte-exact, not contains-based.
	want := ctxbuild.ExpandRequestStubs(canonical.Text, "test", nil)
	if systems[0] != want {
		t.Errorf("request system = %d bytes, want the expanded canonical's %d — disabled memory must not inject", len(systems[0]), len(want))
	}
}

// Boundary: an empty MEMORY.md injects the placeholder — same literal the
// pre-lifecycle baked prompt carried for a fresh memory dir. The injection
// arrives at the cold moments (the boot promotion below, and refreshContext);
// the query path never reads the memory dir.
func TestPromptPromotion_EmptyMemoryInjectsPlaceholder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	var systems []string
	mp := &testProvider{onStream: func(req *llm.Request) {
		systems = append(systems, requestSystem(req))
	}}
	mp.responses = []testResponse{{events: textStreamEvents("test", "reply")}}
	eng := New(&Params{Provider: mp, Model: "test", WorkingDir: dir})
	t.Cleanup(func() { eng.Close() })
	eng.SetContextRefresher(appStyleRefresherWithMem(dir, memDir))
	canonical := ctxbuild.BuildSystemPromptSpec(dir, "", nil, "", memDir)
	eng.SetSystemPromptSpec(canonical)

	if !eng.PromoteTurnPrompt() {
		t.Fatal("the boot promotion returned false; the placeholder injection must install")
	}
	queryWithLivePrompt(t, eng, "msg")
	if len(systems) != 1 {
		t.Fatalf("requests sent = %d, want 1", len(systems))
	}
	if !strings.Contains(systems[0], "MEMORY.md is currently empty") {
		t.Errorf("request system lacks the empty-index placeholder:\n%s", tailOf(systems[0], 300))
	}
}

func tailOf(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// The prepare gate has four operands and each owns a real production shape;
// every case wires an engine that passes the other three, so dropping any
// one operand flips that engine's promotion on.
func TestPromptPromotion_PrepareGate(t *testing.T) {
	newGatedEngine := func(t *testing.T, wireRefresher bool) (*Engine, string, string) {
		t.Helper()
		t.Setenv("HOME", t.TempDir())
		dir := t.TempDir()
		memDir := t.TempDir()
		writeMemoIndex(t, memDir, "# Memory\n\n- [A](a.md) — hook a\n")
		eng := New(&Params{Model: "test", WorkingDir: dir})
		t.Cleanup(func() { eng.Close() })
		if wireRefresher {
			eng.SetContextRefresher(appStyleRefresherWithMem(dir, memDir))
		}
		return eng, dir, memDir
	}

	t.Run("no refresher keeps the frozen prompt", func(t *testing.T) {
		eng, _, memDir := newGatedEngine(t, false)
		canonical := ctxbuild.BuildSystemPromptSpec(eng.workingDir, "", nil, "", memDir)
		eng.SetSystemPromptSpec(canonical)
		if eng.PromoteTurnPrompt() {
			t.Error("promotion ran without a refresher — frozen engines must never promote")
		}
		if got := eng.SystemPrompt(); got != canonical.Text {
			t.Errorf("prompt = %d bytes, want the unchanged canonical %d", len(got), len(canonical.Text))
		}
	})

	t.Run("subagent keeps the frozen prompt", func(t *testing.T) {
		eng, _, memDir := newGatedEngine(t, true)
		canonical := ctxbuild.BuildSystemPromptSpec(eng.workingDir, "", nil, "", memDir)
		eng.SetSystemPromptSpec(canonical)
		eng.mu.Lock()
		eng.isSubagent = true
		eng.mu.Unlock()
		if eng.PromoteTurnPrompt() {
			t.Error("a sub-agent promoted the transient layer — sub-agent instructions must survive by construction")
		}
		if got := eng.SystemPrompt(); got != canonical.Text {
			t.Errorf("prompt = %d bytes, want the unchanged canonical %d", len(got), len(canonical.Text))
		}
		// Contrast: the same engine promotes once the flag clears — the
		// isSubagent operand is what stopped it, nothing else.
		eng.mu.Lock()
		eng.isSubagent = false
		eng.mu.Unlock()
		if !eng.PromoteTurnPrompt() {
			t.Error("contrast failed: the engine must promote once it is no longer a sub-agent")
		}
	})

	t.Run("nil base is a no-op", func(t *testing.T) {
		eng, _, _ := newGatedEngine(t, true)
		// No spec installed: basePrompt is nil, the pre-first-install shape.
		if eng.PromoteTurnPrompt() {
			t.Error("promotion ran over a nil base")
		}
		if got := eng.SystemPrompt(); got != "" {
			t.Errorf("prompt = %q, want empty", got)
		}
	})

	t.Run("empty base text is a no-op", func(t *testing.T) {
		eng, _, memDir := newGatedEngine(t, true)
		// Empty base, MemoryDir still set: an empty base has no transient
		// layer to build on, but the memory read would succeed if reached.
		eng.SetSystemPromptSpec(&ctxbuild.SystemPrompt{MemoryDir: memDir})
		if eng.PromoteTurnPrompt() {
			t.Error("promotion ran over an empty base — an empty literal has no layer to build on")
		}
		if got := eng.SystemPrompt(); got != "" {
			t.Errorf("prompt = %q, want empty", got)
		}
	})
}

// Memory vanishing between cold moments must be a no-op: the empty read
// carries nothing to inject, and the installed transient layer stays until a
// fresh read replaces it. A zero-value promotion (empty injection committed
// as if it had memory) would instead strip the layer and report a change.
func TestPromptPromotion_VanishedMemoryKeepsInstalledLayer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	const sentinel = "VANISHED-MEMORY-SENTINEL-9d31"
	writeMemoIndex(t, memDir, "# Memory\n\n- [A](a.md) — "+sentinel+"\n")
	eng := New(&Params{Model: "test", WorkingDir: dir})
	t.Cleanup(func() { eng.Close() })
	eng.SetContextRefresher(appStyleRefresherWithMem(dir, memDir))
	canonical := ctxbuild.BuildSystemPromptSpec(dir, "", nil, "", memDir)
	eng.SetSystemPromptSpec(canonical)

	if !eng.PromoteTurnPrompt() {
		t.Fatal("precondition: the first promotion must install")
	}
	if !strings.Contains(eng.SystemPrompt(), sentinel) {
		t.Fatal("precondition: the installed layer carries the memory sentinel")
	}
	t.Setenv("GBOT_AUTO_MEMORY_ENABLED", "0")
	if eng.PromoteTurnPrompt() {
		t.Error("vanishing memory reported a promotion — the empty read must be a no-op, not a strip")
	}
	if got := eng.SystemPrompt(); !strings.Contains(got, sentinel) {
		t.Errorf("the vanished memory stripped the installed layer — the engine keeps the last effective prompt:\n%.200s", got)
	}
}

// The commit's nil guard: an engine whose base was installed without the
// paired first systemPrompt install (the pre-first-install state the
// refresher wiring documents) must promote cleanly, not panic on the bare
// .Text read of a nil systemPrompt.
func TestPromptPromotion_HalfInstalledBaseInstallsCleanly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	writeMemoIndex(t, memDir, "# Memory\n\n- [A](a.md) — hook a\n")
	eng := New(&Params{Model: "test", WorkingDir: dir})
	t.Cleanup(func() { eng.Close() })
	eng.SetContextRefresher(appStyleRefresherWithMem(dir, memDir))
	canonical := ctxbuild.BuildSystemPromptSpec(dir, "", nil, "", memDir)
	// Base without the paired systemPrompt: New leaves both nil, and the
	// hand-install below reproduces a wiring that installs the base but has
	// not yet run the first install.
	eng.mu.Lock()
	eng.basePrompt = canonical
	eng.mu.Unlock()

	if !eng.PromoteTurnPrompt() {
		t.Fatal("the promotion over a half-installed engine must install")
	}
	if got := eng.SystemPrompt(); !strings.Contains(got, "hook a") {
		t.Errorf("installed prompt lacks the memory layer:\n%.200s", got)
	}
}

// refreshContext swaps the base: the next promotion must land on the NEW
// canonical bytes, not the pre-refresh snapshot — a stale base rebuilds the
// prompt-cache prefix from the old canonical on every subsequent cold
// moment.
func TestRefreshContext_SwapsBaseForNextPromotion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	writeMemoIndex(t, memDir, "# Memory\n\n- [A](a.md) — hook a\n")
	skills := "- v2 BASE-SWAP-SENTINEL"
	eng := New(&Params{Model: "test", WorkingDir: dir})
	t.Cleanup(func() { eng.Close() })
	eng.SetContextRefresher(func() (*ctxbuild.SystemPrompt, map[string]string) {
		return ctxbuild.BuildSystemPromptSpec(dir, "", nil, skills, memDir), nil
	})
	// A v1 base is installed first, so the refresh under test has a base to
	// swap away from — the promotion below then reveals which one it holds.
	eng.SetSystemPromptSpec(ctxbuild.BuildSystemPromptSpec(dir, "", nil, "- v1 BASE-SWAP-SENTINEL", memDir))
	if !eng.refreshContext() {
		t.Fatal("refresh must run")
	}
	eng.PromoteTurnPrompt()
	got := eng.SystemPrompt()
	if strings.Contains(got, "v1 BASE-SWAP-SENTINEL") {
		t.Errorf("the post-refresh promotion landed on the stale pre-refresh base:\n%.300s", got)
	}
	if !strings.Contains(got, "v2 BASE-SWAP-SENTINEL") {
		t.Errorf("the post-refresh promotion lacks the refreshed base:\n%.300s", got)
	}
}

// ForkSession is cache-cold like a session switch: the rollback drops the
// stale layer and re-reads fresh memory.
func TestForkSession_RollbackCarriesFreshMemory(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	memDir := t.TempDir()
	memoryMd := filepath.Join(memDir, "MEMORY.md")
	const v1, v2 = "FORK-V1-27b4", "FORK-V2-38c5"
	if err := os.WriteFile(memoryMd, []byte("# Memory\n\n- [A](a.md) — "+v1+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	projectDir := t.TempDir()
	store, err := short.NewStore(filepath.Join(projectDir, "test.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	eng := New(&Params{Model: "test", WorkingDir: dir})
	t.Cleanup(func() { eng.Close() })
	eng.SetStore(store, projectDir)
	eng.SetContextRefresher(appStyleRefresherWithMem(dir, memDir))
	canonical := ctxbuild.BuildSystemPromptSpec(dir, "", nil, "", memDir)
	eng.SetSystemPromptSpec(canonical)
	if err := eng.NewSession(projectDir, ""); err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	// NewSession's Reset is itself a cold moment: the rollback point installs
	// the current layer, which here is v1.
	if !strings.Contains(eng.SystemPrompt(), v1) {
		t.Fatal("precondition: the reset's cold promotion must have installed v1")
	}
	if err := os.WriteFile(memoryMd, []byte("# Memory\n\n- [A](a.md) — "+v2+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ForkSession("forked"); err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	got := eng.SystemPrompt()
	if !strings.Contains(got, v2) {
		t.Errorf("post-fork prompt lacks the fresh memory %q — the rollback point must re-read at the fork:\n%s", v2, tailOf(got, 300))
	}
	if strings.Contains(got, v1) {
		t.Errorf("post-fork prompt still carries the stale layer %q:\n%s", v1, tailOf(got, 300))
	}
}

// A sub-engine's literal doubles as its base: the session-switch rollback
// assigns basePrompt wholesale, and a nil base would wipe the literal. The
// post-rollback promotion is gated on the nil refresher, so the literal
// survives the switch untouched.
func TestNewSubEngine_RollbackKeepsLiteralPrompt(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	const literal = "SUB-LITERAL-PROMPT-6e0b"
	projectDir := t.TempDir()
	store, err := short.NewStore(filepath.Join(projectDir, "sub.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	parent := New(&Params{Model: "test", WorkingDir: dir})
	t.Cleanup(func() { parent.Close() })
	sub := parent.NewSubEngine(SubEngineOptions{SystemPrompt: literal})
	if got := sub.SystemPrompt(); got != literal {
		t.Fatalf("sub-engine prompt = %q, want the literal", got)
	}
	sub.SetStore(store, projectDir)
	if err := sub.NewSession(projectDir, ""); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if got := sub.SystemPrompt(); got != literal {
		t.Errorf("post-rollback prompt = %q, want the literal — the rollback must land on the sub-engine's base", got)
	}
}
