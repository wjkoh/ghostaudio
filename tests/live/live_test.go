//go:build live

package live_test

import (
	"context"
	"net/url"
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

func TestLiveHelperResolution(t *testing.T) {
	cfg := config.Default()
	if p, err := cfg.ResolveHelper("yt-dlp"); err == nil {
		t.Logf("yt-dlp resolved at: %s", p)
	} else {
		t.Logf("yt-dlp not installed (optional): %v", err)
	}
}
