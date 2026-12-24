package llama

import (
	"os"
	"strings"
	"testing"
)

// TestGenerate loads the GGUF named by ZEE_LLAMA_MODEL and checks one Gemma 4
// turn comes back as plain text, ended by the model (a reply cut off before
// end-of-generation is an error). Skipped when the model is not on disk.
func TestGenerate(t *testing.T) {
	path := os.Getenv("ZEE_LLAMA_MODEL")
	if path == "" || !Available() {
		t.Skip("ZEE_LLAMA_MODEL not set or llama not compiled in")
	}
	m, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	prompt := "<|turn>system\nReply with the cleaned text only.<turn|>\n<|turn>user\n<transcript>\nhello their how are you\n</transcript><turn|>\n<|turn>model\n"
	var replies [2]string
	for i := range replies {
		out, err := m.Generate(prompt, 64, 0)
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(out) == "" {
			t.Fatal("empty reply")
		}
		replies[i] = out
		t.Logf("reply: %q", out)
	}
	// Greedy decoding is deterministic: a second reply that differs saw the
	// first one's KV cache.
	if replies[0] != replies[1] {
		t.Errorf("replies differ: %q, %q", replies[0], replies[1])
	}
	// An extreme bias keeps the model on transcript tokens, excluding the
	// end token. Reusing the cached prompt must not reuse the sampler.
	if _, err := m.Generate(prompt, 64, 1000); err == nil || !strings.Contains(err.Error(), "token limit") {
		t.Fatalf("strong copy bias: got %v, want token limit", err)
	}
	if out, err := m.Generate(prompt, 64, 0); err != nil || out != replies[0] {
		t.Errorf("after biased generation: got %q, %v, want %q", out, err, replies[0])
	}
	if out, err := m.Generate(prompt, 2, 0); err == nil {
		t.Errorf("a reply cut off at 2 tokens returned %q, want an error", out)
	}
	pages, cold := m.Touch()
	if pages <= 0 {
		t.Errorf("Touch() pages = %d, want > 0", pages)
	}
	t.Logf("touch: pages=%d cold=%d", pages, cold)
}
