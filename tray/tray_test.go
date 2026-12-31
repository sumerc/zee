package tray

import (
	"bytes"
	"image"
	"image/png"
	"testing"
	"time"

	"zee/localmodel"
	"zee/transcriber"
)

func TestMenuIconKeepsGlyphCenteredAt16Points(t *testing.T) {
	for _, height := range []int{16, 22, 24, 32} {
		img, err := png.Decode(bytes.NewReader(menuIcon(height)))
		if err != nil {
			t.Fatal(err)
		}
		if img.Bounds() != image.Rect(0, 0, 2*height, 2*height) {
			t.Fatalf("bar %d: unexpected canvas %v", height, img.Bounds())
		}
		var visible image.Rectangle
		for y := range 2 * height {
			for x := range 2 * height {
				if _, _, _, a := img.At(x, y).RGBA(); a != 0 {
					visible = visible.Union(image.Rect(x, y, x+1, y+1))
				}
			}
		}
		if want := img.Bounds().Inset(height - 16); visible != want {
			t.Errorf("bar %d: visible glyph %v, want %v", height, visible, want)
		}
	}
}

func TestLocalModelStatus(t *testing.T) {
	oldModels, oldLang, oldVersion := models, langCode, appVersion
	defer func() { models, langCode, appVersion = oldModels, oldLang, oldVersion }()
	appVersion = "1.0"
	for _, tc := range []struct{ id, lang, want string }{
		{localmodel.ID110mEN, "en", "𝘻𝘦𝘦 — Local · Parakeet 110M · en · 1.0"},
		{localmodel.IDV3Multi, "tr", "𝘻𝘦𝘦 — Local · Parakeet v3 · tr · 1.0"},
		{localmodel.IDWhisperQ5, "", "𝘻𝘦𝘦 — Local · Whisper · Auto · 1.0"},
	} {
		m, ok := localmodel.ByID(tc.id)
		if !ok {
			t.Fatalf("missing model %s", tc.id)
		}
		SetModels([]Model{{Group: "Local", Label: m.Label, Active: true}})
		langCode = tc.lang
		if got := statusText(); got != tc.want {
			t.Errorf("status = %q, want %q", got, tc.want)
		}
	}
}

func TestUpdateProgressDoesNotNeedRecordingLock(t *testing.T) {
	// A native Record click can be waiting on this lock while AppKit
	// needs its main thread to service the next progress update.
	trayMu.Lock()
	defer trayMu.Unlock()
	done := make(chan struct{})
	go func() {
		SetUpdateTitle("Downloading Update · 50%")
		SetUpdateTitle("Check for Updates…")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("updating the menu depends on the recording lock")
	}
}

// TestEffectiveLang covers the language-preference derivation: a model that
// can't offer the user's intended language falls back to its own default, but
// the intent is never mutated — so switching back to a capable model restores
// it. This is the regression guard for the bug where selecting an English-only
// model (e.g. Parakeet) permanently clobbered a saved Auto-detect / Turkish
// choice.
func TestEffectiveLang(t *testing.T) {
	multilingual := []transcriber.Language{{Code: ""}, {Code: "en"}, {Code: "tr"}}
	englishOnly := []transcriber.Language{{Code: "en"}}

	tests := []struct {
		name   string
		intent string
		langs  []transcriber.Language
		want   string
	}{
		{"auto-detect kept on multilingual", "", multilingual, ""},
		{"auto-detect falls back to en on english-only", "", englishOnly, "en"},
		{"turkish kept on multilingual", "tr", multilingual, "tr"},
		{"turkish falls back to en on english-only", "tr", englishOnly, "en"},
		{"english passes through", "en", englishOnly, "en"},
		{"empty language set yields auto-detect", "tr", nil, ""},
	}

	for _, tt := range tests {
		if got := effectiveLang(tt.intent, tt.langs); got != tt.want {
			t.Errorf("%s: effectiveLang(%q, ...) = %q, want %q", tt.name, tt.intent, got, tt.want)
		}
	}
}

// TestEffectiveLangRoundTrip is the crux of the fix: forcing a fallback on an
// English-only model must leave the intent untouched so the next capable model
// gets it back. effectiveLang is pure, so we assert the round-trip at the value
// level.
func TestEffectiveLangRoundTrip(t *testing.T) {
	multilingual := []transcriber.Language{{Code: ""}, {Code: "tr"}}
	englishOnly := []transcriber.Language{{Code: "en"}}

	intent := "tr"
	if got := effectiveLang(intent, englishOnly); got != "en" {
		t.Fatalf("english-only should force en, got %q", got)
	}
	// intent is a plain value the caller preserves; the capable model restores it.
	if got := effectiveLang(intent, multilingual); got != "tr" {
		t.Fatalf("switching back should restore tr, got %q", got)
	}
}
