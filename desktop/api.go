// Package desktop hosts Zee's windows in one Wails application.
package desktop

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"zee/audio"
	"zee/config"
	"zee/hotkey"
	"zee/localmodel"
	"zee/log"
	"zee/login"
	"zee/overlay"
	"zee/permissions"
	"zee/posttranscribe"
	"zee/settings"
	"zee/setup"
	"zee/transcriber"
)

//go:embed index.html icon.png tile.svg nvidia.svg openai.svg settings.css picker.js permissions.js setup.html setup.js update.html
var assets embed.FS

// Settings connects the page to the live engine. Changes and shortcut
// registration run between recordings. A test runs on its own request.
type Settings struct {
	Current       func() config.Settings
	Version       string
	Pins          map[string]string
	Edit          func(settings.Change) error
	Test          func(settings.Test) settings.TestResult
	PauseShortcut func(bool) error
	WhenIdle      func(func())
	CheckUpdate   func()
}

// Run owns the desktop event loop. The engine runs off the main thread
// because Carbon hotkey registration dispatches synchronously back to it.
func Run(version string, start, shutdown, resume func()) error {
	return runDesktop(version, start, shutdown, resume)
}

// OnShutdown registers cleanup for native Quit, which can bypass Go defers.
func OnShutdown(f func()) { onShutdown(f) }

func Setup(repair, test bool, quit <-chan struct{}, handle func(setup.Action) (setup.Progress, error)) bool {
	return showSetup(repair, test, quit, handle)
}

func ShowSettings(s Settings)                             { showSettings(s) }
func ShowUpdate(action func(string) settings.UpdateState) { showUpdate(action) }

type page struct {
	Settings
	setup             func(setup.Action) (setup.Progress, error)
	update            func(string) settings.UpdateState
	hideUpdate        func()
	bundlePermissions bool
	dragPanel         func(bool)
	captureShortcut   func(<-chan struct{}) (hotkey.Combo, error)
}

// Size is set when the model is not on this computer and can be
// downloaded: its download size.
type model struct {
	ID        string                 `json:"id"`
	Label     string                 `json:"label"`
	Detail    string                 `json:"detail"`
	Size      string                 `json:"size"`
	Partial   int64                  `json:"partial"` // bytes a stopped download left; it resumes
	Languages []transcriber.Language `json:"languages"`
}

type provider struct {
	Name   string  `json:"name"`
	Label  string  `json:"label"`
	Group  string  `json:"group"`
	Hints  bool    `json:"hints"` // its models get hints.txt
	Models []model `json:"models"`
}

// postChoice is one post-processing model: posttranscribe's Choice plus a
// short note, as the transcription models have.
type postChoice struct {
	posttranscribe.Choice
	Note    string
	Size    string // as model.Size
	Partial int64  // as model.Partial
}

// key is one cloud provider's API key as the page sees it: whether it is
// set and its first and last four characters. The key itself reaches the
// page only from GET /api/key, when the eye button asks for it.
type key struct {
	Provider string `json:"provider"`
	Label    string `json:"label"`
	Note     string `json:"note"`
	Set      bool   `json:"set"`
	Hint     string `json:"hint"`
}

// command is one post-processing command as the page edits it: its argv as
// one shell-style line.
type command struct {
	Name string `json:"name"`
	Line string `json:"line"`
}

type profile struct {
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	Prompt       string   `json:"prompt"`
	Color        string   `json:"color"`
	Applications []string `json:"applications"`
}

type state struct {
	AppBundle         bool           `json:"app_bundle"`
	AccessibilityPane string         `json:"accessibility_pane,omitempty"`
	Version           string         `json:"version"`
	ConfigPath        string         `json:"config_path"`
	Hotkey            hotkey.Combo   `json:"hotkey"`
	Hotkeys           []hotkey.Combo `json:"hotkeys"`
	Device            string         `json:"device"`
	Devices           []string       `json:"devices"`
	Bluetooth         []string       `json:"bluetooth"` // the Devices that are Bluetooth
	LoginAvailable    bool           `json:"login_available"`
	AutoPaste         bool           `json:"auto_paste"`
	AutoStart         bool           `json:"auto_start"`
	SaveRecordings    bool           `json:"save_recordings"`
	LogDir            string         `json:"log_dir"`
	Provider          string         `json:"provider"`
	Model             string         `json:"model"`
	Language          string         `json:"language"`
	Providers         []provider     `json:"providers"`
	PostActive        string         `json:"post_active"`
	PostProvider      string         `json:"post_provider"`
	PostModel         string         `json:"post_model"`
	PostChoices       []postChoice   `json:"post_choices"`
	Profiles          []profile      `json:"profiles"`
	Colors            []string       `json:"colors"`
	Keys              []key          `json:"keys"`
	KeysError         string         `json:"keys_error"`
	Commands          []command      `json:"commands"`
	Downloads         map[string]dl  `json:"downloads"`
	// Pinned are the settings zee's command line set for this run, by JSON
	// name, with the flag that set them ("-lang"). The page locks them.
	Pinned map[string]string `json:"pinned"`
}

var localNotes = map[string]string{
	localmodel.IDTinyASR:   "English + Turkish · Auto",
	localmodel.ID110mEN:    "English · fastest",
	localmodel.IDV3Multi:   "Multilingual · 25 languages",
	localmodel.IDWhisperQ5: "Multilingual · 99 languages",
}

// modelText is a model's name and a short note on it for the Model list.
func modelText(m transcriber.ModelInfo) (name, detail string) {
	if note, ok := localNotes[m.ID]; ok {
		return m.Label, note
	}
	name = strings.TrimSuffix(m.Label, " (stream)")
	var notes []string
	if n := len(slices.DeleteFunc(slices.Clone(m.Languages), func(l transcriber.Language) bool { return l.Code == "" })); n == 1 {
		notes = append(notes, "English")
	} else if n > 1 {
		notes = append(notes, fmt.Sprintf("%d languages", n))
	}
	if m.Stream {
		notes = append(notes, "streaming")
	}
	return name, strings.Join(notes, " · ")
}

// postNote says where a post-processing model runs: for a command, its
// command line.
func postNote(c posttranscribe.Choice, pt config.PostTranscribe) string {
	switch c.Provider {
	case posttranscribe.ProviderLocal:
		return "On this computer"
	case posttranscribe.ProviderCommand:
		if cmd, ok := pt.Commands[c.Model]; ok {
			return commandLine(cmd.Argv)
		}
		return "Your command"
	}
	return ""
}

// commandLine is the start of argv as a shell line, without a leading env
// and its -u/VAR=value options: they say nothing about what runs. The
// prompt argument shows as <prompt>.
func commandLine(argv []string) string {
	if len(argv) > 0 && filepath.Base(argv[0]) == "env" {
		argv = argv[1:]
		for len(argv) > 0 {
			a := argv[0]
			if a == "-u" || a == "--unset" || a == "-S" {
				argv = argv[min(2, len(argv)):]
			} else if strings.HasPrefix(a, "-") || strings.Contains(a, "=") {
				argv = argv[1:]
			} else {
				break
			}
		}
	}
	if len(argv) == 0 {
		return ""
	}
	words := []string{filepath.Base(argv[0])}
	for _, a := range argv[1:] {
		if strings.Contains(a, "{{prompt}}") {
			a = "<prompt>"
		}
		words = append(words, a)
	}
	line := strings.Join(words, " ")
	if r := []rune(line); len(r) > 64 {
		line = string(r[:63]) + "…"
	}
	return line
}

func (p *page) current() state {
	s := p.Current()
	st := state{
		Hotkey: s.Hotkey.OrDefault(), Hotkeys: hotkey.Presets(),
		Device: s.Device, Devices: mics(), AutoPaste: s.AutoPaste,
		Profiles:  []profile{},
		AppBundle: p.bundlePermissions, AccessibilityPane: permissions.AccessibilityPane(),
	}
	for _, d := range st.Devices {
		if audio.IsBluetooth(d) {
			st.Bluetooth = append(st.Bluetooth, d)
		}
	}
	if p.setup != nil {
		return st
	}
	pt, _ := posttranscribe.Normalize(s.PostTranscribe)
	st.Version, st.ConfigPath, st.LogDir = p.Version, config.SettingsPath(), log.Dir()
	st.LoginAvailable, st.AutoStart, st.SaveRecordings = login.Supported(), s.AutoStart, s.SaveRecordings
	st.Provider, st.Model, st.Language = s.Provider, s.Model, s.Language
	st.PostActive, st.PostProvider, st.PostModel = pt.Active, posttranscribe.Provider(pt), posttranscribe.Model(pt)
	st.Colors = overlay.TagColors
	if err := config.CredentialsError(); err != nil {
		st.KeysError = err.Error()
	}
	// Snapshot transfers before checking the files. If one finishes
	// mid-read, the page will still poll once and see the installed model.
	st.Downloads = downloads()
	for _, p := range transcriber.Providers() {
		if !p.Local {
			v := config.APIKey(p.Name)
			k := key{Provider: p.Name, Label: p.Label, Note: "Transcription", Set: v != "", Hint: keyHint(v)}
			if p.Name == posttranscribe.ProviderGroq || p.Name == posttranscribe.ProviderOpenAI {
				k.Note = "Transcription · Post-processing"
			}
			st.Keys = append(st.Keys, k)
		}
		pv := provider{Name: p.Name, Label: p.Label, Group: p.Label, Hints: p.Hints}
		if p.Local {
			pv.Group = "Local"
		}
		for _, m := range p.Models {
			name, detail := modelText(m)
			var size string
			var partial int64
			if p.Status != nil {
				ms := p.Status(m.ID)
				if p.Local && !ms.Ready && !ms.Downloadable {
					continue
				}
				if ms.Downloadable {
					size = ms.Detail
					if lm, ok := localmodel.ByID(m.ID); ok {
						partial = localmodel.Partial(lm)
					}
				}
			}
			pv.Models = append(pv.Models, model{m.ID, name, detail, size, partial, m.Languages})
		}
		if len(pv.Models) > 0 {
			st.Providers = append(st.Providers, pv)
		}
	}
	for _, c := range posttranscribe.Choices(pt) {
		lm, known := localmodel.ByID(c.Model)
		// Keep the size in both the open menu and the selected label, even
		// after download. Size itself is only set for missing models.
		if c.Provider == posttranscribe.ProviderLocal && known {
			c.Label = lm.Label + " · " + lm.HumanSize()
		}
		target := pt
		target.Provider, target.Model = c.Provider, c.Model
		size, _ := posttranscribe.Missing(target)
		var partial int64
		if known && size != "" {
			partial = localmodel.Partial(lm)
		}
		st.PostChoices = append(st.PostChoices, postChoice{c, postNote(c, pt), size, partial})
	}
	for _, n := range slices.Sorted(maps.Keys(pt.Commands)) {
		st.Commands = append(st.Commands, command{n, settings.JoinLine(pt.Commands[n].Argv)})
	}
	for _, n := range posttranscribe.Profiles(pt) {
		p := pt.Profiles[n]
		st.Profiles = append(st.Profiles, profile{n, p.Description, p.Prompt, p.Color, p.Applications})
	}
	applyPins(&st, p.Pins)
	if _, pinned := p.Pins["language"]; !pinned {
		st.Language = s.LanguageFor(st.Provider)
	}
	if m, ok := localmodel.ByID(st.Model); ok && m.Engine == st.Provider {
		st.Model = m.ID
	}
	return st
}

// keyHint is a key's first and last four characters, as provider
// dashboards show it, so you can tell which key is saved. A key too short
// to hide its middle shows no hint.
func keyHint(k string) string {
	if len(k) < 16 {
		return ""
	}
	return k[:4] + "…" + k[len(k)-4:]
}

// audioCtx lists the microphones; opened once. The page's requests are
// served on concurrent goroutines, so it is made under a sync.Once.
var (
	audioCtx  audio.Context
	audioOnce sync.Once
)

// mics names the input devices present now. Listing them opens no capture,
// so it needs no microphone permission.
func mics() []string {
	names := []string{}
	audioOnce.Do(func() { audioCtx, _ = audio.NewContext() })
	if audioCtx == nil {
		return names
	}
	ds, err := audioCtx.Devices()
	if err != nil {
		return names
	}
	for _, d := range ds {
		names = append(names, d.Name)
	}
	return names
}

// dl is one model download as the page sees it. Err is set when it failed;
// a failed download stays listed until it is retried or dismissed. The
// download itself is localmodel's: the window only reads it and stops it.
type dl struct {
	Done  int64  `json:"done"`
	Total int64  `json:"total"`
	Err   string `json:"err"`
}

// downloads are the downloads that run or failed, by local model ID.
func downloads() map[string]dl {
	out := map[string]dl{}
	for id, s := range localmodel.Downloads() {
		d := dl{Done: s.Done, Total: s.Total}
		if s.Err != nil {
			d.Err = s.Err.Error()
		}
		out[id] = d
	}
	return out
}

// running reports whether a download is in progress.
func running() bool {
	for _, d := range localmodel.Downloads() {
		if d.Err == nil {
			return true
		}
	}
	return false
}

// download fetches a local model in the background, resuming what a
// stopped download left. The model in use does not change: once on disk,
// the new one can be picked.
func download(id string) error {
	m, ok := localmodel.ByID(id)
	if !ok {
		return fmt.Errorf("No local model %q.", id)
	}
	localmodel.Start(m)
	return nil
}

// pinFlags are the settings a zee flag can pin, with that flag.
var pinFlags = map[string]string{
	"save_recordings": "-debug-transcribe", "language": "-lang", "device": "-device",
	"auto_paste": "-autopaste", "provider": "-provider", "model": "-model",
	"hints": "", // its value is the flag, -hints or -no-hints: hints.txt is not read
}

// applyPins shows each pinned setting with its flag's value.
func applyPins(st *state, pins map[string]string) {
	st.Pinned = map[string]string{}
	for k, v := range pins {
		switch k {
		case "save_recordings":
			st.SaveRecordings = v == "true"
		case "language":
			st.Language = v
		case "device":
			st.Device = v
		case "auto_paste":
			st.AutoPaste = v == "true"
		case "provider":
			st.Provider = v
		case "model":
			st.Model = v
		case "hints":
			st.Pinned[k] = v
			continue
		default:
			continue
		}
		st.Pinned[k] = pinFlags[k]
	}
}

// openHints opens hints.txt, creating it with its example words first
// (config.GetHints), so a fresh install has one to edit. Opening it is not a
// settings change: zee reads hints.txt again once it changes.
func openHints() error {
	config.GetHints()
	if _, err := os.Stat(config.HintsPath()); err != nil {
		return err
	}
	return openFile(config.HintsPath())
}

// Setup disarms its test before capture. Settings must release the global
// binding for the duration of local capture, including cancellation.
func (p *page) recordShortcut(cancel <-chan struct{}) (hotkey.Combo, error) {
	if p.setup != nil {
		return p.captureShortcut(cancel)
	}
	if err := p.PauseShortcut(true); err != nil {
		return hotkey.Combo{}, err
	}
	combo, err := p.captureShortcut(cancel)
	if restoreErr := p.PauseShortcut(false); restoreErr != nil {
		return hotkey.Combo{}, restoreErr
	}
	return combo, err
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(value)
}

func (p *page) api() http.Handler {
	mux := http.NewServeMux()
	if p.update != nil {
		mux.HandleFunc("POST /api/update/{op}", func(w http.ResponseWriter, r *http.Request) {
			op := r.PathValue("op")
			if op == "hide" {
				p.hideUpdate()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			writeJSON(w, p.update(op))
		})
		mux.Handle("GET /", http.FileServerFS(assets))
		return mux
	}
	var recording atomic.Bool
	mux.HandleFunc("POST /api/shortcut", func(w http.ResponseWriter, r *http.Request) {
		if !recording.CompareAndSwap(false, true) {
			http.Error(w, "Already recording a shortcut.", http.StatusConflict)
			return
		}
		defer recording.Store(false)
		combo, err := p.recordShortcut(r.Context().Done())
		if errors.Is(err, hotkey.ErrCaptureCanceled) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, combo)
	})
	if p.setup != nil {
		mux.HandleFunc("POST /api/setup", func(w http.ResponseWriter, r *http.Request) {
			var a setup.Action
			if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			result, err := p.setup(a)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			writeJSON(w, result)
		})
	}
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, p.current())
	})
	if p.setup == nil {
		p.settingsRoutes(mux)
	}
	mux.Handle("GET /", http.FileServerFS(assets))
	return mux
}

// Replace the system actions in tests so they never prompt or change grants.
var (
	hasAccessibility  = permissions.HasAccessibility
	openAccessibility = permissions.OpenAccessibilitySettings
	manageMicrophone  = permissions.ManageMicrophone
)

func (p *page) settingsRoutes(mux *http.ServeMux) {
	if p.CheckUpdate != nil {
		mux.HandleFunc("POST /api/check-update", func(w http.ResponseWriter, r *http.Request) {
			p.CheckUpdate()
			w.WriteHeader(http.StatusNoContent)
		})
	}
	// Read just the grants. Refreshing the full settings form would reset
	// edits and enumerate audio devices on each permission check.
	mux.HandleFunc("GET /api/permissions", func(w http.ResponseWriter, r *http.Request) {
		st := state{AutoPaste: p.Current().AutoPaste}
		applyPins(&st, p.Pins)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, struct {
			Mic           string
			Accessibility bool
		}{permissions.MicrophoneStatus().String(), st.AutoPaste && hasAccessibility()})
	})
	mux.HandleFunc("POST /api/permissions/{op}", func(w http.ResponseWriter, r *http.Request) {
		switch r.PathValue("op") {
		case "microphone":
			p.dragPanel(false)
			manageMicrophone()
		case "accessibility":
			p.dragPanel(p.bundlePermissions && !hasAccessibility())
			openAccessibility()
		case "dismiss":
			p.dragPanel(false)
		default:
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	// A download starts (or resumes), or with Cancel stops; a stopped one
	// keeps its .part file to resume from.
	mux.HandleFunc("POST /api/download", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     string `json:"id"`
			Cancel bool   `json:"cancel"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Cancel {
			localmodel.Stop(req.ID)
		} else if err := download(req.ID); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, p.current())
	})
	// The page polls this while a download runs: cheaper than the state,
	// which lists the microphones.
	mux.HandleFunc("GET /api/downloads", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, downloads())
	})
	// A change goes to zee, which saves it; the page then shows what zee
	// saved, which may differ (a hotkey it could not register stays as it was).
	mux.HandleFunc("POST /api/change", func(w http.ResponseWriter, r *http.Request) {
		var c settings.Change
		err := json.NewDecoder(r.Body).Decode(&c)
		if err == nil {
			err = p.Edit(c)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, p.current())
	})
	// The eye button asks for one saved key. The page is served in-process by
	// the webview (no TCP port), so only this window can ask.
	mux.HandleFunc("GET /api/key", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write([]byte(config.APIKey(r.URL.Query().Get("provider"))))
	})
	// Test runs in zee, on the model zee runs.
	mux.HandleFunc("POST /api/test", func(w http.ResponseWriter, r *http.Request) {
		var t settings.Test
		if err := json.NewDecoder(r.Body).Decode(&t); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, p.Test(t))
	})
	mux.HandleFunc("POST /api/reveal-logs", func(w http.ResponseWriter, r *http.Request) {
		if err := reveal(log.Dir()); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/open-hints", func(w http.ResponseWriter, r *http.Request) {
		if err := openHints(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
