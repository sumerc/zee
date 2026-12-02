package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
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
	"zee/log"
	"zee/login"
	"zee/overlay"
	"zee/permissions"
	"zee/posttranscribe"
	"zee/setup"
	"zee/shutdown"
	"zee/transcriber"
	"zee/tray"
	"zee/update"
)

var version = "dev"

func fatal(msg string, args ...any) {
	s := fmt.Sprintf(msg, args...)
	fmt.Fprintln(os.Stderr, s)
	alert.Error(s)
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

func trayModelState(s transcriber.ModelStatus) tray.ModelState {
	switch {
	case s.Ready:
		return tray.ModelReady
	case s.Downloadable:
		return tray.ModelNeedsDownload
	default:
		return tray.ModelUnavailable
	}
}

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
// preferredDevice, which the device-monitor goroutine and the tray device
// callback hot-swap on connect/disconnect while recordSessions reads the capture
// device for each new recording.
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

func gracefulShutdown() {
	shutdownOnce.Do(func() {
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

// runUpdate is the `zee update` verb: check, download+verify+swap, then hand
// off to setup. It returns the process exit code.
func runUpdate() int {
	if version == "dev" {
		fmt.Println("Dev build — cannot check for updates.")
		return 0
	}
	fmt.Printf("zee %s — checking for updates...\n", version)
	rel, err := update.CheckLatest(version)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return 1
	}
	if rel == nil {
		fmt.Println("Already up to date.")
		return 0
	}
	fmt.Printf("Updating %s → %s...\n", version, rel.Version)
	app, err := update.Install(*rel)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return 1
	}
	// The swap changed the (ad-hoc) code signature, so macOS dropped the TCC
	// grants — setup re-grants and re-verifies as the new binary. Its exit code
	// is the update's: an updated app that can't hear is not a successful update.
	fmt.Println("Update installed. macOS resets permissions when the app changes — running setup to restore them.")
	code, err := setup.SpawnSetupAt(app)
	if err != nil {
		fmt.Printf("Zee %s is installed, but setup could not start: %v\n", rel.Version, err)
		fmt.Printf("Run it manually: %s/Contents/MacOS/zee setup\n", app)
		return 1
	}
	return code
}

func run() {
	// Bare subcommands, parsed before the flag set (like git/go verbs). The
	// -setup flag below stays as an alias so install.sh and older docs keep
	// working.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "setup":
			os.Exit(setup.Run())
		case "doctor":
			os.Exit(setup.Doctor())
		case "update":
			os.Exit(runUpdate())
		}
	}

	benchmarkFile := flag.String("benchmark", "", "Run benchmark with WAV file instead of live recording")
	benchmarkRuns := flag.Int("runs", 3, "Number of benchmark iterations")
	autoPasteFlag := flag.Bool("autopaste", true, "Auto-paste to focused window after transcription")
	setupFlag := flag.Bool("setup", false, "Run the interactive setup wizard (provider, key, device, permissions, hotkey) and exit")
	deviceFlag := flag.String("device", "", "Use named microphone device")
	formatFlag := flag.String("format", "mp3@16", "Audio format: mp3@16, mp3@64, or flac")
	versionFlag := flag.Bool("version", false, "Print version and exit")
	debugTranscribeFlag := flag.Bool("debug-transcribe", false, "Log transcriptions and save each clip's audio + transcript under <logdir>/recordings")
	langFlag := flag.String("lang", "en", "Language code for transcription (e.g., en, es, fr). Empty = auto-detect")
	logPathFlag := flag.String("logpath", "", "log directory path (default: OS-specific location, use ./ for current dir)")
	testFlag := flag.Bool("test", false, "Test mode (headless, stdin-driven)")
	hintsFlag := flag.String("hints", "", "Vocabulary hints for transcription (comma-separated)")
	noHintsFlag := flag.Bool("no-hints", false, "Disable vocabulary hints entirely (ignore hints.txt)")
	transcribeFlag := flag.String("transcribe", "", "Transcribe audio file(s) and exit; extra files may follow as positional args (one transcript printed per line)")
	providerFlag := flag.String("provider", "", "Transcription provider (e.g. parakeet, groq); overrides saved config")
	modelFlag := flag.String("model", "", "Model ID for the selected provider; overrides saved config")
	flag.Parse()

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

	if *versionFlag {
		fmt.Printf("zee %s\n", version)
		os.Exit(0)
	}

	// Cloud provider API keys come from credentials.json (via config.APIKey),
	// never the environment. Wire the resolver before any provider is used —
	// including the setup wizard below, which resolves a transcriber.
	transcriber.SetKeySource(config.APIKey)

	// The setup wizard is a self-contained mode: it configures provider/key,
	// device, permissions and hotkey, then launches the app and exits. It does
	// its own config load and (on macOS) re-execs as the bundle for TCC.
	if *setupFlag {
		os.Exit(setup.Run())
	}
	// Load persistent settings, merge with CLI flags
	cfg := loadConfig()
	flagSet := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { flagSet[f.Name] = true })
	if !flagSet["lang"] {
		// Apply the saved language even when empty — "" is Auto-detect, a real
		// choice, not "unset". A never-configured config yields "en" via defaults.
		*langFlag = cfg.Language
	}
	if !flagSet["device"] && cfg.Device != "" {
		*deviceFlag = cfg.Device
	}
	if !flagSet["autopaste"] {
		autoPaste = cfg.AutoPaste
	} else {
		autoPaste = *autoPasteFlag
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

	// CLI -provider/-model override the saved provider/model (also lets the
	// integration test pick a specific local model).
	if flagSet["provider"] {
		cfg.Provider = *providerFlag
	}
	if flagSet["model"] {
		cfg.Model = *modelFlag
	}

	// Restore saved provider/model or fall back to auto-detection
	if cfg.Provider != "" {
		if p, ok := providerByName(cfg.Provider); ok && p.Available() {
			activeTranscriber = p.New()
			if cfg.Model != "" {
				activeTranscriber.SetModel(cfg.Model)
			}
		}
		// An explicit -provider that didn't resolve is a hard error (don't
		// silently fall back to a different engine under the test's feet).
		if activeTranscriber == nil && flagSet["provider"] {
			fatal("Provider %q is not available", *providerFlag)
		}
	}
	if activeTranscriber == nil {
		var initErr error
		activeTranscriber, initErr = transcriber.New()
		if initErr != nil {
			// An unreadable credentials.json hides every cloud key, so the
			// generic "run zee setup" would send the user to reconfigure keys
			// that are already there. Name the actual problem.
			if cerr := config.CredentialsError(); cerr != nil {
				fatal("Credentials could not be read, so no provider is configured.\n\n%v\n\nFix %s and start Zee again.", cerr, config.CredentialsPath())
			}
			fatal("%v", initErr)
		}
	}
	streamEnabled = modelSupportsStream(activeTranscriber)
	// Applied even when empty, for the same reason the flag merge above keeps an
	// empty value: "" is Auto-detect, a real choice. Skipping it would leave the
	// provider's own default in place — "en" for whisper — so an explicit Auto
	// (saved setting, or -lang "") would silently transcribe as English on any
	// path the tray does not reach, -transcribe included.
	activeTranscriber.SetLanguage(*langFlag)

	log.SetTranscribeEnabled(*debugTranscribeFlag)
	if err := log.Init(); err != nil {
		alert.Warn("Diagnostic logging will not work.\n\n" + err.Error())
	} else {
		log.SessionStart(activeTranscriber.Name(), activeFormat, activeFormat)
	}

	if *testFlag {
		args := flag.Args()
		if len(args) == 0 {
			fmt.Fprintln(os.Stderr, "Usage: zee -test <wav-file>")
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
	if *deviceFlag != "" {
		if devices, err := ctx.Devices(); err == nil {
			for i := range devices {
				if devices[i].Name == *deviceFlag {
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
	preferredDevice := *deviceFlag
	tray.SetBTCheck(audio.IsBluetooth)
	// Registered even with no mic attached yet: the device watcher fills the
	// menu in when one appears, and its items need this callback to work.
	attached, _ := ctx.Devices()
	tray.SetDevices(deviceNames(attached), preferredDevice, func(name string) {
		if guardBusy("Can't change the microphone while recording or transcribing.") {
			return
		}
		captureMu.Lock()
		preferredDevice = name
		captureMu.Unlock()
		config.Update(func(s *config.Settings) { s.Device = name })
		if name == "" {
			applyDeviceSwitch(ctx, captureConfig, &captureDevice, &selectedDevice, nil)
		} else {
			switchDeviceByName(ctx, captureConfig, &captureDevice, &selectedDevice, name)
		}
	})
	tray.SetAutoPaste(autoPaste)
	// A pick is saved like any other tray setting; each recording reads the
	// config, so it applies from the next one without a restart. A pick away
	// from a local model frees it.
	tray.SetPostTranscribe(postMenu(cfg.PostTranscribe), resolvePost(cfg.PostTranscribe).Active, func(name string) {
		// A profile whose local model is not downloaded yet downloads it
		// first; the pick then applies when the download ends.
		pt := config.Get().PostTranscribe
		if _, missing := posttranscribe.Missing(pt); missing && name != "" {
			go downloadPostModel(pt, func() { pickPost(name) })
			return
		}
		pickPost(name)
	})
	tray.SetPostModels(postModels(cfg.PostTranscribe), func(provider, model string) {
		target := config.Get().PostTranscribe
		target.Provider, target.Model = provider, model
		if _, missing := posttranscribe.Missing(target); missing {
			go downloadPostModel(target, func() { pickPostModel(provider, model) })
			return
		}
		pickPostModel(provider, model)
		go refreshPostTray()
	})

	var trayModels []tray.Model
	modelIndex := map[string]transcriber.ModelInfo{}
	for _, p := range transcriber.Providers() {
		// Both local engines render under one "Local" heading in the tray —
		// users pick a role ("English, fastest"), not an engine.
		group := p.Label
		if p.Local {
			group = "Local"
		}
		for _, m := range p.Models {
			st := p.Status(m.ID)
			trayModels = append(trayModels, tray.Model{
				Provider:      p.Name,
				ProviderLabel: p.Label,
				Group:         group,
				ModelID:       m.ID,
				Label:         m.Label,
				State:         trayModelState(st),
				Detail:        st.Detail,
				Active:        activeTranscriber.Name() == p.Name && activeTranscriber.GetModel() == m.ID,
			})
			modelIndex[p.Name+":"+m.ID] = m
		}
	}

	tray.SetLanguages(activeTranscriber.SupportedLanguages())

	// applySwitch makes (provider, model) active, reusing the current instance
	// when the provider is unchanged so we don't reload a local model twice. On a
	// provider change it frees the outgoing model — Parakeet holds C/ggml memory
	// (255 MB–1.4 GB) the GC can't reclaim, so dropping it without Close leaks.
	// It must run only when no record/inference cycle is active (guaranteed by
	// switchModel), so the freed model can't be one an in-flight session uses.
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
		hints := transcriber.SupportsHints(activeTranscriber)
		configMu.Unlock()

		// Only Parakeet has a provider-level Close (frees the gguf); cloud
		// providers don't implement it and are skipped.
		if c, ok := outgoing.(interface{ Close() }); ok {
			ct := time.Now()
			c.Close()
			log.Info(fmt.Sprintf("model_close freed=%s close_ms=%d", from, time.Since(ct).Milliseconds()))
		}

		config.Update(func(s *config.Settings) { s.Provider = p.Name; s.Model = model })
		tray.SetLanguages(langs)
		tray.SetHintsEnabled(hints)
		tray.SetActiveModel(p.Name, model)
	}

	// switchModel is the guarded wrapper for a user-initiated model/provider
	// change: it denies while a record/inference cycle is active (so neither the
	// gguf reload nor the Close of the outgoing model can free a ctx an in-flight
	// session is using), otherwise applies the swap. Only the tray menu calls it.
	switchModel := func(p transcriber.ProviderInfo, model string) {
		if guardBusy("Can't switch models while recording or transcribing.") {
			return
		}
		applySwitch(p, model)
	}

	tray.SetModels(trayModels, func(provider, model string) {
		p, ok := providerByName(provider)
		if !ok {
			return
		}
		st := p.Status(model)
		switch {
		case st.Ready:
			switchModel(p, model)
		case st.Downloadable:
			// Async: a model download takes minutes; show progress in the menu.
			go func() {
				tray.UpdateModelState(provider, model, tray.ModelDownloading, "0%")
				err := p.Download(model, func(f float64) {
					tray.UpdateModelState(provider, model, tray.ModelDownloading, fmt.Sprintf("%.0f%%", f*100))
				})
				if err != nil {
					log.Errorf("model download: %v", err)
					tray.SetError("Download failed: " + err.Error())
					tray.UpdateModelState(provider, model, tray.ModelNeedsDownload, st.Detail)
					return
				}
				tray.UpdateModelState(provider, model, tray.ModelReady, "")
				// Don't auto-switch: a download finishing shouldn't yank the active
				// model out from under an in-flight dictation. Notify and let the
				// user select it — the menu already shows it ready.
				label := model
				if m, ok := modelIndex[provider+":"+model]; ok {
					label = m.Label
				}
				alert.Info(label + " downloaded and ready.\n\nSelect it from the menu to use it.")
			}()
		}
	})

	tray.SetLanguage(*langFlag, func(code string, persist bool) bool {
		// Only a real user choice can be denied. Derived changes arrive with
		// persist=false — a model-constraint fallback, a config reload, the
		// language list being rebuilt — and must apply silently: they are
		// just a string assignment (the in-flight session already captured its
		// language), and denying one pops a modal at a user who did nothing.
		// The return value tells the tray whether to move its checkmark.
		if persist && guardBusy("Can't change the language while recording or transcribing.") {
			return false
		}
		configMu.Lock()
		activeTranscriber.SetLanguage(code)
		configMu.Unlock()
		// Only a real user choice persists. A model-constraint fallback applies
		// to the transcriber but must not overwrite the saved preference.
		if persist {
			config.Update(func(s *config.Settings) { s.Language = code })
		}
		return true
	})
	tray.SetHintsEnabled(transcriber.SupportsHints(activeTranscriber))
	// A dev build can't auto-start (login.Supported), and drops any entry an
	// earlier build of itself left behind — otherwise launchd keeps relaunching
	// a rebuilt, re-signed binary at login and macOS re-prompts for permissions.
	if !login.Supported() {
		if err := login.Disable(); err != nil {
			log.Errorf("drop unsupported login item: %v", err)
		}
	}
	tray.SetLoginAvailable(login.Supported())
	tray.SetLogin(login.Enabled())
	tray.SetVersion(version)
	tray.OnSaveAudio(saveLastRecording)
	tray.OnEditHints(func() {
		exec.Command("open", config.HintsPath()).Run()
	})
	tray.OnEditSettings(func() {
		// Materialize an unset hotkey as the active default so the opened file
		// shows a readable combo (⌥Space) instead of "key": 0 / empty label.
		// config.Update also creates config.json if it's missing — open needs a file.
		config.Update(func(s *config.Settings) {
			if s.Hotkey.IsZero() {
				s.Hotkey = hotkey.DefaultCombo()
			}
		})
		exec.Command("open", "-t", config.SettingsPath()).Run()
	})
	tray.OnEditCredentials(func() {
		// A cloud transcriber bakes its key in at construction, so an edit here
		// takes effect via "Reload Config" (rebuilds the active provider and
		// refreshes menu states) — or on the next provider switch.
		if err := config.EnsureCredentials(); err != nil {
			alert.Warn("Could not create the credentials file.\n\n" + err.Error())
			return
		}
		exec.Command("open", "-t", config.CredentialsPath()).Run()
	})
	tray.SetHotkeyLabel(cfg.Hotkey.OrDefault().Display())

	trayQuit := tray.Init()
	tray.OnAutoPaste(func(on bool) {
		configMu.Lock()
		autoPaste = on
		configMu.Unlock()
		config.Update(func(s *config.Settings) { s.AutoPaste = on })
		if on {
			go ensureAutoPasteAccessibility()
		}
	})
	tray.OnLogin(func(on bool) error {
		var err error
		if on {
			err = login.Enable()
		} else {
			err = login.Disable()
		}
		if err != nil {
			log.Errorf("login toggle: %v", err)
			tray.SetError(err.Error())
		} else {
			config.Update(func(s *config.Settings) { s.AutoStart = on })
		}
		return err
	})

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
			// cycle to end, like a tray switch. last is left stale on purpose:
			// the first tick after the cycle sees the change and applies it.
			if isRecording.Load() {
				continue
			}
			last = names
			// Snapshot the device state under captureMu, then release before the
			// switch calls (which re-lock it). preferredDevice is also written by
			// the tray callback on another thread, so both are read under the lock.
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
				selName = ""
			case switchToPreferred:
				log.Info("device_reconnected: " + pref)
				switchDeviceByName(ctx, captureConfig, &captureDevice, &selectedDevice, pref)
				selName = pref
			}
			tray.RefreshDevices(names, selName)
		}
	}()

	// Notify-only: the tray never installs. Updating swaps the bundle, which
	// resets the TCC grants (ad-hoc signature) and requires the interactive
	// setup re-grant — a terminal flow the running tray app can't host.
	tray.OnCheckUpdate(func() {
		go func() {
			rel, err := update.CheckLatest(version)
			if err != nil {
				alert.Warn("Could not check for updates:\n" + err.Error())
				return
			}
			if rel == nil {
				alert.Info("You're on the latest version (" + version + ")")
				return
			}
			cmd := "/Applications/Zee.app/Contents/MacOS/zee update"
			if exe, err := os.Executable(); err == nil {
				cmd = exe + " update"
			}
			alert.Info("Update available: " + version + " → " + rel.Version +
				"\n\nQuit Zee (menu bar → Quit), then run in a terminal:\n\n" + cmd +
				"\n\nThe update re-runs setup — macOS resets permissions when the app changes.")
		}()
	})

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
		// default and warn — the user can re-bind from Settings; only a failing
		// default is fatal (nothing left to try).
		const hotkeyFatal = "Failed to register hotkey: %v\n\nGrant Accessibility access in System Settings → Privacy & Security."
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
		tray.SetError("Saved hotkey couldn't be registered — using " + def.Display() + ". Re-bind it in Settings.")
	}
	defer hk.Unregister()

	sessions := make(chan recSession, 1)
	go listenHotkey(hk, hotkey.LongPress(), sessions)

	// Apply a re-read config.json (tray "Reload Config") field by field, each
	// through the same path its tray callback uses. Reload is user-initiated
	// and busy-guarded like every other engine op — there is no file watcher,
	// so an edit takes effect when the user says so and a parse error is shown
	// instead of silently ignored.
	applyCfg := func(s config.Settings) {
		configMu.Lock()
		curProv, curModel := activeTranscriber.Name(), activeTranscriber.GetModel()
		configMu.Unlock()
		// An empty model means "the provider's default" (its first listed model)
		// — what a hand-edit naturally omits. Resolving it here keeps that a
		// real switch, not a silent no-op. Models is a plain slice, so this is
		// cheap (no model load).
		reqProv, reqModel := s.Provider, s.Model
		if reqProv != "" && reqModel == "" {
			if p, ok := providerByName(reqProv); ok && len(p.Models) > 0 {
				reqModel = p.Models[0].ID
			} else {
				log.Warnf("settings reload: unknown provider %q, keeping %s/%s", reqProv, curProv, curModel)
			}
		}
		if reqProv != "" && reqModel != "" && (reqProv != curProv || reqModel != curModel) {
			// Only a ready model is applied — a file edit must not trigger a download.
			// applySwitch (raw), not switchModel: the caller (Reload Config) already
			// passed the busy guard, so re-checking it here would be redundant.
			if p, ok := providerByName(reqProv); ok && p.Status(reqModel).Ready {
				applySwitch(p, reqModel)
			} else {
				log.Warnf("settings reload: %s/%s not available, keeping %s/%s", reqProv, reqModel, curProv, curModel)
			}
		}

		tray.SelectLanguage(s.Language)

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
			if devices, err := ctx.Devices(); err == nil {
				names := deviceNames(devices)
				captureMu.Lock()
				sel := ""
				if selectedDevice != nil {
					sel = selectedDevice.Name
				}
				captureMu.Unlock()
				tray.RefreshDevices(names, sel)
			}
		}

		configMu.Lock()
		apChanged := autoPaste != s.AutoPaste
		autoPaste = s.AutoPaste
		configMu.Unlock()
		if apChanged {
			tray.SetAutoPaste(s.AutoPaste)
			if s.AutoPaste {
				go ensureAutoPasteAccessibility()
			}
		}

		// Guarded on Supported: where auto-start doesn't apply, Enabled is always
		// false, so an auto_start:true config would retry a no-op Enable on every
		// reload. The preference stays saved and takes effect in the installed app.
		if login.Supported() && s.AutoStart != login.Enabled() {
			var err error
			if s.AutoStart {
				err = login.Enable()
			} else {
				err = login.Disable()
			}
			if err != nil {
				log.Errorf("settings reload: login toggle: %v", err)
			} else {
				tray.SetLogin(s.AutoStart)
			}
		}

		tray.SetPostTranscribe(postMenu(s.PostTranscribe), resolvePost(s.PostTranscribe).Active, nil)
		tray.SetPostModels(postModels(s.PostTranscribe), nil)
		posttranscribe.Release(s.PostTranscribe)

		if want := s.Hotkey.OrDefault(); !want.Equal(hk.Current()) {
			if err := hk.Rebind(want); err != nil {
				log.Errorf("settings reload: hotkey %s: %v", want.Label, err)
				tray.SetError("Hotkey " + want.Display() + " rejected — keeping " + hk.Current().Display())
			} else {
				log.Info("settings reload: hotkey → " + want.Label)
				tray.SetHotkeyLabel(want.Display())
			}
		}
	}
	tray.OnReloadConfig(func() {
		if guardBusy("Can't reload the config while recording or transcribing.") {
			return
		}
		if _, err := config.Reload(); err != nil {
			alert.Warn("Config reload failed — keeping current settings.\n\n" + err.Error())
			return
		}
		applyCfg(normalizePost())

		// Credentials may have changed too: a cloud transcriber bakes its key in
		// at construction, so rebuild the active one; then re-derive every
		// provider's menu state (a newly added key flips its models to Ready,
		// a removed one greys them out).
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
		for _, p := range transcriber.Providers() {
			for _, m := range p.Models {
				st := p.Status(m.ID)
				tray.UpdateModelState(p.Name, m.ID, trayModelState(st), st.Detail)
			}
		}
	})

	go func() {
		for range trayRecordChan {
			tryStartSession(sessions)
		}
	}()

	recordSessions(func() audio.CaptureDevice {
		captureMu.Lock()
		defer captureMu.Unlock()
		return captureDevice
	}, sessions)
}

// afterRecordCycle, when non-nil, is called by recordSessions at the end of each
// record+transcribe cycle. Test-only hook (lets the harness know a cycle ended).
var afterRecordCycle func()

// busyAlert ensures at most one "busy" dialog is open at a time: a second denial
// while it's showing only beeps, so rapid taps can't stack modal dialogs.
var busyAlert atomic.Bool

// guardBusy denies a user-initiated engine op while a record/inference cycle is
// active — the fragile window in which the model ctx must not be swapped or
// freed. It beeps immediately and pops one non-blocking dialog (the given
// warning) explaining why. Returns true when the op was denied. Every user
// action that touches the engine (record start, model/provider switch, device
// switch, language change) funnels through here; internal callers (startup
// restore, setup) use the raw functions and skip the guard.
func guardBusy(warning string) bool {
	if !isRecording.Load() {
		return false
	}
	denyBusy(warning)
	return true
}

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
// active (recording OR still transcribing) — in which case guardBusy denies it.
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
// tests. isRecording stays true for the WHOLE cycle — recording AND inference —
// so listenHotkey blocks a new recording while a transcription is still running
// (handleRecording returns a `done` channel that closes when inference ends).
//
// getCapture is called fresh each iteration (not captured once) so a device
// hot-swap — e.g. the mic being unplugged and the monitor switching to system
// default — is picked up on the next recording instead of reusing a stale,
// now-invalid device.
func recordSessions(getCapture func() audio.CaptureDevice, sessions <-chan recSession) {
	for sess := range sessions {
		capture := getCapture()
		log.Info("recording_start")
		log.Info("recording_device: " + capture.DeviceName())
		isRecording.Store(true) // already set when the session came from tryStartSession
		tray.SetRecording(true)
		// The active post-transcribe profile, top-right; nothing for None.
		sess.Post = recordingPost()
		overlay.SetTag(sess.Post.Active, tagColor(sess.Post.Active))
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
	alert.Warn("Auto-paste requires Accessibility permission.\n\nGrant access to Zee.app (or your terminal app if running from CLI) in:\nSystem Settings → Privacy & Security → Accessibility")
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
					cerr.Error() + "\n\nFix it from the menu bar: Settings → Edit Credentials…\n\n" + closeErr.Error()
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
		post = log.PostTranscript{Profile: cfg.post.Active, Provider: posttranscribe.Provider(cfg.post), Model: posttranscribe.Model(cfg.post)}
		t := time.Now()
		overlay.SetState(overlay.PostTranscribing)
		out, err := posttranscribe.Rewrite(cfg.post, cfg.hints, result.Lang, text)
		lat.PostTranscribeMs = float64(time.Since(t).Microseconds()) / 1000
		// cfg.post is the config this recording started with: if the user
		// has moved off it since, free what this rewrite may have reloaded.
		posttranscribe.Release(config.Get().PostTranscribe)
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

// postMenu lists the post-transcribe profiles with their tray tooltips. While
// the local model is missing, each entry says so: "download 2.4 GB", or the
// progress of the download that runs. While the selected model's provider has
// no API key, the profiles are disabled, as the Model menu disables it.
func postMenu(pt config.PostTranscribe) []tray.PostProfile {
	noKey := posttranscribe.KeyMissing(posttranscribe.Provider(pt))
	note := ""
	if size, missing := posttranscribe.Missing(pt); missing {
		note = "download " + size
		if p := postDownload.Load(); p != nil {
			note = "downloading " + *p
		}
	}
	ps := []tray.PostProfile{{Name: posttranscribe.Auto, Label: "Auto", Note: note, NoKey: noKey,
		Tip: "Pick the profile by the app you dictate into: the profile's applications words in config.json. None when no profile matches."}}
	for i, n := range posttranscribe.Profiles(pt) {
		ps = append(ps, tray.PostProfile{Name: n, Tip: posttranscribe.Describe(pt, n), Note: note, NoKey: noKey, Divider: i == 0})
	}
	return ps
}

// pickPost makes name the active post-transcribe profile ("" = None); it
// applies from the next recording. A pick away from a local model frees it.
func pickPost(name string) {
	config.Update(func(s *config.Settings) {
		s.PostTranscribe.Active = name
		setTagColor(s, name) // a first pick gives the profile its colour
	})
	posttranscribe.Release(config.Get().PostTranscribe)
	log.Info("post_transcribe: active=" + cmp.Or(name, "none"))
}

// postModels lists Post-Transcribe → Model in the transcription Model menu's
// terms: ready, needs a download (with its size, or the progress of the one
// that runs), or unavailable (no API key, or a command whose program is not
// found).
func postModels(pt config.PostTranscribe) []tray.Model {
	var ms []tray.Model
	for _, c := range posttranscribe.Choices(pt) {
		m := tray.Model{Provider: c.Provider, Group: c.Group, ModelID: c.Model, Label: c.Label,
			Active: c.Provider == posttranscribe.Provider(pt) && c.Model == posttranscribe.Model(pt)}
		target := pt
		target.Provider, target.Model = c.Provider, c.Model
		if posttranscribe.KeyMissing(c.Provider) {
			m.State = tray.ModelUnavailable
		} else if posttranscribe.CommandMissing(target) {
			m.State, m.Detail = tray.ModelUnavailable, "not found"
		} else if size, missing := posttranscribe.Missing(target); missing {
			m.State, m.Detail = tray.ModelNeedsDownload, size
			if p := postDownload.Load(); p != nil {
				m.State, m.Detail = tray.ModelDownloading, *p
			}
		}
		ms = append(ms, m)
	}
	return ms
}

// pickPostModel makes the rewrite run on provider and model from the next
// recording, and frees a local model it moves off.
func pickPostModel(provider, model string) {
	config.Update(func(s *config.Settings) {
		s.PostTranscribe.Provider, s.PostTranscribe.Model = provider, model
	})
	posttranscribe.Release(config.Get().PostTranscribe)
	log.Info("post_transcribe: provider=" + provider + " model=" + model)
}

// postDownload is the progress of the local post-transcribe model download
// that runs ("42%"); nil when none runs.
var postDownload atomic.Pointer[string]

// refreshPostTray re-renders both Post-Transcribe menus from the saved
// config. Off the main thread only.
func refreshPostTray() {
	pt := config.Get().PostTranscribe
	tray.SetPostTranscribe(postMenu(pt), resolvePost(pt).Active, nil)
	tray.SetPostModels(postModels(pt), nil)
}

// downloadPostModel downloads the local model target runs on, with its
// progress in the menus, then runs done (the pick that waited for it). A
// click while a download runs is ignored.
func downloadPostModel(target config.PostTranscribe, done func()) {
	if !postDownload.CompareAndSwap(nil, ptr("0%")) {
		return
	}
	// A pick made while it downloads wins over the one that waited for it.
	type pick struct{ active, provider, model string }
	picked := func() pick {
		c := config.Get().PostTranscribe
		return pick{c.Active, c.Provider, c.Model}
	}
	before := picked()
	refreshPostTray()
	last := 0
	err := posttranscribe.Download(target, func(f float64) {
		if pct := int(f * 100); pct != last {
			last = pct
			postDownload.Store(ptr(fmt.Sprintf("%d%%", pct)))
			refreshPostTray()
		}
	})
	postDownload.Store(nil)
	if err != nil {
		log.Errorf("post_transcribe: model download: %v", err)
		tray.SetError("Download failed: " + err.Error())
		refreshPostTray()
		return
	}
	if picked() == before {
		done()
	}
	refreshPostTray()
	next := "It runs from the next recording."
	if config.Get().PostTranscribe.Active == "" {
		next = "Pick a profile under Post-Transcribe → Profiles to use it."
	}
	alert.Info("The post-transcribe model is downloaded.\n\n" + next)
}

func ptr[T any](v T) *T { return &v }

// loadConfig loads config.json at startup and normalizes it. A file that
// does not load runs on the defaults and is not saved over — config skips
// every save, from here or any later setting change, until the user fixes the
// file and picks Reload Config.
func loadConfig() config.Settings {
	if err := config.Load(); err != nil {
		log.Warnf("settings: %v", err)
		return config.Get()
	}
	return normalizePost()
}

// normalizePost brings config.json's post_transcribe block to its current
// form — the default profiles the first time, the earlier prompts/colors maps
// folded in — saves it if that changed anything, and returns the settings.
func normalizePost() config.Settings {
	if _, changed := posttranscribe.Normalize(config.Get().PostTranscribe); changed {
		config.Update(func(s *config.Settings) { s.PostTranscribe, _ = posttranscribe.Normalize(s.PostTranscribe) })
	}
	return config.Get()
}

// frontmost is focus.Frontmost, a variable so tests can name the app.
var frontmost = focus.Frontmost

// recordingPost is the post-transcribe config a recording that starts now
// runs. With Auto it is the profile for the focused app, read now, at the
// press: switching apps while speaking changes nothing.
func recordingPost() config.PostTranscribe {
	pt, _ := posttranscribe.Resolve(config.Get().PostTranscribe)
	if pt.Active != posttranscribe.Auto {
		return pt
	}
	app := frontmost()
	pt = posttranscribe.ForApp(pt, app.Name, app.BundleID)
	log.Info(fmt.Sprintf("post_transcribe: auto app=%q profile=%s", app.String(), cmp.Or(pt.Active, "none")))
	return pt
}

// resolvePost is pt as config.json was just loaded: an unknown profile name is
// warned about once per load (startup or Reload Config) and acts as None.
// config.json keeps the name.
func resolvePost(pt config.PostTranscribe) config.PostTranscribe {
	r, ok := posttranscribe.Resolve(pt)
	if !ok {
		log.Warnf("post_transcribe: unknown profile %q, using none", pt.Active)
	}
	return r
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
