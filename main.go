package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"zee/alert"
	"zee/audio"
	"zee/clipboard"
	"zee/config"
	"zee/encoder"
	"zee/focus"
	"zee/hotkey"
	"zee/localmodel"
	"zee/log"
	"zee/login"
	"zee/overlay"
	"zee/permissions"
	"zee/posttranscribe"
	"zee/settings"
	"zee/setup"
	"zee/shutdown"
	"zee/transcriber"
	"zee/tray"
)

var version = "dev"
var headless bool

func fatal(msg string, args ...any) {
	s := fmt.Sprintf(msg, args...)
	fmt.Fprintln(os.Stderr, s)
	if !headless {
		alert.Error(s)
	}
	shutdownModels()
	os.Exit(1)
}

var activeTranscriber transcriber.Transcriber
var autoPaste bool
var transcriptionsMu sync.Mutex
var transcriptionCount int
var streamEnabled bool
var activeFormat string

type savedRecording struct {
	AudioData   []byte
	AudioFormat string
	Text        string
	Provider    string
	Model       string
	Timestamp   time.Time
	Err         string
}

var (
	lastRecMu sync.Mutex
	lastRec   *savedRecording
)

func deviceNames(devices []audio.DeviceInfo) []string {
	names := make([]string, len(devices))
	for i := range devices {
		names[i] = devices[i].Name
	}
	return names
}

func modelSupportsStream(tr transcriber.Transcriber) bool {
	id := tr.GetModel()
	for _, m := range tr.Models() {
		if m.ID == id {
			return m.Stream
		}
	}
	return false
}

type recSession struct {
	Stop         <-chan struct{}
	SilenceClose *atomic.Bool
	PressedAt    time.Time     // when the press was accepted; drives the reflex-latency metric
	Ended        chan struct{} // closed by recordSessions when the recording phase ends, however it ends
	// Post is the post-transcribe config this recording runs, Auto resolved;
	// recordSessions sets it when the recording starts.
	Post config.PostTranscribe
}

type recordingConfig struct {
	tr              transcriber.Transcriber
	stream          bool
	format          string
	lang            string
	hints           string
	autoPaste       bool
	post            config.PostTranscribe // LLM rewrite before paste; off when post.Active == ""
	tailWait        time.Duration         // mic kept open after release so a fast keyup doesn't clip the last word
	pressToRecordMs float64               // press→mic-live, filled at record start; logged with the transcription metrics
	releasedAt      time.Time             // recording end, filled once it happens; start of the felt-latency metric
	micStopMs       float64               // capture stop duration, filled after the record loop ends
}

// clipSave carries the saved clipboard content plus how long the pbpaste fork
// took, so the felt-latency breakdown can separate the fork's cost from how
// long the finish path actually waited on it.
type clipSave struct {
	prev   string
	saveMs float64
}

var configMu sync.Mutex

// captureMu guards the live captureDevice, plus selectedDevice and
// preferredDevice, which the device-monitor goroutine and the settings window's
// edits hot-swap while recordSessions reads the capture device for each new
// recording.
var captureMu sync.Mutex

var trayRecordChan = make(chan struct{}, 1)
var isRecording atomic.Bool
var accessibilityPoll atomic.Bool

// isTranscribing is true while a recording has stopped but its transcription is
// still running. isRecording stays true across this phase too (so a re-press is
// blocked); isTranscribing distinguishes "stop the live recording" from "denied,
// transcription in progress" for the hotkey feedback.
var isTranscribing atomic.Bool

var (
	stopMu   sync.Mutex
	stopCh   chan struct{} // closed to stop the active recording
	stopOnce sync.Once
)

// resetStop prepares a fresh stop channel for a new recording.
func resetStop() <-chan struct{} {
	stopMu.Lock()
	stopCh = make(chan struct{})
	stopOnce = sync.Once{}
	ch := stopCh
	stopMu.Unlock()
	return ch
}

// requestStop stops the active recording (safe to call from any goroutine,
// multiple times). The Once/channel are touched under stopMu so this can't race
// with resetStop resetting them for the next session; close() is non-blocking
// and never re-enters stopMu, so holding it here is safe.
func requestStop() {
	stopMu.Lock()
	defer stopMu.Unlock()
	if stopCh != nil {
		stopOnce.Do(func() { close(stopCh) })
	}
}

var shutdownOnce sync.Once

// A normal return and os.Exit both run Metal's process destructors. Release
// the models first, including one still warming up or being switched out.
func shutdownModels() {
	transcriber.Shutdown()
	posttranscribe.Shutdown()
}

func gracefulShutdown() {
	shutdownOnce.Do(func() {
		shutdownModels()
		transcriptionsMu.Lock()
		n := transcriptionCount
		transcriptionsMu.Unlock()
		if n > 0 {
			log.SessionEnd(n)
		}
		log.Close()
		tray.Quit()
		os.Exit(0)
	})
}

func run() {
	tray.OnTerminate(shutdownModels)
	if setupTest == "yes" {
		if len(os.Args) == 2 && os.Args[1] == "--update-preview" {
			previewUpdate()
			return
		}
		runSetupTest()
		return
	}
	benchmarkFile := flag.String("benchmark", "", "Run benchmark with WAV file instead of live recording")
	benchmarkRuns := flag.Int("runs", 3, "Number of benchmark iterations")
	flag.Bool("autopaste", true, "Auto-paste to focused window after transcription")
	flag.String("device", "", "Use named microphone device")
	formatFlag := flag.String("format", "mp3@16", "Audio format: mp3@16, mp3@64, or flac")
	versionFlag := flag.Bool("version", false, "Print version and exit")
	debugTranscribeFlag := flag.Bool("debug-transcribe", false, "Log transcriptions and save each clip's audio + transcript under <logdir>/recordings")
	flag.String("lang", "en", "Language code for transcription (e.g., en, es, fr). Empty = auto-detect")
	logPathFlag := flag.String("logpath", "", "log directory path (default: OS-specific location, use ./ for current dir)")
	testFlag := flag.Bool("test", false, "Test mode (headless, stdin-driven)")
	hintsFlag := flag.String("hints", "", "Vocabulary hints for transcription (comma-separated)")
	noHintsFlag := flag.Bool("no-hints", false, "Disable vocabulary hints entirely (ignore hints.txt)")
	transcribeFlag := flag.String("transcribe", "", "Transcribe audio file(s) and exit; extra files may follow as positional args (one transcript printed per line)")
	providerFlag := flag.String("provider", "", "Transcription provider (e.g. parakeet, groq); overrides saved config")
	flag.String("model", "", "Model ID for the selected provider; overrides saved config")
	flag.Parse()
	headless = *testFlag || *benchmarkFile != "" || *transcribeFlag != ""
	// Only file transcription and the headless test harness take positional files.
	if flag.NArg() != 0 && *transcribeFlag == "" && !*testFlag {
		fmt.Fprintln(os.Stderr, "Unexpected argument. Open Zee for setup and updates, or use -help for command-line options.")
		os.Exit(2)
	}
	if *versionFlag {
		fmt.Printf("zee %s\n", version)
		return
	}
	if err := localmodel.SyncBundle(); err != nil {
		fatal("Could not prepare offline speech models.\n\n%v", err)
	}

	// Resolve log directory early
	logPath, err := log.ResolveDir(*logPathFlag)
	if err != nil {
		fatal("Failed to resolve log directory: %v", err)
	}
	log.SetDir(logPath)

	if err := log.EnsureDir(); err != nil {
		log.Warnf("could not create log directory: %v", err)
	}

	crashPath := filepath.Join(log.Dir(), "crash_log.txt")
	crashFile, err := os.OpenFile(crashPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err == nil {
		fmt.Fprintf(crashFile, "\n=== Session %s [pid=%d] ===\n", time.Now().Format("2006-01-02 15:04:05"), os.Getpid())
		debug.SetCrashOutput(crashFile, debug.CrashOptions{})
	}

	if pprofAddr := os.Getenv("ZEE_PPROF"); pprofAddr != "" {
		go func() {
			fmt.Fprintf(os.Stderr, "pprof server listening on http://%s/debug/pprof/\n", pprofAddr)
			if err := http.ListenAndServe(pprofAddr, nil); err != nil {
				fmt.Fprintf(os.Stderr, "pprof server error: %v\n", err)
			}
		}()
	}

	if os.Getenv("ZEE_CRASH") == "1" {
		panic("TEST CRASH: synthetic panic to verify crash logging")
	}

	// Cloud provider API keys come from credentials.json (via config.APIKey),
	// never the environment. Wire the resolver before any provider is used —
	// including the microphone test in the setup window.
	transcriber.SetKeySource(config.APIKey)

	// The first-run and permission repair windows precede the tray. Keep
	// their diagnostics even if the user closes the window without saving.
	if err := log.Init(); err != nil {
		if headless {
			fmt.Fprintln(os.Stderr, "Diagnostic logging is unavailable:", err)
		} else {
			alert.Warn("Diagnostic logging will not work.\n\n" + err.Error())
		}
	}
	// A Finder launch has no flags. Headless tools skip the window.
	if config.IsAppBundle() && len(os.Args) == 1 {
		for session := new(setup.Window); ; session = session.Reopen() {
			ready, err := firstRun(false, session)
			if err != nil {
				log.Errorf("setup failed: %v", err)
				fatal("Zee could not start setup.\n\n%v", err)
			}
			if ready {
				break
			}
			if !tray.WaitForSetup() {
				return
			}
		}
	}
	// Load persistent settings, merge with CLI flags
	cfg := loadConfig()
	flagSet := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { flagSet[f.Name] = true })
	// Settings a flag set stay as the flag set them for this run: the settings
	// window shows them locked, and its changes keep them (applyCfg).
	if *debugTranscribeFlag {
		flagPins["save_recordings"] = "true"
	}
	for name, key := range map[string]string{"lang": "language", "device": "device", "provider": "provider", "model": "model", "autopaste": "auto_paste"} {
		if flagSet[name] {
			flagPins[key] = flag.Lookup(name).Value.String()
		}
	}
	// hints.txt is not read with -hints or -no-hints: the window says so.
	if flagSet["no-hints"] {
		flagPins["hints"] = "-no-hints"
	} else if flagSet["hints"] {
		flagPins["hints"] = "-hints"
	}
	// Validate format
	switch *formatFlag {
	case "mp3@16", "mp3@64", "flac":
		activeFormat = *formatFlag
		// An explicit -hints wins over hints.txt even when empty: -hints ""
		// means "no hints", the same way -lang "" means Auto-detect.
		// -no-hints is the readable spelling of that; combining it with a
		// non-empty -hints is contradictory and refused rather than guessed.
		if *noHintsFlag && *hintsFlag != "" {
			fatal("-no-hints and -hints %q contradict each other; pass one", *hintsFlag)
		}
		if *noHintsFlag || flagSet["hints"] {
			config.SetHints(*hintsFlag) // pins hints; hints.txt is never read
		}
	default:
		fatal("Unknown format %q (use mp3@16, mp3@64, or flac)", *formatFlag)
	}

	if err := pinLocalModel(flagPins); err != nil {
		fatal("%v", err)
	}
	keepFlags(&cfg, flagPins)
	autoPaste = cfg.AutoPaste

	// Pre-spawn zee-settings hidden before loading any local model, while zee's
	// RSS is still small: fork() later with Whisper + Gemma resident (~3 GB)
	// stalls on page-table cloning, and keeping the window warm hidden makes
	// every tray → Settings… click instant.
	if !headless {
		startSettings(true)
	}

	// A missing local model must never cause automatic cloud selection.
	// Standalone users may have relied on the old local default without
	// saving a provider. Keep that choice for this run until Q4 is present.
	if cfg.Provider == "" && transcriber.LocalSupported() && localmodel.NeedsDefaultUpgrade() {
		cfg.Provider, cfg.Model = localmodel.EngineParakeet, localmodel.ID110mEN
	}
	// A local provider can wait for Settings to supply its weights.
	if cfg.Provider != "" {
		p, ok := providerByName(cfg.Provider)
		if ok && p.Local {
			id := cmp.Or(cfg.Model, p.DefaultModel)
			if !p.Status(id).Ready {
				missing := fmt.Sprintf("Download %s in Settings → Transcribe, or select another model.", p.Label)
				if headless || flagSet["provider"] || flagSet["model"] {
					fatal("%s is unavailable. %s", id, missing)
				}
				alert.Warn(missing)
			}
		}
		if ok && (p.Local || p.Available()) {
			activeTranscriber = p.New()
			if cfg.Model != "" {
				activeTranscriber.SetModel(cfg.Model)
			}
		}
		if activeTranscriber == nil && cfg.Provider == localmodel.EngineTinyASR {
			fatal("TinyASR is unavailable in this build. Use the complete Zee app or run make app.")
		}
		if activeTranscriber == nil && flagSet["provider"] {
			fatal("Provider %q is not available", *providerFlag)
		}
	}
	if activeTranscriber == nil {
		var initErr error
		activeTranscriber, initErr = transcriber.New()
		if initErr != nil {
			if cerr := config.CredentialsError(); cerr != nil {
				fatal("Credentials could not be read, so no provider is configured.\n\n%v\n\nFix %s and start Zee again.", cerr, config.CredentialsPath())
			}
			if headless || !transcriber.LocalSupported() {
				fatal("%v", initErr)
			}
			// The standalone archive has no weights. Let users open Settings
			// to download their first model or configure a provider.
			p, _ := providerByName(localmodel.EngineParakeet)
			activeTranscriber = p.New()
			alert.Warn("Open Settings → Transcribe to download a local model or set up a cloud provider.")
		}
	}
	defer shutdownModels()
	streamEnabled = modelSupportsStream(activeTranscriber)
	// Applied even when empty, for the same reason the flag merge above keeps an
	// empty value: "" is Auto-detect, a real choice. Skipping it would leave the
	// provider's own default in place — "en" for whisper — so an explicit Auto
	// (saved setting, or -lang "") would silently transcribe as English on any
	// path the tray does not reach, -transcribe included.
	lang := cfg.LanguageFor(activeTranscriber.Name())
	activeTranscriber.SetLanguage(lang)

	log.SetTranscribeEnabled(*debugTranscribeFlag || config.Get().SaveRecordings)
	log.SessionStart(activeTranscriber.Name(), activeFormat, activeFormat)

	if *testFlag {
		args := flag.Args()
		if len(args) == 0 {
			fmt.Fprintln(os.Stderr, "Usage: zee -test <wav-file>")
			shutdownModels()
			os.Exit(1)
		}
		runTestMode(args[0])
		return
	}

	if *benchmarkFile != "" {
		runBenchmark(*benchmarkFile, *benchmarkRuns)
		return
	}

	if *transcribeFlag != "" {
		// First file is the flag value; any remaining positionals are extra
		// files transcribed in the same process (the model loads once).
		runTranscribeFiles(append([]string{*transcribeFlag}, flag.Args()...))
		return
	}

	if autoPaste {
		if err := clipboard.Init(); err != nil {
			log.Warnf("paste init failed: %v", err)
			alert.Warn("Auto-paste will not work.\n\n" + err.Error())
		}
		ensureAutoPasteAccessibility()
	}

	ctx, err := audio.NewContext()
	if err != nil {
		log.Errorf("audio context init error: %v", err)
		fatal("Failed to initialize audio: %v", err)
	}
	defer ctx.Close()

	var selectedDevice *audio.DeviceInfo
	if cfg.Device != "" {
		if devices, err := ctx.Devices(); err == nil {
			for i := range devices {
				if devices[i].Name == cfg.Device {
					selectedDevice = &devices[i]
					break
				}
			}
		}
	}

	captureConfig := audio.CaptureConfig{
		SampleRate: encoder.SampleRate,
		Channels:   encoder.Channels,
	}
	captureDevice, err := ctx.NewCapture(selectedDevice, captureConfig)
	if err != nil {
		log.Errorf("capture device init error: %v", err)
		fatal("Failed to initialize microphone: %v", err)
	}
	defer captureDevice.Close()

	tray.OnCopyLast(clip.CopyLast)
	tray.OnRecord(
		func() {
			select {
			case trayRecordChan <- struct{}{}:
			default:
			}
		},
		func() { requestStop() },
	)
	// preferredDevice remembers the user's choice so we can auto-reconnect.
	// Seeded from the saved/flag name — NOT from what's currently attached —
	// so a session started while the mic is unplugged still auto-switches to
	// it the moment it's plugged in (capture starts on system default until
	// then).
	preferredDevice := cfg.Device

	var trayModels []tray.Model
	modelIndex := map[string]transcriber.ModelInfo{}
	for _, p := range transcriber.Providers() {
		// Both local engines share the "Local" prefix in the tray.
		group := p.Label
		if p.Local {
			group = "Local"
		}
		for _, m := range p.Models {
			trayModels = append(trayModels, tray.Model{
				Provider: p.Name,
				Group:    group,
				ModelID:  m.ID,
				Label:    m.Label,
				Active:   activeTranscriber.Name() == p.Name && activeTranscriber.GetModel() == m.ID,
			})
			modelIndex[p.Name+":"+m.ID] = m
		}
	}

	tray.SetLanguages(activeTranscriber.SupportedLanguages())

	// applySwitch makes (provider, model) active, reusing the current instance
	// when the provider is unchanged so we don't reload a local model twice. On a
	// provider change it frees the outgoing model — Parakeet holds C/ggml memory
	// (255 MB–1.4 GB) the GC can't reclaim, so dropping it without Close leaks.
	// It must run only when no record/inference cycle is active (a settings
	// edit claims the cycle first), so the freed model can't be one an
	// in-flight session uses. It does not save: its caller saves once.
	applySwitch := func(p transcriber.ProviderInfo, model string) {
		configMu.Lock()
		from := activeTranscriber.Name() + "/" + activeTranscriber.GetModel()
		var outgoing transcriber.Transcriber
		if activeTranscriber.Name() != p.Name {
			outgoing = activeTranscriber
			newTr := p.New()
			newTr.SetLanguage(activeTranscriber.GetLanguage())
			activeTranscriber = newTr
		}
		activeTranscriber.SetModel(model) // local: kicks off a background gguf load, returns at once
		log.Info(fmt.Sprintf("model_switch from=%s to=%s/%s", from, p.Name, model))
		streamEnabled = modelIndex[p.Name+":"+model].Stream
		if !streamEnabled {
			activeFormat = *formatFlag
		}
		langs := activeTranscriber.SupportedLanguages()

		configMu.Unlock()

		// Release outgoing local models when switching providers.
		if c, ok := outgoing.(interface{ Close() }); ok {
			ct := time.Now()
			c.Close()
			log.Info(fmt.Sprintf("model_close freed=%s close_ms=%d", from, time.Since(ct).Milliseconds()))
		}

		tray.SetLanguages(langs)
		tray.SetActiveModel(p.Name, model)
	}

	tray.SetModels(trayModels)

	// The language the transcriber gets: the saved one, or the active model's
	// fallback when it cannot offer it (not saved, so a capable model gets the
	// saved one back).
	tray.SetLanguage(lang, func(code string) {
		configMu.Lock()
		activeTranscriber.SetLanguage(code)
		configMu.Unlock()
	})
	// A dev build can't auto-start (login.Supported), and drops any entry an
	// earlier build of itself left behind — otherwise launchd keeps relaunching
	// a rebuilt, re-signed binary at login and macOS re-prompts for permissions.
	if !login.Supported() {
		if err := login.Disable(); err != nil {
			log.Errorf("drop unsupported login item: %v", err)
		}
	}
	tray.SetVersion(version)
	tray.OnSaveAudio(saveLastRecording)
	tray.OnSettings(openSettings)
	tray.SetHotkeyLabel(cfg.Hotkey.OrDefault().Display())

	updates.restore(version)
	tray.OnCheckUpdate(openUpdate)
	trayQuit := tray.Init()

	// Poll for device changes (hotplug)
	go func() {
		var last []string
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			devices, err := ctx.Devices()
			if err != nil {
				continue
			}
			names := deviceNames(devices)
			if slices.Equal(last, names) {
				continue
			}
			// A switch closes the live capture device, so it waits for the
			// cycle (or a settings edit) to end. last is left stale on purpose:
			// the first tick after that sees the change and applies it.
			if isRecording.Load() {
				continue
			}
			last = names
			// Snapshot the device state under captureMu, then release before the
			// switch calls (which re-lock it). preferredDevice is also written by
			// the settings edits on the record loop, so both are read under the
			// lock.
			captureMu.Lock()
			selName := ""
			if selectedDevice != nil {
				selName = selectedDevice.Name
			}
			pref := preferredDevice
			captureMu.Unlock()
			switch deviceChangeAction(names, selName, pref) {
			case switchToDefault:
				log.Info("device_disconnected: " + selName)
				applyDeviceSwitch(ctx, captureConfig, &captureDevice, &selectedDevice, nil)
			case switchToPreferred:
				log.Info("device_reconnected: " + pref)
				switchDeviceByName(ctx, captureConfig, &captureDevice, &selectedDevice, pref)
			}
		}
	}()

	sigChan := make(chan os.Signal, 1)
	shutdown.Notify(sigChan)
	go func() {
		select {
		case <-sigChan:
		case <-trayQuit:
		}
		gracefulShutdown()
	}()

	go audio.InitBeep()

	hk := hotkey.New(cfg.Hotkey.OrDefault())
	if err := hk.Register(); err != nil {
		log.Errorf("hotkey register error: %v", err)
		// A bad saved combo (unknown modifier, unregistrable chord) must not
		// brick every launch. If it wasn't the default, fall back to the
		// default and warn — the user can re-bind from Settings…; only a failing
		// default is fatal (nothing left to try).
		const hotkeyFatal = "Failed to register hotkey: %v\n\nCheck whether another app or a system shortcut uses these keys."
		def := hotkey.DefaultCombo()
		if cfg.Hotkey.OrDefault().Equal(def) {
			fatal(hotkeyFatal, err)
		}
		log.Warnf("falling back to default hotkey %s", def.Label)
		hk = hotkey.New(def)
		if err := hk.Register(); err != nil {
			fatal(hotkeyFatal, err)
		}
		tray.SetHotkeyLabel(def.Display())
		tray.SetError("Saved hotkey couldn't be registered — using " + def.Display() + ". Re-bind it in Settings… → General.")
	}
	defer hk.Unregister()
	settingsHotkey = hk

	sessions := make(chan recSession, 1)
	go listenHotkey(hk, hotkey.LongPress(), sessions)

	// applyCfg puts a change from the settings window into effect, field by
	// field, and corrects s, the settings to save, where it could not: a
	// default model resolved, a login toggle or a hotkey that failed. The
	// settings a flag pinned run as the flag set them. It runs on the record
	// loop, between record cycles, like every other engine op.
	applyCfg := func(saved *config.Settings) {
		canonicalModel(saved)
		s := *saved
		keepFlags(&s, flagPins)
		configMu.Lock()
		curProv, curModel := activeTranscriber.Name(), activeTranscriber.GetModel()
		configMu.Unlock()
		// An empty model means "the provider's default" (its first listed model)
		// — what a hand-edit naturally omits. Resolving it here keeps that a
		// real switch, not a silent no-op. Models is a plain slice, so this is
		// cheap (no model load).
		reqProv, reqModel := s.Provider, s.Model
		if reqProv == curProv && reqProv != saved.Provider && reqModel == "" {
			reqModel = curModel // -provider without -model keeps the running default
		}
		if reqProv != "" && reqModel == "" {
			if p, ok := providerByName(reqProv); ok && len(p.Models) > 0 {
				reqModel = p.Models[0].ID
			} else {
				log.Warnf("settings: unknown provider %q, keeping %s/%s", reqProv, curProv, curModel)
			}
		}
		if reqProv != "" && reqModel != "" && (reqProv != curProv || reqModel != curModel) {
			// Switch away from a cloud engine even if a local file has
			// disappeared. The local session checks the files before recording.
			if p, ok := providerByName(reqProv); ok && canSwitchTo(p, reqModel) {
				applySwitch(p, reqModel)
				// Saved only when the default of the saved provider was
				// resolved, so config.json names the model that runs.
				if s.Model == "" && saved.Provider == reqProv {
					saved.Model = reqModel
				}
			} else {
				log.Warnf("settings: %s/%s not available, keeping %s/%s", reqProv, reqModel, curProv, curModel)
			}
		}

		tray.SelectLanguage(s.LanguageFor(activeTranscriber.Name()))
		log.SetTranscribeEnabled(s.SaveRecordings) // -debug-transcribe pins it on

		captureMu.Lock()
		devChanged := s.Device != preferredDevice
		preferredDevice = s.Device
		captureMu.Unlock()
		if devChanged {
			if s.Device == "" {
				applyDeviceSwitch(ctx, captureConfig, &captureDevice, &selectedDevice, nil)
			} else {
				switchDeviceByName(ctx, captureConfig, &captureDevice, &selectedDevice, s.Device)
			}
		}

		configMu.Lock()
		apChanged := autoPaste != s.AutoPaste
		autoPaste = s.AutoPaste
		configMu.Unlock()
		if apChanged && s.AutoPaste {
			go ensureAutoPasteAccessibility()
		}

		// Guarded on Supported: where auto-start doesn't apply, Enabled is always
		// false, so an auto_start:true config would retry a no-op Enable on every
		// change. The preference stays saved and takes effect in the installed app.
		if login.Supported() && s.AutoStart != login.Enabled() {
			var err error
			if s.AutoStart {
				err = login.Enable()
			} else {
				err = login.Disable()
			}
			if err != nil {
				log.Errorf("settings: login toggle: %v", err)
				tray.SetError("Start on Login failed: " + err.Error())
				// Save what is in effect, so the settings window does not show
				// the value that failed as active.
				saved.AutoStart = login.Enabled()
			}
		}

		posttranscribe.Release(s.PostTranscribe)

		if want := s.Hotkey.OrDefault(); !want.Equal(hk.Current()) {
			if err := hk.Rebind(want); err != nil {
				log.Errorf("settings: hotkey %s: %v", want.Label, err)
				tray.SetError("Hotkey " + want.Display() + " rejected — keeping " + hk.Current().Display())
				saved.Hotkey = hk.Current()
			} else {
				log.Info("settings: hotkey → " + want.Label)
				tray.SetHotkeyLabel(want.Display())
			}
		}
	}
	editSettings = func(c settings.Change) (config.Settings, error) {
		s, err := applyEdit(c, applyCfg)
		if c.Key != nil {
			// A cloud transcriber bakes its key in at construction, so
			// rebuild the active one.
			configMu.Lock()
			if !transcriber.IsLocal(activeTranscriber) {
				if p, ok := providerByName(activeTranscriber.Name()); ok {
					nt := p.New()
					nt.SetModel(activeTranscriber.GetModel())
					nt.SetLanguage(activeTranscriber.GetLanguage())
					activeTranscriber = nt
				}
			}
			configMu.Unlock()
		}
		return s, err
	}

	go func() {
		for range trayRecordChan {
			tryStartSession(sessions)
		}
	}()

	recordSessions(func() audio.CaptureDevice {
		captureMu.Lock()
		defer captureMu.Unlock()
		return captureDevice
	}, sessions, settingsEdits)
}

// settingsEdits carries the settings window's changes to the record loop,
// which runs each one between record cycles (see recordSessions).
var settingsEdits = make(chan func())

// editSettings applies one change from the settings window and returns the
// settings saved. main sets it once the engine it changes is up; it runs on
// the record loop.
var editSettings func(settings.Change) (config.Settings, error)

// Like editSettings, this is initialized before the record loop starts and
// used only between recording cycles.
var settingsHotkey hotkey.Hotkey

// windowSettings keeps a pending choice visible so the window can show
// missing key and download prompts. Fill in only automatic or pinned choices.
func windowSettings(s config.Settings) config.Settings {
	configMu.Lock()
	defer configMu.Unlock()
	pinned := flagPins["provider"]
	if activeTranscriber != nil && (s.Provider == "" || pinned != "" && pinned != s.Provider) {
		s.Provider, s.Model = activeTranscriber.Name(), activeTranscriber.GetModel()
	}
	return s
}

// applyEdit applies change c to a copy of the settings, puts it into effect
// with run, which corrects the copy where it could not, and saves the result
// once. zee is the only writer of config.json, so what run corrects is what
// the file and the window get.
func applyEdit(c settings.Change, run func(*config.Settings)) (config.Settings, error) {
	s := config.Get()
	// A flag or automatic fallback can make the active engine differ from
	// the saved provider. Route a language-only edit to the running engine.
	provider := s.Provider
	if c.Language != nil && c.Provider == nil {
		s.Provider = windowSettings(s).Provider
	}
	if err := settings.Apply(&s, c); err != nil {
		return config.Get(), err
	}
	if c.Provider == nil {
		s.Provider = provider
	}
	run(&s)
	return s, config.Save(s)
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

var (
	settingsWinMu   sync.Mutex
	settingsWinID   uint64
	settingsWinShow func() error
)

// openSettings reveals the running settings window, or spawns a new one if it
// is not running yet.
func openSettings() { startSettings(false) }

// startSettings spawns zee-settings next to the zee binary, or brings the
// already-running hidden window forward over its open stdin pipe. When hidden
// is true (pre-spawn at startup), its errors are logged rather than shown in a
// modal alert until the user first opens the window. zee owns the settings: the window sends each change on its
// stdout and gets the saved settings back on its stdin (serveSettings).
func startSettings(hidden bool) {
	settingsWinMu.Lock()
	show := settingsWinShow
	settingsWinMu.Unlock()
	if show != nil {
		if hidden {
			return
		}
		if err := show(); err == nil {
			return
		}
	}

	exe, err := os.Executable()
	if err != nil {
		if !hidden {
			alert.Warn("Could not open Settings.\n\n" + err.Error())
		}
		return
	}
	args := []string{"-from-zee", "-logdir", log.Dir()}
	if hidden {
		args = append(args, "-hidden")
	}
	for _, k := range slices.Sorted(maps.Keys(flagPins)) {
		args = append(args, "-pin", k+"="+flagPins[k])
	}
	cmd := exec.Command(filepath.Join(filepath.Dir(exe), "zee-settings"), args...)
	stderr := &tailWriter{max: settingsStderrMax}
	cmd.Stderr = stderr
	var in io.WriteCloser
	out, err := cmd.StdoutPipe()
	if err == nil {
		in, err = cmd.StdinPipe()
	}
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		log.Errorf("open settings: %v", err)
		if !hidden {
			alert.Warn("Could not open Settings.\n\n" + err.Error())
		}
		return
	}

	lw := &lockedWriter{w: in}
	var shown atomic.Bool // the user has seen this window: its errors get an alert
	shown.Store(!hidden)
	settingsWinMu.Lock()
	settingsWinID++
	id := settingsWinID
	settingsWinShow = func() error {
		shown.Store(true)
		// The settings are read under the writer's lock, so a reply to a
		// change that serveSettings writes after it is never older than them.
		lw.mu.Lock()
		defer lw.mu.Unlock()
		return json.NewEncoder(lw.w).Encode(settings.Reply{Settings: windowSettings(config.Get()), Show: true})
	}
	settingsWinMu.Unlock()

	// Snapshot synchronously. During prewarm this runs before the engine
	// starts. A replacement window sees the currently running engine.
	initial := windowSettings(config.Get())
	go func() {
		if err := serveSettings(out, lw, initial, settingsEdits, func(c settings.Change) (config.Settings, error) { return editSettings(c) }, testPost); err != nil {
			log.Errorf("settings window: stopped reading it: %v", err)
			if shown.Load() {
				alert.Warn("Settings closed: zee could not read a change from it (" + err.Error() + "). That change was not saved.")
			}
		}
		settingsWinMu.Lock()
		if settingsWinID == id {
			settingsWinShow = nil
		}
		settingsWinMu.Unlock()
		// Whatever stopped the reading, the window must see zee go: with its
		// stdin open, its next change would wait for a reply forever. On EOF
		// it quits. What it still writes is read and dropped, so a write of
		// the rest of a line too long to read does not block it.
		in.Close()
		io.Copy(io.Discard, out)
		// Wait returns once the stderr copy is done, so the tail is complete.
		if err := cmd.Wait(); err != nil {
			tail := strings.TrimSpace(string(stderr.buf))
			log.Errorf("settings window: %v: %s", err, tail)
			if shown.Load() {
				alert.Warn("Settings closed with an error.\n\n" + cmp.Or(tail, err.Error()))
			}
		}
	}()
}

// settingsLineMax bounds one line from the settings window: a change holds
// at most a profile's prompt.
const settingsLineMax = 1 << 20

// serveSettings answers the settings window until it closes its stdout (r):
// first with the settings as they are, then each request with the settings
// after it. edit runs on the record loop, which takes it from edits; the
// reply is written here, so a window that stops reading never holds up a
// recording. A test runs on its own goroutine, neither on the record loop
// nor in this loop: a command can take seconds, and the window's changes
// are answered meanwhile. A test does not hold the recorder, but a test on
// the local provider shares the llama model with dictation: a recording that
// ends during it waits for the test's generation before its own rewrite
// (posttranscribe.Try keeps that generation short). Lines that are not
// requests are other output, and skipped. It returns why it stopped reading
// r: nil at EOF, else the read error (a line over settingsLineMax).
func serveSettings(r io.Reader, w io.Writer, initial config.Settings, edits chan<- func(), edit func(settings.Change) (config.Settings, error), test func(settings.Test) settings.TestResult) error {
	var encMu sync.Mutex // a test answers from its own goroutine
	enc := json.NewEncoder(w)
	reply := func(rep settings.Reply) {
		encMu.Lock()
		defer encMu.Unlock()
		enc.Encode(rep)
	}
	reply(settings.Reply{Settings: initial})
	// The active global shortcut would intercept the same keys in the
	// recorder. Restore it even if the window exits during capture.
	paused := false
	defer func() {
		if paused {
			edits <- func() {
				if err := settingsHotkey.Register(); err != nil {
					log.Errorf("restore shortcut: %v", err)
				}
			}
		}
	}()
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, settingsLineMax)
	for sc.Scan() {
		var req settings.Request
		if json.Unmarshal(sc.Bytes(), &req) != nil || req.ID == 0 {
			continue
		}
		if req.Test != nil {
			go func() {
				res := test(*req.Test)
				reply(settings.Reply{ID: req.ID, Test: &res})
			}()
			continue
		}
		if req.ShortcutCapture != nil && *req.ShortcutCapture && isRecording.Load() {
			reply(settings.Reply{ID: req.ID, Settings: windowSettings(config.Get()), Err: "Finish dictation before recording a shortcut."})
			continue
		}
		done := make(chan settings.Reply, 1)
		edits <- func() {
			if capture := req.ShortcutCapture; capture != nil {
				rep := settings.Reply{ID: req.ID, Settings: windowSettings(config.Get())}
				if *capture && !paused {
					settingsHotkey.Unregister()
					paused = true
				} else if !*capture && paused {
					if err := settingsHotkey.Register(); err != nil {
						rep.Err = "Could not restore the shortcut. Choose another shortcut."
					} else {
						paused = false
					}
				}
				done <- rep
				return
			}
			s, err := edit(req.Change)
			rep := settings.Reply{ID: req.ID, Settings: windowSettings(s)}
			if err != nil {
				log.Warnf("settings: %v", err)
				rep.Err = err.Error()
			}
			done <- rep
		}
		reply(<-done)
	}
	return sc.Err()
}

// testPost runs the settings window's Test in zee, on zee's post-processing
// state: a local model zee holds is used as it is, not loaded a second time
// in the window. Afterwards it frees what the settings do not use, as a
// recording does after its rewrite.
func testPost(t settings.Test) settings.TestResult {
	r := settings.RunTest(config.Get().PostTranscribe, config.GetHints(), t)
	posttranscribe.Release(config.Get().PostTranscribe)
	return r
}

// flagPins are the settings zee's command line set for this run, by their
// config.json name, with the flag's value ("language": "tr"). They run as
// the flag set them and are never saved (keepFlags); the settings window
// gets them as -pin name=value and shows them locked.
var flagPins = map[string]string{}

func canSwitchTo(p transcriber.ProviderInfo, id string) bool {
	status := p.Status(id)
	return status.Ready || (p.Local && status.Downloadable)
}

// A model-only flag naming a local pack also selects its provider. Never
// forward that ID or the associated recording to a saved cloud provider.
func pinLocalModel(pins map[string]string) error {
	id := pins["model"]
	m, ok := localmodel.ByID(id)
	if id == localmodel.IDTinyASR || id == "tinyasr-tr" {
		m.Engine = localmodel.EngineTinyASR // also guard untagged builds
	} else if !ok || m.Engine == localmodel.EngineLlama {
		return nil
	}
	if p, explicit := pins["provider"]; explicit && p != m.Engine {
		return fmt.Errorf("model %q requires provider %q", id, m.Engine)
	}
	pins["provider"] = m.Engine
	return nil
}

func canonicalModel(s *config.Settings) {
	if m, ok := localmodel.ByID(s.Model); ok && m.Engine == s.Provider {
		s.Model = m.ID
	}
}

// keepFlags sets s, the settings zee runs, to the pinned values. Only the
// running copy goes through it, never the settings saved, so a flag value
// never reaches config.json.
func keepFlags(s *config.Settings, pins map[string]string) {
	if provider, pinned := pins["provider"]; pinned && provider != s.Provider {
		s.Model = "" // the saved model belongs to another provider
	}
	for k, v := range pins {
		switch k {
		case "language":
			s.Language, s.TinyASRLanguage = v, v
		case "device":
			s.Device = v
		case "auto_paste":
			s.AutoPaste = v == "true"
		case "save_recordings":
			s.SaveRecordings = v == "true"
		case "provider":
			s.Provider = v
		case "model":
			s.Model = v
		}
	}
	canonicalModel(s)
}

// settingsStderrMax bounds the zee-settings stderr that openSettings keeps.
const settingsStderrMax = 2 << 10

// tailWriter keeps the last max bytes written to it.
type tailWriter struct {
	max int
	buf []byte
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	if over := len(w.buf) - w.max; over > 0 {
		w.buf = w.buf[over:]
	}
	return len(p), nil
}

// afterRecordCycle, when non-nil, is called by recordSessions at the end of each
// record+transcribe cycle. Test-only hook (lets the harness know a cycle ended).
var afterRecordCycle func()

// busyAlert ensures at most one "busy" dialog is open at a time: a second denial
// while it's showing only beeps, so rapid taps can't stack modal dialogs.
var busyAlert atomic.Bool

// denyBusy is the denial itself — beep, one dialog, one log line — split out so
// tryStartSession can claim the cycle atomically and still deny identically.
func denyBusy(warning string) {
	// Log every denial. Without this a dialog that appears without the user
	// touching anything is untraceable: the alert names the action but nothing
	// records which caller fired it or what the engine state was.
	log.Warnf("denied (recording=true transcribing=%v): %s", isTranscribing.Load(), warning)
	audio.PlayDenied()
	if busyAlert.CompareAndSwap(false, true) {
		go func() {
			alert.Warn(warning)
			busyAlert.Store(false)
		}()
	}
}

// tryStartSession enqueues a fresh recording session unless a cycle is already
// active (recording OR still transcribing) — in which case denyBusy denies it.
// Returns the session it started, nil when it denied.
// The hotkey and the tray "Start Recording" button both funnel through here, so
// neither can queue an unattended recording that fires the instant inference ends.
func tryStartSession(sessions chan<- recSession) *recSession {
	// Claiming the cycle IS the guard: a plain check-then-send is not atomic
	// (isRecording only went true once recordSessions picked the session up), so
	// a hotkey press and a tray click landing together could both pass and both
	// enqueue — the second firing unattended the moment the first cycle ended.
	// recordSessions clears the flag at cycle end exactly as before.
	if !isRecording.CompareAndSwap(false, true) {
		denyBusy("Already recording or transcribing.")
		return nil
	}
	// Prefetch a local model's weights while the user speaks: if macOS
	// compressed them during an idle spell, the decompression overlaps the
	// recording instead of following the release. Cheap on a warm model and
	// never blocks an inference.
	configMu.Lock()
	tr := activeTranscriber
	configMu.Unlock()
	if t, ok := tr.(transcriber.Toucher); ok {
		go t.Touch()
	}
	audio.PlayStart() // reflexive: sound the press now, not after the record loop spins up (playOne is non-blocking)
	sess := recSession{Stop: resetStop(), SilenceClose: &atomic.Bool{}, PressedAt: time.Now(), Ended: make(chan struct{})}
	sessions <- sess
	return &sess
}

// recordSessions is the core record→transcribe loop, shared by the live app and
// tests. Between cycles it also runs the settings window's edits. isRecording stays true for the WHOLE cycle — recording AND inference —
// so listenHotkey blocks a new recording while a transcription is still running
// (handleRecording returns a `done` channel that closes when inference ends).
//
// getCapture is called fresh each iteration (not captured once) so a device
// hot-swap — e.g. the mic being unplugged and the monitor switching to system
// default — is picked up on the next recording instead of reusing a stale,
// now-invalid device.
func recordSessions(getCapture func() audio.CaptureDevice, sessions <-chan recSession, edits <-chan func()) {
	for {
		select {
		case sess, ok := <-sessions:
			if !ok {
				return
			}
			runSession(getCapture, sess)
		case edit := <-edits:
			// The edit claims the cycle the way a press does, so a press
			// during it is denied rather than starting a session on a
			// transcriber or capture device being closed. A press that
			// claimed it first has its session on the way: it runs first.
			for !isRecording.CompareAndSwap(false, true) {
				sess, ok := <-sessions
				if !ok {
					return
				}
				runSession(getCapture, sess)
			}
			edit()
			isRecording.Store(false)
		}
	}
}

// runSession runs one record cycle: recording, then inference.
func runSession(getCapture func() audio.CaptureDevice, sess recSession) {
	capture := getCapture()
	log.Info("recording_start")
	log.Info("recording_device: " + capture.DeviceName())
	isRecording.Store(true) // already set when the session came from tryStartSession
	tray.SetRecording(true)
	// The active post-transcribe pill, top-right: nothing for None, the profile
	// name in its colour when fixed, or a quiet "auto" when Auto (swapped to the
	// resolved profile once PostTranscribing begins).
	var auto bool
	sess.Post, auto = recordingPost()
	if auto {
		overlay.SetTag(posttranscribe.Auto, autoTagColor)
	} else {
		overlay.SetTag(sess.Post.Active, tagColor(sess.Post.Active))
	}
	overlay.SetMode("")
	overlay.Show() // every path — hotkey, toggle, tray — funnels through here

	done, err := handleRecording(capture, sess)
	close(sess.Ended)
	if err != nil {
		log.Errorf("recording error: %v", err)
		tray.SetError(err.Error())
	}
	if done != nil {
		isTranscribing.Store(true)
		overlay.SetState(overlay.Transcribing)
		<-done // hold isRecording too — blocks re-record
		isTranscribing.Store(false)
	}
	isRecording.Store(false)
	tray.SetRecording(false)
	overlay.Hide() // one exit for the whole cycle: record, then inference
	if afterRecordCycle != nil {
		afterRecordCycle()
	}
}

func listenHotkey(hk hotkey.Hotkey, longPress time.Duration, sessions chan<- recSession) {
	for {
		<-hk.Keydown()
		if isRecording.Load() {
			<-hk.Keyup()
			log.HotkeyPress(0, "denied")
			if isTranscribing.Load() {
				audio.PlayDenied() // ignored: transcription still in progress
			} else {
				requestStop()
			}
			continue
		}
		sess := tryStartSession(sessions)
		if sess == nil {
			log.HotkeyPress(0, "denied")
			<-hk.Keyup() // denied (a cycle began between the guard above and here)
			continue
		}
		// Shared press semantics (hold vs toggle) — see hotkey.WaitStop. Toggle
		// mode arms silence auto-close the moment it is entered.
		downToUp, toggled := hotkey.WaitStop(hk, longPress, sess.Ended, func() { sess.SilenceClose.Store(true) })
		mode := "hold"
		if toggled {
			mode = "toggle"
		}
		log.HotkeyPress(float64(downToUp.Milliseconds()), mode)
		// A recording that already ended needs no stop — and stopCh may belong
		// to a newer session by now.
		select {
		case <-sess.Ended:
		default:
			requestStop()
		}
	}
}

// deviceAction is what a change in the attached-device list means for the
// capture device.
type deviceAction int

const (
	keepDevice        deviceAction = iota
	switchToDefault                // the selected mic vanished
	switchToPreferred              // the user's preferred mic (re)appeared
)

// deviceChangeAction decides how the capture device should react to the
// current device list: switch away when the selected mic is gone, switch (back)
// to the preferred one when it is attached while we're on the system default —
// including the first time it appears after starting without it.
func deviceChangeAction(names []string, selected, preferred string) deviceAction {
	if selected != "" && !slices.Contains(names, selected) {
		return switchToDefault
	}
	if selected == "" && preferred != "" && slices.Contains(names, preferred) {
		return switchToPreferred
	}
	return keepDevice
}

func switchDeviceByName(ctx audio.Context, captureConfig audio.CaptureConfig, captureDevice *audio.CaptureDevice, selectedDevice **audio.DeviceInfo, name string) {
	devices, err := ctx.Devices()
	if err != nil {
		log.Warnf("device enumeration failed: %v", err)
		return
	}
	for i := range devices {
		if devices[i].Name == name {
			applyDeviceSwitch(ctx, captureConfig, captureDevice, selectedDevice, &devices[i])
			return
		}
	}
	log.Warnf("device not found: %s", name)
}

func applyDeviceSwitch(ctx audio.Context, captureConfig audio.CaptureConfig, captureDevice *audio.CaptureDevice, selectedDevice **audio.DeviceInfo, newDevice *audio.DeviceInfo) {
	name := "system default"
	if newDevice != nil {
		name = newDevice.Name
	}
	log.Info("device_switch: " + name)
	captureMu.Lock()
	defer captureMu.Unlock()
	(*captureDevice).Close()
	newCapture, err := ctx.NewCapture(newDevice, captureConfig)
	if err != nil {
		log.Errorf("capture device reinit error: %v", err)
		return
	}
	*captureDevice = newCapture
	*selectedDevice = newDevice
}

// ensureAutoPasteAccessibility requests the one permission needed by
// auto-paste and watches for the asynchronous System Settings grant. It never
// changes the saved auto-paste preference: a grant makes the next recording
// paste normally, while a timeout leaves the preference intact for a later
// grant or app restart.
func ensureAutoPasteAccessibility() {
	if permissions.HasAccessibility() || !accessibilityPoll.CompareAndSwap(false, true) {
		return
	}
	hint := "Enable your terminal app."
	if config.IsAppBundle() {
		hint = "Enable Zee or use + to select it from Applications."
	}
	alert.Warn("Auto-paste needs permission to control other apps.\n\nOpen System Settings → Privacy & Security → " + permissions.AccessibilityPane() + ". " + hint)
	permissions.RequestAccessibility()
	permissions.OpenAccessibilitySettings()

	go func() {
		defer accessibilityPoll.Store(false)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		timeout := time.NewTimer(time.Minute)
		defer timeout.Stop()
		for {
			select {
			case <-ticker.C:
				if permissions.HasAccessibility() {
					log.Info("Accessibility permission granted; auto-paste is ready")
					return
				}
			case <-timeout.C:
				log.Warn("Accessibility permission not granted; auto-paste remains unavailable")
				tray.SetError("Auto-paste is waiting for Accessibility permission")
				return
			}
		}
	}()
}

func handleRecording(capture audio.CaptureDevice, sess recSession) (<-chan struct{}, error) {
	clip.CancelRestore()

	post := sess.Post
	configMu.Lock()
	cfg := recordingConfig{
		tr:        activeTranscriber,
		stream:    streamEnabled,
		format:    activeFormat,
		lang:      activeTranscriber.GetLanguage(),
		hints:     config.GetHints(),
		autoPaste: autoPaste,
		post:      post,
		tailWait:  time.Duration(config.Get().TailWaitMs) * time.Millisecond,
	}
	configMu.Unlock()

	if cfg.post.Active != "" {
		go posttranscribe.Warm(cfg.post)
	}
	if cfg.autoPaste && !permissions.HasAccessibility() {
		cfg.autoPaste = false
		tray.SetError("Auto-paste is waiting for Accessibility permission")
	}

	tSess, err := cfg.tr.NewSession(context.Background(), transcriber.SessionConfig{
		Stream:   cfg.stream,
		Format:   cfg.format,
		Language: cfg.lang,
		Hints:    cfg.hints,
	})
	if err != nil {
		return nil, err
	}

	// Save the clipboard before the first overwrite so it can be restored
	// after the paste — but never during the press: atotto's Read forks
	// pbpaste, and fork freezes every thread for O(resident memory) while the
	// kernel clones the page tables (~0.5s with a local model loaded), which
	// delays keyup delivery and misreads a quick tap as a hold. Saved lazily
	// instead: at the first streamed paste, or once recording has ended.
	clipCh := make(chan clipSave, 1)
	var clipOnce sync.Once
	saveClip := func() {
		clipOnce.Do(func() {
			t := time.Now()
			prev := clip.SaveCurrent()
			clipCh <- clipSave{prev: prev, saveMs: float64(time.Since(t).Microseconds()) / 1000}
		})
	}

	updatesDone := make(chan struct{})
	go func() {
		defer close(updatesDone)
		var prev string
		for text := range tSess.Updates() {
			// With post-transcribe on, the rewritten text is pasted once at
			// the end instead of the raw text streaming in.
			if cfg.autoPaste && cfg.post.Active == "" && len(text) > len(prev) {
				saveClip()
				clip.PasteText(text[len(prev):])
			}
			prev = text
		}
	}()

	rec, err := newRecordingSession(capture, sess.Stop, tSess, sess.SilenceClose, cfg.tailWait)
	if err != nil {
		tSess.Close()
		return nil, err
	}
	if err := rec.Start(); err != nil {
		tSess.Close()
		return nil, err
	}
	// Reflex latency: press → mic live. Logged with the transcription metrics
	// (next to rss_mb) so a stall here — a fork or lock on the record-start path,
	// which scales with resident memory and makes quick taps misfire — is visible
	// in the field and correlatable with model size.
	if !sess.PressedAt.IsZero() {
		cfg.pressToRecordMs = float64(time.Since(sess.PressedAt).Milliseconds())
	}
	rec.Wait()
	cfg.releasedAt = rec.ReleasedAt()
	cfg.micStopMs = rec.micStopMs

	if rec.totalFrames < uint64(encoder.SampleRate/10) {
		tSess.Close()
		return nil, nil
	}
	if cfg.autoPaste {
		go saveClip() // keys are up now; the pbpaste fork can't distort the press
	}

	recDur := time.Duration(float64(rec.totalFrames) / float64(encoder.SampleRate) * float64(time.Second))
	done := make(chan struct{})
	go func() {
		finishTranscription(tSess, clipCh, updatesDone, rec.autoClosed.Load(), recDur, cfg)
		close(done)
	}()
	return done, nil
}

func finishTranscription(sess transcriber.Session, clipCh chan clipSave, updatesDone <-chan struct{}, skipPaste bool, recDur time.Duration, cfg recordingConfig) {
	result, closeErr := sess.Close()
	<-updatesDone

	var clipPrev string
	var lat log.LatencyBreakdown
	if cfg.autoPaste {
		t := time.Now()
		cs := <-clipCh
		clipPrev = cs.prev
		lat.ClipSaveMs = cs.saveMs
		lat.ClipWaitMs = float64(time.Since(t).Microseconds()) / 1000
	}

	if closeErr != nil {
		log.Errorf("transcription error: %v", closeErr)
		tray.SetError(closeErr.Error())
		// Auto-save the failed recording so it can be recovered/retried, and
		// tell the user what actually happened — an error alert, not the
		// manual save's "Saved to" notice.
		if len(result.AudioData) > 0 {
			setLastRecording(result, cfg, closeErr.Error())
			// Persist synchronously — an immediate quit after the failure must
			// not lose the recording; only the dialog is fire-and-forget.
			msg := "Transcription failed:\n" + closeErr.Error()
			if cerr := config.CredentialsError(); cerr != nil {
				// No key was sent at all: the provider's "invalid api key" is a
				// symptom of the unreadable file, so lead with the real cause.
				msg = "Transcription failed — credentials could not be read, so no API key was sent.\n\n" +
					cerr.Error() + "\n\nFix it from the menu bar: Settings… → API keys.\n\n" + closeErr.Error()
			}
			if dir, err := persistLastRecording(); err == nil {
				msg += "\n\nRecording saved to:\n" + dir
				pruneFailedSamples()
			}
			go alert.Error(msg)
		}
	}

	// text is what the user gets; result.Text stays the raw transcript, which
	// the logs and saved recordings keep as the ASR output.
	text := result.Text
	var post log.PostTranscript
	if closeErr == nil && result.HasText && !result.NoSpeech && cfg.post.Active != "" {
		postCfg := resolvePostAtRelease(cfg.post)
		if postCfg.Active != "" {
			if cfg.post.Active == posttranscribe.Auto {
				overlay.SetTag(postCfg.Active, tagColor(postCfg.Active))
			}
			post = log.PostTranscript{Profile: postCfg.Active, Provider: posttranscribe.Provider(postCfg), Model: posttranscribe.Model(postCfg)}
			t := time.Now()
			overlay.SetState(overlay.PostTranscribing)
			out, err := posttranscribe.Rewrite(postCfg, cfg.hints, result.Lang, text)
			lat.PostTranscribeMs = float64(time.Since(t).Microseconds()) / 1000
			if err != nil {
				log.Warnf("post_transcribe: %v", err)
				tray.SetError("Post-transcribe failed, used the raw transcript: " + err.Error())
				post.Error = err.Error()
			} else {
				log.Info(fmt.Sprintf("post_transcribe: profile=%s provider=%s model=%s ms=%.0f",
					post.Profile, post.Provider, post.Model, lat.PostTranscribeMs))
				text = out
				post.Text = out
			}
		}
		// cfg.post is the config this recording started with: if the user
		// has moved off it since, free what Warm or Rewrite may have loaded.
		posttranscribe.Release(config.Get().PostTranscribe)
	}

	pasted := cfg.autoPaste && pasteAtEnd(cfg, result.HasText, closeErr, skipPaste)
	if pasted {
		lat.PasteCopyMs, lat.PasteKeyMs = clip.PasteText(text)
	}

	// The text is delivered by here on both paths — streamed pastes were joined
	// at updatesDone above, the batch paste just happened — so this is the end of
	// the wait the user perceives, whether it ended in a paste or in text they
	// still have to hit Cmd+V for.
	if closeErr == nil && result.HasText && !cfg.releasedAt.IsZero() {
		lat.TailWaitMs = float64(cfg.tailWait.Milliseconds())
		lat.MicStopMs = cfg.micStopMs
		if result.Batch != nil {
			lat.ConvertMs = result.Batch.ConvertMs
			lat.InferenceMs = result.Batch.InferenceMs
		}
		log.ReleaseToText(float64(time.Since(cfg.releasedAt).Microseconds())/1000, lat)
	}

	if cfg.autoPaste && (!skipPaste || pasted) {
		clip.ScheduleRestore(clipPrev)
	}

	if closeErr != nil {
		if heldBack(cfg) && result.HasText {
			clip.SetLastText(text) // the raw text, kept for Copy Last
		}
		return
	}

	if result.RateLimit != "" && result.RateLimit != "?/?" {
		log.Info("rate_limit: " + result.RateLimit)
	}

	if result.NoSpeech {
		log.Info("no_speech")
	}

	if result.Batch != nil {
		bs := result.Batch
		m := log.Metrics{
			AudioLengthS:     bs.AudioLengthS,
			RawSizeKB:        bs.RawSizeKB,
			CompressedSizeKB: bs.CompressedSizeKB,
			CompressionPct:   bs.CompressionPct,
			EncodeTimeMs:     bs.EncodeTimeMs,
			DNSTimeMs:        bs.DNSTimeMs,
			TLSTimeMs:        bs.TLSTimeMs,
			TTFBMs:           bs.TTFBMs,
			TotalTimeMs:      bs.TotalTimeMs,
			ProcessRSSMB:     result.ProcessRSSMB,
			InferenceMs:      bs.InferenceMs,
			PressToRecordMs:  cfg.pressToRecordMs,
		}
		transcriptionsMu.Lock()
		transcriptionCount++
		transcriptionsMu.Unlock()
		log.TranscriptionMetrics(m, cfg.format, cfg.format, cfg.tr.Name(), bs.ConnReused, bs.TLSProtocol)
		log.Confidence(bs.Confidence)
	}

	if result.Stream != nil {
		ss := result.Stream
		log.StreamMetrics(log.StreamMetricsData{
			Provider:     cfg.tr.Name(),
			ConnectMs:    ss.ConnectMs,
			FinalizeMs:   ss.FinalizeMs,
			TotalMs:      ss.TotalMs,
			AudioS:       ss.AudioS,
			SentChunks:   ss.SentChunks,
			SentKB:       ss.SentKB,
			RecvMessages: ss.RecvMessages,
			RecvFinal:    ss.RecvFinal,
			CommitEvents: ss.CommitEvents,
			ProcessRSSMB: result.ProcessRSSMB,
		})
	}

	if !result.NoSpeech {
		clip.SetLastText(text)
		log.Transcription(log.Recording{
			Text:      result.Text,
			Audio:     result.AudioData,
			AudioExt:  result.AudioFormat,
			Provider:  cfg.tr.Name(),
			Model:     cfg.tr.GetModel(),
			Lang:      cfg.lang,
			DurationS: recDur.Seconds(),
			Post:      post,
		})
		var totalMs float64
		if result.Batch != nil {
			totalMs = result.Batch.TotalTimeMs
		} else if result.Stream != nil {
			totalMs = result.Stream.TotalMs
		}
		tray.SetLastRecording(recDur, totalMs)
	}

	setLastRecording(result, cfg, "")
}

// loadConfig loads config.json at startup and normalizes it. A file that
// does not load runs on the defaults and is not saved over — config skips
// every save, from here or any later setting change, until the user fixes the
// file and starts zee again.
func loadConfig() config.Settings {
	if err := config.Load(); err != nil {
		log.Warnf("settings: %v", err)
		return config.Get()
	}
	return normalizePost()
}

// normalizePost brings config.json's post_transcribe block to its current
// form — the default profiles the first time, the earlier prompts/colors maps
// folded in, a palette colour for each profile — saves it if that changed
// anything, and returns the settings.
func normalizePost() config.Settings {
	s := config.Get()
	var changed bool
	s.PostTranscribe, changed = posttranscribe.Normalize(s.PostTranscribe)
	if settings.Recolor(&s) || changed {
		config.Update(func(c *config.Settings) { *c = s })
	}
	return config.Get()
}

// autoTagColor is the quiet grey colour for the top-right "auto" pill while
// recording and transcribing; once a profile runs, it swaps to that profile's
// own tag colour.
const autoTagColor = "#9E9EA6"

// frontmost is focus.Frontmost, a variable so tests can name the app.
var frontmost = focus.Frontmost

// recordingPost is the post-transcribe config a recording starts with. With
// Auto it stays "auto" until release (resolvePostAtRelease) so switching apps
// mid-recording targets the window that actually receives the paste. An unknown
// profile name acts as None; config.json keeps the name.
func recordingPost() (pt config.PostTranscribe, auto bool) {
	pt, _ = posttranscribe.Resolve(config.Get().PostTranscribe)
	return pt, pt.Active == posttranscribe.Auto
}

// resolvePostAtRelease resolves Auto against the currently focused app right
// before post-transcribe runs, so the profile matches the window that receives
// the paste. A fixed profile or None is returned unchanged.
func resolvePostAtRelease(pt config.PostTranscribe) config.PostTranscribe {
	if pt.Active != posttranscribe.Auto {
		return pt
	}
	app := frontmost()
	pt = posttranscribe.ForApp(pt, app.Name, app.BundleID)
	log.Info(fmt.Sprintf("post_transcribe: auto app=%q profile=%s", app.String(), cmp.Or(pt.Active, "none")))
	return pt
}

// heldBack reports whether a recording's text is pasted once at the end
// instead of streaming in: a streaming session with a post-transcribe profile.
func heldBack(cfg recordingConfig) bool { return cfg.stream && cfg.post.Active != "" }

// pasteAtEnd reports whether finishTranscription pastes the text. A batch
// session pastes a clean result unless silence auto-closed the recording. A
// held-back stream pastes whatever text it has even after a session error (the
// raw text: Close still returns what was committed) or an auto-close, since
// without a profile that text would have been pasted live. A live stream has
// pasted already.
func pasteAtEnd(cfg recordingConfig, hasText bool, closeErr error, autoClosed bool) bool {
	if !hasText {
		return false
	}
	if heldBack(cfg) {
		return true
	}
	return !cfg.stream && closeErr == nil && !autoClosed
}

// tagColor returns the overlay tag colour of post-transcribe profile name (""
// for none). A profile gets a random palette colour the first time it is used,
// saved so it keeps it from then on and the user can change it in config.json;
// config.json is not touched for profiles nobody uses.
func tagColor(name string) string {
	if name == "" {
		return ""
	}
	if c := config.Get().PostTranscribe.Profiles[name].Color; c != "" {
		return c
	}
	var color string
	config.Update(func(s *config.Settings) { color = setTagColor(s, name) })
	return color
}

// setTagColor gives profile name a palette colour in s unless it has one, and
// returns its colour ("" for none). It runs inside config.Update, so a pick
// and its first colour are one config.json write.
func setTagColor(s *config.Settings, name string) string {
	if name == "" {
		return ""
	}
	c := &s.PostTranscribe
	p, ok := c.Profiles[name]
	if !ok || p.Color != "" {
		return p.Color
	}
	var used []string
	for _, q := range c.Profiles {
		used = append(used, q.Color)
	}
	p.Color = overlay.PickTagColor(used)
	// Copy, then write: config.Get hands out this same map, and a reader
	// holding it must never see it change.
	c.Profiles = maps.Clone(c.Profiles)
	c.Profiles[name] = p
	return p.Color
}

// setLastRecording stashes the just-finished recording (audio + metadata) so the
// tray "Save Last Recording" button and the auto-save-on-error path can persist
// it. errStr is the transcription error, if any ("" on success).
func setLastRecording(result transcriber.SessionResult, cfg recordingConfig, errStr string) {
	if len(result.AudioData) == 0 {
		return
	}
	lastRecMu.Lock()
	lastRec = &savedRecording{
		AudioData:   result.AudioData,
		AudioFormat: result.AudioFormat,
		Text:        result.Text,
		Provider:    cfg.tr.Name(),
		Model:       cfg.tr.GetModel(),
		Timestamp:   time.Now(),
		Err:         errStr,
	}
	lastRecMu.Unlock()
}

// saveLastRecording is the tray "Save Last Recording" button: persist + a
// success notice. The auto-save-on-error path uses persistLastRecording
// directly and shows its own error alert instead.
func saveLastRecording() {
	dir, err := persistLastRecording()
	if err != nil {
		alert.Warn(err.Error())
		return
	}
	alert.Info("Saved to " + dir)
}

// persistLastRecording writes the stashed last recording (audio + info.json)
// to a timestamped folder under samples/ and returns that folder.
func persistLastRecording() (string, error) {
	lastRecMu.Lock()
	rec := lastRec
	lastRecMu.Unlock()

	if rec == nil {
		return "", fmt.Errorf("no recording to save")
	}

	ts := rec.Timestamp.Format("2006-01-02T15-04-05")
	dir := filepath.Join(config.Dir(), "samples", ts)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("save failed: %w", err)
	}

	ext := rec.AudioFormat
	if err := os.WriteFile(filepath.Join(dir, "audio."+ext), rec.AudioData, 0644); err != nil {
		return "", fmt.Errorf("save failed: %w", err)
	}

	info, _ := json.Marshal(map[string]string{
		"provider":  rec.Provider,
		"model":     rec.Model,
		"format":    rec.AudioFormat,
		"text":      rec.Text,
		"error":     rec.Err,
		"timestamp": rec.Timestamp.Format(time.RFC3339),
	})
	os.WriteFile(filepath.Join(dir, "info.json"), info, 0644)

	return dir, nil
}

// maxFailedSamples caps how many auto-saved failed recordings are kept. A user
// dictating all day against a revoked key would otherwise fill the disk with
// WAVs nobody asked for (a minute of audio is ~2 MB).
const maxFailedSamples = 20

// pruneFailedSamples deletes the oldest auto-saved failures beyond the cap.
// Only failures: a sample whose info.json records no error was saved
// deliberately from the tray (it may be someone's benchmark corpus) and is
// never touched. Directory names are sortable timestamps, so "oldest" is just
// lexical order.
func pruneFailedSamples() {
	entries, err := os.ReadDir(filepath.Join(config.Dir(), "samples"))
	if err != nil {
		return
	}
	var failed []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(config.Dir(), "samples", e.Name())
		data, err := os.ReadFile(filepath.Join(dir, "info.json"))
		if err != nil {
			continue // no metadata: not ours to judge, leave it
		}
		var info struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &info) == nil && info.Error != "" {
			failed = append(failed, dir)
		}
	}
	if len(failed) <= maxFailedSamples {
		return
	}
	slices.Sort(failed)
	for _, dir := range failed[:len(failed)-maxFailedSamples] {
		if err := os.RemoveAll(dir); err == nil {
			log.Info("pruned failed sample " + filepath.Base(dir))
		}
	}
}

// directTranscriber transcribes encoded audio bytes in one call. Every provider
// implements it — cloud providers POST the bytes; Parakeet decodes WAV → PCM and
// runs a local batch inference — so the file path has a single shape.
type directTranscriber interface {
	Transcribe(audio []byte, format, lang, hints string) (*transcriber.Result, error)
}

// providerByName finds a registered provider by its Name.
func providerByName(name string) (transcriber.ProviderInfo, bool) {
	for _, p := range transcriber.Providers() {
		if p.Name == name {
			return p, true
		}
	}
	return transcriber.ProviderInfo{}, false
}

// runTranscribeFiles transcribes one or more files with the already-loaded
// engine — the model is loaded once at startup and reused across files — and
// prints one transcript per line, in input order.
func runTranscribeFiles(files []string) {
	for _, f := range files {
		text, err := transcribeFile(f)
		if err != nil {
			fatal("%s: %v", f, err)
		}
		fmt.Println(text)
	}
}

func transcribeFile(audioFile string) (string, error) {
	data, err := os.ReadFile(audioFile)
	if err != nil {
		return "", err
	}

	ext := filepath.Ext(audioFile)
	var format string
	switch ext {
	case ".flac":
		format = "flac"
	case ".wav":
		format = "wav"
	case ".mp3":
		format = "mp3"
	default:
		return "", fmt.Errorf("unsupported audio format %q", ext)
	}

	dt, ok := activeTranscriber.(directTranscriber)
	if !ok {
		return "", fmt.Errorf("provider %q cannot transcribe files", activeTranscriber.Name())
	}
	result, err := dt.Transcribe(data, format, activeTranscriber.GetLanguage(), config.GetHints())
	if err != nil {
		return "", err
	}
	return result.Text, nil
}

func runBenchmark(wavFile string, runs int) {
	fmt.Printf("Benchmark: %s (%d runs)\n", wavFile, runs)

	for i := 1; i <= runs; i++ {
		fmt.Printf("=== Run %d ===\n", i)

		sess, err := activeTranscriber.NewSession(context.Background(), transcriber.SessionConfig{
			Format:   activeFormat,
			Language: activeTranscriber.GetLanguage(),
		})
		if err != nil {
			fmt.Printf("Error creating session: %v\n", err)
			return
		}

		data, err := os.ReadFile(wavFile)
		if err != nil {
			fmt.Printf("Error reading file: %v\n", err)
			return
		}
		if len(data) < audio.WAVHeaderSize {
			fmt.Println("Error: invalid WAV file")
			return
		}

		audioData := data[audio.WAVHeaderSize:]
		audioDuration := float64(len(audioData)/2) / float64(encoder.SampleRate)
		fmt.Printf("Simulating %.1fs recording...\n", audioDuration)

		sess.Feed(audioData)
		result, err := sess.Close()
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			return
		}

		displayText := result.Text
		if result.NoSpeech {
			displayText = "(no speech detected)"
		}
		fmt.Printf("Text: %s\n", displayText)
		for _, line := range result.Metrics {
			fmt.Printf("  %s\n", line)
		}
		fmt.Println()

		if i < runs {
			time.Sleep(500 * time.Millisecond)
		}
	}
}
