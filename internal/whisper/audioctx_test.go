//go:build darwin && arm64

package whisper

import "testing"

// TestAudioCtxFor checks the encoder window sizing without a model. Its
// argument is a sample count at 16 kHz (len(pcm)), not seconds or bytes.
func TestAudioCtxFor(t *testing.T) {
	const s = sampleRate // samples per second
	for _, tc := range []struct {
		name    string
		samples int
		want    int
	}{
		{"empty", 0, 384},
		{"1 s, under the floor", 1 * s, 384},
		{"last sample at the floor", 94523, 384},    // ceil(94523*65/16000) = 384
		{"first sample over the floor", 94524, 385}, // ceil(94524*65/16000) = 385
		{"6 s", 6 * s, 390},
		{"last sample under the cap", 369230, 1500}, // ceil(369230*65/16000) = 1500
		{"23.1 s, over the cap", 23*s + s/10, 1500},
		{"60 s", 60 * s, 1500},
	} {
		if got := audioCtxFor(tc.samples); got != tc.want {
			t.Errorf("%s: audioCtxFor(%d) = %d, want %d", tc.name, tc.samples, got, tc.want)
		}
	}
}
