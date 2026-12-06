//go:build windows

package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAcceptancePageLimitWithStaleAndValidNextLinks(t *testing.T) {
	const work = "https://myreadingmanga.info/local-page-limit/"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	defer server.Close()
	visits := 0
	root := flowFixSetup(t, `{"maxPages":2,"requestDelayMs":0}`, func() myreadingBrowser {
		return &flowFixBrowser{snapshot: func(context.Context) (myreadingSnapshot, error) {
			visits++
			switch visits {
			case 1:
				return myreadingSnapshot{URL: work, Images: []string{server.URL + "/1.png"}, NextURLs: []string{work + "2/"}}, nil
			case 2:
				return myreadingSnapshot{URL: work + "2/", Images: []string{server.URL + "/2.png"}, NextURLs: []string{work, work + "3/"}}, nil
			default:
				t.Errorf("visited a page beyond the limit")
				return myreadingSnapshot{}, nil
			}
		}}
	})
	m := NewManager()
	task := m.AddTask(work, "", root, false, false)
	m.runGoMyreadingTask(task.ID, *task, siteAdapter{name: "page-limit-fixture"})
	got, _ := m.taskCopy(task.ID)
	if visits != 2 || requests.Load() != 0 || got.OutputDir != "" || got.State != TaskError || !strings.Contains(got.Detail, "reader page limit reached (2)") {
		t.Fatalf("visits=%d image requests=%d output=%q state=%s detail=%q", visits, requests.Load(), got.OutputDir, got.State, got.Detail)
	}
	t.Log("two pages visited; no image requested or committed; remaining genuine next link reported as page limit")
}

func TestAcceptanceResumeDuringShutdownSurvivesReopen(t *testing.T) {
	const child = "COMIC_AUDIT_REOPEN_PAUSED_STATE"
	if os.Getenv(child) == "1" {
		state, err := loadPersistedAppState()
		if err != nil || state == nil || len(state.Tasks) != 1 || state.Tasks[0].State != TaskPaused {
			t.Fatalf("reopened disk state=%+v err=%v", state, err)
		}
		m := NewManager()
		m.RestoreFromPersistedState(state)
		m.mu.Lock()
		id := m.claimTaskLocked()
		m.mu.Unlock()
		got := m.Snapshot()
		if id != 0 || got.Queue != 0 || got.Counts.Paused != 1 || got.Tasks[0].Detail != "paused" {
			t.Fatalf("reopened pending=%d counts=%+v tasks=%+v", id, got.Counts, got.Tasks)
		}
		t.Log("new process read paused state and scheduler had no task to claim")
		return
	}
	root := t.TempDir()
	t.Chdir(root)
	if err := os.Mkdir("workers", 0700); err != nil {
		t.Fatal(err)
	}
	m := NewManager()
	task := m.AddTask("https://myreadingmanga.info/local-shutdown-reopen/", "", root, false, false)
	if !m.Pause(task.ID) {
		t.Fatal("fixture task did not pause")
	}
	started := make(chan int, 1)
	release, done := make(chan struct{}), make(chan struct{})
	m.activeWorkers[task.ID+1] = &auditShutdownWorker{started: started, release: release, id: task.ID + 1}
	go func() { m.Quit(); close(done) }()
	var releaseOnce sync.Once
	finish := func() {
		releaseOnce.Do(func() { close(release) })
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("shutdown did not finish after worker cleanup")
		}
	}
	defer finish()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not begin worker cleanup")
	}
	resumed := m.Resume(task.ID)
	snap := m.Snapshot()
	if resumed || snap.Queue != 0 || snap.Counts.Paused != 1 {
		t.Fatalf("during shutdown: resumed=%t queue=%d counts=%+v", resumed, snap.Queue, snap.Counts)
	}
	finish()
	snap = m.Snapshot()
	if err := savePersistedAppState(&persistedAppState{Version: persistedAppStateVersion, NextTaskID: snap.NextID, Tasks: snap.Tasks}); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAcceptanceResumeDuringShutdownSurvivesReopen$", "-test.v")
	cmd.Env = append(os.Environ(), child+"=1")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("new process read paused state")) {
		t.Fatalf("reopen subprocess: %v\n%s", err, out)
	}
	t.Logf("resume rejected while a worker was closing; %s", out)
}

type acceptanceVerificationBrowser struct {
	*flowFixBrowser
	closes int
}

func (b *acceptanceVerificationBrowser) Close() { b.closes++ }

func TestAcceptanceVerificationReturnsImmediatelyAfterConfirmation(t *testing.T) {
	const work = "https://myreadingmanga.info/local-repeated-verification/"
	m := NewManager()
	polls, snapshots, shown := 0, 0, 0
	b := &acceptanceVerificationBrowser{flowFixBrowser: &flowFixBrowser{
		snapshot: func(context.Context) (myreadingSnapshot, error) {
			snapshots++
			return myreadingSnapshot{URL: work, Verification: true}, nil
		},
		current: func(context.Context) (myreadingSnapshot, error) {
			polls++
			tasks := m.Snapshot().Tasks
			if len(tasks) != 1 || tasks[0].State != TaskWaitingVerification {
				t.Error("task was not waiting for verification before confirmation")
			}
			return myreadingSnapshot{URL: work}, nil
		},
		visible: func(show bool) error {
			if show {
				shown++
			}
			return nil
		},
	}}
	root := flowFixSetup(t, `{"maxPages":2,"requestDelayMs":0}`, func() myreadingBrowser { return b })
	task := m.AddTask(work, "", root, false, false)
	m.runGoMyreadingTask(task.ID, *task, siteAdapter{name: "repeat-verification-fixture"})
	got, _ := m.taskCopy(task.ID)
	if snapshots != 2 || polls != 1 || shown != 1 || b.closes != 1 || got.OutputDir != "" || got.State != TaskError ||
		!strings.Contains(got.Detail, "verification reappeared after confirmation; retry the task") {
		t.Fatalf("snapshots=%d polls=%d shown=%d closed=%d state=%s detail=%q output=%q",
			snapshots, polls, shown, b.closes, got.State, got.Detail, got.OutputDir)
	}
	if !m.Retry(task.ID) {
		t.Fatal("verification failure was not retryable")
	}
	t.Log("one confirmation then repeated verification: no files, browser closed once, retry accepted")
}

func TestAcceptanceInterruptedHTTPBodyRetriesOnlyFailedPage(t *testing.T) {
	var first, second atomic.Int32
	png := testPNGBytes(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Content-Length", strconv.Itoa(len(png)))
		switch r.URL.Path {
		case "/first":
			first.Add(1)
		case "/second":
			if second.Add(1) == 1 {
				_, _ = w.Write(png[:len(png)/2])
				return
			}
		}
		_, _ = w.Write(png)
	}))
	defer server.Close()
	root := t.TempDir()
	run := func() (int, error) {
		n, _, err := downloadMyreadingImagesFromPages(context.Background(), nil, []string{server.URL + "/first", server.URL + "/second"},
			server.URL, nil, "direct://", root, nil, 1, func(int, int, int64, int64) {}, nil)
		return n, err
	}
	n, err := run()
	if n != 1 || err == nil || !strings.Contains(err.Error(), "unexpected EOF") {
		t.Fatalf("after interrupted body: committed=%d err=%v", n, err)
	}
	for _, name := range []string{"0002.png", filepath.Join(".comic-pages", "0002.json")} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("incomplete response published %q: %v", name, err)
		}
	}
	n, err = run()
	if n != 2 || err != nil || first.Load() != 1 || second.Load() != 2 {
		t.Fatalf("retry: committed=%d err=%v first requests=%d second requests=%d", n, err, first.Load(), second.Load())
	}
	for _, name := range []string{"0001.png", "0002.png"} {
		raw, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || !bytes.Equal(raw, png) {
			t.Fatalf("retried output %s is incomplete: %v", name, err)
		}
	}
	t.Log("partial response not published; retry request counts first=1 second=2; both output files match")
}
