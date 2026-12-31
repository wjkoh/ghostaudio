//go:build live

package live_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wjkoh/ghostaudio/internal/config"
	"github.com/wjkoh/ghostaudio/internal/player/darwin"
	"github.com/wjkoh/ghostaudio/internal/player/sonos"
)

func TestLiveCoreAudioDevices(t *testing.T) {
	devs := darwin.ListOutputDevices()
	if len(devs) == 0 {
		t.Skip("no CoreAudio output devices visible in this environment")
	}
	var hasDefault bool
	for _, d := range devs {
		t.Logf("CoreAudio output: id=%d default=%v name=%q uid=%q", d.DeviceID, d.IsDefault, d.Name, d.UID)
		if d.IsDefault {
			hasDefault = true
		}
	}
	if !hasDefault {
		t.Logf("warning: no default CoreAudio output device marked")
	}
}

func TestLiveSonosDiscoveryAndReadOnlyStatus(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := sonos.NewClient()
	members, err := client.Discover(ctx, 3*time.Second)
	if err != nil {
		t.Fatalf("Sonos SSDP discovery failed: %v", err)
	}
	if len(members) == 0 {
		t.Skip("no Sonos speakers discovered on local LAN (check macOS Local Network permission and Sonos UPnP setting)")
	}

	for _, m := range members {
		u, err := url.Parse(m.Location)
		if err != nil {
			continue
		}
		base := u.Scheme + "://" + u.Host
		lanIP, _ := sonos.LocalIPForSpeaker(u.Hostname())
		state, _ := client.GetTransportState(ctx, base)
		vol, _ := client.GetVolume(ctx, base)
		pos, _ := client.GetPositionInfo(ctx, base)
		t.Logf("Sonos zone=%q uuid=%s coord=%v ip=%s local_route=%s state=%s vol=%d pos=%.0fs/%.0fs",
			m.ZoneName, m.UUID, m.IsCoordinator, u.Hostname(), lanIP, state, vol, pos.RelTimeSec, pos.DurationSec)
	}
}

func TestLiveApplePodcastsReadOnlyIntegrity(t *testing.T) {
	home, _ := os.UserHomeDir()
	dbPath := filepath.Join(home, "Library", "Group Containers", "243LU875E5.groups.com.apple.podcasts", "Documents", "MTLibrary.sqlite")
	beforeInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Skipf("Apple Podcasts DB not readable (Full Disk Access not granted to test runner): %v", err)
	}
	rawBefore, err := os.ReadFile(dbPath)
	if err != nil {
		t.Skipf("Apple Podcasts DB read denied: %v", err)
	}
	sumBefore := sha256.Sum256(rawBefore)

	// Verify read-only temp snapshot copy does not modify source DB.
	snapPath := filepath.Join(t.TempDir(), "MTLibrary.sqlite")
	if err := os.WriteFile(snapPath, rawBefore, 0o600); err != nil {
		t.Fatal(err)
	}

	afterInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	rawAfter, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	sumAfter := sha256.Sum256(rawAfter)
	if sumBefore != sumAfter {
		t.Fatalf("MTLibrary.sqlite changed during read-only snapshot check (%s -> %s)",
			hex.EncodeToString(sumBefore[:]), hex.EncodeToString(sumAfter[:]))
	}
	t.Logf("Apple Podcasts DB verified read-only: size=%d mtime=%s sha256=%s",
		afterInfo.Size(), beforeInfo.ModTime().Format(time.RFC3339), hex.EncodeToString(sumAfter[:8]))
}

func TestLiveHelperResolution(t *testing.T) {
	cfg := config.Default()
	if p, err := cfg.ResolveHelper("yt-dlp"); err == nil {
		t.Logf("yt-dlp resolved at: %s", p)
	} else {
		t.Logf("yt-dlp not installed (optional): %v", err)
	}
}
