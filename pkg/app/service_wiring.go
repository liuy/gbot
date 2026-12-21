package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"time"

	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/plugins"
	"github.com/liuy/gbot/pkg/reload"
)

// Service states the wiring acts on (plugins.ServiceState.State values).
const (
	stateReady   = "ready"
	stateStopped = "stopped"
)

const (
	// mcpSyncRetries bounds the attempts when the registry's reload lock is
	// held; after that the next ready/stopped transition retries.
	mcpSyncRetries = 5
	// mcpSyncDrain mirrors the reload's in-flight drain timeout.
	mcpSyncDrain = 10 * time.Second
)

// mcpSyncRetryDelay spaces the busy retries (tests shrink it).
var mcpSyncRetryDelay = time.Second

// mcpSyncBeforeInstall runs once before a late registry is installed into the
// holder (test seam for the reload race; nil in production).
var mcpSyncBeforeInstall func()

// serviceRunner builds the docker CLI runner the Manager is wired with. A
// variable so the package's TestMain can hand Start a fake: every
// Start-shaped test runs the orphan scan, and the real CLI would list the
// user's managed containers and remove any whose plugin is absent from the
// test's temp HOME.
var serviceRunner = plugins.OSCommandRunner

// serviceFrame is the daemon-to-module push. Service keeps the
// plugins.ServiceState JSON shape; Env is cleared because the module reads it
// through host.serviceState and strips it before anything reaches the card.
type serviceFrame struct {
	Type                string               `json:"type"`
	Service             plugins.ServiceState `json:"service"`
	ToolsNewEnginesOnly bool                 `json:"toolsNewEnginesOnly,omitempty"`
}

// wireServices connects the service Manager to the protocol runners and the
// env holder. Every state change is pushed to the module of the same plugin;
// ready and stopped first sync MCP so the ready frame already says whether
// only new engines will see the tools. Nothing here blocks startup: the
// startup reconcile is reconcileAllFromDisk, run on its own goroutine. opts
// carries the Manager's data roots (tests pin theirs; production leaves them
// empty for the constructor's one-time HOME lookup). The registry carries the
// state lookup too, so a runner the reload boots later answers
// host.serviceState like the startup ones.
func wireServices(runner plugins.CommandRunner, holder *reload.EnvHolder, reg *plugins.ProtocolRegistry, workingDir string, opts plugins.ManagerOpts) *plugins.Manager {
	mgr := plugins.NewServiceManager(runner, opts)
	mgr.OnState(func(plugin string, st plugins.ServiceState) {
		var late bool
		if st.State == stateReady || st.State == stateStopped {
			late = syncMcp(holder, workingDir, plugin, mgr.McpServers(plugin))
		}
		st.Env = nil
		frame, err := json.Marshal(serviceFrame{Type: "service", Service: st, ToolsNewEnginesOnly: late})
		if err != nil {
			// Plain strings and ints: unreachable today, but a dropped frame
			// beats a panic on the drain goroutine.
			slog.Warn("plugins: service frame encode", "plugin", plugin, "error", err)
			return
		}
		reg.Notify(plugin, string(frame))
	})
	reg.SetServiceStateFn(mgr.State)
	reg.SetServiceLogTailFn(mgr.ServiceLogTail)
	return mgr
}

// syncMcp registers the plugin's servers as they resolve on disk right now
// rather than at the next reload. Returns true on the late path, where no
// registry existed when the live engines were built, so only engines created
// from now on see the tools.
func syncMcp(holder *reload.EnvHolder, workingDir, plugin string, servers map[string]mcp.ScopedMcpServerConfig) bool {
	env := holder.Load()
	if reg := env.McpReg; reg != nil {
		reconcileWithRetry(reg, env, workingDir, plugin, servers)
		return false
	}
	// Same construction as the reload's first-server path; no config watcher,
	// the project .mcp.json stays the reload's business.
	reg := mcp.NewRegistry(mcp.NewClientManager(mcp.TransportFactory{}, true, workingDir), mcp.ChangeCallbacks{})
	reconcileWithRetry(reg, env, workingDir, plugin, servers)
	if mcpSyncBeforeInstall != nil {
		mcpSyncBeforeInstall()
	}
	for {
		cur := holder.Load()
		if cur.McpReg == nil {
			// Shallow copy: every other field is whatever landed most recently.
			next := *cur
			next.McpReg = reg
			if holder.CompareAndSwap(cur, &next) {
				return true
			}
			continue // lost to a concurrent Store: re-read and retry
		}
		// A reload installed a registry while this sync ran. The holder's is
		// the one new engines see; adopt it and replay onto it instead of
		// orphaning it (nothing else would ever Close it).
		_ = reg.Close()
		reconcileWithRetry(cur.McpReg, cur, workingDir, plugin, servers)
		return true
	}
}

// reconcileWithRetry retries while the registry's reload lock is held by a
// reload or the file watcher. The config set is rebuilt per attempt because
// Reconcile writes preserved entries back into the map it is given.
func reconcileWithRetry(reg *mcp.Registry, env *reload.Env, workingDir, plugin string, servers map[string]mcp.ScopedMcpServerConfig) {
	for attempt := 1; ; attempt++ {
		if _, ok := reg.Reconcile(context.Background(), buildConfigs(env, workingDir, servers), mcpSyncDrain); ok {
			return
		}
		if attempt == mcpSyncRetries {
			slog.Warn("plugins: mcp reconcile busy, MCP registration deferred to next reconcile", "plugin", plugin)
			return
		}
		time.Sleep(mcpSyncRetryDelay)
	}
}

// syncPieces is the plugin source the late sync's fresh registry starts
// from (the startup discovery); a test swaps it to simulate discovery failing
// while the Manager already holds its pieces.
var syncPieces = plugins.LoadPluginPiecesTolerant

// buildConfigs starts from the existing registry, the source of truth
// (re-discovering would drop what the file watcher added); a fresh one starts
// from the same discovery as startup. The plugin's servers win by name.
func buildConfigs(env *reload.Env, workingDir string, servers map[string]mcp.ScopedMcpServerConfig) map[string]mcp.ScopedMcpServerConfig {
	var cfgs map[string]mcp.ScopedMcpServerConfig
	if reg := env.McpReg; reg != nil {
		cfgs = reg.GetConfigs()
	} else {
		var errs []mcp.ValidationError
		cfgs, errs = mcp.GetProjectMcpConfigsFromCwd(workingDir)
		for _, e := range errs {
			slog.Warn("mcp: skipping invalid server config", "path", e.Path, "error", e.Message)
		}
		pieces, err := syncPieces("")
		if err != nil {
			slog.Warn("plugins: plugin mcp servers skipped", "error", err)
		}
		for _, p := range pieces {
			maps.Copy(cfgs, p.McpServers)
		}
	}
	maps.Copy(cfgs, servers)
	return cfgs
}

// reconcileAllFromDisk is the startup reconcile. The tolerant pieces source keeps a
// plugin with broken config/hooks in the list so stopTrackedNotIn cannot mistake it
// for uninstalled and stop its process; a discovery failure must not enqueue
// anything, since empty pieces would make every tracked plugin look gone — at
// startup that is none, but the function's contract must not depend on when it
// runs.
func reconcileAllFromDisk(mgr *plugins.Manager) {
	pieces, err := plugins.LoadPluginPiecesTolerant("")
	if err != nil {
		slog.Warn("plugins: startup reconcile skipped", "error", err)
		return
	}
	mgr.ReconcileAllAsync(pieces)
}
