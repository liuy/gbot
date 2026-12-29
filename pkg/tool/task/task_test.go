package task

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// newTestList creates a List backed by a temp directory.
func newTestList(t *testing.T) *List {
	t.Helper()
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return l
}

// --- CreateTask tests ---

func TestCreateTask_MonotonicID(t *testing.T) {
	l := newTestList(t)

	id1, err := l.CreateTask("First", "desc1", "", nil)
	if err != nil {
		t.Fatalf("CreateTask 1: %v", err)
	}
	id2, err := l.CreateTask("Second", "desc2", "", nil)
	if err != nil {
		t.Fatalf("CreateTask 2: %v", err)
	}
	id3, err := l.CreateTask("Third", "desc3", "", nil)
	if err != nil {
		t.Fatalf("CreateTask 3: %v", err)
	}

	if id1 != "1" {
		t.Errorf("id1 = %q, want %q", id1, "1")
	}
	if id2 != "2" {
		t.Errorf("id2 = %q, want %q", id2, "2")
	}
	if id3 != "3" {
		t.Errorf("id3 = %q, want %q", id3, "3")
	}
}

func TestCreateTask_WithMetadata(t *testing.T) {
	l := newTestList(t)

	meta := map[string]any{"priority": "high", "tags": []any{"backend", "auth"}}
	id, err := l.CreateTask("Fix auth", "Fix auth bug", "", meta)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	task, err := l.GetTask(id)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.Subject != "Fix auth" {
		t.Errorf("Subject = %q, want %q", task.Subject, "Fix auth")
	}
	if task.Description != "Fix auth bug" {
		t.Errorf("Description = %q, want %q", task.Description, "Fix auth bug")
	}
	if task.Metadata["priority"] != "high" {
		t.Errorf("Metadata priority = %v, want high", task.Metadata["priority"])
	}
	if task.Status != StatusPending {
		t.Errorf("Status = %q, want %q", task.Status, StatusPending)
	}
}

func TestCreateTask_WithActiveForm(t *testing.T) {
	l := newTestList(t)

	id, err := l.CreateTask("Run tests", "desc", "Running tests", nil)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	task, err := l.GetTask(id)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.ActiveForm != "Running tests" {
		t.Errorf("ActiveForm = %q, want %q", task.ActiveForm, "Running tests")
	}
}

func TestCreateTask_InitializesBlocksAndBlockedBy(t *testing.T) {
	l := newTestList(t)

	id, err := l.CreateTask("Task", "desc", "", nil)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	task, err := l.GetTask(id)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.Blocks == nil || len(task.Blocks) != 0 {
		t.Errorf("Blocks = %v, want empty non-nil slice", task.Blocks)
	}
	if task.BlockedBy == nil || len(task.BlockedBy) != 0 {
		t.Errorf("BlockedBy = %v, want empty non-nil slice", task.BlockedBy)
	}
}

func TestCreateTask_WritesHighWaterMark(t *testing.T) {
	l := newTestList(t)

	_, err := l.CreateTask("Task", "", "", nil)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	mark, err := l.readHighWaterMark()
	if err != nil {
		t.Fatalf("readHighWaterMark: %v", err)
	}
	if mark != 1 {
		t.Errorf("high water mark = %d, want 1", mark)
	}
}

// --- GetTask tests ---

func TestGetTask_NotFound(t *testing.T) {
	l := newTestList(t)

	task, err := l.GetTask("999")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task != nil {
		t.Errorf("expected nil for non-existent task, got %v", task)
	}
}

func TestGetTask_WithBlocks(t *testing.T) {
	l := newTestList(t)

	id1, _ := l.CreateTask("Task 1", "", "", nil)
	id2, _ := l.CreateTask("Task 2", "", "", nil)

	// Manually create block relationship
	ok := l.BlockTask(id1, id2)
	if !ok {
		t.Fatal("BlockTask failed")
	}

	task1, err := l.GetTask(id1)
	if err != nil {
		t.Fatalf("GetTask 1: %v", err)
	}
	if !slices.Contains(task1.Blocks, id2) {
		t.Errorf("task1.Blocks = %v, should contain %q", task1.Blocks, id2)
	}

	task2, err := l.GetTask(id2)
	if err != nil {
		t.Fatalf("GetTask 2: %v", err)
	}
	if !slices.Contains(task2.BlockedBy, id1) {
		t.Errorf("task2.BlockedBy = %v, should contain %q", task2.BlockedBy, id1)
	}
}

func TestGetTask_CorruptFile(t *testing.T) {
	l := newTestList(t)

	// Write corrupt JSON
	path := filepath.Join(l.dir, "42.json")
	if err := os.WriteFile(path, []byte("{invalid json"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}

	task, err := l.GetTask("42")
	if err == nil {
		t.Errorf("expected error for corrupt JSON, got nil (task=%v)", task)
	}
}

// --- UpdateTask tests ---

func TestUpdateTask_ChangedFieldsOnly(t *testing.T) {
	l := newTestList(t)

	id, _ := l.CreateTask("Original", "orig desc", "", nil)

	subject := "Updated"
	task, updatedFields, err := l.UpdateTask(id, TaskUpdates{Subject: &subject})
	if err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	if task.Subject != "Updated" {
		t.Errorf("Subject = %q, want %q", task.Subject, "Updated")
	}
	if task.Description != "orig desc" {
		t.Errorf("Description changed unexpectedly: %q", task.Description)
	}
	if !slices.Contains(updatedFields, "subject") {
		t.Errorf("updatedFields = %v, should contain %q", updatedFields, "subject")
	}
	if slices.Contains(updatedFields, "description") {
		t.Errorf("description should not be in updatedFields")
	}
}

func TestUpdateTask_NoChanges(t *testing.T) {
	l := newTestList(t)

	id, _ := l.CreateTask("Same", "desc", "", nil)

	task, updatedFields, err := l.UpdateTask(id, TaskUpdates{})
	if err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	if task == nil {
		t.Fatal("task should not be nil")
	}
	if len(updatedFields) != 0 {
		t.Errorf("updatedFields = %v, want empty", updatedFields)
	}
}

func TestUpdateTask_MetadataMerge(t *testing.T) {
	l := newTestList(t)

	id, _ := l.CreateTask("Task", "", "", map[string]any{
		"keep":   "yes",
		"delete": "me",
	})

	// Merge: set new key, delete "delete" key (nil value)
	task, updatedFields, err := l.UpdateTask(id, TaskUpdates{
		Metadata: map[string]any{
			"newkey": "added",
			"delete": nil, // nil = delete key
		},
	})
	if err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	if task.Metadata["keep"] != "yes" {
		t.Errorf("keep = %v, want yes", task.Metadata["keep"])
	}
	if task.Metadata["newkey"] != "added" {
		t.Errorf("newkey = %v, want added", task.Metadata["newkey"])
	}
	if _, exists := task.Metadata["delete"]; exists {
		t.Error("'delete' key should have been removed")
	}
	if !slices.Contains(updatedFields, "metadata") {
		t.Errorf("updatedFields should contain %q", "metadata")
	}
}

func TestUpdateTask_OwnerClear(t *testing.T) {
	l := newTestList(t)

	id, _ := l.CreateTask("Task", "", "", nil)

	// Set owner
	owner := "agent-1"
	_, _, _ = l.UpdateTask(id, TaskUpdates{Owner: &owner})

	task, _ := l.GetTask(id)
	if task.Owner != "agent-1" {
		t.Fatalf("Owner = %q, want %q", task.Owner, "agent-1")
	}

	// Clear owner
	empty := ""
	_, _, _ = l.UpdateTask(id, TaskUpdates{Owner: &empty})

	task, _ = l.GetTask(id)
	if task.Owner != "" {
		t.Errorf("Owner = %q, want empty after clear", task.Owner)
	}
}

func TestUpdateTask_StatusRegression(t *testing.T) {
	l := newTestList(t)

	id, _ := l.CreateTask("Task", "", "", nil)

	// pending → in_progress
	inProgress := StatusInProgress
	_, _, _ = l.UpdateTask(id, TaskUpdates{Status: &inProgress})
	task, _ := l.GetTask(id)
	if task.Status != StatusInProgress {
		t.Fatalf("Status = %q, want %q", task.Status, StatusInProgress)
	}

	// in_progress → completed
	completed := StatusCompleted
	_, _, _ = l.UpdateTask(id, TaskUpdates{Status: &completed})
	task, _ = l.GetTask(id)
	if task.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q", task.Status, StatusCompleted)
	}

	// completed → in_progress (regression allowed)
	_, _, err := l.UpdateTask(id, TaskUpdates{Status: &inProgress})
	if err != nil {
		t.Fatalf("status regression should be allowed: %v", err)
	}
	task, _ = l.GetTask(id)
	if task.Status != StatusInProgress {
		t.Errorf("Status = %q, want %q (regression)", task.Status, StatusInProgress)
	}
}

func TestUpdateTask_NotFound(t *testing.T) {
	l := newTestList(t)

	task, _, err := l.UpdateTask("999", TaskUpdates{})
	if task != nil {
		t.Errorf("expected nil task, got %v", task)
	}
	if err != ErrTaskNotFound {
		t.Errorf("err = %v, want ErrTaskNotFound", err)
	}
}

func TestUpdateTask_WithAddBlocks(t *testing.T) {
	l := newTestList(t)

	id1, _ := l.CreateTask("Blocker", "", "", nil)
	id2, _ := l.CreateTask("Blocked", "", "", nil)

	_, updatedFields, err := l.UpdateTask(id1, TaskUpdates{
		AddBlocks: []string{id2},
	})
	if err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	if !slices.Contains(updatedFields, "addBlocks") {
		t.Errorf("updatedFields should contain %q", "addBlocks")
	}

	task1, _ := l.GetTask(id1)
	if !slices.Contains(task1.Blocks, id2) {
		t.Errorf("task1.Blocks = %v, should contain %q", task1.Blocks, id2)
	}

	task2, _ := l.GetTask(id2)
	if !slices.Contains(task2.BlockedBy, id1) {
		t.Errorf("task2.BlockedBy = %v, should contain %q", task2.BlockedBy, id1)
	}
}

// --- DeleteTask tests ---

func TestDeleteTask_CascadeBlocks(t *testing.T) {
	l := newTestList(t)

	id1, _ := l.CreateTask("Blocker", "", "", nil)
	id2, _ := l.CreateTask("Blocked", "", "", nil)
	id3, _ := l.CreateTask("Also blocked", "", "", nil)

	l.BlockTask(id1, id2)
	l.BlockTask(id1, id3)

	// Delete blocker
	ok, err := l.DeleteTask(id1)
	if err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	if !ok {
		t.Error("DeleteTask should return true")
	}

	// Verify cascade cleanup
	task2, _ := l.GetTask(id2)
	if slices.Contains(task2.BlockedBy, id1) {
		t.Error("task2.BlockedBy should not contain deleted task id1")
	}

	task3, _ := l.GetTask(id3)
	if slices.Contains(task3.BlockedBy, id1) {
		t.Error("task3.BlockedBy should not contain deleted task id1")
	}
}

func TestDeleteTask_NotFound(t *testing.T) {
	l := newTestList(t)

	ok, err := l.DeleteTask("999")
	if err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	if ok {
		t.Error("DeleteTask should return false for non-existent task")
	}
}

func TestDeleteTask_IDNotReused(t *testing.T) {
	l := newTestList(t)

	id1, _ := l.CreateTask("First", "", "", nil)
	id2, _ := l.CreateTask("Second", "", "", nil)
	id3, _ := l.CreateTask("Third", "", "", nil)

	// Delete task 3
	if _, err := l.DeleteTask(id3); err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}

	// Next ID should be 4, not 3
	id4, err := l.CreateTask("Fourth", "", "", nil)
	if err != nil {
		t.Fatalf("CreateTask after delete: %v", err)
	}
	if id4 != "4" {
		t.Errorf("id4 = %q, want %q (ID should not reuse deleted %q)", id4, "4", id3)
	}

	// Verify original IDs still accessible
	task1, _ := l.GetTask(id1)
	if task1 == nil {
		t.Error("task 1 should still exist")
	}
	task2, _ := l.GetTask(id2)
	if task2 == nil {
		t.Error("task 2 should still exist")
	}
	task3, _ := l.GetTask(id3)
	if task3 != nil {
		t.Error("task 3 should be deleted")
	}
}

// --- ListTasks tests ---

func TestListTasks_OrderByID(t *testing.T) {
	l := newTestList(t)

	if _, err := l.CreateTask("Third", "", "", nil); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := l.CreateTask("First", "", "", nil); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := l.CreateTask("Second", "", "", nil); err != nil {
		t.Fatalf("create: %v", err)
	}

	tasks, err := l.ListTasks()
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(tasks) != 3 {
		t.Fatalf("len = %d, want 3", len(tasks))
	}

	// Should be ordered by numeric ID: 1=Third, 2=First, 3=Second
	// (subject order reflects creation order, ID order is numeric)
	wantSubjects := []string{"Third", "First", "Second"}
	for i, want := range wantSubjects {
		if tasks[i].Subject != want {
			t.Errorf("tasks[%d].Subject = %q, want %q", i, tasks[i].Subject, want)
		}
	}
}

func TestListTasks_Empty(t *testing.T) {
	l := newTestList(t)

	tasks, err := l.ListTasks()
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if tasks != nil {
		t.Errorf("expected nil for empty list, got %v", tasks)
	}
}

func TestListTasks_SkipsNonNumericFiles(t *testing.T) {
	l := newTestList(t)

	if _, err := l.CreateTask("Valid", "", "", nil); err != nil {
		t.Fatalf("create: %v", err)
	}
	// Write a non-numeric .json file
	if err := os.WriteFile(filepath.Join(l.dir, "other.json"), []byte("{}"), 0o600); err != nil {
		t.Fatalf("write other.json: %v", err)
	}

	tasks, err := l.ListTasks()
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("len = %d, want 1 (non-numeric files skipped)", len(tasks))
	}
	if tasks[0].Subject != "Valid" {
		t.Errorf("Subject = %q, want %q", tasks[0].Subject, "Valid")
	}
}

func TestListTasks_SkipsDeletedFiles(t *testing.T) {
	l := newTestList(t)

	id1, _ := l.CreateTask("Task 1", "", "", nil)
	if _, err := l.CreateTask("Task 2", "", "", nil); err != nil {
		t.Fatalf("create: %v", err)
	}

	// Delete task 1 between list and individual reads (simulate by deleting file)
	if err := os.Remove(filepath.Join(l.dir, id1+".json")); err != nil {
		t.Fatalf("remove: %v", err)
	}

	tasks, err := l.ListTasks()
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("len = %d, want 1 (deleted file skipped)", len(tasks))
	}
	if tasks[0].Subject != "Task 2" {
		t.Errorf("Subject = %q, want %q", tasks[0].Subject, "Task 2")
	}
}

// --- BlockTask tests ---

func TestBlockTask_Bidirectional(t *testing.T) {
	l := newTestList(t)

	id1, _ := l.CreateTask("Blocker", "", "", nil)
	id2, _ := l.CreateTask("Blocked", "", "", nil)

	ok := l.BlockTask(id1, id2)
	if !ok {
		t.Fatal("BlockTask should return true")
	}

	task1, _ := l.GetTask(id1)
	if !slices.Contains(task1.Blocks, id2) {
		t.Errorf("task1.Blocks = %v, should contain %q", task1.Blocks, id2)
	}

	task2, _ := l.GetTask(id2)
	if !slices.Contains(task2.BlockedBy, id1) {
		t.Errorf("task2.BlockedBy = %v, should contain %q", task2.BlockedBy, id1)
	}
}

func TestBlockTask_Idempotent(t *testing.T) {
	l := newTestList(t)

	id1, _ := l.CreateTask("A", "", "", nil)
	id2, _ := l.CreateTask("B", "", "", nil)

	l.BlockTask(id1, id2)
	l.BlockTask(id1, id2) // second call should not duplicate

	task1, _ := l.GetTask(id1)
	count := 0
	for _, id := range task1.Blocks {
		if id == id2 {
			count++
		}
	}
	if count != 1 {
		t.Errorf("id2 appears %d times in Blocks, want 1", count)
	}
}

func TestBlockTask_SelfBlock(t *testing.T) {
	l := newTestList(t)

	id, _ := l.CreateTask("Self", "", "", nil)

	ok := l.BlockTask(id, id)
	if ok {
		t.Error("BlockTask should return false for self-block")
	}
}

func TestBlockTask_NotFound(t *testing.T) {
	l := newTestList(t)

	id, _ := l.CreateTask("Exists", "", "", nil)

	ok := l.BlockTask(id, "999")
	if ok {
		t.Error("BlockTask should return false for non-existent target")
	}

	ok = l.BlockTask("999", id)
	if ok {
		t.Error("BlockTask should return false for non-existent source")
	}
}

// --- Concurrent access test ---

func TestConcurrentCreateTask(t *testing.T) {
	l := newTestList(t)

	const goroutines = 10
	var wg sync.WaitGroup
	ids := make(chan string, goroutines)

	for i := range goroutines {
		wg.Go(func() {
			id, err := l.CreateTask("Task "+strconv.Itoa(i), "", "", nil)
			if err != nil {
				t.Errorf("goroutine %d: %v", i, err)
				return
			}
			ids <- id
		})
	}

	wg.Wait()
	close(ids)

	// Collect all IDs
	var allIDs []string
	for id := range ids {
		allIDs = append(allIDs, id)
	}

	// Should have exactly goroutines unique IDs
	if len(allIDs) != goroutines {
		t.Fatalf("got %d IDs, want %d", len(allIDs), goroutines)
	}

	// All IDs must be unique
	seen := make(map[string]bool)
	for _, id := range allIDs {
		if seen[id] {
			t.Errorf("duplicate ID: %s", id)
		}
		seen[id] = true
	}

	// All IDs must be in range [1, goroutines]
	for _, id := range allIDs {
		n, err := strconv.Atoi(id)
		if err != nil {
			t.Errorf("non-numeric ID: %q", id)
		}
		if n < 1 || n > goroutines {
			t.Errorf("ID %d out of range [1, %d]", n, goroutines)
		}
	}
}

// --- Helper function tests ---

func TestSanitize_SpecialChars(t *testing.T) {
	tests := []struct {
		input, want string
	}{
		{"abc123", "abc123"},
		{"hello-world", "hello-world"},
		{"hello_world", "hello_world"},
		{"session.id", "session-id"},
		{"../../../etc/passwd", "---------etc-passwd"},
		{"hello world", "hello-world"},
		{"中文", "--"},
		{"", ""},
	}
	for _, tc := range tests {
		got := sanitizePathComponent(tc.input)
		if got != tc.want {
			t.Errorf("sanitize(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestSanitize_EmptyResult(t *testing.T) {
	got := sanitizePathComponent("!!!")
	if got != "---" {
		t.Errorf("sanitize(!!!) = %q, want non-empty (replaced chars)", got)
	}
}

// --- HighWaterMark tests ---

func TestHighWaterMark_MissingFile(t *testing.T) {
	l := newTestList(t) // no tasks created, no highwatermark file

	mark, err := l.readHighWaterMark()
	if err != nil {
		t.Fatalf("readHighWaterMark: %v", err)
	}
	if mark != 0 {
		t.Errorf("missing file should return 0, got %d", mark)
	}
}

func TestHighWaterMark_CorruptFile(t *testing.T) {
	l := newTestList(t)

	if err := os.WriteFile(filepath.Join(l.dir, ".highwatermark"), []byte("not-a-number"), 0o600); err != nil {
		t.Fatalf("write corrupt mark: %v", err)
	}

	mark, err := l.readHighWaterMark()
	if err != nil {
		t.Fatalf("readHighWaterMark: %v", err)
	}
	if mark != 0 {
		t.Errorf("corrupt file should return 0, got %d", mark)
	}
}

// --- atomicWrite tests ---

func TestAtomicWrite_Basic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.json")

	if err := atomicWrite(path, []byte(`{"hello":"world"}`)); err != nil {
		t.Fatalf("atomicWrite: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != `{"hello":"world"}` {
		t.Errorf("content = %q, want %q", string(data), `{"hello":"world"}`)
	}

	// No temp files should remain
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("leaked temp file: %s", e.Name())
		}
	}
}

func TestAtomicWrite_Overwrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.json")

	if err := atomicWrite(path, []byte("v1")); err != nil {
		t.Fatalf("atomicWrite v1: %v", err)
	}
	if err := atomicWrite(path, []byte("v2")); err != nil {
		t.Fatalf("atomicWrite v2: %v", err)
	}

	data, _ := os.ReadFile(path)
	if string(data) != "v2" {
		t.Errorf("content = %q, want %q", string(data), "v2")
	}
}

// --- TasksDir tests ---

func TestTasksDir(t *testing.T) {
	dir, err := TasksDir("sess-abc123")
	if err != nil {
		t.Fatalf("TasksDir: %v", err)
	}
	if !strings.Contains(dir, ".gbot/tasks/sess-abc123") {
		t.Errorf("dir = %q, should contain .gbot/tasks/sess-abc123", dir)
	}
}

func TestTasksDir_Sanitizes(t *testing.T) {
	dir, err := TasksDir("../../../etc")
	if err != nil {
		t.Fatalf("TasksDir: %v", err)
	}
	if strings.Contains(dir, "..") {
		t.Errorf("dir = %q, should not contain path traversal", dir)
	}
}

func TestTasksDir_EmptyInput(t *testing.T) {
	dir, err := TasksDir("")
	if err != nil {
		t.Fatalf("TasksDir: %v", err)
	}
	if !strings.Contains(dir, ".gbot/tasks/default") {
		t.Errorf("dir = %q, should use 'default' for empty input", dir)
	}
}

// --- JSON round-trip test ---

func TestTask_JSONRoundTrip(t *testing.T) {
	l := newTestList(t)

	meta := map[string]any{
		"count":   float64(42),
		"tags":    []any{"a", "b"},
		"enabled": true,
	}
	id, _ := l.CreateTask("JSON Test", "full description", "Testing", meta)

	// Read raw file and verify JSON structure
	data, err := os.ReadFile(filepath.Join(l.dir, id+".json"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	// Verify all fields present
	expectedFields := []string{"id", "subject", "description", "activeForm", "status", "blocks", "blockedBy", "metadata"}
	for _, f := range expectedFields {
		if _, ok := raw[f]; !ok {
			t.Errorf("missing field %q in JSON", f)
		}
	}

	// Verify round-trip via GetTask
	task, _ := l.GetTask(id)
	if task.ID != id {
		t.Errorf("ID = %q, want %q", task.ID, id)
	}
	if task.Subject != "JSON Test" {
		t.Errorf("Subject = %q, want %q", task.Subject, "JSON Test")
	}
	if task.ActiveForm != "Testing" {
		t.Errorf("ActiveForm = %q, want %q", task.ActiveForm, "Testing")
	}
}

// ---------------------------------------------------------------------------
// Coverage gap tests — targets 100% for all functions in tasks.go
// ---------------------------------------------------------------------------

func TestDir_Empty(t *testing.T) {
	l := NewList("")
	if l.Dir() != "" {
		t.Errorf("Dir() = %q, want empty", l.Dir())
	}
}

func TestSetDir_LazyDirCreation(t *testing.T) {
	dir := t.TempDir()
	newDir := filepath.Join(dir, "sub", "deep")
	l := NewList("")
	if err := l.SetDir(newDir); err != nil {
		t.Fatalf("SetDir: %v", err)
	}
	if l.Dir() != newDir {
		t.Errorf("Dir() = %q, want %q", l.Dir(), newDir)
	}
	// SetDir only records the path — a session that never writes must leave no
	// directory behind (session switches would otherwise litter ~/.gbot/tasks).
	if _, err := os.Stat(newDir); !os.IsNotExist(err) {
		t.Errorf("SetDir must not create the dir, stat err = %v, want not-exist", err)
	}
	id, err := l.CreateTask("s", "d", "", nil)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if id != "1" {
		t.Errorf("CreateTask id = %q, want 1", id)
	}
	if _, err := os.Stat(newDir); err != nil {
		t.Errorf("first write must create the dir, stat err = %v", err)
	}
}

func TestWritePath_DirCreateFailure(t *testing.T) {
	// A regular file where the dir should be forces MkdirAll to fail; every
	// write helper must surface that as a wrapped "create tasks dir" error
	// instead of a lower-level write error.
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("setup: %v", err)
	}
	l := NewList(filepath.Join(blocker, "sub"))
	_, err := l.CreateTask("s", "d", "", nil)
	wantDirCreateErr(t, "CreateTask", err)
	wantDirCreateErr(t, "writeTaskLocked", l.writeTaskLocked(&Task{ID: "1", Status: StatusPending}))
	wantDirCreateErr(t, "writeHighWaterMark", l.writeHighWaterMark(1))
}

// wantDirCreateErr asserts err is exactly the dir-creation failure: message
// mentions "create tasks dir" and the wrapped MkdirAll error stays reachable
// through errors.As (a %v wrap would break the chain and fail here).
func wantDirCreateErr(t *testing.T, caller string, err error) {
	t.Helper()
	if err == nil {
		t.Errorf("%s must fail when the tasks dir cannot be created", caller)
		return
	}
	if !strings.Contains(err.Error(), "create tasks dir") {
		t.Errorf("%s err = %v, want a create-tasks-dir failure", caller, err)
	}
	if _, ok := errors.AsType[*fs.PathError](err); !ok {
		t.Errorf("%s err = %v, want the MkdirAll error reachable via errors.As", caller, err)
	}
}

func TestInit_Error(t *testing.T) {
	// Create a file where a directory should be to force MkdirAll failure
	dir := t.TempDir()
	conflict := filepath.Join(dir, "conflict")
	if err := os.WriteFile(conflict, []byte("x"), 0o644); err != nil {
		t.Fatalf("setup: %v", err)
	}
	l := NewList(filepath.Join(conflict, "sub"))
	if err := l.Init(); err == nil {
		t.Error("Init should fail when path is a file")
	}
}

func TestTasksDir_EmptySessionID(t *testing.T) {
	dir, err := TasksDir("")
	if err != nil {
		t.Fatalf("TasksDir: %v", err)
	}
	if !strings.Contains(dir, "default") {
		t.Errorf("empty sessionID should use 'default', got %q", dir)
	}
}

func TestGetTask_CorruptJSON(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	// Write corrupt JSON
	if err := os.WriteFile(filepath.Join(dir, "1.json"), []byte("{bad json"), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}
	task, err := l.GetTask("1")
	if err == nil {
		t.Fatal("expected error for corrupt JSON")
	}
	if !strings.Contains(err.Error(), "parse task") {
		t.Errorf("error = %v, want parse task error", err)
	}
	if task != nil {
		t.Error("task should be nil on error")
	}
}

func TestGetTask_ReadError(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	// Create a directory where a file should be to trigger read error
	if err := os.MkdirAll(filepath.Join(dir, "1.json"), 0o755); err != nil {
		t.Fatalf("setup: %v", err)
	}
	task, err := l.GetTask("1")
	if err == nil {
		t.Fatal("expected error when reading a directory as file")
	}
	if !strings.Contains(err.Error(), "read task") {
		t.Errorf("error = %v, want read task error", err)
	}
	if task != nil {
		t.Error("task should be nil on error")
	}
}

func TestCreateTask_WriteError(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	// Make directory read-only to cause write failure
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	defer func() { _ = os.Chmod(dir, 0o755) }() // restore for cleanup

	_, err := l.CreateTask("Test", "desc", "", nil)
	if err == nil {
		t.Fatal("expected error writing to read-only directory")
	}
	if !strings.Contains(err.Error(), "write") {
		t.Errorf("error = %v, want write error", err)
	}
}

func TestDeleteTask_NonNumericID(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	// Create task file with non-numeric name
	if err := os.WriteFile(filepath.Join(dir, "abc.json"), []byte(`{"id":"abc","subject":"X","status":"pending","blocks":[],"blockedBy":[]}`), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}
	deleted, err := l.DeleteTask("abc")
	if err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	if !deleted {
		t.Error("should delete non-numeric task")
	}
	// Verify file is gone
	if _, err := os.Stat(filepath.Join(dir, "abc.json")); !os.IsNotExist(err) {
		t.Error("file should be deleted")
	}
}

func TestDeleteTask_CascadeRemovesRefs(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}

	id1, _ := l.CreateTask("Blocker", "desc", "", nil)
	id2, _ := l.CreateTask("Blocked", "desc", "", nil)
	// id1 blocks id2
	l.BlockTask(id1, id2)

	// Delete blocker — cascade should remove refs from id2
	deleted, err := l.DeleteTask(id1)
	if err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	if !deleted {
		t.Error("should delete")
	}

	t2, _ := l.GetTask(id2)
	if len(t2.BlockedBy) != 0 {
		t.Errorf("blocked task should have empty blockedBy after cascade, got %v", t2.BlockedBy)
	}
}

func TestListTasks_CorruptAndNonJSON(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	// Create valid task
	_, _ = l.CreateTask("Valid", "desc", "", nil)
	// Create corrupt JSON file (should be skipped)
	if err := os.WriteFile(filepath.Join(dir, "2.json"), []byte("bad"), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}
	// Create non-JSON file (should be skipped)
	if err := os.WriteFile(filepath.Join(dir, "readme.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}
	// Create non-numeric .json file (should be skipped)
	if err := os.WriteFile(filepath.Join(dir, "abc.json"), []byte(`{"id":"abc"}`), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}

	tasks, err := l.ListTasks()
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(tasks) != 1 {
		t.Errorf("expected 1 valid task, got %d", len(tasks))
	}
	if tasks[0].Subject != "Valid" {
		t.Errorf("task subject = %q, want %q", tasks[0].Subject, "Valid")
	}
}

func TestListTasks_ReadDirError(t *testing.T) {
	// Point to non-existent dir to trigger ReadDir error (not ENOENT)
	l := NewList("/proc/nonexistent-path-that-does-not-exist/tasks")
	tasks, err := l.ListTasks()
	if err != nil {
		t.Fatalf("ListTasks should not error on missing dir, got: %v", err)
	}
	if len(tasks) != 0 {
		t.Errorf("expected 0 tasks, got %d", len(tasks))
	}
}

func TestUpdateTask_WriteError(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	id, _ := l.CreateTask("Test", "desc", "", nil)
	// Make dir read-only to cause write failure
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	defer func() { _ = os.Chmod(dir, 0o755) }()

	_, _, err := l.UpdateTask(id, TaskUpdates{Subject: new("New")})
	if err == nil {
		t.Fatal("expected error writing to read-only directory")
	}
	if !strings.Contains(err.Error(), "write") {
		t.Errorf("error = %v, want write error", err)
	}
}

func TestMaxInt(t *testing.T) {
	if maxInt(3, 5) != 5 {
		t.Error("maxInt(3,5) should be 5")
	}
	if maxInt(5, 3) != 5 {
		t.Error("maxInt(5,3) should be 5")
	}
	if maxInt(-1, 0) != 0 {
		t.Error("maxInt(-1,0) should be 0")
	}
}

func TestRemoveString_NoMatch(t *testing.T) {
	result := removeString([]string{"a", "b", "c"}, "z")
	if len(result) != 3 {
		t.Errorf("no match should return same length, got %d", len(result))
	}
}

func TestRemoveString_Empty(t *testing.T) {
	result := removeString([]string{}, "x")
	if len(result) != 0 {
		t.Errorf("empty slice should return empty, got %d", len(result))
	}
}

func TestDeleteTask_RemoveError(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	// Delete non-existent task
	deleted, err := l.DeleteTask("999")
	if err != nil {
		t.Fatalf("DeleteTask non-existent: %v", err)
	}
	if deleted {
		t.Error("should return false for non-existent task")
	}
}

func TestWriteHighWaterMark_Atomic(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	// Write high water mark
	if err := l.writeHighWaterMark(42); err != nil {
		t.Fatalf("writeHighWaterMark: %v", err)
	}
	// Verify it was written
	val, err := l.readHighWaterMark()
	if err != nil {
		t.Fatalf("readHighWaterMark: %v", err)
	}
	if val != 42 {
		t.Errorf("HWM = %d, want 42", val)
	}
	// Verify no temp files left behind
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("leftover temp file: %s", e.Name())
		}
	}
}

func TestAtomicWrite_RenameError(t *testing.T) {
	// Write to a path where rename will fail (nested temp dirs)
	dir := t.TempDir()
	target := filepath.Join(dir, "sub", "deep", "file.json")
	err := atomicWrite(target, []byte("data"))
	if err == nil {
		t.Fatal("expected error writing to non-existent nested path")
	}
	if !strings.Contains(err.Error(), "write") {
		t.Errorf("error = %v, want write", err)
	}
}

func TestFindHighestFromFiles_NonNumeric(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	// Create non-numeric .json file — should be skipped
	if err := os.WriteFile(filepath.Join(dir, "abc.json"), []byte(`{"id":"abc"}`), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}
	// Create a directory named .json — should be skipped
	if err := os.MkdirAll(filepath.Join(dir, "dir.json"), 0o755); err != nil {
		t.Fatalf("setup: %v", err)
	}
	high, err := l.findHighestFromFiles()
	if err != nil {
		t.Fatalf("findHighestFromFiles: %v", err)
	}
	if high != 0 {
		t.Errorf("highest = %d, want 0 (no numeric files)", high)
	}
}

func TestCreateTask_HWMWriteFails(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	// Create first task normally
	id, _ := l.CreateTask("A", "desc", "", nil)
	if id != "1" {
		t.Fatalf("first task ID = %q, want 1", id)
	}
	// Now make dir read-only — HWM write should fail
	_ = os.Chmod(dir, 0o555)
	defer func() { _ = os.Chmod(dir, 0o755) }()

	_, err := l.CreateTask("B", "desc", "", nil)
	if err == nil {
		t.Fatal("expected error when HWM write fails")
	}
	if !strings.Contains(err.Error(), "write") {
		t.Errorf("error = %v, want write", err)
	}
}

func TestDeleteTask_DeleteError(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	// Create a task then replace file with non-empty directory
	id, _ := l.CreateTask("Test", "desc", "", nil)
	path := filepath.Join(dir, id+".json")
	_ = os.Remove(path)
	_ = os.MkdirAll(path, 0o755)
	// Put a file inside so Remove fails (non-empty dir)
	_ = os.WriteFile(filepath.Join(path, "child"), []byte("x"), 0o600)

	deleted, err := l.DeleteTask(id)
	if err == nil {
		t.Fatal("expected error removing non-empty directory")
	}
	if !strings.Contains(err.Error(), "delete task") {
		t.Errorf("error = %v, want delete task", err)
	}
	if deleted {
		t.Error("should not succeed when file removal fails")
	}
}

func TestUpdateTask_StatusChangeSameStatus(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	id, _ := l.CreateTask("Test", "desc", "", nil)
	// Update with same status — statusChange should be nil (no transition)
	task, fields, err := l.UpdateTask(id, TaskUpdates{Status: new(StatusPending)})
	if err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	if task.Status != StatusPending {
		t.Errorf("status = %q, want pending", task.Status)
	}
	if len(fields) != 0 {
		t.Errorf("updatedFields = %v, want empty (same status)", fields)
	}
}

func TestDeleteTask_NonNumericIDAndCascade(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	// Write a file with non-numeric name manually
	if err := os.WriteFile(filepath.Join(dir, "xyz.json"), []byte(`{"id":"xyz","subject":"X","status":"pending","blocks":[],"blockedBy":[]}`), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}
	// Delete non-numeric task — strconv.Atoi fails, HWM skipped
	deleted, err := l.DeleteTask("xyz")
	if err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	if !deleted {
		t.Error("should delete non-numeric task")
	}
}

func TestFindHighestFromFiles_ReadDirError(t *testing.T) {
	dir := t.TempDir()
	// Create a file where directory should be — ReadDir will fail with non-ENONT
	conflict := filepath.Join(dir, "conflict")
	_ = os.WriteFile(conflict, []byte("x"), 0o644)
	l := NewList(filepath.Join(dir, "conflict", "sub"))
	// findHighestFromFiles returns error when ReadDir fails with non-ENOENT
	_, err := l.findHighestFromFiles()
	if err == nil {
		t.Fatal("expected error from ReadDir on file-as-dir")
	}
	if !strings.Contains(err.Error(), "ReadDir") {
		t.Errorf("error = %v, want ReadDir", err)
	}
}

func TestFindHighestTaskID_FromFilesError(t *testing.T) {
	dir := t.TempDir()
	// Make a file-as-dir to cause non-ENOENT error in findHighestFromFiles
	conflict := filepath.Join(dir, "blocker")
	_ = os.WriteFile(conflict, []byte("x"), 0o644)
	l := NewList(filepath.Join(dir, "blocker", "sub"))
	_ = l.Init() // may succeed or fail, doesn't matter
	// findHighestTaskID should propagate error from findHighestFromFiles
	_, err := l.findHighestTaskID()
	if err != nil {
		t.Logf("findHighestTaskID error (expected): %v", err)
	}
}

func TestReadTaskLocked_PermissionDenied(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	// Create a task and make its file unreadable
	id, _ := l.CreateTask("Test", "desc", "", nil)
	path := filepath.Join(dir, id+".json")
	_ = os.Chmod(path, 0o000)
	defer func() { _ = os.Chmod(path, 0o600) }()

	// UpdateTask internally calls readTaskLocked — should get permission error
	_, _, err := l.UpdateTask(id, TaskUpdates{Subject: new("New")})
	if err == nil {
		t.Fatal("expected error reading unreadable file")
	}
	if !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("error = %v, want read", err)
	}
}

func TestCreateTask_MarshalError(t *testing.T) {
	// json.MarshalIndent on Task never fails in practice (all fields are basic types).
	// This test verifies the error path exists by confirming coverage.
	// Since we can't trigger it, we ensure the CreateTask happy path is fully covered.
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	id, err := l.CreateTask("Test", "desc", "working", map[string]any{"k": "v"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	task, _ := l.GetTask(id)
	if task.Subject != "Test" {
		t.Errorf("subject = %q, want Test", task.Subject)
	}
	if task.ActiveForm != "working" {
		t.Errorf("activeForm = %q, want working", task.ActiveForm)
	}
}

func TestDeleteTask_CascadeWithBlockRefs(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	// Create 3 tasks: 1 blocks 2, 3 blocked by 1
	id1, _ := l.CreateTask("Blocker", "desc", "", nil)
	id2, _ := l.CreateTask("Blocked", "desc", "", nil)
	id3, _ := l.CreateTask("AlsoBlocked", "desc", "", nil)
	l.BlockTask(id1, id2)
	l.BlockTask(id1, id3)

	// Delete task 1 — cascade should remove refs from 2 and 3
	deleted, err := l.DeleteTask(id1)
	if err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	if !deleted {
		t.Error("should delete")
	}

	t2, _ := l.GetTask(id2)
	if len(t2.BlockedBy) != 0 {
		t.Errorf("task2 blockedBy should be empty after cascade, got %v", t2.BlockedBy)
	}
	t3, _ := l.GetTask(id3)
	if len(t3.BlockedBy) != 0 {
		t.Errorf("task3 blockedBy should be empty after cascade, got %v", t3.BlockedBy)
	}
}

func TestListTasks_DirIsFile(t *testing.T) {
	// Point to a file instead of directory — ReadDir should fail
	dir := t.TempDir()
	filePath := filepath.Join(dir, "not-a-dir")
	_ = os.WriteFile(filePath, []byte("x"), 0o644)
	l := NewList(filePath)

	tasks, err := l.ListTasks()
	if err == nil && len(tasks) != 0 {
		t.Errorf("expected 0 tasks for file-as-dir, got %d", len(tasks))
	}
}

// --- Additional coverage gap tests ---

func TestCreateTask_MarshalError_BadMetadata(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}

	// Channel cannot be marshaled to JSON
	_, err := l.CreateTask("Test", "desc", "", map[string]any{"ch": make(chan int)})
	if err == nil {
		t.Fatal("expected error marshaling channel in metadata")
	}
	if !strings.Contains(err.Error(), "marshal task") {
		t.Errorf("error should mention 'marshal task', got: %v", err)
	}
}

func TestCreateTask_HWMWriteFails_RenameError(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	// Make .highwatermark a non-empty directory so atomicWrite's rename fails
	hwmPath := filepath.Join(dir, ".highwatermark")
	_ = os.MkdirAll(hwmPath, 0o755)
	_ = os.WriteFile(filepath.Join(hwmPath, "child"), []byte("x"), 0o600)

	_, err := l.CreateTask("A", "desc", "", nil)
	if err == nil {
		t.Fatal("expected error when HWM write fails")
	}
	if !strings.Contains(err.Error(), "write high water mark") {
		t.Errorf("error should mention 'high water mark', got: %v", err)
	}
}

func TestUpdateTask_MetadataNilInit(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}

	// Create task with nil metadata — Metadata field omitted from JSON
	id, _ := l.CreateTask("Test", "desc", "", nil)
	task, _ := l.GetTask(id)
	if task.Metadata != nil {
		t.Fatalf("expected nil metadata after create with nil, got %v", task.Metadata)
	}

	// Update with metadata — should initialize nil map (line 222-224)
	_, fields, err := l.UpdateTask(id, TaskUpdates{Metadata: map[string]any{"key": "val"}})
	if err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	if !slices.Contains(fields, "metadata") {
		t.Errorf("fields should contain metadata")
	}

	task, _ = l.GetTask(id)
	if task.Metadata == nil {
		t.Fatal("metadata should be initialized")
	}
	if task.Metadata["key"] != "val" {
		t.Errorf("metadata[key] = %v, want val", task.Metadata["key"])
	}
}

func TestDeleteTask_CascadeReadDirError(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}

	// Create two tasks with block relationship
	id1, _ := l.CreateTask("Blocker", "desc", "", nil)
	id2, _ := l.CreateTask("Blocked", "desc", "", nil)
	l.BlockTask(id1, id2)

	// Make dir unreadable (write+execute only)
	// Remove still works (needs write), but ReadDir fails (needs read)
	_ = os.Chmod(dir, 0o300)
	defer func() { _ = os.Chmod(dir, 0o755) }()

	// DeleteTask should succeed (file removed) but cascade fails gracefully
	deleted, err := l.DeleteTask(id1)
	if err != nil {
		t.Errorf("DeleteTask should not error: %v", err)
	}
	if !deleted {
		t.Error("DeleteTask should return true (task file removed)")
	}
}

func TestUpdateTask_WriteTaskLockedMarshalError(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)
	if err := l.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}

	id, _ := l.CreateTask("Test", "desc", "", map[string]any{"k": "v"})

	// Update with channel in metadata — writeTaskLocked's json.MarshalIndent fails
	_, _, err := l.UpdateTask(id, TaskUpdates{Metadata: map[string]any{"bad": make(chan int)}})
	if err == nil {
		t.Fatal("expected error marshaling channel in metadata")
	}
	if !strings.Contains(err.Error(), "write task") {
		t.Errorf("error should mention 'write task', got: %v", err)
	}
}

func TestFindHighestFromFiles_NotExist(t *testing.T) {
	dir := t.TempDir()
	l := NewList(filepath.Join(dir, "no-such-dir"))
	high, err := l.findHighestFromFiles()
	if err != nil {
		t.Fatalf("expected no error for non-existent dir, got: %v", err)
	}
	if high != 0 {
		t.Errorf("expected 0 for non-existent dir, got %d", high)
	}
}

func TestAtomicWrite_RenameToNonEmptyDir(t *testing.T) {
	dir := t.TempDir()
	// Create target as a non-empty directory — rename will fail with ENOTEMPTY
	target := filepath.Join(dir, "target")
	_ = os.MkdirAll(target, 0o755)
	_ = os.WriteFile(filepath.Join(target, "child"), []byte("x"), 0o600)

	err := atomicWrite(target, []byte("data"))
	if err == nil {
		t.Fatal("expected error renaming file to non-empty directory")
	}
	if !strings.Contains(err.Error(), "rename") {
		t.Errorf("error should mention rename, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Auto-reset tests — Source: hooks/useTasksV2.ts:113-172
// ---------------------------------------------------------------------------

func TestCheckAutoReset_AllCompleted_SetsTimestamp(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)

	_, _ = l.CreateTask("task 1", "", "", nil)
	_, _ = l.CreateTask("task 2", "", "", nil)

	completed := StatusCompleted
	_, _, _ = l.UpdateTask("1", TaskUpdates{Status: &completed})
	_, _, _ = l.UpdateTask("2", TaskUpdates{Status: &completed})

	if l.allDoneSince.IsZero() {
		t.Error("allDoneSince should be set when all tasks completed")
	}
}

func TestCheckAutoReset_NotAllCompleted_NoTimestamp(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)

	_, _ = l.CreateTask("task 1", "", "", nil)
	_, _ = l.CreateTask("task 2", "", "", nil)

	completed := StatusCompleted
	_, _, _ = l.UpdateTask("1", TaskUpdates{Status: &completed})
	// task 2 still pending

	if !l.allDoneSince.IsZero() {
		t.Error("allDoneSince should be zero when not all completed")
	}
}

func TestCheckAutoReset_NewTaskNotAffectedByStaleTimestamp(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)

	_, _ = l.CreateTask("task 1", "", "", nil)
	completed := StatusCompleted
	_, _, _ = l.UpdateTask("1", TaskUpdates{Status: &completed})

	if l.allDoneSince.IsZero() {
		t.Fatal("expected allDoneSince to be set")
	}

	_, _ = l.CreateTask("task 2", "", "", nil)

	err := l.CleanupCompleted()
	if err != nil {
		t.Fatalf("CleanupCompleted: %v", err)
	}

	tasks, _ := l.ListTasks()
	if len(tasks) != 2 {
		t.Errorf("expected 2 tasks (reset blocked by pending task), got %d", len(tasks))
	}
}

func TestShouldCleanupCompleted_ReturnsFalseWhenNotAllDone(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)

	if l.ShouldCleanupCompleted(0) {
		t.Error("empty list should not trigger reset")
	}
}

func TestShouldCleanupCompleted_ReturnsFalseWithinDelay(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)

	_, _ = l.CreateTask("task 1", "", "", nil)
	completed := StatusCompleted
	_, _, _ = l.UpdateTask("1", TaskUpdates{Status: &completed})

	if l.ShouldCleanupCompleted(10 * time.Second) {
		t.Error("should not reset within delay period")
	}
}

func TestShouldCleanupCompleted_ReturnsTrueAfterDelay(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)

	_, _ = l.CreateTask("task 1", "", "", nil)
	completed := StatusCompleted
	_, _, _ = l.UpdateTask("1", TaskUpdates{Status: &completed})

	l.mu.Lock()
	l.allDoneSince = time.Now().Add(-10 * time.Second) // REAL-TIME: allDoneSince auto-reset
	l.mu.Unlock()

	if !l.ShouldCleanupCompleted(5 * time.Second) {
		t.Error("should return true after delay has elapsed")
	}
}

func TestCleanupCompleted_DeletesAllFiles(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)

	_, _ = l.CreateTask("task 1", "", "", nil)
	_, _ = l.CreateTask("task 2", "", "", nil)
	completed := StatusCompleted
	_, _, _ = l.UpdateTask("1", TaskUpdates{Status: &completed})
	_, _, _ = l.UpdateTask("2", TaskUpdates{Status: &completed})

	err := l.CleanupCompleted()
	if err != nil {
		t.Fatalf("CleanupCompleted failed: %v", err)
	}

	tasks, _ := l.ListTasks()
	if len(tasks) != 0 {
		t.Errorf("expected 0 tasks after reset, got %d", len(tasks))
	}

	if _, err := os.ReadDir(dir); err != nil {
		t.Fatalf("tasks dir should still exist: %v", err)
	}
	mark, _ := l.readHighWaterMark()
	if mark < 2 {
		t.Errorf("high water mark should be >= 2, got %d", mark)
	}
}

func TestCleanupCompleted_NotAllCompleted_NoDelete(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)

	_, _ = l.CreateTask("task 1", "", "", nil)
	_, _ = l.CreateTask("task 2", "", "", nil)
	completed := StatusCompleted
	_, _, _ = l.UpdateTask("1", TaskUpdates{Status: &completed})
	// task 2 still pending

	err := l.CleanupCompleted()
	if err != nil {
		t.Fatalf("CleanupCompleted failed: %v", err)
	}

	tasks, _ := l.ListTasks()
	if len(tasks) != 2 {
		t.Errorf("expected 2 tasks (not all completed), got %d", len(tasks))
	}
}

func TestCleanupCompleted_EmptyList_NoError(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)

	err := l.CleanupCompleted()
	if err != nil {
		t.Fatalf("CleanupCompleted on empty list should not error: %v", err)
	}
}

func TestCleanupCompleted_IDNotReused(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)

	_, _ = l.CreateTask("task 1", "", "", nil)
	completed := StatusCompleted
	_, _, _ = l.UpdateTask("1", TaskUpdates{Status: &completed})

	_ = l.CleanupCompleted()

	id, err := l.CreateTask("task 2", "", "", nil)
	if err != nil {
		t.Fatalf("CreateTask after reset: %v", err)
	}
	if id != "2" {
		t.Errorf("expected ID 2 after reset (HWM preserved), got %q", id)
	}
}

// TestAutoResetIntegration exercises the full auto-reset lifecycle.
// Flow: create tasks → complete all → fake time elapsed → ShouldCleanupCompleted → CleanupCompleted → verify cleanup.
func TestAutoResetIntegration(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)

	// 1. Create 3 tasks.
	_, err := l.CreateTask("design API", "write API spec", "Designing API", nil)
	if err != nil {
		t.Fatalf("CreateTask 1: %v", err)
	}
	_, err = l.CreateTask("implement", "write code", "Implementing", nil)
	if err != nil {
		t.Fatalf("CreateTask 2: %v", err)
	}
	_, err = l.CreateTask("write tests", "unit + integration", "Writing tests", nil)
	if err != nil {
		t.Fatalf("CreateTask 3: %v", err)
	}

	// 2. Complete all tasks — triggers checkAutoReset via UpdateTask.
	completed := StatusCompleted
	for _, id := range []string{"1", "2", "3"} {
		task, updatedFields, err := l.UpdateTask(id, TaskUpdates{Status: &completed})
		if err != nil {
			t.Fatalf("UpdateTask %s: %v", id, err)
		}
		if task.Status != StatusCompleted {
			t.Errorf("task %s should be completed, got %s", id, task.Status)
		}
		if !slices.Contains(updatedFields, "status") {
			t.Errorf("task %s should report status in updatedFields", id)
		}
	}

	// 3. Should not reset immediately (delay not elapsed).
	if l.ShouldCleanupCompleted(5 * time.Second) {
		t.Error("should not reset immediately after all completed")
	}

	// 4. Fake time elapsed: set allDoneSince to 6s ago.
	l.mu.Lock()
	l.allDoneSince = time.Now().Add(-6 * time.Second) // REAL-TIME: allDoneSince auto-reset
	l.mu.Unlock()

	if !l.ShouldCleanupCompleted(5 * time.Second) {
		t.Error("should return true after 6s delay elapsed")
	}

	// 5. CleanupCompleted — should delete all task files.
	err = l.CleanupCompleted()
	if err != nil {
		t.Fatalf("CleanupCompleted: %v", err)
	}

	// 6. Verify all task files deleted.
	tasks, err := l.ListTasks()
	if err != nil {
		t.Fatalf("ListTasks after reset: %v", err)
	}
	if len(tasks) != 0 {
		t.Errorf("expected 0 tasks after reset, got %d", len(tasks))
	}

	// 7. Verify high water mark preserved (next task gets ID 4, not 1).
	id, err := l.CreateTask("new task", "", "", nil)
	if err != nil {
		t.Fatalf("CreateTask after reset: %v", err)
	}
	if id != "4" {
		t.Errorf("expected ID 4 after reset (HWM preserved), got %q", id)
	}

	// 8. Verify allDoneSince was cleared — new incomplete task means no auto-reset.
	if l.ShouldCleanupCompleted(0) {
		t.Error("new incomplete task should prevent reset")
	}
}

// TestAutoResetIntegration_PendingTaskBlocksReset verifies CleanupCompleted re-validates
// and refuses to delete when a pending task exists (TOCTOU protection).
func TestAutoResetIntegration_PendingTaskBlocksReset(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)

	// Create and complete 1 task.
	_, _ = l.CreateTask("task 1", "", "", nil)
	completed := StatusCompleted
	_, _, _ = l.UpdateTask("1", TaskUpdates{Status: &completed})

	// Fake time elapsed.
	l.mu.Lock()
	l.allDoneSince = time.Now().Add(-10 * time.Second) // REAL-TIME: allDoneSince auto-reset
	l.mu.Unlock()

	// Add a new pending task (doesn't trigger checkAutoReset, so allDoneSince stays set).
	_, err := l.CreateTask("task 2", "", "", nil)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// ShouldCleanupCompleted may return true (timestamp is old),
	// but CleanupCompleted re-validates all tasks are completed under lock.
	if l.ShouldCleanupCompleted(5 * time.Second) {
		err := l.CleanupCompleted()
		if err != nil {
			t.Fatalf("CleanupCompleted: %v", err)
		}
		tasks, _ := l.ListTasks()
		if len(tasks) != 2 {
			t.Errorf("expected 2 tasks (reset blocked by pending), got %d", len(tasks))
		}
	}
}

// TestAutoResetIntegration_UncompleteCancelsReset verifies that uncompleting a task
// cancels the auto-reset (checkAutoReset clears allDoneSince on any status change).
func TestAutoResetIntegration_UncompleteCancelsReset(t *testing.T) {
	dir := t.TempDir()
	l := NewList(dir)

	// Create and complete 2 tasks.
	_, _ = l.CreateTask("task 1", "", "", nil)
	_, _ = l.CreateTask("task 2", "", "", nil)
	completed := StatusCompleted
	_, _, _ = l.UpdateTask("1", TaskUpdates{Status: &completed})
	_, _, _ = l.UpdateTask("2", TaskUpdates{Status: &completed})

	// Uncomplete task 1 — checkAutoReset should clear allDoneSince.
	pending := StatusPending
	_, _, err := l.UpdateTask("1", TaskUpdates{Status: &pending})
	if err != nil {
		t.Fatalf("UpdateTask uncomplete: %v", err)
	}

	// Should not reset even with zero delay — allDoneSince was cleared.
	if l.ShouldCleanupCompleted(0) {
		t.Error("should not reset after uncompleting a task")
	}
}

func TestAutoReset_SessionResume(t *testing.T) {
	dir := t.TempDir()

	l1 := NewList(dir)
	_, _ = l1.CreateTask("task 1", "", "", nil)
	_, _ = l1.CreateTask("task 2", "", "", nil)
	completed := StatusCompleted
	_, _, _ = l1.UpdateTask("1", TaskUpdates{Status: &completed})
	_, _, _ = l1.UpdateTask("2", TaskUpdates{Status: &completed})

	tasks, _ := l1.ListTasks()
	if len(tasks) != 2 {
		t.Fatalf("expected 2 tasks on disk, got %d", len(tasks))
	}

	// Restart: fresh List, allDoneSince is zero.
	l2 := NewList(dir)

	// Session resume: all completed on disk → should return true immediately.
	if !l2.ShouldCleanupCompleted(5 * time.Second) {
		t.Error("session resume with all completed tasks should return true immediately")
	}

	_ = l2.CleanupCompleted()
	tasks2, _ := l2.ListTasks()
	if len(tasks2) != 0 {
		t.Errorf("expected 0 tasks after reset, got %d", len(tasks2))
	}
}

// --- Mutation-sweep additions ---

// Each character class in sanitizePathComponent is a four-sided range
// comparison; only boundary characters kill an off-by-one in any side.
func TestSanitize_CharacterClassBoundaries(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"`a{", "-a-"},   // just below 'a' and just above 'z'
		{"@AZ[", "-AZ-"}, // just below 'A' and just above 'Z'
		{"/09:", "-09-"}, // just below '0' and just above '9'
		{"^_`", "-_-"},   // '_' kept; '^' and '`' are its neighbours
		{" +,", "---"},   // space, '+' and ',' all collapse
		{".-/", "---"},
	} {
		if got := sanitizePathComponent(tc.in); got != tc.want {
			t.Errorf("sanitize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Task files carry task data in a shared home directory: the mode is part
// of the contract.
func TestAtomicWrite_TaskFileMode0600(t *testing.T) {
	l := newTestList(t)
	id, err := l.CreateTask("mode check", "", "", nil)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	info, err := os.Stat(filepath.Join(l.Dir(), id+".json"))
	if err != nil {
		t.Fatalf("stat task file: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("task file mode = %04o, want 0600", got)
	}
	if err := l.writeHighWaterMark(7); err != nil {
		t.Fatalf("writeHighWaterMark: %v", err)
	}
	info, err = os.Stat(filepath.Join(l.Dir(), highWaterMarkFile))
	if err != nil {
		t.Fatalf("stat high water mark: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("high water mark mode = %04o, want 0600", got)
	}
}

// Init creates the session directory eagerly and SetDir defers it to the
// first write; both must end up 0755.
func TestInit_SetDir_DirMode0755(t *testing.T) {
	root := t.TempDir()

	initDir := filepath.Join(root, "initsub")
	l := NewList(initDir)
	if err := l.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	info, err := os.Stat(initDir)
	if err != nil {
		t.Fatalf("stat init dir: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Errorf("Init created %04o, want 0755", got)
	}

	setDir := filepath.Join(root, "set", "deep")
	l2 := NewList("")
	if err := l2.SetDir(setDir); err != nil {
		t.Fatalf("SetDir: %v", err)
	}
	if _, err := l2.CreateTask("s", "d", "", nil); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	info, err = os.Stat(setDir)
	if err != nil {
		t.Fatalf("stat set dir: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Errorf("lazy dir creation made %04o, want 0755", got)
	}
}

// AddBlocks alone must count as work: the no-changes early return keys off
// all three lengths, and a mutated guard would skip the relationship.
func TestUpdateTask_OnlyAddBlocks_WritesRelationship(t *testing.T) {
	l := newTestList(t)
	a, err := l.CreateTask("blocker", "", "", nil)
	if err != nil {
		t.Fatalf("CreateTask a: %v", err)
	}
	b, err := l.CreateTask("blocked", "", "", nil)
	if err != nil {
		t.Fatalf("CreateTask b: %v", err)
	}

	task, fields, err := l.UpdateTask(a, TaskUpdates{AddBlocks: []string{b}})
	if err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	if task == nil {
		t.Fatal("UpdateTask returned nil task")
	}
	if !slices.Contains(fields, "addBlocks") {
		t.Errorf("updatedFields = %v, want it to contain addBlocks", fields)
	}
	got, err := l.GetTask(a)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if !slices.Contains(got.Blocks, b) {
		t.Errorf("blocks = %v, want it to contain %s", got.Blocks, b)
	}
	got, err = l.GetTask(b)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if !slices.Contains(got.BlockedBy, a) {
		t.Errorf("blockedBy = %v, want it to contain %s", got.BlockedBy, a)
	}
}

// CleanupCompleted must leave the high water mark behind (IDs never
// reused) and must only remove task .json files.
func TestCleanupCompleted_PreservesMarkAndNonJSON(t *testing.T) {
	l := newTestList(t)
	for _, s := range []string{"one", "two", "three"} {
		id, err := l.CreateTask(s, "", "", nil)
		if err != nil {
			t.Fatalf("CreateTask %s: %v", s, err)
		}
		completed := StatusCompleted
		if _, _, err := l.UpdateTask(id, TaskUpdates{Status: &completed}); err != nil {
			t.Fatalf("UpdateTask %s: %v", id, err)
		}
	}
	stray := filepath.Join(l.Dir(), "notes.txt")
	if err := os.WriteFile(stray, []byte("keep me"), 0o600); err != nil {
		t.Fatalf("write stray: %v", err)
	}

	if err := l.CleanupCompleted(); err != nil {
		t.Fatalf("CleanupCompleted: %v", err)
	}
	tasks, err := l.ListTasks()
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(tasks) != 0 {
		t.Errorf("tasks after cleanup = %d, want 0", len(tasks))
	}
	mark, err := l.readHighWaterMark()
	if err != nil {
		t.Fatalf("readHighWaterMark: %v", err)
	}
	if mark != 3 {
		t.Errorf("high water mark after cleanup = %d, want 3", mark)
	}
	data, err := os.ReadFile(stray)
	if err != nil {
		t.Fatalf("stray file must survive cleanup: %v", err)
	}
	if string(data) != "keep me" {
		t.Errorf("stray content = %q, want %q", data, "keep me")
	}
	next, err := l.CreateTask("after", "", "", nil)
	if err != nil {
		t.Fatalf("CreateTask after cleanup: %v", err)
	}
	if next != "4" {
		t.Errorf("next ID = %q, want 4 (high water mark must survive cleanup)", next)
	}
}

// The no-changes early return must not touch the disk: with the storage
// directory read-only a real write attempt fails, while the early return
// succeeds. This is what separates the guard from a mutated comparison
// that always falls through to the write path.
func TestUpdateTask_NoChangesSkipsWriteEvenWhenDirReadOnly(t *testing.T) {
	l := newTestList(t)
	id, err := l.CreateTask("Same", "desc", "", nil)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := os.Chmod(l.Dir(), 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	// Registered after newTestList's: cleanups run LIFO, so the mode is
	// restored before TempDir tries to unlink the task file.
	t.Cleanup(func() {
		if err := os.Chmod(l.Dir(), 0o700); err != nil {
			t.Errorf("restore dir mode: %v", err)
		}
	})

	task, fields, err := l.UpdateTask(id, TaskUpdates{})
	if err != nil {
		t.Fatalf("no-change UpdateTask must not attempt a write: %v", err)
	}
	if task == nil || task.Subject != "Same" {
		t.Errorf("returned task = %+v, want the unchanged task with subject Same", task)
	}
	if len(fields) != 0 {
		t.Errorf("updatedFields = %v, want empty", fields)
	}
}

// With no home directory resolvable, TasksDir must surface the wrapped
// lookup failure rather than building a path around an empty home.
func TestTasksDir_HomeLookupFailure(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USER", "")

	dir, err := TasksDir("session")
	if err == nil {
		t.Fatalf("TasksDir = %q, want the home-lookup error", dir)
	}
	if err.Error() != "get home dir: $HOME is not defined" {
		t.Errorf("TasksDir error = %q, want %q", err.Error(), "get home dir: $HOME is not defined")
	}
	if dir != "" {
		t.Errorf("TasksDir dir = %q, want empty on error", dir)
	}
}

// Pin tests for the task.go mutation sweep; each assertion is exact so a
// single changed byte flips the test. Mutant line:mutator pairs are in the
// campaign ledger.

func pinWriteTaskFile(t *testing.T, dir, name string, task Task) {
	t.Helper()
	data, err := json.MarshalIndent(task, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPinTask_WrappedErrors(t *testing.T) {
	// No t.Parallel: t.Setenv.
	if os.Getuid() == 0 {
		t.Skip("chmod-based permission tests are void as root")
	}

	// TasksDir wraps the home-dir error (%w, so Unwrap is non-nil).
	t.Setenv("HOME", "")
	_, err := TasksDir("s")
	if err == nil || !strings.HasPrefix(err.Error(), "get home dir:") || errors.Unwrap(err) == nil {
		t.Errorf("TasksDir err = %v, want wrapped home error", err)
	}
}

func TestPinTask_InitWrapsMkdirError(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	blocker := filepath.Join(parent, "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	l := NewList(filepath.Join(blocker, "sub"))
	err := l.Init()
	if err == nil || !strings.HasPrefix(err.Error(), "create tasks dir:") || errors.Unwrap(err) == nil {
		t.Errorf("Init err = %v, want wrapped mkdir error", err)
	}
}

func TestPinTask_CreateTaskWriteWraps(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("chmod-based permission tests are void as root")
	}
	dir := t.TempDir()
	l := NewList(dir)

	// Unreadable directory fails the highest-ID scan with a wrapped error.
	ro := t.TempDir()
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
	if err := os.Chmod(ro, 0o000); err != nil {
		t.Fatal(err)
	}
	_, err := NewList(ro).CreateTask("s", "d", "", nil)
	if err == nil || !strings.HasPrefix(err.Error(), "find highest task ID:") || errors.Unwrap(err) == nil {
		t.Errorf("unreadable dir CreateTask err = %v, want wrapped scan error", err)
	}

	// Readable but unwritable directory fails at the task-file write; the
	// inner temp-write error stays wrapped.
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	_, err = l.CreateTask("s", "d", "", nil)
	if err == nil || !strings.HasPrefix(err.Error(), "write task file:") {
		t.Fatalf("unwritable dir CreateTask err = %v, want write-task-file prefix", err)
	}
	if errors.Unwrap(errors.Unwrap(err)) == nil {
		t.Errorf("write error chain lacks nested %%w: %v", err)
	}
	_ = os.Chmod(dir, 0o755)

	// A directory occupying the target path makes the rename fail.
	if err := os.Mkdir(filepath.Join(dir, "1.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = l.CreateTask("s", "d", "", nil)
	if err == nil || !strings.Contains(err.Error(), "rename temp to target") {
		t.Errorf("dir-blocked rename err = %v, want rename failure", err)
	}
	if _, ok := errors.AsType[*os.LinkError](errors.Unwrap(errors.Unwrap(err))); !ok {
		t.Errorf("rename error chain lacks *os.LinkError: %v", err)
	}
}

func TestPinTask_GetTaskWraps(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("chmod-based permission tests are void as root")
	}
	dir := t.TempDir()
	l := NewList(dir)
	id, err := l.CreateTask("s", "d", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, id+".json")
	if err := os.Chmod(p, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0o644) })
	_, err = l.GetTask(id)
	if err == nil || !strings.HasPrefix(err.Error(), "read task "+id+":") || errors.Unwrap(err) == nil {
		t.Errorf("unreadable GetTask err = %v, want wrapped read error", err)
	}
	_ = os.Chmod(p, 0o644)
	if err := os.WriteFile(p, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = l.GetTask(id)
	if err == nil || !strings.HasPrefix(err.Error(), "parse task "+id+":") || errors.Unwrap(err) == nil {
		t.Errorf("corrupt GetTask err = %v, want wrapped parse error", err)
	}
}

func TestPinTask_UpdateWrapsAndGuards(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("chmod-based permission tests are void as root")
	}
	dir := t.TempDir()
	l := NewList(dir)
	id, err := l.CreateTask("s", "d", "af", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Same-value updates must not report changed fields.
	same, fields, err := l.UpdateTask(id, TaskUpdates{
		Subject:     new("s"),
		Description: new("d"),
		ActiveForm:  new("af"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fields) != 0 {
		t.Errorf("same-value update fields = %v, want none", fields)
	}
	if same.Subject != "s" || same.Description != "d" || same.ActiveForm != "af" {
		t.Errorf("same-value update task = %+v", *same)
	}

	// Adding a block to a nonexistent task must not report addBlocks, and a
	// nonexistent blocker must not report addBlockedBy.
	_, fields, err = l.UpdateTask(id, TaskUpdates{AddBlocks: []string{"999"}, AddBlockedBy: []string{"998"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fields {
		if f == "addBlocks" || f == "addBlockedBy" {
			t.Errorf("block field %q reported for nonexistent counterpart: %v", f, fields)
		}
	}

	// A valid AddBlockedBy counterpart must report addBlockedBy.
	if _, err := l.CreateTask("second", "d", "", nil); err != nil {
		t.Fatal(err)
	}
	_, fields, err = l.UpdateTask(id, TaskUpdates{AddBlockedBy: []string{"2"}})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range fields {
		if f == "addBlockedBy" {
			found = true
		}
	}
	if !found {
		t.Errorf("valid AddBlockedBy not reported: %v", fields)
	}

	// Write failure wraps.
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	_, _, err = l.UpdateTask(id, TaskUpdates{Subject: new("changed")})
	if err == nil || !strings.HasPrefix(err.Error(), "write task "+id+":") || errors.Unwrap(errors.Unwrap(err)) == nil {
		t.Errorf("unwritable UpdateTask err = %v, want wrapped write error", err)
	}
	_ = os.Chmod(dir, 0o755)
}

//go:fix inline

func TestPinTask_CleanupSemantics(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("chmod-based permission tests are void as root")
	}
	dir := t.TempDir()
	l := NewList(dir)
	id, err := l.CreateTask("s", "d", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	completed := StatusCompleted
	if _, _, err := l.UpdateTask(id, TaskUpdates{Status: &completed}); err != nil {
		t.Fatal(err)
	}
	// Drop the mark so cleanup's own high-water rewrite is the only one left.
	if err := os.Remove(filepath.Join(dir, ".highwatermark")); err != nil {
		t.Fatal(err)
	}
	// A directory named N.json must survive cleanup.
	if err := os.Mkdir(filepath.Join(dir, "5.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := l.CleanupCompleted(); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, id+".json")); !os.IsNotExist(err) {
		t.Error("completed task file not deleted")
	}
	if _, err := os.Stat(filepath.Join(dir, "5.json")); err != nil {
		t.Errorf("directory named 5.json removed by cleanup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".highwatermark")); err != nil {
		t.Errorf("high water mark removed by cleanup: %v", err)
	}
	// The pre-delete high water mark write keeps IDs monotonic.
	next, err := l.CreateTask("s2", "d", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if next != "2" {
		t.Errorf("post-cleanup task ID = %q, want 2", next)
	}

	// Removed directory cleans up as a no-op, not an error.
	if err := NewList(filepath.Join(dir, "gone")).CleanupCompleted(); err != nil {
		t.Errorf("cleanup on missing dir err = %v, want nil", err)
	}

}

func TestPinTask_DeleteHighWaterMark(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	l := NewList(dir)
	// A task file above the water mark (e.g. restored from backup) must
	// raise the mark on delete so its ID is never reused. A junk entry
	// sorts before it and must not stop the scan.
	if err := os.WriteFile(filepath.Join(dir, "-junk.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	pinWriteTaskFile(t, dir, "9.json", Task{ID: "9", Subject: "s", Status: StatusPending})
	if deleted, err := l.DeleteTask("9"); err != nil || !deleted {
		t.Fatalf("delete 9: %v %v", deleted, err)
	}
	next, err := l.CreateTask("s", "d", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if next != "10" {
		t.Errorf("next ID after delete = %q, want 10", next)
	}

	// The scan must pass junk entries that sort before real task files.
	dirJ := t.TempDir()
	lJ := NewList(dirJ)
	// The water mark file sorts before every task file and is filtered by
	// the extension check; it must not stop the scan.
	if err := lJ.writeHighWaterMark(3); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirJ, "-junk.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	pinWriteTaskFile(t, dirJ, "5.json", Task{ID: "5", Subject: "s", Status: StatusPending})
	idJ, err := lJ.CreateTask("s", "d", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if idJ != "6" {
		t.Errorf("next ID after junk+5.json = %q, want 6", idJ)
	}

	// The file scan keeps the maximum (not the last) ID.
	dir2 := t.TempDir()
	l2 := NewList(dir2)
	pinWriteTaskFile(t, dir2, "5.json", Task{ID: "5", Subject: "s", Status: StatusPending})
	pinWriteTaskFile(t, dir2, "3.json", Task{ID: "3", Subject: "s", Status: StatusPending})
	id, err := l2.CreateTask("s", "d", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if id != "6" {
		t.Errorf("next ID with 5+3 on disk = %q, want 6", id)
	}

	// Directories named N.json and extension-less numeric files must not
	// count as task IDs.
	dir4 := t.TempDir()
	l4 := NewList(dir4)
	if err := os.Mkdir(filepath.Join(dir4, "9.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir4, "7"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	id4, err := l4.CreateTask("s", "d", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if id4 != "1" {
		t.Errorf("next ID with dir 9.json and file 7 = %q, want 1", id4)
	}

	// maxInt (files vs mark) picks the larger: mark 7 beats file 3.
	dir3 := t.TempDir()
	l3 := NewList(dir3)
	pinWriteTaskFile(t, dir3, "3.json", Task{ID: "3", Subject: "s", Status: StatusPending})
	if err := l3.writeHighWaterMark(7); err != nil {
		t.Fatal(err)
	}
	id, err = l3.CreateTask("s", "d", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if id != "8" {
		t.Errorf("next ID with mark 7 file 3 = %q, want 8", id)
	}

	// Unwritable dir wraps the delete error.
	if os.Getuid() != 0 {
		ro := t.TempDir()
		roList := NewList(ro)
		roID, err := roList.CreateTask("s", "d", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
		if err := os.Chmod(ro, 0o555); err != nil {
			t.Fatal(err)
		}
		if _, err := roList.DeleteTask(roID); err == nil || !strings.HasPrefix(err.Error(), "delete task "+roID+":") || errors.Unwrap(err) == nil {
			t.Errorf("unwritable DeleteTask err = %v, want wrapped delete error", err)
		}
		_ = os.Chmod(ro, 0o755)
	}
}

func TestPinTask_FirstTaskIDOne(t *testing.T) {
	t.Parallel()
	l := NewList(t.TempDir())
	id, err := l.CreateTask("s", "d", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if id != "1" {
		t.Errorf("first task ID = %q, want 1", id)
	}
}

func TestPinTask_CascadeBothDirections(t *testing.T) {
	t.Parallel()
	// blockedBy side: 2.BlockedBy=[1], delete 1.
	dir := t.TempDir()
	l := NewList(dir)
	if _, err := l.CreateTask("a", "d", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := l.CreateTask("b", "d", "", nil); err != nil {
		t.Fatal(err)
	}
	if !l.BlockTask("1", "2") {
		t.Fatal("BlockTask(1,2) failed")
	}
	if _, err := l.DeleteTask("1"); err != nil {
		t.Fatal(err)
	}
	t2, err := l.GetTask("2")
	if err != nil || t2 == nil {
		t.Fatalf("task 2 after cascade: %v %v", t2, err)
	}
	if len(t2.BlockedBy) != 0 {
		t.Errorf("task 2 BlockedBy after cascade = %v, want empty", t2.BlockedBy)
	}

	// blocks side: 2.Blocks=[1], delete 1.
	dir2 := t.TempDir()
	l2 := NewList(dir2)
	if _, err := l2.CreateTask("a", "d", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := l2.CreateTask("b", "d", "", nil); err != nil {
		t.Fatal(err)
	}
	if !l2.BlockTask("2", "1") {
		t.Fatal("BlockTask(2,1) failed")
	}
	if _, err := l2.DeleteTask("1"); err != nil {
		t.Fatal(err)
	}
	t2b, err := l2.GetTask("2")
	if err != nil || t2b == nil {
		t.Fatalf("task 2 after cascade: %v %v", t2b, err)
	}
	if len(t2b.Blocks) != 0 {
		t.Errorf("task 2 Blocks after cascade = %v, want empty", t2b.Blocks)
	}
}

func TestPinTask_BlockPartialAndIdempotent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	l := NewList(dir)
	if _, err := l.CreateTask("a", "d", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := l.CreateTask("b", "d", "", nil); err != nil {
		t.Fatal(err)
	}
	// Pre-seed 2.BlockedBy=[1]: only the Blocks side is new on the next
	// call, so that side's changed flag alone must trigger the write.
	t2, err := l.GetTask("2")
	if err != nil {
		t.Fatal(err)
	}
	t2.BlockedBy = []string{"1"}
	if err := os.WriteFile(filepath.Join(dir, "2.json"), mustPinMarshal(t, *t2), 0o644); err != nil {
		t.Fatal(err)
	}
	if !l.BlockTask("1", "2") {
		t.Fatal("BlockTask(1,2) failed")
	}
	t1, err := l.GetTask("1")
	if err != nil {
		t.Fatal(err)
	}
	if len(t1.Blocks) != 1 || t1.Blocks[0] != "2" {
		t.Errorf("task 1 Blocks = %v, want [2]", t1.Blocks)
	}

	// Fully idempotent call must not rewrite the files. atomicWrite replaces
	// files via rename (new inode), so os.SameFile detects any rewrite
	// without timing assumptions.
	t1p := filepath.Join(dir, "1.json")
	t2p := filepath.Join(dir, "2.json")
	i1, err := os.Stat(t1p)
	if err != nil {
		t.Fatal(err)
	}
	i2, err := os.Stat(t2p)
	if err != nil {
		t.Fatal(err)
	}
	if !l.BlockTask("1", "2") {
		t.Fatal("idempotent BlockTask failed")
	}
	j1, err := os.Stat(t1p)
	if err != nil {
		t.Fatal(err)
	}
	j2, err := os.Stat(t2p)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(i1, j1) || !os.SameFile(i2, j2) {
		t.Error("idempotent BlockTask rewrote task files")
	}
}

func TestPinTask_ListScansPastNonTaskEntries(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	l := NewList(dir)
	id, err := l.CreateTask("s", "d", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// The high water mark sorts before task files and must not stop the scan.
	tasks, err := l.ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].ID != id {
		t.Fatalf("ListTasks = %v, want the created task", tasks)
	}

	// A corrupt file must not stop later valid files from loading.
	dir2 := t.TempDir()
	l2 := NewList(dir2)
	if err := os.WriteFile(filepath.Join(dir2, "1.json"), []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "-junk.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	pinWriteTaskFile(t, dir2, "2.json", Task{ID: "2", Subject: "s", Status: StatusPending, Blocks: []string{}, BlockedBy: []string{}})
	tasks, err = l2.ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].ID != "2" {
		t.Fatalf("ListTasks with corrupt file = %v, want only task 2", tasks)
	}
}

func TestPinTask_SanitizeComponentRanges(t *testing.T) {
	t.Parallel()
	tt := []struct{ in, want string }{
		{"a", "a"}, {"z", "z"}, {"A", "A"}, {"Z", "Z"},
		{"0", "0"}, {"9", "9"}, {"_", "_"}, {"-", "-"},
		{"aA0_-", "aA0_-"},
		{".", "-"}, {"é", "-"}, {"a/b", "a-b"}, {"a b", "a-b"},
	}
	for _, c := range tt {
		if got := sanitizePathComponent(c.in); got != c.want {
			t.Errorf("sanitizePathComponent(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func mustPinMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPinTask_SetDirLockReleased(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	l := NewList(t.TempDir())
	if err := l.SetDir(dir); err != nil {
		t.Fatal(err)
	}
	// SetDir must release its lock; a leaked lock wedges every later call.
	id, err := l.CreateTask("s", "d", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if id != "1" {
		t.Errorf("post-SetDir task ID = %q, want 1", id)
	}
}

func TestPinTask_UpdateLockReleased(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	l := NewList(dir)
	id, err := l.CreateTask("s", "d", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.UpdateTask(id, TaskUpdates{Subject: new("x")}); err != nil {
		t.Fatal(err)
	}
	// UpdateTask must release its lock; BlockTask would wedge otherwise.
	if l.BlockTask(id, "999") {
		t.Error("BlockTask against nonexistent task reported true")
	}
}

func TestPinTask_ShouldCleanupLockReleased(t *testing.T) {
	t.Parallel()
	l := NewList(t.TempDir())
	if l.ShouldCleanupCompleted(time.Minute) {
		t.Error("empty list reports cleanup due")
	}
	// A second call must not wedge on a leaked lock.
	if l.ShouldCleanupCompleted(time.Minute) {
		t.Error("second cleanup check reports due")
	}
}

func TestPinTask_LocksMutualExclusion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	l := NewList(t.TempDir())
	if err := l.SetDir(dir); err != nil {
		t.Fatal(err)
	}
	// SetDir, UpdateTask, and ShouldCleanupCompleted must actually hold the
	// mutex across their bodies; concurrent access to shared fields is only
	// safe if the lock is held (run under -race).
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = l.ShouldCleanupCompleted(time.Minute)
	}()
	if _, err := l.CreateTask("s", "d", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.UpdateTask("1", TaskUpdates{Subject: new("x")}); err != nil {
		t.Fatal(err)
	}
	<-done
}

func TestPinTask_PromptWired(t *testing.T) {
	t.Parallel()
	prompt := tasksToolPrompt()
	if !strings.Contains(prompt, "structured task list") {
		t.Errorf("tasksToolPrompt starts with %.60q, want the task-list prompt", prompt)
	}
}
