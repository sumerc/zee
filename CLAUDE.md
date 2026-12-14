# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

**Note:** zee - push-to-talk transcription app. Runs as a system tray icon on macOS.

## Rules
- **CHANGELOG.md** — do not touch it. It is written only at release time, by hand. Never add an entry for a fix, a feature, or anything else during normal work.
- **No performance numbers in code comments** — they are machine-specific and go stale silently. Say *what* is slow and *why* ("-play blocks while it starts the audio hardware"). If a number really must appear in a comment, name the machine with it (e.g. "~47 ms on an M5 Pro").
- **config.json is zee's state, not a user file** — zee (for its settings window, tray → Settings…) and `zee setup` write it. Anything caused by editing it by hand (lost edits, invalid values) is the user's responsibility: not a bug, no code, no review finding. Only exception: if it does not load at startup, zee never writes its defaults over it, so the user's settings survive.
- **Clean package interface** — every package must expose a single, platform-neutral interface describing *what it provides*, defined once (typically in `<pkg>.go`). Public API, shared types, and guard logic live there; platform/provider files (build-tag variants) only implement the backend hooks. Never duplicate the public API across build-tag files (see `audio/`: `audio.go` owns the capture interface plus `PlayStart/PlayEnd/...`, platform files provide only the backends — `initSound`/`playOne` for playback, the malgo/pulse capture impls).

## Build & Run

```bash
make build                            # build zee + zee-settings (stripped; DEBUG=1 keeps DWARF)
make app                              # build macOS DMG (binary + icns + .app bundle)
GROQ_API_KEY=xxx ./zee                # run (hold Option+Space to record)
```

`make libs` builds the C++ engine archives (parakeet + ggml, whisper, llama). They are
cached by content in `ZEE_LIB_CACHE` (default `~/Library/Caches/zee-libs`), so a new
worktree restores them instead of compiling; `brew install ninja ccache` speeds up a
real rebuild. Each `*-lib` writes a gitignored `internal/<engine>/pin_gen.h` that keys
go's build cache to that engine's archives, so an engine change recompiles only the
packages that link it.

## Install

End users install via:

```bash
curl -fsSL https://raw.githubusercontent.com/sumerc/zee/main/install.sh | bash
```

`install.sh` downloads the latest DMG from GitHub Releases, verifies its SHA256 against `checksums.txt`, copies `Zee.app` to `/Applications`, and runs `xattr -cr` to clear quarantine. Permissions (Microphone, Accessibility) are still granted lazily by macOS TCC on first use — installers cannot pre-grant them.

Local dev DMG: `make app` produces `Zee-<version>.dmg`; drag to `/Applications`.

## Testing

```bash
make test                             # unit tests
make test-integration                 # end-to-end tests (requires GROQ_API_KEY)
make benchmark WAV=file.wav RUNS=5    # end-to-end (encode + provider + network)
make bench-local                      # local inference only, no network
```

`make benchmark` measures the whole pipeline through a provider; `make bench-local`
(`internal/parakeet/bench_test.go`) isolates local Parakeet inference — model load
+ `Transcribe`, no capture/encoder/network — so parakeet.cpp bumps, quantization
changes and backend experiments are A/B-comparable. It runs every clip against
every model present on disk (missing ones skip) and reports `ns/op` plus `xRT`
(realtime factor: audio seconds per wall second, higher is faster). Sub-benchmarks
are named `<model>/<clip>` so `benchstat old.txt new.txt` lines runs up.

`WAV=` takes a file **or** a directory (default `test/data/short.wav`); pass an
absolute path, since `go test` runs from the package dir. Point it at the saved
samples to benchmark your own voice — a `<timestamp>/audio.wav` layout is walked
automatically:

```bash
make bench-local WAV="$HOME/Library/Application Support/zee/samples" RUNS=5
```

Clips must be 16 kHz mono 16-bit (`audio.WAVToPCM` rejects anything else, and the
clip is skipped rather than benchmarked wrong); samples saved from a cloud
provider are `.mp3` and are ignored.

`make bench-save` runs the same thing but **appends** the result to `benchmark.txt`
as a labelled baseline block (machine/CPU/RAM/OS, corpus, runs, commit, model
version, date). One invocation = one block, so baselines from several machines
accumulate in one comparable file — run it on each new machine rather than
overwriting. `BENCH_FILE=` overrides the destination.

## Flags

- `-debug-transcribe` - log every transcription to `transcribe_log.txt` and save its audio + transcript under `recordings/<timestamp>/` in the log dir — an eval corpus `make bench-local` can walk (diagnostic logging is always on)
- `-format <mp3@16|mp3@64|flac>` - audio format (default: mp3@16)
- `-lang <code>` - language code for transcription (default: en, also settable in the settings window)
- `-device <name>` - use named microphone device (also settable in the settings window)
- `zee setup` (or `-setup`) - interactive setup wizard: mic + live transcription test, hotkey capture + fire test, permissions, providers (multiple, each key live-tested), optional local post-transcribe (downloads its model)
- `zee doctor` - zero-question health check: hold the configured hotkey, speak, release — verifies hotkey/mic/provider end to end with the saved config; exit code reflects health
- `zee update` - download + verify the latest release, swap it into place, then re-run `zee setup` (macOS drops TCC grants when the ad-hoc-signed bundle changes; setup restores them). The tray's "Check for Updates" is notify-only
- `-benchmark <wav>` - run benchmark instead of live recording
- `-runs N` - benchmark iterations (default: 3)
- `-logpath <path>` - log directory (default: `$ZEE_LOG_PATH` or OS-specific, use `./` for current directory)
- `-hints <words>` - comma-separated vocabulary hints (overrides `hints.txt`)
- `-no-hints` - disable vocabulary hints entirely (ignore `hints.txt`)
- `-transcribe <file>` - transcribe an audio file (mp3/flac/wav) and exit

The tray's "Save Last Recording" persists the last clip (audio + `info.json`) to `<config>/samples/`; a failed transcription auto-saves there too, with the error recorded in `info.json`.

## Architecture

Push-to-talk transcription using Groq Whisper API:

```
Option+Space keydown → record audio → encode (mode-based) → API call → clipboard
```

**Files:**
- `main.go` - hotkey handling, audio capture, recording logic, panic recovery
- `tray/` - system tray icon and its menu: status, record, copy/save the last recording, **Settings…**, updates, quit
- `cmd/zee-settings/` - the settings window (Wails v3; WebKitGTK on Linux), its own process next to the zee binary (in Zee.app: `Contents/MacOS/zee-settings`). The tray's Settings… starts it with `-from-zee` (required; it quits when zee does) and it is single-instance. zee is the only writer of config.json and credentials.json: the window sends each change to zee on its stdout, zee applies it on the record loop between record cycles, saves once and sends back the settings to show on the window's stdin (`settings/` holds the change and its line protocol). The window downloads local models through `localmodel`'s per-model download jobs
- `settings/` - the settings window's changes: `Change`, `Apply` (check + apply to a `config.Settings`; a key goes to credentials.json), the `Request`/`Reply` lines between the window and zee, and `RunTest`, the window's Test button, which zee runs on its own post-processing state (a resident local model is not loaded a second time in the window)
- `encoder/` - AudioEncoder interface, FLAC, MP3, and Adaptive implementations
- `transcriber/` - STT providers (Groq, OpenAI, Deepgram, Mistral, ElevenLabs) with shared TracedClient for HTTP timing metrics
- `hotkey/` - global hotkey registration (Option+Space) with platform-specific backends
- `clipboard/` - platform-specific clipboard and paste operations (Cmd+V / Ctrl+V)
- `audio/` - platform-specific audio I/O: capture (malgo on macOS, PulseAudio on Linux) and feedback-tone playback (`PlayStart/PlayEnd/...`); on macOS playback goes through AVAudioPlayer (fire-and-forget, in-memory WAV, no app-managed device), capture through one malgo context + a private device-lifecycle lock. Also owns the PCM format converters used across packages: `WAVToPCM` / `PCMToWAV` / `PCMToF32` (S16LE → the −1..1 float32 the local engine consumes)
- `setup/` - interactive setup wizard (`zee setup`) and health check (`zee doctor`): providers + API keys, device, TCC permissions, hotkey capture + fire test, live mic/provider verification; absorbed the former `doctor/`
- `focus/` - the frontmost app (name + bundle ID, `NSWorkspace.frontmostApplication`, no permission); Auto post-transcribe picks a profile by it
- `permissions/` - macOS TCC prompting (Microphone via AVFoundation, Accessibility via `AXIsProcessTrustedWithOptions`)
- `internal/mp3/` - vendored shine-mp3 encoder (with mono fix)
- `device.go` - microphone picker with arrow-key navigation
- `vad.go` - voice activity detection using WebRTC VAD with debounced speech confirmation
- `silence.go` - silence monitoring with warnings, repeat beeps, and auto-close (toggle mode)
- `config/` - persistent settings (`config.json`) and vocabulary hints (`hints.txt`)
- `posttranscribe/` - optional LLM rewrite of the transcript before paste (Groq or OpenAI chat completions, a local GGUF via `internal/llama`, or a user-defined command from `config.json`'s `post_transcribe.commands`: transcript on stdin, rewrite on stdout); profiles are full prompt templates in `config.json`'s `post_transcribe.profiles`, seeded once from the embedded `defaults.json`
- `log.go` - diagnostic logging and panic capture to `diagnostics_log.txt`

## Design Philosophy

- **Unix philosophy packages** - Each subfolder is a self-contained utility that does one thing: `audio/` does audio device I/O (mic capture + feedback-tone playback), `clipboard/` copies and pastes, `transcriber/` talks to STT APIs, `hotkey/` registers global keys. They expose a minimal interface and hide all platform/provider details behind build tags.
- **Root files are pure business logic** - `main.go` and other root files orchestrate the workflow but never import OS-specific APIs or know implementation details of subpackages. When `main.go` calls `clipboard.Paste()`, it doesn't know whether that's pbcopy, xclip, or Win32 — and it shouldn't. Same for `audio.PlayEnd()`, `audio.NewContext()`, `transcriber.Transcribe()`, etc.
- **No leaky abstractions** - Never add provider-specific, OS-specific, or library-specific logic to root files. If a new STT provider needs special handling, that belongs in `transcriber/`. If a new platform needs a different paste mechanism, that belongs in `clipboard/`.
- **Shared constants in one place** - No duplicate magic numbers; extract to package-level constants.

**Key design:**
- Streaming encoder runs concurrently during recording (not after)
- HTTP keep-alive reuses TLS connections across requests
- Connection pre-warming on startup reduces first-request latency
- Output shows detailed timing breakdown (dns/tls/network/inference)
- Panics are captured to `diagnostics_log.txt` with full stack trace

**Log files:**
- Default location: OS-specific (macOS: `~/Library/Logs/zee/`, Linux: `~/.config/zee/logs/`, Windows: `%LOCALAPPDATA%\zee\logs\`)
- Override with `ZEE_LOG_PATH` env var or `-logpath <path>` flag (supports relative paths, use `./` for current directory)
- `crash_log.txt` - panic recovery (always enabled)
- `diagnostics_log.txt` - timing metrics, errors, warnings (always enabled, rotated at 10 MB)
- `transcribe_log.txt` - transcription text history, each line with its `recordings/<timestamp>/` folder (`audio.<ext>`, `transcript.txt`, `info.json`, plus `post_transcript.txt` when post-transcribe rewrote it); requires `-debug-transcribe`, never pruned

## Releasing

GoReleaser handles the full release pipeline via `.goreleaser.yml`:

```bash
git tag v0.3.0 && git push origin v0.3.0   # triggers CI release
```

CI (`.github/workflows/release.yml`) does:
1. Verify tag is on `main`
2. GoReleaser builds arm64 + amd64 binaries, universal binary, tar.gz archives, checksums, GitHub release
3. Post-step creates DMG from universal binary, appends its SHA256 to `checksums.txt`, uploads to release

Requires `ZEE_RELEASE_TOKEN` repo secret (fine-grained PAT with Contents read/write on `zee`).

Users install via the one-liner in README (`install.sh` fetches the DMG and verifies the checksum).

### Releasing a new local model (Parakeet GGUF)

Models are hosted in an immutable, never-"latest" `models-vN` GitHub release, **separate** from app releases. GitHub caps a release file at 2 GiB, so a larger model (Gemma 4 E2B, 2.5 GB) is not uploaded: its entry sets `Source` to a Hugging Face URL pinned to a commit (`/resolve/<sha>/`), still verified by SHA256, and it stays `PreFetch: false`. `localmodel/localmodel.go` is the single source of truth (filenames, SHA256s, `PreFetch` flags); `localmodel/manifest.txt` is its generated, committed projection that `install.sh` reads from `main`. Nothing model-related is hardcoded in `install.sh`.

1. Produce the `.gguf` locally (parakeet.cpp conversion/quantization) into a folder, e.g. `./out`.
2. Add/edit its entry in `localmodel.go` — `Filename`, `SHA256` (`shasum -a 256`), `SizeBytes` (`ls -l`), `Decoder`, `Multilingual`, `PreFetch`. Re-quantizing existing files → also bump `localmodel.Version` and `install.sh`'s `MODELS_TAG`.
3. `make model-release MODELS_DIR=./out MODELS_TAG=models-vN` — regenerates `manifest.txt`, verifies the ggufs against the registry SHA256s, and uploads them with `--latest=false`.
4. Commit `localmodel.go` + `localmodel/manifest.txt` (+ `install.sh` if `MODELS_TAG` changed). `TestManifestUpToDate` fails the build if the manifest is stale.

`make manifest` regenerates the manifest alone. Dev builds pull prefetch models via `make download-models` (`localmodels download`). The CLI `cmd/localmodels` has exactly two verbs: `download` (dev) and `manifest` (release).

## Packaging

- `packaging/appicon.svg` / `appicon.png` - app icon source + its 1024px render (Andalusian tile: square-Kufic z in cobalt mosaic, cream panel, turquoise border; also the README logo)
- `packaging/mkicns.sh` - generates `Zee.icns` from `appicon.png` (via `make icns`)
- `packaging/mkdmg.sh` - creates DMG with Zee.app + Applications symlink (via `make app`)
- `packaging/Info.plist` - app bundle metadata (version templated from git tag)
- `.goreleaser.yml` - GoReleaser config (builds, archives, checksums, Homebrew formula)
- `Zee.icns` and `Zee-*.dmg` are gitignored (derived artifacts)
