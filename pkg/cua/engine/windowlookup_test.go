package engine

import "testing"

// Ports of win32/windows.rs's exact_window_tests (the pure halves) and
// process_selection.rs's tables.

func lookupWindow(pid uint32, hwnd uint64) Window {
	return Window{Hwnd: hwnd, PID: pid, Title: "Exact target", W: 100, H: 100, OnScreen: true}
}

func TestLookupWindowForPID_SkipsFullEnumerationOnExactHit(t *testing.T) {
	found := LookupWindowForPID(42, 0x1234,
		func(hwnd uint64) (Window, bool) { return lookupWindow(42, hwnd), true },
		func() []Window { panic("exact hit must not enumerate the desktop") })
	if found.Kind != LookupFound || found.Window.Hwnd != 0x1234 || found.Window.PID != 42 {
		t.Fatalf("found = %+v", found)
	}
}

func TestLookupWindowForPID_FallsBackForFullListingOnly(t *testing.T) {
	calls := 0
	found := LookupWindowForPID(42, 0x1234,
		func(uint64) (Window, bool) { return Window{}, false },
		func() []Window {
			calls++
			return []Window{lookupWindow(7, 0x9999), lookupWindow(42, 0x1234)}
		})
	if calls != 1 {
		t.Fatalf("full listing calls = %d, want 1", calls)
	}
	if found.Kind != LookupFound || found.Window.Hwnd != 0x1234 {
		t.Fatalf("found = %+v", found)
	}
}

func TestLookupWindowForPID_ReportsOtherPidAndMissing(t *testing.T) {
	other := LookupWindowForPID(42, 0x1234,
		func(uint64) (Window, bool) { return Window{}, false },
		func() []Window { return []Window{lookupWindow(7, 0x1234)} })
	if other.Kind != LookupOtherPid || other.Owner != 7 {
		t.Fatalf("other = %+v", other)
	}
	missing := LookupWindowForPID(42, 0x1234,
		func(uint64) (Window, bool) { return Window{}, false },
		func() []Window { return nil })
	if missing.Kind != LookupMissing {
		t.Fatalf("missing = %+v", missing)
	}
}

func TestLookupWindowForPID_ProbeMismatchedPidIsAMiss(t *testing.T) {
	// exact_window_from_probe filters on pid AND hwnd: a probe hit for
	// another pid is a miss, not OtherPid.
	found := LookupWindowForPID(42, 7,
		func(uint64) (Window, bool) { return lookupWindow(43, 7), true },
		func() []Window { return []Window{lookupWindow(42, 7)} })
	if found.Kind != LookupFound || found.Window.PID != 42 {
		t.Fatalf("probe hit for another pid must fall through to the full listing: %+v", found)
	}
	// A probe hit whose hwnd differs is also a miss.
	found = LookupWindowForPID(42, 7,
		func(uint64) (Window, bool) { return lookupWindow(42, 8), true },
		func() []Window { return []Window{lookupWindow(42, 7)} })
	if found.Kind != LookupFound || found.Window.Hwnd != 7 {
		t.Fatalf("probe hwnd mismatch must fall through: %+v", found)
	}
}

// process_selection.rs tables.

func proc(pid, parent uint32, name string) Process {
	return Process{PID: pid, ParentPID: parent, Name: name}
}

func TestDescendantsIncludeRootAndOnlyItsTree(t *testing.T) {
	processes := []Process{
		proc(42, 1, "process-42.exe"), proc(43, 42, "process-43.exe"),
		proc(44, 43, "process-44.exe"), proc(45, 42, "process-45.exe"),
		proc(99, 1, "process-99.exe"), proc(100, 99, "process-100.exe"),
	}
	got := DescendantsFromProcesses(42, processes)
	want := []uint32{42, 43, 45, 44}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestRelatedProcessesExcludeUnrelatedSameName(t *testing.T) {
	processes := []Process{proc(42, 1, "maya.exe"), proc(99, 1, "maya.exe"), proc(100, 1, "maya.exe")}
	if got := RelatedProcessesFromProcesses(42, processes); len(got) != 1 || got[0] != 42 {
		t.Fatalf("got %v, want [42]", got)
	}
}

func TestRelatedProcessesIncludeRenamedDescendants(t *testing.T) {
	processes := []Process{proc(42, 1, "maya.exe"), proc(43, 42, "maya-helper.exe"), proc(44, 43, "python.exe")}
	got := RelatedProcessesFromProcesses(42, processes)
	if len(got) != 3 || got[0] != 42 || got[1] != 43 || got[2] != 44 {
		t.Fatalf("got %v, want [42 43 44]", got)
	}
}

func TestRelatedProcessesKeepExitedRootFirst(t *testing.T) {
	got := RelatedProcessesFromProcesses(42, []Process{proc(43, 42, "python.exe")})
	if len(got) != 2 || got[0] != 42 || got[1] != 43 {
		t.Fatalf("got %v", got)
	}
	got = RelatedProcessesFromProcesses(42, nil)
	if len(got) != 1 || got[0] != 42 {
		t.Fatalf("got %v", got)
	}
}
