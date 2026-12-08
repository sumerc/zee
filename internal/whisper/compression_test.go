//go:build darwin && arm64

package whisper

import (
	"strings"
	"testing"
)

// TestCompressionRatio checks the repetition test against the threshold: one
// sentence passes, the same sentence looped fails.
func TestCompressionRatio(t *testing.T) {
	sentence := "Let us post it, but a table would be much better."
	for _, tc := range []struct {
		name string
		text string
		over bool
	}{
		{"one sentence", sentence, false},
		{"a sentence 8 times", strings.Repeat(sentence+" ", 8), true},
		{"a sentence 4 times", strings.Repeat(sentence+" ", 4), true},
		{"a two-word phrase 10 times", strings.Repeat("abone ol ", 10), true},
		{"empty", "", false},
	} {
		r := compressionRatio(tc.text)
		if got := r > compressionRatioThreshold; got != tc.over {
			t.Errorf("%s: ratio %.2f, over %.1f = %v, want %v", tc.name, r, compressionRatioThreshold, got, tc.over)
		}
	}
}
