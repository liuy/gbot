package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/llm"
	"github.com/liuy/gbot/pkg/project"
	"github.com/liuy/gbot/pkg/reload"
)

// reloadHome isolates HOME with two offline providers; the default model pins
// max_tokens + thinking explicitly, and t2/m2 carries a different max_tokens
// so provider-specific factory resolution is observable.
func reloadHome(t *testing.T, maxTokens string) string {
	t.Helper()
	pinSharedCaches(t)
	home := t.TempDir()
	settings := `{"providers":[` +
		`{"name":"t","type":"openai","url":"http://127.0.0.1:1","keys":["k"],"models":{"m":{"max_tokens":"` + maxTokens + `","context":"128k","thinking":"high"}}},` +
		`{"name":"t2","type":"openai","url":"http://127.0.0.1:2","keys":["k2"],"models":{"m2":{"max_tokens":"8k","context":"128k"}}}` +
		`],"model":{"default":"t/m"}}`
	if err := os.MkdirAll(filepath.Join(home, ".gbot"), 0o755); err != nil {
		t.Fatalf("mkdir .gbot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, ".gbot", "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	return home
}

// TestStart_ReloadSwapsEnvForNewEnginesOnly pins the env-holder wiring of
// the production engine factory: a reload swaps the holder, live engines
// keep their construction-time params, engines built afterwards pick up the
// new ones — and per-provider resolution + unknown-provider fallback follow
// the swapped env.
func TestStart_ReloadSwapsEnvForNewEnginesOnly(t *testing.T) {
	t.Setenv("HOME", reloadHome(t, "32k"))
	t.Setenv("GBOT_WS_ADDR", "127.0.0.1:0")
	startInTempProject(t)

	inst, err := Start(Options{NoTUI: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Start spawns gopls via the LSP registry; it keeps writing its env cache
	// under $HOME (t.TempDir) for seconds after boot, racing RemoveAll cleanup
	// (observed: "TempDir RemoveAll cleanup: unlinkat .../.cache/goimports:
	// directory not empty"). Registered after the TempDir cleanups, so LIFO
	// runs it first.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		inst.LSPReg.Shutdown(ctx)
	})
	if inst.Reloader == nil || inst.EnvHolder == nil {
		t.Fatalf("Instance must expose Reloader and EnvHolder, got %+v %+v", inst.Reloader, inst.EnvHolder)
	}

	engA, _, err := inst.EngineFactory("eng-a", "A", "t", "m")
	if err != nil {
		t.Fatalf("engine A: %v", err)
	}
	defer engA.Close()
	if got := engA.MaxTokens(); got != 32768 {
		t.Fatalf("engine A initial MaxTokens = %d, want 32768", got)
	}
	if engA.Provider() == nil || engA.Provider().Name() != "t" {
		t.Fatalf("engine A provider = %v, want t", engA.Provider())
	}
	// Provider-specific resolution: t2/m2 must resolve through the swapped
	// env's Providers, not fall back to the primary.
	engC, _, err := inst.EngineFactory("eng-c", "C", "t2", "m2")
	if err != nil {
		t.Fatalf("engine C: %v", err)
	}
	defer engC.Close()
	if got := engC.MaxTokens(); got != 8192 {
		t.Errorf("engine C (t2/m2) MaxTokens = %d, want 8192 (per-provider model config)", got)
	}
	if engC.Provider() == nil || engC.Provider().Name() != "t2" {
		t.Errorf("engine C provider = %v, want t2 (resolved through env.ProviderMap)", engC.Provider())
	}
	if got := engA.Thinking(); got != llm.EffortHigh {
		t.Errorf("engine A Thinking = %q, want high (params carry env.ModelThinking)", got)
	}
	if _, hasRecall := engA.AllTools()["Recall"]; !hasRecall {
		t.Error("engine A must have the Recall tool (deps.ShortStore wired into the factory build)")
	}
	if engA.SessionMemory() == nil {
		t.Error("engine A must have session memory wired (store non-nil, session notes enabled, context window > 0)")
	}
	// Unknown provider falls back to the primary provider + its params.
	engD, _, err := inst.EngineFactory("eng-d", "D", "missing", "m")
	if err != nil {
		t.Fatalf("engine D: %v", err)
	}
	defer engD.Close()
	if got := engD.MaxTokens(); got != 32768 {
		t.Errorf("engine D (unknown provider) MaxTokens = %d, want 32768 (primary fallback)", got)
	}
	if engD.Provider() == nil || engD.Provider().Name() != "t" {
		t.Errorf("engine D provider = %v, want fallback to t", engD.Provider())
	}

	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".gbot", "settings.json"),
		[]byte(`{"providers":[{"name":"t","type":"openai","url":"http://127.0.0.1:1","keys":["k"],"models":{"m":{"max_tokens":"16k","context":"128k","thinking":"high"}}},{"name":"t2","type":"openai","url":"http://127.0.0.1:2","keys":["k2"],"models":{"m2":{"max_tokens":"8k","context":"128k"}}}],"model":{"default":"t/m"}}`), 0o600); err != nil {
		t.Fatalf("rewrite settings: %v", err)
	}

	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	rep := inst.Reloader.Reload(context.Background())
	if rep == nil || !rep.Applied {
		t.Fatalf("reload must apply, got %+v", rep)
	}
	// The refreshed prompt must be built from the real working dir — a
	// mis-wired orchestrator baseline would silently rebuild against "".
	// Checked on a MANAGED engine (phase 4 refreshes those, not engA).
	managedRefreshed := 0
	for _, vs := range inst.EngineMgr.List() {
		if vs.Engine == nil {
			continue
		}
		if sp := vs.Engine.DumpAPIRequest().SystemPrompt; strings.Contains(sp, "workspace="+wd) {
			managedRefreshed++
		}
	}
	if managedRefreshed == 0 {
		t.Errorf("no managed engine carries workspace=%s after reload", wd)
	}
	if rep.EnginesRefreshed < 1 {
		t.Errorf("EnginesRefreshed = %d, want at least the restored engine refreshed", rep.EnginesRefreshed)
	}
	if got := engA.MaxTokens(); got != 32768 {
		t.Errorf("live engine A MaxTokens after reload = %d, want 32768 (live engines keep old params)", got)
	}

	engB, _, err := inst.EngineFactory("eng-b", "B", "t", "m")
	if err != nil {
		t.Fatalf("engine B: %v", err)
	}
	defer engB.Close()
	if got := engB.MaxTokens(); got != 16384 {
		t.Errorf("new engine B MaxTokens = %d, want 16384 (factory reads the swapped env)", got)
	}
	if _, hasRecall := engB.AllTools()["Recall"]; !hasRecall {
		t.Error("new engine B must have the Recall tool (per-engine deps carry the store)")
	}
	// The post-reload env's tool prompts must match the startup harvest —
	// the orchestrator's Deps.ShortStore/LSPReg wiring decides whether the
	// harvest sees the same tool set a fresh engine gets.
	if got := len(inst.EnvHolder.Load().ToolPrompts); got != len(inst.ToolPrompts) || got == 0 {
		t.Errorf("post-reload ToolPrompts = %d entries, want the startup parity (%d)", got, len(inst.ToolPrompts))
	}
}

// TestStart_EnvHolderMirrorsStartupState pins that the initial Env carries
// exactly what Start computed — the reload baseline and every post-reload
// factory build start from a faithful snapshot.
func TestStart_EnvHolderMirrorsStartupState(t *testing.T) {
	home := reloadHome(t, "32k")
	t.Setenv("HOME", home)
	t.Setenv("GBOT_WS_ADDR", "127.0.0.1:0")
	// Deterministic startup log line to prove the gbot.log handler wiring.
	t.Setenv("GBOT_PREV_EXIT", "test-previous-exit")
	startInTempProject(t)

	inst, err := Start(Options{NoTUI: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		inst.LSPReg.Shutdown(ctx)
	})
	env := inst.EnvHolder.Load()
	if inst.SystemPrompt == "" || !strings.Contains(inst.SystemPrompt, "workspace=") {
		t.Errorf("startup SystemPrompt must be the built prompt, got %.200s", inst.SystemPrompt)
	}
	if env.Cfg != inst.Cfg {
		t.Error("env.Cfg must be the startup cfg (pointer identity)")
	}
	if env.Provider == nil || env.Provider.Name() != "t" {
		t.Errorf("env.Provider = %v, want t", env.Provider)
	}
	for _, name := range []string{"t", "t2"} {
		if _, ok := env.ProviderMap[name]; !ok {
			t.Errorf("env.ProviderMap missing %q", name)
		}
	}
	if env.Model != "m" {
		t.Errorf("env.Model = %q, want m", env.Model)
	}
	if env.PrimaryProviderCfg == nil || env.PrimaryProviderCfg.Name != "t" {
		t.Errorf("env.PrimaryProviderCfg = %+v, want t", env.PrimaryProviderCfg)
	}
	if env.ModelThinking["m"] != llm.EffortHigh {
		t.Errorf("env.ModelThinking[m] = %q, want high", env.ModelThinking["m"])
	}
	if env.SkillListing != inst.SkillListing {
		t.Error("env.SkillListing must equal the startup listing")
	}
	if len(env.ToolPrompts) != len(inst.ToolPrompts) || len(env.ToolPrompts) == 0 {
		t.Errorf("env.ToolPrompts = %d entries, want the startup tool prompts (%d)", len(env.ToolPrompts), len(inst.ToolPrompts))
	}
	if !reflect.DeepEqual(env.SkillCmds, inst.SkillCmdsForTUI) {
		t.Errorf("env.SkillCmds = %d entries, want the startup SkillCmdsForTUI (%d)", len(env.SkillCmds), len(inst.SkillCmdsForTUI))
	}
	if env.McpReg != nil {
		t.Errorf("env.McpReg = %v, want nil (no servers configured)", env.McpReg)
	}
	if env.PermissionChecker != nil {
		t.Errorf("env.PermissionChecker = %v, want nil (no rules configured)", env.PermissionChecker)
	}
	// Start must wire the slog default to the project's gbot.log
	// (project.Dir layout: $HOME/.gbot/projects/<slug cwd>/gbot.log).
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(home, ".gbot", "projects", project.Slug(cwd), "gbot.log")
	logData, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(logData), "previous instance exit") {
		t.Errorf("gbot.log must carry startup logging, got err=%v content=%.120q", err, logData)
	}
}

// TestStart_ReloadRouteRegistered proves the wui face end to end: the route
// is mounted on the live listener and answers with a reload report. The
// port-0 tests cannot see this (the addr is a pipe), so this binds a real
// port like TestStart_PortOpenImpliesRoutesReady.
func TestStart_ReloadRouteRegistered(t *testing.T) {
	t.Setenv("HOME", reloadHome(t, "32k"))
	port := freeTCPPort(t)
	t.Setenv("GBOT_WS_ADDR", "127.0.0.1:"+port)
	startInTempProject(t)

	// Start returns as soon as the listener is up; the instance is captured
	// so its LSP registry (gopls, writing under $HOME = t.TempDir) is shut
	// down before TempDir RemoveAll races it.
	type startResult struct {
		inst *Instance
		err  error
	}
	res := make(chan startResult, 1)
	go func() {
		inst, err := Start(Options{NoTUI: true})
		res <- startResult{inst, err}
	}()
	var started *Instance
	t.Cleanup(func() {
		inst := started
		if inst == nil {
			select {
			case r := <-res:
				inst = r.inst
			case <-time.After(2 * time.Second):
			}
		}
		if inst == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		inst.LSPReg.Shutdown(ctx)
	})
	base := "http://127.0.0.1:" + port
	timeout := time.After(5 * time.Second)
	for {
		resp, err := http.Post(base+"/api/settings/reload", "application/json", strings.NewReader("{}"))
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			closeErr := resp.Body.Close()
			if closeErr != nil {
				t.Logf("close reload body: %v", closeErr)
			}
			if readErr != nil {
				t.Fatalf("read reload body: %v", readErr)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("POST /api/settings/reload status = %d, want 200", resp.StatusCode)
			}
			var rep reload.Report
			if err := json.Unmarshal(body, &rep); err != nil {
				t.Fatalf("decode reload report: %v", err)
			}
			if !rep.Applied {
				t.Fatalf("reload via route must apply, got %+v", rep)
			}
			// No file changed since Start: both invariant rows must read
			// unchanged — a broken orchestrator baseline (wrong dirs) would
			// flip them to reloaded.
			settingsUnchanged, promptUnchanged := false, false
			for _, row := range rep.Files {
				if strings.Contains(row.Path, "settings.json") && row.Status == reload.StatusUnchanged {
					settingsUnchanged = true
				}
				if row.Path == "MEMORY.md · CLAUDE.md" && row.Status == reload.StatusUnchanged {
					promptUnchanged = true
				}
			}
			if !settingsUnchanged || !promptUnchanged {
				t.Fatalf("no-op reload rows: settingsUnchanged=%v promptUnchanged=%v, files=%+v", settingsUnchanged, promptUnchanged, rep.Files)
			}
			break
		}
		select {
		case <-timeout:
			t.Fatalf("route never answered: %v", err)
		case r := <-res:
			if r.err != nil {
				t.Fatalf("Start failed: %v", r.err)
			}
			started = r.inst
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// TestStart_ReloadStatusRoutesRegistered proves the lazy status surface end
// to end: real listener → mux → source tracker → real temp-HOME files →
// HTTP JSON. The cold-start shape mirrors the Go tracker test: only the four
// always-present sources emit rows, walk sources stay hidden with no
// CLAUDE.md/AGENTS.md anywhere in the temp HOME or project.
func TestStart_ReloadStatusRoutesRegistered(t *testing.T) {
	t.Setenv("HOME", reloadHome(t, "32k"))
	port := freeTCPPort(t)
	t.Setenv("GBOT_WS_ADDR", "127.0.0.1:"+port)
	startInTempProject(t)

	type startResult struct {
		inst *Instance
		err  error
	}
	res := make(chan startResult, 1)
	go func() {
		inst, err := Start(Options{NoTUI: true})
		res <- startResult{inst, err}
	}()
	var started *Instance
	t.Cleanup(func() {
		inst := started
		if inst == nil {
			select {
			case r := <-res:
				inst = r.inst
			case <-time.After(2 * time.Second):
			}
		}
		if inst == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		inst.LSPReg.Shutdown(ctx)
	})
	base := "http://127.0.0.1:" + port
	timeout := time.After(5 * time.Second)
	var st reload.Status
	for {
		resp, err := http.Get(base + "/api/reload/status")
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			closeErr := resp.Body.Close()
			if closeErr != nil {
				t.Logf("close status body: %v", closeErr)
			}
			if readErr != nil {
				t.Fatalf("read status body: %v", readErr)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /api/reload/status status = %d, want 200", resp.StatusCode)
			}
			if err := json.Unmarshal(body, &st); err != nil {
				t.Fatalf("decode status: %v", err)
			}
			break
		}
		select {
		case <-timeout:
			t.Fatalf("route never answered: %v", err)
		case r := <-res:
			if r.err != nil {
				t.Fatalf("Start failed: %v", r.err)
			}
			started = r.inst
		case <-time.After(20 * time.Millisecond):
		}
	}

	byID := map[reload.SourceID]reload.Source{}
	for _, s := range st.Sources {
		byID[s.ID] = s
		if strings.HasPrefix(string(s.ID), "claude_md_") || strings.HasPrefix(string(s.ID), "agents_md_") {
			t.Errorf("cold start must hide walk sources, got row %q (%s)", s.ID, s.State)
		}
	}
	want := map[string]reload.SourceState{
		"settings_json": reload.StateSynced,
		"memory_md":     reload.StateMissing,
		"system_md":     reload.StateBuiltin,
		"soul_md":       reload.StateBuiltin,
	}
	if len(st.Sources) != len(want) {
		t.Fatalf("sources = %d rows, want %d: %+v", len(st.Sources), len(want), st.Sources)
	}
	for id, state := range want {
		s, ok := byID[reload.SourceID(id)]
		if !ok {
			t.Errorf("missing row %q, have %v", id, st.Sources)
			continue
		}
		if s.State != state {
			t.Errorf("%s state = %q, want %q", id, s.State, state)
		}
	}
	if st.Stale != 0 {
		t.Errorf("Stale = %d, want 0 on cold start", st.Stale)
	}

	resp, err := http.Get(base + "/api/reload/content?id=settings_json")
	if err != nil {
		t.Fatalf("GET content: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("content status = %d, want 200", resp.StatusCode)
	}
	var c reload.SourceContent
	if err := json.Unmarshal(body, &c); err != nil {
		t.Fatalf("decode content: %v", err)
	}
	if !strings.Contains(c.Content, `"max_tokens":"32k"`) {
		t.Errorf("settings content = %.120q, want the 32k fixture bytes", c.Content)
	}

	resp2, err := http.Get(base + "/api/reload/content?id=nope")
	if err != nil {
		t.Fatalf("GET unknown content: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown id status = %d, want 400", resp2.StatusCode)
	}

	// The orchestrator's Deps.Sources wiring: an applied reload must
	// reinstall the tracker snapshot, so a file edited after Start reads
	// synced again. A dropped Deps field leaves the tracker at its
	// construction-time snap and the row would stay stale.
	settingsPath := filepath.Join(os.Getenv("HOME"), ".gbot", "settings.json")
	fresh, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	if err := os.WriteFile(settingsPath, fresh, 0o600); err != nil {
		t.Fatalf("touch settings: %v", err)
	}
	// Pin the mtime forward: a same-byte rewrite inside one coarse clock
	// tick would leave the row synced and let the POST-below pass with a
	// dropped Deps.Sources. The pre-POST stale check is the proof that the
	// tracker saw the edit at all.
	future := time.Now().Add(time.Hour) // REAL-TIME: mtime must sit ahead of the real file clock
	if err := os.Chtimes(settingsPath, future, future); err != nil {
		t.Fatalf("chtimes settings: %v", err)
	}
	respPre, err := http.Get(base + "/api/reload/status")
	if err != nil {
		t.Fatalf("GET status after touch: %v", err)
	}
	bodyPre, _ := io.ReadAll(respPre.Body)
	_ = respPre.Body.Close()
	var stPre reload.Status
	if err := json.Unmarshal(bodyPre, &stPre); err != nil {
		t.Fatalf("decode status after touch: %v", err)
	}
	if stPre.Stale != 1 {
		t.Fatalf("Stale after touch = %d, want 1 (settings_json must read stale before any reload)", stPre.Stale)
	}
	resp3, err := http.Post(base+"/api/settings/reload", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("POST reload: %v", err)
	}
	body3, _ := io.ReadAll(resp3.Body)
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("POST reload status = %d", resp3.StatusCode)
	}
	var rep3 reload.Report
	if err := json.Unmarshal(body3, &rep3); err != nil {
		t.Fatalf("decode reload report: %v", err)
	}
	if !rep3.Applied {
		t.Fatalf("reload must apply, got %+v", rep3)
	}
	resp4, err := http.Get(base + "/api/reload/status")
	if err != nil {
		t.Fatalf("GET status after reload: %v", err)
	}
	body4, _ := io.ReadAll(resp4.Body)
	_ = resp4.Body.Close()
	if resp4.StatusCode != http.StatusOK {
		t.Fatalf("GET status after reload = %d", resp4.StatusCode)
	}
	var st4 reload.Status
	if err := json.Unmarshal(body4, &st4); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if st4.Stale != 0 {
		t.Errorf("Stale = %d after an applied reload, want 0 (Deps.Sources reinstall)", st4.Stale)
	}
	for _, src := range st4.Sources {
		if src.ID == reload.SrcSettingsJSON && src.State != reload.StateSynced {
			t.Errorf("settings_json = %q after reload, want synced", src.State)
		}
	}
}
