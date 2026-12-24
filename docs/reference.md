# Reference

Everything that doesn't belong in the [README](../README.md): the full flag
surface, environment variables, building from source, and testing.

## Subcommands

| Command | What it does |
|---|---|
| `zee setup` | Interactive wizard: microphone + live transcription test, hotkey capture + fire test, permissions, cloud providers (each API key live-tested), optional local post-transcribe (downloads its model) |
| `zee doctor` | Zero-question health check against your saved config: hold the hotkey, speak, release. Exit code reflects health |
| `zee update` | Download + verify the latest release, swap it into place, then re-run setup (macOS drops permissions when the bundle changes) |

## Flags

| Flag | Default | Description |
|------|---------|-------------|
| `-format` | `mp3@16` | Audio format: `mp3@16`, `mp3@64`, or `flac` |
| `-lang` | `en` | Language code (`en`, `tr`, `es`, …); empty = auto-detect |
| `-device` | (system default) | Use named microphone device |
| `-provider` | (saved config) | Transcription provider (`parakeet`, `whisper`, `groq`, …) |
| `-model` | (saved config) | Model ID for the selected provider |
| `-autopaste` | `true` | Auto-paste into the focused window |
| `-hints` | – | Vocabulary hints, comma-separated (overrides `hints.txt`; `-hints ""` = none) |
| `-no-hints` | `false` | Ignore `hints.txt` and send no hints; cannot be combined with a non-empty `-hints` |
| `-transcribe` | – | Transcribe audio file(s) and exit; extra files may follow as positional args, one transcript per line |
| `-setup` | `false` | Same as `zee setup` |
| `-debug-transcribe` | `false` | Log transcription text and save each clip's audio + transcript under `recordings/` (diagnostics are always logged) |
| `-logpath` | OS-specific | Log directory (`./` for current dir) |
| `-benchmark` | – | WAV file to benchmark instead of live recording |
| `-runs` | `3` | Benchmark iterations |
| `-version` | `false` | Print version and exit |

## Environment

| Variable | Description |
|----------|-------------|
| `ZEE_CONFIG_DIR` | Override the config directory entirely |
| `ZEE_LOG_PATH` | Log directory override |
| `ZEE_LONGPRESS_DURATION` | Push-to-talk vs tap-to-toggle threshold (e.g. `350ms`) |
| `ZEE_PPROF` | pprof server address (e.g. `:6060`) |
| `ZEE_CRASH=1` | Trigger a synthetic crash, for testing the crash log |

## Files

Config lives in `~/Library/Application Support/zee/` (a dev build keeps its own
`.zee/` next to the binary, so a working copy never collides with the installed
app):

| File | Contents |
|---|---|
| `config.json` | Settings: provider, model, device, hotkey, language, auto-paste, post-transcribe. zee's own state, written by zee (for the settings window, tray → **Settings…**) and `zee setup`. zee reads it only at start; edit it by hand at your own risk — zee's next save writes over your edit |
| `credentials.json` | Per-provider API keys, mode 0600. Environment variables are *not* read |
| `hints.txt` | Vocabulary hints fed to the model |
| `samples/` | Recordings saved from the tray, plus auto-saved failures |

### Post-transcribe

An optional LLM pass rewrites each transcript before it is pasted. It is off by
default. In the settings window, **Post-processing** sets the mode (Off, a
profile, or Auto) and where it runs, **Model** (Gemma 4 E2B on this Mac, Groq,
OpenAI, or a command of yours); it applies from the next recording, with no
restart. It
works with any provider for the transcription itself.

```json
"post_transcribe": {
  "active": "clean",
  "provider": "local",
  "profiles": {
    "clean": {
      "description": "Fix grammar and misheard words, drop filler; keep your tone.",
      "prompt": "You clean up a speech-to-text transcript … {{if .Language}}\nThe transcript is in {{.Language}}.{{end}}\n\nInstruction: Change nothing more.{{if .Hints}}\n\nVocabulary the speaker uses: {{.Hints}} …{{end}}",
      "color": "#7CFF4F"
    }
  }
}
```

- `active` — the profile to run; `""` (the default) turns it off. `"auto"`
  (**Mode: Auto** in the settings window's **Post-processing** tab) picks one
  per recording by the app you dictate into: when the recording starts, zee
  reads the focused app's name and bundle ID (`Claude`,
  `com.anthropic.claudefordesktop`) and runs the first profile, by name, with
  an `applications` word found in either, ignoring case. When none matches, the transcript is pasted as spoken. The
  overlay tag shows the profile it picked.
- `profiles` — zee saves the default profiles in `config.json` once. Updates
  keep your saved profiles. `clean` fixes errors while keeping your tone.
  `polish` also removes repetition and false starts. With the current or
  earlier default `polish` prompt, local Gemma favors words from the
  current transcript, including when Auto selects the profile.
  This helps preserve technical terms in mixed-language speech, but it can
  also preserve a misheard word. Editing the prompt or renaming the profile
  disables this preference. You can edit, add or delete profiles in the
  settings window's **Profiles** tab.
  - `prompt` (required) — the whole system prompt the model gets, a template
    with the variables below. The transcript itself is sent as the user turn.
  - `description` — the short text under the profile's name in **Profiles**.
  - `applications` — words that pick this profile in Auto mode, e.g.
    `["claude", "slack"]`. A profile without them is never picked by Auto.
  - `color` — the profile's colour on the recording overlay, `"#RRGGBB"`. zee
    gives a profile without one a random colour from its palette the first
    time you use it, and saves it so it stays put.
- `provider` — where the rewrite runs: `groq` (the default), `openai` — each
  needs its key, the same one its transcription uses — `local`, on this Mac
  (Apple Silicon only, no key needed), or `command` (below). The **Model** list
  in **Post-processing** sets `provider` and `model` together; a model whose
  provider has no key reads "No API key".
- `model` — for `groq`, any Groq chat model; omit it for `openai/gpt-oss-120b`.
  For `openai`, any OpenAI chat model; omit it for `gpt-6-luna`.
  A cloud rewrite has a 5 s budget, so pick a fast model: a slow or
  reasoning-heavy one times out on longer dictations and the raw transcript is
  pasted instead. For `local`, omit it for `gemma-4-e2b`, the one local model
  for now. The installer does not download it (2.4 GB): `zee setup` offers it,
  and while it is missing its entry in the **Model** list has a **Download**
  button; the download shows its progress there, and the model can be picked
  once it is on disk. zee loads the model
  when a recording starts and keeps it in memory from then on. Its time grows with the length of the dictation, and it has no 5 s budget.
  For `command`, the name of one of `commands`.
- `commands` — programs the `command` provider can run, by name; each shows
  in the **Model** list under **Command**. zee writes its defaults,
  `claude-haiku-5.5` (Claude Code's `claude -p` on Haiku 5.5, with your
  Claude sign-in) and `codex-gpt-6.2-sol` (`codex exec` on GPT-6.2 Sol, with
  your Codex sign-in), here the first time, as it does the profiles; one whose
  CLI is not installed reads "not found". Add one with the **+** next to the
  Model list, and change one when it is selected there.

  ```json
  "commands": {
    "claude-haiku-5.5": {
      "argv": ["claude", "-p", "--safe-mode", "--model", "claude-haiku-5-5", "--tools", "", "--strict-mcp-config",
               "--no-session-persistence", "--system-prompt", "{{prompt}}"],
      "timeout_s": 15
    }
  }
  ```

  - `argv` — the program and its arguments. No shell runs it. `{{prompt}}`
    in an argument becomes the profile's rendered prompt; the transcript goes
    to stdin, wrapped as for the other providers, and stdout is the rewrite.
    The program is found in your `PATH` plus `~/.local/bin`,
    `/opt/homebrew/bin` and `/usr/local/bin` (an app started from Finder has
    only the system directories), or give its full path. A program that is not
    found reads "not found" in the **Post-processing** tab's Model list. It
    runs in the temp directory, so an agent CLI does not read the files of the
    folder zee started in.
  - `timeout_s` — how long the command may take; 30 when omitted. The
    recorder waits for it: the next recording cannot start until it ends.

  The command does whatever its arguments allow. For an agent CLI, turn its
  tools off (`--tools ""` above), or the dictated text can make it act, and
  keep your own agent setup out (`--safe-mode` above), or its instructions
  join the prompt. `codex exec` has no flag for its global
  `~/.codex/AGENTS.md`: the `codex-gpt-6.2-sol` default still sends it.

Prompt variables, in Go template syntax — `{{.Name}}`, and
`{{if .Name}}…{{end}}` to leave a part out when it is empty:

| Variable | Value |
|---|---|
| `{{.Language}}` | The transcript's language in English, e.g. `Turkish`: the one you set, or with Auto-detect the one the transcription detected (local Whisper, Groq, Deepgram and ElevenLabs report it; Mistral and OpenAI do not). Empty when unknown, and always empty for `groq`, `openai` and `command`, whose models run without it. The local model needs it to not translate. |
| `{{.Hints}}` | Your vocabulary from `hints.txt`, comma-separated; empty when there is none. |

A prompt that uses another name, or does not parse, fails that rewrite: the
raw transcript is pasted and the tray error names the variables there are.
The default prompts keep each word in the language you spoke it in (English
words inside a Turkish sentence stay English) and never answer the dictated
text.

An earlier config with `prompts` (name → instruction) and `colors` is
converted once: each instruction becomes a profile with the default rules.

While a profile is active, the recording overlay shows its name in the
top-right corner, in its colour.

If the call fails or times out, the raw transcript is pasted and the tray shows
the error. In streaming mode the text is pasted once at the end instead of
while you speak. With `-debug-transcribe`, each recording folder keeps the raw
`transcript.txt` beside the rewritten `post_transcript.txt`, and `info.json`
records the profile, the provider, the model and any error. The rewrite's time is
`post_transcribe_ms` in the `felt_latency` line.

Logs live in `~/Library/Logs/zee/`: `diagnostics_log.txt` (timing, errors;
rotated at 10 MB), `crash_log.txt` (panics), and `transcribe_log.txt` (only with
`-debug-transcribe`; each line points to its `recordings/<timestamp>/` folder of
`audio.<ext>`, `transcript.txt`, `info.json` and, when post-transcribe rewrote
it, `post_transcript.txt`; the folder is never pruned).

## Other ways to install

CLI binary, for terminal use:

```bash
curl -L https://github.com/sumerc/zee/releases/latest/download/zee_darwin_arm64.tar.gz | tar xz
./zee
```

> When run from a terminal, macOS attributes Microphone and Accessibility to the
> **terminal app** (Ghostty, iTerm2, Terminal), not to zee.

Or grab `Zee-<version>.dmg` from the
[latest release](https://github.com/sumerc/zee/releases/latest), drag **Zee.app**
to **Applications**, then `xattr -cr /Applications/Zee.app`.

## Build from source

Requires Apple Silicon, `cmake`, and the Xcode Command Line Tools — the on-device
STT engines (parakeet.cpp + whisper.cpp) are built once locally.

```bash
git clone https://github.com/sumerc/zee && cd zee
make build        # engines (cmake) + binary; first run fetches the default models (~800 MB)
make app          # macOS DMG
```

The submodule, static libraries, and models are all handled by `make build`.

## Testing

```bash
make test                             # unit tests
make test-integration                 # end-to-end (requires GROQ_API_KEY)
make benchmark WAV=file.wav RUNS=5    # whole pipeline: encode + provider + network
make bench-local                      # local inference only, no network
make bench-save                       # append a labelled baseline to benchmark.txt
```

`make bench-local` isolates on-device inference (model load + `Transcribe`) so
engine bumps and quantization changes are A/B-comparable. It reports `ns/op` and
`xRT` (audio seconds per wall second — higher is faster) per `<model>/<clip>`.

`WAV=` takes a file **or** a directory, so you can benchmark your own voice
against the samples you've saved:

```bash
make bench-local WAV="$HOME/Library/Application Support/zee/samples" RUNS=5
```

Clips must be 16 kHz mono 16-bit; anything else is skipped rather than
benchmarked wrong.
