//go:build !windows && !darwin

package plugins

import (
	"bytes"
	"os"
	"strconv"
	"strings"
)

// procRoot is the /proc mount the session sweep reads. A const on purpose:
// the sweep takes its root as a parameter instead, because a package var a
// test could repoint would race the waitExit goroutines earlier tests leave
// behind.
const procRoot = "/proc"

// killSession SIGKILLs every process group of the pty leader's session. The
// pty leader starts a session of its own (go-pty's Setsid), and an
// interactive bash there runs each job in a process group of its own: a job
// backgrounded from the card is in the leader's session but not its group, so
// killGroup misses it, the kernel's exit-time SIGHUP reaches only the
// foreground group, and the slave it still holds keeps the master from EOF. A
// HUP-ignoring child in the leader's group is the rarer, already-covered
// case. /proc is the only handle left: TIOCVHANGUP (like vhangup(2)) needs
// CAP_SYS_TTY_CONFIG. ~40ms once per session, on the waitExit goroutine.
// Setsid made the session id the leader's pid, so the sweep needs no leader:
// Wait has reaped it by now, and /proc/<pid>/stat goes on naming the session
// as long as any member does.
func killSession(p *hostProc) {
	sweepSession(p.pid, procRoot)
}

// sweepSession is killSession over the process table under root; procRoot
// says why the root is a parameter and not a package var.
func sweepSession(sid int, root string) {
	if sid <= 0 {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	seen := make(map[int]bool)
	for _, ent := range entries {
		pid, err := strconv.Atoi(ent.Name())
		if err != nil {
			continue
		}
		pgrp, ok := procSessionPgrp(root, pid, sid)
		if !ok || seen[pgrp] {
			continue
		}
		seen[pgrp] = true
		killGroup(pgrp)
	}
}

// procSessionPgrp reports the process group of pid when pid runs in session
// sid, reading root/<pid>/stat.
func procSessionPgrp(root string, pid, sid int) (int, bool) {
	b, err := os.ReadFile(root + "/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false // gone since the listing
	}
	return sessionPgrp(b, sid)
}

// sessionPgrp is procSessionPgrp on one /proc/<pid>/stat line: "pid (comm)
// state ppid pgrp session …". comm may contain parens and spaces, so the
// fields start after the last ')'. Anything short or malformed answers false,
// never a guess: a wrong pgrp here gets SIGKILLed.
func sessionPgrp(stat []byte, sid int) (int, bool) {
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, false
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 4 { // state ppid pgrp session
		return 0, false
	}
	if s, err := strconv.Atoi(fields[3]); err != nil || s != sid {
		return 0, false
	}
	pgrp, err := strconv.Atoi(fields[2])
	if err != nil || pgrp <= 0 {
		return 0, false
	}
	return pgrp, true
}
