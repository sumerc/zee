package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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
}

var updates updater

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
	switch u.state.Phase {
	case "", "current", "failed":
		u.state = settings.UpdateState{Current: strings.TrimPrefix(version, "v")}
		u.phase("checking")
		go u.check()
	default:
		u.show()
	}
}

func (u *updater) check() {
	rel, err := update.CheckLatest(version)
	u.mu.Lock()
	switch {
	case err != nil:
		u.fail(err)
	case rel == nil:
		u.phase("current")
	default:
		u.state.Version = rel.Version
		u.phase("offer")
	}
	phase := u.state.Phase
	u.mu.Unlock()
	u.notifyWhenIdle(phase, false)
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
	case "retry":
		if u.state.Phase != "failed" {
			return
		}
		u.state = settings.UpdateState{Current: u.state.Current}
		u.phase("checking")
		go u.check()
	case "download":
		if u.state.Phase != "offer" {
			return
		}
		u.phase("downloading")
		go u.download(u.state.Version, u.state.Preview)
	case "install":
		if u.state.Phase != "ready" {
			return
		}
		u.phase("installing")
		if u.state.Preview {
			go func() {
				time.Sleep(time.Second)
				u.mu.Lock()
				defer u.mu.Unlock()
				u.phase("done")
				u.show()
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

func (u *updater) download(tag string, preview bool) {
	var p *update.Prepared
	var err error
	if preview {
		// Same presentation and actions, no network, bundle or TCC changes.
		for i := int64(1); i <= 100; i++ {
			time.Sleep(135 * time.Millisecond)
			u.progress(i*8200000, 820000000)
		}
		u.progress(0, 0)
		time.Sleep(1400 * time.Millisecond)
	} else {
		p, err = update.Prepare(update.Release{Version: tag}, u.progress)
	}
	u.mu.Lock()
	if err != nil {
		u.fail(err)
	} else {
		u.prepared = p
		u.phase("ready")
	}
	phase := u.state.Phase
	u.mu.Unlock()
	u.notifyWhenIdle(phase, preview)
}

func (u *updater) notifyWhenIdle(phase string, preview bool) {
	// Bringing a hidden window forward during dictation could change the
	// paste target. Notify between sessions.
	notify := func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.state.Phase == phase {
			u.show()
		}
	}
	if preview {
		notify()
	} else {
		settingsEdits <- notify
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
	u.show()
}
