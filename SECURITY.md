# Security Policy

Created: Wednesday, December 30, 2026 at 9:20 PM PST

## Security Architecture

* **Loopback isolation:** Control, CLI, TUI, and MCP endpoints bind strictly to `127.0.0.1` and reject non-loopback `Host` headers and cross-origin browser `Origin` headers to defend against DNS rebinding and CSRF.
* **Read-only MCP by default:** Playback, room volume, and subscription mutations stay off MCP unless a user explicitly enables `--mcp-allow-control`.
* **Tokenized LAN media server:** When Sonos streaming is enabled, the LAN HTTP server exposes only files registered with deterministic HMAC-SHA256 tokens derived from a `chmod 600` local key and rejects any path under user-configured `excluded_roots`. When `--sonos=false`, no LAN port is opened.
* **Zero Full Disk Access required:** Podcast sync uses standard OPML files and public RSS feeds rather than reading macOS app group containers.
* **Explicit cloud transcription consent:** Local music and audiobook files are never uploaded automatically to external APIs unless explicitly requested by the user.

## Reporting a Vulnerability

Please report suspected security issues via GitHub Security Advisories on `github.com/wjkoh/ghostaudio` rather than opening a public issue.
