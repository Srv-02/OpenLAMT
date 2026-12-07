//go:build darwin && cgo

package oswin

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework Cocoa
#import <Cocoa/Cocoa.h>

// oswinRevealHeight is the height in points of the menu bar and a standard title bar: what
// macOS slides down over the top of a full screen window when the pointer reaches the edge.
static double oswinRevealHeight(void) {
	double menu = [[NSApp mainMenu] menuBarHeight];
	if (menu <= 0) {
		menu = [[NSStatusBar systemStatusBar] thickness];
	}
	if (@available(macOS 12.0, *)) {
		// A display with a camera notch has a taller menu bar: at least the notch's inset.
		NSScreen *screen = [NSScreen mainScreen];
		if (screen != nil && [screen safeAreaInsets].top > menu) {
			menu = [screen safeAreaInsets].top;
		}
	}
	NSRect content = NSMakeRect(0, 0, 100, 100);
	NSRect frame = [NSWindow frameRectForContentRect:content styleMask:NSWindowStyleMaskTitled];
	return menu + (frame.size.height - content.size.height);
}
*/
import "C"

// revealHeight asks AppKit; unknown parts count as 0.
func revealHeight() float32 {
	return float32(C.oswinRevealHeight())
}
