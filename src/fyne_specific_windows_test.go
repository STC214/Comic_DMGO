//go:build windows && !legacyui

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lxn/win"
)

func TestAuditNativeCorruptStatePreserved(t *testing.T) {
	binary := os.Getenv("COMIC_CAPTION_SMOKE_EXE")
	if binary == "" {
		t.Skip("set COMIC_CAPTION_SMOKE_EXE for native persistence regression")
	}
	for name, raw := range map[string]string{
		"truncated":       `{"tasks":[{"id":42,"title":"recoverable fixture"},`,
		"future":          `{"version":999,"tasks":[],"futureArchive":{"recoverable":"new-format-only"}}`,
		"null":            `null`,
		"foreign":         `{"futureArchive":{"recoverable":"no version field"}}`,
		"duplicate":       `{"tasks":[{"id":42,"title":"first fixture"},{"id":42,"title":"second fixture"}]}`,
		"unicode_keys":    `{"version":5,"tasks":[{"id":42,"title":"keep original"}],"taſks":[]}`,
		"missing_tasks":   `{"version":5,"legacyTasks":[{"id":42,"title":"preserve original"}]}`,
		"invalid_utf8":    `{"version":5,"tasks":[{"id":42,"downloadRoot":"D:/fixture/` + "\xff" + `/saved"}]}`,
		"unpaired_escape": `{"version":5,"tasks":[{"id":42,"downloadRoot":"D:/fixture/\uD800/saved"}]}`,
	} {
		t.Run(name, func(t *testing.T) { assertNativeStatePreserved(t, binary, []byte(raw)) })
	}
}

func assertNativeStatePreserved(t *testing.T, binary string, original []byte) {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"runtime", "workers"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(root, "Comic_PC.exe")
	data, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(exe, data, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "runtime", "comic_downloader_state.json")
	if err = os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	app, finish := startCaptionTestDesktop(t, exe, root)
	defer finish()
	hwnd := findCaptionSmokeWindow(t, app, root, "native window caption enabled")
	time.Sleep(1200 * time.Millisecond)
	win.PostMessage(hwnd, win.WM_CLOSE, 0, 0)
	waitForCaptionClose(t, app)
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("initial or shutdown save changed corrupt state: %v", err)
	}
}

func TestEnsureChromiumReadyDoesNotReenterReadyCallback(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "chrome.exe")
	if err := os.WriteFile(bin, []byte("fixture"), 0o644); err != nil {
		t.Fatal(err)
	}
	ui := &fyneUI{chromiumPath: bin}
	callbackCalls := 0
	if !ui.ensureChromiumReady(func() { callbackCalls++ }) {
		t.Fatal("ready Chromium was reported unavailable")
	}
	if callbackCalls != 0 {
		t.Fatalf("ready path re-entered asynchronous callback %d times", callbackCalls)
	}
}

func TestTaskCardDisplaysRealtimeSpeed(t *testing.T) {
	task := &Task{State: TaskRunning, Percent: 0.5, SpeedText: "实时 2.0 MB/s", Detail: "downloading images 10/20"}
	text := taskCardMetaText(task)
	if !strings.Contains(text, "实时 2.0 MB/s") {
		t.Fatalf("task card metadata=%q", text)
	}
}
