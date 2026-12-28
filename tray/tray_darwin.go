//go:build darwin

package tray

// void zeeWatchReopen(int enabled);
import "C"

import (
	"sync"

	"github.com/energye/systray"
	"golang.design/x/hotkey/mainthread"
)

var (
	mUpdate *systray.MenuItem
	mStatus *systray.MenuItem
	mRecord *systray.MenuItem
	mCopy   *systray.MenuItem
)

// The setup helper can exit before the engine starts. Keep a single status
// item across repeated closes and replace its menu once dictation is ready.
var resumeItem *systray.MenuItem
var resume = make(chan struct{})

//export zeeResumeSetup
func zeeResumeSetup() {
	select {
	case resume <- struct{}{}:
	default:
	}
}

func WaitForSetup() bool {
	if resumeItem == nil {
		startTray(func() {
			systray.SetTemplateIcon(icon, icon)
			systray.AddMenuItem("Zee · Setup incomplete", "").Disable()
			resumeItem = systray.AddMenuItem("Resume Setup…", "")
			resumeItem.Click(zeeResumeSetup)
			systray.AddSeparator()
			systray.AddMenuItem("Quit Zee", "").Click(Quit)
			systray.CreateMenu()
		})
	} else {
		resumeItem.Enable()
	}
	mainthread.Call(func() { C.zeeWatchReopen(1) })
	defer mainthread.Call(func() { C.zeeWatchReopen(0) })
	select {
	case <-quitCh:
		return false
	case <-resume:
		resumeItem.Disable()
		return true
	}
}

func Init() <-chan struct{} {
	if resumeItem != nil {
		systray.ResetMenu()
		onReady()
	} else {
		startTray(onReady)
	}
	return quitCh
}

func startTray(ready func()) {
	built := make(chan struct{})
	start, _ := systray.RunWithExternalLoop(func() { ready(); close(built) }, onExit)
	done := make(chan struct{})
	mainthread.Call(func() {
		start()
		close(done)
	})
	<-done
	<-built
}

func updateRecordItem(rec bool) {
	if mRecord != nil {
		mRecord.SetTitle(recordTitle(rec))
	}
}

func updateTooltip(msg string) {
	systray.SetTooltip(msg)
}

func SetUpdateTitle(title string) {
	// AppKit waits for the main thread. Its Record callback needs trayMu,
	// so serialize title updates independently of recording state.
	updateMu.Lock()
	defer updateMu.Unlock()
	updateTitle = title
	if mUpdate != nil {
		mUpdate.SetTitle(title)
	}
}

var updateMu sync.Mutex
var updateTitle = "Check for Updates…"

func onReady() {
	systray.SetTemplateIcon(icon, icon)
	systray.SetTooltip("zee – push to talk")

	mStatus = systray.AddMenuItem(statusText(), "")
	mStatus.Disable()

	systray.AddSeparator()

	if recordFn != nil {
		addDictationItems()
	} else {
		mStatus.SetTitle("Zee · Update Preview")
	}
	updateMu.Lock()
	mUpdate = systray.AddMenuItem(updateTitle, "Software update")
	mUpdate.Click(checkUpdateCb)
	updateMu.Unlock()

	systray.AddSeparator()
	mQuit := systray.AddMenuItem("Quit", "Quit zee")
	mQuit.Click(func() { Quit() })
	systray.CreateMenu()

	if recordFn != nil {
		applyLanguage()
	}
}

func addDictationItems() {
	mRecord = systray.AddMenuItem(recordTitle(false), "Start or stop recording")
	mRecord.Click(func() {
		trayMu.Lock()
		rec := recording
		trayMu.Unlock()
		if rec {
			if stopFn != nil {
				stopFn()
			}
		} else {
			if recordFn != nil {
				recordFn()
			}
		}
	})

	mCopy = systray.AddMenuItem("Copy Last Recorded Text", "Copy last transcription to clipboard")
	mCopy.Disable()
	mCopy.Click(func() {
		if copyLastFn != nil {
			copyLastFn()
		}
	})

	mSave := systray.AddMenuItem("Save Last Recording", "Save last audio + metadata to disk")
	mSave.Click(func() {
		if saveAudioCb != nil {
			go saveAudioCb()
		}
	})

	systray.AddSeparator()

	mSettings := systray.AddMenuItem("Settings…", "Microphone, hotkey, models, post-processing and API keys")
	mSettings.Click(func() {
		if settingsCb != nil {
			go settingsCb()
		}
	})

	systray.AddSeparator()

}

func updateCopyLastTitle(title string) {
	if mCopy != nil {
		mCopy.SetTitle(title)
		mCopy.Enable()
	}
}

func updateStatusItem(text string) {
	if mStatus != nil {
		mStatus.SetTitle(text)
	}
}

func onExit() {
	if terminateFn != nil {
		terminateFn()
	}
	Quit()
}
