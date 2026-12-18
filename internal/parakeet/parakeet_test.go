//go:build darwin && arm64

package parakeet

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zee/audio"
	"zee/localmodel"
)

// With -race, Metal also checks for live buffers when the test process exits.
func TestSharedBackendLifetime(t *testing.T) {
	m, _ := localmodel.ByID(localmodel.ID110mEN)
	if !localmodel.Present(m) {
		t.Skip("Parakeet model not downloaded")
	}
	wav, err := os.ReadFile("../../test/data/en.wav")
	if err != nil {
		t.Fatal(err)
	}
	pcm, err := audio.WAVToPCM(wav)
	if err != nil {
		t.Fatal(err)
	}
	open := func() *Ctx {
		t.Helper()
		c, err := New(localmodel.Path(m))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		return c
	}
	check := func(c *Ctx) {
		t.Helper()
		text, err := c.Transcribe(audio.PCMToF32(pcm), DecoderDefault)
		if err != nil || !strings.Contains(strings.ToLower(text), "fox") {
			t.Fatalf("transcription = %q, %v, want fox", text, err)
		}
	}

	first, second := open(), open()
	first.Close()
	first.Close()
	if _, err := New(filepath.Join(t.TempDir(), "missing.gguf")); err == nil {
		t.Fatal("loaded a missing model")
	}
	check(second)
	second.Close()
	check(open()) // a new model can recreate the backend after shutdown
}
