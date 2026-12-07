//go:build darwin && cgo

package oswin

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework Cocoa
#import <Cocoa/Cocoa.h>

// oswinJoinFullScreen lets the window appear in the full screen space of another window and in
// every space (Fyne's full screen is a space of its own on macOS).
static void oswinJoinFullScreen(uintptr_t w) {
	NSWindow *win = (NSWindow *)w;
	if (win == nil) {
		return;
	}
	[win setCollectionBehavior:[win collectionBehavior] |
		NSWindowCollectionBehaviorFullScreenAuxiliary | NSWindowCollectionBehaviorCanJoinAllSpaces];
}
*/
import "C"

import "fyne.io/fyne/v2/driver"

// keepAbove lets the tool window join the full screen space of the device window; its level
// (RequestAlwaysOnTop: NSFloatingWindowLevel) keeps it above there.
func keepAbove(tool, _ any) {
	t, ok := tool.(driver.MacWindowContext)
	if !ok || t.NSWindow == 0 {
		return
	}
	C.oswinJoinFullScreen(C.uintptr_t(t.NSWindow))
}
