package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"zee/audio"
	"zee/config"
	"zee/encoder"
	"zee/focus"
	"zee/hotkey"
	"zee/localmodel"
	"zee/overlay"
	"zee/permissions"
	"zee/posttranscribe"
	"zee/settings"
	"zee/setup"
	"zee/transcriber"
	"zee/update"
)

// TestRecordSessionsBlocksDuringInference verifies the guard's missing half:
// isRecording must stay true for the WHOLE record+transcribe cycle, not just
// while recording. It drives the real recordSessions loop with a fake capture
// and a fake transcriber whose "inference" takes 800ms, then checks isRecording
// is still set mid-inference. Combined with TestListenHotkey_StopsTrayRecording
// (a press while isRecording is true starts no new session), this proves a
// hotkey press during inference is blocked.
func TestRecordSessionsBlocksDuringInference(t *testing.T) {
	audio.DisableBeep()
	isRecording.Store(false)

	fake := transcriber.NewFake("hello", nil)
	fake.SetDelay(800 * time.Millisecond) // simulated inference window
	activeTranscriber = fake

	ctx, err := audio.NewFakeContext("test/data/short.wav", false)
	if err != nil {
		t.Fatalf("fake audio context: %v", err)
	}
	capture, err := ctx.NewCapture(nil, audio.CaptureConfig{
		SampleRate: encoder.SampleRate, Channels: encoder.Channels,
	})
	if err != nil {
		t.Fatalf("fake capture: %v", err)
	}
	defer capture.Close()

	var cycles int32
	afterRecordCycle = func() { atomic.AddInt32(&cycles, 1) }
	defer func() { afterRecordCycle = nil }()

	sessions := make(chan recSession, 1)
	loopDone := make(chan struct{})
	go func() { recordSessions(func() audio.CaptureDevice { return capture }, sessions, nil); close(loopDone) }()

	// Start a recording, let it capture briefly, then stop it (as a keyup would)
	// so the 800ms "inference" begins.
	sessions <- recSession{Stop: resetStop(), SilenceClose: &atomic.Bool{}, Ended: make(chan struct{})}
	time.Sleep(150 * time.Millisecond)
	requestStop()

	// Mid-inference: the guard must still be engaged, and isTranscribing (which
	// drives the blue icon + denied beep) must be set.
	time.Sleep(250 * time.Millisecond)
	if !isRecording.Load() {
		t.Fatal("isRecording cleared during inference — a re-record would NOT be blocked")
	}
	if !isTranscribing.Load() {
		t.Fatal("isTranscribing not set during inference — no blue icon / denied beep")
	}

	// Wait out the cycle, confirm both flags were released after inference.
	deadline := time.Now().Add(3 * time.Second)
	for atomic.LoadInt32(&cycles) < 1 {
		if time.Now().After(deadline) {
			t.Fatal("record cycle never completed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if isRecording.Load() || isTranscribing.Load() {
		t.Fatal("isRecording/isTranscribing still set after inference completed")
	}

	// Terminate the loop cleanly so it doesn't leak into other tests.
	close(sessions)
	<-loopDone
}

// TestRecordSessionsPicksUpDeviceSwitch reproduces the "Start auto-releases"
// bug: when the selected mic is unplugged mid-run, the device monitor swaps the
// capture device to system default, but recordSessions kept using a frozen
// reference to the old (now-gone) device — so every recording aborted with
// "device reinit failed: No device". recordSessions must read the current
// device (via getCapture) each iteration. With the old by-value behavior the
// post-swap session still uses device A and this test fails.
func TestRecordSessionsPicksUpDeviceSwitch(t *testing.T) {
	audio.DisableBeep()
	isRecording.Store(false)

	activeTranscriber = transcriber.NewFake("hello", nil)

	ctx, err := audio.NewFakeContext("test/data/short.wav", false)
	if err != nil {
		t.Fatalf("fake audio context: %v", err)
	}
	capA, _ := ctx.NewNamedCapture("A")
	capB, _ := ctx.NewNamedCapture("B")
	fa := capA.(*audio.FakeCapture)
	fb := capB.(*audio.FakeCapture)

	var mu sync.Mutex
	current := capA
	getCapture := func() audio.CaptureDevice {
		mu.Lock()
		defer mu.Unlock()
		return current
	}

	var cycles int32
	afterRecordCycle = func() { atomic.AddInt32(&cycles, 1) }
	defer func() { afterRecordCycle = nil }()

	sessions := make(chan recSession, 1)
	loopDone := make(chan struct{})
	go func() { recordSessions(getCapture, sessions, nil); close(loopDone) }()

	runSession := func() {
		want := atomic.LoadInt32(&cycles) + 1
		sessions <- recSession{Stop: resetStop(), SilenceClose: &atomic.Bool{}, Ended: make(chan struct{})}
		time.Sleep(120 * time.Millisecond)
		requestStop()
		deadline := time.Now().Add(3 * time.Second)
		for atomic.LoadInt32(&cycles) < want {
			if time.Now().After(deadline) {
				t.Fatalf("record cycle %d never completed", want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	runSession() // session 1 → device A

	mu.Lock() // mic unplugged: monitor swapped to device B
	current = capB
	mu.Unlock()

	runSession() // session 2 → must be device B, not the stale A

	close(sessions)
	<-loopDone

	if fb.Starts.Load() == 0 {
		t.Fatal("device switch ignored: the session after the swap did not use the new device")
	}
	if fa.Starts.Load() != 1 {
		t.Fatalf("stale device A was used %d times, want 1 (only the pre-swap session)", fa.Starts.Load())
	}
}

// TestListenHotkey_TrayStopNoStaleSignal: a toggle recording ended from the
// tray must leave the hotkey ready — the very next tap starts a new session
// (it used to be eaten as the stop tap of the finished one), and that session
// is not stopped by a stale signal from the old one.
func TestListenHotkey_TrayStopNoStaleSignal(t *testing.T) {
	hk := hotkey.NewFake()
	sessions := make(chan recSession, 3)
	longPress := 100 * time.Millisecond

	go listenHotkey(hk, longPress, sessions)

	// 1. Short tap → enters toggle mode
	isRecording.Store(false)
	hk.SimKeydown()
	sess1 := <-sessions
	time.Sleep(10 * time.Millisecond)
	hk.SimKeyup()

	// 2. Tray stop ends the recording externally; recordSessions closes Ended
	// and releases the cycle.
	requestStop()
	select {
	case <-sess1.Stop:
	case <-time.After(time.Second):
		t.Fatal("tray stop did not end session")
	}
	close(sess1.Ended)
	isRecording.Store(false)
	time.Sleep(20 * time.Millisecond) // let listenHotkey leave WaitStop

	// 3. The next tap starts a new session at once
	hk.SimKeydown()
	var sess2 recSession
	select {
	case sess2 = <-sessions:
	case <-time.After(time.Second):
		t.Fatal("first tap after a tray stop was swallowed instead of starting a recording")
	}
	time.Sleep(10 * time.Millisecond)
	hk.SimKeyup()

	select {
	case <-sess2.Stop:
		t.Fatal("new session immediately stopped by stale stopCh signal")
	case <-time.After(300 * time.Millisecond):
		// session stayed alive
	}
	isRecording.Store(false)
}

func TestListenHotkey_StopsTrayRecording(t *testing.T) {
	hk := hotkey.NewFake()
	sessions := make(chan recSession, 3)
	longPress := 100 * time.Millisecond

	go listenHotkey(hk, longPress, sessions)

	// Simulate tray-initiated recording
	stop := resetStop()
	isRecording.Store(true)

	// Hotkey press should stop it, not start a new one
	hk.SimKeydown()
	hk.SimKeyup()

	select {
	case <-stop:
	case <-time.After(time.Second):
		t.Fatal("hotkey did not stop tray-initiated recording")
	}

	// Should not have queued a new session
	select {
	case <-sessions:
		t.Fatal("hotkey started a new session while recording was active")
	case <-time.After(100 * time.Millisecond):
	}
}

// TestTryStartSessionDeniesDuringCycle pins the shared record-request guard: a
// request while a cycle is active (recording OR still transcribing — both keep
// isRecording set) is denied and enqueues nothing. Both the hotkey and the tray
// "Start Recording" button route through tryStartSession, so this closes the bug
// where a tray click during inference queued an unattended recording.
func TestTryStartSessionDeniesDuringCycle(t *testing.T) {
	isRecording.Store(true)
	defer isRecording.Store(false)

	sessions := make(chan recSession, 1)
	if sc := tryStartSession(sessions); sc != nil {
		t.Fatal("tryStartSession should deny (return nil) while a cycle is active")
	}
	select {
	case <-sessions:
		t.Fatal("no session should be enqueued while a cycle is active")
	default:
	}
}

// TestTryStartSessionEnqueuesWhenIdle verifies the happy path: idle → a session
// is enqueued and its SilenceClose handle returned.
func TestTryStartSessionEnqueuesWhenIdle(t *testing.T) {
	isRecording.Store(false)
	// tryStartSession claims the cycle (isRecording=true) instead of leaving that
	// to recordSessions, which isn't running here — release it like a real cycle
	// end would, so later tests start idle.
	defer isRecording.Store(false)

	sessions := make(chan recSession, 1)
	sc := tryStartSession(sessions)
	if sc == nil {
		t.Fatal("tryStartSession should return a handle when idle")
	}
	select {
	case <-sessions:
	default:
		t.Fatal("tryStartSession should enqueue a session when idle")
	}
}

// TestDeviceChangeAction pins the hotplug decision table — in particular the
// regression where a session started while the preferred mic was unplugged:
// the preference must still win the moment the device is attached.
func TestDeviceChangeAction(t *testing.T) {
	jabra := "Jabra EVOLVE 20 MS"
	cases := []struct {
		name      string
		names     []string
		selected  string
		preferred string
		want      deviceAction
	}{
		{"selected mic unplugged", []string{"MacBook Pro Microphone"}, jabra, jabra, switchToDefault},
		{"preferred plugged in while on default", []string{"MacBook Pro Microphone", jabra}, "", jabra, switchToPreferred},
		{"started without preferred, it appears later", []string{jabra}, "", jabra, switchToPreferred},
		{"on default, no preference", []string{jabra}, "", "", keepDevice},
		{"selected still attached", []string{"MacBook Pro Microphone", jabra}, jabra, jabra, keepDevice},
		{"preferred absent, stay on default", []string{"MacBook Pro Microphone"}, "", jabra, keepDevice},
	}
	for _, c := range cases {
		if got := deviceChangeAction(c.names, c.selected, c.preferred); got != c.want {
			t.Errorf("%s: deviceChangeAction(%v, sel=%q, pref=%q) = %v, want %v",
				c.name, c.names, c.selected, c.preferred, got, c.want)
		}
	}
}

// TestTagColor: a profile gets a palette colour on first use, saved to
// config.json; a colour the user set is kept, unused profiles get none, and
// "none" writes nothing.
func TestTagColor(t *testing.T) {
	config.SetDir(t.TempDir())
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}

	if c := tagColor(""); c != "" {
		t.Errorf("tagColor(\"\") = %q, want none", c)
	}
	if _, err := os.Stat(config.SettingsPath()); err == nil {
		t.Error("config.json written although no profile was used")
	}

	config.Update(func(s *config.Settings) {
		s.PostTranscribe.Profiles = posttranscribe.Defaults()
		f := s.PostTranscribe.Profiles["friendly"]
		f.Color = "#123456"
		s.PostTranscribe.Profiles["friendly"] = f
	})
	if c := tagColor("friendly"); c != "#123456" {
		t.Errorf("friendly = %q, want the user's #123456 kept", c)
	}
	got := tagColor("clean")
	if !slices.Contains(overlay.TagColors, got) {
		t.Errorf("clean = %q, want a palette colour", got)
	}

	if err := config.Load(); err != nil { // read back what was saved
		t.Fatal(err)
	}
	pt := config.Get().PostTranscribe
	if pt.Profiles["clean"].Color != got || tagColor("clean") != got {
		t.Errorf("clean = %q after reload, want its first colour %q kept", pt.Profiles["clean"].Color, got)
	}
	if p, ok := pt.Profiles["polish"]; !ok || p.Color != "" {
		t.Errorf("polish = %+v, %v; want the unused default profile kept without a colour", p, ok)
	}
}

// TestLoadConfigCorrupt: a config.json that does not parse runs on the
// defaults and is not saved over at startup.
func TestLoadConfigCorrupt(t *testing.T) {
	config.SetDir(t.TempDir())
	bad := []byte(`{"language": "fr",`)
	if err := os.WriteFile(config.SettingsPath(), bad, 0644); err != nil {
		t.Fatal(err)
	}
	if s := loadConfig(); s.Language != "en" {
		t.Errorf("language = %q, want the default en", s.Language)
	}
	if got, err := os.ReadFile(config.SettingsPath()); err != nil || !bytes.Equal(got, bad) {
		t.Errorf("config.json = %q, %v; want the user's file untouched", got, err)
	}
}

// TestSetTagColor: a first pick writes a new map, so a reader holding the old
// one never sees it change; a set colour, "none" and an unknown name change
// nothing.
func TestSetTagColor(t *testing.T) {
	old := map[string]config.Profile{"friendly": {Prompt: "x", Color: "#123456"}, "clean": {Prompt: "y"}}
	var s config.Settings
	s.PostTranscribe.Profiles = old

	for _, name := range []string{"", "pirate"} {
		if c := setTagColor(&s, name); c != "" || s.PostTranscribe.Profiles["clean"].Color != "" {
			t.Errorf("setTagColor(%q) = %q; want none, nothing changed", name, c)
		}
	}
	if c := setTagColor(&s, "friendly"); c != "#123456" {
		t.Errorf("friendly = %q, want #123456 kept", c)
	}
	c := setTagColor(&s, "clean")
	if !slices.Contains(overlay.TagColors, c) || s.PostTranscribe.Profiles["clean"].Color != c {
		t.Errorf("clean = %q, profiles %v; want a saved palette colour", c, s.PostTranscribe.Profiles)
	}
	if old["clean"].Color != "" {
		t.Error("the colour was written into the map readers hold")
	}
}

// TestPasteAtEnd: a streaming session with a profile pastes its held-back text
// even after a session error or a silence auto-close, as the live pastes
// without a profile would have; batch and live-stream behaviour is unchanged.
func TestPasteAtEnd(t *testing.T) {
	errSess := errors.New("stream closed")
	batch := recordingConfig{}
	batchPost := recordingConfig{post: config.PostTranscribe{Active: "clean"}}
	live := recordingConfig{stream: true}
	held := recordingConfig{stream: true, post: config.PostTranscribe{Active: "clean"}}
	for _, c := range []struct {
		name       string
		cfg        recordingConfig
		hasText    bool
		err        error
		autoClosed bool
		want       bool
	}{
		{"batch", batch, true, nil, false, true},
		{"batch with profile", batchPost, true, nil, false, true},
		{"batch error", batch, true, errSess, false, false},
		{"batch with profile error", batchPost, true, errSess, false, false},
		{"batch auto-closed", batch, true, nil, true, false},
		{"batch no text", batch, false, nil, false, false},
		{"live stream", live, true, nil, false, false},
		{"live stream error", live, true, errSess, false, false},
		{"held stream", held, true, nil, false, true},
		{"held stream error", held, true, errSess, false, true},
		{"held stream auto-closed", held, true, nil, true, true},
		{"held stream no text", held, false, errSess, false, false},
	} {
		if got := pasteAtEnd(c.cfg, c.hasText, c.err, c.autoClosed); got != c.want {
			t.Errorf("%s: pasteAtEnd = %v, want %v", c.name, got, c.want)
		}
	}
}

// errSession is a finished session that returns committed text together with
// a session error, as streamSession.Close does when the stream fails midway.
type errSession struct{ updates chan string }

func (errSession) Feed([]byte)              {}
func (s errSession) Updates() <-chan string { return s.updates }
func (errSession) Close() (transcriber.SessionResult, error) {
	return transcriber.SessionResult{Text: "git rebase", HasText: true}, errors.New("stream closed")
}

// TestFinishTranscriptionHeldBackError: a held-back stream that fails midway
// keeps its raw text as the last text; without a profile it was pasted live
// and the error path leaves the last text alone, as before.
func TestFinishTranscriptionHeldBackError(t *testing.T) {
	for _, c := range []struct {
		name    string
		profile string
		want    string
	}{
		{"profile", "clean", "git rebase"},
		{"no profile", "", ""},
	} {
		clip.SetLastText("")
		done := make(chan struct{})
		close(done)
		sess := errSession{updates: make(chan string)}
		close(sess.updates)
		cfg := recordingConfig{stream: true, post: config.PostTranscribe{Active: c.profile}}
		finishTranscription(sess, nil, done, false, time.Second, cfg)
		clip.textMu.Lock()
		got := clip.lastText
		clip.textMu.Unlock()
		if got != c.want {
			t.Errorf("%s: last text = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestRecordingPostAuto: at keypress, Auto stays "auto" without reading the
// focused app; at release, resolvePostAtRelease picks the profile whose
// applications word matches the focused app, or None when there is no match. A
// profile picked by hand ignores the app.
func TestRecordingPostAuto(t *testing.T) {
	config.SetDir(t.TempDir())
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}
	defer func(f func() focus.App) { frontmost = f }(frontmost)
	config.Update(func(s *config.Settings) {
		s.PostTranscribe.Profiles = posttranscribe.Defaults()
		p := s.PostTranscribe.Profiles["polish"]
		p.Applications = []string{"claude"}
		s.PostTranscribe.Profiles["polish"] = p
		s.PostTranscribe.Active = posttranscribe.Auto
	})

	frontmost = func() focus.App {
		t.Fatal("frontmost called at keypress; Auto must defer until release")
		return focus.App{}
	}
	pt, auto := recordingPost()
	if pt.Active != posttranscribe.Auto || !auto {
		t.Fatalf("recordingPost() = %q, auto %v; want %q, true", pt.Active, auto, posttranscribe.Auto)
	}

	for _, tc := range []struct {
		app  focus.App
		want string
	}{
		{focus.App{Name: "Claude", BundleID: "com.anthropic.claudefordesktop"}, "polish"},
		{focus.App{Name: "Ghostty", BundleID: "com.mitchellh.ghostty"}, ""},
	} {
		frontmost = func() focus.App { return tc.app }
		if got := resolvePostAtRelease(pt); got.Active != tc.want {
			t.Errorf("Auto at release in %s = %q; want %q", tc.app.Name, got.Active, tc.want)
		}
	}

	config.Update(func(s *config.Settings) { s.PostTranscribe.Active = "clean" })
	got, auto := recordingPost()
	if got.Active != "clean" || auto {
		t.Errorf("clean picked by hand = %q, auto %v; want clean, false", got.Active, auto)
	}
	if got = resolvePostAtRelease(got); got.Active != "clean" {
		t.Errorf("resolvePostAtRelease(clean) in Ghostty = %q; want clean", got.Active)
	}
}

// TestSettingsEditWaitsForCycle: an edit from the settings window runs on
// the record loop once the cycle in progress (recording and inference) has
// ended, and holds the cycle while it runs, so a press is denied meanwhile.
func TestSettingsEditWaitsForCycle(t *testing.T) {
	audio.DisableBeep()
	isRecording.Store(false)
	fake := transcriber.NewFake("hello", nil)
	fake.SetDelay(300 * time.Millisecond)
	activeTranscriber = fake
	ctx, err := audio.NewFakeContext("test/data/short.wav", false)
	if err != nil {
		t.Fatal(err)
	}
	capture, err := ctx.NewCapture(nil, audio.CaptureConfig{SampleRate: encoder.SampleRate, Channels: encoder.Channels})
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	var cycles atomic.Int32
	afterRecordCycle = func() { cycles.Add(1) }
	defer func() { afterRecordCycle = nil }()

	sessions := make(chan recSession, 1)
	edits := make(chan func())
	loopDone := make(chan struct{})
	go func() {
		recordSessions(func() audio.CaptureDevice { return capture }, sessions, edits)
		close(loopDone)
	}()

	sessions <- recSession{Stop: resetStop(), SilenceClose: &atomic.Bool{}, Ended: make(chan struct{})}
	time.Sleep(100 * time.Millisecond)
	requestStop()
	ran := make(chan [2]bool, 1)
	go func() {
		edits <- func() { ran <- [2]bool{cycles.Load() == 1, isRecording.Load()} }
	}()
	select {
	case r := <-ran:
		if !r[0] {
			t.Error("the edit ran during the record cycle")
		}
		if !r[1] {
			t.Error("the edit ran without holding the cycle")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the edit never ran")
	}
	close(sessions)
	<-loopDone
	if isRecording.Load() {
		t.Error("isRecording still set after the edit")
	}
}

type shortcutSpy struct {
	*hotkey.FakeHotkey
	events []string
}

func (s *shortcutSpy) Unregister() { s.events = append(s.events, "pause") }
func (s *shortcutSpy) Register() error {
	s.events = append(s.events, "restore")
	return nil
}

func TestBusyShortcutReplyKeepsRunningModel(t *testing.T) {
	prev, pins := activeTranscriber, flagPins
	activeTranscriber, flagPins = runningTinyASR{}, map[string]string{"provider": "tinyasr"}
	defer func() { activeTranscriber, flagPins = prev, pins }()
	defer isRecording.Store(isRecording.Swap(true))
	var replies bytes.Buffer
	request := strings.NewReader(`{"id":1,"shortcut_capture":true}`)
	if err := serveSettings(request, &replies, windowSettings(config.Get()), nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&replies)
	var first, reply settings.Reply
	if dec.Decode(&first) != nil || dec.Decode(&reply) != nil || reply.Err == "" || reply.Settings.Provider != "tinyasr" || reply.Settings.Model != "tinyasr" {
		t.Fatal("busy shortcut reply lost the error or the running model")
	}
}

func TestSettingsReleasesShortcutOnlyDuringCapture(t *testing.T) {
	spy := &shortcutSpy{FakeHotkey: hotkey.NewFake()}
	original := settingsHotkey
	settingsHotkey = spy
	defer func() { settingsHotkey = original }()
	edits := make(chan func())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for f := range edits {
			f()
		}
	}()
	// First the window cancels normally. Then it exits while recording.
	requests := strings.NewReader(`{"id":1,"shortcut_capture":true}
{"id":2,"shortcut_capture":false}
{"id":3,"shortcut_capture":true}`)
	prev, pins := activeTranscriber, flagPins
	activeTranscriber, flagPins = runningTinyASR{}, map[string]string{"provider": "tinyasr"}
	defer func() { activeTranscriber, flagPins = prev, pins }()
	var replies bytes.Buffer
	err := serveSettings(requests, &replies, windowSettings(config.Get()), edits, nil, nil)
	close(edits)
	<-done
	if err != nil || !slices.Equal(spy.events, []string{"pause", "restore", "pause", "restore"}) {
		t.Fatalf("shortcut lifecycle %v, err %v", spy.events, err)
	}
	dec := json.NewDecoder(&replies)
	for i := 0; i < 4; i++ {
		var reply settings.Reply
		if err := dec.Decode(&reply); err != nil || reply.Settings.Provider != "tinyasr" || reply.Settings.Model != "tinyasr" {
			t.Fatalf("shortcut reply %d lost running model: %v", i, err)
		}
	}
}

// TestSettingsEditsKeepWriteBacks: zee is config.json's only writer. A
// change from the window and what zee corrects in it (a hotkey it could not
// register) are saved together, in one write, and the window's next change
// keeps both: the window has no copy of its own to save over them.
func TestSettingsEditsKeepWriteBacks(t *testing.T) {
	config.SetDir(t.TempDir())
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}
	kept := hotkey.Combo{Mods: []string{"ctrl"}, Key: 2, Label: "kept"}
	run := func(s *config.Settings) { s.Hotkey = kept } // the new hotkey is rejected
	edits := make(chan func())
	defer close(edits)
	go func() {
		for f := range edits {
			f()
		}
	}()
	reqR, reqW := io.Pipe()
	repR, repW := io.Pipe()
	defer reqW.Close()
	go serveSettings(reqR, repW, config.Get(), edits, func(c settings.Change) (config.Settings, error) { return applyEdit(c, run) }, nil)
	dec := json.NewDecoder(repR)
	read := func() settings.Reply {
		var r settings.Reply
		if err := dec.Decode(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := read(); r.ID != 0 || r.Settings.Language != config.Get().Language {
		t.Fatalf("first reply %+v, want the settings at open", r)
	}
	send := func(id int, change string) settings.Reply {
		fmt.Fprintf(reqW, "{\"id\":%d,\"change\":%s}\n", id, change)
		return read()
	}

	r := send(1, `{"hotkey":{"mods":["alt"],"key":4,"label":"new"},"auto_paste":false}`)
	if r.ID != 1 || r.Err != "" || r.Settings.Hotkey.Label != "kept" || r.Settings.AutoPaste {
		t.Errorf("reply %+v, want auto_paste off and zee's hotkey", r)
	}
	fmt.Fprintln(reqW, "a line that is not a request")
	if r := send(2, `{"language":"tr"}`); r.ID != 2 || r.Err != "" {
		t.Errorf("reply %+v", r)
	}
	if err := config.Load(); err != nil { // what is on disk
		t.Fatal(err)
	}
	if s := config.Get(); s.Hotkey.Label != "kept" || s.AutoPaste || s.Language != "tr" {
		t.Errorf("config.json: hotkey %q, auto_paste %v, language %q; want kept, false, tr", s.Hotkey.Label, s.AutoPaste, s.Language)
	}
	if r := send(3, `{"profile":{"name":"gone","prompt":"x"}}`); r.ID != 3 || !strings.Contains(r.Err, "No profile") {
		t.Errorf("refused change: %+v", r)
	}
}

// TestSettingsTestOffLoop: the window's Test runs in zee, but neither on the
// record loop nor in the request loop: while a slow test runs, a change is
// still applied and answered, and the test's answer comes after it.
func TestSettingsTestOffLoop(t *testing.T) {
	config.SetDir(t.TempDir())
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}
	edits := make(chan func())
	defer close(edits)
	go func() {
		for f := range edits {
			f()
		}
	}()
	release := make(chan struct{})
	got := make(chan settings.Test, 1)
	test := func(tt settings.Test) settings.TestResult {
		got <- tt
		<-release // a command that takes a while
		return settings.TestResult{Profile: tt.Active, Output: "rewritten"}
	}
	reqR, reqW := io.Pipe()
	repR, repW := io.Pipe()
	defer reqW.Close()
	go serveSettings(reqR, repW, config.Get(), edits, func(c settings.Change) (config.Settings, error) { return applyEdit(c, func(*config.Settings) {}) }, test)
	dec := json.NewDecoder(repR)
	read := func() settings.Reply {
		var r settings.Reply
		if err := dec.Decode(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	read() // the settings at open

	fmt.Fprintln(reqW, `{"id":1,"test":{"active":"clean","provider":"command","model":"x","line":"printf hi"}}`)
	if tt := <-got; tt.Active != "clean" || tt.Provider != "command" || tt.Model != "x" || tt.Line == nil || *tt.Line != "printf hi" {
		t.Errorf("test request %+v", tt)
	}
	fmt.Fprintln(reqW, `{"id":2,"change":{"language":"tr"}}`)
	if r := read(); r.ID != 2 || r.Err != "" || r.Settings.Language != "tr" || r.Test != nil {
		t.Fatalf("reply %+v, want the change answered while the test runs", r)
	}
	close(release)
	if r := read(); r.ID != 1 || r.Test == nil || r.Test.Output != "rewritten" || r.Test.Profile != "clean" {
		t.Errorf("test reply %+v", r)
	}
}

// TestPinnedFlagsNotSaved: a setting zee's command line pinned (-lang tr,
// -provider openai) runs as the flag set it, and reaches neither
// config.json nor the window's reply, while the change itself is saved.
func TestPinnedFlagsNotSaved(t *testing.T) {
	config.SetDir(t.TempDir())
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}
	before := config.Get()
	pins := map[string]string{"language": "tr", "provider": "openai", "save_recordings": "true"}
	if before.Language == "tr" || before.Provider == "openai" || before.SaveRecordings {
		t.Fatalf("defaults %q/%q/%v already hold the pinned values", before.Language, before.Provider, before.SaveRecordings)
	}
	var ran config.Settings
	// As applyCfg: the pins apply to the running copy only.
	run := func(saved *config.Settings) {
		s := *saved
		keepFlags(&s, pins)
		ran = s
	}
	var c settings.Change
	if err := json.Unmarshal([]byte(`{"auto_paste":false}`), &c); err != nil {
		t.Fatal(err)
	}
	reply, err := applyEdit(c, run)
	if err != nil {
		t.Fatal(err)
	}
	if ran.Language != "tr" || ran.Provider != "openai" || !ran.SaveRecordings || ran.AutoPaste {
		t.Errorf("running: %q/%q/%v/%v, want tr/openai/true/false", ran.Language, ran.Provider, ran.SaveRecordings, ran.AutoPaste)
	}
	if reply.Language != before.Language || reply.Provider != before.Provider || reply.SaveRecordings || reply.AutoPaste {
		t.Errorf("reply: %q/%q/%v/%v, want %q/%q/false/false", reply.Language, reply.Provider, reply.SaveRecordings, reply.AutoPaste, before.Language, before.Provider)
	}
	raw, err := os.ReadFile(config.SettingsPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}
	if s := config.Get(); s.Language != before.Language || s.Provider != before.Provider || s.SaveRecordings || s.AutoPaste {
		t.Errorf("config.json: %q/%q/%v/%v, want %q/%q/false/false", s.Language, s.Provider, s.SaveRecordings, s.AutoPaste, before.Language, before.Provider)
	}
	if bytes.Contains(raw, []byte(`"openai"`)) || bytes.Contains(raw, []byte(`"tr"`)) {
		t.Errorf("config.json holds a pinned value:\n%s", raw)
	}
}

// TestServeSettingsLineTooLong: a request line over settingsLineMax stops
// the reading, and serveSettings says why (openSettings then closes the
// window's stdin).
func TestServeSettingsLineTooLong(t *testing.T) {
	config.SetDir(t.TempDir())
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}
	line := `{"id":1,"change":{"profile":{"name":"x","prompt":"` + strings.Repeat("a", settingsLineMax) + `"}}}` + "\n"
	err := serveSettings(strings.NewReader(line), io.Discard, config.Get(), nil, nil, nil)
	if !errors.Is(err, bufio.ErrTooLong) {
		t.Errorf("err = %v, want bufio.ErrTooLong", err)
	}
}

func TestFirstRunCloseWithoutSaving(t *testing.T) {
	config.SetDir(t.TempDir())
	t.Setenv("ZEE_MODELS_DIR", t.TempDir())
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	ready, err := serveSetup(strings.NewReader("diagnostic\n"+`{"id":7,"setup":{"Op":"finish","Provider":"whisper","Model":"missing"}}`+"\n"), &out, config.Get(), &setup.Window{})
	if err != nil || ready {
		t.Fatalf("closed setup: ready=%v err=%v", ready, err)
	}
	dec := json.NewDecoder(&out)
	var initial, reply settings.Reply
	if dec.Decode(&initial) != nil || dec.Decode(&reply) != nil || !initial.Settings.AutoPaste || reply.ID != 7 || reply.Err == "" {
		t.Fatalf("unexpected setup replies: %+v %+v", initial, reply)
	}
	if _, err := os.Stat(config.SettingsPath()); !os.IsNotExist(err) {
		t.Fatal("closing setup saved defaults")
	}
}

func TestOnlyDisposableSetupCanDismissPreview(t *testing.T) {
	old := setupTest
	defer func() { setupTest = old }()
	for _, build := range []string{"", "yes"} {
		setupTest = build
		var out bytes.Buffer
		ready, err := serveSetup(strings.NewReader(`{"id":8,"setup":{"Op":"dismiss"}}`+"\n"), &out, config.Settings{}, &setup.Window{})
		if err != nil || ready {
			t.Fatalf("preview started the tray or failed: %v", err)
		}
		dec := json.NewDecoder(&out)
		var initial, reply settings.Reply
		if dec.Decode(&initial) != nil || dec.Decode(&reply) != nil || reply.ID != 8 || (reply.Err == "") != (build == "yes") {
			t.Fatalf("unexpected dismissal response for build %q: %+v", build, reply)
		}
	}
}

func TestFirstRunExistingInstall(t *testing.T) {
	config.SetDir(t.TempDir())
	t.Setenv("ZEE_MODELS_DIR", t.TempDir())
	transcriber.SetKeySource(func(string) string { return "test" })
	defer transcriber.SetKeySource(func(string) string { return "" })
	if err := config.Save(config.Settings{Provider: "groq", Language: "tr"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := firstRun(false, &setup.Window{}); err != nil || !ok || config.Get().Language != "tr" {
		t.Fatalf("should bypass setup: ok=%v err=%v", ok, err)
	}
}

func TestResumeSetupAfterGrant(t *testing.T) {
	pending := t.TempDir() + "/setup-test-pending"
	for _, step := range []struct{ needsAccess, resume bool }{
		{false, false}, // ordinary launch
		{true, true},   // missing permission
		{false, true},  // macOS restarted the app after granting access
	} {
		if got, err := resumeSetup(pending, step.needsAccess); err != nil || got != step.resume {
			t.Fatalf("needsAccess=%v: resume=%v, err=%v", step.needsAccess, got, err)
		}
	}
}

func TestUpdatePermissions(t *testing.T) {
	never := func() bool { t.Fatal("queried Accessibility with Auto-paste off"); return false }
	for _, mic := range []permissions.MicStatus{permissions.MicGranted, permissions.MicDenied, permissions.MicNotDetermined} {
		if needsPermissions(false, mic, never) != (mic != permissions.MicGranted) {
			t.Errorf("wrong mic decision for %v", mic)
		}
		for _, ax := range []bool{true, false} {
			if needsPermissions(true, mic, func() bool { return ax }) != (mic != permissions.MicGranted || !ax) {
				t.Errorf("mic %v ax %v", mic, ax)
			}
		}
	}
}

func TestUpdateProgressAndInstallGate(t *testing.T) {
	u := updater{state: settings.UpdateState{Phase: "downloading", Preview: true}}
	u.progress(300, 800)
	if label := updateLabel(u.state); label != "Downloading Update · 37%" {
		t.Fatal(label)
	}
	u.action("install")
	u.action("download")
	if u.state.Phase != "downloading" {
		t.Fatal("accepted an action during download")
	}
	u.progress(0, 0)
	u.action("install")
	if u.state.Phase != "verifying" {
		t.Fatal("accepted install before verification")
	}
}

func TestUpdateNotificationWaitsForIdleAndIgnoresStaleResults(t *testing.T) {
	var out bytes.Buffer
	u := updater{window: json.NewEncoder(&out)}
	u.state.Phase = "offer"
	go u.notifyWhenIdle("offer")
	take := func() func() {
		t.Helper()
		select {
		case notify := <-settingsEdits:
			return notify
		case <-time.After(time.Second):
			t.Fatal("notification was not queued for the next idle cycle")
			return nil
		}
	}
	notify := take()
	if out.Len() != 0 {
		t.Fatal("update stole focus before dictation finished")
	}
	u.state.Phase = "downloading"
	notify()
	if out.Len() != 0 {
		t.Fatal("showed an obsolete offer after download started")
	}
	u.state.Phase = "offer"
	go u.notifyWhenIdle("offer")
	take()()
	var reply settings.Reply
	if err := json.NewDecoder(&out).Decode(&reply); err != nil || !reply.Show {
		t.Fatalf("expected requested offer: %v", err)
	}
}

func TestDraftSurvivesRepairWithoutChangingSettings(t *testing.T) {
	config.SetDir(t.TempDir())
	defer config.SetDir("")
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}
	s := config.Get()
	s.Language = "tr"
	s.Device = "Original"
	if err := config.Save(s); err != nil {
		t.Fatal(err)
	}
	a := setup.Action{Op: "arm", Device: "USB", Hotkey: hotkey.Combo{Mods: []string{"ctrl"}, Key: 12, Label: "⌃Q"}}
	if err := saveDraft(a); err != nil {
		t.Fatal(err)
	}
	if ok, err := resumeSetup(setup.PendingPath(), true); !ok || err != nil {
		t.Fatal(ok, err)
	}
	var out bytes.Buffer
	done, err := serveSetup(strings.NewReader(`{"id":2,"setup":{"Op":"load"}}`+"\n"), &out, config.Get(), &setup.Window{Existing: true})
	if done || err != nil {
		t.Fatal(done, err)
	}
	var r settings.Reply
	dec := json.NewDecoder(&out)
	if dec.Decode(&r) != nil || dec.Decode(&r) != nil || r.Setup == nil {
		t.Fatal("missing setup draft")
	}
	d := r.Setup.Draft
	if d == nil || d.Device != a.Device || !d.Hotkey.Equal(a.Hotkey) || d.AutoPaste || r.Setup.Verified || r.Setup.Text != "" {
		t.Fatalf("unexpected draft %+v", r.Setup)
	}
	if err := config.Load(); err != nil || config.Get().Device != "Original" || config.Get().Language != "tr" {
		t.Fatal("draft changed real settings")
	}
}

func TestCancelUpdateKeepsWindowHidden(t *testing.T) {
	var out bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	u := updater{window: json.NewEncoder(&out), cancel: cancel, state: settings.UpdateState{Phase: "downloading", Preview: true}}
	u.action("cancel")
	if ctx.Err() == nil {
		t.Fatal("cancel did not reach the download")
	}
	u.download(ctx, cancel, "v1.0.0", true, false, false)
	if u.state.Phase != "paused" || out.Len() != 0 {
		t.Fatalf("phase=%s window=%q", u.state.Phase, out.String())
	}
}

func TestResumeChecksReleaseBeforeDownloading(t *testing.T) {
	u := updater{state: settings.UpdateState{Phase: "checking", Version: "v0.6.1", Preview: true}}
	u.checked(nil, errors.New("offline"), true)
	if u.state.Phase != "failed" || u.state.Version != "v0.6.1" {
		t.Fatal("lost paused version while offline")
	}
	u.checked(&update.Release{Version: "v0.6.2"}, nil, true)
	if u.state.Phase != "offer" || u.state.Version != "v0.6.2" || u.cancel != nil {
		t.Fatal("must ask before downloading a different version")
	}
}

type setupReplyWriter struct {
	accept int
	err    error
}

func (w *setupReplyWriter) Write(p []byte) (int, error) {
	if w.accept == 0 {
		return 0, w.err
	}
	w.accept--
	return len(p), nil
}

func TestSetupHelperClosesDuringReply(t *testing.T) {
	for _, err := range []error{fmt.Errorf("write: %w", syscall.EPIPE), io.ErrClosedPipe, io.ErrShortWrite} {
		for _, n := range []int{0, 1} {
			w := &setupReplyWriter{n, err}
			done, got := serveSetup(strings.NewReader(`{"id":1,"setup":{"Op":"status"}}`), w, config.Settings{}, &setup.Window{})
			if done || (err == io.ErrShortWrite && got != err) || (err != io.ErrShortWrite && got != nil) {
				t.Fatalf("after %d replies, %v: done=%t err=%v", n, err, done, got)
			}
		}
	}
}

func TestResumeRetiresOnlySupersededPartialDownloads(t *testing.T) {
	defer config.SetDir("")
	for _, tc := range []struct {
		name           string
		next           *update.Release
		err            error
		complete, keep bool
	}{
		{"withdrawn", nil, nil, false, false},
		{"superseded", &update.Release{Version: "v0.6.2"}, nil, false, false},
		{"offline", nil, errors.New("offline"), false, true},
		{"verified", nil, nil, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			config.SetDir(dir)
			dir = filepath.Join(dir, "updates")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			data := fmt.Sprintf(`{"Version":"v0.6.1","Complete":%t,"Ready":%t}`, tc.complete, tc.complete)
			if err := os.WriteFile(filepath.Join(dir, "pending.json"), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "update.dmg"), []byte("data"), 0600); err != nil {
				t.Fatal(err)
			}
			u := updater{state: settings.UpdateState{Phase: "checking", Version: "v0.6.1"}}
			u.checked(tc.next, tc.err, true)
			var restarted updater
			restarted.restore("v0.6.0")
			if (restarted.state.Version != "") != tc.keep {
				t.Fatalf("restored %+v", restarted.state)
			}
			for _, name := range []string{"pending.json", "update.dmg"} {
				_, err := os.Stat(filepath.Join(dir, name))
				if tc.keep && err != nil || !tc.keep && !os.IsNotExist(err) {
					t.Fatalf("%s: %v", name, err)
				}
			}
		})
	}
}

func TestCheckNewerKeepsReadyUpdateUntilConsent(t *testing.T) {
	u := updater{state: settings.UpdateState{Phase: "checking", Version: "v0.6.1"}}
	saved := new(update.Prepared)
	u.prepared = saved
	for _, err := range []error{errors.New("offline"), nil} {
		u.checkedNewer(nil, err)
		if u.state.Phase != "ready" || u.state.Note == "" || u.state.Version != "v0.6.1" || u.prepared != saved {
			t.Fatalf("lost verified download: %+v", u.state)
		}
	}
	u.checkedNewer(&update.Release{Version: "v0.6.2"}, nil)
	if u.state.Newer != "v0.6.2" || u.state.Version != "v0.6.1" || u.prepared != saved || u.cancel != nil {
		t.Fatalf("changed download before consent: %+v", u.state)
	}
	u.action("keep")
	u.action("replace") // late click
	if u.state.Newer != "" || u.prepared != saved || u.state.Phase != "ready" {
		t.Fatal("Keep lost the download")
	}
}

func TestUpdateCheckResultSurvivesHide(t *testing.T) {
	for _, rel := range []*update.Release{nil, {Version: "v0.6.2"}} {
		var out bytes.Buffer
		u := updater{state: settings.UpdateState{Phase: "checking", Version: "v0.6.1"}, window: json.NewEncoder(&out)}
		u.checkedNewer(rel, nil)
		before := u.state
		u.open()
		if u.state != before || out.Len() == 0 {
			t.Fatalf("reopening a hidden check lost %+v: %+v", before, u.state)
		}
	}
}

func TestDownloadDoesNotTrustStaleOfflineRetry(t *testing.T) {
	config.SetDir(t.TempDir())
	defer config.SetDir("")
	for _, tc := range []struct{ action, phase, newer, want string }{
		{"download", "offer", "", "downloading"},
		{"replace", "ready", "v0.6.2", "downloading"},
		{"retry-staging", "ready", "", "verifying"},
		{"install", "ready", "", "verifying"},
	} {
		synctest.Test(t, func(t *testing.T) {
			u := updater{state: settings.UpdateState{
				Phase: tc.phase, Version: "v0.6.1", Newer: tc.newer,
				Replacement: "v0.6.2", CanRetry: true,
			}}
			if tc.action == "download" {
				u.state.Version = u.state.Replacement
			}
			u.mu.Lock()
			defer u.mu.Unlock()
			u.action(tc.action)
			if u.cancel == nil {
				t.Fatalf("%s did not start", tc.action)
			}
			u.cancel()
			if u.state.Phase != tc.want {
				t.Fatalf("%s started in %s, want %s", tc.action, u.state.Phase, tc.want)
			}
		})
	}
}

func TestReplacementFailureOffersSavedVersionWithoutRestart(t *testing.T) {
	root := t.TempDir()
	config.SetDir(root)
	defer config.SetDir("")
	oldVersion := version
	defer func() { version = oldVersion }()
	version = "v0.6.0"
	dir := filepath.Join(root, "updates")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pending.json"), []byte(`{"Version":"v0.6.1","Complete":true,"Ready":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "update.dmg"), []byte("saved"), 0600); err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(dir, "replacement")
	if err := os.MkdirAll(replacement, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(replacement, "pending.json"), []byte(`{"Version":"v0.6.2","Complete":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(replacement, "update.dmg"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	var restarted updater
	restarted.restore(version)
	if restarted.state.Replacement != "v0.6.2" || !restarted.state.CanRetry || restarted.state.Version != "v0.6.1" {
		t.Fatalf("missing offline retry after restart: %+v", restarted.state)
	}
	for _, phase := range []string{"failed", "paused", "downloading"} {
		u := updater{state: settings.UpdateState{Current: "0.6.0", Phase: phase, Version: "v0.6.2"}}
		switch phase {
		case "failed":
			u.action("retry")
		case "paused":
			u.action("download")
		case "downloading":
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			u.download(ctx, cancel, "v0.6.2", true, false, false)
		}
		if u.state.Phase != "ready" || u.state.Version != "v0.6.1" || u.state.Replacement != "v0.6.2" || !u.state.CanRetry || u.cancel != nil {
			t.Fatalf("after %s, offline installer unavailable: %+v", phase, u.state)
		}
	}
	for _, attempted := range []string{"v0.6.2", "v0.6.1"} {
		restarted.state.Version = attempted
		restarted.downloadFailed(fmt.Errorf("stage update: %w", syscall.ENOSPC))
		s := restarted.state
		if s.Phase != "ready" || s.Version != "v0.6.1" || s.Replacement != "v0.6.2" || !strings.Contains(s.Note, "disk space") {
			t.Fatalf("disk error for %s hid recovery: %+v", attempted, s)
		}
	}
	restarted.action("discard-replacement")
	if restarted.state.Replacement != "" || restarted.state.CanRetry || update.Downloaded("v0.6.2") || !update.Downloaded("v0.6.1") {
		t.Fatalf("wrong installer discarded: %+v", restarted.state)
	}
}

type runningTinyASR struct{ transcriber.Transcriber }

func (runningTinyASR) Name() string     { return "tinyasr" }
func (runningTinyASR) GetModel() string { return "tinyasr" }

func TestTinyASRSettingsWithProviderOverride(t *testing.T) {
	config.SetDir(t.TempDir())
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}
	prev, prevPins := activeTranscriber, flagPins
	activeTranscriber = runningTinyASR{}
	flagPins = map[string]string{}
	defer func() { activeTranscriber, flagPins = prev, prevPins }()
	pending := config.Settings{Provider: "groq", Model: "whisper-large-v3-turbo"}
	if got := windowSettings(pending); got.Provider != pending.Provider || got.Model != pending.Model {
		t.Fatal("missing-key prompt would be hidden")
	}
	if got := windowSettings(config.Settings{}); got.Provider != "tinyasr" || got.Model != "tinyasr" {
		t.Fatal("automatic choice missing from window")
	}
	flagPins["provider"] = "tinyasr"
	saved := config.Settings{Provider: "whisper", Model: "whisper-turbo-q5", Language: "fr"}
	if err := config.Save(saved); err != nil {
		t.Fatal(err)
	}
	view := windowSettings(config.Get())
	if view.Provider != "tinyasr" || view.Model != "tinyasr" || view.LanguageFor(view.Provider) != "" {
		t.Fatal("window must start on TinyASR Auto")
	}
	lang := "tr"
	if _, err := applyEdit(settings.Change{Language: &lang}, func(saved *config.Settings) {
		running := *saved
		keepFlags(&running, flagPins)
		if running.Model != "" || running.LanguageFor(running.Provider) != "tr" {
			t.Fatal("provider override inherited the previous model or language")
		}
		keepFlags(&running, map[string]string{"language": "", "provider": "tinyasr", "model": "tinyasr"})
		if running.LanguageFor(running.Provider) != "" || running.Model != "tinyasr" {
			t.Fatal("explicit Auto or model pin ignored")
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}
	if got := config.Get(); got.Provider != saved.Provider || got.Model != saved.Model || got.Language != "fr" || got.TinyASRLanguage != "tr" {
		t.Fatal("language edit changed another provider or saved an override")
	}
}

func TestRetiredModelSelection(t *testing.T) {
	tests := []struct{ provider, model, want string }{
		{"parakeet", "parakeet-v2-en-large", "parakeet-110m-en"},
		{"whisper", "parakeet-v2-en-large", "parakeet-v2-en-large"},
		{"tinyasr", "tinyasr-tr", "tinyasr"},
	}
	for _, tc := range tests {
		if tc.provider == "tinyasr" {
			if _, ok := localmodel.ByID("tinyasr"); !ok {
				continue // unbundled build
			}
		}
		s := config.Settings{Provider: tc.provider, Model: tc.model}
		keepFlags(&s, nil)
		if s.Model != tc.want {
			t.Errorf("%s/%s resolved to %q, want %q", tc.provider, tc.model, s.Model, tc.want)
		}
	}
}

func TestSwitchToMissingLocalModel(t *testing.T) {
	p := transcriber.ProviderInfo{Local: true, Status: func(string) transcriber.ModelStatus { return transcriber.ModelStatus{Downloadable: true} }}
	if !canSwitchTo(p, "tinyasr") {
		t.Fatal("would keep the previous provider for missing TinyASR")
	}
	p.Local = false
	if canSwitchTo(p, "tinyasr") {
		t.Fatal("allowed unavailable cloud provider")
	}
}
