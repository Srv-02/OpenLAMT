//go:build windows

package oswin

import (
	"fyne.io/fyne/v2/driver"
	"golang.org/x/sys/windows"
)

// gwlpHWNDParent is GWLP_HWNDPARENT: for a top-level window, its owner.
const gwlpHWNDParent = -8

var setWindowLongPtr = windows.NewLazySystemDLL("user32.dll").NewProc("SetWindowLongPtrW")

// keepAbove makes the tool window an owned window of owner: Windows keeps owned windows above
// their owner, also above a full screen owner that GLFW made topmost (win32_window.c). Without
// SetWindowLongPtrW (32-bit Windows) nothing happens.
func keepAbove(tool, owner any) {
	t, ok := tool.(driver.WindowsWindowContext)
	o, ok2 := owner.(driver.WindowsWindowContext)
	if !ok || !ok2 || t.HWND == 0 || o.HWND == 0 || setWindowLongPtr.Find() != nil {
		return
	}
	index := gwlpHWNDParent
	_, _, _ = setWindowLongPtr.Call(t.HWND, uintptr(index), o.HWND)
}
