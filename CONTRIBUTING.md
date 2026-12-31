# Contributing to GhostAudio

Created: Wednesday, December 30, 2026 at 9:20 PM PST

## Development Setup

1. Install Go 1.24 or newer on macOS, or enter the Nix development shell with `direnv allow`.
2. Run formatting, linting, and race-enabled tests before opening a pull request:

```bash
task fmt
task test
```

## Guidelines

* Keep core playback and clip slicing native to macOS `AudioToolbox` and `AVFoundation` without adding `ffmpeg` or `whisper-cpp` dependencies.
* Never commit personal file paths, private speaker IPs, real home addresses, API keys, or copyrighted audio fixtures. Use synthetic generated test audio in `t.TempDir()`.
* Keep the default MCP tool surface read-only and context-focused.
