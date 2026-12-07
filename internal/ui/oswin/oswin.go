// Package oswin keeps a tool window (the on-screen keyboard, issue #245) above another window
// where Fyne has no means for it: above a device window in full screen. Fyne's
// RequestAlwaysOnTop covers the normal case; full screen needs the system's own calls, which
// this package makes through driver.NativeWindow. Everything here is best effort: where a call
// is not available or fails, nothing happens and the tool window stays a normal window.
package oswin

import (
	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/driver"
)

// KeepAbove asks the system to keep tool above owner, also while owner is in full screen: on
// Windows tool becomes an owned window of owner (owned windows always stay above their owner),
// on macOS tool may join the full screen space of owner. Elsewhere it does nothing. Call it on
// the Fyne thread once both windows are shown.
func KeepAbove(tool, owner fyne.Window) {
	t, ok := tool.(driver.NativeWindow)
	o, ok2 := owner.(driver.NativeWindow)
	if !ok || !ok2 {
		return
	}
	var tc, oc any
	t.RunNative(func(c any) { tc = c })
	o.RunNative(func(c any) { oc = c })
	keepAbove(tc, oc)
}
