// Wrapper spec tables: every wrapper the port calls, with the hand-written
// layer's doc (the live-validated "why") and the marshaling shape. The
// live-validated slot and GUID pins are the generator's ground truth —
// regeneration against a moved header fails loudly instead of mis-emitting.

package main

import (
	"fmt"
	"strings"
)

// ── type map (only the kinds our surface uses) ───────────────────────────────

type paramKind int

const (
	kIntNum     paramKind = iota // scalar/enum in, Go int32, pass uintptr(int32(x))
	kPtrIn      paramKind = iota // interface pointer in, Go unsafe.Pointer
	kStrIn      paramKind = iota // BSTR/LPCWSTR/LPCOLESTR in, Go string
	kRefGUID    paramKind = iota // REFIID/REFGUID in, Go *GUID
	kRefPropKey paramKind = iota // REFPROPERTYKEY in, Go *propertyKey
	kHwndIn     paramKind = iota // UIA_HWND in, Go uint64
	kF64In      paramKind = iota // double in (pointer marshaling; XMM caveat)
	kIfaceOut   paramKind = iota // void ** / IXxx **, unsafe.Pointer buffer
	kInt32Out   paramKind = iota // int*/enum*/CONTROLTYPEID* → int32 buffer
	kBoolOut    paramKind = iota // BOOL* → int32 buffer, result != 0
	kPidOut     paramKind = iota // DWORD* → uint32 buffer (ActivateApplication)
	kHwndOut    paramKind = iota // UIA_HWND* → uintptr buffer
	kRectOut    paramKind = iota // RECT* → uiaRect
	kBstrOut    paramKind = iota // BSTR* → unsafe.Pointer buffer + bstrToString
	kCotaskOut  paramKind = iota // LPWSTR* → CoTaskMem string
	kVariantOut paramKind = iota // VARIANT* → 24-byte aligned buffer
	kU32Out     paramKind = iota // ULONG* → uint32 buffer (Next's fetched)
	kWBuf       paramKind = iota // LPWSTR out-buffer (custom wrappers only)
	kStructIn   paramKind = iota // WIN32_FIND_DATAW* etc. (custom wrappers only)
)

var scalarIn = map[string]bool{
	"int": true, "long": true, "UINT": true, "ULONG": true, "DWORD": true,
	"WORD": true, "BOOL": true, "PROPERTYID": true, "PATTERNID": true,
	"SIGDN": true, "SFGAOF": true, "SICHINTF": true, "ACTIVATEOPTIONS": true,
	"TreeScope": true, "ScrollAmount": true, "ToggleState": true,
	"ExpandCollapseState": true,
}

var scalarPtrNames = map[string]bool{
	"int": true, "long": true, "UINT": true, "ULONG": true, "PROPERTYID": true,
	"PATTERNID": true, "CONTROLTYPEID": true, "TEXTATTRIBUTEID": true,
	"TreeScope": true, "ScrollAmount": true, "ToggleState": true,
	"ExpandCollapseState": true, "SFGAOF": true, "SIGDN": true,
}

func kindOf(t string) (paramKind, error) {
	switch t {
	case "double":
		return kF64In, nil
	case "UIA_HWND":
		return kHwndIn, nil
	case "BSTR", "LPCWSTR", "LPCOLESTR":
		return kStrIn, nil
	case "REFIID", "REFGUID":
		return kRefGUID, nil
	case "REFPROPERTYKEY":
		return kRefPropKey, nil
	case "LPWSTR":
		return kWBuf, nil
	case "WIN32_FIND_DATAW*":
		return kStructIn, nil
	case "UIA_HWND*":
		return kHwndOut, nil
	case "ULONG*":
		return kU32Out, nil
	case "DWORD*":
		return kPidOut, nil
	case "BOOL*":
		return kBoolOut, nil
	case "BSTR*":
		return kBstrOut, nil
	case "LPWSTR*":
		return kCotaskOut, nil
	case "VARIANT*":
		return kVariantOut, nil
	case "RECT*":
		return kRectOut, nil
	}
	if strings.HasSuffix(t, "**") {
		base := strings.TrimSuffix(t, "**")
		if base == "void" || strings.HasPrefix(base, "I") {
			return kIfaceOut, nil
		}
		return 0, fmt.Errorf("no kind for out-pointer type %q", t)
	}
	if strings.HasSuffix(t, "*") {
		base := strings.TrimSuffix(t, "*")
		if scalarPtrNames[base] {
			return kInt32Out, nil
		}
		if len(base) > 1 && base[0] == 'I' && base[1] >= 'A' && base[1] <= 'Z' {
			return kPtrIn, nil // IUIAutomationCondition*, IBindCtx*, ...
		}
		return 0, fmt.Errorf("no kind for pointer type %q", t)
	}
	if scalarIn[t] {
		return kIntNum, nil
	}
	if len(t) > 1 && t[0] == 'I' && t[1] >= 'A' && t[1] <= 'Z' {
		return kPtrIn, nil // IBindCtx*, IUIAutomationCondition*, ...
	}
	return 0, fmt.Errorf("no kind for type %q", t)
}

// kindGoType is the Go type a kind's caller-facing argument carries.
var kindGoType = map[paramKind]string{
	kIntNum: "int32", kPtrIn: "unsafe.Pointer", kStrIn: "string",
	kRefGUID: "*GUID", kRefPropKey: "*propertyKey", kHwndIn: "uint64",
	kF64In: "float64", kWBuf: "[]uint16", kStructIn: "unsafe.Pointer",
}

func isOutKind(k paramKind) bool {
	switch k {
	case kIfaceOut, kInt32Out, kBoolOut, kPidOut, kHwndOut, kRectOut,
		kBstrOut, kCotaskOut, kVariantOut, kU32Out:
		return true
	}
	return false
}

// ── spec types ───────────────────────────────────────────────────────────────

type fixedArg struct {
	idx     int    // 0-based header param index (This excluded)
	expr    string // Go expression passed for the arg
	comment string
}

type argSpec struct {
	name   string
	goType string
}

type wrapperSpec struct {
	iface  string
	method string // header name
	recv   string // wrapper struct, e.g. "element"
	name   string // Go method name
	goArgs []argSpec
	fixed  []fixedArg
	shape  string // bool|ptrNil|i32|u32|boolVal|hwnd|rect|bstr|cotask|variant|pidOut|custom
	doc    string // extra "why" lines carried from the hand-written layer
}

// ── pins ─────────────────────────────────────────────────────────────────────

// slotPin carries the live-validated slot numbers (the spike callSlot table
// plus the TestVtables_* static pins). Every wrapper spec needs an entry:
// checkSlots fails a spec that has none.
var slotPin = map[string]int{
	"IUIAutomation.ElementFromHandle":                              6,
	"IUIAutomation.GetRootElement":                                 5,
	"IUIAutomation.get_ControlViewWalker":                          14,
	"IUIAutomation.get_RawViewWalker":                              16,
	"IUIAutomation.get_ControlViewCondition":                       18,
	"IUIAutomation.CreateCacheRequest":                             20,
	"IUIAutomation.CreateTrueCondition":                            21,
	"IUIAutomationCacheRequest.AddProperty":                        3,
	"IUIAutomationCacheRequest.AddPattern":                         4,
	"IUIAutomationCacheRequest.get_TreeScope":                      6,
	"IUIAutomationCacheRequest.put_TreeScope":                      7,
	"IUIAutomationCacheRequest.get_TreeFilter":                     8,
	"IUIAutomationCacheRequest.put_TreeFilter":                     9,
	"IUIAutomationElement.SetFocus":                                3,
	"IUIAutomationElement.FindAll":                                 6,
	"IUIAutomationElement.BuildUpdatedCache":                       9,
	"IUIAutomationElement.GetCurrentPropertyValue":                 10,
	"IUIAutomationElement.GetCachedPropertyValue":                  12,
	"IUIAutomationElement.GetCachedPropertyValueEx":                13,
	"IUIAutomationElement.GetCurrentPattern":                       16,
	"IUIAutomationElement.GetCachedPattern":                        17,
	"IUIAutomationElement.GetCachedChildren":                       19,
	"IUIAutomationElement.get_CurrentProcessId":                    20,
	"IUIAutomationElement.get_CurrentControlType":                  21,
	"IUIAutomationElement.get_CurrentHasKeyboardFocus":             26,
	"IUIAutomationElement.get_CurrentIsEnabled":                    28,
	"IUIAutomationElement.get_CurrentNativeWindowHandle":           36,
	"IUIAutomationElement.get_CurrentIsOffscreen":                  38,
	"IUIAutomationElement.get_CurrentBoundingRectangle":            43,
	"IUIAutomationElement.get_CachedControlType":                   53,
	"IUIAutomationElement.get_CachedName":                          55,
	"IUIAutomationElement.get_CachedBoundingRectangle":             75,
	"IUIAutomationElementArray.get_Length":                         3,
	"IUIAutomationElementArray.GetElement":                         4,
	"IUIAutomationTreeWalker.GetParentElement":                     3,
	"IUIAutomationInvokePattern.Invoke":                            3,
	"IUIAutomationTogglePattern.Toggle":                            3,
	"IUIAutomationTogglePattern.get_CachedToggleState":             5,
	"IUIAutomationSelectionItemPattern.Select":                     3,
	"IUIAutomationSelectionItemPattern.get_CachedIsSelected":       8,
	"IUIAutomationExpandCollapsePattern.Expand":                    3,
	"IUIAutomationExpandCollapsePattern.Collapse":                  4,
	"IUIAutomationValuePattern.SetValue":                           3,
	"IUIAutomationRangeValuePattern.SetValue":                      3,
	"IUIAutomationScrollPattern.Scroll":                            3,
	"IUIAutomationScrollPattern.get_CurrentHorizontallyScrollable": 9,
	"IUIAutomationScrollPattern.get_CurrentVerticallyScrollable":   10,
	"IUIAutomationScrollItemPattern.ScrollIntoView":                3,
	"IShellLinkW.GetPath":                                          3,
	"IShellLinkW.GetArguments":                                     10,
	"IPersistFile.Load":                                            5,
	"IShellItem.BindToHandler":                                     3,
	"IShellItem.GetDisplayName":                                    5,
	"IShellItem2.GetString":                                        17,
	"IEnumShellItems.Next":                                         3,
	"IApplicationActivationManager.ActivateApplication":            3,
}

// guidPin carries the live-validated GUID values; the emitted literals are
// the parsed header values, and generation fails if the two disagree.
// PKEY_AppUserModel_ID is "fmtid:pid".
var guidPin = map[string]string{
	"CUIAutomation":                      "ff48dba4-60ef-4201-aa87-54103eef594e",
	"IUIAutomation":                      "30cbe57d-d9d0-452a-ab13-7ac5ac4825ee",
	"IUIAutomationElement":               "d22108aa-8ac5-49a5-837b-37bbb3d7591e",
	"IUIAutomationElementArray":          "14314595-b4bc-4055-95f2-58f2e42c9855",
	"IUIAutomationTreeWalker":            "4042c624-389c-4afc-a630-9df854a541fc",
	"IUIAutomationCacheRequest":          "b32a92b5-bc25-4078-9c08-d7ee95c48e03",
	"IUIAutomationInvokePattern":         "fb377fbe-8ea6-46d5-9c73-6499642d3059",
	"IUIAutomationTogglePattern":         "94cf8058-9b8d-4ab9-8bfd-4cd0a33c8c70",
	"IUIAutomationSelectionItemPattern":  "a8efa66a-0fda-421a-9194-38021f3578ea",
	"IUIAutomationExpandCollapsePattern": "619be086-1f4e-4ee4-bafa-210128738730",
	"IUIAutomationValuePattern":          "a94cd8b1-0844-4cd6-9d2d-640537ab39e9",
	"IUIAutomationRangeValuePattern":     "59213f4f-7346-49e5-b120-80555987a148",
	"IUIAutomationScrollPattern":         "88f4d42a-e881-459d-a77c-73bbbb7e02dc",
	"IUIAutomationScrollItemPattern":     "b488300f-d015-4f19-9c29-bb595e3645ef",
	"ShellLink":                          "00021401-0000-0000-c000-000000000046",
	"ApplicationActivationManager":       "45ba127d-10a8-46ea-8ab7-56ea9078943c",
	"IShellLinkW":                        "000214f9-0000-0000-c000-000000000046",
	"IPersistFile":                       "0000010b-0000-0000-c000-000000000046",
	"IShellItem":                         "43826d1e-e718-42ee-bc55-a1e261c37bfe",
	"IShellItem2":                        "7e9fb0d3-919f-4307-ab2e-9b1860310c93",
	"IEnumShellItems":                    "70629033-e363-4a28-a567-0db78006e6d7",
	"IApplicationActivationManager":      "2e941141-7f97-4756-ba1d-9decde894a3d",
	"BHID_EnumItems":                     "94f60519-2850-4924-aa5a-d15e84868039",
	"PKEY_AppUserModel_ID":               "9f4c2855-9f79-4b39-a8d0-e1d42de1d5f3:5",
}

// guidDecl names the emitted Go identifiers (hand-written names preserved so
// the surrounding packages and tests compile unchanged). uia owns the first
// 14 entries, launch the rest.
var guidDecl = []guidDeclT{
	{"clsidCUIAutomation", "UIAutomationClient.h", "CUIAutomation", "CLSID_CUIAutomation"},
	{"iidIUIAutomation", "UIAutomationClient.h", "IUIAutomation", ""},
	{"iidIUIAutomationElement", "UIAutomationClient.h", "IUIAutomationElement", ""},
	{"iidIUIAutomationElementArray", "UIAutomationClient.h", "IUIAutomationElementArray", ""},
	{"iidIUIAutomationTreeWalker", "UIAutomationClient.h", "IUIAutomationTreeWalker", ""},
	{"iidIUIAutomationCacheRequest", "UIAutomationClient.h", "IUIAutomationCacheRequest", ""},
	{"iidIUIAutomationInvokePattern", "UIAutomationClient.h", "IUIAutomationInvokePattern", ""},
	{"iidIUIAutomationTogglePattern", "UIAutomationClient.h", "IUIAutomationTogglePattern", ""},
	{"iidIUIAutomationSelectionItemPattern", "UIAutomationClient.h", "IUIAutomationSelectionItemPattern", ""},
	{"iidIUIAutomationExpandCollapsePattern", "UIAutomationClient.h", "IUIAutomationExpandCollapsePattern", ""},
	{"iidIUIAutomationValuePattern", "UIAutomationClient.h", "IUIAutomationValuePattern", ""},
	{"iidIUIAutomationRangeValuePattern", "UIAutomationClient.h", "IUIAutomationRangeValuePattern", ""},
	{"iidIUIAutomationScrollPattern", "UIAutomationClient.h", "IUIAutomationScrollPattern", ""},
	{"iidIUIAutomationScrollItemPattern", "UIAutomationClient.h", "IUIAutomationScrollItemPattern", ""},
	{"clsidShellLink", "ShObjIdl_core.h", "ShellLink", "CLSID_ShellLink"},
	{"clsidAppActivationManager", "ShObjIdl_core.h", "ApplicationActivationManager", "CLSID_ApplicationActivationManager"},
	{"iidIShellLinkW", "ShObjIdl_core.h", "IShellLinkW", ""},
	{"iidIPersistFile", "ObjIdl.h", "IPersistFile", ""},
	{"iidIShellItem", "ShObjIdl_core.h", "IShellItem", ""},
	{"iidIShellItem2", "ShObjIdl_core.h", "IShellItem2", ""},
	{"iidIEnumShellItems", "ShObjIdl_core.h", "IEnumShellItems", ""},
	{"iidIApplicationActivationManager", "ShObjIdl_core.h", "IApplicationActivationManager", ""},
	{"bhidEnumItems", "ShlGuid.h", "BHID_EnumItems", "BHID_EnumItems (DEFINE_GUID)"},
}

// uiaIfaces / launchIfaces are the interfaces whose vtables are emitted (the
// port's surface; everything else in the headers is untouched).
var uiaIfaces = []string{
	"IUIAutomation", "IUIAutomationCacheRequest", "IUIAutomationElement",
	"IUIAutomationElementArray", "IUIAutomationTreeWalker",
	"IUIAutomationInvokePattern", "IUIAutomationTogglePattern",
	"IUIAutomationSelectionItemPattern", "IUIAutomationExpandCollapsePattern",
	"IUIAutomationValuePattern", "IUIAutomationRangeValuePattern",
	"IUIAutomationScrollPattern", "IUIAutomationScrollItemPattern",
}

var launchIfaces = []string{
	"IShellLinkW", "IPersistFile", "IShellItem", "IShellItem2",
	"IEnumShellItems", "IApplicationActivationManager",
}

// ifaceDoc carries the hand-written struct comments (the trap notes).
var ifaceDoc = map[string]string{
	"IUIAutomationCacheRequest": `Traps: 5 is Clone (calling put_TreeScope at
// 5 would clone with TreeScope_Subtree as an out-pointer); 8 is
// get_TreeFilter (put_TreeFilter at 7 would have written put_TreeScope).`,
	"IUIAutomationElement": `The highest slot the port calls is 75
// (get_CachedBoundingRectangle); the remaining rows are named placeholders so
// the header order diffs against this list 1:1. Traps: 14 is
// GetCurrentPatternAs (NOT GetCurrentPattern — that is 16), 15 is
// GetCachedPatternAs, and the cached getters 53/55/75 are where silent
// wrong-slot reads would show up.`,
}

// ── UIA wrappers (pkg/cua/engine/uia) ────────────────────────────────────────

func uiaSpecs() []wrapperSpec {
	return []wrapperSpec{
		{iface: "IUIAutomation", method: "ElementFromHandle", recv: "uiAutomation", name: "elementFromHandle",
			goArgs: []argSpec{{"hwnd", "uint64"}}, shape: "ptrNil"},
		{iface: "IUIAutomation", method: "GetRootElement", recv: "uiAutomation", name: "getRootElement", shape: "ptrNil"},
		{iface: "IUIAutomation", method: "get_ControlViewWalker", recv: "uiAutomation", name: "getControlViewWalker", shape: "ptrNil"},
		{iface: "IUIAutomation", method: "get_RawViewWalker", recv: "uiAutomation", name: "getRawViewWalker", shape: "ptrNil"},
		{iface: "IUIAutomation", method: "get_ControlViewCondition", recv: "uiAutomation", name: "getControlViewCondition", shape: "ptrNil"},
		{iface: "IUIAutomation", method: "CreateCacheRequest", recv: "uiAutomation", name: "createCacheRequest", shape: "ptrNil"},
		{iface: "IUIAutomation", method: "CreateTrueCondition", recv: "uiAutomation", name: "createTrueCondition", shape: "ptrNil"},

		{iface: "IUIAutomationCacheRequest", method: "AddProperty", recv: "cacheRequest", name: "addProperty",
			goArgs: []argSpec{{"propID", "int32"}}, shape: "bool"},
		{iface: "IUIAutomationCacheRequest", method: "AddPattern", recv: "cacheRequest", name: "addPattern",
			goArgs: []argSpec{{"patternID", "int32"}}, shape: "bool"},
		{iface: "IUIAutomationCacheRequest", method: "put_TreeScope", recv: "cacheRequest", name: "putTreeScope",
			goArgs: []argSpec{{"scope", "int32"}}, shape: "bool"},
		{iface: "IUIAutomationCacheRequest", method: "get_TreeScope", recv: "cacheRequest", name: "getTreeScope",
			shape: "i32", doc: "the vtable test's round-trip read."},
		{iface: "IUIAutomationCacheRequest", method: "put_TreeFilter", recv: "cacheRequest", name: "putTreeFilter",
			goArgs: []argSpec{{"condition", "unsafe.Pointer"}}, shape: "bool"},
		{iface: "IUIAutomationCacheRequest", method: "get_TreeFilter", recv: "cacheRequest", name: "getTreeFilter",
			shape: "ptrNil", doc: "the vtable test's round-trip read."},

		{iface: "IUIAutomationElement", method: "BuildUpdatedCache", recv: "element", name: "buildUpdatedCache",
			goArgs: []argSpec{{"req", "unsafe.Pointer"}}, shape: "ptrNil"},
		{iface: "IUIAutomationElement", method: "GetCachedPropertyValue", recv: "element", name: "getCachedPropertyValue",
			goArgs: []argSpec{{"propID", "int32"}}, shape: "variant",
			doc: `the VARIANT is a 24-byte struct on amd64; the out slot is
// the whole VARIANT (the callers' variantType/variantBSTR/variantBool take
// its address), not an 8-byte pointer slot.`},
		{iface: "IUIAutomationElement", method: "GetCachedPropertyValueEx", recv: "element", name: "getCachedPropertyValueEx",
			goArgs: []argSpec{{"propID", "int32"}}, shape: "variant",
			fixed: []fixedArg{{1, "1", "ignore-default flag"}},
			doc: `carries the ignore-default flag for IsPassword: the
// plain getter substitutes the property's default false for an unsupported
// property, which would report an unknown field as known not to be a
// password field.`},
		{iface: "IUIAutomationElement", method: "GetCurrentPattern", recv: "element", name: "getCurrentPattern", shape: "ptrNil",
			goArgs: []argSpec{{"patternID", "int32"}},
			doc:    "three args; 14 is GetCurrentPatternAs."},
		{iface: "IUIAutomationElement", method: "GetCachedPattern", recv: "element", name: "getCachedPattern", shape: "ptrNil",
			goArgs: []argSpec{{"patternID", "int32"}},
			doc:    "three args; 15 is GetCachedPatternAs."},
		{iface: "IUIAutomationElement", method: "GetCachedChildren", recv: "element", name: "getCachedChildren", shape: "custom"},
		{iface: "IUIAutomationElement", method: "get_CachedControlType", recv: "element", name: "cachedControlType", shape: "i32"},
		{iface: "IUIAutomationElement", method: "get_CurrentControlType", recv: "element", name: "currentControlType", shape: "i32",
			doc: `set_value's is_combo check — upstream
// CurrentControlType == UIA_ComboBoxControlTypeId.`},
		{iface: "IUIAutomationElement", method: "get_CachedName", recv: "element", name: "cachedName", shape: "bstr"},
		{iface: "IUIAutomationElement", method: "get_CachedBoundingRectangle", recv: "element", name: "cachedBoundingRectangle", shape: "rect",
			doc: `UIA_RECT is the Win32 RECT — four LONGs, not
// doubles (UIAutomationClient.h __RPC__out RECT; windows-rs Foundation::RECT).
// A float64-shaped out leaves the callee's 16-byte int write half-reinterpreted
// as denormals.`},
		{iface: "IUIAutomationElement", method: "get_CurrentBoundingRectangle", recv: "element", name: "currentBoundingRectangle", shape: "rect",
			doc: "the live rect the scroll path reads."},
		{iface: "IUIAutomationElement", method: "get_CurrentIsOffscreen", recv: "element", name: "currentIsOffscreen", shape: "boolVal",
			doc: `the header's getter takes a 4-byte BOOL* (not a
// 2-byte VARIANT_BOOL*); the buffer is int32 for exactly that reason.`},
		{iface: "IUIAutomationElement", method: "get_CurrentNativeWindowHandle", recv: "element", name: "currentNativeWindowHandle", shape: "hwnd"},
		{iface: "IUIAutomationElement", method: "get_CurrentHasKeyboardFocus", recv: "element", name: "currentHasKeyboardFocus", shape: "boolVal",
			doc: "the focus read-back poll."},
		{iface: "IUIAutomationElement", method: "get_CurrentIsEnabled", recv: "element", name: "currentIsEnabled", shape: "boolVal"},
		{iface: "IUIAutomationElement", method: "get_CurrentProcessId", recv: "element", name: "currentProcessId", shape: "u32",
			doc: "the walk_root_by_pid fallback's match read."},
		{iface: "IUIAutomationElement", method: "SetFocus", recv: "element", name: "setFocus", shape: "bool"},
		{iface: "IUIAutomationElement", method: "FindAll", recv: "element", name: "findAll",
			goArgs: []argSpec{{"scope", "int32"}, {"condition", "unsafe.Pointer"}}, shape: "ptrNil",
			doc: "walk_root_by_pid's root child scan."},

		{iface: "IUIAutomationElementArray", method: "get_Length", recv: "elementArray", name: "length", shape: "i32"},
		{iface: "IUIAutomationElementArray", method: "GetElement", recv: "elementArray", name: "elementAt",
			goArgs: []argSpec{{"i", "int32"}}, shape: "ptrNil",
			doc: "the returned element carries one reference."},

		{iface: "IUIAutomationTreeWalker", method: "GetParentElement", recv: "treeWalker", name: "getParentElement",
			goArgs: []argSpec{{"el", "unsafe.Pointer"}}, shape: "ptrNil"},

		{iface: "IUIAutomationInvokePattern", method: "Invoke", recv: "invokePattern", name: "invoke", shape: "bool"},
		{iface: "IUIAutomationTogglePattern", method: "Toggle", recv: "togglePattern", name: "toggle", shape: "bool"},
		{iface: "IUIAutomationTogglePattern", method: "get_CachedToggleState", recv: "togglePattern", name: "cachedToggleState", shape: "i32",
			doc: "4 would read the live state."},
		{iface: "IUIAutomationSelectionItemPattern", method: "Select", recv: "selectionItemPattern", name: "select_", shape: "bool"},
		{iface: "IUIAutomationSelectionItemPattern", method: "get_CachedIsSelected", recv: "selectionItemPattern", name: "cachedIsSelected", shape: "boolVal",
			doc: "6 would read the live state."},
		{iface: "IUIAutomationExpandCollapsePattern", method: "Expand", recv: "expandCollapsePattern", name: "expand", shape: "bool"},
		{iface: "IUIAutomationExpandCollapsePattern", method: "Collapse", recv: "expandCollapsePattern", name: "collapse", shape: "bool",
			doc: "the vtable test closes the combo's dropdown with it."},
		{iface: "IUIAutomationValuePattern", method: "SetValue", recv: "valuePattern", name: "setValue",
			goArgs: []argSpec{{"v", "string"}}, shape: "bool",
			doc: `the header's [in] BSTR is passed as a NUL-terminated
// UTF-16 pointer, as the live-validated hand-written call (the callee reads
// it as a string value, not a length-prefixed BSTR allocation).`},
		{iface: "IUIAutomationRangeValuePattern", method: "SetValue", recv: "rangeValuePattern", name: "setValue",
			goArgs: []argSpec{{"v", "float64"}}, shape: "bool",
			doc: `SyscallN can only drive integer registers, so a double
// argument cannot be passed in the x64 XMM slot the ABI reserves for it —
// the address of v is passed, exactly as the hand-written call did. Slider
// writes through this rung are therefore not ABI-correct; preserved for
// hand-written parity and flagged for the same reason.`},
		{iface: "IUIAutomationScrollPattern", method: "Scroll", recv: "scrollPattern", name: "scroll",
			goArgs: []argSpec{{"horizontalAmount", "int32"}, {"verticalAmount", "int32"}}, shape: "bool"},
		{iface: "IUIAutomationScrollPattern", method: "get_CurrentVerticallyScrollable", recv: "scrollPattern", name: "currentVerticallyScrollable", shape: "boolVal",
			doc: "11-16 are the cached getters."},
		{iface: "IUIAutomationScrollPattern", method: "get_CurrentHorizontallyScrollable", recv: "scrollPattern", name: "currentHorizontallyScrollable", shape: "boolVal"},
		{iface: "IUIAutomationScrollItemPattern", method: "ScrollIntoView", recv: "scrollItemPattern", name: "scrollIntoView", shape: "bool"},
	}
}

// ── launch wrappers (pkg/cua/engine/launch) ──────────────────────────────────

func launchSpecs() []wrapperSpec {
	return []wrapperSpec{
		{iface: "IShellLinkW", method: "GetPath", recv: "shellLink", name: "getPath", shape: "custom"},
		{iface: "IShellLinkW", method: "GetArguments", recv: "shellLink", name: "getArguments", shape: "custom"},
		{iface: "IPersistFile", method: "Load", recv: "persistFile", name: "load",
			goArgs: []argSpec{{"path", "string"}}, shape: "bool",
			fixed: []fixedArg{{1, "0", "STGM_READ"}},
			doc:   "4 would read IsDirty; 3 is the inherited GetClassID."},
		{iface: "IShellItem", method: "BindToHandler", recv: "shellItem", name: "bindToEnumItems", shape: "custom"},
		{iface: "IShellItem", method: "GetDisplayName", recv: "shellItem", name: "getDisplayName",
			shape: "cotask",
			fixed: []fixedArg{{0, "sigdnNormalDisplay", "SIGDN_NORMALDISPLAY"}}},
		{iface: "IShellItem2", method: "GetString", recv: "shellItem", name: "getString",
			goArgs: []argSpec{{"key", "*propertyKey"}}, shape: "custom"},
		{iface: "IEnumShellItems", method: "Next", recv: "enumShellItems", name: "next", shape: "custom"},
		{iface: "IApplicationActivationManager", method: "ActivateApplication", recv: "activationManager", name: "activateApplication",
			goArgs: []argSpec{{"aumid", "string"}, {"arguments", "string"}}, shape: "pidOut",
			fixed: []fixedArg{{2, "0", "AO_NONE"}},
			doc: `returns the pid of the activated app. Both string
// arguments are forwarded from the header signature — the hand-written
// wrapper dropped ` + "`arguments`" + `, shifting options/pid one position left (the
// live path in uwp.go never used it).`},
	}
}
