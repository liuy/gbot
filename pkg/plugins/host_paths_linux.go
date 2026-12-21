//go:build linux

package plugins

import (
	"os"
	"strconv"
)

// procStatusRSS answers one pid's resident set from /proc/<pid>/status.
// The read error is folded into the ok bit rather than branched on: a
// failed read leaves empty bytes, and parseProcStatusRSS already reports
// those as no value — one "no resident set" answer covers a gone pid and
// an unreadable status alike (see hostProcRSS for what the module sees).
func procStatusRSS(pid int) (int64, bool) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	rss, ok := parseProcStatusRSS(data)
	return rss, ok && err == nil
}
