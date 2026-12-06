//go:build windows && !legacyui

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
)

func TestContinuousTaskUpdatesDoNotStarveStateSave(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "workers"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	path := persistedStatePath()
	if filepath.Clean(path) != filepath.Join(root, "runtime", "comic_downloader_state.json") {
		t.Fatalf("persist fixture outside isolated directory: %q", path)
	}
	app := test.NewApp()
	t.Cleanup(app.Quit)
	m := NewManager()
	ui := &fyneUI{manager: m, app: app, pages: make(map[string]fyne.CanvasObject)}
	ui.buildUI()
	ui.windowReady.Store(true)
	t.Cleanup(func() {
		ui.closing.Store(true)
		ui.persistMu.Lock()
		defer ui.persistMu.Unlock()
		if ui.persistTimer != nil {
			ui.persistTimer.Stop()
		}
	})
	task := m.AddTask("https://example.invalid/pending-save", "fixture initial", root, false, false)
	ui.requestPersist()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for update := 1; ; update++ {
		select {
		case <-tick.C:
			m.setTitle(task.ID, fmt.Sprintf("fixture update %d", update))
			ui.requestPersist()
			state, err := loadPersistedAppStateFromPath(path)
			if err != nil {
				t.Fatal(err)
			}
			if state == nil {
				continue
			}
			if len(state.Tasks) != 1 || state.Tasks[0].ID != task.ID || state.Tasks[0].Title == "" || state.Tasks[0].Title == task.Title {
				t.Fatalf("save during updates was missing recent task data: %+v", state.Tasks)
			}
			t.Logf("state saved while updates continued: %q", state.Tasks[0].Title)
			return
		case <-deadline.C:
			t.Fatal("no task state saved during two seconds of continuous updates")
		}
	}
}

func TestLogOnlyRefreshDoesNotRequestStateSave(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	m := NewManager()
	ui := &fyneUI{manager: m, app: app, pages: make(map[string]fyne.CanvasObject)}
	ui.buildUI()
	ui.snapshot = m.Snapshot()
	ui.windowReady.Store(true)
	t.Cleanup(func() {
		ui.persistMu.Lock()
		defer ui.persistMu.Unlock()
		if ui.persistTimer != nil {
			ui.persistTimer.Stop()
		}
	})
	ui.refresh()
	if ui.persistPending.Load() {
		t.Fatal("unchanged state requested save from a refresh")
	}
	m.AddTask("https://example.invalid/state-fixture", "", t.TempDir(), false, false)
	ui.refresh()
	if !ui.persistPending.Load() {
		t.Fatal("actual task change did not request save")
	}
}
