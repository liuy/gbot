//go:build darwin

package plugins

import (
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

// kproc is a table entry of a process on ttyDev in group pgid.
func kproc(ttyDev, pgid int32) unix.KinfoProc {
	var k unix.KinfoProc
	k.Eproc.Tdev, k.Eproc.Pgid = ttyDev, pgid
	return k
}

// The filter behind the session sweep: the groups of the processes on this
// tty, each once, in table order. Another tty, group 0 and NODEV (what every
// process without a controlling terminal reports) are no match, and NODEV is
// never a key.
func TestSessionPgroups(t *testing.T) {
	const dev int32 = 0x1000a
	procs := []unix.KinfoProc{
		kproc(dev, 4321), kproc(dev, 4322), kproc(dev, 4321), kproc(dev, 0), kproc(dev+1, 4323), kproc(-1, 4324),
	}
	for _, tc := range []struct {
		name   string
		procs  []unix.KinfoProc
		ttyDev int32
		want   []int
	}{
		{"own tty, deduped in table order", procs, dev, []int{4321, 4322}},
		{"another tty", procs, dev + 1, []int{4323}},
		{"NODEV key", procs, -1, nil},
		{"empty table", nil, dev, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sessionPgroups(tc.procs, tc.ttyDev); !slices.Equal(got, tc.want) {
				t.Fatalf("sessionPgroups(%d procs, tty %d) = %v, want %v", len(tc.procs), tc.ttyDev, got, tc.want)
			}
		})
	}
}
