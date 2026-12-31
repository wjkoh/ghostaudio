# Architecture Overview

Created: Wednesday, December 30, 2026 at 9:35 PM PST

`ghostaudio` separates read-only agent context from explicit playback side effects inside one persistent macOS Go daemon:

* **Loopback Control and Read-Only MCP:** `127.0.0.1:7440` serves `/mcp` via Streamable HTTP and `/api/v1/*` for CLI verbs and the Bubble Tea TUI, guarded against DNS rebinding and cross-origin browser requests.
* **Native macOS Audio Engine:** `ExtAudioFile` decodes FLAC, MP3, M4A, M4B, and WAV into a lock-free C11 SPSC ring buffer feeding `kAudioUnitSubType_NewTimePitch` and CoreAudio output with zero Go runtime calls on real-time audio threads. `AVAsset` and `AVAssetExportSession` handle chapters and `.m4a` clip slicing off the audio thread.
* **Pure-Go Sonos S2 Control:** SSDP multicast discovery, UDP route probing for routable LAN IPv4 addresses, UPnP SOAP on TCP port 1400, and an HMAC-tokenized HTTP range streamer on port 7441 active only when Sonos is enabled.
* **Bilingual SQLite FTS5 Store:** WAL-mode SQLite combines `unicode61` for English word matching and `trigram` for CJK and Korean agglutinative substring queries across Tier 1 free transcripts and opt-in Tier 2 `gemini-transcribe-1`.
