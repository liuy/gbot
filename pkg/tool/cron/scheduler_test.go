package cron

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/types"
)

// fakeClock is an atomic test clock: the ticker goroutine reads it every
// second while tests advance it.
type fakeClock struct{ nano atomic.Int64 }

func newFakeClock(t time.Time) *fakeClock {
	var c fakeClock
	c.nano.Store(t.UnixNano())
	return &c
}

func (c *fakeClock) Now() time.Time                { return time.Unix(0, c.nano.Load()) }
func (c *fakeClock) Set(t time.Time)               { c.nano.Store(t.UnixNano()) }
func (c *fakeClock) Add(d time.Duration) time.Time { return time.Unix(0, c.nano.Add(int64(d))) }

// fakeSink records enqueued items, toggles busy, and plays the engine's live
// session for the scheduler's owner resolution.
type fakeSink struct {
	mu      sync.Mutex
	items   []types.QueuedItem
	busy    bool
	session string
}

func (s *fakeSink) EnqueueAttachment(item types.QueuedItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append(s.items, item)
}

func (s *fakeSink) IsBusy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy
}

// SessionID and setSession are the only sanctioned session accessors: the
// ticker goroutine reads through SessionID while tests mutate through
// setSession, both under mu (-race discipline).
func (s *fakeSink) SessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.session
}

func (s *fakeSink) setSession(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.session = id
}

func (s *fakeSink) recorded() []types.QueuedItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]types.QueuedItem(nil), s.items...)
}

// newTestManager builds a started Manager (lock owned, ticker running) with
// a fake clock at t0 and a recording sink. check() may also be called
// directly — Manager.mu serializes it against the ticker.
func newTestManager(t *testing.T, dir string) (*Manager, *fakeSink, *fakeClock) {
	t.Helper()
	pinLocalCST(t)
	t0 := time.Date(2026, 11, 11, 10, 0, 0, 0, time.Local)
	clock := newFakeClock(t0)
	m := NewManager(dir)
	sink := &fakeSink{session: "owner-a"}
	m.SetSink(sink)
	m.SetNow(clock.Now)
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(m.Stop)
	return m, sink, clock
}

func TestOneShotSessionFire(t *testing.T) {
	m, sink, clock := newTestManager(t, t.TempDir())
	id, err := m.Create("* * * * *", "check the time", false, false)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(id) != 8 {
		t.Errorf("id = %q, want 8 hex chars", id)
	}

	// Before the fire time: nothing.
	m.check()
	if items := sink.recorded(); len(items) != 0 {
		t.Fatalf("check before fire time enqueued %d items, want 0", len(items))
	}

	// Past the next match: exactly one prompt item with cron origin.
	clock.Add(61 * time.Second)
	m.check()
	items := sink.recorded()
	if len(items) != 1 {
		t.Fatalf("check after fire time enqueued %d items, want 1", len(items))
	}
	it := items[0]
	if it.Value != "check the time" {
		t.Errorf("Value = %q, want the prompt", it.Value)
	}
	if it.Mode != types.ItemModePrompt {
		t.Errorf("Mode = %q, want prompt", it.Mode)
	}
	if it.Origin == nil || it.Origin.Kind != types.OriginCron {
		t.Errorf("Origin = %+v, want cron kind", it.Origin)
	}
	if it.Priority != types.PriorityNext {
		t.Errorf("Priority = %q, want next", it.Priority)
	}
	if it.UUID == "" {
		t.Error("UUID is empty")
	}
	if tasks := m.List(); len(tasks) != 0 {
		t.Errorf("session store after one-shot fire = %d tasks, want 0", len(tasks))
	}
	// Second check at the same now: no double fire.
	m.check()
	if items := sink.recorded(); len(items) != 1 {
		t.Errorf("second check enqueued %d more items, want still 1 total", len(items))
	}
}

func TestOneShotDurableFireRemovesFromFile(t *testing.T) {
	dir := t.TempDir()
	m, sink, clock := newTestManager(t, dir)
	if _, err := m.Create("0 6 * * *", "durable ping", false, true); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !m.store.HasTasks() {
		t.Fatal("durable create did not write the file")
	}
	// 2026-11-11 10:00 → next 06:00 fire is tomorrow; jump past it.
	clock.Add(20 * 3600 * time.Second)
	m.check()
	items := sink.recorded()
	if len(items) != 1 || items[0].Value != "durable ping" {
		t.Fatalf("durable one-shot fire items = %+v", items)
	}
	if m.store.HasTasks() {
		t.Error("one-shot durable task still in file after fire")
	}
}

func TestRecurringFireReschedulesFromNow(t *testing.T) {
	dir := t.TempDir()
	m, sink, clock := newTestManager(t, dir)
	t0 := clock.Now()
	id, err := m.Create("*/5 * * * *", "hydration check", true, true)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// The first fire is at jittered(*/5 from createdAt) — id-dependent, so
	// derive it instead of hardcoding 10:05.
	firstNext, ok := JitteredNextCronRunMs("*/5 * * * *", t0.UnixMilli(), id)
	if !ok {
		t.Fatal("JitteredNextCronRunMs failed")
	}
	fireTime := time.UnixMilli(firstNext).Add(time.Second)
	clock.Set(fireTime)
	m.check()
	if items := sink.recorded(); len(items) != 1 {
		t.Fatalf("first recurring fire enqueued %d items, want 1", len(items))
	}
	// lastFiredAt persisted in the file.
	tasks := m.store.Read()
	if len(tasks) != 1 || tasks[0].LastFiredAt != fireTime.UnixMilli() {
		t.Fatalf("lastFiredAt not persisted: %+v (want %d)", tasks, fireTime.UnixMilli())
	}
	// Immediate re-check at the same instant must not refire (reschedule from
	// now, not from the old next).
	m.check()
	if items := sink.recorded(); len(items) != 1 {
		t.Errorf("immediate re-check fired again: %d items", len(items))
	}
	// The next fire time is anchored from the fire time.
	wantNext, ok := JitteredNextCronRunMs("*/5 * * * *", fireTime.UnixMilli(), id)
	if !ok {
		t.Fatal("JitteredNextCronRunMs failed")
	}
	m.mu.Lock()
	gotNext := m.nextFireAt[id]
	m.mu.Unlock()
	if gotNext != wantNext {
		t.Errorf("next fire = %d, want %d (rescheduled from fire time)", gotNext, wantNext)
	}
	// Task stays in the file (recurring).
	if !m.store.HasTasks() {
		t.Error("recurring durable task removed after fire")
	}
}

func TestFirstSightAnchorsFromLastFiredAt(t *testing.T) {
	dir := t.TempDir()
	m, sink, clock := newTestManager(t, dir)
	prevFire := clock.Now().Add(-3 * time.Minute)
	if err := m.store.Add(Task{
		ID: "aa112233", Cron: "*/5 * * * *", Prompt: "stale anchor", OwnerSessionID: "owner-a",
		CreatedAt: clock.Now().Add(-24 * time.Hour).UnixMilli(), LastFiredAt: prevFire.UnixMilli(), Recurring: true,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// First sight anchors from lastFiredAt: next = jittered(*/5 from -3min)
	// = up to +5min+jitter away — a now-anchored computation would instead
	// fire immediately.
	m.check()
	if items := sink.recorded(); len(items) != 0 {
		t.Fatalf("first sight fired %d items, want 0 (anchored from lastFiredAt)", len(items))
	}
	// ...and it does fire once the lastFiredAt-anchored next passes.
	want, ok := JitteredNextCronRunMs("*/5 * * * *", prevFire.UnixMilli(), "aa112233")
	if !ok {
		t.Fatal("JitteredNextCronRunMs failed")
	}
	clock.Set(time.UnixMilli(want).Add(time.Second))
	m.check()
	if items := sink.recorded(); len(items) != 1 || items[0].Value != "stale anchor" {
		t.Fatalf("anchored fire items = %+v", items)
	}
}

func TestIsBusyGate(t *testing.T) {
	m, sink, clock := newTestManager(t, t.TempDir())
	if _, err := m.Create("* * * * *", "gated", false, false); err != nil {
		t.Fatalf("Create: %v", err)
	}
	clock.Add(61 * time.Second)
	sink.busy = true
	m.check()
	if items := sink.recorded(); len(items) != 0 {
		t.Fatalf("busy check fired %d items, want 0", len(items))
	}
	sink.busy = false
	m.check()
	if items := sink.recorded(); len(items) != 1 {
		t.Fatalf("idle check fired %d items, want 1", len(items))
	}
}

func TestAgedRecurringFinalFireThenDelete(t *testing.T) {
	dir := t.TempDir()
	m, sink, clock := newTestManager(t, dir)
	old := clock.Now().Add(-8 * 24 * time.Hour)
	if err := m.store.Add(Task{ID: "aged0001", Cron: "* * * * *", Prompt: "old timer", CreatedAt: old.UnixMilli(), Recurring: true, OwnerSessionID: "owner-a"}); err != nil {
		t.Fatalf("seed aged: %v", err)
	}
	if err := m.store.Add(Task{ID: "perm0001", Cron: "* * * * *", Prompt: "forever", CreatedAt: old.UnixMilli(), Recurring: true, Permanent: true, OwnerSessionID: "owner-a"}); err != nil {
		t.Fatalf("seed permanent: %v", err)
	}
	m.check()
	items := sink.recorded()
	if len(items) != 2 {
		t.Fatalf("aged+permanent fires = %d items, want 2", len(items))
	}
	vals := map[string]bool{}
	for _, it := range items {
		vals[it.Value] = true
	}
	if !vals["old timer"] || !vals["forever"] {
		t.Errorf("fired values = %v", vals)
	}
	remaining := map[string]bool{}
	for _, task := range m.store.Read() {
		remaining[task.ID] = true
	}
	if remaining["aged0001"] {
		t.Error("aged recurring task survived its final fire")
	}
	if !remaining["perm0001"] {
		t.Error("permanent task was deleted despite the exemption")
	}
}

// A failed missed-task removal is a daemon log event: it must surface through
// slog (gbot.log), never as raw stderr on the user's terminal.
func TestMissedRemoveFailureGoesToSlogNotStderr(t *testing.T) {
	pinLocalCST(t)
	dir := t.TempDir()
	t0 := time.Date(2026, 11, 11, 10, 0, 0, 0, time.Local)
	// The store's write path is deterministically broken on every platform
	// and for root too: dir sits under a regular file, so MkdirAll in
	// writeLocked fails ENOTDIR, while the seeded cache survives refresh
	// (stat of the missing file never changes) and the missed scan still
	// finds the task.
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	storeDir := filepath.Join(blocker, "sub")
	task := Task{ID: "miss0099", Cron: "0 6 * * *", Prompt: "missed one-shot", CreatedAt: t0.Add(-7 * time.Hour).UnixMilli(), OwnerSessionID: "owner-a"}
	m := NewManager(dir)
	m.store = &Store{dir: storeDir, cached: []Task{task}, loaded: true, stat: statFile(filepath.Join(storeDir, tasksFileName))}
	sink := &fakeSink{session: "owner-a"}
	clock := newFakeClock(t0)
	m.SetSink(sink)
	m.SetNow(clock.Now)

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	defer slog.SetDefault(prevLogger)

	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prevStderr := os.Stderr
	os.Stderr = stderrW

	startErr := m.Start()
	os.Stderr = prevStderr
	if err := stderrW.Close(); err != nil {
		t.Fatal(err)
	}
	stderrOut, _ := io.ReadAll(stderrR)

	if startErr != nil {
		t.Fatalf("Start: %v", startErr)
	}
	t.Cleanup(m.Stop)
	// The owner-online scan runs inside check() — direct call for the
	// deterministic path (the ticker would reach it within 1s either way).
	m.check()
	items := sink.recorded()
	if len(items) != 1 {
		t.Fatalf("check enqueued %d items, want the missed notification", len(items))
	}
	if stderrText := string(stderrOut); stderrText != "" {
		t.Errorf("stderr must stay clean, got: %s", stderrText)
	}
	if !strings.Contains(logBuf.String(), "remove missed") {
		t.Errorf("failed removal must be logged via slog, log: %s", logBuf.String())
	}
}

// TestMissedOnStartOwnerGated is the owner-online missed scan: one-shots the
// owner missed while its session was down surface once and are removed;
// recurring catch-up fires through check(); foreign missed tasks surface
// nothing and stay in the file.
func TestMissedOnStartOwnerGated(t *testing.T) {
	dir := t.TempDir()
	pinLocalCST(t)
	t0 := time.Date(2026, 11, 11, 10, 0, 0, 0, time.Local)
	s := storeFor(dir)
	if err := s.Add(Task{ID: "miss0001", Cron: "0 6 * * *", Prompt: "missed one-shot", CreatedAt: t0.Add(-7 * time.Hour).UnixMilli(), OwnerSessionID: "owner-a"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := s.Add(Task{ID: "miss0002", Cron: "0 6 * * *", Prompt: "missed recurring", CreatedAt: t0.Add(-7 * time.Hour).UnixMilli(), Recurring: true, OwnerSessionID: "owner-a"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := s.Add(Task{ID: "miss0003", Cron: "0 6 * * *", Prompt: "foreign missed", CreatedAt: t0.Add(-7 * time.Hour).UnixMilli(), OwnerSessionID: "owner-b"}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	m := NewManager(dir)
	sink := &fakeSink{session: "owner-a"}
	clock := newFakeClock(t0)
	m.SetSink(sink)
	m.SetNow(clock.Now)
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(m.Stop)

	// check() drives the owner-online scan (Start no longer loads sync).
	// One check = notification (ownerOnlineLocked) + recurring catch-up fire
	// (the process loop right after it).
	m.check()
	items := sink.recorded()
	if len(items) != 2 {
		t.Fatalf("first check enqueued %d items, want 2 (notification + recurring fire)", len(items))
	}
	notif := items[0].Value
	for _, want := range []string{
		"The following one-shot scheduled task was missed while its session was not running.",
		"already been removed",
		"Do NOT execute this prompt yet.",
		"ask the user in your reply whether to run it now",
		"Every day at 06:00",
		"```\nmissed one-shot\n```",
	} {
		if !strings.Contains(notif, want) {
			t.Errorf("notification missing %q:\n%s", want, notif)
		}
	}
	if strings.Contains(notif, "missed recurring") {
		t.Error("recurring task leaked into the missed notification (check() owns it)")
	}
	if strings.Contains(notif, "foreign missed") {
		t.Error("foreign task leaked into the missed notification (owner-gated)")
	}
	if items[1].Value != "missed recurring" {
		t.Errorf("second item = %q, want the recurring prompt", items[1].Value)
	}
	// One-shot deleted from the file; recurring stays.
	remaining := map[string]bool{}
	for _, task := range s.Read() {
		remaining[task.ID] = true
	}
	if remaining["miss0001"] {
		t.Error("missed one-shot still in file after notification")
	}
	if !remaining["miss0002"] {
		t.Error("missed recurring removed from file (must fire via check())")
	}
	if !remaining["miss0003"] {
		t.Error("foreign missed task removed from file (owner-gated)")
	}
}

func TestMissedNotificationPluralAndFence(t *testing.T) {
	pinLocalCST(t)
	created := time.Date(2026, 11, 4, 9, 0, 0, 0, time.Local)
	text := BuildMissedTaskNotification([]Task{
		{ID: "aabb0001", Cron: "0 9 * * 3", Prompt: "first ``` prompt", CreatedAt: created.UnixMilli()},
		{ID: "aabb0002", Cron: "30 14 * * *", Prompt: "second", CreatedAt: created.UnixMilli()},
	})
	for _, want := range []string{
		"The following one-shot scheduled tasks were missed while their sessions were not running.",
		"They have already been removed",
		"Do NOT execute these prompts yet.",
		"whether to run each one now",
		"Every Wednesday at 09:00",
		"Every day at 14:30",
		"created 2026-11-04 09:00",
		// Longest backtick run in "first ``` prompt" is 3 → 4-backtick fence.
		"````\nfirst ``` prompt\n````",
		"```\nsecond\n```",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("plural notification missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "task was missed") {
		t.Error("singular header leaked into plural notification")
	}
}

func TestExternalEditSeenByCheck(t *testing.T) {
	dir := t.TempDir()
	m, sink, clock := newTestManager(t, dir)
	// Consume the owner transition with an empty file (the missed scan runs
	// once per transition — an externally written task landing after it is
	// handled purely by the process loop, the visibility this test pins).
	m.check()
	// "Another process" writes a one-shot task directly; the fire time
	// (10:03) is in the future so the clock advance, not the write, gates it.
	if err := storeFor(dir).Write([]Task{{ID: "extl0001", Cron: "3 * * * *", Prompt: "from outside", CreatedAt: clock.Now().UnixMilli(), OwnerSessionID: "owner-a"}}); err != nil {
		t.Fatalf("external write: %v", err)
	}
	clock.Add(3*time.Minute + time.Second)
	m.check()
	items := sink.recorded()
	if len(items) != 1 || items[0].Value != "from outside" {
		t.Fatalf("external task not picked up: %+v", items)
	}
}

func TestEvictionOfDeletedIds(t *testing.T) {
	m, _, _ := newTestManager(t, t.TempDir())
	id, err := m.Create("* * * * *", "evict me", false, false)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// First sight seeds the schedule entry.
	m.check()
	m.mu.Lock()
	if _, ok := m.nextFireAt[id]; !ok {
		m.mu.Unlock()
		t.Fatal("nextFireAt missing the created task")
	}
	m.mu.Unlock()
	if err := m.Delete(id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	m.check()
	m.mu.Lock()
	_, still := m.nextFireAt[id]
	m.mu.Unlock()
	if still {
		t.Error("deleted task's nextFireAt entry survived the check eviction")
	}
}

func TestStartIdempotentStopJoinsTicker(t *testing.T) {
	dir := t.TempDir()
	m, _, _ := newTestManager(t, dir)
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := m.Start(); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	m.Stop()
	// Stoppable timer: a leaked time.After would fire sendTime→time.Now
	// during a LATER test's time.Local restore and trip -race.
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	select {
	case <-m.done:
	case <-timeout.C:
		t.Fatal("tick goroutine did not exit")
	}
	// Stop is idempotent.
	m.Stop()
	select {
	case <-m.done:
	default:
		t.Fatal("done not closed after second Stop")
	}
}

func TestNewManagerEmptyDirInert(t *testing.T) {
	m, _, _ := newTestManager(t, "")
	if _, err := m.Create("* * * * *", "p", false, false); err == nil {
		t.Fatal("Create on inert manager succeeded, want error")
	}
	if err := m.Start(); err != nil {
		t.Errorf("inert Start returned error: %v", err)
	}
	if count := m.CountAll(); count != 0 {
		t.Errorf("inert CountAll = %d, want 0", count)
	}
	if err := m.Delete("nosuch0"); !errors.Is(err, ErrTaskUnknown) || err.Error() != `cron: unknown task id "nosuch0"` {
		t.Errorf("inert Delete = %v, want the unknown-id sentinel", err)
	}
	m.Stop()
}

func TestSessionOnlyManager(t *testing.T) {
	dir := t.TempDir()
	pinLocalCST(t)
	t0 := time.Date(2026, 11, 11, 10, 0, 0, 0, time.Local)
	// The owned missed one-shot pins that sessionOnly never gains file
	// behavior: no missed notification (the owner-online scan is off), no
	// fire (the file loop is off) — even though the sink session owns it.
	for _, seed := range []Task{
		{ID: "file0009", Cron: "* * * * *", Prompt: "file task", CreatedAt: t0.Add(-time.Hour).UnixMilli()},
		{ID: "ownf0001", Cron: "0 6 * * *", Prompt: "owned missed", CreatedAt: t0.Add(-7 * time.Hour).UnixMilli(), OwnerSessionID: "owner-a"},
	} {
		if err := storeFor(dir).Add(seed); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	m := NewManager(dir)
	sink := &fakeSink{session: "owner-a"}
	clock := newFakeClock(t0)
	m.SetSink(sink)
	m.SetNow(clock.Now)
	m.SetSessionOnly()
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(m.Stop)

	// durable create rejected with the CC teammate-reject semantics.
	_, err := m.Create("* * * * *", "p", false, true)
	if err == nil || err.Error() != "durable crons are not supported in sub-agent sessions (sub-agents do not persist across sessions)" {
		t.Fatalf("durable create error = %v, want sub-agent reject", err)
	}
	if _, err := m.Create("* * * * *", "sub session task", false, false); err != nil {
		t.Fatalf("session create: %v", err)
	}
	// The file surface does not exist for sub-agents: List shows only the
	// session task, and a file id is simply unknown.
	tasks := m.List()
	if len(tasks) != 1 || tasks[0].Prompt != "sub session task" {
		t.Fatalf("sessionOnly List = %+v, want only the session task", tasks)
	}
	if err := m.Delete("file0009"); !errors.Is(err, ErrTaskUnknown) {
		t.Fatalf("sessionOnly Delete(file id) = %v, want ErrTaskUnknown", err)
	}
	// Session task fires through check(); the file task is NEVER picked up.
	clock.Add(61 * time.Second)
	m.check()
	items := sink.recorded()
	if len(items) != 1 || items[0].Value != "sub session task" {
		vals := []string{}
		for _, it := range items {
			vals = append(vals, it.Value)
		}
		t.Fatalf("sessionOnly check items = %v, want only the session task", vals)
	}
	if tasks := storeFor(dir).Read(); len(tasks) != 2 {
		ids := []string{}
		for _, task := range tasks {
			ids = append(ids, task.ID)
		}
		t.Errorf("file surface touched by sessionOnly manager: %v", ids)
	}
}

func TestListStampsSessionTasks(t *testing.T) {
	dir := t.TempDir()
	m, _, _ := newTestManager(t, dir)
	if err := storeFor(dir).Add(Task{ID: "durb0001", Cron: "0 9 * * *", Prompt: "file", CreatedAt: 1000, Recurring: true, OwnerSessionID: "owner-a"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := m.Create("* * * * *", "mem", false, false); err != nil {
		t.Fatalf("Create: %v", err)
	}
	tasks := m.List()
	if len(tasks) != 2 {
		t.Fatalf("List = %d tasks, want 2", len(tasks))
	}
	byID := map[string]Task{}
	for _, task := range tasks {
		byID[task.ID] = task
	}
	file := byID["durb0001"]
	if !file.Durable || !file.Recurring {
		t.Errorf("file task = %+v, want durable+recurring", file)
	}
	var session Task
	for _, task := range tasks {
		if task.ID != "durb0001" {
			session = task
		}
	}
	if session.Durable {
		t.Errorf("session task = %+v, want Durable=false", session)
	}
	if session.Recurring {
		t.Errorf("session task = %+v, want one-shot (recurring=false passed)", session)
	}
}

func TestDeleteUnknownID(t *testing.T) {
	m, _, _ := newTestManager(t, t.TempDir())
	if err := m.Delete("nosuch0"); err == nil {
		t.Fatal("Delete unknown id succeeded, want error")
	}
	id, err := m.Create("* * * * *", "p", false, false)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.Delete(id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if tasks := m.List(); len(tasks) != 0 {
		t.Errorf("List after delete = %+v, want empty", tasks)
	}
	// Durable delete flows to the file.
	dir := t.TempDir()
	m2, _, _ := newTestManager(t, dir)
	did, err := m2.Create("0 9 * * *", "p", false, true)
	if err != nil {
		t.Fatalf("Create durable: %v", err)
	}
	if err := m2.Delete(did); err != nil {
		t.Fatalf("Delete durable: %v", err)
	}
	if m2.store.HasTasks() {
		t.Error("durable delete left the task in the file")
	}
}

func TestConcurrentCreateTwoManagersSameDir(t *testing.T) {
	dir := t.TempDir()
	a, _, _ := newTestManager(t, dir)
	b, _, _ := newTestManager(t, dir)
	// Both creates genuinely in flight at the same instant (barrier start): a
	// shared-store Read→Write interleave would drop one of each pair.
	const rounds = 5
	var idsMu sync.Mutex
	var ids []string
	for range rounds {
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		for _, m := range []*Manager{a, b} {
			go func(m *Manager) {
				defer wg.Done()
				<-start
				id, err := m.Create("0 9 * * *", "from both", true, true)
				if err != nil {
					t.Errorf("concurrent Create: %v", err)
					return
				}
				idsMu.Lock()
				ids = append(ids, id)
				idsMu.Unlock()
			}(m)
		}
		close(start)
		wg.Wait()
	}
	if len(ids) != 2*rounds {
		t.Fatalf("%d creates succeeded, want %d", len(ids), 2*rounds)
	}
	distinct := map[string]bool{}
	for _, id := range ids {
		distinct[id] = true
	}
	if len(distinct) != 2*rounds {
		t.Errorf("only %d distinct ids from %d creates", len(distinct), 2*rounds)
	}
	tasks := storeFor(dir).Read()
	if len(tasks) != 2*rounds {
		t.Fatalf("file holds %d tasks, want %d (a create was lost)", len(tasks), 2*rounds)
	}
	inFile := map[string]bool{}
	for _, task := range tasks {
		inFile[task.ID] = true
	}
	for _, id := range ids {
		if !inFile[id] {
			t.Errorf("task %s missing from the shared file", id)
		}
	}
	if got := len(a.List()); got != 2*rounds {
		t.Errorf("a.List = %d, want %d (shared store)", got, 2*rounds)
	}
}

// TestLiveManagersCounterTracksStartStop pins the package-level live-manager
// counter: +1 while a tick loop runs, back to baseline once Stop returns
// (run() decrements before closing done). Engine tests use the same counter
// to pin RunAgent sub-manager teardown.
func TestLiveManagersCounterTracksStartStop(t *testing.T) {
	dir := t.TempDir()
	pinLocalCST(t)
	m := NewManager(dir)
	baseline := LiveManagers()
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second) // REAL-TIME: goroutine start latency
	atPlusOne := false
	for time.Now().Before(deadline) { // REAL-TIME: poll loop
		if LiveManagers() == baseline+1 {
			atPlusOne = true
			break
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME: poll loop
	}
	if !atPlusOne {
		t.Fatalf("LiveManagers never reached baseline+1 (%d), got %d", baseline+1, LiveManagers())
	}
	m.Stop()
	if got := LiveManagers(); got != baseline {
		t.Errorf("LiveManagers after Stop = %d, want baseline %d (tick loop leaked)", got, baseline)
	}
}

func TestEnabledEnvGate(t *testing.T) {
	cases := []struct {
		value string
		want  bool
	}{
		{"", true},
		{"0", true},
		{"false", true},
		{"1", false},
		{"TRUE", false},
		{" yes ", false},
		{"On", false},
		{"off", true},
		{"junk", true},
	}
	for _, tc := range cases {
		t.Setenv("GBOT_DISABLE_CRON", tc.value)
		if got := Enabled(); got != tc.want {
			t.Errorf("Enabled() with GBOT_DISABLE_CRON=%q = %v, want %v", tc.value, got, tc.want)
		}
	}
}

func TestMissedAskedDedupSameIDTwice(t *testing.T) {
	dir := t.TempDir()
	pinLocalCST(t)
	t0 := time.Date(2026, 11, 11, 10, 0, 0, 0, time.Local)
	s := storeFor(dir)
	for range 2 {
		if err := s.Add(Task{ID: "dup00001", Cron: "0 6 * * *", Prompt: "dup missed", CreatedAt: t0.Add(-7 * time.Hour).UnixMilli(), OwnerSessionID: "owner-a"}); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	m := NewManager(dir)
	sink := &fakeSink{session: "owner-a"}
	clock := newFakeClock(t0)
	m.SetSink(sink)
	m.SetNow(clock.Now)
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(m.Stop)
	m.check()
	items := sink.recorded()
	if len(items) != 1 {
		t.Fatalf("check enqueued %d items, want 1 (duplicate id deduped)", len(items))
	}
	if got := strings.Count(items[0].Value, "dup missed"); got != 1 {
		t.Errorf("notification carries the prompt %d times, want 1", got)
	}
}

func TestFiredItemCarriesTimestamp(t *testing.T) {
	m, sink, clock := newTestManager(t, t.TempDir())
	if _, err := m.Create("* * * * *", "stamped", false, false); err != nil {
		t.Fatalf("Create: %v", err)
	}
	fireAt := clock.Add(61 * time.Second)
	m.check()
	items := sink.recorded()
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	if items[0].Timestamp.UnixMilli() != fireAt.UnixMilli() {
		t.Errorf("item Timestamp = %v, want the fake now %v", items[0].Timestamp, fireAt)
	}
}

func TestCheckClearsScheduleWhenNoTasks(t *testing.T) {
	dir := t.TempDir()
	m, _, clock := newTestManager(t, dir)
	// A file task seeds a nextFireAt entry, then an external process removes
	// it; the next check must clear the whole schedule.
	if err := storeFor(dir).Write([]Task{{ID: "gonr0001", Cron: "0 9 * * *", Prompt: "p", CreatedAt: clock.Now().UnixMilli() - 3600*1000, OwnerSessionID: "owner-a"}}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	m.check()
	m.mu.Lock()
	_, seeded := m.nextFireAt["gonr0001"]
	m.mu.Unlock()
	if !seeded {
		t.Fatal("setup: nextFireAt not seeded")
	}
	if err := storeFor(dir).Write(nil); err != nil {
		t.Fatalf("external remove-all: %v", err)
	}
	m.check()
	m.mu.Lock()
	remaining := len(m.nextFireAt)
	m.mu.Unlock()
	if remaining != 0 {
		t.Errorf("nextFireAt kept %d entries with no live tasks, want 0", remaining)
	}
}

func TestListInertManager(t *testing.T) {
	m, _, _ := newTestManager(t, "")
	if got := m.List(); len(got) != 0 {
		t.Errorf("inert List = %+v, want empty", got)
	}
}

func TestMissedNotificationExactSingular(t *testing.T) {
	pinLocalCST(t)
	created := time.Date(2026, 11, 4, 9, 0, 0, 0, time.Local)
	got := BuildMissedTaskNotification([]Task{
		{ID: "aabb0001", Cron: "0 9 * * 3", Prompt: "single task", CreatedAt: created.UnixMilli()},
	})
	want := "The following one-shot scheduled task was missed while its session was not running. " +
		"It has already been removed from the project's scheduled_tasks.json in the gbot projectspace.\n\n" +
		"Do NOT execute this prompt yet. First ask the user in your reply whether to run it now. " +
		"Only execute if the user confirms.\n\n" +
		"[Every Wednesday at 09:00, created 2026-11-04 09:00]\n" +
		"```\nsingle task\n```"
	if got != want {
		t.Errorf("singular notification =\n%q\nwant\n%q", got, want)
	}
}

// TestOneShotAnchorsWithoutRecurringJitter pins the one-shot first-sight
// branch: the fire time is the exact cron boundary (no forward recurring
// jitter), so a clock advanced exactly to the boundary fires. Under a
// recurring-anchored mutant the next would sit ~3.75 min later for this id.
func TestOneShotAnchorsWithoutRecurringJitter(t *testing.T) {
	dir := t.TempDir()
	m, sink, clock := newTestManager(t, dir)
	t0 := clock.Now()
	// Known id: frac(a0000001) ≈ 0.625 → recurring jitter on an hourly cron
	// would be 0.625*0.1*3600000 = 225000 ms past the boundary.
	if err := m.store.Add(Task{ID: "a0000001", Cron: "7 * * * *", Prompt: "sharp fire", CreatedAt: t0.UnixMilli(), OwnerSessionID: "owner-a"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// First check at t0: the owner transition runs with the task not yet
	// overdue (next 10:07 > 10:00), so it anchors without surfacing as
	// missed — the overdue-jump check below is then a pure process-loop
	// decision.
	m.check()
	if items := sink.recorded(); len(items) != 0 {
		t.Fatalf("t0 check fired %d items, want 0 (next is 10:07)", len(items))
	}
	fireAt := time.Date(t0.Year(), t0.Month(), t0.Day(), t0.Hour()+1, 7, 0, 0, time.Local)
	clock.Set(fireAt)
	m.check()
	items := sink.recorded()
	if len(items) != 1 || items[0].Value != "sharp fire" {
		t.Fatalf("one-shot did not fire exactly at the boundary: %d items", len(items))
	}
}

func TestStartAfterStopStaysStopped(t *testing.T) {
	dir := t.TempDir()
	m, _, _ := newTestManager(t, dir)
	m.Stop()
	if err := m.Start(); err != nil {
		t.Fatalf("Start after Stop: %v", err)
	}
	if m.Running() {
		t.Error("manager restarted after Stop — stopped must be terminal (closed stopCh would end any new run instantly)")
	}
	m.Stop() // must not panic on the closed channel
}

// TestForeignOwnedTaskNotFired is the load-time filter core: a file task
// owned by another session is invisible to this manager's fire path — only
// the session task fires, the file task stays untouched.
func TestForeignOwnedTaskNotFired(t *testing.T) {
	dir := t.TempDir()
	m, sink, clock := newTestManager(t, dir) // sink session "owner-a"
	t0 := clock.Now()
	if err := storeFor(dir).Add(Task{ID: "frgn0001", Cron: "* * * * *", Prompt: "foreign task", CreatedAt: t0.Add(-time.Hour).UnixMilli(), OwnerSessionID: "owner-b"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := m.Create("* * * * *", "session task", false, false); err != nil {
		t.Fatalf("Create: %v", err)
	}
	clock.Add(61 * time.Second)
	m.check()
	items := sink.recorded()
	if len(items) != 1 || items[0].Value != "session task" {
		vals := []string{}
		for _, it := range items {
			vals = append(vals, it.Value)
		}
		t.Fatalf("check items = %v, want only the session task", vals)
	}
	tasks := storeFor(dir).Read()
	if len(tasks) != 1 || tasks[0].ID != "frgn0001" {
		t.Fatalf("foreign task mutated by a non-owner manager: %+v", tasks)
	}
}

// TestUnownedTaskDormantInvisibleSwept pins the unowned-task semantics: a
// durable task with an empty owner stamp is an orphan — its owner session ""
// does not exist, so it is invisible to every engine, never fires, and the
// owner-online sweep deletes it.
func TestUnownedTaskDormantInvisibleSwept(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir)
	sink := &fakeSink{session: "owner-a"}
	clock := newFakeClock(time.Date(2026, 11, 11, 10, 0, 0, 0, time.Local))
	m.SetSink(sink)
	m.SetNow(clock.Now)
	m.SetSessionExists(func(sessionID string) (bool, error) {
		return sessionID != "", nil
	})
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(m.Stop)
	t0 := clock.Now()
	if err := storeFor(dir).Add(Task{ID: "unown001", Cron: "* * * * *", Prompt: "unowned task", CreatedAt: t0.Add(-time.Hour).UnixMilli()}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if got := m.List(); len(got) != 0 {
		t.Fatalf("List = %+v, want 0 (unowned tasks are invisible to everyone)", got)
	}
	clock.Add(61 * time.Second)
	m.check()
	if items := sink.recorded(); len(items) != 0 {
		t.Fatalf("unowned task fired %d item(s), want 0 (unowned tasks never fire)", len(items))
	}
	if tasks := storeFor(dir).Read(); len(tasks) != 0 {
		t.Fatalf("file after sweep = %+v, want empty (unowned task is an orphan)", tasks)
	}
}

// TestCreateDurableWithoutOwnerSessionFails pins the fail-loudly wiring guard:
// a durable create with no owner session is a wiring bug, not a degraded mode.
func TestCreateDurableWithoutOwnerSessionFails(t *testing.T) {
	m := NewManager(t.TempDir())
	t.Cleanup(m.Stop)
	_, err := m.Create("0 9 * * *", "p", false, true)
	if err == nil || !strings.Contains(err.Error(), "needs an owner session") {
		t.Fatalf("sinkless durable create = %v, want the owner-session error", err)
	}
	if m.store.HasTasks() {
		t.Fatal("failed durable create left a file residue")
	}
	if _, err := m.Create("* * * * *", "session", false, false); err != nil {
		t.Fatalf("session create without a sink: %v", err)
	}
}

// TestCreateStampsOwnerFromSink pins the create-time stamp: durable tasks
// carry the live engine session; session tasks never do.
func TestCreateStampsOwnerFromSink(t *testing.T) {
	dir := t.TempDir()
	m, _, _ := newTestManager(t, dir)
	if _, err := m.Create("0 9 * * *", "durable", false, true); err != nil {
		t.Fatalf("durable create: %v", err)
	}
	tasks := m.store.Read()
	if len(tasks) != 1 || tasks[0].OwnerSessionID != "owner-a" {
		t.Fatalf("stamped task = %+v, want owner %q", tasks, "owner-a")
	}
	if _, err := m.Create("* * * * *", "session", false, false); err != nil {
		t.Fatalf("session create: %v", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.session) != 1 || m.session[0].OwnerSessionID != "" {
		t.Fatalf("session task = %+v, want no owner stamp", m.session)
	}
}

// TestListFiltersByOwner pins the visibility matrix: own + session only —
// foreign and unowned never.
func TestListFiltersByOwner(t *testing.T) {
	dir := t.TempDir()
	m, _, _ := newTestManager(t, dir) // owner-a
	for _, seed := range []Task{
		{ID: "owna0001", Cron: "0 9 * * *", Prompt: "own", CreatedAt: 1000, OwnerSessionID: "owner-a"},
		{ID: "ownb0001", Cron: "0 9 * * *", Prompt: "foreign", CreatedAt: 1000, OwnerSessionID: "owner-b"},
		{ID: "unown002", Cron: "0 9 * * *", Prompt: "unowned", CreatedAt: 1000},
	} {
		if err := storeFor(dir).Add(seed); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if _, err := m.Create("* * * * *", "sess", false, false); err != nil {
		t.Fatalf("Create: %v", err)
	}
	ids := func(tasks []Task) []string {
		out := []string{}
		for _, t := range tasks {
			out = append(out, t.ID)
		}
		return out
	}
	got := ids(m.List())
	if len(got) != 2 || got[0] != "owna0001" {
		t.Fatalf("List = %v, want [owna0001 <session>] (foreign and unowned invisible)", got)
	}
}

// TestDeleteNotOwnerSentinel pins the delete authorization matrix and the
// exact sentinel texts the tool layer maps onto user-facing messages.
func TestDeleteNotOwnerSentinel(t *testing.T) {
	dir := t.TempDir()
	m, _, _ := newTestManager(t, dir) // owner-a, non-main
	if err := storeFor(dir).Add(Task{ID: "frgn0001", Cron: "0 9 * * *", Prompt: "p", CreatedAt: 1000, OwnerSessionID: "owner-b"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	err := m.Delete("frgn0001")
	if !errors.Is(err, ErrTaskNotOwner) || err.Error() != `cron: task owned by another session "frgn0001"` {
		t.Fatalf("foreign delete = %v, want ErrTaskNotOwner with exact text", err)
	}
	err = m.Delete("nosuch0")
	if !errors.Is(err, ErrTaskUnknown) || err.Error() != `cron: unknown task id "nosuch0"` {
		t.Fatalf("unknown delete = %v, want ErrTaskUnknown with exact text", err)
	}

	// Sub-agents have no file surface at all.
	m2 := NewManager(dir)
	m2.SetSink(&fakeSink{session: "owner-a"})
	m2.SetSessionOnly()
	if err := m2.Delete("frgn0001"); !errors.Is(err, ErrTaskUnknown) {
		t.Fatalf("sessionOnly file delete = %v, want ErrTaskUnknown", err)
	}

	// Boot window: sink session unassigned reads as "unknown" — the task may
	// simply be ours before the stamp lands, and "owned by another session"
	// would mislead.
	dir2 := t.TempDir()
	m3, sink3, _ := newTestManager(t, dir2)
	if err := storeFor(dir2).Add(Task{ID: "frgn0002", Cron: "0 9 * * *", Prompt: "p", CreatedAt: 1000, OwnerSessionID: "owner-b"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	sink3.setSession("")
	if err := m3.Delete("frgn0002"); !errors.Is(err, ErrTaskUnknown) {
		t.Fatalf("boot-window delete = %v, want ErrTaskUnknown", err)
	}
}

// TestOwnerTransitionRunsMissedCatchUp pins the owner-change event: each
// session switch re-runs the missed scan for the incoming owner, deduped per
// task id, with no notification for tasks already asked.
func TestOwnerTransitionRunsMissedCatchUp(t *testing.T) {
	dir := t.TempDir()
	m, sink, clock := newTestManager(t, dir) // sink session "owner-a"
	t0 := clock.Now()
	for _, seed := range []Task{
		{ID: "mssa0001", Cron: "0 6 * * *", Prompt: "missed a", CreatedAt: t0.Add(-7 * time.Hour).UnixMilli(), OwnerSessionID: "owner-a"},
		{ID: "mssb0001", Cron: "0 6 * * *", Prompt: "missed b", CreatedAt: t0.Add(-7 * time.Hour).UnixMilli(), OwnerSessionID: "owner-b"},
	} {
		if err := storeFor(dir).Add(seed); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	m.check() // transition to owner-a
	items := sink.recorded()
	if len(items) != 1 || !strings.Contains(items[0].Value, "missed a") {
		t.Fatalf("first transition items = %v, want only a's missed notification", items)
	}
	if !strings.Contains(items[0].Value, "missed while its session was not running") {
		t.Errorf("notification wording = %q, want the session-scoped miss header", items[0].Value)
	}
	remaining := map[string]bool{}
	for _, task := range storeFor(dir).Read() {
		remaining[task.ID] = true
	}
	if remaining["mssa0001"] || !remaining["mssb0001"] {
		t.Fatalf("file after first transition = %v, want a removed and b kept", remaining)
	}

	sink.setSession("owner-b")
	m.check() // transition to owner-b
	items = sink.recorded()
	if len(items) != 2 || !strings.Contains(items[1].Value, "missed b") {
		t.Fatalf("second transition items = %v, want b's notification second", items)
	}
	if storeFor(dir).HasTasks() {
		t.Fatal("b's missed task still in the file after its notification")
	}

	sink.setSession("owner-a")
	m.check()
	if items := sink.recorded(); len(items) != 2 {
		t.Fatalf("return to owner-a produced %d items, want no repeat notification", len(items))
	}
}

// TestOwnerSwitchStopsFiringOldOwnerTasks pins the dormant-while-foreign
// semantics: tasks of the previous owner neither fire nor leak schedule
// entries; on the owner's return the lastFiredAt anchor fires exactly once.
func TestOwnerSwitchStopsFiringOldOwnerTasks(t *testing.T) {
	dir := t.TempDir()
	m, sink, clock := newTestManager(t, dir)
	t0 := clock.Now()
	id, err := m.Create("* * * * *", "switcher", true, true)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	firstNext, ok := JitteredNextCronRunMs("* * * * *", t0.UnixMilli(), id)
	if !ok {
		t.Fatal("JitteredNextCronRunMs failed")
	}
	clock.Set(time.UnixMilli(firstNext).Add(time.Second))
	m.check()
	if items := sink.recorded(); len(items) != 1 {
		t.Fatalf("owner-a fire items = %d, want 1", len(items))
	}

	sink.setSession("owner-b")
	clock.Add(2 * time.Minute)
	m.check()
	if items := sink.recorded(); len(items) != 1 {
		t.Fatalf("foreign-owner window fired %d extra items, want 0", len(items)-1)
	}

	sink.setSession("owner-a")
	m.check()
	if items := sink.recorded(); len(items) != 2 {
		t.Fatalf("owner return fired %d total items, want 2 (exactly one catch-up fire)", len(items))
	}
	m.check()
	if items := sink.recorded(); len(items) != 2 {
		t.Fatalf("immediate re-check fired again: %d items", len(items))
	}
}

// TestBootWindowNoSessionDoesNotProcess pins the boot window between
// WireEngine and the engine session assignment: no fire, no notification, no
// MarkFired, no visibility (owned and unowned tasks both need a live owner;
// an unowned task's owner "" never comes online) — the file surface is fully
// parked until the owner resolves.
func TestBootWindowNoSessionDoesNotProcess(t *testing.T) {
	dir := t.TempDir()
	m, sink, clock := newTestManager(t, dir)
	sink.setSession("")
	t0 := clock.Now()
	for _, seed := range []Task{
		{ID: "boot0001", Cron: "* * * * *", Prompt: "boot gated", CreatedAt: t0.Add(-time.Hour).UnixMilli(), Recurring: true, OwnerSessionID: "owner-a"},
		{ID: "unown003", Cron: "* * * * *", Prompt: "unowned", CreatedAt: t0.Add(-time.Hour).UnixMilli()},
	} {
		if err := storeFor(dir).Add(seed); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	clock.Add(61 * time.Second)
	m.check()
	if items := sink.recorded(); len(items) != 0 {
		t.Fatalf("boot-window check fired %d items, want 0", len(items))
	}
	if visible := len(m.List()); visible != 0 {
		t.Fatalf("boot-window List = %d tasks, want 0", visible)
	}
	tasks := storeFor(dir).Read()
	if len(tasks) != 2 || tasks[0].LastFiredAt != 0 || tasks[1].LastFiredAt != 0 {
		t.Fatalf("boot-window check touched the file: %+v", tasks)
	}
	sink.setSession("owner-a")
	m.check()
	if items := sink.recorded(); len(items) != 1 || items[0].Value != "boot gated" {
		t.Fatalf("post-assignment check items = %v, want the due fire", items)
	}
	if got := len(m.List()); got != 1 {
		t.Fatalf("post-assignment List = %d, want 1 (the owned task; the unowned one stays invisible)", got)
	}
	tasks = storeFor(dir).Read()
	if len(tasks) != 2 || tasks[0].LastFiredAt == 0 {
		t.Fatalf("post-assignment fire did not stamp lastFiredAt: %+v", tasks)
	}
}

// The owner passing through the unassigned ("") window must not re-arm the
// missed scan: lastOwner tracks non-empty owners only, so a→""→a is not a
// transition — a task that went overdue during the "" window fires as a raw
// prompt through the process loop, never as a second missed notification.
func TestOwnerFlickerThroughEmptyDoesNotRearmMissedScan(t *testing.T) {
	dir := t.TempDir()
	m, sink, clock := newTestManager(t, dir) // sink session "owner-a"
	t0 := clock.Now()
	if err := storeFor(dir).Add(Task{ID: "flka0001", Cron: "0 6 * * *", Prompt: "first missed", CreatedAt: t0.Add(-7 * time.Hour).UnixMilli(), OwnerSessionID: "owner-a"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	m.check()
	if items := sink.recorded(); len(items) != 1 {
		t.Fatalf("first transition items = %d, want 1", len(items))
	}
	// Session unassigned; a second task goes overdue during the window.
	sink.setSession("")
	if err := storeFor(dir).Add(Task{ID: "flka0002", Cron: "0 6 * * *", Prompt: "second overdue", CreatedAt: t0.Add(-5 * time.Hour).UnixMilli(), OwnerSessionID: "owner-a"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	m.check()
	if items := sink.recorded(); len(items) != 1 {
		t.Fatalf("empty-window check items = %d, want still 1 (no processing)", len(items))
	}
	// Owner returns: no transition fires (lastOwner never left owner-a), so
	// the overdue task fires as the raw prompt.
	sink.setSession("owner-a")
	m.check()
	items := sink.recorded()
	if len(items) != 2 || items[1].Value != "second overdue" {
		t.Fatalf("return items = %v, want the raw prompt second", items)
	}
	if strings.Contains(items[1].Value, "missed while") {
		t.Fatalf("the overdue task surfaced as a missed notification: %q", items[1].Value)
	}
}

// TestCountAllSeesExternalEdits pins the MAX_JOBS gate's file-level refresh:
// an external process rewriting the tasks file (bypassing the shared Store)
// must be counted on the next CountAll, not served from the stale cache.
func TestCountAllSeesExternalEdits(t *testing.T) {
	dir := t.TempDir()
	// No Start: the ticker's own Refresh must not mask the gate's.
	m := NewManager(dir)
	m.SetSink(&fakeSink{session: "owner-a"})
	t.Cleanup(m.Stop)
	if err := m.store.Add(Task{ID: "cnta0001", Cron: "0 9 * * *", Prompt: "p", CreatedAt: 1000, Recurring: true}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if got := m.CountAll(); got != 1 {
		t.Fatalf("CountAll = %d, want 1", got)
	}
	body := `{"tasks":[` +
		`{"id":"extn0001","cron":"0 9 * * *","prompt":"p","createdAt":1000,"recurring":true},` +
		`{"id":"extn0002","cron":"0 9 * * *","prompt":"p","createdAt":1000,"recurring":true},` +
		`{"id":"extn0003","cron":"0 9 * * *","prompt":"p","createdAt":1000,"recurring":true}]}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, tasksFileName), []byte(body), 0o644); err != nil {
		t.Fatalf("external write: %v", err)
	}
	if got := m.CountAll(); got != 3 {
		t.Fatalf("CountAll after external write = %d, want 3 (reloaded, not the stale cache)", got)
	}
}

// TestSessionOnlyListExcludesFileTasks pins the sub-agent list surface: file
// tasks are invisible to a sessionOnly manager (CC teammate agentId parity)
// — including tasks the sink session itself owns.
func TestSessionOnlyListExcludesFileTasks(t *testing.T) {
	dir := t.TempDir()
	for _, seed := range []Task{
		{ID: "sfil0001", Cron: "* * * * *", Prompt: "file", CreatedAt: 1000, Recurring: true},
		{ID: "ownf0002", Cron: "* * * * *", Prompt: "own", CreatedAt: 1000, Recurring: true, OwnerSessionID: "owner-a"},
	} {
		if err := storeFor(dir).Add(seed); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	m := NewManager(dir)
	m.SetSink(&fakeSink{session: "owner-a"})
	m.SetSessionOnly()
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(m.Stop)
	if _, err := m.Create("* * * * *", "sub task", false, false); err != nil {
		t.Fatalf("Create: %v", err)
	}
	tasks := m.List()
	if len(tasks) != 1 || tasks[0].Prompt != "sub task" || tasks[0].Durable {
		t.Fatalf("sessionOnly List = %+v, want only the session task", tasks)
	}
}

// TestOrphanSweepDeletesDeadOwnerTasks: when the owner comes online the
// manager sweeps durable tasks whose owner session does not exist in the
// projectspace — dead-owner and unowned tasks go, live-owner tasks stay.
// The UNOWNED task is seeded first on purpose: it must ride the same
// exists-oracle round (session "" answers false) and be deleted with the
// dead-owner one.
func TestOrphanSweepDeletesDeadOwnerTasks(t *testing.T) {
	dir := t.TempDir()
	pinLocalCST(t)
	t0 := time.Date(2026, 11, 11, 10, 0, 0, 0, time.Local)
	s := storeFor(dir)
	for _, seed := range []Task{
		{ID: "orph0003", Cron: "0 6 * * *", Prompt: "unowned goes", CreatedAt: t0.UnixMilli()},
		{ID: "orph0001", Cron: "0 6 * * *", Prompt: "dead owner one-shot", CreatedAt: t0.UnixMilli(), OwnerSessionID: "gone-sess"},
		{ID: "orph0002", Cron: "0 6 * * *", Prompt: "live owner one-shot", CreatedAt: t0.UnixMilli(), OwnerSessionID: "live-sess"},
	} {
		if err := s.Add(seed); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	m := NewManager(dir)
	sink := &fakeSink{session: "live-sess"}
	clock := newFakeClock(t0)
	m.SetSink(sink)
	m.SetNow(clock.Now)
	m.SetSessionExists(func(sessionID string) (bool, error) {
		switch sessionID {
		case "gone-sess":
			return false, nil
		case "live-sess":
			return true, nil
		}
		return false, nil
	})
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(m.Stop)

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	defer slog.SetDefault(prevLogger)

	m.check()
	remaining := map[string]bool{}
	for _, task := range s.Read() {
		remaining[task.ID] = true
	}
	if remaining["orph0001"] {
		t.Error("dead-owner task survived the sweep")
	}
	if !remaining["orph0002"] {
		t.Error("live-owner task was deleted (must stay)")
	}
	if remaining["orph0003"] {
		t.Error("unowned task survived the sweep (owner session \"\" does not exist)")
	}
	if items := sink.recorded(); len(items) != 0 {
		t.Errorf("sweep enqueued %d items, want 0 (nothing missed)", len(items))
	}
	// Successful sweeps stay silent: the failure Warns are only for the
	// degraded paths (kills the inverted error guard).
	if log := logBuf.String(); strings.Contains(log, "remove orphaned tasks") || strings.Contains(log, "orphan sweep skipped") {
		t.Errorf("successful sweep must not warn, log: %s", log)
	}
}

// TestOrphanSweepRemoveFailureWarns pins the sweep's degraded removal path:
// when Store.Remove fails (write path broken), the sweep logs instead of
// panicking or silently pretending the delete landed — the task stays in the
// file for the next owner-online round to retry.
func TestOrphanSweepRemoveFailureWarns(t *testing.T) {
	pinLocalCST(t)
	t0 := time.Date(2026, 11, 11, 10, 0, 0, 0, time.Local)
	// Deterministically broken write path for every Remove: dir sits under a
	// regular file, so MkdirAll in writeLocked fails ENOTDIR while the seeded
	// cache survives refresh (stat of the missing file never changes).
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	storeDir := filepath.Join(blocker, "sub")
	task := Task{ID: "orph0041", Cron: "0 6 * * *", Prompt: "dead owner", CreatedAt: t0.UnixMilli(), OwnerSessionID: "gone-sess"}
	m := NewManager(t.TempDir())
	m.store = &Store{dir: storeDir, cached: []Task{task}, loaded: true, stat: statFile(filepath.Join(storeDir, tasksFileName))}
	sink := &fakeSink{session: "live-sess"}
	clock := newFakeClock(t0)
	m.SetSink(sink)
	m.SetNow(clock.Now)
	m.SetSessionExists(func(sessionID string) (bool, error) {
		return sessionID != "gone-sess", nil
	})
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(m.Stop)

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	defer slog.SetDefault(prevLogger)

	m.check()
	if !strings.Contains(logBuf.String(), "remove orphaned tasks") {
		t.Errorf("failed sweep removal must be logged via slog, log: %s", logBuf.String())
	}
	if got := m.store.Read(); len(got) != 1 || got[0].ID != "orph0041" {
		t.Errorf("failed removal must leave the task for retry, file = %+v", got)
	}
}

// TestOrphanSweepSkipsOnOracleError pins the "prefer under-deletion" rule: a
// failing liveness oracle aborts the whole sweep round and logs, never deletes.
func TestOrphanSweepSkipsOnOracleError(t *testing.T) {
	dir := t.TempDir()
	pinLocalCST(t)
	t0 := time.Date(2026, 11, 11, 10, 0, 0, 0, time.Local)
	s := storeFor(dir)
	for _, seed := range []Task{
		{ID: "orph0011", Cron: "0 6 * * *", Prompt: "dead one", CreatedAt: t0.UnixMilli(), OwnerSessionID: "gone-sess"},
		{ID: "orph0012", Cron: "0 6 * * *", Prompt: "dead two", CreatedAt: t0.UnixMilli(), OwnerSessionID: "gone-sess"},
	} {
		if err := s.Add(seed); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	m := NewManager(dir)
	sink := &fakeSink{session: "live-sess"}
	clock := newFakeClock(t0)
	m.SetSink(sink)
	m.SetNow(clock.Now)
	m.SetSessionExists(func(sessionID string) (bool, error) {
		return false, errors.New("db down")
	})
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(m.Stop)

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	defer slog.SetDefault(prevLogger)

	m.check()
	for _, task := range s.Read() {
		if task.ID != "orph0011" && task.ID != "orph0012" {
			t.Errorf("unexpected task %q survived", task.ID)
		}
	}
	if len(s.Read()) != 2 {
		t.Errorf("oracle failure must delete nothing, file has %d tasks, want 2", len(s.Read()))
	}
	if !strings.Contains(logBuf.String(), "session exists") {
		t.Errorf("oracle failure must log via slog, log: %s", logBuf.String())
	}
}

// TestOrphanSweepNilOracleSkipped: without an injected oracle (degraded boot,
// ShortStore nil) the sweep is skipped entirely — dead-owner tasks survive.
func TestOrphanSweepNilOracleSkipped(t *testing.T) {
	dir := t.TempDir()
	pinLocalCST(t)
	t0 := time.Date(2026, 11, 11, 10, 0, 0, 0, time.Local)
	s := storeFor(dir)
	if err := s.Add(Task{ID: "orph0021", Cron: "0 6 * * *", Prompt: "dead owner", CreatedAt: t0.UnixMilli(), OwnerSessionID: "gone-sess"}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	m := NewManager(dir)
	sink := &fakeSink{session: "live-sess"}
	clock := newFakeClock(t0)
	m.SetSink(sink)
	m.SetNow(clock.Now)
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(m.Stop)

	m.check()
	if len(s.Read()) != 1 || s.Read()[0].ID != "orph0021" {
		t.Errorf("nil oracle must skip the sweep, file = %+v", s.Read())
	}
}

// TestOrphanSweepRecurringAndOneShot: both durable shapes of a dead owner are
// swept — recurring tasks must not outlive their session either.
func TestOrphanSweepRecurringAndOneShot(t *testing.T) {
	dir := t.TempDir()
	pinLocalCST(t)
	t0 := time.Date(2026, 11, 11, 10, 0, 0, 0, time.Local)
	s := storeFor(dir)
	for _, seed := range []Task{
		{ID: "orph0031", Cron: "0 6 * * *", Prompt: "dead recurring", CreatedAt: t0.UnixMilli(), Recurring: true, OwnerSessionID: "gone-sess"},
		{ID: "orph0032", Cron: "0 6 * * *", Prompt: "dead one-shot", CreatedAt: t0.UnixMilli(), OwnerSessionID: "gone-sess"},
	} {
		if err := s.Add(seed); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	m := NewManager(dir)
	sink := &fakeSink{session: "live-sess"}
	clock := newFakeClock(t0)
	m.SetSink(sink)
	m.SetNow(clock.Now)
	m.SetSessionExists(func(sessionID string) (bool, error) {
		return sessionID == "live-sess", nil
	})
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(m.Stop)

	m.check()
	if tasks := s.Read(); len(tasks) != 0 {
		t.Errorf("dead-owner recurring and one-shot must both be swept, file = %+v", tasks)
	}
}
