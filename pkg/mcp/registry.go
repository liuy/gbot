// Package mcp implements the MCP (Model Context Protocol) client infrastructure.
// Source: src/services/mcp/ (22 files, ~12K lines TS)
//
// This file: useManageMCPConnections.ts (1142 lines) + client.ts batch/reconnect —
// server registry with lifecycle management, two-phase shutdown, and reconnect.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"math/rand"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
)

// mustLRU wraps lru.New; capacity is a positive constant so the only failure
// mode (non-positive capacity) is impossible at runtime.
func mustLRU[K comparable, V any](capacity int) *lru.Cache[K, V] {
	c, err := lru.New[K, V](capacity)
	if err != nil {
		panic(fmt.Sprintf("lru.New: %v", err))
	}
	return c
}

// ---------------------------------------------------------------------------
// Reconnection constants — Source: useManageMCPConnections.ts:16-18
// ---------------------------------------------------------------------------

var (
	// reconnectMinBackoff is the minimum backoff for ScheduleReconnect (tests can override).
	reconnectMinBackoff = time.Duration(InitialBackoffMs) * time.Millisecond
)

// ---------------------------------------------------------------------------
// Change callbacks — Source: useManageMCPConnections.ts:618-752
// ---------------------------------------------------------------------------

// ChangeCallbacks holds optional callbacks invoked when server data changes.
// Source: useManageMCPConnections.ts — updateServer / flushPendingUpdates
type ChangeCallbacks struct {
	// OnToolsChanged is called when a server's tool list changes (list_changed or reconnect).
	OnToolsChanged func(serverName string, tools []DiscoveredTool)
	// OnResourcesChanged is called when a server's resource list changes.
	OnResourcesChanged func(serverName string, resources []ServerResource)
	// OnCommandsChanged is called when a server's command list changes.
	OnCommandsChanged func(serverName string, commands []MCPCommand)
	// OnServerStatusChanged is called when a server's connection status changes.
	OnServerStatusChanged func(serverName string, conn ServerConnection)
}

// snapshotCallbacks reads the callback set under the lock: invocation sites
// run off the registry lock (notification handlers, reconnect completion,
// reload tails), and tests swap callbacks after construction — an unlocked
// field read there is a data race the detector fires on under full load.
// No defer: the critical section is one statement, and an explicit unlock
// keeps the mutation surface observable (a removed unlock leaks the lock,
// which TestSnapshotCallbacksReleasesLock pins; a defer→call swap would be
// race-only and invisible to go-mutesting's no-race runs).
func (r *Registry) snapshotCallbacks() ChangeCallbacks {
	r.mu.RLock()
	cbs := r.callbacks
	r.mu.RUnlock()
	return cbs
}

// ---------------------------------------------------------------------------
// Registry — Source: useManageMCPConnections.ts (orchestration hook)
//
// The Registry manages the lifecycle of all MCP server connections:
//   - Connecting to all configured servers (ConnectAll)
//   - Disconnecting individual servers (Disconnect)
//   - Toggling servers on/off (ToggleServer)
//   - Reconnecting with exponential backoff (Reconnect)
//   - Two-phase shutdown (Close)
//   - Providing discovered tools/commands/resources (GetTools/GetCommands/GetResources)
//
// Source mapping:
//   - ConnectAll      → useManageMCPConnections.ts:858-1024 + client.ts:2226-2403
//   - Reconnect       → useManageMCPConnections.ts:1046-1070 + client.ts:2137-2214
//   - Disconnect      → useManageMCPConnections.ts:810 + client.ts:1648-1673
//   - ToggleServer    → useManageMCPConnections.ts:1074-1107
//   - Close           → client.ts:1404-1581 (per-server teardown; registry just awaits)
//   - list_changed    → useManageMCPConnections.ts:617-751
// ---------------------------------------------------------------------------

// Registry manages a set of MCP server connections.
type Registry struct {
	mu sync.RWMutex

	// Dependencies
	manager *ClientManager

	// Server state
	configs     map[string]ScopedMcpServerConfig
	connections map[string]ServerConnection
	disabled    map[string]bool

	// Discovery caches
	toolCache     *lru.Cache[string, []DiscoveredTool]
	resourceCache *lru.Cache[string, []ServerResource]
	commandCache  *lru.Cache[string, []MCPCommand]

	// Aggregated discovery results
	tools     []DiscoveredTool
	resources []ServerResource
	commands  []MCPCommand

	// Reconnect timers — Source: useManageMCPConnections.ts:28 reconnectTimersRef
	reconnectTimers map[string]*time.Timer

	// remoteWG tracks the detached remote batch from the latest ConnectAll —
	// a determinism seam for tests only; boot deliberately never waits on it.
	remoteWG sync.WaitGroup

	// Shutdown
	closeOnce sync.Once
	closed    bool
	ctx       context.Context
	cancel    context.CancelFunc

	// Callbacks
	callbacks ChangeCallbacks

	// Config hot-reload
	configWatcher *ConfigWatcher
	reloadMu      sync.Mutex // guards handleConfigReload from concurrent execution
	configDir     string     // cwd for re-reading configs

	// inflight counts in-flight tool calls per server so a reconcile can wait
	// for them before killing processes.
	inflight sync.Map // serverName → *atomic.Int64
}

// NewRegistry creates a new MCP server registry.
func NewRegistry(manager *ClientManager, callbacks ChangeCallbacks) *Registry {
	ctx, cancel := context.WithCancel(context.Background())
	r := &Registry{
		manager:         manager,
		configs:         make(map[string]ScopedMcpServerConfig),
		connections:     make(map[string]ServerConnection),
		disabled:        make(map[string]bool),
		toolCache:       mustLRU[string, []DiscoveredTool](fetchCacheCapacity),
		resourceCache:   mustLRU[string, []ServerResource](fetchCacheCapacity),
		commandCache:    mustLRU[string, []MCPCommand](fetchCacheCapacity),
		reconnectTimers: make(map[string]*time.Timer),
		ctx:             ctx,
		cancel:          cancel,
		callbacks:       callbacks,
	}

	// Wire up notification callbacks from ClientManager.
	// Source: useManageMCPConnections.ts:618-751 — list_changed handlers
	if manager != nil {
		manager.SetOnResourceChanged(r.handleResourceNotification)
		manager.SetOnToolChanged(r.handleToolNotification)
		manager.SetOnCommandChanged(r.handleCommandNotification)
	}

	return r
}

// ---------------------------------------------------------------------------
// ConnectAll — Source: useManageMCPConnections.ts:858-1024 + client.ts:2226-2403
// ---------------------------------------------------------------------------

// ConnectAll connects to all configured servers that are not disabled.
// Source: useManageMCPConnections.ts:858-1024 — effect connects to all servers
// Source: client.ts:2388-2402 — processBatched with local/remote concurrency limits
//
// Returns a map of server name → connection result for each server.
func (r *Registry) ConnectAll(ctx context.Context, configs map[string]ScopedMcpServerConfig) map[string]ServerConnection {
	r.mu.Lock()
	// Update configs
	maps.Copy(r.configs, configs)
	// Remove stale configs
	for name := range r.configs {
		if _, ok := configs[name]; !ok {
			delete(r.configs, name)
			delete(r.connections, name)
		}
	}
	r.mu.Unlock()

	results := make(map[string]ServerConnection, len(configs))

	// serverEntry holds a name+config pair for batch classification.
	type serverEntry struct {
		name string
		cfg  ScopedMcpServerConfig
	}

	// Classify into local/remote groups; handle disabled inline.
	var local, remote []serverEntry
	for name, cfg := range configs {
		r.mu.RLock()
		disabled := r.disabled[name]
		r.mu.RUnlock()

		if disabled {
			results[name] = &DisabledServer{Name: name, Config: cfg}
			r.mu.Lock()
			r.connections[name] = results[name]
			r.mu.Unlock()
			continue
		}

		if IsLocalServer(cfg) {
			local = append(local, serverEntry{name, cfg})
		} else {
			remote = append(remote, serverEntry{name, cfg})
		}
	}

	// processGroup connects a batch of servers with sliding-window concurrency
	// and reports which results were adopted — discovery must run only for
	// those (a rejected ConnectedServer is closing; its tools would come back
	// as ghosts).
	// Source: client.ts:2212-2224 — processBatched (pMap-style concurrency)
	processGroup := func(ctx context.Context, entries []serverEntry, batchSize int) (map[string]ServerConnection, map[string]bool) {
		out := make(map[string]ServerConnection, len(entries))
		adopted := make(map[string]bool, len(entries))
		var mu sync.Mutex
		sem := make(chan struct{}, batchSize)
		var wg sync.WaitGroup
		for _, e := range entries {
			sem <- struct{}{} // acquire slot
			wg.Go(func() {
				defer func() { <-sem }() // release slot

				conn, err := connectBounded(ctx, r.manager, e.name, e.cfg)

				var result ServerConnection
				if err != nil {
					result = &FailedServer{Name: e.name, Config: e.cfg, Error: err.Error()}
				} else {
					result = conn
				}

				ok := r.adoptIfCurrent(e.name, e.cfg, result)
				mu.Lock()
				out[e.name] = result
				adopted[e.name] = ok
				mu.Unlock()
			})
		}
		wg.Wait()
		return out, adopted
	}
	// discover batch-fetches tools/resources/commands for a connected batch.
	// The aggregate is rebuilt from the caches (the idiom every other
	// discovery path uses): a reload racing the detached batch would
	// duplicate a server's entries under a plain append.
	discover := func(ctx context.Context, conns map[string]ServerConnection, adopted map[string]bool) {
		var connected []*ConnectedServer
		for name, conn := range conns {
			cs, ok := conn.(*ConnectedServer)
			if !ok || !adopted[name] {
				continue
			}
			connected = append(connected, cs)
		}
		if len(connected) == 0 {
			return
		}
		BatchDiscovery(ctx, connected, r.toolCache, r.resourceCache, r.commandCache)
		r.mu.Lock()
		r.rebuildAggregatesLocked()
		r.mu.Unlock()
	}

	// Remote servers are ENVIRONMENT, not initialization: boot must not wait
	// on an endpoint that may be slow or down (2026-12-06: a wedged remote
	// bridge hung every upgrade child until the parent's tableflip timeout —
	// "restart failed"). The batch connects detached under the connection
	// timeout — the knob the SDK's HTTP handshake ignores on its own (see
	// connectBounded). Tools reach the model through the per-turn tool
	// refresh when they land. A server that misses the deadline stays
	// configured but unconnected: it has no tools to call, so nothing short
	// of a config reload retries it — deliberate (no new retry machinery).
	// Launched before the local batch so the two still overlap like they
	// always did — only the waiting is gone.
	if len(remote) > 0 {
		names := make([]string, 0, len(remote))
		for _, e := range remote {
			names = append(names, e.name)
		}
		slog.Info("mcp: remote connects run in the background", "servers", names)
		r.remoteWG.Go(func() {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), getConnectionTimeout())
			defer cancel()
			remoteResults, remoteAdopted := processGroup(rctx, remote, GetRemoteBatchSize())
			// Discovery gets its own budget: a connect that barely beat the
			// deadline must not leave BatchDiscovery starved.
			dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), getConnectionTimeout())
			defer dcancel()
			discover(dctx, remoteResults, remoteAdopted)
			for _, e := range remote {
				switch conn := remoteResults[e.name].(type) {
				case nil:
				case *ConnectedServer:
					slog.Info("mcp: remote server connected", "server", e.name)
				default:
					slog.Warn("mcp: failed to connect (background)", "server", e.name, "result", conn)
				}
			}
		})
	}

	// Local servers (stdio) are plugin INITIALIZATION — spawning the process
	// is deterministic and fast, so boot waits for the batch.
	localResults, localAdopted := processGroup(ctx, local, GetLocalBatchSize())
	discover(ctx, localResults, localAdopted)
	maps.Copy(results, localResults)

	return results
}

// ---------------------------------------------------------------------------
// Reconnect — Source: useManageMCPConnections.ts:1046-1070 + client.ts:2137-2214
// ---------------------------------------------------------------------------

// connectBounded runs ConnectToServer under a hard ctx bound. The streamable
// HTTP handshake in the SDK issues its POST on an internal context, so the
// connection timeout never reaches the wire on its own (2026-12-06: a wedged
// endpoint held Connect forever and, through it, every upgrade child's
// boot). On ctx expiry the attempt is abandoned: the single-flight cache
// entry is evicted so the next attempt starts fresh instead of parking on
// the abandoned one, and should the abandoned attempt still succeed later
// its session is closed — nobody is left to receive it.
func connectBounded(ctx context.Context, cm *ClientManager, name string, cfg ScopedMcpServerConfig) (ServerConnection, error) {
	type outcome struct {
		conn ServerConnection
		err  error
	}
	ch := make(chan outcome) // unbuffered: a late success has no reader to land in
	abandon := make(chan struct{})
	go func() {
		conn, err := cm.ConnectToServer(context.WithoutCancel(ctx), name, cfg)
		select {
		case ch <- outcome{conn: conn, err: err}:
		case <-abandon:
			if cs, ok := conn.(*ConnectedServer); ok {
				go func() { _ = cs.Close() }()
			}
		}
	}()
	select {
	case o := <-ch:
		return o.conn, o.err
	case <-ctx.Done():
		close(abandon)
		cm.mu.Lock()
		delete(cm.cache, GetServerCacheKey(name, cfg))
		cm.mu.Unlock()
		return nil, fmt.Errorf("mcp: connect to %q exceeded its deadline: %w", name, ctx.Err())
	}
}

// adoptIfCurrent adopts a connect result only while the server's config is
// still the one the attempt was launched for. A detached batch can finish
// hours after it started: a manual reload that changed the server must not
// be undone by the stale result, and a removed server must not be
// resurrected — both reject and close, like adoptConnection's closed branch.
// Check and store share one write-lock section: a reload publishes configs
// under the same lock, so a result can only land entirely before or after.
func (r *Registry) adoptIfCurrent(name string, cfg ScopedMcpServerConfig, conn ServerConnection) bool {
	r.mu.Lock()
	current, configured := r.configs[name]
	if r.closed || !configured || !AreMcpConfigsEqual(current, cfg) {
		r.mu.Unlock()
		if cs, ok := conn.(*ConnectedServer); ok {
			go func() { _ = cs.Close() }()
		}
		return false
	}
	r.connections[name] = conn
	r.mu.Unlock()
	return true
}

// Reconnect reconnects a specific server by name with exponential backoff.
// Source: useManageMCPConnections.ts:1046-1070 — reconnectMcpServer
//
// Clears the connection cache, reconnects, and re-fetches tools/resources/commands.
func (r *Registry) Reconnect(ctx context.Context, serverName string) (ServerConnection, error) {
	r.mu.RLock()
	cfg, ok := r.configs[serverName]
	closed := r.closed
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("mcp: server %q not found in registry", serverName)
	}
	// Gate before dialing: an ungated dial on a closed registry spawns a
	// transport whose subprocess/session adoptConnection then discards.
	if closed {
		return nil, fmt.Errorf("mcp: registry is closed, reconnect %q skipped", serverName)
	}

	// Source: client.ts:2145-2151 — clearServerCache
	r.manager.InvalidateCache(serverName, cfg)

	// Reconnect
	conn, err := r.manager.ConnectToServer(ctx, serverName, cfg)
	if err != nil {
		// Discovery caches stay populated on failure: the last-known tool
		// list keeps the server's tools listed (config-driven table), so the
		// next call retries the not-found → Reconnect path instead of losing
		// the tool entirely.
		// timer.Stop blocks scheduled reconnects, not one already dialing —
		// the write-back must check closed like adoptConnection does.
		r.mu.Lock()
		if !r.closed {
			r.connections[serverName] = &FailedServer{Name: serverName, Config: cfg, Error: err.Error()}
		}
		r.mu.Unlock()
		return nil, fmt.Errorf("mcp: reconnect %q failed: %w", serverName, err)
	}

	if !r.adoptConnection(serverName, conn, nil) {
		// Close landed mid-flight: adoptConnection closed the fresh connection;
		// discovery/aggregates/callbacks must not run against a closed session.
		return nil, fmt.Errorf("mcp: registry is closed, reconnect %q discarded", serverName)
	}

	// Re-fetch discovery data
	if cs, ok := conn.(*ConnectedServer); ok {
		// Fresh discovery for the new session, swapped in atomically: the
		// force-fetches leave the caches alone while the I/O runs, then one
		// lock section adds the three results and rebuilds, so a concurrent
		// rebuild can no longer observe the server half-removed (the
		// Remove→I/O→Add window that dropped tools under load). A failed
		// fetch keeps that cache's previous entry: the last-known list stays
		// listed, and the not-found call retries this path instead of losing
		// the entries entirely. Skipped fetches (the new session lacks the
		// capability) swap the empty result in: the fresh session's state
		// replaces the old one wholesale.
		tools, _, toolsErr := fetchToolsForServerForce(ctx, cs)
		resources, _, resourcesErr := fetchResourcesForServerForce(ctx, cs)
		commands, _, commandsErr := fetchCommandsForServerForce(ctx, cs)

		r.mu.Lock()
		if toolsErr == nil {
			r.toolCache.Add(serverName, tools)
		}
		if resourcesErr == nil {
			r.resourceCache.Add(serverName, resources)
		}
		if commandsErr == nil {
			r.commandCache.Add(serverName, commands)
		}
		r.rebuildAggregatesLocked()
		r.mu.Unlock()

		// Notify callbacks
		cbs := r.snapshotCallbacks()
		if cbs.OnToolsChanged != nil {
			cbs.OnToolsChanged(serverName, tools)
		}
		if cbs.OnResourcesChanged != nil {
			cbs.OnResourcesChanged(serverName, resources)
		}
		if cbs.OnCommandsChanged != nil {
			cbs.OnCommandsChanged(serverName, commands)
		}
	}

	return conn, nil
}

// ---------------------------------------------------------------------------
// Disconnect — Source: useManageMCPConnections.ts:810 + client.ts:1648-1673
// ---------------------------------------------------------------------------

// Disconnect closes the connection to a specific server.
// Source: client.ts:1648-1673 — clearServerCache
func (r *Registry) Disconnect(serverName string) error {
	r.mu.Lock()
	conn, ok := r.connections[serverName]
	if !ok {
		r.mu.Unlock()
		return nil
	}

	// Cancel any pending reconnect timer
	if timer, ok := r.reconnectTimers[serverName]; ok {
		timer.Stop()
		delete(r.reconnectTimers, serverName)
	}

	// Remove from connections
	delete(r.connections, serverName)
	r.toolCache.Remove(serverName)
	r.resourceCache.Remove(serverName)
	r.commandCache.Remove(serverName)
	r.rebuildAggregatesLocked()
	r.mu.Unlock()

	// Close the connection outside the lock
	if cs, ok := conn.(*ConnectedServer); ok {
		r.manager.InvalidateCache(serverName, cs.Config)
		return cs.Close()
	}

	return nil
}

// ---------------------------------------------------------------------------
// ToggleServer — Source: useManageMCPConnections.ts:1074-1107
// ---------------------------------------------------------------------------

// ToggleServer enables or disables a server.
// Source: useManageMCPConnections.ts:1074-1107 — toggleMcpServer
//
// When disabling, disconnects the server. When enabling, reconnects it.
func (r *Registry) ToggleServer(ctx context.Context, serverName string) error {
	r.mu.Lock()
	_, disabled := r.disabled[serverName]
	_, hasConfig := r.configs[serverName]
	r.mu.Unlock()

	if !hasConfig {
		return fmt.Errorf("mcp: server %q not found in registry", serverName)
	}

	if disabled {
		// Currently disabled → enable
		r.mu.Lock()
		delete(r.disabled, serverName)
		r.mu.Unlock()
		// Reconnect
		_, err := r.Reconnect(ctx, serverName)
		return err
	}

	// Currently enabled → disable
	r.mu.Lock()
	r.disabled[serverName] = true
	r.mu.Unlock()
	return r.Disconnect(serverName)
}

// ---------------------------------------------------------------------------
// GetTools / GetCommands / GetResources
// ---------------------------------------------------------------------------

// GetTools returns all discovered tools across all servers.
func (r *Registry) GetTools() []DiscoveredTool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]DiscoveredTool(nil), r.tools...)
}

// SetToolsForTest injects discovered tools into the registry for testing.
// This simulates the state after a successful ConnectAll + discovery without
// requiring a real MCP server connection.
func (r *Registry) SetToolsForTest(tools []DiscoveredTool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools = append([]DiscoveredTool(nil), tools...)
}

// SetConnectionForTest injects a ServerConnection into the registry for testing.
func (r *Registry) SetConnectionForTest(name string, conn ServerConnection) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.connections == nil {
		r.connections = make(map[string]ServerConnection)
	}
	r.connections[name] = conn
}

// PutResourceCacheForTest pre-populates the resource cache for testing from external packages.
func (r *Registry) PutResourceCacheForTest(serverName string, resources []ServerResource) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resourceCache.Add(serverName, resources)
	r.resources = append(r.resources, resources...)
}

// GetCommands returns all discovered commands across all servers.
func (r *Registry) GetCommands() []MCPCommand {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]MCPCommand(nil), r.commands...)
}

// GetResources returns all discovered resources across all servers.
func (r *Registry) GetResources() []ServerResource {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]ServerResource(nil), r.resources...)
}

// ---------------------------------------------------------------------------
// LoadAndConnectMCP — startup wireup (called from main.go)
// ---------------------------------------------------------------------------

// LoadAndConnectMCP loads MCP server configs from .mcp.json in the given directory,
// creates a Registry, and connects to all configured servers.
//
// Returns nil registry if no servers are configured (no .mcp.json or empty servers).
// This is the primary entry point for wiring MCP into the engine at startup.
func LoadAndConnectMCP(ctx context.Context, cwd string, provider TransportProvider, pluginServers map[string]ScopedMcpServerConfig) (*Registry, error) {
	configs, configErrs := GetProjectMcpConfigsFromCwd(cwd)
	for _, e := range configErrs {
		// Discarding these is what made bad configs fail silently as
		// "0 servers discovered" instead of a diagnosable validation error.
		slog.Warn("mcp: skipping invalid server config", "path", e.Path, "error", e.Message)
	}

	// Merge plugin servers into configs
	maps.Copy(configs, pluginServers)

	if len(configs) == 0 {
		return nil, nil
	}

	mgr := NewClientManager(provider, true, "")
	mgr.SetWorkDir(cwd)
	registry := NewRegistry(mgr, ChangeCallbacks{})
	registry.configDir = cwd

	results := registry.ConnectAll(ctx, configs)

	// Log connection results
	connected := 0
	failed := 0
	for name, conn := range results {
		switch conn.(type) {
		case *ConnectedServer:
			connected++
			slog.Info("mcp: connected", "server", name)
		default:
			failed++
			slog.Warn("mcp: failed to connect", "server", name, "result", conn)
		}
	}
	slog.Info("mcp: startup complete", "connected", connected, "failed", failed,
		"background", len(configs)-len(results), "total", len(configs))

	// Start config watcher for hot-reload (TS: plugin config effect re-run).
	// Safe to call even if configDir is empty; it handles that gracefully.
	registry.StartConfigWatch()

	return registry, nil
}

// GetConnection returns the connection state for a server.
func (r *Registry) GetConnection(serverName string) (ServerConnection, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	conn, ok := r.connections[serverName]
	return conn, ok
}

// HasResourceSupport returns true if any connected server supports resources.
// Used by engine to conditionally register resource tools.
// Source: client.ts:2169 — supportsResources = !!client.capabilities?.resources
func (r *Registry) HasResourceSupport() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, conn := range r.connections {
		if cs, ok := conn.(*ConnectedServer); ok {
			if cs.Capabilities != nil && cs.Capabilities.Resources != nil {
				return true
			}
		}
	}
	return false
}

// PendingServerNames returns the names of servers that are still connecting.
// Used by ToolSearch to inform the model about pending MCP servers.
// Source: ToolSearchTool.ts:335-339 — getPendingServerNames()
func (r *Registry) PendingServerNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var names []string
	for name, conn := range r.connections {
		if conn.ConnType() == "pending" {
			names = append(names, name)
		}
	}
	return names
}

// GetConfigs returns all registered server configs.
func (r *Registry) GetConfigs() map[string]ScopedMcpServerConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make(map[string]ScopedMcpServerConfig, len(r.configs))
	maps.Copy(result, r.configs)
	return result
}

// ---------------------------------------------------------------------------
// Close — two-phase shutdown
// Source: client.ts:1404-1581 — per-server cleanup with process teardown
//
// Phase 1: Notify all servers to close gracefully in parallel, each wait
// individually bounded by perServerCloseBound.
// Phase 2: Await every bounded waiter — no registry-level grace clock, like
// omp's manager: each transport's close is self-bounded, the manager just
// awaits them.
//
// Uses sync.Once to ensure Close is idempotent.
// ---------------------------------------------------------------------------

// perServerCloseBound caps the registry's wait on a single server's Close().
// session.Close can hang indefinitely (jsonrpc2 waits for in-flight requests
// with no internal timeout of its own), so without this bound one hung server
// stalls the entire registry shutdown. Abandoning the wait does not cancel the
// background kill chain — the abandoned Close() keeps running in its own
// goroutine, and the transport's omp five-step close still tears it down.
const perServerCloseBound = 1 * time.Second

// Agent-specific MCP server connections
// Source: runAgent.ts:95-218 — initializeAgentMcpServers

// agentServerConnectTimeout is the per-server connection timeout for agent MCP servers.
const agentServerConnectTimeout = 30 * time.Second

// AgentServerHandle holds agent-specific MCP connections and their cleanup.
// Created by ConnectAgentServers; caller must defer handle.Cleanup().
type AgentServerHandle struct {
	tools   map[string]DiscoveredTool
	cleanup func() error
	cleaned bool // idempotent guard
	mu      sync.Mutex
}

// Tools returns the discovered tools from agent-specific MCP servers.
func (h *AgentServerHandle) Tools() map[string]DiscoveredTool {
	return h.tools
}

// Cleanup closes connections created by ConnectAgentServers.
// Safe to call multiple times (idempotent).
// MUST be called in defer() on ALL exit paths (success, error, cancellation, panic).
func (h *AgentServerHandle) Cleanup() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cleaned {
		return nil
	}
	h.cleaned = true
	if h.cleanup != nil {
		return h.cleanup()
	}
	return nil
}

// ConnectAgentServers connects MCP servers for a specific agent.
//
// rawSpecs are parsed from AgentDefinition.McpServersRaw ([]json.RawMessage).
// Each entry is either a JSON string (ref to existing global server)
// or a JSON object (inline server config to connect fresh).
//
// String refs reuse existing global clients (no cleanup needed).
// Inline defs create new connections that must be cleaned up via handle.Cleanup().
//
// No error return: initializeAgentMcpServers (runAgent.ts) never throws — a
// server that fails to connect is logged and skipped, and the agent runs on
// whatever connected. Failures surface as a missing tool set, not an error.
//
// Source: runAgent.ts:95-218 — initializeAgentMcpServers
func (r *Registry) ConnectAgentServers(ctx context.Context, agentID string, rawSpecs []json.RawMessage) *AgentServerHandle {
	if len(rawSpecs) == 0 {
		return nil
	}

	handle := &AgentServerHandle{
		tools: make(map[string]DiscoveredTool),
	}

	// Phase 1: Separate string refs from inline specs (pure JSON parsing, no lock).
	type inlineSpec struct {
		cfg  McpServerConfig
		name string
	}
	var stringRefs []string
	var inlineSpecs []inlineSpec

	for _, raw := range rawSpecs {
		var ref string
		if json.Unmarshal(raw, &ref) == nil && ref != "" {
			stringRefs = append(stringRefs, ref)
			continue
		}
		cfg, err := UnmarshalServerConfig(raw)
		if err != nil {
			slog.Warn("agent MCP server config parse failed", "agent", agentID, "error", err)
			continue
		}
		inlineSpecs = append(inlineSpecs, inlineSpec{
			cfg:  cfg,
			name: fmt.Sprintf("agent-%s-%d", agentID, len(inlineSpecs)),
		})
	}

	// Phase 2: Resolve string refs under a single RLock (fixes TOCTOU).
	// Build server→tools index in one pass (O(n+m) instead of O(n×m)).
	if len(stringRefs) > 0 {
		refSet := make(map[string]bool, len(stringRefs))
		for _, ref := range stringRefs {
			refSet[ref] = true
		}

		r.mu.RLock()
		// Validate all refs exist and are connected
		validRefs := make(map[string]bool)
		for ref := range refSet {
			conn, ok := r.connections[ref]
			if !ok {
				r.mu.RUnlock()
				slog.Warn("agent MCP server ref not found", "server", ref, "agent", agentID)
				r.mu.RLock()
				continue
			}
			if _, ok := conn.(*ConnectedServer); !ok {
				r.mu.RUnlock()
				slog.Warn("agent MCP server ref not connected", "server", ref, "agent", agentID)
				r.mu.RLock()
				continue
			}
			validRefs[ref] = true
		}
		// Build server→tools index once, copy tools for valid refs
		for _, dt := range r.tools {
			if validRefs[dt.ServerName] {
				handle.tools[dt.Name] = dt
			}
		}
		r.mu.RUnlock()

		if len(validRefs) > 0 {
			slog.Info("agent MCP string refs resolved", "agent", agentID, "refs", len(validRefs))
		}
	}

	// Phase 3: Connect inline specs in parallel.
	if len(inlineSpecs) > 0 {
		type connResult struct {
			serverName string
			conn       ServerConnection
			scopedCfg  ScopedMcpServerConfig
			tools      []DiscoveredTool
			err        error
		}
		results := make([]connResult, len(inlineSpecs))
		var wg sync.WaitGroup
		for i, spec := range inlineSpecs {
			wg.Go(func() {
				scopedCfg := ScopedMcpServerConfig{
					Config: spec.cfg,
					Scope:  ScopeDynamic,
				}
				connectCtx, cancel := context.WithTimeout(ctx, agentServerConnectTimeout)
				conn, err := r.manager.ConnectToServer(connectCtx, spec.name, scopedCfg)
				cancel()
				if err != nil {
					results[i] = connResult{serverName: spec.name, err: err}
					return
				}
				if _, failed := conn.(*FailedServer); failed {
					results[i] = connResult{serverName: spec.name, err: fmt.Errorf("connection failed for %s", spec.name)}
					return
				}
				var tools []DiscoveredTool
				if cs, ok := conn.(*ConnectedServer); ok {
					discoveries := BatchDiscovery(ctx, []*ConnectedServer{cs}, r.toolCache, r.resourceCache, r.commandCache)
					for _, d := range discoveries {
						tools = append(tools, d.Tools...)
					}
				}
				results[i] = connResult{
					serverName: spec.name,
					conn:       conn,
					scopedCfg:  scopedCfg,
					tools:      tools,
				}
			})
		}
		wg.Wait()

		// Collect results sequentially
		var newConnNames []string
		for _, res := range results {
			if res.err != nil {
				slog.Warn("agent MCP server connect failed", "server", res.serverName, "agent", agentID, "error", res.err)
				continue
			}
			if !r.adoptConnection(res.serverName, res.conn, &res.scopedCfg) {
				continue // closed registry: already closed by adoptConnection
			}
			newConnNames = append(newConnNames, res.serverName)
			for _, dt := range res.tools {
				handle.tools[dt.Name] = dt
			}
		}

		if len(newConnNames) > 0 {
			slog.Info("agent MCP inline servers connected", "agent", agentID, "count", len(newConnNames))
			namesCopy := make([]string, len(newConnNames))
			copy(namesCopy, newConnNames)
			handle.cleanup = func() error {
				var firstErr error
				for _, name := range namesCopy {
					if err := r.Disconnect(name); err != nil && firstErr == nil {
						firstErr = err
					}
				}
				return firstErr
			}
		}
	}

	if len(handle.tools) == 0 && handle.cleanup == nil {
		return nil
	}

	return handle
}

// Close performs a two-phase shutdown of all MCP server connections.
//
// Phase 1: Sends close signals to all connected servers in parallel, each
// wait capped by perServerCloseBound.
// Phase 2: Awaits the bounded waiters — no registry-level grace clock; the
// transports' own closes are self-bounded (omp manager semantics).
// Safe to call multiple times (sync.Once).
func (r *Registry) Close() error {
	var err error
	r.closeOnce.Do(func() {
		err = r.closeInner()
	})
	return err
}

func (r *Registry) closeInner() error {
	// Cancel the registry context to stop reconnection attempts
	r.cancel()

	// Stop config watcher if running
	if r.configWatcher != nil {
		r.configWatcher.Stop()
	}

	r.mu.Lock()
	// Cancel all reconnect timers
	for name, timer := range r.reconnectTimers {
		timer.Stop()
		delete(r.reconnectTimers, name)
	}

	// Collect connected servers
	var connected []*ConnectedServer
	for name, conn := range r.connections {
		if cs, ok := conn.(*ConnectedServer); ok {
			connected = append(connected, cs)
		}
		delete(r.connections, name)
	}
	r.closed = true
	r.mu.Unlock()

	if len(connected) == 0 {
		return nil
	}

	// Phase 1: Notify all servers to close gracefully in parallel
	// Source: client.ts:1404-1426 — cleanup function with process teardown
	done := make(chan struct{}, len(connected))
	for _, cs := range connected {
		go func(s *ConnectedServer) {
			closeCh := make(chan error, 1)
			go func() { closeCh <- s.Close() }()
			select {
			case <-closeCh:
			case <-time.After(perServerCloseBound):
				// Hung session.Close: abandon THIS wait only. The Close() in
				// the inner goroutine keeps running its kill chain.
			}
			done <- struct{}{}
		}(cs)
	}

	// Phase 2: Await every bounded per-server waiter. No registry-level grace
	// clock — like omp's manager: each transport's close is self-bounded, the
	// manager just awaits them.
	remaining := len(connected)
	for remaining > 0 {
		<-done
		remaining--
	}

	return nil
}

// ---------------------------------------------------------------------------
// Auto-reconnect — Source: useManageMCPConnections.ts:28, 834-842
//
// ScheduleReconnect sets up an automatic reconnection attempt with exponential
// backoff. Called when a remote server's connection drops unexpectedly.
// ---------------------------------------------------------------------------

// ScheduleReconnect schedules an automatic reconnection attempt with exponential backoff.
// Source: useManageMCPConnections.ts:834-842 — reconnect with backoff
//
// Only reconnects remote servers (SSE/HTTP/WS). Stdio servers are not auto-reconnected.
// The attempt counter resets on successful connection.
func (r *Registry) ScheduleReconnect(serverName string, attempt int) {
	r.mu.RLock()
	cfg, ok := r.configs[serverName]
	if !ok || r.closed {
		r.mu.RUnlock()
		return
	}
	// Only auto-reconnect remote servers
	if IsLocalServer(cfg) {
		r.mu.RUnlock()
		return
	}
	r.mu.RUnlock()

	if attempt >= MaxReconnectAttempts {
		return
	}

	// Exponential backoff with jitter
	// Source: useManageMCPConnections.ts:834 — Math.min(INITIAL * 2^attempt, MAX)
	backoff := min(reconnectMinBackoff*time.Duration(1<<uint(attempt)), time.Duration(MaxBackoffMs)*time.Millisecond)
	// Add jitter (±50%)
	jitter := time.Duration(rand.Int63n(int64(backoff) / 2))
	backoff = backoff/2 + jitter

	r.mu.Lock()
	// Cancel existing timer
	if timer, ok := r.reconnectTimers[serverName]; ok {
		timer.Stop()
	}
	r.reconnectTimers[serverName] = time.AfterFunc(backoff, func() {
		r.mu.Lock()
		delete(r.reconnectTimers, serverName)
		r.mu.Unlock()

		ctx, cancel := context.WithTimeout(r.ctx, getConnectionTimeout())
		defer cancel()

		conn, err := r.Reconnect(ctx, serverName)
		if err != nil {
			// Schedule next attempt
			r.ScheduleReconnect(serverName, attempt+1)
			return
		}

		// Notify status change
		if cb := r.snapshotCallbacks().OnServerStatusChanged; cb != nil {
			cb(serverName, conn)
		}
	})
	r.mu.Unlock()
}

// ---------------------------------------------------------------------------
// rebuildAggregatesLocked — rebuild aggregated tool/command/resource lists
// Must be called with r.mu held for writing.
// ---------------------------------------------------------------------------

func (r *Registry) rebuildAggregatesLocked() {
	// Fresh slices prevent accidental accumulation across rebuilds.
	r.tools = make([]DiscoveredTool, 0, cap(r.tools))
	r.resources = make([]ServerResource, 0, cap(r.resources))
	r.commands = make([]MCPCommand, 0, cap(r.commands))

	// Config-driven listing: the aggregate is built from discovery caches, not
	// live connections. An evicted (dead) or failed server keeps its
	// last-known tools listed, so the engine tool table — rebuilt from
	// GetTools() per call — never loses the recovery entry point (the call
	// itself: not-found/dead → Reconnect). Truly removed servers lose their
	// caches in Disconnect and drop out here.
	names := make(map[string]struct{}, len(r.connections))
	for _, n := range r.toolCache.Keys() {
		names[n] = struct{}{}
	}
	for _, n := range r.resourceCache.Keys() {
		names[n] = struct{}{}
	}
	for _, n := range r.commandCache.Keys() {
		names[n] = struct{}{}
	}
	for name := range names {
		if tools, ok := r.toolCache.Get(name); ok {
			r.tools = append(r.tools, tools...)
		}
		if resources, ok := r.resourceCache.Get(name); ok {
			r.resources = append(r.resources, resources...)
		}
		if commands, ok := r.commandCache.Get(name); ok {
			r.commands = append(r.commands, commands...)
		}
	}
}

// ---------------------------------------------------------------------------
// Notification handlers — list_changed from MCP servers
// Source: useManageMCPConnections.ts:618-751
// ---------------------------------------------------------------------------

// handleResourceNotification handles notifications/resources/list_changed.
func (r *Registry) handleResourceNotification(serverName string) {
	r.mu.RLock()
	conn, ok := r.connections[serverName]
	r.mu.RUnlock()
	if !ok {
		return
	}
	cs, ok := conn.(*ConnectedServer)
	if !ok {
		return
	}
	resources, err := r.OnResourcesChanged(r.ctx, cs)
	if err != nil {
		return
	}
	if cb := r.snapshotCallbacks().OnResourcesChanged; cb != nil {
		cb(serverName, resources)
	}
}

// handleToolNotification handles notifications/tools/list_changed.
func (r *Registry) handleToolNotification(serverName string) {
	r.mu.RLock()
	conn, ok := r.connections[serverName]
	r.mu.RUnlock()
	if !ok {
		return
	}
	cs, ok := conn.(*ConnectedServer)
	if !ok {
		return
	}
	tools, err := r.OnToolsChanged(r.ctx, cs)
	if err != nil {
		return
	}
	if cb := r.snapshotCallbacks().OnToolsChanged; cb != nil {
		cb(serverName, tools)
	}
}

// handleCommandNotification handles notifications/prompts/list_changed.
func (r *Registry) handleCommandNotification(serverName string) {
	r.mu.RLock()
	conn, ok := r.connections[serverName]
	r.mu.RUnlock()
	if !ok {
		return
	}
	cs, ok := conn.(*ConnectedServer)
	if !ok {
		return
	}
	commands, err := r.OnCommandsChanged(r.ctx, cs)
	if err != nil {
		return
	}
	if cb := r.snapshotCallbacks().OnCommandsChanged; cb != nil {
		cb(serverName, commands)
	}
}

// ---------------------------------------------------------------------------
// Config hot-reload — Source: chokidar watch + React effect
// ---------------------------------------------------------------------------

// StartConfigWatch starts watching .mcp.json for changes and auto-reloads.
// Must be called after LoadAndConnectMCP. The watcher runs in a background goroutine.
// Source: TS chokidar + /reload-plugins + React effect re-run.
func (r *Registry) StartConfigWatch() {
	if r.configDir == "" {
		return
	}

	configPath := r.configDir + "/.mcp.json"

	// Don't start watcher if there's no config file to watch.
	// Watching the directory unconditionally would trigger reloads on
	// every file change (go build, test outputs, etc.), which is wasteful
	// and dangerous — it could disconnect plugin servers.
	if _, err := os.Stat(configPath); err != nil {
		return
	}

	watcher := NewConfigWatcher(func() {
		r.handleConfigReload()
	})
	watcher.AddPath(configPath)

	r.configWatcher = watcher
	go watcher.Start()
	slog.Info("mcp: config hot-reload enabled", "dir", r.configDir)
}

// handleConfigReload re-reads configs and reconciles server connections.
// Source: TS React effect re-run + /reload-plugins.
//
// Uses reloadMu to prevent concurrent reloads. If a reload is already in
// progress, the next one is skipped (the debounce timer handles coalescing).
func (r *Registry) handleConfigReload() {
	if !r.reloadMu.TryLock() {
		slog.Debug("mcp: config reload already in progress, skipping")
		return
	}
	defer r.reloadMu.Unlock()

	// Re-read configs from disk (project .mcp.json only — plugin servers are preserved below)
	configs, configErrs := GetProjectMcpConfigsFromCwd(r.configDir)
	if dropped := serverDroppingErrors(configErrs); len(dropped) > 0 {
		// A broken config must not reconcile connections down to zero; keep
		// serving the previous state until the config is fixed. Missing-env
		// errors keep their servers, so they don't bail.
		for _, e := range dropped {
			slog.Warn("mcp: reload skipped, invalid server config", "path", e.Path, "error", e.Message)
		}
		return
	}

	r.mu.Lock()
	oldConfigs := r.configs
	r.mu.Unlock()

	// Preserve plugin servers: GetProjectMcpConfigsFromCwd only returns project-level
	// configs. Plugin servers (identified by PluginSource) must be carried forward
	// from oldConfigs so they are not treated as "removed" on every reload.
	for name, oldCfg := range oldConfigs {
		if oldCfg.PluginSource != "" {
			if _, inNew := configs[name]; !inNew {
				configs[name] = oldCfg
			}
		}
	}

	// Diff: find added, removed, changed servers
	type diffEntry struct {
		name   string
		config ScopedMcpServerConfig
	}

	var added, changed []diffEntry
	var removed []string

	newSet := make(map[string]bool)
	for name, cfg := range configs {
		newSet[name] = true
		r.mu.RLock()
		oldCfg, existed := oldConfigs[name]
		r.mu.RUnlock()

		if !existed {
			added = append(added, diffEntry{name, cfg})
		} else if !AreMcpConfigsEqual(oldCfg, cfg) {
			changed = append(changed, diffEntry{name, cfg})
		}
	}

	for name := range oldConfigs {
		if !newSet[name] {
			removed = append(removed, name)
		}
	}

	if len(added) == 0 && len(removed) == 0 && len(changed) == 0 {
		return // no changes detected
	}

	slog.Info("mcp: config reload", "added", len(added), "removed", len(removed), "changed", len(changed))

	// Publish the new config set BEFORE touching connections (the diff above
	// worked from the oldConfigs snapshot): a detached boot batch can land a
	// stale result any moment, and adoptIfCurrent must already see the new
	// truth or a result inside this window leaks a replaced session or
	// resurrects a removed server.
	r.mu.Lock()
	r.configs = configs
	r.rebuildAggregatesLocked()
	r.mu.Unlock()

	// Disconnect removed servers (best-effort, errors logged by Disconnect)
	for _, name := range removed {
		_ = r.Disconnect(name)
		slog.Info("mcp: disconnected removed server", "server", name)
	}

	// Reconnect changed servers
	for _, entry := range changed {
		_ = r.Disconnect(entry.name)
		r.connectSingle(context.Background(), entry.name, entry.config)
		slog.Info("mcp: reconnected changed server", "server", entry.name)
	}

	// Connect added servers
	for _, entry := range added {
		r.connectSingle(context.Background(), entry.name, entry.config)
		slog.Info("mcp: connected new server", "server", entry.name)
	}

	// The connects above refetched discovery caches (and Disconnect cleared
	// them); fold the final state into the aggregates.
	r.mu.Lock()
	r.rebuildAggregatesLocked()
	r.mu.Unlock()

	// Notify callbacks
	if cb := r.snapshotCallbacks().OnToolsChanged; cb != nil {
		cb("", nil) // empty server name signals full refresh
	}
}

// connectSingle connects to a single server and updates registry state.
func (r *Registry) connectSingle(ctx context.Context, name string, cfg ScopedMcpServerConfig) {
	conn, err := r.manager.ConnectToServer(ctx, name, cfg)
	if err != nil {
		slog.Warn("mcp: config reload connect failed", "server", name, "error", err)
		return
	}

	if !r.adoptConnection(name, conn, &cfg) {
		return // closed registry: adoptConnection already closed the connection
	}

	// Discover tools/resources/commands for the new connection
	// These functions populate the caches internally.
	if cs, ok := conn.(*ConnectedServer); ok {
		_, _ = FetchToolsForServer(ctx, cs, r.toolCache)
		_, _ = FetchResourcesForServer(ctx, cs, r.resourceCache)
		_, _ = FetchCommandsForServer(ctx, cs, r.commandCache)
	}
}

// ---------------------------------------------------------------------------
// In-flight call tracking + manual Reconcile — used by the config reload
// ---------------------------------------------------------------------------

// EnterCall registers an in-flight tool call on serverName. The returned
// func decrements the counter; call it exactly once (defer).
//
// Counter entries are never deleted: deleting at zero would race a concurrent
// EnterCall that already loaded the same pointer, leaving DrainServer reading
// a fresh counter while the call runs. The leak is bounded by the number of
// distinct server names ever called.
func (r *Registry) EnterCall(serverName string) func() {
	vAny, _ := r.inflight.LoadOrStore(serverName, new(atomic.Int64))
	v := vAny.(*atomic.Int64)
	v.Add(1)
	return func() { v.Add(-1) }
}

func (r *Registry) inflightCount(serverName string) int64 {
	vAny, ok := r.inflight.Load(serverName)
	if !ok {
		return 0
	}
	return vAny.(*atomic.Int64).Load()
}

// drainPollInterval is the polling period of DrainServer. Polling keeps the
// waiter lock-free against calling goroutines, which only touch the atomic.
const drainPollInterval = 25 * time.Millisecond

// DrainServer waits until serverName has no in-flight calls or timeout
// elapses. Returns (idle, remaining). Polls at 25ms — cheap and lock-free
// against the calling goroutines.
//
// Postcondition: !idle ⇒ remaining > 0. A zero counter returns (true, 0) on the
// spot, so the timeout branch can only report a positive count (EnterCall's
// done-func is deferred exactly once at the single production call site, so the
// counter never goes negative). Callers gate on idle alone.
func (r *Registry) DrainServer(serverName string, timeout time.Duration) (bool, int64) {
	deadline := time.Now().Add(timeout)
	for {
		if n := r.inflightCount(serverName); n == 0 {
			return true, 0
		} else if !time.Now().Before(deadline) {
			return false, n
		}
		time.Sleep(drainPollInterval)
	}
}

// ReconcileResult reports the per-name outcome of a manual reconcile.
type ReconcileResult struct {
	Added, Removed, Changed, ReconnectFailed []string
	DrainedLate                              []string // servers whose drain timed out with calls still in flight
}

// Reconcile replaces the registry's config set with configs: drains and
// disconnects removed/changed servers (bounded by drainTimeout), then
// eagerly (re)connects added/changed servers. Entries with PluginSource
// set or an "agent-" name prefix are carried forward untouched (running
// sub-agent connections outlive the reload). TryLocks reloadMu — returns
// (nil, false) when the file watcher or another reload is mid-reconcile.
func (r *Registry) Reconcile(ctx context.Context, configs map[string]ScopedMcpServerConfig, drainTimeout time.Duration) (*ReconcileResult, bool) {
	if !r.reloadMu.TryLock() {
		slog.Debug("mcp: manual reconcile skipped, another reload in progress")
		return nil, false
	}
	defer r.reloadMu.Unlock()

	r.mu.RLock()
	oldConfigs := r.configs
	r.mu.RUnlock()

	// Preserve plugin servers and running sub-agent inline connections: the
	// manual reload manages the global config set; entries owned by a plugin
	// or by an in-flight agent run must outlive it (stricter than the file
	// watcher, which only preserves plugin entries).
	for name, oldCfg := range oldConfigs {
		if oldCfg.PluginSource != "" || strings.HasPrefix(name, "agent-") {
			if _, inNew := configs[name]; !inNew {
				configs[name] = oldCfg
			}
		}
	}

	// Diff: find added, removed, changed servers
	type diffEntry struct {
		name   string
		config ScopedMcpServerConfig
	}
	var added, changed []diffEntry
	var removed []string

	newSet := make(map[string]bool)
	for name, cfg := range configs {
		newSet[name] = true
		r.mu.RLock()
		oldCfg, existed := oldConfigs[name]
		r.mu.RUnlock()
		if !existed {
			added = append(added, diffEntry{name, cfg})
		} else if !AreMcpConfigsEqual(oldCfg, cfg) {
			changed = append(changed, diffEntry{name, cfg})
		}
	}
	for name := range oldConfigs {
		if !newSet[name] {
			removed = append(removed, name)
		}
	}

	res := &ReconcileResult{}
	for _, e := range added {
		res.Added = append(res.Added, e.name)
	}
	for _, e := range changed {
		res.Changed = append(res.Changed, e.name)
	}
	res.Removed = append([]string(nil), removed...)
	sort.Strings(res.Added)
	sort.Strings(res.Changed)
	sort.Strings(res.Removed)

	if len(added) == 0 && len(removed) == 0 && len(changed) == 0 {
		return res, true
	}

	slog.Info("mcp: manual reconcile", "added", len(added), "removed", len(removed), "changed", len(changed))

	// Publish the new config set BEFORE draining or touching connections
	// (the diff above worked from the oldConfigs snapshot): a detached boot
	// batch can land a stale result any moment, and adoptIfCurrent must
	// already see the new truth — see handleConfigReload.
	r.mu.Lock()
	r.configs = configs
	r.rebuildAggregatesLocked()
	r.mu.Unlock()

	// Drain, then disconnect removed and changed servers. Drain timeout does
	// not abort the disconnect (accepted TOCTOU: a call starting between the
	// idle return and Disconnect is killed; bounded to that one failed call).
	drainTargets := append(append([]string(nil), removed...), res.Changed...)
	sort.Strings(drainTargets)
	for _, name := range drainTargets {
		if idle, remaining := r.DrainServer(name, drainTimeout); !idle {
			res.DrainedLate = append(res.DrainedLate, name)
			slog.Warn("mcp: reconcile drain timed out, disconnecting anyway", "server", name, "in_flight", remaining)
		}
		_ = r.Disconnect(name)
	}

	// Reconnect changed servers, connect added ones. connectSingle stores a
	// FailedServer on connect failure — MCPTool.Call's GetConnection→Reconnect
	// fallback is the lazy respawn on next use.
	for _, group := range [][]diffEntry{changed, added} {
		for _, entry := range group {
			r.connectSingle(ctx, entry.name, entry.config)
			if conn, ok := r.GetConnection(entry.name); ok && conn.ConnType() == "failed" {
				res.ReconnectFailed = append(res.ReconnectFailed, entry.name)
			}
		}
	}
	sort.Strings(res.ReconnectFailed)

	// The connects above refetched discovery caches (and Disconnect cleared
	// them); fold the final state into the aggregates.
	r.mu.Lock()
	r.rebuildAggregatesLocked()
	r.mu.Unlock()

	if cb := r.snapshotCallbacks().OnToolsChanged; cb != nil {
		cb("", nil) // empty server name signals full refresh
	}
	return res, true
}

// SetConfigsForTest seeds the registry's config set for testing.
func (r *Registry) SetConfigsForTest(configs map[string]ScopedMcpServerConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make(map[string]ScopedMcpServerConfig, len(configs))
	maps.Copy(cp, configs)
	r.configs = cp
}

// LockReloadForTest holds reloadMu so tests can drive Reconcile's (nil, false)
// busy path — and, one level up, the orchestrator's skipped-row path — without
// racing a real file watcher. The returned unlock releases it exactly once.
func (r *Registry) LockReloadForTest() (unlock func()) {
	r.reloadMu.Lock()
	var once sync.Once
	return func() { once.Do(r.reloadMu.Unlock) }
}
