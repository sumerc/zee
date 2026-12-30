package setup

import (
	_ "embed"
	"os"
	"testing"

	"zee/audio"
	"zee/config"
	"zee/hotkey"
	"zee/localmodel"
	"zee/transcriber"
)

//go:embed sample_en.wav
var sampleSpeechWAV []byte

var sampleSpeechPCM, _ = audio.WAVToPCM(sampleSpeechWAV)

func TestSetupChoices(t *testing.T) {
	config.SetDir(t.TempDir())
	t.Setenv("ZEE_MODELS_DIR", t.TempDir())
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}
	if _, err := setupWhisper(); err == nil {
		t.Fatal("allowed missing Whisper model")
	}
	if !transcriber.LocalSupported() {
		t.Skip("requires local speech support")
	}
	install := func(id string) {
		t.Helper()
		m, _ := localmodel.ByID(id)
		if err := os.WriteFile(localmodel.Path(m), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(localmodel.Path(m), m.SizeBytes); err != nil {
			t.Fatal(err)
		}
	}
	install(localmodel.ID110mEN)
	install(localmodel.IDWhisperQ5)
	p, err := setupWhisper()
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != localmodel.EngineWhisper {
		t.Fatal("microphone setup must use Whisper")
	}
	install(localmodel.IDGemma4E2B)
	a := Action{Hotkey: hotkey.Presets()[1], Device: "Test input"}
	if err := saveChoices(a, false); err != nil {
		t.Fatal(err)
	}
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}
	s := config.Get()
	if s.PostTranscribe.Active != "" || s.PostTranscribe.Model != "" {
		t.Fatal("a downloaded LLM must not configure post-processing")
	}
	if s.Provider != localmodel.EngineParakeet || s.Model != localmodel.ID110mEN || s.Device != a.Device || s.Language != "en" || s.AutoPaste || !s.Hotkey.Equal(a.Hotkey) {
		t.Fatalf("setup choices did not survive restart: %+v", s)
	}
}

func TestSetupRequiresVerifiedDictation(t *testing.T) {
	w := Window{Existing: true}
	for _, op := range []string{"repair", "check", "finish"} {
		if _, err := w.Handle(Action{Op: op}); err == nil {
			t.Fatalf("%q skipped dictation", op)
		}
	}
	a := Action{Device: "USB", Hotkey: hotkey.DefaultCombo(), AutoPaste: true}
	w.tested = &a
	if !w.passed(a) {
		t.Fatal("rejected tested choices")
	}
	for _, change := range []Action{
		{Device: "Other", Hotkey: a.Hotkey, AutoPaste: true},
		{Device: a.Device, Hotkey: hotkey.Combo{Mods: []string{"ctrl"}, Key: 12}, AutoPaste: true},
		{Device: a.Device, Hotkey: a.Hotkey},
	} {
		if w.passed(change) {
			t.Fatalf("accepted untested choices: %+v", change)
		}
	}
}

func TestRepairPreservesSettings(t *testing.T) {
	config.SetDir(t.TempDir())
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}
	s := config.Get()
	s.Provider, s.Model, s.Language = "groq", "whisper-large-v3", "tr"
	s.PostTranscribe.Active = "auto"
	s.Device, s.AutoStart = "Unplugged microphone", true
	if err := config.Save(s); err != nil {
		t.Fatal(err)
	}
	// The test runs with local Whisper and falls back to the default input.
	a := Action{KeepDevice: true, Hotkey: hotkey.Presets()[1], AutoPaste: false}
	for _, device := range []string{s.Device, "New microphone"} {
		if err := saveChoices(a, true); err != nil {
			t.Fatal(err)
		}
		if err := config.Load(); err != nil {
			t.Fatal(err)
		}
		got := config.Get()
		if got.Provider != s.Provider || got.Model != s.Model || got.Language != "tr" ||
			got.PostTranscribe.Active != "auto" || !got.AutoStart || got.Device != device ||
			!got.Hotkey.Equal(a.Hotkey) || got.AutoPaste {
			t.Fatalf("repair lost settings: %+v", got)
		}
		a.KeepDevice, a.Device = false, "New microphone"
	}
}

func TestSetupDetectsAccessibilityChangesAfterOpeningSettings(t *testing.T) {
	var w Window
	// Event posting can still report the original denial after the user
	// enables Accessibility for the running binary.
	initial := func() bool { return false }
	granted := false
	trusted := func() bool { return granted }
	if w.accessibility("status", initial, trusted) || w.accessibility("accessibility", initial, trusted) {
		t.Fatal("setup reported access before the grant")
	}
	resumed := w.Reopen()
	if !resumed.watchAX || (&Window{}).Reopen().watchAX {
		t.Fatal("resume must remember whether the user opened Accessibility")
	}
	for _, granted = range []bool{true, false, true} {
		if got := resumed.accessibility("status", initial, trusted); got != granted {
			t.Fatalf("live Accessibility = %v, want %v", got, granted)
		}
	}
}

func TestSetupCancelBeforeKey(t *testing.T) {
	var w Window
	w.mu.Lock()
	defer w.mu.Unlock()
	w.listen(Action{Op: "arm"}, hotkey.NewFake())
	if w.progress.Phase != "ready" || w.stop != nil {
		t.Fatal("listening for the shortcut started a recording")
	}
	done := w.disarm
	w.unlisten()
	select {
	case <-done:
	default:
		t.Fatal("shortcut still armed after leaving Test")
	}
	if _, err := w.transcribeTest(Action{}, nil); err == nil {
		t.Fatal("accepted empty recording")
	}
}

func TestSetupStopBeforeFirstAudio(t *testing.T) {
	for _, phase := range []string{"starting", "recording"} {
		stop := make(chan struct{})
		w := Window{stop: stop, progress: Progress{Phase: phase}}
		w.stopRecording()
		w.stopRecording()
		select {
		case <-stop:
		default:
			t.Fatalf("Stop ignored during %s", phase)
		}
		if w.progress.Phase != "stopping" || w.stop != nil {
			t.Fatalf("recording still active after Stop during %s", phase)
		}
	}
}

func TestSetupReusesLocalProvider(t *testing.T) {
	var w Window
	defer w.Close()
	loads := 0
	local := transcriber.ProviderInfo{Name: "fake", Local: true, New: func() transcriber.Transcriber {
		loads++
		return transcriber.NewFake("hello", nil)
	}}
	for range 2 {
		w.prepareSpeech(local)
		if w.local == nil || loads != 1 {
			t.Fatal("Test should load the local provider once before recording")
		}
	}
}

func TestSetupLocalDictation(t *testing.T) {
	if !transcriber.LocalSupported() || os.Getenv("ZEE_MODELS_DIR") == "" {
		t.Skip("requires local Whisper fixture")
	}
	a := Action{}
	p, err := setupWhisper()
	if err != nil {
		t.Skip(err)
	}
	var w Window
	defer w.Close()
	w.prepareSpeech(p)
	engine := w.local
	res, err := w.transcribeTest(a, sampleSpeechPCM)
	if err != nil || res.Text == "" {
		t.Fatalf("sample: %+v, %v", res, err)
	}
	if !res.Verified || res.ShortcutTested {
		t.Fatalf("unexpected checks: %+v", res)
	}
	t.Logf("recognized %q, detected %s", res.Text, res.Detected)
	a.Op = "arm"
	w.prepareSpeech(p)
	if w.local != engine {
		t.Fatal("retry did not reuse the speech provider")
	}
	res, err = w.transcribeTest(a, sampleSpeechPCM)
	if err != nil || !res.Verified || !res.ShortcutTested {
		t.Fatalf("shortcut test: %+v, %v", res, err)
	}
}

func TestUnavailableShortcutLeavesPreviousResult(t *testing.T) {
	saved := Action{Device: "USB", Hotkey: hotkey.DefaultCombo()}
	w := Window{tested: &saved}
	invalid := hotkey.Combo{Key: 12, Label: "Q"}
	if _, err := w.Handle(Action{Op: "shortcut", Hotkey: invalid}); err == nil || !w.passed(saved) {
		t.Fatalf("invalid shortcut replaced the passed test: %v", err)
	}
}
