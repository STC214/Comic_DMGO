package main

import (
	"testing"
	"time"
)

func TestTaskQueueCountsOnlyLiveTasks(t *testing.T) {
	m := NewManager()
	m.running = m.concurrency
	m.Start()
	defer m.Quit()
	const url = "https://myreadingmanga.info/queue-fixture/"
	task := m.AddTask(url, "", t.TempDir(), false, false)
	wait := func(want int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			m.mu.Lock()
			got := len(m.pending)
			m.mu.Unlock()
			if got == want {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("scheduler never reached pending count %d", want)
	}
	verify := func(want int) {
		t.Helper()
		s := m.Snapshot()
		if s.Queue != want || s.Counts.Queued != want {
			t.Fatalf("displayed %d, task count %d, want %d", s.Queue, s.Counts.Queued, want)
		}
	}
	wait(1)
	verify(1)
	for i := 0; i < 4; i++ {
		if !m.Pause(task.ID) {
			t.Fatal("pause failed")
		}
		verify(0)
		wait(0)
		if !m.Resume(task.ID) {
			t.Fatal("resume failed")
		}
		verify(1)
		wait(1)
	}
	// A stale notification followed by another task is drained in order.
	// When the second task reaches pending, the first must still occur once.
	m.queue <- task.ID
	m.AddTask(url+"another/", "", t.TempDir(), false, false)
	wait(2)
	m.mu.Lock()
	pending := append([]int(nil), m.pending...)
	m.mu.Unlock()
	if pending[0] == pending[1] {
		t.Fatalf("duplicate pending IDs: %v", pending)
	}
	verify(2)
}
