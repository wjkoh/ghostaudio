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

	mockSpeaker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		soapAction := strings.Trim(r.Header.Get("SOAPACTION"), `"`)
		mu.Lock()
		actions = append(actions, soapAction)
		mu.Unlock()

		w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
		switch {
		case strings.HasSuffix(soapAction, "#GetZoneGroupState"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetZoneGroupStateResponse xmlns:u="urn:schemas-upnp-org:service:ZoneGroupTopology:1"><ZoneGroupState>&lt;ZoneGroupState&gt;&lt;ZoneGroups&gt;&lt;ZoneGroup Coordinator="RINCON_OFFICE01400"&gt;&lt;ZoneGroupMember UUID="RINCON_OFFICE01400" Location="http://192.0.2.20:1400/xml/device_description.xml" ZoneName="Office"/&gt;&lt;/ZoneGroup&gt;&lt;/ZoneGroups&gt;&lt;/ZoneGroupState&gt;</ZoneGroupState></u:GetZoneGroupStateResponse></s:Body></s:Envelope>`))
		case strings.HasSuffix(soapAction, "#GetTransportInfo"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetTransportInfoResponse><CurrentTransportState>PLAYING</CurrentTransportState></u:GetTransportInfoResponse></s:Body></s:Envelope>`))
		case strings.HasSuffix(soapAction, "#GetPositionInfo"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetPositionInfoResponse><TrackDuration>00:05:30</TrackDuration><RelTime>00:01:15</RelTime><TrackURI>http://192.0.2.10:7441/stream/tok/track.flac</TrackURI></u:GetPositionInfoResponse></s:Body></s:Envelope>`))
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

	p := NewPlayer(client, "office", "Office", "RINCON_OFFICE01400", "RINCON_OFFICE01400", mockSpeaker.URL, mockSpeaker.URL)
	if err := p.Play(ctx, "http://192.0.2.10:7441/stream/tok/track.flac", "Test Track", 125); err != nil {
		t.Fatalf("Play: %v", err)
	}
	if err := p.SetVolume(ctx, 25); err != nil {
		t.Fatalf("SetVolume: %v", err)
	}
	if err := p.SetSleepTimer(ctx, 20*time.Minute); err != nil {
		t.Fatalf("SetSleepTimer: %v", err)
	}

	st, err := p.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.State != "PLAYING" || st.PositionSec != 75 || st.DurationSec != 330 || st.Volume != 28 {
		t.Fatalf("unexpected status: %+v", st)
	}

	mu.Lock()
	gotCount := len(actions)
	mu.Unlock()
	if gotCount < 8 {
		t.Fatalf("expected at least 8 SOAP calls, got %d: %v", gotCount, actions)
	}
}
