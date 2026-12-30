//go:build tinyasr && cgo

package transcriber

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"zee/localmodel"
)

func TestTinyASROptional(t *testing.T) {
	p := providerNamed(t, localmodel.EngineTinyASR)
	if !p.Local || len(p.Models) != 1 || p.DefaultModel != localmodel.IDTinyASR {
		t.Fatalf("unexpected provider: %+v", p)
	}
	m, ok := localmodel.ByID(p.DefaultModel)
	if !ok || len(m.Files) != 4 || m.PreFetch {
		t.Fatalf("unexpected model: %+v", m)
	}
	t.Setenv("ZEE_MODELS_DIR", t.TempDir())
	if Providers()[0].DefaultModel != localmodel.ID110mEN {
		t.Fatal("Parakeet must remain first")
	}
	if st := p.Status(m.ID); st.Ready || !st.Downloadable || st.Detail == "" {
		t.Fatal("TinyASR must be an optional download")
	}
	files := map[string]int64{}
	for _, f := range m.Files {
		files[f.Filename] = f.UnpackedBytes
	}
	for name, size := range files {
		path := filepath.Join(localmodel.Dir(), name)
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}
	}
	if !p.Available() {
		t.Fatal("complete bundle unavailable")
	}
	for name, size := range files {
		path := filepath.Join(localmodel.Dir(), name)
		if err := os.Truncate(path, size-1); err != nil {
			t.Fatal(err)
		}
		if s := p.Status(m.ID); p.Available() || s.Ready || !s.Downloadable {
			t.Fatalf("truncated %s: %+v", name, s)
		}
		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTinyASRSession(t *testing.T) {
	p := providerNamed(t, localmodel.EngineTinyASR)
	if !p.Available() {
		if os.Getenv("ZEE_REQUIRE_TINYASR") == "1" {
			t.Fatal("required TinyASR download unavailable")
		}
		t.Skip("set ZEE_MODELS_DIR to the unpacked TinyASR assets")
	}
	tr := p.New().(*localProvider)
	defer tr.Close()
	if langs := tr.SupportedLanguages(); len(langs) != 3 || langs[0].Code != "" || langs[1].Code != "en" || langs[2].Code != "tr" {
		t.Fatalf("languages %v", langs)
	}
	if tr.GetLanguage() != "" {
		t.Fatal("expected Auto")
	}
	wav, err := os.ReadFile("../test/data/en.wav")
	if err != nil {
		t.Fatal(err)
	}
	auto, err := tr.Transcribe(wav, "wav", "", "")
	if err != nil || auto.Text == "" || auto.Lang != "en" {
		t.Fatalf("auto: %+v, %v", auto, err)
	}
	eng, err := tr.readyEngine()
	if err != nil {
		t.Fatal(err)
	}
	if lang, prob := eng.(languageDetector).LastDetection(); lang != "en" || prob <= 0 {
		t.Fatalf("auto detection: %s %f", lang, prob)
	}
	manual, err := tr.Transcribe(wav, "wav", "en", "")
	if err != nil || manual.Text != auto.Text {
		t.Fatalf("manual: %+v, %v", manual, err)
	}
	if lang, _ := eng.(languageDetector).LastDetection(); lang != "" {
		t.Fatal("manual mode kept stale detection")
	}
	if _, err := tr.Transcribe(wav, "wav", "fr", ""); err == nil {
		t.Fatal("accepted unsupported language")
	}
	for _, lang := range []string{"tr", "en", ""} {
		tr.SetLanguage(lang)
		session, err := tr.NewSession(context.Background(), SessionConfig{})
		if err != nil {
			t.Fatal(err)
		}
		session.Feed(make([]byte, 32000))
		got, err := session.Close()
		if err != nil || !got.NoSpeech || got.Lang != lang {
			t.Fatalf("silent session: noSpeech=%v lang=%q err=%v", got.NoSpeech, got.Lang, err)
		}
	}
	tr.Close()
	eng.Close() // double close is safe
	if _, err := eng.Transcribe([]float32{1}, "", ""); err == nil {
		t.Fatal("freed engine accepted audio")
	}
}

func TestTinyASRRetryLanguage(t *testing.T) {
	e := &tinyASREngine{detected: "tr", prob: 0.4}
	var calls []string
	text, err := e.decodeAuto([]float32{1}, func(pcm []float32, lang string) (string, error) {
		calls = append(calls, lang)
		if lang == "en" && len(pcm) == 1 && pcm[0] == 1 {
			return "hello", nil
		}
		return " ", nil
	})
	if err != nil || text != "hello" || len(calls) != 2 || calls[0] != "tr" || calls[1] != "en" {
		t.Fatalf("retry: %v %q %v", calls, text, err)
	}
	if got := transcriptLang(e, ""); got != "en" {
		t.Fatalf("retry transcript is %q", got)
	}
	if lang, p := e.LastDetection(); lang != "tr" || p != 0.4 {
		t.Fatalf("lost TinyLID prediction %s %f", lang, p)
	}
	if _, err := e.Transcribe(nil, "", ""); err == nil || transcriptLang(e, "") != "" {
		t.Fatal("stale retry leaked to next recording")
	}
}

// Keep the speech sample outside the repository. Use a Turkish 16 kHz mono WAV.
func TestTinyASRTurkish(t *testing.T) {
	path := os.Getenv("ZEE_TINYASR_TR_WAV")
	if path == "" {
		t.Skip("set ZEE_TINYASR_TR_WAV to a Turkish speech sample")
	}
	wav, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tr := providerNamed(t, localmodel.EngineTinyASR).New().(*localProvider)
	defer tr.Close()
	auto, err := tr.Transcribe(wav, "wav", "", "")
	if err != nil || auto.Text == "" || auto.Lang != "tr" {
		t.Fatalf("auto did not return Turkish speech: %v", err)
	}
	eng, err := tr.readyEngine()
	if err != nil {
		t.Fatal(err)
	}
	if lang, _ := eng.(languageDetector).LastDetection(); lang != "tr" {
		t.Fatalf("detected %q, want tr", lang)
	}
	manual, err := tr.Transcribe(wav, "wav", "tr", "")
	if err != nil || manual.Text != auto.Text || manual.Lang != "tr" {
		t.Fatalf("forced Turkish and Auto disagree: %v", err)
	}
}

// Both entry points must acquire the same lock before touching handles.
func TestTinyASRShutdownLock(t *testing.T) {
	for _, op := range []string{"decode", "close"} {
		t.Run(op, func(t *testing.T) {
			e := new(tinyASREngine)
			e.mu.Lock()
			started, done := make(chan struct{}), make(chan struct{})
			go func() {
				close(started)
				defer close(done)
				if op == "close" {
					e.Close()
				} else {
					_, _ = e.Transcribe(nil, "", "")
				}
			}()
			<-started
			select {
			case <-done:
				e.mu.Unlock()
				t.Fatal("entered the engine during inference")
			case <-time.After(25 * time.Millisecond):
			}
			e.mu.Unlock()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("engine stayed blocked")
			}
		})
	}
}
