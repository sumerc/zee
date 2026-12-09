//go:build darwin && arm64

package whisper

import "testing"

// TestRepeats: the loops the sized window produced are found, ordinary
// dictation (short repeats included) is not.
func TestRepeats(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		// a sentence repeated whole
		{"Post edelim ama bir tablo halinde yazarsan çok iyi olur. Post edelim ama bir tablo halinde yazarsan çok iyi olur.", true},
		// the loop restarts mid-text: a 6-word run occurs twice
		{"Ya da bir tane konsol projede vardı ondan da bakabilirsin. Bence Handy'nin bunu nasıl yaptığını koddan anlayabilirsin bence handy'nin bunu nasıl yaptığını", true},
		// a short sentence said twice
		{"Go ahead please. Go ahead please.", true},
		// only the sentence rule sees this: not back to back, under 6 words
		{"Go ahead. Thanks a lot. Go ahead.", true},
		// one word as a sentence three times in a row
		{"User arasında paylaşıldığı için biliyorsun. Biliyorsun. Biliyorsun. Biliyorsun.", true},
		// back to back with no punctuation
		{"Biliyorsun, biliyorsun, biliyorsun, biliyorsun.", true},
		{"Evet evet evet evet evet evet", true},
		{"ok go ahead please go ahead please", true},
		// two words three times in a row is a loop; twice is ordinary Turkish
		{"Bunu yaptın değil mi değil mi değil mi", true},
		{"Bunu yaptın değil mi değil mi?", false},
		// Indic vowel signs are marks: "पिता जी" stays two words, said twice
		{"पिता जी पिता जी", false},
		// ordinary dictation
		{"Bence Handy'nin bunu nasıl yaptığını koddan anlayabilirsin. Ya da VOQL diye bir tane konsol projede vardı.", false},
		// one word twice is speech, not a loop
		{"Evet. Evet. Tamam, gönder.", false},
		// a short phrase twice inside different sentences
		{"Bu arada şunu da ekle. Bu arada testleri de koş.", false},
		{"", false},
	} {
		if got := repeats(tc.text); got != tc.want {
			t.Errorf("repeats(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}
