//go:build windows && !legacyui

package main

import (
	"encoding/json"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

func TestWorkspaceLayout(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	app.Settings().SetTheme(&fyneComicTheme{base: theme.DefaultTheme()})
	ui := &fyneUI{pages: make(map[string]fyne.CanvasObject)}
	ui.buildUI()
	if ui.urlEntry.OnSubmitted == nil || ui.addBtn.OnTapped == nil || ui.addBtn.Importance != widget.HighImportance {
		t.Fatal("the URL field and primary action must preserve their submission handlers")
	}
	min := ui.root.MinSize()
	for _, size := range []fyne.Size{fyne.NewSize(520, 520), fyne.NewSize(1380, 920)} {
		if min.Width > size.Width || min.Height > size.Height {
			t.Fatalf("workspace minimum %v exceeds test window %v", min, size)
		}
		ui.root.Resize(size)
		if ui.urlEntry.Size().Width < 200 || ui.taskList.Size().Height < 150 {
			t.Fatalf("window %v leaves too little room for the URL field %v or task list %v", size, ui.urlEntry.Size(), ui.taskList.Size())
		}
		for i, value := range ui.queueMetrics {
			if value.Size().Width < 45 || value.Size().Height < 20 {
				t.Errorf("window %v clips metric %d: %v", size, i, value.Size())
			}
		}
	}
	ui.statusLabel.SetText(strings.Repeat("下载进度 100% · ", 80))
	if got := ui.root.MinSize(); got != min {
		t.Fatalf("long status changed the workspace minimum from %v to %v", min, got)
	}
}

func TestWorkspaceBrowserButtonSharesToolbarRow(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	app.Settings().SetTheme(&fyneComicTheme{base: theme.DefaultTheme()})
	ui := &fyneUI{app: app}
	bar := ui.makeTopBar()
	ui.window = test.NewWindow(bar)
	defer ui.window.Close()
	ui.window.Resize(fyne.NewSize(520, 520))
	var buttons []*widget.Button
	var visit func(fyne.CanvasObject)
	visit = func(obj fyne.CanvasObject) {
		switch v := obj.(type) {
		case *fyne.Container:
			for _, child := range v.Objects {
				visit(child)
			}
		case *widget.Button:
			buttons = append(buttons, v)
		}
	}
	visit(bar)
	if len(buttons) != 5 || buttons[4].Text != "浏览器" || bar.MinSize().Width > 520 {
		t.Fatalf("browser toolbar mismatch: count=%d, minimum=%v", len(buttons), bar.MinSize())
	}
	for _, button := range buttons[1:] {
		if button.Position().Y != buttons[0].Position().Y || button.Importance != buttons[0].Importance {
			t.Errorf("toolbar button %q is not on the same row/style", button.Text)
		}
	}
	test.Tap(buttons[4])
	popup, ok := ui.window.Canvas().Overlays().Top().(*widget.PopUp)
	if !ok {
		t.Fatal("browser settings did not open as a modal")
	}
	var path *widget.Entry
	var browse, apply, cancel *widget.Button
	var validation, engineHeading *widget.Label
	var scan func(fyne.CanvasObject)
	scan = func(obj fyne.CanvasObject) {
		switch v := obj.(type) {
		case *fyne.Container:
			for _, child := range v.Objects {
				scan(child)
			}
		case *widget.Entry:
			path = v
		case *widget.Label:
			if v.Importance == widget.DangerImportance {
				validation = v
			}
			if v.Text == "浏览器引擎" {
				engineHeading = v
			}
		case *widget.Button:
			switch v.Text {
			case "选择目录":
				browse = v
			case "应用":
				apply = v
			case "取消":
				cancel = v
			}
		}
	}
	scan(popup.Content)
	if path == nil || browse == nil || apply == nil || cancel == nil || validation == nil || engineHeading == nil || apply.Importance != widget.HighImportance {
		t.Fatal("browser settings controls or primary button styling are missing")
	}
	if path.Position().Y != browse.Position().Y || path.Position().X >= browse.Position().X {
		t.Fatal("path field and native directory button are not on the same row")
	}
	path.SetText("relative\\chrome.exe")
	if !apply.Disabled() {
		t.Fatal("invalid path did not disable Apply")
	}
	ui.window.Canvas().Capture()
	position := app.Driver().AbsolutePositionForObject
	if strings.TrimSpace(validation.Text) == "" || !validation.Visible() || validation.Size().Height <= 0 ||
		position(validation).Y < position(path).Y+path.Size().Height ||
		position(validation).Y+validation.Size().Height > position(engineHeading).Y {
		t.Fatal("validation message is not visible between the path and engine controls")
	}
	path.SetText("")
	if apply.Disabled() || strings.TrimSpace(validation.Text) != "" {
		t.Fatal("automatic selection should be valid")
	}
	test.Tap(cancel)
	if ui.window.Canvas().Overlays().Top() != nil {
		t.Fatal("Cancel did not close the browser settings")
	}
}

func TestBrowserSettingsOverrideAndReset(t *testing.T) {
	previous := selectedBrowserSettings()
	t.Cleanup(func() { setBrowserSettings(previous) })
	t.Setenv("MYREADING_ENGINE", "")
	setBrowserSettings(browserSettings{})
	automaticPath, automaticEngine := currentChromiumPath(), loadMyreadingConfig().Engine
	custom := filepath.Join(t.TempDir(), "chrome.exe")
	if err := os.WriteFile(custom, []byte("path fixture, not run"), 0600); err != nil {
		t.Fatal(err)
	}
	setBrowserSettings(browserSettings{Path: custom, Engine: "playwright"})
	if currentChromiumPath() != custom || loadMyreadingConfig().Engine != "playwright" {
		t.Fatal("explicit browser preferences did not override automatic defaults")
	}
	t.Setenv("MYREADING_ENGINE", "rod")
	if loadMyreadingConfig().Engine != "rod" {
		t.Fatal("environment precedence changed")
	}
	t.Setenv("MYREADING_ENGINE", "")
	setBrowserSettings(browserSettings{})
	if currentChromiumPath() != automaticPath || loadMyreadingConfig().Engine != automaticEngine {
		t.Fatal("reset did not restore automatic browser selection")
	}
}

func TestBrowserSettingsPersistAndSnapshot(t *testing.T) {
	old := selectedBrowserSettings()
	t.Cleanup(func() { setBrowserSettings(old) })
	t.Setenv("MYREADING_ENGINE", "")
	legacy, err := parsePersistedAppState([]byte(`{"tasks":[],"ui":{"chromiumPath":"old.exe"}}`))
	if err != nil || legacy.UI.BrowserPath != "" || legacy.UI.BrowserEngine != "" {
		t.Fatalf("legacy path must not become an explicit override: %v", err)
	}
	path := filepath.Join(t.TempDir(), "测试 浏览器.exe")
	if err := os.WriteFile(path, []byte("not launched"), 0600); err != nil {
		t.Fatal(err)
	}
	legacy.UI.BrowserPath, legacy.UI.BrowserEngine = path, "playwright"
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := parsePersistedAppState(raw)
	if err != nil {
		t.Fatal(err)
	}
	setBrowserSettings(browserSettings{Path: restored.UI.BrowserPath, Engine: restored.UI.BrowserEngine})
	captured := selectedBrowserSettings()
	setBrowserSettings(browserSettings{Engine: "rod"})
	if chromiumPathForSettings(captured) != path || loadMyreadingConfigForBrowser(captured).Engine != "playwright" {
		t.Fatal("an already-starting task did not keep its saved path and engine together")
	}
}

func TestBrowserSettingsNativeRestart(t *testing.T) {
	binary := os.Getenv("COMIC_CAPTION_SMOKE_EXE")
	if binary == "" {
		t.Skip("set COMIC_CAPTION_SMOKE_EXE for an isolated native launch")
	}
	t.Setenv("MYREADING_ENGINE", "")
	path := filepath.Join(t.TempDir(), "本地 浏览器.exe")
	if err := os.WriteFile(path, []byte("path fixture, not launched"), 0600); err != nil {
		t.Fatal(err)
	}
	app, root, finish := startCaptionSmokeWithUIState(t, binary, persistedUIState{BrowserPath: path, BrowserEngine: "playwright"})
	defer finish()
	hwnd := findCaptionSmokeWindow(t, app, root, "native window caption enabled")
	log, err := os.ReadFile(filepath.Join(root, "logs", "comic_downloader.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "startup chromium active="+path) || !strings.Contains(string(log), "startup myreading engine=playwright ") {
		t.Fatal("native startup did not use the saved browser settings")
	}
	closeCaptionSmoke(t, hwnd, app)
	state, err := readPersistedAppState(filepath.Join(root, "runtime", "comic_downloader_state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if state.UI.BrowserPath != path || state.UI.BrowserEngine != "playwright" || len(state.Tasks) != 8 {
		t.Fatal("native shutdown did not preserve browser settings and the existing task list")
	}
	t.Log("Native startup used the saved Unicode path and Playwright preference; shutdown preserved both and all 8 fixture tasks")
}

func TestWorkspaceQueueLifecycle(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	ui := &fyneUI{pages: make(map[string]fyne.CanvasObject)}
	ui.buildUI()
	assertState := func(empty, pause, resume, retry, cancel, deleteTask, clearDone bool, selection string, metrics [5]string) {
		t.Helper()
		for i, text := range metrics {
			if ui.queueMetrics[i].Text != text {
				t.Errorf("metric %d = %q, want %q", i, ui.queueMetrics[i].Text, text)
			}
		}
		if ui.emptyTasks.Visible() != empty || ui.selectionLabel.Text != selection {
			t.Errorf("empty=%v selection=%q, want %v/%q", ui.emptyTasks.Visible(), ui.selectionLabel.Text, empty, selection)
		}
		for i, button := range []*widget.Button{ui.selectAllBtn, ui.clearSelectionBtn, ui.pauseBtn, ui.resumeBtn, ui.retryBtn, ui.cancelBtn, ui.deleteBtn, ui.clearBtn} {
			want := []bool{!empty, deleteTask, pause, resume, retry, cancel, deleteTask, clearDone}[i]
			if !button.Disabled() != want {
				t.Errorf("%s enabled=%v, want %v", button.Text, !button.Disabled(), want)
			}
		}
	}
	zero := [5]string{"0", "0", "0", "0", "0"}
	assertState(true, false, false, false, false, false, false, "未选择任务", zero)
	update := func(state AppState) {
		ui.snapshot = state
		ui.refreshTaskList(state)
		ui.refreshSummaryMulti(state)
		ui.refreshTaskButtonsMulti()
	}
	update(AppState{Tasks: []*Task{{ID: 1, State: TaskQueued}}, Counts: Counts{Queued: 1}})
	assertState(false, false, false, false, false, false, false, "未选择任务", [5]string{"1", "0", "0", "0", "0"})
	test.Tap(ui.selectAllBtn)
	assertState(false, true, false, false, true, true, false, "已选 1 项", [5]string{"1", "0", "0", "0", "0"})
	update(AppState{Tasks: []*Task{{ID: 1, State: TaskPaused}, {ID: 2, State: TaskWaitingVerification}, {ID: 3, State: TaskDone}, {ID: 4, State: TaskError}}, Counts: Counts{Paused: 2, Done: 1, Error: 1}})
	assertState(false, false, true, true, true, true, true, "已选 1 项", [5]string{"0", "0", "2", "1", "1"})
	ui.selectSingleTask(2)
	assertState(false, true, false, false, true, true, true, "已选 1 项", [5]string{"0", "0", "2", "1", "1"})
	test.Tap(ui.clearSelectionBtn)
	assertState(false, false, false, false, false, false, true, "未选择任务", [5]string{"0", "0", "2", "1", "1"})
	ui.selectSingleTask(3)
	update(AppState{})
	assertState(true, false, false, false, false, false, false, "未选择任务", zero)
}

func TestWorkspaceInvalidURLPreservesDraftAndQueue(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	bin := filepath.Join(t.TempDir(), "chrome.exe")
	if err := os.WriteFile(bin, []byte("fixture, not launched"), 0600); err != nil {
		t.Fatal(err)
	}
	m := NewManager()
	ui := &fyneUI{app: app, manager: m, chromiumPath: bin, pages: make(map[string]fyne.CanvasObject)}
	ui.buildUI()
	// This headless driver does not serialize deferred refreshes on a real
	// UI thread. Keep this test on the synchronous submission path.
	ui.refreshPending.Store(true)
	ui.urlEntry.SetText("   ")
	ui.urlEntry.OnSubmitted(ui.urlEntry.Text)
	if got := ui.statusLabel.Text; got != "请粘贴漫画网址" || m.Snapshot().Queue != 0 {
		t.Errorf("blank address: queued=%d status=%q", m.Snapshot().Queue, got)
	}
	for _, raw := range []string{"https:///missing-host", "https://example.invalid/not-supported"} {
		ui.urlEntry.SetText(raw)
		ui.addBtn.OnTapped()
		if got := m.Snapshot(); got.Queue != 0 || ui.urlEntry.Text != raw || !strings.Contains(ui.statusLabel.Text, "MyReading") {
			t.Errorf("invalid address %q: queued=%d draft=%q status=%q", raw, got.Queue, ui.urlEntry.Text, ui.statusLabel.Text)
		}
	}
	const valid = "myreadingmanga.info/work-fixture/"
	ui.urlEntry.SetText(valid)
	ui.addBtn.OnTapped()
	if got := m.FindTaskByURL(valid); got == nil || got.URL != valid || ui.urlEntry.Text != "" {
		t.Fatal("valid bare address was not queued normally")
	}
	ui.refreshSummaryMulti(m.Snapshot())
	if !strings.Contains(ui.statusLabel.Text, "已添加") {
		t.Errorf("queue refresh replaced the submission feedback: %q", ui.statusLabel.Text)
	}
}

func TestWorkspaceConcurrencyDialogPreservesInvalidDraft(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	manager := NewManager()
	manager.SetConcurrency(3)
	ui := &fyneUI{app: app, manager: manager, pages: make(map[string]fyne.CanvasObject)}
	ui.buildUI()
	ui.refreshPending.Store(true)
	ui.window = test.NewWindow(ui.root)
	defer ui.window.Close()
	ui.window.Resize(fyne.NewSize(600, 620))
	ui.showConcurrencyDialog()
	var entry *widget.Entry
	var apply *widget.Button
	var visit func(fyne.CanvasObject)
	visit = func(obj fyne.CanvasObject) {
		switch value := obj.(type) {
		case *widget.PopUp:
			visit(value.Content)
		case *fyne.Container:
			for _, child := range value.Objects {
				visit(child)
			}
		case *widget.Form:
			for _, item := range value.Items {
				visit(item.Widget)
			}
		case *widget.Entry:
			entry = value
		case *widget.Button:
			if value.Text == "应用" {
				apply = value
			}
		}
	}
	visit(ui.window.Canvas().Overlays().Top())
	if entry == nil || apply == nil {
		t.Fatal("could not find the concurrency form entry and button")
	}
	if entry.Text != "3" {
		t.Errorf("form opened with %q instead of the current setting 3", entry.Text)
	}
	for _, value := range []string{"", "0", "17", "abc"} {
		entry.SetText(value)
		if !apply.Disabled() || manager.Concurrency() != 3 {
			t.Errorf("invalid value %q: Apply enabled=%t, concurrency=%d", value, !apply.Disabled(), manager.Concurrency())
		}
	}
	entry.SetText(" 16 ")
	if apply.Disabled() {
		t.Fatal("valid boundary value 16 should enable Apply")
	}
	test.Tap(apply)
	if ui.window.Canvas().Overlays().Top() != nil || manager.Concurrency() != 16 || ui.statusLabel.Text != "并发数已设为 16" {
		t.Errorf("valid submit did not complete visibly: concurrency=%d status=%q", manager.Concurrency(), ui.statusLabel.Text)
	}
}

func TestWorkspaceTaskDetailsReadOnlyOwnedMetadata(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	if err := os.WriteFile("meta.json", []byte(`{"title":"unrelated"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := readTaskDetailsMetadata("   "); err == nil || got != "" {
		t.Errorf("missing task output directory read workspace metadata: %q, err=%v", got, err)
	}
	output := t.TempDir()
	path := filepath.Join(output, "meta.json")
	if err := os.WriteFile(path, []byte(`{"title":"task fixture"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := readTaskDetailsMetadata(output); err != nil || !strings.Contains(got, "\n  \"title\": \"task fixture\"") {
		t.Errorf("task metadata was not displayed with readable formatting: %q, err=%v", got, err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("x", maxTaskDetailsMetaBytes+1)), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := readTaskDetailsMetadata(output); err == nil || got != "" {
		t.Errorf("oversized metadata accepted: %d bytes, err=%v", len(got), err)
	}
}

func TestWorkspaceCoverColumn(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	ui := &fyneUI{
		rowTaskIDs: []int{1},
		snapshot:   AppState{Tasks: []*Task{{ID: 1, State: TaskQueued}}},
	}
	card := newTaskCardItem(ui)
	card.setRow(0)
	renderer := card.CreateRenderer()
	defer renderer.Destroy()
	renderer.Layout(fyne.NewSize(520, taskCardItemHeight))
	if card.thumbImage.Visible() || !card.thumbText.Visible() {
		t.Fatal("task without a cover should show its placeholder")
	}
	if got := card.thumbBg.Size().Width; got < 84 {
		t.Errorf("placeholder column width = %.0f, want at least 84", got)
	}
}

func TestWorkspacePreview(t *testing.T) {
	dir := os.Getenv("COMIC_UI_PREVIEW_DIR")
	if dir == "" {
		t.Skip("set COMIC_UI_PREVIEW_DIR to render the workspace")
	}
	app := test.NewApp()
	t.Cleanup(app.Quit)
	app.Settings().SetTheme(&fyneComicTheme{base: theme.DefaultTheme()})
	ui := &fyneUI{
		pages:           make(map[string]fyne.CanvasObject),
		rowTaskIDs:      []int{1, 2, 3},
		selectedTaskIDs: map[int]bool{1: true},
		snapshot: AppState{Tasks: []*Task{
			{ID: 1, Title: "示例任务：正在下载", State: TaskRunning, Percent: .66, SpeedText: "2.4 MB/s"},
			{ID: 2, Title: "示例任务：等待下载", State: TaskQueued},
			{ID: 3, Title: "示例任务：已完成", State: TaskDone, Percent: 1},
		}, Counts: Counts{Queued: 1, Running: 1, Done: 1}},
	}
	ui.buildUI()
	ui.statusLabel.SetText(strings.Repeat("示例状态：下载任务正在运行 · ", 6))
	ui.caption.Show() // Render the installed caption; the software driver has no HWND.
	window := test.NewWindow(ui.root)
	ui.window = window
	defer window.Close()
	for _, sample := range []struct {
		name string
		size fyne.Size
	}{
		{"workspace-compact.png", fyne.NewSize(600, 620)},
		{"workspace-wide.png", fyne.NewSize(1000, 740)},
		{"workspace-empty.png", fyne.NewSize(520, 520)},
		{"browser-settings-compact.png", fyne.NewSize(520, 520)},
	} {
		if sample.name == "workspace-empty.png" {
			ui.snapshot = AppState{}
			ui.refreshTaskList(ui.snapshot)
			ui.refreshSummaryMulti(ui.snapshot)
			ui.refreshTaskButtonsMulti()
			ui.setStatus("就绪")
		}
		window.Resize(sample.size)
		if sample.name == "browser-settings-compact.png" {
			ui.showBrowserSettingsDialog()
		}
		img := window.Canvas().Capture()
		if img.Bounds().Dx() != int(sample.size.Width) || img.Bounds().Dy() != int(sample.size.Height) {
			t.Fatalf("preview %s has unexpected size %v", sample.name, img.Bounds())
		}
		path := filepath.Join(dir, sample.name)
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		err = png.Encode(file, img)
		closeErr := file.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("preview %s: encode=%v close=%v", path, err, closeErr)
		}
		t.Logf("rendered %s", path)
	}
}

func TestWorkspaceThemeContrast(t *testing.T) {
	palette := &fyneComicTheme{base: theme.DefaultTheme()}
	for _, pair := range [][2]fyne.ThemeColorName{
		{theme.ColorNameForegroundOnPrimary, theme.ColorNamePrimary},
		{theme.ColorNamePlaceHolder, theme.ColorNameInputBackground},
		{theme.ColorNameForeground, theme.ColorNameButton},
	} {
		a := workspaceLuminance(palette.Color(pair[0], theme.VariantDark))
		b := workspaceLuminance(palette.Color(pair[1], theme.VariantDark))
		if ratio := (math.Max(a, b) + .05) / (math.Min(a, b) + .05); ratio < 4.5 {
			t.Errorf("contrast for %v is %.2f, want at least 4.5", pair, ratio)
		}
	}
	foreground := workspaceLuminance(palette.Color(theme.ColorNameDisabled, theme.VariantDark))
	background := workspaceLuminance(palette.Color(theme.ColorNameDisabledButton, theme.VariantDark))
	if ratio := (foreground + .05) / (background + .05); ratio < 3 {
		t.Errorf("disabled action labels too faint: contrast %.2f", ratio)
	}
}

func workspaceLuminance(c color.Color) float64 {
	convert := func(component uint32) float64 {
		v := float64(component) / 65535
		if v <= .04045 {
			return v / 12.92
		}
		return math.Pow((v+.055)/1.055, 2.4)
	}
	r, g, b, _ := c.RGBA()
	return .2126*convert(r) + .7152*convert(g) + .0722*convert(b)
}
