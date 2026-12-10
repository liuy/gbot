//go:build windows

package uia

import (
	"strconv"
)

// patterns.go holds the element-level UIA pattern calls the engine's tool
// layer drives through the Element seam: the live combo-box read (set_value's
// wording gate) and set_value's write. The click ladder itself lives in the
// engine (tools_actions.go clickLadder / expandElement), which wraps each
// RetainedElement rung in RunWithUWPBypass through the registered hook.

// controlTypeComboBox is UIA_ComboBoxControlTypeId (UIAutomationClient.h).
const controlTypeComboBox = 50003

// IsComboBox reads the element's live ControlType and reports whether it is
// UIA_ComboBoxControlTypeId — set_value's is_combo gate (unreadable → not a
// combo, upstream is_ok_and).
func IsComboBox(e *RetainedElement) bool {
	var combo bool
	_ = e.withElement(func(el *element) error {
		if ct, ok := el.currentControlType(); ok && ct == controlTypeComboBox {
			combo = true
		}
		return nil
	})
	return combo
}

// SetPatternValue is set_value's write (tools/set_value.rs): a failed
// ValuePattern.SetValue falls through to RangeValuePattern (sliders /
// progress bars; the string must parse as f64); neither pattern is the
// tool's final refusal. Returns the pattern name that accepted the write.
func SetPatternValue(host uint64, e *RetainedElement, idx int, v string) (string, error) {
	var used string
	err := e.withElement(func(el *element) error {
		if raw, ok := el.getCurrentPattern(patternValue); ok {
			if RunWithUWPBypass(host, func() bool {
				defer releaseCOM(raw)
				return (&valuePattern{ptr: raw}).setValue(v)
			}) {
				used = "ValuePattern"
				return nil
			}
		}
		if raw, ok := el.getCurrentPattern(patternRangeValue); ok {
			f, parseErr := strconv.ParseFloat(v, 64)
			if parseErr != nil {
				return &uiaError{"set_value: target element exposes RangeValuePattern (Slider / " +
					"ProgressBar / numeric range). `value` must be a parseable f64; got " +
					strconv.Quote(v) + "."}
			}
			if RunWithUWPBypass(host, func() bool {
				defer releaseCOM(raw)
				return (&rangeValuePattern{ptr: raw}).setValue(f)
			}) {
				used = "RangeValuePattern"
				return nil
			}
			return &uiaError{"RangeValuePattern.SetValue failed"}
		}
		desc := "element [" + strconv.Itoa(idx) + "]"
		if role, name := e.Descriptor(); role != "" {
			desc = "element [" + strconv.Itoa(idx) + "] (" + role
			if name != "" {
				desc += " " + strconv.Quote(name)
			}
			desc += ")"
		}
		return &uiaError{"set_value: " + desc + " does not implement " +
			"ValuePattern or RangeValuePattern. For controls with TogglePattern (CheckBox) " +
			"or SelectionItemPattern (RadioButton / ComboBoxItem), use the `click` tool instead."}
	})
	return used, err
}
