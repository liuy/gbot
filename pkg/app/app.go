package app

import (
	"log/slog"

	"github.com/liuy/gbot/pkg/config"
	"github.com/liuy/gbot/pkg/engine"
	"github.com/liuy/gbot/pkg/hooks"
	"github.com/liuy/gbot/pkg/hub"
	"github.com/liuy/gbot/pkg/llm"
	"github.com/liuy/gbot/pkg/lsp"
	"github.com/liuy/gbot/pkg/media"
	"github.com/liuy/gbot/pkg/memory/short"
	"github.com/liuy/gbot/pkg/plugins"
	"github.com/liuy/gbot/pkg/reload"
	"github.com/liuy/gbot/pkg/transport"
	"github.com/liuy/gbot/pkg/tui"
	"github.com/liuy/gbot/pkg/types"
)

type Options struct {
	DaemonMode bool
	NoTUI      bool // no bubbletea loop: set by -d and -p; the only "headless" axis
	WSPort     string
	Verbose    bool
	// HereDaemon marks a --here instance: it stays in its cwd instead of the
	// global daemon's ~/.gbot/daemon chdir, so its project dir (and PID file)
	// is the cwd's — a per-directory instance next to the global one.
	HereDaemon bool
}

type Instance struct {
	EngineMgr          *engine.EngineManager
	EngineFactory      tui.EngineFactoryFn
	Store              *short.Store
	SessionID          string
	Cfg                *config.Config
	ProviderMap        config.ProviderMap
	Provider           llm.Provider
	Model              string
	PrimaryProviderCfg *config.Provider
	SystemPrompt       string
	SkillListing       string
	ToolPrompts        []string
	MainRefs           *engine.ToolRefs
	SkillCmdsForTUI    []types.SkillCommand
	HookSystem         *hooks.Hooks
	WorkingDir         string
	ProjectDir         string
	// NoTUI on the Instance means "no bubbletea loop consumes TUIHandler
	// events" — engines must get a plain hub, not the TUI handler.
	NoTUI       bool
	WSPort      string
	Hub         *hub.Hub
	MediaStores []*media.Store
	LSPReg      *lsp.Registry
	Logger      *slog.Logger
	PIDCleanup  func()
	// DreamDone closes when the dream timer goroutine returns; Cleanup and
	// the upgrade exit join it (bounded) before closing the store so a
	// mid-tick dream persist cannot race the close.
	DreamDone chan struct{}
	// Reloader drives the manual two-phase config reload; EnvHolder is the
	// swap seam the engine factory and refresh closures read at call time.
	Reloader  *reload.Orchestrator
	EnvHolder *reload.EnvHolder
	// TransportHub is the plugin stream transport; Protocols owns the plugin
	// protocol runners loaded into the daemon's JS host on top of it — the
	// reload reconciles them (disabled plugins close, re-enabled ones boot)
	// and Cleanup shuts them all down.
	TransportHub *transport.Hub
	Protocols    *plugins.ProtocolRegistry
	// Services manages the plugins' declared processes; nil never
	// happens in production, tests build Instances without it. Cleanup closes
	// it: the processes are stopped and the listeners and drain released.
	Services *plugins.Manager
	// CuaShutdown closes the cua host's connection cache and releases the
	// engine last — in-flight client sessions unwind first. nil in tests.
	CuaShutdown func()
}
