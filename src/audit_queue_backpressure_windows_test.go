package main

import (
	"bytes"
	"io"
	"log"
	"runtime"
	"slices"
	"testing"
	"time"
)

func TestQueueKeepsBurstOrderedBeforeSchedulerStarts(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Quit)
	oldLog := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(oldLog) })
	want := make([]int, 0, 320)
	for range 320 {
		task := m.AddTask("https://example.invalid/local-queue-fixture", "", "", false, false)
		want = append(want, task.ID)
	}
	moved := want[4]
	if !m.Pause(moved) || !m.Resume(moved) {
		t.Fatal("could not pause and requeue fixture")
	}
	want = append(slices.Delete(want, 4, 5), moved)
	m.mu.Lock()
	queued := append([]int(nil), m.pending...)
	m.mu.Unlock()
	if !slices.Equal(queued, want) {
		t.Errorf("registered pending before scheduler start = %d; want %d in enqueue order", len(queued), len(want))
	}
	m.Quit()
	runtime.Gosched()
	stack := make([]byte, 1<<20)
	stack = stack[:runtime.Stack(stack, true)]
	for _, goroutine := range bytes.Split(stack, []byte("\n\n")) {
		if bytes.Contains(goroutine, []byte("[chan send]")) &&
			bytes.Contains(goroutine, []byte("(*Manager).")) &&
			bytes.Contains(goroutine, []byte("comic_downloader")) {
			t.Fatalf("scheduler left a sender blocked after shutdown:\n%s", goroutine)
		}
	}
}

func TestQueueWakeDrainsPreviouslyRegisteredTasks(t *testing.T) {
	m := NewManager()
	defer m.Quit()
	for range 24 {
		// An unsupported local-fixture route ends synchronously without traffic.
		m.AddTask("https://example.invalid/local-queue-fixture", "", "", false, false)
	}
	m.Start()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		s := m.Snapshot()
		if s.Counts.Error == 24 && s.Queue == 0 {
			return
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatalf("a coalesced scheduler wake left unfinished tasks: %+v", s.Counts)
		}
	}
}
