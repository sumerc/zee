//go:build !darwin

package hotkey

import "errors"

func capture(cancel <-chan struct{}, window int) (Combo, error) {
	return Combo{}, errors.New("window shortcut capture requires macOS")
}
