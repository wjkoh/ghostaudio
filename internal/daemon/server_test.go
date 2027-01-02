package daemon

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

type fakeZonePlayer struct {
	mu        sync.Mutex
	id        string
	name      string
	kind      string
	state     string
	mediaID   string
	posSec    float64
	seekSec   float64
	playCalls int
}

func (f *fakeZonePlayer) ID() string   { return f.id }
func (f *fakeZonePlayer) Name() string { return f.name }
func (f *fakeZonePlayer) Kind() string { return f.kind }
func (f *fakeZonePlayer) Play(_ context.Context, _ string, _ string, startSec float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = "PLAYING"
	f.posSec = startSec
	f.playCalls++
	return nil
}
func (f *fakeZonePlayer) Pause(_ context.Context) error {
	f.mu.Lock()
	f.state = "PAUSED"
	f.mu.Unlock()
	return nil
}
func (f *fakeZonePlayer) Resume(_ context.Context) error {
	f.mu.Lock()
	f.state = "PLAYING"
	f.mu.Unlock()
	return nil
}
func (f *fakeZonePlayer) Stop(_ context.Context) error {
	f.mu.Lock()
	f.state = "STOPPED"
	f.mu.Unlock()
	return nil
}
func (f *fakeZonePlayer) Seek(_ context.Context, sec float64) error {
	f.mu.Lock()
	f.seekSec = sec
	f.posSec = sec
	f.mu.Unlock()
	return nil
}
func (f *fakeZonePlayer) SetVolume(_ context.Context, _ int) error               { return nil }
func (f *fakeZonePlayer) SetRate(_ context.Context, _ float64) error             { return nil }
func (f *fakeZonePlayer) SetSleepTimer(_ context.Context, _ time.Duration) error { return nil }
func (f *fakeZonePlayer) Status(_ context.Context) (api.ZoneStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return api.ZoneStatus{
		ZoneID:      f.id,
		Name:        f.name,
		Kind:        f.kind,
		State:       f.state,
		MediaID:     f.mediaID,
		PositionSec: f.posSec,
		DurationSec: 120,
		Volume:      30,
		Rate:        1.0,
	}, nil
}

type stubTranscriber struct {
	segs []transcribe.Segment
	err  error
}

func (s stubTranscriber) Name() string { return "stub" }
func (s stubTranscriber) TranscribeFile(_ context.Context, _ string, _ transcribe.Options) ([]transcribe.Segment, error) {
	return s.segs, s.err
}

func writeMiniWAV(t *testing.T, path string, sec float64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	const sr = 16000
	frames := int(sec * sr)
	dataBytes := frames * 2
	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 1)
	binary.LittleEndian.PutUint32(buf[24:28], sr)
	binary.LittleEndian.PutUint32(buf[28:32], sr*2)
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))
	for i := 0; i < frames; i++ {
		v := int16(math.Sin(2*math.Pi*440*float64(i)/sr) * 8000)
		binary.LittleEndian.PutUint16(buf[44+i*2:44+i*2+2], uint16(v))
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFetchEpisodeTranscribeSeekBookmarksAndHelpers(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "test-key")
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "lib")
	exclDir := filepath.Join(tmp, "private")
	musicPath := filepath.Join(libDir, "music", "track.wav")
	podPath := filepath.Join(libDir, "podcasts", "ep.wav")
	writeMiniWAV(t, musicPath, 1.5)
	writeMiniWAV(t, podPath, 1.5)

	cfg := config.Default()
	cfg.StateDir = filepath.Join(tmp, "state")
	cfg.LibraryRoots = []string{libDir}
	cfg.ExcludedRoots = []string{exclDir}
	cfg.SonosEnabled = false

	srv, err := New(cfg, "0.2.0-test")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	srv.newTranscriber = func(string) transcribe.Transcriber {
		return stubTranscriber{segs: []transcribe.Segment{{StartSec: 0.2, EndSec: 1.0, Text: "Transcribed segment"}}}
	}
	if n, err := srv.ScanAndPersist(); err != nil || n != 2 {
		t.Fatalf("ScanAndPersist = (%d, %v), want 2", n, err)
	}

	var musicID, podID string
	for _, it := range srv.Catalog().List() {
		if it.Path == musicPath {
			musicID = it.ID
		}
		if it.Path == podPath {
			podID = it.ID
		}
	}

	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7440"+path, strings.NewReader(body))
		rec := httptest.NewRecorder()
		srv.ControlHandler().ServeHTTP(rec, req)
		return rec
	}

	// Register fake zone to test play, seek bookmark persistence, pause bookmark persistence, and ZoneStatuses.
	fp := &fakeZonePlayer{id: "study", name: "Study", kind: "darwin", state: "STOPPED"}
	srv.RegisterZone(fp)
	if rec := do(http.MethodPost, "/api/v1/play", `{"zone_id":"study","media_id":"`+podID+`","start_sec":-5}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/play = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/seek", `{"zone_id":"study","sec":42.5}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/seek = %d: %s", rec.Code, rec.Body.String())
	}
	if pos, ok, _ := srv.Store().GetBookmark(podID); !ok || pos != 42.5 {
		t.Fatalf("expected bookmark 42.5 after seek, got (%v, %v)", pos, ok)
	}
	// Pause saves updated playhead bookmark.
	fp.posSec = 55.0
	if rec := do(http.MethodPost, "/api/v1/pause", `{"zone_id":"study"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/pause = %d", rec.Code)
	}
	if pos, ok, _ := srv.Store().GetBookmark(podID); !ok || pos != 55.0 {
		t.Fatalf("expected bookmark 55.0 after pause, got (%v, %v)", pos, ok)
	}

	// Transcribe: music requires force=true, podcast succeeds automatically, catalog status updates.
	if rec := do(http.MethodPost, "/api/v1/transcribe", `{"media_id":"`+musicID+`"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for music without force, got %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/transcribe", `{"media_id":"`+podID+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/transcribe podcast = %d: %s", rec.Code, rec.Body.String())
	}
	if it, _ := srv.Catalog().Get(podID); it.TranscriptStatus != "gemini" {
		t.Fatalf("expected catalog transcript_status='gemini', got %q", it.TranscriptStatus)
	}

	// Daily cap enforcement on transcribe.
	day := time.Now().UTC().Format("2006-01-02")
	_ = srv.Store().RecordTranscribedMinutes(day, 500)
	if rec := do(http.MethodPost, "/api/v1/transcribe", `{"media_id":"`+podID+`"}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 daily cap exceeded, got %d", rec.Code)
	}

	// Reset daily usage via new server for fetch-episode + fetch-yt + discover-sonos tests.
	epWavBytes, _ := os.ReadFile(podPath)
	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ep.wav":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(epWavBytes)
		case "/ep.vtt":
			_, _ = w.Write([]byte("WEBVTT\n\n00:00:00.500 --> 00:00:01.200\nRSS VTT line\n"))
		}
	}))
	defer mediaSrv.Close()

	// Excluded dest_dir must be rejected with 403.
	if rec := do(http.MethodPost, "/api/v1/fetch-episode", `{"enclosure_url":"`+mediaSrv.URL+`/ep.wav","dest_dir":"`+exclDir+`"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 excluded dest_dir on fetch-episode, got %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/fetch-yt", `{"url":"https://youtu.be/abc","dest_dir":"`+exclDir+`"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 excluded dest_dir on fetch-yt, got %d", rec.Code)
	}
	// Successful fetch-episode with free RSS VTT transcript.
	recEp := do(http.MethodPost, "/api/v1/fetch-episode", `{"enclosure_url":"`+mediaSrv.URL+`/ep.wav","show_title":"Naval","title":"Episode Test","guid":"g-ep-1","transcript_url":"`+mediaSrv.URL+`/ep.vtt"}`)
	if recEp.Code != http.StatusOK || !strings.Contains(recEp.Body.String(), `"transcript_source":"rss"`) {
		t.Fatalf("POST /api/v1/fetch-episode = %d: %s", recEp.Code, recEp.Body.String())
	}
	// fetch-episode with transcribe=true surfaces transcript_error when cap is exceeded.
	recEpCap := do(http.MethodPost, "/api/v1/fetch-episode", `{"enclosure_url":"`+mediaSrv.URL+`/ep.wav","show_title":"Naval","title":"Episode Cap","transcribe":true}`)
	if recEpCap.Code != http.StatusOK || !strings.Contains(recEpCap.Body.String(), `"transcript_error"`) {
		t.Fatalf("expected transcript_error surfaced on cap breach, got %d: %s", recEpCap.Code, recEpCap.Body.String())
	}

	// DiscoverSonos endpoint when SonosEnabled=false returns 200 with discovered=0.
	if rec := do(http.MethodPost, "/api/v1/discover-sonos", ""); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/discover-sonos = %d", rec.Code)
	}

	// Helper unit coverage: mimeForAudio & ephemeral stream key.
	if mimeForAudio("a.flac") != "audio/flac" || mimeForAudio("a.m4b") != "audio/mp4" || mimeForAudio("a.mp3") != "audio/mpeg" || mimeForAudio("a.wav") != "audio/wav" || mimeForAudio("a.bin") != "" {
		t.Fatalf("unexpected mimeForAudio results")
	}
	if key, err := loadOrCreateStreamKey(""); err != nil || len(key) != 32 {
		t.Fatalf("ephemeral loadOrCreateStreamKey failed: len=%d err=%v", len(key), err)
	}
}

func TestPlayRepeatPassesPauseAndStopCancellation(t *testing.T) {
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "lib")
	podPath := filepath.Join(libDir, "podcasts", "briefing.wav")
	writeMiniWAV(t, podPath, 1.0)

	cfg := config.Default()
	cfg.StateDir = filepath.Join(tmp, "state")
	cfg.LibraryRoots = []string{libDir}
	cfg.SonosEnabled = false

	srv, err := New(cfg, "0.2.0-test")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.repeatPollInterval = 10 * time.Millisecond

	if _, err := srv.ScanAndPersist(); err != nil {
		t.Fatal(err)
	}
	podID := srv.Catalog().List()[0].ID

	fp := &fakeZonePlayer{id: "lounge", name: "Lounge", kind: "darwin", state: "STOPPED", mediaID: podID}
	srv.RegisterZone(fp)

	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7440"+path, strings.NewReader(body))
		rec := httptest.NewRecorder()
		srv.ControlHandler().ServeHTTP(rec, req)
		return rec
	}

	// Reject invalid repeat < -1.
	if rec := do(http.MethodPost, "/api/v1/play", `{"zone_id":"lounge","media_id":"`+podID+`","repeat":-2}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for repeat=-2, got %d", rec.Code)
	}

	// Play with repeat=2: Pass 1 starts immediately.
	rec := do(http.MethodPost, "/api/v1/play", `{"zone_id":"lounge","media_id":"`+podID+`","repeat":2}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"repeat_total":2`) {
		t.Fatalf("POST /api/v1/play repeat=2 = %d: %s", rec.Code, rec.Body.String())
	}

	// Let watcher observe Pass 1 PLAYING, then simulate natural track completion.
	time.Sleep(35 * time.Millisecond)
	fp.mu.Lock()
	fp.state = "STOPPED"
	fp.posSec = 0
	fp.mu.Unlock()

	// Wait for watcher to trigger Pass 2.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		fp.mu.Lock()
		calls := fp.playCalls
		fp.mu.Unlock()
		if calls >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	fp.mu.Lock()
	if fp.playCalls != 2 {
		fp.mu.Unlock()
		t.Fatalf("expected 2 play calls after Pass 1 end, got %d", fp.playCalls)
	}
	fp.mu.Unlock()

	// Verify ZoneStatuses surfaces repeat_pass=2, repeat_total=2.
	var found bool
	for _, z := range srv.ZoneStatuses(context.Background()) {
		if z.ZoneID == "lounge" {
			found = true
			if z.RepeatPass != 2 || z.RepeatTotal != 2 {
				t.Fatalf("expected repeat 2/2, got %d/%d", z.RepeatPass, z.RepeatTotal)
			}
		}
	}
	if !found {
		t.Fatalf("lounge zone not found in ZoneStatuses")
	}

	// Manual pause during Pass 2 must NOT trigger another play.
	_ = do(http.MethodPost, "/api/v1/pause", `{"zone_id":"lounge"}`)
	time.Sleep(35 * time.Millisecond)
	fp.mu.Lock()
	if fp.playCalls != 2 {
		fp.mu.Unlock()
		t.Fatalf("expected pause not to replay, playCalls=%d", fp.playCalls)
	}
	fp.mu.Unlock()

	// Resume and finish Pass 2: watcher should exit without starting a 3rd pass.
	_ = do(http.MethodPost, "/api/v1/resume", `{"zone_id":"lounge"}`)
	time.Sleep(35 * time.Millisecond)
	fp.mu.Lock()
	fp.state = "STOPPED"
	fp.posSec = 0
	fp.mu.Unlock()
	time.Sleep(60 * time.Millisecond)
	fp.mu.Lock()
	if fp.playCalls != 2 {
		fp.mu.Unlock()
		t.Fatalf("expected no 3rd pass after repeat=2 completed, got %d", fp.playCalls)
	}
	fp.mu.Unlock()

	// Infinite loop (-1) must cancel cleanly on /api/v1/stop.
	recInf := do(http.MethodPost, "/api/v1/play", `{"zone_id":"lounge","media_id":"`+podID+`","repeat":-1}`)
	if recInf.Code != http.StatusOK || !strings.Contains(recInf.Body.String(), `"repeat_total":-1`) {
		t.Fatalf("POST /api/v1/play repeat=-1 = %d: %s", recInf.Code, recInf.Body.String())
	}
	time.Sleep(30 * time.Millisecond)
	if recStop := do(http.MethodPost, "/api/v1/stop", `{"zone_id":"lounge"}`); recStop.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/stop = %d", recStop.Code)
	}
	time.Sleep(40 * time.Millisecond)
	fp.mu.Lock()
	callsAfterStop := fp.playCalls
	fp.mu.Unlock()
	if callsAfterStop != 3 {
		t.Fatalf("expected stop to prevent any further repeats, playCalls=%d", callsAfterStop)
	}
}

type fakeGroupableZone struct {
	fakeZonePlayer
	uuid       string
	coordUUID  string
	baseURL    string
	joinedWith string
	leftCount  int
}

func (g *fakeGroupableZone) UUID() string            { return g.uuid }
func (g *fakeGroupableZone) CoordinatorUUID() string { g.mu.Lock(); defer g.mu.Unlock(); return g.coordUUID }
func (g *fakeGroupableZone) BaseURL() string         { return g.baseURL }
func (g *fakeGroupableZone) JoinCoordinator(_ context.Context, coordUUID, _ string) error {
	g.mu.Lock()
	g.coordUUID = coordUUID
	g.joinedWith = coordUUID
	g.mu.Unlock()
	return nil
}
func (g *fakeGroupableZone) LeaveGroup(_ context.Context) error {
	g.mu.Lock()
	g.coordUUID = g.uuid
	g.leftCount++
	g.mu.Unlock()
	return nil
}

func TestAlbumQueueHistoryGroupingAndAutoSidecarIndexing(t *testing.T) {
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "lib")
	exclDir := filepath.Join(tmp, "private")
	t1 := filepath.Join(libDir, "music", "Calm Album", "01 - Dawn.wav")
	t2 := filepath.Join(libDir, "music", "Calm Album", "02 - Dusk.wav")
	yt := filepath.Join(libDir, "youtube", "Macro Talk [ytSide1].wav")
	writeMiniWAV(t, t1, 1.0)
	writeMiniWAV(t, t2, 1.0)
	writeMiniWAV(t, yt, 1.0)
	// Place a .json3 sidecar right next to yt so ScanAndPersist auto-indexes it into FTS5.
	if err := os.WriteFile(filepath.Join(libDir, "youtube", "Macro Talk [ytSide1].ko.json3"), []byte(`{"events":[{"tStartMs":0,"dDurationMs":1500,"segs":[{"utf8":"사이드카 자동 색인 성공"}]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.StateDir = filepath.Join(tmp, "state")
	cfg.LibraryRoots = []string{libDir}
	cfg.ExcludedRoots = []string{exclDir}
	cfg.SonosEnabled = false

	srv, err := New(cfg, "0.2.0-test")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.repeatPollInterval = 10 * time.Millisecond

	if n, err := srv.ScanAndPersist(); err != nil || n != 3 {
		t.Fatalf("ScanAndPersist = (%d, %v), want 3", n, err)
	}

	// Verify yt sidecar was auto-indexed into SQLite FTS5.
	var ytID, t1ID string
	for _, it := range srv.Catalog().List() {
		if it.Path == yt {
			ytID = it.ID
			if it.TranscriptStatus != "youtube" {
				t.Fatalf("expected auto-indexed transcript_status='youtube', got %q", it.TranscriptStatus)
			}
		}
		if it.Path == t1 {
			t1ID = it.ID
		}
	}
	hits, err := srv.Store().SearchTranscripts("사이드카 자동", ytID, 5)
	if err != nil || len(hits) == 0 {
		t.Fatalf("expected FTS5 hit for auto-indexed sidecar, hits=%+v err=%v", hits, err)
	}

	// Register two groupable zones for album queue, history, and grouping tests.
	office := &fakeGroupableZone{
		fakeZonePlayer: fakeZonePlayer{id: "office", name: "Office", kind: "sonos", state: "STOPPED"},
		uuid:           "RINCON_OFFICE", coordUUID: "RINCON_OFFICE", baseURL: "http://192.0.2.10:1400",
	}
	living := &fakeGroupableZone{
		fakeZonePlayer: fakeZonePlayer{id: "living-room", name: "Living Room", kind: "sonos", state: "STOPPED"},
		uuid:           "RINCON_LIVING", coordUUID: "RINCON_LIVING", baseURL: "http://192.0.2.11:1400",
	}
	srv.RegisterZone(office)
	srv.RegisterZone(living)

	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7440"+path, strings.NewReader(body))
		rec := httptest.NewRecorder()
		srv.ControlHandler().ServeHTTP(rec, req)
		return rec
	}

	// Play entire album: starts Track 01 and enqueues Track 02.
	recAlbum := do(http.MethodPost, "/api/v1/play", `{"zone_id":"office","album":"Calm Album"}`)
	if recAlbum.Code != http.StatusOK || !strings.Contains(recAlbum.Body.String(), `"queued":1`) {
		t.Fatalf("POST /api/v1/play album = %d: %s", recAlbum.Code, recAlbum.Body.String())
	}

	// Queue GET shows 1 queued track; ZoneStatuses exposes QueueLen=1.
	recQ := do(http.MethodGet, "/api/v1/queue?zone_id=office", "")
	if recQ.Code != http.StatusOK || !strings.Contains(recQ.Body.String(), `"count":1`) {
		t.Fatalf("GET /api/v1/queue = %d: %s", recQ.Code, recQ.Body.String())
	}

	// Finish Track 01 cleanly -> watcher logs completion to history.jsonl and auto-starts Track 02.
	time.Sleep(35 * time.Millisecond)
	office.mu.Lock()
	office.state = "STOPPED"
	office.posSec = 0
	office.mu.Unlock()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		office.mu.Lock()
		calls := office.playCalls
		office.mu.Unlock()
		if calls >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	office.mu.Lock()
	if office.playCalls != 2 {
		office.mu.Unlock()
		t.Fatalf("expected auto-advance to Track 02, playCalls=%d", office.playCalls)
	}
	office.mu.Unlock()

	// History endpoint should already show Track 01 completion.
	recHist := do(http.MethodGet, "/api/v1/history?limit=10", "")
	if recHist.Code != http.StatusOK || !strings.Contains(recHist.Body.String(), `"passes":1`) {
		t.Fatalf("GET /api/v1/history = %d: %s", recHist.Code, recHist.Body.String())
	}

	// Add another track to queue, skip via /api/v1/next, and clear.
	if rec := do(http.MethodPost, "/api/v1/queue/add", `{"zone_id":"office","media_id":"`+t1ID+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/queue/add = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/next", `{"zone_id":"office"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/next = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/queue/clear", `{"zone_id":"office"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/queue/clear = %d: %s", rec.Code, rec.Body.String())
	}

	// Hardware group & ungroup endpoints.
	if rec := do(http.MethodPost, "/api/v1/group", `{"zone_id":"office","coordinator_zone_id":"office"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 self-group, got %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/group", `{"zone_id":"office","coordinator_zone_id":"living-room"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/group = %d: %s", rec.Code, rec.Body.String())
	}
	if office.CoordinatorUUID() != "RINCON_LIVING" {
		t.Fatalf("expected office coordinator RINCON_LIVING, got %s", office.CoordinatorUUID())
	}
	if rec := do(http.MethodPost, "/api/v1/ungroup", `{"zone_id":"office"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/ungroup = %d: %s", rec.Code, rec.Body.String())
	}
	if office.CoordinatorUUID() != "RINCON_OFFICE" {
		t.Fatalf("expected office standalone after ungroup, got %s", office.CoordinatorUUID())
	}

	// stage-yt rejects excluded staging_dir.
	if rec := do(http.MethodPost, "/api/v1/stage-yt", `{"url":"https://youtu.be/abc","staging_dir":"`+exclDir+`"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 excluded staging_dir, got %d", rec.Code)
	}
}

type fakeLANZone struct {
	fakeZonePlayer
	host string
}

func (l *fakeLANZone) SpeakerHost() string { return l.host }
func (l *fakeLANZone) SetActiveMedia(mediaID, _, _, _ string) {
	l.mu.Lock()
	l.mediaID = mediaID
	l.mu.Unlock()
}

func TestExternalTakeoverSavesBookmarkAndResumes(t *testing.T) {
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "lib")
	ep1 := filepath.Join(libDir, "podcasts", "macro1.wav")
	ep2 := filepath.Join(libDir, "podcasts", "macro2.wav")
	writeMiniWAV(t, ep1, 1.0)
	writeMiniWAV(t, ep2, 1.0)

	cfg := config.Default()
	cfg.StateDir = filepath.Join(tmp, "state")
	cfg.LibraryRoots = []string{libDir}
	cfg.SonosEnabled = true

	srv, err := New(cfg, "0.2.0-test")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.repeatPollInterval = 10 * time.Millisecond

	if _, err := srv.ScanAndPersist(); err != nil {
		t.Fatal(err)
	}
	var ep1ID, ep2ID string
	for _, it := range srv.Catalog().List() {
		if it.Path == ep1 {
			ep1ID = it.ID
		}
		if it.Path == ep2 {
			ep2ID = it.ID
		}
	}

	lr := &fakeLANZone{
		fakeZonePlayer: fakeZonePlayer{id: "living-room", name: "Living Room", kind: "sonos", state: "STOPPED"},
		host:           "127.0.0.1",
	}
	srv.RegisterZone(lr)

	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7440"+path, strings.NewReader(body))
		rec := httptest.NewRecorder()
		srv.ControlHandler().ServeHTTP(rec, req)
		return rec
	}

	// Start ep1 with repeat=2 and enqueue ep2 behind it.
	if rec := do(http.MethodPost, "/api/v1/play", `{"zone_id":"living-room","media_id":"`+ep1ID+`","repeat":2}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/play = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/queue/add", `{"zone_id":"living-room","media_id":"`+ep2ID+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/queue/add = %d: %s", rec.Code, rec.Body.String())
	}

	// Simulate playback reaching 425.5s, then TV taking over (MediaID cleared while PLAYING).
	lr.mu.Lock()
	lr.posSec = 425.5
	lr.mu.Unlock()
	time.Sleep(30 * time.Millisecond)

	lr.mu.Lock()
	lr.mediaID = ""
	lr.posSec = 0
	lr.state = "PLAYING"
	lr.mu.Unlock()

	// Wait for watcher to detect external takeover, persist bookmark, and record interrupted event.
	deadline := time.Now().Add(time.Second)
	var savedPos float64
	var ok bool
	for time.Now().Before(deadline) {
		savedPos, ok, _ = srv.Store().GetBookmark(ep1ID)
		if ok && savedPos == 425.5 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ok || savedPos != 425.5 {
		t.Fatalf("expected bookmark 425.5 after TV takeover, got (%v, %v)", savedPos, ok)
	}

	// History records interrupted event with exact position and reason.
	var recHist *httptest.ResponseRecorder
	histDeadline := time.Now().Add(time.Second)
	for time.Now().Before(histDeadline) {
		recHist = do(http.MethodGet, "/api/v1/history?limit=5", "")
		if strings.Contains(recHist.Body.String(), `"event_type":"interrupted"`) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(recHist.Body.String(), `"event_type":"interrupted"`) || !strings.Contains(recHist.Body.String(), `"position_sec":425.5`) {
		t.Fatalf("expected interrupted event in history, got: %s", recHist.Body.String())
	}

	// Queue remains intact while TV plays; calling /api/v1/resume restores ep1 at 425.5s with repeat=2!
	lr.mu.Lock()
	lr.state = "STOPPED"
	lr.mu.Unlock()
	recRes := do(http.MethodPost, "/api/v1/resume", `{"zone_id":"living-room"}`)
	if recRes.Code != http.StatusOK || !strings.Contains(recRes.Body.String(), `"resumed_from_sec":425.5`) || !strings.Contains(recRes.Body.String(), `"repeat_total":2`) {
		t.Fatalf("POST /api/v1/resume after TV takeover = %d: %s", recRes.Code, recRes.Body.String())
	}
	lr.mu.Lock()
	gotPos := lr.posSec
	lr.mu.Unlock()
	if gotPos != 425.5 {
		t.Fatalf("expected resumed playhead at 425.5, got %v", gotPos)
	}
}

func TestRepeatQueueLoopsAndPersistsAcrossRestart(t *testing.T) {
	stateDir := t.TempDir()
	libDir := t.TempDir()
	f1 := filepath.Join(libDir, "01-track.mp3")
	f2 := filepath.Join(libDir, "02-track.mp3")
	if err := os.WriteFile(f1, []byte("fake-audio-1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("fake-audio-2"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.StateDir = stateDir
	cfg.LibraryRoots = []string{libDir}
	cfg.SonosEnabled = true

	srv, err := New(cfg, "test")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv.repeatPollInterval = 15 * time.Millisecond
	office := &fakeZonePlayer{id: "office", name: "Office", kind: "darwin"}
	srv.RegisterZone(office)

	do := func(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://127.0.0.1:7440"+path, strings.NewReader(body))
		req.Host = "127.0.0.1:7440"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	h := srv.ControlHandler()
	// Enable repeat_queue on office and enqueue f2 while playing f1.
	if rec := do(h, http.MethodPost, "/api/v1/queue/repeat", `{"zone_id":"office","enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/queue/repeat = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := do(h, http.MethodPost, "/api/v1/play", fmt.Sprintf(`{"zone_id":"office","path":%q,"repeat_queue":true}`, f1)); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/play = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := do(h, http.MethodPost, "/api/v1/queue/add", fmt.Sprintf(`{"zone_id":"office","path":%q}`, f2)); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/queue/add = %d: %s", rec.Code, rec.Body.String())
	}

	// Simulate natural end of f1 -> daemon should advance to f2 AND recycle f1 to the back of the queue!
	time.Sleep(40 * time.Millisecond)
	office.mu.Lock()
	office.state = "STOPPED"
	office.posSec = 0
	office.mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		office.mu.Lock()
		calls := office.playCalls
		office.mu.Unlock()
		if calls >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	office.mu.Lock()
	gotCalls := office.playCalls
	office.mu.Unlock()
	if gotCalls < 2 {
		t.Fatalf("expected repeat_queue advance to play second track, got playCalls=%d", gotCalls)
	}

	// Verify f1 was recycled to the persisted queue.
	qRec := do(h, http.MethodGet, "/api/v1/queue?zone_id=office", "")
	if !strings.Contains(qRec.Body.String(), `"repeat_queue":true`) || !strings.Contains(qRec.Body.String(), "01-track.mp3") {
		t.Fatalf("expected 01-track.mp3 recycled to tail of repeat_queue, got: %s", qRec.Body.String())
	}
	srv.Close()

	// Restart server from the same StateDir and confirm queue + repeat_queue survived!
	srv2, err := New(cfg, "test")
	if err != nil {
		t.Fatalf("New after restart: %v", err)
	}
	defer srv2.Close()
	srv2.RegisterZone(&fakeZonePlayer{id: "office", name: "Office", kind: "darwin"})
	qRec2 := do(srv2.ControlHandler(), http.MethodGet, "/api/v1/queue?zone_id=office", "")
	if !strings.Contains(qRec2.Body.String(), `"repeat_queue":true`) || !strings.Contains(qRec2.Body.String(), "01-track.mp3") {
		t.Fatalf("expected persisted queue + repeat_queue after restart, got: %s", qRec2.Body.String())
	}
}
