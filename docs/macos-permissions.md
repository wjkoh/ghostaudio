# macOS Permissions and Persistent Code Signing

Created: Wednesday, December 30, 2026 at 9:35 PM PST

`ghostaudio` works out of the box in Mac-only mode with zero macOS privacy prompts. Two optional features require one-time grants in System Settings:

## 1. Local Network Access for Sonos S2

When `sonos_enabled: true`, macOS prompts for Local Network permission on first SSDP discovery. Approve `GhostAudio` under System Settings → Privacy & Security → Local Network, and confirm UPnP local control is enabled in the Sonos app.

## 2. Optional Full Disk Access for Apple Podcasts Sync

Reading `~/Library/Group Containers/243LU875E5.groups.com.apple.podcasts/Documents/MTLibrary.sqlite` read-only requires Full Disk Access. To keep Full Disk Access across rebuilds without an Apple Developer ID, create one self-signed code-signing certificate in your login Keychain:

```bash
openssl req -x509 -newkey rsa:2048 -days 3650 \
  -keyout /tmp/ga.key -out /tmp/ga.crt -nodes \
  -subj "/CN=GhostAudio Local CodeSign" \
  -addext "keyUsage=critical,digitalSignature" \
  -addext "extendedKeyUsage=codeSigning"

openssl pkcs12 -export -legacy -in /tmp/ga.crt -inkey /tmp/ga.key \
  -out /tmp/ga.p12 -password pass:temporary

security import /tmp/ga.p12 -k "$HOME/Library/Keychains/login.keychain-db" \
  -P temporary -T /usr/bin/codesign

rm -f /tmp/ga.key /tmp/ga.crt /tmp/ga.p12
```

Open Keychain Access, set **Code Signing** to **Always Trust** on `GhostAudio Local CodeSign`, run `task install`, and grant Full Disk Access once to `~/Applications/GhostAudio.app`.
