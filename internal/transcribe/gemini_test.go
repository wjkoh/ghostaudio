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

	"github.com/wjkoh/ghostaudio/internal/api"
)

func TestGeminiClientInteractionsPollingRetryAndMandatoryDelete(t *testing.T) {
	var filePolls atomic.Int32
	var createAttempts atomic.Int32
	var interactionPolls atomic.Int32
	var deleted atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "test-key" {
			t.Errorf("missing or wrong x-goog-api-key header on %s %s", r.Method, r.URL.Path)
		}
		switch {
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/upload/v1beta/files"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"file":{"name":"files/temp-abc","uri":"https://example.com/v1beta/files/temp-abc","state":"PROCESSING"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/files/temp-abc":
			w.Header().Set("Content-Type", "application/json")
			if filePolls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"name":"files/temp-abc","state":"PROCESSING"}`))
				return
			}
			_, _ = w.Write([]byte(`{"name":"files/temp-abc","state":"ACTIVE"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/interactions":
			if createAttempts.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"rate limited"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"inter-123","status":"in_progress"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/interactions/inter-123":
			w.Header().Set("Content-Type", "application/json")
			if interactionPolls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"id":"inter-123","status":"in_progress"}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"id": "inter-123",
				"status": "completed",
				"steps": [{
					"type": "model_output",
					"content": [{
						"type": "text",
						"text": "관자재보살이 반야바라밀다를 깊이 행할 때 오온이 공함을 비추어 보고 고통과 액운을 넘어서게 된다. 모든 집착을 내려놓아라.",
						"annotations": [
							{"type":"word_info","text":"관자재보살이","start_offset":"1.000s","end_offset":"2.100s","language_code":"ko"},
							{"type":"word_info","text":"반야바라밀다를","start_offset":"2.100s","end_offset":"3.200s","language_code":"ko"},
							{"type":"word_info","text":"깊이","start_offset":"3.200s","end_offset":"3.600s","language_code":"ko"},
							{"type":"word_info","text":"행할","start_offset":"3.600s","end_offset":"4.000s","language_code":"ko"},
							{"type":"word_info","text":"때","start_offset":"4.000s","end_offset":"4.500s","language_code":"ko"},
							{"type":"word_info","text":"고통을","start_offset":"4.500s","end_offset":"5.000s","language_code":"ko"},
							{"type":"word_info","text":"넘어서게","start_offset":"5.000s","end_offset":"5.500s","language_code":"ko"},
							{"type":"word_info","text":"된다.","start_offset":"5.500s","end_offset":"6.000s","language_code":"ko"},
							{"type":"word_info","text":"모든","start_offset":"8.200s","end_offset":"8.600s","language_code":"ko"},
							{"type":"word_info","text":"집착을","start_offset":"8.600s","end_offset":"9.200s","language_code":"ko"},
							{"type":"word_info","text":"내려놓아라.","start_offset":"9.200s","end_offset":"10.100s","language_code":"ko"}
						]
					}]
				}]
			}`))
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
	c.RetryBaseDelay = 5 * time.Millisecond
	c.PollInterval = 5 * time.Millisecond

	segs, err := c.TranscribeFile(context.Background(), sample, Options{LanguageHint: "ko"})
	if err != nil {
		t.Fatalf("TranscribeFile failed: %v", err)
	}
	if len(segs) != 2 {
		t.Fatalf("expected 2 sentence segments, got %d: %+v", len(segs), segs)
	}
	if !strings.Contains(segs[0].Text, "관자재보살이") || segs[0].StartSec != 1.0 || segs[0].EndSec != 6.0 {
		t.Fatalf("unexpected first segment: %+v", segs[0])
	}
	if segs[1].Text != "모든 집착을 내려놓아라." || segs[1].StartSec != 8.2 || segs[1].EndSec != 10.1 {
		t.Fatalf("unexpected second segment: %+v", segs[1])
	}
	if filePolls.Load() != 2 {
		t.Fatalf("expected 2 file ACTIVE polls, got %d", filePolls.Load())
	}
	if createAttempts.Load() != 2 {
		t.Fatalf("expected 1 retry on 429 (2 total attempts), got %d", createAttempts.Load())
	}
	if interactionPolls.Load() != 2 {
		t.Fatalf("expected 2 interaction status polls, got %d", interactionPolls.Load())
	}
	if !deleted.Load() {
		t.Fatalf("expected mandatory remote files.delete cleanup to run")
	}
}

func TestPlanChunksChapterAware(t *testing.T) {
	chapters := []api.Chapter{
		{Index: 1, Title: "Ch1", StartSec: 0, EndSec: 300},
		{Index: 2, Title: "Ch2", StartSec: 300, EndSec: 800},
		{Index: 3, Title: "Ch3", StartSec: 800, EndSec: 2000}, // 1200s > 900s -> splits
	}
	chunks := planChunks(2000, chapters, 900)
	if len(chunks) != 3 {
		t.Fatalf("expected 3 chapter-aware chunks, got %d: %+v", len(chunks), chunks)
	}
	// First chunk merges Ch1 + Ch2 (0..800 <= 900)
	if chunks[0].StartSec != 0 || chunks[0].EndSec != 800 {
		t.Fatalf("unexpected chunk 0: %+v", chunks[0])
	}
	if chunks[1].StartSec != 800 || chunks[1].EndSec != 1700 {
		t.Fatalf("unexpected chunk 1: %+v", chunks[1])
	}
	if chunks[2].StartSec != 1700 || chunks[2].EndSec != 2000 {
		t.Fatalf("unexpected chunk 2: %+v", chunks[2])
	}
}
