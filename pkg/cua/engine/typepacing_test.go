package engine

import (
	"reflect"
	"testing"
)

// Ports of type_pacing.rs's six ported tests (the seventh, delay_ms
// clamping, is dropped — delay_ms is not ported) and keyboard.rs's
// text_units / unit_kinds tests.

func textKinds(n int) []UnitKind {
	k := make([]UnitKind, n)
	for i := range k {
		k[i] = UnitText
	}
	return k
}

func TestPlanChunks_SplitsAtTheLimit(t *testing.T) {
	got := PlanChunks(textKinds(40), 16)
	want := [][2]int{{0, 16}, {16, 32}, {32, 40}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestPlanChunks_KeysAreTheirOwnChunks(t *testing.T) {
	kinds := []UnitKind{UnitText, UnitText, UnitKey, UnitText, UnitKey, UnitKey, UnitText}
	got := PlanChunks(kinds, 16)
	want := [][2]int{{0, 2}, {2, 3}, {3, 4}, {4, 5}, {5, 6}, {6, 7}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestPlanChunks_SurrogatePairsAreNeverSplit(t *testing.T) {
	// 15 text units, then a pair: the pair would straddle the limit.
	kinds := textKinds(15)
	kinds = append(kinds, UnitLead, UnitText)
	got := PlanChunks(kinds, 16)
	want := [][2]int{{0, 15}, {15, 17}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// Pairs inside a batch stay whole at every limit.
	for max := 2; max < 8; max++ {
		var kinds []UnitKind
		for i := 0; i < 9; i++ {
			kinds = append(kinds, UnitLead, UnitText)
		}
		for _, r := range PlanChunks(kinds, max) {
			if kinds[r[0]] != UnitLead {
				t.Fatalf("limit %d: chunk %v starts mid-pair", max, r)
			}
			if (r[1]-r[0])%2 != 0 {
				t.Fatalf("limit %d: chunk %v has odd length", max, r)
			}
		}
	}
}

func TestPlanChunks_RangesCoverEverythingInOrder(t *testing.T) {
	kinds := make([]UnitKind, 200)
	for i := range kinds {
		switch i % 23 {
		case 0:
			kinds[i] = UnitKey
		case 5:
			kinds[i] = UnitLead
		default:
			kinds[i] = UnitText
		}
	}
	got := PlanChunks(kinds, BatchUnits)
	next := 0
	for _, r := range got {
		if r[0] != next {
			t.Fatalf("chunk %v out of order (next was %d)", r, next)
		}
		if r[1]-r[0] > BatchUnits {
			t.Fatalf("chunk %v exceeds BatchUnits", r)
		}
		next = r[1]
	}
	if next != len(kinds) {
		t.Fatalf("ranges end at %d, want %d", next, len(kinds))
	}
}

func TestPlanChunks_EmptyTextHasNoChunks(t *testing.T) {
	if got := PlanChunks(nil, 16); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}

func TestPlanChunks_LoneTrailingLeadStillTerminates(t *testing.T) {
	if got := PlanChunks([]UnitKind{UnitText, UnitLead}, 16); !reflect.DeepEqual(got, [][2]int{{0, 2}}) {
		t.Fatalf("got %v", got)
	}
	if got := PlanChunks([]UnitKind{UnitLead, UnitKey}, 16); !reflect.DeepEqual(got, [][2]int{{0, 1}, {1, 2}}) {
		t.Fatalf("got %v", got)
	}
}

func unitsEqual(got []TextUnit, want []TextUnit) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestTextUnits(t *testing.T) {
	// "a\r\nb" → a, Return, b
	got := TextUnits("a\r\nb")
	if !unitsEqual(got, []TextUnit{{Packet: 'a'}, {Key: KeyReturn}, {Packet: 'b'}}) {
		t.Fatalf("a\\r\\nb → %v", got)
	}
	// "\n\n" → Return, Return
	got = TextUnits("\n\n")
	if !unitsEqual(got, []TextUnit{{Key: KeyReturn}, {Key: KeyReturn}}) {
		t.Fatalf("\\n\\n → %v", got)
	}
	// tab → Tab
	got = TextUnits("\t")
	if !unitsEqual(got, []TextUnit{{Key: KeyTab}}) {
		t.Fatalf("tab → %v", got)
	}
	// "😀" → two Packet units with Lead first
	got = TextUnits("😀")
	if len(got) != 2 || UnitKinds(got)[0] != UnitLead || UnitKinds(got)[1] != UnitText {
		t.Fatalf("😀 → %v kinds %v", got, UnitKinds(got))
	}
	if got[0].Packet != 0xD83D || got[1].Packet != 0xDE00 {
		t.Fatalf("😀 packets = %04x %04x", got[0].Packet, got[1].Packet)
	}
}

func TestUnitKinds(t *testing.T) {
	kinds := UnitKinds(TextUnits("ab\t\r\nc"))
	want := []UnitKind{UnitText, UnitText, UnitKey, UnitKey, UnitText}
	if !reflect.DeepEqual(kinds, want) {
		t.Fatalf("kinds = %v, want %v", kinds, want)
	}
}
