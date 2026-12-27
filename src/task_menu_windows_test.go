//go:build windows && !legacyui

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/lxn/win"
)

func TestTaskMenuActsOnEligibleSelectedTasks(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	ui := &fyneUI{
		rowTaskIDs:      []int{1, 2, 3, 4},
		selectedTaskIDs: map[int]bool{1: true, 2: true, 3: true},
		statusLabel:     widget.NewLabel(""),
		manager:         &Manager{tasks: make(map[int]*Task)},
	}
	for i, state := range []TaskState{TaskDone, TaskRunning, TaskQueued, TaskQueued} {
		task := Task{ID: i + 1, State: state}
		copy := task
		ui.manager.tasks[task.ID] = &copy
		ui.snapshot.Tasks = append(ui.snapshot.Tasks, &task)
	}
	menu := ui.taskCardMenu(ui.taskByID(1))
	if menu.Items[0].Disabled || menu.Items[0].Label != "\u6682\u505c (2)" || !menu.Items[1].Disabled || menu.Items[8].Label != "\u5220\u9664 (3)" {
		t.Fatal("menu did not reflect the applicable selected tasks")
	}
	menu.Items[0].Action()
	assertTaskMenuAction(t, ui, map[int]TaskState{1: TaskDone, 2: TaskPaused, 3: TaskPaused, 4: TaskQueued})

	menu = ui.taskCardMenu(ui.taskByID(4))
	if menu.Items[0].Label != "\u6682\u505c" {
		t.Fatal("right-click on an unselected task must target that task alone")
	}
	menu.Items[0].Action()
	assertTaskMenuAction(t, ui, map[int]TaskState{1: TaskDone, 2: TaskPaused, 3: TaskPaused, 4: TaskPaused})
}

func TestTaskMenuNative(t *testing.T) {
	binary := os.Getenv("COMIC_CAPTION_SMOKE_EXE")
	if binary == "" {
		t.Skip("set COMIC_CAPTION_SMOKE_EXE to exercise the native task menu")
	}
	scale, err := strconv.ParseFloat(os.Getenv("FYNE_SCALE"), 64)
	if err != nil || scale <= 0 {
		scale = 1
		t.Setenv("FYNE_SCALE", "1")
	}
	px := func(logical float64) int32 { return int32(logical * scale) }
	startup := persistedUIState{
		Window:          persistedWindowPlacement{Valid: true, NormalPosition: persistedRect{Right: px(580), Bottom: px(490)}},
		SelectedTaskIDs: []int{1, 2},
	}
	app, root, finish := startCaptionSmokeWithUIState(t, binary, startup)
	defer finish()
	hwnd := findCaptionSmokeWindow(t, app, root, "native window caption enabled")
	time.Sleep(1300 * time.Millisecond)
	var before win.RECT
	if !win.GetWindowRect(hwnd, &before) {
		t.Fatal("cannot get initial window bounds")
	}
	// Derive a click inside the first synthetic card from the current layout.
	// The native test still checks the actual HWND's menu and task effects.
	scale = captionSmokeActualScale(t, root)
	var client win.RECT
	if !win.GetClientRect(hwnd, &client) {
		t.Fatal("cannot read task window client bounds")
	}
	logical := fyne.NewSize(float32(float64(client.Right)/scale), float32(float64(client.Bottom)/scale))
	point := firstTaskMenuTestPoint(t, logical)
	pos := captionMessagePoint(px(float64(point.X)), px(float64(point.Y)))
	open := func() {
		win.PostMessage(hwnd, win.WM_MOUSEMOVE, 0, pos)
		win.PostMessage(hwnd, win.WM_RBUTTONDOWN, win.MK_RBUTTON, pos)
		win.PostMessage(hwnd, win.WM_RBUTTONUP, 0, pos)
	}
	key := func(code, scan uintptr) {
		win.PostMessage(hwnd, win.WM_KEYDOWN, code, scan<<16|1)
		win.PostMessage(hwnd, win.WM_KEYUP, code, scan<<16|0xc0000001)
	}
	for i := 0; i < 12; i++ {
		open()
		time.Sleep(50 * time.Millisecond)
		var after win.RECT
		if !win.GetWindowRect(hwnd, &after) || after != before {
			t.Fatalf("right-click changed the native bounds: before=%+v after=%+v", before, after)
		}
		key(win.VK_ESCAPE, 0x01)
		time.Sleep(30 * time.Millisecond)
	}
	open()
	time.Sleep(200 * time.Millisecond) // GLFW delivers the right-click on its event queue.
	key(win.VK_UP, 0x148)              // From no active item, Up highlights Delete.
	key(win.VK_RETURN, 0x1c)
	logPath := filepath.Join(root, "logs", "comic_downloader.log")
	t.Cleanup(func() {
		if t.Failed() {
			data, _ := os.ReadFile(logPath)
			t.Logf("native task menu log:\n%s", data)
		}
	})
	waitForCaption(t, "both selected tasks deleted from the right-click menu", func() bool {
		data, _ := os.ReadFile(logPath)
		log := string(data)
		return strings.Contains(log, "task deleted id=1") && strings.Contains(log, "task deleted id=2")
	})
	t.Logf("12 right-clicks preserved %+v; menu Delete applied to tasks #1 and #2", before)
	closeCaptionSmoke(t, hwnd, app)
}

func firstTaskMenuTestPoint(t *testing.T, size fyne.Size) fyne.Position {
	t.Helper()
	app := test.NewApp()
	defer app.Quit()
	app.Settings().SetTheme(&fyneComicTheme{base: theme.DarkTheme()})
	ui := &fyneUI{pages: make(map[string]fyne.CanvasObject), rowTaskIDs: []int{1}}
	ui.buildUI()
	ui.caption.Show()
	w := test.NewWindow(ui.root)
	defer w.Close()
	w.Resize(size)
	listSize := ui.taskList.Size()
	if listSize.Width < 60 || listSize.Height < 48 {
		t.Fatalf("no room for first task card: canvas %v, list %v", size, listSize)
	}
	point := app.Driver().AbsolutePositionForObject(ui.taskList).Add(fyne.NewPos(48, 36))
	if point.X >= size.Width || point.Y >= size.Height {
		t.Fatalf("task hit point %v is outside the native canvas %v", point, size)
	}
	t.Logf("task list hit point at %v (canvas %v)", point, size)
	return point
}

func assertTaskMenuAction(t *testing.T, ui *fyneUI, want map[int]TaskState) {
	t.Helper()
	for until := time.Now().Add(2 * time.Second); time.Now().Before(until); time.Sleep(time.Millisecond) {
		matched := true
		for id, state := range want {
			task, ok := ui.manager.taskCopy(id)
			matched = matched && ok && task.State == state
		}
		if matched {
			return
		}
	}
	t.Fatal("menu action did not produce the expected task states")
}

func TestTaskMenuOverlayFitsCanvas(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	w := test.NewWindow(widget.NewLabel("Workspace"))
	defer w.Close()
	c := w.Canvas()
	for _, size := range []fyne.Size{fyne.NewSize(420, 320), fyne.NewSize(120, 80)} {
		w.Resize(size)
		size = c.Size()
		count := 0
		items := fyne.NewMenu("Tasks", fyne.NewMenuItem("Test action", func() { count++ }))
		for i := 0; i < 8; i++ {
			items.Items = append(items.Items, fyne.NewMenuItem("Another action", nil))
		}
		stale := fyne.NewMenu("Old menu", fyne.NewMenuItem("Stale action", func() { t.Error("old menu handled the click") }))
		showBoundedTaskMenu(stale, c, fyne.NewPos(1, 1))
		showBoundedTaskMenu(items, c, fyne.NewPos(size.Width-1, size.Height-1))
		if got := len(c.Overlays().List()); got != 1 {
			t.Fatalf("queued opens left %d task menus instead of one", got)
		}
		overlay, ok := c.Overlays().Top().(*taskMenuOverlay)
		if !ok || !overlay.MinSize().IsZero() {
			t.Fatal("menu overlay contributes to the window minimum")
		}
		root := test.WidgetRenderer(overlay).Objects()[0].(*fyne.Container)
		panel := root.Objects[0]
		pos, panelSize := panel.Position(), panel.Size()
		if pos.X < 0 || pos.Y < 0 || pos.X+panelSize.Width > size.Width || pos.Y+panelSize.Height > size.Height || c.Size() != size {
			t.Fatalf("menu escaped canvas %v: position=%v size=%v (canvas now %v)", size, pos, panelSize, c.Size())
		}
		if size.Width > 200 {
			test.TapCanvas(c, pos.Add(fyne.NewPos(12, 12)))
		} else {
			overlay.TypedKey(&fyne.KeyEvent{Name: fyne.KeyDown})
			overlay.TypedKey(&fyne.KeyEvent{Name: fyne.KeyReturn})
		}
		if count != 1 || c.Overlays().Top() != nil {
			t.Fatal("menu item did not execute and dismiss the overlay")
		}
	}
}
