package engine

import (
	"reflect"
	"testing"
)

// typepacing_mutants_test.go pins the pacing ports: the BatchUnits literal
// through PlanChunks' exact ranges, the planner's first-unit step, the
// CRLF/CR/TAB collapse table's state transitions, and utf16Units' four
// boundary runes plus the surrogate classifier's 0xD800/0xDBFF edges.

func TestPlanChunks_BatchUnitsIsExactlySixteen(t *testing.T) {
	// The ranges are computed with max = BatchUnits, so ±1 on the constant
	// shifts the split points.
	got := PlanChunks(textKinds(40), BatchUnits)
	want := [][2]int{{0, 16}, {16, 32}, {32, 40}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("PlanChunks(textKinds(40), BatchUnits) = %v, want %v", got, want)
	}
}

func TestPlanChunks_LeadingKeyChunk(t *testing.T) {
	// A UnitKey on the very first unit: i must start at 0 or the key is
	// absorbed into the following text batch.
	got := PlanChunks([]UnitKind{UnitKey, UnitText}, 16)
	want := [][2]int{{0, 1}, {1, 2}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// TextUnits' prevWasCR bookkeeping: every transition the collapse table makes.
func TestTextUnits_CollapseTable(t *testing.T) {
	rows := []struct {
		text string
		want []TextUnit
	}{
		// A bare \n is a Return; a \n after \r is swallowed.
		{"\n", []TextUnit{{Key: KeyReturn}}},
		// \r\r: the second CR must not be swallowed by a stale prevWasCR.
		{"\r\r", []TextUnit{{Key: KeyReturn}, {Key: KeyReturn}}},
		// \r\n\n: the collapse must clear prevWasCR so the second \n fires.
		{"\r\n\n", []TextUnit{{Key: KeyReturn}, {Key: KeyReturn}}},
		// \r\t\n: tab resets prevWasCR, so the trailing \n is a Return.
		{"\r\t\n", []TextUnit{{Key: KeyReturn}, {Key: KeyTab}, {Key: KeyReturn}}},
		// \ra\n: a text rune resets prevWasCR, so the trailing \n is a Return.
		{"\ra\n", []TextUnit{{Key: KeyReturn}, {Packet: 'a'}, {Key: KeyReturn}}},
	}
	for _, r := range rows {
		if got := TextUnits(r.text); !unitsEqual(got, r.want) {
			t.Fatalf("TextUnits(%q) = %v, want %v", r.text, got, r.want)
		}
	}
}

// utf16Units' range gate at all four edges: BMP ends, the surrogate block,
// and the supplementary floor.
func TestUTF16Units_Boundaries(t *testing.T) {
	rows := []struct {
		r    rune
		want []uint16
	}{
		{0xD7FF, []uint16{0xD7FF}},
		{0xD800, []uint16{0xD7F6, 0xDC00}},
		{0xDFFF, []uint16{0xD7F7, 0xDFFF}},
		{0xDFFE, []uint16{0xD7F7, 0xDFFE}},
		{0xFFFF, []uint16{0xFFFF}},
		{0x10000, []uint16{0xD800, 0xDC00}},
		{0x10201, []uint16{0xD800, 0xDE01}},
	}
	for _, r := range rows {
		if got := utf16Units(r.r); !reflect.DeepEqual(got, r.want) {
			t.Fatalf("utf16Units(%#x) = %v, want %v", r.r, got, r.want)
		}
	}
}

// UnitKinds' surrogate window is [0xD800, 0xDBFF] inclusive on both ends.
func TestUnitKinds_SurrogateWindow(t *testing.T) {
	rows := []struct {
		packet uint16
		want   UnitKind
	}{
		{0xD7FF, UnitText},
		{0xD800, UnitLead},
		{0xDBFF, UnitLead},
		{0xDBFE, UnitLead},
		{0xDC00, UnitText},
	}
	for _, r := range rows {
		if got := UnitKinds([]TextUnit{{Packet: r.packet}}); got[0] != r.want {
			t.Fatalf("UnitKinds(%#x) = %v, want %v", r.packet, got[0], r.want)
		}
	}
}
