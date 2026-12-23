//go:build !windows && !darwin

// host.spawn tests. Linux-only: they read /proc for fd counts and process
// state, and signal processes directly.

package plugins

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aymanbagabas/go-pty"
	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"

	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/testproc"
	"github.com/liuy/gbot/pkg/transport"
)

func skipWithoutPTY(t *testing.T) {
	t.Helper()
	if !spawnPTYSupported {
		t.Skip("PTY not available")
	}
}

// pollESRCH waits until pid is gone from the kernel table. A zombie still
// answers Kill(pid, 0), so this also proves the process was waited on.
func pollESRCH(t *testing.T, pid int) {
	t.Helper()
	waitReal(t, 3*time.Second, func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH },
		fmt.Sprintf("pid %d to be reaped", pid))
}

// procAlive is "running", not merely "present": a zombie answers
// Kill(pid, 0) too, so the /proc state decides.
func procAlive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	// The state follows "(comm)", and comm may itself contain parens.
	for i := len(b) - 2; i >= 0; i-- {
		if b[i] == ')' {
			return i+2 < len(b) && b[i+2] != 'Z'
		}
	}
	return false
}

// countFDs counts this process's fds whose target starts with prefix.
func countFDs(t *testing.T, prefix string) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("fd counting unavailable: %v", err)
	}
	n := 0
	for _, ent := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", ent.Name()))
		if err != nil {
			continue // the directory's own fd is gone before it can be read
		}
		if strings.HasPrefix(target, prefix) {
			n++
		}
	}
	return n
}

// gatedSink holds the first binary frame so the loop goroutine stays inside
// its send — the shape of a client that stopped reading.
type gatedSink struct {
	testSink
	entered     chan struct{}
	release     chan struct{}
	enterOnce   sync.Once
	releaseOnce sync.Once
}

func (g *gatedSink) SendBinary(frame []byte) {
	g.enterOnce.Do(func() { close(g.entered) })
	<-g.release
	g.testSink.SendBinary(frame)
}

func (g *gatedSink) unblock() {
	g.releaseOnce.Do(func() { close(g.release) })
}

// loadModSink is loadMod with the client sink injected.
func loadModSink(t *testing.T, mod ProtocolModule, sink transport.ClientSink, ts *testSink) *hostEnv {
	t.Helper()
	hub := transport.New()
	runner, err := LoadProtocol(mod, hub)
	if err != nil {
		hub.Close()
		t.Fatal(err)
	}
	id, err := hub.OpenChannel(sink, mod.Plugin)
	if err != nil {
		runner.Close()
		hub.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		runner.Close()
		hub.Close()
	})
	return &hostEnv{runner: runner, hub: hub, sink: ts, id: id}
}

// wantSeq waits for exactly len(wants) frames and checks them in order —
// for replies the module emits back to back, where wantNth's "no more than
// n yet" check would race the next frame's arrival.
func (e *hostEnv) wantSeq(t *testing.T, wants ...string) {
	t.Helper()
	frames := e.sink.waitFrames(len(wants), 3*time.Second)
	if len(frames) != len(wants) {
		t.Fatalf("frames = %q, want exactly %d", frames, len(wants))
	}
	for i, w := range wants {
		f := frames[i]
		if len(f) < 1 || f[0] != e.id {
			t.Fatalf("frame %q must carry channel id %d", f, e.id)
		}
		if got := f[1:]; got != w {
			t.Fatalf("reply %d = %q, want %q", i+1, got, w)
		}
	}
}

// wantLast waits until the newest frame's payload equals want: for modules
// that resend a growing accumulator, so how the kernel chunks the output
// cannot matter.
func (e *hostEnv) wantLast(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second) // REAL-TIME: cross-goroutine loop delivery
	for time.Now().Before(deadline) {           // REAL-TIME
		frames := e.sink.waitFrames(1, 0)
		if len(frames) > 0 {
			last := frames[len(frames)-1]
			if len(last) >= 1 && last[0] == e.id && last[1:] == want {
				return
			}
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
	t.Fatalf("last frame = %q, want %q", e.sink.waitFrames(1, 0), want)
}

func readPidFile(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("pid file %q: %v", b, err)
	}
	return pid
}

// waitRecorder records that Wait returned on the embedded waiter.
type waitRecorder struct {
	procWaiter
	done chan struct{}
	once sync.Once
}

func (w *waitRecorder) Wait() error {
	err := w.procWaiter.Wait()
	w.once.Do(func() { close(w.done) })
	return err
}

// assertHUPIgnoredChildOutlivesPtyLeader is the precondition of the pty
// lingering-child case: started straight through go-pty and reaped WITHOUT a
// group kill, the HUP-ignoring background child must still be running.
// Otherwise that case passes for an implementation that never kills at all.
func assertHUPIgnoredChildOutlivesPtyLeader(t *testing.T) {
	t.Helper()
	skipWithoutPTY(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	pt, err := spawnPTYNew()
	if err != nil {
		t.Fatal(err)
	}
	defer pt.Close()
	cmd := pt.Command("bash", "-c", "trap '' HUP; sleep 30 & echo $! > "+strconv.Quote(pidFile)+"; exit 0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	leader := cmd.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-leader, syscall.SIGKILL) })
	closeSlaveAfterStart(pt)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("probe leader: %v", err)
	}
	child := readPidFile(t, pidFile)
	if !procAlive(child) {
		t.Fatalf("precondition: HUP-ignoring child %d must outlive its pty leader without a group kill", child)
	}
}

// procPgrpSession reads a process's pgrp and session from /proc/<pid>/stat:
// past the comm's closing paren the fields are state, ppid, pgrp, session.
func procPgrpSession(t *testing.T, pid int) (pgrp, sid int) {
	t.Helper()
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		t.Fatalf("/proc/%d/stat: %v", pid, err)
	}
	fields := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:]))
	if len(fields) < 4 {
		t.Fatalf("/proc/%d/stat: %q has no session field", pid, b)
	}
	pgrp, err = strconv.Atoi(fields[2])
	if err != nil {
		t.Fatalf("/proc/%d/stat pgrp %q: %v", pid, fields[2], err)
	}
	sid, err = strconv.Atoi(fields[3])
	if err != nil {
		t.Fatalf("/proc/%d/stat session %q: %v", pid, fields[3], err)
	}
	return pgrp, sid
}

// killPidFileOnCleanup kills the process a pid file names once the file
// exists: a test failing before its own kill would otherwise leave the job
// running. Every job here leads a group of its own, so -pid reaches it.
func killPidFileOnCleanup(t *testing.T, path string) {
	t.Helper()
	t.Cleanup(func() {
		b, err := os.ReadFile(path)
		if err != nil {
			return // the job never started
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	})
}

// assertJobControlBackgroundJobOutlivesPtyLeader is the precondition of the
// job-control case: started straight through go-pty and reaped WITHOUT a
// session kill, a job an interactive bash put in the background must still be
// running, in a group of its own inside the leader's session. Otherwise that
// case passes for an implementation that only kills the group.
func assertJobControlBackgroundJobOutlivesPtyLeader(t *testing.T) {
	t.Helper()
	skipWithoutPTY(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	pt, err := spawnPTYNew()
	if err != nil {
		t.Fatal(err)
	}
	defer pt.Close()
	cmd := pt.Command("bash", "--norc")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	leader := cmd.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-leader, syscall.SIGKILL) })
	closeSlaveAfterStart(pt)
	// One write: bash queues the exit behind the job line.
	if _, err := pt.Write([]byte("sleep 30 & echo $! > " + strconv.Quote(pidFile) + "\nexit\n")); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("probe leader: %v", err)
	}
	child := readPidFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(-child, syscall.SIGKILL) })
	if pgrp, sid := procPgrpSession(t, child); pgrp != child || sid != leader {
		t.Fatalf("precondition: job %d runs in pgrp %d of session %d, want its own group in the leader's session %d", child, pgrp, sid, leader)
	}
	if !procAlive(child) {
		t.Fatalf("precondition: job-control background job %d must outlive its pty leader without a session kill", child)
	}
}

// setsidEscapeCmd is a job that leaves its shell's session while keeping the
// slave (setsid, fds inherited), holds it for hold seconds, and once in the
// session of its own names itself in pidFile; the shell waits for that before
// exiting, so its exit is reaped only once the holder is beyond any session
// sweep's reach — a leader exiting at once would have the group kill catch the
// job before setsid ran. No job control in bash -c, so setsid needs no fork
// and $$ is the sleep's pid.
func setsidEscapeCmd(pidFile, hold string) string {
	q := strconv.Quote(pidFile)
	// The spin is bounded ($SECONDS): a killed test binary, or one failing
	// before the pid file is written whose TempDir cleanup then deletes it,
	// must leave a self-terminating shell behind — an unbounded spin on a
	// vanished file outlives the run for hours (setsid orphan, unreapable).
	return "setsid sh -c 'echo $$ > " + q + "; exec sleep " + hold + "' <&0 >&1 2>&2 & until [ -s " + q + " ] || [ $SECONDS -ge 10 ]; do sleep 0.02; done; exit 0"
}

// assertSetsidChildLeavesPtySession is the precondition of the
// slave-stays-open case: the setsid form really leaves the leader's session
// (so a session sweep cannot reach it) while keeping the slave open.
func assertSetsidChildLeavesPtySession(t *testing.T) {
	t.Helper()
	skipWithoutPTY(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	pt, err := spawnPTYNew()
	if err != nil {
		t.Fatal(err)
	}
	defer pt.Close()
	cmd := pt.Command("bash", "-c", setsidEscapeCmd(pidFile, "30"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	leader := cmd.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-leader, syscall.SIGKILL) })
	closeSlaveAfterStart(pt)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("probe leader: %v", err)
	}
	child := readPidFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(-child, syscall.SIGKILL) })
	if pgrp, sid := procPgrpSession(t, child); pgrp != child || sid != child {
		t.Fatalf("precondition: child %d is in pgrp %d of session %d, want a session of its own", child, pgrp, sid)
	}
	if !procAlive(child) {
		t.Fatalf("precondition: setsid child %d must outlive its pty leader", child)
	}
}

// Every test that writes into a pty follows one handshake so the expected
// bytes are exact: the command turns echo off, prints R, and only then reads.
// The module resends a growing hex accumulator, so later frames' expected
// values are cumulative.

func TestHostSpawnPtyEchoRoundTrip(t *testing.T) {
	skipWithoutPTY(t)
	e := loadWith(t, `
var ch = host.channel()
var acc = ''
var h = null
host.spawn({cmd:'bash',args:['-c','stty -echo; printf R; read x; printf "[%s]" "$x"'],pty:true}).then(function(p) {
  h = p
  p.onData(function(b) { acc += b.toString('hex'); ch.send(acc) })
})
ch.onMessage(function(m) { h.write(m) })
`)
	e.want(t, "52")
	e.send("hi\n")
	e.wantNth(t, 2, "525b68695d")
}

func TestHostSpawnWriteUint8Array(t *testing.T) {
	skipWithoutPTY(t)
	e := loadWith(t, `
var ch = host.channel()
var acc = ''
host.spawn({cmd:'bash',args:['-c','stty -echo; printf R; read x; printf "[%s]" "$x"'],pty:true}).then(function(p) {
  p.onData(function(b) { acc += b.toString('hex'); ch.send(acc) })
  ch.onMessage(function(m) { p.write(new Uint8Array([0x68, 0x69, 0x0a])) })
})
`)
	e.want(t, "52")
	e.send("go")
	e.wantNth(t, 2, "525b68695d")
}

// Bytes that are not UTF-8 must survive as bytes: a string round trip would
// turn each into U+FFFD. The shell exits at once after printing, so this
// also pins that output is not lost to the exit path racing the .then that
// attaches onData.
func TestHostSpawnDataIsBufferNotString(t *testing.T) {
	skipWithoutPTY(t)
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'bash',args:['-c','printf "\\377\\376"'],pty:true}).then(function(p) {
  p.onData(function(b) { ch.send(b.toString('hex') + '|' + (b instanceof Uint8Array) + '|' + b.length) })
})
`)
	e.want(t, "fffe|true|2")
}

func TestHostSpawnPtyExitCodeOnly(t *testing.T) {
	skipWithoutPTY(t)
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'bash',args:['-c','exit 3'],pty:true}).then(function(p) {
  p.onExit(function(c) { ch.send('exit:' + c) })
})
`)
	e.want(t, "exit:3")
	// waitExit closes (and untracks) before it emits, so by the time the
	// module sees the exit the runner holds nothing.
	e.runner.mu.Lock()
	n := len(e.runner.procs)
	e.runner.mu.Unlock()
	if n != 0 {
		t.Fatalf("runner still tracks %d procs after their exit was reported", n)
	}
}

func TestHostSpawnExitReplaysForLateOnExit(t *testing.T) {
	skipWithoutPTY(t)
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'bash',args:['-c','exit 7'],pty:true}).then(function(p) {
  setTimeout(function() { p.onExit(function(c) { ch.send('exit:' + c) }) }, 300)
})
`)
	e.want(t, "exit:7")
	if frames := e.sink.waitFrames(2, 600*time.Millisecond); len(frames) != 1 {
		t.Fatalf("late onExit must be replayed exactly once, frames = %q", frames)
	}
}

func TestHostSpawnKillYields137(t *testing.T) {
	skipWithoutPTY(t)
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'sleep',args:['30'],pty:true}).then(function(p) {
  p.onExit(function(c) { ch.send('exit:' + c) })
  p.kill()
})
`)
	e.want(t, "exit:137")
}

func TestHostSpawnResizeChangesPtySize(t *testing.T) {
	skipWithoutPTY(t)
	e := loadWith(t, `
var ch = host.channel()
var acc = ''
var h = null
host.spawn({cmd:'bash',args:['-c','stty -echo; printf R; read x; printf %s "$(stty size)"'],pty:true}).then(function(p) {
  h = p
  p.onData(function(b) { acc += b.toString('hex'); ch.send(acc) })
})
ch.onMessage(function(m) {
  if (m === 'resize') { ch.send(String(h.resize(120, 40))); return }
  h.write(m)
})
`)
	e.want(t, "52")
	e.send("resize")
	e.wantNth(t, 2, "true")
	e.send("x\n")
	e.wantNth(t, 3, "52343020313230")
}

func TestHostSpawnResizeFalseWithoutPty(t *testing.T) {
	for _, tc := range []struct {
		name string
		pty  string
		want string
	}{{"pipes", "false", "false|false"}, {"pty", "true", "true|true"}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pty == "true" {
				skipWithoutPTY(t)
			}
			e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'sleep',args:['30'],pty:`+tc.pty+`}).then(function(p) {
  ch.send(String(p.pty) + '|' + String(p.resize(100, 50)))
})
`)
			e.want(t, tc.want)
		})
	}
}

func TestHostSpawnResizeValidation(t *testing.T) {
	skipWithoutPTY(t)
	cases := []struct {
		name, call, want string
	}{
		{"zero cols", "p.resize(0, 10)", "spawn: resize requires positive integer cols and rows"},
		{"negative cols", "p.resize(-1, 10)", "spawn: resize requires positive integer cols and rows"},
		{"fractional cols", "p.resize(1.5, 10)", "spawn: resize requires positive integer cols and rows"},
		{"string dims", "p.resize('100', '40')", "spawn: resize requires positive integer cols and rows"},
		{"cols over max", "p.resize(70000, 10)", "spawn: resize requires cols and rows <= 32767"},
		{"rows over max", "p.resize(10, 32768)", "spawn: resize requires cols and rows <= 32767"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'sleep',args:['30'],pty:true}).then(function(p) {
  try { `+tc.call+`; ch.send('no-throw') } catch (e) { ch.send(e.message) }
})
`)
			e.want(t, tc.want)
		})
	}
}

func TestHostSpawnResizeAfterExitThrows(t *testing.T) {
	skipWithoutPTY(t)
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'bash',args:['-c','exit 0'],pty:true}).then(function(p) {
  p.onExit(function(c) { ch.send('exit:' + c) })
  ch.onMessage(function(m) { try { p.resize(100, 50); ch.send('no-throw') } catch (e) { ch.send(e.message) } })
})
`)
	e.want(t, "exit:0")
	e.send("resize")
	e.wantNth(t, 2, "spawn: resize: use of closed file")
}

// The pty child's TERM is the renderer's (xterm.js), never the daemon's
// launch terminal: env:{} replaces the whole environment (the probe must not
// leak through), and an omitted env inherits everything but TERM — a daemon
// started inside tmux carries tmux-256color, which top and vim in the pty
// have no terminfo for.
func TestHostSpawnTERMDefaultsOnPty(t *testing.T) {
	skipWithoutPTY(t)
	t.Setenv("GBOT_SPAWN_PROBE", "inherited")
	t.Setenv("TERM", "tmux-256color")
	for _, tc := range []struct{ name, env, want string }{
		{"env replaces", "env:{},", "xterm-256color=unset"},
		{"env omitted inherits", "", "xterm-256color=inherited"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'bash',args:['-c','printf %s "$TERM=${GBOT_SPAWN_PROBE-unset}"'],`+tc.env+`pty:true}).then(function(p) {
  p.onData(function(b) { ch.send(b.toString('hex')) })
})
`)
			e.want(t, hex.EncodeToString([]byte(tc.want)))
		})
	}
}

// A TERM the caller's env names is kept as is: it is the caller's statement
// about what renders the pty, and outranks the default.
func TestHostSpawnEnvTERMIsKeptOnPty(t *testing.T) {
	skipWithoutPTY(t)
	t.Setenv("GBOT_SPAWN_PROBE", "inherited")
	t.Setenv("TERM", "tmux-256color")
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'bash',args:['-c','printf %s "$TERM=${GBOT_SPAWN_PROBE-unset}"'],env:{TERM:'dumb'},pty:true}).then(function(p) {
  p.onData(function(b) { ch.send(b.toString('hex')) })
})
`)
	e.want(t, hex.EncodeToString([]byte("dumb=unset")))
}

func TestHostSpawnPipesMergeStdoutStderr(t *testing.T) {
	e := loadWith(t, `
var ch = host.channel()
var acc = ''
host.spawn({cmd:'bash',args:['-c','printf out; printf err 1>&2']}).then(function(p) {
  p.onData(function(b) { acc += b.toString('hex'); ch.send(acc) })
})
`)
	e.wantLast(t, hex.EncodeToString([]byte("outerr")))
}

func TestHostSpawnDataBeforeOnDataStillDelivered(t *testing.T) {
	skipWithoutPTY(t)
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'bash',args:['-c','printf early; sleep 1'],pty:true}).then(function(p) {
  setTimeout(function() { p.onData(function(b) { ch.send(b.toString('hex')) }) }, 50)
})
`)
	e.want(t, hex.EncodeToString([]byte("early")))
}

func TestHostSpawnOnDataSecondRegistrationReplaces(t *testing.T) {
	skipWithoutPTY(t)
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'bash',args:['-c','stty -echo; printf hi'],pty:true}).then(function(p) {
  p.onData(function(b) { ch.send('a' + b.toString('hex')) })
  p.onData(function(b) { ch.send('b:' + b.toString('hex')) })
})
`)
	e.want(t, "b:6869")
	if frames := e.sink.waitFrames(2, 300*time.Millisecond); len(frames) != 1 {
		t.Fatalf("only the last onData may fire, frames = %q", frames)
	}
}

// A child left behind by an exited leader must die with it: the group kill
// after Wait. Pipes (Setpgid, no session): the orphan simply survives. Pty:
// the leader is a session leader, so the kernel SIGHUPs its foreground group
// on exit — only a HUP-ignoring child lives to need the kill.
func TestHostSpawnExitWithLingeringChildIsPrompt(t *testing.T) {
	for _, tc := range []struct {
		name, cmd string
		pty       string
	}{
		{"pipes", "sleep 30 & echo $! > %s; exit 0", "false"},
		{"pty", "trap '' HUP; sleep 30 & echo $! > %s; exit 0", "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pty == "true" {
				assertHUPIgnoredChildOutlivesPtyLeader(t)
			}
			pidFile := filepath.Join(t.TempDir(), "pid")
			e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'bash',args:['-c',`+strconv.Quote(fmt.Sprintf(tc.cmd, pidFile))+`],pty:`+tc.pty+`}).then(function(p) {
  p.onData(function() {})
  p.onExit(function(c) { ch.send('exit:' + c) })
})
`)
			e.want(t, "exit:0")
			pollESRCH(t, readPidFile(t, pidFile))
		})
	}
}

// An interactive bash runs each background job in a process group of its own
// (job control) on the pty's slave, still in the leader's session: the group
// kill after Wait misses it, the kernel's exit-time SIGHUP reaches only the
// foreground group, and the slave it holds keeps the master from EOF. The
// exit must sweep the session, and still be reported.
func TestHostSpawnExitKillsJobControlBackgroundJob(t *testing.T) {
	assertJobControlBackgroundJobOutlivesPtyLeader(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	killPidFileOnCleanup(t, pidFile)
	// Spawned from a frame, not at load: the ready reply is sent from .then,
	// and a resolve landing inside the load's job drain would reach the hub
	// before the client bound.
	e := loadWith(t, `
var ch = host.channel()
var h = null
ch.onMessage(function(m) {
  if (!h) {
    host.spawn({cmd:'bash',args:['--norc'],pty:true}).then(function(p) {
      h = p
      p.onData(function() {})
      p.onExit(function(c) { ch.send('exit:' + c) })
      ch.send('ready')
    })
    return
  }
  h.write(m)
})
`)
	e.send("go")
	e.want(t, "ready")
	e.send("sleep 30 & echo $! > " + pidFile + "\nexit\n")
	waitLastPayload(t, e, "exit:0")
	pollESRCH(t, readPidFile(t, pidFile))
}

func TestHostSpawnRejectsMissingBinary(t *testing.T) {
	for _, tc := range []struct {
		name string
		pty  string
	}{{"pipes", "false"}, {"pty", "true"}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pty == "true" {
				skipWithoutPTY(t)
			}
			// Triggered from a frame, not at load: a missing binary rejects
			// within microseconds, so the handler would send while the load
			// is still running — before the hub registration exists.
			e := loadWith(t, `
var ch = host.channel()
ch.onMessage(function() { host.spawn({cmd:'gbot-no-such-bin-xyz', pty:`+tc.pty+`}).then(function(p) { ch.send('resolved') }, function(e) { ch.send('rejected:' + e.message) }) })
`)
			e.send("go")
			frames := e.sink.waitFrames(1, 3*time.Second)
			if len(frames) != 1 {
				t.Fatalf("frames = %q, want exactly 1", frames)
			}
			msg := frames[0][1:]
			if !strings.Contains(msg, "gbot-no-such-bin-xyz") {
				t.Fatalf("reject %q must name the missing binary", msg)
			}
		})
	}
}

// exec's start error names the binary, not the Dir it failed to chdir into
// — the cwd is what the test made unresolvable, the text is Go's.
func TestHostSpawnRejectsMissingCwd(t *testing.T) {
	truePath, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'true', cwd:'/nonexistent-dir-xyz'}).then(function(p) { ch.send('resolved') }, function(e) { ch.send('rejected:' + e.message) })
`)
	e.want(t, "rejected:spawn: fork/exec "+truePath+": no such file or directory")
}

func TestHostSpawnOptsValidation(t *testing.T) {
	cases := []struct{ name, opts, want string }{
		{"undefined", `undefined`, "spawn: opts must be an object, got undefined"},
		{"number", `42`, "spawn: opts must be an object, got number"},
		{"no cmd", `{}`, "spawn: cmd must be a non-empty string"},
		{"empty cmd", `{cmd:''}`, "spawn: cmd must be a non-empty string"},
		{"args string", `{cmd:'x',args:'a'}`, "spawn: args must be an array of strings"},
		{"args object", `{cmd:'x',args:{}}`, "spawn: args must be an array of strings"},
		{"args non-string", `{cmd:'x',args:[1]}`, "spawn: args must be an array of strings"},
		{"env number", `{cmd:'x',env:1}`, "spawn: env must be an object"},
		{"env function", `{cmd:'x',env:function(){}}`, "spawn: env must be an object"},
		{"env value number", `{cmd:'x',env:{A:1}}`, `spawn: env value for "A" must be a string, got number`},
		{"cwd number", `{cmd:'x',cwd:1}`, "spawn: cwd must be a string, got number"},
		{"pty string", `{cmd:'x',pty:'yes'}`, "spawn: pty must be a boolean"},
		{"cols negative", `{cmd:'x',cols:-1}`, "spawn: cols must be a non-negative integer <= 32767"},
		{"cols string", `{cmd:'x',cols:'80'}`, "spawn: cols must be a non-negative integer <= 32767"},
		{"cols fractional", `{cmd:'x',cols:1.5}`, "spawn: cols must be a non-negative integer <= 32767"},
		{"cols too large", `{cmd:'x',cols:70000}`, "spawn: cols must be a non-negative integer <= 32767"},
		{"rows negative", `{cmd:'x',rows:-1}`, "spawn: rows must be a non-negative integer <= 32767"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Triggered from a frame, not at load: a synchronous reject
			// would run the handler before the hub registration exists.
			e := loadWith(t, `
var ch = host.channel()
ch.onMessage(function() { host.spawn(`+tc.opts+`).then(function(p) { ch.send('resolved') }, function(e) { ch.send(e.message) }) })
`)
			e.send("go")
			e.want(t, tc.want)
		})
	}
}

// Every optional field accepts null and undefined alike as "not given".
func TestHostSpawnNullishOptsUseDefaults(t *testing.T) {
	for _, nullish := range []string{"null", "undefined"} {
		t.Run(nullish, func(t *testing.T) {
			// The handle's shape goes out before onExit is registered: true
			// may already be reaped by the time .then runs, and a late
			// onExit delivers at once — the two replies would then swap.
			e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'true',args:`+nullish+`,env:`+nullish+`,cwd:`+nullish+`,pty:`+nullish+`,cols:`+nullish+`,rows:`+nullish+`}).then(function(h) {
  ch.send(String(h.pty) + '|' + String(h.pid > 0))
  h.onExit(function(c) { ch.send('exit:' + c) })
})
`)
			e.wantSeq(t, "false|true", "exit:0")
		})
	}
}

func TestHostSpawnWriteAfterKillThrows(t *testing.T) {
	skipWithoutPTY(t)
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'sleep',args:['30'],pty:true}).then(function(p) {
  p.onExit(function() { try { p.write('x'); ch.send('no-throw') } catch (e) { ch.send(String(e.message)) } })
  p.kill()
})
`)
	e.want(t, "spawn: closed")
}

func TestHostSpawnWriteUndefinedThrows(t *testing.T) {
	for _, v := range []string{"undefined", "null"} {
		t.Run(v, func(t *testing.T) {
			e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'sleep',args:['30']}).then(function(p) { try { p.write(`+v+`); ch.send('no-throw') } catch (e) { ch.send(String(e.message)) } })
`)
			e.want(t, "spawn: write requires data")
		})
	}
}

// The child closes its stdin read end; the parent's next write to the pipe
// is EPIPE. (A pty master accepts writes after its slave is gone.)
func TestHostSpawnWriteToClosedStdinFails(t *testing.T) {
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'bash',args:['-c','exec 0<&-; sleep 5']}).then(function(p) {
  var t = setInterval(function() {
    try { p.write('x') } catch (e) { clearInterval(t); ch.send(e.message) }
  }, 50)
})
`)
	e.want(t, "spawn: write: write |1: broken pipe")
}

func TestRunnerCloseKillsSpawnedProc(t *testing.T) {
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'sleep',args:['30']}).then(function(h) { ch.send('pid:' + h.pid) })
`)
	pid := wantPid(t, e)
	e.runner.Close()
	pollESRCH(t, pid)
}

func TestHubCloseKillsSpawnedProc(t *testing.T) {
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'sleep',args:['30']}).then(function(h) { ch.send('pid:' + h.pid) })
`)
	pid := wantPid(t, e)
	e.hub.Close()
	pollESRCH(t, pid)
}

// hub → clientGone → loop → JS onClose → kill: the full chain the terminal
// plugin relies on to end its sessions when the card closes.
func TestChannelCloseKillsSpawnedProcViaJS(t *testing.T) {
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'sleep',args:['30']}).then(function(h) {
  ch.send('pid:' + h.pid)
  ch.onClose(function() { h.kill() })
})
`)
	pid := wantPid(t, e)
	e.hub.CloseChannel(e.id)
	pollESRCH(t, pid)
}

func wantPid(t *testing.T, e *hostEnv) int {
	t.Helper()
	frames := e.sink.waitFrames(1, 3*time.Second)
	if len(frames) != 1 || frames[0][0] != e.id || !strings.HasPrefix(frames[0][1:], "pid:") {
		t.Fatalf("frames = %q, want one pid frame", frames)
	}
	pid, err := strconv.Atoi(frames[0][len("pid:")+1:])
	if err != nil {
		t.Fatalf("pid frame %q: %v", frames[0], err)
	}
	return pid
}

func TestHostSpawnPtyDegradesWhenUnsupported(t *testing.T) {
	old := spawnPTYSupported
	spawnPTYSupported = false
	t.Cleanup(func() { spawnPTYSupported = old }) // registered first: restored after the runner is closed
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'bash',args:['-c','echo ok'],pty:true}).then(function(h) {
  ch.send(String(h.pty))
  h.onData(function(b) { ch.send(b.toString('hex')) })
})
`)
	// pty flag first, then the output: the flag is sent synchronously inside
	// the resolve job and the pump's delivery is a loop job behind it.
	e.wantSeq(t, "false", hex.EncodeToString([]byte("ok\n")))
}

func TestDetectSpawnPTYFalseWhenOpenFails(t *testing.T) {
	capH := captureLogs(t)
	old := spawnPTYNew
	spawnPTYNew = func() (pty.Pty, error) { return nil, errors.New("boom") }
	t.Cleanup(func() { spawnPTYNew = old })
	if detectSpawnPTY() {
		t.Fatal("a failing pty open must disable the pty path")
	}
	waitReal(t, 3*time.Second, func() bool {
		for _, m := range capH.messages() {
			if strings.HasPrefix(m, "plugins: pty unavailable") {
				return true
			}
		}
		return false
	}, "the pty-unavailable warning")
}

func TestDetectSpawnPTYTrueWhenOpenWorks(t *testing.T) {
	fp := &fakePty{}
	old := spawnPTYNew
	spawnPTYNew = func() (pty.Pty, error) { return fp, nil }
	t.Cleanup(func() { spawnPTYNew = old })
	if !detectSpawnPTY() {
		t.Fatal("a working pty open must enable the pty path")
	}
	if !fp.closed {
		t.Fatal("the probe pty must be closed again")
	}
}

// A failed Start must leave neither the pty pair nor the four pipe ends
// behind on either path.
func TestSpawnGoClosesResourcesOnStartFailure(t *testing.T) {
	e := loadWith(t, `var ch = host.channel()`)
	for _, tc := range []struct {
		name   string
		pty    bool
		prefix string
	}{{"pipes", false, "pipe:"}, {"pty", true, "/dev/"}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pty {
				skipWithoutPTY(t)
			}
			before := countFDs(t, tc.prefix)
			_, err := e.runner.spawnGo(spawnOpts{cmd: "gbot-no-such-bin-xyz", pty: tc.pty})
			if err == nil || !strings.Contains(err.Error(), "gbot-no-such-bin-xyz") || !errors.Is(err, exec.ErrNotFound) {
				t.Fatalf("err = %v, want the exec failure wrapped and naming the binary", err)
			}
			if after := countFDs(t, tc.prefix); after != before {
				t.Fatalf("fds with prefix %q: before %d, after %d", tc.prefix, before, after)
			}
		})
	}
}

// A runner that is already closed must kill a proc offered to it, reap it,
// and never keep it: trackProc runs in a goroutine with a deadline because
// the failure mode of calling close() under r.mu is a deadlock.
func TestTrackProcOnDeadRunnerKills(t *testing.T) {
	e := loadWith(t, `var ch = host.channel()`)
	e.runner.Close()
	cmd := exec.Command("sleep", "30")
	mcp.SetProcessGroup(cmd)
	if err := testproc.Start(cmd); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	rec := &waitRecorder{procWaiter: cmd, done: make(chan struct{})}
	p := newHostProc(e.runner, pid, rec)
	res := make(chan bool, 1)
	go func() { res <- e.runner.trackProc(p) }()
	select {
	case tracked := <-res:
		if tracked {
			t.Fatal("trackProc on a dead runner must report false")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("trackProc deadlocked")
	}
	// Closed by trackProc itself, synchronously — not left to the reaper.
	select {
	case <-p.closedCh:
	default:
		t.Fatal("the dead branch must close the proc before returning")
	}
	go p.waitExit()
	select {
	case <-rec.done:
	case <-time.After(3 * time.Second):
		t.Fatal("cmd.Wait never returned: the dead-runner branch left a zombie")
	}
	pollESRCH(t, pid)
	e.runner.mu.Lock()
	n := len(e.runner.procs)
	e.runner.mu.Unlock()
	if n != 0 {
		t.Fatalf("dead-runner trackProc must not insert, procs = %d", n)
	}
}

// A client that stops reading parks the loop inside its send; the hub then
// closes. The pump is waiting for an ack that will never come and waitExit
// for the pump — both must still exit.
func TestHostSpawnPumpExitsWhenLoopDropsJob(t *testing.T) {
	skipWithoutPTY(t)
	base := runtime.NumGoroutine()
	gate := &gatedSink{entered: make(chan struct{}), release: make(chan struct{})}
	e := loadModSink(t, writeMod(t, `
var ch = host.channel()
host.spawn({cmd:'yes',pty:true}).then(function(h) { h.onData(function() { ch.send('d') }) })
`), gate, &gate.testSink)
	t.Cleanup(gate.unblock) // runs before the runner's cleanup, which waits for the parked loop
	select {
	case <-gate.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the pump never reached the gated send")
	}
	e.hub.Close()
	// +1 is the loop goroutine parked in the gated send; without the
	// closedCh escape the pump and waitExit would stay forever (base+3).
	waitReal(t, 3*time.Second, func() bool { return runtime.NumGoroutine() <= base+1 }, "pump and waitExit to exit")
	gate.unblock()
	waitReal(t, 3*time.Second, func() bool { return runtime.NumGoroutine() <= base }, "the loop goroutine to exit")
}

// A pump blocked on an ack that cannot come (loop parked in a slow send)
// must not hold the exit hostage: after the grace waitExit closes the proc,
// which is the pump's escape. drainGrace is left at its real value — a
// waitExit goroutine from an earlier test may still be reading it.
func TestHostSpawnExitClosesStuckPumpAfterGrace(t *testing.T) {
	skipWithoutPTY(t)
	capH := captureLogs(t)
	gate := &gatedSink{entered: make(chan struct{}), release: make(chan struct{})}
	// The master fd links to /dev/ptmx; the slave was closed right after
	// Start, so exactly one such fd exists per live pty.
	base := countFDs(t, "/dev/ptmx")
	loadModSink(t, writeMod(t, `
var ch = host.channel()
host.spawn({cmd:'yes',pty:true}).then(function(h) {
  host.log('pid:' + h.pid)
  h.onData(function() { ch.send('d') })
})
`), gate, &gate.testSink)
	t.Cleanup(gate.unblock) // after the runner's cleanup was queued, so it runs first: Close() waits for the loop the gate parks
	select {
	case <-gate.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the pump never reached the gated send")
	}
	waitReal(t, 3*time.Second, func() bool { return countFDs(t, "/dev/ptmx") == base+1 }, "the pty master to be open")
	pid := loggedPid(t, capH)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	// The exit path must honour the whole grace for a pump that cannot
	// drain, not close on the spot.
	time.Sleep(200 * time.Millisecond) // REAL-TIME: well inside the 500ms grace
	if n := countFDs(t, "/dev/ptmx"); n != base+1 {
		t.Fatalf("pty fds = %d, want %d: the pty closed before the drain grace elapsed", n, base+1)
	}
	waitReal(t, 3*time.Second, func() bool { return countFDs(t, "/dev/ptmx") == base }, "waitExit to close the pty after the drain grace")
}

// loggedPid returns the pid the module announced through host.log.
func loggedPid(t *testing.T, capH *captureHandler) int {
	t.Helper()
	const prefix = "protocol: pid:"
	var pid int
	waitReal(t, 3*time.Second, func() bool {
		for _, m := range capH.messages() {
			if !strings.HasPrefix(m, prefix) {
				continue
			}
			v, err := strconv.Atoi(m[len(prefix):])
			if err != nil {
				t.Fatalf("logged pid line %q: %v", m, err)
			}
			pid = v
			return true
		}
		return false
	}, "the pid log line")
	if pid <= 0 {
		t.Fatalf("logged pid %d is not a process id", pid)
	}
	return pid
}

// A terminated loop refuses the pump's job outright: no ack will ever come,
// so the pump must return instead of waiting for one.
func TestPumpStopsWhenLoopTerminated(t *testing.T) {
	loop := eventloop.NewEventLoop(eventloop.EnableConsole(false))
	loop.Terminate()
	p := newHostProc(&ProtocolRunner{loop: loop}, 1, nil)
	p.rd = strings.NewReader("x")
	p.setPumpRunning()
	p.pump()
	if p.pumpRunning() {
		t.Fatal("the pump must finish when its job is refused")
	}
	select {
	case <-p.drained:
	default:
		t.Fatal("the finished pump must signal drained")
	}
}

func TestExitCodeFromWaitNonExitErrors(t *testing.T) {
	if got := exitCodeFromWait(nil); got != 0 {
		t.Fatalf("nil wait error → %d, want 0", got)
	}
	if got := exitCodeFromWait(errors.New("exec: not started")); got != -1 {
		t.Fatalf("non-ExitError → %d, want -1", got)
	}
}

// Signal deaths map to 128+signal; TERM is the one the bash toolchain also
// special-cases.
func TestHostSpawnExitCodesFromSignals(t *testing.T) {
	for _, tc := range []struct{ sig, want string }{{"TERM", "exit:143"}, {"USR1", "exit:138"}} {
		t.Run(tc.sig, func(t *testing.T) {
			e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'bash',args:['-c','kill -`+tc.sig+` $$']}).then(function(p) { p.onExit(function(c) { ch.send('exit:' + c) }) })
`)
			e.want(t, tc.want)
		})
	}
}

// cols/rows given at spawn size the pty before the shell first renders.
// printf without a newline keeps the expected bytes clear of ONLCR.
func TestHostSpawnOptsDimsAppliedToPty(t *testing.T) {
	skipWithoutPTY(t)
	e := loadWith(t, `
var ch = host.channel()
var acc = ''
host.spawn({cmd:'bash',args:['-c','printf %s "$(stty size)"'],cols:120,rows:40,pty:true}).then(function(p) {
  p.onData(function(b) { acc += b.toString('hex'); ch.send(acc) })
})
`)
	e.wantLast(t, hex.EncodeToString([]byte("40 120")))
}

func TestSpawnGoPtyOpenFailure(t *testing.T) {
	skipWithoutPTY(t)
	boom := errors.New("boom")
	old := spawnPTYNew
	spawnPTYNew = func() (pty.Pty, error) { return nil, boom }
	t.Cleanup(func() { spawnPTYNew = old })
	e := loadWith(t, `var ch = host.channel()`)
	_, err := e.runner.spawnGo(spawnOpts{cmd: "true", pty: true})
	if err == nil || err.Error() != "spawn: open pty: boom" || !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the open failure wrapped", err)
	}
}

// fakePty is a pty.Pty whose Resize fails, to reach the one failure between
// allocation and Start.
type fakePty struct {
	resizeErr error
	closed    bool
}

func (f *fakePty) Read([]byte) (int, error)                                   { return 0, io.EOF }
func (f *fakePty) Write(b []byte) (int, error)                                { return len(b), nil }
func (f *fakePty) Close() error                                               { f.closed = true; return nil }
func (f *fakePty) Name() string                                               { return "fake" }
func (f *fakePty) Command(string, ...string) *pty.Cmd                         { return nil }
func (f *fakePty) CommandContext(context.Context, string, ...string) *pty.Cmd { return nil }
func (f *fakePty) Resize(int, int) error                                      { return f.resizeErr }
func (f *fakePty) Fd() uintptr                                                { return 0 }

func TestSpawnGoPtyResizeFailureClosesPty(t *testing.T) {
	skipWithoutPTY(t)
	fp := &fakePty{resizeErr: errors.New("boom")}
	old := spawnPTYNew
	spawnPTYNew = func() (pty.Pty, error) { return fp, nil }
	t.Cleanup(func() { spawnPTYNew = old })
	e := loadWith(t, `var ch = host.channel()`)
	_, err := e.runner.spawnGo(spawnOpts{cmd: "true", pty: true})
	if err == nil || err.Error() != "spawn: resize: boom" || !errors.Is(err, fp.resizeErr) {
		t.Fatalf("err = %v, want the resize failure wrapped", err)
	}
	if !fp.closed {
		t.Fatal("a resize failure must close the pty pair")
	}
}

func TestSpawnGoOnDeadRunnerRejects(t *testing.T) {
	for _, tc := range []struct {
		name string
		pty  bool
	}{{"pipes", false}, {"pty", true}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pty {
				skipWithoutPTY(t)
			}
			e := loadWith(t, `var ch = host.channel()`)
			e.runner.Close()
			_, err := e.runner.spawnGo(spawnOpts{cmd: "sleep", args: []string{"30"}, pty: tc.pty})
			if !errors.Is(err, errRunnerClosed) {
				t.Fatalf("err = %v, want errRunnerClosed", err)
			}
		})
	}
}

// A dead runner must reject BEFORE any allocation: fork-then-check forked a
// real `sleep` and killed it per spawn, and under full-suite load the fork
// itself failed (EPERM) surfacing a fork error instead of errRunnerClosed
// (2026-12-07 full-suite red).
func TestSpawnGoOnDeadRunnerAllocatesNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		pty  bool
	}{{"pipes", false}, {"pty", true}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pty {
				skipWithoutPTY(t)
			}
			e := loadWith(t, `var ch = host.channel()`)
			e.runner.Close()
			before := countFDs(t, "/dev/ptmx")
			pipes := 0
			old := spawnPipe
			spawnPipe = func() (*os.File, *os.File, error) {
				pipes++
				return os.Pipe()
			}
			t.Cleanup(func() { spawnPipe = old })
			_, err := e.runner.spawnGo(spawnOpts{cmd: "sleep", args: []string{"30"}, pty: tc.pty})
			if !errors.Is(err, errRunnerClosed) {
				t.Fatalf("err = %v, want errRunnerClosed", err)
			}
			if pipes != 0 {
				t.Fatalf("spawnPipe called %d times on a dead runner; the dead check must reject before any allocation", pipes)
			}
			if tc.pty {
				if leak := countFDs(t, "/dev/ptmx") - before; leak != 0 {
					t.Fatalf("pty fds: before %d, delta %+d — the pty must not be allocated on a dead runner", before, leak)
				}
			}
		})
	}
}

func TestSpawnGoFirstPipeFailure(t *testing.T) {
	boom := errors.New("boom")
	calls := 0
	old := spawnPipe
	// Only the first pipe fails: a later real one would let a dropped error
	// path run the command unnoticed.
	spawnPipe = func() (*os.File, *os.File, error) {
		calls++
		if calls == 1 {
			return nil, nil, boom
		}
		return os.Pipe()
	}
	t.Cleanup(func() { spawnPipe = old })
	e := loadWith(t, `var ch = host.channel()`)
	_, err := e.runner.spawnGo(spawnOpts{cmd: "true"})
	if err == nil || err.Error() != "spawn: pipe: boom" || !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the pipe failure wrapped", err)
	}
	if calls != 1 {
		t.Fatalf("spawnPipe called %d times, want 1: nothing may run after a failed first pipe", calls)
	}
}

// The second pipe failing must release the first pair.
func TestSpawnGoSecondPipeFailureClosesFirst(t *testing.T) {
	boom := errors.New("boom")
	calls := 0
	old := spawnPipe
	spawnPipe = func() (*os.File, *os.File, error) {
		calls++
		if calls == 2 {
			return nil, nil, boom
		}
		return os.Pipe()
	}
	t.Cleanup(func() { spawnPipe = old })
	e := loadWith(t, `var ch = host.channel()`)
	before := countFDs(t, "pipe:")
	_, err := e.runner.spawnGo(spawnOpts{cmd: "true"})
	if err == nil || err.Error() != "spawn: pipe: boom" || !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the second pipe failure wrapped", err)
	}
	if calls != 2 {
		t.Fatalf("spawnPipe called %d times, want 2", calls)
	}
	if after := countFDs(t, "pipe:"); after != before {
		t.Fatalf("pipe fds: before %d, after %d — the first pair leaked", before, after)
	}
}

// killGroup(0) must be a no-op: kill(0, SIGKILL) would signal our own group.
func TestKillGroupIgnoresNonPositivePids(t *testing.T) {
	killGroup(0)
	killGroup(-1)
}

// The /proc read behind the session sweep: the own process answers with its
// group, another session and a vanished pid answer false.
func TestProcSessionPgrp(t *testing.T) {
	pgrp, sid := procPgrpSession(t, os.Getpid())
	if got, ok := procSessionPgrp(procRoot, os.Getpid(), sid); !ok || got != pgrp {
		t.Fatalf("procSessionPgrp(self, own session) = (%d, %v), want (%d, true)", got, ok, pgrp)
	}
	if _, ok := procSessionPgrp(procRoot, os.Getpid(), sid+1); ok {
		t.Fatal("procSessionPgrp must not match another session")
	}
	if _, ok := procSessionPgrp(procRoot, 1<<30, sid); ok {
		t.Fatal("procSessionPgrp must report false for a pid that does not exist")
	}
}

// sessionProbe starts a sleep in a session of its own (Setsid: pid == pgid ==
// sid) and returns its pid; killed and reaped at cleanup.
func sessionProbe(t *testing.T) int {
	t.Helper()
	probe := exec.Command("sleep", "30")
	probe.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := testproc.Start(probe); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = probe.Process.Kill(); _ = probe.Wait() })
	sid := probe.Process.Pid
	if pgrp, s := procPgrpSession(t, sid); pgrp != sid || s != sid {
		t.Fatalf("precondition: probe %d must lead its own session, got pgrp %d in session %d", sid, pgrp, s)
	}
	return sid
}

// writeProcStat lays a "pid (sleep) S 1 pgrp session" stat line into a
// stand-in /proc tree.
func writeProcStat(t *testing.T, root string, pid, pgrp, sid int) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stat := fmt.Sprintf("%d (sleep) S 1 %d %d", pid, pgrp, sid)
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
}

// sweepSession over a stand-in /proc tree: an entry naming the session gets
// its group killed, an unreal pid in that group is no obstacle, an entry from
// another session is left alone, a root that cannot be read (missing, or
// empty) sweeps nothing at all, and neither does session 0 — an entry in
// session 0 that names the bystander's group would otherwise kill it.
func TestSweepSession(t *testing.T) {
	victim, bystander := sessionProbe(t), sessionProbe(t)
	root := t.TempDir()
	writeProcStat(t, root, victim, victim, victim)
	writeProcStat(t, root, 1<<29, victim, victim) // no real pid: a second member of the group
	writeProcStat(t, root, bystander, bystander, bystander)
	sweepSession(victim, root)
	waitReal(t, 3*time.Second, func() bool { return !procAlive(victim) }, "the victim to die")
	if !procAlive(bystander) {
		t.Fatalf("bystander %d died: another session's group must not be swept", bystander)
	}
	for _, unreadable := range []string{filepath.Join(root, "missing"), t.TempDir()} {
		sweepSession(bystander, unreadable)
	}
	if !procAlive(bystander) {
		t.Fatalf("bystander %d died: a /proc that cannot be read must sweep nothing", bystander)
	}
	writeProcStat(t, root, 1<<30, bystander, 0)
	sweepSession(0, root)
	// A kill lands asynchronously: watch for the death a kill would bring
	// before calling the bystander safe.
	for start := time.Now(); procAlive(bystander) && time.Since(start) < 100*time.Millisecond; { // REAL-TIME: SIGKILL delivery
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
	if !procAlive(bystander) {
		t.Fatalf("bystander %d died: session 0 must sweep nothing", bystander)
	}
}

// The stat-line parse behind the session sweep, on crafted lines: the fields
// are counted from the comm's last ')', and anything malformed is no match —
// a wrong pgrp would be SIGKILLed. sid 99 throughout.
func TestSessionPgrp(t *testing.T) {
	for _, tc := range []struct {
		name, stat string
		want       int
		ok         bool
	}{
		{"own session", "4321 (bash) S 1 4321 99 4321", 4321, true},
		{"exactly four fields", "4321 (bash) S 1 4321 99", 4321, true},
		{"exactly three fields", "4321 (bash) S 1 4321", 0, false},
		{"comm with parens and spaces", "4321 (a)b ( c)) S 1 77 99 77", 77, true},
		{"another session", "4321 (bash) S 1 4321 98 4321", 0, false},
		{"session not a number", "4321 (bash) S 1 4321 x 4321", 0, false},
		{"pgrp zero", "4321 (bash) S 1 0 99 4321", 0, false},
		{"pgrp not a number", "4321 (bash) S 1 x 99 4321", 0, false},
		{"too short", "4321 (bash) S 1", 0, false},
		// Would parse as pgrp 66 of session 99 if counted from the start.
		{"no comm paren", "7 55 66 99", 0, false},
		{"empty", "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := sessionPgrp([]byte(tc.stat), 99); got != tc.want || ok != tc.ok {
				t.Fatalf("sessionPgrp(%q, 99) = (%d, %v), want (%d, %v)", tc.stat, got, ok, tc.want, tc.ok)
			}
		})
	}
}

// ---- sizing, environment and arguments

// cols/rows at spawn reach the pty before the shell renders; 0 and nullish
// mean the 80x24 default. printf without a newline keeps the expected bytes
// clear of ONLCR.
func TestHostSpawnDefaultPtyDims(t *testing.T) {
	for _, tc := range []struct{ name, opts, want string }{
		{"omitted", "", "24 80"},
		{"null", ",cols:null,rows:null", "24 80"},
		{"undefined", ",cols:undefined,rows:undefined", "24 80"},
		{"zero", ",cols:0,rows:0", "24 80"},
		{"one", ",cols:1,rows:1", "1 1"},
		{"max", ",cols:32767,rows:32767", "32767 32767"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			skipWithoutPTY(t)
			e := loadWith(t, `
var ch = host.channel()
var acc = ''
host.spawn({cmd:'bash',args:['-c','printf %s "$(stty size)"'],pty:true`+tc.opts+`}).then(function(p) {
  p.onData(function(b) { acc += b.toString('hex'); ch.send(acc) })
})
`)
			e.wantLast(t, hex.EncodeToString([]byte(tc.want)))
		})
	}
}

// An omitted env inherits the daemon's on the pty path too — only env:{}
// replaces it, and TERM is the one entry never inherited
// (TestHostSpawnTERMDefaultsOnPty).
func TestHostSpawnPTYInheritsEnvWhenOmitted(t *testing.T) {
	skipWithoutPTY(t)
	t.Setenv("GBOT_SPAWN_PROBE", "inherited")
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'bash',args:['-c','printf %s "${GBOT_SPAWN_PROBE-unset}"'],pty:true}).then(function(p) {
  p.onData(function(b) { ch.send(b.toString('hex')) })
})
`)
	e.want(t, hex.EncodeToString([]byte("inherited")))
}

// resize() takes whole numbers in (0, 32767] — both bounds inclusive.
func TestHostSpawnResizeAcceptsBounds(t *testing.T) {
	skipWithoutPTY(t)
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'sleep',args:['30'],pty:true}).then(function(p) {
  ch.send(String(p.resize(1, 1)) + '|' + String(p.resize(32767, 32767)))
})
`)
	e.want(t, "true|true")
}

func TestPositiveDim(t *testing.T) {
	vm := goja.New()
	for _, tc := range []struct {
		js  string
		n   int
		err error
	}{
		{"undefined", 0, errResizePositive},
		{"null", 0, errResizePositive},
		{"0", 0, errResizePositive},
		{"-3", 0, errResizePositive},
		{"1.5", 0, errResizePositive},
		{"'10'", 0, errResizePositive},
		{"32768", 0, errResizeMax},
		{"70000", 0, errResizeMax},
		{"1", 1, nil},
		{"32767", 32767, nil},
	} {
		v, err := vm.RunString(tc.js)
		if err != nil {
			t.Fatal(err)
		}
		n, err := positiveDim(v)
		if n != tc.n || !errors.Is(err, tc.err) {
			t.Fatalf("positiveDim(%s) = (%d, %v), want (%d, %v)", tc.js, n, err, tc.n, tc.err)
		}
	}
}

// On a rejected opts nothing but the zero value comes back, and a good one
// parses every field — env as k=v in key order, {} as a non-nil empty env,
// omitted env as nil (the inherit marker).
func TestParseSpawnOpts(t *testing.T) {
	vm := goja.New()
	// Parenthesized: a leading { would otherwise parse as a block.
	parse := func(js string) (spawnOpts, error) {
		v, err := vm.RunString("(" + js + ")")
		if err != nil {
			t.Fatal(err)
		}
		return parseSpawnOpts(vm, v)
	}
	for _, js := range []string{`42`, `{}`, `{cmd:'x',args:[1]}`, `{cmd:'x',cols:-1}`, `{cmd:'x',rows:1.5}`} {
		opts, err := parse(js)
		if err == nil || !reflect.DeepEqual(opts, spawnOpts{}) {
			t.Fatalf("parseSpawnOpts(%s) = (%+v, %v), want zero opts and an error", js, opts, err)
		}
	}
	opts, err := parse(`{cmd:'bash',args:['-c','x'],env:{B:'2',A:'1'},cwd:'/x',pty:true,cols:120,rows:40}`)
	if err != nil {
		t.Fatal(err)
	}
	want := spawnOpts{cmd: "bash", args: []string{"-c", "x"}, env: []string{"B=2", "A=1"}, cwd: "/x", pty: true, cols: 120, rows: 40}
	if !reflect.DeepEqual(opts, want) {
		t.Fatalf("parseSpawnOpts = %+v, want %+v", opts, want)
	}
	empty, err := parse(`{cmd:'x',env:{}}`)
	if err != nil || empty.env == nil || len(empty.env) != 0 {
		t.Fatalf("env:{} = %#v (%v), want a non-nil empty env", empty.env, err)
	}
	omitted, err := parse(`{cmd:'x'}`)
	if err != nil || omitted.env != nil || omitted.args != nil {
		t.Fatalf("omitted env/args = %#v/%#v (%v), want nil/nil", omitted.env, omitted.args, err)
	}
}

// More args than a decimal digit's worth, in order: an index mangled in any
// way (base, off-by-one) rejects or reorders.
func TestHostSpawnPassesManyArgsInOrder(t *testing.T) {
	var jsArgs, want strings.Builder
	jsArgs.WriteString(`['-c','printf "%s\\n" "$@"','bash'`)
	for i := range 13 {
		fmt.Fprintf(&jsArgs, ",'a%d'", i)
		fmt.Fprintf(&want, "a%d\n", i)
	}
	jsArgs.WriteString("]")
	e := loadWith(t, `
var ch = host.channel()
var acc = ''
host.spawn({cmd:'bash',args:`+jsArgs.String()+`}).then(function(p) {
  p.onData(function(b) { acc += b.toString('hex'); ch.send(acc) })
})
`)
	e.wantLast(t, hex.EncodeToString([]byte(want.String())))
}

// cwd reaches the child on both spawn paths (pwd -P prints the physical dir).
func TestHostSpawnAppliesCwd(t *testing.T) {
	for _, tc := range []struct {
		name string
		pty  string
	}{{"pipes", "false"}, {"pty", "true"}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pty == "true" {
				skipWithoutPTY(t)
			}
			dir := t.TempDir()
			physical, err := filepath.EvalSymlinks(dir)
			if err != nil {
				t.Fatal(err)
			}
			e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'bash',args:['-c','printf %s "$(pwd -P)"'],cwd:`+strconv.Quote(dir)+`,pty:`+tc.pty+`}).then(function(p) {
  p.onData(function(b) { ch.send(b.toString('hex')) })
})
`)
			e.want(t, hex.EncodeToString([]byte(physical)))
		})
	}
}

// The pipe path replaces the environment too, and never injects TERM: there
// is no terminal to render into (bash itself falls back to TERM=dumb).
func TestHostSpawnPipesEmptyEnvReplaces(t *testing.T) {
	t.Setenv("GBOT_SPAWN_PROBE", "inherited")
	e := loadWith(t, `
var ch = host.channel()
host.spawn({cmd:'bash',args:['-c','printf %s "$TERM=${GBOT_SPAWN_PROBE-unset}"'],env:{}}).then(function(p) {
  p.onData(function(b) { ch.send(b.toString('hex')) })
})
`)
	e.want(t, hex.EncodeToString([]byte("dumb=unset")))
}

// The parent must drop its slave end right after Start or the master never
// sees EOF; the probe counts the slave tty fds around a spawn.
func TestSpawnGoPtyClosesParentSlave(t *testing.T) {
	skipWithoutPTY(t)
	e := loadWith(t, `var ch = host.channel()`)
	base := countFDs(t, "/dev/pts/")
	p, err := e.runner.spawnGo(spawnOpts{cmd: "sleep", args: []string{"30"}, pty: true})
	if err != nil {
		t.Fatal(err)
	}
	if after := countFDs(t, "/dev/pts/"); after != base {
		t.Fatalf("slave fds: before %d, after %d — the parent kept its slave end", base, after)
	}
	p.kill()
}

// ---- exit-path details

// A pump that drains at once (EOF after the slave closed) must not sit out
// the grace: the exit is reported as soon as the pump is done.
func TestHostSpawnExitIsPromptWhenPumpDrains(t *testing.T) {
	skipWithoutPTY(t)
	e := loadWith(t, `
var ch = host.channel()
ch.onMessage(function() { host.spawn({cmd:'bash',args:['-c','exit 0'],pty:true}).then(function(p) {
  p.onData(function() {})
  p.onExit(function(c) { ch.send('exit:' + c) })
}) })
`)
	start := time.Now() // REAL-TIME: the bound is on wall-clock latency
	e.send("go")
	e.want(t, "exit:0")
	if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
		t.Fatalf("exit reported after %v: a drained pump must not wait out the grace", elapsed)
	}
}

// A slave released inside the grace (a setsid escapee that exits on its own
// shortly after the leader) while the pump is parked: the exit follows the
// release, not the grace. The pump here is still running when waitExit
// judges — the prompt-drain case above usually finds it already done.
func TestHostSpawnExitFollowsLateSlaveRelease(t *testing.T) {
	skipWithoutPTY(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	e := loadWith(t, `
var ch = host.channel()
ch.onMessage(function() { host.spawn({cmd:'bash',args:['-c',`+strconv.Quote(setsidEscapeCmd(pidFile, "0.15"))+`],pty:true}).then(function(p) {
  p.onData(function() {})
  p.onExit(function(c) { ch.send('exit:' + c) })
}) })
`)
	start := time.Now() // REAL-TIME: the bound is on wall-clock latency
	e.send("go")
	waitReal(t, 5*time.Second, func() bool { _, err := os.Stat(pidFile); return err == nil }, "the slave holder's pid file")
	// The holder must be real and beyond the sweep's reach — in a session of
	// its own, alive as the leader exits — or the exit came cheaply.
	if pgrp, sid := procPgrpSession(t, readPidFile(t, pidFile)); pgrp != sid || !procAlive(sid) {
		t.Fatalf("the slave holder must lead a live session of its own, got pgrp %d in session %d", pgrp, sid)
	}
	e.want(t, "exit:0")
	if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
		t.Fatalf("exit reported after %v: a slave released inside the grace must not sit out the grace", elapsed)
	}
}

// A pipe reader outlives the first grace (a setsid escapee holds the write
// end): the close after it evicts the reader from the poller, so the bounded
// wait that follows returns at once rather than sitting out a second grace.
func TestHostSpawnExitCloseWakesPipeReaderAfterGrace(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	killPidFileOnCleanup(t, pidFile)
	e := loadWith(t, `
var ch = host.channel()
ch.onMessage(function() { host.spawn({cmd:'bash',args:['-c',`+strconv.Quote(setsidEscapeCmd(pidFile, "2"))+`]}).then(function(p) {
  p.onData(function() {})
  p.onExit(function(c) { ch.send('exit:' + c) })
}) })
`)
	start := time.Now() // REAL-TIME: the bound is on wall-clock latency
	e.send("go")
	e.want(t, "exit:0")
	// Still holding: the exit came through the grace-and-close path, not
	// because the reader hit EOF.
	if !procAlive(readPidFile(t, pidFile)) {
		t.Fatal("the write-end holder died before the exit was reported, so the exit came cheaply")
	}
	// One grace to the close, then at once; a parked second grace would be two.
	if elapsed := time.Since(start); elapsed > 3*drainGrace/2 {
		t.Fatalf("exit reported after %v: the close must wake the pipe reader inside one drain grace", elapsed)
	}
}

// A child that left the session (setsid) while keeping the slave is out of
// the sweep's reach: the master never EOFs and the pump stays parked in
// read(2), which Close() cannot interrupt on a blocking fd. The exit is still
// reported, one bounded grace after the close.
func TestHostSpawnExitIsReportedWhenSlaveStaysOpen(t *testing.T) {
	assertSetsidChildLeavesPtySession(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	killPidFileOnCleanup(t, pidFile)
	// Spawned from a frame, not at load: the pid reply is sent from .then,
	// and a resolve landing inside the load's job drain would reach the hub
	// before the client bound.
	e := loadWith(t, `
var ch = host.channel()
ch.onMessage(function() { host.spawn({cmd:'bash',args:['-c',`+strconv.Quote(setsidEscapeCmd(pidFile, "30"))+`],pty:true}).then(function(p) {
  ch.send('pid:' + p.pid)
  p.onData(function() {})
  p.onExit(function(c) { ch.send('exit:' + c) })
}) })
`)
	start := time.Now() // REAL-TIME: the bound is on wall-clock latency
	e.send("go")
	frames := e.sink.waitFrames(2, 5*time.Second)
	if len(frames) != 2 || frames[1][1:] != "exit:0" {
		t.Fatalf("frames = %q, want the pid then exit:0", frames)
	}
	// Two graces is the structural wait (drain, close, drain); the third
	// covers bash starting and the /proc sweep under -race.
	if elapsed := time.Since(start); elapsed > 3*drainGrace {
		t.Fatalf("exit reported after %v: a slave holder must not hold the exit past two drain graces", elapsed)
	}
	leader, err := strconv.Atoi(strings.TrimPrefix(frames[0][1:], "pid:"))
	if err != nil {
		t.Fatalf("frame %q: %v", frames[0], err)
	}
	child := readPidFile(t, pidFile)
	if _, sid := procPgrpSession(t, child); sid == leader {
		t.Fatalf("the slave holder %d is still in the leader's session %d: the form did not escape", child, leader)
	}
	if !procAlive(child) {
		t.Fatalf("the slave holder %d died before the exit was reported, so the exit came cheaply", child)
	}
}

// Every pipe end is released by the exit: the two the parent keeps after
// Start (stdin write, stdout read) go in close().
func TestHostSpawnPipesReleaseFdsOnExit(t *testing.T) {
	e := loadWith(t, `
var ch = host.channel()
ch.onMessage(function() { host.spawn({cmd:'true'}).then(function(p) {
  p.onData(function() {})
  p.onExit(function(c) { ch.send('exit:' + c) })
}) })
`)
	before := countFDs(t, "pipe:")
	e.send("go")
	e.want(t, "exit:0")
	if after := countFDs(t, "pipe:"); after != before {
		t.Fatalf("pipe fds: before %d, after %d — an end leaked past the exit", before, after)
	}
}

// blockingWaiter never returns from Wait until released, so the test sees
// what a teardown did on its own, before any reaper could finish the job.
type blockingWaiter struct{ release chan struct{} }

func (b blockingWaiter) Wait() error {
	<-b.release
	return nil
}

func TestCloseProcsClosesSynchronously(t *testing.T) {
	e := loadWith(t, `var ch = host.channel()`)
	bw := blockingWaiter{release: make(chan struct{})}
	p := newHostProc(e.runner, 0, bw) // pid 0: killGroup is a no-op
	if !e.runner.trackProc(p) {
		t.Fatal("a live runner must track the proc")
	}
	e.runner.closeProcs()
	select {
	case <-p.closedCh:
	default:
		t.Fatal("closeProcs must close the proc itself, not leave it to the reaper")
	}
	e.runner.mu.Lock()
	n, dead := len(e.runner.procs), e.runner.dead
	e.runner.mu.Unlock()
	if n != 0 || !dead {
		t.Fatalf("after closeProcs: procs = %d, dead = %v, want 0 and true", n, dead)
	}
	close(bw.release)
}

type failingWriter struct{ err error }

func (f failingWriter) Write([]byte) (int, error) { return 0, f.err }
func (f failingWriter) Close() error              { return nil }

// The write error reaches the caller unwrapped (errors.Is sees through it).
func TestHostSpawnWriteErrorWraps(t *testing.T) {
	e := loadWith(t, `var ch = host.channel()`)
	boom := errors.New("boom")
	p := newHostProc(e.runner, os.Getpid(), nil)
	p.stdin = failingWriter{boom}
	err := p.write([]byte("x"))
	if err == nil || err.Error() != "spawn: write: boom" || !errors.Is(err, boom) {
		t.Fatalf("write = %v, want the writer's error wrapped", err)
	}
}
