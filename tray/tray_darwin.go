package tray

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework AppKit
#import <AppKit/AppKit.h>

static int menuBarHeight(void) {
	return (int)NSStatusBar.systemStatusBar.thickness;
}
*/
import "C"

import "github.com/wailsapp/wails/v3/pkg/application"

// All native menu state lives on the AppKit thread. The same status item
// survives the transition from interrupted Setup to dictation.
var (
	item                             *application.SystemTray
	mUpdate, mStatus, mRecord, mCopy *application.MenuItem
	resumeItem                       *application.MenuItem
	updateTitle                      = "Check for Updates…"
)

func onMain(f func()) {
	if application.Get() != nil {
		application.InvokeSync(f)
	}
}

func setMenu(menu *application.Menu) {
	if item == nil {
		item = application.Get().SystemTray.New().SetTemplateIcon(menuIcon(int(C.menuBarHeight())))
	}
	item.SetMenu(menu)
}

func waitForSetup() bool {
	onMain(func() {
		if resumeItem == nil {
			menu := application.Get().NewMenu()
			menu.Add("Zee · Setup incomplete").SetEnabled(false)
			resumeItem = menu.Add("Resume Setup…").OnClick(func(*application.Context) { ResumeSetup() })
			menu.AddSeparator()
			menu.Add("Quit Zee").OnClick(func(*application.Context) { Quit() })
			setMenu(menu)
		}
		resumeItem.SetEnabled(true)
	})
	select {
	case <-quitCh:
		return false
	case <-resume:
		onMain(func() { resumeItem.SetEnabled(false) })
		return true
	}
}

func initTray() {
	onMain(func() {
		menu := application.Get().NewMenu()
		mStatus = menu.Add(statusText()).SetEnabled(false)
		menu.AddSeparator()
		if recordFn != nil {
			mRecord = menu.Add(recordTitle(false)).SetTooltip("Start or stop recording").OnClick(func(*application.Context) {
				trayMu.Lock()
				rec := recording
				trayMu.Unlock()
				if rec {
					stopFn()
				} else {
					recordFn()
				}
			})
			mCopy = menu.Add("Copy Last Recorded Text").SetTooltip("Copy last transcription to clipboard").SetEnabled(false).OnClick(func(*application.Context) { copyLastFn() })
			menu.Add("Save Last Recording").SetTooltip("Save last audio + metadata to disk").OnClick(func(*application.Context) { saveAudioCb() })
			menu.AddSeparator()
			menu.Add("Settings…").SetTooltip("Microphone, hotkey, models, post-processing and API keys").OnClick(func(*application.Context) { settingsCb() })
			menu.AddSeparator()
		} else {
			mStatus.SetLabel("Zee · Update Preview")
		}
		mUpdate = menu.Add(updateTitle).SetTooltip("Software update").OnClick(func(*application.Context) { checkUpdateCb() })
		menu.AddSeparator()
		menu.Add("Quit").SetTooltip("Quit Zee").OnClick(func(*application.Context) { Quit() })
		setMenu(menu)
	})
	if recordFn != nil {
		applyLanguage()
	}
}

func updateRecordItem(rec bool) {
	onMain(func() {
		if mRecord != nil {
			mRecord.SetLabel(recordTitle(rec))
		}
	})
}

func setUpdateTitle(title string) {
	onMain(func() {
		updateTitle = title
		if mUpdate != nil {
			mUpdate.SetLabel(title)
		}
	})
}

func updateCopyLastTitle(title string) {
	onMain(func() {
		if mCopy != nil {
			mCopy.SetLabel(title).SetEnabled(true)
		}
	})
}

func updateStatusItem(text string) {
	onMain(func() {
		if mStatus != nil {
			mStatus.SetLabel(text)
		}
	})
}
