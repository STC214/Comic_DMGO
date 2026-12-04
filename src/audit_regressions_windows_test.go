//go:build windows

package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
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
		raw, err := os.ReadFile(filepath.Join(root, ".comic-pages", "0001.json"))
		pageRecord, managed := readMyreadingPageRecord(raw, 0)
		if err != nil || !managed || pageRecord.Name != "0001.png" {
			t.Fatalf("failed replacement damaged existing provenance: %v", err)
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

func TestAuditTaskIDsStayValidAcrossImportAndRestore(t *testing.T) {
	m := NewManager()
	first := m.AddTask("https://myreadingmanga.info/first/", "first", "", true, false)
	first.Title = "caller-local change"
	if got := m.Snapshot().Tasks[0].Title; got != "first" {
		t.Fatalf("AddTask returned manager-owned data: %q", got)
	}
	result := m.ImportHistoryTasks([]*Task{
		{ID: math.MaxInt - 1, URL: "https://myreadingmanga.info/high/"},
		{ID: math.MaxInt, URL: "https://myreadingmanga.info/overflow/"},
	})
	if result.Imported != 2 {
		t.Fatalf("import result: %+v", result)
	}
	snapshot := m.Snapshot()
	if snapshot.NextID != 3 {
		t.Fatalf("next ID after extreme history IDs: %d", snapshot.NextID)
	}
	reopened := NewManager()
	reopened.RestoreFromPersistedState(&persistedAppState{Tasks: snapshot.Tasks, NextTaskID: snapshot.NextID})
	fresh := reopened.AddTask("https://myreadingmanga.info/next/", "next", "", true, false)
	if fresh.ID != 3 || len(reopened.Snapshot().Tasks) != 4 {
		t.Fatalf("restored tasks were overwritten or assigned invalid IDs: %+v", reopened.Snapshot())
	}
}

func TestAuditStateVersionProtectsFutureAndNull(t *testing.T) {
	for _, raw := range []string{`null`, `{"version":999,"tasks":[],"futureArchive":{"keep":true}}`, `{"version":-1}`, `{}`, `{"futureArchive":{"keep":true}}`} {
		if state, err := parsePersistedAppState([]byte(raw)); err == nil || state != nil {
			t.Fatalf("unsupported state %s was accepted: %v", raw, err)
		}
	}
	for _, raw := range []string{`{"version":5,"tasks":[]}`, `{"version":1,"tasks":[]}`, `{"tasks":[]}`} {
		if state, err := parsePersistedAppState([]byte(raw)); err != nil || state == nil {
			t.Fatalf("compatible state %s rejected: %v", raw, err)
		}
	}
}

type auditLateImageBrowser struct {
	fakeMyreadingBrowser
	image  []byte
	cancel context.CancelFunc
}

func (b *auditLateImageBrowser) Resource(context.Context, string, func(int64)) ([]byte, string, error) {
	b.cancel()
	return b.image, "image/png", nil
}

func TestAuditCancellationStopsPagePublication(t *testing.T) {
	data := auditPagePNG(t, color.RGBA{A: 255})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(data)
	}))
	defer server.Close()
	for _, method := range []string{"browser", "http"} {
		t.Run(method, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var browser myreadingBrowser
			onTransfer := func(int64) { cancel() }
			if method == "browser" {
				browser = &auditLateImageBrowser{image: data, cancel: cancel}
				onTransfer = nil
			}
			out := t.TempDir()
			ticks := 0
			n, _, err := downloadMyreadingImages(ctx, browser, []string{server.URL + "/a.png"}, server.URL, out, nil, 1, func(int, int, int64, int64) { ticks++ }, onTransfer)
			if n != 0 || !errors.Is(err, context.Canceled) || ticks != 0 {
				t.Fatalf("canceled result: pages=%d progress=%d err=%v", n, ticks, err)
			}
			for _, path := range []string{"0001.png", filepath.Join(".comic-pages", "0001.json")} {
				if _, err := os.Stat(filepath.Join(out, path)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("cancellation left %s: %v", path, err)
				}
			}
			if entries, err := filepath.Glob(filepath.Join(out, ".download-page-*")); err != nil || len(entries) != 0 {
				t.Fatalf("cancellation leaked staging: %v %v", entries, err)
			}
		})
	}
}

func TestAuditRepairPageRetiresOnlyItsOldImage(t *testing.T) {
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewRGBA(image.Rect(0, 0, 4, 4)), nil); err != nil {
		t.Fatal(err)
	}
	pngData := auditPagePNG(t, color.RGBA{A: 255})
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if count.Add(1) == 1 {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngData)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(jpg.Bytes())
	}))
	defer server.Close()
	out := t.TempDir()
	load := func() {
		n, _, err := downloadMyreadingImages(context.Background(), nil, []string{server.URL + "/media"}, server.URL, out, nil, 1, func(int, int, int64, int64) {}, nil)
		if n != 1 || err != nil {
			t.Fatalf("expected one image: %d %v", n, err)
		}
	}
	load()
	if err := os.WriteFile(filepath.Join(out, "0001.png"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(out, "0001.gif")
	if err := os.WriteFile(unrelated, []byte("user file"), 0600); err != nil {
		t.Fatal(err)
	}
	load()
	load() // the new JPEG remains resumable without another request
	if count.Load() != 2 {
		t.Fatalf("new image not reused: %d requests", count.Load())
	}
	if _, err := os.Stat(filepath.Join(out, "0001.png")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old managed page remains: %v", err)
	}
	if got, err := os.ReadFile(unrelated); err != nil || string(got) != "user file" {
		t.Fatalf("unrelated file changed: %v", err)
	}
}

func TestAuditPageCommitRestoresOldImageAndProvenance(t *testing.T) {
	for _, step := range []string{"image", "record", "cancel", "unmanaged"} {
		t.Run(step, func(t *testing.T) {
			root := t.TempDir()
			out := filepath.Join(root, "comic")
			records := filepath.Join(out, ".comic-pages")
			if err := os.MkdirAll(records, 0755); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(records, "0001.json")
			old := filepath.Join(out, "0001.png")
			staged := filepath.Join(out, ".download-page-fixture")
			dest := filepath.Join(out, "0001.jpg")
			for path, body := range map[string]string{marker: "old provenance", old: "old image", staged: "new image"} {
				if err := os.WriteFile(path, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if step == "unmanaged" {
				if err := os.WriteFile(dest, []byte("user image"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			simulated := errors.New("fixture rename failure")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			err := replaceMyreadingPage(ctx, staged, out, marker, "0001.jpg", "0001.png", [32]byte{1}, func(from, to string) error {
				if (step == "image" && from == staged) || (step == "record" && filepath.Base(from) == "new.json") {
					return simulated
				}
				if step == "cancel" && from == old {
					cancel()
				}
				return os.Rename(from, to)
			})
			if err == nil || (step == "cancel" && !errors.Is(err, context.Canceled)) {
				t.Fatalf("unexpected outcome: %v", err)
			}
			for path, body := range map[string]string{marker: "old provenance", old: "old image"} {
				got, err := os.ReadFile(path)
				if err != nil || string(got) != body {
					t.Fatalf("%s not restored: bytes=%q err=%v", filepath.Base(path), got, err)
				}
			}
			data, err := os.ReadFile(dest)
			if step == "unmanaged" {
				if err != nil || string(data) != "user image" {
					t.Fatalf("unmanaged image was replaced: %q %v", data, err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rollback left destination: %v", err)
			}
			if staging, err := filepath.Glob(filepath.Join(records, ".page-commit-*")); err != nil || len(staging) != 0 {
				t.Fatalf("rolled-back staging remains: %v %v", staging, err)
			}
		})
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
