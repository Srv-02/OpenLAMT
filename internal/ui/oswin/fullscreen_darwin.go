//go:build darwin && cgo

package oswin

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework Cocoa
#import <Cocoa/Cocoa.h>

// oswinFullScreenState sets *full to whether the window is in full screen and returns how far, in
// points, its title bar reaches down over its content view. The title bar is the outermost view
// around the close button that neither holds the content view nor is as tall as half of it (a
// view spanning the screen): in a normal window, or in full screen while macOS keeps it shown
// above the content, it ends where the content starts (0); in full screen macOS hides it above
// the screen (0) and slides it over the content while the pointer is at the top edge. Both
// rectangles are compared in screen coordinates, because in full screen the title bar lives in a
// window of its own.
static double oswinFullScreenState(uintptr_t w, int *full) {
	NSWindow *win = (NSWindow *)w;
	*full = 0;
	if (win == nil) {
		return 0;
	}
	*full = ([win styleMask] & NSWindowStyleMaskFullScreen) != 0;
	NSView *content = [win contentView];
	NSView *bar = [win standardWindowButton:NSWindowCloseButton];
	if (content == nil || bar == nil) {
		return 0;
	}
	CGFloat limit = NSHeight([content bounds]) / 2;
	for (NSView *up = [bar superview]; up != nil && [up superview] != nil &&
	     ![content isDescendantOf:up] && NSHeight([up bounds]) < limit; up = [up superview]) {
		bar = up;
	}
	NSWindow *barWin = [bar window];
	if (barWin == nil || ![barWin isVisible] || [barWin alphaValue] <= 0 ||
	    [bar isHiddenOrHasHiddenAncestor] || [content isDescendantOf:bar]) {
		return 0;
	}
	NSRect c = [win convertRectToScreen:[content convertRect:[content bounds] toView:nil]];
	NSRect b = [barWin convertRectToScreen:[bar convertRect:[bar bounds] toView:nil]];
	if (NSHeight(b) <= 0 || NSMaxX(b) <= NSMinX(c) || NSMinX(b) >= NSMaxX(c)) {
		return 0;
	}
	// Below the menu bar, which slides down with it, the title bar can reach further than its
	// height; less than half a point is rounding where it ends at the content.
	double overlap = MIN(NSMaxY(c) - NSMinY(b), NSHeight(c));
	return overlap < 0.5 ? 0 : overlap;
}
*/
import "C"

import "fyne.io/fyne/v2/driver"

// FullScreenPolled is true where FullScreenState answers: the app has to poll it, because macOS
// enters and leaves full screen without the app (green button, Ctrl+Cmd+F) and Fyne reports
// neither that nor the title bar.
const FullScreenPolled = true

func fullScreenState(ctx any) (bool, float32) {
	c, ok := ctx.(driver.MacWindowContext)
	if !ok || c.NSWindow == 0 {
		return false, 0
	}
	var full C.int
	pt := C.oswinFullScreenState(C.uintptr_t(c.NSWindow), &full)
	return full != 0, float32(pt)
}
