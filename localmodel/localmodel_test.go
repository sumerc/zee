package localmodel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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

// TestDownloadCancel: a cancelled download returns ctx's error, leaves no
// model, and keeps its .part file to resume from.
func TestDownloadCancel(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, 1024))
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()
	dir := t.TempDir()
	t.Setenv("ZEE_MODELS_DIR", dir)
	m := Model{Filename: "x.gguf", SizeBytes: 1 << 20, Source: srv.URL}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	if err := DownloadContext(ctx, m, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if Present(m) {
		t.Fatal("model present after a cancel")
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 || left[0].Name() != ".x.gguf.part" {
		t.Fatalf("left behind: %v, want only .x.gguf.part", left)
	}
}

// TestDownloadResume: a download resumes from resumeOverlap before the end
// of its .part file, so a bad tail is fetched again; a server that ignores
// Range still gives the right file; a stale random-named temp file goes.
func TestDownloadResume(t *testing.T) {
	data := make([]byte, 3*resumeOverlap+12345)
	for i := range data {
		data[i] = byte(i * 7)
	}
	sum := sha256.Sum256(data)
	for _, ranges := range []bool{true, false} {
		var gotRange string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotRange = r.Header.Get("Range")
			if !ranges {
				r.Header.Del("Range")
			}
			http.ServeContent(w, r, "x.gguf", time.Time{}, bytes.NewReader(data))
		}))
		dir := t.TempDir()
		t.Setenv("ZEE_MODELS_DIR", dir)
		m := Model{Filename: "x.gguf", SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), Source: srv.URL}

		// A stopped download: the first 2.5 overlaps, with a torn tail.
		have := 2*resumeOverlap + resumeOverlap/2
		part := append([]byte(nil), data[:have]...)
		for i := have - 100; i < have; i++ {
			part[i] = 0xFF
		}
		os.WriteFile(filepath.Join(dir, ".x.gguf.part"), part, 0o644)
		os.WriteFile(filepath.Join(dir, ".x.gguf.123.part"), []byte("old"), 0o644)
		if Partial(m) != int64(have) {
			t.Errorf("Partial = %d, want %d", Partial(m), have)
		}

		var last float64
		if err := DownloadContext(context.Background(), m, func(f float64) { last = f }); err != nil {
			t.Fatalf("ranges=%v: %v", ranges, err)
		}
		srv.Close()
		if want := fmt.Sprintf("bytes=%d-", have-resumeOverlap); gotRange != want {
			t.Errorf("ranges=%v: Range = %q, want %q", ranges, gotRange, want)
		}
		if got, _ := os.ReadFile(Path(m)); !bytes.Equal(got, data) {
			t.Errorf("ranges=%v: the file differs from the source", ranges)
		}
		if left, _ := os.ReadDir(dir); len(left) != 1 {
			t.Errorf("ranges=%v: left behind: %v", ranges, left)
		}
		if last != 1 {
			t.Errorf("ranges=%v: last progress %v, want 1", ranges, last)
		}
	}
}
