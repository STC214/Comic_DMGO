//go:build windows && !legacyui

package main

import (
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
)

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
