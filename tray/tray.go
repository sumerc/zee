package tray

import (
	"fmt"
	"sync"
	"time"
	"zee/transcriber"
)

// Model is one transcription model, for the status line: it names the active
// one by its group ("Groq", "Local") and label.
type Model struct {
	Provider string // e.g. "groq", "openai", "parakeet"
	Group    string // e.g. "Groq"; both local engines are "Local"
	ModelID  string // e.g. "whisper-large-v3-turbo"
	Label    string // model display name
	Active   bool
}

var (
	resume    = make(chan struct{})
	quitCh    = make(chan struct{})
	closeOnce sync.Once

	copyLastFn func()
	recordFn   func()
	stopFn     func()

	// trayMu guards all mutable tray state below. It is held only around
	// field reads/writes — never across a menu update or a callback, both
	// of which re-enter these accessors and would deadlock.
	trayMu sync.Mutex

	recording bool

	models []Model

	langCode   string // effective language for the active model ("" = auto-detect)
	langIntent string // user's saved choice; survives models that can't offer it
	langCb     func(code string)

	appVersion    string
	checkUpdateCb func()
	saveAudioCb   func()
	settingsCb    func()
	hotkeyLabel   string // display-only current push-to-talk combo (e.g. "⌥Space")
)

var languages []transcriber.Language // set via SetLanguages

// ResumeSetup only wakes a paused setup. Ignore reopen events during
// dictation and while a setup window is already open.
func ResumeSetup() {
	select {
	case resume <- struct{}{}:
	default:
	}
}

func Init()                       { initTray() }
func WaitForSetup() bool          { return waitForSetup() }
func SetUpdateTitle(title string) { setUpdateTitle(title) }

func OnCopyLast(fn func())        { copyLastFn = fn }
func OnRecord(start, stop func()) { recordFn = start; stopFn = stop }

// OnSettings is called by the Settings… item: everything that was once in
// the tray's Settings menu is in the settings window.
func OnSettings(fn func()) { settingsCb = fn }

// SetRecording flips the menu between start and stop. The menu bar glyph does
// not change: the overlay is what tells the user a recording is running.
func SetRecording(rec bool) {
	trayMu.Lock()
	recording = rec
	trayMu.Unlock()
	updateRecordItem(rec)
}

// Done also signals Quit from the temporary menu during Setup.
func Done() <-chan struct{} { return quitCh }

func Quit() {
	closeOnce.Do(func() { close(quitCh) })
}

// SetModels lists the transcription models; the active one names the status
// line.
func SetModels(m []Model) {
	trayMu.Lock()
	models = m
	trayMu.Unlock()
}

// SetActiveModel marks one model active and the rest inactive. Called by the
// app after a successful model switch.
func SetActiveModel(provider, modelID string) {
	trayMu.Lock()
	for i := range models {
		models[i].Active = models[i].Provider == provider && models[i].ModelID == modelID
	}
	trayMu.Unlock()
	updateStatus()
}

func SetLastRecording(dur time.Duration, totalMs float64) {
	updateCopyLastTitle(fmt.Sprintf("Copy Last Recorded Text (%.1fs | %dms)", dur.Seconds(), int(totalMs)))
}

func SetVersion(v string)     { appVersion = v }
func OnCheckUpdate(fn func()) { checkUpdateCb = fn }
func OnSaveAudio(fn func())   { saveAudioCb = fn }

// SetHotkeyLabel sets the push-to-talk combo shown as a hint on the
// Start/Stop Recording item. Before Init it seeds the menu build; after, it
// re-renders the item.
func SetHotkeyLabel(label string) {
	trayMu.Lock()
	hotkeyLabel = label
	rec := recording
	trayMu.Unlock()
	updateRecordItem(rec)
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

// SelectLanguage sets the user's saved language (startup, a settings save)
// and applies the language the active model can offer.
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
// fallback when the model can't offer the intent is applied to the
// transcriber but never saved, so switching back to a capable model restores
// the intent) and delivers it to the transcriber callback.
func applyLanguage() {
	trayMu.Lock()
	langCode = effectiveLang(langIntent, languages)
	cb, code := langCb, langCode
	trayMu.Unlock()
	if cb != nil {
		cb(code)
	}
	updateStatus()
}

// SetLanguage seeds the language and the callback that applies it to the
// transcriber.
func SetLanguage(code string, apply func(code string)) {
	trayMu.Lock()
	langCode = code
	langIntent = code
	langCb = apply
	trayMu.Unlock()
}

// SetLanguages sets the languages the active model offers, and applies the
// effective language for it.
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
