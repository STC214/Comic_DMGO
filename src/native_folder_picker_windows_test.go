//go:build windows && !legacyui

package main

import (
	"os"
	"syscall"
	"testing"

	"github.com/lxn/win"
)

func TestNativeChromiumFolderPickerCancels(t *testing.T) {
	binary := os.Getenv("COMIC_CAPTION_SMOKE_EXE")
	if binary == "" {
		t.Skip("set COMIC_CAPTION_SMOKE_EXE to create the isolated test desktop")
	}
	app, root, finish := startCaptionSmoke(t, binary)
	defer finish()
	appWindow := findCaptionSmokeWindow(t, app, root, "native window caption enabled")
	owner := win.CreateWindowEx(0, syscall.StringToUTF16Ptr("STATIC"), nil, win.WS_OVERLAPPEDWINDOW,
		0, 0, 320, 200, 0, 0, 0, nil)
	if owner == 0 {
		t.Fatal("could not create isolated dialog owner")
	}
	defer win.DestroyWindow(owner)
	observed := false
	callback := syscall.NewCallback(func(hwnd uintptr, msg uint32, id uintptr, tick uint32) uintptr {
		picker := win.FindWindow(syscall.StringToUTF16Ptr("#32770"), syscall.StringToUTF16Ptr("选择 Chromium 所在目录"))
		if picker != 0 && win.GetWindow(picker, win.GW_OWNER) == owner {
			observed = true
			win.PostMessage(picker, win.WM_CLOSE, 0, 0)
		}
		return 0
	})
	timer := win.SetTimer(0, 0, 100, callback)
	if timer == 0 {
		t.Fatal("could not arm the isolated dialog cancellation timer")
	}
	defer win.KillTimer(0, timer)
	path, selected, err := openNativeChromiumFolder(owner, "")
	if !observed || err != nil || selected || path != "" {
		t.Fatalf("native modal cancellation: observed=%v selected=%v path=%q err=%v", observed, selected, path, err)
	}
	closeCaptionSmoke(t, appWindow, app)
}
