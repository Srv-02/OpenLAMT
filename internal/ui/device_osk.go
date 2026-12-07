package ui

import (
	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/lang"
	"fyne.io/fyne/v2/widget"

	"github.com/Srv-02/openlamt/internal/kvm"
	"github.com/Srv-02/openlamt/internal/typing"
	"github.com/Srv-02/openlamt/internal/ui/icons"
	"github.com/Srv-02/openlamt/internal/ui/oswin"
	"github.com/Srv-02/openlamt/internal/ui/style"
)

// The on-screen keyboard and the shortcut bar of the KVM view (issue #245). The check items
// "On-Screen Keyboard" and "Shortcut Bar" of the Keyboard menu show them; the symbols in the
// keyboard's head move it between below the picture and a window of its own. Both are part of
// the KVM stage, so the Console view hides them; its window hides too.

// buildOSK creates the keyboard, its docked panel and the shortcut bar. Called from buildKVM.
func (d *DeviceWindow) buildOSK() {
	d.oskShown, d.oskFloating, d.barShown = d.settings.OSKShown(), d.settings.OSKFloating(), d.settings.ShortcutBarShown()
	d.osk = newOSKKeyboard(d.oskLayout())
	d.osk.macHost = d.goos == "darwin"
	d.osk.send = d.sendKeys
	tip := newTipper()
	undock := newOSKIconButton(tip, icons.Undock, lang.L("Undock: open the keyboard in its own window"), func() { d.setOSKFloating(true) })
	hide := newOSKIconButton(tip, icons.Close, lang.L("Hide keyboard"), func() { d.setOSKShown(false) })
	d.oskDock = newOSKPanel(d.osk, tip, false, undock, hide)
	d.shortcuts = newShortcutBar(d.settings, d.osk)
	d.shortcuts.send = d.sendKeys
	d.shortcuts.focus = d.focusView
	d.osk.combo = d.shortcuts.suggestCombo
	d.osk.after = func() {
		if d.shortcuts.add.open {
			d.shortcuts.add.focus()
		} else {
			d.focusView()
		}
	}
	d.osk.changed = d.shortcuts.syncChips
	d.shortcutLayer = d.shortcuts.layer()
}

// oskLayout is the layout the keyboard shows: the one "Type clipboard" uses (Keyboard menu,
// then the global setting, then the system language).
func (d *DeviceWindow) oskLayout() typing.Layout {
	return d.resolveLayout(d.layoutChoice, d.settings.TypeLayout())
}

// sendKeys presses keys in this order and releases them in reverse, as live typing does, and
// gives the keyboard back to the picture. Nothing goes out without a session or while "Type
// clipboard" types.
func (d *DeviceWindow) sendKeys(keys []kvm.Key) {
	c := d.kvmClient
	if c == nil || d.typing != nil {
		return
	}
	d.touchIdle()
	for _, k := range keys {
		_ = c.KeyEvent(k, true) // a failed send ends the session; the frame loop reports it
	}
	for i := len(keys) - 1; i >= 0; i-- {
		_ = c.KeyEvent(keys[i], false)
	}
	d.focusView()
}

// syncOSK shows the keyboard and the bar as the settings say, in the KVM view: the keyboard
// docked or in its window, the window hidden in the Console view. The menu items follow.
func (d *DeviceWindow) syncOSK() {
	if d.osk == nil || d.closed {
		return
	}
	shown, floating := d.oskShown, d.oskFloating
	if shown && !floating {
		d.oskDock.Show()
	} else {
		d.osk.hideTips()
		d.oskDock.Hide()
	}
	if d.barShown {
		d.shortcutLayer.Show()
	} else {
		d.shortcuts.add.close()
		d.shortcutLayer.Hide()
	}
	switch {
	case shown && floating && d.oskWin == nil:
		d.openOSKWindow()
	case (!shown || !floating) && d.oskWin != nil:
		d.closeOSKWindow()
	}
	if d.oskWin != nil {
		if d.consoleView {
			d.oskWin.Hide()
		} else {
			d.oskWin.Show()
		}
	}
	d.oskItem.Checked, d.barItem.Checked = shown, d.barShown
	d.oskItem.Disabled, d.barItem.Disabled = d.consoleView, d.consoleView
	if d.keyboardPopup != nil {
		d.keyboardPopup.Refresh()
	}
	if s, ok := d.kvmStage.(*fyne.Container); ok {
		s.Refresh()
	}
}

// syncOSKActive lets the keys and chips send while a session runs and "Type clipboard" does not.
func (d *DeviceWindow) syncOSKActive() {
	if d.osk == nil {
		return
	}
	on := d.kvmClient != nil && d.typing == nil && !d.aborted
	d.osk.setActive(on)
	d.shortcuts.setActive(on)
}

func (d *DeviceWindow) setOSKShown(on bool) {
	d.oskShown = on
	d.settings.SetOSKShown(on)
	d.syncOSK()
	d.focusView()
}

func (d *DeviceWindow) setOSKFloating(on bool) {
	d.osk.hideTips()
	d.oskFloating, d.oskShown = on, true
	d.settings.SetOSKFloating(on)
	d.settings.SetOSKShown(true)
	d.syncOSK()
}

func (d *DeviceWindow) setShortcutBarShown(on bool) {
	d.barShown = on
	d.settings.SetShortcutBarShown(on)
	d.shortcuts.reload()
	d.syncOSK()
	d.focusView()
}

// openOSKWindow shows the keyboard in a window of its own, above the other windows where the
// system allows (not on native Wayland). Keys pressed while it has the focus go to the KVM view.
// Closing it hides the keyboard.
func (d *DeviceWindow) openOSKWindow() {
	w := d.app.NewWindow(lang.L("On-Screen Keyboard") + " · " + d.name)
	tip := newTipper()
	dock := newOSKIconButton(tip, icons.Dock, lang.L("Dock: show the keyboard below the picture again"), func() { d.setOSKFloating(false) })
	p := newOSKPanel(d.osk, tip, true, dock)
	sink := newOSKSink(d.view, p)
	bg := style.BindRect(canvas.NewRectangle(nil), style.ColorNameToolbar, "")
	w.SetPadded(false)
	w.SetContent(container.NewStack(bg, sink))
	if dw, ok := w.(desktop.Window); ok {
		dw.RequestAlwaysOnTop()
	}
	w.SetOnClosed(func() {
		p.remove()
		if d.oskWin == w { // closed by the user: the keyboard is off
			d.oskWin = nil
			d.osk.hideTips()
			d.oskShown = false
			d.settings.SetOSKShown(false)
			d.syncOSK()
		}
	})
	d.oskWin, d.oskFloat = w, p
	w.Show()
	w.Canvas().Focus(sink)
	fyne.Do(func() { // once the native windows exist
		if d.oskWin == w {
			oswin.KeepAbove(w, d.win)
		}
	})
}

// closeOSKWindow closes the keyboard's window without changing the setting.
func (d *DeviceWindow) closeOSKWindow() {
	w := d.oskWin
	if w == nil {
		return
	}
	d.oskWin, d.oskFloat = nil, nil
	d.osk.hideTips()
	w.Close()
}

func (d *DeviceWindow) toggleOSK() {
	d.setOSKShown(!d.oskShown)
}

func (d *DeviceWindow) toggleShortcutBar() {
	d.setShortcutBarShown(!d.barShown)
}

// oskSink is the content of the keyboard's window: it holds the focus there and hands physical
// keys to the KVM view, so typing goes on while the keyboard window is in front. Losing the
// focus releases held keys, as the KVM view does. It covers the whole window, so a click on a
// key does not take the focus away (the glfw driver keeps it on a focused object under the
// pointer).
type oskSink struct {
	widget.BaseWidget
	view    *kvmView
	content fyne.CanvasObject
}

var (
	_ fyne.Focusable    = (*oskSink)(nil)
	_ fyne.Tabbable     = (*oskSink)(nil)
	_ fyne.Shortcutable = (*oskSink)(nil)
	_ desktop.Keyable   = (*oskSink)(nil)
)

func newOSKSink(view *kvmView, content fyne.CanvasObject) *oskSink {
	s := &oskSink{view: view, content: content}
	s.ExtendBaseWidget(s)
	return s
}

func (s *oskSink) CreateRenderer() fyne.WidgetRenderer {
	return widget.NewSimpleRenderer(s.content)
}

func (s *oskSink) FocusGained()                {}
func (s *oskSink) FocusLost()                  { s.view.releaseAll() }
func (s *oskSink) TypedRune(rune)              {}
func (s *oskSink) TypedKey(*fyne.KeyEvent)     {}
func (s *oskSink) AcceptsTab() bool            { return true }
func (s *oskSink) TypedShortcut(fyne.Shortcut) {}
func (s *oskSink) KeyDown(e *fyne.KeyEvent)    { s.view.KeyDown(e) }
func (s *oskSink) KeyUp(e *fyne.KeyEvent)      { s.view.KeyUp(e) }
