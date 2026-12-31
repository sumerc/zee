//go:build !darwin

package tray

func initTray()                  {}
func updateRecordItem(bool)      {}
func updateCopyLastTitle(string) {}
func updateStatusItem(string)    {}

func setUpdateTitle(string) {}

func waitForSetup() bool { return false }
