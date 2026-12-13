// Package mcp implements the MCP (Model Context Protocol) client infrastructure.
// Source: src/services/mcp/ (22 files, ~12K lines TS)
//
// This file: tool discovery, batch fetching, and list_changed handling.
// Source: client.ts:1743-2040 (fetchToolsForClient, fetchResourcesForClient, fetchCommandsForClient)
// Source: client.ts:2226-2403 (getMcpToolsCommandsAndResources — batch orchestration)
// Source: useManageMCPConnections.ts:618-752 (list_changed handlers)
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	lru "github.com/hashicorp/golang-lru/v2"
)

// ---------------------------------------------------------------------------
// DiscoveredTool — an MCP tool with server metadata
// Source: client.ts:1767-1988 — tool object constructed in fetchToolsForClient
// ---------------------------------------------------------------------------

// DiscoveredTool represents an MCP tool discovered from a server.
type DiscoveredTool struct {
	Name         string // fully qualified: mcp__server__tool
	OriginalName string // tool name as reported by the server
	ServerName   string
	Description  string
	InputSchema  json.RawMessage
	Annotations  ToolAnnotations
	SearchHint   string   // Source: client.ts:1779-1784 — _meta.anthropic/searchHint
	AlwaysLoad   bool     // Source: client.ts:1785 — _meta.anthropic/alwaysLoad
	Mode         ToolMode // server-level exposure mode stamped at discovery; zero value "" behaves as deferred
}

// IsReadOnly returns true if the tool is marked as read-only.
// Source: client.ts:1796-1797 — tool.annotations?.readOnlyHint
func (t *DiscoveredTool) IsReadOnly() bool {
	return t.Annotations.ReadOnlyHint
}

// IsDestructive returns true if the tool may perform destructive updates.
// Source: client.ts:1804-1805 — tool.annotations?.destructiveHint
func (t *DiscoveredTool) IsDestructive() bool {
	return t.Annotations.DestructiveHint
}

// IsOpenWorld returns true if the tool may interact with external entities.
// Source: client.ts:1807-1808 — tool.annotations?.openWorldHint
func (t *DiscoveredTool) IsOpenWorld() bool {
	return t.Annotations.OpenWorldHint
}

// ---------------------------------------------------------------------------
// Concurrency limits — Source: client.ts:552-565
// ---------------------------------------------------------------------------

// GetLocalBatchSize returns the concurrency limit for local server discovery.
// Source: client.ts:552-554 — MCP_SERVER_CONNECTION_BATCH_SIZE, default 3
func GetLocalBatchSize() int {
	if v := os.Getenv("MCP_SERVER_CONNECTION_BATCH_SIZE"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 3
}

// GetRemoteBatchSize returns the concurrency limit for remote server discovery.
// Source: client.ts:556-559 — MCP_REMOTE_SERVER_CONNECTION_BATCH_SIZE, default 20
func GetRemoteBatchSize() int {
	if v := os.Getenv("MCP_REMOTE_SERVER_CONNECTION_BATCH_SIZE"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 20
}

// IsLocalServer returns true for stdio/sdk servers.
// Source: client.ts:563-565 — isLocalMcpServer
func IsLocalServer(config ScopedMcpServerConfig) bool {
	t := config.Config.GetTransport()
	return t == TransportStdio || t == TransportSDK || t == ""
}

// ServerToolMode returns the configured exposure mode for a server config.
// Unset or unknown config types default to ModeDeferred (historical behavior).
func ServerToolMode(cfg McpServerConfig) ToolMode {
	switch c := cfg.(type) {
	case *StdioConfig:
		return c.Mode
	case *SSEConfig:
		return c.Mode
	case *SSEIDEConfig:
		return c.Mode
	case *WSIDEConfig:
		return c.Mode
	case *HTTPConfig:
		return c.Mode
	case *WSConfig:
		return c.Mode
	default:
		return ModeDeferred
	}
}

// ---------------------------------------------------------------------------
// FetchToolsForServer — LRU-cached tool discovery
// Source: client.ts:1743-1998 — fetchToolsForClient (memoizeWithLRU)
// ---------------------------------------------------------------------------

const fetchCacheCapacity = 20 // Source: client.ts:1726 MCP_FETCH_CACHE_SIZE

// FetchToolsForServer fetches tools from a connected MCP server.
// Source: client.ts:1743-1998 — fetchToolsForClient
//
// Returns empty slice for non-connected servers or if tools capability is absent.
// Results are cached per server name in the provided LRU cache.
func FetchToolsForServer(ctx context.Context, conn *ConnectedServer, cache *lru.Cache[string, []DiscoveredTool]) ([]DiscoveredTool, error) {
	if conn == nil {
		return []DiscoveredTool{}, nil
	}

	// Check LRU cache
	if cached, ok := cache.Get(conn.Name); ok {
		return cached, nil
	}

	tools, skipped, err := fetchToolsForServerForce(ctx, conn)
	if err != nil {
		return nil, err
	}
	if skipped {
		return tools, nil
	}

	cache.Add(conn.Name, tools)
	return tools, nil
}

// fetchToolsForServerForce is FetchToolsForServer's cache-free core: the
// tools/list round-trip and conversion, with no cache read or write. The
// list_changed and reconnect paths use it to swap a fresh list in atomically
// (cache.Add + aggregate rebuild in one registry-lock section) instead of the
// old Remove→fetch→Add, whose I/O window let a concurrent rebuild see the
// server present in the resource/command caches while its tool-cache entry
// was missing and silently drop its tools from the aggregate.
//
// skipped reports that no RPC was issued (no session or no tools
// capability): Fetch leaves those uncached like the TS memoize path, and the
// registry's OnToolsChanged leaves the previous cache entry in place.
func fetchToolsForServerForce(ctx context.Context, conn *ConnectedServer) ([]DiscoveredTool, bool, error) {
	if conn.Session == nil {
		return []DiscoveredTool{}, true, nil
	}

	// Source: client.ts:1748-1750 — check capabilities
	if conn.Capabilities == nil || conn.Capabilities.Tools == nil {
		return []DiscoveredTool{}, true, nil
	}

	// Source: client.ts:1752-1755 — call tools/list
	result, err := conn.Session.ListTools(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("mcp: tools/list for %q: %w", conn.Name, err)
	}

	if result == nil || len(result.Tools) == 0 {
		return []DiscoveredTool{}, false, nil
	}

	// Source: client.ts:1766-1990 — convert SDK tools to DiscoveredTool
	mode := ServerToolMode(conn.Config.Config)
	tools := make([]DiscoveredTool, 0, len(result.Tools))
	for _, tool := range result.Tools {
		// Source: sanitization.ts — sanitize tool metadata from untrusted server
		sanitizedName := sanitizeString(tool.Name)
		qualifiedName := BuildMcpToolName(conn.Name, sanitizedName)

		desc := sanitizeString(tool.Description)
		// Source: client.ts:1790-1793 — description truncation
		if len(desc) > MaxMCPDescriptionLength {
			desc = desc[:MaxMCPDescriptionLength] + "… [truncated]"
		}

		var annotations ToolAnnotations
		if tool.Annotations != nil {
			annotations.ReadOnlyHint = tool.Annotations.ReadOnlyHint
			annotations.DestructiveHint = boolOrDefault(tool.Annotations.DestructiveHint, false)
			annotations.OpenWorldHint = boolOrDefault(tool.Annotations.OpenWorldHint, false)
		}

		// Source: client.ts:1779-1785 — extract _meta fields
		var searchHint string
		var alwaysLoad bool
		if tool.Meta != nil {
			if v, ok := tool.Meta["anthropic/searchHint"].(string); ok {
				searchHint = sanitizeString(strings.Join(strings.Fields(v), " ")) // collapse whitespace
			}
			if v, ok := tool.Meta["anthropic/alwaysLoad"].(bool); ok {
				alwaysLoad = v
			}
		}

		var inputSchema json.RawMessage
		if tool.InputSchema != nil {
			inputSchema, _ = json.Marshal(tool.InputSchema)
		}
		inputSchema = sanitizeJSON(inputSchema)

		tools = append(tools, DiscoveredTool{
			Name:         qualifiedName,
			OriginalName: sanitizedName,
			ServerName:   conn.Name,
			Description:  desc,
			InputSchema:  inputSchema,
			Annotations:  annotations,
			SearchHint:   searchHint,
			AlwaysLoad:   alwaysLoad,
			Mode:         mode,
		})
	}

	return tools, false, nil
}

// ---------------------------------------------------------------------------
// FetchResourcesForServer — LRU-cached resource discovery
// Source: client.ts:2000-2031 — fetchResourcesForClient
// ---------------------------------------------------------------------------

// FetchResourcesForServer fetches resources from a connected MCP server.
// Source: client.ts:2000-2031
func FetchResourcesForServer(ctx context.Context, conn *ConnectedServer, cache *lru.Cache[string, []ServerResource]) ([]ServerResource, error) {
	// TS fetchResourcesForClient (client.ts:2002-2007) returns [] on every
	// non-error path; callers render nil and [] alike, but the contract is [].
	if conn == nil || conn.Session == nil {
		return []ServerResource{}, nil
	}

	// Check cache
	if cached, ok := cache.Get(conn.Name); ok {
		return cached, nil
	}

	resources, skipped, err := fetchResourcesForServerForce(ctx, conn)
	if err != nil {
		return nil, err
	}
	if skipped {
		return resources, nil
	}

	cache.Add(conn.Name, resources)
	return resources, nil
}

// fetchResourcesForServerForce is FetchResourcesForServer's cache-free core;
// see fetchToolsForServerForce for why the list_changed and reconnect paths
// fetch force-style and swap the result in under the registry lock. skipped
// reports that no RPC was issued (no session or no resources capability).
func fetchResourcesForServerForce(ctx context.Context, conn *ConnectedServer) ([]ServerResource, bool, error) {
	if conn.Session == nil {
		return []ServerResource{}, true, nil
	}

	if conn.Capabilities == nil || conn.Capabilities.Resources == nil {
		return []ServerResource{}, true, nil
	}

	result, err := conn.Session.ListResources(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("mcp: resources/list for %q: %w", conn.Name, err)
	}

	if result == nil || len(result.Resources) == 0 {
		return []ServerResource{}, false, nil
	}

	// Source: client.ts:2017-2020 — add server name to each resource
	resources := make([]ServerResource, 0, len(result.Resources))
	for _, r := range result.Resources {
		resources = append(resources, ServerResource{
			URI:         sanitizeString(r.URI),
			Name:        sanitizeString(r.Name),
			Description: sanitizeString(r.Description),
			MimeType:    sanitizeString(r.MIMEType),
			Server:      conn.Name,
		})
	}

	return resources, false, nil
}

// ---------------------------------------------------------------------------
// FetchCommandsForServer — LRU-cached prompt/command discovery
// Source: client.ts:2033-2116 — fetchCommandsForClient
// ---------------------------------------------------------------------------

// FetchCommandsForServer fetches commands (MCP prompts mapped to slash commands).
// Source: client.ts:2033-2116
func FetchCommandsForServer(ctx context.Context, conn *ConnectedServer, cache *lru.Cache[string, []MCPCommand]) ([]MCPCommand, error) {
	if conn == nil || conn.Session == nil {
		return []MCPCommand{}, nil
	}

	// Check cache
	if cached, ok := cache.Get(conn.Name); ok {
		return cached, nil
	}

	commands, skipped, err := fetchCommandsForServerForce(ctx, conn)
	if err != nil {
		return nil, err
	}
	if skipped {
		return commands, nil
	}

	cache.Add(conn.Name, commands)
	return commands, nil
}

// fetchCommandsForServerForce is FetchCommandsForServer's cache-free core;
// see fetchToolsForServerForce for why the list_changed and reconnect paths
// fetch force-style and swap the result in under the registry lock. skipped
// reports that no RPC was issued (no session or no prompts capability).
func fetchCommandsForServerForce(ctx context.Context, conn *ConnectedServer) ([]MCPCommand, bool, error) {
	if conn.Session == nil {
		return []MCPCommand{}, true, nil
	}

	if conn.Capabilities == nil || conn.Capabilities.Prompts == nil {
		return []MCPCommand{}, true, nil
	}

	result, err := conn.Session.ListPrompts(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("mcp: prompts/list for %q: %w", conn.Name, err)
	}

	if result == nil || len(result.Prompts) == 0 {
		return []MCPCommand{}, false, nil
	}

	commands := make([]MCPCommand, 0, len(result.Prompts))
	for _, p := range result.Prompts {
		sanitizedName := sanitizeString(p.Name)
		cmd := MCPCommand{
			Name:        "mcp__" + conn.Name + "__" + sanitizedName,
			Description: sanitizeString(p.Description),
			ServerName:  conn.Name,
		}
		for _, arg := range p.Arguments {
			cmd.Arguments = append(cmd.Arguments, MCPCommandArg{
				Name:        sanitizeString(arg.Name),
				Description: sanitizeString(arg.Description),
				Required:    arg.Required,
			})
		}
		commands = append(commands, cmd)
	}

	return commands, false, nil
}

// ---------------------------------------------------------------------------
// BatchDiscovery — concurrent discovery with semaphore
// Source: client.ts:2226-2403 — getMcpToolsCommandsAndResources
// Source: client.ts:2218-2224 — processBatched (pMap with concurrency)
// ---------------------------------------------------------------------------

// ServerDiscovery holds the discovered data for a single server.
type ServerDiscovery struct {
	ServerName string
	Tools      []DiscoveredTool
	Resources  []ServerResource
	Commands   []MCPCommand
	Error      error
}

// BatchDiscovery fetches tools, resources, and commands from multiple servers
// concurrently with bounded parallelism.
//
// Source: client.ts:2226-2403 — splits local/remote, runs with separate concurrency
//
// Local servers (stdio/sdk): GetLocalBatchSize() concurrent (default 3)
// Remote servers (sse/http/ws): GetRemoteBatchSize() concurrent (default 20)
func BatchDiscovery(ctx context.Context, connections []*ConnectedServer,
	toolCache *lru.Cache[string, []DiscoveredTool],
	resourceCache *lru.Cache[string, []ServerResource],
	commandCache *lru.Cache[string, []MCPCommand],
) []ServerDiscovery {
	results := make([]ServerDiscovery, len(connections))

	// Split into local and remote groups
	var localIdx, remoteIdx []int
	for i, conn := range connections {
		if IsLocalServer(conn.Config) {
			localIdx = append(localIdx, i)
		} else {
			remoteIdx = append(remoteIdx, i)
		}
	}

	// Process each group concurrently with its own semaphore
	var wg sync.WaitGroup

	processGroup := func(indices []int, concurrency int) {
		sem := make(chan struct{}, concurrency)
		for _, idx := range indices {
			wg.Go(func() {
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					results[idx] = ServerDiscovery{
						ServerName: connections[idx].Name,
						Error:      ctx.Err(),
					}
					return
				}
				results[idx] = discoverForServer(ctx, connections[idx], toolCache, resourceCache, commandCache)
			})
		}
	}

	processGroup(localIdx, GetLocalBatchSize())
	processGroup(remoteIdx, GetRemoteBatchSize())
	wg.Wait()

	return results
}

// discoverForServer fetches all discovery data for a single server.
func discoverForServer(ctx context.Context, conn *ConnectedServer,
	toolCache *lru.Cache[string, []DiscoveredTool],
	resourceCache *lru.Cache[string, []ServerResource],
	commandCache *lru.Cache[string, []MCPCommand],
) ServerDiscovery {
	d := ServerDiscovery{ServerName: conn.Name}

	d.Tools, d.Error = FetchToolsForServer(ctx, conn, toolCache)
	if d.Error != nil {
		return d
	}

	d.Resources, d.Error = FetchResourcesForServer(ctx, conn, resourceCache)
	if d.Error != nil {
		return d
	}

	d.Commands, d.Error = FetchCommandsForServer(ctx, conn, commandCache)
	return d
}

// ---------------------------------------------------------------------------
// list_changed — tool/resource/command cache invalidation
// Source: useManageMCPConnections.ts:618-752
// ---------------------------------------------------------------------------

// OnToolsChanged force-refetches a server's tool list and swaps it into the
// tool cache and the aggregates atomically: the force-fetch runs without
// touching the cache, then cache.Add and rebuildAggregatesLocked land inside
// one registry-lock section. The old Remove→fetch→Add sequence held an I/O
// window in which a concurrent rebuild (another list_changed handler, a
// detached boot batch, a reconnect) saw the server present in the
// resource/command caches while its tool-cache entry was missing and
// silently dropped its tools from the aggregate. A failed fetch leaves the
// cache and the aggregates as they were: the last-known tools stay listed,
// so the next call retries the not-found → Reconnect path instead of losing
// the tools entirely.
// Source: useManageMCPConnections.ts:618-664 — ToolListChangedNotification handler
func (r *Registry) OnToolsChanged(ctx context.Context, cs *ConnectedServer) ([]DiscoveredTool, error) {
	tools, skipped, err := fetchToolsForServerForce(ctx, cs)
	if err != nil {
		return nil, err
	}
	if skipped {
		return tools, nil
	}
	r.mu.Lock()
	r.toolCache.Add(cs.Name, tools)
	r.rebuildAggregatesLocked()
	r.mu.Unlock()
	return tools, nil
}

// OnResourcesChanged force-refetches a server's resource list and swaps it
// into the resource cache and the aggregates atomically; see OnToolsChanged
// for the window the force-then-swap sequence closes.
// Source: useManageMCPConnections.ts:705-751 — ResourceListChangedNotification handler
func (r *Registry) OnResourcesChanged(ctx context.Context, cs *ConnectedServer) ([]ServerResource, error) {
	resources, skipped, err := fetchResourcesForServerForce(ctx, cs)
	if err != nil {
		return nil, err
	}
	if skipped {
		return resources, nil
	}
	r.mu.Lock()
	r.resourceCache.Add(cs.Name, resources)
	r.rebuildAggregatesLocked()
	r.mu.Unlock()
	return resources, nil
}

// OnCommandsChanged force-refetches a server's command list and swaps it
// into the command cache and the aggregates atomically; see OnToolsChanged
// for the window the force-then-swap sequence closes.
// Source: useManageMCPConnections.ts:667-703 — PromptListChangedNotification handler
func (r *Registry) OnCommandsChanged(ctx context.Context, cs *ConnectedServer) ([]MCPCommand, error) {
	commands, skipped, err := fetchCommandsForServerForce(ctx, cs)
	if err != nil {
		return nil, err
	}
	if skipped {
		return commands, nil
	}
	r.mu.Lock()
	r.commandCache.Add(cs.Name, commands)
	r.rebuildAggregatesLocked()
	r.mu.Unlock()
	return commands, nil
}

// ---------------------------------------------------------------------------
// MCPToolInputToAutoClassifierInput — tool input formatting
// Source: client.ts:1733-1741 — mcpToolInputToAutoClassifierInput
// ---------------------------------------------------------------------------

// MCPToolInputToAutoClassifierInput encodes MCP tool input for the auto-mode classifier.
// Source: client.ts:1733-1741
func MCPToolInputToAutoClassifierInput(input map[string]any, toolName string) string {
	keys := make([]string, 0, len(input))
	for k := range input {
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return toolName
	}
	// Sort keys for deterministic output
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+fmt.Sprint(input[k]))
	}
	return strings.Join(parts, " ")
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func boolOrDefault(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}
