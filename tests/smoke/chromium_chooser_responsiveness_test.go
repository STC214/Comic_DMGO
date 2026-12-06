//go:build windows && !legacyui

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/storage"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"
	"golang.org/x/sys/windows"
)

const chooserModeEnv = "COMIC_AUDIT_NATIVE_CHOOSER_MODE"

func init() {
	mode := os.Getenv(chooserModeEnv)
	if mode == "" {
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		if err := os.WriteFile("probe-entered", []byte(mode), 0600); err != nil {
			os.Exit(2)
		}
		if mode == "timeout" {
			time.Sleep(45 * time.Second)
		}
		os.Exit(7)
	}
	if len(os.Args) == 1 {
		runtime.LockOSThread()
		err := chooserNativeScenario(mode)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
}

func chooserFindObject(root fyne.CanvasObject, predicate func(fyne.CanvasObject) bool) fyne.CanvasObject {
	if root == nil {
		return nil
	}
	if predicate(root) {
		return root
	}
	var children []fyne.CanvasObject
	switch item := root.(type) {
	case *widget.PopUp:
		children = []fyne.CanvasObject{item.Content}
	case *fyne.Container:
		children = item.Objects
	case fyne.Widget:
		children = test.WidgetRenderer(item).Objects()
	}
	for _, child := range children {
		if found := chooserFindObject(child, predicate); found != nil {
			return found
		}
	}
	return nil
}

func chooserNativeScenario(mode string) error {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	selected := filepath.Join(root, "selected")
	oldPath := filepath.Join(root, "old", "chrome.exe")
	a := app.NewWithID("comic.audit.manual.chooser")
	a.Preferences().SetString("fyne:fileDialogLastFolder", storage.NewFileURI(selected).String())
	w := a.NewWindow("Comic PC isolated Chromium chooser")
	w.SetContent(widget.NewLabel("Chromium chooser acceptance"))
	w.Resize(fyne.NewSize(900, 620))
	w.Show()
	ui := &fyneUI{app: a, window: w, chromiumPath: oldPath, persistedState: &persistedAppState{}}
	ui.persistedState.UI.ChromiumPath = oldPath
	setChromiumPath(oldPath)
	ready := false
	var result error
	go fyne.Do(func() {
		ui.chooseChromiumDirectory(func() { ready = true })
		object := chooserFindObject(w.Canvas().Overlays().Top(), func(obj fyne.CanvasObject) bool {
			btn, ok := obj.(*widget.Button)
			return ok && btn.Importance == widget.HighImportance && !btn.Disabled()
		})
		btn, ok := object.(*widget.Button)
		if !ok {
			result = fmt.Errorf("enabled primary button not found")
			a.Quit()
			return
		}
		begin := time.Now()
		want := "chromium verification failed: exit status 7"
		if mode == "timeout" {
			want = "chromium verification timed out"
		}
		findError := func() fyne.CanvasObject {
			return chooserFindObject(w.Canvas().Overlays().Top(), func(obj fyne.CanvasObject) bool {
				label, ok := obj.(*widget.Label)
				return ok && strings.Contains(strings.ToLower(label.Text), want)
			})
		}
		go func() {
			deadline := time.Now().Add(38 * time.Second)
			for {
				data, _ := os.ReadFile(filepath.Join(root, "probe-entered"))
				if string(data) == mode {
					break
				}
				if time.Now().After(deadline) {
					fyne.Do(func() { result = fmt.Errorf("fixture probe did not start"); a.Quit() })
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			queued := time.Now()
			var responseDelay time.Duration
			fyne.DoAndWait(func() { responseDelay = time.Since(queued) })
			for {
				var finished bool
				fyne.DoAndWait(func() {
					label := findError()
					if label == nil && time.Now().Before(deadline) {
						return
					}
					finished = true
					defer a.Quit()
					if mode == "timeout" && responseDelay > 2*time.Second {
						result = fmt.Errorf("desktop callback was blocked for %.3fs while version probe ran", responseDelay.Seconds())
						return
					}
					if label == nil || ready || ui.chromiumPath != oldPath || ui.persistedState.UI.ChromiumPath != oldPath {
						result = fmt.Errorf("error dialog or unchanged path not observed")
						return
					}
					result = os.WriteFile(filepath.Join(root, "result.txt"), []byte(fmt.Sprintf("%s after %.3fs; desktop callback waited %.3fs; original path retained",
						label.(*widget.Label).Text, time.Since(begin).Seconds(), responseDelay.Seconds())), 0600)
				})
				if finished {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
		}()
		test.Tap(btn)
	})
	a.Run()
	return result
}

func TestAuditManualChromiumChooserOnIsolatedDesktop(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"nonzero", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv(chooserModeEnv, mode)
			t.Setenv("USERPROFILE", root)
			t.Setenv("APPDATA", filepath.Join(root, "appdata"))
			t.Setenv("LOCALAPPDATA", filepath.Join(root, "local"))
			t.Setenv("LANG", "en")
			for _, sub := range []string{"selected", "old", "Desktop", "Documents", "Downloads", "Pictures", "Music", "Videos"} {
				if err := os.Mkdir(filepath.Join(root, sub), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(root, "old", "chrome.exe"), []byte("original path fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "selected", "chrome.exe"), binary, 0700); err != nil {
				t.Fatal(err)
			}
			proc, finish := startCaptionTestDesktop(t, exe, root)
			defer finish()
			if status, err := windows.WaitForSingleObject(proc.Process, 65000); err != nil || status != windows.WAIT_OBJECT_0 {
				t.Fatalf("native chooser harness did not finish: %d %v", status, err)
			}
			var code uint32
			if err := windows.GetExitCodeProcess(proc.Process, &code); err != nil || code != 0 {
				t.Fatalf("native chooser harness exit=%d err=%v", code, err)
			}
			raw, err := os.ReadFile(filepath.Join(root, "result.txt"))
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%s", raw)
		})
	}
}
