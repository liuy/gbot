package engine

// Shared pacing contract for type_text key-event delivery, port of
// cua-driver-core/src/type_pacing.rs. delay_ms is not ported (always the
// batched branch), so only the chunk planner ships.

// BatchUnits is the most text units (UTF-16 units or keycodes) in one batch.
const BatchUnits = 16

// UnitKind is how the units of a text are grouped for delivery.
type UnitKind int

const (
	// UnitText is part of a batch.
	UnitText UnitKind = iota
	// UnitLead is the first half of a surrogate pair: stays in the same
	// batch as the next unit.
	UnitLead
	// UnitKey is a key that must be a real press of its own (Return, Tab).
	UnitKey
)

// PlanChunks splits kinds into delivery ranges. A UnitKey is a range of its
// own; consecutive other units share a range of at most max units, and a
// UnitLead is never separated from the unit after it. The ranges cover every
// unit exactly once, in order.
func PlanChunks(kinds []UnitKind, max int) [][2]int {
	if max < 2 {
		max = 2
	}
	var out [][2]int
	start := 0
	i := 0
	for i < len(kinds) {
		if kinds[i] == UnitKey {
			if start < i {
				out = append(out, [2]int{start, i})
			}
			out = append(out, [2]int{i, i + 1})
			i++
			start = i
			continue
		}
		end := i + 1
		if kinds[i] == UnitLead && end < len(kinds) && kinds[end] != UnitKey {
			end++
		}
		// Close the batch before this unit when it would overflow.
		if end-start > max {
			out = append(out, [2]int{start, i})
			start = i
		}
		i = end
	}
	if start < len(kinds) {
		out = append(out, [2]int{start, len(kinds)})
	}
	return out
}

// TextUnit is one readable VK_PACKET, or one Return / Tab (keyboard.rs
// TextUnit). A supplementary scalar is two Packets (high, low).
type TextUnit struct {
	// Packet is the UTF-16 code unit for VK_PACKET delivery; Key carries the
	// real key. Exactly one is set.
	Packet uint16
	Key    TextKey
}

// TextKey names the real keys text_units emits.
type TextKey int

const (
	KeyNone TextKey = iota
	KeyReturn
	KeyTab
)

// TextUnits ports keyboard.rs text_units: "\r\n" collapses to one Return,
// Tab is a real key, every other scalar becomes its UTF-16 packets.
func TextUnits(text string) []TextUnit {
	units := make([]TextUnit, 0, len(text))
	prevWasCR := false
	for _, ch := range text {
		switch {
		case ch == '\n' && prevWasCR:
			prevWasCR = false
		case ch == '\n' || ch == '\r':
			units = append(units, TextUnit{Key: KeyReturn})
			prevWasCR = ch == '\r'
		case ch == '\t':
			prevWasCR = false
			units = append(units, TextUnit{Key: KeyTab})
		default:
			prevWasCR = false
			for _, u := range utf16Units(ch) {
				units = append(units, TextUnit{Packet: u})
			}
		}
	}
	return units
}

func utf16Units(r rune) []uint16 {
	if r <= 0xFFFF && (r < 0xD800 || r > 0xDFFF) {
		return []uint16{uint16(r)}
	}
	r -= 0x10000
	return []uint16{uint16(0xD800 + (r >> 10)), uint16(0xDC00 + (r & 0x3FF))}
}

// UnitKinds is the planner's view of units: a high surrogate stays with its
// low one, and Return and Tab are batch boundaries (keyboard.rs unit_kinds).
func UnitKinds(units []TextUnit) []UnitKind {
	kinds := make([]UnitKind, len(units))
	for i, u := range units {
		switch {
		case u.Key == KeyReturn || u.Key == KeyTab:
			kinds[i] = UnitKey
		case u.Packet >= 0xD800 && u.Packet <= 0xDBFF:
			kinds[i] = UnitLead
		default:
			kinds[i] = UnitText
		}
	}
	return kinds
}
