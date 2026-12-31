package sonos

import (
	"strings"
	"testing"
	"time"
)

func TestFormatRelTimeAndSleepTimer(t *testing.T) {
	if got := FormatRelTime(3661.4); got != "01:01:01" {
		t.Fatalf("FormatRelTime = %q, want 01:01:01", got)
	}
	if got := FormatRelTime(-5); got != "00:00:00" {
		t.Fatalf("FormatRelTime(-5) = %q, want 00:00:00", got)
	}
	if got := FormatSleepTimer(20 * time.Minute); got != "00:20:00" {
		t.Fatalf("FormatSleepTimer(20m) = %q, want 00:20:00", got)
	}
	if got := FormatSleepTimer(0); got != "" {
		t.Fatalf("FormatSleepTimer(0) = %q, want empty", got)
	}
}

func TestBuildDIDLLiteAndSOAPEscaping(t *testing.T) {
	didl, err := BuildDIDLLite("http://192.0.2.10:7441/stream/abc/track.flac", "Sample Audio & 낭독회", "audio/flac")
	if err != nil {
		t.Fatalf("BuildDIDLLite error: %v", err)
	}
	if !strings.Contains(didl, "Sample Audio &amp; 낭독회") {
		t.Fatalf("expected escaped non-ASCII title in DIDL-Lite, got: %s", didl)
	}
	env, err := BuildSOAPEnvelope(AVTransportService, "SetAVTransportURI", [][2]string{
		{"InstanceID", "0"},
		{"CurrentURI", "http://192.0.2.10:7441/stream/abc/track.flac"},
		{"CurrentURIMetaData", didl},
	})
	if err != nil {
		t.Fatalf("BuildSOAPEnvelope error: %v", err)
	}
	if !strings.Contains(string(env), "&lt;DIDL-Lite") {
		t.Fatalf("expected nested DIDL-Lite XML to be escaped inside SOAP body")
	}
}

func TestParseZoneGroupState(t *testing.T) {
	sample := `<ZoneGroupState><ZoneGroups>
		<ZoneGroup Coordinator="RINCON_OFFICE01400" ID="RINCON_OFFICE01400:1">
			<ZoneGroupMember UUID="RINCON_OFFICE01400" Location="http://192.0.2.20:1400/xml/device_description.xml" ZoneName="Office"/>
			<ZoneGroupMember UUID="RINCON_LIVING01400" Location="http://192.0.2.21:1400/xml/device_description.xml" ZoneName="Living Room"/>
		</ZoneGroup>
	</ZoneGroups></ZoneGroupState>`

	members, err := ParseZoneGroupState(sample)
	if err != nil {
		t.Fatalf("ParseZoneGroupState error: %v", err)
	}
	if len(members) != 2 {
		t.Fatalf("got %d members, want 2", len(members))
	}
	if !members[0].IsCoordinator || members[0].ZoneName != "Office" {
		t.Fatalf("expected Office to be coordinator: %+v", members[0])
	}
	if members[1].IsCoordinator || members[1].CoordinatorID != "RINCON_OFFICE01400" {
		t.Fatalf("expected Living Room to point to Office coordinator: %+v", members[1])
	}
	if got := JoinCoordinatorURI(members[0].UUID); got != "x-rincon:RINCON_OFFICE01400" {
		t.Fatalf("JoinCoordinatorURI = %q", got)
	}
	if got := QueueURI(members[0].UUID); got != "x-rincon-queue:RINCON_OFFICE01400#0" {
		t.Fatalf("QueueURI = %q", got)
	}
}
