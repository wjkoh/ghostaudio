package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wjkoh/ghostaudio/internal/api"
	"github.com/wjkoh/ghostaudio/internal/config"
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
