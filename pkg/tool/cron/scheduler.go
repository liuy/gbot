// Per-engine cron scheduler Manager.
// Source: utils/cronScheduler.ts createCronScheduler + hooks/useScheduledTasks.ts
// fire path. Divergences (plan-approved): strict per-session ownership at
// load time instead of CC's single-process memory routing — each Manager only
// fires, lists and deletes the durable tasks stamped with its engine's live
// session; the missed-task surfacing is owner-scoped; the chokidar watcher is
// replaced by per-tick stat reloads; inFlight dedup is dropped (Go writes are
// synchronous inside check()); the fire rides EnqueueAttachment(ItemModePrompt,
// PriorityNext, OriginCron) — CC enqueues mode:'prompt', priority:'later',
// isMeta:true. Running two gbot daemons on one projectspace is NOT supported:
// the file store is last-writer-wins (the old scheduler lock that papered
// over this is gone).
package cron

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/liuy/gbot/pkg/types"
)

const checkInterval = time.Second

// Sink is the engine surface the scheduler fires into. The busy gate mirrors
// CC's isLoading() check — jobs only fire while the engine is idle.
// SessionID is the engine's live session and doubles as the durable-task
// owner key; it reads "" during the boot window before the session is
// assigned (the manager parks the file surface until it resolves).
type Sink interface {
	EnqueueAttachment(item types.QueuedItem)
	IsBusy() bool
	SessionID() string
}

// Delete rejections. Sentinel-wrapped so the tool layer can distinguish the
// two user-facing messages (CC CronDeleteTool's "No scheduled job" vs
// "owned by another" split).
var (
	// ErrTaskUnknown wraps as `cron: unknown task id %q` (the pre-routing
	// wording — history strings keep matching).
	ErrTaskUnknown = errors.New("cron: unknown task id")
	// ErrTaskNotOwner wraps as `cron: task owned by another session %q`.
	ErrTaskNotOwner = errors.New("cron: task owned by another session")
)

// Manager schedules prompts for one engine: session tasks in memory, durable
// tasks in the per-dir file store. Durable file tasks are strictly owned:
// only the tasks whose OwnerSessionID equals the sink's live session are
// processed, listed or deletable here. An empty stamp is an orphan — the
// owner session "" does not exist, so the owner-online sweep deletes it.
type Manager struct {
	dir   string
	store *Store

	mu            sync.Mutex
	sink          Sink
	session       []Task
	nextFireAt    map[string]int64
	missedAsked   map[string]bool
	sessionOnly   bool
	sessionExists func(sessionID string) (bool, error)
	lastOwner     string
	started       bool
	stopped       bool
	stopCh        chan struct{}
	done          chan struct{}
	nowFn         func() time.Time
}

// NewManager builds a Manager for a projectspace dir. dir == "" leaves it
// inert (Create errors, Start/Stop no-ops).
func NewManager(dir string) *Manager {
	m := &Manager{
		dir:         dir,
		nextFireAt:  map[string]int64{},
		missedAsked: map[string]bool{},
		stopCh:      make(chan struct{}),
		done:        make(chan struct{}),
		nowFn:       time.Now,
	}
	if dir != "" {
		m.store = storeFor(dir)
	}
	return m
}

// SetSink wires the engine (called from WireEngine before Start).
func (m *Manager) SetSink(s Sink) {
	m.mu.Lock()
	m.sink = s
	m.mu.Unlock()
}

// SetSessionOnly switches the Manager to sub-agent semantics: ticker for
// session tasks only — no file store, durable creates rejected.
func (m *Manager) SetSessionOnly() {
	m.mu.Lock()
	m.sessionOnly = true
	m.mu.Unlock()
}

// SetSessionExists injects the session-liveness oracle (projectspace sessions
// table) used by the orphan sweep. nil keeps the sweep off (degraded boot).
func (m *Manager) SetSessionExists(fn func(sessionID string) (bool, error)) {
	m.mu.Lock()
	m.sessionExists = fn
	m.mu.Unlock()
}

// SetNow overrides the clock (test seam).
func (m *Manager) SetNow(fn func() time.Time) {
	m.mu.Lock()
	m.nowFn = fn
	m.mu.Unlock()
}

// Dir returns the projectspace dir the durable store lives in ("" when
// inert).
func (m *Manager) Dir() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dir
}

// Running reports whether the tick loop is active.
func (m *Manager) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.started
}

// StoreFor exposes the process-shared durable store for a dir (bootstrap and
// tests).
func StoreFor(dir string) *Store { return storeFor(dir) }

// liveManagers counts live Manager tick loops. run() decrements BEFORE
// closing done, so once Manager.Stop() returns (done observed closed) the
// decrement is already visible — the engine tests use that to pin sub-manager
// teardown against RunAgent's return.
var liveManagers atomic.Int32

// LiveManagers reports how many scheduler tick loops are running right now.
func LiveManagers() int32 { return liveManagers.Load() }

// Enabled reports whether cron tooling is active: GBOT_DISABLE_CRON truthy
// ({1,true,yes,on}, case-insensitive, trimmed — CC isEnvTruthy) disables it.
func Enabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("GBOT_DISABLE_CRON")))
	switch v {
	case "1", "true", "yes", "on":
		return false
	}
	return true
}

// Start enables the scheduler tick loop. Idempotent. Missed-task surfacing
// and file processing happen inside check() once the owner session resolves
// (the boot window orders WireEngine before the session assignment).
func (m *Manager) Start() error {
	m.mu.Lock()
	if m.dir == "" || m.started || m.stopped {
		m.mu.Unlock()
		return nil
	}
	m.started = true
	m.mu.Unlock()

	go m.run()
	return nil
}

// StartIfTasksExist boots the scheduler when durable tasks exist (CC
// hasCronTasksSync auto-enable at start()). HasTasks is deliberately
// unfiltered: "the projectspace has durable work" is the boot question —
// owner filtering happens per tick once the session resolves, and an idle
// ticker over foreign-only tasks is harmless.
func (m *Manager) StartIfTasksExist() {
	m.mu.Lock()
	dir := m.dir
	store := m.store
	m.mu.Unlock()
	if dir == "" {
		return
	}
	if store.HasTasks() {
		_ = m.Start()
	}
}

// Stop tears down the ticker goroutine (waiting for it to exit).
// Idempotent; a stopped Manager never restarts (the closed stopCh
// would immediately end any new run).
func (m *Manager) Stop() {
	m.mu.Lock()
	if m.dir == "" || !m.started {
		m.mu.Unlock()
		return
	}
	m.started = false
	m.stopped = true
	close(m.stopCh)
	m.mu.Unlock()

	<-m.done
}

// run is the tick loop: 1s checks.
func (m *Manager) run() {
	liveManagers.Add(1)
	defer close(m.done)
	defer liveManagers.Add(-1)
	checkTick := time.NewTicker(checkInterval)
	defer checkTick.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-checkTick.C:
			m.check()
		}
	}
}

// ownerOnlineLocked runs the owner-online work: the missed ONE-SHOT scan
// (CC load(initial=true), reworded: the judgment unit is the owner session,
// not the daemon). m.mu must be held; owner must be the new non-empty owner.
func (m *Manager) ownerOnlineLocked(owner string) {
	m.store.Refresh()
	tasks := m.store.Read()
	// Orphan sweep: tasks whose owner session does not exist in the
	// projectspace are garbage — their session can never come back online to
	// fire them. An empty stamp is an orphan too: session "" never existed.
	// Scans the whole file (shared-surface hygiene duty of every root
	// manager). Any oracle failure aborts the round: prefer under-deletion.
	if m.sessionExists != nil {
		var orphans []string
		uncertain := false
		for _, t := range tasks {
			exists, err := m.sessionExists(t.OwnerSessionID)
			if err != nil {
				uncertain = true
				break
			}
			if !exists {
				orphans = append(orphans, t.ID)
			}
		}
		if uncertain {
			slog.Warn("cron: orphan sweep skipped: session exists oracle failed")
		} else if len(orphans) > 0 {
			if err := m.store.Remove(orphans); err != nil {
				slog.Warn("cron: remove orphaned tasks", "error", err)
			}
		}
	}
	nowMs := m.now().UnixMilli()
	var missed []Task
	var missedIDs []string
	for _, t := range FindMissedTasks(tasks, nowMs) {
		if !m.ownsTask(t, owner) || t.Recurring || m.missedAsked[t.ID] {
			continue
		}
		m.missedAsked[t.ID] = true
		// nextFireAt sentinel: never let check() re-fire the raw prompt while
		// the removal lands (CC sets Infinity for the same window).
		m.nextFireAt[t.ID] = neverFireAt
		missed = append(missed, t)
		missedIDs = append(missedIDs, t.ID)
	}
	if len(missed) == 0 {
		return
	}
	m.fireLocked(BuildMissedTaskNotification(missed))
	if err := m.store.Remove(missedIDs); err != nil {
		// The notification already told the user the tasks were removed; a
		// failed removal leaves them in the file, but missedAsked and the
		// neverFireAt sentinel keep them silent for this process's lifetime
		// — they can resurface only after a restart. Daemon log, not the
		// terminal.
		slog.Warn("cron: remove missed tasks", "error", err)
	}
}

// check is the 1s tick body. Source: cronScheduler.ts check(). The owner is
// resolved live from the sink each tick: a session change is an
// owner-online event (missed scan), and the file loop only touches tasks the
// current owner owns.
func (m *Manager) check() {
	m.mu.Lock()
	defer m.mu.Unlock()

	owner := ""
	if m.sink != nil {
		if m.sink.IsBusy() {
			return
		}
		owner = m.sink.SessionID()
	}
	if !m.sessionOnly && owner != "" && owner != m.lastOwner {
		// Owner-online must precede the process loop in the same tick:
		// missed one-shots get their neverFireAt sentinel + removal here,
		// so the raw prompt is never double-delivered below.
		m.ownerOnlineLocked(owner)
		m.lastOwner = owner
	}

	now := m.now().UnixMilli()
	seen := map[string]bool{}
	// File-backed recurring tasks that fired this tick — batched into one
	// MarkFired write after the loop (N fires = one write).
	var firedFileRecurring []string

	// Shared loop body; isSession routes the one-shot cleanup path.
	process := func(t Task, isSession bool) {
		seen[t.ID] = true

		next, known := m.nextFireAt[t.ID]
		if !known {
			// First sight — anchor from lastFiredAt (recurring) or createdAt.
			// Never-fired recurring tasks use createdAt: anchoring from `now`
			// would compute next-year for pinned crons (`30 14 27 2 *`) when
			// isLoading delayed this tick past the fire time. Fired-before
			// tasks use lastFiredAt so a restarted process reconstructs the
			// same nextFireAt the prior one had in memory.
			if t.Recurring {
				from := t.CreatedAt
				if t.LastFiredAt != 0 {
					from = t.LastFiredAt
				}
				next = neverFireAt
				if n, ok := JitteredNextCronRunMs(t.Cron, from, t.ID); ok {
					next = n
				}
			} else {
				next = neverFireAt
				if n, ok := OneShotJitteredNextCronRunMs(t.Cron, t.CreatedAt, t.ID); ok {
					next = n
				}
			}
			m.nextFireAt[t.ID] = next
		}

		if now < next {
			return
		}

		m.fireLocked(t.Prompt)

		// Aged-out recurring tasks fall through to the one-shot delete paths:
		// they fire one last time, then are removed.
		aged := IsRecurringTaskAged(t, now, RecurringMaxAgeMs)
		if t.Recurring && !aged {
			// Reschedule from now (not from next) to avoid rapid catch-up if
			// the engine was blocked.
			var newNext int64 = neverFireAt
			if n, ok := JitteredNextCronRunMs(t.Cron, now, t.ID); ok {
				newNext = n
			}
			m.nextFireAt[t.ID] = newNext
			if !isSession {
				firedFileRecurring = append(firedFileRecurring, t.ID)
			}
		} else if isSession {
			m.session = removeSessionTasks(m.session, []string{t.ID})
			delete(m.nextFireAt, t.ID)
		} else {
			_ = m.store.Remove([]string{t.ID})
			delete(m.nextFireAt, t.ID)
		}
	}

	// File-backed tasks: strictly the current owner's. Foreign and unowned
	// tasks stay dormant — unowned ones are orphan-swept at owner-online.
	if !m.sessionOnly && owner != "" {
		m.store.Refresh()
		for _, t := range m.store.Read() {
			if m.ownsTask(t, owner) {
				process(t, false)
			}
		}
		if len(firedFileRecurring) > 0 {
			_ = m.store.MarkFired(firedFileRecurring, now)
		}
	}
	// Session-only tasks: process-private, no owner concept.
	for _, t := range append([]Task(nil), m.session...) {
		process(t, true)
	}

	if len(seen) == 0 {
		// No live tasks this tick — clear the whole schedule.
		m.nextFireAt = map[string]int64{}
		return
	}
	// Evict schedule entries for tasks no longer present.
	for id := range m.nextFireAt {
		if !seen[id] {
			delete(m.nextFireAt, id)
		}
	}
}

// ownsTask is the ownership gate (fire, list, delete): the task carries this
// owner's stamp. The stamp must be a real session — an empty stamp matches
// nothing (session "" does not exist), so unowned tasks are invisible to
// everyone and swept as orphans at owner-online.
func (m *Manager) ownsTask(t Task, owner string) bool {
	return t.OwnerSessionID != "" && t.OwnerSessionID == owner
}

// sinkSessionIDLocked reads the live engine session ("" with no sink).
// Callers hold m.mu.
func (m *Manager) sinkSessionIDLocked() string {
	if m.sink == nil {
		return ""
	}
	return m.sink.SessionID()
}

// CountAll is the MAX_JOBS gate: the whole file plus this manager's session
// tasks, unfiltered. CC counts the whole file too (listAllCronTasks), so the
// cap must not shrink to the per-owner visible set.
func (m *Manager) CountAll() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dir == "" {
		return len(m.session)
	}
	m.store.Refresh()
	return len(m.store.Read()) + len(m.session)
}

func (m *Manager) now() time.Time {
	return m.nowFn()
}

// fireLocked enqueues the fired prompt through the engine's idle-wake path;
// check()/ownerOnlineLocked call it with m.mu already held so ticker ticks and
// direct test calls cannot double-fire.
func (m *Manager) fireLocked(prompt string) {
	if m.sink == nil {
		return
	}
	m.sink.EnqueueAttachment(types.QueuedItem{
		UUID:      uuid.New().String(),
		Value:     prompt,
		Mode:      types.ItemModePrompt,
		Priority:  types.PriorityNext,
		Origin:    &types.MessageOrigin{Kind: types.OriginCron},
		Timestamp: m.now(),
	})
}

// Create mints an 8-hex id, stores the task (session memory or file), and
// enables the scheduler so the task fires this session (CC
// setScheduledTasksEnabled(true)).
func (m *Manager) Create(cron, prompt string, recurring, durable bool) (string, error) {
	id, err := m.create(cron, prompt, recurring, durable)
	if err != nil {
		return "", err
	}
	_ = m.Start()
	return id, nil
}

func (m *Manager) create(cron, prompt string, recurring, durable bool) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dir == "" {
		return "", errors.New("cron: scheduler not available (no project directory)")
	}
	if durable && m.sessionOnly {
		return "", errors.New("durable crons are not supported in sub-agent sessions (sub-agents do not persist across sessions)")
	}
	// Production Creates always run after SetSink (tools only execute once
	// WireEngine has wired the engine), so a missing owner here is a wiring
	// bug — fail loudly rather than persisting an unownable task.
	owner := m.sinkSessionIDLocked()
	if durable && owner == "" {
		return "", errors.New("cron: durable create needs an owner session — the engine session is not assigned yet")
	}
	id := uuid.New().String()[:8]
	t := Task{ID: id, Cron: cron, Prompt: prompt, CreatedAt: m.now().UnixMilli(), Recurring: recurring}
	if durable {
		t.OwnerSessionID = owner
		if err := m.store.Add(t); err != nil {
			return "", fmt.Errorf("cron: persist task: %w", err)
		}
	} else {
		m.session = append(m.session, t)
	}
	return id, nil
}

// List returns the visible durable tasks (the owner's own, stamped
// Durable=true) plus this manager's session tasks (Durable=false).
// sessionOnly managers see only their session tasks — the file surface does
// not exist for sub-agents.
func (m *Manager) List() []Task {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dir == "" || m.sessionOnly {
		tasks := append([]Task(nil), m.session...)
		for i := range tasks {
			tasks[i].Durable = false
		}
		return tasks
	}
	owner := m.sinkSessionIDLocked()
	m.store.Refresh()
	var out []Task
	for _, t := range m.store.Read() {
		if !m.ownsTask(t, owner) {
			continue
		}
		t.Durable = true
		out = append(out, t)
	}
	for _, t := range m.session {
		t.Durable = false
		out = append(out, t)
	}
	return out
}

// Delete removes by id: session sweep first, then the file store.
// Rejections distinguish unknown ids (ErrTaskUnknown) from tasks owned by
// another session (ErrTaskNotOwner) so the tool layer can mirror CC's
// two-stage delete wording.
func (m *Manager) Delete(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dir == "" {
		return fmt.Errorf("%w %q", ErrTaskUnknown, id)
	}
	remaining, removed := filterSession(m.session, id)
	if removed {
		m.session = remaining
		delete(m.nextFireAt, id)
		return nil
	}
	if m.sessionOnly {
		return fmt.Errorf("%w %q", ErrTaskUnknown, id)
	}
	owner := m.sinkSessionIDLocked()
	var match Task
	found := false
	for _, t := range m.store.Read() {
		if t.ID == id {
			match, found = t, true
			break
		}
	}
	if !found {
		return fmt.Errorf("%w %q", ErrTaskUnknown, id)
	}
	if !m.ownsTask(match, owner) {
		// Boot window (sink session unassigned): an invisible match reads as
		// "unknown" rather than a misleading ownership claim — the task may
		// simply be this engine's, with its owner stamp not yet resolved (a
		// sub-second window: the session assignment follows WireEngine).
		if owner == "" {
			return fmt.Errorf("%w %q", ErrTaskUnknown, id)
		}
		return fmt.Errorf("%w %q", ErrTaskNotOwner, id)
	}
	if err := m.store.Remove([]string{id}); err != nil {
		return err
	}
	delete(m.nextFireAt, id)
	return nil
}

func removeSessionTasks(tasks []Task, ids []string) []Task {
	idSet := map[string]bool{}
	for _, id := range ids {
		idSet[id] = true
	}
	out := tasks[:0:0]
	for _, t := range tasks {
		if !idSet[t.ID] {
			out = append(out, t)
		}
	}
	return out
}

func filterSession(tasks []Task, id string) ([]Task, bool) {
	for i, t := range tasks {
		if t.ID == id {
			out := append([]Task(nil), tasks[:i]...)
			return append(out, tasks[i+1:]...), true
		}
	}
	return tasks, false
}

// BuildMissedTaskNotification renders the missed one-shot catch-up prompt.
// Guidance precedes the task list and each prompt is wrapped in a code fence
// one longer than any backtick run inside it, so a multi-line prompt cannot
// close the fence early and un-wrap trailing text (CommonMark rule). Source:
// cronScheduler.ts buildMissedTaskNotification — reworded for gbot (no
// AskUserQuestion tool; projectspace wording; fixed date format).
func BuildMissedTaskNotification(missed []Task) string {
	plural := len(missed) > 1
	taskWord := "task was"
	pronoun := "It has"
	executeWord := "this prompt yet"
	eachWord := "it"
	// The miss is judged per owner SESSION (not per daemon): a task whose
	// owner session was inactive missed its window even if other gbot
	// sessions ran.
	ownerWord := "its session"
	beWord := "was"
	if plural {
		taskWord = "tasks were"
		pronoun = "They have"
		executeWord = "these prompts yet"
		eachWord = "each one"
		ownerWord = "their sessions"
		beWord = "were"
	}
	header := "The following one-shot scheduled " + taskWord + " missed while " + ownerWord + " " + beWord + " not running. " +
		pronoun + " already been removed from the project's scheduled_tasks.json in the gbot projectspace.\n\n" +
		"Do NOT execute " + executeWord + ". " +
		"First ask the user in your reply whether to run " + eachWord + " now. " +
		"Only execute if the user confirms."

	blocks := make([]string, 0, len(missed))
	for _, t := range missed {
		meta := "[" + CronToHuman(t.Cron) + ", created " +
			time.UnixMilli(t.CreatedAt).Local().Format("2006-01-02 15:04") + "]"
		fence := strings.Repeat("`", max(3, longestBacktickRun(t.Prompt)+1))
		blocks = append(blocks, meta+"\n"+fence+"\n"+t.Prompt+"\n"+fence)
	}
	return header + "\n\n" + strings.Join(blocks, "\n\n")
}

// longestBacktickRun returns the longest consecutive backtick run in s.
func longestBacktickRun(s string) int {
	longest, cur := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			cur++
			if cur > longest {
				longest = cur
			}
			continue
		}
		cur = 0
	}
	return longest
}
