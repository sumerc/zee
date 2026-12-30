package settings

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"zee/config"
	"zee/overlay"
)

// change decodes a change as the page sends it.
func change(t *testing.T, body string) Change {
	t.Helper()
	var c Change
	if err := json.Unmarshal([]byte(body), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// TestProfileEdits: a new profile is saved, a bad one is refused with a
// reason and changes nothing, an edit keeps the profile's apps, and a delete
// of the active profile turns post-transcribe off.
func TestProfileEdits(t *testing.T) {
	var s config.Settings
	if err := Apply(&s, change(t, `{"profile":{"name":"terse","new":true,"copy_from":"clean","prompt":"Be terse. {{.Language}}"}}`)); err != nil {
		t.Fatalf("new profile: %v", err)
	}
	for body, want := range map[string]string{
		`{"profile":{"name":"terse","new":true,"prompt":"x"}}`:      "exists",
		`{"profile":{"name":"copy","new":true,"copy_from":"nope"}}`: "copy the prompt from",
		`{"profile":{"name":"auto","new":true,"prompt":"x"}}`:       "Auto mode",
		`{"profile":{"name":" ","new":true,"prompt":"x"}}`:          "empty",
		`{"profile":{"name":"bad","new":true,"prompt":"{{.X}}"}}`:   "variables",
		`{"profile":{"name":"gone","prompt":"x"}}`:                  "No profile",
	} {
		before := len(s.PostTranscribe.Profiles)
		if err := Apply(&s, change(t, body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error with %q", body, err, want)
		}
		if len(s.PostTranscribe.Profiles) != before {
			t.Errorf("%s: a refused change changed the profiles", body)
		}
	}

	if c := s.PostTranscribe.Profiles["terse"].Color; !slices.Contains(overlay.TagColors, c) {
		t.Errorf("new profile colour %q is not a tag colour", c)
	}
	Apply(&s, change(t, `{"profile":{"name":"terse","applications":["slack"," "]},"post_active":"terse"}`))
	Apply(&s, change(t, `{"profile":{"name":"terse","prompt":"Be very terse.","description":"short"}}`))
	p := s.PostTranscribe.Profiles["terse"]
	if p.Prompt != "Be very terse." || p.Description != "short" || !slices.Equal(p.Applications, []string{"slack"}) {
		t.Errorf("after edit: %+v", p)
	}

	// A copy keeps the prompt but not the apps: "brief" sorts before "terse"
	// and would win every app terse has.
	Apply(&s, change(t, `{"profile":{"name":"brief","new":true,"copy_from":"terse"}}`))
	if b := s.PostTranscribe.Profiles["brief"]; b.Prompt != "Be very terse." || len(b.Applications) != 0 {
		t.Errorf("copy: %+v, want terse's prompt and no apps", b)
	}

	// The settings handed in are not changed under a reader: maps are copied.
	held := s.PostTranscribe.Profiles
	Apply(&s, change(t, `{"delete":"terse"}`))
	if _, ok := held["terse"]; !ok {
		t.Error("a delete changed the map an earlier copy of the settings holds")
	}
	pt := s.PostTranscribe
	if _, ok := pt.Profiles["terse"]; ok || pt.Active != "" {
		t.Errorf("after delete: active %q, profiles %v", pt.Active, pt.Profiles)
	}
}

// TestCommandEdits: a command line splits as a shell would and joins back
// the same; a new command becomes the model, a rename takes the model with
// it, and deleting it resets the model.
func TestCommandEdits(t *testing.T) {
	argv := []string{"claude", "-p", "--system-prompt", "{{prompt}}", "it's a test", ""}
	line := JoinLine(argv)
	if got, err := SplitLine(line); err != nil || !slices.Equal(got, argv) {
		t.Errorf("split(join) = %q, %v; want %q (line %s)", got, err, argv, line)
	}
	if want := "claude -p\n  --system-prompt {{prompt}} 'it'\\''s a test' ''"; line != want {
		t.Errorf("join = %q, want %q", line, want)
	}
	if _, err := SplitLine(`llm "open`); err == nil {
		t.Error("an open quote: no error")
	}

	var s config.Settings
	if err := Apply(&s, change(t, `{"command":{"name":"echo","new":true,"line":"printf done"}}`)); err != nil {
		t.Fatalf("new command: %v", err)
	}
	pt := s.PostTranscribe
	if pt.Provider != "command" || pt.Model != "echo" || !slices.Equal(pt.Commands["echo"].Argv, []string{"printf", "done"}) {
		t.Errorf("after new: %s/%s %v", pt.Provider, pt.Model, pt.Commands)
	}
	if err := Apply(&s, change(t, `{"command":{"name":"echo","rename":"echo2","line":"printf done"}}`)); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if pt = s.PostTranscribe; pt.Model != "echo2" || pt.Commands["echo"].Argv != nil || pt.Commands["echo2"].Argv == nil {
		t.Errorf("after rename: %s %v", pt.Model, pt.Commands)
	}
	if err := Apply(&s, change(t, `{"command":{"name":"echo2","rename":"echo2","line":"y"}}`)); err != nil {
		t.Errorf("rename to itself: %v", err)
	}
	Apply(&s, change(t, `{"command":{"name":"echo2","rename":"echo","line":"printf done"}}`))
	if err := Apply(&s, change(t, `{"command":{"name":"echo","new":true,"line":"x"}}`)); err == nil {
		t.Error("duplicate name: no error")
	}

	Apply(&s, change(t, `{"post_active":"clean"}`))
	Apply(&s, change(t, `{"command":{"name":"echo","delete":true}}`))
	pt = s.PostTranscribe
	if _, ok := pt.Commands["echo"]; ok || pt.Provider == "command" || pt.Active != "" {
		t.Errorf("after delete: %s/%s %v", pt.Provider, pt.Model, pt.Commands)
	}
}

// TestRecolor: a profile with a colour off the palette gets one on it; one
// on it keeps its own.
func TestRecolor(t *testing.T) {
	on := overlay.TagColors[0]
	s := config.Settings{PostTranscribe: config.PostTranscribe{Profiles: map[string]config.Profile{
		"a": {Color: on}, "b": {Color: "#123456"}, "c": {},
	}}}
	held := s.PostTranscribe.Profiles
	if !Recolor(&s) {
		t.Fatal("Recolor: no change")
	}
	for n, p := range s.PostTranscribe.Profiles {
		if !slices.Contains(overlay.TagColors, p.Color) {
			t.Errorf("%s: colour %q is off the palette", n, p.Color)
		}
	}
	if s.PostTranscribe.Profiles["a"].Color != on || held["b"].Color != "#123456" {
		t.Error("a colour on the palette changed, or the old map was written")
	}
	if Recolor(&s) {
		t.Error("Recolor again: a change")
	}
}

// TestRunTestOutputBounded: a command that writes more than the window reads
// in one reply line comes back cut to maxTestText, at a character boundary,
// so the reply still fits the window's 4 MiB line.
func TestRunTestOutputBounded(t *testing.T) {
	// Past the command's own output limit the command is stopped, and the
	// error, not megabytes of text, goes back to the window.
	line := "seq 1000000" // about 6.9 MB on stdout
	if r := RunTest(config.PostTranscribe{}, "", Test{Active: "clean", Line: &line}); !strings.Contains(r.Error, "wrote more than") || r.Output != "" {
		t.Fatalf("runaway test: error %q, %d bytes of output; want the output-limit error", r.Error, len(r.Output))
	}
	line = "seq 100000" // about 590 KB: under that limit, over the reply's
	r := RunTest(config.PostTranscribe{}, "", Test{Active: "clean", Line: &line})
	if r.Error != "" {
		t.Fatalf("test: %s", r.Error)
	}
	if !strings.HasSuffix(r.Output, "…") || len(r.Output) > maxTestText+len("…") {
		t.Errorf("output is %d bytes, want at most %d and a trailing …", len(r.Output), maxTestText+len("…"))
	}
	b, err := json.Marshal(Reply{ID: 1, Test: &r})
	if err != nil {
		t.Fatal(err)
	}
	if len(b) >= 4<<20 {
		t.Errorf("reply line is %d bytes, over the window's 4 MiB", len(b))
	}

	// "é" is two bytes: one starting at the last byte kept is dropped whole.
	s := strings.Repeat("a", maxTestText-1) + "é"
	if got := clipTest(s); got != strings.Repeat("a", maxTestText-1)+"…" {
		t.Errorf("clipTest split a character: ends %q", got[len(got)-8:])
	}
	if got := clipTest("short"); got != "short" {
		t.Errorf("clipTest(short) = %q", got)
	}
}

func TestTinyASRLanguage(t *testing.T) {
	s := config.Settings{Language: "en", Provider: "parakeet"}
	for _, step := range []struct{ body, want string }{
		{`{"provider":"tinyasr","model":"tinyasr"}`, ""},
		{`{"language":"tr"}`, "tr"},
		{`{"provider":"whisper"}`, "en"},
		{`{"language":"fr"}`, "fr"},
		{`{"provider":"tinyasr"}`, "tr"},
		{`{"language":""}`, ""},
		{`{"provider":"whisper"}`, "fr"},
	} {
		if err := Apply(&s, change(t, step.body)); err != nil {
			t.Fatal(err)
		}
		if got := s.LanguageFor(s.Provider); got != step.want {
			t.Fatalf("%s: got %q, want %q", step.body, got, step.want)
		}
	}
}

func TestUnsupportedTinyASRLanguage(t *testing.T) {
	s := config.Settings{Provider: "tinyasr", TinyASRLanguage: "tr"}
	if err := Apply(&s, change(t, `{"language":"fr"}`)); err == nil || s.TinyASRLanguage != "tr" {
		t.Fatal("stored unsupported TinyASR language")
	}
}
