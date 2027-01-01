package desktop

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"zee/audio"
	"zee/config"
	"zee/hotkey"
	"zee/localmodel"
	"zee/posttranscribe"
	"zee/settings"
	"zee/setup"
)

// post sends one change to the API and returns the status and body.
func (ui *page) post(t *testing.T, body string) (int, string) {
	t.Helper()
	w := httptest.NewRecorder()
	ui.api().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/change", strings.NewReader(body)))
	return w.Code, w.Body.String()
}

func fakeZee(s config.Settings, run func(*config.Settings)) *page {
	ui := &page{}
	ui.Current = func() config.Settings { return s }
	ui.Edit = func(c settings.Change) error {
		next := s
		if err := settings.Apply(&next, c); err != nil {
			return err
		}
		if run != nil {
			run(&next)
		}
		s = next
		return nil
	}
	ui.Test = func(tt settings.Test) settings.TestResult { return settings.RunTest(s.PostTranscribe, "", tt) }
	return ui
}

func setupStatus(a setup.Action) (setup.Progress, error) {
	if a.Op != "status" {
		return setup.Progress{}, hotkey.ErrCaptureCanceled
	}
	return setup.Progress{Mic: "granted"}, nil
}

// postTest presses Test: it posts body to /api/test and returns the result
// the page shows.
func (ui *page) postTest(t *testing.T, body string) settings.TestResult {
	t.Helper()
	w := httptest.NewRecorder()
	ui.api().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/test", strings.NewReader(body)))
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
	ui := fakeZee(config.Settings{Hotkey: keep}, func(s *config.Settings) {
		s.Hotkey = keep // zee could not register the new one
	})

	code, body := ui.post(t, `{"hotkey":{"mods":["alt"],"key":4,"label":"new"},"auto_paste":true}`)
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
	if code, body := ui.post(t, `{"profile":{"name":"gone","prompt":"x"}}`); code != 400 || !strings.Contains(body, "No profile") {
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
	ui := fakeZee(config.Settings{}, nil)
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

	code, body := ui.post(t, `{"key":{"provider":"groq","value":" gsk_secret "}}`)
	if code != 200 || !set(body) || strings.Contains(body, "gsk_secret") {
		t.Fatalf("save: %d, set %v, key in body %v", code, set(body), strings.Contains(body, "gsk_secret"))
	}
	if got := config.APIKey("groq"); got != "gsk_secret" {
		t.Errorf("stored key %q, want it trimmed", got)
	}
	long := "gsk_" + strings.Repeat("x", 40) + "a1b2"
	if _, body := ui.post(t, `{"key":{"provider":"groq","value":"`+long+`"}}`); strings.Contains(body, long) || !strings.Contains(body, "gsk_…a1b2") {
		t.Errorf("long key: the page gets the key, or no gsk_…a1b2 hint")
	}
	rec := httptest.NewRecorder()
	ui.api().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/key?provider=groq", nil))
	if rec.Body.String() != long {
		t.Errorf("GET /api/key: %q, want the saved key", rec.Body.String())
	}
	if _, body := ui.post(t, `{"key":{"provider":"groq","value":""}}`); set(body) {
		t.Error("remove: still set")
	}
	if code, _ := ui.post(t, `{"key":{"provider":"parakeet","value":"x"}}`); code != 400 {
		t.Errorf("local provider: %d, want 400", code)
	}

	bad := []byte("{not json")
	os.WriteFile(filepath.Join(dir, "credentials.json"), bad, 0o600)
	if code, _ := ui.post(t, `{"key":{"provider":"groq","value":"x"}}`); code != 400 {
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
	ui := fakeZee(s, nil)
	if r := ui.postTest(t, `{"provider":"command","model":"echo"}`); r.Error != "" || r.Output != "done" || r.Path == "" || r.Profile != "clean" {
		t.Errorf("test the saved command: %+v", r)
	}
	if r := ui.postTest(t, `{"provider":"command","model":"echo","line":"printf other"}`); r.Error != "" || r.Output != "other" {
		t.Errorf("test printf: %+v", r)
	}
	if r := ui.postTest(t, `{"provider":"command","model":"echo","line":"no-such-program-zee"}`); !strings.Contains(r.Error, "not found") {
		t.Errorf("test missing program: %+v", r)
	}
}

// The page sends the selected profile and model to the engine and shows its result.
func TestTestRunsInZee(t *testing.T) {
	var got []settings.Test
	ui := &page{}
	ui.Test = func(tt settings.Test) settings.TestResult {
		got = append(got, tt)
		return settings.TestResult{Profile: "zee", Output: "from zee"}
	}
	if r := ui.postTest(t, `{"active":"clean","provider":"command","model":"echo"}`); r.Output != "from zee" || r.Profile != "zee" {
		t.Errorf("page shows %+v, want zee's answer: the window ran the test itself", r)
	}
	if want := (settings.Test{Active: "clean", Provider: "command", Model: "echo"}); len(got) != 1 || got[0] != want {
		t.Errorf("zee got %+v, want [%+v]", got, want)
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
	pins := map[string]string{"save_recordings": "true", "language": "tr", "provider": "groq", "model": "m"}
	st := state{Language: "en", Provider: "parakeet", Model: "x"}
	applyPins(&st, pins)
	if !st.SaveRecordings || st.Language != "tr" || st.Provider != "groq" || st.Model != "m" {
		t.Errorf("state = %+v, want the pinned values", st)
	}
	if st.Pinned["save_recordings"] != "-debug-transcribe" || st.Pinned["language"] != "-lang" || len(st.Pinned) != 4 {
		t.Errorf("Pinned = %v", st.Pinned)
	}
}

// TestApplyPinsHints: -no-hints (or -hints) pins the hints row with that flag.
func TestApplyPinsHints(t *testing.T) {
	pins := map[string]string{"hints": "-no-hints"}
	var st state
	applyPins(&st, pins)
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
	(&page{}).api().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/open-hints", nil))
	if w.Code != http.StatusNoContent {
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

func TestSetupHasNoModelConfiguration(t *testing.T) {
	ui := fakeZee(config.Settings{Device: "Test mic", Provider: "groq", Language: "tr", AutoPaste: true}, nil)
	ui.setup = setupStatus
	s := ui.current()
	if !s.Hotkey.Equal(hotkey.DefaultCombo()) || s.Hotkey.Label != "⌥Space" {
		t.Fatalf("initial shortcut = %+v, want Option + Space", s.Hotkey)
	}
	if s.Device != "Test mic" || !s.AutoPaste || len(s.Hotkeys) == 0 || s.AccessibilityPane == "" {
		t.Fatal("setup lost its dictation controls")
	}
	if s.Provider != "" || s.Language != "" || s.PostModel != "" ||
		len(s.Providers)+len(s.PostChoices)+len(s.Keys)+len(s.Commands)+len(s.Profiles) != 0 {
		t.Fatal("models, profiles and credentials belong in Settings")
	}
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/api/download", nil),
		httptest.NewRequest(http.MethodGet, "/api/permissions", nil),
		httptest.NewRequest(http.MethodPost, "/api/permissions/dismiss", nil),
		httptest.NewRequest(http.MethodGet, "/api/downloads", nil),
	} {
		rec := httptest.NewRecorder()
		ui.api().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("setup accepted %s: %d", req.URL, rec.Code)
		}
	}
}

func TestWindowShortcutRecorder(t *testing.T) {
	want := hotkey.Combo{Mods: []string{"ctrl", "option"}, Key: 40, Label: "⌃⌥K"}
	for _, setup := range []bool{true, false} {
		ui := fakeZee(config.Settings{}, nil)
		var pauses []bool
		ui.PauseShortcut = func(pause bool) error { pauses = append(pauses, pause); return nil }
		if setup {
			ui.setup = setupStatus
		}
		mux := ui.api()
		record := func() *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/shortcut", nil))
			return rec
		}
		ui.captureShortcut = func(<-chan struct{}) (hotkey.Combo, error) {
			return hotkey.Combo{}, hotkey.ErrCaptureCanceled
		}
		if rec := record(); rec.Code != http.StatusNoContent || rec.Body.Len() > 0 {
			t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
		}
		ui.captureShortcut = func(<-chan struct{}) (hotkey.Combo, error) { return want, nil }
		rec := record()
		var got hotkey.Combo
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || !got.Equal(want) || got.Label != want.Label {
			t.Fatalf("record: %d %s", rec.Code, rec.Body)
		}
		if setup && len(pauses) > 0 {
			t.Fatal("setup touched the global binding")
		}
		if !setup {
			if !slices.Equal(pauses, []bool{true, false, true, false}) {
				t.Fatal(pauses)
			}
			if !ui.Current().Hotkey.IsZero() {
				t.Fatal("recording saved the shortcut before confirmation")
			}
			code, body := ui.post(t, `{"hotkey":`+rec.Body.String()+`}`)
			if code != http.StatusOK || !ui.Current().Hotkey.Equal(want) {
				t.Fatalf("save: %d %s", code, body)
			}
		}
	}
}

func TestCleanupPickerLabel(t *testing.T) {
	if !posttranscribe.LocalAvailable() {
		t.Skip("local cleanup unavailable")
	}
	t.Setenv("ZEE_MODELS_DIR", t.TempDir())
	ui := fakeZee(config.Settings{}, nil)
	m, _ := localmodel.ByID(localmodel.IDGemma4E2B)
	for _, c := range ui.current().PostChoices {
		if c.Model == m.ID {
			if c.Label != m.Label+" · "+m.HumanSize() || strings.Contains(c.Note, m.HumanSize()) {
				t.Fatalf("unexpected picker entry %+v", c)
			}
			return
		}
	}
	t.Fatal("missing local model in Settings")
}

func TestSettingsAssets(t *testing.T) {
	h := (&page{}).api()
	for _, path := range []string{"/", "/nvidia.svg", "/openai.svg", "/telegram.svg", "/google.svg",
		"/deepgram.svg", "/elevenlabs.svg", "/groq.svg", "/mistral.svg"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("missing %s", path)
		}
	}
}

func TestSettingsCheckUpdate(t *testing.T) {
	calls := 0
	for name, p := range map[string]*page{
		"settings": {},
		"setup":    {setup: setupStatus},
		"update":   {update: func(string) settings.UpdateState { return settings.UpdateState{} }},
	} {
		p.CheckUpdate = func() { calls++ }
		h := p.api()
		before := calls
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/check-update", nil))
		if name == "settings" {
			if rec.Code != http.StatusNoContent || calls != before+1 {
				t.Fatalf("Settings did not open the updater once: %d", rec.Code)
			}
		} else if rec.Code < 400 || calls != before {
			t.Fatalf("%s exposed the Settings update action: %d", name, rec.Code)
		}
	}
}

func TestSetupWindow(t *testing.T) {
	handler := (&page{setup: setupStatus}).api()
	for _, path := range []string{"/setup.html?test", "/setup.js", "/permissions.js", "/picker.js", "/settings.css", "/icon.png", "/tile.svg"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("setup asset %s: %d", path, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/key?provider=groq", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatal("setup should not expose saved keys")
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/setup", strings.NewReader(`{"Op":"status"}`)))
	var result setup.Progress
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Mic != "granted" {
		t.Fatalf("setup status: %d %s", rec.Code, rec.Body)
	}
}

func TestSettingsEmptyLists(t *testing.T) {
	mics() // initialize the shared context before substituting a Mac with no inputs
	original := audioCtx
	audioCtx = &audio.FakeContext{}
	defer func() { audioCtx = original }()
	ui := fakeZee(config.Settings{PostTranscribe: config.PostTranscribe{
		Profiles: map[string]config.Profile{}, Commands: map[string]config.Command{},
	}}, nil)
	st := ui.current()
	if st.Devices == nil || len(st.Devices) != 0 || st.Profiles == nil || len(st.Profiles) > 0 {
		t.Fatal("Settings needs arrays even when there are no devices or profiles")
	}
}

func TestUpdateWindowAPI(t *testing.T) {
	p := page{update: func(op string) settings.UpdateState {
		if op != "status" {
			t.Fatalf("unexpected update operation %s", op)
		}
		return settings.UpdateState{Phase: "ready", Version: "v1.2.3"}
	}}
	h := p.api()
	for _, path := range []string{"/update.html", "/icon.png", "/settings.css"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != 200 || rec.Body.Len() == 0 {
			t.Fatalf("missing %s", path)
		}
	}
	for _, path := range []string{"/api/state", "/api/key?provider=groq"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("update window exposed %s", path)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/update/status", nil))
	var got settings.UpdateState
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Phase != "ready" || got.Version != "v1.2.3" {
		t.Fatalf("update status %d %s", rec.Code, rec.Body)
	}
	hidden := false
	p.hideUpdate = func() { hidden = true }
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/update/hide", nil))
	if !hidden || rec.Code != http.StatusNoContent {
		t.Fatalf("update hide %v, status %d", hidden, rec.Code)
	}
}

func TestSettingsPermissions(t *testing.T) {
	original := hasAccessibility
	defer func() { hasAccessibility = original }()
	hasAccessibility = func() bool {
		t.Error("checked Accessibility with Auto-paste pinned off")
		return true
	}
	ui := fakeZee(config.Settings{AutoPaste: true}, nil)
	ui.Pins = map[string]string{"auto_paste": "false"}
	if s := ui.current(); s.AccessibilityPane == "" || s.AutoPaste {
		t.Fatal("Settings must use the current pane name and effective Auto-paste setting")
	}
	var panel []bool
	ui.dragPanel = func(show bool) { panel = append(panel, show) }
	h := ui.api()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/permissions", nil))
	var access struct {
		Mic           string
		Accessibility bool
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &access) != nil || access.Mic == "" || access.Accessibility || len(panel) != 0 {
		t.Fatalf("permission status with Auto-paste off: %d %s panel=%v", rec.Code, rec.Body, panel)
	}
	for _, test := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/permissions.js", 200},
		{"POST", "/api/permissions/dismiss", 204},
		{"POST", "/api/permissions/record", 404},
		{"POST", "/api/permissions/finish", 404},
	} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(test.method, test.path, nil))
		if rec.Code != test.status {
			t.Errorf("%s %s: %d", test.method, test.path, rec.Code)
		}
	}
	if !slices.Equal(panel, []bool{false}) {
		t.Fatalf("panel=%v", panel)
	}
}

func TestPermissionButtons(t *testing.T) {
	originalAX, originalOpen, originalMic := hasAccessibility, openAccessibility, manageMicrophone
	defer func() { hasAccessibility, openAccessibility, manageMicrophone = originalAX, originalOpen, originalMic }()
	var calls []string
	var trusted bool
	hasAccessibility = func() bool { return trusted }
	openAccessibility = func() { calls = append(calls, "accessibility") }
	manageMicrophone = func() { calls = append(calls, "microphone") }
	ui := fakeZee(config.Settings{AutoPaste: true}, nil)
	ui.dragPanel = func(show bool) {
		if show {
			calls = append(calls, "show")
		} else {
			calls = append(calls, "hide")
		}
	}
	h := ui.api()
	for _, tc := range []struct {
		op               string
		trusted, bundled bool
		panel            string
	}{
		{"microphone", false, true, "hide"},
		{"accessibility", false, true, "show"},
		{"accessibility", true, true, "hide"},
		{"accessibility", false, false, "hide"},
	} {
		trusted, calls = tc.trusted, nil
		ui.bundlePermissions = tc.bundled
		if ui.current().AppBundle != tc.bundled {
			t.Fatal("permission guidance does not match launch context")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/permissions/"+tc.op, nil))
		if rec.Code != 204 || !slices.Equal(calls, []string{tc.panel, tc.op}) {
			t.Errorf("%s trusted=%t status=%d calls=%v", tc.op, trusted, rec.Code, calls)
		}
	}
}

func TestTinyASRPicker(t *testing.T) {
	if m, ok := localmodel.ByID(localmodel.IDTinyASR); !ok || !localmodel.Present(m) {
		if os.Getenv("ZEE_REQUIRE_TINYASR") == "1" {
			t.Fatal("required TinyASR download unavailable")
		}
		t.Skip("requires TinyASR assets")
	}
	ui := fakeZee(config.Settings{Provider: "parakeet", Model: "parakeet-110m-en", Language: "en"}, nil)
	st := ui.current()
	if len(st.Providers) == 0 || st.Providers[0].Models[0].ID != "parakeet-110m-en" {
		t.Fatal("Parakeet must lead the list")
	}
	found := 0
	for _, p := range st.Providers {
		if p.Name != "tinyasr" {
			continue
		}
		found++
		if p.Group != "Local" || len(p.Models) != 1 {
			t.Fatalf("TinyASR provider %+v", p)
		}
		m := p.Models[0]
		if m.ID != "tinyasr" || m.Size != "" || len(m.Languages) != 3 || m.Languages[0].Code != "" || m.Languages[1].Code != "en" || m.Languages[2].Code != "tr" {
			t.Fatalf("TinyASR model %+v", m)
		}
	}
	if found != 1 {
		t.Fatalf("expected one local TinyASR entry, got %d", found)
	}
	for _, step := range []struct{ edit, lang string }{
		{`{"provider":"tinyasr","model":"tinyasr"}`, ""},
		{`{"language":"tr"}`, "tr"},
		{`{"provider":"parakeet","model":"parakeet-110m-en"}`, "en"},
		{`{"provider":"tinyasr","model":"tinyasr"}`, "tr"},
		{`{"language":""}`, ""},
	} {
		code, body := ui.post(t, step.edit)
		var shown state
		if err := json.Unmarshal([]byte(body), &shown); code != 200 || err != nil || shown.Language != step.lang {
			t.Fatalf("%s: %d language %q, %v", step.edit, code, shown.Language, err)
		}
	}
}

// An explicit opt-in runs the Settings download against the pinned release.
// The normal test suite never fetches weights.
func TestTinyASRDownload(t *testing.T) {
	if os.Getenv("ZEE_FETCH_TINYASR") != "1" || os.Getenv("ZEE_MODELS_DIR") == "" {
		t.Skip("set ZEE_FETCH_TINYASR and a test model directory")
	}
	m, ok := localmodel.ByID(localmodel.IDTinyASR)
	if !ok {
		t.Fatal("TinyASR not compiled in")
	}
	ui := fakeZee(config.Settings{Provider: "parakeet", Model: localmodel.ID110mEN}, nil)
	w := httptest.NewRecorder()
	ui.api().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/download", strings.NewReader(`{"id":"tinyasr"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("download: %d", w.Code)
	}
	// Observe only the job started by the endpoint. Calling Download here
	// could start a second transfer and hide a broken UI handler.
	deadline := time.Now().Add(2 * time.Minute)
	for {
		status, running := localmodel.Downloads()[m.ID]
		if !running {
			break
		}
		if status.Err != nil {
			t.Fatal(status.Err)
		}
		if time.Now().After(deadline) {
			localmodel.Stop(m.ID)
			t.Fatal("TinyASR download timed out")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !localmodel.Present(m) || ui.current().Provider != "parakeet" {
		t.Fatal("download failed or changed selection")
	}
}

func TestTinyASRDownloadOffer(t *testing.T) {
	m, ok := localmodel.ByID(localmodel.IDTinyASR)
	if !ok {
		t.Skip("requires TinyASR build")
	}
	t.Setenv("ZEE_MODELS_DIR", t.TempDir())
	ui := fakeZee(config.Settings{Provider: "parakeet", Model: localmodel.ID110mEN}, nil)
	for _, p := range ui.current().Providers {
		if p.Name != m.Engine {
			continue
		}
		if len(p.Models) != 1 || p.Models[0].Size != m.HumanSize() || p.Models[0].Partial != 0 {
			t.Fatal("expected one full optional download")
		}
		return
	}
	t.Fatal("missing TinyASR download")
}
