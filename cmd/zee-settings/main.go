// Command zee-settings is zee's settings in a Wails v3 window with tabs, run
// as its own process next to the tray; zee opens it (tray → Settings…). zee
// owns config.json and credentials.json: the window writes neither. It shows
// the settings zee sends on its stdin, and sends each change to zee on its
// stdout (see package settings); zee applies it between record cycles, saves
// it, and sends back the settings to show.
package main

import (
	"bufio"
	"cmp"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"zee/audio"
	"zee/config"
	"zee/hotkey"
	"zee/localmodel"
	"zee/log"
	"zee/login"
	"zee/overlay"
	"zee/posttranscribe"
	"zee/settings"
	"zee/transcriber"
)

//go:embed index.html icon.png
var assets embed.FS

// version is set at build time, as zee's own (-X main.version=...).
var version = "dev"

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
	Version        string         `json:"version"`
	ConfigPath     string         `json:"config_path"`
	Hotkey         hotkey.Combo   `json:"hotkey"`
	Hotkeys        []hotkey.Combo `json:"hotkeys"`
	Device         string         `json:"device"`
	Devices        []string       `json:"devices"`
	Bluetooth      []string       `json:"bluetooth"` // the Devices that are Bluetooth
	LoginAvailable bool           `json:"login_available"`
	AutoPaste      bool           `json:"auto_paste"`
	AutoStart      bool           `json:"auto_start"`
	SaveRecordings bool           `json:"save_recordings"`
	LogDir         string         `json:"log_dir"`
	Provider       string         `json:"provider"`
	Model          string         `json:"model"`
	Language       string         `json:"language"`
	Providers      []provider     `json:"providers"`
	PostActive     string         `json:"post_active"`
	PostProvider   string         `json:"post_provider"`
	PostModel      string         `json:"post_model"`
	PostChoices    []postChoice   `json:"post_choices"`
	Profiles       []profile      `json:"profiles"`
	Colors         []string       `json:"colors"`
	Keys           []key          `json:"keys"`
	KeysError      string         `json:"keys_error"`
	Commands       []command      `json:"commands"`
	Downloads      map[string]dl  `json:"downloads"`
	// Pinned are the settings zee's command line set for this run, by JSON
	// name, with the flag that set them ("-lang"). The page locks them.
	Pinned map[string]string `json:"pinned"`
}

// localText names the on-device models by model first, then what they are
// for; the tray's labels lead with the use.
var localText = map[string][2]string{
	localmodel.ID110mEN:    {"Parakeet 110M", "English · fastest"},
	localmodel.IDV3Multi:   {"Parakeet v3", "Multilingual · 25 languages"},
	localmodel.IDWhisperQ5: {"Whisper", "Multilingual · 99 languages"},
}

// modelText is a model's name and a short note on it for the Model list.
func modelText(m transcriber.ModelInfo) (name, detail string) {
	if t, ok := localText[m.ID]; ok {
		return t[0], t[1]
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
		if m, ok := localmodel.ByID(c.Model); ok {
			return "On this computer · " + m.HumanSize()
		}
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

func current() state {
	s := cfg()
	pt, _ := posttranscribe.Normalize(s.PostTranscribe)
	st := state{
		Version:        version,
		ConfigPath:     config.SettingsPath(),
		Hotkey:         s.Hotkey.OrDefault(),
		Hotkeys:        hotkey.Presets(),
		Device:         s.Device,
		Devices:        mics(),
		LoginAvailable: login.Supported(),
		AutoPaste:      s.AutoPaste,
		AutoStart:      s.AutoStart,
		SaveRecordings: s.SaveRecordings,
		LogDir:         logDir(),
		Provider:       s.Provider,
		Model:          s.Model,
		Language:       s.Language,
		PostActive:     pt.Active,
		PostProvider:   posttranscribe.Provider(pt),
		PostModel:      posttranscribe.Model(pt),
		Colors:         overlay.TagColors,
	}
	if err := config.CredentialsError(); err != nil {
		st.KeysError = err.Error()
	}
	for _, d := range st.Devices {
		if audio.IsBluetooth(d) {
			st.Bluetooth = append(st.Bluetooth, d)
		}
	}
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
				if ms := p.Status(m.ID); ms.Downloadable {
					size = ms.Detail
					if lm, ok := localmodel.ByID(m.ID); ok {
						partial = localmodel.Partial(lm)
					}
				}
			}
			pv.Models = append(pv.Models, model{m.ID, name, detail, size, partial, m.Languages})
		}
		st.Providers = append(st.Providers, pv)
	}
	for _, c := range posttranscribe.Choices(pt) {
		target := pt
		target.Provider, target.Model = c.Provider, c.Model
		size, _ := posttranscribe.Missing(target)
		var partial int64
		if lm, ok := localmodel.ByID(c.Model); ok && size != "" {
			partial = localmodel.Partial(lm)
		}
		st.PostChoices = append(st.PostChoices, postChoice{c, postNote(c, pt), size, partial})
	}
	for _, n := range slices.Sorted(maps.Keys(pt.Commands)) {
		st.Commands = append(st.Commands, command{n, settings.JoinLine(pt.Commands[n].Argv)})
	}
	st.Downloads = downloads()
	for _, n := range posttranscribe.Profiles(pt) {
		p := pt.Profiles[n]
		st.Profiles = append(st.Profiles, profile{n, p.Description, p.Prompt, p.Color, p.Applications})
	}
	applyPins(&st)
	return st
}

// zee is the pipe to zee, which owns the settings.
var zee *conn

// conn is the window's end of the pipe to zee: requests go out on out,
// replies come in on in.
type conn struct {
	outMu sync.Mutex // one request line at a time
	out   io.Writer

	mu       sync.Mutex
	next     int
	waiting  map[int]chan settings.Reply
	gone     bool
	settings config.Settings // as zee last sent them
	ready    chan struct{}   // closed at zee's first reply
}

// connect reads zee's replies from in until zee closes it (it quit), and
// then calls gone. When a reply sets Show, onShow brings the window forward.
func connect(in io.Reader, out io.Writer, onShow, gone func()) *conn {
	c := &conn{out: out, waiting: map[int]chan settings.Reply{}, ready: make(chan struct{})}
	go func() {
		sc := bufio.NewScanner(in)
		sc.Buffer(nil, 4<<20)
		for sc.Scan() {
			var r settings.Reply
			if json.Unmarshal(sc.Bytes(), &r) != nil {
				continue
			}
			c.mu.Lock()
			if r.Test == nil { // a test's answer carries no settings
				c.settings = r.Settings
			}
			if ch := c.waiting[r.ID]; ch != nil {
				delete(c.waiting, r.ID)
				ch <- r
			}
			c.mu.Unlock()
			select {
			case <-c.ready:
			default:
				close(c.ready)
			}
			if r.Show && onShow != nil {
				onShow()
			}
		}
		c.mu.Lock()
		c.gone = true
		for id, ch := range c.waiting {
			delete(c.waiting, id)
			close(ch)
		}
		c.mu.Unlock()
		select {
		case <-c.ready:
		default:
			close(c.ready)
		}
		gone()
	}()
	return c
}

// get is the settings as zee last sent them; it waits for the first.
func (c *conn) get() config.Settings {
	<-c.ready
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.settings
}

// ask sends req to zee under a new ID and returns zee's reply. gone is the
// error when zee quit before it answered.
func (c *conn) ask(req settings.Request, gone string) (settings.Reply, error) {
	c.mu.Lock()
	if c.gone {
		c.mu.Unlock()
		return settings.Reply{}, errors.New(gone)
	}
	c.next++
	req.ID = c.next
	reply := make(chan settings.Reply, 1)
	c.waiting[req.ID] = reply
	c.mu.Unlock()
	line, err := json.Marshal(req)
	if err == nil {
		c.outMu.Lock()
		_, err = c.out.Write(append(line, '\n'))
		c.outMu.Unlock()
	}
	if err != nil {
		c.mu.Lock()
		delete(c.waiting, req.ID)
		c.mu.Unlock()
		return settings.Reply{}, err
	}
	r, ok := <-reply
	if !ok {
		return r, errors.New(gone)
	}
	return r, nil
}

// send asks zee to make change ch, and returns once zee saved it (or why
// it did not).
func (c *conn) send(ch settings.Change) error {
	r, err := c.ask(settings.Request{Change: ch}, "Zee quit, so the change is not saved.")
	if err == nil && r.Err != "" {
		err = errors.New(r.Err)
	}
	return err
}

// test asks zee to run t: zee holds the post-processing state, a loaded
// local model included, so the window never loads one of its own.
func (c *conn) test(t settings.Test) settings.TestResult {
	r, err := c.ask(settings.Request{Test: &t}, "Zee quit, so nothing was tested.")
	switch {
	case err != nil:
		return settings.TestResult{Error: err.Error()}
	case r.Test == nil:
		return settings.TestResult{Error: cmp.Or(r.Err, "Zee did not run the test.")}
	}
	return *r.Test
}

// cfg is the settings the window shows: zee's.
func cfg() config.Settings { return zee.get() }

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
	audioOnce.Do(func() { audioCtx, _ = audio.NewContext() })
	if audioCtx == nil {
		return nil
	}
	ds, err := audioCtx.Devices()
	if err != nil {
		return nil
	}
	var names []string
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

// pins are what zee passed as -pin name=value: the settings its command
// line set for this run. They show as they run, not as config.json has them.
var pins = map[string]string{}

// applyPins shows each pinned setting with its flag's value.
func applyPins(st *state) {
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

// logDirFlag is zee's log folder, which zee passes when it opens the
// window (it may come from zee's -logpath).
var logDirFlag string

// logDir is where zee writes its logs and saved recordings: the folder zee
// passed, else ZEE_LOG_PATH, else the OS default.
func logDir() string {
	if logDirFlag != "" {
		return logDirFlag
	}
	d, _ := log.ResolveDir("")
	return d
}

// reveal shows a folder in the file manager, creating it first so a fresh
// install has one to show.
var reveal = func(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return application.Get().Env.OpenFileManager(dir, false)
}

// openFile opens a file in its default app: hints.txt in the text editor.
var openFile = func(path string) error {
	return application.Get().Browser.OpenFile(path)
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

func api() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(current())
	})
	// A change goes to zee, which saves it; the page then shows what zee
	// saved, which may differ (a hotkey it could not register stays as it was).
	mux.HandleFunc("POST /api/change", func(w http.ResponseWriter, r *http.Request) {
		var c settings.Change
		err := json.NewDecoder(r.Body).Decode(&c)
		if err == nil {
			err = zee.send(c)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(current())
	})
	// The eye button asks for one saved key. The page is served in-process by
	// the webview (no TCP port), so only this window can ask.
	mux.HandleFunc("GET /api/key", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write([]byte(config.APIKey(r.URL.Query().Get("provider"))))
	})
	// Test runs in zee, on the model zee runs (see conn.test).
	mux.HandleFunc("POST /api/test", func(w http.ResponseWriter, r *http.Request) {
		var t settings.Test
		if err := json.NewDecoder(r.Body).Decode(&t); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(zee.test(t))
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
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(current())
	})
	// The page polls this while a download runs: cheaper than the state,
	// which lists the microphones.
	mux.HandleFunc("GET /api/downloads", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(downloads())
	})
	mux.HandleFunc("POST /api/reveal-logs", func(w http.ResponseWriter, r *http.Request) {
		if err := reveal(logDir()); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	mux.HandleFunc("POST /api/open-hints", func(w http.ResponseWriter, r *http.Request) {
		if err := openHints(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	mux.Handle("GET /", http.FileServerFS(assets))
	return mux
}

func main() {
	fromZee := flag.Bool("from-zee", false, "zee opened this window: it talks to zee on stdin and stdout, and quits when zee does (required)")
	startHidden := flag.Bool("hidden", false, "start hidden until zee asks to show the window")
	flag.StringVar(&logDirFlag, "logdir", "", "zee's log folder (zee passes it)")
	flag.Func("pin", "name=value: a setting zee's command line set for this run (zee passes it)", func(s string) error {
		k, v, ok := strings.Cut(s, "=")
		if _, known := pinFlags[k]; !ok || !known {
			return fmt.Errorf("want name=value with name one of save_recordings, language, device, auto_paste, provider, model")
		}
		pins[k] = v
		return nil
	})
	flag.Parse()
	if !*fromZee {
		fmt.Fprintln(os.Stderr, "zee-settings: zee opens this window (tray → Settings…); it does not run on its own")
		os.Exit(2)
	}
	icon, _ := assets.ReadFile("icon.png")
	var (
		win      *application.WebviewWindow
		quitting atomic.Bool
		// startMu orders a show request against ApplicationStarted: a request
		// before it is kept in wantShow, one after it shows the window.
		startMu  sync.Mutex
		started  bool
		wantShow bool
	)
	showWindow := func() {
		startMu.Lock()
		if !started {
			wantShow = true
			startMu.Unlock()
			return
		}
		startMu.Unlock()
		if win != nil {
			// Refresh only a hidden window, whose settings may be old. A
			// visible one is not refreshed: render() rebuilds every field and
			// would drop text the user typed but has not saved (an API key).
			// It shows a change made outside it (zee setup) after it is
			// closed and opened again.
			wasVisible := win.IsVisible()
			win.Show()
			win.Focus()
			if !wasVisible {
				win.ExecJS("window.refreshSettings?.()")
			}
		}
	}
	app := application.New(application.Options{
		Name:   "Zee Settings",
		Icon:   icon,
		Assets: application.AssetOptions{Handler: api()},
		// Accessory: no Dock icon for a window that belongs to zee's tray icon.
		// Closing the window hides it rather than quitting so reopening needs
		// no fork() from zee and no WebKit cold start; zee closing stdin quits it.
		Mac: application.MacOptions{ApplicationShouldTerminateAfterLastWindowClosed: false, ActivationPolicy: application.ActivationPolicyAccessory},
		// One window per config: opening Settings again brings it to the front.
		SingleInstance: &application.SingleInstanceOptions{
			// Wails names a lock file after it, so no path separators.
			UniqueID: fmt.Sprintf("zee-settings-%x", sha256.Sum256([]byte(config.Dir())))[:29],
			// A second zee's hidden pre-spawn is not a request to show.
			OnSecondInstanceLaunch: func(d application.SecondInstanceData) {
				if !slices.Contains(d.Args, "-hidden") {
					showWindow()
				}
			},
		},
	})
	win = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title: "Zee Settings",
		// Fixed: the page is laid out for exactly this size and never scrolls.
		Width:         760,
		Height:        760,
		DisableResize: true,
		Hidden:        *startHidden,
		URL:           "/",
		Mac: application.MacWindow{
			InvisibleTitleBarHeight: 52,
			Backdrop:                application.MacBackdropTranslucent,
			TitleBar:                application.MacTitleBarHiddenInsetUnified,
		},
	})
	// An accessory app is not brought to the front at launch (Wails activates
	// only a regular one), and zee starts this one with exec, not through
	// LaunchServices: focus it once it runs, or it opens behind the app in use.
	// When started hidden, stay hidden unless zee already asked to show it.
	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		startMu.Lock()
		started = true
		show := !*startHidden || wantShow
		startMu.Unlock()
		if show {
			win.Show()
			win.Focus()
		}
	})
	// Closing the window hides it instead of exiting, so reopening is instant
	// and never forces zee to fork() again. If a download is in progress, the
	// window comes back once it ends to show how it went.
	var waiting atomic.Bool
	win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		if quitting.Load() {
			return
		}
		e.Cancel()
		win.Hide()
		if !running() || waiting.Swap(true) {
			return
		}
		go func() {
			defer waiting.Store(false)
			for running() {
				time.Sleep(time.Second)
			}
			if !win.IsVisible() && !quitting.Load() {
				showWindow()
			}
		}()
	})
	// stdin is a pipe from zee, which closes when zee quits, and the window
	// goes with it.
	zee = connect(os.Stdin, os.Stdout, showWindow, func() {
		quitting.Store(true)
		app.Quit()
	})
	if err := app.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "zee-settings:", err)
		os.Exit(1)
	}
}
