//go:build darwin

package update

import (
	"context"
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
	"time"
	"zee/config"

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
	err := download(t.Context(), srv.URL, filepath.Join(t.TempDir(), "update.dmg"), func(n, size int64) { received, total = n, size }, stallTimeout)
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
	_, err := prepare(t.Context(), app, t.TempDir(), rel, srv.URL+"/"+rel.AssetName(), srv.URL+"/checksums.txt", nil)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("unexpected error: %v", err)
	}
	assertMarker(t, app, "previous")
}

func mountTestImage(t *testing.T, work, archive string) func() {
	t.Helper()
	mount := filepath.Join(work, "mounted")
	if err := os.Mkdir(mount, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/usr/bin/hdiutil", "attach", "-readonly", "-nobrowse", "-noautoopen", "-mountpoint", mount, archive).CombinedOutput(); err != nil {
		t.Fatalf("mount fixture: %v %s", err, out)
	}
	detach := func() {
		if _, err := os.Stat(filepath.Join(mount, "Zee.app")); err == nil {
			if out, err := exec.Command("/usr/bin/hdiutil", "detach", mount).CombinedOutput(); err != nil {
				t.Errorf("detach fixture: %v %s", err, out)
			}
		}
	}
	t.Cleanup(detach)
	return detach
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
	config.SetDir(data)
	defer config.SetDir("")
	t.Setenv("ZEE_CONFIG_DIR", data)
	t.Setenv("ZEE_MODELS_DIR", "")
	t.Setenv("ZEE_LOG_PATH", filepath.Join(data, "logs"))
	t.Setenv("ZEE_NO_DIALOGS", "1")

	// A fresh installation has no previous app. Use the same verified
	// read-only mount and copy as an update, with an empty destination.
	fresh := Prepared{work: dir, staged: app}
	if err := verifyChecksum(path, checksum); err != nil {
		t.Fatal(err)
	}
	if err := fresh.copyApp(path); err != nil {
		t.Fatal(err)
	}
	if err := validateBundle(app, tag); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(app, "Contents", "MacOS"))
	if err != nil || len(entries) != 1 || entries[0].Name() != "zee" {
		t.Fatalf("expected only zee in Contents/MacOS, got %v (%v)", entries, err)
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
	// A previous ready installer stays available until replacement succeeds.
	old := receipt{Version: "v0.0.0-rc.1", Complete: true, Ready: true}
	if err := os.MkdirAll(cacheDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := old.save(cacheDir()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archivePath(cacheDir()), []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := stageDownload(t.Context(), app, *rel, srv.URL+"/"+rel.AssetName(), srv.URL+"/checksums.txt", func(n, total int64) {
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
	p.Close()
	// Simulate Later followed by quitting Zee. No network URLs on restart.
	srv.Close()
	if pending, ready := Pending("v0.0.0"); !ready || pending.Version != tag {
		t.Fatalf("not restored: %+v", pending)
	}
	if readReceipt(cacheDir()).Version != "" {
		t.Fatal("old installer still cached after successful replacement")
	}
	slot := transferDir(tag)
	archive := archivePath(slot)
	// Simulate a newer download that filled the disk before staging.
	// Discard it with the network down, then use the real saved installer.
	failed := receipt{Version: "v999.0.0", Complete: true}
	if err := failed.save(cacheDir()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archivePath(cacheDir()), []byte("failed replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := DiscardReplacement(tag, failed.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(archivePath(cacheDir())); !os.IsNotExist(err) {
		t.Fatalf("replacement still on disk: %v", err)
	}
	if saved, ready := Pending("v0.0.0"); !ready || saved.Version != tag {
		t.Fatalf("discard lost the offline installer: %+v", saved)
	}
	// A copy opened outside Zee must stay mounted. Even a first attempt
	// without a Ready receipt must retain the verified bytes for retry.
	r := readReceipt(slot)
	r.Ready = false
	if err := r.save(slot); err != nil {
		t.Fatal(err)
	}
	external := t.TempDir()
	detach := mountTestImage(t, external, archive)
	if _, err := stageDownload(t.Context(), app, *rel, "", "", nil); err == nil || !Downloaded(tag) {
		t.Fatalf("expected retryable busy image: %v", err)
	}
	if _, err := os.Stat(filepath.Join(external, "mounted", "Zee.app")); err != nil {
		t.Fatalf("ejected external mount: %v", err)
	}
	detach()

	// Quit during the copy and move Zee.app. Recovery must also find
	// the abandoned mount in the previous Applications folder.
	work, err := newStagingDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mountTestImage(t, work, archive)
	p, err = stageDownload(t.Context(), app, *rel, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if _, err := os.Stat(work); !os.IsNotExist(err) {
		t.Fatalf("abandoned mount remains: %v", err)
	}
	t.Log("Recovered an interrupted mount offline and preserved an external mount")
	t.Log("Restored and verified the saved DMG offline after Later")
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

	// A manual upgrade can make an interrupted mount obsolete before
	// the next download. Startup must eject it before deleting the DMG.
	orphan, err := newStagingDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	mountTestImage(t, orphan, archive)
	Pending(tag)
	for _, path := range []string{orphan, archive} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("obsolete update remains at %s: %v", path, err)
		}
	}
}

func TestDownloadResumesOrRestarts(t *testing.T) {
	for _, partial := range []bool{true, false} {
		t.Run(fmt.Sprint(partial), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cache")
			if err := os.WriteFile(path, []byte("disk "), 0600); err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Range"); got != "bytes=5-" {
					t.Errorf("range=%q", got)
				}
				if partial {
					w.Header().Set("Content-Range", "bytes 5-9/10")
					w.WriteHeader(http.StatusPartialContent)
					io.WriteString(w, "image")
				} else {
					io.WriteString(w, "disk image")
				}
			}))
			defer srv.Close()
			var n, size int64
			err := download(t.Context(), srv.URL, path, func(a, b int64) { n, size = a, b }, stallTimeout)
			if err != nil || n != 10 || size != 10 {
				t.Fatalf("%d/%d: %v", n, size, err)
			}
			if body, err := os.ReadFile(path); err != nil || string(body) != "disk image" {
				t.Fatalf("%q %v", body, err)
			}
		})
	}
}

func TestDownloadStopsOnCancelOrStall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	for _, stop := range []bool{true, false} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		path := filepath.Join(t.TempDir(), "cache")
		err := download(ctx, srv.URL, path, func(n, size int64) {
			if stop {
				cancel()
			}
		}, 250*time.Millisecond)
		cancel()
		if stop && !errors.Is(err, context.Canceled) || !stop && (err == nil || !strings.Contains(err.Error(), "stalled")) {
			t.Fatalf("cancel=%v err=%v", stop, err)
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != "partial" {
			t.Fatalf("lost partial file: %q %v", b, err)
		}
	}
}

func TestPendingDownload(t *testing.T) {
	config.SetDir(t.TempDir())
	defer config.SetDir("")
	dir := cacheDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	r := receipt{Version: "v0.6.0"}
	if err := os.WriteFile(archivePath(dir), []byte("archive"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, ready := range []bool{false, true} {
		r.Complete, r.Ready = ready, ready
		if err := r.save(dir); err != nil {
			t.Fatal(err)
		}
		if rel, ok := Pending("v0.6.0-rc.1"); rel.Version != r.Version || ok != ready {
			t.Fatalf("pending=%v ready=%v", rel, ok)
		}
	}
	if rel, _ := Pending("v0.6.0"); rel.Version != "" {
		t.Fatal("offered installed version")
	}
	if _, err := os.Stat(archivePath(dir)); !os.IsNotExist(err) {
		t.Fatal("obsolete archive retained")
	}
}

func TestMissingCachedImageDoesNotInstall(t *testing.T) {
	dir := t.TempDir()
	r := receipt{Version: "v1.0.1", Ready: true, Complete: true}
	if err := r.save(dir); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(t.TempDir(), "Zee.app")
	writeMarker(t, app, "installed")
	if _, err := prepare(t.Context(), app, dir, Release{Version: r.Version}, "", "", nil); err == nil || !strings.Contains(err.Error(), "saved update is missing") {
		t.Fatalf("expected a missing download message, got %v", err)
	}
	if readReceipt(dir).Ready {
		t.Fatal("kept an unusable update")
	}
	assertMarker(t, app, "installed")
}

func TestDownloadWithStaleReceiptStartsOnFirstClick(t *testing.T) {
	config.SetDir(t.TempDir())
	defer config.SetDir("")
	dir := cacheDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	rel := Release{Version: "v0.6.1"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sums" {
			fmt.Fprintf(w, "%064d  %s\n", 0, rel.AssetName())
			return
		}
		io.WriteString(w, "fresh transfer")
	}))
	defer srv.Close()
	for _, empty := range []bool{false, true} {
		r := receipt{Version: rel.Version, Complete: true, Ready: true}
		if err := r.save(dir); err != nil {
			t.Fatal(err)
		}
		if empty {
			if err := os.WriteFile(archivePath(dir), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		var received int64
		_, err := stageDownload(t.Context(), filepath.Join(t.TempDir(), "Zee.app"), rel, srv.URL, srv.URL+"/sums", func(n, _ int64) {
			if n > 0 {
				received = n
			}
		})
		// A deliberately bad checksum stops the fixture before any mount.
		if received != int64(len("fresh transfer")) || err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
			t.Fatalf("empty=%t: first click received %d bytes, error: %v", empty, received, err)
		}
	}
}

func TestDiscardReplacementProtectsReadyDownloads(t *testing.T) {
	config.SetDir(t.TempDir())
	defer config.SetDir("")
	slots := cacheSlots()
	saved := receipt{Version: "v0.6.1", Complete: true, Ready: true}
	newer := receipt{Version: "v0.6.2"}
	for _, dir := range slots {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(archivePath(dir), []byte("installer"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := saved.save(slots[0]); err != nil {
		t.Fatal(err)
	}
	if err := newer.save(slots[1]); err != nil {
		t.Fatal(err)
	}
	if got, complete := Replacement(saved.Version); got != newer.Version || complete {
		t.Fatal("partial file must be discardable without offline retry")
	}
	if err := DiscardReplacement(saved.Version, "v0.6.3"); err == nil {
		t.Fatal("accepted stale target")
	}
	newer.Complete, newer.Ready = true, true
	if err := newer.save(slots[1]); err != nil {
		t.Fatal(err)
	}
	if err := DiscardReplacement(saved.Version, newer.Version); err == nil || !Downloaded(saved.Version) || !Downloaded(newer.Version) {
		t.Fatal("stale click discarded a verified installer")
	}
	newer.Complete, newer.Ready = false, false
	if err := newer.save(slots[1]); err != nil {
		t.Fatal(err)
	}
	if err := DiscardReplacement(saved.Version, newer.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(archivePath(slots[1])); !os.IsNotExist(err) || !Downloaded(saved.Version) {
		t.Fatal("failed to free only the partial download")
	}
}

func TestMalformedReleaseIsNotAWithdrawal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"tag_name":""}`)
	}))
	defer srv.Close()
	if _, err := checkLatest("v0.6.0", srv.URL); err == nil {
		t.Fatal("malformed response could discard a resumable download")
	}
}

func TestUnusableReplacementPreservesOfflineInstaller(t *testing.T) {
	config.SetDir(t.TempDir())
	defer config.SetDir("")
	old := receipt{Version: "v0.6.1", Complete: true, Ready: true}
	rel := Release{Version: "v0.6.2"}
	app := filepath.Join(t.TempDir(), "Zee.app")
	for _, dir := range cacheSlots() {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := old.save(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(archivePath(dir), []byte("working"), 0600); err != nil {
			t.Fatal(err)
		}

		// The file has the advertised checksum but cannot be mounted.
		data := []byte("not a disk image")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/checksums.txt" {
				fmt.Fprintf(w, "%x  %s\n", sha256.Sum256(data), rel.AssetName())
			} else {
				w.Write(data)
			}
		}))
		_, err := stageDownload(t.Context(), app, rel, srv.URL+"/image", srv.URL+"/checksums.txt", nil)
		srv.Close()
		if !errors.Is(err, errUnusableImage) || Downloaded(rel.Version) {
			t.Fatalf("unusable transfer selected for retry: %v", err)
		}
		if saved, ready := Pending("v0.6.0"); !ready || saved.Version != old.Version {
			t.Fatalf("lost saved installer: %+v", saved)
		}
		if b, err := os.ReadFile(archivePath(dir)); err != nil || string(b) != "working" {
			t.Fatalf("overwrote saved installer: %v", err)
		}
		discard(dir)
	}
}
