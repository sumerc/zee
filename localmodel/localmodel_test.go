package localmodel

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestSourceURL: a model with a Source downloads from it, pinned to a commit
// so its SHA256 cannot drift; the rest come from the models release.
func TestSourceURL(t *testing.T) {
	for _, m := range All() {
		if m.Source == "" {
			if want := baseURL + m.Filename; m.URL() != want {
				t.Errorf("%s: URL = %q, want %q", m.ID, m.URL(), want)
			}
			continue
		}
		if m.URL() != m.Source || !strings.HasSuffix(m.Source, "/"+m.Filename) {
			t.Errorf("%s: URL = %q, want Source ending in /%s", m.ID, m.URL(), m.Filename)
		}
		if !regexp.MustCompile(`/resolve/[0-9a-f]{40}/`).MatchString(m.Source) {
			t.Errorf("%s: Source %q is not pinned to a commit", m.ID, m.Source)
		}
	}
}

// TestRemoveStaleParts: part files left by killed downloads go, of any model;
// one a running download still writes to stays, and so do other files.
func TestRemoveStaleParts(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, ".m.gguf.1.part")
	live := filepath.Join(dir, ".m.gguf.2.part")
	other := filepath.Join(dir, ".n.gguf.3.part")
	model := filepath.Join(dir, "m.gguf")
	for _, f := range []string{old, live, other, model} {
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-2 * stallTimeout)
	for _, f := range []string{old, other, model} {
		if err := os.Chtimes(f, past, past); err != nil {
			t.Fatal(err)
		}
	}
	removeStaleParts(dir)
	for f, want := range map[string]bool{old: false, live: true, other: false, model: true} {
		if _, err := os.Stat(f); (err == nil) != want {
			t.Errorf("%s exists = %v, want %v", filepath.Base(f), err == nil, want)
		}
	}
}
