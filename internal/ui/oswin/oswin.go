// Package oswin makes the few system calls for windows that Fyne has no means for, through
// driver.NativeWindow: on Windows it keeps a tool window (the on-screen keyboard, issue #245)
// above a device window in full screen, on macOS it measures what the system slides down over a
// full screen window. Everything here is best effort: where a call is not available or fails,
// nothing happens.
package oswin

import (
	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/driver"
)

// KeepAbove asks the system to keep tool above owner, also while owner is in full screen: on
// Windows tool becomes an owned window of owner (owned windows always stay above their owner).
// Elsewhere it does nothing; macOS has no undocked keyboard in full screen. Call it on the Fyne
// thread once both windows are shown.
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

// FullScreenRevealHeight is the height, in Fyne units of w, of what macOS slides down over the
// top of a full screen window when the pointer reaches the top edge: the menu bar and the window's
// title bar. It is 0 elsewhere. Call it on the Fyne thread.
func FullScreenRevealHeight(w fyne.Window) float32 {
	pt := revealHeight()
	if pt <= 0 {
		return 0
	}
	if s := w.Canvas().Scale(); s > 0 {
		return pt / s
	}
	return pt
}
