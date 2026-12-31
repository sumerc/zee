//go:build !linux && !darwin

package main

import (
	"runtime"

	"golang.design/x/hotkey/mainthread"
)

func init() {
	runtime.LockOSThread()
}

func start(bool) {
	mainthread.Init(run)
}
