package main

import (
	"sync"
	"testing"
	"time"
)

type retryCloseGate struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *retryCloseGate) Close() {
	g.once.Do(func() {
		close(g.entered)
		<-g.release
	})
}

func TestRetryDoesNotRequeueAfterCancelDuringCleanup(t *testing.T) {
	m := NewManager()
	task := m.AddTask("https://example.invalid/retry-fixture", "", t.TempDir(), false, false)
	gate := &retryCloseGate{entered: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate.release) }) }
	defer release()
	if !m.setState(task.ID, TaskRunning, .2, "fixture active") || !m.registerActiveWorker(task.ID, gate) ||
		!m.setState(task.ID, TaskError, .2, "fixture failed before browser cleanup") {
		t.Fatal("fixture could not reach terminal state with cleanup outstanding")
	}
	first := make(chan bool, 1)
	go func() { first <- m.Retry(task.ID) }()
	select {
	case <-gate.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("retry did not start cleanup")
	}
	m.mu.Lock()
	m.pending = append(m.pending, task.ID) // simulate a stale enqueue notification
	claimed := m.claimTaskLocked()
	m.mu.Unlock()
	if claimed != 0 {
		t.Errorf("scheduler claimed task %d before retry cleanup finished", claimed)
	}
	if m.Retry(task.ID) {
		t.Error("duplicate retry was accepted while cleanup was still underway")
	}
	if !m.Cancel(task.ID) {
		t.Error("user could not cancel the pending retry")
	}
	release()
	select {
	case queued := <-first:
		if queued {
			t.Error("older retry scheduled work after cancellation")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("retry did not finish cleanup")
	}
	got, _ := m.taskCopy(task.ID)
	if got.State != TaskError || got.Detail != "cancelled" || m.Snapshot().Queue != 0 {
		t.Fatalf("cancelled task became runnable again: %+v", got)
	}
}

func TestCanonicalTaskURLDoesNotTrimEncodedSlash(t *testing.T) {
	const base = "https://myreadingmanga.info/title"
	encoded := base + "%2F"
	if canonicalTaskURL(encoded) == canonicalTaskURL(base) {
		t.Errorf("literal URL key %q collided with encoded path %q", base, encoded)
	}
	if canonicalTaskURL(base+"/") != canonicalTaskURL(base) {
		t.Error("ordinary trailing slash stopped matching")
	}
	if canonicalTaskURL(encoded+"/#reader") != canonicalTaskURL(encoded) {
		t.Error("literal slash after an encoded slash was not normalized")
	}
	m := NewManager()
	m.AddTask(base, "", t.TempDir(), false, false)
	if match := m.FindTaskByURL(encoded); match != nil {
		t.Fatalf("duplicate prompt would match a different encoded URL: %q", match.URL)
	}
}
