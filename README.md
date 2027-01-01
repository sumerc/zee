<p align="center">
  <img src="packaging/appicon.svg" alt="" width="112"><br>
  <strong>Zee</strong><br><br>
  Voice transcription that stays out of your way.<br>
  <strong>Private. Offline. Instant.</strong><br>
  Or use your own API key with one of five cloud providers<br>
  (Groq, OpenAI, Mistral, ElevenLabs or Deepgram).
</p>

<p align="center">
  <a href="https://github.com/sumerc/zee/actions/workflows/ci.yml"><img src="https://github.com/sumerc/zee/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="https://github.com/sumerc/zee/releases/latest"><img src="https://img.shields.io/github/v/release/sumerc/zee?color=success" alt="Latest release"></a>
  <img src="https://img.shields.io/github/go-mod/go-version/sumerc/zee?logo=go&logoColor=white&color=00ADD8" alt="Go version">
  <img src="https://img.shields.io/badge/platform-macOS-lightgrey?logo=apple" alt="macOS">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-blue" alt="MIT License"></a>
  <a href="https://freepalestine.dev"><img src="https://freepalestine.dev/badge?t=d&u=0&r=1" alt="From the river to the sea, Palestine will be free"></a>
</p>

<p align="center">
  <a href="https://github.com/sumerc/zee/releases/latest"><strong>Download for macOS</strong></a> ·
  <a href="#install">Installation</a> ·
  <a href="docs/reference.md">Reference</a>
</p>

[![Zee Settings showing automatic post-processing profiles and the speech model menu](docs/images/settings.png)](docs/images/settings.png)

## Inside Zee

<table>
  <tr>
    <td width="50%" valign="top">
      <a href="docs/images/transcribe.png"><img src="docs/images/transcribe.png" alt="Whisper selected in the list of local and cloud speech models"></a><br>
      <strong>Transcribe</strong><br>
      Choose Whisper and Auto-detect for multilingual dictation.
    </td>
    <td width="50%" valign="top">
      <a href="docs/images/post-processing.png"><img src="docs/images/post-processing.png" alt="Gemma automatically uses different profiles for Slack and Mail"></a><br>
      <strong>Post-processing</strong><br>
      Clean up a Slack message or polish an email automatically.
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <a href="docs/images/setup.png"><img src="docs/images/setup.png" alt="Setup shows a sample transcript and successful microphone, shortcut, transcription and auto-paste checks"></a><br>
      <strong>Dictation test</strong><br>
      Try your shortcut and check what Zee heard.
    </td>
    <td width="50%" valign="top">
      <a href="docs/images/dictation.png"><img src="docs/images/dictation.png" alt="Zee’s red recording meter above a note about a weekend in Istanbul"></a><br>
      <strong>Dictation</strong><br>
      Hold <kbd>Option</kbd> + <kbd>Space</kbd> to speak. Release to paste.
    </td>
  </tr>
</table>

## Highlights

- **Offline, on-device** — fully local on Apple Silicon, **no API key, no network**, from the first launch. **Parakeet** and **Whisper** use Metal. Optional **TinyASR** uses the CPU to transcribe English and Turkish.
- **Two recording modes** — hold the hotkey to talk, or tap once to start and again to stop.
- **Real-time streaming** — with a streaming model (Deepgram Nova-3), words appear and paste as you speak.
- **Sub-second fast** — under **~500 ms** from key release to clipboard, for most models, cloud ones included.
- **Auto-paste** — the transcript pastes into the focused window.
- **Post-processing** — optionally clean up or tighten each transcript before it pastes, with a profile per app. Runs on-device with **Gemma 4 E2B**, or through Groq, OpenAI or your own command. Off by default.
- **Silence detection** — VAD warns when nothing is heard.
- **Providers, switchable at runtime** — local Parakeet, Whisper and TinyASR, plus Groq, OpenAI, Mistral, ElevenLabs and Deepgram, all from the settings window.
- **Cross-platform** — minimal dependencies, pure Go where possible.
  - [x] macOS (Apple Silicon)
  - [ ] Linux — planned
  - [ ] Windows — planned

## Install

1. On an Apple Silicon Mac, [download the latest Zee DMG](https://github.com/sumerc/zee/releases/latest).
2. Quit Zee if it’s running. Open the DMG and drag **Zee** to **Applications**.
   If prompted, choose **Replace**. Your settings and models stay in place.
3. Open **Zee** from **Applications**.

<p align="center">
  <img src="docs/images/install.png" width="600" alt="Drag the Zee icon on the left to the Applications folder on the right.">
</p>

**If macOS cannot verify the developer**, [verify the download](docs/reference.md#verify-the-download).
Then run this once in Terminal and reopen Zee.

```bash
xattr -dr com.apple.quarantine "/Applications/Zee.app"
```

### Set up Zee

1. **Permissions** — Allow microphone access. To use Auto-paste, click **Allow** for access to other apps and enable Zee in System Settings.
2. **Input & shortcut** — Choose a microphone and keep **Option + Space** or record a shortcut.
3. **Dictation test** — Hold the shortcut, speak, then release it. Confirm the transcript and click **Done**.

<p align="center">
  <a href="docs/images/setup-permissions.png"><img src="docs/images/setup-permissions.png" width="49%" alt="Microphone and Device Control and Data Access permissions side by side, with Auto-paste enabled below"></a>
  <a href="docs/images/setup-input.png"><img src="docs/images/setup-input.png" width="49%" alt="Setup with the system default microphone and Option + Space selected"></a>
</p>

Closed Setup early? Choose **Resume Setup…** from the menu bar.
To check microphone and Accessibility access later, open **Settings → Permissions**.
[Troubleshoot permissions](docs/reference.md#troubleshoot-permissions).

### Local models

The DMG includes two speech models. You can dictate offline immediately
without an account, an API key or a separate model download.

| Included model | Best for |
| --- | --- |
| **Parakeet 110M** (default) | Fast English dictation |
| **Whisper large-v3 turbo** | Automatic language detection across 99 languages |

Setup tests your microphone with Whisper. New profiles start dictating with
Parakeet. Upgrades keep your model selection.

For English and Turkish, download **TinyASR** once in **Settings → Transcribe**.
Select it after the download finishes. You can force English or Turkish or
leave it on Auto. All recognition runs locally.

TinyASR Auto uses TinyLID to choose one language per recording. If the
transcript is empty, it tries the other language once. Release the shortcut
and start a new recording when you switch languages. Otherwise Zee can
miss part of the sentence.

Switch models in **Settings → Transcribe**. All other models are optional.
Download **Parakeet v3** there for multilingual dictation or **Gemma 4 E2B**
in **Settings → Post-processing** to rewrite transcripts locally.

## Use

Hold your shortcut to record and release it to transcribe. With Auto-paste
on, Zee pastes the text into the active window. With Auto-paste off, choose
**Copy Last Recorded Text** from the menu bar.

Open **Settings…** in the menu bar to change your microphone, model,
language, shortcut, post-processing or API keys. For cloud transcription,
add a key in **Settings → API keys** and select the provider under
**Transcribe**.

## Update

Choose **Check for Updates…** in the menu bar. When **New version available**
appears, select **Download**. Zee downloads and verifies the full DMG while
you keep dictating. Select **Run in Background** to hide the window. The
menu shows progress and lets you reopen the window. **Cancel** pauses the
download. Choose **Resume Update…** to continue it.

When the update is ready, choose **Install and Restart** or **Later**.
Zee keeps the verified download across restarts. Choose **Check for Newer**
to look for a newer version before you install. If the new download fails
or you cancel it, you can still install the saved version offline.
If you need disk space, choose **Discard…** to remove only the unfinished
newer download.
Zee finishes the current dictation before restarting. It copies only new
or changed bundled models and keeps your settings and optional downloads.
In-app updates need no Terminal commands. If all permissions are still
valid and setup is complete, Zee returns to the menu bar.

## Docs

- [**Reference**](docs/reference.md) — flags, environment variables, config and log
  file layout, building from source, testing and benchmarks.

## About

Started as a vibe-coding project but turned into a standalone app I use daily for all my speech-to-text. Built with AI, ❤️, and care — the kind of polish you get when you actually use the thing you're building.
