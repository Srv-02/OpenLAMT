//go:build !(darwin && cgo)

package oswin

// revealHeight is 0: only macOS slides anything over a full screen window.
func revealHeight() float32 { return 0 }
