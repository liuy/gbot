package engine

import (
	"fmt"
	"strings"
)

// Node rendering, port of uia/mod.rs format_node_line / control_type_name.
// The same markdown format as the macOS AX tree:
//
//	INDENT- [N] ControlType "Name" [value="..." id=... selected=true actions=[...]]
//	INDENT- ControlType "Name" = "Value" [id=... enabled=false]  (display-only rows)
//
// ControlTypeName maps a UIA ControlType id to its row name; unknown ids
// render as "Unknown".
func ControlTypeName(id int32) string {
	switch id {
	case 50000:
		return "Button"
	case 50001:
		return "Calendar"
	case 50002:
		return "CheckBox"
	case 50003:
		return "ComboBox"
	case 50004:
		return "Edit"
	case 50005:
		return "Hyperlink"
	case 50006:
		return "Image"
	case 50007:
		return "ListItem"
	case 50008:
		return "List"
	case 50009:
		return "Menu"
	case 50010:
		return "MenuBar"
	case 50011:
		return "MenuItem"
	case 50012:
		return "ProgressBar"
	case 50013:
		return "RadioButton"
	case 50014:
		return "ScrollBar"
	case 50015:
		return "Slider"
	case 50016:
		return "Spinner"
	case 50017:
		return "StatusBar"
	case 50018:
		return "Tab"
	case 50019:
		return "TabItem"
	case 50020:
		return "Text"
	case 50021:
		return "ToolBar"
	case 50022:
		return "ToolTip"
	case 50023:
		return "Tree"
	case 50024:
		return "TreeItem"
	case 50025:
		return "Custom"
	case 50026:
		return "Group"
	case 50027:
		return "Thumb"
	case 50028:
		return "DataGrid"
	case 50029:
		return "DataItem"
	case 50030:
		return "Document"
	case 50031:
		return "SplitButton"
	case 50032:
		return "Window"
	case 50033:
		return "Pane"
	case 50034:
		return "Header"
	case 50035:
		return "HeaderItem"
	case 50036:
		return "Table"
	case 50037:
		return "TitleBar"
	case 50038:
		return "Separator"
	case 50039:
		return "SemanticZoom"
	case 50040:
		return "AppBar"
	default:
		return "Unknown"
	}
}

// boolPtr is a small helper for building Nodes in tests and walkers.
func boolPtr(v bool) *bool { return &v }

// FormatNodeLine renders one node row (indexed rows carry [N]; display-only
// rows carry their value after an `=`). A password field is marked with
// `password` and its value is never echoed.
func FormatNodeLine(n *Node) string {
	var s strings.Builder
	if n.Index >= 0 {
		fmt.Fprintf(&s, "- [%d] %s", n.Index, n.ControlType)
		if n.Name != "" {
			fmt.Fprintf(&s, " %q", n.Name)
		}
		var attrs []string
		if n.Value != "" {
			attrs = append(attrs, fmt.Sprintf("value=%q", n.Value))
		}
		if n.AutomationID != "" {
			attrs = append(attrs, "id="+n.AutomationID)
		}
		if n.HelpText != "" {
			attrs = append(attrs, "help="+n.HelpText)
		}
		if n.Enabled != nil && !*n.Enabled {
			attrs = append(attrs, "enabled=false")
		}
		if n.Selected != nil {
			attrs = append(attrs, fmt.Sprintf("selected=%v", *n.Selected))
		}
		if n.IsPassword != nil && *n.IsPassword {
			attrs = append(attrs, "password")
		}
		if len(n.Actions) > 0 {
			attrs = append(attrs, "actions=["+strings.Join(n.Actions, ",")+"]")
		}
		if len(attrs) > 0 {
			fmt.Fprintf(&s, " [%s]", strings.Join(attrs, " "))
		}
		return s.String()
	}
	fmt.Fprintf(&s, "- %s", n.ControlType)
	if n.Name != "" {
		fmt.Fprintf(&s, " %q", n.Name)
	}
	if n.Value != "" {
		fmt.Fprintf(&s, " = %q", n.Value)
	}
	var attrs []string
	if n.AutomationID != "" {
		attrs = append(attrs, "id="+n.AutomationID)
	}
	if n.Enabled != nil && !*n.Enabled {
		attrs = append(attrs, "enabled=false")
	}
	if n.Selected != nil {
		attrs = append(attrs, fmt.Sprintf("selected=%v", *n.Selected))
	}
	if n.IsPassword != nil && *n.IsPassword {
		attrs = append(attrs, "password")
	}
	if len(attrs) > 0 {
		fmt.Fprintf(&s, " [%s]", strings.Join(attrs, " "))
	}
	return s.String()
}

// RenderLines renders (depth, row) pairs with two spaces of indent per depth
// (upstream render_lines).
func RenderLines(lines []WalkRow) string {
	var out strings.Builder
	for _, l := range lines {
		out.WriteString(strings.Repeat("  ", l.Depth))
		out.WriteString(l.Row)
		out.WriteString("\n")
	}
	return out.String()
}

// TextEntryIsPassword keeps IsPassword where it carries information: always
// when it is true, and as an explicit false only on Edit controls, the
// control type UIA gives a password field (upstream text_entry_is_password).
func TextEntryIsPassword(isPassword *bool, controlType string) *bool {
	switch {
	case isPassword == nil:
		return nil
	case *isPassword:
		return boolPtr(true)
	case controlType == "Edit":
		return boolPtr(false)
	default:
		return nil
	}
}

// RedactPasswordValue drops an element's value when it reports itself as a
// password field, so a provider that does not blank Value cannot leak the
// secret through value, the label fallback, or the Markdown row.
func RedactPasswordValue(value string, hasValue bool, isPassword *bool) (string, bool) {
	if isPassword != nil && *isPassword {
		return "", false
	}
	return value, hasValue
}
