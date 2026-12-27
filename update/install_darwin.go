//go:build darwin

package update

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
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

var updateHTTPClient = &http.Client{Timeout: time.Hour}

// Prepared is a verified copy on the same volume as the running app.
// Until Install, the running app and its models are untouched.
type Prepared struct {
	work, installed, staged string
}

func (p *Prepared) Close() { os.RemoveAll(p.work) }

func Install(rel Release) (string, error) {
	p, err := Prepare(rel, nil)
	if err != nil {
		return "", err
	}
	defer p.Close()
	return p.Install()
}

// Prepare reports bytes received and the total (-1 if unknown). A total of
// zero means the transfer finished and verification has started.
func Prepare(rel Release, progress func(int64, int64)) (*Prepared, error) {
	app, err := currentAppPath()
	if err != nil {
		return nil, err
	}
	if otherZeeRunning() {
		return nil, fmt.Errorf("quit other copies of Zee before updating")
	}
	sweepStaleStaging(filepath.Dir(app))
	return prepare(app, rel, rel.AssetURL(), rel.ChecksumsURL(), progress)
}

func prepare(app string, rel Release, assetURL, checksumsURL string, progress func(int64, int64)) (*Prepared, error) {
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
	archive := filepath.Join(work, "update.dmg")
	want, err := releaseChecksum(checksumsURL, rel.AssetName())
	if err != nil {
		return nil, err
	}
	if err := download(assetURL, archive, progress); err != nil {
		return nil, err
	}
	if progress != nil {
		progress(0, 0)
	}
	if err := p.stage(archive, want, rel.Version); err != nil {
		return nil, err
	}
	_ = os.Remove(archive)
	ready = true
	return p, nil
}

func (p *Prepared) stage(archive, checksum, version string) error {
	if err := verifyChecksum(archive, checksum); err != nil {
		return err
	}
	mount := filepath.Join(p.work, "mounted")
	if err := os.Mkdir(mount, 0700); err != nil {
		return err
	}
	if out, err := exec.Command("/usr/bin/hdiutil", "attach", "-readonly", "-nobrowse", "-noautoopen", "-mountpoint", mount, archive).CombinedOutput(); err != nil {
		return fmt.Errorf("open update: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	out, copyErr := exec.Command("/usr/bin/ditto", filepath.Join(mount, "Zee.app"), p.staged).CombinedOutput()
	if msg, err := exec.Command("/usr/bin/hdiutil", "detach", mount).CombinedOutput(); err != nil {
		return fmt.Errorf("eject update: %w (%s)", err, strings.TrimSpace(string(msg)))
	}
	if copyErr != nil {
		return fmt.Errorf("copy update: %w (%s)", copyErr, strings.TrimSpace(string(out)))
	}
	return validateBundle(p.staged, version)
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

// Only interrupted downloads are disposable. Unmarked directories may
// contain a previous installation needed for manual recovery.
func sweepStaleStaging(dir string) {
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), ".zee-update-") {
			continue
		}
		work := filepath.Join(dir, entry.Name())
		if _, err := os.Stat(filepath.Join(work, stagingMarker)); err == nil {
			os.RemoveAll(work)
		}
	}
}

func download(url, dest string, progress func(int64, int64)) error {
	resp, err := updateHTTPClient.Get(url)
	if err != nil {
		return fmt.Errorf("download update: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download update: %s", resp.Status)
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer f.Close()

	var total int64
	var last time.Time
	var src io.Reader = resp.Body
	if progress != nil {
		src = progressReader{resp.Body, func(n int) {
			total += int64(n)
			if time.Since(last) >= 150*time.Millisecond || total == resp.ContentLength {
				progress(total, resp.ContentLength)
				last = time.Now()
			}
		}}
	}
	if _, err := io.Copy(f, src); err != nil {
		return fmt.Errorf("download update: %w", err)
	}
	return f.Sync()
}

func releaseChecksum(url, name string) (string, error) {
	resp, err := updateHTTPClient.Get(url)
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
