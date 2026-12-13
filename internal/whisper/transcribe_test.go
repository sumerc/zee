//go:build darwin && arm64

package whisper_test

import (
	"os"
	"strings"
	"testing"

	"zee/audio"
	"zee/internal/whisper"
	"zee/localmodel"
)

// TestTranscribeKnownClips is a correctness guard, not a benchmark. It exists
// because a wrong whisper_full parameter does not fail — it returns fluent
// garbage. A dynamic audio_ctx turned "the quick brown fox jumps" into ",, I'm"
// while still passing every build, vet and timing check, so the only way to
// catch that class of bug is to assert on the words themselves.
//
// The integration job requires the model. Model-free unit tests can skip.
func TestTranscribeKnownClips(t *testing.T) {
	m, ok := localmodel.ByID(localmodel.IDWhisperQ5)
	if !ok {
		t.Fatal("whisper model missing from the registry")
	}
	if !localmodel.Present(m) {
		if os.Getenv("ZEE_REQUIRE_WHISPER_MODEL") == "1" {
			t.Fatalf("Whisper model missing or incomplete at %s", localmodel.Path(m))
		}
		t.Skipf("%s not downloaded (run make download-models)", m.ID)
	}

	ctx, err := whisper.New(localmodel.Path(m))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	defer ctx.Close()

	for _, tc := range []struct {
		clip  string
		words []string
	}{
		{"../../test/data/short.wav", []string{"testing"}},
		{"../../test/data/en.wav", []string{"quick", "brown", "fox"}},
	} {
		t.Run(tc.clip, func(t *testing.T) {
			got, err := ctx.Transcribe(loadClip(t, tc.clip), "en", "")
			if err != nil {
				t.Fatalf("transcribe: %v", err)
			}
			wantWords(t, got, tc.words)
		})
	}

	// A long clip, then a short one, on the same context: the encoder window
	// shrinks from the 30 s maximum to the floor. Before whisper.cpp e4acdfdf,
	// flash attention then read K/V padded to a multiple of 256 and attended
	// to what the long clip left there, and the short clip came back garbled.
	// Every clip above gets the floor, so only this sequence changes audio_ctx
	// between calls.
	t.Run("shrink after a long clip", func(t *testing.T) {
		en := loadClip(t, "../../test/data/en.wav")
		short := loadClip(t, "../../test/data/short.wav")
		long := make([]float32, 25*16000) // en.wav, then silence to 25 s
		copy(long, en)

		acLong, acShort := whisper.AudioCtxFor(len(long)), whisper.AudioCtxFor(len(short))
		t.Logf("audio_ctx: long clip %d, then short clip %d", acLong, acShort)
		if acLong <= acShort {
			t.Fatalf("audio_ctx %d then %d does not shrink: audioCtxFor no longer sizes the window to the clip", acLong, acShort)
		}

		got, err := ctx.Transcribe(long, "en", "")
		if err != nil {
			t.Fatalf("transcribe long: %v", err)
		}
		t.Logf("long clip: %q", got)
		wantWords(t, got, []string{"fox"})

		got, err = ctx.Transcribe(short, "en", "")
		if err != nil {
			t.Fatalf("transcribe short: %v", err)
		}
		t.Logf("short clip: %q", got)
		wantWords(t, got, []string{"testing"})
	})

	t.Run("masked attention after an aligned window", func(t *testing.T) {
		// At 769 frames the last 63 keys in the 832-row K/V views are padding.
		// Decode another clip at 832 to write those rows, then return to 769.
		en := loadClip(t, "../../test/data/en.wav")
		short := loadClip(t, "../../test/data/short.wav")
		decode := func(pcm []float32, frames int) string {
			t.Helper()
			text, err := ctx.TranscribeAt(pcm, "en", frames)
			if err != nil {
				t.Fatalf("audio_ctx=%d: %v", frames, err)
			}
			return text
		}

		first := decode(en, 769)
		wantWords(t, first, []string{"fox"})
		wantWords(t, decode(short, 832), []string{"testing"})
		if again := decode(en, 769); again != first {
			t.Errorf("previous clip changed the transcript from %q to %q", first, again)
		}
	})
}

// loadClip reads a checked-in 16 kHz mono WAV as whisper's float32 PCM.
func loadClip(t *testing.T, path string) []float32 {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	pcm, err := audio.WAVToPCM(raw)
	if err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return audio.PCMToF32(pcm)
}

// wantWords fails t when the transcript lacks one of words.
func wantWords(t *testing.T, got string, words []string) {
	t.Helper()
	lower := strings.ToLower(got)
	for _, w := range words {
		if !strings.Contains(lower, w) {
			t.Errorf("transcript %q missing %q — whisper is producing garbage; "+
				"check the whisper_full params (audio_ctx especially)", got, w)
		}
	}
}
