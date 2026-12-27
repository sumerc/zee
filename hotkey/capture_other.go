//go:build !darwin

package hotkey

import "errors"

func CaptureLocal(cancel <-chan struct{}) (Combo, error) {
	return Combo{}, errors.New("window shortcut capture requires macOS")
}

// captureChord is unsupported on platforms without a global key monitor.
func captureChord(cancel <-chan struct{}) (Combo, error) {
	return Combo{}, errors.New("hotkey capture not supported on this platform")
}
