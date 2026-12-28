//go:build darwin

package update

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"zee/config"
)

const stallTimeout = time.Minute

// Prepared is a verified copy on the same volume as the running app.
// Until Install, the running app and its models are untouched.
type Prepared struct {
	work, installed, staged string
}

func (p *Prepared) Close() { removeStaging(p.work) }

func removeStaging(work string) {
	if work == "" {
		return
	}
	// Never walk a mounted volume or lose its retry marker on detach failure.
	mount := filepath.Join(work, "mounted")
	if err := unix.Rmdir(mount); err == nil || errors.Is(err, unix.ENOENT) {
		os.RemoveAll(work)
	}
}

func Install(rel Release) (string, error) {
	p, err := Prepare(context.Background(), rel, nil)
	if err != nil {
		return "", err
	}
	defer p.Close()
	path, err := p.Install()
	if err == nil {
		discard(transferDir(rel.Version))
	}
	return path, err
}

// Restage only accepts a previously verified archive.
func Restage(ctx context.Context, rel Release) (*Prepared, error) {
	return prepareRelease(ctx, rel, nil, true)
}

// Prepare reports bytes received and the total (-1 if unknown). A total of
// zero means the transfer finished and verification has started.
func Prepare(ctx context.Context, rel Release, progress func(int64, int64)) (*Prepared, error) {
	return prepareRelease(ctx, rel, progress, false)
}

func prepareRelease(ctx context.Context, rel Release, progress func(int64, int64), cachedOnly bool) (*Prepared, error) {
	app, err := currentAppPath()
	if err != nil {
		return nil, err
	}
	if otherZeeRunning() {
		return nil, fmt.Errorf("quit other copies of Zee before updating")
	}
	asset, sums := rel.AssetURL(), rel.ChecksumsURL()
	if cachedOnly {
		asset, sums = "", ""
	}
	return stageDownload(ctx, app, rel, asset, sums, progress)
}

func stageDownload(ctx context.Context, app string, rel Release, asset, sums string, progress func(int64, int64)) (*Prepared, error) {
	dir := transferDir(rel.Version)
	if readReceipt(dir).Complete && !releaseCachedMount(dir) {
		return nil, errImageBusy
	}
	sweepStaleStaging(filepath.Dir(app))
	p, err := prepare(ctx, app, dir, rel, asset, sums, progress)
	if err == nil {
		// The replacement passed both checksum and bundle validation.
		for _, other := range cacheSlots() {
			if other != dir && rel.NewerThan(readReceipt(other).Version) && releaseCachedMount(other) {
				discard(other)
			}
		}
	}
	return p, err
}

func prepare(ctx context.Context, app, dir string, rel Release, assetURL, checksumsURL string, progress func(int64, int64)) (*Prepared, error) {
	work, err := newStagingDir(filepath.Dir(app))
	if err != nil {
		return nil, fmt.Errorf("stage update beside %s: %w", app, err)
	}
	p := &Prepared{work, app, filepath.Join(work, "Zee.app")}
	ready := false
	defer func() {
		if !ready {
			p.Close()
		}
	}()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	archive := archivePath(dir)
	r := readReceipt(dir)
	// A cleanup tool may leave the receipt but remove or truncate the DMG.
	if r.Complete {
		f, err := os.Lstat(archive)
		if os.IsNotExist(err) || (err == nil && f.Mode().IsRegular() && f.Size() == 0) {
			discard(dir)
			r = receipt{}
		}
	}
	if r.Version != rel.Version || !r.Complete {
		if assetURL == "" {
			return nil, errors.New("The saved update is missing. Download it again.")
		}
		want, err := releaseChecksum(ctx, checksumsURL, rel.AssetName())
		if err != nil {
			return nil, err
		}
		if r.Version != rel.Version || r.Checksum != want {
			if err := os.Remove(archive); err != nil && !os.IsNotExist(err) {
				return nil, err
			}
			r = receipt{Version: rel.Version, Checksum: want}
			if err := r.save(dir); err != nil {
				return nil, err
			}
		}
		if err := download(ctx, assetURL, archive, progress, stallTimeout); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if progress != nil {
		progress(0, 0)
	}
	if err := verifyChecksum(archive, r.Checksum); err != nil {
		discard(dir)
		return nil, err
	}
	// A full disk or busy volume can prevent staging a valid download.
	// Record it before copying so retry works even when offline.
	if !r.Complete {
		r.Complete = true
		if err := r.save(dir); err != nil {
			return nil, err
		}
	}
	if err := p.copyApp(archive); err != nil {
		// A checksum alone cannot tell us whether this is a usable DMG.
		// Keep previously validated images and retryable copy errors.
		if !r.Ready && errors.Is(err, errUnusableImage) {
			discard(dir)
		}
		return nil, err
	}
	if err := validateBundle(p.staged, rel.Version); err != nil {
		discard(dir)
		return nil, err
	}
	r.Ready = true
	if err := r.save(dir); err != nil {
		return nil, err
	}
	ready = true
	return p, nil
}

var errUnusableImage = errors.New("unusable update image")
var errImageBusy = errors.New("The update is still in use. Close any files open on the disk image and try again.")

func (p *Prepared) copyApp(archive string) error {
	mount := filepath.Join(p.work, "mounted")
	if err := os.Mkdir(mount, 0700); err != nil {
		return err
	}
	if out, err := exec.Command("/usr/bin/hdiutil", "attach", "-readonly", "-nobrowse", "-noautoopen", "-mountpoint", mount, archive).CombinedOutput(); err != nil {
		images, infoErr := attachedImages()
		for _, image := range images {
			if sameArchive(image.Path, archive) {
				return errImageBusy
			}
		}
		if infoErr != nil || strings.Contains(strings.ToLower(string(out)), "resource busy") {
			return fmt.Errorf("open update: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return fmt.Errorf("%w: open update: %w (%s)", errUnusableImage, err, strings.TrimSpace(string(out)))
	}
	source := filepath.Join(mount, "Zee.app")
	info, copyErr := os.Lstat(source)
	var out []byte
	if os.IsNotExist(copyErr) || (copyErr == nil && !info.IsDir()) {
		copyErr = fmt.Errorf("%w: missing Zee.app", errUnusableImage)
	} else if copyErr == nil {
		cmd := exec.Command("/usr/bin/ditto", source, p.staged)
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		out, copyErr = cmd.CombinedOutput()
		if copyErr != nil && bytes.Contains(out, []byte("No space left on device")) {
			copyErr = unix.ENOSPC
		}
	}
	if msg, err := exec.Command("/usr/bin/hdiutil", "detach", mount).CombinedOutput(); err != nil {
		return fmt.Errorf("eject update: %w (%s)", err, strings.TrimSpace(string(msg)))
	}
	if copyErr != nil {
		return fmt.Errorf("copy update: %w (%s)", copyErr, strings.TrimSpace(string(out)))
	}
	return nil
}

// Exchange both names in one filesystem operation. If Launch Services
// rejects the new app immediately, put the previous one back.
func (p *Prepared) Install() (string, error) {
	if otherZeeRunning() {
		return "", fmt.Errorf("quit other copies of Zee before installing")
	}
	return p.apply(func(app string) error {
		out, err := exec.Command("/usr/bin/open", "-n", app).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	})
}

func (p *Prepared) apply(relaunch func(string) error) (string, error) {
	// After the swap, the work directory holds the previous app. Never
	// sweep it on a later update if rollback or the process itself fails.
	if err := os.Remove(filepath.Join(p.work, stagingMarker)); err != nil {
		return "", fmt.Errorf("prepare app swap: %w", err)
	}
	if err := swapBundles(p.installed, p.staged); err != nil {
		return "", err
	}
	if err := relaunch(p.installed); err != nil {
		if rollbackErr := swapBundles(p.installed, p.staged); rollbackErr != nil {
			// Never discard the last working copy on a failed rollback.
			p.work = ""
			return "", fmt.Errorf("restart failed: %w. Restore the previous app from %s: %v", err, p.staged, rollbackErr)
		}
		return "", fmt.Errorf("restart Zee: %w", err)
	}
	return p.installed, nil
}

func otherZeeRunning() bool {
	out, err := exec.Command("pgrep", "-x", "zee").Output()
	if err != nil {
		return false
	}
	self := os.Getpid()
	for _, field := range strings.Fields(string(out)) {
		if pid, err := strconv.Atoi(field); err == nil && pid != self {
			return true
		}
	}
	return false
}

func currentAppPath() (string, error) {
	app, ok := config.AppBundlePath()
	if !ok {
		return "", fmt.Errorf("updates require an installed Zee.app")
	}
	if filepath.Base(app) != "Zee.app" {
		return "", fmt.Errorf("unexpected app bundle %s", app)
	}
	return app, nil
}

const stagingMarker = ".zee-downloading"

func newStagingDir(dir string) (string, error) {
	work, err := os.MkdirTemp(dir, ".zee-update-")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(work, stagingMarker), nil, 0600); err != nil {
		os.RemoveAll(work)
		return "", err
	}
	return work, nil
}

type attachedImage struct {
	Path     string `json:"image-path"`
	Writable bool   `json:"writeable"`
	Owner    int    `json:"owner-uid"`
	Entities []struct {
		Mount string `json:"mount-point"`
	} `json:"system-entities"`
}

func attachedImages() ([]attachedImage, error) {
	data, err := exec.Command("/usr/bin/hdiutil", "info", "-plist").Output()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("/usr/bin/plutil", "-extract", "images", "json", "-o", "-", "-")
	cmd.Stdin = bytes.NewReader(data)
	data, err = cmd.Output()
	if err != nil {
		return nil, err
	}
	var images []attachedImage
	err = json.Unmarshal(data, &images)
	return images, err
}

// macOS can report /private/var for paths opened through /var.
func sameArchive(a, b string) bool {
	if filepath.Base(a) != filepath.Base(b) {
		return false
	}
	left, err := os.Lstat(a)
	if err != nil || left.Mode()&os.ModeSymlink != 0 {
		return false
	}
	right, err := os.Lstat(b)
	return err == nil && os.SameFile(left, right)
}

func markedStaging(work string) bool {
	if !strings.HasPrefix(filepath.Base(work), ".zee-update-") {
		return false
	}
	marker, err := os.Lstat(filepath.Join(work, stagingMarker))
	return err == nil && marker.Mode().IsRegular()
}

// An interrupted copy may be in the app's previous folder. Follow the
// cached image to its actual mount, even if Zee.app has since moved.
func releaseCachedMount(dir string) bool {
	archive := archivePath(dir)
	if _, err := os.Lstat(archive); os.IsNotExist(err) {
		return true
	}
	images, err := attachedImages()
	if err != nil {
		return false
	}
	for _, image := range images {
		if !sameArchive(image.Path, archive) {
			continue
		}
		if image.Writable || image.Owner != os.Getuid() {
			return false
		}
		for _, entity := range image.Entities {
			if entity.Mount == "" {
				continue
			}
			work := filepath.Dir(entity.Mount)
			if filepath.Base(entity.Mount) != "mounted" || !markedStaging(work) {
				return false
			}
			if exec.Command("/usr/bin/hdiutil", "detach", entity.Mount).Run() != nil {
				return false
			}
			removeStaging(work)
			return true
		}
		return false
	}
	return true
}

// Only interrupted downloads are disposable. Unmarked directories may
// contain a previous installation needed for manual recovery.
func sweepStaleStaging(dir string) {
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		work := filepath.Join(dir, entry.Name())
		if markedStaging(work) {
			removeStaging(work)
		}
	}
}

// Use an idle deadline, not a transfer deadline. Slow connections can take
// over an hour to fetch the bundled models even when data arrives steadily.
func download(parent context.Context, url, dest string, progress func(int64, int64), idle time.Duration) error {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	stall := errors.New("Download stalled. Check your connection and try again.")
	timer := time.AfterFunc(idle, func() { cancel(stall) })
	defer timer.Stop()
	offset := int64(0)
	if f, err := os.Lstat(dest); err == nil {
		if !f.Mode().IsRegular() {
			return errors.New("invalid update file")
		}
		offset = f.Size()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept-Encoding", "identity")
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return fmt.Errorf("download update: %w", err)
	}
	defer resp.Body.Close()
	flags := os.O_CREATE | os.O_WRONLY
	total := resp.ContentLength
	switch resp.StatusCode {
	case http.StatusOK:
		// This server ignored Range. Replace the partial file.
		offset = 0
		flags |= os.O_TRUNC
	case http.StatusPartialContent:
		var start, end int64
		if n, _ := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total); n != 3 || start != offset || end < start || end != total-1 {
			return errors.New("invalid update range")
		}
		flags |= os.O_APPEND
	case http.StatusRequestedRangeNotSatisfiable:
		// The process may have quit after writing the final byte.
		if offset > 0 && resp.Header.Get("Content-Range") == fmt.Sprintf("bytes */%d", offset) {
			return nil
		}
		if offset > 0 {
			os.Remove(dest)
		}
		return fmt.Errorf("download update: %s", resp.Status)
	default:
		return fmt.Errorf("download update: %s", resp.Status)
	}
	f, err := os.OpenFile(dest, flags|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	var last time.Time
	src := progressReader{resp.Body, func(n int) {
		timer.Reset(idle)
		offset += int64(n)
		if progress != nil && (time.Since(last) >= 150*time.Millisecond || offset == total) {
			progress(offset, total)
			last = time.Now()
		}
	}}
	_, err = io.Copy(f, src)
	timer.Stop()
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err != nil {
		return fmt.Errorf("download update: %w", err)
	}
	if total >= 0 && offset != total {
		return io.ErrUnexpectedEOF
	}
	return f.Sync()
}

func releaseChecksum(parent context.Context, url, name string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("download checksums: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download checksums: %s", resp.Status)
	}
	s := bufio.NewScanner(resp.Body)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) >= 2 && strings.TrimPrefix(fields[len(fields)-1], "*") == name {
			return fields[0], nil
		}
	}
	if err := s.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("%s is missing from checksums.txt", name)
}

func verifyChecksum(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("update checksum mismatch: got %s, want %s", got, want)
	}
	return nil
}

func validateBundle(app, version string) error {
	info := filepath.Join(app, "Contents", "Info.plist")
	identifier, err := plistValue(info, "CFBundleIdentifier")
	if err != nil || identifier != "com.zee.app" {
		return fmt.Errorf("invalid update bundle identifier %q", identifier)
	}
	gotVersion, err := plistValue(info, "CFBundleShortVersionString")
	if err != nil || gotVersion != strings.TrimPrefix(version, "v") {
		return fmt.Errorf("invalid update version %q, want %q", gotVersion, strings.TrimPrefix(version, "v"))
	}
	if out, err := exec.Command("codesign", "--verify", "--deep", "--strict", app).CombinedOutput(); err != nil {
		return fmt.Errorf("verify update signature: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func plistValue(path, key string) (string, error) {
	out, err := exec.Command("plutil", "-extract", key, "raw", "-o", "-", path).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("read %s: %w (%s)", key, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func swapBundles(installed, staged string) error {
	return unix.RenamexNp(installed, staged, unix.RENAME_SWAP)
}

type progressReader struct {
	io.Reader
	notify func(int)
}

func (r progressReader) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	if n > 0 {
		r.notify(n)
	}
	return n, err
}
