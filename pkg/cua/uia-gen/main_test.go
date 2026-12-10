package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The generator's own root resolution: the tools/ → pkg/cua move broke the
// level count, and only a binary run noticed. Pin it directly.
func TestRepoRootResolvesVendoredHeaders(t *testing.T) {
	root := repoRoot()
	hdr := filepath.Join(root, "pkg", "cua", "engine", "uia", "testdata", "UIAutomationClient.h")
	if _, err := os.Stat(hdr); err != nil {
		t.Fatalf("repoRoot()=%q does not resolve the vendored headers: %v", root, err)
	}
}

// repoRoot locates the checkout from the test file's own path.
func testRepoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}

func parseVendored(t *testing.T) map[string]*header {
	t.Helper()
	dir := filepath.Join(testRepoRoot(t), "pkg", "cua", "engine", "uia", "testdata")
	headers := map[string]*header{}
	for _, name := range []string{"UIAutomationClient.h", "ShObjIdl_core.h", "ObjIdl.h", "ShlGuid.h", "propkey.h"} {
		h, err := parseHeader(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		headers[name] = h
	}
	return headers
}

// TestParseSlots pins the parsed vtable slot of every wrapped method against
// the live-validated table — the same check generation enforces, so a header
// or parser regression is visible from Linux alone.
func TestParseSlots(t *testing.T) {
	headersAll = parseVendored(t)
	uiaWrappers := uiaSpecs()
	launchWrappers := launchSpecs()
	for _, s := range append(append([]wrapperSpec{}, uiaWrappers...), launchWrappers...) {
		slot, it, _ := resolve(s)
		want, ok := slotPin[s.iface+"."+s.method]
		if !ok {
			t.Fatalf("%s.%s has no live-validated slot pin", s.iface, s.method)
		}
		if slot != want {
			t.Fatalf("%s.%s parsed at slot %d, want the live-validated %d", s.iface, s.method, slot, want)
		}
		if slot < iunknownCount || slot >= len(it.methods) {
			t.Fatalf("%s.%s: slot %d outside the parsed vtable (%d methods)", s.iface, s.method, slot, len(it.methods))
		}
	}
}

// TestParseGUIDs pins the parsed GUID bytes against the live-validated
// literals the hand-written layer carried.
func TestParseGUIDs(t *testing.T) {
	exitOnFatal = false
	defer func() { exitOnFatal = true }()
	headersAll = parseVendored(t)
	checkGUIDPins(headersAll) // fatal()s on mismatch; reaching here is success
	// The parser must produce byte-exact literals: CUIAutomation's Data4
	// skips the dash at position 23 (a wrong slice lands "-5" in a byte).
	g, err := parseGUIDString(headersAll["UIAutomationClient.h"].classes["CUIAutomation"])
	if err != nil {
		t.Fatalf("parseGUIDString(CUIAutomation): %v", err)
	}
	want := [8]byte{0xaa, 0x87, 0x54, 0x10, 0x3e, 0xef, 0x59, 0x4e}
	if g.d1 != 0xff48dba4 || g.d2 != 0x60ef || g.d3 != 0x4201 || g.d4 != want {
		t.Fatalf("CUIAutomation parsed as %s, want ff48dba4-60ef-4201-aa87-54103eef594e", g.String())
	}
	if headersAll["propkey.h"].propkeys["PKEY_AppUserModel_ID"].pid != 5 {
		t.Fatalf("PKEY_AppUserModel_ID pid = %d, want 5", headersAll["propkey.h"].propkeys["PKEY_AppUserModel_ID"].pid)
	}
}

// TestGenerateIsCommitted regenerates both files and requires them
// byte-identical to the committed output: the tool, the vendored headers and
// the checked-in source can never drift apart.
func TestGenerateIsCommitted(t *testing.T) {
	headersAll = parseVendored(t)
	uiaWrappers := uiaSpecs()
	launchWrappers := launchSpecs()
	checkSlots(headersAll, uiaWrappers, launchWrappers)
	wantUia := emitUia(headersAll, uiaWrappers)
	wantLaunch := emitLaunch(headersAll, launchWrappers)

	root := testRepoRoot(t)
	pairs := [][2]string{
		{string(wantUia), filepath.Join(root, "pkg", "cua", "engine", "uia", "vt_gen.go")},
		{string(wantLaunch), filepath.Join(root, "pkg", "cua", "engine", "launch", "vt_gen.go")},
	}
	for _, p := range pairs {
		got, err := os.ReadFile(p[1])
		if err != nil {
			t.Fatalf("read %s: %v", p[1], err)
		}
		if string(got) != p[0] {
			t.Fatalf("%s differs from regeneration — run go generate ./pkg/cua/engine/uia and commit the output", p[1])
		}
	}
}

// TestResolveRejectsDrift exercises the structural guards: an unknown method,
// a missing argument and a wrong Go type must each fail generation.
func TestResolveRejectsDrift(t *testing.T) {
	exitOnFatal = false
	defer func() { exitOnFatal = true }()
	headersAll = parseVendored(t)
	cases := []wrapperSpec{
		{iface: "IUIAutomation", method: "NoSuchMethod", recv: "uiAutomation", name: "nope", shape: "bool"},
		{iface: "IUIAutomation", method: "ElementFromHandle", recv: "uiAutomation", name: "elementFromHandle", shape: "ptrNil"},
		{iface: "IUIAutomation", method: "ElementFromHandle", recv: "uiAutomation", name: "elementFromHandle",
			goArgs: []argSpec{{"hwnd", "int32"}}, shape: "ptrNil"},
		{iface: "IUIAutomationElement", method: "GetCachedPropertyValue", recv: "element", name: "getCachedPropertyValue",
			goArgs: []argSpec{{"propID", "int32"}}, shape: "bool"},
	}
	// mustFatal also pins the panic type: a nil-map or index panic inside
	// resolve would otherwise pass for a rejected spec.
	for i, s := range cases {
		mustFatal(t, fmt.Sprintf("case %d (%s.%s)", i, s.iface, s.method), func() { resolve(s) })
	}
}

func TestKindOf(t *testing.T) {
	cases := []struct {
		cType string
		want  paramKind
	}{
		{"PROPERTYID", kIntNum}, {"TreeScope", kIntNum}, {"double", kF64In},
		{"UIA_HWND", kHwndIn}, {"BSTR", kStrIn}, {"LPCOLESTR", kStrIn},
		{"REFPROPERTYKEY", kRefPropKey}, {"IUIAutomationCondition*", kPtrIn},
		{"IBindCtx*", kPtrIn}, {"void**", kIfaceOut}, {"IUnknown**", kIfaceOut},
		{"int*", kInt32Out}, {"CONTROLTYPEID*", kInt32Out}, {"BOOL*", kBoolOut},
		{"DWORD*", kPidOut}, {"UIA_HWND*", kHwndOut}, {"RECT*", kRectOut},
		{"BSTR*", kBstrOut}, {"LPWSTR*", kCotaskOut}, {"VARIANT*", kVariantOut},
		{"ULONG*", kU32Out}, {"LPWSTR", kWBuf}, {"WIN32_FIND_DATAW*", kStructIn},
	}
	for _, c := range cases {
		got, err := kindOf(c.cType)
		if err != nil {
			t.Fatalf("kindOf(%q): %v", c.cType, err)
		}
		if got != c.want {
			t.Fatalf("kindOf(%q) = %v, want %v", c.cType, got, c.want)
		}
	}
	for _, bad := range []string{"", "unknown_t", "FOO*", "weird**"} {
		if _, err := kindOf(bad); err == nil {
			t.Fatalf("kindOf(%q) accepted an unknown type", bad)
		} else if !strings.Contains(err.Error(), "no kind") {
			t.Fatalf("kindOf(%q) error = %v, want a no-kind message", bad, err)
		}
	}
}

func TestParseGUIDStringMalformed(t *testing.T) {
	for _, bad := range []string{"", "short", "zzzzzzzz-60ef-4201-aa87-54103eef594e", "ff48dba4-60ef-4201-aa87-54103eef594"} {
		if _, err := parseGUIDString(bad); err == nil {
			t.Fatalf("parseGUIDString(%q) accepted a malformed GUID", bad)
		}
	}
}

func TestSplitTopLevelKeepsSalParens(t *testing.T) {
	got := splitTopLevel("_Out_writes_to_(celt, *pceltFetched) ULONG *p, int b")
	want := []string{"_Out_writes_to_(celt, *pceltFetched) ULONG *p", " int b"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("splitTopLevel = %q, want %q (the SAL paren must not split)", got, want)
	}
}

// enumHeader writes a one-entry enum header and returns the header map
// enumConst reads it from.
func enumHeader(t *testing.T, entry string) map[string]*header {
	t.Helper()
	path := filepath.Join(t.TempDir(), "enum.h")
	if err := os.WriteFile(path, []byte("typedef enum { "+entry+" } SIGDN;\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return map[string]*header{"enum.h": {path: path}}
}

// The MIDL enum literal is read in its own base: a decimal value parsed as
// hex would silently scale every constant ≥ 10 (the one shipped constant,
// SIGDN_NORMALDISPLAY, is 0 in both bases, which is exactly why the bug hid).
func TestEnumConstReadsDecimalAsDecimal(t *testing.T) {
	headers := enumHeader(t, "SIGDN_A = 10, SIGDN_B = 0x10")
	if got := enumConst(headers, "enum.h", "SIGDN_A"); got != 10 {
		t.Fatalf("enumConst(SIGDN_A = 10) = %d, want 10", got)
	}
	if got := enumConst(headers, "enum.h", "SIGDN_B"); got != 16 {
		t.Fatalf("enumConst(SIGDN_B = 0x10) = %d, want 16", got)
	}
}

// Every wrapper is locked: a spec without a live-validated slot pin must
// fail the check instead of sailing through unpinned.
func TestCheckSlotsRejectsUnpinnedWrapper(t *testing.T) {
	headersAll = parseVendored(t)
	unpinned := wrapperSpec{iface: "IUIAutomation", method: "get_ControlViewWalker", recv: "uiAutomation", name: "unlocked", shape: "ptrNil"}
	prev, ok := slotPin[unpinned.iface+"."+unpinned.method]
	if !ok {
		t.Fatalf("setup: %s.%s is not pinned", unpinned.iface, unpinned.method)
	}
	delete(slotPin, unpinned.iface+"."+unpinned.method)
	t.Cleanup(func() { slotPin[unpinned.iface+"."+unpinned.method] = prev })
	// The message is the point: an unpinned spec that slipped past the pin
	// check would still die below on slot != 0.
	msg := fatalMessage(t, "checkSlots unpinned", func() {
		checkSlots(headersAll, []wrapperSpec{unpinned})
	})
	if !strings.Contains(msg, "IUIAutomation.get_ControlViewWalker has no slot pin") {
		t.Fatalf("checkSlots fatal = %q, want the missing-pin message", msg)
	}
}

func TestSlotConstNameClash(t *testing.T) {
	specs := []wrapperSpec{
		{iface: "A", method: "setValue", recv: "valuePattern", name: "setValue"},
		{iface: "B", method: "setValue", recv: "rangeValuePattern", name: "setValue"},
	}
	names := slotConstNames(specs)
	if names["A.setValue"] != "slotSetValue" || names["B.setValue"] != "slotRangeValuePatternSetValue" {
		t.Fatalf("slotConstNames = %v, want the second setValue receiver-qualified", names)
	}
}

// TestRunRegeneratesCommittedFiles drives the full pipeline exactly as main
// does and requires the written files to equal the committed output.
func TestRunRegeneratesCommittedFiles(t *testing.T) {
	// run() fatal()s on a parse or pin failure; with exitOnFatal left true
	// that would exit the whole test binary and take every later test with it.
	exitOnFatal = false
	defer func() { exitOnFatal = true }()
	root := testRepoRoot(t)
	outDir := t.TempDir()
	uiaOut := filepath.Join(outDir, "uia", "vt_gen.go")
	launchOut := filepath.Join(outDir, "launch", "vt_gen.go")
	run(filepath.Join(root, "pkg", "cua", "engine", "uia", "testdata"), uiaOut, launchOut)
	for _, p := range [][2]string{
		{uiaOut, filepath.Join(root, "pkg", "cua", "engine", "uia", "vt_gen.go")},
		{launchOut, filepath.Join(root, "pkg", "cua", "engine", "launch", "vt_gen.go")},
	} {
		got, err := os.ReadFile(p[0])
		if err != nil {
			t.Fatalf("read %s: %v", p[0], err)
		}
		want, err := os.ReadFile(p[1])
		if err != nil {
			t.Fatalf("read %s: %v", p[1], err)
		}
		if string(got) != string(want) {
			t.Fatalf("%s != committed %s", p[0], p[1])
		}
	}
}

// mustFatal runs fn and requires its fatalPanic.
func mustFatal(t *testing.T, name string, fn func()) {
	t.Helper()
	fatalMessage(t, name, fn)
}

// fatalMessage runs fn, requires its fatalPanic and returns its message, so
// a test can pin which guard fired.
func fatalMessage(t *testing.T, name string, fn func()) string {
	t.Helper()
	exitOnFatal = false
	defer func() { exitOnFatal = true }()
	msg := ""
	func() {
		defer func() {
			p := recover()
			if p == nil {
				t.Fatalf("%s: expected a fatal, got none", name)
			}
			fp, ok := p.(fatalPanic)
			if !ok {
				t.Fatalf("%s: recovered %v, want fatalPanic", name, p)
			}
			msg = fp.Error()
		}()
		fn()
	}()
	return msg
}

func TestFatalPaths(t *testing.T) {
	headersAll = parseVendored(t)
	if msg := (fatalPanic{"x"}).Error(); msg != "x" {
		t.Fatalf("fatalPanic.Error = %q, want \"x\"", msg)
	}
	mustFatal(t, "findIface", func() { findIface(headersAll, "NoSuchIface") })
	mustFatal(t, "recvVar", func() { recvVar("nope") })
	mustFatal(t, "upperFirst", func() { upperFirst("") })
	mustFatal(t, "customBody", func() {
		customBody(wrapperSpec{iface: "A", method: "b", recv: "element", name: "c"}, 3)
	})
	mustFatal(t, "formatOutput", func() { formatOutput("this is not go source }}}") })
	mustFatal(t, "enumConst", func() {
		enumConst(headersAll, "ShObjIdl_core.h", "SIGDNNoSuchConstant")
	})
	mustFatal(t, "enumConst header", func() {
		enumConst(headersAll, "NoSuchHeader.h", "X")
	})
	// A value past uint64 is the one literal the NAME = value pattern admits
	// that ParseUint rejects: the branch must fail generation, not wrap.
	mustFatal(t, "enumConst overflow", func() {
		enumConst(enumHeader(t, "SIGDN_BIG = 0x10000000000000000"), "enum.h", "SIGDN_BIG")
	})
	mustFatal(t, "checkGUIDPins", func() {
		checkGUIDPins(map[string]*header{"UIAutomationClient.h": {ifaces: map[string]*cIface{}, classes: map[string]string{}, guids: map[string]guidParts{}, propkeys: map[string]propKeyParts{}}})
	})
	mustFatal(t, "checkSlots dup", func() {
		checkSlots(headersAll, []wrapperSpec{
			{iface: "IUIAutomation", method: "GetRootElement", recv: "uiAutomation", name: "a", shape: "ptrNil"},
			{iface: "IUIAutomation", method: "GetRootElement", recv: "uiAutomation", name: "b", shape: "ptrNil"},
		})
	})
	mustFatal(t, "checkSlots moved", func() {
		// A moved header must fail generation: pin says 5, but only a fake
		// interface listing GetRootElement at slot 9 is offered.
		fake := map[string]*header{"fake.h": {ifaces: map[string]*cIface{
			"IUIAutomation": {name: "IUIAutomation", iid: "30cbe57d-d9d0-452a-ab13-7ac5ac4825ee", base: "IUnknown", methods: []cMethod{
				{ret: "HRESULT", name: "QueryInterface"}, {ret: "ULONG", name: "AddRef"}, {ret: "ULONG", name: "Release"},
				{ret: "HRESULT", name: "X1"}, {ret: "HRESULT", name: "X2"}, {ret: "HRESULT", name: "X3"},
				{ret: "HRESULT", name: "X4"}, {ret: "HRESULT", name: "X5"}, {ret: "HRESULT", name: "GetRootElement"},
			}},
		}}}
		checkSlots(fake, []wrapperSpec{{iface: "IUIAutomation", method: "GetRootElement", recv: "uiAutomation", name: "getRootElement", shape: "ptrNil"}})
	})
}

// writeGo's two failure branches fatal() with the offending path; without
// them a regressed write would end the generator with no diagnostic.
func TestWriteGoFatalsNameThePath(t *testing.T) {
	exitOnFatal = false
	defer func() { exitOnFatal = true }()
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("create blocker: %v", err)
	}
	cases := []struct{ name, path, want string }{
		{"mkdir", filepath.Join(blocker, "sub", "vt_gen.go"), "uia-gen: mkdir " + filepath.Join(blocker, "sub")},
		{"write", dir, "uia-gen: write " + dir},
	}
	for _, tc := range cases {
		func() {
			defer func() {
				r := recover()
				fe, ok := r.(fatalPanic)
				if !ok {
					t.Fatalf("%s: recover() = %#v, want fatalPanic", tc.name, r)
				}
				if !strings.HasPrefix(fe.msg, tc.want) {
					t.Fatalf("%s: fatal = %q, want prefix %q", tc.name, fe.msg, tc.want)
				}
			}()
			writeGo(tc.path, []byte("package x\n"))
			t.Fatalf("%s: writeGo returned, want fatal", tc.name)
		}()
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("short", 10); got != "short" {
		t.Errorf("truncate(under n) = %q, want passthrough", got)
	}
	if got := truncate("12345", 5); got != "12345" {
		t.Errorf("truncate(exactly n) = %q, want unchanged", got)
	}
	if got := truncate("123456", 5); got != "12345…" {
		t.Errorf("truncate(over n) = %q, want 12345…", got)
	}
}
