// Package settings is how the settings window changes zee's settings. zee
// alone owns config.json and credentials.json: the window (cmd/zee-settings)
// sends each Change to zee as a Request line on its stdout, zee applies it
// (Apply, then to the running engine), saves once, and answers with a Reply
// line on the window's stdin that holds the settings the window shows. The
// window's Test button also runs in zee (RunTest), on the post-processing
// state zee already holds.
package settings

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"zee/config"
	"zee/hotkey"
	"zee/overlay"
	"zee/posttranscribe"
	"zee/setup"
	"zee/transcriber"
)

// Request is one line the window writes to zee. ID is not 0, and comes back
// in its Reply. It holds a Change, or with Test set, a test to run instead.
type Request struct {
	ShortcutCapture *bool         `json:"shortcut_capture,omitempty"`
	Update          string        `json:"update,omitempty"`
	Setup           *setup.Action `json:"setup,omitempty"`
	ID              int           `json:"id"`
	Change          Change        `json:"change"`
	Test            *Test         `json:"test,omitempty"`
}

// Reply is one line zee writes to the window: the settings as they are
// now. With ID 0 it is the first one, sent when the window opens (or a Show
// request to bring a hidden window to the front); else it answers that
// Request, and Err says why the change was not saved. The answer to a Test
// holds only Test: it can come after later changes' replies, so its Settings
// would be old.
type Reply struct {
	Update   *UpdateState    `json:"update,omitempty"`
	Setup    *setup.Progress `json:"setup,omitempty"`
	ID       int             `json:"id"`
	Settings config.Settings `json:"settings"`
	Err      string          `json:"err,omitempty"`
	Test     *TestResult     `json:"test,omitempty"`
	Show     bool            `json:"show,omitempty"`
}

// Test is the window's Test button: testSample through the profile and model
// the window shows (Active, Provider, Model), or with Line through that
// command line, saved or not.
type Test struct {
	Active   string  `json:"active"`
	Provider string  `json:"provider"`
	Model    string  `json:"model"`
	Line     *string `json:"line"`
}

// TestResult is what a Test did, as the page shows it: the profile it ran
// with, the path of the command's program, the rewrite or why it failed,
// and how long the rewrite took.
type TestResult struct {
	Profile string `json:"profile"`
	Path    string `json:"path"`
	Output  string `json:"output"`
	Error   string `json:"error"`
	Ms      int64  `json:"ms"`
}

// testSample is what Test rewrites: filler and a doubled word, so a working
// model or command visibly changes it.
const testSample = "um so this is uh a quick test of the the post processing command"

// maxTestText bounds a Test's output and error in its Reply. The window reads
// a reply line of at most 4 MiB (cmd/zee-settings) and takes a longer one for
// zee having quit; a command such as `seq 1000000` writes more than that.
const maxTestText = 64 << 10

// clipTest cuts s to maxTestText bytes, at a character boundary, and marks
// the cut with "…".
func clipTest(s string) string {
	if len(s) <= maxTestText {
		return s
	}
	n := maxTestText
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// RunTest runs t on pt, zee's post-processing settings, as a recording
// would: with the active profile, or clean (else the first profile) when
// post-processing is off or Auto. A local model pt has loaded is used as it
// is; RunTest leaves it loaded, and so does a model it loads.
func RunTest(pt config.PostTranscribe, hints string, t Test) TestResult {
	pt, _ = posttranscribe.Normalize(pt)
	pt.Active, pt.Provider, pt.Model = t.Active, t.Provider, t.Model
	names := posttranscribe.Profiles(pt)
	if _, ok := pt.Profiles[pt.Active]; !ok || pt.Active == posttranscribe.Auto {
		if len(names) == 0 {
			return TestResult{Error: "There is no profile to test with."}
		}
		pt.Active = names[0]
		if slices.Contains(names, "clean") {
			pt.Active = "clean"
		}
	}
	r := TestResult{Profile: pt.Active}
	if t.Line != nil {
		argv, err := SplitLine(*t.Line)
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
	out, err := posttranscribe.Try(pt, hints, "en", testSample)
	r.Ms = time.Since(start).Milliseconds()
	r.Output = clipTest(out)
	if err != nil {
		r.Error = clipTest(err.Error())
	}
	return r
}

// Change is one edit from the window: the fields it sets, by JSON name.
type Change struct {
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
	Profile        *ProfileEdit  `json:"profile"`
	Delete         *string       `json:"delete"`
	Key            *KeyEdit      `json:"key"`
	Command        *CommandEdit  `json:"command"`
}

// KeyEdit sets a cloud provider's API key; an empty Value removes it.
type KeyEdit struct {
	Provider string `json:"provider"`
	Value    string `json:"value"`
}

// CommandEdit adds, changes, renames (Rename, the new name) or deletes a
// command. New also makes it the post-processing model.
type CommandEdit struct {
	Name   string `json:"name"`
	Rename string `json:"rename"`
	Line   string `json:"line"`
	New    bool   `json:"new"`
	Delete bool   `json:"delete"`
}

// ProfileEdit changes one profile: the fields that are set. New creates it,
// with the prompt and description of CopyFrom unless they are set, and no
// apps: Auto takes the first profile by name whose apps match, so a copied
// list would let a copy that sorts first take over its source's apps.
type ProfileEdit struct {
	Name         string    `json:"name"`
	New          bool      `json:"new"`
	CopyFrom     string    `json:"copy_from"`
	Description  *string   `json:"description"`
	Prompt       *string   `json:"prompt"`
	Color        *string   `json:"color"`
	Applications *[]string `json:"applications"`
}

// Apply checks c against s and applies it to s. A key goes to
// credentials.json at once. On an error nothing changed.
func Apply(s *config.Settings, c Change) error {
	if err := check(*s, c); err != nil {
		return err
	}
	if k := c.Key; k != nil {
		if err := config.SetAPIKey(k.Provider, strings.TrimSpace(k.Value)); err != nil {
			return err
		}
	}
	apply(s, c)
	return nil
}

// check rejects an edit that config.json or credentials.json must not hold.
func check(s config.Settings, c Change) error {
	if c.Language != nil {
		provider := s.Provider
		if c.Provider != nil {
			provider = *c.Provider
		}
		if provider == "tinyasr" && *c.Language != "" && *c.Language != "tr" && *c.Language != "en" {
			return fmt.Errorf("TinyASR supports Auto, English and Turkish.")
		}
	}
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
		_, exists := s.PostTranscribe.Commands[m.Name]
		switch {
		case strings.TrimSpace(m.Name) == "" || m.Name != strings.TrimSpace(m.Name):
			return errors.New("The name is empty or starts or ends with a space.")
		case m.New && exists:
			return fmt.Errorf("A command named %q exists.", m.Name)
		case !m.New && !exists:
			return fmt.Errorf("No command named %q.", m.Name)
		}
		if m.Rename != "" && m.Rename != m.Name {
			if _, taken := s.PostTranscribe.Commands[m.Rename]; taken {
				return fmt.Errorf("A command named %q exists.", m.Rename)
			}
			if m.Rename != strings.TrimSpace(m.Rename) {
				return errors.New("The name starts or ends with a space.")
			}
		}
		if !m.Delete {
			if _, err := SplitLine(m.Line); err != nil {
				return err
			}
		}
	}
	e := c.Profile
	if e == nil {
		return nil
	}
	profiles := s.PostTranscribe.Profiles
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

// apply applies a checked change to s. Maps are copied before they change:
// config.Get hands out the live ones, and a reader must never see them move.
func apply(s *config.Settings, c Change) {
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
		set(&p.Description, e.Description)
		set(&p.Prompt, e.Prompt)
		set(&p.Color, e.Color)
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
			argv, _ := SplitLine(m.Line)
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
	if s.Provider == "tinyasr" {
		set(&s.TinyASRLanguage, c.Language)
	} else {
		set(&s.Language, c.Language)
	}
	set(&pt.Active, c.PostActive)
	set(&pt.Provider, c.PostProvider)
	set(&pt.Model, c.PostModel)
}

func set(dst, v *string) {
	if v != nil {
		*dst = *v
	}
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

// Recolor gives each profile whose colour is not in the palette (unset, or
// from an earlier palette) a new one, and reports whether it changed any.
// Colour is automatic: the user never picks it.
func Recolor(s *config.Settings) bool {
	ps := s.PostTranscribe.Profiles
	if !slices.ContainsFunc(slices.Collect(maps.Values(ps)), offPalette) {
		return false
	}
	ps = maps.Clone(ps)
	for _, n := range slices.Sorted(maps.Keys(ps)) {
		if p := ps[n]; offPalette(p) {
			p.Color = ""
			ps[n] = p
			p.Color = overlay.PickTagColor(profileColors(ps))
			ps[n] = p
		}
	}
	s.PostTranscribe.Profiles = ps
	return true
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

// SplitLine splits a command line into argv as a shell does for words:
// spaces separate them, and '…', "…" and a backslash keep a space inside
// one. No shell runs it, so $VAR, | and > are plain text.
func SplitLine(line string) ([]string, error) {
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

// JoinLine is argv as text that SplitLine reads back the same: a word with
// a space or a quote in it goes in single quotes, and each --flag after the
// program starts a new, indented line, so a long command reads as a list.
func JoinLine(argv []string) string {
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

// UpdateState describes the menu bar update. Only Zee chooses the release
// and the paths. The window can only request the next step.
type UpdateState struct {
	Current, Version, Phase, Error string
	Newer, Note, Replacement       string
	CanRetry                       bool
	Received, Total                int64
	Preview                        bool
}
