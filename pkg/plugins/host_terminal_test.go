//go:build !windows && !darwin

// The real plugins/terminal/protocol.js through the full host chain:
// channel frame → goja module → host.spawn (pty) → bash → pump → out frames.
// Linux-only like host_spawn_test.go, whose helpers it shares.

package plugins

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func loadTerminal(t *testing.T) *hostEnv {
	t.Helper()
	root := filepath.Join("..", "..", "plugins", "terminal")
	mod := ProtocolModule{Plugin: "terminal", RootPath: root, Path: filepath.Join(root, "protocol.js")}
	return loadMod(t, mod)
}

// payloads returns every frame's payload (channel id stripped) so far.
func (e *hostEnv) payloads() []string {
	frames := e.sink.waitFrames(1, 0)
	out := make([]string, len(frames))
	for i, f := range frames {
		if len(f) >= 1 {
			out[i] = f[1:]
		}
	}
	return out
}

// decodedOut concatenates the base64 bodies of every out frame so far.
func decodedOut(t *testing.T, e *hostEnv) string {
	t.Helper()
	var sb strings.Builder
	for _, p := range e.payloads() {
		var msg struct {
			Type string `json:"type"`
			Data string `json:"data"`
		}
		if err := json.Unmarshal([]byte(p), &msg); err != nil {
			t.Fatalf("frame %q is not JSON: %v", p, err)
		}
		if msg.Type != "out" {
			continue
		}
		b, err := base64.StdEncoding.DecodeString(msg.Data)
		if err != nil {
			t.Fatalf("out frame %q: %v", p, err)
		}
		sb.Write(b)
	}
	return sb.String()
}

// waitOutContains waits until the decoded output contains needle: a real
// bash has to start and answer, and its output arrives in several frames
// with prompts and bracketed-paste escapes interleaved.
func waitOutContains(t *testing.T, e *hostEnv, needle string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second) // REAL-TIME: real bash startup + answer
	for time.Now().Before(deadline) {           // REAL-TIME
		if out := decodedOut(t, e); strings.Contains(out, needle) {
			return out
		}
		time.Sleep(10 * time.Millisecond) // REAL-TIME
	}
	t.Fatalf("terminal output never contained %q, got %q", needle, decodedOut(t, e))
	return ""
}

// waitLastPayload waits until the newest frame's payload equals want.
func waitLastPayload(t *testing.T, e *hostEnv, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second) // REAL-TIME: the exit follows the kill asynchronously
	for time.Now().Before(deadline) {           // REAL-TIME
		ps := e.payloads()
		if len(ps) > 0 && ps[len(ps)-1] == want {
			return
		}
		time.Sleep(10 * time.Millisecond) // REAL-TIME
	}
	t.Fatalf("last frame = %q, want %q", e.payloads(), want)
}

// waitOutMatch waits until re matches the decoded output and returns the
// first submatch (the pid a command printed, for instance).
func waitOutMatch(t *testing.T, e *hostEnv, re *regexp.Regexp) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second) // REAL-TIME: real bash startup + answer
	for time.Now().Before(deadline) {           // REAL-TIME
		if m := re.FindStringSubmatch(decodedOut(t, e)); m != nil {
			return m[1]
		}
		time.Sleep(10 * time.Millisecond) // REAL-TIME
	}
	t.Fatalf("terminal output never matched %s, got %q", re, decodedOut(t, e))
	return ""
}

// wantFirst waits for the first frame and pins only it. The interactive
// bash behind these chains emits prompt and /etc/bash.bashrc output right
// behind ready — TestMain's scratch HOME lacks ~/.sudo_as_admin_successful,
// so Ubuntu's sudo hint shows as well — and that out frame lands in the same
// poll as ready often enough that want/wantNth's "exactly n so far" check
// flakes. ready is always first: the pump's first data job queues behind
// the .then that sends it.
func (e *hostEnv) wantFirst(t *testing.T, want string) {
	t.Helper()
	frames := e.sink.waitFrames(1, 3*time.Second)
	if len(frames) == 0 {
		t.Fatalf("no frame within 3s, want %q first", want)
	}
	f := frames[0]
	if len(f) < 1 || f[0] != e.id {
		t.Fatalf("frame %q must carry channel id %d", f, e.id)
	}
	if got := f[1:]; got != want {
		t.Fatalf("first frame = %q, want %q (frames so far: %q)", got, want, frames)
	}
}

func TestTerminalProtocolOpenResizeExitChain(t *testing.T) {
	skipWithoutPTY(t)
	e := loadTerminal(t)
	e.send(`{"type":"open","cols":80,"rows":24}`)
	e.wantFirst(t, `{"type":"ready","pty":true}`)
	e.send(`{"type":"resize","cols":120,"rows":40}`)
	e.send(`{"type":"in","data":"stty size\n"}`)
	// Interactive bash interleaves the echoed input, the local PS1 and
	// bracketed-paste escapes, so only the answer itself is pinned — the one
	// non-exact assertion in this chain. An unresized pty would answer 24 80
	// here.
	waitOutContains(t, e, "40 120\r\n")
	e.send(`{"type":"in","data":"exit 3\n"}`)
	waitLastPayload(t, e, `{"type":"exit","code":3}`)
}

// A kill frame ends the session for good: the process behind it dies and
// no exit frame follows — the card asked for the end and is done with it.
func TestTerminalProtocolKillEndsSessionSilently(t *testing.T) {
	skipWithoutPTY(t)
	e := loadTerminal(t)
	e.send(`{"type":"open","cols":80,"rows":24}`)
	e.wantFirst(t, `{"type":"ready","pty":true}`)
	e.send(`{"type":"in","data":"echo $$\n"}`)
	pid := terminalPid(t, e)
	e.send(`{"type":"kill"}`)
	pollESRCH(t, pid)
	// The exit frame a missing guard would let through is produced only after
	// the reap pollESRCH saw: waitExit → kill → killSession → drain → close →
	// emitExit → loop → send. close() is the untrack and exitedFlag is set
	// behind it, so an empty proc map means emitExit is queued; then a
	// settle window for the loop job and the channel send.
	waitReal(t, 3*time.Second, func() bool {
		e.runner.mu.Lock()
		defer e.runner.mu.Unlock()
		return len(e.runner.procs) == 0
	}, "the killed bash to be untracked")
	before := len(e.payloads())
	for _, f := range e.sink.waitFrames(before+1, 300*time.Millisecond) {
		if strings.Contains(f, `"type":"exit"`) {
			t.Fatalf("a kill must not be reported as an exit, got %q", f)
		}
	}
}

// The card closing must end its session through the whole chain: hub →
// clientGone → loop → JS onClose → kill. The bash pid is read from the
// session itself so the test can watch that exact process die.
func TestTerminalProtocolClientCloseKillsSession(t *testing.T) {
	skipWithoutPTY(t)
	e := loadTerminal(t)
	e.send(`{"type":"open","cols":80,"rows":24}`)
	e.wantFirst(t, `{"type":"ready","pty":true}`)
	e.send(`{"type":"in","data":"echo $$\n"}`)
	pid := terminalPid(t, e)
	e.hub.CloseChannel(e.id)
	pollESRCH(t, pid)
}

// terminalPid is the bash behind the session, read from `echo $$` typed into
// it: the echoed command line ("echo $$") and the PS1 colour codes contain no
// digit run between CR and CRLF; only the answer has that shape (readline's
// bracketed-paste-off escape ends in the leading CR).
func terminalPid(t *testing.T, e *hostEnv) int {
	t.Helper()
	pid, err := strconv.Atoi(waitOutMatch(t, e, regexp.MustCompile(`\r(\d+)\r\n`)))
	if err != nil {
		t.Fatalf("pid: %v", err)
	}
	return pid
}

// A job backgrounded from the card sits in a group of its own (job control),
// so the kill path must sweep the session too, not only the leader's group.
func TestTerminalProtocolCardCloseKillsBackgroundJob(t *testing.T) {
	skipWithoutPTY(t)
	e := loadTerminal(t)
	e.send(`{"type":"open","cols":80,"rows":24}`)
	e.wantFirst(t, `{"type":"ready","pty":true}`)
	pidFile := filepath.Join(t.TempDir(), "pid")
	killPidFileOnCleanup(t, pidFile)
	e.send(`{"type":"in","data":"sleep 300 & echo $! > ` + pidFile + `\n"}`)
	waitReal(t, 5*time.Second, func() bool { _, err := os.Stat(pidFile); return err == nil }, "the background job's pid file")
	e.hub.CloseChannel(e.id)
	pollESRCH(t, readPidFile(t, pidFile))
}

func TestTerminalProtocolIgnoresJunk(t *testing.T) {
	skipWithoutPTY(t)
	e := loadTerminal(t)
	e.send("not json at all")
	e.send(`null`)
	e.send(`[1,2]`)
	// Right types, but no session to act on.
	e.send(`{"type":"in","data":"x"}`)
	e.send(`{"type":"resize","cols":120,"rows":40}`)
	e.send(`{"type":"kill"}`)
	if frames := e.sink.waitFrames(1, 300*time.Millisecond); len(frames) != 0 {
		t.Fatalf("junk frames must produce no reply, got %q", frames)
	}
}
