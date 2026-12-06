package main

import (
	"slices"
	"sync"
	"testing"
	"time"
)

func TestClearCompletedPreservesFailedTasksForRetry(t *testing.T) {
	m := NewManager()
	dir := t.TempDir()
	states := []TaskState{TaskQueued, TaskPaused, TaskDone, TaskError, TaskRunning, TaskWaitingVerification}
	ids := make(map[TaskState]int, len(states))
	var wantOrder []int
	for _, state := range states {
		task := m.AddTask("https://example.invalid/fixture/"+string(state), "", dir, false, false)
		ids[state] = task.ID
		if !m.setState(task.ID, state, .5, "fixture "+string(state)) {
			t.Fatalf("setup state %s", state)
		}
		if state != TaskDone {
			wantOrder = append(wantOrder, task.ID)
		}
	}
	slices.Reverse(wantOrder) // AddTask displays newest first.

	m.ClearCompleted()
	if _, kept := m.taskCopy(ids[TaskDone]); kept {
		t.Error("completed task was not removed")
	}
	if got, kept := m.taskCopy(ids[TaskError]); !kept || got.State != TaskError || got.Detail != "fixture error" || !canTaskAction(&got, "retry") {
		t.Errorf("failed task is no longer retryable: present=%v state=%q detail=%q", kept, got.State, got.Detail)
	}
	if !slices.Equal(m.order, wantOrder) {
		t.Errorf("task order after clear: got %v, want %v", m.order, wantOrder)
	}
	for _, state := range states {
		if state == TaskDone {
			continue
		}
		got, found := m.taskCopy(ids[state])
		if !found || got.State != state {
			t.Errorf("unrelated task was removed or changed: want=%q present=%v got=%q", state, found, got.State)
		}
	}
}

func TestImportHistoryDoesNotReuseIDDuringDeleteCleanup(t *testing.T) {
	m := NewManager()
	old := m.AddTask("https://example.invalid/old-fixture", "", t.TempDir(), false, false)
	gate := &retryCloseGate{entered: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	release := func() { once.Do(func() { close(gate.release) }) }
	defer release()
	if !m.setState(old.ID, TaskRunning, .2, "fixture active") || !m.registerActiveWorker(old.ID, gate) {
		t.Fatal("failed to set fixture active")
	}
	deleted := make(chan bool, 1)
	go func() { deleted <- m.Delete(old.ID) }()
	select {
	case <-gate.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("delete did not reach browser cleanup")
	}
	const imported = "https://myreadingmanga.info/imported-fixture/"
	if result := m.ImportHistoryTasks([]*Task{{ID: old.ID, URL: imported, State: TaskPaused}}); result.Imported != 1 {
		t.Fatalf("history not imported: %+v", result)
	}
	got := m.FindTaskByURL(imported)
	if got == nil || got.ID == old.ID {
		t.Errorf("history reused task ID %d before prior browser cleanup finished", old.ID)
	}
	release()
	select {
	case ok := <-deleted:
		if !ok {
			t.Fatal("delete failed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("delete did not finish")
	}
	if _, ok := m.taskCopy(old.ID); ok {
		t.Error("deleted task identity was assigned to the imported task")
	}
}

func TestImportHistoryDoesNotReuseIDOfClearedWorker(t *testing.T) {
	m := NewManager()
	old := m.AddTask("https://example.invalid/finishing-fixture", "", t.TempDir(), false, false)
	m.mu.Lock()
	claimed := m.claimTaskLocked()
	m.mu.Unlock()
	if claimed != old.ID || !m.setState(old.ID, TaskDone, 1, "fixture done; worker still unwinding") {
		t.Fatal("failed to set fixture finishing")
	}
	m.ClearCompleted()
	const imported = "https://myreadingmanga.info/second-import-fixture/"
	if result := m.ImportHistoryTasks([]*Task{{ID: old.ID, URL: imported, State: TaskPaused}}); result.Imported != 1 {
		t.Fatalf("history not imported: %+v", result)
	}
	got := m.FindTaskByURL(imported)
	if got == nil || got.ID == old.ID {
		t.Errorf("history reused task ID %d while its worker was unwinding", old.ID)
	}
}

func TestImportHistoryPreservesLiteralDirectoryNames(t *testing.T) {
	m := NewManager()
	glyphs := "\u7039\u5c7e\u579a"
	root := `C:\Fixture\` + glyphs
	out := root + `\comic-1-fixture`
	const imported = "https://myreadingmanga.info/literal-directory-fixture/"
	if result := m.ImportHistoryTasks([]*Task{{ID: 1, URL: imported, State: TaskDone, DownloadRoot: root, OutputDir: out}}); result.Imported != 1 {
		t.Fatalf("history not imported: %+v", result)
	}
	got := m.FindTaskByURL(imported)
	if got == nil || got.DownloadRoot != root || got.OutputDir != out {
		t.Fatalf("import rewrote literal directories, expected %q and %q; task=%+v", root, out, got)
	}
}
