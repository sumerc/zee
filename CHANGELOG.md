# Changelog

## Unreleased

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
