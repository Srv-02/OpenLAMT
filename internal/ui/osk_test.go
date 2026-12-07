package ui

import (
	"reflect"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/test"

	"github.com/Srv-02/openlamt/internal/kvm"
	"github.com/Srv-02/openlamt/internal/kvm/kvmtest"
	"github.com/Srv-02/openlamt/internal/typing"
)

// TestOSKModelFollowsInputview: the modifier logic ported from inputview. A click holds a
// modifier for the next key, a character key clears it; a double click locks it until the next
// click; Caps Lock toggles and stays; a modifier used while held down (chording) goes off on
// release.
func TestOSKModelFollowsInputview(t *testing.T) {
	var m oskModel
	m.modifierDown(oskShift)
	m.modifierUp(oskShift)
	if !m.latched(oskShift) || m.locked(oskShift) {
		t.Fatal("a click must hold Shift for the next key")
	}
	if s := m.characterKey(); s != oskShift || m.sm.hasState(oskShift) {
		t.Fatalf("the key goes out with Shift (%d), which is cleared afterwards (%d)", s, m.sm.state)
	}

	// double click: down, up, then DOUBLE_CLICK instead of the second down; its up does nothing
	m.modifierDown(oskCtrl)
	m.modifierUp(oskCtrl)
	m.modifierDoubleClick(oskCtrl)
	if !m.locked(oskCtrl) {
		t.Fatal("a double click must lock Ctrl")
	}
	if s := m.characterKey(); s != oskCtrl || !m.locked(oskCtrl) {
		t.Fatalf("a locked Ctrl stays: %d", m.sm.state)
	}
	m.modifierDown(oskCtrl)
	m.modifierUp(oskCtrl)
	if m.sm.hasState(oskCtrl) {
		t.Fatal("the next click releases a locked Ctrl")
	}

	// Caps Lock toggles on each click and is not cleared by a character key
	m.modifierDown(oskCapsLock)
	m.modifierUp(oskCapsLock)
	if !m.locked(oskCapsLock) {
		t.Fatal("Caps Lock on")
	}
	m.characterKey()
	if !m.sm.hasState(oskCapsLock) {
		t.Fatal("Caps Lock must survive a key")
	}
	m.modifierDown(oskCapsLock)
	m.modifierUp(oskCapsLock)
	if m.sm.hasState(oskCapsLock) {
		t.Fatal("Caps Lock off")
	}

	// chording: Alt held down while a key is pressed goes off on release
	m.modifierDown(oskAlt)
	if s := m.characterKey(); s != oskAlt {
		t.Fatalf("held Alt goes out with the key: %d", s)
	}
	m.modifierUp(oskAlt)
	if m.sm.hasState(oskAlt) {
		t.Fatal("a chorded Alt must go off")
	}

	// Shift and AltGr together
	m.modifierDown(oskShift)
	m.modifierUp(oskShift)
	m.modifierDown(oskAltGr)
	m.modifierUp(oskAltGr)
	if s := m.characterKey(); s != oskShift|oskAltGr || m.sm.state != 0 {
		t.Fatalf("Shift+AltGr: %d, then %d", s, m.sm.state)
	}
}

// TestOSKPointerDoubleClick: a second press within 500 ms is a double click (pointeractionbundle.js).
func TestOSKPointerDoubleClick(t *testing.T) {
	var p oskPointer
	t0 := time.Unix(1000, 0)
	if p.down(t0) || p.up() {
		t.Fatal("the first press is no double click")
	}
	if !p.down(t0.Add(300*time.Millisecond)) || !p.up() {
		t.Fatal("a press 300 ms later is a double click, and its release ends it")
	}
	if p.down(t0.Add(time.Second)) {
		t.Fatal("700 ms after the last press is no double click")
	}
}

// TestOSKLegends: every key shows the level of Shift and AltGr; Caps Lock reverses the case of
// letters only where the mapping goes both ways.
func TestOSKLegends(t *testing.T) {
	de := typing.Legends(typing.LayoutDE)
	for _, c := range []struct {
		pos   uint32
		state oskStateType
		want  rune
		dead  bool
	}{
		{'q', 0, 'q', false}, {'q', oskShift, 'Q', false}, {'q', oskAltGr, '@', false}, {'q', oskShift | oskAltGr, 0, false},
		{'q', oskCapsLock, 'Q', false}, {'q', oskCapsLock | oskShift, 'q', false},
		{'1', oskCapsLock, '1', false}, {'[', oskCapsLock, 'Ü', false}, {'-', oskCapsLock, 'ß', false},
		{'m', oskAltGr | oskCapsLock, 'µ', false}, {'`', 0, '^', true}, {typing.KeyISO, oskAltGr, '|', false},
	} {
		if got := oskLegend(de[c.pos], c.state); got.Char != c.want || got.Dead != c.dead {
			t.Errorf("%q state %d: %q dead=%v, want %q", rune(c.pos), c.state, got.Char, got.Dead, c.want)
		}
	}
}

// TestOSKRows: every row ends flush at 15 units, ISO and ANSI, and the keys of the grid send
// real keys.
func TestOSKRows(t *testing.T) {
	for _, ansi := range []bool{false, true} {
		for i, r := range oskRows(ansi) {
			w := float32(0)
			for _, k := range r.main {
				w += k.w
				if k.kind != oskGap && k.kind != oskMod && k.key == kvm.KeyUnknown {
					t.Errorf("ansi=%v row %d: key %+v sends nothing", ansi, i, k)
				}
			}
			if w != oskMainWidth {
				t.Errorf("ansi=%v row %d: %v units", ansi, i, w)
			}
		}
	}
	iso := oskPlace(oskRows(false))
	if !iso[0].spec.enter {
		t.Fatal("the ISO Enter comes first, so the key below its upper part wins")
	}
	if k := oskCharKey(typing.KeyISO, 1); k.key != kvm.IntlBackslash {
		t.Fatalf("ISO key: %v", k.key)
	}
}

// oskHarness is a connected device window with the docked keyboard and the shortcut bar.
func oskHarness(t *testing.T) (*kvmHarness, *testClock) {
	t.Helper()
	k := newKVMDevice(t, &sessionFake{}, kvmtest.Options{})
	k.d.setOSKShown(true)
	k.d.setShortcutBarShown(true)
	t.Cleanup(func() {
		k.d.settings.SetOSKShown(false)
		k.d.settings.SetShortcutBarShown(false)
		k.d.settings.SetOSKFloating(false)
		k.d.settings.SetShortcuts(nil)
	})
	k.connect(t, false)
	return k, oskClock(k.d.osk)
}

// keyMsgs is a press and a release per keysym of syms: down in order, up in reverse.
func keyMsgs(syms ...uint32) [][]byte {
	var out [][]byte
	for _, s := range syms {
		out = append(out, keyMsg(s, true))
	}
	for i := len(syms) - 1; i >= 0; i-- {
		out = append(out, keyMsg(syms[i], false))
	}
	return out
}

// TestOSKSendsModifiersWithTheKey: Ctrl and Alt clicked, then F2: one combination goes out, the
// modifiers come off, and the bar suggests "+ Ctrl+Alt+F2"; adding it stores the physical keys.
func TestOSKSendsModifiersWithTheKey(t *testing.T) {
	h, _ := oskHarness(t)
	d := h.d
	if !d.oskDock.Visible() || !d.shortcutLayer.Visible() || !d.osk.active {
		t.Fatalf("docked %v bar %v active %v", d.oskDock.Visible(), d.shortcutLayer.Visible(), d.osk.active)
	}
	clickMod(oskKeyOf(t, d.oskDock, "Ctrl"))
	clickMod(oskKeyOf(t, d.oskDock, "Alt"))
	oskKeyOf(t, d.oskDock, "F2").Tapped(nil)
	want := keyMsgs(0xffe3, 0xffe9, 0xffbf)
	if got := waitInput(t, h.srv, len(want)); !reflect.DeepEqual(got, want) {
		t.Fatalf("sent %x, want %x", got, want)
	}
	if d.osk.model.sm.state != 0 {
		t.Fatalf("modifiers still on: %d", d.osk.model.sm.state)
	}
	if !reflect.DeepEqual(d.shortcuts.suggest, []kvm.Key{kvm.ControlLeft, kvm.AltLeft, kvm.F2}) || d.shortcuts.suggestChip.text() != "+ Ctrl+Alt+F2" {
		t.Fatalf("suggestion %v %q", d.shortcuts.suggest, d.shortcuts.suggestChip.text())
	}
	test.Tap(d.shortcuts.suggestChip)
	if got := d.settings.prefs.StringList(prefShortcuts); !reflect.DeepEqual(got, []string{"ControlLeft+AltLeft+F2"}) || d.shortcuts.suggest != nil {
		t.Fatalf("stored %v, suggestion %v", got, d.shortcuts.suggest)
	}
	if d.win.Canvas().Focused() != d.view {
		t.Fatalf("the picture must get the keyboard back: %T", d.win.Canvas().Focused())
	}
}

// TestOSKGermanAltGrAndISOKey: AltGr is the right Alt key (0xffea) and the ISO key goes out as
// Intel's code, both measured on AMT 16.1; the legend of the ISO key follows AltGr.
func TestOSKGermanAltGrAndISOKey(t *testing.T) {
	h, _ := oskHarness(t)
	d := h.d
	d.setLayout("de")
	altgr := oskKeyOf(t, d.oskDock, "AltGr")
	clickMod(altgr)
	var iso *oskKey
	for _, k := range d.oskDock.board.keys {
		if k.spec.pos == typing.KeyISO {
			iso = k
		}
	}
	if iso == nil {
		t.Fatal("no ISO key on the German keyboard")
	}
	if l, _, _, _ := iso.face(); l != "|" {
		t.Fatalf("ISO key with AltGr shows %q", l)
	}
	iso.Tapped(nil)
	want := keyMsgs(0xffea, 0x17170056)
	if got := waitInput(t, h.srv, len(want)); !reflect.DeepEqual(got, want) {
		t.Fatalf("sent %x, want %x", got, want)
	}
	if l, _, _, _ := iso.face(); l != "<" {
		t.Fatalf("after the key the ISO key shows %q", l)
	}
	d.setLayout("us")
	for _, k := range d.oskDock.board.keys {
		if k.spec.pos == typing.KeyISO {
			t.Fatal("English (US) has no ISO key")
		}
	}
}

// TestOSKCapsAndLockedModifier: Caps Lock goes to the remote on every click; a locked Shift
// stays for several keys and goes off with the next click.
func TestOSKCapsAndLockedModifier(t *testing.T) {
	h, clock := oskHarness(t)
	d := h.d
	caps := oskKeyOf(t, d.oskDock, "Caps")
	clickMod(caps)
	if got := waitInput(t, h.srv, 2); !reflect.DeepEqual(got, keyMsgs(0xffe5)) {
		t.Fatalf("Caps Lock: %x", got)
	}
	clickMod(caps)
	waitInput(t, h.srv, 4)
	shift := oskKeyOf(t, d.oskDock, "Shift")
	clickMod(shift)
	clock.quick = true
	clickMod(shift)
	clock.quick = false
	if !d.osk.model.locked(oskShift) {
		t.Fatal("double click locks Shift")
	}
	if _, look, _, _ := shift.face(); look != oskLookLocked {
		t.Fatalf("look %d", look)
	}
	tab := oskKeyOf(t, d.oskDock, "Tab")
	tab.Tapped(nil)
	tab.Tapped(nil)
	want := append(keyMsgs(0xffe1, 0xff09), keyMsgs(0xffe1, 0xff09)...)
	if got := waitInput(t, h.srv, 4+len(want)); !reflect.DeepEqual(got[4:], want) {
		t.Fatalf("locked Shift: %x", got[4:])
	}
	clickMod(shift)
	if d.osk.model.sm.state != 0 {
		t.Fatal("a click releases the locked Shift")
	}
}

// TestOSKInactiveWithoutSession: without a session the keys send nothing and look disabled;
// PrintScreen is greyed (not tested with AMT) and says so.
func TestOSKInactiveWithoutSession(t *testing.T) {
	h, _ := oskHarness(t)
	d := h.d
	prt := oskKeyOf(t, d.oskDock, "PrtSc")
	prt.Tapped(nil)
	prt.MouseIn(nil)
	if d.oskDock.tip.text != "Not tested with Intel AMT yet." || !d.oskDock.tip.box.Visible() {
		t.Fatalf("tooltip %q", d.oskDock.tip.text)
	}
	prt.MouseOut()
	h.disconnect(t)
	before := len(inputMessages(h.srv))
	if d.osk.active || prt.enabled() {
		t.Fatal("keys active without a session")
	}
	clickMod(oskKeyOf(t, d.oskDock, "Ctrl"))
	oskKeyOf(t, d.oskDock, "F1").Tapped(nil)
	if d.osk.model.sm.state != 0 || len(inputMessages(h.srv)) != before {
		t.Fatal("a key without a session")
	}
}

// TestShortcutBarAddEditRemove: the Add field reads key names in any order and case; a
// combination the bar has is not added again, its chip lights up; editing removes with the ×,
// a click on a chip then sends nothing; a right click removes too. A chip sends its keys.
func TestShortcutBarAddEditRemove(t *testing.T) {
	h, _ := oskHarness(t)
	d := h.d
	b := d.shortcuts
	flashTime = 20 * time.Millisecond
	t.Cleanup(func() { flashTime = shortcutFlashOn })
	flashed := make(chan struct{}, 4)
	b.onFlashed = func() { signal(flashed) }

	test.Tap(b.addBtn)
	if !b.add.open || d.osk.compose == nil || d.win.Canvas().Focused() != b.add.entry {
		t.Fatal("Add opens with the field focused")
	}
	b.add.entry.SetText("Alt+Ctrl+F2")
	b.add.submit()
	if got := d.settings.prefs.StringList(prefShortcuts); !reflect.DeepEqual(got, []string{"ControlLeft+AltLeft+F2"}) || b.add.open {
		t.Fatalf("stored %v open %v", got, b.add.open)
	}
	if b.chips[0].text() != "Ctrl+Alt+F2" {
		t.Fatalf("chip %q", b.chips[0].text())
	}

	// the same keys again: nothing added, the chip lights up for a moment
	test.Tap(b.addBtn)
	b.add.entry.SetText("ctrl + alt + f2")
	b.add.submit()
	if len(b.favs) != 1 || !b.chips[0].flash {
		t.Fatalf("duplicate: %d chips, flash %v", len(b.favs), b.chips[0].flash)
	}
	recv(t, flashed)
	if b.chips[0].flash {
		t.Fatal("the chip stays lit")
	}

	// a refused name stays in the field, marked
	test.Tap(b.addBtn)
	b.add.entry.SetText("Ctrl+Bogus")
	b.add.submit()
	if !b.add.open || b.add.entry.Validate() == nil {
		t.Fatal("an unknown key must be refused")
	}
	// keys clicked on the on-screen keyboard fill the field and are not sent
	before := len(inputMessages(h.srv))
	clickMod(oskKeyOf(t, d.oskDock, "Win"))
	d.setLayout("de")
	for _, k := range d.oskDock.board.keys {
		if k.spec.pos == 'l' {
			k.Tapped(nil)
		}
	}
	if b.add.entry.Text != "Win+L" || len(inputMessages(h.srv)) != before {
		t.Fatalf("field %q, %d messages sent", b.add.entry.Text, len(inputMessages(h.srv))-before)
	}
	b.add.submit()
	if len(b.favs) != 2 || b.chips[1].text() != "Win+L" {
		t.Fatalf("favorites %v", b.favs)
	}

	// a chip sends its keys
	test.Tap(b.chips[1])
	want := keyMsgs(0xffe7, 'l')
	if got := waitInput(t, h.srv, before+len(want)); !reflect.DeepEqual(got[before:], want) {
		t.Fatalf("chip sent %x", got[before:])
	}

	// editing: a click sends nothing, the × removes
	test.Tap(b.editBtn)
	n := len(inputMessages(h.srv))
	b.chips[1].Tapped(&fyne.PointEvent{Position: fyne.NewPos(2, 2)})
	if len(b.favs) != 2 || len(inputMessages(h.srv)) != n {
		t.Fatal("a click on a chip while editing")
	}
	c := b.chips[1]
	c.Tapped(&fyne.PointEvent{Position: fyne.NewPos(c.Size().Width-4, 4)})
	if len(b.favs) != 1 {
		t.Fatalf("× did not remove: %v", b.favs)
	}
	test.Tap(b.editBtn)
	b.chips[0].TappedSecondary(nil)
	if len(b.favs) != 0 || len(d.settings.Shortcuts()) != 0 {
		t.Fatal("right click did not remove")
	}
}

// TestKeyboardMenuShowsKeyboardAndBar: the check items switch the docked keyboard and the bar;
// the Console view hides both and greys the items.
func TestKeyboardMenuShowsKeyboardAndBar(t *testing.T) {
	h := newKVMDevice(t, &sessionFake{}, kvmtest.Options{})
	d := h.d
	t.Cleanup(func() { d.settings.SetOSKShown(false); d.settings.SetShortcutBarShown(false) })
	if d.oskDock.Visible() || d.shortcutLayer.Visible() {
		t.Fatal("both start hidden")
	}
	d.showKeyboardMenu()
	tapMenuItem(t, d.keyboardPopup, d.keyboardMenu, d.oskItem)
	d.showKeyboardMenu()
	tapMenuItem(t, d.keyboardPopup, d.keyboardMenu, d.barItem)
	if !d.oskDock.Visible() || !d.shortcutLayer.Visible() || !d.oskItem.Checked || !d.barItem.Checked {
		t.Fatal("menu items did not show the keyboard and the bar")
	}
	if d.keyboardMenu.Items[3].Label != "Layout of the remote computer" {
		t.Fatalf("heading %q", d.keyboardMenu.Items[3].Label)
	}
	d.setConsoleView(true)
	if d.kvmStage.Visible() || !d.oskItem.Disabled {
		t.Fatal("the Console view must hide the keyboard")
	}
	d.setConsoleView(false)
	test.Tap(d.oskDock.buttons[1]) // Hide
	if d.oskDock.Visible() || d.settings.OSKShown() {
		t.Fatal("Hide must switch the keyboard off")
	}
}

// TestOSKOwnWindow: Undock opens the keyboard in a window of its own with a fixed size; keys
// typed there go to the session; Dock hides the window, brings the keyboard back below the
// picture and the device window to the front (closing the window on macOS brought the start
// window forward); the close button switches the keyboard off the same way; the window closes
// with the device window.
func TestOSKOwnWindow(t *testing.T) {
	h, _ := oskHarness(t)
	d := h.d
	raised := 0
	d.onRaise = func() { raised++ }
	test.Tap(d.oskDock.buttons[0]) // Undock
	if d.oskWin == nil || !d.oskWinShown || d.oskDock.Visible() || !d.settings.OSKFloating() {
		t.Fatal("Undock must open the window")
	}
	if !d.oskWin.FixedSize() {
		t.Fatal("the keyboard's window must not be resizable (no full screen on macOS)")
	}
	sink, ok := d.oskWin.Content().(*fyne.Container).Objects[1].(*oskSink)
	if !ok || d.oskWin.Canvas().Focused() != sink {
		t.Fatal("the window's keys go to its sink")
	}
	sink.KeyDown(ev(30, "A")) // evdev KEY_A
	sink.KeyUp(ev(30, "A"))
	if got := waitInput(t, h.srv, 2); !reflect.DeepEqual(got, [][]byte{keyMsg('a', true), keyMsg('a', false)}) {
		t.Fatalf("typed %x", got)
	}
	oskKeyOf(t, d.oskFloat, "Esc").Tapped(nil)
	waitInput(t, h.srv, 4)

	d.setConsoleView(true)
	if d.oskWinShown || raised != 0 {
		t.Fatalf("the Console view hides the window without raising the device window (%d): it may come from a boot in the background", raised)
	}
	d.setConsoleView(false)
	if !d.oskWinShown {
		t.Fatal("the KVM view shows the window again")
	}
	w := d.oskWin
	raised = 0
	test.Tap(d.oskFloat.buttons[0]) // Dock
	if d.oskWin != w || d.oskWinShown || !d.oskDock.Visible() || d.settings.OSKFloating() {
		t.Fatal("Dock must hide the window, not close it")
	}
	if raised != 1 || d.win.Canvas().Focused() != d.view {
		t.Fatalf("Dock must bring the device window to the front (%d) with the focus on the picture", raised)
	}
	test.Tap(d.oskDock.buttons[0])
	if d.oskWin != w || !d.oskWinShown || len(d.osk.panels) != 2 {
		t.Fatalf("Undock must show the same window again (%d panels)", len(d.osk.panels))
	}
	raised = 0
	d.closeOSKByUser()
	if d.oskWin != w || d.oskWinShown || d.settings.OSKShown() || d.oskItem.Checked || raised != 1 {
		t.Fatal("the close button hides the window and switches the keyboard off")
	}
	d.win.Close()
	if d.oskWin != nil || len(d.osk.panels) != 1 {
		t.Fatalf("the window must close with the device window: %d panels left", len(d.osk.panels))
	}
}

// TestOSKNoUndockInMacFullScreen: on macOS full screen docks a floating keyboard and locks
// Undock with a tooltip that says why; leaving full screen unlocks it, the keyboard stays
// docked. Elsewhere the keyboard keeps floating in full screen.
func TestOSKNoUndockInMacFullScreen(t *testing.T) {
	h, _ := oskHarness(t)
	d := h.d
	d.revealHeight = func() float32 { return 0 }
	test.Tap(d.oskDock.buttons[0]) // Undock
	d.setFullScreen(true)
	if !d.oskWinShown || d.oskUndock.Disabled() {
		t.Fatal("outside macOS the keyboard floats in full screen")
	}
	d.setFullScreen(false)

	d.goos = "darwin"
	raised := 0
	d.onRaise = func() { raised++ }
	d.setFullScreen(true)
	if d.oskWinShown || !d.oskDock.Visible() || d.oskFloating || raised != 1 {
		t.Fatalf("full screen on macOS must dock the keyboard (window %v, raised %d)", d.oskWinShown, raised)
	}
	if !d.settings.OSKFloating() {
		t.Fatal("docking for full screen is no choice of the user: the stored default stays")
	}
	if !d.oskUndock.Disabled() || d.undockHint() != "Undocking is not possible in full screen on macOS" {
		t.Fatalf("Undock must be locked: %v %q", d.oskUndock.Disabled(), d.undockHint())
	}
	test.Tap(d.oskUndock)
	if d.oskWinShown || d.oskFloating {
		t.Fatal("a locked Undock does nothing")
	}
	d.setFullScreen(false)
	if d.oskUndock.Disabled() || d.oskWinShown || !d.oskDock.Visible() {
		t.Fatal("after full screen Undock is free and the keyboard stays docked")
	}
}

// TestOSKClickKeepsViewFocus replays what the glfw driver does on a click on the docked
// keyboard: it takes the focus from the KVM view at the press and at the release, after
// MouseDown and MouseUp, then taps. The picture must have the focus afterwards, also after a
// modifier and a click between the keys, so physical keys (Alt+Tab) still reach the session.
func TestOSKClickKeepsViewFocus(t *testing.T) {
	h, _ := oskHarness(t)
	d := h.d
	c := d.win.Canvas()
	click := func(o fyne.CanvasObject) {
		if m, ok := o.(desktop.Mouseable); ok {
			m.MouseDown(&desktop.MouseEvent{})
		}
		c.Unfocus()
		if m, ok := o.(desktop.Mouseable); ok {
			m.MouseUp(&desktop.MouseEvent{})
		}
		c.Unfocus()
		o.(fyne.Tappable).Tapped(&fyne.PointEvent{})
	}
	d.oskUndock.Disable() // as in full screen on macOS
	for _, o := range []fyne.CanvasObject{oskKeyOf(t, d.oskDock, "Alt"), oskKeyOf(t, d.oskDock, "Alt"), oskKeyOf(t, d.oskDock, "Esc"), d.oskDock, oskKeyOf(t, d.oskDock, "PrtSc"), d.oskUndock} {
		c.Focus(d.view)
		click(o)
		if c.Focused() != d.view {
			t.Fatalf("after a click on %T the picture lost the focus: %T", o, c.Focused())
		}
	}
	if d.oskWinShown {
		t.Fatal("the locked Undock must not undock")
	}
	d.view.KeyDown(ev(56, "LeftAlt")) // evdev KEY_LEFTALT
	d.view.KeyDown(ev(15, "Tab"))     // evdev KEY_TAB
	d.view.KeyUp(ev(15, "Tab"))
	d.view.KeyUp(ev(56, "LeftAlt"))
	want := append(keyMsgs(0xff1b), keyMsg(0xffe9, true), keyMsg(0xff09, true), keyMsg(0xff09, false), keyMsg(0xffe9, false))
	if got := waitInput(t, h.srv, len(want)); !reflect.DeepEqual(got, want) {
		t.Fatalf("sent %x, want %x", got, want)
	}
}

// TestComboNamesFollowTheLayout: chips name character keys by the legend of the layout and parse
// characters on it; combinations compare by their keys, in any order.
func TestComboNamesFollowTheLayout(t *testing.T) {
	kb := newOSKKeyboard(typing.LayoutDE)
	if got := kb.comboText([]kvm.Key{kvm.ControlLeft, kvm.KeyY}); got != "Ctrl+Z" {
		t.Fatalf("German Ctrl+Z: %q", got)
	}
	if got := kb.comboText([]kvm.Key{kvm.ControlLeft, kvm.BracketRight}); got != "Ctrl+BracketRight" {
		t.Fatalf("the + key: %q", got)
	}
	if got := kb.comboText([]kvm.Key{kvm.AltRight, kvm.IntlBackslash}); got != "AltGr+<" {
		t.Fatalf("ISO key: %q", got)
	}
	keys, err := kvm.ParseComboWith("Ctrl+z", kb.parseKeyName)
	if err != nil || !reflect.DeepEqual(keys, []kvm.Key{kvm.ControlLeft, kvm.KeyY}) {
		t.Fatalf("parse %v %v", keys, err)
	}
	if !sameCombo([]kvm.Key{kvm.AltLeft, kvm.ControlLeft, kvm.F2}, []kvm.Key{kvm.ControlLeft, kvm.AltLeft, kvm.F2}) {
		t.Fatal("order must not matter")
	}
	if got := normalCombo([]kvm.Key{kvm.F2, kvm.MetaLeft, kvm.AltLeft, kvm.ControlLeft}); !reflect.DeepEqual(got, []kvm.Key{kvm.ControlLeft, kvm.AltLeft, kvm.MetaLeft, kvm.F2}) {
		t.Fatalf("normal %v", got)
	}
}

// TestShortcutsInConfigExport: the bar's combinations travel with Export and Import Config,
// by physical key; an unknown key name makes the file damaged.
func TestShortcutsInConfigExport(t *testing.T) {
	s := NewSettings(newTestApp(t).Preferences())
	s.SetShortcuts([][]kvm.Key{{kvm.ControlLeft, kvm.AltLeft, kvm.F2}})
	snap := s.Snapshot()
	if snap.KVMShortcuts == nil || !reflect.DeepEqual(*snap.KVMShortcuts, []string{"ControlLeft+AltLeft+F2"}) {
		t.Fatalf("export %v", snap.KVMShortcuts)
	}
	bad := []string{"Ctrl+Bogus"}
	snap.KVMShortcuts = &bad
	if validateSettings(snap) == nil {
		t.Fatal("an unknown key must make the file damaged")
	}
	good := []string{"MetaLeft+KeyL", "AltLeft+F4"}
	snap.KVMShortcuts = &good
	if err := validateSettings(snap); err != nil {
		t.Fatal(err)
	}
	s.ApplySnapshot(snap)
	if got := s.Shortcuts(); !reflect.DeepEqual(got, [][]kvm.Key{{kvm.MetaLeft, kvm.KeyL}, {kvm.AltLeft, kvm.F4}}) {
		t.Fatalf("imported %v", got)
	}
}

// TestOSKRightModifiersAndCaps: the right Ctrl key goes out as the right one; Caps Lock does
// nothing while the Add field takes the keys; PrintScreen (untested with AMT) is refused there;
// the end of the session keeps Caps Lock on, as on the remote computer.
func TestOSKRightModifiersAndCaps(t *testing.T) {
	h, _ := oskHarness(t)
	d := h.d
	var right *oskKey
	for _, k := range d.oskDock.board.keys {
		if k.spec.key == kvm.ControlRight {
			right = k
		}
	}
	clickMod(right)
	oskKeyOf(t, d.oskDock, "F5").Tapped(nil)
	want := keyMsgs(0xffe4, 0xffc2)
	if got := waitInput(t, h.srv, len(want)); !reflect.DeepEqual(got, want) {
		t.Fatalf("sent %x, want %x", got, want)
	}

	b := d.shortcuts
	test.Tap(b.addBtn)
	clickMod(oskKeyOf(t, d.oskDock, "Caps"))
	if d.osk.model.sm.hasState(oskCapsLock) {
		t.Fatal("Caps Lock must not change while the Add field takes the keys")
	}
	b.add.entry.SetText("Ctrl+PrtSc")
	b.add.submit()
	if !b.add.open || len(b.favs) != 0 {
		t.Fatal("PrintScreen must be refused")
	}
	b.add.close()

	clickMod(oskKeyOf(t, d.oskDock, "Caps"))
	clickMod(oskKeyOf(t, d.oskDock, "Shift"))
	h.disconnect(t)
	if !d.osk.model.locked(oskCapsLock) || d.osk.model.sm.hasState(oskShift) {
		t.Fatalf("after the session: state %d", d.osk.model.sm.state)
	}
}
