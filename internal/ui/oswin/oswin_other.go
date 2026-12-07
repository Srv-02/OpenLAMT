//go:build !windows

package oswin

// keepAbove does nothing: X11 window managers keep an always-on-top window above full screen
// ones or not, Wayland lets no client decide it, and macOS has no undocked keyboard in full
// screen.
func keepAbove(tool, owner any) {}
