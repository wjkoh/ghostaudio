package rss

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFetchEpisodeAudioAndPodcast20Transcript(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ep.m4a":
			w.Header().Set("Content-Type", "audio/mp4")
			_, _ = w.Write([]byte("fake-m4a-audio-payload"))
		case "/ep.vtt":
			w.Header().Set("Content-Type", "text/vtt")
			_, _ = w.Write([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:04.000\nWelcome to the episode.\n"))
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dest := t.TempDir()
	res, err := FetchEpisode(context.Background(), srv.Client(), srv.URL+"/ep.m4a", "Benchmark / Uncapped", "Episode #5: AI Infra?", srv.URL+"/ep.vtt", dest)
	if err != nil {
		t.Fatalf("FetchEpisode failed: %v", err)
	}
	if !strings.HasSuffix(res.AudioPath, ".m4a") || res.SizeBytes == 0 {
		t.Fatalf("unexpected audio result: %+v", res)
	}
	if _, err := os.Stat(res.AudioPath); err != nil {
		t.Fatalf("downloaded file missing: %v", err)
	}
	if filepath.Dir(res.AudioPath) != dest {
		t.Fatalf("unexpected dest dir: %s", res.AudioPath)
	}
	if res.TranscriptSource != "rss" || len(res.Segments) != 1 || res.Segments[0].Text != "Welcome to the episode." {
		t.Fatalf("unexpected transcript segments: %+v", res)
	}

	if _, err := FetchEpisode(context.Background(), srv.Client(), srv.URL+"/missing", "Show", "Ep", "", dest); err == nil {
		t.Fatalf("expected error for HTTP 404 enclosure")
	}
	if _, err := FetchEpisode(context.Background(), srv.Client(), "file:///etc/passwd", "Show", "Ep", "", dest); err == nil {
		t.Fatalf("expected error for non-http scheme")
	}
}
