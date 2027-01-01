//go:build integration

package test_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode"

	"zee/clipboard"
	"zee/localmodel"
)

var testBinary string

func TestMain(m *testing.M) {
	testBinary = os.Getenv("ZEE_TEST_BIN")
	if testBinary == "" {
		fmt.Fprintln(os.Stderr, "ZEE_TEST_BIN not set; run: make test-integration")
		os.Exit(1)
	}

	silencePath := filepath.Join("data", "silence.wav")
	if err := generateSilenceWAV(silencePath, 16000, 1.0); err != nil {
		fmt.Fprintf(os.Stderr, "failed to generate silence.wav: %v\n", err)
		os.Exit(1)
	}
	defer os.Remove(silencePath)

	os.Exit(m.Run())
}

func generateSilenceWAV(path string, sampleRate int, durationS float64) error {
	const headerSize = 44
	numSamples := int(float64(sampleRate) * durationS)
	dataSize := numSamples * 2

	buf := make([]byte, headerSize+dataSize)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(headerSize-8+dataSize))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(buf[22:24], 1) // mono
	binary.LittleEndian.PutUint32(buf[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(buf[28:32], uint32(sampleRate*2))
	binary.LittleEndian.PutUint16(buf[32:34], 2)  // block align
	binary.LittleEndian.PutUint16(buf[34:36], 16) // bits per sample
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataSize))

	return os.WriteFile(path, buf, 0644)
}

func cmds(parts ...string) string {
	return strings.Join(parts, "\n") + "\n"
}

// seedCredentials writes a per-run credentials.json into a fresh config dir for
// any *_API_KEY present in env (later entries win, matching how opts.env is
// appended after os.Environ), and returns that dir for ZEE_CONFIG_DIR. The app
// no longer reads keys from the environment, so this bridges optional local keys to
// the subprocess while isolating each run's config.
func seedCredentials(t *testing.T, env []string) string {
	t.Helper()
	envToProvider := map[string]string{
		"GROQ_API_KEY":       "groq",
		"DEEPGRAM_API_KEY":   "deepgram",
		"OPENAI_API_KEY":     "openai",
		"MISTRAL_API_KEY":    "mistral",
		"ELEVENLABS_API_KEY": "elevenlabs",
	}
	creds := map[string]string{}
	for _, kv := range env {
		i := strings.IndexByte(kv, '=')
		if i < 0 {
			continue
		}
		p, ok := envToProvider[kv[:i]]
		if !ok {
			continue
		}
		if v := kv[i+1:]; v != "" {
			creds[p] = v
		} else {
			delete(creds, p)
		}
	}
	dir := t.TempDir()
	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		t.Fatalf("marshal credentials: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "credentials.json"), data, 0600); err != nil {
		t.Fatalf("seed credentials: %v", err)
	}
	return dir
}

type runOpts struct {
	env     []string // extra KEY=VALUE pairs
	wantErr bool     // expect non-zero exit
}

func runZee(t *testing.T, stdin string, args ...string) (logDir string) {
	t.Helper()
	return runZeeOpts(t, stdin, runOpts{}, args...)
}

func runZeeOpts(t *testing.T, stdin string, opts runOpts, args ...string) (logDir string) {
	t.Helper()
	logDir, _ = runZeeDirs(t, stdin, opts, args...)
	return logDir
}

// runZeeDirs also returns the run's isolated config dir, for tests that assert
// on config-side artifacts (samples/, credentials.json, config.json).
func runZeeDirs(t *testing.T, stdin string, opts runOpts, args ...string) (logDir, cfgDir string) {
	t.Helper()
	logDir = t.TempDir()
	cmdArgs := append([]string{"-logpath", logDir, "-debug-transcribe"}, args...)

	cmd := exec.Command(testBinary, cmdArgs...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = append(os.Environ(), opts.env...)
	// Keys come from credentials.json now, not the environment. Bridge any
	// *_API_KEY in the effective env into a fresh per-run credentials.json (also
	// isolating config), so local keys and the "empty key" overrides still
	// reach the subprocess with identical provider-resolution behavior.
	cfgDir = seedCredentials(t, cmd.Env)
	cmd.Env = append(cmd.Env, "ZEE_CONFIG_DIR="+cfgDir)

	out, err := cmd.CombinedOutput()
	// If the test later fails an assertion, the evidence (zee's own output and
	// the diagnostics log) would vanish with the temp dir — dump both so a CI
	// failure log is enough to diagnose what actually happened.
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		t.Logf("zee args: %q", cmdArgs)
		t.Logf("zee combined output:\n%s", out)
		for _, f := range []string{"diagnostics_log.txt", "transcribe_log.txt"} {
			if data, err := os.ReadFile(filepath.Join(logDir, f)); err == nil {
				t.Logf("%s:\n%s", f, data)
			} else {
				t.Logf("%s: %v", f, err)
			}
		}
	})
	if opts.wantErr {
		if err == nil {
			t.Fatalf("expected zee to exit with error, but it succeeded\noutput: %s", out)
		}
		return logDir, cfgDir
	}
	if err != nil {
		t.Fatalf("zee exited with error: %v\noutput: %s", err, out)
	}
	return logDir, cfgDir
}

func readLog(t *testing.T, logDir, filename string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(logDir, filename))
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatalf("failed to read %s: %v", filename, err)
	}
	return string(data)
}

func requireTranscription(t *testing.T, logDir string) string {
	t.Helper()
	text := readLog(t, logDir, "transcribe_log.txt")
	if strings.TrimSpace(text) == "" {
		t.Fatal("transcribe_log.txt is empty, expected transcribed words")
	}
	return text
}

func requireGroqKey(t *testing.T) {
	t.Helper()
	if os.Getenv("GROQ_API_KEY") == "" {
		t.Skip("GROQ_API_KEY not set")
	}
}

func requireDeepgramKey(t *testing.T) {
	t.Helper()
	if os.Getenv("DEEPGRAM_API_KEY") == "" {
		t.Skip("DEEPGRAM_API_KEY not set")
	}
}

// --- Batch tests ---

// Provider is pinned explicitly on every test. -provider must precede the
// positional wav: Go's flag.Parse stops at the first non-flag arg, so a flag
// placed after "data/short.wav" is silently ignored — which used to let every
// "batch" test fall through to auto-selected Deepgram (first available cloud
// provider), so a bad Deepgram key failed tests named for Groq.
func TestBatchWords(t *testing.T) {
	requireGroqKey(t)
	logDir := runZee(t, cmds("KEYDOWN", "KEYUP", "WAIT", "QUIT"), "-provider", "groq", "-test", "data/short.wav")
	requireTranscription(t, logDir)
}

func TestBatchConnReuse(t *testing.T) {
	requireGroqKey(t)
	logDir := runZee(t, cmds("KEYDOWN", "KEYUP", "WAIT", "KEYDOWN", "KEYUP", "WAIT", "QUIT"),
		"-provider", "groq", "-test", "data/short.wav")
	diag := readLog(t, logDir, "diagnostics_log.txt")
	if strings.Count(diag, "transcription") < 2 {
		t.Error("expected 2 transcription entries in diagnostics")
	}
	if !strings.Contains(diag, "conn=reused") {
		t.Log("warning: expected conn=reused in diagnostics (server may have closed idle connection)")
	}
}

func TestBatchNoVoice(t *testing.T) {
	requireGroqKey(t)
	_ = runZee(t, cmds("KEYDOWN", "SLEEP 1500", "KEYUP", "WAIT", "QUIT"), "-provider", "groq", "-test", "data/silence.wav")
}

func TestBatchEarlyKeyup(t *testing.T) {
	requireGroqKey(t)
	logDir := runZee(t, cmds("KEYDOWN", "SLEEP 500", "KEYUP", "WAIT", "QUIT"), "-provider", "groq", "-test", "data/short.wav")
	_ = readLog(t, logDir, "diagnostics_log.txt")
}

// --- Stream tests ---

func TestStreamWords(t *testing.T) {
	requireDeepgramKey(t)
	logDir := runZee(t, cmds("KEYDOWN", "WAIT_AUDIO_DONE", "SLEEP 300", "KEYUP", "WAIT", "QUIT"),
		"-provider", "deepgram", "-test", "data/short.wav")
	requireTranscription(t, logDir)
}

func TestStreamMetrics(t *testing.T) {
	requireDeepgramKey(t)
	logDir := runZee(t, cmds("KEYDOWN", "WAIT_AUDIO_DONE", "SLEEP 300", "KEYUP", "WAIT", "QUIT"),
		"-provider", "deepgram", "-test", "data/short.wav")
	diag := readLog(t, logDir, "diagnostics_log.txt")
	if !strings.Contains(diag, "stream_transcription") {
		t.Error("expected stream_transcription in diagnostics")
	}
	if !strings.Contains(diag, "connect_ms") {
		t.Error("expected connect_ms in stream metrics")
	}
}

func TestStreamKeyupAtBoundary(t *testing.T) {
	requireDeepgramKey(t)
	logDir := runZee(t, cmds("KEYDOWN", "WAIT_AUDIO_DONE", "KEYUP", "WAIT", "QUIT"),
		"-provider", "deepgram", "-test", "data/short.wav")
	_ = readLog(t, logDir, "diagnostics_log.txt")
}

// --- Failure recovery: a failed transcription must auto-save the recording ---

// requireSavedSample returns the single auto-saved sample under <cfg>/samples
// and its parsed info.json. Fail the batch request or stream connection
// locally while keeping the real recording and session code in the test.
func requireSavedSample(t *testing.T, cfgDir string) (dir string, info map[string]string) {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(cfgDir, "samples", "*", "info.json"))
	if len(matches) != 1 {
		t.Fatalf("expected exactly 1 auto-saved sample under %s/samples, found %d", cfgDir, len(matches))
	}
	data, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read info.json: %v", err)
	}
	if err := json.Unmarshal(data, &info); err != nil {
		t.Fatalf("parse info.json: %v", err)
	}
	return filepath.Dir(matches[0]), info
}

func TestBatchFailureAutoSavesSample(t *testing.T) {
	_, cfgDir := runZeeDirs(t, cmds("KEYDOWN", "KEYUP", "WAIT", "QUIT"),
		runOpts{env: []string{"ZEE_FAKE_TEXT=", "ZEE_FAKE_ERROR=provider", "ZEE_FAKE_STREAM=0"}},
		"-format", "mp3@16", "-test", "data/short.wav")
	dir, info := requireSavedSample(t, cfgDir)
	if !strings.Contains(info["error"], "fake provider failure") {
		t.Fatalf("expected simulated batch failure, got %q", info["error"])
	}
	if info["format"] != "mp3" {
		t.Fatalf("format = %q, want mp3 (encoded batch audio)", info["format"])
	}
	audio := filepath.Join(dir, "audio.mp3")
	if st, err := os.Stat(audio); err != nil || st.Size() == 0 {
		t.Errorf("saved audio missing or empty (%s): %v", audio, err)
	}
}

func TestStreamFailureAutoSavesSample(t *testing.T) {
	// A failed dial must still retain the dictation audio as WAV.
	_, cfgDir := runZeeDirs(t, cmds("KEYDOWN", "WAIT_AUDIO_DONE", "SLEEP 300", "KEYUP", "WAIT", "QUIT"),
		runOpts{env: []string{"ZEE_FAKE_TEXT=", "ZEE_FAKE_ERROR=provider", "ZEE_FAKE_STREAM=1"}},
		"-test", "data/short.wav")
	dir, info := requireSavedSample(t, cfgDir)
	if !strings.Contains(info["error"], "fake provider failure") {
		t.Fatalf("expected simulated connection failure, got %q", info["error"])
	}
	if info["format"] != "wav" {
		t.Errorf("format = %q, want wav (retained stream PCM)", info["format"])
	}
	if st, err := os.Stat(filepath.Join(dir, "audio.wav")); err != nil || st.Size() <= 44 {
		t.Errorf("saved audio.wav missing or no PCM beyond the header: %v", err)
	}
}

// --- Clipboard tests ---

func TestCopyTranscript(t *testing.T) {
	const text = "hello world"
	t.Setenv("ZEE_FAKE_TEXT", text)
	// An empty clipboard schedules no restore, even if the process exits slowly.
	seedClipboard(t, "")
	logDir := runZee(t, cmds("KEYDOWN", "KEYUP", "WAIT", "QUIT"), "-test", "data/short.wav")
	if !strings.Contains(requireTranscription(t, logDir), text) {
		t.Fatal("missing simulated transcript")
	}
	requireClipboard(t, text)
}

func seedClipboard(t *testing.T, initial string) {
	t.Helper()
	// Exercise copy and restore even on runners without Accessibility.
	// Never send Cmd+V to the developer's focused app.
	t.Setenv("ZEE_TEST_COPY_ONLY", "1")
	prev, err := clipboard.Read()
	if err != nil {
		t.Skip("clipboard not available")
	}
	if err := clipboard.Copy(initial); err != nil {
		t.Skip("clipboard not available")
	}
	t.Cleanup(func() { clipboard.Copy(prev) })
}

func requireClipboard(t *testing.T, want string) {
	t.Helper()
	got, err := clipboard.Read()
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Error("unexpected clipboard contents")
	}
}

func TestClipboardRestore(t *testing.T) {
	t.Setenv("ZEE_FAKE_TEXT", "hello world")
	const sentinel = "before dictation"
	seedClipboard(t, sentinel)
	logDir := runZee(t, cmds("KEYDOWN", "KEYUP", "WAIT", "SLEEP 1200", "QUIT"), "-test", "data/short.wav")
	if !strings.Contains(readLog(t, logDir, "diagnostics_log.txt"), "paste_copy_ms") {
		t.Fatal("no clipboard copy before restore")
	}
	requireClipboard(t, sentinel)
}

// --- Silence detection tests (no API key needed) ---

// silenceWarnSleep must exceed silenceWarnEvery (8s) in silence.go
const silenceWarnSleep = "SLEEP 9000"

func TestNoVoiceWarningBatch(t *testing.T) {
	logDir := runZeeOpts(t, cmds("KEYDOWN", silenceWarnSleep, "KEYUP", "WAIT", "QUIT"),
		runOpts{env: []string{"ZEE_FAKE_TEXT=hello", "GROQ_API_KEY=", "DEEPGRAM_API_KEY="}},
		"-test", "data/silence.wav")
	diag := readLog(t, logDir, "diagnostics_log.txt")
	if !strings.Contains(diag, "no_voice_warning") {
		t.Errorf("expected 'no_voice_warning' in diagnostics, got: %q", diag)
	}
}

func TestNoVoiceWarningStream(t *testing.T) {
	logDir := runZeeOpts(t, cmds("KEYDOWN", silenceWarnSleep, "KEYUP", "WAIT", "QUIT"),
		runOpts{env: []string{"ZEE_FAKE_TEXT=hello", "ZEE_FAKE_STREAM=1", "GROQ_API_KEY=", "DEEPGRAM_API_KEY="}},
		"-test", "data/silence.wav")
	diag := readLog(t, logDir, "diagnostics_log.txt")
	if !strings.Contains(diag, "no_voice_warning") {
		t.Errorf("expected 'no_voice_warning' in diagnostics, got: %q", diag)
	}
}

// --- Fake transcriber tests (no API key needed) ---

func TestFakeTranscriberWords(t *testing.T) {
	logDir := runZeeOpts(t, cmds("KEYDOWN", "KEYUP", "WAIT", "QUIT"),
		runOpts{env: []string{"ZEE_FAKE_TEXT=hello world", "GROQ_API_KEY=", "DEEPGRAM_API_KEY="}},
		"-test", "data/short.wav")
	text := readLog(t, logDir, "transcribe_log.txt")
	if !strings.Contains(text, "hello world") {
		t.Errorf("expected 'hello world' in transcribe log, got: %q", text)
	}
}

func TestFakeTranscriberError(t *testing.T) {
	logDir := runZeeOpts(t, cmds("KEYDOWN", "KEYUP", "WAIT", "QUIT"),
		runOpts{env: []string{"ZEE_FAKE_TEXT=test", "ZEE_FAKE_ERROR=1", "GROQ_API_KEY=", "DEEPGRAM_API_KEY="}},
		"-test", "data/short.wav")
	diag := readLog(t, logDir, "diagnostics_log.txt")
	if !strings.Contains(diag, "fake transcriber error") {
		t.Errorf("expected 'fake transcriber error' in diagnostics, got: %q", diag)
	}
}

func TestClipboardRestoreOnError(t *testing.T) {
	const sentinel = "before dictation"
	seedClipboard(t, sentinel)
	_ = runZeeOpts(t, cmds("KEYDOWN", "KEYUP", "WAIT", "SLEEP 1200", "QUIT"),
		runOpts{env: []string{"ZEE_FAKE_TEXT=test", "ZEE_FAKE_ERROR=1", "GROQ_API_KEY=", "DEEPGRAM_API_KEY="}},
		"-test", "data/short.wav")

	requireClipboard(t, sentinel)
}

// --- Local model (Parakeet) tests ---
//
// End-to-end check that the on-device models transcribe their own languages:
// the default English 110m, and the multilingual v3 across English, French and
// Russian (auto-detect). Audio fixtures are committed WAVs synthesized with
// macOS `say` so the expected transcript is known. Each case self-skips when
// its gguf isn't downloaded (run `make download-models`), so the suite stays
// green on machines/CI without the local models.

// localModelsDir is the dev gguf location relative to the test working dir
// (<repo>/test): models live at <repo>/models/local/<Version>.
func localModelsDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "models", "local", localmodel.Version))
	if err != nil {
		t.Fatalf("resolve models dir: %v", err)
	}
	return dir
}

// localModel resolves a model the tests name directly and reports whether it is
// usable here, skipping when its weights aren't downloaded.
//
// It rejects a retired ID outright instead of following the migration. `ByID`
// deliberately maps retired IDs to their successor so an old config.json still
// works, but that is wrong for a test: a stale ID would silently resolve to a
// *different* model of a *different* engine, and pairing those weights with the
// engine the test names produces a nonsense combination whose failure mode is
// environment-dependent (a clean load error locally; an 8-minute silent hang on
// CI, which is how this was found). Naming the successor is the caller's job.
func localModel(t *testing.T, modelID string) (localmodel.Model, string) {
	t.Helper()
	m, ok := localmodel.ByID(modelID)
	if !ok {
		t.Fatalf("unknown local model %q", modelID)
	}
	if m.ID != modelID {
		t.Fatalf("model %q is retired (now %q) — name the successor explicitly", modelID, m.ID)
	}
	modelsDir := localModelsDir(t)
	if fi, err := os.Stat(filepath.Join(modelsDir, m.Filename)); err != nil || fi.Size() != m.SizeBytes {
		t.Skipf("model %q not downloaded (run: make download-models)", modelID)
	}
	return m, modelsDir
}

// transcribeFiles runs `zee -transcribe` over one or more files in a SINGLE
// process (the model is loaded once and reused across files) and returns the
// per-file transcripts — one per stdout line, in input order. Skips if the
// model's gguf isn't present.
//
// The provider comes from the model's own engine, never a literal: the two must
// agree, and hardcoding one lets a model move engines without the test noticing.
func transcribeFiles(t *testing.T, modelID, lang string, files ...string) []string {
	t.Helper()
	m, modelsDir := localModel(t, modelID)

	// Flags must precede the positional files: Go's flag parser stops at the
	// first non-flag arg, so -transcribe and the files come last.
	args := append([]string{"-logpath", t.TempDir(), "-provider", m.Engine,
		"-model", modelID, "-lang", lang, "-transcribe"}, files...)
	cmd := exec.Command(testBinary, args...)
	cmd.Env = append(os.Environ(), "ZEE_MODELS_DIR="+modelsDir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	start := time.Now()
	if err := cmd.Run(); err != nil {
		t.Fatalf("transcribe %v failed: %v\nstderr: %s", files, err, stderr.String())
	}
	t.Logf("%s: %d file(s) in %s", modelID, len(files), time.Since(start).Round(time.Millisecond))

	lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
	if len(lines) != len(files) {
		t.Fatalf("expected %d transcripts, got %d:\n%s", len(files), len(lines), stdout.String())
	}
	return lines
}

// assertTranscript checks the transcript matches the expected text by normalized
// token overlap (TTS+ASR drifts slightly, so we don't require an exact match).
func assertTranscript(t *testing.T, got, want string) {
	t.Helper()
	g, w := normalizeText(got), normalizeText(want)
	if o := tokenOverlap(g, w); o < 0.8 {
		t.Errorf("token overlap %.2f below 0.8\n got:  %q\n want: %q", o, g, w)
	}
}

// normalizeText lowercases and collapses everything but letters/digits to single
// spaces, so punctuation and casing don't fail the comparison.
func normalizeText(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(r)
		} else {
			b.WriteRune(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// tokenOverlap is the fraction of want's tokens present in got (multiset). TTS+
// ASR can drift slightly, so we assert a high overlap rather than exact match.
func tokenOverlap(got, want string) float64 {
	w := strings.Fields(want)
	if len(w) == 0 {
		return 0
	}
	have := map[string]int{}
	for _, tok := range strings.Fields(got) {
		have[tok]++
	}
	hits := 0
	for _, tok := range w {
		if have[tok] > 0 {
			have[tok]--
			hits++
		}
	}
	return float64(hits) / float64(len(w))
}

// An obsolete command must never fall through to starting the tray.
func TestRemovedSubcommands(t *testing.T) {
	t.Setenv("ZEE_CONFIG_DIR", t.TempDir())
	t.Setenv("ZEE_LOG_PATH", t.TempDir())
	for _, arg := range []string{"setup", "-setup", "update", "doctor"} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		cmd := exec.CommandContext(ctx, testBinary, arg)
		out, err := cmd.CombinedOutput()
		cancel()
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 2 {
			t.Errorf("%s: expected usage error, got %v %s", arg, err, out)
		}
	}
}

func TestMissingTinyASRStopsBeforeAutoSelection(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"provider":"tinyasr","model":"tinyasr"}`), 0600); err != nil {
		t.Fatal(err)
	}
	// New would select this fake on fallback, without contacting a network service.
	t.Setenv("ZEE_FAKE_TEXT", "wrong provider")
	t.Setenv("ZEE_CONFIG_DIR", dir)
	t.Setenv("ZEE_MODELS_DIR", t.TempDir())
	t.Setenv("ZEE_LOG_PATH", t.TempDir())
	t.Setenv("ZEE_NO_DIALOGS", "1")
	cmd := exec.Command(testBinary, "-transcribe", "data/en.wav")
	out, err := cmd.CombinedOutput()
	want := "TinyASR is unavailable"
	if _, ok := localmodel.ByID(localmodel.IDTinyASR); ok {
		want = "Download Local (TinyASR) in Settings"
	}
	if err == nil || !bytes.Contains(out, []byte(want)) {
		t.Fatalf("expected missing TinyASR error, got %v: %s", err, out)
	}
}

func TestLocalModels(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("local transcription is darwin/arm64 only")
	}

	const wantEN = "The quick brown fox jumps."

	t.Run("english-110m", func(t *testing.T) {
		got := transcribeFiles(t, localmodel.ID110mEN, "en", "data/en.wav")
		assertTranscript(t, got[0], wantEN)
	})

	t.Run("v3-without-default", func(t *testing.T) {
		m, ok := localmodel.ByID(localmodel.IDV3Multi)
		if !ok {
			t.Fatal("missing Parakeet v3")
		}
		if os.Getenv("ZEE_MODELS_DIR") == "" {
			t.Setenv("ZEE_MODELS_DIR", localModelsDir(t))
		}
		if !localmodel.Present(m) {
			t.Skip("optional Parakeet v3 pack not installed")
		}
		dir := t.TempDir()
		if err := os.Symlink(localmodel.Path(m), filepath.Join(dir, m.Filename)); err != nil {
			t.Fatal(err)
		}
		t.Setenv("ZEE_MODELS_DIR", dir)
		t.Setenv("ZEE_CONFIG_DIR", t.TempDir())
		cmd := exec.Command(testBinary, "-logpath", t.TempDir(), "-provider", m.Engine,
			"-model", m.ID, "-no-hints", "-transcribe", "data/en.wav")
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		assertTranscript(t, string(out), wantEN)
	})

	// One process, one whisper load, three languages (auto-detect). Whisper took
	// over the multilingual role from Parakeet v3 in models-v2.
	t.Run("whisper-multilingual", func(t *testing.T) {
		got := transcribeFiles(t, localmodel.IDWhisperQ5, "",
			"data/en.wav", "data/fr.wav", "data/ru.wav")
		assertTranscript(t, got[0], wantEN)
		assertTranscript(t, got[1], "Je m'appelle Thomas Dupont.")
		assertTranscript(t, got[2], "Меня зовут Милена Иванова.")
	})
}

// TestLocalModelDiagnostics checks that a local-model transcription emits the
// same diagnostics/metrics record as the cloud path. We assert on the presence
// of stable markers (provider, and a few metric keys) rather than parsing the
// line, so the log format can evolve without breaking the test. The recording
// path (-test) is what logs metrics; -transcribe is a quiet one-shot.
func TestLocalModelDiagnostics(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("local transcription is darwin/arm64 only")
	}
	const modelID = localmodel.IDWhisperQ5
	m, modelsDir := localModel(t, modelID)

	// Flags must precede the positional WAV: Go's flag parsing stops at the
	// first non-flag argument. runZeeOpts already orders them correctly.
	logDir := runZeeOpts(t, cmds("KEYDOWN", "KEYUP", "WAIT", "SLEEP 500", "QUIT"),
		runOpts{env: []string{"ZEE_MODELS_DIR=" + modelsDir}},
		"-provider", m.Engine, "-model", modelID, "-lang", "", "-test", "data/fr.wav")

	diag := readLog(t, logDir, "diagnostics_log.txt")
	for _, marker := range []string{"transcription", "provider=" + m.Engine, "inference_ms", "rss_mb", "audio_s"} {
		if !strings.Contains(diag, marker) {
			t.Errorf("diagnostics missing %q marker\n--- diagnostics ---\n%s", marker, diag)
		}
	}
}

func TestMissingLocalModelCannotUseCloud(t *testing.T) {
	t.Setenv("ZEE_FAKE_TEXT", "wrong provider")
	t.Setenv("ZEE_LOG_PATH", t.TempDir())
	for _, tc := range []struct {
		provider, model string
		flags           []string
		want            string
	}{
		{"parakeet", localmodel.ID110mEN, nil, "parakeet-110m-en is unavailable"},
		{"", "", nil, "parakeet-110m-en is unavailable"},
		{"deepgram", "nova-3", []string{"-model", "tinyasr"}, "tinyasr is unavailable"},
		{"deepgram", "nova-3", []string{"-model", "tinyasr", "-provider", "deepgram"}, "requires provider"},
	} {
		dir := t.TempDir()
		t.Setenv("ZEE_CONFIG_DIR", dir)
		models := t.TempDir()
		t.Setenv("ZEE_MODELS_DIR", models)
		if tc.provider == "" {
			if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
				continue // Only Apple Silicon had the automatic local default.
			}
			// A standalone 0.6.0 user could run the local default without
			// ever saving a provider. Simulate the old file with a sparse stub.
			legacy := filepath.Join(models, "tdt_ctc-110m-f16.gguf")
			if err := os.WriteFile(legacy, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(legacy, 267452544); err != nil {
				t.Fatal(err)
			}
		}
		cfg, _ := json.Marshal(map[string]string{"provider": tc.provider, "model": tc.model})
		if err := os.WriteFile(filepath.Join(dir, "config.json"), cfg, 0600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		// A regular file cannot serve as a log directory. A graphical
		// warning here would block the expected headless exit.
		cmd := exec.CommandContext(ctx, testBinary, append(tc.flags, "-logpath", filepath.Join(dir, "config.json"), "-transcribe", "data/en.wav")...)
		out, err := cmd.CombinedOutput()
		cancel()
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || !strings.Contains(strings.ToLower(string(out)), tc.want) || !strings.Contains(string(out), "Diagnostic logging is unavailable") {
			t.Fatalf("%s %v: %v %s", tc.provider, tc.flags, err, out)
		}
	}
}
