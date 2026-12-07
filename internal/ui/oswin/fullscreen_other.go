//go:build !(darwin && cgo)

package oswin

// FullScreenPolled is false: only macOS slides a title bar over a full screen window and enters
// full screen without the app.
const FullScreenPolled = false

func fullScreenState(any) (bool, float32) { return false, 0 }
