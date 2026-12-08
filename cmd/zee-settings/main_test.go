package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zee/config"
	"zee/hotkey"
	"zee/settings"
)

// post sends one change to the API and returns the status and body.
func post(t *testing.T, body string) (int, string) {
	t.Helper()
	w := httptest.NewRecorder()
	api().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/change", strings.NewReader(body)))
	return w.Code, w.Body.String()
}

// fakeZee stands in for zee on the window's pipe: it sends s, then applies
// each change as zee does (settings.Apply, then run for what the engine
// corrects) and answers with the result. A test request goes to test, or
// with test nil, to settings.RunTest on s, as zee runs it.
func fakeZee(t *testing.T, s config.Settings, run func(*config.Settings), test func(settings.Test) settings.TestResult) {
	reqR, reqW := io.Pipe() // window → zee
	repR, repW := io.Pipe() // zee → window
	zee = connect(repR, reqW, nil, func() {})
	if test == nil {
		test = func(tt settings.Test) settings.TestResult { return settings.RunTest(s.PostTranscribe, "", tt) }
	}
	go func() {
		enc := json.NewEncoder(repW)
		enc.Encode(settings.Reply{Settings: s})
		sc := bufio.NewScanner(reqR)
		for sc.Scan() {
			var req settings.Request
			json.Unmarshal(sc.Bytes(), &req)
			if req.Test != nil {
				res := test(*req.Test)
				enc.Encode(settings.Reply{ID: req.ID, Test: &res})
				continue
			}
			r := settings.Reply{ID: req.ID}
			next := s
			if err := settings.Apply(&next, req.Change); err != nil {
				r.Err = err.Error()
			} else {
				if run != nil {
					run(&next)
				}
				s = next
			}
			r.Settings = s
			enc.Encode(r)
		}
	}()
	t.Cleanup(func() { repW.Close(); reqR.Close() })
}

// postTest presses Test: it posts body to /api/test and returns the result
// the page shows.
func postTest(t *testing.T, body string) settings.TestResult {
	t.Helper()
	w := httptest.NewRecorder()
	api().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/test", strings.NewReader(body)))
	var r settings.TestResult
	if err := json.Unmarshal(w.Body.Bytes(), &r); w.Code != 200 || err != nil {
		t.Fatalf("test: %d %s", w.Code, w.Body)
	}
	return r
}

// TestChangeGoesToZee: a change goes to zee and the page shows what zee
// saved, write-back included; the window writes no config.json, and a
// refused change comes back as the page's error.
func TestChangeGoesToZee(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ZEE_CONFIG_DIR", dir)
	config.SetDir("")
	keep := hotkey.Combo{Mods: []string{"ctrl"}, Key: 2, Label: "kept"}
	fakeZee(t, config.Settings{Hotkey: keep}, func(s *config.Settings) {
		s.Hotkey = keep // zee could not register the new one
	}, nil)

	code, body := post(t, `{"hotkey":{"mods":["alt"],"key":4,"label":"new"},"auto_paste":true}`)
	var st state
	if err := json.Unmarshal([]byte(body), &st); code != 200 || err != nil {
		t.Fatalf("change: %d %s", code, body)
	}
	if !st.AutoPaste || st.Hotkey.Label != "kept" {
		t.Errorf("shown: auto_paste %v, hotkey %q; want zee's: true, kept", st.AutoPaste, st.Hotkey.Label)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("the window wrote %v", left)
	}
	if code, body := post(t, `{"profile":{"name":"gone","prompt":"x"}}`); code != 400 || !strings.Contains(body, "No profile") {
		t.Errorf("refused change: %d %q, want 400 with zee's reason", code, body)
	}
}

// TestKeys: a key goes through zee to credentials.json; the page's state
// holds only whether it is set and its first and last four characters, the
// full key comes only from GET /api/key (the eye button); and an unreadable
// credentials.json is never written over.
func TestKeys(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ZEE_CONFIG_DIR", dir)
	config.SetDir("")
	fakeZee(t, config.Settings{}, nil, nil)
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

// TestTestEngine: Test goes to zee and runs a command line, saved or not,
// with the clean profile when post-processing is off.
func TestTestEngine(t *testing.T) {
	t.Setenv("ZEE_CONFIG_DIR", t.TempDir())
	config.SetDir("")
	var s config.Settings
	if err := settings.Apply(&s, settings.Change{Command: &settings.CommandEdit{Name: "echo", New: true, Line: "printf done"}}); err != nil {
		t.Fatal(err)
	}
	fakeZee(t, s, nil, nil)
	if r := postTest(t, `{"provider":"command","model":"echo"}`); r.Error != "" || r.Output != "done" || r.Path == "" || r.Profile != "clean" {
		t.Errorf("test the saved command: %+v", r)
	}
	if r := postTest(t, `{"provider":"command","model":"echo","line":"printf other"}`); r.Error != "" || r.Output != "other" {
		t.Errorf("test printf: %+v", r)
	}
	if r := postTest(t, `{"provider":"command","model":"echo","line":"no-such-program-zee"}`); !strings.Contains(r.Error, "not found") {
		t.Errorf("test missing program: %+v", r)
	}
}

// TestTestRunsInZee: the window never runs a test itself (that would load
// a local model a second time, beside zee's): zee gets the profile and model
// the page shows, and the page shows zee's answer. The answer leaves the
// settings the window shows as they were.
func TestTestRunsInZee(t *testing.T) {
	t.Setenv("ZEE_CONFIG_DIR", t.TempDir())
	config.SetDir("")
	var s config.Settings
	if err := settings.Apply(&s, settings.Change{Command: &settings.CommandEdit{Name: "echo", New: true, Line: "printf done"}}); err != nil {
		t.Fatal(err)
	}
	var got []settings.Test
	fakeZee(t, s, nil, func(tt settings.Test) settings.TestResult {
		got = append(got, tt)
		return settings.TestResult{Profile: "zee", Output: "from zee"}
	})
	if r := postTest(t, `{"active":"clean","provider":"command","model":"echo"}`); r.Output != "from zee" || r.Profile != "zee" {
		t.Errorf("page shows %+v, want zee's answer: the window ran the test itself", r)
	}
	if want := (settings.Test{Active: "clean", Provider: "command", Model: "echo"}); len(got) != 1 || got[0] != want {
		t.Errorf("zee got %+v, want [%+v]", got, want)
	}
	if c := cfg().PostTranscribe.Commands["echo"]; len(c.Argv) == 0 {
		t.Errorf("after the test the window shows settings %+v, want zee's", cfg())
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

// TestApplyPinsHints: -no-hints (or -hints) pins the hints row with that flag.
func TestApplyPinsHints(t *testing.T) {
	defer func() { pins = map[string]string{} }()
	pins = map[string]string{"hints": "-no-hints"}
	var st state
	applyPins(&st)
	if st.Pinned["hints"] != "-no-hints" {
		t.Errorf("Pinned = %v, want hints locked by -no-hints", st.Pinned)
	}
}

// TestOpenHints: Edit hints.txt opens hints.txt, created with its example
// words when there is none yet; the window writes no config.json.
func TestOpenHints(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ZEE_CONFIG_DIR", dir)
	config.SetDir("")
	var opened string
	real := openFile
	openFile = func(path string) error { opened = path; return nil }
	defer func() { openFile = real }()
	w := httptest.NewRecorder()
	api().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/open-hints", nil))
	if w.Code != 200 {
		t.Fatalf("open-hints: %d %s", w.Code, w.Body)
	}
	if want := filepath.Join(dir, "hints.txt"); opened != want {
		t.Errorf("opened %q, want %q", opened, want)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "hints.txt")); err != nil || len(b) == 0 {
		t.Errorf("hints.txt: %d bytes, %v; want the example words", len(b), err)
	}
	if _, err := os.Stat(filepath.Join(dir, "config.json")); err == nil {
		t.Error("opening hints.txt wrote config.json")
	}
}
