# GhostAudio

Created: Wednesday, December 30, 2026 at 9:20 PM PST

macOS-native Go audio daemon, optional Sonos S2 LAN controller, CLI, TUI, and read-only MCP server for local FLAC music, M4B audiobooks, podcasts, and YouTube audio tracks.

## Highlights

* **Zero external media players:** Links macOS `AudioToolbox`, `AVFoundation`, `CoreAudio`, and `CoreMedia` natively for FLAC up to 24-bit 192 kHz, MP3, M4A, M4B chapters, pitch-preserved spoken-word playback speed, and native audio clip slicing with zero `ffmpeg` or `mpv` required.
* **Read-only MCP for AI agents:** Exposes catalog metadata, recent podcast lookup, transcript search, and audio clip slicing over Streamable HTTP at `http://127.0.0.1:7440/mcp` with DNS-rebinding and cross-origin protection.
* **Explicit CLI and TUI for side effects:** Playback, transport, queue management, volume, room grouping, sleep timers, OPML import, and YouTube fetching run through `ghostaudio` CLI verbs and a Bubble Tea TUI.
* **Works out of the box with zero Full Disk Access:** Run `--sonos=false` for 100% loopback Mac-only playback. Podcast subscriptions use standard OPML import and RSS feeds, and Sonos LAN discovery, `yt-dlp`, and cloud transcription are all cleanly optional.

## Quick Start

```bash
# With Nix and direnv
direnv allow
direnv exec . task test
direnv exec . task build

# Verify local environment and optional integrations
./bin/ghostaudio doctor

# Start in Mac-only mode (zero LAN ports opened)
./bin/ghostaudio serve --sonos=false
```

## Security and Privacy Defaults

* Loopback control routes validate `Host` and reject cross-origin `Origin` headers.
* LAN media streaming binds only when `--sonos=true` and serves strictly HMAC-tokenized media files.
* User-configured `excluded_roots` are blocked from scanning and LAN streaming.
* Cloud transcription defaults to spoken-word `podcast`, `youtube`, and `audiobook` sources; local `music` and `master` files never upload without explicit `--force` consent.

## License

Apache License 2.0. See [LICENSE](LICENSE).
