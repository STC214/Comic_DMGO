//go:build windows && !legacyui

package main

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"unsafe"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

type captionRefreshProbe struct {
	fyne.Canvas
	objects []fyne.CanvasObject
}

func (c *captionRefreshProbe) Refresh(obj fyne.CanvasObject) {
	c.objects = append(c.objects, obj)
}

func TestCaptionFrameStyleKeepsNativeWindowBehavior(t *testing.T) {
	const style = win.WS_VISIBLE | win.WS_OVERLAPPEDWINDOW | win.WS_CLIPSIBLINGS
	if got, want := captionFrameStyle(win.GWL_STYLE, style), uint32(style&^win.WS_CAPTION); got != want {
		t.Errorf("ordinary style=%#x, want %#x", got, want)
	}
	const exStyle = win.WS_EX_APPWINDOW | win.WS_EX_ACCEPTFILES | win.WS_EX_WINDOWEDGE
	if got := captionFrameStyle(win.GWL_EXSTYLE, exStyle|win.WS_EX_CLIENTEDGE|win.WS_EX_DLGMODALFRAME|win.WS_EX_STATICEDGE); got != exStyle {
		t.Errorf("extended style=%#x, want %#x", got, exStyle)
	}
}

func TestCaptionFocusMessageDispatch(t *testing.T) {
	// Exercise the real subclass chain without showing or activating a window
	// on the user's desktop. The lower layer records requests that would have
	// been handed to Win32, instead of painting them with synthetic LPARAMs.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hwnd := win.CreateWindowEx(0, syscall.StringToUTF16Ptr("STATIC"), nil, 0, 0, 0, 0, 0, win.HWND_MESSAGE, 0, 0, nil)
	if hwnd == 0 {
		t.Fatal("failed to create message-only caption fixture")
	}
	defer win.DestroyWindow(hwnd)
	const uahCaption, uahFrame = 0x00ae, 0x00af
	const defaultID = 2
	var paint []uint32
	var activation, focus []uintptr
	probe := &captionRefreshProbe{}
	focusRefreshCounts := []int{}
	observe := syscall.NewCallback(func(h, msg, wp, lp, id, _ uintptr) uintptr {
		switch uint32(msg) {
		case win.WM_NCPAINT, uahCaption, uahFrame:
			paint = append(paint, uint32(msg))
			return 1
		case win.WM_NCACTIVATE:
			activation = append(activation, lp)
			return 1
		case win.WM_ACTIVATE:
			focus = append(focus, wp)
			focusRefreshCounts = append(focusRefreshCounts, len(probe.objects))
			return 0
		}
		return defaultCaptionProc(h, uint32(msg), wp, lp)
	})
	if ok, _, err := setCaptionSubclass.Call(uintptr(hwnd), observe, defaultID, 0); ok == 0 {
		t.Fatalf("cannot install the lower window procedure: %v", err)
	}
	defer removeCaptionSubclass.Call(uintptr(hwnd), observe, defaultID)
	if ok, _, err := setCaptionSubclass.Call(uintptr(hwnd), windowCaptionCallback, captionSubclassID, 0); ok == 0 {
		t.Fatalf("cannot install the production subclass: %v", err)
	}
	defer removeCaptionSubclass.Call(uintptr(hwnd), windowCaptionCallback, captionSubclassID)
	caption := canvas.NewRectangle(nil)
	windowCaptions[hwnd] = &windowCaptionState{canvas: probe, ui: &fyneUI{caption: caption}}
	defer delete(windowCaptions, hwnd)

	for _, active := range []uintptr{0, 1} {
		if result := win.SendMessage(hwnd, win.WM_NCACTIVATE, active, 0); result == 0 {
			t.Errorf("WM_NCACTIVATE(%d) rejected activation change", active)
		}
		for _, msg := range []uint32{win.WM_NCPAINT, uahCaption, uahFrame} {
			win.SendMessage(hwnd, msg, 0, 0)
		}
		win.SendMessage(hwnd, win.WM_ACTIVATE, active, 0)
	}
	if len(activation) != 2 || activation[0] != ^uintptr(0) || activation[1] != ^uintptr(0) {
		t.Errorf("native activation must retain normal handling without frame painting; LPARAMs=%v", activation)
	}
	if len(paint) != 0 {
		t.Errorf("native paint requests escaped to the lower window procedure: %x", paint)
	}
	if len(focus) != 2 || focus[0] != 0 || focus[1] != 1 {
		t.Errorf("Win32 must see both activation events, got %v", focus)
	}
	if len(probe.objects) != 2 || probe.objects[0] != caption || probe.objects[1] != caption {
		t.Errorf("expected one caption refresh after each activation without mouse input, got %d", len(probe.objects))
	} else if focusRefreshCounts[0] != 0 || focusRefreshCounts[1] != 1 {
		t.Errorf("caption refresh must follow default activation, got %v", focusRefreshCounts)
	}
	t.Logf("forwarded paint=%x, default activation=%v, client refreshes=%d", paint, focus, len(probe.objects))
}

func TestCaptionNativeFocusWithoutPointer(t *testing.T) {
	binary := os.Getenv("COMIC_CAPTION_SMOKE_EXE")
	if binary == "" {
		t.Skip("set COMIC_CAPTION_SMOKE_EXE to exercise real window activation")
	}
	t.Run("restored", func(t *testing.T) { exerciseCaptionFocusWithoutPointer(t, binary, false) })
	t.Run("maximized", func(t *testing.T) { exerciseCaptionFocusWithoutPointer(t, binary, true) })
}

func exerciseCaptionFocusWithoutPointer(t *testing.T, binary string, maximize bool) {
	t.Helper()
	app, root, finish := startCaptionSmokeWithPlacement(t, binary, persistedWindowPlacement{
		Valid: true, NormalPosition: persistedRect{Right: 660, Bottom: 670},
	})
	defer finish()
	t.Cleanup(func() {
		if t.Failed() {
			if data, err := os.ReadFile(filepath.Join(root, "logs", "comic_downloader.log")); err == nil {
				t.Logf("isolated app log:\n%s", data)
			}
		}
	})
	hwnd := findCaptionSmokeWindow(t, app, root, "native window caption enabled")
	if maximize {
		win.PostMessage(hwnd, win.WM_SYSCOMMAND, win.SC_MAXIMIZE, 0)
		waitForCaption(t, "maximize before changing focus", func() bool { return win.IsZoomed(hwnd) })
	}
	other := win.CreateWindowEx(0, syscall.StringToUTF16Ptr("STATIC"), syscall.StringToUTF16Ptr("Focus fixture"),
		win.WS_OVERLAPPEDWINDOW, 0, 0, 120, 100, 0, 0, 0, nil)
	if other == 0 {
		t.Fatal("failed to create a second window on the isolated desktop")
	}
	defer win.DestroyWindow(other)
	win.ShowWindow(other, win.SW_SHOWNA)
	thread := int32(windows.GetCurrentThreadId())
	target := int32(win.GetWindowThreadProcessId(hwnd, nil))
	if !win.AttachThreadInput(thread, target, true) {
		t.Fatal("failed to join input queues on the isolated desktop")
	}
	attached := true
	defer func() {
		if attached {
			win.AttachThreadInput(thread, target, false)
		}
	}()
	activate := func(window win.HWND) {
		win.SetActiveWindow(window)
		if got := win.GetActiveWindow(); got != window {
			t.Fatalf("activation did not change: active=%#x, want %#x", got, window)
		}
	}
	var before, after win.RECT
	checkFrameStyle := func(phase string) {
		t.Helper()
		style := uint32(win.GetWindowLong(hwnd, win.GWL_STYLE))
		extended := uint32(win.GetWindowLong(hwnd, win.GWL_EXSTYLE))
		if style&win.WS_CAPTION != 0 || extended&(win.WS_EX_DLGMODALFRAME|win.WS_EX_CLIENTEDGE|win.WS_EX_STATICEDGE) != 0 {
			t.Errorf("%s: native caption or edge styles can still paint over the canvas: style=%#08x extended=%#08x", phase, style, extended)
		}
		const behavior = win.WS_THICKFRAME | win.WS_SYSMENU | win.WS_MINIMIZEBOX | win.WS_MAXIMIZEBOX
		if style&behavior != behavior {
			t.Errorf("%s: resize or system commands lost native flags: style=%#08x", phase, style)
		}
	}
	activate(hwnd)
	checkFrameStyle("initial active")
	const pixelProbe = "COMIC_CAPTION_PIXEL_PROBE"
	probePixels := os.Getenv(pixelProbe) != ""
	var initial [6]win.COLORREF
	if probePixels {
		initial = sampleCaptionFocusPixels(t, hwnd, "initial active")
	}
	checkPixels := func(phase string) {
		t.Helper()
		if !probePixels {
			return
		}
		if got := sampleCaptionFocusPixels(t, hwnd, phase); got != initial {
			t.Errorf("%s: sampled window border changed from %#x to %#x", phase, initial, got)
		}
	}
	if !win.GetWindowRect(hwnd, &before) {
		t.Fatal("cannot read starting window bounds")
	}
	for i := 0; i < 5; i++ {
		activate(other)
		checkFrameStyle("inactive")
		checkPixels("inactive")
		activate(hwnd)
		checkFrameStyle("reactivated")
		checkPixels("reactivated")
	}
	if !win.GetWindowRect(hwnd, &after) || after != before {
		t.Fatalf("focus switches changed native bounds: before=%+v after=%+v", before, after)
	}
	if win.IsZoomed(hwnd) != maximize {
		t.Fatal("focus switches changed the window's maximize state")
	}
	t.Logf("five real activation round trips without sending mouse messages; bounds=%+v", after)
	if !win.AttachThreadInput(thread, target, false) {
		t.Fatal("failed to separate the input queues")
	}
	attached = false
	closeCaptionSmoke(t, hwnd, app)
}

// PrintWindow supplies native-frame evidence, but on a non-input desktop it
// need not capture the accelerated client surface. Compare the focus states
// rather than treating an empty or white client as the app's actual colors.
func sampleCaptionFocusPixels(t *testing.T, hwnd win.HWND, phase string) [6]win.COLORREF {
	t.Helper()
	var rect win.RECT
	if !win.GetWindowRect(hwnd, &rect) {
		t.Fatal("cannot read bounds for the pixel probe")
	}
	width, height := rect.Right-rect.Left, rect.Bottom-rect.Top
	mem := win.CreateCompatibleDC(0)
	if mem == 0 {
		t.Fatal("cannot create the caption probe DC")
	}
	defer win.DeleteDC(mem)
	info := win.BITMAPINFOHEADER{BiSize: uint32(unsafe.Sizeof(win.BITMAPINFOHEADER{})), BiWidth: width, BiHeight: -height, BiPlanes: 1, BiBitCount: 32}
	var bits unsafe.Pointer
	bmp := win.CreateDIBSection(mem, &info, win.DIB_RGB_COLORS, &bits, 0, 0)
	if bmp == 0 {
		t.Fatal("cannot create the caption probe bitmap")
	}
	defer win.DeleteObject(win.HGDIOBJ(bmp))
	prior := win.SelectObject(mem, win.HGDIOBJ(bmp))
	defer win.SelectObject(mem, prior)
	printWindow := captionUser.NewProc("PrintWindow")
	result, _, _ := printWindow.Call(uintptr(hwnd), uintptr(mem), 2) // PW_RENDERFULLCONTENT
	if result == 0 {
		t.Fatalf("%s: PrintWindow did not return native-frame evidence", phase)
	}
	var samples [6]win.COLORREF
	for i, pt := range [6][2]int32{{width / 2, 5}, {width / 2, 19}, {width / 2, 34}, {2, 150}, {width - 2, 150}, {width / 2, height - 3}} {
		samples[i] = win.GetPixel(mem, pt[0], pt[1])
		if samples[i] == win.COLORREF(0xffffffff) {
			t.Fatalf("%s: invalid pixel at %v", phase, pt)
		}
	}
	t.Logf("%s PrintWindow sampled COLORREFs=%#x", phase, samples)
	return samples
}
