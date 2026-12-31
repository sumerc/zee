//go:build !darwin

package desktop

import (
	"errors"
	"zee/settings"
	"zee/setup"
)

func runDesktop(string, func(), func(), func()) error { return errors.New("desktop unavailable") }
func onShutdown(func())                               {}
func showSetup(bool, bool, <-chan struct{}, func(setup.Action) (setup.Progress, error)) bool {
	return false
}
func showSettings(Settings)                        {}
func showUpdate(func(string) settings.UpdateState) {}

var openFile = func(string) error { return errors.New("desktop unavailable") }
var reveal = openFile
