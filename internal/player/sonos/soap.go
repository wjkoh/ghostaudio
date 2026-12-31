package sonos

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	AVTransportService       = "urn:schemas-upnp-org:service:AVTransport:1"
	RenderingControlService  = "urn:schemas-upnp-org:service:RenderingControl:1"
	ZoneGroupTopologyService = "urn:schemas-upnp-org:service:ZoneGroupTopology:1"
)

// GroupMember describes one speaker returned by ZoneGroupTopology.GetZoneGroupState.
type GroupMember struct {
	UUID          string
	ZoneName      string
	Location      string
	CoordinatorID string
	IsCoordinator bool
}

// BuildSOAPEnvelope constructs a Sonos UPnP SOAP request body for the given service and action.
func BuildSOAPEnvelope(service, action string, params [][2]string) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
	b.WriteString(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">`)
	b.WriteString(`<s:Body>`)
	fmt.Fprintf(&b, `<u:%s xmlns:u="%s">`, action, service)
	for _, kv := range params {
		fmt.Fprintf(&b, `<%s>`, kv[0])
		if err := xml.EscapeText(&b, []byte(kv[1])); err != nil {
			return nil, fmt.Errorf("escape SOAP param %s: %w", kv[0], err)
		}
		fmt.Fprintf(&b, `</%s>`, kv[0])
	}
	fmt.Fprintf(&b, `</u:%s></s:Body></s:Envelope>`, action)
	return b.Bytes(), nil
}

// BuildDIDLLite creates valid DIDL-Lite metadata for Sonos SetAVTransportURI.
func BuildDIDLLite(streamURL, title, mimeType string) (string, error) {
	if mimeType == "" {
		mimeType = "audio/mpeg"
	}
	var b bytes.Buffer
	b.WriteString(`<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/">`)
	b.WriteString(`<item id="-1" parentID="-1" restricted="0"><dc:title>`)
	if err := xml.EscapeText(&b, []byte(title)); err != nil {
		return "", err
	}
	b.WriteString(`</dc:title><upnp:class>object.item.audioItem.musicTrack</upnp:class><res protocolInfo="http-get:*:`)
	if err := xml.EscapeText(&b, []byte(mimeType)); err != nil {
		return "", err
	}
	b.WriteString(`:*">`)
	if err := xml.EscapeText(&b, []byte(streamURL)); err != nil {
		return "", err
	}
	b.WriteString(`</res></item></DIDL-Lite>`)
	return b.String(), nil
}

// FormatRelTime formats seconds into Sonos UPnP REL_TIME (HH:MM:SS).
func FormatRelTime(sec float64) string {
	if sec < 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
		sec = 0
	}
	total := int(math.Round(sec))
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	return fmt.Sprintf("%02d:%02d:%02d", h, m, s)
}

// FormatSleepTimer formats a duration for Sonos ConfigureSleepTimer, returning
// an empty string to cancel when d <= 0.
func FormatSleepTimer(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	return FormatRelTime(d.Seconds())
}

// JoinCoordinatorURI returns the Sonos x-rincon URI used to join a coordinator group.
func JoinCoordinatorURI(coordinatorUUID string) string {
	trimmed := strings.TrimPrefix(coordinatorUUID, "x-rincon:")
	return "x-rincon:" + trimmed
}

// QueueURI returns the Sonos x-rincon-queue URI used to play multi-track queues
// with gapless transitions and hardware Next/Previous support.
func QueueURI(coordinatorUUID string) string {
	trimmed := strings.TrimPrefix(coordinatorUUID, "x-rincon-queue:")
	trimmed = strings.TrimSuffix(trimmed, "#0")
	return "x-rincon-queue:" + trimmed + "#0"
}

type zoneGroupStateXML struct {
	ZoneGroups []struct {
		Coordinator string `xml:"Coordinator,attr"`
		Members     []struct {
			UUID     string `xml:"UUID,attr"`
			Location string `xml:"Location,attr"`
			ZoneName string `xml:"ZoneName,attr"`
		} `xml:"ZoneGroupMember"`
	} `xml:"ZoneGroups>ZoneGroup"`
}

// ParseZoneGroupState parses the XML payload inside a GetZoneGroupState response
// and resolves each room's active group coordinator.
func ParseZoneGroupState(rawXML string) ([]GroupMember, error) {
	var parsed zoneGroupStateXML
	if err := xml.Unmarshal([]byte(rawXML), &parsed); err != nil {
		return nil, fmt.Errorf("parse ZoneGroupState XML: %w", err)
	}
	var out []GroupMember
	for _, g := range parsed.ZoneGroups {
		for _, m := range g.Members {
			out = append(out, GroupMember{
				UUID:          m.UUID,
				ZoneName:      m.ZoneName,
				Location:      m.Location,
				CoordinatorID: g.Coordinator,
				IsCoordinator: m.UUID == g.Coordinator,
			})
		}
	}
	return out, nil
}
