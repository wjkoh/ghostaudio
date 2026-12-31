package sonos

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSonosClientAndPlayerAgainstMockSpeaker(t *testing.T) {
	var mu sync.Mutex
	var actions []string
	currentURI := "http://192.0.2.10:7441/stream/tok/track.flac"

	mockSpeaker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		soapAction := strings.Trim(r.Header.Get("SOAPACTION"), `"`)
		mu.Lock()
		actions = append(actions, soapAction)
		uri := currentURI
		mu.Unlock()

		w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
		switch {
		case strings.HasSuffix(soapAction, "#GetZoneGroupState"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetZoneGroupStateResponse xmlns:u="urn:schemas-upnp-org:service:ZoneGroupTopology:1"><ZoneGroupState>&lt;ZoneGroupState&gt;&lt;ZoneGroups&gt;&lt;ZoneGroup Coordinator="RINCON_OFFICE01400"&gt;&lt;ZoneGroupMember UUID="RINCON_OFFICE01400" Location="http://192.0.2.20:1400/xml/device_description.xml" ZoneName="Office"/&gt;&lt;/ZoneGroup&gt;&lt;/ZoneGroups&gt;&lt;/ZoneGroupState&gt;</ZoneGroupState></u:GetZoneGroupStateResponse></s:Body></s:Envelope>`))
		case strings.HasSuffix(soapAction, "#GetTransportInfo"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetTransportInfoResponse><CurrentTransportState>PLAYING</CurrentTransportState></u:GetTransportInfoResponse></s:Body></s:Envelope>`))
		case strings.HasSuffix(soapAction, "#GetPositionInfo"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetPositionInfoResponse><TrackDuration>00:05:30</TrackDuration><RelTime>00:01:15</RelTime><TrackURI>` + uri + `</TrackURI></u:GetPositionInfoResponse></s:Body></s:Envelope>`))
		case strings.HasSuffix(soapAction, "#GetVolume"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetVolumeResponse><CurrentVolume>28</CurrentVolume></u:GetVolumeResponse></s:Body></s:Envelope>`))
		case strings.HasSuffix(soapAction, "#Seek"):
			if !strings.Contains(string(body), "<Target>00:02:05</Target>") {
				t.Errorf("unexpected Seek body: %s", string(body))
			}
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:SeekResponse/></s:Body></s:Envelope>`))
		case strings.HasSuffix(soapAction, "#ConfigureSleepTimer"):
			if !strings.Contains(string(body), "<NewSleepTimerDuration>00:20:00</NewSleepTimerDuration>") {
				t.Errorf("unexpected ConfigureSleepTimer body: %s", string(body))
			}
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:ConfigureSleepTimerResponse/></s:Body></s:Envelope>`))
		case strings.HasSuffix(soapAction, "#GetRemainingSleepTimerDuration"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetRemainingSleepTimerDurationResponse><RemainingSleepTimerDuration>00:19:45</RemainingSleepTimerDuration></u:GetRemainingSleepTimerDurationResponse></s:Body></s:Envelope>`))
		default:
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:Ok/></s:Body></s:Envelope>`))
		}
	}))
	defer mockSpeaker.Close()

	client := NewClient()
	ctx := context.Background()

	members, err := client.GetZoneGroupState(ctx, mockSpeaker.URL)
	if err != nil {
		t.Fatalf("GetZoneGroupState: %v", err)
	}
	if len(members) != 1 || members[0].ZoneName != "Office" {
		t.Fatalf("unexpected members: %+v", members)
	}

	// Queue & group SOAP helpers.
	if err := client.RemoveAllTracksFromQueue(ctx, mockSpeaker.URL); err != nil {
		t.Fatalf("RemoveAllTracksFromQueue: %v", err)
	}
	if err := client.AddURIToQueue(ctx, mockSpeaker.URL, currentURI, ""); err != nil {
		t.Fatalf("AddURIToQueue: %v", err)
	}
	if err := client.Next(ctx, mockSpeaker.URL); err != nil {
		t.Fatalf("Next: %v", err)
	}
	if err := client.Previous(ctx, mockSpeaker.URL); err != nil {
		t.Fatalf("Previous: %v", err)
	}
	if err := client.BecomeCoordinatorOfStandaloneGroup(ctx, mockSpeaker.URL); err != nil {
		t.Fatalf("BecomeCoordinatorOfStandaloneGroup: %v", err)
	}
	if err := client.JoinCoordinator(ctx, mockSpeaker.URL, "RINCON_OFFICE01400"); err != nil {
		t.Fatalf("JoinCoordinator: %v", err)
	}

	p := NewPlayer(client, "office", "Office", "RINCON_OFFICE01400", "RINCON_OFFICE01400", mockSpeaker.URL, "")
	if p.ID() != "office" || p.Name() != "Office" || p.Kind() != "sonos" || p.SpeakerHost() == "" {
		t.Fatalf("unexpected player metadata: id=%s name=%s kind=%s host=%s", p.ID(), p.Name(), p.Kind(), p.SpeakerHost())
	}
	if err := p.Play(ctx, currentURI, "Test Track", 125); err != nil {
		t.Fatalf("Play: %v", err)
	}
	p.SetActiveMedia("m-office", "Test Track", "Artist", currentURI)
	if err := p.Seek(ctx, 125); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	if err := p.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := p.Resume(ctx); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := p.SetVolume(ctx, 25); err != nil {
		t.Fatalf("SetVolume: %v", err)
	}
	if err := p.SetRate(ctx, 1.5); err == nil {
		t.Fatalf("expected error for unsupported Sonos SetRate")
	}
	if err := p.SetSleepTimer(ctx, 20*time.Minute); err != nil {
		t.Fatalf("SetSleepTimer: %v", err)
	}

	// Active media matches TrackURI -> returns MediaID/Title/Artist.
	st, err := p.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.State != "PLAYING" || st.MediaID != "m-office" || st.Title != "Test Track" || st.PositionSec != 75 || st.DurationSec != 330 || st.Volume != 28 || st.SleepTimerRemaining != "00:19:45" {
		t.Fatalf("unexpected status: %+v", st)
	}

	// Groupable interface: JoinCoordinator updates coordinator UUID & base URL, LeaveGroup restores standalone.
	if err := p.JoinCoordinator(ctx, "RINCON_LIVING01400", mockSpeaker.URL); err != nil {
		t.Fatalf("JoinCoordinator: %v", err)
	}
	if p.CoordinatorUUID() != "RINCON_LIVING01400" || p.UUID() != "RINCON_OFFICE01400" || p.BaseURL() != mockSpeaker.URL {
		t.Fatalf("unexpected grouped state: uuid=%s coord=%s base=%s", p.UUID(), p.CoordinatorUUID(), p.BaseURL())
	}
	if err := p.LeaveGroup(ctx); err != nil {
		t.Fatalf("LeaveGroup: %v", err)
	}
	if p.CoordinatorUUID() != "RINCON_OFFICE01400" {
		t.Fatalf("expected standalone coordinator after LeaveGroup, got %s", p.CoordinatorUUID())
	}

	// If user switches Sonos to TV/Spotify natively, TrackURI no longer matches -> stale metadata must be suppressed.
	mu.Lock()
	currentURI = "x-sonos-htastream:RINCON_OFFICE01400:spdif"
	mu.Unlock()
	stExternal, err := p.Status(ctx)
	if err != nil {
		t.Fatalf("Status external: %v", err)
	}
	if stExternal.MediaID != "" || stExternal.Title != "" {
		t.Fatalf("expected stale GhostAudio metadata suppressed when TrackURI changed: %+v", stExternal)
	}

	if err := p.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// Helper unit coverage.
	if loc := extractSSDPLocation("HTTP/1.1 200 OK\r\nLOCATION: http://192.0.2.20:1400/xml/device_description.xml\r\n"); loc != "http://192.0.2.20:1400/xml/device_description.xml" {
		t.Fatalf("extractSSDPLocation = %q", loc)
	}
	if guessMimeFromURL("a.flac") != "audio/flac" || guessMimeFromURL("a.m4b") != "audio/mp4" || guessMimeFromURL("a.wav") != "audio/wav" || guessMimeFromURL("a.mp3") != "audio/mpeg" {
		t.Fatalf("unexpected guessMimeFromURL values")
	}
	if ParseRelTime("invalid") != 0 || ParseRelTime("aa:bb:cc") != 0 {
		t.Fatalf("unexpected ParseRelTime fallback")
	}
	if ip, err := LocalIPForSpeaker("127.0.0.1"); err != nil || ip == "" {
		t.Fatalf("LocalIPForSpeaker(127.0.0.1) = (%q, %v)", ip, err)
	}

	mu.Lock()
	gotCount := len(actions)
	mu.Unlock()
	if gotCount < 15 {
		t.Fatalf("expected at least 15 SOAP calls, got %d: %v", gotCount, actions)
	}
}
