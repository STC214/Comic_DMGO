//go:build windows && legacyui

package main

import (
	"runtime"
	"testing"

	"github.com/lxn/win"
)

func TestLegacyStatusRefreshKeepsSingleVersionControl(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	parent := win.CreateWindowEx(0, nativeStaticClass, nativeEmptyString, win.WS_POPUP, 0, 0, 32, 32, 0, 0, 0, nil)
	if parent == 0 {
		t.Fatal("failed to create hidden fixture window")
	}
	defer win.DestroyWindow(parent)
	ui := &nativeUI{hwnd: parent}
	ui.statusBar = ui.createStatic(0, 0, 10, 10, "status")
	ui.footerBar = ui.createStatic(0, 0, 10, 10, "version")
	status, footer := ui.statusBar, ui.footerBar
	if status == 0 || footer == 0 {
		t.Fatal("failed to create fixture controls")
	}
	for i := 1; i <= 8; i++ {
		ui.refreshMeta(AppState{Queue: i})
		if ui.footerBar != footer || win.GetParent(footer) != parent {
			t.Fatalf("status update %d replaced the footer", i)
		}
	}
	children := 0
	for child := win.GetWindow(parent, win.GW_CHILD); child != 0; child = win.GetWindow(child, win.GW_HWNDNEXT) {
		children++
	}
	if children != 2 {
		t.Fatalf("want status and version controls; got %d child controls", children)
	}
}
