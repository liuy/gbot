package engine

import (
	"fmt"
	"strings"
	"time"
)

// WalkBudget ports cua-driver-core/src/walk_budget.rs: the shared contract
// that a walk stops at whichever budget (wall-clock or node) runs out first
// and the tool returns the PARTIAL tree it has.

// WalkStop is why a walk stopped before it had visited every node it
// discovered.
type WalkStop string

const (
	StopTimeout     WalkStop = "timeout"
	StopNodeBudget  WalkStop = "node_budget"
	StopAppLookupTO WalkStop = "app_lookup_timeout"
)

// Query is a parsed `query`: lowercase alternatives, any one of which must
// occur in a row. Blank alternatives ("a||b", a trailing "|") are dropped; a
// query with no non-blank alternative is matched literally (element_query.rs).
type Query struct {
	alts []string
}

// ParseQuery parses a caller's query string.
func ParseQuery(query string) *Query {
	lower := strings.ToLower(query)
	var alts []string
	for _, alt := range strings.Split(lower, "|") {
		alt = strings.TrimSpace(alt)
		if alt != "" {
			alts = append(alts, alt)
		}
	}
	if len(alts) == 0 {
		return &Query{alts: []string{lower}}
	}
	return &Query{alts: alts}
}

// Matches reports whether line contains any alternative, ignoring case.
func (q *Query) Matches(line string) bool {
	line = strings.ToLower(line)
	for _, alt := range q.alts {
		if strings.Contains(line, alt) {
			return true
		}
	}
	return false
}

// MatchesRow reports whether one of row's physical lines matches (a
// multi-line label or value spans several).
func (q *Query) MatchesRow(row string) bool {
	for _, line := range strings.Split(row, "\n") {
		if q.Matches(line) {
			return true
		}
	}
	return false
}

// FilterTree keeps the lines of markdown matching query plus their ancestor
// chain (by two-space indent), without repeating an ancestor already emitted
// (element_query.rs filter_tree).
func FilterTree(markdown, query string) string {
	q := ParseQuery(query)
	var ancestors []string
	var lastEmitted []string
	var emittedSet []bool
	var output []string

	for _, line := range strings.Split(markdown, "\n") {
		depth := strings.Count(line[:indentEnd(line)], " ") / 2
		for len(ancestors) <= depth {
			ancestors = append(ancestors, "")
			lastEmitted = append(lastEmitted, "")
			emittedSet = append(emittedSet, false)
		}
		for i := depth + 1; i < len(emittedSet); i++ {
			emittedSet[i] = false
		}
		ancestors[depth] = line

		if q.Matches(line) {
			for d := 0; d < depth; d++ {
				if ancestors[d] == "" || (emittedSet[d] && lastEmitted[d] == ancestors[d]) {
					continue
				}
				lastEmitted[d] = ancestors[d]
				emittedSet[d] = true
				output = append(output, ancestors[d])
			}
			lastEmitted[depth] = line
			emittedSet[depth] = true
			output = append(output, line)
		}
	}
	if len(output) == 0 {
		return ""
	}
	return strings.Join(output, "\n") + "\n"
}

// indentEnd returns the index of line's first non-space byte.
func indentEnd(line string) int {
	i := 0
	for i < len(line) && line[i] == ' ' {
		i++
	}
	return i
}

// WalkRow is one walked (depth, row) pair as the walker emitted it.
type WalkRow struct {
	Depth int
	Row   string
}

// FilterRows filters a walk's own rows to those matching query plus their
// ancestors and renders two-space indent per depth. It keeps at most maxRows
// matching rows; the flag says whether a later one was cut (element_query.rs
// filter_rows). A row counts once even when a continuation line looks like a
// row, and a matching row adds the continuation lines that match, never a
// blank one.
func FilterRows(rows []WalkRow, query *Query, maxRows int) (string, bool) {
	var chain []*int
	emitted := make([]bool, len(rows))
	var out strings.Builder
	matched := 0
	cut := false
	for position, r := range rows {
		pos := position
		chain = chain[:min(len(chain), r.Depth)]
		for len(chain) < r.Depth {
			chain = append(chain, nil)
		}
		chain = append(chain, &pos)
		if !query.MatchesRow(r.Row) {
			continue
		}
		if matched >= maxRows {
			cut = true
			break
		}
		matched++
		for _, at := range chain {
			if at == nil || emitted[*at] {
				continue
			}
			emitted[*at] = true
			row := rows[*at]
			for number, line := range strings.Split(row.Row, "\n") {
				// The first line carries the row's index and role; a kept
				// row adds the continuation lines that match.
				shown := number == 0 || (*at == position && query.Matches(line))
				if shown {
					if number == 0 {
						out.WriteString(strings.Repeat("  ", row.Depth))
					}
					out.WriteString(line)
					out.WriteString("\n")
				}
			}
		}
	}
	return out.String(), cut
}

// MatchingRows counts the rows of a rendered tree that match query
// themselves, not counting the ancestor rows FilterTree adds for context. A
// row runs from its "- " line through its continuation lines; a blank line
// ends the tree, so a note appended after it is not counted.
func MatchingRows(markdown, query string) int {
	q := ParseQuery(query)
	count := 0
	rowMatched := false
	for _, line := range strings.Split(markdown, "\n") {
		if strings.TrimSpace(line) == "" {
			break
		}
		if strings.HasPrefix(strings.TrimLeft(line, " "), "- ") {
			rowMatched = false
		}
		if !rowMatched && q.Matches(line) {
			rowMatched = true
			count++
		}
	}
	return count
}

// WalkBudget bounds one walk. Admit is called before visiting each node; a
// refused node is counted as discovered but not visited. A query read bounds
// the rows that match instead of the nodes walked: rows that do not match
// cost no budget, so a match far down a dense window is still reached within
// the timeout. The clock starts at the first admitted node, so the timeout
// bounds the walk itself rather than the backend's setup.
type WalkBudget struct {
	started     time.Time
	hasStarted  bool
	timeout     time.Duration
	timeoutMs   uint64
	timeBounded bool // false for NodesOnly, whose clock never fires
	maxElements int
	visited     int
	reserved    int
	pending     int
	stop        *WalkStop
	query       *Query
	matched     int
}

// NewWalkBudget is a walk bounded by timeoutMs of wall-clock time and
// maxElements nodes.
func NewWalkBudget(timeoutMs uint64, maxElements int) *WalkBudget {
	return &WalkBudget{
		timeout:     time.Duration(timeoutMs) * time.Millisecond,
		timeoutMs:   timeoutMs,
		timeBounded: true,
		maxElements: maxElements,
	}
}

// NodesOnly is a walk bounded only by maxElements (internal callers with no
// caller-supplied time budget). The timeout is a year: never fires, without
// overflowing the clock.
func NodesOnly(maxElements int) *WalkBudget {
	b := NewWalkBudget(365*24*60*60*1000, maxElements)
	b.timeBounded = false
	return b
}

// TimeLimit is the caller's wall-clock budget, or false for a node-only
// budget. Backends use it to bound setup that happens before the first node.
func (b *WalkBudget) TimeLimit() (time.Duration, bool) {
	if !b.timeBounded {
		return 0, false
	}
	return b.timeout, true
}

// Admit admits one node for visiting. false means the walk must not visit
// it: a budget has run out, and the node is counted as pending. Running out
// of time ends the walk, and the reason says so even after a node-budget
// refusal; running out of nodes refuses only this node, because a sibling
// may still claim nodes reserved for it.
func (b *WalkBudget) Admit() bool {
	if !b.hasStarted {
		b.started = time.Now()
		b.hasStarted = true
	}
	var refused bool
	if b.stop != nil && (*b.stop == StopTimeout || *b.stop == StopAppLookupTO) {
		refused = true
	} else if time.Since(b.started) >= b.timeout {
		s := StopTimeout
		b.stop = &s
		refused = true
	} else if b.nodeBudgetSpent() {
		if b.stop == nil {
			s := StopNodeBudget
			b.stop = &s
		}
		refused = true
	}
	if refused {
		b.pending++
		return false
	}
	b.visited++
	return true
}

// Reserve holds back up to count nodes of the unreserved node budget and
// returns how many were held. A walker holds nodes for the siblings it has
// not walked yet and releases each sibling's share before walking it, so a
// deep early sibling cannot use up the nodes the later siblings need to be
// listed at all.
func (b *WalkBudget) Reserve(count int) int {
	if b.query != nil {
		// Visits cost nothing under a query, so there is nothing to hold.
		return 0
	}
	free := b.maxElements - (b.visited + b.reserved)
	if free < 0 {
		free = 0
	}
	held := min(count, free)
	b.reserved += held
	return held
}

// Release returns count nodes held by Reserve to the budget.
func (b *WalkBudget) Release(count int) {
	b.reserved = max(0, b.reserved-count)
}

// CountMatches makes maxElements bound the rows that match query rather than
// the nodes walked. A blank query, or a node-only budget, keeps counting
// nodes: with no clock, nothing else would bound the walk.
func (b *WalkBudget) CountMatches(query string) {
	if b.timeBounded && strings.TrimSpace(query) != "" {
		b.query = ParseQuery(query)
	}
}

// CountsMatches reports whether maxElements bounds matching rows.
func (b *WalkBudget) CountsMatches() bool { return b.query != nil }

// ObserveRow reports one row the walk emitted, as the tree renders it.
func (b *WalkBudget) ObserveRow(row string) {
	if b.query != nil && b.query.MatchesRow(row) {
		b.matched++
	}
}

// RestartMatches forgets the matches counted so far, for a walker that
// replaces the rows it has with another candidate tree (the Windows
// CoreWindow fallback). The clock and visit counts carry on.
func (b *WalkBudget) RestartMatches() {
	if b.query != nil {
		b.matched = 0
		if b.stop != nil && *b.stop == StopNodeBudget {
			b.stop = nil
		}
	}
}

// FilterQueryRows filters the walk's rows to query and renders them. Under
// CountMatches it keeps at most maxElements matching rows, and a cut stops
// the walk with StopNodeBudget. A walker counts a row it cannot yet render
// exactly as not matching, so this cap is what keeps such rows within
// maxElements.
func (b *WalkBudget) FilterQueryRows(rows []WalkRow, query string) string {
	maxRows := b.maxElements
	var q *Query
	if b.query != nil {
		q = b.query
	} else {
		q = ParseQuery(query)
		maxRows = int(^uint(0) >> 1) // unlimited
	}
	tree, cut := FilterRows(rows, q, maxRows)
	if cut {
		if b.stop == nil {
			s := StopNodeBudget
			b.stop = &s
		}
	}
	return tree
}

func (b *WalkBudget) nodeBudgetSpent() bool {
	if b.query != nil {
		return b.matched >= b.maxElements
	}
	return b.visited+b.reserved >= b.maxElements
}

// Expired reports whether the wall-clock budget has run out (for phases that
// cannot be interrupted per node). Never true before the walk has started.
func (b *WalkBudget) Expired() bool {
	return b.hasStarted && time.Since(b.started) >= b.timeout
}

// StopForTimeout records that the walk ran out of time outside Admit (a bulk
// fetch that returned after the deadline).
func (b *WalkBudget) StopForTimeout() {
	s := StopTimeout
	if b.stop == nil {
		b.stop = &s
	}
}

// StopForAppLookupTimeout records that the application never became
// reachable within the budget, so the walk visited nothing.
func (b *WalkBudget) StopForAppLookupTimeout() {
	s := StopAppLookupTO
	if b.stop == nil {
		b.stop = &s
	}
}

// Outcome reports what a finished walk produced.
func (b *WalkBudget) Outcome() WalkOutcome {
	elapsed := uint64(0)
	if b.hasStarted {
		elapsed = uint64(time.Since(b.started).Milliseconds())
	}
	out := WalkOutcome{
		TimeoutMs:    b.timeoutMs,
		NodesVisited: b.visited,
		NodesPending: b.pending,
		ElapsedMs:    elapsed,
	}
	if b.stop != nil {
		out.Stop = *b.stop
	}
	return out
}

// WalkOutcome is what a finished walk reports (walk_budget.rs WalkOutcome).
type WalkOutcome struct {
	TimeoutMs    uint64
	Stop         WalkStop // "" when the walk was not cut
	NodesVisited int
	NodesPending int
	ElapsedMs    uint64
}

// TimedOutOutcome is a walk that produced nothing because the whole budget
// ran out before the backend returned (an uninterruptible provider call).
func TimedOutOutcome(timeoutMs uint64, elapsed time.Duration) WalkOutcome {
	return WalkOutcome{
		TimeoutMs: timeoutMs,
		Stop:      StopTimeout,
		ElapsedMs: uint64(elapsed.Milliseconds()),
	}
}

// Truncated reports whether the walk stopped early.
func (o WalkOutcome) Truncated() bool { return o.Stop != "" }

// Reason is the structured truncation_reason, or "" when not truncated.
func (o WalkOutcome) Reason() string { return string(o.Stop) }

// StructuredFields writes the shared walk fields into the structured payload
// (upstream WalkOutcome::apply): truncated always, truncation_reason only
// when the walk stopped.
func (o WalkOutcome) StructuredFields() map[string]any {
	f := map[string]any{
		"truncated":       o.Truncated(),
		"nodes_visited":   o.NodesVisited,
		"nodes_pending":   o.NodesPending,
		"walk_elapsed_ms": o.ElapsedMs,
		"timeout_ms":      o.TimeoutMs,
	}
	if o.Truncated() {
		f["truncation_reason"] = o.Reason()
	}
	return f
}

// Note is the PARTIAL TREE note for the tree text, when the walk was cut.
func (o WalkOutcome) Note() (string, bool) {
	if !o.Truncated() {
		return "", false
	}
	return TruncationNote(o.Reason(), o.TimeoutMs, o.NodesVisited, o.NodesPending), true
}

// TruncationNote heads a partial tree, naming why the walk stopped and the
// retry that can get past that stop. Callers follow the remedy literally, so
// it must name the knob that lifts this cut and no other.
func TruncationNote(reason string, timeoutMs uint64, visited, pending int) string {
	const narrow = "or narrow with query / max_depth"
	var why, remedy string
	switch reason {
	case "timeout":
		why = fmt.Sprintf("the %d ms timeout_ms budget ran out", timeoutMs)
		remedy = fmt.Sprintf("retry with a larger timeout_ms (e.g. 5000) %s", narrow)
	case "node_budget":
		why = "the max_elements node budget ran out"
		remedy = fmt.Sprintf("retry with a larger max_elements %s", narrow)
	case "app_unresponsive":
		why = "the application stopped answering its accessibility API"
		remedy = "retry in a moment or with a larger timeout_ms (e.g. 5000)"
	case "app_lookup_timeout":
		why = fmt.Sprintf("the application was not reachable through its accessibility API (AT-SPI, AX) within %d ms; it may still be launching", timeoutMs)
		remedy = "retry in a moment or with a larger timeout_ms (e.g. 5000)"
	case "huge_container":
		why = "a container with more children than can be enumerated (e.g. a spreadsheet's cell grid) was not expanded"
		remedy = "retry with a max_elements above that container's child count, or act inside it by pixel (x,y) off the screenshot"
	default:
		if reason == "" {
			why = "the walk stopped early"
		} else {
			why = reason
		}
		remedy = fmt.Sprintf("retry with a larger timeout_ms (e.g. 5000) %s", narrow)
	}
	return fmt.Sprintf("⚠️ PARTIAL TREE: %s after %d node(s) (%d discovered but not visited). Every element listed is real; elements after the cut are missing. If the element you need is absent, %s.", why, visited, pending, remedy)
}

// Default walk caps (uia/mod.rs DEFAULT_*).
const (
	DefaultMaxDepth         = 25
	DefaultMaxTotalElements = 5000
)

// WalkState tracks one walk's completeness alongside a caller's budget
// (upstream WalkState).
type WalkState struct {
	Budget   *WalkBudget
	MaxDepth int
	Complete bool
}

// NewWalkState wraps a budget and max depth; the walk starts complete and
// only a bound actually skipping a node makes it incomplete.
func NewWalkState(budget *WalkBudget, maxDepth int) *WalkState {
	return &WalkState{Budget: budget, MaxDepth: maxDepth, Complete: true}
}

// Enter admits one node to the walk. Reaching a bound exactly is not itself
// truncation; completeness changes only when a node beyond that bound is
// actually encountered and skipped. MaxDepth bounds logicalDepth, which
// anonymous wrappers do not spend (ChildDepths); the raw depth stays bounded
// by the platform cap, or by MaxDepth when the caller asked for more.
func (s *WalkState) Enter(depth, logicalDepth int) bool {
	if logicalDepth > s.MaxDepth || depth > max(s.MaxDepth, DefaultMaxDepth) || !s.Budget.Admit() {
		s.Complete = false
		return false
	}
	return true
}

// MarkIncomplete records a bound or enumeration failure skipping a node.
func (s *WalkState) MarkIncomplete() { s.Complete = false }

// IsAnonymousWrapper ports uia/mod.rs is_anonymous_wrapper: a generic
// container (Group/Pane/Custom) with nothing of its own — no name, value,
// automation id, help text or action. Such a node has no row and spends no
// max_depth.
func IsAnonymousWrapper(controlType, name, value, automationID, helpText string, hasActions bool) bool {
	blank := func(text string) bool { return strings.TrimSpace(text) == "" }
	switch controlType {
	case "Group", "Pane", "Custom":
	default:
		return false
	}
	return !hasActions && blank(name) && blank(value) && blank(automationID) && blank(helpText)
}

// ChildDepths ports child_depths: the rendered indent follows the raw depth;
// max_depth bounds the logical depth, which an anonymous wrapper passes
// through unchanged.
func ChildDepths(depth, logicalDepth int, anonymousWrapper bool) (int, int) {
	logical := logicalDepth
	if !anonymousWrapper {
		logical = logicalDepth + 1
	}
	return depth + 1, logical
}
