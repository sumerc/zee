// Command zee-settings is a spike: zee's settings in a Wails v3 window with
// tabs, run as its own process next to the tray. It reads and writes
// config.json through the config package, and prints "changed" on stdout
// after each save, so a parent tray process can apply it as Reload Config.
package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"zee/audio"
	"zee/config"
	"zee/hotkey"
	"zee/localmodel"
	"zee/log"
	"zee/login"
	"zee/overlay"
	"zee/posttranscribe"
	"zee/transcriber"
)

//go:embed index.html icon.png
var assets embed.FS

// version is set at build time, as zee's own (-X main.version=...).
var version = "dev"

// Size is set when the model is not on this computer and can be
// downloaded: its download size.
type model struct {
	ID        string                 `json:"id"`
	Label     string                 `json:"label"`
	Detail    string                 `json:"detail"`
	Size      string                 `json:"size"`
	Partial   int64                  `json:"partial"` // bytes a stopped download left; it resumes
	Languages []transcriber.Language `json:"languages"`
}

type provider struct {
	Name   string  `json:"name"`
	Label  string  `json:"label"`
	Group  string  `json:"group"`
	Models []model `json:"models"`
}

// postChoice is one post-processing model: posttranscribe's Choice plus a
// short note, as the transcription models have.
type postChoice struct {
	posttranscribe.Choice
	Note    string
	Size    string // as model.Size
	Partial int64  // as model.Partial
}

// key is one cloud provider's API key as the page sees it: whether it is
// set and its first and last four characters. The key itself reaches the
// page only from GET /api/key, when the eye button asks for it.
type key struct {
	Provider string `json:"provider"`
	Label    string `json:"label"`
	Note     string `json:"note"`
	Set      bool   `json:"set"`
	Hint     string `json:"hint"`
}

// keyEdit sets a provider's key; an empty Value removes it.
type keyEdit struct {
	Provider string `json:"provider"`
	Value    string `json:"value"`
}

// command is one post-processing command as the page edits it: its argv as
// one shell-style line.
type command struct {
	Name string `json:"name"`
	Line string `json:"line"`
}

// commandEdit adds, changes, renames (Rename, the new name) or deletes a
// command. New also makes it the post-processing model.
type commandEdit struct {
	Name   string `json:"name"`
	Rename string `json:"rename"`
	Line   string `json:"line"`
	New    bool   `json:"new"`
	Delete bool   `json:"delete"`
}

type profile struct {
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	Prompt       string   `json:"prompt"`
	Color        string   `json:"color"`
	Applications []string `json:"applications"`
}

// profileEdit changes one profile: the fields that are set. New creates it,
// with the prompt and description of CopyFrom unless they are set, and no
// apps: Auto takes the first profile by name whose apps match, so a copied
// list would let a copy that sorts first take over its source's apps.
type profileEdit struct {
	Name         string    `json:"name"`
	New          bool      `json:"new"`
	CopyFrom     string    `json:"copy_from"`
	Description  *string   `json:"description"`
	Prompt       *string   `json:"prompt"`
	Color        *string   `json:"color"`
	Applications *[]string `json:"applications"`
}

type state struct {
	Version        string         `json:"version"`
	ConfigPath     string         `json:"config_path"`
	Hotkey         hotkey.Combo   `json:"hotkey"`
	Hotkeys        []hotkey.Combo `json:"hotkeys"`
	Device         string         `json:"device"`
	Devices        []string       `json:"devices"`
	Bluetooth      []string       `json:"bluetooth"` // the Devices that are Bluetooth
	LoginAvailable bool           `json:"login_available"`
	AutoPaste      bool           `json:"auto_paste"`
	AutoStart      bool           `json:"auto_start"`
	SaveRecordings bool           `json:"save_recordings"`
	LogDir         string         `json:"log_dir"`
	Provider       string         `json:"provider"`
	Model          string         `json:"model"`
	Language       string         `json:"language"`
	Providers      []provider     `json:"providers"`
	PostActive     string         `json:"post_active"`
	PostProvider   string         `json:"post_provider"`
	PostModel      string         `json:"post_model"`
	PostChoices    []postChoice   `json:"post_choices"`
	Profiles       []profile      `json:"profiles"`
	Colors         []string       `json:"colors"`
	Keys           []key          `json:"keys"`
	KeysError      string         `json:"keys_error"`
	Commands       []command      `json:"commands"`
	Downloads      map[string]dl  `json:"downloads"`
	// Pinned are the settings zee's command line set for this run, by JSON
	// name, with the flag that set them ("-lang"). The page locks them.
	Pinned map[string]string `json:"pinned"`
}

// change is one edit from the window: the fields it sets, by JSON name.
type change struct {
	Hotkey         *hotkey.Combo `json:"hotkey"`
	Device         *string       `json:"device"`
	AutoPaste      *bool         `json:"auto_paste"`
	AutoStart      *bool         `json:"auto_start"`
	SaveRecordings *bool         `json:"save_recordings"`
	Provider       *string       `json:"provider"`
	Model          *string       `json:"model"`
	Language       *string       `json:"language"`
	PostActive     *string       `json:"post_active"`
	PostProvider   *string       `json:"post_provider"`
	PostModel      *string       `json:"post_model"`
	Profile        *profileEdit  `json:"profile"`
	Delete         *string       `json:"delete"`
	Key            *keyEdit      `json:"key"`
	Command        *commandEdit  `json:"command"`
}

// localText names the on-device models by model first, then what they are
// for; the tray's labels lead with the use.
var localText = map[string][2]string{
	localmodel.ID110mEN:    {"Parakeet 110M", "English · fastest"},
	localmodel.IDV3Multi:   {"Parakeet v3", "Multilingual · 25 languages"},
	localmodel.IDWhisperQ5: {"Whisper", "Multilingual · 99 languages"},
}

// modelText is a model's name and a short note on it for the Model list.
func modelText(m transcriber.ModelInfo) (name, detail string) {
	if t, ok := localText[m.ID]; ok {
		return t[0], t[1]
	}
	name = strings.TrimSuffix(m.Label, " (stream)")
	var notes []string
	if n := len(slices.DeleteFunc(slices.Clone(m.Languages), func(l transcriber.Language) bool { return l.Code == "" })); n == 1 {
		notes = append(notes, "English")
	} else if n > 1 {
		notes = append(notes, fmt.Sprintf("%d languages", n))
	}
	if m.Stream {
		notes = append(notes, "streaming")
	}
	return name, strings.Join(notes, " · ")
}

// postNote says where a post-processing model runs: for a command, its
// command line.
func postNote(c posttranscribe.Choice, pt config.PostTranscribe) string {
	switch c.Provider {
	case posttranscribe.ProviderLocal:
		if m, ok := localmodel.ByID(c.Model); ok {
			return "On this computer · " + m.HumanSize()
		}
		return "On this computer"
	case posttranscribe.ProviderCommand:
		if cmd, ok := pt.Commands[c.Model]; ok {
			return commandLine(cmd.Argv)
		}
		return "Your command"
	}
	return ""
}

// commandLine is the start of argv as a shell line, without a leading env
// and its -u/VAR=value options: they say nothing about what runs. The
// prompt argument shows as <prompt>.
func commandLine(argv []string) string {
	if len(argv) > 0 && filepath.Base(argv[0]) == "env" {
		argv = argv[1:]
		for len(argv) > 0 {
			a := argv[0]
			if a == "-u" || a == "--unset" || a == "-S" {
				argv = argv[min(2, len(argv)):]
			} else if strings.HasPrefix(a, "-") || strings.Contains(a, "=") {
				argv = argv[1:]
			} else {
				break
			}
		}
	}
	if len(argv) == 0 {
		return ""
	}
	words := []string{filepath.Base(argv[0])}
	for _, a := range argv[1:] {
		if strings.Contains(a, "{{prompt}}") {
			a = "<prompt>"
		}
		words = append(words, a)
	}
	line := strings.Join(words, " ")
	if r := []rune(line); len(r) > 64 {
		line = string(r[:63]) + "…"
	}
	return line
}

func current() state {
	s := config.Get()
	pt, _ := posttranscribe.Normalize(s.PostTranscribe)
	st := state{
		Version:        version,
		ConfigPath:     config.SettingsPath(),
		Hotkey:         s.Hotkey.OrDefault(),
		Hotkeys:        hotkey.Presets(),
		Device:         s.Device,
		Devices:        mics(),
		LoginAvailable: login.Supported(),
		AutoPaste:      s.AutoPaste,
		AutoStart:      s.AutoStart,
		SaveRecordings: s.SaveRecordings,
		LogDir:         logDir(),
		Provider:       s.Provider,
		Model:          s.Model,
		Language:       s.Language,
		PostActive:     pt.Active,
		PostProvider:   posttranscribe.Provider(pt),
		PostModel:      posttranscribe.Model(pt),
		Colors:         overlay.TagColors,
	}
	if err := config.CredentialsError(); err != nil {
		st.KeysError = err.Error()
	}
	for _, d := range st.Devices {
		if audio.IsBluetooth(d) {
			st.Bluetooth = append(st.Bluetooth, d)
		}
	}
	for _, p := range transcriber.Providers() {
		if !p.Local {
			v := config.APIKey(p.Name)
			k := key{Provider: p.Name, Label: p.Label, Note: "Transcription", Set: v != "", Hint: keyHint(v)}
			if p.Name == posttranscribe.ProviderGroq || p.Name == posttranscribe.ProviderOpenAI {
				k.Note = "Transcription · Post-processing"
			}
			st.Keys = append(st.Keys, k)
		}
		pv := provider{Name: p.Name, Label: p.Label, Group: p.Label}
		if p.Local {
			pv.Group = "Local"
		}
		for _, m := range p.Models {
			name, detail := modelText(m)
			var size string
			var partial int64
			if p.Status != nil {
				if ms := p.Status(m.ID); ms.Downloadable {
					size = ms.Detail
					if lm, ok := localmodel.ByID(m.ID); ok {
						partial = localmodel.Partial(lm)
					}
				}
			}
			pv.Models = append(pv.Models, model{m.ID, name, detail, size, partial, m.Languages})
		}
		st.Providers = append(st.Providers, pv)
	}
	for _, c := range posttranscribe.Choices(pt) {
		target := pt
		target.Provider, target.Model = c.Provider, c.Model
		size, _ := posttranscribe.Missing(target)
		var partial int64
		if lm, ok := localmodel.ByID(c.Model); ok && size != "" {
			partial = localmodel.Partial(lm)
		}
		st.PostChoices = append(st.PostChoices, postChoice{c, postNote(c, pt), size, partial})
	}
	for _, n := range slices.Sorted(maps.Keys(pt.Commands)) {
		st.Commands = append(st.Commands, command{n, joinLine(pt.Commands[n].Argv)})
	}
	st.Downloads = downloads()
	for _, n := range posttranscribe.Profiles(pt) {
		p := pt.Profiles[n]
		st.Profiles = append(st.Profiles, profile{n, p.Description, p.Prompt, p.Color, p.Applications})
	}
	applyPins(&st)
	return st
}

// keyHint is a key's first and last four characters, as provider
// dashboards show it, so you can tell which key is saved. A key too short
// to hide its middle shows no hint.
func keyHint(k string) string {
	if len(k) < 16 {
		return ""
	}
	return k[:4] + "…" + k[len(k)-4:]
}

// check rejects an edit that config.json or credentials.json must not hold.
func check(c change) error {
	if k := c.Key; k != nil {
		if !slices.ContainsFunc(transcriber.Providers(), func(p transcriber.ProviderInfo) bool { return p.Name == k.Provider && !p.Local }) {
			return fmt.Errorf("No cloud provider named %q.", k.Provider)
		}
		// SetAPIKey rewrites the file from what it can read, so on an
		// unreadable file it would drop every other key.
		if err := config.CredentialsError(); err != nil {
			return fmt.Errorf("credentials.json cannot be read, so it is not changed: %v", err)
		}
	}
	if m := c.Command; m != nil {
		_, exists := config.Get().PostTranscribe.Commands[m.Name]
		switch {
		case strings.TrimSpace(m.Name) == "" || m.Name != strings.TrimSpace(m.Name):
			return errors.New("The name is empty or starts or ends with a space.")
		case m.New && exists:
			return fmt.Errorf("A command named %q exists.", m.Name)
		case !m.New && !exists:
			return fmt.Errorf("No command named %q.", m.Name)
		}
		if m.Rename != "" && m.Rename != m.Name {
			if _, taken := config.Get().PostTranscribe.Commands[m.Rename]; taken {
				return fmt.Errorf("A command named %q exists.", m.Rename)
			}
			if m.Rename != strings.TrimSpace(m.Rename) {
				return errors.New("The name starts or ends with a space.")
			}
		}
		if !m.Delete {
			if _, err := splitLine(m.Line); err != nil {
				return err
			}
		}
	}
	e := c.Profile
	if e == nil {
		return nil
	}
	profiles := config.Get().PostTranscribe.Profiles
	_, exists := profiles[e.Name]
	switch {
	case strings.TrimSpace(e.Name) == "" || e.Name != strings.TrimSpace(e.Name):
		return errors.New("The name is empty or starts or ends with a space.")
	case e.Name == posttranscribe.Auto:
		return errors.New(`"auto" is the Auto mode, not a profile name.`)
	case e.New && exists:
		return fmt.Errorf("A profile named %q exists.", e.Name)
	case !e.New && !exists:
		return fmt.Errorf("No profile named %q.", e.Name)
	}
	if e.Prompt != nil {
		return posttranscribe.CheckPrompt(e.Name, *e.Prompt)
	}
	if e.New && e.CopyFrom != "" {
		if _, ok := profiles[e.CopyFrom]; !ok {
			return fmt.Errorf("No profile %q to copy the prompt from.", e.CopyFrom)
		}
	}
	return nil
}

func apply(c change) {
	config.Update(func(s *config.Settings) {
		pt := &s.PostTranscribe
		if e := c.Profile; e != nil {
			pt.Profiles = maps.Clone(pt.Profiles)
			if pt.Profiles == nil {
				pt.Profiles = map[string]config.Profile{}
			}
			p := pt.Profiles[e.Name]
			if e.New {
				p = profileSource(pt.Profiles, e.CopyFrom)
				p.Applications = nil
				p.Color = overlay.PickTagColor(profileColors(pt.Profiles))
			}
			setp := func(dst *string, v *string) {
				if v != nil {
					*dst = *v
				}
			}
			setp(&p.Description, e.Description)
			setp(&p.Prompt, e.Prompt)
			setp(&p.Color, e.Color)
			if e.Applications != nil {
				p.Applications = slices.DeleteFunc(slices.Clone(*e.Applications), func(a string) bool { return strings.TrimSpace(a) == "" })
			}
			pt.Profiles[e.Name] = p
		}
		if m := c.Command; m != nil {
			pt.Commands = maps.Clone(pt.Commands)
			if pt.Commands == nil {
				pt.Commands = map[string]config.Command{}
			}
			if m.Delete {
				delete(pt.Commands, m.Name)
				// Post-processing that ran on it turns off: falling back to
				// the default model would send transcripts to a cloud model
				// the user never chose.
				if pt.Provider == posttranscribe.ProviderCommand && pt.Model == m.Name {
					pt.Provider, pt.Model, pt.Active = "", "", ""
				}
			} else {
				argv, _ := splitLine(m.Line)
				cmd := pt.Commands[m.Name]
				cmd.Argv = argv
				name := m.Name
				if m.Rename != "" && m.Rename != m.Name {
					delete(pt.Commands, m.Name)
					name = m.Rename
					// The post-processing model follows its command's new name.
					if pt.Provider == posttranscribe.ProviderCommand && pt.Model == m.Name {
						pt.Model = name
					}
				}
				pt.Commands[name] = cmd
				if m.New {
					pt.Provider, pt.Model = posttranscribe.ProviderCommand, name
				}
			}
		}
		if c.Delete != nil {
			pt.Profiles = maps.Clone(pt.Profiles)
			delete(pt.Profiles, *c.Delete)
			if pt.Active == *c.Delete {
				pt.Active = ""
			}
		}
		set := func(dst *string, v *string) {
			if v != nil {
				*dst = *v
			}
		}
		if c.Hotkey != nil {
			s.Hotkey = *c.Hotkey
		}
		if c.AutoPaste != nil {
			s.AutoPaste = *c.AutoPaste
		}
		if c.AutoStart != nil {
			s.AutoStart = *c.AutoStart
		}
		if c.SaveRecordings != nil {
			s.SaveRecordings = *c.SaveRecordings
		}
		set(&s.Device, c.Device)
		set(&s.Provider, c.Provider)
		set(&s.Model, c.Model)
		set(&s.Language, c.Language)
		set(&s.PostTranscribe.Active, c.PostActive)
		set(&s.PostTranscribe.Provider, c.PostProvider)
		set(&s.PostTranscribe.Model, c.PostModel)
	})
	// The tray that started this process reads this line and reloads.
	fmt.Println("changed")
}

// profileSource is the profile a new one starts from: CopyFrom, or with
// none (no profiles left) zee's default "clean" profile.
func profileSource(ps map[string]config.Profile, from string) config.Profile {
	if p, ok := ps[from]; ok && from != "" {
		return p
	}
	ds := posttranscribe.Defaults()
	if p, ok := ds["clean"]; ok {
		return p
	}
	for _, n := range slices.Sorted(maps.Keys(ds)) {
		return ds[n]
	}
	return config.Profile{}
}

// recolor gives each profile whose colour is not in the palette (unset, or
// from an earlier palette) a new one. Colour is automatic: the user never
// picks it.
func recolor() {
	pt := config.Get().PostTranscribe
	if !slices.ContainsFunc(slices.Collect(maps.Values(pt.Profiles)), offPalette) {
		return
	}
	config.Update(func(s *config.Settings) {
		ps := maps.Clone(s.PostTranscribe.Profiles)
		for _, n := range slices.Sorted(maps.Keys(ps)) {
			if p := ps[n]; offPalette(p) {
				p.Color = ""
				ps[n] = p
				p.Color = overlay.PickTagColor(profileColors(ps))
				ps[n] = p
			}
		}
		s.PostTranscribe.Profiles = ps
	})
	fmt.Println("changed")
}

func offPalette(p config.Profile) bool {
	return !slices.ContainsFunc(overlay.TagColors, func(c string) bool { return strings.EqualFold(c, p.Color) })
}

func profileColors(ps map[string]config.Profile) []string {
	var cs []string
	for _, p := range ps {
		cs = append(cs, p.Color)
	}
	return cs
}

// audioCtx lists the microphones; opened once. The page's requests are
// served on concurrent goroutines, so it is made under a sync.Once.
var (
	audioCtx  audio.Context
	audioOnce sync.Once
)

// mics names the input devices present now. Listing them opens no capture,
// so it needs no microphone permission.
func mics() []string {
	audioOnce.Do(func() { audioCtx, _ = audio.NewContext() })
	if audioCtx == nil {
		return nil
	}
	ds, err := audioCtx.Devices()
	if err != nil {
		return nil
	}
	var names []string
	for _, d := range ds {
		names = append(names, d.Name)
	}
	return names
}

// splitLine splits a command line into argv as a shell does for words:
// spaces separate them, and '…', "…" and a backslash keep a space inside
// one. No shell runs it, so $VAR, | and > are plain text.
func splitLine(line string) ([]string, error) {
	var argv []string
	var word strings.Builder
	inWord, quote := false, rune(0)
	rs := []rune(line)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case quote == '\'' && r == '\'', quote == '"' && r == '"':
			quote = 0
		case quote == '\'':
			word.WriteRune(r)
		case r == '\\' && quote != '\'' && i+1 < len(rs):
			i++
			word.WriteRune(rs[i])
			inWord = true
		case quote == '"':
			word.WriteRune(r)
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == ' ' || r == '\t' || r == '\n':
			if inWord {
				argv = append(argv, word.String())
				word.Reset()
				inWord = false
			}
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("A %c quote is not closed.", quote)
	}
	if inWord {
		argv = append(argv, word.String())
	}
	if len(argv) == 0 {
		return nil, errors.New("The command is empty.")
	}
	return argv, nil
}

// joinLine is argv as text that splitLine reads back the same: a word with
// a space or a quote in it goes in single quotes, and each --flag after the
// program starts a new, indented line, so a long command reads as a list.
func joinLine(argv []string) string {
	var b strings.Builder
	for i, a := range argv {
		if a == "" || strings.ContainsAny(a, " \t\n'\"\\") {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		switch {
		case i == 0:
		case strings.HasPrefix(a, "--"):
			b.WriteString("\n  ")
		default:
			b.WriteString(" ")
		}
		b.WriteString(a)
	}
	return b.String()
}

// testSample is what Test sends through a command: filler and a doubled
// word, so a working command visibly changes it.
const testSample = "um so this is uh a quick test of the the post processing command"

type testResult struct {
	Profile string `json:"profile"`
	Path    string `json:"path"`
	Output  string `json:"output"`
	Error   string `json:"error"`
	Ms      int64  `json:"ms"`
}

// testEngine runs testSample through the active profile (or clean, or the
// first one, when post-processing is off or Auto) as zee would. With a line
// it runs that command line, saved or not; without, the saved model.
func testEngine(line *string) testResult {
	pt, _ := posttranscribe.Normalize(config.Get().PostTranscribe)
	names := posttranscribe.Profiles(pt)
	if _, ok := pt.Profiles[pt.Active]; !ok || pt.Active == posttranscribe.Auto {
		if len(names) == 0 {
			return testResult{Error: "There is no profile to test with."}
		}
		pt.Active = names[0]
		if slices.Contains(names, "clean") {
			pt.Active = "clean"
		}
	}
	r := testResult{Profile: pt.Active}
	if line != nil {
		argv, err := splitLine(*line)
		if err != nil {
			r.Error = err.Error()
			return r
		}
		const name = "test"
		pt.Provider, pt.Model = posttranscribe.ProviderCommand, name
		pt.Commands = map[string]config.Command{name: {Argv: argv}}
	}
	if pt.Provider == posttranscribe.ProviderCommand {
		if cmd, ok := pt.Commands[pt.Model]; ok && len(cmd.Argv) > 0 {
			var err error
			if r.Path, err = posttranscribe.LookCommand(cmd.Argv[0]); err != nil {
				r.Error = err.Error()
				return r
			}
		}
	}
	start := time.Now()
	out, err := posttranscribe.Rewrite(pt, config.GetHints(), "en", testSample)
	r.Ms = time.Since(start).Milliseconds()
	r.Output = out
	if err != nil {
		r.Error = err.Error()
	}
	// A local model loaded for the test is not kept in this window's memory.
	off := pt
	off.Active = ""
	posttranscribe.Release(off)
	return r
}

// dl is one model download as the page sees it. Err is set when it failed;
// a failed download stays listed until it is retried or dismissed.
type dl struct {
	Done  int64  `json:"done"`
	Total int64  `json:"total"`
	Err   string `json:"err"`

	cancel context.CancelFunc
}

// dls are the downloads that run or failed, by local model ID. onIdle runs
// when the last running one ends: the window may be hidden and waiting.
var (
	dlMu   sync.Mutex
	dls    = map[string]*dl{}
	onIdle func()
)

func downloads() map[string]dl {
	dlMu.Lock()
	defer dlMu.Unlock()
	out := map[string]dl{}
	for id, d := range dls {
		out[id] = dl{Done: d.Done, Total: d.Total, Err: d.Err}
	}
	return out
}

// running reports whether a download is in progress.
func running() bool {
	dlMu.Lock()
	defer dlMu.Unlock()
	for _, d := range dls {
		if d.Err == "" {
			return true
		}
	}
	return false
}

// download fetches a local model in the background, resuming what a
// stopped download left. The model in use does not change: once on disk,
// the new one can be picked.
func download(id string) error {
	m, ok := localmodel.ByID(id)
	if !ok {
		return fmt.Errorf("No local model %q.", id)
	}
	dlMu.Lock()
	if d := dls[id]; d != nil && d.Err == "" {
		dlMu.Unlock()
		return nil // already running
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &dl{Total: m.SizeBytes, cancel: cancel}
	dls[id] = d
	dlMu.Unlock()
	go func() {
		err := localmodel.DownloadContext(ctx, m, func(f float64) {
			dlMu.Lock()
			d.Done = int64(f * float64(m.SizeBytes))
			dlMu.Unlock()
		})
		failed := err != nil && ctx.Err() == nil
		if failed {
			log.Errorf("model download: %v", err)
		}
		dlMu.Lock()
		if dls[id] == d { // not cancelled and started again
			if failed {
				d.Err = err.Error()
			} else {
				delete(dls, id)
			}
		}
		dlMu.Unlock()
		if !running() && onIdle != nil {
			onIdle()
		}
	}()
	return nil
}

// stopDownload cancels a running download, or forgets a failed one.
func stopDownload(id string) {
	dlMu.Lock()
	defer dlMu.Unlock()
	if d := dls[id]; d != nil {
		d.cancel()
		delete(dls, id)
	}
}

// pinFlags are the settings a zee flag can pin, with that flag.
var pinFlags = map[string]string{
	"save_recordings": "-debug-transcribe", "language": "-lang", "device": "-device",
	"auto_paste": "-autopaste", "provider": "-provider", "model": "-model",
}

// pins are what zee passed as -pin name=value: the settings its command
// line set for this run. They show as they run, not as config.json has them.
var pins = map[string]string{}

// applyPins shows each pinned setting with its flag's value.
func applyPins(st *state) {
	st.Pinned = map[string]string{}
	for k, v := range pins {
		switch k {
		case "save_recordings":
			st.SaveRecordings = v == "true"
		case "language":
			st.Language = v
		case "device":
			st.Device = v
		case "auto_paste":
			st.AutoPaste = v == "true"
		case "provider":
			st.Provider = v
		case "model":
			st.Model = v
		default:
			continue
		}
		st.Pinned[k] = pinFlags[k]
	}
}

// logDirFlag is zee's log folder, which zee passes when it opens the
// window (it may come from zee's -logpath).
var logDirFlag string

// logDir is where zee writes its logs and saved recordings: the folder zee
// passed, else ZEE_LOG_PATH, else the OS default.
func logDir() string {
	if logDirFlag != "" {
		return logDirFlag
	}
	d, _ := log.ResolveDir("")
	return d
}

// reveal shows a folder in the file manager, creating it first so a fresh
// install has one to show.
var reveal = func(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return application.Get().Env.OpenFileManager(dir, false)
}

func api() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(current())
	})
	mux.HandleFunc("POST /api/change", func(w http.ResponseWriter, r *http.Request) {
		var c change
		err := json.NewDecoder(r.Body).Decode(&c)
		if err == nil {
			err = check(c)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if k := c.Key; k != nil {
			if err := config.SetAPIKey(k.Provider, strings.TrimSpace(k.Value)); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		apply(c)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(current())
	})
	// The eye button asks for one saved key. The page is served in-process by
	// the webview (no TCP port), so only this window can ask.
	mux.HandleFunc("GET /api/key", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write([]byte(config.APIKey(r.URL.Query().Get("provider"))))
	})
	mux.HandleFunc("POST /api/test", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Line *string }
		json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(testEngine(req.Line))
	})
	// A download starts (or resumes), or with Cancel stops; a stopped one
	// keeps its .part file to resume from.
	mux.HandleFunc("POST /api/download", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     string `json:"id"`
			Cancel bool   `json:"cancel"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Cancel {
			stopDownload(req.ID)
		} else if err := download(req.ID); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(current())
	})
	// The page polls this while a download runs: cheaper than the state,
	// which lists the microphones.
	mux.HandleFunc("GET /api/downloads", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(downloads())
	})
	mux.HandleFunc("POST /api/reveal-logs", func(w http.ResponseWriter, r *http.Request) {
		if err := reveal(logDir()); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	mux.Handle("GET /", http.FileServerFS(assets))
	return mux
}

func main() {
	fromZee := flag.Bool("from-zee", false, "quit when zee, which opened this window, quits (stdin closes)")
	flag.StringVar(&logDirFlag, "logdir", "", "zee's log folder (zee passes it)")
	flag.Func("pin", "name=value: a setting zee's command line set for this run (zee passes it)", func(s string) error {
		k, v, ok := strings.Cut(s, "=")
		if _, known := pinFlags[k]; !ok || !known {
			return fmt.Errorf("want name=value with name one of save_recordings, language, device, auto_paste, provider, model")
		}
		pins[k] = v
		return nil
	})
	flag.Parse()
	if err := config.Load(); err != nil {
		fmt.Fprintln(os.Stderr, "zee-settings:", err)
		os.Exit(1)
	}
	recolor()
	icon, _ := assets.ReadFile("icon.png")
	var win *application.WebviewWindow
	app := application.New(application.Options{
		Name:   "Zee Settings",
		Icon:   icon,
		Assets: application.AssetOptions{Handler: api()},
		Mac:    application.MacOptions{ApplicationShouldTerminateAfterLastWindowClosed: true},
		// One window per config: opening Settings again brings it to the front.
		SingleInstance: &application.SingleInstanceOptions{
			// Wails names a lock file after it, so no path separators.
			UniqueID: fmt.Sprintf("zee-settings-%x", sha256.Sum256([]byte(config.Dir())))[:29],
			OnSecondInstanceLaunch: func(application.SecondInstanceData) {
				if win != nil {
					win.Show()
					win.Focus()
				}
			},
		},
	})
	win = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title: "Zee Settings",
		// Fixed: the page is laid out for exactly this size and never scrolls.
		Width:         760,
		Height:        760,
		DisableResize: true,
		URL:           "/",
		Mac: application.MacWindow{
			InvisibleTitleBarHeight: 52,
			Backdrop:                application.MacBackdropTranslucent,
			TitleBar:                application.MacTitleBarHiddenInsetUnified,
		},
	})
	// Closing the window while a model downloads only hides it: the download
	// goes on. When it ends, the window comes back to show how it went.
	win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		if running() {
			e.Cancel()
			win.Hide()
		}
	})
	// Opened by zee: its stdin is a pipe from zee, which closes when zee
	// quits, and the window goes with it.
	if *fromZee {
		go func() {
			io.Copy(io.Discard, os.Stdin)
			app.Quit()
		}()
	}
	onIdle = func() {
		if !win.IsVisible() {
			win.Show()
			win.Focus()
		}
	}
	if err := app.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "zee-settings:", err)
		os.Exit(1)
	}
}
