package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"zee/hotkey"
	"zee/log"
)

// Hotkey is the saved push-to-talk combination. Key is the platform-native
// keycode; an empty Hotkey (no Mods) means "use the built-in default"
// (hotkey.Combo.OrDefault resolves that).
type Settings struct {
	// Note is the warning save writes at the top of config.json (JSON has no
	// comments); its value is ignored when the file is read.
	Note     string `json:"_note"`
	Language string `json:"language"`
	// TinyASR starts in Auto independently of the global English preference.
	TinyASRLanguage string       `json:"tinyasr_language,omitempty"`
	Device          string       `json:"device"`
	Provider        string       `json:"provider"`
	Model           string       `json:"model"`
	Hotkey          hotkey.Combo `json:"hotkey"`
	AutoPaste       bool         `json:"auto_paste"`
	AutoStart       bool         `json:"auto_start"`
	// TailWaitMs keeps the mic open this many ms after the hotkey is released so
	// a fast keyup doesn't clip the last word. 0 disables the wait.
	TailWaitMs int `json:"tail_wait_ms"`
	// SaveRecordings keeps each clip's audio and transcript under the log
	// directory's recordings/, as the -debug-transcribe flag does.
	SaveRecordings bool `json:"save_recordings"`
	// PostTranscribe rewrites each transcript with an LLM before it is pasted
	// (see the posttranscribe package). Off unless Active names a profile.
	PostTranscribe PostTranscribe `json:"post_transcribe"`
}

// LanguageFor keeps the other providers' saved language when switching models.
func (s Settings) LanguageFor(provider string) string {
	if provider == "tinyasr" {
		return s.TinyASRLanguage
	}
	return s.Language
}

// PostTranscribe is the post_transcribe block of config.json. Active picks a
// profile by name from Profiles; "" is off.
type PostTranscribe struct {
	Active   string `json:"active"`             // a profile name, "auto" (picked per app), or "" (off)
	Provider string `json:"provider,omitempty"` // "groq" (the default), "openai", "local" or "command"
	Model    string `json:"model,omitempty"`    // "" = the provider's default; a Commands name for "command"
	// Commands are the programs the "command" provider can run, by name. No
	// omitempty, as Profiles: deleting every command must not seed them again.
	Commands map[string]Command `json:"commands"`
	// Profiles has no omitempty: an empty map is the user deleting every
	// profile, and must not read back as absent (which seeds the defaults).
	Profiles map[string]Profile `json:"profiles"`
	// Prompts and Colors are the earlier form (name → instruction, name →
	// colour); posttranscribe.Normalize folds them into Profiles once.
	Prompts map[string]string `json:"prompts,omitempty"`
	Colors  map[string]string `json:"colors,omitempty"`
}

// Command is a program the rewrite runs: Argv with "{{prompt}}" replaced by
// the profile's prompt, the transcript on stdin, the rewrite read from stdout.
type Command struct {
	Argv     []string `json:"argv"`
	TimeoutS int      `json:"timeout_s,omitempty"` // 0 = posttranscribe.DefaultCommandTimeout
}

// Profile is one post-transcribe profile: the whole system prompt, a template
// (see posttranscribe.Vars), plus its tray tooltip and overlay tag colour.
type Profile struct {
	Prompt      string `json:"prompt"`
	Description string `json:"description,omitempty"`
	// Color is "#RRGGBB". zee fills one in the first time the profile is used,
	// so it stays the same from then on.
	Color string `json:"color,omitempty"`
	// Applications are words that pick this profile in Auto mode: one found
	// in the focused app's name or bundle ID, ignoring case.
	Applications []string `json:"applications,omitempty"`
}

const settingsFile = "config.json"

// defaultTailWaitMs is the default mic tail-wait after hotkey release (ms):
// long enough to catch the last word on a fast keyup, short enough not to feel
// like lag before inference. History: halved to 50 for felt latency (release →
// text, see log.ReleaseToText), reverted to 100 when recordings seemed clipped
// — but that clipping matched the whisper no_timestamps tail-drop bug (see
// CHANGELOG), so with that fixed, 50 is back on trial. See Settings.TailWaitMs.
const defaultTailWaitMs = 50

var (
	mu      sync.Mutex
	saveMu  sync.Mutex // serializes config.json writes; taken before mu, never inside it
	current Settings
	// loadFailed is set while config.json is there but did not read or parse
	// at startup: the live settings are the defaults standing in for it, and
	// Update and Save do not save, so no change made meanwhile writes them
	// over the user's file. A good Load clears it.
	loadFailed bool
	dir        string
	defaults   = Settings{
		Language:   "en",
		AutoPaste:  true,
		TailWaitMs: defaultTailWaitMs,
	}
)

// dirMu guards dir on its own lock (not mu): Load runs under mu and calls
// Dir() via settingsPath(), so sharing mu would deadlock.
var dirMu sync.Mutex

func SetDir(d string) {
	dirMu.Lock()
	dir = d
	dirMu.Unlock()
}

func Dir() string {
	dirMu.Lock()
	defer dirMu.Unlock()
	if dir == "" {
		dir = resolveDir()
	}
	return dir
}

func resolveDir() string {
	// ZEE_CONFIG_DIR overrides the location entirely (integration tests seed a
	// credentials.json / config.json there; mirrors ZEE_MODELS_DIR, ZEE_LOG_PATH).
	if d := os.Getenv("ZEE_CONFIG_DIR"); d != "" {
		return d
	}
	// macOS dev builds keep all state next to the binary (<exe dir>/.zee) so a
	// working copy is fully self-contained and never collides with the installed
	// app's per-user config. Mirrors localmodel.Dir()'s dev/app split. The
	// installed .app falls through to the OS-standard per-user location below.
	// Darwin-only: IsAppBundle can never be true elsewhere, and a packaged
	// Linux binary in /usr/local/bin must not try to write /usr/local/bin/.zee.
	if runtime.GOOS == "darwin" && !IsAppBundle() {
		if exe, err := os.Executable(); err == nil {
			return filepath.Join(filepath.Dir(exe), ".zee")
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "zee")
	case "windows":
		if v := os.Getenv("LOCALAPPDATA"); v != "" {
			return filepath.Join(v, "zee")
		}
		return filepath.Join(home, "AppData", "Local", "zee")
	default:
		xdg := os.Getenv("XDG_CONFIG_HOME")
		if xdg == "" {
			xdg = filepath.Join(home, ".config")
		}
		return filepath.Join(xdg, "zee")
	}
}

func settingsPath() string {
	return filepath.Join(Dir(), settingsFile)
}

// SettingsPath is the on-disk config.json path, for messages that name the
// file.
func SettingsPath() string { return settingsPath() }

// AppBundlePath returns the <...>.app directory containing this executable and
// whether it is one at all. It owns the single ".app/Contents/MacOS/" marker in
// the codebase — setup (relaunching the installed app) and update (swapping the
// bundle) both ask here rather than re-deriving it.
func AppBundlePath() (string, bool) {
	exe, err := os.Executable()
	if err != nil {
		return "", false
	}
	const marker = ".app/Contents/MacOS/"
	i := strings.Index(exe, marker)
	if i < 0 {
		return "", false
	}
	return exe[:i+len(".app")], true
}

// IsAppBundle reports whether this binary is the installed Zee.app rather than a
// local dev build, keyed off the executable path (not cwd). It's the single
// "am I the installed app?" signal — used to pick app-vs-dev locations
// consistently (login-item plist, local models dir).
func IsAppBundle() bool {
	_, ok := AppBundlePath()
	return ok
}

// Load reads config.json into the live settings. A missing file is the
// defaults. A file that does not parse also leaves the defaults live, and is
// returned as an error, and no save writes them over the user's file until
// a Load succeeds (the next start).
func Load() error {
	mu.Lock()
	defer mu.Unlock()
	current = defaults
	loadFailed = false

	data, err := os.ReadFile(settingsPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		loadFailed = true
		return err
	}

	// Unmarshal into a defaults-seeded copy so fields absent from the file keep
	// their defaults, while fields present in the file win. This distinguishes
	// "language not set" (→ default "en") from an explicit "language":""
	// (Auto-detect), which must persist.
	s := defaults
	if err := json.Unmarshal(data, &s); err != nil {
		loadFailed = true
		return fmt.Errorf("invalid config.json, using defaults: %w", err)
	}
	if s.Provider == "tinyasr" && s.Model == "tinyasr-tr" {
		s.Model, s.TinyASRLanguage = "tinyasr", "tr"
	}
	current = s
	return nil
}

func Get() Settings {
	mu.Lock()
	s := current
	mu.Unlock()
	return s
}

func Update(fn func(*Settings)) {
	mu.Lock()
	fn(&current)
	failed := loadFailed
	mu.Unlock()

	if failed {
		log.Warn("settings: config.json did not parse, not saving over it (fix it and restart zee)")
		return
	}
	// One save at a time, each of the settings as they are now: two Updates
	// that saved their own copies could write the older one last.
	saveMu.Lock()
	defer saveMu.Unlock()
	mu.Lock()
	s := current
	mu.Unlock()
	if err := save(s); err != nil {
		log.Warnf("settings: %v", err)
	}
}

// errNotLoaded is Save's error while config.json did not load at start.
var errNotLoaded = errors.New("config.json did not load when zee started, so it is not saved over: fix it and restart zee")

// Save makes s the live settings and writes config.json, and reports why
// the file was not written: it did not load at start (see Load), or the
// write failed. zee saves each change from the settings window this way, as
// one write.
func Save(s Settings) error {
	mu.Lock()
	current = s
	failed := loadFailed
	mu.Unlock()
	if failed {
		return errNotLoaded
	}
	saveMu.Lock()
	defer saveMu.Unlock()
	mu.Lock()
	s = current
	mu.Unlock()
	return save(s)
}

// fileNote is the warning at the top of config.json: the file is zee's own
// state, and a hand edit is lost when zee next saves over it (an accepted
// risk; see CLAUDE.md).
const fileNote = "zee's own settings, written by the Setup and Settings windows. Not designed for editing by hand: zee reads it only at start, and its next save writes over your edit. Use at your own risk."

func save(s Settings) error {
	s.Note = fileNote
	d := Dir()
	if err := os.MkdirAll(d, 0755); err != nil {
		return fmt.Errorf("create dir: %w", err)
	}

	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	data = append(data, '\n')

	return WritePrivate(settingsPath(), data)
}

// WritePrivate atomically replaces a settings file with owner-only access.
func WritePrivate(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.json")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	tmpPath := tmp.Name()

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("write temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("close temp: %w", err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}
