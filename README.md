<p align="center">
  <img src="packaging/appicon.svg" alt="" width="112"><br>
  <strong>Zee</strong><br><br>
  Voice transcription that stays out of your way.<br>
  <strong>Private. Offline. Instant.</strong><br>
  Or use your own API key with one of five cloud providers.<br><br>
  <a href="https://github.com/sumerc/zee/releases"><strong>Download for macOS</strong></a> ·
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
      Choose Whisper to detect your language automatically.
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

- **Offline, on-device** — fully local on Apple Silicon, **no API key, no network**, from the first launch. Two Metal-accelerated engines: **Parakeet** for fast English, **Whisper** large-v3 turbo for **~99** languages with auto-detect.
- **Two recording modes** — hold the hotkey to talk, or tap once to start and again to stop.
- **Real-time streaming** — with a streaming model (Deepgram Nova-3), words appear and paste as you speak.
- **Sub-second fast** — under **~500 ms** from key release to clipboard, for most models, cloud ones included.
- **Auto-paste** — the transcript pastes into the focused window.
- **Post-processing** — optionally clean up or tighten each transcript before it pastes, with a profile per app. Runs on-device with **Gemma 4 E2B**, or through Groq, OpenAI or your own command. Off by default.
- **Silence detection** — VAD warns when nothing is heard.
- **Providers, switchable at runtime** — local Parakeet and Whisper, plus Groq, OpenAI, Mistral, ElevenLabs and Deepgram, all from the settings window.
- **Cross-platform** — minimal dependencies, pure Go where possible.
  - [x] macOS (Apple Silicon)
  - [ ] Linux — planned
  - [ ] Windows — planned

## Install

1. On an Apple Silicon Mac, download **`Zee-<version>.dmg`** from
   [Releases](https://github.com/sumerc/zee/releases). The setup window and
   bundled speech models are available from **v0.6.0-rc.1** onward.
2. Quit Zee if it’s running. Open the DMG and drag **Zee** to **Applications**.
   Choose **Replace** if you already have Zee.
3. Open **Zee** from **Applications**.

<p align="center">
  <img src="docs/images/install.png" width="600" alt="Drag the Zee icon on the left to the Applications folder on the right.">
</p>

Replacing Zee keeps your settings and downloaded models. If macOS asks
for access again, Zee loads your saved choices. Restore the missing
permissions and confirm a short dictation test.

### If macOS cannot verify the developer

Zee uses an ad-hoc signature. Apple has not notarized it, so macOS may
block the first launch. Proceed only if you trust the source and the DMG’s
SHA-256 matches its entry in `checksums.txt` on the release page.

Choose [**System Settings → Privacy & Security → Open Anyway**](https://support.apple.com/en-us/102445).
Alternatively, run this command once in Terminal to remove the quarantine
attribute from Zee only, then reopen Zee.

```bash
xattr -dr com.apple.quarantine "/Applications/Zee.app"
```

### Set up Zee

1. **Permissions** — Allow Microphone. For Auto-paste, click **Allow** and
   enable Zee in the privacy pane shown in Setup. If Zee is missing, click
   **+** and select **Zee** in **Applications**. You can also drag the
   floating icon into the list. If Zee is already enabled but Auto-paste
   still has no access, select Zee, click **−**, drag Zee back into the
   list and enable it again.
2. **Microphone & Shortcut** — Choose the microphone you want to use.
   Keep **Option + Space** or click **Record shortcut** to set your own.
3. **Test** — Hold the shortcut, speak, then release it. Check the
   transcript and select **Yes, that’s right** or **Try again**.

<p align="center">
  <a href="docs/images/setup-input.png"><img src="docs/images/setup-input.png" width="600" alt="Microphone and Shortcut in Setup with MacBook Pro Microphone and Option + Space selected"></a>
</p>

On **You’re all set!**, click **Done** to save your choices and start
dictating. If you close Setup early, choose **Resume Setup…** in the
menu bar. Zee keeps your choices and checks permissions again. You still
need to complete the test.

On macOS Tahoe, the pane is [**Accessibility**](https://support.apple.com/guide/mac-help/allow-accessibility-apps-to-access-your-mac-mh43185/mac).
On macOS 27, look for **Device Control and Data Access**. Starting with
[macOS 27.3](https://developer.apple.com/news/?id=oqng0zjk), use
**System & App Protection Override** for app control. You can leave
Auto-paste off and copy transcripts from the menu bar.

### Local models

The DMG includes both speech models. You can dictate offline immediately
without an account, an API key or a separate model download.

| Included model | Best for |
| --- | --- |
| **Whisper large-v3 turbo** (default) | Automatic language detection across 99 languages |
| **Parakeet 110M** | Fast English dictation |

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

<p align="center">
  <a href="https://github.com/sumerc/zee/actions/workflows/ci.yml"><img src="https://github.com/sumerc/zee/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="https://github.com/sumerc/zee/releases/latest"><img src="https://img.shields.io/github/v/release/sumerc/zee?color=success" alt="Latest release"></a>
  <img src="https://img.shields.io/github/go-mod/go-version/sumerc/zee?logo=go&logoColor=white&color=00ADD8" alt="Go version">
  <img src="https://img.shields.io/badge/platform-macOS-lightgrey?logo=apple" alt="macOS">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-blue" alt="MIT License"></a>
  <a href="https://freepalestine.dev"><img src="https://freepalestine.dev/badge?t=d&u=0&r=1" alt="From the river to the sea, Palestine will be free"></a>
</p>
