# GhostAudio

**Your AI agent DJ for Mac and Sonos.**

[![Go Reference](https://pkg.go.dev/badge/github.com/wjkoh/ghostaudio.svg)](https://pkg.go.dev/github.com/wjkoh/ghostaudio)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

Created: Wednesday, December 30, 2026 at 9:20 PM PST · Updated: Thursday, December 31, 2026 at 9:45 AM PST

A macOS-native Go audio daemon, Sonos S2 LAN controller, CLI, Bubble Tea TUI, and read-only MCP server for playing, searching, clipping, and transcribing local FLAC music, M4B audiobooks, podcasts, and YouTube audio tracks.

![GhostAudio TUI and MCP live transcript preview](docs/assets/ghostaudio-tui.png)

## Highlights

* **Zero external media players:** Links macOS `AudioToolbox`, `AVFoundation`, `CoreAudio`, and `CoreMedia` natively for FLAC up to 24-bit 192 kHz, MP3, M4A, M4B chapters, pitch-preserved spoken-word playback speed, and native audio clip slicing with zero `ffmpeg` or `mpv` required.
* **Read-only MCP for AI agents:** Exposes 11 read-only tools for live zone status, catalog search, chapter metadata, recent podcasts, bilingual English and Korean/CJK FTS5 transcript search, live playhead transcript context, and native audio clip slicing over Streamable HTTP at `http://127.0.0.1:7440/mcp` with DNS-rebinding and cross-origin protection.
* **Explicit CLI and TUI for side effects:** Playback, album and multi-track queues, `--repeat` multi-pass looping, Sonos hardware `group` and `ungroup`, volume caps, room policies, live sleep timers, playback completion history, OPML import, one-shot `sync-apple-podcasts`, `stage-yt`, `fetch-yt`, `fetch-episode`, and `transcribe` run through `ghostaudio` CLI verbs and a Bubble Tea TUI.
* **Zero Full Disk Access for the background daemon:** Run `--sonos=false` for 100% loopback Mac-only playback. Podcast subscriptions use standard OPML import, RSS feeds, or the interactive CLI `ghostaudio sync-apple-podcasts`, while Sonos LAN discovery, `yt-dlp`, and `gemini-transcribe-1` cloud transcription are all cleanly optional.

## Quick Start

```bash
# Install via Go or build from source with Nix and direnv
direnv allow
direnv exec . task test
direnv exec . task build

# Verify local environment and optional integrations
./bin/ghostaudio doctor

# Start in Mac-only mode (zero LAN ports opened)
./bin/ghostaudio serve --sonos=false

# Launch the interactive TUI
./bin/ghostaudio tui
```

## Documentation

* [Architecture](docs/architecture.md)
* [Configuration Reference](docs/configuration.md)
* [macOS Permissions](docs/macos-permissions.md)

## Security and Privacy Defaults

* Loopback control routes validate `Host` and reject cross-origin or userinfo-spoofed `Origin` headers.
* LAN media streaming binds only when `--sonos=true` and serves strictly HMAC-tokenized media files.
* User-configured `excluded_roots` are blocked from scanning, downloading, and LAN streaming.
* Cloud transcription defaults to spoken-word `podcast`, `youtube`, and `audiobook` sources; local `music` and `master` files never upload without explicit `--force` consent.

## License

Apache License 2.0. See [LICENSE](LICENSE).
