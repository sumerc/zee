//go:build !darwin

package tray

func Init() <-chan struct{}      { return make(chan struct{}) }
func updateRecordItem(bool)      {}
func updateTooltip(string)       {}
func updateCopyLastTitle(string) {}
func updateStatusItem(string)    {}

func SetUpdateTitle(string) {}

func WaitForSetup() bool { return false }
