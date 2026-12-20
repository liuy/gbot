package app

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cloudflare/tableflip"
	"github.com/liuy/gbot/pkg/memory/short"
	"github.com/liuy/gbot/pkg/wui"
)

// Upgrader is the tableflip surface Start needs. An interface keeps the
// signal wiring (unix-only symbol) separable and documents the contract.
type Upgrader interface {
	Listen(network, addr string) (net.Listener, error) // promoted from *tableflip.Fds
	Ready() error
	Upgrade() error
	Exit() <-chan struct{}
	HasParent() bool
	Stop()
}

var _ Upgrader = (*tableflip.Upgrader)(nil)

// upgradeGate returns the upgrade trigger only for daemon-mode processes.
// TUI mode must never hot-restart: the exec'd child inherits the parent's
// tty and both contend for the same termios — the child's raw-mode entry
// fails with EIO AFTER Ready() (2026-09-22 incident), so the parent has
// already exited and neither process serves. Industry practice (claude
// code, codex) is a manual restart for TUI; hot-restart stays daemon-only.
//
// The wrapper also flips handedOver BEFORE forking: the child rewrites the
// PID file during its multi-second boot, well before this parent observes
// upg.Exit() — without the early flag, a mid-boot SIGINT here would delete
// the live child's PID file (orphaned liveness guard). A failed upgrade
// resets the flag; a stale file on the error path is tolerated by the
// resolver.
func upgradeGate(upg Upgrader, daemonMode bool) func() error {
	if upg == nil || !daemonMode {
		return nil
	}
	return func() error {
		handedOver.Store(true)
		slog.Info("upgrade: spawning replacement")
		if err := upg.Upgrade(); err != nil {
			handedOver.Store(false)
			return err
		}
		return nil
	}
}

// restartGate picks the POST /api/admin/restart trigger: tableflip handover
// where an upgrader exists (unix, unchanged), else the Windows spawn-and-wait.
func restartGate(upg Upgrader, daemonMode bool, shutdown func()) func() error {
	return restartGateSpawn(runtime.GOOS, upg, daemonMode, shutdown, spawnRestartSuccessor)
}

// restartGateSpawn is restartGate with the platform and spawn seam injected:
// linux tests exercise the windows decision through the goos parameter
// without faking the OS. An upgrader wins wherever one exists; the gap
// (unix without upgrader, any TUI mode) and the no-shutdown wiring keep
// nil — the same 501 surface as before.
func restartGateSpawn(goos string, upg Upgrader, daemonMode bool, shutdown func(), spawn func() error) func() error {
	if upg != nil {
		return upgradeGate(upg, daemonMode)
	}
	if goos != "windows" || !daemonMode || shutdown == nil {
		return nil
	}
	return func() error {
		if err := spawn(); err != nil {
			return err // successor never spawned: keep serving, phase=failed surfaces on GET
		}
		shutdown()
		return nil
	}
}

// newUpgraderFn is the constructor seam for tests that need Start's
// upgrader-less platform state: newUpgrader returns nil only on unsupported
// platforms (the Windows restart-successor path), which no Linux test can
// produce with the real constructor.
var newUpgraderFn = newUpgrader

// newUpgrader returns nil on unsupported platforms/errors: the daemon then
// takes the plain-listener path and the restart endpoint reports 501.
// Re-exec must resolve the CURRENT binary path — `make build` atomically
// renames a new binary over the old one, and argv[0] may be relative or a
// PATH lookup — so pin argv[0] to os.Executable() before any Upgrade runs
// (tableflip reads os.Args[0] at upgrade time).
func newUpgrader() Upgrader {
	// Supervised daemons never tableflip: the app orchestrates REUSEPORT
	// overlaps instead (an upgraded tableflip child is an orphan grandchild
	// the Android phantom killer targets).
	if supervisedMode() {
		unsetTableflipEnv()
		return nil
	}
	// The marker must not reach tableflip.New unless this process really is an
	// upgraded child, because reading it is destructive: newParent wraps fd 3 and
	// fd 4 — hard-coded as the handover pipes — with os.NewFile before checking
	// anything else, and a process that only inherited the marker in its
	// environment hands it whatever it holds at those numbers. What sits there is
	// build-dependent — in this build typically netpoll's eventpoll and eventfd,
	// and a plain test binary was measured with a hole at 3 — and either way the
	// *os.File finalizers close the descriptor once the failed New is collected:
	// that does not merely report a wrong HasParent() but takes the process down
	// (`epollwait on fd 4 failed with 9`), leaves every later socket call with
	// EBADF, and over a hole hands whatever the process next allocates at that
	// number to a stale finalizer.
	if !tableflipHandoverFdsArePipes() {
		unsetTableflipEnv()
	}
	if exe, err := os.Executable(); err == nil {
		os.Args[0] = exe
	}
	u, err := tableflip.New(tableflip.Options{})
	// The post-New scrub is a separate concern and cannot replace the guard
	// above: a genuine handover leaves that guard untouched, and without this call
	// the marker is inherited by every shell and tool process the daemon spawns.
	unsetTableflipEnv()
	if err != nil {
		slog.Warn("upgrade: disabled", "error", err)
		return nil
	}
	return u
}

// tableflipEnvPrefix namespaces tableflip's handover marker
// (TABLEFLIP_HAS_PARENT_7DIU3). The exact name is an unexported constant in
// the library, so match the prefix instead of hard-coding a name that can
// change underneath us.
const tableflipEnvPrefix = "TABLEFLIP_"

// tableflipEnvNames lists this process's tableflip environment entries by
// name — the marker list the scrub below removes.
func tableflipEnvNames() []string {
	var names []string
	for _, kv := range os.Environ() {
		if name, _, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, tableflipEnvPrefix) {
			names = append(names, name)
		}
	}
	return names
}

// unsetTableflipEnv drops tableflip's handover marker from this process's
// environment.
//
// It is safe to call at any point after this process's own HasParent() has been
// decided, for two reasons: the parent New records is fixed during construction
// rather than something re-read later, and the next Upgrade rebuilds the child's
// environment from scratch — tableflip filters any stale marker out of
// os.Environ() before appending a fresh one, so a scrubbed parent still hands
// over correctly.
//
// What is NOT safe is relying on this call alone: it runs after New, so it cannot
// undo the descriptors New already wrapped. See the guard in newUpgrader.
func unsetTableflipEnv() {
	for _, name := range tableflipEnvNames() {
		_ = os.Unsetenv(name)
	}
}

// drainTimeout bounds graceful drain after a handover; retunable.
const drainTimeout = 3 * time.Second

// handedOver flips as soon as this process has handed its listener to
// the upgraded child. From that moment the child owns the PID file (it
// rewrote the file during boot), so the parent's SIGINT/SIGTERM handler
// must skip pidCleanup — deleting the file here would orphan the new
// process's liveness guard.
var handedOver atomic.Bool

// osExit is the seam tests intercept to observe pre-exit state: os.Exit
// skips defers, so any pre-death work must sit between the drain and this
// call (deliberately nothing today — see the skip-close note at the exit).
var osExit = os.Exit

// dreamJoinTimeout bounds the wait for the dream timer goroutine after
// dreamCancel: RunDreamTimer only checks ctx between ticks, so a mid-tick
// dream Query outlives the cancel; the join lets its final persist commit
// before process death (the handover exit never closes the store, so an
// interrupted commit is lost whole, never half-applied). A dream Query can
// legitimately run minutes, so past this bound we exit under it rather
// than stall the upgrade.
var dreamJoinTimeout = 3 * time.Second

// watchUpgradeExit drains this process after it handed its listener to the
// upgraded child. Order matters: the 1012 close frame must reach the
// browser BEFORE teardown begins. The PID file is deliberately NOT
// removed: the child rewrote it during boot and now owns it. The store is
// deliberately NOT closed either — crash semantics; see the comment at the
// exit below. (The store param stays unused on purpose: the red-check —
// reintroducing Close here — stays a one-line diff at this seam.)
// mcpClose tears down the MCP registry's process trees: this parent's
// os.Exit skips Instance.Cleanup, so without it the handover orphans every
// stdio server tree (the child builds its own registry; this one's children
// are no one's to reap). servicesClose stops the managed service processes
// for the same reason: the child builds its own Manager, and this one's
// children — an Open Connector holding its data dir — would be no one's to stop.
func watchUpgradeExit(upg Upgrader, srv *http.Server, wc *wui.WUIConnector, dreamCancel context.CancelFunc, dreamDone <-chan struct{}, store *short.Store, servicesClose, mcpClose func()) {
	<-upg.Exit()
	handedOver.Store(true)
	slog.Info("upgrade: replacement is serving, parent stepping down")
	if dreamCancel != nil {
		dreamCancel()
	}
	if dreamDone != nil {
		select {
		case <-dreamDone:
		case <-time.After(dreamJoinTimeout):
			slog.Warn("upgrade exit: dream timer still running; exiting under it (in-flight persist lost whole)")
		}
	}
	if wc != nil {
		wc.CloseForUpgrade()
	}
	// srv.Close() hard-cuts in-flight responses and Go's HTTP transport does
	// NOT retry a partially received response — the continuous e2e probe
	// (and real browser requests) would see sporadic failures. Shutdown
	// stops accepting immediately and lets active requests finish; hijacked
	// connections (the device WS) are not tracked by Shutdown, so the Close
	// fallback reaps them once the timeout elapses.
	ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
	}
	cancel()
	// Services close after the HTTP drain: in-flight requests may still use
	// the console proxy or the service's MCP server.
	if servicesClose != nil {
		servicesClose()
	}
	// Registry close after the HTTP drain: teardown kills the stdio server
	// trees, and in-flight requests that depended on MCP tools must have
	// finished first.
	if mcpClose != nil {
		mcpClose()
	}
	// Deliberately NOT closing the store here: the upgraded child opened
	// the same database before this parent's upg.Exit() fired, so a Close
	// would checkpoint and DELETE the -wal/-shm out from under its live
	// connections — the child's commits would then append to an unlinked
	// ghost wal, returning nil while losing rows. Committed frames are
	// durable on disk and the child folds them in via its own checkpoint;
	// normal exits keep the Close in Instance.Cleanup where no successor
	// is attached.
	osExit(0)
}
