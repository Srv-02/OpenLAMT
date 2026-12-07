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
	d.oskUndock = newOSKIconButton(tip, icons.Undock, d.undockHint, d.osk.handBack, func() { d.setOSKFloating(true) })
	hide := newOSKIconButton(tip, icons.Close, staticHint(lang.L("Hide keyboard")), nil, func() { d.setOSKShown(false) })
	d.oskDock = newOSKPanel(d.osk, tip, false, d.oskUndock, hide)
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
// docked or in its window, the window hidden in the Console view. The menu items and the Undock
// symbol (locked while undockAllowed says no) follow. It reports whether it hid the keyboard's
// window; callers acting on a click then bring the device window to the front (raiseWindow),
// not those acting on an event in the background (the Console view after a boot).
func (d *DeviceWindow) syncOSK() (hid bool) {
	if d.osk == nil || d.closed {
		return false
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
	switch want := shown && floating && !d.consoleView; {
	case want && d.oskWin == nil:
		d.openOSKWindow()
	case want && !d.oskWinShown:
		d.showOSKWindow()
	case !want && d.oskWinShown:
		d.hideOSKWindow()
		hid = true
	}
	if d.undockAllowed() {
		d.oskUndock.Enable()
	} else {
		d.oskUndock.Disable()
	}
	d.oskItem.Checked, d.barItem.Checked = shown, d.barShown
	d.oskItem.Disabled, d.barItem.Disabled = d.consoleView, d.consoleView
	if d.keyboardPopup != nil {
		d.keyboardPopup.Refresh()
	}
	if s, ok := d.kvmStage.(*fyne.Container); ok {
		s.Refresh()
	}
	return hid
}

// undockAllowed reports whether the keyboard may have a window of its own: not while the device
// window is in full screen on macOS. Full screen is a Space of its own there, and the keyboard's
// window opened in a full screen Space of its own instead of above the picture. Entering full
// screen docks a floating keyboard there (dockForFullScreen).
func (d *DeviceWindow) undockAllowed() bool {
	return d.goos != "darwin" || !d.fullScreen
}

// dockForFullScreen docks a floating keyboard when full screen starts where undocking is not
// possible. It stays docked afterwards: the window shown again while macOS still animates out of
// full screen could land in the full screen Space. The stored default for new windows stays.
func (d *DeviceWindow) dockForFullScreen() {
	if !d.undockAllowed() {
		d.oskFloating = false
	}
}

// undockHint is the tooltip of the Undock symbol; disabled, it says why.
func (d *DeviceWindow) undockHint() string {
	if !d.undockAllowed() {
		return lang.L("Undocking is not possible in full screen on macOS")
	}
	return lang.L("Undock: open the keyboard in its own window")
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
	if d.syncOSK() {
		d.raiseWindow()
	}
	d.focusView()
}

func (d *DeviceWindow) setOSKFloating(on bool) {
	d.osk.hideTips()
	d.oskFloating, d.oskShown = on, true
	d.settings.SetOSKFloating(on)
	d.settings.SetOSKShown(true)
	if d.syncOSK() {
		d.raiseWindow()
		d.focusView()
	}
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
// The window has a fixed size, so it cannot be maximised or become a full screen window (macOS:
// no full screen button). It lives as long as the device window: Dock, Hide and its close
// button only hide it (hideOSKWindow).
func (d *DeviceWindow) openOSKWindow() {
	w := d.app.NewWindow(lang.L("On-Screen Keyboard") + " · " + d.name)
	tip := newTipper()
	dock := newOSKIconButton(tip, icons.Dock, staticHint(lang.L("Dock: show the keyboard below the picture again")), nil, func() { d.setOSKFloating(false) })
	p := newOSKPanel(d.osk, tip, true, dock)
	sink := newOSKSink(d.view, p)
	bg := style.BindRect(canvas.NewRectangle(nil), style.ColorNameToolbar, "")
	w.SetPadded(false)
	w.SetFixedSize(true)
	w.SetContent(container.NewStack(bg, sink))
	if dw, ok := w.(desktop.Window); ok {
		dw.RequestAlwaysOnTop()
	}
	w.SetCloseIntercept(d.closeOSKByUser)
	w.SetOnClosed(func() {
		p.remove()
		if d.oskWin == w { // closed by other means than closeOSKWindow
			d.oskWin, d.oskFloat, d.oskWinShown = nil, nil, false
		}
	})
	d.oskWin, d.oskFloat, d.oskWinShown = w, p, true
	w.Show()
	w.Canvas().Focus(sink)
	d.keepOSKAbove()
}

// showOSKWindow shows the hidden keyboard window again, with the focus on its sink.
func (d *DeviceWindow) showOSKWindow() {
	d.oskWinShown = true
	d.oskWin.Show()
	d.keepOSKAbove()
}

// keepOSKAbove asks the system to keep the keyboard's window above the device window, once the
// native windows exist; again after every show, in case hiding lost it.
func (d *DeviceWindow) keepOSKAbove() {
	w := d.oskWin
	fyne.Do(func() {
		if d.oskWin == w && d.oskWinShown {
			oswin.KeepAbove(w, d.win)
		}
	})
}

// closeOSKByUser is the close button of the keyboard's window: the keyboard is off.
func (d *DeviceWindow) closeOSKByUser() {
	d.setOSKShown(false)
}

// hideOSKWindow hides the keyboard's window. Hiding, not closing: when Fyne destroys a window on
// macOS it brings the app's master window (the start window) to the front (glfw driver,
// window.destroy and focusPreviousWindow).
func (d *DeviceWindow) hideOSKWindow() {
	d.osk.hideTips()
	d.oskWinShown = false
	d.oskWin.Hide()
}

// raiseWindow brings the device window to the front with the focus.
func (d *DeviceWindow) raiseWindow() {
	if d.onRaise != nil {
		d.onRaise()
	}
	d.win.RequestFocus()
}

// closeOSKWindow closes the keyboard's window for good, with the device window.
func (d *DeviceWindow) closeOSKWindow() {
	w := d.oskWin
	if w == nil {
		return
	}
	d.oskWin, d.oskFloat, d.oskWinShown = nil, nil, false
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
