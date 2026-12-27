//go:build darwin

package update

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"zee/localmodel"
)

func TestSwapBundles(t *testing.T) {
	dir := t.TempDir()
	installed := filepath.Join(dir, "Zee.app")
	staged := filepath.Join(dir, "new.app")

	writeMarker(t, installed, "old")
	writeMarker(t, staged, "new")

	if err := swapBundles(installed, staged); err != nil {
		t.Fatal(err)
	}
	assertMarker(t, installed, "new")
	assertMarker(t, staged, "old")
}

func TestSwapBundlesRollsBackInstallFailure(t *testing.T) {
	dir := t.TempDir()
	installed := filepath.Join(dir, "Zee.app")
	staged := filepath.Join(dir, "missing.app")

	writeMarker(t, installed, "old")

	if err := swapBundles(installed, staged); err == nil {
		t.Fatal("expected install failure")
	}
	assertMarker(t, installed, "old")
}

func TestVerifyChecksum(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update.dmg")
	data := []byte("zee update")
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if err := verifyChecksum(path, hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}
	if err := verifyChecksum(path, "wrong"); err == nil {
		t.Fatal("expected checksum mismatch")
	}
}

func writeMarker(t *testing.T, dir, value string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "marker"), []byte(value), 0644); err != nil {
		t.Fatal(err)
	}
}

func assertMarker(t *testing.T, dir, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, "marker"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("marker = %q, want %q", got, want)
	}
}

func TestDownloadProgress(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "disk image") }))
	defer srv.Close()
	var received, total int64
	err := download(srv.URL, filepath.Join(t.TempDir(), "update.dmg"), func(n, size int64) { received, total = n, size })
	if err != nil || received != 10 || total != 10 {
		t.Fatalf("download %d/%d: %v", received, total, err)
	}
}

func TestRestartFailureRestoresApp(t *testing.T) {
	dir := t.TempDir()
	work, err := newStagingDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := Prepared{work: work, installed: filepath.Join(dir, "Zee.app"), staged: filepath.Join(work, "Zee.app")}
	writeMarker(t, p.installed, "old")
	writeMarker(t, p.staged, "new")
	failed := errors.New("launch rejected")
	_, err = p.apply(func(app string) error {
		assertMarker(t, app, "new")
		return failed
	})
	if !errors.Is(err, failed) {
		t.Fatal(err)
	}
	assertMarker(t, p.installed, "old")
}

func TestFailedRollbackSurvivesNextUpdate(t *testing.T) {
	dir := t.TempDir()
	work, err := newStagingDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := Prepared{work: work, installed: filepath.Join(dir, "Zee.app"), staged: filepath.Join(work, "Zee.app")}
	writeMarker(t, p.installed, "old")
	writeMarker(t, p.staged, "new")
	_, err = p.apply(func(app string) error {
		// Without the replacement, the second RENAME_SWAP must fail.
		if err := os.Rename(app, filepath.Join(dir, "moved.app")); err != nil {
			t.Fatal(err)
		}
		return errors.New("launch rejected")
	})
	if err == nil || !strings.Contains(err.Error(), p.staged) {
		t.Fatalf("missing recovery path: %v", err)
	}
	p.Close()
	orphan, err := newStagingDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	sweepStaleStaging(dir)
	assertMarker(t, p.staged, "old")
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("interrupted download remains: %v", err)
	}
}

func TestRejectBadDownload(t *testing.T) {
	rel := Release{Version: "v1.0.0"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/checksums.txt" {
			fmt.Fprintf(w, "%064d  %s\n", 0, rel.AssetName())
			return
		}
		io.WriteString(w, "incomplete image")
	}))
	defer srv.Close()
	app := filepath.Join(t.TempDir(), "Zee.app")
	writeMarker(t, app, "previous")
	_, err := prepare(app, rel, srv.URL+"/"+rel.AssetName(), srv.URL+"/checksums.txt", nil)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("unexpected error: %v", err)
	}
	assertMarker(t, app, "previous")
}

// Serve the release only on loopback. Use the packaged binary on a known
// clip, so no GUI, microphone, API keys or installed copy of Zee are needed.
func TestStageReleaseDMG(t *testing.T) {
	path := os.Getenv("ZEE_TEST_DMG")
	if path == "" {
		t.Skip("run make dmg-test to build and check a real DMG")
	}
	tag := os.Getenv("ZEE_TEST_VERSION")
	name := filepath.Base(path)
	if tag == "" || name != (Release{Version: tag}).AssetName() {
		t.Fatalf("unexpected release name %q for %q", name, tag)
	}
	hash := exec.Command("/usr/bin/shasum", "-a", "256", name)
	hash.Dir = filepath.Dir(path)
	sum, err := hash.Output()
	if err != nil {
		t.Fatal(err)
	}
	checksum := strings.Fields(string(sum))[0]
	dir := t.TempDir()
	app := filepath.Join(dir, "Zee.app")
	data := t.TempDir()
	t.Setenv("ZEE_CONFIG_DIR", data)
	t.Setenv("ZEE_MODELS_DIR", "")
	t.Setenv("ZEE_LOG_PATH", filepath.Join(data, "logs"))
	t.Setenv("ZEE_NO_DIALOGS", "1")

	// A fresh installation has no previous app. Use the same verified
	// read-only mount and copy as an update, with an empty destination.
	fresh := Prepared{work: dir, staged: app}
	if err := fresh.stage(path, checksum, tag); err != nil {
		t.Fatal(err)
	}
	models := filepath.Join(data, "models")
	whisper, _ := localmodel.ByID(localmodel.IDWhisperQ5)
	parakeet, _ := localmodel.ByID(localmodel.ID110mEN)
	transcribe := func(m localmodel.Model, lang, clip, phrase string) error {
		cmd := exec.Command(filepath.Join(app, "Contents", "MacOS", "zee"), "-provider", m.Engine, "-model", m.ID, "-lang", lang, "-transcribe", filepath.Join("..", "test", "data", clip))
		out, err := cmd.Output()
		if err != nil {
			if exit, ok := err.(*exec.ExitError); ok {
				return fmt.Errorf("%s: %w (%s)", m.ID, err, exit.Stderr)
			}
			return err
		}
		if !strings.Contains(strings.ToLower(string(out)), phrase) {
			return fmt.Errorf("%s transcript: %q", m.ID, out)
		}
		t.Logf("%s recognized %q", m.ID, strings.TrimSpace(string(out)))
		return nil
	}
	if err := transcribe(whisper, "", "fr.wav", "thomas dupont"); err != nil {
		t.Fatal(err)
	}
	for _, m := range localmodel.All() {
		for _, root := range []string{localmodel.BundleDir(app), models} {
			filename := filepath.Join(root, m.Filename)
			if !m.PreFetch {
				if _, err := os.Stat(filename); !os.IsNotExist(err) {
					t.Fatalf("unexpected optional model %s", filename)
				}
			} else if err := verifyChecksum(filename, m.SHA256); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Log("Fresh install verified both bundled models without optional downloads")

	// Use an isolated existing profile. A stale same-size Parakeet file
	// must be repaired, and the existing Whisper file must stay in place.
	saved := filepath.Join(data, "config.json")
	configBefore, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	optional, _ := localmodel.ByID(localmodel.IDV3Multi)
	optionalPath := filepath.Join(models, optional.Filename)
	if err := os.WriteFile(optionalPath, []byte("user download"), 0600); err != nil {
		t.Fatal(err)
	}
	stable := filepath.Join(models, whisper.Filename)
	prior, err := os.Stat(stable)
	if err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(models, parakeet.Filename)
	f, err := os.OpenFile(stale, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt([]byte("old weights"), 0)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("seed old model: %v %v", err, closeErr)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, `{"tag_name":%q}`, tag) })
	mux.HandleFunc("/checksums.txt", func(w http.ResponseWriter, r *http.Request) { w.Write(sum) })
	mux.HandleFunc("/"+name, func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, path) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	rel, err := checkLatest("v0.0.0", srv.URL+"/releases/latest")
	if err != nil || rel == nil || rel.Version != tag {
		t.Fatalf("release check: %v %v", rel, err)
	}
	var complete, verifying bool
	p, err := prepare(app, *rel, srv.URL+"/"+rel.AssetName(), srv.URL+"/checksums.txt", func(n, total int64) {
		if n > 0 && n == total {
			complete = true
		}
		if total == 0 {
			verifying = complete
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if !verifying {
		t.Fatal("no complete download before verification")
	}
	if _, err := p.apply(func(string) error { return transcribe(parakeet, "en", "en.wav", "brown fox") }); err != nil {
		t.Fatal(err)
	}
	if err := verifyChecksum(stale, parakeet.SHA256); err != nil {
		t.Fatal(err)
	}
	if now, err := os.Stat(stable); err != nil || !os.SameFile(prior, now) {
		t.Fatal("unchanged Whisper was replaced")
	}
	for path, want := range map[string]string{saved: string(configBefore), optionalPath: "user download"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("update changed %s: %v", path, err)
		}
	}
	t.Log("Update preserved settings, optional download and Whisper, and repaired Parakeet")
}
