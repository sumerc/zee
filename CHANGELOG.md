# Changelog

## Unreleased

## v0.7.1

- Settings and Setup now use a sidebar. Both windows and the updater share
  the new Ivory design. The recording overlay stays the same.
- **Settings → Transcribe** shows whether audio stays on your Mac or goes
  to a cloud provider.
- Turn Auto-paste on or off in **Settings → Permissions** or **General**.
- Check for updates from **Settings → About** or the menu bar.
- Switching profiles cancels a pending deletion. Keyboard focus stays on
  the profile or picker when you change a selection.

## v0.7.0

- Dictate in English or Turkish offline with **TinyASR**. Download it in
  **Settings → Transcribe**, then select it. Auto detects one language per
  recording. Start a new recording when you switch languages.
- New profiles start with **Parakeet 110M** for English. The app bundles a
  smaller Q4 model and still includes **Whisper** for multilingual dictation.
  Setup uses Whisper for its test. Upgrades keep your selected model.
- Check microphone and Accessibility access in **Settings → Permissions**.
  The tab updates as you change permissions in macOS. Zee checks Accessibility
  only when Auto-paste is on.
- Setup, Settings and updates now run in the same app as the menu bar.
  When you record a shortcut, only the window you started from accepts it.
- If post-processing fails, the recording overlay tells you that Zee used
  the original transcript.
- **CLI change:** Removed `zee setup`, `zee -setup`, `zee doctor` and
  `zee update`. Open Zee for setup, check access in Settings and choose
  **Check for Updates…** from the menu bar. File transcription still works.
- Source builds reuse compiled speech engines when their inputs match.

## v0.6.0

- Install Zee by dragging it from the DMG to Applications. Whisper and
  Parakeet 110M come bundled for offline dictation.
- Choose a microphone and shortcut, then test dictation in Setup. Resume
  unfinished setup from Finder or the menu bar.
- Download updates from the menu bar while you dictate. Pause and resume a
  download or keep a verified installer for later. Updates preserve settings
  and optional models.
- Fixed a menu freeze during downloads and a crash on exit after local
  transcription. Improved recovery after interrupted updates.

## v0.5.0

- New settings window (tray → Settings…) for the microphone, model, language,
  hotkey, post-processing and API keys; it replaces the tray's settings menus
- Optional post-processing: an LLM cleans up or tightens each transcript before
  it is pasted, with a profile per app. Runs on-device with Gemma 4 E2B, or
  through Groq, OpenAI or your own command
- Faster local Whisper, most of all with auto-detected language
- Local Whisper no longer gets stuck repeating a sentence on some recordings
- Local Whisper defaults to English; pick Auto-detect for other languages
- Speech is no longer lost while a local model loads
- Local providers no longer fail every recording when the model saved in
  config.json belongs to a different engine; they fall back to their own default
- Faster, more reliable auto-paste
- A stalled Deepgram stream no longer hangs the app
- Changing audio devices no longer switches the microphone mid-recording
- The installer no longer fails to find the latest version on some networks
- New app and menu-bar icons, and recorded key sounds for start and stop
- Lots of minor improvements/fixes

## v0.4.0

- Recording overlay wnd
- Local Whisper/Parakeet models running on GGML (near ~subsecond on M1)
- Better installation UX
- Lots of minor improvements/fixes
