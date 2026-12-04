package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestCancelCleanupBlocksConcurrentRetry(t *testing.T) {
	m := NewManager()
	task := m.AddTask("https://example.invalid/cancel-fixture", "", t.TempDir(), false, false)
	gate := &retryCloseGate{entered: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	release := func() { once.Do(func() { close(gate.release) }) }
	defer release()
	if !m.setState(task.ID, TaskRunning, .2, "fixture active") || !m.registerActiveWorker(task.ID, gate) {
		t.Fatal("cannot set fixture active")
	}
	done := make(chan bool, 1)
	go func() { done <- m.Cancel(task.ID) }()
	select {
	case <-gate.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not start cleanup")
	}
	if m.Retry(task.ID) || m.Snapshot().Queue != 0 {
		t.Error("retry requeued the task while cancellation still owned cleanup")
	}
	release()
	select {
	case cancelled := <-done:
		if !cancelled {
			t.Fatal("cancel failed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not finish cleanup")
	}
	if !m.Retry(task.ID) || m.Snapshot().Queue != 1 {
		t.Fatal("retry did not become available after cleanup")
	}
}

func TestResumeRecordCannotSilentlyChooseDuplicateField(t *testing.T) {
	record := myreadingPageRecord{Source: [32]byte{1}, Name: "0001.png"}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := readMyreadingPageRecord(raw, 0); !ok {
		t.Fatal("valid record rejected")
	}
	raw = append(raw[:len(raw)-1], []byte(`,"name":"0001.webp"}`)...)
	if got, ok := readMyreadingPageRecord(raw, 0); ok {
		t.Fatalf("ambiguous record accepted with name %q", got.Name)
	}
}

func TestAmbiguousPageJournalLeavesFilesUntouched(t *testing.T) {
	out := t.TempDir()
	recordDir := filepath.Join(out, ".comic-pages")
	journal := filepath.Join(recordDir, ".page-commit-fixture")
	if err := os.MkdirAll(journal, 0700); err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(out, "0001.png")
	marker := filepath.Join(recordDir, "0001.json")
	if err := os.WriteFile(final, testPNGBytes(t), 0600); err != nil {
		t.Fatal(err)
	}
	if err := saveMyreadingPageIntent(journal, final, out, marker, "0001.png", "", [32]byte{1}); err != nil {
		t.Fatal(err)
	}
	intent := filepath.Join(journal, pageIntentFile)
	raw, err := os.ReadFile(intent)
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw[:len(raw)-1], []byte(`,"page":1}`)...)
	if err = os.WriteFile(intent, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = recoverMyreadingPageCommit(out, recordDir, journal); err == nil {
		t.Error("ambiguous journal was used")
	}
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("ambiguous journal published a marker: %v", err)
	}
	if _, err = os.Stat(intent); err != nil {
		t.Errorf("ambiguous journal was not preserved: %v", err)
	}
}
