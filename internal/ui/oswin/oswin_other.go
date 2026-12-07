//go:build !windows && !(darwin && cgo)

package oswin

// keepAbove does nothing: X11 window managers keep an always-on-top window above full screen
// ones or not, and Wayland lets no client decide it.
func keepAbove(tool, owner any) {}
