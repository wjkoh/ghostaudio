# Configuration Reference

Created: Wednesday, December 30, 2026 at 9:35 PM PST

Run `ghostaudio init` to generate `~/.config/ghostaudio/config.yaml`.

## Schema

```yaml
control_addr: "127.0.0.1:7440"
media_addr: "0.0.0.0:7441"
sonos_enabled: true
sonos_hosts: []
state_dir: "/Users/you/.local/state/ghostaudio"
library_roots:
  - "/Users/you/Music"
masters_roots: []
excluded_roots: []
auto_transcribe_sources:
  - "podcast"
  - "youtube"
  - "audiobook"
gemini_key_file: ""
max_transcribe_minutes_per_day: 240
zone_policies:
  mac-local:
    max_volume: 90
  bedroom:
    max_volume: 45
    default_sleep_timer_mins: 20
    quiet_hours:
      enabled: true
      start_hour: 23
      end_hour: 7
```

## Environment Variables

* `GEMINI_API_KEY`: Paid Gemini API key used by Tier 2 `gemini-transcribe-1`. Takes precedence over `gemini_key_file`.
