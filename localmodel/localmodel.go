// Package localmodel is the single source of truth for the offline Parakeet
// GGUF models: their filenames, download URLs, checksums, sizes, and decoder
// head. It resolves where models live on disk and downloads missing ones
// atomically (tmp → verify sha256 → rename), one download per model at a time.
//
// Decoder values match internal/parakeet.Decoder* (0=default, 1=ctc, 2=tdt).
// Keeping them here as plain ints keeps this package free of the cgo engine so
// it stays cross-platform (the tray and installer reference it everywhere).
package localmodel

import (
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"zee/config"
)

// Version is the pinned model-set version. It drives BOTH the download tag and
// the dev folder, so they never drift (decision #5: models are pinned to the
// binary, never "latest"). Bump it when the model files or their format change,
// or the model set changes (published releases are immutable — never add to
// one). A parakeet.cpp bump alone does not need it if the files still load and
// transcribe the same.
// v3 = v2's two models + the re-added parakeet-v3-multi.
const Version = "v3"

// baseURL hosts the immutable models-<Version> release assets.
const baseURL = "https://github.com/sumerc/zee/releases/download/models-" + Version + "/"

// Engine names the local backend that loads a model. It picks the cgo wrapper
// (internal/parakeet vs internal/whisper) and, with it, the model's language
// behaviour — parakeet has no language parameter at all, whisper takes one.
const (
	EngineParakeet = "parakeet"
	EngineWhisper  = "whisper"
	EngineTinyASR  = "tinyasr"
	// EngineLlama models are not speech models: they run the post-transcribe
	// rewrite (posttranscribe, internal/llama) and stay out of the STT menus.
	EngineLlama = "llama"
)

// Model IDs (stable; persisted in config.json and shown in the tray).
const (
	IDTinyASR   = "tinyasr"           // English and Turkish, optional download
	ID110mEN    = "parakeet-110m-en"  // default, English-only, loaded at startup
	IDWhisperQ5 = "whisper-turbo-q5"  // multilingual, pre-fetched
	IDV3Multi   = "parakeet-v3-multi" // multilingual fast path, opt-in download
	IDGemma4E2B = "gemma-4-e2b"       // local post-transcribe LLM, opt-in download
)

// retiredIDs maps model IDs that no longer exist to their successor, so a
// config.json written by an older build still resolves instead of erroring on
// the user's first recording. The successor keeps the same role — a
// multilingual user must not be silently downgraded to an English-only model.
// (v3-multi was retired in models-v2, then un-retired: on Metal it transcribes
// dictation-length clips 8–17× faster than Whisper, which matters most on
// M1-class machines. A config that migrated to Whisper meanwhile keeps Whisper.)
var retiredIDs = map[string]string{
	"tinyasr-tr":           IDTinyASR, // original Turkish-only preview
	"parakeet-v2-en-large": ID110mEN,  // English slot, retired in models-v2
}

// Model describes one selectable download. A group has a single ID and
// download size, with individual files verified and installed separately.
type Model struct {
	ID            string
	Label         string
	Engine        string // EngineParakeet | EngineWhisper | EngineTinyASR | EngineLlama
	Filename      string
	SHA256        string
	SizeBytes     int64
	Decoder       int     // parakeet head: 0=default, 1=ctc, 2=tdt (ignored by whisper)
	Multilingual  bool    // true => non-English supported; false => English-only
	PreFetch      bool    // included in the app bundle and fetched by make build
	Files         []Model // individual downloads for a multi-file model
	UnpackedBytes int64   // expected installed size for a gzip download
	// Source is the full download URL of a model that is not in the models
	// release: GitHub caps a release file at 2 GiB. It must name an immutable
	// revision (a commit, not a branch), so SHA256 always matches.
	Source string
}

// URL is where the gguf is hosted: Source, else the pinned models tag.
func (m Model) URL() string { return cmp.Or(m.Source, baseURL+m.Filename) }

// HumanSize renders the download size as "1.4 GB" or "267 MB".
func (m Model) HumanSize() string {
	if m.SizeBytes >= 1<<30 {
		return fmt.Sprintf("%.1f GB", float64(m.SizeBytes)/(1<<30))
	}
	return fmt.Sprintf("%d MB", m.SizeBytes>>20)
}

// The tray and Settings share short model names. Settings adds details
// about speed and language coverage beside each speech model.
//
// Quantization is deliberately absent from labels: v3 is q4_k (identical WER
// to f32 on the parity clip, see parakeet.cpp docs/quantization.md), Whisper
// q5_0 (measured a wash against f16 on latency and quality, ~1 GB smaller).
var models = []Model{
	{
		ID:        ID110mEN,
		Label:     "Parakeet 110M",
		Engine:    EngineParakeet,
		Filename:  "tdt_ctc-110m-q4_k.gguf",
		SHA256:    "2d1d90edac07326b20a896440628c50323530cf28c7e7ca99d439bad1dee9abf",
		SizeBytes: 131387520,
		Source:    "https://huggingface.co/mudler/parakeet-cpp-gguf/resolve/07a08a3a405d20c5434b9a1442f6e6cf571f57ad/tdt_ctc-110m-q4_k.gguf",
		Decoder:   2, // TDT head
		PreFetch:  true,
	},
	{
		ID:           IDV3Multi,
		Label:        "Parakeet v3",
		Engine:       EngineParakeet,
		Filename:     "tdt-0.6b-v3-q4_k.gguf",
		SHA256:       "993d73feb4206dadda865ab25bd64b50c48dc4d013c3bf6126a721f28b1d5ee8",
		SizeBytes:    675200864,
		Decoder:      0, // default head
		Multilingual: true,
	},
	{
		ID:           IDWhisperQ5,
		Label:        "Whisper",
		Engine:       EngineWhisper,
		Filename:     "ggml-large-v3-turbo-q5_0.bin",
		SHA256:       "394221709cd5ad1f40c46e6031ca61bce88931e6e088c188294c6d5a55ffa7e2",
		SizeBytes:    574041195,
		Multilingual: true,
		PreFetch:     true,
	},
	{
		ID:           IDGemma4E2B,
		Label:        "Gemma 4 E2B",
		Engine:       EngineLlama,
		Filename:     "gemma-4-E2B-it-Q3_K_M.gguf",
		SHA256:       "086e2f5ba85057f8f19712e3160a644728f74f323c9feeac4cd73fab11b43085",
		SizeBytes:    2536786016,
		Multilingual: true,
		// unsloth's quantization, Apache-2.0, at a fixed commit; too large
		// for a GitHub release file.
		Source: "https://huggingface.co/unsloth/gemma-4-E2B-it-GGUF/resolve/0314792d7f1f7e229411f620751375812bb9faf2/gemma-4-E2B-it-Q3_K_M.gguf",
	},
}

// All returns the registry in display order.
func All() []Model { return models }

// Manifest renders the registry as the flat, bash-parseable text install.sh
// consumes: one model per line, `filename<TAB>sha256<TAB>prefetch`. It is the
// single serialization of the registry for non-Go consumers. localmodel/
// manifest.txt is this output committed to the repo (regenerated by
// `make manifest`); TestManifestUpToDate fails if the two drift.
func Manifest() string {
	var b strings.Builder
	b.WriteString("# zee local model manifest — generated from localmodel.go (make manifest); do not edit by hand\n")
	b.WriteString("# filename\tsha256\tprefetch\n")
	for _, m := range models {
		if len(m.Files) != 0 { // not a single release asset
			continue
		}
		fmt.Fprintf(&b, "%s\t%s\t%t\n", m.Filename, m.SHA256, m.PreFetch)
	}
	return b.String()
}

// ByID looks up a model by its stable ID, following retiredIDs first so a saved
// config from an older build still resolves.
func ByID(id string) (Model, bool) {
	if successor, ok := retiredIDs[id]; ok {
		id = successor
	}
	for _, m := range models {
		if m.ID == id {
			return m, true
		}
	}
	return Model{}, false
}

// Default returns the model loaded at startup (110m English).
func Default() Model { m, _ := ByID(ID110mEN); return m }

// NeedsDefaultUpgrade identifies a standalone 0.6.0 installation whose
// automatic local default disappeared when the model filename changed.
// The app bundle already installs the replacement in SyncBundle.
func NeedsDefaultUpgrade() bool {
	return !Present(Default()) && Present(Model{Filename: "tdt_ctc-110m-f16.gguf", SizeBytes: 267452544})
}

// Dir is the writable directory for model downloads, in priority order:
//   - $ZEE_MODELS_DIR override (set by `make download-models` and the tests);
//   - dev builds: the versioned folder next to the binary,
//     <exe dir>/models/local/<Version>, when it exists (populated by
//     `make download-models`) — resolved against the executable, not the cwd, so
//     `./zee` finds it from any working directory;
//   - otherwise the stable per-user <config dir>/models (the .app bundle and
//     tar.gz installs, which have no in-repo folder).
func Dir() string {
	if d := os.Getenv("ZEE_MODELS_DIR"); d != "" {
		return d
	}
	if !config.IsAppBundle() {
		if exe, err := os.Executable(); err == nil {
			dev := filepath.Join(filepath.Dir(exe), "models", "local", Version)
			if fi, err := os.Stat(dev); err == nil && fi.IsDir() {
				return dev
			}
		}
	}
	return filepath.Join(config.Dir(), "models")
}

// BundleDir holds the signed, read-only speech models in a macOS app.
func BundleDir(app string) string {
	return filepath.Join(app, "Contents", "Resources", "models")
}

func Path(m Model) string { return filepath.Join(Dir(), m.Filename) }

// SyncBundle copies only new or changed defaults. A checksum is the revision
// of one model, independent of the release containing it. An unchanged file
// with a matching receipt needs no hashing on subsequent launches.
func SyncBundle() error {
	app, ok := config.AppBundlePath()
	if !ok || os.Getenv("ZEE_MODELS_DIR") != "" {
		return nil
	}
	for _, m := range models {
		if !m.PreFetch {
			continue
		}
		if err := syncModel(m, BundleDir(app), Dir()); err != nil {
			return fmt.Errorf("install bundled model %s: %w", m.Filename, err)
		}
	}
	return nil
}

func syncModel(m Model, srcDir, destDir string) error {
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return err
	}
	path := filepath.Join(destDir, m.Filename)
	receipt := filepath.Join(destDir, "."+m.Filename+".sha256")
	stamp := func(fi os.FileInfo) string {
		return fmt.Sprintf("%s %d\n", m.SHA256, fi.ModTime().UnixNano())
	}
	if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() && fi.Size() == m.SizeBytes {
		if saved, _ := os.ReadFile(receipt); string(saved) == stamp(fi) {
			return nil
		}
		// Adopt an older installation without rewriting matching weights.
		if err := verifyCopy(path, io.Discard, m); err == nil {
			return writeReceipt(receipt, stamp(fi))
		}
	}
	tmp, err := os.CreateTemp(destDir, ".bundled-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = verifyCopy(filepath.Join(srcDir, m.Filename), tmp, m)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	return writeReceipt(receipt, stamp(fi))
}

func writeReceipt(path, data string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".receipt-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = io.WriteString(f, data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func verifyCopy(path string, dst io.Writer, m Model) error {
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), src)
	if err != nil {
		return err
	}
	if n != m.SizeBytes || hex.EncodeToString(h.Sum(nil)) != m.SHA256 {
		return fmt.Errorf("size or SHA-256 mismatch for %s", m.Filename)
	}
	return nil
}

// Present checks the model and its companion files at their expected sizes.
// (A size check is cheap and catches truncated/aborted downloads; the full
// sha256 is verified at download time, not on every startup.)
func Present(m Model) bool {
	if len(m.Files) != 0 {
		for _, f := range m.Files {
			if !Present(f) {
				return false
			}
		}
		return true
	}
	fi, err := os.Stat(Path(m))
	return err == nil && fi.Mode().IsRegular() && fi.Size() == cmp.Or(m.UnpackedBytes, m.SizeBytes)
}

// stallTimeout aborts a download when no bytes arrive for this long. A wedged
// connection (lid closed mid-transfer, dropped Wi-Fi) must not block io.Copy
// forever and leave the download stuck until restart.
const stallTimeout = 60 * time.Second

// resumeOverlap is how much of a stopped download is fetched again when it
// resumes: the end of the file may hold a write that did not finish.
const resumeOverlap = 1 << 20

// partPath is where a model downloads to until its sha256 is checked. The
// name is fixed, so a download that stopped (cancelled, app quit, network
// lost) resumes from it.
func partPath(m Model) string { return filepath.Join(Dir(), "."+m.Filename+".part") }

// removeOrphanParts removes the .part files in dir that no download can
// resume: of a model no longer in the registry (renamed or dropped after a
// re-quantize), or a temp file of the earlier scheme, which had a random
// name. They only hold space. The parts of the registry's models, and of m,
// the model downloading, stay to resume from; so does one another process
// holds locked, as it still writes it (a zee build with another registry).
func removeOrphanParts(dir string, m Model) {
	keep := map[string]bool{filepath.Base(partPath(m)): true}
	for _, r := range models {
		keep[filepath.Base(partPath(r))] = true
		for _, f := range r.Files {
			keep[filepath.Base(partPath(f))] = true
		}
	}
	parts, _ := filepath.Glob(filepath.Join(dir, ".*.part"))
	for _, p := range parts {
		if keep[filepath.Base(p)] {
			continue
		}
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		// Removed while locked: a downloader that opens it meanwhile fails its
		// same-file check once it gets the lock, instead of writing to an
		// unlinked file.
		if lockFile(f) == nil {
			os.Remove(p)
		}
		f.Close()
	}
}

// Partial is how many bytes of m a stopped download left on disk; 0 when
// none.
func Partial(m Model) int64 {
	if len(m.Files) != 0 {
		var n int64
		for _, f := range m.Files {
			if Present(f) {
				n += f.SizeBytes
			} else {
				n += Partial(f)
			}
		}
		if n == m.SizeBytes && Present(m) {
			return 0
		}
		return n
	}
	if fi, err := os.Stat(partPath(m)); err == nil && (fi.Size() < m.SizeBytes || m.UnpackedBytes > 0 && fi.Size() == m.SizeBytes) {
		return fi.Size()
	}
	return 0
}

// Status is one download as the settings window sees it.
type Status struct {
	Done  int64 // bytes of the model it has: what a stopped download left, then what came since
	Total int64
	Err   error // why it failed; nil while it runs
}

// job is the one download of a model in this process. Its goroutine holds
// the .part file open and locked from before its first write until after the
// rename, and the job keeps the end result. Callers only read its Status and
// ask it to stop.
type job struct {
	m      Model
	cancel context.CancelFunc
	done   chan struct{} // closed once the goroutine let go of the file
	got    atomic.Int64  // as Status.Done

	// Guarded by jobsMu.
	stopped bool
	err     error
}

var (
	jobsMu sync.Mutex
	// jobs are the downloads that run, stop or failed, by model ID. One that
	// finished, or stopped and let go of its file, is not in it.
	jobs = map[string]*job{}
	// afterRename, when set (tests), runs once the model is in place and
	// before its file is let go.
	afterRename func()
	// afterOpen, when set (tests), runs once the .part file is open and
	// before it is locked.
	afterOpen func()
)

// Start downloads m in the background, resuming what a stopped download
// left. With m downloading already, it does nothing. A download that was
// stopped and has not let go of its file yet is waited for, so a Resume right
// after a Cancel goes on from that file.
func Start(m Model) { start(m) }

func start(m Model) *job {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	prev := jobs[m.ID]
	if prev != nil && !prev.stopped && prev.err == nil {
		return prev
	}
	ctx, cancel := context.WithCancel(context.Background())
	j := &job{m: m, cancel: cancel, done: make(chan struct{})}
	j.got.Store(Partial(m))
	jobs[m.ID] = j
	go func() {
		defer close(j.done)
		if prev != nil {
			<-prev.done
		}
		err := download(ctx, m, &j.got)
		jobsMu.Lock()
		defer jobsMu.Unlock()
		j.err = err
		if jobs[m.ID] == j && (err == nil || j.stopped) {
			delete(jobs, m.ID)
		}
	}()
	return j
}

// Stop stops m's download (by ID); its .part file stays, to resume from. A
// failed download is forgotten.
func Stop(id string) {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	j := jobs[id]
	if j == nil {
		return
	}
	j.stopped = true
	j.cancel()
	if j.err != nil {
		delete(jobs, id)
	}
}

// Downloads are the downloads that run or failed, by model ID.
func Downloads() map[string]Status {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	out := map[string]Status{}
	for id, j := range jobs {
		if !j.stopped {
			out[id] = Status{Done: j.got.Load(), Total: j.m.SizeBytes, Err: j.err}
		}
	}
	return out
}

// Download fetches a model to Dir() and returns when it is in place, or
// failed: it starts m's download (see Start), or waits for the one that runs.
// progress (may be nil) is called with the fraction downloaded in [0,1]. A
// no-op if the model is already present.
func Download(m Model, progress func(fraction float64)) error {
	if Present(m) {
		return nil
	}
	j := start(m)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-j.done:
			jobsMu.Lock()
			err := j.err
			jobsMu.Unlock()
			if err == nil && progress != nil {
				progress(1)
			}
			return err
		case <-tick.C:
			if progress != nil && m.SizeBytes > 0 {
				progress(min(1, float64(j.got.Load())/float64(m.SizeBytes)))
			}
		}
	}
}

// The UI sees one cancellable job. A retry reuses finished files as well
// as the partial file left by the interrupted request.
func download(ctx context.Context, m Model, got *atomic.Int64) error {
	if len(m.Files) == 0 {
		return downloadFile(ctx, m, got, 0)
	}
	var done int64
	for _, f := range m.Files {
		if Present(f) {
			done += f.SizeBytes
		}
	}
	for _, f := range m.Files {
		if Present(f) {
			continue
		}
		if err := downloadFile(ctx, f, got, done); err != nil {
			return err
		}
		done += f.SizeBytes
		got.Store(done)
	}
	return nil
}

// The overlap replaces existing bytes. An unpacked file temporarily coexists
// with the complete download until its atomic rename.
func (m Model) spaceNeeded(partBytes int64) int64 {
	return max(0, m.SizeBytes-partBytes) + m.UnpackedBytes
}

// downloadFile streams m to its .part file, checks the sha256 of the whole file,
// then renames it into place. A .part file that a stopped download left is
// resumed with an HTTP Range request, from a little before its end; it is cut
// to there only once the server answers, so a resume that fails (offline,
// HTTP 5xx) keeps every byte. got follows the bytes the model has. The
// transfer is cancelled if it stalls for stallTimeout; on ctx's cancel it
// returns ctx's error, and the .part file stays.
func downloadFile(parent context.Context, m Model, got *atomic.Int64, base int64) error {
	if err := parent.Err(); err != nil {
		return err // stopped while it waited for the download before it
	}
	if Present(m) {
		return nil
	}
	dir := Dir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create models dir: %w", err)
	}
	removeOrphanParts(dir, m) // before the disk check: they hold space
	part, err := os.OpenFile(partPath(m), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	defer part.Close()
	if afterOpen != nil {
		afterOpen()
	}
	// Two writers on one .part file would corrupt it.
	if err := lockFile(part); err != nil {
		return fmt.Errorf("download %s: it is downloading in another window", m.Filename)
	}
	fi, err := part.Stat()
	if err != nil {
		return fmt.Errorf("download %s: %w", m.Filename, err)
	}
	// Another downloader may have finished since the open: it renamed the
	// file this one opened into place, or this open made a new, empty one.
	if cur, err := os.Stat(partPath(m)); err != nil || !os.SameFile(fi, cur) {
		if Present(m) {
			return nil
		}
		return fmt.Errorf("download %s: another download moved its file; try again", m.Filename)
	}
	if Present(m) {
		os.Remove(partPath(m))
		return nil
	}

	// A forced quit can leave expanded output. Reclaim its space under
	// the .part lock before checking the available space for this retry.
	if m.UnpackedBytes > 0 {
		if err := os.Remove(part.Name() + ".unpack"); err != nil && !os.IsNotExist(err) {
			return err
		}
	}

	// Resume from resumeOverlap before the end of what is on disk; a file
	// not shorter than the model cannot be a part of it.
	off := fi.Size() - resumeOverlap
	if off < 0 || fi.Size() >= m.SizeBytes {
		off = 0
	}
	if err := checkDiskSpace(dir, m.spaceNeeded(fi.Size())); err != nil {
		return err
	}
	h := sha256.New()
	// Cancellation during expansion leaves a complete compressed file.
	// Verify it under the lock before attempting an offline resume.
	if m.UnpackedBytes > 0 && fi.Size() == m.SizeBytes {
		if _, err := io.Copy(h, io.NewSectionReader(part, 0, m.SizeBytes)); err != nil {
			return err
		}
		if hex.EncodeToString(h.Sum(nil)) == m.SHA256 {
			got.Store(base + m.SizeBytes)
			return unpack(parent, part, m)
		}
		h.Reset()
	}
	if _, err := io.Copy(h, io.NewSectionReader(part, 0, off)); err != nil {
		return fmt.Errorf("download %s: read part: %w", m.Filename, err)
	}

	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	// Watchdog: every Read resets the timer; if it fires, no data has
	// arrived for stallTimeout and the request is cancelled.
	stall := time.AfterFunc(stallTimeout, cancel)
	defer stall.Stop()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.URL(), nil)
	if err != nil {
		return fmt.Errorf("download %s: %w", m.Filename, err)
	}
	if m.UnpackedBytes > 0 {
		req.Header.Set("Accept-Encoding", "identity")
	}
	if off > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", off))
	}
	client := &http.Client{Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}}
	resp, err := client.Do(req)
	if err != nil {
		if parent.Err() != nil {
			return parent.Err()
		}
		return fmt.Errorf("download %s: %w", m.Filename, err)
	}
	defer resp.Body.Close()
	switch {
	case off > 0 && resp.StatusCode == http.StatusPartialContent:
		if !strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", off)) {
			return fmt.Errorf("download %s: the server resumed at the wrong place (%s)", m.Filename, resp.Header.Get("Content-Range"))
		}
	case resp.StatusCode == http.StatusOK:
		// The whole file came back (no resume): start the part over.
		off = 0
		h.Reset()
	default:
		return fmt.Errorf("download %s: HTTP %d", m.Filename, resp.StatusCode)
	}
	// The server sends the file from off: what is after it on disk goes.
	if err := part.Truncate(off); err != nil {
		return fmt.Errorf("download %s: %w", m.Filename, err)
	}
	if _, err := part.Seek(off, io.SeekStart); err != nil {
		return fmt.Errorf("download %s: %w", m.Filename, err)
	}
	got.Store(base + off)

	body := readFunc(func(b []byte) (int, error) {
		n, err := resp.Body.Read(b)
		if n > 0 {
			stall.Reset(stallTimeout)
			got.Add(int64(n))
		}
		return n, err
	})
	if _, err := io.Copy(io.MultiWriter(part, h), body); err != nil {
		if parent.Err() != nil {
			return parent.Err()
		}
		if ctx.Err() != nil {
			return fmt.Errorf("download %s: stalled — no data for %s", m.Filename, stallTimeout)
		}
		return fmt.Errorf("download %s: %w", m.Filename, err)
	}

	if sum := hex.EncodeToString(h.Sum(nil)); sum != m.SHA256 {
		// A bad file must not resume: the next try starts from zero.
		os.Remove(partPath(m))
		return fmt.Errorf("checksum mismatch for %s (got %s, want %s)", m.Filename, sum, m.SHA256)
	}
	if m.UnpackedBytes > 0 {
		return unpack(parent, part, m)
	}
	if err := part.Sync(); err != nil {
		return fmt.Errorf("write %s: %w", m.Filename, err)
	}
	// Renamed while it is still open, and so locked: a second downloader
	// that opened the .part file cannot lock it and cut the model short.
	if err := os.Rename(partPath(m), Path(m)); err != nil {
		return fmt.Errorf("install %s: %w", m.Filename, err)
	}
	if afterRename != nil {
		afterRename()
	}
	return nil
}

// readFunc is an io.Reader made of a function.
type readFunc func([]byte) (int, error)

func (f readFunc) Read(b []byte) (int, error) { return f(b) }

// unpack expands only a checksum-verified file. Keep its download locked
// until the complete output is atomically published.
func unpack(ctx context.Context, part *os.File, m Model) error {
	z, err := gzip.NewReader(io.NewSectionReader(part, 0, m.SizeBytes))
	if err != nil {
		return err
	}
	defer z.Close()
	tmp := part.Name() + ".unpack"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	n, err := io.Copy(out, io.LimitReader(z, m.UnpackedBytes+1))
	if err == nil {
		err = out.Sync()
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if n != m.UnpackedBytes {
		return fmt.Errorf("unexpected decompressed size %d", n)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(out.Name(), Path(m)); err != nil {
		return err
	}
	_ = os.Remove(part.Name())
	return nil
}
