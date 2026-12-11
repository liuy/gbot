package engine

import "testing"

// backend_mutants_test.go pins the one backend literal.

// The start_minimized post-pass passes SW_SHOWMINNOACTIVE's literal value 7:
// the existing assertion reads the constant back, so a ±1 on the constant
// would compare the mutant against itself.
func TestStartMinimizedSendsShowMinNoActiveSeven(t *testing.T) {
	b := actionBackendForTest()
	b.launchPID = 7
	c := newCoreForTest(b)
	res := callAction(t, c.startApp, startAppIn{Name: "app", StartMinimized: true})
	if res.IsError {
		t.Fatalf("minimized launch refused: %s", resultText(res))
	}
	if len(b.shownWindows) != 1 || b.shownWindows[0] != 9 {
		t.Fatalf("shown = %v, want the resolved window 9", b.shownWindows)
	}
	if b.shownCmd != 7 {
		t.Fatalf("shownCmd = %d, want winuser.h's SW_SHOWMINNOACTIVE (7)", b.shownCmd)
	}
}
