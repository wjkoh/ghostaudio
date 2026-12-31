package transcribe

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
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

func writeTestWAV(t *testing.T, path string, durationSec float64) {
	t.Helper()
	const (
		sr   = 16000
		ch   = 1
		bits = 16
	)
	frames := int(durationSec * sr)
	dataBytes := frames * ch * (bits / 8)
	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], ch)
	binary.LittleEndian.PutUint32(buf[24:28], sr)
	binary.LittleEndian.PutUint32(buf[28:32], sr*ch*(bits/8))
	binary.LittleEndian.PutUint16(buf[32:34], ch*(bits/8))
	binary.LittleEndian.PutUint16(buf[34:36], bits)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))
	for i := 0; i < frames; i++ {
		v := int16(math.Sin(2*math.Pi*440*float64(i)/sr) * 12000)
		binary.LittleEndian.PutUint16(buf[44+i*2:44+i*2+2], uint16(v))
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGeminiClientRealTranscodeChunkingAndFallbacks(t *testing.T) {
	var uploads, deletes atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/upload/v1beta/files"):
			id := uploads.Add(1)
			_, _ = fmt.Fprintf(w, `{"file":{"name":"files/chunk-%d","uri":"https://example.com/v1beta/files/chunk-%d","state":"ACTIVE"}}`, id, id)
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/interactions":
			_, _ = w.Write([]byte(`{"id":"ok","status":"completed","outputs":[{"type":"word_info","text":"chunk","start_offset":"0.1s","end_offset":"0.4s","speaker":"S1"}]}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1beta/files/chunk-"):
			deletes.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	wavPath := filepath.Join(t.TempDir(), "long.wav")
	writeTestWAV(t, wavPath, 1.4)

	c := NewGeminiClient("test-key")
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	c.MaxChunkSec = 0.6
	c.RetryBaseDelay = 5 * time.Millisecond
	c.PollInterval = 5 * time.Millisecond

	if c.Name() != DefaultGeminiModel {
		t.Fatalf("Name() = %q, want %q", c.Name(), DefaultGeminiModel)
	}

	segs, err := c.TranscribeFile(context.Background(), wavPath, Options{})
	if err != nil {
		t.Fatalf("chunked TranscribeFile failed: %v", err)
	}
	if uploads.Load() != 3 || deletes.Load() != 3 || len(segs) != 3 {
		t.Fatalf("expected 3 chunks uploaded/deleted/transcribed, got up=%d del=%d segs=%d", uploads.Load(), deletes.Load(), len(segs))
	}
	// Verify second chunk timestamps were shifted by +0.6s.
	if math.Abs(segs[1].StartSec-0.7) > 0.01 {
		t.Fatalf("expected chunk 1 start offset ~0.7s, got %.3f", segs[1].StartSec)
	}

	// Empty API key error.
	if _, err := (&GeminiClient{}).TranscribeFile(context.Background(), wavPath, Options{}); err == nil {
		t.Fatalf("expected error for empty API key")
	}

	// Fallback text extraction & MIME helper coverage.
	fb := extractSegmentsFromInteraction(interactionResponse{OutputText: "Plain fallback transcript."}, 5.0)
	if len(fb) != 1 || fb[0].Text != "Plain fallback transcript." || fb[0].EndSec != 5.0 {
		t.Fatalf("unexpected fallback segments: %+v", fb)
	}
	if guessAudioMIME("a.mp3") != "audio/mpeg" || guessAudioMIME("a.flac") != "audio/flac" || guessAudioMIME("a.wav") != "audio/wav" || guessAudioMIME("a.m4b") != "audio/mp4" {
		t.Fatalf("unexpected guessAudioMIME results")
	}

	// Speaker change splitting in groupWordsIntoSegments.
	spkSegs := groupWordsIntoSegments([]wordAnnotation{
		{Type: "word_info", Text: "Hello", StartOffset: "0.0s", EndOffset: "0.5s", Speaker: "spk:0"},
		{Type: "word_info", Text: "World", StartOffset: "0.6s", EndOffset: "1.0s", Speaker: "spk:1"},
	})
	if len(spkSegs) != 2 || spkSegs[0].Speaker != "spk:0" || spkSegs[1].Speaker != "spk:1" {
		t.Fatalf("expected speaker split, got %+v", spkSegs)
	}

	// Zero-value GeminiClient getters return safe defaults.
	zero := &GeminiClient{}
	if zero.baseURL() != DefaultGeminiBaseURL || zero.modelName() != DefaultGeminiModel || zero.maxChunkSec() != DefaultMaxChunkSec || zero.pollInterval() <= 0 || zero.httpClient() == nil {
		t.Fatalf("unexpected zero-value GeminiClient defaults")
	}

	// Failure paths: file processing FAILED and interaction failed.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/upload/v1beta/files"):
			_, _ = w.Write([]byte(`{"file":{"name":"files/bad","uri":"https://example.com/files/bad","state":"PROCESSING"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/files/bad":
			_, _ = w.Write([]byte(`{"name":"files/bad","state":"FAILED"}`))
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer failSrv.Close()
	fc := NewGeminiClient("test-key")
	fc.BaseURL = failSrv.URL
	fc.HTTP = failSrv.Client()
	fc.SkipTranscode = true
	fc.PollInterval = 2 * time.Millisecond
	if _, err := fc.TranscribeFile(context.Background(), wavPath, Options{}); err == nil {
		t.Fatalf("expected error when uploaded file state is FAILED")
	}

	interFailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/upload/v1beta/files"):
			_, _ = w.Write([]byte(`{"file":{"name":"files/f2","uri":"https://example.com/files/f2","state":"ACTIVE"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/interactions":
			_, _ = w.Write([]byte(`{"id":"bad","status":"failed","error":{"message":"audio corrupt"}}`))
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer interFailSrv.Close()
	fc2 := NewGeminiClient("test-key")
	fc2.BaseURL = interFailSrv.URL
	fc2.HTTP = interFailSrv.Client()
	fc2.SkipTranscode = true
	if _, err := fc2.TranscribeFile(context.Background(), wavPath, Options{}); err == nil || !strings.Contains(err.Error(), "audio corrupt") {
		t.Fatalf("expected interaction failed error, got %v", err)
	}
}
