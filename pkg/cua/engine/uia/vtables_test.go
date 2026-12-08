//go:build windows

package uia

import (
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// TestVtables_AreSane: every UIA vtable slot pinned twice —
// statically (unsafe.Offsetof == slot*8) before anything touches the desktop,
// then semantically on the test app (a runtime call through a wrong slot does
// not always crash; the assertion must be about the value).

type vtablePin struct {
	name string
	got  uintptr
	want uintptr
}

func collectAutomationPins() []vtablePin {
	var automation iUIAutomationVtbl
	var element iUIAutomationElementVtbl
	var array iUIAutomationElementArrayVtbl
	var walker iUIAutomationTreeWalkerVtbl
	var req iUIAutomationCacheRequestVtbl
	var invoke iUIAutomationInvokePatternVtbl
	var toggle iUIAutomationTogglePatternVtbl
	var selection iUIAutomationSelectionItemPatternVtbl
	var expand iUIAutomationExpandCollapsePatternVtbl
	var value iUIAutomationValuePatternVtbl
	var rangeValue iUIAutomationRangeValuePatternVtbl
	var scroll iUIAutomationScrollPatternVtbl
	var scrollItem iUIAutomationScrollItemPatternVtbl

	sz := unsafe.Sizeof(uintptr(0))
	return []vtablePin{
		{"IUIAutomation.GetRootElement", unsafe.Offsetof(automation.GetRootElement), 5 * sz},
		{"IUIAutomation.ElementFromHandle", unsafe.Offsetof(automation.ElementFromHandle), 6 * sz},
		{"IUIAutomation.get_ControlViewWalker", unsafe.Offsetof(automation.get_ControlViewWalker), 14 * sz},
		{"IUIAutomation.get_RawViewWalker", unsafe.Offsetof(automation.get_RawViewWalker), 16 * sz},
		{"IUIAutomation.get_ControlViewCondition", unsafe.Offsetof(automation.get_ControlViewCondition), 18 * sz},
		{"IUIAutomation.CreateCacheRequest", unsafe.Offsetof(automation.CreateCacheRequest), 20 * sz},
		{"IUIAutomation.CreateTrueCondition", unsafe.Offsetof(automation.CreateTrueCondition), 21 * sz},
		{"IUIAutomationElement.SetFocus", unsafe.Offsetof(element.SetFocus), 3 * sz},
		{"IUIAutomationElement.FindAll", unsafe.Offsetof(element.FindAll), 6 * sz},
		{"IUIAutomationElement.BuildUpdatedCache", unsafe.Offsetof(element.BuildUpdatedCache), 9 * sz},
		{"IUIAutomationElement.GetCurrentPropertyValue", unsafe.Offsetof(element.GetCurrentPropertyValue), 10 * sz},
		{"IUIAutomationElement.GetCachedPropertyValue", unsafe.Offsetof(element.GetCachedPropertyValue), 12 * sz},
		{"IUIAutomationElement.GetCachedPropertyValueEx", unsafe.Offsetof(element.GetCachedPropertyValueEx), 13 * sz},
		{"IUIAutomationElement.GetCurrentPattern", unsafe.Offsetof(element.GetCurrentPattern), 16 * sz},
		{"IUIAutomationElement.GetCachedPattern", unsafe.Offsetof(element.GetCachedPattern), 17 * sz},
		{"IUIAutomationElement.GetCachedChildren", unsafe.Offsetof(element.GetCachedChildren), 19 * sz},
		{"IUIAutomationElement.get_CurrentProcessId", unsafe.Offsetof(element.get_CurrentProcessId), 20 * sz},
		{"IUIAutomationElement.get_CurrentControlType", unsafe.Offsetof(element.get_CurrentControlType), 21 * sz},
		{"IUIAutomationElement.get_CurrentHasKeyboardFocus", unsafe.Offsetof(element.get_CurrentHasKeyboardFocus), 26 * sz},
		{"IUIAutomationElement.get_CurrentIsEnabled", unsafe.Offsetof(element.get_CurrentIsEnabled), 28 * sz},
		{"IUIAutomationElement.get_CurrentNativeWindowHandle", unsafe.Offsetof(element.get_CurrentNativeWindowHandle), 36 * sz},
		{"IUIAutomationElement.get_CurrentIsOffscreen", unsafe.Offsetof(element.get_CurrentIsOffscreen), 38 * sz},
		{"IUIAutomationElement.get_CurrentBoundingRectangle", unsafe.Offsetof(element.get_CurrentBoundingRectangle), 43 * sz},
		{"IUIAutomationElement.get_CachedControlType", unsafe.Offsetof(element.get_CachedControlType), 53 * sz},
		{"IUIAutomationElement.get_CachedName", unsafe.Offsetof(element.get_CachedName), 55 * sz},
		{"IUIAutomationElement.get_CachedBoundingRectangle", unsafe.Offsetof(element.get_CachedBoundingRectangle), 75 * sz},
		{"IUIAutomationElementArray.get_Length", unsafe.Offsetof(array.get_Length), 3 * sz},
		{"IUIAutomationElementArray.GetElement", unsafe.Offsetof(array.GetElement), 4 * sz},
		{"IUIAutomationTreeWalker.GetParentElement", unsafe.Offsetof(walker.GetParentElement), 3 * sz},
		{"IUIAutomationCacheRequest.AddProperty", unsafe.Offsetof(req.AddProperty), 3 * sz},
		{"IUIAutomationCacheRequest.AddPattern", unsafe.Offsetof(req.AddPattern), 4 * sz},
		{"IUIAutomationCacheRequest.get_TreeScope", unsafe.Offsetof(req.get_TreeScope), 6 * sz},
		{"IUIAutomationCacheRequest.put_TreeScope", unsafe.Offsetof(req.put_TreeScope), 7 * sz},
		{"IUIAutomationCacheRequest.get_TreeFilter", unsafe.Offsetof(req.get_TreeFilter), 8 * sz},
		{"IUIAutomationCacheRequest.put_TreeFilter", unsafe.Offsetof(req.put_TreeFilter), 9 * sz},
		{"IUIAutomationInvokePattern.Invoke", unsafe.Offsetof(invoke.Invoke), 3 * sz},
		{"IUIAutomationTogglePattern.Toggle", unsafe.Offsetof(toggle.Toggle), 3 * sz},
		{"IUIAutomationTogglePattern.get_CachedToggleState", unsafe.Offsetof(toggle.get_CachedToggleState), 5 * sz},
		{"IUIAutomationSelectionItemPattern.Select", unsafe.Offsetof(selection.Select), 3 * sz},
		{"IUIAutomationSelectionItemPattern.get_CachedIsSelected", unsafe.Offsetof(selection.get_CachedIsSelected), 8 * sz},
		{"IUIAutomationExpandCollapsePattern.Expand", unsafe.Offsetof(expand.Expand), 3 * sz},
		{"IUIAutomationExpandCollapsePattern.Collapse", unsafe.Offsetof(expand.Collapse), 4 * sz},
		{"IUIAutomationValuePattern.SetValue", unsafe.Offsetof(value.SetValue), 3 * sz},
		{"IUIAutomationRangeValuePattern.SetValue", unsafe.Offsetof(rangeValue.SetValue), 3 * sz},
		{"IUIAutomationScrollPattern.Scroll", unsafe.Offsetof(scroll.Scroll), 3 * sz},
		{"IUIAutomationScrollPattern.get_CurrentHorizontallyScrollable", unsafe.Offsetof(scroll.get_CurrentHorizontallyScrollable), 9 * sz},
		{"IUIAutomationScrollPattern.get_CurrentVerticallyScrollable", unsafe.Offsetof(scroll.get_CurrentVerticallyScrollable), 10 * sz},
		{"IUIAutomationScrollItemPattern.ScrollIntoView", unsafe.Offsetof(scrollItem.ScrollIntoView), 3 * sz},
	}
}

func TestVtables_StaticPins(t *testing.T) {
	for _, pin := range collectAutomationPins() {
		if pin.got != pin.want {
			t.Fatalf("%s at offset %d, want slot %d (a shifted struct faults or silently misreads)", pin.name, pin.got, pin.want/8)
		}
	}
}

// initCOMForTest joins the MTA on the test goroutine's thread (the vtable
// test does its COM calls inline, not through Do).
func initCOMForTest(t *testing.T) {
	t.Helper()
	if hr, _, _ := procCoInitializeExTest.Call(0, uintptr(coinitMTA)); hrFailed(hr) {
		if uint32(hr) != rpcEChangedMode {
			t.Fatalf("COM init failed: hr=0x%08x", hr)
		}
	}
}

// The full vtable test: static pins first, then the semantic assertions on
// the launched test app.
func TestVtables_AreSane(t *testing.T) {
	TestVtables_StaticPins(t)

	ensureDesktop(t)
	initCOMForTest(t)
	hwnd, kill := ensureTestapp(t)
	defer kill()

	automationPtr, err := createUIA()
	if err != nil {
		t.Fatalf("createUIA: %v", err)
	}
	defer releaseCOM(automationPtr)
	uia := &uiAutomation{ptr: automationPtr}

	// IUIAutomation: CreateTrueCondition (21) non-null (+ GetRootElement 5,
	// CreateCacheRequest 20, ControlViewCondition 18 non-null).
	cond, ok := uia.createTrueCondition()
	if !ok || cond == nil {
		t.Fatal("CreateTrueCondition (slot 21) returned null")
	}
	// cond stays alive until the root FindAll below consumes it — a released
	// condition pointer passed to FindAll is use-after-free.
	root, ok := uia.getRootElement()
	if !ok || root == nil {
		t.Fatal("GetRootElement (slot 5) returned null")
	}
	releaseCOM(root)
	// BuildUpdatedCache caches only what the request lists: the semantic pins
	// below read the cached getters (53/55/75) and GetCachedPattern (17), so
	// the request must AddProperty/AddPattern them first — the spike's
	// cachedRoot and the production walk both do, and a bare request leaves
	// every walked row with a blank name and control type (property-not-
	// cached). The production builder is used so the walk under test IS the
	// walk the engine ships.
	cache, complete, errReq := nodeCacheRequest(uia)
	if errReq != nil {
		t.Fatalf("nodeCacheRequest (CreateCacheRequest slot 20): %v", errReq)
	}
	req := cache.ptr
	defer releaseCOM(req)
	if !complete {
		t.Fatal("nodeCacheRequest: an AddProperty/AddPattern failed")
	}
	cvCond, ok := uia.getControlViewCondition()
	if !ok || cvCond == nil {
		t.Fatal("get_ControlViewCondition (slot 18) returned null")
	}
	defer releaseCOM(cvCond)

	// IUIAutomationCacheRequest: put_TreeScope (7) then get_TreeScope (6)
	// round-trips TreeScope_Subtree; put_TreeFilter (9) then get_TreeFilter
	// (8) returns a non-null condition (7/9 vs 5 = Clone: a wrong call
	// writes through a garbage out-pointer).
	if !cache.putTreeScope(treeScopeSubtree) {
		t.Fatal("put_TreeScope (slot 7) failed")
	}
	gotScope, ok := cache.getTreeScope()
	if !ok || gotScope != treeScopeSubtree {
		t.Fatalf("get_TreeScope (slot 6) = %d, want %d", gotScope, treeScopeSubtree)
	}
	if !cache.putTreeFilter(cvCond) {
		t.Fatal("put_TreeFilter (slot 9) failed")
	}
	filtered, ok := cache.getTreeFilter()
	if !ok || filtered == nil {
		t.Fatal("get_TreeFilter (slot 8) returned null after put_TreeFilter")
	}
	releaseCOM(filtered)

	// Walk the test app and find the BUTTON.
	rawWalker := newTestWalker(uia, cache)
	rootElem, err := rawWalker.buildRoot(hwnd)
	if err != nil {
		t.Fatalf("walk root: %v", err)
	}
	defer releaseCOM(rootElem)
	rootEl := &element{ptr: rootElem}
	rows := rawWalker.collect(rootElem)
	button := findRow(rows, func(r testRow) bool {
		return r.controlType == 50000 && r.name == "Click me"
	})
	if button == nil {
		t.Fatalf("no 'Click me' BUTTON in %d rows", len(rows))
	}

	// IUIAutomationElement semantic pins on the walked BUTTON.
	if button.name != "Click me" {
		t.Fatalf("get_CachedName (slot 55) = %q, want \"Click me\" (a wrong slot returns a BSTR-shaped property or garbage)", button.name)
	}
	if button.controlType != 50000 {
		t.Fatalf("get_CachedControlType (slot 53) = %d, want 50000 (UIA_ButtonControlTypeId)", button.controlType)
	}
	if button.cachedRect.Right <= button.cachedRect.Left || button.cachedRect.Bottom <= button.cachedRect.Top {
		t.Fatalf("get_CachedBoundingRectangle (slot 75) = %+v, want a non-empty rect", button.cachedRect)
	}
	// The cached and current bounding rectangles agree on the static window.
	curEl := &element{ptr: button.rawPtr}
	curRect, ok := curEl.currentBoundingRectangle()
	if !ok || curRect != button.cachedRect {
		t.Fatalf("get_CurrentBoundingRectangle (slot 43) = %+v (ok %v), cached (slot 75) = %+v — the two slots must agree on a static window", curRect, ok, button.cachedRect)
	}
	// The remaining IUIAutomationElement pins run on the walked ROOT, not on
	// the BUTTON: a Win32 push button is a leaf, so FindAll(TreeScope_Children)
	// on it legitimately returns 0 elements and a get_Length pin would
	// red-flag correct UIA behavior.
	rootCur := &element{ptr: rootElem}
	if nh, ok := rootCur.currentNativeWindowHandle(); !ok || nh != hwnd {
		t.Fatalf("get_CurrentNativeWindowHandle (slot 36) = %#x (ok %v), want the testapp hwnd %#x", nh, ok, hwnd)
	}
	if off, ok := rootCur.currentIsOffscreen(); !ok || off {
		t.Fatalf("get_CurrentIsOffscreen (slot 38) = %v (ok %v), want false on the visible root", off, ok)
	}
	// FindAll (6) on the root with the true condition returns an array whose
	// get_Length (3) ≥ 1 and whose GetElement(0) (4) reports
	// get_CurrentProcessId (20) == the test app's pid.
	arr, ok := rootCur.findAll(treeScopeChildren, cond)
	releaseCOM(cond)
	if !ok {
		t.Fatal("FindAll (slot 6) failed on the root")
	}
	defer releaseCOM(arr)
	arrEl := &elementArray{ptr: arr}
	n, ok := arrEl.length()
	if !ok || n < 1 {
		t.Fatalf("get_Length (slot 3) = %d (ok %v), want ≥ 1", n, ok)
	}
	firstRaw, ok := arrEl.elementAt(0)
	if !ok || firstRaw == nil {
		t.Fatal("GetElement (slot 4) returned null")
	}
	first := &element{ptr: firstRaw}
	pid, ok := first.currentProcessId()
	testappPID := pidOfHwnd(t, hwnd)
	if !ok || pid != testappPID {
		t.Fatalf("get_CurrentProcessId (slot 20) = %d (ok %v), want the test app's pid %d", pid, ok, testappPID)
	}
	first.release()

	// GetCachedChildren (19) of the walked root: non-null array with
	// get_Length ≥ 1 and a non-null GetElement(length-1).
	kidsRaw, has, okCall := rootEl.getCachedChildren()
	if !okCall || !has || kidsRaw == nil {
		t.Fatalf("GetCachedChildren (slot 19) = has %v okCall %v, want a non-null array", has, okCall)
	}
	kids := &elementArray{ptr: kidsRaw}
	defer releaseCOM(kidsRaw)
	kn, ok := kids.length()
	if !ok || kn < 1 {
		t.Fatalf("root's cached children get_Length = %d (ok %v), want ≥ 1", kn, ok)
	}
	lastRaw, ok := kids.elementAt(kn - 1)
	if !ok || lastRaw == nil {
		t.Fatal("GetElement on the cached children returned null")
	}
	releaseCOM(lastRaw)

	// TreeWalker.GetParentElement (3) of the BUTTON non-null through both
	// ControlViewWalker (14) and RawViewWalker (16).
	for _, getWalker := range []func() (unsafe.Pointer, bool){uia.getControlViewWalker, uia.getRawViewWalker} {
		w, ok := getWalker()
		if !ok || w == nil {
			t.Fatal("get_*ViewWalker returned null")
		}
		tw := &treeWalker{ptr: w}
		parent, ok := tw.getParentElement(button.rawPtr)
		releaseCOM(w)
		if !ok || parent == nil {
			t.Fatal("GetParentElement (slot 3) returned null for the BUTTON")
		}
		releaseCOM(parent)
	}

	// GetCurrentPattern (16) on the BUTTON returns an IUIAutomationInvokePattern
	// whose QueryInterface(IID_IUIAutomationInvokePattern) succeeds (a 3-arg
	// slot at 14 would not return an InvokePattern-shaped pointer), and
	// Invoke() (3) flips the static to "clicked 1".
	patternRaw, ok := curEl.getCurrentPattern(patternInvoke)
	if !ok || patternRaw == nil {
		t.Fatal("GetCurrentPattern (slot 16, Invoke) returned null on the BUTTON")
	}
	qiOut, ok := qi(patternRaw, &iidIUIAutomationInvokePattern)
	if !ok || qiOut == nil {
		t.Fatal("QueryInterface(IID_IUIAutomationInvokePattern) failed on the pattern GetCurrentPattern returned")
	}
	releaseCOM(qiOut)
	editBefore := walkerEditValue(t, hwnd)
	inv := &invokePattern{ptr: patternRaw}
	if !inv.invoke() {
		t.Fatal("InvokePattern.Invoke (slot 3) failed")
	}
	releaseCOM(patternRaw)
	if edit := waitEdit(t, hwnd, func(s string) bool { return s != editBefore }); edit == editBefore {
		t.Fatal("Invoke had no observable effect (the edit should have gained 'c')")
	}

	// GetCachedPattern (17) on the CHECKBOX returns a TogglePattern (QI ok).
	checkbox := findRow(rows, func(r testRow) bool { return r.name == "Check me" })
	if checkbox == nil {
		t.Fatal("no 'Check me' CHECKBOX row")
	}
	checkEl := &element{ptr: checkbox.rawPtr}
	toggleRaw, ok := checkEl.getCachedPattern(patternToggle)
	if !ok || toggleRaw == nil {
		t.Fatal("GetCachedPattern (slot 17, Toggle) returned null on the CHECKBOX")
	}
	toggleQI, ok := qi(toggleRaw, &iidIUIAutomationTogglePattern)
	if !ok || toggleQI == nil {
		t.Fatal("QueryInterface(IID_IUIAutomationTogglePattern) failed on GetCachedPattern's result")
	}
	releaseCOM(toggleQI)

	// TogglePattern.get_CachedToggleState (5): both reads on the retained
	// element are equal (the cache is immutable; slot 4 =
	// get_CurrentToggleState would flip and fail).
	togglePattern2 := &togglePattern{ptr: toggleRaw}
	state1, ok := togglePattern2.cachedToggleState()
	if !ok {
		t.Fatal("get_CachedToggleState (slot 5) failed")
	}
	editBefore = walkerEditValue(t, hwnd)
	tp := &togglePattern{ptr: toggleRaw}
	if !tp.toggle() {
		t.Fatal("TogglePattern.Toggle failed")
	}
	state2, ok := togglePattern2.cachedToggleState()
	if !ok {
		t.Fatal("second get_CachedToggleState failed")
	}
	if state1 != state2 {
		t.Fatalf("cached toggle state moved %d → %d — slot 5 is reading the live state (that is slot 4)", state1, state2)
	}
	if edit := waitEdit(t, hwnd, func(s string) bool { return s != editBefore }); edit == editBefore {
		t.Fatal("Toggle had no observable effect (the edit should have gained 'k')")
	}
	releaseCOM(toggleRaw)
	// A re-walked CHECKBOX's cached state is the other value.
	{
		reWalk := newTestWalker(uia, cache)
		rootElem2, err := reWalk.buildRoot(hwnd)
		if err != nil {
			t.Fatalf("re-walk: %v", err)
		}
		defer releaseCOM(rootElem2)
		rows2 := reWalk.collect(rootElem2)
		check2 := findRow(rows2, func(r testRow) bool { return r.name == "Check me" })
		if check2 == nil {
			t.Fatal("re-walk lost the CHECKBOX")
		}
		el2 := &element{ptr: check2.rawPtr}
		raw2, ok := el2.getCachedPattern(patternToggle)
		if !ok {
			t.Fatal("re-walked CHECKBOX lost its cached Toggle pattern")
		}
		t2 := &togglePattern{ptr: raw2}
		state3, ok := t2.cachedToggleState()
		if !ok {
			t.Fatal("re-walked get_CachedToggleState failed")
		}
		releaseCOM(raw2)
		if state3 == state1 {
			t.Fatalf("re-walked cached state = %d, want the other value of %d", state3, state1)
		}
	}

	// SelectionItemPattern.get_CachedIsSelected (8): on the retained RADIO
	// false before and still false after Select (slot 6 =
	// get_CurrentIsSelected would turn true and fail); the edit gained 'r';
	// after a re-walk the RADIO's cached IsSelected is true.
	radio := findRow(rows, func(r testRow) bool { return r.name == "Pick me" })
	if radio == nil {
		t.Fatal("no 'Pick me' RADIO row")
	}
	radioEl := &element{ptr: radio.rawPtr}
	selRaw, ok := radioEl.getCachedPattern(patternSelectionItem)
	if !ok || selRaw == nil {
		t.Fatal("GetCachedPattern (slot 17, SelectionItem) returned null on the RADIO")
	}
	sel := &selectionItemPattern{ptr: selRaw}
	selState1, ok := sel.cachedIsSelected()
	if !ok || selState1 {
		t.Fatalf("get_CachedIsSelected (slot 8) = %v (ok %v), want false before Select", selState1, ok)
	}
	editBefore = walkerEditValue(t, hwnd)
	if !sel.select_() {
		t.Fatal("SelectionItemPattern.Select failed")
	}
	selState2, ok := sel.cachedIsSelected()
	if !ok || selState2 {
		t.Fatalf("cached IsSelected turned %v after Select — slot 8 is reading the live state (that is slot 6)", selState2)
	}
	if edit := waitEdit(t, hwnd, func(s string) bool { return s != editBefore }); edit == editBefore {
		t.Fatal("Select had no observable effect (the edit should have gained 'r')")
	}
	releaseCOM(selRaw)
	{
		reWalk := newTestWalker(uia, cache)
		rootElem2, err := reWalk.buildRoot(hwnd)
		if err != nil {
			t.Fatalf("re-walk: %v", err)
		}
		defer releaseCOM(rootElem2)
		rows2 := reWalk.collect(rootElem2)
		radio2 := findRow(rows2, func(r testRow) bool { return r.name == "Pick me" })
		if radio2 == nil {
			t.Fatal("re-walk lost the RADIO")
		}
		el2 := &element{ptr: radio2.rawPtr}
		raw2, ok := el2.getCachedPattern(patternSelectionItem)
		if !ok {
			t.Fatal("re-walked RADIO lost its cached SelectionItem pattern")
		}
		s2 := &selectionItemPattern{ptr: raw2}
		state3, ok := s2.cachedIsSelected()
		if !ok {
			t.Fatal("re-walked get_CachedIsSelected failed")
		}
		releaseCOM(raw2)
		if !state3 {
			t.Fatal("re-walked RADIO cached IsSelected = false, want true after Select")
		}
	}

	// ExpandCollapsePattern.Expand (3) on the COMBO → the edit value ends
	// with 'd' (CBN_DROPDOWN), then Collapse (4) closes it.
	combo := findRow(rows, func(r testRow) bool { return r.controlType == 50003 })
	if combo == nil {
		t.Fatal("no COMBOBOX row")
	}
	comboEl := &element{ptr: combo.rawPtr}
	expandRaw, ok := comboEl.getCurrentPattern(patternExpandCollapse)
	if !ok || expandRaw == nil {
		t.Fatal("GetCurrentPattern (slot 16, ExpandCollapse) returned null on the COMBO")
	}
	ec := &expandCollapsePattern{ptr: expandRaw}
	editBefore = walkerEditValue(t, hwnd)
	if !ec.expand() {
		t.Fatal("ExpandCollapsePattern.Expand (slot 3) failed")
	}
	editAfter := waitEdit(t, hwnd, func(s string) bool { return strings.HasSuffix(s, "d") })
	if !strings.HasSuffix(editAfter, "d") || editAfter == editBefore {
		t.Fatalf("Expand had no observable dropdown effect (edit %q → %q)", editBefore, editAfter)
	}
	if !ec.collapse() {
		t.Fatal("ExpandCollapsePattern.Collapse (slot 4) failed")
	}
	releaseCOM(expandRaw)

	// ScrollItemPattern.ScrollIntoView (3) on the LISTBOX's "Item 4" — a push
	// button exposes only Invoke (upstream scroll.rs: ScrollItem lives on
	// items inside an items-control), so the pattern must come from a list
	// item. The edit unchanged (no click happened: a real click fires
	// LBN_SELCHANGE, which appends "l<N>" to the edit).
	listItem := findRow(rows, func(r testRow) bool { return r.name == "Item 4" })
	if listItem == nil {
		t.Fatal("no 'Item 4' LISTITEM row")
	}
	itemEl := &element{ptr: listItem.rawPtr}
	scrollItemRaw, ok := itemEl.getCurrentPattern(patternScrollItem)
	if !ok || scrollItemRaw == nil {
		t.Fatal("GetCurrentPattern (slot 16, ScrollItem) returned null on the LISTITEM")
	}
	si := &scrollItemPattern{ptr: scrollItemRaw}
	editBefore = walkerEditValue(t, hwnd)
	if !si.scrollIntoView() {
		t.Fatal("ScrollItemPattern.ScrollIntoView (slot 3) failed")
	}
	if walkerEditValue(t, hwnd) != editBefore {
		t.Fatal("ScrollIntoView must not click")
	}
	releaseCOM(scrollItemRaw)

	// ScrollPattern on an UNCACHED LISTBOX element — the walk's cache request
	// adds UIA_ScrollPatternId, so a walked element would answer the cached
	// getter (16) too; take the walked row for "Item 4", then
	// ControlViewWalker().GetParentElement(item) (uncached, no cache
	// request) — GetCurrentPattern(UIA_ScrollPatternId) (16) must succeed,
	// get_CurrentVerticallyScrollable (10) == true and
	// get_CurrentHorizontallyScrollable (9) == false. Slot 16 on this
	// uncached element returns false or errors, so a swap fails.
	item4 := findRow(rows, func(r testRow) bool { return r.name == "Item 4" })
	if item4 == nil {
		t.Fatal("no 'Item 4' LISTITEM row")
	}
	walkerPtr, ok := uia.getControlViewWalker()
	if !ok || walkerPtr == nil {
		t.Fatal("get_ControlViewWalker (slot 14) returned null")
	}
	tw := &treeWalker{ptr: walkerPtr}
	parentRaw, ok := tw.getParentElement(item4.rawPtr)
	releaseCOM(walkerPtr)
	if !ok || parentRaw == nil {
		t.Fatal("GetParentElement of the LISTITEM returned null")
	}
	listEl := &element{ptr: parentRaw}
	defer releaseCOM(parentRaw)
	scrollRaw, ok := listEl.getCurrentPattern(patternScroll)
	if !ok || scrollRaw == nil {
		t.Fatal("GetCurrentPattern (slot 16, Scroll) returned null on the uncached LISTBOX parent")
	}
	sp := &scrollPattern{ptr: scrollRaw}
	vert, okV := sp.currentVerticallyScrollable()
	horz, okH := sp.currentHorizontallyScrollable()
	releaseCOM(scrollRaw)
	if !okV || !vert {
		t.Fatalf("get_CurrentVerticallyScrollable (slot 10) = %v (ok %v), want true (the LISTBOX is 3 rows tall with 12 items)", vert, okV)
	}
	if !okH || horz {
		t.Fatalf("get_CurrentHorizontallyScrollable (slot 9) = %v (ok %v), want false", horz, okH)
	}
}

// ── the raw walk the semantic pins use ───────────────────────────────────────

type testRow struct {
	rawPtr      unsafe.Pointer
	controlType int32
	name        string
	cachedRect  uiaRect
}

type testWalker struct {
	uia *uiAutomation
	req *cacheRequest
}

func newTestWalker(uia *uiAutomation, cache *cacheRequest) *testWalker {
	return &testWalker{uia: uia, req: cache}
}

func (w *testWalker) buildRoot(hwnd uint64) (unsafe.Pointer, error) {
	raw, ok := w.uia.elementFromHandle(hwnd)
	if !ok {
		return nil, errStr("ElementFromHandle failed")
	}
	el := &element{ptr: raw}
	cached, ok := el.buildUpdatedCache(w.req.ptr)
	el.release()
	if !ok {
		return nil, errStr("BuildUpdatedCache failed")
	}
	return cached, nil
}

type testCallback func(r testRow)

// collect walks the cached subtree in order, keeping every element's raw
// pointer alive in the returned rows (the caller releases via the row it
// keeps; intermediate rows leak nothing — the walk releases each child after
// the callback returns).
func (w *testWalker) collect(root unsafe.Pointer) []testRow {
	var rows []testRow
	var walk func(el *element)
	walk = func(el *element) {
		row := testRow{rawPtr: el.ptr}
		if ct, ok := el.cachedControlType(); ok {
			row.controlType = ct
		}
		row.name, _ = el.cachedName()
		row.cachedRect, _ = el.cachedBoundingRectangle()
		rows = append(rows, row)
		kidsRaw, has, okCall := el.getCachedChildren()
		if !okCall || !has {
			return
		}
		arr := &elementArray{ptr: kidsRaw}
		defer releaseCOM(kidsRaw)
		n, ok := arr.length()
		if !ok {
			return
		}
		for i := int32(0); i < n; i++ {
			raw, okEl := arr.elementAt(i)
			if !okEl {
				continue
			}
			child := &element{ptr: raw}
			walk(child)
			child.release()
		}
	}
	walk(&element{ptr: root})
	return rows
}

func findRow(rows []testRow, pred func(testRow) bool) *testRow {
	for i := range rows {
		if pred(rows[i]) {
			return &rows[i]
		}
	}
	return nil
}

func errStr(s string) error { return &testError{s} }

type testError struct{ msg string }

func (e *testError) Error() string { return e.msg }

// ── test app / desktop helpers ───────────────────────────────────────────────

func ensureDesktop(t *testing.T) {
	t.Helper()
	desktop, _, err := procOpenInputDesktop.Call(0, 0, uintptr(desktopSwitchDesktop))
	if desktop == 0 {
		t.Skipf("desktop not interactive: OpenInputDesktop failed (%v)", err)
	}
	procCloseDesktop.Call(desktop)
}

var (
	procOpenInputDesktop    = windows.NewLazySystemDLL("user32.dll").NewProc("OpenInputDesktop")
	procCloseDesktop        = windows.NewLazySystemDLL("user32.dll").NewProc("CloseDesktop")
	procGetDlgItem          = windows.NewLazySystemDLL("user32.dll").NewProc("GetDlgItem")
	procSendMessageW        = windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageW")
	procGetWindowTextW      = windows.NewLazySystemDLL("user32.dll").NewProc("GetWindowTextW")
	procEnumWindowsT        = windows.NewLazySystemDLL("user32.dll").NewProc("EnumWindows")
	procIsWindowVisibleT    = windows.NewLazySystemDLL("user32.dll").NewProc("IsWindowVisible")
	procGetWindowThreadPIDT = windows.NewLazySystemDLL("user32.dll").NewProc("GetWindowThreadProcessId")
	procCoInitializeExTest  = ole32Test.NewProc("CoInitializeEx")
)

var ole32Test = windows.NewLazySystemDLL("ole32.dll")

const desktopSwitchDesktop = 0x0100
const wmGetText = 0x000D

func ensureTestapp(t *testing.T) (uint64, func()) {
	t.Helper()
	// Kill leftover instances: a wedged zombie passes the title match but
	// hangs every call into it.
	_ = exec.Command("powershell", "-NoProfile", "-Command",
		`Get-Process -Name 'testapp*' -ErrorAction SilentlyContinue | Stop-Process -Force`).Run()
	time.Sleep(500 * time.Millisecond) // REAL-TIME: let the killed leftovers die before relaunching the same-name exe

	exe, err := osExecutable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	// The staged testapp has a unique per-run name (a stale SMB handle on the
	// previous run's exe survives a kill).
	dst := exe + ".testapp-copy.exe"
	_ = exec.Command("cmd", "/c", "copy", "/y", exe, dst).Run()
	// The test binary itself is not the testapp; launch the staged copy next
	// to it. testapp-$TS.exe is staged by the job next to the test binary.
	binDir := dirOf(exe)
	entries, rerr := readDirNames(binDir)
	if rerr != nil {
		t.Fatalf("readdir %s: %v", binDir, rerr)
	}
	src := ""
	for _, name := range entries {
		if strings.HasPrefix(strings.ToLower(name), "testapp-") && strings.HasSuffix(strings.ToLower(name), ".exe") {
			src = binDir + "\\" + name
			break
		}
	}
	if src == "" {
		t.Fatalf("no testapp-*.exe staged in %s", binDir)
	}
	dst2 := osTemp() + "\\testapp-run-" + fileBase(src) + ".exe"
	_ = exec.Command("cmd", "/c", "copy", "/y", src, dst2).Run()
	cmd := exec.Command(dst2)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start testapp: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second) // REAL-TIME: bounded launch wait
	hwnd := uint64(0)
	for time.Now().Before(deadline) && hwnd == 0 { // REAL-TIME: bounded poll for the testapp window
		hwnd = findWindowTitle("gbot-cua test app")
		if hwnd == 0 {
			time.Sleep(200 * time.Millisecond) // REAL-TIME: poll interval
		}
	}
	if hwnd == 0 {
		_ = cmd.Process.Kill()
		t.Fatal("testapp window did not appear within 10s")
	}
	// Children appear microseconds after the main window: poll for the Edit.
	editDeadline := time.Now().Add(3 * time.Second) // REAL-TIME: bounded child wait
	for {
		if e, _, _ := procGetDlgItem.Call(uintptr(hwnd), 1002); e != 0 {
			break
		}
		if time.Now().After(editDeadline) { // REAL-TIME: bounded child wait deadline check
			_ = cmd.Process.Kill()
			t.Fatal("testapp Edit (id 1002) did not appear within 3s")
		}
		time.Sleep(100 * time.Millisecond) // REAL-TIME: poll interval
	}
	return hwnd, func() {
		_ = exec.Command("taskkill", "/IM", fileBase(dst2), "/F").Run()
		_ = cmd.Process.Kill()
	}
}

func findWindowTitle(marker string) uint64 {
	found := uint64(0)
	lower := strings.ToLower(marker)
	cb := syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		if found != 0 {
			return 1
		}
		vis, _, _ := procIsWindowVisibleT.Call(hwnd)
		if vis == 0 {
			return 1
		}
		buf := make([]uint16, 256)
		n, _, _ := procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		title := strings.ToLower(syscall.UTF16ToString(buf[:n]))
		if strings.Contains(title, lower) {
			found = uint64(hwnd)
		}
		return 1
	})
	procEnumWindowsT.Call(cb, 0)
	return found
}

func walkerEditValue(t *testing.T, hwnd uint64) string {
	t.Helper()
	edit, _, _ := procGetDlgItem.Call(uintptr(hwnd), 1002)
	if edit == 0 {
		t.Fatal("no Edit child")
	}
	buf := make([]uint16, 2048)
	n, _, _ := procSendMessageW.Call(edit, uintptr(wmGetText), uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])))
	return syscall.UTF16ToString(buf[:n])
}

// waitEdit polls the edit because the pattern calls are asynchronous (Invoke
// may return before the provider dispatches the WM_COMMAND that appends to
// the edit): poll until done holds or 2 s pass, and return the last value.
func waitEdit(t *testing.T, hwnd uint64, done func(string) bool) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second) // REAL-TIME: bounded wait for the async pattern effect
	v := walkerEditValue(t, hwnd)
	for !done(v) && time.Now().Before(deadline) { // REAL-TIME: bounded poll for the async pattern effect
		time.Sleep(100 * time.Millisecond)
		v = walkerEditValue(t, hwnd)
	}
	return v
}

func pidOfHwnd(t *testing.T, hwnd uint64) uint32 {
	t.Helper()
	var pid uint32
	procGetWindowThreadPIDT.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&pid)))
	return pid
}

func osExecutable() (string, error) { return osExec() }
func osTemp() string                { return osTempDir() }
func dirOf(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '\\' || p[i] == '/' {
			return p[:i]
		}
	}
	return p
}
func fileBase(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '\\' || p[i] == '/' {
			return p[i+1:]
		}
	}
	return p
}
