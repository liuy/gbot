package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/liuy/gbot/pkg/config"
	"github.com/liuy/gbot/pkg/connector/wechat"
	ctxbuild "github.com/liuy/gbot/pkg/context"
	cua "github.com/liuy/gbot/pkg/cua/router"
	"github.com/liuy/gbot/pkg/engine"
	"github.com/liuy/gbot/pkg/hooks"
	"github.com/liuy/gbot/pkg/hub"
	"github.com/liuy/gbot/pkg/llm"
	"github.com/liuy/gbot/pkg/lsp"
	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/media"
	"github.com/liuy/gbot/pkg/memory/dream"
	"github.com/liuy/gbot/pkg/memory/long"
	"github.com/liuy/gbot/pkg/memory/session"
	"github.com/liuy/gbot/pkg/memory/short"
	"github.com/liuy/gbot/pkg/permission"
	"github.com/liuy/gbot/pkg/plugins"
	"github.com/liuy/gbot/pkg/project"
	"github.com/liuy/gbot/pkg/reload"
	"github.com/liuy/gbot/pkg/tool/repl"
	"github.com/liuy/gbot/pkg/wui"

	skills "github.com/liuy/gbot/pkg/skills"
	"github.com/liuy/gbot/pkg/tool"
	"github.com/liuy/gbot/pkg/tool/agent"
	"github.com/liuy/gbot/pkg/tool/computer"
	"github.com/liuy/gbot/pkg/tool/fileedit"
	"github.com/liuy/gbot/pkg/tool/fileread"
	skilltool "github.com/liuy/gbot/pkg/tool/skill"
	"github.com/liuy/gbot/pkg/tool/task"
	"github.com/liuy/gbot/pkg/tui"
	"github.com/liuy/gbot/pkg/types"
)

// buildModelThinking delegates to config (shared with the reload orchestrator).
func buildModelThinking(cfg *config.Config) map[string]llm.Effort {
	return cfg.BuildModelThinking()
}

// restartWaitModeFn is the successor-marker seam for the two boot gates
// (preflight probe skip, final listen retry). Start captures its value once
// at entry — before acquirePID clears the env marker — so the captured
// value is what the gates see, in production and in tests alike.
var restartWaitModeFn = restartWaitMode

// Start performs full initialization: config loading, provider setup,
// engine restore, WeChat connectors, and WUI wiring. It returns an
// Instance holding everything RunTUI() or the Wails GUI needs.
// handleDaemonSignal is the signal-exit goroutine's body: load the
// late-wired closes (nil until their Store, or when the Load type-assert
// fails), run the ordered pre-exit actions, honor the handover/step-down PID
// gate, then exit through the osExit seam. Extracted so the seam loads and
// the gate are unit-testable — the goroutine itself only adds the signal
// wait; verified live by the manual kill -TERM/kill -9 post-install smoke.
func handleDaemonSignal(supervisedClose, mcpExitClose, servicesExitClose, dreamCancelSlot *atomic.Value, pidCleanup func()) {
	mcpClose := func() {}
	if f, ok := mcpExitClose.Load().(func()); ok && f != nil {
		mcpClose = f
	}
	stopServices := func() {}
	if f, ok := servicesExitClose.Load().(func()); ok && f != nil {
		stopServices = f
	}
	closeWS := func() {
		if f, ok := supervisedClose.Load().(func()); ok && f != nil {
			f()
		}
	}
	var dreamCancel context.CancelFunc
	if f, ok := dreamCancelSlot.Load().(context.CancelFunc); ok && f != nil {
		dreamCancel = f
	}
	signalExitActions(dreamCancel, closeWS, stopServices, mcpClose)
	if !handedOver.Load() && !steppedDown.Load() {
		pidCleanup()
	}
	osExit(0)
}

// signalExitActions runs the daemon's pre-exit steps on SIGINT/SIGTERM, in
// order: dream cancel (stops new ticks), the supervised WS close (1012 close
// frame to the browser), the managed service processes (after the HTTP drain
// because in-flight requests may still use the console proxy), then the MCP
// registry close (stdio server process tree teardown — the most destructive
// step last, when nothing else needs the subprocesses). All slots nil-guarded:
// before the late wires exist the corresponding step is a no-op.
func signalExitActions(dreamCancel context.CancelFunc, closeWS, stopServices, mcpClose func()) {
	if dreamCancel != nil {
		dreamCancel()
	}
	if closeWS != nil {
		closeWS()
	}
	if stopServices != nil {
		stopServices()
	}
	if mcpClose != nil {
		mcpClose()
	}
}

// The caller handles the WeChat login subcommand before calling Start.
func Start(opts Options) (*Instance, error) {
	var mediaStores []*media.Store

	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}

	workingDir, _ := os.Getwd()
	projectDir := project.Dir(workingDir)
	// A --here instance keeps its cwd: its project dir is the cwd's (computed
	// above), so `gbot start --here` pins one instance per directory alongside
	// the global daemon — which is exactly why the chdir is gated here.
	if opts.DaemonMode && !opts.HereDaemon {
		// Chdir to a fixed location so daemon state (PID, memory, session)
		// is isolated from project-specific gbot instances.
		daemonDir := filepath.Join(home, ".gbot", "daemon")
		_ = os.MkdirAll(daemonDir, 0755)
		if err := os.Chdir(daemonDir); err == nil {
			workingDir = daemonDir
			projectDir = project.Dir(workingDir)
		}
	}

	// Logging comes up FIRST, before the upgrader and the PID lock: a child
	// dying anywhere in the handover/acquire window used to leave no trace
	// except the parent's "timed out" (2026-12-06 restart-failure hunt).
	_ = os.MkdirAll(projectDir, 0o755)
	logLevel := slog.LevelInfo
	if opts.Verbose {
		logLevel = slog.LevelDebug
	}
	logPath := filepath.Join(projectDir, "gbot.log")
	if f := setupLogFile(logPath); f != nil {
		installLogHandler(f, logLevel)
	}
	// The windowsgui daemon has no console: runtime fatal output (a panic in
	// any goroutine) would be lost. Re-exec self with stderr appended to
	// gbot.log before any startup side effect runs; the child carries the
	// GBOT_STDERR_LOGGED marker and skips this.
	maybeReexecForStderrLog(runtime.GOOS, opts.DaemonMode, logPath)
	// Capture the successor marker BEFORE acquirePID clears it: both
	// restart-wait gates below run after that clear, so a fresh env read at
	// gate time would always see false and the Windows restart successor
	// would lose its probe skip and bind retry (EADDRINUSE boot failure).
	restartWaitActive := restartWaitModeFn()
	upg := newUpgraderFn()
	pidCleanup, err := acquirePID(projectDir, wsPortNumber(opts.WSPort), opts.HereDaemon, upg != nil && upg.HasParent())
	if err != nil {
		slog.Error("app: acquirePID failed", "error", err)
		return nil, err
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	// One exit chain, three triggers: SIGINT/SIGTERM, the shutdown endpoint
	// and the Windows restart gate all land here, so pidCleanup, the
	// handedOver/steppedDown gate and the teardown order have exactly one
	// definition (handleDaemonSignal).
	shutdownTrigger := func() { sigCh <- syscall.SIGTERM }
	var dreamCancel context.CancelFunc
	var dreamDone chan struct{}
	// Late-wired: the connector that must receive the 1012 close exists
	// only later in the boot; TERM before that just exits (nothing to
	// notify yet — same as pre-existing behavior).
	var supervisedClose atomic.Value // func()
	// Late-wired like supervisedClose: the MCP registry exists before the
	// env holder is built, but the signal goroutine can only read the close
	// through this seam. os.Exit skips Instance.Cleanup, so without this a
	// SIGTERM/SIGINT exit leaks every stdio server process tree.
	var mcpExitClose atomic.Value // func()
	// Late-wired like the two above: the service Manager exists once the
	// services are wired, and os.Exit skips Instance.Cleanup, so without this
	// a SIGTERM/SIGINT exit leaves every managed service process running.
	var servicesExitClose atomic.Value // func()
	// Late-wired like the three above, and for a sharper reason: dreamCancel is
	// assigned ~500 lines into the boot while this goroutine is already live.
	// Capturing the plain var lets a boot-time SIGINT read a func value the
	// boot is still writing and cancel a half-constructed cancelCtx; the slot
	// gives the two goroutines an edge and a clean nil until the Store.
	var dreamCancelSlot atomic.Value // context.CancelFunc
	go func() {
		<-sigCh
		handleDaemonSignal(&supervisedClose, &mcpExitClose, &servicesExitClose, &dreamCancelSlot, pidCleanup)
	}()

	// The Android app passes the last cold-cycle exit reason here via
	// ApplicationExitInfo (GBOT_PREV_EXIT): OOM/ANR/signal — answers
	// "why did the previous instance die" right at the top of the log.
	if v := os.Getenv("GBOT_PREV_EXIT"); v != "" {
		slog.Info("app: previous instance exit", "info", v)
	}

	cfg, cfgWarn := loadConfigForgiving()
	if cfgWarn != nil {
		slog.Warn("config: settings load failed, using defaults", "reason", cfgWarn.Reason)
	}
	// Before LoadAndInitialize and the startup scan parse any manifest: the
	// browser plugin's ${GBOT_PROXY} resolves from this value (cfg.Web may be
	// nil; a nil map read is "").
	plugins.SetWebProxy(cfg.Web[config.WebProxyKey])

	StartPprofServer(cfg.PprofAddr, upg)

	// The degrade ladder: boot never dies on config (user ruling). Broken
	// settings fall back tier by tier — see config.ResolveBoot.
	boot := config.ResolveBoot(cfg)
	for _, note := range boot.Notes {
		slog.Warn("config: " + note)
	}
	providerMap, provider, model, primaryProviderCfg := boot.Providers, boot.Provider, boot.Model, boot.Primary
	configParseWarn := ""
	if cfgWarn != nil {
		configParseWarn = cfgWarn.Reason
	}

	skillReg := skills.NewRegistry(workingDir)
	if err := skillReg.Load(); err != nil {
		slog.Warn("main: skill registry load failed", "error", err)
	}

	agent.InitLoader(workingDir)

	loadedPlugins, pluginErr := plugins.LoadAndInitialize(context.Background(), workingDir)
	if pluginErr != nil {
		slog.Warn("main: plugin loading failed", "error", pluginErr)
	}
	// Transport wiring loads plugin protocol modules into the JS host and
	// registers them with the hub. On per-module failure the daemon
	// continues without that plugin's live channels.
	transportHub, protocolReg := wireTransport(loadedPlugins)
	if loadedPlugins != nil && len(loadedPlugins.ReplScripts) > 0 {
		scripts := make([]repl.ReplScript, 0, len(loadedPlugins.ReplScripts))
		for _, ps := range loadedPlugins.ReplScripts {
			scripts = append(scripts, repl.ReplScript{Name: ps.Plugin + ":" + ps.Name, Source: ps.Source})
		}
		repl.SetReplScripts(scripts)
	}

	logger := slog.Default()

	h := hub.NewHub()

	var pluginServers map[string]mcp.ScopedMcpServerConfig
	if loadedPlugins != nil {
		pluginServers = loadedPlugins.McpServers
	}
	// The cua engine is part of the process (D2): built once, mounted on the
	// wui mux inside the needWS block, and handed to the repl's `cua` global
	// as the in-process host. A build failure degrades to "no local engine"
	// rather than skipping the boot — the stub backend cannot fail on Linux,
	// so this never fires in practice.
	cuaLocalEngine, cuaShutdown, cuaHandler, cuaErr := newCuaEngineParts()
	if cuaErr != nil {
		slog.Error("cua engine mount failed; desktops unavailable", "error", cuaErr)
		cuaShutdown = nil
	} else {
		// The repl installs the `cua` global in every session created from
		// here on; the host's connection cache closes ahead of the engine
		// release (CuaShutdown is Instance.Cleanup's last cua step).
		cuaHost := cua.NewHost(cua.HostOptions{LocalEngine: cuaLocalEngine})
		shutdown := cuaShutdown
		cuaShutdown = func() {
			cuaHost.Close()
			shutdown()
		}
		repl.SetCuaHost(cuaHost)
	}
	// LoadAndConnectMCP never returns a non-nil error: bad server configs are
	// logged at the source and per-server connect failures land in the
	// returned registry. The error return stays for the reload path's
	// signature, so there is no guard to write here.
	mcpRegistry, _ := mcp.LoadAndConnectMCP(context.Background(), workingDir, mcp.TransportFactory{}, pluginServers)

	contextWindow := primaryProviderCfg.ResolveContext(model)
	maxTokens := primaryProviderCfg.ResolveMaxTokens(model)

	var hooksConfig hooks.HooksConfig
	if len(cfg.Hooks) > 0 {
		if err := json.Unmarshal(cfg.Hooks, &hooksConfig); err != nil {
			slog.Warn("main: failed to parse hooks config", "error", err)
		}
	}
	hookExecutor := &hooks.CommandExecutor{
		Env: []string{
			hooks.FormatEnvVar("GBOT_PROJECT_DIR", workingDir),
		},
	}
	hookSystem := hooks.NewHooks(hooksConfig, hookExecutor)

	if loadedPlugins != nil {
		if len(loadedPlugins.Hooks) > 0 {
			hooksConfig = plugins.MergeHooks(hooksConfig, loadedPlugins.Hooks)
			hookSystem.ReloadConfig(hooksConfig)
		}
		_ = loadedPlugins.EnvVars
		skillReg.RegisterPluginSkills(loadedPlugins.Skills)
		agent.GlobalLoader().RegisterPluginAgents(loadedPlugins.Agents)
	}

	skillCmdsForTUI := skillReg.GetSkillToolSkills()

	configDir, _ := config.ConfigDir()
	permRules := permission.LoadConfig(configDir, workingDir)
	var permChecker *permission.Checker
	if len(permRules) > 0 {
		permChecker = permission.NewChecker(permRules)
		slog.Info("main: permission rules loaded", "count", len(permRules))
	}

	var permCheckerIface permission.PermissionChecker
	if permChecker != nil {
		permCheckerIface = permChecker
	}

	lspReg := lsp.NewRegistry(workingDir)
	lspReg.Scan(lsp.DefaultServers)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		lspReg.Start(ctx, lsp.DefaultServers)
	}()

	needWS := opts.NoTUI || opts.WSPort != "8765" || os.Getenv("GBOT_WS_ADDR") != ""
	var wsRegistry *computer.ConnectionRegistry
	var wsMux *http.ServeMux
	wsListenAddr := func() string {
		if env := os.Getenv("GBOT_WS_ADDR"); env != "" {
			return env
		}
		return ":" + opts.WSPort
	}
	if needWS {
		wsRegistry = computer.NewConnectionRegistry()
		// The listener intentionally starts LAST — after the wui routes
		// mount below — so "port accepts connections" == "server fully
		// initialized". Clients (the Android WebView page load retry)
		// then never race a half-booted daemon.
		wsMux = http.NewServeMux()
		// Preflight the bind so a port conflict fails fast, BEFORE engines,
		// hooks, and connectors run user-visible side effects; the real
		// listener still opens late (TOCTOU gap is harmless — the late
		// listen also errors fatally). Skipped on an upgraded child: it
		// inherits the listening fd, and a fresh bind would fail with
		// EADDRINUSE against the parent's still-live listener — the
		// conflict probe only makes sense on a cold boot. Also skipped in
		// supervised mode: the whole point there is binding ALONGSIDE the
		// still-draining predecessor (SO_REUSEPORT), which a plain probe
		// bind would misread as a conflict. Same skip for a restart-wait
		// successor: its predecessor holds the port mid-teardown, and the
		// final listen below retries until it lets go.
		if !supervisedMode() && !restartWaitActive && (upg == nil || !upg.HasParent()) {
			if ln, err := net.Listen("tcp", wsListenAddr()); err != nil {
				return nil, fmt.Errorf("ws server: %w", err)
			} else {
				_ = ln.Close()
			}
		}
	}

	var store *short.Store
	{
		// Two live processes on one memory.db are a proven loss class:
		// whichever closes first deletes the -wal/-shm under the peer.
		// Handover is handled parent-side (watchUpgradeExit skips
		// store.Close); double starts are rejected by acquirePID above.
		dbPath := filepath.Join(projectDir, "memory", "memory.db")
		s, err := short.NewStore(dbPath)
		if err != nil {
			slog.Warn("main: failed to open short-term store, persistence disabled", "error", err)
		} else {
			store = s
		}
	}
	if store != nil {
		// Runs on the shared Start path so wui/daemon users get it too.
		// Start runs once per process, and TUI and wui can share that
		// process, so exactly one loop exists.
		startSessionCleanup(store, 5*time.Second, 24*time.Hour)
	}

	// One process-global id minter shared by every engine's background table
	// (minted per engine inside CreateTools): engines, subagents and forks
	// all draw agent-N ids from the same counter, so every producer (main,
	// factory, dream, wechat) stays collision-free and resolvable in one
	// flat namespace.
	idMinter := agent.NewIDMinter()
	engineMgr := engine.NewEngineManager()
	engineMgr.SetIDMinter(idMinter)

	deps := engine.SharedDeps{
		WorkingDir: workingDir,
		SkillReg:   skillReg,
		McpReg:     mcpRegistry,
		Hooks:      hookSystem,
		Cfg:        cfg,
		Providers:  providerMap,
		LSPReg:     lspReg,
		WSRegistry: wsRegistry,
		ShortStore: store,
		EngineMgr:  engineMgr,
		IDMinter:   idMinter,
	}

	mainTaskList := task.NewList("")
	mainRefs := engine.CreateTools(deps, mainTaskList)

	// js hooks evaluate through the REPL VM. mainRefs.REPL is only the
	// process-global DEFAULT runner, serving dispatches that carry no
	// per-engine runner (engine-less contexts, tests). Engine-side dispatch
	// sites pin their own REPL via hooks.WithJsRunner, so each engine's js
	// hooks run in that engine's hook session with tools.* wired to its
	// executor. mainRefs.REPL deliberately has neither executor nor lister
	// wired: the tools object installs empty (nil lister), so a hook
	// misplaced into it fails on tools.X with a "not a function" TypeError
	// — visibly wrong instead of silently running against some other
	// engine. (Session.RunHook's "tool executor not available" panic can't
	// fire here: with no lister, no tool invoker is ever installed.)
	// Created before the first dispatch point (SessionStart below).
	hookSystem.SetJsHookRunner(mainRefs.REPL)

	modelThinking := buildModelThinking(cfg)

	skillListing := skilltool.BuildSkillListing(skillReg.GetSkillToolSkills(), contextWindow)
	var toolPrompts []string
	for _, t := range mainRefs.Reg.EnabledTools() {
		if p := t.Prompt(); p != "" {
			toolPrompts = append(toolPrompts, p)
		}
	}

	// The env holder is the reload seam: every factory call and context
	// refresh reads it at CALL time, so a reload swap propagates to new
	// engines and refreshed prompts while live engines keep their
	// construction-time values.
	holder := reload.NewEnvHolder(&reload.Env{
		Cfg:                cfg,
		ProviderMap:        providerMap,
		Provider:           provider,
		Model:              model,
		PrimaryProviderCfg: primaryProviderCfg,
		ModelThinking:      modelThinking,
		ToolPrompts:        toolPrompts,
		SkillListing:       skillListing,
		SkillCmds:          skillCmdsForTUI,
		PermissionChecker:  permCheckerIface,
		McpReg:             mcpRegistry,
		Degraded:           boot.Degraded,
		ConfigParseWarn:    configParseWarn,
	})
	// The signal-exit goroutine closes the registry through this seam —
	// Registry.Close is Once-idempotent, so this and a deferred Instance
	// Cleanup close never double-teardown.
	mcpExitClose.Store(mcpCloseFromHolder(holder))

	// Both the startup prompt and every later refresh are built from the same
	// construction-time workingDir. That is deliberate and is the same bug
	// class the original freeze fixed: re-resolving the dir made CLAUDE.md
	// appear and disappear with a bash `cd`, breaking the whole prompt-cache
	// prefix on every flip. A refresh re-reads the files behind this one dir,
	// never a live cwd.
	// The voice block rides in every user base system prompt unconditionally
	// (10-28 ruling): a conditional lazy attach re-prefilled the whole context
	// on the first voice turn of a long session, landing on the voice
	// first-response latency. The block keys off the per-message [voice]
	// marker prefix instead, so presence is behaviorally free.
	buildSystemPrompt := func() *ctxbuild.SystemPrompt {
		return ctxbuild.BuildSystemPromptSpec(workingDir, projectDir, toolPrompts, skillListing, "").WithVoiceBlock()
	}
	// The signature-gated rebuild: the memo collects the rebuild's real
	// inputs (env skill listing, runtime snapshot, context files), skips the
	// build when the serialized inputs are unchanged, and serializes
	// concurrent refreshes. toolPrompts never enter — they are never
	// rendered. MemoryDir stays "" (no TUI override): the built spec resolves
	// the workingDir-derived default, the same dir the cold-moment promotions
	// re-read.
	refreshMemo := ctxbuild.NewRefreshMemo(
		func() ctxbuild.RefreshInputs {
			env := holder.Load()
			g, p := ctxbuild.ContextFiles(workingDir)
			return ctxbuild.RefreshInputs{
				WorkingDir:   workingDir,
				ProjectDir:   projectDir,
				SkillListing: env.SkillListing,
				MemoryDir:    "",
				Runtime:      ctxbuild.CollectRuntimeInfo(workingDir),
				Global:       g,
				Project:      p,
			}
		},
		func(in ctxbuild.RefreshInputs) (*ctxbuild.SystemPrompt, map[string]string) {
			return ctxbuild.BuildSystemPromptSpecFromInputs(in).WithVoiceBlock(),
				ctxbuild.LoadContextFilesFrom(in.Global, in.Project)
		},
	)
	refreshContext := refreshMemo.Refresh
	systemPrompt := buildSystemPrompt()
	// This pre-read mirrors the engine's real boot install: the factory below
	// promotes fresh memory onto the canonical at creation (boot is
	// cache-cold), and the same bytes land here to seed the TUI meter — the
	// primary engine may not exist yet, so the value is built directly.
	if inj, ok := ctxbuild.ReadMemoryInjection(ctxbuild.MemoryDirFor(systemPrompt, workingDir)); ok {
		systemPrompt = systemPrompt.WithMemoryBlock(inj)
	}

	engineFactory := func(id, name, providerName, modelArg string) (*engine.Engine, *tui.TUIHandler, error) {
		env := holder.Load()
		engineProvider := env.Provider
		if providerName != "" {
			if p, found := env.ProviderMap[providerName]; found {
				engineProvider = p
			} else {
				slog.Warn("restore: provider not found, falling back to default",
					"provider", providerName, "model", modelArg, "engine_id", id)
			}
		} else {
			slog.Warn("restore: no provider prefix in model, falling back to default",
				"model", modelArg, "engine_id", id)
		}
		// A degraded boot persisted meta.json with Model:""; after the user
		// repairs settings and restarts, the empty arg must adopt the env's
		// real default model rather than rely on the provider's embedded
		// fallback (which only exists on some provider types).
		if modelArg == "" {
			modelArg = env.Model
		}
		var engineHub *hub.Hub
		var handler *tui.TUIHandler
		if opts.NoTUI {
			// No TUI loop — skip TUIHandler entirely. Its appCh
			// has no readEvents consumer without a bubbletea loop, so any
			// event would block the engine goroutine on appCh <- msg.
			engineHub = hub.NewHub()
		} else {
			engineHub, handler = tui.NewEngineHubWithHandler(id, nil)
		}
		engTaskList := task.NewList("")
		// Fresh SharedDeps per engine from the CURRENT env: live engines keep
		// their own older deps pointer (old cfg for their sub-agents).
		deps := engine.SharedDeps{
			WorkingDir: workingDir,
			SkillReg:   skillReg,
			McpReg:     env.McpReg,
			Hooks:      hookSystem,
			Cfg:        env.Cfg,
			Providers:  env.ProviderMap,
			LSPReg:     lspReg,
			WSRegistry: wsRegistry,
			ShortStore: store,
			EngineMgr:  engineMgr,
			IDMinter:   idMinter,
		}
		refs := engine.CreateTools(deps, engTaskList)
		var providerCfg *config.Provider
		if providerName == "" {
			providerCfg = env.PrimaryProviderCfg
		} else {
			for i := range env.Cfg.Providers {
				if env.Cfg.Providers[i].Name == providerName {
					providerCfg = &env.Cfg.Providers[i]
					break
				}
			}
			if providerCfg == nil {
				providerCfg = env.PrimaryProviderCfg
			}
		}
		engCtxWindow := providerCfg.ResolveContext(modelArg)
		engMaxTokens := providerCfg.ResolveMaxTokens(modelArg)
		engInputs := providerCfg.ResolveInput(modelArg)
		newEng := engine.New(&engine.Params{
			Provider:      engineProvider,
			ToolsProvider: refs.Reg.ToolMapFn(),
			Model:         modelArg,
			MaxTokens:     engMaxTokens,
			MaxTurns:      0,
			TokenBudget:   engCtxWindow,
			AutoCompact: engine.AutoCompactConfig{
				ContextWindow:          engCtxWindow,
				MaxConsecutiveFailures: 3,
			},
			Compactor:         nil,
			Logger:            logger,
			Dispatcher:        engineHub,
			MCPRegistry:       env.McpReg,
			Hooks:             hookSystem,
			PermissionChecker: env.PermissionChecker,
			WorkingDir:        workingDir,
			TaskList:          engTaskList,
			ModelThinking:     env.ModelThinking,
			EngineID:          id,
			InputModalities:   engInputs,
		})
		newEng.SetOnClose(func(sessionID string) {
			refs.REPL.CleanSession(sessionID)
		})
		engine.WireEngine(newEng, refs, deps.McpReg)
		// The voice block is user-facing only. The factory also re-creates
		// every PERSISTED engine on startup (restore.go), and the wechat
		// connector's engines ("wechat-<account>") are text channels — the
		// daemon-mode bare reset in wechat.go never runs under TUI, so the
		// wrap itself must skip them here.
		baseSpec := ctxbuild.BuildSystemPromptSpec(workingDir, projectDir, env.ToolPrompts, env.SkillListing, "")
		if strings.HasPrefix(id, "wechat-") {
			newEng.SetSystemPromptSpec(baseSpec)
		} else {
			newEng.SetSystemPromptSpec(baseSpec.WithVoiceBlock())
		}
		newEng.SetContextRefresher(refreshContext)
		// Boot is cache-cold: the canonical installed above carries no memory
		// block, and with no per-query re-read the first request would send a
		// memoryless prompt until a compaction or reload. Promote once here so
		// the effective prompt matches the meter baseline built above.
		newEng.PromoteTurnPrompt()
		newEng.SetSkillListing(env.SkillListing)
		newEng.SetAgentDefs(agent.ListAgentDefinitions())
		newEng.SetSharedDeps(&deps)
		newEng.SetSkillRegistry(skillReg)

		// Degraded boots skip session memory: every extraction would be a
		// doomed sub-engine query plus error-log noise.
		if env.Degraded == nil && !env.Cfg.SessionNotes.Disabled && store != nil && contextWindow > 0 {
			smCfg := session.DefaultConfig()
			smExtractFn := func(ctx context.Context, prompt string, notesPath string, messages []types.Message, sysPrompt string) error {
				editTool := fileedit.New()
				readTool := fileread.New()
				subEng := newEng.NewSubEngine(engine.SubEngineOptions{
					SystemPrompt:    sysPrompt,
					Tools:           map[string]tool.Tool{"Edit": editTool, "Read": readTool},
					MaxTurns:        0,
					Model:           "",
					ParentToolUseID: "",
					WorkingDir:      "",
					AgentType:       "session_memory",
					JobID:           "",
				})
				defer subEng.Close()

				if smName := env.Cfg.SessionNotes.Model; smName != "" {
					if smProv, smModel, err := env.Cfg.ResolveModelByName(smName); err != nil {
						slog.Warn("session memory: resolve model failed, inheriting parent", "model", smName, "error", err)
					} else if smProv != nil {
						if prov, ok := env.ProviderMap[smProv.Name]; ok {
							subEng.SetProvider(prov)
							subEng.SetModel(smModel)
						} else {
							slog.Warn("session memory: provider not in providerMap, inheriting parent", "provider", smProv.Name)
						}
					}
				}
				extractionUserMsg := types.NewUserMessage(
					[]types.ContentBlock{types.NewTextBlock(prompt)},
				)
				forkMessages := append(slices.Clone(messages), extractionUserMsg)
				result := subEng.RunForkedQuery(ctx, forkMessages, sysPrompt)
				if err := session.SanitizeNotes(notesPath); err != nil {
					slog.Warn("session memory: sanitize failed", "error", err)
				}
				return result.Error
			}
			sm := session.New(smCfg, projectDir, id, smExtractFn, slog.Default())
			sm.SetSystemPromptFn(newEng.SystemPrompt)
			newEng.SetSessionMemory(sm)
			slog.Info("session memory: wired", "engine_id", id)
		}

		newEng.SetToolRefs(refs)
		return newEng, handler, nil
	}

	// Managed plugin services: wired here because it needs the holder (the
	// late MCP registration swaps into it) and must precede the orchestrator,
	// whose reload re-reconciles after every apply.
	svcMgr := wireServices(serviceRunner(), holder, protocolReg, workingDir, plugins.ManagerOpts{})
	// Same seam as mcpExitClose below: the signal path's os.Exit skips Cleanup.
	servicesExitClose.Store(svcMgr.Close)

	// Orchestrator after the skills/hooks/agent wiring and the manager: its
	// baseline snapshot reads the just-wired state. LSPReg/ShortStore match
	// the boot-time deps so the ToolPrompts harvest reproduces the startup
	// tool set exactly.
	srcTracker := reload.NewSourceTracker(workingDir)
	orch := reload.NewOrchestrator(reload.Deps{
		WorkingDir: workingDir,
		ProjectDir: projectDir,
		PluginsDir: "",
		EngineMgr:  engineMgr,
		Hooks:      hookSystem,
		SkillReg:   skillReg,
		Env:        holder,
		Services:   svcMgr,
		Protocols:  protocolReg,
		LSPReg:     lspReg,
		ShortStore: store,
		Sources:    srcTracker,
	})
	// The startup reconcile spawns services whose binaries the install
	// already placed; the daemon must be interactive first.
	go reconcileAllFromDisk(svcMgr)
	var sessionID string
	if store != nil {
		sessionID = restoreEngines(restoreEnginesDeps{
			mgr:        engineMgr,
			factory:    engineFactory,
			store:      store,
			projectDir: projectDir,
			model:      model,
			minter:     idMinter,
		})
	}

	dreamEnabled, _, _, dreamCfgErr := cfg.Dream.Defaults()
	if dreamCfgErr != nil {
		slog.Warn("dream: config error, dream disabled", "error", dreamCfgErr)
		dreamEnabled = false
	}
	// Degraded boots skip the dream engine: every tick would be a doomed
	// query plus error-log noise. Only the provider-level signal gates this —
	// a tier-3 boot whose providers were rescued by a good file still dreams.
	if dreamEnabled && boot.Degraded == nil && store != nil && contextWindow > 0 {
		memoryDir := long.GetMemoryPath(workingDir)
		dreamEng, dreamHandler, dreamModel, dreamCtxWindow := createDreamEngine(dreamEngineDeps{
			Cfg:                cfg,
			ProviderMap:        providerMap,
			Provider:           provider,
			PrimaryProviderCfg: primaryProviderCfg,
			Model:              model,
			WorkingDir:         workingDir,
			Store:              store,
			Logger:             logger,
			NoTUI:              opts.NoTUI,
			EngineMgr:          engineMgr,
			IDMinter:           idMinter,
		})
		dreamEng.SetStore(store, projectDir)
		resumeDreamSession(dreamEng, store, projectDir)

		engineMgr.Add(&engine.EngineViewState{
			Engine:          dreamEng,
			Handler:         dreamHandler,
			Repl:            tui.NewReplSnapshot(),
			History:         nil,
			Thinking:        "", // System engine: skipped by PersistMeta anyway
			ID:              "dream",
			Name:            "Dream",
			ActiveSessionID: dreamEng.SessionID(),
			Model:           dreamModel,
			CreatedAt:       time.Now(),
			LastActiveAt:    time.Now(),
			ReadOnly:        false,
			System:          true,
		})

		dreamCtx, dreamCancelFn := context.WithCancel(context.Background())
		dreamCancel = dreamCancelFn
		dreamCancelSlot.Store(dreamCancelFn)
		dreamDone = make(chan struct{})
		_, idle, cooldown, _ := cfg.Dream.Defaults()
		go func() {
			defer close(dreamDone)
			dream.RunDreamTimer(dreamCtx, dream.TimerParams{
				Engine:        &dreamEngineAdapter{eng: dreamEng},
				Store:         store,
				IdleQuerier:   store,
				MemoryDir:     memoryDir,
				IdleThreshold: idle,
				Cooldown:      cooldown,
				TickInterval:  10 * time.Minute,
				Logger:        logger,
			})
		}()
		slog.Info("dream: persistent engine started",
			"model", dreamModel, "context_window", dreamCtxWindow)
	}

	states, _ := wechat.LoadAllStates(projectDir)
	for _, state := range states {
		if err := startWeChatConnector(startWeChatDeps{
			state:              state,
			engineMgr:          engineMgr,
			provider:           provider,
			model:              model,
			maxTokens:          maxTokens,
			contextWindow:      contextWindow,
			logger:             logger,
			mcpRegistry:        mcpRegistry,
			hookSystem:         hookSystem,
			modelThinking:      modelThinking,
			workingDir:         workingDir,
			projectDir:         projectDir,
			store:              store,
			deps:               deps,
			primaryProviderCfg: primaryProviderCfg,
			mediaStores:        &mediaStores,
			daemonMode:         opts.DaemonMode,
			env:                holder,
		}); err != nil {
			// Live guard: startWeChatConnector fails only when the engine
			// vanished between create and lookup (concurrent TUI "remove
			// engine"). One bad account must not stop the others.
			slog.Warn("wechat: start connector failed", "account_id", state.AccountID, "error", err)
		}
	}
	if len(states) > 0 {
		if err := engineMgr.PersistMeta(projectDir); err != nil {
			slog.Warn("wechat: persist meta failed", "error", err)
		}
	}

	if sessionID != "" {
		hookSystem.SessionStart(bootSessionStartCtx(context.Background(), engineMgr, sessionID), &hooks.HookInput{
			HookEventName: string(hooks.HookSessionStart),
			SessionID:     sessionID,
			Cwd:           workingDir,
			Source:        "startup",
		})
	}

	if needWS && wsMux != nil {
		wc := wui.New(engineMgr, providerMap, buildProviderConfigMap(cfg))
		wc.SetSTTDefault(cfg.STT.Default)
		wc.SetTTSDefault(cfg.TTS.Default)
		// Live degrade/provider sources: both read the env holder at frame
		// build time, so a successful reload clears the banner and repopulates
		// the picker without a restart (construction-time maps are empty on a
		// degraded boot).
		wc.SetDegradedFn(func() string {
			env := holder.Load()
			if env.ConfigParseWarn != "" {
				return env.ConfigParseWarn
			}
			if env.Degraded != nil {
				return env.Degraded.Reason
			}
			return ""
		})
		wc.SetProvidersFn(func() (map[string]llm.Provider, map[string]*config.Provider) {
			env := holder.Load()
			return env.ProviderMap, buildProviderConfigMap(env.Cfg)
		})
		if supervisedMode() {
			supervisedClose.Store(func() { wc.CloseForUpgrade() })
		}
		wc.SetCreateEngineFn(func(name string) (string, error) {
			currentProvider, currentModel := "", model
			if vs := engineMgr.Active(); vs != nil {
				if vs.Engine != nil && vs.Engine.Provider() != nil {
					currentProvider = vs.Engine.Provider().Name()
				}
				if vs.Engine != nil && vs.Engine.Model() != "" {
					currentModel = vs.Engine.Model()
				}
			}
			return createEngineForWUI(name, engineMgr, engineFactory, store, projectDir, wc, currentProvider, currentModel)
		})
		// engine_delete's session cleanup: same store + projectDir the
		// create path uses, going through the transactional engine-scoped
		// delete (messages and FTS entries cascade with the sessions).
		wc.SetDeleteSessionsFn(deleteSessionsFor(store, projectDir))
		// Dedicated media cache for HTTP attachment uploads — do NOT reuse the
		// wechat cache (it is only constructed when wechat is enabled). The
		// cleanup goroutine is stopped via the shared mediaStores slice at
		// shutdown (this slice is later assigned to Instance.MediaStores in
		// the return literal below — at this point in the function `inst`
		// does not exist yet, so we must append to the local slice).
		uploadCache, err := media.New()
		if err != nil {
			slog.Warn("wui: media cache init failed, WS uploads disabled", "error", err)
		} else {
			wc.SetMediaCache(uploadCache)
			mediaStores = append(mediaStores, uploadCache)
		}
		wui.RegisterStaticRoutes(wsMux)
		wui.RegisterChatWS(wsMux, wc)
		wui.RegisterUploadRoute(wsMux, wc)
		if transportHub != nil {
			wc.SetTransport(transportHub)
		}
		wui.RegisterPluginRoutes(wsMux, transportHub, svcMgr)
		wui.RegisterPluginSettingsRoutes(wsMux, svcMgr.State)
		wui.RegisterArtifactRoutes(wsMux, filepath.Join(projectDir, tool.ArtifactDirName), wc.ObserveLLM)
		wui.RegisterSettingsRoutes(wsMux)
		wui.RegisterAvatarRoutes(wsMux)
		wui.RegisterReloadRoute(wsMux, orch.Reload)
		wui.RegisterReloadStatusRoutes(wsMux, srcTracker)
		wui.RegisterRemoteDesktopRoutes(wsMux)
		wui.RegisterVNCProxyRoutes(wsMux)
		wui.RegisterSTTRoutes(wsMux)
		wui.RegisterTTSRoutes(wsMux)
		wui.RegisterLogRoutes(wsMux, logPath)
		// The engine's /cua route mounts unconditionally (D2) — a machine
		// running gbot exposes its desktop even with the plugin switched
		// off — right here, before the listener opens at the end of the
		// needWS block.
		if cuaHandler != nil {
			mountCuaRoutes(wsMux, cuaHandler)
		}
		// TUI-mode processes are gated from hot-restart entirely (the child
		// would die on raw-mode EIO after Ready — 2026-09-22 incident).
		// Code drives wui i18n; message is for CLI consumers.
		refusalCode, refusalMsg := "", ""
		if upg != nil && !opts.NoTUI {
			refusalCode = wui.RefusalTUIMode
			refusalMsg = "TUI mode cannot hot-restart — exit and start the new binary manually"
		}
		wui.RegisterAdminRoutes(wsMux, wui.AdminDeps{
			Probe:              wc.BusyReport,
			Upgrade:            restartGate(upg, opts.NoTUI, shutdownTrigger),
			UnsupportedCode:    refusalCode,
			UnsupportedMessage: refusalMsg,
			Version:            wui.AdminVersion{Build: VersionInfo()},
			PID:                os.Getpid(),
			// Stepdown lets the supervising app hand the PID lock to a
			// replacement BEFORE spawning it (the replacement's own boot
			// would otherwise trip the liveness guard against us). This
			// process keeps serving until it gets TERM — the overlap is
			// the restart. Lock discipline + TTL re-claim: supervised.go.
			Stepdown: func() (bool, wui.BusyReport) {
				return supervisedStepdown(wc.BusyReport, pidCleanup, projectDir)
			},
			// Shutdown feeds the SIGTERM exit chain for `gbot stop` (POST
			// /api/admin/shutdown): one exit path for signals and API calls.
			Shutdown: shutdownTrigger,
		})
		notifyUpgradeSignal(upg, restartGate(upg, opts.NoTUI, shutdownTrigger), wc.BusyReport, !opts.NoTUI)
		slog.Info("wui: mounted on ws mux", "engines", engineMgr.Count())

		// All routes mounted — NOW open the port (see comment at wsMux
		// creation): accepting a connection means every endpoint is live.
		wsAddr := wsListenAddr()
		var ln net.Listener
		switch {
		case upg != nil:
			ln, err = upg.Listen("tcp", wsAddr)
		case supervisedMode():
			// Overlap bind: the predecessor (if any) holds the port with
			// SO_REUSEPORT too, so both serve during the handover window.
			ln, err = listenTCPReuseport(wsAddr)
		case restartWaitActive:
			// Windows restart successor: the predecessor holds the listener
			// until its os.Exit (no tableflip handover), so retry the bind
			// until the port frees instead of failing with EADDRINUSE.
			ln, err = listenAfterPredecessor("tcp", wsAddr)
		default:
			ln, err = net.Listen("tcp", wsAddr)
		}
		if err != nil {
			return nil, fmt.Errorf("ws server: %w", err)
		}
		srv, err := computer.StartWSServerOn(wsRegistry, ln, wsMux)
		if err != nil {
			return nil, fmt.Errorf("ws server: %w", err)
		}
		slog.Info("ws:listen", "addr", wsAddr)
		if upg != nil {
			// Ready() is what tells the parent this child is fully initialized;
			// failing it makes the parent kill us — the rollback path. Sound
			// ONLY because TUI-mode parents never upgrade (upgradeGate): the
			// child is always daemon-mode, so everything that could still fail
			// after this point is fatal anyway. If TUI-as-attachable-client
			// ever lands, Ready must move past the TUI leg instead.
			if err := upg.Ready(); err != nil {
				return nil, fmt.Errorf("upgrade ready: %w", err)
			}
			slog.Info("upgrade: child ready, listeners handed over")
			go watchUpgradeExit(upg, srv, wc, dreamCancel, dreamDone, store, svcMgr.Close, mcpCloseFromHolder(holder))
		}
	}

	return &Instance{
		EngineMgr:          engineMgr,
		EngineFactory:      engineFactory,
		Store:              store,
		SessionID:          sessionID,
		Cfg:                cfg,
		ProviderMap:        providerMap,
		Provider:           provider,
		Model:              model,
		PrimaryProviderCfg: primaryProviderCfg,
		SystemPrompt:       systemPrompt.Flatten(),
		SkillListing:       skillListing,
		ToolPrompts:        toolPrompts,
		MainRefs:           &mainRefs,
		SkillCmdsForTUI:    skillCmdsForTUI,
		HookSystem:         hookSystem,
		WorkingDir:         workingDir,
		ProjectDir:         projectDir,
		NoTUI:              opts.NoTUI,
		WSPort:             opts.WSPort,
		Hub:                h,
		MediaStores:        mediaStores,
		LSPReg:             lspReg,
		Logger:             logger,
		PIDCleanup:         pidCleanup,
		DreamDone:          dreamDone,
		Reloader:           orch,
		EnvHolder:          holder,
		TransportHub:       transportHub,
		Protocols:          protocolReg,
		Services:           svcMgr,
		CuaShutdown:        cuaShutdown,
	}, nil
}

// listenRetryPause is the retry loop's pacing seam (pattern: startPollPause):
// tests assert the loop actually sleeps between bind attempts — a hot spin
// is invisible to every outcome-level assertion.
var listenRetryPause = time.Sleep

// listenAfterPredecessor retries the bind until the predecessor's teardown
// releases the port, bounded by restartWaitTotal: a Windows restart successor
// cold-binds while its predecessor holds the listener until os.Exit (no
// tableflip handover), so a plain net.Listen would race it with EADDRINUSE.
// The LAST bind error is returned so the caller's "ws server: %w" wrap
// surfaces the real conflict once the window closes.
func listenAfterPredecessor(network, addr string) (net.Listener, error) {
	var lastErr error
	deadline := time.Now().Add(restartWaitTotal)
	for {
		ln, err := net.Listen(network, addr)
		if err == nil {
			return ln, nil
		}
		lastErr = err
		if !time.Now().Before(deadline) {
			return nil, lastErr
		}
		listenRetryPause(pidWaitStep)
	}
}

// bootSessionStartCtx pins the session-owning engine's REPL as the js hook
// runner for the boot-time SessionStart dispatch, so the hook evaluates in
// that engine's hook session (per-engine semantics) instead of the
// process-global default. No owning engine or no REPL (lazy view states,
// engine-less setups) keeps the ctx bare — dispatch falls back to the
// default runner.
func bootSessionStartCtx(ctx context.Context, engineMgr *engine.EngineManager, sessionID string) context.Context {
	eng := engineMgr.EngineBySession(sessionID)
	if eng == nil {
		return ctx
	}
	if replTool := eng.ToolRefs().REPL; replTool != nil {
		return hooks.WithJsRunner(ctx, replTool)
	}
	return ctx
}

// dreamEngineDeps holds the dependencies for building the persistent dream engine.
type dreamEngineDeps struct {
	Cfg                *config.Config
	ProviderMap        map[string]llm.Provider
	Provider           llm.Provider
	PrimaryProviderCfg *config.Provider
	Model              string
	WorkingDir         string
	Store              *short.Store
	Logger             *slog.Logger
	NoTUI              bool
	// EngineMgr and IDMinter are prerequisite wiring for the tool whitelist
	// below being a config surface, not a runtime need of today's default
	// whitelist (which omits Message): the resolver must already address every
	// engine and background agent the moment a config adds Message to the list.
	EngineMgr *engine.EngineManager
	IDMinter  *agent.IDMinter
	// Tools overrides the dream tool whitelist (empty = the built-in default).
	// The whitelist is a config surface — today's default is the current tool
	// set, a future config may add Message/Agent.
	Tools []string
}

// createDreamEngine builds a top-level engine for dream memory consolidation.
// It reuses the standard CreateTools path (so it gets a proper ToolRefs/Reg),
// then applies a whitelist filter to keep only the tools dream needs.
func createDreamEngine(d dreamEngineDeps) (*engine.Engine, *tui.TUIHandler, string, int) {
	// Build the full tool set via the standard path.
	dreamRefs := engine.CreateTools(engine.SharedDeps{
		WorkingDir: d.WorkingDir,
		SkillReg:   nil,
		McpReg:     nil,
		Hooks:      nil,
		Cfg:        d.Cfg,
		Providers:  d.ProviderMap,
		LSPReg:     nil,
		WSRegistry: nil,
		ShortStore: d.Store,
		// Message resolver substrate: the tool is registered unconditionally,
		// so these decide what a whitelisted Message can reach. See
		// dreamEngineDeps for why they stay wired under the default whitelist.
		EngineMgr: d.EngineMgr,
		IDMinter:  d.IDMinter,
	}, task.NewList(""), engine.WithoutCron())

	// Whitelist: only tools dream needs.
	dreamWhitelist := d.Tools
	if len(dreamWhitelist) == 0 {
		dreamWhitelist = []string{
			"Read", "Write", "Edit", "Bash", "Grep", "Glob",
			"Recall",
		}
	}
	dreamDef := types.AgentDefinition{Tools: dreamWhitelist}
	dreamTools := agent.ResolveAgentTools(dreamRefs.Reg.ToolMapFn()(), &dreamDef)

	dreamProv := d.Provider
	dreamModel := d.Model
	if d.Cfg.Dream.Model != "" {
		if dp, dm, err := d.Cfg.ResolveModelByName(d.Cfg.Dream.Model); err != nil {
			slog.Warn("dream: resolve model failed, using default", "model", d.Cfg.Dream.Model, "error", err)
		} else if dp != nil {
			if p, ok := d.ProviderMap[dp.Name]; ok {
				dreamProv = p
				dreamModel = dm
			}
		}
	}

	dreamProviderCfg := d.PrimaryProviderCfg
	if dreamProv != d.Provider {
		for i := range d.Cfg.Providers {
			if d.Cfg.Providers[i].Name == dreamProv.Name() {
				dreamProviderCfg = &d.Cfg.Providers[i]
				break
			}
		}
	}
	dreamCtxWindow := dreamProviderCfg.ResolveContext(dreamModel)
	dreamMaxTokens := dreamProviderCfg.ResolveMaxTokens(dreamModel)

	var dreamHub types.EventDispatcher
	var dreamHandler *tui.TUIHandler
	if d.NoTUI {
		dreamHub = hub.NewHub()
	} else {
		h, handler := tui.NewEngineHubWithHandler("dream", nil)
		dreamHub = h
		dreamHandler = handler
	}

	dreamEng := engine.New(&engine.Params{
		Provider:      dreamProv,
		ToolsProvider: func() map[string]tool.Tool { return dreamTools },
		Model:         dreamModel,
		MaxTokens:     dreamMaxTokens,
		MaxTurns:      0,
		TokenBudget:   dreamCtxWindow,
		AutoCompact: engine.AutoCompactConfig{
			ContextWindow:          dreamCtxWindow,
			MaxConsecutiveFailures: 3,
		},
		Compactor:         nil,
		Logger:            d.Logger,
		Dispatcher:        dreamHub,
		MCPRegistry:       nil,
		Hooks:             nil,
		PermissionChecker: nil,
		WorkingDir:        d.WorkingDir,
		TaskList:          task.NewList(""),
		ModelThinking:     nil,
		EngineID:          "dream",
		InputModalities:   nil,
	})
	dreamEng.SetToolRefs(dreamRefs)
	// No MCP registry for the dream engine: it never forks agents or runs
	// skills, so there are no agent-scoped MCP servers to connect.
	engine.WireEngine(dreamEng, dreamRefs, nil)
	dreamEng.SetSystemPrompt(dream.SystemPrompt)
	dreamEng.SetOnClose(func(sessionID string) {
		dreamRefs.BashReg.CleanupCompleted()
	})
	dreamDisplayModel := dreamProv.Name() + "/" + dreamModel
	return dreamEng, dreamHandler, dreamDisplayModel, dreamCtxWindow
}

// dreamEngineAdapter bridges *engine.Engine to the dream.DreamEngine interface.
type dreamEngineAdapter struct {
	eng *engine.Engine
}

func (a *dreamEngineAdapter) IsBusy() bool {
	return a.eng.IsBusy()
}

func (a *dreamEngineAdapter) SessionID() string {
	return a.eng.SessionID()
}

// dreamQueryEndWaiter captures the Error of the first EventQueryEnd after
// Subscribe. Handle runs inside the engine's query goroutine (Hub.Dispatch
// is synchronous), so it must never block: the first event fills the
// 1-buffered channel and the select-default drops any later one.
type dreamQueryEndWaiter struct {
	ch chan error
}

func (w *dreamQueryEndWaiter) Handle(event hub.Event) {
	if event.Type != types.EventQueryEnd {
		return
	}
	select {
	case w.ch <- event.Error:
	default:
	}
}

// Query subscribes BEFORE invoking Query: an instantly-completing query
// dispatches its query_end from the spawned goroutine, and a waiter
// registered after that call would miss it. query_end carries the same
// error the removed synchronous query's QueryResult.Error did on every
// exit path, including the closed-engine rejection Query emits
// synchronously. ctx.Done() covers the
// beginQuery/goRun closing-guard hole (Close flips between them: no goroutine
// spawns, no event ever arrives), but it arms only where dreamCtx itself is
// cancelled — signal or upgrade exit, never the TUI-quit Cleanup path.
func (a *dreamEngineAdapter) Query(ctx context.Context, prompt string) error {
	h, ok := a.eng.Dispatcher().(*hub.Hub)
	if !ok || h == nil {
		return fmt.Errorf("dream: engine dispatcher is %T, want *hub.Hub", a.eng.Dispatcher())
	}
	w := &dreamQueryEndWaiter{ch: make(chan error, 1)}
	unsub := h.Subscribe(w)
	defer unsub()
	a.eng.Query(ctx, prompt, a.eng.SystemPrompt())
	select {
	case err := <-w.ch:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// resumeDreamSession restores the dream engine's previous session if one
// exists, otherwise creates a fresh one.
func resumeDreamSession(eng *engine.Engine, store *short.Store, projectDir string) {
	sessions, err := store.ListSessionsByEngine(projectDir, "dream", 1)
	if err == nil && len(sessions) > 0 {
		if _, err := eng.SwitchSession(sessions[0].SessionID); err == nil {
			slog.Info("dream: resumed session", "sessionID", sessions[0].SessionID[:8])
			return
		}
	}
	if err := eng.NewSession(projectDir, "Dream"); err != nil {
		slog.Warn("dream: create session failed", "error", err)
	}
}

// startSessionCleanup periodically deletes sessions older than 30 days for
// projectDir; empty orphan sessions are deliberately left to the on-demand
// path (see the loop body). The goroutine is cheap; no activity check needed
// (unlike TS single-thread). firstDelay separates the first pass from startup
// I/O; the loop then repeats every interval.
func startSessionCleanup(store *short.Store, firstDelay, interval time.Duration) {
	go func() {
		time.Sleep(firstDelay)
		for {
			// No PruneEmptySessions here: a freshly created session has no
			// title/messages yet and would be deleted before the user's
			// first message lands. Empty-session pruning stays on-demand
			// (TUI picker), where the session is not the active one.
			if cleaned, err := store.CleanupOldSessions(30 * 24 * time.Hour); err != nil {
				slog.Warn("cleanup:old_sessions_failed", "err", err)
			} else if cleaned > 0 {
				slog.Info("cleanup:old_sessions", "count", cleaned)
			}
			time.Sleep(interval)
		}
	}()
}
