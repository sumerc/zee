package localmodel

import (
	"bytes"
	"compress/gzip"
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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestSourceURL: a model with a Source downloads from it, pinned to a commit
// so its SHA256 cannot drift; the rest come from the models release.
func TestSourceURL(t *testing.T) {
	for _, group := range All() {
		files := group.Files
		if len(files) == 0 {
			files = []Model{group}
		}
		for _, m := range files {
			filename := m.Filename
			if m.UnpackedBytes > 0 {
				filename += ".gz"
			}
			if m.Source == "" {
				if want := baseURL + m.Filename; m.URL() != want {
					t.Errorf("%s: URL = %q, want %q", m.ID, m.URL(), want)
				}
				continue
			}
			if m.URL() != m.Source || !strings.HasSuffix(m.Source, "/"+filename) {
				t.Errorf("%s: URL = %q, want Source ending in /%s", m.ID, m.URL(), m.Filename)
			}
			if !regexp.MustCompile(`/resolve/[0-9a-f]{40}/`).MatchString(m.Source) {
				t.Errorf("%s: Source %q is not pinned to a commit", m.ID, m.Source)
			}
		}
	}
}

// testData is a model file of n bytes, with its SHA256.
func testData(n int) ([]byte, string) {
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(i * 7)
	}
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:])
}

// serveData serves data with Range support; t ends the server.
func serveData(t *testing.T, data []byte) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "x.gguf", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// partSize is the size of m's .part file, -1 when there is none.
func partSize(m Model) int64 {
	fi, err := os.Stat(partPath(m))
	if err != nil {
		return -1
	}
	return fi.Size()
}

// TestDownloadCancel: a stopped download ends with ctx's error, is no longer
// listed, leaves no model, and keeps its .part file to resume from.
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
	m := Model{ID: "cancel", Filename: "x.gguf", SizeBytes: 1 << 20, Source: srv.URL}
	j := start(m)
	<-started
	Stop(m.ID)
	<-j.done
	if !errors.Is(j.err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", j.err)
	}
	if _, listed := Downloads()[m.ID]; listed {
		t.Error("a stopped download is still listed")
	}
	if Present(m) {
		t.Fatal("model present after a cancel")
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 || left[0].Name() != ".x.gguf.part" {
		t.Fatalf("left behind: %v, want only .x.gguf.part", left)
	}
}

// TestCancelThenResume: Resume right after Cancel, while the stopped
// download still holds its file, waits for it instead of failing as
// "downloading in another window", and shows what is on disk at once, not 0.
func TestCancelThenResume(t *testing.T) {
	data, sum := testData(3*resumeOverlap + 12345)
	t.Setenv("ZEE_MODELS_DIR", t.TempDir())
	m := Model{ID: "resume-quick", Filename: "x.gguf", SizeBytes: int64(len(data)), SHA256: sum, Source: serveData(t, data).URL}

	// The stopped download: it still has its .part file open and locked.
	have := 2 * resumeOverlap
	f, err := os.OpenFile(partPath(m), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(data[:have])
	if err := lockFile(f); err != nil {
		t.Fatal(err)
	}
	prev := &job{m: m, cancel: func() {}, done: make(chan struct{}), stopped: true}
	jobsMu.Lock()
	jobs[m.ID] = prev
	jobsMu.Unlock()

	j := start(m)
	if st := Downloads()[m.ID]; st.Done != int64(have) {
		t.Errorf("a resumed download shows %d bytes, want the %d on disk", st.Done, have)
	}
	time.Sleep(100 * time.Millisecond)
	if st := Downloads()[m.ID]; st.Err != nil {
		t.Fatalf("resume while the stopped download holds the file: %v", st.Err)
	}
	f.Close()
	close(prev.done)
	<-j.done
	if j.err != nil {
		t.Fatalf("resume: %v", j.err)
	}
	if got, _ := os.ReadFile(Path(m)); !bytes.Equal(got, data) {
		t.Error("the file differs from the source")
	}
}

// TestFailedResumeKeepsPart: a resume that fails before the server sends
// anything (HTTP 503, server gone) keeps every byte of the .part file.
func TestFailedResumeKeepsPart(t *testing.T) {
	data, sum := testData(3 * resumeOverlap)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	t.Setenv("ZEE_MODELS_DIR", t.TempDir())
	m := Model{ID: "resume-fail", Filename: "x.gguf", SizeBytes: int64(len(data)), SHA256: sum, Source: srv.URL}
	have := int64(2*resumeOverlap + 100)
	if err := os.WriteFile(partPath(m), data[:have], 0o644); err != nil {
		t.Fatal(err)
	}
	for _, how := range []string{"503", "offline"} {
		if how == "offline" {
			srv.Close()
		}
		if err := Download(m, nil); err == nil {
			t.Fatalf("%s: no error", how)
		}
		if got := partSize(m); got != have {
			t.Errorf("%s: .part is %d bytes after the failed resume, want %d", how, got, have)
		}
	}
	srv.Close()
}

// TestLockHeldThroughRename: the .part file stays locked until the model is
// renamed into place, so a second downloader that opened it cannot lock it
// and cut the finished model. Once it can lock it, it sees that the file it
// holds is no longer the .part file (os.SameFile) and leaves the installed
// model, and the new .part file of a third download, alone.
func TestLockHeldThroughRename(t *testing.T) {
	data, sum := testData(resumeOverlap + 10)
	t.Setenv("ZEE_MODELS_DIR", t.TempDir())
	m := Model{ID: "rename", Filename: "x.gguf", SizeBytes: int64(len(data)), SHA256: sum, Source: serveData(t, data).URL}
	if err := os.WriteFile(partPath(m), data[:10], 0o644); err != nil {
		t.Fatal(err)
	}

	// The second downloader opens the .part file the first one then writes,
	// and waits there, before its lock, until the first is done.
	opened, release := make(chan struct{}), make(chan struct{})
	var opens atomic.Int32
	afterOpen = func() {
		if opens.Add(1) == 1 {
			close(opened)
			<-release
		}
	}
	defer func() { afterOpen = nil }()
	second := make(chan error, 1)
	go func() {
		var got atomic.Int64
		second <- download(context.Background(), m, &got)
	}()
	<-opened

	held, err := os.OpenFile(partPath(m), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	renamed := false
	afterRename = func() {
		renamed = true
		if lockFile(held) == nil {
			t.Error("the file is unlocked once renamed: a second downloader could cut it")
		}
	}
	defer func() { afterRename = nil }()
	if err := Download(m, nil); err != nil {
		t.Fatal(err)
	}
	if !renamed {
		t.Fatal("afterRename did not run")
	}

	// A third download has started a new .part file meanwhile.
	third := []byte("third")
	if err := os.WriteFile(partPath(m), third, 0o644); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-second; err != nil {
		t.Fatalf("second download: %v", err)
	}
	if b, _ := os.ReadFile(Path(m)); !bytes.Equal(b, data) {
		t.Error("the installed model changed after the second download")
	}
	if b, err := os.ReadFile(partPath(m)); err != nil || !bytes.Equal(b, third) {
		t.Errorf("the third download's .part file: %q, %v; want it kept", b, err)
	}
}

// TestRemoveOrphanParts: a download removes the .part files no model can
// resume from (a model dropped from the registry, the earlier random-named
// scheme) and keeps the parts of the registry's models and one that another
// process holds locked.
func TestRemoveOrphanParts(t *testing.T) {
	data, sum := testData(1000)
	dir := t.TempDir()
	t.Setenv("ZEE_MODELS_DIR", dir)
	m := Model{ID: "orphans", Filename: "x.gguf", SizeBytes: int64(len(data)), SHA256: sum, Source: serveData(t, data).URL}
	current := filepath.Base(partPath(Default()))
	original := models
	models = append(slices.Clone(models), Model{ID: "group", Files: []Model{{Filename: "other.tzf"}}})
	defer func() { models = original }()
	for _, n := range []string{current, ".other.tzf.part", ".dropped-q4.gguf.part", ".x.gguf.123.part", ".busy.gguf.part", "notes.part"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("part"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	busy, err := os.Open(filepath.Join(dir, ".busy.gguf.part"))
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	if err := lockFile(busy); err != nil {
		t.Fatal(err)
	}

	if err := Download(m, nil); err != nil {
		t.Fatal(err)
	}
	var left []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		left = append(left, e.Name())
	}
	want := []string{current, ".other.tzf.part", ".busy.gguf.part", "notes.part", "x.gguf"}
	slices.Sort(want)
	if !slices.Equal(left, want) {
		t.Errorf("left %v, want %v", left, want)
	}
}

// TestDownloadResume: a download resumes from resumeOverlap before the end
// of its .part file, so a bad tail is fetched again; a server that ignores
// Range still gives the right file; a stale random-named temp file goes.
func TestDownloadResume(t *testing.T) {
	data, sum := testData(3*resumeOverlap + 12345)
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
		m := Model{ID: "resume", Filename: "x.gguf", SizeBytes: int64(len(data)), SHA256: sum, Source: srv.URL}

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
		if err := Download(m, func(f float64) { last = f }); err != nil {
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

func TestSyncBundledRevisions(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m := Model{Filename: "speech.bin", SizeBytes: 3}
	setVersion := func(data string) {
		sum := sha256.Sum256([]byte(data))
		m.SHA256 = hex.EncodeToString(sum[:])
	}
	sync := func() {
		t.Helper()
		if err := syncModel(m, src, dst); err != nil {
			t.Fatal(err)
		}
	}
	from, to := filepath.Join(src, m.Filename), filepath.Join(dst, m.Filename)
	optional := filepath.Join(dst, "optional.bin")
	write(optional, "mine")
	write(from, "old")
	setVersion("old")
	sync()
	old, err := os.Stat(to)
	if err != nil {
		t.Fatal(err)
	}
	sync()
	if err := os.Remove(filepath.Join(dst, "."+m.Filename+".sha256")); err != nil {
		t.Fatal(err)
	}
	sync() // adopt an existing install
	if same, err := os.Stat(to); err != nil || !os.SameFile(old, same) {
		t.Fatal("unchanged weights replaced")
	}
	setVersion("new")
	if err := syncModel(m, src, dst); err == nil {
		t.Fatal("bad bundle accepted")
	}
	if data, _ := os.ReadFile(to); string(data) != "old" {
		t.Fatal("lost working model on failure")
	}
	write(from, "new")
	sync()
	if data, _ := os.ReadFile(to); string(data) != "new" {
		t.Fatal("same-size revision missed")
	}
	write(to, "x")
	sync()
	if data, _ := os.ReadFile(to); string(data) != "new" {
		t.Fatal("truncated file not repaired")
	}
	if data, _ := os.ReadFile(optional); string(data) != "mine" {
		t.Fatal("optional model changed")
	}
}

func TestGroupedDownload(t *testing.T) {
	t.Setenv("ZEE_MODELS_DIR", t.TempDir())
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	_, _ = z.Write([]byte("unpacked"))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	sum := sha256.Sum256(data)
	first := Model{Filename: "one", SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), UnpackedBytes: 8, Source: serveData(t, data).URL}
	second := first
	second.Filename = "two"
	wait := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(wait)
		<-r.Context().Done()
	}))
	defer srv.Close()
	second.Source = srv.URL
	group := Model{ID: "group", SizeBytes: 2 * first.SizeBytes, Files: []Model{first, second}}
	j := start(group)
	select {
	case <-wait:
	case <-j.done:
		t.Fatalf("second request not started: %v", j.err)
	}
	status := Downloads()[group.ID]
	Stop(group.ID)
	<-j.done
	if status.Done != first.SizeBytes || status.Total != group.SizeBytes || Present(group) || !Present(first) || Partial(group) != first.SizeBytes {
		t.Fatalf("lost group progress: %+v", status)
	}
	group.Files[0].Source = "invalid"
	group.Files[1].Source = first.Source
	group.Files[1].SHA256 = "invalid"
	if err := Download(group, nil); err == nil || Present(second) {
		t.Fatal("accepted bad checksum")
	}
	group.Files[1].SHA256 = first.SHA256
	group.Files[1].UnpackedBytes = 7
	if err := Download(group, nil); err == nil || Present(second) {
		t.Fatal("accepted oversized gzip")
	}
	group.Files[1].UnpackedBytes = 8
	if err := os.WriteFile(partPath(second)+".unpack", []byte("incomplete"), 0600); err != nil {
		t.Fatal(err)
	}
	// Force failure before the HTTP request, even on a nearly empty disk.
	if checkDiskSpace(Dir(), 1<<60) != nil {
		group.Files[1].UnpackedBytes = 1 << 60
		if err := Download(group, nil); err == nil || !strings.Contains(err.Error(), "disk space") {
			t.Fatalf("expected free space failure: %v", err)
		}
		group.Files[1].UnpackedBytes = 8
		if _, err := os.Stat(partPath(second) + ".unpack"); !os.IsNotExist(err) {
			t.Fatalf("interrupted output still on disk: %v", err)
		}
	}
	// The previous expansion failed after the full transfer. No network
	// access is necessary to verify and install the cached bytes.
	if n := Partial(group); n != group.SizeBytes {
		t.Fatalf("complete archive not shown for resume: %d", n)
	}
	group.Files[1].Source = "invalid"
	if err := Download(group, nil); err != nil || !Present(group) {
		t.Fatalf("offline resume: %v", err)
	}
	if _, err := os.Stat(partPath(second)); !os.IsNotExist(err) {
		t.Fatalf("complete part left behind: %v", err)
	}
	if n := Partial(group); n != 0 {
		t.Fatalf("installed group still resumable: %d", n)
	}
	for _, f := range group.Files {
		b, err := os.ReadFile(Path(f))
		if err != nil || string(b) != "unpacked" {
			t.Fatalf("installed file %s: %v", f.Filename, err)
		}
	}
}

func TestDownloadSpace(t *testing.T) {
	for _, unpacked := range []int64{0, 5 << 20} {
		m := Model{SizeBytes: 4 << 20, UnpackedBytes: unpacked}
		for part, missing := range map[int64]int64{0: 4 << 20, 2 << 20: 2 << 20, 4 << 20: 0, 5 << 20: 0} {
			if got := m.spaceNeeded(part); got != missing+unpacked {
				t.Fatalf("part %d, unpack %d: got %d", part, unpacked, got)
			}
		}
	}
}

func TestDamagedCompleteArchiveRestarts(t *testing.T) {
	t.Setenv("ZEE_MODELS_DIR", t.TempDir())
	// Keep the corrupted prefix outside the overlap of a normal Range retry.
	raw, _ := testData(2*resumeOverlap + 1)
	var buf bytes.Buffer
	z, err := gzip.NewWriterLevel(&buf, gzip.NoCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := z.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	sum := sha256.Sum256(data)
	m := Model{ID: "retry", Filename: "retry", SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), UnpackedBytes: int64(len(raw)), Source: serveData(t, data).URL}
	corrupt := bytes.Clone(data)
	corrupt[0] ^= 1
	if err := os.WriteFile(partPath(m), corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	if n := Partial(m); n != m.SizeBytes {
		t.Fatalf("complete partial: %d", n)
	}
	if err := Download(m, nil); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(Path(m)); err != nil || !bytes.Equal(b, raw) {
		t.Fatal("did not replace damaged archive")
	}
}
