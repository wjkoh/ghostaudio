package integration_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wjkoh/ghostaudio/internal/config"
	"github.com/wjkoh/ghostaudio/internal/daemon"
	"github.com/wjkoh/ghostaudio/internal/player/sonos"
)

func writeSyntheticWAV(t *testing.T, path string, sec float64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	const sr = 48000
	frames := int(sec * sr)
	dataBytes := frames * 4
	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 2)
	binary.LittleEndian.PutUint32(buf[24:28], sr)
	binary.LittleEndian.PutUint32(buf[28:32], sr*4)
	binary.LittleEndian.PutUint16(buf[32:34], 4)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))
	for i := 0; i < frames; i++ {
		v := uint16(int16(math.Sin(2*math.Pi*440*float64(i)/sr) * 10000))
		binary.LittleEndian.PutUint16(buf[44+i*4:], v)
		binary.LittleEndian.PutUint16(buf[44+i*4+2:], v)
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
}

func extractSOAPTag(body []byte, tag string) string {
	dec := xml.NewDecoder(bytes.NewReader(body))
	for {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == tag {
			var v string
			_ = dec.DecodeElement(&v, &se)
			return v
		}
	}
}

// TestDaemonSonosPullStreamAndQuietHoursContract verifies the full multi-hop
// playback contract: Control API -> Sonos UPnP SetAVTransportURI -> Mock Sonos
// HTTP 206 Range GET back to MediaHandler -> Play -> Seek -> Sleep -> Pause -> Stop.
func TestDaemonSonosPullStreamAndQuietHoursContract(t *testing.T) {
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "library")
	trackPath := filepath.Join(libDir, "music", "Alice Trio - Blue Sky", "01_Opening.wav")
	writeSyntheticWAV(t, trackPath, 3.0)

	cfg := config.Default()
	cfg.StateDir = filepath.Join(tmp, "state")
	cfg.LibraryRoots = []string{libDir}
	cfg.SonosEnabled = true
	// Configure an always-active quiet-hours window on "bedroom" to test guardrails.
	cfg.ZonePolicies["bedroom"] = config.ZonePolicy{
		MaxVolume: 40,
		QuietHours: config.QuietHours{
			Enabled:   true,
			StartHour: 0,
			EndHour:   0, // 24h quiet window
		},
	}

	srv, err := daemon.New(cfg, "0.1.0-int")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	if n, err := srv.Catalog().Scan(); err != nil || n != 1 {
		t.Fatalf("Scan = %d, %v", n, err)
	}
	mediaID := srv.Catalog().List()[0].ID

	// Start real MediaHandler on an ephemeral loopback port.
	mediaSrv := httptest.NewServer(srv.MediaHandler())
	defer mediaSrv.Close()
	mediaURL, _ := url.Parse(mediaSrv.URL)

	// Re-configure server MediaAddr with the live ephemeral port so generated
	// Sonos stream URLs point directly to mediaSrv.
	cfg.MediaAddr = mediaURL.Host
	srv2, err := daemon.New(cfg, "0.1.0-int")
	if err != nil {
		t.Fatal(err)
	}
	defer srv2.Close()
	if _, err := srv2.Catalog().Scan(); err != nil {
		t.Fatal(err)
	}
	mediaSrv.Config.Handler = srv2.MediaHandler()

	var mu sync.Mutex
	var fetchedRangeBytes int
	var receivedActions []string
	var lastStreamURI string

	// Mock Sonos S2 speaker that actively fetches the HTTP stream URI on SetAVTransportURI.
	mockSonos := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		action := strings.Trim(r.Header.Get("SOAPACTION"), `"`)
		mu.Lock()
		receivedActions = append(receivedActions, action)
		mu.Unlock()

		if strings.HasSuffix(action, "#SetAVTransportURI") {
			streamURI := extractSOAPTag(body, "CurrentURI")
			mu.Lock()
			lastStreamURI = streamURI
			mu.Unlock()

			// Simulate Sonos speaker pulling bytes 0-63 with HTTP Range from MediaHandler.
			pullReq, err := http.NewRequest(http.MethodGet, streamURI, nil)
			if err != nil {
				t.Errorf("invalid stream URI from daemon: %v", err)
			} else {
				pullReq.Header.Set("Range", "bytes=0-63")
				pullResp, err := http.DefaultClient.Do(pullReq)
				if err != nil {
					t.Errorf("mock Sonos failed to pull stream %s: %v", streamURI, err)
				} else {
					raw, _ := io.ReadAll(pullResp.Body)
					_ = pullResp.Body.Close()
					if pullResp.StatusCode != http.StatusPartialContent {
						t.Errorf("mock Sonos Range GET = %d, want 206", pullResp.StatusCode)
					}
					if pullResp.Header.Get("Content-Type") != "audio/wav" {
						t.Errorf("mock Sonos Content-Type = %q, want audio/wav", pullResp.Header.Get("Content-Type"))
					}
					mu.Lock()
					fetchedRangeBytes = len(raw)
					mu.Unlock()
				}
			}
		}

		w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
		_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:Ok/></s:Body></s:Envelope>`))
	}))
	defer mockSonos.Close()

	sonosPlayer := sonos.NewPlayer(sonos.NewClient(), "bedroom", "Bedroom", "RINCON_BED01400", "RINCON_BED01400", mockSonos.URL, mockSonos.URL)
	srv2.RegisterZone(sonosPlayer)

	ctrlSrv := httptest.NewServer(srv2.ControlHandler())
	defer ctrlSrv.Close()

	postJSON := func(path string, payload any) *http.Response {
		raw, _ := json.Marshal(payload)
		resp, err := http.Post(ctrlSrv.URL+path, "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("POST %s failed: %v", path, err)
		}
		return resp
	}

	// 1. Quiet hours without force=true must return 403.
	resp := postJSON("/api/v1/play", map[string]any{"zone_id": "bedroom", "media_id": mediaID, "start_sec": 1.0})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("play during quiet hours without force = %d, want 403", resp.StatusCode)
	}

	// 2. Play with force=true succeeds, triggers Sonos SetAVTransportURI + Range pull + Play + Seek.
	resp = postJSON("/api/v1/play", map[string]any{"zone_id": "bedroom", "media_id": mediaID, "start_sec": 1.0, "force": true})
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("play with force=true = %d (%s), want 200", resp.StatusCode, string(body))
	}

	mu.Lock()
	gotBytes := fetchedRangeBytes
	gotURI := lastStreamURI
	mu.Unlock()
	if gotBytes != 64 {
		t.Fatalf("mock Sonos pulled %d range bytes from %q, want 64", gotBytes, gotURI)
	}

	// 3. Volume cap enforcement (max 40 on bedroom).
	resp = postJSON("/api/v1/volume", map[string]any{"zone_id": "bedroom", "volume": 50})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("volume over cap = %d, want 403", resp.StatusCode)
	}
	resp = postJSON("/api/v1/volume", map[string]any{"zone_id": "bedroom", "volume": 20})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("volume within cap = %d, want 200", resp.StatusCode)
	}

	// 4. Sleep timer, pause, resume, stop.
	for _, tc := range []struct {
		path string
		body any
	}{
		{"/api/v1/sleep", map[string]any{"zone_id": "bedroom", "minutes": 20}},
		{"/api/v1/pause", map[string]any{"zone_id": "bedroom"}},
		{"/api/v1/resume", map[string]any{"zone_id": "bedroom"}},
		{"/api/v1/stop", map[string]any{"zone_id": "bedroom"}},
	} {
		r := postJSON(tc.path, tc.body)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("POST %s = %d, want 200", tc.path, r.StatusCode)
		}
	}
}

// TestLoopbackMCPWithSecurityGuardsAndClipStreaming verifies that /mcp mounted
// inside ControlHandler enforces Host/Origin security and streams extracted clips.
func TestLoopbackMCPWithSecurityGuardsAndClipStreaming(t *testing.T) {
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "library")
	writeSyntheticWAV(t, filepath.Join(libDir, "podcasts", "Host - Episode01.wav"), 3.0)

	cfg := config.Default()
	cfg.StateDir = filepath.Join(tmp, "state")
	cfg.LibraryRoots = []string{libDir}
	cfg.SonosEnabled = true

	srv, err := daemon.New(cfg, "0.1.0-int")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	mediaSrv := httptest.NewServer(srv.MediaHandler())
	defer mediaSrv.Close()
	mediaURL, _ := url.Parse(mediaSrv.URL)
	cfg.MediaAddr = mediaURL.Host

	srv2, err := daemon.New(cfg, "0.1.0-int")
	if err != nil {
		t.Fatal(err)
	}
	defer srv2.Close()
	mediaSrv.Config.Handler = srv2.MediaHandler()
	if n, err := srv2.Catalog().Scan(); err != nil || n != 1 {
		t.Fatalf("Scan = %d, %v", n, err)
	}

	ctrlSrv := httptest.NewServer(srv2.ControlHandler())
	defer ctrlSrv.Close()

	// Verify DNS rebinding and CSRF protection apply to /mcp too.
	badHostReq, _ := http.NewRequest(http.MethodPost, ctrlSrv.URL+"/mcp", strings.NewReader(`{}`))
	badHostReq.Host = "attacker.example.com:7440"
	badResp, err := http.DefaultClient.Do(badHostReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("/mcp DNS rebinding Host = %d, want 403", badResp.StatusCode)
	}

	csrfReq, _ := http.NewRequest(http.MethodPost, ctrlSrv.URL+"/mcp", strings.NewReader(`{}`))
	csrfReq.Header.Set("Origin", "https://attacker.example.com")
	csrfResp, err := http.DefaultClient.Do(csrfReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = csrfResp.Body.Close()
	if csrfResp.StatusCode != http.StatusForbidden {
		t.Fatalf("/mcp cross-origin Origin = %d, want 403", csrfResp.StatusCode)
	}

	// Connect official Streamable HTTP MCP client to /mcp.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	client := mcp.NewClient(&mcp.Implementation{Name: "int-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ctrlSrv.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatalf("MCP connect failed: %v", err)
	}
	defer session.Close()

	searchRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "search_library",
		Arguments: map[string]any{"query": "Episode01", "source_type": "podcast"},
	})
	if err != nil || searchRes.IsError {
		t.Fatalf("search_library failed: res=%+v err=%v", searchRes, err)
	}

	mediaID := srv2.Catalog().List()[0].ID
	clipRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "extract_clip",
		Arguments: map[string]any{
			"media_id":       mediaID,
			"start_sec":      0.5,
			"end_sec":        1.5,
			"format":         "m4a",
			"include_inline": false,
		},
	})
	if err != nil || clipRes.IsError {
		t.Fatalf("extract_clip failed: res=%+v err=%v", clipRes, err)
	}

	// Extract stream_url from the structured tool text JSON and fetch it live from MediaHandler.
	if len(clipRes.Content) == 0 {
		t.Fatalf("expected content in extract_clip response")
	}
	tc, ok := clipRes.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected TextContent, got %T", clipRes.Content[0])
	}
	var out struct {
		ClipPath  string `json:"clip_path"`
		StreamURL string `json:"stream_url"`
	}
	if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
		t.Fatalf("unmarshal clip output %q: %v", tc.Text, err)
	}
	if out.ClipPath == "" || out.StreamURL == "" {
		t.Fatalf("expected clip_path and stream_url in output: %+v", out)
	}
	streamResp, err := http.Get(out.StreamURL)
	if err != nil {
		t.Fatalf("GET clip stream_url %s failed: %v", out.StreamURL, err)
	}
	streamBytes, _ := io.ReadAll(streamResp.Body)
	_ = streamResp.Body.Close()
	if streamResp.StatusCode != http.StatusOK || len(streamBytes) == 0 {
		t.Fatalf("GET clip stream_url = %d (%d bytes), want 200 non-empty", streamResp.StatusCode, len(streamBytes))
	}
}
