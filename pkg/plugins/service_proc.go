package plugins

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/utils/proc"
)

// serviceProc is one managed service process spawned by this Manager.
type serviceProc struct {
	cmd       *exec.Cmd
	pid       int
	port      int
	startedAt time.Time
	log       *cappedLog
	done      chan struct{} // closed by wait(); the process is reaped by then
	exitErr   error         // written before done closes, read after
	mu        sync.Mutex
	exited    bool
}

// startServiceProc spawns binPath with args, env and cwd, both output streams
// on the log file, stdin the null device, in its own process group, hidden on
// Windows. The child gets the log file descriptor itself, not a pipe with a
// daemon-side copier: a daemon that dies without cleanup must leave the
// service writing its log on its own — a pipe would tie every later output
// line to the dying daemon's fd table, and registration could never re-wire
// another process's stdout. Stdout and Stderr being the same *os.File makes
// exec give both streams that one descriptor, so the child's own write order
// is preserved. orphanKill gates the Pdeathsig backstop: detach serves must
// survive a graceful restart (e440ddb4), and Pdeathsig fires on parent death
// by any means, so only managed services get it.
// orphanKillFor reports whether a spawn must die with the daemon: managed
// services do, detach services survive daemon death by design (the e440ddb4
// guarantee), so their spawns never take the Pdeathsig backstop.
func orphanKillFor(spec *ServiceSpec) bool {
	return spec.Lifecycle != lifecycleDetach
}

func startServiceProc(binPath string, args []string, env []string, cwd string, log *cappedLog, orphanKill bool) (*serviceProc, error) {
	cmd := exec.Command(binPath, args...)
	cmd.Dir = cwd
	cmd.Env = mergeEnv(os.Environ(), env)
	mcp.SetProcessGroup(cmd)
	if orphanKill {
		mcp.SetPdeathsig(cmd)
	}
	proc.HideWindow(cmd)
	f := log.file()
	cmd.Stdout = f
	cmd.Stderr = f
	cmd.Stdin = nil
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", binPath, err)
	}
	p := &serviceProc{cmd: cmd, pid: cmd.Process.Pid, port: 0, startedAt: time.Now(), log: log, done: make(chan struct{})}
	go p.wait()
	return p, nil
}

// wait reaps the process and records its exit. The child holds the log
// descriptor itself, so by the time Wait returns nothing is in flight and the
// daemon's copy can close; the file on disk is complete the moment a reader
// sees done closed.
func (p *serviceProc) wait() {
	defer p.log.Close()
	err := p.cmd.Wait()
	p.mu.Lock()
	p.exitErr = err
	p.exited = true
	p.mu.Unlock()
	close(p.done)
}

func (p *serviceProc) alive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.exited
}

// exitStatus is the Wait error's text ("signal: killed", "exit status 1"),
// "exit status 0" for a clean exit, "" while alive.
func (p *serviceProc) exitStatus() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.exited {
		return ""
	}
	if p.exitErr == nil {
		return "exit status 0"
	}
	return p.exitErr.Error()
}

// stopProc terminates the process, waits grace, then hard-kills the group.
// Returns once done is closed. p must be non-nil (callers nil-guard: rows
// outlive their processes); a process that already exited returns as soon as
// its Wait lands. A registered record (no cmd, done never closes) has no Wait
// to await: signal the group by pid and poll the pid itself.
func stopProc(p *serviceProc, grace time.Duration) {
	if p.cmd == nil {
		terminatePIDGroup(p.pid)
		deadline := time.Now().Add(grace)
		for pidAlive(p.pid) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if pidAlive(p.pid) {
			killGroup(p.pid)
			// killGroup's death is asynchronous too: hold until the pid is
			// gone, or a same-port respawn can lose the bind race to the
			// dying pid.
			for pidAlive(p.pid) && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
		}
		return
	}
	if !p.alive() {
		<-p.done
		return
	}
	terminateProc(p.cmd.Process)
	select {
	case <-p.done:
	case <-time.After(grace):
		killGroup(p.cmd.Process.Pid)
		<-p.done
	}
}

// mergeEnv is os.Environ plus the overrides with the overrides winning: the
// base entries an override sets are dropped instead of shadowed, so the child
// sees each key exactly once.
func mergeEnv(base, overrides []string) []string {
	set := make(map[string]bool, len(overrides))
	for _, kv := range overrides {
		key, _, _ := strings.Cut(kv, "=")
		set[key] = true
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")
		if !set[key] {
			out = append(out, kv)
		}
	}
	return append(out, overrides...)
}
