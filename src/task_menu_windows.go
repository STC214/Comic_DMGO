//go:build windows && !legacyui

package main

import (
	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"
)

// The stock PopUpMenu overlay reports the whole canvas as its minimum size.
// A new overlay minimum can make the GLFW driver refit the native window.
// This overlay tracks the viewport without contributing to its minimum.
type taskMenuOverlay struct {
	widget.BaseWidget
	menu   *widget.Menu
	anchor fyne.Position
}

func showBoundedTaskMenu(items *fyne.Menu, c fyne.Canvas, anchor fyne.Position) {
	// Fast right-click callbacks can already be queued when the first overlay
	// opens. Keep only the latest menu so dismissing it never reveals an old one.
	if previous, ok := c.Overlays().Top().(*taskMenuOverlay); ok {
		previous.menu.Dismiss()
	}
	o := &taskMenuOverlay{menu: widget.NewMenu(items), anchor: anchor}
	o.ExtendBaseWidget(o)
	o.menu.OnDismiss = func() { c.Overlays().Remove(o) }
	o.Resize(c.Size())
	c.Overlays().Add(o)
	c.Focus(o)
	o.Refresh()
}

func (o *taskMenuOverlay) CreateRenderer() fyne.WidgetRenderer {
	return widget.NewSimpleRenderer(container.New(taskMenuLayout{o.anchor, o.menu}, container.NewScroll(o.menu)))
}

func (o *taskMenuOverlay) Tapped(*fyne.PointEvent)          { o.menu.Dismiss() }
func (o *taskMenuOverlay) TappedSecondary(*fyne.PointEvent) { o.menu.Dismiss() }
func (o *taskMenuOverlay) FocusGained()                     {}
func (o *taskMenuOverlay) FocusLost()                       {}
func (o *taskMenuOverlay) TypedRune(rune)                   {}

func (o *taskMenuOverlay) TypedKey(e *fyne.KeyEvent) {
	switch e.Name {
	case fyne.KeyDown:
		o.menu.ActivateNext()
	case fyne.KeyUp:
		o.menu.ActivatePrevious()
	case fyne.KeyEnter, fyne.KeyReturn, fyne.KeySpace:
		o.menu.TriggerLast()
	case fyne.KeyEscape:
		o.menu.Dismiss()
	}
}

type taskMenuLayout struct {
	anchor fyne.Position
	menu   *widget.Menu
}

func (l taskMenuLayout) Layout(objects []fyne.CanvasObject, size fyne.Size) {
	menuSize := l.menu.MinSize().Min(size)
	pos := fyne.NewPos(min(l.anchor.X, size.Width-menuSize.Width), min(l.anchor.Y, size.Height-menuSize.Height))
	if pos.X < 0 {
		pos.X = 0
	}
	if pos.Y < 0 {
		pos.Y = 0
	}
	objects[0].Move(pos)
	objects[0].Resize(menuSize)
}

func (taskMenuLayout) MinSize([]fyne.CanvasObject) fyne.Size { return fyne.Size{} }
