//go:build !windows

package mcp

import (
	"os"
	"testing"

	"go.uber.org/goleak"
)

// TestMain rides on the death-recovery harness (helperMain, Unix-only), so it
// is Unix-only with it; the Windows test binary is a compile gate only.
func TestMain(m *testing.M) {
	// Re-exec'd helper mode: serve as a minimal MCP stdio server and exit
	// before any test selection or goleak verification.
	if os.Getenv("GBOT_TEST_MCP_HELPER") == "1" {
		helperMain()
		return // unreachable: helperMain exits the process
	}
	goleak.VerifyTestMain(m,
		// The SDK's streamable SERVER side leaves its Read goroutine parked
		// after a force-closed HTTP connection (no shutdown API). Only the
		// death-recovery test harness runs an SDK server; gbot production
		// code is client-side only.
		goleak.IgnoreTopFunction("github.com/modelcontextprotocol/go-sdk/mcp.(*streamableServerConn).Read"),
		// The SDK's streamable CLIENT discards the session-DELETE response
		// without closing its body. With the header-injecting RoundTripper
		// wrapping the transport, net/http falls back to its legacy per-request
		// timer goroutine for Client.Timeout, and that goroutine only exits on
		// Body.Close or after the 60s timeout — bounded, not a leak.
		goleak.IgnoreTopFunction("net/http.setRequestCancel.func4"),
	)
}
