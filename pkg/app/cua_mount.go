package app

import (
	"fmt"
	"net/http"

	// The platform backend's init registers the real windows wiring (the
	// stub on every other GOOS) — without this blank import the mounted
	// engine would answer unsupported_platform everywhere.
	_ "github.com/liuy/gbot/pkg/cua/engine/backend"

	"github.com/liuy/gbot/pkg/cua/engine"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// cua_mount.go mounts the daemon-embedded cua engine on the wui listener's
// mux at /cua (Decision 1: no separate binary, no own port) and builds the
// in-process pieces the rest of the boot wires up: the localEngine factory
// the cua host dials through the go-sdk's in-memory transports, and the
// shutdown func Instance.Cleanup calls last.

// newCuaEngineParts builds the engine MCP server once and its streamable
// HTTP handler. The route registration joins the mux inside the needWS
// block (mountCuaRoutes) because the mux does not yet exist at the point
// the engine must be handed to the boot.
func newCuaEngineParts() (localEngine func() (*mcp.Server, func() error, error), shutdown func(), h http.Handler, err error) {
	srv, closeFn, err := engine.New(engine.Options{})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cua engine: %w", err)
	}
	h = engine.HTTPHandler(srv)
	// One engine for the daemon's lifetime: every client dial borrows this
	// server, and closeFn is the daemon's shutdown alone (CuaShutdown) — it
	// releases every snapshot in the store, so a connection dropping must
	// never run it.
	localEngine = func() (*mcp.Server, func() error, error) { return srv, closeFn, nil }
	shutdown = func() { _ = closeFn() }
	return localEngine, shutdown, h, nil
}

// mountCuaRoutes registers the engine handler on the daemon's mux at /cua.
func mountCuaRoutes(mux *http.ServeMux, h http.Handler) {
	// ServeMux precedence (net/http/server.go, "more specific = strict
	// subset"): POST /cua and DELETE /cua are strict subsets of /cua, which
	// is itself a strict subset of the SPA's "/" — all three coexist and the
	// most specific wins per request.
	mux.Handle("POST /cua", h)
	mux.Handle("DELETE /cua", h)
	// The bare pattern answers every other method with 405 + Allow; the SPA
	// owns "/" so a global catch-all is impossible (a second "/" would panic
	// at boot).
	mux.HandleFunc("/cua", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", "POST, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"error":"method not allowed"}`))
	})
	// No auth middleware (Decision 2): the listener already exposes the
	// agent chat unauthenticated; the boundary is the network layer. The
	// SDK's DNS-rebinding Host check stays ON inside the handler above.
}
