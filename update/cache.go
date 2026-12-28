package update

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"

	"zee/config"
)

// Keep the last working installer while downloading a replacement.
// The receipt never supplies a path or download URL. Complete means we have
// the full DMG. Ready means the app inside also passed verification.
type receipt struct {
	Version, Checksum string
	Complete, Ready   bool
}

func cacheDir() string              { return filepath.Join(config.Dir(), "updates") }
func archivePath(dir string) string { return filepath.Join(dir, "update.dmg") }

func (r receipt) save(dir string) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return config.WritePrivate(filepath.Join(dir, "pending.json"), data)
}

func readReceipt(dir string) receipt {
	var r receipt
	data, err := os.ReadFile(filepath.Join(dir, "pending.json"))
	if err != nil || json.Unmarshal(data, &r) != nil {
		return receipt{}
	}
	return r
}

func discard(dir string) error {
	for _, path := range []string{archivePath(dir), filepath.Join(dir, "pending.json")} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Use a second slot only while replacing a verified DMG. Both slots
// have fixed names. A version from the release service never forms a path.
func cacheSlots() [2]string {
	dir := cacheDir()
	return [2]string{dir, filepath.Join(dir, "replacement")}
}

func cached(dir string) receipt {
	r := readReceipt(dir)
	if !releaseTag.MatchString(r.Version) {
		return receipt{}
	}
	f, err := os.Lstat(archivePath(dir))
	if err != nil || !f.Mode().IsRegular() || f.Size() == 0 {
		return receipt{}
	}
	return r
}

func transferDir(version string) string {
	dirs := cacheSlots()
	first := cached(dirs[0])
	if first.Version == version {
		return dirs[0]
	}
	second := cached(dirs[1])
	if second.Version == version {
		return dirs[1]
	}
	// A crash between saving the new receipt and deleting the old one
	// can leave two ready images. Keep the newer one.
	if first.Ready && (!second.Ready || !(Release{Version: second.Version}).NewerThan(first.Version)) {
		return dirs[1]
	}
	return dirs[0]
}

// DropPartial only retires the transfer that was just rechecked.
func DropPartial(version string) {
	for _, dir := range cacheSlots() {
		if r := readReceipt(dir); version != "" && r.Version == version && !r.Complete && !r.Ready {
			discard(dir)
		}
	}
}

var releaseTag = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+([-+][a-zA-Z0-9.+-]+)?$`)

// Pending restores the menu without a network request. Install always
// rechecks the bytes and bundle after a restart.
func Pending(current string) (Release, bool) {
	if current == "dev" || describeSuffix.MatchString(current) {
		return Release{}, false
	}
	var best receipt
	for _, dir := range cacheSlots() {
		r := cached(dir)
		if r.Version == "" {
			continue
		}
		rel := Release{Version: r.Version}
		if !rel.NewerThan(current) {
			// A manual upgrade can supersede an interrupted copy. Don't
			// unlink the backing file while its hidden volume is attached.
			if _, err := parseSemver(current); err == nil && (!r.Complete || releaseCachedMount(dir)) {
				discard(dir)
			}
			continue
		}
		if best.Version == "" || r.Ready && !best.Ready || r.Ready == best.Ready && rel.NewerThan(best.Version) {
			best = r
		}
	}
	return Release{Version: best.Version}, best.Ready
}

// Downloaded allows a retry after a local staging error without another
// network request. prepare still checks the checksum before mounting.
func Downloaded(version string) bool {
	r := cached(transferDir(version))
	return r.Version == version && r.Complete
}

// A partial download also takes up space. Only a complete replacement
// can be retried offline.
func Replacement(saved string) (version string, complete bool) {
	for _, dir := range cacheSlots() {
		r := cached(dir)
		if !r.Ready && (Release{Version: r.Version}).NewerThan(saved) {
			return r.Version, r.Complete
		}
	}
	return "", false
}

// Recheck both slots before honoring a click from an older window.
func DiscardReplacement(saved, target string) error {
	slots := cacheSlots()
	if cached(slots[1]).Version == saved {
		slots[0], slots[1] = slots[1], slots[0]
	}
	current, next := cached(slots[0]), cached(slots[1])
	if !current.Ready || current.Version != saved || next.Ready || next.Version != target || !(Release{Version: target}).NewerThan(saved) {
		return errors.New("The saved downloads changed. Check again.")
	}
	if next.Complete && !releaseCachedMount(slots[1]) {
		return errors.New("Close the newer disk image and try again.")
	}
	return discard(slots[1])
}
