package router

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// conn.go is the call algorithm: stale-after refresh, the per-call budget,
// session-missing replay for read-only tools and ACTION_UNCERTAIN for the
// rest, and the mid-call drop path.

// perCallBudgets bounds each tool call client-side. The observation pair
// gets 30s: a get_window_state call consumes up to its own timeout_ms on the
// first walk and adds up to the engine's expectBudget (3s) of re-walks
// inside the SAME call, so the default would kill slow-desktop walks plus
// expect before the verdict ever travels. Both tools are read-only: a drop
// re-dials cleanly. start_app gets 12s over its 10s resolve budget.
var perCallBudgets = map[string]time.Duration{
	"start_app":        12 * time.Second,
	"get_window_state": 30 * time.Second,
	"list_windows":     30 * time.Second,
}

// defaultCallBudget bounds every tool without its own entry. A var would let
// tests shrink it; tests shrink the map entries instead, so it stays const.
const defaultCallBudget = 10 * time.Second

// callBudget is the per-call deadline for one tool.
func callBudget(tool string) time.Duration {
	if d, ok := perCallBudgets[tool]; ok {
		return d
	}
	return defaultCallBudget
}

// call forwards one tool call to `d`, translating transport failures into
// the coded errors the host functions' error mapping keys off.
func (r *Router) call(ctx context.Context, d Desktop, tool string, args map[string]any) (*mcp.CallToolResult, error) {
	key := connectionKey(d)
	c, err := r.connFor(ctx, d)
	if err != nil {
		return nil, err
	}

	callCtx, cancel := context.WithTimeout(ctx, callBudget(tool))
	defer cancel()
	res, err := c.session.CallTool(callCtx, &mcp.CallToolParams{
		Name: tool, Arguments: sanitizeArgs(args),
	})
	if err == nil {
		return res, nil
	}

	// The engine restarted (or dropped the session): the SDK raises
	// ErrSessionMissing for a POST carrying an unknown session id AND for the
	// SSE-resume GET after a stream that carried event ids — i.e. after the
	// request may have been processed.
	if errors.Is(err, mcp.ErrSessionMissing) {
		r.drop(key)
		if readOnlyTools[tool] {
			// Replay once on the fresh session.
			nc, cerr := r.connFor(ctx, d)
			if cerr != nil {
				return nil, cerr
			}
			return nc.session.CallTool(callCtx, &mcp.CallToolParams{
				Name: tool, Arguments: sanitizeArgs(args),
			})
		}
		return nil, fmt.Errorf("%s: %s/%s: the engine dropped its session while the call was "+
			"in flight, so the action may or may not have been applied. Re-read state "+
			"(get_window_state or list_windows) before deciding whether to retry.",
			ErrActionUncertain, d.Name, tool)
	}

	// The caller's own context ended (its deadline, or an interrupt): the
	// call was abandoned from this side, which says nothing about the
	// engine — the connection stays up.
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%s: %s/%s: the caller's context ended before the call returned (%v) — "+
			"the action may or may not have been applied. Re-read state "+
			"(get_window_state or list_windows) before deciding whether to retry.",
			ErrActionUncertain, d.Name, tool, ctx.Err())
	}

	// Our own per-call budget fired while the caller was still waiting: the
	// engine may be wedged (a slow dial has its own ConnectTimeout on the
	// connect path).
	if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
		err := fmt.Errorf("%s: %s/%s did not finish in %s — the engine may be wedged; "+
			"retry once, then restart the gbot daemon on that machine",
			ErrDriverTimeout, d.Name, tool, callBudget(tool))
		r.drop(key)
		return nil, err
	}
	// Any other transport error poisons the connection.
	err = fmt.Errorf("%s: %s: connection failed mid-call (%v) — re-read state and "+
		"retry the whole subtask; never replay a partial action",
		ErrDesktopUnreachable, d.Name, err)
	r.drop(key)
	return nil, err
}

// sanitizeArgs copies the args and strips the router-only keys before
// forwarding: the engine never sees `desktop` or a session handle.
func sanitizeArgs(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		if k == "desktop" || k == "session" || k == "_session_id" {
			continue
		}
		out[k] = v
	}
	return out
}
