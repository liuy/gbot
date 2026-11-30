//go:build darwin

package plugins

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// killSession SIGKILLs every process group that holds the pty's slave as its
// controlling terminal — macOS's form of the session sweep
// (host_spawn_procfs.go), for the same job-control background job the group
// kill misses. There is no /proc, and kinfo_proc names no session: XNU
// zero-fills Eproc.Sess and never sets it (fill_user64_eproc), so a filter on
// it would match every process on the host. The controlling tty stands in for
// the session, as in pgrep -t: the leader's Setsid and Setctty made the slave
// this session's alone, every process that inherited it reports its device in
// Eproc.Tdev, and a setsid escapee has none (NODEV) — out of reach here as
// on Linux. The device is read off the slave node, which exists as long as
// the master is open, so the sweep needs no leader: Wait has reaped it by
// now.
func killSession(p *hostProc) {
	st, err := os.Stat(p.pty.Name())
	if err != nil {
		return
	}
	stt, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return
	}
	for _, pgid := range sessionPgroups(procs, stt.Rdev) {
		killGroup(pgid)
	}
}

// sessionPgroups lists the distinct process groups, in table order, of the
// processes whose controlling terminal is ttyDev. NODEV (-1) means "no
// controlling terminal" on every process that has none, so it is never a
// session's key; group 0 is nobody's.
func sessionPgroups(procs []unix.KinfoProc, ttyDev int32) []int {
	if ttyDev < 0 {
		return nil
	}
	var groups []int
	seen := make(map[int32]bool)
	for _, k := range procs {
		pgid := k.Eproc.Pgid
		if k.Eproc.Tdev != ttyDev || pgid <= 0 || seen[pgid] {
			continue
		}
		seen[pgid] = true
		groups = append(groups, int(pgid))
	}
	return groups
}
