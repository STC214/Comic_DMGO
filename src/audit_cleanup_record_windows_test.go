package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestResumeRecordWithExtraSourceBytesIsRevalidated(t *testing.T) {
	out := t.TempDir()
	png := testPNGBytes(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer server.Close()
	rawURL := server.URL + "/page.png"
	recordDir := filepath.Join(out, ".comic-pages")
	if err := os.Mkdir(recordDir, 0700); err != nil {
		t.Fatal(err)
	}
	page, marker := filepath.Join(out, "0001.png"), filepath.Join(recordDir, "0001.json")
	source := sha256.Sum256([]byte(server.URL + "\x00" + rawURL))
	record := myreadingPageRecord{Source: source, Name: "0001.png", Digest: fmtSHA(png), Validation: myreadingImageValidationVersion}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	cut := bytes.IndexByte(raw, ']')
	if cut < 0 {
		t.Fatal("fixture has no source array")
	}
	edited := append(append(bytes.Clone(raw[:cut]), []byte(",123")...), raw[cut:]...)
	if err := os.WriteFile(page, png, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, edited, 0600); err != nil {
		t.Fatal(err)
	}
	n, _, err := downloadMyreadingImages(context.Background(), nil, []string{rawURL}, server.URL, out, nil, 1, func(int, int, int64, int64) {}, nil)
	if n != 1 || err != nil || requests.Load() != 1 {
		t.Fatalf("malformed source record bypassed revalidation: pages=%d requests=%d err=%v", n, requests.Load(), err)
	}
	got, err := os.ReadFile(marker)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("marker was not repaired: %v", err)
	}
}

func TestPageRecordAndJournalRequireExactSourceArray(t *testing.T) {
	record := myreadingPageRecord{Source: [32]byte{1}, Name: "0001.png"}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := readMyreadingPageRecord(raw, 0); !ok || got != record {
		t.Fatalf("valid source rejected: %+v", got)
	}
	cut := bytes.IndexByte(raw, ']')
	for name, malformed := range map[string][]byte{
		"short":        append(bytes.Clone(raw[:cut-2]), raw[cut:]...),
		"null element": bytes.Replace(raw, []byte(",0"), []byte(",null"), 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, ok := readMyreadingPageRecord(malformed, 0); ok {
				t.Error("malformed page record accepted")
			}
			var intent myreadingPageIntent
			journal := append(append([]byte(`{"Page":1,"Next":`), malformed...), '}')
			if err := json.Unmarshal(journal, &intent); err == nil {
				t.Error("journal accepted a malformed nested source")
			}
		})
	}
}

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
