package sonos

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wjkoh/ghostaudio/internal/api"
)

const (
	ssdpMulticastAddr = "239.255.255.250:1900"
	sonosSearchTarget = "urn:schemas-upnp-org:device:ZonePlayer:1"
)

// Client sends local UPnP SOAP requests to Sonos S2 speakers on TCP port 1400.
type Client struct {
	HTTP *http.Client
}

// NewClient creates a Sonos UPnP SOAP client with sane local-LAN timeouts.
func NewClient() *Client {
	return &Client{
		HTTP: &http.Client{Timeout: 5 * time.Second},
	}
}

// LocalIPForSpeaker determines the exact routable local IPv4 address on this
// machine for reaching speakerIP using a UDP route probe (handles Tailscale and
// multi-homed interfaces cleanly without guessing en0).
func LocalIPForSpeaker(speakerIP string) (string, error) {
	conn, err := net.DialTimeout("udp4", net.JoinHostPort(speakerIP, "1400"), 2*time.Second)
	if err != nil {
		return "", fmt.Errorf("route probe to %s: %w", speakerIP, err)
	}
	defer conn.Close()
	udpAddr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || udpAddr.IP == nil {
		return "", fmt.Errorf("unexpected local addr %v", conn.LocalAddr())
	}
	return udpAddr.IP.String(), nil
}

// Discover sends SSDP M-SEARCH probes on LAN and resolves the full Sonos room
// topology via ZoneGroupTopology.GetZoneGroupState.
func (c *Client) Discover(ctx context.Context, timeout time.Duration) ([]GroupMember, error) {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	mcastAddr, err := net.ResolveUDPAddr("udp4", ssdpMulticastAddr)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return nil, fmt.Errorf("listen SSDP UDP: %w", err)
	}
	defer conn.Close()

	req := "M-SEARCH * HTTP/1.1\r\n" +
		"HOST: " + ssdpMulticastAddr + "\r\n" +
		"MAN: \"ssdp:discover\"\r\n" +
		"MX: 2\r\n" +
		"ST: " + sonosSearchTarget + "\r\n\r\n"
	if _, err := conn.WriteToUDP([]byte(req), mcastAddr); err != nil {
		return nil, fmt.Errorf("send SSDP M-SEARCH: %w", err)
	}

	deadline := time.Now().Add(timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetReadDeadline(deadline)

	seenHosts := make(map[string]struct{})
	buf := make([]byte, 4096)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		if loc := extractSSDPLocation(string(buf[:n])); loc != "" {
			if u, err := url.Parse(loc); err == nil && u.Host != "" {
				seenHosts[u.Scheme+"://"+u.Host] = struct{}{}
			}
		}
	}

	for baseURL := range seenHosts {
		members, err := c.GetZoneGroupState(ctx, baseURL)
		if err == nil && len(members) > 0 {
			return members, nil
		}
	}
	return nil, nil
}

func extractSSDPLocation(packet string) string {
	sc := bufio.NewScanner(strings.NewReader(packet))
	for sc.Scan() {
		line := sc.Text()
		if len(line) > 9 && strings.EqualFold(line[:9], "LOCATION:") {
			return strings.TrimSpace(line[9:])
		}
	}
	return ""
}

func (c *Client) soapCall(ctx context.Context, baseURL, controlPath, service, action string, params [][2]string) ([]byte, error) {
	body, err := BuildSOAPEnvelope(service, action, params)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(baseURL, "/") + controlPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPACTION", fmt.Sprintf(`"%s#%s"`, service, action))

	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sonos SOAP %s %s: %w", action, endpoint, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("sonos SOAP %s HTTP %d: %s", action, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return respBody, nil
}

// GetZoneGroupState fetches the active Sonos household topology and coordinators.
func (c *Client) GetZoneGroupState(ctx context.Context, baseURL string) ([]GroupMember, error) {
	raw, err := c.soapCall(ctx, baseURL, "/ZoneGroupTopology/Control", ZoneGroupTopologyService, "GetZoneGroupState", nil)
	if err != nil {
		return nil, err
	}
	inner := extractXMLTag(raw, "ZoneGroupState")
	if inner == "" {
		return nil, fmt.Errorf("missing ZoneGroupState payload in SOAP response")
	}
	return ParseZoneGroupState(inner)
}

func (c *Client) SetAVTransportURI(ctx context.Context, baseURL, uri, metaData string) error {
	_, err := c.soapCall(ctx, baseURL, "/MediaRenderer/AVTransport/Control", AVTransportService, "SetAVTransportURI", [][2]string{
		{"InstanceID", "0"},
		{"CurrentURI", uri},
		{"CurrentURIMetaData", metaData},
	})
	return err
}

func (c *Client) RemoveAllTracksFromQueue(ctx context.Context, baseURL string) error {
	_, err := c.soapCall(ctx, baseURL, "/MediaRenderer/AVTransport/Control", AVTransportService, "RemoveAllTracksFromQueue", [][2]string{
		{"InstanceID", "0"},
	})
	return err
}

func (c *Client) AddURIToQueue(ctx context.Context, baseURL, uri, metaData string) error {
	_, err := c.soapCall(ctx, baseURL, "/MediaRenderer/AVTransport/Control", AVTransportService, "AddURIToQueue", [][2]string{
		{"InstanceID", "0"},
		{"EnqueuedURI", uri},
		{"EnqueuedURIMetaData", metaData},
		{"DesiredFirstTrackNumberEnqueued", "0"},
		{"EnqueueAsNext", "0"},
	})
	return err
}

func (c *Client) Play(ctx context.Context, baseURL string) error {
	_, err := c.soapCall(ctx, baseURL, "/MediaRenderer/AVTransport/Control", AVTransportService, "Play", [][2]string{
		{"InstanceID", "0"},
		{"Speed", "1"},
	})
	return err
}

func (c *Client) Pause(ctx context.Context, baseURL string) error {
	_, err := c.soapCall(ctx, baseURL, "/MediaRenderer/AVTransport/Control", AVTransportService, "Pause", [][2]string{
		{"InstanceID", "0"},
	})
	return err
}

func (c *Client) Stop(ctx context.Context, baseURL string) error {
	_, err := c.soapCall(ctx, baseURL, "/MediaRenderer/AVTransport/Control", AVTransportService, "Stop", [][2]string{
		{"InstanceID", "0"},
	})
	return err
}

func (c *Client) Next(ctx context.Context, baseURL string) error {
	_, err := c.soapCall(ctx, baseURL, "/MediaRenderer/AVTransport/Control", AVTransportService, "Next", [][2]string{
		{"InstanceID", "0"},
	})
	return err
}

func (c *Client) Previous(ctx context.Context, baseURL string) error {
	_, err := c.soapCall(ctx, baseURL, "/MediaRenderer/AVTransport/Control", AVTransportService, "Previous", [][2]string{
		{"InstanceID", "0"},
	})
	return err
}

func (c *Client) Seek(ctx context.Context, baseURL string, sec float64) error {
	_, err := c.soapCall(ctx, baseURL, "/MediaRenderer/AVTransport/Control", AVTransportService, "Seek", [][2]string{
		{"InstanceID", "0"},
		{"Unit", "REL_TIME"},
		{"Target", FormatRelTime(sec)},
	})
	return err
}

func (c *Client) ConfigureSleepTimer(ctx context.Context, baseURL string, d time.Duration) error {
	_, err := c.soapCall(ctx, baseURL, "/MediaRenderer/AVTransport/Control", AVTransportService, "ConfigureSleepTimer", [][2]string{
		{"InstanceID", "0"},
		{"NewSleepTimerDuration", FormatSleepTimer(d)},
	})
	return err
}

// GetRemainingSleepTimerDuration returns the speaker's live HH:MM:SS sleep
// timer countdown, or empty string when no timer is active.
func (c *Client) GetRemainingSleepTimerDuration(ctx context.Context, baseURL string) (string, error) {
	raw, err := c.soapCall(ctx, baseURL, "/MediaRenderer/AVTransport/Control", AVTransportService, "GetRemainingSleepTimerDuration", [][2]string{
		{"InstanceID", "0"},
	})
	if err != nil {
		return "", err
	}
	rem := strings.TrimSpace(extractXMLTag(raw, "RemainingSleepTimerDuration"))
	if rem == "" || rem == "00:00:00" || rem == "0:00:00" {
		return "", nil
	}
	return rem, nil
}

func (c *Client) BecomeCoordinatorOfStandaloneGroup(ctx context.Context, baseURL string) error {
	_, err := c.soapCall(ctx, baseURL, "/MediaRenderer/AVTransport/Control", AVTransportService, "BecomeCoordinatorOfStandaloneGroup", [][2]string{
		{"InstanceID", "0"},
	})
	return err
}

func (c *Client) JoinCoordinator(ctx context.Context, memberBaseURL, coordinatorUUID string) error {
	return c.SetAVTransportURI(ctx, memberBaseURL, JoinCoordinatorURI(coordinatorUUID), "")
}

func (c *Client) SetVolume(ctx context.Context, baseURL string, volume int) error {
	_, err := c.soapCall(ctx, baseURL, "/MediaRenderer/RenderingControl/Control", RenderingControlService, "SetVolume", [][2]string{
		{"InstanceID", "0"},
		{"Channel", "Master"},
		{"DesiredVolume", strconv.Itoa(volume)},
	})
	return err
}

func (c *Client) GetVolume(ctx context.Context, baseURL string) (int, error) {
	raw, err := c.soapCall(ctx, baseURL, "/MediaRenderer/RenderingControl/Control", RenderingControlService, "GetVolume", [][2]string{
		{"InstanceID", "0"},
		{"Channel", "Master"},
	})
	if err != nil {
		return 0, err
	}
	v := extractXMLTag(raw, "CurrentVolume")
	return strconv.Atoi(strings.TrimSpace(v))
}

func (c *Client) GetTransportState(ctx context.Context, baseURL string) (string, error) {
	raw, err := c.soapCall(ctx, baseURL, "/MediaRenderer/AVTransport/Control", AVTransportService, "GetTransportInfo", [][2]string{
		{"InstanceID", "0"},
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(extractXMLTag(raw, "CurrentTransportState")), nil
}

// PositionInfo captures current track playhead and duration from GetPositionInfo.
type PositionInfo struct {
	TrackURI    string
	RelTimeSec  float64
	DurationSec float64
}

func (c *Client) GetPositionInfo(ctx context.Context, baseURL string) (PositionInfo, error) {
	raw, err := c.soapCall(ctx, baseURL, "/MediaRenderer/AVTransport/Control", AVTransportService, "GetPositionInfo", [][2]string{
		{"InstanceID", "0"},
	})
	if err != nil {
		return PositionInfo{}, err
	}
	return PositionInfo{
		TrackURI:    strings.TrimSpace(extractXMLTag(raw, "TrackURI")),
		RelTimeSec:  ParseRelTime(extractXMLTag(raw, "RelTime")),
		DurationSec: ParseRelTime(extractXMLTag(raw, "TrackDuration")),
	}, nil
}

// ParseRelTime parses Sonos HH:MM:SS timestamps into seconds.
func ParseRelTime(s string) float64 {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 3 {
		return 0
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	sec, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return 0
	}
	return float64(h*3600 + m*60 + sec)
}

func extractXMLTag(raw []byte, localName string) string {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == localName {
			var content string
			if err := dec.DecodeElement(&content, &se); err == nil {
				return content
			}
			return ""
		}
	}
}

// Player implements player.ZonePlayer for one Sonos S2 room.
type Player struct {
	client             *Client
	id                 string
	name               string
	uuid               string
	coordinatorUUID    string
	speakerBaseURL     string
	coordinatorBaseURL string

	mu              sync.RWMutex
	activeMediaID   string
	activeTitle     string
	activeArtist    string
	activeStreamURL string
}

// NewPlayer creates a Sonos ZonePlayer. AVTransport actions route to
// coordinatorBaseURL while RenderingControl volume routes to speakerBaseURL.
func NewPlayer(client *Client, id, name, uuid, coordinatorUUID, speakerBaseURL, coordinatorBaseURL string) *Player {
	if coordinatorBaseURL == "" {
		coordinatorBaseURL = speakerBaseURL
	}
	return &Player{
		client:             client,
		id:                 id,
		name:               name,
		uuid:               uuid,
		coordinatorUUID:    coordinatorUUID,
		speakerBaseURL:     speakerBaseURL,
		coordinatorBaseURL: coordinatorBaseURL,
	}
}

func (p *Player) ID() string   { return p.id }
func (p *Player) Name() string { return p.name }
func (p *Player) Kind() string { return "sonos" }

// UUID returns the Sonos speaker's RINCON identifier.
func (p *Player) UUID() string { return p.uuid }

// BaseURL returns the speaker's local UPnP HTTP endpoint.
func (p *Player) BaseURL() string { return p.speakerBaseURL }

// CoordinatorUUID returns the active group coordinator's RINCON identifier.
func (p *Player) CoordinatorUUID() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.coordinatorUUID
}

func (p *Player) coordinatorBase() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.coordinatorBaseURL
}

// JoinCoordinator hardware-groups this speaker onto another Sonos room's coordinator.
func (p *Player) JoinCoordinator(ctx context.Context, coordinatorUUID, coordinatorBaseURL string) error {
	if coordinatorUUID == "" {
		return fmt.Errorf("coordinator UUID is required")
	}
	if err := p.client.JoinCoordinator(ctx, p.speakerBaseURL, coordinatorUUID); err != nil {
		return err
	}
	p.mu.Lock()
	p.coordinatorUUID = coordinatorUUID
	if coordinatorBaseURL != "" {
		p.coordinatorBaseURL = coordinatorBaseURL
	}
	p.mu.Unlock()
	return nil
}

// LeaveGroup ungroups this speaker so it becomes its own standalone coordinator.
func (p *Player) LeaveGroup(ctx context.Context) error {
	if err := p.client.BecomeCoordinatorOfStandaloneGroup(ctx, p.speakerBaseURL); err != nil {
		return err
	}
	p.mu.Lock()
	p.coordinatorUUID = p.uuid
	p.coordinatorBaseURL = p.speakerBaseURL
	p.mu.Unlock()
	return nil
}

// SpeakerHost returns the speaker's IP/host for LAN route probing.
func (p *Player) SpeakerHost() string {
	u, err := url.Parse(p.coordinatorBase())
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// SetActiveMedia records the catalog metadata associated with the current
// GhostAudio stream playing on this Sonos zone.
func (p *Player) SetActiveMedia(mediaID, title, artist, streamURL string) {
	p.mu.Lock()
	p.activeMediaID = mediaID
	p.activeTitle = title
	p.activeArtist = artist
	p.activeStreamURL = streamURL
	p.mu.Unlock()
}

func (p *Player) Play(ctx context.Context, streamURL string, title string, startSec float64) error {
	didl, err := BuildDIDLLite(streamURL, title, guessMimeFromURL(streamURL))
	if err != nil {
		return err
	}
	coordBase := p.coordinatorBase()
	if err := p.client.SetAVTransportURI(ctx, coordBase, streamURL, didl); err != nil {
		return err
	}
	if err := p.client.Play(ctx, coordBase); err != nil {
		return err
	}
	p.mu.Lock()
	p.activeTitle = title
	p.activeStreamURL = streamURL
	p.mu.Unlock()
	if startSec > 0 {
		return p.client.Seek(ctx, coordBase, startSec)
	}
	return nil
}

func (p *Player) Pause(ctx context.Context) error  { return p.client.Pause(ctx, p.coordinatorBase()) }
func (p *Player) Resume(ctx context.Context) error { return p.client.Play(ctx, p.coordinatorBase()) }
func (p *Player) Stop(ctx context.Context) error {
	p.mu.Lock()
	p.activeMediaID = ""
	p.activeTitle = ""
	p.activeArtist = ""
	p.activeStreamURL = ""
	coordBase := p.coordinatorBaseURL
	p.mu.Unlock()
	return p.client.Stop(ctx, coordBase)
}
func (p *Player) Seek(ctx context.Context, sec float64) error {
	return p.client.Seek(ctx, p.coordinatorBase(), sec)
}
func (p *Player) SetVolume(ctx context.Context, volume int) error {
	return p.client.SetVolume(ctx, p.speakerBaseURL, volume)
}
func (p *Player) SetRate(_ context.Context, _ float64) error {
	return fmt.Errorf("Sonos hardware UPnP does not support variable playback speed")
}
func (p *Player) SetSleepTimer(ctx context.Context, d time.Duration) error {
	return p.client.ConfigureSleepTimer(ctx, p.coordinatorBase(), d)
}

func (p *Player) Status(ctx context.Context) (api.ZoneStatus, error) {
	coordBase := p.coordinatorBase()
	state, err := p.client.GetTransportState(ctx, coordBase)
	if err != nil {
		return api.ZoneStatus{}, err
	}
	pos, _ := p.client.GetPositionInfo(ctx, coordBase)
	vol, _ := p.client.GetVolume(ctx, p.speakerBaseURL)
	sleepRem, _ := p.client.GetRemainingSleepTimerDuration(ctx, coordBase)

	p.mu.RLock()
	mediaID := p.activeMediaID
	title := p.activeTitle
	artist := p.activeArtist
	streamURL := p.activeStreamURL
	coordUUID := p.coordinatorUUID
	p.mu.RUnlock()

	// Only attach GhostAudio metadata when Sonos is still playing the stream
	// we queued (ignore if the user switched the speaker to TV or another app).
	if streamURL != "" && pos.TrackURI != "" && pos.TrackURI != streamURL {
		mediaID = ""
		title = ""
		artist = ""
	}
	if state == "STOPPED" && pos.TrackURI == "" {
		mediaID = ""
	}

	return api.ZoneStatus{
		ZoneID:              p.id,
		Name:                p.name,
		Kind:                "sonos",
		State:               state,
		MediaID:             mediaID,
		Title:               title,
		Artist:              artist,
		PositionSec:         pos.RelTimeSec,
		DurationSec:         pos.DurationSec,
		Volume:              vol,
		Rate:                1.0,
		SleepTimerRemaining: sleepRem,
		CoordinatorID:       coordUUID,
	}, nil
}

func guessMimeFromURL(raw string) string {
	lower := strings.ToLower(raw)
	switch {
	case strings.HasSuffix(lower, ".flac"):
		return "audio/flac"
	case strings.HasSuffix(lower, ".m4a"), strings.HasSuffix(lower, ".m4b"):
		return "audio/mp4"
	case strings.HasSuffix(lower, ".wav"):
		return "audio/wav"
	default:
		return "audio/mpeg"
	}
}
