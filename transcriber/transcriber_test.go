package transcriber

import (
	"encoding/binary"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
	"zee/encoder"
	"zee/localmodel"
)

// TestModelsAreEngineScoped guards the split introduced with Whisper: each local
// provider must expose only its own engine's models, or the tray would offer a
// gguf to the engine that cannot load it.
func TestModelsAreEngineScoped(t *testing.T) {
	for _, tc := range []struct{ engine string }{
		{localmodel.EngineParakeet}, {localmodel.EngineWhisper},
	} {
		for _, m := range localModels(tc.engine) {
			if m.Engine != tc.engine {
				t.Errorf("localModels(%q) returned %q with engine %q", tc.engine, m.ID, m.Engine)
			}
		}
	}
	if len(localModels(localmodel.EngineWhisper)) == 0 {
		t.Error("no whisper models in the registry")
	}
}

// TestNewErrorWhenNoProvider guards the message main.go surfaces verbatim: with
// no key source resolving anything (and no local model), New()'s error must point
// the user at Settings and mention the offline option.
func TestNewErrorWhenNoProvider(t *testing.T) {
	// A developer's installed models would make New start a background load.
	t.Setenv("ZEE_MODELS_DIR", t.TempDir())
	os.Unsetenv("ZEE_FAKE_TEXT")
	SetKeySource(func(string) string { return "" })
	t.Cleanup(func() { SetKeySource(func(string) string { return "" }) })

	_, err := New()
	if err == nil {
		t.Fatal("New() succeeded without a model or API key")
	}
	for _, want := range []string{"Settings", "offline"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("New() error %q missing %q", err.Error(), want)
		}
	}
}

// TestKeySourceGatesCloudProvider verifies the injected key source drives cloud
// availability: a provider is unavailable with no key and available once the
// source returns one.
func TestKeySourceGatesCloudProvider(t *testing.T) {
	t.Cleanup(func() { SetKeySource(func(string) string { return "" }) })

	SetKeySource(func(string) string { return "" })
	groq := providerNamed(t, "groq")
	if groq.Available() {
		t.Error("groq should be unavailable with no key")
	}

	SetKeySource(func(p string) string {
		if p == "groq" {
			return "gsk_x"
		}
		return ""
	})
	groq = providerNamed(t, "groq")
	if !groq.Available() {
		t.Error("groq should be available once the key source resolves its key")
	}
	if providerNamed(t, "openai").Available() {
		t.Error("openai should stay unavailable (key source returns its key only for groq)")
	}
}

func TestRemovedKeyKeepsAudioWithoutCreatingCloudClient(t *testing.T) {
	previous := keySource
	SetKeySource(func(string) string { return "" })
	t.Cleanup(func() { SetKeySource(previous) })
	for _, tc := range []struct {
		name   string
		models []ModelInfo
		format string
	}{
		{"groq", GroqModels, "mp3"},
		{"deepgram", DeepgramModels, "wav"},
		{"openai", OpenAIModels, "mp3"},
		{"mistral", MistralModels, "mp3"},
		{"elevenlabs", ElevenLabsModels, "mp3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := cloudProvider(tc.name, tc.name, tc.models, false, func(string) Transcriber {
				t.Fatal("constructed a network client without a key")
				return nil
			})
			tr := p.New()
			if tr.Name() != tc.name || tr.GetModel() != tc.models[0].ID || len(tr.SupportedLanguages()) == 0 {
				t.Fatal("missing provider metadata after key removal")
			}
			sess, err := tr.NewSession(t.Context(), SessionConfig{Format: "mp3@16", Stream: tc.models[0].Stream})
			if err != nil {
				t.Fatal(err)
			}
			sess.Feed(make([]byte, 32000))
			result, err := sess.Close()
			if err == nil || !strings.Contains(err.Error(), "API key") {
				t.Fatalf("want missing key error, got %v", err)
			}
			if result.AudioFormat != tc.format || len(result.AudioData) <= 44 {
				t.Fatalf("missing recovery audio: %s, %d bytes", result.AudioFormat, len(result.AudioData))
			}
		})
	}
}

func providerNamed(t *testing.T, name string) ProviderInfo {
	t.Helper()
	for _, p := range Providers() {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("provider %q not found", name)
	return ProviderInfo{}
}

func TestNetworkMetricsSum(t *testing.T) {
	m := &NetworkMetrics{
		ConnWait:   10 * time.Millisecond,
		DNS:        20 * time.Millisecond,
		TCP:        30 * time.Millisecond,
		TLS:        40 * time.Millisecond,
		ReqHeaders: 5 * time.Millisecond,
		ReqBody:    15 * time.Millisecond,
		TTFB:       50 * time.Millisecond,
		Download:   25 * time.Millisecond,
	}
	got := m.Sum()
	want := 195 * time.Millisecond
	if got != want {
		t.Errorf("Sum() = %v, want %v", got, want)
	}
}

func TestFirstNonEmpty(t *testing.T) {
	h := http.Header{}
	h.Set("X-Rate-Limit", "100")

	if got := firstNonEmpty(h, "X-Missing", "X-Rate-Limit"); got != "100" {
		t.Errorf("got %q, want %q", got, "100")
	}
	if got := firstNonEmpty(h, "X-A", "X-B"); got != "?" {
		t.Errorf("got %q, want %q", got, "?")
	}
}

func TestApiFormatFromConfig(t *testing.T) {
	for _, tt := range []struct{ input, want string }{
		{"flac", "flac"},
		{"mp3@16", "mp3"},
		{"mp3@64", "mp3"},
	} {
		t.Run(tt.input, func(t *testing.T) {
			if got := apiFormatFromConfig(tt.input); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNewEncoder(t *testing.T) {
	for _, format := range []string{"mp3@16", "mp3@64", "flac"} {
		t.Run(format, func(t *testing.T) {
			enc, err := newEncoder(format)
			if err != nil {
				t.Fatalf("newEncoder(%q): %v", format, err)
			}
			if enc == nil {
				t.Fatalf("newEncoder(%q) returned nil", format)
			}
		})
	}
	t.Run("unknown", func(t *testing.T) {
		if _, err := newEncoder("ogg"); err == nil {
			t.Error("expected error for unknown format")
		}
	})
}

func TestBatchSessionFeedAndClose(t *testing.T) {
	fakeFn := func(audio []byte, format, lang, hints string) (*Result, error) {
		return &Result{
			Text:    "hello world",
			Metrics: &NetworkMetrics{TTFB: 10 * time.Millisecond},
		}, nil
	}

	cfg := SessionConfig{Format: "mp3@16"}
	bs, err := newBatchSession(cfg, fakeFn)
	if err != nil {
		t.Fatalf("newBatchSession: %v", err)
	}

	// Drain updates — channel closed by Close()
	go func() {
		for range bs.Updates() {
		}
	}()

	nSamples := encoder.BlockSize + encoder.BlockSize/2
	pcm := make([]byte, nSamples*2)
	for i := range nSamples {
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(i%1000))
	}

	bs.Feed(pcm)

	result, err := bs.Close()
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if result.Text != "hello world" {
		t.Errorf("Text = %q, want %q", result.Text, "hello world")
	}
	if !result.HasText {
		t.Error("HasText should be true")
	}
	if result.Batch == nil {
		t.Fatal("Batch should be non-nil")
	}
	if result.Batch.AudioLengthS <= 0 {
		t.Error("AudioLengthS should be positive")
	}
}

// TestLangCode: every form a provider reports a language in maps to ISO 639-1.
func TestLangCode(t *testing.T) {
	for in, want := range map[string]string{
		"tr":      "tr", // Deepgram, Mistral
		"tur":     "tr", // ElevenLabs (ISO 639-3)
		"eng":     "en",
		"Turkish": "tr", // Groq Whisper's verbose_json
		"english": "en",
		" fr ":    "fr",
		"":        "",
		"xx":      "",
		"Klingon": "",
	} {
		if got := langCode(in); got != want {
			t.Errorf("langCode(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestBatchSessionLang: a forced language wins; with auto-detect the
// provider's detection is normalized; an unknown one is left out.
func TestBatchSessionLang(t *testing.T) {
	for _, tc := range []struct{ forced, detected, want string }{
		{"en", "Turkish", "en"},
		{"", "Turkish", "tr"},
		{"", "tur", "tr"},
		{"", "", ""},
	} {
		fakeFn := func(audio []byte, format, lang, hints string) (*Result, error) {
			return &Result{Text: "x", Lang: tc.detected, Metrics: &NetworkMetrics{}}, nil
		}
		bs, err := newBatchSession(SessionConfig{Format: "mp3@16", Language: tc.forced}, fakeFn)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for range bs.Updates() {
			}
		}()
		bs.Feed(make([]byte, encoder.BlockSize*2))
		r, err := bs.Close()
		if err != nil {
			t.Fatal(err)
		}
		if r.Lang != tc.want {
			t.Errorf("forced=%q detected=%q: Lang = %q, want %q", tc.forced, tc.detected, r.Lang, tc.want)
		}
	}
}
