package ui

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/theme"
	models "github.com/device-management-toolkit/go-wsman-messages/v2/pkg/wsman/cim/models"

	"github.com/Srv-02/openlamt/internal/amt"
	"github.com/Srv-02/openlamt/internal/kvm"
	"github.com/Srv-02/openlamt/internal/kvm/kvmtest"
)

// TestOSKShots renders the on-screen keyboard and the shortcut bar (issue #245) in both theme
// variants into $OPENLAMT_SHOTS/<dark|light>/ for review against VariantA.dc.html and
// VariantB.dc.html: docked with German, latched and locked modifiers, the Add panel, editing,
// the Keyboard menu and the keyboard's own window with French. Skipped without the variable.
// Only made-up data.
func TestOSKShots(t *testing.T) {
	root := os.Getenv("OPENLAMT_SHOTS")
	if root == "" {
		t.Skip("OPENLAMT_SHOTS not set")
	}
	for _, v := range []struct {
		name    string
		variant fyne.ThemeVariant
	}{{"dark", theme.VariantDark}, {"light", theme.VariantLight}} {
		t.Run(v.name, func(t *testing.T) {
			dir := filepath.Join(root, v.name)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			restoreDarkVariant(t)
			on := amt.Status{PowerState: models.PowerStateOn, AMTVersion: "16.1.25", ControlMode: amt.ControlModeAdmin}
			k := newKVMDevice(t, &sessionFake{St: on}, kvmtest.Options{Updates: [][]byte{redUpdate(1024, 768)}})
			a := fyne.CurrentApp()
			NewSettings(a.Preferences()).SetAppearance(AppearanceSystem)
			reportVariant(t, a, v.variant)
			applyAppearance(variantApp{a, v.variant})
			d := k.d
			clock := oskClock(d.osk)
			d.win.SetPadded(false)
			scaleWindow(d.win)
			d.win.Resize(fyne.NewSize(1200, 900))
			k.connect(t, true)
			d.setLayout("de")
			d.settings.SetShortcuts([][]kvm.Key{{kvm.ControlLeft, kvm.ShiftLeft, kvm.Escape}, {kvm.AltLeft, kvm.F4}, {kvm.ControlLeft, kvm.AltLeft, kvm.F2}})
			d.setShortcutBarShown(true)
			d.setOSKShown(true)
			windowShot(t, dir, "osk-docked-de", d.win)

			ctrl, alt := oskKeyOf(t, d.oskDock, "Ctrl"), oskKeyOf(t, d.oskDock, "Alt")
			clickMod(ctrl)
			clickMod(alt)
			clock.quick = true
			clickMod(alt) // double click: locked
			clock.quick = false
			windowShot(t, dir, "osk-ctrl-latched-alt-locked", d.win)
			oskKeyOf(t, d.oskDock, "F3").Tapped(nil)
			clickMod(alt) // release the lock
			windowShot(t, dir, "osk-suggestion", d.win)

			clickMod(oskKeyOf(t, d.oskDock, "Shift"))
			windowShot(t, dir, "osk-shift", d.win)
			clickMod(oskKeyOf(t, d.oskDock, "AltGr"))
			windowShot(t, dir, "osk-shift-altgr", d.win)
			clickMod(oskKeyOf(t, d.oskDock, "Shift"))
			windowShot(t, dir, "osk-altgr", d.win)
			clickMod(oskKeyOf(t, d.oskDock, "AltGr"))
			clickMod(oskKeyOf(t, d.oskDock, "Caps"))
			windowShot(t, dir, "osk-caps", d.win)
			clickMod(oskKeyOf(t, d.oskDock, "Caps"))

			d.shortcuts.toggleAdd()
			d.shortcuts.add.entry.SetText("Alt+Ctrl+F2")
			windowShot(t, dir, "osk-add-panel", d.win)
			d.shortcuts.add.close()
			d.shortcuts.toggleEdit()
			windowShot(t, dir, "osk-bar-edit", d.win)
			d.shortcuts.toggleEdit()

			d.showKeyboardMenu()
			windowShot(t, dir, "osk-keyboard-menu", d.win)
			d.keyboardPopup.Dismiss()

			d.setFullScreen(true)
			d.win.Resize(fyne.NewSize(1200, 900))
			windowShot(t, dir, "osk-fullscreen", d.win)
			d.setFullScreen(false)

			d.setLayout("fr")
			d.setOSKFloating(true)
			if d.oskWin == nil {
				t.Fatal("no keyboard window")
			}
			scaleWindow(d.oskWin)
			d.oskWin.Resize(d.oskWin.Content().MinSize())
			clickMod(oskKeyOf(t, d.oskFloat, "AltGr"))
			windowShot(t, dir, "osk-window-fr-altgr", d.oskWin)
			windowShot(t, dir, "osk-window-device", d.win)
			d.setOSKFloating(false)
			d.setLayout("us")
			windowShot(t, dir, "osk-docked-us", d.win)
			d.win.Resize(fyne.NewSize(760, 700))
			windowShot(t, dir, "osk-docked-narrow", d.win)
			d.setOSKShown(false)
			d.setShortcutBarShown(false)
			k.disconnect(t)
		})
	}
}

// oskKeyOf returns the first key of p labelled label (modifiers and function keys).
func oskKeyOf(t *testing.T, p *oskPanel, label string) *oskKey {
	t.Helper()
	for _, k := range p.board.keys {
		if k.spec.label == label {
			return k
		}
	}
	t.Fatalf("no key %q", label)
	return nil
}

// testClock advances a second per reading, or a tenth of one with quick (a double click).
type testClock struct {
	t     time.Time
	quick bool
}

func oskClock(kb *oskKeyboard) *testClock {
	c := &testClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	kb.now = func() time.Time {
		if c.quick {
			c.t = c.t.Add(100 * time.Millisecond)
		} else {
			c.t = c.t.Add(time.Second)
		}
		return c.t
	}
	return c
}

// clickMod clicks a modifier key: press and release.
func clickMod(k *oskKey) {
	k.MouseDown(nil)
	k.MouseUp(nil)
}
