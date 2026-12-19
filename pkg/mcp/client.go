// Package mcp implements the MCP (Model Context Protocol) client infrastructure.
// Source: src/services/mcp/ (22 files, ~12K lines TS)
//
// This file: connection management + memoization.
// Source: client.ts:1-1641 (connectToServer, memoize, auth cache, process cleanup)
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---------------------------------------------------------------------------
// TransportProvider — interface for transport creation (testable)
// Source: client.ts:595 — memoize wraps the entire connectToServer function
// ---------------------------------------------------------------------------

// TransportProvider creates MCP transports. TransportFactory satisfies this interface.
type TransportProvider interface {
	NewTransport(name string, cfg McpServerConfig, scope ConfigScope, trusted bool) (mcp.Transport, error)
}

// Compile-time check that TransportFactory satisfies TransportProvider.
var _ TransportProvider = TransportFactory{}

// ---------------------------------------------------------------------------
// Cache key — Source: client.ts:581-586 getServerCacheKey
// ---------------------------------------------------------------------------

// GetServerCacheKey generates a stable cache key for a server connection.
// Source: client.ts:581-586 — `${name}-${jsonStringify(serverRef)}`
func GetServerCacheKey(name string, serverRef ScopedMcpServerConfig) string {
	b, _ := json.Marshal(serverRef)
	return name + "-" + string(b)
}

// ---------------------------------------------------------------------------
// cacheEntry — single-flight memoization
// Source: client.ts:595 — lodash memoize + getServerCacheKey resolver
//
// Prevents thundering herd: concurrent callers for the same key share one
// connection attempt via the done channel. defer+recover ensures the channel
// is always closed, even on panic.
// ---------------------------------------------------------------------------

type cacheEntry struct {
	done   chan struct{} // closed when connection attempt completes
	result ServerConnection
	err    error
}

// ---------------------------------------------------------------------------
// ClientManager — per-server MCP client instances
// Source: client.ts:595-1641 — module-level connectToServer (memoized)
//
// Manages connection lifecycle with:
//   - Single-flight memoization (cacheEntry)
//   - Auth cache (15-min TTL, skips reconnection for recently auth-failed servers)
//   - Process-group teardown for stdio servers (omp five-step close)
// ---------------------------------------------------------------------------

// ClientManager manages per-server MCP client connections with memoization.
type ClientManager struct {
	mu       sync.Mutex
	cache    map[string]*cacheEntry
	provider TransportProvider
	trusted  bool
	auth     authCacheStore

	// Notification callbacks — called when server sends list_changed notifications.
	// Source: useManageMCPConnections.ts:618-751
	onResourceChanged func(serverName string)
	onToolChanged     func(serverName string)
	onCommandChanged  func(serverName string)

	// Elicitation handler — late-binding via atomic pointer.
	// Source: client.ts:1191-1197 — default cancel when no UI.
	elicitationUI atomic.Pointer[ElicitationUI]
}

// NewClientManager creates a new connection manager.
// configDir enables file-backed auth cache persistence when non-empty.
// Source: client.ts:261-263 — getClaudeConfigHomeDir()/mcp-needs-auth-cache.json
func NewClientManager(provider TransportProvider, trusted bool, configDir string) *ClientManager {
	cm := &ClientManager{
		cache:    make(map[string]*cacheEntry),
		provider: provider,
		trusted:  trusted,
	}
	if configDir != "" {
		cm.auth.filePath = filepath.Join(configDir, "mcp-needs-auth-cache.json")
		cm.auth.loadFromFile()
	}
	return cm
}

// SetOnResourceChanged sets the callback for notifications/resources/list_changed.
func (cm *ClientManager) SetOnResourceChanged(fn func(serverName string)) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	cm.onResourceChanged = fn
}

// SetOnToolChanged sets the callback for notifications/tools/list_changed.
func (cm *ClientManager) SetOnToolChanged(fn func(serverName string)) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	cm.onToolChanged = fn
}

// SetOnCommandChanged sets the callback for notifications/prompts/list_changed.
func (cm *ClientManager) SetOnCommandChanged(fn func(serverName string)) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	cm.onCommandChanged = fn
}

// ConnectToServer connects to an MCP server with memoized single-flight.
// Source: client.ts:595-1641 — connectToServer (memoized via lodash)
//
// If a connection is already in progress for the same key, callers block on
// the done channel and receive the same result — no duplicate connections.
// On failure, the cache entry is removed so callers can retry.
func (cm *ClientManager) ConnectToServer(ctx context.Context, name string, serverRef ScopedMcpServerConfig) (result ServerConnection, err error) {
	key := GetServerCacheKey(name, serverRef)

	cm.mu.Lock()
	if entry, ok := cm.cache[key]; ok {
		cm.mu.Unlock()
		<-entry.done // wait for in-flight connection
		if entry.err != nil {
			return nil, entry.err
		}
		return entry.result, nil
	}

	entry := &cacheEntry{done: make(chan struct{})}
	cm.cache[key] = entry
	cm.mu.Unlock()

	// defer+recover prevents thundering herd on panic — the done channel
	// is always closed, so all waiters unblock regardless of outcome.
	// Named return values let us set the error on panic before returning.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("mcp: panic connecting to %q: %v", name, r)
			cm.mu.Lock()
			delete(cm.cache, key)
			cm.mu.Unlock()
			entry.err = err
		}
		close(entry.done)
	}()

	result, err = cm.connectInner(ctx, name, serverRef)
	if err != nil {
		// Remove from cache on failure so retry is possible
		cm.mu.Lock()
		delete(cm.cache, key)
		cm.mu.Unlock()
		entry.err = err
		return nil, err
	}

	entry.result = result
	return result, nil
}

// connectInner performs the actual connection attempt.
// normalizeConnectError strips the SDK's connection-lifecycle wrapper from a
// failed connect: ErrConnectionClosed races with the request error that
// caused the teardown (a 401 closing the stream races the POST's own 401),
// so err.Error() is nondeterministic between `X` and `connection closed: X`.
// Peeling the wrapper converges both orders onto the cause the user cares
// about, keeping FailedServer.Error stable for display and tests.
func normalizeConnectError(err error) string {
	for errors.Is(err, mcp.ErrConnectionClosed) {
		// The SDK wraps with multiple %w (`connection closed: calling "x":
		// <cause>`), so plain Unwrap returns nil — walk the multi-target
		// form and keep the branch that is not the lifecycle sentinel.
		var next error
		if multi, ok := err.(interface{ Unwrap() []error }); ok {
			for _, e := range multi.Unwrap() {
				if !errors.Is(e, mcp.ErrConnectionClosed) {
					next = e
					break
				}
			}
		} else {
			next = errors.Unwrap(err)
		}
		if next == nil {
			break
		}
		err = next
	}
	return err.Error()
}

// Source: client.ts:608-1641 — body of the memoized connectToServer
func (cm *ClientManager) connectInner(ctx context.Context, name string, serverRef ScopedMcpServerConfig) (ServerConnection, error) {
	// Source: client.ts:280-287 — check auth cache, skip connection if recently failed auth
	if cm.auth.isCached(name) {
		return &NeedsAuthServer{Name: name, Config: serverRef}, nil
	}

	// Create transport via provider (includes trust gate for stdio)
	transport, err := cm.provider.NewTransport(name, serverRef.Config, serverRef.Scope, cm.trusted)
	if err != nil {
		return &FailedServer{Name: name, Config: serverRef, Error: normalizeConnectError(err)}, nil
	}

	// Source: client.ts:985-1002 — create SDK Client
	// Register notification handlers for list_changed notifications.
	// Source: useManageMCPConnections.ts:618-751
	cm.mu.Lock()
	onResourceChanged := cm.onResourceChanged
	onToolChanged := cm.onToolChanged
	onCommandChanged := cm.onCommandChanged
	cm.mu.Unlock()

	opts := &mcp.ClientOptions{
		ResourceListChangedHandler: func(ctx context.Context, req *mcp.ResourceListChangedRequest) {
			if onResourceChanged != nil {
				onResourceChanged(name)
			}
		},
		ToolListChangedHandler: func(ctx context.Context, req *mcp.ToolListChangedRequest) {
			if onToolChanged != nil {
				onToolChanged(name)
			}
		},
		PromptListChangedHandler: func(ctx context.Context, req *mcp.PromptListChangedRequest) {
			if onCommandChanged != nil {
				onCommandChanged(name)
			}
		},
		// Source: client.ts:1191-1197 — ElicitationHandler (default cancel when no UI)
		ElicitationHandler: cm.makeElicitationHandler(name),
		// Progress notification handler — routes to per-call callbacks via token registry.
		ProgressNotificationHandler: func(ctx context.Context, req *mcp.ProgressNotificationClientRequest) {
			token, ok := req.Params.ProgressToken.(string)
			if !ok {
				return
			}
			dispatchProgress(token, MCPProgress{
				Progress:        req.Params.Progress,
				Total:           req.Params.Total,
				ProgressMessage: req.Params.Message,
			})
		},
	}

	client := mcp.NewClient(
		&mcp.Implementation{
			Name:    "gbot",
			Title:   "gbot",
			Version: "0.1.0",
		},
		opts,
	)

	// Roots/sampling handlers were dropped with the go-sdk v1.9 upgrade:
	// both are protocol-deprecated as of 2026-07-28 (SEP-2577) with no
	// replacement API, so gbot no longer serves those requests.

	// Source: client.ts:1020-1077 — connect with timeout
	timeout := getConnectionTimeout()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Grab the owning transport before connecting: every stdio failure path
	// below (handshake error, unsupported protocol version) must tear the
	// process group down — the SDK's close signals only the direct child.
	var st *stdioProcTransport
	if serverRef.Config.GetTransport() == TransportStdio {
		st, _ = transport.(*stdioProcTransport)
	}

	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		if st != nil {
			// Covers the SDK paths that return without closing the connection
			// (e.g. unsupported protocol version) and is idempotent for the
			// ones that already closed via stdioProcConn.Close.
			st.Teardown()
		}
		return &FailedServer{Name: name, Config: serverRef, Error: normalizeConnectError(err)}, nil
	}

	// Source: client.ts:1157-1171 — extract connection info
	initResult := session.InitializeResult()

	var capabilities *mcp.ServerCapabilities
	var instructions string
	var serverInfo *ServerInfo

	if initResult != nil {
		capabilities = initResult.Capabilities
		instructions = initResult.Instructions
		if initResult.ServerInfo != nil {
			serverInfo = &ServerInfo{
				Name:    initResult.ServerInfo.Name,
				Version: initResult.ServerInfo.Version,
			}
		}
	}

	// Source: client.ts:1161-1171 — truncate instructions if too long
	if len(instructions) > MaxMCPDescriptionLength {
		instructions = instructions[:MaxMCPDescriptionLength] + "… [truncated]"
	}

	// Source: client.ts:1404-1581 — cleanup function with process teardown for
	// stdio. Sequence source: omp stdio.ts close() (see stdio_lifecycle.go).
	cleanup := func() error {
		if st != nil {
			// Kill first: jsonrpc2's graceful Close waits for in-flight
			// requests, which against a hung server parks indefinitely.
			// A dead process fails them fast and session.Close returns
			// promptly. session.Close re-enters Teardown via the connection
			// Close — a no-op through the grab-and-null.
			st.Teardown()
		}
		return session.Close()
	}

	return &ConnectedServer{
		Name:         name,
		Config:       serverRef,
		Session:      session,
		Capabilities: capabilities,
		ServerInfo:   serverInfo,
		Instructions: instructions,
		Cleanup:      cleanup,
	}, nil
}

// InvalidateCache removes the cached connection for a server.
// Source: client.ts:1648-1673 — clearServerCache
//
// In-flight entries are left alone: they are a fresh connection attempt that
// concurrent callers should join via ConnectToServer's single flight.
// Deleting an in-flight entry lets a second ConnectToServer spawn a parallel
// process (double spawn / orphan holding profile locks).
func (cm *ClientManager) InvalidateCache(name string, serverRef ScopedMcpServerConfig) {
	key := GetServerCacheKey(name, serverRef)
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if entry, ok := cm.cache[key]; ok {
		select {
		case <-entry.done:
			delete(cm.cache, key)
		default:
			// in-flight: leave it — ConnectToServer callers join it
		}
	}
}

// ClearAllCache removes all cached connections.
func (cm *ClientManager) ClearAllCache() {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	cm.cache = make(map[string]*cacheEntry)
}

// SetAuthCached marks a server as needing auth (cached for 15 minutes).
// Source: client.ts:293-309 — setMcpAuthCacheEntry
func (cm *ClientManager) SetAuthCached(serverName string) {
	cm.auth.set(serverName)
}

// EnsureConnected returns a connected server, reconnecting if needed.
// Source: client.ts:1688-1704 — ensureConnectedClient
func (cm *ClientManager) EnsureConnected(ctx context.Context, conn *ConnectedServer) (*ConnectedServer, error) {
	// Source: client.ts:1692-1694 — SDK servers don't go through connectToServer
	if conn.Config.Config.GetTransport() == TransportSDK {
		return conn, nil
	}

	result, err := cm.ConnectToServer(ctx, conn.Name, conn.Config)
	if err != nil {
		return nil, fmt.Errorf("mcp: server %q is not connected: %w", conn.Name, err)
	}

	connected, ok := result.(*ConnectedServer)
	if !ok {
		return nil, fmt.Errorf("mcp: server %q is not connected (state: %s)", conn.Name, result.ConnType())
	}
	return connected, nil
}

// ---------------------------------------------------------------------------
// Session expiry detection — Source: client.ts:193-206
// ---------------------------------------------------------------------------

// IsMcpSessionExpiredError detects MCP "Session not found" errors.
// Source: client.ts:193-206 — isMcpSessionExpiredError
//
// MCP servers return HTTP 404 with JSON-RPC error code -32001 when a session
// ID is no longer valid. We check both signals to avoid false positives from
// generic 404s (wrong URL, server gone).
func IsMcpSessionExpiredError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	// Source: client.ts:196 — HTTP status 404 check
	has404 := strings.Contains(msg, "404") || strings.Contains(msg, "Not Found")
	// Source: client.ts:200-205 — JSON-RPC error code -32001
	hasSessionCode := strings.Contains(msg, `"code":-32001`) || strings.Contains(msg, `"code": -32001`)
	return has404 && hasSessionCode
}

// ---------------------------------------------------------------------------
// Config comparison — Source: client.ts:1710-1722 areMcpConfigsEqual
// ---------------------------------------------------------------------------

// AreMcpConfigsEqual compares two server configs by serialization, excluding scope.
// Source: client.ts:1710-1722 — compares by JSON string, excluding scope metadata
func AreMcpConfigsEqual(a, b ScopedMcpServerConfig) bool {
	// Source: client.ts:1715 — quick type check first
	if a.Config.GetTransport() != b.Config.GetTransport() {
		return false
	}
	// Source: client.ts:1717-1721 — compare by serialization, excluding scope
	aCopy := ScopedMcpServerConfig{Config: a.Config, PluginSource: a.PluginSource}
	bCopy := ScopedMcpServerConfig{Config: b.Config, PluginSource: b.PluginSource}
	aBytes, _ := json.Marshal(aCopy)
	bBytes, _ := json.Marshal(bCopy)
	return string(aBytes) == string(bBytes)
}

// ---------------------------------------------------------------------------
// Auth cache — Source: client.ts:257-316
//
// In-memory cache tracking servers that recently needed authentication.
// Prevents repeated connection attempts to servers that require auth.
// TTL: 15 minutes (Source: client.ts:257 MCP_AUTH_CACHE_TTL_MS).
// ---------------------------------------------------------------------------

const authCacheTTL = 15 * time.Minute

type authCacheEntry struct {
	timestamp time.Time
}

// authCacheJSONEntry is the on-disk format matching TS: { timestamp: number }
type authCacheJSONEntry struct {
	Timestamp int64 `json:"timestamp"`
}

type authCacheStore struct {
	mu       sync.Mutex
	entries  map[string]authCacheEntry
	filePath string // if set, persists to this file
}

func (s *authCacheStore) isCached(serverID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		return false
	}
	entry, ok := s.entries[serverID]
	if !ok {
		return false
	}
	return time.Since(entry.timestamp) < authCacheTTL
}

func (s *authCacheStore) set(serverID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]authCacheEntry)
	}
	s.entries[serverID] = authCacheEntry{timestamp: time.Now()}
	if s.filePath != "" {
		s.writeToFileLocked()
	}
}

func (s *authCacheStore) clear(serverID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries != nil {
		delete(s.entries, serverID)
	}
	if s.filePath != "" {
		s.writeToFileLocked()
	}
}

// clearAll removes all entries and deletes the cache file.
// Source: client.ts:311-316 — clearMcpAuthCache (exported, deletes file)
func (s *authCacheStore) clearAll() {
	s.mu.Lock()
	s.entries = nil
	path := s.filePath
	s.mu.Unlock()
	if path != "" {
		_ = os.Remove(path)
	}
}

// loadFromFile reads the cache from disk. Called once at construction.
// Source: client.ts:265-278 — getMcpAuthCache (lazy load)
func (s *authCacheStore) loadFromFile() {
	if s.filePath == "" {
		return
	}
	data, err := os.ReadFile(s.filePath)
	if err != nil {
		return // file does not exist — start empty
	}
	var raw map[string]authCacheJSONEntry
	if json.Unmarshal(data, &raw) != nil {
		return // corrupt file — start empty
	}
	s.entries = make(map[string]authCacheEntry, len(raw))
	for k, v := range raw {
		s.entries[k] = authCacheEntry{
			timestamp: time.UnixMilli(v.Timestamp),
		}
	}
}

// writeToFileLocked persists the cache to disk.
// Must be called with s.mu held.
// Source: client.ts:289-309 — setMcpAuthCacheEntry (serialized write)
func (s *authCacheStore) writeToFileLocked() {
	raw := make(map[string]authCacheJSONEntry, len(s.entries))
	for k, v := range s.entries {
		raw[k] = authCacheJSONEntry{Timestamp: v.timestamp.UnixMilli()}
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.filePath), 0700)
	_ = os.WriteFile(s.filePath, data, 0600)
}

// ---------------------------------------------------------------------------
// Connection timeout — Source: client.ts:456-458 getConnectionTimeoutMs
// ---------------------------------------------------------------------------

// getConnectionTimeout returns the connection timeout from MCP_TIMEOUT env or default.
// Source: client.ts:456-458 — parseInt(process.env.MCP_TIMEOUT) || 30000
func getConnectionTimeout() time.Duration {
	if v := os.Getenv("MCP_TIMEOUT"); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return time.Duration(DefaultConnectionTimeoutMs) * time.Millisecond
}

// ---------------------------------------------------------------------------
// Process teardown — Source: omp stdio.ts close()/terminateStdioProcess
//
// For stdio servers: the transport's Teardown runs the omp five-step close
// (stdin EOF → group SIGTERM → grace → group SIGKILL sweep → conditional
// grace) on every connection-closing path. Platform-specific signaling lives
// in process_unix.go / process_windows.go; the sequence itself in
// stdio_lifecycle.go.
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Compile-time checks
// ---------------------------------------------------------------------------

var _ TransportProvider = TransportFactory{}
