package engine

// Pure window validation, port of win32/windows.rs `lookup_window_for_pid_with`:
// the exact HWND probe wins; only a miss runs the full listing, which
// names the owning pid of a mismatched HWND.

// LookupKind discriminates PidWindowLookup.
type LookupKind int

const (
	// LookupFound: the HWND is a visible, titled top-level window owned by pid.
	LookupFound LookupKind = iota
	// LookupOtherPid: the HWND is listed, but under another pid.
	LookupOtherPid
	// LookupMissing: no listed window has this HWND.
	LookupMissing
)

// PidWindowLookup is the outcome of validating a caller-supplied (pid, hwnd).
type PidWindowLookup struct {
	Kind   LookupKind
	Window Window
	Owner  uint32 // set for LookupOtherPid
}

// LookupWindowForPID ports upstream lookup_window_for_pid_with. The exact
// probe (WindowInfoByHandle filtered on pid+hwnd) wins; a probe miss is the
// only reason the full listing runs. A probe hit for another pid is treated
// as a miss (upstream exact_window_from_probe), not as OtherPid.
func LookupWindowForPID(pid uint32, hwnd uint64, exact func(uint64) (Window, bool), full func() []Window) PidWindowLookup {
	if w, ok := exact(hwnd); ok && w.PID == pid && w.Hwnd == hwnd {
		return PidWindowLookup{Kind: LookupFound, Window: w}
	}
	for _, w := range full() {
		if w.Hwnd == hwnd {
			if w.PID == pid {
				return PidWindowLookup{Kind: LookupFound, Window: w}
			}
			return PidWindowLookup{Kind: LookupOtherPid, Owner: w.PID}
		}
	}
	return PidWindowLookup{Kind: LookupMissing}
}
