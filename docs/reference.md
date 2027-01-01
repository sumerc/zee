# Reference

Everything that doesn't belong in the [README](../README.md): the full flag
surface, environment variables, building from source, and testing.

Open Zee to set up the microphone, shortcut and permissions. To install
an update, choose **Check for Updates…** in the menu bar.

## Flags

| Flag | Default | Description |
|------|---------|-------------|
| `-format` | `mp3@16` | Audio format: `mp3@16`, `mp3@64`, or `flac` |
| `-lang` | `en` | Language code. TinyASR defaults to Auto and accepts `en`, `tr` or an empty string. Other models use the saved language when available. |
| `-device` | (system default) | Use named microphone device |
| `-provider` | (saved config) | Transcription provider (`parakeet`, `whisper`, `tinyasr`, `groq`, …) |
| `-model` | (saved config) | Model ID for the selected provider |
| `-autopaste` | `true` | Auto-paste into the focused window |
| `-hints` | – | Vocabulary hints, comma-separated (overrides `hints.txt`; `-hints ""` = none) |
| `-no-hints` | `false` | Ignore `hints.txt` and send no hints; cannot be combined with a non-empty `-hints` |
| `-transcribe` | – | Transcribe audio file(s) and exit; extra files may follow as positional args, one transcript per line |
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
| `config.json` | Settings: provider, model, device, hotkey, language, auto-paste, post-transcribe. zee's own state, written by zee (for the settings window, tray → **Settings…**) and the first-run window. zee reads it only at start; edit it by hand at your own risk — zee's next save writes over your edit |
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
  for now. Use **Download** in **Settings → Post-processing** to install it (2.4 GB). zee loads the model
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
| `{{.Language}}` | The transcript's language in English, e.g. `Turkish`: the one you set, or with Auto-detect the one the transcription detected (local Whisper and TinyASR, Groq, Deepgram and ElevenLabs report it; Mistral and OpenAI do not). Empty when unknown, and always empty for `groq`, `openai` and `command`, whose models run without it. The local model needs it to not translate. |
| `{{.Hints}}` | Your vocabulary from `hints.txt`, comma-separated; empty when there is none. |

If a prompt uses an unknown variable or has a syntax error, Zee pastes
the raw transcript. To test that prompt, open **Settings → Post-processing**.
Set **Mode** to **Profile**, select the affected profile and click **Test**.
Restore your previous mode after the test.
The default prompts keep each word in the language you spoke it in (English
words inside a Turkish sentence stay English) and never answer the dictated
text.

An earlier config with `prompts` (name → instruction) and `colors` is
converted once: each instruction becomes a profile with the default rules.

While a profile is active, the recording overlay shows its name in the
top-right corner, in its colour.

If the rewrite fails or times out, Zee pastes the raw transcript. The overlay
briefly shows “Cleanup failed · used original”. For the cause, look for
`post_transcribe` in `diagnostics_log.txt`.
In streaming mode the text is pasted once at the end instead of
while you speak. With `-debug-transcribe`, each recording folder keeps the raw
`transcript.txt` beside the rewritten `post_transcript.txt`, and `info.json`
records the profile, the provider, the model and any error. The rewrite's time is
`post_transcribe_ms` in the `felt_latency` line.

Logs live in `~/Library/Logs/zee/`: `diagnostics_log.txt` (timing, errors;
rotated at 10 MB), `crash_log.txt` (panics), and `transcribe_log.txt` (only with
`-debug-transcribe`; each line points to its `recordings/<timestamp>/` folder of
`audio.<ext>`, `transcript.txt`, `info.json` and, when post-transcribe rewrote
it, `post_transcript.txt`; the folder is never pruned).

## Installation

For the menu bar app, follow the [DMG and first-launch instructions](../README.md#install).
Use the [menu bar to update Zee](../README.md#update).

### Verify the download

Zee uses an ad-hoc signature. Apple has not notarized it, so macOS may
block the first launch. Only proceed if you trust the source and the DMG
matches the checksum on the [Zee release page](https://github.com/sumerc/zee/releases).

1. Find `checksums.txt` for the version you downloaded.
2. In Terminal, type `shasum -a 256` followed by a space. Drag the downloaded
   DMG into Terminal and press Return.
3. Compare the result with the entry for that exact DMG in `checksums.txt`.
   If they differ, stop and download the file again.

If the hashes match and macOS cannot verify the developer, choose
[**System Settings → Privacy & Security → Open Anyway**](https://support.apple.com/en-us/102445)
or use the [one-time Terminal command](../README.md#install) to remove
quarantine from the installed Zee app.

### Troubleshoot permissions

If you see **Welcome back to Zee** after replacing the app, Zee found your
saved settings. Restore the missing permissions and repeat the dictation
test. Click **Done** to save your choices.

While Zee is running, open **Settings → Permissions** from the menu bar.
A warning on the tab means Zee needs access. The tab updates when you
change access in macOS. It checks Auto-paste only when you enable it in
**Settings → General**.

In Setup or Settings, use the same controls.

- **Microphone** — Click **Allow**. If you denied access, click **Open Settings…**
  and enable Zee under **Privacy & Security → Microphone**.
- **Auto-paste** — Click **Allow**. Enable Zee in the pane that
  opens. If Zee is missing, drag the floating Zee icon into the list or
  click **+** and select **Zee** in **Applications**.
- **Zee is already enabled but access still fails** — Select Zee in the
  Auto-paste permission list, click **−**, then add Zee again and enable it.

On macOS Tahoe, the Auto-paste pane is [**Accessibility**](https://support.apple.com/guide/mac-help/allow-accessibility-apps-to-access-your-mac-mh43185/mac).
On macOS 27, look for **Device Control and Data Access**. Starting with
[macOS 27.3](https://developer.apple.com/news/?id=oqng0zjk), use
**System & App Protection Override** for app control. You can also turn off
Auto-paste and choose **Copy Last Recorded Text** from the menu bar.

### TinyASR

Download **TinyASR** from **Settings → Transcribe**, then select it. Auto selects English
or Turkish once per recording and retries the other pack if the first
decode is empty. It can miss a language switch within a recording.
The selection is independent of the language used by other providers.
For file transcription with the installed app, use the same model directory
as Settings. Run the following command after the download finishes.

```bash
/Applications/Zee.app/Contents/MacOS/zee -provider tinyasr -lang "" -transcribe clip.wav
```

### Standalone CLI

To run the command-line binary from a terminal, use the following commands.

```bash
curl -L https://github.com/sumerc/zee/releases/latest/download/zee_darwin_arm64.tar.gz | tar xz
./zee
```

> When run from a terminal, macOS attributes Microphone and Accessibility to the
> **terminal app** (Ghostty, iTerm2, Terminal), not to zee.

## Build from source

Requires Apple Silicon, `cmake`, and the Xcode Command Line Tools — the on-device
STT engines (parakeet.cpp + whisper.cpp) are built once locally.

```bash
git clone https://github.com/sumerc/zee && cd zee
make build        # engines (cmake) + binary; first run fetches the default models (~800 MB)
make app          # macOS DMG
```

`make build` prepares the submodules, static libraries and bundled models.
The DMG adds the TinyASR runtime, which requires a Rust compiler with edition 2024
support on the first build. The build reuses cached models and verifies
them before signing. For DMG builds, `make app` uses the Command Line Tools’ Python and pip
to install the pinned packages in `packaging/dmg-requirements.txt` in a
temporary folder. The build sets the Finder window layout without opening
Finder.

## Testing

### Check a full DMG

On an Apple Silicon Mac, run the automated check from the checkout.

```bash
make dmg-test
```

It builds a release DMG and installs it in a temporary directory. The
packaged app transcribes a French clip with Whisper in automatic mode.
The check serves the same DMG on localhost, verifies the download, swaps
the app, and transcribes an English clip with Parakeet. It checks that
the changed model is repaired and that the unchanged model, optional
download and settings survive.

This check runs without a microphone, cloud keys or the installed app.
It does not test Gatekeeper, permission dialogs or a Finder relaunch.
To repeat the check on the same build, run the following command.

```bash
make check-dmg VERSION=v0.0.1-local
```

### Try setup and updates manually

On macOS, `make setup-test` builds and opens **/Applications/Zee Setup Test.app**.
Quit the test and reopen it from Applications for another run. Rebuild only
after changing the code. The test uses a temporary folder and resets Microphone
and Accessibility for `com.zee.setup-test` on launch and on normal exit.
To check app control, click **Allow**. If dragging the icon does not work,
click **+** and choose **Zee Setup Test** in **Applications**. Enable the
test app. Setup should show **Allowed** automatically.
Setup and Setup Test both default to **Option + Space**. If regular Zee
already uses that shortcut, quit it or select another shortcut in the test.
**Done** on the final screen exits without starting the tray.

Both the DMG and the test app include Whisper and Parakeet 110M.
TinyASR is optional. Its two language packs, TinyLID and voice activity detector
download together to the user model folder. The download can resume after interruption.
On launch, Zee copies new or changed Whisper and Parakeet models to
`~/Library/Application Support/zee/models/` and verifies each copy before
replacing a file. Each model’s SHA-256 identifies its revision. Matching
files stay in place. Setup works offline.
Use **Settings → Transcribe** for more speech models and
**Settings → Post-processing** for optional post-processing models and
profiles. Downloads stay in your user folder across app replacements.

In the test app, **Continue** lets you preview all three steps and the completion screen without
granting permissions. To try dictation, grant microphone access. The
regular app also requires Accessibility if Auto-paste is on.

On **Microphone & Shortcut** or in **Settings → General**, click **Record shortcut** and
press a modifier plus a key. Escape, a click, or switching windows cancels
the change. Recording a shortcut here works with Auto-paste off and without
Accessibility permission.

Choose the microphone on the same page. On **Test**, hold the shortcut and
speak, then release it. You can also tap once to start and again to stop.
For a mouse-only test, click **Start test**, then **Stop and transcribe**.
Only a real shortcut press earns the shortcut check.

Setup loads the speech model in the background on **Test** and
reuses it for retries. Compare the transcript with what you said.
Confirm it to see **You’re all set!** or select **Try again**.
The Auto-paste check requires Accessibility and a successful readback
from a temporary macOS pasteboard. It leaves your clipboard alone and
sends no paste keystroke.

On macOS, quit the disposable test before switching modes. Run
`make update-test` to open the update preview in the same test app.
It simulates the transfer and restart without changing Zee or its permissions.
Choose **Run in Background** and use the test menu to reopen the window.
In the preview, **Later** keeps the simulated update until you quit.
In the installed app, **Later** keeps the verified DMG across restarts.
**Check for Newer** lets you keep that DMG or download a newer version.
While the replacement downloads, Zee needs space for both files.
If you pause the replacement, choose **Check for Newer** and **Download**
to resume it. The saved version stays available until the new one passes
verification. If the newer download finished but Zee could not copy the app,
choose **Retry** beside its version to prepare it offline. To free disk
space instead, choose **Discard…** and confirm the newer version. Zee keeps
the verified installer.
**Cancel** pauses a transfer. **Resume Update…** continues the download
from the last saved byte when the server supports it.

```bash
make test                             # unit tests
make test-integration                 # end-to-end tests (no keys required)
make benchmark WAV=file.wav RUNS=5    # whole pipeline: encode + provider + network
make bench-local                      # local inference only, no network
make bench-save                       # append a labelled baseline to benchmark.txt
```

`make test-integration` runs live provider tests only when you set
`GROQ_API_KEY` or `DEEPGRAM_API_KEY` for that provider. CI supplies neither key.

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
