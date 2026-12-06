package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLateSpeedUpdateDoesNotChangeInactiveTask(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "workers"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)

	for _, action := range []string{"pause", "resume while retiring", "cancel"} {
		t.Run(action, func(t *testing.T) {
			m := NewManager()
			task := m.AddTask("https://example.invalid/speed-fixture", "", root, false, false)
			m.mu.Lock()
			claimed := m.claimTaskLocked()
			m.mu.Unlock()
			if claimed != task.ID || !m.setTaskSpeed(task.ID, "实时 1.0 MB/s") {
				t.Fatal("running task did not receive live speed")
			}
			switch action {
			case "pause":
				if !m.Pause(task.ID) {
					t.Fatal("pause failed")
				}
			case "resume while retiring":
				if !m.Pause(task.ID) || !m.Resume(task.ID) {
					t.Fatal("pause/resume failed")
				}
			case "cancel":
				if !m.Cancel(task.ID) {
					t.Fatal("cancel failed")
				}
			}
			before, _ := m.taskCopy(task.ID)
			accepted := m.setTaskSpeed(task.ID, "实时 2.0 MB/s")
			after, _ := m.taskCopy(task.ID)
			if accepted || before != after || after.SpeedText != "" {
				t.Errorf("late progress updated inactive task: state=%s accepted=%v speed=%q", after.State, accepted, after.SpeedText)
			}
		})
	}
}

func TestRestorePausedTaskDoesNotShowPreviousLiveSpeed(t *testing.T) {
	m := NewManager()
	history := &persistedAppState{Tasks: []*Task{
		{ID: 1, State: TaskRunning, SpeedText: "实时 4.0 MB/s"},
		{ID: 2, State: TaskPaused, SpeedText: "实时 2.0 MB/s"},
		{ID: 3, State: TaskDone, SpeedText: "平均 1.0 MB/s"},
	}}
	m.RestoreFromPersistedState(history)
	for _, id := range []int{1, 2} {
		got, ok := m.taskCopy(id)
		if !ok || got.State != TaskPaused || got.SpeedText != "" {
			t.Errorf("restored paused task %d still shows live speed: state=%s speed=%q", id, got.State, got.SpeedText)
		}
	}
	got, _ := m.taskCopy(3)
	if got.SpeedText != "平均 1.0 MB/s" || history.Tasks[0].SpeedText != "实时 4.0 MB/s" {
		t.Fatal("completed average or original history was changed")
	}
}

func TestFinalSpeedRecordedOnlyWithAcceptedTerminalTransition(t *testing.T) {
	const average = "平均 1.0 MB/s"
	m := NewManager()
	m.tasks[1] = &Task{ID: 1, State: TaskRunning, SpeedText: "实时 2.0 MB/s"}
	m.tasks[2] = &Task{ID: 2, State: TaskError, Detail: "cancelled"}
	if !m.setStateWithFinalSpeed(1, TaskDone, 1, "done", average) {
		t.Fatal("valid completion was rejected")
	}
	if m.setStateWithFinalSpeed(2, TaskDone, 1, "late completion", average) {
		t.Fatal("late completion was accepted after cancel")
	}
	success, _ := m.taskCopy(1)
	stopped, _ := m.taskCopy(2)
	if success.State != TaskDone || success.SpeedText != average || stopped.Detail != "cancelled" || stopped.SpeedText != "" {
		t.Fatalf("wrong completed or cancelled speed: %q / %q", success.SpeedText, stopped.SpeedText)
	}
}
