//go:build darwin

package tray

import (
	"github.com/energye/systray"
	"golang.design/x/hotkey/mainthread"
)

var (
	mUpdate *systray.MenuItem
	mStatus *systray.MenuItem
	mRecord *systray.MenuItem
	mCopy   *systray.MenuItem
)

func Init() <-chan struct{} {
	start, _ := systray.RunWithExternalLoop(onReady, onExit)
	done := make(chan struct{})
	mainthread.Call(func() {
		start()
		close(done)
	})
	<-done
	return quitCh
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
	trayMu.Lock()
	defer trayMu.Unlock()
	updateTitle = title
	if mUpdate != nil {
		mUpdate.SetTitle(title)
	}
}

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
	trayMu.Lock()
	mUpdate = systray.AddMenuItem(updateTitle, "Software update")
	mUpdate.Click(checkUpdateCb)
	trayMu.Unlock()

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
	closeOnce.Do(func() { close(quitCh) })
}
