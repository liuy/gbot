package engine

import "testing"

// format_mutants_test.go pins the row renderer's dispatch: the row-0 index
// gate, the indexed row's value attribute, and the attribute-list gate on an
// attribute-free row.

// Row 0 renders indexed: the gate opens at zero, not at one, and an empty
// attribute list adds nothing.
func TestFormatNodeLine_RowZeroWithoutAttrs(t *testing.T) {
	n := testNode(0, "Button", "OK")
	if got, want := FormatNodeLine(n), `- [0] Button "OK"`; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// An indexed row carries its value as an attribute.
func TestFormatNodeLine_IndexedRowCarriesValue(t *testing.T) {
	n := testNode(2, "Edit", "Name")
	n.Value = "Ada"
	if got, want := FormatNodeLine(n), `- [2] Edit "Name" [value="Ada"]`; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A display-only row with a true Enabled stays silent about it.
func TestFormatNodeLine_DisplayOnlyTrueEnabledStaysSilent(t *testing.T) {
	n := testNode(-1, "Text", "Idle")
	n.AutomationID = "lblIdle"
	n.Enabled = boolPtr(true)
	if got, want := FormatNodeLine(n), `- Text "Idle" [id=lblIdle]`; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
