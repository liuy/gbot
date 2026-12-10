package repl

import (
	"context"
	"fmt"
	"sync"

	"github.com/dop251/goja"
	"github.com/liuy/gbot/pkg/cua/router"
)

// cua.go is the injection seam for the `cua` global: the daemon boots the
// in-process engine mount (pkg/app cua_mount) and hands the host over here;
// every session created afterwards installs the object graph on its VM. A
// nil host (mount failed, or a library/test build without a daemon) means
// no global at all — the repl must not promise a desktop it cannot reach.

var (
	cuaHostMu sync.RWMutex
	cuaHost   *router.Host
)

// SetCuaHost injects the daemon-lifetime host. Call once at boot; later
// calls swap the host for sessions created afterwards (existing sessions
// keep their installed graph).
func SetCuaHost(h *router.Host) {
	cuaHostMu.Lock()
	defer cuaHostMu.Unlock()
	cuaHost = h
}

func currentCuaHost() *router.Host {
	cuaHostMu.RLock()
	defer cuaHostMu.RUnlock()
	return cuaHost
}

// installCuaGlobal registers the `cua` object graph on a fresh VM. Runs on
// the loop goroutine (registerGlobals). The ctx fn hands each call the
// current Execute's context — its deadline and image sink ride along. The
// interrupt reporter receives caller-driven VM interrupts (Close, terminate)
// probed after a blocking native returns, and writes them into the run's
// output buffer, so an interrupted in-flight call surfaces like any other
// interrupt instead of returning empty output — a timer-callback frame
// discards the InterruptedError at the eventloop's callback boundary, so the
// probe is the only witness in that shape. Runs under the same Execute lock
// that owns the buffer, on the loop goroutine.
func (s *Session) installCuaGlobal(vm *goja.Runtime) {
	h := currentCuaHost()
	if h == nil {
		return
	}
	h.Install(vm, func() context.Context { return s.ctx }, func(reason string) {
		if s.currentBuf != nil {
			fmt.Fprintf(s.currentBuf, "[JS Error] %s\n", reason)
		}
	})
}
