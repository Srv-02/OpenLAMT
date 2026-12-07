package ui

import (
	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"

	"github.com/Srv-02/openlamt/internal/ui/style"
)

// FollowTheme makes the app draw in the variant of the setting "Appearance" (issue #103): the
// pinned light or dark one, or for System the one the OS reports (issue #51). It sets style's
// variant now and on every settings change, from Settings.ThemeVariant, and the palette of the
// status dots from the setting "Color blind mode". Fyne calls the listener
// before it refreshes the windows (setupTheme, then the listeners in registration order, the
// driver's own refresh registered last), so the refresh already reads the new colors. Call it
// before the windows are created, after SetTheme(style.Theme{}).
func FollowTheme(a fyne.App) {
	setLook(a)
	a.Settings().AddListener(func(fyne.Settings) { setLook(a) })
}

// setLook sets style's variant and status palette from the stored settings.
func setLook(a fyne.App) {
	style.SetColorBlind(NewSettings(a.Preferences()).ColorBlind())
	style.SetVariant(appVariant(a))
}

// appVariant is the variant a draws in: Settings.ThemeVariant of the stored appearance and the
// variant the system reports.
func appVariant(a fyne.App) fyne.ThemeVariant {
	return NewSettings(a.Preferences()).ThemeVariant(a.Settings().ThemeVariant())
}

// applyAppearance makes every open window, overlay and dialog follow a changed "Appearance" or
// "Color blind mode" at once: it sets the variant and the status palette, then sets the current
// theme again, which makes Fyne refresh every window as on a system switch. The variant comes
// first because not every driver calls the FollowTheme listener before its refresh (the test
// driver refreshes first).
// Fyne up to 2.8.3 keeps the fonts it parsed before each theme change, about 3 MB per change
// (fyne-io/fyne#6619, issue #232), so the callers run it only when one of the settings changed.
func applyAppearance(a fyne.App) {
	setLook(a)
	a.Settings().SetTheme(a.Settings().Theme())
}

// overrideTheme is the theme of the container.NewThemeOverride wrappers that pin the design
// theme inside dialogs and the empty state (test apps use Fyne's theme). A variable so that tests
// can put their own theme there.
var overrideTheme fyne.Theme = style.Theme{}

// pinDesignTheme pins overrideTheme on o: in a container.NewThemeOverride, or as it is when the
// app already draws in that theme, as the app does outside tests. Fyne up to 2.8.3 never forgets
// the objects a ThemeOverride has themed (fyne-io/fyne#6709, issue #232): each one keeps the
// override and its whole content, and through the callbacks in it the window, alive after the
// window has closed. A redundant override would keep every closed device window in memory. It
// decides when o is built; the app draws in style.Theme from before its first window to the end.
func pinDesignTheme(o fyne.CanvasObject) fyne.CanvasObject {
	if _, design := overrideTheme.(style.Theme); design {
		if a := fyne.CurrentApp(); a != nil {
			if _, same := a.Settings().Theme().(style.Theme); same {
				return o
			}
		}
	}
	return container.NewThemeOverride(o, overrideTheme)
}
