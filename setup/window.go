package setup

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"zee/clipboard"
	"zee/config"
	"zee/encoder"
	"zee/hotkey"
	"zee/localmodel"
	"zee/permissions"
	"zee/transcriber"
)

// Action is one request from the first-run window. Only Done commits the
// choices to settings. Setup only uses local models.
type Action struct {
	Op         string
	Device     string
	KeepDevice bool // the saved microphone may be unplugged during repair
	Hotkey     hotkey.Combo
	AutoPaste  bool
}

type Progress struct {
	Draft                        *Action `json:",omitempty"`
	Mic                          string
	Accessibility                bool
	ShortcutTested, Verified     bool
	Phase, Text, Error, Detected string
	Level                        float64
}

// Window runs in the bundle process, which owns the permission grants and
// main run loop. Handle is serial. Capture runs separately so Stop and Cancel
// are always available, even while waiting for the first key press.
type Window struct {
	Existing bool
	tested   *Action
	mu       sync.Mutex
	progress Progress
	cancel   chan struct{}
	stop     chan struct{}
	armed    hotkey.Hotkey
	disarm   chan struct{}
	watchAX  bool
	local    transcriber.Transcriber
	workers  sync.WaitGroup
}

// Reopen starts a fresh session after Close. The event preflight can stay
// stale for the lifetime of the app, even after the helper has exited.
func (w *Window) Reopen() *Window {
	return &Window{watchAX: w.watchAX}
}

// Close releases the session's models only after capture and warmup finish.
func (w *Window) Close() {
	w.Handle(Action{Op: "cancel"})
	w.workers.Wait()
	closeTranscriber(w.local)
}

// Whisper starts loading on construction. Keep it warm across retries.
func (w *Window) prepareSpeech(p transcriber.ProviderInfo) {
	if w.local == nil {
		w.local = p.New()
	}
}

func (w *Window) Handle(a Action) (Progress, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch a.Op {
	case "status":
	case "cancel":
		w.unlisten()
		if w.cancel != nil {
			select {
			case <-w.cancel:
			default:
				close(w.cancel)
			}
		} else {
			w.progress = Progress{}
		}
	case "stop":
		w.stopRecording()
	default:
		if w.cancel != nil {
			return Progress{}, errors.New("Wait for the current test to finish.")
		}
		w.unlisten()
		w.progress = Progress{}
		if err := w.start(a); err != nil {
			return Progress{}, err
		}
	}
	s := w.progress
	s.Mic = permissions.MicrophoneStatus().String()
	s.Accessibility = w.accessibility(a.Op, permissions.InitialAccessibility, permissions.HasAccessibility)
	return s, nil
}

func (w *Window) stopRecording() {
	if w.stop != nil && (w.progress.Phase == "starting" || w.progress.Phase == "recording") {
		close(w.stop)
		w.stop = nil
		w.progress.Phase = "stopping"
	}
}

// The Test page listens for the selected shortcut without opening the mic.
// Changing a picker or leaving the page releases the old binding synchronously.
func (w *Window) listen(a Action, hk hotkey.Hotkey) {
	done := make(chan struct{})
	w.armed, w.disarm = hk, done
	w.progress.Phase = "ready"
	go func() {
		select {
		case <-done:
			return
		case <-hk.Keydown():
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.disarm != done {
			return
		}
		w.armed, w.disarm = nil, nil
		w.progress.ShortcutTested = true
		w.begin(a, hk)
	}()
}

func (w *Window) unlisten() {
	if w.armed != nil {
		close(w.disarm)
		w.armed.Unregister()
		w.armed, w.disarm = nil, nil
	}
}

// The event-posting preflight is only suitable before opening Settings.
// A grant or revocation must be visible on the very next status request.
func (w *Window) accessibility(op string, initial, trusted func() bool) bool {
	if op == "accessibility" || w.watchAX {
		w.watchAX = true
		return trusted()
	}
	w.watchAX = initial()
	return w.watchAX
}

func (w *Window) start(a Action) error {
	switch a.Op {
	case "microphone":
		if permissions.MicrophoneStatus() == permissions.MicNotDetermined {
			permissions.RequestMicrophone()
		} else {
			permissions.OpenMicrophoneSettings()
		}
	case "accessibility":
		permissions.OpenAccessibilitySettings()
	case "shortcut":
		hk, err := registerShortcut(a)
		if err != nil {
			return err
		}
		hk.Unregister()
	case "record", "arm", "check", "finish":
		if (a.Op == "check" || a.Op == "finish") && !w.passed(a) {
			return errors.New("Record a test and confirm the transcript first.")
		}
		p, err := setupWhisper()
		if err != nil {
			return err
		}
		if permissions.MicrophoneStatus() != permissions.MicGranted {
			return errors.New("Allow microphone access in System Settings.")
		}
		if a.Op == "arm" || a.Op == "record" {
			w.prepareSpeech(p)
		}
		if a.Op == "record" {
			w.begin(a, nil)
			return nil
		}
		hk, err := registerShortcut(a)
		if err != nil {
			return err
		}
		if a.Op == "arm" {
			// A rejected binding leaves the last successful test confirmable.
			w.tested = nil
			w.listen(a, hk)
			return nil
		}
		hk.Unregister()
		if a.AutoPaste && !permissions.HasAccessibility() {
			return fmt.Errorf("Allow %s or switch off Auto-paste.", permissions.AccessibilityPane())
		}
		if a.Op == "check" {
			return nil
		}
		if err := saveChoices(a, w.Existing); err != nil {
			return err
		}
		w.progress.Phase = "finished"
	default:
		return errors.New("Unknown setup action.")
	}
	return nil
}

func registerShortcut(a Action) (hotkey.Hotkey, error) {
	hk := hotkey.New(a.Hotkey.OrDefault())
	if err := hk.Register(); err != nil {
		return nil, fmt.Errorf("This shortcut is unavailable. Choose another one (%v).", err)
	}
	return hk, nil
}

// Keep only the choices that passed. A new recording invalidates the result.
func (w *Window) passed(a Action) bool {
	t := w.tested
	return t != nil && t.Device == a.Device && t.Hotkey.OrDefault().Equal(a.Hotkey.OrDefault()) && t.AutoPaste == a.AutoPaste
}

// Test locally even when the saved provider is a cloud service.
func setupWhisper() (transcriber.ProviderInfo, error) {
	p, ok := providerByName(localmodel.EngineWhisper)
	if !ok || !p.Status(p.DefaultModel).Ready {
		return p, errors.New("Whisper is unavailable. Reinstall Zee from the DMG to restore the bundled model.")
	}
	return p, nil
}

func saveChoices(a Action, existing bool) error {
	s := config.Get()
	if !existing {
		// The microphone test uses Whisper Auto. New profiles start dictating in English.
		m := localmodel.Default()
		s.Provider, s.Model, s.Language = m.Engine, m.ID, "en"
	}
	if !existing || !a.KeepDevice {
		s.Device = a.Device
	}
	if !existing || !s.Hotkey.OrDefault().Equal(a.Hotkey.OrDefault()) {
		s.Hotkey = a.Hotkey.OrDefault()
	}
	s.AutoPaste = a.AutoPaste
	return config.Save(s)
}

func (w *Window) begin(a Action, hk hotkey.Hotkey) {
	w.tested = nil
	cancel, stop := make(chan struct{}), make(chan struct{})
	w.cancel, w.stop = cancel, stop
	w.progress.Phase = "starting"
	w.workers.Go(func() {
		result, err := w.dictate(a, hk, stop, cancel)
		if err != nil {
			result.Error = err.Error()
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		select {
		case <-cancel:
			result = Progress{}
		default:
			if err == nil && result.Verified {
				w.tested = &a
			}
		}
		w.progress, w.cancel, w.stop = result, nil, nil
	})
}

func (w *Window) phase(name string) {
	w.mu.Lock()
	w.progress.Phase, w.progress.Level = name, 0
	w.mu.Unlock()
}

func (w *Window) dictate(a Action, hk hotkey.Hotkey, stop, cancel <-chan struct{}) (Progress, error) {
	ended := make(chan struct{})
	defer close(ended)
	var release <-chan struct{}
	if hk != nil {
		defer hk.Unregister()
		up := make(chan struct{})
		release = up
		go func() {
			hotkey.WaitTestStop(hk, ended)
			close(up)
		}()
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-release:
		case <-stop:
		case <-cancel:
		case <-ended:
		}
		close(done)
	}()
	pcm, err := captureDevice(a.Device, done, 2*time.Minute, func(level float64) {
		w.mu.Lock()
		if w.stop != nil {
			w.progress.Phase, w.progress.Level = "recording", level
		}
		w.mu.Unlock()
	})
	if err != nil {
		return Progress{}, err
	}
	select {
	case <-cancel:
		return Progress{}, nil
	default:
	}
	return w.transcribeTest(a, pcm)
}

func (w *Window) transcribeTest(a Action, pcm []byte) (Progress, error) {
	if len(pcm) < encoder.SampleRate/5 {
		return Progress{}, errors.New("That was too short. Try a full sentence.")
	}
	w.phase("transcribing")
	res, err := runSample(w.local, pcm, "")
	if err != nil {
		return Progress{}, err
	}
	if res.NoSpeech || strings.TrimSpace(res.Text) == "" {
		return Progress{}, errors.New("No speech detected. Check the input and try again.")
	}
	result := Progress{Text: res.Text, ShortcutTested: a.Op == "arm", Detected: transcriber.LanguageName(res.Lang)}
	result.Verified = clipboard.TestCopy(result.Text)
	if !result.Verified {
		return result, errors.New("The test pasteboard did not return the transcript.")
	}
	return result, nil
}
