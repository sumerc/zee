package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"zee/config"
	"zee/overlay"
)

// post sends one change to the API and returns the status and body.
func post(t *testing.T, body string) (int, string) {
	t.Helper()
	w := httptest.NewRecorder()
	api().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/change", strings.NewReader(body)))
	return w.Code, w.Body.String()
}

// TestProfileEdits: a new profile is saved, a bad one is refused with a
// reason, an edit keeps the profile's apps, and a delete of the active
// profile turns post-transcribe off.
func TestProfileEdits(t *testing.T) {
	t.Setenv("ZEE_CONFIG_DIR", t.TempDir())
	config.SetDir("")
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}

	if code, body := post(t, `{"profile":{"name":"terse","new":true,"copy_from":"clean","prompt":"Be terse. {{.Language}}"}}`); code != 200 {
		t.Fatalf("new profile: %d %s", code, body)
	}
	for body, want := range map[string]string{
		`{"profile":{"name":"terse","new":true,"prompt":"x"}}`:      "exists",
		`{"profile":{"name":"copy","new":true,"copy_from":"nope"}}`: "copy the prompt from",
		`{"profile":{"name":"auto","new":true,"prompt":"x"}}`:       "Auto mode",
		`{"profile":{"name":" ","new":true,"prompt":"x"}}`:          "empty",
		`{"profile":{"name":"bad","new":true,"prompt":"{{.X}}"}}`:   "variables",
		`{"profile":{"name":"gone","prompt":"x"}}`:                  "No profile",
	} {
		if code, got := post(t, body); code != 400 || !strings.Contains(got, want) {
			t.Errorf("%s: %d %q, want 400 with %q", body, code, got, want)
		}
	}

	if c := config.Get().PostTranscribe.Profiles["terse"].Color; !slices.Contains(overlay.TagColors, c) {
		t.Errorf("new profile colour %q is not a tag colour", c)
	}
	post(t, `{"profile":{"name":"terse","applications":["slack"," "]},"post_active":"terse"}`)
	post(t, `{"profile":{"name":"terse","prompt":"Be very terse.","description":"short"}}`)
	p := config.Get().PostTranscribe.Profiles["terse"]
	if p.Prompt != "Be very terse." || p.Description != "short" || !slices.Equal(p.Applications, []string{"slack"}) {
		t.Errorf("after edit: %+v", p)
	}

	// A copy keeps the prompt but not the apps: "brief" sorts before "terse"
	// and would win every app terse has.
	post(t, `{"profile":{"name":"brief","new":true,"copy_from":"terse"}}`)
	if b := config.Get().PostTranscribe.Profiles["brief"]; b.Prompt != "Be very terse." || len(b.Applications) != 0 {
		t.Errorf("copy: %+v, want terse's prompt and no apps", b)
	}

	post(t, `{"delete":"terse"}`)
	pt := config.Get().PostTranscribe
	if _, ok := pt.Profiles["terse"]; ok || pt.Active != "" {
		t.Errorf("after delete: active %q, profiles %v", pt.Active, pt.Profiles)
	}
}

// TestCommandLine: the note for a command shows what runs, not the env
// wrapper in front of it.
func TestCommandLine(t *testing.T) {
	for argv, want := range map[string]string{
		"env -u CLAUDE_CODE_OAUTH_TOKEN -u CLAUDE_CONFIG_DIR claude -p --model claude-haiku-5-5 --system-prompt {{prompt}}": "claude -p --model claude-haiku-5-5 --system-prompt <prompt>",
		"/usr/bin/env FOO=1 -i codex exec":    "codex exec",
		"/opt/homebrew/bin/llm -s {{prompt}}": "llm -s <prompt>",
		"env -u X":                            "",
	} {
		if got := commandLine(strings.Fields(argv)); got != want {
			t.Errorf("%s: %q, want %q", argv, got, want)
		}
	}
}

// TestKeys: a key is saved and removed, the page only ever sees whether it is
// set, and an unreadable credentials.json is never written over.
func TestKeys(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ZEE_CONFIG_DIR", dir)
	config.SetDir("")
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}
	set := func(body string) bool {
		var st state
		if err := json.Unmarshal([]byte(body), &st); err != nil {
			t.Fatal(err)
		}
		for _, k := range st.Keys {
			if k.Provider == "groq" {
				return k.Set
			}
		}
		t.Fatal("no groq row")
		return false
	}

	code, body := post(t, `{"key":{"provider":"groq","value":" gsk_secret "}}`)
	if code != 200 || !set(body) || strings.Contains(body, "gsk_secret") {
		t.Fatalf("save: %d, set %v, key in body %v", code, set(body), strings.Contains(body, "gsk_secret"))
	}
	if got := config.APIKey("groq"); got != "gsk_secret" {
		t.Errorf("stored key %q, want it trimmed", got)
	}
	long := "gsk_" + strings.Repeat("x", 40) + "a1b2"
	if _, body := post(t, `{"key":{"provider":"groq","value":"`+long+`"}}`); strings.Contains(body, long) || !strings.Contains(body, "gsk_…a1b2") {
		t.Errorf("long key: the page gets the key, or no gsk_…a1b2 hint")
	}
	rec := httptest.NewRecorder()
	api().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/key?provider=groq", nil))
	if rec.Body.String() != long {
		t.Errorf("GET /api/key: %q, want the saved key", rec.Body.String())
	}
	if _, body := post(t, `{"key":{"provider":"groq","value":""}}`); set(body) {
		t.Error("remove: still set")
	}
	if code, _ := post(t, `{"key":{"provider":"parakeet","value":"x"}}`); code != 400 {
		t.Errorf("local provider: %d, want 400", code)
	}

	bad := []byte("{not json")
	os.WriteFile(filepath.Join(dir, "credentials.json"), bad, 0o600)
	if code, _ := post(t, `{"key":{"provider":"groq","value":"x"}}`); code != 400 {
		t.Errorf("unreadable file: %d, want 400", code)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "credentials.json")); string(b) != string(bad) {
		t.Errorf("unreadable file was written over: %q", b)
	}
}

// TestCommandEdits: a command line splits as a shell would and joins back
// the same; a new command becomes the model, and deleting it resets the model.
func TestCommandEdits(t *testing.T) {
	t.Setenv("ZEE_CONFIG_DIR", t.TempDir())
	config.SetDir("")
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}
	argv := []string{"claude", "-p", "--system-prompt", "{{prompt}}", "it's a test", ""}
	line := joinLine(argv)
	if got, err := splitLine(line); err != nil || !slices.Equal(got, argv) {
		t.Errorf("split(join) = %q, %v; want %q (line %s)", got, err, argv, line)
	}
	if want := "claude -p\n  --system-prompt {{prompt}} 'it'\\''s a test' ''"; line != want {
		t.Errorf("join = %q, want %q", line, want)
	}
	if _, err := splitLine(`llm "open`); err == nil {
		t.Error("an open quote: no error")
	}

	if code, body := post(t, `{"command":{"name":"echo","new":true,"line":"printf done"}}`); code != 200 {
		t.Fatalf("new command: %d %s", code, body)
	}
	pt := config.Get().PostTranscribe
	if pt.Provider != "command" || pt.Model != "echo" || !slices.Equal(pt.Commands["echo"].Argv, []string{"printf", "done"}) {
		t.Errorf("after new: %s/%s %v", pt.Provider, pt.Model, pt.Commands)
	}
	// A rename takes the selected model with it.
	if code, body := post(t, `{"command":{"name":"echo","rename":"echo2","line":"printf done"}}`); code != 200 {
		t.Fatalf("rename: %d %s", code, body)
	}
	if pt = config.Get().PostTranscribe; pt.Model != "echo2" || pt.Commands["echo"].Argv != nil || pt.Commands["echo2"].Argv == nil {
		t.Errorf("after rename: %s %v", pt.Model, pt.Commands)
	}
	if code, _ := post(t, `{"command":{"name":"echo2","rename":"echo2","line":"y"}}`); code != 200 {
		t.Errorf("rename to itself: %d, want 200", code)
	}
	post(t, `{"command":{"name":"echo2","rename":"echo","line":"printf done"}}`)
	if code, _ := post(t, `{"command":{"name":"echo","new":true,"line":"x"}}`); code != 400 {
		t.Errorf("duplicate name: %d, want 400", code)
	}

	if r := testEngine(ptr("printf done")); r.Error != "" || r.Output != "done" || r.Path == "" {
		t.Errorf("test printf: %+v", r)
	}
	if r := testEngine(ptr("no-such-program-zee")); !strings.Contains(r.Error, "not found") {
		t.Errorf("test missing program: %+v", r)
	}

	post(t, `{"post_active":"clean"}`)
	post(t, `{"command":{"name":"echo","delete":true}}`)
	pt = config.Get().PostTranscribe
	if _, ok := pt.Commands["echo"]; ok || pt.Provider == "command" || pt.Active != "" {
		t.Errorf("after delete: %s/%s %v", pt.Provider, pt.Model, pt.Commands)
	}
}

func ptr[T any](v T) *T { return &v }

// TestApplyPins: a setting zee's command line set shows its flag's value and
// the flag, not what config.json has.
func TestApplyPins(t *testing.T) {
	defer func() { pins = map[string]string{} }()
	pins = map[string]string{"save_recordings": "true", "language": "tr", "provider": "groq", "model": "m"}
	st := state{Language: "en", Provider: "parakeet", Model: "x"}
	applyPins(&st)
	if !st.SaveRecordings || st.Language != "tr" || st.Provider != "groq" || st.Model != "m" {
		t.Errorf("state = %+v, want the pinned values", st)
	}
	if st.Pinned["save_recordings"] != "-debug-transcribe" || st.Pinned["language"] != "-lang" || len(st.Pinned) != 4 {
		t.Errorf("Pinned = %v", st.Pinned)
	}
}
