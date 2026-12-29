//go:build windows

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type flowFixBrowser struct {
	fakeMyreadingBrowser
	snapshot func(context.Context) (myreadingSnapshot, error)
	current  func(context.Context) (myreadingSnapshot, error)
	visible  func(bool) error
}

func (b *flowFixBrowser) Snapshot(ctx context.Context, _ string) (myreadingSnapshot, error) {
	return b.snapshot(ctx)
}
func (b *flowFixBrowser) CurrentSnapshot(ctx context.Context) (myreadingSnapshot, error) {
	return b.current(ctx)
}
func (b *flowFixBrowser) SetVisible(show bool) error {
	if b.visible != nil {
		return b.visible(show)
	}
	return nil
}
func (*flowFixBrowser) Resource(context.Context, string, func(int64)) ([]byte, string, error) {
	return nil, "", errors.New("local fixture uses HTTP path")
}

func flowFixSetup(t *testing.T, settings string, browserFactory func() myreadingBrowser) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "workers"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("MYREADING_ENGINE", "rod")
	if err := os.WriteFile("config.json", []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	oldFactory, oldPath := createMyreadingBrowser, currentChromiumPath()
	t.Cleanup(func() { createMyreadingBrowser = oldFactory; setChromiumPath(oldPath) })
	bin := filepath.Join(root, "chromium.exe")
	if err := os.WriteFile(bin, []byte("local fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	setChromiumPath(bin)
	createMyreadingBrowser = func(string, string, string, bool, string) (myreadingBrowser, error) { return browserFactory(), nil }
	return root
}

type startupShutdownBrowser struct {
	fakeMyreadingBrowser
	closed chan struct{}
}

func (b *startupShutdownBrowser) Close() { close(b.closed) }

func TestShutdownWaitsForBrowserStillStarting(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	browser := &startupShutdownBrowser{closed: make(chan struct{})}
	root := flowFixSetup(t, `{"maxPages":2,"requestDelayMs":0}`, func() myreadingBrowser {
		close(started)
		<-release
		return browser
	})
	m := NewManager()
	task := m.AddTask("https://myreadingmanga.info/fixture-startup/", "", root, false, false)
	m.Start()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("task did not enter browser startup")
	}
	quit := make(chan struct{})
	go func() { m.Quit(); close(quit) }()
	select {
	case <-quit:
		t.Error("shutdown completed before the starting browser was available to close")
	case <-time.After(200 * time.Millisecond):
	}
	unblock()
	select {
	case <-browser.closed:
	case <-time.After(15 * time.Second):
		t.Fatal("late browser was not closed")
	}
	select {
	case <-quit:
	case <-time.After(25 * time.Second):
		t.Fatal("shutdown did not complete after browser startup was released")
	}
	// Avoid leaving work running against the fixture even on the old implementation.
	deadline := time.Now().Add(25 * time.Second)
	for {
		m.mu.Lock()
		retired := !m.runningIDs[task.ID]
		m.mu.Unlock()
		if retired {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("scheduler attempt did not retire")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTaskFlowFixEnforcesPerPageTimeout(t *testing.T) {
	png := testPNGBytes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()
	var budget time.Duration
	b := &flowFixBrowser{snapshot: func(ctx context.Context) (myreadingSnapshot, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			return myreadingSnapshot{}, errors.New("fixture expected a deadline")
		}
		budget = time.Until(deadline)
		select {
		case <-ctx.Done():
			return myreadingSnapshot{}, ctx.Err()
		case <-time.After(10200 * time.Millisecond):
			return myreadingSnapshot{URL: "https://myreadingmanga.info/local-timeout-fixture/", Title: "Timeout fixture", Images: []string{srv.URL + "/page.png"}}, nil
		}
	}}
	root := flowFixSetup(t, `{"pageTimeoutSeconds":10,"maxPages":3,"requestDelayMs":0}`, func() myreadingBrowser { return b })
	m := NewManager()
	task := m.AddTask("https://myreadingmanga.info/local-timeout-fixture/", "", root, false, false)
	m.runGoMyreadingTask(task.ID, *task, siteAdapter{name: "timeout-audit", daemonPrefix: "timeout-audit"})
	got, _ := m.taskCopy(task.ID)
	if got.State != TaskError || budget <= 0 || budget > 10*time.Second ||
		!strings.Contains(got.Detail, "context deadline exceeded") || got.OutputDir != "" {
		t.Fatalf("budget=%s state=%s detail=%s", budget, got.State, got.Detail)
	}
	t.Logf("single page inherited %.1fs and ended with a timeout before downloading", budget.Seconds())
}

func TestTaskFlowFixFailsWhenVerificationCannotBeShown(t *testing.T) {
	m := NewManager()
	var id int
	var seen TaskState
	b := &flowFixBrowser{
		snapshot: func(context.Context) (myreadingSnapshot, error) { return myreadingSnapshot{Verification: true}, nil },
		visible: func(show bool) error {
			if show {
				return errors.New("fixture window could not be shown")
			}
			return nil
		},
		current: func(context.Context) (myreadingSnapshot, error) {
			got, _ := m.taskCopy(id)
			seen = got.State
			return myreadingSnapshot{}, errors.New("stop local fixture after observing waiting")
		},
	}
	root := flowFixSetup(t, `{"maxPages":2,"requestDelayMs":0}`, func() myreadingBrowser { return b })
	task := m.AddTask("https://myreadingmanga.info/local-visibility-fixture/", "", root, false, false)
	id = task.ID
	m.runGoMyreadingTask(task.ID, *task, siteAdapter{name: "visibility-audit", daemonPrefix: "visibility-audit"})
	got, _ := m.taskCopy(task.ID)
	if seen != "" || got.State != TaskError || !strings.Contains(got.Detail, "could not show the verification browser") {
		t.Fatalf("verification polling=%s state=%s detail=%s", seen, got.State, got.Detail)
	}
	t.Log("failed visibility did not trigger the verification poll")
}

func TestTaskFlowFixUntitledRetryReusesResumeDirectory(t *testing.T) {
	var first, second atomic.Int32
	png := testPNGBytes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/first.png" {
			first.Add(1)
		} else if second.Add(1) == 1 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()
	root := flowFixSetup(t, `{"maxPages":2,"requestDelayMs":0,"retries":1}`, func() myreadingBrowser {
		return &flowFixBrowser{snapshot: func(context.Context) (myreadingSnapshot, error) {
			return myreadingSnapshot{URL: "https://myreadingmanga.info/local-untitled-fixture/", Images: []string{srv.URL + "/first.png", srv.URL + "/second.png"}}, nil
		}}
	})
	m := NewManager()
	task := m.AddTask("https://myreadingmanga.info/local-untitled-fixture/", "", root, false, false)
	ad := siteAdapter{name: "untitled-audit", daemonPrefix: "untitled-audit"}
	m.runGoMyreadingTask(task.ID, *task, ad)
	old, _ := m.taskCopy(task.ID)
	if old.State != TaskError || old.Title != "myreading-1" || old.OutputDir == "" {
		t.Fatalf("unexpected first attempt: %+v", old)
	}
	if !strings.HasPrefix(old.SpeedText, "平均 ") {
		t.Errorf("failed task lost its measured average: speed=%q", old.SpeedText)
	}
	if _, err := os.Stat(filepath.Join(old.OutputDir, "0001.png")); err != nil {
		t.Fatal(err)
	}
	// Guarantee the fallback title's timestamp changes.
	time.Sleep(1100 * time.Millisecond)
	if !m.Retry(task.ID) {
		t.Fatal("retry was rejected")
	}
	queued, _ := m.taskCopy(task.ID)
	m.runGoMyreadingTask(task.ID, queued, ad)
	got, _ := m.taskCopy(task.ID)
	if got.State != TaskDone || old.OutputDir != got.OutputDir || first.Load() != 1 {
		t.Fatalf("retry did not resume: old=%s new=%s state=%s first requests=%d", old.OutputDir, got.OutputDir, got.State, first.Load())
	}
	if !strings.HasPrefix(got.SpeedText, "平均 ") {
		t.Errorf("completed task lost its measured average: speed=%q", got.SpeedText)
	}
	t.Log("same task and URLs reused the first image and previous directory")
}

func TestTaskFlowFixRecognizesOnlyItsLegacyUntitledDirectory(t *testing.T) {
	root := t.TempDir()
	task := Task{ID: 23, URL: "https://myreadingmanga.info/legacy-fixture/"}
	images := []string{"http://127.0.0.1/old.png"}
	const title = "myreading-20261203-232315"
	task.OutputDir = legacyMyreadingTaskOutputDir(root, title, task, images)
	if err := os.MkdirAll(task.OutputDir, 0700); err != nil {
		t.Fatal(err)
	}
	if got := fallbackMyreadingTitle(root, task, images); got != title {
		t.Fatalf("old output not recognized: %s", got)
	}
	if got := fallbackMyreadingTitle(root, task, []string{"http://127.0.0.1/different.png"}); got != "myreading-23" {
		t.Fatalf("different content inherited old output: %s", got)
	}
	if got := fallbackMyreadingTitle(t.TempDir(), task, images); got != "myreading-23" {
		t.Fatalf("different root inherited old output: %s", got)
	}
}

func TestTaskFlowFixPlaywrightHonorsNavigationDeadline(t *testing.T) {
	bin := os.Getenv("MYREADING_BROWSER_BIN")
	if os.Getenv("MYREADING_BROWSER_SMOKE") != "1" || bin == "" {
		t.Skip("set MYREADING_BROWSER_SMOKE=1 and MYREADING_BROWSER_BIN")
	}
	entered := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-time.After(4 * time.Second):
			http.Error(w, "slow local fixture", http.StatusRequestTimeout)
		}
	}))
	defer srv.Close()
	b, err := newPlaywrightMyreadingBrowser(bin, t.TempDir(), true, "")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = b.Snapshot(ctx, srv.URL)
	if err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("navigation returned after %s: %v", time.Since(start), err)
	}
	select {
	case <-entered:
	default:
		t.Fatal("no request reached slow local fixture")
	}
	t.Logf("slow navigation stopped after %s", time.Since(start))
}
