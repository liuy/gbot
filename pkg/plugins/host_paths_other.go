//go:build !linux

package plugins

// procStatusRSS: /proc is Linux-only, so off Linux every pid answers "no
// resident set" — the module sees null (see hostProcRSS). A build-tagged
// stub rather than a runtime GOOS check keeps the non-Linux path out of the
// Linux binary entirely.
func procStatusRSS(pid int) (int64, bool) {
	return 0, false
}
