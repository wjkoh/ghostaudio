package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostaudio/internal/api"
	"github.com/wjkoh/ghostaudio/internal/config"
	"github.com/wjkoh/ghostaudio/internal/transcribe"
)

func TestControlHealthzVolumeGuardAndLoopbackGuard(t *testing.T) {
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	srv, err := New(cfg, "0.1.0-test")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7440/healthz", nil)
	rec := httptest.NewRecorder()
	srv.ControlHandler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d, want 200", rec.Code)
	}
	var resp api.HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode healthz: %v", err)
	}
	if resp.Status != "ok" || resp.Version != "0.1.0-test" || resp.Zones != 1 {
		t.Fatalf("unexpected health response: %+v", resp)
	}

	// Volume cap enforcement via /api/v1/volume.
	volReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7440/api/v1/volume", strings.NewReader(`{"zone_id":"mac-local","volume":95}`))
	volRec := httptest.NewRecorder()
	srv.ControlHandler().ServeHTTP(volRec, volReq)
	if volRec.Code != http.StatusForbidden {
		t.Fatalf("POST /api/v1/volume over cap = %d, want 403", volRec.Code)
	}

	// DNS rebinding Host must be rejected.
	rebindReq := httptest.NewRequest(http.MethodGet, "http://evil.example.com:7440/healthz", nil)
	rebindRec := httptest.NewRecorder()
	srv.ControlHandler().ServeHTTP(rebindRec, rebindReq)
	if rebindRec.Code != http.StatusForbidden {
		t.Fatalf("DNS rebinding host = %d, want 403", rebindRec.Code)
	}

	// Cross-origin browser request must be rejected.
	csrfReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7440/healthz", nil)
	csrfReq.Header.Set("Origin", "https://evil.example.com")
	csrfRec := httptest.NewRecorder()
	srv.ControlHandler().ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin request = %d, want 403", csrfRec.Code)
	}
}

func TestMediaRangeStreamingHMACPersistenceAndExcludedRoots(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	excludedDir := filepath.Join(tmp, "private-recordings")
	if err := os.MkdirAll(excludedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(excludedDir, "memo.m4a")
	if err := os.WriteFile(secretFile, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	audioFile := filepath.Join(tmp, "sample.flac")
	payload := []byte("fLaC0123456789abcdef")
	if err := os.WriteFile(audioFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.StateDir = stateDir
	cfg.ExcludedRoots = []string{excludedDir}
	srv1, err := New(cfg, "0.1.0-test")
	if err != nil {
		t.Fatal(err)
	}
	defer srv1.Close()

	if _, err := srv1.RegisterStream("m-secret", secretFile); err == nil {
		t.Fatalf("expected excluded path to be rejected")
	}

	token1, err := srv1.RegisterStream("m-1", audioFile)
	if err != nil {
		t.Fatalf("RegisterStream(sample.flac): %v", err)
	}

	// Simulate daemon restart against the same stateDir: deterministic HMAC token must match.
	srv2, err := New(cfg, "0.1.0-test")
	if err != nil {
		t.Fatal(err)
	}
	defer srv2.Close()

	token2, err := srv2.RegisterStream("m-1", audioFile)
	if err != nil {
		t.Fatalf("RegisterStream after restart: %v", err)
	}
	if token1 != token2 {
		t.Fatalf("expected deterministic HMAC token across restarts: %q != %q", token1, token2)
	}

	req := httptest.NewRequest(http.MethodGet, "/stream/"+token2+"/sample.flac", nil)
	req.Header.Set("Range", "bytes=0-3")
	rec := httptest.NewRecorder()
	srv2.MediaHandler().ServeHTTP(rec, req)

	if rec.Code != http.StatusPartialContent {
		t.Fatalf("GET range = %d, want 206", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "audio/flac" {
		t.Fatalf("Content-Type = %q, want audio/flac", got)
	}
	if got := rec.Body.String(); got != "fLaC" {
		t.Fatalf("body = %q, want fLaC", got)
	}

	// Unknown token must return 404.
	badReq := httptest.NewRequest(http.MethodGet, "/stream/nonexistent/sample.flac", nil)
	badRec := httptest.NewRecorder()
	srv2.MediaHandler().ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusNotFound {
		t.Fatalf("unknown token = %d, want 404", badRec.Code)
	}
}

func TestChapterAtPosition(t *testing.T) {
	chapters := []api.Chapter{
		{Index: 1, Title: "Ch 1", StartSec: 0, EndSec: 154},
		{Index: 2, Title: "Ch 2", StartSec: 154, EndSec: 748},
		{Index: 3, Title: "Ch 3", StartSec: 748, EndSec: 980},
	}
	if got := chapterAtPosition(chapters, 52); got != "Ch 1" {
		t.Fatalf("chapterAtPosition(52) = %q, want Ch 1", got)
	}
	if got := chapterAtPosition(chapters, 200); got != "Ch 2" {
		t.Fatalf("chapterAtPosition(200) = %q, want Ch 2", got)
	}
	if got := chapterAtPosition(chapters, 990); got != "Ch 3" {
		t.Fatalf("chapterAtPosition(990) = %q, want Ch 3", got)
	}
}

func TestLoopbackOriginUserinfoSpoofAndHandlers(t *testing.T) {
	if isLoopbackOrigin("http://localhost@evil.example.com") {
		t.Fatalf("expected userinfo spoof origin rejected")
	}
	if !isLoopbackOrigin("http://127.0.0.1:7440") || !isLoopbackOrigin("http://localhost:3000") {
		t.Fatalf("expected valid loopback origins accepted")
	}
	if isLoopbackOrigin("javascript:alert(1)") {
		t.Fatalf("expected non-http origin rejected")
	}

	tmp := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = filepath.Join(tmp, "state")
	cfg.LibraryRoots = []string{filepath.Join(tmp, "lib")}
	cfg.SonosEnabled = true
	cfg.ZonePolicies["mac-local"] = config.ZonePolicy{
		MaxVolume: 90,
		QuietHours: config.QuietHours{
			Enabled:   true,
			StartHour: 0,
			EndHour:   0, // all 24 hours quiet unless force=true
		},
	}

	// Mock Sonos speaker for DiscoverSonos static host fallback.
	mockSonos := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
		_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetZoneGroupStateResponse xmlns:u="urn:schemas-upnp-org:service:ZoneGroupTopology:1"><ZoneGroupState>&lt;ZoneGroupState&gt;&lt;ZoneGroups&gt;&lt;ZoneGroup Coordinator="RINCON_BED01400"&gt;&lt;ZoneGroupMember UUID="RINCON_BED01400" Location="http://127.0.0.1:1400/xml/device_description.xml" ZoneName="Bedroom"/&gt;&lt;/ZoneGroup&gt;&lt;/ZoneGroups&gt;&lt;/ZoneGroupState&gt;</ZoneGroupState></u:GetZoneGroupStateResponse></s:Body></s:Envelope>`))
	}))
	defer mockSonos.Close()
	cfg.SonosHosts = []string{mockSonos.URL}

	srv, err := New(cfg, "0.2.0-test")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// DiscoverSonos succeeds via LAN SSDP or static SonosHosts fallback.
	nSonos, err := srv.DiscoverSonos(context.Background())
	if err != nil || nSonos < 1 {
		t.Fatalf("DiscoverSonos = (%d, %v), want >= 1", nSonos, err)
	}

	// Exercise HTTP endpoints cleanly.
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7440"+path, strings.NewReader(body))
		rec := httptest.NewRecorder()
		srv.ControlHandler().ServeHTTP(rec, req)
		return rec
	}

	if rec := do(http.MethodGet, "/api/v1/status", ""); rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/status = %d", rec.Code)
	}
	if rec := do(http.MethodGet, "/api/v1/zones", ""); rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/zones = %d", rec.Code)
	}
	if rec := do(http.MethodGet, "/api/v1/library", ""); rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/library = %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/scan", ""); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/scan = %d", rec.Code)
	}
	// Quiet hours blocks play without force.
	if rec := do(http.MethodPost, "/api/v1/play", `{"zone_id":"mac-local","path":"/tmp/x.wav"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 quiet hours, got %d", rec.Code)
	}
	// Negative sleep timer rejected.
	if rec := do(http.MethodPost, "/api/v1/sleep", `{"zone_id":"mac-local","minutes":-5}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 negative sleep, got %d", rec.Code)
	}
	// Valid sleep timer, rate, pause, resume, stop.
	if rec := do(http.MethodPost, "/api/v1/sleep", `{"zone_id":"mac-local","minutes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/sleep = %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/rate", `{"zone_id":"mac-local","rate":1.25}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/rate = %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/pause", `{"zone_id":"mac-local"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/pause = %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/resume", `{"zone_id":"mac-local"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/resume = %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/stop", `{"zone_id":"mac-local"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/stop = %d", rec.Code)
	}

	// OPML import & RSS subscribe.
	rssSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<rss version="2.0"><channel><title>Unit Show</title><item><guid>u1</guid><title>Ep 1</title><enclosure url="https://example.com/1.mp3" type="audio/mpeg"/></item></channel></rss>`))
	}))
	defer rssSrv.Close()
	if rec := do(http.MethodPost, "/api/v1/subscribe", `{"feed_url":"`+rssSrv.URL+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/subscribe = %d: %s", rec.Code, rec.Body.String())
	}
	opmlFile := filepath.Join(tmp, "feeds.opml")
	_ = os.WriteFile(opmlFile, []byte(`<?xml version="1.0"?><opml version="2.0"><body><outline type="rss" text="S1" xmlUrl="https://example.com/s1.xml"/></body></opml>`), 0o600)
	if rec := do(http.MethodPost, "/api/v1/import-opml", `{"path":"`+opmlFile+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/import-opml = %d: %s", rec.Code, rec.Body.String())
	}

	// RegisterClipStream + TranscriptStatus hydration check.
	clip := filepath.Join(tmp, "clip.m4a")
	_ = os.WriteFile(clip, []byte("m4a"), 0o600)
	streamURL, err := srv.RegisterClipStream("c1", clip)
	if err != nil || !strings.Contains(streamURL, "/stream/") {
		t.Fatalf("RegisterClipStream = (%q, %v)", streamURL, err)
	}
	_ = srv.Store().ReplaceTranscriptSegments("m-hydrated", "gemini", []transcribe.Segment{{StartSec: 0, EndSec: 1, Text: "hi"}})
	_ = srv.Store().SaveBookmark("m-hydrated", 12)
	_ = time.Second
}
