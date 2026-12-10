//go:build windows

package uia

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/liuy/gbot/pkg/cua/engine"
)

// walker.go ports uia/mod.rs walk_tree_unsafe minus MSAA (the layered/
// noactivate/toolwindow and SAL windows are walked through UIA — upstream's
// MSAA path exists for hangs + role fidelity; documented, not ported). The
// whole walk — CoCreateInstance, cache request, ElementFromHandle →
// BuildUpdatedCache, the recursive cached reads, detect_cached_actions — is
// ONE Do: one thread for the entire walk, never a thread per property
// read.

// walkSession carries one walk's mutable state (upstream WalkState plus the
// accumulators).
type walkSession struct {
	budget  *engine.WalkState
	nodes   []engine.Node
	lines   []engine.WalkRow
	counter int
	// hwnd is the walked window: retained elements carry it for the UWP
	// bypass keying (SetValueRoute's shield).
	hwnd uint64
}

// Walk walks the window's UIA tree under the caller's caps. timeout bounds
// the whole call: the walk goroutine is abandoned at budget+grace (its Do
// thread leaks — upstream leaks a blocking-pool thread the same way) and the
// fabricated empty tree matches upstream's timed_out outcome. The caller
// ORs in the iconic reads for ReadWhileMinimized.
func Walk(hwnd uint64, query string, maxElements, maxDepth int, timeout time.Duration) (*engine.Tree, error) {
	outcomeCh := make(chan *engine.Tree, 1)
	started := time.Now()
	go func() {
		var tree *engine.Tree
		_ = Do(func() error {
			tree = walkUnsafe(hwnd, query, maxElements, maxDepth, timeout)
			return nil
		})
		outcomeCh <- tree
	}()
	select {
	case tree := <-outcomeCh:
		if tree == nil {
			return nil, fmt.Errorf("UIA walk failed")
		}
		return tree, nil
	case <-time.After(timeout + backstopGrace):
		// The walk goroutine is abandoned; the fabricated empty tree carries
		// upstream's did-not-answer note minus its delivery_mode advice
		// (we have no such argument).
		walkAbandoned.Add(1)
		slog.Warn("uia: provider call abandoned", "hwnd", fmt.Sprintf("0x%x", hwnd))
		out := engine.TimedOutOutcome(uint64(timeout.Milliseconds()), time.Since(started))
		return &engine.Tree{
			Markdown: fmt.Sprintf(
				"(The UIA provider for hwnd 0x%x, class '%s', did not answer. Act by pixel "+
					"off the screenshot, or send press_key for a dialog's default accelerator.)",
				hwnd, classNameOf(hwnd)),
			Nodes:    nil,
			Complete: false,
			WalkNote: noteOf(out),
			Outcome:  out,
		}, nil
	}
}

var (
	walkAbandoned atomic.Uint64
	walkLogOnce   sync.Once
)

// AbandonedWalks reports how many walks were abandoned past the backstop
// (the daemon's health signal; restart when it grows).
func AbandonedWalks() uint64 { return walkAbandoned.Load() }

// backstopGrace is get_window_state.rs UIA_WALK_BACKSTOP_GRACE.
const backstopGrace = 500 * time.Millisecond

func noteOf(out engine.WalkOutcome) string {
	if note, ok := out.Note(); ok {
		return note
	}
	return ""
}

func walkUnsafe(hwnd uint64, query string, maxElements, maxDepth int, timeout time.Duration) *engine.Tree {
	budget := engine.NewWalkBudget(uint64(timeout.Milliseconds()), maxElements)
	state := &walkSession{hwnd: hwnd, budget: engine.NewWalkState(budget, maxDepth)}

	automation, err := createUIA()
	if err != nil {
		return failureTree(err.Error())
	}
	defer releaseCOM(automation)
	uia := &uiAutomation{ptr: automation}

	cacheReq, complete, err := nodeCacheRequest(uia)
	if err != nil {
		return failureTree(err.Error())
	}
	defer releaseCOM(cacheReq.ptr)
	// Fetch the entire subtree in one call, control-view filtered (same as
	// ControlViewWalker).
	complete = cacheReq.putTreeScope(treeScopeSubtree) && complete
	cond, condOK := uia.getControlViewCondition()
	if condOK {
		complete = cacheReq.putTreeFilter(cond) && complete
		releaseCOM(cond)
	}
	complete = condOK && complete

	// The two-call sequence (ElementFromHandle + BuildUpdatedCache) instead
	// of the atomic ElementFromHandleBuildCache: the batched variant hangs
	// against SAL targets (upstream keeps the two-call path for the same
	// reason).
	raw, ok := uia.elementFromHandle(hwnd)
	if !ok {
		return failureTree(fmt.Sprintf("ElementFromHandle failed for hwnd 0x%x", hwnd))
	}
	defer releaseCOM(raw)
	uncached := &element{ptr: raw}

	// A single transient provider error (commonly E_FAIL from a control
	// rebuilding its automation subtree mid-walk) must not take down the
	// snapshot: retry the bulk cache build a few times with a short backoff
	// (#1881).
	var rootElem *element
	const maxAttempts = 3
	for attempt := 1; ; attempt++ {
		cached, ok := uncached.buildUpdatedCache(cacheReq.ptr)
		if ok {
			rootElem = &element{ptr: cached}
			break
		}
		if attempt >= maxAttempts {
			return failureTree(fmt.Sprintf("BuildUpdatedCache failed after %d attempts", attempt))
		}
		time.Sleep(40 * time.Millisecond)
	}
	defer releaseCOM(rootElem.ptr)

	if query != "" {
		budget.CountMatches(query)
	}
	if !complete {
		state.budget.MarkIncomplete()
	}

	walkCachedBounded(rootElem, 0, 0, -1, false, state)

	// Fallback for CoreWindow-class apps (Calculator, Settings, older UWPs):
	// ElementFromHandle on a CoreWindow HWND returns an empty wrapper — the
	// XAML tree is registered at the desktop root with the same ProcessId.
	if countIndexed(state.nodes) == 0 {
		state.budget.MarkIncomplete()
		if !budget.Expired() {
			if targetPID := pidFromHwnd(hwnd); targetPID != 0 {
				fallback := &walkSession{hwnd: hwnd, budget: state.budget}
				// The fallback's rows replace the primary walk's, so its
				// matches start from a full max_elements.
				budget.RestartMatches()
				walkRootByPID(uia, cacheReq, targetPID, fallback)
				if countIndexed(fallback.nodes) > 0 {
					state.nodes = fallback.nodes
					state.lines = fallback.lines
				}
			}
		}
	}

	markdown := ""
	if query != "" {
		markdown = budget.FilterQueryRows(state.lines, query)
	} else {
		markdown = engine.RenderLines(state.lines)
	}

	out := budget.Outcome()
	note := ""
	if n, ok := out.Note(); ok {
		note = n
	}
	return &engine.Tree{
		Markdown: markdown,
		Nodes:    state.nodes,
		Complete: state.budget.Complete,
		WalkNote: note,
		Outcome:  out,
		// The caller (backend_windows) ORs in the pre/post iconic reads.
		ReadWhileMinimized: false,
	}
}

func failureTree(msg string) *engine.Tree {
	return &engine.Tree{Markdown: msg, Complete: false}
}

func countIndexed(nodes []engine.Node) int {
	n := 0
	for i := range nodes {
		if nodes[i].Index >= 0 {
			n++
		}
	}
	return n
}

// nodeCacheRequest builds the walk's cache request: every property and
// pattern the node projection reads, in one bulk RPC (upstream
// node_cache_request). Callers choose the tree scope and filter.
func nodeCacheRequest(uia *uiAutomation) (*cacheRequest, bool, error) {
	ptr, ok := uia.createCacheRequest()
	if !ok {
		return nil, false, fmt.Errorf("CreateCacheRequest failed")
	}
	req := &cacheRequest{ptr: ptr}
	complete := true
	for _, prop := range []int32{
		propControlType, propName, propValueValue, propAutomationId,
		propHelpText, propIsEnabled, propIsOffscreen, propIsPassword,
		propBoundingRectangle, propToggleToggleState, propSelectionItemIsSelected,
	} {
		complete = req.addProperty(prop) && complete
	}
	for _, pat := range []int32{
		patternInvoke, patternToggle, patternSelectionItem, patternExpandCollapse,
		patternValue, patternRangeValue, patternText, patternScroll,
	} {
		complete = req.addPattern(pat) && complete
	}
	return req, complete, nil
}

// walkCachedBounded ports walk_cached_bounded: admit the node, emit its
// cached projection, recurse into the cached children.
func walkCachedBounded(el *element, depth, logicalDepth int, parentIndex int, inWebContent bool, state *walkSession) {
	if !state.budget.Enter(depth, logicalDepth) {
		return
	}
	rowsBefore := len(state.lines)
	emitted := emitCachedNode(el, depth, parentIndex, inWebContent, state)
	if len(state.lines) > rowsBefore {
		state.budget.Budget.ObserveRow(state.lines[len(state.lines)-1].Row)
	}
	childDepth, childLogical := engine.ChildDepths(depth, logicalDepth, emitted.anonymous)

	children, ok, okCall := el.getCachedChildren()
	if !okCall {
		state.budget.MarkIncomplete()
		return
	}
	if !ok {
		return
	}
	defer releaseCOM(children)
	arr := &elementArray{ptr: children}
	n, okLen := arr.length()
	if !okLen {
		state.budget.MarkIncomplete()
		return
	}
	for i := int32(0); i < n; i++ {
		raw, okEl := arr.elementAt(i)
		if !okEl {
			state.budget.MarkIncomplete()
			continue
		}
		child := &element{ptr: raw}
		walkCachedBounded(child, childDepth, childLogical, emitted.parent,
			inWebContent || strings.EqualFold(emitted.controlType, "Document"), state)
		child.release()
	}
}

// emitted is what emitCachedNode tells the walker about one element
// (upstream Emitted).
type emitted struct {
	controlType string
	parent      int
	anonymous   bool
}

// emitCachedNode projects one cached element into nodes/lines (upstream
// emit_cached_node).
func emitCachedNode(el *element, depth, parentIndex int, inWebContent bool, state *walkSession) emitted {
	controlType := ""
	if ct, ok := el.cachedControlType(); ok {
		controlType = engine.ControlTypeName(ct)
	} else {
		controlType = "Unknown"
	}
	name := ""
	if s, ok := el.cachedName(); ok && strings.TrimSpace(s) != "" {
		name = s
	}
	value := readCachedString(el, propValueValue)
	automationID := readCachedString(el, propAutomationId)
	helpText := readCachedString(el, propHelpText)
	enabled := readCachedBool(el, propIsEnabled)
	selected := readCachedSelected(el)
	actions := detectCachedActions(el, controlType)
	isPassword := engine.TextEntryIsPassword(readCachedIsPassword(el), controlType)
	// Providers are expected to blank Value on password fields, but that is
	// a convention, not something UIA enforces.
	value, _ = engine.RedactPasswordValue(value, value != "", isPassword)
	isActionable := len(actions) > 0
	anonymous := engine.IsAnonymousWrapper(controlType, name, value, automationID, helpText, isActionable)
	hasContent := strings.TrimSpace(name) != "" || strings.TrimSpace(value) != ""

	emittedParent := parentIndex
	if isActionable || hasContent {
		idx := -1
		var centerX, centerY int32
		var rect [4]int32
		hasRect := false
		if isActionable {
			idx = state.counter
			state.counter++
			centerX, centerY, rect, hasRect = readCachedBoundingRectFull(el)
			emittedParent = idx
		}
		node := engine.Node{
			Index:        idx,
			ControlType:  controlType,
			Name:         name,
			Value:        value,
			AutomationID: automationID,
			HelpText:     helpText,
			Actions:      actions,
			Enabled:      enabled,
			Selected:     selected,
			IsPassword:   isPassword,
			CenterX:      centerX,
			CenterY:      centerY,
			Rect:         rect,
			HasRect:      hasRect,
			Depth:        depth,
			ParentIndex:  parentIndex,
			InWebContent: inWebContent,
		}
		if isActionable {
			node.Element = NewRetainedElement(el.ptr, centerX, centerY, rect, hasRect, cachedPatternSet(el), state.hwnd, idx, controlType, name)
		}
		state.lines = append(state.lines, engine.WalkRow{Depth: depth, Row: engine.FormatNodeLine(&node)})
		state.nodes = append(state.nodes, node)
	}
	return emitted{controlType: controlType, parent: emittedParent, anonymous: anonymous}
}

// readCachedString reads one BSTR-valued cached property; blank → "". The
// BSTR belongs to the VARIANT — VariantClear frees it, so it is only copied.
func readCachedString(el *element, propID int32) string {
	variant, ok := el.getCachedPropertyValue(propID)
	if !ok {
		return ""
	}
	defer releaseVariant(variant)
	if variantType(variant) != varTypeBSTR {
		return ""
	}
	s := bstrCopy(variantBSTR(variant))
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return s
}

// readCachedBool reads one VT_BOOL cached property.
func readCachedBool(el *element, propID int32) *bool {
	variant, ok := el.getCachedPropertyValue(propID)
	if !ok {
		return nil
	}
	defer releaseVariant(variant)
	if variantType(variant) != varTypeBool {
		return nil
	}
	v := variantBool(variant)
	return &v
}

// readCachedIsPassword uses GetCachedPropertyValueEx: the plain getter
// substitutes the property's default false for an unsupported property,
// which would report an unknown field as known not to be a password field.
func readCachedIsPassword(el *element) *bool {
	variant, ok := el.getCachedPropertyValueEx(propIsPassword)
	if !ok {
		return nil
	}
	defer releaseVariant(variant)
	if variantType(variant) != varTypeBool {
		return nil
	}
	v := variantBool(variant)
	return &v
}

func readCachedBoundingRectFull(el *element) (int32, int32, [4]int32, bool) {
	r, ok := el.cachedBoundingRectangle()
	if !ok || r.Right <= r.Left || r.Bottom <= r.Top {
		return 0, 0, [4]int32{}, false
	}
	return (r.Left + r.Right) / 2, (r.Top + r.Bottom) / 2, [4]int32{r.Left, r.Top, r.Right, r.Bottom}, true
}

// cachedPatternSet records which patterns GetCachedPattern reports, for
// HasPattern and detect_cached_actions' cached reads.
func cachedPatternSet(el *element) map[int32]bool {
	set := map[int32]bool{}
	for _, id := range []int32{patternInvoke, patternToggle, patternSelectionItem,
		patternExpandCollapse, patternValue, patternRangeValue, patternText, patternScroll} {
		raw, ok := el.getCachedPattern(id)
		if ok {
			set[id] = true
			releaseCOM(raw)
		}
	}
	return set
}

// detectCachedActions ports detect_cached_actions: the cached pattern probe
// in upstream's order, plus the WPF MenuItem peer special case.
func detectCachedActions(el *element, controlType string) []string {
	var actions []string
	add := func(id int32, name string) {
		if raw, ok := el.getCachedPattern(id); ok {
			releaseCOM(raw)
			actions = append(actions, name)
		}
	}
	add(patternInvoke, "invoke")
	add(patternToggle, "toggle")
	add(patternSelectionItem, "select")
	add(patternExpandCollapse, "expand")
	add(patternValue, "set_value")
	add(patternRangeValue, "set_value")
	add(patternText, "text")
	add(patternScroll, "scroll")
	if len(actions) == 0 && controlType == "MenuItem" {
		// Some WPF MenuItem peers show up in ControlView with a usable name
		// and bounding rectangle, but without cached Invoke/ExpandCollapse
		// patterns. Index them anyway so click can retry live patterns and
		// then fall back to the coordinate injector if UIA still reports no
		// pattern.
		actions = append(actions, "invoke")
	}
	return actions
}

// readCachedSelected ports read_cached_selected: the Toggle pattern's cached
// state (slot 5, not the live 4) wins; the SelectionItem's cached IsSelected
// (slot 8, not the live 6) is the fallback.
func readCachedSelected(el *element) *bool {
	if raw, ok := el.getCachedPattern(patternToggle); ok {
		defer releaseCOM(raw)
		t := &togglePattern{ptr: raw}
		if state, ok := t.cachedToggleState(); ok {
			switch state {
			case toggleStateOn:
				return boolPtrW(true)
			case toggleStateOff:
				return boolPtrW(false)
			}
			return nil
		}
	}
	if raw, ok := el.getCachedPattern(patternSelectionItem); ok {
		defer releaseCOM(raw)
		s := &selectionItemPattern{ptr: raw}
		if selected, ok := s.cachedIsSelected(); ok {
			return boolPtrW(selected)
		}
	}
	return nil
}

func boolPtrW(v bool) *bool { return &v }

// walkRootByPID ports walk_root_by_pid: enumerate the desktop root's
// children filtered by ProcessId and walk descendants from there, reusing
// the caller's cache request.
func walkRootByPID(uia *uiAutomation, cacheReq *cacheRequest, targetPID uint32, state *walkSession) {
	rootPtr, ok := uia.getRootElement()
	if !ok {
		state.budget.MarkIncomplete()
		return
	}
	defer releaseCOM(rootPtr)
	root := &element{ptr: rootPtr}

	condPtr, ok := uia.createTrueCondition()
	if !ok {
		state.budget.MarkIncomplete()
		return
	}
	defer releaseCOM(condPtr)

	kidsPtr, ok := root.findAll(treeScopeChildren, condPtr)
	if !ok {
		state.budget.MarkIncomplete()
		return
	}
	defer releaseCOM(kidsPtr)
	kids := &elementArray{ptr: kidsPtr}

	count, ok := kids.length()
	if !ok {
		state.budget.MarkIncomplete()
		return
	}
	for i := int32(0); i < count; i++ {
		raw, ok := kids.elementAt(i)
		if !ok {
			state.budget.MarkIncomplete()
			continue
		}
		child := &element{ptr: raw}
		// Read ProcessId without a cache — root.FindAll didn't use one.
		pid, okPID := child.currentProcessId()
		if !okPID {
			state.budget.MarkIncomplete()
			child.release()
			continue
		}
		if pid != targetPID {
			child.release()
			continue
		}
		cachedPtr, okCache := child.buildUpdatedCache(cacheReq.ptr)
		child.release()
		if !okCache {
			state.budget.MarkIncomplete()
			continue
		}
		cached := &element{ptr: cachedPtr}
		walkCachedBounded(cached, 0, 0, -1, false, state)
		cached.release()
	}
}
