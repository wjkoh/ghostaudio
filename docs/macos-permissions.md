# macOS Permissions

Created: Wednesday, December 30, 2026 at 9:35 PM PST

Last Updated: Wednesday, December 30, 2026 at 10:02 PM PST

`ghostaudio` requires **zero Full Disk Access** and **zero custom Keychain certificates**.

## Local Network Access for Optional Sonos S2 Control

* When `sonos_enabled: false`, `ghostaudio` stays strictly on loopback `127.0.0.1` and triggers zero macOS privacy prompts.
* When `sonos_enabled: true`, macOS prompts once for Local Network access on first Sonos discovery. Approve `GhostAudio` under System Settings → Privacy & Security → Local Network, and confirm UPnP local control is enabled in the Sonos app.
