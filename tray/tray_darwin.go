//go:build darwin

package tray

import (
	"cmp"
	"maps"
	"slices"
	"sync"

	"github.com/energye/systray"
	"golang.design/x/hotkey/mainthread"

	"zee/transcriber"
)

var (
	mStatus        *systray.MenuItem
	mRecord        *systray.MenuItem
	mCopy          *systray.MenuItem
	mDevices       *systray.MenuItem
	mDefaultDevice *systray.MenuItem
	deviceItems    []*systray.MenuItem // guarded by trayMu
	deviceReady    chan struct{}
	// deviceMenuMu serializes RefreshDevices (the device watcher and Reload
	// Config both call it), so two renders can't append the same new items.
	// Never taken on the main thread.
	deviceMenuMu sync.Mutex

	mSettings     *systray.MenuItem
	mAutoPaste    *systray.MenuItem
	mLogin        *systray.MenuItem
	mHotkey       *systray.MenuItem
	mEditHints    *systray.MenuItem
	mEditSettings *systray.MenuItem
	mEditCreds    *systray.MenuItem
	mBackend      *systray.MenuItem
	mLanguage     *systray.MenuItem
	langEntries   []struct {
		item *systray.MenuItem
		code string
	}
	mCheckUpdate *systray.MenuItem

	// mPost is Settings → Post-Transcribe: Model, a divider, then Profiles,
	// which holds the profile items.
	mPost         *systray.MenuItem
	mPostProfiles *systray.MenuItem
	// postItems follow postEntries(): [0] is None. Items are only ever added
	// (and hidden when unused), so a profile added via Reload Config appears
	// without rebuilding the menu. Guarded by trayMu.
	postItems []*systray.MenuItem
	// postDividers[i] is the separator above postItems[i], made with it when
	// that entry had Divider; shown only while it still has. Guarded by trayMu.
	postDividers map[int]*systray.MenuItem
	// postMenuMu serializes refreshPostMenu so two renders can't append the
	// same new items. Never taken on the main thread: systray waits for the
	// main thread on every change, so a click handler blocking on it while a
	// render holds it would freeze the app.
	postMenuMu sync.Mutex

	// mPostModel is Post-Transcribe → Model, laid out like the transcription
	// Model menu: one submenu per group, Local first and divided from the
	// rest. Groups and items are only ever added (and hidden when unused), as
	// with postItems. Guarded by trayMu; refreshPostModelMenu is serialized by
	// postMenuMu.
	mPostModel      *systray.MenuItem
	postGroups      []*postModelGroup
	postGroupDivide bool // the divider after Local is in place

	modelItems []*systray.MenuItem
	// modelGroups records each group submenu and its [start,end) slice of
	// models, so a model-state change can re-derive the group's enabled state
	// and "(no API key)" suffix (a key added via Reload Config re-enables its
	// provider without rebuilding the menu).
	modelGroups []modelGroup
)

type modelGroup struct {
	item       *systray.MenuItem
	label      string
	start, end int
}

func Init() <-chan struct{} {
	deviceReady = make(chan struct{})
	start, _ := systray.RunWithExternalLoop(onReady, onExit)
	done := make(chan struct{})
	mainthread.Call(func() {
		start()
		close(done)
	})
	<-done
	return quitCh
}

// addSubmenuSeparator draws a divider inside a submenu. systray can only put a
// real separator in the top-level menu, so submenus fake one with a disabled
// item.
func addSubmenuSeparator(parent *systray.MenuItem) {
	item := parent.AddSubMenuItem("─────────", "")
	item.Disable()
}

func updateRecordItem(rec bool) {
	if mRecord != nil {
		mRecord.SetTitle(recordTitle(rec))
	}
}

func updateAutoPasteItem(on bool) {
	if mAutoPaste == nil {
		return
	}
	if on {
		mAutoPaste.Check()
	} else {
		mAutoPaste.Uncheck()
	}
}

func updateLoginItem(on bool) {
	if mLogin == nil {
		return
	}
	if on {
		mLogin.Check()
	} else {
		mLogin.Uncheck()
	}
}

// updateHotkeyDisplay re-renders the two items that show the combo: the
// disabled "Hotkey: …" label and the Start/Stop Recording hint.
func updateHotkeyDisplay() {
	trayMu.Lock()
	label, rec := hotkeyLabel, recording
	trayMu.Unlock()
	if mHotkey != nil {
		mHotkey.SetTitle("Hotkey: " + label)
	}
	if mRecord != nil {
		mRecord.SetTitle(recordTitle(rec))
	}
}

func disableDevices() {
	if mDevices != nil {
		mDevices.Disable()
	}
}

func enableDevices() {
	if mDevices != nil {
		mDevices.Enable()
	}
}

func updateTooltip(msg string) {
	systray.SetTooltip(msg)
}

func addDeviceItem(parent *systray.MenuItem, idx int, name string, checked bool) *systray.MenuItem {
	label := deviceDisplayName(name)
	item := parent.AddSubMenuItemCheckbox(label, label, checked)
	item.Click(func() {
		trayMu.Lock()
		currentName := ""
		if idx < len(deviceNames) {
			currentName = deviceNames[idx]
		}
		cb := deviceCb
		trayMu.Unlock()
		if cb != nil && currentName != "" {
			cb(currentName)
		}
		checkDevice(idx)
	})
	return item
}

// checkDevice moves the checkmark to deviceItems[idx], or to System Default
// when idx is -1.
func checkDevice(idx int) {
	trayMu.Lock()
	items := deviceItems
	trayMu.Unlock()
	if idx < 0 {
		mDefaultDevice.Check()
	} else {
		mDefaultDevice.Uncheck()
	}
	for i, it := range items {
		if i == idx {
			it.Check()
		} else {
			it.Uncheck()
		}
	}
}

// RefreshDevices re-renders the device submenu. It runs off the main thread,
// and every systray call waits for the main thread to apply it — where menu
// click handlers take trayMu — so state is swapped under trayMu and the menu is
// drawn after releasing it. Holding trayMu across the draw was a lock cycle
// that froze the app.
func RefreshDevices(names []string, selected string) {
	if deviceReady == nil {
		return
	}
	<-deviceReady

	deviceMenuMu.Lock()
	defer deviceMenuMu.Unlock()

	trayMu.Lock()
	deviceNames = names
	deviceSel = selected
	items := deviceItems
	trayMu.Unlock()

	if mDefaultDevice != nil {
		if selected == "" {
			mDefaultDevice.Check()
		} else {
			mDefaultDevice.Uncheck()
		}
	}

	for i, item := range items {
		if i < len(names) {
			label := deviceDisplayName(names[i])
			item.SetTitle(label)
			item.SetTooltip(names[i])
			item.Show()
			if names[i] == selected {
				item.Check()
			} else {
				item.Uncheck()
			}
		} else {
			item.Hide()
			item.Uncheck()
		}
	}

	var added []*systray.MenuItem
	for i := len(items); i < len(names); i++ {
		added = append(added, addDeviceItem(mDevices, i, names[i], names[i] == selected))
	}
	if len(added) > 0 {
		trayMu.Lock()
		deviceItems = append(deviceItems, added...)
		trayMu.Unlock()
	}
}

func onReady() {
	systray.SetTemplateIcon(icon, icon)
	systray.SetTooltip("zee – push to talk")

	mStatus = systray.AddMenuItem(statusText(), "")
	mStatus.Disable()

	systray.AddSeparator()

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
	mSettings = systray.AddMenuItem("Settings", "Settings")

	mAutoPaste = mSettings.AddSubMenuItemCheckbox("Auto-paste", "Auto-paste transcribed text", autoPasteOn)
	mAutoPaste.Click(func() {
		if mAutoPaste.Checked() {
			mAutoPaste.Uncheck()
		} else {
			mAutoPaste.Check()
		}
		if autoPasteCb != nil {
			autoPasteCb(mAutoPaste.Checked())
		}
	})

	// Greyed out, same title: a suffix like "(installed app only)" would widen
	// the whole submenu to fit it. The tooltip carries the why.
	loginTip := "Launch zee when you log in"
	if !loginAvailable {
		loginTip = "Auto-start applies to Zee.app in /Applications, not to a dev build"
	}
	mLogin = mSettings.AddSubMenuItemCheckbox("Start on Login", loginTip, loginOn)
	if !loginAvailable {
		mLogin.Disable()
	}
	mLogin.Click(func() {
		want := !mLogin.Checked()
		if loginCb != nil {
			if err := loginCb(want); err != nil {
				return
			}
		}
		if want {
			mLogin.Check()
		} else {
			mLogin.Uncheck()
		}
	})

	// Closes off the toggles, leaving the file editors below it.
	addSubmenuSeparator(mSettings)

	mEditHints = mSettings.AddSubMenuItem("Edit Hints…", "Edit vocabulary hints file")
	mEditHints.Click(func() {
		if editHintsCb != nil {
			go editHintsCb()
		}
	})
	trayMu.Lock()
	he := hintsEnabled
	trayMu.Unlock()
	if !he {
		mEditHints.Disable()
	}

	mEditSettings = mSettings.AddSubMenuItem("Edit Settings…", "Open config.json (apply with Reload Config)")
	mEditSettings.Click(func() {
		if editSettingsCb != nil {
			go editSettingsCb()
		}
	})

	mEditCreds = mSettings.AddSubMenuItem("Edit Credentials…", "Open credentials.json to change provider API keys")
	mEditCreds.Click(func() {
		if editCredsCb != nil {
			go editCredsCb()
		}
	})

	// Reload Config acts on the three files above rather than being a fourth
	// editor, so it sits on its own side of a separator.
	addSubmenuSeparator(mSettings)

	mReload := mSettings.AddSubMenuItem("Reload Config", "Re-read config.json + credentials.json and apply the changes")
	mReload.Click(func() {
		if reloadCfgCb != nil {
			go reloadCfgCb()
		}
	})

	addSubmenuSeparator(mSettings)

	trayMu.Lock()
	hl := hotkeyLabel
	trayMu.Unlock()
	if hl != "" {
		mHotkey = mSettings.AddSubMenuItem("Hotkey: "+hl, "Change via Settings → Edit Settings…")
		mHotkey.Disable()
	}

	mDevices = mSettings.AddSubMenuItem("Microphone", "Select input device")

	// onReady runs off the main thread too: the menu is built from snapshots,
	// never with trayMu held across a systray call.
	trayMu.Lock()
	devSel, devNames := deviceSel, deviceNames
	trayMu.Unlock()
	mDefaultDevice = mDevices.AddSubMenuItemCheckbox("System Default", "Use system default device", devSel == "")
	mDefaultDevice.Click(func() {
		trayMu.Lock()
		cb := deviceCb
		trayMu.Unlock()
		if cb != nil {
			cb("")
		}
		checkDevice(-1)
	})
	devItems := make([]*systray.MenuItem, 0, len(devNames))
	for i, name := range devNames {
		devItems = append(devItems, addDeviceItem(mDevices, i, name, name == devSel))
	}
	trayMu.Lock()
	deviceItems = devItems
	trayMu.Unlock()

	// Divide the input device from the transcription pair (Model + Language).
	addSubmenuSeparator(mSettings)

	trayMu.Lock()
	snap := slices.Clone(models)
	trayMu.Unlock()
	if len(snap) > 0 {
		mBackend = mSettings.AddSubMenuItem("Model", "Select transcription model")
		items := make([]*systray.MenuItem, len(snap))
		var groups []modelGroup
		// Models are grouped by Group (contiguous); one submenu per group. Both
		// local engines share the "Local" group, each cloud provider is its own.
		for i := 0; i < len(snap); {
			group := snap[i].Group
			j, anyUsable := i, false
			for j < len(snap) && snap[j].Group == group {
				if snap[j].State != ModelUnavailable {
					anyUsable = true
				}
				j++
			}
			label := group
			if !anyUsable {
				label += " (no API key)"
			}
			provMenu := mBackend.AddSubMenuItem(label, label)
			if !anyUsable {
				provMenu.Disable()
			}
			groups = append(groups, modelGroup{provMenu, group, i, j})
			for k := i; k < j; k++ {
				idx := k
				m := snap[k]
				item := provMenu.AddSubMenuItemCheckbox(modelTitle(m), m.Label, m.Active && m.State == ModelReady)
				if m.State == ModelUnavailable || m.State == ModelDownloading {
					item.Disable()
				}
				item.Click(func() {
					trayMu.Lock()
					mm := models[idx]
					cb := modelCb
					trayMu.Unlock()
					// Ready → switch; NeedsDownload → fetch. The handler (main)
					// dispatches and drives checkmarks via SetActiveModel.
					if cb == nil || (mm.State != ModelReady && mm.State != ModelNeedsDownload) {
						return
					}
					cb(mm.Provider, mm.ModelID)
				})
				items[idx] = item
			}
			// Divide Local from the cloud providers.
			if group == "Local" && j < len(snap) {
				addSubmenuSeparator(mBackend)
			}
			i = j
		}
		trayMu.Lock()
		modelItems, modelGroups = items, groups
		trayMu.Unlock()
	}

	// Build a fixed item per known language (systray can't add items after
	// CreateMenu). refreshLanguageMenu then shows only the active model's set.
	mLanguage = mSettings.AddSubMenuItem("Language", "Select transcription language")
	for _, lang := range transcriber.AllLanguages() {
		addLangEntry(lang.Code, lang.Label)
	}

	// Last in the pipeline order Model → Language → Post-Transcribe.
	mPost = mSettings.AddSubMenuItem("Post-Transcribe", "Rewrite each transcript with an LLM before it is pasted")
	mPostModel = mPost.AddSubMenuItem("Model", "Where the rewrite runs: on this Mac, on Groq or OpenAI, or a command")
	addSubmenuSeparator(mPost)
	mPostProfiles = mPost.AddSubMenuItem("Profiles", "How the transcript is rewritten; None pastes it as spoken")
	refreshPostModelMenu()
	refreshPostMenu()

	systray.AddSeparator()

	mCheckUpdate = systray.AddMenuItem("Check for Updates…", "Check for updates")
	mCheckUpdate.Click(func() {
		if checkUpdateCb != nil {
			checkUpdateCb()
		}
	})

	mQuit := systray.AddMenuItem("Quit", "Quit zee")
	mQuit.Click(func() { Quit() })
	systray.CreateMenu()

	applyLanguage() // constrain the freshly-built menu to the active model

	close(deviceReady)
}

func updateCopyLastTitle(title string) {
	if mCopy != nil {
		mCopy.SetTitle(title)
		mCopy.Enable()
	}
}

// updateModelItem re-renders one model entry (title, checkmark, enabled) from
// its current state. Called on download progress and on model switch.
func updateModelItem(idx int) {
	trayMu.Lock()
	if idx < 0 || idx >= len(modelItems) || idx >= len(models) {
		trayMu.Unlock()
		return
	}
	m := models[idx]
	it := modelItems[idx]
	trayMu.Unlock()
	if it == nil {
		return
	}
	it.SetTitle(modelTitle(m))
	if m.Active && m.State == ModelReady {
		it.Check()
	} else {
		it.Uncheck()
	}
	if m.State == ModelReady || m.State == ModelNeedsDownload {
		it.Enable()
	} else {
		it.Disable()
	}
	refreshModelGroup(idx)
}

// refreshModelGroup re-derives the group submenu containing models[idx]:
// enabled iff any of its models is usable, with the "(no API key)" suffix
// tracking that state.
func refreshModelGroup(idx int) {
	for _, g := range modelGroups {
		if idx < g.start || idx >= g.end {
			continue
		}
		trayMu.Lock()
		anyUsable := false
		for k := g.start; k < g.end && k < len(models); k++ {
			if models[k].State != ModelUnavailable {
				anyUsable = true
			}
		}
		trayMu.Unlock()
		title := g.label
		if !anyUsable {
			title += " (no API key)"
			g.item.Disable()
		} else {
			g.item.Enable()
		}
		g.item.SetTitle(title)
		return
	}
}

func addLangEntry(code, label string) {
	idx := len(langEntries)
	trayMu.Lock()
	checked := code == langCode
	trayMu.Unlock()
	item := mLanguage.AddSubMenuItemCheckbox(label, label, checked)
	item.Click(func() {
		// langEntries is built once in onReady and never mutated after, so it's
		// safe to read here without the lock; only langCode/langIntent need it.
		trayMu.Lock()
		cb := langCb
		code := langEntries[idx].code
		trayMu.Unlock()
		// Ask before touching any state: a busy engine denies the change, and
		// the menu must keep showing the language the transcriber actually has
		// (macOS closes the menu on click, so doing nothing here means the old
		// checkmark is intact when it reopens).
		if cb != nil && !cb(code, true) {
			return
		}
		for _, e := range langEntries {
			e.item.Uncheck()
		}
		langEntries[idx].item.Check()
		trayMu.Lock()
		langCode = code
		langIntent = code // a user click is a real choice — remember it
		trayMu.Unlock()
		updateStatus()
	})
	langEntries = append(langEntries, struct {
		item *systray.MenuItem
		code string
	}{item, code})
}

func refreshLanguageMenu() {
	if mLanguage == nil {
		return
	}
	// Pure render: langCode was already derived (and the transcriber notified)
	// by applyLanguage in tray.go; this only shows the active model's set and
	// checks the effective language.
	trayMu.Lock()
	want := make(map[string]bool, len(languages))
	for _, l := range languages {
		want[l.Code] = true
	}
	code := langCode
	trayMu.Unlock()
	for _, e := range langEntries {
		if want[e.code] {
			e.item.Show()
			if e.code == code {
				e.item.Check()
			} else {
				e.item.Uncheck()
			}
		} else {
			e.item.Hide()
			e.item.Uncheck()
		}
	}
	updateStatus()
}

// refreshPostMenu renders Post-Transcribe → Profiles from postEntries(),
// adding items when the list grew and hiding the ones past its end. Off the
// main thread only (menu build, Reload Config).
func refreshPostMenu() {
	if mPostProfiles == nil {
		return
	}
	postMenuMu.Lock()
	defer postMenuMu.Unlock()
	trayMu.Lock()
	entries, have := postEntries(), len(postItems)
	trayMu.Unlock()
	for i := have; i < len(entries); i++ {
		idx := i
		if entries[i].Divider {
			d := mPostProfiles.AddSubMenuItem("─────────", "")
			d.Disable()
			trayMu.Lock()
			if postDividers == nil {
				postDividers = map[int]*systray.MenuItem{}
			}
			postDividers[i] = d
			trayMu.Unlock()
		}
		item := mPostProfiles.AddSubMenuItemCheckbox("", "", false)
		item.Click(func() {
			choosePost(idx)
			renderPostChecks()
		})
		trayMu.Lock()
		postItems = append(postItems, item)
		trayMu.Unlock()
	}

	trayMu.Lock()
	names, items, dividers := postEntries(), slices.Clone(postItems), maps.Clone(postDividers)
	trayMu.Unlock()
	for i, d := range dividers {
		if i < len(names) && names[i].Divider {
			d.Show()
		} else {
			d.Hide()
		}
	}
	for i, item := range items {
		if i >= len(names) {
			item.Hide()
			continue
		}
		title := cmp.Or(names[i].Label, names[i].Name, "None")
		if names[i].Note != "" {
			title += " — " + names[i].Note
		}
		if names[i].NoKey {
			title += " (no API key)"
			item.Disable()
		} else {
			item.Enable()
		}
		item.SetTitle(title)
		item.SetTooltip(names[i].Tip)
		item.Show()
	}
	renderPostChecks()
}

// postModelGroup is one group submenu of Post-Transcribe → Model; idx maps
// its items to postModels indexes for the current render.
type postModelGroup struct {
	name  string
	menu  *systray.MenuItem
	items []*systray.MenuItem
	idx   []int
}

// refreshPostModelMenu renders Post-Transcribe → Model from postModels.
// Off the main thread only.
func refreshPostModelMenu() {
	if mPostModel == nil {
		return
	}
	postMenuMu.Lock()
	defer postMenuMu.Unlock()
	trayMu.Lock()
	ms := slices.Clone(postModels)
	trayMu.Unlock()

	used := map[*postModelGroup]bool{}
	for i := 0; i < len(ms); {
		j := i
		for j < len(ms) && ms[j].Group == ms[i].Group {
			j++
		}
		g := postModelGroupFor(ms[i].Group)
		used[g] = true
		for len(g.items) < j-i {
			pos := len(g.items)
			item := g.menu.AddSubMenuItemCheckbox("", "", false)
			item.Click(func() {
				trayMu.Lock()
				idx := -1
				if pos < len(g.idx) {
					idx = g.idx[pos]
				}
				trayMu.Unlock()
				if idx >= 0 {
					choosePostModel(idx)
					renderPostModelChecks()
				}
			})
			trayMu.Lock()
			g.items = append(g.items, item)
			trayMu.Unlock()
		}
		anyUsable := false
		idx := make([]int, 0, j-i)
		for k := i; k < j; k++ {
			idx = append(idx, k)
			if ms[k].State != ModelUnavailable {
				anyUsable = true
			}
		}
		trayMu.Lock()
		g.idx = idx
		items := slices.Clone(g.items)
		trayMu.Unlock()
		for pos, item := range items {
			if pos >= j-i {
				item.Hide()
				continue
			}
			m := ms[i+pos]
			item.SetTitle(modelTitle(m))
			if m.State == ModelUnavailable || m.State == ModelDownloading {
				item.Disable()
			} else {
				item.Enable()
			}
			item.Show()
		}
		title := g.name
		if !anyUsable {
			title += unusableNote(ms[i:j])
			g.menu.Disable()
		} else {
			g.menu.Enable()
		}
		g.menu.SetTitle(title)
		g.menu.Show()
		i = j
	}
	trayMu.Lock()
	groups := slices.Clone(postGroups)
	trayMu.Unlock()
	for _, g := range groups {
		if !used[g] {
			g.menu.Hide()
		}
	}
	renderPostModelChecks()
}

// postModelGroupFor returns the group submenu named name, adding it (and the
// divider after Local) when it is new. Caller holds postMenuMu.
func postModelGroupFor(name string) *postModelGroup {
	trayMu.Lock()
	for _, g := range postGroups {
		if g.name == name {
			trayMu.Unlock()
			return g
		}
	}
	divide := !postGroupDivide && name != "Local" && slices.ContainsFunc(postGroups, func(g *postModelGroup) bool { return g.name == "Local" })
	trayMu.Unlock()
	if divide {
		addSubmenuSeparator(mPostModel)
	}
	g := &postModelGroup{name: name, menu: mPostModel.AddSubMenuItem(name, name)}
	trayMu.Lock()
	postGroups = append(postGroups, g)
	if divide {
		postGroupDivide = true
	}
	trayMu.Unlock()
	return g
}

// renderPostModelChecks checks the active model if it is ready and unchecks
// the rest; no lock across systray calls, so the click handler can run it.
func renderPostModelChecks() {
	trayMu.Lock()
	ms := slices.Clone(postModels)
	type row struct {
		item *systray.MenuItem
		on   bool
	}
	var rows []row
	for _, g := range postGroups {
		for pos, item := range g.items {
			on := pos < len(g.idx) && g.idx[pos] < len(ms) && ms[g.idx[pos]].Active && ms[g.idx[pos]].State == ModelReady
			rows = append(rows, row{item, on})
		}
	}
	trayMu.Unlock()
	for _, r := range rows {
		if r.on {
			r.item.Check()
		} else {
			r.item.Uncheck()
		}
	}
}

// renderPostChecks checks the active entry and unchecks the rest. It takes no
// lock across systray calls, so the click handler can run it on the main
// thread.
func renderPostChecks() {
	trayMu.Lock()
	names, active, items := postEntries(), postActive, slices.Clone(postItems)
	trayMu.Unlock()
	for i, item := range items {
		if i < len(names) && names[i].Name == active {
			item.Check()
		} else {
			item.Uncheck()
		}
	}
}

func updateStatusItem(text string) {
	if mStatus != nil {
		mStatus.SetTitle(text)
	}
}

func setHintsEnabled(on bool) {
	if mEditHints == nil {
		return
	}
	if on {
		mEditHints.Enable()
	} else {
		mEditHints.Disable()
	}
}

func disableBackend() {
	if mBackend != nil {
		mBackend.Disable()
	}
}

func enableBackend() {
	if mBackend != nil {
		mBackend.Enable()
	}
}

func onExit() {
	closeOnce.Do(func() { close(quitCh) })
}
