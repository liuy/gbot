// host.spawn: a plugin protocol module's handle on a child process, with
// Node child_process.spawn's shape (Promise<Proc>, Buffer payloads). Two
// transports behind one Proc: a pty (interactive shells) or plain pipes.
package plugins

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aymanbagabas/go-pty"
	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/buffer"

	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/tool/bash"
	"github.com/liuy/gbot/pkg/utils/proc"
)

const (
	spawnChunkSize = 4096
	defaultCols    = 80
	defaultRows    = 24
	// spawnMaxDim: go-pty's unix Resize truncates to uint16 and ConPTY's to
	// int16, so past the smaller bound the kernel silently gets a wrapped
	// size instead of an error.
	spawnMaxDim = 32767
	termEnv     = "TERM=xterm-256color"
)

var (
	drainGrace        = 500 * time.Millisecond
	spawnPTYNew       = func() (pty.Pty, error) { return pty.New() }
	spawnPipe         = os.Pipe
	spawnPTYSupported = detectSpawnPTY()
	spawnShellCommand = bash.ShellCommand
	errRunnerClosed   = errors.New("spawn: runner closed")
	errResizePositive = errors.New("spawn: resize requires positive integer cols and rows")
	errResizeMax      = errors.New("spawn: resize requires cols and rows <= 32767")
)

// detectSpawnPTY probes once at package load whether a pty can be opened
// here (no /dev/ptmx on some Android builds); a pty:true request then
// silently degrades to pipes and the module sees proc.pty === false.
func detectSpawnPTY() bool {
	p, err := spawnPTYNew()
	if err != nil {
		slog.Warn("plugins: pty unavailable, host.spawn falls back to pipes", "err", err)
		return false
	}
	_ = p.Close()
	return true
}

// withTerm is the environment of a pty child. The terminal at the other
// end of the pty is whatever renders it (xterm.js in the card), so the
// daemon's own TERM describes a terminal the child does not have: a daemon
// started inside tmux passes tmux-256color down, and top or vim in the pty
// then look for a terminfo entry that does not fit. TERM is therefore always
// ours unless the caller's env names one — that is the caller's statement
// about the render side. A nil env inherits everything else.
func withTerm(env []string) []string {
	if env == nil {
		env = os.Environ()
	} else {
		for _, kv := range env {
			if strings.HasPrefix(kv, "TERM=") {
				return env
			}
		}
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, "TERM=") {
			out = append(out, kv)
		}
	}
	return append(out, termEnv)
}

func exitCodeFromWait(waitErr error) int {
	if waitErr == nil {
		return 0
	}
	exitErr, ok := waitErr.(*exec.ExitError)
	if !ok {
		return -1
	}
	ws := exitErr.Sys().(syscall.WaitStatus)
	if !ws.Signaled() {
		return ws.ExitStatus()
	}
	sig := ws.Signal()
	switch sig {
	case syscall.SIGKILL:
		return 137
	case syscall.SIGTERM:
		return 143
	default:
		return 128 + int(sig)
	}
}

// positiveDim validates a resize() argument: a whole number in (0, max].
func positiveDim(v goja.Value) (int, error) {
	if jsTypeOf(v) != "number" {
		return 0, errResizePositive
	}
	f := v.ToFloat()
	if f != math.Trunc(f) || f <= 0 {
		return 0, errResizePositive
	}
	if f > spawnMaxDim {
		return 0, errResizeMax
	}
	return int(f), nil
}

type spawnOpts struct {
	cmd        string
	args       []string
	cwd        string
	env        []string // nil = inherit; non-nil, even empty, replaces
	pty        bool
	cols, rows int
}

func nullish(v goja.Value) bool {
	return v == nil || goja.IsUndefined(v) || goja.IsNull(v)
}

// parseSpawnOpts is strict on purpose: a wrong type is a module bug its
// author should see, never a value to coerce. Optional fields left
// undefined/null take their default. An error returns nothing but the zero
// opts: callers reject and never read a half-parsed value.
func parseSpawnOpts(vm *goja.Runtime, v goja.Value) (spawnOpts, error) {
	// Covers undefined, null and every non-object: none of them is a
	// *goja.Object, and jsTypeOf names the type for the message.
	obj, ok := v.(*goja.Object)
	if !ok {
		return spawnOpts{}, fmt.Errorf("spawn: opts must be an object, got %s", jsTypeOf(v))
	}
	var o spawnOpts
	cmdV := obj.Get("cmd")
	if jsTypeOf(cmdV) != "string" || cmdV.String() == "" {
		return spawnOpts{}, errors.New("spawn: cmd must be a non-empty string")
	}
	o.cmd = cmdV.String()

	if argsV := obj.Get("args"); !nullish(argsV) {
		arr, ok := argsV.(*goja.Object)
		if !ok || arr.ClassName() != "Array" {
			return spawnOpts{}, errors.New("spawn: args must be an array of strings")
		}
		n := arr.Get("length").ToInteger()
		for i := range n {
			ev := arr.Get(strconv.FormatInt(i, 10))
			if jsTypeOf(ev) != "string" {
				return spawnOpts{}, errors.New("spawn: args must be an array of strings")
			}
			o.args = append(o.args, ev.String())
		}
	}

	if envV := obj.Get("env"); !nullish(envV) {
		// "object" excludes functions and arrays' element type alike; only
		// a non-callable *goja.Object classifies as one, so the assertion
		// below cannot fail.
		if jsTypeOf(envV) != "object" {
			return spawnOpts{}, errors.New("spawn: env must be an object")
		}
		envObj := envV.(*goja.Object)
		keys := envObj.Keys()
		// A non-nil slice even for {}: nil would mean "inherit".
		o.env = make([]string, 0, len(keys))
		for _, k := range keys {
			val := envObj.Get(k)
			if jsTypeOf(val) != "string" {
				return spawnOpts{}, fmt.Errorf("spawn: env value for %q must be a string, got %s", k, jsTypeOf(val))
			}
			o.env = append(o.env, k+"="+val.String())
		}
	}

	if cwdV := obj.Get("cwd"); !nullish(cwdV) {
		if jsTypeOf(cwdV) != "string" {
			return spawnOpts{}, fmt.Errorf("spawn: cwd must be a string, got %s", jsTypeOf(cwdV))
		}
		o.cwd = cwdV.String()
	}

	if ptyV := obj.Get("pty"); !nullish(ptyV) {
		if jsTypeOf(ptyV) != "boolean" {
			return spawnOpts{}, errors.New("spawn: pty must be a boolean")
		}
		o.pty = ptyV.ToBoolean()
	}

	// cols/rows may be 0 (meaning "default"), unlike resize()'s arguments.
	dim := func(name string, dv goja.Value) (int, error) {
		if nullish(dv) {
			return 0, nil
		}
		if jsTypeOf(dv) != "number" {
			return 0, fmt.Errorf("spawn: %s must be a non-negative integer <= %d", name, spawnMaxDim)
		}
		f := dv.ToFloat()
		if f != math.Trunc(f) || f < 0 || f > spawnMaxDim {
			return 0, fmt.Errorf("spawn: %s must be a non-negative integer <= %d", name, spawnMaxDim)
		}
		return int(f), nil
	}
	cols, err := dim("cols", obj.Get("cols"))
	if err != nil {
		return spawnOpts{}, err
	}
	rows, err := dim("rows", obj.Get("rows"))
	if err != nil {
		return spawnOpts{}, err
	}
	o.cols, o.rows = cols, rows
	return o, nil
}

// procWaiter is the one thing both spawn paths share: something Wait-able
// that reaps the child. *pty.Cmd and *exec.Cmd both fit.
type procWaiter interface{ Wait() error }

// hostProc is one spawned process. Lock order: r.mu (runner) and p.mu are
// never held together — trackProc/closeProcs release r.mu before calling
// into p, and close() releases p.mu before untrackProc takes r.mu.
type hostProc struct {
	runner *ProtocolRunner
	pid    int
	pty    pty.Pty        // nil on the pipe path
	rd     io.Reader      // the pty or outR — the pump's only source
	stdin  io.WriteCloser // pipe path write end; nil on the pty path
	outR   *os.File       // pipe path read end; nil on the pty path
	cmd    procWaiter
	isPTY  bool

	closedCh  chan struct{} // closed by close(); the pump's escape while waiting for its ack
	settledCh chan struct{} // closed once the module's handle resolved — its .then has run
	drained   chan struct{} // closed when the pump exits
	closeOnce sync.Once
	drainOnce sync.Once
	dataOnce  sync.Once
	wmu       sync.Mutex // serializes write

	mu         sync.Mutex
	pumpState  int // 0 not started / 1 running / 2 done
	dataCB     goja.Callable
	exitCB     goja.Callable
	exitCode   int
	exitedFlag bool
	closed     bool
}

func newHostProc(r *ProtocolRunner, pid int, cmd procWaiter) *hostProc {
	return &hostProc{runner: r, pid: pid, cmd: cmd, closedCh: make(chan struct{}), settledCh: make(chan struct{}), drained: make(chan struct{})}
}

func (r *ProtocolRunner) spawnGo(opts spawnOpts) (*hostProc, error) {
	// Reject a dead runner before any allocation: fork-then-check forked a
	// real process and killed it per spawn, and under load the fork itself
	// could fail (EPERM) surfacing a fork error instead of errRunnerClosed.
	// trackProc keeps its own check as the backstop for a Close racing the
	// spawn.
	r.mu.Lock()
	dead := r.dead
	r.mu.Unlock()
	if dead {
		return nil, errRunnerClosed
	}
	// A bare "bash" is "the shell gbot runs commands with", not a PATH
	// lookup: the per-user Windows install keeps its bundled bash off PATH,
	// and only the Bash tool's resolver knows where it is.
	if opts.cmd == "bash" {
		opts.cmd = spawnShellCommand()
	}
	if opts.pty && spawnPTYSupported {
		return r.spawnPTY(opts)
	}
	return r.spawnPipes(opts)
}

func (r *ProtocolRunner) spawnPTY(opts spawnOpts) (*hostProc, error) {
	pt, err := spawnPTYNew()
	if err != nil {
		return nil, fmt.Errorf("spawn: open pty: %w", err)
	}
	cols, rows := opts.cols, opts.rows
	if cols == 0 {
		cols = defaultCols
	}
	if rows == 0 {
		rows = defaultRows
	}
	if err := pt.Resize(cols, rows); err != nil {
		_ = pt.Close()
		return nil, fmt.Errorf("spawn: resize: %w", err)
	}
	cmd := pt.Command(opts.cmd, opts.args...)
	cmd.Dir = opts.cwd
	cmd.Env = withTerm(opts.env)
	if err := cmd.Start(); err != nil {
		// New() allocated both ends; nothing else owns them yet.
		_ = pt.Close()
		return nil, fmt.Errorf("spawn: %w", err)
	}
	closeSlaveAfterStart(pt)
	p := newHostProc(r, cmd.Process.Pid, cmd)
	p.pty, p.rd, p.isPTY = pt, pt, true
	tracked := r.trackProc(p)
	// Unconditional, dead branch included: trackProc just killed that
	// process and only Wait reaps it. Started after trackProc on purpose —
	// a process that exits at once must not have its close()→untrackProc
	// run before trackProc inserts it, or it stays in the map forever.
	go p.waitExit()
	if !tracked {
		return nil, errRunnerClosed
	}
	return p, nil
}

func (r *ProtocolRunner) spawnPipes(opts spawnOpts) (*hostProc, error) {
	stdinR, stdinW, err := spawnPipe()
	if err != nil {
		return nil, fmt.Errorf("spawn: pipe: %w", err)
	}
	outR, outW, err := spawnPipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return nil, fmt.Errorf("spawn: pipe: %w", err)
	}
	cmd := exec.Command(opts.cmd, opts.args...)
	cmd.Dir = opts.cwd
	// nil inherits (exec's rule); an empty object is an explicit empty
	// environment; a non-empty object overlays the inherited base key by
	// key — a module setting one variable must not orphan HOME/PATH. No
	// TERM here — nothing has a terminal to render.
	switch {
	case opts.env == nil:
		cmd.Env = os.Environ()
	case len(opts.env) == 0:
		cmd.Env = opts.env
	default:
		cmd.Env = mergeEnv(os.Environ(), opts.env)
	}
	// pid == pgid is what lets killGroup(-pid) reach the whole tree.
	mcp.SetProcessGroup(cmd)
	// crash-orphan backstop: if this process dies without teardown, the kernel kills the server
	mcp.SetPdeathsig(cmd)
	// Pipes-only child under the windowsgui parent: without CREATE_NO_WINDOW
	// it allocates a console that stays up for its lifetime. The pty path
	// (ConPTY) must not carry the flag, so it is set here and not in a
	// shared hook.
	proc.HideWindow(cmd)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdinR, outW, outW
	if err := cmd.Start(); err != nil {
		// exec.Cmd closes only the pipes it created itself, not *os.Files
		// handed to it.
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return nil, fmt.Errorf("spawn: %w", err)
	}
	// The parent's copies of the child's ends must go or outR never sees EOF.
	_ = stdinR.Close()
	_ = outW.Close()
	p := newHostProc(r, cmd.Process.Pid, cmd)
	p.stdin, p.rd, p.outR = stdinW, outR, outR
	tracked := r.trackProc(p)
	go p.waitExit()
	if !tracked {
		return nil, errRunnerClosed
	}
	return p, nil
}

func (r *ProtocolRunner) trackProc(p *hostProc) bool {
	r.mu.Lock()
	if r.dead {
		r.mu.Unlock()
		// close() ends in untrackProc, which takes r.mu — calling it under
		// the lock would deadlock. Synchronous rather than `go` as with
		// trackConn: neither call blocks, and a test polling for the kill
		// then sees a deterministic state.
		p.kill()
		p.close()
		return false
	}
	r.procs[p] = struct{}{}
	r.mu.Unlock()
	return true
}

func (r *ProtocolRunner) untrackProc(p *hostProc) {
	r.mu.Lock()
	delete(r.procs, p)
	r.mu.Unlock()
}

// closeProcs kills every tracked process. Must not hold r.mu when called:
// it sets dead here so a trackProc racing behind it closes on the spot.
func (r *ProtocolRunner) closeProcs() {
	r.mu.Lock()
	r.dead = true
	set := r.procs
	r.procs = make(map[*hostProc]struct{})
	r.mu.Unlock()
	for p := range set {
		p.kill()
		p.close()
	}
}

func (r *ProtocolRunner) spawnFunc(vm *goja.Runtime) func(goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		promise, resolve, reject := vm.NewPromise()
		opts, err := parseSpawnOpts(vm, call.Argument(0))
		if err != nil {
			// Already on the loop, so rejecting in place is safe (as fetch).
			_ = reject(vm.NewTypeError(err.Error()))
			return vm.ToValue(promise)
		}
		go func() {
			p, err := r.spawnGo(opts)
			// The return value is deliberately unchecked: a dropped job can
			// only follow Terminate, and Close() marks the runner dead before
			// that, so the proc was killed by closeProcs or by trackProc.
			r.loop.RunOnLoop(func(vm *goja.Runtime) {
				if err != nil {
					// settledCh stays open: a Start failure left no proc to wait
					// on, and the one other reject (dead runner) comes after
					// close(), whose closedCh is waitExit's other way out.
					_ = reject(vm.NewTypeError(err.Error()))
					return
				}
				_ = resolve(r.procObject(vm, p))
				// A goja Callable drains promise jobs before returning, so
				// the module's .then — and any onData it registered — has
				// run by here; waitExit waits on this before it decides
				// nobody is listening.
				close(p.settledCh)
			})
		}()
		return vm.ToValue(promise)
	}
}

func (r *ProtocolRunner) procObject(vm *goja.Runtime, p *hostProc) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set("pid", p.pid)
	_ = obj.Set("pty", p.isPTY)
	_ = obj.Set("write", func(call goja.FunctionCall) goja.Value {
		arg := call.Argument(0)
		if goja.IsUndefined(arg) || goja.IsNull(arg) {
			panic(vm.NewTypeError("spawn: write requires data"))
		}
		if err := p.write(buffer.Bytes(vm, arg)); err != nil {
			panic(vm.NewTypeError(err.Error()))
		}
		return goja.Undefined()
	})
	_ = obj.Set("onData", func(call goja.FunctionCall) goja.Value {
		if fn, ok := goja.AssertFunction(call.Argument(0)); ok {
			p.mu.Lock()
			p.dataCB = fn
			p.mu.Unlock()
			// Node stream semantics: nothing is read until someone listens.
			p.startPump()
		}
		return goja.Undefined()
	})
	_ = obj.Set("onExit", func(call goja.FunctionCall) goja.Value {
		if fn, ok := goja.AssertFunction(call.Argument(0)); ok {
			p.mu.Lock()
			exited, code := p.exitedFlag, p.exitCode
			if !exited {
				p.exitCB = fn
			}
			p.mu.Unlock()
			// Already exited: deliver now and keep nothing, or the emitExit
			// job already queued would deliver a second time.
			if exited {
				_, _ = fn(goja.Undefined(), vm.ToValue(code))
			}
		}
		return goja.Undefined()
	})
	_ = obj.Set("resize", func(call goja.FunctionCall) goja.Value {
		cols, err := positiveDim(call.Argument(0))
		if err != nil {
			panic(vm.NewTypeError(err.Error()))
		}
		rows, err := positiveDim(call.Argument(1))
		if err != nil {
			panic(vm.NewTypeError(err.Error()))
		}
		if !p.isPTY {
			return vm.ToValue(false)
		}
		if err := p.pty.Resize(cols, rows); err != nil {
			panic(vm.NewTypeError("spawn: resize: " + err.Error()))
		}
		return vm.ToValue(true)
	})
	_ = obj.Set("kill", func(call goja.FunctionCall) goja.Value {
		p.kill()
		return goja.Undefined()
	})
	return obj
}

func (p *hostProc) write(b []byte) error {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return errors.New("spawn: closed")
	}
	var w io.Writer = p.stdin
	if p.isPTY {
		w = p.pty
	}
	if _, err := w.Write(b); err != nil {
		return fmt.Errorf("spawn: write: %w", err)
	}
	return nil
}

func (p *hostProc) startPump() {
	p.dataOnce.Do(func() {
		p.setPumpRunning()
		go p.pump()
	})
}

// pump reads output into the loop one chunk at a time, waiting for each
// chunk's job to finish before reading on.
func (p *hostProc) pump() {
	defer p.setPumpDone()
	buf := make([]byte, spawnChunkSize)
	for {
		n, err := p.rd.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			done := make(chan struct{})
			// Per-chunk ack: the loop job's channel send blocks on a slow
			// client, and an unacked pump would pile unbounded reads into the
			// loop queue — drowning the very onClose/kill jobs that stop it.
			if !p.runner.loop.RunOnLoop(func(vm *goja.Runtime) {
				defer close(done)
				if cb := p.dataCallback(); cb != nil {
					_, _ = cb(goja.Undefined(), buffer.WrapBytes(vm, chunk))
				}
			}) {
				return // loop terminated: the job never ran, done never closes
			}
			select {
			case <-done:
			case <-p.closedCh:
				// After StopNoWait queued jobs are dropped silently while
				// RunOnLoop still answers true; close() is the only way out.
				return
			}
		}
		if err != nil {
			return // EOF, EIO after the slave closed, or closed underneath us
		}
	}
}

// waitExit reaps the process, clears what outlived it, lets the pump drain
// and reports the exit to the module.
func (p *hostProc) waitExit() {
	code := exitCodeFromWait(p.cmd.Wait())
	// Wait reaped the leader (pid == pgid), so the group kill now hits only
	// members that outlived it, and the pty session kill the rest of what
	// still holds the slave — above all a job-control background job in a
	// group of its own (pgid != leader), a HUP-ignoring child in the leader's
	// group being the rarer case — without whose death the master never sees
	// EOF. ESRCH = empty. The pipe path's child sits in the daemon's own
	// session (Setpgid makes a group, not a session): nothing of its own to
	// sweep.
	p.kill()
	if p.isPTY {
		killSession(p)
	}
	// Judge "nobody is listening" only once the module had its handle: a
	// process that exits at once must not have its output closed off before
	// the .then callback could attach onData. A dropped job (loop stopped)
	// never settles; close() then ends the wait.
	select {
	case <-p.settledCh:
	case <-p.closedCh:
	}
	if p.pumpRunning() {
		select {
		case <-p.drained:
		case <-time.After(drainGrace):
			// Unix: the kills above freed the slave and EOF lands at once.
			// ConPTY never EOFs, so every exit sits out the whole grace and
			// this close may clip the tail — the bash package's trade too.
			p.close()
			// Bounded: the pty master is a blocking fd (creack/pty's ioctls
			// go through Fd(), which switches it out of non-blocking mode),
			// so Close() cannot interrupt a read already parked in read(2)
			// and the pump goroutine stays with whoever still holds the
			// slave: a setsid escapee in a session of its own, or any orphan
			// on a host whose process table cannot be read. It dies with that
			// process; the exit is reported regardless.
			select {
			case <-p.drained:
			case <-time.After(drainGrace):
			}
		}
	}
	p.close()
	// Flag only after close(): a .then that lands after this point replays
	// the exit from here, and must find the proc already untracked.
	p.mu.Lock()
	p.exitCode, p.exitedFlag = code, true
	p.mu.Unlock()
	p.emitExit()
}

func (p *hostProc) emitExit() {
	p.runner.loop.RunOnLoop(func(vm *goja.Runtime) {
		cb, code := p.exitCallback()
		if cb != nil {
			_, _ = cb(goja.Undefined(), vm.ToValue(code))
		}
	})
}

// kill ends the leader's process group and nothing more: the session sweep
// (killSession) reads the process table, so it lives in waitExit, the one
// goroutine every spawn has — not on the plugin loop behind JS kill(), nor
// under closeProcs on the close path.
func (p *hostProc) kill() {
	killGroup(p.pid)
}

// close releases the fds and the map slot exactly once: go-pty's Close is
// not idempotent on either platform, so the Once is the only guard. Callers
// must not hold r.mu (untrackProc takes it); p.mu is released first too.
func (p *hostProc) close() {
	p.closeOnce.Do(func() {
		close(p.closedCh)
		if p.pty != nil {
			_ = p.pty.Close()
		}
		if p.outR != nil {
			_ = p.outR.Close()
		}
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		p.mu.Lock()
		p.closed = true
		p.mu.Unlock()
		p.runner.untrackProc(p)
	})
}

func (p *hostProc) dataCallback() goja.Callable {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dataCB
}

func (p *hostProc) exitCallback() (goja.Callable, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exitCB, p.exitCode
}

func (p *hostProc) pumpRunning() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pumpState == 1
}

func (p *hostProc) setPumpRunning() {
	p.mu.Lock()
	p.pumpState = 1
	p.mu.Unlock()
}

func (p *hostProc) setPumpDone() {
	p.drainOnce.Do(func() {
		p.mu.Lock()
		p.pumpState = 2
		p.mu.Unlock()
		close(p.drained)
	})
}
