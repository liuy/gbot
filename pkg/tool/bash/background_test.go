//go:build !windows

package bash

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/liuy/gbot/pkg/testproc"
	"github.com/liuy/gbot/pkg/tool/job"
	"github.com/liuy/gbot/pkg/types"
)

func TestNewBashRegistry(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	if r == nil {
		t.Fatal("NewBashRegistry() returned nil")
	}
	if len(r.List()) != 0 {
		t.Error("new registry should have no tasks")
	}
}

func TestBashRegistry_Spawn(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	job := r.Spawn("echo hello", 1234, NewStreamingOutput(nil))
	if job == nil {
		t.Fatal("Spawn() returned nil")
	}
	if job.ID != "bg-1" {
		t.Errorf("ID = %q, want %q", job.ID, "bg-1")
	}
	if job.Command != "echo hello" {
		t.Errorf("Command = %q, want %q", job.Command, "echo hello")
	}
	if job.PID != 1234 {
		t.Errorf("PID = %d, want 1234", job.PID)
	}
	if job.Status != JobRunning {
		t.Errorf("Status = %q, want %q", job.Status, JobRunning)
	}
	if job.Output == nil {
		t.Error("Output should not be nil")
	}
	if job.done == nil {
		t.Error("done channel should not be nil")
	}
}

func TestBashRegistry_Spawn_IncrementalID(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	task1 := r.Spawn("cmd1", 1, nil)
	task2 := r.Spawn("cmd2", 2, nil)

	if task1.ID == task2.ID {
		t.Errorf("IDs should be unique: %q == %q", task1.ID, task2.ID)
	}
}

func TestBashRegistry_List(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	r.Spawn("cmd1", 1, nil)
	r.Spawn("cmd2", 2, nil)

	tasks := r.List()
	if len(tasks) != 2 {
		t.Errorf("List() = %d tasks, want 2", len(tasks))
	}
}

func TestBashRegistry_Kill(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	// Use PID 0 to avoid killing actual processes in test
	job := r.Spawn("sleep 100", 0, NewStreamingOutput(nil))

	err := r.KillByUser(job.ID)
	if err != nil {
		t.Fatalf("Kill() error: %v", err)
	}

	if job.Status != JobKilled {
		t.Errorf("Status = %q, want %q", job.Status, JobKilled)
	}

	// Verify done channel is closed
	select {
	case <-job.done:
		// Expected
	default:
		t.Error("done channel should be closed after kill")
	}
}

func TestBashRegistry_Kill_NotFound(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	err := r.Kill("nonexistent")
	if err == nil {
		t.Error("Kill() on nonexistent job should return error")
	}
}

func TestBashRegistry_Kill_AlreadyCompleted(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	job := r.Spawn("echo done", 0, nil)
	job.Complete(0, false, nil)

	err := r.KillByUser(job.ID)
	if err == nil {
		t.Error("Kill() on completed job should return error")
	}
}

func TestBashRegistry_Wait(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	job := r.Spawn("echo hello", 0, nil)

	// Signal the goroutine to complete only after Wait is blocking.
	// This ensures Wait() actually waits for the async completion.
	started := make(chan struct{})
	go func() {
		<-started // block until Wait is on the stack
		job.Complete(0, false, nil)
	}()

	close(started) // allow goroutine to proceed

	code, err := r.Wait(job.ID)
	if err != nil {
		t.Fatalf("Wait() error: %v", err)
	}
	if code != 0 {
		t.Errorf("ExitCode = %d, want 0", code)
	}
}

func TestBashRegistry_Wait_NotFound(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	_, err := r.Wait("nonexistent")
	if err == nil {
		t.Error("Wait() on nonexistent job should return error")
	}
}

func TestBashRegistry_Wait_NonZeroExit(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	job := r.Spawn("exit 1", 0, nil)
	job.Complete(1, false, nil)

	code, err := r.Wait(job.ID)
	if err != nil {
		t.Fatalf("Wait() error: %v", err)
	}
	if code != 1 {
		t.Errorf("ExitCode = %d, want 1", code)
	}
	if job.Status != JobFailed {
		t.Errorf("Status = %q, want %q", job.Status, JobFailed)
	}
}

func TestBashRegistry_Get(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	job := r.Spawn("cmd", 1, nil)

	got, ok := r.Get(job.ID)
	if !ok {
		t.Error("Get() should find spawned job")
	}
	if got.ID != job.ID {
		t.Errorf("Get() = %q, want %q", got.ID, job.ID)
	}

	_, ok = r.Get("nonexistent")
	if ok {
		t.Error("Get() should not find nonexistent job")
	}
}

func TestBashRegistry_Remove(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	job := r.Spawn("cmd", 1, nil)
	job.Complete(0, false, nil)

	r.Remove(job.ID)

	_, ok := r.Get(job.ID)
	if ok {
		t.Error("Get() should not find removed job")
	}
}

func TestBackgroundJob_Complete(t *testing.T) {
	t.Parallel()
	job := &BackgroundJob{
		Status: JobRunning,
		done:   make(chan struct{}),
	}

	job.Complete(0, false, nil)

	if job.Status != JobCompleted {
		t.Errorf("Status = %q, want %q", job.Status, JobCompleted)
	}
	if job.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", job.ExitCode)
	}

	select {
	case <-job.done:
	default:
		t.Error("done channel should be closed after Complete()")
	}
}

func TestBackgroundJob_Complete_NonZero(t *testing.T) {
	t.Parallel()
	job := &BackgroundJob{
		Status: JobRunning,
		done:   make(chan struct{}),
	}

	job.Complete(1, false, nil)

	if job.Status != JobFailed {
		t.Errorf("Status = %q, want %q", job.Status, JobFailed)
	}
}

func TestBackgroundJob_SetStallCancel(t *testing.T) {
	t.Parallel()
	job := &BackgroundJob{}

	called := false
	cancel := func() { called = true }
	job.SetStallCancel(cancel)

	if job.cancelStall == nil {
		t.Error("cancelStall should be set")
	}

	// Trigger cancel via Complete
	job.done = make(chan struct{})
	job.Complete(0, false, nil)

	if !called {
		t.Error("stall cancel should be called on Complete()")
	}
}

func TestBashRegistry_Kill_StopsStallWatchdog(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	job := r.Spawn("cmd", 0, nil)

	stallCancelled := false
	job.SetStallCancel(func() { stallCancelled = true })

	err := r.KillByUser(job.ID)
	if err != nil {
		t.Fatalf("Kill() error: %v", err)
	}

	if !stallCancelled {
		t.Error("Kill() should cancel stall watchdog")
	}
}

func TestBashRegistry_ConcurrentAccess(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			job := r.Spawn("cmd", 0, nil)
			job.Complete(0, false, nil)
			r.List()
			r.Get(job.ID)
		})
	}
	wg.Wait()

	tasks := r.List()
	if len(tasks) != 10 {
		t.Errorf("List() = %d tasks, want 10", len(tasks))
	}
}

func TestBashRegistry_Kill_NoStallCancel(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	job := r.Spawn("cmd", 0, nil)
	// Don't set stall cancel — cover the nil cancelStall path

	err := r.KillByUser(job.ID)
	if err != nil {
		t.Fatalf("Kill() error: %v", err)
	}

	if job.Status != JobKilled {
		t.Errorf("Status = %q, want %q", job.Status, JobKilled)
	}
}

func TestBashRegistry_Kill_WithPID(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	// Use os.Getpid() — killing own process tree would be bad,
	// but killProcessTree with our own PID will succeed without killing us
	// since we're the parent. Use PID -1 to avoid actually killing anything.
	job := r.Spawn("cmd", -1, nil)

	err := r.KillByUser(job.ID)
	if err != nil {
		t.Fatalf("Kill() error: %v", err)
	}
}

func TestBackgroundJob_Complete_StopsStallCancel(t *testing.T) {
	t.Parallel()

	called := false
	job := &BackgroundJob{
		Status:      JobRunning,
		done:        make(chan struct{}),
		cancelStall: func() { called = true },
	}

	job.Complete(0, false, nil)

	if !called {
		t.Error("Complete() should call stall cancel")
	}
	if job.cancelStall != nil {
		t.Error("cancelStall should be nil after Complete()")
	}
}

func TestBashRegistry_Spawn_WithOutput(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	output := NewStreamingOutput(nil)
	n, err := output.Write([]byte("hello\n"))
	if err != nil {
		t.Fatalf("Write() error: %v", err)
	}
	if n != 6 {
		t.Errorf("Write() = %d, want 6", n)
	}

	job := r.Spawn("echo hello", 1234, output)

	if job.Output == nil {
		t.Error("Output should not be nil")
	}
	lines := job.Output.Lines()
	if len(lines) != 1 || lines[0] != "hello" {
		t.Errorf("Output.Lines() = %v, want [hello]", lines)
	}
}

func TestBashRegistry_RemoveNonexistent(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	// Should not panic
	r.Remove("nonexistent")
}

func TestBashRegistry_Kill_RealPID(t *testing.T) {
	r := NewBashRegistry()

	// Spawn a real sleep process in its own process group
	cmd := exec.Command("sleep", "300")
	setSysProcAttrForGroup(cmd)
	if err := testproc.Start(cmd); err != nil {
		t.Skipf("can't spawn sleep process: %v", err)
	}
	pid := cmd.Process.Pid

	job := r.Spawn("sleep 300", pid, nil)

	err := r.KillByUser(job.ID)
	if err != nil {
		t.Fatalf("Kill() error: %v", err)
	}
	_, _ = cmd.Process.Wait()

	if job.Status != JobKilled {
		t.Errorf("Status = %q, want %q", job.Status, JobKilled)
	}
}

func TestDefaultRegistry(t *testing.T) {
	r := DefaultRegistry()
	if r == nil {
		t.Fatal("DefaultRegistry() returned nil")
	}
	// Should return the same instance on repeated calls
	r2 := DefaultRegistry()
	if r != r2 {
		t.Error("DefaultRegistry() should return the same instance")
	}
}

// ---------------------------------------------------------------------------
// FormatXML / escapeXML
// ---------------------------------------------------------------------------

func TestJobNotification_FormatXML_Completion(t *testing.T) {
	t.Parallel()
	n := JobNotification{
		JobID:      "bg-1",
		ToolUseID:  "tu-123",
		Status:     "completed",
		Summary:    `Background command "test" completed`,
		OutputFile: "/tmp/output.txt",
	}
	xml := n.FormatXML()
	if !contains(xml, "<job-notification>") {
		t.Error("missing <job-notification>")
	}
	if !contains(xml, "<job-id>bg-1</job-id>") {
		t.Error("missing job-id")
	}
	if !contains(xml, "<tool-use-id>tu-123</tool-use-id>") {
		t.Error("missing tool-use-id")
	}
	if !contains(xml, "<output-file>/tmp/output.txt</output-file>") {
		t.Error("missing output-file")
	}
	if !contains(xml, "<status>completed</status>") {
		t.Error("missing status")
	}
	if !contains(xml, `<summary>Background command &quot;test&quot; completed</summary>`) {
		t.Error("missing summary")
	}
	if contains(xml, "Last output:") {
		t.Error("completion should not have Last output")
	}
}

func TestJobNotification_FormatXML_Stall(t *testing.T) {
	t.Parallel()
	n := JobNotification{
		JobID:   "bg-2",
		Status:  "",
		Summary: `Background command "test" appears to be waiting for interactive input`,
		IsStall: true,
		Tail:    "[sudo] password for user:",
	}
	xml := n.FormatXML()
	// Stall notifications have no <status> tag
	if contains(xml, "<status>") {
		t.Error("stall should not have <status> tag")
	}
	if !contains(xml, "Last output:") {
		t.Error("stall should have Last output")
	}
	if !contains(xml, "[sudo] password for user:") {
		t.Error("stall should include tail content")
	}
	if !contains(xml, "The command is likely blocked") {
		t.Error("stall should have instructions")
	}
}

func TestJobNotification_FormatXML_NoToolUseID(t *testing.T) {
	t.Parallel()
	n := JobNotification{
		JobID:   "bg-3",
		Status:  "failed",
		Summary: `Background command "x" failed`,
	}
	xml := n.FormatXML()
	if contains(xml, "<tool-use-id>") {
		t.Error("should not have tool-use-id when empty")
	}
	if contains(xml, "<output-file>") {
		t.Error("should not have output-file when empty")
	}
}

func TestJobNotification_FormatXML_StallNoTail(t *testing.T) {
	t.Parallel()
	n := JobNotification{
		JobID:   "bg-4",
		IsStall: true,
		Summary: "stalled",
	}
	xml := n.FormatXML()
	if contains(xml, "Last output:") {
		t.Error("stall with empty tail should not have Last output")
	}
}

func TestEscapeXML(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input, want string
	}{
		{"hello", "hello"},
		{"a&b", "a&amp;b"},
		{"a<b", "a&lt;b"},
		{"a>b", "a&gt;b"},
		{`a"b`, "a&quot;b"},
		{"a'b", "a&apos;b"},
		{`<script>"x&y"</script>`, "&lt;script&gt;&quot;x&amp;y&quot;&lt;/script&gt;"},
	}
	for _, tt := range tests {
		if got := escapeXML(tt.input); got != tt.want {
			t.Errorf("escapeXML(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

// ---------------------------------------------------------------------------
// RegisterForeground
// ---------------------------------------------------------------------------

func TestBashRegistry_RegisterForeground(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	output := NewStreamingOutput(nil)
	job := r.RegisterForeground("echo hello", "desc", output)

	if job.ID != "bg-1" {
		t.Errorf("ID = %q, want bg-1", job.ID)
	}
	if job.Command != "echo hello" {
		t.Errorf("Command = %q, want echo hello", job.Command)
	}
	if job.Description != "desc" {
		t.Errorf("Description = %q, want desc", job.Description)
	}
	if job.IsBackgrounded {
		t.Error("foreground job should have IsBackgrounded=false")
	}
	if job.Kind != "bash" {
		t.Errorf("Kind = %q, want bash", job.Kind)
	}
	if job.Output != output {
		t.Error("Output should be the passed output")
	}
}

// ---------------------------------------------------------------------------
// Background
// ---------------------------------------------------------------------------

func TestBashRegistry_Background(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.RegisterForeground("cmd", "", nil)

	if !r.Background(job.ID) {
		t.Error("Background should succeed on foreground job")
	}
	if !job.IsBackgrounded {
		t.Error("job should be backgrounded")
	}
}

func TestBashRegistry_Background_NotFound(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	if r.Background("nonexistent") {
		t.Error("Background on nonexistent should return false")
	}
}

func TestBashRegistry_Background_AlreadyBackgrounded(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.Spawn("cmd", 0, nil) // Spawn sets IsBackgrounded=true
	if r.Background(job.ID) {
		t.Error("Background on already-backgrounded job should return false")
	}
}

func TestBashRegistry_Background_CompletedTask(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.RegisterForeground("cmd", "", nil)
	job.Complete(0, false, nil)
	if r.Background(job.ID) {
		t.Error("Background on completed job should return false")
	}
}

// ---------------------------------------------------------------------------
// BackgroundAll
// ---------------------------------------------------------------------------

func TestBashRegistry_BackgroundAll(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	t1 := r.RegisterForeground("cmd1", "", nil)
	t2 := r.RegisterForeground("cmd2", "", nil)
	_ = r.Spawn("cmd3", 0, nil) // already backgrounded, should be skipped

	transitioned := r.BackgroundAll()
	if len(transitioned) != 2 {
		t.Fatalf("BackgroundAll() = %d, want 2", len(transitioned))
	}
	if !t1.IsBackgrounded || !t2.IsBackgrounded {
		t.Error("foreground tasks should be backgrounded")
	}
}

func TestBashRegistry_BackgroundAll_NoForeground(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	r.Spawn("cmd", 0, nil)
	transitioned := r.BackgroundAll()
	if len(transitioned) != 0 {
		t.Errorf("BackgroundAll() = %d, want 0", len(transitioned))
	}
}

// ---------------------------------------------------------------------------
// BackgroundExistingForegroundTask
// ---------------------------------------------------------------------------

func TestBashRegistry_BackgroundExistingForegroundTask(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.RegisterForeground("cmd", "", nil)
	if !r.BackgroundExistingForegroundTask(job.ID) {
		t.Error("should transition foreground job")
	}
	if !job.IsBackgrounded {
		t.Error("job should be backgrounded")
	}
}

// ---------------------------------------------------------------------------
// HasForegroundTasks
// ---------------------------------------------------------------------------

func TestBashRegistry_HasForegroundTasks_True(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	r.RegisterForeground("cmd", "", nil)
	if !r.HasForegroundTasks() {
		t.Error("should have foreground tasks")
	}
}

func TestBashRegistry_HasForegroundTasks_False(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	r.Spawn("cmd", 0, nil) // Spawn sets IsBackgrounded=true
	if r.HasForegroundTasks() {
		t.Error("should not have foreground tasks")
	}
}

func TestBashRegistry_HasForegroundTasks_CompletedNotCounted(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.RegisterForeground("cmd", "", nil)
	job.Complete(0, false, nil)
	if r.HasForegroundTasks() {
		t.Error("completed foreground job should not count")
	}
}

// ---------------------------------------------------------------------------
// MarkNotified
// ---------------------------------------------------------------------------

func TestBashRegistry_MarkNotified(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.Spawn("cmd", 0, nil)
	if !r.MarkNotified(job.ID) {
		t.Error("first MarkNotified should return true")
	}
	if r.MarkNotified(job.ID) {
		t.Error("second MarkNotified should return false (already notified)")
	}
}

func TestBashRegistry_MarkNotified_NotFound(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	if r.MarkNotified("nonexistent") {
		t.Error("MarkNotified on nonexistent should return false")
	}
}

// ---------------------------------------------------------------------------
// UnregisterForeground
// ---------------------------------------------------------------------------

func TestBashRegistry_UnregisterForeground(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.RegisterForeground("cmd", "", nil)
	job.Complete(0, false, nil)
	r.UnregisterForeground(job.ID)
	if _, ok := r.Get(job.ID); ok {
		t.Error("job should be unregistered")
	}
}

func TestBashRegistry_UnregisterForeground_BackgroundNotRemoved(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.Spawn("cmd", 0, nil) // IsBackgrounded=true
	r.UnregisterForeground(job.ID)
	if _, ok := r.Get(job.ID); !ok {
		t.Error("backgrounded job should NOT be removed by UnregisterForeground")
	}
}

func TestBashRegistry_UnregisterForeground_NotFound(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	r.UnregisterForeground("nonexistent") // should not panic
}

// ---------------------------------------------------------------------------
// buildNotification / buildNotificationLocked
// ---------------------------------------------------------------------------

func TestBuildNotificationLocked_Completed(t *testing.T) {
	t.Parallel()
	job := &BackgroundJob{
		ID:         "bg-1",
		Command:    "echo hello",
		ToolUseID:  "tu-1",
		OutputPath: "/tmp/out",
		ExitCode:   0,
	}
	n := job.buildNotificationLocked("completed")
	if n.JobID != "bg-1" {
		t.Errorf("JobID = %q, want bg-1", n.JobID)
	}
	if n.Status != "completed" {
		t.Errorf("Status = %q, want completed", n.Status)
	}
	if n.OutputFile != "/tmp/out" {
		t.Errorf("OutputFile = %q, want /tmp/out", n.OutputFile)
	}
	wantSummary := `Background command "echo hello" completed (exit code 0)`
	if n.Summary != wantSummary {
		t.Errorf("Summary = %q, want %q", n.Summary, wantSummary)
	}
}

func TestBuildNotificationLocked_WithDescription(t *testing.T) {
	t.Parallel()
	job := &BackgroundJob{
		ID:          "bg-2",
		Command:     "echo hello",
		Description: "my job",
	}
	n := job.buildNotificationLocked("completed")
	if !contains(n.Summary, `"my job"`) {
		t.Errorf("Summary should use description, got %q", n.Summary)
	}
}

func TestBuildNotificationLocked_FailedWithExitCode(t *testing.T) {
	t.Parallel()
	job := &BackgroundJob{
		ID:       "bg-3",
		Command:  "cmd",
		ExitCode: 1,
	}
	n := job.buildNotificationLocked("failed")
	if !contains(n.Summary, "failed with exit code 1") {
		t.Errorf("Summary should include 'failed with exit code 1', got %q", n.Summary)
	}
}

func TestBuildNotificationLocked_KilledWithExitCode(t *testing.T) {
	t.Parallel()
	// A direct killed-build without the origin flag is the agent stop:
	// interrupted, not blamed on the user. The user variant is pinned by
	// TestBashRegistry_Kill_NotificationNamesUserInterrupt.
	job := &BackgroundJob{
		ID:       "bg-4",
		Command:  "cmd",
		ExitCode: 137,
	}
	n := job.buildNotificationLocked("killed")
	if !contains(n.Summary, "was interrupted") {
		t.Errorf("Summary should say 'was interrupted' for killed, got %q", n.Summary)
	}
	if contains(n.Summary, "by user") {
		t.Errorf("Without KilledByUser the agent stop is unattributed, got %q", n.Summary)
	}
	if contains(n.Summary, "137") {
		t.Errorf("An interrupted job carries no exit code in the summary, got %q", n.Summary)
	}
}

func TestBuildNotificationLocked_FailedWithReason(t *testing.T) {
	t.Parallel()
	job := &BackgroundJob{
		ID:              "bg-5",
		Command:         "cmd",
		ExitCode:        137,
		InterruptReason: "timed out after 120s",
	}
	n := job.buildNotificationLocked("failed")
	if !contains(n.Summary, "timed out after 120s") {
		t.Errorf("Summary should carry the interrupt reason, got %q", n.Summary)
	}
	if contains(n.Summary, "exit code") {
		t.Errorf("A reasoned failure drops the exit-code phrasing, got %q", n.Summary)
	}
}

func TestBuildNotificationLocked_FailedByExternalSigkill(t *testing.T) {
	t.Parallel()
	job := &BackgroundJob{
		ID:       "bg-6",
		Command:  "cmd",
		ExitCode: 137,
	}
	n := job.buildNotificationLocked("failed")
	if !contains(n.Summary, "killed (SIGKILL)") {
		t.Errorf("An unexplained 137 should read as killed (SIGKILL), got %q", n.Summary)
	}
	if contains(n.Summary, "failed with exit code") {
		t.Errorf("The generic exit-code phrasing is for explained failures, got %q", n.Summary)
	}
}

func TestBuildNotificationLocked_UnknownStatus(t *testing.T) {
	t.Parallel()
	job := &BackgroundJob{
		ID:      "bg-5",
		Command: "cmd",
	}
	n := job.buildNotificationLocked("unknown")
	if !contains(n.Summary, "unknown") {
		t.Errorf("Summary should contain status, got %q", n.Summary)
	}
}

func TestBuildNotification_Registry(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.Spawn("cmd", 0, nil)
	n := r.buildNotification(job, "completed")
	if n == nil {
		t.Fatal("buildNotification returned nil")
	}
	if n.JobID != job.ID {
		t.Errorf("JobID = %q, want %q", n.JobID, job.ID)
	}
}

// ---------------------------------------------------------------------------
// sendNotification
// ---------------------------------------------------------------------------

func TestSendNotification_Nil(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	r.sendNotification(nil) // should not panic
}

func TestSendNotification_NilCallback(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	r.sendNotification(&JobNotification{}) // OnNotify is nil, should not panic
}

func TestSendNotification_Callback(t *testing.T) {
	t.Parallel()
	called := false
	r := NewBashRegistry()
	r.OnNotify = func(n JobNotification) { called = true }
	r.sendNotification(&JobNotification{JobID: "bg-1"})
	if !called {
		t.Error("OnNotify should be called")
	}
}

// ---------------------------------------------------------------------------
// Complete — notification and output paths
// ---------------------------------------------------------------------------

func TestBackgroundJob_Complete_WithNotification(t *testing.T) {
	t.Parallel()
	var received *JobNotification
	job := &BackgroundJob{
		Status:   JobRunning,
		done:     make(chan struct{}),
		onNotify: func(n JobNotification) { received = &n },
	}
	job.Complete(0, false, nil)
	if received == nil {
		t.Fatal("should have sent notification")
	}
	if received.Status != "completed" {
		t.Errorf("Status = %q, want completed", received.Status)
	}
}

func TestBackgroundJob_Complete_AlreadyNotified(t *testing.T) {
	t.Parallel()
	called := false
	job := &BackgroundJob{
		Status:   JobRunning,
		Notified: true,
		done:     make(chan struct{}),
		onNotify: func(n JobNotification) { called = true },
	}
	job.Complete(0, false, nil)
	if called {
		t.Error("should not send notification when already notified")
	}
}

func TestBackgroundJob_Complete_AlreadyTerminal(t *testing.T) {
	t.Parallel()
	job := &BackgroundJob{
		Status: JobCompleted,
		done:   make(chan struct{}),
	}
	job.Complete(1, false, nil)
	// Should not change status or close done again
	if job.ExitCode != 0 {
		t.Error("should not update exit code on already-terminal job")
	}
}

func TestBackgroundJob_Complete_WithOutput(t *testing.T) {
	t.Parallel()
	output := NewStreamingOutput(nil)
	if _, err := output.Write([]byte("hello")); err != nil {
		t.Fatalf("Write() error: %v", err)
	}
	job := &BackgroundJob{
		Status: JobRunning,
		done:   make(chan struct{}),
		Output: output,
	}
	job.Complete(0, false, nil)
	// Output.FinalUpdate should have been called — no panic is sufficient
}

func TestBackgroundJob_Complete_NilOnNotify(t *testing.T) {
	t.Parallel()
	job := &BackgroundJob{
		Status:   JobRunning,
		done:     make(chan struct{}),
		onNotify: nil,
	}
	job.Complete(0, false, nil) // should not panic
}

func TestBackgroundJob_Complete_Interrupted(t *testing.T) {
	t.Parallel()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	job := &BackgroundJob{
		Status: JobRunning,
		done:   make(chan struct{}),
	}
	job.Complete(1, true, canceled)
	if !job.Interrupted {
		t.Error("Interrupted should be true")
	}
	// The ctx is what turns the bare flag into the summary phrasing; a
	// canceled ctx must name the user.
	if job.InterruptReason != "interrupted by user" {
		t.Errorf("InterruptReason = %q, want interrupted by user", job.InterruptReason)
	}
}

// ---------------------------------------------------------------------------
// startStallWatchdog
// ---------------------------------------------------------------------------

func TestBackgroundJob_StartStallWatchdog_NilOutput(t *testing.T) {
	t.Parallel()
	job := &BackgroundJob{
		Output: nil,
		Kind:   "bash",
	}
	job.startStallWatchdog() // should not panic, no watchdog started
	if job.cancelStall != nil {
		t.Error("cancelStall should be nil when output is nil")
	}
}

func TestBackgroundJob_StartStallWatchdog_MonitorKind(t *testing.T) {
	t.Parallel()
	job := &BackgroundJob{
		Output: NewStreamingOutput(nil),
		Kind:   "monitor",
	}
	job.startStallWatchdog()
	if job.cancelStall != nil {
		t.Error("monitor kind should not start stall watchdog")
	}
}

func TestBackgroundJob_StartStallWatchdog_StartsWatchdog(t *testing.T) {
	t.Parallel()
	output := NewStreamingOutput(nil)
	job := &BackgroundJob{
		Output: output,
		Kind:   "bash",
	}
	job.startStallWatchdog()
	if job.cancelStall == nil {
		t.Fatal("cancelStall should be set when output is present")
	}
	// Cancel should not panic
	job.cancelStall()
}

func TestBackgroundJob_StartStallWatchdog_WithNotification(t *testing.T) {
	t.Parallel()
	output := NewStreamingOutput(nil)
	var received JobNotification
	job := &BackgroundJob{
		Output:   output,
		Kind:     "bash",
		ID:       "bg-test",
		onNotify: func(n JobNotification) { received = n },
	}
	job.startStallWatchdog()
	if job.cancelStall == nil {
		t.Fatal("cancelStall should be set")
	}
	job.cancelStall()
	// After immediate cancel, the watchdog goroutine exits before the
	// stall interval elapses, so onNotify is never called and received
	// stays zero-valued — that is the expected outcome.
	if received != (JobNotification{}) {
		t.Errorf("received = %+v, want zero-value (watchdog cancelled before stall)", received)
	}

}

// ---------------------------------------------------------------------------
// IsTerminalJobStatus
// ---------------------------------------------------------------------------

func TestIsTerminalJobStatus(t *testing.T) {
	t.Parallel()
	tests := []struct {
		status JobStatus
		want   bool
	}{
		{JobPending, false},
		{JobRunning, false},
		{JobCompleted, true},
		{JobFailed, true},
		{JobKilled, true},
	}
	for _, tt := range tests {
		if got := IsTerminalJobStatus(tt.status); got != tt.want {
			t.Errorf("IsTerminalJobStatus(%q) = %v, want %v", tt.status, got, tt.want)
		}
	}
}

// ---------------------------------------------------------------------------
//  Kill() must set ExitCode to 137 (SIGKILL = 128+9)
// ---------------------------------------------------------------------------

func TestBashRegistry_Kill_SetsExitCode137(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	job := r.Spawn("sleep 60", 12345, nil)

	err := r.KillByUser(job.ID)
	if err != nil {
		t.Fatalf("Kill() error: %v", err)
	}

	if job.ExitCode != 137 {
		t.Errorf("ExitCode = %d, want 137 (SIGKILL)", job.ExitCode)
	}
	if job.Status != JobKilled {
		t.Errorf("Status = %q, want %q", job.Status, JobKilled)
	}
	if !job.Interrupted {
		t.Error("Interrupted = false, want true")
	}
}

// ---------------------------------------------------------------------------
//  notification for killed job should include exit code
// ---------------------------------------------------------------------------

func TestBashRegistry_Kill_NotificationNamesUserInterrupt(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()

	var gotNotify JobNotification
	r.OnNotify = func(n JobNotification) {
		gotNotify = n
	}

	job := r.Spawn("sleep 60", 12345, nil)
	job.Description = "my long job"

	err := r.KillByUser(job.ID)
	if err != nil {
		t.Fatalf("Kill() error: %v", err)
	}

	// Verify notification was sent
	if gotNotify.JobID != job.ID {
		t.Errorf("Notification JobID = %q, want %q", gotNotify.JobID, job.ID)
	}
	if gotNotify.Status != "killed" {
		t.Errorf("Notification Status = %q, want killed", gotNotify.Status)
	}
	// Notification summary names the user's interrupt, not our SIGKILL's
	// exit-code artifact.
	if !contains(gotNotify.Summary, "was interrupted by user") {
		t.Errorf("Notification Summary = %q, want was interrupted by user", gotNotify.Summary)
	}
	if contains(gotNotify.Summary, "137") {
		t.Errorf("Notification Summary = %q, want no exit code on a user interrupt", gotNotify.Summary)
	}
}

// ---------------------------------------------------------------------------
//  adapter exposes correct exit code for killed job
// ---------------------------------------------------------------------------

func TestJobInfoAdapter_KilledTask_ExitCode137(t *testing.T) {
	r := NewBashRegistry()

	job := r.Spawn("sleep 60", 12345, nil)
	if err := r.Kill(job.ID); err != nil {
		t.Fatalf("Kill() error: %v", err)
	}

	adapter := NewJobInfoAdapter(r)
	info, ok := adapter.Get(job.ID)
	if !ok {
		t.Fatalf("Get(%q) not found", job.ID)
	}

	if info.ExitCode != 137 {
		t.Errorf("Adapter ExitCode = %d, want 137", info.ExitCode)
	}
	if info.Status != "killed" {
		t.Errorf("Adapter Status = %q, want killed", info.Status)
	}
}

func TestBashAdapterKind(t *testing.T) {
	r := NewBashRegistry()
	job := r.Spawn("echo hi", 300, NewStreamingOutput(nil))

	adapter := NewJobInfoAdapter(r)
	info, ok := adapter.Get(job.ID)
	if !ok {
		t.Fatalf("Get(%q) not found", job.ID)
	}
	if info.Type != "bash" {
		t.Errorf("Type = %q, want %q", info.Type, "bash")
	}
}

// Terminal bash jobs expose total runtime via DurationMs — the job tool's
// display elapsed for completed jobs derives from it. Running jobs keep
// DurationMs zero (elapsed comes from StartedMs instead). Killed jobs get
// their runtime from the EndTime Kill stamps.
func TestJobInfoAdapter_TerminalJobDurationMs(t *testing.T) {
	r := NewBashRegistry()
	done := r.Spawn("echo hi", 300, NewStreamingOutput(nil))
	done.Complete(0, false, nil)
	// Pin the start deterministically: same-millisecond Spawn→Complete would
	// make the measured duration flaky.
	done.mu.Lock()
	done.StartTime = done.EndTime.Add(-90 * time.Second)
	done.mu.Unlock()
	// PID 0: Kill's PID>0 guard skips the process-group signal — Kill with a
	// live-looking PID would SIGKILL whatever group that pid leads.
	killed := r.Spawn("sleep 60", 0, nil)
	if err := r.Kill(killed.ID); err != nil {
		t.Fatalf("Kill(%q) error: %v", killed.ID, err)
	}
	killed.mu.Lock()
	killed.StartTime = killed.EndTime.Add(-45 * time.Second)
	killed.mu.Unlock()
	running := r.Spawn("sleep 60", 301, nil)

	adapter := NewJobInfoAdapter(r)
	info, ok := adapter.Get(done.ID)
	if !ok {
		t.Fatalf("Get(%q) not found", done.ID)
	}
	if info.DurationMs != 90_000 {
		t.Errorf("terminal DurationMs = %d, want 90000", info.DurationMs)
	}
	killedInfo, ok := adapter.Get(killed.ID)
	if !ok {
		t.Fatalf("Get(%q) not found", killed.ID)
	}
	if killedInfo.Status != "killed" {
		t.Errorf("killed Status = %q, want killed", killedInfo.Status)
	}
	if killedInfo.DurationMs != 45_000 {
		t.Errorf("killed DurationMs = %d, want 45000 (EndTime-on-kill stamped)", killedInfo.DurationMs)
	}
	runInfo, ok := adapter.Get(running.ID)
	if !ok {
		t.Fatalf("Get(%q) not found", running.ID)
	}
	if runInfo.DurationMs != 0 {
		t.Errorf("running DurationMs = %d, want 0", runInfo.DurationMs)
	}
}

// ---------------------------------------------------------------------------
// JobInfoAdapter — Kill, List, Wait, Get coverage
// ---------------------------------------------------------------------------

func TestJobInfoAdapter_GetNotFound(t *testing.T) {
	r := NewBashRegistry()
	adapter := NewJobInfoAdapter(r)

	info, ok := adapter.Get("nonexistent")
	if ok {
		t.Error("expected ok=false for nonexistent job")
	}
	if info != nil {
		t.Error("expected nil info for nonexistent job")
	}
}

func TestJobInfoAdapter_List(t *testing.T) {
	r := NewBashRegistry()
	t1 := r.Spawn("echo a", 100, NewStreamingOutput(nil))
	t2 := r.Spawn("echo b", 101, NewStreamingOutput(nil))

	adapter := NewJobInfoAdapter(r)
	list := adapter.List()
	if len(list) != 2 {
		t.Fatalf("List() returned %d tasks, want 2", len(list))
	}

	// Verify conversion — IDs should match
	ids := map[string]bool{}
	for _, info := range list {
		if info.ID != t1.ID && info.ID != t2.ID {
			t.Errorf("unexpected job ID %q", info.ID)
		}
		if info.Type != "bash" {
			t.Errorf("Type = %q, want bash", info.Type)
		}
		ids[info.ID] = true
	}
	if len(ids) != 2 {
		t.Errorf("expected 2 unique IDs, got %d", len(ids))
	}
}

func TestJobInfoAdapter_ListEmpty(t *testing.T) {
	r := NewBashRegistry()
	adapter := NewJobInfoAdapter(r)

	list := adapter.List()
	if len(list) != 0 {
		t.Errorf("List() on empty registry = %d, want 0", len(list))
	}
}

func TestJobInfoAdapter_Wait(t *testing.T) {
	r := NewBashRegistry()
	job := r.Spawn("echo done", 200, NewStreamingOutput(nil))

	// Complete the job so Wait returns immediately
	job.Complete(0, false, nil)

	adapter := NewJobInfoAdapter(r)
	exitCode, err := adapter.Wait(job.ID)
	if err != nil {
		t.Fatalf("Wait() error: %v", err)
	}
	if exitCode != 0 {
		t.Errorf("Wait() exitCode = %d, want 0", exitCode)
	}
}

func TestJobInfoAdapter_WaitNotFound(t *testing.T) {
	r := NewBashRegistry()
	adapter := NewJobInfoAdapter(r)

	_, err := adapter.Wait("nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent job")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error should mention 'not found', got: %v", err)
	}
}

func TestJobInfoAdapter_Kill(t *testing.T) {
	r := NewBashRegistry()
	// PID=0 avoids killProcessTree hitting real processes; adapter test is delegation-only
	job := r.Spawn("sleep 60", 0, NewStreamingOutput(nil))

	adapter := NewJobInfoAdapter(r)
	if err := adapter.Kill(job.ID); err != nil {
		t.Fatalf("Kill() error: %v", err)
	}

	info, ok := adapter.Get(job.ID)
	if !ok {
		t.Fatal("Get() after kill should find job")
	}
	if info.Status != "killed" {
		t.Errorf("Status = %q, want killed", info.Status)
	}
}

func TestJobInfoAdapter_KillNotFound(t *testing.T) {
	r := NewBashRegistry()
	adapter := NewJobInfoAdapter(r)

	err := adapter.Kill("nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent job")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error should mention 'not found', got: %v", err)
	}
}

func TestJobInfoAdapter_KillNotRunning(t *testing.T) {
	r := NewBashRegistry()
	job := r.Spawn("echo x", 400, NewStreamingOutput(nil))
	job.Complete(0, false, nil)

	adapter := NewJobInfoAdapter(r)
	err := adapter.Kill(job.ID)
	if err == nil {
		t.Fatal("expected error when killing completed job")
	}
	if !strings.Contains(err.Error(), "not running") {
		t.Errorf("error should mention 'not running', got: %v", err)
	}
}

func TestJobInfoAdapter_GetWithOutput(t *testing.T) {
	r := NewBashRegistry()
	s := NewStreamingOutput(nil)
	if _, err := s.Write([]byte("hello output")); err != nil {
		t.Fatalf("Write() error: %v", err)
	}
	job := r.Spawn("echo hello", 500, s)
	job.Complete(0, false, nil)

	adapter := NewJobInfoAdapter(r)
	info, ok := adapter.Get(job.ID)
	if !ok {
		t.Fatal("Get() should find job")
	}
	if !strings.Contains(info.Output, "hello output") {
		t.Errorf("Output = %q, want to contain 'hello output'", info.Output)
	}
}

// ---------------------------------------------------------------------------
//  stderr should not be dropped when auto-backgrounding
// ---------------------------------------------------------------------------

func TestAutoBackground_StderrNotDropped(t *testing.T) {
	// Use a fresh registry to avoid polluting global state.
	orig := defaultRegistry
	freshReg := NewBashRegistry()
	defaultRegistry = freshReg
	defer func() { defaultRegistry = orig }()

	// When a non-PTY command auto-backgrounds, stderr must be captured in the
	// StreamingOutput, not silently lost.
	s := NewStreamingOutput(nil)
	// Use a short sleep so the backgrounded job finishes quickly on its own.
	cmd := "echo stderr_capture_test >&2; sleep 0.2"
	timeout := 100 * time.Millisecond

	result, err := executeNonPTYAutoBg(context.Background(), Input{Command: cmd}, "", timeout, s, freshReg, MaxOutputSize, nil, nil)
	if err != nil {
		t.Fatalf("executeNonPTYAutoBg() error: %v", err)
	}

	output := result.Data.(*Output)
	if output.BackgroundJobID == "" {
		t.Fatal("expected BackgroundJobID (command should have auto-backgrounded)")
	}

	// Wait for the backgrounded job to finish on its own.
	_, waitErr := freshReg.Wait(output.BackgroundJobID)
	if waitErr != nil {
		t.Fatalf("Wait() error: %v", waitErr)
	}

	// Check that stderr content appears in the job output.
	job, ok := freshReg.Get(output.BackgroundJobID)
	if !ok {
		t.Fatal("job not found in registry")
	}
	taskOutput := job.Output.String()
	if !strings.Contains(taskOutput, "stderr_capture_test") {
		t.Errorf("stderr content missing from job output.\nTask output: %q", taskOutput)
	}
}

// helper
func contains(s, substr string) bool {
	return strings.Contains(s, substr)
}

// ---------------------------------------------------------------------------
// ErrNotFound wrapping — MultiRegistry relies on errors.Is(err, job.ErrNotFound)
// ---------------------------------------------------------------------------

func TestJobInfoAdapter_KillNotFound_WrapsErrNotFound(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	adapter := NewJobInfoAdapter(r)

	err := adapter.Kill("nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent job")
	}
	if !errors.Is(err, job.ErrNotFound) {
		t.Errorf("Kill should wrap job.ErrNotFound for MultiRegistry dispatch, got: %v", err)
	}
}

func TestJobInfoAdapter_WaitNotFound_WrapsErrNotFound(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	adapter := NewJobInfoAdapter(r)

	_, err := adapter.Wait("nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent job")
	}
	if !errors.Is(err, job.ErrNotFound) {
		t.Errorf("Wait should wrap job.ErrNotFound for MultiRegistry dispatch, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// CleanupCompleted tests
// ---------------------------------------------------------------------------

func TestCleanupCompleted_RemovesExpiredTasks(t *testing.T) {
	reg := NewBashRegistry()
	job := reg.Spawn("sleep 1", 0, nil)
	job.Complete(0, false, nil)

	// Manually set evictAfter to past
	job.mu.Lock()
	job.evictAfter = time.Now().Add(-1 * time.Second) // REAL-TIME: eviction timing
	job.mu.Unlock()

	reg.CleanupCompleted()

	if _, ok := reg.Get(job.ID); ok {
		t.Error("expired job should be evicted")
	}
}

func TestCleanupCompleted_KeepsRunningTasks(t *testing.T) {
	reg := NewBashRegistry()
	job := reg.Spawn("sleep 60", 0, nil)
	// Running job — evictAfter is zero

	reg.CleanupCompleted()

	if _, ok := reg.Get(job.ID); !ok {
		t.Error("running job should not be evicted")
	}
}

func TestCleanupCompleted_KeepsTasksWithinGrace(t *testing.T) {
	reg := NewBashRegistry()
	job := reg.Spawn("sleep 1", 0, nil)
	job.Complete(0, false, nil)

	// evictAfter is set to ~3s in future by Complete()
	reg.CleanupCompleted()

	if _, ok := reg.Get(job.ID); !ok {
		t.Error("job within grace period should not be evicted")
	}
}

func TestCleanupCompleted_KillSetsEvictAfter(t *testing.T) {
	reg := NewBashRegistry()
	job := reg.Spawn("sleep 60", 0, nil)

	if err := reg.Kill(job.ID); err != nil {
		t.Fatalf("Kill failed: %v", err)
	}

	job.mu.Lock()
	evict := job.evictAfter
	job.mu.Unlock()

	if evict.IsZero() {
		t.Error("Kill should set evictAfter")
	}
	if time.Until(evict) < 2*time.Second {
		t.Error("evictAfter should be ~3s in the future")
	}
}

func TestCleanupCompleted_CompleteSetsEvictAfter(t *testing.T) {
	reg := NewBashRegistry()
	job := reg.Spawn("sleep 1", 0, nil)

	job.Complete(0, false, nil)

	job.mu.Lock()
	evict := job.evictAfter
	job.mu.Unlock()

	if evict.IsZero() {
		t.Error("Complete should set evictAfter")
	}
	if time.Until(evict) < 2*time.Second {
		t.Error("evictAfter should be ~3s in the future")
	}
}

func TestCleanupCompleted_MultipleTasks(t *testing.T) {
	reg := NewBashRegistry()

	expired := reg.Spawn("echo 1", 0, nil)
	expired.Complete(0, false, nil)
	expired.mu.Lock()
	expired.evictAfter = time.Now().Add(-1 * time.Second) // REAL-TIME: eviction timing
	expired.mu.Unlock()

	fresh := reg.Spawn("echo 2", 0, nil)
	fresh.Complete(0, false, nil)
	// fresh job has evictAfter ~3s in future

	running := reg.Spawn("sleep 60", 0, nil)

	reg.CleanupCompleted()

	if _, ok := reg.Get(expired.ID); ok {
		t.Error("expired job should be evicted")
	}
	if _, ok := reg.Get(fresh.ID); !ok {
		t.Error("fresh completed job should remain")
	}
	if _, ok := reg.Get(running.ID); !ok {
		t.Error("running job should remain")
	}
}

func TestAdapter_List_E2E_Eviction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := NewBashRegistry()
		adapter := NewJobInfoAdapter(reg)

		job := reg.Spawn("echo hello", 0, NewStreamingOutput(nil))
		job.Complete(0, false, nil)

		// Before 3s: job still visible via adapter.
		list1 := adapter.List()
		if len(list1) != 1 {
			t.Fatalf("before 3s: expected 1 job, got %d", len(list1))
		}
		if list1[0].Status != "completed" {
			t.Errorf("before 3s: expected completed, got %s", list1[0].Status)
		}

		// Advance fake clock by 3s.
		time.Sleep(3 * time.Second)

		// After 3s: adapter.List() triggers CleanupCompleted -> job gone.
		list2 := adapter.List()
		if len(list2) != 0 {
			t.Errorf("after 3s: expected 0 tasks, got %d", len(list2))
		}

		// Direct Get also confirms eviction.
		if _, ok := reg.Get(job.ID); ok {
			t.Error("job should be evicted from registry after 3s")
		}
	})
}

// TestJobInfoAdapter_PanelFieldsAndSummaries pins the wui-jobs-panel fields
// (Backgrounded/StartedMs) on both List and ListSummaries, plus the
// SummaryLister contract: Output stays empty even when the job has output.
func TestJobInfoAdapter_PanelFieldsAndSummaries(t *testing.T) {
	r := NewBashRegistry()
	s := NewStreamingOutput(nil)
	if _, err := s.Write([]byte("line 1\nline 2\n")); err != nil {
		t.Fatalf("Write() error: %v", err)
	}
	bt := r.Spawn("echo panel", 0, s)
	bt.Complete(0, false, nil)

	adapter := NewJobInfoAdapter(r)
	info, ok := adapter.Get(bt.ID)
	if !ok {
		t.Fatalf("Get(%q) not found", bt.ID)
	}
	if !info.Backgrounded {
		t.Error("Backgrounded = false, want true (Spawn registers backgrounded)")
	}
	if info.StartedMs <= 0 {
		t.Errorf("StartedMs = %d, want > 0", info.StartedMs)
	}
	if info.Output == "" {
		t.Error("Get().Output empty, want materialized output on the List path")
	}

	summaries := adapter.ListSummaries()
	if len(summaries) != 1 {
		t.Fatalf("ListSummaries len = %d, want 1", len(summaries))
	}
	sum := summaries[0]
	if sum.ID != bt.ID || sum.Status != "completed" {
		t.Errorf("summary = {id:%s status:%s}, want {%s completed}", sum.ID, sum.Status, bt.ID)
	}
	if !sum.Backgrounded || sum.StartedMs != info.StartedMs {
		t.Errorf("summary panel fields = {bg:%v started:%d}, want {true %d}", sum.Backgrounded, sum.StartedMs, info.StartedMs)
	}
	if sum.Output != "" {
		t.Errorf("summary Output = %q, want empty (SummaryLister contract — no materialization)", sum.Output)
	}
}

// TestBackgroundJob_Tail verifies the minimal tail accessor: bounded window,
// nil-output safe.
func TestBackgroundJob_Tail(t *testing.T) {
	r := NewBashRegistry()

	nilJob := r.Spawn("no output", 0, nil)
	if got := nilJob.Tail(); got != "" {
		t.Errorf("Tail on nil output = %q, want empty", got)
	}

	s := NewStreamingOutput(nil)
	for i := 1; i <= 30; i++ {
		if _, err := fmt.Fprintf(s, "line %d\n", i); err != nil {
			t.Fatalf("Write() error: %v", err)
		}
	}
	bt := r.Spawn("tail me", 0, s)
	got := bt.Tail()
	if !strings.Contains(got, "line 30") {
		t.Errorf("Tail missing newest line: %q", got)
	}
	if strings.Contains(got, "line 10\n") {
		t.Errorf("Tail exceeds the 20-line window: %q", got)
	}
}

// ---------------------------------------------------------------------------
// Mutation-kill additions — each test pins a behavior whose absence no other
// test observes. Comments state the production consequence, not the mutant.
// ---------------------------------------------------------------------------

// TestBashRegistry_Wait_NotFound_SentinelCode pins the not-found
// contract: exit code -1 plus the exact ad-hoc error string that
// isBashNotFound pattern-matches on the adapter side.
func TestBashRegistry_Wait_NotFound_SentinelCode(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	code, err := r.Wait("missing")
	if err == nil {
		t.Fatal("Wait on missing job should fail")
	}
	want := fmt.Sprintf("job %q not found", "missing")
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
	if code != -1 {
		t.Errorf("not-found exit code = %d, want the -1 sentinel", code)
	}
}

// TestJobInfoAdapter_WaitNotFound_PassesThroughRegistryCode: the adapter's
// wrapping return must preserve the registry's -1, not just the error.
func TestJobInfoAdapter_WaitNotFound_PassesThroughRegistryCode(t *testing.T) {
	t.Parallel()
	adapter := NewJobInfoAdapter(NewBashRegistry())
	code, err := adapter.Wait("missing")
	if err == nil {
		t.Fatal("Wait on missing job should fail")
	}
	if !errors.Is(err, job.ErrNotFound) {
		t.Errorf("error should wrap job.ErrNotFound, got: %v", err)
	}
	if code != -1 {
		t.Errorf("adapter not-found code = %d, want the registry's -1", code)
	}
}

// TestJobInfoAdapter_Wait_NonZeroExitCode: the fallthrough return must hand
// back the real exit code — engine dispatches on it.
func TestJobInfoAdapter_Wait_NonZeroExitCode(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.Spawn("exit 7", 0, nil)
	job.Complete(7, false, nil)
	code, err := NewJobInfoAdapter(r).Wait(job.ID)
	if err != nil {
		t.Fatalf("Wait error: %v", err)
	}
	if code != 7 {
		t.Errorf("exit code = %d, want 7", code)
	}
}

// TestJobInfoAdapter_Prefix: MultiRegistry routes IDs by this prefix.
func TestJobInfoAdapter_Prefix(t *testing.T) {
	t.Parallel()
	if got := NewJobInfoAdapter(NewBashRegistry()).Prefix(); got != "bg-" {
		t.Errorf("Prefix() = %q, want bg-", got)
	}
}

// TestJobInfoAdapter_InfoAndSummaryFieldPins pins every scalar the wui jobs
// panel renders, on both the Get (full) path and the ListSummaries path.
func TestJobInfoAdapter_InfoAndSummaryFieldPins(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	s := NewStreamingOutput(nil)
	if _, err := s.Write([]byte("cap out\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	bt := r.RegisterForeground("echo pins", "panel description", s)
	bt.Complete(7, false, nil)

	adapter := NewJobInfoAdapter(r)
	info, ok := adapter.Get(bt.ID)
	if !ok {
		t.Fatalf("Get(%q) missing", bt.ID)
	}
	if info.ID != bt.ID {
		t.Errorf("info ID = %q, want %q", info.ID, bt.ID)
	}
	if info.Type != "bash" {
		t.Errorf("info Type = %q, want bash", info.Type)
	}
	if info.Status != "failed" {
		t.Errorf("info Status = %q, want failed", info.Status)
	}
	if info.Command != "echo pins" {
		t.Errorf("info Command = %q, want echo pins", info.Command)
	}
	if info.Description != "panel description" {
		t.Errorf("info Description = %q, want panel description", info.Description)
	}
	if info.ExitCode != 7 {
		t.Errorf("info ExitCode = %d, want 7", info.ExitCode)
	}
	if info.Backgrounded {
		t.Error("info Backgrounded = true, want false (registered foreground)")
	}
	if info.Output != "cap out" {
		t.Errorf("info Output = %q, want the materialized stream", info.Output)
	}

	summaries := adapter.ListSummaries()
	if len(summaries) != 1 {
		t.Fatalf("ListSummaries = %d entries, want 1", len(summaries))
	}
	sum := summaries[0]
	if sum.Type != "bash" {
		t.Errorf("summary Type = %q, want bash", sum.Type)
	}
	if sum.Command != "echo pins" {
		t.Errorf("summary Command = %q, want echo pins", sum.Command)
	}
	if sum.Description != "panel description" {
		t.Errorf("summary Description = %q, want panel description", sum.Description)
	}
	if sum.ExitCode != 7 {
		t.Errorf("summary ExitCode = %d, want 7 (the panel shows exit codes for terminal jobs)", sum.ExitCode)
	}
	if sum.Output != "" {
		t.Errorf("summary Output = %q, want empty (SummaryLister never materializes)", sum.Output)
	}
}

// TestJobInfoAdapter_GetHoldsJobLockDuringOutputMaterialization: the whole
// conversion — including the Output.String() materialization — must run under
// bt.mu. We park String() on the output's own mutex and probe the job mutex:
// it must stay held for as long as the conversion is in flight.
func TestJobInfoAdapter_GetHoldsJobLockDuringOutputMaterialization(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	s := NewStreamingOutput(nil)
	if _, err := s.Write([]byte("parked\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	bt := r.Spawn("park probe", 0, s)
	adapter := NewJobInfoAdapter(r)

	s.mu.Lock() // String() will block here until released
	done := make(chan struct{})
	go func() {
		adapter.Get(bt.ID)
		close(done)
	}()
	// Let the goroutine reach the parked String() call.
	time.Sleep(100 * time.Millisecond) // REAL-TIME: scheduling grace for the probe goroutine
	if bt.mu.TryLock() {
		bt.mu.Unlock()
		t.Error("bt.mu was free while Get was parked in Output.String() — the conversion must hold it throughout")
	}
	s.mu.Unlock()
	<-done
}

// TestJobInfoAdapter_ListSummariesTriggersEviction: ListSummaries must run
// the same lazy CleanupCompleted as List — the wui watcher only polls
// summaries, so jobs would accumulate forever without it.
func TestJobInfoAdapter_ListSummariesTriggersEviction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := NewBashRegistry()
		adapter := NewJobInfoAdapter(reg)
		job := reg.Spawn("echo hi", 0, NewStreamingOutput(nil))
		job.Complete(0, false, nil)

		if got := len(adapter.ListSummaries()); got != 1 {
			t.Fatalf("summaries before grace = %d, want 1", got)
		}
		time.Sleep(3 * time.Second)
		if n := len(adapter.ListSummaries()); n != 0 {
			t.Errorf("summaries after 3s grace = %d, want 0 — ListSummaries must evict like List", n)
		}
	})
}

// TestKill_EvictsAfterStopDisplayGrace: Kill stamps the same 3s
// STOPPED_DISPLAY_MS grace as Complete, not longer.
func TestKill_EvictsAfterStopDisplayGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := NewBashRegistry()
		adapter := NewJobInfoAdapter(reg)
		job := reg.Spawn("sleep", 0, NewStreamingOutput(nil))
		if err := reg.Kill(job.ID); err != nil {
			t.Fatalf("Kill: %v", err)
		}
		time.Sleep(3 * time.Second)
		if n := len(adapter.List()); n != 0 {
			t.Errorf("jobs 3s after kill = %d, want 0 (killed jobs evict on the same 3s grace)", n)
		}
	})
}

// TestJobNotification_FormatXML_EmptyStatusNotStall: a notification with no
// status and IsStall=false is a progress ping — no <status> tag and no
// interactive-prompt instructions, even with a populated Tail.
func TestJobNotification_FormatXML_EmptyStatusNotStall(t *testing.T) {
	t.Parallel()
	n := JobNotification{JobID: "bg-x", Summary: "progress ping", Tail: "[sudo] password for user:"}
	xml := n.FormatXML()
	if contains(xml, "<status>") {
		t.Error("empty Status with IsStall=false must not emit <status> — print.ts keys terminal-ness off it")
	}
	if contains(xml, "Last output:") {
		t.Error("non-stall notification must not carry prompt instructions even when Tail is populated")
	}
	if !strings.HasSuffix(xml, "</job-notification>") {
		t.Errorf("FormatXML must end with the closing tag, got %q", xml)
	}
}

// TestJobNotification_FormatXML_StatusSuppressedOnStall: stall notifications
// suppress <status> even when Status is populated — the tag would make
// print.ts treat a still-running job as terminal.
func TestJobNotification_FormatXML_StatusSuppressedOnStall(t *testing.T) {
	t.Parallel()
	n := JobNotification{JobID: "bg-y", Status: "completed", IsStall: true, Summary: "s", Tail: "tail text"}
	xml := n.FormatXML()
	if contains(xml, "<status>") {
		t.Error("stall notifications must suppress <status> even when Status is populated")
	}
	if !contains(xml, "Last output:") {
		t.Error("stall with a tail must include the Last output block")
	}
}

// TestBackgroundJob_Complete_FailedNotificationFields pins the failed-path
// notification: status "failed", the failed summary wording, and the
// tool-use id for message correlation.
func TestBackgroundJob_Complete_FailedNotificationFields(t *testing.T) {
	t.Parallel()
	var got *JobNotification
	job := &BackgroundJob{
		Status:    JobRunning,
		done:      make(chan struct{}),
		ID:        "bg-77",
		ToolUseID: "tu-77",
		Command:   "boom",
		onNotify:  func(n JobNotification) { cp := n; got = &cp },
	}
	job.Complete(3, false, nil)
	if got == nil {
		t.Fatal("failed completion should send a notification")
	}
	if got.Status != "failed" {
		t.Errorf("notification Status = %q, want failed", got.Status)
	}
	if got.ToolUseID != "tu-77" {
		t.Errorf("notification ToolUseID = %q, want tu-77", got.ToolUseID)
	}
	wantSummary := `Background command "boom" failed with exit code 3`
	if got.Summary != wantSummary {
		t.Errorf("notification Summary = %q, want %q", got.Summary, wantSummary)
	}
}

// TestBackgroundJob_Complete_FlushesOutput: Complete must drive the final
// progress update (IsIncomplete=false) so the TUI stops its spinner.
func TestBackgroundJob_Complete_FlushesOutput(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var ups []StreamingUpdate
	output := NewStreamingOutput(func(u StreamingUpdate) {
		mu.Lock()
		ups = append(ups, u)
		mu.Unlock()
	})
	if _, err := output.Write([]byte("hello\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	job := &BackgroundJob{Status: JobRunning, done: make(chan struct{}), Output: output}
	job.Complete(0, false, nil)

	mu.Lock()
	defer mu.Unlock()
	if len(ups) != 2 {
		t.Fatalf("progress updates = %d, want 2 (stream write + final flush)", len(ups))
	}
	final := ups[1]
	if final.IsIncomplete {
		t.Error("final update must carry IsIncomplete=false")
	}
	if final.TotalBytes != 6 || final.TotalLines != 1 {
		t.Errorf("final update totals = {bytes:%d lines:%d}, want {6 1}", final.TotalBytes, final.TotalLines)
	}
}

// TestRegistryOnNotifyCopiedAtRegistration: both registration paths copy the
// registry's OnNotify into the job — completion notifications must fire even
// though the registry field itself is never consulted on that path.
func TestRegistryOnNotifyCopiedAtRegistration(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	var mu sync.Mutex
	var got []string
	r.OnNotify = func(n JobNotification) {
		mu.Lock()
		got = append(got, n.JobID)
		mu.Unlock()
	}
	bg := r.Spawn("spawned job", 0, nil)
	fg := r.RegisterForeground("fg job", "desc", nil)

	bg.Complete(0, false, nil)
	fg.Complete(0, false, nil)

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("completion notifications = %v, want ids %q and %q", got, bg.ID, fg.ID)
	}
	for _, want := range []string{bg.ID, fg.ID} {
		if got[0] != want && got[1] != want {
			t.Errorf("missing completion notification for %q", want)
		}
	}
}

// TestRegistrationLiterals_PinInitialState: Spawn registers bash jobs, and
// RegisterForeground must enter the table as running with a real start time —
// an empty status makes Kill reject the job and the panel shows epoch 0.
func TestRegistrationLiterals_PinInitialState(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	bg := r.Spawn("spawned", 0, nil)
	if bg.Kind != "bash" {
		t.Errorf("Spawn Kind = %q, want bash (monitor is the only other kind)", bg.Kind)
	}
	fg := r.RegisterForeground("fg", "desc", nil)
	if fg.Status != JobRunning {
		t.Errorf("RegisterForeground Status = %q, want running", fg.Status)
	}
	if fg.StartTime.IsZero() {
		t.Error("RegisterForeground StartTime is zero — panel StartedMs would read 0")
	}
}

// TestKillAndComplete_MarkJobNotified: Kill and Complete both mark the job
// notified so no later notification duplicates the result the tool call
// already returned. MarkNotified reports "newly marked" and must say no.
func TestKillAndComplete_MarkJobNotified(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	killed := r.Spawn("to kill", 0, nil)
	if err := r.Kill(killed.ID); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if r.MarkNotified(killed.ID) {
		t.Error("Kill must mark the job notified — MarkNotified reports true only for newly-marked jobs")
	}

	completed := r.Spawn("to complete", 0, nil)
	completed.Complete(0, false, nil)
	if r.MarkNotified(completed.ID) {
		t.Error("Complete must mark the job notified")
	}

	fresh := r.Spawn("fresh", 0, nil)
	if !r.MarkNotified(fresh.ID) {
		t.Error("fresh job should be newly markable")
	}
	if r.MarkNotified(fresh.ID) {
		t.Error("second MarkNotified on the same job must return false")
	}
}

// TestKill_ClearsStallCancel: after cancelling the watchdog Kill nils the
// handle — a stale cancelStall would be re-invoked by any later terminal
// transition on the same job.
func TestKill_ClearsStallCancel(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.Spawn("cmd", 0, nil)
	job.SetStallCancel(func() {})
	if err := r.Kill(job.ID); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	job.mu.Lock()
	stale := job.cancelStall
	job.mu.Unlock()
	if stale != nil {
		t.Error("Kill must nil out cancelStall after cancelling it")
	}
}

// TestKillAndComplete_StampEndTime: terminal transitions stamp EndTime —
// duration reporting reads it.
func TestKillAndComplete_StampEndTime(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	killed := r.Spawn("k", 0, nil)
	if err := r.Kill(killed.ID); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if killed.EndTime.IsZero() {
		t.Error("Kill must stamp EndTime")
	}

	completed := &BackgroundJob{Status: JobRunning, done: make(chan struct{})}
	completed.Complete(0, false, nil)
	if completed.EndTime.IsZero() {
		t.Error("Complete must stamp EndTime")
	}
}

// TestBackground_GuardPathReleasesJobLock: rejecting an already-backgrounded
// job must still release job.mu — the next registry operation on that job
// would deadlock otherwise.
func TestBackground_GuardPathReleasesJobLock(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.Spawn("already bg", 0, nil) // Spawn marks backgrounded
	if r.Background(job.ID) {
		t.Error("Background on already-backgrounded job should return false")
	}
	if !job.mu.TryLock() {
		t.Error("guard-path return must release job.mu")
	} else {
		job.mu.Unlock()
	}
}

// TestBackground_SuccessPathReleasesJobLock mirrors the guard-path test for
// the transition path.
func TestBackground_SuccessPathReleasesJobLock(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.RegisterForeground("fg", "", nil) // nil output: watchdog start is a no-op
	if !r.Background(job.ID) {
		t.Fatal("Background should transition the foreground job")
	}
	if !job.mu.TryLock() {
		t.Error("success path must release job.mu before starting the watchdog")
	} else {
		job.mu.Unlock()
	}
}

// TestBackground_StartsStallWatchdog: transitioning to background arms the
// stall watchdog — without it a prompt-blocked job never surfaces.
func TestBackground_StartsStallWatchdog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewBashRegistry()
		out := NewStreamingOutput(nil)
		mustWriteStream(t, out, []byte("[sudo] password for user:"))
		ch := make(chan JobNotification, 1)
		r.OnNotify = func(n JobNotification) {
			select {
			case ch <- n:
			default:
			}
		}
		fg := r.RegisterForeground("sudo cmd", "desc", out)
		if !r.Background(fg.ID) {
			t.Fatal("Background should transition the foreground job")
		}

		time.Sleep(stallThreshold + stallCheckInterval + time.Second)
		select {
		case n := <-ch:
			if !n.IsStall {
				t.Errorf("notification should be a stall, got %+v", n)
			}
		default:
			t.Fatal("Background() must start the stall watchdog — no stall notification fired")
		}
	})
}

// TestHasForegroundTasks_ReleasesJobLocks: the scan must leave every job's
// mutex free.
func TestHasForegroundTasks_ReleasesJobLocks(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	j1 := r.RegisterForeground("a", "", nil)
	j2 := r.RegisterForeground("b", "", nil)
	r.HasForegroundTasks()
	for _, j := range []*BackgroundJob{j1, j2} {
		if !j.mu.TryLock() {
			t.Errorf("HasForegroundTasks must release %s's lock", j.ID)
		} else {
			j.mu.Unlock()
		}
	}
}

// TestUnregisterForeground_ReleasesJobLock: the unregister path unlocks the
// job before deciding; it must also release it before returning.
func TestUnregisterForeground_ReleasesJobLock(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.RegisterForeground("fg", "", nil)
	r.UnregisterForeground(job.ID)
	if !job.mu.TryLock() {
		t.Error("UnregisterForeground must release job.mu before returning")
	} else {
		job.mu.Unlock()
	}
}

// TestKill_NotRunningPathReleasesJobLock: rejecting a non-running job must
// release job.mu.
func TestKill_NotRunningPathReleasesJobLock(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.Spawn("done", 0, nil)
	job.Complete(0, false, nil)
	if err := r.Kill(job.ID); err == nil {
		t.Error("Kill on completed job should fail")
	}
	if !job.mu.TryLock() {
		t.Error("Kill's not-running path must release job.mu")
	} else {
		job.mu.Unlock()
	}
}

// TestComplete_AlreadyTerminalReleasesJobLock: the terminal early-return
// must release job.mu.
func TestComplete_AlreadyTerminalReleasesJobLock(t *testing.T) {
	t.Parallel()
	job := &BackgroundJob{Status: JobRunning, done: make(chan struct{})}
	job.Complete(0, false, nil)
	job.Complete(1, false, nil) // terminal early-return path
	if !job.mu.TryLock() {
		t.Error("Complete's terminal early-return must release job.mu")
	} else {
		job.mu.Unlock()
	}
}

// TestStallCallback_SkipPathReleasesLock: when the watchdog fires on an
// already-notified job it bails under the lock — the unlock on that path is
// the only thing keeping later Kill/Complete calls from deadlocking.
func TestStallCallback_SkipPathReleasesLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := NewStreamingOutput(nil)
		mustWriteStream(t, output, []byte("[sudo] password for user:"))
		job := &BackgroundJob{
			Output:   output,
			Kind:     "bash",
			ID:       "bg-skip",
			Notified: true,
			onNotify: func(JobNotification) {},
		}
		job.startStallWatchdog()
		time.Sleep(stallThreshold + stallCheckInterval + time.Second)
		if !job.mu.TryLock() {
			t.Error("stall callback's already-notified path must release job.mu")
		} else {
			job.mu.Unlock()
		}
		job.cancelStall()
	})
}

// TestStallCallback_ReleasesLockAfterNotification: receiving the
// notification means the callback passed its unlock — the mutex must be free
// by then.
func TestStallCallback_ReleasesLockAfterNotification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := NewStreamingOutput(nil)
		mustWriteStream(t, output, []byte("[sudo] password for user:"))
		ch := make(chan JobNotification, 1)
		job := &BackgroundJob{
			Output:  output,
			Kind:    "bash",
			ID:      "bg-fire",
			Command: "cmd",
			onNotify: func(n JobNotification) {
				select {
				case ch <- n:
				default:
				}
			},
		}
		job.startStallWatchdog()
		time.Sleep(stallThreshold + stallCheckInterval + time.Second)
		select {
		case <-ch: // onNotify runs after the callback's unlock
		default:
			t.Fatal("stall notification did not fire")
		}
		if !job.mu.TryLock() {
			t.Error("stall callback must release job.mu after marking Notified")
		} else {
			job.mu.Unlock()
		}
		job.cancelStall()
	})
}

// TestStallNotification_PreventsCompletionDoubleNotify: once the stall
// notification went out, Complete must not send a second one.
func TestStallNotification_PreventsCompletionDoubleNotify(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := NewStreamingOutput(nil)
		mustWriteStream(t, output, []byte("[sudo] password for user:"))
		ch := make(chan JobNotification, 2)
		job := &BackgroundJob{
			Output:  output,
			Kind:    "bash",
			ID:      "bg-once",
			Command: "cmd",
			done:    make(chan struct{}),
			onNotify: func(n JobNotification) {
				ch <- n
			},
		}
		job.startStallWatchdog()
		time.Sleep(stallThreshold + stallCheckInterval + time.Second)
		select {
		case <-ch:
		default:
			t.Fatal("stall notification did not fire")
		}
		job.Complete(0, false, nil)
		select {
		case n := <-ch:
			t.Errorf("completion notification must be suppressed after a stall notification, got %+v", n)
		default:
		}
	})
}

// TestStallNotification_CarriesRoutingFields: the stall notification carries
// the tool-use id for message correlation, the output file path for lazy
// reads, and the tail for the prompt hint.
func TestStallNotification_CarriesRoutingFields(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := NewStreamingOutput(nil)
		mustWriteStream(t, output, []byte("[sudo] password for user:"))
		ch := make(chan JobNotification, 1)
		job := &BackgroundJob{
			Output:     output,
			Kind:       "bash",
			ID:         "bg-route",
			Command:    "cmd",
			ToolUseID:  "tu-route",
			OutputPath: "/tmp/route-out.txt",
			onNotify: func(n JobNotification) {
				select {
				case ch <- n:
				default:
				}
			},
		}
		job.startStallWatchdog()
		time.Sleep(stallThreshold + stallCheckInterval + time.Second)
		var n JobNotification
		select {
		case n = <-ch:
		default:
			t.Fatal("stall notification did not fire")
		}
		if n.ToolUseID != "tu-route" {
			t.Errorf("notification ToolUseID = %q, want tu-route", n.ToolUseID)
		}
		if n.OutputFile != "/tmp/route-out.txt" {
			t.Errorf("notification OutputFile = %q, want /tmp/route-out.txt", n.OutputFile)
		}
		if !contains(n.Tail, "[sudo] password for user:") {
			t.Errorf("notification Tail = %q, want the prompt line", n.Tail)
		}
	})
}

// evictionLogCapture records only CleanupCompleted's eviction summary lines;
// foreign tests' registries log different ids, which the caller filters on.
type evictionLogCapture struct {
	mu    sync.Mutex
	lines []string
}

func (h *evictionLogCapture) Enabled(context.Context, slog.Level) bool { return true }

func (h *evictionLogCapture) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "bash: cleaned up completed jobs" {
		return nil
	}
	var sb strings.Builder
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&sb, " %s=%v", a.Key, a.Value)
		return true
	})
	h.mu.Lock()
	h.lines = append(h.lines, strings.TrimSpace(sb.String()))
	h.mu.Unlock()
	return nil
}

func (h *evictionLogCapture) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *evictionLogCapture) WithGroup(string) slog.Handler      { return h }

// TestCleanupCompleted_EvictionLogging: the eviction summary must appear
// exactly when at least one job was evicted — operators rely on it to spot
// runaway registries, and an unconditional line would drown real signals.
// Not parallel: swaps the default logger.
func TestCleanupCompleted_EvictionLogging(t *testing.T) {
	h := &evictionLogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	defer slog.SetDefault(prev)

	reg := NewBashRegistry()
	// Seed fillers so the evicted id is not bg-1: parallel tests with fresh
	// registries also log bg-1, and filtering is by id.
	for range 25 {
		reg.Spawn("filler", 0, nil)
	}
	reg.CleanupCompleted()
	h.mu.Lock()
	before := len(h.lines)
	h.mu.Unlock()
	if before != 0 {
		t.Fatalf("cleanup with nothing evictable logged %d lines, want 0: %v", before, h.lines)
	}

	expired := reg.Spawn("done", 0, nil)
	expired.Complete(0, false, nil)
	expired.mu.Lock()
	expired.evictAfter = time.Now().Add(-time.Second) // REAL-TIME: eviction timing
	expired.mu.Unlock()
	reg.CleanupCompleted()

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.lines) != 1 {
		t.Fatalf("eviction log lines = %d, want 1: %v", len(h.lines), h.lines)
	}
	if !contains(h.lines[0], "count=1") {
		t.Errorf("log attrs = %q, want count=1", h.lines[0])
	}
	if !contains(h.lines[0], expired.ID) {
		t.Errorf("log attrs = %q, want the evicted id %q", h.lines[0], expired.ID)
	}
}

// TestBashRegistry_RegistryMethodsSerialiseMap: every registry
// method holds r.mu across its map/nextID access — dropping it lets
// concurrent registrations produce duplicate ids or corrupt the map
// (runtime fatal), which CI would surface intermittently.
func TestBashRegistry_RegistryMethodsSerialiseMap(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	const writers, spawnsEach = 4, 12000
	const fgEach = 3000
	const unregEach, removeEach = 3000, 4000
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			for range spawnsEach {
				r.Spawn("c", 0, nil)
			}
		})
	}
	wg.Go(func() {
		for range fgEach {
			r.RegisterForeground("c", "d", nil)
		}
	})
	wg.Go(func() {
		for range unregEach {
			j := r.RegisterForeground("c", "d", nil)
			r.UnregisterForeground(j.ID)
		}
	})
	wg.Go(func() {
		for range removeEach {
			j := r.Spawn("c", 0, nil)
			r.Remove(j.ID)
		}
	})
	for range 2 {
		wg.Go(func() {
			for range 120 {
				r.List()
				r.HasForegroundTasks()
				r.CleanupCompleted()
			}
		})
		wg.Go(func() {
			for range 20000 {
				_, _ = r.Get("bg-1")
			}
		})
	}
	wg.Wait()

	const want = writers*spawnsEach + fgEach
	jobs := r.List()
	if len(jobs) != want {
		t.Errorf("List() = %d jobs, want %d — the registry map lost entries", len(jobs), want)
	}
	seen := make(map[string]struct{}, len(jobs))
	for _, j := range jobs {
		if _, dup := seen[j.ID]; dup {
			t.Fatalf("duplicate job id %q — nextID increments are no longer serialised", j.ID)
		}
		seen[j.ID] = struct{}{}
	}
}

// ---------------------------------------------------------------------------
// Job lifecycle event emission (registry-level OnJobEvent)
// ---------------------------------------------------------------------------

// jobEventRecorder captures emissions and notifications in one ordered log so
// tests can pin the emit-before-notify ordering alongside the shell contents.
type jobEventRecorder struct {
	mu    sync.Mutex
	log   []string
	kinds map[string]types.JobEvent
}

func (r *jobEventRecorder) onJobEvent(et types.QueryEventType, ev types.JobEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, "emit:"+string(et))
	if r.kinds == nil {
		r.kinds = make(map[string]types.JobEvent)
	}
	r.kinds[string(et)] = ev
}

func (r *jobEventRecorder) onNotify(n JobNotification) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, "notify:"+n.Status)
}

func (r *jobEventRecorder) events() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.log...)
}

func (r *jobEventRecorder) shell(et types.QueryEventType) (types.JobEvent, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ev, ok := r.kinds[string(et)]
	return ev, ok
}

// TestSpawn_EmitsJobStarted: registration emits job_started synchronously
// with the full row shell; a registry without an emitter is unaffected.
func TestSpawn_EmitsJobStarted(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	rec := &jobEventRecorder{}
	r.OnJobEvent = rec.onJobEvent

	job := r.Spawn("echo hi", 0, nil)

	ev, ok := rec.shell(types.EventJobStarted)
	if !ok {
		t.Fatal("Spawn emitted no job_started event")
	}
	if ev.ID != job.ID {
		t.Errorf("job_started ID = %q, want %q", ev.ID, job.ID)
	}
	if ev.Kind != "bash" {
		t.Errorf("job_started Kind = %q, want bash", ev.Kind)
	}
	if ev.Status != "running" {
		t.Errorf("job_started Status = %q, want running", ev.Status)
	}
	if ev.Command != "echo hi" {
		t.Errorf("job_started Command = %q, want echo hi", ev.Command)
	}
	if ev.StartedMs <= 0 {
		t.Errorf("job_started StartedMs = %d, want > 0", ev.StartedMs)
	}
	if ev.ExitCode != 0 {
		t.Errorf("job_started ExitCode = %d, want 0 (started carries no exit code)", ev.ExitCode)
	}

	// Nil emitter: registration must not panic and must not emit.
	NewBashRegistry().Spawn("no emitter", 0, nil)
}

// capturedJobEvent preserves emission order across concurrent writers.
type capturedJobEvent struct {
	et types.QueryEventType
	ev types.JobEvent
}

type jobEventLog struct {
	mu   sync.Mutex
	logs []capturedJobEvent
}

func (l *jobEventLog) onJobEvent(et types.QueryEventType, ev types.JobEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.logs = append(l.logs, capturedJobEvent{et: et, ev: ev})
}

func (l *jobEventLog) snapshot() []capturedJobEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]capturedJobEvent(nil), l.logs...)
}

// TestBackgroundJob_EmitOutputDelta: Spawn wires the output's progress
// callback onto the job-event line as EventToolOutputDelta snapshots —
// ordered captures from Write/ReplaceLastLine/FinalUpdate, plus the
// empty-window gate (len(u.Lines) == 0 emits nothing).
func TestBackgroundJob_EmitOutputDelta(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	caplog := &jobEventLog{}
	r.OnJobEvent = caplog.onJobEvent

	job := r.Spawn("cmd", 0, NewStreamingOutput(nil))

	logs := caplog.snapshot()
	if len(logs) != 1 || logs[0].et != types.EventJobStarted {
		t.Fatalf("first capture = %+v, want exactly one job_started", logs)
	}

	if _, err := job.Output.Write([]byte("a\nb\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	logs = caplog.snapshot()
	if len(logs) != 2 || logs[1].et != types.EventToolOutputDelta {
		t.Fatalf("captures after Write = %+v, want a tool_output_delta", logs)
	}
	if logs[1].ev.ID != job.ID || logs[1].ev.Kind != "bash" {
		t.Errorf("delta event = {%q %q}, want {%q bash}", logs[1].ev.ID, logs[1].ev.Kind, job.ID)
	}
	if logs[1].ev.Tail != "a\nb" {
		t.Errorf("delta tail = %q, want %q (window join, no trailing newline)", logs[1].ev.Tail, "a\nb")
	}

	job.Output.ReplaceLastLine("b2")
	logs = caplog.snapshot()
	if len(logs) != 3 || logs[2].ev.Tail != "a\nb2" {
		t.Fatalf("captures after ReplaceLastLine(b2) = %+v, want tail %q", logs, "a\nb2")
	}

	// Clearing lines one at a time: window [a b2] -> [a] still emits...
	job.Output.ReplaceLastLine("")
	logs = caplog.snapshot()
	if len(logs) != 4 || logs[3].ev.Tail != "a" {
		t.Fatalf("captures after first clear = %+v, want tail %q", logs, "a")
	}
	// ...but the empty window (one-line window cleared) must emit nothing.
	job.Output.ReplaceLastLine("")
	logs = caplog.snapshot()
	if len(logs) != 4 {
		t.Fatalf("empty window emitted %d captures, want the count frozen at 4", len(logs))
	}

	// FinalUpdate replays the current window as the closing snapshot.
	if _, err := job.Output.Write([]byte("z\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	logs = caplog.snapshot()
	if len(logs) != 5 || logs[4].ev.Tail != "z" {
		t.Fatalf("captures after second Write = %+v, want tail %q", logs, "z")
	}
	job.Output.FinalUpdate()
	logs = caplog.snapshot()
	if len(logs) != 6 || logs[5].et != types.EventToolOutputDelta || logs[5].ev.Tail != "z" {
		t.Fatalf("captures after FinalUpdate = %+v, want one delta with tail %q", logs, "z")
	}
	// FinalUpdate on an empty window (the cleared case above) is already
	// proven silent by the frozen count at 4.
}

// TestBackgroundJob_EmitOutputDelta_NoEmitterNoPanic: a registry without
// OnJobEvent must tolerate the full write path without panicking, and a nil
// receiver must be a no-op (the adapter is a bare method value).
func TestBackgroundJob_EmitOutputDelta_NoEmitterNoPanic(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	job := r.Spawn("cmd", 0, NewStreamingOutput(nil))
	if _, err := job.Output.Write([]byte("a\nb\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	job.Output.FinalUpdate()

	var nilJob *BackgroundJob
	nilJob.emitOutputDelta(StreamingUpdate{Lines: []string{"x"}})
}

// TestBackgroundJob_EmitOutputDelta_NilOutputNoPanic: Spawn with a nil
// output (the wiring-probe shape) must not panic on the wiring.
func TestBackgroundJob_EmitOutputDelta_NilOutputNoPanic(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	r.OnJobEvent = func(types.QueryEventType, types.JobEvent) {}
	if job := r.Spawn("cmd", 0, nil); job.Output != nil {
		t.Fatal("Spawn must store the nil output untouched")
	}
}

// TestTransitionToBackground_SwitchesProgressToJobLine: after the
// transition, output progress flows to the job-event line and the old
// foreground callback is never invoked.
func TestTransitionToBackground_SwitchesProgressToJobLine(t *testing.T) {
	t.Parallel()
	var fgMu sync.Mutex
	fgCalls := 0
	foregroundRecorder := func(StreamingUpdate) {
		fgMu.Lock()
		defer fgMu.Unlock()
		fgCalls++
	}
	s := NewStreamingOutput(foregroundRecorder)

	r := NewBashRegistry()
	caplog := &jobEventLog{}
	r.OnJobEvent = caplog.onJobEvent

	res, err := transitionToBackground(r, "cmd", 1, s, Input{}, t.TempDir(), func(*BackgroundJob) {}, nil)
	if err != nil {
		t.Fatalf("transitionToBackground: %v", err)
	}

	if _, err := s.Write([]byte("x\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	fgMu.Lock()
	gotFg := fgCalls
	fgMu.Unlock()
	if gotFg != 0 {
		t.Errorf("foreground progress called %d times after transition, want 0", gotFg)
	}

	wantID := res.Data.(*Output).BackgroundJobID
	logs := caplog.snapshot()
	found := false
	for _, l := range logs {
		if l.et == types.EventToolOutputDelta && l.ev.ID == wantID && l.ev.Tail == "x" {
			found = true
		}
	}
	if !found {
		t.Errorf("no job-line delta {id=%s tail=x} in captures %+v", wantID, logs)
	}

	// Cancel the stall watchdog started by the transition (goleak).
	for _, j := range r.List() {
		j.Complete(0, false, nil)
	}
}

// TestComplete_EmitsJobTerminated covers both completion statuses: the
// terminated event carries the real exit code and fires BEFORE the
// completion notification (a notification can kick the parent's idle path,
// whose events must never overtake job_terminated).
func TestComplete_EmitsJobTerminated(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		exitCode    int
		interrupted bool
		wantStatus  string
	}{
		{"completed", 0, false, "completed"},
		{"failed", 1, true, "failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := NewBashRegistry()
			rec := &jobEventRecorder{}
			r.OnNotify = rec.onNotify
			r.OnJobEvent = rec.onJobEvent
			job := r.Spawn("cmd "+tc.name, 0, nil)

			job.Complete(tc.exitCode, tc.interrupted, nil)

			ev, ok := rec.shell(types.EventJobTerminated)
			if !ok {
				t.Fatalf("%s: Complete emitted no job_terminated event", tc.name)
			}
			if ev.ID != job.ID || ev.Kind != "bash" {
				t.Errorf("%s: shell = {id:%s kind:%s}, want {%s bash}", tc.name, ev.ID, ev.Kind, job.ID)
			}
			if ev.Status != tc.wantStatus {
				t.Errorf("%s: shell Status = %q, want %q", tc.name, ev.Status, tc.wantStatus)
			}
			if ev.ExitCode != tc.exitCode {
				t.Errorf("%s: shell ExitCode = %d, want %d", tc.name, ev.ExitCode, tc.exitCode)
			}
			if ev.StartedMs <= 0 {
				t.Errorf("%s: shell StartedMs = %d, want > 0", tc.name, ev.StartedMs)
			}
			want := []string{"emit:job_started", "emit:job_terminated", "notify:" + tc.wantStatus}
			if got := rec.events(); !equalStrings(got, want) {
				t.Errorf("%s: ordered log = %v, want %v (emit must precede notify)", tc.name, got, want)
			}
		})
	}
}

// TestKill_EmitsJobTerminated: Kill emits killed/137 before the killed
// notification; both reach their callbacks exactly once.
func TestKill_EmitsJobTerminated(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	rec := &jobEventRecorder{}
	r.OnNotify = rec.onNotify
	r.OnJobEvent = rec.onJobEvent
	job := r.Spawn("sleep 60", 0, nil)

	if err := r.Kill(job.ID); err != nil {
		t.Fatalf("Kill: %v", err)
	}

	ev, ok := rec.shell(types.EventJobTerminated)
	if !ok {
		t.Fatal("Kill emitted no job_terminated event")
	}
	if ev.Status != "killed" || ev.ExitCode != 137 {
		t.Errorf("shell = {status:%s exit:%d}, want {killed 137}", ev.Status, ev.ExitCode)
	}
	if ev.ID != job.ID || ev.Kind != "bash" {
		t.Errorf("shell = {id:%s kind:%s}, want {%s bash}", ev.ID, ev.Kind, job.ID)
	}
	want := []string{"emit:job_started", "emit:job_terminated", "notify:killed"}
	if got := rec.events(); !equalStrings(got, want) {
		t.Errorf("ordered log = %v, want %v (emit must precede notify)", got, want)
	}
}

// TestComplete_TerminalEarlyReturnNoEmit: the already-terminal guard must
// also suppress a second event — one transition, one terminated emission.
func TestComplete_TerminalEarlyReturnNoEmit(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	rec := &jobEventRecorder{}
	r.OnJobEvent = rec.onJobEvent
	job := r.Spawn("once only", 0, nil)

	job.Complete(0, false, nil)
	job.Complete(1, false, nil)

	log := rec.events()
	want := []string{"emit:job_started", "emit:job_terminated"}
	if !equalStrings(log, want) {
		t.Errorf("emissions = %v, want %v (one started + one terminated)", log, want)
	}
	ev, _ := rec.shell(types.EventJobTerminated)
	if ev.Status != "completed" {
		t.Errorf("shell Status = %q, want completed (first transition wins)", ev.Status)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// The reason must survive each ctx shape verbatim: it is the only phrasing
// the notification carries for a daemon-caused kill.
func TestInterruptReasonFrom_Contexts(t *testing.T) {
	t.Parallel()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	deadlineCtx, cancelD := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancelD()
	<-deadlineCtx.Done() // DeadlineExceeded

	started := time.Unix(1000, 0)
	cases := []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"nil ctx", nil, "interrupted"},
		{"canceled", canceled, "interrupted by user"},
		{"deadline", deadlineCtx, "timed out"}, // started below the epoch deadline keeps the bare form
		{"live ctx", context.Background(), "interrupted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The shared `started` (epoch+1000) sits after the Unix-0
			// deadline, so pass a zero start there: the budget form is
			// covered separately with a positive budget.
			st := started
			if tc.name == "deadline" {
				st = time.Time{}
			}
			if got := interruptReasonFrom(tc.ctx, st); got != tc.want {
				t.Errorf("interruptReasonFrom(%s) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

// A deadline past the start yields the budget in seconds; a zero start
// keeps the bare phrasing.
func TestInterruptReasonFrom_DeadlineBudget(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(1000, 0))
	defer cancel()
	<-ctx.Done()
	if got := interruptReasonFrom(ctx, time.Unix(700, 0)); got != "timed out after 300s" {
		t.Errorf("budget form = %q, want timed out after 300s", got)
	}
	if got := interruptReasonFrom(ctx, time.Time{}); got != "timed out" {
		t.Errorf("zero start = %q, want timed out", got)
	}
}

// A job that completes normally carries no reason: the failed-with-code
// phrasing stays reachable for explained failures.
func TestBackgroundJob_Complete_UninterruptedHasNoReason(t *testing.T) {
	t.Parallel()
	job := &BackgroundJob{Status: JobRunning, done: make(chan struct{})}
	job.Complete(1, false, context.Background())
	if job.InterruptReason != "" {
		t.Errorf("InterruptReason = %q, want empty for a plain failure", job.InterruptReason)
	}
}

// A run_background command that outlives its timeout must be named as such:
// the notification says who killed it, not a bare SIGKILL attribution.
func TestSpawnBackground_TimeoutNotificationNamesTheTimeout(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	notify := make(chan JobNotification, 1)
	in := Input{Command: "sleep 5", Description: "slow", RunInBackground: true}
	_, err := spawnBackground(in, t.TempDir(), 50*time.Millisecond, r, nil, func(n JobNotification) {
		notify <- n
	})
	if err != nil {
		t.Fatalf("spawnBackground: %v", err)
	}
	var got JobNotification
	select {
	case got = <-notify:
	case <-time.After(10 * time.Second):
		t.Fatal("no notification arrived")
	}
	if !contains(got.Summary, "timed out after") {
		t.Errorf("Summary = %q, want a timeout attribution", got.Summary)
	}
	if contains(got.Summary, "SIGKILL") {
		t.Errorf("Summary = %q, our own timeout is not an external kill", got.Summary)
	}
}

// The agent's Job-tool stop is not the user's act: the summary names the
// interrupt without pinning it on the user.
func TestBashRegistry_Kill_AgentStopNotBlamedOnUser(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	var gotNotify JobNotification
	r.OnNotify = func(n JobNotification) { gotNotify = n }
	job := r.Spawn("sleep 60", 0, NewStreamingOutput(nil))
	if err := r.Kill(job.ID); err != nil {
		t.Fatalf("Kill() error: %v", err)
	}
	if !contains(gotNotify.Summary, "was interrupted") {
		t.Errorf("Summary = %q, want was interrupted", gotNotify.Summary)
	}
	if contains(gotNotify.Summary, "by user") {
		t.Errorf("Summary = %q, an agent stop must not blame the user", gotNotify.Summary)
	}
}

// The adapter is MultiRegistry's front door for user stops: the summary
// must name the user and a miss must translate to job.ErrNotFound.
func TestJobInfoAdapter_KillByUser(t *testing.T) {
	t.Parallel()
	r := NewBashRegistry()
	var gotNotify JobNotification
	r.OnNotify = func(n JobNotification) { gotNotify = n }
	bg := r.Spawn("sleep 60", 0, nil)
	adapter := &JobInfoAdapter{reg: r}

	if err := adapter.KillByUser(bg.ID); err != nil {
		t.Fatalf("KillByUser: %v", err)
	}
	if !contains(gotNotify.Summary, "was interrupted by user") {
		t.Errorf("Summary = %q, want was interrupted by user", gotNotify.Summary)
	}
	err := adapter.KillByUser("bg-nope")
	if !errors.Is(err, job.ErrNotFound) {
		t.Errorf("KillByUser on a miss = %v, want job.ErrNotFound", err)
	}
}
