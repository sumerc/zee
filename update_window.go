package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"zee/alert"
	"zee/log"
	"zee/settings"
	"zee/tray"
	"zee/update"
)

// The menu and the nonmodal window share one transfer. Closing the window
// cannot cancel it or start a second download.
type updater struct {
	mu       sync.Mutex
	state    settings.UpdateState
	prepared *update.Prepared
	window   *json.Encoder
	cancel   context.CancelFunc
}

var updates updater

func (u *updater) restore(current string) {
	rel, ready := update.Pending(current)
	if rel.Version == "" {
		return
	}
	u.state = settings.UpdateState{Current: strings.TrimPrefix(current, "v"), Version: rel.Version}
	if ready {
		u.phase("ready")
	} else {
		u.phase("paused")
	}
}

func openUpdate() { go updates.open() }

func previewUpdate() {
	dir, err := os.MkdirTemp("", "zee-update-preview-")
	if err != nil {
		fatal("Cannot create the preview folder: %v", err)
	}
	defer os.RemoveAll(dir)
	if err := os.Setenv("ZEE_CONFIG_DIR", dir); err != nil {
		fatal("Cannot isolate the preview: %v", err)
	}
	updates.state = settings.UpdateState{Current: "0.5.0", Version: "0.5.1", Phase: "offer", Preview: true}
	tray.OnCheckUpdate(openUpdate)
	tray.SetUpdateTitle(updateLabel(updates.state))
	quit := tray.Init()
	openUpdate()
	<-quit
}

func (u *updater) open() {
	u.mu.Lock()
	defer u.mu.Unlock()
	// An offer can stay in the menu for weeks after Later. Refresh it
	// when reopened, without disturbing a verified offline installation.
	if !u.state.Preview && (u.state.Phase == "" || u.state.Phase == "current" || u.state.Phase == "offer") {
		u.state = settings.UpdateState{Current: strings.TrimPrefix(version, "v")}
		u.phase("checking")
		go u.check(true)
		return
	}
	u.show()
}

func (u *updater) check(show bool) {
	rel, err := update.CheckLatest(version)
	u.mu.Lock()
	u.checked(rel, err, !show)
	phase := u.state.Phase
	u.mu.Unlock()
	if show {
		u.notifyWhenIdle(phase)
	}
}

func (u *updater) checked(rel *update.Release, err error, resume bool) {
	if resume && !u.state.Preview && err == nil && (rel == nil || rel.Version != u.state.Version) {
		update.DropPartial(u.state.Version)
	}
	switch {
	case err != nil:
		u.fail(err)
	case rel == nil:
		u.state.Version = ""
		u.phase("current")
	case resume && rel.Version == u.state.Version:
		u.startDownload("download")
	default:
		u.state.Version = rel.Version
		u.phase("offer")
	}
}

// Check against the downloaded version. The user can still install the
// verified copy offline until they explicitly choose a new download.
func (u *updater) checkNewer(downloaded string) {
	rel, err := update.CheckLatest(downloaded)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.checkedNewer(rel, err)
}

func (u *updater) checkedNewer(rel *update.Release, err error) {
	u.state.Newer, u.state.Note = "", ""
	switch {
	case err != nil:
		log.Warnf("check for newer update: %v", err)
		u.state.Note = "Couldn’t check for updates."
	case rel == nil:
		u.state.Note = "No newer version available."
	default:
		u.state.Newer = rel.Version
	}
	u.phase("ready")
}

// Recheck the tag before resuming a partial file. If a release was
// withdrawn, offer its successor and wait for explicit consent.
func (u *updater) resume() {
	if u.restoreSaved("") {
		return
	}
	if u.state.Preview || (u.state.Version != "" && update.Downloaded(u.state.Version)) {
		u.startDownload("download")
		return
	}
	u.phase("checking")
	go u.check(false)
}

// A failed replacement must not hide the older, usable installer. On a
// retry, also allow returning to the same installer after a swap failure.
func (u *updater) restoreSaved(note string) bool {
	if u.state.Preview {
		return false
	}
	rel, ready := update.Pending(version)
	if !ready || (note != "" && rel.Version == u.state.Version) {
		return false
	}
	u.state = settings.UpdateState{Current: u.state.Current, Version: rel.Version, Note: note}
	u.phase("ready")
	return true
}

// Called with mu held, including while writing a complete message to the pipe.
func (u *updater) show() {
	if u.window != nil && u.window.Encode(settings.Reply{Show: true}) == nil {
		return
	}
	exe, err := os.Executable()
	if err == nil {
		cmd := exec.Command(filepath.Join(filepath.Dir(exe), "zee-settings"), "-from-zee", "-update")
		err = u.start(cmd)
	}
	if err != nil {
		go alert.Warn("Could not open Zee Update.\n\n" + err.Error())
	}
}

func (u *updater) start(cmd *exec.Cmd) error {
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return err
	}
	tail := &tailWriter{max: settingsStderrMax}
	cmd.Stderr = tail
	if err := cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return err
	}
	enc := json.NewEncoder(in)
	u.window = enc
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			var req settings.Request
			if json.Unmarshal(sc.Bytes(), &req) != nil || req.Update == "" {
				continue
			}
			u.mu.Lock()
			if u.window != enc {
				u.mu.Unlock()
				break
			}
			u.action(req.Update)
			err := enc.Encode(settings.Reply{ID: req.ID, Update: &u.state})
			u.mu.Unlock()
			if err != nil {
				break
			}
		}
		in.Close()
		if err := cmd.Wait(); err != nil {
			log.Errorf("update window: %v %s", err, tail.buf)
		}
		u.mu.Lock()
		if u.window == enc {
			u.window = nil
		}
		u.mu.Unlock()
	}()
	return nil
}

func (u *updater) phase(phase string) {
	u.state.Phase = phase
	if !u.state.Preview {
		if phase == "ready" {
			u.state.Replacement, u.state.CanRetry = update.Replacement(u.state.Version)
		}
		log.Info("update: " + phase + " " + u.state.Version)
	}
	tray.SetUpdateTitle(updateLabel(u.state))
}

func updateLabel(s settings.UpdateState) string {
	switch s.Phase {
	case "checking":
		return "Checking for Updates…"
	case "offer":
		return "Update to Zee " + strings.TrimPrefix(s.Version, "v") + "…"
	case "downloading":
		if s.Total > 0 {
			return fmt.Sprintf("Downloading Update · %d%%", 100*s.Received/s.Total)
		}
		return "Downloading Update…"
	case "paused":
		return "Resume Update…"
	case "failed":
		return "Update Failed · Try Again…"
	case "verifying":
		return "Verifying Update…"
	case "ready":
		return "Install Update and Restart…"
	case "installing":
		return "Installing Update…"
	case "done":
		return "Update Preview Complete"
	default:
		return "Check for Updates…"
	}
}

func (u *updater) fail(err error) {
	log.Errorf("update: %v", err)
	u.state.Error = err.Error()
	u.phase("failed")
}

func (u *updater) action(op string) {
	switch op {
	case "check-newer":
		if u.state.Phase == "ready" && !u.state.Preview {
			u.phase("checking")
			go u.checkNewer(u.state.Version)
		}
	case "keep":
		if u.state.Phase == "ready" {
			u.state.Newer, u.state.Note = "", ""
		}
	case "discard-replacement":
		if u.state.Phase != "ready" || u.state.Preview || u.state.Newer != "" || u.state.Replacement == "" {
			return
		}
		if err := update.DiscardReplacement(u.state.Version, u.state.Replacement); err != nil {
			log.Errorf("discard replacement: %v", err)
			u.state.Note = "Couldn’t remove the newer download."
		} else {
			u.state.Note = "Newer download removed."
		}
		u.phase("ready")
	case "replace", "retry-staging":
		target := u.state.Newer
		if op == "retry-staging" {
			if !u.state.CanRetry || u.state.Newer != "" {
				return
			}
			target = u.state.Replacement
		}
		if u.state.Phase == "ready" && target != "" {
			if u.prepared != nil {
				u.prepared.Close()
				u.prepared = nil
			}
			u.state.Version = target
			u.startDownload(op)
		}
	case "retry":
		if u.state.Phase != "failed" {
			return
		}
		u.state.Error = ""
		u.resume()
	case "download":
		switch u.state.Phase {
		case "offer":
			u.startDownload(op)
		case "paused":
			u.resume()
		}
	case "cancel":
		if u.state.Phase == "downloading" && u.cancel != nil {
			u.cancel()
		}
	case "install":
		if u.state.Phase != "ready" {
			return
		}
		if u.prepared == nil && !u.state.Preview {
			// Restored after Later or an installation failure. Revalidate
			// and stage the saved DMG outside the recording loop.
			u.startDownload(op)
			return
		}
		u.phase("installing")
		if u.state.Preview {
			go func() {
				time.Sleep(time.Second)
				u.mu.Lock()
				defer u.mu.Unlock()
				u.phase("done")
			}()
			return
		}
		// The recording loop runs edits only after recording, inference and
		// paste finish. It blocks new sessions during the actual swap.
		go func() { settingsEdits <- u.install }()
	case "done":
		if u.state.Preview && u.state.Phase == "done" {
			tray.Quit()
		}
	}
}

func (u *updater) progress(n, total int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.state.Received, u.state.Total = n, total
	if total == 0 {
		u.phase("verifying")
		return
	}
	tray.SetUpdateTitle(updateLabel(u.state))
}

// Only explicit offline actions forbid network fallback. A Download click
// can replace a file that disappeared since the window last refreshed.
func (u *updater) startDownload(op string) {
	u.state.Newer, u.state.Note = "", ""
	install := op == "install"
	cachedOnly := install || op == "retry-staging"
	u.state.Replacement, u.state.CanRetry = "", false
	ctx, cancel := context.WithCancel(context.Background())
	u.cancel = cancel
	u.state.Received, u.state.Total = 0, 0
	if cachedOnly {
		u.phase("verifying")
	} else {
		u.phase("downloading")
	}
	go u.download(ctx, cancel, u.state.Version, u.state.Preview, install, cachedOnly)
}

func (u *updater) download(ctx context.Context, cancel context.CancelFunc, tag string, preview, install, cachedOnly bool) {
	defer cancel()
	var p *update.Prepared
	var err error
	if preview {
		for i := int64(1); i <= 100 && ctx.Err() == nil; i++ {
			time.Sleep(135 * time.Millisecond)
			u.progress(i*8200000, 820000000)
		}
		if ctx.Err() == nil {
			u.progress(0, 0)
			time.Sleep(1400 * time.Millisecond)
		}
	} else if cachedOnly {
		p, err = update.Restage(ctx, update.Release{Version: tag})
	} else {
		p, err = update.Prepare(ctx, update.Release{Version: tag}, u.progress)
	}
	// The visible window polls status. A hidden window must never be
	// shown or focused by completion, cancellation or failure.
	u.mu.Lock()
	defer u.mu.Unlock()
	u.cancel = nil
	switch {
	case ctx.Err() != nil:
		if p != nil {
			p.Close()
		}
		if !u.restoreSaved("Newer download paused.") {
			u.phase("paused")
		}
	case err != nil:
		u.downloadFailed(err)
	default:
		u.prepared = p
		u.phase("ready")
		if install {
			u.action("install")
		}
	}
}

func (u *updater) downloadFailed(err error) {
	if errors.Is(err, syscall.ENOSPC) {
		log.Errorf("update: %v", err)
		// Even the older installer can need room for a fresh copy.
		// Keep Discard available if the user tried that installer first.
		if u.restoreSaved("") {
			u.state.Note = "Not enough disk space."
			return
		}
		u.fail(errors.New("Not enough disk space. Free up space and try again."))
		return
	}
	if u.restoreSaved("Newer update failed. Your download is still available.") {
		log.Errorf("replacement update: %v", err)
	} else {
		u.fail(err)
	}
}

// Only the user's initial Check for Updates opens a window. Wait until
// dictation and paste have finished before taking focus.
func (u *updater) notifyWhenIdle(phase string) {
	settingsEdits <- func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.state.Phase == phase {
			u.show()
		}
	}
}

func (u *updater) install() {
	u.mu.Lock()
	p := u.prepared
	u.prepared = nil
	u.mu.Unlock()
	_, err := p.Install()
	p.Close()
	if err == nil {
		gracefulShutdown()
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.fail(err)
}
