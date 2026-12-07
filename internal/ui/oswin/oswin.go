// Package oswin makes the few system calls for windows that Fyne has no means for, through
// driver.NativeWindow: on Windows it keeps a tool window (the on-screen keyboard, issue #245)
// above a device window in full screen, on macOS it reads the system's full screen of a window
// and the title bar the system slides over it (FullScreenState). Everything here is best effort:
// where a call is not available or fails, nothing happens.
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

// PollsFullScreen reports whether the app has to poll FullScreenState for w: on macOS for a
// window of the system (not a test window), because macOS enters and leaves full screen without
// the app (green button, Ctrl+Cmd+F) and Fyne reports neither that nor the title bar.
func PollsFullScreen(w fyne.Window) bool {
	_, ok := w.(driver.NativeWindow)
	return ok && fullScreenPolled
}

// FullScreenState reports whether w is in the system's full screen and how far, in Fyne units
// of w, the window's title bar reaches down over its content. In full screen macOS hides the
// title bar and slides it down over the top of the content while the pointer is at the top edge;
// a title bar that stays shown above the content, as in a normal window, gives 0. Only macOS
// answers (PollsFullScreen); elsewhere it is false and 0. Call it on the Fyne thread.
func FullScreenState(w fyne.Window) (full bool, overlap float32) {
	nw, ok := w.(driver.NativeWindow)
	if !ok {
		return false, 0
	}
	var c any
	nw.RunNative(func(ctx any) { c = ctx })
	full, pt := fullScreenState(c)
	if pt <= 0 {
		return full, 0
	}
	if s := w.Canvas().Scale(); s > 0 {
		return full, pt / s
	}
	return full, pt
}
