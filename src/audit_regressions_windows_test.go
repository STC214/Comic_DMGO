//go:build windows

package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
)

func auditPagePNG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.SetRGBA(0, 0, c)
	var data bytes.Buffer
	if err := png.Encode(&data, img); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func TestAuditPageProvenanceAndCompleteDecode(t *testing.T) {
	a := auditPagePNG(t, color.RGBA{R: 255, A: 255})
	b := auditPagePNG(t, color.RGBA{B: 255, A: 255})
	var count atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.Header().Set("Content-Type", "image/png")
		switch r.URL.Path {
		case "/a.png":
			_, _ = w.Write(a)
		case "/b.png":
			_, _ = w.Write(b)
		case "/short.png":
			_, _ = w.Write(b[:33])
		case "/large.png":
			w.Header().Set("Content-Length", strconv.Itoa(maxMyreadingImageBytes+1))
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer s.Close()
	root := t.TempDir()
	load := func(page string) (int, error) {
		done, _, err := downloadMyreadingImages(context.Background(), nil, []string{s.URL + page}, s.URL, root, nil, 1, func(int, int, int64, int64) {}, nil)
		return done, err
	}
	for _, page := range []string{"/a.png", "/b.png", "/b.png"} {
		if n, err := load(page); err != nil || n != 1 {
			t.Fatalf("%s count=%d err=%v", page, n, err)
		}
	}
	got, err := os.ReadFile(filepath.Join(root, "0001.png"))
	if err != nil || !bytes.Equal(got, b) || count.Load() != 2 {
		t.Fatalf("incorrect reuse: requests=%d err=%v", count.Load(), err)
	}
	for _, page := range []string{"/short.png", "/large.png"} {
		if n, err := load(page); err == nil || n != 0 {
			t.Fatalf("accepted rejected page %s: count=%d err=%v", page, n, err)
		}
		if _, err := os.Stat(filepath.Join(root, ".comic-pages", "0001.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("failed page gained provenance: %v", err)
		}
	}
	task := Task{ID: 7, URL: s.URL + "/comic"}
	first := myreadingTaskOutputDir(root, "Same Title", task, []string{"a", "b"})
	if first == myreadingTaskOutputDir(root, "Same Title", task, []string{"b", "a"}) {
		t.Fatal("changed page order reused output directory")
	}
	task.ID++
	if first == myreadingTaskOutputDir(root, "Same Title", task, []string{"a", "b"}) {
		t.Fatal("different task reused output directory")
	}
}

type auditClosedWorker struct{ closed atomic.Bool }

func (w *auditClosedWorker) Close() { w.closed.Store(true) }

func TestAuditLateWorkerAndResumeSerialization(t *testing.T) {
	m := NewManager()
	m.tasks[1] = &Task{ID: 1, State: TaskQueued}
	m.tasks[2] = &Task{ID: 2, State: TaskQueued}
	m.pending = []int{1, 2}
	if got := m.claimTaskLocked(); got != 1 {
		t.Fatalf("first task=%d", got)
	}
	if !m.Pause(1) {
		t.Fatal("pause failed")
	}
	w := &auditClosedWorker{}
	if m.registerActiveWorker(1, w) || !w.closed.Load() {
		t.Fatal("late worker escaped pause")
	}
	if !m.Resume(1) {
		t.Fatal("resume failed")
	}
	m.pending = append([]int{<-m.queue}, m.pending...)
	if got := m.claimTaskLocked(); got != 2 {
		t.Fatalf("resuming task blocked unrelated task: %d", got)
	}
	if m.setState(1, TaskError, 0, "stale attempt") {
		t.Fatal("stale attempt overwrote queued resume")
	}
	delete(m.runningIDs, 1)
	if got := m.claimTaskLocked(); got != 1 {
		t.Fatalf("resumed task not reclaimed: %d", got)
	}
	m.CloseActiveWorkers()
	w = &auditClosedWorker{}
	if m.registerActiveWorker(1, w) || !w.closed.Load() {
		t.Fatal("late worker escaped shutdown")
	}
}

func TestAuditCorruptStateDisablesSave(t *testing.T) {
	previous := persistedStateReadOnly.Swap(true)
	defer persistedStateReadOnly.Store(previous)
	if err := savePersistedAppState(&persistedAppState{}); err == nil {
		t.Fatal("write guard cleared without recovery")
	}
}

func TestAuditStateDirectoryAllowsOneWriter(t *testing.T) {
	dir := t.TempDir()
	h, err := lockAppStateDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	if duplicate, err := lockAppStateDirectory(dir); err == nil {
		unlockAppStateDirectory(duplicate)
		unlockAppStateDirectory(h)
		t.Fatal("two app instances can write the same task state")
	}
	unlockAppStateDirectory(h)
	h, err = lockAppStateDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	unlockAppStateDirectory(h)
}

func TestAuditChromiumSwapRestoresOldDirectory(t *testing.T) {
	root := t.TempDir()
	old, staged, backup := filepath.Join(root, "current"), filepath.Join(root, "staged"), filepath.Join(root, "backup")
	for _, p := range []string{old, staged} {
		if err := os.Mkdir(p, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(old, "old"), []byte("proof"), 0600); err != nil {
		t.Fatal(err)
	}
	simulated := errors.New("test swap failure")
	keep, err := swapChromiumDir(old, staged, backup, func(from, to string) error {
		if from == staged {
			return simulated
		}
		return os.Rename(from, to)
	})
	if keep || !errors.Is(err, simulated) {
		t.Fatalf("swap keep=%t err=%v", keep, err)
	}
	if got, err := os.ReadFile(filepath.Join(old, "old")); err != nil || string(got) != "proof" {
		t.Fatalf("old installation not restored: %s %v", got, err)
	}
}
