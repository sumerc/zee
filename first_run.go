package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"zee/alert"
	"zee/config"
	"zee/localmodel"
	"zee/log"
	"zee/permissions"
	"zee/settings"
	"zee/setup"
	"zee/transcriber"
)

// Set only on the disposable test bundle. Never enter the tray or use the
// installed app's config, model, logging or login-item paths in that build.
var setupTest string

func runSetupTest() {
	dir, err := os.MkdirTemp("", "zee-setup-test-")
	if err != nil {
		fatal("Cannot create the test folder: %v", err)
	}
	defer os.RemoveAll(dir)
	config.SetDir(dir)
	// Use the signed speech models. The writable model directory defaults
	// to the disposable config folder, even if the shell set an override.
	for k, v := range map[string]string{"ZEE_CONFIG_DIR": dir, "ZEE_MODELS_DIR": "", "ZEE_LOG_PATH": dir} {
		if err := os.Setenv(k, v); err != nil {
			alert.Error(err.Error())
			return
		}
	}
	if err := localmodel.SyncBundle(); err != nil {
		alert.Error(err.Error())
		return
	}
	transcriber.SetKeySource(config.APIKey)
	log.SetDir(dir)
	if log.Init() == nil {
		defer log.Close()
	}
	// Clear the entries when the window closes. Repeat on launch in case
	// the previous test crashed or was force-quit.
	if err := resetSetupTestPermissions(); err != nil {
		alert.Error(err.Error())
		return
	}
	defer func() {
		if err := resetSetupTestPermissions(); err != nil {
			alert.Warn(err.Error())
		}
	}()
	if permissions.MicrophoneStatus() != permissions.MicNotDetermined || permissions.InitialAccessibility() {
		alert.Error("macOS kept a previous permission. Quit and reopen Zee Setup Test to start fresh.")
		return
	}
	if _, err := firstRun(true); err != nil {
		alert.Error(err.Error())
	}
}

func resetSetupTestPermissions() error {
	var errs []error
	for _, service := range []string{"Microphone", "Accessibility"} {
		if out, err := exec.Command("/usr/bin/tccutil", "reset", service, "com.zee.setup-test").CombinedOutput(); err != nil {
			errs = append(errs, fmt.Errorf("Could not reset %s for Zee Setup Test: %w\n%s", service, err, out))
		}
	}
	return errors.Join(errs...)
}

// Run before loadConfig, which can create config.json when it normalizes
// post-processing defaults. Closing Setup must leave a fresh launch fresh.
func firstRun(test bool) (bool, error) {
	if err := config.Load(); err != nil {
		return false, err
	}
	s := config.Get()
	pending := filepath.Join(config.Dir(), "setup-test-pending")
	repair := false
	if !test {
		if _, err := os.Stat(config.SettingsPath()); err == nil {
			for _, p := range transcriber.Providers() {
				if p.Available() || (p.Name == s.Provider && p.Status(s.Model).Ready) {
					if !config.IsAppBundle() {
						return true, nil
					}
					needs := needsPermissions(s.AutoPaste, permissions.MicrophoneStatus(), permissions.HasAccessibility)
					resume, err := resumeSetup(pending, needs)
					if err != nil {
						return false, err
					}
					if !resume {
						return true, nil
					}
					repair = true
					break
				}
			}
			if err := config.CredentialsError(); !repair && err != nil {
				return false, err
			}
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return false, err
	}
	args := []string{"-from-zee", "-setup"}
	if repair {
		args = append(args, "-repair")
	}
	if test {
		args = append(args, "-disposable")
	}
	cmd := exec.Command(filepath.Join(filepath.Dir(exe), "zee-settings"), args...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return false, err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	defer out.Close()
	tail := &tailWriter{max: settingsStderrMax}
	cmd.Stderr = tail
	if err := cmd.Start(); err != nil {
		return false, err
	}
	log.Info(fmt.Sprintf("setup opened repair=%t", repair))
	ok, err := serveSetup(out, in, s, repair)
	log.Info(fmt.Sprintf("setup closed completed=%t", ok))
	// EOF tells the helper to quit after a successful Finish.
	in.Close()
	io.Copy(io.Discard, out)
	if waitErr := cmd.Wait(); waitErr != nil {
		return false, fmt.Errorf("setup window: %w\n%s", waitErr, strings.TrimSpace(string(tail.buf)))
	}
	if ok && repair && err == nil {
		err = os.Remove(pending)
	}
	return ok, err
}

// macOS can relaunch Zee immediately after a grant. Until Done, a
// successful permission check alone must not bypass the dictation test.
func resumeSetup(pending string, needsAccess bool) (bool, error) {
	if needsAccess {
		return true, os.WriteFile(pending, nil, 0600)
	}
	_, err := os.Stat(pending)
	if os.IsNotExist(err) {
		return false, nil
	}
	return true, err
}

func needsPermissions(paste bool, mic permissions.MicStatus, trusted func() bool) bool {
	return mic != permissions.MicGranted || (paste && !trusted())
}

func serveSetup(r io.Reader, w io.Writer, initial config.Settings, existing bool) (bool, error) {
	session := setup.Window{Existing: existing}
	defer session.Close()
	enc := json.NewEncoder(w)
	if err := enc.Encode(settings.Reply{Settings: initial}); err != nil {
		return false, err
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, settingsLineMax)
	var lastStatus string
	for sc.Scan() {
		var req settings.Request
		if json.Unmarshal(sc.Bytes(), &req) != nil || req.Setup == nil {
			continue
		}
		// An incomplete preview closes without saving or starting the tray.
		// Only the disposable binary accepts this operation.
		if setupTest == "yes" && req.Setup.Op == "dismiss" {
			return false, enc.Encode(settings.Reply{ID: req.ID, Setup: &setup.Progress{}})
		}
		state, err := session.Handle(*req.Setup)
		// Log transitions only. The transcript, audio and typed keys stay
		// out of the diagnostic log, including during frequent status reads.
		status := fmt.Sprintf("phase=%s mic=%s accessibility=%t shortcut=%t pasteboard=%t",
			state.Phase, state.Mic, state.Accessibility, state.ShortcutTested, state.Verified)
		if status != lastStatus || req.Setup.Op != "status" {
			log.Info("setup " + req.Setup.Op + " " + status)
			if state.Error != "" {
				log.Warn("setup test: " + state.Error)
			}
			lastStatus = status
		}
		reply := settings.Reply{ID: req.ID, Setup: &state}
		if err != nil {
			log.Warnf("setup %s: %v", req.Setup.Op, err)
			reply.Err = err.Error()
		}
		if err := enc.Encode(reply); err != nil {
			return false, err
		}
		if state.Phase == "finished" {
			return true, nil
		}
	}
	return false, sc.Err()
}
