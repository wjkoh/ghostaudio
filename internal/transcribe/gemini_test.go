package transcribe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGeminiClientUploadRetryAndMandatoryDelete(t *testing.T) {
	var genAttempts atomic.Int32
	var deleted atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/upload/v1beta/files"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"file":{"name":"files/temp-abc","uri":"https://example.com/files/temp-abc"}}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, ":generateContent"):
			if genAttempts.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"rate limited"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"[{\"start_sec\":1.0,\"end_sec\":4.5,\"speaker\":\"Host\",\"text\":\"Hello from Gemini Transcribe 1\"}]"}]}}]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1beta/files/temp-abc":
			deleted.Store(true)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	sample := filepath.Join(t.TempDir(), "sample.m4a")
	if err := os.WriteFile(sample, []byte("fake-audio-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := NewGeminiClient("test-key")
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	c.SkipTranscode = true
	c.RetryBaseDelay = 10 * time.Millisecond

	segs, err := c.TranscribeFile(context.Background(), sample, Options{LanguageHint: "en"})
	if err != nil {
		t.Fatalf("TranscribeFile failed: %v", err)
	}
	if len(segs) != 1 || segs[0].Text != "Hello from Gemini Transcribe 1" || segs[0].Speaker != "Host" {
		t.Fatalf("unexpected segments: %+v", segs)
	}
	if genAttempts.Load() != 2 {
		t.Fatalf("expected 1 retry on 429 (2 total attempts), got %d", genAttempts.Load())
	}
	if !deleted.Load() {
		t.Fatalf("expected mandatory remote files.delete cleanup to run")
	}
}
