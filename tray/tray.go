package tray

import (
	"fmt"
	"sync"
	"time"
	"zee/transcriber"
)

// ModelState drives how a model entry renders in the menu.
type ModelState int

const (
	ModelReady         ModelState = iota // selectable now
	ModelNeedsDownload                   // missing, user can fetch it (local)
	ModelDownloading                     // fetch in progress (shows %)
	ModelUnavailable                     // can't be used (e.g. cloud, no key)
)

type Model struct {
	Provider      string // e.g. "groq", "openai", "parakeet"
	ProviderLabel string // e.g. "Groq"
	Group         string // menu heading; contiguous entries sharing it render as one submenu (both local engines under "Local")
	ModelID       string // e.g. "whisper-large-v3-turbo"
	Label         string // model display name
	State         ModelState
	Detail        string // size when NeedsDownload, percent when Downloading
	Active        bool
}

var (
	quitCh    = make(chan struct{})
	closeOnce sync.Once

	copyLastFn func()
	recordFn   func()
	stopFn     func()

	// trayMu guards all mutable tray state below (recording, the device
	// list, the model list, the language fields, the hints toggle). It is held
	// only around field reads/writes — never across a systray update or a
	// callback, both of which re-enter these accessors and would deadlock.
	trayMu sync.Mutex

	recording bool

	deviceNames []string
	deviceSel   string
	deviceCb    func(string)

	autoPasteOn bool
	autoPasteCb func(bool)

	loginOn        bool
	loginAvailable = true
	loginCb        func(bool) error

	models  []Model
	modelCb func(provider, model string)

	isBTFn func(string) bool

	langCode   string // effective language shown for the active model ("" = auto-detect)
	langIntent string // user's persisted choice; survives models that can't offer it
	// langCb reports whether the change was accepted; a user click that is
	// denied (busy engine) must not move the menu's checkmark. Derived changes
	// (persist=false) are always accepted.
	langCb func(code string, persist bool) bool

	postProfiles []PostProfile // Post-Transcribe entries after "None"
	postActive   string        // selected profile; "" = None
	postCb       func(name string)
	postModels   []Model // Post-Transcribe → Model entries
	postModelCb  func(provider, model string)

	appVersion     string
	checkUpdateCb  func()
	saveAudioCb    func()
	editHintsCb    func()
	editSettingsCb func()
	editCredsCb    func()
	reloadCfgCb    func()
	hotkeyLabel    string // display-only current push-to-talk combo (e.g. "⌥Space")
)

var languages []transcriber.Language // set via SetLanguages

func OnCopyLast(fn func())        { copyLastFn = fn }
func OnRecord(start, stop func()) { recordFn = start; stopFn = stop }
func OnAutoPaste(fn func(bool))   { autoPasteCb = fn }
func OnLogin(fn func(bool) error) { loginCb = fn }

// SetAutoPaste / SetLogin set the checkbox state; before Init they seed the
// menu build, after Init (config-file reload) they re-render the item.
func SetAutoPaste(on bool) {
	trayMu.Lock()
	autoPasteOn = on
	trayMu.Unlock()
	updateAutoPasteItem(on)
}

func SetLogin(on bool) {
	trayMu.Lock()
	loginOn = on
	trayMu.Unlock()
	updateLoginItem(on)
}

// SetLoginAvailable greys out "Start on Login" when auto-start does not apply to
// this build (see login.Supported). Must be called before Init — it is read once
// while the menu is built.
func SetLoginAvailable(ok bool) {
	trayMu.Lock()
	loginAvailable = ok
	trayMu.Unlock()
}

// SetRecording flips the menu between start and stop, and locks the device and
// backend pickers for the duration — switching either mid-recording would pull
// the ground out from under the session. The menu bar glyph does not change:
// the overlay is what tells the user a recording is running.
func SetRecording(rec bool) {
	trayMu.Lock()
	recording = rec
	trayMu.Unlock()
	updateRecordItem(rec)
	if rec {
		disableDevices()
		disableBackend()
	} else {
		enableDevices()
		enableBackend()
	}
}

func SetError(msg string) {
	updateTooltip("zee – " + msg)
	go func() {
		time.Sleep(10 * time.Second)
		updateTooltip("zee – push to talk")
	}()
}

func Quit() {
	closeOnce.Do(func() { close(quitCh) })
}

func SetDevices(names []string, selected string, onSwitch func(name string)) {
	trayMu.Lock()
	deviceNames = names
	deviceSel = selected
	if onSwitch != nil {
		deviceCb = onSwitch
	}
	trayMu.Unlock()
}

func SetModels(m []Model, onSwitch func(provider, model string)) {
	trayMu.Lock()
	models = m
	modelCb = onSwitch
	trayMu.Unlock()
}

// UpdateModelState re-renders a single model entry (used while a local model
// downloads, and when it becomes ready). Safe to call from any goroutine.
func UpdateModelState(provider, modelID string, state ModelState, detail string) {
	trayMu.Lock()
	idx := -1
	for i := range models {
		if models[i].Provider == provider && models[i].ModelID == modelID {
			models[i].State = state
			models[i].Detail = detail
			idx = i
			break
		}
	}
	trayMu.Unlock()
	if idx >= 0 {
		updateModelItem(idx)
	}
}

// SetActiveModel marks one model active (checked) and the rest inactive,
// re-rendering only the entries that changed. Called by the app after a
// successful model switch.
func SetActiveModel(provider, modelID string) {
	trayMu.Lock()
	var changed []int
	for i := range models {
		want := models[i].Provider == provider && models[i].ModelID == modelID
		if models[i].Active != want {
			models[i].Active = want
			changed = append(changed, i)
		}
	}
	trayMu.Unlock()
	for _, i := range changed {
		updateModelItem(i)
	}
	updateStatus()
}

// modelTitle is the menu label for a model given its state.
func modelTitle(m Model) string {
	switch m.State {
	case ModelNeedsDownload:
		if m.Detail != "" {
			return m.Label + " — download " + m.Detail
		}
		return m.Label + " — download"
	case ModelDownloading:
		if m.Detail != "" {
			return m.Label + " — downloading " + m.Detail
		}
		return m.Label + " — downloading…"
	case ModelUnavailable:
		if m.Detail != "" {
			return m.Label + " — " + m.Detail
		}
		return m.Label
	default:
		return m.Label
	}
}

// unusableNote is the title suffix of a group whose models are all
// unavailable: their Detail ("not found") when set, else the missing API key.
func unusableNote(ms []Model) string {
	if len(ms) > 0 && ms[0].Detail != "" {
		return " (" + ms[0].Detail + ")"
	}
	return " (no API key)"
}

func SetLastRecording(dur time.Duration, totalMs float64) {
	updateCopyLastTitle(fmt.Sprintf("Copy Last Recorded Text (%.1fs | %dms)", dur.Seconds(), int(totalMs)))
}

// hintsEnabled gates the "Edit Hints…" item: local providers ignore hints
// (greedy decode has no biasing), so the item is greyed out when local is active.
var hintsEnabled = true

// SetHintsEnabled greys out / restores the "Edit Hints…" menu item. Safe to
// call before Init (the state is applied when the menu is built).
func SetHintsEnabled(on bool) {
	trayMu.Lock()
	hintsEnabled = on
	trayMu.Unlock()
	setHintsEnabled(on)
}

func SetVersion(v string)         { appVersion = v }
func OnCheckUpdate(fn func())     { checkUpdateCb = fn }
func OnSaveAudio(fn func())       { saveAudioCb = fn }
func OnEditHints(fn func())       { editHintsCb = fn }
func OnEditSettings(fn func())    { editSettingsCb = fn }
func OnEditCredentials(fn func()) { editCredsCb = fn }
func OnReloadConfig(fn func())    { reloadCfgCb = fn }

// PostProfile is one Post-Transcribe menu entry: the profile name, the title
// when it differs from the name (Label), and the tooltip shown when hovering
// it. Note follows the name ("download 2.4 GB",
// "downloading 42%"); a click on a noted entry is reported but does not move
// the checkmark, since the profile cannot run yet. NoKey disables the entry
// with "(no API key)", as the transcription Model menu does a provider
// without one. Divider draws a separator line above the entry.
type PostProfile struct {
	Name, Label, Tip, Note string
	NoKey, Divider         bool
}

// noneTip is the tooltip of the None entry.
const noneTip = "Paste the transcript as spoken."

// SetPostTranscribe lists the post-transcribe profiles and marks the active one
// ("" = None). Before Init it seeds the menu build; after Init (config-file
// reload) it re-renders the submenu. A nil onSwitch keeps the current callback.
func SetPostTranscribe(profiles []PostProfile, active string, onSwitch func(name string)) {
	trayMu.Lock()
	postProfiles, postActive = profiles, active
	if onSwitch != nil {
		postCb = onSwitch
	}
	trayMu.Unlock()
	refreshPostMenu()
}

// postEntries is the Post-Transcribe submenu in order: None ("") first, then
// the profiles. Caller holds trayMu.
func postEntries() []PostProfile {
	return append([]PostProfile{{Tip: noneTip}}, postProfiles...)
}

// choosePost records a click on the idx-th Post-Transcribe entry and reports
// it; the platform click handler redraws the checkmarks.
func choosePost(idx int) {
	trayMu.Lock()
	names := postEntries()
	if idx >= len(names) {
		trayMu.Unlock()
		return
	}
	if names[idx].NoKey {
		trayMu.Unlock()
		return
	}
	if names[idx].Note == "" {
		postActive = names[idx].Name
	}
	cb := postCb
	trayMu.Unlock()
	if cb != nil {
		cb(names[idx].Name)
	}
}

// SetPostModels lists Post-Transcribe → Model the way SetModels lists the
// transcription models: Group, State, Detail and Active mean the same, and
// the entries render the same way (a submenu per Group, "(no API key)" on a
// group with nothing usable). Before Init it seeds the menu build; after Init
// it re-renders. A nil onPick keeps the current callback.
func SetPostModels(ms []Model, onPick func(provider, model string)) {
	trayMu.Lock()
	postModels = ms
	if onPick != nil {
		postModelCb = onPick
	}
	trayMu.Unlock()
	refreshPostModelMenu()
}

// choosePostModel reports a click on the idx-th entry when it is ready (the
// checkmark moves to it) or can be downloaded; other states ignore it.
func choosePostModel(idx int) {
	trayMu.Lock()
	if idx >= len(postModels) {
		trayMu.Unlock()
		return
	}
	m := postModels[idx]
	if m.State == ModelReady {
		for i := range postModels {
			postModels[i].Active = i == idx
		}
	}
	cb := postModelCb
	trayMu.Unlock()
	if cb != nil && (m.State == ModelReady || m.State == ModelNeedsDownload) {
		cb(m.Provider, m.ModelID)
	}
}

// SetHotkeyLabel sets the display-only current push-to-talk combo shown (and
// disabled) in the menu, and the combo hint on the Start/Stop Recording item.
// Before Init it seeds the menu build; after Init (config-file reload) it
// re-renders both items.
func SetHotkeyLabel(label string) {
	trayMu.Lock()
	hotkeyLabel = label
	trayMu.Unlock()
	updateHotkeyDisplay()
}

// recordTitle is the Start/Stop Recording menu label, with the current
// push-to-talk combo as a hint.
func recordTitle(rec bool) string {
	trayMu.Lock()
	label := hotkeyLabel
	trayMu.Unlock()
	title := "○ Start Recording"
	if rec {
		title = "● Stop Recording"
	}
	if label != "" {
		title += " (" + label + ")"
	}
	return title
}

// SelectLanguage changes the user's language intent from outside the menu
// (config-file reload) and re-renders the checkmarks; the effective language
// reaches the transcriber through the usual callback (persist=false — the
// value came from the file, writing it back would be an echo).
func SelectLanguage(code string) {
	trayMu.Lock()
	same := langIntent == code
	langIntent = code
	trayMu.Unlock()
	if !same {
		applyLanguage()
	}
}

// applyLanguage derives the effective language from the user's intent (the
// fallback when the model can't offer the intent is applied to the transcriber
// but never persisted, so switching back to a capable model restores the
// intent), delivers it to the transcriber callback, and re-renders the
// platform menu. Platform-neutral so config-file edits work without a menu.
func applyLanguage() {
	trayMu.Lock()
	langCode = effectiveLang(langIntent, languages)
	cb, code := langCb, langCode
	trayMu.Unlock()
	if cb != nil {
		cb(code, false)
	}
	refreshLanguageMenu()
}

func SetLanguage(code string, onSwitch func(code string, persist bool) bool) {
	trayMu.Lock()
	langCode = code
	langIntent = code
	langCb = onSwitch
	trayMu.Unlock()
}

func SetLanguages(langs []transcriber.Language) {
	trayMu.Lock()
	languages = langs
	trayMu.Unlock()
	applyLanguage()
}

// effectiveLang picks the language to actually use for a model that offers
// `langs`, given the user's intended choice. Intent wins when the model can
// offer it; otherwise it falls back to the model's first language (Auto-detect
// for multilingual models, English for English-only ones). The intent itself is
// never mutated here, so switching back to a capable model restores it.
func effectiveLang(intent string, langs []transcriber.Language) string {
	for _, l := range langs {
		if l.Code == intent {
			return intent
		}
	}
	if len(langs) > 0 {
		return langs[0].Code
	}
	return ""
}

func SetBTCheck(fn func(string) bool) {
	isBTFn = fn
}

func statusText() string {
	trayMu.Lock()
	var provider, model string
	for _, m := range models {
		if m.Active {
			provider = m.Group
			model = m.Label
			break
		}
	}
	lang := "Auto"
	if langCode != "" {
		lang = langCode
	}
	ver := ""
	if appVersion != "" && appVersion != "dev" {
		ver = " · " + appVersion
	}
	trayMu.Unlock()
	if provider == "" {
		return "𝘻𝘦𝘦"
	}
	return "𝘻𝘦𝘦 — " + provider + " · " + model + " · " + lang + ver
}

func updateStatus() {
	updateStatusItem(statusText())
}

func deviceDisplayName(name string) string {
	if isBTFn != nil && isBTFn(name) {
		return name + " [⚠ Lower audio quality]"
	}
	return name
}
