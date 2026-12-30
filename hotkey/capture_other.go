//go:build !darwin

package hotkey

import "errors"

func CaptureLocal(cancel <-chan struct{}) (Combo, error) {
	return Combo{}, errors.New("window shortcut capture requires macOS")
}
