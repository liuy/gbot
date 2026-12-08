package engine

import (
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// HTTPHandler wraps the engine server in the streamable-HTTP handler the
// daemon mounts at /cua. Sessions idle out after SessionIdleTimeout; the
// router refreshes its session at 25 min, so the 404 path only follows an
// engine restart. The SDK's DNS-rebinding protection stays ON (not auth): it
// rejects only requests arriving on a loopback address with a non-loopback
// Host header; a request via a LAN address is never checked.
func HTTPHandler(srv *mcp.Server) http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{SessionTimeout: SessionIdleTimeout})
}
