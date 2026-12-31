package main

import (
	"zee/desktop"
	"zee/tray"
)

func start(gui bool) {
	if !gui {
		run()
		return
	}
	if err := desktop.Run(version, run, finishSession, tray.ResumeSetup); err != nil {
		fatal("Could not start Zee: %v", err)
	}
}
