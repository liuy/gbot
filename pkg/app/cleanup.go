package app

import (
	"context"
	"log/slog"
	"time"

	"github.com/liuy/gbot/pkg/reload"
)

// mcpCloseFromHolder returns the MCP registry close for an env holder: the
// single source shared by Instance.Cleanup and the daemon's signal-exit path
// (os.Exit skips defers, so the signal path must close the registry itself).
// Nil holder and nil registry are no-ops (cold start, MCP-less env).
func mcpCloseFromHolder(h *reload.EnvHolder) func() {
	return func() {
		if h == nil {
			return
		}
		// MCP server process trees do not die on stdin EOF alone (children
		// like browsers are never signalled), so the registry close tears
		// them down; engines only borrow it. Read through EnvHolder so a
		// registry a late reload built (after an MCP-less startup) is
		// closed too.
		if reg := h.Load().McpReg; reg != nil {
			// Currently unreachable: mcp.Registry.Close's closeInner returns nil
			// on both exits and drops per-server Close errors in a select. The
			// envelope stays on purpose — the day closeInner propagates those
			// errors, deleting this would swallow them silently at exit.
			if err := reg.Close(); err != nil {
				slog.Warn("cleanup: mcp registry close", "error", err)
			}
		}
	}
}

// Cleanup tears down all resources held by the Instance: closes REPL
// sessions, all engines in the manager, media stores, and removes the
// PID file. Safe to call on a partially-initialized Instance (nil fields
// are skipped).
func (inst *Instance) Cleanup() {
	// Services first: Close cancels the drain, stops the processes and closes
	// the console listeners while the module loops still run. Once a runner's
	// loop is terminated, RunOnLoop drops the job silently, so a state frame
	// racing the teardown below would be lost without a log line.
	if inst.Services != nil {
		inst.Services.Close()
	}
	// Protocol modules next: they hold hub registrations and dialed
	// connections whose teardown the hub then observes. The registry is never
	// nil after Start (wireTransport returns it unconditionally), so an
	// install without protocol plugins just shuts down an empty map here.
	if inst.Protocols != nil {
		inst.Protocols.ShutdownAll()
	}
	if inst.TransportHub != nil {
		inst.TransportHub.Close()
	}
	if inst.MainRefs != nil && inst.MainRefs.REPL != nil {
		inst.MainRefs.REPL.Close()
	}
	if inst.EngineMgr != nil {
		for _, vs := range inst.EngineMgr.List() {
			if vs.Engine != nil {
				vs.Engine.Close()
			}
		}
	}
	// Engines may final-persist on Close, so the store goes after them:
	// Close() runs the final WAL checkpoint (read pool first, write conn
	// last). Without it every exit path leaves committed frames only in
	// the -wal sidecar.
	if inst.DreamDone != nil {
		select {
		case <-inst.DreamDone:
		case <-time.After(dreamJoinTimeout):
			slog.Warn("cleanup: dream timer still running; closing store under it")
		}
	}
	if inst.Store != nil {
		if err := inst.Store.Close(); err != nil {
			slog.Warn("cleanup: store close", "error", err)
		}
	}
	for _, ms := range inst.MediaStores {
		if ms != nil {
			ms.Close()
		}
	}
	mcpCloseFromHolder(inst.EnvHolder)()
	// The engine last (in-flight client sessions unwind first): the cua
	// host's connection cache closes ahead of the engine release.
	if inst.CuaShutdown != nil {
		inst.CuaShutdown()
	}
	// A Registry now holds a process per project root, so the exit path has to
	// close them all: a leaked gopls keeps indexing a tree and holding its
	// memory after gbot is gone.
	if inst.LSPReg != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		inst.LSPReg.Shutdown(ctx)
	}
	if inst.PIDCleanup != nil {
		inst.PIDCleanup()
	}
}
